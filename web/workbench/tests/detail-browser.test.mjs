import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';

const playwright = process.env.ATO_BOARD_PLAYWRIGHT;
const release = new URL('../release/', import.meta.url);
const origin = 'https://ato.invalid';
const base = '/workbench/board/';
const task_id = 'task-fixture';
const run_id = 'run-fixture';
const card = { task_id, root_task_id: task_id, run_id, title: 'Fixture task', kind: 'standalone', display_phase: 'running' };

test('expanded member inputs follow automatic updates on both assignment pages', {
   skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to run the listener-free browser fixture',
   timeout: 30_000,
}, async () => {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
   try {
      const page = await browser.newPage({ locale: 'en-GB' });
      page.setDefaultTimeout(5_000);
      await page.clock.install();
      const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', base + 'assets/');
      const parent = { task_id: 'parent', root_task_id: 'parent', title: 'Parent fixture', kind: 'parent', display_phase: 'running' };
      const member = (id, title) => ({
         task_id: id, root_task_id: 'parent', title, kind: 'child', display_phase: 'running', raw_status: 'running',
         allowed_actions: ['input_add'],
      });
      const first = member('first', 'First member');
      const second = member('second', 'Second member');
      const reads = [];
      const writes = [];
      let firstSequence = 1;
      let secondSequence = 1;
      let failParent = false;
      let orderChanged = false;
      const memberCursors = [];
      let rejectFirstWrite;
      let markFirstWriteStarted;
      const firstWriteStarted = new Promise((resolve) => { markFirstWriteStarted = resolve; });
      let rejectSecondWrite;
      let markSecondWriteStarted;
      const secondWriteStarted = new Promise((resolve) => { markSecondWriteStarted = resolve; });
      const input = (revision, text) => ({ id: 'input-' + revision, revision, text, actor: 'fixture', origin: 'cli', timestamp: 1700000000 });
      await page.route(origin + '/**', (route) => {
         const { pathname, searchParams } = new URL(route.request().url());
         const wrap = (data) => route.fulfill({ json: { schema_version: 1, ok: true, data } });
         if (pathname.endsWith('/execution-board')) {
            if (failParent && searchParams.get('root_task_id') === 'parent') {
               return route.fulfill({ status: 503, json: { schema_version: 1, ok: false } });
            }
            const cursor = searchParams.get('member_cursor');
            if (cursor) {
               assert.equal(searchParams.get('sort'), 'updated_asc');
               memberCursors.push(cursor);
            }
            if (cursor === 'next-member' && orderChanged) {
               return route.fulfill({ status: 409, json: { schema_version: 1, ok: false, error: { code: 'STALE_REQUEST' } } });
            }
            const continuation = Boolean(cursor);
            const sequence = continuation ? secondSequence : firstSequence;
            const child = { ...(continuation ? second : first), reason: 'Member state ' + sequence };
            return wrap({ groups: [{ root: parent, members: [child], summary: { child_count: 2 },
               next_member_cursor: continuation ? null : orderChanged ? 'fresh-member' : 'next-member' }],
               filters: {}, assigned_count: 0, snapshot_sequence: sequence });
         }
         const child = searchParams.get('child_task_id');
         if (pathname.endsWith('/inputs')) {
            if (route.request().method() === 'POST') {
               writes.push([route.request().headers()['idempotency-key'], route.request().postData()]);
               if (writes.length === 1) {
                  return new Promise((resolve) => {
                     rejectFirstWrite = () => resolve(route.fulfill({ status: 503, json: { schema_version: 1, ok: false } }));
                     markFirstWriteStarted();
                  });
               }
               if (writes.length === 3) {
                  return new Promise((resolve) => {
                     rejectSecondWrite = () => resolve(route.fulfill({ status: 503, json: { schema_version: 1, ok: false } }));
                     markSecondWriteStarted();
                  });
               }
               const { child_task_id: task } = route.request().postDataJSON();
               return wrap({ TaskID: task, ID: 'input-4', Revision: task === 'second' ? 4 : 3 });
            }
            const cursor = searchParams.get('cursor');
            reads.push([child, cursor]);
            if (child === 'first') return wrap({ task_id: child, stored_revision: firstSequence,
               inputs: [input(1, 'Initial first member input'), ...(firstSequence > 1 ? [input(2, 'New first member input')] : [])] });
            if (child === 'second') return wrap({ task_id: child, stored_revision: secondSequence + 1,
               inputs: cursor ? [input(2, 'Initial second page input'), ...(secondSequence > 1 ? [input(3, 'New second page input')] : [])]
                  : [input(1, 'Initial second member input')],
               ...(!cursor && { next_cursor: 1 }) });
            return wrap({ task_id: 'parent', stored_revision: 0, inputs: [] });
         }
         if (pathname.includes('/api/')) return wrap({ task_id: child || 'parent', role: child ? 'child' : 'parent' });
         if (pathname.startsWith(base + 'assets/')) return route.fulfill({ path: fileURLToPath(new URL(pathname.slice(base.length), release)) });
         return route.fulfill({ contentType: 'text/html', body: html.replace('</head>', '<meta name="ato-board-actions" content="true"></head>') });
      });
      const button = (name) => page.getByRole('button', { name, exact: true });
      const draft = page.getByRole('textbox', { name: 'Additional task input' });
      const detail = page.getByRole('article', { name: 'Task detail content' });
      const refreshFirst = page.getByRole('listitem').filter({ has: page.getByRole('link', { name: /First member/ }) })
         .getByRole('button', { name: 'Refresh task status', exact: true });
      await page.goto(origin + base + 'tasks/parent?sort=updated_asc');
      await button('Frozen instructions and input revisions').click();
      await page.getByText('Initial first member input').waitFor();
      await draft.fill('Draft for the first member');
      firstSequence++;
      await page.clock.fastForward(16_000);
      await page.getByText('Member state 2', { exact: true }).waitFor();
      await page.getByText('New first member input').waitFor();
      assert.equal(await draft.inputValue(), 'Draft for the first member');
      assert.deepEqual(reads.filter(([id]) => id === 'first'), [['first', null], ['first', null]]);

      await button('Append input').click();
      await firstWriteStarted;
      assert.equal(writes.length, 1);
      failParent = true;
      await refreshFirst.click();
      await page.getByText('Unavailable Current board summary', { exact: true }).waitFor();
      assert.equal(await draft.inputValue(), 'Draft for the first member');
      assert.equal(await draft.isDisabled(), true);
      await rejectFirstWrite();
      await button('Retry original request').waitFor();
      failParent = false;
      firstSequence++;
      await refreshFirst.click();
      await page.getByText('Member state 3', { exact: true }).waitFor();
      assert.equal(await draft.inputValue(), 'Draft for the first member');
      await button('Retry original request').click();
      await page.getByText('Stored input revision 3', { exact: true }).waitFor();
      assert.equal(writes.length, 2);
      assert.ok(writes[0][0]);
      assert.equal(JSON.parse(writes[0][1]).text, 'Draft for the first member');
      assert.deepEqual(writes[1], writes[0]);

      await button('Next members').click();
      await page.getByRole('link', { name: /Second member/ }).last().waitFor();
      await button('Frozen instructions and input revisions').click();
      await page.getByText('Initial second member input').waitFor();
      await page.getByRole('navigation', { name: 'Input pages' }).getByRole('button', { name: 'Next page' }).click();
      await page.getByText('Initial second page input').waitFor();
      await draft.fill('Draft on the second input page');
      secondSequence++;
      await page.clock.fastForward(16_000);
      await page.getByText('Member state 2', { exact: true }).waitFor();
      await page.getByText('New second page input').waitFor();
      assert.deepEqual(reads.filter(([id]) => id === 'second'), [['second', null], ['second', '1'], ['second', '1']]);
      assert.equal(await draft.inputValue(), 'Draft on the second input page');

      await button('Append input').click();
      await secondWriteStarted;
      orderChanged = true;
      await page.getByRole('listitem').filter({ has: page.getByRole('link', { name: /Second member/ }) })
         .getByRole('button', { name: 'Refresh task status', exact: true }).click();
      await detail.getByRole('link', { name: /First member/ }).waitFor();
      assert.equal(await draft.count(), 0);
      await rejectSecondWrite();
      await button('Next members').click();
      await page.getByText('New second page input').waitFor();
      assert.equal(await draft.inputValue(), 'Draft on the second input page');
      assert.deepEqual(reads.filter(([id]) => id === 'second').at(-1), ['second', '1']);
      assert.equal(memberCursors.at(-1), 'fresh-member');
      await button('Retry original request').click();
      await page.getByText('Stored input revision 4', { exact: true }).waitFor();
      assert.equal(writes.length, 4);
      assert.ok(writes[2][0]);
      assert.equal(JSON.parse(writes[2][1]).text, 'Draft on the second input page');
      assert.deepEqual(writes[3], writes[2]);
   } finally {
      await browser.close();
   }
});

for (const denied of [403, 404]) {
   test('expanded member revokes an input draft and request after HTTP ' + denied, {
      skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to run the listener-free browser fixture',
      timeout: 30_000,
   }, async () => {
      const { chromium } = await import(pathToFileURL(playwright).href);
      const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
      try {
         const page = await browser.newPage({ locale: 'en-GB' });
         page.setDefaultTimeout(5_000);
         const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', base + 'assets/');
         const parent = { task_id: 'parent', root_task_id: 'parent', title: 'Parent fixture', kind: 'parent', display_phase: 'running' };
         const child = { ...parent, task_id: 'child', title: 'Member fixture', kind: 'child', allowed_actions: ['input_add'] };
         const secret = 'Previously authorized input';
         const writes = [];
         let readDenied = false;
         let started;
         let finishWrite;
         const writeStarted = new Promise((resolve) => { started = resolve; });
         await page.route(origin + '/**', (route) => {
            const { pathname, searchParams } = new URL(route.request().url());
            const wrap = (data) => route.fulfill({ json: { schema_version: 1, ok: true, data } });
            if (pathname.endsWith('/execution-board')) {
               if (readDenied && searchParams.get('root_task_id') === 'parent') {
                  return route.fulfill({ status: 503, json: { schema_version: 1, ok: false } });
               }
               return wrap({ groups: [{ root: parent, members: [child], summary: { child_count: 1 } }],
                  filters: {}, assigned_count: 0, snapshot_sequence: 1 });
            }
            const member = searchParams.get('child_task_id');
            if (pathname.endsWith('/inputs')) {
               if (route.request().method() === 'POST') {
                  writes.push([route.request().headers()['idempotency-key'], route.request().postData()]);
                  return new Promise((resolve) => {
                     finishWrite = () => resolve(denied === 404
                        ? route.fulfill({ status: 503, json: { schema_version: 1, ok: false } })
                        : wrap({ TaskID: 'child', ID: 'input-2', Revision: 2 }));
                     started();
                  });
               }
               if (!member) return wrap({ task_id: 'parent', stored_revision: 0, inputs: [] });
               if (readDenied) return route.fulfill({ status: denied, json: { schema_version: 1, ok: false } });
               return wrap({ task_id: 'child', stored_revision: 1, inputs: [
                  { id: 'input-1', revision: 1, text: secret, actor: 'fixture', origin: 'cli', timestamp: 1700000000 },
               ] });
            }
            if (pathname.includes('/api/')) return wrap({ task_id: member || 'parent', role: member ? 'child' : 'parent' });
            if (pathname.startsWith(base + 'assets/')) return route.fulfill({ path: fileURLToPath(new URL(pathname.slice(base.length), release)) });
            return route.fulfill({ contentType: 'text/html', body: html.replace('</head>', '<meta name="ato-board-actions" content="true"></head>') });
         });
         const row = page.getByRole('listitem').filter({ has: page.getByRole('link', { name: /Member fixture/ }) });
         const button = (name) => row.getByRole('button', { name, exact: true });
         const draft = row.getByRole('textbox', { name: 'Additional task input' });
         await page.goto(origin + base + 'tasks/parent');
         await button('Frozen instructions and input revisions').click();
         await button('Replace revision').click();
         assert.equal(await draft.inputValue(), secret);
         await draft.fill(secret + ' with edits');
         await button('Save replacement').click();
         await writeStarted;
         assert.equal(JSON.parse(writes[0][1]).supersedes_input_id, 'input-1');
         if (denied === 404) {
            await finishWrite();
            await button('Retry original request').waitFor();
         }
         readDenied = true;
         await button('Refresh task status').click();
         await row.getByText(denied === 403 ? 'Sign in or check your workbench permissions.' : 'This task or its evidence is inaccessible.').waitFor();
         await page.getByText('Unavailable Current board summary', { exact: true }).waitFor();
         if (denied === 403) await finishWrite();
         assert.equal(await row.getByText(secret).count(), 0);
         assert.equal(await draft.count(), 0);
         assert.equal(await button('Save replacement').count(), 0);
         assert.equal(await button('Retry original request').count(), 0);

         readDenied = false;
         await button('Refresh task status').click();
         await draft.waitFor();
         assert.equal(await draft.inputValue(), '');
         await button('Append input').waitFor();
         assert.equal(await button('Cancel revision').count(), 0);
         assert.equal(await row.getByText('Stored input revision 2').count(), 0);
         await button('Replace revision').click();
         await draft.fill(secret + ' with edits');
         await button('Save replacement').waitFor();
         assert.equal(await button('Retry original request').count(), 0);
         assert.equal(writes.length, 1);
      } finally {
         await browser.close();
      }
   });
}

test('packaged details refresh run evidence and recover from a render error', {
   skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to run the listener-free browser fixture',
}, async () => {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
   try {
      const page = await browser.newPage({ locale: 'en-GB' });
      page.setDefaultTimeout(4_000);
      await page.clock.install();
      const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', base + 'assets/');
      const cursors = [];
      const activityCursors = [];
      let sequence = 1;
      await page.route(origin + '/**', (route) => {
         const { pathname, searchParams } = new URL(route.request().url());
         const wrap = (data) => route.fulfill({ json: { schema_version: 1, ok: true, data } });
         if (pathname.endsWith('/execution-board')) {
            return wrap({ groups: [{ root: card, members: [], summary: {} }], filters: {},
               assigned_count: 0, snapshot_sequence: sequence });
         }
         if (pathname.endsWith('/activity/stream')) {
            const page = { summary: { run_id, status: 'running', current_action: 'Read app.py', idle_seconds: 0, review_trend: [] },
               events: [{ cursor: '01', actor: 'worker', ts: '2026-01-01T10:00:00Z', summary: 'Read app.py' }], next_cursor: '01', has_more: false };
            return route.fulfill({ contentType: 'text/event-stream', body: 'event: activity\ndata: ' + JSON.stringify(page) + '\n\n' });
         }
         if (pathname.endsWith('/activity')) {
            activityCursors.push(searchParams.get('after_cursor'));
            return wrap({ summary: { run_id, status: 'running', current_action: 'Run tests', idle_seconds: 61,
               review_trend: [{ round: 1, verdict: 'request_changes', finding_count: 2 }] },
               events: [{ cursor: '02', actor: 'reviewer', ts: '2026-01-01T10:00:01Z', summary: 'Run tests' }], next_cursor: '02', has_more: false });
         }
         if (pathname.endsWith('/trace')) {
            const cursor = searchParams.get('page_cursor');
            cursors.push(cursor);
            const source_instance = 'source-fixture';
            const event = (id, kind) => ({
               id, kind, run_id, created_at: 200, evidence_ref: { task_id, run_id, source_instance, event_id: id },
            });
            return wrap({ task_id, run_id, source_instance, trace_version: 1,
               events: cursor === 'older' ? [event(2, 'paged-event')] :
                  cursor === 'checkpoint' ? [event(4, 'checkpoint-event')] :
                  sequence === 1 ? [event(1, 'initial-event')] : [event(1, 'refreshed-event'), event(3, 'new-event')],
               next_cursor: !cursor && sequence === 1 ? 'older' : null,
               checkpoint_cursor: cursor ? 'checkpoint' : 'first-checkpoint',
            });
         }
         if (pathname.endsWith('/evidence')) {
            if (searchParams.get('section') !== 'run_usage') return wrap({ task_id });
            if (searchParams.has('cursor')) return wrap({ task_id, runs: [{ run_id: 'older-run-fixture' }] });
            return wrap({ task_id, runs: [{ run_id, input_tokens: sequence === 1 ? 111 : 222 }], next_cursor: 20 });
         }
         if (pathname.endsWith('/inputs')) return wrap({ task_id, inputs: [] });
         if (pathname.includes('/api/')) return wrap({ task_id, run_id, role: 'standalone' });
         if (pathname.startsWith(base + 'assets/')) return route.fulfill({ path: fileURLToPath(new URL(pathname.slice(base.length), release)) });
         return route.fulfill({ contentType: 'text/html', body: html });
      });

      await page.goto(origin + base + 'tasks/' + task_id);
      const evidence = page.getByRole('region', { name: 'Run evidence' });
      await evidence.getByText(/initial-event/).waitFor();
      const events = page.getByRole('list', { name: 'Activity events' });
      await events.getByText('Read app.py').waitFor();
      await events.getByText('Run tests').waitFor();
      await page.getByText('Quiet · last output 61s ago').waitFor();
      await page.getByText('Review findings · R1 (2, Changes requested)').waitFor();
      assert.equal(activityCursors[0], '01');
      await evidence.getByRole('button', { name: 'Load more events' }).click();
      await evidence.getByText(/paged-event/).waitFor();
      await evidence.getByRole('button', { name: 'More runs' }).click();
      await evidence.getByRole('link', { name: 'older-run-fixture' }).waitFor();
      assert.equal(await evidence.getByRole('button', { name: 'More runs' }).count(), 0);

      sequence = 2;
      await page.clock.fastForward(16_000);
      await evidence.getByText(/new-event/).waitFor();
      await evidence.getByText('222', { exact: true }).waitFor();
      assert.equal(await evidence.getByText(/initial-event/).count(), 0);
      assert.equal(await evidence.getByText(/paged-event/).count(), 1);
      await evidence.getByRole('button', { name: 'More runs' }).waitFor();
      await evidence.getByRole('button', { name: 'Refresh Trace' }).click();
      await evidence.getByText(/checkpoint-event/).waitFor();
      assert.deepEqual(cursors, [null, 'older', null, 'checkpoint']);

      await page.addInitScript(() => {
         if (sessionStorage.getItem('render-error')) return;
         sessionStorage.setItem('render-error', 'triggered');
         window.matchMedia = () => { throw new Error('fixture render error'); };
      });
      await page.reload();
      const alert = page.getByRole('alert');
      await alert.waitFor();
      assert.equal(await alert.textContent(), 'The Workbench encountered an error. Reload the page to continue.');
      assert.equal(await page.getByText(/fixture render error/).count(), 0);
      await page.getByRole('button', { name: 'Reload page' }).click();
      await evidence.getByText(/new-event/).waitFor();
      assert.equal(await alert.count(), 0);
   } finally {
      await browser.close();
   }
});

test('packaged inbox opens a blocked task and shows the current delivery receipt', {
   skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to run the listener-free browser fixture',
}, async () => {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
   try {
      const page = await browser.newPage({ locale: 'en-GB' });
      page.setDefaultTimeout(4_000);
      const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', base + 'assets/');
      const blocked = {
         ...card, display_phase: 'blocked', raw_status: 'blocked', reason: 'REVIEW_CHANGES_REQUESTED',
         assigned_to_me: true, needs_intervention: true,
      };
      const status = { task_id, run_id, status: 'blocked', role: 'standalone',
         intervention_notice: { task_id, run_id, generation: null, event: 'blocked', deliveries: [
            { destination: 'workbench', state: 'unsupported', reason: 'NO_ORIGIN_DESTINATION' },
            { destination: 'feishu', state: 'sent', updated_at: '2026-12-02T04:00:00Z', route_id: 'b'.repeat(64) },
         ] } };
      await page.route(origin + '/**', (route) => {
         const { pathname, searchParams } = new URL(route.request().url());
         const wrap = (data) => route.fulfill({ json: { schema_version: 1, ok: true, data } });
         if (pathname.endsWith('/execution-board')) {
            return wrap({ groups: [{ root: blocked, members: [], summary: {} }], filters: {},
               assigned_count: 1, snapshot_sequence: 1 });
         }
         if (pathname.endsWith('/evidence')) return wrap({ task_id, runs: [] });
         if (pathname.endsWith('/trace')) return wrap({ task_id, run_id: searchParams.get('run_id'), trace_version: 1, events: [] });
         if (pathname.endsWith('/inputs')) return wrap({ task_id, inputs: [] });
         if (pathname.endsWith('/tasks/' + task_id) && pathname.includes('/api/')) return wrap(status);
         if (pathname.includes('/api/')) return wrap({ task_id });
         if (pathname.startsWith(base + 'assets/')) return route.fulfill({ path: fileURLToPath(new URL(pathname.slice(base.length), release)) });
         return route.fulfill({ contentType: 'text/html', body: html });
      });
      await page.goto(origin + base + 'inbox');
      await page.getByRole('button', { name: /Fixture task/ }).click();
      await page.getByText('Intervention notice', { exact: true }).waitFor();
      await page.getByText(/Feishu · Delivery confirmed/).waitFor();
      await page.getByText(/Push unavailable · No origin destination/).waitFor();
      const history = new URL(page.url());
      history.searchParams.set('run', 'old-run');
      await page.goto(history.href);
      await page.getByRole('heading', { name: 'Fixture task', exact: true }).waitFor();
      assert.equal(await page.getByText(/Delivery confirmed/).count(), 0);
   } finally {
      await browser.close();
   }
});

test('packaged standalone detail refreshes reports without sending a mutation', {
   skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to run the listener-free browser fixture',
}, async () => {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
   try {
      const page = await browser.newPage({ locale: 'en-GB' });
      page.setDefaultTimeout(4_000);
      const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', base + 'assets/');
      const responses = [];
      let denied = false;
      await page.route(origin + '/**', (route) => {
         const request = route.request();
         const { pathname, searchParams } = new URL(request.url());
         const wrap = (data) => route.fulfill({ json: { schema_version: 1, ok: true, data } });
         if (pathname.includes('/api/')) responses.push(request.method());
         if (pathname.endsWith('/execution-board')) {
            return wrap({ groups: [{ root: { ...card, display_phase: 'passed' }, members: [], summary: {} }], filters: {},
               assigned_count: 0, snapshot_sequence: 1 });
         }
         if (pathname.endsWith('/delivery-facts')) {
            if (denied) return route.fulfill({ status: 404, json: { schema_version: 1, ok: false, error: { code: 'NOT_FOUND' } } });
            return wrap({ task_id, reports: [{ source: 'issue.delivery_recorded', ref: 'issue-fixture@3',
               actor: 'Controller', url: 'https://github.invalid/fixture/demo/commit/04e08151' }] });
         }
         if (searchParams.get('section') === 'standalone_delivery') {
            return wrap({ task_id, source_instance: 'fixture', disposition: { state: 'archived' },
               cleanup: { ingress_id: 'cleanup-fixture', outcome: 'failed', reason: 'PRODUCT_CHANGED' },
               run: { run_id, commit: null, product_id: 'product-fixture', checks: ['lint', 'tests'].map(criterion_id => ({
                  criterion_id, state: 'passed', product_id: 'product-fixture', receipt_id: 'receipt-' + criterion_id })) } });
         }
         if (pathname.endsWith('/trace')) return wrap({ task_id, run_id, trace_version: 1, events: [] });
         if (pathname.endsWith('/evidence')) return wrap({ task_id, runs: [] });
         if (pathname.endsWith('/inputs')) return wrap({ task_id, inputs: [] });
         if (pathname.includes('/api/')) return wrap({ task_id, run_id, status: 'completed', role: 'standalone',
            product: { run_id, product_id: 'product-fixture' }, criterion_evidence: ['lint', 'tests'].map(criterion_id => ({
               criterion_id, kind: 'command', state: 'passed', evidence: { source: 'host_check', base_commit: 'a'.repeat(40),
                  run_id, product_id: 'product-fixture', receipt_id: 'receipt-' + criterion_id },
            })) });
         if (pathname.startsWith(base + 'assets/')) return route.fulfill({ path: fileURLToPath(new URL(pathname.slice(base.length), release)) });
         return route.fulfill({ contentType: 'text/html', body: html });
      });
      await page.goto(origin + base + 'tasks/' + task_id);
      const summary = page.getByRole('region', { name: 'Delivery evidence' });
      await summary.getByText('Host checks 2/2 passed').waitFor();
      await summary.getByText('Task commit unrecorded').waitFor();
      await summary.getByText('Archived', { exact: true }).waitFor();
      await summary.getByText('PRODUCT_CHANGED').waitFor();
      await summary.getByRole('link', { name: /04e08151/ }).waitFor();
      denied = true;
      await page.reload();
      await summary.getByText('Host checks 2/2 passed').waitFor();
      assert.equal(await summary.getByRole('link', { name: /04e08151/ }).count(), 0);
      assert.ok(responses.length > 0 && responses.every((method) => method === 'GET'));
   } finally {
      await browser.close();
   }
});
