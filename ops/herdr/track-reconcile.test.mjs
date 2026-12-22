import assert from 'node:assert/strict';
import { spawn, spawnSync } from 'node:child_process';
import { createHmac, randomBytes } from 'node:crypto';
import { once } from 'node:events';
import {
  chmodSync, copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync,
  readdirSync, rmSync, statSync, unlinkSync, writeFileSync,
} from 'node:fs';
import { createServer } from 'node:http';
import { homedir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { setTimeout as delay } from 'node:timers/promises';

const here = import.meta.dirname;
const source = process.env.HC_SPACE_BASELINE_DIR || join(homedir(), '.local/bin');
const read = path => readFileSync(path, 'utf8');
const json = path => JSON.parse(read(path));
const lines = path => existsSync(path) ? read(path).trim().split('\n').map(JSON.parse) : [];
const write = (path, data, mode = 0o600) => writeFileSync(path, typeof data === 'string' ? data : JSON.stringify(data), { mode });
const dir = path => { mkdirSync(path, { recursive: true, mode: 0o700 }); return path; };
const success = r => assert.equal(r.status, 0, `${r.error || r.signal || ''} ${r.stderr} ${r.stdout}`);
const opaque = /^[a-f0-9]{32}$/;

// Use the real patched launcher, /proc start ticks, atomic files and locks.
// Only the Core, reporter and clock are test doubles. Never call host tools.
const core = `#!/usr/bin/env python3
import json, os, pathlib, subprocess, sys
home = pathlib.Path.home()
live = home/'live'
cmd, *args = sys.argv[1:]
with open(home/'actions','a') as f: print(json.dumps(cmd),file=f)
if cmd == 'ls':
    if os.getenv('FAIL_LS'): sys.exit(1)
    print(json.dumps([json.loads(live.read_text())] if live.exists() else []))
elif cmd == 'get':
    if os.getenv('FAIL_GET'): sys.exit(1)
    if not live.exists(): sys.exit('not found')
    print(live.read_text())
elif cmd == 'send':
    if os.getenv('FAIL_SEND'): sys.exit(1)
    if os.getenv('LOST_SEND'): sys.exit(0)
    print(json.dumps(dict(started=not os.getenv('NO_START'),turn=json.loads(live.read_text())['turn']+1)))
elif cmd == 'run':
    if '--track-id' in args:
        if os.getenv('NO_WRAPPER'): sys.exit(38)
        ident = args[args.index('--track-id')+1]
        # The live wrapper disappears immediately after a real admission,
        # before it can write the exit intent. Reap both private processes.
        child = os.fork()
        if child == 0:
            r = subprocess.run([home/'copies/track-hook.py','start',ident,str(os.getppid()),str(os.getpid())])
            os._exit(r.returncode)
        sys.exit(os.waitpid(child,0)[1] >> 8)
    if os.getenv('ABORT'): sys.exit(39)
    labels = dict(args[i+1].split('=',1) for i,a in enumerate(args) if a == '--label')
    info = dict(address='t1', pid=int(os.environ['TEST_PID']), name='unit', state='live',
                turn=1, labels=labels, status=dict(state='done'), cwd=str(home/'work'))
    live.write_text(json.dumps(info))
    if os.getenv('LOST_REPLY'): sys.exit(40)
    print(json.dumps(info))
elif cmd == 'rm': live.unlink()
elif cmd not in ('keep','wait'): sys.exit(1)
`;
const reporter = `#!/usr/bin/env python3
import fcntl, json, pathlib, sys
home = pathlib.Path.home()
with open(home/'.local/state/herdr-core/worker-registry.lock', 'a') as f:
    fcntl.flock(f, fcntl.LOCK_EX | fcntl.LOCK_NB)
phase = sys.argv[2]
body = json.load(sys.stdin)
fields = {'id','project','kind','provider','family','model','start_ms'} if phase == 'start' else {'id','project','end_ms','duration_ms','status','exit','summary_code'}
if phase == 'start' and 'parent_id' in body: fields.add('parent_id')
assert set(body) == fields and body['project'] == 'alpha'
if phase == 'finish' and (home/'reject').exists():
    (home/'rejected').write_text(json.dumps(body)); sys.exit(1)
with open(home/'reports','a') as f: print(json.dumps(body),file=f)
print(json.dumps(dict(id=body['id'],phase=phase,duplicate=False,status=body.get('status','running'))))
`;

function fixture(t, port) {
  const home = mkdtempSync(join(here, '.reconcile-test-'));
  t.after(() => rmSync(home, { recursive: true, force: true }));
  const env = { HOME: home, TMPDIR: home, PATH: '/usr/bin:/bin', GIT_CEILING_DIRECTORIES: home,
    GIT_CONFIG_GLOBAL: '/dev/null', GIT_CONFIG_NOSYSTEM: '1', TEST_PID: String(process.pid) };
  const run = (file, args, extra = {}) => spawnSync(file, args, { cwd: home, env: { ...env, ...extra }, input: '', encoding: 'utf8', timeout: 12000 });
  const copies = dir(join(home, 'copies'));
  for (const name of ['hc-space', 'hc-space-run']) {
    copyFileSync(join(source, name), join(copies, name));
    chmodSync(join(copies, name), 0o700);
  }
  const launcher = join(copies, 'hc-space');
  const hook = join(copies, 'track-hook.py');
  const local = dir(join(home, '.local/bin'));
  const work = dir(join(home, 'work'));
  const state = dir(join(home, '.local/state/herdr-core'));
  const registry = join(state, 'worker-registry.json');
  const pending = join(state, 'pending-escalations.json');
  const intents = join(state, 'track-intents');
  const live = join(home, 'live');
  const config = dir(join(home, '.config/darkfactory'));
  const fleet = join(config, 'fleet.json');
  const grant = { reporter_id: 'private-reporter', projects: ['alpha'], bearer: randomBytes(32).toString('hex'), signing_key: randomBytes(32).toString('hex') };
  const target = join(config, 'target');
  write(target, port ? grant : 'fixture');
  write(fleet, { projects: [{ project: 'alpha', repo: work }] });
  write(join(config, 'track.json'), port ? { fleet, bridge: `http://127.0.0.1:${port}`, track_key_file: target } : { fleet, book: target });
  write(join(dir(join(home, '.config/herdr-core')), 'spaces-registry.json'), { lab: { id: 'test-space', name: 'Lab' } });
  write(join(local, 'hc'), core, 0o700);
  write(join(local, 'dfc'), reporter, 0o700);
  write(join(local, 'df-items'), '#!/bin/sh\ntouch "$HOME/old-rpc"; exit 1\n', 0o700);
  success(run(join(here, 'track-install.py'), ['install', '--dir', copies]));
  assert.doesNotMatch(read(launcher), /df-items|df_items_runner/);
  const command = ['Lab', '--cwd', work, '--track-project', 'alpha'];
  const start = (id = 'w', extra = {}, opts = []) => run(launcher, [...command, '--worker-id', id, '--bg', '--model', 'openai/gpt-6.3-astra', ...opts], extra);
  const worker = (id = 'w') => json(registry).workers[id];
  const cli = (args, extra) => run(launcher, ['worker', ...args, '--json'], extra);
  const status = (id = 'w', extra) => success(cli(['status', id], extra));
  const settle = (turn, outcome = 'ok', extra) => cli(['settle', 'w', '--turn', String(turn), '--outcome', outcome], extra);
  const update = fields => write(live, { ...json(live), ...fields });
  const expireLaunch = id => {
    const reg = json(registry);
    reg.workers[id].created_utc = '2001-01-01T00:00:00Z';
    write(registry, reg);
  };
  // Advance wall clock for one invocation, without modifying a frozen phase.
  const future = ms => run('python3', ['-IB', '-c', `import runpy, sys, time
now = time.time_ns
time.time_ns = lambda: now()+${ms}*1000000
sys.argv = sys.argv[1:]
runpy.run_path(sys.argv[0],run_name='__main__')`, launcher, '--track-reconcile']);
  const reconcile = extra => run(hook, ['reconcile'], extra);
  const tick = async () => {
    const p = spawn(hook, ['reconcile'], { cwd: home, env, stdio: ['ignore', 'pipe', 'pipe'], timeout: 10000 });
    let stdout = '', stderr = '';
    p.stdout.on('data', chunk => { stdout += chunk; });
    p.stderr.on('data', chunk => { stderr += chunk; });
    const [status] = await once(p, 'close');
    return { status, stdout, stderr };
  };
  return { home, state, registry, pending, intents, grant, live, start, status, worker, cli, settle, update, expireLaunch, future, reconcile, tick,
    env, run, local, work, fleet, target,
    shell: extra => run(launcher, [...command, '--', 'true'], extra), reports: () => lines(join(home, 'reports')), actions: () => lines(join(home, 'actions')) };
}

function pair(f, n, status, code, exit = null) {
  const [start, end] = f.reports().slice(2*n, 2*n+2);
  assert.match(start.id, opaque);
  assert.deepEqual([end.id, end.status, end.summary_code, end.exit], [start.id, status, code, exit]);
  assert.ok(end.end_ms >= start.start_ms && end.duration_ms >= 0);
  return start;
}

test('aborted launch: grace, unavailable ls/get, then exactly one missing-launch pair and one retry', t => {
  const f = fixture(t);
  assert.equal(f.start('w', { ABORT: '1' }).status, 39);
  success(f.reconcile());
  assert.equal(f.worker().task_outcome, 'launching');
  f.expireLaunch('w');
  f.status('w', { FAIL_LS: '1' });
  write(f.live, { address: 'foreign', state: 'live', labels: {} });
  f.status('w', { FAIL_GET: '1' });
  assert.equal(f.worker().task_outcome, 'launching');
  assert.deepEqual(f.reports(), []);
  unlinkSync(f.live);
  for (let n = 0; n < 3; n++) success(f.reconcile());
  assert.equal(f.reports().length, 2);
  assert.deepEqual(pair(f, 0, 'infra_failed', 'launch_failed'), f.worker().track.start);
  assert.equal(f.worker().infra_retry_count, 1);
  assert.equal(existsSync(f.pending), false);
});

test('dormant is not settled: bounded window, immutable observed end, late settlement only audits once', t => {
  const f = fixture(t);
  assert.equal(f.start('w', { LOST_REPLY: '1' }).status, 40);
  f.status();
  const done = f.worker().track.dormant;
  assert.equal(f.worker().session_state, 'ended_dormant');
  assert.equal(f.worker().task_outcome, 'running');
  success(f.future(15000));
  assert.equal(f.reports().length, 1);
  success(f.future(31000));
  success(f.reconcile());
  pair(f, 0, 'unknown', 'turn_unconfirmed');
  assert.deepEqual(f.reports()[1], done);
  success(f.settle(1));
  assert.notEqual(f.settle(1, 'failed').status, 0);
  const rec = f.worker();
  assert.notEqual(rec.task_outcome, 'settled_ok');
  assert.deepEqual(rec.track.finish, done);
  assert.equal(Object.keys(rec.track_signals).length, 1);
  const audit = rec.track_signals['late_settlement:' + done.id];
  assert.deepEqual([audit.track_id, audit.turn, audit.outcome], [done.id, 1, 'ok']);
  assert.equal(f.reports().length, 2);
});

test('trusted settlement, delivery gap, concurrent restart and release converge on the original immutable pair', async t => {
  const f = fixture(t);
  success(f.start());
  const reject = join(f.home, 'reject');
  write(reject, '');
  success(f.settle(1));
  const recorded = f.worker().track.finish;
  assert.deepEqual(recorded, json(join(f.home, 'rejected')));
  assert.equal(f.worker().track.finish_ack, undefined);
  unlinkSync(reject);
  for (const r of await Promise.all([f.tick(), f.tick(), f.tick()])) success(r);
  assert.deepEqual(f.reports()[1], recorded);
  pair(f, 0, 'ok', 'completed');
  assert.notEqual(f.settle(1).status, 0);
  f.update({ state: 'finished', exit_code: 0 });
  success(f.cli(['release', 'w']));
  success(f.reconcile());
  assert.equal(f.worker().session_state, 'closed');
  assert.equal(f.reports().length, 2);
});

test('abandon and nonzero/zero launcher exits never convert an uncertain turn into success', t => {
  const f = fixture(t);
  success(f.start());
  f.update({ status: { state: 'working' } });
  success(f.cli(['abandon', 'w', '--reason', 'private reason']));
  f.update({ state: 'finished', exit_code: 0 });
  success(f.reconcile());
  assert.notEqual(f.settle(1).status, 0);
  pair(f, 0, 'cancelled', 'abandoned');
  assert.ok(!JSON.stringify(f.reports()).includes('private reason'));
  success(f.start('second'));
  f.update({ state: 'finished', exit_code: 0 });
  success(f.reconcile());
  pair(f, 1, 'unknown', 'lost');
  success(f.start('third'));
  f.update({ state: 'finished', exit_code: 137, signal: 9 });
  success(f.reconcile());
  success(f.reconcile());
  pair(f, 2, 'infra_failed', 'signal', 137);
  assert.equal(f.reports().length, 6);
});

test('idle continue creates a single child after successful send, fences stale done, detects manual next turn', t => {
  const f = fixture(t);
  success(f.start());
  const send = extra => f.cli(['continue', 'w', 'private follow-up'], extra);
  for (const extra of [{ FAIL_SEND: '1' }, { NO_START: '1' }, { LOST_SEND: '1' }]) assert.notEqual(send(extra).status, 0);
  assert.equal(f.reports().length, 1);
  const reject = join(f.home, 'reject');
  write(reject, '');
  success(send());
  assert.equal(f.reports().length, 1, 'child must not overtake the archived parent');
  const failedDelivery = json(join(f.home, 'rejected'));
  unlinkSync(reject);
  f.status();
  assert.deepEqual(f.reports()[1], failedDelivery);
  const root = pair(f, 0, 'unknown', 'turn_unconfirmed');
  const child = f.reports()[2];
  assert.equal(child.parent_id, root.id);
  assert.notEqual(child.id, root.id);
  for (const state of ['done', 'working', 'done']) {
    f.update({ turn: 1, status: { state } });
    assert.notEqual(f.settle(2).status, 0);
    assert.equal(f.worker().eligible_settle_turn, null);
  }
  const stale = f.future(31000);
  assert.equal(stale.status, 1);
  assert.equal(JSON.parse(stale.stdout).unverifiable, 1);
  assert.equal(f.reports().length, 3);
  f.update({ turn: 2, status: { state: 'done' } });
  success(f.settle(2));
  assert.deepEqual(pair(f, 1, 'ok', 'completed'), child);
  f.update({ turn: 3, status: { state: 'working' } });
  success(f.reconcile());
  success(f.reconcile());
  assert.equal(f.worker().task_outcome, 'running');
  assert.equal(f.reports()[4].parent_id, child.id);
  f.update({ turn: 3, status: { state: 'done' } });
  success(f.settle(3, 'failed'));
  assert.equal(f.worker().track.settlement, 'settled_failed');
  pair(f, 2, 'unknown', 'turn_unconfirmed'); // no fabricated nonzero exit
  assert.equal(f.worker().track_history.length, 2);
  assert.equal(f.reports().length, 6);
  assert.equal(new Set(f.reports().map(r => r.id)).size, 3);
});

test('recycled or unverifiable tab: stale eligibility never grants settlement, continuation or teardown', t => {
  const f = fixture(t);
  success(f.start());
  f.status();
  const live = json(f.live);
  for (const extra of [{ FAIL_LS: '1' }, { FAIL_GET: '1' }]) assert.notEqual(f.settle(1, 'ok', extra).status, 0);
  for (const fields of [ { pid: process.pid + 1 }, { address: 'different' }, { turn: 0 }, { status: {} },
    { labels: { ...live.labels, 'hc.worker_id': 'other' } }, { labels: { ...live.labels, 'hc.nonce': 'other' } } ]) {
    write(f.live, { ...live, ...fields });
    assert.notEqual(f.settle(1).status, 0);
    assert.notEqual(f.worker().task_outcome, 'settled_ok');
  }
  assert.notEqual(f.cli(['continue', 'w', 'private']).status, 0);
  assert.notEqual(f.cli(['release', 'w']).status, 0);
  assert.ok(!f.actions().some(x => ['send', 'keep', 'kill', 'rm'].includes(x)));
  assert.equal(f.reports().length, 1);
});

test('PID reuse with matching labels cannot settle or authorize removal, even after a prior done', t => {
  const f = fixture(t);
  success(f.start());
  f.status();
  const reg = json(f.registry);
  reg.workers.w.proc_starttime_ticks--;
  write(f.registry, reg);
  assert.notEqual(f.settle(1).status, 0);
  assert.notEqual(f.cli(['release', 'w']).status, 0);
  assert.ok(!f.actions().some(x => ['keep', 'kill', 'rm'].includes(x)));
  pair(f, 0, 'unknown', 'turn_unconfirmed');
  assert.equal(f.reports().length, 2);
});

test('orphan recovery: real vanished wrapper and never-attached intent; no duplicate or invented exit', t => {
  const f = fixture(t);
  success(f.shell());
  const start = f.reports()[0];
  assert.equal(json(join(f.intents, start.id)).start_ack, 'running');
  success(f.reconcile());
  assert.deepEqual(pair(f, 0, 'unknown', 'lost'), start);
  assert.equal(f.shell({ NO_WRAPPER: '1' }).status, 38);
  success(f.reconcile());
  assert.equal(f.reports().length, 2);
  assert.notEqual(f.reconcile({ FAIL_LS: '1' }).status, 0);
  success(f.future(31000));
  success(f.reconcile());
  pair(f, 1, 'infra_failed', 'launch_failed');
  assert.equal(f.reports().length, 4);
  assert.equal(readdirSync(f.intents).length, 2);
});

test('3 linked failures: durable mapping, signed circuit outside lock, lost ack, retry, preserved legacy and no dual-write', async t => {
  const calls = [];
  const server = createServer(async (req, res) => {
    let body = '';
    for await (const chunk of req) body += chunk;
    const lock = spawnSync('python3', ['-IB', '-c', 'import fcntl,sys; f=open(sys.argv[1]); fcntl.flock(f,fcntl.LOCK_EX|fcntl.LOCK_NB)',
      join(f.state, 'worker-registry.lock')]);
    const wire = JSON.parse(body);
    const item = json(f.pending).escalations['esc:w3'];
    calls.push({ method: req.method, url: req.url, authorized: req.headers.authorization === `Bearer ${f.grant.bearer}`,
      unlocked: lock.status === 0, persisted: item.wire === body, body });
    if (calls.length === 1) { res.writeHead(503).end(); return; }
    const ack = { phase: 'circuit', id: wire.record.id, status: 'reported', duplicate: true };
    if (calls.length === 2) ack.id = 'wrong'; // committed but ack corrupted
    res.writeHead(200, { 'Content-Type': 'application/json' }).end(JSON.stringify(ack));
  });
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  t.after(() => server.close());
  const f = fixture(t, server.address().port);
  const item = ['--item-id', '17'];
  const attempted = [];
  for (let i = 1; i <= 3; i++) {
    const id = `w${i}`;
    assert.equal(f.start(id, { ABORT: '1' }, item).status, 39);
    f.expireLaunch(id);
    f.status(id);
    f.status(id);
    const start = pair(f, i-1, 'infra_failed', 'launch_failed');
    assert.equal(start.parent_id, attempted.at(-1));
    attempted.push(start.id);
    assert.equal(f.worker(id).infra_retry_count, i);
    if (i < 3) assert.equal(existsSync(f.pending), false);
  }
  assert.equal(f.reports().length, 6);
  assert.equal(statSync(f.pending).mode & 0o777, 0o600);
  assert.equal(json(f.registry).chains['item:17'].circuit_broken, true);
  const entry = () => json(f.pending).escalations['esc:w3'];
  assert.equal(entry().status, 'pending');
  for (let i = 1; i <= 2; i++) {
    const r = await f.tick();
    assert.equal(r.status, 1, r.stderr);
    assert.equal(entry().attempts, i);
    assert.equal(entry().status, 'pending');
  }
  const queued = read(f.pending);
  assert.notEqual(f.run(join(here, 'track-install.py'), ['rollback', '--dir', join(f.home, 'copies')]).status, 0);
  assert.equal(read(f.pending), queued, 'rollback must not route an ambiguous receipt back to the old RPC');
  for (const r of await Promise.all([f.tick(), f.tick()])) success(r);
  assert.equal(entry().status, 'delivered');
  assert.equal(calls.length, 3);
  for (const call of calls) {
    assert.equal(call.body, entry().wire);
    assert.ok(call.unlocked && call.authorized && call.persisted);
    assert.deepEqual([call.method, call.url], ['POST', '/api/track']);
  }
  const { attestation, ...unsigned } = JSON.parse(calls[0].body);
  assert.equal(createHmac('sha256', f.grant.signing_key).update(JSON.stringify(unsigned)).digest('hex'), attestation);
  assert.match(unsigned.record.id, opaque);
  assert.deepEqual(unsigned, { version: 1, phase: 'circuit', reporter_id: f.grant.reporter_id,
    record: { id: unsigned.record.id, project: 'alpha', track_id: attempted[2], attempts: 3 } });
  assert.equal(entry().item_id, 17);
  assert.equal(entry().idempotency_key, 'circuit:w3');
  assert.equal(read(f.pending).includes(f.grant.signing_key) || read(f.pending).includes(f.grant.bearer), false);
  assert.match(f.start('w4', {}, item).stderr, /circuit_broken/);
  const old = json(f.pending);
  old.escalations['esc:old'] = { escalation_id: 'esc:old', item_id: 18, worker_id: 'old', idempotency_key: 'circuit:old', status: 'pending', attempts: 7 };
  write(f.pending, old);
  const r = await f.tick();
  assert.equal(r.status, 1);
  assert.equal(JSON.parse(r.stdout).pending, 1);
  assert.equal(json(f.pending).escalations['esc:old'].attempts, 7);
  assert.equal(calls.length, 3);
  assert.equal(existsSync(join(f.home, 'old-rpc')), false);
});

// Optional cross-language proof with a freshly built cmd/df3, never the
// installed runtime. Seed a real, disposable Book; do not attach to user data.
if (process.env.TRACK_TEST_DFC) test('real dfc + loopback bridge: continued turn and worktree circuit survive Book verification', async t => {
  const probe = createServer();
  probe.listen(0, '127.0.0.1');
  await once(probe, 'listening');
  const port = probe.address().port;
  await new Promise(resolve => probe.close(resolve));
  const f = fixture(t, port);
  const dfc = join(f.local, 'dfc');
  copyFileSync(process.env.TRACK_TEST_DFC, dfc);
  chmodSync(dfc, 0o700);
  const book = join(f.home, 'book.db');
  const policy = join(f.home, 'policy');
  const config = join(f.home, 'import');
  const docs = join(f.home, 'docs');
  const operator = join(f.home, 'operator');
  write(policy, { channel: 'lab', route: { repoId: 'alpha', base: 'HEAD' } });
  write(config, { projects: [{ repo_id: 'alpha', repo_dir: f.work, herdr_space_name: 'Lab', channel: 'lab', policy }] });
  write(docs, { 'herdr-app': { value: { spaces: [{ id: 'test-space', name: 'Lab', folder: f.work }] } } });
  write(operator, randomBytes(32).toString('hex'));
  success(f.run(dfc, ['import-fleet', '--config', config, '--registry', docs, '--write', '--book', book]));
  const address = `127.0.0.1:${port}`;
  const server = spawn(dfc, ['bridge', '--write', '--book', book, '--addr', address, '--token-file', operator,
    '--track-key-file', f.target, '--fleet', f.fleet], { env: f.env, cwd: f.home, stdio: 'ignore' });
  const closed = once(server, 'close');
  try {
    let ready = false;
    for (let i = 0; i < 50 && server.exitCode === null; i++) {
      const r = await fetch(`http://${address}/api/track`, { method: 'POST' }).catch(() => null);
      if (r?.status === 401) { ready = true; break; }
      await delay(30);
    }
    assert.ok(ready && server.exitCode === null);
    success(f.start('w', {}, ['private']));
    assert.equal(f.worker().track.start_ack, 'running');
    assert.notEqual(f.settle(1).status, 0); // stale boot idle
    f.update({ turn: 2 });
    success(f.cli(['continue', 'w', 'next']));
    f.update({ turn: 3 });
    success(f.settle(3));
    f.update({ state: 'finished', exit_code: 0 });
    success(f.cli(['release', 'w']));
    for (const id of ['a', 'b', 'c']) {
      assert.equal(f.start(id, { ABORT: '1' }).status, 39);
      f.expireLaunch(id);
      f.status(id);
    }
    success(f.reconcile());
    success(f.reconcile());
  } finally {
    if (server.exitCode === null) server.kill();
    await closed;
  }
  success(f.run(dfc, ['book', 'verify', '--book', book, '--json']));
  const result = f.run('python3', ['-IB', '-c', `import json,sqlite3
with sqlite3.connect('file:book.db?mode=ro',uri=True) as db:
    print(json.dumps([json.loads(p) for p, in db.execute('SELECT payload_json FROM book_events ORDER BY seq')]))`]);
  success(result);
  const events = JSON.parse(result.stdout);
  const runs = events.flatMap(e => Object.values(e.TrackRuns || {}));
  assert.equal(runs.length, 10); // five started, five closed
  const terminal = new Map(runs.filter(r => r.End).map(r => [r.ID, r]));
  assert.equal(terminal.size, 5);
  const child = terminal.get(f.worker().track.start.id);
  assert.equal(child.Status, 'ok');
  assert.equal(terminal.get(child.ParentID).Status, 'unknown');
  const incident = json(f.pending).escalations['esc:c'];
  assert.equal(incident.status, 'delivered');
  const signals = events.flatMap(e => Object.values(e.Signals || {}));
  assert.deepEqual(signals.map(s => [s.ID, s.Ref]), [[`circuit:${incident.circuit.id}`, f.worker('c').track.start.id]]);
});
