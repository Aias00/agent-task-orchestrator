import assert from 'node:assert/strict';
import test from 'node:test';
import { readTopologyEvidence } from '../src/data/topology-evidence.ts';
import { buildTopology, memberPhase } from '../src/model/execution-topology.ts';
import { layoutTopology, nodeHeight } from '../src/model/topology-layout.ts';

const root = { task_id: 'parent', root_task_id: 'parent', task_source: 'example' };
const a = { task_id: 'a', child_key: 'alpha', run_id: 'r', generation: 2, product_id: 'p', status: 'passed' };
const b = { task_id: 'b', child_key: 'beta', status: 'pending' };
const overview = { ...root, children: [a, b], dependency_index: {
   a: { depended_by: [{ ...b, satisfied: true }] }, b: { depends_on: [{ ...a, satisfied: true }] },
} };
const card = { ...root, ...a, kind: 'child', raw_status: a.status, node: 'node-example' };

test('a visible board page enriches only the same authority, parent, member, run, generation and product', () => {
   const build = c => buildTopology(overview, root, [c, { ...card, task_id: 'hidden' }]);
   assert.equal(build(card).children[0].card, card);
   for (const mismatch of [{ task_source: 'elsewhere' }, { root_task_id: 'elsewhere' }, { task_id: 'elsewhere' },
      { run_id: 'old' }, { generation: 1 }, { product_id: 'old' }, { raw_status: 'running' }, { kind: 'final' }]) {
      const graph = build({ ...card, ...mismatch });
      assert.equal(graph.children[0].card, undefined);
      assert.equal(graph.children.length, 2);
   }
   assert.throws(() => buildTopology({ ...overview, task_source: 'elsewhere' }, root, []));
   assert.throws(() => buildTopology({ ...overview, children: [{ ...a, parent_task_id: 'elsewhere' }] }, root, []));
});

test('an index entry overrides stale inline edges and contradictory bindings leave a gap', () => {
   const withOldEdge = { ...a, depends_on: [{ ...b, satisfied: true }] };
   const graph = buildTopology({ ...overview, children: [withOldEdge,b] }, root, []);
   assert.deepEqual(graph.edges.filter(e => e.kind === 'dependency').map(e => [e.from,e.to]), [['a','b']]);
   for (const mismatch of [{ run_id: 'old' }, { generation: 1 }, { product_id: 'old' }, { task_source: 'elsewhere' }, { satisfied: false }]) {
      const index = { ...overview.dependency_index, b: { depends_on: [{ ...a, satisfied: true, ...mismatch }] } };
      const result = buildTopology({ ...overview, dependency_index: index }, root, []);
      assert.ok(result.children.every(n => n.incomplete));
      assert.ok(result.edges.every(e => e.kind === 'integration'));
   }
});

test('long routes cross intermediate ranks in reserved slots and cyclic input fails locally', () => {
   const graph = buildTopology(overview, root, [card]);
   const layout = layoutTopology(graph);
   const y = id => layout.positions.get(id).y;
   assert.ok(y('b') >= y('a') + nodeHeight);
   assert.ok(y('__integration_plan__') >= y('b') + nodeHeight);
   assert.match(layout.paths.find(p => p.edge.kind === 'integration' && p.edge.from === 'a').d, / L /);
   assert.throws(() => layoutTopology({ ...graph, edges: [...graph.edges, { from: 'b', to: 'a', kind: 'dependency' }] }));
});

test('checkpoint phases, empty product IDs and assigned material plans retain their separate meanings', () => {
   assert.equal(memberPhase({ ...a, display_phase: 'unknown' }), 'unknown');
   assert.equal(memberPhase({ ...a, product_id: undefined }), 'unknown');
   const queued = { ...a, run_id: undefined, product_id: undefined, status: 'pending' };
   const consumer = { ...card, ...queued, raw_status: 'pending', product_id: '', run_id: null, deliverables: ['report'],
      planned_handoffs: [
         { provider_child_key: 'beta', consumer_child_key: 'alpha', status: 'unassigned', deliverable: 'interface' },
         { provider_child_key: 'hidden', consumer_child_key: 'alpha', status: 'declared', deliverable: 'hidden' },
      ] };
   const plan = buildTopology({ ...overview, children: [queued,b], dependency_index: {} }, root, [consumer]);
   assert.equal(plan.children[0].card, consumer);
   assert.deepEqual(plan.plans.map(row => row.handoff), consumer.planned_handoffs.slice(0, 1));
   assert.equal(plan.edges.filter(edge => edge.kind === 'dependency').length, 0);
   const running = { ...queued, status: 'running', run_id: 'run' };
   const active = { ...consumer, ...running, raw_status: 'running', product_id: '', activity: 'quiet' };
   assert.equal(buildTopology({ ...overview, children: [running] }, root, [active]).children[0].card, active);
});

test('candidate run facts precede registration and current and historical verification rounds remain distinct', async () => {
   const consumer = { ...b, run_id: 'run-b', generation: 3, display_phase: 'verifying' };
   const upstream = { ...a, commit: 'revision-A' };
   const graph = buildTopology({ ...overview, children: [upstream, consumer], dependency_index: {
      b: { depends_on: [upstream] },
   } }, root, []);
   const status = { ...consumer, task_source: root.task_source, parent_task_id: root.task_id, role: 'child',
      execution_node_id: 'example-node', product: { product_id: 'candidate', run_id: consumer.run_id },
      execution: { run_id: consumer.run_id, elapsed_seconds: null }, stage: { stage_id: 'verify', turn: 3, elapsed_seconds: 42 } };
   const check = { task_id: 'b', check_id: 'attempt-3', generation: 3, run_id: consumer.run_id, product_id: 'candidate',
      attempt: 3, result: { event_id: 9, passed: true } };
   const prior = { ...check, check_id: 'attempt-2', attempt: 2 };
   status.host_check_progress = { current: { ...check, product_id: 'other' }, last_settled: prior };
   const pin = { ...a, node: a.child_key, commit: upstream.commit };
   const manifest = { ...consumer, manifest: { dependencies: [pin] } };
   const sections = { checks: check, manifest };
   const read = () => readTopologyEvidence({ readTaskData: async (_, path, { section }) =>
      structuredClone(path ? sections[section] : status) }, root, graph.children[1], graph, new AbortController().signal);
   const result = await read();
   assert.equal(result.candidate, 'candidate');
   assert.deepEqual([result.elapsed, result.stageDuration, result.node, result.turn], [42, true, 'example-node', 3]);
   assert.equal(result.check.check_id, 'attempt-3');
   assert.equal(result.priorCheck.check_id, 'attempt-2');
   assert.deepEqual(result.pins, ['a']);
   manifest.manifest.dependencies.push({ ...pin, commit: 'conflict' });
   assert.deepEqual((await read()).ambiguous, ['a']);
   manifest.manifest.dependencies.shift();
   assert.deepEqual((await read()).pins, []);
   sections.checks = { ...check, attempt: 4 };
   assert.equal((await read()).check.check_id, 'attempt-2');
   delete status.stage;
   sections.checks = { ...prior };
   assert.equal((await read()).previous, true);
   status.child_key = 'different-member';
   assert.equal(await read(), undefined);
});
