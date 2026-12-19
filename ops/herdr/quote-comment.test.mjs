// Deterministic tests for the quote/comment terminal composer. Native Herdr
// and gpui modules are replaced by a small data: module which re-exports the
// shared workspace fixture and adds only the missing textarea/focus/overlay
// primitives used by this mod.

import assert from 'node:assert/strict';
import { cp, mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import { registerHooks } from 'node:module';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';

import { applyAppDeploy, planAppDeploy } from './deploy-herdr.mjs';
import { host } from './test-fixtures/workspace-host.mjs';

const HERE = dirname(fileURLToPath(import.meta.url));
const fixtureUrl = new URL('./test-fixtures/workspace-host.mjs', import.meta.url).href;
const modRoot = new URL('./app/mods/', import.meta.url).href;

const nativeModule = `
export * from ${JSON.stringify(fixtureUrl)};
import { host as qcHost, div as qcDiv } from ${JSON.stringify(fixtureUrl)};
export const checking = () => qcHost.checking === true;
export const focused = () => qcHost.focused ?? null;
export const props = () => qcHost.props ?? {};
export const closeOverlay = id => (qcHost.closeOverlayCalls ??= []).push(id);
export const openOverlay = descriptor => (qcHost.overlayOpens ??= []).push(descriptor);
export class TextareaState {
  constructor(options = {}) {
    this.options = options;
    this.text = '';
    this.listeners = new Map();
    this.focusCount = 0;
    (qcHost.textareaStates ??= []).push(this);
  }
  static new(options = {}) { return new TextareaState(options); }
  on(name, listener) { this.listeners.set(name, listener); return this; }
  focus() { this.focusCount += 1; return this; }
  value() { return this.text; }
  content() { return { text: this.text, tokens: [] }; }
  set_value(value) { this.text = typeof value === 'string' ? value : String(value?.text ?? ''); return this; }
  type(text, cx = { notify() {} }) {
    this.text = text;
    this.listeners.get('change')?.({ type: 'change' }, cx);
  }
}
export const Textarea = {
  new(state) {
    const el = qcDiv();
    el.textareaState = state;
    return el;
  },
};
`;
const nativeUrl = `data:text/javascript,${encodeURIComponent(nativeModule)}`;
const nativeHooks = registerHooks({
  resolve(id, context, next) {
    if (['herdr', 'gpui-base', 'gpui-kit'].includes(id) && context.parentURL?.startsWith(modRoot)) {
      return { url: nativeUrl, shortCircuit: true };
    }
    return next(id, context);
  },
});
test.after(() => nativeHooks.deregister());

const CAPTURE_ARGV = [
  ['wl-paste', ['-p']],
  ['wl-paste', []],
  ['xclip', ['-o', '-selection', 'primary']],
  ['xclip', ['-o', '-selection', 'clipboard']],
  ['pbpaste', []],
];

function focusTerminal({ terminal = 'local/t1', shown = null, matchingPane = true } = {}) {
  host.focused = { pane: 'p1', tab: 'tab1', terminal, shown };
  host.panes = [{ focused: true, pane: matchingPane ? 'p1' : 'other-pane', tab: 'tab1', terminal }];
}

function resetWorkspace({ checking = false } = {}) {
  host.shared.clear();
  host.actions.length = 0;
  host.afterRun = null;
  host.execCalls = [];
  host.execImpl = null;
  host.notifications = [];
  host.panes = [];
  host.terminals = [{ address: 'local/t1' }, { address: 'cloud/t1' }];
  host.focused = null;
  focusTerminal();
  host.props = { overlay: 'qc-overlay-1' };
  host.closeOverlayCalls = [];
  host.overlayOpens = [];
  host.clipboardWrites = [];
  host.clipboardError = null;
  host.textareaStates = [];
  host.checking = checking;
}

function focus(address) {
  if (address === null) {
    host.focused = null;
    host.panes = [];
  } else {
    focusTerminal({ terminal: address });
  }
}

function makeCx(tasks = []) {
  const cx = {
    notify() {},
    stop_propagation() {},
    focus_handle: () => ({ focus() {} }),
    write_to_clipboard(value) {
      if (host.clipboardError) throw host.clipboardError;
      host.clipboardWrites.push(value);
    },
    spawn(fn) {
      const child = { notify() {}, sleep: async () => {} };
      const task = Promise.resolve().then(() => fn(child));
      tasks.push(task);
      return task;
    },
  };
  return cx;
}

async function loadQuoteComment() {
  return (await import('./app/mods/quote-comment/main.js')).default;
}

function startEditor(view, tasks = []) {
  const cx = makeCx(tasks);
  view.init?.({}, cx);
  return cx;
}

async function initEditor(view, tasks = []) {
  startEditor(view, tasks);
  await Promise.all(tasks);
}

const nodes = el => typeof el === 'object' && el !== null ? [el, ...el.kids.flatMap(nodes)] : [];
const byId = (el, id) => nodes(el).find(node => node.key === id);
const textOf = el => typeof el === 'object' && el !== null ? el.kids.map(textOf).join(' ') : String(el);
async function click(node, tasks = []) {
  assert.equal(typeof node?.events?.on_click, 'function', 'expected clickable node');
  node.events.on_click({}, makeCx(tasks));
  await Promise.all(tasks);
}
const captureFailure = async () => {
  throw new Error('unavailable');
};
const keyFor = address => `quote-comment.batch:${address}`;
const batch = address => host.shared.get(keyFor(address)) ?? [];
const item = (quote, comment = '', createdAt = 1_700_000_000_000) => ({ quote, comment, createdAt });

test('capture normalizes exact line endings, indentation, unicode and terminal control bytes', async () => {
  const cases = [
    ['single line', 'single line'],
    ['first\r\n\r\n    indented\r\n```js\r\n  x = 1\r\n```\r\n', 'first\n\n    indented\n```js\n  x = 1\n```'],
    ['\r\n\r\n  meaningful indent\n\n', '  meaningful indent'],
    ['\x07café 😀\x00\x9f\n', 'café 😀'],
    ['  \r\n\t \r\n', ''],
  ];
  for (const [raw, expected] of cases) {
    resetWorkspace();
    host.execImpl = async () => ({ code: 0, stdout: raw, stderr: '' });
    const QuoteComment = await loadQuoteComment();
    const view = new QuoteComment();
    await initEditor(view);
    assert.equal(view.quote.value(), expected, JSON.stringify(raw));
    assert.equal(view.comment.focusCount, 1);
  }
});

test('clipboard probes use the fixed commands in order and ignore empty, throwing and failing attempts', async () => {
  resetWorkspace();
  const responses = [
    { throw: true },
    { code: 1, stdout: 'wrong', stderr: 'no' },
    { code: 0, stdout: '', stderr: '' },
    { code: 0, stdout: ' \r\n\t', stderr: '' },
    { code: 0, stdout: 'captured\r\n', stderr: '' },
  ];
  host.execImpl = async (command, args, options) => {
    const response = responses[host.execCalls.length - 1];
    assert.ok(Number.isFinite(options.timeout) && options.timeout > 0 && options.timeout <= 5000);
    if (response.throw) throw new Error('missing');
    return response;
  };
  const QuoteComment = await loadQuoteComment();
  const view = new QuoteComment();
  await initEditor(view);
  assert.deepEqual(host.execCalls.map(([command, args]) => [command, args]), CAPTURE_ARGV);
  assert.equal(view.quote.value(), 'captured');
  for (const [, args] of host.execCalls) assert.equal(args.some(arg => arg.includes('captured')), false);
});

test('when every clipboard source is unavailable the manual field is immediately usable', async t => {
  t.mock.method(Date, 'now', () => 1_700_000_000_123);
  resetWorkspace();
  host.execImpl = captureFailure;
  const QuoteComment = await loadQuoteComment();
  const view = new QuoteComment();
  await initEditor(view);
  assert.equal(host.execCalls.length, CAPTURE_ARGV.length);
  assert.equal(view.quote.value(), '');
  view.quote.type('manual quote');
  view.comment.type('manual comment');
  await click(byId(view.render(), 'qc-add'));
  assert.deepEqual(batch('local/t1'), [{ quote: 'manual quote', comment: 'manual comment', createdAt: 1_700_000_000_123 }]);
});

test('checking mode performs no clipboard probes or other capture effects', async () => {
  resetWorkspace({ checking: true });
  host.execImpl = captureFailure;
  const QuoteComment = await loadQuoteComment();
  const view = new QuoteComment();
  await initEditor(view);
  assert.equal(host.execCalls.length, 0);
  assert.equal(view.quote.value(), '');
  assert.equal(view.comment.focusCount, 1);
});

test('late capture never overwrites an intentional edit or deletion and never refocuses the comment', async () => {
  resetWorkspace();
  let release;
  const pending = new Promise(resolve => { release = resolve; });
  host.execImpl = () => pending;
  const QuoteComment = await loadQuoteComment();
  const view = new QuoteComment();
  const tasks = [];
  startEditor(view, tasks);
  view.quote.type('typed before capture');
  view.quote.type('');
  release({ code: 0, stdout: 'captured late', stderr: '' });
  await Promise.all(tasks);
  assert.equal(view.quote.value(), '');
  assert.equal(view.comment.focusCount, 1);
});

test('late capture is discarded after close or after the pinned terminal changes', async () => {
  for (const mode of ['close', 'terminal']) {
    resetWorkspace();
    let release;
    const pending = new Promise(resolve => { release = resolve; });
    host.execImpl = () => pending;
    const QuoteComment = await loadQuoteComment();
    const view = new QuoteComment();
    const tasks = [];
    startEditor(view, tasks);
    if (mode === 'close') await click(byId(view.render(), 'qc-cancel'));
    else focus('cloud/t1');
    release({ code: 0, stdout: 'captured late', stderr: '' });
    await Promise.all(tasks);
    assert.equal(view.quote.value(), '', mode);
  }
});

test('Add stores normalized quote and comment, closes without paste, and a reopen shows only that terminal batch', async t => {
  t.mock.method(Date, 'now', () => 1_700_000_100_000);
  resetWorkspace();
  host.execImpl = captureFailure;
  const QuoteComment = await loadQuoteComment();
  const view = new QuoteComment();
  await initEditor(view);
  view.quote.type('\n  quoted line\nnext\r\n\n');
  view.comment.type('comment\r\n');
  await click(byId(view.render(), 'qc-add'));
  const expectedQuote = '  quoted line\nnext';
  assert.deepEqual(batch('local/t1'), [{ quote: expectedQuote, comment: 'comment', createdAt: 1_700_000_100_000 }]);
  assert.deepEqual(host.closeOverlayCalls, ['qc-overlay-1']);
  assert.equal(host.clipboardWrites.length, 0);
  assert.equal(host.actions.length, 0);

  host.checking = true;
  host.closeOverlayCalls = [];
  const reopened = new QuoteComment();
  await initEditor(reopened);
  const tree = reopened.render();
  assert.match(textOf(byId(tree, 'qc-insert-batch')), /Insert Batch \(1\)/);
  assert.match(textOf(tree), /quoted line/);
});

test('same terminal id on different machines uses distinct pinned batch keys; Remove and Clear affect only the active target', async () => {
  resetWorkspace();
  host.checking = true;
  host.shared.set(keyFor('local/t1'), [item('local one'), item('local two')]);
  host.shared.set(keyFor('cloud/t1'), [item('cloud same id')]);
  const QuoteComment = await loadQuoteComment();
  const view = new QuoteComment();
  await initEditor(view);
  const first = view.render();
  assert.match(textOf(byId(first, 'qc-insert-batch')), /Insert Batch \(2\)/);
  assert.match(textOf(first), /local one/);
  assert.match(textOf(first), /local two/);
  assert.doesNotMatch(textOf(first), /cloud same id/);

  await click(byId(first, 'qc-remove-0'));
  assert.deepEqual(batch('local/t1'), [item('local two')]);
  assert.deepEqual(batch('cloud/t1'), [item('cloud same id')]);
  await click(byId(view.render(), 'qc-clear'));
  assert.deepEqual(batch('local/t1'), []);
  assert.deepEqual(batch('cloud/t1'), [item('cloud same id')]);
  assert.deepEqual([...host.shared.keys()].sort(), [keyFor('cloud/t1'), keyFor('local/t1')]);
});

test('Insert Now writes the exact payload, pastes once, closes, preserves the batch, and ignores duplicate clicks', async () => {
  resetWorkspace();
  host.checking = true;
  const queued = item('queued quote', 'queued comment');
  host.shared.set(keyFor('local/t1'), [queued]);
  const QuoteComment = await loadQuoteComment();
  const view = new QuoteComment();
  await initEditor(view);
  view.quote.type('quoted');
  view.comment.type('note');
  const node = byId(view.render(), 'qc-insert-now');
  await click(node);
  assert.deepEqual(host.clipboardWrites, ['> quoted\n\nnote']);
  assert.doesNotMatch(host.clipboardWrites[0], /[\r\n]$/);
  assert.deepEqual(host.actions, [['terminal.paste', undefined]]);
  assert.deepEqual(batch('local/t1'), [queued]);
  assert.deepEqual(host.closeOverlayCalls, ['qc-overlay-1']);
  await click(node);
  assert.equal(host.clipboardWrites.length, 1);
  assert.equal(host.actions.length, 1);
});

test('Insert Batch joins exact item payloads, clears only after successful paste dispatch, and retains it on paste failure', async () => {
  resetWorkspace();
  host.checking = true;
  const queued = [item('alpha', 'about alpha'), item('beta first\nbeta second')];
  host.shared.set(keyFor('local/t1'), queued);
  const QuoteComment = await loadQuoteComment();
  const view = new QuoteComment();
  await initEditor(view);
  view.quote.type('editor text must be ignored');
  await click(byId(view.render(), 'qc-insert-batch'));
  assert.deepEqual(host.clipboardWrites, ['> alpha\n\nabout alpha\n\n> beta first\n> beta second']);
  assert.deepEqual(batch('local/t1'), []);
  assert.deepEqual(host.closeOverlayCalls, ['qc-overlay-1']);

  resetWorkspace();
  host.checking = true;
  host.shared.set(keyFor('local/t1'), queued);
  const failing = new QuoteComment();
  await initEditor(failing);
  host.afterRun = () => { throw new Error('paste rejected'); };
  await click(byId(failing.render(), 'qc-insert-batch'));
  assert.deepEqual(batch('local/t1'), queued);
  assert.equal(host.closeOverlayCalls.length, 0);
  assert.ok(host.notifications.some(n => /paste|insert|failed/i.test(`${n.title ?? ''} ${n.body ?? ''}`)));
});

test('focus change or missing target blocks stale clicks: no clipboard, paste, queue mutation, detail open or foreign queue display', async () => {
  for (const destination of ['cloud/t1', null]) {
    resetWorkspace();
    host.checking = true;
    const original = [item('secret-local', 'do not leak')];
    host.shared.set(keyFor('local/t1'), original);
    host.shared.set(keyFor('cloud/t1'), [item('cloud visible')]);
    const QuoteComment = await loadQuoteComment();
    const view = new QuoteComment();
    await initEditor(view);
    view.quote.type('nonempty stale quote');
    const validTree = view.render();
    const stale = {
      add: byId(validTree, 'qc-add'),
      remove: byId(validTree, 'qc-remove-0'),
      clear: byId(validTree, 'qc-clear'),
      insertBatch: byId(validTree, 'qc-insert-batch'),
      insertNow: byId(validTree, 'qc-insert-now'),
      preview: byId(validTree, 'qc-item-0'),
    };
    focus(destination);
    const mismatchTree = view.render();
    assert.doesNotMatch(textOf(mismatchTree), /secret-local|do not leak|cloud visible/);
    for (const node of Object.values(stale)) await click(node);
    assert.deepEqual(batch('local/t1'), original);
    assert.equal(host.clipboardWrites.length, 0);
    assert.equal(host.actions.length, 0);
    assert.equal(host.overlayOpens.length, 0);
    assert.ok(host.notifications.some(n => /terminal_changed/i.test(`${n.body ?? ''} ${n.title ?? ''}`)), String(destination));
  }
});

test('batch preview opens a plain full detail overlay; preview mode captures nothing and Close closes only its pinned overlay', async () => {
  resetWorkspace();
  host.checking = true;
  const detail = item('full quote\nline two', 'full comment\nwith details');
  host.shared.set(keyFor('local/t1'), [detail]);
  const QuoteComment = await loadQuoteComment();
  const editor = new QuoteComment();
  await initEditor(editor);
  await click(byId(editor.render(), 'qc-item-0'));
  assert.deepEqual(host.overlayOpens, [{ mod: 'quote-comment', kind: 'dialog', width: 540, height: 0.65, props: { preview: detail, address: 'local/t1' } }]);

  host.props = { overlay: 'preview-overlay-7', preview: detail, address: 'local/t1' };
  host.execImpl = captureFailure;
  const preview = new QuoteComment();
  await initEditor(preview);
  assert.equal(host.execCalls.length, 0);
  assert.equal(host.textareaStates.length, 2, 'the earlier editor textareas remain; preview creates none');
  const tree = preview.render();
  assert.match(textOf(tree), /full quote/);
  assert.match(textOf(tree), /line two/);
  assert.match(textOf(tree), /full comment/);
  focus('cloud/t1');
  const foreignTree = preview.render();
  assert.doesNotMatch(textOf(foreignTree), /full quote|full comment|line two|with details/);
  assert.equal(typeof byId(foreignTree, 'qc-preview-close')?.events?.on_click, 'function');
  await click(byId(foreignTree, 'qc-preview-close'));
  assert.deepEqual(host.closeOverlayCalls, ['preview-overlay-7']);
});

test('manifest and terminal keybindings are exact and the nested deploy renders, validates and applies quote-comment', async t => {
  const manifest = JSON.parse(await readFile(join(HERE, 'app/mods/quote-comment/mod.json'), 'utf8'));
  assert.deepEqual(manifest, { place: 'none', title: 'Quote & Comment', overlay: { kind: 'dialog', width: 620, height: 0.8 } });

  const keys = JSON.parse(await readFile(join(HERE, 'app/keys.json'), 'utf8'));
  assert.equal(keys.terminal['alt-c'], 'df-status.quote');
  assert.equal(keys.terminal['alt-q'], 'df-status.quote');
  assert.equal(keys.terminal['ctrl-shift-q'], undefined);
  assert.ok(!Object.values(keys.terminal).includes('mod.open:quote-comment'));
  assert.equal(keys.global['alt-c'], undefined);
  assert.equal(keys.global['ctrl-shift-q'], undefined);

  const root = await mkdtemp(join(tmpdir(), 'quote-comment-deploy-'));
  t.after(async () => rm(root, { recursive: true, force: true }));
  const repoRoot = join(root, 'repo');
  const targetDir = join(root, 'target');
  await mkdir(join(repoRoot, 'ops/herdr/app/mods'), { recursive: true });
  await cp(join(HERE, 'app/keys.json'), join(repoRoot, 'ops/herdr/app/keys.json'));
  await cp(join(HERE, 'app/mods/quote-comment'), join(repoRoot, 'ops/herdr/app/mods/quote-comment'), { recursive: true });

  const plan = await planAppDeploy({ repoRoot, targetDir, sha: 'abcdef1', skipGitVerify: true });
  assert.deepEqual(plan.files.map(entry => entry.name), [
    'keys.json',
    'mods/quote-comment/main.js',
    'mods/quote-comment/mod.json',
  ]);
  assert.ok(plan.files.every(entry => entry.bytes > 0 && /^[a-f0-9]{64}$/.test(entry.sha256)));
  const result = await applyAppDeploy(plan, { apply: true });
  assert.deepEqual(result.actions.map(({ name, action }) => [name, action]), [
    ['keys.json', 'copied'],
    ['mods/quote-comment/main.js', 'copied'],
    ['mods/quote-comment/mod.json', 'copied'],
  ]);
  assert.equal(result.manifest.sha, 'abcdef1');
  assert.deepEqual(result.manifest.files.map(entry => entry.name), plan.files.map(entry => entry.name));
  for (const entry of plan.files) {
    assert.equal(await readFile(join(targetDir, entry.name), 'utf8'), entry.content.toString('utf8'), entry.name);
  }
  const deployedManifest = JSON.parse(await readFile(join(targetDir, '.herdr-app-deploy.json'), 'utf8'));
  assert.equal(deployedManifest.sha, 'abcdef1');
  assert.deepEqual(deployedManifest.files, result.manifest.files);

  await writeFile(join(repoRoot, 'ops/herdr/app/mods/quote-comment/main.js'), 'export const broken = ;\n');
  await assert.rejects(
    planAppDeploy({ repoRoot, targetDir, sha: 'abcdef1', skipGitVerify: true }),
    error => error.message === 'rendered_js_invalid:mods/quote-comment/main.js',
  );
});

test('a quoteless editor never produces an annotation or batch entry', async () => {
  resetWorkspace({ checking: true });
  const QuoteComment = await loadQuoteComment();
  const view = new QuoteComment();
  await initEditor(view);
  view.comment.type('comment without quote');
  await click(byId(view.render(), 'qc-add'));
  await click(byId(view.render(), 'qc-insert-now'));
  assert.equal(host.shared.has(keyFor('local/t1')), false);
  assert.equal(host.clipboardWrites.length, 0);
  assert.equal(host.actions.length, 0);
});

test('write boundary quotes Markdown fences, indentation and blank lines exactly with empty or nonempty comments', async () => {
  for (const [comment, suffix] of [['', ''], ['useful note', '\n\nuseful note']]) {
    resetWorkspace({ checking: true });
    const QuoteComment = await loadQuoteComment();
    const view = new QuoteComment();
    await initEditor(view);
    view.quote.type('\r\n```js\r\n    f()\r\n\r\n```\r\n');
    view.comment.type(comment);
    await click(byId(view.render(), 'qc-insert-now'));
    assert.deepEqual(host.clipboardWrites, [`> \`\`\`js\n>     f()\n>\n> \`\`\`${suffix}`]);
  }
});

test('contradictory pane state is fail-closed for nonempty Add and Insert Now', async () => {
  resetWorkspace({ checking: true });
  focusTerminal({ matchingPane: false });
  const QuoteComment = await loadQuoteComment();
  const view = new QuoteComment();
  await initEditor(view);
  view.quote.type('do not write');
  const tree = view.render();
  await click(byId(tree, 'qc-add'));
  await click(byId(tree, 'qc-insert-now'));
  assert.equal(host.shared.size, 0);
  assert.equal(host.clipboardWrites.length, 0);
  assert.equal(host.actions.length, 0);
});

test('initial missing target is fail-closed even with nonempty editor text', async () => {
  resetWorkspace();
  focus(null);
  host.execImpl = captureFailure;
  const QuoteComment = await loadQuoteComment();
  const view = new QuoteComment();
  await initEditor(view);
  assert.equal(host.execCalls.length, 0);
  view.quote.type('nonexistent target quote');
  const tree = view.render();
  await click(byId(tree, 'qc-add'));
  await click(byId(tree, 'qc-insert-now'));
  assert.equal(host.shared.size, 0);
  assert.equal(host.clipboardWrites.length, 0);
  assert.equal(host.actions.length, 0);
  assert.match(textOf(tree), /No focused terminal/);
});

test('shown replacement pins draft and paste batch state to the effective terminal address', async () => {
  resetWorkspace({ checking: true });
  focusTerminal({ terminal: 'local/t1', shown: 'cloud/t1' });
  const QuoteComment = await loadQuoteComment();
  const adder = new QuoteComment();
  await initEditor(adder);
  adder.quote.type('effective address quote');
  await click(byId(adder.render(), 'qc-add'));
  assert.equal(batch('cloud/t1').length, 1);
  assert.equal(batch('cloud/t1')[0].quote, 'effective address quote');
  assert.equal(host.shared.has(keyFor('local/t1')), false);

  const inserter = new QuoteComment();
  await initEditor(inserter);
  await click(byId(inserter.render(), 'qc-insert-batch'));
  assert.deepEqual(host.clipboardWrites, ['> effective address quote']);
  assert.deepEqual(batch('cloud/t1'), []);
  assert.equal(host.shared.has(keyFor('local/t1')), false);
});

test('a stale remove button cannot delete a shifted neighbor row', async () => {
  resetWorkspace({ checking: true });
  const first = item('first', '', 11);
  const second = item('second', '', 22);
  const third = item('third', '', 33);
  host.shared.set(keyFor('local/t1'), [first, second, third]);
  const QuoteComment = await loadQuoteComment();
  const view = new QuoteComment();
  await initEditor(view);
  const staleTree = view.render();
  await click(byId(staleTree, 'qc-remove-0'));
  assert.deepEqual(batch('local/t1'), [second, third]);
  await click(byId(staleTree, 'qc-remove-1'));
  assert.deepEqual(batch('local/t1'), [second, third]);
});

test('native close invalidates loading and actions without issuing a redundant closeOverlay', async () => {
  resetWorkspace();
  let release;
  const pending = new Promise(resolve => { release = resolve; });
  host.execImpl = () => pending;
  const QuoteComment = await loadQuoteComment();
  const view = new QuoteComment();
  const tasks = [];
  startEditor(view, tasks);
  assert.match(textOf(view.render()), /Reading the clipboard selection/);
  view.close();
  assert.deepEqual(host.closeOverlayCalls, []);
  release({ code: 0, stdout: 'late capture', stderr: '' });
  await Promise.all(tasks);
  assert.equal(view.quote.value(), '');
  view.quote.type('closed editor text');
  await click(byId(view.render(), 'qc-insert-now'));
  assert.equal(host.clipboardWrites.length, 0);
  assert.equal(host.actions.length, 0);
  assert.deepEqual(host.closeOverlayCalls, []);
});
