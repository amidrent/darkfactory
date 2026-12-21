// The updater and standalone CLI share a serialized, replayable journal.
// Each event compares successful observations, never a missing-probe tombstone.
import { createHash, randomUUID } from 'node:crypto';
import { constants } from 'node:fs';
import { lstat, open, readFile, realpath, rename, rm } from 'node:fs/promises';
import { dirname, isAbsolute, join, resolve } from 'node:path';
import { compareVersions, fleetTools, minorAlert, minorLag, parseSemver, retiredToolNames, withQueueLock } from './tool-inventory.mjs';

const source = 'DF-TOOL-RADAR-01';
const kinds = ['commands', 'flags', 'methods', 'schemas', 'features', 'docs'];
const invalid = () => { throw Error('tool_radar_invalid_state'); };
const object = value => value && typeof value === 'object' && !Array.isArray(value);
const digest = value => createHash('sha256').update(JSON.stringify(value)).digest('hex');
const validTool = value => fleetTools.some(t => t.name === value);
const validVersion = value => value === null || typeof value === 'string' && value.length <= 64 &&
  value === value.trim() && parseSemver(value) !== null;

export function isoTime(value) {
  const iso = (value instanceof Date ? value : new Date(value)).toISOString();
  if (!(value instanceof Date) && value !== iso) invalid();
  if (!/^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z$/.test(iso)) invalid();
  return iso;
}

const exact = (value, keys) => object(value) && Object.keys(value).length === keys.length &&
  keys.every(k => Object.hasOwn(value, k));

function checkSnapshot(snapshot) {
  if (!exact(snapshot, ['schema', 'language', 'observedAt', 'tools']) || snapshot.schema !== 'df.tool-snapshot.v1' || snapshot.language !== 'en' || !object(snapshot.tools)) invalid();
  isoTime(snapshot.observedAt);
  for (const [tool, item] of Object.entries(snapshot.tools)) {
    if (!validTool(tool) || !exact(item, ['tool', 'installed', 'latest', 'probes', 'unavailable']) ||
        item.tool !== tool || !validVersion(item.installed) || !validVersion(item.latest) ||
        !object(item.probes) || !Array.isArray(item.unavailable) ||
        item.unavailable.some(key => !/^(?:version|runtime_version|latest|help(?: [a-z]+){0,2}|openrpc|schemas|docs|features)$/.test(key))) invalid();
    for (const [scope, parts] of Object.entries(item.probes)) {
      if (!/^(?:help(?: [a-z]+){0,2}|openrpc|schemas|docs|features)$/.test(scope) || !object(parts)) invalid();
      for (const [kind, entries] of Object.entries(parts)) {
        if (!kinds.includes(kind) || !object(entries)) invalid();
        for (const [key, value] of Object.entries(entries)) {
          if (!/^[A-Za-z0-9_.@/ -]{1,320}$/.test(key) || key.startsWith('/') || key.includes('..')) invalid();
          if (kind === 'features') {
            if (!exact(value, ['enabled', 'stage']) || typeof value.enabled !== 'boolean' ||
                !['stable', 'experimental', 'under development', 'beta', 'deprecated', 'removed'].includes(value.stage)) invalid();
          } else if (value !== null && (typeof value !== 'string' || !/^[a-f0-9]{64}$/.test(value))) invalid();
        }
      }
    }
  }
}

// Only migrate the private copy read from disk, never a new observation.
function migrateStoredSnapshot(snapshot) {
  if (object(snapshot?.tools)) {
    for (const tool of retiredToolNames) delete snapshot.tools[tool];
  }
  checkSnapshot(snapshot);
}

function surfaces(probes, kind) {
  return Object.assign(Object.create(null), ...Object.keys(probes).sort().map(k => probes[k][kind]));
}

function observed(previous, row) {
  // Carry forward a failed sub-probe, unless root help itself confirms
  // removal of that command. Keep the failure visible in unavailable.
  const probes = { ...previous?.probes, ...row.probes };
  const root = row.probes.help?.commands;
  if (root) for (const key of Object.keys(probes)) {
    if (!key.startsWith('help ') || row.probes[key]) continue;
    const path = key.slice(5);
    if (Object.hasOwn(previous?.probes?.help?.commands ?? {}, path) && !Object.hasOwn(root, path)) delete probes[key];
  }
  return { ...row, installed: row.installed ?? previous?.installed ?? null,
    latest: row.latest ?? previous?.latest ?? null, probes };
}

export function diffTool(previous, current, { reachedLatest = false } = {}) {
  const { tool, installed, latest } = current;
  const added = {}, removed = {}, changed = {};
  if (previous) for (const kind of kinds) {
    const a = surfaces(previous.probes, kind), b = surfaces(current.probes, kind);
    const before = Object.keys(a).sort(), after = Object.keys(b).sort();
    const plus = after.filter(key => !Object.hasOwn(a, key));
    const minus = before.filter(key => !Object.hasOwn(b, key));
    const edits = before.filter(key => Object.hasOwn(b, key) && JSON.stringify(a[key]) !== JSON.stringify(b[key]))
      .map(id => ({ id, before: a[id], after: b[id] }));
    if (plus.length) added[kind] = plus;
    if (minus.length) removed[kind] = minus;
    if (edits.length) changed[kind] = edits;
  }
  const updated = previous?.installed != null && installed !== previous.installed;
  const available = !reachedLatest && compareVersions(latest, installed) &&
    (previous?.latest !== latest || previous?.installed !== installed);
  if (!updated && !available && ![added, removed, changed].some(x => Object.keys(x).length)) return null;
  return { tool, previous: previous?.installed ?? null, current: installed, latest, minorLag: minorLag(installed, latest),
    alert: reachedLatest ? null : minorAlert(tool, installed, latest)?.type ?? (available ? 'upgrade_available' : null),
    breaking: [removed, changed].some(x => Object.keys(x).some(key => key !== 'docs')),
    added, removed, changed };
}

function proposal(event) {
  const { tool, previous, current, latest, minorLag, breaking, alert, id, observedAt } = event;
  const affected = [];
  for (const field of ['removed', 'changed', 'added']) for (const [kind, entries] of Object.entries(event[field])) {
    affected.push(field + ' ' + kind + ' ' + entries.slice(0, 4).map(x => x.id ?? x).join(', '));
  }
  const title = tool + ' ' + (breaking ? 'compatibility review' : alert ? 'upgrade review' : 'capability change');
  const summary = [previous && previous !== current ? previous + ' → ' + current : current,
    alert && 'available ' + latest, minorLag && minorLag + ' minor versions behind', ...affected].filter(Boolean).join('. ');
  return { id: 'tool-' + id, source, kind: 'tool_capability', language: 'en', created_at: observedAt,
    title, summary: summary.slice(0, 640), priority: breaking ? 'high' : 'medium', status: 'proposed',
    action: breaking ? 'Review removed or changed interfaces and run the compatibility suite before rollout.'
      : 'Review the tool delta and qualify the change on an isolated canary.',
    tool, current, latest, alert, evidence: 'tool-deltas.jsonl#' + id };
}

// Preserve other producers and existing triage decisions, including dismissed
// items. Do not guess how to overwrite an unknown envelope.
export function mergeProposals(document, deltas) {
  const key = Array.isArray(document) ? null : ['items', 'proposals', 'actions'].find(k => Array.isArray(document?.[k]));
  if (key === undefined || key && ['items', 'proposals', 'actions'].some(k => k !== key && Array.isArray(document[k]))) invalid();
  const rows = key === null ? document : document[key];
  if (rows.some(x => !object(x))) invalid();
  const result = rows.filter(row => {
    if (row.source !== undefined && row.source !== source) return true;
    if (retiredToolNames.includes(row.tool)) return ['accepted', 'dismissed'].includes(row.status);
    if ((row.source === source || Object.hasOwn(row, 'tool')) && !validTool(row.tool)) invalid();
    return true;
  });
  if (!deltas.length && result.length === rows.length) return document;
  const ids = new Set(result.map(row => row.id));
  for (const delta of deltas) {
    const item = proposal(delta);
    if (!ids.has(item.id)) { ids.add(item.id); result.push(item); }
  }
  return key === null ? result : { ...document, [key]: result };
}

function parseState(text) {
  let value;
  try { value = JSON.parse(text); } catch { invalid(); }
  if (!object(value) && !Array.isArray(value)) invalid();
  return value;
}

async function read(path, fallback, raw = false) {
  try {
    const st = await lstat(path);
    if (!st.isFile() || st.nlink !== 1 || st.size > 32 * 2 ** 20) invalid();
    const text = await readFile(path, 'utf8');
    return raw ? text : parseState(text);
  } catch (error) { if (error.code === 'ENOENT') return fallback; throw error; }
}

async function syncDirectory(path) {
  const handle = await open(dirname(path), 'r');
  try { await handle.sync(); } finally { await handle.close(); }
}

async function atomic(path, value) {
  const body = JSON.stringify(value) + '\n';
  if (Buffer.byteLength(body) > 32 * 2 ** 20) invalid();
  const tmp = path + '.' + randomUUID();
  const handle = await open(tmp, 'wx', 0o600);
  try {
    try { await handle.writeFile(body); await handle.sync(); }
    finally { await handle.close(); }
    await rename(tmp, path);
    await syncDirectory(path);
  } finally { await rm(tmp, { force: true }); }
}

function compareBatch(previous, snapshots) {
  const tools = { ...previous?.tools };
  let cursor = previous?.cursor ?? null;
  const deltas = [];
  for (const [index, snapshot] of snapshots.entries()) {
    for (const tool of Object.keys(snapshot.tools).sort()) {
      const current = observed(tools[tool], snapshot.tools[tool]);
      // Do not propose installing a release that the follow-up observation
      // in this updater pass already confirms. Keep both capability diffs
      // and any version transition. A failed version probe proves nothing.
      const reachedLatest = current.latest !== null && snapshots[index + 1]?.tools[tool]?.installed === current.latest;
      const delta = diffTool(tools[tool], current, { reachedLatest });
      tools[tool] = current;
      if (!delta) continue;
      const id = digest([cursor, delta]);
      deltas.push({ schema: 'df.tool-delta.v1', source, id, observedAt: snapshot.observedAt, language: 'en', ...delta });
      cursor = id;
    }
  }
  return { deltas, next: { ...snapshots.at(-1), cursor, tools } };
}

// The lock covers a complete recovery and publish. Until both downstream
// files are durable, keep the old baseline plus the observations needed to
// regenerate exactly the same events (including the original timestamp).
// A new scan may already show a different version, e.g. an urgent rollback.
export async function recordSnapshots(dir, snapshots, { dryRun = true } = {}) {
  if (!isAbsolute(dir) || !Array.isArray(snapshots) || !snapshots.length) invalid();
  snapshots.forEach(checkSnapshot);
  const state = join(dir, 'tool-snapshots.json');
  const log = join(dir, 'tool-deltas.jsonl');
  const proposals = join(dir, 'action-proposals.json');
  const run = async () => {
    if (!dryRun && await realpath(dir) !== resolve(dir)) invalid();
    const { pending = [], cursor = null, ...base } = await read(state, {
      ...snapshots[0], tools: {},
    });
    migrateStoredSnapshot(base);
    if (!Array.isArray(pending) || (cursor !== null && (typeof cursor !== 'string' || !/^[a-f0-9]{64}$/.test(cursor)))) invalid();
    pending.forEach(migrateStoredSnapshot);
    let prior = { ...base, cursor };
    const deltas = [];
    for (const batch of [pending, snapshots]) {
      if (!batch.length) continue;
      const { deltas: events, next } = compareBatch(prior, batch);
      const stored = await read(proposals, []);
      const merged = mergeProposals(stored, events);
      if (!dryRun && events.length) {
        const history = await read(log, '', true);
        const rows = history.split('\n');
        const fragment = rows.pop();
        const seen = new Set(rows.filter(Boolean).map(row => parseState(row).id));
        const missing = events.filter(row => !seen.has(row.id)).map(row => JSON.stringify(row) + '\n').join('');
        // Only finish an interrupted write if every trailing byte matches
        // our own durable intent. Never truncate or repair foreign data.
        if (fragment && (batch !== pending || !missing.startsWith(fragment))) invalid();
        const additions = missing.slice(fragment.length);
        if (batch !== pending) await atomic(state, { ...prior, pending: batch });
        if (additions) {
          const fd = await open(log, constants.O_APPEND | constants.O_CREAT | constants.O_WRONLY | constants.O_NOFOLLOW, 0o600);
          try { await fd.writeFile(additions); await fd.sync(); }
          finally { await fd.close(); }
          await syncDirectory(log);
        }
      }
      if (!dryRun) {
        if (merged !== stored) await atomic(proposals, merged);
        await atomic(state, next);
      }
      prior = next;
      deltas.push(...events);
    }
    return { deltas, proposals: deltas.map(proposal) };
  };
  return dryRun ? run() : withQueueLock(state, run, { canonical: true });
}
