import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';

const release = new URL('../release/', import.meta.url);
const playwright = process.env.ATO_BOARD_PLAYWRIGHT;
const origin = 'https://ato.invalid';
const mount = '/workbench/board/';
const task = 'task-fixture';
const run = 'run-fixture';

const preparedScenarios = ['prepared rejection', 'prepared answer', 'run switch', 'permission revoked', 'other entry recorded'];
const inputScenarios = ['unresolved input', 'input after completion', 'changed input', 'input conflict', 'input rejection'];
for (const scenario of ['original', 'refresh inputs', ...preparedScenarios, 'unresolved answer', 'unresolved resume', 'decision conflict', ...inputScenarios,
   ...['codex', 'claude', 'cursor', 'pi', 'dsh'].map(kind => 'worker ' + kind)]) {
   test('task controls in Chromium / ' + scenario, {
      skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to use Chromium',
   }, () => checkTaskControls(scenario));
}

async function checkTaskControls(scenario) {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
   try {
      const page = await browser.newPage({ locale: 'en-GB', viewport: { width: 1280, height: 900 } });
      page.setDefaultTimeout(6000);
      const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', mount + 'assets/');
      const writes = [];
      const occurrence = { version: 1, kind: 'answer', task_id: task, run_id: run, question_id: 'question', occurrence_id: 'occurrence' };
      let decisionReads = 0;
      let externalRevision = 0;
      let inputReads = 0;
      let inputsUnavailable = false;
      let holdInputWrite;
      const decision = { version: 1, receipt_id: 'decision', state: 'recorded', occurrence };
      let enabled = true;
      let state = 'blocked';
      let question = true;
      let runID = run;
      let permissionRevoked = false;
      let delayedDetail;
      let releaseDetail;
      let snapshot = 1;
      const currentOccurrence = () => runID === run ? occurrence : { ...occurrence, run_id: runID, occurrence_id: 'new-occurrence' };
      await page.route(origin + '/**', async (route) => {
         const req = route.request();
         const { pathname } = new URL(req.url());
         const ok = (data) => route.fulfill({ json: { schema_version: 1, ok: true, data } });
         const fail = (status, code) => route.fulfill({ status, json: { ok: false, error: { code } } });
         const control = { Task: { ID: task }, State: 'applied' };
         if (pathname.endsWith('/decisions/occurrence')) {
            decisionReads++;
            if (scenario === 'decision conflict' || scenario === 'prepared rejection') return fail(404, 'NOT_FOUND');
            return ok(decision);
         }
         if (req.method() === 'POST') {
            const body = req.postDataJSON();
            writes.push({ pathname, key: req.headers()['idempotency-key'], body });
            if (pathname.endsWith('/board/tasks')) return ok({ task_id: task });
            if (pathname.endsWith('/answer')) {
               if (scenario === 'decision conflict') {
                  return fail(409, 'DECISION_CONFLICT');
               }
               if (scenario === 'prepared rejection' && writes.length > 2) {
                  state = 'blocked';
                  question = true;
                  return fail(409, 'STALE_REQUEST');
               }
               question = scenario === 'prepared rejection';
               if (preparedScenarios.includes(scenario) && writes.length === 2) {
                  if (scenario === 'prepared rejection') { question = false; state = 'stopped'; }
                  if (scenario === 'prepared answer') delayedDetail = new Promise(resolve => { releaseDetail = resolve; });
                  if (scenario === 'run switch') { runID = 'run-replaced'; question = true; }
                  if (scenario === 'permission revoked') permissionRevoked = true;
                  snapshot++;
                  return ok({ ...control, State: 'prepared' });
               }
               if (scenario === 'unresolved answer' && writes.length === 2) return fail(409, 'REQUEST_UNRESOLVED');
               return ok({ ...control, Detail: { decision, answer_recorded_by_request: scenario !== 'other entry recorded' } });
            }
            if (pathname.endsWith('/stop')) state = 'stopped';
            if (pathname.endsWith('/resume')) {
               if (scenario === 'unresolved resume' && !writes.slice(0, -1).some(w => w.pathname.endsWith('/resume'))) {
                  return fail(409, 'REQUEST_UNRESOLVED');
               }
               state = 'running';
               runID = 'run-' + writes.length;
            }
            if (inputScenarios.includes(scenario) && pathname.endsWith('/inputs') && writes.length === 4) {
               if (scenario === 'input conflict') return fail(409, 'IDEMPOTENCY_CONFLICT');
               if (scenario === 'input rejection') return fail(409, 'INPUT_LIMIT');
               if (scenario === 'input after completion') state = 'completed';
               return fail(409, 'REQUEST_UNRESOLVED');
            }
            if (scenario === 'refresh inputs' && pathname.endsWith('/inputs')) {
               if (holdInputWrite) {
                  await holdInputWrite;
                  return fail(409, 'REQUEST_UNRESOLVED');
               }
               externalRevision = 3;
               return ok({ TaskID: task, ID: 'draft', Revision: 3 });
            }
            if (pathname.endsWith('/inputs')) return ok({ TaskID: task, ID: 'input', Revision: 1 });
            return ok(control);
         }
         if (pathname.endsWith('/board/capabilities')) {
            const allowed = enabled && !permissionRevoked;
            return ok({ can_act: allowed, can_control: allowed, can_answer: allowed, can_submit: allowed });
         }
         if (pathname.endsWith('/execution-board')) {
            const card = { task_id: task, root_task_id: task, run_id: runID, title: 'Browser fixture', kind: 'standalone',
               raw_status: state, display_phase: question ? 'needs_input' : state === 'completed' ? 'passed' : state,
               assigned_to_me: question, can_resume_after_answer: question && enabled,
               questions: question ? [{ question_id: 'question', occurrence_id: currentOccurrence().occurrence_id }] : [],
               allowed_actions: enabled && state !== 'completed'
                  ? question ? ['answer', 'stop', 'input_add'] : state === 'stopped' ? ['resume'] : ['resume', 'stop', 'input_add'] : ['inspect'] };
            return ok({ groups: [{ root: card, members: [], summary: {} }], filters: {}, assigned_count: Number(question && enabled), snapshot_sequence: snapshot });
         }
         if (pathname.endsWith('/repositories')) return ok({ repositories: [{ alias: 'demo' }] });
         if (pathname.endsWith('/inbox')) return ok({ task_id: task, requests: [
            { request_id: 'question', task_id: task, question: 'Round 1 of 1. Latest review has 2 findings.', kind: 'review_budget', occurrence: currentOccurrence() },
         ] });
         if (pathname.endsWith('/inputs')) {
            inputReads++;
            if (inputsUnavailable) return fail(503, 'TEMPORARY_UNAVAILABLE');
            return ok({ task_id: task, stored_revision: externalRevision, inputs: externalRevision ? [
               { id: 'new', revision: 1, actor: 'fixture', origin: 'cli', text: 'Added externally', timestamp: 1700000000 },
               ...(externalRevision > 1 ? [{ id: 'later', revision: 2, actor: 'fixture', origin: 'cli', text: 'Added after outage', timestamp: 1700000001 }] : []),
               ...(externalRevision > 2 ? [{ id: 'draft', revision: 3, actor: 'fixture', origin: 'cli', text: 'Keep this draft', timestamp: 1700000002 }] : []),
            ] : [] });
         }
         if (pathname.endsWith('/trace')) return ok({ task_id: task, run_id: runID, trace_version: 1, source_instance: 'fixture', events: [] });
         if (pathname.endsWith('/activity/stream')) return route.fulfill({ status: 503, body: '' });
         if (pathname.endsWith('/activity')) return ok({ summary: { status: state, current_action: 'Review fixture', review_trend: [] }, events: [], has_more: false });
         if (pathname.includes('/api/')) {
            if (pathname.endsWith('/tasks/' + task)) {
               if (permissionRevoked) return fail(403, 'FORBIDDEN');
               if (delayedDetail) await delayedDetail;
               if (externalRevision) return ok({ task_id: task, run_id: runID, status: state, role: 'standalone', input: { stored_revision: externalRevision } });
            }
            return ok({ task_id: task, run_id: runID, status: state, role: 'standalone' });
         }
         if (pathname.startsWith(mount + 'assets/')) return route.fulfill({ path: fileURLToPath(new URL(pathname.slice(mount.length), release)) });
         const flags = ['actions', 'submit'].map((key) => '<meta name="ato-board-' + key + '" content="' + enabled + '">').join('');
         return route.fulfill({ contentType: 'text/html', body: html.replace('</head>', flags + '</head>') });
      });
      const button = (name) => page.getByRole('button', { name, exact: true });
      await page.goto(origin + mount);
      await button('Create task').click();
      const drawer = page.getByRole('dialog', { name: 'Create task' });
      const worker = drawer.getByLabel('Worker provider', { exact: true });
      assert.equal(await worker.inputValue(), 'codex');
      if (scenario.startsWith('worker ')) await worker.selectOption(scenario.slice('worker '.length));
      await drawer.getByLabel('Repository alias').selectOption('demo');
      await drawer.getByLabel('Task objective').fill('Repair fixture');
      await drawer.getByLabel('Authorized changes').fill('Fixture files only');
      await drawer.getByLabel('Manual acceptance criterion').fill('Inspect fixture');
      await drawer.getByLabel('Review mode').selectOption('panel');
      const rounds = drawer.getByRole('spinbutton');
      assert.equal(await rounds.inputValue(), '10');
      await drawer.getByRole('button', { name: 'Deep · 5' }).click();
      assert.equal(await rounds.inputValue(), '5');
      await rounds.fill('3');
      await drawer.getByRole('button', { name: 'Create task' }).click();
      await page.waitForURL('**/tasks/' + task);
      assert.equal(writes[0].body.spec.reviewer.max_review_rounds, 3);
      assert.equal(writes[0].body.spec.reviewer.members.length, 2);
      assert.equal(writes[0].body.repo, 'demo');
      assert.equal(writes[0].body.spec.worker_contract.agent.kind,
         scenario.startsWith('worker ') ? scenario.slice('worker '.length) : 'codex');
      assert.deepEqual(writes[0].body.spec.reviewer.members.map(member => member.agent.kind), ['codex', 'claude']);
      if (scenario.startsWith('worker ')) return;
      await page.getByText('Round 1 of 1. Latest review has 2 findings.').waitFor();
      await button('Stop rework').waitFor();
      if (scenario === 'refresh inputs') {
         await page.getByText('No input revisions').waitFor();
         const draft = page.getByRole('textbox', { name: 'Additional task input' });
         await draft.fill('Keep this draft');
         const previous = inputReads;
         externalRevision = 1;
         const updated = page.waitForResponse(res => res.url().includes('/tasks/' + task) && new URL(res.url()).pathname.endsWith('/tasks/' + task));
         await button('Refresh task status').click();
         assert.equal((await (await updated).json()).data.input.stored_revision, 1);
         await page.getByText('Added externally').waitFor();
         assert.ok(inputReads > previous, 'status returned revision 1, but the input page was never refreshed');
         assert.equal(await page.getByText('Added externally').count(), 1);
         assert.equal(await draft.inputValue(), 'Keep this draft');
         externalRevision = 2;
         inputsUnavailable = true;
         await button('Refresh task status').click();
         const readError = page.getByText('The workbench could not complete the request.');
         await readError.waitFor();
         assert.equal(await draft.inputValue(), 'Keep this draft');
         inputsUnavailable = false;
         await button('Refresh task status').click();
         await page.getByText('Added after outage').waitFor();
         await readError.waitFor({ state: 'hidden' });
         assert.equal(await draft.inputValue(), 'Keep this draft');
         let releaseWrite;
         holdInputWrite = new Promise(resolve => { releaseWrite = resolve; });
         const submission = page.waitForRequest(req => req.method() === 'POST' && req.url().endsWith('/inputs'));
         await button('Append input').click();
         await submission;
         const refreshedInputs = page.waitForResponse(res => res.request().method() === 'GET' && new URL(res.url()).pathname.endsWith('/inputs'));
         await button('Refresh task status').click();
         await refreshedInputs;
         releaseWrite();
         holdInputWrite = undefined;
         assert.equal(await draft.inputValue(), 'Keep this draft');
         await button('Retry original request').click();
         await page.getByText('Keep this draft', { exact: true }).waitFor();
         const inputWrites = writes.filter(w => w.pathname.endsWith('/inputs'));
         assert.equal(inputWrites.length, 2);
         assert.equal(inputWrites[0].key, inputWrites[1].key);
         assert.deepEqual(inputWrites[0].body, inputWrites[1].body);
         return;
      }
      await page.getByRole('textbox', { name: 'Answer', exact: true }).fill('+2');
      const resume = ['prepared answer', 'unresolved answer', 'unresolved resume'].includes(scenario)
         ? page.waitForResponse(res => res.url().endsWith('/resume') && res.ok(), { timeout: 7000 }).catch(() => null)
         : undefined;
      const reload = scenario === 'decision conflict'
         ? page.waitForResponse(res => res.url().includes('/execution-board'))
         : undefined;
      await button('Grant rounds and resume').click();
      await reload;
      if (scenario === 'prepared rejection') {
         const retry = button('Retry original request');
         await retry.waitFor();
         await page.waitForFunction(() => [...document.querySelectorAll('button')].some(el => el.textContent === 'Retry original request' && !el.disabled));
         const lookup = page.waitForResponse(res => res.url().includes('/decisions/occurrence'));
         await retry.click();
         assert.equal((await lookup).status(), 404);
         const answer = page.getByRole('textbox', { name: 'Answer', exact: true });
         await answer.waitFor();
         await page.getByText('The answer request expired. Your draft is still available.').waitFor();
         assert.equal(await answer.inputValue(), '+2');
         const answers = writes.filter(w => w.pathname.endsWith('/answer'));
         assert.equal(answers.length, 2, 'explicit retry should replay the admitted request to surface its terminal rejection');
         assert.equal(answers[0].key, answers[1].key);
         assert.deepEqual(answers[0].body, answers[1].body);
         assert.equal(writes.filter(w => w.pathname.endsWith('/resume')).length, 0);
         return;
      }
      if (scenario === 'decision conflict') {
         const answer = page.getByRole('textbox', { name: 'Answer', exact: true });
         await page.getByRole('button', { name: /^(Confirm again|Grant rounds and resume)$/ }).waitFor();
         assert.equal(await answer.inputValue(), '+2');
         await page.waitForFunction(() => [...document.querySelectorAll('button')].some(el => el.textContent === 'Confirm again' && !el.disabled));
         assert.ok(decisionReads > 0);
         assert.equal(writes.length, 2);
         return;
      }
      if (scenario === 'run switch') {
         const answer = page.getByRole('textbox', { name: 'Answer', exact: true });
         await page.waitForFunction(() => document.querySelector('textarea[aria-label="Answer"]')?.value === '+1');
         assert.equal(await answer.inputValue(), '+1');
         assert.equal(writes.length, 2);
         assert.equal(decisionReads, 0);
         return;
      }
      if (scenario === 'permission revoked') {
         await page.getByText('Sign in or check your workbench permissions.', { exact: true }).waitFor();
         assert.equal(writes.length, 2);
         assert.equal(decisionReads, 0);
         return;
      }
      if (scenario === 'other entry recorded') {
         await page.getByText(/^The decision was already recorded by another request/).waitFor();
         assert.ok(decisionReads > 0);
         assert.equal(writes[1].key, writes[2].key);
         assert.equal(writes.length, 3);
         return;
      }
      if (scenario === 'prepared answer') {
         await button('Retry original request').waitFor();
         assert.equal(await button('Retry original request').isDisabled(), true);
         assert.equal(writes.length, 2);
         releaseDetail();
      }
      if (resume) {
         assert.ok((await resume)?.ok(), 'expected a resume after confirmed answer');
         assert.ok(decisionReads > 0, 'expected a decision lookup before replay');
         const answers = writes.filter(w => w.pathname.endsWith('/answer'));
         const resumes = writes.filter(w => w.pathname.endsWith('/resume'));
         assert.ok(answers.length >= 2);
         assert.ok(answers.every(w => w.key === answers[0].key && w.body.answer === '+2'));
         assert.notEqual(resumes[0].key, answers[0].key);
         assert.deepEqual(resumes[0].body.expected_binding, { run_id: run, generation: null, control_epoch: null, only_if_blocked: true });
         if (scenario === 'unresolved resume') {
            assert.equal(resumes.length, 2);
            assert.equal(resumes[0].key, resumes[1].key);
            assert.deepEqual(resumes[0].body, resumes[1].body);
         }
         return;
      }
      await button('Stop task').waitFor();
      assert.equal(writes[1].body.answer, '+2');
      assert.deepEqual(writes[2].body.expected_binding, { run_id: run, generation: null, control_epoch: null, only_if_blocked: true });
      const input = page.getByRole('textbox', { name: 'Additional task input' });
      await input.waitFor();
      await button('Additional task input').click();
      assert.equal(await input.evaluate((el) => el === document.activeElement), true);
      await input.fill('Check the fixture again');
      await button('Append input').click();
      if (['unresolved input', 'input after completion', 'changed input'].includes(scenario)) {
         await page.getByText(/^The input may already be stored/).waitFor();
         await button('Refresh task status').click();
         if (scenario === 'changed input') {
            await input.fill('A distinct input');
            await button('Append input').click();
            await page.waitForFunction(() => document.querySelector('textarea[id^="input-"]')?.value === '');
            assert.notEqual(writes[3].key, writes[4].key);
            assert.equal(writes[4].body.text, 'A distinct input');
            return;
         }
         if (scenario === 'input after completion') {
            await page.waitForFunction(() => document.querySelector('textarea[id^="input-"]')?.readOnly);
            assert.equal(await button('Append input').count(), 0);
         }
         await button('Retry original request').click();
         await page.getByText('Stored input revision 1', { exact: true }).waitFor();
         if (scenario === 'unresolved input') {
            assert.equal(await input.inputValue(), '');
         } else {
            assert.equal(await input.count(), 0);
         }
         assert.deepEqual(writes[3].body, writes[4].body);
         assert.equal(writes[3].key, writes[4].key, 'unresolved request requires the original key');
         return;
      }
      if (scenario === 'input conflict' || scenario === 'input rejection') {
         if (scenario === 'input conflict') {
            await page.getByRole('alert').filter({ hasText: 'conflicted with the current state' }).waitFor();
            await button('Confirm again').click();
         } else {
            await page.getByText('The input was rejected (INPUT_LIMIT).', { exact: true }).waitFor();
            assert.equal(await button('Confirm again').count(), 0);
            assert.equal(await button('Retry original request').count(), 0);
            assert.equal(await button('Append input').isDisabled(), true);
            await input.fill('Different input after rejection');
            await button('Append input').click();
         }
         await page.waitForFunction(() => document.querySelector('textarea[id^="input-"]')?.value === '');
         if (scenario === 'input conflict') assert.deepEqual(writes[3].body, writes[4].body);
         else assert.equal(writes[4].body.text, 'Different input after rejection');
         assert.notEqual(writes[3].key, writes[4].key);
         return;
      }
      await page.waitForFunction(() => document.querySelector('textarea[id^="input-"]')?.value === '');
      assert.equal(writes.at(-1).body.text, 'Check the fixture again');
      await button('Stop task').click();
      await button('Resume execution').click();
      await button('Stop task').waitFor();
      assert.deepEqual(writes.slice(-2).map((w) => w.pathname.split('/').pop()), ['stop', 'resume']);
      assert.ok(writes.every((w) => w.key));
      assert.equal(new Set(writes.map((w) => w.key)).size, writes.length);

      enabled = false;
      await page.reload();
      await page.getByText('Read-only access').waitFor();
      assert.equal(await button('Stop task').count(), 0);
      assert.equal(await button('Append input').count(), 0);
      await page.goto(origin + mount);
      await page.getByText('Browser fixture').first().waitFor();
      assert.equal(await button('Create task').count(), 0);
   } finally {
      await browser.close();
   }
}
