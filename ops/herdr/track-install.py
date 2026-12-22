#!/usr/bin/env -S python3 -IB
"""Install on a dedicated private directory of two v4.2 copies, never a bin dir.

track-install.py install|self-test|rollback --dir /absolute/path/to/copies
Linux RENAME_EXCHANGE swaps complete generations; .<name>.track-pair holds
exactly the other generation. Quiesce launches for cutover. Neither registry
nor delivery state is part of a generation. No override of the upstream pins.
"""
import argparse
import ctypes
import fcntl
import hashlib
import json
import os
from pathlib import Path
import stat
import subprocess
import sys
import tempfile

PINS = {
    'hc-space': '4dd8d93ca3be49f409da652527264f9284d696165acec17f0b07f6c9a5d47245',
    'hc-space-run': 'a65d5235bb7db58d6ed4692a0c1f3cfe1ec7c1eaedc2eb439fef8f36d7808a05',
}
# Bind reviewed adapter bytes too, including when Git materializes the source
# worktree with a group-writable umask. Refresh with each reviewed adapter change.
ADAPTERS = {
    'track-hook.py': 'f61ad5e63748b6128ab3be988088fc859ecba2dbf96a712af53cad11d33f3e01',
    'track-run.sh': '6166cf906431904b2b54bd121d20fbd54f6b3fd2cce25dec66048e0341298aac',
}


def check(ok):
    if not ok:
        raise ValueError('TRACK_INSTALL_REFUSED')


def patch(text, edits):
    for old, new in edits:
        check(text.count(old) == 1)
        text = text.replace(old, new)
    return text


def launcher(text):
    return patch(text, [
        ('#!/usr/bin/env python3', '#!/usr/bin/env -S python3 -IB'),
        ('RUNNER_BIN = str(HOME / ".local/bin/hc-space-run")',
         'RUNNER_BIN = str(pathlib.Path(__file__).with_name("hc-space-run"))'),
        ('        "  Parameterized (preferred,',
         '        "  Tracking: [--track-project ID] [--track-kind research|colab|benchmark|experiment|shell] before --\\n"\n'
         '        "  Parameterized (preferred,'),
        ('    args = sys.argv[2:]\n    hc_opts:',
         '    args = sys.argv[2:]\n    track_flags = {}\n    hc_opts:'),
        ('        if a == "--raw":', '''        if a.startswith("--track-"):
            i = tracker.option(track_flags, args, i)
            continue
        if a == "--raw":'''),
        ('            if a == "--cwd":\n                cwd_val = args[i + 1]', '''            if a == "--cwd":
                if cwd_val is not None or not args[i + 1]:
                    raise ValueError()
                cwd_val = args[i + 1]
            if a == "--label" and args[i + 1].partition("=")[0] in {"hc.nonce", "hc.worker_id", "herdr.space", "space"}:
                raise ValueError()'''),
        ('    if not cmd:\n        final_argv =',
         '    if not cmd:\n        if track_flags:\n            raise ValueError()\n        final_argv ='),
        ('            is_template=False,',
         '            is_template=False,\n            track_plan=tracker.plan(track_flags, effective_cwd, agent_opt or "pi", argv),'),
        ('            is_template=is_tmpl,',
         '            is_template=is_tmpl,\n            track_plan=tracker.plan(track_flags, effective_cwd, "legacy"),'),
        ('    is_template: bool,', '    is_template: bool,\n    track_plan: dict | None,'),
        ('            keep_open=keep_open,', '            keep_open=keep_open, track_plan=track_plan,'),
        ('    keep_open: bool = False,\n    now_ts:',
         '    keep_open: bool = False,\n    track_plan: dict | None = None,\n    now_ts:'),
        ('                reg["workers"][wid] = rec',
         '                tracker.register(rec, track_plan)\n                reg["workers"][wid] = rec'),
        ('                if isinstance(lbls, dict) and lbls.get("hc.nonce") == nonce:',
         '''                if tracker.matches(rec, lbls):
                    if not tracker.observable(rec, a, info, starttime_reader):
                        had_get_error = True
                        continue'''),
        ('            if isinstance(lbls, dict) and lbls.get("hc.nonce") == rec.get("launch_nonce"):',
         '            if tracker.matches(rec, lbls):'),
        ('        if mut:\n            changed = True',
         '        tracker.observe(rec)\n        if mut:\n            changed = True'),
        ('    success: bool,\n    herdr_addr:',
         '    success: bool,\n    expected_binding: tuple | None = None,\n    herdr_addr:'),
        ('        if success:\n            rec["herdr_addr"] = herdr_addr', '''        if expected_binding:
            if (rec["launch_nonce"], starttime_reader(pid)) != expected_binding:
                raise ValueError()
            if rec["task_outcome"] != "launching" and not (
                rec["task_outcome"] == "running" and rec["herdr_addr"] == herdr_addr
                and rec["pid"] == pid and rec["proc_starttime_ticks"] == expected_binding[1]
            ):
                raise ValueError()
        if success:
            rec["herdr_addr"] = herdr_addr'''),
        ('                removed=True, exit_code=1, sig=None, reason="launch_failed", now=now,\n            )',
         '                removed=True, exit_code=1, sig=None, reason="launch_failed", now=now,\n            )\n        tracker.observe(rec)'),
        ('    r = subprocess.run(launch_cmd, capture_output=True, text=True)', '''    try:
        r = subprocess.run(launch_cmd, capture_output=True, text=True)
    except OSError:
        finalize_worker_launch(sd, wid, success=False)
        raise'''),
        ('    if addr and pid is None:', '''    binding = None
    if track_plan:
        pid, ticks = tracker.confirm(hc, info, res)
        binding = (nonce, ticks)
    elif addr and pid is None:'''),
        ('    finalize_worker_launch(sd, wid, success=True, herdr_addr=addr, pid=pid if isinstance(pid, int) else None)',
         '''    finalize_worker_launch(sd, wid, success=True, herdr_addr=addr,
                           pid=pid if isinstance(pid, int) else None, expected_binding=binding)
    if not tracker.drain(sd, wid):
        sys.exit(1)'''),
        ('    final_argv.extend(["--", RUNNER_BIN, worker_name, space_name, app_id, str(linger_sec), "--", *cmd])',
         '''    tracker.wrap(track_flags, effective_cwd, worker_id_opt, final_argv,
                 [RUNNER_BIN, worker_name, space_name, app_id, str(linger_sec)], cmd)'''),
        ('if __name__ == "__main__":\n    main()', '''import runpy
tracker = runpy.run_path(str(pathlib.Path(__file__).with_name("track-hook.py")))["Tracker"](globals())

if __name__ == "__main__":
    try:
        main()
    except Exception:
        sys.stderr.write("hc-space: TRACK_LAUNCH_REFUSED\\n")
        sys.exit(2)
    finally:
        tracker.drain(worker_state_dir())'''),
    ])


def runner(text):
    return patch(text, [
        ('shift 4 || true', '''shift 4 || true
track_id=
if [[ ${1:-} == --track-id ]]; then
  [[ ${2:-} =~ ^[0-9a-f]{32}$ && ${3:-} == -- ]] || exit 2
  track_id=$2
  shift 2
fi'''),
        (r'''printf '\033[2mCWD: %s\033[0m\n' "$(pwd)"
printf '\033[2mCMD: %s\033[0m\n\n' "$*"

"$@"
RC=$?''', '''if [[ -n $track_id ]]; then
  source "${BASH_SOURCE[0]%/*}/track-run.sh" || exit 125
  track_run "$track_id" -- "$@"
  set +e +o pipefail
else
  "$@"
  RC=$?
fi'''),
    ])


def safe_dir(path):
    st = path.lstat()
    check(path.is_absolute() and path.resolve(strict=True) == path and stat.S_ISDIR(st.st_mode)
          and st.st_uid == os.geteuid() and not st.st_mode & 0o022)


def executable(path, source_pin=None):
    with open(path, 'rb', opener=lambda p, flags: os.open(p, flags | os.O_NOFOLLOW | os.O_NONBLOCK)) as f:
        st = os.fstat(f.fileno())
        check(stat.S_ISREG(st.st_mode) and st.st_nlink == 1 and st.st_uid == os.geteuid()
              and st.st_mode & 0o100 and not st.st_mode & 0o7002 and st.st_size <= 256 * 1024)
        raw = f.read()
        if source_pin:
            check(hashlib.sha256(raw).hexdigest() == source_pin)
        else:
            check(not st.st_mode & 0o020)
        return raw


def render(original):
    safe_dir(original)
    check(set(os.listdir(original)) == PINS.keys())
    result = {}
    for name, transform in [('hc-space', launcher), ('hc-space-run', runner)]:
        raw = executable(original / name)
        check(hashlib.sha256(raw).hexdigest() == PINS[name])
        result[name] = transform(raw.decode()).encode()
    for name, digest in ADAPTERS.items():
        result[name] = executable(Path(__file__).with_name(name), digest)
    compile(result['hc-space'], 'hc-space', 'exec')
    compile(result['track-hook.py'], 'track-hook.py', 'exec')
    return result


def verify(active, expected):
    safe_dir(active)
    check(set(os.listdir(active)) == expected.keys())
    for name, content in expected.items():
        check(executable(active / name) == content)


def self_test(active):
    with tempfile.TemporaryDirectory(dir=active.parent) as home:
        env = dict(HOME=home, TMPDIR=home, PATH='/usr/bin:/bin', GIT_CEILING_DIRECTORIES=home)
        for name in ('hc-space-run', 'track-run.sh'):
            subprocess.run(['bash', '-n', active / name], env=env, check=True, capture_output=True)
        result = subprocess.run([active / 'hc-space', '--self-test'], cwd=home, env=env,
                                check=True, timeout=30, capture_output=True)
        check(json.loads(result.stdout)['ok'] is True)


def stage(pair, expected):
    with tempfile.TemporaryDirectory(dir=pair.parent) as scratch:
        directory = Path(scratch) / 'candidate'
        directory.mkdir(mode=0o700)
        for name, content in expected.items():
            with (directory / name).open('xb') as f:
                os.fchmod(f.fileno(), 0o700)
                f.write(content)
                os.fsync(f.fileno())
        fd = os.open(directory, os.O_DIRECTORY)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)
        directory.rename(pair)


def manage(action, target):
    safe_dir(target)
    safe_dir(target.parent)
    check(target != Path.home() / '.local/bin')
    pair = target.with_name('.' + target.name + '.track-pair')
    parent = os.open(target.parent, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fcntl.flock(parent, fcntl.LOCK_EX)
        original, active = (target, pair) if action == 'install' else (pair, target)
        expected = render(original)
        if action == 'install' and not pair.exists() and not pair.is_symlink():
            stage(pair, expected)
            os.fsync(parent)
        verify(active, expected)
        if action != 'rollback':
            self_test(active)
        if action != 'self-test':
            check(render(original) == expected)
            verify(active, expected)
            exchange = ctypes.CDLL(None, use_errno=True).renameat2
            check(exchange(parent, os.fsencode(target.name), parent, os.fsencode(pair.name), 2) == 0)
            os.fsync(parent)
    finally:
        os.close(parent)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    action = parser.add_mutually_exclusive_group(required=True)
    action.add_argument('action', nargs='?', choices=('install', 'self-test', 'rollback'))
    action.add_argument('--self-test', action='store_true')
    parser.add_argument('--dir', type=Path, required=True)
    args = parser.parse_args()
    if args.self_test:
        args.action = 'self-test'
    try:
        manage(args.action, args.dir)
    except Exception:
        sys.exit('TRACK_INSTALL_REFUSED')
    print(json.dumps({'ok': True, 'action': args.action}))
