import test from 'node:test';
import assert from 'node:assert/strict';
import { createHash, createHmac } from 'node:crypto';
import { chmod, copyFile, mkdir, mkdtemp, open, readFile, readdir, rm, stat, symlink, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { execFileSync, spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { DatabaseSync } from 'node:sqlite';
import { appendLedgerRecord } from '../board_pipeline/decision-ledger.mjs';
import { canonicalAddress, compareSecurityState, isExposedAddress, isLoopbackAddress,
  isTailscaleAddress, parseProcNet, runSecurityWatch, validateBaseline } from './df-sec-watch.mjs';
import { LEDGER_RECEIPT_FILE, LEDGER_RECEIPT_KEY_FILE, LEDGER_RECEIPT_MAX_AGE_MS,
  runLedgerDrill } from './local/ledger-backup.mjs';

const cli = fileURLToPath(new URL('./df-sec-watch.mjs', import.meta.url));
const sha256 = value => createHash('sha256').update(value).digest('hex');
const receiptPayload = r => JSON.stringify({ schema: r.schema, kind: r.kind, sourcePath: r.sourcePath,
  verifiedAt: r.verifiedAt, integrity: r.integrity, rowCount: r.rowCount, tipHash: r.tipHash,
  artifact: r.artifact, sha256: r.sha256 });
const signReceipt = async (receipt, keyPath) => ({ ...receipt,
  auth: { alg: 'hmac-sha256', mac: createHmac('sha256', await readFile(keyPath)).update(receiptPayload(receipt)).digest('hex') } });
const emptyBaseline = () => ({ schema: 'df-sec-baseline.v1', network: { publicListeners: [] }, ssh: { directories: [], files: [] },
  secrets: [], gitCanon: [], sqlite: [] });
async function fixture(t) {
  const root = await mkdtemp(join(tmpdir(), 'df-sec-watch-'));
  t.after(() => rm(root, { recursive: true, force: true }));
  return root;
}
const tcpHeader = '  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n';

test('proc parsing canonicalizes IPv4 and IPv6 and exposure excludes only loopback or Tailscale', () => {
  assert.equal(canonicalAddress('0:0:0:0:0:0:0:1'), '::1');
  assert.equal(canonicalAddress('fd7a:115c:a1e0:0:0:0:0:1'), 'fd7a:115c:a1e0::1');
  const parsed = parseProcNet({
    tcp4: tcpHeader + [
      '0: 0100007F:1F90 00000000:0000 0A',
      '1: 00000000:0016 00000000:0000 0A',
      '2: 8D40A8C0:0465 00000000:0000 0A',
      '3: 00000000:2328 00000000:0000 01',
    ].join('\n'),
    tcp6: tcpHeader + [
      '0: 00000000000000000000000001000000:1F90 00000000000000000000000000000000:0000 0A',
      '1: 00000000000000000000000000000000:1F91 00000000000000000000000000000000:0000 0A',
    ].join('\n'),
    udp4: tcpHeader + '0: 00000000:0035 00000000:0000 07\n1: 00000000:82F0 08080808:0035 07',
    udp6: '',
  });
  assert.deepEqual(parsed, [
    { protocol: 'tcp4', address: '0.0.0.0', port: 22 },
    { protocol: 'tcp4', address: '127.0.0.1', port: 8080 },
    { protocol: 'tcp4', address: '192.168.64.141', port: 1125 },
    { protocol: 'tcp6', address: '::1', port: 8080 },
    { protocol: 'tcp6', address: '::', port: 8081 },
    { protocol: 'udp4', address: '0.0.0.0', port: 53 },
  ]);
  const publicRows = parsed.filter(row => isExposedAddress(row.address));
  assert.deepEqual(publicRows.map(row => [row.protocol, row.address, row.port]), [
    ['tcp4', '0.0.0.0', 22], ['tcp4', '192.168.64.141', 1125], ['tcp6', '::', 8081], ['udp4', '0.0.0.0', 53],
  ]);
  assert.equal(isLoopbackAddress('127.255.0.1'), true);
  assert.equal(isLoopbackAddress('::ffff:7f00:1'), true);
  assert.equal(isTailscaleAddress('::ffff:6440:1'), true);
  assert.equal(isTailscaleAddress('100.64.0.1'), true);
  assert.equal(isTailscaleAddress('100.127.255.254'), true);
  assert.equal(isTailscaleAddress('100.63.255.255'), false);
  assert.equal(isTailscaleAddress('fd7a:115c:a1e0::1'), true);
  assert.equal(isExposedAddress('100.128.0.1'), true);
  const tailscale = parseProcNet({ tcp6: 'h\n0: 5C117AFD0000E0A1000000006AC52F55:494D 00000000000000000000000000000000:0000 0A' })[0];
  assert.deepEqual(tailscale, { protocol: 'tcp6', address: 'fd7a:115c:a1e0::552f:c56a', port: 18765 });
  assert.equal(isTailscaleAddress(tailscale.address), true);
});

test('enrolled host checks diff sudo policy, scoped timers, service modes and listener owners', async t => {
  const root = await fixture(t), directory = join(root, 'sudoers.d'), file = join(root, 'sudoers');
  await mkdir(directory);
  const policy = '# NOPASSWD: ignored comment\nroot ALL=(ALL) ALL\n';
  await writeFile(file, policy, { mode: 0o440 });
  const script = join(root, 'worker'), proc = join(root, 'proc');
  await writeFile(script, '', { mode: 0o555 });
  await mkdir(join(proc, '42/fd'), { recursive: true });
  await symlink('/opt/tunnel', join(proc, '42/exe'));
  await symlink('socket:[123]', join(proc, '42/fd/7'));
  const userTimers = ['normal.timer'];
  const baseline = { ...emptyBaseline(), deepHost: {
    sudoers: { file, directory, files: [{ path: file, sha256: sha256(policy) }] },
    timers: { user: ['normal.timer'], system: [] },
    servicePaths: [script], agentUids: [], agentGids: [], listeningBinaries: ['/opt/tunnel'],
  } };
  const collectOptions = { procRoot: proc, procNet: { tcp4: tcpHeader + '0: 0100007F:1F90 00000000:0000 0A 0:0 00:0 0 1000 0 123' },
    listTimers: async scope => scope === 'user' ? userTimers : [] };
  const run = () => runSecurityWatch({ baseline, collectOptions, dryRun: true });
  assert.equal((await run()).ok, true);
  baseline.deepHost.agentUids = [process.getuid()];
  assert.deepEqual((await run()).alerts.map(a => [a.type, a.path]), [['service_path_writable', script]]);
  await writeFile(join(directory, 'new-rule'), 'user ALL=(root) NOPASSWD: /private/cmd\n');
  await chmod(join(directory, 'new-rule'), 0o666);
  await chmod(script, 0o755);
  userTimers.push('rogue.timer');
  baseline.deepHost.listeningBinaries = [];
  const report = await run();
  assert.deepEqual(report.alerts.map(x => x.type), ['listening_binary_unexpected', 'service_path_writable',
    'sudoers_nopasswd_unexpected', 'sudoers_unexpected', 'sudoers_writable', 'timer_unexpected']);
  assert.ok(!JSON.stringify(report).includes('/private/cmd'));
  assert.deepEqual(await run(), report);
  await rm(join(proc, '42/fd/7'));
  assert.ok((await run()).alerts.some(row => row.type === 'collector_error'));
  const bin = join(root, 'active-bin');
  await mkdir(bin);
  await writeFile(join(bin, 'runner'), '', { mode: 0o755 });
  await writeFile(join(bin, 'not-executable'), '', { mode: 0o644 });
  baseline.deepHost.servicePaths = [bin, join(root, 'missing-service')];
  await symlink(file, join(directory, 'unsafe-link'));
  const partial = await run();
  assert.ok(partial.alerts.some(a => a.type === 'sudoers_unsafe_type'));
  assert.ok(partial.alerts.some(a => a.type === 'sudoers_nopasswd_unexpected'));
  assert.deepEqual(partial.alerts.filter(a => a.type === 'service_path_writable').map(a => a.path), [bin, join(bin, 'runner')]);
  assert.ok(partial.alerts.some(a => a.type === 'service_path_check_failed'));
  assert.throws(() => validateBaseline({ ...baseline, deepHost: null }), /sec_watch_invalid/);
  assert.throws(() => validateBaseline({ ...baseline, deepHost: { ...baseline.deepHost, agentUids: [-1] } }), /agentUids/);
});

test('an enrolled executable directory is checked independently of child mode bits', async t => {
  const root = await fixture(t), bin = join(root, 'bin'), directory = join(root, 'sudoers.d'), file = join(root, 'sudoers');
  await mkdir(bin);
  await mkdir(directory);
  await writeFile(file, '', { mode: 0o440 });
  await writeFile(join(bin, 'runner'), '', { mode: 0o555 });
  const deepHost = { sudoers: { file, directory, files: [{ path: file, sha256: sha256('') }] },
    timers: { user: [], system: [] }, agentUids: [], agentGids: [], servicePaths: [bin], listeningBinaries: [] };
  const run = async () => (await runSecurityWatch({ baseline: { ...emptyBaseline(), deepHost },
    collectOptions: { procNet: {}, listTimers: async () => [] } })).alerts.map(a => [a.type, a.path]);
  const exposed = [['service_path_writable', bin]];
  await chmod(bin, 0o755);
  assert.deepEqual(await run(), []);
  await chmod(bin, 0o777);
  assert.deepEqual(await run(), exposed);
  await chmod(bin, 0o775);
  assert.deepEqual(await run(), []);
  deepHost.agentGids = [process.getgid()];
  assert.deepEqual(await run(), exposed);
  await chmod(bin, 0o755);
  assert.deepEqual(await run(), []);
});

test('NOPASSWD enrollment binds command scope, not merely tag presence', async t => {
  const root = await fixture(t), file = join(root, 'sudoers'), directory = join(root, 'sudoers.d'), rule = join(directory, 'agent');
  await mkdir(directory);
  const initial = 'runner ALL=(root) NOPASSWD: /usr/bin/true\n';
  await writeFile(file, '', { mode: 0o440 });
  await writeFile(rule, initial, { mode: 0o440 });
  const deepHost = { sudoers: { file, directory, files: [{ path: file, sha256: sha256('') }, { path: rule, sha256: sha256(initial) }] },
    timers: { user: [], system: [] }, agentUids: [], agentGids: [], servicePaths: [], listeningBinaries: [] };
  const run = () => runSecurityWatch({ baseline: { ...emptyBaseline(), deepHost }, collectOptions: { procNet: {}, listTimers: async () => [] } });
  assert.ok((await run()).ok);
  await chmod(rule, 0o644);
  await writeFile(rule, initial.replace('/usr/bin/true', 'ALL'));
  await chmod(rule, 0o440);
  assert.deepEqual((await run()).alerts.map(a => a.type), ['sudoers_hash_drift', 'sudoers_nopasswd_unexpected']);
});

test('user timer invokes only the read-only watch and has no installation side effects', async () => {
  const unit = await readFile(new URL('./local/df-sec-watch.service.in', import.meta.url), 'utf8');
  const timer = await readFile(new URL('./local/df-sec-watch.timer.in', import.meta.url), 'utf8');
  assert.match(unit, /^NoNewPrivileges=true$/m);
  assert.match(unit, /^ProtectSystem=strict$/m);
  assert.deepEqual(unit.match(/^Exec.*$/gm), ['ExecStart="@NODE@" "@REPO@/ops/df-sec-watch.mjs" --baseline "@BASELINE@" --dry-run --json']);
  const comments = unit.split('\n').filter(line => line.startsWith('#')).map(line => line.replace(/^#\s?/, '')).join(' ');
  assert.match(comments, /known_hosts drift out of band/i);
  assert.match(comments, /approved hash pins/i);
  assert.match(comments, /never auto-baseline/i);
  assert.equal(unit.includes('df-sec-baseline.v1'), true);
  assert.match(comments, /ledger-drill\.key/i);
  assert.match(comments, /outside backupDir/i);
  assert.match(timer, /^Unit=df-sec-watch.service$/m);
  assert.match(timer, /^OnCalendar=hourly$/m);
  assert.match(timer, /^Persistent=false$/m);
  assert.match(timer, /^WantedBy=timers.target$/m);
});

test('authorized ledger drill is separated from the read-only watch by its own timer unit', async () => {
  const service = await readFile(new URL('./local/ledger-drill.service.in', import.meta.url), 'utf8');
  const timer = await readFile(new URL('./local/ledger-drill.timer.in', import.meta.url), 'utf8');
  assert.deepEqual(service.match(/^Exec.*$/gm), ['ExecStart="@NODE@" "@REPO@/ops/local/ledger-backup.mjs" --baseline "@BASELINE@" --json']);
  assert.match(service, /^NoNewPrivileges=true$/m);
  assert.match(service, /^ProtectSystem=strict$/m);
  assert.match(service, /^PrivateTmp=true$/m);
  assert.doesNotMatch(service, /@REPO@\/ops\/df-sec-watch\.mjs/);
  const serviceComments = service.split('\n').filter(line => line.startsWith('#')).map(line => line.replace(/^#\s?/, '')).join(' ');
  assert.match(serviceComments, /ledger-drill\.key/i);
  assert.match(serviceComments, /outside backupDir/i);
  assert.match(timer, /^Unit=ledger-drill.service$/m);
  assert.match(timer, /^OnCalendar=/m);
  assert.match(timer, /^Persistent=true$/m);
  assert.match(timer, /^WantedBy=timers.target$/m);
});

test('empty minimal baseline is a valid deterministic no-drift watch', async () => {
  const procNet = { tcp4: '', tcp6: '', udp4: '', udp6: '' };
  const report = await runSecurityWatch({ baseline: emptyBaseline(), collectOptions: { procNet } });
  assert.equal(report.ok, true);
  assert.equal('boardBackup' in report, false);
  assert.deepEqual(report.checked, { publicListeners: 0, sshFiles: 0, secrets: 0, gitCanon: 0, sqlite: 0 });
  assert.deepEqual(await runSecurityWatch({ baseline: emptyBaseline(), collectOptions: { procNet } }), report);
});

test('baseline validation is fail-closed for duplicates, weak secret modes, ports, and malformed hashes', () => {
  assert.deepEqual(validateBaseline(emptyBaseline()), emptyBaseline());
  const secret = { path: '/tmp/secret', sha256: sha256('x'), mode: '0600' };
  for (const [change, pattern] of [
    [{ network: { publicListeners: [{ protocol: 'tcp4', address: '0.0.0.0', port: 0 }] } }, /port/],
    [{ network: { publicListeners: [{ protocol: 'tcp4', address: '0.0.0.0', port: 65536 }] } }, /port/],
    [{ network: { publicListeners: [{ protocol: 'tcp4', address: '127.0.0.1', port: 22 }] } }, /outside loopback/],
    [{ network: { publicListeners: [{ protocol: 'tcp4', address: '100.64.0.1', port: 22 }] } }, /outside loopback/],
    [{ secrets: [{ ...secret, mode: '0640' }] }, /0600/],
    [{ secrets: [{ ...secret, sha256: 'abc' }] }, /sha-256/i],
    [{ secrets: [secret, secret] }, /duplicate/],
    [{ gitCanon: [{ name: 'CanonDelivery', path: '/tmp/repo', ref: 'HEAD', commit: 'z'.repeat(40) }] }, /commit/],
  ]) {
    const input = { ...emptyBaseline(), ...change };
    assert.throws(() => validateBaseline(input), pattern);
  }
  const once = validateBaseline({ ...emptyBaseline(), secrets: [secret] });
  assert.equal(once.secrets[0].mode, 0o600);
  assert.deepEqual(validateBaseline(once), once);
  for (const key of ['network', 'ssh', 'secrets', 'gitCanon', 'sqlite']) {
    const input = emptyBaseline();
    delete input[key];
    assert.throws(() => validateBaseline(input), new RegExp(key.replace(/[A-Z]/g, c => c.toLowerCase()), 'i'));
  }
  for (const ref of ['-evil', 'refs/heads/../main', 'refs/heads/main.lock..x', 'refs heads/main']) {
    assert.throws(() => validateBaseline({ ...emptyBaseline(), gitCanon: [{ name: 'CanonDelivery', path: '/tmp/repo', ref, commit: 'a'.repeat(40) }] }), /safe Git ref/);
  }
  assert.throws(() => validateBaseline({ ...emptyBaseline(), sqlite: [{ path: '/tmp/a.db' }, { path: '/tmp/a.db' }] }), /duplicate/);
  assert.throws(() => validateBaseline({ ...emptyBaseline(), ssh: { directories: [], files: [
    { path: '/tmp/id_ed25519', sha256: sha256('key'), mode: '0640' },
  ] } }), /private key.*0600/);
});

test('secret and SSH hashes drift without exposing values, exact 0600 is enforced, and repeated runs are identical', async t => {
  const root = await fixture(t);
  const sshDir = join(root, '.ssh');
  await mkdir(sshDir);
  const secretPath = join(root, '.env');
  const secretValue = 'TOKEN=super-secret-value';
  const configPath = join(sshDir, 'config');
  const privateKeyPath = join(sshDir, 'id_ed25519');
  const privateKeyValue = 'private-key-fixture';
  await writeFile(secretPath, secretValue, { mode: 0o600 });
  await writeFile(configPath, 'Host example\n', { mode: 0o600 });
  await writeFile(privateKeyPath, privateKeyValue, { mode: 0o600 });
  const baseline = { ...emptyBaseline(),
    ssh: { directories: [{ path: sshDir }], files: [
      { path: configPath, sha256: sha256('Host example\n'), mode: '0600' },
      { path: privateKeyPath, sha256: sha256(privateKeyValue) },
    ] },
    secrets: [{ path: secretPath, sha256: sha256(secretValue), mode: '0600' }] };
  const options = { collectOptions: { procNet: { tcp4: tcpHeader, tcp6: '', udp4: '', udp6: '' } } };
  const clean = await runSecurityWatch({ baseline, ...options });
  assert.equal(clean.ok, true);
  assert.deepEqual(await runSecurityWatch({ baseline, ...options }), clean);
  const serialized = JSON.stringify(clean);
  assert.equal(serialized.includes(secretValue), false);
  assert.equal(serialized.includes('super-secret-value'), false);

  await writeFile(secretPath, 'TOKEN=changed-secret', { mode: 0o600 });
  await chmod(configPath, 0o644);
  await chmod(privateKeyPath, 0o640);
  await writeFile(join(sshDir, 'id_ed25519.pub'), 'ssh-ed25519 unexpected\n');
  const drift = await runSecurityWatch({ baseline, ...options });
  assert.deepEqual(drift.alerts.map(row => row.type).sort(), ['secret_hash_drift', 'ssh_file_mode_drift', 'ssh_file_mode_drift', 'ssh_file_unexpected'].sort());
  assert.deepEqual(drift.alerts.filter(row => row.type === 'ssh_file_mode_drift').map(row => row.path).sort(), [configPath, privateKeyPath].sort());
  assert.equal(drift.observed.sshFiles.find(row => row.unexpected).sha256, undefined);
  assert.equal(JSON.stringify(drift).includes('changed-secret'), false);
});

test('a symlinked SSH inventory directory fails closed instead of scanning outside the canon', async t => {
  const root = await fixture(t);
  const real = join(root, 'real-ssh');
  const link = join(root, 'ssh-link');
  await mkdir(real);
  await symlink(real, link);
  const baseline = { ...emptyBaseline(), ssh: { directories: [{ path: link }], files: [] } };
  const report = await runSecurityWatch({ baseline, collectOptions: { procNet: { tcp4: '', tcp6: '', udp4: '', udp6: '' } } });
  assert.deepEqual(report.alerts.map(row => row.type), ['ssh_file_check_failed']);
  assert.match(report.alerts[0].error, /unsafe_directory_type/);
});

test('missing optional files are quiet while required missing files and symlinked secrets fail closed', async t => {
  const root = await fixture(t);
  const required = join(root, 'required.env');
  const optional = join(root, 'optional.token');
  const link = join(root, 'linked.env');
  const target = join(root, 'target.env');
  await writeFile(target, 'secret', { mode: 0o600 });
  await symlink(target, link);
  const baseline = { ...emptyBaseline(), secrets: [
    { path: required, sha256: sha256('missing'), mode: '0600' },
    { path: optional, sha256: sha256('missing'), mode: '0600', required: false },
    { path: link, sha256: sha256('secret'), mode: '0600' },
  ] };
  const report = await runSecurityWatch({ baseline, collectOptions: { procNet: { tcp4: '', tcp6: '', udp4: '', udp6: '' } } });
  assert.deepEqual(report.alerts.map(row => [row.type, row.path]), [
    ['secret_missing', required],
    ['secret_unsafe_type', link],
  ]);
});

test('network comparison reports unexpected and missing public listeners with boundary port preserved', () => {
  const baseline = { ...emptyBaseline(), network: { publicListeners: [
    { protocol: 'tcp4', address: '0.0.0.0', port: 22 },
    { protocol: 'udp6', address: '::', port: 65535 },
  ] } };
  const observed = { publicListeners: [
    { protocol: 'tcp4', address: '0.0.0.0', port: 22 },
    { protocol: 'tcp4', address: '192.0.2.10', port: 1 },
  ], sshFiles: [], secrets: [], gitCanon: [], sqlite: [], errors: [] };
  assert.deepEqual(compareSecurityState(baseline, observed), [
    { type: 'public_port_missing', severity: 'medium', expected: { protocol: 'udp6', address: '::', port: 65535 },
      message: 'baseline public listener is no longer present' },
    { type: 'public_port_unexpected', severity: 'high', observed: { protocol: 'tcp4', address: '192.0.2.10', port: 1 },
      message: 'listener is reachable outside loopback and Tailscale but absent from the baseline' },
  ]);
});

test('git canon commit, tree, and dirty worktree drift are typed and command arguments are exact', async () => {
  const commit = 'a'.repeat(40);
  const tree = 'b'.repeat(40);
  const calls = [];
  const baseline = { ...emptyBaseline(), gitCanon: [{ name: 'CanonDelivery', path: '/repo', ref: 'refs/heads/main', commit, tree, clean: true }] };
  const gitExec = async args => {
    calls.push(args);
    const command = args.at(-2) === '--verify' ? args.at(-1) : '';
    if (command.endsWith('^{commit}')) return `${'c'.repeat(40)}\n`;
    if (command.endsWith('^{tree}')) return `${tree}\n`;
    if (args.includes('status')) {
      assert.equal(args[2], '--no-optional-locks');
      return ' M ops/changed.mjs\n';
    }
    throw new Error(`unexpected git args ${args}`);
  };
  const report = await runSecurityWatch({ baseline, collectOptions: { procNet: { tcp4: '', tcp6: '', udp4: '', udp6: '' }, gitExec } });
  assert.deepEqual(calls.map(args => args.slice(0, 2)), [['-C', '/repo'], ['-C', '/repo'], ['-C', '/repo']]);
  assert.deepEqual(report.alerts.map(row => row.type), ['git_canon_commit_drift', 'git_canon_worktree_dirty']);
  const commitAlert = report.alerts.find(row => row.type === 'git_canon_commit_drift');
  assert.deepEqual(commitAlert.expected, { commit });
  assert.deepEqual(commitAlert.observed, { commit: 'c'.repeat(40) });

  const failing = await runSecurityWatch({ baseline, collectOptions: { procNet: { tcp4: '', tcp6: '', udp4: '', udp6: '' },
    gitExec: async () => { throw new Error('repository vanished'); } } });
  assert.deepEqual(failing.alerts.map(row => row.type), ['git_canon_check_failed']);
});

test('sqlite integrity uses PRAGMA integrity_check and reports invalid databases without stopping other checks', async t => {
  const root = await fixture(t);
  const dbPath = join(root, 'state.db');
  const db = new DatabaseSync(dbPath);
  db.exec('CREATE TABLE rows(value TEXT)');
  db.close();
  const badPath = join(root, 'bad.db');
  await writeFile(badPath, 'not a sqlite database');
  const baseline = { ...emptyBaseline(), sqlite: [{ path: dbPath }, { path: badPath }] };
  const procNet = { tcp4: '', tcp6: '', udp4: '', udp6: '' };
  const report = await runSecurityWatch({ baseline, collectOptions: { procNet } });
  assert.deepEqual(report.alerts.map(row => [row.type, row.path]), [['sqlite_integrity_check_failed', badPath]]);
  assert.equal(report.observed.sqlite.find(row => row.path === dbPath).integrity, 'ok');
  const goodOnly = await runSecurityWatch({ baseline: { ...emptyBaseline(), sqlite: [{ path: dbPath }] }, collectOptions: { procNet } });
  assert.equal(goodOnly.ok, true);
  assert.deepEqual(await runSecurityWatch({ baseline: { ...emptyBaseline(), sqlite: [{ path: dbPath }] }, collectOptions: { procNet } }), goodOnly);
});

test('CLI emits deterministic JSON, both dry-run and normal drift exit two, and input is unchanged', async t => {
  const root = await fixture(t);
  const secret = join(root, '.env');
  const value = 'TOKEN=cli-secret';
  await writeFile(secret, value, { mode: 0o640 });
  const baselinePath = join(root, 'sec-baseline.json');
  const baseline = { ...emptyBaseline(), secrets: [{ path: secret, sha256: sha256(value), mode: '0600' }] };
  await writeFile(baselinePath, JSON.stringify(baseline));
  const procNetDir = join(root, 'proc', 'net');
  await mkdir(procNetDir, { recursive: true });
  for (const name of ['tcp', 'tcp6', 'udp', 'udp6']) await writeFile(join(procNetDir, name), '');
  const before = await readFile(baselinePath);
  const common = [cli, '--baseline', baselinePath, '--proc-root', join(root, 'proc'), '--json'];
  const dry = spawnSync(process.execPath, [...common, '--dry-run'], { encoding: 'utf8' });
  assert.equal(dry.status, 2, dry.stderr);
  const report = JSON.parse(dry.stdout);
  assert.equal(report.dryRun, true);
  assert.deepEqual(report.alerts.map(row => row.type), ['secret_permissions_drift']);
  assert.equal(dry.stdout.includes('cli-secret'), false);
  assert.equal(dry.stderr.includes('cli-secret'), false);

  const normal = spawnSync(process.execPath, common, { encoding: 'utf8' });
  assert.equal(normal.status, 2);
  assert.deepEqual(JSON.parse(normal.stdout).alerts, report.alerts);
  assert.equal(spawnSync(process.execPath, [cli, '--baseline', baselinePath, '--proc-root', join(root, 'proc'), '--dry-run'], { encoding: 'utf8' }).stdout.trim(),
    'df-sec-watch: drift (1 alert) [dry-run]\nhigh secret_permissions_drift ' + secret);
  await chmod(secret, 0o600);
  const clean = spawnSync(process.execPath, common, { encoding: 'utf8' });
  assert.equal(clean.status, 0, clean.stderr);
  assert.equal(JSON.parse(clean.stdout).ok, true);
  assert.deepEqual(await readFile(baselinePath), before);
  const full = await open('/dev/full', 'w');
  try {
    assert.notEqual(spawnSync(process.execPath, common, { stdio: ['ignore', full.fd, 'pipe'] }).status, 0);
  } finally { await full.close(); }
});

test('enrolled ledger: read-only watch requires a fresh authenticated matching drill receipt', async t => {
  const root = await fixture(t);
  const live = join(root, 'live'), target = await mkdtemp('/dev/shm/df-backup-');
  t.after(() => rm(target, { recursive: true, force: true }));
  await mkdir(live, { mode: 0o700 });
  const keyPath = join(root, LEDGER_RECEIPT_KEY_FILE);
  const path = join(live, 'decisions.db');
  const writer = new DatabaseSync(path);
  t.after(() => writer.close());
  writer.exec('PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; CREATE TABLE ledger_records(line TEXT NOT NULL)');
  const append = n => appendLedgerRecord({ n, value: 'private fixture' }, (line, row) => {
    writer.prepare('INSERT INTO ledger_records VALUES (?)').run(line); return row.sha256;
  });
  const baseline = { ...emptyBaseline(), sqlite: [{ path, backupDir: target, kind: 'decision-ledger' }] };
  let clock = Date.now();
  const now = () => clock;
  const run = (opts = {}, dryRun = false) => runSecurityWatch({ baseline, dryRun,
    collectOptions: { procNet: {}, now, receiptKeyPath: keyPath, ...opts } });
  const drill = (opts = {}) => runLedgerDrill({ baseline, now, receiptKeyPath: keyPath, ...opts });

  const missing = await run();
  assert.equal(missing.ok, false);
  assert.equal(missing.observed.sqlite[0].restoreError, 'ledger_restore_receipt_missing');
  assert.deepEqual(missing.alerts.map(row => [row.type, row.path]), [['sqlite_restore_failed', path]]);
  const missingDry = await run({}, true);
  assert.equal(missingDry.ok, false);
  assert.equal(missingDry.observed.sqlite[0].restoreError, 'ledger_restore_receipt_missing');
  assert.deepEqual(await readdir(target), []);

  const emptyDrill = await drill();
  assert.deepEqual(emptyDrill.map(row => [row.ok, row.rowCount, row.tipHash]), [[true, 0, null]]);
  const receiptPath = join(target, LEDGER_RECEIPT_FILE);
  const emptyReceipt = JSON.parse(await readFile(receiptPath, 'utf8'));
  assert.equal(emptyReceipt.schema, 'df-ledger-restore.v1');
  assert.equal(emptyReceipt.kind, 'decision-ledger');
  assert.equal(emptyReceipt.sourcePath, path);
  assert.equal(emptyReceipt.integrity, 'ok');
  assert.equal(emptyReceipt.auth.alg, 'hmac-sha256');
  assert.match(emptyReceipt.auth.mac, /^[0-9a-f]{64}$/);
  assert.equal((await stat(receiptPath)).mode & 0o777, 0o600);
  assert.equal((await stat(keyPath)).mode & 0o777, 0o600);

  const first = await run();
  assert.equal(first.ok, true);
  assert.equal('boardBackup' in first, false);
  const firstReceipt = first.observed.sqlite[0].restore;
  assert.equal(firstReceipt.sourcePath, path);
  assert.equal(firstReceipt.rowCount, 0);
  assert.equal(firstReceipt.tipHash, null);
  assert.ok(firstReceipt.artifact.startsWith(target + '/'));
  assert.equal(firstReceipt.sha256, sha256(await readFile(firstReceipt.artifact)));
  assert.ok(!JSON.stringify(first).includes('private fixture'));
  const firstDry = await run({}, true);
  assert.equal(firstDry.ok, true);
  assert.equal(firstDry.dryRun, true);
  assert.deepEqual(firstDry.observed.sqlite[0].restore, firstReceipt);
  const afterFirstDrill = await readdir(target);
  assert.deepEqual((await run({}, true)).observed.sqlite[0].restore, firstReceipt);
  assert.deepEqual(await readdir(target), afterFirstDrill);
  assert.deepEqual(await run(), first);

  const tip1 = append(1);
  const staleAnchor = await run();
  assert.equal(staleAnchor.ok, false);
  assert.equal(staleAnchor.observed.sqlite[0].restoreError, 'ledger_restore_stale');
  const firstLiveDrill = await drill();
  assert.equal(firstLiveDrill[0].ok, true);
  const second = await run();
  assert.equal(second.ok, true);
  const receipt = second.observed.sqlite[0].restore;
  assert.equal(receipt.tipHash, tip1);
  assert.equal(receipt.rowCount, 1);
  assert.equal(receipt.sha256, sha256(await readFile(receipt.artifact)));

  const artifactBytes = await readFile(receipt.artifact);
  const corrupt = Buffer.from(artifactBytes);
  corrupt[corrupt.length - 1] ^= 0xff;
  await writeFile(receipt.artifact, corrupt, { mode: 0o600 });
  const tamperedArtifact = await run();
  assert.equal(tamperedArtifact.ok, false);
  assert.equal(tamperedArtifact.observed.sqlite[0].restoreError, 'ledger_restore_mismatch');
  await writeFile(receipt.artifact, artifactBytes, { mode: 0o600 });
  assert.equal((await run()).ok, true);

  const goodReceiptText = await readFile(receiptPath, 'utf8');
  const forged = JSON.parse(goodReceiptText);
  forged.rowCount = 2;
  await writeFile(receiptPath, `${JSON.stringify(forged)}\n`, { mode: 0o600 });
  const unauthenticated = await run();
  assert.equal(unauthenticated.ok, false);
  assert.equal(unauthenticated.observed.sqlite[0].restoreError, 'ledger_restore_receipt_unauthenticated');
  await writeFile(receiptPath, goodReceiptText, { mode: 0o600 });
  await chmod(keyPath, 0o644);
  const exposedKey = await run();
  assert.equal(exposedKey.ok, false);
  assert.equal(exposedKey.observed.sqlite[0].restoreError, 'ledger_restore_receipt_unauthenticated');
  await chmod(keyPath, 0o600);
  await rm(keyPath);
  const missingKey = await run();
  assert.equal(missingKey.ok, false);
  assert.equal(missingKey.observed.sqlite[0].restoreError, 'ledger_restore_receipt_unauthenticated');
  assert.equal((await drill())[0].ok, true);
  assert.equal((await run()).ok, true);

  const future = await runSecurityWatch({ baseline, collectOptions: { procNet: {}, now: () => clock - 1000, receiptKeyPath: keyPath } });
  assert.equal(future.ok, false);
  assert.equal(future.observed.sqlite[0].restoreError, 'ledger_restore_receipt_invalid');
  const stale = await runSecurityWatch({ baseline, dryRun: true,
    collectOptions: { procNet: {}, now: () => clock + LEDGER_RECEIPT_MAX_AGE_MS + 1, receiptKeyPath: keyPath } });
  assert.equal(stale.ok, false);
  assert.equal(stale.observed.sqlite[0].restoreError, 'ledger_restore_receipt_stale');

  const receiptBeforeDivergent = await readFile(receiptPath);
  const divergent = await drill({ copyToTarget: async (from, to) => {
    await copyFile(from, to);
    const db = new DatabaseSync(to);
    try { appendLedgerRecord({ n: 99 }, line => db.prepare('UPDATE ledger_records SET line=? WHERE rowid=1').run(line)); }
    finally { db.close(); }
  } });
  assert.equal(divergent[0].ok, false);
  assert.equal(divergent[0].code, 'ledger_restore_mismatch');
  assert.deepEqual(await readFile(receiptPath), receiptBeforeDivergent);
  const advanced = await drill({ copyToTarget: async (from, to) => { await copyFile(from, to); append(2); } });
  assert.equal(advanced[0].ok, false);
  assert.equal(advanced[0].code, 'ledger_restore_stale');
  const behind = await run();
  assert.equal(behind.ok, false);
  assert.equal(behind.observed.sqlite[0].restoreError, 'ledger_restore_stale');
  const corruptCopy = await drill({ copyToTarget: (_, to) => writeFile(to, 'corrupt') });
  assert.equal(corruptCopy[0].ok, false);
  assert.equal((await drill())[0].ok, true);
  assert.equal((await run()).ok, true);

  const sameDisk = join(root, 'same-disk');
  await mkdir(sameDisk, { mode: 0o700 });
  // Place a valid, correctly re-signed receipt and artifact on the same filesystem as the live ledger.
  const liveReceipt = JSON.parse(await readFile(receiptPath, 'utf8'));
  await mkdir(join(sameDisk, 'snapshot-copy'), { mode: 0o700 });
  const copiedArtifact = join(sameDisk, 'snapshot-copy', 'ledger.db');
  await copyFile(liveReceipt.artifact, copiedArtifact);
  await chmod(copiedArtifact, 0o600);
  const copiedReceipt = await signReceipt({ ...liveReceipt, artifact: copiedArtifact,
    sha256: sha256(await readFile(copiedArtifact)) }, keyPath);
  await writeFile(join(sameDisk, LEDGER_RECEIPT_FILE), `${JSON.stringify(copiedReceipt)}\n`, { mode: 0o600 });
  baseline.sqlite[0].backupDir = sameDisk;
  const sameDiskDrill = await drill();
  assert.equal(sameDiskDrill[0].ok, false);
  assert.equal(sameDiskDrill[0].code, 'ledger_backup_paths_invalid');
  const sameDiskWatch = await run();
  assert.equal(sameDiskWatch.ok, false);
  assert.equal(sameDiskWatch.observed.sqlite[0].restoreError, 'ledger_backup_paths_invalid');
  baseline.sqlite[0].backupDir = join(root, 'unmounted');
  assert.equal((await run()).ok, false);
  baseline.sqlite[0].backupDir = target;
  assert.equal((await run()).ok, true);

  writer.exec('CREATE TABLE tokens(secret TEXT)');
  const mixedDrill = await drill();
  assert.equal(mixedDrill[0].ok, false);
  assert.equal(mixedDrill[0].code, 'ledger_backup_schema_invalid');
  const mixedStore = await run({}, true);
  assert.equal(mixedStore.ok, false);
  assert.equal(mixedStore.observed.sqlite[0].restoreError, 'ledger_backup_schema_invalid');
  assert.ok(!JSON.stringify(mixedStore).includes('tokens'));
  assert.equal(writer.prepare('SELECT COUNT(*) AS n FROM ledger_records').get().n, 2);
});

test('clean dry-run oneshot consumes a valid drill receipt and altered private pins stay red', async t => {
  const root = await fixture(t);
  const live = join(root, 'live'), target = await mkdtemp('/dev/shm/df-backup-');
  t.after(() => rm(target, { recursive: true, force: true }));
  await mkdir(live, { mode: 0o700 });
  const dbPath = join(live, 'decisions.db');
  const writer = new DatabaseSync(dbPath);
  t.after(() => writer.close());
  writer.exec('PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; CREATE TABLE ledger_records(line TEXT NOT NULL)');
  appendLedgerRecord({ n: 1 }, (line, row) => {
    writer.prepare('INSERT INTO ledger_records VALUES (?)').run(line); return row.sha256;
  });
  const sshDir = join(root, '.ssh');
  const knownHosts = join(sshDir, 'known_hosts');
  const pinnedHosts = 'worker-a ssh-ed25519 PINNED\n';
  await mkdir(sshDir);
  await writeFile(knownHosts, pinnedHosts, { mode: 0o600 });
  const baseline = { ...emptyBaseline(),
    ssh: { directories: [{ path: sshDir }], files: [{ path: knownHosts, sha256: sha256(pinnedHosts), mode: '0600' }] },
    sqlite: [{ path: dbPath, backupDir: target, kind: 'decision-ledger' }] };
  const keyPath = join(root, LEDGER_RECEIPT_KEY_FILE);
  const baselinePath = join(root, 'sec-baseline.json');
  await writeFile(baselinePath, JSON.stringify(baseline));
  const procRoot = join(root, 'proc'), netDir = join(procRoot, 'net');
  await mkdir(netDir, { recursive: true });
  for (const name of ['tcp', 'tcp6', 'udp', 'udp6']) await writeFile(join(netDir, name), '');
  const watchArgs = [cli, '--baseline', baselinePath, '--proc-root', procRoot, '--receipt-key', keyPath, '--dry-run', '--json'];
  const missing = spawnSync(process.execPath, watchArgs, { encoding: 'utf8' });
  assert.equal(missing.status, 2, missing.stderr);
  assert.equal(JSON.parse(missing.stdout).observed.sqlite[0].restoreError, 'ledger_restore_receipt_missing');

  const drillCli = fileURLToPath(new URL('./local/ledger-backup.mjs', import.meta.url));
  const drilled = spawnSync(process.execPath, [drillCli, '--baseline', baselinePath, '--receipt-key', keyPath, '--json'], { encoding: 'utf8' });
  assert.equal(drilled.status, 0, drilled.stdout + drilled.stderr);
  const drillResult = JSON.parse(drilled.stdout);
  assert.equal(drillResult.ok, true);
  assert.equal(drillResult.entries[0].rowCount, 1);

  const before = await readdir(target), baselineBefore = await readFile(baselinePath);
  const clean = spawnSync(process.execPath, watchArgs, { encoding: 'utf8' });
  assert.equal(clean.status, 0, clean.stdout + clean.stderr);
  const report = JSON.parse(clean.stdout);
  assert.equal(report.ok, true);
  assert.equal(report.dryRun, true);
  assert.deepEqual(report.alerts, []);
  assert.equal('boardBackup' in report, false);
  assert.deepEqual(await readdir(target), before);
  assert.deepEqual(await readFile(baselinePath), baselineBefore);

  await writeFile(knownHosts, 'worker-a ssh-ed25519 CHANGED\n', { mode: 0o600 });
  const drift = spawnSync(process.execPath, watchArgs, { encoding: 'utf8' });
  assert.equal(drift.status, 2, drift.stdout + drift.stderr);
  const driftReport = JSON.parse(drift.stdout);
  assert.equal(driftReport.ok, false);
  assert.deepEqual(driftReport.alerts.map(row => row.type), ['ssh_key_hash_drift']);
  assert.deepEqual(await readFile(baselinePath), baselineBefore);

  const bad = join(root, 'bad.json');
  await writeFile(bad, '{"schema":"wrong"}');
  const invalid = spawnSync(process.execPath, [cli, '--baseline', bad, '--proc-root', procRoot, '--dry-run', '--json'], { encoding: 'utf8' });
  assert.equal(invalid.status, 1);
});

test('heartbeat alone, stale, future, and failed rounds never count as a fresh successful pass', async t => {
  const root = await fixture(t), path = join(root, 'round.json');
  const now = Date.now(), timestamp = new Date(now).toISOString();
  const baseline = { ...emptyBaseline(), dispatcher: { path, maxAgeMs: 1000 } };
  const run = () => runSecurityWatch({ baseline, collectOptions: { procNet: {}, now: () => now } });
  const round = { schema: 'df-dispatch-round.v1', tick: 1, timestamp, checkedSlots: 2, activeSlots: 1, outcome: 'ok' };
  assert.equal((await run()).ok, false);
  for (const invalid of [{ timestamp, heartbeat: true }, { ...round, tick: 0 }, { ...round, outcome: 'degraded' },
    ...[-1001, 1].map(delta => ({ ...round, timestamp: new Date(now + delta).toISOString() }))]) {
    await writeFile(path, JSON.stringify(invalid));
    assert.equal((await run()).ok, false);
  }
  await writeFile(path, JSON.stringify(round));
  assert.equal((await run()).ok, true);
});

test('drifted real git canon remains pinned after repeated CLI audits', async t => {
  const root = await fixture(t), git = (...args) => execFileSync('git', ['-C', root, ...args]).toString().trim();
  git('init', '-q');
  const commit = () => git('-c','user.name=Test','-c','user.email=t@example.org','commit','-qm','fixture','--allow-empty');
  commit();
  const pinned = git('rev-parse', 'HEAD');
  const baseline = { ...emptyBaseline(), gitCanon: [{ name: 'canon', path: root, ref: 'HEAD', commit: pinned }] };
  const file = join(root, 'baseline.json');
  await writeFile(file, JSON.stringify(baseline));
  await mkdir(join(root, 'net'));
  for (const name of ['tcp','udp']) await writeFile(join(root, 'net', name), '');
  commit();
  for (let i = 0; i < 2; i++) {
    const result = spawnSync(process.execPath, [cli, '--baseline', file, '--proc-root', root, '--dry-run', '--json']);
    assert.equal(result.status, 2);
    assert.equal(JSON.parse(result.stdout).alerts[0].type, 'git_canon_commit_drift');
    assert.deepEqual(JSON.parse(await readFile(file)), baseline);
  }
});

test('receipts bind to their enrolled source ledger and duplicate backupDir is rejected', async t => {
  const root = await fixture(t);
  const liveA = join(root, 'live-a'), liveB = join(root, 'live-b');
  await mkdir(liveA, { mode: 0o700 });
  await mkdir(liveB, { mode: 0o700 });
  const pathA = join(liveA, 'decisions.db'), pathB = join(liveB, 'decisions.db');
  for (const path of [pathA, pathB]) {
    const db = new DatabaseSync(path);
    db.exec('PRAGMA journal_mode=WAL; CREATE TABLE ledger_records(line TEXT NOT NULL)');
    db.close();
  }
  const targetA = await mkdtemp('/dev/shm/df-backup-'), targetB = await mkdtemp('/dev/shm/df-backup-');
  t.after(async () => {
    await rm(targetA, { recursive: true, force: true });
    await rm(targetB, { recursive: true, force: true });
  });
  const keyPath = join(root, LEDGER_RECEIPT_KEY_FILE);
  const now = () => Date.now();
  const baseline = { ...emptyBaseline(), sqlite: [
    { path: pathA, backupDir: targetA, kind: 'decision-ledger' },
    { path: pathB, backupDir: targetB, kind: 'decision-ledger' },
  ] };
  const drilled = await runLedgerDrill({ baseline, now, receiptKeyPath: keyPath });
  assert.deepEqual(drilled.map(row => [row.ok, row.rowCount, row.tipHash]), [[true, 0, null], [true, 0, null]]);
  const receiptA = JSON.parse(await readFile(join(targetA, LEDGER_RECEIPT_FILE), 'utf8'));
  const receiptBText = await readFile(join(targetB, LEDGER_RECEIPT_FILE), 'utf8');
  const receiptB = JSON.parse(receiptBText);
  assert.equal(receiptA.sourcePath, pathA);
  assert.equal(receiptB.sourcePath, pathB);

  const clean = await runSecurityWatch({ baseline, dryRun: true,
    collectOptions: { procNet: {}, now, receiptKeyPath: keyPath } });
  assert.equal(clean.ok, true);
  assert.deepEqual(clean.observed.sqlite.map(row => row.restore.sourcePath), [pathA, pathB]);

  // Re-sign A's receipt for B's artifact while keeping A's sourcePath: B must reject the cross-bound receipt.
  const forgedB = await signReceipt({ ...receiptA, artifact: receiptB.artifact, sha256: receiptB.sha256,
    verifiedAt: receiptB.verifiedAt }, keyPath);
  await writeFile(join(targetB, LEDGER_RECEIPT_FILE), `${JSON.stringify(forgedB)}\n`, { mode: 0o600 });
  const bound = await runSecurityWatch({ baseline, dryRun: true,
    collectOptions: { procNet: {}, now, receiptKeyPath: keyPath } });
  assert.equal(bound.ok, false);
  assert.equal(bound.observed.sqlite.find(row => row.path === pathB).restoreError, 'ledger_restore_receipt_invalid');
  await writeFile(join(targetB, LEDGER_RECEIPT_FILE), receiptBText, { mode: 0o600 });
  assert.equal((await runSecurityWatch({ baseline, dryRun: true,
    collectOptions: { procNet: {}, now, receiptKeyPath: keyPath } })).ok, true);

  const duplicate = { ...emptyBaseline(), sqlite: [
    { path: pathA, backupDir: targetA, kind: 'decision-ledger' },
    { path: pathB, backupDir: `${targetA}/`, kind: 'decision-ledger' },
  ] };
  assert.throws(() => validateBaseline(duplicate), /duplicate backupDir/);
  const beforeA = (await readdir(targetA)).sort();
  await assert.rejects(() => runLedgerDrill({ baseline: duplicate, now, receiptKeyPath: keyPath }),
    error => error.code === 'ledger_backup_baseline_invalid');
  assert.deepEqual((await readdir(targetA)).sort(), beforeA);
});

test('standalone drill validates the full baseline before touching backupDir and honors --json on arg errors', async t => {
  const root = await fixture(t);
  const live = join(root, 'live');
  await mkdir(live, { mode: 0o700 });
  const dbPath = join(live, 'decisions.db');
  const db = new DatabaseSync(dbPath);
  db.exec('CREATE TABLE ledger_records(line TEXT NOT NULL)');
  db.close();
  const target = await mkdtemp('/dev/shm/df-backup-');
  t.after(() => rm(target, { recursive: true, force: true }));
  await writeFile(join(target, 'sentinel'), 'keep', { mode: 0o600 });
  const keyPath = join(root, LEDGER_RECEIPT_KEY_FILE);
  const base = { ...emptyBaseline(), sqlite: [{ path: dbPath, backupDir: target, kind: 'decision-ledger' }] };
  const drillCli = fileURLToPath(new URL('./local/ledger-backup.mjs', import.meta.url));
  const invalidCases = [
    { ...base, schema: 'df-sec-baseline.v0' },
    { ...base, secrets: [{ path: dbPath, sha256: sha256('x'), mode: '0600' }] },
    { ...base, secrets: [{ path: join(root, '.env'), sha256: sha256('x'), mode: '0640' }] },
    { ...base, sqlite: [base.sqlite[0], { path: dbPath, backupDir: join(root, 'other'), kind: 'decision-ledger' }] },
  ];
  for (const [index, invalid] of invalidCases.entries()) {
    const baselinePath = join(root, `invalid-${index}.json`);
    await writeFile(baselinePath, JSON.stringify(invalid));
    const before = (await readdir(target)).sort();
    const result = spawnSync(process.execPath,
      [drillCli, '--baseline', baselinePath, '--receipt-key', keyPath, '--json'], { encoding: 'utf8' });
    assert.equal(result.status, 1, result.stdout + result.stderr);
    const parsed = JSON.parse(result.stdout);
    assert.equal(parsed.ok, false);
    assert.equal(parsed.entries[0].code, 'ledger_backup_baseline_invalid');
    assert.deepEqual((await readdir(target)).sort(), before);
    assert.equal(await readFile(join(target, 'sentinel'), 'utf8'), 'keep');
  }
  const badArg = spawnSync(process.execPath, [drillCli, '--unknown-flag', '--json'], { encoding: 'utf8' });
  assert.equal(badArg.status, 1);
  assert.equal(JSON.parse(badArg.stdout).ok, false);
  const watchBadArg = spawnSync(process.execPath, [cli, '--unknown-flag', '--json'], { encoding: 'utf8' });
  assert.equal(watchBadArg.status, 1);
  assert.equal(JSON.parse(watchBadArg.stdout).ok, false);
});

test('watcher fails closed when the live ledger advances during artifact verification', async t => {
  const root = await fixture(t);
  const live = join(root, 'live');
  await mkdir(live, { mode: 0o700 });
  const path = join(live, 'decisions.db');
  const writer = new DatabaseSync(path);
  t.after(() => writer.close());
  writer.exec('PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; CREATE TABLE ledger_records(line TEXT NOT NULL)');
  const append = n => appendLedgerRecord({ n, value: 'private fixture' }, (line, row) => {
    writer.prepare('INSERT INTO ledger_records VALUES (?)').run(line); return row.sha256;
  });
  const target = await mkdtemp('/dev/shm/df-backup-');
  t.after(() => rm(target, { recursive: true, force: true }));
  const keyPath = join(root, LEDGER_RECEIPT_KEY_FILE);
  const baseline = { ...emptyBaseline(), sqlite: [{ path, backupDir: target, kind: 'decision-ledger' }] };
  const now = () => Date.now();
  assert.equal((await runLedgerDrill({ baseline, now, receiptKeyPath: keyPath }))[0].ok, true);
  let anchorCalls = 0;
  class ConcurrentAppendDatabase {
    constructor(dbPath, options) { this.db = new DatabaseSync(dbPath, options); }
    prepare(sql) {
      if (sql.includes('SELECT count(*) AS rowCount')) {
        anchorCalls++;
        if (anchorCalls === 2) append(1);
      }
      return this.db.prepare(sql);
    }
    close() { this.db.close(); }
  }
  const report = await runSecurityWatch({ baseline, dryRun: true,
    collectOptions: { procNet: {}, now, receiptKeyPath: keyPath, database: ConcurrentAppendDatabase } });
  assert.equal(anchorCalls, 2);
  assert.equal(report.ok, false);
  assert.equal(report.observed.sqlite[0].restoreError, 'ledger_restore_stale');
  assert.equal(writer.prepare('SELECT COUNT(*) AS n FROM ledger_records').get().n, 1);
});

test('HMAC receipt key must stay outside backupDir and co-located forging fails', async t => {
  const root = await fixture(t);
  const live = join(root, 'live');
  await mkdir(live, { mode: 0o700 });
  const path = join(live, 'decisions.db');
  const db = new DatabaseSync(path);
  db.exec('CREATE TABLE ledger_records(line TEXT NOT NULL)');
  db.close();
  const target = await mkdtemp('/dev/shm/df-backup-');
  t.after(() => rm(target, { recursive: true, force: true }));
  const externalKey = join(root, LEDGER_RECEIPT_KEY_FILE);
  const insideKey = join(target, LEDGER_RECEIPT_KEY_FILE);
  const baseline = { ...emptyBaseline(), sqlite: [{ path, backupDir: target, kind: 'decision-ledger' }] };
  const now = () => Date.now();

  const insideDrill = await runLedgerDrill({ baseline, now, receiptKeyPath: insideKey });
  assert.equal(insideDrill[0].ok, false);
  assert.equal(insideDrill[0].code, 'ledger_receipt_key_invalid');
  assert.deepEqual(await readdir(target), []);
  assert.equal((await runLedgerDrill({ baseline, now, receiptKeyPath: externalKey }))[0].ok, true);
  // A post-drill receipt signing failure must not orphan the newly created snapshot-* directory.
  const beforeBadKey = (await readdir(target)).sort();
  const badKey = join(root, 'bad-key');
  await writeFile(badKey, Buffer.alloc(32, 9), { mode: 0o644 });
  const badKeyDrill = await runLedgerDrill({ baseline, now, receiptKeyPath: badKey });
  assert.equal(badKeyDrill[0].ok, false);
  assert.equal(badKeyDrill[0].code, 'ledger_receipt_key_invalid');
  assert.deepEqual((await readdir(target)).sort(), beforeBadKey);

  const insideWatch = await runSecurityWatch({ baseline, dryRun: true,
    collectOptions: { procNet: {}, now, receiptKeyPath: insideKey } });
  assert.equal(insideWatch.ok, false);
  assert.equal(insideWatch.observed.sqlite[0].restoreError, 'ledger_receipt_key_invalid');

  const receiptPath = join(target, LEDGER_RECEIPT_FILE);
  const goodReceipt = JSON.parse(await readFile(receiptPath, 'utf8'));
  await writeFile(insideKey, Buffer.alloc(32, 7), { mode: 0o600 });
  const forged = await signReceipt({ ...goodReceipt, rowCount: 1, tipHash: 'a'.repeat(64) }, insideKey);
  await writeFile(receiptPath, `${JSON.stringify(forged)}\n`, { mode: 0o600 });
  const forgedWatch = await runSecurityWatch({ baseline, dryRun: true,
    collectOptions: { procNet: {}, now, receiptKeyPath: externalKey } });
  assert.equal(forgedWatch.ok, false);
  assert.equal(forgedWatch.observed.sqlite[0].restoreError, 'ledger_restore_receipt_unauthenticated');
  await rm(externalKey);
  const noExternalKey = await runSecurityWatch({ baseline, dryRun: true,
    collectOptions: { procNet: {}, now, receiptKeyPath: externalKey } });
  assert.equal(noExternalKey.ok, false);
  assert.equal(noExternalKey.observed.sqlite[0].restoreError, 'ledger_restore_receipt_unauthenticated');
});

test('existing HMAC key reached through a symlinked parent inside backupDir is rejected', async t => {
  const root = await fixture(t);
  const live = join(root, 'live');
  await mkdir(live, { mode: 0o700 });
  const path = join(live, 'decisions.db');
  const db = new DatabaseSync(path);
  db.exec('CREATE TABLE ledger_records(line TEXT NOT NULL)');
  db.close();
  const target = await mkdtemp('/dev/shm/df-backup-');
  t.after(() => rm(target, { recursive: true, force: true }));
  const baseline = { ...emptyBaseline(), sqlite: [{ path, backupDir: target, kind: 'decision-ledger' }] };
  const now = () => Date.now();
  const externalKey = join(root, LEDGER_RECEIPT_KEY_FILE);
  assert.equal((await runLedgerDrill({ baseline, now, receiptKeyPath: externalKey }))[0].ok, true);

  const insideKey = join(target, 'existing.key');
  await writeFile(insideKey, Buffer.alloc(32, 5), { mode: 0o600 });
  const linkedParent = join(root, 'linked-parent');
  await symlink(target, linkedParent);
  const keyPath = join(linkedParent, 'existing.key');
  const receiptPath = join(target, LEDGER_RECEIPT_FILE);
  const goodReceipt = JSON.parse(await readFile(receiptPath, 'utf8'));
  const linkedReceipt = await signReceipt(goodReceipt, keyPath);
  await writeFile(receiptPath, `${JSON.stringify(linkedReceipt)}\n`, { mode: 0o600 });

  const before = (await readdir(target)).sort();
  const drilled = await runLedgerDrill({ baseline, now, receiptKeyPath: keyPath });
  assert.equal(drilled[0].ok, false);
  assert.equal(drilled[0].code, 'ledger_receipt_key_invalid');
  assert.deepEqual((await readdir(target)).sort(), before);

  const watched = await runSecurityWatch({ baseline, dryRun: true,
    collectOptions: { procNet: {}, now, receiptKeyPath: keyPath } });
  assert.equal(watched.ok, false);
  assert.equal(watched.observed.sqlite[0].restoreError, 'ledger_receipt_key_invalid');
});

test('shared HMAC key inside a second enrolled backupDir is rejected before touching any backupDir', async t => {
  const root = await fixture(t);
  const liveA = join(root, 'live-a'), liveB = join(root, 'live-b');
  await mkdir(liveA, { mode: 0o700 });
  await mkdir(liveB, { mode: 0o700 });
  const pathA = join(liveA, 'decisions.db'), pathB = join(liveB, 'decisions.db');
  for (const path of [pathA, pathB]) {
    const db = new DatabaseSync(path);
    db.exec('CREATE TABLE ledger_records(line TEXT NOT NULL)');
    db.close();
  }
  const targetA = await mkdtemp('/dev/shm/df-backup-'), targetB = await mkdtemp('/dev/shm/df-backup-');
  t.after(async () => {
    await rm(targetA, { recursive: true, force: true });
    await rm(targetB, { recursive: true, force: true });
  });
  const sharedKey = join(targetB, 'shared.key');
  await writeFile(sharedKey, Buffer.alloc(32, 6), { mode: 0o600 });
  const baseline = { ...emptyBaseline(), sqlite: [
    { path: pathA, backupDir: targetA, kind: 'decision-ledger' },
    { path: pathB, backupDir: targetB, kind: 'decision-ledger' },
  ] };
  const now = () => Date.now();
  const beforeA = (await readdir(targetA)).sort();
  const beforeB = (await readdir(targetB)).sort();
  assert.deepEqual(beforeA, []);

  const drilled = await runLedgerDrill({ baseline, now, receiptKeyPath: sharedKey });
  assert.deepEqual(drilled.map(row => [row.ok, row.code]),
    [[false, 'ledger_receipt_key_invalid'], [false, 'ledger_receipt_key_invalid']]);
  assert.deepEqual((await readdir(targetA)).sort(), beforeA);
  assert.deepEqual((await readdir(targetB)).sort(), beforeB);

  const watched = await runSecurityWatch({ baseline, dryRun: true,
    collectOptions: { procNet: {}, now, receiptKeyPath: sharedKey } });
  assert.equal(watched.ok, false);
  assert.deepEqual(watched.observed.sqlite.map(row => row.restoreError),
    ['ledger_receipt_key_invalid', 'ledger_receipt_key_invalid']);
});
