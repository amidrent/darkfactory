#!/usr/bin/env bash
# Offline, under an operator-held intake/launch freeze. See docs/DEPRECATED.md.
# Never call the old CLI (including list), send a circuit or write to the Book.
set -euo pipefail
umask 077
here=$(cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
exec /usr/bin/python3 -I - "$here" "$@" <<'PY'
import argparse
import contextlib
import ctypes
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import signal
import sqlite3
import stat
import subprocess
import sys
import tempfile
import time

HOME = Path.home()
BIN = HOME / '.local/bin'
INSTALL = BIN / 'df-items'
DB = HOME / '.local/state/darkfactory/work-items.db'
HOOK = Path(sys.argv[1]).parents[2] / 'ops/herdr/track-hook.py'
MAGIC = b'df-items-archive-v1\0'
LIMIT = 256 << 20
LEGACY = re.compile(rb'(?i)\b(?:df[-_]items|work-items)(?:\b|_)|--item-id\b')
ACTIVE = {'open', 'in_progress', 'waiting', 'needs_you'}


def require(ok, code):
    if not ok:
        sys.exit('ITEMS_RETIRE: ' + code + '; keep intake frozen')


class Options(argparse.ArgumentParser):
    def error(self, message):
        require(False, 'INVALID_ARGUMENTS')


def arguments():
    p = Options(prog='items-retire.sh', allow_abbrev=False)
    modes = p.add_mutually_exclusive_group(required=True)
    for mode in ('export', 'reporter', 'check', 'retire', 'retire-client', 'restore'):
        modes.add_argument('--' + mode, dest='mode', action='store_const', const=mode)
    p.add_argument('--state-dir', type=Path, required=True)
    p.add_argument('--book', type=Path)
    p.add_argument('--book-head', help='independently pinned head of the frozen Book')
    p.add_argument('--key-file', type=Path)
    p.add_argument('--restore-dir', type=Path)
    p.set_defaults(herdr_dir=Path(os.environ.get('HC_WORKER_STATE_DIR', '').strip() or HOME / '.local/state/herdr-core'))
    p.add_argument('--dfc', type=Path, default=BIN / 'dfc')
    p.add_argument('--systemctl', type=Path, default=Path('/usr/bin/systemctl'))
    p.add_argument('--crontab', type=Path, default=Path('/usr/bin/crontab'))
    p.add_argument('--ps', type=Path, default=Path('/usr/bin/ps'))
    p.add_argument('--reporter-sha256', help='independently transferred reporter receipt pin')
    p.add_argument('--pin', help='approved launcher (--reporter), plan (--retire), writer receipt (--retire-client) or archive (--restore) SHA-256')
    flags = [v.split('=')[0] for v in sys.argv[2:] if v.startswith('--')]
    require(len(flags) == len(set(flags)), 'DUPLICATE_OPTION')
    a = p.parse_args(sys.argv[2:])
    if a.mode in ('check', 'retire'):
        require(a.book and a.book.name == 'book.db' and a.key_file and a.reporter_sha256 and
                re.fullmatch('[0-9a-f]{64}', a.book_head or ''), 'MISSING_EVIDENCE')
    if a.mode in ('reporter', 'retire', 'retire-client', 'restore'):
        require(re.fullmatch('[0-9a-f]{64}', a.pin or ''), 'PIN_REQUIRED')
    if a.mode == 'restore':
        require(a.key_file and a.restore_dir, 'RESTORE_ARGUMENTS')
    return a


def sha(data):
    return hashlib.sha256(data).hexdigest()


def encode(data):
    return json.dumps(data, sort_keys=True, separators=(',', ':'), allow_nan=False).encode()


def unique(pairs):
    obj = dict(pairs)
    require(len(obj) == len(pairs), 'DUPLICATE_KEY')
    return obj


def decode(data):
    return json.loads(data, object_pairs_hook=unique)


def private(path, directory=False, modes=(0o600, 0o400)):
    st = path.lstat()
    require(path.is_absolute() and path.resolve(strict=True) == path and st.st_uid == os.geteuid() and
            (st.st_mode == stat.S_IFDIR | 0o700 if directory else
             stat.S_ISREG(st.st_mode) and st.st_nlink == 1 and stat.S_IMODE(st.st_mode) in modes), 'UNSAFE_PATH')
    return st


def read(path, limit=LIMIT, modes=(0o600, 0o400)):
    st = private(path, modes=modes)
    require(0 < st.st_size <= limit, 'INVALID_SIZE')
    with open(path, 'rb', opener=lambda p, flags: os.open(p, flags | os.O_NOFOLLOW | os.O_NONBLOCK)) as f:
        require(os.path.samestat(st, os.fstat(f.fileno())), 'FILE_CHANGED')
        raw = f.read(limit + 1)
        require(len(raw) == st.st_size, 'FILE_CHANGED')
        return raw


def sync_dir(path):
    fd = os.open(path, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def move(src, dst):
    # Linux RENAME_NOREPLACE. Never clobber an existing binary or receipt.
    rename = ctypes.CDLL(None).renameat2
    require(rename(-100, os.fsencode(src), -100, os.fsencode(dst), 1) == 0, 'PUBLISH_CONFLICT')


def persist(path, data):
    # Publish once, never overwrite a different generation, even after a crash.
    if os.path.lexists(path):
        require(read(path, modes=(0o400,)) == data, 'GENERATION_CONFLICT')
        return
    with tempfile.TemporaryDirectory(dir=path.parent) as scratch:
        with (Path(scratch) / 'new').open('xb') as f:
            f.write(data)
            f.flush()
            os.fchmod(f.fileno(), 0o400)
            os.fsync(f.fileno())
            move(f.name, path)
    sync_dir(path.parent)


def tool(path):
    st = path.lstat()
    require(path.is_absolute() and path.resolve(strict=True) == path and stat.S_ISREG(st.st_mode) and
            st.st_uid in (0, os.geteuid()) and not st.st_mode & 0o022 and os.access(path, os.X_OK), 'UNSAFE_TOOL')
    return path


def command(binary, *args):
    result = subprocess.run([tool(binary), *args], stdin=subprocess.DEVNULL, capture_output=True,
                            timeout=45, env=dict(os.environ, LC_ALL='C'))
    if binary == a.crontab and result.returncode == 1 and not result.stdout and re.fullmatch(
            rb'no crontab for [^\s]+\n?', result.stderr):
        return b''
    require(not result.returncode and not result.stderr, 'INVENTORY_OR_VERIFY_FAILED')
    return result.stdout


def quiet():
    # Refuse even disabled legacy fragments: a service, alias, drop-in, timer,
    # path or socket must be removed from the search path by its operator first.
    def ctl(verb, *args):
        raw = command(a.systemctl, '--user', verb, '--plain', '--no-legend', '--no-pager', *args)
        require(not LEGACY.search(raw), 'UNIT_OR_TIMER')
        return raw
    units = set()
    for verb in ('list-unit-files', 'list-units'):
        lines = ctl(verb, '--all').splitlines()
        require(lines and all(len(line.split()) >= 2 for line in lines), 'INCOMPLETE_INVENTORY')
        units.update(line.split()[0].decode() for line in lines)
    ctl('list-timers', '--all')
    ctl('list-units', '--failed')
    props = ('Id,Names,LoadState,FragmentPath,DropInPaths,Triggers,TriggeredBy,EnvironmentFiles,Environment,'
             'ExecCondition,ExecStartPre,ExecStart,ExecStartPost,ExecReload,ExecStop,ExecStopPost')
    # Instanceless templates cannot be queried with show. Include their
    # fragments and drop-ins, even when no instance is currently loaded.
    relevant = {u for u in units if u.endswith(('.service', '.timer', '.socket', '.path'))}
    templates = sorted(u for u in relevant if '@.' in u)
    if templates:
        require(ctl('cat', '--', *templates), 'INCOMPLETE_INVENTORY')
    names = sorted(relevant.difference(templates))
    require(names, 'INCOMPLETE_INVENTORY')
    for start in range(0, len(names), 64):
        group = names[start:start+64]
        raw = ctl('show', '--property=' + props, '--', *group)
        ids = re.findall(rb'(?m)^Id=(.+)$', raw)
        names_seen = set(ids)
        for aliases in re.findall(rb'(?m)^Names=(.+)$', raw):
            names_seen.update(aliases.split())
        require(len(ids) == len(group) and all(os.fsencode(u) in names_seen for u in group) and
                len(re.findall(rb'(?m)^LoadState=(loaded|masked)$', raw)) == len(ids), 'INCOMPLETE_INVENTORY')
    require(not LEGACY.search(command(a.crontab, '-l')), 'CRON_CONSUMER')
    for entry in os.get_exec_path():
        other = Path(entry) / 'df-items'
        require(other == INSTALL or not os.path.lexists(other), 'OTHER_INSTALL')
    # A watchdog wrapper can hide the actual command from systemd show.
    for path in BIN.iterdir():
        if path == INSTALL:
            continue
        require(not LEGACY.search(os.fsencode(path.name)) and
                not (path.is_symlink() and LEGACY.search(os.fsencode(path.resolve().name))) and
                (not path.is_symlink() or path.resolve() != INSTALL), 'INSTALL_ALIAS')
        if not path.is_file() or not os.access(path, os.X_OK):
            continue
        with path.open('rb') as f:
            if f.read(2) == b'#!':
                body = f.read((4 << 20) + 1)
                require(len(body) <= 4 << 20, 'UNINSPECTED_WRAPPER')
                # The pinned launcher still parses historical item IDs. It
                # must not retain the old SSH transport or invoke the writer.
                if path.name == 'hc-space' and a.mode in ('reporter', 'retire-client'):
                    body = body.replace(b'--item-id', b'')
                require(not LEGACY.search(body), 'INSTALLED_CONSUMER')
    # Use a single untruncated service-account snapshot; never log argv. The
    # DB lease below separately catches readers without a recognizable name.
    processes = command(a.ps, '-ww', '-u', str(os.geteuid()), '-o', 'comm=,args=')
    require(processes.strip(), 'INCOMPLETE_INVENTORY')
    delim = rb"[\s=/'\"`?:,;()\[\]{}<>|&\\]"
    require(not re.search(rb'(?m)(?:^|' + delim + rb')(?:df-items|work-items\.db)(?:$|' + delim +
                          rb')|(?:^|' + delim + rb')--item-id(?:$|' + delim + rb')', processes),
            'RUNNING_CONSUMER')


def installed():
    saved = root / 'df-items.retired'
    exists = os.path.lexists(INSTALL)
    require(exists != os.path.lexists(saved), 'INSTALL_CONFLICT')
    path = INSTALL if exists else saved
    modes = (0o700, 0o755, 0o750, 0o500, 0o555, 0o400) if exists else (0o400,)
    st = private(path, modes=modes)
    require(BIN.resolve(strict=True) == BIN and BIN.stat().st_dev == root.stat().st_dev and
            BIN.stat().st_uid == os.geteuid() and not BIN.stat().st_mode & 0o022, 'UNSAFE_BIN')
    return path, st, sha(read(path, modes=modes))


def remove_install(expected, source_fd=None):
    quiet()
    path, st, digest = installed()
    require(digest == expected, 'INSTALL_CHANGED')
    if source_fd is not None:
        # One-way fence before withdrawing the executable. Even a crash
        # here leaves the old bootstrap unable to reopen history (needs 0600).
        closed(DB)
        require(os.path.samestat(os.fstat(source_fd), private(DB)) and
                fcntl.fcntl(source_fd, fcntl.F_GETLEASE) == fcntl.F_WRLCK, 'SOURCE_DRIFT')
        os.fchmod(source_fd, 0o400)
        os.fsync(source_fd)
    if path == INSTALL:
        fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
        try:
            require(os.path.samestat(st, os.fstat(fd)), 'INSTALL_CHANGED')
            os.fchmod(fd, 0o400)
            os.fsync(fd)
            move(path, root / 'df-items.retired')
            sync_dir(BIN)
            sync_dir(root)
        finally:
            os.close(fd)
    require(not os.path.lexists(INSTALL) and sha(read(root / 'df-items.retired', modes=(0o400,))) == expected,
            'INSTALL_STILL_PRESENT')
    quiet()


def fresh(ms):
    require(type(ms) is int and 0 <= time.time_ns() // 1_000_000 - ms < 300_000, 'STALE_AUDIT')


def circuit_record(c):
    require(set(c) == {'id', 'track_id', 'project', 'attempts'} and type(c['attempts']) is int and c['attempts'] == 3 and
            re.fullmatch('[a-z0-9][a-z0-9_-]{0,63}', c['project']) and
            all(re.fullmatch('[0-9a-f]{32}', c[k]) for k in ('id', 'track_id')), 'INVALID_CIRCUIT')


def reporter():
    quiet()
    launcher = tool((BIN / 'hc-space').resolve(strict=True))
    source = launcher.read_bytes()
    require((a.mode != 'reporter' or sha(source) == a.pin) and
            b'return tracker.flush(worker_state_dir(state_dir))' in source and
            tool(launcher.with_name('track-hook.py')).read_bytes() == HOOK.read_bytes(), 'OLD_ADAPTER')
    audit = root / 'track-audit.json'
    report = decode(read(audit))
    at = private(audit).st_mtime_ns // 1_000_000
    # The writer must admit a fresh audit. After its irreversible switch, a
    # client retry needs the *same* approved cut, not a new audit over it.
    if a.mode == 'reporter':
        fresh(at)
    require(report['ok'] is True and report['projects'] == 10 and report['issues'] == {} and
            report['starts'] == report['terminals'] == report['book_starts'] == report['book_terminals'] >= 10 and
            report['active'] == 0 and all(report['producers'][k] > 0 for k in ('registry', 'wrapper', 'continuations', 'recovered')) and
            encode(report['queue']) == encode(dict(pending=0, gaps=0, reserved=0, circuits=0, oldest_age_ms=0)), 'TRACK_AUDIT_GAP')
    private(a.herdr_dir, True)
    registry = a.herdr_dir / 'worker-registry.json'
    pending = a.herdr_dir / 'pending-escalations.json'
    reg, esc = read(registry), read(pending)
    data, entries = decode(reg), decode(esc)['escalations']
    require(data['schema'] == 1 and isinstance(data['workers'], dict) and isinstance(data['chains'], dict) and
            isinstance(entries, dict), 'INVALID_REGISTRY')
    items, broken, circuits, legacy = set(), set(), {}, {}

    def add_item(ident):
        require(type(ident) is int and ident > 0, 'INVALID_ITEM_ID')
        items.add(ident)

    for name, chain in data['chains'].items():
        if name.startswith('item:'):
            require(re.fullmatch(r'item:[1-9][0-9]*', name), 'INVALID_CHAIN')
            ident = int(name[5:])
            add_item(ident)
            require(type(chain['circuit_broken']) is bool, 'INVALID_CHAIN')
            if chain['circuit_broken']:
                broken.add(ident)
    for wid, worker in data['workers'].items():
        require(worker['worker_id'] == wid, 'INVALID_WORKER')
        if worker.get('item_id') is not None:
            require(worker['process_liveness'] == 'exited_confirmed', 'LIVE_ITEM_CHAIN')
            add_item(worker['item_id'])
    for key, entry in entries.items():
        wid, item = entry['worker_id'], entry['item_id']
        require(key == 'esc:' + wid == entry['escalation_id'] and entry['status'] in ('delivered', 'delivered_noop') and
                not entry.get('track_gap') and not entry.get('last_error'), 'ESCALATION_NOT_DRAINED')
        if item is not None:
            add_item(item)
        if 'circuit' not in entry:
            # Pre-handover deliveries must have an actual local commit (or a
            # terminal no-op), and are never evidence for the new transport.
            require(item is not None and 'wire' not in entry and 'target' not in entry and
                    entry['idempotency_key'] == 'circuit:' + wid, 'UNPROVEN_LEGACY')
            legacy[sha(entry['idempotency_key'].encode())] = dict(item=item, status=entry['status'])
            broken.discard(item)
            continue
        c = entry['circuit']
        circuit_record(c)
        require(entry['status'] == 'delivered' and c['id'] not in circuits, 'INVALID_CIRCUIT')
        wire = decode(entry['wire'])
        require(set(wire) == {'version', 'phase', 'reporter_id', 'record', 'attestation'} and
                wire['version'] == 1 and wire['phase'] == 'circuit' and encode(wire['record']) == encode(c) and
                re.fullmatch('[a-z0-9][a-z0-9_-]{0,63}', wire['reporter_id']) and
                re.fullmatch('[0-9a-f]{64}', wire['attestation']) and re.fullmatch('[0-9a-f]{64}', entry['target']),
                'CIRCUIT_CHANGED')
        worker = data['workers'].get(wid)
        if worker:
            require(worker.get('item_id') == item and worker['retry_counted'] is True and
                    worker['infra_retry_count'] >= 3, 'WORKER_MISMATCH')
            if 'track' in worker:
                track = worker['track']
                require(track['target'] == entry['target'] and track['start']['id'] == c['track_id'] and
                        track['start']['project'] == c['project'] and
                        track['finish']['status'] == 'infra_failed', 'TRACK_MISMATCH')
        circuits[c['id']] = dict(record=c, item=item)
        broken.discard(item)
    require(circuits and not broken, 'UNRESOLVED_CHAIN')
    # The launcher serializes both files under this lock. Do no external
    # command or RPC while checking that the cut has not changed.
    guard = a.herdr_dir / 'worker-registry.lock'
    private(guard)
    with guard.open('rb') as f:
        fcntl.flock(f, fcntl.LOCK_EX | fcntl.LOCK_NB)
        require(reg == read(registry) and esc == read(pending), 'QUEUE_CHANGED')
    return dict(version=1, audit_ms=at, audit=sha(encode(report)), launcher=sha(source),
                registry=sha(reg), pending=sha(esc), items=sorted(items), circuits=circuits, legacy=legacy, client=installed()[2])


def closed(path):
    require(not any(os.path.lexists(str(path) + s) for s in ('-wal', '-shm', '-journal')), 'UNCLOSED_DATABASE')


def book_state():
    # Verify the real ledger, not a caller-supplied list of IDs. Read only the
    # exact format-1 projection whose framed digest was verified by dfc.
    private(a.book.parent, True)
    st = private(a.book, modes=(0o600,))
    closed(a.book)
    proof = decode(command(a.dfc, 'book', 'verify', '--book', a.book, '--json'))
    # dfc released its snapshot. Retake the Book's directory fence until
    # process exit and compare the verified projection under that fence.
    fence = os.open(a.book.parent, os.O_DIRECTORY | os.O_NOFOLLOW)
    fcntl.flock(fence, fcntl.LOCK_EX | fcntl.LOCK_NB)
    require(os.path.samestat(st, private(a.book, modes=(0o600,))), 'BOOK_CHANGED')
    closed(a.book)
    with contextlib.closing(sqlite3.connect(a.book.as_uri() + '?mode=ro&immutable=1', uri=True)) as db:
        (fmt, seq, head, at, raw), = db.execute('SELECT format,seq,head_sha256,updated_at_ms,state_json FROM book_state')
    closed(a.book)
    digest = hashlib.sha256()
    for field in (str(fmt).encode(), str(seq).encode(), head.encode(), str(at).encode(), raw):
        digest.update(len(field).to_bytes(8, 'big') + field)
    require(proof['ok'] is True and fmt == proof['format'] == 1 and seq == proof['seq'] > 0 and
            head == proof['head_sha256'] == a.book_head and digest.hexdigest() == proof['state_sha256'] and
            proof['proofs'] == proof['green_proofs'], 'BOOK_VERIFY_DIFF')
    return decode(raw)['state'], head, at


def inventory(raw):
    # This is also the restore drill. Open a *separate* image with no WAL,
    # rather than passing integrity_check on the original live connection.
    with tempfile.TemporaryDirectory(dir=root) as scratch:
        path = Path(scratch) / 'historical.db'
        path.write_bytes(raw)
        path.chmod(0o400)
        with contextlib.closing(sqlite3.connect(path.as_uri() + '?mode=ro&immutable=1', uri=True)) as db:
            db.execute('PRAGMA trusted_schema=OFF')
            require(db.execute('PRAGMA user_version').fetchall() == [(1,)] and
                    db.execute('PRAGMA integrity_check').fetchall() == [('ok',)] and
                    not db.execute('PRAGMA foreign_key_check').fetchall(), 'RESTORE_INVALID')
            tables = {r[0] for r in db.execute("SELECT name FROM sqlite_schema WHERE type='table'")}
            require({'items', 'item_links', 'item_events', 'idempotency_keys'} <= tables, 'ITEMS_SCHEMA')
            db.row_factory = sqlite3.Row
            rows = {}
            for item in db.execute('SELECT * FROM items ORDER BY id'):
                require(item['id'] not in rows, 'DUPLICATE_ITEM')
                rows[item['id']] = dict(item=dict(item), links=[])
            for link in db.execute('SELECT * FROM item_links ORDER BY id'):
                require(link['kind'] and link['ref'], 'INVALID_LINK')
                rows[link['item_id']]['links'].append(dict(link))
            commits = {}
            for key, response in db.execute("SELECT key,response_json FROM idempotency_keys WHERE command='set' AND key LIKE 'circuit:%'"):
                original = decode(response)
                if original['status'] == 'needs_you':
                    commits[sha(key.encode())] = original['id']
    result = {}
    for ident, row in rows.items():
        item = row['item']
        require(type(ident) is int and ident > 0 and item['version'] > 0 and item['title'] and item['done_means'] and
                item['project'] and item['status'] in ACTIVE | {'done', 'cancelled'}, 'INVALID_ITEM')
        # Only a commitment enters Book. Links, including private paths and
        # external IDs, are covered in canonical order, not copied into intake.
        result[str(ident)] = dict(marker='work-item:' + sha(encode(row)), status=item['status'],
                                  project=item['project'], links=[sha(encode(link)) for link in row['links']])
    return dict(source=sha(raw), items=result, commits=commits)


def reconcile(index, receipt):
    require(set(receipt) == {'version', 'audit_ms', 'audit', 'launcher', 'registry', 'pending', 'items', 'circuits', 'legacy', 'client'} and
            all(re.fullmatch('[0-9a-f]{64}', receipt[k]) for k in ('audit', 'launcher', 'registry', 'pending', 'client')) and
            all(type(i) is int and i > 0 for i in receipt['items']) and receipt['items'] == sorted(set(receipt['items'])),
            'INVALID_REPORTER')
    state, head, at = book_state()
    targets = {}
    for kind, fields in [('Requests', ('Raw', 'Outcome')), ('Questions', ('Text',))]:
        for ident, record in state.get(kind, {}).items():
            markers = {line for field in fields for line in record[field].splitlines() if re.fullmatch('work-item:[0-9a-f]{64}', line)}
            if not markers:
                continue
            marker, = markers
            require(marker not in targets and ident == record['ID'], 'DUPLICATE_TARGET')
            targets[marker] = (kind, record)
    items = index['items']
    needed = {k for k, row in items.items() if row['status'] in ACTIVE} | {str(i) for i in receipt['items']}
    mapping = {}
    for ident in sorted(needed):
        require(ident in items and items[ident]['marker'] in targets, 'MISSING_MAPPING')
        row = items[ident]
        kind, target = targets[row['marker']]
        project = row['project']
        require(target['Project'] == state['Projects'][project]['ID'] == project, 'PROJECT_MISMATCH')
        if kind == 'Requests':
            require(target['Status'] in ('intake', 'active') and not target['Closed'], 'CLOSED_REQUEST')
        else:
            task = state['Tasks'][target['Task']]
            require(target['Status'] == 'open' and re.fullmatch('[0-9a-f]{40}|[0-9a-f]{64}', target['SHA']) and target['SHA'] == task['SHA'] and
                    task['Status'] == 'waiting_owner' and task['ID'] == target['Task'] and task['Project'] == project,
                    'STALE_QUESTION')
        mapping[ident] = dict(row, kind=kind, target=target['ID'])
    for key, previous in receipt['legacy'].items():
        item, status = previous['item'], previous['status']
        require(str(item) in mapping and ((status == 'delivered' and index['commits'].get(key) == item) or
                (status == 'delivered_noop' and items[str(item)]['status'] not in ACTIVE)), 'UNPROVEN_LEGACY')
    seen = set()
    for cid, binding in receipt['circuits'].items():
        c, item = binding['record'], binding['item']
        circuit_record(c)
        project, leaf = c['project'], c['track_id']
        key = 'circuit:' + cid
        sig = state.get('Signals', {}).get(key)
        require(cid == c['id'] and sig and sig['ID'] == key and sig['Kind'] == 'circuit' and 0 < sig['At'] <= at and
                sig['Ref'] == leaf and leaf not in seen and state['Projects'][project]['ID'] == project and
                (item is None or mapping[str(item)]['project'] == project), 'CIRCUIT_NOT_IN_BOOK')
        ack_key = 'circuit_ack:' + cid
        if ack_key in state['Signals']:
            ack = state['Signals'][ack_key]
            require(ack['ID'] == ack_key and ack['Kind'] == 'circuit_ack' and ack['Ref'] == key and
                    sig['At'] < ack['At'] <= at, 'UNLINKED_ACK')
        seen.add(leaf)
        require(sum(s['Kind'] == 'circuit' and s['Ref'] == leaf for s in state['Signals'].values()) == 1,
                'DUPLICATE_CIRCUIT')
        child = None
        for _ in range(3):
            run = state['TrackRuns'][leaf]
            require(run['ID'] == leaf and run['Project'] == project and run['Status'] == 'infra_failed' and
                    0 < run['Start'] <= run['End'] and (child is None or run['End'] <= child), 'INVALID_FAILURE_CHAIN')
            child, leaf = run['Start'], run.get('ParentID')
    return dict(version=1, source=index['source'], items=mapping, circuits=receipt['circuits'], legacy=receipt['legacy']), head


def archive_key():
    from cryptography.hazmat.primitives.ciphers.aead import AESGCM
    private(a.key_file.parent, True)
    key = read(a.key_file, 32)
    require(len(key) == 32 and not a.key_file.is_relative_to(root), 'SEPARATE_KEY_REQUIRED')
    return AESGCM(key)


def restore():
    raw = read(archive, modes=(0o400,))
    require(raw.startswith(MAGIC), 'ARCHIVE_FORMAT')
    data = raw[len(MAGIC):]
    plain = archive_key().decrypt(data[:12], data[12:], MAGIC)
    header, db = plain.split(b'\n', 1)
    mapping = decode(header)
    check = inventory(db)
    require(mapping['version'] == 1 and mapping['source'] == check['source'] and
            all(key in mapping['items'] or row['status'] not in ACTIVE for key, row in check['items'].items()) and
            all(all(row[k] == v for k, v in check['items'][ident].items()) for ident, row in mapping['items'].items()),
            'RESTORE_DIFF')
    return db, mapping, sha(raw)


def seal(db, mapping):
    if not os.path.lexists(archive):
        require(a.mode == 'check', 'ARCHIVE_REQUIRED')
        nonce = os.urandom(12)
        encrypted = archive_key().encrypt(nonce, encode(mapping) + b'\n' + db, MAGIC)
        persist(archive, MAGIC + nonce + encrypted)
    restored, prior, digest = restore()
    require(restored == db and prior == mapping, 'ARCHIVE_MISMATCH')
    return digest


def writer():
    # Same directory bootstrap lock as workitems.store. The exclusive Linux
    # lease also catches idle readers/writers that have no SQLite record locks.
    private(DB.parent, True)
    directory = os.open(DB.parent, os.O_DIRECTORY | os.O_NOFOLLOW)
    fcntl.flock(directory, fcntl.LOCK_EX | fcntl.LOCK_NB)
    st = private(DB)
    closed(DB)
    signal.signal(signal.SIGIO, lambda *_: require(False, 'DATABASE_BUSY'))
    fd = os.open(DB, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    try:
        fcntl.fcntl(fd, fcntl.F_SETLEASE, fcntl.F_WRLCK)
    except OSError:
        require(False, 'DATABASE_BUSY')
    require(os.path.samestat(st, os.fstat(fd)) and st.st_size <= LIMIT // 2, 'UNSAFE_SOURCE')
    with os.fdopen(fd, 'rb', closefd=False) as f:
        raw = f.read()
    index = inventory(raw)
    export = root / 'export.json'
    if a.mode == 'export':
        persist(export, encode(index))
        return dict(source=index['source'], open=sum(row['status'] in ACTIVE for row in index['items'].values()))
    require(read(export, modes=(0o400,)) == encode(index), 'EXPORT_CHANGED')
    quiet()
    report = read(root / 'reporter.json')
    require(sha(report) == a.reporter_sha256, 'REPORTER_PIN')
    receipt = decode(report)
    require(receipt['version'] == 1 and receipt['circuits'], 'MISSING_CIRCUIT')
    fresh(receipt['audit_ms'])
    mapping, head = reconcile(index, receipt)
    evidence = dict(version=1, reporter=sha(report), source=index['source'], head=head, writer=installed()[2],
                    archive=seal(raw, mapping), mapping=sha(encode(mapping)), mapped=len(mapping['items']))
    pin = sha(encode(evidence))
    done = encode(dict(evidence, phase='retired'))
    retired = root / 'retired.json'
    if os.path.lexists(retired):
        require(read(retired, modes=(0o400,)) == done and not os.path.lexists(INSTALL), 'GENERATION_CONFLICT')
    if a.mode == 'check':
        return dict(pin=pin, mapped=evidence['mapped'], archive=evidence['archive'])
    require(pin == a.pin, 'PLAN_CHANGED')
    fresh(receipt['audit_ms'])
    remove_install(evidence['writer'], fd)
    persist(retired, done)
    return dict(pin=sha(done), mapped=evidence['mapped'])


def run():
    if a.mode == 'restore':
        private(a.restore_dir, True)
        require(not any(a.restore_dir.iterdir()), 'RESTORE_NOT_EMPTY')
        db, mapping, digest = restore()
        require(digest == a.pin, 'ARCHIVE_PIN')
        persist(a.restore_dir / 'historical.db', db)
        persist(a.restore_dir / 'mapping.json', encode(mapping))
        return dict(archive=digest, source=sha(db), mapped=len(mapping['items']))
    if a.mode == 'reporter':
        data = encode(reporter())
        persist(root / 'reporter.json', data)
        return dict(reporter_sha256=sha(data))
    if a.mode == 'retire-client':
        raw = read(root / 'retired.json')
        require(sha(raw) == a.pin, 'RETIRED_PIN')
        done = decode(raw)
        current = reporter()
        require(done['version'] == 1 and done['phase'] == 'retired' and done['reporter'] == sha(encode(current)) and
                all(re.fullmatch('[0-9a-f]{64}', done[k]) for k in ('source', 'head', 'writer', 'archive', 'mapping')) and
                type(done['mapped']) is int and done['mapped'] >= len(current['items']), 'REPORTER_CHANGED')
        remove_install(current['client'])
        return dict(reporter_sha256=done['reporter'])
    return writer()


try:
    a = arguments()
    root = a.state_dir
    private(root, True)
    require(root != DB.parent and not root.is_relative_to(BIN), 'UNSAFE_STATE')
    archive = root / 'work-items.archive'
    lock = os.open(root, os.O_DIRECTORY | os.O_NOFOLLOW)
    fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
    print(json.dumps(dict(ok=True, phase=a.mode, **run()), sort_keys=True))
except Exception:
    # No raw SQLite, launcher, path, key, JSON or subprocess diagnostics.
    require(False, 'INVALID_OR_UNAVAILABLE_EVIDENCE')
PY
