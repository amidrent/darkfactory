import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdir, mkdtemp, readFile, rm, stat, symlink, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { compareVersions, findBusyProcesses, normalizeOptions, parseCli, runAutoUpdate } from './df-auto-update.mjs';
import { retiredToolNames } from '../tool-inventory.mjs';

async function fixture(t) {
  const root = await mkdtemp(join(tmpdir(), 'df-auto-update-test-'));
  t.after(() => rm(root, { recursive: true, force: true }));
  const home = join(root, 'home');
  const repo = join(root, 'repo');
  const stateFile = join(root, 'state', 'auto-update.json');
  await mkdir(join(repo, 'ops/memory-index'), { recursive: true });
  await writeFile(join(repo, 'ops/memory-index/gitmark.py'), '# test gitmark\n');
  await mkdir(join(home, '.npm-global/lib/node_modules/bb-app'), { recursive: true });
  await writeFile(join(home, '.npm-global/lib/node_modules/bb-app/package.json'), '{"version":"1.0.0"}\n');
  await mkdir(join(home, '.npm-global/lib/node_modules/@mariozechner/pi-coding-agent'), { recursive: true });
  await writeFile(join(home, '.npm-global/lib/node_modules/@mariozechner/pi-coding-agent/package.json'), '{"version":"2.0.0"}\n');
  await mkdir(join(home, '.npm-global/bin'), { recursive: true });
  await writeFile(join(home, '.npm-global/bin/bb'), '#!/bin/sh\n');
  await mkdir(join(repo, '.gitmark'), { recursive: true });
  await writeFile(join(repo, '.gitmark/index.db'), '0');
  return { root, home, repo, stateFile, pendingFile: join(root, 'state', 'auto-update-pending.json'), hubDocs: join(root, 'hub-docs') };
}

function isMutating([command, args]) {
  const line = [command, ...args].join(' ');
  return args[0] === 'update' ||
    ['uv self update', 'rclone selfupdate', 'yt-dlp -U'].includes(line) || line.startsWith('uv tool upgrade ') ||
    line.includes('bb updates apply') ||
    line.includes('bb plugin update --all') ||
    args[0] === 'install' ||
    line.includes('git -C') && (args.includes('fetch') || args.includes('pull') || args.includes('reset')) ||
    line.includes('systemctl --user restart') ||
    line.includes('gitmark.py index');
}

const idleProcesses = '1 /sbin/init';

function fakeHarness(env, overrides = {}) {
  const calls = [];
  let agyVersion = 'agy 1.0.0';
  let bbVersion = 'bb 1.0.0';
  let piVersion = '2.0.0';
  let head = 'a'.repeat(40);
  const versions = { 'bb-app': '1.1.0', '@mariozechner/pi-coding-agent': '2.1.0' };
  const writePackage = async (pkg, version) => {
    const file = join(env.home, '.npm-global/lib/node_modules', ...pkg.split('/'), 'package.json');
    await writeFile(file, `${JSON.stringify({ version })}\n`);
  };
  const runner = async (command, args = [], options = {}) => {
    calls.push([command, args, options]);
    const line = [command, ...args].join(' ');
    const ok = stdout => ({ code: 0, stdout, stderr: '' });
    if (command === 'ps') return ok(idleProcesses);
    if (args[0] === '--version' && command === 'agy') return ok(`${agyVersion}\n`);
    if (line === 'hc ls --json') return ok('{"terminals":[]}');
    if (args[0] === '--version' && command === 'bb') return ok(`${bbVersion}\n`);
    if (args[0] === '--version' && command === 'pi') return ok(`${piVersion}\n`);
    if (command === 'agy' && args[0] === 'update') {
      if (overrides.failAgy) return { code: 1, stdout: '', stderr: 'agy failed' };
      agyVersion = 'agy 1.1.0';
      return ok('updated\n');
    }
    if (command === 'pi' && args[0] === 'update') {
      piVersion = '2.1.0';
      return ok('updated\n');
    }
    if (command === 'bb' && (line === 'bb updates apply' || line === 'bb plugin update --all --yes')) {
      bbVersion = 'bb 1.1.0';
      return ok('updated\n');
    }
    if (command === 'npm' && args[0] === 'view') return ok(`${versions[args[1]]}\n`);
    if (command === 'npm' && args[0] === 'install') {
      const at = args[2].lastIndexOf('@');
      await writePackage(args[2].slice(0, at), args[2].slice(at + 1));
      return ok('installed\n');
    }
    if (command.endsWith('/bin/bb') && args[0] === '--version') return ok('bb-app smoke\n');
    if (command === 'systemctl') return ok('restarted\n');
    if (command === 'git') {
      const gitArgs = args.slice(2);
      const key = gitArgs.join(' ');
      if (key === 'rev-parse --is-inside-work-tree') return ok('true\n');
      if (key === 'status --porcelain') return ok(overrides.dirty ? ' M dirty-file\n' : '');
      if (key === 'rev-parse --abbrev-ref --symbolic-full-name @{u}') return ok('origin/main\n');
      if (key === 'rev-parse HEAD') return ok(`${head}\n`);
      if (key === 'fetch --prune' || key === 'pull --ff-only') {
        if (key === 'pull --ff-only') head = 'b'.repeat(40);
        return ok('');
      }
    }
    if (command === 'python3' && args[1] === 'index') {
      const db = join(args[2], '.gitmark/index.db');
      if (args[2] === env.repo) await writeFile(db, `indexed-${calls.length}`);
      return ok('indexed\n');
    }
    return { code: 127, stdout: '', stderr: `unexpected command: ${line}` };
  };
  return {
    calls,
    runner,
    // These fixtures count update I/O only. Radar integration below uses a
    // dedicated fixture for installed help, OpenRPC and registry queries.
    radarRunner: async () => ({ code: 127 }),
    homedir: env.home,
    env: { PATH: '/bin' },
    processList: overrides.processList ?? idleProcesses,
    commandExists: async command => (overrides.commands ?? ['agy', 'bb', 'python3']).includes(command),
  };
}

function options(env, role, extra = {}) {
  return { role, repo: env.repo, stateFile: env.stateFile, hubDocs: env.hubDocs, ...extra };
}

test('CLI parses drain-only and pending-file; defaults stay beside the state file', () => {
  const custom = join(tmpdir(), 'custom-auto-update-pending.json');
  const parsed = parseCli(['--role', 'worker', '--drain-only', '--pending-file', custom]);
  assert.equal(parsed.drainOnly, true);
  assert.equal(normalizeOptions(parsed).pendingFile, custom);
  assert.throws(() => normalizeOptions({ ...parsed, pendingFile: 'relative' }), /absolute/);
  assert.throws(() => normalizeOptions({ ...parsed, pendingFile: '~/relative' }), /absolute/);

  const defaults = normalizeOptions(parseCli(['--role', 'worker']));
  assert.equal(defaults.drainOnly, false);
  assert.equal(defaults.pendingFile, join(dirname(defaults.stateFile), 'auto-update-pending.json'));
});

function componentsByName(report) {
  return Object.fromEntries(report.components.map(component => [component.name, component]));
}

function commandLines(calls) {
  return calls.map(([command, args]) => [command, ...args].join(' '));
}

async function fileSnapshot(file) {
  try {
    const [content, meta] = await Promise.all([readFile(file, 'utf8'), stat(file)]);
    return { exists: true, content, ino: meta.ino, mode: meta.mode & 0o777 };
  } catch (error) {
    if (error?.code === 'ENOENT') return { exists: false, content: null, ino: null, mode: null };
    throw error;
  }
}

function assertNoToolMutation(calls, tool) {
  const lines = commandLines(calls);
  if (tool === 'pi') {
    assert.ok(!lines.some(line => line === 'pi update' ||
      line.includes('npm install -g @mariozechner/pi-coding-agent@') ||
      line.includes('npm install -g @earendil-works/pi-coding-agent@')));
  } else {
    assert.ok(!lines.some(line => line === `${tool} update`));
  }
}

for (const [line, tool] of [
  ['123 /usr/local/bin/agy worker', 'agy'],
  ['123 /usr/local/bin/pi --print task', 'pi'],
  ['123 node /bin/pi-acp', 'pi'],
]) {
  test(`busy ${tool} defers that tool and the bb-app install: ${line}`, async t => {
    const env = await fixture(t);
    const harness = fakeHarness(env, { processList: line });
    const report = await runAutoUpdate(options(env, 'hub'), harness);
    assert.equal(report.drainOnly, false);
    assert.equal(report.busy, true);
    assert.equal(report.ok, true);
    assert.equal(report.status, 'partial_deferred');
    assert.deepEqual(findBusyProcesses(line), [line]);
    assert.deepEqual(report.busyProcesses, [tool]);
    assert.deepEqual(report.pending, [tool, 'bb-app'].sort());

    const byName = componentsByName(report);
    assert.equal(byName[tool].status, 'deferred_busy');
    for (const name of ['agy', 'pi', 'bb', 'darkfactory', 'gitmark'].filter(name => name !== tool)) {
      assert.equal(byName[name].status, 'updated', name);
    }
    assert.equal(byName['bb-app'].status, 'deferred_busy');
    assert.equal(byName['bb-app'].restart, 'deferred_busy');
    assert.equal(byName['bb-app'].note, 'install deferred: active work detected before install');
    assert.equal(byName['bb-app'].before, '1.0.0');
    assert.equal(byName['bb-app'].after, byName['bb-app'].before);
    assertNoToolMutation(harness.calls, tool);
    assert.ok(!harness.calls.some(([command, args]) => command === 'npm' && args[0] === 'install' &&
      args.some(arg => arg.startsWith('bb-app@'))));
    assert.ok(!harness.calls.some(([command, args]) => command === 'systemctl' && args.includes('restart')));

    const persisted = JSON.parse(await readFile(env.stateFile, 'utf8'));
    assert.deepEqual(persisted, report);
  });
}

test('active process reports contain only deduplicated scopes, never commands, prompts or credentials', async t => {
  const env = await fixture(t);
  const processList = [
    '41 hc send target internal-payload',
    '42 /opt/codex exec resume private-session',
    '43 node /apps/@openai/codex/bin/codex.js --config private-value',
    '44 /opt/agy run private-prompt',
  ].join('\n');
  const harness = fakeHarness(env, { processList });
  const report = await runAutoUpdate(options(env, 'hub'), harness);
  assert.equal(report.busy, true);
  assert.deepEqual(report.busyProcesses, ['@openai/codex', 'agy']);
  assert.equal(componentsByName(report).agy.status, 'deferred_busy');
  assert.equal(componentsByName(report).darkfactory.status, 'updated');
  const state = await readFile(env.stateFile, 'utf8');
  assert.deepEqual(JSON.parse(state), report);
  const pending = await readFile(env.pendingFile, 'utf8');
  assert.doesNotMatch(state + pending, /internal-payload|private-|\/opt\/|\/apps\/|--config/);
});

const daemons = [
  '/usr/local/bin/herdr-core serve', '/opt/herdr-app/herdr-app', 'hc ls --json',
  'node /factory/board_pipeline/run-isolated.mjs --daemon', 'node ops/factory-run.mjs --runtime hc',
  'node ops/factory-benchmark.mjs', 'node board_pipeline/daemon.mjs',
].join('\n');

test('persistent daemons and retired workers are not global process blockers', () => {
  assert.deepEqual(findBusyProcesses(daemons), []);
  for (const line of ['', null, undefined, 'which node', 'dhcpcd -q', 'git status', 'go version']) {
    assert.deepEqual(findBusyProcesses(line), []);
  }
});

for (const [line, scope] of [
  ['/usr/bin/git -C /repo fetch --prune', 'darkfactory'], ['git worktree add /dir', 'darkfactory'],
  ['go test ./...', 'darkfactory'], ['go install tool', 'darkfactory'], ['go build', 'darkfactory'],
  ['python3 /repo/ops/memory-index/gitmark.py index /repo', 'gitmark'],
]) {
  test('repository activity is scoped: ' + line, async t => {
    const env = await fixture(t);
    const harness = fakeHarness(env, { processList: line });
    const report = await runAutoUpdate(options(env, 'hub'), harness);
    assert.deepEqual(report.pending, [scope]);
    assert.deepEqual(report.busyProcesses, [scope]);
    const byName = componentsByName(report);
    assert.equal(byName[scope].status, 'deferred_busy');
    assert.equal(byName[scope === 'gitmark' ? 'darkfactory' : 'gitmark'].status, 'updated');
    assert.equal(byName['bb-app'].restart, 'restarted');
  });
}

for (const scan of [
  ['failed', { code: 1, stdout: '', stderr: 'ps unavailable' }],
  ['empty', { code: 0, stdout: '', stderr: '' }],
]) {
  for (const force of [false, true]) {
    test(`process scan ${scan[0]} is fail-closed and queues exactly applicable updates (force=${force})`, async t => {
      const env = await fixture(t);
      const harness = fakeHarness(env);
      delete harness.processList;
      const originalRunner = harness.runner;
      harness.runner = async (command, args = [], runnerOptions = {}) => {
        if (command === 'ps') {
          harness.calls.push([command, args, runnerOptions]);
          return scan[1];
        }
        return originalRunner(command, args, runnerOptions);
      };
      const report = await runAutoUpdate(options(env, 'hub', { force }), harness);
      const applicable = ['agy', 'bb', 'bb-app', 'pi', 'darkfactory', 'gitmark'].sort();
      assert.equal(report.status, 'deferred_busy');
      assert.notEqual(report.status, 'partial_deferred');
      assert.equal(report.busy, true);
      assert.equal(report.ok, true);
      assert.deepEqual(report.busyProcesses, ['process_scan_unavailable']);
      assert.deepEqual(report.pending, applicable);
      assert.ok(harness.calls.length > 0);
      assert.ok(harness.calls.every(([command]) => command === 'ps'));

      const queue = JSON.parse(await readFile(env.pendingFile, 'utf8'));
      assert.equal(queue.version, 1);
      assert.equal(typeof queue.updatedAt, 'string');
      assert.deepEqual(Object.keys(queue.items).sort(), applicable);
      for (const name of applicable) {
        assert.equal(typeof queue.items[name].reason, 'string');
        assert.equal(typeof queue.items[name].queuedAt, 'string');
      }
      assert.equal((await stat(env.pendingFile)).mode & 0o777, 0o600);
    });
  }
}

for (const queueCase of [
  ['missing', null],
  ['zero-byte', ''],
  ['empty-items', '{"version":1,"items":{}}\n'],
]) {
  test(`drain-only ${queueCase[0]} queue is a no-op without scanning or writing`, async t => {
    const env = await fixture(t);
    const customPending = join(env.root, 'state', 'custom-pending.json');
    await mkdir(dirname(env.stateFile), { recursive: true });
    const sentinel = '{"sentinel":"keep-me"}\n';
    await writeFile(env.stateFile, sentinel, { mode: 0o600 });
    if (queueCase[1] !== null) await writeFile(customPending, queueCase[1], { mode: 0o600 });

    const harness = fakeHarness(env);
    let processScans = 0, activeProbes = 0;
    harness.processList = () => { processScans += 1; return idleProcesses; };
    harness.checkActiveBusy = async () => { activeProbes += 1; return false; };
    harness.pathExists = harness.commandExists = () => { throw Error('unexpected probe'); };
    const stateBefore = await fileSnapshot(env.stateFile);
    const pendingBefore = await fileSnapshot(customPending);

    const report = await runAutoUpdate(options(env, 'worker', {
      drainOnly: true,
      pendingFile: customPending,
    }), harness);
    assert.equal(report.status, 'noop_empty_queue');
    assert.deepEqual(report.components, []);
    assert.deepEqual(report.pending, []);
    assert.equal(report.busy, false);
    assert.deepEqual(report.busyProcesses, []);
    assert.equal(report.ok, true);
    assert.equal(report.drainOnly, true);
    assert.equal(processScans, 0);
    assert.equal(activeProbes, 0);
    assert.equal(harness.calls.length, 0);
    assert.deepEqual(await fileSnapshot(env.stateFile), stateBefore);
    assert.deepEqual(await fileSnapshot(customPending), pendingBefore);
  });
}

test('drain-only corrupt queue fails closed without calls or mutations', async t => {
  const env = await fixture(t);
  const customPending = join(env.root, 'state', 'custom-pending.json');
  await mkdir(dirname(env.stateFile), { recursive: true });
  const sentinel = '{"sentinel":"keep-me"}\n';
  await writeFile(env.stateFile, sentinel, { mode: 0o600 });
  await writeFile(customPending, '{bad json\n', { mode: 0o600 });
  const harness = fakeHarness(env);
  let processScans = 0, activeProbes = 0;
  harness.processList = () => { processScans += 1; return idleProcesses; };
  harness.checkActiveBusy = async () => { activeProbes += 1; return false; };
  const stateBefore = await fileSnapshot(env.stateFile);
  const pendingBefore = await fileSnapshot(customPending);

  const report = await runAutoUpdate(options(env, 'worker', {
    drainOnly: true,
    pendingFile: customPending,
  }), harness);
  assert.equal(report.ok, false);
  assert.equal(report.drainOnly, true);
  assert.equal(processScans, 0);
  assert.equal(activeProbes, 0);
  assert.equal(harness.calls.length, 0);
  assert.deepEqual(await fileSnapshot(env.stateFile), stateBefore);
  assert.deepEqual(await fileSnapshot(customPending), pendingBefore);
});

async function readPendingQueue(file) {
  return JSON.parse(await readFile(file, 'utf8'));
}

function assertQueueShape(queue, names) {
  assert.equal(queue.version, 1);
  assert.equal(typeof queue.updatedAt, 'string');
  assert.deepEqual(Object.keys(queue.items).sort(), names.slice().sort());
  for (const name of names) {
    assert.equal(typeof queue.items[name].reason, 'string');
    assert.equal(typeof queue.items[name].queuedAt, 'string');
  }
}

async function assertAtomicRewriteWhenChanged(file, before) {
  const after = await fileSnapshot(file);
  assert.equal(after.exists, true);
  if (after.content !== before.content) assert.notEqual(after.ino, before.ino);
  return after;
}

test('pending drain retains queuedAt, atomically rewrites, consumes only obligations, then noops', async t => {
  const env = await fixture(t);
  const busyLine = '123 /usr/local/bin/agy worker';
  let mode = 'seed';
  let seedScans = 0;
  let installCompleted = false;
  const harness = fakeHarness(env, {
    processList: () => {
      if (mode === 'busy') return busyLine;
      if (mode === 'unavailable') throw new Error('scan unavailable');
      if (mode === 'idle') return idleProcesses;
      seedScans += 1;
      return seedScans === 1 || installCompleted ? busyLine : idleProcesses;
    },
  });
  const originalRunner = harness.runner;
  harness.runner = async (command, args = [], runnerOptions = {}) => {
    const result = await originalRunner(command, args, runnerOptions);
    if (command === 'npm' && args[0] === 'install' && args.includes('bb-app@1.1.0')) installCompleted = true;
    return result;
  };

  const seeded = await runAutoUpdate(options(env, 'hub'), harness);
  assert.equal(seeded.status, 'partial_deferred');
  assert.deepEqual(seeded.pending, ['agy', 'bb-app']);
  let queue = await readPendingQueue(env.pendingFile);
  assertQueueShape(queue, ['agy', 'bb-app']);
  assert.equal(queue.items['bb-app'].reason, 'restart_deferred_busy');
  mode = 'busy';
  const originalQueuedAt = {
    agy: queue.items.agy.queuedAt,
    bbApp: queue.items['bb-app'].queuedAt,
  };
  assert.equal((await stat(env.pendingFile)).mode & 0o777, 0o600);
  let queueSnapshot = await fileSnapshot(env.pendingFile);

  const beforeBusyDrain = harness.calls.length;
  const busyDrain = await runAutoUpdate(options(env, 'hub', { drainOnly: true }), harness);
  assert.equal(busyDrain.drainOnly, true);
  assert.equal(busyDrain.busy, true);
  assert.deepEqual(busyDrain.pending, ['agy', 'bb-app']);
  assert.deepEqual(busyDrain.components.map(component => component.name).sort(), ['agy', 'bb-app']);
  queue = await readPendingQueue(env.pendingFile);
  assertQueueShape(queue, ['agy', 'bb-app']);
  assert.equal(queue.items.agy.queuedAt, originalQueuedAt.agy);
  assert.equal(queue.items['bb-app'].queuedAt, originalQueuedAt.bbApp);
  queueSnapshot = await assertAtomicRewriteWhenChanged(env.pendingFile, queueSnapshot);
  const busyDrainCalls = harness.calls.slice(beforeBusyDrain);
  assert.ok(!busyDrainCalls.some(isMutating));
  assert.ok(!busyDrainCalls.some(([command]) =>
    ['bb', 'pi', 'git', 'python3', 'systemctl'].includes(command)));

  mode = 'unavailable';
  const forcedScanFailure = await runAutoUpdate(options(env, 'hub', { force: true, drainOnly: true }), harness);
  assert.equal(forcedScanFailure.status, 'deferred_busy');
  queue = await readPendingQueue(env.pendingFile);
  assertQueueShape(queue, ['agy', 'bb-app']);
  assert.equal(queue.items['bb-app'].queuedAt, originalQueuedAt.bbApp);
  queueSnapshot = await assertAtomicRewriteWhenChanged(env.pendingFile, queueSnapshot);

  mode = 'idle';
  const beforeIdleDrain = harness.calls.length;
  const idleDrain = await runAutoUpdate(options(env, 'hub', { drainOnly: true }), harness);
  assert.equal(idleDrain.drainOnly, true);
  assert.equal(idleDrain.busy, false);
  assert.equal(idleDrain.ok, true);
  assert.deepEqual(idleDrain.pending, []);
  assert.deepEqual(idleDrain.components.map(component => component.name).sort(), ['agy', 'bb-app']);
  const idleDrainCalls = harness.calls.slice(beforeIdleDrain);
  const restartCalls = idleDrainCalls.filter(([command, args]) => command === 'systemctl' &&
    args.join(' ') === '--user restart bb-hub.service');
  assert.equal(restartCalls.length, 1);
  assert.equal(idleDrainCalls.filter(([command, args]) => command === 'agy' && args[0] === 'update').length, 1);
  assert.equal(idleDrainCalls.filter(([command, args]) => command === 'npm' && args[0] === 'install').length, 0);
  assert.ok(!idleDrainCalls.some(([command]) => ['bb', 'pi', 'git', 'python3', 'npm'].includes(command)));

  queue = await readPendingQueue(env.pendingFile);
  assert.equal(queue.version, 1);
  assert.deepEqual(queue.items, {});
  assert.equal((await stat(env.pendingFile)).mode & 0o777, 0o600);
  await assertAtomicRewriteWhenChanged(env.pendingFile, queueSnapshot);
  assert.deepEqual(JSON.parse(await readFile(env.stateFile, 'utf8')), idleDrain);

  const beforeNoop = harness.calls.length;
  const noop = await runAutoUpdate(options(env, 'hub', { drainOnly: true }), harness);
  assert.equal(noop.status, 'noop_empty_queue');
  assert.deepEqual(noop.components, []);
  assert.deepEqual(noop.pending, []);
  assert.equal(noop.busy, false);
  assert.equal(noop.ok, true);
  assert.equal(harness.calls.length, beforeNoop);
});

test('fresh busy dry-run does not publish phantom pending obligations', async t => {
  const env = await fixture(t);
  const harness = fakeHarness(env, { processList: '123 /usr/local/bin/agy worker' });
  const report = await runAutoUpdate(options(env, 'hub', { dryRun: true }), harness);
  assert.equal(report.status, 'dry_run');
  assert.equal(report.busy, true);
  assert.deepEqual(report.pending, []);
  assert.equal((await fileSnapshot(env.pendingFile)).exists, false);
});

test('drain-only dry-run reports an existing queue without consuming or mutating it', async t => {
  const env = await fixture(t);
  let processList = '123 /usr/local/bin/agy worker';
  const harness = fakeHarness(env, { processList: () => processList });
  await runAutoUpdate(options(env, 'hub'), harness);
  const before = await fileSnapshot(env.pendingFile);
  const queued = await readPendingQueue(env.pendingFile);
  assertQueueShape(queued, ['agy', 'bb-app']);
  processList = idleProcesses;

  const beforeCalls = harness.calls.length;
  const report = await runAutoUpdate(options(env, 'hub', { drainOnly: true, dryRun: true }), harness);
  assert.equal(report.dryRun, true);
  assert.equal(report.drainOnly, true);
  assert.deepEqual(report.pending, ['agy', 'bb-app']);
  assert.equal(harness.calls.slice(beforeCalls).filter(isMutating).length, 0);
  assert.equal(harness.calls.slice(beforeCalls).filter(([command, args]) =>
    (command === 'agy' && args[0] === 'update') ||
    (command === 'systemctl' && args.includes('restart'))).length, 0);
  assert.deepEqual(await fileSnapshot(env.pendingFile), before);
});

test('drain-only dry-run keeps skipped_missing obligations visible without consuming them', async t => {
  const env = await fixture(t);
  let processList = '123 /usr/local/bin/agy worker';
  const harness = fakeHarness(env, { processList: () => processList });
  await runAutoUpdate(options(env, 'hub'), harness);
  const before = await fileSnapshot(env.pendingFile);
  processList = idleProcesses;
  harness.commandExists = async command => ['bb', 'python3'].includes(command);

  const report = await runAutoUpdate(options(env, 'hub', { drainOnly: true, dryRun: true }), harness);
  assert.equal(report.status, 'dry_run');
  assert.equal(componentsByName(report).agy.status, 'skipped_missing');
  assert.deepEqual(report.pending, ['agy', 'bb-app']);
  assert.deepEqual(await fileSnapshot(env.pendingFile), before);
});

test('concurrent drains serialize exactly one queue consumption and restart', async t => {
  const env = await fixture(t);
  let processList = '123 /usr/local/bin/agy worker';
  const harness = fakeHarness(env, { processList: () => processList });
  const seeded = await runAutoUpdate(options(env, 'hub'), harness);
  assert.deepEqual(seeded.pending, ['agy', 'bb-app']);
  processList = idleProcesses;

  const beforeCalls = harness.calls.length;
  const results = await Promise.all([
    runAutoUpdate(options(env, 'hub', { drainOnly: true }), harness),
    runAutoUpdate(options(env, 'hub', { drainOnly: true }), harness),
  ]);
  assert.deepEqual(results.map(report => report.status).sort(), ['noop_empty_queue', 'ok']);
  const drainCalls = harness.calls.slice(beforeCalls);
  assert.equal(drainCalls.filter(([command, args]) => command === 'systemctl' &&
    args.join(' ') === '--user restart bb-hub.service').length, 1);
  assert.deepEqual((await readPendingQueue(env.pendingFile)).items, {});
});

for (const role of ['laptop', 'brain', 'hub', 'worker']) {
  test(`dry-run plans applicable components for role ${role} without mutations`, async t => {
    const env = await fixture(t);
    const harness = fakeHarness(env);
    const report = await runAutoUpdate(options(env, role, { dryRun: true }), harness);
    assert.equal(report.status, 'dry_run');
    assert.equal(report.ok, true);
    const byName = Object.fromEntries(report.components.map(component => [component.name, component]));
    for (const name of ['agy', 'pi', 'darkfactory', 'gitmark']) {
      assert.equal(byName[name].status, 'dry_run', `${role}/${name}`);
    }
    const bbEnabled = ['laptop', 'hub'].includes(role);
    assert.equal(byName.bb.status, bbEnabled ? 'dry_run' : 'skipped_role');
    assert.equal(byName['bb-app'].status, bbEnabled ? 'dry_run' : 'skipped_role');
    if (bbEnabled) {
      assert.deepEqual(byName.bb.planned, ['bb plugin update --all --yes']);
    } else {
      assert.equal(byName.bb.before, null);
      assert.equal(byName.bb.after, null);
      assert.ok(!harness.calls.some(([command]) => command === 'bb'));
    }
    if (role === 'laptop') assert.ok(!byName['bb-app'].planned.some(line => line.startsWith('systemctl ')));
    if (role === 'hub') assert.ok(byName['bb-app'].planned.some(line => line.startsWith('systemctl ')));
    assert.ok(byName.pi.planned.includes(`npm install -g @mariozechner/pi-coding-agent@2.1.0 --prefix ${join(env.home, '.npm-global')}`));
    assert.equal(harness.calls.filter(isMutating).length, 0);
  });
}

async function selfManagedPiFixture(env, { removeNpm = true, marker = true } = {}) {
  if (removeNpm) {
    await rm(join(env.home, '.npm-global/lib/node_modules/@mariozechner/pi-coding-agent/package.json'), { force: true });
  }
  if (marker) {
    await mkdir(join(env.home, '.pi/agent/install'), { recursive: true });
    await writeFile(join(env.home, '.pi/agent/install/current-version'), 'self-managed\n');
  }
}

function piCommands(command) {
  return ['agy', 'bb', 'python3', ...(command ? ['pi'] : [])];
}

test('self-managed pi uses pi update and reports pi --version versions', async t => {
  const env = await fixture(t);
  await selfManagedPiFixture(env);
  const harness = fakeHarness(env, { commands: piCommands(true) });
  const report = await runAutoUpdate(options(env, 'worker'), harness);
  const pi = componentsByName(report).pi;
  assert.equal(pi.status, 'updated');
  assert.equal(pi.before, '2.0.0');
  assert.equal(pi.after, '2.1.0');
  assert.equal(harness.calls.filter(([command, args]) => command === 'pi' && args[0] === '--version').length, 2);
  assert.equal(harness.calls.filter(([command, args]) => command === 'pi' && args[0] === 'update').length, 1);
  assert.ok(!harness.calls.some(([command, args]) => command === 'npm' && args[0] === 'install' &&
    args.some(arg => arg.includes('pi-coding-agent'))));
});

test('self-managed pi dry-run plans exactly pi update without invoking it', async t => {
  const env = await fixture(t);
  await selfManagedPiFixture(env);
  const harness = fakeHarness(env, { commands: piCommands(true) });
  const report = await runAutoUpdate(options(env, 'worker', { dryRun: true }), harness);
  const pi = componentsByName(report).pi;
  assert.equal(pi.status, 'dry_run');
  assert.deepEqual(pi.planned, ['pi update']);
  assert.ok(!harness.calls.some(([command, args]) => command === 'pi' && args[0] === 'update'));
  assert.ok(!harness.calls.some(([command, args]) => command === 'npm' && args[0] === 'install'));
});

test('busy self-managed pi is queued without losing the restart obligation', async t => {
  const env = await fixture(t);
  await selfManagedPiFixture(env);
  const line = '123 /usr/local/bin/pi --print task';
  const harness = fakeHarness(env, { commands: piCommands(true), processList: line });
  const report = await runAutoUpdate(options(env, 'hub'), harness);
  assert.equal(componentsByName(report).pi.status, 'deferred_busy');
  assert.deepEqual(report.pending, ['bb-app', 'pi']);
  const queue = JSON.parse(await readFile(env.pendingFile, 'utf8'));
  assert.equal(typeof queue.items.pi.reason, 'string');
  assert.equal(typeof queue.items.pi.queuedAt, 'string');
  assert.ok(!harness.calls.some(([command, args]) => command === 'pi' && args[0] === 'update'));
});

for (const [label, marker, command] of [
  ['without the current-version marker', false, true],
  ['without the pi command', true, false],
]) {
  test(`self-managed pi is skipped missing ${label}`, async t => {
    const env = await fixture(t);
    await selfManagedPiFixture(env, { marker });
    const harness = fakeHarness(env, { commands: piCommands(command) });
    const report = await runAutoUpdate(options(env, 'worker'), harness);
    assert.equal(componentsByName(report).pi.status, 'skipped_missing');
    assert.ok(!harness.calls.some(([cmd, args]) => cmd === 'pi' && args[0] === 'update'));
  });
}

test('npm-managed pi wins when both npm and self-managed layouts exist', async t => {
  const env = await fixture(t);
  await selfManagedPiFixture(env, { removeNpm: false });
  const harness = fakeHarness(env, { commands: piCommands(true) });
  const report = await runAutoUpdate(options(env, 'worker'), harness);
  assert.equal(componentsByName(report).pi.status, 'updated');
  assert.ok(!harness.calls.some(([command, args]) => command === 'pi' && args[0] === 'update'));
  assert.ok(harness.calls.some(([command, args]) => command === 'npm' && args[0] === 'install' &&
    args.includes('@mariozechner/pi-coding-agent@2.1.0')));
});

for (const role of ['laptop', 'hub']) {
  test(`bb uses only the plugin update command on ${role} in dry-run and real runs`, async t => {
    const env = await fixture(t);
    const dryHarness = fakeHarness(env);
    const dry = await runAutoUpdate(options(env, role, { dryRun: true }), dryHarness);
    assert.equal(componentsByName(dry).bb.status, 'dry_run');
    assert.deepEqual(componentsByName(dry).bb.planned, ['bb plugin update --all --yes']);
    assert.ok(!commandLines(dryHarness.calls).includes('bb updates apply'));
    assert.equal(dryHarness.calls.filter(([command, args]) => command === 'bb' &&
      args.join(' ') === 'plugin update --all --yes').length, 0);

    const realEnv = await fixture(t);
    const harness = fakeHarness(realEnv);
    const report = await runAutoUpdate(options(realEnv, role), harness);
    assert.equal(componentsByName(report).bb.status, 'updated');
    assert.equal(componentsByName(report).bb.before, 'bb 1.0.0');
    assert.equal(componentsByName(report).bb.after, 'bb 1.1.0');
    assert.ok(!commandLines(harness.calls).includes('bb updates apply'));
    assert.equal(harness.calls.filter(([command, args]) => command === 'bb' &&
      args.join(' ') === 'plugin update --all --yes').length, 1);

    const repeat = await runAutoUpdate(options(realEnv, role), harness);
    assert.equal(componentsByName(repeat).bb.status, 'already_current');
    assert.equal(componentsByName(repeat).bb.before, 'bb 1.1.0');
    assert.equal(componentsByName(repeat).bb.after, 'bb 1.1.0');
  });

  test(`bb preserves missing binary, busy deferral, and error handling on ${role}`, async t => {
    const missingEnv = await fixture(t);
    const missingHarness = fakeHarness(missingEnv, { commands: ['agy', 'python3'] });
    const missingReport = await runAutoUpdate(options(missingEnv, role), missingHarness);
    assert.equal(componentsByName(missingReport).bb.status, 'skipped_missing');
    assert.ok(!missingHarness.calls.some(([command]) => command === 'bb'));

    const busyEnv = await fixture(t);
    const busyHarness = fakeHarness(busyEnv, { processList: () => { throw new Error('scan unavailable'); } });
    const busyReport = await runAutoUpdate(options(busyEnv, role), busyHarness);
    assert.equal(componentsByName(busyReport).bb.status, 'deferred_busy');
    assert.ok(busyReport.pending.includes('bb'));
    assert.ok(!busyHarness.calls.some(([command]) => command === 'bb'));

    const failEnv = await fixture(t);
    const failHarness = fakeHarness(failEnv);
    const originalRunner = failHarness.runner;
    failHarness.runner = async (command, args = [], runnerOptions = {}) => {
      if (command === 'bb' && args.join(' ') === 'plugin update --all --yes') {
        failHarness.calls.push([command, args, runnerOptions]);
        return { code: 1, stdout: '', stderr: 'connection refused' };
      }
      return originalRunner(command, args, runnerOptions);
    };
    const failReport = await runAutoUpdate(options(failEnv, role), failHarness);
    const bb = componentsByName(failReport).bb;
    assert.equal(failReport.ok, false);
    assert.equal(bb.status, 'failed');
    assert.equal(bb.before, 'bb 1.0.0');
    assert.equal(bb.after, 'bb 1.0.0');
    assert.match(bb.error, /connection refused/);
  });
}

for (const role of ['worker', 'brain']) {
  test(`bb returns skipped_role without probing or invoking bb on ${role}`, async t => {
    const env = await fixture(t);
    const probedCommands = [];
    const harness = fakeHarness(env);
    const originalCommandExists = harness.commandExists;
    harness.commandExists = async command => {
      probedCommands.push(command);
      return originalCommandExists(command);
    };

    for (const extra of [{ dryRun: true }, {}, { force: true }, {}]) {
      const report = await runAutoUpdate(options(env, role, extra), harness);
      const bb = componentsByName(report).bb;
      assert.equal(report.ok, true);
      assert.equal(bb.status, 'skipped_role');
      assert.equal(bb.before, null);
      assert.equal(bb.after, null);
      assert.equal(bb.error, null);
    }
    assert.ok(!probedCommands.includes('bb'));
    assert.ok(!harness.calls.some(([command]) => command === 'bb'));

    const missingEnv = await fixture(t);
    const missingProbed = [];
    const missingHarness = fakeHarness(missingEnv, { commands: ['agy', 'python3'] });
    const origMissingExists = missingHarness.commandExists;
    missingHarness.commandExists = async command => {
      missingProbed.push(command);
      return origMissingExists(command);
    };
    const missingReport = await runAutoUpdate(options(missingEnv, role), missingHarness);
    assert.equal(componentsByName(missingReport).bb.status, 'skipped_role');
    assert.ok(!missingProbed.includes('bb'));
    assert.ok(!missingHarness.calls.some(([command]) => command === 'bb'));

    const busyEnv = await fixture(t);
    const busyProbed = [];
    const busyHarness = fakeHarness(busyEnv, { processList: () => { throw new Error('scan unavailable'); } });
    const origBusyExists = busyHarness.commandExists;
    busyHarness.commandExists = async command => {
      busyProbed.push(command);
      return origBusyExists(command);
    };
    const busyReport = await runAutoUpdate(options(busyEnv, role), busyHarness);
    assert.equal(componentsByName(busyReport).bb.status, 'skipped_role');
    assert.ok(!busyReport.pending.includes('bb'));
    assert.ok(!busyProbed.includes('bb'));
    assert.ok(!busyHarness.calls.some(([command]) => command === 'bb'));

    const drainEnv = await fixture(t);
    await mkdir(dirname(drainEnv.pendingFile), { recursive: true });
    await writeFile(drainEnv.pendingFile, JSON.stringify({
      version: 1,
      updatedAt: '2026-01-01T00:00:00.000Z',
      items: { bb: { reason: 'deferred_busy', queuedAt: '2026-01-01T00:00:00.000Z' } },
    }), { mode: 0o600 });
    const drainProbed = [];
    const drainHarness = fakeHarness(drainEnv);
    const origDrainExists = drainHarness.commandExists;
    drainHarness.commandExists = async command => {
      drainProbed.push(command);
      return origDrainExists(command);
    };
    const drainReport = await runAutoUpdate(options(drainEnv, role, { drainOnly: true }), drainHarness);
    assert.equal(drainReport.ok, true);
    assert.equal(componentsByName(drainReport).bb.status, 'skipped_role');
    assert.deepEqual(drainReport.pending, []);
    assert.ok(!drainProbed.includes('bb'));
    assert.ok(!drainHarness.calls.some(([command]) => command === 'bb'));
  });
}

test('dirty darkfactory repository is skipped safely and never reset', async t => {
  const env = await fixture(t);
  const harness = fakeHarness(env, { dirty: true });
  const report = await runAutoUpdate(options(env, 'worker'), harness);
  const git = report.components.find(component => component.name === 'darkfactory');
  assert.equal(git.status, 'skipped_dirty');
  assert.equal(git.before, 'a'.repeat(40));
  assert.equal(git.after, git.before);
  const gitCalls = harness.calls.filter(([command]) => command === 'git').map(([, args]) => args.join(' '));
  assert.ok(!gitCalls.some(line => line.includes('fetch') || line.includes('pull') || line.includes('reset')));
});

test('one tool failure does not stop remaining updates; atomic state report is valid', async t => {
  const env = await fixture(t);
  const harness = fakeHarness(env, { failAgy: true });
  const report = await runAutoUpdate(options(env, 'hub'), harness);
  const byName = Object.fromEntries(report.components.map(component => [component.name, component]));
  assert.equal(report.status, 'partial_failure');
  assert.equal(report.ok, false);
  assert.equal(byName.agy.status, 'failed');
  assert.match(byName.agy.error, /agy failed/);
  assert.equal(byName.bb.status, 'updated');
  assert.equal(byName['bb-app'].status, 'updated');
  assert.equal(byName.pi.status, 'updated');
  assert.equal(byName.darkfactory.status, 'updated');
  assert.equal(byName.gitmark.status, 'updated');
  assert.ok(harness.calls.some(([command, args]) => command === 'systemctl' &&
    args.join(' ') === '--user restart bb-hub.service'));
  assert.ok(harness.calls.some(([command, args]) => command === 'systemctl' && args.includes('bb-hub.service')));
  const persistedRaw = await readFile(env.stateFile, 'utf8');
  const persisted = JSON.parse(persistedRaw);
  assert.equal(persisted.status, 'partial_failure');
  assert.equal(persisted.components.length, report.components.length);
  assert.equal((await stat(env.stateFile)).mode & 0o777, 0o600);
});

for (const [label, probe] of [
  ['returns true', async () => true],
  ['throws', async () => { throw new Error('active-work probe unavailable'); }],
]) {
  test(`hub bb-app install is deferred before any npm disk write when the active probe ${label}`, async t => {
    const env = await fixture(t);
    await rm(join(env.home, '.npm-global/lib/node_modules/@mariozechner/pi-coding-agent/package.json'), { force: true });
    const harness = fakeHarness(env);
    harness.checkActiveBusy = probe;
    const report = await runAutoUpdate(options(env, 'hub'), harness);
    const bbApp = componentsByName(report)['bb-app'];
    assert.equal(bbApp.status, 'deferred_busy');
    assert.equal(bbApp.before, '1.0.0');
    assert.equal(bbApp.after, bbApp.before);
    assert.equal(bbApp.restart, 'deferred_busy');
    assert.equal(bbApp.note, 'install deferred: active work detected before install');
    assert.ok(!harness.calls.some(([command, args]) => command === 'npm' && args[0] === 'install'));
    assert.ok(!harness.calls.some(([command, args]) => command === 'systemctl' && args.includes('restart')));
    const installed = JSON.parse(await readFile(join(env.home, '.npm-global/lib/node_modules/bb-app/package.json'), 'utf8'));
    assert.equal(installed.version, '1.0.0');
  });
}

test('pre-install bb-app deferral drains as an update rather than a restart-only obligation', async t => {
  const env = await fixture(t);
  let busy = true;
  const harness = fakeHarness(env, {
    processList: () => busy ? '123 /usr/local/bin/agy worker' : idleProcesses,
  });
  const seeded = await runAutoUpdate(options(env, 'hub'), harness);
  const seededBbApp = componentsByName(seeded)['bb-app'];
  assert.equal(seededBbApp.status, 'deferred_busy');
  assert.equal(seededBbApp.note, 'install deferred: active work detected before install');
  assert.equal((await readPendingQueue(env.pendingFile)).items['bb-app'].reason, 'deferred_busy');

  busy = false;
  const beforeDrain = harness.calls.length;
  const drained = await runAutoUpdate(options(env, 'hub', { drainOnly: true }), harness);
  assert.equal(drained.status, 'ok');
  assert.deepEqual(drained.pending, []);
  const bbApp = componentsByName(drained)['bb-app'];
  assert.equal(bbApp.status, 'updated');
  assert.equal(bbApp.before, '1.0.0');
  assert.equal(bbApp.after, '1.1.0');
  assert.equal(bbApp.restart, 'restarted');
  const drainCalls = harness.calls.slice(beforeDrain);
  assert.equal(drainCalls.filter(([command, args]) => command === 'npm' && args[0] === 'install' &&
    args.includes('bb-app@1.1.0')).length, 1);
  assert.equal(drainCalls.filter(([command, args]) => command === 'systemctl' &&
    args.join(' ') === '--user restart bb-hub.service').length, 1);
});

test('hub bb-app installs and restarts when the active probe is idle before and after install', async t => {
  const env = await fixture(t);
  const harness = fakeHarness(env);
  let activeProbes = 0;
  harness.checkActiveBusy = async () => { activeProbes += 1; return false; };
  const report = await runAutoUpdate(options(env, 'hub'), harness);
  const bbApp = componentsByName(report)['bb-app'];
  assert.equal(bbApp.status, 'updated');
  assert.equal(bbApp.restart, 'restarted');
  assert.equal(activeProbes, 2);
  assert.equal(harness.calls.filter(([command, args]) => command === 'npm' && args[0] === 'install' &&
    args.includes('bb-app@1.1.0')).length, 1);
  assert.equal(harness.calls.filter(([command, args]) => command === 'systemctl' &&
    args.join(' ') === '--user restart bb-hub.service').length, 1);
  assert.ok(harness.calls.some(([command, args]) => command === 'systemctl' && args.includes('restart') && args.includes('bb-hub.service')));
});

test('hub bb-app busy dry-run remains a dry-run plan without probing or mutating', async t => {
  const env = await fixture(t);
  const harness = fakeHarness(env);
  const probe = { calls: 0, busy: true };
  harness.checkActiveBusy = async () => {
    probe.calls += 1;
    return probe.busy;
  };
  const report = await runAutoUpdate(options(env, 'hub', { dryRun: true }), harness);
  const bbApp = componentsByName(report)['bb-app'];
  assert.equal(bbApp.status, 'dry_run');
  assert.equal(bbApp.before, '1.0.0');
  assert.equal(bbApp.after, bbApp.before);
  assert.ok(bbApp.planned.some(line => line.startsWith('npm install -g bb-app@1.1.0')));
  assert.ok(bbApp.planned.some(line => line.startsWith('systemctl --user restart')));
  assert.equal(probe.calls, 0);
  assert.ok(!harness.calls.some(([command, args]) => command === 'npm' && args[0] === 'install'));
  assert.ok(!harness.calls.some(([command, args]) => command === 'systemctl' && args.includes('restart')));
});

test('hub bb-app defense-in-depth defers restart when the probe becomes busy during install', async t => {
  const env = await fixture(t);
  let busy = false;
  const harness = fakeHarness(env);
  harness.checkActiveBusy = async () => busy;
  const originalRunner = harness.runner;
  harness.runner = async (command, args = [], runnerOptions = {}) => {
    const result = await originalRunner(command, args, runnerOptions);
    if (command === 'npm' && args[0] === 'install' && args.includes('bb-app@1.1.0')) busy = true;
    return result;
  };
  const report = await runAutoUpdate(options(env, 'hub'), harness);
  const bbApp = componentsByName(report)['bb-app'];
  assert.equal(bbApp.status, 'updated');
  assert.equal(bbApp.before, '1.0.0');
  assert.equal(bbApp.after, '1.1.0');
  assert.equal(bbApp.restart, 'deferred_busy');
  assert.match(bbApp.note, /active work detected after install/);
  assert.ok(!harness.calls.some(([command, args]) => command === 'systemctl' && args.includes('restart')));
});

test('busy flip after npm install defers bb-hub restart at the final gate', async t => {
  const env = await fixture(t);
  let busy = false;
  const harness = fakeHarness(env, {
    processList: () => busy ? '123 /usr/local/bin/agy worker' : idleProcesses,
  });
  const originalRunner = harness.runner;
  harness.runner = async (command, args = []) => {
    const result = await originalRunner(command, args);
    if (command === 'npm' && args[0] === 'install' && args[2] === 'bb-app@1.1.0') busy = true;
    return result;
  };
  const report = await runAutoUpdate(options(env, 'hub'), harness);
  const bbApp = report.components.find(component => component.name === 'bb-app');
  assert.equal(bbApp.status, 'updated');
  assert.equal(bbApp.restart, 'deferred_busy');
  assert.match(bbApp.note, /active work detected after install/);
  assert.ok(report.pending.includes('bb-app'));
  assert.ok(!harness.calls.some(([command, args]) => command === 'systemctl' && args.includes('restart')));
});

test('late process scan failure latches and blocks all remaining mutations', async t => {
  const env = await fixture(t);
  let failScans = false;
  const harness = fakeHarness(env, {
    processList: () => {
      if (failScans) throw new Error('scan unavailable');
      return idleProcesses;
    },
  });
  const originalRunner = harness.runner;
  harness.runner = async (command, args = [], runnerOptions = {}) => {
    const result = await originalRunner(command, args, runnerOptions);
    if (command === 'npm' && args[0] === 'install' && args[2] === 'bb-app@1.1.0') failScans = true;
    return result;
  };

  const report = await runAutoUpdate(options(env, 'hub', { force: true }), harness);
  const byName = componentsByName(report);
  for (const name of ['agy', 'bb']) assert.equal(byName[name].status, 'updated', name);
  assert.equal(byName['bb-app'].status, 'updated');
  assert.equal(byName['bb-app'].restart, 'deferred_busy');
  for (const name of ['pi', 'darkfactory', 'gitmark']) assert.equal(byName[name].status, 'deferred_busy', name);
  assert.equal(report.status, 'partial_deferred');
  assert.equal(report.busy, true);
  assert.deepEqual(report.busyProcesses, ['process_scan_unavailable']);
  assert.deepEqual(report.pending, ['bb-app', 'darkfactory', 'gitmark', 'pi']);
  assert.equal(harness.calls.filter(([command, args]) => command === 'npm' && args[0] === 'install' &&
    args.some(arg => arg.includes('pi-coding-agent'))).length, 0);
  assert.ok(!harness.calls.some(([command, args]) => command === 'git' &&
    (args.includes('fetch') || args.includes('pull') || args.includes('reset'))));
  assert.ok(!harness.calls.some(([command, args]) => command === 'python3' && args.includes('index')));
  assert.ok(!harness.calls.some(([command, args]) => command === 'systemctl' && args.includes('restart')));
});

test('scan-unavailable full run keeps bb-app update and restart obligations combined', async t => {
  const env = await fixture(t);
  let phase = 'seed';
  let installCompleted = false;
  const harness = fakeHarness(env, {
    processList: () => {
      if (phase === 'seed') return installCompleted ? '123 /usr/local/bin/agy worker' : idleProcesses;
      if (phase === 'unavailable') throw new Error('scan unavailable');
      return idleProcesses;
    },
  });
  const originalRunner = harness.runner;
  harness.runner = async (command, args = [], runnerOptions = {}) => {
    const result = await originalRunner(command, args, runnerOptions);
    if (command === 'npm' && args[0] === 'install' && args.includes('bb-app@1.1.0')) installCompleted = true;
    return result;
  };
  const seeded = await runAutoUpdate(options(env, 'hub'), harness);
  assert.deepEqual(seeded.pending, ['bb-app']);
  assert.equal((await readPendingQueue(env.pendingFile)).items['bb-app'].reason, 'restart_deferred_busy');

  phase = 'unavailable';
  const deferred = await runAutoUpdate(options(env, 'hub'), harness);
  assert.equal(deferred.status, 'deferred_busy');
  const queueAfterDeferral = await readPendingQueue(env.pendingFile);
  assert.equal(queueAfterDeferral.items['bb-app'].reason, 'update_and_restart_deferred_busy');

  phase = 'idle';
  const beforeDrain = harness.calls.length;
  const drained = await runAutoUpdate(options(env, 'hub', { drainOnly: true }), harness);
  assert.equal(drained.status, 'ok');
  assert.deepEqual(drained.pending, []);
  const drainCalls = harness.calls.slice(beforeDrain);
  assert.equal(drainCalls.filter(([command, args]) => command === 'npm' &&
    args.join(' ') === 'view bb-app version').length, 1);
  assert.equal(drainCalls.filter(([command, args]) => command === 'npm' && args[0] === 'install').length, 0);
  assert.equal(drainCalls.filter(([command, args]) => command === 'systemctl' &&
    args.join(' ') === '--user restart bb-hub.service').length, 1);
});

test('agent observed by the post-install rescan blocks its remaining update', async t => {
  const env = await fixture(t);
  let busy = null;
  const harness = fakeHarness(env, { processList: () => busy ?? idleProcesses });
  const originalRunner = harness.runner;
  harness.runner = async (command, args = [], runnerOptions = {}) => {
    const result = await originalRunner(command, args, runnerOptions);
    if (command === 'npm' && args[0] === 'install' && args[2] === 'bb-app@1.1.0') {
      busy = '123 /usr/local/bin/pi --print task';
    }
    return result;
  };

  const report = await runAutoUpdate(options(env, 'hub'), harness);
  const byName = componentsByName(report);
  assert.equal(report.busy, true);
  assert.deepEqual(findBusyProcesses(busy), [busy]);
  assert.deepEqual(report.busyProcesses, ['pi']);
  assert.equal(byName['bb-app'].status, 'updated');
  assert.equal(byName['bb-app'].restart, 'deferred_busy');
  assert.equal(byName.pi.status, 'deferred_busy');
  assert.equal(byName.darkfactory.status, 'updated');
  assert.equal(byName.gitmark.status, 'updated');
  assert.deepEqual(report.pending, ['bb-app', 'pi']);
  assert.ok(!harness.calls.some(([command, args]) => command === 'npm' && args[0] === 'install' &&
    args.some(arg => arg.includes('pi-coding-agent'))));
});

test('forced run still defers the bb-app install and restart while agents are active', async t => {
  const env = await fixture(t);
  const harness = fakeHarness(env, { processList: '123 /usr/local/bin/agy worker' });
  const report = await runAutoUpdate(options(env, 'hub', { force: true }), harness);
  assert.equal(report.busy, true);
  assert.equal(report.components.find(component => component.name === 'agy').status, 'updated');
  assert.equal(report.components.find(component => component.name === 'bb-app').status, 'deferred_busy');
  assert.ok(!harness.calls.some(([command, args]) => command === 'npm' && args[0] === 'install' &&
    args.some(arg => arg.startsWith('bb-app@'))));
  assert.ok(!harness.calls.some(([command]) => command === 'systemctl'));
});

test('systemd templates contain required unit, service and timer fields', async () => {
  const service = await readFile(new URL('./df-auto-update.service.in', import.meta.url), 'utf8');
  const timer = await readFile(new URL('./df-auto-update.timer.in', import.meta.url), 'utf8');
  for (const required of ['[Unit]', '[Service]', 'Type=oneshot', 'Nice=', 'IOSchedulingClass=idle', 'ExecStart=']) {
    assert.ok(service.includes(required), required);
  }
  for (const required of ['[Unit]', '[Timer]', 'OnCalendar=*-*-* 04:30:00', 'RandomizedDelaySec=900', 'Persistent=true']) {
    assert.ok(timer.includes(required), required);
  }
});

test('drain service and timer templates contain the required exact contract', async () => {
  const service = await readFile(new URL('./df-auto-update-drain.service.in', import.meta.url), 'utf8');
  const timer = await readFile(new URL('./df-auto-update-drain.timer.in', import.meta.url), 'utf8');
  const serviceLines = service.split('\n');
  for (const required of [
    '[Unit]',
    '[Service]',
    'Type=oneshot',
    'Nice=15',
    'IOSchedulingClass=idle',
    'NoNewPrivileges=true',
    'PrivateTmp=false',
    'WorkingDirectory=@REPO@',
    'ExecStart=@NODE@ @REPO@/ops/local/df-auto-update.mjs --role @ROLE@ --repo @REPO@ --state-file %h/.local/state/darkfactory/auto-update.json --drain-only @EXTRA_ARGS@',
  ]) {
    assert.ok(serviceLines.includes(required), required);
  }
  const timerLines = timer.split('\n');
  for (const required of [
    '[Unit]',
    '[Timer]',
    'OnBootSec=5min',
    'OnUnitActiveSec=5min',
    'AccuracySec=30s',
    'Unit=df-auto-update-drain.service',
    '[Install]',
    'WantedBy=timers.target',
  ]) {
    assert.ok(timerLines.includes(required), required);
  }
});

test('compareVersions: basic ordering, equality and range boundaries', () => {
  assert.equal(compareVersions('1.1.0', '1.0.0'), true);
  assert.equal(compareVersions('1.0.0', '1.1.0'), false);
  assert.equal(compareVersions('1.0.0', '1.0.0'), false);
  assert.equal(compareVersions('10.0.0', '9.9.9'), true);
  assert.equal(compareVersions('0.0.1', '0.0.0'), true);
  // Numeric components compare exactly beyond the 2^53 integer precision limit.
  assert.equal(compareVersions('1.2.9007199254740993', '1.2.9007199254740992'), true);
  assert.equal(compareVersions('1.2.9007199254740992', '1.2.9007199254740993'), false);
});

test('compareVersions: release outranks its prerelease, never downgrades', () => {
  // An installed prerelease must update to the released version (boundary).
  assert.equal(compareVersions('1.2.3', '1.2.3-beta'), true);
  assert.equal(compareVersions('1.2.3-beta', '1.2.3'), false);
  assert.equal(compareVersions('1.2.3-beta', '1.2.3-beta'), false);
  assert.equal(compareVersions('1.2.3-beta.2', '1.2.3-beta.1'), true);
  assert.equal(compareVersions('1.2.3-beta.1', '1.2.3-beta.2'), false);
  assert.equal(compareVersions('1.2.3-beta.10', '1.2.3-beta.2'), true);
  assert.equal(compareVersions('1.2.3-beta.2', '1.2.3-beta.10'), false);
  // Numeric identifiers rank below alphanumeric ones; fewer fields rank lower.
  assert.equal(compareVersions('1.2.3-alpha', '1.2.3-1'), true);
  assert.equal(compareVersions('1.2.3-1', '1.2.3-alpha'), false);
  assert.equal(compareVersions('1.2.3-alpha.1', '1.2.3-alpha'), true);
  assert.equal(compareVersions('1.2.3-alpha', '1.2.3-alpha.1'), false);
  // Build metadata does not affect precedence.
  assert.equal(compareVersions('1.2.3+build', '1.2.3'), false);
  assert.equal(compareVersions('1.2.3', '1.2.3+build'), false);
  assert.equal(compareVersions('1.2.3+b.2', '1.2.3+b.1'), false);
});

test('compareVersions: empty, minimal and null/undefined input never updates', () => {
  for (const bad of ['', ' ', 'v1.2.3', '1.2', '1.2.3.4', 'latest', '1.2.x', '1.2.3-']) {
    assert.equal(compareVersions(bad, '1.0.0'), false, JSON.stringify(bad));
    assert.equal(compareVersions('1.0.0', bad), false, JSON.stringify(bad));
  }
  for (const bad of [null, undefined, 0, 1.5, {}, [], false]) {
    assert.equal(compareVersions(bad, '1.0.0'), false, String(bad));
    assert.equal(compareVersions('1.0.0', bad), false, String(bad));
  }
});

test('compareVersions: leading zeros in numeric identifiers are invalid semver', () => {
  // Strict SemVer 2.0.0 forbids leading zeros in numeric identifiers.
  // Accepting '01' as equal to '1' would make distinct strings numerically
  // equal and terminate the prerelease comparison before later fields,
  // breaking the total order — such input is rejected instead (no update).
  for (const bad of ['1.2.3-01.2', '1.2.3-01.1', '1.2.3-01', '01.2.3', '1.02.3', '1.2.03']) {
    assert.equal(compareVersions(bad, '1.2.3-1.1'), false, JSON.stringify(bad));
    assert.equal(compareVersions('1.2.3-1.1', bad), false, JSON.stringify(bad));
    assert.equal(compareVersions(bad, bad), false, JSON.stringify(bad));
  }
  // Single zero is a valid numeric identifier; field count still decides.
  assert.equal(compareVersions('1.2.3-0.1', '1.2.3-0'), true);
  assert.equal(compareVersions('1.2.3-0', '1.2.3-0.1'), false);
  // Alphanumeric identifiers may contain leading zeros; numeric ranks lower.
  assert.equal(compareVersions('1.2.3-01a', '1.2.3-1'), true);
  assert.equal(compareVersions('1.2.3-1', '1.2.3-01a'), false);
  // Build metadata may contain leading zeros and never affects precedence.
  assert.equal(compareVersions('1.2.3+001', '1.2.3'), false);
  assert.equal(compareVersions('1.2.3', '1.2.3+001'), false);
});

test('installed prerelease npm package updates to the released version', async t => {
  const env = await fixture(t);
  await writeFile(join(env.home, '.npm-global/lib/node_modules/bb-app/package.json'),
    '{"version":"1.1.0-beta"}\n');
  const harness = fakeHarness(env);
  const report = await runAutoUpdate(options(env, 'hub'), harness);
  const bbApp = report.components.find(component => component.name === 'bb-app');
  assert.equal(bbApp.status, 'updated');
  assert.equal(bbApp.before, '1.1.0-beta');
  assert.equal(bbApp.after, '1.1.0');
  assert.ok(harness.calls.some(([command, args]) =>
    command === 'npm' && args[0] === 'install' && args.includes('bb-app@1.1.0')));
});

test('npm installs only the exact version returned by the preceding lookup', async t => {
  const env = await fixture(t);
  const harness = fakeHarness(env);
  await runAutoUpdate(options(env, 'hub'), harness);
  const prefix = join(env.home, '.npm-global');
  const npm = harness.calls.filter(([cmd]) => cmd === 'npm').map(([, args]) => args);
  assert.deepEqual(npm.filter(([op]) => op === 'view' || op === 'install'), [
    ['view', 'bb-app', 'version'],
    ['install', '-g', 'bb-app@1.1.0', '--prefix', prefix],
    ['view', '@mariozechner/pi-coding-agent', 'version'],
    ['install', '-g', '@mariozechner/pi-coding-agent@2.1.0', '--prefix', prefix],
  ]);
});

test('repeated invocation is idempotent: no reinstall when already current', async t => {
  const env = await fixture(t);
  const first = await runAutoUpdate(options(env, 'hub'), fakeHarness(env));
  assert.equal(first.components.find(component => component.name === 'bb-app').status, 'updated');
  assert.equal(first.components.find(component => component.name === 'pi').status, 'updated');

  const harness = fakeHarness(env);
  const second = await runAutoUpdate(options(env, 'hub'), harness);
  for (const name of ['bb-app', 'pi']) {
    assert.equal(second.components.find(component => component.name === name).status,
      'already_current', name);
  }
  assert.equal(harness.calls.filter(([command, args]) =>
    command === 'npm' && args[0] === 'install').length, 0);
  assert.equal(second.ok, true);
  const persisted = JSON.parse(await readFile(env.stateFile, 'utf8'));
  assert.equal(persisted.status, second.status);
});

test('concurrent invocations never share a tmp path and leave valid state', async t => {
  const env = await fixture(t);
  const [first, second] = await Promise.all([
    runAutoUpdate(options(env, 'hub'), fakeHarness(env)),
    runAutoUpdate(options(env, 'hub'), fakeHarness(env)),
  ]);
  assert.equal(first.ok, true);
  assert.equal(second.ok, true);
  const persisted = JSON.parse(await readFile(env.stateFile, 'utf8'));
  assert.equal(typeof persisted.timestamp, 'string');
  assert.equal(persisted.components.length, first.components.length);
  assert.equal((await stat(env.stateFile)).mode & 0o777, 0o600);
});

test('which/dhcpcd process lines do not defer updates', async t => {
  const env = await fixture(t);
  const harness = fakeHarness(env, { processList: '123 which node\n456 dhcpcd -q' });
  const report = await runAutoUpdate(options(env, 'hub'), harness);
  assert.equal(report.busy, false);
  assert.notEqual(report.status, 'deferred_busy');
  assert.ok(harness.calls.filter(isMutating).length > 0);
});

async function installCodexFixture(env, version = '0.177.3') {
  const root = join(env.home, '.npm-global/lib/node_modules/@openai/codex');
  await mkdir(root, { recursive: true });
  const file = join(root, 'package.json');
  await writeFile(file, JSON.stringify({ version }));
  return file;
}

async function seedQueue(env, names, reason = 'deferred_busy') {
  const items = Object.fromEntries(names.map(name => [name, { reason, queuedAt: '2026-01-01T00:00:00.000Z' }]));
  await mkdir(dirname(env.pendingFile), { recursive: true });
  await writeFile(env.pendingFile, JSON.stringify({ version: 1, items }));
}

test('retired components are absent from a full pass and pruned from mixed and retired-only queues', async t => {
  const env = await fixture(t);
  const deps = fakeHarness(env);
  const full = await runAutoUpdate(options(env, 'worker'), deps);
  for (const name of retiredToolNames) assert.ok(!Object.hasOwn(componentsByName(full), name));
  const drain = () => runAutoUpdate(options(env, 'worker', { drainOnly: true }), deps);
  await seedQueue(env, [...retiredToolNames, 'agy']);
  const mixed = await drain();
  assert.equal(mixed.ok, true);
  assert.deepEqual(mixed.components.map(row => row.name), ['agy']);
  assert.deepEqual((await readPendingQueue(env.pendingFile)).items, {});
  await seedQueue(env, retiredToolNames);
  const before = await fileSnapshot(env.pendingFile);
  deps.calls.length = 0;
  await runAutoUpdate(options(env, 'worker', { dryRun: true, drainOnly: true }), deps);
  assert.deepEqual(await fileSnapshot(env.pendingFile), before);
  assert.equal((await drain()).status, 'noop_empty_queue');
  assert.deepEqual((await readPendingQueue(env.pendingFile)).items, {});
  assert.deepEqual(deps.calls, []);
});

test('queue migration does not forgive unknown keys, corrupt JSON, invalid envelopes or broken active items', async t => {
  const env = await fixture(t);
  const deps = fakeHarness(env);
  await seedQueue(env, [...retiredToolNames, 'unrecognized']);
  for (const raw of [await readFile(env.pendingFile, 'utf8'), '{bad', '[]', '{"version":2,"items":{}}',
    '{"version":1,"items":[]}', '{"version":1,"items":{"agy":{}}}']) {
    await writeFile(env.pendingFile, raw);
    const result = await runAutoUpdate(options(env, 'worker'), deps);
    assert.equal(result.ok, false);
    assert.equal(result.error, 'pending_file_invalid');
    assert.equal(await readFile(env.pendingFile, 'utf8'), raw);
  }
  assert.deepEqual(deps.calls, []);
});

const ok = (stdout = '') => ({ code: 0, stdout, stderr: '' });
const colabName = 'google-colab-cli';
const colabUpgrade = 'uv tool upgrade google-colab-cli';
const cliUpgrades = { 'uv self update': 'uv', 'rclone selfupdate': 'rclone', 'yt-dlp -U': 'yt-dlp',
  'uv tool upgrade yt-dlp': 'yt-dlp', [colabUpgrade]: colabName };

function cliHarness(env, { commands = ['agy', 'python3', 'uv', 'colab', 'yt-dlp', 'rclone'],
  processList = daemons, managedYt = false, managedColab = true, responses = {} } = {}) {
  const deps = fakeHarness(env, { commands, processList });
  const original = deps.runner;
  const upgraded = new Set();
  deps.resolveBinary = name => join(env.home, '.local/bin', name);
  deps.isWritable = () => true;
  deps.runner = async (cmd, args, opts) => {
    const line = [cmd, ...args].join(' ');
    if (line === 'npm view @openai/codex version') return ok('0.177.4');
    if (cmd.endsWith('/bin/codex') && args[0] === '--version') return ok('codex 0.177.4');
    if (!['colab', 'uv', 'rclone', 'yt-dlp'].includes(cmd)) return original(cmd, args, opts);
    deps.calls.push([cmd, args, opts]);
    if (Object.hasOwn(responses, line)) {
      const response = responses[line];
      return typeof response === 'function' ? response(upgraded) : response;
    }
    if (line === 'uv tool list') return ok([
      managedColab ? `google-colab-cli v${upgraded.has(colabName) ? '0.8.1' : '0.8.0'}\n- colab` : '',
      managedYt ? 'yt-dlp v2026.12.01\n- yt-dlp' : '',
    ].join('\n'));
    if (line === 'colab usage') return { ...ok('warning: check environment'), stderr: 'note\r\n Active assignments: 0\r\n' };
    if (line === 'colab --help') return ok('usage');
    if (cmd !== 'colab' && args[0] === '--version') return ok(upgraded.has(cmd) ? '1.2.4' : '1.2.3');
    if (Object.hasOwn(cliUpgrades, line)) {
      upgraded.add(cliUpgrades[line]);
      return ok();
    }
    throw Error(`unexpected command: ${line}`);
  };
  return deps;
}

test('always-on Herdr daemons allow all unrelated tools, including managed Codex and writable CLIs', async t => {
  const env = await fixture(t);
  await installCodexFixture(env);
  const deps = cliHarness(env);
  const report = await runAutoUpdate(options(env, 'worker'), deps);
  assert.equal(report.ok, true);
  assert.deepEqual(report.busyProcesses, []);
  assert.deepEqual(report.pending, []);
  const rows = componentsByName(report);
  for (const name of ['@openai/codex', 'agy', 'pi', 'darkfactory', 'gitmark', 'uv', 'rclone', 'yt-dlp', colabName]) {
    assert.equal(rows[name].status, 'updated', name);
  }
  const calls = deps.calls.filter(([cmd]) => ['colab', 'uv', 'rclone', 'yt-dlp'].includes(cmd));
  assert.deepEqual(commandLines(calls), [
    'uv --version', 'uv self update', 'uv --version',
    'rclone --version', 'rclone selfupdate', 'rclone --version',
    'yt-dlp --version', 'uv tool list', 'yt-dlp -U', 'yt-dlp --version',
    'uv tool list', 'colab usage', colabUpgrade, 'uv tool list', 'colab --help',
  ]);
  for (const [cmd, args, opts] of calls) {
    if (cmd === 'colab') assert.equal(opts.timeoutMs, args[0] === 'usage' ? 20_000 : 15_000);
    if (isMutating([cmd, args])) assert.equal(opts.timeoutMs, 10 * 60_000);
  }
  assert.deepEqual([rows[colabName].before, rows[colabName].after], ['0.8.0', '0.8.1']);
  const repeat = await runAutoUpdate(options(env, 'worker'), deps);
  assert.equal(componentsByName(repeat)[colabName].status, 'already_current');
});

for (const [line, pending] of [
  ['python /tools/colab exec', [colabName]], ['uv tool upgrade another', [colabName, 'uv', 'yt-dlp']],
  ['/usr/bin/rclone sync', ['rclone']], ['python3 /bin/yt-dlp media', ['yt-dlp']],
  ['', [colabName, 'rclone', 'uv', 'yt-dlp']],
]) {
  test(`CLI process guards cannot be forced past ${line || 'an unavailable process list'}`, async t => {
    const env = await fixture(t);
    const deps = cliHarness(env, { processList: line, managedYt: true });
    const names = ['uv', 'rclone', 'yt-dlp', colabName];
    await seedQueue(env, names);
    const report = await runAutoUpdate(options(env, 'worker', { drainOnly: true, force: true }), deps);
    assert.deepEqual(report.pending, pending);
    for (const name of names) {
      assert.equal(componentsByName(report)[name].status, pending.includes(name) ? 'deferred_busy' : 'updated', name);
    }
    for (const cmd of commandLines(deps.calls.filter(isMutating))) assert.ok(!pending.includes(cliUpgrades[cmd]));
    if (pending.includes(colabName)) assert.ok(!commandLines(deps.calls).includes('colab usage'));
    if (!line) assert.deepEqual(report.busyProcesses, ['process_scan_unavailable']);
  });
}

for (const [label, usage] of [
  ['active GPU', ok('Active assignments: 1')], ['unverified', ok('No information')],
  ['nonzero exit', { code: 1, stdout: 'Active assignments: 0' }],
  ['timeout', () => { throw Error('timed out'); }], ['partial count', ok('Active assignments: 0.5')],
  ['conflicting counts', { ...ok('Active assignments: 0'), stderr: 'Active assignments: 2' }],
  ['a prefixed warning', { ...ok('Active assignments: 0'), stderr: 'WARNING: Active assignments: 1' }],
]) {
  test(`Colab fails closed on ${label} even in forced mode`, async t => {
    const env = await fixture(t);
    const deps = cliHarness(env, { responses: { 'colab usage': usage } });
    await seedQueue(env, [colabName]);
    const report = await runAutoUpdate(options(env, 'worker', { force: true, drainOnly: true }), deps);
    const [row] = report.components;
    assert.equal(row.status, 'deferred_busy');
    assert.equal(row.note, 'colab_active_or_unverified');
    assert.equal(row.before, '0.8.0');
    assert.equal(row.after, row.before);
    assert.deepEqual(report.pending, [colabName]);
    assert.deepEqual(commandLines(deps.calls), ['uv tool list', 'colab usage']);
  });
}

test('a uv process starting during Colab usage blocks the upgrade despite the zero count', async t => {
  const env = await fixture(t);
  let busy = false;
  const deps = cliHarness(env, {
    processList: () => busy ? 'uv tool install another' : daemons,
    responses: { 'colab usage': () => { busy = true; return ok('Active assignments: 0'); } },
  });
  await seedQueue(env, [colabName]);
  const report = await runAutoUpdate(options(env, 'worker', { drainOnly: true }), deps);
  assert.equal(report.components[0].status, 'deferred_busy');
  assert.deepEqual(report.busyProcesses, ['uv']);
  assert.deepEqual(report.pending, [colabName]);
  assert.ok(!deps.calls.some(isMutating));
});

test('CLI dry-run proves Colab is idle, plans exact upgrades and smoke commands without executing them', async t => {
  const env = await fixture(t);
  const deps = cliHarness(env, { managedYt: true, responses: { 'colab usage': ok('Warning\nACTIVE ASSIGNMENTS: 0') } });
  const rows = componentsByName(await runAutoUpdate(options(env, 'worker', { dryRun: true }), deps));
  assert.deepEqual(rows[colabName].planned, [colabUpgrade, 'colab --help']);
  assert.deepEqual(rows.uv.planned, ['uv self update', 'uv --version']);
  assert.deepEqual(rows.rclone.planned, ['rclone selfupdate', 'rclone --version']);
  assert.deepEqual(rows['yt-dlp'].planned, ['uv tool upgrade yt-dlp', 'yt-dlp --version']);
  assert.ok(!deps.calls.some(isMutating));
});

for (const [commands, status] of [
  [[], 'skipped_missing'], [['colab'], 'skipped_unmanaged'], [['colab', 'uv'], 'skipped_unmanaged'],
]) {
  test(`Colab without a managed install resolves the queue (${commands.join(', ') || 'missing'})`, async t => {
    const env = await fixture(t);
    await seedQueue(env, [colabName]);
    const deps = cliHarness(env, { commands, managedColab: false });
    const report = await runAutoUpdate(options(env, 'worker', { drainOnly: true }), deps);
    assert.equal(report.components[0].status, status);
    assert.deepEqual(report.pending, []);
    assert.equal(report.ok, true);
    assert.ok(!deps.calls.some(([cmd]) => cmd === 'colab'));
  });
}

test('read-only binaries or parents are resolved system installs, never elevated or left pending', async t => {
  const env = await fixture(t);
  const names = ['uv', 'rclone', 'yt-dlp'];
  await seedQueue(env, names);
  const deps = cliHarness(env);
  deps.resolveBinary = name => `/usr/bin/${name}`;
  deps.isWritable = path => path !== '/usr/bin' && path !== '/usr/bin/rclone';
  const report = await runAutoUpdate(options(env, 'worker', { drainOnly: true }), deps);
  assert.equal(report.ok, true);
  assert.equal(report.status, 'ok');
  assert.deepEqual(report.pending, []);
  for (const row of report.components) {
    assert.equal(row.status, 'skipped_system_managed');
    assert.equal(row.before, '1.2.3');
    assert.equal(row.after, row.before);
  }
  assert.deepEqual(commandLines(deps.calls), names.map(name => `${name} --version`));
});

test('yt-dlp follows PATH symlinks to the uv tool, even if it is missing from the list', async t => {
  const env = await fixture(t);
  const bin = join(env.home, '.local/bin');
  const target = join(env.home, '.local/share/uv/tools/yt-dlp/bin/yt-dlp');
  await mkdir(bin, { recursive: true });
  await mkdir(dirname(target), { recursive: true });
  await writeFile(target, '#!/bin/sh\n', { mode: 0o755 });
  await symlink(target, join(bin, 'yt-dlp'));
  const deps = cliHarness(env);
  deps.env.PATH = bin;
  delete deps.resolveBinary;
  delete deps.isWritable;
  await seedQueue(env, ['yt-dlp']);
  const report = await runAutoUpdate(options(env, 'worker', { drainOnly: true }), deps);
  assert.equal(report.components[0].status, 'updated');
  assert.deepEqual(commandLines(deps.calls), ['yt-dlp --version', 'uv tool upgrade yt-dlp', 'yt-dlp --version']);
});

test('a failed uv list is advisory for standalone yt-dlp and pinned Colab, not for unpinned Colab', async t => {
  const env = await fixture(t);
  const deps = cliHarness(env, { responses: { 'uv tool list': { code: 1, stderr: 'unavailable' } } });
  const pinsFile = join(env.root, 'pins.json');
  await writeFile(pinsFile, JSON.stringify({ [colabName]: '0.8.0' }));
  await seedQueue(env, ['yt-dlp', colabName]);
  const report = await runAutoUpdate(options(env, 'worker', { drainOnly: true, pinsFile }), deps);
  assert.equal(report.ok, true);
  const rows = componentsByName(report);
  assert.equal(rows['yt-dlp'].status, 'updated');
  assert.equal(rows[colabName].status, 'pinned');
  assert.equal(rows[colabName].pinnedVersion, '0.8.0');
  assert.equal(rows[colabName].before, null);
  assert.deepEqual(report.pending, []);
  assert.deepEqual(commandLines(deps.calls), ['yt-dlp --version', 'uv tool list', 'yt-dlp -U', 'yt-dlp --version', 'uv tool list']);
  await seedQueue(env, [colabName]);
  const retry = await runAutoUpdate(options(env, 'worker', { drainOnly: true }), deps);
  assert.equal(retry.components[0].status, 'failed');
  assert.deepEqual(retry.pending, [colabName]);
});

test('one network failure does not stop subsequent base CLIs or a listed uv tool', async t => {
  const env = await fixture(t);
  const deps = cliHarness(env, { managedYt: true, responses: { 'uv self update': () => { throw Error('offline'); } } });
  const report = await runAutoUpdate(options(env, 'worker'), deps);
  const rows = componentsByName(report);
  assert.equal(report.status, 'partial_failure');
  assert.equal(report.ok, false);
  assert.equal(rows.uv.status, 'failed');
  assert.match(rows.uv.error, /offline/);
  for (const name of ['rclone', 'yt-dlp', colabName]) assert.equal(rows[name].status, 'updated');
  assert.ok(commandLines(deps.calls).includes('uv tool upgrade yt-dlp'));
  assert.ok(!commandLines(deps.calls).includes('yt-dlp -U'));
});

test('failed CLI smoke checks or lost post-upgrade version are not successful updates', async t => {
  const env = await fixture(t);
  const deps = cliHarness(env, { responses: {
    'colab --help': { code: 1, stderr: 'broken help' },
    'rclone --version': updated => updated.has('rclone') ? { code: 1 } : ok('1.0.0'),
    'yt-dlp -U': { code: 1, stderr: 'offline' },
  } });
  const report = await runAutoUpdate(options(env, 'worker'), deps);
  const rows = componentsByName(report);
  assert.equal(report.ok, false);
  assert.equal(rows.uv.status, 'updated');
  for (const name of [colabName, 'rclone', 'yt-dlp']) assert.equal(rows[name].status, 'failed');
  assert.equal(rows[colabName].after, '0.8.1');
  assert.match(rows[colabName].error, /broken help/);
  await seedQueue(env, [colabName]);
  const lost = cliHarness(env, { responses: { 'uv tool list': updated => ok(updated.has(colabName) ? '' : 'google-colab-cli 0.8.0') } });
  const retry = await runAutoUpdate(options(env, 'worker', { drainOnly: true }), lost);
  assert.equal(retry.components[0].status, 'failed');
  assert.deepEqual(retry.pending, [colabName]);
});

test('default pins precede process, GPU and write checks and clear prior obligations without installing', async t => {
  const env = await fixture(t);
  const dir = join(env.home, '.config/darkfactory');
  await mkdir(dir, { recursive: true });
  const pins = { [colabName]: { version: '0.8.0', reason: 'GPU compatibility' }, uv: '1.2.2', 'yt-dlp': 'hold',
    rclone: '1.2.3', pi: '2.0.0', agy: '1', darkfactory: 'ref', gitmark: 'index', '@openai/codex': '0.177.3' };
  await installCodexFixture(env);
  await seedQueue(env, Object.keys(pins));
  await writeFile(join(dir, 'auto-update-pins.json'), JSON.stringify(pins));
  const deps = cliHarness(env, { processList: 'uv tool run job\ncolab exec\npi\nagy\ngit fetch' });
  deps.isWritable = () => { throw Error('pins must precede write checks'); };
  const report = await runAutoUpdate(options(env, 'worker', { drainOnly: true }), deps);
  assert.equal(report.ok, true);
  assert.deepEqual(report.pending, []);
  assert.deepEqual((await readPendingQueue(env.pendingFile)).items, {});
  for (const row of report.components) {
    assert.equal(row.status, 'pinned', row.name);
    assert.equal(row.before, row.after);
    assert.ok(row.before);
    assert.equal(row.pinnedVersion, pins[row.name].version ?? pins[row.name]);
  }
  const rows = componentsByName(report);
  assert.equal(rows[colabName].before, '0.8.0');
  assert.equal(rows[colabName].pinReason, 'GPU compatibility');
  assert.equal(rows.uv.before, '1.2.3');
  assert.equal(rows.uv.pinReason, undefined);
  assert.ok(!deps.calls.some(isMutating));
  assert.ok(!deps.calls.some(([cmd]) => cmd === 'colab'));
});

test('pins-file CLI and options override the environment; relative and conflicting paths are rejected', async t => {
  const env = await fixture(t);
  const deps = cliHarness(env);
  deps.env.DF_AUTO_UPDATE_PINS = join(env.root, 'environment.json');
  await writeFile(deps.env.DF_AUTO_UPDATE_PINS, '{"uv":"env"}');
  const override = join(env.root, 'override.json');
  await writeFile(override, '{"uv":{"version":"cli"}}');
  const cli = parseCli(['--role', 'worker', '--pins-file', override]);
  assert.equal(normalizeOptions(cli, deps).pinsFile, override);
  const base = options(env, 'worker', { drainOnly: true });
  for (const [extra, expected] of [[{}, 'env'], [{ pinsFile: cli.pinsFile }, 'cli']]) {
    await seedQueue(env, ['uv']);
    const report = await runAutoUpdate({ ...base, ...extra }, deps);
    assert.equal(report.components[0].pinnedVersion, expected);
  }
  for (const pinsFile of ['relative', env.stateFile, env.pendingFile]) {
    assert.throws(() => normalizeOptions({ ...base, pinsFile }, deps), /pins-file/);
  }
});

test('a dangling pins symlink is not a missing optional file and blocks updates before scanning', async t => {
  const env = await fixture(t);
  const pinsFile = join(env.root, 'pins.json');
  await symlink('missing-target.json', pinsFile);
  await seedQueue(env, ['uv']);
  const queue = await fileSnapshot(env.pendingFile);
  let scans = 0;
  const deps = cliHarness(env, { processList: () => { scans++; return idleProcesses; } });
  const report = await runAutoUpdate(options(env, 'worker', { pinsFile, force: true }), deps);
  assert.equal(report.ok, false);
  assert.equal(report.error, 'pins_file_invalid');
  assert.equal(scans, 0);
  assert.deepEqual(deps.calls, []);
  assert.deepEqual(await fileSnapshot(env.pendingFile), queue);
  assert.equal((await fileSnapshot(env.stateFile)).exists, false);
});

test('invalid pins fail the whole pass before scans or updates, preserving queue and state', async t => {
  const env = await fixture(t);
  await seedQueue(env, ['uv']);
  const queue = await fileSnapshot(env.pendingFile);
  const pinsFile = join(env.root, 'pins.json');
  const deps = cliHarness(env);
  let scans = 0;
  deps.processList = () => { scans++; return idleProcesses; };
  for (const raw of ['{', '', '[]', 'null', '{"unknown":"1"}', '{"uv":false}', '{"uv":" "}',
    '{"uv":{"reason":"hold"}}', '{"uv":{"version":"1","reason":7}}', '{"uv":{"version":"1","extra":true}}']) {
    await writeFile(pinsFile, raw);
    const report = await runAutoUpdate(options(env, 'worker', { pinsFile }), deps);
    assert.equal(report.ok, false, raw);
    assert.equal(report.status, 'partial_failure');
    assert.equal(report.error, 'pins_file_invalid');
    assert.deepEqual(report.components, []);
  }
  assert.deepEqual(await fileSnapshot(env.pendingFile), queue);
  await seedQueue(env, []);
  const empty = await runAutoUpdate(options(env, 'worker', { pinsFile, drainOnly: true }), deps);
  assert.equal(empty.error, 'pins_file_invalid');
  assert.equal(scans, 0);
  assert.deepEqual(deps.calls, []);
  assert.equal((await fileSnapshot(env.stateFile)).exists, false);
});

const noWorkers = ok(JSON.stringify({ hidden_finished: 30, terminals: [
  { state: 'live', agent: 'bash' }, { state: 'live', status: 'done' },
] }));
const working = ok(JSON.stringify({ terminals: [{ status: 'done' }, { address: 't4gk', status: 'working' }] }));
const activeUnit = 'systemctl --user is-active --quiet herdr-core.service';
const restartUnit = 'systemctl --user restart herdr-core.service';

function herdrHarness(env, { list = () => noWorkers, active = true, restart = () => ok() } = {}) {
  const deps = fakeHarness(env, { processList: daemons, commands: ['hc', 'herdr-app', 'hex'] });
  const original = deps.runner;
  let version = '1.2.2', app = '1.2.2';
  deps.radarRunner = async (cmd, args) => {
    if (cmd === 'curl') return ok('{"version":"1.2.3"}');
    if (cmd === 'hc' && args[0] === '--version') return ok(`hc ${version}`);
    return { code: 127 };
  };
  deps.runner = async (cmd, args, opts) => {
    if (!['hc', 'herdr-app', 'hex', 'systemctl'].includes(cmd)) return original(cmd, args, opts);
    deps.calls.push([cmd, args, opts]);
    switch ([cmd, ...args].join(' ')) {
      case 'hc ls --json': return list(version);
      case 'hc --version': return ok(`hc ${version}`);
      case 'hc update': version = '1.2.3'; return ok();
      case 'herdr-app --version': return ok(app);
      case 'herdr-app update': app = '1.2.3'; return ok();
      case 'hex models list': return ok('gigaam_v4\n');
      case activeUnit: return active ? ok() : { code: 3 };
      case restartUnit: return restart();
      default: throw Error('unexpected Herdr command');
    }
  };
  return deps;
}

test('process scan failure blocks Herdr and Codex even with an idle terminal probe', async t => {
  const env = await fixture(t);
  await installCodexFixture(env);
  const deps = herdrHarness(env);
  deps.processList = () => { throw Error('ps failed'); };
  const report = await runAutoUpdate(options(env, 'worker', { force: true }), deps);
  assert.deepEqual(report.busyProcesses, ['process_scan_unavailable']);
  assert.deepEqual(report.pending, ['@openai/codex', 'darkfactory', 'herdr-app', 'herdr-core', 'pi']);
  assert.ok(!deps.calls.some(isMutating));
});

test('pins cancel Herdr and bb-app restart debt without an update or restart', async t => {
  const env = await fixture(t);
  const deps = herdrHarness(env);
  const pinsFile = join(env.root, 'pins.json');
  const pins = { 'herdr-core': '1.2.2', 'herdr-app': '1.2.2', 'bb-app': '1.0.0' };
  await writeFile(pinsFile, JSON.stringify(pins));
  await seedQueue(env, Object.keys(pins), 'restart_deferred_busy');
  const report = await runAutoUpdate(options(env, 'hub', { drainOnly: true, pinsFile }), deps);
  assert.deepEqual(report.pending, []);
  assert.equal(report.components.length, 3);
  for (const row of report.components) {
    assert.equal(row.status, 'pinned');
    assert.equal(row.before, pins[row.name]);
    assert.equal(row.after, row.before);
  }
  assert.ok(!deps.calls.some(isMutating));
});

test('npm-managed Herdr rechecks workers after the registry lookup, before writing to disk', async t => {
  const env = await fixture(t);
  const root = join(env.home, '.npm-global/lib/node_modules/herdr-app');
  await mkdir(root, { recursive: true });
  await writeFile(join(root, 'package.json'), '{"version":"1.2.2"}');
  await seedQueue(env, ['herdr-app']);
  let workers = noWorkers;
  const deps = herdrHarness(env, { list: () => workers });
  const original = deps.runner;
  deps.runner = (cmd, args, opts) => {
    if (cmd === 'npm' && args.join(' ') === 'view herdr-app version') {
      workers = working;
      return ok('1.2.3');
    }
    return original(cmd, args, opts);
  };
  const report = await runAutoUpdate(options(env, 'worker', { drainOnly: true }), deps);
  assert.equal(report.components[0].status, 'deferred_busy');
  assert.deepEqual(report.pending, ['herdr-app']);
  assert.deepEqual(commandLines(deps.calls), ['hc ls --json', 'hc ls --json']);
});

for (const [label, list] of [
  ['working tab', () => working], ['nonzero exit', () => ({ ...noWorkers, code: 1 })],
  ['malformed JSON', () => ok('{')], ['invalid envelope', () => ok('{"terminals":{}}')],
  ['timeout', () => { throw Error('timeout'); }],
]) {
  test(`Herdr fails closed on ${label} even with --force, without blocking Pi or leaking tabs`, async t => {
    const env = await fixture(t);
    const deps = herdrHarness(env, { list });
    const report = await runAutoUpdate(options(env, 'worker', { force: true }), deps);
    const rows = componentsByName(report);
    assert.equal(rows['herdr-core'].status, 'deferred_busy');
    assert.equal(rows['herdr-app'].status, 'deferred_busy');
    assert.equal(rows.pi.status, 'updated');
    assert.deepEqual(report.pending, ['herdr-app', 'herdr-core']);
    assert.deepEqual(report.busyProcesses, ['herdr-workers']);
    assert.doesNotMatch(JSON.stringify(report), /t4gk/);
    assert.ok(!commandLines(deps.calls).some(line => ['hc update', 'herdr-app update', restartUnit].includes(line)));
  });
}

for (const active of [true, false]) {
  test(`idle live tabs allow Herdr updates, recheck only an active service (active=${active})`, async t => {
    const env = await fixture(t);
    const deps = herdrHarness(env, { active });
    const report = await runAutoUpdate(options(env, 'laptop'), deps);
    const rows = componentsByName(report);
    assert.equal(report.ok, true);
    assert.equal(report.busy, false);
    assert.equal(rows['herdr-core'].status, 'updated');
    assert.equal(rows['herdr-core'].restart, active ? 'restarted' : undefined);
    assert.equal(rows['herdr-app'].status, 'updated');
    assert.equal(rows.hex.available, true);
    const calls = commandLines(deps.calls).filter(line => /^(hc |systemctl |hex )/.test(line));
    assert.deepEqual(calls, ['hc ls --json', 'hc update', 'hc --version', activeUnit,
      ...(active ? ['hc ls --json', restartUnit] : []), 'hc ls --json', 'hex models list']);
    for (const [cmd, args, opts] of deps.calls) {
      if (cmd === 'hc' && args[0] === 'ls') assert.equal(opts.timeoutMs, 10_000);
    }
  });
}

for (const [label, result] of [['new worker', working], ['unverifiable tabs', ok('null')]]) {
  test(`Herdr restart debt survives ${label} and drains exactly once without another upgrade`, async t => {
    const env = await fixture(t);
    let idle = false;
    const deps = herdrHarness(env, { list: version => version === '1.2.2' || idle ? noWorkers : result });
    await seedQueue(env, ['herdr-core']);
    const drain = extra => runAutoUpdate(options(env, 'worker', { drainOnly: true, ...extra }), deps);
    const first = await drain();
    assert.equal(first.components[0].status, 'updated');
    assert.equal(first.components[0].restart, 'deferred_busy');
    assert.deepEqual(first.busyProcesses, ['herdr-workers']);
    assert.deepEqual(first.pending, ['herdr-core']);
    const debt = (await readPendingQueue(env.pendingFile)).items['herdr-core'];
    assert.equal(debt.reason, 'restart_deferred_busy');
    assert.equal((await drain()).components[0].restart, 'deferred_busy');
    deps.processList = '';
    assert.equal((await drain({ force: true })).components[0].status, 'deferred_busy');
    assert.deepEqual((await readPendingQueue(env.pendingFile)).items['herdr-core'], debt);
    deps.processList = daemons;
    idle = true;
    assert.deepEqual((await drain({ dryRun: true })).components[0].planned, [restartUnit]);
    assert.ok(!commandLines(deps.calls).includes(restartUnit));
    const drained = await drain();
    assert.equal(drained.components[0].restart, 'restarted');
    assert.deepEqual(drained.pending, []);
    assert.equal((await drain()).status, 'noop_empty_queue');
    assert.deepEqual(commandLines(deps.calls.filter(isMutating)), ['hc update', restartUnit]);
  });
}

test('a failed Herdr restart is retried; an intervening full busy pass retains both obligations', async t => {
  const env = await fixture(t);
  let failed = true;
  const deps = herdrHarness(env, { restart: () => failed ? { code: 1 } : ok() });
  const initial = await runAutoUpdate(options(env, 'worker'), deps);
  assert.equal(initial.ok, false);
  assert.equal(componentsByName(initial)['herdr-core'].restart, 'failed');
  deps.checkHerdrBusy = () => true;
  await runAutoUpdate(options(env, 'worker'), deps);
  const queue = await readPendingQueue(env.pendingFile);
  assert.equal(queue.items['herdr-core'].reason, 'update_and_restart_deferred_busy');
  failed = false;
  deps.checkHerdrBusy = () => false;
  const drained = await runAutoUpdate(options(env, 'worker', { drainOnly: true }), deps);
  assert.equal(componentsByName(drained)['herdr-core'].restart, 'restarted');
  assert.deepEqual(drained.pending, []);
  assert.equal(commandLines(deps.calls).filter(line => line === 'hc update').length, 1);
});

test('updater records over a retired radar baseline but rejects an unrecognized tool without replacing state', async t => {
  const env = await fixture(t);
  const deps = fakeHarness(env);
  const dir = join(dirname(env.stateFile), 'radars');
  await mkdir(dir, { recursive: true });
  const state = join(dir, 'tool-snapshots.json');
  const actions = join(dir, 'action-proposals.json');
  const tools = Object.fromEntries(retiredToolNames.map(tool => [tool, {
    tool, installed: '1.0.0', latest: '1.1.0', probes: {}, unavailable: [],
  }]));
  const legacy = { schema: 'df.tool-snapshot.v1', language: 'en', observedAt: '2026-12-01T00:00:00.000Z', tools };
  await writeFile(state, JSON.stringify(legacy));
  await writeFile(actions, JSON.stringify(retiredToolNames.map(tool => ({ id: tool, tool, source: 'DF-TOOL-RADAR-01' }))));
  const run = () => runAutoUpdate(options(env, 'worker'), deps);
  const report = await run();
  assert.equal(report.radar.status, 'recorded');
  assert.equal(report.ok, true);
  const saved = JSON.parse(await readFile(state));
  assert.deepEqual(Object.keys(saved.tools).sort(), ['agy', 'pi']);
  assert.deepEqual(JSON.parse(await readFile(actions)).map(row => row.tool), ['pi']);
  legacy.tools.unknown = { ...tools[retiredToolNames[0]], tool: 'unknown' };
  await writeFile(state, JSON.stringify(legacy));
  const failed = await run();
  assert.equal(failed.radar.status, 'failed');
  assert.equal(failed.ok, false);
  assert.deepEqual(JSON.parse(await readFile(state)), legacy);
});

test('busy and forced hosts report core and Codex 0.x lag without installing or duplicating proposals', async t => {
  const env = await fixture(t);
  const ordered = [];
  await installCodexFixture(env);
  const deps = fakeHarness(env, { commands: ['hc'], processList: '/bin/codex exec' });
  deps.checkHerdrBusy = () => true;
  const ok = stdout => ({ code: 0, stdout });
  deps.radarRunner = async (cmd, args) => {
    if (cmd === 'curl') return ok('{"version":"0.2.0"}');
    if (cmd === 'npm' && args[1] === '@openai/codex') return ok('0.179.0');
    if (cmd === 'hc' && args[0] === '--version') return ok('hc 0.1.23');
    return { code: 127 };
  };
  for (const force of [false, true]) {
    const report = await runAutoUpdate(options(env, 'worker', { force }), deps);
    const byName = componentsByName(report);
    for (const [tool, current, latest, minorLag] of [
      ['@openai/codex', '0.177.3', '0.179.0', 2], ['herdr-core', '0.1.23', '0.2.0', 1],
    ]) {
      assert.equal(byName[tool].status, 'deferred_busy');
      assert.deepEqual(byName[tool].alert, { type: 'minor_upgrade_available', tool, current, latest, minorLag });
      assert.ok(report.alerts.some(x => x.tool === tool));
    }
    ordered.push(report.radar.deltas.length);
    assert.ok(!deps.calls.some(([cmd, args]) => cmd === 'hc' && args.includes('update') ||
      cmd === 'npm' && args.some(x => x.startsWith('@openai/codex@'))));
  }
  // The fixture also simulates an independent Pi minor release on the first pass.
  const history = await readFile(join(dirname(env.stateFile), 'radars', 'tool-deltas.jsonl'), 'utf8');
  const records = history.trim().split('\n').map(line => JSON.parse(line));
  assert.deepEqual(records.map(x => x.tool).sort(), ['@openai/codex', 'herdr-core', 'pi']);
  const extra = records.find(x => x.tool === 'pi');
  assert.deepEqual([extra.previous, extra.current], ['2.0.0', '2.1.0']);
  assert.deepEqual(ordered, [3, 0]);
  deps.processList = idleProcesses;
  deps.checkHerdrBusy = () => false;
  const run = await runAutoUpdate(options(env, 'worker', { force: true }), deps);
  for (const tool of ['@openai/codex', 'herdr-core']) {
    assert.equal(componentsByName(run)[tool].status, 'review_required');
  }
  const proposals = JSON.parse(await readFile(join(dirname(env.stateFile), 'radars', 'action-proposals.json')));
  assert.equal(proposals.filter(x => x.alert === 'minor_upgrade_available').length, 2);
});

test('managed Codex patch waits for active sessions and records pre/post feature and flag changes', async t => {
  const env = await fixture(t);
  const versionFile = await installCodexFixture(env);
  const deps = fakeHarness(env);
  const original = deps.runner;
  delete deps.radarRunner;
  let upgraded = false;
  const versions = [];
  deps.runner = async (cmd, args, options) => {
    if (cmd === 'npm' && args[1] === '@openai/codex') return { code: 0, stdout: '0.177.4' };
    if (cmd === 'npm' && args.includes('@openai/codex@0.177.4')) {
      assert.equal(upgraded, false);
      upgraded = true;
      await writeFile(versionFile, '{"version":"0.177.4"}');
      return { code: 0, stdout: '' };
    }
    if (cmd.endsWith('/bin/codex')) {
      if (args[0] === '--version') return { code: 0, stdout: 'codex ' + (upgraded ? '0.177.4' : '0.177.3') };
      if (args.join(' ') === 'features list') {
        versions.push(upgraded);
        return { code: 0, stdout: 'goals stable ' + upgraded };
      }
      return { code: 0, stdout: 'Options:\n  --json  format\n' + (upgraded ? '  --resume  continue\n' : '') };
    }
    return original(cmd, args, options);
  };
  deps.processList = '123 /opt/codex exec resume';
  const deferred = await runAutoUpdate(options(env, 'worker', { force: true }), deps);
  assert.equal(componentsByName(deferred)['@openai/codex'].status, 'deferred_busy');
  assert.equal(upgraded, false);
  deps.processList = idleProcesses;
  const report = await runAutoUpdate(options(env, 'worker', { drainOnly: true }), deps);
  assert.equal(componentsByName(report)['@openai/codex'].status, 'updated');
  assert.deepEqual(versions, [false, false, true]);
  const log = await readFile(join(dirname(env.stateFile), 'radars', 'tool-deltas.jsonl'), 'utf8');
  const delta = log.trim().split('\n').map(row => JSON.parse(row)).find(row => row.tool === '@openai/codex' && row.current === '0.177.4');
  assert.ok(delta.added.flags.includes('--resume'));
  assert.equal(delta.changed.features[0].id, 'goals');
  assert.equal(delta.changed.features[0].after.enabled, true);
});

test('HC without a verifiable manifest never runs the blind updater', async t => {
  const env = await fixture(t);
  const deps = fakeHarness(env, { commands: ['hc'] });
  deps.radarRunner = async (cmd, args) => cmd === 'hc' && args[0] === '--version'
    ? { code: 0, stdout: 'hc 0.1.23' } : { code: 1, stderr: 'offline' };
  const result = await runAutoUpdate(options(env, 'worker'), deps);
  assert.equal(componentsByName(result)['herdr-core'].reason, 'core_version_unverified');
  assert.ok(!deps.calls.some(([cmd, args]) => cmd === 'hc' && args.includes('update')));
});

test('fallback metadata lookup remains public and an invalid version cannot become a report or install target', async t => {
  const env = await fixture(t);
  await installCodexFixture(env);
  const deps = fakeHarness(env);
  deps.env.NPM_CONFIG_USERCONFIG = join(env.home, 'private.npmrc');
  const run = deps.runner;
  let probe;
  deps.runner = async (bin, args, options) => {
    if (bin === 'npm' && args.join(' ') === 'view @openai/codex version') {
      probe = options;
      return { code: 0, stdout: 'private diagnostic' };
    }
    return run(bin, args, options);
  };
  const result = componentsByName(await runAutoUpdate(options(env, 'worker', { dryRun: true }), deps))['@openai/codex'];
  assert.equal(result.status, 'failed');
  assert.equal(result.error, 'registry_version_unavailable');
  assert.doesNotMatch(JSON.stringify(result), /private/);
  assert.equal(probe.timeoutMs, 60_000);
  assert.equal(probe.env.HOME, probe.cwd);
  assert.notEqual(probe.cwd, deps.homedir);
  assert.doesNotMatch(JSON.stringify(probe.env), /private/);
  await assert.rejects(stat(probe.cwd), { code: 'ENOENT' });
  assert.ok(!deps.calls.some(([bin, args]) => bin === 'npm' && args[0] === 'install'));
});

test('a recovered Codex lookup creates one durable minor-version proposal even when the first probe missed', async t => {
  const env = await fixture(t);
  await installCodexFixture(env, '0.54.0');
  const dir = join(env.home, 'radars');
  const deps = fakeHarness(env);
  deps.env.DF_TOOL_RADAR_DIR = dir;
  const original = deps.runner;
  deps.runner = async (cmd, args, opts) => cmd === 'npm' && args[1] === '@openai/codex'
    ? { code: 0, stdout: '0.78.0' } : original(cmd, args, opts);
  for (let i = 0; i < 2; i++) {
    const result = componentsByName(await runAutoUpdate(options(env, 'worker'), deps))['@openai/codex'];
    assert.equal(result.status, 'review_required');
    assert.equal(result.alert.type, 'minor_upgrade_available');
    assert.equal(result.alert.minorLag, 24);
  }
  const at = file => readFile(join(dir, file), 'utf8');
  const proposals = JSON.parse(await at('action-proposals.json')).filter(e => e.tool === '@openai/codex');
  assert.equal(proposals.length, 1);
  assert.equal(proposals[0].latest, '0.78.0');
  const row = JSON.parse(await at('tool-snapshots.json')).tools['@openai/codex'];
  assert.equal(row.latest, proposals[0].latest);
  assert.ok(!row.unavailable.includes('latest'));
  assert.ok(!deps.calls.some(([cmd, args]) => cmd === 'npm' && args.some(x => x.startsWith('@openai/codex@'))));
});
