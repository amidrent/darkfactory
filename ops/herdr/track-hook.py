#!/usr/bin/env -S python3 -IB
"""hc-space v4.2 adapter. No task text or child argv enters a track record.

Provision ~/.config/darkfactory/track.json (0600) with absolute `fleet` and
`book`, or `fleet`, `bridge` and `track_key_file`; optional `spool_dir`.
The fleet is the private dfc manifest (flat or policy-nested projects). Core
need not forward any client environment: both sides use this same enrollment.
The reporter is ~/.local/bin/dfc. Only dfc owns the signed delivery spool.
"""
from contextlib import contextmanager
import fcntl
import hashlib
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

HOME = Path.home()
INTENTS = HOME / '.local/state/herdr-core/track-intents'
PROJECT = re.compile(r'[a-z0-9][a-z0-9_-]{0,63}')
KINDS = {'research', 'colab', 'benchmark', 'experiment'}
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
    require(fields[0] != b'Z')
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
        require(ack['status'] in ('pending', body.get('status', 'running')))
        return ack['status']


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
    def register(rec, plan):
        if plan:
            rec['track'] = reserve(plan)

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
        return live.get('state') == 'live' and type(pid) is int and pid > 1 and read_ticks(pid) is not None

    def confirm(self, hc, info, rec):
        addr = info.get('address')
        require(addr)
        ok, live = hc.get(addr)
        require(ok and live and live['address'] == addr and live['state'] == 'live')
        require(self.matches(rec, live['labels']))
        pid = live['pid']
        require(pid > 1 and info.get('pid') in (None, pid))
        return pid, proc(pid)[1]

    def observe(self, rec):
        track = rec.get('track')
        if not track:
            return
        if not track.get('attached'):
            if rec['task_outcome'] == 'running' and rec['pid'] and rec['proc_starttime_ticks'] is not None:
                track['attached'] = True
            elif rec['task_outcome'] == 'infra_failed' and 'finish' not in track:
                track['finish'] = terminal(track, 'infra_failed', 'launch_failed')
        if ((track.get('attached') and 'start_ack' not in track) or
                ('finish' in track and 'finish_ack' not in track)):
            self.pending[rec['worker_id']] = (rec['launch_nonce'], track)

    def drain(self, sd, current=None):
        pending, self.pending = self.pending, {}
        accepted = True
        for wid, (nonce, track) in pending.items():
            for phase in ('start', 'finish'):
                key = phase + '_ack'
                if phase not in track or key in track:
                    continue
                try:
                    ack = Reporter().submit(track, phase)
                    with self.host['worker_registry_lock'](sd):
                        reg = self.host['load_worker_registry'](sd)
                        rec = reg['workers'][wid]
                        require(rec['launch_nonce'] == nonce and rec['track'][phase] == track[phase])
                        rec['track'][key] = ack
                        self.host['save_worker_registry'](sd, reg)
                except Exception:
                    print('hc-space: TRACK_DELIVERY_GAP', file=sys.stderr)
                    if wid == current:
                        accepted = False
                    break  # never deliver finish ahead of this start
        return accepted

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


def wrapper(phase, ident, wrapper_pid, child_pid, *exit_args):
    require(re.fullmatch('[a-f0-9]{32}', ident))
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
    ack = Reporter().submit(track, phase)
    with intent_lock():
        current = document(INTENTS / ident)
        require(current[phase] == track[phase] and current['proc_starttime_ticks'] == track['proc_starttime_ticks'])
        current[phase + '_ack'] = ack
        save_intent(ident, current)


if __name__ == '__main__':
    try:
        wrapper(*sys.argv[1:])
    except Exception:
        sys.exit('hc-space: TRACK_DELIVERY_GAP')
