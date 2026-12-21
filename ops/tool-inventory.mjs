// Shared, side-effect-free tool inventory for both radars and the updater.
import { execFile } from 'node:child_process';
import { access, mkdir, realpath } from 'node:fs/promises';
import { dirname, join, resolve } from 'node:path';
import { promisify } from 'node:util';
import { kernelLock } from '../board_pipeline/slot.mjs';

const execFileAsync = promisify(execFile);
export const NPM_PREFIX = '.npm-global';
// Recognize legacy queue keys without advertising or probing retired tools.
export const retiredToolNames = Object.freeze(['@vercel/board', 'devin']);
export const fleetTools = Object.freeze([
  { name: 'herdr-core', bin: 'hc' },
  { name: '@openai/codex', bin: 'codex', packages: ['@openai/codex'] },
  { name: 'herdr-app', bin: 'herdr-app', desktop: true, packages: ['herdr-app'] },
  { name: 'pi', bin: 'pi', packages: ['@mariozechner/pi-coding-agent', '@earendil-works/pi-coding-agent'] },
  { name: 'bb-app', bin: 'bb', packages: ['bb-app'] },
  { name: 'agy', bin: 'agy' },
]);
let hostMusl;
// Public release metadata used by the upstream installers. The radar
// reads the version field only and never follows a bundle URL.
export function releaseManifest(bin, { platform = process.platform, arch = process.arch, musl } = {}) {
  if (bin === 'hc') return 'https://releases.herdr.dev/core/latest.json';
  if (bin !== 'agy' || !['linux', 'darwin'].includes(platform) || !['arm64', 'x64'].includes(arch)) return null;
  if (platform === 'linux' && musl === undefined) {
    hostMusl ??= !process.report.getReport().header.glibcVersionRuntime;
    musl = hostMusl;
  }
  const abi = platform === 'linux' && musl ? '_musl' : '';
  const target = platform + '_' + (arch === 'x64' ? 'amd64' : arch) + abi;
  return 'https://antigravity-cli-auto-updater-974169037036.us-central1.run.app/manifests/' + target + '.json';
}

export async function defaultPathExists(path) {
  try {
    await access(path);
    return true;
  } catch {
    return false;
  }
}

export async function defaultRunner(command, args = [], options = {}) {
  try {
    const result = await execFileAsync(command, args, {
      timeout: options.timeoutMs ?? 120_000,
      maxBuffer: options.maxBuffer ?? 8 * 1024 * 1024,
      encoding: 'utf8',
      env: options.env,
      cwd: options.cwd,
    });
    return { code: 0, stdout: result.stdout ?? '', stderr: result.stderr ?? '' };
  } catch (error) {
    const code = error.code === 'ENOENT' ? 127 : Number.isInteger(error.code) ? error.code : 1;
    return { code, stdout: error.stdout ?? '', stderr: error.stderr ?? error.message };
  }
}

export async function defaultCommandExists(command, env = process.env) {
  if (!command) return false;
  if (command.includes('/')) return defaultPathExists(command);
  for (const dir of String(env.PATH ?? '').split(':')) {
    if (dir && await defaultPathExists(join(dir, command))) return true;
  }
  return false;
}

// Strict SemVer 2.0.0 x.y.z with optional prerelease/build: the suffix is
// not silently stripped, because a prerelease changes precedence
// (1.2.3-beta is lower than the 1.2.3 release) while build metadata does
// not. Numeric identifiers with leading zeros ('01') are rejected exactly
// as the spec demands — accepting them would make distinct strings
// numerically equal and break the comparator's total order. An invalid
// string is not a version: compareVersions answers false (no update —
// the conservative direction without mutations).
const CORE_PART = '(0|[1-9]\\d*)';
const PRERELEASE_PART = '(?:0|[1-9]\\d*|\\d*[A-Za-z-][0-9A-Za-z-]*)';
const SEMVER = new RegExp(
  `^${CORE_PART}\\.${CORE_PART}\\.${CORE_PART}` +
  `(?:-(${PRERELEASE_PART}(?:\\.${PRERELEASE_PART})*))?` +
  '(?:\\+[0-9A-Za-z-]+(?:\\.[0-9A-Za-z-]+)*)?$');
const NUMERIC_IDENTIFIER = /^\d+$/;

export function parseSemver(value) {
  if (typeof value !== 'string') return null;
  const match = SEMVER.exec(value.trim());
  if (!match) return null;
  return {
    core: match.slice(1, 4),
    prerelease: match[4] === undefined ? null : match[4].split('.'),
  };
}

// Numeric identifiers compare without Number precision loss: leading
// zeros do not change the value, then by length and lexicographically.
function compareNumericIdentifiers(a, b) {
  const na = a.replace(/^0+(?=\d)/, '');
  const nb = b.replace(/^0+(?=\d)/, '');
  if (na.length !== nb.length) return na.length < nb.length ? -1 : 1;
  if (na !== nb) return na < nb ? -1 : 1;
  return 0;
}

// Semver prerelease precedence: a numeric identifier is lower than an
// alphanumeric one; with an equal prefix fewer fields rank lower.
function comparePrerelease(a, b) {
  const common = Math.min(a.length, b.length);
  for (let i = 0; i < common; i += 1) {
    if (a[i] === b[i]) continue;
    const aNumeric = NUMERIC_IDENTIFIER.test(a[i]);
    const bNumeric = NUMERIC_IDENTIFIER.test(b[i]);
    if (aNumeric && bNumeric) return compareNumericIdentifiers(a[i], b[i]);
    if (aNumeric) return -1;
    if (bNumeric) return 1;
    return a[i] < b[i] ? -1 : 1;
  }
  if (a.length === b.length) return 0;
  return a.length < b.length ? -1 : 1;
}

// true only when latest is strictly newer than current: equality or any
// unparsable input is false and the update never starts.
export function compareVersions(latest, current) {
  const a = parseSemver(latest);
  const b = parseSemver(current);
  if (!a || !b) return false;
  for (let i = 0; i < 3; i += 1) {
    const order = compareNumericIdentifiers(a.core[i], b.core[i]);
    if (order !== 0) return order > 0;
  }
  // With equal x.y.z a release outranks every prerelease of it: an
  // installed 1.2.3-beta must update to the released 1.2.3, not stick.
  if (a.prerelease === null) return b.prerelease !== null;
  if (b.prerelease === null) return false;
  return comparePrerelease(a.prerelease, b.prerelease) > 0;
}

export async function managedNpmInstall(home, name, command, exists = defaultPathExists) {
  if (!fleetTools.some(tool => tool.bin === command && tool.packages?.includes(name))) return null;
  const prefix = join(home, NPM_PREFIX);
  const file = join(prefix, 'lib/node_modules', name, 'package.json');
  if (!await exists(file)) return null;
  return { prefix, global: true, file, bin: join(prefix, 'bin', command) };
}

export async function withQueueLock(file, run, { canonical = false } = {}) {
  const dir = dirname(file);
  await mkdir(dir, { recursive: true, mode: 0o700 });
  // The radar can be called under the pending queue lock. Reject aliases
  // before attempting to lock that same directory a second time.
  if (canonical && await realpath(dir) !== resolve(dir)) throw Error('tool_radar_invalid_state');
  const unlock = await kernelLock(dir, { wait: true });
  try { return await run(); } finally { await unlock(); }
}

export function minorLag(installed, latest) {
  const a = parseSemver(installed)?.core, b = parseSemver(latest)?.core;
  if (!a || !b || a[0] !== b[0] || !compareVersions(latest, installed)) return 0;
  const diff = BigInt(b[1]) - BigInt(a[1]);
  return diff > BigInt(Number.MAX_SAFE_INTEGER) ? diff.toString() : Number(diff);
}
export function minorAlert(tool, installed, latest) {
  const minor = minorLag(installed, latest);
  if (!minor || parseSemver(installed).core[0] !== '0') return null;
  return { type: 'minor_upgrade_available', tool, current: installed, latest, minorLag: minor };
}
