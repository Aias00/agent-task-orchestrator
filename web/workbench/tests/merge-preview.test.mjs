import assert from 'node:assert/strict';
import test from 'node:test';
import { createHTTPData } from '../src/data/board-data.ts';
import { readMergePreview } from '../src/data/merge-preview.ts';

import { pair, pairReport as report, cleanPair, ordered, stopped, orderedClean, reserved } from './merge-preview-fixture.mjs';

const card = { task_id: 'member', root_task_id: 'workflow' };
function read(preview, args = pair, extra = {}) {
   const data = createHTTPData('/workbench/api/v1/', async (url, init) => {
      const path = new URL(url, 'https://ato.invalid');
      assert.equal(path.pathname, '/workbench/api/v1/tasks/workflow/evidence');
      assert.deepEqual(Object.fromEntries(path.searchParams), { section: 'merge_preview', ...args, child_task_id: 'member' });
      assert.equal(init.cache, 'no-store');
      assert.equal(init.method, 'GET');
      return Response.json({ schema_version: 1, ok: true, data: {
         task_id: 'member', parent_task_id: 'workflow', merge_preview: preview, ...extra,
      } });
   });
   return readMergePreview(data, card, args, new AbortController().signal);
}

test('pair reports preserve path boundaries and invalidate on rebinding', async () => {
   assert.deepEqual((await read(report)).merge_preview, report);
   await assert.rejects(read(report, { ...pair, left: 'third' }));
   await assert.rejects(read(report, pair, { parent_task_id: 'another' }));
   await assert.rejects(read({ ...report, status: 'clean' }));
   await assert.rejects(read({ ...report, steps: [] }));
   await assert.rejects(read(report, { ...pair, preview_cache: 'only' }));
   for (const stale of [false, true]) {
      const cached = await read({ stale, cached: true, status: 'unavailable' }, { ...pair, preview_cache: 'only' });
      assert.equal(cached.merge_preview.stale, stale);
      assert.equal(cached.merge_preview.steps, undefined);
   }
});

test('ordered reports retain skipped steps and stop at first conflict', async () => {
   assert.deepEqual((await read(stopped, ordered)).merge_preview, stopped);
   await assert.rejects(read({ ...stopped, candidates: [...stopped.candidates].reverse() }, ordered));
   const scope = await read(undefined, { preview_mode: 'scope' }, { members: { first: 'a' }, scope_comparisons: [{ status: 'scope_unknown' }] });
   assert.equal(scope.scope_comparisons[0].status, 'scope_unknown');
});

for (const cached of [false, true]) {
   const arg = args => cached ? { ...args, preview_cache: 'only' } : args;
   const readWith = (result, args) => read({ ...result, cached }, arg(args));
   const reject = (report, args) => assert.rejects(readWith(report, args));
   test(`pair ${cached ? 'cached' : 'fresh'} rejects contradictory evidence`, async () => {
      const step = cleanPair.steps[0];
      assert.equal((await readWith(cleanPair, pair)).merge_preview.status, 'clean');
      const invalid = [
         { status: 'conflict' }, { complete: undefined }, { paths_complete: undefined },
         { previewed_at: '' }, { auto_mergeable_files: ['extra'] }, { paths_complete: false },
         { steps: [{ ...step, status: 'conflict', conflict_files: ['private'] }] },
         { steps: [{ ...step, left_oid: step.right_oid }] },
         { steps: [{ ...step, base_oid: step.right_oid }] },
         { steps: [{ ...step, paths_complete: false }] },
         { steps: [{ ...step, shared_files: ['private'] }] },
         { candidates: [{ ...cleanPair.candidates[0], source: 'product' }, cleanPair.candidates[1]] },
      ];
      for (const change of invalid) await reject({ ...cleanPair, ...change }, pair);
      await reject({ ...report, status: 'auto_mergeable' }, pair);
      assert.equal((await readWith(report, pair)).merge_preview.status, 'conflict');
   });
   test(`ordered ${cached ? 'cached' : 'fresh'} checks ancestry and the first stop`, async () => {
      const [first, second] = orderedClean.steps;
      assert.equal((await readWith(orderedClean, ordered)).merge_preview.status, 'clean');
      await reject({ ...orderedClean, candidates: [], steps: [] }, ordered);
      await reject({ ...orderedClean, steps: [first] }, ordered);
      await reject({ ...orderedClean, steps: [second, first] }, ordered);
      await reject({ ...orderedClean, steps: [first, { ...reserved, status: 'not_previewed' }] }, ordered);
      await reject({ ...stopped, complete: true, steps: [stopped.steps[0], { ...second, left_oid: first.left_oid }] }, ordered);
      await reject({ ...stopped, status: 'clean', complete: true }, ordered);
      const result = await readWith(stopped, ordered);
      assert.equal(result.merge_preview.status, 'conflict');
      assert.equal(result.merge_preview.paths_complete, false);
      assert.equal(result.merge_preview.steps.at(-1).status, 'not_previewed');
   });
}
