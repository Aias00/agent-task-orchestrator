import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';

const playwright = process.env.ATO_BOARD_PLAYWRIGHT;
const release = new URL('../release/', import.meta.url);
const base = '/local/workbench/board/';
const origin = 'https://ato.invalid';
const repos = [
   { repo: 'alpha', full_name: 'acme/alpha', owner: 'acme', name: 'alpha', default_branch: 'main', color_tag: 'blue', enabled: true, last_synced_at: '2026-12-27T08:00:00Z', open_prs: 2, open_issues: 3 },
   { repo: 'beta', full_name: 'acme/beta', owner: 'acme', name: 'beta', default_branch: 'main', color_tag: 'green', enabled: true, last_synced_at: '2026-12-27T09:00:00Z', open_prs: 5, open_issues: 7 },
];

test('packaged GitHub filter keeps authorized options while board content stays filtered', {
   skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to run the listener-free browser fixture',
}, async () => {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
   try {
      const page = await browser.newPage({ locale: 'en-GB', reducedMotion: 'reduce', viewport: { width: 1440, height: 900 } });
      page.setDefaultTimeout(5000);
      const reads = [];
      const syncs = [];
      const errors = [];
      const tracked = [...repos];
      let deniedRepo;
      let deniedStatus = 403;
      let delayedAll;
      let delayedRemoval;
      page.on('pageerror', (error) => errors.push(error.message));
      const wrap = (route, data) => route.fulfill({ json: { schema_version: 1, ok: true, data } });
      const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', base + 'assets/');
      await page.route(origin + '/**', async (route) => {
         const request = route.request();
         const { pathname, searchParams } = new URL(request.url());
         if (pathname.endsWith('/github/board')) {
            const repo = searchParams.get('repo') ?? '';
            reads.push(repo);
            if (repo === deniedRepo) {
               return route.fulfill({ status: deniedStatus, json: { schema_version: 1, ok: false, error: { code: 'FORBIDDEN' } } });
            }
            const selected = tracked.filter((entry) => !repo || entry.repo === repo);
            if (delayedAll && !repo) {
               const gate = delayedAll;
               delayedAll = undefined;
               gate.started.resolve();
               await gate.resume.promise;
               await wrap(route, { repos: [], items: [], projects: [], heatmap: [], sync_state: [] });
               gate.finished.resolve();
               return;
            }
            return wrap(route, {
               year: Number(searchParams.get('year')), date: searchParams.get('date'), repos: selected,
               available_repos: [], items: selected.map((entry) => ({
                  id: entry.repo, repo_full_name: entry.full_name, item_type: 'pr', number: entry.open_prs,
                  title: entry.full_name + ' pull request', state: 'OPEN', is_draft: false, author: 'fixture', labels: [],
                  url: '', created_at: '', updated_at: '',
               })),
               projects: [], heatmap: [], daily: { date: searchParams.get('date'), activities: [] },
               sync_state: selected.map((entry) => ({ scope: 'repo:' + entry.full_name, last_synced_at: entry.last_synced_at, status: 'success' })),
            });
         }
         if (pathname.endsWith('/github/sync')) {
            const body = request.postDataJSON();
            syncs.push(body);
            const entry = repos.find((candidate) => candidate.repo === body.repo);
            return wrap(route, { repos: [{ ...entry, status: 'success', items: 1, activities: 1 }], projects: 0 });
         }
         if (pathname.endsWith('/github/repositories/beta/remove')) {
            if (delayedRemoval) await delayedRemoval.promise;
            tracked.splice(tracked.findIndex((entry) => entry.repo === 'beta'), 1);
            return wrap(route, {});
         }
         if (pathname.includes('/api/v1/')) return wrap(route, {
            groups: [], snapshot_sequence: 1, assigned_count: 0, next_cursor: null,
            filters: { projects: [], display_phases: [], responsible: [], nodes: [] },
         });
         if (pathname.startsWith(base + 'assets/')) return route.fulfill({ path: fileURLToPath(new URL(pathname.slice(base.length), release)) });
         if (!pathname.startsWith(base)) return route.fulfill({ status: 404 });
         return route.fulfill({ contentType: 'text/html', body: html.replace('</head>', '<meta name="ato-board-actions" content="true"></head>') });
      });

      const filter = page.getByRole('combobox', { name: 'Repositories', exact: true });
      const panel = page.getByRole('tabpanel', { name: 'Repositories', exact: true });
      const options = () => filter.locator('option').evaluateAll((nodes) => nodes.map((node) => [node.value, node.textContent]));
      const boardResponse = (repo) => page.waitForResponse((response) => {
         const url = new URL(response.url());
         return response.request().method() === 'GET' && url.pathname.endsWith('/github/board') && (url.searchParams.get('repo') ?? '') === repo;
      });
      const selectedOptions = [['', 'All repositories'], ['alpha', 'acme/alpha'], ['beta', 'acme/beta']];
      const assertKpis = async (active, prs, issues) => {
         for (const [label, value] of [['Active repositories', active], ['Open PRs', prs], ['Open issues', issues]]) {
            const number = page.getByText(label, { exact: true }).locator('..').locator('..').locator('span.text-2xl');
            await number.filter({ hasText: new RegExp('^' + value + '$') }).waitFor();
         }
      };
      await page.goto(origin + base + 'github');
      await filter.waitFor();
      await page.getByRole('tab', { name: 'Repositories', exact: true }).click();
      await panel.locator('article').nth(1).waitFor();
      assert.deepEqual(await options(), selectedOptions);
      assert.deepEqual(reads, ['']);
      await assertKpis(2, 7, 10);

      await filter.selectOption('alpha');
      await panel.locator('article').nth(1).waitFor({ state: 'detached' });
      assert.match(await panel.locator('article').innerText(), /acme\/alpha/);
      assert.doesNotMatch(await panel.locator('article').innerText(), /acme\/beta/);
      assert.deepEqual(await options(), selectedOptions);
      assert.deepEqual(reads, ['', 'alpha']);
      await assertKpis(1, 2, 3);

      await filter.selectOption('beta');
      await panel.locator('article').filter({ hasText: 'acme/beta' }).waitFor();
      assert.equal(await panel.locator('article').count(), 1);
      assert.deepEqual(await options(), selectedOptions);
      assert.deepEqual(reads, ['', 'alpha', 'beta']);
      await assertKpis(1, 5, 7);

      const syncBoard = boardResponse('beta');
      await page.getByRole('button', { name: 'Sync now', exact: true }).click();
      await page.getByRole('status').filter({ hasText: 'Synced 1 repositories and 1 items.' }).waitFor();
      await syncBoard;
      await panel.locator('article').filter({ hasText: 'acme/beta' }).waitFor();
      assert.deepEqual(syncs, [{ repo: 'beta' }]);
      assert.deepEqual(reads, ['', 'alpha', 'beta', 'beta']);

      await filter.selectOption('');
      await panel.locator('article').nth(1).waitFor();
      assert.equal(await panel.locator('article').count(), 2);
      assert.deepEqual(await options(), selectedOptions);
      assert.deepEqual(reads, ['', 'alpha', 'beta', 'beta', '']);
      await assertKpis(2, 7, 10);

      await filter.selectOption('beta');
      await panel.locator('article').nth(1).waitFor({ state: 'detached' });
      const removeStart = reads.length;
      await page.getByRole('button', { name: 'Remove acme/beta', exact: true }).click();
      const removeBoard = boardResponse('');
      await page.getByRole('button', { name: 'Confirm remove beta', exact: true }).click();
      await removeBoard;
      await panel.locator('article').filter({ hasText: 'acme/beta' }).waitFor({ state: 'detached' });
      assert.deepEqual(await options(), selectedOptions.slice(0, 2));
      assert.deepEqual(reads.slice(removeStart), ['']);
      await assertKpis(1, 2, 3);
      tracked.push(repos[1]);
      await page.getByRole('button', { name: 'Refresh', exact: true }).click();
      await panel.locator('article').filter({ hasText: 'acme/beta' }).waitFor();
      assert.deepEqual(await options(), selectedOptions);
      assert.equal(reads.at(-1), '');

      for (const status of [401, 403, 404]) {
         deniedRepo = 'beta';
         deniedStatus = status;
         const deniedStart = reads.length;
         await filter.selectOption('beta');
         await page.getByRole('alert').waitFor();
         assert.deepEqual(await options(), selectedOptions.slice(0, 1), String(status));
         assert.equal(await panel.locator('article').count(), 0, String(status));
         assert.deepEqual(reads.slice(deniedStart), ['beta'], String(status));
         deniedRepo = undefined;
         const recoveredBoard = boardResponse('');
         await page.getByRole('button', { name: 'Retry', exact: true }).click();
         await recoveredBoard;
         await panel.locator('article').nth(1).waitFor();
         assert.deepEqual(await options(), selectedOptions);
         assert.deepEqual(reads.slice(deniedStart), ['beta', ''], String(status));
      }

      const pending = { started: Promise.withResolvers(), resume: Promise.withResolvers(), finished: Promise.withResolvers() };
      delayedAll = pending;
      await page.getByRole('button', { name: 'Next year', exact: true }).click();
      await pending.started.promise;
      const currentStart = reads.length;
      await filter.selectOption('beta');
      await assertKpis(1, 5, 7);
      pending.resume.resolve();
      await pending.finished.promise;
      await panel.locator('article').filter({ hasText: 'acme/beta' }).waitFor();
      assert.equal(await panel.locator('article').count(), 1);
      assert.deepEqual(await options(), selectedOptions);
      assert.deepEqual(reads.slice(currentStart), ['beta']);

      // The user can switch repositories while a removal is still pending.
      delayedRemoval = Promise.withResolvers();
      await page.getByRole('button', { name: 'Remove acme/beta', exact: true }).click();
      await page.getByRole('button', { name: 'Confirm remove beta', exact: true }).click();
      await filter.selectOption('alpha');
      await assertKpis(1, 2, 3);
      const afterRemoval = page.waitForResponse(response => new URL(response.url()).pathname.endsWith('/github/board'));
      delayedRemoval.resolve();
      await afterRemoval;
      assert.equal(await filter.inputValue(), 'alpha');
      assert.equal(reads.at(-1), 'alpha');
      assert.deepEqual(await options(), selectedOptions.slice(0, 2));
      assert.deepEqual(errors, []);
   } finally {
      await browser.close();
   }
});
