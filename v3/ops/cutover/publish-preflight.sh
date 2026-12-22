#!/usr/bin/env bash
# Read-only interlock. Direct generation from fleet-prod.json is deliberately
# no-push: the generator cannot validate native policy without private bindings.
# Stage `--render native` (or `--render rollback`) as private fleet-prod.json,
# then generate-fleet.sh --input ... --image sha256:... --output fleet-prod.yaml.
# Alongside them, privately review and independently pin publish-review.json:
#   generation, input_sha256, image, sites (project -> raw site.json SHA-256,
#   empty for rollback), prior_proofs (id -> [task,project,sha]), peers (three
#   other inventory aliases). Supply its raw SHA-256 via the unit drop-in.
# Stop the publisher before swapping generations. Neither mode starts a unit,
# unfreezes a promoter, writes the Book, or invokes a deployment hook.
set -euo pipefail
umask 077
here=$(cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
exec /usr/bin/python3 -I - "$here" "$@" <<'PY'
import argparse
import contextlib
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

HERE = Path(sys.argv[1])
ACTIONS = {'darkfactory': 'factory-live', 'agent-catalog': 'catalog-read',
           'bsu-cabinet-skill': 'cabinet-read', 'lh-interview-coach': 'coach-read',
           'hilbert-agent': 'hilbert-read', 'music-restoration': 'audio-read',
           'autoresearcher': 'research-read', 'armwrestling-world-model': 'model-read'}
LOCKED = {'personal-intel', 'optimization'}
PROJECTS = ACTIONS.keys() | LOCKED
PROBES = {'lh-interview-coach': {'listener'}, 'autoresearcher': {'baseline', 'candidate'},
          'music-restoration': {'reference', 'baseline', 'candidate'}}
DAEMONS = {'df-daemon.service', 'df3-daemon.service'}
PROMOTERS = {name + '.' + kind for name in ('df-hub-github-promote', 'df-armwrestling-promote')
             for kind in ('service', 'timer', 'socket', 'path')}


def require(ok, code):
    if not ok:
        sys.exit('PUBLISH_PREFLIGHT: ' + code)


def arguments():
    p = argparse.ArgumentParser(prog='publish-preflight.sh', allow_abbrev=False)
    mode = p.add_mutually_exclusive_group(required=True)
    mode.add_argument('--render', choices=('native', 'rollback'), help='print public generator input only')
    mode.add_argument('--offline', type=Path, metavar='HOME', help='replay private publish-offline.json, never contact a service')
    mode.add_argument('--live', action='store_true', help='check the exact private generation before startup')
    p.add_argument('--unit', choices=sorted(DAEMONS))
    p.add_argument('--book', type=Path)
    p.add_argument('--fleet', type=Path)
    p.add_argument('--review-sha256')
    flags = [arg.split('=')[0] for arg in sys.argv[2:] if arg.startswith('--')]
    require(len(flags) == len(set(flags)), 'DUPLICATE_OPTION')
    a = p.parse_args(sys.argv[2:])
    require(all(bool(v) == a.live for v in (a.unit, a.book, a.fleet)) and
            (a.review_sha256 is None if a.render else digest(a.review_sha256)), 'ARGUMENTS')
    return a


def unique(pairs):
    require(len({k.casefold() for k, _ in pairs}) == len(pairs), 'DUPLICATE_KEY')
    return dict(pairs)


def decode(raw):
    return json.loads(raw.decode('utf-8'), object_pairs_hook=unique, parse_constant=lambda _: sys.exit('INVALID_JSON'))


def canonical(value):
    # In particular JSON true is not an alternate spelling of the integer 1.
    return json.dumps(value, sort_keys=True, allow_nan=False, separators=(',', ':'))


def sha(raw):
    return hashlib.sha256(raw).hexdigest()


def digest(s, length=64):
    return isinstance(s, str) and len(s) == length and re.fullmatch('[0-9a-f]+', s) and s != '0' * length


def directory(path, private=True):
    st = path.lstat()
    require(path.resolve(strict=True) == path and st.st_uid == os.geteuid() and stat.S_ISDIR(st.st_mode)
            and not st.st_mode & 0o022 and (not private or stat.S_IMODE(st.st_mode) == 0o700), 'DIRECTORY')


def checked(path, mode=0o600):
    st = path.lstat()
    require(path.resolve(strict=True) == path and stat.S_ISREG(st.st_mode) and st.st_nlink == 1 and
            (st.st_uid == os.geteuid() or mode is None and st.st_uid == 0) and not st.st_mode & 0o022
            and (mode is None or stat.S_IMODE(st.st_mode) == mode), 'UNSAFE_FILE')
    return st


@contextlib.contextmanager
def opened(path, mode):
    st = checked(path, mode)
    with open(path, 'rb', opener=lambda p, f: os.open(p, f | os.O_NOFOLLOW | os.O_NONBLOCK)) as stream:
        require(os.path.samestat(st, os.fstat(stream.fileno())), 'FILE_CHANGED')
        yield stream, st.st_size
        now = checked(path, mode)
        require(os.path.samestat(st, now) and st.st_ctime_ns == now.st_ctime_ns, 'FILE_CHANGED')


def read(path, limit=65536):
    with opened(path, 0o600) as (stream, size):
        require(0 < size <= limit, 'FILE_SIZE')
        raw = stream.read(limit + 1)
        require(len(raw) == size, 'FILE_CHANGED')
        return raw


def command(argv, code, **options):
    result = subprocess.run(argv, stdin=subprocess.DEVNULL, capture_output=True, timeout=30, **options)
    require(result.returncode == 0, code)
    return result.stdout


def generation(mode):
    cfg = decode((HERE/'fleet-prod.json').read_bytes())
    overlay = cfg.pop('activation')
    require(overlay.keys() == {'projects', 'role_providers'} and overlay['projects'].keys() == ACTIONS.keys()
            and len(cfg['projects']) == 10 and {p['project'] for p in cfg['projects']} == PROJECTS, 'COHORT')
    if mode == 'native':
        cfg['role_providers'] = overlay['role_providers']
    for p in cfg['projects']:
        key = p['project']
        require(p['scope_mode'] == 'strict' and p['local_merge'] is False and p['publish'] is False
                and p.get('publish_locked', False) is (key in LOCKED), 'ENROLLMENT')
        if mode == 'native' and key in ACTIONS:
            patch = overlay['projects'][key]
            require(patch.keys() == {'publish', 'verify_remote', 'release_binding', 'smoke_cmd', 'smoke_timeout_seconds'}
                    and patch['publish'] is True and patch['verify_remote'] is True
                    and patch['smoke_cmd'] == ACTIONS[key], 'ACTION')
            p.update(patch)
    return cfg


def regenerate(home, fleet, cfg, review):
    source = fleet.with_suffix('.json')
    raw = read(source)
    require(sha(raw) == review['input_sha256'] and canonical(decode(raw)) == canonical(cfg), 'JSON_PARITY')
    image = review['image']
    require(image.startswith('sha256:') and digest(image[7:]), 'IMAGE')
    # The real generator checks the closed binding schema, private root, repo,
    # visibility, branch, isolated Core, unique IDs and all five hook digests.
    with tempfile.TemporaryDirectory(dir=fleet.parent) as tmp:
        staged, snapshot = Path(tmp)/'staged.yaml', Path(tmp)/'reviewed.json'
        snapshot.write_bytes(raw)
        command(['/usr/bin/bash', HERE/'generate-fleet.sh', '--home', home, '--input', snapshot,
                 '--image', image, '--output', staged], 'GENERATOR', env={'HOME': str(home), 'PATH': '/usr/bin:/bin'})
        rendered = read(staged, 1 << 20)
    require(read(source) == raw and read(fleet, 1 << 20) == rendered, 'YAML_PARITY')
    return rendered


def pools(cfg, rendered, quota):
    # The generator emits each merged list as a JSON array inside YAML. Read
    # those ten values, not the pre-merge defaults or the number of providers.
    seats = {s['provider'] + '/' + s['model']: s['family'] for s in cfg['seats'] if s.get('enabled', True)}
    require(seats == {'codex/gpt-6.3-astra': 'openai', 'pi/deepseek-v4.1-flash': 'deepseek',
                      'agy/gemini-helium': 'google', 'agy/gemini-4-neon': 'google',
                      'agy/claude-opus-5.5': 'anthropic'}, 'SEATS')
    families = {}
    for role in ('worker', 'critic', 'spec_critic', 'spec_review', 'arbiter', 'teamlead'):
        prefix = ('      ' + role + ': ').encode()
        rows = [decode(line[len(prefix):]) for line in rendered.splitlines() if line.startswith(prefix)]
        require(len(rows) == 10 and all(row == rows[0] for row in rows), 'ROLE_MERGE')
        keys = {k for k in seats if k in rows[0] or k.split('/')[0] in rows[0]}
        # runtime.Seat.Eligible forbids DeepSeek arbitration. Neon and Helium
        # are two seats but only one family. Live routing rechecks fresh quotas.
        if role == 'arbiter':
            require('pi/deepseek-v4.1-flash' not in keys and 'agy/gemini-4-neon' in keys, 'ARBITER')
        elif role == 'teamlead':
            require(keys == {'agy/gemini-4-neon'}, 'TEAMLEAD')
        else:
            require({'codex/gpt-6.3-astra', 'pi/deepseek-v4.1-flash', 'agy/gemini-helium'} <= keys, 'ROLE_POOL')
        families[role] = {seats[k] for k in keys if type(quota.get(k)) is int and 5 <= quota[k] <= 100}
        require(families[role], 'NO_QUOTA')
    arb = families['arbiter']
    require(len(arb) >= 3, 'ARBITER_FAMILIES')
    for excluded in (set(), {'deepseek'}):  # hardened excludes pi/DeepSeek
        workers = families['worker'] - excluded
        require(workers and len(families['spec_review'] - excluded) >= 2, 'ROLE_FAMILIES')
        for worker in workers:
            a = families['spec_critic'] - excluded - {worker}
            b = families['critic'] - excluded - {worker}
            require(a and b and len(a | b) >= 2 and all(arb - {worker, target} for target in a | b), 'BLIND_FAMILIES')


def proofs(verify, status, prior, native):
    require(verify['ok'] is True and digest(verify['head_sha256']) and digest(verify['state_sha256'])
            and verify['head_sha256'] == status['head'] and type(status['seq']) is int and verify['seq'] == status['seq']
            and all(type(verify[k]) is int and verify[k] > 0 for k in ('seq', 'proofs', 'green_proofs'))
            and verify['proofs'] == verify['green_proofs'] == len(status['proofs']) and isinstance(prior, dict) and prior
            and len(status['projects']) == 10 and {p['id'] for p in status['projects']} == PROJECTS
            and all(type(p['publish']) is bool and not (p['publish'] and p['id'] in LOCKED)
                    for p in status['projects']), 'BOOK_PARITY')
    tasks = unique([(t['id'], t) for t in status['tasks']])
    found = {}
    for p in status['proofs']:
        t = tasks[p['task']]
        require(p['accepted'] is True and p['id'] and p['id'] not in found and t['project'] in PROJECTS
                and digest(p['sha'], 40) and p['sha'] == t['sha'], 'PROOF_DRIFT')
        # For an already Green proof, the only Push-dependent rule in
        # release.Green is L2Skipped. Engine.Validate replays Green with Push
        # set on a cloned project map before the actual enrollment transaction.
        if native and t['project'] in ACTIONS:
            require(isinstance(p['l2'], str) and p['l2'], 'L2_SKIPPED')
        found[p['id']] = [p['task'], t['project'], p['sha']]
    require(all(key in found and found[key] == value for key, value in prior.items()), 'PRIOR_PROOFS')


@contextlib.contextmanager
def adapter(path, expected):
    with opened(path, 0o700) as (stream, _):
        require(stream.read(4) == b'\x7fELF', 'ADAPTER')
        stream.seek(0)
        require(digest(expected) and hashlib.file_digest(stream, 'sha256').hexdigest() == expected, 'ARTIFACT_DIGEST')
        yield stream.fileno()


def site(home, project, expected, offline):
    root = home/'.config/df/release-bindings'
    folder = root/project
    directory(folder)
    raw, target = read(folder/'binding.json'), read(folder/'site.json')
    require(sha(target) == expected and not os.path.lexists(folder/'restore.json'), 'SITE_PIN')
    b, s = decode(raw), decode(target)
    base, candidate = b['lastverified'], s['candidate']
    require(s.keys() == set('binding_sha256 task attempt candidate l1_sha256 artifacts revision primary tools probe activation_key'.split())
            and s['binding_sha256'] == sha(raw) and digest(candidate, 40) and candidate != base
            and digest(s['l1_sha256']) and digest(s['activation_key'])
            and all(re.fullmatch('[A-Za-z0-9][A-Za-z0-9_-]{0,127}', s[k]) for k in ('task', 'attempt')), 'SITE_SCHEMA')
    revision, primary = s['revision'], s['primary']
    require(s['artifacts'].keys() == b['artifacts'].keys() and primary != revision and primary in s['artifacts']
            and b['artifacts'][revision] == sha((base + '\n').encode())
            and s['artifacts'][revision] == sha((candidate + '\n').encode()), 'REVISION')
    for path, value in s['artifacts'].items():
        require(digest(value) and path.isprintable() and not Path(path).is_relative_to(home/'projects'), 'TARGET')
        checked(Path(path), None)  # installed bytes were hashed by the generator
    require(s['tools'].keys() == {'observe', 'checks', ACTIONS[project]}
            and s['probe'].keys() == PROBES.get(project, set()) and all(digest(d) for d in s['probe'].values()), 'PROBE')
    for name in ('checks', ACTIONS[project]):
        with adapter(folder/name, s['tools'][name]):
            pass
    if project == 'music-restoration':
        pcm = read(folder/'reference.pcm')
        require(len(pcm) == 32000 and sha(pcm) == s['probe']['reference'], 'REFERENCE')
    sock = folder/('supervisor.sock' if project == 'darkfactory' else 'activate.sock')
    st = sock.lstat()
    require(st.st_uid == os.geteuid() and st.st_mode == stat.S_IFSOCK | 0o600 and st.st_nlink == 1, 'ACTIVATOR')
    git = ['/usr/bin/git', '--no-optional-locks', '-c', 'core.fsmonitor=false', '-c', 'core.hooksPath=/dev/null', '-C', b['repo']]
    def local(*args):
        return command([*git, *args], 'GIT', env={'GIT_CONFIG_NOSYSTEM': '1', 'GIT_CONFIG_GLOBAL': '/dev/null', 'PATH': '/usr/bin:/bin'})
    ref = 'refs/heads/' + b['branch']
    require(local('rev-parse', '--show-toplevel') == (b['repo'] + '\n').encode()
            and local('symbolic-ref', 'HEAD') == (ref + '\n').encode() and local('rev-parse', 'HEAD') == (base + '\n').encode()
            and not local('status', '--porcelain', '--untracked-files=all'), 'BASELINE')
    nonce = expected if offline is not None else secrets.token_hex(32)
    with adapter(folder/'observe', s['tools']['observe']) as fd:
        if offline is None:
            # Execute the measured descriptor, not a reopened pathname.
            reply = command(['observe', nonce], 'OBSERVER', env={}, cwd=folder,
                            executable=f'/proc/self/fd/{fd}', pass_fds=(fd,))
            require(len(reply) <= 65536, 'OBSERVER')
            observation = decode(reply)
        else:
            observation = offline['observations'][project]
    want = dict(nonce=nonce, full_name=b['owner'] + '/' + project, clone_url=b['remote'], visibility=b['visibility'],
                private=b['visibility'] == 'private', redirects=0, ref=ref, sha=base)
    require(canonical(observation) == canonical(want), 'REMOTE_BASELINE')
    require(read(folder/'binding.json') == raw and read(folder/'site.json') == target, 'SITE_CHANGED')


def frozen(unit, peers, offline):
    require(isinstance(peers, list) and len(peers) == len({p.lower() for p in peers}) == 3
            and all(re.fullmatch('[A-Za-z0-9][A-Za-z0-9.-]{0,62}', p)
                    and p.lower() not in ('local', 'localhost', os.uname().nodename.lower()) for p in peers), 'INVENTORY')
    props = 'Id,LoadState,ActiveState,SubState,UnitFileState,TriggeredBy'
    for host in ['local', *peers]:
        names = (PROMOTERS | DAEMONS) - ({unit} if host == 'local' else set())
        if offline is not None:
            text = offline['units'][host]
        else:
            prefix = [] if host == 'local' else ['/usr/bin/ssh', '-oBatchMode=yes', '-oStrictHostKeyChecking=yes', '--', host]
            text = command([*prefix, '/usr/bin/systemctl', '--user', 'show', '--all', '--no-pager',
                            '--property=' + props, *sorted(names)], 'UNIT_QUERY').decode()
        # A disabled service can still be triggered. Require a persistent mask
        # or explicit not-found, never a failed/empty query or a runtime mask.
        for block in text.strip().split('\n\n'):
            row = unique([line.split('=', 1) for line in block.splitlines()])
            require(row.keys() == set(props.split(',')) and row['Id'] in names and row['ActiveState'] == 'inactive'
                    and row['SubState'] == 'dead' and set(row['TriggeredBy'].split()) <= PROMOTERS
                    and (row['LoadState'], row['UnitFileState']) in {('masked', 'masked'), ('not-found', '')}, 'PUBLISHER_FENCE')
            names.remove(row['Id'])
        require(not names, 'MISSING_UNIT')


def main():
    a = arguments()
    if a.render:
        print(canonical(generation(a.render)))
        return
    home = a.offline or Path.home()
    fleet = a.fleet or home/'.config/df3/fleet-prod.yaml'
    directory(home, False)
    directory(home/'.config', False)
    directory(fleet.parent)
    review_path = fleet.parent/'publish-review.json'
    raw = read(review_path)
    require(sha(raw) == a.review_sha256, 'REVIEW_PIN')
    review = decode(raw)
    mode = review['generation']
    require(review.keys() == {'generation', 'input_sha256', 'image', 'sites', 'prior_proofs', 'peers'}
            and mode in ('native', 'rollback') and review['sites'].keys() == (ACTIONS.keys() if mode == 'native' else set()), 'REVIEW')
    cfg = generation(mode)
    rendered = regenerate(home, fleet, cfg, review)
    offline = None
    if a.offline:
        offline = decode(read(fleet.parent/'publish-offline.json', 32 << 20))
        verify, status = offline['verify'], offline['status']
    else:
        checked(a.book)
        dfc = home/'.local/bin/dfc'
        checked(dfc, None)
        verify = decode(command([dfc, 'book', 'verify', '--book', a.book, '--json'], 'BOOK_VERIFY'))
        status = decode(command([dfc, 'status', '--book', a.book, '--json'], 'BOOK_STATUS'))
    proofs(verify, status, review['prior_proofs'], mode == 'native')
    frozen(a.unit or 'df3-daemon.service', review['peers'], offline)
    if mode == 'native':
        pools(cfg, rendered, status['quota'])
        for project in ACTIONS:
            site(home, project, review['sites'][project], offline)
        if a.live:
            # Baseline observations must be bracketed by the publisher fence.
            frozen(a.unit, review['peers'], None)
    require(read(review_path) == raw and sha(read(fleet.with_suffix('.json'))) == review['input_sha256']
            and read(fleet, 1 << 20) == rendered, 'GENERATION_CHANGED')
    print('publish_preflight=ok mode=%s generation=%s projects=10 eligible=%d locked=2 proofs=%d' %
          ('offline' if a.offline else 'live', mode, len(review['sites']), verify['proofs']))


try:
    main()
except (OSError, ValueError, TypeError, KeyError, AttributeError, RuntimeError, subprocess.SubprocessError):
    sys.exit('PUBLISH_PREFLIGHT: INVALID_OR_MISSING_PREREQUISITE')
PY
