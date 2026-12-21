import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdir, mkdtemp, rm, writeFile } from 'node:fs/promises';
import { execFileSync } from 'node:child_process';
import { tmpdir } from 'node:os';
import { fileURLToPath } from 'node:url';
import { join } from 'node:path';
import { runReleaseRadar } from './df-release-radar.mjs';

async function fixture(t, pkg = '@openai/codex') {
  const home = await mkdtemp(join(tmpdir(), 'release-radar-'));
  t.after(() => rm(home, { recursive: true, force: true }));
  const dir = join(home, '.npm-global/lib/node_modules', pkg);
  await mkdir(dir, { recursive: true });
  await writeFile(join(dir, 'package.json'), '{"version":"0.54.0"}');
  return home;
}

test('Codex feature digest uses version-pinned published documentation, not candidate code', async t => {
  const home = await fixture(t);
  const calls = [];
  const runner = async (cmd, args) => {
    calls.push([cmd, ...args]);
    if (cmd === 'npm' && args.join(' ') === 'view @openai/codex version') return { code: 0, stdout: '0.57.0' };
    if (cmd === 'npm' && args[0] === 'diff' && args.includes('--diff=@openai/codex@0.54.0') &&
      args.includes('--diff=@openai/codex@0.57.0') && args.includes('--ignore-scripts') && args.includes('README.md')) {
      return { code: 0, stdout: '+++ b/README.md\n@@ -1,1 +1,2 @@\n-codex old-run\n+codex exec --json\n+codex resume\n' };
    }
    return { code: 127, stdout: '' };
  };
  const report = await runReleaseRadar({ dryRun: true }, { home, runner });
  const codex = report.components.find(x => x.name === '@openai/codex');
  assert.equal(codex.jump, 'minor');
  assert.match(codex.recommendation, /review/i);
  assert.match(codex.recommendation, /exec --json/);
  assert.deepEqual(codex.features.removed, ['codex old-run']);
  assert.deepEqual(calls.filter(([cmd]) => cmd !== 'npm').map(([cmd]) => cmd), ['hc', 'pi', 'bb', 'agy']);
  assert.ok(!calls.some(a => a.includes('install') || a.includes('update') || a.includes('exec')));
});

test('local candidate help snapshot compares capabilities; invalid latest is unknown', async t => {
  const home = await fixture(t);
  await writeFile(join(home, 'hc.json'), JSON.stringify({ version: '2.0.0', help: 'run\nwatch --json\n' }));
  const runner = async (cmd, args) => {
    if (cmd === 'hc') return { code: 0, stdout: args[0] === '--version' ? 'hc 1.9.0' : 'run\n' };
    if (cmd === 'npm') return { code: 0, stdout: '1.02.3' };
    return { code: 127, stdout: '' };
  };
  const report = await runReleaseRadar({ candidateDir: home }, { home, runner });
  const hc = report.components.find(x => x.name === 'herdr-core');
  assert.equal(hc.jump, 'major');
  assert.deepEqual(hc.features.added, ['watch --json']);
  assert.equal(report.components.find(x => x.name === '@openai/codex').status, 'unknown');
});

test('SemVer boundaries suppress feature probes unless the major or minor increases', async t => {
  const pkg = '@earendil-works/pi-coding-agent';
  const home = await fixture(t, pkg);
  for (const [latest, status, jump] of [
    ['0.54.0+build', 'current'], ['0.54.0-rc.2', 'ahead'], ['0.54.1', 'update_available', 'patch'], ['', 'unknown'],
  ]) {
    const npm = [];
    const runner = async (cmd, args) => {
      if (cmd !== 'npm') return { code: 127 };
      npm.push(args);
      return { code: 0, stdout: latest };
    };
    const pi = (await runReleaseRadar({}, { home, runner })).components.find(x => x.name === 'pi');
    assert.equal(pi.status, status);
    assert.equal(pi.jump, jump);
    assert.deepEqual(npm, [['view', pkg, 'version']]);
  }
});

test('changelog highlights are actionable; a failed documentation probe is not a failed version probe', async t => {
  const home = await fixture(t, 'bb-app');
  for (const code of [0, 1]) {
    const runner = async (cmd, args) => {
      if (cmd !== 'npm') return { code: 127 };
      if (args[0] === 'view') return { code: 0, stdout: '1.0.0' };
      return { code, stdout: '+++ b/CHANGELOG.md\n+# 1.0.0\n+- Inspect tasks with --summary\n' };
    };
    const bb = (await runReleaseRadar({}, { home, runner })).components.find(x => x.name === 'bb-app');
    assert.equal(bb.jump, 'major');
    assert.equal(bb.status, 'update_available');
    if (code === 0) assert.match(bb.recommendation, /Inspect tasks with --summary/);
    else assert.match(bb.recommendation, /no capability evidence/);
  }
});

test('hc reads the official manifest and hex reports an exact catalog id only', async t => {
  const home = await fixture(t);
  const runner = async (cmd, args) => {
    if (cmd === 'hc' && args.join(' ') === '--version') return { code: 0, stdout: 'hc 0.1.9' };
    if (cmd === 'curl' && args.at(-1) === 'https://releases.herdr.dev/core/latest.json') return { code: 0, stdout: '{"version":"0.1.10"}' };
    if (cmd === 'hex' && args.join(' ') === 'models list') return { code: 0, stdout: '["gigaam_v4_preview"]' };
    return { code: 127 };
  };
  const { components } = await runReleaseRadar({ role: 'laptop' }, { home, runner });
  assert.equal(components.find(x => x.name === 'herdr-core').jump, 'patch');
  assert.equal(components.find(x => x.name === 'hex').available, false);
});

test('weekly and updater radars read the same isolated native release metadata', async t => {
  const home = await mkdtemp(join(tmpdir(), 'release-manifest-'));
  t.after(() => rm(home, { recursive: true, force: true }));
  const metadata = [];
  const runner = async (cmd, args, opts) => {
    if (cmd === 'curl') {
      assert.equal(opts.env.HOME, opts.cwd);
      assert.notEqual(opts.cwd, home);
      assert.ok(args.includes('=https'));
      const url = args.at(-1);
      metadata.push(url);
      return { code: 0, stdout: JSON.stringify({ version: '2.3.0', url: 'https://private.invalid/installer' }) };
    }
    assert.deepEqual(args, ['--version']);
    return ['hc', 'agy'].includes(cmd) ? { code: 0, stdout: cmd + ' 2.2.0' } : { code: 127 };
  };
  const { components } = await runReleaseRadar({ role: 'worker' }, { home, runner });
  assert.equal(metadata.length, 2);
  assert.ok(metadata.includes('https://releases.herdr.dev/core/latest.json'));
  assert.ok(metadata.some(url => /^https:\/\/antigravity-cli-auto-updater-[\w.-]+\/manifests\//.test(url)));
  for (const [name, source] of [['herdr-core', 'herdr_manifest'], ['agy', 'agy_manifest']]) {
    const row = components.find(item => item.name === name);
    assert.deepEqual([row.source, row.jump, row.latest], [source, 'minor', '2.3.0']);
  }
  assert.doesNotMatch(JSON.stringify(components), /installer/);
});

test('CLI JSON is directly consumable with an empty offline inventory', async t => {
  const home = await mkdtemp(join(tmpdir(), 'radar-cli-'));
  t.after(() => rm(home, { recursive: true, force: true }));
  const cli = fileURLToPath(new URL('./df-release-radar.mjs', import.meta.url));
  const report = JSON.parse(execFileSync(process.execPath, [cli, '--dry-run', '--json'], { env: { HOME: home, PATH: '' } }));
  assert.equal(report.schema, 'df-release-radar.v1');
  assert.equal(report.dryRun, true);
  assert.deepEqual(report.components.map(c => c.name), ['herdr-core', '@openai/codex', 'pi', 'bb-app', 'agy']);
  assert.ok(report.components.every(c => c.status === 'not_installed'));
});
