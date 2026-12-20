// Pure Darkfactory domain model, state normalization, DAG layout, and POSIX sh helpers
// for the unified Herdr Factory Map panel. Zero PII / zero hardcoded hostnames.

export const DF3_WEB_URL = "__DF_DF3_WEB_URL__";
const LOOPBACK = "http://127.0.0.1:7313";
export const STATE_PATH = "/api/state?mode=live";
export const SCORECARD_PATH = "/api/scorecard?window=24h";
export const DECIDE_PATH = "/api/decide?mode=live";
export const DF3_LOCAL_DECIDE_URL = LOOPBACK + DECIDE_PATH;
export const DF3_LOCAL_API_URL = LOOPBACK + STATE_PATH;
export const DF3_LOCAL_ANSWER_URL = "http://127.0.0.1:7313/api/answer?mode=live";
export const DF_BOOK_REL = ".local/state/df-live/book.db";
export const DF_SERVE_ENV_REL = ".local/state/df-live/serve.env";
export const DF_BIN_REL = ".local/bin/dfc";
export const DF3_BOOK_REL = DF_BOOK_REL;
export const DF3_SERVE_ENV_REL = DF_SERVE_ENV_REL;
export const DF3_BIN_REL = DF_BIN_REL;

const LEGACY_BOOK_REL = ".local/state/df3-live/book.db";
const LEGACY_BIN_REL = ".local/bin/df3";

export function isExpandedUrl(value) {
  if (typeof value !== "string") return false;
  const s = value.trim();
  if (!/^https:\/\/[^/\s]+/i.test(s) || /[?#\\\s]/.test(s) || s.includes("__DF")) return false;
  try {
    const u = new URL(s);
    return u.protocol === "https:" && Boolean(u.hostname) && !u.username && !u.password;
  } catch {
    return false;
  }
}

export function joinDf3Url(baseUrl, suffix = "/") {
  const cleanBase = String(baseUrl ?? "").trim().replace(/\/+$/, "");
  if (!cleanBase) return "";
  const cleanSuffix = suffix.startsWith("/") ? suffix : `/${suffix}`;
  return `${cleanBase}${cleanSuffix}`;
}

export const DF3_REMOTE_API_URL = joinDf3Url(DF3_WEB_URL, STATE_PATH);
export const DF3_REMOTE_DECIDE_URL = joinDf3Url(DF3_WEB_URL, DECIDE_PATH);
export const DF3_REMOTE_ANSWER_URL = joinDf3Url(DF3_WEB_URL, "/api/answer?mode=live");

// POSIX sh scripts executed on cloud-worker.
// Strict quoting invariant: zero backslash-escaped single quotes inside single quotes;
// control/quote chars use POSIX octal escapes (\042 = double quote, \047 = single quote).
// Active state dir is selected strictly by book.db regular-file existence (never directory
// existence), failing closed if both or neither exist or if any path is symlinked.
const SELECT_ACTIVE_STATE_SH = [
  "set -eu",
  'D1="$HOME/.local/state/df-live"',
  'D2="$HOME/.local/state/df3-live"',
  `B1="$HOME/${DF_BOOK_REL}"`,
  `B2="$HOME/${LEGACY_BOOK_REL}"`,
  'if [ -L "$D1" ] || [ -L "$D2" ] || [ -L "$B1" ] || [ -L "$B2" ]; then exit 4; fi',
  'if { [ -e "$B1" ] && [ ! -f "$B1" ]; } || { [ -e "$B2" ] && [ ! -f "$B2" ]; }; then exit 4; fi',
  'if [ -f "$B1" ]; then H1=1; else H1=0; fi',
  'if [ -f "$B2" ]; then H2=1; else H2=0; fi',
  'if [ "$H1" -eq 1 ] && [ "$H2" -eq 0 ]; then STATE_DIR="$D1"; BOOK="$B1"; elif [ "$H1" -eq 0 ] && [ "$H2" -eq 1 ]; then STATE_DIR="$D2"; BOOK="$B2"; else exit 4; fi',
];

const SELECT_BIN_SH = [
  `if [ -f "$HOME/${DF_BIN_REL}" ] && [ -x "$HOME/${DF_BIN_REL}" ]; then BIN="$HOME/${DF_BIN_REL}"; elif [ -f "$HOME/${LEGACY_BIN_REL}" ] && [ -x "$HOME/${LEGACY_BIN_REL}" ]; then BIN="$HOME/${LEGACY_BIN_REL}"; else exit 5; fi`,
];

const readServeEnvKeySh = (primaryKey, legacyKey, outVar) => [
  ...SELECT_ACTIVE_STATE_SH,
  'ENV_FILE="$STATE_DIR/serve.env"',
  '[ -f "$ENV_FILE" ] && [ ! -L "$ENV_FILE" ] && [ -r "$ENV_FILE" ] || exit 2',
  `CR=$(printf '\\r'); DQ=$(printf '\\042'); SQ=$(printf '\\047')`,
  'P_VAL=""; P_SEEN=0; L_VAL=""; L_SEEN=0',
  'while IFS= read -r LINE || [ -n "$LINE" ]; do ' +
    'LINE=${LINE%"$CR"}; ' +
    'LINE=${LINE#"${LINE%%[![:space:]]*}"}; ' +
    'LINE=${LINE%"${LINE##*[![:space:]]}"}; ' +
    'case "$LINE" in ""|\\#*) continue ;; esac; ' +
    'case "$LINE" in export[[:space:]]*) LINE=${LINE#export}; LINE=${LINE#"${LINE%%[![:space:]]*}"} ;; esac; ' +
    'case "$LINE" in *=*) ;; *) continue ;; esac; ' +
    'K=${LINE%%=*}; V=${LINE#*=}; ' +
    'K=${K%"${K##*[![:space:]]}"}; ' +
    'V=${V#"${V%%[![:space:]]*}"}; V=${V%"${V##*[![:space:]]}"}; ' +
    'case "$V" in "$DQ"*"$DQ") V=${V#"$DQ"}; V=${V%"$DQ"} ;; "$SQ"*"$SQ") V=${V#"$SQ"}; V=${V%"$SQ"} ;; esac; ' +
    'case "$V" in *"$CR"*) exit 6 ;; esac; ' +
    `if [ "$K" = "${primaryKey}" ]; then P_SEEN=$((P_SEEN + 1)); [ "$P_SEEN" -eq 1 ] || exit 6; P_VAL="$V"; ` +
    `elif [ "$K" = "${legacyKey}" ]; then L_SEEN=$((L_SEEN + 1)); [ "$L_SEEN" -eq 1 ] || exit 6; L_VAL="$V"; fi; ` +
    'done < "$ENV_FILE"',
  'if [ -n "$P_VAL" ] && [ -n "$L_VAL" ] && [ "$P_VAL" != "$L_VAL" ]; then exit 6; fi',
  `if [ -n "$P_VAL" ]; then ${outVar}="$P_VAL"; elif [ -n "$L_VAL" ]; then ${outVar}="$L_VAL"; else exit 3; fi`,
];

const localRead = (path) => [
  ...readServeEnvKeySh("DF_OWNER_KEY", "DF3_OWNER_KEY", "KEY"),
  `printf 'Authorization: %s %s\\n' Bearer "$KEY" | curl -fsS --max-time 14 -H @- '${LOOPBACK}${path}'`,
].join("; ");

export const LOCAL_API_SH = localRead(STATE_PATH);
export const LOCAL_SCORECARD_SH = localRead(SCORECARD_PATH);

// Only canonical, non-negative integer pairs may enter a request. Compare
// components numerically so 9:11 precedes 10:0 and 10:2 precedes 10:10.
export function validCursor(value) {
  if (value === "0:0") return true;
  return typeof value === "string" && /^[1-9]\d{0,15}:(?:0|[1-9]\d{0,15})$/.test(value) &&
    value.split(":").every((part) => Number.isSafeInteger(Number(part)));
}

export function compareCursors(a, b) {
  const [seqA, idxA] = a.split(":").map(Number);
  const [seqB, idxB] = b.split(":").map(Number);
  return seqA - seqB || idxA - idxB;
}

export function factoryEventsRequest(after = "0:0") {
  if (!validCursor(after)) throw new Error("Invalid event cursor");
  const path = `/api/factory-events?after=${after}&limit=50`;
  return { path, script: localRead(path) };
}

export const LOCAL_STATUS_SH = [
  ...SELECT_ACTIVE_STATE_SH,
  ...SELECT_BIN_SH,
  'exec "$BIN" status --book "$BOOK" --json',
].join("; ");

const localPost = (url) => [
  ...readServeEnvKeySh("DF_OWNER_KEY", "DF3_OWNER_KEY", "KEY"),
  'PAYLOAD="$1"',
  `printf 'Authorization: %s %s\\n' Bearer "$KEY" | curl -fsS --max-time 6 -X POST -H 'Content-Type: application/json' -H @- --data-raw "$PAYLOAD" '${url}'`,
].join("; ");

export const LOCAL_ANSWER_SH = localPost(DF3_LOCAL_ANSWER_URL);
export const LOCAL_DECIDE_SH = localPost(DF3_LOCAL_DECIDE_URL);

export const LOCAL_REQUEST_SH = [
  ...SELECT_ACTIVE_STATE_SH,
  ...SELECT_BIN_SH,
  'exec "$BIN" request --write --existing-only --book "$BOOK" --project "$1" --profile "$2" --text "$3" --outcome "$4"',
].join("; ");

export const LOCAL_PUBLIC_ORIGIN_SH = [
  ...readServeEnvKeySh("DF_PUBLIC_ORIGIN", "DF3_PUBLIC_ORIGIN", "ORIGIN"),
  `printf '%s\\n' "$ORIGIN"`,
].join("; ");

export const PROFILES = Object.freeze(["quick", "feature", "hardened", "research"]);

export const PROFILE_LABELS = Object.freeze({
  quick: "quick",
  feature: "feature",
  hardened: "hardened",
  research: "research",
});

export const PROJECT_REGISTRY = Object.freeze({
  darkfactory: { id: "darkfactory", name: "Darkfactory", rank: 1, defaultProfile: "feature", spaceId: "sp2238cfdea2b002629c14f78161fcf1dd" },
  optimization: { id: "optimization", name: "Optimization", rank: 2, defaultProfile: "feature", spaceId: "sp0a66ce0a3fa0909c588cf6c228251d2e" },
  "armwrestling-world-model": { id: "armwrestling-world-model", name: "Armwrestling", rank: 3, defaultProfile: "research", spaceId: "sp8939ba0f5d4f9b93dc1cf590771febc9" },
  "hilbert-agent": { id: "hilbert-agent", name: "Hilbert", rank: 4, defaultProfile: "hardened", spaceId: "sp12eaba5b0ab7bd4373adf448a39b68b0" },
  autoresearcher: { id: "autoresearcher", name: "Autoresearcher", rank: 5, defaultProfile: "research", spaceId: "spbda64bf3a7c9a7480151d43550f770fc" },
  "lh-interview-coach": { id: "lh-interview-coach", name: "LH Interview Coach", rank: 6, defaultProfile: "feature", spaceId: "spaa13abfbeeeecffbc1da25516b94e491" },
  "music-restoration": { id: "music-restoration", name: "Music Restoration", rank: 7, defaultProfile: "feature", spaceId: "sp71acfb4da1e600230efc40a64682cbba" },
  "personal-intel": { id: "personal-intel", name: "Personal Intel", rank: 8, defaultProfile: "hardened", spaceId: "sp55708f5b47c3f803c41f542ddee2a21f" },
  "bsu-cabinet-skill": { id: "bsu-cabinet-skill", name: "BSU Cabinet", rank: 9, defaultProfile: "quick", spaceId: "sp862d1d3c8fe42ebfa14daeadb1921d40" },
});

// The terminal map consumes labels, while the native panel needs full records.
export const PROJECTS = Object.freeze(Object.fromEntries(
  Object.values(PROJECT_REGISTRY).map(({ id, name }) => [id, name]),
));

export const CORE_HOSTS = Object.freeze(["cloud-worker", "cloud-hub", "cloud-brain"]);

const PROJECT_ID_RE = /^[a-z0-9][a-z0-9_-]{0,63}$/;
const TASK_ID_RE = /^T\d{1,6}$/;
const QUESTION_ID_RE = /^Q\d{1,6}$/;
const SHA_RE = /^[0-9a-f]{40}$/;

const STATUS_LABELS = Object.freeze({
  running: "В работе",
  checking: "Проверка",
  reviewing: "Приёмка",
  arbitrating: "Арбитраж",
  releasing: "Выпуск",
  done: "Готово",
  ok: "Готово",
  queued: "В очереди",
  waiting_deps: "Ожидание",
  waiting_owner: "Нужен владелец",
  rework: "Повтор",
  failed: "Ошибка",
  fail: "Ошибка",
  stopped: "Остановлено",
  timeout: "Таймаут",
  rate_limited: "Лимит",
  intake: "На входе",
  planning: "План",
  active: "Активна",
  open: "Открыт",
  answered: "Отвечено",
  skipped: "Пропущено",
  APPROVE: "Одобрено",
  REQUEST_CHANGES: "Доработка",
  DEADLOCK: "Разногласие",
  QUOTA_UNAVAILABLE: "Нет квоты",
  observed: "Активна",
});

export function statusLabel(status) {
  return STATUS_LABELS[status] ?? String(status ?? "—");
}

export function statusTone(status) {
  if (["done", "ok", "answered", "APPROVE", "verified_in_book"].includes(status)) return "done";
  if (["failed", "fail", "timeout", "rework", "rate_limited", "REQUEST_CHANGES", "DEADLOCK"].includes(status)) return "danger";
  if (["running", "checking", "reviewing", "arbitrating", "releasing", "waiting_owner", "open", "active"].includes(status)) return "accent";
  return "dim";
}

export function validTask(id) {
  return TASK_ID_RE.test(String(id ?? ""));
}

export function numericId(id) {
  const m = /(\d+)$/.exec(String(id ?? ""));
  return m ? Number(m[1]) : 0;
}

export function sanitizeText(value, limit = 500) {
  return String(value ?? "")
    .replace(/[\u0000-\u0008\u000b\u000c\u000e-\u001f\u007f-\u009f]/g, "")
    .trim()
    .slice(0, limit);
}

export function safeLogText(value, limit = 8192) {
  return String(value ?? "")
    .replace(/\u001b(?:\][^\u0007]*(?:\u0007|\u001b\\)|\[[0-?]*[ -/]*[@-~])/g, "")
    .replace(/[\u0000-\u0008\u000b-\u000d\u000e-\u001f\u007f\u0080-\u009f]/g, "")
    .replace(/-----BEGIN [^-\n]*PRIVATE KEY-----[\s\S]*?(?:-----END [^-\n]*PRIVATE KEY-----|$)/gi, "[REDACTED]")
    .split("\n")
    .map((line) => /(?:authorization|cookie|token|secret|password|passwd|credential|api[_-]?key|access[_-]?key(?:[_-]?id)?|private[_-]?key)["']?\s*[:=]|--(?:token|password|api-key)\s/i.test(line) ? "[REDACTED]" : line)
    .join("\n")
    .replace(/\b(?:Bearer|Basic)\s+[^\s,;]+|(?:sk-|gh[pousr]_|github_pat_|AIza|ya29\.|xox[baprs]-|AKIA|ASIA)[A-Za-z\d._-]{8,}|eyJ[\w-]+\.[\w-]+\.[\w-]+|:\/\/[^\s/@]+:[^\s/@]+@/gi, "[REDACTED]")
    .replace(/^[A-Za-z0-9+/=]{32,}\s*$/gm, (line) => /^(?:[0-9a-f]{40}|[0-9a-f]{64})\s*$/i.test(line) ? line : "[REDACTED]")
    .replace(/[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]{2,}/gi, "[redacted-email]")
    .replace(/[a-z0-9._%+-]+%40[a-z0-9.-]+\.[a-z]{2,}/gi, "[redacted-email]")
    .replace(/\/(?:home|users)\/[\w.-]+/gi, "[redacted-home]")
    .slice(0, limit);
}

const EVENT_LABELS = Object.freeze({
  task_done: "Task completed",
  task_waiting_owner: "Needs you",
  red_stop: "Red Stop",
  rework_limit: "Rework limit",
  task_failed: "Task failed",
  spec_review_completed: "Spec review completed",
  fast_track_submitted: "Fast track submitted",
});

function factoryEvent(item) {
  const kind = item?.kind ?? item?.type ?? item?.Kind ?? item?.Type;
  if (typeof kind !== "string" || !Object.hasOwn(EVENT_LABELS, kind)) return null;
  const clean = (value) => typeof value === "string"
    ? safeLogText(value, 180).replace(/\s+/g, " ").trim() : "";
  const task = clean(item.task ?? item.task_id ?? item.Task);
  const project = clean(item.project ?? item.project_id ?? item.Project);
  const message = clean(item.message ?? item.summary ?? item.body ?? item.title ?? item.Message);
  const cursor = item.cursor ?? item.Cursor ?? `${item.seq ?? item.Seq}:${item.idx ?? item.Idx}`;
  const warning = ["red_stop", "rework_limit", "task_failed", "task_waiting_owner"].includes(kind);
  return {
    cursor: validCursor(cursor) ? cursor : null,
    title: EVENT_LABELS[kind],
    body: [project, task, message].filter(Boolean).join(" · "),
    level: warning ? "warning" : "info",
  };
}

export function normalizeFactoryEvents(raw) {
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) return null;
  const events = raw.events ?? raw.Events;
  if (events != null && !Array.isArray(events)) return null;
  const rows = (items) => (Array.isArray(items) ? items : [])
    .map(factoryEvent).filter(Boolean)
    .sort((a, b) => compareCursors(a.cursor ?? "0:0", b.cursor ?? "0:0"));
  const next = raw.next_cursor ?? raw.NextCursor;
  return {
    nextCursor: validCursor(next) ? next : null,
    events: rows(events),
    recent: rows(raw.recent_events ?? raw.RecentEvents),
  };
}

// The live API supplies both rollups in one response. A null meter differs
// from a measured zero, including on a free metered run.
export function normalizeFactoryScorecard(raw) {
  const windows = {};
  for (const key of ["24h", "7d"]) {
    const row = raw?.[`summary_${key}`];
    if (!row || typeof row !== "object" || Array.isArray(row)) continue;
    const counts = [row.accepted_in_book, row.intermediate_workers_done, row.published];
    if (![...counts, row.first_pass_rate, row.tokens_in, row.tokens_out, row.cost_micro].some(Number.isFinite)) continue;
    const tokensKnown = Number.isFinite(row.tokens_in) && Number.isFinite(row.tokens_out);
    windows[key] = {
      accepted: row.accepted_in_book,
      intermediate: row.intermediate_workers_done,
      published: row.published,
      firstPassPct: Number.isFinite(row.first_pass_rate) ? row.first_pass_rate * 100 : null,
      tokens: tokensKnown ? row.tokens_in + row.tokens_out : null,
      costUsd: Number.isFinite(row.cost_micro) ? row.cost_micro / 1_000_000 : null,
      unmetered: row.cost_micro === null,
    };
  }
  return Object.keys(windows).length ? windows : null;
}

function defaultOptionsForKind(kind) {
  if (kind === "auth") {
    return [
      { text: "Повторить после восстановления доступа", recommended: true },
      { text: "Остановить задачу", recommended: false },
    ];
  }
  if (kind === "release_confirm") {
    return [
      { text: "Подтвердить push и deploy", recommended: true },
      { text: "Остановить выпуск", recommended: false },
    ];
  }
  if (kind === "timer") {
    return [
      { text: "Снизить до 4", recommended: true },
      { text: "Сохранить", recommended: false },
    ];
  }
  return [
    { text: "Оставить на паузе", recommended: true },
    { text: "Остановить задачу", recommended: false },
  ];
}

function valuesOf(objOrArr) {
  if (Array.isArray(objOrArr)) return objOrArr;
  if (objOrArr && typeof objOrArr === "object") return Object.values(objOrArr);
  return [];
}

// Keep in sync with the Observatory projection in web/src/model.ts. Expiry
// uses the Book timestamp, never the workstation's clock.
export function actionableSpecReviews(state) {
  const maxRounds = state.MaxSpecReviewRounds ?? 5;
  const reviews = valuesOf(state.SpecReviews);
  const latest = new Map();
  for (const review of reviews) {
    if (review.Round > (latest.get(review.CaseID)?.Round ?? 0)) latest.set(review.CaseID, review);
  }
  const active = valuesOf(state.Decisions).filter((d) =>
    d.Actor === "owner" && d.Kind === "spec_finding" && d.At <= state.At &&
    (!d.ExpiresAt || d.ExpiresAt > state.At) && !state.Signals?.[`decision_revoked:${d.ID}`]);
  return [...latest.values()].flatMap((review) => {
    if (review.Status === "pass") return [];
    const atCap = review.Round >= maxRounds;
    // Exclude capped cases already superseded by a successor Round 1 on the same spec.
    if (atCap && reviews.some((other) =>
      other.CaseID !== review.CaseID && other.Project === review.Project &&
      other.SpecPath === review.SpecPath && other.Round === 1 && other.At >= review.At)) {
      return [];
    }
    const decisions = active.filter((d) => d.Project === review.Project && d.CaseID === review.CaseID);
    const needsRoundCapReset = atCap && !decisions.some((d) =>
      d.Ref === "ROUND_CAP" && d.Outcome === "approved" && !state.Signals?.[`decision_consumed:${d.ID}`]);
    // At round cap, book.approvedHistoricalReset only clears findings on approved or selected_option.
    const pendingDecisions = (review.Findings ?? []).filter((f) =>
      (f.Status === "open" || f.Status === "still_open") && f.ResolutionMarker === "User decision needed" &&
      !decisions.some((d) => d.Ref === f.ID && (!atCap || d.Outcome === "approved" || d.Outcome === "selected_option")));
    return needsRoundCapReset || pendingDecisions.length
      ? [{ review, maxRounds, needsRoundCapReset, pendingDecisions }] : [];
  });
}

/**
 * Normalizes EITHER `GET /api/state?mode=live` (PascalCase)
 * OR `dfc status --book ... --json` (lowercase) into a single canonical shape.
 */
export function normalizeDf3State(raw, source = "api_local") {
  if (!raw || typeof raw !== "object" || Array.isArray(raw) || raw.Demo === true || raw.demo === true) {
    throw new Error("invalid Darkfactory payload");
  }
  const isApiShape = Object.hasOwn(raw, "Tasks");
  const rawTasks = isApiShape ? raw.Tasks : raw.tasks;
  // An empty Go slice may be null. Missing or malformed tasks aren't a live zero.
  if (typeof rawTasks !== "object") throw new Error("invalid Darkfactory tasks");
  const atMs = Number(isApiShape ? raw.At : raw.at_ms) || Date.now();
  const writable = isApiShape ? raw.Writable === true : raw.writable === true;
  const slots = Number(isApiShape ? raw.Slots : raw.slots) || 0;
  const freeMiB = Number(isApiShape ? raw.Free : raw.free_mib) || 0;

  const projectMap = new Map();
  for (const base of Object.values(PROJECT_REGISTRY)) {
    projectMap.set(base.id, { ...base, slots: 0, publish: false, enrolled: false });
  }
  for (const p of valuesOf(isApiShape ? raw.Projects : raw.projects)) {
    const id = String(p?.ID ?? p?.id ?? "").trim();
    if (!id) continue;
    const known = PROJECT_REGISTRY[id];
    projectMap.set(id, {
      id,
      name: String(p?.Name ?? p?.name ?? known?.name ?? id),
      rank: Number(p?.Rank ?? p?.rank ?? known?.rank ?? 99),
      slots: Number(p?.Slots ?? p?.slots ?? 0),
      publish: Boolean(p?.Push ?? p?.publish),
      defaultProfile: String(p?.DefaultProfile ?? p?.default_profile ?? known?.defaultProfile ?? "feature"),
      spaceId: p?.Space || p?.space || known?.spaceId || null,
      enrolled: true,
    });
  }
  const projects = [...projectMap.values()].sort((a, b) => a.rank - b.rank || a.id.localeCompare(b.id));

  const requests = valuesOf(isApiShape ? raw.Requests : raw.requests)
    .map((r) => ({
      id: String(r?.ID ?? r?.id ?? ""),
      project: String(r?.Project ?? r?.project ?? ""),
      profile: String(r?.Profile ?? r?.profile ?? "feature") || "feature",
      status: String(r?.Status ?? r?.status ?? "active"),
      title: sanitizeText(r?.Title ?? r?.title ?? r?.ID ?? r?.id ?? "", 180),
      outcome: sanitizeText(r?.Outcome ?? r?.outcome ?? "", 280),
      created: Number(r?.Created ?? r?.created ?? 0),
    }))
    .filter((r) => Boolean(r.id));

  const tasks = valuesOf(rawTasks)
    .map((t) => ({
      id: String(t?.ID ?? t?.id ?? ""),
      request: String(t?.Request ?? t?.request ?? ""),
      project: String(t?.Project ?? t?.project ?? ""),
      profile: String(t?.Profile ?? t?.profile ?? "feature") || "feature",
      title: sanitizeText(t?.Title ?? t?.title ?? t?.ID ?? t?.id ?? "", 180),
      role: String(t?.Role ?? t?.role ?? "worker"),
      status: String(t?.Status ?? t?.status ?? "queued"),
      sha: String(t?.SHA ?? t?.sha ?? ""),
      branch: String(t?.Branch ?? t?.branch ?? ""),
      release: String(t?.Release ?? t?.release ?? "unverified"),
      verified: String(t?.Verified ?? t?.verified ?? ""),
      priority: Number(t?.Priority ?? t?.priority ?? 3),
      rework: Number(t?.Rework ?? t?.rework ?? 0),
      deps: Array.isArray(t?.Deps ?? t?.deps) ? [...(t.Deps ?? t.deps)].map(String) : [],
    }))
    .filter((t) => Boolean(t.id))
    .sort((a, b) => numericId(a.id) - numericId(b.id));

  const runs = valuesOf(isApiShape ? raw.Runs : raw.runs)
    .map((r) => ({
      id: String(r?.ID ?? r?.id ?? ""),
      task: String(r?.Task ?? r?.task ?? ""),
      role: String(r?.Role ?? r?.role ?? "worker"),
      provider: String(r?.Provider ?? r?.provider ?? ""),
      model: String(r?.Model ?? r?.model ?? ""),
      family: String(r?.Family ?? r?.family ?? ""),
      machine: String(r?.Machine ?? r?.machine ?? "cloud-worker"),
      tab: String(r?.Tab ?? r?.tab ?? ""),
      ctxPct: r?.ContextPct ?? r?.ctx_pct ?? null,
      status: String(r?.Status ?? r?.status ?? ""),
      verdict: String(r?.Verdict ?? r?.verdict ?? ""),
      sha: String(r?.SHA ?? r?.sha ?? ""),
      start: Number(r?.Start ?? r?.start ?? 0),
      end: Number(r?.End ?? r?.end ?? 0),
      detail: sanitizeText(r?.Error ?? r?.detail ?? "", 360),
    }))
    .filter((r) => Boolean(r.id));

  const checks = valuesOf(isApiShape ? raw.Checks : raw.checks).map((c) => ({
    id: String(c?.ID ?? c?.id ?? ""),
    run: String(c?.Run ?? c?.run ?? ""),
    path: String(c?.Path ?? c?.path ?? ""),
    passed: Number(c?.Passed ?? c?.passed ?? 0),
    failed: Number(c?.Failed ?? c?.failed ?? 0),
    exit: Number(c?.Exit ?? c?.exit ?? 0),
  }));

  const proofs = valuesOf(isApiShape ? raw.Proofs : raw.proofs)
    .map((p) => {
      const failed = String(p?.Failed ?? p?.failed ?? "");
      const l2 = String(p?.L2 ?? p?.l2 ?? "");
      const l2Skipped = Boolean(p?.L2Skipped ?? p?.l2_skipped);
      const published = typeof p?.published === "boolean"
        ? p.published
        : Boolean(!failed && p?.Smoke && p?.Deploy && p?.Push && p?.CI);
      const accepted = typeof p?.accepted === "boolean"
        ? p.accepted
        : Boolean(!failed && (l2 || l2Skipped) && (p?.L1 || p?.Files || p?.checks));
      return {
        id: String(p?.ID ?? p?.id ?? ""),
        task: String(p?.Task ?? p?.task ?? ""),
        sha: String(p?.SHA ?? p?.sha ?? ""),
        accepted,
        published,
        checks: Number(p?.Files ?? p?.checks ?? 0),
        l2,
        l2Skipped,
        failed,
        rollback: String(p?.Rollback ?? p?.rollback ?? ""),
        at: Number(p?.At ?? p?.at ?? 0),
      };
    })
    .filter((p) => Boolean(p.id))
    .sort((a, b) => numericId(b.id) - numericId(a.id));

  const rawQuestions = isApiShape
    ? valuesOf(raw.Questions).filter((q) => String(q?.Status ?? q?.status) === "open")
    : valuesOf(raw.open_questions);
  const openQuestions = rawQuestions
    .map((q) => {
      const kind = String(q?.Kind ?? q?.kind ?? "decision");
      const rawOpts = Array.isArray(q?.Options ?? q?.options) ? (q.Options ?? q.options) : null;
      const options = rawOpts && rawOpts.length
        ? rawOpts.map((o) => ({
            text: sanitizeText(o?.Text ?? o?.text ?? "", 160),
            recommended: Boolean(o?.Recommended ?? o?.recommended),
          }))
        : defaultOptionsForKind(kind);
      return {
        id: String(q?.ID ?? q?.id ?? ""),
        task: String(q?.Task ?? q?.task ?? ""),
        project: String(q?.Project ?? q?.project ?? ""),
        kind,
        text: sanitizeText(q?.Text ?? q?.text ?? "", 320),
        sha: String(q?.SHA ?? q?.sha ?? ""),
        autoMs: Number(q?.Auto ?? q?.auto_ms ?? 0) || 0,
        options,
      };
    })
    .filter((q) => Boolean(q.id));

  const rawHosts = {};
  if (isApiShape && raw.Hosts && typeof raw.Hosts === "object") {
    Object.assign(rawHosts, raw.Hosts);
  } else if (Array.isArray(raw.hosts)) {
    for (const h of raw.hosts) {
      const id = String(h?.machine ?? h?.Machine ?? h?.id ?? "").trim();
      if (id) rawHosts[id] = h;
    }
  }
  const hostNames = new Set([...CORE_HOSTS, ...Object.keys(rawHosts)]);
  const hosts = [...hostNames]
    .sort((a, b) => {
      const ia = CORE_HOSTS.indexOf(a);
      const ib = CORE_HOSTS.indexOf(b);
      if (ia !== -1 || ib !== -1) return (ia === -1 ? 99 : ia) - (ib === -1 ? 99 : ib);
      return a.localeCompare(b);
    })
    .map((id) => {
      const h = rawHosts[id];
      const activeRuns = runs.filter((r) => r.machine === id && !r.end);
      if (!h) {
        return {
          id,
          role: id === "cloud-worker" ? "worker" : id === "cloud-hub" ? "hub" : id === "cloud-brain" ? "brain" : "host",
          online: false,
          hasSample: false,
          cpu: 0,
          freeMiB: id === "cloud-worker" ? freeMiB : 0,
          totalMiB: 0,
          disk: 0,
          load: null,
          activeRuns,
        };
      }
      return {
        id,
        role: String(h.Role ?? h.role ?? "worker"),
        online: (h.Online ?? h.online) !== false,
        hasSample: true,
        cpu: Math.round(Number(h.CPU ?? h.cpu ?? 0)),
        freeMiB: Math.round(Number(h.Free ?? h.free_mib ?? 0)),
        totalMiB: Math.round(Number(h.Total ?? h.total_mib ?? 0)),
        disk: Math.round(Number(h.Disk ?? h.disk ?? 0)),
        load: typeof (h.Load ?? h.load) === "number" ? (h.Load ?? h.load) : null,
        activeRuns,
      };
    });

  const rawQuota = (isApiShape ? raw.Quota : raw.quota) ?? {};
  const quota = Object.entries(rawQuota)
    .filter(([, v]) => typeof v === "number" && Number.isFinite(v))
    .map(([key, pct]) => ({ key, pct: Math.max(0, Math.min(100, Math.round(pct))) }))
    .sort((a, b) => a.key.localeCompare(b.key));

  const rawProbes = (isApiShape ? raw.Probes : raw.probes) ?? {};
  const probes = Object.entries(rawProbes)
    .map(([provider, val]) => ({
      provider,
      state: typeof val === "string" ? val : String(val?.state ?? ""),
    }))
    .filter((p) => p.state && !quota.some((q) => q.key.toLowerCase().startsWith(p.provider.toLowerCase())))
    .sort((a, b) => a.provider.localeCompare(b.provider));

  const rawQueue = isApiShape ? raw.Queue : raw.queue;
  const queue = Array.isArray(rawQueue) ? rawQueue
    : tasks.filter((task) => ["queued", "rework"].includes(task.status)).map((task) => task.id);

  const specActions = actionableSpecReviews(raw);
  const specDecisionCount = specActions.reduce((n, a) => n + Number(a.needsRoundCapReset) + a.pendingDecisions.length, 0);
  return {
    source,
    atMs,
    writable,
    specActions,
    specDecisionCount,
    slots,
    freeMiB,
    projects,
    requests,
    tasks,
    runs,
    checks,
    proofs,
    openQuestions,
    hosts,
    quota,
    probes,
    queue,
  };
}

export const ACTIVE_STATUSES = new Set(["running", "checking", "reviewing", "arbitrating", "releasing"]);
const OPEN_STATUSES = new Set(["waiting_owner", "rework", "queued", "waiting_deps"]);

export function requestTier(req, state) {
  const tasks = state.tasks.filter((t) => t.request === req.id);
  const taskIds = new Set(tasks.map((t) => t.id));
  const hasLiveRun = state.runs.some((r) => taskIds.has(r.task) && !r.end && r.status === "running");
  if (hasLiveRun || tasks.some((t) => ACTIVE_STATUSES.has(t.status))) return 3;
  if (["intake", "planning"].includes(req.status) || tasks.some((t) => OPEN_STATUSES.has(t.status))) return 2;
  if (req.status === "done" || tasks.some((t) => t.status === "done")) return 1;
  return 0;
}

export function sortRequests(state, projectFilter = "") {
  const filtered = state.requests.filter((r) => !projectFilter || r.project === projectFilter);
  return [...filtered].sort((a, b) => {
    const td = requestTier(b, state) - requestTier(a, state);
    if (td !== 0) return td;
    const cd = (b.created || 0) - (a.created || 0);
    if (cd !== 0) return cd;
    return numericId(b.id) - numericId(a.id);
  });
}

export function pickActiveRequest(state, selectedId = "", projectFilter = "") {
  const sorted = sortRequests(state, projectFilter);
  if (selectedId) {
    const exact = sorted.find((r) => r.id === selectedId);
    if (exact) return exact;
  }
  return sorted[0] ?? null;
}

export function dagLayers(tasks) {
  const pending = new Set(tasks.map((t) => t.id));
  const cols = [];
  while (pending.size) {
    const next = tasks.filter((t) => pending.has(t.id) && !(t.deps ?? []).some((d) => pending.has(d)));
    if (!next.length) {
      cols.push(tasks.filter((t) => pending.has(t.id)));
      break;
    }
    cols.push(next);
    for (const t of next) pending.delete(t.id);
  }
  return cols;
}

export function buildTaskPipeline(task, state) {
  const tr = state.runs.filter((r) => r.task === task.id);
  const workerRun = tr.filter((r) => r.role === "worker" || r.role === "teamlead").at(-1);
  const checkRun = tr.filter((r) => r.role === "check").at(-1);
  const reviewRun = tr.filter((r) => r.role === "critic" || r.role === "arbiter").at(-1);
  const proof = state.proofs.find((p) => p.task === task.id);

  const wStatus = workerRun
    ? workerRun.status === "running"
      ? "running"
      : workerRun.status === "ok"
        ? "done"
        : workerRun.status
    : task.status === "running"
      ? "running"
      : task.status === "done"
        ? "done"
        : task.status === "stopped"
          ? "stopped"
          : "waiting_deps";
  const wSub = workerRun
    ? [workerRun.provider, workerRun.model || workerRun.family].filter(Boolean).join("/") || "worker"
    : "agy";

  const l1Status = checkRun
    ? checkRun.status === "running"
      ? "checking"
      : checkRun.status === "ok"
        ? "done"
        : task.status === "rework"
          ? "rework"
          : checkRun.status
    : proof?.checks
      ? "done"
      : task.status === "checking"
        ? "checking"
        : "waiting_deps";
  const l1Sub = proof?.checks ? `${proof.checks} ✓` : checkRun ? statusLabel(checkRun.status) : "Docker L1";

  const l2Status = proof?.l2Skipped
    ? "skipped"
    : reviewRun
      ? reviewRun.status === "running"
        ? "reviewing"
        : reviewRun.verdict === "APPROVE"
          ? "done"
          : reviewRun.verdict === "REQUEST_CHANGES"
            ? "rework"
            : reviewRun.verdict === "DEADLOCK"
              ? "fail"
              : reviewRun.status
      : task.status === "reviewing"
        ? "reviewing"
        : "waiting_deps";
  const l2Sub = proof?.l2Skipped
    ? "quick"
    : reviewRun
      ? [reviewRun.provider || reviewRun.family, reviewRun.verdict && reviewRun.verdict !== "DONE" ? statusLabel(reviewRun.verdict) : ""].filter(Boolean).join(" · ")
      : "Codex L2";

  const pStatus = proof
    ? proof.failed
      ? "fail"
      : proof.published || proof.accepted
        ? "done"
        : "waiting_deps"
    : task.release === "verified_in_book" || task.status === "done"
      ? "done"
      : "waiting_deps";
  const pSub = proof
    ? `${proof.id} · ${proof.published ? "Выпуск" : proof.accepted ? "Книга" : proof.failed || "Proof"}`
    : "Proof";

  return [
    { key: "worker", label: "Worker", status: wStatus, sub: wSub, sha: workerRun?.sha || task.sha },
    { key: "l1", label: "L1", status: l1Status, sub: l1Sub },
    { key: "l2", label: "L2", status: l2Status, sub: l2Sub },
    { key: "proof", label: "Proof", status: pStatus, sub: pSub, sha: proof?.sha || task.sha },
  ];
}

export function groupByProject(state) {
  return state.projects.map((proj) => {
    const requests = sortRequests(state, proj.id);
    const tasks = state.tasks.filter((t) => t.project === proj.id);
    const openQuestions = state.openQuestions.filter((q) => q.project === proj.id);
    const activeCount = tasks.filter((t) => ACTIVE_STATUSES.has(t.status) || OPEN_STATUSES.has(t.status)).length;
    return { project: proj, requests, tasks, openQuestions, activeCount };
  });
}

export function matchSpaceForProject(projectId, liveSpaces = [], known = PROJECT_REGISTRY[projectId]) {
  const candidates = liveSpaces.filter((s) => (s?.repo_id ?? s?.repoId ?? projectId) === projectId);
  const exact = candidates.filter((s) => known?.spaceId &&
    (s?.id === known.spaceId || String(s?.id ?? "").endsWith(`/${known.spaceId}`)));
  if (exact.length) return exact.length === 1 ? exact[0] : null;
  const byRepo = candidates.filter((s) => (s?.repo_id ?? s?.repoId) === projectId);
  if (byRepo.length) return byRepo.length === 1 ? byRepo[0] : null;
  const targetName = String(known?.name ?? projectId).trim().toLowerCase();
  const byName = candidates.filter((s) => String(s?.name ?? "").trim().toLowerCase() === targetName);
  return byName.length === 1 ? byName[0] : null;
}

export function findHerdrTargetForTask(task, state, liveSpaces = [], liveTerminals = [], livePanes = []) {
  if (!task?.id) return null;
  const taskRuns = state.runs.filter((r) => r.task === task.id && !r.end && r.status === "running");
  const runIds = new Set(taskRuns.map((r) => r.id));
  const runTabs = new Set(taskRuns.map((r) => r.tab).filter(Boolean));
  const project = state.projects?.find((p) => p.id === task.project);
  const space = matchSpaceForProject(task.project, liveSpaces, project);

  const matchingTerms = liveTerminals.filter((term) => {
    if (!term?.address || (term.state && term.state !== "live")) return false;
    const labels = term.labels ?? {};
    if (labels["darkfactory.task"] && labels["darkfactory.task"] !== task.id) return false;
    if (labels["darkfactory.run"] && !runIds.has(labels["darkfactory.run"])) return false;
    return (
      runIds.has(term.name) ||
      runTabs.has(term.name) ||
      labels["darkfactory.task"] === task.id ||
      runIds.has(labels["darkfactory.run"])
    );
  });
  if (matchingTerms.length > 1) return null;
  const matchingTerm = matchingTerms[0];
  if (matchingTerm) {
    const inPane = livePanes.some((p) => p?.terminal === matchingTerm.address);
    return {
      kind: inPane ? "pane" : "keep",
      terminal: matchingTerm.address,
      spaceId: space?.id ?? null,
    };
  }

  if (space) {
    const tabs = Array.isArray(space.tabs) ? space.tabs : [];
    const matchingTabs = tabs.filter((tab) => {
      const n = String(tab?.name ?? "");
      return runIds.has(n) || runTabs.has(n) || n.split(/[^a-z0-9]+/i).includes(task.id);
    });
    if (matchingTabs.length > 1) return null;
    const matchingTab = matchingTabs[0];
    if (matchingTab) {
      return { kind: "tab", spaceId: space.id, tabId: matchingTab.id };
    }
    return { kind: "space", spaceId: space.id, tabId: null };
  }
  return null;
}

export function normalizeRequestParams({ project, profile, text, outcome, bookPath }) {
  const proj = String(project ?? "").trim();
  const prof = String(profile ?? "feature").trim() || "feature";
  const cleanText = sanitizeText(text, 2000);
  const cleanOutcome = sanitizeText(outcome, 1000);
  if (!PROJECT_ID_RE.test(proj)) throw new Error("invalid project");
  if (!PROFILES.includes(prof)) throw new Error("invalid profile");
  if (!cleanText) throw new Error("text required");
  if (!cleanOutcome) throw new Error("outcome required");
  return {
    project: proj,
    profile: prof,
    text: cleanText,
    outcome: cleanOutcome,
    bookPath: bookPath || DF_BOOK_REL,
  };
}

export function buildRequestCommandArgs(params) {
  const req = normalizeRequestParams(params);
  return [
    "request",
    "--write",
    "--existing-only",
    "--book",
    req.bookPath,
    "--project",
    req.project,
    "--profile",
    req.profile,
    "--text",
    req.text,
    "--outcome",
    req.outcome,
  ];
}

export function buildAnswerPayload({ question, choice, reason }) {
  const id = String(question?.id ?? "").trim();
  const sha = String(question?.sha ?? "").trim();
  const idx = Number(choice);
  const opts = Array.isArray(question?.options) ? question.options : [];
  if (!QUESTION_ID_RE.test(id)) throw new Error("invalid question id");
  if (!SHA_RE.test(sha)) throw new Error("invalid question sha");
  if (!Number.isSafeInteger(idx) || idx < 0 || idx >= opts.length) throw new Error("invalid choice");
  const cleanReason = sanitizeText(reason || opts[idx]?.text || "", 500);
  if (!cleanReason) throw new Error("reason required");
  return { ID: id, SHA: sha, Choice: idx, Reason: cleanReason };
}
