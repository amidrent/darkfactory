// Only explicitly enrolled decision journals. This is not a Board export.
// Authorized restore-drill entrypoint for enrolled decision-ledger backups.
// The read-only ops/df-sec-watch.mjs consumes only the fresh HMAC-authenticated
// receipt written here; it never writes backups or auto-learns baseline pins.
import { createHash, createHmac, randomBytes, timingSafeEqual } from 'node:crypto';
import { constants, createReadStream } from 'node:fs';
import { chmod, copyFile, link, lstat, mkdir, mkdtemp, open, readFile, realpath, rename, rm } from 'node:fs/promises';
import { homedir, tmpdir } from 'node:os';
import { basename, dirname, join, resolve } from 'node:path';
import { DatabaseSync, backup } from 'node:sqlite';
import { parseArgs } from 'node:util';
import { pathToFileURL } from 'node:url';
import { decodeLedgerLine } from '../../board_pipeline/decision-ledger.mjs';
import { inside } from '../../board_pipeline/fs-safe.mjs';

export const LEDGER_RECEIPT_FILE = 'restore-receipt.json';
export const LEDGER_RECEIPT_KEY_FILE = 'ledger-drill.key';
export const DEFAULT_RECEIPT_KEY_PATH = join(homedir(), '.config', 'darkfactory', LEDGER_RECEIPT_KEY_FILE);
// Daily timer plus jitter and one missed hour: a stopped drill turns red, not green.
export const LEDGER_RECEIPT_MAX_AGE_MS = 26 * 60 * 60 * 1000;
const RECEIPT_SCHEMA = 'df-ledger-restore.v1';
const hex64 = /^[\da-f]{64}$/;
const KNOWN_CODES = new Set([
  'ledger_backup_baseline_invalid', 'ledger_backup_paths_invalid', 'ledger_backup_schema_invalid',
  'ledger_restore_mismatch', 'ledger_restore_stale', 'ledger_restore_receipt_missing',
  'ledger_restore_receipt_invalid', 'ledger_restore_receipt_stale', 'ledger_restore_receipt_unauthenticated',
  'ledger_receipt_key_invalid',
]);

class DrillError extends Error {
  constructor(code) { super(code); this.code = code; }
}
const fail = code => { throw new DrillError(code); };
const publishedReceiptErrors = new WeakSet();
const safeCode = error => {
  const code = error?.code ?? error?.message;
  return KNOWN_CODES.has(code) ? code : 'ledger_drill_io_or_integrity_failure';
};

export function ledgerAnchor(db) {
  // One SQLite statement, so count and tip always refer to the same commit.
  const { rowCount, line } = db.prepare(`SELECT count(*) AS rowCount,
    (SELECT line FROM ledger_records ORDER BY rowid DESC LIMIT 1) AS line FROM ledger_records`).get();
  return { rowCount, tipHash: rowCount ? decodeLedgerLine(line).sha256 : null };
}
const matches = (a, b) => a.rowCount === b.rowCount && a.tipHash === b.tipHash;
async function digest(path) {
  const hash = createHash('sha256');
  for await (const chunk of createReadStream(path)) hash.update(chunk);
  return hash.digest('hex');
}
async function sync(path) {
  const handle = await open(path, 'r');
  try { await handle.sync(); } finally { await handle.close(); }
}
const exclusiveCopy = (from, to) => copyFile(from, to, constants.COPYFILE_EXCL);

function receiptPayload(receipt) {
  return JSON.stringify({
    schema: receipt.schema, kind: receipt.kind, sourcePath: receipt.sourcePath, verifiedAt: receipt.verifiedAt,
    integrity: receipt.integrity, rowCount: receipt.rowCount, tipHash: receipt.tipHash, artifact: receipt.artifact,
    sha256: receipt.sha256,
  });
}
const receiptMac = (receipt, key) => createHmac('sha256', key).update(receiptPayload(receipt)).digest('hex');

async function readPrivateFile(path, maxBytes, errorCode) {
  let handle;
  try {
    handle = await open(path, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
  } catch (error) {
    if (error.code === 'ENOENT') throw Object.assign(new Error('missing'), { code: 'missing' });
    fail(errorCode);
  }
  try {
    const stat = await handle.stat();
    if (!stat.isFile() || stat.uid !== process.getuid() || (stat.mode & 0o077) !== 0 || stat.size > maxBytes) {
      fail(errorCode);
    }
    return { text: await handle.readFile('utf8'), mode: stat.mode & 0o777 };
  } finally { await handle.close(); }
}

async function readReceiptKey(keyPath, errorCode, { allowMissing = false } = {}) {
  let handle;
  try {
    handle = await open(keyPath, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
  } catch (error) {
    if (allowMissing && error.code === 'ENOENT') return null;
    fail(errorCode);
  }
  try {
    const stat = await handle.stat();
    if (!stat.isFile() || stat.uid !== process.getuid() || (stat.mode & 0o777) !== 0o600 || stat.size !== 32) {
      fail(errorCode);
    }
    return await handle.readFile();
  } finally { await handle.close(); }
}

async function canonicalBackupDir(dir) {
  try { return await realpath(dir); } catch (error) {
    if (error.code === 'ENOENT') return dir;
    fail('ledger_receipt_key_invalid');
  }
}

async function validateReceiptKeyPath(backupDirs, receiptKeyPath) {
  const dirs = Array.isArray(backupDirs) ? backupDirs : [backupDirs];
  const requested = receiptKeyPath ?? process.env.DF_LEDGER_RECEIPT_KEY ?? DEFAULT_RECEIPT_KEY_PATH;
  if (typeof requested !== 'string' || !requested.startsWith('/') || requested.split('/').includes('..') ||
      /[\x00-\x1f]/.test(requested)) fail('ledger_receipt_key_invalid');
  const keyPath = resolve(requested);
  if (dirs.some(dir => typeof dir !== 'string' || inside(dir, keyPath))) fail('ledger_receipt_key_invalid');
  const canonicalDirs = [];
  for (const dir of dirs) canonicalDirs.push(await canonicalBackupDir(dir));
  const directory = dirname(keyPath);
  // Walk up to the nearest existing ancestor so a symlinked component can never
  // hide the key directory inside any enrolled backup directory.
  let probe = directory;
  let stat;
  for (;;) {
    try { stat = await lstat(probe); break; } catch (error) {
      if (error.code !== 'ENOENT') fail('ledger_receipt_key_invalid');
      const parent = dirname(probe);
      if (parent === probe) fail('ledger_receipt_key_invalid');
      probe = parent;
    }
  }
  if (!stat.isDirectory()) fail('ledger_receipt_key_invalid');
  let canonicalProbe;
  try { canonicalProbe = await realpath(probe); } catch { fail('ledger_receipt_key_invalid'); }
  if (canonicalProbe !== probe) fail('ledger_receipt_key_invalid');
  if (canonicalDirs.some(dir => inside(dir, probe))) fail('ledger_receipt_key_invalid');
  if (probe === directory) {
    if (stat.uid !== process.getuid()) fail('ledger_receipt_key_invalid');
    if (canonicalDirs.some(dir => inside(dir, join(canonicalProbe, basename(keyPath))))) fail('ledger_receipt_key_invalid');
  }
  return keyPath;
}

async function ensureReceiptKey(backupDir, receiptKeyPath, backupDirs = [backupDir]) {
  const keyPath = await validateReceiptKeyPath(backupDirs, receiptKeyPath);
  const existing = await readReceiptKey(keyPath, 'ledger_receipt_key_invalid', { allowMissing: true });
  if (existing) return existing;
  const directory = dirname(keyPath);
  try {
    await mkdir(directory, { recursive: true, mode: 0o700 });
  } catch { fail('ledger_receipt_key_invalid'); }
  // Re-validate the canonical parent after creating it, before writing the key.
  await validateReceiptKeyPath(backupDirs, keyPath);
  const key = randomBytes(32);
  const temporary = join(directory, `.${basename(keyPath)}.${process.pid}.${randomBytes(6).toString('hex')}.tmp`);
  let handle;
  try {
    handle = await open(temporary, constants.O_WRONLY | constants.O_CREAT | constants.O_EXCL | constants.O_NOFOLLOW, 0o600);
    await handle.writeFile(key);
    await handle.sync();
    await handle.close();
    handle = undefined;
    try {
      await link(temporary, keyPath);
      await sync(directory);
    } catch (error) {
      if (error.code !== 'EEXIST') fail('ledger_receipt_key_invalid');
      const raced = await readReceiptKey(keyPath, 'ledger_receipt_key_invalid');
      if (raced) return raced;
    }
    return key;
  } catch (error) {
    if (error instanceof DrillError) throw error;
    fail('ledger_receipt_key_invalid');
  } finally {
    if (handle) await handle.close();
    await rm(temporary, { force: true });
  }
}

export async function validateLedgerPaths(sourcePath, backupDir) {
  if (typeof sourcePath !== 'string' || !sourcePath.startsWith('/') || sourcePath.split('/').includes('..') ||
      typeof backupDir !== 'string' || !backupDir.startsWith('/') || backupDir.split('/').includes('..')) {
    fail('ledger_backup_paths_invalid');
  }
  let target, source, canonicalSource, canonicalTarget;
  try {
    target = await lstat(backupDir);
    source = await lstat(sourcePath);
    canonicalSource = await realpath(sourcePath);
    canonicalTarget = await realpath(backupDir);
  } catch { fail('ledger_backup_paths_invalid'); }
  if (canonicalSource !== sourcePath || canonicalTarget !== backupDir || !source.isFile() ||
      !target.isDirectory() || target.uid !== process.getuid() || (target.mode & 0o077) ||
      source.dev === target.dev ||
      inside(dirname(sourcePath), backupDir) || inside(backupDir, dirname(sourcePath))) {
    fail('ledger_backup_paths_invalid');
  }
  return { sourcePath, backupDir };
}

async function writeSignedReceipt(backupDir, receipt, { receiptKeyPath, backupDirs = [backupDir] } = {}) {
  const target = await lstat(backupDir);
  if (!target.isDirectory() || target.uid !== process.getuid() || (target.mode & 0o077) ||
      await realpath(backupDir) !== backupDir) fail('ledger_backup_paths_invalid');
  const key = await ensureReceiptKey(backupDir, receiptKeyPath, backupDirs);
  const signed = { ...receipt, auth: { alg: 'hmac-sha256', mac: receiptMac(receipt, key) } };
  const temporary = join(backupDir, `.${LEDGER_RECEIPT_FILE}.${process.pid}.${randomBytes(6).toString('hex')}.tmp`);
  let handle, published = false;
  try {
    handle = await open(temporary, constants.O_WRONLY | constants.O_CREAT | constants.O_EXCL | constants.O_NOFOLLOW, 0o600);
    await handle.writeFile(`${JSON.stringify(signed)}\n`);
    await handle.sync();
    await handle.close();
    handle = undefined;
    await rename(temporary, join(backupDir, LEDGER_RECEIPT_FILE));
    published = true;
    await sync(backupDir);
  } catch (error) {
    if (handle) await handle.close();
    await rm(temporary, { force: true });
    if (published && error && typeof error === 'object') publishedReceiptErrors.add(error);
    throw error;
  }
  return signed;
}

async function verifyArtifact(backupDir, artifact, expectedSha) {
  if (typeof artifact !== 'string' || !artifact.startsWith('/') || artifact === backupDir || !inside(backupDir, artifact)) {
    fail('ledger_restore_mismatch');
  }
  let handle;
  try {
    if (await realpath(artifact) !== artifact) fail('ledger_restore_mismatch');
    handle = await open(artifact, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
  } catch (error) {
    if (error instanceof DrillError) throw error;
    fail('ledger_restore_mismatch');
  }
  try {
    const stat = await handle.stat();
    if (!stat.isFile() || stat.uid !== process.getuid() || (stat.mode & 0o077) !== 0) fail('ledger_restore_mismatch');
    const hash = createHash('sha256');
    for await (const chunk of handle.createReadStream({ autoClose: false })) hash.update(chunk);
    if (hash.digest('hex') !== expectedSha) fail('ledger_restore_mismatch');
  } finally { await handle.close(); }
}

export async function verifyLedgerReceipt(backupDir, { now = Date.now, maxAgeMs = LEDGER_RECEIPT_MAX_AGE_MS, sourcePath, receiptKeyPath, backupDirs } = {}) {
  if (typeof backupDir !== 'string' || !backupDir.startsWith('/') || !Number.isSafeInteger(maxAgeMs) || maxAgeMs <= 0) {
    fail('ledger_backup_paths_invalid');
  }
  await validateLedgerPaths(sourcePath, backupDir);
  const canonicalSourcePath = sourcePath;
  const enrolled = Array.isArray(backupDirs) && backupDirs.length ? [...new Set([backupDir, ...backupDirs])] : [backupDir];
  const keyPath = await validateReceiptKeyPath(enrolled, receiptKeyPath);
  let text;
  try {
    ({ text } = await readPrivateFile(join(backupDir, LEDGER_RECEIPT_FILE), 16384, 'ledger_restore_receipt_invalid'));
  } catch (error) {
    if (error.code === 'missing') fail('ledger_restore_receipt_missing');
    throw error;
  }
  let raw;
  try { raw = JSON.parse(text); } catch { fail('ledger_restore_receipt_invalid'); }
  const { schema, kind, sourcePath: receiptSourcePath, integrity, rowCount, tipHash, sha256, artifact, verifiedAt, auth } = raw ?? {};
  if (!raw || typeof raw !== 'object' || Array.isArray(raw) || schema !== RECEIPT_SCHEMA || kind !== 'decision-ledger' ||
      typeof receiptSourcePath !== 'string' || !receiptSourcePath.startsWith('/') ||
      integrity !== 'ok' || !Number.isSafeInteger(rowCount) || rowCount < 0 || typeof sha256 !== 'string' || !hex64.test(sha256) ||
      (rowCount === 0 ? tipHash !== null : typeof tipHash !== 'string' || !hex64.test(tipHash)) ||
      typeof artifact !== 'string' || !artifact.startsWith('/') || typeof verifiedAt !== 'string' ||
      !Number.isFinite(Date.parse(verifiedAt)) || !auth || auth.alg !== 'hmac-sha256' ||
      typeof auth.mac !== 'string' || !hex64.test(auth.mac)) fail('ledger_restore_receipt_invalid');
  if (receiptSourcePath !== canonicalSourcePath) fail('ledger_restore_receipt_invalid');
  const key = await readReceiptKey(keyPath, 'ledger_restore_receipt_unauthenticated');
  const actual = Buffer.from(receiptMac(raw, key), 'hex');
  const expected = Buffer.from(auth.mac, 'hex');
  if (actual.length !== expected.length || !timingSafeEqual(actual, expected)) fail('ledger_restore_receipt_unauthenticated');
  const observedAt = (typeof now === 'function' ? now : () => now)();
  const verifiedMs = Date.parse(verifiedAt);
  const age = observedAt - verifiedMs;
  if (!Number.isFinite(age) || age < 0) fail('ledger_restore_receipt_invalid');
  if (age > maxAgeMs) fail('ledger_restore_receipt_stale');
  await verifyArtifact(backupDir, artifact, sha256);
  return { schema, kind, sourcePath: receiptSourcePath, verifiedAt, integrity, rowCount, tipHash, artifact, sha256 };
}

export async function drillLedger(entry, db, { copyToTarget = exclusiveCopy, now = Date.now } = {}) {
  if (!entry || typeof entry !== 'object' || entry.kind !== 'decision-ledger') fail('ledger_backup_paths_invalid');
  const { path, backupDir } = entry;
  await validateLedgerPaths(path, backupDir);
  const stage = await mkdtemp(join(tmpdir(), 'df-snapshot-'));
  let destination;
  try {
    const snapshot = join(stage, 'snapshot.db');
    db.exec('BEGIN');
    let expected;
    try {
      // Refuse mixed stores (including native Board or credential tables).
      const unexpected = db.prepare(`SELECT 1 FROM sqlite_schema WHERE type IN ('table','view')
        AND name NOT IN ('ledger_records','decisions','decision_proposals') LIMIT 1`).get();
      if (unexpected) fail('ledger_backup_schema_invalid');
      expected = ledgerAnchor(db);
      await backup(db, snapshot);
    } finally { db.exec('ROLLBACK'); }
    await chmod(snapshot, 0o600);
    destination = await mkdtemp(join(backupDir, 'snapshot-'));
    const artifact = join(destination, 'ledger.db');
    await copyToTarget(snapshot, artifact);
    await sync(artifact);
    await sync(destination);
    await sync(backupDir);
    const verification = await mkdtemp(join(tmpdir(), 'df-isolated-restore-'));
    let sha256;
    try {
      const restored = join(verification, 'restored.db');
      await exclusiveCopy(artifact, restored);
      // A writable handle permits full constraint checking; only the private
      // restored file is opened this way, with SQL writes disabled.
      sha256 = await digest(restored);
      const check = new DatabaseSync(restored, { allowExtension: false });
      try {
        check.exec('PRAGMA trusted_schema=OFF; PRAGMA query_only=ON; PRAGMA cell_size_check=ON');
        const rows = check.prepare('PRAGMA integrity_check').all();
        if (rows.length !== 1 || rows[0].integrity_check !== 'ok' || !matches(ledgerAnchor(check), expected)) {
          fail('ledger_restore_mismatch');
        }
      } finally { check.close(); }
      if (sha256 !== await digest(snapshot) || !matches(ledgerAnchor(db), expected)) fail('ledger_restore_stale');
    } finally { await rm(verification, { recursive: true, force: true }); }
    return { schema: RECEIPT_SCHEMA, kind: entry.kind, sourcePath: path, verifiedAt: new Date(now()).toISOString(),
      integrity: 'ok', ...expected, artifact, sha256 };
  } catch (error) {
    if (destination) await rm(destination, { recursive: true, force: true });
    throw error;
  } finally { await rm(stage, { recursive: true, force: true }); }
}

export async function runLedgerDrill({ baseline, now = Date.now, copyToTarget, receiptKeyPath } = {}) {
  // Lazy import avoids a top-level cycle with the read-only watcher consuming this module.
  const { validateBaseline } = await import('../df-sec-watch.mjs');
  let checked;
  try { checked = validateBaseline(baseline); } catch { fail('ledger_backup_baseline_invalid'); }
  const entries = checked.sqlite.filter(entry => entry.backupDir !== undefined || entry.kind !== undefined);
  const backupDirs = entries.map(entry => entry.backupDir).filter(dir => typeof dir === 'string');
  const results = [];
  if (entries.length) {
    try {
      await validateReceiptKeyPath(backupDirs, receiptKeyPath);
    } catch (error) {
      for (const entry of entries) {
        results.push({ ...(typeof entry?.path === 'string' && entry.path.startsWith('/') && { path: entry.path }),
          ok: false, code: safeCode(error) });
      }
      return results;
    }
  }
  for (const entry of entries) {
    let db;
    try {
      if (entry.kind !== 'decision-ledger') fail('ledger_backup_paths_invalid');
      await validateReceiptKeyPath(backupDirs, receiptKeyPath);
      db = new DatabaseSync(entry.path, { readOnly: true });
      const receipt = await drillLedger(entry, db, { now, ...(copyToTarget && { copyToTarget }) });
      let signed;
      try { signed = await writeSignedReceipt(entry.backupDir, receipt, { receiptKeyPath, backupDirs }); }
      catch (error) {
        if (!(error && typeof error === 'object' && publishedReceiptErrors.has(error))) {
          const artifactDir = dirname(receipt.artifact);
          if (inside(entry.backupDir, artifactDir) && basename(artifactDir).startsWith('snapshot-')) {
            await rm(artifactDir, { recursive: true, force: true });
          }
        }
        throw error;
      }
      results.push({ path: entry.path, ok: true, verifiedAt: signed.verifiedAt, rowCount: signed.rowCount,
        tipHash: signed.tipHash, sha256: signed.sha256 });
    } catch (error) {
      results.push({ ...(typeof entry?.path === 'string' && entry.path.startsWith('/') && { path: entry.path }),
        ok: false, code: safeCode(error) });
    } finally {
      try { db?.close(); } catch { /* already closed */ }
    }
  }
  return results;
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  let json = process.argv.slice(2).includes('--json');
  try {
    const { values: v } = parseArgs({ allowPositionals: false, options: {
      baseline: { type: 'string' }, 'receipt-key': { type: 'string' }, json: { type: 'boolean' }, help: { type: 'boolean' },
    } });
    json = v.json === true;
    if (v.help) console.log('ledger-backup --baseline sec-baseline.json [--receipt-key path] [--json]');
    else {
      if (!v.baseline) fail('ledger_backup_baseline_invalid');
      let baseline;
      try { baseline = JSON.parse(await readFile(v.baseline, 'utf8')); }
      catch { fail('ledger_backup_baseline_invalid'); }
      const entries = await runLedgerDrill({ baseline, receiptKeyPath: v['receipt-key'] });
      const ok = entries.every(row => row.ok);
      const output = json ? JSON.stringify({ schema: 'df-ledger-drill-result.v1', ok, entries }) + '\n'
        : [`ledger-backup: ${ok ? 'ok' : 'failed'} (${entries.filter(row => row.ok).length}/${entries.length})`,
          ...entries.map(row => `${row.ok ? 'ok' : 'failed'} ${row.code ?? row.path}`)].join('\n') + '\n';
      await new Promise((resolve, reject) => process.stdout.write(output, error => error ? reject(error) : resolve()));
      if (!ok) process.exitCode = 1;
    }
  } catch (error) {
    const code = safeCode(error);
    const output = json ? JSON.stringify({ schema: 'df-ledger-drill-result.v1', ok: false,
      entries: [{ ok: false, code }] }) + '\n' : `ledger-backup: failed (${code})\n`;
    await new Promise(resolve => process.stdout.write(output, () => resolve()));
    process.exitCode = 1;
  }
}
