import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';

const playwright = process.env.ATO_BOARD_PLAYWRIGHT;
const release = process.env.ATO_UNIFIED_BOARD_BUILD
   ? pathToFileURL(process.env.ATO_UNIFIED_BOARD_BUILD + '/')
   : new URL('../release/', import.meta.url);
const origin = 'https://ato.invalid';
const mount = '/workbench/board/';
const parent = 'task-root';
const task = 'task-first';
const source = 'team';
const session = 'unified-board-fixture';
const options = { skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to use Chromium', timeout: 30000 };

async function workbench(t, state, locale = 'en-GB') {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
   t.after(() => browser.close());
   const page = await browser.newPage({ locale, viewport: { width: 1440, height: 900 } });
   page.setDefaultTimeout(5000);
   const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', mount + 'assets/')
      .replace('</head>', '<meta name="ato-board-session" content="' + session + '"><meta name="ato-board-actions" content="true"></head>');
   const writes = [], reads = [], errors = [];
   page.on('pageerror', error => errors.push(error.message));
   await page.context().route('**/*', async route => {
      const req = route.request();
      const url = new URL(req.url());
      const path = url.pathname;
      if (url.origin !== origin) return route.abort();
      if (path.startsWith(mount + 'assets/')) {
         return route.fulfill({ path: fileURLToPath(new URL(path.slice(mount.length), release)) });
      }
      if (!path.includes('/api/')) return route.fulfill({ contentType: 'text/html', body: html });
      const headers = { 'ATO-Board-Session': session };
      const ok = data => route.fulfill({ headers, json: { schema_version: 1, ok: true, data } });
      const fail = (status, code) => route.fulfill({ headers, status, json: { ok: false, error: { code } } });
      if ((req.headers()['ato-board-session'] ?? url.searchParams.get('board_session')) !== session) return fail(401, 'AUTH_REQUIRED');
      if (req.method() !== 'GET') {
         writes.push({ path, body: req.postDataJSON(), key: req.headers()['idempotency-key'] });
         if (state.submit && path.endsWith('/board/tasks')) {
            return ok({ task_id: task, task_source: source, node_ref: source + ':east', request_id: writes.at(-1).key,
               intervention_destination: { destination: 'workbench', state: 'unsupported', reason: 'NO_ORIGIN_DESTINATION' } });
         }
         return fail(409, 'REQUEST_UNRESOLVED');
      }
      if (path.endsWith('/board/capabilities')) return ok({
         can_act: !state.readonly, can_answer: !state.readonly, can_control: !state.readonly,
         can_submit: Boolean(state.submit), task_sources: state.removed ? ['desk'] : ['desk', source],
      });
      if (path.endsWith('/repositories')) return ok({ repositories: [{ alias: 'local-demo' }] });
      const params = url.searchParams;
      const owner = params.get('source');
      reads.push({ path, params: Object.fromEntries(params) });
      const epoch = state.epoch ?? 1;
      const root = { task_source: source, task_id: parent, root_task_id: parent, title: 'Ship report',
         kind: 'parent', display_phase: 'blocked', raw_status: 'blocked', generation: 1 };
      const member = { ...root, task_id: task, kind: 'child', child_key: 'check', title: 'Inspect changes', node: 'east',
         review: 'awaiting_review_budget', responsible: 'human', reason: 'REVIEW_CHANGES_REQUESTED',
         assigned_to_me: true, needs_intervention: true };
      const waiting = { ...root, task_id: 'task-package', kind: 'child', title: 'Package report',
         display_phase: 'waiting_dependency', waiting_for: [{ upstream_key: 'check', upstream_task_id: task }] };
      const run = 'run-fixture';
      const job = { task_source: source, task_id: task, root_task_id: task, title: 'Controller job ' + epoch,
         run_id: run, generation: 1, control_epoch: epoch, kind: 'standalone', raw_status: 'running', display_phase: 'running',
         allowed_actions: state.readonly ? ['inspect'] : ['inspect', 'stop'], node: 'east' };
      const local = { ...job, task_source: 'desk', node: null, title: 'Local job' };
      const deliveries = [{ destination: 'workbench', state: 'unsupported', reason: 'NO_ORIGIN_DESTINATION' }];
      if (state.sent) deliveries.push({ destination: 'feishu', state: 'sent' });
      const notice = { task_id: task, generation: 1, run_id: null, event: 'blocked', deliveries };
      if (state.revoked && owner === source) return fail(403, 'FORBIDDEN');
      if (path.endsWith('/execution-board')) {
         const request = params.get('root_task_id');
         const offline = state.lost && owner === 'all';
         const groups = [
            { root: local, members: [], summary: {} },
            { root, members: [member, waiting], summary: { child_count: 2, passed: 0, waiting_on: member } },
            { root: job, members: [], summary: {} },
         ].filter(({ root }) => (owner === 'all' || (owner ?? 'desk') === root.task_source) &&
            (!offline || root.task_source === 'desk') && (!request || root.task_id === request) &&
            (!params.has('assigned_to_me') || root.kind === 'parent'));
         // A native read keeps the legacy wire format, even when the login has a registry.
         if (!owner) delete local.task_source;
         return ok({ groups, ...(owner && { sources: ['desk', source] }), assigned_count: Number(owner !== 'desk' && !offline),
            filters: { nodes: ['east'] }, node_sources: { east: [source] },
            partial: offline, source_errors: offline ? [{ task_source: source, code: 'NODE_UNAVAILABLE' }] : [],
            snapshot_sequence: offline ? 1 : epoch + 3, view_digest: offline ? 'lost' : 'view-' + epoch });
      }
      const child = params.get('child_task_id');
      const binding = { task_id: child ?? task, task_source: owner };
      if (path.endsWith('/tasks/' + parent) && child === task) return ok({ ...binding, role: 'child',
         parent_task_id: parent, status: 'blocked', generation: 1, intervention_notice: notice });
      if (path.endsWith('/tasks/' + task)) return ok({ ...binding, role: 'standalone', status: 'running', run_id: run, generation: 1 });
      if (path.endsWith('/inputs')) return ok({ ...binding, inputs: [] });
      if (path.endsWith('/trace')) return ok({ ...binding, run_id: run, trace_version: 1, events: [] });
      if (path.endsWith('/activity')) return ok({ ...binding, events: [], has_more: false, summary: { review_trend: [] } });
      return fail(503, 'SERVICE_UNAVAILABLE');
   });
   t.after(() => assert.deepEqual(errors, []));
   return { page, reads, writes };
}

test('mixed board follows the review child, dependencies and delivery fallback at its own source', options, async t => {
   const state = {};
   const { page, reads, writes } = await workbench(t, state);
   await page.goto(origin + mount + '?source=all');
   await page.getByText('Local job', { exact: false }).first().waitFor();
   await page.getByText('team / east ·', { exact: true }).first().waitFor();
   await page.getByText('Waiting for check', { exact: true }).first().waitFor();
   const blocker = page.getByRole('link', { name: /check needs a human decision.*Waiting for dependencies · 1/ });
   await blocker.waitFor();
   const href = new URL(await blocker.getAttribute('href'), origin);
   assert.equal(href.pathname, mount + 'tasks/' + parent + '/' + task);
   assert.deepEqual(Object.fromEntries(href.searchParams), { source, board_source: 'all' });
   await blocker.click();
   await page.getByText(/Push unavailable · No origin destination/).waitFor();
   await page.getByText(/Check this task in the workbench/).waitFor();
   assert.ok(reads.some(row => row.path.endsWith('/tasks/' + parent) && row.params.child_task_id === task && row.params.source === source));
   state.sent = true;
   await page.keyboard.press('r');
   await page.getByText(/Feishu · Delivery confirmed/).waitFor();
   assert.equal(await page.getByText(/Check this task in the workbench/).count(), 0);
   await page.goBack();
   await blocker.waitFor();
   assert.equal(new URL(page.url()).searchParams.get('source'), 'all');
   await page.goto(origin + mount + 'inbox?source=all');
   await page.getByRole('button', { name: /Inspect changes/ }).click();
   await page.waitForURL(url => url.pathname.endsWith(parent + '/' + task) && url.searchParams.get('source') === source);
   assert.ok(reads.some(row => row.params.source === 'all' && row.params.assigned_to_me === 'true'));
   assert.deepEqual(writes, []);
});

test('source switch, partial refresh and recovery isolate equal native IDs', options, async t => {
   const state = {};
   const { page, reads } = await workbench(t, state, 'zh-CN');
   await page.goto(origin + mount);
   const chooser = page.locator('#board-source');
   const local = page.getByRole('button', { name: /Local job/ });
   const remote = page.getByRole('button', { name: /Controller job/ });
   await chooser.waitFor();
   await local.waitFor();
   assert.equal(await remote.count(), 0);
   await chooser.selectOption('all');
   await remote.waitFor();
   await page.getByText(/等待人工决定是否追加评审轮次/).first().waitFor();
   state.lost = true;
   await page.keyboard.press('r');
   await page.getByText(/team.*NODE_UNAVAILABLE/).waitFor();
   assert.equal(await remote.count(), 0);
   assert.ok(await local.isVisible());
   state.lost = false;
   await chooser.selectOption('team');
   await remote.waitFor();
   assert.equal(await local.count(), 0);
   assert.ok(reads.some(row => row.params.source === 'team'));
   await chooser.selectOption('desk');
   await local.waitFor();
   assert.equal(await remote.count(), 0);
   assert.equal(new URL(page.url()).searchParams.get('source'), 'desk');
});

test('explicit remote creation opens the pinned owner with the actual admission route', options, async t => {
   const { page, writes } = await workbench(t, { submit: true });
   await page.goto(origin + mount + '?source=all');
   await page.locator('#board-source option[value="team"]').waitFor({ state: 'attached' });
   const create = { name: 'Create task', exact: true };
   await page.getByRole('button', create).first().click();
   const dialog = page.getByRole('dialog');
   const input = name => dialog.locator('[name=' + name + ']');
   assert.equal(await input('node').inputValue(), '');
   await input('node').fill('team:east');
   await input('repo').fill('remote-demo');
   await input('objective').fill('Inspect the authorized remote checkout.');
   await input('authorization').fill('Use only the isolated fixture.');
   await input('acceptance').fill('Check the admission receipt.');
   await dialog.getByRole('button', create).click();
   await page.waitForURL(url => url.pathname === mount + 'tasks/' + task && url.searchParams.get('source') === source);
   await page.getByText(/Notification route at submission.*Push unavailable/).waitFor();
   assert.equal(writes.length, 1);
   assert.ok(writes[0].key);
   assert.equal(writes[0].body.node, 'team:east');
   assert.equal(writes[0].body.repo, 'remote-demo');
});

test('control epoch, session grants and denied reads retire old controls and evidence', options, async t => {
   const state = {};
   const { page, writes, reads } = await workbench(t, state);
   await page.goto(origin + mount + 'tasks/' + task + '?source=team');
   const stop = page.getByRole('button', { name: 'Stop task', exact: true });
   await stop.waitFor();
   await stop.click();
   const retry = page.getByRole('button', { name: 'Retry original request', exact: true });
   await retry.waitFor();
   assert.equal(writes.length, 1);
   assert.ok(writes[0].path.endsWith('/tasks/' + task + '/stop'));
   assert.deepEqual(writes[0].body, { source });
   assert.ok(writes[0].key);
   const original = await retry.elementHandle();
   state.epoch = 2;
   await page.keyboard.press('r');
   await page.getByRole('heading', { name: 'Controller job 2', exact: true }).waitFor();
   assert.equal(await original.evaluate(el => el.isConnected), false);
   assert.equal(await retry.count(), 0);
   await stop.waitFor();
   assert.equal(await page.getByText('Controller job 1', { exact: true }).count(), 0);
   state.readonly = true;
   await page.keyboard.press('r');
   await stop.waitFor({ state: 'detached' });
   await page.getByRole('heading', { name: 'Controller job 2', exact: true }).waitFor();
   state.readonly = false;
   await page.keyboard.press('r');
   await stop.waitFor();
   assert.equal(await retry.count(), 0);
   state.removed = true;
   await page.keyboard.press('r');
   await page.getByText(/Access to team was denied/).first().waitFor();
   await page.getByRole('heading', { name: 'Controller job 2', exact: true }).waitFor({ state: 'detached' });
   assert.equal(await stop.count(), 0);
   state.removed = false;
   await page.keyboard.press('r');
   await stop.waitFor();
   state.revoked = true;
   const denied = page.waitForResponse(res => res.status() === 403 && new URL(res.url()).searchParams.get('source') === source);
   await page.keyboard.press('r');
   await denied;
   await page.getByText('Sign in or check your workbench permissions.', { exact: true }).first().waitFor();
   await page.getByRole('heading', { name: 'Controller job 2', exact: true }).waitFor({ state: 'detached' });
   assert.equal(await stop.count(), 0);
   assert.ok(reads.some(row => row.path.endsWith('/tasks/' + task) && row.params.source === source));
   assert.equal(writes.length, 1);
});

async function decisionFixture(t, state, owner = source) {
   const { page, writes } = await workbench(t, state);
   const run = 'current-run';
   const ref = { question_id: 'question', occurrence_id: 'occurrence' };
   const occurrence = { ...ref, task_id: task, run_id: run, generation: 1, kind: 'answer', version: 1 };
   const decision = { version: 1, state: 'recorded', receipt_id: 'private-receipt', occurrence };
   const headers = { 'ATO-Board-Session': session };
   await page.route('**/api/**', async route => {
      const req = route.request();
      const url = new URL(req.url());
      const path = url.pathname;
      if (url.origin !== origin) return route.abort();
      assert.equal(req.headers()['ato-board-session'] ?? url.searchParams.get('board_session'), session);
      const ok = data => route.fulfill({ headers, json: { schema_version: 1, ok: true, data } });
      const fail = (code, status = 409) => route.fulfill({ headers, status, json: { ok: false, error: { code } } });
      if (path.endsWith('/board/capabilities')) {
         return ok({ can_act: true, can_answer: !state.noAnswer, can_control: !state.noControl,
            can_submit: false, task_sources: ['desk', source] });
      }
      if (req.method() !== 'GET') {
         const write = { path, key: req.headers()['idempotency-key'], body: req.postDataJSON() };
         writes.push(write);
         const control = { Task: { ID: task }, State: 'applied', task_source: write.body.source, request_id: write.key };
         if (path.endsWith('/answer')) {
            if (state.conflict) return fail('DECISION_CONFLICT');
            if (state.uncertain) return fail('REQUEST_UNRESOLVED');
            if (state.prepared) return ok({ ...control, State: 'prepared' });
            if (state.delayAnswer) await state.delayAnswer.promise;
            return ok({ ...control, Detail: { decision, answer_recorded_by_request: true } });
         }
         if (state.delayControl) {
            await state.delayControl.promise;
            return ok(control);
         }
         return fail('REQUEST_UNRESOLVED', 503);
      }
      const selected = url.searchParams.get('source') ?? '';
      if (!selected && owner && path.endsWith('/execution-board')) return route.fallback();
      assert.equal(selected, owner, path);
      const binding = { task_id: task, task_source: selected || undefined };
      const status = state.status ?? 'blocked';
      const actions = state.actions ?? ['answer', 'stop', 'resume'];
      const open = !state.closed && !state.restricted;
      const request = { ...binding, request_id: 'question', occurrence, question: state.text ?? 'Private question',
         ...(state.review && { kind: 'review_budget', reason: 'REVIEW_CHANGES_REQUESTED' }) };
      if (path.endsWith('/execution-board')) {
         if (state.outage) return fail('TEMPORARY_UNAVAILABLE', state.outage);
         const card = { ...binding, title: 'Authority fixture', root_task_id: task, kind: 'standalone', run_id: run,
            control_epoch: 7, generation: 1, display_phase: status === 'stop_requested' ? 'stopping' : status,
            raw_status: status, assigned_to_me: open, allowed_actions: actions, questions: open ? [ref] : [],
            can_resume_after_answer: open && actions.includes('resume') };
         return ok({ groups: [{ root: card, members: [], summary: {} }], filters: {}, snapshot_sequence: 7, assigned_count: Number(open) });
      }
      if (path.endsWith('/tasks/' + task)) {
         return ok({ ...binding, status, role: 'standalone', run_id: run, generation: 1,
            control_epoch: state.outage ? undefined : state.statusEpoch ?? 7,
            pending_current: true, pending_restricted: Boolean(state.restricted),
            pending: state.restricted ? undefined : open ? [request] : [],
            ...(state.review && open && { review_state: 'awaiting_review_budget', reason: request.reason,
               explanation: { evidence: { run_id: run, source: 'local_task' } } }) });
      }
      if (path.endsWith('/inbox')) {
         state.inbox = (state.inbox ?? 0) + 1;
         if (state.delayInbox) await state.delayInbox.promise;
         return ok({ ...binding, requests: [request] });
      }
      if (path.endsWith('/decisions/occurrence')) {
         if (state.delayReceipt) await state.delayReceipt.promise;
         return state.missing ? fail('NOT_FOUND', 404) : ok({ ...decision, task_source: binding.task_source });
      }
      if (path.endsWith('/inputs')) return ok({ ...binding, inputs: [] });
      if (path.endsWith('/trace')) return ok({ ...binding, run_id: run, trace_version: 1, events: [] });
      if (path.endsWith('/activity')) return ok({ ...binding, events: [], has_more: false });
      return fail('TEMPORARY_UNAVAILABLE', 503);
   });
   const query = owner ? '?source=' + owner : '';
   const button = name => page.getByRole('button', { name, exact: true });
   const draft = page.getByRole('textbox', { name: 'Answer', exact: true });
   const open = async () => {
      await page.goto(origin + mount + 'tasks/' + task + query);
      await page.getByRole('heading', { name: 'Authority fixture', exact: true }).waitFor();
   };
   const refresh = async () => {
      await page.keyboard.press('r');
      await page.getByRole('heading', { name: state.outage ? task : 'Authority fixture', exact: true }).waitFor();
   };
   return { page, button, writes, draft, open, refresh, query };
}

async function checkAccess(page, event) {
   const checked = page.waitForResponse(res => res.url().endsWith('/board/capabilities'));
   await page.evaluate(name => {
      if (name === 'message') {
         const channel = new BroadcastChannel('ato-workbench-login');
         channel.postMessage('check');
         channel.close();
      } else window.dispatchEvent(new Event(name));
   }, event);
   assert.ok((await checked).ok());
}

for (const [owner, event] of [['', 'focus'], ['desk', 'pageshow'], [source, 'message']]) {
   test('same-session preview revocation on ' + event, options, async t => {
      const state = {};
      const { page, query, button, writes } = await decisionFixture(t, state, owner);
      await page.goto(origin + mount + query);
      await button('Preview Authority fixture').click();
      const body = page.getByText('Private question', { exact: true });
      await body.waitFor();
      state.noAnswer = true;
      await checkAccess(page, event);
      await body.waitFor({ state: 'detached' });
      assert.equal(state.inbox, 1);
      state.text = 'Reauthorized question';
      state.noAnswer = false;
      await checkAccess(page, event);
      await page.getByText(state.text, { exact: true }).waitFor();
      assert.equal(state.inbox, 2);
      assert.equal(await body.count(), 0);
      assert.deepEqual(writes, []);
   });
}

test('a delayed inbox cannot republish text or actions across a same-login downgrade', options, async t => {
   const state = { delayInbox: Promise.withResolvers() };
   const { page, draft, writes } = await decisionFixture(t, state);
   const loading = page.waitForRequest(req => req.url().includes('/inbox'));
   await page.goto(origin + mount + 'tasks/' + task + '?source=team');
   await loading;
   state.noAnswer = true;
   await checkAccess(page, 'focus');
   state.delayInbox.resolve();
   await page.getByRole('heading', { name: 'Authority fixture', exact: true }).waitFor();
   assert.equal(await page.getByText('Private question', { exact: true }).count(), 0);
   assert.equal(await draft.count(), 0);
   assert.deepEqual(writes, []);
});

test('restricted pending state retires the draft, conflict receipt and outstanding lookup', options, async t => {
   const state = { conflict: true };
   const { open, draft, button, page, writes, refresh } = await decisionFixture(t, state);
   const receipt = page.getByText(/private-receipt/);
   await open();
   await draft.fill('private draft');
   await button('Submit answer').click();
   await receipt.waitFor();
   assert.equal(await draft.inputValue(), 'private draft');
   state.restricted = true;
   await refresh();
   assert.equal(await draft.count(), 0);
   assert.equal(await receipt.count(), 0);
   state.restricted = false;
   await refresh();
   assert.equal(await draft.inputValue(), '');
   assert.equal(await receipt.count(), 0);

   state.delayReceipt = Promise.withResolvers();
   const lookup = page.waitForRequest(req => req.url().includes('/decisions/'));
   await draft.fill('second draft');
   await button('Submit answer').click();
   const checking = await lookup;
   const cancelled = page.waitForEvent('requestfailed', req => req === checking);
   state.restricted = true;
   await refresh();
   await cancelled;
   state.delayReceipt.resolve();
   state.restricted = false;
   await refresh();
   assert.equal(await draft.inputValue(), '');
   assert.equal(await receipt.count(), 0);
   assert.equal(writes.length, 2);
});

for (const prepared of [true, false]) {
   test('restricted pending state retires ' + (prepared ? 'prepared' : 'uncertain') + ' answer retries', options, async t => {
      const state = { prepared, uncertain: !prepared, missing: true };
      const { open, draft, page, button, writes, refresh } = await decisionFixture(t, state);
      await open();
      await draft.fill('first');
      const lookup = page.waitForRequest(req => req.url().includes('/decisions/'));
      await button('Submit answer').click();
      const retry = button('Retry original request');
      await retry.waitFor();
      await lookup;
      state.restricted = true;
      await refresh();
      assert.equal(await retry.count(), 0);
      state.restricted = false;
      await refresh();
      assert.equal(await draft.inputValue(), '');
      assert.equal(await retry.count(), 0);
      await draft.fill('second');
      await button('Submit answer').click();
      await retry.waitFor();
      assert.equal(writes.length, 2);
      assert.notEqual(writes[0].key, writes[1].key);
   });
}

for (const command of ['stop', 'resume']) {
   test('same epoch retires only the revoked ' + command + ' transaction', options, async t => {
      const stopping = command === 'stop';
      const state = { status: stopping ? 'running' : 'blocked', actions: [command], closed: true };
      const { open, button, writes, refresh, page } = await decisionFixture(t, state);
      const start = button(stopping ? 'Stop task' : 'Resume execution');
      const retry = button(stopping ? 'Retry original request' : 'Retry original resume request');
      await open();
      await start.click();
      await retry.waitFor();
      await retry.click();
      await retry.waitFor();
      assert.equal(writes.length, 2);
      assert.ok(writes[0].key);
      assert.equal(writes[1].key, writes[0].key);
      if (stopping) {
         state.status = 'stop_requested';
         state.actions = ['inspect'];
         await refresh();
         await retry.click();
         await retry.waitFor();
         assert.deepEqual(writes[2], writes[0]);
         state.status = 'running';
      }
      state.actions = ['inspect'];
      await refresh();
      assert.equal(await retry.count(), 0);
      state.actions = [command];
      await refresh();
      assert.equal(await retry.count(), 0);
      state.delayControl = Promise.withResolvers();
      const pending = page.waitForRequest(req => req.url().endsWith('/' + command));
      await start.click();
      const operation = await pending;
      const key = operation.headers()['idempotency-key'];
      assert.ok(key);
      assert.notEqual(key, writes[0].key);
      state.actions = ['inspect'];
      await refresh();
      state.delayControl.resolve();
      state.actions = [command];
      await refresh();
      await start.waitFor();
      assert.equal(await retry.count(), 0);
      assert.equal(await page.getByText(/Stop requested|Resume submitted/).count(), 0);
      assert.equal(writes.length, stopping ? 4 : 3);
   });
}

for (const revoked of ['answer', 'control', 'both']) {
   test('late review answer cannot resume after controller loses ' + revoked, options, async t => {
      const state = { review: true, delayAnswer: Promise.withResolvers() };
      const { page, writes, button, draft, open, refresh } = await decisionFixture(t, state);
      await open();
      await draft.fill('+2');
      const submitted = page.waitForRequest(res => res.url().endsWith('/answer'));
      await button('Grant rounds and resume').click();
      await submitted;
      state.restricted = revoked !== 'control';
      state.actions = revoked === 'control' ? ['answer'] : revoked === 'answer' ? ['stop', 'resume'] : ['inspect'];
      await refresh();
      if (revoked === 'control') assert.equal(await draft.inputValue(), '+2');
      else assert.equal(await draft.count(), 0);
      state.restricted = false;
      state.actions = ['answer', 'stop', 'resume'];
      await refresh();
      state.delayAnswer.resolve();
      if (revoked === 'control') await page.getByText(/answer.*recorded/i).first().waitFor();
      else assert.equal(await draft.inputValue(), '+1');
      await refresh();
      assert.equal(writes.length, 1);
      assert.ok(writes[0].path.endsWith('/answer'));
   });
}

test('gateway control loss preserves the independent draft and original answer reconciliation', options, async t => {
   const state = { prepared: true, delayReceipt: Promise.withResolvers() };
   const { page, draft, open, button, writes } = await decisionFixture(t, state);
   await open();
   await draft.fill('independent draft');
   state.noControl = true;
   await checkAccess(page, 'focus');
   await button('Stop task').waitFor({ state: 'detached' });
   assert.equal(await draft.inputValue(), 'independent draft');
   state.noControl = false;
   await checkAccess(page, 'pageshow');
   await button('Stop task').waitFor();
   const lookup = page.waitForRequest(req => req.url().includes('/decisions/'));
   await button('Submit answer').click();
   await lookup;
   state.noControl = true;
   await checkAccess(page, 'focus');
   await button('Stop task').waitFor({ state: 'detached' });
   state.prepared = false;
   const proof = page.waitForResponse(res => res.url().endsWith('/answer'));
   state.delayReceipt.resolve();
   await proof;
   assert.equal(writes.length, 2);
   assert.ok(writes[0].key);
   assert.deepEqual(writes[0], writes[1]);
});

test('normal question closure retains the original answer receipt check', options, async t => {
   const state = { prepared: true, delayReceipt: Promise.withResolvers() };
   const { draft, open, page, button, writes, refresh } = await decisionFixture(t, state);
   await open();
   await draft.fill('original');
   const checking = page.waitForRequest(req => req.url().includes('/decisions/'));
   await button('Submit answer').click();
   await checking;
   state.closed = true;
   state.actions = ['inspect', 'stop', 'resume'];
   state.prepared = false;
   const lookup = page.waitForRequest(req => req.url().includes('/decisions/'));
   await refresh();
   await lookup;
   const proof = page.waitForResponse(res => res.url().endsWith('/answer'));
   state.delayReceipt.resolve();
   await proof;
   assert.equal(writes.length, 2);
   assert.deepEqual(writes[0], writes[1]);
});

test('authorized review delivery binds the decision and follow-up to its original owner', options, async t => {
   const state = { review: true };
   const { open, page, draft, button, writes } = await decisionFixture(t, state);
   await open();
   await draft.fill('+2');
   const followup = page.waitForResponse(res => res.url().endsWith('/resume'));
   await button('Grant rounds and resume').click();
   await followup;
   assert.equal(writes.length, 2);
   assert.equal(writes[0].body.source, source);
   assert.equal(writes[0].body.occurrence_id, 'occurrence');
   assert.deepEqual(writes[1].body, { source, expected_binding: {
      run_id: 'current-run', generation: 1, control_epoch: 7, only_if_blocked: true,
   } });
});

test('a missing board pauses a bound answer until its control epoch is confirmed', options, async t => {
   const state = { uncertain: true, missing: true };
   const { draft, open, button, writes, refresh } = await decisionFixture(t, state);
   await open();
   await draft.fill('retain the key');
   await button('Submit answer').click();
   const retry = button('Retry original request');
   await retry.waitFor();
   for (const status of [503, 429]) {
      state.outage = status;
      await refresh();
      assert.equal(await retry.isDisabled(), true);
      state.outage = undefined;
      await refresh();
      await retry.click();
      await retry.waitFor();
      assert.deepEqual(writes.at(-1), writes[0]);
   }
   assert.equal(writes.length, 3);
   state.statusEpoch = 8;
   await refresh();
   assert.equal(await retry.count(), 0);
   assert.equal(await draft.count(), 0);
   assert.equal(await button('Stop task').count(), 0);
});
