// Standalone cloud-worker collector. Only aggregate counts and OAuth metadata
// cross the worker boundary; local usage is not a subscription quota.
import { constants, lstat, open, readdir } from 'node:fs/promises';
import { homedir } from 'node:os';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';

export const PILOT_MODELS = Object.freeze([
  'gemini-4-neon', 'gemini-4-carbon', 'gemini-4-hydrogen', 'gemini-3.5-flash-lite', 'gemini-helium',
]);
export const PILOT_END_MS = Date.UTC(2027, 0, 9);
export const RATE_LIMIT_WINDOW_MS = 15 * 60 * 1000;
export const MAX_CLOCK_SKEW_MS = 60 * 1000;

const PROVIDER = 'google-ai-ultra';
const DAY_MS = 86_400_000;
const MIB = 1024 * 1024;
const RATE_LIMIT = /\b429\b|RESOURCE_EXHAUSTED|quota.?exceeded|rate[- ]?limit/i;

function parse(text) {
  try { return JSON.parse(text); } catch { return null; }
}

// Recheck the opened file and bound the read even if a session is growing.
async function readRegular(path, limit) {
  let file;
  try {
    const before = await lstat(path);
    if (!before.isFile() || before.size > limit) return null;
    file = await open(path, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
    const stat = await file.stat();
    if (!stat.isFile() || stat.size > limit || stat.dev !== before.dev || stat.ino !== before.ino) return null;
    const buffer = Buffer.alloc(stat.size);
    let offset = 0;
    while (offset < buffer.length) {
      const { bytesRead } = await file.read(buffer, offset, buffer.length - offset);
      if (!bytesRead) break;
      offset += bytesRead;
    }
    return buffer.toString('utf8', 0, offset);
  } catch {
    return null;
  } finally {
    await file?.close();
  }
}

async function oauthMetadata(authPath, nowMs) {
  const entry = parse(await readRegular(authPath, MIB))?.[PROVIDER];
  if (!entry || typeof entry !== 'object' || Array.isArray(entry)) {
    return { status: 'disconnected', hasRefresh: false, expiresAtMs: null };
  }
  const hasAccess = typeof entry.access === 'string' && entry.access.length > 0;
  const hasRefresh = typeof entry.refresh === 'string' && entry.refresh.length > 0;
  const expiresAtMs = Number.isFinite(entry.expires) ? entry.expires : null;
  const connected = hasAccess && expiresAtMs !== null && expiresAtMs > nowMs;
  return { status: connected ? 'connected' : 'expired', hasRefresh, expiresAtMs };
}

async function entries(dir) {
  try {
    if (!(await lstat(dir)).isDirectory()) return [];
    return await readdir(dir, { withFileTypes: true });
  } catch {
    return [];
  }
}

async function* sessionLogs(sessionsDir) {
  for (const slug of await entries(sessionsDir)) {
    if (!slug.isDirectory()) continue;
    const dir = join(sessionsDir, slug.name);
    for (const file of await entries(dir)) {
      if (!file.isFile() || !file.name.endsWith('.jsonl')) continue;
      const text = await readRegular(join(dir, file.name), 16 * MIB);
      if (text) yield text;
    }
  }
}

const counts = () => ({ requests: 0, input: 0, cacheRead: 0, output: 0 });
const bucket = () => ({ ...counts(), byModel: Object.fromEntries(PILOT_MODELS.map(model => [model, counts()])) });
const tokens = value => Number.isSafeInteger(value) && value >= 0 ? value : 0;

function addRequest(totals, model, input, cacheRead, output) {
  for (const target of [totals, totals.byModel[model]]) {
    target.requests++;
    target.input += input;
    target.cacheRead += cacheRead;
    target.output += output;
  }
}

export async function collectPiGeminiUltra({
  authPath = join(homedir(), '.pi', 'agent', 'auth.json'),
  sessionsDir = join(homedir(), '.pi', 'agent', 'sessions'),
  nowMs = Date.now(), pilotStartMs = null, pilotEndMs = PILOT_END_MS,
} = {}) {
  const oauth = await oauthMetadata(authPath, nowMs);
  const today = bucket();
  const pilot = bucket();
  let observedStartMs = null;
  let last429AtMs = null;
  let lastSuccessAtMs = null;

  for await (const text of sessionLogs(sessionsDir)) {
    for (const line of text.split('\n')) {
      // Avoid parsing large unrelated tool results on every poll. A JSON
      // Unicode escape could still encode part of the ASCII provider name.
      if (!line.includes(PROVIDER) && !line.includes('\\u')) continue;
      const row = parse(line);
      const msg = row?.message;
      if (row?.type !== 'message' || msg?.role !== 'assistant' || msg.provider !== PROVIDER ||
          !PILOT_MODELS.includes(msg.model)) continue;
      const timestamp = row.timestamp ?? msg.timestamp;
      if (typeof timestamp !== 'string' && typeof timestamp !== 'number') continue;
      const tsMs = new Date(timestamp).getTime();
      if (!Number.isFinite(tsMs) || tsMs > nowMs + MAX_CLOCK_SKEW_MS) continue;

      const input = tokens(msg.usage?.input);
      const cacheRead = tokens(msg.usage?.cacheRead);
      const output = tokens(msg.usage?.output);
      if (Math.floor(tsMs / DAY_MS) === Math.floor(nowMs / DAY_MS)) {
        addRequest(today, msg.model, input, cacheRead, output);
      }
      if (tsMs <= pilotEndMs && (!Number.isFinite(pilotStartMs) || tsMs >= pilotStartMs)) {
        addRequest(pilot, msg.model, input, cacheRead, output);
        observedStartMs = Math.min(observedStartMs ?? tsMs, tsMs);
      }

      // Files and rows need not be chronological. An unrelated error neither
      // establishes exhaustion nor clears a previous explicit rate limit.
      if (typeof msg.errorMessage === 'string' && RATE_LIMIT.test(msg.errorMessage)) {
        last429AtMs = Math.max(last429AtMs ?? tsMs, tsMs);
      }
      if (msg.stopReason !== 'error' && input + cacheRead + output > 0) {
        lastSuccessAtMs = Math.max(lastSuccessAtMs ?? tsMs, tsMs);
      }
    }
  }

  const exhausted = last429AtMs !== null && nowMs - last429AtMs <= RATE_LIMIT_WINDOW_MS &&
    (lastSuccessAtMs === null || last429AtMs > lastSuccessAtMs);
  return {
    id: 'pi-gemini-ultra', label: 'Pi · Gemini Ultra', provider: PROVIDER, collectedAtMs: nowMs, oauth,
    observedStartIso: observedStartMs === null ? null : new Date(observedStartMs).toISOString(),
    pilotEndIso: new Date(pilotEndMs).toISOString().replace('.000Z', 'Z'),
    daysLeft: Math.max(0, Math.ceil((pilotEndMs - nowMs) / DAY_MS)),
    rateLimitState: exhausted ? '429 Exhausted' : 'OK',
    rateLimitUntilMs: exhausted ? last429AtMs + RATE_LIMIT_WINDOW_MS : null,
    today, pilot,
  };
}

if (process.argv[1] && pathToFileURL(process.argv[1]).href === import.meta.url) {
  console.log(JSON.stringify(await collectPiGeminiUltra()));
}
