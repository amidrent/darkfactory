#!/usr/bin/env bash
# Read-only, offline Linux preflight. Usage:
#   telemetry-budget.sh --book /private/book.db --telemetry /volume/private/telemetry.db
# Provision a *dedicated*, inheriting project with an enforced 20480 KiB
# block hard limit first. The operator needs permission to query project
# quotas (quotactl_fd, Linux >= 5.14). Never infer a limit from df, a mount
# option, an operator-supplied number or SQLite's journal_size_limit.
set -euo pipefail
exec /usr/bin/python3 -I - "$@" <<'PY'
import ctypes
import fcntl
import os
import stat
import struct
import sys

MIB = 1 << 20
LIMIT = 20 * MIB
LIMITS = {'': 16 * MIB, '-wal': 3 * MIB, '-shm': MIB}
NOFOLLOW = os.O_RDONLY | os.O_NOFOLLOW | os.O_CLOEXEC | os.O_NONBLOCK


def require(condition, code):
    if not condition:
        sys.exit('TELEMETRY_BUDGET: ' + code)


def directory(path):
    parts = path.split('/')
    require(len(parts) >= 3 and not parts[0] and all(p not in ('', '.', '..') for p in parts[1:]),
            'absolute canonical paths required')
    fd = os.open('/', NOFOLLOW | os.O_DIRECTORY)
    for part in parts[1:-1]:
        child = os.open(part, NOFOLLOW | os.O_DIRECTORY, dir_fd=fd)
        os.close(fd)
        fd = child
    require(stat.S_IMODE(os.fstat(fd).st_mode) == 0o700, 'private state directories required')
    return fd, parts[-1]


def regular(parent, name):
    fd = os.open(name, NOFOLLOW, dir_fd=parent)
    st, root = os.fstat(fd), os.fstat(parent)
    require(stat.S_ISREG(st.st_mode) and st.st_nlink == 1 and stat.S_IMODE(st.st_mode) == 0o600
            and st.st_dev == root.st_dev and st.st_uid == root.st_uid, 'unsafe database file')
    return fd


def project(fd, inherit=False):
    # linux/fs.h: FS_IOC_FSGETXATTR, struct fsxattr, FS_XFLAG_PROJINHERIT.
    raw = fcntl.ioctl(fd, 0x801c581f, bytes(28))
    flags, _, _, number = struct.unpack_from('=4I', raw)
    if inherit:
        require(number != 0 and flags & 0x200, 'dedicated inheriting project required')
    return number


def quota(fd, number, files):
    # Linux UAPI: quotactl_fd(443), QCMD(cmd, PRJQUOTA). Use the same pinned
    # directory as the inheritance check, not a caller-supplied block device.
    require(os.uname().machine in ('x86_64', 'aarch64') and ctypes.sizeof(ctypes.c_long) == 8,
            'unsupported quota ABI')
    syscall = ctypes.CDLL(None).syscall
    def query(command):
        buf = ctypes.create_string_buffer(160)
        buf[0] = 1  # FS_QSTATV_VERSION1; Q_GETQUOTA is output-only
        require(syscall(443, fd, (command << 8) | 2, number, buf) == 0,
                'cannot verify project quota; check kernel and operator permissions')
        return buf.raw

    status = query(0x5808)  # Q_XGETQSTATV, fs_quota_statv
    flags, = struct.unpack_from('=H', status, 2)
    require(status[0] == 1 and flags & 0x30 == 0x30, 'project accounting and enforcement required')
    # linux/quota.h: Q_GETQUOTA returns if_dqblk limits in 1024-byte units.
    hard, soft, used, ihard, isoft, inodes, _, _, valid = struct.unpack_from('=8QI', query(0x800007))
    require(valid & 15 == 15 and hard * 1024 == LIMIT and (not soft or soft >= hard),
            'enforced 20 MiB hard quota required')
    require(inodes == files + 1 and (not ihard or ihard >= 4) and (not isoft or isoft >= 4),
            'project must be exclusive with space for all sidecars')
    fs = os.fstatvfs(fd)
    require(not fs.f_flag & os.ST_RDONLY and used < LIMIT and fs.f_bavail * fs.f_frsize >= LIMIT - used,
            'insufficient writable space')


def check(args):
    require(len(args) == 4 and set(args[::2]) == {'--book', '--telemetry'},
            'usage: --book /private/book.db --telemetry /volume/private/telemetry.db')
    paths = dict(zip(args[::2], args[1::2]))
    book, book_name = directory(paths['--book'])
    root, name = directory(paths['--telemetry'])
    require(name == 'telemetry.db' and not os.path.samestat(os.fstat(book), os.fstat(root)),
            'separate telemetry directory required')
    fcntl.flock(root, fcntl.LOCK_EX | fcntl.LOCK_NB)
    require(os.fstat(root).st_uid == os.fstat(book).st_uid, 'state owner mismatch')
    entries = set(os.listdir(root))
    require(entries <= {name + suffix for suffix in LIMITS} and (not entries or name in entries),
            'unexpected files or orphan sidecars')
    sizes, files = [], []
    for suffix, limit in LIMITS.items():
        size = 0
        if name + suffix in entries:
            fd = regular(root, name + suffix)
            files.append(fd)
            size = os.fstat(fd).st_size
            require(size <= limit, 'file-set size exceeded')
        sizes.append(size)
    require(sum(sizes) <= LIMIT and (not entries or sizes[0]), 'invalid database size')
    book_files = [regular(book, book_name)]
    require(os.fstat(book_files[0]).st_size > 0, 'existing Book required')
    for suffix in ('-wal', '-shm'):
        try:
            book_files.append(regular(book, book_name + suffix))
        except FileNotFoundError:
            pass
    number = project(root, inherit=True)
    require(all(project(fd) == number for fd in files), 'file outside telemetry quota')
    if os.fstat(root).st_dev == os.fstat(book).st_dev:
        require(all(project(fd) != number for fd in [book, *book_files]), 'quota shared with Book')
    quota(root, number, len(files))
    print('TELEMETRY_BUDGET_OK hard_bytes=%d db=%d wal=%d shm=%d total=%d' %
          (LIMIT, *sizes, sum(sizes)))


try:
    check(sys.argv[1:])
except (OSError, ValueError, struct.error, OverflowError):
    sys.exit('TELEMETRY_BUDGET: cannot verify private, quiescent, quota-limited storage')
PY
