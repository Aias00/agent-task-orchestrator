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
               run: { run_id, commit: null, checks: ['lint', 'tests'].map((criterion_id) => ({ criterion_id, state: 'passed' })) } });
         }
         if (pathname.endsWith('/trace')) return wrap({ task_id, run_id, trace_version: 1, events: [] });
         if (pathname.endsWith('/evidence')) return wrap({ task_id, runs: [] });
         if (pathname.endsWith('/inputs')) return wrap({ task_id, inputs: [] });
         if (pathname.includes('/api/')) return wrap({ task_id, run_id, status: 'completed', role: 'standalone' });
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
