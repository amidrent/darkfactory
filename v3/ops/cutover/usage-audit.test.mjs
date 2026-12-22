import { test } from 'node:test';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { createHash, generateKeyPairSync, sign } from 'node:crypto';
import { chmodSync, linkSync, mkdirSync, mkdtempSync, readFileSync, renameSync, rmSync, symlinkSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { basename, dirname, join } from 'node:path';
import { runAudit } from './usage-audit.mjs';

// No captured logs or reusable credentials. A transient test-only witness lets
// each negative case exercise the comparator *after* successful authentication.
const { publicKey, privateKey } = generateKeyPairSync('ed25519');
const here = import.meta.dirname;
const ids = JSON.parse(readFileSync(join(here, 'fleet-prod.json'))).projects.map(p => p.project);
const project = ids[0], day = 86_400_000, at = Date.UTC(2026, 4, 1, 0, 0, 10);
const sha = data => createHash('sha256').update(data).digest('hex');
const opaque = i => i.toString(16).padStart(32, '0');
const wire = obj => JSON.stringify(obj) + '\n';
const marker = 'PRIVATE_SENTINEL';
const seat = { Provider: 'codex', Family: 'openai', Model: 'gpt-6.3-astra' };
const unknown = { TokensKnown: false, CacheKnown: false, CostKnown: false, ChargeKnown: false,
  TokensIn: null, TokensOut: null, CachedTokens: null, CostMicro: null, ChargeMicro: null };
const roles = ['worker', 'critic', 'spec_critic', 'arbiter'];

// Independent table-style reference, not functions imported from the gate.
function totals(rows) {
  const sum = name => {
    const values = rows.map(x => x[name]).filter(v => v !== null);
    return values.length ? values.reduce((a, b) => a + b) : null;
  };
  const count = name => rows.filter(x => x[name] !== null).length;
  return { total_runs: rows.length, known_token_runs: count('TokensIn'), known_cache_runs: count('CachedTokens'),
    known_cost_runs: count('CostMicro'), known_charge_runs: count('ChargeMicro'), tokens_in: sum('TokensIn'),
    tokens_out: sum('TokensOut'), cached_tokens: sum('CachedTokens'), cost_micro: sum('CostMicro'), charge_micro: sum('ChargeMicro') };
}
function summary(rows) {
  return { ...totals(rows), accepted_in_book: 0, intermediate_workers_done: 0, published: 0, attributed_terminal: 0,
    unattributed: 0, done_first_pass: 0, reworked: 0, failed_without_rework: 0, stopped: 0,
    first_pass_rate: null, rework_rate: null, failed_without_rework_rate: null, stopped_rate: null };
}
function group(rows, split = false) {
  const key = r => [r.Project ?? project, split ? r.Kind : '', r.Provider, r.Family, r.Model].join('|');
  const grouped = Object.groupBy(rows, key);
  const stats = list => ({ ...totals(list), unresolved_runs: list.filter(x => x.Status === 'unknown').length });
  const groups = Object.keys(grouped).sort().map(id => {
    const [project, kind, provider, family, model] = id.split('|');
    return { project, ...(kind && { kind }), provider, family, model, ...stats(grouped[id]) };
  });
  return { ...stats(rows), groups };
}
function score(d, window, scope) {
  const from = { '24h': at - day, '7d': at - 7 * day, '30d': at - 30 * day, all: 0 }[window];
  const history = scope && scope !== project ? [] : Object.values(d.after.Runs);
  const code = history.filter(r => r.End >= from);
  const track = Object.values(d.after.TrackRuns).filter(r => (!scope || r.Project === scope) && r.End >= from);
  const combined = code.concat(track);
  const keys = Object.groupBy(combined, r => new Date(r.End).toISOString().slice(0, { '24h': 13, '7d': 10, '30d': 10, all: 7 }[window]));
  const series = Object.keys(keys).sort().map(k => ({ at_ms: Date.parse(k + (window === '24h' ? ':00Z' : '')), ...totals(keys[k]) }));
  const modelRows = code.filter(r => roles.includes(r.Role) && (r.Provider || r.Model));
  const groupedModels = Object.groupBy(modelRows, r => JSON.stringify([r.Provider, r.Family, r.Model]));
  const models = Object.keys(groupedModels).sort().map(key => {
    const [provider, family, model] = JSON.parse(key), rows = groupedModels[key];
    return { provider, family, model,
      ...Object.fromEntries(roles.map(role => [role, totals(rows.filter(r => r.Role === role))])) };
  });
  return { window, at_ms: at, from_ms: from, ...(scope && { project: scope }), summary: summary(code), models,
    summary_24h: summary(history.filter(r => r.End >= at - day)), summary_7d: summary(history.filter(r => r.End >= at - 7 * day)),
    finops: { code: group(code), track: group(track, true), combined: group(combined), series } };
}
function projections(d) {
  d.status.runs = Object.values(d.after.Runs).filter(x => x.End >= at - day).map(r => ({
    id: r.ID, task: r.Task, role: r.Role, provider: r.Provider, family: r.Family, status: r.Status,
    tokens_known: !!r.TokensKnown, cache_known: !!r.CacheKnown, cost_known: !!r.CostKnown, charge_known: !!r.ChargeKnown,
    tokens_in: r.TokensIn, tokens_out: r.TokensOut, cached_tokens: r.CachedTokens, cost_micro: r.CostMicro, charge_micro: r.ChargeMicro,
  }));
  const api = card => ({ ...structuredClone(card), as_of_ms: at, quota_series: null, stale: true });
  for (const w of ['24h', '7d', '30d', 'all']) {
    d[`cli-${w}`] = score(d, w);
    d[`api-${w}`] = api(d[`cli-${w}`]);
  }
  for (const p of ids) d[`api-all-${p}`] = api(score(d, 'all', p));
  d['api-code'] = { ...api(score({ after: { ...d.before, TrackRuns: {} } }, 'all')), at_ms: d.before.At, as_of_ms: d.before.At };
}

function fixture() {
  const gate = { id_ref: 'work', stage3_required: true, fast_track: false, require_spec_review: true, review_mode: 'dual',
    role: 'worker', security_audit: false, urgent_incident: false, simplify: false };
  const common = { project, plan_id: 'plan-a', profile: 'research' };
  const paths = ['pkg/unit.go'];
  const plan = { ...common, spec_path: 'docs/spec.md', simplify: false, tickets: [{ id_ref: 'work', review_mode: 'dual', allowed_paths: paths }] };
  const draft = { ...common, valid: true, idempotent: false, stage3_required: true, gates: [gate], fast_track: false, simplify: false };
  const binding = { spec_review_id: 'SR1', manifest_sha256: sha('manifest'), digest: sha(JSON.stringify({
    fast_track_reason: '', manifest_sha256: sha('manifest'), request_id: '', spec_review_id: 'SR1', urgent_decision_id: '' })) };
  const enqueue = { ...common, ...binding, request_id: 'R1', fast_track: false, idempotent: false,
    tasks: [{ ...gate, task_id: 'T1', allowed_paths: paths, status: 'queued' }] };
  const Projects = Object.fromEntries(ids.map(ID => [ID, { ID, Push: false }]));
  const historic = { ...seat, ...unknown, Task: 'T0', Role: 'worker', Status: 'ok', Reserved: 0, Error: marker };
  const legacy = { ...historic, ID: 'old', Start: at - 31 * day, End: at - 30 * day };
  for (const k of ['TokensKnown', 'CacheKnown', 'CostKnown', 'ChargeKnown']) delete legacy[k];
  const zero = { ...historic, ID: 'zero', Start: at - 2 * day, End: at - day, CostKnown: true, CostMicro: 0 };
  const baseline = { Projects, At: at - 20000, Demo: false, Runs: { old: legacy, zero },
    Tasks: { T0: { ID: 'T0', Request: 'R0', Project: project } }, Proofs: { P0: { ID: 'P0', Task: 'T0', SHA: 'a'.repeat(40) } } };
  const before = structuredClone(baseline);
  before.At = at - 9000;
  before.SpecReviews = { SR1: { ID: 'SR1', Project: project, CaseID: 'case', Round: 1, Profile: plan.profile,
    RunID: 'panel', Members: [{ RunID: 'panel' }], Status: 'pass', OpenFindings: 0, SpecPath: plan.spec_path,
    SpecSHA256: sha('spec'), LogSHA256: sha('log'), PlanPath: 'plan.json', PlanSHA256: sha(wire(plan)),
    ManifestSHA256: binding.manifest_sha256, At: at - 17000 } };
  before.Requests = { R1: { ID: 'R1', Project: project, Profile: plan.profile } };
  before.Tasks.T1 = { ID: 'T1', Project: project, Request: 'R1', Profile: plan.profile, SpecReviewID: 'SR1', ReviewMode: 'dual',
    Stage3Required: true, RequireSpecReview: true, AllowedPaths: paths, Role: 'worker', PlanPath: 'plan.json', SpecPath: plan.spec_path };
  const base = { ...seat, ...unknown, Task: 'T1', Attempt: 1, Status: 'ok', Reserved: 0, TokensKnown: true };
  const panel = { ...base, ID: 'panel', Task: '', Provider: 'agy', Family: 'google', Model: 'gemini-4-neon', Role: 'spec_review',
    TokensIn: 12, TokensOut: 7, Start: at - 19000, End: at - 18000, ManifestSHA256: binding.manifest_sha256 };
  const worker = { ...base, ID: 'work', Role: 'worker', Start: at - 16000, End: at - 14000, TokensIn: 10, TokensOut: 2,
    CacheKnown: true, CachedTokens: 4, CostKnown: true, CostMicro: 7, ChargeKnown: true, ChargeMicro: 0 };
  const critic = { ...base, ID: 'review', Role: 'critic', Start: at - 13000, End: at - 10000, Status: 'timeout',
    TokensIn: 20, TokensOut: 3, CacheKnown: true, CachedTokens: 5, ChargeKnown: true, ChargeMicro: 0 };
  // Same seat, different actual backends. Only the persistent Pi alias is priced.
  Object.assign(before.Runs, { panel, work: worker, review: critic });
  const after = { ...structuredClone(before), At: at - 1000, TrackRuns: {} };
  const registry = { registry: [], wrapper: [] };
  for (let i = 0; i < 11; i++) {
    const model = i < 2;
    const r = { ID: opaque(i + 1), Project: ids[Math.max(0, i - 1)], Kind: model ? 'research' : 'benchmark',
      Provider: model ? 'opencode' : 'none', Family: model ? 'openai' : 'none', Model: model ? seat.Model : 'none',
      Start: at - 8000 + i * 100, End: at - 7960 + i * 100, DurationMS: 39, ...unknown,
      Status: 'ok', Exit: model ? null : 0, SummaryCode: 'completed' };
    if (model) Object.assign(r, { TokensKnown: true, TokensIn: 16, TokensOut: 10, CacheKnown: true, CachedTokens: 4,
      CostKnown: true, CostMicro: i ? 0 : 3, ChargeKnown: true, ChargeMicro: i ? 0 : 3 });
    if (i === 1) Object.assign(r, { ParentID: opaque(1), Status: 'unknown', SummaryCode: 'turn_unconfirmed' });
    after.TrackRuns[r.ID] = r;
    const start = { id: r.ID, project: r.Project, provider: r.Provider, family: r.Family, model: r.Model,
      start_ms: r.Start, kind: r.Kind, ...(r.ParentID && { parent_id: r.ParentID }) };
    const finish = { id: r.ID, project: r.Project, end_ms: r.End, duration_ms: r.DurationMS, status: r.Status, exit: r.Exit, summary_code: r.SummaryCode };
    registry[model ? 'registry' : 'wrapper'].push({ start, finish, start_ack: 'running', finish_ack: i === 3 ? 'pending' : r.Status,
      ...(!i && { settlement: 'settled_ok' }) });
  }
  const head = sha('head');
  const pair = seq => Array.from({ length: 2 }, () => ({ seq, head: sha(String(seq)) }));
  const d = { baseline, before, after, registry, draft, plan, validate: { ...structuredClone(draft), ...binding }, enqueue,
    'intake-heads': { draft: pair(20), validate: pair(25), replay: pair(28) },
    replay: { ...structuredClone(enqueue), idempotent: true },
    verify: { head_sha256: head, state_sha256: sha('state'), seq: 91, ok: true, proofs: 1, green_proofs: 1 },
    status: { head, seq: 91, at_ms: at - 1500, projects: ids.map(id => ({ id })), proofs: [{ id: 'P0', task: 'T0', sha: 'a'.repeat(40), accepted: true }],
      track_counts: { total: 11, running: 0, ok: 10, unknown: 1, failed: 0, cancelled: 0, infra_failed: 0 } },
    'track-audit': { ok: true, projects: 10, producers: { registry: 2, wrapper: 9, continuations: 1, recovered: 1 },
      starts: 11, terminals: 11, active: 0, book_starts: 11, book_terminals: 11, code_runs: 5, issues: {}, samples: {},
      queue: { pending: 0, gaps: 0, oldest_age_ms: 0, reserved: 0, circuits: 0 } },
    policy: { projects: ids.map(project => ({ project, scope_mode: 'strict', cap_micro: 12, seats: [
      { provider: 'agy', family: 'google', model: panel.Model, billing_mode: 'subscription', bound_micro: 0 },
      { provider: 'codex', family: 'openai', model: seat.Model, billing_mode: 'subscription', bound_micro: 0 },
      { provider: 'opencode', family: 'openai', model: seat.Model, billing_mode: 'metered', bound_micro: 4 },
    ] })), tariffs: [{
      version: 't1', provider: 'openai', model: seat.Model + '-persistent', currency: 'USD', billing_mode: 'subscription', effective_from_ms: 1,
      rates: { uncached_input: { num: 2, den: 4 }, cache_read: { num: 1, den: 4 }, cache_write: { num: 1, den: 1 }, output: { num: 1, den: 1 } },
    }] }, admissions: [], native: [], usage: [] };
  function measured(r, backend, version, native_provider, transport, samples, tokens, cost = { source: 'unknown' }) {
    const scope = { run_id: r.ID, attempt: 1, backend, model: backend === 'pi' ? r.Model + '-persistent' : r.Model,
      session_sha256: sha('s' + r.ID), launch_nonce_sha256: sha('n' + r.ID),
      start_offset: 0, start_ms: r.Start, end_ms: r.End };
    const metered = transport === 'track';
    d.admissions.push({ scope, provider: r.Provider, family: r.Family, model: r.Model, project, native_provider, version, transport,
      billing_mode: metered ? 'metered' : 'subscription', bound_micro: metered ? 4 : 0, reserved_micro: metered ? 4 : 0, charge_micro: r.ChargeMicro ?? 0 });
    d.native.push({ scope: structuredClone(scope), version, provider: native_provider,
      records: samples.map((sample, i) => ({ id_sha256: sha(r.ID + i), at_ms: r.Start + i + 1, ...sample })) });
    const charge = metered ? { known: true, ...(r.ChargeMicro && { micro: r.ChargeMicro }) } : {};
    d.usage.push({ scope: structuredClone(scope), receipt_sha256: sha(r.ID), id_sha256: sha('record-' + r.ID),
      accounting: { tokens: { tokens_known: true, ...tokens }, cost, charge } });
  }
  measured(panel, 'agy', '1.6.1', 'google', 'panel', [{ usage: { promptTokenCount: 12, candidatesTokenCount: 4, thoughtsTokenCount: 3 } }],
    { tokens_in: 12, tokens_out: 7 });
  const pi = { usage: { input: 2, output: 1, cacheRead: 2, cacheWrite: 1 } };
  measured(worker, 'pi', '3', 'openai', 'interactive', [pi, pi], { tokens_in: 10, tokens_out: 2, cache_known: true, cached_tokens: 4, cache_write_tokens: 2 },
    { known: true, micro: 7, source: 'tariff', rate_version: 't1', tariff_digest: '0d168cf9ea5b3ba1ffc31e418ffef67de3c0f0156fe7fe40c755c873ce473f70' });
  const snap = (input_tokens, output_tokens, cached_input_tokens) => ({ input_tokens, output_tokens, cached_input_tokens });
  measured(critic, 'codex', '0.178.0', 'openai', 'interactive', [{ usage: {
    before: snap(50, 10, 20), snapshots: [snap(60, 12, 23), snap(60, 12, 23), snap(70, 13, 25)] } }],
    { tokens_in: 20, tokens_out: 3, cache_known: true, cached_tokens: 5 });
  for (const i of [1, 2]) {
    const sample = { usage: { input: 5, output: 3, reasoning: 2, cache: { read: 2, write: 1 } }, billed_usd: i === 1 ? '0.00000125' : '0' };
    measured(after.TrackRuns[opaque(i)], 'opencode', '2.6.3', 'openai', 'track', [sample, sample],
      { tokens_in: 16, tokens_out: 10, cache_known: true, cached_tokens: 4, cache_write_tokens: 2 }, { known: true, source: 'provider',
        ...(i === 1 && { micro: 3, exact_micro_num: '5', exact_micro_den: '2' }) });
  }
  projections(d);
  return d;
}

function bundle(t, change = () => {}, rewrite = (_, raw) => raw) {
  const scratch = mkdtempSync(join(tmpdir(), 'finops-test-'));
  t.after(() => rmSync(scratch, { force: true, recursive: true }));
  const dir = join(scratch, marker), key = join(scratch, 'public.pem');
  mkdirSync(dir, { mode: 0o700 });
  const write = (path, bytes) => writeFileSync(path, bytes, { mode: 0o600 });
  write(key, publicKey.export({ type: 'spki', format: 'pem' }));
  const d = JSON.parse(JSON.stringify(fixture()));
  change(d);
  const manifest = { version: 1, mode: 'live', head_sha256: d.verify.head_sha256, files: {} };
  for (const [k, value] of Object.entries(d)) {
    const bytes = rewrite(k, wire(value));
    manifest.files[k + '.json'] = sha(bytes);
    write(join(dir, k + '.json'), bytes);
  }
  function seal() {
    write(join(dir, 'manifest.json'), wire(manifest));
    write(join(dir, 'manifest.sig'), sign(null, Buffer.from(wire(manifest)), privateKey));
  }
  seal();
  const args = ['--evidence', dir, '--witness-key', key];
  function run(error, argv = args) {
    const { status, result } = runAudit(argv);
    if (error) {
      assert.deepEqual(result, { ok: false, error });
      assert.ok(status === 1 || status === 2);
    } else {
      assert.deepEqual(result, { ok: true, projects: 10, adapters: 4, code_runs: 5, track_runs: 11 });
      assert.equal(status, 0);
    }
    return { status, result };
  }
  function cli(error, argv = args) {
    const expected = run(error, argv);
    const child = spawnSync(process.execPath, [join(here, 'usage-audit.mjs'), ...argv], { encoding: 'utf8', timeout: 10000 });
    assert.equal(child.stderr, '');
    assert.ok(!child.stdout.includes(marker));
    assert.equal(child.stdout, wire(expected.result));
    assert.equal(child.status, expected.status);
    return child.stdout;
  }
  return { run, cli, dir, key, manifest, seal, write };
}

test('same signed cut: real wire shapes, legacy nulls, measured zero, partial coverage, four time windows and ten projects', t => {
  const { cli } = bundle(t);
  assert.equal(cli(), cli());
});

test('exact native redelivery is idempotent; order of independent input sets does not matter', t => {
  bundle(t, d => {
    d.native[1].records.push(structuredClone(d.native[1].records[0]));
    d.native.reverse(); d.usage.reverse(); d.registry.wrapper.reverse(); d.admissions.reverse();
  }).run();
});

test('AGY Messages: exclusive input, no extra reasoning, measured cache zero', t => {
  bundle(t, d => {
    const model = 'claude-opus-5.5', family = 'anthropic';
    for (const doc of [d.native, d.admissions, d.usage]) doc[0].scope.model = 'claude-opus-5-5';
    for (const cut of [d.before, d.after]) Object.assign(cut.Runs.panel, { Model: model, Family: family, CacheKnown: true, CachedTokens: 0 });
    Object.assign(d.policy.projects[0].seats[0], { model, family });
    Object.assign(d.admissions[0], { model, family, native_provider: family });
    d.native[0].provider = family;
    d.native[0].records[0].usage = { input_tokens: 10, output_tokens: 7, cache_read_input_tokens: 0, cache_creation_input_tokens: 2 };
    Object.assign(d.usage[0].accounting.tokens, { cache_known: true, cache_write_tokens: 2 });
    projections(d);
  }).run();
});

function batch(d) {
  Object.assign(d.policy.projects[0].seats[1], { billing_mode: 'metered', bound_micro: 4 });
  for (const i of [1, 2]) {
    Object.assign(d.admissions[i], { billing_mode: 'metered', transport: 'batch', bound_micro: 4, reserved_micro: 4 });
    d.usage[i].accounting.charge = { known: true };
    d.usage[i].accounting.cost = { source: 'unknown' };
    for (const cut of [d.before, d.after]) {
      const run = cut.Runs[d.admissions[i].scope.run_id];
      Object.assign(run, { Reserved: 4, CostKnown: false, CostMicro: null });
    }
  }
  projections(d);
}

test('a successful measured zero releases its reservation before a later call', t => bundle(t, batch).run());
function payPanel(d) {
  for (const cut of [d.before, d.after]) Object.assign(cut.Runs.panel, { ChargeKnown: true, ChargeMicro: 4 });
  Object.assign(d.policy.projects[0].seats[0], { billing_mode: 'metered', bound_micro: 4 });
  Object.assign(d.admissions[0], { billing_mode: 'metered', bound_micro: 4, reserved_micro: 4, charge_micro: 4 });
  d.usage[0].accounting.charge = { known: true, micro: 4 };
  projections(d);
}
function secondRequestPanel(d) {
  payPanel(d);
  for (const cut of [d.before, d.after]) {
    cut.Runs.panel.Task = 'T2';
    cut.Tasks.T2 = { ID: 'T2', Project: project, Request: 'R2' };
    cut.Requests.R2 = { ID: 'R2', Project: project };
  }
  projections(d);
}
function killedTrackRun(d) {
  const id = opaque(2), run = d.after.TrackRuns[id];
  const admission = d.admissions.find(a => a.scope.run_id === id);
  const usage = d.usage.find(u => u.scope.run_id === id);
  const native = d.native.find(n => n.scope.run_id === id);
  Object.assign(run, unknown, { Status: 'cancelled', Exit: null, SummaryCode: 'abandoned' });
  Object.assign(admission, { charge_micro: admission.reserved_micro });
  Object.assign(usage, { accounting: { tokens: {}, cost: { source: 'unknown' }, charge: {} } });
  native.records = [];
  const entry = [...d.registry.registry, ...d.registry.wrapper].find(e => e.start.id === id);
  Object.assign(entry.finish, { status: 'cancelled', exit: null, summary_code: 'abandoned', duration_ms: run.DurationMS });
  entry.finish_ack = 'cancelled';
  Object.assign(d.status.track_counts, { unknown: d.status.track_counts.unknown - 1, cancelled: d.status.track_counts.cancelled + 1 });
  projections(d);
}
function priorRequest(d, status, projectId = project) {
  d.baseline.Requests = { R1: { ID: 'R1', Project: projectId, Status: status } };
  const digest = sha(JSON.stringify({ fast_track_reason: '', manifest_sha256: d.before.SpecReviews.SR1.ManifestSHA256,
    request_id: 'R1', spec_review_id: 'SR1', urgent_decision_id: '' }));
  d.validate.digest = d.enqueue.digest = d.replay.digest = digest;
}

const cases = [
  ['concurrent launches exceed the project cap', 'COST_CAP', d => {
    batch(d);
    d.policy.projects[0].cap_micro = 15;
    Object.assign(d.policy.projects[0].seats[1], { bound_micro: 8 });
    for (const i of [1, 2]) {
      Object.assign(d.admissions[i], { bound_micro: 8, reserved_micro: 8 });
      for (const cut of [d.before, d.after]) cut.Runs[d.admissions[i].scope.run_id].Reserved = 8;
    }
    for (const cut of [d.before, d.after]) cut.Runs.work.End = at - 12000;
    projections(d);
  }],
  ['failed call holds full bound on the next admission', 'COST_CAP', d => {
    batch(d);
    for (const cut of [d.before, d.after]) cut.Runs.work.Status = 'fail';
    projections(d);
  }],
  ['two Pi launches do not demonstrate native Codex', 'ADAPTER_COVERAGE', d => {
    for (const doc of [d.native, d.admissions, d.usage]) doc[2].scope.backend = 'pi';
    d.native[2].version = d.admissions[2].version = '3';
    d.native[2].records[0].usage = { input: 15, output: 3, cacheRead: 5, cacheWrite: 0 };
  }],
  ['historical measured zero cannot satisfy fresh cost evidence', 'COST_COVERAGE', d => {
    batch(d);
    for (const i of [3, 4]) {
      for (const rec of d.native[i].records) delete rec.billed_usd;
      d.usage[i].accounting.cost = { source: 'unknown' };
      Object.assign(d.after.TrackRuns[d.native[i].scope.run_id], { CostKnown: false, CostMicro: null });
    }
    projections(d);
  }],
  ['native aggregate exceeds the safe integer range', 'COUNTER_RANGE', d => { d.native[1].records[0].usage.input = Number.MAX_SAFE_INTEGER; }],
  ['mixed source must not hide the provider bill', 'COST_CAP', d => {
    const records = d.native[3].records;
    records[0].billed_usd = '0.000005'; delete records[1].billed_usd;
    d.usage[3].accounting.cost = { source: 'unknown' };
    Object.assign(d.after.TrackRuns[opaque(1)], { CostKnown: false, CostMicro: null });
  }],
  ['wrong verified Book head', 'HEAD_MISMATCH', d => { d.status.head = sha('other'); }],
  ['missing Green proof', 'HEAD_MISMATCH', d => { d.verify.green_proofs = 0; }],
  ['demo cut', 'FLEET_MISMATCH', d => { d.after.Demo = true; }],
  ['ten but wrong project IDs', 'FLEET_MISMATCH', d => { d.status.projects[2].id = 'elsewhere'; }],
  ['scope not strict', 'POLICY_INVALID', d => { d.policy.projects[3].scope_mode = 'warn'; }],
  ['baseline edited', 'BASELINE_CHANGED', d => { d.baseline.Runs.old.Error = 'changed'; }],
  ['extra code charge during tracking', 'TRACK_CODE_DELTA', d => { d.after.Runs.work.ChargeMicro++; }],
  ['tracking promoted to proof', 'TRACK_CODE_DELTA', d => { d.after.Proofs.X = {}; }],
  ['draft diverged', 'DRAFT_INVALID', d => { d.draft.profile = 'feature'; }],
  ['reviewed bytes changed', 'REVIEW_BINDING', d => { d.plan.tickets[0].allowed_paths.push('other'); }],
  ['latest review not passed', 'REVIEW_BINDING', d => {
    for (const b of [d.before, d.after]) b.SpecReviews.SR2 = { CaseID: 'case', Round: 2, Status: 'revise' };
  }],
  ['second enqueue was not a replay', 'ENQUEUE_REPLAY', d => { d.replay.idempotent = false; }],
  ['preflight digest drift', 'ENQUEUE_REPLAY', d => { d.validate.digest = sha('different'); }],
  ['missing code gate', 'GATE_MISMATCH', d => { for (const b of [d.before, d.after]) delete b.Tasks.T1.RequireSpecReview; }],
  ['unbound panel member', 'PANEL_MISSING', d => { for (const b of [d.before, d.after]) b.SpecReviews.SR1.Members.push({ RunID: 'lost' }); }],
  ['separate counts', 'TRACK_COUNTS', d => { d.status.track_counts.unknown--; }],
  ['status silently dropped timeout', 'STATUS_RUNS', d => { d.status.runs.pop(); }],
  ['status claims price for unknown', 'STATUS_USAGE', d => { d.status.runs.at(-1).cost_micro = 0; }],
  ['pending quarantine', 'TRACK_GATE_RED', d => { d['track-audit'].queue.gaps = 1; }],
  ['launch count alone is not coverage', 'LAUNCH_ID_MISMATCH', d => { d.registry.wrapper[1] = d.registry.wrapper[0]; }],
  ['wrong project on start', 'START_MISMATCH', d => { d.registry.wrapper[2].start.project = project; }],
  ['wrong launch on finish', 'FINISH_MISMATCH', d => { d.registry.wrapper[2].finish.id = opaque(99); }],
  ['exit synthesized as zero', 'FINISH_MISMATCH', d => { d.registry.registry[0].finish.exit = 0; }],
  ['not a trusted settlement', 'SETTLEMENT_MISSING', d => { delete d.registry.registry[0].settlement; }],
  ['continuation points to itself', 'CONTINUATION_GAP', d => {
    d.registry.registry[1].start.parent_id = d.after.TrackRuns[opaque(2)].ParentID = opaque(2);
  }],
  ['recovery count reported without evidence', 'RECOVERY_GAP', d => { d.registry.wrapper[1].finish_ack = 'ok'; }],
  ['all sets agree but one project not exercised', 'PROJECT_COVERAGE', d => {
    d.registry.wrapper[2].start.project = d.registry.wrapper[2].finish.project = d.after.TrackRuns[opaque(5)].Project = project;
  }],
  ['no native capability', 'RECEIPT_MISSING', d => { d.native.shift(); }],
  ['duplicate usage run', 'USAGE_INVALID', d => { d.usage.push(d.usage[2]); }],
  ['orphan normalized receipt', 'ORPHAN_RECEIPT', d => { d.usage.push({ scope: { run_id: 'extra' } }); }],
  ['receipt digest reused', 'RECEIPT_REUSE', d => { d.usage[3].receipt_sha256 = d.usage[2].receipt_sha256; }],
  ['record ID reused with different bytes', 'RECEIPT_REUSE', d => { d.usage[1].id_sha256 = d.usage[0].id_sha256; }],
  ['attempt drift', 'SCOPE_MISMATCH', d => { d.admissions[0].scope.attempt++; }],
  ['unreviewed version', 'SCOPE_MISMATCH', d => { d.admissions[1].version = 'latest'; }],
  ['native session substituted', 'NATIVE_MISSING', d => { d.native[2].scope.session_sha256 = sha('another'); }],
  ['overlapping scopes or reused start offset', 'SESSION_OVERLAP', d => {
    for (const x of [d.native, d.usage, d.admissions]) x[4].scope.session_sha256 = x[3].scope.session_sha256;
  }],
  ['conflicting duplicate completion', 'RECORD_CONFLICT', d => { d.native[1].records[1].id_sha256 = d.native[1].records[0].id_sha256; }],
  ['PI transcript field not allowed', 'NATIVE_SCHEMA', d => { d.native[1].records[0].usage.prompt = marker; }],
  ['missing Pi cache write is not zero', 'NATIVE_SCHEMA', d => { delete d.native[1].records[0].usage.cacheWrite; }],
  ['Codex cumulative reset', 'CODEX_DELTA', d => { d.native[2].records[0].usage.snapshots[1].input_tokens = 59; }],
  ['AGY thoughts not counted', 'RECEIPT_MISMATCH', d => { d.usage[0].accounting.tokens.tokens_out = 4; }],
  ['OpenCode reasoning counted twice', 'RECEIPT_MISMATCH', d => { d.native[3].records[0].usage.output = 5; }],
  ['charge for subscription placeholder', 'BILL_INVALID', d => { d.native[0].records[0].billed_usd = '0'; }],
  ['provider number not exact decimal', 'BILL_INVALID', d => { d.native[3].records[0].billed_usd = 0.00000125; }],
  ['rounding each request separately', 'RECEIPT_MISMATCH', d => { d.usage[3].accounting.cost.micro = 2; }],
  ['unsupported currency', 'TARIFF_INVALID', d => { d.policy.tariffs[0].currency = 'OTHER'; }],
  ['ambiguous tariff', 'TARIFF_AMBIGUOUS', d => { d.policy.tariffs.push({ ...d.policy.tariffs[0], version: 't2' }); }],
  ['rate missing for writes', 'TARIFF_DIMENSION', d => { delete d.policy.tariffs[0].rates.cache_write; }],
  ['expired tariff', 'RECEIPT_MISMATCH', d => { d.policy.tariffs[0].effective_to_ms = at - 16000; }],
  ['tariff digest changed', 'RECEIPT_MISMATCH', d => { d.usage[1].accounting.cost.tariff_digest = sha('other'); }],
  ['incremental amount unknown', 'COST_CAP', d => { d.admissions[3].charge_micro = null; }],
  ['provider billed more than charge', 'COST_CAP', d => { d.admissions[3].charge_micro--; }],
  ['allocation is not authorization', 'COST_CAP', d => { d.admissions[1].charge_micro = 7; }],
  ['prelaunch bound above cap', 'COST_CAP', d => { d.policy.projects[0].cap_micro = 3; }],
  ['metered binding claims zero', 'COST_CAP', d => { d.admissions[4].reserved_micro = 0; }],
  ['cap cannot be raised from a receipt', 'ROUTE_MISMATCH', d => { d.admissions[4].bound_micro++; }],
  ['unobserved backend', 'BACKEND_MISMATCH', d => { d.admissions[0].scope.backend = 'pi'; d.admissions[0].version = '3'; }],
  ['unverified flag mixed into admissions', 'SCOPE_MISMATCH', d => { d.admissions[4].synthetic = true; }],
  ['idempotent flag without unchanged head', 'INTAKE_MUTATION', d => { d['intake-heads'].replay[1].seq++; }],
  ['code-only throughput changed', 'CODE_QUALITY_DELTA', d => { d['api-code'].summary.done_first_pass = 1; }],
  ['injected proof ID with same count', 'PROOF_MISMATCH', d => { d.status.proofs[0].id = opaque(7); }],
  ['unapproved track receipt field', 'TRACK_INVALID', d => { d.after.TrackRuns[opaque(7)].PhaseDigests = marker; }],
  ['matching but impossible exit', 'SETTLEMENT_MISSING', d => {
    d.registry.registry[1].finish.exit = d.after.TrackRuns[opaque(2)].Exit = 0;
  }],
  ['charge flag missing on metered receipt', 'CHARGE_UNKNOWN', d => { d.usage[4].accounting.charge = {}; }],
  ['malformed cache presence', 'PRESENCE_INVALID', d => { d.after.TrackRuns[opaque(5)].CachedTokens = 0; }],
  ['cache included twice', 'CACHE_INVALID', d => { d.after.TrackRuns[opaque(2)].CachedTokens = 17; }],
  ['empty non-model launch given token fill', 'NON_MODEL_USAGE', d => {
    Object.assign(d.after.TrackRuns[opaque(7)], { TokensKnown: true, TokensIn: 0, TokensOut: 0 });
  }],
  ['Book and both projections agree on forged usage', 'BOOK_USAGE', d => {
    d.before.Runs.work.TokensIn = d.after.Runs.work.TokensIn = 14; projections(d);
  }],
  ['unknown costs filled in combined coverage', 'FINOPS_MISMATCH', d => { d['cli-7d'].finops.combined.known_cost_runs++; }],
  ['cached tokens added to inclusive input', 'FINOPS_MISMATCH', d => { d['cli-all'].finops.combined.tokens_in += 4; }],
  ['fabricated empty UTC bucket', 'FINOPS_MISMATCH', d => { d['cli-30d'].finops.series.push({ at_ms: at }); }],
  ['hourly boundary drift', 'FINOPS_MISMATCH', d => { d['cli-24h'].finops.series[0].at_ms++; }],
  ['wrong track kind', 'FINOPS_MISMATCH', d => { d['cli-all'].finops.track.groups[0].kind = 'other'; }],
  ['global instead of scoped denominator', 'FINOPS_MISMATCH', d => { d[`api-all-${ids[5]}`].finops = d['cli-all'].finops; }],
  ['null incorrectly shown as zero', 'FINOPS_MISMATCH', d => { d[`api-all-${ids[5]}`].finops.track.cost_micro = 0; }],
  ['track counted in code summary', 'CODE_SUMMARY', d => { d['cli-7d'].summary.total_runs++; }],
  ['empty code quality shown as a rate', 'CODE_SUMMARY', d => { d['cli-all'].summary.first_pass_rate = 0; }],
  ['track counted in code roles', 'ROLE_MISMATCH', d => { d['cli-24h'].models[0].worker.total_runs++; }],
  ['different API cut', 'SCORECARD_CUT', d => { d['api-all'].as_of_ms++; }],
  ['CLI and API disagree', 'CLI_API_MISMATCH', d => { d['api-7d'].finops.combined.charge_micro++; }],
  ['track duration mismatches elapsed time', 'TRACK_INVALID', d => { d.after.TrackRuns[opaque(7)].DurationMS = 5000; }],
  ['track duration above upper bound', 'TRACK_INVALID', d => { d.after.TrackRuns[opaque(7)].DurationMS = 366 * day + 1; }],
  ['track runs share the project cap', 'COST_CAP', d => { d.policy.projects[0].cap_micro = 6; }],
  ['panel paid run shares the project cap', 'COST_CAP', d => { payPanel(d); d.policy.projects[0].cap_micro = 8; }],
  ['multiple requests in one project share the cap', 'COST_CAP', d => { batch(d); secondRequestPanel(d); }],
  ['killed model run with zero native requests cannot synthesize zero usage', 'BOOK_USAGE', d => {
    killedTrackRun(d);
    Object.assign(d.after.TrackRuns[opaque(2)], { TokensKnown: true, TokensIn: 0, TokensOut: 0,
      CacheKnown: true, CachedTokens: 0, CostKnown: true, CostMicro: 0, ChargeKnown: true, ChargeMicro: 0 });
  }],
  ['active baseline request cannot be reused', 'ENQUEUE_REPLAY', d => priorRequest(d, 'active')],
  ['done baseline request cannot be reused', 'ENQUEUE_REPLAY', d => priorRequest(d, 'done')],
  ['baseline request from another project cannot be reused', 'ENQUEUE_REPLAY', d => priorRequest(d, 'intake', 'other-project')],
];
for (const [name, code, change] of cases) test(`red: ${name}`, t => bundle(t, change).run(code));
test('killed model run with zero completed native requests keeps unknown accounting and full-bound liability', t => {
  bundle(t, killedTrackRun).run();
});
test('existing baseline intake request reuses its prior ID in the enqueue digest', t => {
  bundle(t, d => priorRequest(d, 'intake')).run();
});
test('existing baseline waiting_spec_review request reuses its prior ID in the enqueue digest', t => {
  bundle(t, d => priorRequest(d, 'waiting_spec_review')).run();
});
test('cross-run AGY native completion ID replay across sessions is rejected', t => {
  bundle(t, d => {
    const recordID = d.native[0].records[0].id_sha256;
    for (const cut of [d.before, d.after]) Object.assign(cut.Runs.review, {
      Provider: 'agy', Family: 'google', Model: 'gemini-4-neon',
      TokensKnown: true, TokensIn: 12, TokensOut: 7, CacheKnown: false, CachedTokens: null,
      CostKnown: false, CostMicro: null, ChargeKnown: true, ChargeMicro: 0,
    });
    const admission = d.admissions[2];
    Object.assign(admission, { provider: 'agy', family: 'google', model: 'gemini-4-neon', native_provider: 'google',
      version: '1.6.1', transport: 'interactive', billing_mode: 'subscription',
      bound_micro: 0, reserved_micro: 0, charge_micro: 0 });
    Object.assign(admission.scope, { backend: 'agy', model: 'gemini-4-neon', session_sha256: sha('s-agy-review'),
      start_offset: 0, start_ms: at - 13000, end_ms: at - 10000 });
    const nativeDoc = d.native[2];
    nativeDoc.scope = structuredClone(admission.scope);
    nativeDoc.version = '1.6.1';
    nativeDoc.provider = 'google';
    nativeDoc.records = [{ id_sha256: recordID, at_ms: at - 12999, usage: structuredClone(d.native[0].records[0].usage) }];
    const usageDoc = d.usage[2];
    usageDoc.scope = structuredClone(admission.scope);
    usageDoc.accounting = { tokens: { tokens_known: true, tokens_in: 12, tokens_out: 7 }, cost: { source: 'unknown' }, charge: {} };
    projections(d);
  }).run('RECORD_CONFLICT');
});
test('cross-run native completion ID replay inside one session is rejected', t => {
  bundle(t, d => {
    const recordID = d.native[1].records[0].id_sha256;
    for (const cut of [d.before, d.after]) Object.assign(cut.Runs.review, {
      TokensKnown: true, TokensIn: 5, TokensOut: 1, CacheKnown: true, CachedTokens: 2,
      CostKnown: true, CostMicro: 4, ChargeKnown: true, ChargeMicro: 0,
    });
    const admission = d.admissions[2];
    Object.assign(admission, { provider: 'codex', family: 'openai', model: seat.Model, native_provider: 'openai',
      version: '3', transport: 'interactive', billing_mode: 'subscription',
      bound_micro: 0, reserved_micro: 0, charge_micro: 0 });
    Object.assign(admission.scope, { backend: 'pi', model: seat.Model + '-persistent', session_sha256: sha('swork'),
      start_offset: 1, start_ms: at - 13000, end_ms: at - 10000 });
    const nativeDoc = d.native[2];
    nativeDoc.scope = structuredClone(admission.scope);
    nativeDoc.version = '3';
    nativeDoc.provider = 'openai';
    nativeDoc.records = [{ id_sha256: recordID, at_ms: at - 12999,
      usage: { input: 2, output: 1, cacheRead: 2, cacheWrite: 1 } }];
    const usageDoc = d.usage[2];
    usageDoc.scope = structuredClone(admission.scope);
    usageDoc.accounting = {
      tokens: { tokens_known: true, tokens_in: 5, tokens_out: 1, cache_known: true, cached_tokens: 2, cache_write_tokens: 2 },
      cost: { known: true, micro: 4, source: 'tariff', rate_version: 't1',
        tariff_digest: '0d168cf9ea5b3ba1ffc31e418ffef67de3c0f0156fe7fe40c755c873ce473f70',
        exact_micro_num: '7', exact_micro_den: '2' },
      charge: {},
    };
    projections(d);
  }).run('RECORD_CONFLICT');
});

test('escaped duplicate keys fail even in a signed document', t => {
  bundle(t, undefined, (k, raw) => k === 'verify' ? raw.replace('"ok":true', '"o\\u006b":false,"ok":true') : raw).run('DUPLICATE_KEY');
});
test('do not accept a counter rounded into range by JSON.parse', t => {
  bundle(t, undefined, (k, raw) => k === 'native' ? raw.replace('"input":2', '"input":2.00000000000000001') : raw).run('COUNTER_RANGE');
});
test('no parser diagnostics or filenames in output', t => {
  const f = bundle(t, undefined, (k, raw) => k === 'status' ? `{"${marker}":` : raw);
  f.cli('INPUT_INVALID');
  f.cli('INPUT_INVALID', ['--evidence', f.dir, '--witness-key', f.key, '--' + marker]);
});
test('signature, exact inventory, no fixture mode, no key from the bundle itself', t => {
  const f = bundle(t);
  f.write(join(f.dir, 'manifest.sig'), Buffer.alloc(64)); f.run('WITNESS_INVALID');
  f.manifest.mode = 'fixture'; f.seal(); f.run('MANIFEST_INVALID');
  f.manifest.mode = 'live'; delete f.manifest.files['native.json']; f.seal(); f.run('MANIFEST_INVALID');
  f.run('WITNESS_INVALID', ['--evidence', f.dir, '--witness-key', join(f.dir, 'public.pem')]);
});
test('reject non-private or symlinked witness key and symlinked evidence root', t => {
  const f = bundle(t), keyDir = dirname(f.key);
  chmodSync(f.key, 0o644); f.run('UNSAFE_INPUT'); chmodSync(f.key, 0o600);
  chmodSync(keyDir, 0o755); f.run('UNSAFE_INPUT'); chmodSync(keyDir, 0o700);
  const keyLink = join(keyDir, 'public.key.link');
  symlinkSync(f.key, keyLink); f.run('UNSAFE_INPUT', ['--evidence', f.dir, '--witness-key', keyLink]); rmSync(keyLink);
  const dirLink = join(keyDir, 'keydir-link');
  symlinkSync(keyDir, dirLink);
  f.run('UNSAFE_INPUT', ['--evidence', f.dir, '--witness-key', join(dirLink, basename(f.key))]);
  rmSync(dirLink);
  const evLink = join(dirname(f.dir), 'evidence-link');
  symlinkSync(f.dir, evLink);
  f.run('UNSAFE_INPUT', ['--evidence', evLink, '--witness-key', f.key]);
  rmSync(evLink);
});
test('tampering after signing and missing files cannot fall back to Book values', t => {
  const f = bundle(t), file = join(f.dir, 'usage.json');
  f.write(file, '{}'); f.cli('EVIDENCE_CHANGED');
  renameSync(file, file + '.moved'); f.run('INPUT_INVALID');
});
test('reject non-private directory, readable files, links and oversized files', t => {
  const f = bundle(t), file = join(f.dir, 'plan.json');
  chmodSync(f.dir, 0o755); f.run('UNSAFE_INPUT'); chmodSync(f.dir, 0o700);
  chmodSync(file, 0o644); f.run('UNSAFE_INPUT'); chmodSync(file, 0o600);
  linkSync(file, file + '.link'); f.run('UNSAFE_INPUT');
  renameSync(file, file + '.moved'); symlinkSync(file + '.moved', file); f.run('UNSAFE_INPUT');
  rmSync(file); renameSync(file + '.moved', file); rmSync(file + '.link');
  chmodSync(file, 0o600);
  f.write(join(f.dir, 'manifest.json'), Buffer.alloc(65537)); f.run('UNSAFE_INPUT');
});
