import assert from 'node:assert/strict';
import test from 'node:test';
import { options, origin, api, parent, task, run, product, replacement, source, taskPath, occurrence, answerPath, decisionPath, decision, selection, attempt, originalContext, fixture } from './takeover-fixture.mjs';

function writes(calls) { return calls.filter(call => call.method !== 'GET'); }
const refresh = page => page.getByRole('button', { name: 'Refresh task status' }).click();

test('embedded member evidence follows the current read grant without a submit capability', options, async t => {
   const { open, state, errors, calls } = await fixture(t);
   state.embedded = true;
   const page = await open('reader', { write: false });
   await page.getByRole('button', { name: 'Cross-device takeover' }).click();
   const panel = page.locator('#takeover-evidence');
   await panel.locator('summary').filter({ hasText: /Node ready at observation/ }).click();
   await panel.getByText(/Saved node heartbeat/).waitFor();
   await panel.getByText('Recent run diagnostics').click();
   await panel.getByText(/Trace #123/).waitFor();
   assert.equal(await panel.getByText(/Trace #124/).count(), 0);
   assert.ok(calls.some(({ path, query }) => path === 'nodes' && !query.source));
   state.inventoryDenied = true;
   await page.keyboard.press('r');
   await panel.locator('summary').filter({ hasText: /Node ready at observation/ }).waitFor({ state: 'detached' });
   await page.getByRole('button', { name: 'Cross-device takeover' }).click();
   const summary = panel.locator('summary').filter({ hasText: /Worker environment/ });
   if (!await summary.evaluate(row => row.parentElement.open)) await summary.click();
   await panel.getByText('Evidence inaccessible.').waitFor();
   assert.equal(await panel.getByText(/Trace #123/).count(), 0);
   assert.equal(await panel.getByText(/Saved node heartbeat/).count(), 0);
   assert.deepEqual(errors, []);
});

test('original dispatch, stale node and input coverage are independently bound on a read-only device', options, async t => {
   const { open, state, calls, errors } = await fixture(t);
   const page = await open('reader', { write: false });
   const entry = page.getByRole('button', { name: 'Cross-device takeover' });
   assert.ok(!calls.some(c => c.path === 'nodes' || c.query.section === 'context' || c.path.endsWith('/surface')));
   await entry.focus();
   await page.keyboard.press('Enter');
   const panel = page.locator('#takeover-evidence');
   await panel.getByText('Dispatch state · Awaiting dispatch receipt').waitFor();
   await panel.getByText(/The original execution outcome is unknown/).waitFor();
   await panel.getByText('Actions in this session · Read-only access').waitFor();
   await panel.getByText(/The visible Trace has no matching protocol activity/).waitFor();
   await panel.getByText(/The runtime acknowledged revision 3/).waitFor();
   const original = new URL(await panel.getByRole('link', { name: 'Original event · Trace #42' }).getAttribute('href'), origin);
   assert.equal(original.pathname, api + taskPath + '/trace');
   assert.deepEqual(Object.fromEntries(original.searchParams), { trace_version: '1', run_id: run, source_instance: source, event_id: '42', child_task_id: task });
   const env = panel.locator('summary').filter({ hasText: 'Worker environment' });
   await env.click();
   await env.filter({ hasText: /Node snapshot stale/ }).waitFor();
   await env.locator('..').getByText(/Expired/).first().waitFor();
   assert.ok(!await env.locator('..').getByText(/^Passed/).count());
   await panel.getByRole('button', { name: 'Attempt 1' }).click();
   await panel.getByText(/Protocol activity witnessed for attempt 1/).waitFor();
   assert.equal(await panel.getByRole('link', { name: 'Trace #12', exact: true }).count(), 1);
   await panel.getByRole('button', { name: 'Attempt 2' }).click();
   await page.getByRole('button', { name: 'Refresh Trace' }).click();
   await panel.getByText(/Protocol activity witnessed for attempt 2/).waitFor();
   assert.equal(await panel.getByRole('link', { name: 'Trace #52', exact: true }).count(), 1);
   assert.ok(calls.some(c => c.path === taskPath + '/trace' && c.query.page_cursor === 'takeover-checkpoint' && c.query.child_task_id === task));
   assert.ok(await panel.evaluate(el => el.scrollWidth <= el.clientWidth));
   assert.equal(await page.getByRole('button', { name: 'Resume execution', exact: true }).count(), 0);
   await panel.getByRole('button', { name: 'Inspect input revisions and delivery receipts' }).click();
   const history = page.locator('details[id^=receipts-]');
   await history.getByText('Revision 4 · Native delivery offered').waitFor();
   await history.getByText('Revision 3 · Provider acknowledged').waitFor();
   assert.doesNotMatch(await history.innerText(), /coverage recorded|Retained product|Trace #99/i);
   const offer = new URL(await history.getByRole('link', { name: 'Trace #45' }).getAttribute('href'), origin);
   assert.deepEqual(Object.fromEntries(offer.searchParams), { trace_version: '1', run_id: run, event_id: '45', child_task_id: task });
   state.traceGeneration = 1;
   state.live = false;
   state.snapshot++;
   await refresh(page);
   await page.getByText('Revisions 2–4 pending later run selection').waitFor();
   await entry.click();
   await panel.getByText(/This mode selects saved input at a later run boundary/).waitFor();
   assert.equal(await panel.getByRole('link', { name: 'Trace #12', exact: true }).count(), 0);
   assert.equal(await panel.getByRole('link', { name: 'Trace #52', exact: true }).count(), 0);
   assert.equal(await panel.getByRole('link', { name: /Inspect process and runtime witnesses/ }).count(), 0);
   await page.getByRole('combobox', { name: 'Interface language' }).selectOption('zh-CN');
   await panel.getByText('当前会话可用操作 · 当前为只读模式').waitFor();
   assert.ok(calls.some(c => c.path === 'nodes'));
   assert.ok(calls.some(c => c.path === taskPath + '/evidence' && c.query.section === 'context' && c.query.child_task_id === task));
   assert.ok(calls.some(c => c.path === taskPath + '/surface' && c.query.child_task_id === task && c.query.details === 'true'));
   assert.deepEqual(writes(calls), []);
   assert.deepEqual(errors, []);
});

test('a lost remote launch reply retains the original command when the run is unknown', options, async t => {
   const { open, state, calls, errors } = await fixture(t);
   state.launchOnly = true;
   const page = await open('inspector', { write: false });
   await page.getByRole('button', { name: 'Cross-device takeover', exact: true }).click();
   const panel = page.locator('#takeover-evidence');
   await panel.getByText(/The remote launch reply is missing/).waitFor();
   await panel.getByText(/Task command history · Submit task · launch-18 · Execution outcome unverified/).waitFor();
   assert.doesNotMatch(await panel.innerText(), /foreign-launch|Command acknowledged/);
   assert.ok(!(await panel.getByRole('link', { name: /Trace/ }).count()));
   assert.equal(await panel.getByRole('link', { name: 'View original task page' }).getAttribute('href'), '/tasks/' + parent);
   assert.ok(!calls.some(c => c.query.section === 'context' || c.path.endsWith('/trace')));
   assert.deepEqual(writes(calls), []);
   assert.deepEqual(errors, []);
});

for (const replay of ['same', 'different']) {
   test('two devices submit ' + replay + ' answers to one occurrence without resuming the original run', options, async t => {
      const { open, state, calls, errors } = await fixture(t, true);
      const first = await open('first', { resume: false });
      const second = await open('second');
      const control = { Task: { ID: task }, State: 'applied' };
      let firstKey;
      state.answer = ({ device, ok, fail, key, body }) => {
         if (!firstKey) {
            firstKey = key;
            return ok({ ...control, State: 'prepared' });
         }
         if (!state.recorded) return fail(409, 'REQUEST_UNRESOLVED');
         if (body.answer !== '+2') return fail(409, 'DECISION_CONFLICT');
         return ok({ ...control, Detail: { decision, answer_recorded_by_request: device === 'first' && key === firstKey } });
      };
      const editor = page => page.getByRole('textbox', { name: 'Answer', exact: true });
      await editor(second).fill(replay === 'same' ? '+2' : '+3');
      await editor(first).fill('+2');
      await first.getByRole('button', { name: 'Submit answer' }).click();
      await first.getByText('Submitted. Waiting for a decision receipt.').waitFor();
      assert.equal(writes(calls).length, 1);
      state.recorded = true;
      state.ask = false;
      await first.getByText('Answer recorded', { exact: true }).waitFor();
      await first.getByText('The answer is recorded for this question. The current run is still blocked.').waitFor();
      await second.getByRole('button', { name: 'Grant rounds and resume' }).click();
      if (replay === 'same') {
         await second.getByText(/The decision was already recorded by another request/).waitFor();
         await second.getByText(/Decision receipt original-answer/).waitFor();
      } else {
         await second.getByText('An answer is already recorded. Receipt original-answer').waitFor();
         assert.equal(await editor(second).inputValue(), '+3');
         assert.equal(await editor(second).getAttribute('readonly'), '');
      }
      const posted = writes(calls);
      assert.deepEqual(posted.map(c => [c.device, c.method, c.path, c.body]), ['first', 'first', 'second'].map((device, i) =>
         [device, 'POST', answerPath, { child_task_id: task, occurrence_id: occurrence.occurrence_id, answer: i === 2 && replay === 'different' ? '+3' : '+2' }]));
      assert.ok(firstKey && posted[1].key === firstKey && posted[2].key !== firstKey);
      assert.ok(calls.some(c => c.device === 'first' && c.path === decisionPath && c.query.child_task_id === task));
      assert.deepEqual(errors, []);
   });
}

test('question and product receipts require the selected occurrence and member generation', options, async t => {
   const { open, state, calls, errors } = await fixture(t, true);
   const page = await open('reviewer');
   const panel = page.locator('#takeover-evidence');
   const enter = () => page.getByRole('button', { name: 'Cross-device takeover' }).click();
   const question = panel.locator('summary').filter({ hasText: 'Question decision' });
   await enter();
   assert.ok(!calls.some(c => c.path === decisionPath));
   state.recorded = true;
   state.questionReceipt = { ...decision, receipt_id: 'wrong-generation', occurrence: { ...occurrence, generation: 1 } };
   await question.click();
   await panel.getByText('A recorded decision for this occurrence could not be verified.').waitFor();
   assert.doesNotMatch(await panel.innerText(), /wrong-generation/);
   await question.click();
   state.questionReceipt = decision;
   await question.click();
   await panel.getByText(/Decision receipt original-answer/).waitFor();
   await panel.getByText(/The answer is recorded for this question. The current run is still blocked/).waitFor();
   assert.equal(calls.filter(c => c.path === decisionPath && c.query.child_task_id === task).length, 2);
   const acceptance = { version: 1, task_id: task, kind: 'accept', generation: 2, product_id: product, run_id: run, occurrence_id: 'product-occurrence' };
   state.productOccurrence = acceptance;
   state.acceptance = { disposition: 'accepted', product_id: product, run_id: run,
      decision: { ...decision, occurrence: acceptance, receipt_id: 'product-receipt' } };
   state.ask = false;
   await page.getByRole('button', { name: 'Overview', exact: true }).click();
   await refresh(page);
   await enter();
   await panel.getByText(/Acceptance recorded for product-.*Decision receipt product-receipt/).waitFor();
   state.productOccurrence = { ...acceptance, occurrence_id: 'next-product-occurrence' };
   await page.getByRole('button', { name: 'Overview', exact: true }).click();
   await refresh(page);
   await enter();
   await panel.getByText(/Acceptance receipt unconfirmed for product-.*next-product-occurrence/).waitFor();
   assert.doesNotMatch(await panel.innerText(), /product-receipt|original-answer/);
   assert.deepEqual(writes(calls), []);
   assert.deepEqual(errors, []);
});

test('a late answer and context response cannot follow a replacement product or a revoked session', options, async t => {
   const { open, state, calls, errors } = await fixture(t, true);
   const page = await open('moving');
   let finishAnswer;
   const answerStarted = Promise.withResolvers();
   state.answer = async ({ ok }) => {
      answerStarted.resolve();
      await new Promise(resolve => { finishAnswer = resolve; });
      return ok({ Task: { ID: task }, State: 'applied', Detail: { decision, answer_recorded_by_request: true } });
   };
   await page.getByRole('textbox', { name: 'Answer', exact: true }).fill('+2');
   await page.getByRole('button', { name: 'Grant rounds and resume' }).click();
   await answerStarted.promise;
   const accept = id => ({ kind: 'accept', task_id: task, generation: 2, run_id: run, product_id: id, occurrence_id: 'accept-' + id });
   state.product = replacement;
   state.productOccurrence = accept(replacement);
   state.acceptance = { disposition: 'accepted', product_id: product, run_id: run, decision: {
      ...decision, receipt_id: 'old-approval', occurrence: accept(product),
   } };
   state.ask = false;
   state.snapshot++;
   await refresh(page);
   const panel = page.locator('#takeover-evidence');
   const contextStarted = Promise.withResolvers();
   const releaseContext = Promise.withResolvers();
   const contextFinished = Promise.withResolvers();
   state.holdContext = async ok => {
      contextStarted.resolve();
      await releaseContext.promise;
      try { await ok({ ...originalContext, attempts: [attempt(999, 9, 'applied')] }); }
      finally { contextFinished.resolve(); }
   };
   const entry = page.getByRole('button', { name: 'Cross-device takeover' });
   await entry.click();
   await panel.getByText(/Acceptance receipt unconfirmed for product-/).waitFor();
   await contextStarted.promise;
   finishAnswer();
   state.holdContext = undefined;
   state.denyContext = true;
   state.scope = false;
   state.snapshot++;
   await page.getByRole('button', { name: 'Overview', exact: true }).click();
   await refresh(page);
   await page.getByText('Read-only access', { exact: true }).waitFor();
   await entry.click();
   await panel.getByText('Evidence inaccessible.').waitFor();
   releaseContext.resolve();
   await contextFinished.promise;
   assert.doesNotMatch(await page.locator('body').innerText(), /original-answer|old-approval|Dispatch Trace #999/);
   assert.equal(await page.getByRole('button', { name: 'Resume execution', exact: true }).count(), 0);
   assert.deepEqual(writes(calls).map(c => [c.method, c.path, c.body]), [['POST', answerPath, { child_task_id: task, occurrence_id: occurrence.occurrence_id, answer: '+2' }]]);
   assert.deepEqual(errors, []);
});

const applied = { Task: { ID: task }, State: 'applied' };
const recordedByOriginal = { ...applied, Detail: { decision, answer_recorded_by_request: true } };
const resumePath = taskPath + '/resume';

function checkGrantWrites(calls, answerCount, resumeCount) {
   const posted = writes(calls);
   assert.deepEqual(posted.map(call => [call.device, call.method, call.path]), [
      ...Array(answerCount).fill(['original', 'POST', answerPath]),
      ...Array(resumeCount).fill(['original', 'POST', resumePath]),
   ]);
   for (const call of posted.slice(0, answerCount)) {
      assert.match(call.key, /^workbench-[0-9a-f]{32}$/);
      assert.equal(call.key, posted[0].key);
      assert.deepEqual(call.body, { child_task_id: task, occurrence_id: occurrence.occurrence_id, answer: '+2' });
   }
   for (const call of posted.slice(answerCount)) {
      assert.match(call.key, /^workbench-[0-9a-f]{32}$/);
      assert.notEqual(call.key, posted[0].key);
      assert.deepEqual(call.body, { child_task_id: task, expected_binding: {
         run_id: run, generation: 2, control_epoch: null, only_if_blocked: true,
      } });
   }
}

async function grant(page) {
   await page.getByRole('textbox', { name: 'Answer', exact: true }).fill('+2');
   await page.getByRole('button', { name: 'Grant rounds and resume' }).click();
}

for (const delivery of ['original reply', 'prepared replay', 'explicit retry']) {
   for (const change of ['product replaced', 'question replaced', 'control revoked']) {
      test(delivery + ' after ' + change + ' on another device', options, async t => {
         const { open, state, calls, errors } = await fixture(t, true);
         const first = await open('original');
         const second = await open('observer', { write: false });
         const held = Promise.withResolvers();
         const releaseReply = Promise.withResolvers();
         let submissions = 0;
         state.answer = async ({ ok }) => {
            submissions++;
            if (submissions === 1 && delivery !== 'original reply') {
               state.recorded = delivery === 'prepared replay';
               return ok({ ...applied, State: 'prepared' });
            }
            held.resolve();
            await releaseReply.promise;
            return ok(recordedByOriginal);
         };
         state.resume = ({ ok }) => ok(applied);
         await grant(first);
         if (delivery === 'explicit retry') {
            await first.getByRole('button', { name: 'Retry original request' }).click();
         }
         await held.promise;
         const beforeChange = calls.length;
         state.recorded = true;
         state.ask = change === 'question replaced';
         if (change === 'product replaced') state.product = replacement;
         if (change === 'question replaced') state.occurrence = { ...occurrence, occurrence_id: 'occurrence-' + '8'.repeat(64) };
         if (change === 'control revoked') state.control = false;
         state.snapshot++;
         const observed = second.waitForResponse(res => new URL(res.url()).pathname === api + taskPath &&
            new URL(res.url()).searchParams.get('child_task_id') === task);
         await refresh(second);
         assert.equal((await observed).status(), 200);
         const remote = calls.slice(beforeChange).find(c => c.device === 'observer' && c.memberStatus)?.memberStatus;
         assert.ok(remote);
         assert.equal(remote.product.product_id, state.product);
         assert.deepEqual(remote.pending.map(q => q.occurrence.occurrence_id), state.ask ? [state.occurrence.occurrence_id] : []);
         assert.ok(!calls.slice(beforeChange).some(c => c.device === 'original' && c.path === 'board/capabilities'));

         // Settlement refresh reads checks after evaluating whether to send the continuation.
         const settled = first.waitForResponse(res => new URL(res.url()).searchParams.get('section') === 'checks');
         const afterReply = calls.length;
         releaseReply.resolve();
         await settled;
         const reads = calls.slice(afterReply).filter(call => call.device === 'original' && call.method === 'GET');
         assert.ok(reads.some(c => c.path === 'board/capabilities'));
         assert.ok(reads.some(c => c.path === 'execution-board' && c.query.root_task_id === parent && c.query.search === task));
         assert.ok(reads.some(c => c.path === taskPath && c.query.child_task_id === task));
         if (delivery !== 'original reply') assert.ok(calls.some(c => c.device === 'original' && c.path === decisionPath && c.query.child_task_id === task));
         if (change === 'question replaced') {
            await first.getByRole('button', { name: 'Grant rounds and resume' }).waitFor();
            assert.equal(await first.getByRole('textbox', { name: 'Answer', exact: true }).inputValue(), '+1');
         } else {
            await first.getByRole('button', { name: 'Cross-device takeover' }).click();
            if (change === 'product replaced') await first.locator('#takeover-evidence').getByText(replacement, { exact: false }).first().waitFor();
            else assert.equal(await first.getByRole('button', { name: 'Resume execution', exact: true }).count(), 0);
         }
         assert.equal(await first.getByText(/Decision receipt original-answer/).count(), 0);
         checkGrantWrites(calls, delivery === 'original reply' ? 1 : 2, 0);
         assert.deepEqual(errors, []);
      });
   }
}

for (const refreshing of [false, true]) {
   test('same binding grants rounds and resumes once' + (refreshing ? ' during a detail refresh' : ''), options, async t => {
      const { open, state, calls, errors } = await fixture(t, true);
      const page = await open('original');
      const held = Promise.withResolvers();
      const releaseReply = Promise.withResolvers();
      const refreshStarted = Promise.withResolvers();
      const releaseRefresh = Promise.withResolvers();
      state.answer = async ({ ok }) => {
         held.resolve();
         await releaseReply.promise;
         state.ask = false;
         state.recorded = true;
         return ok(recordedByOriginal);
      };
      state.resume = ({ ok }) => ok(applied);
      await grant(page);
      await held.promise;
      if (refreshing) {
         state.holdStatus = async () => {
            state.holdStatus = undefined;
            refreshStarted.resolve();
            await releaseRefresh.promise;
         };
         await refresh(page);
         await refreshStarted.promise;
      }
      const result = page.waitForResponse(res => new URL(res.url()).pathname === api + resumePath);
      releaseReply.resolve();
      await result;
      releaseRefresh.resolve();
      await page.getByText('Resume requested. Waiting for the run state to update.').waitFor();
      await page.getByText(/Decision receipt original-answer/).waitFor();
      checkGrantWrites(calls, 1, 1);
      assert.deepEqual(errors, []);
   });
}

test('a recorded prepared answer settles when the blocked run no longer offers resume', options, async t => {
   const { open, state, calls, errors } = await fixture(t, true);
   const page = await open('original');
   state.answer = ({ ok }) => {
      if (state.recorded) return ok(recordedByOriginal);
      state.ask = false;
      state.resumeAllowed = false;
      return ok({ ...applied, State: 'prepared' });
   };
   const pendingRead = page.waitForResponse(res => new URL(res.url()).pathname === api + decisionPath);
   await grant(page);
   await page.getByText('Submitted. Waiting for a decision receipt.').waitFor();
   assert.equal((await pendingRead).status(), 404);
   state.recorded = true;
   await page.getByText(/Decision receipt original-answer/).waitFor();
   await page.getByText('The answer is recorded for this question. The current run is still blocked.').waitFor();
   await page.getByText(/Resume was not sent/).waitFor();
   assert.equal(await page.getByText('Submitted. Waiting for a decision receipt.').count(), 0);
   checkGrantWrites(calls, 2, 0);
   assert.deepEqual(errors, []);
});
