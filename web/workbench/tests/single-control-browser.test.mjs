import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';

const playwright = process.env.ATO_BOARD_PLAYWRIGHT;
const release = new URL('../release/', import.meta.url);
const origin = 'https://ato.invalid';
const mount = '/workbench/board/';
const api = '/workbench/api/v1/';
const session = 'single-deployment-fixture';
const id = digit => 'task-' + digit.repeat(32);
const [local, west, root, child, created] = ['1', '2', '3', '4', '5'].map(id);
const requestID = 'request-' + '6'.repeat(32);
const occurrence = 'occurrence-' + '7'.repeat(64);
const childTitle = 'Review west sample';
const task = (task_id, title, node, fields = {}) => ({
   task_id, title, node, root_task_id: task_id, kind: 'standalone', raw_status: 'waiting_input',
   display_phase: 'needs_input', assigned_to_me: true, responsible: 'human',
   allowed_actions: ['inspect', 'answer', 'stop'], ...fields,
});
const intervention = { raw_status: 'blocked', display_phase: 'blocked', needs_intervention: true };
const localCard = task(local, 'Local sample', 'local', intervention);
const westCard = task(west, 'West sample', 'west', intervention);
const parent = task(root, 'Ship sample', undefined, { kind: 'parent', assigned_to_me: false });
const member = task(child, childTitle, 'west', {
   kind: 'child', child_key: 'review', root_task_id: root, generation: 1,
   questions: [{ question_id: requestID, occurrence_id: occurrence }],
   allowed_actions: ['inspect', 'answer'],
});
const localJob = task(created, 'New local sample', 'local', {
   raw_status: 'queued', display_phase: 'queued', assigned_to_me: false, allowed_actions: ['inspect', 'stop'],
});

test('the packaged workbench browses, dispatches and refreshes one deployment by task and node', {
   skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to use Chromium', timeout: 60_000,
}, async t => {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
   t.after(() => browser.close());
   const page = await browser.newPage({ locale: 'en-GB', viewport: { width: 1440, height: 900 } });
   page.setDefaultTimeout(5_000);
   page.setDefaultNavigationTimeout(10_000);
   const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', mount + 'assets/')
      .replace('name="ato-board-base" content=""', 'name="ato-board-base" content="' + mount + '"')
      .replace('name="ato-api-base" content=""', 'name="ato-api-base" content="' + api + '"')
      .replace('</head>', '<meta name="ato-board-actions" content="true"><meta name="ato-board-submit" content="true"></head>');
   const writes = [], reads = [], errors = [];
   let refresh = 0, revoked = false, placed = false;
   page.on('pageerror', error => errors.push(error.message));
   await page.context().addCookies([{ name: 'fixture-login', value: session, url: origin, httpOnly: true }]);
   await page.route('**/*', async route => {
      const request = route.request();
      const url = new URL(request.url());
      const { pathname: path, searchParams: query } = url;
      if (url.origin !== origin) return route.abort();
      if (path.startsWith(mount + 'assets/')) {
         return route.fulfill({ path: fileURLToPath(new URL(path.slice(mount.length), release)) });
      }
      if (path.startsWith(mount)) return route.fulfill({ contentType: 'text/html', body: html });
      assert.ok(path.startsWith(api), path);
      const endpoint = path.slice(api.length);
      const headers = { 'Cache-Control': 'no-store' };
      const ok = data => route.fulfill({ headers, json: { schema_version: 1, ok: true, data } });
      const missing = () => route.fulfill({ headers, status: 404,
         json: { schema_version: 1, ok: false, error: { code: 'NOT_FOUND' } } });
      assert.equal(await request.headerValue('cookie'), 'fixture-login=' + session);
      assert.equal(request.headers()['ato-board-session'], undefined);
      assert.equal(url.searchParams.has('board_session'), false);
      assert.equal(query.has('source'), false);
      if (request.method() === 'POST') {
         writes.push({ endpoint, body: request.postDataJSON(), key: request.headers()['idempotency-key'] });
         if (endpoint !== 'board/tasks') return missing();
         placed = true;
         return ok({ task_id: created });
      }
      reads.push({ endpoint, query: Object.fromEntries(query) });
      if (endpoint === 'board/capabilities') {
         return ok({ can_act: true, can_control: true, can_answer: true, can_submit: true, default_node: 'local' });
      }
      if (endpoint === 'repositories') return ok({ repositories: [{ alias: 'demo' }] });
      if (endpoint === 'nodes') return ok({ nodes: (revoked ? ['local'] : ['local', 'west']).map(node_id => ({
         node_id, ready: true, current: true, repositories: ['demo'],
      })) });
      const visible = [
         localCard, ...(placed ? [localJob] : []),
         ...(revoked ? [] : [westCard, parent]),
      ];
      if (endpoint === 'execution-board') {
         const groupID = query.get('root_task_id');
         const search = query.get('search');
         const node = query.get('node');
         const inbox = query.get('assigned_to_me') === 'true';
         const matches = card => (!node || node === card.node) && (!search || search === card.task_id) &&
            (!inbox || card.assigned_to_me);
         if (groupID && !visible.some(card => card.task_id === groupID)) return missing();
         const groups = visible.filter(card => !groupID || groupID === card.task_id).flatMap(card => {
            const root_matched = matches(card);
            const members = card.kind === 'parent' && matches(member) ? [member] : [];
            return root_matched || members.length || groupID ? [{ root: card, root_matched, members, summary: {} }] : [];
         });
         return ok({ groups, filters: { nodes: revoked ? ['local'] : ['local', 'west'] },
            snapshot_sequence: 1 + refresh + Number(revoked) + Number(placed), assigned_count: revoked ? 1 : 3 });
      }
      const [, taskID, section] = endpoint.split('/');
      const card = taskID === root && query.get('child_task_id') === child && !revoked ? member
         : visible.find(card => card.task_id === taskID);
      if (!card) return missing();
      const task_id = card.task_id;
      if (!section && query.get('overview') === 'true' && task_id === root) {
         return ok({ task_id, children: [{ task_id: child, status: 'waiting_input', generation: 1 }] });
      }
      if (!section) return ok({
         task_id, status: card.raw_status, role: card.kind, generation: card.generation,
         ...(card === member && { parent_task_id: root, execution_node_id: 'west' }),
      });
      if (section === 'inbox' && card === member) return ok({ task_id, requests: [{
         task_id, request_id: requestID, question: refresh ? 'Choose the revised sample' : 'Choose the original sample',
         occurrence: { kind: 'answer', task_id, question_id: requestID, occurrence_id: occurrence, generation: 1 },
      }] });
      if (section === 'inputs') return ok({ task_id, inputs: [] });
      return missing();
   });

   const preview = name => page.getByRole('button', { name: 'Preview ' + name, exact: true });
   const selectNode = async name => {
      await page.getByRole('combobox', { name: 'All nodes', exact: true }).click();
      await page.getByRole('option', { name, exact: true }).click();
   };
   await page.goto(origin + mount);
   await preview('Local sample').waitFor();
   await preview('West sample').waitFor();
   assert.equal(await page.getByLabel('Task source', { exact: true }).count(), 0);
   await selectNode('west');
   await page.waitForURL(url => url.searchParams.get('node') === 'west');
   await preview('Local sample').waitFor({ state: 'detached' });
   await preview('West sample').waitFor();

   const create = { name: 'Create task', exact: true };
   await page.getByRole('button', create).click();
   const form = page.getByRole('dialog', create);
   const placement = form.getByRole('combobox', { name: 'Execution node', exact: true });
   await placement.locator('option[value=west]').waitFor({ state: 'attached' });
   assert.equal(await placement.inputValue(), '');
   await form.getByLabel('Repository alias').selectOption('demo');
   await form.getByLabel('Task objective').fill('New local sample');
   await form.getByLabel('Authorized changes').fill('Fixture only');
   await form.getByLabel('Manual acceptance criterion').fill('Inspect the local sample');
   await form.getByLabel('Review mode').selectOption('none');
   await form.getByRole('button', create).click();
   await page.waitForURL(url => url.pathname === mount + 'tasks/' + created);
   assert.equal(writes.length, 1);
   assert.equal(writes[0].endpoint, 'board/tasks');
   assert.ok(writes[0].key);
   assert.equal(writes[0].body.repo, 'demo');
   assert.equal(Object.hasOwn(writes[0].body, 'node'), false);
   assert.equal(Object.hasOwn(writes[0].body, 'source'), false);

   await page.goto(origin + mount + 'inbox', { waitUntil: 'domcontentloaded' });
   await preview('Local sample').waitFor();
   await preview('West sample').waitFor();
   await selectNode('west');
   await preview(childTitle).click();
   await page.waitForURL(url => url.pathname === mount + 'tasks/' + root + '/' + child);
   const deepLink = new URL(page.url());
   assert.equal(deepLink.searchParams.get('node'), 'west');
   assert.equal(deepLink.searchParams.get('occurrence_id'), occurrence);
   await page.getByRole('heading', { name: childTitle }).waitFor();
   await page.getByText('Choose the original sample', { exact: true }).first().waitFor();
   await page.getByRole('link', { name: root, exact: true }).first().waitFor();

   refresh++;
   await page.reload({ waitUntil: 'domcontentloaded' });
   await page.getByText('Choose the revised sample', { exact: true }).first().waitFor();
   await page.getByRole('textbox', { name: 'Answer', exact: true }).fill('private answer draft');
   assert.ok(reads.some(({ endpoint, query }) => endpoint === 'tasks/' + root + '/inbox' && query.child_task_id === child));
   assert.ok(reads.some(({ endpoint, query }) => endpoint === 'execution-board' && query.root_task_id === root && query.search === child && !query.node));

   revoked = true;
   await page.getByRole('button', { name: 'Refresh', exact: true }).click();
   await page.getByRole('textbox', { name: 'Answer', exact: true }).waitFor({ state: 'detached' });
   await page.getByText('Choose the revised sample', { exact: true }).first().waitFor({ state: 'detached' });
   await page.getByRole('heading', { name: childTitle }).waitFor({ state: 'detached' });
   await page.getByRole('link', { name: /^Back to / }).click();
   await page.waitForURL(url => url.pathname === mount + 'inbox');
   await page.getByRole('button', { name: 'Clear filters (1)', exact: true }).click();
   await preview('Local sample').waitFor();
   assert.equal(await preview('West sample').count(), 0);
   assert.equal(await preview(childTitle).count(), 0);
   assert.equal(writes.length, 1);
   assert.deepEqual(errors, []);
});

async function dispatchFixture(t, sources = []) {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
   t.after(() => browser.close());
   const page = await browser.newPage({ locale: 'en-US', viewport: { width: 1480, height: 980 } });
   page.setDefaultTimeout(6000);
   const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', mount + 'assets/')
      .replace('name="ato-board-base" content=""', 'name="ato-board-base" content="' + mount + '"')
      .replace('name="ato-api-base" content=""', 'name="ato-api-base" content="' + api + '"')
      .replace('</head>', '<meta name="ato-board-submit" content="true"><meta name="ato-board-validate" content="true"></head>');
   const state = { local: ['host'], west: ['alpha'], revision: 1, writes: [], previews: [], errors: [] };
   page.on('pageerror', error => state.errors.push(error.message));
   await page.context().addCookies([{ name: 'fixture-login', value: session, url: origin, httpOnly: true }]);
   await page.route('**/*', async route => {
      const request = route.request();
      const url = new URL(request.url());
      if (url.origin !== origin) return route.abort();
      if (url.pathname.startsWith(mount + 'assets/')) {
         return route.fulfill({ path: fileURLToPath(new URL(url.pathname.slice(mount.length), release)) });
      }
      if (url.pathname.startsWith(mount)) return route.fulfill({ contentType: 'text/html', body: html });
      assert.equal(await request.headerValue('cookie'), 'fixture-login=' + session);
      assert.equal(request.headers()['ato-board-session'], undefined);
      assert.equal(url.searchParams.has('board_session'), false);
      const endpoint = url.pathname.slice(api.length);
      const headers = { 'Cache-Control': 'no-store' };
      const ok = data => route.fulfill({ headers, json: { schema_version: 1, ok: true, data } });
      if (endpoint === 'board/capabilities') return ok({ can_act: false, can_answer: false, can_submit: true,
         default_node: 'local', ...(sources.length && { task_sources: ['desk', ...sources] }) });
      if (endpoint === 'execution-board') return ok({ groups: [], filters: {}, assigned_count: 0, snapshot_sequence: state.revision });
      if (endpoint === 'repositories') {
         const repositories = state.local.map(alias => ({ alias }));
         await state.delayRegistrations?.();
         return ok({ repositories });
      }
      if (endpoint === 'nodes') {
         const nodes = [{ node_id: 'local', repositories: state.local }, { node_id: 'west', repositories: state.west }];
         await state.delayInventory?.();
         return ok({ nodes });
      }
      if (endpoint === 'validate') {
         state.previews.push(request.postDataJSON());
         await state.delayPreview?.();
         return ok({ valid: true, preflight: { target: { service_identity: 'private-observation', node_id: 'west',
            repository: 'alpha' }, workers: [{ provider: 'codex', failure_receipts: [{ kind: 'cli_login', run_id: 'private-receipt' }] }] } });
      }
      if (endpoint === 'board/tasks') {
         const write = { body: request.postDataJSON(), key: request.headers()['idempotency-key'] };
         state.writes.push(write);
         const fail = (status, code, message) => route.fulfill({ status, headers,
            json: { schema_version: 1, ok: false, error: { code, message } } });
         if (state.onSubmit) return state.onSubmit(write, { ok, fail, abort: () => route.abort() });
         return fail(503, 'REQUEST_UNRESOLVED', 'Unconfirmed admission');
      }
      return route.fulfill({ status: 404, headers, json: { ok: false, error: { code: 'NOT_FOUND' } } });
   });
   await page.goto(origin + mount);
   const create = { name: 'Create task', exact: true };
   const open = () => page.getByRole('button', create).click();
   const sheet = page.getByRole('dialog', create);
   const node = sheet.getByLabel('Execution node', { exact: true });
   const repo = sheet.locator('select[name=repo]');
   const submit = sheet.getByRole('button', create);
   const fill = async () => {
      await sheet.locator('[name=objective]').fill('Inspect the selected checkout');
      await sheet.locator('[name=authorization]').fill('Temporary fixture');
      await sheet.locator('[name=acceptance]').fill('Inspect the receipt');
   };
   const refresh = async () => {
      state.revision++;
      const read = page.waitForResponse(response => response.url().includes('/execution-board'));
      await page.evaluate(() => document.dispatchEvent(new Event('visibilitychange')));
      await read;
   };
   return { page, state, open, sheet, node, repo, submit, fill, refresh };
}

const dispatchOptions = { skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to use Chromium', timeout: 45_000 };

for (const target of ['west', 'team:west']) {
   for (const interruption of ['STALE_REQUEST', 'BUSY']) {
      test(`creation replays the admitted ${target} request after ${interruption}`, dispatchOptions, async t => {
         const { page, state, open, sheet, node, repo, submit, fill } = await dispatchFixture(t, ['team']);
         const historical = target.includes(':');
         const admitted = new Map();
         state.onSubmit = (write, { ok, fail, abort }) => {
            const attempt = state.writes.length;
            if (interruption === 'BUSY' && attempt === 2) {
               return fail(409, 'BUSY', 'Ingress temporarily busy');
            }
            if (!admitted.has(write.key)) admitted.set(write.key, id(String(5 + admitted.size)));
            if (attempt === 1) return interruption === 'STALE_REQUEST'
               ? fail(409, 'STALE_REQUEST', 'Policy reloaded before the receipt') : abort();
            return ok({ task_id: admitted.get(write.key), ...(historical && {
               task_source: 'team', node_ref: write.body.node, request_id: write.key,
            }) });
         };

         await open();
         await node.selectOption(historical ? ':' : target);
         if (historical) {
            await sheet.locator('[name=node_ref]').fill(target);
            await sheet.locator('[name=repo]').fill('alpha');
         } else {
            await repo.selectOption('alpha');
         }
         await fill();
         await submit.click();
         if (interruption === 'BUSY') {
            await sheet.getByText('The request outcome is still unconfirmed.', { exact: true }).waitFor();
            await submit.click();
            await sheet.getByText('Ingress temporarily busy', { exact: true }).waitFor();
         } else {
            await sheet.getByText('Policy reloaded before the receipt', { exact: true }).waitFor();
         }
         await submit.click();
         await sheet.waitFor({ state: 'hidden' });

         const original = state.writes[0];
         assert.ok(original.key);
         assert.equal(original.body.node, target);
         assert.equal(original.body.repo, 'alpha');
         assert.equal(state.writes.length, interruption === 'BUSY' ? 3 : 2);
         for (const replay of state.writes.slice(1)) assert.deepEqual(replay, original);
         assert.equal(admitted.size, 1);
         await page.waitForURL(url => url.pathname === mount + 'tasks/' + created &&
            url.searchParams.get('source') === (historical ? 'team' : null));
         assert.deepEqual(state.errors, []);
      });
   }
}

for (const sources of [['team'], ['team', 'archive']]) {
   test('native dispatch keeps west unqualified with ' + sources.length + ' historical controllers', dispatchOptions, async t => {
      const { page, state, open, sheet, node, repo, submit, fill } = await dispatchFixture(t, sources);
      await page.getByRole('button', { name: 'Dispatch preflight' }).click();
      await page.getByLabel('Execution node', { exact: true }).fill('west');
      await page.getByLabel('Repository alias').fill('alpha');
      await page.getByLabel('Task spec JSON').fill('{}');
      await page.getByRole('button', { name: 'Validate and preview' }).click();
      await page.getByText(/private-observation/).waitFor();
      assert.equal(state.previews[0].node, 'west');
      await page.keyboard.press('Escape');
      await open();
      await repo.locator('option:text-is("host")').waitFor({ state: 'attached' });
      assert.equal(await node.inputValue(), '');
      assert.deepEqual(await repo.locator('option').allTextContents(), ['host']);
      await node.selectOption('west');
      assert.deepEqual(await repo.locator('option').allTextContents(), ['alpha']);
      await fill();
      await submit.click();
      await sheet.getByText('Unconfirmed admission').waitFor();
      assert.equal(state.writes[0].body.node, 'west');
      assert.equal(state.writes[0].body.repo, 'alpha');
      assert.equal('source' in state.writes[0].body, false);
      await submit.click();
      await sheet.getByText('Unconfirmed admission').waitFor();
      assert.deepEqual(state.writes[1], state.writes[0]);

      await node.selectOption(':');
      await sheet.locator('[name=node_ref]').fill('team:west');
      await sheet.locator('[name=repo]').fill('other');
      await sheet.getByRole('button', { name: 'Start a new request' }).click();
      await submit.click();
      await sheet.getByText('Unconfirmed admission').waitFor();
      assert.equal(state.writes[2].body.node, 'team:west');
      assert.notEqual(state.writes[2].key, state.writes[0].key);
      await submit.click();
      await sheet.getByText('Unconfirmed admission').waitFor();
      assert.deepEqual(state.writes[3], state.writes[2]);
      assert.deepEqual(state.errors, []);
   });
}

test('the host registration picker, placement and retry key follow live repository grants', dispatchOptions, async t => {
   const { page, state, open, sheet, node, repo, submit, fill, refresh } = await dispatchFixture(t);
   state.local = [];
   await open();
   await sheet.getByText(/No registered repositories/).waitFor();
   assert.ok(await submit.isDisabled());
   await sheet.getByRole('button', { name: 'Add local repository' }).click();
   const add = page.getByRole('dialog', { name: 'Add local repository' });
   await add.getByRole('textbox').fill('alpha');
   await add.getByRole('button', { name: 'Refresh and select' }).click();
   await add.getByText(/Alias unavailable/).waitFor();
   await page.keyboard.press('Escape');
   state.local = ['host'];
   await refresh();
   await repo.locator('option:text-is("host")').waitFor({ state: 'attached' });
   await node.selectOption('west');
   await fill();
   await submit.click();
   await sheet.getByText('Unconfirmed admission').waitFor();
   assert.ok(state.writes[0].key);
   await page.keyboard.press('Escape');
   state.west = ['beta'];
   await open();
   await sheet.getByText(/no longer available/).waitFor();
   assert.equal(await node.inputValue(), 'west');
   assert.equal(await repo.inputValue(), '');
   assert.equal(await repo.locator('option:text-is("alpha")').count(), 0);
   assert.ok(await submit.isDisabled());
   await repo.selectOption('beta');
   assert.ok(await submit.isDisabled());
   assert.equal(state.writes.length, 1);
   state.west = ['alpha', 'beta'];
   await refresh();
   await repo.selectOption('alpha');
   await submit.click();
   await sheet.getByText('Unconfirmed admission').waitFor();
   assert.deepEqual(state.writes[1], state.writes[0]);
   assert.deepEqual(state.errors, []);
});

test('grant changes clear an open selection and retire old inventory and preview responses', dispatchOptions, async t => {
   const { page, state, open, sheet, node, repo, submit, refresh } = await dispatchFixture(t);
   const oldRead = Promise.withResolvers(), unblock = Promise.withResolvers();
   state.delayInventory = async () => { oldRead.resolve(); await unblock.promise; };
   await open();
   await oldRead.promise;
   state.delayInventory = undefined;
   state.west = ['beta'];
   await refresh();
   await node.selectOption('west');
   await repo.locator('option:text-is("beta")').waitFor({ state: 'attached' });
   unblock.resolve();
   assert.deepEqual(await repo.locator('option').allTextContents(), ['beta']);
   state.west = ['alpha', 'beta'];
   await refresh();
   await repo.selectOption('alpha');
   state.west = ['beta'];
   await refresh();
   await sheet.getByText(/no longer available/).waitFor();
   assert.equal(await repo.locator('option:text-is("alpha")').count(), 0);
   assert.ok(await submit.isDisabled());
   await repo.selectOption('beta');
   assert.ok(await submit.isEnabled());
   await page.keyboard.press('Escape');

   await page.getByRole('button', { name: 'Dispatch preflight' }).click();
   const validate = page.getByRole('button', { name: 'Validate and preview' });
   await page.getByLabel('Execution node', { exact: true }).fill('west');
   await page.getByLabel('Repository alias').fill('beta');
   await page.getByLabel('Task spec JSON').fill('{}');
   await validate.click();
   await page.getByText(/private-observation/).waitFor();
   await page.getByText(/private-receipt/).waitFor();
   state.west = ['gamma'];
   await refresh();
   await page.getByText(/private-observation/).waitFor({ state: 'detached' });
   assert.equal(await page.getByText(/private-receipt/).count(), 0);
   const delayed = Promise.withResolvers(), finish = Promise.withResolvers();
   state.delayPreview = async () => { delayed.resolve(); await finish.promise; };
   await validate.click();
   await delayed.promise;
   state.delayPreview = undefined;
   state.west = ['delta'];
   await refresh();
   await validate.waitFor();
   finish.resolve();
   await page.getByLabel('Repository alias').fill('delta');
   assert.equal(await page.getByText(/private-observation/).count(), 0);
   assert.equal(await page.getByText(/private-receipt/).count(), 0);
   assert.equal(await page.getByLabel('Task spec JSON').inputValue(), '{}');
   assert.deepEqual(state.errors, []);
});
