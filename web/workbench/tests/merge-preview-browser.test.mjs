import assert from 'node:assert/strict';
import test from 'node:test';
import { fixture, options, parent, task, taskPath } from './takeover-fixture.mjs';

import { left, right, pairReport, stopped } from './merge-preview-fixture.mjs';

test('task merge preview displays scoped conflict steps and clears stale paths', options, async t => {
   const f = await fixture(t);
   f.state.preview = ({ path, query, ok }) => {
      assert.equal(path, taskPath + '/evidence');
      assert.equal(query.child_task_id, task);
      const bound = { task_id: task, parent_task_id: parent };
      if (query.preview_mode === 'scope') return ok({ ...bound, members: { upstream: task },
         scope_comparisons: [{ left: 'upstream', right: 'peer', status: 'scope_unknown', read_scope_unknown: true, overlaps: [] }] });
      if (query.preview_cache === 'only') return ok({ ...bound,
         merge_preview: { ...stopped, status: 'unavailable', stale: true, cached: true } });
      return ok({ ...bound, merge_preview: query.preview_mode === 'pair' ? pairReport : stopped });
   };
   const page = await f.open('reader', { write: false });
   await page.getByRole('button', { name: 'Cross-device takeover' }).click();
   const title = page.locator('summary', { hasText: /^Merge preview$/ });
   await title.click();
   const panel = title.locator('..');
   await panel.getByRole('button', { name: 'Declared paths' }).click();
   await panel.getByText(/Write scope unknown/).waitFor();
   await panel.getByRole('button', { name: 'Preview ordered dependencies' }).click();
   await panel.getByText('Not previewed', { exact: true }).waitFor();
   // The conflicting file also belongs to the set changed by both sides.
   for (const label of ['Conflicts (1)', 'Changed on both sides (1)']) {
      const group = panel.getByText(label, { exact: true }).locator('..');
      await group.getByText(JSON.stringify('src/new\nline'), { exact: true }).waitFor();
   }
   await panel.getByText('Path evidence incomplete', { exact: true }).waitFor();
   await panel.getByRole('button', { name: 'Check saved preview' }).first().click();
   await panel.getByText(/Stale or unverifiable snapshot/).waitFor();
   assert.equal(await panel.getByText(/src\/new/).count(), 0);
   await panel.getByLabel('First member ID or commit').fill(left);
   await panel.getByLabel('Second member ID or commit').fill(right);
   await panel.getByRole('button', { name: 'Compare two commits' }).click();
   await panel.getByText('This result covers only this pair.').waitFor();
   assert.equal(await panel.getByText('Not previewed').count(), 0);
   assert.deepEqual(f.errors, []);
   assert.deepEqual(f.calls.filter(c => c.method !== 'GET'), []);
});
