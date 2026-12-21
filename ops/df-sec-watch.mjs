#!/usr/bin/env node
// Security drift watch (read-only in every mode, including --dry-run). Baseline schema:
// {
//   "schema":"df-sec-baseline.v1",
//   "network":{"publicListeners":[{"protocol":"tcp4","address":"0.0.0.0","port":22}]},
//   "ssh":{"directories":[{"path":"/home/u/.ssh"}],"files":[{"path":"/home/u/.ssh/config","sha256":"...","mode":"0600"}]},
//   "secrets":[{"path":"/home/u/.env","sha256":"...","mode":"0600"}],
//   "gitCanon":[{"name":"CanonDelivery","path":"/repo","ref":"refs/heads/main","commit":"...","tree":"...","clean":true}],
//   "sqlite":[{"path":"/var/lib/app.db","integrity":"ok"}]
// }
// Optional deepHost enrollment (Linux, current network namespace and user manager):
//   sudoers: {file:"/etc/sudoers", directory:"/etc/sudoers.d", files:[{path,sha256}, ...]},
//   timers: {user:["expected.timer"], system:[...]}, listeningBinaries:[absoluteExePath, ...],
//   servicePaths:[absoluteFileOrBinDir, ...], agentUids:[uid, ...], agentGids:[gid, ...].
// Enroll active service entrypoints (including interpreted scripts), or PATH directories
// for their immediate executables. Supply all agent groups. This checks Unix mode bits,
// not ACLs. The listener inventory includes loopback; missing visibility is not a pass.
// Secret bytes are streamed only into the digest primitive. They are never
// parsed, stored in the report, or printed. An enrolled decision-ledger backup
// requires a fresh HMAC-authenticated receipt from the separate authorized
// ops/local/ledger-backup.mjs drill; this watcher never writes backups and
// never auto-learns or updates baseline pins. Reviewed private host-key re-pins
// are applied atomically by the operator after out-of-band verification.
import { roundStatus } from './local/round-freshness.mjs';
import { execFile } from 'node:child_process';
import { createHash } from 'node:crypto';
import { constants } from 'node:fs';
import { lstat, open, readdir, readFile, readlink } from 'node:fs/promises';
import { dirname, join, resolve } from 'node:path';
import { pipeline } from 'node:stream/promises';
import { pathToFileURL } from 'node:url';
import { parseArgs, promisify } from 'node:util';

const execFileAsync = promisify(execFile);
const compare = (a, b) => a < b ? -1 : a > b ? 1 : 0;
const hex64 = /^[\da-f]{64}$/;
const sha40 = /^[\da-f]{40}$/;
const octalMode = /^0[0-7]{3,4}$/;
const protocols = new Set(['tcp4', 'tcp6', 'udp4', 'udp6']);
const usage = 'df-sec-watch --baseline sec-baseline.json [--proc-root DIR] [--receipt-key PATH] [--dry-run] [--json]';

function fail(message) {
  throw new Error(`sec_watch_invalid: ${message}`);
}

function text(value) {
  return typeof value === 'string' && value.trim().length > 0;
}

function absolutePath(value, field) {
  if (!text(value) || !value.startsWith('/')) fail(`${field} must be an absolute path`);
  return value;
}

function normalizeMode(value, field, { secret = false } = {}) {
  if (value === undefined) return undefined;
  let mode;
  if (typeof value === 'string' && octalMode.test(value)) mode = Number.parseInt(value, 8);
  else if (Number.isSafeInteger(value) && value >= 0 && value <= 0o7777) mode = value;
  else fail(`${field} must be an octal mode string or integer mode`);
  if (secret && mode !== 0o600) fail(`${field} for a secret must be exactly 0600`);
  return mode;
}

function modeText(mode) {
  return `0${mode.toString(8).padStart(3, '0')}`;
}

function normalizeHash(value, field) {
  if (typeof value !== 'string' || !hex64.test(value)) fail(`${field} must be a lowercase SHA-256 hex digest`);
  return value;
}

function normalizeListener(row, field = 'listener') {
  if (!row || typeof row !== 'object' || Array.isArray(row)) fail(`${field} must be an object`);
  if (!protocols.has(row.protocol)) fail(`${field}.protocol must be one of ${[...protocols].join(',')}`);
  if (!text(row.address) || !isIpAddress(row.address)) fail(`${field}.address must be a valid IP address`);
  if (!Number.isSafeInteger(row.port) || row.port < 1 || row.port > 65535) fail(`${field}.port must be in 1..65535`);
  return { protocol: row.protocol, address: canonicalAddress(row.address), port: row.port };
}

function normalizePathRows(rows, field, { secret = false } = {}) {
  if (!Array.isArray(rows)) fail(`${field} must be an array`);
  const seen = new Set();
  return rows.map((row, index) => {
    if (!row || typeof row !== 'object' || Array.isArray(row)) fail(`${field}[${index}] must be an object`);
    const path = absolutePath(row.path, `${field}[${index}].path`);
    if (seen.has(path)) fail(`${field} contains duplicate path ${path}`);
    seen.add(path);
    normalizeHash(row.sha256, `${field}[${index}].sha256`);
    const out = {
      ...row,
      path,
      mode: normalizeMode(row.mode, `${field}[${index}].mode`, { secret }),
      required: row.required !== false,
    };
    if (row.required !== undefined && typeof row.required !== 'boolean') fail(`${field}[${index}].required must be boolean`);
    return out;
  }).sort((a, b) => compare(a.path, b.path));
}

function requiredArray(value, field) {
  if (!Array.isArray(value)) fail(`${field} must be an explicit array`);
  return value;
}

function validGitRef(ref) {
  return typeof ref === 'string' && /^[A-Za-z0-9][A-Za-z0-9/_.-]*$/.test(ref) &&
    !ref.includes('..') && !ref.endsWith('/') && !ref.endsWith('.') && !ref.includes('@{');
}

// Opt-in enrollment; v1 baselines without deepHost retain their original scope.
function validateDeepHost(raw) {
  if (!raw || typeof raw !== 'object') fail('deepHost must be an object');
  const list = (values, field, valid) => {
    const items = requiredArray(values, `deepHost.${field}`);
    if (!items.every(valid) || new Set(items).size !== items.length) fail(`invalid or duplicate deepHost.${field}`);
    return [...items].sort(compare);
  };
  const path = p => typeof p === 'string' && p.startsWith('/') && resolve(p) === p && !/[\x00-\x1f]/.test(p);
  const timer = s => typeof s === 'string' && /^[\w:@.\\-]+\.timer$/.test(s);
  const id = n => Number.isSafeInteger(n) && n >= 0 && n < 0xffffffff;
  const { file, directory, files } = raw.sudoers ?? {};
  if (!path(file) || !path(directory) || file === directory || dirname(file) === directory) fail('invalid deepHost.sudoers paths');
  const pins = normalizePathRows(files, 'deepHost.sudoers.files');
  if (!pins.some(p => p.path === file) || pins.some(p => !path(p.path) || (p.path !== file && dirname(p.path) !== directory) || !p.required)) fail('sudoers pins must cover main file and enroll only direct children');
  return { sudoers: { file, directory, files: pins }, timers: {
    user: list(raw.timers?.user, 'timers.user', timer), system: list(raw.timers?.system, 'timers.system', timer),
  }, servicePaths: list(raw.servicePaths, 'servicePaths', path), agentUids: list(raw.agentUids, 'agentUids', id),
    agentGids: list(raw.agentGids, 'agentGids', id), listeningBinaries: list(raw.listeningBinaries, 'listeningBinaries', path) };
}

export function validateBaseline(raw) {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) fail('baseline must be an object');
  if (raw.schema !== 'df-sec-baseline.v1') fail('schema must be df-sec-baseline.v1');
  if (!raw.network || typeof raw.network !== 'object' || Array.isArray(raw.network)) fail('network must be an explicit object');
  const network = raw.network;
  const publicListeners = requiredArray(network.publicListeners, 'network.publicListeners').map((row, i) => normalizeListener(row, `network.publicListeners[${i}]`))
    .sort((a, b) => compare(listenerKey(a), listenerKey(b)));
  for (const row of publicListeners) {
    if (!isExposedAddress(row.address)) fail('network.publicListeners must contain only listeners outside loopback and Tailscale');
  }
  const listenerKeys = new Set(publicListeners.map(listenerKey));
  if (listenerKeys.size !== publicListeners.length) fail('network.publicListeners contains duplicates');

  if (!raw.ssh || typeof raw.ssh !== 'object' || Array.isArray(raw.ssh)) fail('ssh must be an explicit object');
  const ssh = raw.ssh;
  const sshDirectories = requiredArray(ssh.directories, 'ssh.directories').map((row, i) => {
    if (!row || typeof row !== 'object' || Array.isArray(row)) fail(`ssh.directories[${i}] must be an object`);
    return { ...row, path: absolutePath(row.path, `ssh.directories[${i}].path`) };
  }).sort((a, b) => compare(a.path, b.path));
  const sshFiles = normalizePathRows(requiredArray(ssh.files, 'ssh.files'), 'ssh.files');
  for (const [index, row] of sshFiles.entries()) {
    if (sshKind(row.path) === 'ssh_private_key' && row.mode !== undefined && row.mode !== 0o600) fail(`ssh.files[${index}].mode for a private key must be exactly 0600`);
  }
  const directoryPaths = new Set(sshDirectories.map(row => row.path));
  if (directoryPaths.size !== sshDirectories.length) fail('ssh.directories contains duplicate paths');

  const secrets = normalizePathRows(requiredArray(raw.secrets, 'secrets'), 'secrets', { secret: true });
  const gitCanon = requiredArray(raw.gitCanon, 'gitCanon').map((row, i) => {
    if (!row || typeof row !== 'object' || Array.isArray(row)) fail(`gitCanon[${i}] must be an object`);
    if (!text(row.name)) fail(`gitCanon[${i}].name is required`);
    if (!validGitRef(row.ref)) fail(`gitCanon[${i}].ref must be a safe Git ref`);
    if (typeof row.commit !== 'string' || !sha40.test(row.commit)) fail(`gitCanon[${i}].commit must be a lowercase Git commit SHA`);
    if (row.tree !== undefined && (typeof row.tree !== 'string' || !sha40.test(row.tree))) fail(`gitCanon[${i}].tree must be a lowercase Git tree SHA`);
    if (row.clean !== undefined && typeof row.clean !== 'boolean') fail(`gitCanon[${i}].clean must be boolean`);
    return { ...row, name: row.name, path: absolutePath(row.path, `gitCanon[${i}].path`), ref: row.ref };
  }).sort((a, b) => compare(a.name, b.name));
  const canonNames = new Set(gitCanon.map(row => row.name));
  if (canonNames.size !== gitCanon.length) fail('gitCanon contains duplicate names');

  const sqlite = requiredArray(raw.sqlite, 'sqlite').map((row, i) => {
    if (!row || typeof row !== 'object' || Array.isArray(row)) fail(`sqlite[${i}] must be an object`);
    if (row.integrity !== undefined && row.integrity !== 'ok') fail(`sqlite[${i}].integrity must be ok`);
    if (row.backupDir !== undefined || row.kind !== undefined) {
      if (row.kind !== 'decision-ledger') fail('sqlite backup enrollment requires kind decision-ledger');
      absolutePath(row.backupDir, 'sqlite.backupDir');
      if ([...secrets, ...sshFiles].some(s => resolve(s.path) === resolve(row.path))) fail('sqlite backup overlaps sensitive inventory');
    }
    return { ...row, path: absolutePath(row.path, `sqlite[${i}].path`), integrity: row.integrity ?? 'ok' };
  }).sort((a, b) => compare(a.path, b.path));
  const sqlitePaths = new Set(sqlite.map(row => row.path));
  if (sqlitePaths.size !== sqlite.length) fail('sqlite contains duplicate paths');
  const backupDirs = new Set();
  for (const row of sqlite) {
    if (row.backupDir === undefined) continue;
    const canonical = resolve(row.backupDir);
    if (backupDirs.has(canonical)) fail('sqlite contains duplicate backupDir');
    backupDirs.add(canonical);
  }
  if (raw.host !== undefined && (typeof raw.host !== 'string' || !/^[a-zA-Z0-9][a-zA-Z0-9_.:-]{0,127}$/.test(raw.host))) fail('host invalid');
  if (raw.dispatcher !== undefined) {
    absolutePath(raw.dispatcher?.path, 'dispatcher.path');
    if (!Number.isSafeInteger(raw.dispatcher.maxAgeMs) || raw.dispatcher.maxAgeMs < 1) fail('dispatcher.maxAgeMs invalid');
  }
  return { ...(raw.deepHost !== undefined && { deepHost: validateDeepHost(raw.deepHost) }), ...(raw.host === undefined ? {} : { host: raw.host }), ...(raw.dispatcher ? { dispatcher: raw.dispatcher } : {}), schema: raw.schema, network: { publicListeners }, ssh: { directories: sshDirectories, files: sshFiles }, secrets, gitCanon, sqlite };
}

function parseIpv6(lower) {
  if (!/^[\da-f:.]+$/.test(lower)) return null;
  const halves = lower.split('::');
  if (halves.length > 2) return null;
  const parseGroups = value => {
    if (!value) return [];
    const parts = value.split(':');
    if (parts.some(part => !/^[\da-f]{1,4}$/.test(part))) return null;
    return parts.map(part => Number.parseInt(part, 16));
  };
  const left = parseGroups(halves[0]);
  const right = halves.length === 2 ? parseGroups(halves[1]) : [];
  if (left === null || right === null) return null;
  const missing = 8 - left.length - right.length;
  if (missing < 0 || (halves.length === 1 && missing !== 0) || (halves.length === 2 && missing < 1)) return null;
  return [...left, ...Array(missing).fill(0), ...right];
}

function compressIpv6(groups) {
  let bestStart = -1, bestLength = 0;
  for (let i = 0; i < 8;) {
    if (groups[i] !== 0) { i++; continue; }
    let end = i;
    while (end < 8 && groups[end] === 0) end++;
    if (end - i > bestLength) { bestStart = i; bestLength = end - i; }
    i = end;
  }
  const hex = groups.map(part => part.toString(16));
  if (bestLength < 2) return hex.join(':');
  const left = hex.slice(0, bestStart).join(':');
  const right = hex.slice(bestStart + bestLength).join(':');
  if (!left && !right) return '::';
  if (!left) return `::${right}`;
  if (!right) return `${left}::`;
  return `${left}::${right}`;
}

function validIpv4(parts) {
  return parts.length === 4 && parts.every(part => /^\d+$/.test(part) && Number(part) <= 255 && String(Number(part)) === part);
}

export function canonicalAddress(address) {
  if (!text(address)) return address;
  const lower = address.trim().toLowerCase();
  if (!lower.includes(':')) {
    const parts = lower.split('.');
    return validIpv4(parts) ? parts.map(Number).join('.') : lower;
  }
  const groups = parseIpv6(lower);
  return groups ? compressIpv6(groups) : lower;
}

export function isIpAddress(address) {
  const lower = String(address ?? '').trim().toLowerCase();
  return lower.includes(':') ? parseIpv6(lower) !== null : validIpv4(lower.split('.'));
}

function decodeProcAddress(hex, ipv6) {
  if (!ipv6) {
    if (!/^[\da-f]{8}$/i.test(hex)) throw new Error('invalid IPv4 proc address');
    const bytes = hex.match(/[\da-f]{2}/gi) ?? [];
    return bytes.reverse().map(byte => Number.parseInt(byte, 16)).join('.');
  }
  if (!/^[\da-f]{32}$/i.test(hex)) throw new Error('invalid IPv6 proc address');
  let normalized = '';
  for (let word = 0; word < 4; word++) {
    const bytes = hex.slice(word * 8, word * 8 + 8).match(/[\da-f]{2}/gi);
    if (bytes?.length !== 4) throw new Error('invalid IPv6 proc address');
    normalized += bytes.reverse().join('');
  }
  const groups = normalized.match(/[\da-f]{4}/gi).map(part => Number.parseInt(part, 16));
  return canonicalAddress(groups.map(part => part.toString(16)).join(':'));
}

function procSockets(contents) {
  const out = [];
  for (const [protocol, textContent] of Object.entries(contents)) {
    if (!protocols.has(protocol) || textContent == null) continue;
    for (const line of String(textContent).split('\n').slice(1)) {
      const cols = line.trim().split(/\s+/);
      if (cols.length < 4 || !cols[1].includes(':')) continue;
      const [addressHex, portHex] = cols[1].split(':');
      const [, remotePortHex] = cols[2].split(':');
      const state = cols[3];
      if (protocol.startsWith('tcp') && state !== '0A') continue;
      if (protocol.startsWith('udp') && Number.parseInt(remotePortHex, 16) !== 0) continue;
      const port = Number.parseInt(portHex, 16);
      if (!Number.isSafeInteger(port) || port < 1 || port > 65535) continue;
      out.push({ protocol, address: decodeProcAddress(addressHex, protocol.endsWith('6')), port, inode: cols[9] });
    }
  }
  return out;
}

export function parseProcNet(contents) {
  const unique = new Map();
  for (const { inode, ...row } of procSockets(contents)) unique.set(listenerKey(row), row);
  return [...unique.values()].sort((a, b) => compare(listenerKey(a), listenerKey(b)));
}

export function listenerKey(row) {
  return `${row.protocol}|${canonicalAddress(row.address)}|${row.port}`;
}

function ipv4Parts(address) {
  const parts = address.split('.');
  return parts.length === 4 && parts.every(part => /^\d+$/.test(part)) ? parts.map(Number) : null;
}

function unmapIpv4(address) {
  const groups = parseIpv6(address);
  if (!groups || groups.slice(0, 5).some(part => part !== 0) || groups[5] !== 0xffff) return null;
  const high = groups[6], low = groups[7];
  return [high >> 8, high & 255, low >> 8, low & 255].join('.');
}

export function isLoopbackAddress(address) {
  const canonical = canonicalAddress(address);
  const v4 = ipv4Parts(canonical) ?? ipv4Parts(unmapIpv4(canonical) ?? '');
  return (v4?.[0] === 127) || canonical === '::1';
}

export function isTailscaleAddress(address) {
  const canonical = canonicalAddress(address);
  const v4 = ipv4Parts(canonical) ?? ipv4Parts(unmapIpv4(canonical) ?? '');
  if (v4 && v4[0] === 100 && v4[1] >= 64 && v4[1] <= 127) return true;
  return canonical.startsWith('fd7a:115c:a1e0:');
}

export function isExposedAddress(address) {
  return !isLoopbackAddress(address) && !isTailscaleAddress(address);
}

function safeError(error) {
  return String(error?.message ?? error).replace(/\s+/g, ' ').slice(0, 240);
}

async function readProcNet(procRoot = '/proc') {
  const names = { tcp: 'tcp4', tcp6: 'tcp6', udp: 'udp4', udp6: 'udp6' };
  const entries = await Promise.all(Object.entries(names).map(async ([name, protocol]) => {
    try { return [protocol, await readFile(`${procRoot}/net/${name}`, 'utf8')]; }
    catch (error) { if (error.code === 'ENOENT' && name.endsWith('6')) return null; throw error; }
  }));
  return Object.fromEntries(entries.filter(Boolean));
}

export async function collectPublicListeners({ procNet, procRoot } = {}) {
  return parseProcNet(procNet ?? await readProcNet(procRoot)).filter(row => isExposedAddress(row.address));
}

async function hashOpenedFile(path) {
  const handle = await open(path, constants.O_RDONLY | constants.O_NOFOLLOW);
  try {
    const stat = await handle.stat();
    if (!stat.isFile()) throw new Error('unsafe_file_type: not a regular file');
    const hash = createHash('sha256');
    for await (const chunk of handle.createReadStream({ autoClose: false })) hash.update(chunk);
    return { present: true, sha256: hash.digest('hex'), mode: stat.mode & 0o7777 };
  } finally { await handle.close(); }
}

async function fileObservation(path, kind) {
  try {
    const link = await lstat(path);
    if (!link.isFile()) return { path, kind, present: true, unsafeType: true };
    return { path, kind, ...await hashOpenedFile(path) };
  } catch (error) {
    if (error.code === 'ENOENT') return { path, kind, present: false };
    return { path, kind, present: true, error: safeError(error) };
  }
}

function sshKind(path) {
  const name = path.split('/').at(-1);
  if (name === 'config') return 'ssh_config';
  if (/^(id_[^/]+|.*\.(?:pem|key))$/.test(name) && !name.endsWith('.pub')) return 'ssh_private_key';
  return 'ssh_key';
}

async function collectSshFiles(baseline) {
  const expected = new Map(baseline.ssh.files.map(row => [row.path, row]));
  const paths = new Set(expected.keys());
  const unexpected = [];
  for (const directory of baseline.ssh.directories) {
    let entries;
    try {
      const stat = await lstat(directory.path);
      if (!stat.isDirectory()) throw new Error('unsafe_directory_type: not a real directory');
      entries = await readdir(directory.path, { withFileTypes: true });
    } catch (error) {
      unexpected.push({ path: directory.path, present: error.code !== 'ENOENT', error: safeError(error), directory: true });
      continue;
    }
    for (const entry of entries) {
      const path = `${directory.path.replace(/\/$/, '')}/${entry.name}`;
      if (expected.has(path)) continue;
      paths.add(path);
      unexpected.push({ path, unexpected: true });
    }
  }
  const rows = [];
  const unexpectedPaths = new Set(unexpected.filter(row => !row.directory).map(row => row.path));
  for (const path of [...paths].sort(compare)) {
    if (!unexpectedPaths.has(path)) {
      rows.push({ ...await fileObservation(path, sshKind(path)), unexpected: false });
      continue;
    }
    try {
      const stat = await lstat(path);
      rows.push({ path, kind: sshKind(path), present: true, unexpected: true, ...(stat.isFile() ? {} : { unsafeType: true }) });
    } catch (error) {
      rows.push({ path, kind: sshKind(path), present: error.code !== 'ENOENT', unexpected: true, error: safeError(error) });
    }
  }
  rows.push(...unexpected.filter(row => row.directory));
  return rows.sort((a, b) => compare(a.path, b.path));
}

async function collectSecrets(baseline) {
  const rows = [];
  for (const row of baseline.secrets) rows.push({ ...await fileObservation(row.path, 'secret'), required: row.required });
  return rows.sort((a, b) => compare(a.path, b.path));
}

async function defaultGitExec(args) {
  const result = await execFileAsync('git', args, { encoding: 'utf8', timeout: 10_000, maxBuffer: 1024 * 1024 });
  return result.stdout;
}

async function collectGitCanon(baseline, { gitExec = defaultGitExec } = {}) {
  const rows = [];
  for (const entry of baseline.gitCanon) {
    const run = async args => (await gitExec(['-C', entry.path, ...args])).trim();
    try {
      const commit = await run(['rev-parse', '--verify', `${entry.ref}^{commit}`]);
      const tree = await run(['rev-parse', '--verify', `${entry.ref}^{tree}`]);
      if (!sha40.test(commit) || !sha40.test(tree)) throw new Error('git_canon_invalid_output');
      const row = { name: entry.name, path: entry.path, ref: entry.ref, commit, tree };
      if (entry.clean === true) row.clean = (await run(['--no-optional-locks', 'status', '--porcelain=v1', '--untracked-files=all'])).length === 0;
      rows.push(row);
    } catch (error) {
      rows.push({ name: entry.name, path: entry.path, ref: entry.ref, error: safeError(error) });
    }
  }
  return rows.sort((a, b) => compare(a.name, b.name));
}

const restoreErrorCodes = new Set([
  'ledger_backup_paths_invalid', 'ledger_backup_schema_invalid', 'ledger_receipt_key_invalid',
  'ledger_restore_mismatch', 'ledger_restore_stale', 'ledger_restore_receipt_missing',
  'ledger_restore_receipt_invalid', 'ledger_restore_receipt_stale', 'ledger_restore_receipt_unauthenticated',
]);
function restoreErrorCode(error) {
  const code = typeof error?.code === 'string' ? error.code : error?.message;
  return restoreErrorCodes.has(code) ? code : 'ledger_drill_io_or_integrity_failure';
}

async function collectSqlite(baseline, options) {
  const { database } = options;
  const now = options.now ?? Date.now;
  if (!baseline.sqlite.length) return [];
  const Database = database ?? (await import('node:sqlite')).DatabaseSync;
  const backupDirs = baseline.sqlite.map(entry => entry.backupDir).filter(dir => typeof dir === 'string');
  const rows = [];
  for (const entry of baseline.sqlite) {
    let db;
    try {
      db = new Database(entry.path, { readOnly: true });
      const result = db.prepare('PRAGMA integrity_check').all();
      const values = result.map(row => String(row.integrity_check ?? row.integrityCheck ?? Object.values(row)[0]));
      const row = { path: entry.path, integrity: values.join(';'), rows: result.length };
      if (entry.backupDir && row.integrity === 'ok') {
        try {
          const { verifyLedgerReceipt, ledgerAnchor } = await import('./local/ledger-backup.mjs');
          // Refuse mixed stores even when an older receipt still matches the journal anchor.
          const unexpected = db.prepare(`SELECT 1 FROM sqlite_schema WHERE type IN ('table','view')
            AND name NOT IN ('ledger_records','decisions','decision_proposals') LIMIT 1`).get();
          if (unexpected) throw new Error('ledger_backup_schema_invalid');
          const expected = ledgerAnchor(db);
          const receipt = await verifyLedgerReceipt(entry.backupDir, { now, sourcePath: entry.path, backupDirs,
            ...(options.receiptKeyPath !== undefined && { receiptKeyPath: options.receiptKeyPath }) });
          // Fail closed when the live ledger advanced while the artifact was being verified.
          const after = ledgerAnchor(db);
          if (after.rowCount !== expected.rowCount || after.tipHash !== expected.tipHash ||
              receipt.rowCount !== expected.rowCount || receipt.tipHash !== expected.tipHash) {
            throw new Error('ledger_restore_stale');
          }
          row.restore = receipt;
        } catch (error) {
          // Never expose driver diagnostics, SQL values, credentials or journal lines.
          row.restoreError = restoreErrorCode(error);
        }
      }
      rows.push(row);
    } catch (error) {
      rows.push({ path: entry.path, error: safeError(error) });
    } finally { db?.close(); }
  }
  return rows.sort((a, b) => compare(a.path, b.path));
}

async function withDirectory(directory, inspect) {
  const fd = await open(directory, constants.O_RDONLY | constants.O_DIRECTORY | constants.O_NOFOLLOW);
  try { return await inspect(`/proc/self/fd/${fd.fd}`, fd); }
  finally { await fd.close(); }
}

async function sudoObservation(path, source) {
  let fd;
  try {
    fd = await open(source, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
    const stat = await fd.stat();
    if (!stat.isFile()) return { path, present: true, unsafeType: true };
    if (stat.size > 1024 * 1024) throw new Error('oversized_sudoers_file');
    const bytes = await fd.readFile();
    // The digest pins the entire policy, not just the presence of a NOPASSWD tag.
    const nopasswd = bytes.toString('utf8').replace(/\\\r?\n/g, '').split('\n').some(line => /\bNOPASSWD\s*:/i.test(line.split(/(?<!\\)#(?!\d)/)[0]));
    return { path, present: true, mode: stat.mode & 0o7777, uid: stat.uid, gid: stat.gid, nopasswd,
      sha256: createHash('sha256').update(bytes).digest('hex') };
  } catch (error) {
    if (error.code === 'ENOENT') return { path, present: false };
    if (error.code === 'ELOOP') return { path, present: true, unsafeType: true };
    return { path, present: true, error: safeError(error) };
  } finally { await fd?.close(); }
}

async function collectSudoers({ file, directory }) {
  const rows = [await sudoObservation(file, file)];
  try {
    await withDirectory(directory, async source => {
      for (const name of (await readdir(source)).sort(compare)) rows.push(await sudoObservation(join(directory, name), join(source, name)));
    });
  } catch (error) { rows.push({ path: directory, error: safeError(error) }); }
  return rows;
}

async function listTimers(scope) {
  const timers = new Set();
  for (const cmd of ['list-unit-files', 'list-units']) {
    const { stdout } = await execFileAsync('/usr/bin/systemctl', [`--${scope}`, '--no-pager', '--no-legend', '--plain', '--all', '--type=timer', cmd],
      { timeout: 10000, env: { ...process.env, LC_ALL: 'C', SYSTEMD_COLORS: '0' } });
    for (const line of stdout.trim().split('\n').filter(Boolean)) {
      const name = line.trim().split(/\s+/)[0];
      if (!name.endsWith('.timer')) throw new Error('unexpected_systemctl_output');
      timers.add(name);
    }
  }
  return [...timers].sort(compare);
}

async function serviceModes(paths) {
  const rows = new Map();
  const inspect = (path, stat) => {
    rows.set(path, stat.isFile() || stat.isDirectory() ? { path, mode: stat.mode & 0o7777, uid: stat.uid, gid: stat.gid } : { path, error: 'unsafe_service_path' });
  };
  for (const path of paths) {
    try {
      const stat = await lstat(path);
      inspect(path, stat);
      if (stat.isDirectory()) await withDirectory(path, async (source, fd) => {
        // Check the directory actually enumerated, not just the earlier path lookup.
        inspect(path, await fd.stat());
        for (const name of (await readdir(source)).sort(compare)) {
          const child = await lstat(join(source, name));
          if (!child.isDirectory() && (child.mode & 0o111)) inspect(join(path, name), child);
        }
      });
    } catch (error) { rows.set(path, { ...rows.get(path), path, error: safeError(error) }); }
  }
  return [...rows.values()].sort((a, b) => compare(a.path, b.path));
}

async function listeningOwners({ procRoot = '/proc', procNet }) {
  const sockets = procSockets(procNet ?? await readProcNet(procRoot));
  if (sockets.some(s => !/^[1-9]\d*$/.test(s.inode))) throw new Error('missing_listener_inode');
  const inodes = new Set(sockets.map(s => s.inode)), seen = new Set(), binaries = new Set();
  if (!inodes.size) return { paths: [], unattributed: 0 };
  for (const pid of (await readdir(procRoot)).filter(p => /^\d+$/.test(p)).sort(compare)) {
    const base = join(procRoot, pid);
    try {
      for (const fd of await readdir(join(base, 'fd'))) {
        let link;
        try { link = await readlink(join(base, 'fd', fd)); }
        catch (error) { if (error.code === 'ENOENT') continue; throw error; }
        const inode = /^socket:\[(\d+)\]$/.exec(link)?.[1];
        if (!inodes.has(inode)) continue;
        binaries.add(await readlink(join(base, 'exe')));
        seen.add(inode);
      }
    } catch (error) { if (!['ENOENT', 'ESRCH', 'EACCES', 'EPERM'].includes(error.code)) throw error; }
  }
  return { paths: [...binaries].sort(compare), unattributed: inodes.size - seen.size };
}

async function collectDeepHost(cfg, options, collect) {
  const [sudoers, user, system, services, owners] = await Promise.all([
    collect('sudoers', () => collectSudoers(cfg.sudoers), []),
    ...['user', 'system'].map(scope => collect(`timers.${scope}`, () => (options.listTimers ?? listTimers)(scope), null)),
    collect('servicePaths', () => serviceModes(cfg.servicePaths), []),
    collect('listeningBinaries', () => listeningOwners(options), null),
  ]);
  return { sudoers, timers: { user, system }, services, owners };
}

function compareDeepHost(cfg, state) {
  if (!state) return [alert('collector_error', 'high', { name: 'deepHost', error: 'missing_snapshot' })];
  const alerts = compareHashRows({ expectedRows: cfg.sudoers.files, observedRows: state.sudoers, domain: 'sudoers' });
  // Owners can change the mode; write access to an enrolled directory also allows replacement of its entries.
  const writable = row => cfg.agentUids.includes(row.uid) || (row.mode & 0o002) || ((row.mode & 0o020) && cfg.agentGids.includes(row.gid));
  for (const row of state.sudoers) {
    const pin = cfg.sudoers.files.find(p => p.path === row.path);
    if (!pin) {
      const type = row.error ? 'sudoers_check_failed' : row.unsafeType ? 'sudoers_unsafe_type' : 'sudoers_unexpected';
      alerts.push(alert(type, 'high', { path: row.path, ...(row.error && { error: row.error }) }));
    }
    if (row.nopasswd && row.sha256 !== pin?.sha256) alerts.push(alert('sudoers_nopasswd_unexpected', 'high', { path: row.path }));
    if (row.mode & 0o222) alerts.push(alert('sudoers_writable', 'high', { path: row.path }));
  }
  for (const scope of ['user', 'system']) {
    const timers = state.timers[scope];
    if (!timers) continue; // A failed probe already has a collector_error.
    for (const name of timers) if (!cfg.timers[scope].includes(name)) alerts.push(alert('timer_unexpected', 'high', { scope, name }));
    for (const name of cfg.timers[scope]) if (!timers.includes(name)) alerts.push(alert('timer_missing', 'medium', { scope, name }));
  }
  for (const row of state.services) {
    if (row.error) alerts.push(alert('service_path_check_failed', 'high', { path: row.path, error: row.error }));
    if (writable(row)) alerts.push(alert('service_path_writable', 'high', { path: row.path }));
  }
  for (const path of state.owners?.paths ?? []) if (!cfg.listeningBinaries.includes(path)) alerts.push(alert('listening_binary_unexpected', 'high', { path }));
  if (state.owners?.unattributed) alerts.push(alert('collector_error', 'high', { name: 'listeningBinaries', error: 'listener_owner_unattributed', count: state.owners.unattributed }));
  return alerts;
}

export async function collectSecurityState(baseline, options = {}) {
  const checked = validateBaseline(baseline);
  const errors = [];
  const collect = async (name, action, empty) => {
    try { return await action(); }
    catch (error) {
      errors.push({ collector: name, error: safeError(error) });
      return empty;
    }
  };
  // Use the same socket table snapshot for listener identity and public port drift.
  const net = options.procNet ?? await collect('network', () => readProcNet(options.procRoot), {});
  const [publicListeners, sshFiles, secrets, gitCanon, sqlite] = await Promise.all([
    collect('network', () => collectPublicListeners({ procNet: net }), []),
    collect('ssh', () => collectSshFiles(checked), []),
    collect('secrets', () => collectSecrets(checked), []),
    collect('gitCanon', () => collectGitCanon(checked, options), []),
    collect('sqlite', () => collectSqlite(checked, options), []),
  ]);
  let dispatcher;
  if (checked.dispatcher) {
    const { path, maxAgeMs } = checked.dispatcher;
    let receipt, status;
    try {
      const handle = await open(path, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
      try {
        const stat = await handle.stat();
        if (!stat.isFile() || stat.size > 4096) throw new Error('invalid_round_file');
        const raw = JSON.parse(await handle.readFile('utf8'));
        status = roundStatus(raw, maxAgeMs, (options.now ?? Date.now)());
        if (['fresh', 'stale', 'degraded'].includes(status)) {
          const { schema, tick, timestamp, activeSlots, checkedSlots, outcome } = raw;
          receipt = { schema, tick, timestamp, activeSlots, checkedSlots, outcome };
        }
      } finally { await handle.close(); }
    } catch (error) { status = error.code === 'ENOENT' ? 'missing' : 'invalid'; }
    dispatcher = { maxAgeMs, status, receipt: receipt ?? null };
  }
  const deepHost = checked.deepHost && await collectDeepHost(checked.deepHost, { ...options, procNet: net }, collect);
  errors.sort((a, b) => compare(a.collector, b.collector));
  return { publicListeners, sshFiles, secrets, gitCanon, sqlite, errors, ...(deepHost && { deepHost }), ...(dispatcher && { dispatcher }) };
}

function alert(type, severity, detail) {
  return { type, severity, ...detail };
}

function compareHashRows({ expectedRows, observedRows, domain, secret = false }) {
  const alerts = [];
  const observed = new Map(observedRows.map(row => [row.path, row]));
  for (const expected of expectedRows) {
    const row = observed.get(expected.path);
    const base = { path: expected.path };
    if (!row || row.present === false) {
      if (expected.required) alerts.push(alert(`${domain}_missing`, 'high', { ...base, expected: { present: true }, observed: { present: false } }));
      continue;
    }
    if (row.error) {
      alerts.push(alert(`${domain}_check_failed`, 'high', { ...base, error: row.error }));
      continue;
    }
    if (row.unsafeType) {
      alerts.push(alert(`${domain}_unsafe_type`, 'high', { ...base, expected: { type: 'regular_file' }, observed: { type: 'not_regular_file' } }));
      continue;
    }
    if (expected.sha256 !== undefined && row.sha256 !== expected.sha256) {
      const type = domain === 'ssh_file' ? `${row.kind === 'ssh_config' ? 'ssh_config' : 'ssh_key'}_hash_drift` : `${domain}_hash_drift`;
      alerts.push(alert(type, 'high', { ...base, expected: { sha256: expected.sha256 }, observed: { sha256: row.sha256 } }));
    }
    const expectedMode = secret || row.kind === 'ssh_private_key' ? 0o600 : expected.mode;
    if (expectedMode !== undefined && row.mode !== expectedMode) {
      alerts.push(alert(secret ? 'secret_permissions_drift' : `${domain}_mode_drift`, 'high', {
        ...base, expected: { mode: modeText(expectedMode) }, observed: { mode: modeText(row.mode) },
      }));
    }
  }
  return alerts;
}

function alertSort(a, b) {
  return compare(a.type, b.type) || compare(a.path ?? '', b.path ?? '') || compare(a.name ?? '', b.name ?? '') ||
    compare(a.observed?.port ?? 0, b.observed?.port ?? 0) || compare(JSON.stringify(a.expected ?? null), JSON.stringify(b.expected ?? null));
}

export function verifiedLedgerRestore(r, observedAt = Infinity) {
  if (r?.schema !== 'df-ledger-restore.v1' || r.kind !== 'decision-ledger' || r.integrity !== 'ok') return false;
  if (!Number.isSafeInteger(r.rowCount) || r.rowCount < 0 || typeof r.sha256 !== 'string' || !hex64.test(r.sha256)) return false;
  if (r.rowCount === 0 ? r.tipHash !== null : typeof r.tipHash !== 'string' || !hex64.test(r.tipHash)) return false;
  return typeof r.artifact === 'string' && r.artifact.startsWith('/') && typeof r.verifiedAt === 'string' && Date.parse(r.verifiedAt) <= observedAt;
}

export function compareSecurityState(baselineInput, observed) {
  const baseline = validateBaseline(baselineInput);
  const alerts = [];
  const actual = new Map((observed.publicListeners ?? []).map(row => [listenerKey(normalizeListener(row, 'observed listener')), row]));
  const expected = new Map(baseline.network.publicListeners.map(row => [listenerKey(row), row]));
  for (const [key, row] of [...actual].sort(([a], [b]) => compare(a, b))) {
    if (!expected.has(key)) alerts.push(alert('public_port_unexpected', 'high', {
      observed: { protocol: row.protocol, address: row.address, port: row.port },
      message: 'listener is reachable outside loopback and Tailscale but absent from the baseline',
    }));
  }
  for (const [key, row] of [...expected].sort(([a], [b]) => compare(a, b))) {
    if (!actual.has(key)) alerts.push(alert('public_port_missing', 'medium', {
      expected: { protocol: row.protocol, address: row.address, port: row.port },
      message: 'baseline public listener is no longer present',
    }));
  }

  alerts.push(...compareHashRows({ expectedRows: baseline.ssh.files, observedRows: observed.sshFiles, domain: 'ssh_file' }));
  for (const row of observed.sshFiles ?? []) {
    if (row.unexpected) alerts.push(alert('ssh_file_unexpected', 'medium', { path: row.path,
      message: 'uninventoried entry appeared in an SSH canon directory' }));
    if (row.directory && row.error) alerts.push(alert('ssh_file_check_failed', 'high', { path: row.path, error: row.error }));
  }
  alerts.push(...compareHashRows({ expectedRows: baseline.secrets, observedRows: observed.secrets, domain: 'secret', secret: true }));

  const observedCanon = new Map((observed.gitCanon ?? []).map(row => [row.name, row]));
  for (const expected of baseline.gitCanon) {
    const row = observedCanon.get(expected.name);
    const base = { name: expected.name, path: expected.path, ref: expected.ref };
    if (!row) alerts.push(alert('git_canon_check_failed', 'high', { ...base, error: 'collector returned no row' }));
    else if (row.error) alerts.push(alert('git_canon_check_failed', 'high', { ...base, error: row.error }));
    else {
      if (row.commit !== expected.commit) alerts.push(alert('git_canon_commit_drift', 'high', { ...base,
        expected: { commit: expected.commit }, observed: { commit: row.commit } }));
      if (expected.tree !== undefined && row.tree !== expected.tree) alerts.push(alert('git_canon_tree_drift', 'high', { ...base,
        expected: { tree: expected.tree }, observed: { tree: row.tree } }));
      if (expected.clean === true && row.clean === false) alerts.push(alert('git_canon_worktree_dirty', 'medium', { ...base,
        expected: { clean: true }, observed: { clean: false } }));
    }
  }

  const observedSqlite = new Map((observed.sqlite ?? []).map(row => [row.path, row]));
  for (const expected of baseline.sqlite) {
    const row = observedSqlite.get(expected.path);
    const base = { path: expected.path };
    if (!row) alerts.push(alert('sqlite_integrity_check_failed', 'high', { ...base, error: 'collector returned no row' }));
    else if (row.error) alerts.push(alert('sqlite_integrity_check_failed', 'high', { ...base, error: row.error }));
    else if (row.rows !== 1 || row.integrity !== expected.integrity) alerts.push(alert('sqlite_integrity_drift', 'high', { ...base,
      expected: { integrity: expected.integrity, rows: 1 }, observed: { integrity: row.integrity, rows: row.rows } }));
  }

  for (const entry of baseline.sqlite.filter(s => s.backupDir)) {
    const row = observedSqlite.get(entry.path);
    if (!verifiedLedgerRestore(row?.restore)) alerts.push(alert('sqlite_restore_failed', 'high', { path: entry.path, error: row?.restoreError ?? 'restore_not_verified' }));
  }
  if (baseline.dispatcher && observed.dispatcher?.status !== 'fresh') alerts.push(alert('dispatcher_round_unhealthy', 'high', {
    path: baseline.dispatcher.path, status: observed.dispatcher?.status ?? 'missing' }));
  if (baseline.deepHost) alerts.push(...compareDeepHost(baseline.deepHost, observed.deepHost));
  for (const error of observed.errors ?? []) alerts.push(alert('collector_error', 'high', { name: error.collector, error: error.error }));
  return alerts.sort(alertSort);
}

export async function runSecurityWatch({ baseline, dryRun = false, collectOptions = {} } = {}) {
  const checked = validateBaseline(baseline);
  const observed = await collectSecurityState(checked, { ...collectOptions, dryRun });
  const alerts = compareSecurityState(checked, observed);
  return {
    schema: 'df-sec-watch-report.v1',
    dryRun: dryRun === true,
    ...(checked.host && { host: checked.host, observedAt: new Date((collectOptions.now ?? Date.now)()).toISOString() }),
    ok: alerts.length === 0,
    checked: {
      publicListeners: observed.publicListeners.length,
      sshFiles: observed.sshFiles.length,
      secrets: observed.secrets.length,
      gitCanon: observed.gitCanon.length,
      sqlite: observed.sqlite.length,
    },
    observed,
    alerts,
  };
}

export function formatSecurityReport(report) {
  const lines = [`df-sec-watch: ${report.ok ? 'ok' : 'drift'} (${report.alerts.length} alert${report.alerts.length === 1 ? '' : 's'})${report.dryRun ? ' [dry-run]' : ''}`];
  for (const row of report.alerts) {
    const subject = row.path ?? row.name ?? `${row.observed?.protocol ?? ''}:${row.observed?.address ?? ''}:${row.observed?.port ?? ''}`;
    lines.push(`${row.severity} ${row.type} ${subject}`.trim());
  }
  return lines.join('\n');
}

if (process.argv[1] && import.meta.url === pathToFileURL(resolve(process.argv[1])).href) {
  let json = process.argv.slice(2).includes('--json');
  try {
    const { values: v } = parseArgs({ options: {
      baseline: { type: 'string' }, 'proc-root': { type: 'string' }, 'receipt-key': { type: 'string' },
      'dry-run': { type: 'boolean' }, json: { type: 'boolean' }, help: { type: 'boolean' },
    } });
    json = v.json === true;
    if (v.help) console.log(usage);
    else {
      if (!v.baseline) throw new Error(usage);
      const baseline = JSON.parse(await readFile(v.baseline, 'utf8'));
      const report = await runSecurityWatch({ baseline, dryRun: v['dry-run'] === true,
        collectOptions: { procRoot: v['proc-root'], ...(v['receipt-key'] !== undefined && { receiptKeyPath: v['receipt-key'] }) } });
      await pipeline([(json ? JSON.stringify(report) : formatSecurityReport(report)) + '\n'], process.stdout);
      if (!report.ok) process.exitCode = 2;
    }
  } catch (error) {
    if (json) {
      await new Promise(resolve => process.stdout.write(JSON.stringify({ schema: 'df-sec-watch-report.v1', ok: false, error: error.message }) + '\n', () => resolve()));
    } else console.error(error.message);
    process.exitCode = 1;
  }
}
