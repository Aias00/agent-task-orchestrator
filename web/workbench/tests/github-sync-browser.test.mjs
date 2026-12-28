import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';

const playwright = process.env.ATO_BOARD_PLAYWRIGHT;
const release = new URL('../release/', import.meta.url);
const base = '/local/workbench/board/';
const origin = 'https://ato.invalid';
const rawProjectWarning = 'Projects v2 read failed: uncontrolled upstream diagnostic';
const successRepos = [
   { repo: 'demo', full_name: 'acme/demo', status: 'success', items: 2, activities: 3 },
   { repo: 'docs', full_name: 'acme/docs', status: 'success', items: 3, activities: 4 },
];

test('packaged GitHub sync reports Projects v2 warnings and clears stale status on retry', {
   skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to run the listener-free browser fixture',
}, async () => {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
   try {
      const page = await browser.newPage({ locale: 'en-GB', viewport: { width: 1440, height: 900 } });
      page.setDefaultTimeout(5000);
      const errors = [];
      const syncs = [];
      page.on('pageerror', (error) => errors.push(error.message));
      const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', base + 'assets/');
      await page.route(origin + '/**', (route) => {
         const request = route.request();
         const { pathname } = new URL(request.url());
         const ok = (data) => route.fulfill({ json: { schema_version: 1, ok: true, data } });
         if (pathname.endsWith('/github/sync')) {
            syncs.push(request.postDataJSON());
            if (syncs.length === 1) return ok({ repos: successRepos, projects: 0, warnings: [rawProjectWarning] });
            if (syncs.length === 2) return ok({ repos: successRepos, projects: 4 });
            return ok({ repos: [successRepos[0], {
               repo: 'docs', full_name: 'acme/docs', status: 'error', error_message: 'repository fixture failure', items: 0, activities: 0,
            }], projects: 0, warnings: [rawProjectWarning] });
         }
         if (pathname.endsWith('/github/board')) {
            return ok({
               year: 2026, date: '2026-12-27', repos: [
                  { repo: 'demo', full_name: 'acme/demo', owner: 'acme', name: 'demo', default_branch: 'main', color_tag: 'blue', enabled: true, last_synced_at: '', open_prs: 0, open_issues: 0 },
                  { repo: 'docs', full_name: 'acme/docs', owner: 'acme', name: 'docs', default_branch: 'main', color_tag: 'green', enabled: true, last_synced_at: '', open_prs: 0, open_issues: 0 },
               ], available_repos: [], items: [], projects: [], heatmap: [], daily: { date: '2026-12-27', activities: [] }, sync_state: [],
            });
         }
         if (pathname.endsWith('/execution-board')) return ok({ groups: [], filters: {}, assigned_count: 0 });
         if (pathname.startsWith(base + 'assets/')) return route.fulfill({ path: fileURLToPath(new URL(pathname.slice(base.length), release)) });
         if (!pathname.startsWith(base)) return route.fulfill({ status: 404 });
         return route.fulfill({ contentType: 'text/html', body: html.replace('</head>', '<meta name="ato-board-actions" content="true"></head>') });
      });

      await page.goto(origin + base + 'github');
      const syncButton = page.locator('header').getByRole('button', { name: 'Sync now', exact: true });
      const status = page.locator('div[role="status"][aria-live="polite"]');
      await syncButton.waitFor();

      await syncButton.click();
      await status.filter({ hasText: 'Synced' }).waitFor();
      assert.equal(await status.textContent(), 'Synced 2 repositories and 5 items, but Projects v2 refresh failed.');
      assert.equal(await page.getByText(rawProjectWarning, { exact: false }).count(), 0);

      await syncButton.click();
      await page.getByText('Synced 2 repositories and 5 items.', { exact: true }).waitFor();
      assert.equal(await status.textContent(), 'Synced 2 repositories and 5 items.');

      await syncButton.click();
      await status.filter({ hasText: 'repository fixture failure' }).waitFor();
      assert.equal(await status.textContent(), 'Sync failed: repository fixture failure');
      assert.equal(await page.getByText('Synced 2 repositories and 5 items.', { exact: true }).count(), 0);
      assert.equal(await page.getByText(rawProjectWarning, { exact: false }).count(), 0);
      assert.deepEqual(syncs, [{}, {}, {}]);
      assert.deepEqual(errors, []);
   } finally {
      await browser.close();
   }
});
