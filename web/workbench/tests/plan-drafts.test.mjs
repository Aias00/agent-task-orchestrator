import assert from 'node:assert/strict';
import test from 'node:test';
import { checkPlanConflict, checkSavedPlan, PlanConflict, projectPlans } from '../src/data/plan-drafts.ts';

const plan = { project_id: 'p', id: 'd', revision: 4, title: 'One', objective: 'Two',
   repo: 'a', node: 'x', spec: { x: 1, where: ['a', 'b'] } };
const current = { ...plan, revision: 5, spec: { where: ['a', 'b'], x: 1 } };

test('plan receipts bind revision, project, target and actual spec regardless of object ordering', () => {
   assert.equal(checkSavedPlan(plan, current), current);
   for (const delta of [{ revision: 4 }, { revision: 6 }, { id: 'other' }, { project_id: 'other' },
      { node: 'elsewhere' }, { repo: 'other' }, { spec: { where: ['b', 'a'], x: 1 } }, { published_issue: 'issue' }]) {
      assert.throws(() => checkSavedPlan(plan, { ...current, ...delta }), error => error.messageKey === 'wrongPlanRevision');
   }
   assert.throws(() => checkPlanConflict(plan, { current, changed_fields: ['title', 'source', 'unsupported'] }),
      e => e instanceof PlanConflict && e.current === current && e.fields.join() === 'title,source');
   for (const delta of [{ revision: 4 }, { id: 'other' }, { project_id: 'other' }]) {
      assert.doesNotThrow(() => checkPlanConflict(plan, { current: { ...current, ...delta } }));
   }
});

test('draft selection is private to the active project and unpublished revisions', () => {
   const page = { items: [{ ...current, project_id: 'elsewhere' }, { ...current, published_issue: 'issue-a' }, plan], has_more: true, next_cursor: 'next' };
   assert.deepEqual(projectPlans(page, 'p').items, [plan]);
   assert.throws(() => projectPlans(page, 'p', 'next'));
   assert.throws(() => projectPlans({ ...page, items: [{ ...current, revision: -1 }] }, 'p'));
});
