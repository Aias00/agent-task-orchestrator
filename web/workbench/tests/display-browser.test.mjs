import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';

const playwright = process.env.ATO_BOARD_PLAYWRIGHT;
const release = new URL('../release/', import.meta.url);
const base = '/local/workbench/board/';
const origin = 'https://ato.invalid';
const alpha = 'project-alpha';
const beta = 'project-beta';
const run = 'run-compile-fixture';
const answer = { assigned_to_me: true, allowed_actions: ['answer'], questions: [{ question_id: 'q', occurrence_id: 'occ' }] };
const task = (task_id, title, kind, display_phase, responsible, extra) => ({
   task_id, root_task_id: kind === 'standalone' ? task_id : 'parent', title, kind, display_phase, responsible, ...extra,
});
const parent = task('parent', 'Coordinator', 'parent', 'running', 'controller', {
   created_at: '2026-12-05T10:00:00Z', updated_at: '2026-12-05T11:00:00Z',
});
const compile = task('compile', 'Compile', 'child', 'running', 'worker', {
   run_id: run, last_observed_at: '2026-12-05T12:00:00Z', created_at: '2026-12-05T10:00:00Z', updated_at: null,
});
const handoff = task('question', 'Awaiting input', 'child', 'needs_input', 'human', answer);
const acceptance = task('acceptance', 'Acceptance fixture', 'final', 'awaiting_acceptance', 'human', answer);
const isolated = task('solo', 'Standalone', 'standalone', 'queued', 'worker');
const summary = { child_count: 2, passed: 0, max_parallel: 2, matched_count: 4, total_count: 4, observed_members: 1, active_workers: 1, execution_count: 1 };
const named = { id: 'view-fixture', name: 'Saved parent list', project_id: alpha, revision: 1, layout: 'list', execution: {
   view: 'board', group_by: 'parent', sort: 'authority', properties: ['id'], hide_passed: false,
} };

test('packaged Display controls work with passwordless reads and the existing named-view contract', {
   skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to run the listener-free browser fixture',
}, async () => {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
   try {
      const page = await browser.newPage({ locale: 'en-GB', viewport: { width: 1600, height: 900 } });
      page.setDefaultTimeout(4000);
      const writes = [];
      const errors = [];
      const memberQueries = [];
      let withViews = false;
      let withPagination = false;
      page.on('pageerror', (error) => errors.push(error.message));
      const wrap = (route, data) => route.fulfill({ json: { schema_version: 1, ok: true, data } });
      const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', base + 'assets/');
      await page.route(origin + '/**', (route) => {
         const request = route.request();
         const { pathname, searchParams } = new URL(request.url());
         if (pathname.includes('/api/v1/')) {
            if (request.method() !== 'GET') {
               const { view } = request.postDataJSON();
               writes.push({ path: pathname, view });
               return wrap(route, { ...view, id: 'view-new', revision: 1 });
            }
            if (pathname.endsWith('/views')) return wrap(route, { items: [named], has_more: false });
            if (!pathname.endsWith('/execution-board')) return wrap(route, {});
            const project = searchParams.get('project_id');
            const inbox = searchParams.get('assigned_to_me') === 'true';
            const groups = [
               { project_id: alpha, root: inbox ? { ...parent, ...answer, display_phase: 'needs_input' } : parent,
                  root_matched: !inbox, members: [compile, handoff], final_acceptance: acceptance, summary },
               { project_id: beta, root: isolated, root_matched: true, members: [], summary },
            ];
            if (withPagination) {
               const memberCursor = searchParams.get('member_cursor');
               const memberPage = Boolean(memberCursor);
               const rootPage = searchParams.has('cursor');
               const rootDetail = searchParams.has('root_task_id');
               const nextMember = 'member-' + searchParams.get('sort');
               if (memberPage) {
                  memberQueries.push(memberCursor);
                  if (memberCursor !== nextMember) {
                     return route.fulfill({ status: 409, json: { schema_version: 1, ok: false, error: { code: 'STALE_REQUEST' } } });
                  }
               }
               if (rootPage && searchParams.get('sort') === 'updated_asc') {
                  return route.fulfill({ status: 409, json: { schema_version: 1, ok: false, error: { code: 'STALE_REQUEST' } } });
               }
               const firstGroup = { ...groups[0], members: memberPage ? [handoff] : [compile], next_member_cursor: memberPage ? null : nextMember };
               return wrap(route, {
                  groups: rootPage ? [groups[1]] : [firstGroup],
                  snapshot_sequence: 1, assigned_count: 1, next_cursor: rootPage || rootDetail ? null : 'root-next',
                  filters: { projects: [alpha, beta], display_phases: ['running'] },
               });
            }
            return wrap(route, {
               groups: searchParams.has('search') ? [] : groups.filter((group) => !project || group.project_id === project),
               snapshot_sequence: 1, assigned_count: 1, next_cursor: null,
               filters: { projects: [alpha, beta], display_phases: ['running', 'queued', 'needs_input'], responsible: ['human', 'controller', 'worker'] },
            });
         }
         if (pathname.startsWith(base + 'assets/')) return route.fulfill({ path: fileURLToPath(new URL(pathname.slice(base.length), release)) });
         if (!pathname.startsWith(base)) return route.fulfill({ status: 404 });
         const caps = withViews ? '<meta name="ato-board-read-views" content="true"><meta name="ato-board-save-views" content="true">' : '';
         return route.fulfill({ contentType: 'text/html', body: html.replace('</head>', caps + '</head>') });
      });

      const board = page.getByRole('region', { name: 'Execution phases board' });
      const list = page.getByRole('region', { name: 'Task list' });
      const menu = page.getByRole('dialog', { name: 'Display' });
      const togglePanel = () => page.getByRole('button', { name: 'Display', exact: true }).click();
      const layout = (name) => page.getByRole('tab', { name, exact: true });
      const card = (scope, title) => scope.getByRole('button', { name: 'Preview ' + title, exact: true });
      const group = (name) => page.getByRole('region', { name, exact: true });
      const columns = () => board.getByTitle('Cards on this page').allTextContents();

      await page.goto(origin + base);
      await card(board, 'Compile').waitFor();
      assert.deepEqual(await columns(), ['1', '2', '0', '2', '0']);
      await togglePanel();
      await menu.getByRole('button', { name: 'List', exact: true }).click();
      assert.equal(await layout('List').getAttribute('aria-selected'), 'true');
      await menu.getByLabel('Group by', { exact: true }).selectOption('project');
      await card(group(alpha), 'Compile').waitFor();
      await card(group(beta), 'Standalone').waitFor();
      assert.equal(await card(group(beta), 'Compile').count(), 0);
      await menu.getByRole('button', { name: 'Run ID', exact: true }).click();
      await menu.getByRole('button', { name: 'Last observed', exact: true }).click();
      await card(list, 'Compile').getByText('Run ID · ' + run).waitFor();
      await card(list, 'Compile').locator('[title^="Last observed · "]').waitFor();
      const sorting = page.getByRole('combobox', { name: 'Sort', exact: true });
      await page.keyboard.press('Escape');
      await sorting.selectOption('title');
      await togglePanel();
      assert.deepEqual(await group(alpha).getByRole('button', { name: /^Preview / }).evaluateAll(nodes => nodes.map(n => n.getAttribute('aria-label'))),
         ['Preview Final acceptance · Acceptance fixture', 'Preview Awaiting input', 'Preview Compile', 'Preview Coordinator']);
      await menu.getByLabel('Show subtasks', { exact: false }).uncheck();
      await card(list, 'Compile').waitFor({ state: 'hidden' });
      await card(list, 'Coordinator').waitFor();
      await list.getByRole('button', { name: /Preview .*Acceptance fixture/ }).waitFor();
      await page.reload();
      await card(list, 'Coordinator').waitFor();
      assert.equal(await card(list, 'Compile').count(), 0);
      await togglePanel();
      await menu.getByLabel('Show subtasks', { exact: false }).check();
      await menu.getByLabel('Group by', { exact: true }).selectOption('responsible');
      await card(group('Worker'), 'Compile').waitFor();
      await card(group('Human'), 'Awaiting input').waitFor();
      await page.keyboard.press('Escape');
      await layout('Board').click();
      await card(group('Worker'), 'Compile').getByText('Run ID · ' + run).waitFor();
      await card(group('Worker'), 'Compile').locator('[title^="Last observed · "]').waitFor();
      assert.deepEqual(await columns(), ['1', '2', '0', '2', '0']);
      await togglePanel();
      assert.equal(await menu.getByRole('button', { name: 'Board', exact: true }).getAttribute('aria-pressed'), 'true');
      await menu.getByLabel('Group by', { exact: true }).selectOption('project');
      await page.keyboard.press('Escape');
      await page.reload();
      await card(group(alpha), 'Compile').getByText('Run ID · ' + run).waitFor();
      await card(group(beta), 'Standalone').waitFor();
      assert.equal(await card(group(alpha), 'Standalone').count(), 0);

      await page.getByRole('button', { name: 'Projects', exact: true }).click();
      assert.equal(await page.getByRole('button', { name: 'Display', exact: true }).count(), 0);
      await page.getByRole('link', { name: alpha, exact: true }).click();
      await page.getByRole('heading', { name: alpha, exact: true }).waitFor();
      await card(board, 'Compile').waitFor();
      assert.equal(await card(board, 'Standalone').count(), 0);
      await layout('List').click();
      await card(list, 'Coordinator').waitFor();
      await page.goBack();
      await page.getByRole('heading', { name: 'Projects', exact: true }).waitFor();
      await page.goForward();
      await card(list, 'Coordinator').waitFor();
      assert.equal(new URL(page.url()).searchParams.get('project_id'), alpha);

      const inbox = page.getByRole('button', { name: /My inbox/ });
      await inbox.click();
      await inbox.getByLabel('1 action item').waitFor();
      await card(list, 'Awaiting input').waitFor();
      assert.equal(await list.getByRole('button', { name: /^Preview / }).count(), 1);
      await togglePanel();
      await menu.getByRole('button', { name: 'Board', exact: true }).click();
      await menu.getByLabel('Group by', { exact: true }).selectOption('parent');
      await card(group('Parent task parent'), 'Awaiting input').waitFor();
      const byParent = group('Board by parent task');
      assert.deepEqual(await byParent.getByTitle('Cards on this page').allTextContents(), ['0', '0', '0', '1', '0']);
      assert.equal(await byParent.getByRole('button', { name: /^Preview / }).count(), 1);
      await page.reload();
      await card(group('Parent task parent'), 'Awaiting input').click();
      assert.equal(new URL(page.url()).pathname, base + 'tasks/parent/question');
      await page.goBack();
      await card(byParent, 'Awaiting input').waitFor();
      await page.getByRole('button', { name: 'Search', exact: true }).click();
      const search = page.getByRole('searchbox', { name: 'Search tasks' });
      await search.fill('missing');
      await search.press('Enter');
      await page.getByText('Nothing needs your attention.').waitFor();
      assert.deepEqual(await byParent.getByTitle('Cards on this page').allTextContents(), ['0', '0', '0', '0', '0']);
      const filteredURL = page.url();
      await togglePanel();
      await menu.getByRole('button', { name: 'Reset display' }).click();
      assert.equal(await layout('List').getAttribute('aria-selected'), 'true');
      assert.equal(page.url(), filteredURL);
      await page.reload();
      await page.getByText('Nothing needs your attention.').waitFor();
      assert.equal(await layout('List').getAttribute('aria-selected'), 'true');
      // A restored search starts with the field visible only because of the URL.
      await search.fill('another draft');
      assert.equal(page.url(), filteredURL);
      await search.selectText();
      await search.press('Backspace');
      await card(list, 'Awaiting input').waitFor();
      const clearedURL = new URL(filteredURL);
      clearedURL.searchParams.delete('search');
      assert.equal(page.url(), clearedURL.href);
      assert.ok(await search.evaluate(input => document.activeElement === input));
      await page.goBack();
      await page.getByText('Nothing needs your attention.').waitFor();
      assert.equal(await search.inputValue(), 'missing');
      await page.getByRole('combobox', { name: 'Interface language' }).selectOption('zh-CN');
      await page.getByRole('button', { name: '清除筛选（1）' }).waitFor();
      await page.getByRole('button', { name: '显示', exact: true }).click();
      await page.getByRole('dialog', { name: '显示' }).getByRole('button', { name: '重置显示', exact: true }).waitFor();
      assert.deepEqual(writes, []);

      withViews = true;
      await page.goto(origin + base + '?project_id=' + alpha);
      await page.getByRole('combobox', { name: '界面语言' }).selectOption('en');
      await togglePanel();
      await menu.getByRole('button', { name: named.name }).click();
      await card(group('Coordinator'), 'Compile').waitFor();
      assert.equal(await layout('List').getAttribute('aria-selected'), 'true');
      await menu.getByRole('button', { name: 'Run ID' }).click();
      await menu.getByLabel('Group by', { exact: true }).selectOption('responsible');
      const save = menu.getByRole('button', { name: 'Save current view as new' });
      await menu.getByText(/To save a named view, choose a shared grouping and sort order/).waitFor();
      assert.equal(await save.isDisabled(), true);
      assert.deepEqual(writes, []);
      await page.keyboard.press('Escape');
      await sorting.selectOption('project');
      await togglePanel();
      await menu.getByLabel('Group by', { exact: true }).selectOption('parent');
      assert.equal(await save.isDisabled(), true);
      await page.keyboard.press('Escape');
      await sorting.selectOption('created_asc');
      await togglePanel();
      await menu.getByRole('textbox', { name: 'View name', exact: true }).fill(named.name);
      await save.click();
      await menu.getByText('Saved revision 1', { exact: false }).waitFor();
      assert.deepEqual(writes, [{ path: '/local/workbench/api/v1/projects/' + alpha + '/views', view: {
         project_id: alpha, name: named.name, layout: 'list',
         execution: { view: 'board', hide_passed: false, group_by: 'parent', sort: 'created_asc', properties: ['id'] },
      } }]);

      withViews = false;
      withPagination = true;
      await page.goto(origin + base + '?sort=created_desc');
      await layout('List').click();
      await card(list, 'Compile').locator('time[datetime="2026-12-05T10:00:00Z"]').waitFor();
      await card(list, 'Compile').getByText('Updated · Unknown', { exact: true }).waitFor();
      assert.equal(await sorting.inputValue(), 'created_desc');
      const expectQuery = (fields, absent = []) => page.waitForRequest((request) => {
         const url = new URL(request.url());
         return url.pathname.endsWith('/execution-board') &&
            Object.entries(fields).every(([key, value]) => url.searchParams.get(key) === value) &&
            absent.every((key) => !url.searchParams.has(key));
      });
      await Promise.all([
         expectQuery({ sort: 'created_desc', root_task_id: 'parent', member_cursor: 'member-created_desc' }),
         page.getByRole('button', { name: 'Next members', exact: true }).click(),
      ]);
      await card(list, 'Awaiting input').waitFor();
      await Promise.all([
         expectQuery({ sort: 'updated_asc' }, ['cursor', 'root_task_id', 'member_cursor', 'search']),
         sorting.selectOption('updated_asc'),
      ]);
      await card(list, 'Compile').waitFor();
      await page.getByRole('button', { name: 'Next page', exact: true }).click();
      await page.getByText(/Task order changed/).waitFor();
      await page.getByRole('button', { name: 'First page', exact: true }).click();
      await card(list, 'Coordinator').click();
      const details = page.getByRole('link', { name: 'Full details', exact: true });
      assert.equal(new URL(await details.getAttribute('href'), origin).searchParams.get('sort'), 'updated_asc');
      await details.click();
      assert.equal(new URL(page.url()).searchParams.get('sort'), 'updated_asc');
      await page.goBack();
      assert.equal(await sorting.inputValue(), 'updated_asc');
      await page.goBack();
      assert.equal(await sorting.inputValue(), 'created_desc');
      await Promise.all([
         expectQuery({ sort: 'created_desc', cursor: 'root-next' }),
         page.getByRole('button', { name: 'Next page', exact: true }).click(),
      ]);
      await card(list, 'Standalone').waitFor();
      await page.getByRole('button', { name: 'Search', exact: true }).click();
      const filterSearch = page.getByRole('searchbox', { name: 'Search tasks' });
      await filterSearch.fill('fixture');
      await Promise.all([
         expectQuery({ sort: 'created_desc', search: 'fixture' }, ['cursor', 'member_cursor']),
         filterSearch.press('Enter'),
      ]);
      await Promise.all([
         expectQuery({ sort: 'created_desc' }, ['cursor', 'member_cursor', 'search']),
         filterSearch.fill(''),
      ]);
      await page.goto(origin + base + 'tasks/parent?sort=created_desc');
      const article = page.getByRole('article', { name: 'Task detail content' });
      const assignmentPages = article.getByRole('navigation', { name: 'Assignment pages' });
      const nextMembers = assignmentPages.getByRole('button', { name: 'Next members' });
      const previousMembers = assignmentPages.getByRole('button', { name: 'Previous members' });
      await Promise.all([
         expectQuery({ sort: 'created_desc', root_task_id: 'parent', member_cursor: 'member-created_desc' }),
         nextMembers.click(),
      ]);
      await article.getByRole('link', { name: /Awaiting input/ }).waitFor();
      await page.evaluate(() => {
         const url = new URL(location.href);
         url.searchParams.set('sort', 'updated_asc');
         history.pushState(null, '', url);
         dispatchEvent(new PopStateEvent('popstate'));
      });
      await article.getByRole('link', { name: /Compile/ }).waitFor();
      assert.equal(await previousMembers.isDisabled(), true);
      await Promise.all([
         expectQuery({ sort: 'updated_asc', root_task_id: 'parent', member_cursor: 'member-updated_asc' }),
         nextMembers.click(),
      ]);
      await article.getByRole('link', { name: /Awaiting input/ }).waitFor();
      assert.deepEqual(memberQueries, ['member-created_desc', 'member-created_desc', 'member-updated_asc']);

      // Clear a combination that has no matches without leaving My inbox.
      withPagination = false;
      const combined = origin + base + 'inbox?project_id=' + alpha + '&display_phase=running&responsible=worker&node=node-a&search=missing&sort=updated_desc';
      await page.goto(combined);
      await page.getByText('Nothing needs your attention.').waitFor();
      const clear = page.getByRole('button', { name: 'Clear filters (5)' });
      const removed = ['project_id', 'display_phase', 'responsible', 'node', 'search', 'cursor', 'member_cursor'];
      await clear.focus();
      await Promise.all([
         expectQuery({ assigned_to_me: 'true', sort: 'updated_desc' }, removed),
         clear.press('Enter'),
      ]);
      await card(list, 'Awaiting input').waitFor();
      assert.equal(page.url(), origin + base + 'inbox?assigned_to_me=true&sort=updated_desc');
      assert.equal(await page.getByRole('button', { name: /Clear filters/ }).count(), 0);
      assert.ok(await page.getByRole('combobox', { name: 'All projects' }).evaluate(el => document.activeElement === el));
      await page.goBack();
      await clear.waitFor();
      assert.equal(page.url(), combined);
      assert.equal(await search.inputValue(), 'missing');

      // Clearing a single filter from page two must restart pagination.
      withPagination = true;
      await page.goto(origin + base + '?node=node-a&sort=created_desc');
      await page.getByRole('button', { name: 'Next page', exact: true }).click();
      await card(list, 'Standalone').waitFor();
      await Promise.all([
         expectQuery({ sort: 'created_desc' }, removed),
         page.getByRole('button', { name: 'Clear filters (1)' }).click(),
      ]);
      await card(list, 'Compile').waitFor();
      assert.equal(await page.getByRole('button', { name: 'Previous page', exact: true }).isDisabled(), true);

      // A project can use server order while the main board has a saved sort.
      await page.goto(origin + base + '?project_id=' + alpha);
      await sorting.selectOption('authority');
      await page.goto(origin + base + '?project_id=' + alpha);
      assert.equal(await sorting.inputValue(), 'authority');
      const preferences = () => page.evaluate(() => localStorage.getItem('ato.workbench.display.v1'));
      const before = await preferences();
      await page.getByRole('button', { name: 'Clear filters (1)' }).click();
      assert.equal(await sorting.inputValue(), 'authority');
      assert.equal(await preferences(), before);
      await page.reload();
      assert.equal(await sorting.inputValue(), 'authority');
      assert.equal(await page.getByRole('button', { name: /Clear filters/ }).count(), 0);
      assert.equal(writes.length, 1);
      assert.deepEqual(errors, []);
   } finally {
      await browser.close();
   }
});

test('board drag selection clears across pagination and filter changes', {
   skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to run the listener-free browser fixture',
}, async () => {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
   try {
      const page = await browser.newPage({ locale: 'en-GB', viewport: { width: 1600, height: 900 } });
      page.setDefaultTimeout(4000);
      const errors = [];
      page.on('pageerror', (error) => errors.push(error.message));
      const wrap = (route, data) => route.fulfill({ json: { schema_version: 1, ok: true, data } });
      const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', base + 'assets/');
      const pageOneA = task('task-p1-a', 'Page one A', 'standalone', 'running', 'worker');
      const pageOneB = task('task-p1-b', 'Page one B', 'standalone', 'running', 'worker');
      const pageTwoA = task('task-p2-a', 'Page two A', 'standalone', 'running', 'worker');
      const laneFor = (project, root) => ({
         project_id: project, root, root_matched: true, members: [],
         summary: { child_count: 0, passed: 0, max_parallel: 1, matched_count: 1, total_count: 1, observed_members: 0, active_workers: 1, execution_count: 1 },
      });
      await page.route(origin + '/**', (route) => {
         const { pathname, searchParams } = new URL(route.request().url());
         if (pathname.endsWith('/api/v1/execution-board')) {
            const onSecond = searchParams.get('cursor') === 'page-2';
            const filtered = searchParams.get('project_id') === beta;
            const groups = filtered
               ? [laneFor(beta, pageTwoA)]
               : onSecond
                  ? [laneFor(beta, pageTwoA)]
                  : [laneFor(alpha, pageOneA), laneFor(alpha, pageOneB)];
            return wrap(route, {
               groups, snapshot_sequence: 1, assigned_count: 0,
               next_cursor: onSecond || filtered ? null : 'page-2',
               filters: { projects: [alpha, beta], display_phases: ['running'] },
            });
         }
         if (pathname.includes('/api/v1/')) return wrap(route, {});
         if (pathname.startsWith(base + 'assets/')) return route.fulfill({ path: fileURLToPath(new URL(pathname.slice(base.length), release)) });
         if (!pathname.startsWith(base)) return route.fulfill({ status: 404 });
         return route.fulfill({ contentType: 'text/html', body: html });
      });

      const dragSelectCards = async (firstLoc, lastLoc) => {
         const a = await firstLoc.boundingBox();
         const b = await lastLoc.boundingBox();
         assert.ok(a && b);
         await page.mouse.move(a.x - 10, a.y - 10);
         await page.mouse.down();
         await page.mouse.move(Math.max(a.x + a.width, b.x + b.width) + 10, Math.max(a.y + a.height, b.y + b.height) + 10, { steps: 5 });
         await page.mouse.up();
      };

      await page.goto(origin + base);
      const cardA = page.getByRole('button', { name: 'Preview Page one A', exact: true });
      const cardB = page.getByRole('button', { name: 'Preview Page one B', exact: true });
      await cardA.waitFor();
      await cardB.waitFor();

      await dragSelectCards(cardA, cardB);
      const bar = page.locator('[data-selection-bar]');
      await bar.waitFor();
      assert.match(await bar.innerText(), /2 selected/);

      await page.getByRole('button', { name: 'Next page', exact: true }).click();
      await page.getByRole('button', { name: 'Preview Page two A', exact: true }).waitFor();
      assert.equal(await bar.count(), 0);
      assert.equal(await page.locator('[data-board-card][data-selected="true"]').count(), 0);

      // Select on page 2, then change project filter; selection must clear.
      const cardTwo = page.getByRole('button', { name: 'Preview Page two A', exact: true });
      await dragSelectCards(cardTwo, cardTwo);
      await bar.waitFor();
      await page.getByRole('combobox', { name: 'All projects' }).click();
      await page.getByRole('option', { name: beta, exact: true }).click();
      await cardTwo.waitFor();
      assert.equal(await bar.count(), 0);

      // Escape still clears an active selection.
      await dragSelectCards(cardTwo, cardTwo);
      await bar.waitFor();
      await page.keyboard.press('Escape');
      assert.equal(await bar.count(), 0);
      assert.deepEqual(errors, []);
   } finally {
      await browser.close();
   }
});
