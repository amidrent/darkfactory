import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdtemp, readFile, readdir, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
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
