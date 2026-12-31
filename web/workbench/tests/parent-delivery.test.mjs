import assert from 'node:assert/strict';
import test from 'node:test';
import { parentEvidence } from '../src/model/parent-delivery.ts';
import { completedParent } from './parent-delivery-fixture.mjs';

const root = { task_id: 'parent', root_task_id: 'parent' };
function fixture() {
   const o = { task_id: 'parent', source: 'parent_checkpoint',
      children: [{ task_id: 'child', child_key: 'bench', generation: 0 }] };
   const s = completedParent(o, [['budget', 'command'], ['integrated', 'command'], ['sign-off', 'manual']]);
   return { o, s, rows: o.requirement_coverage, a: s.acceptance_detail, f: o.final_acceptance.handoff,
      member: o.children[0], read: () => parentEvidence(o, s, root) };
}

test('acceptance matches distinct receipts from the same host event plus a human decision', () => {
   const { read, a, rows } = fixture();
   rows.reverse();
   assert.equal(read().evidenceComplete, true);
   assert.deepEqual(read().requirements.map(r => r.id), ['budget', 'integrated', 'sign-off']);
   a.review_configured = true;
   assert.equal(read().evidenceComplete, false);
   a.review = { state: 'approve' };
   assert.equal(read().evidenceComplete, true);
});

test('partial, stale, duplicate and cross-bound evidence cannot confirm the frozen list', () => {
   for (const mutate of [
      ({ a }) => delete a.requirements,
      ({ rows }) => rows.pop(),
      ({ rows }) => rows[1] = rows[0],
      ({ a }) => a.requirements[1] = a.requirements[0],
      ({ a }) => a.requirements[1].kind = 'manual',
      ({ a }) => a.requirements[1].final.version.generation--,
      ({ a }) => a.requirements[1].final.event_id++,
      ({ a }) => a.requirements[1].final.task_id = 'other',
      ({ a }) => a.requirements[1].final.version.tree = 'other',
      ({ rows }) => rows[2].final_evidence.source = 'host_check',
      ({ rows }) => rows[2].final_evidence.run_id = 'other',
      ({ rows, f }) => rows[0].final_evidence.receipt_id = f.checks[0].receipt_id = f.checks[1].receipt_id,
      ({ f }) => f.checks[1].attempt = 0,
      ({ f }) => f.checks[1].product_id = 'other',
      ({ f }) => f.checks[1].product_input_sha256 = 'other',
      ({ f }) => delete f.checks[1].material_state,
      ({ f }) => f.pins[0].generation++,
      ({ f }) => f.pins.push(f.pins[0]),
      ({ f }) => f.inputs.pending = true,
      ({ member }) => member.handoff.registration.input_revision++,
      ({ member }) => delete member.handoff.registration,
      ({ member }) => member.handoff.registration.input_sha256 = 'other',
      ({ member }) => member.handoff.pin_state = 'unknown',
      ({ member, f }) => member.handoff.registration.receipt_id = f.registration.receipt_id,
      ({ member, f }) => member.handoff.pins = [{ ...f.pins[0], task_id: 'old-provider' }],
      ({ a }) => a.final.child_key = 'other',
      ({ o }) => o.children.push(o.final_acceptance),
      ({ o, s }) => { delete o.control_epoch; delete s.control_epoch; },
      ({ o, s }) => o.stop_requested = s.stop_requested = true,
   ]) {
      const ctx = fixture();
      mutate(ctx);
      assert.equal(ctx.read().evidenceComplete, false, String(mutate));
   }
});

test('an inconsistent member check cannot be hidden by passing final checks', () => {
   const { member, f, read } = fixture();
   const check = { ...f.checks[0], criterion_id: 'sample', receipt_id: 'proof-sample', product_id: member.product_id };
   member.handoff.checks = [check];
   assert.equal(read().evidenceComplete, true);
   for (const change of [{ material_state: 'changed' }, { input_revision: 1 }, { product_input_sha256: 'old' },
      { product_id: 'previous' }, { status: 'failed' }]) {
      member.handoff.checks = [{ ...check, ...change }];
      assert.equal(read().evidenceComplete, false, JSON.stringify(change));
   }
});

test('matching task IDs across different sources cannot be combined', () => {
   const { o, s, member } = fixture();
   const target = { ...root, task_source: 'local' };
   o.task_source = 'local';
   s.task_source = 'cluster';
   assert.throws(() => parentEvidence(o, s, target), /checkpoint changed/);
   s.task_source = 'local';
   member.task_source = 'cluster';
   assert.throws(() => parentEvidence(o, s, target), /authority/);
   member.task_source = 'local';
   assert.equal(parentEvidence(o, s, target).evidenceComplete, true);
});

test('a missing proof stays visible as a gap, old contributions are retired and hidden members are excluded', () => {
   const { rows, read } = fixture();
   rows.splice(1, 1);
   rows[0].contributions = [
      { task_id: 'child', child_key: 'bench', criterion_id: 'count', status: 'passed', run_id: 'old', generation: 0, receipt_id: 'old' },
      { task_id: 'secret', child_key: 'hidden', criterion_id: 'hidden', status: 'passed' },
   ];
   const { requirements } = read();
   assert.equal(requirements[1].id, 'integrated');
   assert.equal(requirements[1].final_evidence, undefined);
   assert.deepEqual(requirements[0].contributions, [{ task_id: 'child', child_key: 'bench', criterion_id: 'count', status: 'pending' }]);
});

test('only the current failed host receipt can attach a repair suggestion', () => {
   const { o, s, rows, f, read } = fixture();
   o.status = s.status = o.final_acceptance.status = 'blocked';
   delete o.final_acceptance.product_id;
   delete s.acceptance_detail;
   f.checks[0].status = rows[0].status = rows[0].final_evidence.status = 'failed';
   o.final_repair = { kind: 'checks_failed', final: { task_id: 'member-final', status: 'blocked' },
      generation: 2, run_id: 'run-final', failures: [
         { criterion_id: 'budget', receipt_id: 'old' },
         { criterion_id: 'budget', receipt_id: 'proof-budget' },
         { criterion_id: 'integrated', receipt_id: 'proof-integrated' },
      ] };
   assert.deepEqual(read().repair.failures.map(row => row.receipt_id), ['proof-budget']);
   o.final_repair.failures.splice(1, 1);
   assert.equal(read().repair, undefined);
   o.final_repair.kind = 'verification_environment';
   assert.equal(read().repair.kind, 'verification_environment');
   o.final_repair.generation--;
   assert.equal(read().repair, undefined);
   s.control_epoch++;
   assert.throws(read, /checkpoint changed/);
});
