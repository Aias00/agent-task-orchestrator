import assert from 'node:assert/strict';
import test from 'node:test';
import { comparePlans } from '../src/model/plan-preview.ts';

const preview = {
   valid: true, repo: 'export', backend: 'local', max_parallel: 2, base_commit: 'a', spec_sha256: '1',
   preflight: { target: { node_id: 'builder', snapshot_current: true } },
   dependency_graph: {
      nodes: ['repro', 'fix', 'bench', 'docs'].map((child_key, i) => ({
         child_key, spec_sha256: String(i), depends_on: [[], ['repro'], ['fix'], []][i], deliverables: [],
      })),
      handoffs: [
         { provider_child_key: 'fix', consumer_child_key: 'bench', deliverable: 'patch', relation: 'direct' },
         { provider_child_key: 'repro', consumer_child_key: 'bench', deliverable: 'sample', relation: 'ancestor' },
      ],
   },
   evidence_plan: [
      { criterion_id: 'pages', status: 'child_mapped', contributions: [{ child_key: 'bench', criterion_id: 'count' }] },
      { criterion_id: 'contract', status: 'final_only', contributions: [] },
   ],
};

test('plan comparison groups normalized member, handoff and final criterion changes by stable key', () => {
   const next = structuredClone(preview);
   next.dependency_graph.nodes[1].spec_sha256 = 'new';
   next.dependency_graph.nodes[3].child_key = 'guide';
   next.dependency_graph.handoffs[1].deliverable = 'sample-v2';
   next.evidence_plan[0].contributions[0].criterion_id = 'measure';
   next.evidence_plan[1].criterion_id = 'release';
   next.max_parallel++;
   next.spec_sha256 = '2';
   assert.deepEqual(comparePlans(preview, next), {
      members: { added: ['guide'], removed: ['docs'], changed: ['fix', 'bench'] },
      criteria: { added: ['release'], removed: ['contract'], changed: ['pages'] },
      baseline: false, parallel: true, spec: true,
   });
});

test('only the affected criterion ID is exposed when a final command changes', () => {
   const before = { ...preview, acceptance: [{ id: 'pages', checks: [['node', 'first.js']] }] };
   const after = { ...preview, acceptance: [{ id: 'pages', checks: [['node', 'second.js']] }] };
   const diff = comparePlans(before, after);
   assert.deepEqual(diff.criteria.changed, ['pages']);
   assert.doesNotMatch(JSON.stringify(diff), /first|second/);
   assert.deepEqual(comparePlans(preview, after).criteria.changed, []);
});

test('comparison ignores observation and order changes, and never crosses preview targets', () => {
   const next = structuredClone(preview);
   next.dependency_graph.nodes.reverse();
   next.dependency_graph.handoffs.reverse();
   next.evidence_plan.reverse();
   next.preflight.target.snapshot_current = false;
   const empty = { added: [], removed: [], changed: [] };
   assert.deepEqual(comparePlans(preview, next), { members: empty, criteria: empty, baseline: false, parallel: false, spec: false });
   for (const diff of [{ repo: 'other' }, { backend: 'cluster' }, { preflight: {} },
      { preflight: { target: { ...preview.preflight.target, repository: 'another-repository' } } },
      { valid: false }, { dependency_graph: undefined }]) {
      assert.equal(comparePlans(preview, { ...next, ...diff }), undefined);
   }
   assert.equal(comparePlans(undefined, preview), undefined);
});
