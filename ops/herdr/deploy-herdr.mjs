// SHA-stamped, idempotent deployer for Herdr host helpers (WAVE2-6).
//
// Copies versioned ops files from the Git worktree into the Herdr host
// target directory. Safety contract:
//   - every source file must resolve INSIDE repoRoot (symlink-aware, no
//     path traversal, no absolute escapes);
//   - .mjs/.js sources must pass `node --check` ESM syntax validation,
//     every other source must be non-empty;
//   - existing target files are backed up to `<name>.bak` before the first
//     overwrite;
//   - source permission bits (exec bit on .sh helpers) are preserved;
//   - identical content is skipped (no backup churn) so repeated runs are
//     truly idempotent;
//   - a `.herdr-deploy.json` manifest { sha, deployedAt, files: [{ name,
//     sha256 }] } is written atomically into the target directory;
//   - dry-run is the default everywhere: applyDeploy(plan) without options
//     changes nothing on disk, and the CLI requires --apply to write.
//
// CLI:
//   node ops/herdr/deploy-herdr.mjs --repo-root DIR --target-dir DIR \
//     --sha COMMIT --files a.mjs,b.sh [--dry-run|--apply]

import { execFile, spawnSync } from 'node:child_process';
import { isUtf8 } from 'node:buffer';
import { createHash, randomBytes } from 'node:crypto';
import { constants as fsConstants } from 'node:fs';
import { copyFile, lstat, mkdir, open, readFile, readdir, realpath, rename, rm, stat } from 'node:fs/promises';
import { basename, dirname, extname, isAbsolute, join, relative, resolve, sep } from 'node:path';
import { fileURLToPath } from 'node:url';
import { isDeepStrictEqual, parseArgs, promisify } from 'node:util';

const execFileAsync = promisify(execFile);

export const MANIFEST_NAME = '.herdr-deploy.json';
const APP_MANIFEST_NAME = '.herdr-app-deploy.json';
const PREVIEW_RENDERER = 'mods/file-preview/render.py';
const JS_EXTENSIONS = new Set(['.mjs', '.js', '.cjs']);

function isPlainObject(value) {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

function sha256Hex(buffer) {
  return createHash('sha256').update(buffer).digest('hex');
}

// --- Comment-aware mod import / keys.json gate ------------------------------

const PARENT_IMPORT_PATTERN = /(?:\b(?:from|import)\s*|\bimport\s*\(\s*)["'`]\.\.\//;
const WHITESPACE_PATTERN = /\s/;
const REGEX_FLAG_PATTERN = /[a-z]/i;
const NUMBER_PART_PATTERN = /[0-9A-Za-z_.]/;
const REGEX_PREFIX_CHARS = new Set([
  '(', '[', '{', ',', ';', ':', '=', '!', '&', '|', '?', '+', '-', '*', '%', '^', '~', '<', '>',
]);
const REGEX_PREFIX_KEYWORDS = new Set([
  'return', 'case', 'throw', 'in', 'of', 'typeof', 'void', 'delete', 'new',
  'yield', 'await', 'else', 'do', 'default', 'instanceof',
]);

function isLineTerminator(ch) {
  return ch === '\n' || ch === '\r' || ch === '\u2028' || ch === '\u2029';
}

function isIdentStart(ch) {
  return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch === '_' || ch === '$';
}

function isIdentPart(ch) {
  return isIdentStart(ch) || (ch >= '0' && ch <= '9');
}

function regexCanStartAfter(prev) {
  if (prev === '') return true;
  if (prev === 'value') return false;
  if (prev.length === 1) return REGEX_PREFIX_CHARS.has(prev);
  return REGEX_PREFIX_KEYWORDS.has(prev);
}

function scanIdentifier(input, start) {
  let end = start + 1;
  while (end < input.length && isIdentPart(input[end])) end++;
  return end;
}

function scanNumberToken(input, start) {
  let end = start + 1;
  while (end < input.length && NUMBER_PART_PATTERN.test(input[end])) end++;
  return end;
}

function scanQuotedString(input, start, quote) {
  let i = start + 1;
  while (i < input.length) {
    const ch = input[i];
    if (ch === '\\') {
      i += 2;
      continue;
    }
    if (ch === quote) return i + 1;
    i++;
  }
  return input.length;
}

// Scan a regex literal starting at "/", honoring escapes and character
// classes. Returns -1 when the token is division or an unterminated regex.
function scanRegexLiteral(input, start) {
  let i = start + 1;
  let inClass = false;
  while (i < input.length) {
    const ch = input[i];
    if (isLineTerminator(ch)) return -1;
    if (ch === '\\') {
      i += 2;
      continue;
    }
    if (inClass) {
      if (ch === ']') inClass = false;
      i++;
      continue;
    }
    if (ch === '[') {
      inClass = true;
      i++;
      continue;
    }
    if (ch === '/') {
      i++;
      while (i < input.length && REGEX_FLAG_PATTERN.test(input[i])) i++;
      return i;
    }
    i++;
  }
  return -1;
}

function skipLineComment(input, start) {
  let i = start + 2;
  while (i < input.length && !isLineTerminator(input[i])) i++;
  return i;
}

function skipBlockComment(input, start) {
  let i = start + 2;
  while (i < input.length && !(input[i] === '*' && input[i + 1] === '/')) i++;
  return i < input.length ? i + 2 : input.length;
}

function scanTemplateLiteral(input, start) {
  const out = ['`'];
  let i = start + 1;
  while (i < input.length) {
    const ch = input[i];
    if (ch === '\\') {
      const end = Math.min(i + 2, input.length);
      out.push(input.slice(i, end));
      i = end;
      continue;
    }
    if (ch === '`') {
      out.push('`');
      return { text: out.join(''), index: i + 1 };
    }
    if (ch === '$' && input[i + 1] === '{') {
      out.push('${');
      const expr = stripCode(input, i + 2, true);
      out.push(expr.text);
      i = expr.index;
      if (i < input.length && input[i] === '}') {
        out.push('}');
        i++;
      }
      continue;
    }
    out.push(ch);
    i++;
  }
  return { text: out.join(''), index: input.length };
}

function stripCode(input, start, stopAtTemplateExprBrace) {
  const out = [];
  let i = start;
  let prev = '';
  let braceDepth = 0;
  while (i < input.length) {
    const ch = input[i];
    if (stopAtTemplateExprBrace) {
      if (ch === '}') {
        if (braceDepth === 0) return { text: out.join(''), index: i };
        braceDepth--;
        out.push(ch);
        i++;
        prev = ch;
        continue;
      }
      if (ch === '{') {
        braceDepth++;
        out.push(ch);
        i++;
        prev = ch;
        continue;
      }
    }
    if (WHITESPACE_PATTERN.test(ch)) {
      out.push(ch);
      i++;
      continue;
    }
    if (ch === '/' && input[i + 1] === '/') {
      out.push(' ');
      i = skipLineComment(input, i);
      continue;
    }
    if (ch === '/' && input[i + 1] === '*') {
      out.push(' ');
      i = skipBlockComment(input, i);
      continue;
    }
    if (ch === '/' && regexCanStartAfter(prev)) {
      const end = scanRegexLiteral(input, i);
      if (end !== -1) {
        out.push(input.slice(i, end));
        i = end;
        prev = 'value';
        continue;
      }
    }
    if (ch === '"' || ch === "'") {
      const end = scanQuotedString(input, i, ch);
      out.push(input.slice(i, end));
      i = end;
      prev = 'value';
      continue;
    }
    if (ch === '`') {
      const template = scanTemplateLiteral(input, i);
      out.push(template.text);
      i = template.index;
      prev = 'value';
      continue;
    }
    if (isIdentStart(ch)) {
      const end = scanIdentifier(input, i);
      const word = input.slice(i, end);
      out.push(word);
      i = end;
      prev = word;
      continue;
    }
    if (ch >= '0' && ch <= '9') {
      const end = scanNumberToken(input, i);
      out.push(input.slice(i, end));
      i = end;
      prev = 'value';
      continue;
    }
    out.push(ch);
    i++;
    prev = ch;
  }
  return { text: out.join(''), index: input.length };
}

// Deterministic JS comment stripper used by the one-bug mechanical gate.
// Removes // line comments (terminating on all ECMAScript line terminators)
// and /* ... */ block comments (collapsed to a single space so adjacent tokens
// never fuse) while copying single-quoted, double-quoted, template, and regex
// literals verbatim, including backslash escapes and nested ${...} expressions.
export function stripJsComments(source) {
  const input = typeof source === 'string'
    ? source
    : Buffer.isBuffer(source) ? source.toString('utf8') : String(source);
  return stripCode(input, 0, false).text;
}

export function checkModParentImport(source, name = '') {
  const stripped = stripJsComments(source);
  if (PARENT_IMPORT_PATTERN.test(stripped)) throw new Error(`mod_parent_import:${name}`);
  return stripped;
}

export function checkKeysModColon(keys, modDirs = []) {
  const parsed = typeof keys === 'string' || Buffer.isBuffer(keys)
    ? JSON.parse(Buffer.isBuffer(keys) ? keys.toString('utf8') : keys)
    : keys;
  const dirs = modDirs instanceof Set ? modDirs : new Set(modDirs);
  const inspect = value => {
    if (typeof value === 'string') {
      const colon = value.indexOf(':');
      if (colon > 0 && dirs.has(value.slice(0, colon))) {
        throw new Error(`mod_colon_command:${value}`);
      }
      return;
    }
    if (Array.isArray(value)) {
      for (const item of value) inspect(item);
      return;
    }
    if (isPlainObject(value)) {
      for (const item of Object.values(value)) inspect(item);
    }
  };
  inspect(parsed);
}

// Containment check on canonicalized absolute paths. Both paths must be
// real (no symlink indirection) before comparison.
function isInside(rootReal, candidateReal) {
  if (candidateReal === rootReal) return true;
  const prefix = rootReal.endsWith(sep) ? rootReal : `${rootReal}${sep}`;
  return candidateReal.startsWith(prefix);
}

// ESM syntax validation through the same Node runtime that will execute the
// file. `node --check` honors the extension, so .mjs is validated as a
// module. Deterministic: same input, same verdict, no environment influence.
async function checkJsSyntax(file) {
  try {
    await execFileAsync(process.execPath, ['--check', file]);
    return { ok: true };
  } catch (error) {
    return { ok: false, reason: String(error.stderr || error.message).trim() };
  }
}

// lstat that tolerates absence. lstat (never stat) is used for every
// write-zone inspection so symlinks are seen as symlinks instead of being
// silently followed.
async function lstatOrNull(path) {
  try {
    return await lstat(path);
  } catch (error) {
    if (error.code === 'ENOENT') return null;
    throw error;
  }
}

function validateDeployArgs(repoRoot, targetDir, sha) {
  if (typeof repoRoot !== 'string' || !repoRoot) throw new TypeError('repo_root_required');
  if (typeof targetDir !== 'string' || !targetDir) throw new TypeError('target_dir_required');
  if (typeof sha !== 'string' || !/^[0-9a-f]{7,64}$/i.test(sha)) {
    throw new TypeError('sha_invalid');
  }
}

async function deployContext({ repoRoot, sha, skipGitVerify = false }) {
  const rootReal = await realpath(repoRoot).catch(() => {
    throw new Error('repo_root_missing');
  });

  // Provenance check: when the repo root carries a `.git` entry (directory
  // or worktree gitfile) the stamped sha must be the exact checked-out HEAD.
  const gitVerify = !skipGitVerify && (await lstatOrNull(join(rootReal, '.git'))) !== null;
  if (gitVerify) {
    let head;
    try {
      const { stdout } = await execFileAsync('git', ['-C', rootReal, 'rev-parse', 'HEAD']);
      head = stdout.trim().toLowerCase();
    } catch {
      throw new Error('git_verify_failed');
    }
    if (head !== sha.toLowerCase()) throw new Error('git_sha_mismatch');
  }
  return { rootReal, gitVerify };
}

// Builds the deterministic deploy plan. Throws on any contract violation:
// validation is fail-closed because a half-deployed helper set is worse
// than none.
export async function planDeploy({ repoRoot, targetDir, sha, files, skipGitVerify = false }) {
  validateDeployArgs(repoRoot, targetDir, sha);
  if (!Array.isArray(files) || files.length === 0) throw new TypeError('files_required');
  const { rootReal, gitVerify } = await deployContext({ repoRoot, sha, skipGitVerify });

  const entries = [];
  const seen = new Set();
  for (const file of files) {
    if (typeof file !== 'string' || !file.trim()) throw new TypeError('file_name_invalid');
    const name = file.trim();
    if (isAbsolute(name)) throw new Error(`source_path_absolute:${name}`);
    const nameKey = basename(name);
    if (seen.has(nameKey)) throw new Error(`duplicate_file_name:${nameKey}`);

    // Containment is checked twice: lexically on the resolved path (cheap
    // rejection of obvious traversal) and physically after realpath, which
    // also resolves symlink escapes. realpath failing means the source does
    // not exist — a hard error either way.
    const resolved = resolve(rootReal, name);
    let sourceReal;
    try {
      sourceReal = await realpath(resolved);
    } catch {
      throw new Error(`source_missing:${name}`);
    }
    if (!isInside(rootReal, sourceReal)) throw new Error(`source_escapes_repo:${name}`);

    const info = await stat(sourceReal);
    if (!info.isFile()) throw new Error(`source_not_file:${name}`);
    const content = await readFile(sourceReal);
    const extension = nameKey.slice(nameKey.lastIndexOf('.'));
    if (JS_EXTENSIONS.has(extension)) {
      const syntax = await checkJsSyntax(sourceReal);
      if (!syntax.ok) throw new Error(`source_syntax_invalid:${name}`);
    } else if (content.length === 0) {
      throw new Error(`source_empty:${name}`);
    }

    if (gitVerify) {
      // Per-file provenance: a HEAD match alone proves nothing about the
      // worktree — files may be dirty-modified, staged or untracked while
      // rev-parse still passes. Every deployed source must byte-match the
      // blob recorded at the stamped commit, so the bits landing on the
      // host are exactly what the audit chain pinned. `git show` fails
      // outright for untracked paths, and blob bytes diverge for modified
      // ones; both are hard rejections. The git-side path is derived from
      // the canonicalized source location, never from raw user input.
      const repoRelative = relative(rootReal, sourceReal).split(sep).join('/');
      let blob;
      try {
        const { stdout } = await execFileAsync(
          'git', ['-C', rootReal, 'show', `${sha.toLowerCase()}:${repoRelative}`],
          { encoding: 'buffer', maxBuffer: 64 * 1024 * 1024 });
        blob = stdout;
      } catch {
        throw new Error(`git_blob_unreadable:${name}`);
      }
      if (!Buffer.isBuffer(blob) || !blob.equals(content)) {
        throw new Error(`git_blob_mismatch:${name}`);
      }
    }

    seen.add(nameKey);
    entries.push({
      name: nameKey,
      relativePath: name,
      source: sourceReal,
      target: join(targetDir, nameKey),
      backup: join(targetDir, `${nameKey}.bak`),
      sha256: sha256Hex(content),
      bytes: content.length,
      mode: info.mode & 0o777,
      content,
    });
  }

  return {
    repoRoot: rootReal,
    targetDir,
    sha: sha.toLowerCase(),
    files: entries,
  };
}

function validateDfWebUrl(raw) {
  if (typeof raw !== 'string') throw new TypeError('df_web_url_invalid');
  const trimmed = raw.trim();
  if (!trimmed) return '';
  if (!/^https:\/\/[^/\s]+/i.test(trimmed) || /["'\\\s\u0000-\u001f\u007f]/.test(trimmed) || trimmed.includes('__DF')) {
    throw new Error('df_web_url_invalid');
  }
  let parsed;
  try {
    parsed = new URL(trimmed);
  } catch {
    throw new Error('df_web_url_invalid');
  }
  if (parsed.protocol !== 'https:' || !parsed.hostname || parsed.username || parsed.password) {
    throw new Error('df_web_url_invalid');
  }
  return trimmed.replace(/\/+$/, '');
}

function readEnvString(env, name) {
  const raw = Object.hasOwn(env, name) ? env[name] : undefined;
  if (raw === undefined) return '';
  if (typeof raw !== 'string') throw new TypeError('df_web_url_invalid');
  return raw;
}

function resolveEnvCompatUrl(env, primaryName, legacyName) {
  const primary = validateDfWebUrl(readEnvString(env, primaryName));
  const legacy = validateDfWebUrl(readEnvString(env, legacyName));
  if (primary && legacy && primary !== legacy) {
    throw new Error(`env_conflict:${primaryName}:${legacyName}`);
  }
  return primary || legacy;
}

function resolveDefaultDfWebUrl(env) {
  if (!env || typeof env !== 'object') return '';
  const webUrl = resolveEnvCompatUrl(env, 'DF_WEB_URL', 'DF3_WEB_URL');
  const publicOrigin = resolveEnvCompatUrl(env, 'DF_PUBLIC_ORIGIN', 'DF3_PUBLIC_ORIGIN');
  return webUrl || publicOrigin;
}

function resolveCliWebUrl(values) {
  const hasPrimary = values['df-web-url'] !== undefined;
  const hasLegacy = values['df3-web-url'] !== undefined;
  if (!hasPrimary && !hasLegacy) return undefined;
  const primary = hasPrimary ? validateDfWebUrl(values['df-web-url']) : '';
  const legacy = hasLegacy ? validateDfWebUrl(values['df3-web-url']) : '';
  if (hasPrimary && hasLegacy && primary !== legacy) {
    throw new Error('df_web_url_conflict');
  }
  return hasPrimary ? primary : legacy;
}

function normalizeAppVars(vars, env = process.env) {
  if (!isPlainObject(vars)) throw new TypeError('vars_invalid');
  const replacements = new Map();
  for (const [inputKey, value] of Object.entries(vars)) {
    if (typeof value !== 'string') throw new TypeError('vars_invalid');
    const full = /^__DF_([A-Z0-9_]+?)__$/.exec(inputKey);
    const key = full !== null ? full[1] : /^[A-Z0-9_]+$/.test(inputKey) ? inputKey : null;
    if (key === null) throw new TypeError('vars_invalid');
    if (replacements.has(key)) throw new Error(`ambiguous_placeholder:${key}`);
    replacements.set(key, key === 'DF_WEB_URL' || key === 'DF3_WEB_URL' ? validateDfWebUrl(value) : value);
  }
  const hasPrimary = replacements.has('DF_WEB_URL');
  const hasLegacy = replacements.has('DF3_WEB_URL');
  let webUrl;
  if (hasPrimary && hasLegacy) {
    const primary = replacements.get('DF_WEB_URL');
    const legacy = replacements.get('DF3_WEB_URL');
    if (primary !== legacy) throw new Error('df_web_url_conflict');
    webUrl = primary;
  } else if (hasPrimary) {
    webUrl = replacements.get('DF_WEB_URL');
  } else if (hasLegacy) {
    webUrl = replacements.get('DF3_WEB_URL');
  } else {
    webUrl = resolveDefaultDfWebUrl(env);
  }
  replacements.set('DF_WEB_URL', webUrl);
  replacements.set('DF3_WEB_URL', webUrl);
  return replacements;
}

function reservedAppSegment(segment) {
  return segment === '.git' || segment === MANIFEST_NAME || segment === APP_MANIFEST_NAME || segment.endsWith('.bak');
}

function assertAppName(name) {
  if (typeof name !== 'string' || !name || isAbsolute(name) || name.includes('\0')) {
    throw new Error('app_name_invalid');
  }
  const segments = name.split('/');
  if (segments.some(segment => !segment || segment === '.' || segment === '..' || segment.includes('\\') || reservedAppSegment(segment))) {
    throw new Error(`app_name_invalid:${name}`);
  }
}

async function scanAppTree(root, base) {
  const entries = [];
  const dirents = await readdir(root, { withFileTypes: true });
  dirents.sort((a, b) => a.name < b.name ? -1 : a.name > b.name ? 1 : 0);
  for (const dirent of dirents) {
    const file = join(root, dirent.name);
    const name = relative(base, file).split(sep).join('/');
    if (dirent.isSymbolicLink()) throw new Error(`source_symlink:${name}`);
    if (!dirent.isFile() && !dirent.isDirectory()) throw new Error(`source_not_regular:${name}`);
    assertAppName(name);
    if (dirent.isDirectory()) {
      entries.push(...await scanAppTree(file, base));
      continue;
    }
    const info = await lstat(file);
    if (!info.isFile()) throw new Error(`source_not_regular:${name}`);
    entries.push({
      name,
      relativePath: name,
      source: file,
      mode: info.mode & 0o777,
      content: await readFile(file),
    });
  }
  return entries;
}

// Verifies the complete scanned app tree against the pinned Git tree without
// spawning one git process per file.
async function verifyAppGitTree({ rootReal, sha, sourceReal, entries }) {
  const appRelative = relative(rootReal, sourceReal).split(sep).join('/');
  let stdout;
  try {
    ({ stdout } = await execFileAsync(
      'git', ['-C', rootReal, 'ls-tree', '-r', '-z', `${sha.toLowerCase()}:${appRelative}`],
      { maxBuffer: 64 * 1024 * 1024 }));
  } catch {
    throw new Error('git_tree_unreadable');
  }
  const disk = new Map(entries.map(entry => [entry.name, entry]));
  for (const record of stdout.split('\0').filter(Boolean)) {
    const match = /^(100644|100755) blob ([a-f0-9]{40}|[a-f0-9]{64})\t([\s\S]+)$/.exec(record);
    if (!match) throw new Error('git_tree_nonregular');
    const [, mode, oid, name] = match;
    const entry = disk.get(name);
    if (!entry) throw new Error(`git_file_missing:${name}`);
    if ((mode === '100755') !== Boolean(entry.mode & 0o100)) throw new Error(`git_mode_mismatch:${name}`);
    const hash = createHash(oid.length === 40 ? 'sha1' : 'sha256')
      .update(`blob ${entry.content.length}\0`)
      .update(entry.content)
      .digest('hex');
    if (hash !== oid) throw new Error(`git_blob_mismatch:${name}`);
    disk.delete(name);
  }
  if (disk.size) throw new Error(`git_file_untracked:${disk.keys().next().value}`);
}

function renderAppContent(raw, name, replacements) {
  if (!isUtf8(raw)) {
    if (raw.includes(Buffer.from('__DF_'))) throw new Error(`source_binary_placeholder:${name}`);
    return raw;
  }
  // Keep adjacent tokens separate while allowing double underscores inside a name.
  const token = /__DF_((?:(?!____DF_)[A-Z0-9_])+)__/g;
  const rendered = raw.toString('utf8').replace(token,
    (marker, key) => replacements.has(key) ? replacements.get(key) : marker);
  const missing = token.exec(rendered);
  if (missing) throw new Error(`unresolved_placeholder:${missing[1]}:${name}`);
  return Buffer.from(rendered, 'utf8');
}

function validateRenderedContent(content, name, source) {
  const extension = extname(name);
  if (extension === '.py') {
    if (!isUtf8(content) || content.length === 0 || !content.toString('utf8').trim() || content.includes(0)) {
      throw new Error(`rendered_python_invalid:${name}`);
    }
    const syntax = spawnSync('python3', ['-I', '-B', '-c', 'import sys; compile(sys.stdin.buffer.read(), "<rendered>", "exec")'], {
      input: content,
      stdio: ['pipe', 'ignore', 'ignore'],
    });
    if (syntax.error?.code === 'ENOENT') {
      // The Node-only planner can copy the literal renderer. Any generated Python must be compiled.
      if (name === PREVIEW_RENDERER && content.equals(source)) return;
      throw new Error(`python_validator_unavailable:${name}`);
    }
    if (syntax.error) throw new Error(`python_validator_unavailable:${name}`, { cause: syntax.error });
    if (syntax.status !== 0) throw new Error(`rendered_python_invalid:${name}`);
    return;
  }
  if (!['.json', '.js', '.mjs'].includes(extension)) return;
  if (!isUtf8(content)) throw new Error(`rendered_${extension === '.json' ? 'json' : 'js'}_invalid:${name}`);
  if (extension === '.json') {
    try {
      JSON.parse(content.toString('utf8'));
    } catch {
      throw new Error(`rendered_json_invalid:${name}`);
    }
    return;
  }
  const syntax = spawnSync(process.execPath, ['--input-type=module', '--check', '-'], {
    input: content,
    stdio: ['pipe', 'ignore', 'ignore'],
  });
  if (syntax.status !== 0) throw new Error(`rendered_js_invalid:${name}`);
}

// Plans a nested Herdr app deploy. Source bytes are read once, pinned before
// rendering when Git provenance is active, and never imported or executed.
export async function planAppDeploy({
  repoRoot,
  appSubdir = 'ops/herdr/app',
  targetDir,
  sha,
  vars = {},
  env = process.env,
  skipGitVerify = false,
}) {
  validateDeployArgs(repoRoot, targetDir, sha);
  if (typeof skipGitVerify !== 'boolean') throw new TypeError('skip_git_verify_invalid');
  const { rootReal, gitVerify } = await deployContext({ repoRoot, sha, skipGitVerify });
  const replacements = normalizeAppVars(vars, env);
  if (typeof appSubdir !== 'string' || !appSubdir.trim()) throw new TypeError('app_subdir_invalid');

  const source = resolve(rootReal, appSubdir);
  const sourceRelative = relative(rootReal, source);
  if (source === rootReal) throw new Error('app_source_root');
  if (!isInside(rootReal, source)) throw new Error(`source_escapes_repo:${appSubdir}`);
  if (sourceRelative.split(sep).includes('.git')) throw new Error(`source_git_segment:${appSubdir}`);
  const sourceReal = await realpath(source).catch(() => {
    throw new Error('app_source_missing');
  });
  if (sourceReal !== source) throw new Error('app_source_symlink');

  const targetRoot = resolve(targetDir);
  if (isInside(source, targetRoot) || isInside(targetRoot, source)) {
    throw new Error('source_target_overlap');
  }

  const entries = await scanAppTree(source, source);
  if (entries.length === 0) throw new Error('app_source_empty');
  if (gitVerify) await verifyAppGitTree({ rootReal, sha, sourceReal: source, entries });

  const modDirs = new Set();
  const modsRoot = join(source, 'mods');
  const modsInfo = await lstatOrNull(modsRoot);
  if (modsInfo !== null && !modsInfo.isSymbolicLink() && modsInfo.isDirectory()) {
    for (const dirent of await readdir(modsRoot, { withFileTypes: true })) {
      if (dirent.isDirectory()) modDirs.add(dirent.name);
    }
  }

  for (const entry of entries) {
    if (entry.name === PREVIEW_RENDERER) entry.mode = 0o700;
    const rendered = renderAppContent(entry.content, entry.name, replacements);
    validateRenderedContent(rendered, entry.name, entry.content);
    if (/^mods\/[^/]+\/.*\.(?:js|mjs)$/.test(entry.name)) {
      checkModParentImport(rendered.toString('utf8'), entry.name);
    }
    if (entry.name === 'keys.json') {
      checkKeysModColon(rendered.toString('utf8'), modDirs);
    }
    entry.content = rendered;
    entry.sha256 = sha256Hex(rendered);
    entry.bytes = rendered.length;
    entry.target = join(targetRoot, entry.name);
    entry.backup = join(targetRoot, `${entry.name}.bak`);
  }

  return {
    repoRoot: rootReal,
    targetDir: targetRoot,
    sha: sha.toLowerCase(),
    appSubdir: relative(rootReal, source).split(sep).join('/'),
    files: entries,
  };
}

// Atomic write: exclusive-create a random-named sibling temp file (the
// random suffix plus "wx" make collisions and pre-planted symlink attacks
// impossible), write it fully, then rename over the target. rename(2) is
// atomic on POSIX within one filesystem, and the temp file always lives in
// the same directory as the target, so the rename never crosses mounts.
async function writeAtomic(file, content, mode, { exactMode = false } = {}) {
  const tmp = `${file}.tmp-${process.pid}-${randomBytes(8).toString('hex')}`;
  let created = false;
  try {
    const handle = await open(tmp, 'wx', mode);
    created = true;
    try {
      await handle.writeFile(content);
      if (exactMode) await handle.chmod(mode);
    } finally {
      await handle.close();
    }
    await rename(tmp, file);
  } catch (error) {
    if (created) await rm(tmp, { force: true }).catch(() => {});
    throw error;
  }
}

// Applies a plan. Default is dry-run: the full action list is computed but
// nothing is written. Returns per-file actions plus the manifest object so
// callers (and tests) can verify exactly what happened or would happen.
async function applyFiles(plan, dryRun, manifestName, preflighted = false) {
  if (!isPlainObject(plan) || !Array.isArray(plan.files)) {
    throw new TypeError('plan_invalid');
  }
  const actions = [];
  const manifestFiles = [];

  if (!dryRun && !preflighted) {
    await mkdir(plan.targetDir, { recursive: true });
    // lstat (never stat) every target/backup parent. Normally this is the
    // target directory itself because plans deploy flat, but checking the
    // concrete parent of each write keeps applyDeploy fail-closed even for a
    // malformed hand-built plan. A symlinked parent is not a directory under
    // lstat, so it cannot redirect writes outside the audited zone.
    const parents = new Set([plan.targetDir]);
    for (const entry of plan.files) {
      parents.add(dirname(entry.target));
      parents.add(dirname(entry.backup));
    }
    for (const parent of parents) {
      const parentInfo = await lstatOrNull(parent);
      if (parentInfo === null || parentInfo.isSymbolicLink() || !parentInfo.isDirectory()) {
        throw new Error('target_dir_not_directory');
      }
    }
  }

  for (const entry of plan.files) {
    // Symlinks at the target or backup path are refused outright: copying
    // through a target symlink would leak host file content into backups,
    // and a planted backup symlink must never be followed or clobbered.
    const targetInfo = await lstatOrNull(entry.target);
    if (targetInfo !== null && targetInfo.isSymbolicLink()) {
      throw new Error(`target_is_symlink:${entry.name}`);
    }
    const backupInfo = await lstatOrNull(entry.backup);
    if (backupInfo !== null && backupInfo.isSymbolicLink()) {
      throw new Error(`backup_is_symlink:${entry.name}`);
    }

    let existing = null;
    if (targetInfo !== null) {
      existing = await readFile(entry.target);
    }

    const alreadyCurrent = existing !== null && sha256Hex(existing) === entry.sha256;
    if (alreadyCurrent) {
      const renderer = entry.name === PREVIEW_RENDERER;
      const targetMode = targetInfo.mode & 0o7777;
      if (renderer && targetMode !== 0o700) {
        if (!dryRun) await writeAtomic(entry.target, entry.content, entry.mode, { exactMode: true });
        actions.push({
          name: entry.name,
          action: dryRun ? 'would-repair-mode' : 'mode-repaired',
          backup: false,
          bytes: entry.bytes,
        });
      } else {
        actions.push({ name: entry.name, action: 'unchanged', backup: false });
      }
      manifestFiles.push({ name: entry.name, sha256: entry.sha256 });
      continue;
    }

    // The .bak captures the pre-deploy state exactly once: an existing
    // backup is the original and is never clobbered or rotated away.
    const backup = existing !== null && backupInfo === null;
    if (!dryRun) {
      if (backup) {
        try {
          await copyFile(entry.target, entry.backup, fsConstants.COPYFILE_EXCL);
        } catch (error) {
          // EEXIST means a backup materialized between lstat and copy:
          // the original backup wins, the race loser keeps no state.
          if (error.code !== 'EEXIST') throw error;
        }
      }
      await writeAtomic(entry.target, entry.content, entry.mode,
        { exactMode: entry.name === PREVIEW_RENDERER });
    }
    actions.push({
      name: entry.name,
      action: dryRun ? 'would-copy' : 'copied',
      backup,
      bytes: entry.bytes,
    });
    manifestFiles.push({ name: entry.name, sha256: entry.sha256 });
  }

  const manifest = {
    sha: plan.sha,
    deployedAt: new Date().toISOString(),
    files: manifestFiles,
  };

  if (!dryRun) {
    if (manifestName === APP_MANIFEST_NAME && actions.length > 0 && actions.every(action => action.action === 'unchanged')) {
      let receiptText = null;
      try {
        receiptText = await readFile(join(plan.targetDir, manifestName), 'utf8');
      } catch (error) {
        if (error.code !== 'ENOENT') throw error;
      }
      let receipt = null;
      if (receiptText !== null) {
        try {
          receipt = JSON.parse(receiptText);
        } catch {
          receipt = null;
        }
      }
      if (isPlainObject(receipt) && receipt.sha === manifest.sha &&
          typeof receipt.deployedAt === 'string' && !Number.isNaN(Date.parse(receipt.deployedAt)) &&
          isDeepStrictEqual(receipt.files, manifest.files)) {
        return { dryRun, actions, manifest: receipt, manifestUnchanged: true };
      }
    }
    await writeAtomic(join(plan.targetDir, manifestName), `${JSON.stringify(manifest, null, 2)}\n`);
  }

  return { dryRun, actions, manifest };
}

export async function applyDeploy(plan, { dryRun = true } = {}) {
  return applyFiles(plan, dryRun, MANIFEST_NAME);
}

function validateAppWriteSet(plan) {
  if (!isPlainObject(plan) || !Array.isArray(plan.files) || plan.files.length === 0 ||
      typeof plan.targetDir !== 'string' || !isAbsolute(plan.targetDir) ||
      typeof plan.sha !== 'string' || !/^[0-9a-f]{7,64}$/i.test(plan.sha)) {
    throw new TypeError('plan_invalid');
  }
  const dirs = new Set();
  const leaves = new Map();
  const names = new Set();
  function registerDir(dir) {
    if (dirs.has(dir)) return;
    const parent = dirname(dir);
    if (parent !== dir) registerDir(parent);
    dirs.add(dir);
  }
  function registerLeaf(file, kind, name) {
    if (leaves.has(file)) throw new TypeError('plan_invalid');
    registerDir(dirname(file));
    leaves.set(file, { kind, name });
  }

  for (const entry of plan.files) {
    if (!isPlainObject(entry)) throw new TypeError('plan_invalid');
    try {
      assertAppName(entry.name);
    } catch {
      throw new TypeError('plan_invalid');
    }
    if (names.has(entry.name)) throw new TypeError('plan_invalid');
    names.add(entry.name);
    if (entry.target !== join(plan.targetDir, entry.name) ||
        entry.backup !== join(plan.targetDir, `${entry.name}.bak`) ||
        !Buffer.isBuffer(entry.content) ||
        sha256Hex(entry.content) !== entry.sha256 ||
        entry.bytes !== entry.content.length ||
        !Number.isInteger(entry.mode) || entry.mode < 0 || entry.mode > 0o777) {
      throw new TypeError('plan_invalid');
    }
    registerLeaf(entry.target, 'target', entry.name);
    registerLeaf(entry.backup, 'backup', entry.name);
  }
  registerLeaf(join(plan.targetDir, APP_MANIFEST_NAME), 'manifest', APP_MANIFEST_NAME);
  for (const leaf of leaves.keys()) {
    if (dirs.has(leaf)) throw new TypeError('plan_invalid');
  }
  return { dirs, leaves };
}

// Validates the complete nested write zone before creating or copying
// anything. Existing directory components must be real directories and every
// existing leaf must be a regular file, never a symlink or special file.
async function preflightAppWriteZone(plan) {
  const { dirs, leaves } = validateAppWriteSet(plan);
  const missing = [];
  for (const dir of dirs) {
    const info = await lstatOrNull(dir);
    if (info === null) missing.push(dir);
    else if (info.isSymbolicLink() || !info.isDirectory()) throw new Error('target_dir_not_directory');
  }
  for (const [file, leaf] of leaves) {
    const info = await lstatOrNull(file);
    if (info === null) continue;
    if (info.isSymbolicLink()) throw new Error(`${leaf.kind}_is_symlink:${leaf.name}`);
    if (!info.isFile()) throw new Error(`${leaf.kind}_not_regular:${leaf.name}`);
  }
  return missing;
}

export async function applyAppDeploy(plan, { apply = false } = {}) {
  if (typeof apply !== 'boolean') throw new TypeError('apply_invalid');
  const missing = await preflightAppWriteZone(plan);
  if (apply) {
    for (const dir of missing) await mkdir(dir);
  }
  return applyFiles(plan, !apply, APP_MANIFEST_NAME, true);
}

// --- CLI ---------------------------------------------------------------------

function parseCli(argv) {
  const { values } = parseArgs({
    args: argv,
    options: {
      'repo-root': { type: 'string' },
      'target-dir': { type: 'string' },
      sha: { type: 'string' },
      files: { type: 'string' },
      'app-dir': { type: 'string' },
      'vars-file': { type: 'string' },
      'df-web-url': { type: 'string' },
      'df3-web-url': { type: 'string' },
      'dry-run': { type: 'boolean', default: false },
      apply: { type: 'boolean', default: false },
      'skip-git-verify': { type: 'boolean', default: false },
      help: { type: 'boolean', default: false },
    },
    strict: true,
  });
  return values;
}

const USAGE = `usage: node deploy-herdr.mjs --repo-root DIR --target-dir DIR \\
  --sha COMMIT (--files a.mjs,b.sh|--app-dir ops/herdr/app [--vars-file vars.json] [--df-web-url URL]) \\
  [--dry-run|--apply]

Options:
  --repo-root DIR    Git worktree root the sources are copied from
  --target-dir DIR   Herdr host target directory
  --sha COMMIT       Git SHA stamped into the deploy manifest
  --files LIST       Comma-separated helper source files, relative to repo root
  --app-dir DIR      Herdr app source directory, normally relative to repo root
  --vars-file JSON   Trusted JSON object for app placeholders; bare NAME and
                     full __DF_NAME__ keys are accepted
  --df-web-url URL   Optional HTTPS URL for web UI links (falls back to
                     DF_WEB_URL / DF_PUBLIC_ORIGIN env, with 1-release compat
                     fallback to DF3_WEB_URL / DF3_PUBLIC_ORIGIN, or empty)
  --df3-web-url URL  1-release compatibility alias for --df-web-url
  --dry-run          Print planned actions without writing (default)
  --apply            Actually copy files, backups and manifest
  --skip-git-verify  Skip the git HEAD provenance check on --sha

Example:
  node ops/herdr/deploy-herdr.mjs --repo-root . --target-dir DIR \\
    --sha COMMIT --app-dir ops/herdr/app --vars-file deploy-vars.json --dry-run
`;

export async function main(argv, { out = process.stdout, err = process.stderr, env = process.env } = {}) {
  let values;
  try {
    values = parseCli(argv);
  } catch (error) {
    err.write(`${error.message}\n${USAGE}`);
    return 2;
  }
  if (values.help) {
    out.write(USAGE);
    return 0;
  }
  const hasFiles = values.files !== undefined;
  const hasAppDir = values['app-dir'] !== undefined;
  if (!values['repo-root'] || !values['target-dir'] || !values.sha || hasFiles === hasAppDir) {
    err.write(USAGE);
    return 2;
  }
  for (const name of ['repo-root', 'target-dir', 'sha', 'files', 'app-dir', 'vars-file', 'df-web-url', 'df3-web-url']) {
    if (values[name] === '' || ((name === 'df-web-url' || name === 'df3-web-url') && typeof values[name] === 'string' && values[name].trim() === '')) {
      err.write(`--${name} must not be empty\n`);
      return 2;
    }
  }
  if (!hasAppDir && values['vars-file'] !== undefined) {
    err.write('--vars-file requires --app-dir\n');
    return 2;
  }
  if (!hasAppDir && values['df-web-url'] !== undefined) {
    err.write('--df-web-url requires --app-dir\n');
    return 2;
  }
  if (!hasAppDir && values['df3-web-url'] !== undefined) {
    err.write('--df3-web-url requires --app-dir\n');
    return 2;
  }
  if (values.apply && values['dry-run']) {
    err.write('--apply and --dry-run are mutually exclusive\n');
    return 2;
  }
  const dryRun = !values.apply;
  const base = {
    repoRoot: values['repo-root'],
    targetDir: values['target-dir'],
    sha: values.sha,
    skipGitVerify: values['skip-git-verify'],
  };

  try {
    let plan;
    let result;
    let manifestName;
    if (hasAppDir) {
      let vars = {};
      if (values['vars-file'] !== undefined) {
        let parsed;
        try {
          parsed = JSON.parse(await readFile(values['vars-file'], 'utf8'));
        } catch {
          throw new Error('vars_file_invalid');
        }
        if (!isPlainObject(parsed) || Object.values(parsed).some(value => typeof value !== 'string')) {
          throw new Error('vars_file_invalid');
        }
        vars = parsed;
      }
      const cliWebUrl = resolveCliWebUrl(values);
      if (cliWebUrl !== undefined) {
        const cleaned = { ...vars };
        delete cleaned.DF_WEB_URL;
        delete cleaned.__DF_DF_WEB_URL__;
        delete cleaned.DF3_WEB_URL;
        delete cleaned.__DF_DF3_WEB_URL__;
        cleaned.DF_WEB_URL = cliWebUrl;
        vars = cleaned;
      }
      plan = await planAppDeploy({
        ...base,
        appSubdir: values['app-dir'],
        vars,
        env,
      });
      result = await applyAppDeploy(plan, { apply: values.apply });
      manifestName = APP_MANIFEST_NAME;
    } else {
      const files = values.files.split(',').map(name => name.trim()).filter(Boolean);
      plan = await planDeploy({
        ...base,
        files,
      });
      result = await applyDeploy(plan, { dryRun });
      manifestName = MANIFEST_NAME;
    }
    for (const action of result.actions) {
      const backupNote = action.backup ? ' (backup .bak)' : '';
      out.write(`${action.action}: ${action.name}${backupNote}\n`);
    }
    const manifestVerb = result.manifestUnchanged ? 'unchanged' : dryRun ? 'would write' : 'wrote';
    out.write(`${manifestVerb} ${manifestName} sha=${plan.sha}\n`);
    if (dryRun) out.write('dry-run: no files changed; pass --apply to deploy\n');
    return 0;
  } catch (error) {
    err.write(`deploy-herdr: ${error.message}\n`);
    return 1;
  }
}

const invokedAsScript = process.argv[1] !== undefined &&
  fileURLToPath(import.meta.url) === resolve(process.argv[1]);

if (invokedAsScript) {
  main(process.argv.slice(2)).then(code => process.exit(code), error => {
    process.stderr.write(`deploy-herdr: ${error.message}\n`);
    process.exit(1);
  });
}
