import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdir, mkdtemp, readFile, readdir, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { retiredToolNames } from './tool-inventory.mjs';
import { recordSnapshots } from './tool-radar-store.mjs';

async function fixture(t) {
  const home = await mkdtemp(join(tmpdir(), 'df-radar-store-'));
  t.after(() => rm(home, { recursive: true, force: true }));
  return { home, dir: join(home, 'radars') };
}

function snapshot(upgraded = false) {
  const observedAt = upgraded ? '2026-12-12T04:04:05.000Z' : '2026-12-12T03:04:05.000Z';
  const agy = { tool: 'agy', installed: upgraded ? '1.1.0' : '1.0.0', latest: '1.1.0', unavailable: [],
    probes: { help: { flags: { [upgraded ? '--new' : '--old']: null } } } };
  return { schema: 'df.tool-snapshot.v1', language: 'en', observedAt, tools: { agy } };
}

function legacySnapshot(upgraded = false) {
  const snap = snapshot(upgraded);
  for (const tool of retiredToolNames) snap.tools[tool] = { ...snap.tools.agy, tool };
  return snap;
}

test('legacy snapshots and proposals migrate even without a fresh delta; preview never writes', async t => {
  const { dir } = await fixture(t);
  await mkdir(dir);
  const state = join(dir, 'tool-snapshots.json');
  const actions = join(dir, 'action-proposals.json');
  const legacy = { ...legacySnapshot(true), cursor: 'a'.repeat(64) };
  const kept = [{ id: 'reviewed', tool: 'agy', status: 'dismissed' }, { id: 'other', source: 'other', tool: 'external' },
    { id: 'accepted', tool: retiredToolNames[0], source: 'DF-TOOL-RADAR-01', status: 'accepted' }];
  const retired = retiredToolNames.map(tool => ({ id: tool, source: 'DF-TOOL-RADAR-01', kind: 'tool_capability', tool, status: 'proposed' }));
  const proposals = { version: 2, items: [...kept, ...retired] };
  await writeFile(state, JSON.stringify(legacy));
  await writeFile(actions, JSON.stringify(proposals));
  const preview = await recordSnapshots(dir, [snapshot(true)]);
  assert.deepEqual(preview, { deltas: [], proposals: [] });
  assert.deepEqual(JSON.parse(await readFile(state)), legacy);
  assert.deepEqual(JSON.parse(await readFile(actions)), proposals);
  assert.deepEqual(await recordSnapshots(dir, [snapshot(true)], { dryRun: false }), preview);
  assert.deepEqual(JSON.parse(await readFile(state)), { ...snapshot(true), cursor: legacy.cursor });
  assert.deepEqual(JSON.parse(await readFile(actions)), { ...proposals, items: kept });
  assert.deepEqual((await readdir(dir)).sort(), ['action-proposals.json', 'tool-snapshots.json']);
});

test('pending legacy snapshots replay active changes once without publishing retired tools', async t => {
  const { dir } = await fixture(t);
  await mkdir(dir);
  const state = join(dir, 'tool-snapshots.json');
  const log = join(dir, 'tool-deltas.jsonl');
  const history = retiredToolNames.map((tool, i) => JSON.stringify({ tool, id: String(i).repeat(64) }) + '\n').join('');
  await writeFile(log, history);
  await writeFile(state, JSON.stringify({ ...legacySnapshot(), pending: [legacySnapshot(true)] }));
  const apply = () => recordSnapshots(dir, [snapshot(true)], { dryRun: false });
  const { deltas, proposals } = await apply();
  assert.deepEqual(deltas.map(row => [row.tool, row.previous, row.current]), [['agy', '1.0.0', '1.1.0']]);
  assert.deepEqual(proposals.map(row => row.tool), ['agy']);
  assert.deepEqual(JSON.parse(await readFile(state)), { ...snapshot(true), cursor: deltas[0].id });
  assert.deepEqual((await apply()).deltas, []);
  assert.equal(await readFile(log, 'utf8'), history + JSON.stringify(deltas[0]) + '\n');
});

test('corrupt or unknown radar proposals block migration before either file is replaced', async t => {
  const { dir } = await fixture(t);
  await mkdir(dir);
  const state = join(dir, 'tool-snapshots.json');
  const actions = join(dir, 'action-proposals.json');
  const legacy = JSON.stringify(legacySnapshot(true));
  await writeFile(state, legacy);
  for (const raw of ['{', '[{"tool":"__proto__"}]', '[{"source":"DF-TOOL-RADAR-01","tool":"unknown"}]']) {
    await writeFile(actions, raw);
    await assert.rejects(recordSnapshots(dir, [snapshot(true)], { dryRun: false }), /tool_radar_invalid_state/);
    assert.equal(await readFile(state, 'utf8'), legacy);
    assert.equal(await readFile(actions, 'utf8'), raw);
  }
});

test('migration rejects unknown and prototype keys, damaged active rows and corrupt state without overwriting it', async t => {
  const { dir } = await fixture(t);
  await mkdir(dir);
  const state = join(dir, 'tool-snapshots.json');
  const invalid = [];
  for (const tool of ['unknown', '__proto__']) {
    const snap = legacySnapshot();
    snap.tools = { ...snap.tools, [tool]: { ...snap.tools.agy, tool } };
    invalid.push(snap, { ...legacySnapshot(), pending: [snap] });
  }
  const damaged = legacySnapshot();
  damaged.tools.agy.installed = 'broken';
  invalid.push(damaged);
  for (const raw of ['{', 'null', ...invalid.map(row => JSON.stringify(row))]) {
    await writeFile(state, raw);
    await assert.rejects(recordSnapshots(dir, [snapshot()], { dryRun: false }), /tool_radar_invalid_state/);
    assert.equal(await readFile(state, 'utf8'), raw);
  }
  assert.deepEqual(await readdir(dir), ['tool-snapshots.json']);
});

test('incoming snapshots cannot introduce retired tools, even alongside a valid observation', async t => {
  const { dir, home } = await fixture(t);
  for (const tool of retiredToolNames) {
    const snap = snapshot();
    snap.tools[tool] = { ...snap.tools.agy, tool };
    await assert.rejects(recordSnapshots(dir, [snapshot(), snap], { dryRun: false }), /tool_radar_invalid_state/);
    assert.ok(Object.hasOwn(snap.tools, tool));
  }
  assert.deepEqual(await readdir(home), []);
});

test('a crash between journal and proposals preserves the exact interrupted update through a later rollback', async t => {
  const f = await fixture(t);
  const before = snapshot();
  await recordSnapshots(f.dir, [before], { dryRun: false });
  const path = file => join(f.dir, file);
  const checkpoint = JSON.parse(await readFile(path('tool-snapshots.json')));
  const after = snapshot(true);
  const { deltas } = await recordSnapshots(f.dir, [after]);
  assert.equal(deltas.length, 1);
  // Simulate a power loss mid-append, before publishing to the digest.
  // The next scan already sees the old tool again.
  await writeFile(path('tool-snapshots.json'), JSON.stringify({ ...checkpoint, pending: [after] }));
  const partial = [await readFile(path('tool-deltas.jsonl'), 'utf8'), ...deltas.map(x => JSON.stringify(x) + '\n')].join('').slice(0, -120);
  await writeFile(path('tool-deltas.jsonl'), partial);
  const rollback = { ...before, observedAt: '2026-12-12T05:04:05.000Z' };
  const preview = await recordSnapshots(f.dir, [rollback]);
  assert.deepEqual(preview.deltas.slice(0, 1), deltas);
  assert.equal(await readFile(path('tool-deltas.jsonl'), 'utf8'), partial);
  await writeFile(path('tool-deltas.jsonl'), partial + 'mismatched');
  await assert.rejects(recordSnapshots(f.dir, [rollback], { dryRun: false }), /invalid_state/);
  assert.equal(await readFile(path('tool-deltas.jsonl'), 'utf8'), partial + 'mismatched');
  await writeFile(path('tool-deltas.jsonl'), partial);
  const recovered = await recordSnapshots(f.dir, [rollback], { dryRun: false });
  assert.deepEqual(recovered, preview);
  assert.equal(recovered.deltas.length, 2);
  const proposals = JSON.parse(await readFile(path('action-proposals.json')));
  const history = (await readFile(path('tool-deltas.jsonl'), 'utf8')).trim().split('\n').map(x => JSON.parse(x));
  assert.equal(history.length, 3);
  assert.deepEqual(proposals.map(row => row.id), history.map(row => 'tool-' + row.id));
  assert.equal(new Set(history.map(row => row.id)).size, history.length);
  assert.equal(JSON.parse(await readFile(path('tool-snapshots.json'))).pending, undefined);
  assert.deepEqual((await recordSnapshots(f.dir, [rollback], { dryRun: false })).deltas, []);
});

test('closed snapshot schema refuses extra data before it reaches any on-disk state', async t => {
  const f = await fixture(t);
  const snap = snapshot();
  for (const injected of [{ ...snap, auth: 'private' },
    { ...snap, tools: { ...snap.tools, agy: { ...snap.tools.agy, diagnostics: 'private' } } }]) {
    await assert.rejects(recordSnapshots(f.dir, [injected], { dryRun: false }), /invalid_state/);
  }
  assert.deepEqual(await readdir(f.home), []);
});
