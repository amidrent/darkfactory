#!/bin/bash -p
# M1-58: an operator interlock, not an unattended service manager. Only the
# operator changes units, under the publication fence. See docs/native-release.md.
set -euo pipefail
umask 077
export PATH=/usr/bin:/bin LC_ALL=C SYSTEMD_COLORS=0
unset CDPATH
here=$(cd -P -- "$(dirname -- "${BASH_SOURCE[0]:-.}")" && pwd)
exec /usr/bin/python3 -I - "$here" "$@" <<'PY'
import contextlib
import fcntl
import hashlib
import json
import os
from pathlib import Path
import pwd
import re
import sqlite3
import stat
import subprocess
import sys
import time

HERE = Path(sys.argv[1])
HOME = Path(pwd.getpwuid(os.geteuid()).pw_dir)
DECISION = 'OWNER-035-UDN-20261221-L1-GRAPHITE-FOCUS'
ACTIONS = {'darkfactory': 'factory-live', 'agent-catalog': 'catalog-read',
           'bsu-cabinet-skill': 'cabinet-read', 'lh-interview-coach': 'coach-read',
           'hilbert-agent': 'hilbert-read', 'music-restoration': 'audio-read',
           'autoresearcher': 'research-read', 'armwrestling-world-model': 'model-read'}
ROLES = {'worker', 'hub', 'peer-1', 'peer-2'}
PHASES = ('before', 'drained', 'retired', 'restarted')
FORWARD = ['preflight', 'worker', 'relay', 'mapping', 'probe', 'phone']
DAY = 86_400_000


def require(ok, code):
    if not ok:
        sys.exit('RETIRE_UNITS: ' + code + '; freeze publication; never enable legacy pushers')


def sha(raw):
    return hashlib.sha256(raw).hexdigest()


def digest(s, n=64):
    return isinstance(s, str) and len(s) == n and re.fullmatch('[0-9a-f]+', s) and s != '0' * n


def encode(obj):
    return json.dumps(obj, sort_keys=True, separators=(',', ':'), allow_nan=False).encode()


def unique(pairs):
    obj = dict(pairs)
    require(len(obj) == len(pairs), 'DUPLICATE_KEY')
    return obj


def decode(data):
    return json.loads(data, object_pairs_hook=unique, parse_constant=lambda _: require(False, 'JSON'))


def checked(path, mode=0o600):
    st = path.lstat()
    require(path.is_absolute() and path.resolve(strict=True) == path and st.st_uid == os.geteuid() and
            not any(os.path.lexists(p/'.git') for p in path.parents) and
            (st.st_mode == stat.S_IFDIR | 0o700 if mode is None else
             stat.S_ISREG(st.st_mode) and st.st_nlink == 1 and stat.S_IMODE(st.st_mode) == mode), 'PRIVATE_FILE')
    return st


@contextlib.contextmanager
def opened(path, mode):
    st = checked(path, mode)
    with open(path, 'rb', opener=lambda p, f: os.open(p, f | os.O_NOFOLLOW | os.O_NONBLOCK)) as f:
        require(os.path.samestat(st, os.fstat(f.fileno())), 'FILE_CHANGED')
        yield f, st.st_size
        current = checked(path, mode)
        require(os.path.samestat(st, current) and current.st_ctime_ns == st.st_ctime_ns, 'FILE_CHANGED')


def read(path, limit=4 << 20):
    with opened(path, 0o600) as (f, size):
        require(0 < size <= limit, 'FILE_SIZE')
        raw = f.read(size + 1)
        require(len(raw) == size, 'FILE_CHANGED')
        return raw


def run(*argv, data=b'', timeout=90, **options):
    result = subprocess.run(argv, input=data, capture_output=True, timeout=timeout, **options)
    require(result.returncode == 0, 'COMMAND_FAILED')
    return result.stdout


def pinned(path, expected, *args, mode=0o700, cwd=None, timeout=90):
    with opened(path, mode) as (f, _):
        require(f.read(4) == b'\x7fELF', 'TOOL')
        f.seek(0)
        require(hashlib.file_digest(f, 'sha256').hexdigest() == expected, 'TOOL_PIN')
        fd = f.fileno()
        return run(str(path), *args, executable='/proc/self/fd/%d' % fd, pass_fds=(fd,), env={}, cwd=cwd, timeout=timeout)


def fresh(at, now):
    require(type(at) is int and 0 < at <= now < at + DAY, 'STALE_RECEIPT')


def control(root, plan, now):
    # Only the actual M1-54 forward receipt has both attachments and the phone
    # step. The independently approved raw pin covers the exact observation.
    require(plan['decision'] == DECISION and ('**Owner decision:** `' + DECISION + '`') in
            (HERE.parents[1]/'web/DESIGN.md').read_text(), 'SECTION_6')
    folder = root/'control'
    checked(folder, None)
    raw = read(folder/'observations.json')
    receipt = decode(raw)
    original, outside = read(folder/'plan.json'), read(folder/'outside.json')
    cp = decode(original)
    require(sha(raw) == plan['control_sha256'] and not os.path.lexists(folder/'rollback.json') and
            receipt.keys() == {'plan', 'revision', 'observed_at_ms', 'steps', 'phone_evidence', 'outside'} and
            receipt['steps'] == FORWARD and receipt['plan'] == sha(original) and digest(cp['binary']) and
            receipt['revision'] == cp['revision'] == plan['projects']['darkfactory']['sha'] and
            receipt['phone_evidence'] == sha(read(folder/'phone.evidence')) and
            receipt['outside'] == sha(outside), 'M1_54')
    hub = cp['before']['hub']['pins']
    challenge = decode(read(folder/'challenge.json'))
    require(digest(challenge['nonce'], 32) and challenge == dict(host=hub['host'], ip=hub['ip'], control=cp['control'],
            nonce=challenge['nonce']) and decode(outside) == dict(challenge, dns='nxdomain', tcp='denied'), 'M1_54')
    fresh(receipt['observed_at_ms'], now)
    return receipt, cp['binary']


def book(case, binary):
    if case is None:
        db = HOME/'.local/state/df3-live/book.db'
        checked(db.parent, None)
        checked(db)
        tool = HOME/'.local/bin/dfc'
        mode = stat.S_IMODE(tool.lstat().st_mode)
        require(mode in (0o700, 0o750, 0o755), 'CONTROLLER')
        def dfc(*args):
            return decode(pinned(tool, binary, *args, '--book', db, '--json', mode=mode))
        verify, status = dfc('book', 'verify'), dfc('status')
        with contextlib.closing(sqlite3.connect(db.as_uri() + '?mode=ro', uri=True)) as conn:
            conn.execute('PRAGMA trusted_schema=OFF')
            (fmt, seq, head, at, raw), = conn.execute('SELECT format,seq,head_sha256,updated_at_ms,state_json FROM book_state')
    else:
        verify, status = case['verify'], case['status']
        fmt, seq, head, at, raw = 1, status['seq'], status['head'], status['at_ms'], case['state'].encode()
    # Bind private journal details to the same verified projection as status.
    h = hashlib.sha256()
    for field in (str(fmt).encode(), str(seq).encode(), head.encode(), str(at).encode(), raw):
        h.update(len(field).to_bytes(8, 'big') + field)
    require(verify['ok'] is True and verify['format'] == fmt == 1 and digest(head) and
            verify['seq'] == seq == status['seq'] > 0 and status['at_ms'] == at and
            verify['head_sha256'] == head == status['head'] and verify['state_sha256'] == h.hexdigest() and
            verify['proofs'] == verify['green_proofs'] == len(status['proofs']), 'BOOK_PARITY')
    projects = unique([(p['id'], p['publish']) for p in status['projects']])
    require(projects.keys() == ACTIONS.keys() | {'optimization', 'personal-intel'} and
            all(v is (k in ACTIONS) for k, v in projects.items()), 'ENROLLMENT')
    return head, decode(raw)['state'], unique([(p['id'], p) for p in status['proofs']]), unique([(t['id'], t) for t in status['tasks']])


def probe(folder, smoke, project, pin, proof, binary, enrollment):
    checked(folder, None)
    target, binding = read(folder/'site.json', 65536), read(folder/'binding.json', 65536)
    site, b = decode(target), decode(binding)
    s, action = proof['SHA'], ACTIONS[project]
    artifacts = site['artifacts']
    primary = artifacts[site['primary']]
    require(sha(target) == pin['manifest'] and sha(binding) == site['binding_sha256'] and
            b['project'] == project and b['id'] == enrollment['release_binding'] and b['branch'] == proof['Branch'] and
            digest(b['lastverified'], 40) and b['lastverified'] == proof['Base'] != s and b['artifacts'].keys() == artifacts.keys() and
            b['visibility'] == ('private' if project == 'armwrestling-world-model' else 'public') and
            site['candidate'] == s and site['task'] == proof['Task'] and site['attempt'] == proof['AttemptID'] and
            site['tools'].keys() == {'observe', 'checks', action} and digest(b['sha256']['smoke']) and
            site['primary'] != site['revision'] and artifacts[site['revision']] == sha((s + '\n').encode()) and
            all(digest(d) for d in artifacts.values()) and (project != 'darkfactory' or primary == binary) and
            not os.path.lexists(folder/'restore.json'), 'SITE_BINDING')
    if smoke is None:
        # Re-observe only a completed journaled release. The measured M1-42
        # hook rechecks visibility, live action and ALL installed bytes twice.
        output = pinned(folder/'smoke', b['sha256']['smoke'], action, s, cwd=folder, timeout=enrollment['smoke_timeout_seconds'])
    else:
        # Replay only the action's wire response. Even in isolation measure
        # separate installed files; a SHA marker alone does not suffice.
        installed = folder.parents[1]/'installed'/project
        checked(installed, None)
        require(smoke[project]['action'] == action and all(Path(p).is_relative_to(installed) and
                sha(read(Path(p))) == expected for p, expected in artifacts.items()), 'INSTALLATION')
        output = smoke[project]['output'].encode()
    require(output == (s + '\n').encode() and read(folder/'site.json') == target and read(folder/'binding.json') == binding,
            'INSTALLED_SMOKE')
    return dict(action=action, visibility=b['visibility'], primary=primary,
                artifacts_sha256=sha(encode(artifacts)), smoke_sha256=sha(output))


def matrix(root, case, smoke, plan, binary, now, registry):
    require(case is None or isinstance(smoke, dict) and smoke.keys() == ACTIONS.keys(), 'MISSING_SMOKE')
    head, state, proofs, tasks = book(case, binary)
    sites = HOME/'.config/df/release-bindings' if case is None else root/'sites'
    checked(sites, None)
    result = {}
    for project, pin in plan['projects'].items():
        ident, s = pin['proof'], pin['sha']
        require(pin.keys() == {'proof', 'sha', 'manifest'} and digest(s, 40) and digest(pin['manifest']) and
                re.fullmatch('P[1-9][0-9]*', ident), 'PROJECT_PIN')
        require(ident in proofs and ident in state['Proofs'], 'MISSING_VERIFIED')
        row, p = proofs[ident], state['Proofs'][ident]
        t = tasks[p['Task']]
        # published is release.Verified, NOT accepted (release.Green). Also
        # exclude historical pre-journal proofs and superseded smoke results.
        require(row['accepted'] is True and row['published'] is True and row['task'] == p['Task'] and
                t['project'] == project and t['status'] == 'done' and t['release'] == 'verified_in_book' and
                t['role'] in ('release', 'recovery') and t['sha'] == row['sha'] == p['SHA'] == s and
                p['ID'] == ident and p['AttemptID'] and p['L2'] and p['L2'] == row['l2'] and not p.get('L2Skipped') and
                p['Branch'] == ('master' if project == 'music-restoration' else 'main') and
                all(p[k] == s for k in ('Merge', 'Push', 'CI', 'Deploy', 'Smoke')) and
                p['Failed'] == p['Rollback'] == '' and not p.get('RollbackCommit') and not p.get('FailureDigest'), 'NOT_VERIFIED')
        steps = (v for v in state['ReleaseSteps'].values() if v['Project'] == project)
        step = max(steps, key=lambda v: v['At'], default=None)
        require(step and step['Stage'] == 'smoke' and step['Outcome'] == 'ok' and step['At'] < p['At'] and
                step['Task'] == p['Task'] and step['AttemptID'] == p['AttemptID'] and step['SHA'] == s and
                step['TargetManifestSHA256'] == pin['manifest'] and digest(step['EvidenceSHA256']) and
                step['Observed'] == dict(Local=s, Remote=s, Deployed=s), 'LATEST_SMOKE')
        fresh(step['At'], now)
        fresh(p['At'], now)
        installed = probe(sites/project, smoke, project, pin, p, binary, registry[project])
        result[project] = dict(pin, **installed, branch=p['Branch'], task=p['Task'], attempt=p['AttemptID'],
                               stages={k: p[k] for k in ('Merge', 'Push', 'CI', 'Deploy', 'Smoke')},
                               journal_smoke=step['EvidenceSHA256'], smoke_at_ms=step['At'], verified_at_ms=p['At'])
    if case is None:
        require(book(None, binary)[0] == head, 'BOOK_CHANGED')
    return head, result


PROMOTER = re.compile(r'(?i)df-(?:hub-github|armwrestling|auto)-promote|\bpromot(?:e|er)\b|\bgit\s+push\b')
PREVIEW = re.compile(r'(?i)df-web-(?:proto-preview|v21-preview-7321|v21-audit)|\b7321\b')
KINDS = ('.service', '.timer', '.path', '.socket')
CONTROLLERS = {'df-daemon.service', 'df3-daemon.service'}
PROPS = ('Id,Names,LoadState,ActiveState,SubState,UnitFileState,FragmentPath,DropInPaths,Triggers,TriggeredBy,'
         'NeedDaemonReload,ExecCondition,ExecStartPre,ExecStart,ExecStartPost,ExecStop,ExecStopPost,RequiredBy,WantedBy')


def ctl(*args):
    return run('/usr/bin/systemctl', '--user', '--no-pager', '--plain', '--no-legend', '--full', '--all', *args).decode()


def disk_units():
    # Also see orphan drop-ins, dangling aliases and enablement links not
    # represented in a loaded manager. Never follow or export their contents.
    paths = run('/usr/bin/systemd-analyze', '--user', 'unit-paths').decode().splitlines()
    require(paths and all(Path(p).is_absolute() for p in paths), 'UNIT_PATHS')
    for path in map(Path, paths):
        if not path.exists():
            continue
        for item in path.iterdir():
            if item.name.endswith(KINDS):
                yield item.name, item
            elif item.name.endswith(('.d', '.wants', '.requires')) and item.is_dir():
                require(not item.is_symlink(), 'LINKED_UNIT_DIRECTORY')
                for child in item.iterdir():
                    if child.name.endswith('.conf') or child.name.endswith(KINDS):
                        yield item.name[:-2] if item.name.endswith('.d') else child.name, child


def collect():
    files, loaded = ctl('list-unit-files'), ctl('list-units')
    names = {line.split()[0] for text in (files, loaded) for line in text.splitlines()}
    names = sorted(n for n in names if n.endswith(KINDS) and '@.' not in n)
    blocks = [ctl('show', '--property=' + PROPS, '--', *names[i:i+64]).strip() for i in range(0, len(names), 64)]
    disk = []
    for unit, path in disk_units():
        if path.is_symlink():
            raw = os.fsencode(os.readlink(path))
        else:
            st = path.lstat()
            require(stat.S_ISREG(st.st_mode) and st.st_size <= 1 << 20, 'UNIT_FRAGMENT')
            raw = path.read_bytes()
        text = str(path) + '\n' + raw.decode(errors='replace')
        disk.append([unit, bool(PROMOTER.search(text)), bool(PREVIEW.search(text)), sha(raw)])
    cron = subprocess.run(['/usr/bin/crontab', '-l'], capture_output=True, timeout=10, env=dict(os.environ, LC_ALL='C'))
    require(cron.returncode == 0 or cron.returncode == 1 and re.fullmatch(rb'no crontab for [^\s]+\n?', cron.stderr), 'CRON')
    started = ctl('show', '--property=UserspaceTimestampMonotonic', '--value').strip()
    require(started.isdecimal() and int(started) > 0, 'MANAGER')
    return dict(machine=sha(Path('/etc/machine-id').read_bytes()),
                manager=sha(Path('/proc/sys/kernel/random/boot_id').read_bytes() + started.encode()),
                files=files, loaded=loaded, timers=ctl('list-timers'), failed=ctl('list-units', '--failed'),
                show='\n\n'.join(blocks), disk=disk, cron=cron.stdout.decode(),
                processes=run('/usr/bin/ps', '-ww', '-u', str(os.geteuid()), '-o', 'comm=,args=').decode(),
                listener=run('/usr/bin/ss', '-Hlnptu', 'sport = :7321').decode(),
                routes=run('/usr/bin/tailscale', 'serve', 'status', '--json').decode())


def inventory(raw):
    require(digest(raw['machine']) and digest(raw['manager']) and raw['processes'].strip() and raw['failed'] == '',
            'HOST_OR_CONSUMER_FAILURE')
    require(not PROMOTER.search(raw['processes'] + '\n' + raw['cron']) and not PREVIEW.search(raw['cron']), 'EXTERNAL_TRIGGER')
    files, loaded = {}, {}
    for text, target in ((raw['files'], files), (raw['loaded'], loaded)):
        for line in text.splitlines():
            name, state, *rest = line.split()
            require(name not in target, 'DUPLICATE_UNIT')
            target[name] = state if target is files else (state, rest[0], rest[1])
        require(target, 'EMPTY_INVENTORY')
    listed = files.keys() | loaded.keys()
    names = {n for n in listed if n.endswith(KINDS)}
    shown, rows, promoters, previews, controllers = set(), [], set(), set(), set()
    for name in listed - names:
        require(not PROMOTER.search(name), 'PROMOTER_TRIGGER')
    for block in raw['show'].strip().split('\n\n'):
        # ExecStart can occur more than once on an unrelated oneshot. Search
        # the complete block, but only parse single-valued unit metadata.
        row = unique([line.split('=', 1) for line in block.splitlines() if not line.startswith('Exec')])
        aliases = {row['Id'], *row['Names'].split()}
        related = aliases | set(row['Triggers'].split()) | set(row['TriggeredBy'].split())
        require(row['Id'] and aliases & names and row['LoadState'] and row['ActiveState'], 'INCOMPLETE_SHOW')
        shown.update(aliases)
        if aliases & CONTROLLERS and row['ActiveState'] != 'inactive':
            controllers.update(aliases & CONTROLLERS)
        rows.append((aliases, related, row))
        if PROMOTER.search(block):
            promoters.update(aliases)
        if PREVIEW.search(block):
            previews.update(aliases)
    require({n for n in names if '@.' not in n} <= shown, 'INCOMPLETE_SHOW')
    # list-timers --all may also list a dead, masked timer. It must be
    # accounted for by show, not just absent from the active timer list.
    timers = [set(w for w in line.split() if w.endswith(KINDS)) for line in raw['timers'].splitlines()]
    for timer in timers:
        require(any(n.endswith('.timer') for n in timer) and timer <= shown, 'INCOMPLETE_TIMER')
    for name, promoter, preview, checksum in raw['disk']:
        require(digest(checksum) and type(promoter) is bool and type(preview) is bool, 'FRAGMENT')
        names.add(name)
        if promoter:
            promoters.add(name)
        if preview:
            previews.add(name)
    edges = [related for _, related, _ in rows] + timers
    for group, pattern in ((promoters, PROMOTER), (previews, PREVIEW)):
        group.update(n for n in names if pattern.search(n))
        # Follow aliases and both directions of activation transitively. Keep
        # names even if their association disappears on daemon-reload.
        previous = -1
        while previous != len(group):
            previous = len(group)
            for related in edges:
                if related & group:
                    group.update(related)
    targets = promoters | previews
    require(promoters <= shown, 'PROMOTER_TRIGGER')
    drained, units = True, {}
    for aliases, _, row in rows:
        if not aliases & targets:
            continue
        name = row['Id']
        state = (row['LoadState'], row['ActiveState'], row['SubState'])
        require(row['NeedDaemonReload'] == 'no' and loaded.get(name, state) == state and
                files.get(name, row['UnitFileState']) == row['UnitFileState'], 'RELOAD_REQUIRED')
        units[name] = dict(aliases=sorted(aliases), state=state, enablement=row['UnitFileState'],
                           triggers=row['Triggers'], triggered_by=row['TriggeredBy'],
                           fragment=sha(row['FragmentPath'].encode()), drop_ins=sha(row['DropInPaths'].encode()))
        dead = row['ActiveState'] == 'inactive' and row['SubState'] == 'dead'
        if aliases & promoters:
            require(dead and row['LoadState'] == row['UnitFileState'] == 'masked', 'PROMOTER_NOT_FROZEN')
        elif not row['Id'].endswith('.service'):
            drained &= dead and row['UnitFileState'] in ('disabled', 'masked', 'static', '')
    backups = sorted({checksum for name, _, _, checksum in raw['disk'] if name in targets})
    routes = decode(raw['routes'])
    require(routes is None or isinstance(routes, dict), 'ROUTES')
    residual = any(PREVIEW.search(raw[k]) for k in ('processes', 'timers', 'routes', 'loaded', 'files'))
    return dict(machine=raw['machine'], manager=raw['manager'], inventory_sha256=sha(encode(raw)),
                names=sorted(names | shown), targets=sorted(targets), controllers=sorted(controllers),
                units=units, backups=backups, drained=drained,
                listener=bool(raw['listener'].strip()), residual=residual)


def snapshot(root, plan, case, phase, script):
    if case is not None:
        stage = case['stages'].pop(0)
        require(stage['name'] == phase and stage['hosts'].keys() == ROLES, 'PHASE_ORDER')
        return stage['at_ms'], {k: inventory(v) for k, v in stage['hosts'].items()}, stage['smoke']
    hosts = {'worker': inventory(collect())}
    for role in sorted(ROLES - {'worker'}):
        dest = plan['nodes'][role]['target']
        require(re.fullmatch(r'[a-z_][a-z0-9_-]*@[a-zA-Z0-9][a-zA-Z0-9.-]*', dest), 'SSH_TARGET')
        hosts[role] = decode(run('/usr/bin/ssh', '-F', '/dev/null', '-oBatchMode=yes', '-oStrictHostKeyChecking=yes',
                                 '-oGlobalKnownHostsFile=/dev/null', '-oUserKnownHostsFile=' + str(root/'known_hosts'),
                                 '-oConnectTimeout=8', '--', dest, '/bin/bash', '-p', '-s', '--', '--inspect', data=script))
    return time.time_ns() // 1_000_000, hosts, None


def save(root, phase, evidence, lock):
    with (root/(phase + '.json')).open('xb') as out:
        out.write(encode(evidence))
        out.flush()
        os.fsync(out.fileno())
    os.fsync(lock)


def confirm(message):
    with open('/dev/tty', 'w') as prompt, open('/dev/tty') as tty:
        print(message, 'Type yes to verify:', end=' ', file=prompt, flush=True)
        require(tty.readline() == 'yes\n', 'NOT_CONFIRMED')


def gate(root, pin, case, registry, lock):
    raw = read(root/'plan.json')
    require(sha(raw) == pin, 'PLAN_PIN')
    plan = decode(raw)
    require(plan.keys() == {'decision', 'control_sha256', 'projects', 'nodes', 'known_hosts'} and
            plan['projects'].keys() == ACTIONS.keys() and plan['nodes'].keys() == ROLES and
            len({v['machine'] for v in plan['nodes'].values()}) == len(ROLES) and
            sha(read(root/'known_hosts')) == plan['known_hosts'], 'PLAN')
    script = None
    if case is None:
        require(re.fullmatch(r'/[A-Za-z0-9_./-]+', str(root)) and not os.path.lexists(root/'offline.json') and
                not any(os.path.lexists(root/(phase + '.json')) for phase in PHASES), 'REPLAY')
        require(run('/usr/bin/git', '-C', HERE, 'rev-parse', 'HEAD').decode().strip() == plan['projects']['darkfactory']['sha'] and
                not run('/usr/bin/git', '-C', HERE, 'status', '--porcelain'), 'REVISION')
        script = (HERE/'retire-units.sh').read_bytes()
        confirm('D-116 approved, new publications held, all prior masks, fragments and consumers archived?')
    previous, tracked, managers, backups, records = 0, {}, {}, {}, {}
    for phase in PHASES:
        require(sha(read(root/'known_hosts')) == plan['known_hosts'], 'HOST_KEYS')
        at, hosts, smoke = snapshot(root, plan, case, phase, script)
        require(type(at) is int and at > previous, 'STALE_SNAPSHOT')
        previous = at
        for role, host in hosts.items():
            require(host['machine'] == plan['nodes'][role]['machine'], 'WRONG_HOST')
            require(not host['controllers'] or role == 'worker' and host['controllers'] == ['df3-daemon.service'], 'DUPLICATE_PUBLISHER')
            if phase == 'before':
                tracked[role] = set(host['targets'])
                managers[role] = host['manager']
                backups[role] = set(host['backups'])
            else:
                require((host['manager'] != managers[role]) == (phase == 'restarted'), 'RESTART')
                if phase == 'drained':
                    require(host['drained'] and set(host['targets']) == tracked[role] and
                            set(host['backups']) <= backups[role], 'TRIGGER_OR_DRIFT')
            if phase in ('retired', 'restarted'):
                require(not host['listener'] and not host['residual'] and not host['targets'] and
                        not tracked[role].intersection(host['names']), 'UNIT_OR_PORT_REMAINS')
            del host['names']
        for checksum in set.union(*backups.values()):
            checked(root/'backups', None)
            require(digest(checksum) and sha(read(root/'backups'/checksum)) == checksum, 'BACKUP')
        receipt, binary = control(root, plan, at)
        head, projects = matrix(root, case, smoke, plan, binary, at, registry)
        if case is None:
            now = time.time_ns() // 1_000_000
            require(control(root, plan, now) == (receipt, binary), 'M1_54')
            for row in projects.values():
                fresh(row['smoke_at_ms'], now)
        require(raw == read(root/'plan.json') and sha(read(root/'known_hosts')) == plan['known_hosts'], 'PLAN_CHANGED')
        evidence = dict(phase=phase, at_ms=at, plan=pin, book_head=head, projects=projects, hosts=hosts,
                        decision=DECISION, control_sha256=plan['control_sha256'], control=receipt, prior=records.copy())
        if case is None:
            # Durable attachment BEFORE the first retirement instruction, not
            # a best-effort receipt after the comparison has disappeared.
            save(root, phase, evidence, lock)
            records[phase] = sha(encode(evidence))
            require(all(sha(read(root/(name + '.json'))) == value for name, value in records.items()), 'EVIDENCE_CHANGED')
            if phase == 'before':
                confirm('Only disable/stop approved timers, paths and sockets; drain triggers. Keep services and masks.')
            elif phase == 'drained':
                confirm('Stop services, withdraw preview routes, archive approved units/links/drop-ins, daemon-reload.')
            elif phase == 'retired':
                confirm('Perform controlled user-manager restarts on all four nodes under freeze; check consumers.')
    require(case is None or not case['stages'], 'EXTRA_SNAPSHOT')
    print(encode(dict(mode='LIVE' if case is None else 'OFFLINE NOT LIVE', phases=PHASES, publishers=len(projects),
                      decision=evidence['decision'], control_sha256=evidence['control_sha256'], evidence_sha256=sha(encode(evidence)))).decode())


def main(args):
    if args == ['--inspect']:
        require(not sys.stdout.isatty(), 'PRIVATE_OUTPUT')
        print(encode(inventory(collect())).decode())
        return
    overlay = decode((HERE/'fleet-prod.json').read_bytes())['activation']['projects']
    require({k: v['smoke_cmd'] for k, v in overlay.items()} == ACTIONS and
            all(v['publish'] is True and v['verify_remote'] is True for v in overlay.values()), 'REGISTRY')
    if args == ['--self-test']:
        require(all(PROMOTER.search(n) for n in ('df-hub-github-promote.timer', 'df-armwrestling-promote.service')) and
                all(PREVIEW.search(n) for n in ('df-web-proto-preview', 'df-web-v21-preview-7321', 'df-web-v21-audit.service')) and
                DECISION in (HERE.parents[1]/'web/DESIGN.md').read_text(), 'SELF_TEST')
        print('OFFLINE self-test: enrollment, decision and unit registry only; NOT LIVE')
        return
    require(len(args) == 3 and args[0] in ('--offline', '--live') and digest(args[2]), 'ARGUMENTS')
    root = Path(args[1])
    checked(root, None)
    lock = os.open(root, os.O_DIRECTORY | os.O_NOFOLLOW)
    fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
    case = decode(read(root/'offline.json', 32 << 20)) if args[0] == '--offline' else None
    require(args[0] == '--live' or isinstance(case, dict), 'OFFLINE_INPUT')
    gate(root, args[2], case, overlay, lock)


try:
    main(sys.argv[2:])
except Exception:
    # Never forward commands, addresses, private paths, proof bodies or logs.
    require(False, 'INVALID_OR_MISSING_EVIDENCE')
PY
