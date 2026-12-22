import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import {
  chmodSync, linkSync, mkdirSync, mkdtempSync, readFileSync, renameSync, rmSync,
  symlinkSync, unlinkSync, utimesSync, writeFileSync,
} from 'node:fs';
import { join } from 'node:path';
import test from 'node:test';

const here = import.meta.dirname;
const read = path => readFileSync(path, 'utf8');
const projects = JSON.parse(read(join(here, '../../v3/ops/cutover/fleet-prod.json'))).projects.map(p => p.project);
const id = n => n.toString(16).padStart(32, '0');
const mkdir = dir => { mkdirSync(dir, { mode: 0o700, recursive: true }); return dir; };
const write = (path, data) => writeFileSync(path, typeof data === 'string' || Buffer.isBuffer(data) ? data : JSON.stringify(data), { mode: 0o600 });
const setTime = (file, ms) => utimesSync(file, ms / 1000, ms / 1000);
const ticks = pid => Number(read(`/proc/${pid}/stat`).split(') ').at(-1).split(' ')[19]);
function scratch(t) {
  const home = mkdtempSync(join(here, '.audit-test-'));
  t.after(() => rmSync(home, { recursive: true, force: true }));
  return home;
}

test('rendered user units verify offline and put flush in the failure-safe ExecStopPost phase', t => {
  const home = scratch(t);
  const service = join(home, 'df-track-reconcile.service');
  const timer = join(home, 'df-track-reconcile.timer');
  const template = read(join(here, '../local/df-track-reconcile.service.in'));
  const schedule = read(join(here, '../local/df-track-reconcile.timer.in'));
  assert.match(template, /^Type=oneshot$/m);
  assert.match(template, /^NoNewPrivileges=true$/m);
  assert.match(template, /^UMask=0077$/m);
  assert.doesNotMatch(template, /^(CapabilityBoundingSet|PrivateDevices|User|Group|ProtectSystem|PrivateTmp|ProtectHome|ExecStartPost)=/m);
  assert.match(template, /^ExecStart="@TRACK_DIR@\/track-hook\.py" reconcile$/m);
  assert.match(template, /^ExecStopPost=%h\/\.local\/bin\/dfc track flush --write --json --spool-dir "@SPOOL_DIR@" @TARGET_ARGS@$/m);
  for (const expected of ['OnStartupSec=1s', 'OnUnitInactiveSec=1s', 'Unit=df-track-reconcile.service', 'WantedBy=timers.target']) {
    assert.ok(schedule.split('\n').includes(expected));
  }
  write(timer, schedule);
  symlinkSync('/usr/bin/true', join(mkdir(join(home, '.local/bin')), 'dfc'));
  for (const target of ['--book "book" --fleet "fleet"', '--bridge "origin" --track-key-file "grant"']) {
    const unit = template.replaceAll('@TRACK_DIR@', here).replaceAll('@SPOOL_DIR@', join(home, 'private queue')).replaceAll('@TARGET_ARGS@', target);
    assert.doesNotMatch(unit, /@[A-Z_]+@/);
    write(service, unit);
    const r = spawnSync('systemd-analyze', ['--user', '--man=no', '--generators=no', 'verify', service, timer], {
      env: { HOME: home, XDG_RUNTIME_DIR: home, PATH: '/usr/bin:/bin' }, encoding: 'utf8', timeout: 5000,
    });
    assert.equal(r.status, 0, r.error?.message || r.stderr);
    assert.doesNotMatch(r.stderr, /unknown key|failed to parse|not executable/i);
  }
});

// Real file formats: pinned hc-space registry and wrapper intents, owner
// /api/state projections (not raw event patches), and both command summaries.
function fixture(t) {
  const home = scratch(t), state = mkdir(join(home, '.local/state/herdr-core')), spool = mkdir(join(home, 'spool'));
  const conf = mkdir(join(home, '.config/darkfactory'));
  const fleet = join(conf, 'fleet'), bookPath = join(home, 'book');
  write(fleet, { projects: projects.map(project => ({ policy: { project, repo: join(home, project) } })) });
  write(join(conf, 'track.json'), { fleet, book: bookPath, spool_dir: spool });
  const binary = join(mkdir(join(home, '.local/bin')), 'dfc');
  write(binary, '#!/bin/sh\nexit 1\n'); // audit must not execute the controller
  chmodSync(binary, 0o700);
  const argv = ['--book', bookPath, '--fleet', fleet, '--spool-dir', spool];
  const target = createHash('sha256').update(`[${argv.map(a => JSON.stringify(a)).join(', ')}]`).digest('hex');
  const registryFile = join(state, 'worker-registry.json'), intents = mkdir(join(state, 'track-intents'));
  const intent = n => join(intents, id(n));
  const phase = (name, n) => join(spool, name, id(n));
  for (const d of ['reserve', 'start', 'finish', 'quarantine']) mkdir(join(spool, d));
  const files = { before: join(home, 'before'), after: join(home, 'after'),
    reconcile: join(home, 'reconcile'), flush: join(home, 'flush') };
  const now = Date.now();
  const before = { Demo: false, At: now - 120000, Projects: Object.fromEntries(projects.map(ID => [ID, { ID }])),
    Runs: { 'df-code': { ID: 'df-code', ChargeKnown: true, ChargeMicro: 0, CostMicro: 35, Task: 'private-marker' } } };
  const after = { ...structuredClone(before), At: now - 100, TrackRuns: {} };
  const registry = { schema: 1, workers: {}, chains: {} };
  const reconcile = { delivered: 0, pending: 0, unverifiable: 0, ok: true };
  const flush = { pending: 0, oldest_age_ms: 0, gaps: 0 };
  const book = n => after.TrackRuns[id(n)];
  function launch(n, project, status = 'unknown', parent) {
    const start = { id: id(n), project, kind: n === 10 ? 'experiment' : 'research', provider: 'none', family: 'none',
      model: 'none', start_ms: before.At + 2000 * n };
    if (parent) start.parent_id = id(parent);
    const finish = { id: start.id, project, status, end_ms: start.start_ms + 77, duration_ms: 75,
      exit: status === 'ok' ? 0 : status === 'failed' ? 23 : null,
      summary_code: { ok: 'completed', failed: 'nonzero', unknown: 'lost', cancelled: 'abandoned', infra_failed: 'launch_failed' }[status] };
    after.TrackRuns[start.id] = { ID: start.id, Project: project, Kind: start.kind, Provider: start.provider, Family: start.family,
      Model: start.model, ParentID: start.parent_id, Start: start.start_ms, Status: status, End: finish.end_ms,
      Exit: finish.exit, DurationMS: finish.duration_ms, SummaryCode: finish.summary_code };
    return { start, finish, target, attached: true, start_ack: 'running', finish_ack: status };
  }
  for (let n = 1; n <= 9; n++) {
    const worker_id = `w${n}`;
    const status = ['unknown', 'failed', 'cancelled', 'infra_failed'][n % 4];
    registry.workers[worker_id] = { worker_id, task_outcome: 'infra_failed', process_liveness: 'exited_confirmed',
      session_state: 'closed', launch_nonce: `private-marker-${n}`, track: launch(n, projects[n - 1], status) };
  }
  const first = registry.workers.w1;
  first.track_history = [first.track];
  first.track = launch(11, projects[0], 'unknown', 1);
  first.track_signals = { late_settlement: { track_id: id(1), outcome: 'ok' } };
  const wrapper = { ...launch(10, projects[9], 'ok'), worker_id: 'private-marker', launch_nonce: 'private-marker-10',
    start_ack: 'pending', finish_ack: 'pending' };
  function save() {
    write(files.before, before);
    write(files.after, after);
    write(registryFile, registry);
    write(intent(10), wrapper);
    write(files.reconcile, reconcile);
    write(files.flush, flush);
    setTime(files.reconcile, now - 400);
    setTime(files.flush, now - 200);
  }
  function running(n, track) {
    delete track.finish;
    delete track.finish_ack;
    track.start_ack = 'running';
    Object.assign(book(n), { Status: 'running', End: 0, Exit: null, DurationMS: 0, SummaryCode: undefined });
    write(phase('reserve', n), Buffer.alloc(20480, 32));
  }
  const args = Object.entries(files).flatMap(([key, value]) => [`--${key}`, value]);
  function run(exit = 1, cli = args) {
    const r = spawnSync(process.execPath, [join(here, 'track-audit.mjs'), ...cli], {
      env: { HOME: home, PATH: '/usr/bin:/bin' }, encoding: 'utf8', timeout: 5000,
    });
    assert.equal(r.stderr, '');
    assert.doesNotMatch(r.stdout, /private-marker|launch_nonce|worker_id|\.audit-test-|stack|\.mjs|[a-f0-9]{32}/);
    assert.equal(r.status, exit, r.stdout);
    const result = JSON.parse(r.stdout);
    assert.equal(result.ok, exit === 0);
    return result;
  }
  function fails(...codes) {
    const { issues } = run();
    for (const code of codes) assert.ok(issues[code], `${code}: ${JSON.stringify(issues)}`);
  }
  save();
  return { state, spool, fleet, binary, registry, registryFile, intents, intent, phase, wrapper, files, before, after, book,
    running, reconcile, flush, now, save, run, fails, args };
}

test('ten real fleet IDs; continued turns, killed jobs, late signals and drained pending acks count exactly once', t => {
  const f = fixture(t);
  const previous = { ...f.book(2), ID: id(25), Start: f.before.At - 1000, End: f.before.At - 900 };
  f.before.TrackRuns = { [previous.ID]: previous };
  f.after.TrackRuns[previous.ID] = previous;
  f.registry.workers.old = { worker_id: 'old', created_utc: new Date(f.before.At - 2000).toISOString(), process_liveness: 'exited_confirmed' };
  f.save();
  const original = read(f.registryFile);
  const result = f.run(0);
  assert.deepEqual(result, { ok: true, projects: 10, producers: { registry: 10, wrapper: 1, continuations: 1, recovered: 1 },
    starts: 11, terminals: 11, active: 0, book_starts: 11, book_terminals: 11, code_runs: 1,
    queue: { pending: 0, oldest_age_ms: 0, gaps: 0, reserved: 0, circuits: 0 }, issues: {}, samples: {} });
  assert.equal(read(f.registryFile), original);
  assert.deepEqual(f.run(0), result);
});

test('offline queue with missing Book phases stays red; flush and restart preserve both original IDs and acks', t => {
  const f = fixture(t);
  const terminal = f.book(10);
  delete f.after.TrackRuns[id(10)];
  for (const name of ['start', 'finish']) {
    write(f.phase(name, 10), 'private-marker');
    setTime(f.phase(name, 10), f.now - 301000);
  }
  Object.assign(f.flush, { pending: 2, oldest_age_ms: 301000 });
  f.save();
  f.fails('STALE_QUEUE', 'QUEUE_NOT_DRAINED', 'MISSING_BOOK_START', 'MISSING_BOOK_FINISH', 'PROJECT_COVERAGE');
  assert.equal(read(f.phase('finish', 10)), 'private-marker');
  f.after.TrackRuns[id(10)] = terminal;
  for (const name of ['start', 'finish']) unlinkSync(f.phase(name, 10));
  Object.assign(f.flush, { pending: 0, oldest_age_ms: 0 });
  f.save();
  assert.equal(f.run(0).producers.recovered, 1);
});

test('only live PID/ticks with a matching finish reservation count as active, never dormant or recycled', t => {
  const f = fixture(t);
  const w = f.registry.workers.w4;
  f.running(4, w.track);
  Object.assign(w, { pid: process.pid, proc_starttime_ticks: ticks(process.pid), task_outcome: 'running', session_state: 'live', process_liveness: 'live' });
  f.save();
  const r = f.run(0);
  assert.equal(r.starts, r.active + r.terminals);
  assert.equal(r.active, 1);
  assert.equal(r.queue.reserved, 1);
  w.proc_starttime_ticks--;
  f.save();
  f.fails('UNRESOLVED_LAUNCH');
  w.proc_starttime_ticks++;
  w.session_state = 'ended_dormant';
  w.track.dormant = { status: 'unknown' };
  f.save();
  f.fails('UNRESOLVED_LAUNCH');
  w.session_state = 'live';
  delete w.track.dormant;
  f.save();
  unlinkSync(f.phase('reserve', 4));
  f.fails('RESERVATION_GAP');
});

test('live wrapper needs both processes; an unattached launch, orphan or missing terminal is not still active', t => {
  const f = fixture(t);
  f.running(10, f.wrapper);
  f.registry.workers.w3.track.finish_ack = 'pending';
  f.save();
  f.fails('UNRESOLVED_LAUNCH');
  Object.assign(f.wrapper, { pid: process.ppid, proc_starttime_ticks: ticks(process.ppid), child_pid: process.pid, child_starttime_ticks: ticks(process.pid) });
  f.save();
  assert.equal(f.run(0).active, 1);
  f.wrapper.child_starttime_ticks++;
  f.save();
  f.fails('UNRESOLVED_LAUNCH');
  delete f.registry.workers.w3.track.finish;
  f.save();
  f.fails('MISSING_PRODUCER_FINISH');
});

test('a matching terminal ID never turns an unconfirmed model turn or a missing command exit into success', t => {
  const f = fixture(t);
  const track = f.registry.workers.w5.track;
  Object.assign(track.start, { provider: 'pi', family: 'openai', model: 'gpt-6.3-astra' });
  Object.assign(track.finish, { status: 'ok', summary_code: 'completed', exit: null });
  Object.assign(f.book(5), { Provider: 'pi', Family: 'openai', Model: track.start.model,
    Status: 'ok', SummaryCode: 'completed', Exit: null });
  track.finish_ack = 'ok';
  f.save();
  f.fails('FINISH_MISMATCH');
  track.settlement = 'settled_ok';
  f.save();
  f.run(0);
  f.wrapper.finish.exit = f.book(10).Exit = null;
  f.save();
  f.fails('FINISH_MISMATCH');
});

test('bidirectional set differences cannot cancel out through equal totals or exchanged end IDs', t => {
  const f = fixture(t);
  f.after.TrackRuns[id(19)] = { ...f.book(8), ID: id(19) };
  delete f.after.TrackRuns[id(8)];
  f.registry.workers.w2.track.finish.id = id(3);
  f.registry.workers.w3.track.finish.id = id(2);
  f.save();
  const r = f.run();
  assert.equal(r.starts, r.book_starts);
  assert.equal(r.terminals, r.book_terminals);
  for (const code of ['MISSING_LAUNCH', 'MISSING_BOOK_START', 'MISSING_BOOK_FINISH', 'MISSING_PRODUCER_FINISH', 'FINISH_ID_MISMATCH']) {
    assert.ok(r.issues[code], code);
  }
  assert.match(r.samples.MISSING_LAUNCH[0], /^[a-f0-9]{16}$/);
});

test('reject repeated IDs across lanes, conflicting identity or exit, stale parent, and missing acknowledgements', t => {
  const f = fixture(t);
  write(f.intent(4), { ...f.registry.workers.w4.track, launch_nonce: f.registry.workers.w4.launch_nonce });
  f.book(8).Project = projects[0];
  f.book(5).Exit = null;
  f.registry.workers.w1.track.start.parent_id = id(2);
  delete f.registry.workers.w3.track.finish_ack;
  delete f.registry.workers.w6.track.start_ack;
  f.save();
  f.fails('DUPLICATE_LAUNCH', 'DUPLICATE_FINISH', 'DUPLICATE_INVOCATION', 'START_MISMATCH', 'FINISH_MISMATCH', 'CONTINUATION_GAP',
    'PARENT_GAP', 'START_ACK_GAP', 'FINISH_ACK_GAP');
});

test('reporter target, private fleet and installed binary cannot be missing or silently substituted', t => {
  const f = fixture(t);
  f.wrapper.target = 'different';
  f.save();
  f.fails('REPORTER_MISMATCH');
  write(f.fleet, { projects: [] });
  assert.equal(f.run(2).error, 'FLEET_MISMATCH');
  unlinkSync(f.binary);
  assert.equal(f.run(2).error, 'REPORTER_UNAVAILABLE');
});

test('controller labels cannot suppress a missing launch; require both paths and new ten-project evidence', t => {
  const f = fixture(t);
  f.registry.workers.extra = { worker_id: 'extra', name: 'df-code', controller_owned: true, labels: { 'df.run': 'df-code' } };
  f.save();
  unlinkSync(f.intent(10));
  f.fails('UNTRACKED_WORKER', 'WRAPPER_PRODUCER_MISSING', 'MISSING_LAUNCH', 'PROJECT_COVERAGE', 'RECOVERY_NOT_OBSERVED');
  f.registry.workers = {};
  f.save();
  f.fails('REGISTRY_PRODUCER_MISSING', 'CONTINUATION_NOT_OBSERVED', 'PROJECT_COVERAGE');
  delete f.after.Projects[projects.at(-1)];
  f.after.Projects.unenrolled = { ID: 'unenrolled' };
  f.save();
  assert.equal(f.run(2).error, 'FLEET_MISMATCH');
});

test('code billing: disjoint IDs alone are insufficient; additions, rewritten charges, collisions and absent facts fail', t => {
  const f = fixture(t);
  const code = f.after.Runs['df-code'];
  f.after.Runs['df-new'] = { ...code, ID: 'df-new' };
  f.save();
  f.fails('CODE_RUN_DELTA');
  delete f.after.Runs['df-new'];
  code.ChargeMicro = 35;
  f.save();
  f.fails('CODE_RUN_DELTA');
  f.before.Runs[id(6)] = f.after.Runs[id(6)] = { ...code, ID: id(6) };
  code.ChargeMicro = 0;
  f.save();
  f.fails('DUPLICATE_CODE_RUN');
  delete f.before.Runs;
  f.save();
  assert.equal(f.run(2).error, 'RUN_PRODUCER_MISSING');
});

test('fresh pending, stale quarantine, stale circuit mapping and even an orphan reservation block activation', t => {
  const f = fixture(t);
  write(f.phase('finish', 10), 'private-marker');
  f.fails('QUEUE_NOT_DRAINED', 'QUEUE_CHANGED');
  const bad = f.phase('quarantine', 9);
  renameSync(f.phase('finish', 10), bad);
  setTime(bad, f.now - 360000);
  write(f.phase('reserve', 4), 'private-marker');
  f.fails('STALE_QUEUE', 'QUARANTINE_GAP', 'RESERVATION_GAP');
  unlinkSync(bad);
  unlinkSync(f.phase('reserve', 4));
  const pending = join(f.state, 'pending-escalations.json');
  const circuit = { status: 'pending', created_utc: new Date(f.now - 350000).toISOString(), wire: 'private-marker' };
  write(pending, { escalations: { incident: circuit } });
  f.fails('STALE_QUEUE', 'QUEUE_NOT_DRAINED', 'QUEUE_CHANGED');
  circuit.status = 'delivered';
  write(pending, { escalations: { incident: circuit } });
  f.run(0);
});

test('empty disk inventory cannot override missing, stale or red command results', t => {
  const f = fixture(t);
  Object.assign(f.reconcile, { ok: false, unverifiable: 1 });
  Object.assign(f.flush, { pending: 1, gaps: 1, oldest_age_ms: 300000 });
  f.save();
  f.fails('RECONCILE_GAP', 'QUEUE_CHANGED', 'QUEUE_NOT_DRAINED', 'STALE_QUEUE', 'QUARANTINE_GAP');
  setTime(f.files.flush, f.before.At);
  f.fails('STALE_REPORT');
  f.save();
  setTime(f.files.reconcile, f.book(11).Start - 100);
  f.fails('STALE_REPORT');
  for (const file of [f.files.reconcile, f.files.flush, f.files.before, f.files.after, f.registryFile]) {
    unlinkSync(file);
    f.run(2);
    f.save();
  }
  renameSync(f.intents, join(f.state, 'private-marker'));
  f.run(2);
});

test('owner snapshot must be fresh, non-demo, non-mini and non-rewritable across the cut', t => {
  const f = fixture(t);
  f.after.Demo = true;
  f.save();
  f.run(2);
  f.after.Demo = false;
  f.after.At = f.before.At;
  f.save();
  assert.equal(f.run(2).error, 'BOOK_CUT_STALE');
  f.after.At = f.now;
  f.before.TrackRuns = { [id(6)]: { ...f.book(6), End: f.before.At - 1 } };
  f.save();
  assert.equal(f.run(2).error, 'BASELINE_NOT_QUIESCENT');
  delete f.after.TrackRuns;
  f.save();
  assert.equal(f.run(2).error, 'TRACK_PRODUCER_MISSING');
});

test('private inputs fail closed for aliases, unsafe modes, malformed data, duplicate escaped keys and flags; no raw errors', t => {
  const f = fixture(t);
  f.run(2, [...f.args, '--before', 'private-marker']);
  f.run(2, ['--private-marker']);
  write(f.files.after, 'private-marker');
  f.run(2);
  f.save();
  write(f.files.after, read(f.files.after).replace('"Runs":', '"R\\u0075ns":{},"Runs":'));
  assert.equal(f.run(2).error, 'DUPLICATE_KEY');
  f.save();
  chmodSync(f.files.flush, 0o644);
  f.run(2);
  chmodSync(f.files.flush, 0o600);
  linkSync(f.files.before, join(f.state, 'private-marker'));
  f.run(2);
  unlinkSync(join(f.state, 'private-marker'));
  symlinkSync(f.files.before, f.phase('start', 1));
  f.run(2);
  unlinkSync(f.phase('start', 1));
  renameSync(f.intent(10), f.intent(12));
  assert.equal(f.run(2).error, 'WRAPPER_ID_MISMATCH');
  renameSync(f.intent(12), f.intent(10));
  chmodSync(f.spool, 0o755);
  assert.equal(f.run(2).error, 'UNSAFE_DIRECTORY');
});
