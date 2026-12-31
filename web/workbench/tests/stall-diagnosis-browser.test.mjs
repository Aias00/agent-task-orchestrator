import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { fixture, taskPath, task, parent, run, product, options, originalContext } from './takeover-fixture.mjs';
import { messages } from '../src/i18n/messages.ts';

const label = code => messages['stall' + code.replace(/(^|_)(.)/g, (_, prefix, c) => c.toUpperCase())][0];
const parity = JSON.parse(await readFile(new URL('../../../testdata/parity/stall_diagnosis.json', import.meta.url)));
const prior = 'run-' + '8'.repeat(32);
const binding = { task_id: parent, child_task_id: task, run_id: run, generation: 2, revision: 11, product_id: product };
const ref = { ...binding, source: 'attempt', attempt: 2, dispatch_id: 42 };
const review = { ...ref, round: 3, group_id: 7, source: 'review' };
const visible = { title: 'Missing receipt', file: 'src/dispatch.go', category: 'logic' };

// Replay the public fields consumed by Report. Keep the domain expectations separate
// from the HTTP body and remap all evidence to the browser fixture's member.
const decisions = {
   first: ['not_stalled', 'none'],
   'at-limit': ['budget_exhausted', 'decide_review_budget', ['pending_question', 'review_budget_exhausted']],
   'both-limits': ['review_loop', 'decide_review_budget', ['pending_question', 'repeated_limit_reached', 'review_budget_exhausted']],
   review: ['review_loop', 'same_worker_fresh_session', ['repeated_limit_reached']],
   guardrail: ['guardrail_loop', 'revisit_design_or_scope', ['repeated_limit_reached']],
   execution: ['execution_loop', 'same_worker_fresh_session', ['repeated_limit_reached']],
   fingerprint: ['check_loop', 'inspect_retained_evidence', ['automatic_rework_unavailable', 'fingerprint_rework_consumed'], 'implementation'],
   parent: ['environment', 'wait_environment_and_recheck', ['product_revalidation']],
   uncertain: ['reconcile_first', 'reconcile_state', ['reconciliation_required']],
   historical: ['check_loop', 'none', ['repeated_limit_reached']],
};

function reviewChain() {
   const { rounds } = parity.find(row => row.id === 'review').facts;
   const attempts = rounds.map((row, i) => {
      const producer = { ...binding, ...row.ref, task_id: parent, run_id: run,
         product_id: i === rounds.length - 1 ? product : 'product-' + String(i + 1).repeat(64) };
      const verdict = { ...producer, source: 'review', round: i + 1 };
      return { ref: producer, review_ref: verdict, review_complete: true, open: row.blockers,
         before_tree: row.before_tree, after_tree: row.after_tree, changed_files: row.files ?? null,
         diff_complete: !!row.diff_complete, same_tree: i ? false : null, touches_blocker: i ? true : null,
         touched_blockers: i ? row.blockers : [] };
   });
   return { attempt_deltas: attempts, open_blockers: attempts.at(-1).open,
      review_history: attempts.map(a => ({ ref: a.review_ref, producer: a.ref, blockers: a.open, complete: true })),
      author_worker: { id: 'worker', ref: { ...attempts.at(-1).ref, source: 'producer' } },
      review_participants: attempts.map(a => ({ id: 'reviewer', ref: a.review_ref })) };
}

function projection(id = 'both-limits') {
   const { facts } = parity.find(row => row.id === id);
   const [category, recommended_action, constraints = [], attribution = 'unknown'] = decisions[id];
   const retry = facts.retry ?? {};
   const snapshot = { ...binding, ...facts.binding, task_id: parent, child_task_id: task,
      product_id: facts.binding.product_id ? product : undefined, run_id: facts.historical ? prior : run };
   const missing_evidence = facts.author_worker ? [] : [{ scope: 'identity', reason: 'author_unconfirmed' }];
   if (facts.pending_question) missing_evidence.push({ scope: 'review', reason: 'verdict_unavailable' },
      { scope: 'identity', reason: 'review_participants_missing' });
   if (facts.uncertainty) missing_evidence.push({ scope: 'snapshot', reason: 'state_or_binding_unconfirmed', critical: true });
   const verification = facts.verification && { ...facts.verification, run_id: run, product_id: product };
   return { binding: snapshot, state: facts.state, reason: facts.reason, stage_id: facts.stage_id,
      category, recommended_action, attribution, constraints, historical: !!facts.historical, uncertainty: facts.uncertainty,
      remaining_budget: { ...retry, review_rounds_left: retry.max_review_rounds == null ? null : retry.max_review_rounds - retry.review_rework_rounds,
         verification_failures_left: retry.max_attempts == null ? null : retry.max_attempts - retry.verification_failures,
         execution_failures_left: retry.max_execution_failures == null ? null : retry.max_execution_failures - retry.execution_failures },
      retry, no_progress_streak: retry.no_progress_streak, repeated_kind: retry.repeated_kind,
      summary_reasons: [category], alternative_actions: [], verification, policy: facts.policy, failure_event_id: facts.failure_event_id,
      fingerprint_budget: verification?.issues.map(i => ({ ...i, auto_reworks_left: 1 - i.auto_reworks, environment_rechecks: 0 })),
      pending_question: facts.pending_question && { request_id: facts.pending_question.request_id, kind: facts.pending_question.kind,
         ref: { ...snapshot, source: 'question' } },
      pending_decision: facts.pending_question && '是否追加独立审阅轮次？',
      retained_product_id: facts.retained_product_id, revalidation_state: facts.revalidation_state,
      event_watermark: 50, attempt_deltas: [], missing_evidence, goal: 'Verify dispatch delivery',
      ...(facts.author_worker && { author_worker: { ...facts.author_worker, ref: { ...snapshot, source: facts.author_worker.ref.source } } }),
      ...(facts.rounds && reviewChain()) };
}

function response(d, allowed = !d.missing_evidence.some(g => g.critical || ['binding', 'snapshot'].includes(g.scope))) {
   return { task_id: task, parent_task_id: parent, stall_diagnosis: d, exportable: allowed,
      ...(allowed && { takeover_brief: d, takeover_text: JSON.stringify(d, null, 2) }),
      private_log: 'outside the authorized view' };
}

async function setup(t, write = false) {
   const f = await fixture(t, write);
   const reads = [];
   f.state.runs = [{ run_id: run, state: 'blocked' }, { run_id: prior, state: 'failed' }];
   f.state.read = ({ path, query, ok, fail }) => {
      assert.equal(path, taskPath + '/evidence');
      reads.push(query);
      return f.state.diagnose({ query, ok, fail });
   };
   f.state.init = observeReads;
   const page = await f.open('reader', { write });
   await page.evaluate(() => {
      window.copies = [];
      Object.defineProperty(navigator, 'clipboard', { value: { writeText: async text => window.copies.push(text) } });
   });
   const panel = page.locator('summary', { hasText: /^Stall diagnosis$/ }).locator('..');
   const expand = async () => {
      await page.getByRole('button', { name: 'Cross-device takeover' }).click();
      await page.locator('summary').filter({ hasText: 'Stall diagnosis' }).click();
   };
   t.after(() => {
      assert.deepEqual(f.errors, []);
      assert.deepEqual(f.calls.filter(c => c.method !== 'GET'), []);
   });
   return { ...f, page, reads, expand, panel,
      copies: () => page.evaluate(() => window.copies) };
}

test('the packaged workbench displays the shared domain categories, decisions and constraints', options, async t => {
   const { state, panel, expand } = await setup(t);
   const cases = parity.filter(row => row.id !== 'historical');
   for (const [index, row] of cases.entries()) {
      const report = { ...projection(row.id), goal: row.name };
      state.diagnose = ({ ok }) => ok(response(report));
      if (!index) await expand();
      else await panel.getByRole('button', { name: 'Refresh', exact: true }).click();
      await panel.getByText(row.name, { exact: true }).waitFor();
      const text = await panel.innerText();
      for (const code of [row.expect.category, row.expect.recommended_action, ...(row.expect.constraints ?? [])]) {
         assert.ok(text.includes(label(code)), row.id + ' ' + code);
      }
      if (row.facts.pending_question) {
         assert.ok(text.includes('review_budget · grant'));
         assert.ok(text.includes('是否追加独立审阅轮次？'));
         assert.ok(text.includes('0 left · ' + row.facts.retry.max_review_rounds + '/' + row.facts.retry.max_review_rounds + ' used'));
      }
      if (row.id === 'both-limits') {
         assert.ok(text.includes(messages.stallPendingQuestion[0]));
         assert.ok(text.includes('review_blocker 2/2'));
      }
      if (row.id === 'review') {
         for (const dispatch of [10, 20, 30]) assert.ok(text.includes('dispatch ' + dispatch));
         assert.ok(text.includes('src/a.go'));
         assert.ok(text.includes(messages.stallSameWorkerFreshSession[0]));
      }
      if (row.id === 'first') assert.ok(text.includes('2 left · 1/3 used'));
      if (row.id === 'guardrail') assert.ok(text.includes(messages.stallRevisitDesignOrScope[0]));
      if (row.id === 'uncertain') {
         assert.ok(text.includes('snapshot · state_or_binding_unconfirmed'));
         assert.equal(await panel.getByRole('button', { name: copyName }).count(), 0);
      }
      if (row.expect.recommended_action !== 'consider_worker_takeover') assert.ok(!text.includes(label('consider_worker_takeover')));
   }
});

test('read-only member uses shared decisions and only copies an unchanged authorized brief', options, async t => {
   const { page, state, panel, reads, expand, copies } = await setup(t);
   let report = projection();
   state.diagnose = ({ ok }) => ok(response(report));
   assert.equal(reads.length, 0);
   await expand();
   await panel.getByText(/Repeated review blockers/).first().waitFor();
   await panel.getByText(/Decide whether to grant review rounds/).waitFor();
   await panel.getByText(/0 left · 3\/3 used/).waitFor();
   assert.doesNotMatch(await panel.innerText(), /Consider a different worker|outside the authorized view/);
   assert.deepEqual(reads, [{ child_task_id: task, run_id: run, section: 'stall_diagnosis' }]);
   const copy = panel.getByRole('button', { name: 'Copy redacted brief' });
   const refresh = panel.getByRole('button', { name: 'Refresh', exact: true });
   const earlier = { ...ref, run_id: prior, attempt: 1, dispatch_id: 8 };
   const latest = { ...ref, dispatch_id: 18, input_revision: 0 };
   report = { ...projection('fingerprint'), event_watermark: 51, binding: latest,
      failed_checks: [{ criterion_id: 'behavior', command_index: 1, command: 'node …', returncode: 7, ref: { ...latest, source: 'check', event_id: 20 } }],
      missing_evidence: [{ scope: 'attempts', reason: 'page_truncated', ref }],
      author_worker: { id: 'producer', ref: latest },
      review_participants: [{ id: 'peer-A', ref: review }, { id: 'peer-B', ref: { ...review, run_id: prior } }],
      attempt_deltas: [
         { ref: earlier, diff_complete: false, changed_files: null, review_complete: false },
         { ref: { ...ref, attempt: 1, dispatch_id: 12 }, diff_complete: true, changed_files: ['src/dispatch.go'], review_complete: true, added: [visible], open: [visible] },
         { ref: latest, diff_complete: true, changed_files: [], review_complete: false },
      ], open_blockers: [visible] };
   await copy.click();
   await panel.getByText(/Evidence changed/).waitFor();
   assert.deepEqual(await copies(), []);
   const body = await panel.innerText();
   for (const fact of ['Automatic rework left 0', 'Repair not authorized', 'node …', 'page_truncated', 'Diff unavailable', 'Empty diff',
      'src/dispatch.go', 'Missing receipt', 'producer', 'peer-A', 'peer-B', prior, 'Review participants']) assert.ok(body.includes(fact), fact);
   assert.doesNotMatch(body, /step aside|Reviewers to recuse|Verify identity manually/);
   await copy.click();
   await panel.getByText('Takeover brief copied').waitFor();
   assert.deepEqual(await copies(), [JSON.stringify(report, null, 2)]);
   assert.deepEqual(reads, Array(3).fill({ child_task_id: task, run_id: run, section: 'stall_diagnosis' }));
   assert.ok(await panel.evaluate(el => el.scrollWidth <= el.clientWidth));
   state.diagnose = ({ ok }) => ok({ ...response(report), exportable: false });
   await copy.click();
   await panel.getByText('This snapshot cannot be exported.').waitFor();
   assert.equal(await copy.count(), 0);
   state.diagnose = ({ ok }) => ok({ ...response(report), takeover_text: JSON.stringify({ ...report, log: 'foreign' }) });
   await refresh.click();
   await panel.getByText('This snapshot cannot be exported.').waitFor();
   assert.equal(await copy.count(), 0);
   state.diagnose = ({ ok }) => ok(response({ ...report, missing_evidence: [{ scope: 'binding', reason: 'unconfirmed' }] }));
   await refresh.click();
   await panel.getByText(/binding · unconfirmed/).waitFor();
   assert.equal(await copy.count(), 0);
   state.diagnose = ({ ok }) => ok(response({ ...report, binding: { ...binding, generation: 1 } }));
   await refresh.click();
   await panel.getByText(/The run binding changed/).waitFor();
   assert.doesNotMatch(await panel.innerText(), /producer|peer-A/);
   state.diagnose = ({ ok }) => ok(response(projection('first')));
   await refresh.click();
   await panel.getByText(/No stall detected/).waitFor();
   let conflicts = 0;
   state.diagnose = ({ ok, fail }) => {
      if (!conflicts++) return fail(409, 'BINDING_CHANGED');
      return ok(response({ ...projection('first'), event_watermark: 60, goal: 'Renewed projection' }));
   };
   await copy.click();
   await panel.getByText('Renewed projection').waitFor();
   assert.equal(conflicts, 2);
   assert.equal((await copies()).length, 1);
   state.diagnose = ({ fail }) => fail(403, 'DENIED');
   await copy.click();
   await panel.waitFor({ state: 'detached' });
   await page.getByRole('button', { name: 'Cross-device takeover' }).waitFor();
   assert.equal(await copy.count(), 0);
   assert.equal((await copies()).length, 1);
});

test('a sibling with the same generation and run selector cannot inherit the previous brief', options, async t => {
   const { state, page, expand, reads, panel, copies } = await setup(t);
   const sibling = 'task-' + '9'.repeat(32);
   const held = Promise.withResolvers();
   const finish = Promise.withResolvers();
   state.diagnose = async ({ query, ok }) => {
      if (query.child_task_id === task) {
         held.resolve();
         await finish.promise;
         return ok(response({ ...projection(), goal: 'delayed producer' }));
      }
      return ok({ ...response({ ...projection(), binding: { ...binding, child_task_id: sibling }, goal: 'Second member goal' }), task_id: sibling });
   };
   await expand();
   await held.promise;
   state.siblings = [{ task_id: sibling, root_task_id: parent, kind: 'child', title: 'Second member',
      raw_status: 'blocked', display_phase: 'blocked', generation: 2, run_id: run, product_id: product, allowed_actions: ['inspect'] }];
   state.snapshot++;
   await page.evaluate(id => {
      history.pushState(null, '', location.pathname.replace(/[^/]+$/, id));
      dispatchEvent(new PopStateEvent('popstate'));
   }, sibling);
   await page.getByRole('heading', { name: 'Second member', exact: true }).waitFor();
   await expand();
   await panel.getByText('Second member goal').waitFor();
   await waitForAbort(page, 0);
   finish.resolve();
   await panel.getByRole('button', { name: 'Copy redacted brief' }).click();
   await panel.getByText('Takeover brief copied').waitFor();
   assert.equal(reads.at(-1).child_task_id, sibling);
   assert.equal(JSON.parse((await copies())[0]).binding.child_task_id, sibling);
   assert.doesNotMatch(await panel.innerText(), /delayed producer/);
});

test('run and member switches discard late results, and history carries no current advice', options, async t => {
   const { page, reads, state, expand, copies } = await setup(t);
   const pending = Promise.withResolvers();
   const release = Promise.withResolvers();
   state.diagnose = async ({ query, ok }) => {
      if (query.run_id === run) {
         pending.resolve();
         await release.promise;
         return ok(response({ ...projection(), goal: 'late member diagnosis' }));
      }
      return ok(response({ ...projection('historical'), binding: { ...binding, run_id: prior }, historical: true }));
   };
   await expand();
   await pending.promise;
   await page.getByRole('link', { name: prior, exact: true }).click();
   await page.waitForURL(/run=/);
   await page.getByRole('heading', { name: 'Remote member', exact: true }).waitFor();
   const summary = page.locator('summary', { hasText: 'Stall diagnosis' });
   await summary.click();
   await page.getByText(/Historical run · For reference only/).waitFor();
   await waitForAbort(page, 0);
   const history = summary.locator('..');
   assert.doesNotMatch(await history.innerText(), /Suggested next step|Decide whether|late member diagnosis/);
   assert.deepEqual(reads.at(-1), { child_task_id: task, run_id: prior, section: 'stall_diagnosis' });
   await history.getByRole('button', { name: 'Copy redacted brief' }).click();
   await history.getByText('Takeover brief copied').waitFor();
   assert.equal(JSON.parse((await copies())[0]).historical, true);
   const waiting = Promise.withResolvers();
   const releaseHistory = Promise.withResolvers();
   state.diagnose = async ({ ok }) => {
      waiting.resolve();
      await releaseHistory.promise;
      return ok(response({ ...projection('historical'), binding: { ...binding, run_id: prior }, historical: true }));
   };
   await history.getByRole('button', { name: 'Copy redacted brief' }).click();
   await waiting.promise;
   await page.getByRole('link', { name: parent, exact: true }).first().click();
   await page.getByRole('heading', { name: 'Remote graph' }).waitFor();
   state.diagnose = ({ ok }) => {
      const root = { ...graphReport().stall_diagnosis,
         members: [{ ...parity.find(row => row.id === 'parent').facts, binding: { ...binding, run_id: undefined },
            state: 'blocked', affected_dependents: ['visible-dependent'] }] };
      return ok({ ...response(root), task_id: parent, parent_task_id: undefined });
   };
   await summary.click();
   await page.getByText(/visible-dependent/).waitFor();
   assert.deepEqual(reads.at(-1), { section: 'stall_diagnosis' });
   await waitForAbort(page, 3);
   assert.equal(await page.evaluate(() => window.diagnosisReads.length), 5);
   release.resolve();
   releaseHistory.resolve();
   await page.getByText(/Product revalidation ·/).waitFor();
   await history.getByText(messages.stallNotStalled[0], { exact: false }).first().waitFor();
   assert.doesNotMatch(await history.innerText(), /late history|late member diagnosis|Review rework/);
   assert.ok(!(await history.innerText()).includes(messages.stallWaitEnvironmentAndRecheck[0]));
   assert.equal((await copies()).length, 1);
});

// Observe cancellation in the packaged client even when the intercepted server is still blocked.
function observeReads() {
   const fetch = window.fetch;
   window.diagnosisReads = [];
   window.contextReads = [];
   window.fetch = (url, init) => {
      const section = new URL(url, location.href).searchParams.get('section');
      if (section === 'stall_diagnosis') window.diagnosisReads.push(init.signal);
      if (section === 'context') window.contextReads.push(init.signal);
      return fetch(url, init);
   };
}

async function waitForAbort(page, index = -1) {
   await page.waitForFunction(i => window.diagnosisReads.at(i)?.aborted, index);
}

async function navigate(page, path) {
   await page.evaluate(url => {
      history.pushState(null, '', url);
      dispatchEvent(new PopStateEvent('popstate'));
   }, '/workbench/board/' + path);
}

const copyName = 'Copy redacted brief';
function graphReport() {
   const root = { ...projection('first'), goal: 'Current graph report', binding: { task_id: parent, parent_graph: true,
      graph_revision: 'b'.repeat(64), revision: 21 }, retry: {}, remaining_budget: {}, members: [] };
   return { ...response(root), task_id: parent, parent_task_id: undefined };
}

test('parent graph accepts only omitted run, including blocked status and degraded board reads', options, async t => {
   const { state, page, reads, panel, copies, calls } = await setup(t);
   const toggle = page.locator('summary', { hasText: 'Stall diagnosis' });
   const copy = panel.getByRole('button', { name: copyName });
   const current = graphReport();
   const started = Promise.withResolvers(), release = Promise.withResolvers();
   state.diagnose = async ({ ok }) => {
      if (reads.length === 2) {
         started.resolve();
         await release.promise;
      }
      return ok(current);
   };
   await navigate(page, taskPath);
   await toggle.click();
   await panel.getByText('Current graph report').waitFor();
   assert.deepEqual(reads, [{ section: 'stall_diagnosis' }]);
   await copy.click();
   await started.promise;
   for (const [phase, status, selector] of [
      ['running', undefined, run], ['blocked', undefined, prior], ['running', 429, run], ['running', 503, prior],
   ]) {
      state.graphPhase = phase;
      state.boardError = status;
      const start = calls.length;
      await navigate(page, taskPath + '?run=' + selector);
      await toggle.click();
      await panel.getByText(/A parent graph has no run selector/).waitFor();
      assert.equal(await copy.count(), 0);
      assert.equal(await page.getByText('Current graph report').count(), 0);
      assert.equal(reads.length, 2);
      if (phase === 'blocked' || status) assert.ok(calls.slice(start).some(c => c.path === taskPath && !c.query.overview));
      if (status) assert.ok(calls.slice(start).some(c => c.path === 'execution-board' && c.query.root_task_id === parent));
      if (phase === 'running' && !status) {
         await waitForAbort(page);
         release.resolve();
         assert.deepEqual(await copies(), []);
      }
      await page.getByRole('button', { name: 'Copy link', exact: true }).click();
      await page.getByText('Link copied').waitFor();
      const link = (await copies()).at(-1);
      assert.equal(new URL(link).searchParams.get('run'), selector);
   }
   state.boardError = undefined;
   state.snapshot++;
   await navigate(page, taskPath);
   await toggle.click();
   await panel.getByText('Current graph report').waitFor();
   assert.deepEqual(reads.slice(2), [{ section: 'stall_diagnosis' }]);
   await copy.click();
   await panel.getByText('Takeover brief copied').waitFor();
   assert.equal((await copies()).at(-1), current.takeover_text);
   state.diagnose = ({ ok }) => ok({ ...response({ ...projection('historical'), historical: true,
      binding: { task_id: parent, run_id: prior, revision: 2 } }), task_id: parent, parent_task_id: undefined });
   state.launchOnly = true;
   state.launchRun = run;
   state.snapshot++;
   await navigate(page, taskPath + '?run=' + prior);
   await toggle.click();
   await panel.getByText(/Historical run/).waitFor();
   assert.deepEqual(reads.at(-1), { section: 'stall_diagnosis', run_id: prior });
});

for (const [change, phase] of [
   ['run', 'displayed'], ['generation', 'copy'], ['BINDING_CHANGED', 'conflict'],
   [401, 'first'], [403, 'refresh'],
]) {
   test('context invalidation ' + change + ' during ' + phase + ' revokes the report and copy intent', options, async t => {
      const { state, page, panel, expand, copies, reads } = await setup(t);
      const context = Promise.withResolvers(), started = Promise.withResolvers(), release = Promise.withResolvers();
      const original = response({ ...projection(), goal: 'Original snapshot' });
      const copy = panel.getByRole('button', { name: copyName });
      state.holdContext = async (ok, fail) => {
         await context.promise;
         if (change === 'run') return ok({ ...originalContext, run_id: prior });
         if (change === 'generation') return ok({ ...originalContext, generation: 3 });
         if (change === 'BINDING_CHANGED') return fail(409, change);
         return fail(change, 'DENIED');
      };
      state.diagnose = async ({ ok, fail }) => {
         if (phase !== 'first' && reads.length === 1) return ok(original);
         if (phase === 'conflict' && reads.length === 2) return fail(409, 'BINDING_CHANGED');
         started.resolve();
         await release.promise;
         return ok(original);
      };
      await expand();
      if (phase !== 'first') {
         await panel.getByText('Original snapshot').waitFor();
         assert.ok(await copy.isEnabled());
         if (phase === 'refresh') await panel.getByRole('button', { name: 'Refresh', exact: true }).click();
         if (phase === 'copy' || phase === 'conflict') await copy.click();
      }
      if (phase !== 'displayed') await started.promise;
      assert.deepEqual(await copies(), []);
      context.resolve();
      const takeover = page.locator('#takeover-evidence');
      await takeover.getByText(typeof change === 'number' ? 'Evidence inaccessible.' : /The run binding changed/).waitFor();
      await waitForAbort(page);
      assert.equal(await page.getByText('Original snapshot').count(), 0);
      assert.equal(await copy.count(), 0);
      release.resolve();
      assert.deepEqual(await copies(), []);
      assert.equal(reads.length, { displayed: 1, copy: 2, conflict: 3, first: 1, refresh: 2 }[phase]);
      state.holdContext = undefined;
      await takeover.locator('summary').first().click();
      await panel.waitFor({ state: 'detached' });
      const renewed = response({ ...projection(), goal: 'Newly authorized snapshot', event_watermark: 77 });
      state.diagnose = ({ ok }) => ok(renewed);
      await expand();
      await takeover.getByText(/Dispatch state/).first().waitFor();
      await panel.getByText('Newly authorized snapshot').waitFor();
      assert.doesNotMatch(await panel.innerText(), /Original snapshot/);
      await copy.click();
      await panel.getByText('Takeover brief copied').waitFor();
      assert.deepEqual(await copies(), [renewed.takeover_text]);
   });
}

test('optional context outage keeps independently authorized evidence available', options, async t => {
   const { page, state, expand, panel, copies } = await setup(t);
   state.holdContext = (_, fail) => fail(503, 'UNAVAILABLE');
   const current = response(projection());
   state.diagnose = ({ ok }) => ok(current);
   await expand();
   await page.locator('#takeover-evidence').getByText('Evidence is currently unavailable').waitFor();
   await panel.getByRole('button', { name: copyName }).click();
   await panel.getByText('Takeover brief copied').waitFor();
   assert.deepEqual(await copies(), [current.takeover_text]);
});

for (const [phase, status, hidden] of [['first', 401, true], ['copy', 403, true], ['refresh', 404, false], ['conflict', 403, false]]) {
   test('diagnosis denial during ' + phase + ' drops old detail and rechecks access', options, async t => {
      const { state, panel, page, expand, reads, copies } = await setup(t, phase !== 'first');
      const held = Promise.withResolvers(), release = Promise.withResolvers(), context = Promise.withResolvers();
      const answer = page.locator('textarea[aria-label="Answer"]');
      const grant = page.getByRole('button', { name: 'Grant rounds and resume' });
      if (phase !== 'first') {
         await answer.fill('+7');
         assert.ok(await grant.isEnabled());
      }
      state.holdContext = async ok => {
         await context.promise;
         return ok(originalContext);
      };
      state.diagnose = ({ ok, fail }) => {
         if (phase !== 'first' && reads.length === 1) return ok(response(projection()));
         if (phase === 'conflict' && reads.length === 2) return fail(409, 'BINDING_CHANGED');
         state.holdStatus = async () => {
            held.resolve();
            await release.promise;
         };
         state.hidden = hidden;
         return fail(status, 'ACCESS_DENIED');
      };
      await expand();
      if (phase !== 'first') {
         await panel.getByText(/Repeated review blockers/).first().waitFor();
         await panel.getByRole('button', { name: phase === 'refresh' ? 'Refresh' : copyName, exact: true }).click();
      }
      if (status === 401) await page.getByText(/Sign in or check your workbench permissions/).first().waitFor();
      else await held.promise;
      await page.waitForFunction(() => window.contextReads.at(-1)?.aborted);
      assert.equal(await answer.count(), 0);
      assert.equal(await grant.count(), 0);
      assert.equal(await panel.count(), 0);
      assert.deepEqual(await copies(), []);
      context.resolve();
      release.resolve();
      if (hidden) {
         if (status !== 401) await page.getByText(/This task or its evidence is inaccessible/).first().waitFor();
         assert.equal(await page.getByText(/Dispatch state|Repeated review blockers/).count(), 0);
         assert.equal(await grant.count(), 0);
      } else {
         await grant.waitFor();
         assert.equal(await answer.inputValue(), '+1');
         assert.equal(await panel.count(), 0);
      }
   });
}

test('historical verdicts are distinct from snapshot blockers, including a verification-only approval', options, async t => {
   const { state, expand, panel } = await setup(t);
   const producer = { ...ref, run_id: prior };
   const rejected = { ref: { ...producer, source: 'review', round: 1 }, producer, complete: true, blockers: [visible] };
   const approved = { ref: { ...binding, source: 'review', round: 1, group_id: 7 }, producer, complete: true };
   const attempt = { ref: producer, review_ref: approved.ref, review_complete: true, diff_complete: false, changed_files: null };
   const report = { ...projection('first'), binding: { ...binding, attempt: 1 }, constraints: ['verification_only'], verification_only: true, review_history: [rejected, approved],
      attempt_deltas: [attempt], open_blockers: [], author_worker: { id: 'original-author', ref: producer },
      review_participants: [{ id: 'first-reviewer', ref: rejected.ref }, { id: 'second-reviewer', ref: approved.ref }] };
   const show = async (goal, changes) => {
      state.diagnose = ({ ok }) => ok(response({ ...report, goal, ...changes }));
      if (goal === 'Approved recheck') await expand();
      else await panel.getByRole('button', { name: 'Refresh', exact: true }).click();
      await panel.getByText(goal, { exact: true }).waitFor();
      return panel.innerText();
   };
   const approvedText = await show('Approved recheck', {});
   assert.match(approvedText, /No open blockers at this snapshot/);
   assert.match(approvedText, /Blockers recorded in this round[\s\S]*Missing receipt/);
   for (const id of ['original-author', prior, 'first-reviewer', 'second-reviewer', 'group 7']) assert.ok(approvedText.includes(id));
   const pending = await show('Partial verdict', { review_history: [rejected, { ...approved, complete: false }],
      attempt_deltas: [{ ...attempt, review_complete: false, open: [visible] }], open_blockers: [visible],
      missing_evidence: [{ scope: 'review', reason: 'incomplete_verdict', ref: approved.ref }] });
   assert.match(pending, /Last known blockers · Awaiting confirmation/);
   assert.doesNotMatch(pending, /No open blockers/);
   const absent = { review_history: [], constraints: [], verification_only: false, attempt_deltas: [{ ...attempt, ref, review_ref: undefined, review_complete: false }] };
   const gap = await show('Unconfirmed verdict', { ...absent, missing_evidence: [{ scope: 'review', reason: 'incomplete_verdict', ref }] });
   assert.match(gap, /Review incomplete/);
   assert.match(gap, /Current blockers unconfirmed/);
   const disabled = await show('Without reviewer', { ...absent, remaining_budget: { review_applicable: false },
      missing_evidence: [{ scope: 'identity', reason: 'author_unconfirmed' }], author_worker: undefined, review_participants: [] });
   assert.ok(disabled.includes(messages.stallIdentity[0]));
   assert.doesNotMatch(disabled, /Review incomplete|No open blockers|Current blockers unconfirmed/);
});

test('review comparisons retain the two successive diffs, evidence gaps and remaining findings', options, async t => {
   const { state, panel, expand } = await setup(t);
   const { attempt_deltas: rounds } = projection('review');
   const inspect = 'inspect_retained_evidence';
   const empty = rounds.map((a, i) => i ? { ...a, before_tree: 'a', after_tree: 'a', changed_files: [],
      same_tree: true, touches_blocker: false, touched_blockers: [] } : a);
   const unrelated = rounds.map((a, i) => i ? { ...a, changed_files: ['src/b.go'], touches_blocker: false, touched_blockers: [] } : a);
   const missing = rounds.map((a, i) => i === 2 ? { ...a, after_tree: undefined, diff_complete: false, changed_files: null,
      same_tree: null, touches_blocker: null, touched_blockers: [] } : a);
   const partial = rounds.map((a, i) => i === 1 ? { ...a, open: [...a.open, visible] } : i === 2 ? { ...a, resolved: [visible] } : a);
   const retry = projection('review').retry;
   const noLoop = { category: 'unknown', recommended_action: inspect, constraints: [], summary_reasons: ['unknown'] };
   const rows = [
      ['Empty repairs', { attempt_deltas: empty, recommended_action: 'consider_worker_takeover' }, messages.stallConsiderWorkerTakeover[0]],
      ['Other files', { attempt_deltas: unrelated, recommended_action: inspect }, 'src/b.go'],
      ['Lost snapshot', { attempt_deltas: missing, recommended_action: inspect,
         missing_evidence: [{ scope: 'diff', reason: 'incomplete_comparison', ref: missing[2].ref }] }, 'incomplete_comparison'],
      ['Zero limit', { ...noLoop, retry: { ...retry, max_no_progress: 0 } }, '2/0'],
      ['Below limit', { ...noLoop, no_progress_streak: 1, retry: { ...retry, no_progress_streak: 1 } }, '1/2'],
      ['Partial resolution', { attempt_deltas: partial, recommended_action: inspect }, messages.stallResolved[0]],
   ];
   for (const [index, [goal, change, fact]] of rows.entries()) {
      const report = { ...projection('review'), goal, ...change };
      report.review_history = report.attempt_deltas.map(a => ({ ref: a.review_ref, producer: a.ref, complete: a.review_complete, blockers: a.open }));
      state.diagnose = ({ ok }) => ok(response(report));
      if (!index) await expand();
      else await panel.getByRole('button', { name: 'Refresh', exact: true }).click();
      await panel.getByText(goal, { exact: true }).waitFor();
      const text = await panel.innerText();
      assert.ok(text.includes(fact), goal);
      if (goal === 'Empty repairs') assert.equal(await panel.getByText('Empty diff', { exact: true }).count(), 2);
      else assert.doesNotMatch(text, /Consider a different worker|Empty diff/);
      if (change.category === 'unknown') assert.doesNotMatch(text, /Repeated review blockers/);
      if (change.recommended_action === inspect) assert.ok(text.includes(messages.stallInspectRetainedEvidence[0]));
      if (goal === 'Lost snapshot') assert.match(text, /dispatch 30/);
      if (goal === 'Partial resolution') {
         const current = panel.getByText(messages.stallOpen[0], { exact: true }).locator('..');
         assert.match(await current.innerText(), /Nil Value/);
         assert.doesNotMatch(await current.innerText(), /Missing receipt/);
      }
   }
});

test('the bound verification decision governs repair, attribution and export independently of task budget', options, async t => {
   const { state, panel, expand } = await setup(t);
   const base = projection('fingerprint');
   const { verification: v } = base;
   const rows = [
      ['guardrail', 'controller_review', 'fingerprint_rework_consumed', 'implementation', 'guardrail_loop', 'revisit_design_or_scope'],
      ['environment', 'host_recheck', 'structured_host_error', 'host_environment', 'environment', 'wait_environment_and_recheck'],
      ['unknown', 'controller_review', 'diagnosis_required', 'unknown', 'check_failure', 'inspect_retained_evidence'],
      ['authorized', 'worker_rework', 'verification_retry_available', 'implementation', 'not_stalled', 'none'],
      ['unavailable', 'controller_review', 'verification_retry_unavailable', 'unknown', 'check_failure', 'inspect_retained_evidence'],
      ['only', 'controller_review', 'verification_retry_unavailable', 'implementation', 'check_failure', 'inspect_retained_evidence'],
      ['conflicting authority', 'worker_rework', 'verification_retry_available', 'unknown', 'reconcile_first', 'reconcile_state'],
   ];
   for (const [index, [goal, action, reason, attribution, category, recommended_action]] of rows.entries()) {
      const issue = { ...v.issues[0], auto_reworks: ['guardrail', 'authorized', 'conflicting authority'].includes(goal) ? 1 : 0,
         attribution: goal === 'unknown' ? 'unknown' : goal === 'environment' ? 'host_environment' : 'implementation' };
      const verification = { ...v, action, reason, repair_authorized: goal === 'authorized', issues: [issue] };
      const report = { ...base, goal, attribution, category, recommended_action, verification, verification_only: goal === 'only',
         constraints: [], missing_evidence: [...base.missing_evidence], summary_reasons: [action, reason, category],
         fingerprint_budget: [{ ...issue, auto_reworks_left: issue.attribution === 'implementation' ? 1 - issue.auto_reworks : null }] };
      if (goal === 'guardrail') {
         report.reason = 'GUARDRAIL_VIOLATION';
         issue.criterion_id = '@guardrails';
         issue.code = report.reason;
         verification.guardrail_event_id = verification.check_dispatch_id;
         delete verification.check_dispatch_id;
         report.constraints = base.constraints;
      }
      if (goal === 'environment') {
         report.reason = 'VERIFICATION_ENVIRONMENT';
         report.constraints = ['host_recheck'];
      }
      if (action === 'worker_rework') Object.assign(report, { state: 'running', reason: undefined });
      if (goal === 'only') report.constraints.push('verification_only');
      if (action === 'controller_review' && goal !== 'guardrail') report.constraints.push('automatic_rework_unavailable');
      if (goal === 'unavailable') report.missing_evidence.push({ scope: 'verification', reason: 'retry_restriction_unknown' });
      if (goal === 'conflicting authority') {
         report.constraints = ['reconciliation_required'];
         report.missing_evidence.push({ scope: 'verification', reason: 'authorization_or_issues_inconsistent', critical: true });
      }
      state.diagnose = ({ ok }) => ok(response(report));
      if (!index) await expand();
      else await panel.getByRole('button', { name: 'Refresh', exact: true }).click();
      await panel.getByText(goal, { exact: true }).waitFor();
      const text = await panel.innerText();
      const expected = { implementation: messages.stallCode, host_environment: messages.stallHost, unknown: messages.stallUnknown };
      assert.ok(text.includes(expected[attribution][0]), goal);
      assert.ok(text.includes(messages.stallNext[0] + ' · ' + label(recommended_action)), goal);
      assert.ok(text.includes(messages[verification.repair_authorized ? 'stallAuthorized' : 'stallDenied'][0]));
      assert.ok(text.includes('1 left · 2/3 used'));
      if (goal === 'guardrail') assert.match(text, /@guardrails[\s\S]*Automatic rework left 0/);
      if (goal === 'only') assert.ok(text.includes(messages.stallVerificationOnly[0]));
      if (goal === 'conflicting authority') assert.equal(await panel.getByRole('button', { name: copyName }).count(), 0);
   }
});

test('member observation limits, binding conflicts, recovery and dependencies keep separate budgets', options, async t => {
   const { state, panel, expand } = await setup(t);
   const base = projection('parent');
   const check = base.revalidation_state;
   const cases = [
      ['Waiting', {}, messages.stallWaitEnvironmentAndRecheck[0]],
      ['Exhausted', { revalidation_state: { ...check, next: undefined }, recommended_action: 'inspect_retained_evidence',
         missing_evidence: [{ scope: 'revalidation', reason: 'observation_limit_unknown' }] }, messages.stallInspectRetainedEvidence[0]],
      ['Binding changed', { revalidation_state: { ...check, last_error: 'BINDING_CHANGED' }, category: 'reconcile_first',
         recommended_action: 'reconcile_state', constraints: ['product_revalidation', 'reconciliation_required'],
         missing_evidence: [{ scope: 'snapshot', reason: 'unconfirmed_product_read', critical: true }] }, messages.stallReconcileState[0]],
      ['Recovered', { state: 'completed', category: 'not_stalled', constraints: [], recommended_action: 'none',
         last_revalidation: check, revalidation_state: undefined }, messages.stallLast[0]],
      ['Dependent', { category: 'dependency_wait', constraints: ['dependency_hold'], recommended_action: 'none',
         retained_product_id: undefined, revalidation_state: undefined, waiting_for: [{ TaskID: 'visible-upstream', State: 'blocked' }] }, 'visible-upstream'],
   ];
   for (const [index, [goal, changes, expected]] of cases.entries()) {
      const report = { ...base, goal, ...changes };
      state.diagnose = ({ ok }) => ok(response(report));
      if (!index) await expand();
      else await panel.getByRole('button', { name: 'Refresh', exact: true }).click();
      await panel.getByText(goal, { exact: true }).waitFor();
      const body = await panel.innerText();
      assert.ok(body.includes(expected), goal);
      if (report.revalidation_state) {
         assert.ok(body.includes(messages.stallSeparate[0]));
         assert.match(body, /BUSY.*2\//);
      } else assert.ok(!body.includes(messages.stallProductRevalidation[0]));
      if (goal === 'Binding changed') assert.equal(await panel.getByRole('button', { name: copyName }).count(), 0);
   }
});

test('both execution and dispatch uncertainty carry the critical gap and disable brief export', options, async t => {
   const { state, panel, expand, copies } = await setup(t);
   for (const uncertainty of ['DISPATCH_UNKNOWN', 'EXECUTION_UNKNOWN']) {
      const report = { ...projection('uncertain'), uncertainty };
      const envelope = response(report);
      assert.equal(envelope.exportable, false);
      assert.equal(envelope.takeover_text, undefined);
      state.diagnose = ({ ok }) => ok(envelope);
      if (uncertainty === 'DISPATCH_UNKNOWN') await expand();
      else await panel.getByRole('button', { name: 'Refresh', exact: true }).click();
      await panel.getByText(new RegExp(uncertainty)).first().waitFor();
      assert.match(await panel.innerText(), /snapshot · state_or_binding_unconfirmed/);
      assert.ok((await panel.innerText()).includes(messages.stallReconcileState[0]));
      assert.equal(await panel.getByRole('button', { name: copyName }).count(), 0);
      assert.deepEqual(await copies(), []);
   }
});
