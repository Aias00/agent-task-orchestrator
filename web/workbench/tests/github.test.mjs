import assert from 'node:assert/strict';
import test from 'node:test';
import { createHTTPData } from '../src/data/board-data.ts';
import { readRoute, routeHref, viewTitles } from '../src/model/board-routes.ts';
import {
   buildHeatmapGrid,
   COLOR_PRESETS,
   filterTrackedItems,
   groupProjectItems,
   heatLevel,
   resolveRepoColor,
} from '../src/components/github/github-logic.ts';
import { translator } from '../src/i18n/locale.ts';
import { messages } from '../src/i18n/messages.ts';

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

test('github heatmap grid aligns weeks on Monday and maps 12 month columns', () => {
   const layout = buildHeatmapGrid(2026, [
      { date: '2026-01-01', count: 2, commits: 1, prs: 1, issues: 0 },
      { date: '2026-12-31', count: 7, commits: 5, prs: 1, issues: 1 },
   ]);
   assert.equal(layout.cells.length, layout.weeks * 7);
   assert.equal(layout.monthCols.length, 12);
   assert.equal(layout.monthCols[0].month, 1);
   assert.equal(layout.monthCols[11].month, 12);
   const jan1 = layout.cells.find((cell) => cell.date === '2026-01-01');
   assert.ok(jan1?.inYear);
   assert.equal(jan1?.day?.count, 2);
   assert.equal(heatLevel(0), 0);
   assert.equal(heatLevel(1), 1);
   assert.equal(heatLevel(3), 2);
   assert.equal(heatLevel(6), 3);
   assert.equal(heatLevel(7), 4);
});

test('github item filters, color presets and project grouping work cleanly', () => {
   assert.ok(COLOR_PRESETS.length >= 6);
   assert.equal(resolveRepoColor('#2563EB'), '#2563EB');
   assert.equal(resolveRepoColor('blue'), '#3B82F6');
   assert.equal(resolveRepoColor('unknown-color'), '#10B981');

   const sample = [
      { id: '1', repo_full_name: 'acme/ato', item_type: 'pr', number: 42, title: 'Add GitHub view', state: 'OPEN', is_draft: false, author: 'alice', labels: ['ui', 'feature'], url: 'https://github.com/acme/ato/pull/42', created_at: '', updated_at: '' },
      { id: '2', repo_full_name: 'acme/ato', item_type: 'issue', number: 19, title: 'Fix sync retry', state: 'CLOSED', is_draft: false, author: 'bob', labels: ['bug'], url: 'https://github.com/acme/ato/issues/19', created_at: '', updated_at: '' },
   ];
   assert.equal(filterTrackedItems(sample, '', 'pr', 'all').length, 1);
   assert.equal(filterTrackedItems(sample, '#19', 'all', 'CLOSED').length, 1);
   assert.equal(filterTrackedItems(sample, 'feature', 'all', 'OPEN').length, 1);
   assert.equal(filterTrackedItems(sample, 'nonexistent', 'all', 'all').length, 0);

   const grouped = groupProjectItems([
      { id: 'p1', project_id: 'proj-1', project_title: 'Roadmap', repo_full_name: 'acme/ato', content_type: 'Issue', content_number: 19, title: 'Fix sync retry', status_name: 'In Progress', priority: 'P1', iteration: 'Sprint 4', url: '', updated_at: '' },
      { id: 'p2', project_id: 'proj-1', project_title: 'Roadmap', repo_full_name: 'acme/ato', content_type: 'PullRequest', content_number: 42, title: 'Add GitHub view', status_name: '', priority: '', iteration: '', url: '', updated_at: '' },
   ], 'Untitled', 'Ungrouped');
   assert.equal(grouped.length, 1);
   assert.deepEqual(grouped[0].groups.map((g) => g.status).sort(), ['In Progress', 'Ungrouped']);
});
