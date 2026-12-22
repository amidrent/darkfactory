#!/usr/bin/env bash
# Offline only. systemctl is strictly observational, including on rollback.
set -euo pipefail
umask 077
here=$(cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
# As in telemetry-budget.sh, use isolated stdlib bindings for fd, clock and
# structured report handling. Never eval a command, receipt or unit property.
exec /usr/bin/python3 -I - "$here" "$@" <<'PY'
import argparse
import contextlib
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import sqlite3
import stat
import subprocess
import sys
import tempfile
import time

MIB = 1 << 20
START = time.monotonic_ns()
HERE = Path(sys.argv[1])
EQUALITY = set('Projects Requests Tasks Words Questions Decisions Runs Checks Proofs SpecReviews '
               'TrackRuns Signals Leases Changes prefixes scorecard release.Green integrity_check chain book_state'.split())
UNITS = ['df-daemon.service', 'df-serve.service', 'df-meter.service', 'df-hilbert-bridge.service']
PENDING = ['operator_fence_and_saved_units_config_binaries', 'quota_and_runtime_path_binding',
           'consumer_rebootstrap_and_exactly_once_ack', 'nightly_full_verify', 'daemon_pulse',
           'signed_meter_revision_up_book_seq_unchanged', 'fresh_quotas', 'idle_no_churn',
           'wake_and_first_real_task_green', 'owner_acceptance']


def require(ok, code):
    if not ok:
        sys.exit('BOOK_CUTOVER: ' + code)


def elapsed(start):
    return (time.monotonic_ns() - start) // 1_000_000


def arguments():
    p = argparse.ArgumentParser(prog='book-cutover.sh', allow_abbrev=False)
    mode = p.add_mutually_exclusive_group(required=True)
    for name in ('dry-run', 'live', 'rollback', 'admit'):
        mode.add_argument('--' + name, dest='mode', action='store_const', const=name)
    for name in ('book', 'telemetry', 'backup-dir', 'state-dir'):
        p.add_argument('--' + name, type=Path, required=True)
    p.add_argument('--generation', required=True, help='independently pinned source head SHA-256')
    p.add_argument('--legacy', action='store_true', help='source is format 0')
    p.add_argument('--reserve-bytes', type=int, default=0, help='additional free space required per filesystem')
    p.add_argument('--timer', action='append', default=[], help='additional timer to check; repeatable')
    p.add_argument('--dfc', type=Path, default=Path.home()/'.local/bin/dfc')
    p.add_argument('--probe', type=Path, default=Path.home()/'.local/bin/df-book-probe')
    p.add_argument('--systemctl', type=Path, default=Path('/usr/bin/systemctl'))
    flags = [arg.split('=')[0] for arg in sys.argv[2:] if arg.startswith('--') and arg.split('=')[0] != '--timer']
    require(len(flags) == len(set(flags)), 'DUPLICATE_OPTION')
    a = p.parse_args(sys.argv[2:])
    require(re.fullmatch('[0-9a-f]{64}', a.generation) and a.reserve_bytes >= 0 and
            all(re.fullmatch(r'[\w@][\w.@-]*\.timer', t) for t in a.timer), 'INVALID_ARGUMENT')
    tools = [a.dfc, a.systemctl] + ([] if a.mode == 'rollback' else [a.probe])
    for tool in tools:
        st = tool.lstat()
        require(tool.is_absolute() and tool.resolve(strict=True) == tool and stat.S_ISREG(st.st_mode) and
                st.st_uid in (0, os.geteuid()) and not st.st_mode & 0o022 and os.access(tool, os.X_OK), 'UNSAFE_TOOL')
    return a


def private(path, directory=False):
    s = path.lstat()
    mode = stat.S_IFDIR | 0o700 if directory else stat.S_IFREG | 0o600
    require(path.is_absolute() and path.resolve(strict=True) == path and s.st_uid == os.geteuid() and
            s.st_mode == mode and (directory or s.st_nlink == 1), 'UNSAFE_PATH')
    return s


def digest(path):
    with path.open('rb') as f:
        return hashlib.file_digest(f, 'sha256').hexdigest()


def image(path, optional=False):
    require(not any(os.path.lexists(str(path) + s) for s in ('-wal', '-shm', '-journal')), 'UNCLOSED_DATABASE')
    if optional and not os.path.lexists(path):
        return ''
    require(private(path).st_size > 0, 'EMPTY_DATABASE')
    return digest(path)


def unique(pairs):
    obj = dict(pairs)
    require(len(obj) == len(pairs), 'DUPLICATE_FIELD')
    return obj


def load(path):
    require(private(path).st_size <= MIB, 'BAD_MANIFEST')
    return json.loads(path.read_bytes(), object_pairs_hook=unique)


def publish(path, data):
    if os.path.lexists(path):
        private(path)
    name = None
    try:
        with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as f:
            name = f.name
            f.write(json.dumps(data, sort_keys=True).encode())
            f.flush()
            os.fsync(f.fileno())
        os.replace(name, path)
    except BaseException:
        if name is not None:
            with contextlib.suppress(OSError):
                os.unlink(name)
        raise
    os.fsync(state_fd)


def command(argv, code, cwd=None):
    # Keep the outer lock through any orphaned dfc operation if this driver dies.
    r = subprocess.run(argv, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                       cwd=cwd, pass_fds=(state_fd,), check=False)
    require(r.returncode == 0, code)
    return r.stdout.decode()


def cli(*args):
    raw = command([a.dfc, *args, '--json'], 'DFC_' + args[0].upper() + '_FAILED')
    return json.loads(raw, object_pairs_hook=unique)


def quiescent():
    def ctl(*args):
        return command([a.systemctl, '--user', *args], 'UNIT_QUERY_FAILED')
    for unit in UNITS + a.timer:
        props = ctl('show', '--property=LoadState,ActiveState,SubState', unit)
        values = unique([line.split('=', 1) for line in props.splitlines()])
        require(values.get('LoadState') in ('loaded', 'masked') and values.get('ActiveState') == 'inactive'
                and values.get('SubState') == 'dead', 'UNIT_NOT_QUIESCENT')
    # Include loaded timers even when not explicitly named, the nightly job
    # itself, and conflicting installs under the retired numbered names.
    units = ctl('list-units', '--all', '--plain', '--no-legend', '--no-pager', 'df-*.timer',
                'df-book-verify.service', 'df[0-9]*.timer', 'df[0-9]*.service', 'darkfactory-*.timer')
    for line in units.splitlines():
        fields = line.split()
        require(len(fields) >= 4 and fields[1] in ('loaded', 'masked') and fields[2:4] == ['inactive', 'dead'],
                'TIMER_OR_CONFLICT_ACTIVE')
    # An idle descriptor may have no SQLite record lock and /proc can hide
    # other clients. Linux grants an exclusive file lease only on an unopened
    # inode. Probe, never write, then close before dfc takes its own locks.
    for db in (a.book, a.telemetry):
        for suffix in ('', '-wal', '-shm', '-journal'):
            p = Path(str(db) + suffix)
            if os.path.lexists(p):
                st = private(p)
                fd = os.open(p, os.O_RDWR | os.O_NOFOLLOW | os.O_NONBLOCK)
                try:
                    require(os.path.samestat(st, os.fstat(fd)), 'SOURCE_DRIFT')
                    fcntl.fcntl(fd, fcntl.F_SETLEASE, fcntl.F_WRLCK)
                except OSError:
                    sys.exit('BOOK_CUTOVER: OPEN_DATABASE_OR_LEASE_UNAVAILABLE')
                finally:
                    os.close(fd)


def space():
    size = private(a.book).st_size
    # Telemetry is a hard-capped 20 MiB project-quota directory: statvfs there
    # already reports remaining quota. Model actual kernel block quota usage
    # (directory metadata plus st_blocks*512 for existing telemetry files), so
    # never subtract st_size, reserve_bytes or other roots' charges from it.
    existing = private(a.telemetry.parent, True).st_blocks * 512
    for suffix in ('', '-wal', '-shm'):
        p = Path(str(a.telemetry) + suffix)
        if os.path.lexists(p):
            existing += private(p).st_blocks * 512
    fs = os.statvfs(a.telemetry.parent)
    require(fs.f_bavail * fs.f_frsize >= max(0, 20*MIB - existing), 'INSUFFICIENT_SPACE')
    # Charge shared devices cumulatively, including the detached rehearsal,
    # its restore and the probe image. dfc repeats its own check under lock.
    work = a.state_dir if a.mode == 'dry-run' else a.book.parent
    costs = [(work, 4*size + 8*MIB), (a.backup_dir, 2*size + MIB),
             (a.state_dir, size + 20*MIB)]
    if a.mode == 'dry-run':
        costs.append((work, size + 40*MIB))
    reserved = {}
    for root, charge in costs:
        dev = root.stat().st_dev
        reserved[dev] = reserved.get(dev, a.reserve_bytes) + charge
        fs = os.statvfs(root)
        require(fs.f_bavail * fs.f_frsize >= reserved[dev], 'INSUFFICIENT_SPACE')


def copy_closed(src, dst, expected):
    fd = os.open(src.parent, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        require(image(src) == expected, 'SOURCE_DRIFT')
        with src.open('rb') as source, dst.open('xb') as copy:
            shutil.copyfileobj(source, copy)
            copy.flush()
            os.fsync(copy.fileno())
        require(image(dst) == expected == image(src), 'COPY_DIFF')
    finally:
        os.close(fd)


def verify(db, source=False, receipt=()):
    legacy = source and a.legacy
    result = cli('book', 'verify', '--book', db, *(['--legacy'] if legacy else []), *receipt)
    require(result['ok'] is True and result['format'] == int(not legacy) and result['seq'] > 0 and
            result['proofs'] == result['green_proofs'] >= 0 and
            (not source or result['head_sha256'] == a.generation), 'VERIFY_DIFF')
    return result


def migration(db, telemetry, mode, source):
    result = cli('book', 'migrate', '--book', db, '--telemetry', telemetry, '--backup-dir', a.backup_dir, mode)
    require(result['ok'] is True and result.pop('dry_run') is (mode == '--dry-run') and
            result['quiescent'] is True, 'NOT_QUIESCENT')
    require(result['source_head_sha256'] == a.generation and result['source_seq'] == source['seq'] ==
            result['kept_rows'] + result['dropped_telemetry_rows'] and result['new_seq'] == result['kept_rows'] + 1
            and result['proofs'] == result['green_proofs'] == source['proofs'] and
            set(result['equality']) == EQUALITY and result['projected_bytes'] > 0, 'MIGRATION_DIFF')
    return result


def journal(db, telemetry, identity):
    paths = [Path(str(db) + '.migration' + suffix) for suffix in ('', '.enabled')]
    found = [p for p in paths if os.path.lexists(p)]
    require(len(found) <= 1, 'AMBIGUOUS_JOURNAL')
    if not found:
        return None
    j = load(found[0])
    require(re.fullmatch('[A-Z2-7]{26,64}', j['run']) and j['book'] == str(db) and j['telemetry'] == str(telemetry)
            and j['backup_dir'] == str(a.backup_dir/('migration-' + j['run']))
            and j['old_telemetry_sha256'] == identity['old_telemetry'] and
            j['backup_sha256'] in ('', identity['source_sha256']) and
            all(j['source'][k] == identity['source'][k] for k in ('format', 'seq', 'head_sha256', 'state_sha256')),
            'JOURNAL_GENERATION_DIFF')
    return j


def baseline(report):
    base = load(a.state_dir/'baseline.json')
    ids, consumers = base['proofs'], base['consumers']
    require(isinstance(ids, list) and len(ids) == len(set(ids)) == 64 and set(ids) <= set(report['proof_ids']),
            'ORIGINAL_PROOFS_MISSING')
    require(isinstance(consumers, list) and len(set(consumers)) == len(consumers) and
            all(re.fullmatch(r'[\w.-]+', c) for c in consumers) and
            hashlib.sha256('\n'.join(sorted(consumers)).encode()).hexdigest() == report['metrics']['consumers_sha256'],
            'CONSUMER_DIFF')


def inspect_pair(db, telemetry, identity, plan):
    start = time.monotonic_ns()
    j = journal(db, telemetry, identity)
    require(j and j['phase'] == 'enabled' and j['step'] == 2 and
            not os.path.lexists(str(db) + '.migration'), 'INCOMPLETE_SWAP')
    backup = Path(j['backup_dir'])
    private(backup, True)
    manifest = load(backup/'manifest.json')
    private(backup/'cursors.jsonl')
    require(manifest['source'] == j['source'] and manifest['policy_version'] == plan['policy_version'] and
            0 <= manifest['restore_ms'] < 60000 and image(backup/'book.db') == j['backup_sha256'] ==
            manifest['backup_sha256'] == identity['source_sha256'] and
            verify(backup/'book.db', True) == identity['source'], 'BACKUP_DIFF')
    current = verify(db)
    require(current['seq'] == plan['new_seq'] and current['head_sha256'] == plan['head_sha256'] and
            current['proofs'] == plan['proofs'] and image(db) == j['new_book_sha256'] and
            image(telemetry) == j['new_telemetry_sha256'], 'PAIR_DIFF')
    require(private(telemetry).st_size <= 16*MIB, 'TELEMETRY_BUDGET')
    with contextlib.closing(sqlite3.connect(telemetry.as_uri() + '?mode=ro&immutable=1', uri=True)) as conn:
        require(conn.execute('SELECT generation,lost FROM telemetry_meta').fetchall() == [(a.generation, 0)] and
                conn.execute('PRAGMA integrity_check').fetchall() == [('ok',)], 'TELEMETRY_GENERATION_DIFF')
    verify_ms = elapsed(start)
    with tempfile.TemporaryDirectory(dir=a.state_dir, prefix='.book-probe-') as tmp:
        copy_closed(db, Path(tmp)/'book.db', j['new_book_sha256'])
        copy_closed(telemetry, Path(tmp)/'telemetry.db', j['new_telemetry_sha256'])
        raw = command([a.probe, '-test.run=^TestCompactedBookLatency$', '-cutover-copy'], 'PROBE_FAILED', tmp)
        rows = [line.removeprefix('BOOK_METRICS ') for line in raw.splitlines() if line.startswith('BOOK_METRICS ')]
        require(len(rows) == 1, 'NO_MEASUREMENTS')
        metrics = json.loads(rows[0], object_pairs_hook=unique)
    require(metrics['generation'] == a.generation and metrics['backup_sha256'] == j['backup_sha256'] and
            metrics['source_seq'] == plan['source_seq'] and metrics['main_bytes'] == private(db).st_size and
            metrics['main_bytes'] <= 8*MIB and metrics['warmups'] == 20 and metrics['measurements'] == 200 and
            all(metrics[k] == current[k] for k in ('head_sha256', 'seq', 'proofs')), 'PROBE_DIFF_OR_OVERSIZE')
    for key in ('view', 'status', 'serve'):
        r = metrics[key]
        require(0 < r['p50_ns'] <= 5_000_000 and r['p50_ns'] <= r['p95_ns'] <= 15_000_000, 'READ_LATENCY')
    start = time.monotonic_ns()
    status = cli('status', '--book', db)
    metrics['cold_status_ms'] = elapsed(start)
    ids = sorted(p['id'] for p in status['proofs'] if p['accepted'] is True)
    require(status['head'] == current['head_sha256'] and status['seq'] == current['seq'] and
            ids == manifest['green_proof_ids'] and len(set(ids)) == len(status['proofs']) == current['proofs'],
            'STATUS_PROOF_DIFF')
    return dict(verified=current, proof_ids=ids, metrics=metrics, verify_ms=verify_ms,
                restore_ms=manifest['restore_ms'], source_bytes=private(backup/'book.db').st_size,
                telemetry_bytes=private(telemetry).st_size)


def restore(db, telemetry, identity, start):
    # dfc checks both sides of every rename, including telemetry and WALs;
    # never substitute an unconditional copy, even after an interrupted swap.
    if journal(db, telemetry, identity):
        r = cli('book', 'rollback', '--book', db)
        require(r == {'ok': True, 'rolled_back': True}, 'ROLLBACK_FAILED')
    require(image(db) == identity['source_sha256'] and image(telemetry, True) == identity['old_telemetry'] and
            verify(db, True) == identity['source'], 'RESTORE_DIFF')
    duration = elapsed(start)
    require(duration < 60000, 'ROLLBACK_DEADLINE_MISSED')
    return duration


def cutover():
    gate, rehearsal, pin = (a.state_dir/name for name in ('gate.json', 'rehearsal.json', 'head.json'))
    binding = hashlib.sha256(json.dumps([str(a.book), str(a.telemetry), str(a.backup_dir), a.generation,
                                         a.legacy, sorted(a.timer), digest(a.dfc)]).encode()).hexdigest()
    if a.mode in ('live', 'admit'):
        private(a.state_dir/'guard', True)
        require(not os.path.lexists(a.state_dir/'guard/quarantine'), 'QUARANTINED')
    quiescent()
    if a.mode in ('rollback', 'admit'):
        record = load(gate)
        identity = record['identity']
        require(identity['binding'] == binding and record['phase'] in ('prepared', 'verified'), 'FENCED_OR_ADMITTED')
        if a.mode == 'rollback':
            ms = restore(a.book, a.telemetry, identity, START)
            publish(gate, dict(record, phase='rolled_back', rollback_ms=ms))
            return dict(phase='rolled_back', rollback_ms=ms, restored=identity['source'])
        require(record['phase'] == 'verified' and digest(a.probe) == identity['probe_sha256'], 'NOT_VERIFIED')
        report = inspect_pair(a.book, a.telemetry, identity, record['plan'])
        baseline(report)
        require(verify(a.book, receipt=('--receipt', pin)) == record['verified'] == report['verified'], 'PIN_DIFF')
        quiescent()
        j = journal(a.book, a.telemetry, identity)
        require(j and j['phase'] == 'enabled' and image(a.book) == j['new_book_sha256'] and
                image(a.telemetry) == j['new_telemetry_sha256'] and
                not os.path.lexists(a.state_dir/'guard/quarantine'), 'ADMISSION_DRIFT')
        # Durable one-way boundary BEFORE the operator releases any writer.
        publish(gate, dict(record, phase='admitted', admitted_at_ms=time.time_ns() // 1_000_000))
        return dict(phase='admitted', verified=report['verified'], forward_only=True)

    require(not any(os.path.lexists(p) for p in (gate, pin, str(a.book)+'.migration', str(a.book)+'.migration.enabled')),
            'EXISTING_GENERATION')
    space()
    identity = dict(binding=binding, probe_sha256=digest(a.probe), source_sha256=image(a.book),
                    old_telemetry=image(a.telemetry, True), source=verify(a.book, True))
    plan = migration(a.book, a.telemetry, '--dry-run', identity['source'])
    if a.mode == 'live':
        trial = load(rehearsal)
        require(trial['phase'] == 'rehearsed' and trial['identity'] == identity and trial['plan'] == plan and
                0 <= trial['rollback_ms'] < 60000, 'REHEARSAL_DIFF')
        baseline(trial)
        require(a.backup_dir.stat().st_dev != a.book.stat().st_dev, 'INDEPENDENT_BACKUP_REQUIRED')
        command([HERE/'telemetry-budget.sh', '--book', a.book, '--telemetry', a.telemetry], 'TELEMETRY_BUDGET')
    with contextlib.ExitStack() as stack:
        db, telemetry = a.book, a.telemetry
        if a.mode == 'dry-run':
            scratch = Path(stack.enter_context(tempfile.TemporaryDirectory(dir=a.state_dir)))
            db, telemetry = scratch/'book.db', scratch/'telemetry.db'
            copy_closed(a.book, db, identity['source_sha256'])
            if identity['old_telemetry']:
                copy_closed(a.telemetry, telemetry, identity['old_telemetry'])
        quiescent()
        require(image(a.book) == identity['source_sha256'] and image(a.telemetry, True) == identity['old_telemetry'],
                'SOURCE_DRIFT')
        record = dict(phase='prepared', identity=identity, plan=plan)
        if a.mode == 'live':
            publish(gate, record)
        start = time.monotonic_ns()
        require(migration(db, telemetry, '--write', identity['source']) == plan, 'PLAN_DIFF')
        record['migrate_ms'] = elapsed(start)
        record.update(inspect_pair(db, telemetry, identity, plan))
        rollback_start = time.monotonic_ns()
        quiescent()
        if a.mode == 'dry-run':
            record['rollback_ms'] = restore(db, telemetry, identity, rollback_start)
            require(image(a.book) == identity['source_sha256'] and image(a.telemetry, True) == identity['old_telemetry'],
                    'SOURCE_DRIFT')
            record['phase'] = 'rehearsed'
            publish(rehearsal, record)
        else:
            require(record['proof_ids'] == trial['proof_ids'], 'PROOF_DIFF')
            baseline(record)
            require(verify(db, receipt=('--pin-receipt', pin)) == record['verified'], 'PIN_DIFF')
            record.update(phase='verified', rollback_ms=trial['rollback_ms'])
            publish(gate, record)
        # Only counts, commitments and measured timings leave the private root.
        return {k: v for k, v in record.items() if k not in ('identity', 'proof_ids')}


try:
    a = arguments()
    require(a.book.name == 'book.db' and a.telemetry.name == 'telemetry.db', 'INVALID_DATABASE_NAME')
    for root in (a.book.parent, a.telemetry.parent, a.state_dir):
        private(root, True)
    if a.mode != 'rollback':  # restoring the retained original must not depend on a remote volume
        private(a.backup_dir, True)
    roots = (a.book.parent, a.telemetry.parent, a.backup_dir, a.state_dir)
    require(all(not x.is_relative_to(y) and not y.is_relative_to(x)
                for i, x in enumerate(roots) for y in roots[i + 1:]), 'OVERLAPPING_ROOTS')
    state_fd = os.open(a.state_dir, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    fcntl.flock(state_fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
    result = cutover()
    print(json.dumps(dict(result, ok=True, generation=a.generation, elapsed_ms=elapsed(START),
                          checklist=PENDING if a.mode != 'rollback' else ['old_status', 'old_units_health']), sort_keys=True))
except (OSError, ValueError, KeyError, TypeError, IndexError, sqlite3.Error, subprocess.SubprocessError):
    sys.exit('BOOK_CUTOVER: INVALID_OR_UNAVAILABLE_EVIDENCE; keep writers fenced')
PY
