import assert from 'node:assert/strict';
import test from 'node:test';
import { createHTTPData } from '../src/board-data.ts';
import { readRoute, routeHref, viewTitles } from '../src/board-routes.ts';
import { translator } from '../src/locale.ts';
import { messages } from '../src/messages.ts';

const origin = 'https://ato.invalid';
const base = '/workbench/board/';
const api = '/workbench/api/v1/';
const signal = new AbortController().signal;
const envelope = (data) => Response.json({ ok: true, schema_version: 1, data, error: null });

test('github view routes round-trip through readRoute and routeHref', () => {
   assert.equal(viewTitles.github, 'githubTitle');
   const route = readRoute(new URL(origin + base + 'github'), base);
   assert.deepEqual(route, { view: 'github', filters: {} });
   assert.equal(routeHref(base, { view: 'github', filters: {} }), base + 'github');
});

test('github workbench copy exists in both languages', () => {
   assert.equal(translator('en')('githubTitle'), 'GitHub');
   assert.equal(translator('zh-CN')('githubTitle'), 'GitHub');
   assert.equal(translator('en')('githubOverview'), 'Overview');
   assert.equal(translator('zh-CN')('githubOverview'), '概览');
   assert.equal(translator('zh-CN')('githubSyncNow'), '立即同步');
   assert.equal(translator('zh-CN')('githubColorTag'), '颜色标签');
   assert.equal(translator('en')('githubColorTag'), 'Color tag');
   for (const [key, value] of Object.entries(messages)) {
      if (!key.startsWith('github')) continue;
      assert.equal(value.length, 2, `${key} must have an en and zh-CN entry`);
      assert.ok(value.every((text) => typeof text === 'string' && text.length > 0), `${key} must be non-empty`);
   }
});

test('github board read builds the authorized query', async () => {
   const calls = [];
   const data = createHTTPData(api, async (url, request) => {
      calls.push({ url, request });
      return envelope({ year: 2026, date: '2026-12-20', repos: [], available_repos: [], items: [], projects: [], heatmap: [], daily: { date: '2026-12-20', activities: [] }, sync_state: [] });
   });
   const board = await data.readGitHubBoard(2026, '2026-12-20', 'demo', signal);
   assert.equal(board.year, 2026);
   assert.equal(calls.length, 1);
   assert.equal(calls[0].url, api + 'github/board?year=2026&date=2026-12-20&repo=demo');
   assert.equal(calls[0].request.method, 'GET');
   assert.equal(calls[0].request.credentials, 'same-origin');
   await data.readGitHubBoard(2026, '2026-12-20', '', signal);
   assert.equal(calls[1].url, api + 'github/board?year=2026&date=2026-12-20');
});

test('github mutations send JSON bodies with idempotency keys', async () => {
   const calls = [];
   const data = createHTTPData(api, async (url, request) => {
      calls.push({ url, request });
      if (url.endsWith('/sync')) {
         return envelope({ repos: [{ repo: 'demo', full_name: 'acme/demo', status: 'success', items: 2, activities: 3 }], projects: 0 });
      }
      if (url.endsWith('/remove')) return envelope({});
      return envelope({ repo: 'demo', full_name: 'acme/demo', owner: 'acme', name: 'demo', default_branch: 'main', color_tag: 'blue', enabled: true, last_synced_at: '', open_prs: 0, open_issues: 0 });
   });

   const synced = await data.githubSync('demo', 'key-sync', signal);
   assert.equal(synced.repos[0].items, 2);
   assert.equal(calls[0].url, api + 'github/sync');
   assert.equal(calls[0].request.method, 'POST');
   assert.equal(calls[0].request.headers.get('Idempotency-Key'), 'key-sync');
   assert.equal(calls[0].request.headers.get('Content-Type'), 'application/json');
   assert.deepEqual(JSON.parse(calls[0].request.body), { repo: 'demo' });

   await data.githubAddRepo('demo', 'blue', 'key-add', signal);
   assert.equal(calls[1].url, api + 'github/repositories');
   assert.equal(calls[1].request.headers.get('Idempotency-Key'), 'key-add');
   assert.deepEqual(JSON.parse(calls[1].request.body), { repo: 'demo', color_tag: 'blue' });

   await data.githubAddRepo('demo', '', 'key-add-empty', signal);
   assert.deepEqual(JSON.parse(calls[2].request.body), { repo: 'demo' });

   await data.githubUpdateRepo('demo', { enabled: false }, 'key-update', signal);
   assert.equal(calls[3].url, api + 'github/repositories/demo/update');
   assert.deepEqual(JSON.parse(calls[3].request.body), { enabled: false });

   await data.githubUpdateRepo('demo', { color_tag: 'green' }, 'key-color', signal);
   assert.deepEqual(JSON.parse(calls[4].request.body), { color_tag: 'green' });

   await data.githubRemoveRepo('demo', 'key-remove', signal);
   assert.equal(calls[5].url, api + 'github/repositories/demo/remove');
   assert.equal(calls[5].request.headers.get('Idempotency-Key'), 'key-remove');
   assert.deepEqual(JSON.parse(calls[5].request.body), {});
});
