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
const task = 'task-fixture';
const run = 'run-fixture';
const options = { skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to use Chromium', timeout: 30000 };

async function session(t, fixture) {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
   t.after(() => browser.close());
   const context = await browser.newContext({ locale: 'en-GB', viewport: { width: 1440, height: 900 } });
   const page = await context.newPage();
   page.setDefaultTimeout(6000);
   const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', mount + 'assets/')
      .replace('</head>', '<meta name="ato-board-session" content="retry-session"><meta name="ato-board-actions" content="true"></head>');
   await context.route(origin + '/**', async (route) => {
      const req = route.request();
      const url = new URL(req.url());
      const path = url.pathname;
      if (path.startsWith(mount + 'assets/')) {
         return route.fulfill({ path: fileURLToPath(new URL(path.slice(mount.length), release)) });
      }
      if (!path.includes('/api/')) return route.fulfill({ contentType: 'text/html', body: html });
      const headers = { 'ATO-Board-Session': 'retry-session' };
      const ok = (data) => route.fulfill({ headers, json: { schema_version: 1, ok: true, data } });
      const fail = (status, code, data) => route.fulfill({ headers, status, json: { schema_version: 1, ok: false, error: { code }, data } });
      if (path.endsWith('/board/capabilities')) {
         return ok({ can_act: true, can_submit: true, can_control: true, can_answer: false, task_sources: ['desk', fixture.source] });
      }
      if (req.method() === 'POST') {
         return fixture.post({ path, key: req.headers()['idempotency-key'], body: req.postDataJSON() }, { route, ok, fail });
      }
      if (path.endsWith('/repositories')) {
         await fixture.repositories;
         return ok({ repositories: [{ alias: 'local-demo' }] });
      }
      const selected = url.searchParams.get('source');
      const status = fixture.stopping ? 'stop_requested' : 'running';
      const card = { task_id: task, root_task_id: task, task_source: selected, kind: 'standalone',
         title: 'Retry fixture', raw_status: status, display_phase: fixture.stopping ? 'stopping' : 'running',
         run_id: run, generation: 1, allowed_actions: fixture.stopping ? ['inspect'] : ['inspect', 'stop'] };
      if (path.endsWith('/execution-board')) {
         return ok({ groups: selected ? [{ root: card, members: [], summary: {} }] : [],
            filters: {}, assigned_count: 0, snapshot_sequence: fixture.stopping ? 2 : 1 });
      }
      const binding = { task_id: task, task_source: selected };
      if (path.endsWith('/tasks/' + task)) return ok({ ...binding, status, run_id: run, generation: 1 });
      if (path.endsWith('/trace')) return ok({ ...binding, run_id: run, trace_version: 1, events: [] });
      if (path.endsWith('/activity')) return ok({ ...binding, events: [], has_more: false });
      if (path.endsWith('/inputs')) return ok({ ...binding, inputs: [] });
      return fail(503, 'TEMPORARY_UNAVAILABLE');
   });
   return page;
}

for (const firstResult of ['browser disconnect', 'gateway unresolved']) {
   test('STOP keeps its request after ' + firstResult, options, async (t) => {
      const writes = [], ledger = new Map();
      let stopVersion = 0;
      const fixture = { source: 'team', stopping: false, post(write, { route, ok, fail }) {
         assert.ok(write.path.endsWith('/stop'));
         writes.push(write);
         if (ledger.has(write.key)) return ok(ledger.get(write.key));
         const receipt = { Task: { ID: task }, State: 'prepared', Command: 'command-' + ++stopVersion,
            task_source: write.body.source, request_id: write.key };
         ledger.set(write.key, receipt);
         fixture.stopping = true;
         if (firstResult === 'browser disconnect') return route.abort('connectionreset');
         return fail(409, 'REQUEST_UNRESOLVED', { task_source: write.body.source, request_id: write.key });
      } };
      const page = await session(t, fixture);
      await page.goto(origin + mount + 'tasks/' + task + '?source=team');
      await page.getByRole('button', { name: 'Stop task', exact: true }).click();
      await page.getByText('The request outcome is still unconfirmed.').waitFor();
      const retry = page.getByRole('button', { name: 'Retry original request', exact: true });
      await retry.click();
      await page.getByText('Stop requested', { exact: true }).waitFor();
      assert.equal(writes.length, 2);
      assert.ok(writes[0].key);
      assert.deepEqual(writes[0].body, { source: 'team' });
      assert.deepEqual(writes[1], writes[0]);
      assert.equal(ledger.get(writes[1].key).Command, 'command-1');
      assert.equal(stopVersion, 1);
      assert.equal(await retry.count(), 0);
   });
}

test('STOP clears the request after a definitive rejection', options, async (t) => {
   const keys = [];
   const fixture = { source: 'team', post({ key, body }, { ok, fail }) {
      keys.push(key);
      if (keys.length === 1) return fail(409, 'IDEMPOTENCY_CONFLICT');
      return ok({ Task: { ID: task }, State: 'prepared', task_source: body.source, request_id: key });
   } };
   const page = await session(t, fixture);
   await page.goto(origin + mount + 'tasks/' + task + '?source=team');
   const stop = page.getByRole('button', { name: 'Stop task', exact: true });
   await stop.click();
   await page.getByRole('alert').filter({ hasText: /conflict/i }).waitFor();
   assert.equal(await page.getByRole('button', { name: 'Retry original request', exact: true }).count(), 0);
   await stop.click();
   await page.getByText('Stop requested', { exact: true }).waitFor();
   assert.equal(keys.length, 2);
   assert.notEqual(keys[0], keys[1]);
});

for (const replacement of [false, true]) {
   test('bare node creation retries with ' + (replacement ? 'a replacement source' : 'the original source'), options, async (t) => {
      const writes = [], ledger = new Map();
      const repoLoad = Promise.withResolvers();
      const fixture = { source: 'team', repositories: repoLoad.promise, post(write, { ok, fail }) {
         assert.ok(write.path.endsWith('/board/tasks'));
         writes.push(write);
         const [selected] = write.body.node.split(':');
         if (selected !== fixture.source) return fail(404, 'NOT_FOUND');
         if (ledger.has(write.key)) return ok(ledger.get(write.key));
         const receipt = { task_id: task, task_source: selected, request_id: write.key, node_ref: write.body.node };
         ledger.set(write.key, receipt);
         if (writes.length > 1) return ok(receipt);
         return fail(409, 'REQUEST_UNRESOLVED', receipt);
      } };
      const page = await session(t, fixture);
      await page.goto(origin + mount);
      const opener = page.getByRole('button', { name: 'Create task', exact: true }).first();
      await opener.click();
      const dialog = page.getByRole('dialog');
      const form = dialog.locator('form');
      const submit = dialog.getByRole('button', { name: 'Create task', exact: true });
      async function fillDraft() {
         await form.locator('[name=node]').fill('east');
         await form.locator('[name=repo]').fill('remote-demo');
         await form.locator('[name=objective]').fill('Verify the configured destination.');
         await form.locator('[name=authorization]').fill('Use the isolated fixture.');
         await form.locator('[name=acceptance]').fill('Confirm one admission.');
      }
      await fillDraft();
      const repoResponse = page.waitForResponse(response => response.url().endsWith('/repositories'));
      repoLoad.resolve();
      await repoResponse;
      await submit.click();
      await dialog.getByRole('alert').waitFor();
      assert.equal(writes[0].body.node, 'team:east');
      assert.equal(writes[0].body.repo, 'remote-demo');
      await page.keyboard.press('Escape');
      if (replacement) {
         fixture.source = 'other';
         const updated = page.waitForResponse(response => response.url().endsWith('/board/capabilities'));
         await page.getByRole('button', { name: 'Refresh', exact: true }).click();
         const caps = await (await updated).json();
         assert.deepEqual(caps.data.task_sources, ['desk', 'other']);
      }
      await opener.click();
      assert.equal(await form.locator('[name=repo]').inputValue(), 'remote-demo');
      await submit.click();
      if (replacement) {
         await dialog.getByRole('alert').waitFor();
         // Even an explicit rejection of the pinned destination cannot
         // turn the same draft into a new submission on the replacement.
         await submit.click();
         await dialog.getByRole('alert').waitFor();
         assert.deepEqual(writes.slice(1), [writes[0], writes[0]]);
         assert.equal(ledger.size, 1);
         assert.equal(new URL(page.url()).pathname, mount);
      } else {
         await page.waitForURL(url => url.searchParams.get('source') === 'team' && url.pathname.endsWith('/' + task));
         assert.deepEqual(writes, [writes[0], writes[0]]);
         assert.equal(ledger.size, 1);
         await dialog.waitFor({ state: 'hidden' });
         await page.goBack();
         await opener.click();
         await fillDraft();
         await submit.click();
         await dialog.waitFor({ state: 'hidden' });
         assert.notEqual(writes[2].key, writes[0].key);
      }
   });
}
