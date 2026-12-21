#!/usr/bin/env node
import { constants } from 'node:fs';
import { access, lstat, mkdir, readFile, realpath, rename, stat, writeFile } from 'node:fs/promises';
import { homedir as osHomedir } from 'node:os';
import { delimiter, dirname, isAbsolute, join, resolve } from 'node:path';
import { pathToFileURL } from 'node:url';
import { parseArgs } from 'node:util';

import { compareVersions, defaultCommandExists, defaultPathExists, defaultRunner, managedNpmInstall,
  minorAlert, NPM_PREFIX, parseSemver, retiredToolNames, withQueueLock } from '../tool-inventory.mjs';
import { captureSnapshot, latestVersion, radarAlerts } from '../tool-capability-radar.mjs';
import { recordSnapshots } from '../tool-radar-store.mjs';
export { compareVersions, defaultRunner, managedNpmInstall, parseSemver };

const ROLES = new Set(['laptop', 'brain', 'hub', 'worker']);
const DEFAULT_STATE = '.local/state/darkfactory/auto-update.json';
const SCOPE_PATTERNS = Object.entries({
  '@openai/codex': /(?:^|[/\s])codex(?:\.js)?(?:\s|$)|@openai\/codex\//,
  agy: /(?:^|[/\s])agy(?:\s|$)/,
  pi: /(?:^|[/\s])pi(?:\s|$)|pi-acp/,
  darkfactory: /(?:^|[/\s])git(?:\s+-C\s+\S+)?\s+(?:commit|merge|rebase|cherry-pick|pull|push|fetch|checkout|switch|reset|worktree)(?:\s|$)|(?:^|[/\s])go\s+(?:build|test|install)(?:\s|$)/,
  gitmark: /(?:^|[/\s])gitmark\.py(?:\s|$)/,
  'google-colab-cli': /(?:^|[/\s])colab(?:\s|$)/,
  uv: /(?:^|[/\s])uv(?:\s|$)/,
  rclone: /(?:^|[/\s])rclone(?:\s|$)/,
  'yt-dlp': /(?:^|[/\s])yt-dlp(?:\s|$)/,
});
const STRICT_MANAGED = new Set(['@openai/codex', 'herdr-core', 'herdr-app', 'google-colab-cli', 'uv', 'rclone', 'yt-dlp']);
const RESTART_DEFERRED_BUSY = 'restart_deferred_busy';
const UPDATE_AND_RESTART_DEFERRED_BUSY = 'update_and_restart_deferred_busy';
const owesRestart = reason => [RESTART_DEFERRED_BUSY, UPDATE_AND_RESTART_DEFERRED_BUSY].includes(reason);

function busyScope(line) {
  let first = Infinity;
  let scope = null;
  for (const [name, pattern] of SCOPE_PATTERNS) {
    const index = line.search(pattern);
    if (index >= 0 && index < first) {
      first = index;
      scope = name;
    }
  }
  return scope;
}

function defaultHome(deps) {
  return deps.homedir ?? osHomedir();
}

function expandHome(path, home) {
  if (typeof path !== 'string' || !path) return path;
  if (path === '~') return home;
  return path.startsWith('~/') ? join(home, path.slice(2)) : path;
}

function outputVersion(output) {
  const line = String(output ?? '').split('\n').map(x => x.trim()).find(Boolean);
  return line ? line.slice(0, 200) : null;
}

function commandLine(command, args) {
  return [command, ...args].join(' ');
}

function failure(command, args, result) {
  const detail = (result.stderr || result.stdout || `exit ${result.code}`).trim().slice(0, 500);
  return new Error(`${commandLine(command, args)} failed: ${detail}`);
}

async function mustRun(ctx, command, args, options) {
  const result = await ctx.runner(command, args, options);
  if (result.code !== 0) throw failure(command, args, result);
  return result;
}

export function findBusyProcesses(processText) {
  return String(processText ?? '').split('\n')
    .map(line => line.trim())
    .filter(line => line && busyScope(line) !== null);
}

function baseComponent(name) {
  return { name, status: 'skipped_missing', before: null, after: null, durationMs: 0, error: null };
}

function finished(result, status, before, after, extra = {}) {
  return { ...result, status, before: before ?? null, after: after ?? null, ...extra };
}

async function toolVersion(ctx, command) {
  if (!await ctx.commandExists(command)) return null;
  const result = await ctx.runner(command, ['--version'], { timeoutMs: 15_000 });
  return result.code === 0 ? outputVersion(result.stdout) ?? outputVersion(result.stderr) : null;
}

function pinned(ctx, result, before) {
  const { version, reason } = ctx.pins[result.name];
  return finished(result, 'pinned', before, before, {
    pinnedVersion: version, ...(reason === undefined ? {} : { pinReason: reason }),
  });
}

async function herdrWorkersBusy(ctx) {
  const run = await ctx.runner('hc', ['ls', '--json'], { timeoutMs: 10_000 });
  if (run.code !== 0 || run.timedOut) return true;
  const terminals = JSON.parse(run.stdout)?.terminals;
  return !Array.isArray(terminals) || terminals.some(t => t?.status === 'working');
}

async function strictlyBusy(ctx, name) {
  if (ctx.blocked(name)) return true;
  await ctx.scan();
  if (ctx.blocked(name)) return true;
  if (name !== 'herdr-core' && name !== 'herdr-app') return false;
  try {
    if (await ctx.checkHerdrBusy() === false) return false;
  } catch { /* Missing or malformed terminal data cannot prove an idle window. */ }
  ctx.scopes.add('herdr-workers');
  return true;
}

async function simpleToolComponent(ctx, name, command, guarded = false) {
  const result = baseComponent(name);
  if (!await ctx.commandExists(command)) return result;
  if (ctx.pins[name]) return pinned(ctx, result, await toolVersion(ctx, command));
  if (ctx.blocked(name)) return finished(result, 'deferred_busy', null, null);
  const before = await toolVersion(ctx, command);
  if (await strictlyBusy(ctx, name)) return finished(result, 'deferred_busy', before, before);
  if (guarded && !before) throw new Error(`${command} --version failed before update`);
  const planned = [commandLine(command, ['update'])];
  if (ctx.dryRun) return finished(result, 'dry_run', before, before, { planned });
  await mustRun(ctx, command, ['update'], { timeoutMs: 10 * 60_000 });
  const after = await toolVersion(ctx, command);
  if (guarded && !after) return finished(result, 'failed', before, null, { error: `${command} --version failed after update` });
  return finished(result, before && after && before !== after ? 'updated' : 'already_current', before, after);
}

async function bbComponent(ctx) {
  const result = baseComponent('bb');
  if (!['laptop', 'hub'].includes(ctx.role)) return finished(result, 'skipped_role', null, null);
  if (!await ctx.commandExists('bb')) return result;
  if (ctx.pins.bb) return pinned(ctx, result, await toolVersion(ctx, 'bb'));
  if (ctx.blocked('bb')) return finished(result, 'deferred_busy', null, null);
  const before = await toolVersion(ctx, 'bb');
  const args = ['plugin', 'update', '--all', '--yes'];
  const planned = [commandLine('bb', args)];
  if (ctx.dryRun) return finished(result, 'dry_run', before, before, { planned });
  const run = await ctx.runner('bb', args, { timeoutMs: 10 * 60_000 });
  const after = await toolVersion(ctx, 'bb');
  if (run.code !== 0) return finished(result, 'failed', before, after, { error: failure('bb', args, run).message });
  return finished(result, before && after && before !== after ? 'updated' : 'already_current', before, after);
}

async function restartCore(ctx, component) {
  const unit = 'herdr-core.service';
  const restart = ['--user', 'restart', unit];
  if (ctx.dryRun) return { ...component, status: 'dry_run', planned: [commandLine('systemctl', restart)] };
  try {
    const active = await ctx.runner('systemctl', ['--user', 'is-active', '--quiet', unit], { timeoutMs: 10_000 });
    if (active.code !== 0) return component;
    if (await strictlyBusy(ctx, component.name)) return { ...component, restart: 'deferred_busy' };
    await mustRun(ctx, 'systemctl', restart, { timeoutMs: 30_000 });
    return { ...component, restart: 'restarted' };
  } catch (error) {
    return { ...component, status: 'failed', restart: 'failed', error: error.message };
  }
}

async function coreComponent(ctx) {
  const name = 'herdr-core';
  const result = baseComponent(name);
  const row = ctx.inventory?.[name];
  if (!row && !await ctx.commandExists('hc')) return result;
  const before = row?.installed, latest = row?.latest;
  if (ctx.pins[name]) return pinned(ctx, result, before);
  const reason = ctx.items[name]?.reason;
  const current = finished(result, 'already_current', before, before, { latest });
  if (ctx.drainOnly && reason === RESTART_DEFERRED_BUSY && !ctx.blocked(name)) {
    return restartCore(ctx, current);
  }
  if (await strictlyBusy(ctx, name)) return { ...current, status: 'deferred_busy' };
  const from = parseSemver(before), to = parseSemver(latest);
  // hc update --version is a lower bound. Never use it as an exact pin.
  if (!from || !to) {
    current.status = 'review_required';
    current.reason = 'core_version_unverified';
  } else if (compareVersions(latest, before)) {
    if (to.prerelease || from.core[0] !== to.core[0] || minorAlert(name, before, latest)) {
      current.status = 'review_required';
    } else {
      if (ctx.dryRun) return { ...current, status: 'dry_run', planned: ['hc update'] };
      await mustRun(ctx, 'hc', ['update'], { timeoutMs: 10 * 60_000 });
      const after = await toolVersion(ctx, 'hc');
      if (!after?.split(/\s+/).includes(latest)) {
        return finished(result, 'failed', before, after, { latest, error: 'unexpected_core_version' });
      }
      return restartCore(ctx, finished(result, 'updated', before, latest, { latest }));
    }
  }
  return owesRestart(reason) ? restartCore(ctx, current) : current;
}

// Preserve the updater's longer fallback timeout without reading a local
// npm login, project config or leaking its diagnostics to the fleet report.
async function registryVersion(ctx, component, name = component) {
  const row = ctx.inventory?.[component];
  if (row?.latest) return row.latest;
  const version = await latestVersion({ packages: [name] }, { env: ctx.env, runner: ctx.runner, timeoutMs: 60_000 });
  if (!version) throw new Error('registry_version_unavailable');
  // Record the successful retry in the same pre-install observation. The
  // digest must see an advisory even when the first metadata lookup failed.
  if (row) {
    row.latest = version;
    row.unavailable = row.unavailable.filter(part => part !== 'latest');
  }
  return version;
}

async function managedPackageComponent(ctx, name, command) {
  const result = baseComponent(name);
  const layout = await managedNpmInstall(ctx.home, name, command, ctx.pathExists);
  if (!layout) {
    if (name === 'herdr-app') return simpleToolComponent(ctx, name, command, true);
    const row = ctx.inventory?.[name];
    if (!row) return result;
    if (ctx.pins[name]) return pinned(ctx, result, row.installed);
    if (ctx.blocked(name)) return finished(result, 'deferred_busy', row.installed, row.installed);
    return finished(result, 'review_required', row.installed, row.installed,
      { latest: row.latest, reason: 'unmanaged_installation' });
  }
  const { file, prefix, bin } = layout;
  const before = await readPackageVersion(ctx, file);
  if (ctx.pins[name]) return pinned(ctx, result, before);
  if (await strictlyBusy(ctx, name)) return finished(result, 'deferred_busy', before, before);
  const latest = await registryVersion(ctx, name);
  const from = parseSemver(before), to = parseSemver(latest);
  if (!from || !to) throw new Error(`invalid installed or registry ${name} version`);
  if (!compareVersions(latest, before)) return finished(result, 'already_current', before, before, { latest });
  // A 0.x minor can break the protocol just as a stable major can.
  if (from.core[0] !== to.core[0] || (from.core[0] === '0' && from.core[1] !== to.core[1]) || to.prerelease) {
    return finished(result, 'review_required', before, before, { latest });
  }
  const args = ['install', '-g', `${name}@${latest}`, '--prefix', prefix];
  if (ctx.dryRun) return finished(result, 'dry_run', before, before,
    { latest, planned: [commandLine('npm', args), `${bin} --version`] });
  if (await strictlyBusy(ctx, name)) return finished(result, 'deferred_busy', before, before, { latest });
  await mustRun(ctx, 'npm', args, { timeoutMs: 10 * 60_000 });
  const after = await readPackageVersion(ctx, file);
  try {
    if (after !== latest) throw new Error(`${name} install did not produce the pinned version`);
    const version = await mustRun(ctx, bin, ['--version'], { timeoutMs: 20_000 });
    if (!version.stdout.trim().split(/\s+/).includes(latest)) throw new Error(`${command} --version did not report ${latest}`);
  } catch (error) {
    return finished(result, 'failed', before, after, { latest, error: error.message });
  }
  return finished(result, 'updated', before, after, { latest });
}

export async function probeHex(runner) {
  const args = ['models', 'list'];
  const run = await runner('hex', args, { timeoutMs: 15_000 });
  if (run.code !== 0) throw failure('hex', args, run);
  return { model: 'gigaam_v4', available: /(?:^|[^\w.-])gigaam_v4(?=$|[^\w.-])/.test(run.stdout) };
}

async function hexComponent(ctx) {
  const result = baseComponent('hex');
  if (ctx.role !== 'laptop') return finished(result, 'skipped_role', null, null);
  if (!await ctx.commandExists('hex')) return result;
  if (ctx.pins.hex) return pinned(ctx, result, await toolVersion(ctx, 'hex'));
  if (ctx.blocked('hex')) return finished(result, 'deferred_busy', null, null);
  return finished(result, 'checked', null, null, await probeHex(ctx.runner));
}

async function readPackageVersion(ctx, file) {
  try {
    const parsed = JSON.parse(await readFile(file, 'utf8'));
    return typeof parsed.version === 'string' ? parsed.version : null;
  } catch {
    return null;
  }
}

async function isActiveHubBusy(ctx) {
  let busy = true;
  try {
    busy = (await ctx.checkActiveBusy()) !== false;
  } catch {
    // The initial busy value already fails closed.
  }
  return busy;
}

async function restartHubServices(ctx, services) {
  if (await isActiveHubBusy(ctx)) {
    return {
      restart: 'deferred_busy',
      note: 'restart deferred: active work detected after install',
    };
  }
  await mustRun(ctx, 'systemctl', ['--user', 'restart', ...services], { timeoutMs: 30_000 });
  return { restart: 'restarted' };
}

async function npmPackageComponent(ctx, spec) {
  const result = baseComponent(spec.name);
  if (!spec.roles.includes(ctx.role)) return finished(result, 'skipped_role', null, null);
  const prefix = join(ctx.home, NPM_PREFIX);
  const packageNames = Array.isArray(spec.packageName) ? spec.packageName : [spec.packageName];
  let packageName = null;
  let packageFile = null;
  for (const candidate of packageNames) {
    const file = join(prefix, 'lib', 'node_modules', ...candidate.split('/'), 'package.json');
    if (await ctx.pathExists(file)) {
      packageName = candidate;
      packageFile = file;
      break;
    }
  }
  if (packageName === null) {
    if (spec.name === 'pi' && await ctx.pathExists(join(ctx.home, '.pi/agent/install/current-version'))) {
      return simpleToolComponent(ctx, 'pi', 'pi');
    }
    return result;
  }
  const before = await readPackageVersion(ctx, packageFile);
  if (ctx.pins[spec.name]) return pinned(ctx, result, before);
  if (ctx.blocked(spec.name)) return finished(result, 'deferred_busy', before, before);
  const restartServices = spec.restartService ? [spec.restartService] : [];
  const restartPlan = commandLine('systemctl', ['--user', 'restart', ...restartServices]);
  const restartReason = ctx.items[spec.name]?.reason;
  const restartOwed = owesRestart(restartReason);
  const canRestart = restartServices.length > 0 && ctx.role === 'hub';

  if (ctx.drainOnly && restartReason === RESTART_DEFERRED_BUSY && canRestart) {
    if (ctx.dryRun) return finished(result, 'dry_run', before, before, { planned: [restartPlan] });
    const restart = await restartHubServices(ctx, restartServices);
    return finished(result, 'already_current', before, before, restart);
  }

  const viewArgs = ['view', packageName, 'version'];
  const latest = await registryVersion(ctx, spec.name, packageName);
  if (!compareVersions(latest, before)) {
    if (ctx.dryRun) {
      const planned = [commandLine('npm', viewArgs)];
      if (restartOwed && canRestart) planned.push(restartPlan);
      return finished(result, 'dry_run', before, before, { planned });
    }
    let extra = { latest };
    if (restartOwed && canRestart) extra = { ...extra, ...await restartHubServices(ctx, restartServices) };
    return finished(result, 'already_current', before, before, extra);
  }
  const installArgs = ['install', '-g', `${packageName}@${latest}`, '--prefix', prefix];
  if (ctx.dryRun) {
    const planned = [commandLine('npm', viewArgs), commandLine('npm', installArgs)];
    if (canRestart) planned.push(restartPlan);
    return finished(result, 'dry_run', before, before, { planned });
  }
  if (spec.name === 'pi' && await strictlyBusy(ctx, spec.name)) return finished(result, 'deferred_busy', before, before, { latest });
  if (canRestart && await isActiveHubBusy(ctx)) {
    return finished(result, 'deferred_busy', before, before, {
      latest,
      restart: 'deferred_busy',
      note: 'install deferred: active work detected before install',
    });
  }
  await mustRun(ctx, 'npm', installArgs, { timeoutMs: 10 * 60_000 });
  const after = await readPackageVersion(ctx, packageFile);

  if (spec.smokeCommand) {
    const binary = join(prefix, 'bin', spec.smokeCommand);
    if (await ctx.pathExists(binary)) {
      await mustRun(ctx, binary, ['--version'], { timeoutMs: 20_000 });
    } else {
      await mustRun(ctx, 'npm', ['ls', '-g', packageName, '--prefix', prefix], { timeoutMs: 30_000 });
    }
  }
  let extra = { latest };
  if (canRestart && (before !== after || restartOwed)) {
    extra = { ...extra, ...await restartHubServices(ctx, restartServices) };
  }
  return finished(result, before !== after ? 'updated' : 'already_current', before, after, extra);
}

async function gitRepoComponent(ctx) {
  const result = baseComponent('darkfactory');
  const repo = ctx.repo;
  if (!repo || !await ctx.pathExists(repo)) return result;
  if (!ctx.pins.darkfactory && ctx.blocked('darkfactory')) return finished(result, 'deferred_busy', null, null);
  const git = args => ctx.runner('git', ['-C', repo, ...args], { timeoutMs: 60_000 });
  const inside = await git(['rev-parse', '--is-inside-work-tree']);
  if (inside.code !== 0 || inside.stdout.trim() !== 'true') return result;
  const beforeRun = await git(['rev-parse', 'HEAD']);
  const before = beforeRun.code === 0 ? beforeRun.stdout.trim() : null;
  if (ctx.pins.darkfactory) return pinned(ctx, result, before);
  const status = await git(['status', '--porcelain']);
  if (status.code !== 0) throw failure('git', ['-C', repo, 'status', '--porcelain'], status);
  if (status.stdout.trim()) return finished(result, 'skipped_dirty', before, before);
  const upstream = await git(['rev-parse', '--abbrev-ref', '--symbolic-full-name', '@{u}']);
  if (upstream.code !== 0 || !upstream.stdout.trim()) return finished(result, 'skipped_no_upstream', before, before);
  const planned = [
    commandLine('git', ['-C', repo, 'fetch', '--prune']),
    commandLine('git', ['-C', repo, 'pull', '--ff-only']),
  ];
  if (ctx.dryRun) return finished(result, 'dry_run', before, before, { planned, upstream: upstream.stdout.trim() });
  if (await strictlyBusy(ctx, 'darkfactory')) return finished(result, 'deferred_busy', before, before);
  await mustRun(ctx, 'git', ['-C', repo, 'fetch', '--prune'], { timeoutMs: 10 * 60_000 });
  await mustRun(ctx, 'git', ['-C', repo, 'pull', '--ff-only'], { timeoutMs: 10 * 60_000 });
  const afterRun = await git(['rev-parse', 'HEAD']);
  const after = afterRun.code === 0 ? afterRun.stdout.trim() : before;
  return finished(result, before !== after ? 'updated' : 'already_current', before, after, { upstream: upstream.stdout.trim() });
}

async function indexState(ctx, root) {
  try {
    const meta = await stat(join(root, '.gitmark', 'index.db'));
    return `${meta.size}:${Math.trunc(meta.mtimeMs)}`;
  } catch {
    return null;
  }
}

async function gitmarkComponent(ctx) {
  const result = baseComponent('gitmark');
  const script = join(ctx.repo, 'ops/memory-index/gitmark.py');
  if (!ctx.repo || !await ctx.pathExists(script) || !await ctx.commandExists('python3')) return result;
  if (ctx.pins.gitmark) return pinned(ctx, result, await indexState(ctx, ctx.repo));
  if (await strictlyBusy(ctx, 'gitmark')) return finished(result, 'deferred_busy', null, null);
  const roots = [ctx.repo];
  if (ctx.hubDocs && await ctx.pathExists(ctx.hubDocs)) roots.push(ctx.hubDocs);
  const before = await indexState(ctx, ctx.repo);
  const planned = roots.map(root => commandLine('python3', [script, 'index', root]));
  if (ctx.dryRun) return finished(result, 'dry_run', before, before, { planned });
  const errors = [];
  for (const root of roots) {
    const run = await ctx.runner('python3', [script, 'index', root], { timeoutMs: 10 * 60_000 });
    if (run.code !== 0) errors.push(failure('python3', [script, 'index', root], run).message);
  }
  const after = await indexState(ctx, ctx.repo);
  if (errors.length) return finished(result, 'failed', before, after, { error: errors.join('; ') });
  return finished(result, before !== after ? 'updated' : 'already_current', before, after);
}

async function resolveBinaryPath(ctx, command) {
  if (ctx.resolveBinary) return ctx.resolveBinary(command);
  for (const dir of (ctx.env.PATH ?? '').split(delimiter)) {
    if (!dir) continue;
    const file = join(dir, command);
    try {
      await access(file, constants.X_OK);
      if ((await stat(file)).isFile()) return await realpath(file);
    } catch { /* Try the next PATH entry. */ }
  }
  return null;
}

async function isUserWritableBinary(ctx, binPath) {
  if (!binPath) return false;
  try {
    for (const path of [binPath, dirname(binPath)]) {
      if (ctx.isWritable) {
        if (await ctx.isWritable(path) !== true) return false;
      } else {
        await access(path, constants.W_OK);
      }
    }
    return true;
  } catch { return false; }
}

async function uvToolVersion(ctx, name) {
  const list = await mustRun(ctx, 'uv', ['tool', 'list'], { timeoutMs: 15_000 });
  const pattern = name === 'google-colab-cli' ? /^google-colab-cli\s+v?(\S+)/m : /^yt-dlp\s+v?(\S+)/m;
  return pattern.exec(list.stdout)?.[1] ?? null;
}

async function colabIdle(ctx) {
  try {
    const usage = await ctx.runner('colab', ['usage'], { timeoutMs: 20_000 });
    if (usage.code !== 0 || usage.timedOut) return false;
    // Accept a single complete count, not a warning, a partial line or conflicting counts.
    const lines = `${usage.stdout ?? ''}\n${usage.stderr ?? ''}`.split(/\r?\n/)
      .filter(line => /\bActive assignments:/i.test(line));
    return lines.length === 1 && /^\s*Active assignments:\s*0+\s*$/i.test(lines[0]);
  } catch { return false; }
}

async function colabComponent(ctx) {
  const name = 'google-colab-cli';
  const result = baseComponent(name);
  if (!await ctx.commandExists('colab')) return result;
  const hasUv = await ctx.commandExists('uv');
  if (ctx.pins[name]) return pinned(ctx, result, hasUv ? await uvToolVersion(ctx, name).catch(() => null) : null);
  const before = hasUv ? await uvToolVersion(ctx, name) : null;
  if (!before) return finished(result, 'skipped_unmanaged', null, null);
  if (await strictlyBusy(ctx, name) || ctx.blocked('uv')) return finished(result, 'deferred_busy', before, before);
  if (!await colabIdle(ctx)) {
    ctx.scopes.add(name);
    return finished(result, 'deferred_busy', before, before, { note: 'colab_active_or_unverified' });
  }
  const args = ['tool', 'upgrade', name];
  if (ctx.dryRun) return finished(result, 'dry_run', before, before,
    { planned: [commandLine('uv', args), 'colab --help'] });
  // Usage can take 20s. A job may have started while waiting for the count.
  if (await strictlyBusy(ctx, name) || ctx.blocked('uv')) return finished(result, 'deferred_busy', before, before);
  let after = null;
  try {
    await mustRun(ctx, 'uv', args, { timeoutMs: 10 * 60_000 });
    after = await uvToolVersion(ctx, name);
    if (!after) throw new Error('google-colab-cli version unavailable after upgrade');
    await mustRun(ctx, 'colab', ['--help'], { timeoutMs: 15_000 });
    return finished(result, before !== after ? 'updated' : 'already_current', before, after);
  } catch (error) {
    return finished(result, 'failed', before, after, { error: error.message });
  }
}

async function baseCliComponent(ctx, name, args) {
  const result = baseComponent(name);
  if (!await ctx.commandExists(name)) return result;
  const before = await toolVersion(ctx, name);
  if (ctx.pins[name]) return pinned(ctx, result, before);
  const path = await resolveBinaryPath(ctx, name);
  if (!await isUserWritableBinary(ctx, path)) return finished(result, 'skipped_system_managed', before, before);
  if (await strictlyBusy(ctx, name)) return finished(result, 'deferred_busy', before, before);
  if (!before) throw new Error(`${name} --version failed before update`);
  let command = name;
  if (name === 'yt-dlp' && await ctx.commandExists('uv') &&
      (path.includes('/uv/tools/yt-dlp/') || await uvToolVersion(ctx, name).catch(() => null))) {
    if (await strictlyBusy(ctx, 'uv') || ctx.blocked(name)) return finished(result, 'deferred_busy', before, before);
    command = 'uv';
    args = ['tool', 'upgrade', name];
  }
  if (ctx.dryRun) return finished(result, 'dry_run', before, before,
    { planned: [commandLine(command, args), `${name} --version`] });
  try {
    await mustRun(ctx, command, args, { timeoutMs: 10 * 60_000 });
    const after = await toolVersion(ctx, name);
    if (!after) throw new Error(`${name} --version failed after update`);
    return finished(result, before !== after ? 'updated' : 'already_current', before, after);
  } catch (error) {
    return finished(result, 'failed', before, null, { error: error.message });
  }
}

function componentSpecs(ctx) {
  return [
    ['agy', () => simpleToolComponent(ctx, 'agy', 'agy')],
    ['bb', () => bbComponent(ctx)],
    ['bb-app', () => npmPackageComponent(ctx, {
      name: 'bb-app', packageName: 'bb-app', roles: ['laptop', 'hub'],
      smokeCommand: 'bb', restartService: 'bb-hub.service',
    })],
    ['pi', () => npmPackageComponent(ctx, {
      name: 'pi', packageName: ['@mariozechner/pi-coding-agent', '@earendil-works/pi-coding-agent'], roles: ['laptop', 'brain', 'hub', 'worker'],
    })],
    ['uv', () => baseCliComponent(ctx, 'uv', ['self', 'update'])],
    ['rclone', () => baseCliComponent(ctx, 'rclone', ['selfupdate'])],
    ['yt-dlp', () => baseCliComponent(ctx, 'yt-dlp', ['-U'])],
    ['google-colab-cli', () => colabComponent(ctx)],
    ['@openai/codex', () => managedPackageComponent(ctx, '@openai/codex', 'codex')],
    ['herdr-core', () => coreComponent(ctx)],
    ['herdr-app', () => managedPackageComponent(ctx, 'herdr-app', 'herdr-app')],
    ['hex', () => hexComponent(ctx)],
    ['darkfactory', () => gitRepoComponent(ctx)],
    ['gitmark', () => gitmarkComponent(ctx)],
  ];
}

export function normalizeOptions(options = {}, deps = {}) {
  const home = defaultHome(deps);
  const role = options.role;
  if (!ROLES.has(role)) throw new Error(`role must be one of: ${[...ROLES].join(', ')}`);
  const stateFile = expandHome(options.stateFile ?? join(home, DEFAULT_STATE), home);
  const pendingFile = options.pendingFile ?? join(dirname(stateFile), 'auto-update-pending.json');
  const pinsFile = expandHome(options.pinsFile ?? (deps.env ?? process.env).DF_AUTO_UPDATE_PINS ??
    join(home, '.config/darkfactory/auto-update-pins.json'), home);
  const repo = expandHome(options.repo ?? join(home, 'projects', 'darkfactory'), home);
  const hubDocs = options.hubDocs ? expandHome(options.hubDocs, home) : null;
  for (const [name, path] of [['state-file', stateFile], ['pending-file', pendingFile], ['pins-file', pinsFile],
    ['repo', repo], ['hub-docs', hubDocs]]) {
    if (path !== null && !isAbsolute(path)) throw new Error(`${name} must be an absolute path`);
  }
  if (resolve(stateFile) === resolve(pendingFile)) throw new Error('state-file and pending-file must be different paths');
  if ([resolve(stateFile), resolve(pendingFile)].includes(resolve(pinsFile))) throw new Error('pins-file must be a separate path');
  return {
    role,
    dryRun: options.dryRun === true,
    force: options.force === true,
    drainOnly: options.drainOnly === true,
    json: options.json === true,
    stateFile,
    pendingFile,
    pinsFile,
    repo,
    hubDocs,
  };
}

// Counter in the temporary file name: a repeated or concurrent run in the
// same process and millisecond never shares one tmp path — otherwise
// concurrent writeFile calls could interleave content before rename.
let tmpFileCounter = 0;

async function writeStateAtomic(file, report) {
  await mkdir(dirname(file), { recursive: true, mode: 0o700 });
  tmpFileCounter = (tmpFileCounter + 1) % Number.MAX_SAFE_INTEGER;
  const tmp = join(dirname(file),
    `.auto-update.${process.pid}.${Date.now()}.${tmpFileCounter}.tmp`);
  await writeFile(tmp, `${JSON.stringify(report, null, 2)}\n`, { mode: 0o600, flag: 'wx' });
  await rename(tmp, file);
}

async function scanBusyProcesses(ctx, deps) {
  try {
    let text = deps.processList;
    if (text === undefined) {
      const ps = await mustRun(ctx, 'ps', ['-eww', '-o', 'args='], { timeoutMs: 10_000 });
      text = ps.stdout;
    } else if (typeof text === 'function') {
      text = await text();
    }
    if (typeof text === 'string' && text.trim()) return new Set(findBusyProcesses(text).map(busyScope));
  } catch { /* Do not expose ps output or command lines. */ }
  return new Set(['process_scan_unavailable']);
}

function inputFileError(code, message) {
  const error = new Error(message);
  error.code = code;
  return error;
}

function isPlainObject(value) {
  if (value === null || typeof value !== 'object' || Array.isArray(value)) return false;
  const prototype = Object.getPrototypeOf(value);
  return prototype === Object.prototype || prototype === null;
}

async function readPins(file, names) {
  try {
    const pins = JSON.parse(await readFile(file, 'utf8'));
    if (!isPlainObject(pins)) throw new Error('invalid pins');
    for (const [name, entry] of Object.entries(pins)) {
      const pin = typeof entry === 'string' ? { version: entry } : entry;
      if (!names.has(name) || !isPlainObject(pin) || typeof pin.version !== 'string' || !pin.version.trim() ||
          (pin.reason !== undefined && typeof pin.reason !== 'string') ||
          Object.keys(pin).some(key => !['version', 'reason'].includes(key))) throw new Error('invalid pin');
      pins[name] = { ...pin, version: pin.version.trim() };
    }
    return pins;
  } catch (error) {
    if (error?.code === 'ENOENT') {
      // A dangling symlink is a configured but unreadable pin policy.
      try { await lstat(file); } catch (statError) { if (statError.code === 'ENOENT') return {}; }
    }
    throw inputFileError('pins_file_invalid', 'cannot trust the pins file');
  }
}

async function readPending(file, names) {
  let raw;
  try {
    raw = await readFile(file, 'utf8');
  } catch (error) {
    if (error?.code === 'ENOENT') return { items: {} };
    throw inputFileError('pending_file_unreadable', `pending file is unreadable: ${error.message}`);
  }
  if (!raw.trim()) return { items: {} };
  let parsed;
  try {
    parsed = JSON.parse(raw);
  } catch {
    throw inputFileError('pending_file_invalid', 'pending file is not valid JSON');
  }
  if (!isPlainObject(parsed) || parsed.version !== 1 || !isPlainObject(parsed.items)) {
    throw inputFileError('pending_file_invalid', 'pending file has an invalid queue envelope');
  }
  const items = {};
  let pruned = false;
  for (const [name, entry] of Object.entries(parsed.items)) {
    if (retiredToolNames.includes(name)) {
      pruned = true;
      continue;
    }
    if (!names.has(name) || !isPlainObject(entry) ||
        typeof entry.reason !== 'string' || typeof entry.queuedAt !== 'string') {
      throw inputFileError('pending_file_invalid', 'pending file has an invalid queue item');
    }
    items[name] = { reason: entry.reason, queuedAt: entry.queuedAt };
  }
  return { items, pruned };
}

function inputErrorReport(report, error) {
  report.status = 'partial_failure';
  report.ok = false;
  report.error = error.code ?? 'pending_file_invalid';
  return report;
}

function reconcilePendingItems(items, components, scopes, startedAt, drainOnly) {
  const resolved = new Set(['updated', 'already_current', 'skipped_missing', 'skipped_role', 'checked', 'review_required',
    'pinned', 'skipped_system_managed', 'skipped_unmanaged']);
  for (const component of components) {
    const prior = items[component.name];
    const pendingRestart = component.restart === 'deferred_busy' || component.restart === 'failed';
    if (component.status === 'deferred_busy' || pendingRestart) {
      let reason;
      if (pendingRestart && component.status !== 'deferred_busy') {
        reason = RESTART_DEFERRED_BUSY;
      } else if (['bb-app', 'herdr-core'].includes(component.name) && owesRestart(prior?.reason)) {
        reason = drainOnly && prior.reason === RESTART_DEFERRED_BUSY ?
          RESTART_DEFERRED_BUSY : UPDATE_AND_RESTART_DEFERRED_BUSY;
      } else {
        reason = scopes.has('process_scan_unavailable') ? 'process_scan_unavailable' : 'deferred_busy';
      }
      items[component.name] = {
        reason,
        queuedAt: prior?.queuedAt ?? startedAt,
      };
    } else if (resolved.has(component.status)) {
      delete items[component.name];
    }
  }
}

export async function runAutoUpdate(options = {}, deps = {}) {
  const normalized = normalizeOptions(options, deps);
  const home = defaultHome(deps);
  const ctx = {
    ...normalized,
    home,
    env: deps.env ?? process.env,
    items: {},
    runner: deps.runner ?? ((command, args, opts) => defaultRunner(command, args, { env: deps.env, ...opts })),
    resolveBinary: deps.resolveBinary,
    isWritable: deps.isWritable,
    pathExists: deps.pathExists ?? defaultPathExists,
    commandExists: deps.commandExists ?? (command => defaultCommandExists(command, deps.env ?? process.env)),
    nowMs: deps.nowMs ?? (() => Date.now()),
  };
  const specs = componentSpecs(ctx);
  const componentNames = new Set(specs.map(([name]) => name));
  const startedAt = new Date(ctx.nowMs()).toISOString();
  const report = {
    timestamp: startedAt,
    role: ctx.role,
    busy: false,
    busyProcesses: [],
    dryRun: ctx.dryRun,
    forced: ctx.force,
    drainOnly: ctx.drainOnly,
    status: 'ok',
    components: [],
    pending: [],
    ok: true,
  };

  if (ctx.drainOnly) {
    try {
      const early = await readPending(ctx.pendingFile, componentNames);
      if (!early.pruned && Object.keys(early.items).length === 0) {
        await readPins(ctx.pinsFile, componentNames);
        report.status = 'noop_empty_queue';
        return report;
      }
    } catch (error) {
      return inputErrorReport(report, error);
    }
  }

  return withQueueLock(ctx.pendingFile, async () => {
    let pending;
    try {
      pending = await readPending(ctx.pendingFile, componentNames);
      ctx.pins = await readPins(ctx.pinsFile, componentNames);
    } catch (error) {
      return inputErrorReport(report, error);
    }
    const items = pending.items;
    ctx.items = items;
    if (ctx.drainOnly && Object.keys(items).length === 0) {
      if (pending.pruned && !ctx.dryRun) await writeStateAtomic(ctx.pendingFile, { version: 1, updatedAt: startedAt, items });
      report.status = 'noop_empty_queue';
      return report;
    }

    // Remember blockers seen at any gate, especially a failed late ps scan.
    const scopes = new Set();
    ctx.scopes = scopes;
    ctx.scan = async () => {
      const active = await scanBusyProcesses(ctx, deps);
      for (const scope of active) scopes.add(scope);
      return active;
    };
    ctx.blocked = name => scopes.has('process_scan_unavailable') ||
      (scopes.has(name) && (!ctx.force || STRICT_MANAGED.has(name)));
    ctx.checkHerdrBusy = deps.checkHerdrBusy ?? (() => herdrWorkersBusy(ctx));
    ctx.checkActiveBusy = deps.checkActiveBusy ?? (async () => {
      const active = await ctx.scan();
      return scopes.has('process_scan_unavailable') || ['@openai/codex', 'agy', 'pi'].some(name => active.has(name));
    });
    await ctx.scan();

    const selectedSpecs = ctx.drainOnly ? specs.filter(([name]) => Object.hasOwn(items, name)) : specs;
    // Only read installed help and release metadata. Before/after probes also
    // cover updates outside this job and hosts that are continuously busy.
    const tools = selectedSpecs.map(([name]) => name === 'bb' ? 'bb-app' : name)
      .filter(name => name !== 'bb-app' || ['hub', 'laptop'].includes(ctx.role));
    const capture = (tools, knownLatest) => captureSnapshot({ tools, knownLatest, now: new Date(ctx.nowMs()),
      runner: deps.radarRunner ?? ctx.runner, env: ctx.env, home, commandExists: ctx.commandExists,
      pathExists: ctx.pathExists });
    const before = await capture(tools);
    ctx.inventory = before.tools;
    const components = [];
    for (const [name, spec] of selectedSpecs) {
      const started = ctx.nowMs();
      let component;
      try {
        component = await spec();
      } catch (error) {
        component = { ...baseComponent(name), status: 'failed', error: error.message };
      }
      component.durationMs = Math.max(0, ctx.nowMs() - started);
      if (component.error === undefined) component.error = null;
      components.push(component);
    }

    const observedTools = before.tools;
    report.alerts = radarAlerts(before);
    for (const component of components) {
      const tool = component.name;
      const current = observedTools[tool];
      const latest = component.latest ?? current?.latest;
      const alert = minorAlert(tool, component.before ?? current?.installed, latest);
      if (alert && !report.alerts.some(x => x.tool === tool)) report.alerts.push(alert);
      const notice = report.alerts.find(x => x.tool === tool);
      if (notice) Object.assign(component, { alert: notice, latest: notice.latest });
    }
    try {
      const snapshots = [before];
      const refreshed = components.filter(row => ['updated', 'failed'].includes(row.status) ||
        (row.status === 'already_current' && ['agy', 'pi', 'bb'].includes(row.name)))
        .map(row => row.name === 'bb' ? 'bb-app' : row.name);
      if (!ctx.dryRun && refreshed.length) {
        const known = Object.fromEntries(Object.entries(observedTools).map(([key, row]) => [key, row.latest]));
        snapshots.push(await capture(refreshed, known));
      }
      const dir = ctx.env.DF_TOOL_RADAR_DIR ?? join(dirname(ctx.stateFile), 'radars');
      if (resolve(dir) === resolve(dirname(ctx.pendingFile))) throw Error('radar_lock_collision');
      const { deltas } = await recordSnapshots(dir, snapshots, { dryRun: ctx.dryRun });
      report.radar = { status: ctx.dryRun ? 'dry_run' : 'recorded', deltas: deltas.map(row => row.id),
        unavailable: Object.fromEntries(Object.entries({ ...observedTools, ...snapshots.at(-1).tools })
          .filter(([, row]) => row.unavailable.length).map(([tool, row]) => [tool, row.unavailable])) };
    } catch {
      // Preserve update receipts and pending obligations even on a corrupt
      // radar store. No tool diagnostics or argv in this report.
      report.radar = { status: 'failed', reason: 'capability_radar_failed' };
    }

    if (!ctx.dryRun) reconcilePendingItems(items, components, scopes, startedAt, ctx.drainOnly);

    const failed = report.radar.status === 'failed' || components.some(component => component.status === 'failed');
    const anyDeferred = components.some(component => component.status === 'deferred_busy' || component.restart === 'deferred_busy');
    const anyCompletedApplicable = components.some(component =>
      ['updated', 'already_current', 'checked', 'review_required'].includes(component.status) &&
      component.restart !== 'deferred_busy');
    report.status = failed ? 'partial_failure' : ctx.dryRun ? 'dry_run' :
      anyDeferred ? (anyCompletedApplicable ? 'partial_deferred' : 'deferred_busy') : 'ok';
    // Process arguments can contain full worker prompts and session secrets.
    // Keep only the fixed scope names used to make the deferral decision.
    report.busyProcesses = [...scopes].sort();
    report.busy = report.busyProcesses.length > 0;
    report.components = components;
    report.pending = Object.keys(items).sort();
    report.ok = !failed;

    if (!ctx.dryRun) {
      await writeStateAtomic(ctx.pendingFile, {
        version: 1,
        updatedAt: startedAt,
        items,
      });
    }
    await writeStateAtomic(ctx.stateFile, report);
    return report;
  });
}

export function parseCli(argv) {
  const { values } = parseArgs({
    args: argv,
    options: {
      role: { type: 'string' },
      'dry-run': { type: 'boolean', default: false },
      'drain-only': { type: 'boolean', default: false },
      force: { type: 'boolean', default: false },
      'state-file': { type: 'string' },
      'pending-file': { type: 'string' },
      'pins-file': { type: 'string' },
      repo: { type: 'string' },
      'hub-docs': { type: 'string' },
      json: { type: 'boolean', default: false },
      help: { type: 'boolean', default: false },
    },
    strict: true,
  });
  if (values.help) return { help: true };
  return {
    role: values.role,
    dryRun: values['dry-run'],
    drainOnly: values['drain-only'],
    force: values.force,
    stateFile: values['state-file'],
    pendingFile: values['pending-file'],
    pinsFile: values['pins-file'],
    repo: values.repo,
    hubDocs: values['hub-docs'],
    json: values.json,
  };
}

function printHuman(report) {
  console.log(`darkfactory auto-update: ${report.status} role=${report.role} busy=${report.busy}`);
  for (const component of report.components) {
    const versions = component.before || component.after ? ` ${component.before ?? '-'} -> ${component.after ?? '-'}` : '';
    const detail = component.model ? ` ${component.model}=${component.available ? 'available' : 'absent'}` :
      component.status === 'review_required' ? ` candidate=${component.latest}` : '';
    const error = component.error ? ` error=${component.error}` : '';
    console.log(`${component.name}: ${component.status}${versions}${detail}${error}`);
  }
  for (const alert of report.alerts ?? []) console.log(JSON.stringify(alert));
  if (report.radar?.status === 'failed') console.error(report.radar.reason);
  if (report.error) console.log(`error: ${report.error}; state not written`);
  else if (report.status === 'noop_empty_queue') console.log('state: not written (noop empty queue)');
  else console.log(`state: report written atomically`);
}

if (process.argv[1] && pathToFileURL(resolve(process.argv[1])).href === import.meta.url) {
  try {
    const options = parseCli(process.argv.slice(2));
    if (options.help) {
      console.log('usage: df-auto-update.mjs --role laptop|brain|hub|worker [--dry-run] [--drain-only] [--force] [--state-file PATH] [--pending-file PATH] [--pins-file PATH] [--repo PATH] [--hub-docs PATH] [--json]');
    } else {
      const report = await runAutoUpdate(options);
      if (options.json) console.log(JSON.stringify(report, null, 2));
      else printHuman(report);
      if (!report.ok) process.exitCode = 1;
    }
  } catch (error) {
    console.error(error.message);
    process.exitCode = 2;
  }
}
