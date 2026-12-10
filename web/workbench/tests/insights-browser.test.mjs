import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';

const playwright = process.env.ATO_BOARD_PLAYWRIGHT;
const release = new URL('../release/', import.meta.url);
const base = '/local/workbench/board/';
const origin = 'https://ato.invalid';
const project = 'project-insights';
const bucket = (display_phase, responsible, count) => ({ display_phase, responsible, count });
const running = [bucket('running', 'controller', 3), bucket('running', 'worker', 6)];
const inbox = [bucket('needs_input', 'human', 2)];
const standalone = [bucket('queued', 'node', 1), bucket('unknown', 'operator', 2)];
const matching = [...running, ...inbox, ...standalone];
const task = { task_id: 'task-current', root_task_id: 'task-current', kind: 'standalone', title: 'One task on this page',
   display_phase: 'running', responsible: 'worker' };
const summary = { matched_count: 1, total_count: 1, child_count: 0, passed: 0, active_workers: 1, observed_members: 1, execution_count: 1 };

test('packaged Insights uses all-page aggregates and applies read-only phase filters on desktop and mobile', {
   skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to run the listener-free browser fixture',
}, async () => {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
   try {
      const page = await browser.newPage({ locale: 'en-GB', viewport: { width: 1440, height: 900 } });
      page.setDefaultTimeout(5000);
      const requests = [];
      const errors = [];
      page.on('pageerror', (error) => errors.push(error.message));
      const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', base + 'assets/');
      await page.route(origin + '/**', (route) => {
         const request = route.request();
         const { pathname, searchParams } = new URL(request.url());
         if (pathname.includes('/api/v1/')) {
            requests.push({ method: request.method(), path: pathname, params: Object.fromEntries(searchParams) });
            assert.ok(pathname.endsWith('/execution-board'));
            const phase = searchParams.get('display_phase');
            const projectSelected = searchParams.has('project_id');
            const assigned = searchParams.has('assigned_to_me');
            const select = (buckets) => buckets.filter((bucket) => !phase || bucket.display_phase === phase);
            const insights = searchParams.get('search') === 'legacy' ? undefined : {
               matching: select(assigned ? inbox : projectSelected ? running : matching),
               standalone: select(projectSelected || assigned ? [] : standalone), inbox: select(projectSelected ? [] : inbox),
            };
            const groups = !assigned && (!phase || phase === 'running') ? [{
               project_id: projectSelected ? project : null, root: task, root_matched: true, members: [], summary,
            }] : [];
            return route.fulfill({ json: { schema_version: 1, ok: true, data: {
               groups, insights, snapshot_sequence: 1, assigned_count: 2, next_cursor: phase || searchParams.has('cursor') ? null : 'next',
               filters: { projects: [project], display_phases: ['running', 'queued', 'needs_input', 'unknown'], nodes: ['node-a'] },
            } } });
         }
         if (pathname.startsWith(base + 'assets/')) return route.fulfill({ path: fileURLToPath(new URL(pathname.slice(base.length), release)) });
         if (!pathname.startsWith(base)) return route.fulfill({ status: 404 });
         return route.fulfill({ contentType: 'text/html', body: html });
      });

      const trigger = page.getByRole('button', { name: 'Insights', exact: true });
      const desktop = page.getByRole('complementary', { name: 'Insights' });
      const chart = desktop.getByRole('group', { name: 'Tasks by execution phase and responsible party' });
      const table = desktop.getByRole('table', { name: 'Task count by phase and responsible party' });
      const bar = chart.getByRole('button', { name: 'Running, 9 tasks', exact: true });
      const row = table.getByRole('button', { name: 'Filter by Running', exact: true });
      const assertCount = async (panel, value) => panel.getByRole('status').filter({ hasText: value }).waitFor();
      const currentFilters = () => Object.fromEntries(new URL(page.url()).searchParams);

      await page.goto(origin + base + '?node=node-a&search=fixture');
      await page.getByRole('button', { name: 'Preview One task on this page' }).waitFor();
      assert.equal(await trigger.evaluate((button) => button.nextElementSibling.textContent.trim()), 'Display');
      await trigger.press('Enter');
      await assertCount(desktop, '14 tasks');
      assert.equal(requests.length, 1, 'opening Insights must not request more pages');
      assert.equal(await trigger.getAttribute('aria-expanded'), 'true');
      assert.equal(await desktop.getByText('Execution tasks · All pages', { exact: true }).count(), 1);
      assert.ok((await desktop.boundingBox()).x > (await page.getByRole('region', { name: 'Execution phases board' }).boundingBox()).x);
      assert.deepEqual(await bar.locator('[title]').evaluateAll((segments) => segments.map((segment) => segment.title)), ['Controller · 3', 'Worker · 6']);
      const runningRow = table.getByRole('row').filter({ has: page.getByRole('button', { name: 'Filter by Running', exact: true }) });
      assert.deepEqual(await runningRow.getByRole('cell').allTextContents(), ['9', '0', '3', '0', '6', '0']);

      await page.getByRole('button', { name: 'Next page', exact: true }).click();
      await assertCount(desktop, '14 tasks');
      assert.equal(requests.at(-1).params.cursor, 'next');
      await bar.press('Enter');
      await assertCount(desktop, '9 tasks');
      assert.deepEqual(currentFilters(), { node: 'node-a', search: 'fixture', display_phase: 'running' });
      assert.equal(await row.getAttribute('aria-pressed'), 'true');
      assert.equal(await documentIsFocused(page, 'board-insights-title'), true);
      await row.press('Space');
      await assertCount(desktop, '14 tasks');
      assert.deepEqual(currentFilters(), { node: 'node-a', search: 'fixture' });
      await page.goBack();
      await assertCount(desktop, '9 tasks');
      assert.equal(await row.getAttribute('aria-pressed'), 'true');
      await desktop.getByRole('button', { name: 'Clear phase filter' }).click();
      await assertCount(desktop, '14 tasks');

      await page.getByRole('button', { name: 'Standalone tasks', exact: true }).click();
      await desktop.getByText('Standalone tasks · All pages', { exact: true }).waitFor();
      await assertCount(desktop, '3 tasks');
      await page.getByRole('button', { name: /My inbox/ }).click();
      await assertCount(desktop, '2 tasks');
      assert.deepEqual(currentFilters(), { assigned_to_me: 'true' });
      await table.getByRole('button', { name: 'Filter by Needs an answer' }).click();
      await assertCount(desktop, '2 tasks');
      assert.deepEqual(currentFilters(), { assigned_to_me: 'true', display_phase: 'needs_input' });

      await page.goto(origin + base + '?project_id=' + project + '&display_phase=queued');
      await trigger.click();
      await assertCount(desktop, '0 tasks');
      await desktop.getByText('Project ' + project + ' · All pages', { exact: true }).waitFor();
      await desktop.getByText('No tasks match the current filters.', { exact: true }).waitFor();
      await desktop.getByRole('button', { name: 'Clear phase filter' }).click();
      await assertCount(desktop, '9 tasks');
      assert.deepEqual(currentFilters(), { project_id: project });

      await page.goto(origin + base + '?search=legacy');
      await trigger.click();
      await desktop.getByText('Insights are unavailable from this board API.', { exact: true }).waitFor();
      assert.equal(await desktop.getByRole('table').count(), 0);
      await desktop.getByRole('button', { name: 'Close', exact: true }).press('Escape');
      assert.equal(await trigger.evaluate((button) => document.activeElement === button), true);

      await page.setViewportSize({ width: 390, height: 760 });
      await page.goto(origin + base);
      await page.getByRole('combobox', { name: 'Interface language' }).selectOption('zh-CN');
      const mobileTrigger = page.getByRole('button', { name: '洞察', exact: true });
      await mobileTrigger.click();
      const mobile = page.getByRole('dialog', { name: '洞察', exact: true });
      await assertCount(mobile, '14 个任务');
      const { x, width } = await mobile.boundingBox();
      assert.ok(x >= 0 && x + width <= 390);
      await mobile.getByRole('button', { name: '按执行中筛选' }).press('Enter');
      await assertCount(mobile, '9 个任务');
      await page.keyboard.press('Escape');
      await mobile.waitFor({ state: 'hidden' });
      await page.waitForFunction(button => document.activeElement === button, await mobileTrigger.elementHandle());
      assert.ok(requests.every(({ method }) => method === 'GET'));
      assert.deepEqual(errors, []);
   } finally {
      await browser.close();
   }
});

function documentIsFocused(page, id) {
   return page.evaluate((id) => document.activeElement?.id === id, id);
}
