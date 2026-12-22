#!/usr/bin/env node
/**
 * Read-only activation gate, run on the reporter host. Never pass credentials,
 * a mini projection or a remote SQLite file. Use 0700 directories, umask 077.
 *
 * 1. Quiesce code dispatch and drain prior launches. Save the authenticated
 *    full owner GET /api/state?mode=live as BEFORE. Keep code writers paused:
 *    controller IDs and random track IDs are NOT a common billing key. An
 *    unchanged Runs map rules out even a second charge under a different ID.
 * 2. Exercise both launchers across the ten enrolled projects, including a
 *    continuation, a killed job and an offline delivery. Restart the reporter,
 *    let the timer recover the queue, freeze admission and pause the timer.
 * 3. With the unit's exact paths/target, save stdout of track-hook.py reconcile
 *    and dfc track flush --write --json ... as RECONCILE and FLUSH. Capture
 *    AFTER from the same live API. Run immediately, without concurrent writers:
 *
 * node ops/herdr/track-audit.mjs --before BEFORE --after AFTER \
 *   --reconcile RECONCILE --flush FLUSH
 *
 * Run as the service account with its HC_WORKER_STATE_DIR (if overridden).
 * The installed reporter configuration selects the outbox, not a CLI flag.
 *
 * Only resume admission with a green gate and healthy timer. Retain independent
 * outage/restart and installed revision evidence for D-118: a durable pending
 * ack alone does not prove why transport was unavailable. No mutation on red.
 */
import { spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import {
  closeSync, constants, fstatSync, lstatSync, openSync, readFileSync, readSync,
  readdirSync, realpathSync,
} from 'node:fs';
import { homedir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { isDeepStrictEqual, parseArgs } from 'node:util';

const staleMS = 300_000; // longest outbox retry interval; even fresh backlog blocks
const idPattern = /^[0-9a-f]{32}$/;
const terminal = new Set(['ok', 'failed', 'cancelled', 'infra_failed', 'unknown']);
const object = x => x !== null && typeof x === 'object' && !Array.isArray(x);
const natural = n => Number.isSafeInteger(n) && n >= 0;
const positive = n => natural(n) && n > 0;
const opaque = id => typeof id === 'string' && idPattern.test(id);
const MiB = 1024 * 1024;

class Invalid extends Error {}
function requireInput(ok, code) {
  if (!ok) throw new Invalid(code);
}

// JSON.parse alone silently overwrites repeated worker, TrackRun or Run IDs.
// After syntax validation, scan complete string tokens, decoding escaped keys.
function uniqueJSON(bytes) {
  const text = new TextDecoder('utf-8', { fatal: true }).decode(bytes);
  const data = JSON.parse(text);
  const stack = [];
  for (const [token, key] of text.matchAll(/("(?:[^"\\]|\\.)*")\s*:?|[{}]/g)) {
    if (token === '{') stack.push(new Set());
    else if (token === '}') stack.pop();
    else if (token.endsWith(':')) {
      const name = JSON.parse(key);
      requireInput(!stack.at(-1).has(name), 'DUPLICATE_KEY');
      stack.at(-1).add(name);
    }
  }
  return data;
}

function privateEntry(st, dir) {
  return st.uid === process.geteuid() && (dir
    ? st.isDirectory() && (st.mode & 0o7777) === 0o700
    : st.isFile() && st.nlink === 1 && (st.mode & 0o7777) === 0o600);
}

function directory(path, missing = 'QUEUE_MISSING') {
  const st = lstatSync(path, { throwIfNoEntry: false });
  requireInput(st, missing);
  requireInput(realpathSync(path) === path && privateEntry(st, true), 'UNSAFE_DIRECTORY');
  return path;
}

function document(path, limit, code) {
  let fd;
  try {
    requireInput(realpathSync(path) === path, code);
    fd = openSync(path, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
    const st = fstatSync(fd);
    requireInput(privateEntry(st, false) && st.size > 0 && st.size <= limit, code);
    const bytes = Buffer.alloc(st.size);
    requireInput(readSync(fd, bytes) === bytes.length && fstatSync(fd).ctimeMs === st.ctimeMs, code);
    const data = uniqueJSON(bytes);
    requireInput(object(data), code);
    return { data, mtime: Math.floor(st.mtimeMs) };
  } catch (err) {
    if (err instanceof Invalid) throw err;
    throw new Invalid(code);
  } finally {
    if (fd !== undefined) closeSync(fd);
  }
}

// Use the reviewed adapter's exact target fingerprint, default spool and
// JSON/YAML enrollment rules. Do not execute dfc, read grants or send data.
function reporter(expected) {
  const result = spawnSync('/usr/bin/python3', ['-IB', '-c', `
import json, runpy, sys
hook = runpy.run_path(sys.argv[1])
r = hook['Reporter']()
print(json.dumps(dict(target=r.key, spool=str(r.spool), intents=str(hook['INTENTS']),
                      projects=list(hook['enrollment'](r.fleet)))))`, join(import.meta.dirname, 'track-hook.py')], {
    env: { HOME: homedir(), PATH: '/usr/bin:/bin' }, timeout: 5000, maxBuffer: 65536,
  });
  requireInput(result.status === 0, 'REPORTER_UNAVAILABLE');
  const config = uniqueJSON(result.stdout);
  requireInput(isDeepStrictEqual(new Set(config.projects), expected), 'FLEET_MISMATCH');
  return config;
}

function live(pid, ticks, parent) {
  if (!positive(pid) || pid < 2 || !positive(ticks)) return false;
  try {
    const stat = readFileSync(`/proc/${pid}/stat`, 'utf8');
    const fields = stat.slice(stat.lastIndexOf(')') + 2).split(' ');
    return !['Z', 'X'].includes(fields[0]) && fields[19] === String(ticks) &&
      (parent === undefined || fields[1] === String(parent));
  } catch { return false; }
}

function active(track, worker) {
  if (track.dormant || track.finish_ack !== undefined) return false;
  if (!worker) return live(track.pid, track.proc_starttime_ticks) && live(track.child_pid, track.child_starttime_ticks, track.pid);
  return track === worker.track && track.attached === true && worker.task_outcome === 'running' &&
    worker.session_state === 'live' && worker.process_liveness === 'live' && live(worker.pid, worker.proc_starttime_ticks);
}

function sameStart(s, r) {
  return s.id === r.ID && s.project === r.Project && positive(s.start_ms) && s.start_ms === r.Start &&
    s.parent_id === r.ParentID && s.kind === r.Kind && ['research', 'colab', 'benchmark', 'experiment'].includes(s.kind) &&
    ['provider', 'family', 'model'].every(k => typeof s[k] === 'string' && s[k] && s[k] === r[k[0].toUpperCase() + k.slice(1)]);
}

function sameFinish(f, r) {
  if (f.id !== r.ID || f.project !== r.Project || f.end_ms !== r.End || f.status !== r.Status ||
      !natural(f.duration_ms) || f.duration_ms !== r.DurationMS || f.exit !== r.Exit || f.summary_code !== r.SummaryCode) return false;
  const nonzero = Number.isInteger(f.exit) && f.exit !== 0 && Math.abs(f.exit) <= 255;
  switch (f.status) {
    case 'ok': return f.summary_code === 'completed' && (f.exit === 0 || (f.exit === null && r.Model !== 'none'));
    case 'failed': return nonzero && ['nonzero', 'signal'].includes(f.summary_code);
    case 'unknown': return f.exit === null && ['turn_unconfirmed', 'lost'].includes(f.summary_code);
    case 'cancelled': return f.exit === null ? f.summary_code === 'abandoned' : nonzero && f.summary_code === 'signal';
    case 'infra_failed': return f.exit === null ? f.summary_code === 'launch_failed' : nonzero && f.summary_code === 'signal';
    default: return false;
  }
}

function inventory(spool, state, now, activeIDs, issue) {
  const q = { pending: 0, oldest_age_ms: 0, gaps: 0, reserved: 0, circuits: 0 };
  const reservations = new Set();
  function age(since) {
    if (!positive(since) || since > now) issue('QUEUE_TIME_INVALID');
    else q.oldest_age_ms = Math.max(q.oldest_age_ms, now - since);
  }
  directory(spool);
  for (const phase of ['start', 'finish', 'reserve', 'quarantine']) {
    const dir = directory(join(spool, phase));
    for (const id of readdirSync(dir)) {
      const st = lstatSync(join(dir, id));
      requireInput(privateEntry(st, false) && opaque(id), 'UNSAFE_QUEUE_ENTRY');
      // The Go sender preserves original admission mtime on retries. Never
      // open signed envelopes, grants or local keys to determine queue age.
      if (phase === 'reserve') {
        reservations.add(id);
        q.reserved++;
        if (!activeIDs.has(id) || st.size !== 20480 || st.blocks * 512 < st.size) issue('RESERVATION_GAP', id);
      } else {
        if (phase === 'quarantine') q.gaps++;
        else q.pending++;
        age(Math.floor(st.mtimeMs));
      }
    }
  }
  for (const id of activeIDs) if (!reservations.has(id)) issue('RESERVATION_GAP', id);
  // The launcher creates this file only upon the first circuit trip.
  const file = join(state, 'pending-escalations.json');
  if (lstatSync(file, { throwIfNoEntry: false })) {
    const { data } = document(file, 16 * MiB, 'CIRCUITS_INVALID');
    requireInput(object(data.escalations), 'CIRCUITS_INVALID');
    for (const item of Object.values(data.escalations)) {
      if (['delivered', 'delivered_noop'].includes(item.status)) continue;
      q.circuits++;
      age(Date.parse(item.created_utc));
    }
  }
  return q;
}

function bookWindow(args, expected, now, issue) {
  const before = document(args.before, 64 * MiB, 'BASELINE_INVALID').data;
  const after = document(args.after, 64 * MiB, 'BOOK_INVALID').data;
  for (const cut of [before, after]) {
    requireInput(cut.Demo === false && positive(cut.At) && object(cut.Projects) &&
      Object.keys(cut.Projects).length === expected.size && [...expected].every(p => cut.Projects[p]?.ID === p), 'FLEET_MISMATCH');
    requireInput(object(cut.Runs) && Object.keys(cut.Runs).length > 0, 'RUN_PRODUCER_MISSING');
    for (const [id, r] of Object.entries(cut.Runs)) {
      requireInput(id && r.ID === id && [r.ChargeMicro, r.CostMicro].every(v => v === null || natural(v)), 'RUN_INVALID');
    }
  }
  requireInput(before.At < after.At && after.At <= now && now - after.At < staleMS, 'BOOK_CUT_STALE');
  if (!isDeepStrictEqual(before.Runs, after.Runs)) issue('CODE_RUN_DELTA');
  const prior = before.TrackRuns === undefined ? {} : before.TrackRuns;
  requireInput(object(prior) && object(after.TrackRuns), 'TRACK_PRODUCER_MISSING');
  for (const [id, row] of Object.entries(prior)) {
    requireInput(opaque(id) && row.ID === id && terminal.has(row.Status) && positive(row.Start) && row.Start <= row.End && row.End <= before.At &&
      isDeepStrictEqual(row, after.TrackRuns[id]), 'BASELINE_NOT_QUIESCENT');
  }
  const bookStarts = new Map(), bookEnds = new Set();
  for (const [id, r] of Object.entries(after.TrackRuns)) {
    requireInput(opaque(id) && id === r.ID && expected.has(r.Project), 'BOOK_ID_INVALID');
    if (Object.hasOwn(after.Runs, id)) issue('DUPLICATE_CODE_RUN', id);
    if (Object.hasOwn(prior, id)) continue;
    bookStarts.set(id, r);
    if (!positive(r.Start) || r.Start <= before.At || r.Start > after.At) issue('START_OUTSIDE_CUT', id);
    if (terminal.has(r.Status) && positive(r.End) && r.Start <= r.End && r.End <= after.At) bookEnds.add(id);
    else if (r.Status !== 'running' || r.End !== 0 || r.Exit !== null || r.DurationMS !== 0) issue('BOOK_PHASE_INVALID', id);
  }

  return { before, after, prior, bookStarts, bookEnds };
}

function audit(args) {
  const now = Date.now();
  const issues = {}, samples = {};
  function issue(code, id) {
    issues[code] = (issues[code] || 0) + 1;
    // Correlate private evidence without exporting names, nonces or payloads.
    if (opaque(id) && (samples[code] ??= []).length < 8) {
      samples[code].push(createHash('sha256').update(id).digest('hex').slice(0, 16));
    }
  }
  const fleet = uniqueJSON(readFileSync(new URL('../../v3/ops/cutover/fleet-prod.json', import.meta.url)));
  const expected = new Set(fleet.projects.map(p => p.project));
  requireInput(fleet.projects.length === 10 && expected.size === 10, 'FLEET_INVALID');
  const { before, after, prior, bookStarts, bookEnds } = bookWindow(args, expected, now, issue);
  const config = reporter(expected);
  const projects = new Set(), starts = new Set(), ends = new Set(), activeIDs = new Set();
  const nonces = new Set(), seen = new Set();
  function launchNonce(rec) {
    requireInput(typeof rec.launch_nonce === 'string' && rec.launch_nonce, 'NONCE_MISSING');
    if (nonces.has(rec.launch_nonce)) issue('DUPLICATE_INVOCATION');
    nonces.add(rec.launch_nonce);
  }
  const producers = { registry: 0, wrapper: 0, continuations: 0, recovered: 0 };
  function observe(track, worker, previous) {
    const s = track?.start, f = track?.finish;
    requireInput(object(s) && opaque(s.id) && expected.has(s.project), 'LAUNCH_INVALID');
    const id = s.id;
    if (seen.has(id)) issue('DUPLICATE_LAUNCH', id);
    seen.add(id);
    if (Object.hasOwn(prior, id)) {
      if (!sameStart(s, prior[id]) || !f || !sameFinish(f, prior[id])) issue('BASELINE_ID_REUSED', id);
      return;
    }
    if (track.target !== config.target) issue('REPORTER_MISMATCH', id);
    starts.add(id);
    producers[worker ? 'registry' : 'wrapper']++;
    if (previous) {
      if (s.parent_id !== previous.id || s.project !== previous.project || s.start_ms < previous.start_ms) issue('CONTINUATION_GAP', id);
      else producers.continuations++;
    }
    if (s.parent_id !== undefined && (!opaque(s.parent_id) || s.parent_id === id ||
      after.TrackRuns[s.parent_id]?.Project !== s.project)) issue('PARENT_GAP', id);
    const r = bookStarts.get(id);
    if (!r) issue('MISSING_BOOK_START', id);
    else if (!sameStart(s, r)) issue('START_MISMATCH', id);
    else projects.add(s.project);
    if (!['running', 'pending', r?.Status].includes(track.start_ack) || !track.start_ack) issue('START_ACK_GAP', id);
    if (f !== undefined) {
      requireInput(object(f) && opaque(f.id), 'FINISH_INVALID');
      if (ends.has(f.id)) issue('DUPLICATE_FINISH', f.id);
      ends.add(f.id);
      if (f.id !== id || f.project !== s.project) issue('FINISH_ID_MISMATCH', id);
      if (!bookEnds.has(id)) issue('MISSING_BOOK_FINISH', id);
      else if (!sameFinish(f, r) || (f.status === 'ok' && f.exit === null &&
        (!worker || track.settlement !== 'settled_ok'))) issue('FINISH_MISMATCH', id);
      else if (track.start_ack === 'pending' || track.finish_ack === 'pending') producers.recovered++;
      if (!track.finish_ack || !['pending', f.status].includes(track.finish_ack)) issue('FINISH_ACK_GAP', id);
    } else if (active(track, worker)) {
      activeIDs.add(id);
      if (r?.Status !== 'running') issue('ACTIVE_MISMATCH', id);
    } else issue('UNRESOLVED_LAUNCH', id);
  }

  const state = directory(process.env.HC_WORKER_STATE_DIR?.trim() || dirname(config.intents), 'REGISTRY_MISSING');
  const registry = document(join(state, 'worker-registry.json'), 32 * MiB, 'REGISTRY_MISSING').data;
  requireInput(registry.schema === 1 && object(registry.workers), 'REGISTRY_INVALID');
  for (const [wid, worker] of Object.entries(registry.workers)) {
    requireInput(worker.worker_id === wid, 'WORKER_INVALID');
    if (!Object.hasOwn(worker, 'track')) {
      // No label, worker name or caller flag is controller attestation. Only
      // inert pre-cut legacy records can be outside this isolated exercise.
      if (!(worker.process_liveness === 'exited_confirmed' && Date.parse(worker.created_utc) + 1000 <= before.At &&
            !worker.track_history)) issue('UNTRACKED_WORKER');
      continue;
    }
    launchNonce(worker);
    if (worker.process_liveness === 'unverifiable') issue('UNVERIFIABLE_WORKER', worker.track?.start?.id);
    const history = worker.track_history === undefined ? [] : worker.track_history;
    requireInput(Array.isArray(history), 'HISTORY_INVALID');
    let previous;
    for (const turn of [...history, worker.track]) {
      observe(turn, worker, previous);
      previous = turn.start;
    }
  }
  const intents = directory(config.intents, 'WRAPPER_PRODUCER_MISSING');
  for (const id of readdirSync(intents).sort()) {
    requireInput(opaque(id), 'WRAPPER_ENTRY_INVALID');
    const track = document(join(intents, id), 2 * MiB, 'WRAPPER_INVALID').data;
    requireInput(track.start?.id === id, 'WRAPPER_ID_MISMATCH');
    launchNonce(track);
    observe(track);
  }
  for (const id of bookStarts.keys()) if (!starts.has(id)) issue('MISSING_LAUNCH', id);
  for (const id of bookEnds) if (!ends.has(id)) issue('MISSING_PRODUCER_FINISH', id);
  for (const id of ends) if (!starts.has(id) || activeIDs.has(id)) issue('UNPAIRED_FINISH', id);
  if (!producers.registry) issue('REGISTRY_PRODUCER_MISSING');
  if (!producers.wrapper) issue('WRAPPER_PRODUCER_MISSING');
  if (!producers.continuations) issue('CONTINUATION_NOT_OBSERVED');
  if (!producers.recovered) issue('RECOVERY_NOT_OBSERVED');
  if (projects.size !== expected.size) issue('PROJECT_COVERAGE');

  const reconcile = document(args.reconcile, 4096, 'RECONCILE_MISSING');
  const flush = document(args.flush, 4096, 'FLUSH_MISSING');
  let latest = before.At;
  for (const r of bookStarts.values()) latest = Math.max(latest, r.Start, r.End);
  if (reconcile.mtime < latest || flush.mtime < reconcile.mtime || flush.mtime > after.At ||
      now - reconcile.mtime >= staleMS) issue('STALE_REPORT');
  const re = reconcile.data, stats = flush.data;
  if (Object.keys(re).length !== 4 || re.ok !== true || re.pending !== 0 || re.unverifiable !== 0 || !natural(re.delivered)) issue('RECONCILE_GAP');
  requireInput(Object.keys(stats).length === 3 && natural(stats.pending) && natural(stats.gaps) && natural(stats.oldest_age_ms), 'FLUSH_INVALID');
  const queue = inventory(config.spool, state, now, activeIDs, issue);
  if (stats.pending !== queue.pending || stats.gaps !== queue.gaps || re.pending !== queue.circuits) issue('QUEUE_CHANGED');
  queue.oldest_age_ms = Math.max(queue.oldest_age_ms, stats.oldest_age_ms);
  if (queue.oldest_age_ms >= staleMS) issue('STALE_QUEUE');
  if (queue.pending || queue.circuits || stats.pending || queue.oldest_age_ms) issue('QUEUE_NOT_DRAINED');
  if (queue.gaps || stats.gaps) issue('QUARANTINE_GAP');
  return { ok: !Object.keys(issues).length, projects: projects.size, producers, starts: starts.size,
    terminals: ends.size, active: activeIDs.size, book_starts: bookStarts.size, book_terminals: bookEnds.size,
    code_runs: Object.keys(after.Runs).length, queue, issues, samples };
}

try {
  const keys = ['before', 'after', 'reconcile', 'flush'];
  const { values, tokens } = parseArgs({ options: Object.fromEntries(keys.map(k => [k, { type: 'string' }])), tokens: true });
  requireInput(tokens.length === keys.length && keys.every(k => values[k]), 'ARGUMENTS_INVALID');
  const result = audit(Object.fromEntries(keys.map(k => [k, resolve(values[k])])));
  console.log(JSON.stringify(result));
  process.exitCode = result.ok ? 0 : 1;
} catch (err) {
  console.log(JSON.stringify({ ok: false, error: err instanceof Invalid ? err.message : 'INPUT_UNAVAILABLE' }));
  process.exitCode = 2;
}
