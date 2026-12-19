import test from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { chmod, lstat, mkdir, mkdtemp, readFile, readdir, rename, stat, symlink, writeFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { PassThrough } from 'node:stream';
import { createHash } from 'node:crypto';
import { dirname, join } from 'node:path';
import { registerHooks } from 'node:module';
import { host } from './test-fixtures/workspace-host.mjs';
import {
  PROJECTS, buildTaskPipeline, findHerdrTargetForTask, groupByProject, normalizeDf3State,
  normalizeFactoryEvents, normalizeFactoryScorecard, safeLogText,
} from './app/mods/factory-map/df3-model.js';
import { scanFactory, rollup, appendSample, createMonitor } from './df-herdr-telemetry.mjs';
import { projectsOverview, taskPipeline, sparkline, runMap } from './factory-map-v4.mjs';
import * as map from './factory-map-v4.mjs';
import * as deploy from './deploy-herdr.mjs';
import { COMPACTION_GUARD } from '../../board_pipeline/model-prompt-profiles.mjs';

const workspaceHostUrl = new URL('./test-fixtures/workspace-host.mjs', import.meta.url).href;
const workspaceHostWithCommandsUrl = `data:text/javascript;base64,${Buffer.from(
  `export * from ${JSON.stringify(workspaceHostUrl)}; export function nextCommand() { return new Promise(() => {}); }`,
  'utf8',
).toString('base64')}`;

function nativeWorkspaceHooks() {
  return registerHooks({
    resolve(id, context, next) {
      if (['herdr', 'gpui-base', 'gpui-kit'].includes(id) &&
          context.parentURL?.startsWith(new URL('./app/mods/', import.meta.url).href)) {
        const url = id === 'herdr' ? workspaceHostWithCommandsUrl : workspaceHostUrl;
        return { url, shortCircuit: true };
      }
      return next(id, context);
    },
  });
}
const native = nativeWorkspaceHooks();
const [{ default: Tabs, NavigationHistory }, { default: Status }, { default: FactoryMap }, { default: TaskCard }, links] =
  await Promise.all([
    ...['df-tabs', 'df-status', 'factory-map', 'task-card'].map(name => import(`./app/mods/${name}/main.js`)),
    import('./app/mods/remote-links/link.js'),
  ]).finally(() => native.deregister());

async function importWorkspaceMod(name, entry = 'main.js') {
  const hooks = nativeWorkspaceHooks();
  try {
    return await import(`./app/mods/${name}/${entry}`);
  } finally {
    hooks.deregister();
  }
}

function workspace() {
  host.shared.clear();
  host.actions.length = 0;
  host.afterRun = null;
  host.tabSeq = 0;
  host.execCalls = [];
  host.execImpl = null;
  host.machines = null;
  host.panes = null;
  host.terminals = null;
  host.notifications = null;
  host.props = null;
  host.knownAgents = null;
  host.scrollHandles = [];
  host.spaces = [
    { id: 'control', name: 'CTO', active: true, tabs: [{ id: 'map', name: 'Factory Map', active: true }] },
    { id: 'project', name: 'Darkfactory', machine: 'cloud-worker', tabs: [
      { id: 'shell', name: 'Editor', active: true }, { id: 'worker', name: 'DF #42' },
      { id: 'critic', name: 'L2 #42' }, { id: 'other', name: 'DF #421' },
    ] },
  ];
}

const nodes = el => typeof el === 'object' ? [el, ...el.kids.flatMap(nodes)] : [];
const byId = (el, id) => nodes(el).find(node => node.key === id);
const textOf = el => typeof el === 'object' ? el.kids.map(textOf).join(' ') : String(el);
const click = node => node.events.on_click({}, { notify() {}, stop_propagation() {} });
const spawnCx = (tasks = []) => ({
  notify() {},
  stop_propagation() {},
  spawn(fn) {
    const child = { notify() {}, sleep: async () => {} };
    const task = Promise.resolve(fn(child));
    tasks.push(task);
    return task;
  },
});
const clickWithSpawn = (node, cx = spawnCx()) => node.events.on_click({}, cx);
const viewCx = (tasks = []) => Object.assign(spawnCx(tasks), {
  focus_handle: () => ({ focus() {} }),
  timer: { every() {} },
  write_to_clipboard() {},
});
const initWorkspaceView = async view => {
  const tasks = [];
  view.init?.({}, viewCx(tasks));
  await Promise.all(tasks);
};
const activateRow = async node => {
  const tasks = [];
  const cx = spawnCx(tasks);
  if (typeof node.events.on_click === 'function') clickWithSpawn(node, cx);
  else {
    node.events['on_mouse_down:left']?.({}, cx);
    node.events['on_mouse_up:left']?.({}, cx);
  }
  await Promise.all(tasks);
};
// Native UI tests use the live request and task schema. Control-room links
// and the terminal map still carry numeric IDs in a different namespace.
function liveState(overrides = {}) {
  return normalizeDf3State({
    At: 12000, Writable: true, Slots: 3,
    Projects: { darkfactory: { ID: 'darkfactory', Name: 'Darkfactory', Space: 'project' } },
    Requests: [
      { ID: 'R1', Project: 'darkfactory', Title: 'Current request', Status: 'active' },
      { ID: 'R2', Project: 'darkfactory', Title: 'Completed request', Status: 'done' },
    ],
    Tasks: [
      { ID: 'T42', Project: 'darkfactory', Request: 'R1', Status: 'running', Title: 'Current task' },
      { ID: 'T43', Project: 'darkfactory', Request: 'R2', Status: 'done', Title: 'Completed task' },
    ],
    Runs: [
      { ID: 'run-42', Task: 'T42', Tab: 'worker-42', Model: 'native-worker', Role: 'worker', Status: 'running', ContextPct: 12 },
    ],
    ...overrides,
  });
}

function liveMap(state = liveState()) {
  const view = new FactoryMap();
  view.init();
  view.tab = 'df3';
  view.df3.state = state;
  return view;
}

const darkfactoryRun = () => ({ ...liveTree, worker: { model: 'worker-model', branch: 'worker-branch' }, slot: { ...liveTree.slot, attemptId: 'a' } });
const darkfactorySnap = () => ({
  boardStatus: { ok: true },
  boardExplorer: { projects: [{ id: 'darkfactory', lanes: {
    running: [{ id: '42', channel: 'darkfactory', state: 'claimed', title: 'Live darkfactory card' }],
    ready: [], needsOwner: [], blocked: [], completed: [],
  } }] },
  activeTrees: [darkfactoryRun()],
});
const liveTree = {
  taskId: '42', repoId: 'darkfactory', channel: 'ideas', status: 'running',
  slot: { herdrSpaceId: 'project', phase: 'stages' }, stages: [{ kind: 'l2_critic', status: 'running' }],
};

const urlLink = raw => ({ kind: 'url', url: raw, raw });
const fileLink = raw => ({ kind: 'file', raw, path: raw });
const assertInspectRequest = id => {
  const request = host.shared.get('df.inspectTask');
  assert.deepEqual(Object.keys(request ?? {}).sort(), ['taskId', 'ts']);
  assert.equal(request.taskId, id);
  assert.ok(Number.isFinite(request.ts));
};
const assertPanelShown = () => assert.deepEqual(host.actions, [
  ['layout.select', { stack: 'panel-body', child: 'factory-map' }],
  ['layout.show', { id: 'panel' }],
]);
const runtimeLink = hex => fileLink(`/worker/df-42-${hex}`);
const runtimeTerminal = (patch = {}) => ({
  state: 'live',
  name: 'df-42-abcdef',
  address: 'cloud-worker/t7',
  labels: { 'darkfactory.task': '42', 'darkfactory.attempt': 'a' },
  ...patch,
});
const runtimeSnap = () => {
  const snap = darkfactorySnap();
  snap.activeTrees[0].worker.threadId = 'df-42-abcdef';
  snap.activeTrees[0].slot.attemptId = 'a';
  return snap;
};
const stubRuntimeSnapshotFetch = (t, getSnap) => {
  const calls = [];
  const originalFetch = globalThis.fetch;
  globalThis.fetch = async (url, options = {}) => {
    assert.equal(String(url), '__DF_SNAPSHOT_URL__');
    assert.equal(options.method ?? 'GET', 'GET');
    calls.push({ url: String(url), method: options.method ?? 'GET' });
    return { ok: true, json: async () => getSnap() };
  };
  t.after(() => { globalThis.fetch = originalFetch; });
  return calls;
};
const noTerminalOrExternalAction = () => {
  assert.equal(host.actions.some(([action]) => action === 'pane.focus'), false);
  assert.equal(host.actions.some(([action]) => action === 'terminal.keep'), false);
  assert.equal(host.actions.some(([action]) => action === 'terminal.open'), false);
  assert.equal(host.execCalls.length, 0);
};

test('task link parser accepts trusted task references and rejects unsafe lookalikes', async () => {
  const valid = [
    [urlLink('df://task/1'), { taskId: '1' }],
    [urlLink('df://task/12'), { taskId: '12' }],
    [urlLink('df://task/1234567'), { taskId: '1234567' }],
    [urlLink('http://127.0.0.1:44110/api/inspect/42'), { taskId: '42' }],
    [urlLink('http://localhost:44110/api/attempt-artifacts/42'), { taskId: '42' }],
    [urlLink('__DF_CONTROL_ROOM_URL__/task/42'), { taskId: '42' }],
    [urlLink('/task/42'), { taskId: '42' }],
    [urlLink('/api/inspect/42'), { taskId: '42' }],
    [{ kind: 'file', raw: '/state/checks-42-abc.log' }, { taskId: '42' }],
    [{ kind: 'file', path: '/state/field-inputs-42-fixture-1.json' }, { taskId: '42' }],
    [fileLink('/state/task_42'), { taskId: '42' }],
    [runtimeLink('abcdef'), { taskId: '42', runtime: 'df-42-abcdef' }],
    [runtimeLink('aAbBcC'), { taskId: '42', runtime: 'df-42-aAbBcC' }],
    [runtimeLink('abcdef123456'), { taskId: '42', runtime: 'df-42-abcdef123456' }],
    ['#123', { taskId: '123' }],
    ['#1234', { taskId: '1234' }],
    ['#12345', { taskId: '12345' }],
    ['#1234567', { taskId: '1234567' }],
  ];
  for (const [input, expected] of valid) {
    assert.deepEqual(links.parseTaskLink(input), expected, JSON.stringify(input));
  }

  const invalid = [
    urlLink('df://task/12345678'),
    urlLink('df://task/abc'),
    urlLink('df://task/42x'),
    urlLink('https://evil.example/task/42'),
    urlLink('http://127.0.0.1:44110.evil.example/api/inspect/42'),
    urlLink('http://evil.example/?next=http://127.0.0.1:44110/api/inspect/42'),
    urlLink('/x/task/42'),
    urlLink('/api/inspect/42/extra'),
    fileLink('/tmp/echo$(id)/checks-42-abc.log'),
    fileLink('/tmp/checks-42-abc.log;rm -rf /'),
    fileLink('/tmp/checks-42-abc.log\nrm -rf /'),
    runtimeLink('abcde'), runtimeLink('abcdef1234567'), runtimeLink('ghijkl'),
    { kind: 'image', raw: 'df://task/42' },
    '#12', '#12345678', '#141416', '#ff00aa',
    'df://task/42\n', 'df://task/42\x00', null, undefined,
  ];
  for (const input of invalid) assert.equal(links.parseTaskLink(input), null, JSON.stringify(input));

  const manifest = JSON.parse(await readFile(fileURLToPath(new URL('./app/mods/remote-links/mod.json', import.meta.url)), 'utf8'));
  const matches = (kind, raw) => manifest.link_handlers?.some(rule =>
    rule.kind === kind && new RegExp(rule.pattern).test(raw));
  for (const raw of [
    'df://task/42',
    'df://task/',
    'http://127.0.0.1:44110/api/inspect/42',
    'http://localhost:44110/api/attempt-artifacts/42',
  ]) assert.ok(matches('url', raw), `manifest URL rule misses ${raw}`);
  for (const raw of [
    '/state/checks-42-abc.log',
    '/state/field-inputs-42-fixture-1.json',
    '/state/task_42',
    '/worker/df-42-abcdef',
    '/task/42',
    '/api/inspect/42',
  ]) assert.ok(matches('file', raw), `manifest file rule misses ${raw}`);
});

test('task link malformed clicks never fall through to shell openers', async () => {
  for (const [label, link] of [
    ['malformed df URL', urlLink('df://task/42x')],
    ['shell metacharacters in directory', fileLink('/tmp/echo$(id)/checks-42-abc.log')],
    ['shell metacharacters in suffix', fileLink('/tmp/checks-42-abc.log;rm -rf /')],
    ['encoded shell metacharacters', fileLink('/tmp/checks-42-abc.log%3brm')],
    ['metacharacters with nonnumeric reserved basename', fileLink('/tmp/checks-abc-report;rm')],
    ['shell metacharacters in a hashtag', fileLink('#42;rm')],
    ['conflicting raw and path fields', { kind: 'file', raw: '/state/checks-42-safe.log', path: '/tmp/checks-42-safe.log;rm -rf /' }],
  ]) {
    workspace();
    assert.equal(await links.handleLink({ link, source: { machine: 'cloud-worker' } }), 'handled', label);
    assert.equal(host.execCalls.length, 0, label);
  }

  for (const raw of ['#ff00aa', '#141416', '#123456']) {
    workspace();
    assert.equal(await links.handleLink({ link: fileLink(raw), source: { machine: 'cloud-worker' } }), 'pass', raw);
    assert.equal(host.execCalls.length, 0, raw);
  }

  workspace();
  const unrelatedUrl = 'https://example.test/checks-42-report?view=short';
  host.execImpl = async () => ({ code: 0 });
  assert.equal(await links.handleLink({ link: urlLink(unrelatedUrl), source: {} }), 'handled');
  assert.equal(host.execCalls.length, 1, 'ordinary URLs with query syntax keep the original opener');
  assert.equal(host.execCalls[0][1].at(-1), unrelatedUrl);
});

test('task link handoff targets the exact active or completed card without selecting an unrelated dfc ID', async () => {
  for (const id of ['42', '43']) {
    workspace();
    const raw = 'df://task/' + id;
    const link = id === '43' ? { kind: 'file', raw, path: null } : urlLink(raw);
    assert.equal(await links.handleLink({ link, source: {} }), 'handled');
    assertInspectRequest(id);
    assertPanelShown();
    host.props = { id, state: id === '43' ? 'done' : 'running' };
    const card = new TaskCard(); card.init();
    card.showRaw = true;
    card.render();
    assert.equal(card.taskId, id);
    assert.equal(card.showRaw, false);
    card.showRaw = true;
    card.render();
    assert.equal(card.showRaw, true, 'a consumed event must not erase a manual selection');
    const view = liveMap();
    view.df3.selectedReqId = 'R2';
    view.render();
    assert.equal(view.df3.selectedReqId, 'R2', 'numeric links cannot select a different T-prefixed task');
    assert.equal(host.execCalls.length, 0);
  }
});

test('status task handoff survives a pending dfc state load and is consumed only once', () => {
  workspace();
  const view = liveMap(null);
  host.shared.set('df.mapTab', { request: 'R2' });
  assert.match(textOf(view.render()), /Загружаем/);
  assert.equal(host.shared.get('df.mapTab'), null);
  view.df3.state = liveState();
  assert.match(textOf(view.render()), /Completed request.*Completed task/);
  click(byId(view.render(), 'req-pill-R1'));
  assert.ok(byId(view.render(), 'schema-task-T42'));
  assert.equal(byId(view.render(), 'schema-task-T43'), undefined);
  assert.equal(host.execCalls.length, 0);
});

test('missing project terminal reports an inline warning and never opens the wrong tab', () => {
  workspace();
  const view = liveMap();
  host.spaces = [{ id: 'elsewhere', name: 'Optimization', tabs: [{ id: 'wrong', name: 'worker-42' }] }];
  click(byId(view.render(), 'schema-task-T42'));
  assert.match(textOf(byId(view.render(), 'df3-action-banner')), /T42.*darkfactory/);
  assert.deepEqual(host.actions, []);
  assert.deepEqual(host.execCalls, []);
  assert.deepEqual(host.notifications ?? [], []);
});

test('task link explicit runtime focuses the exact live hc terminal without external ops', async t => {
  workspace();
  const snap = runtimeSnap();
  const calls = stubRuntimeSnapshotFetch(t, () => snap);
  host.terminals = [runtimeTerminal()];
  host.panes = [{ terminal: 'cloud-worker/t7', pane: 'cloud-worker/p2' }];
  assert.equal(await links.handleLink({ link: runtimeLink('abcdef'), source: {} }), 'handled');
  assert.deepEqual(calls, [{ url: '__DF_SNAPSHOT_URL__', method: 'GET' }]);
  assert.deepEqual(host.actions.filter(([action]) => action === 'pane.focus'), [
    ['pane.focus', { terminal: 'cloud-worker/t7' }],
  ]);
  assert.equal(host.actions.some(([action]) => action === 'terminal.keep'), false);
  assert.equal(host.execCalls.length, 0);
});

test('task link explicit runtime keeps a detached exact live terminal by address', async t => {
  workspace();
  const snap = runtimeSnap();
  stubRuntimeSnapshotFetch(t, () => snap);
  host.terminals = [runtimeTerminal()];
  host.panes = [];
  assert.equal(await links.handleLink({ link: runtimeLink('abcdef'), source: {} }), 'handled');
  assert.deepEqual(host.actions.filter(([action]) => action === 'terminal.keep'), [
    ['terminal.keep', { terminal: 'cloud-worker/t7' }],
  ]);
  assert.equal(host.actions.some(([action]) => action === 'pane.focus'), false);
  assert.equal(host.execCalls.length, 0);
});

test('task link explicit runtime resolves a qualified remote Space from an unqualified pin', async t => {
  const snap = runtimeSnap();
  stubRuntimeSnapshotFetch(t, () => snap);
  for (const spaceLabel of ['project', 'cloud-worker/project']) {
    workspace();
    host.spaces = [
      { id: 'control', active: true, tabs: [] },
      { id: 'cloud-worker/project', machine: 'cloud-worker', tabs: [] },
    ];
    const terminal = runtimeTerminal();
    terminal.labels['herdr.space'] = spaceLabel;
    host.terminals = [terminal];
    host.panes = [{ terminal: 'cloud-worker/t7', pane: 'cloud-worker/p2' }];
    assert.equal(await links.handleLink({ link: runtimeLink('abcdef'), source: {} }), 'handled', spaceLabel);
    assert.deepEqual(host.actions.filter(([action]) => action === 'pane.focus'), [
      ['pane.focus', { terminal: 'cloud-worker/t7' }],
    ], spaceLabel);
    assert.equal(host.execCalls.length, 0, spaceLabel);
  }
});

test('task link explicit runtime fails closed on ambiguous space or malformed repo pin and labels', async t => {
  let snap = runtimeSnap();
  stubRuntimeSnapshotFetch(t, () => snap);
  for (const [label, configure] of [
    ['ambiguous unqualified Space id', () => {
      host.spaces = [
        { id: 'cloud-worker/project', machine: 'cloud-worker', tabs: [] },
        { id: 'other-machine/project', machine: 'other-machine', tabs: [] },
      ];
    }],
    ['explicit Space repo mismatch', () => { host.spaces[1].repoId = 'optimization'; }],
    ['slot and snapshot repo conflict', treeSnap => { treeSnap.activeTrees[0].slot.repoId = 'optimization'; }],
    ['malformed snapshot repo evidence', treeSnap => { treeSnap.activeTrees[0].repoId = ['darkfactory']; }],
    ['array Space pin', treeSnap => { treeSnap.activeTrees[0].slot.herdrSpaceId = ['project']; }],
    ['numeric Space pin', treeSnap => { treeSnap.activeTrees[0].slot.herdrSpaceId = 42; }],
    ['numeric terminal task label', (_treeSnap, terminal) => { terminal.labels['darkfactory.task'] = 42; }],
    ['array terminal attempt label', (_treeSnap, terminal) => { terminal.labels['darkfactory.attempt'] = ['a']; }],
  ]) {
    workspace();
    snap = runtimeSnap();
    const terminal = runtimeTerminal();
    host.terminals = [terminal];
    host.panes = [];
    configure(snap, terminal);
    assert.equal(await links.handleLink({ link: runtimeLink('abcdef'), source: {} }), 'handled', label);
    noTerminalOrExternalAction();
    assert.equal(host.shared.get('df.inspectTask')?.taskId, '42', label);
    assertPanelShown();
  }
});

test('task link explicit runtime treats HTTP null or malformed snapshots as offline', async t => {
  const originalFetch = globalThis.fetch;
  t.after(() => { globalThis.fetch = originalFetch; });
  for (const [label, response] of [
    ['HTTP error', { ok: false, status: 503 }],
    ['null snapshot', { ok: true, json: async () => null }],
    ['malformed snapshot', { ok: true, json: async () => ({ activeTrees: null }) }],
  ]) {
    workspace();
    globalThis.fetch = async () => response;
    host.terminals = [runtimeTerminal()];
    host.panes = [{ terminal: 'cloud-worker/t7', pane: 'cloud-worker/p2' }];
    assert.equal(await links.handleLink({ link: runtimeLink('abcdef'), source: {} }), 'handled', label);
    assert.ok((host.notifications ?? []).some(notice =>
      notice?.level === 'warning' && /offline/i.test(notice.body ?? '')), label);
    assert.equal(host.shared.get('df.inspectTask'), undefined, label);
    assert.equal(host.actions.length, 0, label);
    assert.equal(host.execCalls.length, 0, label);
  }
});

test('task link explicit runtime falls back to the task map unless terminal identity is exact and unique', async t => {
  let snap = runtimeSnap();
  stubRuntimeSnapshotFetch(t, () => snap);
  const exact = runtimeTerminal();
  for (const [label, terminals, mutate] of [
    ['mismatched attempt', [{ ...exact, labels: { ...exact.labels, 'darkfactory.attempt': 'b' } }], null],
    ['mismatched name', [{ ...exact, name: 'df-42-other' }], null],
    ['non-live terminal', [{ ...exact, state: 'exited' }], null],
    ['multiple matching terminals', [exact, { ...exact, address: 'cloud-worker/t8' }], null],
    ['stale worker thread', [exact], treeSnap => { treeSnap.activeTrees[0].worker.threadId = 'df-42-deadbeef'; }],
  ]) {
    workspace();
    snap = runtimeSnap();
    mutate?.(snap);
    host.terminals = terminals;
    host.panes = [];
    assert.equal(await links.handleLink({ link: runtimeLink('abcdef'), source: {} }), 'handled', label);
    noTerminalOrExternalAction();
    assert.equal(host.shared.get('df.inspectTask')?.taskId, '42', label);
    assertPanelShown();
    host.props = { id: '42' };
    const card = new TaskCard(); card.init();
    card.showRaw = true;
    card.render();
    assert.equal(card.showRaw, false, label + ' falls back to the same pinned card');
    assert.equal(card.taskId, '42');
    noTerminalOrExternalAction();
  }
});

test('task link inspect event resets a pinned native card once without executing render-time work', () => {
  workspace();
  host.props = { id: '42' };
  host.shared.set('df.inspectTask', { taskId: '42', ts: Date.now() });
  const card = new TaskCard();
  card.init();
  card.detail = { text: '# Specification\n\nPinned card body' };
  card.loading = false;
  card.showRaw = true;
  card.render();
  assert.equal(card.showRaw, false);
  const scroll = host.scrollHandles.at(-1);
  assert.ok(scroll, 'native card must own a ScrollHandle');
  assert.equal(scroll.calls.length, 1);

  card.showRaw = true;
  card.render();
  assert.equal(card.showRaw, true, 'same inspect event must not erase the user mode again');
  assert.equal(scroll.calls.length, 1);

  host.shared.set('df.inspectTask', { taskId: '43', ts: Date.now() + 1 });
  card.render();
  assert.equal(card.taskId, '42');
  assert.equal(card.showRaw, true, 'unrelated inspect event must not change mode');
  assert.equal(scroll.calls.length, 1);
  assert.equal(host.execCalls.length, 0);
});

test('native checkpoint tooltips require a fresh, unique match for the exact space, tab and name', () => {
  workspace();
  const tabs = new Tabs(); tabs.init();
  const [control, project] = host.spaces;
  const row = { spaceId: project.id, tabId: 'worker', tabName: 'DF #42', line: 'Inspecting a test · 17s' };
  host.shared.set('df.checkpointTabs', { at: Date.now(), rows: [row] });
  assert.match(tabs.checkpointTooltip(project, project.tabs[1]), /Inspecting a test.*17s/);
  assert.equal(tabs.checkpointTooltip(control, project.tabs[1]), null);
  assert.equal(tabs.checkpointTooltip(project, project.tabs[3]), null);
  assert.equal(tabs.checkpointTooltip(project, { ...project.tabs[1], name: 'DF #43' }), null);
  host.shared.set('df.checkpointTabs', { at: Date.now(), rows: [row, row] });
  assert.equal(tabs.checkpointTooltip(project, project.tabs[1]), null);
  host.shared.set('df.checkpointTabs', { at: Date.now() - 21_000, rows: [row] });
  assert.equal(tabs.checkpointTooltip(project, project.tabs[1]), null);
});

test('workspace v2: history is bounded, per Space, and branches only on new navigation', () => {
  const history = new NavigationHistory();
  assert.equal(history.goBack(), null);
  const a = { spaceId: 'a', tabId: 'same' }, b = { spaceId: 'b', tabId: 'same' };
  history.push(a); history.push({ ...a }); history.push(b);
  assert.deepEqual(history.goBack(), a);
  assert.equal(history.goBack(), null);
  history.push({ ...a }); // The replayed tab is observed again by render().
  assert.deepEqual(history.goForward(), b);
  history.goBack();
  history.push({ spaceId: 'a', tabId: 'new' });
  assert.equal(history.goForward(), null);
  for (let i = 0; i < 25; i++) history.push({ spaceId: 'a', tabId: String(i) });
  for (let i = 23; i >= 5; i--) assert.deepEqual(history.goBack(), { spaceId: 'a', tabId: String(i) });
  assert.equal(history.goBack(), null);
});

test('workspace v2: native worker/critic are click-only; arrows return to Map and replay the exact tab', () => {
  workspace();
  const tabs = new Tabs(); tabs.init();
  const map = liveMap();
  map.expanded = true;

  const [control, project] = host.spaces;
  control.active = false; project.active = true;
  project.tabs[0].active = false; project.tabs[1].active = true;
  const bar = tabs.render();
  assert.ok(byId(bar, 'tab-shell'));
  assert.equal(byId(bar, 'tab-worker'), undefined, 'background focus is not a click');
  assert.equal(byId(bar, 'tab-critic'), undefined);
  project.tabs[0].active = true; project.tabs[1].active = false;
  control.active = true; project.active = false;
  tabs.render();

  for (const tabId of ['worker', 'critic']) {
    map.df3.state.runs[0].tab = project.tabs.find(t => t.id === tabId).name;
    map.df3.state.runs[0].role = tabId;
    click(byId(map.render(), 'schema-task-T42'));

    assert.ok(project.active && project.tabs.find(t => t.id === tabId).active);
    const atProject = tabs.render();
    assert.ok(byId(atProject, `tab-${tabId}`));
    assert.equal(byId(atProject, 'tab-other'), undefined);
    const back = byId(atProject, 'nav-back');
    assert.equal(textOf(back), '←');
    click(back);
    assert.ok(control.active && control.tabs[0].active);
    const forward = byId(tabs.render(), 'nav-forward');
    assert.equal(textOf(forward), '→');
    click(forward);
    assert.ok(project.active && project.tabs.find(t => t.id === tabId).active);
    click(byId(tabs.render(), 'nav-back'));
    tabs.render();
  }
});

test('workspace v2: ordinary task tab hops do not insert the previous target tab into history', () => {
  workspace();
  const tabs = new Tabs(); tabs.init();
  const map = liveMap();
  const [control, project] = host.spaces;
  project.tabs.push({ id: 'task-43', name: 'T43' });
  map.df3.selectedReqId = 'R2';
  tabs.render();
  host.afterRun = () => tabs.render();
  click(byId(map.render(), 'schema-task-T43'));

  host.afterRun = null;
  assert.ok(project.active && project.tabs.find(t => t.id === 'task-43').active);

  const back = byId(tabs.render(), 'nav-back');
  click(back);
  assert.ok(control.active && control.tabs[0].active);
  const forward = byId(tabs.render(), 'nav-forward');
  click(forward);
  assert.ok(project.active && project.tabs.find(t => t.id === 'task-43').active);
});

test('status keeps host, quota and exact session context when switching between live worker and critic', () => {
  workspace();
  host.spaces[0].active = false; host.spaces[1].active = true;
  const status = new Status(); status.init();
  status.hub = { sessions: [
    { space: 'Darkfactory', host: 'another', ageSec: 0, model: 'foreign-model', ctxPct: 90 },
    { space: 'Darkfactory', host: 'cloud-worker', ageSec: 1, model: 'test-model', ctxPct: 0 },
  ], agyQuota: { windows: [{ label: 'Gemini 5h', remPct: 15 }] } };
  status.state = liveState({ Queue: ['T08', 'T09'] });
  const segments = status.render().kids;
  assert.deepEqual(segments.map(n => n.key), ['df-host-pill', 'df-ctx-pill', 'df-active-task-pill', 'df-board-pill', 'df-quota-pill']);
  assert.match(textOf(segments[0]), /cloud-worker/);
  assert.match(textOf(segments[1]), /test-model.*ctx 0%/);
  assert.match(textOf(segments[2]), /T42.*Current task/);
  assert.match(textOf(segments[3]), /1 running.*2 queued/);
  assert.equal(textOf(segments[4]), 'Gemini 5h 15%');
  status.hub.sessions.pop(); status.state = null;
  const missing = status.render().kids;
  assert.doesNotMatch(textOf(missing[1]), /foreign-model/);
  assert.match(textOf(missing[2]), /offline/i);

  const project = host.spaces[1];
  project.tabs[1].name = 'DF #T42';
  project.tabs[2].name = 'L2 #T42';
  for (const tab of project.tabs) tab.active = tab.id === 'worker';
  status.state = liveState();
  status.state.runs.push({ ...status.state.runs[0], id: 'l2', tab: 'l2', role: 'critic', model: 'native-critic', ctxPct: null });
  status.hub.sessions = [{ space: 'Darkfactory', host: 'cloud-worker', ageSec: 0, model: 'unrelated' },
    { tabId: 'other', taskId: 'T42', role: 'worker', space: 'Darkfactory', host: 'cloud-worker', ageSec: 0, model: 'wrong-tab' }];
  const nativeCtx = textOf(status.render().kids[1]);
  assert.match(nativeCtx, /native-worker.*ctx 12%/);
  assert.doesNotMatch(nativeCtx, /unrelated|wrong-tab/);
  project.repoId = 'foreign';
  const foreignCtx = textOf(status.render().kids[1]);
  assert.doesNotMatch(foreignCtx, /native-worker|unrelated/);
  project.repoId = 'darkfactory';
  for (const tab of project.tabs) tab.active = tab.id === 'critic';
  const criticCtx = textOf(status.render().kids[1]);
  assert.match(criticCtx, /native-critic · ctx —/);
  assert.doesNotMatch(criticCtx, /native-worker|ctx 12%|unrelated/);
});

test('docked and expanded map keep the live project pipeline and zero-quota subscription separate', () => {
  workspace();
  host.shared.set('df.telemetry', { quotas: { providers: [
    { id: 'devin', label: 'Devin', status: 'ok', windows: [{ label: 'Weekly', remPct: 0, usedPct: 100 }] },
  ] } });
  const view = liveMap();
  view.snap = { activeTrees: [{ ...liveTree, repoId: 'optimization', taskId: 'foreign' }] };
  for (const expanded of [false, true]) {
    view.expanded = expanded;
    view.tab = 'df3';
    const schema = view.render();
    assert.match(textOf(schema), /T42.*Current task.*native-worker/);
    assert.doesNotMatch(textOf(schema), /foreign|Completed task/);
    click(byId(schema, 'tab-queue'));
    const queue = view.render();
    assert.match(textOf(byId(queue, 'queue-project-darkfactory')), /Darkfactory.*2 зад\./);
    click(byId(queue, 'queue-req-R1'));
    assert.equal(view.df3.subtab, 'schema');
    click(byId(view.render(), 'seg-fleet'));
    assert.match(textOf(view.render()), /Devin 7d 0%/);
  }
});

test('terminal map evidence uses the slot attempt, excluding an older telemetry epoch', () => {
  const usage = { projects: [{ id: 'darkfactory', tasks: [{ id: '42', latest: {
    attemptId: 'prior', phases: { l1_local: 'fail', l2_critic: 'fail' },
  } }] }] };
  const overview = projectsOverview({ snapshot: darkfactorySnap(), usage, slots: [
    { repoId: 'darkfactory', taskId: '42', attemptId: 'a', phase: 'checking' },
  ] });
  const row = overview.cards.find(c => c.id === 'darkfactory').tasks[0];
  assert.equal(row.slot.attemptId, 'a');
  assert.equal(row.progress[1], 'running');
  assert.equal(row.progress[2], 'running');
  const artifact = { taskId: '42', attemptId: 'a', epoch: 2, checks: [{ status: 'pass', tail: 'current tail' }] };
  assert.deepEqual(taskPipeline(row, artifact)[2].details.checks, artifact.checks);
});

test('terminal map suppresses checks, reviews and session jumps for the wrong task or attempt', () => {
  const row = { id: '42', tree: darkfactoryRun() };
  for (const identity of [
    { taskId: '43', attemptId: 'a' }, { taskId: '42', attemptId: 'wrong' }, { taskId: '42' },
  ]) {
    const pipeline = taskPipeline(row, {
      ...identity, sha: 'a'.repeat(40), checks: [{ tail: 'wrong' }], reviews: [{ role: 'critic', sessionId: 'wrong' }],
    });
    assert.equal(pipeline[2].details.candidate, null);
    assert.deepEqual(pipeline[2].details.checks, []);
    assert.deepEqual(pipeline[3].details.reviews, []);
    assert.deepEqual(pipeline[3].jumps, []);
  }
});

async function terminalMap(t, readArtifact) {
  const input = Object.assign(new PassThrough(), { isTTY: true, setRawMode() {} });
  const out = Object.assign(new PassThrough(), { isTTY: true, columns: 110, rows: 50 });
  let frame = '';
  out.on('data', chunk => { frame = String(chunk); });
  const calls = [];
  t.after(() => { input.write('q'); input.destroy(); out.destroy(); });
  await runMap({
    input, out, hyperlinks: false, sample: async () => ({ slots: [
      { taskId: '42', repoId: 'darkfactory', attemptId: 'a', phase: 'working' },
      { taskId: '43', repoId: 'darkfactory', attemptId: 'b', phase: 'checking' },
    ] }),
    readApi: async (_port, path) => {
      if (path === '/api/snapshot') return {};
      calls.push(path);
      return readArtifact(path);
    },
  });
  return {
    frame: () => frame, calls,
    key: key => input.write(key),
    click(label) {
      const y = frame.split('\r\n').findIndex(line => line.includes(label)) + 1;
      assert.ok(y > 0, label);
      input.write('\x1b[<0;4;' + y + 'M\x1b[<0;4;' + y + 'm');
    },
  };
}

test('out-of-order artifact response is discarded after returning to the portfolio', async t => {
  const pending = Promise.withResolvers();
  const ui = await terminalMap(t, path => path.endsWith('/42') ? pending.promise :
    { taskId: '43', attemptId: 'b', checks: [{ tail: 'current evidence' }] });
  ui.click('#42');
  assert.match(ui.frame(), /Loading attempt evidence/);
  ui.click('Projects Overview');
  ui.click('#43');
  await new Promise(resolve => setImmediate(resolve));
  ui.click('L1 & Tamper');
  assert.match(ui.frame(), /current evidence/);
  pending.resolve({ taskId: '42', attemptId: 'a', checks: [{ tail: 'stale tail' }] });
  await new Promise(resolve => setImmediate(resolve));
  assert.match(ui.frame(), /current evidence/);
  assert.doesNotMatch(ui.frame(), /stale tail/);
  assert.deepEqual(ui.calls, ['/api/attempt-artifacts/42', '/api/attempt-artifacts/43']);
});

test('terminal zoom exposes the exact worker candidate inline and returns to the portfolio', async t => {
  const sha = 'a'.repeat(40);
  const ui = await terminalMap(t, () => ({ taskId: '42', attemptId: 'a', sha, workerSession: 'worker-sample' }));
  ui.click('#42');
  await new Promise(resolve => setImmediate(resolve));
  ui.key('+');
  assert.match(ui.frame(), /level2_artifacts/);
  ui.click('Worker');
  assert.match(ui.frame(), new RegExp(sha));
  assert.match(ui.frame(), /worker-sample/);
  ui.key('-');
  assert.match(ui.frame(), /level1_pipeline/);
  ui.click('Projects Overview');
  assert.match(ui.frame(), /Darkfactory.*LIVE 2/);
  assert.doesNotMatch(ui.frame(), new RegExp(sha));
  assert.deepEqual(ui.calls, ['/api/attempt-artifacts/42']);
});

test('a candidate SHA change never exposes stale worker checks or a stale verified receipt', () => {
  const previous = 'c'.repeat(40);
  const current = 'd'.repeat(40);
  const row = { id: '42', slot: { sha: previous, attemptId: 'a' } };
  const evidence = { taskId: '42', attemptId: 'a', sha: previous, receipt: { outcome: 'verified' },
    checks: [{ file: 'gate.log', tail: 'old candidate' }] };
  assert.equal(taskPipeline(row, evidence)[2].details.candidate, previous);
  row.slot.sha = current;
  const pipeline = taskPipeline(row, evidence);
  assert.equal(pipeline[1].details.sha, current);
  assert.equal(pipeline[4].details.verifiedReceipt, null);
  assert.doesNotMatch(JSON.stringify(pipeline), /old candidate|cccccccc/);
});

test('unknown or conflicting project identities cannot capture a live task tab', () => {
  workspace();
  const state = liveState();
  const task = state.tasks[0];
  host.spaces[1].repoId = 'optimization';
  host.spaces[1].tabs.push({ name: 'worker-42', id: 'wrong' });
  assert.equal(findHerdrTargetForTask(task, state, host.spaces), null);
  assert.equal(findHerdrTargetForTask({ ...task, project: 'unknown' }, state, host.spaces), null);
  assert.equal(host.execCalls.length, 0);
  assert.deepEqual(host.actions, []);
});

test('expanded map runs on the control plane and ambiguous worker spaces never receive a task action', () => {
  workspace();
  host.machines = [{ name: 'cloud-worker', layout: 'idle' }];
  const view = liveMap();
  host.spaces[0].tabs[0].name = 'Control';
  host.spaces[0].active = false;
  host.spaces[1].active = true;
  click(byId(view.render(), 'toggle-expand'));
  const created = host.actions.find(([action]) => action === 'tab.new');
  assert.equal(created[1].space, 'control');
  assert.equal(created[1].props.tab, 'df3');
  assert.equal(created[1].mod, 'factory-map');
  assert.equal(created[1].props.expanded, true);
  workspace();
  host.spaces.push({ ...host.spaces[1], id: 'another/project' });
  click(byId(view.render(), 'schema-task-T42'));
  assert.deepEqual(host.actions, []);
  assert.deepEqual(host.notifications ?? [], []);
  assert.match(textOf(view.render()), /Терминал T42 не найден/);
});

test('active task routing ignores exited, contradictory and ambiguous terminals and partial task IDs', () => {
  workspace();
  const state = liveState();
  const task = state.tasks[0];
  const terminal = { name: 'run-42', state: 'live', address: 'cloud-worker/t1' };
  host.spaces[1].tabs.push({ name: 'dfc-T420-worker', id: 'other-task' });
  const target = terms => findHerdrTargetForTask(task, state, host.spaces, terms);
  assert.equal(target([{ ...terminal, state: 'exited' }]).kind, 'space');
  assert.equal(target([{ ...terminal, labels: { 'darkfactory.task': 'T420' } }]).kind, 'space');
  assert.equal(target([{ ...terminal, labels: { 'darkfactory.run': 'ended' } }]).kind, 'space');
  assert.equal(target([terminal, { ...terminal, address: 'cloud-worker/t2' }]), null);
  assert.deepEqual(target([terminal]), { kind: 'keep', terminal: 'cloud-worker/t1', spaceId: 'project' });
  host.spaces[1].tabs.push({ name: 'dfc-T42-worker', id: 'correct' });
  assert.equal(target([]).tabId, 'correct');
});

test('artifact evidence lists genuine files from both gates and only the matching attempt', () => {
  const artifact = {
    taskId: '42', attemptId: 'a',
    tamper: { ok: false, reason: 'tree changed', violations: [null, { file: 'tampered.js', line: 4, summary: 'unexpected write' }] },
    scope_fence: { ok: false, reason: 'scope failed', violations: ['out/of/scope.js', null] },
    checks: [null, { file: 'gate.log', status: 'fail', tail: 'gate tail' }],
  };
  const task = { id: '42', tree: darkfactoryRun() };
  const evidence = taskPipeline(task, artifact)[2].details;
  const blocks = map.buildStageDetailBlocks(evidence);
  for (const kind of ['tamper', 'scope_fence']) {
    const block = blocks.find(b => b.kind === kind);
    assert.equal(block.summary, 'fail');
    assert.deepEqual(block.details.evidence, artifact[kind]);
  }
  assert.deepEqual(blocks.find(b => b.kind === 'l1_local').details.checks, artifact.checks);
  const stale = taskPipeline(task, { ...artifact, attemptId: 'prior' })[2].details;
  assert.equal(stale.tamper, null);
  assert.equal(stale.scope_fence, null);
  assert.deepEqual(stale.checks, []);
});

test('inline factory evidence redacts credentials and identities without hiding commit SHAs', () => {
  workspace();
  const view = liveMap();
  const sha = 'e'.repeat(40);
  const unsafe = [
    'Authorization' + ': Bearer ' + 'private-value',
    'password' + ' = spaced secret value',
    'contact owner' + '@example.invalid or encoded%40example.invalid',
    'checkout /home/' + 'fixture/repo',
    ['-----BEGIN', 'PRIVATE', 'KEY-----'].join(' '),
    'incomplete-key-material',
  ].join('\n');
  const page = normalizeFactoryEvents({ recent_events: [
    { kind: 'task_failed', task: 'T42', message: unsafe },
  ] });
  view.df3.latestEvent = page.recent[0];
  const text = textOf(byId(view.render(), 'factory-event-banner'));
  assert.doesNotMatch(text, /private-value|spaced secret value|owner@|encoded%40|fixture\/repo|incomplete-key-material/);
  assert.match(text, /\[REDACTED\]/);
  assert.equal(safeLogText(sha), sha);
  assert.deepEqual(host.execCalls, []);
});

test('portfolio metrics distinguish measured zero from missing data', () => {
  const usage = { projects: [
    { id: 'darkfactory', tasks: [], total: { tokens: 0, usd: 0 } },
    { id: 'optimization', tasks: [], total: { tokens: null, usd: null } },
  ] };
  const cards = projectsOverview({ usage }).cards;
  assert.deepEqual(cards.find(p => p.id === 'darkfactory').total, { tokens: 0, usd: 0 });
  assert.deepEqual(cards.find(p => p.id === 'optimization').total, { tokens: null, usd: null });
  const measured = taskPipeline({ usage: { elapsedMs: 0, total: usage.projects[0].total } }).at(-1);
  const unknown = taskPipeline({}).at(-1);
  assert.equal(measured.details.durationMs, 0);
  assert.equal(unknown.details.durationMs, null);
  assert.equal(unknown.details.total.tokens, null);
});

test('native candidate display is scoped to the chosen request and never runs a shell preview', () => {
  workspace();
  const state = liveState();
  state.tasks[0].sha = 'b'.repeat(40);
  state.tasks[1].sha = 'c'.repeat(40);
  const view = liveMap(state);
  assert.match(textOf(view.render()), /T42.*bbbbbbb/);
  assert.doesNotMatch(textOf(view.render()), /ccccccc/);
  click(byId(view.render(), 'req-pill-R2'));
  assert.match(textOf(view.render()), /T43.*ccccccc/);
  assert.doesNotMatch(textOf(view.render()), /bbbbbbb/);
  assert.deepEqual(host.execCalls, []);
  assert.deepEqual(host.actions, []);
});

test('machines: stale or unknown worker VM state exposes no wake or sleep action', t => {
  const now = Date.parse('2026-11-24T12:00:00Z');
  t.mock.method(Date, 'now', () => now);
  workspace();
  host.machines = [{ name: 'cloud-worker', layout: 'idle' }];
  host.shared.set('df.telemetry', { quotas: { providers: [] }, liveHosts: [{ host: 'cloud-worker', live: false }] });
  const mapInstance = new FactoryMap();
  mapInstance.init();
  mapInstance.snap = {
    ts: new Date(Date.now() - 30000).toISOString(),
    boardStatus: { ok: true }, slots: [], running: [], activeTrees: [],
    finops: { computeVms: [{ id: 'cloud-bb-worker', state: 'stopped', source: 'metered', usageUpdatedAt: new Date(now).toISOString() }], computeQuotas: [], cloudCredits: [] },
    fleetTelemetry: { hosts: [] },
  };
  const rendered = mapInstance.renderFleetView({});
  assert.equal(byId(rendered, 'wake-cloud-worker'), undefined);
  assert.equal(byId(rendered, 'sleep-cloud-worker'), undefined);
  assert.match(textOf(rendered), /stale\/unknown/);
  mapInstance.snap.ts = new Date(now).toISOString();
  const vm = mapInstance.snap.finops.computeVms[0];
  vm.source = 'static';
  const staticRendered = mapInstance.renderFleetView({});
  assert.equal(byId(staticRendered, 'wake-cloud-worker'), undefined);
  assert.equal(byId(staticRendered, 'sleep-cloud-worker'), undefined);
  vm.source = 'metered';
  for (const age of [60_000, 120_000]) {
    vm.usageUpdatedAt = new Date(now - age).toISOString();
    assert.ok(byId(mapInstance.renderFleetView({}), 'wake-cloud-worker'), `sample age ${age}ms`);
  }
  vm.usageUpdatedAt = new Date(now - 120_001).toISOString();
  const staleVmRendered = mapInstance.renderFleetView({});
  assert.equal(byId(staleVmRendered, 'wake-cloud-worker'), undefined);
  assert.equal(byId(staleVmRendered, 'sleep-cloud-worker'), undefined);
});

test('machines: wake uses fixed cloud-brain helper only for fresh stopped worker state', async () => {
  workspace();
  host.machines = [{ name: 'cloud-worker', layout: 'idle' }];
  host.execImpl = async () => ({ code: 0 });
  host.shared.set('df.telemetry', { quotas: { providers: [] }, liveHosts: [{ host: 'cloud-worker', live: false }] });
  const mapInstance = new FactoryMap();
  mapInstance.init();
  mapInstance.snap = {
    ts: new Date().toISOString(),
    boardStatus: { ok: true }, slots: [], running: [], activeTrees: [],
    finops: { computeVms: [{ id: 'cloud-bb-worker', state: 'stopped', source: 'metered', usageUpdatedAt: new Date().toISOString() }], computeQuotas: [], cloudCredits: [] },
    fleetTelemetry: { hosts: [] },
  };
  const wake = byId(mapInstance.renderFleetView({}), 'wake-cloud-worker');
  assert.ok(wake);
  const tasks = [];
  clickWithSpawn(wake, spawnCx(tasks));
  await Promise.all(tasks);
  assert.equal(host.execCalls.length, 1);
  assert.equal(host.execCalls[0][0], '__DF_WORKER_HOME__/.local/bin/df-wake-worker');
  assert.deepEqual(host.execCalls[0][1], []);
  assert.equal(host.execCalls[0][2].on, 'cloud-brain');
});

test('machines: sleep requires confirmation, rechecks idle fresh state and uses graceful guest poweroff', async () => {
  workspace();
  host.execImpl = async () => ({ code: 0 });
  host.shared.set('df.telemetry', { quotas: { providers: [] }, liveHosts: [{ host: 'cloud-worker', live: true }] });
  const mapInstance = new FactoryMap();
  mapInstance.init();
  mapInstance.snap = {
    ts: new Date().toISOString(),
    boardStatus: { ok: true }, slots: [], running: [], activeTrees: [],
    finops: { computeVms: [{ id: 'cloud-bb-worker', state: 'running', source: 'metered', usageUpdatedAt: new Date().toISOString(), activeSlots: 0 }], computeQuotas: [], cloudCredits: [] },
    fleetTelemetry: { hosts: [] },
  };
  const sleep = byId(mapInstance.renderFleetView({}), 'sleep-cloud-worker');
  assert.ok(sleep);
  clickWithSpawn(sleep, spawnCx());
  assert.deepEqual(host.execCalls, []);
  const confirming = mapInstance.renderFleetView({});
  const confirm = byId(confirming, 'confirm-sleep-cloud-worker');
  assert.ok(confirm);
  assert.ok(byId(confirming, 'cancel-sleep-cloud-worker'));
  mapInstance.snap.running = [{ task_id: '99' }];
  clickWithSpawn(confirm, spawnCx());
  assert.equal(host.execCalls.length, 0);
  assert.match(String(mapInstance.machineActionStatus), /rejected/);
  mapInstance.snap.running = [];
  clickWithSpawn(sleep, spawnCx());
  const confirmAfterRecheck = byId(mapInstance.renderFleetView({}), 'confirm-sleep-cloud-worker');
  assert.ok(confirmAfterRecheck);
  const tasks = [];
  clickWithSpawn(confirmAfterRecheck, spawnCx(tasks));
  await Promise.all(tasks);
  assert.equal(host.execCalls.length, 2);
  assert.equal(host.execCalls[0][0], '__DF_WORKER_HOME__/.local/bin/df-sleep-worker');
  assert.deepEqual(host.execCalls[0][1], []);
  assert.equal(host.execCalls[0][2].on, 'cloud-brain');
  assert.equal(host.execCalls[0][2].timeout, 12000);
  assert.equal(host.execCalls[1][0], 'sudo');
  assert.deepEqual(host.execCalls[1][1], ['-n', 'systemctl', '--no-ask-password', '--no-block', 'poweroff']);
  assert.equal(host.execCalls[1][2].on, 'cloud-worker');
  assert.equal(host.execCalls[1][2].timeout, 12000);
});

test('machines: sleep rolls back manual-sleep marker when worker poweroff fails', async () => {
  workspace();
  host.execImpl = async (cmd, args) => {
    if (cmd === 'sudo' && args.includes('poweroff')) return { code: 1 };
    return { code: 0 };
  };
  host.shared.set('df.telemetry', { quotas: { providers: [] }, liveHosts: [{ host: 'cloud-worker', live: true }] });
  const mapInstance = new FactoryMap();
  mapInstance.init();
  mapInstance.snap = {
    ts: new Date().toISOString(),
    boardStatus: { ok: true }, slots: [], running: [], activeTrees: [],
    finops: { computeVms: [{ id: 'cloud-bb-worker', state: 'running', source: 'metered', usageUpdatedAt: new Date().toISOString(), activeSlots: 0 }], computeQuotas: [], cloudCredits: [] },
    fleetTelemetry: { hosts: [] },
  };
  const sleep = byId(mapInstance.renderFleetView({}), 'sleep-cloud-worker');
  clickWithSpawn(sleep, spawnCx());
  const confirm = byId(mapInstance.renderFleetView({}), 'confirm-sleep-cloud-worker');
  const tasks = [];
  clickWithSpawn(confirm, spawnCx(tasks));
  await Promise.all(tasks);
  assert.equal(host.execCalls.length, 3);
  assert.equal(host.execCalls[2][0], '__DF_WORKER_HOME__/.local/bin/df-sleep-worker');
  assert.deepEqual(host.execCalls[2][1], ['--clear']);
  assert.equal(host.execCalls[2][2].on, 'cloud-brain');
  assert.match(String(mapInstance.machineActionStatus), /worker stop failed with status 1/);
});

test('machines: missing, malformed or busy worker counters never prove idle', () => {
  for (const counter of [undefined, '0', 1, [null]]) {
    workspace();
    host.shared.set('df.telemetry', { quotas: { providers: [] }, liveHosts: [{ host: 'cloud-worker', live: true }] });
    const mapInstance = new FactoryMap();
    mapInstance.init();
    const vm = { id: 'cloud-bb-worker', state: 'running', source: 'metered', usageUpdatedAt: new Date().toISOString() };
    if (counter !== undefined) vm.activeSlots = counter;
    mapInstance.snap = {
      ts: new Date().toISOString(),
      boardStatus: { ok: true }, slots: [], running: [], activeTrees: [],
      finops: { computeVms: [vm], computeQuotas: [], cloudCredits: [] },
      fleetTelemetry: { hosts: [] },
    };
    assert.equal(byId(mapInstance.renderFleetView({}), 'sleep-cloud-worker'), undefined, `counter ${String(counter)}`);
  }
});

test('machines: duplicate registrations or conflicting power states expose no action', () => {
  for (const variant of ['duplicate-machine', 'duplicate-vm', 'conflict']) {
    workspace();
    host.shared.set('df.telemetry', { quotas: { providers: [] }, liveHosts: [{ host: 'cloud-worker', live: false }] });
    if (variant === 'duplicate-machine') host.machines = [{ name: 'cloud-worker', layout: 'idle' }, { name: 'cloud-worker', layout: 'idle' }];
    else host.machines = [{ name: 'cloud-worker', layout: variant === 'conflict' ? 'ready' : 'idle' }];
    const vm = { id: 'cloud-bb-worker', state: 'stopped', source: 'metered', usageUpdatedAt: new Date().toISOString() };
    const mapInstance = new FactoryMap();
    mapInstance.init();
    mapInstance.snap = {
      ts: new Date().toISOString(),
      boardStatus: { ok: true }, slots: [], running: [], activeTrees: [],
      finops: { computeVms: variant === 'duplicate-vm' ? [vm, { ...vm }] : [vm], computeQuotas: [], cloudCredits: [] },
      fleetTelemetry: { hosts: [] },
    };
    const rendered = mapInstance.renderFleetView({});
    assert.equal(byId(rendered, 'wake-cloud-worker'), undefined, variant);
    assert.equal(byId(rendered, 'sleep-cloud-worker'), undefined, variant);
  }
});

test('native queue covers the portfolio and opens a request with its DAG and inline stages', () => {
  workspace();
  const state = liveState({
    Projects: [{ ID: 'agent-catalog', Name: 'Agent Catalog', Rank: 10 }],
    Tasks: [
      { ID: 'T42', Request: 'R1', Project: 'darkfactory', Status: 'running', Title: 'Build' },
      { ID: 'T43', Request: 'R1', Project: 'darkfactory', Status: 'waiting_deps', Title: 'Ship', Deps: ['T42'] },
      { ID: 'T51', Request: 'R3', Project: 'optimization', Status: 'queued', Title: 'Outside request' },
    ],
  });
  const view = liveMap(state);
  view.expanded = true;
  view.snap = { ...darkfactorySnap(), eventsTail: [{ kind: 'obsolete-event' }] };
  click(byId(view.render(), 'tab-queue'));
  const queue = view.render();
  const labels = { ...PROJECTS, 'agent-catalog': 'Agent Catalog' };
  assert.equal(Object.keys(labels).length, 10);
  for (const [id, label] of Object.entries(labels)) {
    const group = byId(queue, 'queue-project-' + id);
    assert.ok(group, id);
    assert.ok(textOf(group).includes(label));
  }
  assert.match(textOf(byId(queue, 'queue-project-darkfactory')), /2 зад\./);
  click(byId(queue, 'queue-req-R1'));
  const schema = view.render();
  assert.match(textOf(schema), /Этап 1.*T42.*Build.*Этап 2.*T43.*Ship/);
  assert.doesNotMatch(textOf(schema), /T51|Outside request|obsolete-event|Live darkfactory card/);
  for (const task of ['T42', 'T43']) {
    for (const stage of ['worker', 'l1', 'l2', 'proof']) assert.ok(byId(schema, 'stage-' + task + '-' + stage));
  }
  assert.deepEqual(host.execCalls, []);
  assert.deepEqual(host.actions, []);
});

test('history groups requests by project and only the selected task supplies its proof', () => {
  workspace();
  const sha = 'd'.repeat(40);
  const state = liveState({
    Proofs: [
      { ID: 'P1', Task: 'T43', SHA: sha, L2: 'critic', Files: 4, L1: 'l1' },
      { ID: 'P2', Task: 'T99', SHA: 'e'.repeat(40), Failed: 'another task' },
    ],
  });
  state.requests.push({ id: 'R3', project: 'optimization', title: 'Other project', status: 'active' });
  const groups = groupByProject(state);
  assert.deepEqual(groups.find(g => g.project.id === 'darkfactory').requests.map(r => r.id), ['R1', 'R2']);
  assert.deepEqual(groups.find(g => g.project.id === 'optimization').requests.map(r => r.id), ['R3']);
  const view = liveMap(state);
  view.df3.subtab = 'queue';
  const queue = view.render();
  assert.doesNotMatch(textOf(byId(queue, 'queue-project-darkfactory')), /Other project/);
  click(byId(queue, 'queue-req-R2'));
  const pipeline = byId(view.render(), 'schema-task-T43');
  assert.match(textOf(pipeline), /Completed task.*4 ✓.*P1.*Книга/);
  assert.doesNotMatch(textOf(pipeline), /another task|P2/);
  click(byId(view.render(), 'tab-book'));
  const proof = byId(view.render(), 'proof-row-P1');
  assert.match(textOf(proof), /P1.*T43.*ddddddd.*L1: 4.*L2 ✓.*Книга ✓/);
  assert.doesNotMatch(textOf(proof), /Выпуск ✓/);
});

test('history preserves unknown measurements when only one side of the token count is metered', () => {
  workspace();
  const view = liveMap();
  view.tab = 'fleet';
  view.df3.scorecard = normalizeFactoryScorecard({
    summary_24h: { published: 0, tokens_in: 0, tokens_out: null, cost_micro: null },
    summary_7d: { published: 0, tokens_in: null, tokens_out: 0 },
  });
  const scorecard = textOf(byId(view.render(), 'scorecard-card'));
  assert.equal(scorecard.match(/— tok/g).length, 2);
  assert.equal(scorecard.match(/0 published/g).length, 2);
  assert.doesNotMatch(scorecard, /0 tok|\$0\.00/);
});

test('completed requests retain their run history while the active pipeline shows only current work', () => {
  workspace();
  const state = liveState();
  state.runs.push(
    { id: 'previous', task: 'T43', role: 'worker', model: 'previous-model', status: 'fail', end: 5 },
    { id: 'final', task: 'T43', role: 'worker', model: 'final-model', status: 'ok', end: 10 },
  );
  const view = liveMap(state);
  assert.match(textOf(view.render()), /Current task.*native-worker/);
  assert.doesNotMatch(textOf(view.render()), /Completed task|final-model/);
  click(byId(view.render(), 'req-pill-R2'));
  assert.match(textOf(view.render()), /Completed request.*Completed task.*final-model/);
  assert.doesNotMatch(textOf(view.render()), /previous-model|native-worker/);
  assert.equal(state.runs.filter(r => r.task === 'T43').length, 2);
  const pipeline = buildTaskPipeline(state.tasks.find(t => t.id === 'T43'), state);
  assert.equal(pipeline[0].status, 'done');
  click(byId(view.render(), 'req-pill-R1'));
  assert.match(textOf(view.render()), /Current task/);
  assert.doesNotMatch(textOf(view.render()), /Completed task/);
});

test('semantic map: zoom thresholds, portfolio whitelist and breadcrumbs', () => {
  assert.deepEqual([0.4, 0.649, 0.65, 1.149, 1.15, 1.5].map(z => map.lodForZoom(z)), ['level0_portfolio','level0_portfolio','level1_pipeline','level1_pipeline','level2_artifacts','level2_artifacts']);
  assert.equal(map.lodForZoom(1.5, true), 'level0_portfolio');
  assert.deepEqual(map.buildBreadcrumbs('optimization', '42').map(c => c.label), ['Portfolio','Optimization','#42']);
  for (const id of ['ideas','tasks','unknown']) assert.deepEqual(map.buildBreadcrumbs(id,'42').map(c=>c.label), ['Portfolio']);
});

test('workspace v2: app entry points parse and keep network endpoints templated', async () => {
  for (const name of ['df-tabs', 'df-status', 'factory-map']) {
    const path = fileURLToPath(new URL(`./app/mods/${name}/main.js`, import.meta.url));
    execFileSync(process.execPath, ['--check', path]);
    const source = await readFile(path, 'utf8');
    assert.doesNotMatch(source, /https?:\/\/[\w.-]+/);
    if (name === 'df-status') {
      assert.match(source, /__DF_DF3_WEB_URL__/);
      assert.doesNotMatch(source, /__DF_SNAPSHOT_URL__|estimatedMonthCostEur|€/);
    }
    if (name === 'factory-map') {
      assert.match(source, /__DF_SNAPSHOT_URL__/);
      assert.match(source, /__DF_CONTROL_ROOM_URL__/);
      assert.doesNotMatch(source, /\/api\/attempt-artifacts\//);
      assert.doesNotMatch(source, /viewPill\("tasks"/);
      assert.doesNotMatch(source, /\(click to inspect\)/);
      assert.ok((source.match(/Inspect ↗/g) ?? []).length <= 1, 'repeated visible Inspect ↗ affordances');
    }
  }
});

test('versioned entry points parse without running any services',()=>{
  for(const name of ['df-herdr-telemetry','factory-map-v4']) execFileSync(process.execPath,['--check',fileURLToPath(new URL(`./${name}.mjs`,import.meta.url))]);
});

test('discovers legacy, MR and dispatcher slots; repeated attempts do not multiply known spend',async t=>{
  const root=await mkdtemp(join(tmpdir(),'df-map-')); t.after(()=>rm(root,{recursive:true,force:true}));
  for(const [i,dir] of ['darkfactory/daemon-state2','darkfactory-b-state','darkfactory-mr-c-state','darkfactory/dispatcher/slots/d'].entries()) {
    const path=join(root,dir), id=String(40+i%2); await mkdir(path,{recursive:true});
    const rec={kind:'attempt_summary',schema:1,task_id:id,attempt_id:'a'+i,epoch:i,repo_id:i%2?'optimization':'darkfactory',tokens:{worker:{input:10,output:2,cached:5},critic:{input:3},arbiter:{output:1}},cost_usd:0.25};
    await writeFile(join(path,'telemetry.jsonl'),[rec,rec].map(x=>JSON.stringify(x)).join('\n'));
  }
  const scan=await scanFactory({stateHome:root,stateDirs:[]}); const data=rollup(scan.records);
  assert.equal(data.projects.length,2); assert.equal(data.total.tokens,64); assert.equal(data.total.usd,1);
  for(const p of data.projects){assert.equal(p.tasks.length,1);assert.deepEqual(p.tasks[0].roles.worker,{tokens:24,usd:null});assert.equal(p.total.tokens,32);}
  assert.equal(rollup([]).total.tokens,null);
});

test('unified registry pins slot inode; per-role USD preserves zero and does not double-count task cost',async t=>{
  const root=await mkdtemp(join(tmpdir(),'df-registry-'));t.after(()=>rm(root,{recursive:true,force:true}));
  const registry=join(root,'darkfactory-lab','slots');await mkdir(registry,{recursive:true,mode:0o700});
  const rec={kind:'attempt_summary',schema:1,task_id:'70',epoch:4,attempt_id:'a',repo_id:'optimization',tokens:{worker:0,critic:12},costs:{worker:0,critic:0.2},cost_usd:0.2};
  for(const [index,name] of ['enrolled','stale'].entries()){
    const state=join(root,name);await mkdir(state);const info=await stat(state);
    await writeFile(join(registry,String(index).repeat(64)+'.json'),JSON.stringify({state,device:info.dev,inode:info.ino+index}));
    await writeFile(join(state,'telemetry.jsonl.1'),JSON.stringify({...rec,task_id:String(70+index)}));
  }
  const {records}=await scanFactory({stateHome:root,stateDirs:[]});assert.equal(records.length,1);
  const usage=rollup(records),task=usage.projects[0].tasks[0];
  assert.deepEqual(task.roles.worker,{tokens:0,usd:0});assert.deepEqual(task.roles.arbiter,{tokens:null,usd:null});
  assert.deepEqual(task.roles.critic,{tokens:12,usd:0.2});assert.deepEqual(usage.total,{tokens:12,usd:0.2});
});

test('overview exposes every project and one-hop task targets, pipeline has five always available stages',()=>{
  const snapshot={boardExplorer:{channels:[{name:'ops',tasks:[{id:'42',repoId:'darkfactory',state:'claimed',title:'Ship',labels:{owner_request:'Exact\nrequest',allowed_paths:'ops/a'}}]}]}};
  const model=projectsOverview({snapshot,slots:[{taskId:'42',repoId:'darkfactory',phase:'working',attemptId:'r1'}]});
  assert.deepEqual(model.cards.map(p=>p.id), Object.keys(PROJECTS));
  assert.equal(model.cards.find(p=>p.id==='music-restoration').label, 'Music Restoration');
  const card=model.cards.find(p=>p.id==='darkfactory');
  assert.equal(card.live,1);assert.equal(card.tasks[0].id,'42');assert.equal(card.tasks[0].progress.length,4);
  const pipeline=taskPipeline(card.tasks[0],{attemptId:'r1',checks:[{tail:'failed'}]});
  assert.deepEqual(pipeline.map(p=>p.id),['intake','worker','l1','l2','merge']);
  assert.equal(pipeline[0].details.ownerRequest,'Exact\nrequest');assert.equal(pipeline[2].details.checks[0].tail,'failed');
});

test('taskPipeline fails closed when artifact attempt identity is missing or wrong',()=>{
  const explorer={projects:[{id:'darkfactory',lanes:{
    running:[{id:'42',channel:'darkfactory',title:'Ship',state:'claimed'}],
  }}]};
  const model=projectsOverview({snapshot:{boardExplorer:explorer},
    slots:[{taskId:'42',repoId:'darkfactory',phase:'working',attemptId:'r1'}]});
  const row=model.cards.find(project=>project.id==='darkfactory').tasks.find(task=>task.id==='42');
  assert.ok(row.slot);
  const unbound=taskPipeline(row,{taskId:'42',attemptId:null,checks:[{tail:'unbound'}]});
  assert.deepEqual(unbound[2].details.checks,[]);
  const wrong=taskPipeline(row,{taskId:'42',attemptId:'other-attempt',checks:[{tail:'wrong attempt'}]});
  assert.deepEqual(wrong[2].details.checks,[]);
});

test('mouse opens an active task and renders the fetched L1 tail without leaving the terminal',async()=>{
  const input=new PassThrough(),out=new PassThrough();let frame='';
  out.on('data',buf=>{frame=String(buf);});Object.assign(out,{isTTY:true,columns:100,rows:35});
  Object.assign(input,{isTTY:true,setRawMode:()=>{}});
  const calls=[];
  try {
    const artifact={taskId:'42',attemptId:'a',checks:[{status:'fail',tail:'fixture log message'}],
      scope_fence:{ok:false,reason:'outside scope'},reviews:[
        {role:'critic',verdict:'REWORK',findings:[{summary:'fix it'}],sessionId:'tc'},
        {role:'arbiter',verdict:'directed_rework',excerpt:'restrict change',sessionId:'ta'}]};
    await runMap({input,out,sample:async()=>({slots:[{taskId:'42',repoId:'darkfactory',attemptId:'a',phase:'working'}]}),
      readApi:async(port,path)=>{calls.push({port:String(port),path});return path==='/api/snapshot'?{}:artifact;}});
    assert.match(frame,/Projects Overview/);
    assert.ok(frame.includes('\x1b]8;;df://task/42\x07#42\x1b]8;;\x07'),'overview emits an exact OSC 8 task link');
    const click=label=>{const y=frame.split('\r\n').findIndex(line=>line.includes(label))+1;assert.ok(y>0,label);
      input.write(`\x1b[<0;4;${y}M\x1b[<0;4;${y}m`);};
    click('#42');await new Promise(r=>setImmediate(r));
    assert.ok(frame.includes('\x1b]8;;df://task/42\x07#42\x1b]8;;\x07'),'task detail emits an exact OSC 8 task link');
    click('L1 & Tamper');
    assert.match(frame,/fixture log message/);const expectedPort=String(process.env.DF_CONTROL_ROOM_PORT??44110);
    assert.deepEqual(calls,[{port:expectedPort,path:'/api/snapshot'},
      {port:expectedPort,path:'/api/attempt-artifacts/42'}]);
    input.write('+');await new Promise(r=>setImmediate(r));
    click('Scope Fence');assert.match(frame,/outside scope/);
    click('Arbiter');assert.match(frame,/restrict change/);
    input.write('-');await new Promise(r=>setImmediate(r));assert.match(frame,/L1 & Tamper/);
    click('Projects Overview');assert.match(frame,/Music Restoration/);
  }finally{input.write('q');input.destroy();out.destroy();}
});

test('OSC 8 task links are suppressed rather than broken by narrow width and never trust title text',async()=>{
  const input=new PassThrough(),out=new PassThrough();let frame='';
  out.on('data',buf=>{frame=String(buf);});Object.assign(out,{isTTY:true,columns:100,rows:24});
  Object.assign(input,{isTTY:true,setRawMode:()=>{}});
  const snapshot={boardExplorer:{projects:[{id:'darkfactory',lanes:{
    running:[{id:'1234567',channel:'darkfactory',state:'claimed',title:'#123 untrusted title text'}],
    ready:[],needsOwner:[],blocked:[],completed:[],
  }}]}};
  try {
    await runMap({input,out,sample:async()=>({slots:[]}),
      readApi:async(_port,path)=>path==='/api/snapshot'?snapshot:{}});
    const open='\x1b]8;;df://task/1234567\x07',close='\x1b]8;;\x07';
    assert.ok(frame.includes(`${open}#1234567${close}`),'full-width row emits the exact generated task link');
    assert.equal(frame.includes('\x1b]8;;df://task/123\x07#123\x1b]8;;\x07'),false,
      'untrusted title text must never become a task link');

    out.columns=12;
    out.emit('resize');
    await new Promise(r=>setImmediate(r));
    assert.equal(frame.includes('\x1b]8;;'),false,
      'a clipped partial #1234567 must not emit a broken OSC 8 sequence');
  }finally{input.write('q');input.destroy();out.destroy();}
});

test('v5: zoom level of detail and stage detail blocks expose precise gate evidence',()=>{
  assert.equal(map.lodForZoom(1),'level1_pipeline');
  assert.equal(map.lodForZoom(2),'level2_artifacts');
  assert.equal(map.lodForZoom(NaN),'level1_pipeline');

  const blocks=map.buildStageDetailBlocks({workerSession:'w',sha:'a'.repeat(40),
    checks:[{status:'fail',tail:'test failed'}],tamper:{ok:true},
    scope_fence:{ok:false,reason:'outside scope'},
    reviews:[{role:'critic',verdict:'REWORK',findings:[{summary:'fix it'}]},
      {role:'arbiter',verdict:'directed_rework',excerpt:'restrict change'}]});
  assert.deepEqual(blocks.map(block=>block.kind),
    ['worker','l1_local','tamper','scope_fence','l2_critic','arbiter']);
  const byKind=Object.fromEntries(blocks.map(block=>[block.kind,block]));
  assert.match(byKind.l1_local.summary,/fail/i);
  assert.match(byKind.tamper.summary,/pass/i);
  assert.match(byKind.scope_fence.summary,/fail/i);
  assert.match(byKind.l2_critic.summary,/REWORK/);
  assert.match(byKind.arbiter.summary,/directed_rework/);
  const criticDetails=JSON.stringify(byKind.l2_critic.details);
  assert.match(criticDetails,/fix it/);
  assert.doesNotMatch(criticDetails,/restrict change/);

  const missing=map.buildStageDetailBlocks({});
  assert.deepEqual(missing.map(block=>block.kind),
    ['worker','l1_local','tamper','scope_fence','l2_critic','arbiter']);
  assert.deepEqual(missing.map(block=>block.summary),Array(6).fill('unknown'));
});

test('v5: project board cards merge active trees and projects-only snapshots stay grouped',()=>{
  const boardTask={id:'42',channel:'optimization/generator',title:'mapped',state:'ready'};
  const tree={taskId:'42',repoId:'optimization',status:'running'};
  const explorer={projects:[{id:'optimization',lanes:{ready:[boardTask]}}]};
  const cards=map.buildProjectBoardCards(explorer,[tree]);
  const card=cards.find(project=>project.id==='optimization');
  assert.ok(card);
  assert.equal(card.id,'optimization');
  assert.equal(card.tasks.length,1);
  assert.equal(card.tasks[0].id,'42');
  assert.deepEqual(card.tasks[0].board,boardTask);
  assert.deepEqual(card.tasks[0].tree,tree);
  assert.equal(card.tasks[0].tree.status,'running');

  const overview=map.projectsOverview({snapshot:{boardExplorer:explorer,activeTrees:[tree]}});
  const overviewCard=overview.cards.find(project=>project.id==='optimization');
  assert.ok(overviewCard);
  assert.equal(overviewCard.tasks.length,1);
  assert.equal(overviewCard.tasks[0].id,'42');
  assert.equal(overviewCard.tasks[0].tree.status,'running');
});

test('project board cards keep foreign evidence off canonical rows and map channel-only trees',()=>{
  const boardTask={id:'42',channel:'optimization/generator',title:'mapped',state:'queued'};
  const explorer={projects:[{id:'optimization',lanes:{ready:[boardTask]}}]};
  const foreignTree={taskId:'42',repoId:'darkfactory',status:'running'};
  const foreignCards=map.buildProjectBoardCards(explorer,[foreignTree]);
  const foreignRow=foreignCards.find(project=>project.id==='optimization').tasks[0];
  assert.deepEqual(foreignRow.board,boardTask);
  assert.equal(foreignRow.tree,undefined);

  const channelTree={taskId:'42',channel:'optimization/generator',status:'running'};
  const channelCards=map.buildProjectBoardCards(explorer,[channelTree]);
  assert.deepEqual(channelCards.find(project=>project.id==='optimization').tasks[0].tree,channelTree);

  const ambiguousTree={taskId:'42',status:'running'};
  const knownTree={taskId:'42',repoId:'optimization',status:'running'};
  const preferred=map.buildProjectBoardCards(explorer,[ambiguousTree,knownTree]);
  assert.deepEqual(preferred.find(project=>project.id==='optimization').tasks[0].tree,knownTree);

  const treeOnly={taskId:'43',channel:'optimization/generator',status:'running'};
  const treeOnlyCards=map.buildProjectBoardCards({projects:[]},[treeOnly]);
  const treeOnlyCard=treeOnlyCards.find(project=>project.id==='optimization');
  assert.ok(treeOnlyCard);
  assert.equal(treeOnlyCard.tasks.length,1);
  assert.equal(treeOnlyCard.tasks[0].repoId,'optimization');
  assert.deepEqual(treeOnlyCard.tasks[0].tree,treeOnly);
});

test('projectsOverview keeps foreign slot and usage off canonical task and uses Board lane counters',()=>{
  const boardTask={id:'42',channel:'optimization/generator',title:'mapped',state:'queued'};
  const explorer={projects:[{id:'optimization',lanes:{ready:[boardTask]}}]};
  const usage={projects:[{id:'darkfactory',total:{tokens:5,usd:1},tasks:[{id:'42'}]}],total:{tokens:5,usd:1}};
  const model=map.projectsOverview({
    snapshot:{
      boardExplorer:explorer,
      slots:[{taskId:'42',repoId:'darkfactory',attemptId:'b1',phase:'working'}],
    },
    usage,
  });
  const optimization=model.cards.find(project=>project.id==='optimization');
  const darkfactory=model.cards.find(project=>project.id==='darkfactory');
  const row=optimization.tasks.find(task=>task.id==='42');
  assert.ok(row);
  assert.equal(row.repoId,'optimization');
  assert.equal(row.slot,undefined);
  assert.equal(row.usage,undefined);
  assert.equal(optimization.ready,1);
  assert.equal(darkfactory.live,1);
  assert.deepEqual(darkfactory.total,{tokens:5,usd:1});
});

test('monitor samples monthly FinOps totals and derives EUR/hour between polls', async t => {
  const stateHome = await mkdtemp(join(tmpdir(), 'df-finops-'));
  t.after(() => rm(stateHome, {recursive:true, force:true}));
  const sample = createMonitor({stateHome, stateDirs:[]});
  let now = 0;
  t.mock.method(Date, 'now', () => now);
  const cases = [
    // Shape returned by the Control Room FinOps provider.
    [{ok:true, totals:{spentMonthCostEur:12.5, estimatedMonthCostEur:12.5}, estimatedMonthCostEur:12.5}, 12.5, null],
    [{totals:{spentMonthCostEur:13.5}, estimatedMonthCostEur:99}, 13.5, 2],
    [{estimatedMonthCostEur:14, spentMonthCostEur:99}, 14, 1],
    [{spentMonthCostEur:15}, 15, 2],
    [{totals:{spentMonthCostEur:0}, estimatedMonthCostEur:99}, 0, null],
    [null, null, null],
  ];
  for (const [finops, spend, burn] of cases) {
    const {history} = await sample({finops});
    assert.equal(history.at(-1).cloudEur, spend);
    assert.equal(history.at(-1).cloudEurPerHour, burn);
    now += 30 * 60 * 1000;
  }
});

test('bounded dynamics history retains missing observations and samples token rates over elapsed time',()=>{
  let h=[]; for(let i=0;i<125;i++) h=appendSample(h,{at:i*60000,tokens:i*7,cloudEur:null});
  assert.equal(h.length,120);assert.equal(h.at(-1).tokensPerMinute,7);assert.equal(h.at(-1).cloudEur,null);
  assert.equal(appendSample(h,h.at(-1)).length,120);assert.equal(sparkline([null,0,4]),'·▁█');
});

test('monitor exposes provider task/project indexes and every fleet host without replacing local usage', async () => {
  const sample = createMonitor({ stateHome: null, stateDirs: [] });
  const taskUsage = { '42': { repoId: 'repo', attempts: 1, tokens: 5, usd: null } };
  const projectUsage = { repo: { all: { tasks: 1, tokens: 5, usd: null } } };
  const fleetTelemetry = { hosts: [{ host: 'build-a', memPct: 25 }, { host: 'build-b', memPct: 75 }],
    anomalies: [], summary: { hostCount: 2 } };
  const data = await sample({ telemetry: { taskUsage, projectUsage, attempts: [
    { taskId: '42', repoId: 'repo', tokens: { worker: { input: 5 } } }] }, fleetTelemetry });
  assert.deepEqual(data.taskUsage, taskUsage);
  assert.deepEqual(data.projectUsage, projectUsage);
  assert.deepEqual(data.fleetTelemetry, fleetTelemetry);
  assert.deepEqual(data.usage.total, { tokens: 5, usd: null });
});

test('monitor history is private, atomically replaced, bounded and reloadable across restarts', async t => {
  const dir = await mkdtemp(join(tmpdir(), 'df-history-'));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const historyPath = join(dir, 'history.json');
  const options = { stateHome: null, stateDirs: [], historyPath };
  await writeFile(historyPath, '{interrupted', { mode: 0o600 });
  const old = await stat(historyPath);
  let now = 1000;
  t.mock.method(Date, 'now', () => now);
  const first = await createMonitor(options)({ finops: { spentMonthCostEur: 2 } });
  assert.equal(first.history.length, 1);
  const saved = await stat(historyPath);
  assert.notEqual(saved.ino, old.ino);
  assert.equal(saved.mode & 0o777, 0o600);
  assert.deepEqual(JSON.parse(await readFile(historyPath, 'utf8')), first.history);
  const seed = Array.from({ length: 124 }, (_, at) => ({ ...first.history[0], at: at * 1000 }));
  await writeFile(historyPath, JSON.stringify(seed));
  now = 123000 + 3600000;
  const second = await createMonitor(options)({ finops: { spentMonthCostEur: 3 } });
  assert.equal(second.history.length, 120);
  assert.equal(second.history[0].at, 5000);
  assert.equal(second.history.at(-1).cloudEurPerHour, 1);
  assert.equal(second.history.at(-1).tokensPerMinute, null);
  assert.deepEqual(JSON.parse(await readFile(historyPath, 'utf8')), second.history);
});

test('monitor refuses a symlink history destination without modifying its target', async t => {
  const dir = await mkdtemp(join(tmpdir(), 'df-history-link-'));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const target = join(dir, 'unrelated'), historyPath = join(dir, 'history.json');
  await writeFile(target, 'private');
  await symlink(target, historyPath);
  await assert.rejects(createMonitor({ stateHome: null, stateDirs: [], historyPath })(),
    { code: 'unsafe_history_path' });
  assert.equal(await readFile(target, 'utf8'), 'private');
});

const repoRoot = fileURLToPath(new URL('../../', import.meta.url));
const deployScript = fileURLToPath(new URL('./deploy-herdr.mjs', import.meta.url));

async function appFixture(t, sources) {
  const repoRoot = await mkdtemp(join(tmpdir(), 'herdr-app-'));
  t.after(() => rm(repoRoot, { recursive: true, force: true }));
  const root = join(repoRoot, 'ops/herdr/app');
  for (const [name, value] of Object.entries(sources)) {
    const file = join(root, name);
    await mkdir(dirname(file), { recursive: true });
    await writeFile(file, value);
  }
  return { repoRoot, targetDir: join(repoRoot, 'output'), sha: 'abc1234' };
}

async function listTree(root, base = root) {
  const files = [], nonregular = [];
  for (const dirent of await readdir(root, { withFileTypes: true })) {
    const file = join(root, dirent.name);
    if (dirent.isDirectory()) {
      const nested = await listTree(file, base);
      files.push(...nested.files); nonregular.push(...nested.nonregular);
    } else if (dirent.isFile()) files.push(file.slice(base.length + 1));
    else nonregular.push(file.slice(base.length + 1));
  }
  return { files: files.sort(), nonregular: nonregular.sort() };
}

const appOptions = (fixture, vars, extra = {}) => ({
  repoRoot: fixture.repoRoot,
  targetDir: fixture.targetDir,
  sha: fixture.sha,
  vars,
  ...extra,
});
const sha256 = value => createHash('sha256').update(value).digest('hex');
const simpleApp = {
  'mods/a/main.js': 'export const host = "__DF_HOST__";\n',
  'mods/b/main.js': 'throw Error("must never execute");\n',
  'keys.json': '{"host":"__DF_HOST__"}',
};


test('declarative roles: Status publishes exact telemetry roles and clears stale values', async t => {
  workspace();
  const registry = {
    schemaVersion: 1,
    roles: [{
      id: 'tracker', label: 'Tracker', tabName: 'tracker', spaces: ['MO Tracker'],
      machine: 'cloud-worker', folder: '/srv/opt', prompt: 'unit text', hibernateAfterMin: 45,
    }],
  };
  const expected = structuredClone(registry);
  const payloads = [{ roles: registry }, {}, 'failure'];
  host.execImpl = async (cmd) => {
    if (!cmd.endsWith('/df-herdr-telemetry')) return { code: 1 };
    const payload = payloads.shift();
    if (payload === 'failure') throw Error('telemetry unavailable');
    return { code: 0, stdout: JSON.stringify(payload) };
  };
  const fetches = [];
  t.mock.method(globalThis, 'fetch', async (...args) => {
    fetches.push(args);
    throw Error('unexpected direct fetch with no expanded origin');
  });
  const status = new Status();

  await status.refresh();
  assert.deepEqual(host.shared.get('df.roles'), expected);
  await status.refresh();
  assert.equal(host.shared.get('df.roles'), null, 'a telemetry payload without roles must clear stale roles');
  await status.refresh();
  assert.equal(host.shared.get('df.roles'), null, 'failed telemetry must not resurrect stale roles');
  assert.deepEqual(fetches, []);
  assert.equal(host.execCalls.filter(([cmd]) => cmd.endsWith('/df-herdr-telemetry')).length, 3);
});

const roleSpaceFixture = () => ({
  space: { id: 'opt', name: 'MO Tracker', machine: 'cloud-worker', folder: '/srv/opt', active: true, tabs: [] },
  registry: {
    schemaVersion: 1,
    roles: [{
      id: 'tracker', label: 'Tracker', tabName: 'tracker', spaces: ['MO Tracker'],
      machine: 'cloud-worker', folder: '/srv/opt', prompt: 'unit text', hibernateAfterMin: 45,
    }],
  },
});
const expectedRoleLaunch = ['tab.new', {
  space: 'opt',
  name: 'tracker',
  folder: '/srv/opt',
  argv: ['agy', '--dangerously-skip-permissions', '-i', COMPACTION_GUARD + '\nunit text'],
}];

test('declarative roles: menu, sidebar selection and popup clean session launch through the UI', async () => {
  const [{ default: NewMenu }, { default: Spaces }] = await Promise.all([
    importWorkspaceMod('new-menu'),
    importWorkspaceMod('spaces'),
  ]);
  workspace();
  const { space, registry } = roleSpaceFixture();
  host.spaces = [space];
  host.shared.set('df.roles', registry);

  const menu = new NewMenu();
  await initWorkspaceView(menu);
  const sidebar = new Spaces();
  await initWorkspaceView(sidebar);
  const menuTree = menu.render();
  const sidebarTree = sidebar.render();
  const menuRole = byId(menuTree, 'role-tracker-new');
  const sideRole = byId(sidebarTree, 'space-role-opt-tracker');
  assert.ok(menuRole, 'NewMenu role row missing');
  assert.ok(sideRole, 'Spaces role row missing');
  assert.deepEqual(host.actions, [], 'rendering must not launch or select anything');

  const menuTasks = [];
  clickWithSpawn(menuRole, spawnCx(menuTasks));
  await Promise.all(menuTasks);
  assert.deepEqual(host.actions.filter(([action]) => action === 'tab.new'), [expectedRoleLaunch]);
  const created = space.tabs.find(tab => tab.name === 'tracker');
  assert.ok(created, 'test host did not materialize the fresh role tab');

  await activateRow(sideRole);
  assert.deepEqual(host.actions.filter(([action]) => action === 'tab.select'), [
    ['tab.select', { id: created.id }],
  ]);
  assert.equal(host.actions.filter(([action]) => action === 'tab.new').length, 1,
    'selecting an existing sidebar session must not spawn a duplicate');

  const beforePopup = host.actions.length;
  host.execCalls = [];
  host.execImpl = request => {
    assert.equal(request?.mod, 'spaces');
    assert.equal(request?.kind, 'popup');
    assert.deepEqual(request?.props, { roleMenu: { spaceId: 'opt', roleId: 'tracker' } });
    host.props = request.props;
    return { code: 0 };
  };
  const rightClick = sideRole.events['on_mouse_down:right'];
  assert.equal(typeof rightClick, 'function', 'role row must own a right-mouse handler');
  rightClick({}, { notify() {}, stop_propagation() {} });
  assert.equal(host.execCalls.length, 1, 'right click must open the Spaces popup through openOverlay');
  assert.equal(host.actions.length, beforePopup, 'opening the popup must not launch a session');

  const popup = new Spaces();
  await initWorkspaceView(popup);
  const popupTree = popup.render();
  assert.match(textOf(popupTree), /New clean session/);
  const clean = byId(popupTree, 'role-clean');
  assert.ok(clean, 'popup clean-session action missing');
  const cleanTasks = [];
  clickWithSpawn(clean, spawnCx(cleanTasks));
  await Promise.all(cleanTasks);
  assert.deepEqual(host.actions.filter(([action]) => action === 'tab.new'), [
    expectedRoleLaunch,
    expectedRoleLaunch,
  ]);
});

test('declarative roles: NewMenu shows installed inventory only, never unavailable program definitions', async () => {
  const { default: NewMenu } = await importWorkspaceMod('new-menu');
  workspace();
  const { space } = roleSpaceFixture();
  host.spaces = [space];
  host.knownAgents = async () => [
    { key: 'installed-fixture', name: 'Installed Fixture', run: ['installed-fixture'], installed: true, icon: 'mods/missing.svg' },
    { key: 'missing-fixture', name: 'Missing Fixture', run: ['missing-fixture'], installed: false, icon: 'mods/missing.svg' },
  ];
  const menu = new NewMenu();
  await initWorkspaceView(menu);
  const rendered = menu.render();
  assert.match(textOf(rendered), /Installed Fixture/);
  assert.doesNotMatch(textOf(rendered), /Missing Fixture|not installed/i);
});

test('declarative roles: stale or absent registry rows are inert and generic Terminal remains', async () => {
  const [{ default: NewMenu }, { default: Spaces }] = await Promise.all([
    importWorkspaceMod('new-menu'),
    importWorkspaceMod('spaces'),
  ]);

  workspace();
  const { space, registry } = roleSpaceFixture();
  host.spaces = [space];
  host.shared.set('df.roles', registry);
  const staleMenu = new NewMenu();
  await initWorkspaceView(staleMenu);
  const staleSidebar = new Spaces();
  await initWorkspaceView(staleSidebar);
  const staleMenuRow = byId(staleMenu.render(), 'role-tracker-new');
  const staleSidebarRow = byId(staleSidebar.render(), 'space-role-opt-tracker');
  assert.ok(staleMenuRow);
  assert.ok(staleSidebarRow);
  host.shared.delete('df.roles');
  await activateRow(staleMenuRow);
  await activateRow(staleSidebarRow);
  assert.equal(host.actions.some(([action]) => action === 'tab.new'), false,
    'a row rendered from a now-missing registry must not launch');

  workspace();
  host.spaces = [roleSpaceFixture().space];
  const menu = new NewMenu();
  await initWorkspaceView(menu);
  const sidebar = new Spaces();
  await initWorkspaceView(sidebar);
  const menuTree = menu.render();
  const sidebarTree = sidebar.render();
  assert.match(textOf(menuTree), /Terminal/);
  assert.equal(byId(menuTree, 'role-tracker-new'), undefined);
  assert.equal(byId(sidebarTree, 'space-role-opt-tracker'), undefined);
  assert.deepEqual(host.actions, []);
});

test('declarative roles: PDF clicks open the unique source Space in file-preview without SSH or shell exec', async () => {
  workspace();
  host.spaces = [
    { id: 'other', name: 'Other', machine: 'cloud-worker', folder: '/srv/other', tabs: [] },
    { id: 'opt', name: 'MO Tracker', machine: 'cloud-worker', folder: '/srv/opt', tabs: [] },
  ];
  const result = await links.handleLink({
    link: fileLink('/srv/opt/report.pdf'),
    source: { machine: 'cloud-worker', space: 'opt', cwd: '/srv/opt' },
  });
  assert.equal(result, 'handled');
  const created = host.actions.find(([action]) => action === 'tab.new');
  assert.ok(created, 'PDF click must create a file-preview tab');
  assert.equal(created[1].mod, 'file-preview');
  assert.equal(created[1].space, 'opt');
  assert.equal(created[1].props?.sourcePath, '/srv/opt/report.pdf');
  assert.equal(created[1].props?.machine, 'cloud-worker');
  assert.equal(host.execCalls.length, 0, 'PDF preview must not use ssh, scp or a shell helper');
});

test('file preview safe click routing: contradictory evidence, ambiguous panes and unknown hosts never open', async () => {
  const routingSpaces = () => [
    { id: 'other', name: 'Other', machine: 'cloud-worker', folder: '/srv/other', tabs: [{ id: 'tab-other', name: 'Other shell' }] },
    { id: 'opt', name: 'MO Tracker', machine: 'cloud-worker', folder: '/srv/opt', tabs: [{ id: 'tab-opt', name: 'Tracker shell' }] },
  ];

  workspace();
  host.spaces = routingSpaces();
  let result = await links.handleLink({
    link: fileLink('/srv/opt/report.pdf'),
    source: { machine: 'cloud-worker', space: 'opt', tab: 'tab-other', cwd: '/srv/opt' },
  });
  assert.equal(result, 'handled');
  assert.equal(host.actions.some(([action]) => action === 'tab.new'), false, 'contradictory space/tab evidence opened a preview');
  assert.equal(host.execCalls.length, 0);

  workspace();
  host.spaces = routingSpaces();
  host.panes = [
    { pane: 'pane-a', tab: 'tab-opt' },
    { pane: 'pane-a', tab: 'tab-other' },
  ];
  result = await links.handleLink({
    link: fileLink('/srv/opt/report.pdf'),
    source: { machine: 'cloud-worker', pane: 'pane-a', cwd: '/srv/opt' },
  });
  assert.equal(result, 'handled');
  assert.equal(host.actions.some(([action]) => action === 'tab.new'), false, 'ambiguous pane evidence opened a preview');
  assert.equal(host.execCalls.length, 0);

  for (const machine of ['constructor', 'foreign-host']) {
    workspace();
    host.spaces = [{ id: 'odd-space', name: 'Odd', machine, folder: '/srv/opt', tabs: [] }];
    result = await links.handleLink({
      link: fileLink('/srv/opt/report.pdf'),
      source: { machine, space: 'odd-space', cwd: '/srv/opt' },
    });
    assert.equal(result, 'handled');
    assert.equal(host.actions.some(([action]) => action === 'tab.new'), false, `${machine} opened a preview`);
    assert.equal(host.execCalls.length, 0);
  }
});

test('file preview safe click routing: explicit path-only link opens only the valid worker space', async () => {
  workspace();
  host.spaces = [
    { id: 'other', name: 'Other', machine: 'cloud-worker', folder: '/srv/other', tabs: [] },
    { id: 'opt', name: 'MO Tracker', machine: 'cloud-worker', folder: '/srv/opt', tabs: [] },
  ];
  const result = await links.handleLink({
    link: { kind: 'file', path: '/srv/opt/path-only.pdf' },
    source: { machine: 'cloud-worker', space: 'opt', cwd: '/srv/opt' },
  });
  assert.equal(result, 'handled');
  const created = host.actions.find(([action]) => action === 'tab.new');
  assert.ok(created, 'path-only PDF click must create a file-preview tab');
  assert.equal(created[1].space, 'opt');
  assert.equal(created[1].props?.sourcePath, '/srv/opt/path-only.pdf');
  assert.equal(created[1].props?.machine, 'cloud-worker');
  assert.equal(host.execCalls.length, 0);
});

test('Herdr app: snapshot is complete, parseable and free of network identity', async () => {
  const root = join(repoRoot, 'ops/herdr/app');
  const { files, nonregular } = await listTree(root);
  assert.deepEqual(nonregular, [], `non-regular snapshot entries: ${nonregular.join(', ')}`);
  assert.equal(files.length, 60, `snapshot file count; files: ${files.join(', ')}`);
  assert.ok(files.includes('mods/factory-map/workspace.js'), 'factory-map workspace.js missing');
  assert.ok(files.includes('programs.json'), 'programs.json missing');
  for (const name of [
    'programs.json',
    'mods/draft-guard/main.js',
    'mods/draft-guard/mod.json',
    'mods/draft-guard/parser.js',
    'mods/draft-guard/helper.py',
    'mods/file-preview/main.js',
    'mods/file-preview/mod.json',
    'mods/file-preview/render.py',
    'mods/df-menu/main.js',
    'mods/df-menu/mod.json',
    'mods/df-menu/quote.js',
    'mods/df-status/quote.js',
    'mods/df-status/df3-model.js',
    'mods/df-status/df3-view.js',
    'mods/factory-map/df3-model.js',
    'mods/factory-map/df3-view.js',
    'mods/new-menu/main.js',
    'mods/new-menu/mod.json',
    'mods/new-menu/roles.js',
    'mods/spaces/main.js',
    'mods/spaces/mod.json',
    'mods/spaces/roles.js',
  ]) assert.ok(files.includes(name), `${name} missing`);
  const mods = [...new Set(files.filter(name => name.startsWith('mods/')).map(name => name.split('/')[1]))].sort();
  assert.deepEqual(mods, ['df-menu', 'df-status', 'df-tabs', 'draft-guard', 'factory-map', 'file-preview', 'new-menu', 'quote-comment', 'remote-links', 'spaces', 'task-card']);
  assert.deepEqual(files.filter(name => name.startsWith('themes/')), [
    'themes/darkfactory-atlas.json', 'themes/darkfactory-obsidian.json',
  ]);
  assert.deepEqual(files.filter(name => name.startsWith('layouts/')), [
    'layouts/darkfactory-wide.json', 'layouts/darkfactory.json',
  ]);
  assert.ok(files.includes('keys.json'), 'keys.json missing');
  const programs = JSON.parse(await readFile(join(root, 'programs.json'), 'utf8'));
  for (const [key, run] of Object.entries({
    antigravity: ['agy', '--dangerously-skip-permissions'],
    devin: ['devin'],
    pi: ['pi'],
  })) {
    assert.ok(programs.programs?.[key], `programs.json missing ${key}`);
    assert.deepEqual(programs.programs[key].run, run, `programs.json ${key} run definition`);
  }
  for (const mod of mods) {
    assert.ok(files.includes(`mods/${mod}/mod.json`));
    assert.ok(files.includes(`mods/${mod}/${mod === 'remote-links' ? 'link' : 'main'}.js`));
  }

  const keymap = JSON.parse(await readFile(join(root, 'keys.json'), 'utf8'));
  assert.equal(keymap.terminal['alt-q'], 'df-status.quote');
  assert.equal(keymap.terminal['alt-c'], 'df-status.quote');
  assert.equal(Object.values(keymap.terminal).includes('mod.open:quote-comment'), false);
  for (const layoutName of ['layouts/darkfactory.json', 'layouts/darkfactory-wide.json']) {
    const layoutText = await readFile(join(root, layoutName), 'utf8');
    const layout = JSON.parse(layoutText);
    assert.equal(layout.terminal_menu, 'df-menu', layoutName);
    assert.equal(layoutText.includes('quote-comment'), false, layoutName);
  }

  const forbidden = [
    ['email', /[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]{2,}/i],
    ['encoded_email_username', /[a-z0-9._%+-]+_(?:gmail|outlook|hotmail|yahoo|icloud|protonmail)_(?:com|net|org|me)\b/i],
    ['tailscale_domain', /\b[a-z0-9.-]+\.ts\.net\b/i],
    ['private_ipv4', /\b(?:10(?:\.\d{1,3}){3}|192\.168(?:\.\d{1,3}){2}|172\.(?:1[6-9]|2\d|3[01])(?:\.\d{1,3}){2}|100\.(?:6[4-9]|[7-9]\d|1[01]\d|12[0-7])(?:\.\d{1,3}){2})\b/],
    ['tailscale_ipv6', /\bfd7a:115c:a1e0(?::[0-9a-f]{0,4}){0,4}\b/i],
    ['home_username_path', /\/(?:home|Users)\/[a-z0-9.][\w.-]*/i],
  ];
  const violations = [];
  for (const name of files) {
    const content = await readFile(join(root, name), 'utf8');
    if (name.endsWith('.json')) {
      try { JSON.parse(content); } catch { violations.push(`${name}:invalid_json`); }
    }
    if (/\.(?:js|mjs)$/.test(name)) {
      const syntax = spawnSync(process.execPath, ['--input-type=module', '--check', '-'], {
        input: content,
        encoding: 'utf8',
      });
      if (syntax.status !== 0) violations.push(`${name}:invalid_js`);
    }
    for (const [kind, pattern] of forbidden) if (pattern.test(content)) violations.push(`${name}:${kind}`);
  }
  assert.deepEqual(violations, [], violations.join(', '));
});


test('preview renderer: staged files carry cached rotate, 180dpi RGB inversion and ctrl-wheel behavior', async () => {
  const root = join(repoRoot, 'ops/herdr/app');
  const [renderPy, previewMain] = await Promise.all([
    readFile(join(root, 'mods/file-preview/render.py'), 'utf8'),
    readFile(join(root, 'mods/file-preview/main.js'), 'utf8'),
  ]);
  assert.match(renderPy, /"pdftoppm", "-png", "-r", "180"/);
  assert.match(renderPy, /ImageOps\.invert\(im\)/);
  assert.match(previewMain, /on_scroll_wheel\(handleWheel\)/);
  assert.match(previewMain, /e\?\.modifiers\?\.control/);
  assert.match(previewMain, /args\.push\(String\(this\.lastMtime\)\)/);

});

test('preview renderer: deploy installs 0700, restores mode for identical bytes and rejects invalid rendered Python', async t => {
  const fixture = await appFixture(t, {
    'mods/file-preview/render.py': 'print("preview renderer fixture")\n',
  });
  const source = join(fixture.repoRoot, 'ops/herdr/app/mods/file-preview/render.py');
  await chmod(source, 0o755);
  const plan = await deploy.planAppDeploy(appOptions(fixture, {}));
  assert.equal(plan.files.length, 1);
  await deploy.applyAppDeploy(plan, { apply: true });
  const target = join(fixture.targetDir, 'mods/file-preview/render.py');
  const rendered = await readFile(target);
  assert.equal((await stat(target)).mode & 0o777, 0o700);

  await chmod(target, 0o644);
  await deploy.applyAppDeploy(plan, { apply: true });
  assert.equal((await stat(target)).mode & 0o777, 0o700);
  assert.deepEqual(await readFile(target), rendered);

  const invalid = await appFixture(t, {
    'mods/file-preview/render.py': 'value = __DF_HOST__\n',
  });
  await assert.rejects(
    deploy.planAppDeploy(appOptions(invalid, { HOST: ')' })),
    error => /python|render\.py|rendered/i.test(error.message),
  );
});

test('preview renderer: Node-only planning permits literal bytes, never unchecked Python substitutions', async t => {
  const literal = 'print("literal")\n';
  const fixture = await appFixture(t, {
    'mods/file-preview/render.py': literal,
  });
  const source = join(fixture.repoRoot, 'ops/herdr/app/mods/file-preview/render.py');
  const emptyPath = await mkdtemp(join(tmpdir(), 'df-no-python-'));
  t.after(() => rm(emptyPath, { recursive: true, force: true }));
  const originalPath = process.env.PATH;
  process.env.PATH = emptyPath;
  try {
    const plan = await deploy.planAppDeploy(appOptions(fixture, {}));
    const entry = plan.files.find(file => file.name === 'mods/file-preview/render.py');
    assert.deepEqual(entry.content, Buffer.from(literal));
    assert.equal(entry.mode, 0o700);
    const dry = await deploy.applyAppDeploy(plan);
    assert.equal(dry.dryRun, true);
    await assert.rejects(lstat(fixture.targetDir), { code: 'ENOENT' }, 'literal dry-run wrote target');

    await writeFile(source, 'print("__DF_NAME__")\n');
    await assert.rejects(
      deploy.planAppDeploy(appOptions(fixture, { NAME: 'rendered' })),
      { message: 'python_validator_unavailable:mods/file-preview/render.py' },
    );
    await assert.rejects(lstat(fixture.targetDir), { code: 'ENOENT' }, 'unchecked substitution wrote target');

    await writeFile(source, Buffer.concat([Buffer.from('print("literal")\n'), Buffer.from([0])]));
    await assert.rejects(
      deploy.planAppDeploy(appOptions(fixture, {})),
      { message: 'rendered_python_invalid:mods/file-preview/render.py' },
    );
    await assert.rejects(lstat(fixture.targetDir), { code: 'ENOENT' }, 'NUL-bearing literal wrote target');
  } finally {
    if (originalPath === undefined) delete process.env.PATH;
    else process.env.PATH = originalPath;
  }
});

test('Herdr app: API renders nested files without execution and preserves backups idempotently', async t => {
  const fixture = await appFixture(t, simpleApp);
  const plan = await deploy.planAppDeploy(appOptions(fixture, { HOST: 'unit-host' }));
  assert.deepEqual(plan.files.map(file => file.name).sort(), [
    'keys.json', 'mods/a/main.js', 'mods/b/main.js',
  ]);
  const dry = await deploy.applyAppDeploy(plan);
  assert.equal(dry.dryRun, true);
  await assert.rejects(lstat(fixture.targetDir), { code: 'ENOENT' }, 'dry-run created target');

  const aTarget = join(fixture.targetDir, 'mods/a/main.js');
  await mkdir(dirname(aTarget), { recursive: true });
  await writeFile(aTarget, 'stale original\n');
  const applied = await deploy.applyAppDeploy(plan, { apply: true });
  assert.equal(applied.dryRun, false);
  const renderedA = 'export const host = "unit-host";\n';
  const renderedKeys = '{"host":"unit-host"}';
  assert.equal(await readFile(aTarget, 'utf8'), renderedA);
  assert.equal(await readFile(join(fixture.targetDir, 'mods/b/main.js'), 'utf8'), simpleApp['mods/b/main.js']);
  assert.equal(await readFile(join(fixture.targetDir, 'keys.json'), 'utf8'), renderedKeys);
  assert.equal(await readFile(`${aTarget}.bak`, 'utf8'), 'stale original\n');
  const manifestPath = join(fixture.targetDir, '.herdr-app-deploy.json');
  const manifest = JSON.parse(await readFile(manifestPath, 'utf8'));
  assert.equal(manifest.sha, fixture.sha);
  assert.deepEqual(Object.fromEntries(manifest.files.map(file => [file.name, file.sha256])), {
    'keys.json': sha256(renderedKeys),
    'mods/a/main.js': sha256(renderedA),
    'mods/b/main.js': sha256(simpleApp['mods/b/main.js']),
  });

  const receiptBefore = await stat(manifestPath);
  const again = await deploy.applyAppDeploy(plan, { apply: true });
  assert.deepEqual(Object.fromEntries(again.actions.map(action => [action.name, action.action])), {
    'keys.json': 'unchanged',
    'mods/a/main.js': 'unchanged',
    'mods/b/main.js': 'unchanged',
  });
  assert.equal(again.manifestUnchanged, true);
  assert.deepEqual(again.manifest, JSON.parse(await readFile(manifestPath, 'utf8')));
  assert.equal((await stat(manifestPath)).ino, receiptBefore.ino);

  const duplicated = [manifest.files[0], manifest.files[0], manifest.files[2]];
  await writeFile(manifestPath, `${JSON.stringify({ ...manifest, files: duplicated }, null, 2)}\n`);
  const repaired = await deploy.applyAppDeploy(plan, { apply: true });
  assert.equal(repaired.manifestUnchanged, undefined);
  assert.deepEqual(JSON.parse(await readFile(manifestPath, 'utf8')).files, manifest.files);

  await writeFile(aTarget, 'local drift\n');
  await deploy.applyAppDeploy(plan, { apply: true });
  assert.equal(await readFile(`${aTarget}.bak`, 'utf8'), 'stale original\n');
});

test('Herdr app: plan validation rejects unresolved placeholders and invalid rendered content', async t => {
  const cases = [
    ['.json', '{"host":"__DF_HOST__"}', {}, 'unresolved_placeholder:HOST:nested/b.json'],
    ['.json', '{"host":"__DF_HOST__"}', { HOST: '__DF_NEW__' }, 'unresolved_placeholder:NEW:nested/b.json'],
    ['.json', '{"n":__DF_EXPR__}', { EXPR: ')' }, 'nested/b.json'],
    ['.js', 'export const n = __DF_EXPR__;\n', { EXPR: ')' }, 'nested/b.js'],
    ['.mjs', 'export const n = __DF_EXPR__;\n', { EXPR: ')' }, 'nested/b.mjs'],
  ];
  for (const [extension, template, vars, expected] of cases) {
    const name = `nested/b${extension}`;
    const fixture = await appFixture(t, { 'a.txt': 'safe', [name]: template });
    const rejection = deploy.planAppDeploy(appOptions(fixture, vars));
    if (expected.includes(':')) await assert.rejects(rejection, { message: expected });
    else await assert.rejects(rejection, error => error.message.includes(expected));
    await assert.rejects(lstat(fixture.targetDir), { code: 'ENOENT' }, `target written for ${name}`);
  }

  const adjacent = await appFixture(t, { 'label.txt': '__DF_GROUP__HOST____DF_PORT__' });
  const adjacentPlan = await deploy.planAppDeploy(appOptions(adjacent, { GROUP__HOST: 'unit:', PORT: '123' }));
  assert.deepEqual(adjacentPlan.files.find(file => file.name === 'label.txt').content, Buffer.from('unit:123'));

  const invalidUtf8 = await appFixture(t, { 'nested/b.json': '{}' });
  const invalidJson = join(invalidUtf8.repoRoot, 'ops/herdr/app/nested/b.json');
  await writeFile(invalidJson, Buffer.from([0xff]));
  await assert.rejects(deploy.planAppDeploy(appOptions(invalidUtf8, {})),
    { message: 'rendered_json_invalid:nested/b.json' });
});

test('Herdr app: CLI dry-runs by default, applies with explicit flag and rejects conflicting modes', async t => {
  const fixture = await appFixture(t, simpleApp);
  await rename(join(fixture.repoRoot, 'ops/herdr/app'), join(fixture.repoRoot, 'custom'));
  const varsFile = join(fixture.repoRoot, 'vars.json');
  await writeFile(varsFile, JSON.stringify({ HOST: 'cli-host' }));
  const base = [
    '--repo-root', fixture.repoRoot,
    '--target-dir', fixture.targetDir,
    '--sha', fixture.sha,
    '--app-dir', 'custom',
    '--vars-file', varsFile,
  ];
  const run = extra => spawnSync(process.execPath, [deployScript, ...base, ...extra], { encoding: 'utf8' });
  for (const extra of [[], ['--dry-run']]) {
    const result = run(extra);
    assert.equal(result.status, 0, result.stderr);
    assert.match(`${result.stdout}\n${result.stderr}`, /dry-run|no files/i);
    await assert.rejects(lstat(fixture.targetDir), { code: 'ENOENT' }, 'dry-run wrote target');
  }
  const applied = run(['--apply']);
  assert.equal(applied.status, 0, applied.stderr);
  assert.equal(await readFile(join(fixture.targetDir, 'mods/a/main.js'), 'utf8'), 'export const host = "cli-host";\n');
  assert.notEqual(run(['--files', 'ops/herdr/app/keys.json']).status, 0, '--files accepted with --app-dir');
  assert.notEqual(run(['--dry-run', '--apply']).status, 0, 'conflicting write flags accepted');
});

test('Herdr app: source and target symlinks are rejected before any write', async t => {
  const sourceFixture = await appFixture(t, simpleApp);
  const outsideSource = join(sourceFixture.repoRoot, 'outside.js');
  await writeFile(outsideSource, 'export const outside = true;\n');
  await symlink(outsideSource, join(sourceFixture.repoRoot, 'ops/herdr/app/mods/a/evil.js'));
  await assert.rejects(
    deploy.planAppDeploy(appOptions(sourceFixture, { HOST: 'unit-host' })),
    error => /mods\/a\/evil\.js|symlink|escape/i.test(error.message),
  );

  const targetFixture = await appFixture(t, { 'a.txt': 'safe', ...simpleApp });
  await mkdir(targetFixture.targetDir, { recursive: true });
  const outsideTarget = join(targetFixture.repoRoot, 'outside-target');
  await mkdir(outsideTarget);
  await symlink(outsideTarget, join(targetFixture.targetDir, 'mods'));
  const plan = await deploy.planAppDeploy(appOptions(targetFixture, { HOST: 'unit-host' }));
  for (const options of [{ apply: false }, { apply: true }]) {
    await assert.rejects(deploy.applyAppDeploy(plan, options), error => /symlink|target/i.test(error.message));
  }
  assert.deepEqual(await readdir(outsideTarget), []);
  await assert.rejects(lstat(join(targetFixture.targetDir, 'a.txt')), { code: 'ENOENT' }, 'harmless early file written');

  const backupFixture = await appFixture(t, simpleApp);
  const targetFile = join(backupFixture.targetDir, 'mods/a/main.js');
  await mkdir(dirname(targetFile), { recursive: true });
  await writeFile(targetFile, 'stale original\n');
  const backupVictim = join(backupFixture.repoRoot, 'backup-victim');
  const manifestVictim = join(backupFixture.repoRoot, 'manifest-victim');
  await writeFile(backupVictim, 'backup victim\n');
  await writeFile(manifestVictim, 'manifest victim\n');
  const backupPlan = await deploy.planAppDeploy(appOptions(backupFixture, { HOST: 'unit-host' }));
  const backupLink = `${targetFile}.bak`;
  await symlink(backupVictim, backupLink);
  await assert.rejects(deploy.applyAppDeploy(backupPlan, { apply: true }), error => /symlink|backup/i.test(error.message));
  assert.equal(await readFile(backupVictim, 'utf8'), 'backup victim\n');
  assert.equal(await readFile(targetFile, 'utf8'), 'stale original\n');
  await assert.rejects(lstat(join(backupFixture.targetDir, 'keys.json')), { code: 'ENOENT' }, 'early file written despite backup symlink');
  await rm(backupLink);

  const manifestLink = join(backupFixture.targetDir, '.herdr-app-deploy.json');
  await symlink(manifestVictim, manifestLink);
  await assert.rejects(deploy.applyAppDeploy(backupPlan, { apply: true }), error => /symlink|manifest/i.test(error.message));
  assert.equal(await readFile(manifestVictim, 'utf8'), 'manifest victim\n');
  assert.equal(await readFile(targetFile, 'utf8'), 'stale original\n');
  await assert.rejects(lstat(join(backupFixture.targetDir, 'keys.json')), { code: 'ENOENT' }, 'early file written despite manifest symlink');
  await assert.rejects(lstat(join(backupFixture.targetDir, 'mods/b/main.js')), { code: 'ENOENT' }, 'later file written despite manifest symlink');
  await rm(manifestLink);
});

test('Herdr app: git provenance accepts clean requested files and rejects dirty or missing sources', async t => {
  const fixture = await appFixture(t, {
    'mods/a/main.js': 'export const host = "__DF_HOST__";\n',
    'keys.json': '{"host":"__DF_HOST__"}',
  });
  const git = args => {
    const result = spawnSync('git', args, { cwd: fixture.repoRoot, encoding: 'utf8' });
    assert.equal(result.status, 0, result.stderr);
    return result.stdout.trim();
  };
  git(['init', '-q']);
  git(['config', 'user.name', 'Herdr Test']);
  git(['config', 'user.email', 'herdr-test']);
  git(['add', 'ops/herdr/app/mods/a/main.js', 'ops/herdr/app/keys.json']);
  git(['commit', '-q', '-m', 'fixture']);
  const sha = git(['rev-parse', 'HEAD']);
  const options = appOptions(fixture, { HOST: 'git-host' }, { sha });
  await deploy.planAppDeploy(options);

  const source = join(fixture.repoRoot, 'ops/herdr/app/mods/a/main.js');
  const original = await readFile(source, 'utf8');
  await writeFile(source, 'export const host = "altered";\n');
  await assert.rejects(deploy.planAppDeploy(options), error => /git|mismatch|mods\/a\/main\.js/i.test(error.message));
  await writeFile(source, original);
  await rm(join(fixture.repoRoot, 'ops/herdr/app/keys.json'));
  await assert.rejects(deploy.planAppDeploy(options), error => /git|missing|keys\.json/i.test(error.message));
});

const bookQuestion = (overrides = {}) => ({
  ID: 'Q1', Task: 'T42', Project: 'darkfactory', Kind: 'decision', Status: 'open',
  Text: 'Decision <b> Choose <x> trace', SHA: 'a'.repeat(40),
  Options: [{ Text: 'Approve $(sample)', Recommended: true }, { Text: 'Defer' }],
  ...overrides,
});

function inbox(overrides = {}) {
  const view = liveMap(liveState({ Questions: [bookQuestion()], ...overrides }));
  host.shared.set('df.mapTab', 'needsYou');
  view.render();
  return view;
}

const answerCalls = () => host.execCalls.filter(([, args]) => args[1].includes('/api/answer'));
const readAfterAnswer = () => ({ code: 0, stdout: JSON.stringify({ At: 20, Tasks: {}, Questions: null, Writable: true }) });

test('Needs You: status opens the live Book inbox and renders untrusted text literally', () => {
  workspace();
  const status = new Status(); status.init();
  const view = liveMap(liveState({ Questions: [bookQuestion(), bookQuestion({ ID: 'Q2', Status: 'answered' })] }));
  view.snap = { ...darkfactorySnap(), needsYouCount: 20 };
  status.state = view.df3.state;
  const pill = byId(status.render(), 'df-needs-you-pill');
  assert.equal(textOf(pill), 'Needs you · 1');
  assert.equal(host.execCalls.length, 0);
  click(pill);
  const rendered = view.render();
  assert.equal(host.shared.get('df.mapTab'), null);
  assert.equal(view.tab, 'df3');
  assert.equal(view.df3.subtab, 'book');
  assert.ok(byId(rendered, 'df3-scroll-book'));
  assert.match(textOf(byId(rendered, 'question-card-Q1')), /Decision <b> Choose <x> trace/);
  assert.equal(byId(rendered, 'question-card-Q2'), undefined);
  assert.doesNotMatch(textOf(rendered), /Live darkfactory card/);
  assert.equal(host.execCalls.length, 0);
  for (const state of [liveState({ Questions: [] }), liveState({ Questions: null }), null]) {
    status.state = state;
    assert.equal(byId(status.render(), 'df-needs-you-pill'), undefined);
  }
  assert.match(textOf(status.render()), /dfc offline/);
});

test('Needs You: read-only Book exposes the options but cannot submit through a snapshot permission', async t => {
  workspace();
  const fetch = t.mock.method(globalThis, 'fetch', () => assert.fail('read-only must not post'));
  const view = inbox({ Writable: false });
  view.snap = { ownerWriteEnabled: true };
  const rendered = view.render();
  assert.match(textOf(rendered), /Approve \$\(sample\).*Defer/);
  assert.equal(byId(rendered, 'answer-Q1-0').events.on_click, undefined);
  assert.equal(await view.df3.answerQuestion(view.df3.state.openQuestions[0], 0), false);
  assert.equal(fetch.mock.callCount(), 0);
  assert.deepEqual(host.execCalls, []);
  assert.match(textOf(view.render()), /Ответ не отправлен/);
});

test('Needs You: one answer passes the SHA-bound payload as a separate argument and refreshes the inbox', async () => {
  workspace();
  const view = inbox();
  host.execImpl = (_cmd, args) => args[1].includes('/api/answer') ? { code: 0 } : readAfterAnswer();
  const button = byId(view.render(), 'answer-Q1-0');
  assert.deepEqual(host.execCalls, [], 'rendering has no side effects');
  await activateRow(button);
  assert.equal(answerCalls().length, 1);
  const [command, args, options] = answerCalls()[0];
  assert.equal(command, 'sh');
  assert.equal(options.on, 'cloud-worker');
  assert.deepEqual(args.slice(0, 1), ['-c']);
  assert.match(args[1], /serve\.env/);
  assert.match(args[1], /127\.0\.0\.1:7313\/api\/answer\?mode=live/);
  assert.doesNotMatch(args[1], /sample|answer-batch/);
  assert.deepEqual(JSON.parse(args[3]), {
    ID: 'Q1', SHA: bookQuestion().SHA, Choice: 0, Reason: 'Approve $(sample)',
  });
  assert.match(textOf(view.render()), /Ответ на Q1 записан в книгу.*Открытых вопросов нет/);
  assert.equal(byId(view.render(), 'question-card-Q1'), undefined);
  assert.deepEqual(host.notifications ?? [], []);
});

test('Needs You: stale handlers cannot submit after a read-only, failed or superseding refresh', async () => {
  for (const reason of ['read-only', 'offline', 'replaced', 'answered']) {
    workspace();
    const view = inbox();
    const captured = byId(view.render(), 'answer-Q1-0');
    assert.equal(typeof captured.events.on_click, 'function');
    if (reason === 'read-only') view.df3.state.writable = false;
    if (reason === 'offline') view.df3.error = 'unreachable';
    if (reason === 'replaced') view.df3.state = liveState({ Questions: [bookQuestion({ SHA: 'b'.repeat(40) })] });
    if (reason === 'answered') view.df3.state = liveState({ Questions: [] });
    await activateRow(captured);
    assert.deepEqual(host.execCalls, [], reason);
    assert.match(textOf(view.render()), /Ответ не отправлен/, reason);
  }
});

test('Needs You: duplicate clicks do not overlap and retry uses the same question, SHA and choice', async () => {
  workspace();
  const view = inbox();
  const pending = Promise.withResolvers();
  host.execImpl = () => pending.promise;
  const button = byId(view.render(), 'answer-Q1-1');
  const first = activateRow(button);
  await activateRow(button);
  assert.equal(answerCalls().length, 1);
  assert.equal(byId(view.render(), 'answer-Q1-1').events.on_click, undefined);
  pending.resolve({ code: 28, stderr: 'timeout' });
  await first;
  assert.match(textOf(view.render()), /Ответ отклонён.*timeout/);
  host.execImpl = (_cmd, args) => args[1].includes('/api/answer') ? { code: 0 } : readAfterAnswer();
  await activateRow(byId(view.render(), 'answer-Q1-1'));
  const calls = answerCalls();
  assert.equal(calls.length, 2);
  assert.equal(calls[0][1][3], calls[1][1][3]);
  assert.deepEqual(JSON.parse(calls[1][1][3]), { ID: 'Q1', SHA: bookQuestion().SHA, Choice: 1, Reason: 'Defer' });
  assert.match(textOf(view.render()), /Ответ на Q1 записан/);
});

test('Needs You: the 105th open question remains reachable and only its choice is submitted', async () => {
  workspace();
  const rows = Array.from({ length: 105 }, (_, index) => bookQuestion({
    ID: 'Q' + (index + 1), Task: 'T' + (index + 1), Text: 'Decision ' + (index + 1),
  }));
  const view = inbox({ Questions: rows });
  const rendered = view.render();
  assert.match(textOf(rendered), /Нужен владелец \(105\)/);
  assert.equal(nodes(rendered).filter(n => String(n.key).startsWith('question-card-')).length, 105);
  assert.match(textOf(byId(rendered, 'question-card-Q105')), /Decision 105/);
  host.execImpl = (_cmd, args) => args[1].includes('/api/answer') ? { code: 0 } : readAfterAnswer();
  await activateRow(byId(rendered, 'answer-Q105-1'));
  assert.equal(answerCalls().length, 1);
  assert.deepEqual(JSON.parse(answerCalls()[0][1][3]), {
    ID: 'Q105', SHA: rows[104].SHA, Choice: 1, Reason: 'Defer',
  });
});

test('Needs You: HTTP rejection and malformed question identities never masquerade as confirmation', async t => {
  workspace();
  const view = inbox();
  view.df3.webUrl = 'https://worker.example.test';
  view.df3.ownerKey = 'fixture';
  const fetch = t.mock.method(globalThis, 'fetch', async () => ({ ok: false, status: 403 }));
  await activateRow(byId(view.render(), 'answer-Q1-1'));
  assert.equal(fetch.mock.callCount(), 1);
  const [url, options] = fetch.mock.calls[0].arguments;
  assert.equal(url, 'https://worker.example.test/api/answer?mode=live');
  assert.equal(options.method, 'POST');
  assert.equal(JSON.parse(options.body).SHA, bookQuestion().SHA);
  assert.match(textOf(view.render()), /Ответ отклонён.*HTTP 403/);
  for (const malformed of [{ ID: 'invalid' }, { SHA: 'short' }]) {
    view.df3.state = liveState({ Questions: [bookQuestion(malformed)] });
    assert.equal(await view.df3.answerQuestion(view.df3.state.openQuestions[0], 0), false);
    assert.doesNotMatch(textOf(view.render()), /записан в книгу/);
  }
  assert.equal(fetch.mock.callCount(), 1);
  assert.deepEqual(host.execCalls, []);
});

test('Needs You: failed worker submission preserves the question and redacts raw diagnostics', async () => {
  workspace();
  const view = inbox();
  host.execImpl = () => ({ code: 1, stderr: 'password' + ' = synthetic value' });
  await activateRow(byId(view.render(), 'answer-Q1-0'));
  const rendered = textOf(view.render());
  assert.match(rendered, /Ответ отклонён.*\[REDACTED\]/);
  assert.doesNotMatch(rendered, /synthetic value/);
  assert.match(rendered, /Decision <b>/);
  assert.equal(view.df3.answeringId, null);
  assert.deepEqual(host.notifications ?? [], []);
});

test('Needs You: the Book shows questions before proofs, and queue navigation leaves the inbox', () => {
  workspace();
  const view = inbox({ Proofs: [{ ID: 'P1', Task: 'T43', SHA: 'c'.repeat(40) }] });
  const tree = view.render();
  assert.match(textOf(tree), /Нужен владелец.*Q1.*Доказательства в книге.*P1/);
  assert.equal(nodes(tree).filter(n => n.key === 'question-card-Q1').length, 1);
  host.shared.set('df.mapTab', 'queue');
  const queue = view.render();
  assert.equal(view.df3.subtab, 'queue');
  assert.equal(host.shared.get('df.mapTab'), null);
  assert.ok(byId(queue, 'df3-scroll-queue'));
  click(byId(queue, 'df3-open-q-pill'));
  assert.ok(byId(view.render(), 'question-card-Q1'));
});

test('hibernated Spaces role: zzz wakes the exact saved harness once, expired opens clean with notice', async () => {
  const { default: Spaces } = await importWorkspaceMod('spaces');
  for (const response of [ { status: 'resume', harness: 'agy', sessionId: 'abc-123', agySkipPermissions: true }, { status: 'resume', harness: 'codex', sessionId: 'abc-123' }, { status: 'expired' }, { status: 'resume', harness: 'agy', sessionId: '--unsafe' } ]) {
    workspace();
    const { space, registry } = roleSpaceFixture();
    space.id = 'cloud-worker/opt';
    host.spaces = [space]; host.shared.set('df.roles', registry);
    const entry = { spaceId: 'opt', roleId: 'tracker', tabId: 'old', address: 't7', ticket: '12345678-1234-4567-8901-1234567890ab' };
    const calls = [];
    host.execImpl = async (cmd, args, opts) => {
      if (cmd !== '__DF_WORKER_HOME__/.local/bin/df-hibernator') return { code: 1, stdout: '' };
      calls.push([args,opts.on]);
      return { code: 0, stdout: JSON.stringify(args[0] === 'list' ? [entry] : args[0] === 'claim' ? response : {}) };
    };
    const view = new Spaces(); await initWorkspaceView(view);
    const row = byId(view.render(), 'space-role-cloud-worker/opt-tracker');
    assert.match(textOf(row), /zzz/);
    assert.deepEqual(host.actions, []);
    await activateRow(row);
    assert.ok(calls.every(([,machine]) => machine === 'cloud-worker'));
    assert.ok(calls.some(([args]) => JSON.stringify(args) === JSON.stringify(['claim','opt','tracker',entry.ticket,space.folder])));
    const launches = host.actions.filter(([action]) => action === 'tab.new');
    if (response.sessionId === '--unsafe') { assert.equal(launches.length, 0); continue; }
    const argv = response.status === 'expired' ? expectedRoleLaunch[1].argv : response.harness === 'agy' ? ['agy','--resume','abc-123','--dangerously-skip-permissions'] : ['codex','resume','abc-123'];
    assert.deepEqual(launches, [['tab.new', { ...expectedRoleLaunch[1], space: space.id, argv }]]);
    if (response.status === 'expired') assert.match(JSON.stringify(host.notifications), /expired/i);
    await activateRow(row);
    assert.equal(host.actions.filter(([action]) => action === 'tab.new').length, 1);
  }
});

test('hibernated Spaces role regression: duplicate clicks share one claim and a newer tab vetoes a stale row', async () => {
  const { default: Spaces } = await importWorkspaceMod('spaces');
  const install = response => {
    workspace();
    const { space, registry } = roleSpaceFixture();
    space.id = 'cloud-worker/opt';
    host.spaces = [space]; host.shared.set('df.roles', registry);
    const entry = { spaceId: 'opt', roleId: 'tracker', tabId: 'old', address: 't7', ticket: '12345678-1234-4567-8901-1234567890ab' };
    const calls = [];
    host.execImpl = async (cmd, args, opts) => {
      if (cmd !== '__DF_WORKER_HOME__/.local/bin/df-hibernator') return { code: 1, stdout: '' };
      calls.push(args);
      return { code: 0, stdout: JSON.stringify(args[0] === 'list' ? [entry] : args[0] === 'claim' ? response : {}) };
    };
    return { space, entry, calls };
  };

  let fixture = install({ status: 'resume', harness: 'agy', sessionId: 'abc-123' });
  let view = new Spaces(); await initWorkspaceView(view);
  let row = byId(view.render(), 'space-role-cloud-worker/opt-tracker');
  assert.match(textOf(row), /zzz/);
  await Promise.all([activateRow(row), activateRow(row)]);
  assert.equal(fixture.calls.filter(args => args[0] === 'claim').length, 1, 'synchronous in-flight dedupe');
  assert.equal(host.actions.filter(([action]) => action === 'tab.new').length, 1);

  fixture = install({ status: 'resume', harness: 'agy', sessionId: 'abc-123' });
  view = new Spaces(); await initWorkspaceView(view);
  row = byId(view.render(), 'space-role-cloud-worker/opt-tracker');
  assert.match(textOf(row), /zzz/);
  fixture.space.tabs.push({ id: 'replacement', name: 'tracker', active: true });
  await activateRow(row);
  assert.equal(fixture.calls.filter(args => args[0] === 'claim').length, 0, 'stale receipt must not be claimed');
  assert.equal(host.actions.filter(([action]) => action === 'tab.new').length, 0);
  assert.deepEqual(host.actions.filter(([action]) => action === 'tab.select'), [['tab.select', { id: 'replacement' }]]);
});

test('hibernated Spaces role regression E: vanished receipt never silently fresh-launches, finished duplicate tab is ignored', async () => {
  const { default: Spaces } = await importWorkspaceMod('spaces');
  const install = () => {
    workspace();
    const { space, registry } = roleSpaceFixture();
    space.id = 'cloud-worker/opt';
    host.spaces = [space]; host.shared.set('df.roles', registry);
    const entry = { spaceId: 'opt', roleId: 'tracker', tabId: 'cloud-worker/old', address: 'cloud-worker/t7', ticket: '12345678-1234-4567-8901-1234567890ab' };
    host.execImpl = async (cmd, args) => cmd === '__DF_WORKER_HOME__/.local/bin/df-hibernator'
      ? { code: 0, stdout: JSON.stringify(args[0] === 'list' ? [entry] : { status: 'resume', harness: 'agy', sessionId: 'abc-123' }) }
      : { code: 1, stdout: '' };
    return { space, entry };
  };

  let fixture = install();
  let view = new Spaces(); await initWorkspaceView(view);
  let row = byId(view.render(), 'space-role-cloud-worker/opt-tracker');
  assert.match(textOf(row), /zzz/);
  view.hibernated.clear(); // refresh removal after render: captured receipt is stale
  await activateRow(row);
  assert.equal(host.actions.filter(([action]) => action === 'tab.new').length, 0);
  assert.match(JSON.stringify(host.notifications), /no longer current/i);

  fixture = install();
  fixture.space.tabs.push({ id: 'old-copy', name: 'tracker', status: 'finished', active: false });
  view = new Spaces(); await initWorkspaceView(view);
  row = byId(view.render(), 'space-role-cloud-worker/opt-tracker');
  assert.match(textOf(row), /zzz/, 'provably finished duplicate old tab must not be treated as a live replacement');
});

test('hibernated Spaces role regression E: worker readiness is rechecked before claim and after claim', async () => {
  const { default: Spaces } = await importWorkspaceMod('spaces');
  for (const when of ['before', 'after']) {
    workspace();
    const { space, registry } = roleSpaceFixture();
    space.id = 'cloud-worker/opt';
    host.spaces = [space]; host.shared.set('df.roles', registry);
    const entry = { spaceId: 'opt', roleId: 'tracker', tabId: 'old', address: 't7', ticket: '12345678-1234-4567-8901-1234567890ab' };
    const calls = [];
    host.execImpl = async (cmd, args) => {
      if (cmd !== '__DF_WORKER_HOME__/.local/bin/df-hibernator') return { code: 1, stdout: '' };
      calls.push(args);
      if (args[0] === 'claim' && when === 'after') host.machines = [{ name: 'cloud-worker', layout: 'rebuilding' }];
      return { code: 0, stdout: JSON.stringify(args[0] === 'list' ? [entry] : { status: 'resume', harness: 'agy', sessionId: 'abc-123' }) };
    };
    const view = new Spaces(); await initWorkspaceView(view);
    const row = byId(view.render(), 'space-role-cloud-worker/opt-tracker');
    assert.match(textOf(row), /zzz/);
    if (when === 'before') host.machines = [{ name: 'cloud-worker', layout: 'rebuilding' }];
    await activateRow(row);
    assert.equal(calls.filter(args => args[0] === 'claim').length, when === 'before' ? 0 : 1);
    assert.equal(host.actions.filter(([action]) => action === 'tab.new').length, 0);
    assert.equal(calls.filter(args => args[0] === 'ack').length, 0);
  }
});

test('hibernated Spaces role regression: AGY skip-permission posture is never elevated', async () => {
  const { default: Spaces } = await importWorkspaceMod('spaces');
  for (const response of [
    { status: 'resume', harness: 'agy', sessionId: 'abc-123', agySkipPermissions: false },
    { status: 'resume', harness: 'agy', sessionId: 'abc-123' },
  ]) {
    workspace();
    const { space, registry } = roleSpaceFixture();
    space.id = 'cloud-worker/opt';
    host.spaces = [space]; host.shared.set('df.roles', registry);
    const entry = { spaceId: 'opt', roleId: 'tracker', tabId: 'old', address: 't7', ticket: '12345678-1234-4567-8901-1234567890ab' };
    host.execImpl = async (cmd, args) => cmd === '__DF_WORKER_HOME__/.local/bin/df-hibernator'
      ? { code: 0, stdout: JSON.stringify(args[0] === 'list' ? [entry] : args[0] === 'claim' ? response : {}) }
      : { code: 1, stdout: '' };
    const view = new Spaces(); await initWorkspaceView(view);
    const row = byId(view.render(), 'space-role-cloud-worker/opt-tracker');
    assert.match(textOf(row), /zzz/);
    await activateRow(row);
    assert.deepEqual(host.actions.filter(([action]) => action === 'tab.new'), [['tab.new', {
      ...expectedRoleLaunch[1], space: space.id, argv: ['agy', '--resume', 'abc-123'],
    }]]);
  }
});

test('V16-TEL-02: Herdr Overview and Trends render FinOps provenance badges and API spend when present', () => {
  workspace();
  const view = new FactoryMap();
  view.init();
  view.tab = 'fleet';
  view.usageView = 'overview';
  view.snap = {
    finops: {
      ok: true,
      estimatedMonthCostEur: 3.4,
      provenance: {
        billing: { source: 'vm_uptime_estimate', verified_at: '2026-12-05T10:00:00Z' },
        vmSpend: { source: 'vm_uptime_estimate', verified_at: '2026-12-05T10:00:00Z' },
        apiSpend: { source: 'metered_api_log', verified_at: '2026-12-05T11:00:00Z' },
        credits: { source: 'manual_snapshot', verified_at: null },
      },
      totals: {
        spentTodayCostEur: 0.4,
        spentMonthCostEur: 3.4,
        projectedMonthCostEur: 12.0,
        vm_spend_eur: 3.4,
        api_spend_usd: 1.5,
        api_spend_eur: 1.38,
        provenance: { source: 'vm_uptime_estimate', verified_at: '2026-12-05T10:00:00Z' },
      },
      spendDynamics: {
        projectedMonthEur: 12.0,
        avgDailyEur: 0.4,
        series: [{ date: '2026-12-05', eur: 0.4 }],
        provenance: { source: 'vm_uptime_estimate', verified_at: '2026-12-05T10:00:00Z' },
      },
      computeVms: [
        { id: 'cloud-bb-worker', runningMinutesMonth: 120, costMonthEur: 3.4, costTodayEur: 0.4, source: 'metered' },
      ],
      cloudCredits: [
        {
          id: 'gcp_welcome',
          label: 'GCP Welcome Credit',
          totalEur: 270,
          remainingEur: 260,
          usedMonthEur: 0,
          source: 'static',
          provenanceSource: 'manual_snapshot',
          verifiedAt: '2026-11-24',
        },
        {
          id: 'gcp_ultra_monthly',
          label: 'Google AI Ultra Cloud Credit',
          monthlyEur: 35,
          remainingEur: 31.6,
          usedMonthEur: 3.4,
          source: 'estimated',
          provenanceSource: 'manual_snapshot',
          verifiedAt: null,
        },
      ],
      computeQuotas: [],
    },
  };

  const overview = view.renderFleetView(paletteForTest());
  const overviewText = textOf(overview);
  assert.match(overviewText, /VM est\./);
  assert.doesNotMatch(overviewText, /Snapshot (?:undated|\d{4}-\d{2}-\d{2})/);
  assert.equal(byId(overview, 'finops-credits-provenance'), undefined);
  assert.match(overviewText, /cloud-worker.*2\.0h.*€3\.40.*today €0\.40/);
  assert.match(overviewText, /AI Ultra.*€31\.60 \/ €35\.00/);
  assert.match(overviewText, /GCP Welcome.*€260\.00/);
  assert.match(overviewText, /API log/);
  assert.match(overviewText, /\$1\.50/);
  assert.match(overviewText, /€1\.38/);

  view.usageView = 'trends';
  view.trendProvider = 'cloud';
  const trendsText = textOf(view.renderFleetView(paletteForTest()));
  assert.match(trendsText, /VM est\./);
  assert.doesNotMatch(trendsText, /Snapshot (?:undated|\d{4}-\d{2}-\d{2})/);
  assert.match(trendsText, /\$1\.50/);

  // BigQuery Live with month_spend_eur only (no daily BQ spend): Month tile shows BQ Live while Today tile keeps VM est.
  view.snap.finops.provenance.billing = { source: 'bigquery_live', verified_at: '2026-12-05T11:30:00Z' };
  view.snap.finops.provenance.todaySpend = { source: 'vm_uptime_estimate', verified_at: '2026-12-05T10:00:00Z' };
  view.snap.finops.provenance.credits = { source: 'bigquery_live', verified_at: '2026-12-05T11:30:00Z' };
  view.snap.finops.totals.provenance = { source: 'bigquery_live', verified_at: '2026-12-05T11:30:00Z' };
  view.snap.finops.totals.todayProvenance = { source: 'vm_uptime_estimate', verified_at: '2026-12-05T10:00:00Z' };
  view.snap.finops.spendDynamics.provenance = { source: 'bigquery_live', verified_at: '2026-12-05T11:30:00Z' };
  view.snap.finops.cloudCredits[0].provenanceSource = 'bigquery_live';
  view.snap.finops.cloudCredits[0].verifiedAt = '2026-12-05T11:30:00Z';
  view.snap.finops.totals.api_spend_usd = 0;
  view.snap.finops.totals.api_spend_eur = 0;
  view.snap.finops.provenance.apiSpend = { source: 'metered_api_log', verified_at: null };

  view.usageView = 'overview';
  const bqOverviewTree = view.renderFleetView(paletteForTest());
  const bqOverview = textOf(bqOverviewTree);
  assert.match(bqOverview, /BQ Live/);
  assert.match(textOf(byId(bqOverviewTree, 'finops-credits-provenance')), /BQ Live/);
  assert.match(bqOverview, /GCP Welcome.*BQ Live.*€260\.00/);
  assert.doesNotMatch(bqOverview, /Metered API/);
  const todayTile = byId(bqOverviewTree, 'finops-spend-today');
  const monthTile = byId(bqOverviewTree, 'finops-spend-month');
  assert.ok(todayTile, 'finops-spend-today tile must have stable id');
  assert.ok(monthTile, 'finops-spend-month tile must have stable id');
  assert.match(textOf(todayTile), /VM est\./);
  assert.doesNotMatch(textOf(todayTile), /BQ Live/);
  assert.match(textOf(monthTile), /BQ Live/);
  assert.doesNotMatch(textOf(monthTile), /VM est\./);

  // When BigQuery also provides daily spend, Today tile upgrades to BQ Live too.
  view.snap.finops.provenance.todaySpend = { source: 'bigquery_live', verified_at: '2026-12-05T11:30:00Z' };
  view.snap.finops.totals.todayProvenance = { source: 'bigquery_live', verified_at: '2026-12-05T11:30:00Z' };
  const bothBqTree = view.renderFleetView(paletteForTest());
  assert.match(textOf(byId(bothBqTree, 'finops-spend-today')), /BQ Live/);
  assert.match(textOf(byId(bothBqTree, 'finops-spend-month')), /BQ Live/);

  view.usageView = 'trends';
  const bqTrends = textOf(view.renderFleetView(paletteForTest()));
  assert.match(bqTrends, /BQ Live/);
});

test('V16-TEL-02: Herdr Overview and Trends render compact null-safe Factory & Hilbert Scorecard', () => {
  workspace();
  const view = new FactoryMap();
  view.init();
  view.tab = 'fleet';
  const c = paletteForTest();

  // Null / partial scorecard degrades without crashing or NaN/undefined leakage.
  for (const sc of [null, {}, { factory: null, hilbert: null }, {
    factory: { '24h': { merged: 0, first_pass_pct: null, avg_rounds: null, median_duration_ms: null, tokens: null, cache_hit_pct: null, api_equivalent_usd: null, pocket_usd: null }, '7d': null },
    hilbert: null,
  }]) {
    view.snap = { finops: { computeVms: [], cloudCredits: [], computeQuotas: [] }, scorecard: sc };
    for (const mode of ['overview', 'trends']) {
      view.usageView = mode;
      view.trendProvider = 'cloud';
      const txt = textOf(view.renderFleetView(c));
      assert.doesNotMatch(txt, /\bNaN\b|\bundefined\b/);
    }
  }

  // Populated Factory + Hilbert Scorecard renders in both Overview and Trends.
  view.df3.scorecard = normalizeFactoryScorecard({
    summary_24h: { accepted_in_book: 3, intermediate_workers_done: 2, published: 1,
      first_pass_rate: 0.75, tokens_in: 400_000, tokens_out: 20_000, cost_micro: 1_850_000 },
    summary_7d: { accepted_in_book: 10, intermediate_workers_done: 5, published: 4,
      first_pass_rate: 0.8, tokens_in: 1_400_000, tokens_out: 100_000, cost_micro: 250_000 },
  });
  view.snap = {
    finops: { computeVms: [], cloudCredits: [], computeQuotas: [] },
    scorecard: {
      generated_at: '2026-12-05T12:00:00Z',
      factory: {
        '24h': {
          attempts: 4, merged: 3, first_pass_pct: 75, avg_rounds: 1.5,
          median_duration_ms: 95_000, tokens: 420_000, cache_hit_pct: 62,
          api_equivalent_usd: 1.85, pocket_usd: 0.25,
        },
        '7d': {
          attempts: 12, merged: 10, first_pass_pct: 80, avg_rounds: 1.3,
          median_duration_ms: 88_000, tokens: 1_500_000, cache_hit_pct: 68,
          api_equivalent_usd: 6.4, pocket_usd: 0.9,
        },
      },
      hilbert: {
        '24h': {
          turns: 14, tokens: 180_000, cache_hit_pct: 55, tool_calls: 9,
          api_equivalent_usd: 0.72, pocket_usd: 0.42,
        },
        '7d': {
          turns: 64, tokens: 890_000, cache_hit_pct: 61, tool_calls: 41,
          api_equivalent_usd: 3.1, pocket_usd: 1.95,
        },
      },
    },
  };

  for (const mode of ['overview', 'trends']) {
    view.usageView = mode;
    view.trendProvider = 'cloud';
    const tree = view.renderFleetView(c);
    const card = byId(tree, 'scorecard-card');
    assert.ok(card, `scorecard-card missing in ${mode}`);
    const txt = textOf(card);
    assert.match(txt, /Factory/);
    assert.match(txt, /3 accepted.*2 intermediate.*1 published/);
    assert.match(txt, /10 accepted.*5 intermediate.*4 published/);
    assert.match(txt, /420k tok/);
    assert.doesNotMatch(txt, /merged|6\.40/);
    assert.match(txt, /75%/);
    assert.match(txt, /\$1\.85/);
    assert.match(txt, /\$0\.25/);
    assert.match(txt, /Hilbert/);
    assert.match(txt, /14 turns/);
    assert.match(txt, /9 tools/);
    assert.match(txt, /\$0\.42/);
  }

  // Unmeasured Hilbert tool_calls (null) renders "— tools" rather than fabricating "0 tools".
  view.snap.scorecard.hilbert['24h'].tool_calls = null;
  view.usageView = 'overview';
  const nullToolsText = textOf(byId(view.renderFleetView(c), 'scorecard-card'));
  assert.match(nullToolsText, /— tools/);
  assert.doesNotMatch(nullToolsText, /\b0 tools\b/);
});

function paletteForTest() {
  return {
    bg: '#000000', surface: '#181818', raised: '#1f1f1f', hover: '#262626',
    line: '#313131', text: '#ffffff', soft: '#d4d4d8', dim: '#9b9b9b', faint: '#686868',
    accent: '#e9a23b', accentBg: '#2f271c', done: '#3f7f57', doneText: '#70a784', doneBg: '#3f7f572e',
    danger: '#db6b67', dangerBg: '#db6b6724', region: '#18181880', card: '#181818', dot: '#31313160',
  };
}
