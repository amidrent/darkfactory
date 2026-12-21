// Only explicitly enrolled decision journals. This is not a Board export.
// Authorized restore-drill entrypoint for enrolled decision-ledger backups.
// The read-only ops/df-sec-watch.mjs consumes only the fresh HMAC-authenticated
// receipt written here; it never writes backups or auto-learns baseline pins.
import { createHash, createHmac, randomBytes, timingSafeEqual } from 'node:crypto';
import { constants, createReadStream } from 'node:fs';
import { chmod, copyFile, link, lstat, mkdtemp, open, readFile, realpath, rename, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { DatabaseSync, backup } from 'node:sqlite';
import { parseArgs } from 'node:util';
import { pathToFileURL } from 'node:url';
import { decodeLedgerLine } from '../../board_pipeline/decision-ledger.mjs';
import { inside } from '../../board_pipeline/fs-safe.mjs';

export const LEDGER_RECEIPT_FILE = 'restore-receipt.json';
export const LEDGER_RECEIPT_KEY_FILE = 'receipt.key';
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
    schema: receipt.schema, kind: receipt.kind, verifiedAt: receipt.verifiedAt, integrity: receipt.integrity,
    rowCount: receipt.rowCount, tipHash: receipt.tipHash, artifact: receipt.artifact, sha256: receipt.sha256,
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

async function readReceiptKey(backupDir, errorCode) {
  let handle;
  try {
    handle = await open(join(backupDir, LEDGER_RECEIPT_KEY_FILE), constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
  } catch {
    fail(errorCode);
  }
  try {
    const stat = await handle.stat();
    if (!stat.isFile() || stat.uid !== process.getuid() || (stat.mode & 0o777) !== 0o600 || stat.size < 16 || stat.size > 64) {
      fail(errorCode);
    }
    return await handle.readFile();
  } finally { await handle.close(); }
}

async function writeReceiptKey(backupDir) {
  const path = join(backupDir, LEDGER_RECEIPT_KEY_FILE);
  const temporary = join(backupDir, `.${LEDGER_RECEIPT_KEY_FILE}.${process.pid}.${randomBytes(6).toString('hex')}.tmp`);
  const key = randomBytes(32);
  let handle;
  try {
    handle = await open(temporary, constants.O_WRONLY | constants.O_CREAT | constants.O_EXCL | constants.O_NOFOLLOW, 0o600);
    await handle.writeFile(key);
    await handle.sync();
    await handle.close();
    handle = undefined;
    try {
      await link(temporary, path);
      await sync(backupDir);
    } catch (error) {
      if (error.code === 'EEXIST') return readReceiptKey(backupDir, 'ledger_receipt_key_invalid');
      fail('ledger_receipt_key_invalid');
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

async function writeSignedReceipt(backupDir, receipt) {
  const target = await lstat(backupDir);
  if (!target.isDirectory() || target.uid !== process.getuid() || (target.mode & 0o077) ||
      await realpath(backupDir) !== backupDir) fail('ledger_backup_paths_invalid');
  const key = await writeReceiptKey(backupDir);
  const signed = { ...receipt, auth: { alg: 'hmac-sha256', mac: receiptMac(receipt, key) } };
  const temporary = join(backupDir, `.${LEDGER_RECEIPT_FILE}.${process.pid}.${randomBytes(6).toString('hex')}.tmp`);
  let handle;
  try {
    handle = await open(temporary, constants.O_WRONLY | constants.O_CREAT | constants.O_EXCL | constants.O_NOFOLLOW, 0o600);
    await handle.writeFile(`${JSON.stringify(signed)}\n`);
    await handle.sync();
    await handle.close();
    handle = undefined;
    await rename(temporary, join(backupDir, LEDGER_RECEIPT_FILE));
    await sync(backupDir);
  } catch (error) {
    if (handle) await handle.close();
    await rm(temporary, { force: true });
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

export async function verifyLedgerReceipt(backupDir, { now = Date.now, maxAgeMs = LEDGER_RECEIPT_MAX_AGE_MS } = {}) {
  if (typeof backupDir !== 'string' || !backupDir.startsWith('/') || !Number.isSafeInteger(maxAgeMs) || maxAgeMs <= 0) {
    fail('ledger_backup_paths_invalid');
  }
  let target;
  try { target = await lstat(backupDir); } catch { fail('ledger_backup_paths_invalid'); }
  if (!target.isDirectory() || target.uid !== process.getuid() || (target.mode & 0o077) ||
      await realpath(backupDir) !== backupDir) fail('ledger_backup_paths_invalid');
  let text;
  try {
    ({ text } = await readPrivateFile(join(backupDir, LEDGER_RECEIPT_FILE), 16384, 'ledger_restore_receipt_invalid'));
  } catch (error) {
    if (error.code === 'missing') fail('ledger_restore_receipt_missing');
    throw error;
  }
  let raw;
  try { raw = JSON.parse(text); } catch { fail('ledger_restore_receipt_invalid'); }
  const { schema, kind, integrity, rowCount, tipHash, sha256, artifact, verifiedAt, auth } = raw ?? {};
  if (!raw || typeof raw !== 'object' || Array.isArray(raw) || schema !== RECEIPT_SCHEMA || kind !== 'decision-ledger' ||
      integrity !== 'ok' || !Number.isSafeInteger(rowCount) || rowCount < 0 || typeof sha256 !== 'string' || !hex64.test(sha256) ||
      (rowCount === 0 ? tipHash !== null : typeof tipHash !== 'string' || !hex64.test(tipHash)) ||
      typeof artifact !== 'string' || !artifact.startsWith('/') || typeof verifiedAt !== 'string' ||
      !Number.isFinite(Date.parse(verifiedAt)) || !auth || auth.alg !== 'hmac-sha256' ||
      typeof auth.mac !== 'string' || !hex64.test(auth.mac)) fail('ledger_restore_receipt_invalid');
  const key = await readReceiptKey(backupDir, 'ledger_restore_receipt_unauthenticated');
  const actual = Buffer.from(receiptMac(raw, key), 'hex');
  const expected = Buffer.from(auth.mac, 'hex');
  if (actual.length !== expected.length || !timingSafeEqual(actual, expected)) fail('ledger_restore_receipt_unauthenticated');
  const observedAt = (typeof now === 'function' ? now : () => now)();
  const verifiedMs = Date.parse(verifiedAt);
  const age = observedAt - verifiedMs;
  if (!Number.isFinite(age) || age < 0) fail('ledger_restore_receipt_invalid');
  if (age > maxAgeMs) fail('ledger_restore_receipt_stale');
  await verifyArtifact(backupDir, artifact, sha256);
  return { schema, kind, verifiedAt, integrity, rowCount, tipHash, artifact, sha256 };
}

export async function drillLedger(entry, db, { copyToTarget = exclusiveCopy, now = Date.now } = {}) {
  const { path, backupDir } = entry;
  let target, source;
  try {
    target = await lstat(backupDir);
    source = await lstat(path);
  } catch { fail('ledger_backup_paths_invalid'); }
  if (entry.kind !== 'decision-ledger' || await realpath(path) !== path || !source.isFile() || source.dev === target.dev ||
      await realpath(backupDir) !== backupDir || !target.isDirectory() || target.uid !== process.getuid() ||
      (target.mode & 0o077) || inside(dirname(path), backupDir) || inside(backupDir, dirname(path))) {
    fail('ledger_backup_paths_invalid');
  }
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
    return { schema: RECEIPT_SCHEMA, kind: entry.kind, verifiedAt: new Date(now()).toISOString(),
      integrity: 'ok', ...expected, artifact, sha256 };
  } catch (error) {
    if (destination) await rm(destination, { recursive: true, force: true });
    throw error;
  } finally { await rm(stage, { recursive: true, force: true }); }
}

export async function runLedgerDrill({ baseline, now = Date.now, copyToTarget } = {}) {
  if (!baseline || typeof baseline !== 'object' || Array.isArray(baseline) ||
      baseline.schema !== 'df-sec-baseline.v1' || !Array.isArray(baseline.sqlite)) {
    fail('ledger_backup_baseline_invalid');
  }
  const entries = [];
  for (const entry of baseline.sqlite) {
    if (entry && typeof entry === 'object' && !Array.isArray(entry) &&
        entry.backupDir === undefined && entry.kind === undefined) continue;
    entries.push(entry);
  }
  const results = [];
  for (const entry of entries) {
    let db;
    try {
      if (!entry || typeof entry !== 'object' || Array.isArray(entry) || entry.kind !== 'decision-ledger' ||
          typeof entry.path !== 'string' || !entry.path.startsWith('/') ||
          typeof entry.backupDir !== 'string' || !entry.backupDir.startsWith('/')) {
        fail('ledger_backup_paths_invalid');
      }
      db = new DatabaseSync(entry.path, { readOnly: true });
      const receipt = await drillLedger(entry, db, { now, ...(copyToTarget && { copyToTarget }) });
      const signed = await writeSignedReceipt(entry.backupDir, receipt);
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
  let json = false;
  try {
    const { values: v } = parseArgs({ allowPositionals: false, options: {
      baseline: { type: 'string' }, json: { type: 'boolean' }, help: { type: 'boolean' },
    } });
    json = v.json === true;
    if (v.help) console.log('ledger-backup --baseline sec-baseline.json [--json]');
    else {
      if (!v.baseline) fail('ledger_backup_baseline_invalid');
      let baseline;
      try { baseline = JSON.parse(await readFile(v.baseline, 'utf8')); }
      catch { fail('ledger_backup_baseline_invalid'); }
      const entries = await runLedgerDrill({ baseline });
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
