// Comprehensive tests for the unified Herdr Factory Map panel
// (`ops/herdr/app/mods/factory-map/`):
//   - Restored Usage (Overview + Trends + Subscriptions + FinOps + Machines Sparklines)
//   - Restored Sessions (Worker Slots + Active Space + Fleet Agent Sessions)
//   - Integrated scrollable live df3 (Схема | Очередь | Машины | Книга + NeedsYou + Composer + Web ↗)
//   - Strict GPUI runtime contract & flex scroll-chain verification on EVERY view
//   - Real `/bin/sh -n -c` syntax validation on LOCAL_API_SH / LOCAL_ANSWER_SH / LOCAL_*_SH
//   - 0-PII / 0-tailnet-hostname / 0-secret static hygiene scan across factory-map/ and v3/

import test from "node:test";
import assert from "node:assert/strict";
import { execFileSync, spawnSync } from "node:child_process";
import { existsSync } from "node:fs";
import { chmod, mkdir, mkdtemp, readdir, readFile, rm, symlink, writeFile } from "node:fs/promises";
import { registerHooks } from "node:module";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { host } from "./test-fixtures/workspace-host.mjs";
import { PILOT_MODELS } from "./pi-gemini-ultra-telemetry.mjs";
import {
  checkKeysModColon,
  checkModParentImport,
  planAppDeploy,
  stripJsComments,
} from "./deploy-herdr.mjs";
import {
  DF_BIN_REL,
  DF_BOOK_REL,
  DF_SERVE_ENV_REL,
  DF3_BIN_REL,
  DF3_BOOK_REL,
  DF3_SERVE_ENV_REL,
  DF3_WEB_URL,
  DF3_LOCAL_DECIDE_URL,
  DF3_REMOTE_DECIDE_URL,
  LOCAL_DECIDE_SH,
  LOCAL_ANSWER_SH,
  LOCAL_API_SH,
  LOCAL_PUBLIC_ORIGIN_SH,
  LOCAL_REQUEST_SH,
  LOCAL_SCORECARD_SH,
  LOCAL_STATUS_SH,
  PROJECT_REGISTRY,
  actionableSpecReviews,
  buildAnswerPayload,
  buildRequestCommandArgs,
  buildTaskPipeline,
  dagLayers,
  factoryEventsRequest,
  findHerdrTargetForTask,
  groupByProject,
  isExpandedUrl,
  normalizeDf3State,
  normalizeFactoryEvents,
  normalizeFactoryScorecard,
  normalizeRequestParams,
  pickActiveRequest,
} from "./app/mods/factory-map/workspace.js";

const fixtureUrl = new URL("./test-fixtures/workspace-host.mjs", import.meta.url).href;
const modRoot = new URL("./app/mods/", import.meta.url).href;
const repoRoot = fileURLToPath(new URL("../../", import.meta.url));
const factoryMapDir = fileURLToPath(new URL("./app/mods/factory-map/", import.meta.url));
const appDir = fileURLToPath(new URL("./app/", import.meta.url));

const nativeStubSource = `
export * from ${JSON.stringify(fixtureUrl)};
import { div as stubDiv } from ${JSON.stringify(fixtureUrl)};
export const nextCommand = () => {};
export class TextareaState {
  constructor(opts = {}) { this.opts = opts; this.text = ""; }
  static new(opts = {}) { return new TextareaState(opts); }
  value() { return this.text; }
  set_value(v) { this.text = String(v ?? ""); }
}
export const Textarea = { new(state) { return stubDiv().id("textarea").child(state.value()); } };
`;
const nativeStubUrl = `data:text/javascript;base64,${Buffer.from(nativeStubSource, "utf8").toString("base64")}`;

const hooks = registerHooks({
  resolve(id, context, next) {
    if (["herdr", "gpui-base", "gpui-kit"].includes(id) && context.parentURL?.startsWith(modRoot)) {
      return { url: nativeStubUrl, shortCircuit: true };
    }
    return next(id, context);
  },
});
const [{ default: FactoryMap, fetchLiveDf3State, normalizePiGeminiUltra, resolveDf3WebUrl }, { fetchFactoryEvents }, { default: Status }] = await Promise.all([
  import("./app/mods/factory-map/main.js"),
  import("./app/mods/factory-map/df3-view.js"),
  import("./app/mods/df-status/main.js"),
]).finally(() => hooks.deregister());

const SHA_A = "3f2313cb0c648c06fe73818f2df9df74c7947369";
const SHA_B = "16c7fb50eb09703608db5b3de767030a2bcee5c6";

const LIVE_STATUS_JSON = {
  seq: 42,
  at_ms: 1797280656981,
  head: "094c746b2c6d456fd72133898437ff246dcab9128cc4bc5675017dd94be73c09",
  slots: 6,
  free_mib: 26730,
  quota: { "agy/gemini-4-neon": 81, "codex/gpt-6.3-astra": 17 },
  probes: {
    agy: { at_ms: 1797280594816, state: "observed" },
    codex: { at_ms: 1797280593699, state: "observed" },
    devin: { at_ms: 1797280592906, state: "QUOTA_UNAVAILABLE" },
  },
  projects: Object.values(PROJECT_REGISTRY).map((p) => ({
    id: p.id,
    rank: p.rank,
    slots: 2,
    publish: false,
  })),
  requests: [
    { id: "R1", project: "darkfactory", profile: "quick", status: "active", title: "Stopped older task" },
    { id: "R3", project: "darkfactory", profile: "quick", status: "done", title: "Harden provision-cli-homes" },
  ],
  tasks: [
    { id: "T01", project: "darkfactory", request: "R1", profile: "quick", title: "Stopped task", role: "worker", status: "stopped", sha: SHA_B, release: "unverified", priority: 3, rework: 1, deps: null },
    { id: "T03", project: "darkfactory", request: "R3", profile: "quick", title: "Harden provision-cli-homes", role: "worker", status: "done", sha: SHA_A, release: "unverified", priority: 3, rework: 0, deps: null },
  ],
  runs: [
    { id: "df3-worker-t03", task: "T03", role: "worker", provider: "agy", family: "google", status: "ok", verdict: "DONE", sha: SHA_A, detail: "Committed fix" },
    { id: "df3-l1-t03", task: "T03", role: "check", provider: "local", family: "", status: "ok", verdict: "DONE", sha: SHA_A, detail: "" },
    { id: "df3-l2-t03", task: "T03", role: "critic", provider: "codex", family: "openai", status: "ok", verdict: "APPROVE", sha: SHA_A, detail: "" },
  ],
  proofs: [
    { id: "P1", task: "T03", sha: SHA_A, accepted: true, published: false, checks: 1, l2: "df3-l2-t03" },
  ],
  open_questions: [
    { id: "Q1", task: "T01", project: "darkfactory", kind: "decision", text: "Остановить задачу T01?", sha: SHA_B, auto_ms: 0 },
  ],
  queue: null,
};

const LIVE_API_STATE_JSON = {
  At: 1797280700000,
  Writable: true,
  Demo: false,
  Slots: 6,
  Free: 28100,
  Quota: { "agy/gemini-4-neon": 81, "codex/gpt-6.3-astra": 17 },
  Probes: { agy: "observed", codex: "observed", devin: "QUOTA_UNAVAILABLE" },
  Projects: {
    darkfactory: { ID: "darkfactory", Name: "Darkfactory", Rank: 1, Slots: 2, DefaultProfile: "feature" },
    optimization: { ID: "optimization", Name: "Optimization", Rank: 2, Slots: 2, DefaultProfile: "feature" },
  },
  Requests: {
    R1: { ID: "R1", Project: "darkfactory", Profile: "feature", Status: "active", Title: "DAG pipeline", Outcome: "All green", Created: 100 },
  },
  Tasks: {
    T01: { ID: "T01", Request: "R1", Project: "darkfactory", Profile: "feature", Title: "Foundation", Role: "worker", Status: "done", SHA: SHA_A, Priority: 2, Rework: 0, Deps: null },
    T02: { ID: "T02", Request: "R1", Project: "darkfactory", Profile: "feature", Title: "Branch A", Role: "worker", Status: "running", SHA: SHA_A, Priority: 2, Rework: 0, Deps: ["T01"] },
    T03: { ID: "T03", Request: "R1", Project: "darkfactory", Profile: "feature", Title: "Branch B", Role: "worker", Status: "checking", SHA: SHA_A, Priority: 3, Rework: 0, Deps: ["T01"] },
    T04: { ID: "T04", Request: "R1", Project: "darkfactory", Profile: "feature", Title: "Fan-in release", Role: "release", Status: "waiting_deps", SHA: SHA_A, Priority: 1, Rework: 0, Deps: ["T02", "T03"] },
  },
  Runs: {
    "df3-run-t02": { ID: "df3-run-t02", Task: "T02", Role: "worker", Provider: "agy", Model: "gemini-4-neon", Family: "google", Machine: "cloud-worker", Tab: "df3-run-t02", Status: "running", Start: 1797280690000, End: 0, SHA: SHA_A },
  },
  Proofs: {
    P1: { ID: "P1", Task: "T01", SHA: SHA_A, Worker: "w1", L1: "c1", L2: "l2", Files: 2, At: 1797280680000 },
  },
  Questions: {
    Q1: {
      ID: "Q1",
      Task: "T02",
      Project: "darkfactory",
      Kind: "release_confirm",
      Text: "Подтвердить выпуск?",
      SHA: SHA_A,
      Status: "open",
      Options: [
        { Text: "Подтвердить push и deploy", Recommended: true },
        { Text: "Остановить выпуск", Recommended: false },
      ],
    },
  },
  Hosts: {
    "cloud-worker": { Machine: "cloud-worker", Role: "worker", Online: true, CPU: 14.2, Free: 28100, Total: 32088, Disk: 52.4, Load: 0.72, Runs: {} },
    "cloud-hub": { Machine: "cloud-hub", Role: "hub", Online: true, CPU: 3.1, Free: 2400, Total: 4096, Disk: 34.0, Load: 0.15, Runs: {} },
  },
  Queue: [],
};

const USAGE_SNAPSHOT_FIXTURE = {
  ts: Date.now(),
  boardStatus: { ok: true },
  slots: [],
  running: [],
  activeTrees: [],
  finops: {
    totals: {
      spentTodayCostEur: 0.42,
      spentMonthCostEur: 12.85,
      projectedMonthCostEur: 24.5,
      api_spend_usd: 1.35,
      api_spend_eur: 1.24,
      provenance: { source: "bigquery_live", verified_at: "2026-12-15T09:00:00Z" },
      todayProvenance: { source: "vm_uptime_estimate" },
    },
    provenance: {
      apiSpend: { source: "metered_api_log", verified_at: "2026-12-15T09:00:00Z" },
      credits: { source: "manual_snapshot", verified_at: "2026-12-10T00:00:00Z" },
    },
    spendDynamics: {
      avgDailyEur: 0.85,
      projectedMonthEur: 26.35,
      series: [
        { date: "2026-12-13", eur: 0.7 },
        { date: "2026-12-14", eur: 0.9 },
        { date: "2026-12-15", eur: 0.42 },
      ],
    },
    computeVms: [
      { id: "cloud-bb-hub", runningMinutesMonth: 9600, costMonthEur: 3.1, costTodayEur: 0.12 },
      { id: "cloud-bb-worker", state: "running", source: "metered", usageUpdatedAt: Date.now(), activeTasks: 0, runningMinutesMonth: 4200, costMonthEur: 9.75, costTodayEur: 0.3 },
    ],
    cloudCredits: [
      { id: "ai_ultra", label: "Google AI Ultra Cloud Credit", monthlyEur: 35, remainingEur: 22.15 },
      { id: "gcp_welcome", label: "GCP Welcome Credit", totalEur: 260, remainingEur: 240, expires: "2027-03-01" },
    ],
    computeQuotas: [
      { id: "colab_pro_plus", totalUnits: 1006, usedUnits: 120 },
      { id: "cloud_build", totalUnits: 120, usedUnits: 15 },
      { id: "jules_daily", totalUnits: 60, usedUnits: 5 },
      { id: "gdrive_storage", totalUnits: 20, usedUnits: 1.4 },
    ],
  },
  scorecard: {
    hilbert: {
      "24h": { turns: 31, tool_calls: 10, cache_hit_pct: 67, tokens: 222000, api_equivalent_usd: 2.25, pocket_usd: 0.44 },
    },
    // Deliberately stale. No value from this block may enter the native scorecard.
    factory: {
      "24h": { merged: 4, first_pass_pct: 75, avg_rounds: 1.2, median_duration_ms: 420000, tokens: 320000, cache_hit_pct: 82, api_equivalent_usd: 4.5, pocket_usd: 0 },
      "7d": { merged: 19, first_pass_pct: 84, avg_rounds: 1.1, median_duration_ms: 390000, tokens: 1800000, cache_hit_pct: 86, api_equivalent_usd: 22.1, pocket_usd: 0 },
    },
  },
};

const LIVE_SCORECARD = {
  summary_24h: {
    accepted_in_book: 5, intermediate_workers_done: 3, published: 0, first_pass_rate: 0.875,
    tokens_in: 32000, tokens_out: 4000, cost_micro: null,
  },
  summary_7d: {
    accepted_in_book: 15, intermediate_workers_done: 8, published: 2, first_pass_rate: 0,
    tokens_in: 0, tokens_out: 0, cost_micro: 0,
  },
};
const LIVE_EVENTS = {
  next_cursor: "200:1",
  recent_events: [
    { seq: 200, idx: 1, kind: "task_waiting_owner", task: "T02", project: "darkfactory", message: "Approve <release>?" },
    { seq: 200, idx: 0, kind: "task_done", task: "T01", message: "Old activity" },
  ],
};

const HUB_TELEMETRY_FIXTURE = {
  quotas: {
    providers: [
      {
        id: "antigravity",
        label: "Antigravity Ultra",
        status: "ok",
        windows: [
          { label: "Gemini 5h", remPct: 81, usedPct: 19, resetIn: "3h 20m", windowSec: 18000, resetAtMs: Date.now() + 3 * 3600000 },
          { label: "Gemini 7d", remPct: 68, usedPct: 32, resetIn: "4d 5h", windowSec: 7 * 86400, resetAtMs: Date.now() + 4 * 86400000 },
          { label: "Claude/GPT 7d", remPct: 90, usedPct: 10, resetIn: "5d 1h", windowSec: 7 * 86400, resetAtMs: Date.now() + 5 * 86400000 },
        ],
      },
      {
        id: "devin",
        label: "Devin",
        status: "ok",
        windows: [
          { label: "Daily", remPct: 55, usedPct: 45, resetIn: "11h", windowSec: 86400, resetAtMs: Date.now() + 11 * 3600000 },
          { label: "Monthly", remPct: 72, usedPct: 28, resetIn: "16d", windowSec: 30 * 86400, resetAtMs: Date.now() + 16 * 86400000 },
        ],
      },
      {
        id: "codex",
        label: "Codex Pro",
        status: "ok",
        windows: [
          { label: "5h", remPct: 88, usedPct: 12, resetIn: "4h", windowSec: 18000, resetAtMs: Date.now() + 4 * 3600000 },
          { label: "Weekly", remPct: 60, usedPct: 40, resetIn: "3d", windowSec: 7 * 86400, resetAtMs: Date.now() + 3 * 86400000 },
        ],
      },
    ],
  },
  liveHosts: [
    {
      host: "cloud-worker",
      live: true,
      cores: 8,
      uptimeText: "4d 12h",
      loadAvg: "0.72 0.65 0.50",
      cpuPct: 18.4,
      memPct: 24.5,
      memUsedGb: 7.8,
      memTotalGb: 31.4,
      rxBps: 524288,
      txBps: 131072,
      diskPct: 52.0,
      diskUsedGb: 52.0,
      diskTotalGb: 100.0,
      history: { cpu: [10, 15, 22, 18], ram: [20, 22, 24, 24.5], rx: [102400, 524288], tx: [65536, 131072] },
    },
    {
      host: "cloud-hub",
      live: true,
      cores: 2,
      uptimeText: "14d 3h",
      loadAvg: "0.15 0.12 0.10",
      cpuPct: 4.2,
      memPct: 42.0,
      memUsedGb: 1.7,
      memTotalGb: 4.0,
      rxBps: 16384,
      txBps: 8192,
      diskPct: 34.0,
      diskUsedGb: 10.2,
      diskTotalGb: 30.0,
      history: { cpu: [3, 4, 4.2], ram: [40, 41, 42], rx: [8192, 16384], tx: [4096, 8192] },
    },
  ],
  slots: [
    { slot: 1, active: true, taskId: "T02", ctxPct: 34, tokPerSec: 62.5 },
    { slot: 2, active: false },
  ],
  sessions: [
    {
      id: "sess-1",
      role: "CTO",
      space: "CTO",
      host: "cloud-hub",
      harness: "agy",
      model: "gemini-4-neon",
      title: "Unified panel cutover",
      ctxPct: 41,
      totalIn: 410000,
      maxCtx: 1000000,
      cachePct: 87,
      cacheWarm: true,
      ageSec: 18,
      tokPerSec: 74.2,
    },
    {
      id: "sess-2",
      role: "Worker",
      space: "Darkfactory",
      host: "cloud-worker",
      harness: "codex",
      slot: 1,
      taskId: "T02",
      model: "gpt-6.3-astra",
      ctxPct: 28,
      totalIn: 56000,
      maxCtx: 200000,
      cachePct: 91,
      cacheWarm: true,
      ageSec: 45,
    },
  ],
};

const nodes = (el) => (el && typeof el === "object" ? [el, ...(el.kids ?? []).flatMap(nodes)] : []);
const byId = (el, id) => nodes(el).find((n) => n.key === id);
const textOf = (el) => (el && typeof el === "object" ? (el.kids ?? []).map(textOf).join(" ") : String(el ?? ""));
const click = (node, cx = { notify() {}, spawn(fn) { return Promise.resolve(fn({ notify() {} })); } }) =>
  node.events.on_click({}, cx);

function resetHost() {
  host.shared.clear();
  host.actions.length = 0;
  host.execCalls.length = 0;
  host.execImpl = null;
  host.notifications = [];
  host.props = {};
  host.panes = [];
  host.terminals = [];
  host.machines = [{ name: "cloud-worker", layout: "ready" }, { name: "cloud-hub", layout: "ready" }];
  host.spaces = [
    { id: "cto", name: "CTO", machine: "cloud-hub", active: true, tabs: [{ id: "tab-0", name: "Shell", active: true }] },
    {
      id: "sp2238cfdea2b002629c14f78161fcf1dd",
      name: "Darkfactory",
      machine: "cloud-worker",
      tabs: [
        { id: "t-shell", name: "Editor", active: true },
        { id: "t-worker", name: "df3-run-t02" },
      ],
    },
  ];
}

async function listJsFiles(dir) {
  const out = [];
  for (const d of await readdir(dir, { withFileTypes: true })) {
    const p = join(dir, d.name);
    if (d.isDirectory()) out.push(...await listJsFiles(p));
    else if (d.isFile() && /\.(?:m?js)$/.test(d.name)) out.push(p);
  }
  return out;
}

// Static mirror of the deploy-herdr mechanical gate: scans every mod JS file
// with the comment-aware parent-specifier check and keys.json mod-colon commands.
async function checkStaticModTree(root) {
  const modsDir = join(root, "mods");
  const modNames = (await readdir(modsDir, { withFileTypes: true }))
    .filter((d) => d.isDirectory())
    .map((d) => d.name)
    .sort();
  const jsFiles = [];
  for (const name of modNames) jsFiles.push(...await listJsFiles(join(modsDir, name)));
  jsFiles.sort();
  for (const file of jsFiles) {
    checkModParentImport(await readFile(file, "utf8"), file);
  }
  const keysPath = join(root, "keys.json");
  if (existsSync(keysPath)) {
    checkKeysModColon(await readFile(keysPath, "utf8"), modNames);
  }
  return { modNames, jsFiles };
}

test("POSIX sh syntax check (/bin/sh -n -c) passes on ALL df3 shell helpers with zero escaped quotes inside single quotes", () => {
  const scripts = {
    LOCAL_API_SH,
    LOCAL_SCORECARD_SH,
    LOCAL_EVENTS_SH: factoryEventsRequest("101:3").script,
    LOCAL_DECIDE_SH,
    LOCAL_ANSWER_SH,
    LOCAL_STATUS_SH,
    LOCAL_REQUEST_SH,
    LOCAL_PUBLIC_ORIGIN_SH,
  };
  for (const [name, script] of Object.entries(scripts)) {
    assert.equal(typeof script, "string", `${name} must be a string`);
    assert.doesNotMatch(script, /\\'/, `${name} must not contain backslash-escaped single quotes`);
    execFileSync("/bin/sh", ["-n", "-c", script], { stdio: "pipe" });
  }
  // Verify tr octal quote stripping actually strips CR, double quote, and single quote under real /bin/sh.
  const stripped = execFileSync(
    "/bin/sh",
    ["-c", "sed -n 's/^DF3_OWNER_KEY=//p' | head -n 1 | tr -d '\\r\\042\\047'"],
    { input: 'DF3_OWNER_KEY="abc\'123"\r\n', encoding: "utf8" },
  );
  assert.equal(stripped.trim(), "abc123");
});

test("0-PII, 0-tailnet-hostname, 0-secret, and GPUI static hygiene across factory-map/ and v3/", async () => {
  const fmFiles = await listJsFiles(factoryMapDir);
  assert.ok(fmFiles.length >= 4, "expected main.js, df3-model.js, df3-view.js, workspace.js");

  const combinedFm = [];
  for (const file of fmFiles) {
    const src = await readFile(file, "utf8");
    combinedFm.push(src);
    assert.doesNotMatch(src, /svg\(\)\.path\(/, `${file} must pass path directly to svg(path)`);
    assert.doesNotMatch(src, /\.(?:bg|text_color|border_color)\([^)]*["'`]transparent["'`]/, `${file} must use #00000000 instead of transparent`);
    checkModParentImport(src, file);
    assert.doesNotMatch(src, /(?:^|[^.\w])notify\s*\(|\bherdr\.notify\s*\(/m, `${file} must not emit toasts`);
    assert.doesNotMatch(src, /\.ts\.net/i, `${file} must not hardcode raw tailnet hostname`);
    assert.doesNotMatch(src, /@gmail\.com|@yandex\.|@mail\.ru/i, `${file} must not contain personal emails`);
  }
  const { modNames, jsFiles } = await checkStaticModTree(appDir);
  assert.ok(modNames.includes("df-status") && modNames.includes("df-menu") && modNames.includes("new-menu"));
  assert.ok(jsFiles.length >= 20, "expected all mod JS files to be scanned");
  const allFm = combinedFm.join("\n");
  for (const requiredPlaceholder of [
    "__DF_SNAPSHOT_URL__",
    "__DF_CONTROL_ROOM_URL__",
    "__DF_WORKER_HOME__",
    "__DF_DF3_WEB_URL__",
  ]) {
    assert.equal(allFm.includes(requiredPlaceholder), true, `missing required 0-PII placeholder ${requiredPlaceholder}`);
  }
  assert.equal(allFm.includes("__DF3_WEB_URL__"), false, "legacy unexpandable __DF3_WEB_URL__ placeholder must not remain");

  // Also scan tracked files under v3/ for personal emails or real tailnet hostnames.
  const trackedV3 = execFileSync("git", ["-C", repoRoot, "ls-files", "v3/"], { encoding: "utf8" })
    .split("\n")
    .filter(Boolean);
  assert.ok(trackedV3.length > 0);
  for (const rel of trackedV3) {
    const content = await readFile(join(repoRoot, rel), "utf8");
    assert.doesNotMatch(content, /\.tail[0-9a-f]+\.ts\.net/i, `${rel} leaks raw tailnet hostname`);
    assert.doesNotMatch(content, /@gmail\.com|@yandex\.|@mail\.ru/i, `${rel} leaks personal email`);
  }
});

test("self-contained mod helper copies byte-match canonical files and keys.json has zero mod-colon commands", async () => {
  for (const [copy, canonical] of [
    ["mods/df-status/quote.js", "mods/df-menu/quote.js"],
    ["mods/df-status/df3-model.js", "mods/factory-map/df3-model.js"],
    ["mods/df-status/df3-view.js", "mods/factory-map/df3-view.js"],
    ["mods/new-menu/roles.js", "mods/spaces/roles.js"],
  ]) {
    const [copyBytes, canonicalBytes] = await Promise.all([
      readFile(join(appDir, copy)),
      readFile(join(appDir, canonical)),
    ]);
    assert.ok(Buffer.isBuffer(copyBytes) && Buffer.isBuffer(canonicalBytes));
    assert.ok(copyBytes.equals(canonicalBytes), `${copy} must byte-match ${canonical}`);
  }
  const modNames = (await readdir(join(appDir, "mods"), { withFileTypes: true }))
    .filter((d) => d.isDirectory())
    .map((d) => d.name);
  const keys = JSON.parse(await readFile(join(appDir, "keys.json"), "utf8"));
  checkKeysModColon(keys, modNames);
  // Built-in parameterized Herdr commands and dot-notation mod commands stay legal.
  checkKeysModColon({
    global: { a: "space.select:1", b: "pane.go:left", c: "layout.toggle:sidebar", d: "mod.open:picker" },
    terminal: { e: "send:\u0017", f: "df-status.quote" },
  }, modNames);
});

test("stripJsComments removes comments without corrupting strings/templates or fusing tokens", () => {
  const source = [
    'const url = "http://example.test/*keep*/"; // trailing',
    "const single = '/* keep */ // keep'; /* block */",
    "const tpl = `line // keep /* keep */ ${1 /*gone*/ + 2}`;",
    'let a = 1; /* fused? */let b = 2;',
    'import { x } from /* helper */ "../other/x.js";',
  ].join("\n");
  const stripped = stripJsComments(source);
  assert.ok(stripped.includes('"http://example.test/*keep*/"'));
  assert.ok(stripped.includes("'/* keep */ // keep'"));
  assert.ok(stripped.includes("`line // keep /* keep */"));
  assert.ok(stripped.includes("let a = 1;  let b = 2;"));
  assert.equal(stripped.includes("trailing"), false);
  assert.equal(stripped.includes("/* block */"), false);
  assert.equal(stripped.includes("gone"), false);
  assert.match(stripped, /from\s+"\.\.\/other\/x\.js"/);
  // Comments alone never trigger the parent-import gate.
  checkModParentImport('// import { x } from "../other/x.js";\n/* from "../y.js" */\nexport const ok = 1;\n', "mods/a/main.js");
});

test("stripJsComments handles regex literals, escaped strings, ECMAScript line terminators, nested templates and real mod files", async () => {
  const regexFalsePositive = "const re = /'/;\n/* import { x } from \"../other/x.js\" */\nexport const ok = 1;\n";
  checkModParentImport(regexFalsePositive, "mods/a/main.js");
  const strippedNoFalsePositive = stripJsComments(regexFalsePositive);
  assert.equal(strippedNoFalsePositive.includes("../other/x.js"), false);
  assert.ok(strippedNoFalsePositive.includes("export const ok = 1;"));

  const escapedSource = String.raw`const a = "a\"//keep";
const b = 'a\'/*keep*/';
const c = "\\";`;
  assert.equal(stripJsComments(escapedSource), escapedSource);
  assert.ok(stripJsComments(escapedSource).includes("//keep"));
  assert.ok(stripJsComments(escapedSource).includes("/*keep*/"));

  assert.ok(stripJsComments("const re = /[/*]/;").includes("/[/*]/"));

  const multiline = stripJsComments("const a = 1; /* a\nb */ const b = 2;\n");
  assert.equal(multiline.includes("a\nb"), false);
  assert.match(multiline, /const a = 1;\s+const b = 2;/);

  for (const terminator of ["\u2028", "\u2029"]) {
    const strippedComment = stripJsComments(`// comment${terminator}const x = 1;`);
    assert.equal(strippedComment.includes(terminator), true);
    assert.ok(strippedComment.includes("const x = 1;"));
    assert.equal(strippedComment.includes("comment"), false);
  }

  const nestedTemplate = stripJsComments("const t = `a ${(() => { /* gone */ return { b: 1 }; })()} // keep`;");
  assert.equal(nestedTemplate.includes("gone"), false);
  assert.ok(nestedTemplate.includes("`a ${"));
  assert.ok(nestedTemplate.includes("return { b: 1 }; })()} // keep`;"));

  const df3ModelPath = join(factoryMapDir, "df3-model.js");
  const df3ModelSource = await readFile(df3ModelPath, "utf8");
  const df3ModelStripped = stripJsComments(df3ModelSource);
  assert.ok(df3ModelStripped.length > 0);
  assert.ok(df3ModelStripped.includes("export const DF3_LOCAL_ANSWER_URL"));
  checkModParentImport(df3ModelSource, df3ModelPath);
  const syntax = spawnSync(process.execPath, ["--input-type=module", "--check", "-"], {
    input: df3ModelStripped,
    encoding: "utf8",
  });
  assert.equal(syntax.status, 0, syntax.stderr);
});

test("comment-aware mod gate rejects parent imports and mod-colon keys in both planAppDeploy and static scan", async (t) => {
  const sandbox = await mkdtemp(join(tmpdir(), "herdr-mod-gate-"));
  t.after(() => rm(sandbox, { recursive: true, force: true }));
  const repo = join(sandbox, "repo");
  const app = join(repo, "app");
  const target = join(sandbox, "target");
  await mkdir(join(app, "mods/demo"), { recursive: true });
  await writeFile(join(app, "keys.json"), JSON.stringify({ global: {}, terminal: {} }));
  const plan = () => planAppDeploy({
    repoRoot: repo,
    appSubdir: "app",
    targetDir: target,
    sha: "0".repeat(40),
    skipGitVerify: true,
  });
  const endsWithPath = (relPath) => (error) => error instanceof Error &&
    error.message.startsWith("mod_parent_import:") && error.message.endsWith(relPath);

  const parentCases = [
    ['from "../other/x.js"', 'mods/demo/main.js', 'import { thing } from "../other/x.js";\nexport const ok = true;\n'],
    ['side-effect import', 'mods/demo/main.js', 'import "../df-menu/quote.js";\nexport const ok = true;\n'],
    ['spaceless import', 'mods/demo/main.js', 'import{quoteSelectionIntoTerminal}from"../df-menu/quote.js";\nexport const ok = true;\n'],
    ['comment-separated import', 'mods/demo/main.js', 'import { thing } from /* helper */ "../other/x.js";\nexport const ok = true;\n'],
    ['dynamic import', 'mods/demo/main.js', 'export const load = () => import(/* c */ "../other/x.js");\n'],
    ['export from', 'mods/demo/main.js', 'export { thing } from "../other/x.js";\n'],
    ['regex character class with block-comment opener', 'mods/demo/main.js', 'const re = /[/*]/;\nimport { x } from "../other/x.js";\n'],
    ['regex character class with line-comment opener', 'mods/demo/main.js', 'const re = /[//]/; import { x } from "../other/x.js";\n'],
    ['regex containing double quote', 'mods/demo/main.js', 'const re = /"/;\nimport { x } from /* helper */ "../other/x.js";\n'],
    ['regex inside template expression', 'mods/demo/main.js', 'const s = `${/[/*]/}`;\nimport { x } from "../other/x.js";\n'],
    ['U+2028 terminates line comment', 'mods/demo/main.js', '// comment\u2028import { x } from "../other/x.js";\n'],
    ['U+2029 terminates line comment', 'mods/demo/main.js', '// comment\u2029import { x } from "../other/x.js";\n'],
    ['single-quoted parent import', 'mods/demo/main.js', "import { x } from '../other/x.js';\nexport const ok = true;\n"],
    ['backtick dynamic import', 'mods/demo/main.js', 'export const load = () => import(`../other/x.js`);\n'],
    ['nested mod helper file', 'mods/demo/sub/helper.mjs', 'import { x } from "../other/x.js";\n'],
  ];
  for (const [label, relPath, source] of parentCases) {
    await writeFile(join(app, "mods/demo/main.js"), "export const ok = true;\n");
    await mkdir(dirname(join(app, relPath)), { recursive: true });
    await writeFile(join(app, relPath), source);
    const reject = endsWithPath(relPath);
    await assert.rejects(plan(), reject, `planAppDeploy must reject ${label}`);
    await assert.rejects(checkStaticModTree(app), reject, `static scan must reject ${label}`);
  }

  // keys.json mod-colon command rejected by both deploy plan and static scan.
  await rm(join(app, "mods/demo/sub"), { recursive: true, force: true });
  await writeFile(join(app, "mods/demo/main.js"), "export const ok = true;\n");
  await mkdir(join(app, "mods/df-status"), { recursive: true });
  await writeFile(join(app, "mods/df-status/main.js"), "export const ok = true;\n");
  await writeFile(join(app, "keys.json"), JSON.stringify({
    global: { "alt-x": "draft-guard.safe-close-tab" },
    terminal: { "alt-q": "df-status:quote" },
  }));
  const endsWithKeys = (error) => error instanceof Error && error.message === "mod_colon_command:df-status:quote";
  await assert.rejects(plan(), endsWithKeys, "planAppDeploy must reject mod-colon keys.json action");
  await assert.rejects(checkStaticModTree(app), endsWithKeys, "static scan must reject mod-colon keys.json action");
});

test("normalizes both df3 status --json and /api/state?mode=live identically and picks R3 over stale R1", () => {
  const fromStatus = normalizeDf3State(LIVE_STATUS_JSON, "book_status");
  assert.equal(fromStatus.projects.length, 9);
  assert.equal(pickActiveRequest(fromStatus)?.id, "R3");
  const pipe = buildTaskPipeline(fromStatus.tasks.find((t) => t.id === "T03"), fromStatus);
  assert.deepEqual(pipe.map((s) => s.status), ["done", "done", "done", "done"]);
  assert.equal(fromStatus.openQuestions.length, 1);
  assert.equal(fromStatus.openQuestions[0].options.length, 2);

  const fromApi = normalizeDf3State(LIVE_API_STATE_JSON, "api_local");
  assert.equal(fromApi.projects.length, 9);
  assert.equal(fromApi.hosts.find((h) => h.id === "cloud-worker")?.totalMiB, 32088);
  assert.equal(fromApi.hosts.find((h) => h.id === "cloud-hub")?.online, true);
  assert.equal(fromApi.hosts.find((h) => h.id === "cloud-brain")?.hasSample, false);
  assert.deepEqual(
    dagLayers(fromApi.tasks).map((col) => col.map((t) => t.id)),
    [["T01"], ["T02", "T03"], ["T04"]],
  );
  assert.equal(groupByProject(fromApi).length, 9);
  assert.equal(fromApi.probes.find((p) => p.provider === "devin")?.state, "QUOTA_UNAVAILABLE");
});

test("fetchLiveDf3State tries loopback /api/state first, falls back to df3 status, and supports expanded HTTPS", async (t) => {
  resetHost();
  let call = 0;
  host.execImpl = async (_cmd, args, opts) => {
    call++;
    assert.equal(opts.on, "cloud-worker");
    if (call === 1) {
      assert.match(args[1], /127\.0\.0\.1:7313\/api\/state\?mode=live/);
      return { code: 7, stdout: "", stderr: "serve down" };
    }
    assert.match(args[1], /dfc.*status --book "\$BOOK" --json/);
    assert.doesNotMatch(args[1], /--write/);
    return { code: 0, stdout: JSON.stringify(LIVE_STATUS_JSON), stderr: "" };
  };
  const state = await fetchLiveDf3State();
  assert.equal(state.source, "book_status");
  assert.equal(state.proofs[0].id, "P1");
  assert.equal(host.execCalls.length, 2);

  // Expanded HTTPS mode with ownerKey
  const origFetch = globalThis.fetch;
  t.after(() => { globalThis.fetch = origFetch; });
  let gotAuth = "";
  let gotUrl = "";
  globalThis.fetch = async (url, opts) => {
    gotUrl = String(url);
    gotAuth = opts?.headers?.Authorization ?? "";
    return { ok: true, json: async () => LIVE_API_STATE_JSON };
  };
  const httpsState = await fetchLiveDf3State({
    ownerKey: "secret-owner-key-32-chars-minimum-value",
    webUrl: "https://worker.example.test:7313",
  });
  assert.equal(httpsState.source, "api_https");
  assert.equal(gotUrl, "https://worker.example.test:7313/api/state?mode=live");
  assert.equal(gotAuth, "Bearer secret-owner-key-32-chars-minimum-value");
});

test("isExpandedUrl, fetchLiveDf3State, answerQuestion, and resolveDf3WebUrl strictly reject cleartext http:// URLs", async (t) => {
  resetHost();
  for (const good of [
    "https://worker.example.test:7313",
    "https://worker.example.test/",
    "HTTPS://WORKER.EXAMPLE.TEST:8443",
  ]) {
    assert.equal(isExpandedUrl(good), true, `expected HTTPS URL accepted: ${good}`);
  }
  for (const bad of [
    "",
    "__DF_DF3_WEB_URL__",
    "http://worker.example.test:7313",
    "HTTP://worker.example.test:7313",
    "http://127.0.0.1:7313",
    "javascript:alert(1)",
    "https://user:pass@worker.example.test:7313",
    "https://",
  ]) {
    assert.equal(isExpandedUrl(bad), false, `expected non-HTTPS/unsafe URL rejected: ${bad}`);
  }

  const origFetch = globalThis.fetch;
  t.after(() => { globalThis.fetch = origFetch; });
  let fetchCalled = false;
  globalThis.fetch = async () => {
    fetchCalled = true;
    throw new Error("must never send Bearer over cleartext HTTP");
  };

  const execLog = [];
  host.execImpl = async (_cmd, args) => {
    execLog.push(args);
    if (args[1]?.includes("DF3_PUBLIC_ORIGIN")) {
      return { code: 0, stdout: "http://insecure.example.test:7313\n", stderr: "" };
    }
    if (args[1]?.includes("/api/answer")) {
      return { code: 0, stdout: "", stderr: "" };
    }
    return { code: 0, stdout: JSON.stringify(LIVE_API_STATE_JSON), stderr: "" };
  };

  // fetchLiveDf3State must refuse http:// and never leak Bearer to globalThis.fetch
  const fallbackState = await fetchLiveDf3State({
    ownerKey: "secret-owner-key-32-chars-minimum-value",
    webUrl: "http://worker.example.test:7313",
  });
  assert.equal(fetchCalled, false, "fetch must never be called with cleartext http:// URL");
  assert.equal(fallbackState.source, "api_local");

  // answerQuestion must also refuse http:// and route over cloud-worker loopback instead
  const view = new FactoryMap();
  view.init();
  view.df3.ownerKey = "secret-owner-key-32-chars-minimum-value";
  view.df3.webUrl = "http://worker.example.test:7313";
  view.df3.state = normalizeDf3State(LIVE_API_STATE_JSON, "api_local");
  const okAns = await view.df3.answerQuestion(view.df3.state.openQuestions[0], 0, "Подтвердить push и deploy");
  assert.equal(okAns, true);
  assert.equal(fetchCalled, false, "answerQuestion must never POST Bearer over cleartext http://");
  assert.ok(execLog.some((args) => args[1]?.includes("127.0.0.1:7313/api/answer")));

  // resolveDf3WebUrl must reject both explicit http:// and http:// from serve.env
  const resolved = await resolveDf3WebUrl({ webUrl: "http://worker.example.test:7313" });
  assert.equal(resolved, null);
});

test("unified panel defaults to Usage, shows [Usage | df3 | Sessions] + Web ↗, and renders all views cleanly", async () => {
  resetHost();
  host.shared.set("df.telemetry", HUB_TELEMETRY_FIXTURE);
  const view = new FactoryMap();
  view.init();
  view.snap = USAGE_SNAPSHOT_FIXTURE;
  view.df3.state = normalizeDf3State(LIVE_API_STATE_JSON, "api_local");

  // 1. Default tab MUST be Usage ("fleet") with Subscriptions + FinOps + Machines Sparklines
  assert.equal(view.tab, "fleet");
  const usageTree = view.render();
  assert.ok(byId(usageTree, "seg-fleet"), "missing Usage tab");
  assert.ok(byId(usageTree, "seg-df3"), "missing Book tab");
  assert.equal(textOf(byId(usageTree, "seg-df3")).trim(), "Book");
  assert.ok(byId(usageTree, "seg-sessions"), "missing Sessions tab");
  assert.ok(byId(usageTree, "df3-web-btn"), "missing top-bar Web ↗ button");
  assert.ok(byId(usageTree, "toggle-expand"), "missing expand button");
  assert.match(textOf(usageTree), /Subscriptions.*Antigravity Ultra.*FinOps.*€12\.85.*Machines.*cloud-worker.*Download.*Upload/);

  // 1b. Usage -> Trends subview
  click(byId(usageTree, "usage-view-trends"));
  assert.equal(view.usageView, "trends");
  const trendsTree = view.render();
  assert.match(textOf(trendsTree), /Pace overview/);

  // 2. Switch to Sessions tab
  click(byId(usageTree, "seg-sessions"));
  assert.equal(view.tab, "sessions");
  const sessTree = view.render();
  assert.match(textOf(sessTree), /WORKER SLOTS.*ACTIVE SPACE · CTO.*ALL FLEET AGENT SESSIONS \(2\).*Unified panel cutover/);

  // 3. Switch to df3 tab -> all 4 subtabs (Схема, Очередь, Машины, Книга)
  click(byId(sessTree, "seg-df3"));
  assert.equal(view.tab, "df3");
  view.expanded = true;
  const schemaTree = view.render();
  assert.match(textOf(schemaTree), /T01.*T02.*T03.*T04/);
  assert.match(textOf(schemaTree), /Worker.*L1.*L2.*Proof/);

  // Clicking active task T02 focuses its real Herdr terminal tab in Darkfactory Space
  click(byId(schemaTree, "schema-task-T02"));
  assert.deepEqual(host.actions.slice(-2), [
    ["space.select", { id: "sp2238cfdea2b002629c14f78161fcf1dd" }],
    ["tab.select", { id: "t-worker" }],
  ]);

  // Direct live pane focus check
  host.terminals = [{ address: "cloud-worker/t9", name: "df3-run-t02", state: "live", labels: { "darkfactory.task": "T02" } }];
  host.panes = [{ terminal: "cloud-worker/t9", pane: "p1" }];
  assert.deepEqual(
    findHerdrTargetForTask(view.df3.state.tasks.find((t) => t.id === "T02"), view.df3.state, host.spaces, host.terminals, host.panes),
    { kind: "pane", terminal: "cloud-worker/t9", spaceId: "sp2238cfdea2b002629c14f78161fcf1dd" },
  );

  // Queue subtab
  click(byId(schemaTree, "tab-queue"));
  assert.equal(view.df3.subtab, "queue");
  const queueTree = view.render();
  for (const pid of Object.keys(PROJECT_REGISTRY)) {
    assert.ok(byId(queueTree, `queue-project-${pid}`), `missing project group ${pid}`);
  }

  // Machines subtab
  click(byId(queueTree, "tab-machines"));
  const machTree = view.render();
  assert.match(textOf(machTree), /cloud-worker.*CPU 14%.*RAM 28100\/32088 MiB.*Disk 52%/);
  assert.match(textOf(machTree), /agy\/gemini-4-neon.*81%/);
  assert.match(textOf(machTree), /codex\/gpt-6\.3-astra.*17%/);
  assert.match(textOf(machTree), /devin.*Нет квоты/);

  // Book subtab
  click(byId(machTree, "tab-book"));
  const bookTree = view.render();
  assert.match(textOf(bookTree), /Q1.*Подтвердить выпуск/);
  assert.match(textOf(bookTree), /P1.*T01/);
  assert.ok(byId(bookTree, "answer-Q1-0"));
  assert.ok(byId(bookTree, "answer-Q1-1"));

  // Web ↗ button: resolves DF3_PUBLIC_ORIGIN from serve.env when __DF_DF3_WEB_URL__ is unexpanded
  assert.equal(DF3_WEB_URL, "__DF_DF3_WEB_URL__");
  host.execImpl = async (_cmd, args) => {
    if (args[1]?.includes("DF3_PUBLIC_ORIGIN")) {
      return { code: 0, stdout: "https://worker.example.test:7313\n", stderr: "" };
    }
    return { code: 0, stdout: "", stderr: "" };
  };
  const resolved = await resolveDf3WebUrl();
  assert.equal(resolved, "https://worker.example.test:7313/");
  const webTasks = [];
  click(byId(bookTree, "df3-web-btn"), {
    notify() {},
    spawn(fn) { webTasks.push(Promise.resolve(fn({ notify() {} }))); },
  });
  await Promise.all(webTasks);
  assert.equal(host.execCalls.at(-1)[1].at(-1), "https://worker.example.test:7313/");
});

function piSample(at) {
  const counts = (n) => ({ requests: n, input: 10 * n, cacheRead: 4 * n, output: 2 * n });
  const bucket = (scale) => ({
    ...counts(10 * scale), byModel: Object.fromEntries(PILOT_MODELS.map((name, i) => [name, counts((i + 1) * scale)])),
  });
  return {
    id: "pi-gemini-ultra", label: "Pi · Gemini Ultra", provider: "google-ai-ultra", collectedAtMs: at,
    oauth: { status: "connected", hasRefresh: true, expiresAtMs: at + 3_600_000 },
    observedStartIso: "2026-12-17T00:00:00.000Z", pilotEndIso: "2027-01-09T00:00:00Z", daysLeft: 22,
    rateLimitState: "OK", rateLimitUntilMs: null, today: bucket(1), pilot: bucket(3),
  };
}

const piText = (view) => textOf(byId(view.render(), "pi-gemini-ultra-card"));
const piResult = (sample) => ({ code: 0, stdout: JSON.stringify(sample) });

test("Pi validator rejects partial metrics, unbounded deadlines and far-future worker clocks", () => {
  const now = Date.UTC(2026, 11, 18);
  const sample = piSample(now);
  assert.deepEqual(normalizePiGeminiUltra(sample, now), sample);
  assert.ok(normalizePiGeminiUltra(piSample(now + 60_000), now));
  for (const raw of [
    null, {}, [], piSample(now + 60_001), { ...sample, collectedAtMs: NaN }, { ...sample, id: "other" },
    { ...sample, oauth: null }, { ...sample, oauth: { status: "connected", hasRefresh: true } },
    { ...sample, oauth: { ...sample.oauth, expiresAtMs: Infinity } },
    { ...sample, oauth: { ...sample.oauth, status: "unknown" } }, { ...sample, oauth: { ...sample.oauth, hasRefresh: 1 } },
    { ...sample, daysLeft: -1 }, { ...sample, daysLeft: Infinity }, { ...sample, rateLimitState: "unknown" },
    { ...sample, rateLimitUntilMs: now }, { ...sample, rateLimitState: "429 Exhausted" },
    { ...sample, rateLimitState: "429 Exhausted", rateLimitUntilMs: "later" },
    { ...sample, today: null }, { ...sample, today: { ...sample.today, cacheRead: -1 } },
    { ...sample, pilot: { ...sample.pilot, requests: "2" } }, { ...sample, pilot: { ...sample.pilot, byModel: {} } },
    { ...sample, today: { ...sample.today, byModel: { ...sample.today.byModel, [PILOT_MODELS[2]]: { input: 1 } } } },
  ]) assert.equal(normalizePiGeminiUltra(raw, now), null);
});

test("Pi renders full-width with compact units, hides dead OpenCode Go and zero-activity models, and keeps active OpenCode Go on its own row", async (t) => {
  resetHost();
  const now = Date.UTC(2026, 11, 18);
  t.mock.method(Date, "now", () => now);
  const deadOpencode = { id: "opencode", label: "OpenCode Go", status: "http_403", windows: [] };
  const bogus = { id: "pi-gemini-ultra", status: "ok", label: "bogus quota", windows: [{ label: "5h", remPct: 99 }] };
  host.shared.set("df.telemetry", { quotas: { providers: [deadOpencode, bogus] } });
  const view = new FactoryMap();
  view.init();
  const compactText = (node) => textOf(node).trim().replace(/\s+/g, " ");
  const sample = piSample(now);
  sample.today = {
    requests: 0, input: 0, cacheRead: 0, output: 0,
    byModel: Object.fromEntries(PILOT_MODELS.map((name) => [name, { requests: 0, input: 0, cacheRead: 0, output: 0 }])),
  };
  sample.pilot = {
    requests: 1187, input: 12_635_083, cacheRead: 110_598_995, output: 1_951_701,
    byModel: Object.fromEntries(PILOT_MODELS.map((name) => [
      name,
      name === "gemini-4-neon"
        ? { requests: 1187, input: 12_635_083, cacheRead: 110_598_995, output: 1_951_701 }
        : { requests: 0, input: 0, cacheRead: 0, output: 0 },
    ])),
  };
  host.execImpl = () => piResult(sample);
  await view.refreshPiGeminiUltra();
  assert.deepEqual(host.execCalls, [["node", ["__DF_WORKER_HOME__/.local/bin/pi-gemini-ultra-telemetry.mjs"],
    { on: "cloud-worker", timeout: 10000 }]]);
  const tree = view.render();
  const card = byId(tree, "pi-gemini-ultra-card");
  assert.doesNotMatch(textOf(tree), /OpenCode Go|no active Go plan|bogus quota/);
  assert.doesNotMatch(textOf(card), /%|NaN|undefined|carbon|hydrogen|flash-lite|helium|12635083/);
  assert.match(compactText(card), /Pi · Gemini Ultra 22d · Jan 9 '27 OAuth OK/);
  assert.match(compactText(card), /Today \(UTC\) 0 reqs 0 tok in 0 cache 0 out 0 no runs today/);
  assert.match(compactText(card), /Pilot 1,187 reqs 125\.2M tok in 12\.6M cache 110\.6M out 2\.0M neon 1,187 reqs/);

  // Active OpenCode Go stays intact on its own full-width row above Pi · Gemini Ultra.
  const activeOpencode = { id: "opencode", label: "OpenCode Go", status: "ok", windows: [
    { label: "Monthly", remPct: 62 }, { label: "5h", remPct: 37, resetIn: "1h" }, { label: "Weekly", remPct: 45 },
  ] };
  host.shared.set("df.telemetry", { quotas: { providers: [activeOpencode, bogus] } });
  const activeTree = view.render();
  const original = "OpenCode Go 5h 1h 37% 7d 45% 30d 62%";
  assert.ok(compactText(activeTree).includes(original));
  assert.equal(textOf(activeTree).match(/OpenCode Go/g).length, 1);

  // Free Devin plan auto-hides so Codex Pro takes full width; paid Devin Pro automatically reappears.
  const freeDevin = { id: "devin", label: "Devin Free", status: "ok", plan: "Free", windows: [{ label: "Devin Daily", remPct: 100 }] };
  const codexOk = { id: "codex", label: "Codex Pro", status: "ok", windows: [{ label: "Weekly", remPct: 33 }] };
  host.shared.set("df.telemetry", { quotas: { providers: [freeDevin, codexOk] } });
  const freeTree = view.render();
  assert.doesNotMatch(textOf(freeTree), /Devin Free|Devin Pro|Devin Daily/);
  assert.match(textOf(freeTree), /Codex Pro/);
  const proDevin = { id: "devin", label: "Devin Pro", status: "ok", plan: "Pro", windows: [{ label: "Devin Daily", remPct: 80 }] };
  host.shared.set("df.telemetry", { quotas: { providers: [proDevin, codexOk] } });
  assert.match(textOf(view.render()), /Devin Pro.*80%/);

  // Multi-model breakdown shows only active short names with request + compact token summary.
  host.execImpl = () => piResult(piSample(now));
  await view.refreshPiGeminiUltra();
  const multiCard = byId(view.render(), "pi-gemini-ultra-card");
  for (const shortName of ["neon", "carbon", "hydrogen", "flash-lite", "helium"]) {
    assert.equal(textOf(multiCard).split(shortName).length, 3);
  }
  host.shared.set("df.telemetry", null);
  assert.equal(piText(view), textOf(multiCard), "the worker sample renders independently of hub availability");
});

test("Pi rechecks OAuth and 429 on every render across failed polls, stale boundaries, outage and recovery", async (t) => {
  resetHost();
  const start = Date.UTC(2026, 11, 18);
  let now = start;
  t.mock.method(Date, "now", () => now);
  const view = new FactoryMap();
  view.init();
  const activeOrConnected = /OAuth OK|429 Exhausted/;
  for (const ttl of [30_000, 180_000]) {
    now = start;
    const sample = piSample(start);
    sample.oauth.expiresAtMs = start + ttl;
    sample.rateLimitState = "429 Exhausted";
    sample.rateLimitUntilMs = start + ttl;
    host.execImpl = () => piResult(sample);
    await view.refreshPiGeminiUltra();
    assert.match(piText(view), /429 Exhausted/);
    assert.doesNotMatch(piText(view), /OAuth expired/);
    now = start + ttl - 1;
    for (const fail of [
      () => { throw Error("offline"); }, () => ({ code: 1, stdout: JSON.stringify(piSample(now)) }),
      () => ({ code: 0, stdout: "{" }), () => piResult({}), () => piResult(piSample(now + 60_001)),
    ]) {
      host.execImpl = fail;
      await view.refreshPiGeminiUltra();
      assert.match(piText(view), /429 Exhausted/);
      assert.doesNotMatch(piText(view), /OAuth expired/);
    }
    if (ttl > 120_000) assert.match(piText(view), /stale/);
    now++;
    assert.doesNotMatch(piText(view), activeOrConnected);
    assert.match(piText(view), ttl < 120_000 ? /OAuth expired OK/ : /stale OAuth expired/);
    now = start + 120_000;
    assert.doesNotMatch(piText(view), /stale/);
    now++;
    assert.match(piText(view), /stale/);
    now = start + 600_000;
    assert.match(piText(view), /stale OAuth expired/);
    assert.doesNotMatch(piText(view), activeOrConnected);
  }
  const longLived = { ...piSample(start), rateLimitState: "429 Exhausted", rateLimitUntilMs: start + 900_000 };
  host.execImpl = () => piResult(longLived);
  await view.refreshPiGeminiUltra();
  assert.match(piText(view), /stale 429 Exhausted/);
  assert.doesNotMatch(piText(view), /OAuth expired/);
  host.execImpl = () => { throw Error("timeout"); };
  for (now of [start + 600_001, start - 60_001]) {
    await view.refreshPiGeminiUltra();
    assert.match(piText(view), /telemetry stale \/ unavailable/);
    assert.doesNotMatch(piText(view), /OAuth|429 Exhausted|reqs/);
  }
  now = start + 700_000;
  host.execImpl = () => piResult(piSample(now));
  await view.refreshPiGeminiUltra();
  assert.match(piText(view), /OAuth OK/);
  assert.doesNotMatch(piText(view), /stale|unavailable|OAuth expired/);
});

test("Codex Pro renders cold errors, cached tiles and the separate timeout channel without reviving other quotas", () => {
  resetHost();
  const view = new FactoryMap();
  view.init();
  const good = HUB_TELEMETRY_FIXTURE.quotas.providers.find((pr) => pr.id === "codex");
  const error = { ...good, windows: [], status: "error" };
  const setProviders = (...providers) => host.shared.set("df.telemetry", { quotas: { providers } });
  setProviders({ ...error, status: "invalid_windows" });
  assert.match(textOf(view.render()), /Codex Pro invalid_windows/);
  for (const staleTicks of [1, 2]) {
    const stale = { ...good, stale: true, staleTicks };
    const expected = new RegExp(`Codex Pro stale ${staleTicks}/2.*88%.*60%`);
    setProviders(stale);
    assert.match(textOf(view.render()), expected);
    host.shared.set("df.telemetry", null);
    host.shared.set("df.codexFallback", stale);
    assert.match(textOf(view.render()), expected);
    assert.doesNotMatch(textOf(view.render()), /Antigravity Ultra|Devin/);
  }
  setProviders();
  host.shared.set("df.codexFallback", { ...error, stale: false, staleTicks: 3 });
  assert.match(textOf(view.render()), /Codex Pro error/);
  assert.doesNotMatch(textOf(view.render()), /88%|60%|stale 3/);
  setProviders(good);
  assert.match(textOf(view.render()), /Codex Pro.*88%/);
  assert.doesNotMatch(textOf(view.render()), /Codex Pro (error|stale)/);
});

test("non-blocking concurrent refresh: offline snapshot does not block df3 and offline df3 does not block Usage", async (t) => {
  resetHost();
  const origFetch = globalThis.fetch;
  t.after(() => { globalThis.fetch = origFetch; });

  // Case 1: SNAPSHOT_URL fails, df3 succeeds
  globalThis.fetch = async () => { throw new Error("snapshot offline"); };
  host.execImpl = async () => ({ code: 0, stdout: JSON.stringify(LIVE_API_STATE_JSON), stderr: "" });
  const view = new FactoryMap();
  view.init();
  await view.refresh();
  assert.equal(view.error, "Snapshot unreachable");
  assert.equal(view.df3.error, null);
  assert.equal(view.df3.state?.source, "api_local");

  // Case 2: SNAPSHOT_URL succeeds, df3 fails
  globalThis.fetch = async () => ({ ok: true, json: async () => USAGE_SNAPSHOT_FIXTURE });
  host.execImpl = async () => ({ code: 1, stdout: "", stderr: "worker sleeping" });
  await view.refresh();
  assert.equal(view.error, null);
  assert.equal(view.snap?.finops?.totals?.spentMonthCostEur, 12.85);
  assert.match(view.df3.error, /worker sleeping/);
});

const specFinding = {
  ID: "F1", Category: "Requirements gap", ResolutionMarker: "User decision needed",
  Status: "still_open", EvidenceRef: "Section 3: choose a mode",
};
const specReview = {
  ID: "SR5", CaseID: "case-a", Project: "darkfactory", SpecPath: "docs/spec.md", Round: 5, Status: "revise", Findings: [specFinding], At: 50,
};
const specState = { ...LIVE_API_STATE_JSON, Questions: {}, SpecReviews: { SR5: specReview } };
const capDecision = {
  ID: "D1", Actor: "owner", At: 10, Kind: "spec_finding", Project: "darkfactory", CaseID: "case-a",
  Ref: "ROUND_CAP", Outcome: "approved",
};

test("spec actions use only latest non-pass reviews, live cap and matching active decisions", () => {
  const [initial] = actionableSpecReviews(specState);
  assert.deepEqual(initial, { review: specReview, maxRounds: 5, needsRoundCapReset: true, pendingDecisions: [specFinding] });
  const later = { ...specReview, ID: "SR6", Round: 6, Findings: [
    { ...specFinding, Status: "open" }, { ...specFinding, ID: "F2", Status: "fixed" },
    { ...specFinding, ID: "F3", ResolutionMarker: "Author fix" },
  ] };
  const custom = { ...specState, MaxSpecReviewRounds: 7, SpecReviews: { SR6: later, SR5: specReview } };
  assert.deepEqual(actionableSpecReviews(custom), [
    { review: later, maxRounds: 7, needsRoundCapReset: false, pendingDecisions: [later.Findings[0]] },
  ]);
  assert.deepEqual(actionableSpecReviews({ ...custom, SpecReviews: { SR5: specReview, SR6: { ...later, Status: "pass" } } }), []);
  const choice = { ...capDecision, ID: "D2", Ref: "F1", Outcome: "selected_option", ChoiceText: "option B" };
  const decided = { ...specState, Decisions: { D1: capDecision, D2: choice } };
  assert.deepEqual(actionableSpecReviews(decided), []);
  // At round cap, Outcome: "rejected" does not clear a User decision needed finding.
  const [rejectedAtCap] = actionableSpecReviews({ ...specState, Decisions: { D1: capDecision, D2: { ...choice, Outcome: "rejected" } } });
  assert.equal(rejectedAtCap.needsRoundCapReset, false);
  assert.deepEqual(rejectedAtCap.pendingDecisions, [specFinding]);
  // Below round cap, Outcome: "rejected" clears the finding for the next round.
  const midRound = { ...specReview, ID: "SR2", Round: 2 };
  assert.deepEqual(actionableSpecReviews({ ...specState, SpecReviews: { SR2: midRound }, Decisions: { D2: { ...choice, Outcome: "rejected" } } }), []);
  // Superseded capped Case A stays excluded even after ROUND_CAP expires or is revoked.
  const successor = { ...specReview, ID: "SR6", CaseID: "case-b", Round: 1, Status: "pass", Findings: [], At: 70 };
  assert.deepEqual(actionableSpecReviews({
    ...specState,
    SpecReviews: { SR5: specReview, SR6: successor },
    Decisions: { D1: { ...capDecision, ExpiresAt: 80 } },
    Signals: { "decision_revoked:D1": { ID: "decision_revoked:D1" } },
  }), []);
  for (const mismatch of [
    { Actor: "worker" }, { Kind: "urgent_fast_track" }, { Project: "other" }, { CaseID: "B" },
    { Ref: "F2" }, { Outcome: "rejected" }, { ExpiresAt: specState.At }, { At: specState.At + 1 },
  ]) {
    const [action] = actionableSpecReviews({ ...specState, Decisions: { D1: { ...capDecision, ...mismatch }, D2: choice } });
    assert.equal(action.needsRoundCapReset, true);
    assert.deepEqual(action.pendingDecisions, []);
  }
  for (const id of ["decision_revoked:D1", "decision_consumed:D1", "decision_revoked:D2"]) {
    const [action] = actionableSpecReviews({ ...decided, Signals: { [id]: { ID: id } } });
    assert.equal(action.needsRoundCapReset, id.endsWith("D1"));
    assert.deepEqual(action.pendingDecisions, id.endsWith("D2") ? [specFinding] : []);
  }
});

function specInbox(source) {
  resetHost();
  const view = new FactoryMap();
  view.init();
  view.tab = "df3";
  view.df3.subtab = "book";
  view.df3.state = normalizeDf3State(specState, source);
  return view;
}

test("Book ROUND_CAP posts once through the worker with a separate JSON argument, then refreshes", async () => {
  const view = specInbox("api_local");
  const status = new Status();
  status.init();
  status.state = view.df3.state;
  const pill = byId(status.render(), "df-needs-you-pill");
  assert.equal(textOf(pill), "Needs you · 2");
  view.df3.subtab = "queue";
  click(pill);
  const rendered = view.render();
  const card = byId(rendered, "spec-review-SR5");
  assert.match(textOf(rendered), /Нужен владелец \(2\)/);
  assert.match(textOf(card), /darkfactory · case-a.*SR5 · Round 5\/5.*ROUND_CAP.*F1 · Requirements gap.*Section 3/);
  assert.doesNotMatch(textOf(card), /df3|v3/i);
  assert.match(textOf(card), /Одобрить.*Выбрать вариант/);
  assert.doesNotMatch(textOf(card), /Отклонить/);
  assert.equal(DF3_LOCAL_DECIDE_URL, "http://127.0.0.1:7313/api/decide?mode=live");
  assert.equal(DF3_REMOTE_DECIDE_URL, `${DF3_WEB_URL}/api/decide?mode=live`);
  const after = { ...specState, Decisions: { D1: capDecision } };
  const pending = Promise.withResolvers();
  host.execImpl = (_cmd, args) => args[1] === LOCAL_DECIDE_SH ? pending.promise : { code: 0, stdout: JSON.stringify(after) };
  const button = byId(card, "decide-SR5-ROUND_CAP-approved");
  const sent = click(button);
  await click(button);
  assert.equal(host.execCalls.length, 1);
  const [cmd, args, opts] = host.execCalls[0];
  assert.equal(cmd, "sh");
  assert.equal(opts.on, "cloud-worker");
  assert.deepEqual(args.slice(0, 3), ["-c", LOCAL_DECIDE_SH, "_"]);
  assert.deepEqual(JSON.parse(args[3]), {
    Project: "darkfactory", Kind: "spec_finding", CaseID: "case-a", Ref: "ROUND_CAP", Outcome: "approved",
    Reason: "Owner approved round-cap reset via Herdr Book",
  });
  pending.resolve({ code: 0 });
  await sent;
  assert.equal(byId(view.render(), "decide-SR5-ROUND_CAP-approved"), undefined);
  assert.match(textOf(view.render()), /решение записано в Книгу/);
  await click(button);
  assert.equal(host.execCalls.filter(([, args]) => args[1] === LOCAL_DECIDE_SH).length, 1, "stale click");
});

test("Book decision buttons use Tailscale HTTPS without a key and never retry a denied POST locally", async (t) => {
  const view = specInbox("api_https");
  view.df3.webUrl = "https://worker.example.test/";
  const send = t.mock.method(globalThis, "fetch", async () => ({ ok: false, status: 403 }));
  const rendered = view.render();
  await click(byId(rendered, "decide-SR5-F1-selected_option"));
  assert.equal(send.mock.callCount(), 0);
  assert.match(view.df3.actionMessage, /Введите выбранный вариант/);
  view.df3.decisionInputs.get("SR5-F1").set_value("  option B  ");
  assert.equal(byId(view.render(), "decide-SR5-F1-rejected"), undefined);
  for (const outcome of ["approved", "selected_option"]) {
    await click(byId(view.render(), `decide-SR5-F1-${outcome}`));
    const [url, opts] = send.mock.calls.at(-1).arguments;
    assert.equal(url, "https://worker.example.test/api/decide?mode=live");
    assert.equal(opts.method, "POST");
    assert.equal(opts.redirect, "error");
    assert.deepEqual(opts.headers, { "Content-Type": "application/json" });
    assert.deepEqual(JSON.parse(opts.body), {
      Project: "darkfactory", Kind: "spec_finding", CaseID: "case-a", Ref: "F1", Outcome: outcome,
      Reason: outcome === "selected_option" ? "Owner decision via Herdr Book" : "option B",
      ...(outcome === "selected_option" ? { ChoiceText: "option B" } : {}),
    });
    assert.match(view.df3.actionMessage, /Решение отклонено.*403/);
  }
  // Below round cap, rejected IS available and posts cleanly.
  view.df3.state = normalizeDf3State({ ...specState, SpecReviews: { SR2: { ...specReview, ID: "SR2", Round: 2 } } }, "api_https");
  view.render();
  view.df3.decisionInputs.get("SR2-F1").set_value("  reject note  ");
  await click(byId(view.render(), "decide-SR2-F1-rejected"));
  assert.deepEqual(JSON.parse(send.mock.calls.at(-1).arguments[1].body), {
    Project: "darkfactory", Kind: "spec_finding", CaseID: "case-a", Ref: "F1", Outcome: "rejected", Reason: "reject note",
  });
  view.df3.state.writable = false;
  assert.equal(byId(view.render(), "decide-SR2-F1-approved").events.on_click, undefined);
  await click(byId(rendered, "decide-SR5-F1-approved"));
  assert.equal(send.mock.callCount(), 3);
  assert.deepEqual(host.execCalls, []);
});

test("+ Новая задача composer, 1-click NeedsYou answer, df.mapTab routing, and expand toggle", async () => {
  resetHost();
  assert.throws(() => buildRequestCommandArgs({ project: "../bad", profile: "feature", text: "a", outcome: "b" }));
  assert.throws(() => buildRequestCommandArgs({ project: "darkfactory", profile: "turbo", text: "a", outcome: "b" }));
  assert.throws(() => buildAnswerPayload({ question: { id: "Q1", sha: "short", options: [{ text: "ok" }] }, choice: 0 }));

  const view = new FactoryMap();
  view.init();
  view.tab = "df3";
  view.df3.state = normalizeDf3State(LIVE_API_STATE_JSON, "api_local");

  const execLog = [];
  host.execImpl = async (cmd, args, opts) => {
    execLog.push({ cmd, args, opts });
    if (args[1]?.includes("request --write")) return { code: 0, stdout: "", stderr: "" };
    if (args[1]?.includes("/api/answer")) return { code: 0, stdout: "", stderr: "" };
    return { code: 0, stdout: JSON.stringify(LIVE_API_STATE_JSON), stderr: "" };
  };

  view.df3.composerProject = "hilbert-agent";
  view.df3.composerProfile = "hardened";
  view.df3.taskInput.set_value("Добавить проверку SHA $(whoami)");
  view.df3.outcomeInput.set_value("go test -race проходит");
  const okReq = await view.df3.submitNewTask();
  assert.equal(okReq, true);
  assert.equal(execLog[0].opts.on, "cloud-worker");
  assert.deepEqual(execLog[0].args.slice(3), [
    "hilbert-agent",
    "hardened",
    "Добавить проверку SHA $(whoami)",
    "go test -race проходит",
  ]);
  assert.match(view.df3.actionMessage, /hilbert-agent.*hardened/);

  // Regression: task text literally "--outcome" (or "--text") must NOT corrupt the real outcome string.
  const norm = normalizeRequestParams({
    project: "darkfactory",
    profile: "feature",
    text: "--outcome",
    outcome: "Реальный критерий приёмки",
  });
  assert.equal(norm.text, "--outcome");
  assert.equal(norm.outcome, "Реальный критерий приёмки");

  view.df3.composerProject = "darkfactory";
  view.df3.composerProfile = "feature";
  view.df3.taskInput.set_value("--outcome");
  view.df3.outcomeInput.set_value("Реальный критерий приёмки");
  const okFlagText = await view.df3.submitNewTask();
  assert.equal(okFlagText, true);
  const flagCall = execLog.find((c) => c.args[1]?.includes("request --write") && c.args[5] === "--outcome");
  assert.ok(flagCall, "expected df3 request exec call for --outcome task text");
  assert.deepEqual(flagCall.args.slice(3), [
    "darkfactory",
    "feature",
    "--outcome",
    "Реальный критерий приёмки",
  ]);

  view.df3.taskInput.set_value("--text");
  view.df3.outcomeInput.set_value("--outcome");
  const okSwapped = await view.df3.submitNewTask();
  assert.equal(okSwapped, true);
  const swappedCall = execLog.find((c) => c.args[1]?.includes("request --write") && c.args[5] === "--text");
  assert.ok(swappedCall);
  assert.deepEqual(swappedCall.args.slice(3), [
    "darkfactory",
    "feature",
    "--text",
    "--outcome",
  ]);

  // 1-click NeedsYou decision action
  const q1 = view.df3.state.openQuestions[0];
  const okAns = await view.df3.answerQuestion(q1, 0, q1.options[0].text);
  assert.equal(okAns, true);
  const ansCall = execLog.find((c) => c.args[1]?.includes("/api/answer"));
  assert.ok(ansCall);
  assert.deepEqual(JSON.parse(ansCall.args[3]), {
    ID: "Q1",
    SHA: SHA_A,
    Choice: 0,
    Reason: "Подтвердить push и deploy",
  });
  assert.match(view.df3.actionMessage, /Q1/);

  // df.mapTab routing from df-status status bar
  host.shared.set("df.mapTab", "needsYou");
  view.render();
  assert.equal(view.tab, "df3");
  assert.equal(view.df3.subtab, "book");

  // Expand from 420px sidebar to full tab preserving active tab
  click(byId(view.render(), "toggle-expand"));
  assert.ok(host.actions.some(([a, p]) => a === "layout.hide" && p.id === "panel"));
  assert.ok(host.actions.some(([a, p]) => a === "tab.new" && p.mod === "factory-map" && p.props?.expanded === true && p.props?.tab === "df3"));
});

test("strict GPUI runtime contract & flex scroll-chain verification across ALL views (Usage Overview/Trends, Sessions, df3 4 tabs) in dark & light modes", async () => {
  const HEX_RE = /^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})$/;
  const LEN_RE = /^-?\d+(?:\.\d+)?(?:px|rem|%)$/;
  const ALLOWED_EL_METHODS = new Set([
    "id", "bg", "text_color", "border_color",
    "border", "border_1", "border_b", "border_b_1", "border_t", "border_t_1", "border_l", "border_r",
    "rounded", "rounded_md", "rounded_lg", "rounded_full",
    "p", "p_1", "p_2", "p_3", "p_4",
    "px", "px_1", "px_2", "px_3", "px_4",
    "py", "py_1", "py_2", "py_3",
    "pt", "pb", "pl", "pr", "m", "mx", "my", "mt", "mb", "ml", "mr",
    "gap", "gap_1", "gap_2", "gap_3", "gap_4",
    "w", "h", "w_full", "h_full", "size", "size_full", "min_w", "min_h", "min_w_0", "min_h_0", "max_w", "max_h",
    "flex", "flex_1", "flex_none", "flex_col", "flex_row", "flex_wrap", "shrink_0",
    "items_center", "items_start", "items_end", "items_baseline", "justify_between", "justify_center",
    "text_size", "font_weight", "font_family", "whitespace_nowrap",
    "text_xs", "text_sm", "text_base", "text_lg", "text_center", "text_left", "text_right",
    "font_semibold", "font_bold", "font_medium", "truncate",
    "cursor_pointer", "overflow_y_scroll", "overflow_x_hidden", "overflow_hidden",
    "on_click", "child", "children", "when", "hover", "relative", "absolute", "left", "top", "right", "bottom",
  ]);

  const makeEl = (tag) => {
    const node = { __tag: tag, __id: null, __calls: new Set(), __minHArgs: [], __kids: [] };
    const proxy = new Proxy(node, {
      get(target, prop) {
        if (prop === "then" || typeof prop === "symbol") return undefined;
        if (typeof prop === "string" && prop.startsWith("__")) return target[prop];
        const name = String(prop);
        if (!ALLOWED_EL_METHODS.has(name)) {
          throw new Error(`unknown GPUI element method .${name}() on <${tag}>`);
        }
        return (...args) => {
          target.__calls.add(name);
          if (name === "id") target.__id = args[0];
          if (name === "min_h") target.__minHArgs.push(args[0]);
          if (name === "bg" || name === "text_color" || name === "border_color") {
            const c = args[0];
            if (typeof c !== "string" || !HEX_RE.test(c)) {
              throw new Error(`invalid GPUI color in .${name}(${JSON.stringify(c)})`);
            }
          }
          if (name === "w" || name === "h" || name === "size") {
            const v = args[0];
            if (name === "w" && String(v).endsWith("%")) target.__percentageWidth = true;
            if (typeof v !== "number" && (typeof v !== "string" || (v !== "auto" && !LEN_RE.test(v)))) {
              throw new Error(`invalid GPUI length in .${name}(${JSON.stringify(v)})`);
            }
          }
          if (name === "py" || name === "px" || name === "p" || name === "pt" || name === "pb" || name === "gap") {
            const v = args[0];
            if (typeof v !== "number" && (typeof v !== "string" || !LEN_RE.test(v))) {
              throw new Error(`invalid GPUI DefiniteLength in .${name}(${JSON.stringify(v)})`);
            }
          }
          if (name === "child") {
            if (args[0] && typeof args[0] === "object") target.__kids.push(args[0]);
            return proxy;
          }
          if (name === "children") {
            for (const kid of args[0] ?? []) {
              if (kid && typeof kid === "object") target.__kids.push(kid);
            }
            return proxy;
          }
          if (name === "hover") {
            if (typeof args[0] === "function") args[0](makeEl(`${tag}:hover`));
            return proxy;
          }
          if (name === "when") {
            if (args[0] && typeof args[1] === "function") return args[1](proxy);
            return proxy;
          }
          return proxy;
        };
      },
    });
    return proxy;
  };

  let darkMode = true;
  const sharedMap = new Map([["df.telemetry", HUB_TELEMETRY_FIXTURE]]);
  const strictKit = {
    View: class {},
    div: () => makeEl("div"),
    svg: (p) => {
      if (typeof p !== "string" || !p.trim()) throw new Error("svg(path) requires non-empty path string");
      return makeEl("svg");
    },
  };
  const strictBase = {
    h_flex: () => makeEl("h_flex"),
    v_flex: () => makeEl("v_flex"),
    Textarea: { new: () => makeEl("Textarea") },
    TextareaState: { new: () => ({ value: () => "", set_value: () => {} }) },
  };
  const strictHerdr = {
    checking: () => false,
    exec: async () => piResult(piSample(Date.now())),
    focused: () => null,
    machines: () => [{ name: "cloud-worker", layout: "ready" }, { name: "cloud-hub", layout: "ready" }],
    notify: () => assert.fail("factory-map must not emit toasts"),
    panes: () => [],
    props: () => ({}),
    run: () => null,
    settings: () => ({ dark: darkMode, font_family: "JetBrains Mono" }),
    setShared: (k, v) => sharedMap.set(k, v),
    shared: (k) => sharedMap.get(k),
    spaces: () => [{ id: "cto", name: "CTO", machine: "cloud-hub", active: true, tabs: [] }],
    terminals: () => [],
  };

  // Load real df3-model.js, df3-view.js, and main.js wired into strict GPUI mocks.
  const modelMod = await import("./app/mods/factory-map/df3-model.js");
  const df3ViewSrc = await readFile(new URL("./app/mods/factory-map/df3-view.js", import.meta.url), "utf8");
  const mainSrc = await readFile(new URL("./app/mods/factory-map/main.js", import.meta.url), "utf8");

  const evalDf3View = df3ViewSrc
    .replace(/^import\s+\{[\s\S]*?\}\s+from\s+"gpui-kit";/m, "const { div } = __kit;")
    .replace(/^import\s+\*\s+as\s+gpuiBase\s+from\s+"gpui-base";/m, "const gpuiBase = __base;")
    .replace(/^import\s+(\{[^}]*\})\s+from\s+"herdr";/m, "const $1 = __herdr;")
    .replace(/^import\s+(\{[\s\S]*?\})\s+from\s+"\.\/df3-model\.js";/m, "const $1 = __model;")
    .replace(/export async function /g, "async function ")
    .replace(/export class Df3Controller/, "class Df3Controller");
  const df3ViewMod = new Function(
    "__kit", "__base", "__herdr", "__model",
    `${evalDf3View}\nreturn { Df3Controller, fetchLiveDf3State, openDf3WebObservatory, resolveDf3WebUrl };`,
  )(strictKit, strictBase, strictHerdr, modelMod);

  const evalMain = mainSrc
    .replace(/^import\s+\{[\s\S]*?\}\s+from\s+"gpui-kit";/m, "const { View, div, svg } = __kit;")
    .replace(/^import\s+\{[\s\S]*?\}\s+from\s+"gpui-base";/m, "const { h_flex, v_flex } = __base;")
    .replace(/^import\s+(\{[^}]*\})\s+from\s+"herdr";/m, "const $1 = __herdr;")
    .replace(/^import\s+(\{[^}]*\})\s+from\s+"\.\/df3-model\.js";/m, "const $1 = __model;")
    .replace(/^import\s+(\{[\s\S]*?\})\s+from\s+"\.\/df3-view\.js";/m, "const $1 = __df3View;")
    .replace(/^export\s+\{[^}]*\};/gm, "")
    .replace(/^export const /gm, "const ")
    .replace(/export default class FactoryMap/, "class FactoryMap");
  const StrictFactoryMap = new Function(
    "__kit", "__base", "__herdr", "__df3View", "__model",
    `${evalMain}\nreturn FactoryMap;`,
  )(strictKit, strictBase, strictHerdr, df3ViewMod, modelMod);

  const findScrollChain = (node, ancestors = []) => {
    const chain = [...ancestors, node];
    if (node.__calls.has("overflow_y_scroll")) return chain;
    for (const kid of node.__kids) {
      const hit = findScrollChain(kid, chain);
      if (hit) return hit;
    }
    return null;
  };

  const assertScrollableView = (tree, expectedScrollId, label) => {
    assert.ok(tree.__calls.has("size_full"), `${label}: root must call .size_full()`);
    assert.ok(tree.__calls.has("min_h") && tree.__minHArgs.includes(0), `${label}: root must call .min_h(0)`);
    const chain = findScrollChain(tree);
    assert.ok(chain, `${label}: missing overflow_y_scroll() container`);
    const scrollNode = chain.at(-1);
    assert.equal(scrollNode.__id, expectedScrollId, `${label}: expected scroll id ${expectedScrollId}, got ${scrollNode.__id}`);
    assert.ok(scrollNode.__calls.has("flex_1"), `${label}: scroll container must call .flex_1()`);
    assert.ok(scrollNode.__calls.has("min_h") && scrollNode.__minHArgs.includes(0), `${label}: scroll container must call .min_h(0)`);
    assert.ok(scrollNode.__calls.has("w_full"), `${label}: scroll container must call .w_full()`);
    // Every intermediate wrapper between root and scroll container must also pass flex_1() + min_h(0)!
    for (const mid of chain.slice(1, -1)) {
      assert.ok(mid.__calls.has("flex_1"), `${label}: intermediate wrapper <${mid.__id ?? mid.__tag}> must call .flex_1()`);
      assert.ok(mid.__calls.has("min_h") && mid.__minHArgs.includes(0), `${label}: intermediate wrapper <${mid.__id ?? mid.__tag}> must call .min_h(0)`);
    }
  };

  const view = new StrictFactoryMap();
  const loops = [];
  view.init({}, { notify() {}, spawn(fn) { loops.push(fn); } });
  assert.equal(loops.length, 3, "Pi must poll independently of the snapshot and df3");
  let notices = 0;
  await assert.rejects(loops[2]({
    notify() { notices++; },
    sleep(ms) { assert.equal(ms, 30_000); throw Error("end test tick"); },
  }), /end test tick/);
  assert.equal(notices, 1);
  assert.equal(view.piGeminiUltra?.id, "pi-gemini-ultra");

  for (const dark of [true, false]) {
    darkMode = dark;
    const modeTag = dark ? "dark" : "light";

    // Empty/offline render of all views
    view.piGeminiUltra = null;
    view.snap = null;
    view.df3.state = null;
    view.df3.scorecard = null;
    view.df3.latestEvent = null;
    view.df3.error = "offline";

    view.tab = "fleet";
    view.usageView = "overview";
    assertScrollableView(view.render(), "fleet-scroll", `${modeTag}/Usage-overview-empty`);

    view.usageView = "trends";
    assertScrollableView(view.render(), "fleet-scroll", `${modeTag}/Usage-trends-empty`);

    view.tab = "sessions";
    assertScrollableView(view.render(), "sessions-scroll", `${modeTag}/Sessions-empty`);

    view.tab = "df3";
    for (const sub of ["schema", "queue", "machines", "book"]) {
      view.df3.subtab = sub;
      assertScrollableView(view.render(), `df3-scroll-${sub}`, `${modeTag}/df3-${sub}-offline`);
    }

    // Populated render of ALL views (including expanded composer + NeedsYou + Sparklines + Trends + Cloud €)
    view.piGeminiUltra = piSample(Date.now());
    view.snap = USAGE_SNAPSHOT_FIXTURE;
    view.df3.state = modelMod.normalizeDf3State(specState, "api_local");
    view.df3.scorecard = normalizeFactoryScorecard(LIVE_SCORECARD);
    view.df3.latestEvent = normalizeFactoryEvents(LIVE_EVENTS).recent.at(-1);
    view.df3.error = null;
    view.df3.composerOpen = true;
    view.df3.actionMessage = "Тестовое сообщение";

    view.tab = "fleet";
    view.usageView = "overview";
    const overview = view.render();
    assertScrollableView(overview, "fleet-scroll", `${modeTag}/Usage-overview`);
    const elements = (el) => [el, ...el.__kids.flatMap(elements)];
    const piCard = elements(overview).find((el) => el.__id === "pi-gemini-ultra-card");
    assert.ok(piCard);
    assert.equal(elements(piCard).some((el) => el.__percentageWidth), false, "no Pi percentage bars");

    view.usageView = "trends";
    view.trendProvider = "antigravity";
    assertScrollableView(view.render(), "fleet-scroll", `${modeTag}/Usage-trends-provider`);
    view.trendProvider = "cloud";
    assertScrollableView(view.render(), "fleet-scroll", `${modeTag}/Usage-trends-cloud`);

    view.tab = "sessions";
    assertScrollableView(view.render(), "sessions-scroll", `${modeTag}/Sessions`);

    view.tab = "df3";
    for (const sub of ["schema", "queue", "machines", "book"]) {
      view.df3.subtab = sub;
      assertScrollableView(view.render(), `df3-scroll-${sub}`, `${modeTag}/df3-${sub}`);
    }
  }
});

test("live scorecard and inline activity use HTTPS independently from snapshot FinOps and Hilbert", async (t) => {
  resetHost();
  const origin = "https://worker.example.test";
  host.props = { webUrl: origin + "/", ownerKey: "fixture" };
  host.shared.set("df3.factoryEventsCursor", "9:2");
  host.shared.set("df.telemetry", HUB_TELEMETRY_FIXTURE);
  const endpoints = new Map([
    ["__DF_SNAPSHOT_URL__", USAGE_SNAPSHOT_FIXTURE],
    [origin + "/api/state?mode=live", LIVE_API_STATE_JSON],
    [origin + "/api/scorecard?window=24h", LIVE_SCORECARD],
    [origin + "/api/factory-events?after=0:0&limit=50", LIVE_EVENTS],
  ]);
  const calls = [];
  t.mock.method(globalThis, "fetch", async (url, options) => {
    calls.push([url, options]);
    return { ok: true, json: () => endpoints.get(url) };
  });
  const view = new FactoryMap();
  view.init();
  await view.refresh();
  assert.deepEqual(calls.map(([url]) => url).sort(), [...endpoints.keys()].sort());
  for (const [url, options] of calls) {
    if (url === "__DF_SNAPSHOT_URL__") {
      assert.equal(options?.headers?.Authorization, undefined);
    } else {
      assert.equal(options.method, "GET");
      assert.deepEqual(options.headers.Authorization.split(" "), ["Bearer", host.props.ownerKey]);
      assert.equal(options.redirect, "error");
    }
  }
  assert.equal(view.df3.state.source, "api_https");
  assert.equal(host.execCalls.length, 0);
  assert.match(textOf(view.render()), /Antigravity Ultra.*FinOps.*€12\.85.*GCP Welcome.*€240\.00.*Machines/);
  for (const mode of ["overview", "trends"]) {
    view.usageView = mode;
    const tree = view.render();
    const card = textOf(byId(tree, "scorecard-card"));
    assert.match(card, /Factory.*24h.*5 accepted · 3 intermediate · 0 published.*87\.5% first pass.*36k tok.*unmetered subscription/);
    assert.match(card, /7d.*15 accepted · 8 intermediate · 2 published.*0% first pass.*0 tok.*\$0\.00/);
    assert.match(card, /Hilbert.*31 turns.*10 tools.*\$0\.44/);
    assert.doesNotMatch(card, /merged|320k tok|NaN|undefined/);
    assert.doesNotMatch(textOf(tree), /Snapshot (?:undated|\d{4}-\d{2}-\d{2})/);
  }
  for (const tab of ["fleet", "sessions", "df3"]) {
    view.tab = tab;
    const banner = textOf(byId(view.render(), "factory-event-banner"));
    assert.match(banner, /Needs you.*darkfactory · T02 · Approve <release>\?/);
    assert.doesNotMatch(banner, /Old activity/);
  }
  await view.refreshDf3();
  assert.deepEqual(host.notifications, []);
  assert.equal(host.shared.get("df3.factoryEventsCursor"), "9:2", "map must never acknowledge the status bar feed");
});

for (const status of [403, 404, 503]) {
  test(`HTTPS ${status} falls back to worker loopback for state, scorecard and factory events`,
    (t) => checkWorkerFallback(t, status));
}

async function checkWorkerFallback(t, status) {
  resetHost();
  host.props = { webUrl: "https://worker.example.test", ownerKey: "desktop-only" };
  const requests = [];
  t.mock.method(globalThis, "fetch", async (url) => {
    requests.push(url);
    return { ok: false, status };
  });
  const commands = new Map([
    [LOCAL_API_SH, LIVE_API_STATE_JSON],
    [LOCAL_SCORECARD_SH, LIVE_SCORECARD],
    [factoryEventsRequest().script, { events: [{ cursor: "1:0", kind: "task_done", task_id: "T01" }] }],
  ]);
  host.execImpl = (_cmd, args) => ({ code: 0, stdout: JSON.stringify(commands.get(args[1])) });
  const view = new FactoryMap();
  view.init();
  await view.refreshDf3();
  assert.deepEqual(requests.sort(), [
    host.props.webUrl + "/api/factory-events?after=0:0&limit=50",
    host.props.webUrl + "/api/scorecard?window=24h",
    host.props.webUrl + "/api/state?mode=live",
  ]);
  assert.equal(host.execCalls.length, commands.size);
  assert.deepEqual(new Set(host.execCalls.map(([, args]) => args[1])), new Set(commands.keys()));
  for (const [cmd, args, opts] of host.execCalls) {
    assert.equal(cmd, "sh");
    assert.equal(opts.on, "cloud-worker");
    assert.match(args[1], /serve\.env/);
    assert.match(args[1], /127\.0\.0\.1:7313\/api\//);
    assert.doesNotMatch(args[1], /desktop-only|\/ack\b|--write|POST/);
  }
  assert.equal(view.df3.state.source, "api_local");
  assert.equal(view.df3.error, null);
  for (const mode of ["overview", "trends"]) {
    view.usageView = mode;
    const tree = view.render();
    assert.match(textOf(byId(tree, "scorecard-card")), /Factory.*5 accepted/);
    assert.doesNotMatch(textOf(byId(tree, "scorecard-card")), /Hilbert/);
    assert.match(textOf(byId(tree, "factory-event-banner")), /Task completed.*T01/);
  }
  assert.deepEqual(host.notifications, []);
  assert.equal(host.shared.has("df3.factoryEventsCursor"), false);
}

test("missing, forbidden, empty and malformed optional feeds retain live state, Usage and Hilbert without stale factory data", async (t) => {
  resetHost();
  host.shared.set("df3.webUrl", "https://worker.example.test");
  host.shared.set("df.telemetry", HUB_TELEMETRY_FIXTURE);
  host.execImpl = () => ({ code: 22, stderr: "optional route unavailable" });
  let optional;
  const ok = (data) => ({ ok: true, json: () => data });
  t.mock.method(globalThis, "fetch", async (url) => {
    if (url === "__DF_SNAPSHOT_URL__") return ok(USAGE_SNAPSHOT_FIXTURE);
    if (url.includes("/api/state")) return ok(LIVE_API_STATE_JSON);
    return optional;
  });
  const view = new FactoryMap();
  view.init();
  for (optional of [
    { ok: false, status: 404 }, { ok: false, status: 403 }, ok(null), ok({}), ok([]),
    { ok: true, status: 204, json: () => JSON.parse("") },
    ok({ summary_24h: [], summary_7d: {}, recent_events: [{ kind: "unknown" }], events: null }),
  ]) {
    host.execCalls.length = 0;
    view.df3.latestEvent = normalizeFactoryEvents(LIVE_EVENTS).recent.at(-1);
    view.df3.scorecard = normalizeFactoryScorecard(LIVE_SCORECARD);
    await view.refresh();
    if (!optional.ok) {
      assert.deepEqual(host.execCalls.map(([, args]) => args[1]).sort(),
        [LOCAL_SCORECARD_SH, factoryEventsRequest().script].sort());
    }
    assert.equal(view.error, null);
    assert.equal(view.df3.error, null);
    assert.equal(view.df3.state.tasks.length, 4);
    assert.equal(view.df3.scorecard, null);
    assert.equal(view.df3.latestEvent, null);
    view.tab = "fleet";
    const usage = view.render();
    assert.equal(byId(usage, "factory-event-banner"), undefined);
    const card = textOf(byId(usage, "scorecard-card"));
    assert.match(card, /Hilbert.*31 turns/);
    assert.doesNotMatch(card, /Factory|merged|NaN|undefined/);
    assert.match(textOf(usage), /Antigravity Ultra.*FinOps.*VM est\..*API log.*GCP Welcome/);
    view.tab = "sessions";
    assert.match(textOf(view.render()), /ALL FLEET AGENT SESSIONS \(2\)/);
    view.tab = "df3";
    assert.ok(byId(view.render(), "schema-task-T02"));
  }
  assert.deepEqual(host.notifications, []);
});

test("partial live scorecard preserves unmetered, missing and measured-zero values", () => {
  resetHost();
  const view = new FactoryMap();
  view.init();
  view.df3.scorecard = normalizeFactoryScorecard({
    summary_24h: { accepted_in_book: 0, first_pass_rate: null, tokens_in: null, tokens_out: 0, cost_micro: null },
    summary_7d: { accepted_in_book: 4, first_pass_rate: 0.5, tokens_in: 500, tokens_out: 100, cost_micro: 250000 },
  });
  const card = textOf(byId(view.render(), "scorecard-card"));
  assert.match(card, /0 accepted · — intermediate · — published.*— first pass · — tok · unmetered subscription/);
  assert.match(card, /4 accepted.*50% first pass · 600 tok · \$0\.25/);
  assert.doesNotMatch(card, /\$0\.00|NaN|undefined/);
  view.df3.scorecard = normalizeFactoryScorecard({ summary_7d: { published: 1 } });
  const partial = textOf(byId(view.render(), "scorecard-card"));
  assert.match(partial, /1 published.*— first pass · — tok · —/);
  assert.doesNotMatch(partial, /unmetered|\$0\.00/);
});

test("a stalled scorecard cannot hide live tasks or activity, and lost state is marked offline", async (t) => {
  resetHost();
  host.shared.set("df3.webUrl", "https://worker.example.test");
  const pending = Promise.withResolvers();
  let offline = false;
  t.mock.method(globalThis, "fetch", async (url) => {
    if (url.includes("/api/scorecard")) await pending.promise;
    if (url.includes("/api/state") && offline) throw new Error("network unavailable");
    const data = url.includes("/api/state") ? LIVE_API_STATE_JSON :
      url.includes("/api/scorecard") ? LIVE_SCORECARD : LIVE_EVENTS;
    return { ok: true, json: () => data };
  });
  const view = new FactoryMap();
  view.init();
  view.tab = "df3";
  const paints = [];
  const refresh = view.refreshDf3({ notify() {
    const tree = view.render();
    paints.push([Boolean(byId(tree, "schema-task-T02")), Boolean(byId(tree, "factory-event-banner"))]);
  } });
  await new Promise((resolve) => setImmediate(resolve));
  assert.deepEqual(paints.at(-1), [true, true]);
  assert.equal(view.df3.scorecard, null);
  pending.resolve();
  await refresh;
  assert.equal(view.df3.scorecard["24h"].accepted, 5);
  offline = true;
  host.execImpl = () => ({ code: 1, stderr: "password=fixture" });
  await view.refreshDf3();
  assert.match(textOf(byId(view.render(), "df3-source-badge")), /Офлайн/);
  assert.doesNotMatch(view.df3.error, /fixture/);
  assert.equal(view.df3.latestEvent.title, "Needs you");
  offline = false;
  await view.refreshDf3();
  assert.match(textOf(byId(view.render(), "df3-source-badge")), /Live API/);
  assert.equal(view.df3.error, null);
});

test("independent feeds recover and late refreshes cannot overwrite a newer generation", async (t) => {
  resetHost();
  host.shared.set("df3.webUrl", "https://worker.example.test");
  let old = true;
  const blocked = Promise.withResolvers();
  t.mock.method(globalThis, "fetch", async (url) => {
    if (old) await blocked.promise;
    const data = url.includes("/api/state") ? LIVE_API_STATE_JSON :
      url.includes("/api/scorecard") ? LIVE_SCORECARD : LIVE_EVENTS;
    return { ok: true, json: () => data };
  });
  const view = new FactoryMap();
  view.init();
  const pending = view.refreshDf3();
  old = false;
  await view.refreshDf3();
  assert.equal(view.df3.loading, false);
  const newer = [view.df3.state, view.df3.scorecard, view.df3.latestEvent];
  blocked.resolve();
  await pending;
  assert.equal(view.df3.state, newer[0]);
  assert.equal(view.df3.scorecard, newer[1]);
  assert.equal(view.df3.latestEvent, newer[2]);
  assert.equal(view.df3.latestEvent.title, "Needs you");
  assert.deepEqual(host.notifications, []);
});

test("web and missing-terminal feedback stay inline without panel notifications", async () => {
  resetHost();
  const view = new FactoryMap();
  view.init();
  view.df3.state = normalizeDf3State(LIVE_API_STATE_JSON);
  assert.equal(await view.openWebObservatory(), false);
  assert.match(textOf(byId(view.render(), "df3-web-error")), /DF_PUBLIC_ORIGIN/);
  assert.doesNotMatch(textOf(byId(view.render(), "df3-web-error")), /DF3_PUBLIC_ORIGIN/);
  host.shared.set("df3.webUrl", "https://worker.example.test");
  host.execImpl = () => ({ code: 0 });
  assert.equal(await view.openWebObservatory(), true);
  assert.equal(byId(view.render(), "df3-web-error"), undefined);
  view.tab = "df3";
  host.spaces = [];
  click(byId(view.render(), "schema-task-T02"));
  assert.match(textOf(byId(view.render(), "df3-action-banner")), /T02.*darkfactory/);
  assert.deepEqual(host.notifications, []);
});

test("W1-12c: localRead scripts use --max-time 14 (< 15000ms exec) and readDf3/fetchFactoryEvents align 15000ms timeouts for slow 44k-row responses", async (t) => {
  resetHost();

  // 1. All localRead scripts must specify curl -fsS --max-time 14 (< 15000ms exec budget).
  const readScripts = {
    LOCAL_API_SH,
    LOCAL_SCORECARD_SH,
    LOCAL_EVENTS_SH: factoryEventsRequest("0:0").script,
  };
  for (const [name, script] of Object.entries(readScripts)) {
    const m = /\bcurl\s+-fsS\s+--max-time\s+(\d+)\b/.exec(script);
    assert.ok(m, `${name} must invoke curl -fsS --max-time <seconds>`);
    const maxTimeSec = Number(m[1]);
    assert.equal(maxTimeSec, 14, `${name} curl --max-time must be 14s`);
    assert.ok(maxTimeSec * 1000 < 15000, `${name} curl --max-time must be strictly below 15000ms exec timeout`);
    assert.doesNotMatch(script, /\\'/, `${name} must keep strict POSIX single-quote safety`);
  }

  // 2. HTTPS readDf3 / fetchFactoryEvents must pass AbortSignal.timeout(15000).
  const timeoutArgs = [];
  const signals = [];
  t.mock.method(globalThis.AbortSignal, "timeout", (ms) => {
    timeoutArgs.push(ms);
    const sig = new AbortController().signal;
    signals.push(sig);
    return sig;
  });

  let httpsSignal = null;
  t.mock.method(globalThis, "fetch", async (url, opts) => {
    assert.equal(url, "https://worker.example.test/api/factory-events?after=0:0&limit=50");
    httpsSignal = opts?.signal ?? null;
    return { ok: true, json: async () => LIVE_EVENTS };
  });

  const httpsPage = await fetchFactoryEvents("0:0", {
    webUrl: "https://worker.example.test",
    ownerKey: "fixture-owner-key",
  });
  assert.deepEqual(timeoutArgs, [15000]);
  assert.equal(httpsSignal, signals[0], "fetch must receive the AbortSignal returned by AbortSignal.timeout(15000)");
  assert.equal(httpsPage?.nextCursor, "200:1");
  assert.equal(host.execCalls.length, 0);

  // 3. Fallback to cloud-worker exec must pass timeout: 15000 and succeed for a 6000ms (> old 4s/5s budget)
  //    delayed worker response without slow wall-clock sleep.
  t.mock.timers.enable({ apis: ["setTimeout"] });
  timeoutArgs.length = 0;
  t.mock.method(globalThis, "fetch", async () => {
    throw new Error("https unreachable");
  });

  const simulatedLatencyMs = 6000;
  let workerOpts = null;
  const execStarted = Promise.withResolvers();
  host.execImpl = (_cmd, args, opts) => new Promise((resolve) => {
    workerOpts = opts;
    const curlMatch = /--max-time\s+(\d+)\b/.exec(args[1] ?? "");
    const curlMaxMs = curlMatch ? Number(curlMatch[1]) * 1000 : 0;
    const execMaxMs = Number(opts?.timeout ?? 0);
    setTimeout(() => {
      if (simulatedLatencyMs >= curlMaxMs || simulatedLatencyMs >= execMaxMs) {
        resolve({ code: 28, stdout: "", stderr: "Operation timed out" });
        return;
      }
      resolve({ code: 0, stdout: JSON.stringify(LIVE_EVENTS), stderr: "" });
    }, simulatedLatencyMs);
    execStarted.resolve();
  });

  let settled = false;
  const fallbackPromise = fetchFactoryEvents("0:0", {
    webUrl: "https://worker.example.test",
    ownerKey: "fixture-owner-key",
  }).then((res) => {
    settled = true;
    return res;
  });

  await execStarted.promise;
  assert.equal(settled, false, "delayed worker response must remain pending before simulated 6000ms elapses");
  t.mock.timers.tick(simulatedLatencyMs);

  const fallbackPage = await fallbackPromise;
  t.mock.timers.reset();
  assert.deepEqual(timeoutArgs, [15000]);
  assert.equal(workerOpts?.on, "cloud-worker");
  assert.equal(workerOpts?.timeout, 15000);
  assert.equal(fallbackPage?.nextCursor, "200:1");
  assert.equal(fallbackPage?.recent.at(-1)?.title, "Needs you");

  // 4. All three readDf3 feeds in refreshDf3() (state, scorecard, factory-events) use 15000ms on HTTPS and exec.
  timeoutArgs.length = 0;
  host.execCalls.length = 0;
  const payloads = new Map([
    [LOCAL_API_SH, LIVE_API_STATE_JSON],
    [LOCAL_SCORECARD_SH, LIVE_SCORECARD],
    [factoryEventsRequest("0:0").script, LIVE_EVENTS],
  ]);
  host.execImpl = (_cmd, args) => ({ code: 0, stdout: JSON.stringify(payloads.get(args[1])) });
  host.props = { webUrl: "https://worker.example.test", ownerKey: "fixture-owner-key" };
  const view = new FactoryMap();
  view.init();
  await view.refreshDf3();
  assert.deepEqual(timeoutArgs, [15000, 15000, 15000]);
  assert.equal(host.execCalls.length, 3);
  for (const [, , opts] of host.execCalls) {
    assert.equal(opts.on, "cloud-worker");
    assert.equal(opts.timeout, 15000);
  }
  assert.equal(view.df3.state?.source, "api_local");
  assert.equal(view.df3.scorecard?.["24h"]?.accepted, 5);
  assert.equal(view.df3.latestEvent?.title, "Needs you");
});

test("W2R-P1-13: exports canonical DF_*_REL with DF3_* aliases, UI removes visible df3/v3 copy, and buildRequestCommandArgs includes --existing-only", async () => {
  assert.equal(DF_BOOK_REL, ".local/state/df-live/book.db");
  assert.equal(DF_SERVE_ENV_REL, ".local/state/df-live/serve.env");
  assert.equal(DF_BIN_REL, ".local/bin/dfc");
  assert.equal(DF3_BOOK_REL, DF_BOOK_REL);
  assert.equal(DF3_SERVE_ENV_REL, DF_SERVE_ENV_REL);
  assert.equal(DF3_BIN_REL, DF_BIN_REL);

  const args = buildRequestCommandArgs({
    project: "darkfactory",
    profile: "feature",
    text: "Check single book",
    outcome: "All tests pass",
  });
  assert.deepEqual(args, [
    "request",
    "--write",
    "--existing-only",
    "--book",
    DF_BOOK_REL,
    "--project",
    "darkfactory",
    "--profile",
    "feature",
    "--text",
    "Check single book",
    "--outcome",
    "All tests pass",
  ]);

  // Verify zero visible "df3" or "v3" copy across every Book/Factory Map view state.
  resetHost();
  const view = new FactoryMap();
  view.init();
  assert.doesNotMatch(view.df3.taskInput.opts?.placeholder ?? "", /\bdf3\b|\bv3\b/i);

  // Loading & error states on Book tab
  view.tab = "df3";
  assert.doesNotMatch(textOf(view.render()), /\bdf3\b|\bv3\b/i);
  view.df3.error = "offline";
  assert.doesNotMatch(textOf(view.render()), /\bdf3\b|\bv3\b/i);
  assert.match(textOf(view.render()), /Книга Darkfactory недоступна/);

  // Web error and rejected request messages
  await view.openWebObservatory();
  assert.match(view.df3.webError, /DF_PUBLIC_ORIGIN/);
  assert.doesNotMatch(view.df3.webError, /\bdf3\b|\bv3\b/i);

  host.execImpl = async () => ({ code: 1, stdout: "", stderr: "BOOK_OPEN" });
  view.df3.taskInput.set_value("Task title");
  view.df3.outcomeInput.set_value("Task outcome");
  assert.equal(await view.df3.submitNewTask(), false);
  assert.match(view.df3.actionMessage, /dfc request отклонён/);
  assert.doesNotMatch(view.df3.actionMessage, /\bdf3\b|\bv3\b/i);

  // Populated Book subtabs (schema, queue+composer, machines with waiting meter, book) with neutral run IDs
  const neutralApi = structuredClone(LIVE_API_STATE_JSON);
  neutralApi.Runs = {
    "df-run-t02": { ...LIVE_API_STATE_JSON.Runs["df3-run-t02"], ID: "df-run-t02", Tab: "df-run-t02" },
  };
  neutralApi.Hosts = {
    "cloud-hub": LIVE_API_STATE_JSON.Hosts["cloud-hub"],
  };
  view.df3.state = normalizeDf3State(neutralApi, "api_local");
  view.df3.error = null;
  view.df3.composerOpen = true;
  for (const sub of ["schema", "queue", "machines", "book"]) {
    view.df3.subtab = sub;
    const renderedText = textOf(view.render());
    assert.doesNotMatch(renderedText, /\bdf3\b|\bv3\b/i, `visible df3/v3 text leaked in subtab ${sub}: ${renderedText}`);
  }
  view.df3.subtab = "machines";
  const machText = textOf(view.render());
  assert.match(machText, /Узлы парка \(dfc meter\)/);
  assert.match(machText, /ждёт dfc meter/);
  assert.match(machText, /Квоты провайдеров \(Darkfactory\)/);
});

test("W2R-P1-13: POSIX sh helpers enforce single-active-Book, matching serve.env, and fail-closed credential conflict checks without secret leakage", async (t) => {
  const mkHome = async () => {
    const dir = await mkdtemp(join(tmpdir(), "herdr-book-sel-"));
    t.after(() => rm(dir, { recursive: true, force: true }));
    return dir;
  };

  const makeFakeCurl = async (dir, capturePath) => {
    const binDir = join(dir, "fake-bin");
    await mkdir(binDir, { recursive: true });
    const script = [
      "#!/bin/sh",
      `cat > "${capturePath}.stdin"`,
      `printf '%s\\n' "$@" > "${capturePath}.argv"`,
      'printf \'{"ok":true}\'',
    ].join("\n") + "\n";
    await writeFile(join(binDir, "curl"), script);
    await chmod(join(binDir, "curl"), 0o755);
    return binDir;
  };

  const runSh = (script, homeDir, extraArgs = [], binDir = null) => spawnSync(
    "/bin/sh",
    ["-c", script, "_", ...extraArgs],
    {
      env: { HOME: homeDir, PATH: binDir ? `${binDir}:${process.env.PATH}` : process.env.PATH },
      encoding: "utf8",
    },
  );

  // 1. df-live/spec-reviews/ exists WITHOUT df-live/book.db while df3-live/book.db exists:
  //    must select df3-live strictly (ignoring decoy df-live/serve.env).
  {
    const home = await mkHome();
    const cap = join(home, "cap-legacy");
    const fakeBin = await makeFakeCurl(home, cap);
    await mkdir(join(home, ".local/state/df-live/spec-reviews"), { recursive: true, mode: 0o700 });
    await writeFile(
      join(home, ".local/state/df-live/serve.env"),
      "DF_OWNER_KEY=decoy-wrong-dir-key-000000000000000000000\nDF_PUBLIC_ORIGIN=https://decoy.example.test\n",
      { mode: 0o600 },
    );
    await mkdir(join(home, ".local/state/df3-live"), { recursive: true, mode: 0o700 });
    await writeFile(join(home, ".local/state/df3-live/book.db"), "legacy-book", { mode: 0o600 });
    const legacyKey = "legacy-active-owner-key-111111111111111111";
    await writeFile(
      join(home, ".local/state/df3-live/serve.env"),
      `# comment\r\nexport DF3_OWNER_KEY="${legacyKey}"\r\nDF3_PUBLIC_ORIGIN='https://legacy.example.test:7313'\r\n`,
      { mode: 0o600 },
    );

    const originRes = runSh(LOCAL_PUBLIC_ORIGIN_SH, home);
    assert.equal(originRes.status, 0);
    assert.equal(originRes.stdout.trim(), "https://legacy.example.test:7313");

    const apiRes = runSh(LOCAL_API_SH, home, [], fakeBin);
    assert.equal(apiRes.status, 0);
    assert.equal(await readFile(`${cap}.stdin`, "utf8"), ["Authorization:", "Bearer", legacyKey].join(" ") + "\n");
    assert.doesNotMatch(await readFile(`${cap}.argv`, "utf8"), new RegExp(legacyKey));

    const decision = JSON.stringify({ Ref: "ROUND_CAP", Reason: "literal $(text)" });
    const decideRes = runSh(LOCAL_DECIDE_SH, home, [decision], fakeBin);
    assert.equal(decideRes.status, 0);
    assert.equal(await readFile(`${cap}.stdin`, "utf8"), ["Authorization:", "Bearer", legacyKey].join(" ") + "\n");
    const argv = (await readFile(`${cap}.argv`, "utf8")).trim().split("\n");
    assert.deepEqual(argv.slice(-3), ["--data-raw", decision, DF3_LOCAL_DECIDE_URL]);
    assert.ok(!argv.join(" ").includes(legacyKey));

    const ansRes = runSh(LOCAL_ANSWER_SH, home, ['{"ID":"Q1"}'], fakeBin);
    assert.equal(ansRes.status, 0);
    assert.equal(await readFile(`${cap}.stdin`, "utf8"), ["Authorization:", "Bearer", legacyKey].join(" ") + "\n");
    assert.doesNotMatch(await readFile(`${cap}.argv`, "utf8"), new RegExp(legacyKey));
  }

  // 2. Canonical df-live/book.db exists with matching canonical + legacy serve.env (equal pair),
  //    and df3-live/spec-reviews/ exists without df3-live/book.db -> succeeds from df-live.
  {
    const home = await mkHome();
    const cap = join(home, "cap-canon");
    const fakeBin = await makeFakeCurl(home, cap);
    await mkdir(join(home, ".local/state/df-live"), { recursive: true, mode: 0o700 });
    await mkdir(join(home, ".local/state/df3-live/spec-reviews"), { recursive: true, mode: 0o700 });
    await writeFile(join(home, ".local/state/df-live/book.db"), "canon-book", { mode: 0o600 });
    const sameKey = "shared-equal-owner-key-222222222222222222=end";
    await writeFile(
      join(home, ".local/state/df-live/serve.env"),
      `DF_OWNER_KEY="${sameKey}"\nDF3_OWNER_KEY='${sameKey}'\nDF_PUBLIC_ORIGIN=https://canon.example.test\nDF3_PUBLIC_ORIGIN="https://canon.example.test"`,
      { mode: 0o600 },
    );

    const originRes = runSh(LOCAL_PUBLIC_ORIGIN_SH, home);
    assert.equal(originRes.status, 0);
    assert.equal(originRes.stdout.trim(), "https://canon.example.test");

    const apiRes = runSh(LOCAL_API_SH, home, [], fakeBin);
    assert.equal(apiRes.status, 0);
    assert.equal(await readFile(`${cap}.stdin`, "utf8"), ["Authorization:", "Bearer", sameKey].join(" ") + "\n");
  }

  // 3. Active df-live/book.db exists WITHOUT df-live/serve.env, while df3-live/serve.env exists:
  //    must FAIL CLOSED and never cross-read df3-live/serve.env.
  {
    const home = await mkHome();
    const cap = join(home, "cap-cross");
    const fakeBin = await makeFakeCurl(home, cap);
    await mkdir(join(home, ".local/state/df-live"), { recursive: true, mode: 0o700 });
    await mkdir(join(home, ".local/state/df3-live"), { recursive: true, mode: 0o700 });
    await writeFile(join(home, ".local/state/df-live/book.db"), "canon-book", { mode: 0o600 });
    await writeFile(
      join(home, ".local/state/df3-live/serve.env"),
      "DF3_OWNER_KEY=other-dir-secret-333333333333333333333\nDF3_PUBLIC_ORIGIN=https://other.example.test\n",
      { mode: 0o600 },
    );
    for (const [script, args] of [
      [LOCAL_API_SH, []],
      [LOCAL_ANSWER_SH, ['{"ID":"Q1"}']],
      [LOCAL_PUBLIC_ORIGIN_SH, []],
    ]) {
      const res = runSh(script, home, args, fakeBin);
      assert.notEqual(res.status, 0);
      assert.equal(res.stdout, "");
      assert.doesNotMatch(res.stdout + res.stderr, /other-dir-secret|other\.example\.test/);
      assert.equal(existsSync(`${cap}.stdin`), false);
    }
  }

  // 4. Both df-live/book.db and df3-live/book.db exist -> ALL helpers fail closed.
  {
    const home = await mkHome();
    const cap = join(home, "cap-both");
    const fakeBin = await makeFakeCurl(home, cap);
    await mkdir(join(home, ".local/bin"), { recursive: true });
    await writeFile(join(home, ".local/bin/dfc"), "#!/bin/sh\necho DFC_SHOULD_NOT_RUN >&2\nexit 99\n");
    await chmod(join(home, ".local/bin/dfc"), 0o755);
    for (const sub of ["df-live", "df3-live"]) {
      await mkdir(join(home, ".local/state", sub), { recursive: true, mode: 0o700 });
      await writeFile(join(home, ".local/state", sub, "book.db"), "book", { mode: 0o600 });
      await writeFile(
        join(home, ".local/state", sub, "serve.env"),
        "DF_OWNER_KEY=dual-book-secret-44444444444444444444\nDF_PUBLIC_ORIGIN=https://dual.example.test\n",
        { mode: 0o600 },
      );
    }
    for (const [script, args] of [
      [LOCAL_API_SH, []],
      [LOCAL_SCORECARD_SH, []],
      [factoryEventsRequest("0:0").script, []],
      [LOCAL_ANSWER_SH, ['{"ID":"Q1"}']],
      [LOCAL_PUBLIC_ORIGIN_SH, []],
      [LOCAL_STATUS_SH, []],
      [LOCAL_REQUEST_SH, ["darkfactory", "feature", "t", "o"]],
    ]) {
      const res = runSh(script, home, args, fakeBin);
      assert.notEqual(res.status, 0);
      assert.equal(res.stdout, "");
      assert.doesNotMatch(res.stdout + res.stderr, /dual-book-secret|dual\.example\.test|DFC_SHOULD_NOT_RUN/);
      assert.equal(existsSync(`${cap}.stdin`), false);
    }
  }

  // 5. Neither book.db exists (even with dirs + serve.env) AND symlinked book.db / state dir -> fail closed.
  {
    const home = await mkHome();
    const cap = join(home, "cap-none");
    const fakeBin = await makeFakeCurl(home, cap);
    await mkdir(join(home, ".local/state/df-live"), { recursive: true, mode: 0o700 });
    await writeFile(join(home, ".local/state/df-live/serve.env"), "DF_OWNER_KEY=no-book-secret-5555555555555555555555\n", { mode: 0o600 });
    for (const [script, args] of [
      [LOCAL_API_SH, []],
      [LOCAL_PUBLIC_ORIGIN_SH, []],
      [LOCAL_STATUS_SH, []],
      [LOCAL_REQUEST_SH, ["darkfactory", "feature", "t", "o"]],
    ]) {
      const res = runSh(script, home, args, fakeBin);
      assert.notEqual(res.status, 0);
      assert.equal(res.stdout, "");
      assert.doesNotMatch(res.stdout + res.stderr, /no-book-secret/);
    }
    assert.equal(existsSync(join(home, ".local/state/df-live/book.db")), false);
    assert.equal(existsSync(join(home, ".local/state/df3-live")), false);

    // Symlinked book.db must fail closed.
    const realTarget = join(home, "elsewhere.db");
    await writeFile(realTarget, "book", { mode: 0o600 });
    await symlink(realTarget, join(home, ".local/state/df-live/book.db"));
    const symRes = runSh(LOCAL_API_SH, home, [], fakeBin);
    assert.notEqual(symRes.status, 0);
    assert.equal(symRes.stdout, "");
  }

  // 6. Conflicting & duplicate DF_OWNER_KEY/DF3_OWNER_KEY and DF_PUBLIC_ORIGIN/DF3_PUBLIC_ORIGIN fail closed with 0 secret leak.
  for (const envBody of [
    "DF_OWNER_KEY=secret-left-666666666666666666666666\nDF3_OWNER_KEY=secret-right-77777777777777777777777\n",
    "DF_OWNER_KEY=secret-left-666666666666666666666666\nDF_OWNER_KEY=secret-left-666666666666666666666666\n",
    "DF3_OWNER_KEY=secret-right-77777777777777777777777\nDF3_OWNER_KEY=secret-right-77777777777777777777777\n",
  ]) {
    const home = await mkHome();
    const cap = join(home, "cap-conflict-key");
    const fakeBin = await makeFakeCurl(home, cap);
    await mkdir(join(home, ".local/state/df-live"), { recursive: true, mode: 0o700 });
    await writeFile(join(home, ".local/state/df-live/book.db"), "book", { mode: 0o600 });
    await writeFile(join(home, ".local/state/df-live/serve.env"), envBody, { mode: 0o600 });
    for (const [script, args] of [
      [LOCAL_API_SH, []],
      [LOCAL_SCORECARD_SH, []],
      [factoryEventsRequest("0:0").script, []],
      [LOCAL_ANSWER_SH, ['{"ID":"Q1"}']],
    ]) {
      const res = runSh(script, home, args, fakeBin);
      assert.notEqual(res.status, 0);
      assert.equal(res.stdout, "");
      assert.doesNotMatch(res.stdout + res.stderr, /secret-left|secret-right/);
      assert.equal(existsSync(`${cap}.stdin`), false);
    }
  }

  for (const envBody of [
    "DF_PUBLIC_ORIGIN=https://origin-a.example.test\nDF3_PUBLIC_ORIGIN=https://origin-b.example.test\n",
    "DF_PUBLIC_ORIGIN=https://origin-a.example.test\nDF_PUBLIC_ORIGIN=https://origin-a.example.test\n",
  ]) {
    const home = await mkHome();
    await mkdir(join(home, ".local/state/df-live"), { recursive: true, mode: 0o700 });
    await writeFile(join(home, ".local/state/df-live/book.db"), "book", { mode: 0o600 });
    await writeFile(join(home, ".local/state/df-live/serve.env"), envBody, { mode: 0o600 });
    const res = runSh(LOCAL_PUBLIC_ORIGIN_SH, home);
    assert.notEqual(res.status, 0);
    assert.equal(res.stdout, "");
    assert.doesNotMatch(res.stdout + res.stderr, /origin-a|origin-b/);
  }
});

test("W2R-P1-13: real dfc request --write --existing-only prevents second Book creation on disappearance race and keeps dfc status read-only", async (t) => {
  const workDir = await mkdtemp(join(tmpdir(), "herdr-dfc-race-"));
  t.after(() => rm(workDir, { recursive: true, force: true }));

  const realDfc = join(workDir, "dfc-real");
  execFileSync("go", ["build", "-o", realDfc, "./cmd/df3"], {
    cwd: join(repoRoot, "v3"),
    stdio: "pipe",
  });

  // 1. Disappearance race: df-live/book.db exists for the shell selector, then disappears
  //    (along with df-live/) immediately before real dfc request --write --existing-only runs.
  const raceHome = join(workDir, "race-home");
  await mkdir(join(raceHome, ".local/bin"), { recursive: true, mode: 0o700 });
  await mkdir(join(raceHome, ".local/state/df-live"), { recursive: true, mode: 0o700 });
  await writeFile(join(raceHome, ".local/state/df-live/book.db"), "vanishing", { mode: 0o600 });

  const raceWrapper = [
    "#!/bin/sh",
    'rm -rf "$HOME/.local/state/df-live"',
    `exec "${realDfc}" "$@"`,
  ].join("\n") + "\n";
  await writeFile(join(raceHome, ".local/bin/dfc"), raceWrapper);
  await chmod(join(raceHome, ".local/bin/dfc"), 0o755);

  const raceRes = spawnSync(
    "/bin/sh",
    ["-c", LOCAL_REQUEST_SH, "_", "darkfactory", "feature", "Race request", "Must not create book"],
    { env: { HOME: raceHome, PATH: process.env.PATH }, encoding: "utf8" },
  );
  assert.notEqual(raceRes.status, 0, "disappearance race must fail closed");
  assert.match(raceRes.stderr, /BOOK_OPEN/);
  assert.equal(existsSync(join(raceHome, ".local/state/df-live/book.db")), false, "must not recreate df-live/book.db");
  assert.equal(existsSync(join(raceHome, ".local/state/df-live")), false, "must not recreate df-live/");
  assert.equal(existsSync(join(raceHome, ".local/state/df3-live")), false, "must not create df3-live/");

  // 2. Positive real dfc: df-live/spec-reviews/ exists without df-live/book.db while a real
  //    initialized 0600 Book exists in df3-live/book.db. Both LOCAL_STATUS_SH (read-only) and
  //    LOCAL_REQUEST_SH (--existing-only) target df3-live/book.db without creating df-live/book.db.
  const liveHome = join(workDir, "live-home");
  await mkdir(join(liveHome, ".local/bin"), { recursive: true, mode: 0o700 });
  await mkdir(join(liveHome, ".local/state/df-live/spec-reviews"), { recursive: true, mode: 0o700 });
  await mkdir(join(liveHome, ".local/state/df3-live"), { recursive: true, mode: 0o700 });
  await symlink(realDfc, join(liveHome, ".local/bin/dfc"));

  // Seed a real initialized 0600 Book with enrolled darkfactory project in df3-live/book.db.
  const bookPath = join(liveHome, ".local/state/df3-live/book.db");
  const docsPath = join(workDir, "docs.json");
  const policyPath = join(workDir, "policy.json");
  const fleetPath = join(workDir, "fleet.yaml");
  await writeFile(docsPath, JSON.stringify({
    "herdr-app": { value: { spaces: [{ id: "sp-df", folder: workDir, name: "Darkfactory" }] } },
  }), { mode: 0o600 });
  await writeFile(policyPath, JSON.stringify({
    channel: "scope",
    route: { repoId: "darkfactory", base: "HEAD" },
  }), { mode: 0o600 });
  await writeFile(
    fleetPath,
    `projects:\n  - repo_id: darkfactory\n    repo_dir: ${workDir}\n    herdr_space_name: Darkfactory\n    channel: scope\n    policy: ${policyPath}\n`,
    { mode: 0o600 },
  );
  execFileSync(realDfc, [
    "import-fleet", "--write", "--book", bookPath, "--config", fleetPath, "--registry", docsPath,
  ], { env: { HOME: liveHome, PATH: process.env.PATH }, stdio: "pipe" });

  const statusRes = spawnSync("/bin/sh", ["-c", LOCAL_STATUS_SH], {
    env: { HOME: liveHome, PATH: process.env.PATH },
    encoding: "utf8",
  });
  assert.equal(statusRes.status, 0, statusRes.stderr);
  const statusJson = JSON.parse(statusRes.stdout);
  assert.equal(statusJson.projects.length, 1);
  assert.equal(statusJson.requests?.length ?? 0, 0);
  assert.equal(existsSync(join(liveHome, ".local/state/df-live/book.db")), false);

  const reqRes = spawnSync(
    "/bin/sh",
    ["-c", LOCAL_REQUEST_SH, "_", "darkfactory", "feature", "First request", "Appended to active book"],
    { env: { HOME: liveHome, PATH: process.env.PATH }, encoding: "utf8" },
  );
  assert.equal(reqRes.status, 0, reqRes.stderr);
  assert.equal(existsSync(join(liveHome, ".local/state/df-live/book.db")), false, "must never create a second Book in df-live");

  const statusAfter = spawnSync("/bin/sh", ["-c", LOCAL_STATUS_SH], {
    env: { HOME: liveHome, PATH: process.env.PATH },
    encoding: "utf8",
  });
  assert.equal(statusAfter.status, 0, statusAfter.stderr);
  assert.equal(JSON.parse(statusAfter.stdout).requests.length, 1);
});
