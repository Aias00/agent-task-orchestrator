import assert from 'node:assert/strict';
import { readFile, readdir } from 'node:fs/promises';
import { posix } from 'node:path';
import test from 'node:test';
import { mountPaths, readRoute, resolvedTaskRoute, routeHref } from '../src/model/board-routes.ts';
import { createHTTPData } from '../src/data/board-data.ts';

const origin = 'https://ato.invalid';
const mount = '/cluster/workbench/board/';
const api = '/cluster/workbench/api/v1/';
const release = new URL('../release/', import.meta.url);
const readRelease = (file) => readFile(new URL(file, release), 'utf8');
const manifestText = await readRelease('.vite/manifest.json');
const manifest = JSON.parse(manifestText);
const html = await readRelease('index.html');
const hashedAsset = /^assets\/[-\w]+-[-\w]{8}\.(js|css|woff2|png)$/;

test('a historical member link resolves before native detail reads and preserves its selection', async () => {
   const old = 'task-00000000000000000000000000000001';
   const child = 'task-00000000000000000000000000000002';
   const root = 'task-00000000000000000000000000000003';
   const member = 'task-00000000000000000000000000000004';
   const run = 'run-00000000000000000000000000000005';
   const route = readRoute(new URL(origin + mount + 'tasks/' + old + '/' + child + '?source=old-edge&occurrence_id=decision&run=' + run), mount);
   const data = createHTTPData(api, async path => {
      const endpoint = new URL(path, origin);
      if (endpoint.pathname === api + 'board/task-link') {
         assert.deepEqual(Object.fromEntries(endpoint.searchParams), { source: 'old-edge', root_task_id: old, task_id: child });
         return Response.json({ schema_version: 1, ok: true, data: { root_task_id: root, task_id: member } });
      }
      assert.equal(endpoint.pathname, api + 'tasks/' + root);
      assert.deepEqual(Object.fromEntries(endpoint.searchParams), { child_task_id: member });
      return Response.json({ schema_version: 1, ok: true, data: { task_id: member } });
   });
   const signal = new AbortController().signal;
   const target = resolvedTaskRoute(route, await data.resolveTaskLink(route.target, signal)).target;
   assert.deepEqual(target, { root_task_id: root, task_id: member, run_id: run, occurrence_id: 'decision' });
   assert.equal((await data.readTaskData(target, '', {}, signal)).task_id, member);
});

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
   assert.doesNotMatch(manifestText, /\.\.\//);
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
   const js = (await Promise.all(expected.filter((file) => file.endsWith('.js')).map(readRelease))).join('\n');
   assert.match(js, /execution-board/);
   assert.match(js, /If-None-Match/);
   assert.ok(js.includes('https://github.com/Aias00/agent-task-orchestrator'));
   const logo = await readFile(new URL('../../../docs/assets/logo.svg', import.meta.url), 'utf8');
   assert.match(logo, /viewBox="0 0 32 32"/);
   assert.doesNotMatch(logo, /<script|\bhref=|<image|<foreignObject/i);
   const paths = [...logo.matchAll(/<path\b[^>]*\bd="([^"]+)"/g)];
   assert.ok(paths.length > 0 && paths.every(([, d]) => js.includes(d)), 'expected the complete README logo in the board bundle');
   const favicon = manifest['ato-favicon.png'].file;
   assert.ok(entry.assets.includes(favicon) && js.includes(posix.basename(favicon)));
   assert.deepEqual(await readFile(new URL(favicon, release)), await readFile(new URL('../ato-favicon.png', import.meta.url)));
   assert.match(await readRelease('LICENSE-Circle.md'), /lndev-ui \| Circle Template/);
   assert.match(await readRelease('LICENSE-Geist.txt'), /SIL OPEN FONT LICENSE/i);
   assert.match(await readRelease('LICENSE-Tailwind-CSS.txt'), /Tailwind Labs/);
   assert.match(await readRelease('THIRD-PARTY.md'), /## react-dom - 19\./);
});

test('the shipped Workbench includes the shadcn/ui and scroll-bar MIT notices', async () => {
   const notice = await readRelease('NOTICE.md');
   assert.equal(notice, await readFile(new URL('../public/NOTICE.md', import.meta.url), 'utf8'));
   const scrollBarManifest = new URL(import.meta.resolve('react-remove-scroll-bar/package.json'));
   const { name, version, author, license: declaration } = JSON.parse(await readFile(scrollBarManifest, 'utf8'));
   const scrollBar = 'react-remove-scroll-bar 2.3.8';
   const authorCredit = author.split(' <')[0];
   const packageFiles = await readdir(new URL('.', scrollBarManifest));
   assert.equal(`${name} ${version}`, scrollBar);
   assert.equal(authorCredit, 'Anton Korzunov');
   assert.equal(declaration, 'MIT');
   assert.equal(packageFiles.some((file) => /^(licen[cs]e|copying|notice)\b/i.test(file)), false);
   const mit = (await readRelease('LICENSE-Circle.md')).split('\n').slice(4).join('\n');
   for (const [project, file, attribution] of [
      ['shadcn/ui', 'LICENSE-shadcn-ui.txt', 'Copyright (c) 2023 shadcn'],
      [scrollBar, 'LICENSE-react-remove-scroll-bar.txt', `${scrollBar}\nAuthor: ${authorCredit}`],
   ]) {
      const license = await readRelease(file);
      assert.equal(license, 'MIT License\n\n' + attribution + '\n\n' + mit);
      assert.ok(notice.includes('## ' + project + '\n\n```text\n' + license + '```\n'));
      assert.equal(license, await readFile(new URL('../public/' + file, import.meta.url), 'utf8'));
   }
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
