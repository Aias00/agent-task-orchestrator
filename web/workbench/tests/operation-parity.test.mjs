import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { evaluateCardActions } from '../src/board-model.ts';
import { evaluateDiagnosticFact } from '../src/worker-evidence.ts';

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
