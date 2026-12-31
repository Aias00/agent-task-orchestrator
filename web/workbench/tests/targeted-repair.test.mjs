import assert from 'node:assert/strict';
import test from 'node:test';
import { createHTTPData } from '../src/data/board-data.ts';
import { makeRepairRequest, matchesRepair, repairSources } from '../src/data/targeted-repair.ts';
import { parentEvidence } from '../src/model/parent-delivery.ts';
import { rejectedParent } from './parent-delivery-fixture.mjs';

const root = { task_id: 'parent', root_task_id: 'parent' };
function fixture() {
   const overview = { task_id: root.task_id, source: 'parent_checkpoint',
      children: ['alpha', 'beta', 'join'].map(key => ({ task_id: key, child_key: key, generation: 1 })),
      dependency_index: { alpha: {}, beta: {}, join: { depends_on: [{ task_id: 'alpha', child_key: 'alpha', status: 'passed', satisfied: true }] } } };
   const { facts, link, preview, status } = rejectedParent(overview);
   const read = () => parentEvidence(overview, status, root);
   const ctx = read(), [failure] = repairSources(ctx);
   const make = () => makeRepairRequest(ctx, 'alpha', failure, facts);
   const request = { ...make(), reason: 'Recheck empty pages', impact_sha256: preview.impact_sha256 };
   const proposal = { request_id: 'create', actor: 'author', preview, request };
   return { ctx, proposal, request, preview, overview, read, facts, make, link, failure };
}

test('repair fences come from the current native member and verified final evidence', () => {
   const { make, facts, failure, ctx } = fixture();
   assert.deepEqual(make(), { target: facts.target, expected_graph_revision: 2, expected_epoch: 3, generation: 1,
      product_id: 'product-alpha', run_id: 'run-alpha', final: failure });
   for (const changed of [{ epoch: 2 }, { stopped: true }, { product_id: 'old' }, { generation: 2 },
      { run_id: 'older' }, { child_key: 'other' }, { graph_revision: -1 }, { state: 'running' },
      { target: { task_id: 'other', child_task_id: 'alpha' } }]) {
      assert.throws(() => makeRepairRequest(ctx, 'alpha', failure, { ...facts, ...changed }), e => e.messageKey === 'repairOutdated');
   }
   for (const change of [
      o => o.final_repair.run_id = 'old',
      o => o.final_repair.generation++,
      o => o.final_repair.failures[0].receipt_id = 'wrong',
      o => o.requirement_coverage[0].final_evidence.source = 'human_acceptance',
      o => o.final_acceptance.handoff.checks[0].status = 'passed',
   ]) {
      const { overview, read } = fixture();
      change(overview);
      assert.deepEqual(repairSources(read()), []);
   }
});

test('only a complete current cut of the graph can be confirmed', () => {
   const { ctx, proposal } = fixture();
   assert.equal(matchesRepair(ctx, proposal), true);
   for (const change of [
      ({ ctx }) => ctx.members.delete('beta'),
      ({ ctx }) => ctx.overview.stop_requested = true,
      ({ ctx }) => ctx.overview.control_epoch++,
      ({ ctx }) => ctx.final.handoff.inputs.stored_revision++,
      ({ ctx }) => ctx.final.handoff.inputs.covered_revision = null,
      ({ ctx }) => ctx.members.get('join').handoff.manifest_sha256 = 'changed',
      ({ request }) => request.target.child_task_id = 'join',
      ({ request }) => request.final.receipt_id = 'wrong',
      ({ request }) => request.final.finding_id = 'mixed',
      ({ request }) => request.impact_sha256 = 'b'.repeat(64),
      ({ request, preview }) => request.impact_sha256 = preview.impact_sha256 = 'short',
      ({ proposal }) => proposal.cancelled = true,
      ({ proposal }) => proposal.receipt = {},
      ({ preview }) => preview.blocked = [{ child: 'alpha', state: 'running' }],
      ({ preview }) => preview.graph_revision++,
      ({ preview }) => preview.invalidated[1] = 'alpha',
      ({ preview }) => preview.affected[1] = null,
      ({ preview }) => preview.affected[1].run_id = 'other',
      ({ preview }) => preview.affected.pop(),
      ({ preview }) => preview.withdrawn[0].generation++,
      ({ preview }) => preview.withdrawn[0] = null,
      ({ preview }) => preview.retained[0].commit = 'changed',
      ({ preview }) => preview.retained[0].product_id = 'new',
      ({ preview }) => preview.retained[0].run_id = 'new',
      ({ preview }) => preview.retained.push(preview.retained[0]),
      ({ preview }) => preview.retained.pop(),
      ({ preview }) => {
         preview.affected.splice(1, 1);
         preview.invalidated.splice(1, 1);
         preview.retained.push(preview.withdrawn.pop());
      },
   ]) {
      const x = fixture();
      change(x);
      assert.equal(matchesRepair(x.ctx, x.proposal), false, String(change));
   }
});

test('single and panel review references require one current decision', () => {
   for (const key of ['review_id', 'group_id']) {
      const { overview, read, facts, proposal } = fixture();
      const repair = overview.final_repair;
      Object.assign(repair, { kind: 'review_changes_requested', review_evidence_state: 'current', [key]: 17 });
      const ctx = read();
      const [source] = repairSources(ctx);
      assert.deepEqual(source, { final_run_id: 'run-final', final_generation: 2, [key]: '17' });
      const failure = { ...source, finding_id: 'empty_pages' };
      proposal.request.final = makeRepairRequest(ctx, 'alpha', failure, facts).final;
      assert.equal(matchesRepair(ctx, proposal), true);
      assert.throws(() => makeRepairRequest(ctx, 'alpha', { ...failure, finding_id: 'invalid\nline' }, facts));
      repair.review_evidence_state = 'unknown';
      assert.equal(matchesRepair(read(), proposal), false);
      Object.assign(repair, { review_evidence_state: 'current', review_id: 17, group_id: 17 });
      assert.deepEqual(repairSources(read()), []);
   }
});

test('board repair requests reject remote, run-specific and unauthorized targets before transport', async () => {
   const { link } = fixture(), signal = new AbortController().signal;
   let calls = 0;
   const caps = { task_sources: ['local', 'remote'], can_answer: false, can_propose_repair: true, can_confirm_repair: false };
   const data = createHTTPData('/api/', async url => {
      calls++;
      assert.equal(url, '/api/board/capabilities');
      return Response.json({ ok: true, schema_version: 1, data: caps });
   });
   await assert.rejects(data.readRepair(root, link.issue_id, signal));
   await data.readCapabilities(signal);
   const request = { action: 'apply_repair', expected_revision: 4, reason: 'Verify again', impact_sha256: 'a'.repeat(64) };
   await assert.rejects(data.writeRepair(root, link.issue_id, request, 'confirm', signal));
   for (const changed of [{ task_source: 'remote' }, { run_id: 'run' }, { root_task_id: 'other' }]) {
      await assert.rejects(data.readRepair({ ...root, ...changed }, link.issue_id, signal));
      await assert.rejects(data.readRepairFacts({ ...root, ...changed }, link.issue_id, 'alpha', signal));
   }
   caps.can_propose_repair = false;
   await data.readCapabilities(signal);
   await assert.rejects(data.writeRepair(root, link.issue_id, { ...request, action: 'cancel_repair' }, 'cancel', signal));
   assert.equal(calls, 2);
});
