import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { evaluateCardActions } from '../src/model/board-model.ts';
import { deliveryReminderGuidance } from '../src/model/standalone-delivery.ts';
import { evaluateDiagnosticFact } from '../src/model/worker-evidence.ts';

const fixturePath = new URL('../../../testdata/parity/operation_parity.json', import.meta.url);
const suite = JSON.parse(await readFile(fixturePath, 'utf8'));

test('shared operation parity fixtures match Workbench card action decisions', () => {
   assert.ok(suite.card_action_cases.length > 0, 'card_action_cases must not be empty');
   for (const tc of suite.card_action_cases) {
      const answerableQuestions = (tc.facts.questions ?? [])
         .filter((q) => q.freshness === 'current' && q.can_answer && q.occurrence_id)
         .map((q) => ({ question_id: q.id, occurrence_id: q.occurrence_id }));
      const card = {
         root_task_id: tc.facts.root_task_id,
         task_id: tc.facts.task_id,
         run_id: tc.facts.run_id ?? null,
         generation: tc.facts.generation ?? null,
         kind: tc.facts.kind,
         title: tc.facts.title,
         raw_status: tc.facts.raw_status,
         raw_reason: tc.facts.raw_reason,
         display_phase: tc.expected.display_phase,
         reason: tc.expected.reason,
         allowed_actions: tc.expected.allowed_actions,
         needs_intervention: tc.expected.needs_intervention,
         can_resume_after_answer: tc.expected.can_resume_after_answer,
         assigned_to_me: answerableQuestions.length > 0 || tc.expected.needs_intervention,
         questions: answerableQuestions,
      };
      const got = evaluateCardActions(card, tc.target, tc.auth.board_actions_enabled);
      assert.deepEqual(got, tc.expected.ui_actions, `case ${tc.id} (${tc.description}) UI action mismatch`);
   }
});

test('shared operation parity fixtures match Workbench preflight diagnostic fact evaluation', () => {
   assert.ok(suite.preflight_fact_cases.length > 0, 'preflight_fact_cases must not be empty');
   for (const tc of suite.preflight_fact_cases) {
      const got = evaluateDiagnosticFact(tc.fact, {
         stale: !tc.snapshot_current,
         nowMs: Date.parse(tc.now),
      });
      assert.equal(got.stateKey, tc.expected.ui_state_key, `case ${tc.id}: stateKey mismatch`);
      assert.equal(got.nextStepKey, tc.expected.ui_next_step_key, `case ${tc.id}: nextStepKey mismatch`);
   }
});

test('shared operation parity fixtures match Workbench delivery reminder guidance', () => {
   assert.ok(suite.delivery_reminder_cases.length > 0, 'delivery_reminder_cases must not be empty');
   for (const tc of suite.delivery_reminder_cases) {
      if (tc.expected.count === 0) {
         assert.equal(tc.receipts.length, 0, `case ${tc.id}: empty receipts expected`);
         continue;
      }
      const receipt = tc.receipts[0];
      const got = deliveryReminderGuidance({
         state: tc.expected.state,
         guidance: tc.expected.guidance,
         last_verified: receipt.last_verified,
      });
      assert.equal(got.stateKey, tc.expected.ui_state_key, `case ${tc.id}: ui_state_key mismatch`);
      assert.equal(got.guidanceKey, tc.expected.ui_guidance_key, `case ${tc.id}: ui_guidance_key mismatch`);
      assert.equal(
         got.showLastVerified,
         Boolean(tc.expected.has_last_verified && tc.expected.state !== 'verified'),
         `case ${tc.id}: showLastVerified mismatch`,
      );
   }
});
