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

const preparedScenarios = ['session replay', 'prepared rejection', 'prepared answer', 'prepared outage', 'run switch', 'permission revoked', 'other entry recorded'];
const refreshScenarios = ['refresh inputs', 'refresh waiting', 'refresh reviewing', 'refresh run change', 'refresh revoked'];
const inputScenarios = ['unresolved input', 'input after completion', 'changed input', 'input conflict', 'input rejection'];
const answerDowngradeScenarios = ['automatic answer downgrade', 'manual answer downgrade'];

test('member input retry survives an unavailable board and is retired on permission loss', {
   skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to use Chromium',
}, async (t) => {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', mount + 'assets/')
      .replace('</head>', '<meta name="ato-board-session" content="same-login"><meta name="ato-board-actions" content="true"></head>');
   const source = 'desk';
   const root = { task_id: 'task-parent', root_task_id: 'task-parent', task_source: source, kind: 'parent', title: 'Fixture parent',
      raw_status: 'running', display_phase: 'running', generation: 1, allowed_actions: ['inspect'] };
   const states = [
      ['blocked', 'awaiting_review_budget', 'blocked', 'Blocked / failed'],
      ['waiting_input', 'awaiting_review_budget', 'needs_input', 'Needs an answer'],
      ['running', 'reviewing', 'verifying', 'Verifying / reviewing'],
   ];
   for (const [status, review, phase, phaseLabel] of states) for (const expanded of [false, true]) {
      await t.test(status + (expanded ? ' / parent' : ' / direct'), async (t) => {
         const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
         t.after(() => browser.close());
         const context = await browser.newContext({ locale: 'en-GB' });
         const page = await context.newPage();
         page.setDefaultTimeout(6000);
         const keys = [], stored = new Map();
         let available = true, permitted = true, snapshot = 1, runID = run;
         const waitingForBudget = review === 'awaiting_review_budget';
         await context.route(origin + '/**', async (route) => {
            const req = route.request();
            const url = new URL(req.url());
            const path = url.pathname;
            if (path.startsWith(mount + 'assets/')) {
               return route.fulfill({ path: fileURLToPath(new URL(path.slice(mount.length), release)) });
            }
            if (!path.includes('/api/')) return route.fulfill({ contentType: 'text/html', body: html });
            const session = req.headers()['ato-board-session'] ?? url.searchParams.get('board_session');
            const headers = { 'ATO-Board-Session': 'same-login' };
            const ok = (data) => route.fulfill({ headers, json: { schema_version: 1, ok: true, data } });
            const fail = (status, code) => route.fulfill({ headers, status, json: { ok: false, error: { code } } });
            if (session !== 'same-login') return fail(401, 'AUTH_REQUIRED');
            if (path.endsWith('/board/capabilities')) {
               return ok({ can_act: permitted, can_control: permitted, can_answer: false, can_submit: false, task_sources: [source] });
            }
            const member = { ...root, task_id: task, kind: 'child', title: permitted ? 'Fixture member' : 'Read-only member',
               run_id: runID, generation: 3, review, raw_status: status, display_phase: phase,
               allowed_actions: permitted ? ['inspect', 'input_add'] : ['inspect'] };
            if (path.endsWith('/execution-board')) {
               if (!available) return fail(503, 'TEMPORARY_UNAVAILABLE');
               return ok({ sources: [source], groups: [{ root, members: [member], summary: { child_count: 1, passed: 0 } }],
                  filters: {}, assigned_count: 0, snapshot_sequence: snapshot });
            }
            const { task_id } = url.searchParams.get('child_task_id') === task ? member : root;
            const binding = { task_id, task_source: source };
            if (path.endsWith('/inputs') && req.method() === 'POST') {
               assert.ok(path.endsWith('/tasks/' + root.task_id + '/inputs'));
               assert.deepEqual(req.postDataJSON(), { child_task_id: task, text: 'same input' });
               const key = req.headers()['idempotency-key'];
               assert.ok(key);
               keys.push(key);
               if (!permitted) return fail(403, 'FORBIDDEN');
               if (stored.has(key)) return ok(stored.get(key));
               stored.set(key, { TaskID: task, ID: 'input-' + stored.size, Revision: stored.size + 1 });
               return fail(409, 'REQUEST_UNRESOLVED');
            }
            if (path.endsWith('/inputs')) return ok({ ...binding, inputs: [], stored_revision: task_id === task ? stored.size : 0 });
            if (path.endsWith('/activity/stream')) return fail(503, 'TEMPORARY_UNAVAILABLE');
            if (path.endsWith('/activity')) return ok({ ...binding, events: [], has_more: false, summary: { status, review_trend: [] } });
            if (path.endsWith('/trace')) return ok({ ...binding, run_id: runID, trace_version: 1, generation: member.generation, events: [] });
            if (path.endsWith('/tasks/' + root.task_id)) {
               if (task_id === root.task_id) return ok({ ...binding, role: 'parent', status: 'running', generation: root.generation });
               return ok({ ...binding, role: 'child', parent_task_id: root.task_id, run_id: runID, generation: member.generation,
                  child_key: member.title, status, pending_current: true, pending_restricted: waitingForBudget,
                  ...(waitingForBudget ? { reason: 'REVIEW_CHANGES_REQUESTED' } : { pending: [] }),
                  explanation: { review, evidence: { source: 'local_task', run_id: runID, at: 1700000000 } } });
            }
            return fail(404, 'NOT_FOUND');
         });
         await page.goto(origin + mount + 'tasks/' + root.task_id + (expanded ? '' : '/' + task) + '?source=' + source);
         const button = (name) => page.getByRole('button', { name, exact: true });
         if (expanded) await button('Frozen instructions and input revisions').click();
         await page.getByText(phaseLabel, { exact: true }).first().waitFor();
         const draft = page.getByRole('textbox', { name: 'Additional task input', exact: true });
         const uncertain = page.getByText(/^The input may already be stored/);
         const refresh = () => { snapshot++; return button('Refresh').click(); };
         const retry = button('Retry original request');
         async function uncertainInput() {
            await draft.fill('same input');
            await button('Append input').click();
            await uncertain.waitFor();
         }
         async function outageRecovery() {
            const sent = keys.length;
            available = false;
            await refresh();
            await page.getByText(/Unavailable.*Current board summary/).waitFor();
            await draft.waitFor({ state: 'detached' });
            await retry.waitFor({ state: 'detached' });
            await uncertain.waitFor({ state: 'detached' });
            assert.equal(keys.length, sent);

            available = true;
            await refresh();
            await retry.waitFor();
            assert.equal(await draft.inputValue(), 'same input');
         }
         await uncertainInput();
         await outageRecovery();
         await retry.click();
         await page.getByText('Stored input revision 1', { exact: true }).waitFor();
         assert.deepEqual(keys, [keys[0], keys[0]]);
         assert.equal(stored.size, 1);

         await uncertainInput();
         await outageRecovery();
         permitted = false;
         await refresh();
         await page.getByText('Read-only member', { exact: true }).first().waitFor();
         await draft.waitFor({ state: 'detached' });
         await retry.waitFor({ state: 'detached' });
         await uncertain.waitFor({ state: 'detached' });
         permitted = true;
         await refresh();
         if (expanded) await page.getByText('Fixture member', { exact: true }).first().waitFor();
         await draft.waitFor();
         assert.equal(await draft.inputValue(), '');
         assert.equal(await retry.count(), 0);
         assert.equal(await uncertain.count(), 0);
         assert.equal(keys.length, 3);

         await uncertainInput();
         runID = 'run-replacement';
         await refresh();
         await uncertain.waitFor({ state: 'detached' });
         await draft.waitFor();
         assert.equal(await draft.inputValue(), '');
         assert.equal(await retry.count(), 0);
         assert.equal(keys.length, 4);
      });
   }
});

for (const scenario of ['original', ...refreshScenarios, 'session draft', 'session tab', 'activity 404', 'activity missing', 'activity 401', 'activity 403', ...preparedScenarios, 'unresolved answer', 'unresolved resume', 'decision conflict', ...inputScenarios,
   ...answerDowngradeScenarios,
   ...['codex', 'claude', 'cursor', 'pi', 'dsh'].map(kind => 'worker ' + kind)]) {
   test('task controls in Chromium / ' + scenario, {
      skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to use Chromium',
   }, () => checkTaskControls(scenario));
}

async function checkTaskControls(scenario) {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
   try {
      const context = await browser.newContext({ locale: 'en-GB', viewport: { width: 1280, height: 900 } });
      const page = await context.newPage();
      page.setDefaultTimeout(6000);
      const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', mount + 'assets/');
      const writes = [];
      const occurrence = { version: 1, kind: 'answer', task_id: task, run_id: run, question_id: 'question', occurrence_id: 'occurrence' };
      let decisionReads = 0;
      let externalRevision = 0;
      let inputReads = 0;
      let inputsUnavailable = false;
      let holdInputWrite;
      const answerDowngrade = answerDowngradeScenarios.includes(scenario);
      let answerAllowed = true;
      const decision = { version: 1, receipt_id: answerDowngrade ? 'private-receipt' : 'decision', state: 'recorded', occurrence };
      let enabled = true;
      let state = 'blocked';
      let question = true;
      let runID = run;
      let permissionRevoked = false;
      let detailUnavailable = false;
      let delayedDetail;
      let releaseDetail;
      const sessionCase = scenario.startsWith('session ');
      const bound = sessionCase || answerDowngrade || preparedScenarios.includes(scenario) || scenario.startsWith('refresh ') ||
         ['decision conflict', 'unresolved answer', 'unresolved resume'].includes(scenario);
      let binding = 'page-a';
      let staleRequests = 0;
      let missingActivity = false;
      let restored = false;
      const activityDenial = Promise.withResolvers();
      let snapshot = 1;
      const currentOccurrence = () => runID === run ? occurrence : { ...occurrence, run_id: runID, occurrence_id: 'new-occurrence' };
      await context.route(origin + '/**', async (route) => {
         const req = route.request();
         const { pathname } = new URL(req.url());
         const headers = bound ? { 'ATO-Board-Session': binding } : {};
         if (bound && pathname.includes('/api/')) {
            const expected = req.headers()['ato-board-session'] ?? new URL(req.url()).searchParams.get('board_session');
            if (expected !== binding) {
               staleRequests++;
               return route.fulfill({ status: 401, json: { ok: false, error: { code: 'AUTH_REQUIRED' } } });
            }
         }
         const ok = (data) => route.fulfill({ headers, json: { schema_version: 1, ok: true, data } });
         const fail = (status, code) => route.fulfill({ status, json: { ok: false, error: { code } } });
         const control = { Task: { ID: task }, State: 'applied' };
         if (answerDowngrade && pathname.endsWith('/board/capabilities')) {
            return ok({ can_act: true, can_control: true, can_submit: true, can_answer: answerAllowed });
         }
         if (pathname.endsWith('/decisions/occurrence')) {
            decisionReads++;
            if (!answerAllowed) return fail(403, 'FORBIDDEN');
            if (scenario === 'decision conflict' || scenario === 'prepared rejection') return fail(404, 'NOT_FOUND');
            return ok(decision);
         }
         if (req.method() === 'POST') {
            const body = req.postDataJSON();
            writes.push({ pathname, key: req.headers()['idempotency-key'], body });
            if (pathname.endsWith('/board/tasks')) return ok({ task_id: task });
            if (pathname.endsWith('/answer')) {
               if (answerDowngrade || scenario === 'decision conflict') {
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
                  if (scenario === 'prepared outage') detailUnavailable = true;
                  if (scenario === 'run switch') { runID = 'run-replaced'; question = true; }
                  if (scenario === 'session replay') binding = 'page-b';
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
            if (scenario.startsWith('refresh ') && pathname.endsWith('/inputs')) {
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
               questions: question && answerAllowed ? [{ question_id: 'question', occurrence_id: currentOccurrence().occurrence_id }] : [],
               allowed_actions: enabled && state !== 'completed'
                  ? question ? ['answer', 'stop', 'input_add'] : state === 'stopped' ? ['resume'] : ['resume', 'stop', 'input_add'] : ['inspect'] };
            return ok({ groups: [{ root: card, members: [], summary: {} }], filters: {}, assigned_count: Number(question && enabled), snapshot_sequence: snapshot });
         }
         if (pathname.endsWith('/repositories')) return ok({ repositories: [{ alias: 'demo' }] });
         if (!answerAllowed && pathname.endsWith('/inbox')) return fail(403, 'FORBIDDEN');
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
         if (pathname.endsWith('/activity') && scenario.startsWith('activity ')) {
            if (restored) return ok({ task_id: task, summary: { status: state, current_action: 'Fresh activity', review_trend: [] }, events: [], has_more: false });
            const status = await activityDenial.promise;
            missingActivity = status === 404;
            return fail(status, status === 401 ? 'AUTH_REQUIRED' : 'FORBIDDEN');
         }
         if (pathname.endsWith('/activity')) return ok({ summary: { status: state, current_action: 'Review fixture', review_trend: [] }, events: [], has_more: false });
         if (pathname.includes('/api/')) {
            if (pathname.endsWith('/tasks/' + task)) {
               if (missingActivity && scenario === 'activity 404') return fail(404, 'NOT_FOUND');
               if (permissionRevoked) return fail(403, 'FORBIDDEN');
               if (detailUnavailable) return fail(503, 'TEMPORARY_UNAVAILABLE');
               if (delayedDetail) await delayedDetail;
               if (scenario === 'refresh reviewing' && state === 'running') {
                  return ok({ task_id: task, run_id: runID, status: state, role: 'standalone', input: { stored_revision: externalRevision },
                     pending_current: true, review_state: 'reviewing', pending: [],
                     explanation: { evidence: { source: 'local_task', run_id: runID, at: 1700000000 }, review: 'reviewing' } });
               }
               if (answerDowngrade || (scenario.startsWith('refresh ') && scenario !== 'refresh inputs') || scenario.startsWith('activity ') || preparedScenarios.includes(scenario) || ['decision conflict', 'unresolved answer', 'unresolved resume'].includes(scenario)) {
                  const reason = 'REVIEW_CHANGES_REQUESTED';
                  return ok({ task_id: task, run_id: runID, status: state, role: 'standalone', input: { stored_revision: externalRevision },
                     reason, pending_current: true, review_state: question ? 'awaiting_review_budget' : undefined,
                     explanation: { evidence: { source: 'local_task', run_id: runID, at: 1700000000 }, reason_code: reason },
                     pending_restricted: answerAllowed ? undefined : true,
                     pending: answerAllowed ? question ? [{ request_id: 'question', task_id: task, kind: 'review_budget', reason, occurrence: currentOccurrence() }] : [] : undefined });
               }
               if (externalRevision) return ok({ task_id: task, run_id: runID, status: state, role: 'standalone', input: { stored_revision: externalRevision } });
            }
            return ok({ task_id: task, run_id: runID, status: state, role: 'standalone' });
         }
         if (pathname.startsWith(mount + 'assets/')) return route.fulfill({ path: fileURLToPath(new URL(pathname.slice(mount.length), release)) });
         const sessionMeta = bound ? '<meta name="ato-board-session" content="' + binding + '">' : '';
         const flags = sessionMeta + ['actions', 'submit'].map((key) => '<meta name="ato-board-' + key + '" content="' + enabled + '">').join('');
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
      if (answerDowngrade) {
         const draft = page.getByRole('textbox', { name: 'Answer', exact: true });
         const receipt = page.getByText(/private-receipt/);
         await draft.fill('+2');
         await button('Grant rounds and resume').click();
         await receipt.waitFor();
         assert.equal(await draft.inputValue(), '+2');
         const refreshPermission = async () => {
            if (scenario === 'manual answer downgrade') return button('Refresh').click();
            await page.evaluate(() => {
               window.dispatchEvent(new Event('focus'));
               document.dispatchEvent(new Event('visibilitychange'));
            });
         };
         answerAllowed = false;
         await refreshPermission();
         await receipt.waitFor({ state: 'detached' });
         await draft.waitFor({ state: 'detached' });
         answerAllowed = true;
         await refreshPermission();
         await draft.waitFor();
         assert.equal(await draft.inputValue(), '+1');
         assert.equal(await receipt.count(), 0);
         assert.equal(writes.filter(w => w.pathname.endsWith('/answer')).length, 1);
         return;
      }
      if (scenario.startsWith('activity ')) {
         const draft = page.getByRole('textbox', { name: 'Answer', exact: true });
         await draft.fill('+2');
         const missing = scenario === 'activity missing';
         const revoked = scenario === 'activity 404'
            ? page.waitForResponse(res => res.status() === 404 && new URL(res.url()).pathname.endsWith('/tasks/' + task))
            : undefined;
         activityDenial.resolve(missing ? 404 : Number(scenario.split(' ')[1]));
         if (missing) {
            await page.getByText('Activity is unavailable.', { exact: true }).waitFor();
            await draft.waitFor();
            assert.equal(await draft.inputValue(), '+1');
            assert.equal(writes.length, 1);
            return;
         }
         const denial = scenario === 'activity 404' ? 'This task or its evidence is inaccessible.' : 'Sign in or check your workbench permissions.';
         await page.getByText(denial, { exact: true }).waitFor();
         assert.equal(await draft.count(), 0);
         assert.equal(await button('Stop rework').count(), 0);
         assert.equal(await page.getByText('Round 1 of 1. Latest review has 2 findings.').count(), 0);
         if (scenario === 'activity 404') {
            await revoked;
            missingActivity = false;
            restored = true;
            await button('Refresh').click();
            await page.getByText('Fresh activity', { exact: true }).waitFor();
            assert.equal(await draft.inputValue(), '+1');
         }
         assert.equal(writes.length, 1);
         return;
      }
      if (sessionCase) {
         const draft = page.getByRole('textbox', { name: 'Answer', exact: true });
         await draft.fill('+2');
         await page.getByRole('textbox', { name: 'Additional task input' }).fill('Session A input');
         if (scenario === 'session tab') {
            const other = await context.newPage();
            binding = 'page-b';
            await other.goto(origin + mount + 'tasks/' + task);
            const otherAnswer = other.getByRole('textbox', { name: 'Answer', exact: true });
            assert.equal(await otherAnswer.inputValue({ timeout: 6000 }), '+1');
            assert.equal(await other.getByRole('textbox', { name: 'Additional task input' }).inputValue({ timeout: 6000 }), '');
         } else if (scenario === 'session draft') {
            binding = 'page-b';
            await button('Refresh task status').click();
         } else {
            await button('Grant rounds and resume').click();
         }
         await page.getByText('Sign in or check your workbench permissions.', { exact: true }).waitFor();
         assert.ok(staleRequests > 0);
         assert.equal(await draft.count(), 0);
         assert.equal(await page.getByRole('textbox', { name: 'Additional task input' }).count(), 0);
         assert.equal(decisionReads, 0);
         assert.equal(writes.length, scenario === 'session replay' ? 2 : 1);
         return;
      }
      if (scenario.startsWith('refresh ')) {
         if (scenario === 'refresh reviewing') { state = 'running'; question = false; }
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
         await button('Retry original request').waitFor();
         if (scenario === 'refresh run change' || scenario === 'refresh revoked') {
            permissionRevoked = scenario === 'refresh revoked';
            if (!permissionRevoked) runID = 'next-run';
            await button('Refresh task status').click();
            if (permissionRevoked) {
               await page.getByText('Sign in or check your workbench permissions.', { exact: true }).waitFor();
               assert.equal(await draft.count(), 0);
            } else {
               await button('Append input').waitFor();
               assert.equal(await draft.inputValue(), '');
            }
            assert.equal(await button('Retry original request').count(), 0);
            assert.equal(writes.filter(w => w.pathname.endsWith('/inputs')).length, 1);
            return;
         }
         await button('Refresh task status').click();
         await button('Retry original request').click();
         await page.getByText('Keep this draft', { exact: true }).waitFor();
         const inputWrites = writes.filter(w => w.pathname.endsWith('/inputs'));
         assert.equal(inputWrites.length, 2);
         assert.equal(inputWrites[0].key, inputWrites[1].key);
         assert.deepEqual(inputWrites[0].body, inputWrites[1].body);
         return;
      }
      await page.getByRole('textbox', { name: 'Answer', exact: true }).fill('+2');
      const resume = ['prepared answer', 'prepared outage', 'unresolved answer', 'unresolved resume'].includes(scenario)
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
      if (scenario === 'prepared outage') {
         await page.getByText('The workbench could not complete the request.', { exact: true }).waitFor();
         assert.equal(await button('Retry original request').isDisabled(), true);
         assert.equal(decisionReads, 0);
         assert.equal(writes.length, 2);
         detailUnavailable = false;
         await button('Refresh').click();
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
