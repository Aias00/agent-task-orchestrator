import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';

const playwright = process.env.ATO_BOARD_PLAYWRIGHT;
const options = { skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to use Chromium', timeout: 40_000 };
const origin = 'https://ato.invalid';
const base = '/workbench/board/';
const api = '/workbench/api/v1/';
const release = new URL('../release/', import.meta.url);
const parent = 'task-' + '1'.repeat(32);
const task = 'task-' + '2'.repeat(32);
const run = 'run-' + '3'.repeat(32);
const product = 'product-' + '4'.repeat(64);
const replacement = 'product-' + '5'.repeat(64);
const source = '6'.repeat(64);
const taskPath = 'tasks/' + parent;
const occurrence = { version: 1, kind: 'answer', task_id: task, generation: 2, run_id: run,
   question_id: 'budget', occurrence_id: 'occurrence-' + '7'.repeat(64) };
const answerPath = taskPath + '/questions/budget/answer';
const decisionPath = taskPath + '/decisions/' + occurrence.occurrence_id;
const time = Math.floor(Date.now() / 1000);
const decision = { version: 1, receipt_id: 'original-answer', state: 'recorded', occurrence, recorded_at: time };
const selection = origin + base + taskPath + '/' + task;
const eventRef = event => ({ task_id: task, run_id: run, source_instance: source, event_id: event });
const attempt = (id, number, state) => ({ attempt: number, dispatch_event_id: id, dispatch_state: state, selected_input_revision: 1,
   known_bytes: 0, groups: { contract_and_inputs: [], current_stage: [], historical_handoff: [] } });
const originalContext = { task_id: task, run_id: run, generation: 2, attempts: [attempt(8, 1, 'applied'), attempt(42, 2, 'open')], limit_bytes: 65536 };

async function fixture(t, ask = false) {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', base + 'assets/');
   const calls = [], errors = [];
   const state = { ask, product, snapshot: 1, context: originalContext, denyContext: false, reason: ask ? undefined : 'EXECUTION_UNKNOWN',
      occurrence, resumeAllowed: true, control: true, traceGeneration: 2, scope: true, live: true, recorded: false };
   const open = async (device, { write = true, resume = true } = {}) => {
      const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
      t.after(() => browser.close());
      const page = await browser.newPage({ locale: 'en-GB', viewport: { width: 390, height: 780 } });
      page.setDefaultTimeout(6000);
      page.on('pageerror', error => errors.push(String(error)));
      await page.route('**/*', async route => {
         const req = route.request();
         const url = new URL(req.url());
         if (url.origin !== origin) { errors.push('Unexpected origin'); return route.abort(); }
         if (url.pathname.startsWith(base + 'assets/')) return route.fulfill({ path: fileURLToPath(new URL(url.pathname.slice(base.length), release)) });
         if (url.pathname.startsWith(base)) return route.fulfill({ contentType: 'text/html', body: html.replace('</head>',
            '<meta name="ato-board-cluster" content="' + !state.embedded + '"><meta name="ato-board-actions" content="' + write + '"></head>') });
         if (!url.pathname.startsWith(api)) return route.abort();
         const path = url.pathname.slice(api.length);
         const query = Object.fromEntries(url.searchParams);
         const method = req.method();
         const body = req.postDataJSON();
         const key = req.headers()['idempotency-key'];
         const call = { device, path, query, method, body, key };
         calls.push(call);
         const ok = data => {
            if (path === taskPath && query.child_task_id === task) call.memberStatus = data;
            return route.fulfill({ json: { schema_version: 1, ok: true, data } });
         };
         const fail = (status, code) => route.fulfill({ status, json: { ok: false, error: { code } } });
         if (method !== 'GET') {
            if (path === taskPath + '/resume' && method === 'POST' && state.resume) return state.resume({ ok });
            if (path !== answerPath || method !== 'POST' || !state.answer) return fail(405, 'UNEXPECTED_WRITE');
            return state.answer({ device, ok, fail, key, body });
         }
         const allowed = write && state.scope;
         if (state.launchOnly && path === 'execution-board') return ok({ groups: [{
            root: { task_id: parent, root_task_id: parent, title: 'Remote launch', kind: 'standalone', node: 'test-node',
               display_phase: 'unknown', allowed_actions: ['inspect'] }, members: [], summary: {},
         }], snapshot_sequence: 1, filters: {}, assigned_count: 0 });
         if (state.launchOnly && path === taskPath) return ok({
            task_id: parent, role: 'standalone', status: 'dispatch_unknown', execution_node_id: 'test-node',
            commands: [
               { ID: 'launch-18', TaskID: parent, Sequence: 18, Kind: 'submit', State: 'dispatch_unknown', CreatedAt: new Date(time * 1000).toISOString() },
               { ID: 'foreign-launch', TaskID: task, Sequence: 19, Kind: 'submit', State: 'acknowledged' },
            ],
         });
         if (state.launchOnly && path.startsWith(taskPath + '/')) {
            if (path.endsWith('/activity/stream')) return route.fulfill({ contentType: 'text/event-stream', body: '' });
            return ok({ task_id: parent, inputs: [], stored_revision: 0 });
         }
         if (path === 'board/capabilities') return ok({ can_control: allowed && state.control, can_answer: allowed, can_act: allowed, can_submit: false });
         if (path === 'execution-board') return ok({ snapshot_sequence: state.snapshot, filters: {}, assigned_count: Number(state.ask),
            groups: [{ root: { task_id: parent, root_task_id: parent, kind: 'parent', display_phase: 'running' }, members: [{
               task_id: task, root_task_id: parent, kind: 'child', title: 'Remote member', node: 'test-node',
               raw_status: 'blocked', display_phase: 'blocked', run_id: run, generation: 2, product_id: state.product,
               reason: state.reason, assigned_to_me: state.ask, can_resume_after_answer: allowed && resume && state.resumeAllowed && state.ask,
               allowed_actions: state.ask ? ['answer', 'input_add'] : state.resumeAllowed ? ['resume', 'input_add'] : ['input_add'],
               questions: state.ask ? [{ question_id: 'budget', occurrence_id: state.occurrence.occurrence_id }] : [],
            }], summary: {} }] });
         if (path === 'nodes') {
            if (state.inventoryDenied) return fail(403, 'FORBIDDEN');
            const past = new Date((time - 3600) * 1000).toISOString();
            const fact = source => ({ source, state: 'passed', observed_at: past, expires_at: new Date((time + 500) * 1000).toISOString() });
            return ok({ nodes: [{ node_id: 'test-node', current: Boolean(state.embedded), ready: true, heartbeat_at: time - 3600, worker_diagnostics: {
               repositories: [{ alias: 'fixture', access: fact('local_repository') }], worktree_storage: fact('worktree_storage'),
               run_receipts: [task, parent].map((task_id, index) => ({ task_id, run_id: run, provider: 'codex', protocol: 'app_server',
                  kind: 'cli_login', event_id: 123 + index, fact: fact('worker_failure_receipt') })),
               workers: [{ provider: 'codex', protocol: 'app_server', selection: 'selected', measured_version: '1.2.3', cli_login: fact('worker_preflight') }],
            } }] });
         }
         if (path === taskPath && query.overview) return ok({ task_id: parent, children: [] });
         if (!path.startsWith(taskPath) || query.child_task_id !== task) return fail(404, 'NOT_FOUND');
         const question = { task_id: task, request_id: 'budget', question: 'Grant more review rounds?', kind: 'review_budget', occurrence: state.occurrence };
         if (path === taskPath && state.holdStatus) await state.holdStatus(device);
         if (path === taskPath) return ok({ task_id: task, parent_task_id: parent, role: 'child', repo: 'fixture',
            status: 'blocked', reason: state.reason, run_id: run, generation: 2, execution_node_id: 'test-node', pending: state.ask ? [question] : [],
            product: { run_id: run, product_id: state.product }, acceptance_occurrence: state.productOccurrence, acceptance: state.acceptance,
            recovery: { run_id: run, worker_event_id: 42 }, execution_uncertainty: state.reason === 'EXECUTION_UNKNOWN'
               ? { execution: 'unknown', event_id: 42, run_id: run, dispatch_kind: 'worker_dispatch_open' } : undefined,
            input: { stored_revision: 4, selected_revision: 1, native_offered_revision: 4, native_ack_revision: 3,
               covered_revision: 1, delivery_mode: state.live ? 'native' : 'batch_next_run', pending: true,
               native_delivery_state: state.live ? 'delivery_unknown' : undefined } });
         if (path === taskPath + '/trace') {
            const activity = (id, n, dispatch) => ({ id, run_id: run, kind: 'worker_protocol_activity', evidence_ref: eventRef(id), created_at: time,
               worker_activity: { phase: 'completed', transport: 'app_server', dispatch_id: dispatch, attempt: n } });
            return ok({ trace_version: 1, task_id: task, run_id: run, generation: state.traceGeneration, source: 'test-node',
               source_instance: source, observed_at: time, checkpoint_cursor: 'takeover-checkpoint',
               events: query.page_cursor ? [activity(52, 2, 42)] : [activity(12, 1, 8), activity(48, 2, 39)],
               execution_environment_ref: { section: 'execution', run_id: run, task_id: task, source_instance: source } });
         }
         if (path === taskPath + '/evidence') {
            if (query.section === 'context') {
               if (state.holdContext) return state.holdContext(ok);
               return state.denyContext ? fail(403, 'DENIED') : ok(state.context);
            }
            return ok({ task_id: task });
         }
         if (path === taskPath + '/inbox') return ok({ task_id: task, requests: state.ask ? [question] : [] });
         if (path === decisionPath) return state.recorded ? ok(state.questionReceipt ?? decision) : fail(404, 'NOT_FOUND');
         if (path === taskPath + '/inputs') return ok({ task_id: task, stored_revision: 4, inputs: [] });
         if (path === taskPath + '/surface') return ok({ task: { task_id: task, run_id: run, generation: 2,
            inputs: { stored_revision: 4, coverage: { run_id: run, generation: 2, product_id: replacement, revision: 3 } } },
            details: { input_receipts: [
               { stage: 'offered', revision: 4, event_id: 45, run_id: run, generation: 2, attempt: 2, dispatch_event_id: 42 },
               { stage: 'acknowledged', revision: 3, event_id: 31, run_id: run, generation: 2 },
               { stage: 'covered', revision: 3, event_id: 41, run_id: run, generation: 2, product_id: replacement },
               { stage: 'acknowledged', revision: 4, event_id: 99, run_id: run, generation: 1 },
            ] } });
         if (path.endsWith('/activity/stream')) return route.fulfill({ contentType: 'text/event-stream', body: '' });
         if (path.endsWith('/activity')) return ok({ task_id: task, events: [], summary: { run_id: run, status: 'stopped', review_trend: [] } });
         return fail(404, 'NOT_FOUND');
      });
      await page.goto(state.launchOnly ? origin + base + taskPath : selection);
      await page.getByRole('heading', { name: state.launchOnly ? 'Remote launch' : 'Remote member', exact: true }).waitFor();
      return page;
   };
   return { open, calls, state, errors };
}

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
   const env = panel.locator('summary').filter({ hasText: /Node snapshot stale/ });
   await env.click();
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
