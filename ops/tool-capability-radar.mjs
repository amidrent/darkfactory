#!/usr/bin/env node
// Installed tools only. Candidate versions are data. Never download and run a
// candidate, open a model session, or put raw help, URLs or diagnostics in state.
import { createHash } from 'node:crypto';
import { constants } from 'node:fs';
import { mkdtemp, open, readFile, realpath, rm } from 'node:fs/promises';
import { homedir, tmpdir } from 'node:os';
import { isAbsolute, join, resolve } from 'node:path';
import { pathToFileURL } from 'node:url';
import { parseArgs } from 'node:util';
import { releaseManifest, defaultCommandExists, defaultRunner, fleetTools, managedNpmInstall,
  minorAlert, parseSemver } from './tool-inventory.mjs';
import { recordSnapshots, isoTime } from './tool-radar-store.mjs';

const groups = Object.freeze({
  hc: ['run', 'wait', 'keep', 'ls', 'events', 'file', 'file read', 'file write', 'file edit'],
  codex: ['exec', 'exec resume', 'resume', 'features'],
  bb: ['thread'],
});
const deny = () => { throw Error('tool_probe_invalid'); };
const record = value => value !== null && typeof value === 'object' && !Array.isArray(value);
const hash = value => createHash('sha256').update(value).digest('hex');
const ordered = map => Object.fromEntries([...map].sort(([a], [b]) => a < b ? -1 : a > b ? 1 : 0));
const name = s => typeof s === 'string' && /^[a-zA-Z][a-zA-Z0-9_.-]{0,62}$/.test(s) &&
  !/^(?:sk[-_]|gh[pousr]_|github_pat_|xox[baprs]-|eyJ|AKIA|constructor$|prototype$)|[a-f0-9]{24,}|\d{12}/i.test(s);
const version = value => typeof value === 'string' && value.length <= 64 && parseSemver(value) &&
  /^\d+\.\d+\.\d+(?:-(?:alpha|beta|rc|pre|next|canary|dev)[.-]?\d*)?$/.test(value) ? value : null;

function versionLine(text) {
  const row = String(text ?? '').trim().split(/\r?\n/, 1)[0];
  for (const raw of row.split(/\s+/)) {
    const v = version(raw.replace(/^v/, ''));
    if (v) return v;
  }
  return null;
}

// Keep shape changes, including required parameters and enum membership.
// Descriptions, examples, authors and server timestamps are not capabilities.
function signature(value, depth = 0, fieldNames = false) {
  if (depth > 60) deny();
  if (Array.isArray(value)) return value.map(x => signature(x, depth + 1));
  if (!record(value)) return value;
  return Object.fromEntries(Object.keys(value).sort()
    .filter(k => fieldNames || !['description', 'summary', 'examples', 'title', '$comment'].includes(k))
    .map(k => [k, signature(value[k], depth + 1, !fieldNames && ['properties', 'patternProperties', 'definitions', '$defs'].includes(k))]));
}
const shape = value => hash(JSON.stringify(signature(value)));

export function parseOpenRpc(input) {
  const doc = JSON.parse(input);
  if (!Array.isArray(doc.methods) || !doc.methods.length || !record(doc.components?.schemas)) deny();
  const methods = new Map(), schemas = new Map();
  for (const method of doc.methods) {
    if (!name(method?.name) || methods.has(method.name)) deny();
    methods.set(method.name, shape(method));
  }
  for (const [key, def] of Object.entries(doc.components.schemas)) {
    if (!name(key)) deny();
    schemas.set(key, shape(def));
  }
  return { methods: ordered(methods), schemas: ordered(schemas) };
}

export function parseBoardSchemas(input) {
  const result = JSON.parse(input);
  const rows = Array.isArray(result) ? result : result?.schemas;
  if (!Array.isArray(rows)) deny();
  const schemas = new Map();
  for (const row of rows) {
    const id = row.id ?? (row.name + '@' + row.version);
    const [key, v, ...tail] = String(id).split('@');
    if (!name(key) || tail.length || !/^[1-9]\d{0,7}$/.test(v) || schemas.has(id)) deny();
    schemas.set(id, shape(row.schema ?? null));
  }
  return { schemas: ordered(schemas) };
}

function plain(input) {
  return String(input).replace(/\x1b\[[0-9;]*m/g, '').split(/\r?\n/);
}

export function parseFeatures(input) {
  const features = new Map();
  for (const line of plain(input)) {
    const match = line.trim().match(/^(\S+)\s+(stable|experimental|under development|beta|deprecated|removed)\s+(true|false)$/i);
    if (!match) {
      // An unfamiliar lifecycle stage must not look like a removed feature.
      if (/^\S+\s+.+\s+(true|false)$/i.test(line.trim())) deny();
      continue;
    }
    if (!name(match[1])) continue;
    const [, key, stage, enabled] = match;
    if (features.has(key)) deny();
    features.set(key, { stage: stage.toLowerCase(), enabled: enabled.toLowerCase() === 'true' });
  }
  if (!features.size) deny();
  return { features: ordered(features) };
}

// Help is untrusted. Match only declaration columns. Never scrape examples,
// default values, arbitrary descriptions or free text as capability names.
export function parseToolHelp(input, { bin, command = '' } = {}) {
  let section = bin === 'hc' ? 'commands' : '';
  const commands = new Map(), flags = new Map();
  const addFlag = (scope, s, param) => {
    if (!name(s.replace(/^-+/, ''))) return;
    const key = [scope, s].filter(Boolean).join(' ');
    const shape = param ? hash(param) : null;
    if (!flags.has(key) || shape) flags.set(key, shape);
  };
  const commandPath = text => {
    const path = text.split(/\s+/).slice(0, 4);
    if (!path.every(name)) return null;
    const value = path.join(' ');
    return !command || value === command || value.startsWith(command + ' ') ? value : command + ' ' + value;
  };
  for (let line of plain(input)) {
    if (line.length > 2048 || /[\x00-\x08\x0b-\x1f\x7f\u202a-\u202e\u2066-\u2069]/.test(line)) continue;
    if (/^usage/i.test(line)) { section = ''; continue; }
    if (/^(?:(?:available )?(?:sub)?commands?|terminals|talk to programs|no terminal|more)\s*:?\s*$/i.test(line)) {
      section = 'commands'; continue;
    }
    // Core prints global flags as a comma-separated sentence over two
    // lines. Accept only declaration tokens outside the parentheticals.
    if (bin === 'hc' && !command && (/^Options: --/.test(line) || (section === 'inline' && /^--/.test(line)))) {
      const row = line.replace(/^Options:\s*/, '').replace(/\([^()]*\)/g, '');
      for (const group of row.split(',')) {
        const keys = group.trim().replace(/\.$/, '').trim().split(/\s+/);
        if (keys.every(k => /^--?[a-zA-Z][\w-]*$/.test(k))) for (const k of keys) addFlag('', k);
      }
      section = line.endsWith(',') ? 'inline' : 'ignore';
      continue;
    }
    if (/^(?:options?|flags|global options?)\s*:/i.test(line)) { section = 'flags'; continue; }
    if (/^(?:filters|global):/i.test(line)) {
      section = 'grouped';
      line = line.replace(/^\w+:/, '  ');
    } else if (/^(?:examples?\s*$|[A-Za-z][\w -]*:)/i.test(line)) {
      // End the declaration table at unrecognized headings too. BB appends
      // context, a URL and command examples directly below the real verbs.
      section = 'ignore'; continue;
    }
    if (section === 'ignore') continue;
    if (section !== 'commands' && /^\s{1,10}--?[a-zA-Z]/.test(line)) {
      const declaration = line.trim().split(section === 'grouped' ? /\s{2,}(?![\s-])/ : /\s{2,}/, 1)[0];
      for (const [, flag, param] of declaration.matchAll(/(?:^|[\s,])(--?[a-zA-Z][\w-]*)(?:[= ]+((?:<[^>]{1,48}>|\[[^\]]{1,48}\]|[A-Z_]{2,24})(?:\.\.\.)?))?/g)) {
        addFlag(command, flag, param);
      }
      continue;
    }
    if (section !== 'commands' || !/^ {1,4}[a-z]/.test(line)) continue;
    const syntax = line.trim().split(/\s{2,}|\t/, 1)[0];
    const names = syntax.match(/^(?:[a-z][\w-]* ){0,2}[a-z][\w-]*(?:\|[a-z][\w-]*)*(?=\s*(?:<|\[|\(|-|$))/)?.[0];
    if (!names) continue;
    const parts = names.split(' '), last = parts.pop();
    for (const verb of last.split('|')) {
      const path = commandPath([...parts, verb].join(' '));
      if (!path) continue;
      commands.set(path, hash(syntax.slice(names.length).trim()));
      for (const [, flag] of syntax.matchAll(/(?:^|[\s[(|])(--[a-z][\w-]*)/g)) addFlag(path, flag);
    }
  }
  if (!commands.size && !flags.size) deny();
  return { commands: ordered(commands), flags: ordered(flags) };
}

// npm reads user and project configs. Give public metadata probes a
// disposable, unconfigured home and working directory.
export async function publicProbe(path, run) {
  const cwd = await mkdtemp(join(tmpdir(), 'df-radar-'));
  try {
    return await run({ cwd, env: { PATH: path, HOME: cwd, XDG_CONFIG_HOME: cwd, XDG_STATE_HOME: cwd,
      XDG_CACHE_HOME: cwd, TMPDIR: cwd, LANG: 'C', LC_ALL: 'C', CI: '1', NO_COLOR: '1', TERM: 'dumb' } });
  } finally { await rm(cwd, { recursive: true, force: true }); }
}

export async function latestVersion({ bin, packages }, { runner = defaultRunner, pkg, candidateDir,
  env = process.env, timeoutMs = 20_000 } = {}) {
  // Private distribution overrides are advisory. Never use environment
  // metadata to choose what the managed npm or Core updater installs.
  const channel = candidateDir ?? (!pkg && ['agy', 'pi'].includes(bin) ? env.DF_RADAR_CANDIDATE_DIR : undefined);
  if (channel !== undefined) {
    let file;
    try {
      if (!isAbsolute(channel) || !name(bin) || await realpath(channel) !== channel) return null;
      file = await open(join(channel, bin + '.json'), constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
      const st = await file.stat();
      if (!st.isFile() || st.nlink !== 1 || st.size > 4096) return null;
      const buf = Buffer.alloc(4097);
      const { bytesRead } = await file.read(buf);
      if (bytesRead !== st.size) return null;
      return version(JSON.parse(buf.toString('utf8', 0, bytesRead)).version);
    } catch (error) { if (error.code !== 'ENOENT') return null; }
    finally { await file?.close(); }
  }
  const manifest = releaseManifest(bin);
  const dependency = pkg ?? (packages?.length === 1 ? packages[0] : undefined);
  if (!manifest && !dependency) return null;
  try {
    const result = await publicProbe(env.PATH, sandbox => runner(manifest ? 'curl' : 'npm',
      manifest ? ['-qfsS', '--proto', '=https', '--max-time', '15', '--max-filesize', '262144', manifest] : ['view', dependency, 'version'],
      { ...sandbox, timeoutMs, maxBuffer: 262144 }));
    if (result.code !== 0 || Buffer.byteLength(result.stdout) > 262144) return null;
    return version(manifest ? JSON.parse(result.stdout).version : result.stdout.trim());
  } catch { return null; }
}

export async function captureTool(spec, { runner = defaultRunner, home = homedir(), env = process.env,
  commandExists = cmd => defaultCommandExists(cmd, env), pathExists, candidateDir, knownLatest } = {}) {
  const { bin, name: tool } = spec;
  let layout, pkg;
  for (const dependency of spec.packages ?? []) {
    layout = await managedNpmInstall(home, dependency, bin, pathExists);
    if (layout) { pkg = dependency; break; }
  }
  if (!layout && !await commandExists(bin)) return null;
  const probes = {}, unavailable = [];
  const isolated = { PATH: env.PATH, HOME: home, LANG: 'C', LC_ALL: 'C', CI: '1', NO_COLOR: '1', TERM: 'dumb' };
  for (const key of ['XDG_RUNTIME_DIR', 'XDG_CONFIG_HOME', 'XDG_STATE_HOME', 'XDG_CACHE_HOME', 'HC_SESSION']) {
    if (env[key]) isolated[key] = env[key];
  }
  async function read(args, sandbox = { env: isolated, cwd: tmpdir() }) {
    const result = await runner(layout?.bin ?? bin, args, {
      ...sandbox, timeoutMs: 12_000, maxBuffer: 2 ** 20 });
    if (result.code !== 0) deny();
    const out = result.stdout || result.stderr;
    if (!out || Buffer.byteLength(out) > 2 ** 20) deny();
    return out;
  }
  const probe = async (id, inspect) => {
    try { probes[id] = await inspect(); } catch { unavailable.push(id); }
  };
  let installed = null;
  try { installed = versionLine(await read(['--version'])); } catch { /* May be managed but missing its bin. */ }
  if (layout) {
    try {
      const pinned = version(JSON.parse(await readFile(layout.file, 'utf8')).version);
      if (pinned && pinned !== installed) unavailable.push('runtime_version');
      installed = pinned ?? installed;
    } catch { /* report below */ }
  }
  if (!installed) unavailable.push('version');
  const latest = knownLatest === undefined ? await latestVersion(spec, { runner, pkg, candidateDir, env }) : version(knownLatest);
  if (!latest) unavailable.push('latest');
  await probe('help', async () => parseToolHelp(await read(['--help']), { bin }));
  if (probes.help) for (const command of groups[bin] ?? []) {
    await probe('help ' + command, async () => parseToolHelp(await read([...command.split(' '), '--help']), { bin, command }));
  }
  if (bin === 'hc') await probe('openrpc', async () => parseOpenRpc(await read(['schema'])));
  if (bin === 'codex') await probe('features', async () => parseFeatures(await read(['features', 'list'])));
  return { tool, installed, latest, probes: ordered(Object.entries(probes)), unavailable: unavailable.sort() };
}

export async function captureSnapshot({ tools, now = new Date(), knownLatest = {}, ...options } = {}) {
  const snapshot = { schema: 'df.tool-snapshot.v1', language: 'en', observedAt: isoTime(now), tools: {} };
  const selected = fleetTools.filter(t => !t.desktop && (!tools || tools.includes(t.name)));
  for (const spec of selected) {
    const row = await captureTool(spec, { ...options, knownLatest: knownLatest[spec.name] });
    if (row) snapshot.tools[spec.name] = row;
  }
  return snapshot;
}

export function radarAlerts(snapshot) {
  return Object.values(snapshot.tools).map(row => minorAlert(row.tool, row.installed, row.latest)).filter(Boolean);
}

export async function runRadar(options = {}) {
  const { dir = join(homedir(), '.local/state/darkfactory/radars'), dryRun = true } = options;
  if (!isAbsolute(dir)) throw Error('radar_absolute_directory_required');
  const snapshot = await captureSnapshot(options);
  return { snapshot, alerts: radarAlerts(snapshot), ...await recordSnapshots(dir, [snapshot], { dryRun }) };
}

if (process.argv[1] && pathToFileURL(resolve(process.argv[1])).href === import.meta.url) {
  try {
    const { values } = parseArgs({ options: { dir: { type: 'string' }, 'candidate-dir': { type: 'string' },
      apply: { type: 'boolean' }, 'dry-run': { type: 'boolean' } } });
    if (values.apply && values['dry-run']) throw Error('choose_one_mode');
    console.log(JSON.stringify(await runRadar({ dir: values.dir, candidateDir: values['candidate-dir'],
      dryRun: !values.apply }), null, 2));
  } catch { console.error('tool_radar_failed'); process.exitCode = 1; }
}
