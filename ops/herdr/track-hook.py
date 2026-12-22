#!/usr/bin/env -S python3 -IB
"""hc-space v4.2 adapter. No task text or child argv enters a track record.

Provision ~/.config/darkfactory/track.json (0600) with absolute `fleet` and
`book`, or `fleet`, `bridge` and `track_key_file`; optional `spool_dir`.
The fleet is the private dfc manifest (flat or policy-nested projects). Core
need not forward any client environment: both sides use this same enrollment.
The reporter is ~/.local/bin/dfc. Only dfc owns the start/finish spool.
Run the installed track-hook.py reconcile on a timer. Circuit envelopes use
only the restricted loopback grant and the existing pending-escalations file.
"""
from contextlib import contextmanager
import fcntl
import hashlib
import hmac
import http.client
import json
import os
from pathlib import Path
import re
import secrets
import stat
import subprocess
import sys
import tempfile
import time
import uuid
from urllib.parse import urlsplit

HOME = Path.home()
INTENTS = HOME / '.local/state/herdr-core/track-intents'
PROJECT = re.compile(r'[a-z0-9][a-z0-9_-]{0,63}')
KINDS = {'research', 'colab', 'benchmark', 'experiment'}
OPAQUE = re.compile('[0-9a-f]{32}')
GRACE_MS = 30_000
THRESHOLD = 3
# Only values selected by build_parameterized_launch, never user task args.
# The Book uses canonical seat names; keep resolved CLI aliases privately.
SEATS = {
    ('pi', 'openai', 'gpt-6.3-astra'): ('pi', 'openai', 'gpt-6.3-astra'),
    ('pi', 'openai', 'gpt-6.3-astra-persistent'): ('pi', 'openai', 'gpt-6.3-astra'),
    ('pi', 'opencode-go', 'deepseek-v4.1-flash'): ('opencode-go', 'deepseek', 'deepseek-v4.1-flash'),
    ('codex', 'codex', 'gpt-6.3-astra'): ('codex', 'openai', 'gpt-6.3-astra'),
}
for backend in ('pi', 'agy'):
    for name in ('gemini-4-neon', 'gemini-helium'):
        for source in (('google', 'google-ai-ultra') if backend == 'pi' else ('agy',)):
            SEATS[backend, source, name] = backend, 'google', name
    for name in ('claude-opus-5.5', 'claude-opus-5-5'):
        source = 'anthropic' if backend == 'pi' else 'agy'
        SEATS[backend, source, name] = backend, 'anthropic', 'claude-opus-5.5'


def require(condition):
    if not condition:
        raise ValueError('TRACK_INVALID')


def unique(pairs):
    result = dict(pairs)
    require(len(result) == len(pairs))
    return result


def private(path, directory=False):
    require(path.is_absolute() and path.resolve(strict=True) == path)
    st = path.lstat()
    require(st.st_uid == os.geteuid())
    if directory:
        require(st.st_mode == stat.S_IFDIR | 0o700)
    else:
        require(st.st_mode == stat.S_IFREG | 0o600 and st.st_nlink == 1)


def read_private(path):
    private(path)
    with open(path, 'rb', opener=lambda p, flags: os.open(p, flags | os.O_NOFOLLOW | os.O_NONBLOCK)) as f:
        st = os.fstat(f.fileno())
        require(st.st_mode == stat.S_IFREG | 0o600 and st.st_uid == os.geteuid() and st.st_nlink == 1)
        raw = f.read((2 << 20) + 1)
    require(0 < len(raw) <= 2 << 20)
    return raw


def document(path):
    return json.loads(read_private(path), object_pairs_hook=unique)


def enrollment(path):
    raw = read_private(path)
    if raw.lstrip().startswith(b'{'):
        data = json.loads(raw, object_pairs_hook=unique)
    else:
        import yaml

        class FleetLoader(yaml.SafeLoader):
            def construct_mapping(self, node, deep=False):
                return unique(self.construct_pairs(node, deep))

        data = yaml.load(raw, Loader=FleetLoader)
    projects = {}
    for entry in data['projects']:
        policy = entry.get('policy') or entry
        project = policy['project']
        require(PROJECT.fullmatch(project) and project not in projects)
        require(entry.get('project', project) == project)
        repo = Path(policy['repo'])
        require(repo.is_absolute() and repo.resolve() == repo)
        require(entry.get('repo', str(repo)) == str(repo))
        projects[project] = (repo, entry.get('spool'))
    return projects


def git_identity(cwd):
    # Never attribute a different clone by its basename, or follow inherited
    # Git directory overrides into a controller's checkout.
    env = {'PATH': '/usr/bin:/bin', 'GIT_CONFIG_GLOBAL': '/dev/null', 'GIT_CONFIG_NOSYSTEM': '1',
           'GIT_CEILING_DIRECTORIES': str(HOME)}
    git = ['git', '-C', str(cwd)]
    result = subprocess.run([*git, 'rev-parse', '--path-format=absolute', '--show-toplevel',
                             '--git-common-dir'], env=env, timeout=4, capture_output=True, text=True)
    if result.returncode:
        require('not a git repository' in result.stderr)
        return None
    root, common = result.stdout.splitlines()
    # A hand-written .git pointer is not a registered linked worktree.
    trees = subprocess.run([*git, 'worktree', 'list', '--porcelain', '-z'], env=env,
                           timeout=4, check=True, capture_output=True)
    require(b'worktree ' + os.fsencode(root) in trees.stdout.split(b'\0'))
    return Path(root).resolve(strict=True), Path(common).resolve(strict=True)


def resolve(host, projects, cwd, explicit):
    identity = git_identity(cwd)
    if not identity:
        require(explicit in projects)
        return explicit
    root, common = identity
    require(root == Path(host['derive_worktree_root'](cwd)))
    slug = host['derive_repo_slug'](cwd)
    matches = []
    for project, (repo, _) in projects.items():
        if not repo.is_dir():
            continue
        if repo == root or repo.name == slug or (repo / '.git').is_file():
            enrolled = git_identity(repo)
            if enrolled == (repo, common):
                matches.append(project)
    require(len(matches) == 1 and explicit in (None, matches[0]))
    return matches[0]


def proc(pid):
    require(type(pid) is int and pid > 0)
    fields = Path(f'/proc/{pid}/stat').read_bytes().rsplit(b')', 1)[1].split()
    if fields[0] == b'Z':
        raise ProcessLookupError()
    return int(fields[1]), int(fields[19])


def controller_owned(host, project, spool, cwd):
    """Match runtime/{core,herdr,cli}.go, including the private .terminal
    receipt. A copied label, run ID, or an unrelated live tab is not a grant.
    Never read a proof from the environment or submit to a receipt socket.
    """
    run = os.environ.get('DF_RUN_ID') or os.environ.get('DF3_RUN_ID')
    if not spool or not run or not re.fullmatch('[a-z0-9_-]{1,32}', run):
        return False
    try:
        require(all(os.environ.get(k, run) == run for k in ('DF_RUN_ID', 'DF3_RUN_ID')))
        base = Path(spool)
        private(base, directory=True)
        ticket = document(base / run)
        binding = document(base / (run + '.terminal'))
        job, launch = ticket['Job'], ticket['Terminal']
        pid, address = binding['PID'], binding['Address']
        require(job['Project'] == project and job['ID'] == run and pid > 1 and address)
        require(Path(job['Tree']) == Path(launch['Dir']) == Path(host['derive_worktree_root'](cwd)))
        pid_dir = Path(launch['Root']) if launch.get('Machine') else base
        private(pid_dir, directory=True)
        require(read_private(pid_dir / (run + '.pid')) == str(pid).encode())
        ancestor = os.getppid()
        while ancestor > 1 and ancestor != pid:
            ancestor = proc(ancestor)[0]
        require(ancestor == pid)
        ticks = proc(pid)[1]
        ok, info = host['HerdrClient']().get(address)
        require(ok and info['address'] == address and info['pid'] == pid and info['state'] == 'live')
        require(info['name'] == run and info['cwd'] == launch['Dir'] and info['argv'] == launch['Argv'])
        labels = info['labels']
        prefix, = {k.split('.')[0] for k in labels if k.startswith(('df.', 'df3.'))}
        require(ticket['Nonce'])
        want = {'task': job['Task'], 'role': job['Role'], 'agent': job['Seat']['Provider'],
                'run': hashlib.sha256(ticket['Nonce'].encode()).hexdigest()}
        if job.get('Profile'):
            want['profile'] = job['Profile']
        if launch.get('Mode'):
            want['mode'] = launch['Mode']
        require(all(v and labels.get(prefix + '.' + k) == v for k, v in want.items()))
        require(labels['herdr.space'] == labels['space'] == ticket['Space'] and labels['herdr.tab'] == launch['Tab'])
        return ticks == proc(pid)[1]
    except (OSError, ValueError, TypeError, KeyError, IndexError):
        return False


class Reporter:
    def __init__(self):
        cfg = document(HOME / '.config/darkfactory/track.json')
        self.fleet = Path(cfg.pop('fleet'))
        self.binary = HOME / '.local/bin/dfc'
        st = self.binary.lstat()
        require(stat.S_ISREG(st.st_mode) and st.st_uid in (0, os.geteuid()) and
                not st.st_mode & 0o022 and os.access(self.binary, os.X_OK))
        spool = cfg.pop('spool_dir', None)
        self.local = set(cfg) == {'book'}
        if self.local:
            target = cfg['book']
            self.args = ['--book', target, '--fleet', str(self.fleet)]
        else:
            require(set(cfg) == {'bridge', 'track_key_file'})
            address = re.fullmatch(r'https?://(?:127\.0\.0\.1|\[::1\]):([0-9]{1,5})', cfg['bridge'])
            require(address and 0 < int(address[1]) <= 65535)
            self.bridge = urlsplit(cfg['bridge'])
            target = cfg['track_key_file']
            self.args = ['--bridge', cfg['bridge'], '--track-key-file', target]
        self.target = Path(target)
        self.spool = Path(spool or target + '.track')
        self.args.extend(['--spool-dir', str(self.spool)])
        self.key = hashlib.sha256(json.dumps(self.args).encode()).hexdigest()

    def preflight(self, project):
        # Conservative pre-spawn guard. dfc performs the authoritative locked
        # admission and physically reserves finish space at start.
        if self.local:
            private(self.target)
            private(self.target.parent, directory=True)
            require(self.target.stat().st_size and os.access(self.target, os.W_OK))
        else:
            allowed = document(self.target)['projects']
            require(isinstance(allowed, list) and project in allowed and len(set(allowed)) == len(allowed))
        private(self.spool.parent, directory=True)
        require(os.access(self.spool.parent, os.W_OK | os.X_OK))
        count = 0
        if self.spool.exists() or self.spool.is_symlink():
            private(self.spool, directory=True)
            for name in ('start', 'reserve', 'finish', 'quarantine', '.locks', '.local-key'):
                path = self.spool / name
                if path.exists() or path.is_symlink():
                    private(path, directory=not name.startswith('.'))
                    if name in ('start', 'reserve', 'finish'):
                        count += len(os.listdir(path))
        fs = os.statvfs(self.spool.parent)
        require((count + 2) * 20480 <= 64 << 20 and fs.f_bavail * fs.f_frsize >= 3 * 20480)

    def submit(self, track, phase):
        require(self.key == track['target'])
        body = track[phase]
        result = subprocess.run([self.binary, 'track', phase, '--write', '--project', body['project'],
                                 '--input', '-', '--json', *self.args], input=json.dumps(body).encode(),
                                env={'HOME': str(HOME), 'PATH': '/usr/bin:/bin'}, capture_output=True, timeout=2)
        require(result.returncode == 0 and len(result.stdout) <= 1024)
        ack = json.loads(result.stdout, object_pairs_hook=unique)
        require(set(ack) == {'id', 'phase', 'duplicate', 'status'} and type(ack['duplicate']) is bool)
        require(ack['id'] == body['id'] and ack['phase'] == phase)
        allowed = {'pending', body.get('status', 'running')}
        if phase == 'start' and ack['duplicate']:
            allowed.update(('ok', 'failed', 'infra_failed', 'cancelled', 'unknown'))
        require(ack['status'] in allowed)
        return ack['status']

    def circuit_request(self, item):
        # All fields are bounded ASCII or exact integers; sorted compact JSON
        # is the v1 canonical representation for this closed schema.
        require(not self.local and item['target'] == self.key)
        record = item['circuit']
        require(set(record) == {'id', 'track_id', 'project', 'attempts'} and
                OPAQUE.fullmatch(record['id']) and OPAQUE.fullmatch(record['track_id']) and
                type(record['attempts']) is int and record['attempts'] == THRESHOLD and
                PROJECT.fullmatch(record['project']))
        grant = document(self.target)
        require(set(grant).issubset({'reporter_id', 'projects', 'signing_key', 'bearer', 'usage_key'}) and
                PROJECT.fullmatch(grant['reporter_id']) and isinstance(grant['projects'], list) and
                len(set(grant['projects'])) == len(grant['projects']) and all(PROJECT.fullmatch(p) for p in grant['projects']) and
                record['project'] in grant['projects'] and record['project'] in enrollment(self.fleet))
        keys = [grant['signing_key'], grant['bearer']]
        if 'usage_key' in grant:
            keys.append(grant['usage_key'])
        require(len(set(keys)) == len(keys) and all(re.fullmatch(r'[A-Za-z0-9._~+/-]{32,512}={0,2}', k) for k in keys))
        envelope = dict(version=1, phase='circuit', reporter_id=grant['reporter_id'], record=record)
        raw = json.dumps(envelope, sort_keys=True, separators=(',', ':')).encode()
        envelope['attestation'] = hmac.digest(grant['signing_key'].encode(), raw, 'sha256').hex()
        return json.dumps(envelope, sort_keys=True, separators=(',', ':')), grant['bearer']

    def send_circuit(self, item):
        # No redirects, proxy environment, cookies, shell or operator token.
        wire, bearer = self.circuit_request(item)
        require(item['wire'] == wire)
        connect = http.client.HTTPSConnection if self.bridge.scheme == 'https' else http.client.HTTPConnection
        conn = connect(self.bridge.hostname, self.bridge.port, timeout=0.25)
        try:
            conn.request('POST', '/api/track', item['wire'], {
                'Content-Type': 'application/json', 'Authorization': f'Bearer {bearer}'})
            response = conn.getresponse()
            require(response.status in (200, 201) and response.headers.get_all('Content-Type') == ['application/json'])
            data = response.read(1025)
            require(len(data) <= 1024)
            ack = json.loads(data, object_pairs_hook=unique)
            require(type(ack['duplicate']) is bool and ack == dict(id=item['circuit']['id'], phase='circuit',
                    status='reported', duplicate=response.status == 200))
        finally:
            conn.close()


def reserve(plan):
    seat = plan['seat']
    start = dict(id=secrets.token_hex(16), project=plan['project'], kind=plan['kind'],
                 provider=seat[0], family=seat[1], model=seat[2], start_ms=time.time_ns() // 10**6)
    return dict(start=start, target=plan['target'], route=plan['route'], mono_ns=time.monotonic_ns())


def terminal(track, status, code, rc=None):
    start = track['start']
    return dict(id=start['id'], project=start['project'], status=status, exit=rc, summary_code=code,
                end_ms=max(start['start_ms'], time.time_ns() // 10**6),
                duration_ms=max(0, (time.monotonic_ns() - track['mono_ns']) // 10**6))


class Tracker:
    """Small explicit seams in the pinned launcher. State changes under its
    flock; dfc calls only after unlock. Turn reconciliation can queue the same
    immutable start/finish shapes via observe without another reporting path.
    """
    def __init__(self, host):
        self.host = host
        self.pending = {}

    @staticmethod
    def option(flags, args, index):
        key, inline, value = args[index].partition('=')
        require(key in ('--track-project', '--track-kind') and key not in flags)
        if not inline:
            index += 1
            require(index < len(args))
            value = args[index]
        if key == '--track-project':
            require(PROJECT.fullmatch(value))
        else:
            # The v1 wire enum has no shell kind.
            value = 'experiment' if value == 'shell' else value
            require(value in KINDS)
        flags[key] = value
        return index + 1

    def plan(self, flags, cwd, agent, argv=None):
        reporter = Reporter()
        projects = enrollment(reporter.fleet)
        project = resolve(self.host, projects, cwd, flags.get('--track-project'))
        if controller_owned(self.host, project, projects[project][1], cwd):
            return None
        reporter.preflight(project)
        kind = flags.get('--track-kind', 'experiment' if agent == 'shell' else 'research')
        if argv is None:  # templates / --raw / plain: no trusted model selector
            route, seat = [agent], ('none',) * 3
        else:
            provider = argv[2] if agent == 'pi' else agent
            model = argv[4] if agent == 'pi' else argv[3]
            route = [agent, provider, model]
            seat = SEATS[tuple(route)]
        return dict(project=project, kind=kind, route=route, seat=seat, target=reporter.key)

    @staticmethod
    def register(rec, plan, chain):
        if plan:
            track = rec['track'] = reserve(plan)
            previous = chain.get('track_parent')
            if rec['infra_retry_count'] and previous and previous['target'] == track['target'] and previous['project'] == plan['project']:
                track['start']['parent_id'] = previous['id']

    @staticmethod
    def failure(chain, rec):
        # Only bind retries to a witnessed failure of this same chain. Never
        # use --retry-of, a tab name or a legacy item number as Book evidence.
        chain.pop('track_parent', None)
        track = rec.get('track')
        if track and track.get('finish', {}).get('status') == 'infra_failed':
            chain['track_parent'] = dict(id=track['start']['id'], project=track['start']['project'], target=track['target'])

    @staticmethod
    def matches(rec, labels):
        return (isinstance(labels, dict) and labels.get('hc.nonce') == rec['launch_nonce'] and
                ('track' not in rec or labels.get('hc.worker_id') == rec['worker_id']))

    @staticmethod
    def observable(rec, addr, live, read_ticks):
        # A live reply without a verifiable PID is not evidence of exit. In
        # particular it must not trip the launch-missing circuit after grace.
        if 'track' not in rec:
            return True
        if live.get('address') != addr:
            return False
        if live.get('state') == 'finished':
            return True
        pid = live.get('pid')
        turn = live.get('turn', 0)
        return (live.get('state') == 'live' and type(pid) is int and pid > 1 and read_ticks(pid) is not None
                and type(turn) is int and turn >= 0)

    def confirm(self, hc, info, rec):
        addr = info.get('address')
        require(addr)
        ok, live = hc.get(addr)
        require(ok and live and live['address'] == addr and live['state'] == 'live')
        require(self.matches(rec, live['labels']))
        pid = live['pid']
        require(pid > 1 and info.get('pid') in (None, pid))
        turn = live.get('turn')
        return pid, proc(pid)[1], turn if type(turn) is int and turn > 0 else 0

    def first_message(self, sd, wid, nonce, sent):
        # Boot idle can also say done. A positive send reply binds the first
        # turn, not a continuation or a settlement. Otherwise wait for Core
        # to advance past the boot fence.
        turn = sent.get('turn')
        if sent.get('started') is not True or type(turn) is not int or turn <= 0:
            return
        with self.host['worker_registry_lock'](sd):
            reg = self.host['load_worker_registry'](sd)
            rec = reg['workers'][wid]
            require(rec['launch_nonce'] == nonce)
            track = rec['track']
            if 'boot_turn' in track and 'finish' not in track and turn >= track['boot_turn']:
                track.pop('boot_turn')
                track['turn'] = rec['current_turn'] = turn
                self.host['save_worker_registry'](sd, reg)

    def bound(self, rec, info, read_ticks):
        if 'track' not in rec:
            return True
        if not info or not self.matches(rec, info.get('labels')) or info.get('address') != rec['herdr_addr']:
            return False
        pid = info.get('pid')
        if info.get('state') == 'finished':
            return pid in (None, rec['pid'])
        return (rec['process_liveness'] != 'exited_confirmed' and info.get('state') == 'live' and
                type(pid) is int and pid == rec['pid'] and pid > 1 and rec['proc_starttime_ticks'] is not None and
                read_ticks(pid) == rec['proc_starttime_ticks'])

    def live_turn(self, rec, info):
        if 'track' not in rec:
            return True
        turn = info.get('turn')
        if (type(turn) is not int or turn <= 0 or turn < rec['current_turn'] or
                turn <= max(rec.get('continue_after_turn') or 0, rec['track'].get('boot_turn', 0)) or
                not (self.host['is_hc_working'](info) or self.host['is_hc_turn_done'](info))):
            rec.update(eligible_settle_turn=None, session_state='live', process_liveness='unverifiable')
            return False
        rec['track'].pop('boot_turn', None)
        # M1-29 reservations may already have a Core turn but no per-track
        # turn marker yet. Do not merge a newer manual turn into that run.
        previous = rec['track'].get('turn') or rec['current_turn']
        if previous and turn > previous:
            self.advance(rec, turn)
        rec['track']['turn'] = turn
        return True

    def continuable(self, rec, info, read_ticks):
        if 'track' not in rec:
            return True
        track = rec['track']
        if not (self.bound(rec, info, read_ticks) and self.host['is_hc_turn_done'](info) and
                type(info.get('turn')) is int and info['turn'] == track.get('turn') == rec['current_turn']):
            return False
        reporter = Reporter()
        require(track['target'] == reporter.key and track['start']['project'] in enrollment(reporter.fleet))
        reporter.preflight(track['start']['project'])
        return True

    def advance(self, rec, turn):
        if 'track' not in rec:
            return turn
        old = rec['track']
        start = old['start']
        if 'finish' not in old:
            old['finish'] = old.pop('dormant', None) or terminal(old, 'unknown', 'turn_unconfirmed')
        rec.setdefault('track_history', []).append(old)
        child = reserve(dict(project=start['project'], kind=start['kind'], route=old['route'], target=old['target'],
                             seat=(start['provider'], start['family'], start['model'])))
        child['start']['parent_id'] = start['id']
        child.update(attached=True, turn=turn)
        rec.update(track=child, task_outcome='running', settled_turn=None, eligible_settle_turn=None)
        rec.pop('settle_reason', None)
        rec.pop('abandon_reason', None)
        self.observe(rec)
        return turn

    def settle(self, rec, turn, outcome):
        """Guard the launcher's settlement before it can reset a breaker."""
        track = rec.get('track')
        if not track:
            return 'normal'
        if (rec['process_liveness'] != 'live' or rec['session_state'] != 'ended_dormant' or
                not (turn == rec['eligible_settle_turn'] == rec['current_turn'] == track.get('turn'))):
            return 'stale_turn'
        if 'finish' not in track:
            return 'normal' if 'dormant' in track and 'boot_turn' not in track else 'stale_turn'
        if track['finish']['status'] != 'unknown':
            return 'already_terminal'
        # A late decision is a linked private audit signal, not a new phase,
        # another TrackRun, or authority to change the terminal/reset a chain.
        ident = track['start']['id']
        signals = rec.setdefault('track_signals', {})
        key = 'late_settlement:' + ident
        if key in signals:
            return 'already_terminal'
        signals[key] = dict(track_id=ident, turn=turn, outcome=outcome, at_ms=time.time_ns() // 10**6)
        return 'late'

    def exited(self, rec, rc, sig):
        track = rec.get('track')
        if not track or 'finish' in track:
            return
        if not track.get('attached'):
            track['finish'] = terminal(track, 'infra_failed', 'launch_failed')
        elif 'dormant' in track:
            track['finish'] = track.pop('dormant')
        elif type(rc) is int and 0 < abs(rc) <= 255:
            track['finish'] = terminal(track, 'infra_failed' if sig else 'failed', 'signal' if sig else 'nonzero', rc)
        else:
            # Even a zero exit of the enclosing TUI proves no turn outcome.
            track['finish'] = terminal(track, 'unknown', 'lost')
        self.observe(rec)

    @staticmethod
    def turns(rec):
        return [*rec.get('track_history', []), rec['track']]

    def observe(self, rec):
        track = rec.get('track')
        if not track:
            return False
        before = dict(track)
        outcome = rec['task_outcome']
        if outcome == 'running' and rec['pid'] and rec['proc_starttime_ticks'] is not None:
            track['attached'] = True
            if rec['current_turn'] > 0:
                track.setdefault('turn', rec['current_turn'])
        if 'finish' not in track:
            dormant = rec['session_state'] == 'ended_dormant' and rec['process_liveness'] == 'live'
            if outcome == 'abandoned':
                done = track.pop('dormant', None) or terminal(track, 'cancelled', 'abandoned')
                done.update(status='cancelled', summary_code='abandoned')
                track['finish'] = done
            elif (dormant and outcome in ('settled_ok', 'settled_failed') and rec['settled_turn'] and
                  rec['settled_turn'] == rec['current_turn'] == track.get('turn')):
                # Wire v1 requires an actual nonzero exit for failed and a
                # model for null-exit success. Do not invent an exit code.
                done = track.pop('dormant', None) or terminal(track, 'unknown', 'turn_unconfirmed')
                if outcome == 'settled_ok' and track['start']['model'] != 'none':
                    done.update(status='ok', summary_code='completed')
                track['finish'] = done
                track['settlement'] = outcome
            elif (dormant and outcome == 'running' and rec.get('eligible_settle_turn') and
                  rec['eligible_settle_turn'] == track.get('turn') and 'dormant' not in track):
                track['dormant'] = terminal(track, 'unknown', 'turn_unconfirmed')
            if 'dormant' in track and time.time_ns() // 10**6 >= track['dormant']['end_ms'] + GRACE_MS:
                track['finish'] = track.pop('dormant')
        if any((t.get('attached') and 'start_ack' not in t) or ('finish' in t and 'finish_ack' not in t)
               for t in self.turns(rec)):
            self.pending[rec['worker_id']] = rec['launch_nonce']
        return before != track

    def drain(self, sd, current=None):
        pending, self.pending = self.pending, {}
        if not pending:
            return True
        accepted = True
        # Single delivery lane, independent of the registry flock. Refresh
        # under lock after admission: another invocation can have acked or
        # archived this turn while we waited. CAS by nonce + ID + payload.
        with self.host['escalations_lock'](sd):
            for wid, nonce in pending.items():
                try:
                    with self.host['worker_registry_lock'](sd):
                        rec = self.host['load_worker_registry'](sd)['workers'][wid]
                        require(rec['launch_nonce'] == nonce)
                    for track in self.turns(rec):
                        if not track.get('attached') and 'finish' not in track:
                            continue
                        for phase in ('start', 'finish'):
                            key = phase + '_ack'
                            if phase not in track or key in track:
                                continue
                            ack = Reporter().submit(track, phase)
                            with self.host['worker_registry_lock'](sd):
                                reg = self.host['load_worker_registry'](sd)
                                live = reg['workers'][wid]
                                require(live['launch_nonce'] == nonce)
                                target, = (t for t in self.turns(live) if t['start']['id'] == track['start']['id'])
                                require(target[phase] == track[phase])
                                target[key] = ack
                                self.host['save_worker_registry'](sd, reg)
                except Exception:
                    print('hc-space: TRACK_DELIVERY_GAP', file=sys.stderr)
                    if current is None or wid == current:
                        accepted = False
        return accepted

    @staticmethod
    def map_circuit(item, rec):
        # The private mapping survives an outage, key rotation or worker
        # abandonment. Old items without a proven binding stay pending until
        # an operator supplies their {target,circuit} mapping during cutover.
        require(item['escalation_id'] == 'esc:' + item['worker_id'])
        if rec:
            require(item['worker_id'] == rec['worker_id'] and item['item_id'] == rec.get('item_id') and rec['retry_counted'] and
                    rec['infra_retry_count'] >= THRESHOLD)
        if rec and rec.get('track'):
            track = rec['track']
            require(track['finish']['status'] == 'infra_failed')
            start = track['start']
            if 'circuit' not in item:
                item['target'] = track['target']
                item['circuit'] = dict(id=secrets.token_hex(16), project=start['project'],
                                       track_id=start['id'], attempts=THRESHOLD)
            require(item['target'] == track['target'] and item['circuit']['track_id'] == start['id'] and
                    item['circuit']['project'] == start['project'])
        require('circuit' in item and 'target' in item)

    def flush(self, sd):
        # Save the signed request before I/O. Replays after a lost ack use
        # exactly that envelope. No fallback to the retired RPC, even locally.
        self.drain(sd)
        summary = dict(delivered=0, pending=0)
        with self.host['escalations_lock'](sd):
            with self.host['worker_registry_lock'](sd):
                esc = self.host['load_pending_escalations'](sd)
                reg = self.host['load_worker_registry'](sd)
                pending = {}
                for key, item in esc['escalations'].items():
                    if item.get('status') != 'pending':
                        continue
                    summary['pending'] += 1
                    try:
                        require(item['escalation_id'] == key)
                        self.map_circuit(item, reg['workers'].get(item['worker_id']))
                        if 'wire' not in item:
                            item['wire'], _ = Reporter().circuit_request(item)
                        pending[key] = item
                    except Exception:
                        # Preserve legacy retry evidence, including the
                        # original error, when no verified binding exists.
                        item['track_gap'] = 'TRACK_MAPPING_PENDING'
                if summary['pending']:
                    self.host['save_pending_escalations'](sd, esc)
            for key, item in pending.items():
                try:
                    Reporter().send_circuit(item)
                    delivered = True
                except Exception:
                    delivered = False
                with self.host['worker_registry_lock'](sd):
                    latest = self.host['load_pending_escalations'](sd)
                    entry = latest['escalations'].get(key)
                    if entry != item:
                        continue
                    entry.pop('track_gap', None)
                    if delivered:
                        entry.update(status='delivered', last_error=None)
                        summary['delivered'] += 1
                        summary['pending'] -= 1
                    else:
                        entry.update(last_error='TRACK_DELIVERY_GAP', attempts=int(entry.get('attempts', 0)) + 1)
                    entry['updated_utc'] = self.host['utc_now_iso']()
                    self.host['save_pending_escalations'](sd, latest)
        return summary

    def reconcile(self):
        sd = self.host['worker_state_dir']()
        client = self.host['HerdrClient']()
        with self.host['worker_registry_lock'](sd):
            reg = self.host['load_worker_registry'](sd)
            ok, terms, _, _ = self.host['reconcile_all_locked'](sd, reg, client)
        good = self.drain(sd)
        if os.path.lexists(INTENTS):
            private(INTENTS, directory=True)
            for path in INTENTS.iterdir():
                if not OPAQUE.fullmatch(path.name):
                    continue  # concurrent atomic replacement
                try:
                    recover_wrapper(path.name, client, terms if ok else None)
                except Exception:
                    good = False
        summary = self.flush(sd)
        summary['unverifiable'] = sum(1 for r in reg['workers'].values()
                                     if 'track' in r and r['process_liveness'] == 'unverifiable')
        summary['ok'] = ok and good and not summary['pending'] and not summary['unverifiable']
        print(json.dumps(summary))
        return 0 if summary['ok'] else 1

    def wrap(self, flags, cwd, worker_id, args, runner, cmd):
        plan = self.plan(flags, cwd, 'shell')
        if plan:
            track = reserve(plan)
            ident = track['start']['id']
            wid = self.host['validate_worker_id'](worker_id) if worker_id else 'cmd-' + ident
            nonce = str(uuid.uuid4())
            track.update(worker_id=wid, launch_nonce=nonce)
            require(INTENTS.resolve() == INTENTS)
            INTENTS.mkdir(mode=0o700, parents=True, exist_ok=True)
            with intent_lock():
                require(not os.path.lexists(INTENTS / ident))
                save_intent(ident, track)
            args.extend(['--label', 'hc.nonce=' + nonce, '--label', 'hc.worker_id=' + wid])
            runner.extend(['--track-id', ident])
        args.extend(['--', *runner, '--', *cmd])


@contextmanager
def intent_lock():
    private(INTENTS, directory=True)
    lock = os.open(INTENTS, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fcntl.flock(lock, fcntl.LOCK_EX)
        yield
    finally:
        os.close(lock)


def save_intent(ident, track):
    path = INTENTS / ident
    fd, tmp = tempfile.mkstemp(dir=INTENTS)
    try:
        with os.fdopen(fd, 'w') as out:
            json.dump(track, out, sort_keys=True)
            out.flush()
            os.fsync(out)
        os.replace(tmp, path)
        directory = os.open(INTENTS, os.O_DIRECTORY | os.O_NOFOLLOW)
        try:
            os.fsync(directory)
        finally:
            os.close(directory)
    finally:
        Path(tmp).unlink(missing_ok=True)


@contextmanager
def wrapper_delivery():
    # Independent from both the worker registry and the short intent lock.
    # Serialize recovery with a wrapper between journal and acknowledgement.
    private(INTENTS, directory=True)
    fd = os.open(INTENTS.parent, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX)
        yield
    finally:
        os.close(fd)


def deliver_wrapper(track, phase):
    ident = track['start']['id']
    ack = Reporter().submit(track, phase)
    with intent_lock():
        current = document(INTENTS / ident)
        require(current[phase] == track[phase] and current['launch_nonce'] == track['launch_nonce'])
        current[phase + '_ack'] = ack
        save_intent(ident, current)


def gone(pid, ticks):
    try:
        return proc(pid)[1] != ticks
    except (FileNotFoundError, ProcessLookupError):
        return True


def recover_wrapper(ident, client, terms):
    with wrapper_delivery():
        track = document(INTENTS / ident)
        require(track['start']['id'] == ident)
        if 'finish_ack' in track:
            return
        if 'finish' not in track:
            if 'pid' in track:
                if not (gone(track['pid'], track['proc_starttime_ticks']) and
                        gone(track['child_pid'], track['child_starttime_ticks'])):
                    return
            else:
                if time.time_ns() // 10**6 - track['start']['start_ms'] <= GRACE_MS:
                    return
                require(terms is not None)
                for term in terms:
                    ok, info = client.get(term['address'])
                    require(ok)
                    if info and (info.get('labels') or {}).get('hc.nonce') == track['launch_nonce']:
                        require(info['address'] == term['address'] and info['labels'].get('hc.worker_id') == track['worker_id'])
                        if info.get('state') != 'finished':
                            return
            if 'start_ack' in track:
                track['finish'] = terminal(track, 'unknown', 'lost')
            else:
                track['finish'] = terminal(track, 'infra_failed', 'launch_failed')
            with intent_lock():
                save_intent(ident, track)
        for phase in ('start', 'finish'):
            if phase + '_ack' not in track:
                deliver_wrapper(track, phase)


def wrapper(phase, ident, wrapper_pid, child_pid, *exit_args):
    require(OPAQUE.fullmatch(ident))
    pid, child = int(wrapper_pid), int(child_pid)
    # Serialize attachment of a single intent. Drop the lock before IPC.
    with intent_lock():
        track = document(INTENTS / ident)
        require(track['start']['id'] == ident and 'finish' not in track)
        if phase == 'start':
            require('pid' not in track and os.getppid() == child and proc(child)[0] == pid)
            track.update(pid=pid, proc_starttime_ticks=proc(pid)[1], child_pid=child,
                         child_starttime_ticks=proc(child)[1], mono_ns=time.monotonic_ns())
            track['start']['start_ms'] = time.time_ns() // 10**6
        else:
            require(phase == 'finish' and os.getppid() == pid == track['pid'] and child == track['child_pid'])
            require(proc(pid)[1] == track['proc_starttime_ticks'])
            rc, sig = map(int, exit_args)
            require(0 <= rc <= 255 and sig in (0, 1, 2, 3, 15))
            if 'start_ack' not in track:
                # Admission failed before exec. Keep both immutable intents for
                # reconciliation, without sending a finish out of order.
                track['finish'] = terminal(track, 'infra_failed', 'launch_failed')
                save_intent(ident, track)
                return
            if sig and rc:
                status, code = 'cancelled', 'signal'
            elif rc:
                status, code = 'failed', 'signal' if 128 < rc <= 192 else 'nonzero'
            else:
                status, code = 'ok', 'completed'
            track['finish'] = terminal(track, status, code, rc)
        save_intent(ident, track)
    deliver_wrapper(track, phase)


if __name__ == '__main__':
    try:
        if sys.argv[1:] == ['reconcile']:
            launcher = Path(__file__).with_name('hc-space')
            os.execv(launcher, [launcher, '--track-reconcile'])
        with wrapper_delivery():
            wrapper(*sys.argv[1:])
    except Exception:
        sys.exit('hc-space: TRACK_DELIVERY_GAP')
