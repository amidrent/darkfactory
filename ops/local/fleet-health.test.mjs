import test from 'node:test';
import assert from 'node:assert/strict';
import { createHash, generateKeyPairSync, sign } from 'node:crypto';
import { spawnSync } from 'node:child_process';
import { chmodSync, linkSync, mkdirSync, mkdtempSync, readFileSync, rmSync, statSync, symlinkSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { verifyFleet } from './fleet-health.mjs';

const cli = fileURLToPath(new URL('./fleet-health.mjs', import.meta.url));
const ids = ['hub', 'worker', 'peer-1', 'peer-2'];
const daemon = 'engine.service', job = 'scan.service', timer = 'scan.timer';
const pathUnit = 'scan.path', socket = 'engine.socket', alias = 'engine-alias.service';
const minute = 60_000, cycle = 60 * minute;
const hash = value => createHash('sha256').update(value).digest('hex');
const store = (path, value) => writeFileSync(path, JSON.stringify(value) + '\n', { mode: 0o600 });
const mapValues = (obj, fn) => Object.fromEntries(Object.entries(obj).map(([key, value]) => [key, fn(value, key)]));

function enrollment(id, key) {
  const unit = (name, kind) => ({ kind, state: 'enabled', aliases: [], reverse: [], dropIns: [], fragmentSha256: hash(name) });
  return {
    machineSha256: hash('machine-' + id), restartUnit: daemon,
    publicKey: key.export({ type: 'spki', format: 'der' }).toString('base64'),
    units: {
      [daemon]: { ...unit(daemon, 'daemon'), aliases: [alias], dropIns: [hash('approved')],
        execSha256: hash('approved executable and arguments'), writer: id === 'worker' ? 'book' : null,
        ports: { 'tcp:5040': 'loopback' } },
      [job]: { ...unit(job, 'oneshot'), state: 'static', maxAgeMs: cycle + 5 * minute, reverse: [timer, pathUnit] },
      [timer]: { ...unit(timer, 'timer'), target: job, cycleMs: cycle },
      [pathUnit]: { ...unit(pathUnit, 'path'), target: job },
      [socket]: { ...unit(socket, 'socket'), target: daemon },
    },
  };
}

function sample({ units }, at, pid, startedAt, last) {
  const probe = data => ({ at: at - 100, exit: 0, data });
  const show = mapValues(units, ({ kind, aliases, fragmentSha256, target }, name) => {
    const row = { kind, aliases, fragmentSha256, load: 'loaded', active: 'active', result: 'success' };
    if (target) return { ...row, target, sub: kind === 'socket' ? 'listening' : 'waiting' };
    const status = { execMainStatus: 0, invocationId: hash(`${pid}-${name}`).slice(0, 32) };
    if (kind === 'daemon') return { ...row, ...status, sub: 'running', pid, startedAt, successAt: startedAt + 500 };
    return { ...row, ...status, sub: 'dead', active: 'inactive', pid: 0, startedAt: last + 5, successAt: last + 1000 };
  });
  const { execSha256, writer } = units[daemon];
  const states = mapValues(units, u => u.state);
  return structuredClone({
    at, reachable: true, failed: probe(''), show: probe(show), unitFiles: probe({ ...states, [alias]: 'alias' }),
    timers: probe({ [timer]: { target: job, last, next: last + cycle } }), enablement: probe(states),
    reverse: probe(mapValues(units, u => u.reverse)), dropIns: probe(mapValues(units, u => u.dropIns)),
    processes: probe({ [pid]: { unit: daemon, execSha256, writer } }), ports: probe({ 'tcp:5040': { pid, scope: 'loopback' } }),
    cron: probe([]), recipes: probe([]), consumers: probe([]), retired: probe([]),
  });
}

function signed(payload, privateKey) {
  const bytes = Buffer.from(JSON.stringify(payload));
  return { payload, sha256: hash(bytes), signature: sign(null, bytes, privateKey).toString('hex') };
}

function fixture(t) {
  const root = mkdtempSync(join(tmpdir(), 'fleet-test-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const policyDir = join(root, 'enrolled'), inbox = join(root, 'reports');
  for (const dir of [policyDir, inbox]) mkdirSync(dir, { mode: 0o700 });
  const file = join(policyDir, 'enrollment'), paths = ids.map(id => join(inbox, id));
  const policy = { schema: 'df-fleet-enrollment.v1', round: hash('one private window'), hosts: {} };
  const keys = ids.map(() => generateKeyPairSync('ed25519'));
  ids.forEach((id, i) => { policy.hosts[id] = enrollment(id, keys[i].publicKey); });
  store(file, policy);
  const now = Date.now(), end = now - minute, start = end - cycle - 5 * minute;
  const payloads = ids.map(id => {
    const host = policy.hosts[id];
    return { schema: 'df-fleet-host.v1', id, machineSha256: host.machineSha256, enrollmentSha256: hash(JSON.stringify(policy)),
      restart: { unit: daemon, at: start + minute, exit: 0, invocationId: hash(`202-${daemon}`).slice(0, 32) }, observations: [
        sample(host, start, 201, start - cycle, start - 10 * minute),
        sample(host, end, 202, start + 2 * minute, start + cycle - 10 * minute),
      ] };
  });
  const write = (i, payload = payloads[i], signer = i) => store(paths[i], signed(payload, keys[signer].privateKey));
  ids.forEach((_, i) => write(i));
  return { root, inbox, policy, file, paths, payloads, write, start, end, now,
    run: (files = paths, clock = now) => verifyFleet(file, files, clock) };
}

function denied(report, code) {
  assert.equal(report.ok, false);
  assert.equal(report.code, code);
  assert.ok(report.passed < 4);
  assert.doesNotMatch(JSON.stringify(report), /private|engine|scan\.|reports|promote|tcp:|signature|machineSha256/);
}

function invoke(...args) {
  const result = spawnSync(process.execPath, [cli, ...args], { encoding: 'utf8' });
  assert.equal(result.stderr, '');
  const report = JSON.parse(result.stdout);
  assert.equal(result.status, report.ok ? 0 : 1);
  return report;
}

test('two complete observations per enrolled identity, stable digest-only CLI and unchanged evidence', t => {
  const f = fixture(t), files = [f.file, ...f.paths], original = files.map(path => readFileSync(path));
  const report = f.run();
  const expected = { schema: 'df-fleet-acceptance.v1', ok: true, code: 'pass', passed: 4,
    hosts: ids.map((id, i) => ({ id, observedAt: [f.start, f.end], units: 5, timers: 1, sha256: hash(JSON.stringify(f.payloads[i])) })) };
  assert.deepEqual(report, { ...expected, sha256: hash(JSON.stringify(expected)) });
  assert.deepEqual(invoke('--verify', f.file, ...f.paths.toReversed()), report);
  assert.deepEqual(invoke('--verify', ...files), report);
  assert.deepEqual(files.map(path => readFileSync(path)), original);
  assert.equal(statSync(cli).mode & 0o111, 0o111);
});

test('CLI self-test never claims fleet acceptance; unknown and mixed modes fail closed', () => {
  assert.deepEqual(invoke('--self-test'), { ok: true, code: 'self_test_pass' });
  for (const args of [[], ['--unknown'], ['--self-test', '--verify']]) {
    assert.deepEqual(invoke(...args), { ok: false, code: 'usage' });
  }
});

test('exactly four distinct authenticated hosts, never four filenames or self-selected identities', t => {
  const f = fixture(t), three = f.paths.slice(0, 3);
  denied(f.run(three), 'host_count');
  denied(f.run([...f.paths, f.paths[0]]), 'host_count');
  denied(f.run([...three, join(f.inbox, 'private-missing')]), 'unreadable_input');
  f.write(3, f.payloads[0], 0);
  denied(f.run(), 'duplicate_host');
  f.write(3, f.payloads[3], 1);
  denied(f.run(), 'unauthenticated');
  f.write(3, { ...f.payloads[3], id: 'private-unenrolled' });
  denied(f.run(), 'unauthenticated');
  f.write(3, { ...f.payloads[3], machineSha256: f.payloads[0].machineSha256 });
  denied(f.run(), 'wrong_enrollment');
  f.write(3);
  store(f.file, { ...f.policy, round: hash('another round') });
  denied(f.run(), 'wrong_enrollment');
});

test('protected policy rejects shared keys, duplicated machines, competing writers and retired aliases', t => {
  const f = fixture(t);
  const change = (mutate, code) => {
    const policy = structuredClone(f.policy);
    mutate(policy.hosts);
    store(f.file, policy);
    denied(f.run(), code);
  };
  change(h => delete h['peer-2'], 'invalid_enrollment');
  for (const key of ['publicKey', 'machineSha256']) change(h => { h.worker[key] = h.hub[key]; }, 'invalid_identity');
  change(h => { h.hub.units[daemon].writer = 'book'; }, 'writer_conflict');
  change(h => { h.worker.units[daemon].writer = null; }, 'missing_writer');
  change(h => { h.hub.units[daemon].ports['tcp:7321'] = 'private'; }, 'invalid_port');
  change(h => { h.hub.units[timer].cycleMs = 0; }, 'invalid_cycle');
  change(h => { delete h.hub.units[daemon]; }, 'missing_service');
  change(h => { delete h.hub.units[timer]; }, 'missing_timer');
  for (const retired of ['df-items', 'df-dream', 'df-evolution-deliver', 'df-web-v21-audit', 'df-web-proto-preview',
    'df-web-v21-preview-7321', 'df-hub-github-promote', 'df-armwrestling-promote']) {
    change(h => h.hub.units[daemon].aliases.push(`${retired}.service`), 'invalid_unit');
  }
});

// Re-sign each drift so these checks cannot accidentally pass on a signature failure alone.
for (const [label, code, mutate] of [
  ['unreachable first observation', 'unreachable_or_incomplete', (a, b) => { b.reachable = false; }],
  ['nonempty failed list', 'failed_units', a => { a.failed.data = 'private failed unit'; }],
  ['unsuccessful empty failed command', 'probe_failed', a => { a.failed.exit = 1; }],
  ['missing collection time', 'probe_failed', a => { delete a.unitFiles.at; }],
  ['cached probe', 'probe_failed', a => { a.ports.at -= 6 * minute; }],
  ['future probe', 'probe_failed', a => { a.reverse.at = a.at + 1; }],
  ['missing service', 'service_inventory', a => { delete a.show.data[daemon]; }],
  ['inactive service', 'unhealthy_service', a => { a.show.data[daemon].active = 'inactive'; }],
  ['wrong fragment', 'unhealthy_unit', a => { a.show.data[job].fragmentSha256 = hash('other'); }],
  ['stale oneshot', 'stale_oneshot', a => {
    Object.assign(a.show.data[job], { startedAt: a.at - 2 * cycle, successAt: a.at - 2 * cycle + 1 });
  }],
  ['unsuccessful oneshot', 'unhealthy_unit', a => { a.show.data[job].result = 'exit-code'; }],
  ['nonzero oneshot even with success result', 'invocation_failed', a => { a.show.data[job].execMainStatus = 3; }],
  ['missing last invocation', 'invocation_failed', a => { delete a.show.data[job].successAt; }],
  ['empty invocation ID', 'invocation_failed', a => { a.show.data[job].invocationId = '0'.repeat(32); }],
  ['failed timer hidden by clean failed list', 'unhealthy_unit', a => { a.show.data[timer].result = 'resources'; }],
  ['timer inactive despite next trigger', 'unhealthy_trigger', a => { a.show.data[timer].active = 'failed'; }],
  ['omitted timer', 'timer_inventory', a => { delete a.timers.data[timer]; }],
  ['extra timer', 'timer_inventory', a => { a.timers.data['hidden.timer'] = { result: 'failed' }; }],
  ['stale trigger', 'stale_timer', a => { a.timers.data[timer].last -= 2 * cycle; }],
  ['overdue next run', 'stale_timer', a => { a.timers.data[timer].next = a.at; }],
  ['invocation predates trigger', 'stale_timer', a => { a.timers.data[timer].last = a.at - 200; }],
  ['path trigger changed', 'unhealthy_trigger', a => { a.show.data[pathUnit].target = daemon; }],
  ['socket down', 'unhealthy_trigger', a => { a.show.data[socket].sub = 'dead'; }],
  ['missing alias', 'unit_file_drift', a => { delete a.unitFiles.data[alias]; }],
  ['lost enablement', 'unit_file_drift', a => { a.enablement.data[timer] = 'disabled'; }],
  ['retired promoter unit', 'unit_file_drift', a => { a.unitFiles.data['df-hub-github-promote.service'] = 'disabled'; }],
  ['extra reverse dependency', 'dependency_drift', a => { a.reverse.data[job].push('unexpected.path'); }],
  ['changed drop-in', 'dependency_drift', a => { a.dropIns.data[daemon][0] = hash('drift'); }],
  ['duplicate process', 'process_conflict', a => { a.processes.data[999] = a.processes.data[202]; }],
  ['competing writer', 'process_conflict', a => { a.processes.data[202].writer = 'book'; }],
  ['retired promoter process', 'process_conflict', a => { a.processes.data[201] = { unit: 'df-armwrestling-promote.service' }; }],
  ['different executable', 'process_conflict', a => { a.processes.data[202].execSha256 = hash('other'); }],
  ['stale preview listener', 'listener_conflict', a => { a.ports.data['tcp:7321'] = { pid: 301, scope: 'loopback' }; }],
  ['wrong port owner', 'listener_conflict', a => { a.ports.data['tcp:5040'].pid = 201; }],
  ['single observation', 'observation_count', (a, b, p) => p.observations.pop()],
  ['failed controlled restart', 'restart_unproven', (a, b, p) => { p.restart.exit = 1; }],
  ['unbracketed restart', 'restart_unproven', (a, b, p) => { p.restart.at = b.at; }],
  ['different daemon than controlled restart', 'restart_unproven', a => { a.show.data[daemon].invocationId = 'e'.repeat(32); }],
  ['unchanged daemon invocation', 'restart_unproven', (a, b) => { b.show.data[daemon].invocationId = a.show.data[daemon].invocationId; }],
  ['short cycle after restart', 'cycle_unproven', a => {
    Object.assign(a.show.data[daemon], { startedAt: a.at - 30 * minute, successAt: a.at - 29 * minute });
  }],
  ['timer did not cross previous schedule', 'cycle_unproven', (a, b) => { b.timers.data[timer].next += minute; }],
  ['reused oneshot invocation', 'cycle_unproven', (a, b) => { a.show.data[job].invocationId = b.show.data[job].invocationId; }],
]) {
  test(`signed evidence rejects ${label}`, t => {
    const f = fixture(t), p = f.payloads[3];
    mutate(p.observations[1], p.observations[0], p);
    f.write(3);
    denied(f.run(), code);
  });
}

test('every probe is mandatory, including affirmative evidence of no remaining triggers or callers', t => {
  const f = fixture(t), payload = f.payloads[0];
  for (const name of Object.keys(payload.observations[0]).filter(k => !['at', 'reachable'].includes(k))) {
    const copy = structuredClone(payload);
    delete copy.observations[0][name];
    f.write(0, copy);
    denied(f.run(), 'unreachable_or_incomplete');
  }
  for (const name of ['cron', 'recipes', 'consumers', 'retired']) {
    const copy = structuredClone(payload);
    copy.observations[0][name].data.push('private finding');
    f.write(0, copy);
    denied(f.run(), 'retirement_drift');
  }
});

test('consumer clock rejects stale or future evidence; no restart marker or third sample can substitute', t => {
  const f = fixture(t);
  denied(f.run(f.paths, f.end - 1), 'invalid_time');
  denied(f.run(f.paths, f.end + 15 * minute + 1), 'stale_receipt');
  const p = structuredClone(f.payloads[0]);
  p.observations.push(p.observations[1]);
  f.write(0, p);
  denied(f.run(), 'observation_count');
  const copy = structuredClone(f.payloads[0]);
  delete copy.restart;
  f.write(0, copy);
  denied(f.run(), 'restart_unproven');
});

test('tampered digest, missing signature and recomputed digest cannot authenticate; CLI leaks no input', t => {
  const f = fixture(t), path = f.paths[0];
  const original = JSON.parse(readFileSync(path));
  store(path, { ...original, sha256: hash('forged') });
  denied(f.run(), 'unauthenticated');
  store(path, { ...original, signature: undefined });
  denied(f.run(), 'unauthenticated');
  original.payload.observations[0].failed.data = 'private content';
  original.sha256 = hash(JSON.stringify(original.payload));
  store(path, original);
  denied(invoke('--verify', f.file, ...f.paths), 'unauthenticated');
  writeFileSync(path, '{"private":"bad JSON"');
  denied(invoke('--verify', f.file, ...f.paths), 'unreadable_input');
});

test('owner-only regular inputs, protected roots, no symlink traversal or hard links', t => {
  const f = fixture(t), path = f.paths[0], others = f.paths.slice(1);
  for (const file of [path, f.file]) {
    for (const mode of [0o400, 0o640, 0o644]) {
      chmodSync(file, mode);
      denied(f.run(), 'unsafe_file');
    }
    chmodSync(file, 0o600);
  }
  chmodSync(f.inbox, 0o755);
  denied(f.run(), 'unsafe_file');
  chmodSync(f.inbox, 0o700);
  const link = join(f.root, 'link'), parent = join(f.root, 'linked-parent');
  symlinkSync(path, link);
  symlinkSync(f.inbox, parent);
  for (const input of [link, join(parent, ids[0])]) denied(f.run([input, ...others]), 'unsafe_file');
  linkSync(path, join(f.inbox, 'alias'));
  denied(f.run(), 'unsafe_file');
});
