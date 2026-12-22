import assert from 'node:assert/strict';
import { spawn, spawnSync } from 'node:child_process';
import { createHash, randomBytes } from 'node:crypto';
import { once } from 'node:events';
import {
  appendFileSync, chmodSync, copyFileSync, existsSync, linkSync, mkdirSync, mkdtempSync,
  readFileSync, readdirSync, renameSync, rmSync, statSync, symlinkSync, unlinkSync, writeFileSync,
} from 'node:fs';
import { createServer } from 'node:http';
import { homedir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { setTimeout as delay } from 'node:timers/promises';

// Only read the two upstream files. Even Git, the launcher's own self-test,
// and the fake Core and reporter run under disposable in-worktree homes.
const here = import.meta.dirname;
const baseline = process.env.HC_SPACE_BASELINE_DIR || join(homedir(), '.local/bin');
const pins = {
  'hc-space': '4dd8d93ca3be49f409da652527264f9284d696165acec17f0b07f6c9a5d47245',
  'hc-space-run': 'a65d5235bb7db58d6ed4692a0c1f3cfe1ec7c1eaedc2eb439fef8f36d7808a05',
};
const hash = value => createHash('sha256').update(value).digest('hex');
const read = file => readFileSync(file, 'utf8');
const json = file => JSON.parse(read(file));
const lines = file => existsSync(file) ? read(file).trim().split('\n').map(JSON.parse) : [];
const write = (path, value, mode = 0o600) => writeFileSync(path, typeof value === 'string' ? value : JSON.stringify(value), { mode });
const dir = path => { mkdirSync(path, { recursive: true, mode: 0o700 }); return path; };
const mode = path => statSync(path).mode & 0o777;
const success = r => assert.equal(r.status, 0, `${r.error || r.signal || ''} ${r.stderr} ${r.stdout}`);

function copies(t) {
  const home = mkdtempSync(join(here, '.track-test-'));
  t.after(() => rmSync(home, { recursive: true, force: true }));
  const bin = dir(join(home, 'copies'));
  const pair = join(home, '.copies.track-pair');
  const env = { HOME: home, PATH: '/usr/bin:/bin', TMPDIR: home, GIT_CEILING_DIRECTORIES: home,
    GIT_CONFIG_GLOBAL: '/dev/null', GIT_CONFIG_NOSYSTEM: '1', TERM_PID: String(process.pid) };
  for (const [name, digest] of Object.entries(pins)) {
    const src = join(baseline, name);
    assert.equal(hash(readFileSync(src)), digest, `need the reviewed v4.2 ${name} (read-only)`);
    copyFileSync(src, join(bin, name));
    chmodSync(join(bin, name), 0o700);
  }
  const run = (file, args, extra = {}) => spawnSync(file, args, { cwd: home, env: { ...env, ...extra },
    encoding: 'utf8', timeout: 12000, input: '' });
  const manage = op => run(join(here, 'track-install.py'), [op, '--dir', bin]);
  return { home, bin, pair, env, run, manage };
}

const core = `#!/usr/bin/env python3
import json, os, pathlib, sys
home = pathlib.Path.home()
args = sys.argv[1:]
with open(home/'actions', 'a') as f: print(json.dumps(args), file=f)
cmd = args[0]
active = home/'live'
if cmd == 'ls':
    if os.getenv('FAIL_LS'): sys.exit(1)
    print(json.dumps([json.loads(active.read_text())] if active.exists() else []))
elif cmd == 'get':
    if os.getenv('FAIL_GET'): sys.exit(1)
    print(active.read_text())
elif cmd == 'wait':
    sys.exit(0 if '--timeout' in args else int(os.getenv('WAIT_RC', '0')))
elif cmd == 'send':
    print(json.dumps(dict(started=True,turn=1)))
elif cmd == 'run':
    if '--' in args:
        sep = args.index('--')
        child = args[sep+1:]
        args = args[:sep]
    else: child = []
    labels = dict(args[i+1].split('=',1) for i, v in enumerate(args) if v == '--label')
    cwd = args[args.index('--cwd')+1] if '--cwd' in args else os.getcwd()
    if child and child[0].endswith('/hc-space-run'):
        if '--track-id' in child:
            ident = child[child.index('--track-id')+1]
            intent = json.loads((home/'.local/state/herdr-core/track-intents'/ident).read_text())
            assert intent['start']['id'] == ident and 'pid' not in intent
            assert intent['launch_nonce'] == labels['hc.nonce'] and intent['worker_id'] == labels['hc.worker_id']
        if os.getenv('NO_WRAPPER'): sys.exit(38)
        os.chdir(cwd)
        os.execv(child[0],child)
    if 'hc.nonce' not in labels: sys.exit(0)
    wid = labels['hc.worker_id']
    rec = json.loads((home/'.local/state/herdr-core/worker-registry.json').read_text())['workers'][wid]
    assert rec['launch_nonce'] == labels['hc.nonce'] and rec['task_outcome'] == 'launching'
    if 'track' in rec: (home/'reserved').write_text(json.dumps(rec['track']))
    if os.getenv('FAIL_RUN') == 'absent': sys.exit(41)
    if os.getenv('BAD_LABEL'): labels[os.environ['BAD_LABEL']] = 'other'
    pid = int(os.environ['TERM_PID'])
    info = dict(address='t1', state='live', name=rec['name'], pid=pid, cwd=cwd,
                labels=labels, status=dict(state='done'), turn=1)
    active.write_text(json.dumps(info))
    if os.getenv('FAIL_RUN') == 'attached': sys.exit(42)
    if os.getenv('FAIL_RUN') == 'parse': print('not-json'); sys.exit(0)
    print(json.dumps(dict(address='t1',pid=pid+1 if os.getenv('BAD_PID') else pid)))
else: sys.exit(3)
`;

const reporter = `#!/usr/bin/env python3
import fcntl, json, pathlib, sys
home = pathlib.Path.home()
lock = home/'.local/state/herdr-core/worker-registry.lock'
if lock.exists():
    with open(lock) as f: fcntl.flock(f, fcntl.LOCK_EX | fcntl.LOCK_NB)
args = sys.argv[1:]
body = json.load(sys.stdin)
phase = args[1]
assert args[:8] == ['track',phase,'--write','--project',body['project'],'--input','-','--json']
cfg = json.loads((home/'.config/darkfactory/track.json').read_text())
if 'book' in cfg: target = ['--book',cfg['book'],'--fleet',cfg['fleet']]
else: target = ['--bridge',cfg['bridge'],'--track-key-file',cfg['track_key_file']]
assert args[8:] == target+['--spool-dir',cfg.get('spool_dir',cfg.get('book',cfg.get('track_key_file'))+'.track')]
expected = 'id project kind provider family model start_ms' if phase == 'start' else 'id project end_ms duration_ms status exit summary_code'
assert set(body) == set(expected.split())
with open(home/'reports','a') as f: print(json.dumps(body),file=f)
if (home/('reject-'+phase)).exists(): print('private diagnostic',file=sys.stderr); sys.exit(1)
status = 'pending' if (home/'offline').exists() else body.get('status','running')
print(json.dumps(dict(id='wrong' if (home/'bad-ack').exists() else body['id'], phase=phase, status=status,duplicate=False)))
`;

function fixture(t) {
  const f = copies(t);
  const { home, bin, env, run } = f;
  const launcher = join(bin, 'hc-space');
  const local = dir(join(home, '.local/bin'));
  const settings = dir(join(home, '.config/darkfactory'));
  const cfg = join(settings, 'track.json');
  const state = dir(join(home, '.local/state/herdr-core'));
  const store = dir(join(home, 'store'));
  const jobs = dir(join(store, 'jobs'));
  const fleet = join(settings, 'fleet.yaml');
  const book = join(store, 'book.db');
  const repo = dir(join(home, 'source folder'));
  const tree = join(home, 'linked-unrelated-name');
  const work = join(tree, 'nested');
  const plain = dir(join(home, 'plain'));
  const git = (...args) => success(run('git', ['-C', repo, ...args]));
  git('init', '-q');
  git('-c', 'user.name=Test', '-c', 'user.email=test@invalid', 'commit', '--allow-empty', '-qm', 'seed');
  git('worktree', 'add', '-q', '--detach', tree);
  dir(work);
  write(fleet, `projects:\n  - project: alpha\n    repo: ${repo}\n    spool: ${jobs}\n  - policy:\n      project: beta\n      repo: ${home}/other\n`);
  write(book, 'fixture');
  write(cfg, { fleet, book });
  write(join(local, 'hc'), core, 0o700);
  write(join(local, 'dfc'), reporter, 0o700);
  write(join(dir(join(home, '.config/herdr-core')), 'spaces-registry.json'), { lab: { id: 'lab-id', name: 'Lab' } });
  success(f.manage('install'));
  const start = (args, extra = {}, cwd = work) => run(launcher, ['Lab', '--cwd', cwd, ...args], extra);
  const actions = () => lines(join(home, 'actions'));
  const reports = () => lines(join(home, 'reports'));
  const registry = join(state, 'worker-registry.json');
  const worker = wid => json(registry).workers[wid];
  const intents = join(state, 'track-intents');
  const intent = id => json(join(intents, id));
  return { ...f, env, launcher, repo, tree, work, plain, local, state, cfg, jobs, fleet, store, book, start,
    actions, reports, registry, worker, intents, intent };
}

function pairCheck(f, kind, status, rc, summary, project = 'alpha') {
  const [start, end] = f.reports().slice(-2);
  assert.match(start.id, /^[a-f0-9]{32}$/);
  assert.deepEqual([start.project, start.kind, start.provider, start.family, start.model], [project, kind, 'none', 'none', 'none']);
  assert.deepEqual([end.id, end.project, end.status, end.exit, end.summary_code], [start.id, project, status, rc, summary]);
  assert.ok(start.start_ms > 0 && end.end_ms >= start.start_ms && end.duration_ms >= 0);
  const item = f.intent(start.id);
  assert.deepEqual(item.start, start);
  assert.deepEqual(item.finish, end);
  assert.ok(item.pid > 0 && item.proc_starttime_ticks > 0 && item.child_pid > 0 && item.child_starttime_ticks > 0);
  assert.equal(mode(f.intents), 0o700);
  assert.equal(mode(join(f.intents, start.id)), 0o600);
  return item;
}

test('installer exchanges one complete pinned generation, runs offline self-test, rolls back without touching registry/intents', t => {
  const f = fixture(t);
  const original = statSync(f.pair).ino;
  const candidate = statSync(f.bin).ino;
  for (const name of Object.keys(pins)) {
    assert.equal(hash(readFileSync(join(f.pair, name))), pins[name]);
    assert.notEqual(hash(readFileSync(join(f.bin, name))), pins[name]);
  }
  success(f.manage('--self-test'));
  assert.notEqual(f.manage('install').status, 0);
  success(f.start(['--bg', '--worker-id', 'w1', 'lead']));
  success(f.start(['--', 'true']));
  const state = read(f.registry);
  const intent = join(f.intents, f.reports().at(-1).id);
  const before = read(intent);
  success(f.manage('rollback'));
  assert.equal(statSync(f.bin).ino, original);
  assert.equal(statSync(f.pair).ino, candidate);
  for (const [name, sha] of Object.entries(pins)) assert.equal(hash(readFileSync(join(f.bin, name))), sha);
  assert.equal(read(f.registry), state);
  assert.equal(read(intent), before);
  assert.notEqual(f.manage('rollback').status, 0);
  success(f.manage('install'));
  success(f.manage('self-test'));
});

test('installer rejects drift of either pin, linked input, unrelated files, altered adapter or rollback generation', t => {
  for (const name of Object.keys(pins)) {
    const f = copies(t);
    const path = join(f.bin, name);
    appendFileSync(path, '# changed');
    const before = hash(readFileSync(path));
    assert.notEqual(f.manage('install').status, 0);
    assert.equal(hash(readFileSync(path)), before);
    assert.equal(existsSync(f.pair), false);
  }
  const f = copies(t);
  const tools = dir(join(f.home, 'source'));
  for (const name of ['track-install.py', 'track-run.sh', 'track-hook.py']) {
    copyFileSync(join(here, name), join(tools, name));
    chmodSync(join(tools, name), 0o775);
  }
  const sourceInstall = () => f.run(join(tools, 'track-install.py'), ['install', '--dir', f.bin]);
  const source = join(tools, 'track-run.sh');
  appendFileSync(source, '# changed');
  assert.notEqual(sourceInstall().status, 0);
  assert.equal(existsSync(f.pair), false);
  write(source, read(join(here, 'track-run.sh')));
  const path = join(f.bin, 'hc-space');
  const other = join(f.home, 'other');
  renameSync(path, other);
  symlinkSync(other, path);
  assert.notEqual(f.manage('install').status, 0);
  unlinkSync(path);
  linkSync(other, path);
  assert.notEqual(f.manage('install').status, 0);
  unlinkSync(other);
  write(join(f.bin, 'unrelated'), 'data');
  assert.notEqual(f.manage('install').status, 0);
  unlinkSync(join(f.bin, 'unrelated'));
  success(sourceInstall());
  const active = statSync(f.bin).ino;
  for (const file of [join(f.bin, 'track-hook.py'), join(f.bin, 'hc-space-run'), join(f.pair, 'hc-space')]) {
    const bytes = read(file);
    appendFileSync(file, '# changed');
    assert.notEqual(f.manage('self-test').status, 0);
    assert.notEqual(f.manage('rollback').status, 0);
    assert.equal(statSync(f.bin).ino, active);
    write(file, bytes);
  }
});

test('real linked Git tree, foreground parameterized Pi: reserved before spawn, verified start only, unmodified wait exit', t => {
  const f = fixture(t);
  const prompt = 'private text --track-project beta';
  const result = f.start(['--name', 'first', '--worker-id', 'w1', '--pin-open', '--item-id', '7',
    '--track-kind', 'benchmark', '--persist', '--model', 'openai/gpt-6.3-astra', '--', prompt], { WAIT_RC: '19' });
  assert.equal(result.status, 19, result.stderr);
  const rec = f.worker('w1');
  const [start] = f.reports();
  assert.equal(f.reports().length, 1);
  assert.equal(start.id, json(join(f.home, 'reserved')).start.id);
  assert.deepEqual(rec.track.start, start);
  assert.deepEqual(rec.track.route, ['pi', 'openai', 'gpt-6.3-astra-persistent']);
  assert.deepEqual(start, { id: start.id, project: 'alpha', kind: 'benchmark', provider: 'pi', family: 'openai',
    model: 'gpt-6.3-astra', start_ms: start.start_ms });
  assert.equal(rec.track.start_ack, 'running');
  assert.equal(rec.worktree_root, f.tree);
  assert.equal(rec.pid, process.pid);
  assert.equal(rec.proc_starttime_ticks, Number(read(`/proc/${process.pid}/stat`).split(') ').at(-1).split(' ')[19]));
  assert.equal(rec.keep_open, true);
  assert.equal(rec.item_id, 7);
  assert.equal(mode(f.registry), 0o600);
  const rc = f.actions().find(a => a[0] === 'run');
  for (const flag of ['--keep', '--bg', '--json', 'herdr.space=lab-id', 'space=lab-id', `hc.nonce=${rec.launch_nonce}`,
    'hc.worker_id=w1', 'gpt-6.3-astra-persistent']) assert.ok(rc.includes(flag));
  assert.ok(!rc.includes('--track-kind'));
  assert.deepEqual(f.actions().slice(-3), [['wait', '--timeout', '30', 't1'], ['send', '--if', 'idle', '--json', 't1', prompt], ['wait', 't1']]);
  for (const sensitive of [prompt, f.tree, rec.launch_nonce, 'w1']) assert.ok(!JSON.stringify(start).includes(sensitive));
  assert.match(f.start(['--worker-id', 'w2', 'lead']).stderr, /write_lock_busy/);
  assert.equal(f.reports().length, 1, 'done is not a successful settlement');
});

test('background Pi, Codex and AGY bind the actual allowed provider; --ro, lessons and policy fences survive', t => {
  const f = fixture(t);
  write(join(dir(join(f.home, '.config/darkfactory/canon')), 'LESSONS.md'), 'lesson');
  const args = ['--bg', '--worker-id', 'ro1', '--ro', '--model', 'opencode-go/deepseek-v4.1-flash', 'private'];
  const r = f.start(args);
  success(r);
  const info = JSON.parse(r.stdout);
  const rec = f.worker('ro1');
  assert.equal(info.launch_nonce, rec.launch_nonce);
  assert.equal(info.worker_id, rec.worker_id);
  assert.equal(rec.ro, true);
  const action = f.actions().find(a => a[0] === 'run');
  assert.ok(action.includes('read,grep,find,ls') && !action.includes('--no-session'));
  assert.match(action.join(' '), /LESSONS.md hook/);
  assert.equal(f.actions().filter(a => a[0] === 'wait').length, 1);
  assert.match(f.start(args).stderr, /duplicate_worker_id/);
  success(f.start(['--bg', '--ro', '--agent', 'codex', '--model', 'gpt-6.3-astra']));
  success(f.start(['--bg', '--agent', 'agy', '--model', 'claude-opus-5-5'], {}, f.repo));
  assert.deepEqual(f.reports().map(r => [r.provider, r.family, r.model]), [
    ['opencode-go', 'deepseek', 'deepseek-v4.1-flash'], ['codex', 'openai', 'gpt-6.3-astra'], ['agy', 'anthropic', 'claude-opus-5.5'],
  ]);
  write(join(f.home, '.config/herdr-core/gemini-shield-until.txt'), '2099-01-01T00:00:00Z');
  assert.match(f.start(['--agent', 'agy', '--model', 'gemini-helium']).stderr, /Shield/);
  assert.match(f.start(['--agent', 'agy', '--model', 'gemini-helium', '--ro'], { ALLOW_GEMINI_WORKER: '1' }).stderr, /not enforced/);
  assert.match(f.start(['pi', '--print', 'ignored']).stderr, /FORBIDDEN/);
  assert.equal(f.start(['--model', 'unmapped/arbitrary']).status, 2);
  assert.equal(f.reports().length, 3);
});

test('legacy template, raw and interactive CLI use the registered path, not metadata mined from arguments', t => {
  for (const args of [['lead'], ['--raw', 'echo', 'private'], ['pi', '--model', 'private']]) {
    const f = fixture(t);
    success(f.start(['--bg', '--track-project=alpha', '--worker-id', 'legacy', ...args]));
    const rec = f.worker('legacy');
    assert.equal(rec.track.attached, true);
    assert.equal(f.reports().length, 1);
    assert.deepEqual([rec.track.start.kind, rec.track.start.model], ['research', 'none']);
    assert.ok(!JSON.stringify(rec.track).includes('private'));
    assert.equal(f.actions().filter(a => a[0] === 'wait' || a[0] === 'send').length, 0);
  }
});

test('reject conflicting, duplicate, malformed, ambiguous or absent enrollment and unsafe spool before launch', t => {
  const f = fixture(t);
  for (const args of [['--track-project', 'beta', 'true'], ['--track-kind', 'code', 'true'],
    ['--track-project', 'alpha', '--track-project', 'alpha', 'true'], ['--track-kind'],
    ['--track-kind', 'shell'], ['--track-project=unknown', 'true'], ['--label', 'hc.nonce=other', 'lead'],
    ['--cwd', f.repo, 'true']]) assert.equal(f.start(args).status, 2);
  assert.equal(f.start(['true'], {}, f.plain).status, 2);
  const clone = dir(join(f.home, 'different', 'source folder'));
  success(f.run('git', ['init', '-q', clone]));
  assert.equal(f.start(['true'], {}, clone).status, 2);
  const original = read(f.fleet);
  appendFileSync(f.fleet, `  - project: gamma\n    repo: ${f.tree}\n`);
  assert.equal(f.start(['true']).status, 2);
  write(f.fleet, original);
  chmodSync(f.fleet, 0o644);
  assert.equal(f.start(['true']).status, 2);
  chmodSync(f.fleet, 0o600);
  symlinkSync(f.plain, f.book + '.track');
  assert.equal(f.start(['true']).status, 2);
  assert.deepEqual(f.actions(), []);
  assert.deepEqual(f.reports(), []);
  success(f.start([], {}, f.plain));
  assert.equal(f.actions()[0][0], 'run');
  assert.equal(existsSync(f.intents), false, 'bare navigation does not create a run');
});

test('wrapper captures actual child PID, inherits stdin/out, suppresses command banner and preserves exit before linger', async t => {
  const f = fixture(t);
  const marker = 'private-arg';
  const child = spawn(f.launcher, ['Lab', '--cwd', f.plain, '--track-project', 'beta', '--track-kind', 'colab',
    '--worker-id', 'job1', '--bg', '--linger', '60', '--', '/bin/sh', '-c',
    'echo child-ready; read line; echo "answer=$line pid=$$"; exit 37', marker, '--track-kind', 'ignored'], { cwd: f.home, env: f.env });
  t.after(() => { if (child.exitCode === null) child.kill(); });
  const closed = once(child, 'close');
  let stdout = '', stderr = '', swapped = false;
  child.stderr.on('data', chunk => { stderr += chunk; });
  const timer = setTimeout(() => child.kill(), 6000);
  t.after(() => clearTimeout(timer));
  for await (const chunk of child.stdout) {
    stdout += chunk;
    if (!swapped && stdout.includes('child-ready')) {
      assert.equal(f.reports().length, 1);
      success(f.manage('rollback'));
      swapped = true;
      child.stdin.write('real-input\n');
    }
    if (stdout.includes('Tab stays open')) {
      assert.equal(child.exitCode, null);
      assert.equal(f.reports().length, 2);
      const rec = pairCheck(f, 'colab', 'failed', 37, 'nonzero', 'beta');
      assert.equal(rec.pid, child.pid);
      assert.equal(rec.worker_id, 'job1');
      assert.ok(stdout.includes(`answer=real-input pid=${rec.child_pid}`));
      child.stdin.end();
    }
  }
  assert.deepEqual(await closed, [37, null], stderr);
  assert.match(stdout, /Tab stays open/);
  for (const sensitive of [marker, 'CMD:', 'CWD:', f.plain]) {
    assert.ok(!(stdout + stderr + JSON.stringify(f.reports())).includes(sensitive));
  }
});

test('shell alias, research, experiment and signal: stable, private, distinct terminal pairs and no lingering compute', t => {
  const f = fixture(t);
  write(join(f.home, 'offline'), '');
  for (const [kind, rc] of [['shell', 0], ['research', 73], ['experiment', 0]]) {
    const result = f.start(['--track-kind=' + kind, '--', '/bin/sh', '-c', `exit ${rc}`]);
    assert.equal(result.status, rc, result.stderr);
    const item = pairCheck(f, kind === 'shell' ? 'experiment' : kind, rc ? 'failed' : 'ok', rc, rc ? 'nonzero' : 'completed');
    assert.equal(item.start_ack, 'pending');
    assert.equal(item.finish_ack, 'pending');
    assert.ok(!result.stdout.includes('Tab stays open'));
  }
  assert.equal(f.start(['--', '/bin/sh', '-c', 'kill -TERM $$']).status, 143);
  const item = pairCheck(f, 'experiment', 'failed', 143, 'signal');
  assert.equal(f.reports().length, 8);
  assert.equal(new Set(f.reports().map(r => r.id)).size, 4);
  assert.notEqual(f.run(join(f.bin, 'track-run.sh'), [item.start.id, '--', 'true']).status, 0);
  assert.equal(f.reports().length, 8, 'an intent cannot attach twice');
});

test('unattached and ambiguous launches retain their reservation; failed/malformed ack blocks execution, finish gap retains exit', t => {
  const f = fixture(t);
  assert.equal(f.start(['true'], { NO_WRAPPER: '1' }).status, 38);
  const [id] = readdirSync(f.intents);
  assert.equal(f.intent(id).pid, undefined);
  assert.deepEqual(f.reports(), []);
  const marker = join(f.home, 'ran');
  write(join(f.home, 'bad-ack'), '');
  assert.equal(f.start(['touch', marker]).status, 125);
  assert.equal(existsSync(marker), false);
  const refused = f.intent(f.reports()[0].id);
  assert.equal(refused.start_ack, undefined);
  assert.equal(refused.finish.summary_code, 'launch_failed');
  assert.equal(refused.finish.exit, null);
  unlinkSync(join(f.home, 'bad-ack'));
  write(join(f.home, 'reject-finish'), '');
  const result = f.start(['--', '/bin/sh', '-c', 'exit 29']);
  assert.equal(result.status, 29);
  assert.match(result.stderr, /TRACK_DELIVERY_GAP/);
  assert.ok(!result.stderr.includes('private diagnostic'));
  const item = pairCheck(f, 'experiment', 'failed', 29, 'nonzero');
  assert.equal(item.finish_ack, undefined);
});

test('nonce, worker and PID fences; ambiguous run waits for reconciliation, proven missing emits one failed pair', t => {
  for (const extra of [{ BAD_LABEL: 'hc.nonce' }, { BAD_LABEL: 'hc.worker_id' }, { BAD_PID: '1' }, { FAIL_GET: '1' }]) {
    const f = fixture(t);
    assert.notEqual(f.start(['--bg', '--worker-id', 'w', '--model', 'openai/gpt-6.3-astra', 'task'], extra).status, 0);
    assert.equal(f.worker('w').task_outcome, 'launching');
    assert.ok(!f.actions().some(a => a[0] === 'send'));
    assert.deepEqual(f.reports(), []);
  }
  const unclear = fixture(t);
  assert.equal(unclear.start(['--bg', '--worker-id', 'w', 'studio'], { FAIL_RUN: 'attached', TERM_PID: '0' }).status, 42);
  assert.equal(unclear.worker('w').task_outcome, 'launching');
  assert.equal(unclear.worker('w').process_liveness, 'unverifiable');
  assert.deepEqual(unclear.reports(), []);
  for (const [fail, rc] of [['absent', 41], ['attached', 42], ['parse', 1]]) {
    const f = fixture(t);
    const result = f.start(['--bg', '--worker-id', 'w', 'studio'], { FAIL_RUN: fail });
    assert.equal(result.status, rc, result.stderr);
    if (fail === 'absent') {
      assert.equal(f.worker('w').task_outcome, 'launching');
      assert.equal(f.reports().length, 0);
      const reg = json(f.registry);
      reg.workers.w.created_utc = '2001-01-01T00:00:00Z';
      write(f.registry, reg);
      success(f.run(f.launcher, ['worker', 'status', 'w'], { FAIL_LS: '1' }));
      assert.equal(f.reports().length, 0);
    }
    for (let i = 0; i < 2; i++) success(f.run(f.launcher, ['worker', 'status', 'w']));
    const [start, finish] = f.reports();
    assert.equal(start.id, f.worker('w').track.start.id);
    assert.equal(f.reports().length, fail === 'absent' ? 2 : 1);
    if (fail === 'absent') assert.deepEqual([finish.id, finish.status, finish.summary_code, finish.exit],
      [start.id, 'infra_failed', 'launch_failed', null]);
  }
});

test('actual pseudo-TTY, forwarded signal, and Enter-to-shell handoff keep the compute boundary', t => {
  const f = fixture(t);
  const tty = f.run('python3', ['-IB', '-c',
    'import os, pty, sys; sys.exit(os.waitstatus_to_exitcode(pty.spawn(sys.argv[1:])))',
    f.launcher, 'Lab', '--cwd', f.work, '--', '/bin/sh', '-c',
    'test -t 0 && test -t 1 && test -t 2 && echo tty-ready || exit 12']);
  success(tty);
  assert.match(tty.stdout, /tty-ready/);
  pairCheck(f, 'experiment', 'ok', 0, 'completed');
  const signal = f.start(['--linger', '60', '--', '/bin/sh', '-c', 'kill -TERM "$PPID"; exec sleep 2']);
  assert.equal(signal.status, 143, signal.stderr);
  assert.doesNotMatch(signal.stdout, /Tab stays open/);
  pairCheck(f, 'experiment', 'cancelled', 143, 'signal');
  const shell = join(f.home, 'shell');
  write(shell, '#!/bin/sh\ntest "$1" = -i && test "$(wc -l < "$HOME/reports")" = 6 || exit 2\necho review-shell\n', 0o700);
  const r = spawnSync(f.launcher, ['Lab', '--cwd', f.work, '--linger', '20', '--', 'true'],
    { cwd: f.home, env: { ...f.env, SHELL: shell }, input: '\n', encoding: 'utf8', timeout: 6000 });
  success(r);
  assert.match(r.stdout, /review-shell/);
  pairCheck(f, 'experiment', 'ok', 0, 'completed');
  assert.equal(f.reports().length, 6);
  const handled = f.start(['--', '/bin/sh', '-c', `trap 'exit 17' TERM; kill -TERM "$PPID"; sleep 0.3`]);
  assert.equal(handled.status, 17, handled.stderr);
  pairCheck(f, 'experiment', 'cancelled', 17, 'signal');
});

test('registered admission error withholds send and retries identical bytes outside registry lock', t => {
  const f = fixture(t);
  const reject = join(f.home, 'reject-start');
  write(reject, '');
  const r = f.start(['--worker-id', 'retry', '--model', 'openai/gpt-6.3-astra', 'private']);
  assert.equal(r.status, 1);
  assert.doesNotMatch(r.stderr, /private/);
  assert.equal(f.worker('retry').track.start_ack, undefined);
  assert.ok(!f.actions().some(a => a[0] === 'send'));
  unlinkSync(reject);
  success(f.run(f.launcher, ['worker', 'status', 'retry']));
  assert.equal(f.worker('retry').track.start_ack, 'running');
  const [first, second] = f.reports();
  assert.deepEqual(first, second);
});

function bridgeConfig(f, port) {
  const file = join(f.store, 'grant');
  write(file, { reporter_id: 'fixture', projects: ['alpha'], bearer: randomBytes(32).toString('hex'),
    signing_key: randomBytes(32).toString('hex') });
  const cfg = { fleet: f.fleet, bridge: `http://127.0.0.1:${port}`, track_key_file: file, spool_dir: join(f.store, 'spool') };
  write(f.cfg, cfg);
  return cfg;
}

test('remote target is scoped to the reporter grant before spawn; strict JSON enrollment and custom spool', t => {
  const f = fixture(t);
  const cfg = bridgeConfig(f, 1);
  write(f.fleet, { projects: [{ policy: { project: 'alpha', repo: f.repo } }, { project: 'beta', repo: f.plain }] });
  assert.equal(f.start(['--track-project', 'beta', 'true'], {}, f.plain).status, 2);
  write(f.cfg, { ...cfg, bridge: 'http://0.0.0.0:1' });
  assert.equal(f.start(['true']).status, 2);
  assert.deepEqual(f.actions(), []);
  write(f.cfg, cfg);
  success(f.start(['--track-kind', 'research', '--', 'true']));
  pairCheck(f, 'research', 'ok', 0, 'completed');
});

// Optional integration with a freshly built v3/cmd/df3, not the installed
// runtime (which may predate track). The only listener is a local test peer.
if (process.env.TRACK_TEST_DFC) test('real dfc track: offline start + pre-linger finish, then ordered loopback flush', async t => {
  const f = fixture(t);
  const binary = join(f.local, 'dfc');
  copyFileSync(process.env.TRACK_TEST_DFC, binary);
  chmodSync(binary, 0o700);
  const seen = [];
  let offline = true;
  const server = createServer(async (req, res) => {
    let raw = '';
    for await (const chunk of req) raw += chunk;
    if (offline) { res.writeHead(503).end(); return; }
    const { record, phase, version } = JSON.parse(raw);
    seen.push({ url: req.url, phase, version, record });
    res.writeHead(201, { 'Content-Type': 'application/json' }).end(JSON.stringify({
      id: record.id, phase, status: record.status ?? 'running', duplicate: false,
    }));
  });
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  t.after(() => server.close());
  const cfg = bridgeConfig(f, server.address().port);
  const invoke = async (file, args) => {
    const p = spawn(file, args, { cwd: f.home, env: f.env, stdio: 'ignore', timeout: 10000 });
    return (await once(p, 'close'))[0];
  };
  assert.equal(await invoke(f.launcher, ['Lab', '--cwd', f.work, '--track-kind', 'benchmark', '--', '/bin/sh', '-c', 'exit 31']), 31);
  const [id] = readdirSync(f.intents);
  const rec = f.intent(id);
  assert.equal(rec.start_ack, 'pending');
  assert.equal(rec.finish_ack, 'pending');
  for (const phase of ['start', 'finish']) assert.deepEqual(readdirSync(join(cfg.spool_dir, phase)), [id]);
  // Respect the reporter's persisted retry deadline (including jitter).
  const next = json(join(cfg.spool_dir, 'start', id)).next_ms;
  assert.ok(Number.isSafeInteger(next) && next < Date.now() + 5000);
  offline = false;
  await delay(Math.max(0, next - Date.now()) + 50);
  assert.equal(await invoke(binary, ['track', 'flush', '--write', '--json', '--spool-dir', cfg.spool_dir,
    '--bridge', cfg.bridge, '--track-key-file', cfg.track_key_file]), 0);
  assert.deepEqual(seen, ['start', 'finish'].map(phase => ({ url: '/api/track', phase, version: 1, record: rec[phase] })));
  for (const phase of ['start', 'finish', 'reserve']) assert.deepEqual(readdirSync(join(cfg.spool_dir, phase)), []);
  assert.equal(await invoke(f.launcher, ['Lab', '--cwd', f.work, '--worker-id', 'interactive', '--bg',
    '--model', 'openai/gpt-6.3-astra', '--persist', 'private']), 0);
  assert.equal(f.worker('interactive').track.start_ack, 'running');
  assert.deepEqual(seen.at(-1).record, f.worker('interactive').track.start);
  assert.equal(seen.length, 3);
});

function receipt(f, prefix) {
  const run = 'r1', pid = process.pid, nonce = randomBytes(24).toString('hex');
  const job = { ID: run, Project: 'alpha', Tree: f.tree, Task: 'T4', Role: 'worker', Seat: { Provider: 'pi' }, Profile: 'hardened' };
  const terminal = { Dir: f.tree, Tab: 'task', Mode: 'pi', Argv: ['pi', 'private'] };
  const labels = { 'herdr.space': 'lab-id', space: 'lab-id', 'herdr.tab': terminal.Tab,
    [prefix + 'run']: hash(nonce), [prefix + 'task']: job.Task, [prefix + 'role']: job.Role,
    [prefix + 'agent']: 'pi', [prefix + 'mode']: terminal.Mode, [prefix + 'profile']: job.Profile };
  write(join(f.jobs, run), { Job: job, Terminal: terminal, Nonce: nonce, Space: 'lab-id' });
  write(join(f.jobs, run + '.terminal'), { PID: pid, Address: 't9' });
  write(join(f.jobs, run + '.pid'), String(pid));
  write(join(f.home, 'live'), { name: run, address: 't9', pid, state: 'live', cwd: f.tree, labels, argv: terminal.Argv });
  return { DF_RUN_ID: run, DF3_RUN_ID: run };
}

test('only an enrolled controller ticket + terminal receipt + live ancestor/labels can exclude df.* and df3.*', t => {
  for (const prefix of ['df.', 'df3.']) {
    const f = fixture(t);
    const extra = receipt(f, prefix);
    success(f.start(['--', 'true'], extra));
    assert.ok(!existsSync(f.intents));
    success(f.start(['--ro', '--model', 'openai/gpt-6.3-astra', '--bg', '--worker-id', 'owned'], extra));
    assert.equal(f.worker('owned').track, undefined);
    assert.deepEqual(f.reports(), []);
    receipt(f, prefix);
    const tab = json(join(f.home, 'live'));
    tab.labels[prefix + 'run'] = hash('not the receipt nonce');
    write(join(f.home, 'live'), tab);
    success(f.start(['--label', prefix + 'role=worker', 'true'], extra));
    pairCheck(f, 'experiment', 'ok', 0, 'completed');
    receipt(f, prefix);
    write(join(f.jobs, 'r1.terminal'), { PID: process.pid + 1, Address: 't9' });
    success(f.start(['--label', prefix + 'run=fake', 'true'], extra));
    assert.equal(f.reports().length, 4);
  }
});
