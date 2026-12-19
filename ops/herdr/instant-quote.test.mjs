import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { registerHooks } from 'node:module';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';

const HERE = dirname(fileURLToPath(import.meta.url));
const QUOTE_LABEL = '\u041f\u0440\u043e\u0446\u0438\u0442\u0438\u0440\u043e\u0432\u0430\u0442\u044c';
const QUOTE_LABEL_ESCAPED = String.raw`\u041f\u0440\u043e\u0446\u0438\u0442\u0438\u0440\u043e\u0432\u0430\u0442\u044c`;

function dataModule(source) {
  return `data:text/javascript;base64,${Buffer.from(source, 'utf8').toString('base64')}`;
}

function elementModule(extra = '') {
  return `
export function div() {
  const node = { kids: [], events: {} };
  const el = new Proxy(node, {
    get(target, key) {
      if (key in target) return target[key];
      return (...args) => {
        if (key === 'id') target.key = args[0];
        else if (key === 'child') target.kids.push(args[0]);
        else if (key === 'children') target.kids.push(...args[0]);
        else if (key === 'when' && args[0]) args[1](el);
        else if (key.startsWith('on_')) {
          target.events[key] = args.at(-1);
          if (typeof args[0] === 'string') target.events[key + ':' + args[0]] = args.at(-1);
        }
        return el;
      };
    },
  });
  return el;
}
${extra}
`;
}

const gpuiKitUrl = dataModule(elementModule(`
export class View {}
export const svg = div;
export const image = div;
`));
const gpuiBaseUrl = dataModule(elementModule(`
export const h_flex = div;
export const v_flex = div;
`));

const herdrUrl = dataModule(`
export const host = {
  actions: [], execCalls: [], notifications: [], overlayOpens: [], closeOverlayCalls: [],
  propsValue: {}, terminalsValue: [], panesValue: [], spacesValue: [], keysValue: [],
  focusedValue: null, windowValue: null, execImpl: null, checkingValue: false,
  commandQueue: [], commandWaiters: [], sharedData: new Map(),
};
export const checking = () => host.checkingValue;
export const spaces = () => host.spacesValue;
export const panes = () => host.panesValue;
export const terminals = () => host.terminalsValue;
export const focused = () => host.focusedValue;
export const props = () => host.propsValue;
export const keys = () => host.keysValue;
export const window = () => host.windowValue;
export const theme = () => ({});
export const shared = key => host.sharedData.get(key);
export const setShared = (key, value) => host.sharedData.set(key, value);
export function run(action, args) { host.actions.push([action, args]); }
export function exec(command, args = [], options = {}) {
  host.execCalls.push({ command, args: [...args], options: { ...options } });
  if (host.execImpl) return host.execImpl(command, args, options);
  return Promise.reject(new Error('unexpected exec: ' + command));
}
export function notify(notice) { host.notifications.push(notice); return 'notice-' + host.notifications.length; }
export function openOverlay(spec) { host.overlayOpens.push(spec); return 'opened-' + host.overlayOpens.length; }
export function closeOverlay(id) { host.closeOverlayCalls.push(id); }
export function nextCommand() {
  if (host.commandQueue.length) return Promise.resolve(host.commandQueue.shift());
  return new Promise(resolve => host.commandWaiters.push(resolve));
}
export function emitCommand(command) {
  const waiter = host.commandWaiters.shift();
  if (waiter) waiter(command);
  else host.commandQueue.push(command);
}
`);

const modRoot = new URL('./app/mods/', import.meta.url).href;
registerHooks({
  resolve(id, context, next) {
    if (!context.parentURL?.startsWith(modRoot)) return next(id, context);
    if (id === 'herdr') return { url: herdrUrl, shortCircuit: true };
    if (id === 'gpui-kit') return { url: gpuiKitUrl, shortCircuit: true };
    if (id === 'gpui-base') return { url: gpuiBaseUrl, shortCircuit: true };
    return next(id, context);
  },
});

const herdr = await import(herdrUrl);
const { host } = herdr;

function resetHost() {
  for (const key of ['actions', 'execCalls', 'notifications', 'overlayOpens', 'closeOverlayCalls', 'commandQueue', 'commandWaiters']) {
    host[key].length = 0;
  }
  host.propsValue = {};
  host.terminalsValue = [];
  host.panesValue = [];
  host.spacesValue = [];
  host.keysValue = [];
  host.focusedValue = null;
  host.windowValue = null;
  host.execImpl = null;
  host.checkingValue = false;
  host.sharedData.clear();
}

const nodes = el => typeof el === 'object' && el !== null ? [el, ...el.kids.flatMap(nodes)] : [];
const byId = (el, id) => nodes(el).find(node => node.key === id);
const textOf = el => typeof el === 'object' && el !== null ? el.kids.map(textOf).join(' ') : String(el);

async function waitFor(predicate, message = 'condition', rounds = 100) {
  for (let i = 0; i < rounds && !predicate(); i++) {
    await new Promise(resolve => setTimeout(resolve, 0));
  }
  assert.ok(predicate(), message);
}

function viewCx(tasks = []) {
  const child = {
    notify() {},
    sleep() { return new Promise(() => {}); },
  };
  return {
    notify() {},
    focus_handle: () => ({ focus() {} }),
    spawn(fn) {
      const task = Promise.resolve().then(() => fn(child));
      tasks.push(task);
      return task;
    },
  };
}

function clipboardHost(text) {
  let current = text;
  host.execImpl = async (command, args) => {
    if (command.includes('df-herdr-telemetry')) return { code: 1, stdout: '', stderr: 'offline' };
    if (command === 'wl-paste' && args.includes('--no-newline')) return { code: 1, stdout: '', stderr: 'unsupported' };
    if (command === 'wl-paste') return { code: 0, stdout: current, stderr: '' };
    if (command === 'wl-copy') {
      current = args.at(-1);
      return { code: 0, stdout: '', stderr: '' };
    }
    if (command === 'sleep') return { code: 0, stdout: '', stderr: '' };
    return { code: 1, stdout: '', stderr: 'missing' };
  };
  return {
    reads: () => host.execCalls.filter(call => call.command === 'wl-paste').map(call => call.args),
    writes: () => host.execCalls.filter(call => call.command === 'wl-copy').map(call => call.args.at(-1)),
  };
}

test('formatBlockquote normalizes lines, preserves code and rejects empty quotes', async () => {
  const { formatBlockquote } = await import('./app/mods/df-menu/quote.js');
  assert.equal(formatBlockquote('\r\n\r\nfirst\r\nsecond line  \r\n'), '> first\n> second line\n\n');
  assert.equal(formatBlockquote('  \n\t\nalpha\n\nbeta\n\n'), '> alpha\n>\n> beta\n\n');
  assert.equal(formatBlockquote('```js\nconst x = 1;\n\n```'), '> ```js\n> const x = 1;\n>\n> ```\n\n');
  assert.equal(formatBlockquote('a\x00b\x08c\x0bd\x1fe\x7ff\x9f'), '> abcdef\n\n');
  for (const empty of ['', null, undefined, '\x00\x01\r\n  \n\t']) {
    assert.equal(formatBlockquote(empty), '', JSON.stringify(empty));
  }
});

test('quoteSelectionIntoTerminal copies, quotes, pastes without Enter and restores the clipboard', async () => {
  const { quoteSelectionIntoTerminal } = await import('./app/mods/df-menu/quote.js');
  const actions = [];
  const calls = [];
  const notices = [];
  let current = 'alpha\r\nbeta\n';
  const exec = async (command, args = [], options = {}) => {
    calls.push({ command, args, options });
    if (command === 'wl-paste' && args.includes('--no-newline')) return { code: 1, stdout: '', stderr: 'unsupported' };
    if (command === 'wl-paste') return { code: 0, stdout: current, stderr: '' };
    if (command === 'wl-copy') {
      current = args.at(-1);
      return { code: 0, stdout: '', stderr: '' };
    }
    if (command === 'sleep') return { code: 0, stdout: '', stderr: '' };
    return { code: 1, stdout: '', stderr: 'missing' };
  };

  await quoteSelectionIntoTerminal({
    terminal: 'machine/t1',
    run: (action, args) => actions.push([action, args]),
    exec,
    notify: notice => notices.push(notice),
  });

  const formatted = '> alpha\n> beta\n\n';
  assert.deepEqual(actions, [
    ['terminal.copy', { terminal: 'machine/t1' }],
    ['terminal.paste', { terminal: 'machine/t1' }],
    ['terminal.clear_selection', { terminal: 'machine/t1' }],
  ]);
  assert.deepEqual(calls.map(call => [call.command, call.args]), [
    ['wl-paste', ['--no-newline']],
    ['wl-paste', []],
    ['wl-copy', ['--', formatted]],
    ['sleep', ['0.25']],
    ['wl-paste', []],
    ['wl-copy', ['--', 'alpha\r\nbeta\n']],
  ]);
  for (const call of calls.filter(call => call.command.endsWith('paste') || call.command === 'xclip' || call.command === 'xsel')) {
    assert.ok(call.options.timeout <= 750, `${call.command} timeout`);
  }
  assert.equal(current, 'alpha\r\nbeta\n');
  assert.deepEqual(notices, []);
  assert.equal(actions.some(([action, args]) => action === 'terminal.send_key' || String(args?.keys ?? '').includes('\r') || String(args?.keys ?? '').includes('\n')), false);
});

test('quoteSelectionIntoTerminal never interpolates quote text into a shell command for stdin-only writers', async () => {
  const { quoteSelectionIntoTerminal } = await import('./app/mods/df-menu/quote.js');
  const payload = 'quoted $(touch /tmp/pwned)\nsecond';
  const calls = [];
  let current = payload;
  const exec = async (command, args = [], options = {}) => {
    calls.push({ command, args, options });
    if (command === 'wl-paste') return { code: 1, stdout: '', stderr: 'missing' };
    if (command === 'xclip' && args[0] === '-o') return { code: 0, stdout: current, stderr: '' };
    if (command === 'sh') {
      current = args[3];
      return { code: 0, stdout: '', stderr: '' };
    }
    if (command === 'sleep') return { code: 0, stdout: '', stderr: '' };
    return { code: 1, stdout: '', stderr: 'missing' };
  };

  await quoteSelectionIntoTerminal({ terminal: 't1', run() {}, exec, notify() {} });
  const shellWrites = calls.filter(call => call.command === 'sh');
  assert.equal(shellWrites.length, 2);
  for (const call of shellWrites) {
    assert.equal(call.args[0], '-c');
    assert.match(call.args[1], /xclip/);
    assert.equal(call.args[1].includes(payload), false, 'payload must not be concatenated into shell source');
    assert.equal(typeof call.args[3], 'string');
  }
  assert.deepEqual(shellWrites.map(call => call.args[3]), ['> quoted $(touch /tmp/pwned)\n> second\n\n', payload]);
});

test('quoteSelectionIntoTerminal aborts empty selections before writing or pasting', async () => {
  const { quoteSelectionIntoTerminal } = await import('./app/mods/df-menu/quote.js');
  const actions = [];
  const calls = [];
  const notices = [];
  const exec = async (command, args = [], options = {}) => {
    calls.push({ command, args, options });
    if (command === 'wl-paste') return { code: 0, stdout: '\x00\r\n \n', stderr: '' };
    return { code: 1, stdout: '', stderr: 'missing' };
  };
  await quoteSelectionIntoTerminal({ terminal: 't1', run: (action, args) => actions.push([action, args]), exec, notify: notice => notices.push(notice) });
  assert.deepEqual(actions, [['terminal.copy', { terminal: 't1' }]]);
  assert.equal(calls.some(call => call.command === 'wl-copy' || call.command === 'sh'), false);
  assert.equal(notices.some(notice => notice.title === 'Select text to quote'), true);
});

test('quoteSelectionIntoTerminal checks fixed clipboard readers in order and fails closed', async () => {
  const { quoteSelectionIntoTerminal } = await import('./app/mods/df-menu/quote.js');
  const actions = [];
  const calls = [];
  const notices = [];
  const exec = async (command, args = [], options = {}) => {
    calls.push({ command, args, options });
    return { code: 1, stdout: '', stderr: 'missing' };
  };
  await quoteSelectionIntoTerminal({ terminal: 't1', run: (action, args) => actions.push([action, args]), exec, notify: notice => notices.push(notice) });
  assert.deepEqual(calls.map(call => [call.command, call.args]), [
    ['wl-paste', ['--no-newline']],
    ['wl-paste', []],
    ['xclip', ['-o', '-selection', 'clipboard']],
    ['xsel', ['-ob']],
    ['pbpaste', []],
  ]);
  assert.ok(calls.every(call => call.options.timeout <= 750));
  assert.deepEqual(actions, [['terminal.copy', { terminal: 't1' }]]);
  assert.equal(notices.some(notice => /clipboard/i.test(notice.title ?? '')), true);
});

test('quoteSelectionIntoTerminal repeated invocations never restore stale clipboard generations', async () => {
  const { quoteSelectionIntoTerminal } = await import('./app/mods/df-menu/quote.js');
  const selections = ['first raw', 'second raw'];
  const writes = [];
  const sleeps = [];
  let current = '';
  const run = action => {
    if (action === 'terminal.copy') current = selections.shift();
  };
  const exec = async (command, args = []) => {
    if (command === 'wl-paste' && args.includes('--no-newline')) return { code: 1, stdout: '', stderr: 'unsupported' };
    if (command === 'wl-paste') return { code: 0, stdout: current, stderr: '' };
    if (command === 'wl-copy') {
      current = args.at(-1);
      writes.push(args.at(-1));
      return { code: 0, stdout: '', stderr: '' };
    }
    return { code: 1, stdout: '', stderr: 'missing' };
  };
  const sleep = () => new Promise(resolve => sleeps.push(resolve));

  const first = quoteSelectionIntoTerminal({ terminal: 't1', run, exec, notify() {}, sleep });
  await waitFor(() => sleeps.length === 1, 'first restore wait');
  const second = quoteSelectionIntoTerminal({ terminal: 't1', run, exec, notify() {}, sleep });
  await waitFor(() => sleeps.length === 2, 'second restore wait');
  sleeps[0]();
  await first;
  sleeps[1]();
  await second;

  assert.deepEqual(writes, ['> first raw\n\n', '> second raw\n\n', 'second raw']);
});

test('df-menu inserts quote copy paste only for a selection and closes the overlay immediately', async () => {
  resetHost();
  const { default: Menu } = await import('./app/mods/df-menu/main.js');
  const clipboard = clipboardHost('menu alpha\nmenu beta');
  host.propsValue = { tab: 'pane', target: { pane: 'p1', terminal: 't1' }, overlay: 'overlay-1' };
  host.terminalsValue = [{ address: 't1', selection: { start: { row: 0, col: 0 }, end: { row: 1, col: 3 } }, labels: {} }];
  host.panesValue = [{ pane: 'p1', tab: 'tab1' }];
  host.keysValue = [
    { section: 'terminal', keys: 'alt-q', action: 'df-status.quote' },
    { section: 'terminal', keys: 'ctrl-shift-c', action: 'terminal.copy' },
    { section: 'terminal', keys: 'ctrl-shift-v', action: 'terminal.paste' },
  ];

  const menu = new Menu();
  menu.init({}, viewCx());
  const tree = menu.render({});
  const label = index => textOf(byId(tree, `mi-${index}`).kids[1]);
  assert.deepEqual([0, 1, 2, 3, 4, 5, 6, 7, 8].map(label), [
    QUOTE_LABEL,
    'Copy',
    'Paste',
    'Rename',
    'Split right',
    'Split down',
    'Zoom',
    'Send right-clicks to pane',
    'Close pane',
  ]);
  assert.match(textOf(byId(tree, 'mi-0')), /Alt\+Q/);

  byId(tree, 'mi-0').events.on_click({}, { notify() {}, stop_propagation() {} });
  assert.deepEqual(host.closeOverlayCalls, ['overlay-1']);
  await waitFor(() => host.actions.some(([action]) => action === 'terminal.clear_selection'), 'quote paste completion');
  assert.deepEqual(host.actions.filter(([action]) => action.startsWith('terminal.')), [
    ['terminal.copy', { terminal: 't1' }],
    ['terminal.paste', { terminal: 't1' }],
    ['terminal.clear_selection', { terminal: 't1' }],
  ]);
  assert.deepEqual(host.overlayOpens, []);
  await waitFor(() => clipboard.writes().length === 2, 'clipboard restoration');
});

test('df-menu omits quote without a selection and preserves standard pane tab space and global items', async () => {
  resetHost();
  const { default: Menu } = await import('./app/mods/df-menu/main.js');
  host.terminalsValue = [{ address: 't1', selection: null, labels: { 'herdr.right-click': 'program' } }];
  host.panesValue = [{ pane: 'p1', tab: 'tab1' }];

  for (const [propsValue, expected, absent] of [
    [{ tab: 'pane', target: { pane: 'p1', terminal: 't1' }, overlay: 'o' }, ['Rename', 'Split right', 'Split down', 'Zoom', 'Use Herdr right-click menu', 'Close pane'], [QUOTE_LABEL]],
    [{ tab: 'tab', target: { id: 'tab1', space: 's1' }, overlay: 'o' }, ['Rename', 'New tab', 'Close'], []],
    [{ tab: 'space', target: { id: 's1' }, overlay: 'o' }, ['Rename', 'Close'], []],
    [{ tab: 'global', target: {}, overlay: 'o' }, ['New space', 'Keybinds', 'Theme: graphite', 'Theme: ink', 'Theme: moss', 'Theme: atom one dark'], []],
  ]) {
    host.propsValue = propsValue;
    const menu = new Menu();
    menu.init({}, viewCx());
    const tree = menu.render({});
    const labels = nodes(tree)
      .filter(node => /^mi-\d+$/.test(node.key ?? ''))
      .map(node => textOf(node.kids[1]));
    assert.deepEqual(labels, expected);
    for (const label of absent) assert.equal(labels.includes(label), false);
  }
});

test('df-status quote command uses the focused terminal invisibly with zero overlay or mod.open', async t => {
  resetHost();
  const clipboard = clipboardHost('hotkey alpha\nhotkey beta');
  const originalFetch = globalThis.fetch;
  globalThis.fetch = async () => ({ ok: false, status: 503 });
  t.after(() => { globalThis.fetch = originalFetch; });
  const { default: Status } = await import('./app/mods/df-status/main.js');
  const status = new Status();
  status.init({}, viewCx());
  await waitFor(() => host.commandWaiters.length === 1, 'df-status nextCommand listener');
  host.actions.length = 0;
  host.execCalls.length = 0;
  host.focusedValue = {
    space: 's1', tab: 'tab1', pane: 'p1', terminal: 't1', shown: 'shown/t9', agent: null, cwd: '/repo',
    selection: { start: { row: 0, col: 0 }, end: { row: 1, col: 2 } },
  };

  herdr.emitCommand('quote');
  await waitFor(() => host.actions.some(([action]) => action === 'terminal.clear_selection'), 'hotkey quote completion');
  assert.deepEqual(host.actions, [
    ['terminal.copy', { terminal: 'shown/t9' }],
    ['terminal.paste', { terminal: 'shown/t9' }],
    ['terminal.clear_selection', { terminal: 'shown/t9' }],
  ]);
  assert.equal(host.actions.some(([action]) => action.startsWith('mod.open')), false);
  assert.deepEqual(host.overlayOpens, []);
  await waitFor(() => clipboard.writes().length === 2, 'clipboard restoration');
});

test('df-status quote command is inert without a focused selection', async t => {
  resetHost();
  clipboardHost('unused');
  const originalFetch = globalThis.fetch;
  globalThis.fetch = async () => ({ ok: false, status: 503 });
  t.after(() => { globalThis.fetch = originalFetch; });
  const { default: Status } = await import('./app/mods/df-status/main.js');
  const status = new Status();
  status.init({}, viewCx());
  await waitFor(() => host.commandWaiters.length === 1, 'df-status nextCommand listener');
  host.actions.length = 0;
  host.execCalls.length = 0;
  host.focusedValue = { space: 's1', tab: 'tab1', pane: 'p1', terminal: 't1', shown: null, selection: null };

  herdr.emitCommand('quote');
  await waitFor(() => host.commandWaiters.length === 1, 'quote command loop rearmed');
  assert.deepEqual(host.actions, []);
  assert.equal(host.execCalls.length, 0);
  assert.deepEqual(host.notifications, []);
});

test('layouts keys and df-menu sources wire instant quote without any quote panel', async () => {
  const [keys, normal, wide, manifest, menuSource] = await Promise.all([
    readFile(join(HERE, 'app/keys.json'), 'utf8').then(JSON.parse),
    readFile(join(HERE, 'app/layouts/darkfactory.json'), 'utf8').then(JSON.parse),
    readFile(join(HERE, 'app/layouts/darkfactory-wide.json'), 'utf8').then(JSON.parse),
    readFile(join(HERE, 'app/mods/df-menu/mod.json'), 'utf8').then(JSON.parse),
    readFile(join(HERE, 'app/mods/df-menu/main.js'), 'utf8'),
  ]);
  assert.equal(keys.terminal['alt-q'], 'df-status.quote');
  assert.equal(keys.terminal['alt-c'], 'df-status.quote');
  assert.equal(Object.values(keys.terminal).includes('mod.open:quote-comment'), false);
  for (const layout of [normal, wide]) {
    assert.equal(layout.terminal_menu, 'df-menu');
    assert.equal(JSON.stringify(layout).includes('quote-comment'), false);
  }
  assert.equal(manifest.place, 'none');
  assert.equal(menuSource.includes(QUOTE_LABEL_ESCAPED), true, 'Russian label must be written as JavaScript Unicode escapes');
});
