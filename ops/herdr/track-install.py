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
import runpy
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
    'track-hook.py': '4acff1821d1d13774ebfe6a4caacafe975bdbb2224a7ccfc60fe6d0ec5c030eb',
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


def circuits(text):
    # Remove the obsolete transport (including its injected test runner), not
    # just its default path. The pinned upstream still owns the threshold,
    # retry counting, pending file and both locks.
    for start, end, replacement in [
        ('def _parse_df_items_error(', '@contextlib.contextmanager\ndef escalations_lock(', ''),
        ('def flush_pending_escalations(', 'def find_worker_record(',
         'def flush_pending_escalations(state_dir=None):\n    return tracker.flush(worker_state_dir(state_dir))\n\n\n'),
        ('        # 4. Circuit breaker trips', '        for idx in (2, 3):',
         '        # Preserve legacy pending entries even without a track mapping.\n'),
        ('            finalize_worker_launch(state_dir, wid_i,', '        # 4th launch MUST',
         '            finalize_worker_launch(state_dir, wid_i, success=False)\n'),
        ('        # Flush #1: version_conflict', '        # Reset circuit via worker abandon',
         '''        for _ in range(2):
            summary = flush_pending_escalations(state_dir)
            assert summary["pending"] == 1 and summary["delivered"] == 0
            entry = load_pending_escalations(state_dir)["escalations"]["esc:w_fail_3"]
            assert entry["status"] == "pending" and entry["item_id"] == 99
'''),
    ]:
        check(text.count(start) == text.count(end) == 1)
        i = text.index(start)
        text = text[:i] + replacement + text[text.index(end, i):]
    for old, count in [('    df_items_runner: Callable[[list[str]], tuple[int, str, str]] | None = None,\n', 3),
                       (', df_items_runner=df_items_runner', 3)]:
        check(text.count(old) == count)
        text = text.replace(old, '')
    return patch(text, [
        ('DF_ITEMS_BIN = str(HOME / ".local/bin/df-items")\n', ''),
        ('remote df-items SSH', 'reporter delivery'),
        ('    if item_id is None:\n        return False\n    wid = rec["worker_id"]',
         '    if item_id is None and "track" not in rec:\n        return False\n    wid = rec["worker_id"]'),
        ('"item_id": int(item_id),', '"item_id": int(item_id) if item_id is not None else None,'),
        ('    if new_count >= CIRCUIT_RETRY_THRESHOLD:',
         '    tracker.failure(chain, rec)\n    if new_count >= CIRCUIT_RETRY_THRESHOLD:'),
    ])


def turns(text):
    return patch(text, [
        ('    if len(fields) <= 19:', '    if len(fields) <= 19 or fields[0] == "Z":'),
        ('    if reg_rec.get("keep_open"):', '''    if "track" in reg_rec and not tracker.bound(reg_rec, term_info, read_proc_starttime_ticks):
        return True, "unverifiable"
    if reg_rec.get("keep_open"):'''),
        ('return (True, terms if isinstance(terms, list) else [])',
         'return (True, terms) if isinstance(terms, list) else (False, [])'),
        ('    ls_ok, ls_terms = hc.ls_all()', '''    ls_ok, ls_terms = hc.ls_all()
    if not all(isinstance(t, dict) and t.get("address") for t in ls_terms):
        ls_ok, ls_terms = False, []'''),
        ('    if rec.get("process_liveness") == "exited_confirmed" and rec.get("session_state") == "closed":',
         '    if rec.get("process_liveness") == "exited_confirmed" and ("track" in rec or rec.get("session_state") == "closed"):'),
        ('    rec["process_liveness"] = "exited_confirmed"\n    rec["session_state"]',
         '    tracker.exited(rec, exit_code, sig)\n    rec["process_liveness"] = "exited_confirmed"\n    rec["session_state"]'),
        ('        exit_code == 0\n        and sig is None', '        "track" not in rec\n        and exit_code == 0\n        and sig is None'),
        ('            rec["process_liveness"] = "live"\n            rec["updated_utc"] = now\n        return json.dumps(rec,',
         '            rec["process_liveness"] = "unverifiable" if "track" in rec else "live"\n            rec["updated_utc"] = now\n        return json.dumps(rec,'),
        ('        info_turn = info.get("turn")', '''        if not tracker.live_turn(rec, info):
            return json.dumps(rec, sort_keys=True) != before, False
        info_turn = info.get("turn")'''),
        ('        # P1-8: Never overwrite', '''        action = tracker.settle(rec, turn, outcome)
        if action == "late":
            save_worker_registry(sd, reg)
            return 0, dict(rec)
        if action != "normal":
            return 2, {"error": action, "worker_id": rec["worker_id"]}
        # P1-8: Never overwrite'''),
        ('        rec["settled_turn"] = turn\n        rec["eligible_settle_turn"] = None',
         '        rec["settled_turn"] = turn\n        rec["eligible_settle_turn"] = None\n        tracker.observe(rec)'),
        ('        rec["abandon_reason"] = reason.strip()', '        rec["abandon_reason"] = reason.strip()\n        tracker.observe(rec)'),
        ('json.loads(lines[-1]) if lines and lines[-1].startswith("{") else {"started": True}',
         'json.loads(lines[-1]) if lines and lines[-1].startswith("{") else {}'),
        ('        sent_ok, send_res = client.send(addr, message)\n        if not sent_ok:', '''        if not tracker.continuable(rec, info, starttime_reader):
            return 2, {"error": "stale_turn", "worker_id": rec["worker_id"]}
        sent_ok, send_res = client.send(addr, message)
        if not sent_ok or ("track" in rec and send_res.get("started") is not True):'''),
        ('        rec["current_turn"] = max(int(rec.get("current_turn") or 0), pre_continue_turn) + 1',
         '''        next_turn = max(int(rec.get("current_turn") or 0), pre_continue_turn) + 1
        if type(send_res.get("turn")) is int:
            next_turn = max(next_turn, send_res["turn"])
        rec["current_turn"] = tracker.advance(rec, next_turn)'''),
        ('    wait_exit_sec: float = 3.0,', '    wait_exit_sec: float = 3.0,\n    expected_rec: dict | None = None,'),
        ('    # 1. Disable keep first', '''    if expected_rec and not tracker.bound(expected_rec, info, starttime_reader):
        return False, "unverifiable", info
    # 1. Disable keep first'''),
        ('        if not hc.kill(addr):', '''        if expected_rec and "track" in expected_rec:
            ok, current = hc.get(addr)
            if not ok or not tracker.bound(expected_rec, current, starttime_reader) or current.get("state") != "live":
                return False, "unverifiable", None
        if not hc.kill(addr):'''),
        ('    # 3. Remove finished terminal', '''    if expected_rec and "track" in expected_rec:
        ok, final = hc.get(addr)
        if not ok or (final is not None and (final.get("state") != "finished" or
                                             not tracker.bound(expected_rec, final, starttime_reader))):
            return False, "unverifiable", None
        if final is None:
            return True, "already_removed", info
    # 3. Remove finished terminal'''),
        ('        if addr:\n            ok, reason, info = teardown_registered_terminal(', '''        if "track" in rec and (rec["task_outcome"] == "launching" or rec["process_liveness"] == "unverifiable"):
            return 1, {"error": "release_unverifiable", "worker_id": rec["worker_id"]}
        if addr:
            ok, reason, info = teardown_registered_terminal('''),
        ('                client,\n                starttime_reader=starttime_reader,',
         '                client,\n                expected_rec=rec, starttime_reader=starttime_reader,'),
        ('        info["first_message"] = {', '''        if track_plan:
            tracker.first_message(sd, wid, nonce, send_info)
        info["first_message"] = {'''),
        ('    if len(sys.argv) >= 2 and sys.argv[1] == "--self-test":',
         '    if sys.argv[1:] == ["--track-reconcile"]:\n        sys.exit(tracker.reconcile())\n    if len(sys.argv) >= 2 and sys.argv[1] == "--self-test":'),
    ])


def launcher(text):
    return patch(turns(circuits(text)), [
        ('#!/usr/bin/env python3', '#!/usr/bin/env -S python3 -IB'),
        ('RUNNER_BIN = str(HOME / ".local/bin/hc-space-run")',
         'RUNNER_BIN = str(pathlib.Path(__file__).with_name("hc-space-run"))'),
        ('        "  Parameterized (preferred,',
         '        "  Tracking: [--track-project ID] [--track-kind research|colab|benchmark|experiment|shell] before --\\n"\n'
         '        "  Reconcile turns, wrapper intents and pending circuits: hc-space --track-reconcile\\n"\n'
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
         '                tracker.register(rec, track_plan, chain)\n                reg["workers"][wid] = rec'),
        ('                if isinstance(lbls, dict) and lbls.get("hc.nonce") == nonce:',
         '''                if tracker.matches(rec, lbls):
                    if not tracker.observable(rec, a, info, starttime_reader):
                        had_get_error = True
                        continue'''),
        ('            if isinstance(lbls, dict) and lbls.get("hc.nonce") == rec.get("launch_nonce"):',
         '            if tracker.matches(rec, lbls) and tracker.bound(rec, got, starttime_reader):'),
        ('        if mut:\n            changed = True',
         '        if tracker.observe(rec) or mut:\n            changed = True'),
        ('    success: bool,\n    herdr_addr:',
         '    success: bool,\n    expected_binding: tuple | None = None,\n    herdr_addr:'),
        ('        if success:\n            rec["herdr_addr"] = herdr_addr', '''        if expected_binding:
            if (rec["launch_nonce"], starttime_reader(pid)) != expected_binding[:2]:
                raise ValueError()
            if expected_binding[3]:
                rec["track"]["boot_turn"] = expected_binding[2]
            else:
                rec["current_turn"] = max(rec["current_turn"], expected_binding[2])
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
        pid, ticks, turn = tracker.confirm(hc, info, res)
        binding = (nonce, ticks, turn, bool(task_text))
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


def check_rollback(active):
    # The original generation would interpret any pending record as a legacy
    # RPC, including an incident committed just before a lost bridge ack.
    # Never switch transports with an unresolved handover. As for install,
    # the caller must quiesce writers and use the launcher's state directory.
    override = os.environ.get('HC_WORKER_STATE_DIR', '').strip()
    state = Path(override) if override else Path.home() / '.local/state/herdr-core'
    path = state / 'pending-escalations.json'
    try:
        path.lstat()
    except FileNotFoundError:
        return
    safe_dir(state)
    read = runpy.run_path(str(active / 'track-hook.py'))['document']
    entries = read(path)['escalations']
    check(all(item['status'] in ('delivered', 'delivered_noop') for item in entries.values()))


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
        if action == 'rollback':
            check_rollback(active)
        else:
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
