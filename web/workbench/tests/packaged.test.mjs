import assert from 'node:assert/strict';
import { readFile, readdir } from 'node:fs/promises';
import { posix } from 'node:path';
import test from 'node:test';
import { BoardRequestError, canKeepPreviousPage, createHTTPData } from '../src/board-data.ts';
import { phaseInfo, sameTask, visibleColumns, visibleGroups } from '../src/board-model.ts';
import { mountPaths, readRoute, routeHref } from '../src/board-routes.ts';

const origin = 'https://ato.invalid';
const mount = '/cluster/workbench/board/';
const api = '/cluster/workbench/api/v1/';
const release = new URL('../release/', import.meta.url);
const readRelease = (file) => readFile(new URL(file, release), 'utf8');
const manifest = JSON.parse(await readRelease('manifest.json'));
const html = await readRelease('index.html');
const hashedAsset = /^assets\/[-\w]+-[-\w]{8}\.(js|css|woff2)$/;

function startupAssets(entry) {
   const visited = new Set();
   const files = new Set();
   function collect(key) {
      if (visited.has(key)) return;
      visited.add(key);
      const item = manifest[key];
      assert.ok(item, 'manifest entry missing: ' + key);
      files.add(item.file);
      for (const css of item.css ?? []) files.add(css);
      for (const imported of item.imports ?? []) collect(imported);
   }
   collect(entry);
   if (manifest['style.css']) collect('style.css');
   return [...files];
}

test('the shipped Vite page and manifest reference exactly the local hashed startup assets', async () => {
   const entry = manifest['index.html'];
   assert.equal(entry.isEntry, true);
   assert.match(entry.file, /\.js$/);
   const expected = startupAssets('index.html');
   assert.equal(expected.filter((file) => file.endsWith('.css')).length, 1);
   const htmlRefs = [...html.matchAll(/(?:src|href)="([^"]+)"/g)].map((match) => match[1]);
   assert.deepEqual(htmlRefs.toSorted(), expected.map((file) => './' + file).toSorted());
   assert.doesNotMatch(html, /<base\b|<script(?![^>]*\bsrc=)/i);
   assert.match(html, /<meta name="ato-board-base" content=""\s*\/>/);
   assert.match(html, /<meta name="ato-api-base" content=""\s*\/>/);

   const files = new Set();
   for (const item of Object.values(manifest)) {
      for (const file of [item.file, ...(item.assets ?? []), ...(item.css ?? [])]) {
         assert.match(file, hashedAsset);
         files.add(file);
      }
      for (const key of [...item.imports ?? [], ...item.dynamicImports ?? []]) assert.ok(manifest[key]);
   }
   assert.deepEqual((await readdir(new URL('assets/', release))).toSorted(), [...files].map((file) => posix.basename(file)).toSorted());
   for (const file of files) {
      const bytes = await readFile(new URL(file, release));
      assert.ok(bytes.length, file + ' is empty');
      if (file.endsWith('.woff2')) assert.equal(bytes.subarray(0, 4).toString('ascii'), 'wOF2');
   }
   const cssFile = expected.find((file) => file.endsWith('.css'));
   const css = await readRelease(cssFile);
   const resources = [...css.matchAll(/url\(\s*["']?([^)'"]+)["']?\s*\)/g)].map((match) => match[1]);
   assert.ok(resources.some((ref) => ref.endsWith('.woff2')), 'expected bundled fonts');
   assert.match(css, /prefers-reduced-motion/);
   for (const ref of resources.filter((url) => !url.startsWith('data:'))) {
      assert.doesNotMatch(ref, /^(?:\/|[a-z][a-z\d+.-]*:)/i);
      assert.ok(files.has(posix.join(posix.dirname(cssFile), ref)), ref + ' missing from the package');
   }
   const js = await readRelease(entry.file);
   assert.match(js, /execution-board/);
   assert.match(js, /If-None-Match/);
   assert.match(await readRelease('LICENSE-Circle.md'), /lndev-ui \| Circle Template/);
   assert.match(await readRelease('LICENSE-Geist.txt'), /SIL OPEN FONT LICENSE/i);
   assert.match(await readRelease('LICENSE-Tailwind-CSS.txt'), /Tailwind Labs/);
   assert.match(await readRelease('THIRD-PARTY.md'), /## react-dom - 19\./);
});

test('Go can anchor the manifest assets at a subpath during a full member deep-link refresh', () => {
   const target = { root_task_id: 'task-root', task_id: 'task-child + one', run_id: 'run-2' };
   const filters = { project_id: 'hello/world', display_phase: 'running', search: '检查 + 收据' };
   const href = routeHref(mount, { view: 'board', target, filters });
   const url = new URL(href, origin);
   assert.match(url.pathname, /^\/cluster\/workbench\/board\/tasks\/task-root\/task-child%20%2B%20one$/);
   assert.deepEqual(readRoute(url, mount), { view: 'board', target, filters });
   const startup = startupAssets('index.html').map((file) => new URL(mount + file, url.href));
   assert.ok(startup.every(({ pathname }) => pathname.startsWith(mount + 'assets/')));
   assert.deepEqual(mountPaths(origin, startup[0].href, mount, api), { base: mount, api });
   assert.deepEqual(mountPaths(origin, startup[0].href), { base: mount, api });
   assert.deepEqual(mountPaths(origin, origin + '/tools/assets/index.js'), { base: '/tools/', api: undefined });
   assert.throws(() => mountPaths(origin, startup[0].href, mount, '//other.invalid/api/'));
});

test('a standalone-task link retains its run, original view and filters', () => {
   const target = { root_task_id: 'task-one', task_id: 'task-one', run_id: 'run-1' };
   const route = { view: 'standalone', target, filters: { search: 'one' } };
   const url = new URL(routeHref(mount, route), origin);
   assert.equal(url.pathname, mount + 'tasks/task-one');
   assert.deepEqual(readRoute(url, mount), route);
   assert.equal(readRoute(new URL(mount + 'inbox', origin), mount).filters.assigned_to_me, true);
});

const makeCard = (task_id, display_phase, properties = {}) => ({
   root_task_id: 'task-parent', task_id, title: task_id, display_phase, ...properties,
});
const question = { item_type: 'question', occurrence_id: 'instance-1', can_answer: true };
const active = makeCard('task-active', 'running', { raw_status: 'completed', run_id: 'run-2' });
const answerable = makeCard('task-question', 'needs_input', { question });
const standalone = makeCard('task-alone', 'needs_input', { root_task_id: 'task-alone', question });
const page = {
   snapshot_seq: 8,
   inbox_count: 2,
   groups: [{
      root_task_id: 'task-parent', kind: 'parent', title: 'Root',
      cards: [
         active,
         makeCard('task-passed', 'passed'),
         answerable,
         makeCard('task-manual', 'awaiting_acceptance', { question }),
         makeCard('task-old', 'needs_input', { question: { ...question, occurrence_id: '' } }),
         makeCard('task-permission', 'needs_input', { question: { ...question, can_answer: false } }),
         makeCard('task-reconcile', 'reconciling', { question: { ...question, item_type: 'reconciliation' } }),
      ],
   }, {
      root_task_id: 'task-alone', kind: 'standalone', title: 'Standalone',
      cards: [standalone],
   }],
};

test('only current authorized questions from both task types are shown in Inbox', () => {
   const inbox = visibleGroups(page, 'inbox').flatMap(({ cards }) => cards);
   assert.deepEqual(inbox, [answerable, standalone]);
   assert.deepEqual(visibleGroups(page, 'standalone').flatMap(({ cards }) => cards), [standalone]);
});

test('columns follow the authorized phase and retries retain the same card identity', () => {
   const groups = visibleGroups(page, 'board');
   const columns = visibleColumns(groups, true).map(([phase]) => phase);
   assert.ok(columns.includes('running'));
   assert.ok(columns.includes('awaiting_acceptance'));
   assert.ok(!columns.includes('passed'));
   assert.ok(visibleColumns(groups, false).some(([phase]) => phase === 'passed'));
   assert.deepEqual(visibleColumns(groups, true, 'passed').map(([phase]) => phase), ['passed']);
   assert.ok(sameTask(active, { ...active, run_id: 'run-3' }));
   assert.ok(!sameTask(active, { ...active, root_task_id: 'task-elsewhere' }));
   assert.equal(phaseInfo('unknown-phase')[0], 'unknown');
});

test('the production HTTP adapter sends only reads, supports pagination and reuses ETag on 304', async () => {
   const calls = [];
   const responses = [
      Response.json(page, { headers: { ETag: '"v8"' } }),
      new Response(null, { status: 304 }),
      new Response(null, { status: 403 }),
      Response.json({ groups: [{ cards: null }] }),
   ];
   const data = createHTTPData(api, async (url, options) => {
      calls.push({ url, ...options });
      return responses.shift();
   });
   const signal = new AbortController().signal;
   const filters = readRoute(new URL(mount + 'inbox?search=a%26b&node=local', origin), mount).filters;
   const result = await data.readBoard(filters, 'next+page', undefined, signal);
   assert.deepEqual(result, { page, etag: '"v8"' });
   assert.deepEqual(await data.readBoard(filters, 'next+page', result.etag, signal), { notModified: true });
   await assert.rejects(data.readBoard(filters, 'next+page', result.etag, signal), (error) => {
      return error instanceof BoardRequestError && error.status === 403 && !canKeepPreviousPage(error);
   });
   await assert.rejects(data.readBoard({}, undefined, undefined, signal), /无法读取的数据/);
   assert.deepEqual(calls.map(({ method }) => method), ['GET', 'GET', 'GET', 'GET']);
   const url = new URL(calls[0].url, origin);
   assert.equal(url.pathname, api + 'execution-board');
   assert.deepEqual(Object.fromEntries(url.searchParams), {
      assigned_to_me: 'true', cursor: 'next+page', node: 'local', search: 'a&b',
   });
   assert.equal(calls[0].credentials, 'same-origin');
   assert.equal(calls[0].cache, 'no-store');
   assert.equal(calls[0].signal, signal);
   assert.equal(calls[0].headers.get('If-None-Match'), null);
   assert.equal(calls[1].headers.get('If-None-Match'), '"v8"');
   assert.ok(canKeepPreviousPage(new BoardRequestError(500)));
});
