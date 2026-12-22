#!/usr/bin/env node
// Offline M1-34 comparison. Never open the Book, launch a client, or handle a
// host MAC key. The independent witness pins the private, quiescent inputs;
// neither its signature nor a green comparison is a milestone or spend grant.
import { createHash, createPublicKey, verify } from 'node:crypto';
import { closeSync, constants, fstatSync, lstatSync, openSync, readFileSync, readSync, realpathSync } from 'node:fs';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { isDeepStrictEqual as equal, parseArgs } from 'node:util';

const MiB = 1024 * 1024, day = 86_400_000, maxTrackDuration = 366 * day, durationSkew = 1000;
const windows = new Map([['24h', day], ['7d', 7 * day], ['30d', 30 * day], ['all', 0]]);
const versions = new Map([['pi', ['3']], ['codex', ['0.177.3', '0.178.0']], ['agy', ['1.6.1']], ['opencode', ['2.6.3']]]);
const object = x => x !== null && typeof x === 'object' && !Array.isArray(x);
const text = x => typeof x === 'string' && x.length > 0 && x.length <= 256 && !/\s/.test(x);
const natural = x => Number.isSafeInteger(x) && x >= 0;
const positive = x => natural(x) && x > 0;
const digest = x => typeof x === 'string' && /^[a-f0-9]{64}$/.test(x);
const hash = data => createHash('sha256').update(data).digest('hex');
const fields = (x, keys) => object(x) && equal(Object.keys(x).sort(), keys.split(' ').sort());
class Red extends Error {}
function check(ok, code) {
  if (!ok) throw new Red(code);
}
function add(a, b) {
  check(natural(a) && natural(b) && natural(a + b), 'COUNTER_RANGE');
  return a + b;
}
function index(rows, key, code) {
  check(Array.isArray(rows), code);
  const result = new Map();
  for (const row of rows) {
    const id = key(row);
    check(text(id) && !result.has(id), code);
    result.set(id, row);
  }
  return result;
}

// JSON.parse silently overwrites duplicate IDs and can round a non-integer
// wire value into an integer. Check the original tokens, including escaped keys.
function json(bytes) {
  const raw = new TextDecoder('utf-8', { fatal: true }).decode(bytes);
  const data = JSON.parse(raw), stack = [];
  for (const [token, str, colon] of raw.matchAll(/("(?:[^"\\]|\\.)*")\s*(:)?|[{}]|-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?/g)) {
    if (token === '{') stack.push(new Set());
    else if (token === '}') stack.pop();
    else if (colon) {
      const name = JSON.parse(str);
      check(!stack.at(-1).has(name), 'DUPLICATE_KEY');
      stack.at(-1).add(name);
    } else if (!str) {
      const value = Number(token);
      check(Number.isFinite(value) && (!Number.isInteger(value) || Number.isSafeInteger(value) && !/[.eE]/.test(token)), 'COUNTER_RANGE');
    }
  }
  return data;
}

function privateBytes(path, limit) {
  const dir = lstatSync(dirname(path));
  check(dir.isDirectory() && dir.uid === process.geteuid() && (dir.mode & 0o7777) === 0o700 && realpathSync(path) === path, 'UNSAFE_INPUT');
  const fd = openSync(path, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
  try {
    const st = fstatSync(fd, { bigint: true });
    check(st.isFile() && st.nlink === 1n && st.uid === BigInt(process.geteuid()) && (st.mode & 0o7777n) === 0o600n &&
      st.size > 0 && st.size <= limit, 'UNSAFE_INPUT');
    const bytes = Buffer.alloc(Number(st.size));
    check(readSync(fd, bytes) === bytes.length && fstatSync(fd, { bigint: true }).ctimeNs === st.ctimeNs, 'INPUT_CHANGED');
    return bytes;
  } finally { closeSync(fd); }
}

function evidence(root, keyPath, fleet) {
  check(!keyPath.startsWith(root + '/'), 'WITNESS_INVALID');
  const pem = privateBytes(keyPath, 4096);
  check(pem.toString().startsWith('-----BEGIN PUBLIC KEY-----'), 'WITNESS_INVALID');
  const key = createPublicKey(pem);
  const raw = privateBytes(join(root, 'manifest.json'), 64 * 1024);
  const sig = privateBytes(join(root, 'manifest.sig'), 64);
  check(key.asymmetricKeyType === 'ed25519' && verify(null, raw, key, sig), 'WITNESS_INVALID');
  const manifest = json(raw);
  const names = ['baseline', 'before', 'after', 'verify', 'status', 'api-code', 'intake-heads', 'draft', 'plan', 'validate', 'enqueue', 'replay',
    'registry', 'track-audit', 'policy', 'admissions', 'usage', 'native'];
  for (const w of windows.keys()) names.push(`cli-${w}`, `api-${w}`);
  for (const p of fleet) names.push(`api-all-${p}`);
  check(fields(manifest, 'version mode head_sha256 files') && manifest.version === 1 && manifest.mode === 'live' &&
    digest(manifest.head_sha256) && fields(manifest.files, names.map(n => `${n}.json`).join(' ')), 'MANIFEST_INVALID');
  const data = Object.create(null);
  let remaining = 192 * MiB;
  for (const name of names) {
    const file = `${name}.json`; // Only fixed names and repository-owned project slugs.
    const bytes = privateBytes(join(root, file), Math.min(remaining, 64 * MiB));
    remaining -= bytes.length;
    check(hash(bytes) === manifest.files[file], 'EVIDENCE_CHANGED');
    data[name] = json(bytes);
  }
  check(data.verify.head_sha256 === manifest.head_sha256, 'HEAD_MISMATCH');
  data.planHash = manifest.files['plan.json'];
  return data;
}

const amounts = [
  ['TokensIn', 'tokens_in', 'TokensKnown', 'known_token_runs'],
  ['TokensOut', 'tokens_out', 'TokensKnown', 'known_token_runs'],
  ['CachedTokens', 'cached_tokens', 'CacheKnown', 'known_cache_runs'],
  ['CostMicro', 'cost_micro', 'CostKnown', 'known_cost_runs'],
  ['ChargeMicro', 'charge_micro', 'ChargeKnown', 'known_charge_runs'],
];
const statuses = ['running', 'ok', 'failed', 'cancelled', 'infra_failed', 'unknown'];
function bookRows(d, fleet) {
  const { baseline, before, after, status, verify: proof } = d;
  check(proof.ok === true && positive(proof.seq) && proof.seq === status.seq && proof.head_sha256 === status.head &&
    digest(proof.state_sha256) && natural(proof.proofs) && proof.green_proofs === proof.proofs &&
    status.proofs.length === proof.proofs && status.proofs.every(p => p.accepted === true) &&
    !Object.hasOwn(status, 'project_filter') && positive(status.at_ms) && status.at_ms > before.At && status.at_ms <= after.At, 'HEAD_MISMATCH');
  check(baseline.At < before.At && before.At < after.At && after.At - baseline.At <= day, 'CUT_INVALID');
  for (const cut of [baseline, before, after]) {
    check(cut.Demo === false && positive(cut.At) && object(cut.Projects) && equal(new Set(Object.keys(cut.Projects)), fleet) &&
      [...fleet].every(id => cut.Projects[id].ID === id), 'FLEET_MISMATCH');
  }
  check(equal(new Set(index(status.projects, p => p.id, 'FLEET_MISMATCH').keys()), fleet), 'FLEET_MISMATCH');
  check(object(after.Runs) && object(after.TrackRuns) && equal(baseline.TrackRuns, before.TrackRuns), 'BOOK_INVALID');
  for (const key of ['Runs', 'Tasks', 'Requests', 'Proofs', 'SpecReviews', 'Checks', 'Projects']) {
    check(equal(before[key], after[key]), 'TRACK_CODE_DELTA');
  }
  const proofs = index(status.proofs, p => p.id, 'PROOF_MISMATCH');
  check(Object.keys(after.Proofs ?? {}).length === proofs.size && [...proofs].every(([id, p]) =>
    after.Proofs[id]?.ID === id && after.Proofs[id].Task === p.task && text(p.sha) && after.Proofs[id].SHA === p.sha), 'PROOF_MISMATCH');
  for (const [id, p] of Object.entries(baseline.Proofs ?? {})) {
    check(proofs.has(id) && proofs.get(id).task === p.Task && proofs.get(id).sha === p.SHA, 'PROOF_MISMATCH');
  }
  const bindings = new Map();
  for (const sr of Object.values(after.SpecReviews)) {
    for (const id of [sr.RunID, ...(sr.Members ?? []).map(m => m.RunID)]) {
      if (id) bindings.set(id, bindings.has(id) && bindings.get(id) !== sr.Project ? '' : sr.Project);
    }
  }
  const counts = Object.fromEntries(['total', ...statuses].map(k => [k, 0]));
  const rows = [];
  for (const track of [false, true]) {
    const map = track ? after.TrackRuns : after.Runs;
    const prior = (track ? before.TrackRuns : baseline.Runs) ?? {};
    const start = track ? before.At : baseline.At, end = track ? after.At : before.At;
    for (const [id, old] of Object.entries(prior)) check(equal(old, map[id]), 'BASELINE_CHANGED');
    for (const [id, r] of Object.entries(map)) {
      const fresh = !Object.hasOwn(prior, id);
      check(text(id) && id === r.ID && positive(r.End) && natural(r.Start) && r.Start <= r.End &&
        r.End <= (fresh ? end : start) && (!fresh || r.Start > start) && text(r.Status) && r.Status !== 'running', 'CUT_INVALID');
      for (const [field, , flag] of amounts) {
        const known = !track && !Object.hasOwn(r, flag) ? false : r[flag];
        check(known === true ? natural(r[field]) : known === false && r[field] === null, 'PRESENCE_INVALID');
      }
      check(!r.CacheKnown || r.TokensKnown && r.CachedTokens <= r.TokensIn, 'CACHE_INVALID');
      const task = after.Tasks[r.Task];
      const project = track ? r.Project : r.Task ? task?.Project ?? '' : r.Role === 'spec_review' ? bindings.get(id) ?? '' : '';
      check(fleet.has(project) || !fresh && !track && project === '', 'PROJECT_INVALID');
      if (track) {
        const keys = 'ID Project Kind Provider Family Model Start End DurationMS Status Exit SummaryCode TokensKnown CacheKnown CostKnown ChargeKnown TokensIn TokensOut CachedTokens CostMicro ChargeMicro';
        check(/^[a-f0-9]{32}$/.test(id) && !Object.hasOwn(after.Runs, id) && !Object.hasOwn(after.Tasks, id) &&
          !proofs.has(id) && (fields(r, keys) || fields(r, keys + ' ParentID')) &&
          ['research', 'colab', 'experiment', 'benchmark'].includes(r.Kind) && statuses.includes(r.Status) &&
          // Monotonic elapsed may differ from wall clock by rounding; bound both.
          natural(r.DurationMS) && r.DurationMS <= maxTrackDuration && r.End - r.Start <= maxTrackDuration &&
          Math.abs(r.DurationMS - (r.End - r.Start)) <= durationSkew, 'TRACK_INVALID');
        counts.total++;
        counts[r.Status]++;
      }
      rows.push({ r, project, track, fresh, request: task?.Request });
    }
  }
  check(equal(counts, status.track_counts), 'TRACK_COUNTS');
  // status.at_ms is the last Book transaction, NOT the wall clock used for its
  // recent runs. Require the same recent set as the adjacent 24h CLI capture.
  const recent = index(status.runs, r => r.id, 'STATUS_RUNS');
  for (const { r, track } of rows) {
    if (track || r.End < d['cli-24h'].from_ms) continue;
    const s = recent.get(r.ID);
    check(s && s.task === r.Task && s.role === r.Role && s.status === r.Status && s.provider === r.Provider && s.family === r.Family, 'STATUS_RUNS');
    for (const [field, key, flag] of amounts) {
      const name = flag.replace('Known', '').toLowerCase() + '_known';
      check(s[key] === r[field] && s[name] === (r[flag] === true), 'STATUS_USAGE');
    }
    recent.delete(r.ID);
  }
  check(!recent.size, 'STATUS_RUNS');
  return rows;
}

function intake(d, rows) {
  const { plan, draft, validate, enqueue, replay, baseline, before } = d;
  const sr = before.SpecReviews[enqueue.spec_review_id], req = before.Requests[enqueue.request_id];
  let seq = 0;
  for (const phase of ['draft', 'validate', 'replay']) {
    const pair = d['intake-heads'][phase];
    check(Array.isArray(pair) && pair.length === 2 && fields(pair[0], 'seq head') && equal(pair[0], pair[1]) &&
      digest(pair[0].head) && positive(pair[0].seq) && pair[0].seq > seq && pair[0].seq < d.verify.seq, 'INTAKE_MUTATION');
    seq = pair[0].seq;
  }
  check(text(plan.plan_id) && typeof plan.simplify === 'boolean' && ['quick', 'feature', 'research', 'hardened'].includes(plan.profile) &&
    [draft, validate, enqueue].every(x => x.project === plan.project && x.plan_id === plan.plan_id && x.profile === plan.profile &&
      x.fast_track === false && x.idempotent === false) && [draft, validate].every(x => x.valid === true && x.stage3_required === true &&
      x.simplify === plan.simplify) && equal(draft.gates, validate.gates), 'DRAFT_INVALID');
  check(sr && sr.ID === enqueue.spec_review_id && sr.ID === validate.spec_review_id && sr.Project === plan.project &&
    sr.Profile === plan.profile && sr.Status === 'pass' && sr.OpenFindings === 0 && sr.PlanSHA256 === d.planHash &&
    text(sr.CaseID) && positive(sr.Round) && sr.SpecPath === plan.spec_path && sr.TicketsPath === plan.tickets_path &&
    text(sr.PlanPath) && digest(sr.SpecSHA256) && digest(sr.LogSHA256) && digest(sr.ManifestSHA256) &&
    sr.ManifestSHA256 === validate.manifest_sha256 && sr.ManifestSHA256 === enqueue.manifest_sha256 &&
    sr.At > baseline.At && sr.At <= before.At && !Object.values(before.SpecReviews).some(s => s.CaseID === sr.CaseID && s.Round > sr.Round), 'REVIEW_BINDING');
  const prior = baseline.Requests?.[enqueue.request_id];
  const expectedDigest = hash(JSON.stringify({ fast_track_reason: '', manifest_sha256: sr.ManifestSHA256,
    request_id: prior ? prior.ID : '', spec_review_id: sr.ID, urgent_decision_id: '' }));
  check(req && req.ID === enqueue.request_id && req.Project === plan.project && req.Profile === plan.profile &&
    (!prior || prior.Project === req.Project && ['intake', 'waiting_spec_review'].includes(prior.Status)) &&
    !rows.some(x => !x.track && !x.fresh && x.request === req.ID) && validate.digest === expectedDigest &&
    validate.digest === enqueue.digest && equal(replay, { ...enqueue, idempotent: true }), 'ENQUEUE_REPLAY');
  const gates = index(validate.gates, g => g.id_ref, 'GATE_MISMATCH');
  const tasks = index(enqueue.tasks, t => t.id_ref, 'TASK_MISMATCH');
  const ids = new Set(enqueue.tasks.map(t => t.task_id));
  const admitted = Object.values(before.Tasks).filter(t => t.Request === req.ID).map(t => t.ID);
  check(tasks.size >= 1 && tasks.size <= 25 && tasks.size === gates.size && ids.size === tasks.size && equal(ids, new Set(admitted)) &&
    tasks.size === index(plan.tickets, t => t.id_ref, 'TASK_MISMATCH').size && (!before.Projects[plan.project].Push || tasks.size === 1), 'TASK_MISMATCH');
  for (const ticket of plan.tickets) {
    const g = gates.get(ticket.id_ref), t = tasks.get(ticket.id_ref), b = before.Tasks[t?.task_id];
    check(g && t && b && !Object.hasOwn(baseline.Tasks ?? {}, b.ID) && b.ID === t.task_id && b.Project === req.Project && b.Request === req.ID &&
      b.Profile === plan.profile && b.Stage3Required === true && b.SpecReviewID === sr.ID && !b.FastTrack &&
      b.PlanPath === sr.PlanPath && b.SpecPath === sr.SpecPath && b.Role === g.role && g.role === (before.Projects[req.Project].Push ? 'release' : 'worker') &&
      g.stage3_required === true && g.fast_track === false && g.review_mode === 'dual' && g.require_spec_review === true &&
      ticket.review_mode === g.review_mode && b.ReviewMode === g.review_mode && b.RequireSpecReview === true &&
      g.simplify === (ticket.simplify ?? plan.simplify) && g.simplify === (b.Simplify ?? false) &&
      g.security_audit === (ticket.security_audit ?? false) && g.security_audit === (b.SecurityAudit ?? false) &&
      Object.keys(g).every(k => equal(g[k], t[k])) && Array.isArray(ticket.allowed_paths) && ticket.allowed_paths.length && equal(ticket.allowed_paths, t.allowed_paths) &&
      equal(t.allowed_paths, b.AllowedPaths), 'GATE_MISMATCH');
  }
  const fresh = rows.filter(x => x.fresh && !x.track);
  check(fresh.some(x => ids.has(x.r.Task) && x.r.Role === 'worker' && x.r.TokensKnown) &&
    fresh.every(x => x.r.Role === 'spec_review' || ids.has(x.r.Task)), 'CODE_INTAKE_MISSING');
  for (const id of new Set([sr.RunID, ...(sr.Members ?? []).map(m => m.RunID)])) {
    check(fresh.some(x => x.r.ID === id && x.r.Role === 'spec_review' && x.r.Status === 'ok' && x.r.ManifestSHA256 === sr.ManifestSHA256 &&
      x.project === req.Project && x.r.TokensKnown), 'PANEL_MISSING');
  }
}

function terminal(r, settled) {
  const nonzero = Number.isInteger(r.Exit) && r.Exit !== 0 && Math.abs(r.Exit) <= 255;
  const reason = r.SummaryCode;
  switch (r.Status) {
    case 'ok': return reason === 'completed' && (r.Exit === 0 || r.Exit === null && r.Model !== 'none' && settled);
    case 'failed': return nonzero && ['signal', 'nonzero'].includes(reason);
    case 'unknown': return r.Exit === null && ['lost', 'turn_unconfirmed'].includes(reason);
    case 'cancelled': return r.Exit === null ? reason === 'abandoned' : nonzero && reason === 'signal';
    case 'infra_failed': return r.Exit === null ? reason === 'launch_failed' : nonzero && reason === 'signal';
    default: return false;
  }
}

function tracking(d, rows, fleet) {
  const report = d['track-audit'], reg = d.registry;
  const fresh = new Map(rows.filter(x => x.track && x.fresh).map(({ r }) => [r.ID, r]));
  const n = fresh.size;
  check(fields(reg, 'registry wrapper') && report.ok === true && equal(report.issues, {}) && report.projects === 10 && report.active === 0 &&
    [report.starts, report.terminals, report.book_starts, report.book_terminals].every(v => v === n) &&
    report.code_runs === Object.keys(d.after.Runs).length &&
    equal(report.queue, { pending: 0, oldest_age_ms: 0, gaps: 0, reserved: 0, circuits: 0 }), 'TRACK_GATE_RED');
  const projects = new Set(), seen = new Set();
  let continuations = 0, recovered = 0;
  for (const source of ['registry', 'wrapper']) {
    check(Array.isArray(reg[source]) && reg[source].length > 0 && reg[source].length === report.producers[source], 'PRODUCER_GAP');
    for (const entry of reg[source]) {
      const { start: s, finish: f } = entry;
      const keys = 'start finish start_ack finish_ack', start = 'id project kind provider family model start_ms';
      check((fields(entry, keys) || fields(entry, keys + ' settlement')) && (fields(s, start) || fields(s, start + ' parent_id')) &&
        fields(f, 'id project end_ms duration_ms status exit summary_code'), 'PRODUCER_GAP');
      const r = fresh.get(s.id);
      check(r && !seen.has(s.id), 'LAUNCH_ID_MISMATCH');
      seen.add(s.id);
      projects.add(s.project);
      check(s.project === r.Project && s.kind === r.Kind && s.parent_id === r.ParentID && s.start_ms === r.Start &&
        s.provider === r.Provider && s.family === r.Family && s.model === r.Model, 'START_MISMATCH');
      check(f && f.id === s.id && f.project === r.Project && f.end_ms === r.End && natural(f.duration_ms) && f.duration_ms === r.DurationMS &&
        f.status === r.Status && f.exit === r.Exit && f.summary_code === r.SummaryCode &&
        ['running', 'pending', r.Status].includes(entry.start_ack) && ['pending', r.Status].includes(entry.finish_ack), 'FINISH_MISMATCH');
      check(terminal(r, source === 'registry' && entry.settlement === 'settled_ok'), 'SETTLEMENT_MISSING');
      if (r.ParentID !== undefined) {
        const parent = fresh.get(r.ParentID);
        check(source === 'registry' && parent && parent.Project === s.project && parent.Start < r.Start, 'CONTINUATION_GAP');
        continuations++;
      }
      if (entry.start_ack === 'pending' || entry.finish_ack === 'pending') recovered++;
    }
  }
  check(seen.size === n && equal(projects, fleet), 'PROJECT_COVERAGE');
  check(continuations && continuations === report.producers.continuations && recovered && recovered === report.producers.recovered, 'RECOVERY_GAP');
}

// A native witness carries only completed request counters, never transcripts.
// In particular, a Pi front end is NOT a second measurement of its provider.
function tokensFor(a, u, previous) {
  const { backend } = a.scope;
  let input, output, read, write;
  if (backend === 'codex') {
    check(fields(u, 'before snapshots') && Array.isArray(u.snapshots) && u.snapshots.length, 'CODEX_DELTA');
    const counters = x => {
      const keys = 'input_tokens cached_input_tokens output_tokens';
      check(fields(x, keys) || fields(x, keys + ' cache_write_input_tokens'), 'CODEX_DELTA');
      const v = [x.input_tokens, x.output_tokens, x.cached_input_tokens, x.cache_write_input_tokens ?? 0];
      check(Object.values(x).every(natural) && add(v[2], v[3]) <= v[0], 'CODEX_DELTA');
      return v;
    };
    const base = counters(u.before);
    check(!previous.last || equal(previous.last, u.before), 'CODEX_DELTA');
    let last = base, writes = Object.hasOwn(u.before, 'cache_write_input_tokens');
    for (const snap of u.snapshots) {
      const current = counters(snap);
      check(current.every((x, i) => x >= last[i]) && (!writes || Object.hasOwn(snap, 'cache_write_input_tokens')), 'CODEX_DELTA');
      last = current;
      writes = Object.hasOwn(snap, 'cache_write_input_tokens');
    }
    previous.last = u.snapshots.at(-1);
    [input, output, read, write] = last.map((x, i) => x - base[i]);
  } else if (backend === 'agy' && a.native_provider === 'google') {
    const keys = 'promptTokenCount candidatesTokenCount thoughtsTokenCount';
    check(fields(u, keys) || fields(u, keys + ' cachedContentTokenCount'), 'NATIVE_SCHEMA');
    input = u.promptTokenCount;
    output = add(u.candidatesTokenCount, u.thoughtsTokenCount);
    read = Object.hasOwn(u, 'cachedContentTokenCount') ? u.cachedContentTokenCount : undefined;
    write = 0; // this schema has no cache creation charge
  } else {
    if (backend === 'pi') {
      check(fields(u, 'input output cacheRead cacheWrite'), 'NATIVE_SCHEMA');
      ({ input, output, cacheRead: read, cacheWrite: write } = u);
    } else if (backend === 'agy') {
      check(a.native_provider === 'anthropic' && fields(u, 'input_tokens output_tokens cache_read_input_tokens cache_creation_input_tokens'), 'NATIVE_SCHEMA');
      ({ input_tokens: input, output_tokens: output, cache_read_input_tokens: read, cache_creation_input_tokens: write } = u);
    } else {
      check(fields(u, 'input output reasoning cache') && fields(u.cache, 'read write'), 'NATIVE_SCHEMA');
      input = u.input;
      output = add(u.output, u.reasoning);
      ({ read, write } = u.cache);
    }
    input = add(add(input, read), write);
  }
  check(natural(input) && natural(output) && (read === undefined || add(read, write) <= input), 'NATIVE_COUNTER');
  return { input, output, read, write };
}

// Match usage.Tariff.Digest and price in exact rational micro-USD. One USD per
// million tokens is one micro-USD per token; round ONCE at the run boundary.
function ratio(n, d) {
  let x = n, y = d;
  while (y) [x, y] = [y, x % y];
  return [n / x, d / x];
}
const plus = ([n, d], [m, e]) => ratio(n * e + m * d, d * e);
function halfUp([n, den]) {
  const micro = Number((2n * n + den) / (2n * den));
  check(natural(micro), 'COUNTER_RANGE');
  return micro;
}
const dimensions = ['uncached_input', 'cache_read', 'cache_write', 'output'];
function catalog(tariffs) {
  const bySeat = new Map();
  for (const t of index(tariffs, t => t.version, 'TARIFF_INVALID').values()) {
    const end = t.effective_to_ms === undefined ? 0 : t.effective_to_ms;
    const keys = 'version provider model billing_mode currency effective_from_ms rates';
    check((fields(t, keys) || fields(t, keys + ' effective_to_ms')) && t.currency === 'USD' &&
      text(t.provider) && text(t.model) && ['metered_api', 'subscription'].includes(t.billing_mode) &&
      positive(t.effective_from_ms) && natural(end) && (!end || end > t.effective_from_ms) &&
      object(t.rates) && Object.keys(t.rates).every(k => dimensions.includes(k)), 'TARIFF_INVALID');
    const h = createHash('sha256');
    function int(n) { const b = Buffer.alloc(8); b.writeBigInt64BE(BigInt(n)); h.update(b); }
    for (const s of ['df3-usage-tariff-v1', t.version, t.provider, t.model, t.billing_mode, t.currency]) {
      int(Buffer.byteLength(s)); h.update(s);
    }
    int(t.effective_from_ms); int(end);
    const rates = dimensions.map(k => {
      const r = t.rates[k];
      if (k.startsWith('cache_') && (r === undefined || equal(r, { num: 0, den: 0 }))) {
        h.update(Buffer.of(0));
        return null;
      }
      check(fields(r, 'num den') && natural(r.num) && positive(r.den), 'TARIFF_INVALID');
      const pair = ratio(BigInt(r.num), BigInt(r.den));
      h.update(Buffer.of(1)); int(pair[0]); int(pair[1]);
      return pair;
    });
    const key = JSON.stringify([t.provider, t.model, t.billing_mode]);
    const group = bySeat.get(key) ?? [];
    group.push({ start: t.effective_from_ms, end: end || Infinity, version: t.version, rates, digest: h.digest('hex') });
    bySeat.set(key, group);
  }
  for (const group of bySeat.values()) {
    group.sort((a, b) => a.start - b.start);
    check(group.every((t, i) => !i || group[i - 1].end <= t.start), 'TARIFF_AMBIGUOUS');
  }
  return bySeat;
}

function price(a, rec, t, tariffs) {
  if (Object.hasOwn(rec, 'billed_usd')) {
    const usd = rec.billed_usd;
    check(a.billing_mode === 'metered' && ['agy', 'opencode'].includes(a.scope.backend) && typeof usd === 'string' &&
      usd.length <= 64 && /^\d+(?:\.\d+)?$/.test(usd), 'BILL_INVALID');
    const [whole, part = ''] = usd.split('.');
    return [{ source: 'provider' }, ratio(BigInt(whole + part) * 1_000_000n, 10n ** BigInt(part.length))];
  }
  const key = JSON.stringify([a.native_provider, a.scope.model, a.billing_mode === 'metered' ? 'metered_api' : a.billing_mode]);
  const rate = tariffs.get(key)?.find(r => r.start <= rec.at_ms && rec.at_ms < r.end);
  if (!rate || t.input && t.read === undefined) return [{ source: 'unknown' }, [0n, 1n]];
  const counts = [t.input - (t.read ?? 0) - t.write, t.read ?? 0, t.write, t.output];
  let sum = [0n, 1n];
  for (const [i, count] of counts.entries()) {
    if (!count) continue;
    check(rate.rates[i], 'TARIFF_DIMENSION');
    const [n, d] = rate.rates[i];
    sum = plus(sum, [n * BigInt(count), d]);
  }
  return [{ source: 'tariff', rate_version: rate.version, tariff_digest: rate.digest }, sum];
}

function measure(a, native, receipt, tariffs, recordIDs) {
  const s = a.scope;
  check(fields(native, 'scope version provider records') && native.version === a.version && native.provider === a.native_provider &&
    equal(native.scope, s) && equal(receipt.scope, s) && Array.isArray(native.records), 'NATIVE_MISSING');
  const acct = receipt.accounting;
  if (!native.records.length) {
    // A failed/cancelled/killed model run with zero completed native requests
    // keeps wholly unknown accounting. No counter is synthesized as zero.
    check(fields(acct, 'tokens cost charge') &&
      equal(acct, { tokens: {}, cost: { source: 'unknown' }, charge: {} }), 'RECEIPT_MISMATCH');
    return { input: null, output: null, read: null, micro: null, billed: 0, measured: false };
  }
  const seen = new Map(), previous = {};
  let input = 0, output = 0, read = 0, write = 0, provenance, sum = [0n, 1n], billed = [0n, 1n];
  for (const rec of native.records) {
    const keys = 'id_sha256 at_ms usage';
    check((fields(rec, keys) || fields(rec, keys + ' billed_usd')) && Buffer.byteLength(JSON.stringify(rec)) <= MiB &&
      digest(rec.id_sha256) && positive(rec.at_ms) &&
      s.start_ms <= rec.at_ms && rec.at_ms <= s.end_ms, 'RECORD_INVALID');
    if (seen.has(rec.id_sha256)) {
      check(equal(seen.get(rec.id_sha256), rec), 'RECORD_CONFLICT');
      continue;
    }
    seen.set(rec.id_sha256, rec);
    const globalKey = s.backend === 'agy'
      ? `agy:${a.native_provider}:${rec.id_sha256}`
      : `${s.backend}:${s.session_sha256}:${rec.id_sha256}`;
    check(!recordIDs.has(globalKey), 'RECORD_CONFLICT');
    recordIDs.set(globalKey, rec.id_sha256);
    const t = tokensFor(a, rec.usage, previous);
    input = add(input, t.input); output = add(output, t.output);
    if (t.read === undefined) read = null;
    else if (read !== null) read = add(read, t.read);
    write = add(write, t.write);
    const [source, exact] = price(a, rec, t, tariffs);
    if (source.source === 'provider') billed = plus(billed, exact);
    if (!provenance) provenance = source;
    // A run cannot express mixed rates, partial coverage or two sources.
    if (!equal(source, provenance)) provenance = { source: 'unknown' };
    if (provenance.source !== 'unknown') sum = plus(sum, exact);
  }
  // omitempty in usage.Accounting is compared FROM independent measurements;
  // missing counters in a native record can never become measured zeros.
  const tokens = { tokens_known: true };
  if (input) tokens.tokens_in = input;
  if (output) tokens.tokens_out = output;
  if (read !== null) {
    tokens.cache_known = true;
    if (read) tokens.cached_tokens = read;
    if (write) tokens.cache_write_tokens = write;
  }
  const cost = { ...provenance };
  let micro = null;
  if (cost.source !== 'unknown') {
    const [n, den] = sum;
    micro = halfUp(sum);
    cost.known = true;
    if (micro) cost.micro = micro;
    if (den !== 1n) {
      cost.exact_micro_num = String(n);
      cost.exact_micro_den = String(den);
    }
  }
  check(fields(acct, 'tokens cost charge') && equal(acct.tokens, tokens) && equal(acct.cost, cost), 'RECEIPT_MISMATCH');
  // Even when a mixed-source run has no single attributable cost, known
  // provider bills still impose a floor on its incremental liability.
  return { input, output, read, micro, billed: halfUp(billed), measured: true };
}

function measurements(d, rows, fleet) {
  const projects = index(d.policy.projects, p => p.project, 'POLICY_INVALID');
  check(fields(d.policy, 'projects tariffs') && equal(new Set(projects.keys()), fleet), 'POLICY_INVALID');
  const seats = new Map();
  for (const p of projects.values()) {
    check(fields(p, 'project scope_mode cap_micro seats') && p.scope_mode === 'strict' && natural(p.cap_micro), 'POLICY_INVALID');
    seats.set(p.project, index(p.seats, seat => `${seat.provider}/${seat.model}`, 'POLICY_INVALID'));
  }
  const tariffs = catalog(d.policy.tariffs);
  const admissions = index(d.admissions, a => a.scope.run_id, 'ADMISSION_INVALID');
  const usage = index(d.usage, u => u.scope.run_id, 'USAGE_INVALID');
  const native = index(d.native, n => n.scope.run_id, 'NATIVE_INVALID');
  const adapters = new Set(), nonces = new Set(), receipts = new Set(), receiptIDs = new Set();
  const sessions = new Map(), events = new Map(), recordIDs = new Map();
  let costs = 0, subscriptions = 0, tracks = 0;
  for (const { r, track, fresh, project, request } of rows) {
    if (!fresh) continue;
    if (track ? r.Model === 'none' : r.Role === 'check') {
      check((track ? r.Provider === 'none' && r.Family === 'none' : r.Provider === 'local' && r.Reserved === 0) &&
        amounts.every(([k]) => r[k] === null || k === 'ChargeMicro' && r[k] === 0), 'NON_MODEL_USAGE');
      continue;
    }
    const a = admissions.get(r.ID), u = usage.get(r.ID), n = native.get(r.ID);
    check(a && u && n, 'RECEIPT_MISSING');
    admissions.delete(r.ID); usage.delete(r.ID); native.delete(r.ID);
    const s = a.scope, panel = !track && r.Role === 'spec_review';
    check(fields(a, 'scope provider family model project native_provider version transport billing_mode bound_micro reserved_micro charge_micro') &&
      fields(s, 'run_id attempt launch_nonce_sha256 backend model session_sha256 start_offset start_ms end_ms') &&
      positive(s.attempt) && (track ? s.attempt === 1 : r.Attempt === s.attempt) && natural(s.start_offset) && s.start_offset <= 64 * MiB &&
      (['pi', 'codex'].includes(s.backend) || s.start_offset === 0) && text(s.model) && versions.get(s.backend)?.includes(a.version) &&
      positive(s.start_ms) && positive(s.end_ms) && r.Start <= s.start_ms && s.start_ms <= s.end_ms && s.end_ms <= r.End &&
      (!track || s.model === r.Model && r.Start === s.start_ms && r.End === s.end_ms) &&
      a.project === project && a.provider === r.Provider && a.family === r.Family && a.model === r.Model && text(a.native_provider) &&
      (track ? a.transport === 'track' : panel ? a.transport === 'panel' : ['interactive', 'batch'].includes(a.transport)), 'SCOPE_MISMATCH');
    const route = seats.get(project).get(`${r.Provider}/${r.Model}`);
    check(equal(route, { provider: r.Provider, family: r.Family, model: r.Model, billing_mode: a.billing_mode, bound_micro: a.bound_micro }), 'ROUTE_MISMATCH');
    const piRunner = s.backend === 'pi' && (r.Provider === 'codex' || panel && r.Family === 'openai');
    const provider = r.Family === 'deepseek' && (s.backend === 'pi' || r.Provider === 'opencode-go') ? 'opencode-go' : r.Family;
    check(a.native_provider === provider && (s.model === r.Model || s.backend === 'agy' && r.Model === 'claude-opus-5.5' && s.model === 'claude-opus-5-5' ||
      s.backend === 'pi' && r.Model === 'gpt-6.3-astra' && s.model === r.Model + '-persistent') &&
      (s.backend === r.Provider || piRunner || r.Provider === 'opencode-go' && ['pi', 'opencode'].includes(s.backend)), 'BACKEND_MISMATCH');
    check(fields(u, 'scope receipt_sha256 id_sha256 accounting') && digest(u.receipt_sha256) && !receipts.has(u.receipt_sha256) &&
      digest(u.id_sha256) && !receiptIDs.has(u.id_sha256) && digest(s.launch_nonce_sha256) &&
      !nonces.has(s.launch_nonce_sha256) && digest(s.session_sha256), 'RECEIPT_REUSE');
    receipts.add(u.receipt_sha256); receiptIDs.add(u.id_sha256); nonces.add(s.launch_nonce_sha256);
    const session = s.backend + ':' + s.session_sha256;
    if (!sessions.has(session)) sessions.set(session, []);
    sessions.get(session).push(s);
    if (!n.records.length) check(r.Status !== 'ok', 'NATIVE_MISSING');
    const m = measure(a, n, u, tariffs, recordIDs);
    check(m.input === r.TokensIn && m.output === r.TokensOut && m.read === r.CachedTokens && m.micro === r.CostMicro, 'BOOK_USAGE');
    const cap = projects.get(project).cap_micro, bound = a.reserved_micro, charge = a.charge_micro;
    const paid = a.billing_mode === 'metered', prepaid = a.billing_mode === 'subscription';
    check((paid || prepaid) && natural(bound) && bound === a.bound_micro && bound <= cap && (paid ? bound > 0 : bound === 0) &&
      (a.transport !== 'interactive' || !paid) && (track || bound === r.Reserved) && natural(charge) && charge <= bound &&
      (!paid || m.micro === null || m.micro <= bound) && m.billed <= charge &&
      !/COST_CAP|USAGE_UNTRUSTED/.test(r.Error ?? ''), 'COST_CAP');
    const claim = u.accounting.charge;
    const explicit = equal(claim, charge ? { known: true, micro: charge } : { known: true }) && r.ChargeMicro === charge;
    const prepaidZero = prepaid && equal(claim, {}) &&
      (a.transport === 'interactive' ? r.ChargeMicro === 0 : r.ChargeMicro === null);
    const unknownUsage = !m.measured && equal(claim, {}) && r.ChargeMicro === null && (paid ? charge === bound : charge === 0);
    check(explicit || prepaidZero || unknownUsage, 'CHARGE_UNKNOWN');
    if (!track && !panel) check(text(request), 'REQUEST_MISSING');
    if (!events.has(project)) events.set(project, []);
    // Debit every paid project at start, regardless of transport or request.
    // A failed/cancelled run never releases its reservation; simultaneous
    // starts precede refunds at the same timestamp.
    events.get(project).push([r.Start, bound, cap], [r.End, r.Status === 'ok' ? charge - bound : 0, cap]);
    if (m.input || m.output) {
      adapters.add(s.backend);
      if (track) tracks++;
      if (m.micro !== null) costs++;
      if (prepaid && m.micro === null) subscriptions++;
    }
  }
  check(!admissions.size && !usage.size && !native.size, 'ORPHAN_RECEIPT');
  for (const list of sessions.values()) {
    list.sort((a, b) => a.start_ms - b.start_ms);
    check(list.every((s, i) => !i || s.start_ms > list[i - 1].end_ms && s.start_offset > list[i - 1].start_offset), 'SESSION_OVERLAP');
  }
  for (const list of events.values()) {
    let held = 0;
    for (const [, delta, cap] of list.sort((a, b) => a[0] - b[0] || b[1] - a[1])) {
      held += delta;
      check(natural(held) && held <= cap, 'COST_CAP');
    }
  }
  check(adapters.size === versions.size && tracks > 0, 'ADAPTER_COVERAGE');
  check(costs > 0 && subscriptions > 0, 'COST_COVERAGE');
}

function empty() {
  return { total_runs: 0, known_token_runs: 0, known_cache_runs: 0, known_cost_runs: 0, known_charge_runs: 0,
    tokens_in: null, tokens_out: null, cached_tokens: null, cost_micro: null, charge_micro: null };
}
function accumulate(total, r) {
  total.total_runs++;
  for (const [field, key, , count] of amounts) {
    if (r[field] === null) continue;
    if (field !== 'TokensOut') total[count]++;
    total[key] = add(total[key] ?? 0, r[field]);
  }
  if (Object.hasOwn(total, 'unresolved_runs') && r.Status === 'unknown' && r.Kind) total.unresolved_runs++;
}
function telemetry(actual, expected, code) {
  check(object(actual) && Object.keys(empty()).every(k => actual[k] === expected[k]), code);
}
function codeSummary(actual, expected) {
  telemetry(actual, expected, 'CODE_SUMMARY');
  const n = actual.attributed_terminal;
  check(natural(n) && natural(actual.accepted_in_book) && natural(actual.intermediate_workers_done) &&
    natural(actual.published) && natural(actual.unattributed), 'CODE_SUMMARY');
  for (const [count, rate] of [['done_first_pass', 'first_pass_rate'], ['reworked', 'rework_rate'],
    ['failed_without_rework', 'failed_without_rework_rate'], ['stopped', 'stopped_rate']]) {
    check(natural(actual[count]) && actual[count] <= n && actual[rate] === (n ? actual[count] / n : null), 'CODE_SUMMARY');
  }
}
function bucket(rows, splitKind) {
  const total = { ...empty(), unresolved_runs: 0 }, groups = new Map();
  for (const { project, r } of rows) {
    const dim = { project, provider: r.Provider, family: r.Family, model: r.Model };
    if (splitKind) dim.kind = r.Kind;
    const key = JSON.stringify(dim);
    if (!groups.has(key)) groups.set(key, { ...dim, ...empty(), unresolved_runs: 0 });
    accumulate(total, r); accumulate(groups.get(key), r);
  }
  const order = (a, b) => {
    for (const k of ['project', 'kind', 'provider', 'family', 'model']) {
      if (a[k] !== b[k]) return a[k] < b[k] ? -1 : 1;
    }
    return 0;
  };
  return { ...total, groups: [...groups.values()].sort(order) };
}
function scorecard(card, rows, window, project, at) {
  const from = window === 'all' ? 0 : at - windows.get(window);
  check(card.window === window && card.project === project && card.at_ms === at && card.from_ms === from, 'SCORECARD_CUT');
  const scope = rows.filter(x => (!project || x.project === project) && x.r.End <= at);
  const selected = scope.filter(x => x.r.End >= from);
  const code = selected.filter(x => !x.track), track = selected.filter(x => x.track);
  const points = new Map();
  for (const { r } of selected) {
    const date = new Date(r.End);
    const step = window === '24h' ? day / 24 : day;
    const stamp = window === 'all' ? Date.UTC(date.getUTCFullYear(), date.getUTCMonth(), 1) : r.End - r.End % step;
    if (!points.has(stamp)) points.set(stamp, { at_ms: stamp, ...empty() });
    accumulate(points.get(stamp), r);
  }
  const fin = { code: bucket(code, false), track: bucket(track, true), combined: bucket(selected, false),
    series: [...points.values()].sort((a, b) => a.at_ms - b.at_ms) };
  check(equal(fin, card.finops), 'FINOPS_MISMATCH');
  codeSummary(card.summary, fin.code);
  for (const w of ['24h', '7d']) {
    const summary = empty();
    for (const x of scope) if (!x.track && x.r.End >= at - windows.get(w)) accumulate(summary, x.r);
    codeSummary(card[`summary_${w}`], summary);
  }
  const roles = ['worker', 'critic', 'spec_critic', 'arbiter'];
  const model = x => JSON.stringify([x.provider, x.family, x.model]);
  const models = index(card.models, model, 'ROLE_MISMATCH');
  const totals = new Map();
  for (const { r } of code) {
    if (!roles.includes(r.Role) || !r.Provider && !r.Model) continue;
    const key = JSON.stringify([r.Provider, r.Family, r.Model]);
    check(models.has(key), 'ROLE_MISMATCH');
    if (!totals.has(key)) totals.set(key, Object.fromEntries(roles.map(k => [k, empty()])));
    accumulate(totals.get(key)[r.Role], r);
  }
  for (const [key, row] of models) for (const role of roles) telemetry(row[role], totals.get(key)?.[role] ?? empty(), 'ROLE_MISMATCH');
}

function audit(d, fleet) {
  const rows = bookRows(d, fleet);
  intake(d, rows);
  tracking(d, rows, fleet);
  measurements(d, rows, fleet);
  for (const w of windows.keys()) {
    const cli = d[`cli-${w}`], api = d[`api-${w}`];
    check(positive(cli.at_ms) && cli.at_ms >= d.after.At && cli.at_ms - d.after.At < 300_000 && api.as_of_ms === cli.at_ms &&
      Object.hasOwn(api, 'quota_series') && !Object.hasOwn(cli, 'quota_series'), 'SCORECARD_CUT');
    scorecard(cli, rows, w, undefined, cli.at_ms);
    check(Object.keys(cli).every(k => equal(cli[k], api[k])) && !Object.hasOwn(api, 'project'), 'CLI_API_MISMATCH');
  }
  // The code-only control was captured before the tracking exercise. It must
  // retain identical all-time quality, attribution and telemetry afterwards.
  const control = d['api-code'], all = d['api-all'];
  check(control.window === 'all' && !Object.hasOwn(control, 'project') && control.at_ms === d.before.At &&
    control.as_of_ms === d.before.At && equal(control.summary, all.summary) && equal(control.models, all.models) &&
    equal(control.finops.code, all.finops.code), 'CODE_QUALITY_DELTA');
  for (const p of fleet) {
    const api = d[`api-all-${p}`], at = d['cli-all'].at_ms;
    check(api.as_of_ms === at && Object.hasOwn(api, 'quota_series'), 'SCORECARD_CUT');
    scorecard(api, rows, 'all', p, at);
  }
  return { ok: true, projects: fleet.size, adapters: versions.size, code_runs: rows.filter(x => !x.track).length,
    track_runs: rows.filter(x => x.track).length };
}

// The sole entry point, also for in-process checks. No unsigned object API.
export function runAudit(args) {
  try {
    const { values, tokens } = parseArgs({ args, options: { evidence: { type: 'string' }, 'witness-key': { type: 'string' } }, tokens: true });
    check(tokens.length === 2 && values.evidence && values['witness-key'], 'ARGUMENTS_INVALID');
    const projects = json(readFileSync(new URL('./fleet-prod.json', import.meta.url))).projects;
    const fleet = new Set(index(projects, p => p.project, 'FLEET_INVALID').keys());
    check(fleet.size === 10 && [...fleet].every(p => /^[a-z0-9-]+$/.test(p)), 'FLEET_INVALID');
    const d = evidence(resolve(values.evidence), resolve(values['witness-key']), fleet);
    return { status: 0, result: audit(d, fleet) };
  } catch (err) {
    // No exception text, samples, payloads, paths or IDs, even on parser errors.
    return { status: err instanceof Red ? 1 : 2, result: { ok: false, error: err instanceof Red ? err.message : 'INPUT_INVALID' } };
  }
}

if (import.meta.main ?? (process.argv[1] && realpathSync(process.argv[1]) === fileURLToPath(import.meta.url))) {
  const { status, result } = runAudit(process.argv.slice(2));
  console.log(JSON.stringify(result));
  process.exitCode = status;
}
