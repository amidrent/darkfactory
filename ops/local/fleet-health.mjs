#!/usr/bin/env node
// Offline M1-59 gate. Only the operator's enrollment defines identities and required units.
import { createHash, createPublicKey, generateKeyPairSync, sign, verify } from 'node:crypto';
import { closeSync, constants, fstatSync, openSync, readFileSync, realpathSync, statSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { pathToFileURL } from 'node:url';
import { isDeepStrictEqual as equal } from 'node:util';

const IDS = ['hub', 'worker', 'peer-1', 'peer-2'];
const MINUTE = 60_000, MAX_WINDOW = 8 * 24 * 60 * MINUTE;
const RETIRED = /df-(?:items|dream|evolution-deliver|web-proto-preview|web-v21-(?:preview|audit))|promoter?(?:[.@_-]|$)/i;
const sha = bytes => createHash('sha256').update(bytes).digest('hex');
const digest = x => typeof x === 'string' && /^[a-f0-9]{64}$/.test(x);
const positive = x => Number.isSafeInteger(x) && x > 0;
const record = x => x !== null && typeof x === 'object' && !Array.isArray(x);
const keys = (x, names) => record(x) && Object.keys(x).length === names.length && names.every(k => Object.hasOwn(x, k));
const fields = (x, names) => keys(x, names.split(' '));
const unique = (xs, valid) => Array.isArray(xs) && xs.every(valid) && new Set(xs).size === xs.length;
class Denied extends Error {}
function check(condition, code) { if (!condition) throw new Denied(code); }

function privateJson(path) {
  let fd;
  try {
    check(resolve(path) === path && realpathSync.native(path) === path, 'unsafe_file');
    const dir = statSync(dirname(path));
    check(dir.uid === process.getuid() && (dir.mode & 0o7777) === 0o700, 'unsafe_file');
    fd = openSync(path, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
    const st = fstatSync(fd);
    check(st.isFile() && st.nlink === 1 && st.uid === process.getuid() && (st.mode & 0o7777) === 0o600 &&
      st.size > 0 && st.size <= 4 * 1024 * 1024, 'unsafe_file');
    const bytes = readFileSync(fd);
    const value = JSON.parse(bytes);
    // One wire representation: no duplicate keys, lossy numbers or ambiguous signed fields.
    const text = JSON.stringify(value);
    check(bytes.equals(Buffer.from(text)) || bytes.equals(Buffer.from(text + '\n')), 'invalid_json');
    return value;
  } catch (error) {
    if (error instanceof Denied) throw error;
    throw new Denied('unreadable_input');
  } finally { if (fd !== undefined) closeSync(fd); }
}

const unitName = s => typeof s === 'string' && /^[\w@.:-]+\.[a-z]+$/.test(s) && !RETIRED.test(s);
const common = 'kind state aliases reverse dropIns fragmentSha256';
const kinds = {
  daemon: ['service', 'execSha256 writer ports'], oneshot: ['service', 'maxAgeMs'],
  timer: ['timer', 'target cycleMs'], path: ['path', 'target'], socket: ['socket', 'target'],
};

function validateUnits({ units, restartUnit }, writers) {
  check(record(units) && typeof restartUnit === 'string' && units[restartUnit]?.kind === 'daemon', 'missing_service');
  const names = new Set(Object.keys(units));
  let timers = 0;
  for (const [name, u] of Object.entries(units)) {
    check(unitName(name) && record(u) && typeof u.kind === 'string' && Object.hasOwn(kinds, u.kind), 'invalid_unit');
    const [suffix, extra] = kinds[u.kind];
    check(fields(u, `${common} ${extra}`) && name.endsWith(`.${suffix}`) && digest(u.fragmentSha256) &&
      unique(u.aliases, unitName) && unique(u.reverse, unitName) && unique(u.dropIns, digest) &&
      (u.state === 'enabled' || (u.kind !== 'timer' && u.state === 'static') ||
        (u.kind === 'oneshot' && u.state === 'disabled')), 'invalid_unit');
    for (const alias of u.aliases) {
      check(!names.has(alias) && alias.endsWith(`.${suffix}`), 'invalid_alias');
      names.add(alias);
    }
    if (u.kind === 'daemon') {
      check(digest(u.execSha256) && record(u.ports), 'invalid_unit');
      for (const [port, scope] of Object.entries(u.ports)) {
        const match = /^(?:tcp|udp):([1-9]\d{0,4})$/.exec(port);
        check(match && +match[1] <= 65535 && +match[1] !== 7321 && ['loopback', 'private'].includes(scope), 'invalid_port');
      }
      if (/^df3?-daemon\.service$/.test(name)) check(u.writer === 'book', 'writer_conflict');
      if (u.writer !== null) {
        check(typeof u.writer === 'string' && /^[a-z][a-z0-9-]*$/.test(u.writer) && !RETIRED.test(u.writer) &&
          !writers.has(u.writer), 'writer_conflict');
        writers.add(u.writer);
      }
    } else if (u.kind === 'oneshot') {
      check(positive(u.maxAgeMs) && u.maxAgeMs <= MAX_WINDOW, 'invalid_freshness');
    } else {
      const target = units[u.target];
      check(unitName(u.target) && ['daemon', 'oneshot'].includes(target?.kind), 'invalid_trigger');
      if (u.kind === 'timer') {
        check(target.kind === 'oneshot' && positive(u.cycleMs) && u.cycleMs <= target.maxAgeMs, 'invalid_cycle');
        timers++;
      }
    }
  }
  check(timers > 0, 'missing_timer');
}

function enrollment(policy) {
  check(fields(policy, 'schema round hosts') && policy.schema === 'df-fleet-enrollment.v1' && digest(policy.round) &&
    keys(policy.hosts, IDS), 'invalid_enrollment');
  const writers = new Set(), trusted = new Map(), machines = new Set(), publicKeys = new Set();
  for (const id of IDS) {
    const host = policy.hosts[id];
    check(fields(host, 'machineSha256 publicKey restartUnit units') && digest(host.machineSha256) &&
      !machines.has(host.machineSha256) && typeof host.publicKey === 'string' && !publicKeys.has(host.publicKey), 'invalid_identity');
    let key;
    try { key = createPublicKey({ key: Buffer.from(host.publicKey, 'base64'), type: 'spki', format: 'der' }); }
    catch { throw new Denied('invalid_identity'); }
    check(key.asymmetricKeyType === 'ed25519' && key.export({ type: 'spki', format: 'der' }).toString('base64') === host.publicKey,
      'invalid_identity');
    machines.add(host.machineSha256);
    publicKeys.add(host.publicKey);
    validateUnits(host, writers);
    trusted.set(id, key);
  }
  check(writers.has('book'), 'missing_writer');
  return trusted;
}

function authenticate(envelope, key) {
  check(key && fields(envelope, 'payload sha256 signature') && digest(envelope.sha256) &&
    typeof envelope.signature === 'string' && /^[a-f0-9]{128}$/.test(envelope.signature), 'unauthenticated');
  const bytes = Buffer.from(JSON.stringify(envelope.payload));
  check(sha(bytes) === envelope.sha256 && verify(null, bytes, key, Buffer.from(envelope.signature, 'hex')), 'unauthenticated');
}

const probes = ['unitFiles', 'timers', 'failed', 'show', 'reverse', 'dropIns', 'enablement', 'processes', 'ports',
  'cron', 'recipes', 'consumers', 'retired'];
function observation(sample, units, now) {
  check(keys(sample, ['at', 'reachable', ...probes]) && sample.reachable === true, 'unreachable_or_incomplete');
  check(positive(sample.at) && sample.at <= now && now - sample.at <= MAX_WINDOW, 'invalid_time');
  let first = sample.at;
  const data = {};
  for (const name of probes) {
    const probe = sample[name];
    check(fields(probe, 'at exit data') && positive(probe.at) && probe.at <= sample.at &&
      sample.at - probe.at <= 5 * MINUTE && probe.exit === 0, 'probe_failed');
    first = Math.min(first, probe.at);
    data[name] = probe.data;
  }
  check(data.failed === '', 'failed_units');
  for (const name of ['cron', 'recipes', 'consumers', 'retired']) check(equal(data[name], []), 'retirement_drift');
  const names = Object.keys(units), timers = names.filter(n => units[n].kind === 'timer');
  check(keys(data.show, names), 'service_inventory');
  check(keys(data.timers, timers), 'timer_inventory');
  const files = {}, enabled = {}, reverse = {}, dropIns = {}, processes = {}, ports = {};
  const invocations = new Set();
  for (const [name, u] of Object.entries(units)) {
    files[name] = enabled[name] = u.state;
    for (const alias of u.aliases) files[alias] = 'alias';
    reverse[name] = u.reverse;
    dropIns[name] = u.dropIns;
    const row = data.show[name];
    const service = ['daemon', 'oneshot'].includes(u.kind);
    const metadata = 'kind load active sub result fragmentSha256 aliases';
    check(record(row) && row.kind === u.kind && row.load === 'loaded' && row.result === 'success' &&
      row.fragmentSha256 === u.fragmentSha256 && equal(row.aliases, u.aliases), 'unhealthy_unit');
    if (service) {
      check(fields(row, `${metadata} pid execMainStatus invocationId startedAt successAt`) &&
        row.execMainStatus === 0 && typeof row.invocationId === 'string' && /^[a-f0-9]{32}$/.test(row.invocationId) &&
        row.invocationId !== '0'.repeat(32) && !invocations.has(row.invocationId) && positive(row.startedAt) &&
        positive(row.successAt) && row.startedAt <= row.successAt && row.successAt <= sample.show.at, 'invocation_failed');
      invocations.add(row.invocationId);
      if (u.kind === 'oneshot') {
        check(row.pid === 0 && ((row.active === 'inactive' && row.sub === 'dead') ||
          (row.active === 'active' && row.sub === 'exited')), 'unhealthy_unit');
        check(sample.at - row.successAt <= u.maxAgeMs, 'stale_oneshot');
      } else {
        check(row.active === 'active' && row.sub === 'running' && positive(row.pid) && !Object.hasOwn(processes, row.pid),
          'unhealthy_service');
        processes[row.pid] = { unit: name, execSha256: u.execSha256, writer: u.writer };
        for (const [port, scope] of Object.entries(u.ports)) {
          check(!Object.hasOwn(ports, port), 'port_conflict');
          ports[port] = { pid: row.pid, scope };
        }
      }
    } else {
      check(fields(row, `${metadata} target`) && row.target === u.target && row.active === 'active' &&
        row.sub === (u.kind === 'socket' ? 'listening' : 'waiting'), 'unhealthy_trigger');
    }
  }
  check(equal(data.unitFiles, files) && equal(data.enablement, enabled), 'unit_file_drift');
  check(equal(data.reverse, reverse) && equal(data.dropIns, dropIns), 'dependency_drift');
  check(equal(data.processes, processes), 'process_conflict');
  check(equal(data.ports, ports), 'listener_conflict');
  for (const name of timers) {
    const t = data.timers[name], { target } = units[name];
    check(fields(t, 'target last next') && t.target === target && positive(t.last) && positive(t.next) &&
      t.last <= sample.timers.at && t.last <= data.show[target].startedAt && t.next > sample.at &&
      t.next - sample.at <= units[target].maxAgeMs && sample.at - t.last <= units[target].maxAgeMs, 'stale_timer');
  }
  return { at: sample.at, first, show: data.show, timers: data.timers };
}

function inspectHost(payload, host, enrollmentSha256, now) {
  check(fields(payload.restart, 'unit at exit invocationId'), 'restart_unproven');
  check(fields(payload, 'schema id machineSha256 enrollmentSha256 observations restart') &&
    payload.schema === 'df-fleet-host.v1' && payload.machineSha256 === host.machineSha256 &&
    payload.enrollmentSha256 === enrollmentSha256, 'wrong_enrollment');
  check(Array.isArray(payload.observations) && payload.observations.length === 2, 'observation_count');
  const [before, after] = payload.observations.map(sample => observation(sample, host.units, now));
  check(now - after.at <= 15 * MINUTE, 'stale_receipt');
  const { restart } = payload, unit = host.restartUnit, current = after.show[unit];
  check(restart.unit === unit && restart.exit === 0 && positive(restart.at) && before.at < restart.at &&
    restart.at <= current.startedAt && current.successAt < after.first && restart.invocationId === current.invocationId &&
    current.invocationId !== before.show[unit].invocationId, 'restart_unproven');
  for (const [name, timer] of Object.entries(after.timers)) {
    const { target, cycleMs } = host.units[name];
    check(after.first - current.successAt >= cycleMs && timer.last > current.successAt && timer.last >= before.timers[name].next &&
      after.show[target].invocationId !== before.show[target].invocationId, 'cycle_unproven');
  }
  return { id: payload.id, observedAt: [before.at, after.at], units: Object.keys(host.units).length,
    timers: Object.keys(after.timers).length };
}

export function verifyFleet(enrollmentPath, paths, now = Date.now()) {
  const hosts = [];
  let code = 'pass';
  try {
    check(positive(now) && Array.isArray(paths) && paths.length === IDS.length, 'host_count');
    const policy = privateJson(enrollmentPath), trusted = enrollment(policy);
    const enrollmentSha256 = sha(JSON.stringify(policy)), receipts = new Map();
    for (const path of paths) {
      check(dirname(path) !== dirname(enrollmentPath), 'unsafe_file');
      const envelope = privateJson(path), id = envelope?.payload?.id;
      authenticate(envelope, trusted.get(id));
      check(!receipts.has(id), 'duplicate_host');
      receipts.set(id, envelope);
    }
    for (const id of IDS) {
      const { payload, sha256 } = receipts.get(id);
      hosts.push({ ...inspectHost(payload, policy.hosts[id], enrollmentSha256, now), sha256 });
    }
  } catch (error) { code = error instanceof Denied ? error.message : 'invalid_input'; }
  const report = { schema: 'df-fleet-acceptance.v1', ok: code === 'pass', code, passed: hosts.length, hosts };
  return { ...report, sha256: sha(JSON.stringify(report)) };
}

// A local signature round trip and a recomputed-digest negative control, never live evidence.
function selfTest() {
  const { publicKey, privateKey } = generateKeyPairSync('ed25519');
  const payload = { check: true }, bytes = Buffer.from(JSON.stringify(payload));
  const envelope = { payload, sha256: sha(bytes), signature: sign(null, bytes, privateKey).toString('hex') };
  authenticate(envelope, publicKey);
  payload.check = false;
  envelope.sha256 = sha(JSON.stringify(payload));
  try { authenticate(envelope, publicKey); }
  catch (error) { if (error instanceof Denied) return { ok: true, code: 'self_test_pass' }; }
  throw new Denied('self_test_failed');
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const [mode, ...args] = process.argv.slice(2);
  let result;
  try {
    if (mode === '--self-test' && !args.length) result = selfTest();
    else if (mode === '--verify') result = verifyFleet(args[0], args.slice(1));
    else result = { ok: false, code: 'usage' };
  } catch { result = { ok: false, code: 'self_test_failed' }; }
  console.log(JSON.stringify(result));
  process.exitCode = result.ok ? 0 : 1;
}
