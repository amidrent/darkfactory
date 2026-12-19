// Deterministic unit tests for the versioned Herdr ops helpers (WAVE2-6).
// No wall-clock dependence: every parser call pins nowMs explicitly. Deploy
// tests run inside fresh mkdtemp sandboxes; the only wall-clock-derived
// value (deployedAt) is asserted by shape, never by exact value.

import assert from 'node:assert/strict';
import { execFile, spawn, spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { mkdir, mkdtemp, readFile, readdir, realpath, rm, stat, symlink, truncate, utimes, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { registerHooks } from 'node:module';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import test from 'node:test';
import { promisify } from 'node:util';

import {
  mapSlotsToSessions,
  normalizeCwd,
  parseAgyQuotaResponse,
  parseOpenCodeQuotaResponse,
} from './telemetry-parsers.mjs';
import { MANIFEST_NAME, applyDeploy, main as deployMain, planAppDeploy, planDeploy } from './deploy-herdr.mjs';
import {
  collectPiGeminiUltra, MAX_CLOCK_SKEW_MS, PILOT_END_MS, PILOT_MODELS, RATE_LIMIT_WINDOW_MS,
} from './pi-gemini-ultra-telemetry.mjs';

const HERE = dirname(fileURLToPath(import.meta.url));
const NOW = Date.parse('2026-11-26T20:00:00.000Z');
const HAS_PYTHON3 = spawnSync('python3', ['--version'], { stdio: 'ignore' }).status === 0;

const modRoot = new URL('./app/mods/', import.meta.url).href;
const nativeHooks = registerHooks({
  resolve(id, context, next) {
    if (['herdr', 'gpui-base', 'gpui-kit'].includes(id) && context.parentURL?.startsWith(modRoot)) {
      return { url: new URL('./test-fixtures/workspace-host.mjs', import.meta.url).href, shortCircuit: true };
    }
    return next(id, context);
  },
});
const { default: FactoryMap } = await import('./app/mods/factory-map/main.js').finally(() => nativeHooks.deregister());

function sha256Hex(buffer) {
  return createHash('sha256').update(buffer).digest('hex');
}

const execFileAsync = promisify(execFile);

async function runFile(command, args, options = {}) {
  try {
    const result = await execFileAsync(command, args, options);
    return { code: 0, stdout: result.stdout ?? '', stderr: result.stderr ?? '' };
  } catch (error) {
    return {
      code: typeof error.code === 'number' ? error.code : 1,
      stdout: error.stdout ?? '',
      stderr: error.stderr ?? '',
    };
  }
}

// --- standalone Pi worker telemetry (synthetic home only) ---------------------

const PI_NOW = Date.UTC(2026, 11, 18, 12);
const piRow = (timestamp, message = {}) => ({
  type: 'message', timestamp,
  message: { role: 'assistant', provider: 'google-ai-ultra', model: 'gemini-4-neon', ...message },
});

async function piFixture(t) {
  const home = await mkdtemp(join(tmpdir(), 'herdr-pi-'));
  t.after(() => rm(home, { recursive: true, force: true }));
  const authPath = join(home, '.pi', 'agent', 'auth.json');
  const sessionsDir = join(dirname(authPath), 'sessions');
  const slug = join(sessionsDir, 'workspace');
  await mkdir(slug, { recursive: true });
  const collect = (extra = {}) => collectPiGeminiUltra({ authPath, sessionsDir, nowMs: PI_NOW, ...extra });
  const log = (rows, name = 'one.jsonl') => writeFile(join(slug, name), rows.map(row => JSON.stringify(row)).join('\n') + '\n');
  return { home, authPath, sessionsDir, slug, collect, log };
}

test('Pi Gemini Ultra returns only OAuth metadata and observed counters, including through the standalone CLI', async (t) => {
  const { home, authPath, collect, log } = await piFixture(t);
  const disconnected = { status: 'disconnected', hasRefresh: false, expiresAtMs: null };
  assert.deepEqual((await collect()).oauth, disconnected);
  for (const entry of [null, false, [], 'not an entry']) {
    await writeFile(authPath, JSON.stringify({ 'google-ai-ultra': entry }));
    assert.deepEqual((await collect()).oauth, disconnected);
  }
  const auth = (entry) => writeFile(authPath, JSON.stringify({
    other: { access: 'private-fixture-other' }, 'google-ai-ultra': entry,
  }));
  await auth({ access: 'private-fixture-access', refresh: 'private-fixture-refresh', expires: PI_NOW });
  assert.deepEqual((await collect()).oauth, { status: 'expired', hasRefresh: true, expiresAtMs: PI_NOW });
  await auth({ access: '', expires: PI_NOW + 1 });
  assert.deepEqual((await collect()).oauth, { status: 'expired', hasRefresh: false, expiresAtMs: PI_NOW + 1 });
  await auth({ access: 'private-fixture-access', expires: 'invalid' });
  assert.deepEqual((await collect()).oauth, { status: 'expired', hasRefresh: false, expiresAtMs: null });
  await auth({
    access: 'private-fixture-access', refresh: 'private-fixture-refresh', expires: Number.MAX_SAFE_INTEGER,
    dpopKey: 'private-fixture-key', nonce: 'private-fixture-nonce',
  });
  const sample = await collect();
  assert.deepEqual(sample.oauth, { status: 'connected', hasRefresh: true, expiresAtMs: Number.MAX_SAFE_INTEGER });
  assert.equal(sample.daysLeft, 22);
  assert.equal(sample.pilotEndIso, '2027-01-09T00:00:00Z');
  assert.equal(sample.observedStartIso, null);
  assert.equal(sample.collectedAtMs, PI_NOW);
  assert.deepEqual(Object.keys(sample.today.byModel), PILOT_MODELS);
  assert.deepEqual(sample.today, sample.pilot);
  await log([piRow(0, { content: 'private-fixture-prompt', errorMessage: 'private-fixture-error' })]);
  const cli = await runFile(process.execPath, [join(HERE, 'pi-gemini-ultra-telemetry.mjs')], { env: { HOME: home } });
  assert.equal(cli.code, 0);
  assert.equal(cli.stderr, '');
  assert.doesNotMatch(cli.stdout + JSON.stringify(sample), /private-fixture|dpopKey|nonce|remPct|usedPct/);
  const output = JSON.parse(cli.stdout);
  assert.equal(output.id, 'pi-gemini-ultra');
  assert.equal(output.label, 'Pi · Gemini Ultra');
  assert.equal(output.provider, 'google-ai-ultra');
  assert.deepEqual(output.oauth, sample.oauth);
  assert.equal(output.pilot.requests, 1);
});

test('Pi UTC today is independent from the inclusive observed pilot bounds and clock skew', async (t) => {
  const { collect, log } = await piFixture(t);
  assert.deepEqual(PILOT_MODELS, ['gemini-4-neon', 'gemini-4-carbon', 'gemini-4-hydrogen', 'gemini-3.5-flash-lite', 'gemini-helium']);
  const end = Date.UTC(2027, 0, 9);
  const nowMs = end + 1000;
  const first = '2026-10-01T01:02:03.000Z';
  assert.equal(PILOT_END_MS, end);
  assert.equal(MAX_CLOCK_SKEW_MS, 60_000);
  const usage = n => ({ input: n * 10, cacheRead: n * 2, output: n });
  await log([
    piRow(undefined, { timestamp: end, model: PILOT_MODELS[2], usage: usage(3) }),
    piRow(end + 1, { model: PILOT_MODELS[3], usage: usage(4) }),
    piRow(end, { model: PILOT_MODELS[4], usage: usage(5) }),
    piRow(nowMs + 60_000, { usage: { input: -1, cacheRead: '42', output: 1.5 } }),
    piRow(nowMs + 60_001, { errorMessage: '429' }), piRow('invalid', { errorMessage: '429' }), piRow(null),
    piRow(end, { provider: 'other' }), piRow(end, { role: 'user' }), piRow(end, { model: 'unknown' }),
    { ...piRow(end), type: 'message_end' },
  ]);
  await log([piRow(end - 1, { model: PILOT_MODELS[1], usage: usage(2) }), piRow(first, { usage: usage(1) })], 'two.jsonl');
  const { today, pilot, observedStartIso, daysLeft, rateLimitState } = await collect({ nowMs });
  assert.equal(observedStartIso, first);
  assert.equal(daysLeft, 0);
  assert.equal(rateLimitState, 'OK');
  const counts = (requests, n) => ({ requests, ...usage(n) });
  assert.deepEqual(today, { ...counts(4, 12), byModel: {
    [PILOT_MODELS[0]]: counts(1, 0), [PILOT_MODELS[1]]: counts(0, 0),
    [PILOT_MODELS[2]]: counts(1, 3), [PILOT_MODELS[3]]: counts(1, 4),
    [PILOT_MODELS[4]]: counts(1, 5),
  } });
  assert.deepEqual(pilot, { ...counts(4, 11), byModel: {
    [PILOT_MODELS[0]]: counts(1, 1), [PILOT_MODELS[1]]: counts(1, 2),
    [PILOT_MODELS[2]]: counts(1, 3), [PILOT_MODELS[3]]: counts(0, 0),
    [PILOT_MODELS[4]]: counts(1, 5),
  } });
  assert.equal(PILOT_MODELS[4], 'gemini-helium');
  assert.deepEqual(today.byModel['gemini-helium'], counts(1, 5));
  assert.deepEqual(pilot.byModel['gemini-helium'], counts(1, 5));
  const narrow = await collect({ nowMs, pilotStartMs: end - 1, pilotEndMs: end - 1 });
  assert.equal(narrow.pilot.requests, 1);
  assert.equal(narrow.observedStartIso, new Date(end - 1).toISOString());
  assert.deepEqual(narrow.today, today);
});

test('Pi requires explicit rate-limit evidence, expires after 15 minutes and recovers on newer usage', async (t) => {
  const { collect, log } = await piFixture(t);
  const error = (ts, errorMessage) => piRow(ts, { stopReason: 'error', errorMessage });
  const check = async (rows, deadline) => {
    await log(rows);
    const sample = await collect();
    assert.equal(sample.rateLimitState, deadline === null ? 'OK' : '429 Exhausted');
    assert.equal(sample.rateLimitUntilMs, deadline);
  };
  assert.equal(RATE_LIMIT_WINDOW_MS, 900_000);
  await check([error(PI_NOW, 'OAuth timeout'), error(PI_NOW, 'network 14290'), error(PI_NOW, 429),
    error(PI_NOW - 900_001, 'HTTP 429'), error(PI_NOW + 60_001, 'rate limit'), error('bad', '429')], null);
  await check([error(PI_NOW - 900_000, '429')], PI_NOW);
  for (const evidence of ['HTTP 429', 'RESOURCE_EXHAUSTED', 'Quota exceeded', 'Rate-limit']) {
    const limited = error(PI_NOW - 1000, evidence);
    await check([piRow(PI_NOW, { usage: {} }), limited, error(PI_NOW, 'network'), error(PI_NOW - 3000, '429'),
      piRow(PI_NOW - 2000, { usage: { input: 1 } })], PI_NOW + 899_000);
    await check([piRow(PI_NOW, { usage: { cacheRead: 1 } }), limited], null);
  }
});

test('Pi skips linked and oversized auth/session files and tolerates broken or missing logs', async (t) => {
  const { home, authPath, sessionsDir, slug, collect } = await piFixture(t);
  const auth = JSON.stringify({ 'google-ai-ultra': { access: 'fixture', expires: PI_NOW + 1 } });
  await writeFile(authPath, auth.padEnd(1024 * 1024));
  assert.equal((await collect()).oauth.status, 'connected');
  const linked = join(home, 'linked');
  await symlink(authPath, linked);
  assert.equal((await collect({ authPath: linked })).oauth.status, 'disconnected');
  await writeFile(authPath, auth.padEnd(1024 * 1024 + 1));
  assert.equal((await collect()).oauth.status, 'disconnected');
  const file = join(slug, 'real.jsonl');
  const line = JSON.stringify(piRow(PI_NOW));
  const escaped = line.replace('google-ai-ultra', 'google\\u002dai-ultra');
  await writeFile(file, `{bad\n${escaped}\n${line.slice(0, -1)}`);
  await symlink(file, join(slug, 'linked.jsonl'));
  await symlink(slug, join(sessionsDir, 'linked-slug'));
  await writeFile(join(slug, 'not-a-log.txt'), line);
  const big = join(slug, 'big.jsonl');
  await writeFile(big, `${line}\n`);
  await truncate(big, 16 * 1024 * 1024 + 1);
  assert.equal((await collect()).today.requests, 1);
  const linkedRoot = join(home, 'linked-root');
  await symlink(sessionsDir, linkedRoot);
  for (const dir of [linkedRoot, join(home, 'missing')]) {
    assert.equal((await collect({ sessionsDir: dir })).today.requests, 0);
  }
});

// --- quota forecast pace (FactoryMap) -----------------------------------------

const HOUR = 3_600_000;

function quotaWindow(days, usedPct, elapsedMs) {
  const windowSec = days * 86400;
  return { label: `${days}d`, windowSec, usedPct, resetAtMs: NOW - elapsedMs + windowSec * 1000 };
}

function renderQuotaWindow(w) {
  const view = new FactoryMap();
  let chart;
  view.renderForecastChart = (_c, _u, _mono, data) => { chart = data; return ''; };
  const tree = view.renderTrendsView({}, {}, '', {
    providers: [{ id: 'codex', windows: [w] }],
    todayActual: 0,
    monthActual: 0,
    effMonthCap: 1,
    monthProj: 0,
  });
  const textOf = (el) => (typeof el === 'object' ? el.kids.map(textOf).join(' ') : String(el));
  return { chart, text: textOf(tree) };
}

test('quota forecast warms up instead of projecting during early weekly window', (t) => {
  t.mock.method(Date, 'now', () => NOW);
  const w = quotaWindow(7, 9, 1.74 * HOUR);
  const p = new FactoryMap().computeWindowPace(w);
  assert.equal(p.hitsCap, false);
  assert.equal(p.urgent, false);
  assert.equal(p.warmingUp, true);
  for (const v of [p.msToCap, p.hitAtMs, p.ratePerDay, p.ratePerHour]) assert.equal(v, null);
  const { text, chart } = renderQuotaWindow(w);
  assert.match(text, /Early window · warming up/);
  assert.doesNotMatch(text, /On pace to hit limit|safe · ~/i);
  assert.doesNotMatch(chart.footerLeft, /Avg/);
  assert.ok(chart.bars.slice(chart.nowIdx + 1).every((b) => b.val == null));
});

test('quota forecast high usage bypasses warmup and mature windows project normally', (t) => {
  t.mock.method(Date, 'now', () => NOW);
  const view = new FactoryMap();
  for (const [days, used, elapsed] of [[7, 90, 2 * HOUR], [30, 85, HOUR / 60]]) {
    const p = view.computeWindowPace(quotaWindow(days, used, elapsed));
    assert.equal(p.warmingUp, false);
    assert.equal(p.hitsCap, true);
    assert.equal(p.urgent, true);
    assert.ok(p.hitAtMs > NOW);
  }
  const mature = view.computeWindowPace(quotaWindow(7, 40, 24 * HOUR));
  assert.equal(mature.warmingUp, false);
  assert.equal(mature.projectedEndPct, 280);
  assert.equal(mature.hitsCap, true);
  const justReset = quotaWindow(7, 90, 0);
  const atReset = view.computeWindowPace(justReset);
  assert.equal(atReset.warmingUp, false);
  assert.equal(atReset.hitsCap, true);
  assert.equal(atReset.urgent, true);
  assert.equal(atReset.ratePerDay, null);
  assert.equal(atReset.hitAtMs, null);
  assert.match(renderQuotaWindow(justReset).text, /Near limit · pace unavailable/);
});

test('quota forecast warmup threshold boundaries by window length', (t) => {
  t.mock.method(Date, 'now', () => NOW);
  const view = new FactoryMap();
  for (const [days, threshold] of [[1, 600_000], [8, 6 * HOUR], [30, 24 * HOUR]]) {
    const early = view.computeWindowPace(quotaWindow(days, 9, threshold - 1));
    assert.equal(early.warmingUp, true);
    const ready = view.computeWindowPace(quotaWindow(days, 9, threshold));
    assert.equal(ready.warmingUp, false);
    assert.ok(ready.ratePerHour > 0);
  }
});

test('quota forecast chart drops pre-start samples and resets to last quota reset', (t) => {
  t.mock.method(Date, 'now', () => NOW);
  const w = quotaWindow(7, 9, 24 * HOUR);
  const start = NOW - 24 * HOUR;
  const actual = (pairs) => renderQuotaWindow({
    ...w,
    points: pairs.map(([hour, usedPct]) => ({ ts: start + hour * HOUR, usedPct })),
  }).chart.bars.filter((b) => b.kind === 'actual').map((b) => b.val);
  assert.equal(actual([[-2, 97], [-1, 98]])[0], 0);
  const reset = actual([[0, 98], [1, 0], [6, 29], [12, 9], [18, 8]]);
  assert.ok(reset.every((n) => n <= 9));
  assert.deepEqual(reset.slice(-2), [9, 8]);
  assert.deepEqual(actual([[0, 28], [6, 9]]), [28, 9, 9, 9]);
});

// --- parseAgyQuotaResponse ---------------------------------------------------

test('parseAgyQuotaResponse parses modern groups/buckets with resetTime', () => {
  const json = {
    groups: [
      {
        label: 'Gemini 3 Pro',
        buckets: [
          { window: '5h', remainingFraction: 0.42, resetTime: '2026-11-26T22:30:00.000Z' },
          { window: 'weekly', remainingFraction: 0.8, resetTime: '2026-11-30T00:00:00.000Z' },
        ],
      },
    ],
  };
  const result = parseAgyQuotaResponse(json, NOW);
  assert.equal(result.id, 'antigravity');
  assert.equal(result.label, 'Antigravity (Ultra)');
  assert.equal(result.status, 'ok');
  assert.equal(result.windows.length, 2);

  const fiveHour = result.windows[0];
  assert.equal(fiveHour.label, 'Gemini 3 Pro 5h');
  assert.equal(fiveHour.remPct, 42);
  assert.equal(fiveHour.usedPct, 58);
  assert.equal(fiveHour.usedPct + fiveHour.remPct, 100);
  // 2.5 hours until the pinned reset time.
  assert.equal(fiveHour.resetIn, 2.5 * 60 * 60 * 1000);

  const weekly = result.windows[1];
  assert.equal(weekly.label, 'Gemini 3 Pro Weekly');
  assert.equal(weekly.remPct, 80);
  assert.equal(weekly.usedPct, 20);
  assert.equal(weekly.resetIn, Date.parse('2026-11-30T00:00:00.000Z') - NOW);
});

test('parseAgyQuotaResponse never fabricates resetIn when resetTime is absent', () => {
  const json = {
    groups: [
      {
        label: 'Claude',
        buckets: [
          { window: '5h', remainingFraction: 0.5 },
          { window: 'weekly', remainingFraction: 0.25 },
        ],
      },
    ],
  };
  const result = parseAgyQuotaResponse(json, NOW);
  assert.equal(result.windows.length, 2);
  for (const window of result.windows) {
    assert.equal(window.resetIn, null);
  }
  assert.equal(result.windows[0].remPct, 50);
  assert.equal(result.windows[1].usedPct, 75);
});

test('parseAgyQuotaResponse parses legacy modelQuotaGroups/quotaWindows shape', () => {
  const json = {
    modelQuotaGroups: [
      {
        name: 'Gemini 2.5 Pro',
        quotaWindows: [
          { window: '5h', remainingFraction: 0.1, resetTime: '2026-11-26T21:00:00.000Z' },
          { window: 'weekly', remainingFraction: 0.66 },
        ],
      },
    ],
  };
  const result = parseAgyQuotaResponse(json, NOW);
  assert.equal(result.status, 'ok');
  assert.equal(result.windows.length, 2);
  assert.equal(result.windows[0].label, 'Gemini 2.5 Pro 5h');
  assert.equal(result.windows[0].remPct, 10);
  assert.equal(result.windows[0].resetIn, 60 * 60 * 1000);
  assert.equal(result.windows[1].label, 'Gemini 2.5 Pro Weekly');
  assert.equal(result.windows[1].remPct, 66);
  assert.equal(result.windows[1].resetIn, null);
});

test('parseAgyQuotaResponse clamps expired resets to zero and rejects unknown shapes', () => {
  const json = {
    groups: [
      { buckets: [{ window: '5h', remainingFraction: 1, resetTime: '2026-11-26T19:00:00.000Z' }] },
    ],
  };
  const result = parseAgyQuotaResponse(json, NOW);
  // Unlabeled group: plain window label, and a past reset never goes negative.
  assert.equal(result.windows[0].label, '5h');
  assert.equal(result.windows[0].resetIn, 0);

  assert.throws(() => parseAgyQuotaResponse({ somethingElse: true }, NOW), /agy_response_shape_unknown/);
  assert.throws(() => parseAgyQuotaResponse(null, NOW), /agy_response_invalid/);
  assert.throws(
    () => parseAgyQuotaResponse({ groups: [{ buckets: [{ window: '5h' }] }] }, NOW),
    /agy_fraction_missing/,
  );
});

// --- parseOpenCodeQuotaResponse ----------------------------------------------

test('parseOpenCodeQuotaResponse parses modern usage.{rolling,weekly,monthly}', () => {
  const json = {
    usage: {
      rolling: { percent: 33.4, resetsAt: '2026-11-26T23:00:00.000Z' },
      weekly: { percent: 61, resetsAt: '2026-11-28T00:00:00.000Z' },
      monthly: { percent: 12 },
    },
  };
  const result = parseOpenCodeQuotaResponse(json, NOW);
  assert.equal(result.id, 'opencode');
  assert.equal(result.label, 'OpenCode Go');
  assert.equal(result.status, 'ok');
  assert.equal(result.plan, 'Go');
  assert.equal(result.windows.length, 3);

  assert.deepEqual(result.windows.map(window => window.label), ['Rolling', 'Weekly', 'Monthly']);
  const [rolling, weekly, monthly] = result.windows;
  assert.equal(rolling.usedPct, 33);
  assert.equal(rolling.remPct, 67);
  assert.equal(rolling.resetIn, 3 * 60 * 60 * 1000);
  assert.equal(weekly.usedPct, 61);
  assert.equal(weekly.resetIn, Date.parse('2026-11-28T00:00:00.000Z') - NOW);
  // No resetsAt upstream: resetIn must stay null, never invented.
  assert.equal(monthly.resetIn, null);
  assert.equal(monthly.usedPct, 12);
  assert.equal(monthly.remPct, 88);
});

test('parseOpenCodeQuotaResponse parses legacy rollingUsage/weeklyUsage/monthlyUsage', () => {
  const json = {
    rollingUsage: { usagePercent: 70, resetInSec: 1800 },
    weeklyUsage: { usagePercent: 45.5, resetInSec: 86400 },
    monthlyUsage: { usagePercent: 5 },
  };
  const result = parseOpenCodeQuotaResponse(json, NOW);
  assert.equal(result.plan, 'Go');
  assert.equal(result.windows.length, 3);
  const [rolling, weekly, monthly] = result.windows;
  assert.equal(rolling.label, 'Rolling');
  assert.equal(rolling.usedPct, 70);
  assert.equal(rolling.remPct, 30);
  assert.equal(rolling.resetIn, 1800 * 1000);
  assert.equal(weekly.usedPct, 46);
  assert.equal(weekly.resetIn, 86400 * 1000);
  assert.equal(monthly.resetIn, null);

  // Partial payloads are valid: only the present windows are emitted.
  const partial = parseOpenCodeQuotaResponse({ rollingUsage: { usagePercent: 1 } }, NOW);
  assert.equal(partial.windows.length, 1);

  assert.throws(() => parseOpenCodeQuotaResponse({ nope: true }, NOW), /opencode_response_shape_unknown/);
  assert.throws(() => parseOpenCodeQuotaResponse('x', NOW), /opencode_response_invalid/);
});

test('quota parsers treat numeric values below 1e12 as epoch seconds, not milliseconds', () => {
  // 999,999,999 epoch seconds is 999,999,999,000 ms: one second after the
  // pinned nowMs. If it were misread as milliseconds it would be a 1970-era
  // already-expired reset instead.
  const nowMs = 999_999_998_000;
  const epochSeconds = 999_999_999;
  const agy = parseAgyQuotaResponse({
    groups: [{ buckets: [{ window: '5h', remainingFraction: 0.5, resetTime: epochSeconds }] }],
  }, nowMs);
  assert.equal(agy.windows[0].resetIn, 1000);

  const opencode = parseOpenCodeQuotaResponse({
    rollingUsage: { usagePercent: 10, resetTime: epochSeconds },
  }, nowMs);
  assert.equal(opencode.windows[0].resetIn, 1000);

  // The exact 1e12 boundary is already epoch milliseconds. Multiplying it by
  // 1000 would push the reset far into the future instead of one second out.
  const boundary = parseOpenCodeQuotaResponse({
    usage: { rolling: { percent: 10, resetsAt: 1e12 } },
  }, 999_999_999_000);
  assert.equal(boundary.windows[0].resetIn, 1000);
});

// --- mapSlotsToSessions ------------------------------------------------------

test('mapSlotsToSessions matches sessions to four slots by normalized cwd', () => {
  const slots = [
    { slot: 'S1', cwd: '/home/o/df-slot-1/', taskId: '101', phase: 'implement' },
    { slot: 'S2', cwd: '/home/o/df-slot-2', taskId: '8282', phase: 'verify' },
    { slot: 'S3', cwd: '/home/o/df-slot-3', taskId: '103', phase: 'review' },
    { slot: 'S4', cwd: '/home/o/df-slot-4', taskId: null, phase: 'idle' },
  ];
  const sessions = [
    // Trailing-slash-free spelling must still match S1.
    { threadId: 'df-101-aaaa', cwd: '/home/o/df-slot-1', ctxPct: 41.6, tokPerSec: 12.34 },
    // Lexically redundant spelling must normalize onto S2; raw counters
    // derive ctxPct and tokPerSec when precomputed values are absent.
    { threadId: 'df-8282-ad09', cwd: '/home/o//df-slot-2/./', contextUsed: 81920, contextLimit: 200000, tokens: 5000, elapsedSec: 200 },
    { threadId: 'df-103-bbbb', cwd: '/home/o/df-slot-3/', tokensPerSecond: 30 },
    // Unmatched session: outside every slot worktree.
    { threadId: 'foreign', cwd: '/home/o/other-project' },
  ];
  const result = mapSlotsToSessions({ slots, sessions });

  assert.equal(result.sessions.length, 4);
  const [s1, s2, s3, foreign] = result.sessions;
  assert.equal(s1.slot, 'S1');
  assert.equal(s1.taskId, '101');
  assert.equal(s1.phase, 'implement');
  assert.equal(s1.threadId, 'df-101-aaaa');

  assert.equal(s2.slot, 'S2');
  assert.equal(s2.taskId, '8282');
  assert.equal(s2.phase, 'verify');

  assert.equal(s3.slot, 'S3');
  assert.equal(foreign.slot, null);
  assert.equal(foreign.taskId, null);
  assert.equal(foreign.phase, null);
  assert.equal(foreign.threadId, 'foreign');

  assert.equal(result.slots.length, 4);
  const [c1, c2, c3, c4] = result.slots;
  assert.deepEqual(Object.keys(c1).sort(), ['ctxPct', 'phase', 'slot', 'taskId', 'threadId', 'tokPerSec']);

  assert.equal(c1.slot, 'S1');
  assert.equal(c1.ctxPct, 42);
  assert.equal(c1.tokPerSec, 12.3);
  assert.equal(c1.threadId, 'df-101-aaaa');

  assert.equal(c2.slot, 'S2');
  assert.equal(c2.ctxPct, Math.round((81920 / 200000) * 100));
  assert.equal(c2.tokPerSec, 25);
  assert.equal(c2.threadId, 'df-8282-ad09');

  assert.equal(c3.slot, 'S3');
  assert.equal(c3.tokPerSec, 30);
  assert.equal(c3.ctxPct, null);

  // Idle slot without a live session: nulls, never fabricated numbers.
  assert.equal(c4.slot, 'S4');
  assert.equal(c4.ctxPct, null);
  assert.equal(c4.tokPerSec, null);
  assert.equal(c4.threadId, null);
});

test('normalizeCwd collapses duplicate slashes, dot segments and trailing slashes', () => {
  assert.equal(normalizeCwd('/home/o/df-slot-1/'), '/home/o/df-slot-1');
  assert.equal(normalizeCwd('/home/o//df-slot-1/./x/..'), '/home/o/df-slot-1');
  assert.equal(normalizeCwd('/'), '/');
  assert.equal(normalizeCwd(''), '');
  assert.equal(normalizeCwd(null), '');
});

// --- df-watch-task.sh --------------------------------------------------------

test('df-watch-task.sh is executable and free of legacy getbb/bb-thread references', async () => {
  const script = await readFile(join(HERE, 'df-watch-task.sh'), 'utf8');
  assert.equal(script.includes('getbb.app'), false);
  assert.equal(script.includes('getbb'), false);
  assert.equal(script.includes('bb thread'), false);
  // No bare `bb` token anywhere: the monitor must be fully BB-free.
  assert.equal(/\bbb\b/.test(script), false);
  // And it must genuinely stream through the hc runtime.
  assert.equal(script.includes('hc read'), true);

  const info = await stat(join(HERE, 'df-watch-task.sh'));
  assert.notEqual(info.mode & 0o111, 0);
});

test('df-watch-task.sh validates --lines and --interval as positive integers', async () => {
  const script = join(HERE, 'df-watch-task.sh');
  for (const args of [
    ['--lines', '0'],
    ['--lines', '000'],
    ['--lines', '-1'],
    ['--lines', '1.5'],
    ['--lines', 'x'],
    ['--interval', '0'],
    ['--interval', '000'],
    ['--interval', '-1'],
    ['--interval', 'x'],
  ]) {
    const result = await runFile(script, args, { timeout: 5000 });
    assert.equal(result.code, 2, `${args.join(' ')} should be a usage error`);
    assert.match(result.stderr, /positive integer >= 1/);
  }

  // Leading zeroes still denote positive decimal integers, and validation is
  // regex-based so very large values cannot wrap negative in shell arithmetic.
  const emptyRoot = join(await mkdtemp(join(tmpdir(), 'df-watch-empty-')), 'state');
  for (const args of [
    ['--lines', '0001'],
    ['--lines', '999999999999999999999999999'],
    ['--interval', '0001'],
    ['--interval', '999999999999999999999999999'],
  ]) {
    const result = await runFile(script, [
      '--state-root', emptyRoot, '--once', ...args,
    ], { timeout: 5000 });
    assert.equal(result.code, 0, `${args.join(' ')} should be accepted: ${result.stderr}`);
  }
});

test('df-watch-task.sh passes -- and a whitelisted thread id to hc and strips control sequences', async () => {
  const root = await mkdtemp(join(tmpdir(), 'df-watch-stream-'));
  const stateRoot = join(root, 'state');
  const attemptDir = join(stateRoot, 'daemon-state-slot2');
  const bin = join(HERE, 'test-fixtures');
  const capture = join(root, 'hc-args.txt');
  await mkdir(attemptDir, { recursive: true });
  await writeFile(join(attemptDir, 'attempt.json'), JSON.stringify({
    task_id: '10366',
    phase: 'implement',
    thread_id: 'df-10366-3482f80c09',
  }));

  const result = await runFile(join(HERE, 'df-watch-task.sh'), [
    '--state-root', stateRoot,
    '--slot', '2',
    '--lines', '10',
    '--once',
  ], {
    env: { ...process.env, PATH: `${bin}:${process.env.PATH ?? ''}`, HC_CAPTURE: capture },
    timeout: 5000,
  });
  assert.equal(result.code, 0, result.stderr);
  assert.deepEqual((await readFile(capture, 'utf8')).trimEnd().split('\n'), [
    'read', '--', 'df-10366-3482f80c09',
  ]);
  assert.equal(result.stdout.includes('\u001b'), false);
  assert.equal(result.stdout.includes('evil-title'), false);
  assert.match(result.stdout, /plainRED/);
  assert.match(result.stdout, /after-osc/);
  assert.match(result.stdout, /link-text/);
  assert.match(result.stdout, /csiUNDER/);
  assert.equal(result.stdout.includes('[4:3m'), false);
});

test('df-watch-task.sh refuses a thread id outside the whitelist before invoking hc', async () => {
  const root = await mkdtemp(join(tmpdir(), 'df-watch-invalid-'));
  const stateRoot = join(root, 'state');
  const attemptDir = join(stateRoot, 'daemon-state-slot1');
  const bin = join(HERE, 'test-fixtures');
  const capture = join(root, 'hc-args.txt');
  await mkdir(attemptDir, { recursive: true });
  await writeFile(join(attemptDir, 'attempt.json'), JSON.stringify({
    task_id: '10366',
    thread_id: 'df-10366;injected',
  }));

  const result = await runFile(join(HERE, 'df-watch-task.sh'), [
    '--state-root', stateRoot,
    '--slot', '1',
    '--once',
  ], {
    env: { ...process.env, PATH: `${bin}:${process.env.PATH ?? ''}`, HC_CAPTURE: capture },
    timeout: 5000,
  });
  assert.equal(result.code, 0, result.stderr);
  assert.match(result.stdout, /invalid thread id/);
  assert.equal(result.stdout.includes('unexpected'), false);
  await assert.rejects(stat(capture), { code: 'ENOENT' });
});

test('df-watch-task.sh slot matching uses only -s<N> or slot-?<N> suffixes', async () => {
  const root = await mkdtemp(join(tmpdir(), 'df-watch-slots-'));
  const stateRoot = join(root, 'state');
  const writeAttempt = async (dirName, taskId, mtime) => {
    const dir = join(stateRoot, dirName);
    await mkdir(dir, { recursive: true });
    const file = join(dir, 'attempt.json');
    await writeFile(file, JSON.stringify({ task_id: taskId, phase: 'implement' }));
    await utimes(file, mtime, mtime);
  };
  await writeAttempt('daemon-state-slot2', 'valid-slot2', new Date('2024-01-01T00:00:00Z'));
  // The first digit in this middle-of-name date is 2. It must not steer the
  // directory into slot 2 even when its attempt snapshot is newer.
  await writeAttempt('daemon-state-2026', 'middle-digit-not-slot2', new Date('2025-01-01T00:00:00Z'));
  await writeAttempt('daemon-state-s3', 'valid-s3', new Date('2024-01-01T00:00:00Z'));
  const validLog = join(stateRoot, 'daemon-slot2.log');
  await writeFile(validLog, 'valid-slot2-log\n');
  await utimes(validLog, new Date('2024-01-01T00:00:00Z'), new Date('2024-01-01T00:00:00Z'));
  const middleLog = join(stateRoot, 'daemon-2026.log');
  await writeFile(middleLog, 'middle-digit-log\n');
  await utimes(middleLog, new Date('2025-01-01T00:00:00Z'), new Date('2025-01-01T00:00:00Z'));

  const script = join(HERE, 'df-watch-task.sh');
  const slot2 = await runFile(script, [
    '--state-root', stateRoot, '--slot', '2', '--once', '--no-stream',
  ], { timeout: 5000 });
  assert.equal(slot2.code, 0, slot2.stderr);
  assert.match(slot2.stdout, /valid-slot2/);
  assert.equal(slot2.stdout.includes('middle-digit-not-slot2'), false);
  assert.match(slot2.stdout, /valid-slot2-log/);
  assert.equal(slot2.stdout.includes('middle-digit-log'), false);

  const slot3 = await runFile(script, [
    '--state-root', stateRoot, '--slot', '3', '--once', '--no-stream',
  ], { timeout: 5000 });
  assert.equal(slot3.code, 0, slot3.stderr);
  assert.match(slot3.stdout, /valid-s3/);
});

test('df-watch-task.sh discovers slots beyond S4 in numeric order with no slot cap', async () => {
  const root = await mkdtemp(join(tmpdir(), 'df-watch-many-slots-'));
  const stateRoot = join(root, 'state');
  for (const n of [1, 2, 8, 9, 10, 12]) {
    const dir = join(stateRoot, `daemon-state-slot${n}`);
    await mkdir(dir, { recursive: true });
    await writeFile(join(dir, 'attempt.json'), JSON.stringify({
      task_id: `task-s${n}`, phase: 'implement',
    }));
  }

  const script = join(HERE, 'df-watch-task.sh');
  const all = await runFile(script, [
    '--state-root', stateRoot, '--once', '--no-stream',
  ], { timeout: 5000 });
  assert.equal(all.code, 0, all.stderr);
  for (const n of [1, 2, 8, 9, 10, 12]) {
    assert.match(all.stdout, new RegExp(`task-s${n}\\b`));
    assert.match(all.stdout, new RegExp(`^S${n}  \\(state root:`, 'm'));
  }
  // Numeric, not lexicographic ordering: S8 < S9 < S10 < S12. A capped or
  // string-sorted renderer would drop or misorder the two-digit slots.
  const at = marker => all.stdout.indexOf(marker);
  assert.ok(at('S1  (') < at('S2  ('), 'S1 before S2');
  assert.ok(at('S2  (') < at('S8  ('), 'S2 before S8');
  assert.ok(at('S8  (') < at('S9  ('), 'S8 before S9');
  assert.ok(at('S9  (') < at('S10  ('), 'S9 before S10');
  assert.ok(at('S10  (') < at('S12  ('), 'S10 before S12');

  // A two-digit --slot filter is accepted and renders only that slot.
  const only10 = await runFile(script, [
    '--state-root', stateRoot, '--slot', '10', '--once', '--no-stream',
  ], { timeout: 5000 });
  assert.equal(only10.code, 0, only10.stderr);
  assert.match(only10.stdout, /task-s10/);
  assert.equal(only10.stdout.includes('task-s9'), false);
  assert.equal(only10.stdout.includes('task-s12'), false);

  // Slot validation is a positive-integer contract, not a 1..4 cap.
  for (const bad of ['0', '00', '-1', 'x', '1.5']) {
    const rejected = await runFile(script, ['--slot', bad, '--once'], { timeout: 5000 });
    assert.equal(rejected.code, 2, `--slot ${bad} should be a usage error`);
    assert.match(rejected.stderr, /positive integer >= 1/);
  }
});

test('df-watch-task.sh scans all fleet and numeric slots with one Node process and no integer wrap', async t => {
  const root = await mkdtemp(join(tmpdir(), 'df-watch-fleet-'));
  t.after(() => rm(root, { recursive: true, force: true }));
  const script = join(HERE, 'df-watch-task.sh');
  const count = join(root, 'starts');
  const bin = join(root, 'bin');
  await mkdir(bin);
  await writeFile(join(bin, 'node'), '#!/bin/sh\necho start >> "$WATCH_COUNT"\nexec "$WATCH_NODE" "$@"\n', { mode: 0o700 });
  const env = { ...process.env, PATH: bin + ':' + process.env.PATH, WATCH_COUNT: count, WATCH_NODE: process.execPath };
  const run = (...args) => runFile(script, ['--state-root', root, '--once', '--no-stream', ...args], { env, timeout: 5000 });
  const slots = ['slot02', 'slot18446744073709551618', ...Array.from({ length: 9 }, (_, n) => 'fleet-p' + n)];
  for (const id of slots) {
    const path = join(root, 'daemon-state-' + id);
    await mkdir(path);
    await writeFile(join(path, 'attempt.json'), JSON.stringify({ taskId: 'visible-' + id, phase: 'working' }));
  }
  await mkdir(join(root, 'daemon-state-fleet-broken'));
  await writeFile(join(root, 'daemon-state-fleet-broken/attempt.json'), '{');
  await writeFile(join(root, 'daemon-fleet-p0.log'), 'first\nlast\n');
  const all = await run('--lines', '1');
  assert.equal(all.code, 0, all.stderr);
  assert.equal(await readFile(count, 'utf8'), 'start\n');
  assert.match(all.stdout, /attempt unreadable/);
  for (const id of slots) assert.ok(all.stdout.includes('visible-' + id), id);
  assert.match(all.stdout, /S18446744073709551618  /);
  assert.match(all.stdout, /Fleet p0  [\s\S]+last/);
  assert.doesNotMatch(all.stdout, /first/);
  const two = await run('--slot', '0002');
  assert.equal(two.code, 0, two.stderr);
  assert.match(two.stdout, /S2  [\s\S]+visible-slot02/);
  assert.doesNotMatch(two.stdout, /18446744073709551618|Fleet/);
});

test('df-watch-task.sh scopes the task-card argument before hc reads and refuses unsafe raw IDs', async t => {
  const tmp = await mkdtemp(join(tmpdir(), 'df-watch-card-'));
  t.after(() => rm(tmp, { recursive: true, force: true }));
  const root = join(tmp, 'state-\x1b]0;bad-title\x07');
  const script = join(HERE, 'df-watch-task.sh');
  const capture = join(tmp, 'capture');
  const env = { ...process.env, PATH: join(HERE, 'test-fixtures') + ':' + process.env.PATH, HC_CAPTURE: capture };
  const run = (...args) => runFile(script, ['--state-root', root, ...args], { env, timeout: 5000 });
  for (const [taskId, threadId] of [[41, 'next'], [42, 'df-42'], [43, 'df-\x0043'], [44, 'evil\x1b[2J']]) {
    const dir = join(root, 'daemon-state-fleet-p' + taskId);
    await mkdir(dir, { recursive: true });
    await writeFile(join(dir, 'attempt.json'), JSON.stringify({ taskId, threadId, phase: 'work\x9d0;bad-title\x9cing' }));
  }
  await writeFile(join(root, 'daemon-fleet-p42.log'), 'another task\n');
  await symlink(join(root, 'daemon-state-fleet-p42'), join(root, 'daemon-state-fleet-shadow'));
  const result = await run('42');
  assert.equal(result.code, 0, result.stderr);
  assert.match(result.stdout, /Fleet p42/);
  assert.match(result.stdout, /working/);
  assert.doesNotMatch(result.stdout, /bad-title|another task|shadow|next|evil|[\x00\x07\x1b\x7f-\x9f]/);
  assert.equal(await readFile(capture, 'utf8'), 'read\n--\ndf-42\n');
  await rm(capture);
  for (const task of ['43', '44']) assert.match((await run(task)).stdout, /invalid thread id/);
  const missing = await run('99');
  assert.equal(missing.stdout, '');
  assert.match(missing.stderr, /no active attempt/);
  for (const args of [['0'], ['42;extra'], ['42', '43']]) assert.equal((await run(...args)).code, 2);
  await assert.rejects(stat(capture), { code: 'ENOENT' });
});

test('df-watch-task.sh strips ANSI/OSC control characters from attempt metadata and controller log lines', async () => {
  const root = await mkdtemp(join(tmpdir(), 'df-watch-ansi-'));
  const stateRoot = join(root, 'state');
  const attemptDir = join(stateRoot, 'daemon-state-slot3');
  await mkdir(attemptDir, { recursive: true });
  await writeFile(join(attemptDir, 'attempt.json'), JSON.stringify({
    task_id: 'T3\x1b[2J\x1b]0;evil-title\x07task',
    phase: 'impl\x1b[31mred\x1b[0mement',
    worktree: '/wt/\x1b[6ninjected',
  }));
  await writeFile(join(stateRoot, 'daemon-slot3.log'),
    'log \x1b[31mred\x1b[0m line\n' +
    'osc \x1b]52;c;aGVsbG8=\x07 payload\n' +
    'erase \x1b[2J sequence\n');

  const result = await runFile(join(HERE, 'df-watch-task.sh'), [
    '--state-root', stateRoot, '--once', '--no-stream',
  ], { timeout: 5000 });
  assert.equal(result.code, 0, result.stderr);
  // No ESC or BEL byte survives anywhere in the rendered output — neither
  // from attempt metadata nor from the controller log tail.
  assert.equal(result.stdout.includes('\x1b'), false);
  assert.equal(result.stdout.includes('\x07'), false);
  // The printable payloads survive sanitization.
  assert.match(result.stdout, /T3task/);
  assert.match(result.stdout, /implredement/);
  assert.match(result.stdout, /\/wt\/injected/);
  assert.match(result.stdout, /log red line/);
  assert.match(result.stdout, /osc\s+payload/);
  assert.match(result.stdout, /erase\s+sequence/);
});

test('Herdr app deploy plan carries df-menu instant-quote files and exact key/layout wiring', async t => {
  const repoRoot = fileURLToPath(new URL('../../', import.meta.url));
  const targetDir = await mkdtemp(join(tmpdir(), 'herdr-app-plan-'));
  t.after(() => rm(targetDir, { recursive: true, force: true }));
  const vars = Object.fromEntries([
    'ATLAS_URL', 'BRAIN_TS_IP', 'CONTROL_ROOM_URL', 'HUB_HOME', 'HUB_HTTPS_URL', 'HUB_TS_IP',
    'SNAPSHOT_URL', 'WORKER_HOME', 'WORKER_TS_IP',
  ].map(key => [key, `unit-${key.toLowerCase()}`]));

  const plan = await planAppDeploy({
    repoRoot,
    targetDir,
    sha: '0'.repeat(40),
    vars,
    skipGitVerify: true,
  });
  const names = plan.files.map(file => file.name);
  for (const name of ['mods/df-menu/main.js', 'mods/df-menu/mod.json', 'mods/df-menu/quote.js']) {
    assert.ok(names.includes(name), `${name} missing from app deploy plan`);
  }

  const json = name => JSON.parse(plan.files.find(file => file.name === name).content.toString('utf8'));
  const keys = json('keys.json');
  assert.equal(keys.terminal['alt-q'], 'df-status.quote');
  assert.equal(keys.terminal['alt-c'], 'df-status.quote');
  assert.equal(Object.values(keys.terminal).includes('mod.open:quote-comment'), false);
  for (const name of ['layouts/darkfactory.json', 'layouts/darkfactory-wide.json']) {
    const layout = json(name);
    assert.equal(layout.terminal_menu, 'df-menu', name);
    assert.equal(JSON.stringify(layout).includes('quote-comment'), false, name);
  }
});

test('deploy-herdr.mjs expands web URL from vars, env precedence/fallback, or CLI flags and fails closed on conflicts/http://', async t => {
  const repoRoot = fileURLToPath(new URL('../../', import.meta.url));
  const sandbox = await mkdtemp(join(tmpdir(), 'herdr-df-web-url-'));
  t.after(() => rm(sandbox, { recursive: true, force: true }));
  const baseVars = Object.fromEntries([
    'ATLAS_URL', 'BRAIN_TS_IP', 'CONTROL_ROOM_URL', 'HUB_HOME', 'HUB_HTTPS_URL', 'HUB_TS_IP',
    'SNAPSHOT_URL', 'WORKER_HOME', 'WORKER_TS_IP',
  ].map(key => [key, `unit-${key.toLowerCase()}`]));
  const df3ModelFrom = plan => plan.files.find(file => file.name === 'mods/factory-map/df3-model.js').content.toString('utf8');
  const dfStatusFrom = plan => plan.files.find(file => file.name === 'mods/df-status/main.js').content.toString('utf8');

  const planWith = (name, { vars = baseVars, env = {} } = {}) => planAppDeploy({
    repoRoot,
    targetDir: join(sandbox, name),
    sha: '0'.repeat(40),
    vars,
    env,
    skipGitVerify: true,
  });

  // 1. Default (no var, no env): expands cleanly to empty string so runtime DF_PUBLIC_ORIGIN fallback activates.
  const defaultPlan = await planWith('t-default');
  const defaultModel = df3ModelFrom(defaultPlan);
  assert.match(defaultModel, /export const DF3_WEB_URL = "";/);
  assert.equal(defaultModel.includes('__DF_DF3_WEB_URL__'), false);
  assert.match(dfStatusFrom(defaultPlan), /webUrl: ""/);

  // 2. Explicit vars: canonical DF_WEB_URL / __DF_DF_WEB_URL__ and compat DF3_WEB_URL / __DF_DF3_WEB_URL__.
  for (const key of ['DF_WEB_URL', '__DF_DF_WEB_URL__', 'DF3_WEB_URL', '__DF_DF3_WEB_URL__']) {
    const plan = await planWith(`t-var-${key}`, {
      vars: { ...baseVars, [key]: 'https://worker.example.test:7313/' },
    });
    const model = df3ModelFrom(plan);
    assert.match(model, /export const DF3_WEB_URL = "https:\/\/worker\.example\.test:7313";/);
    assert.match(dfStatusFrom(plan), /webUrl: "https:\/\/worker\.example\.test:7313"/);
    assert.equal(model.includes('__DF_'), false);
  }

  // Equal canonical + legacy vars succeed; divergent vars fail closed.
  const matchingVarsPlan = await planWith('t-var-match', {
    vars: {
      ...baseVars,
      DF_WEB_URL: 'https://same-var.example.test:7313/',
      DF3_WEB_URL: 'https://same-var.example.test:7313',
    },
  });
  assert.match(df3ModelFrom(matchingVarsPlan), /export const DF3_WEB_URL = "https:\/\/same-var\.example\.test:7313";/);

  await assert.rejects(
    planWith('t-var-conflict', {
      vars: {
        ...baseVars,
        DF_WEB_URL: 'https://var-a.example.test:7313',
        DF3_WEB_URL: 'https://var-b.example.test:7313',
      },
    }),
    /df_web_url_conflict/,
  );

  // 3. Canonical env precedence: DF_WEB_URL > DF_PUBLIC_ORIGIN, with 1-release compat fallback to DF3_WEB_URL / DF3_PUBLIC_ORIGIN.
  const canonWebPlan = await planWith('t-env-canon-web', {
    env: {
      DF_WEB_URL: 'https://canon-web.example.test:7313/',
      DF_PUBLIC_ORIGIN: 'https://canon-pub.example.test:7313',
    },
  });
  assert.match(df3ModelFrom(canonWebPlan), /export const DF3_WEB_URL = "https:\/\/canon-web\.example\.test:7313";/);

  const canonPubPlan = await planWith('t-env-canon-pub', {
    env: { DF_PUBLIC_ORIGIN: 'https://canon-pub.example.test:7313/' },
  });
  assert.match(df3ModelFrom(canonPubPlan), /export const DF3_WEB_URL = "https:\/\/canon-pub\.example\.test:7313";/);

  const legacyWebPlan = await planWith('t-env-legacy-web', {
    env: {
      DF3_WEB_URL: 'https://legacy-web.example.test:7313',
      DF3_PUBLIC_ORIGIN: 'https://legacy-pub.example.test:7313',
    },
  });
  assert.match(df3ModelFrom(legacyWebPlan), /export const DF3_WEB_URL = "https:\/\/legacy-web\.example\.test:7313";/);

  const legacyWebOverCanonPubPlan = await planWith('t-env-legacy-web-over-canon-pub', {
    env: {
      DF3_WEB_URL: 'https://legacy-web.example.test:7313',
      DF_PUBLIC_ORIGIN: 'https://canon-pub.example.test:7313',
    },
  });
  assert.match(df3ModelFrom(legacyWebOverCanonPubPlan), /export const DF3_WEB_URL = "https:\/\/legacy-web\.example\.test:7313";/);

  const legacyPubPlan = await planWith('t-env-legacy-pub', {
    env: { DF3_PUBLIC_ORIGIN: 'https://legacy-pub.example.test:7313' },
  });
  assert.match(df3ModelFrom(legacyPubPlan), /export const DF3_WEB_URL = "https:\/\/legacy-pub\.example\.test:7313";/);

  // Whitespace-only canonical env falls back to compat env.
  const whitespaceFallbackPlan = await planWith('t-env-ws-fallback', {
    env: { DF_WEB_URL: '   ', DF3_WEB_URL: 'https://legacy-fallback.example.test:7313' },
  });
  assert.match(df3ModelFrom(whitespaceFallbackPlan), /export const DF3_WEB_URL = "https:\/\/legacy-fallback\.example\.test:7313";/);

  // Equal canonical + legacy env pairs succeed (including trailing-slash equivalence).
  const equalEnvWebPlan = await planWith('t-env-equal-web', {
    env: {
      DF_WEB_URL: 'https://equal-web.example.test:7313/',
      DF3_WEB_URL: 'https://equal-web.example.test:7313',
    },
  });
  assert.match(df3ModelFrom(equalEnvWebPlan), /export const DF3_WEB_URL = "https:\/\/equal-web\.example\.test:7313";/);

  const equalEnvPubPlan = await planWith('t-env-equal-pub', {
    env: {
      DF_PUBLIC_ORIGIN: 'https://equal-pub.example.test:7313',
      DF3_PUBLIC_ORIGIN: 'https://equal-pub.example.test:7313/',
    },
  });
  assert.match(df3ModelFrom(equalEnvPubPlan), /export const DF3_WEB_URL = "https:\/\/equal-pub\.example\.test:7313";/);

  // 4. Divergent canonical/legacy env pairs fail closed.
  await assert.rejects(
    planWith('t-env-conflict-web', {
      env: {
        DF_WEB_URL: 'https://canon-web.example.test:7313',
        DF3_WEB_URL: 'https://legacy-web.example.test:7313',
      },
    }),
    /env_conflict:DF_WEB_URL:DF3_WEB_URL/,
  );
  await assert.rejects(
    planWith('t-env-conflict-pub', {
      env: {
        DF_PUBLIC_ORIGIN: 'https://canon-pub.example.test:7313',
        DF3_PUBLIC_ORIGIN: 'https://legacy-pub.example.test:7313',
      },
    }),
    /env_conflict:DF_PUBLIC_ORIGIN:DF3_PUBLIC_ORIGIN/,
  );
  await assert.rejects(
    planWith('t-env-conflict-pub-with-web', {
      env: {
        DF_WEB_URL: 'https://canon-web.example.test:7313',
        DF_PUBLIC_ORIGIN: 'https://canon-pub.example.test:7313',
        DF3_PUBLIC_ORIGIN: 'https://legacy-pub.example.test:7313',
      },
    }),
    /env_conflict:DF_PUBLIC_ORIGIN:DF3_PUBLIC_ORIGIN/,
  );

  // 5. Strict HTTPS-only validation across vars and all four env variables.
  for (const key of ['DF_WEB_URL', 'DF3_WEB_URL']) {
    await assert.rejects(
      planWith(`t-bad-var-${key}`, {
        vars: { ...baseVars, [key]: 'http://insecure.example.test:7313' },
      }),
      /df_web_url_invalid/,
    );
  }
  const withCreds = new URL('https://worker.example.test:7313');
  withCreds.username = 'u';
  withCreds.password = 'p';
  for (const [envKey, badUrl] of [
    ['DF_WEB_URL', 'http://insecure.example.test:7313'],
    ['DF3_WEB_URL', 'http://insecure.example.test:7313'],
    ['DF_PUBLIC_ORIGIN', 'http://insecure.example.test:7313'],
    ['DF3_PUBLIC_ORIGIN', 'http://insecure.example.test:7313'],
    ['DF_WEB_URL', withCreds.href],
    ['DF_WEB_URL', 'https://worker.example.test:7313/__DF_INJECT__'],
  ]) {
    await assert.rejects(
      planWith(`t-bad-env-${envKey}`, { env: { [envKey]: badUrl } }),
      /df_web_url_invalid/,
    );
  }
  await assert.rejects(
    planWith('t-bad-env-mixed', {
      env: {
        DF_WEB_URL: 'https://valid.example.test:7313',
        DF3_WEB_URL: 'http://insecure.example.test:7313',
      },
    }),
    /df_web_url_invalid/,
  );

  // 6. CLI --df-web-url (canonical) and --df3-web-url (compat), conflict rejection, env wiring, and usage errors.
  const varsFile = join(sandbox, 'vars.json');
  await writeFile(varsFile, JSON.stringify({ ...baseVars, DF3_WEB_URL: 'https://stale-vars.example.test:7313' }));
  const runCli = async (extraArgs, env = {}) => {
    let stdout = '';
    let stderr = '';
    const code = await deployMain(extraArgs, {
      out: { write(chunk) { stdout += chunk; } },
      err: { write(chunk) { stderr += chunk; } },
      env,
    });
    return { code, stdout, stderr };
  };
  const baseCliArgs = (target) => [
    '--repo-root', repoRoot,
    '--target-dir', target,
    '--sha', '0'.repeat(40),
    '--app-dir', 'ops/herdr/app',
    '--vars-file', varsFile,
    '--skip-git-verify',
  ];

  // Canonical --df-web-url overrides vars-file and expands both df3-model.js and df-status/main.js.
  const canonCliTarget = join(sandbox, 't-cli-canon');
  const canonCli = await runCli([...baseCliArgs(canonCliTarget), '--df-web-url', 'https://cli-canon.example.test:7313/', '--apply']);
  assert.equal(canonCli.code, 0, canonCli.stderr);
  assert.match(canonCli.stdout, /wrote \.herdr-app-deploy\.json/);
  const canonDeployedModel = await readFile(join(canonCliTarget, 'mods/factory-map/df3-model.js'), 'utf8');
  assert.match(canonDeployedModel, /export const DF3_WEB_URL = "https:\/\/cli-canon\.example\.test:7313";/);
  assert.equal(canonDeployedModel.includes('__DF_DF3_WEB_URL__'), false);
  const canonDeployedStatus = await readFile(join(canonCliTarget, 'mods/df-status/main.js'), 'utf8');
  assert.match(canonDeployedStatus, /webUrl: "https:\/\/cli-canon\.example\.test:7313"/);

  // Compat --df3-web-url still works on --apply.
  const legacyCliTarget = join(sandbox, 't-cli-legacy');
  const legacyCli = await runCli([...baseCliArgs(legacyCliTarget), '--df3-web-url', 'https://cli-legacy.example.test:7313', '--apply']);
  assert.equal(legacyCli.code, 0, legacyCli.stderr);
  assert.match(
    await readFile(join(legacyCliTarget, 'mods/factory-map/df3-model.js'), 'utf8'),
    /export const DF3_WEB_URL = "https:\/\/cli-legacy\.example\.test:7313";/,
  );

  // Matching --df-web-url and --df3-web-url (trailing-slash equivalent) succeed.
  const sameCliTarget = join(sandbox, 't-cli-same');
  const sameCli = await runCli([
    ...baseCliArgs(sameCliTarget),
    '--df-web-url', 'https://cli-same.example.test:7313/',
    '--df3-web-url', 'https://cli-same.example.test:7313',
    '--apply',
  ]);
  assert.equal(sameCli.code, 0, sameCli.stderr);
  assert.match(
    await readFile(join(sameCliTarget, 'mods/factory-map/df3-model.js'), 'utf8'),
    /export const DF3_WEB_URL = "https:\/\/cli-same\.example\.test:7313";/,
  );

  // Conflicting --df-web-url and --df3-web-url fail closed and write nothing.
  const conflictCliTarget = join(sandbox, 't-cli-conflict');
  const conflictCli = await runCli([
    ...baseCliArgs(conflictCliTarget),
    '--df-web-url', 'https://cli-a.example.test:7313',
    '--df3-web-url', 'https://cli-b.example.test:7313',
    '--apply',
  ]);
  assert.equal(conflictCli.code, 1);
  assert.match(conflictCli.stderr, /df_web_url_conflict/);
  await assert.rejects(stat(conflictCliTarget), { code: 'ENOENT' });

  // Non-HTTPS rejected on both --df-web-url and --df3-web-url (including mixed valid + invalid).
  for (const extra of [
    ['--df-web-url', 'http://insecure.example.test:7313'],
    ['--df3-web-url', 'http://insecure.example.test:7313'],
    ['--df-web-url', 'https://valid.example.test:7313', '--df3-web-url', 'http://insecure.example.test:7313'],
  ]) {
    const badTarget = join(sandbox, `t-cli-bad-${extra.join('-').replace(/[^a-z0-9]/gi, '_')}`);
    const bad = await runCli([...baseCliArgs(badTarget), ...extra, '--apply']);
    assert.equal(bad.code, 1);
    assert.match(bad.stderr, /df_web_url_invalid/);
    await assert.rejects(stat(badTarget), { code: 'ENOENT' });
  }

  // CLI env precedence & conflict rejection when vars-file omits web URL.
  const baseVarsFile = join(sandbox, 'base-vars.json');
  await writeFile(baseVarsFile, JSON.stringify(baseVars));
  const envCliTarget = join(sandbox, 't-cli-env');
  const envCli = await runCli([
    '--repo-root', repoRoot,
    '--target-dir', envCliTarget,
    '--sha', '0'.repeat(40),
    '--app-dir', 'ops/herdr/app',
    '--vars-file', baseVarsFile,
    '--skip-git-verify',
    '--apply',
  ], { DF_WEB_URL: 'https://cli-env.example.test:7313', DF_PUBLIC_ORIGIN: 'https://cli-env-pub.example.test:7313' });
  assert.equal(envCli.code, 0, envCli.stderr);
  assert.match(
    await readFile(join(envCliTarget, 'mods/factory-map/df3-model.js'), 'utf8'),
    /export const DF3_WEB_URL = "https:\/\/cli-env\.example\.test:7313";/,
  );

  const envConflictTarget = join(sandbox, 't-cli-env-conflict');
  const envConflictCli = await runCli([
    '--repo-root', repoRoot,
    '--target-dir', envConflictTarget,
    '--sha', '0'.repeat(40),
    '--app-dir', 'ops/herdr/app',
    '--vars-file', baseVarsFile,
    '--skip-git-verify',
    '--apply',
  ], { DF_WEB_URL: 'https://a.example.test:7313', DF3_WEB_URL: 'https://b.example.test:7313' });
  assert.equal(envConflictCli.code, 1);
  assert.match(envConflictCli.stderr, /env_conflict:DF_WEB_URL:DF3_WEB_URL/);
  await assert.rejects(stat(envConflictTarget), { code: 'ENOENT' });

  // Usage checks: empty/whitespace values and missing --app-dir return exit code 2.
  for (const [flag, val] of [
    ['--df-web-url', ''],
    ['--df-web-url', '   '],
    ['--df3-web-url', ''],
    ['--df3-web-url', '   '],
  ]) {
    const empty = await runCli([...baseCliArgs(join(sandbox, 't-empty')), flag, val]);
    assert.equal(empty.code, 2);
    assert.match(empty.stderr, new RegExp(`${flag} must not be empty`));
  }
  for (const flag of ['--df-web-url', '--df3-web-url']) {
    const noApp = await runCli([
      '--repo-root', repoRoot,
      '--target-dir', join(sandbox, 't-no-app'),
      '--sha', '0'.repeat(40),
      '--files', 'ops/herdr/deploy-herdr.mjs',
      flag, 'https://cli.example.test:7313',
      '--skip-git-verify',
    ]);
    assert.equal(noApp.code, 2);
    assert.match(noApp.stderr, new RegExp(`${flag} requires --app-dir`));
  }

  // Help documents canonical --df-web-url, compat --df3-web-url, and canonical env defaults.
  const help = await runCli(['--help']);
  assert.equal(help.code, 0);
  assert.match(help.stdout, /--df-web-url/);
  assert.match(help.stdout, /--df3-web-url/);
  assert.match(help.stdout, /DF_WEB_URL/);
  assert.match(help.stdout, /DF_PUBLIC_ORIGIN/);

  // Dual-placeholder fixture: both canonical __DF_DF_WEB_URL__ and compat __DF_DF3_WEB_URL__ expand identically.
  const miniRepo = join(sandbox, 'mini-repo');
  await mkdir(join(miniRepo, 'app'), { recursive: true });
  await writeFile(
    join(miniRepo, 'app/urls.json'),
    JSON.stringify({ canonical: '__DF_DF_WEB_URL__', compat: '__DF_DF3_WEB_URL__' }),
  );
  const miniPlan = await planAppDeploy({
    repoRoot: miniRepo,
    appSubdir: 'app',
    targetDir: join(sandbox, 't-mini'),
    sha: '0'.repeat(40),
    vars: {},
    env: { DF_WEB_URL: 'https://dual.example.test:7313/' },
    skipGitVerify: true,
  });
  assert.deepEqual(
    JSON.parse(miniPlan.files[0].content.toString('utf8')),
    { canonical: 'https://dual.example.test:7313', compat: 'https://dual.example.test:7313' },
  );
});

// --- planDeploy / applyDeploy ------------------------------------------------

async function makeSandbox() {
  const root = await mkdtemp(join(tmpdir(), 'herdr-ops-test-'));
  const repo = join(root, 'repo');
  const target = join(root, 'target');
  await mkdir(repo, { recursive: true });
  return { root, repo: await realpath(repo), target };
}

const VALID_MJS = 'export const answer = 42;\n';
const VALID_SH = '#!/usr/bin/env bash\nprintf ok\n';

test('planDeploy validates sources and applyDeploy dry-run writes nothing', async () => {
  const { repo, target } = await makeSandbox();
  await writeFile(join(repo, 'helper.mjs'), VALID_MJS);

  const plan = await planDeploy({
    repoRoot: repo, targetDir: target, sha: 'abc1234', files: ['helper.mjs'],
  });
  assert.equal(plan.files.length, 1);
  assert.equal(plan.files[0].name, 'helper.mjs');
  assert.equal(plan.files[0].sha256, sha256Hex(Buffer.from(VALID_MJS)));

  const result = await applyDeploy(plan, { dryRun: true });
  assert.equal(result.dryRun, true);
  assert.deepEqual(result.actions.map(action => action.action), ['would-copy']);
  assert.equal(result.manifest.sha, 'abc1234');
  assert.deepEqual(result.manifest.files, [{ name: 'helper.mjs', sha256: sha256Hex(Buffer.from(VALID_MJS)) }]);
  // deployedAt exists and is an ISO timestamp; exact value is wall-clock and
  // intentionally not pinned.
  assert.match(result.manifest.deployedAt, /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z$/);

  // Dry-run default: applying without options must also write nothing.
  const defaulted = await applyDeploy(plan);
  assert.equal(defaulted.dryRun, true);
  await assert.rejects(stat(join(target, 'helper.mjs')), { code: 'ENOENT' });
  await assert.rejects(stat(join(target, MANIFEST_NAME)), { code: 'ENOENT' });
});

test('applyDeploy copies files, writes .bak backup and SHA-stamped manifest, idempotent on rerun', async () => {
  const { repo, target } = await makeSandbox();
  await mkdir(target, { recursive: true });
  await writeFile(join(repo, 'helper.mjs'), VALID_MJS);
  await writeFile(join(repo, 'watcher.sh'), VALID_SH, { mode: 0o755 });

  const sha = '061c73c192696984a9c0fba46df382cdf798537174c2f76e00f2f7a3c7acd0d2'.slice(0, 40);
  const plan = await planDeploy({
    repoRoot: repo, targetDir: target, sha, files: ['helper.mjs', 'watcher.sh'],
  });

  // First real deploy: no pre-existing targets, so no backups.
  const first = await applyDeploy(plan, { dryRun: false });
  assert.equal(first.dryRun, false);
  assert.deepEqual(first.actions.map(action => action.action), ['copied', 'copied']);
  assert.deepEqual(first.actions.map(action => action.backup), [false, false]);
  assert.equal((await readFile(join(target, 'helper.mjs'), 'utf8')), VALID_MJS);
  assert.equal((await readFile(join(target, 'watcher.sh'), 'utf8')), VALID_SH);
  // Executable permission bits survive deployment for shell helpers.
  assert.notEqual((await stat(join(target, 'watcher.sh'))).mode & 0o111, 0);
  await assert.rejects(stat(join(target, 'helper.mjs.bak')), { code: 'ENOENT' });

  const manifest = JSON.parse(await readFile(join(target, MANIFEST_NAME), 'utf8'));
  assert.equal(manifest.sha, sha);
  assert.equal(typeof manifest.deployedAt, 'string');
  assert.deepEqual(manifest.files, [
    { name: 'helper.mjs', sha256: sha256Hex(Buffer.from(VALID_MJS)) },
    { name: 'watcher.sh', sha256: sha256Hex(Buffer.from(VALID_SH)) },
  ]);

  // Idempotent rerun: identical content is skipped, no backup churn.
  const second = await applyDeploy(plan, { dryRun: false });
  assert.deepEqual(second.actions.map(action => action.action), ['unchanged', 'unchanged']);
  await assert.rejects(stat(join(target, 'helper.mjs.bak')), { code: 'ENOENT' });

  // Change the source: redeploy must back up the previous target first.
  const updated = 'export const answer = 43;\n';
  await writeFile(join(repo, 'helper.mjs'), updated);
  const plan2 = await planDeploy({
    repoRoot: repo, targetDir: target, sha, files: ['helper.mjs', 'watcher.sh'],
  });
  const third = await applyDeploy(plan2, { dryRun: false });
  assert.deepEqual(third.actions.map(action => action.action), ['copied', 'unchanged']);
  assert.equal(third.actions[0].backup, true);
  assert.equal((await readFile(join(target, 'helper.mjs.bak'), 'utf8')), VALID_MJS);
  assert.equal((await readFile(join(target, 'helper.mjs'), 'utf8')), updated);
  const manifest2 = JSON.parse(await readFile(join(target, MANIFEST_NAME), 'utf8'));
  assert.deepEqual(manifest2.files[0], { name: 'helper.mjs', sha256: sha256Hex(Buffer.from(updated)) });
});

test('applyDeploy refuses a symlinked target directory', async () => {
  const { root, repo } = await makeSandbox();
  await writeFile(join(repo, 'helper.mjs'), VALID_MJS);
  const realTarget = join(root, 'real-target');
  const linkedTarget = join(root, 'linked-target');
  await mkdir(realTarget, { recursive: true });
  await symlink(realTarget, linkedTarget);

  const plan = await planDeploy({
    repoRoot: repo, targetDir: linkedTarget, sha: 'abc1234', files: ['helper.mjs'],
  });
  await assert.rejects(applyDeploy(plan, { dryRun: false }), /target_dir_not_directory/);
  await assert.rejects(stat(join(realTarget, 'helper.mjs')), { code: 'ENOENT' });
});

test('applyDeploy refuses a symlinked concrete backup parent directory', async () => {
  const { root, repo, target } = await makeSandbox();
  await mkdir(target, { recursive: true });
  await writeFile(join(repo, 'helper.mjs'), VALID_MJS);
  const realOutside = join(root, 'outside-parent');
  const linkedParent = join(root, 'linked-parent');
  await mkdir(realOutside, { recursive: true });
  await symlink(realOutside, linkedParent);

  const plan = await planDeploy({
    repoRoot: repo, targetDir: target, sha: 'abc1234', files: ['helper.mjs'],
  });
  const malformedPlan = {
    ...plan,
    files: [{ ...plan.files[0], backup: join(linkedParent, 'helper.mjs.bak') }],
  };
  await assert.rejects(applyDeploy(malformedPlan, { dryRun: false }), /target_dir_not_directory/);
  await assert.rejects(stat(join(target, 'helper.mjs')), { code: 'ENOENT' });
});

test('applyDeploy refuses symlinked target and backup paths without following them', async () => {
  const { root, repo, target } = await makeSandbox();
  await mkdir(target, { recursive: true });
  await writeFile(join(repo, 'helper.mjs'), VALID_MJS);
  const victim = join(root, 'victim.txt');
  await writeFile(victim, 'victim-original\n');
  await symlink(victim, join(target, 'helper.mjs'));

  const plan = await planDeploy({
    repoRoot: repo, targetDir: target, sha: 'abc1234', files: ['helper.mjs'],
  });
  await assert.rejects(applyDeploy(plan, { dryRun: false }), /target_is_symlink/);
  assert.equal(await readFile(victim, 'utf8'), 'victim-original\n');

  // A planted .bak symlink is likewise fatal before any backup copy starts.
  await rm(join(target, 'helper.mjs'));
  await writeFile(join(target, 'helper.mjs'), 'legacy target\n');
  const backupLink = join(target, 'helper.mjs.bak');
  await symlink(victim, backupLink);
  await assert.rejects(applyDeploy(plan, { dryRun: false }), /backup_is_symlink/);
  assert.equal(await readFile(victim, 'utf8'), 'victim-original\n');
  assert.equal(await readFile(join(target, 'helper.mjs'), 'utf8'), 'legacy target\n');
});

test('applyDeploy does not write through a preplanted predictable temp-file symlink', async () => {
  const { root, repo, target } = await makeSandbox();
  await mkdir(target, { recursive: true });
  await writeFile(join(repo, 'helper.mjs'), VALID_MJS);
  const victim = join(root, 'tmp-victim.txt');
  await writeFile(victim, 'victim-original\n');
  const predictableTmp = `${join(target, 'helper.mjs')}.tmp-${process.pid}`;
  await symlink(victim, predictableTmp);

  const plan = await planDeploy({
    repoRoot: repo, targetDir: target, sha: 'abc1234', files: ['helper.mjs'],
  });
  const result = await applyDeploy(plan, { dryRun: false });
  assert.equal(result.actions[0].action, 'copied');
  assert.equal(await readFile(victim, 'utf8'), 'victim-original\n');
  assert.equal(await readFile(join(target, 'helper.mjs'), 'utf8'), VALID_MJS);
});

test('applyDeploy never clobbers an existing backup file', async () => {
  const { repo, target } = await makeSandbox();
  await mkdir(target, { recursive: true });
  await writeFile(join(repo, 'helper.mjs'), VALID_MJS);
  await writeFile(join(target, 'helper.mjs'), 'deployed-before\n');
  await writeFile(join(target, 'helper.mjs.bak'), 'original-backup\n');

  const plan = await planDeploy({
    repoRoot: repo, targetDir: target, sha: 'abc1234', files: ['helper.mjs'],
  });
  const result = await applyDeploy(plan, { dryRun: false });
  assert.equal(result.actions[0].action, 'copied');
  assert.equal(result.actions[0].backup, false);
  assert.equal(await readFile(join(target, 'helper.mjs.bak'), 'utf8'), 'original-backup\n');
  assert.equal(await readFile(join(target, 'helper.mjs'), 'utf8'), VALID_MJS);
  assert.equal((await readdir(target)).filter(name => name.includes('.tmp-')).length, 0);
});

test('planDeploy verifies sha against git HEAD unless skipGitVerify is set', async (t) => {
  const { root, repo, target } = await makeSandbox();
  await writeFile(join(repo, 'helper.mjs'), VALID_MJS);
  await mkdir(join(repo, '.git'));
  const head = '1'.repeat(40);
  const fixtureBin = join(HERE, 'test-fixtures');
  const gitArgs = join(root, 'git-args.txt');
  const originalPath = process.env.PATH;
  const originalGitArgs = process.env.HERDR_TEST_GIT_ARGS;
  process.env.PATH = `${fixtureBin}:${originalPath ?? ''}`;
  process.env.HERDR_TEST_GIT_ARGS = gitArgs;
  t.after(() => {
    if (originalPath === undefined) delete process.env.PATH;
    else process.env.PATH = originalPath;
    if (originalGitArgs === undefined) delete process.env.HERDR_TEST_GIT_ARGS;
    else process.env.HERDR_TEST_GIT_ARGS = originalGitArgs;
  });

  // The fixture answers only rev-parse. A matching sha proceeds to the
  // per-file blob verification, which the fixture cannot serve — the file
  // looks untracked, so planning fails closed instead of deploying
  // unverifiable bits.
  await assert.rejects(planDeploy({
    repoRoot: repo, targetDir: target, sha: head, files: ['helper.mjs'],
  }), /git_blob_unreadable:helper\.mjs/);
  assert.deepEqual((await readFile(gitArgs, 'utf8')).trimEnd().split('\n'), [
    '-C', repo, 'rev-parse', 'HEAD',
    '-C', repo, 'show', `${head}:helper.mjs`,
  ]);

  await assert.rejects(planDeploy({
    repoRoot: repo, targetDir: target, sha: '0'.repeat(40), files: ['helper.mjs'],
  }), /git_sha_mismatch/);

  const invocationsBeforeSkip = (await readFile(gitArgs, 'utf8')).trimEnd().split('\n').length;
  const skipped = await planDeploy({
    repoRoot: repo,
    targetDir: target,
    sha: '0'.repeat(40),
    files: ['helper.mjs'],
    skipGitVerify: true,
  });
  assert.equal(skipped.sha, '0'.repeat(40));
  assert.equal((await readFile(gitArgs, 'utf8')).trimEnd().split('\n').length, invocationsBeforeSkip);

  let cliOut = '';
  let cliErr = '';
  const cliCode = await deployMain([
    '--repo-root', repo,
    '--target-dir', target,
    '--sha', '0'.repeat(40),
    '--files', 'helper.mjs',
    '--dry-run',
    '--skip-git-verify',
  ], {
    out: { write(chunk) { cliOut += chunk; } },
    err: { write(chunk) { cliErr += chunk; } },
  });
  assert.equal(cliCode, 0, cliErr);
  assert.match(cliOut, /dry-run/);
  assert.equal((await readFile(gitArgs, 'utf8')).trimEnd().split('\n').length, invocationsBeforeSkip);
});

test('planDeploy byte-verifies every source against git show blobs at the stamped sha', async () => {
  const { repo, target } = await makeSandbox();
  await writeFile(join(repo, 'helper.mjs'), VALID_MJS);
  await mkdir(join(repo, 'ops/herdr'), { recursive: true });
  await writeFile(join(repo, 'ops/herdr/nested.mjs'), VALID_MJS);

  // Real git worktree, exactly like the clean-worktree test below — never
  // a PATH shim written into the mkdtemp sandbox: inside the Docker L1
  // image /tmp is a noexec tmpfs (docker mounts --tmpfs noexec unless
  // explicitly told otherwise), so no script created there can execute and
  // the shimmed variant of this test failed closed with git_verify_failed.
  // Real git runs from the image rootfs and `git show <sha>:<relpath>`
  // serves the true recorded blobs — a strictly stronger byte verification
  // than the cat-from-worktree shim. The exact argv contract (rev-parse
  // once, then one `show` per file) stays pinned by the test-fixtures shim
  // test above, which executes a committed fixture from the repo tree.
  await execFileAsync('git', ['init', '-q', repo]);
  await execFileAsync('git', ['-C', repo, 'add', 'helper.mjs', 'ops/herdr/nested.mjs']);
  await execFileAsync('git', [
    '-C', repo, '-c', 'user.name=herdr-test', '-c', 'user.email=herdr-test@example.invalid',
    'commit', '-q', '-m', 'init',
  ]);
  const { stdout } = await execFileAsync('git', ['-C', repo, 'rev-parse', 'HEAD']);
  const head = stdout.trim();
  assert.match(head, /^[0-9a-f]{40}$/);

  // A byte-clean worktree passes the per-file provenance check for every
  // source, nested repo-relative paths included.
  const plan = await planDeploy({
    repoRoot: repo, targetDir: target, sha: head, files: ['helper.mjs', 'ops/herdr/nested.mjs'],
  });
  assert.equal(plan.sha, head);
  assert.equal(plan.files.length, 2);

  // The byte comparison is real, not a formality: worktree bytes diverging
  // from the blob recorded at the stamped sha are rejected by the canonical
  // nested repo-relative spelling, never the raw user-supplied path.
  await writeFile(join(repo, 'ops/herdr/nested.mjs'), 'export const answer = 43;\n');
  await assert.rejects(planDeploy({
    repoRoot: repo, targetDir: target, sha: head, files: ['ops/herdr/nested.mjs'],
  }), /git_blob_mismatch:ops\/herdr\/nested\.mjs/);
});

test('planDeploy accepts a clean real git worktree and rejects dirty-modified and untracked sources', async () => {
  const { repo, target } = await makeSandbox();
  await execFileAsync('git', ['init', '-q', repo]);
  await writeFile(join(repo, 'helper.mjs'), VALID_MJS);
  await writeFile(join(repo, 'watcher.sh'), VALID_SH);
  await execFileAsync('git', ['-C', repo, 'add', 'helper.mjs', 'watcher.sh']);
  await execFileAsync('git', [
    '-C', repo, '-c', 'user.name=herdr-test', '-c', 'user.email=herdr-test@example.invalid',
    'commit', '-q', '-m', 'init',
  ]);
  const { stdout } = await execFileAsync('git', ['-C', repo, 'rev-parse', 'HEAD']);
  const sha = stdout.trim();
  assert.match(sha, /^[0-9a-f]{40}$/);

  // A byte-clean worktree passes the per-file provenance check.
  const clean = await planDeploy({
    repoRoot: repo, targetDir: target, sha, files: ['helper.mjs', 'watcher.sh'],
  });
  assert.equal(clean.files.length, 2);

  // rev-parse HEAD still matches, but the modified worktree bytes diverge
  // from the committed blob: the dirty file must not deploy.
  await writeFile(join(repo, 'helper.mjs'), 'export const answer = 43;\n');
  await assert.rejects(planDeploy({
    repoRoot: repo, targetDir: target, sha, files: ['helper.mjs'],
  }), /git_blob_mismatch:helper\.mjs/);

  // Staging the modification does not launder it either: the worktree bytes
  // are still not the bytes recorded at the stamped commit.
  await execFileAsync('git', ['-C', repo, 'add', 'helper.mjs']);
  await assert.rejects(planDeploy({
    repoRoot: repo, targetDir: target, sha, files: ['helper.mjs'],
  }), /git_blob_mismatch:helper\.mjs/);

  // An untracked source has no blob at the stamped sha at all.
  await writeFile(join(repo, 'helper.mjs'), VALID_MJS);
  await writeFile(join(repo, 'untracked.mjs'), VALID_MJS);
  await assert.rejects(planDeploy({
    repoRoot: repo, targetDir: target, sha, files: ['untracked.mjs'],
  }), /git_blob_unreadable:untracked\.mjs/);
});

test('planDeploy rejects traversal, missing files, empty scripts and broken ESM', async () => {
  const { repo, target } = await makeSandbox();
  await writeFile(join(repo, 'good.mjs'), VALID_MJS);
  await writeFile(join(repo, 'empty.sh'), '');
  await writeFile(join(repo, 'broken.mjs'), 'export const = ;\n');
  await writeFile(join(repo, 'secret-outside.mjs'), VALID_MJS);
  // A file outside the repo root that traversal would reach.
  await writeFile(join(dirname(repo), 'outside.mjs'), VALID_MJS);

  const base = { repoRoot: repo, targetDir: target, sha: 'abc1234' };
  await assert.rejects(planDeploy({ ...base, files: ['../outside.mjs'] }), /source_escapes_repo|source_missing/);
  await assert.rejects(planDeploy({ ...base, files: ['/etc/passwd'] }), /source_path_absolute/);
  await assert.rejects(planDeploy({ ...base, files: ['missing.mjs'] }), /source_missing/);
  await assert.rejects(planDeploy({ ...base, files: ['empty.sh'] }), /source_empty/);
  await assert.rejects(planDeploy({ ...base, files: ['broken.mjs'] }), /source_syntax_invalid/);
  await assert.rejects(planDeploy({ ...base, files: ['good.mjs', 'good.mjs'] }), /duplicate_file_name/);
  await assert.rejects(planDeploy({ ...base, files: [] }), /files_required/);
  await assert.rejects(planDeploy({ ...base, sha: 'not-a-sha', files: ['good.mjs'] }), /sha_invalid/);

  // Nested relative paths inside the repo are legitimate and deploy flat.
  await mkdir(join(repo, 'ops/herdr'), { recursive: true });
  await writeFile(join(repo, 'ops/herdr/nested.mjs'), VALID_MJS);
  const plan = await planDeploy({ ...base, files: ['ops/herdr/nested.mjs'] });
  assert.equal(plan.files[0].name, 'nested.mjs');
  assert.equal(plan.files[0].target, join(target, 'nested.mjs'));
});

// --- gitmark.py regression coverage ------------------------------------------

const GITMARK = join(HERE, '../memory-index/gitmark.py');

function runGitmark(args, options = {}) {
  return runFile('python3', [GITMARK, ...args], options);
}

function gitmarkRegression(contractMarks, body) {
  return async () => {
    if (HAS_PYTHON3) {
      await body();
    } else {
      const source = await readFile(GITMARK, 'utf8');
      for (const mark of contractMarks) assert.match(source, mark);
    }
  };
}

async function putGitmarkFile(root, relativePath, content) {
  const file = join(root, relativePath);
  await mkdir(dirname(file), { recursive: true });
  await writeFile(file, content);
}

async function writeGitmarkFixture(root) {
  await putGitmarkFile(root, 'memory/decisions.md',
    '# Owner Decisions\n\nOwner approved the controller design in phase review.\n');
  await putGitmarkFile(root, 'memory/notes.md',
    '# Notes\n\nВеха V2-3 добавляет шину событий и пульт управления.\n');
}

async function waitForFile(file, timeoutMs = 5000) {
  const started = Date.now();
  for (;;) {
    try {
      await stat(file);
      break;
    } catch (error) {
      if (error.code !== 'ENOENT') throw error;
    }
    if (Date.now() - started > timeoutMs) throw new Error(`timeout waiting for ${file}`);
    await new Promise(resolve => setTimeout(resolve, 10));
  }
}

test('gitmark reindex atomically replaces the database while an open reader keeps the old inode', gitmarkRegression([
  /db\.parent \/ f["']\{db\.name\}\.tmp\.\{os\.getpid\(\)\}["']/,
  /PRAGMA journal_mode=WAL/,
  /PRAGMA busy_timeout=5000/,
  /os\.replace\(tmp, db\)/,
], async () => {
  const root = await realpath(await mkdtemp(join(tmpdir(), 'gitmark-atomic-')));
  await writeGitmarkFixture(root);
  await putGitmarkFile(root, 'memory/replace-me.md', '# Replace\n\nalphaunique\n');
  const first = await runGitmark(['index', root, '--json']);
  assert.equal(first.code, 0, first.stderr);

  const db = join(root, '.gitmark', 'index.db');
  const ready = join(root, 'reader-ready');
  const release = join(root, 'reader-release');
  const rowsFile = join(root, 'reader-rows.json');
  const readerScript = `
import json, sqlite3, sys, time
from pathlib import Path
db, ready, release, out = sys.argv[1:5]
con = sqlite3.connect(db)
con.execute('select count(*) from chunks').fetchone()
Path(ready).write_text('ready')
deadline = time.time() + 10
while not Path(release).exists():
    if time.time() > deadline:
        sys.exit(3)
    time.sleep(0.01)
rows = [row[0] for row in con.execute('select text from chunks order by id')]
Path(out).write_text(json.dumps(rows))
con.close()
`;
  const reader = spawn('python3', ['-c', readerScript, db, ready, release, rowsFile], {
    stdio: ['ignore', 'pipe', 'pipe'],
  });
  let readerStdout = '';
  let readerStderr = '';
  reader.stdout.on('data', chunk => { readerStdout += chunk; });
  reader.stderr.on('data', chunk => { readerStderr += chunk; });
  const readerExit = new Promise((resolve, reject) => {
    reader.on('error', reject);
    reader.on('close', code => resolve({ code, stdout: readerStdout, stderr: readerStderr }));
  });

  await waitForFile(ready);
  await putGitmarkFile(root, 'memory/replace-me.md', '# Replace\n\nzzzzzzzzzz\n');
  const second = await runGitmark(['index', root, '--json']);
  assert.equal(second.code, 0, second.stderr);
  await writeFile(release, 'release\n');
  const readerResult = await readerExit;
  assert.equal(readerResult.code, 0, readerResult.stderr);

  // The already-open SQLite handle still reads the old inode. A DROP TABLE
  // rebuild would have mutated that same inode and alphaunique would vanish.
  const oldRows = JSON.parse(await readFile(rowsFile, 'utf8')).join('\n');
  assert.match(oldRows, /alphaunique/);
  assert.equal(oldRows.includes('zzzzzzzzzz'), false);

  // New readers open the replacement and see only the rebuilt content.
  const beta = await runGitmark(['search', root, 'zzzzzzzzzz', '--json']);
  assert.equal(beta.code, 0, beta.stderr);
  assert.equal(JSON.parse(beta.stdout).results[0].path, 'memory/replace-me.md');
  const alpha = await runGitmark(['search', root, 'alphaunique', '--json']);
  assert.equal(alpha.code, 0, alpha.stderr);
  assert.equal(JSON.parse(alpha.stdout).results.length, 0);

  const third = await runGitmark(['index', root, '--json']);
  assert.equal(third.code, 0, third.stderr);
  const indexDirEntries = await readdir(join(root, '.gitmark'));
  assert.deepEqual(indexDirEntries.filter(name => name !== 'index.db'), []);
}));

test('gitmark search catches a missing grams table cleanly', gitmarkRegression([
  /WHERE g\.gram IN \(\{marks\}\)[\s\S]*?except sqlite3\.OperationalError:/,
], async () => {
  const root = await realpath(await mkdtemp(join(tmpdir(), 'gitmark-no-grams-')));
  await writeGitmarkFixture(root);
  const indexed = await runGitmark(['index', root, '--json']);
  assert.equal(indexed.code, 0, indexed.stderr);
  const db = join(root, '.gitmark', 'index.db');
  await execFileAsync('python3', [
    '-c',
    'import sqlite3,sys; con=sqlite3.connect(sys.argv[1]); con.execute("DROP TABLE chunks_grams"); con.commit(); con.close()',
    db,
  ]);

  const result = await runGitmark(['search', root, 'controller design', '--json']);
  assert.equal(result.code, 0, result.stderr);
  assert.equal(JSON.parse(result.stdout).results[0].path, 'memory/decisions.md');
}));

test('gitmark search accepts a query with more than 200 distinct 4-grams', gitmarkRegression([
  /qgrams = sorted\(grams4\(query\)\)\[:200\]/,
], async () => {
  const root = await realpath(await mkdtemp(join(tmpdir(), 'gitmark-qgrams-')));
  await writeGitmarkFixture(root);
  const indexed = await runGitmark(['index', root, '--json']);
  assert.equal(indexed.code, 0, indexed.stderr);

  const tokens = [];
  for (let i = 0; i < 240; i += 1) {
    tokens.push(
      String.fromCharCode(97 + Math.floor(i / 26)) +
      String.fromCharCode(97 + (i % 26)) +
      String.fromCharCode(97 + ((i * 7) % 26)) +
      String.fromCharCode(97 + ((i * 11) % 26)),
    );
  }
  const query = tokens.join(' ');
  const normalized = query.toLowerCase().replace(/\s+/g, ' ');
  const distinct = new Set();
  for (let i = 0; i < normalized.length - 3; i += 1) {
    distinct.add(normalized.slice(i, i + 4));
  }
  assert.ok(distinct.size > 200, `fixture should exceed the qgram cap, got ${distinct.size}`);

  const result = await runGitmark(['search', root, query, '--json']);
  assert.equal(result.code, 0, result.stderr);
  JSON.parse(result.stdout);
}));

test('gitmark cmd_search caps fuzzy qgram bindings at 200 and survives OperationalError', gitmarkRegression([
  /qgrams = sorted\(grams4\(query\)\)\[:200\]/,
  /WHERE g\.gram IN \(\{marks\}\)[\s\S]*?except sqlite3\.OperationalError:/,
], async () => {
  const root = await realpath(await mkdtemp(join(tmpdir(), 'gitmark-qcap-')));
  const db = join(root, 'index.db');
  await writeFile(db, '');

  const tokens = [];
  for (let i = 0; i < 240; i += 1) {
    tokens.push(
      String.fromCharCode(97 + Math.floor(i / 26)) +
      String.fromCharCode(97 + (i % 26)) +
      String.fromCharCode(97 + ((i * 7) % 26)) +
      String.fromCharCode(97 + ((i * 11) % 26)),
    );
  }
  const query = tokens.join(' ');
  const harness = `
import importlib.util, json, sys
from pathlib import Path
gitmark_path, root, db, query, raise_fuzz = sys.argv[1:6]
spec = importlib.util.spec_from_file_location('gitmark_module', gitmark_path)
gm = importlib.util.module_from_spec(spec)
spec.loader.exec_module(gm)
operational_error = gm.sqlite3.OperationalError
class FakeConnection:
    def __init__(self):
        self.fuzz_bind_counts = []
    def execute(self, sql, params=()):
        if 'g.gram IN' in sql:
            self.fuzz_bind_counts.append(len(params))
            if raise_fuzz == '1':
                raise operational_error('boom')
        return iter(())
    def close(self):
        pass
fake = FakeConnection()
original_connect = gm.sqlite3.connect
gm.sqlite3.connect = lambda path: fake
try:
    code, payload = gm.cmd_search(Path(root), Path(db), query, 10, True)
finally:
    gm.sqlite3.connect = original_connect
print(json.dumps({'code': code, 'counts': fake.fuzz_bind_counts, 'payload': payload}))
`;

  for (const raiseFuzz of ['0', '1']) {
    const result = await execFileAsync('python3', [
      '-c', harness, GITMARK, root, db, query, raiseFuzz,
    ]);
    const observed = JSON.parse(result.stdout);
    assert.equal(observed.code, 0);
    assert.deepEqual(observed.counts, [200]);
    assert.deepEqual(observed.payload, { results: [] });
  }
}));

test('gitmark non-json search renders text and an empty query returns no hits', gitmarkRegression([
  /return 0, \{'text':/,
  /if args\.json or args\.cmd != "search":/,
], async () => {
  const root = await realpath(await mkdtemp(join(tmpdir(), 'gitmark-text-')));
  await writeGitmarkFixture(root);
  const indexed = await runGitmark(['index', root, '--json']);
  assert.equal(indexed.code, 0, indexed.stderr);

  const result = await runGitmark(['search', root, 'controller design']);
  assert.equal(result.code, 0, result.stderr);
  assert.equal(result.stdout.trim().startsWith('{'), false);
  assert.match(result.stdout, /memory\/decisions\.md:\d+  score=/);

  const empty = await runGitmark(['search', root, '']);
  assert.equal(empty.code, 0, empty.stderr);
  assert.match(empty.stdout, /no hits/);
}));

test('gitmark secrets scans exactly 2MiB regular files and skips larger or non-regular files', gitmarkRegression([
  /stat\.S_ISREG\(st\.st_mode\)/,
  /st\.st_size > 2 \* 1024 \* 1024/,
], async () => {
  const root = await realpath(await mkdtemp(join(tmpdir(), 'gitmark-secret-size-')));
  const secret = 'ghp' + '_' + 'abcdefghijklmnopqrstuvwxyz012345';
  const bigFile = join(root, 'big.txt');
  const exact = Buffer.alloc(2 * 1024 * 1024, 'a');
  Buffer.from(secret).copy(exact, 0);
  await writeFile(bigFile, exact);

  const exactHit = await runGitmark(['secrets', root, '--json'], { timeout: 5000 });
  assert.equal(exactHit.code, 1, exactHit.stderr);
  assert.equal(JSON.parse(exactHit.stdout).secrets[0].path, 'big.txt');

  const tooLarge = Buffer.alloc(2 * 1024 * 1024 + 1, 'a');
  Buffer.from(secret).copy(tooLarge, 0);
  await writeFile(bigFile, tooLarge);
  const skippedLarge = await runGitmark(['secrets', root, '--json'], { timeout: 5000 });
  assert.equal(skippedLarge.code, 0, skippedLarge.stderr);
  assert.equal(JSON.parse(skippedLarge.stdout).secrets.length, 0);

  await writeFile(bigFile, 'clean\n');
  const fifo = join(root, 'input.fifo');
  const mkfifo = await runFile('mkfifo', [fifo], { timeout: 5000 });
  assert.equal(mkfifo.code, 0, mkfifo.stderr);
  const skippedFifo = await runGitmark(['secrets', root, '--json'], { timeout: 5000 });
  assert.equal(skippedFifo.code, 0, skippedFifo.stderr);
  assert.equal(JSON.parse(skippedFifo.stdout).secrets.length, 0);
}));
