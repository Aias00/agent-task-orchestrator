import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';

const playwright = process.env.ATO_BOARD_PLAYWRIGHT;
const release = new URL('../release/', import.meta.url);
const base = '/local/workbench/board/';
const origin = 'https://ato.invalid';
const fixture = JSON.parse(await readFile(new URL('../../../testdata/parity/github_evidence.json', import.meta.url)));
const head = 'a'.repeat(40);
const repo = { repo: 'alpha', full_name: 'acme/alpha', color_tag: 'blue', last_synced_at: '', enabled: true, open_prs: 1, open_issues: 0 };
const sample = {
   repo_full_name: repo.full_name, number: 42, head_sha: head, evidence_complete: true,
   evidence_synced_at: '2026-12-28T16:03:00Z', review_decision: 'REVIEW_REQUIRED', rollup_state: 'PENDING',
   check_status: 'running', history_complete: false, history_incomplete_reason: 'observed_only',
};
const parity = (name) => fixture.reviews.find((r) => r.name === name);
const internal = ['aligned', 'diverged', 'incomparable'].map((comparison, i) => ({
   task_id: 'task-visible-' + i, run_id: 'run-' + i, product_id: 'product-' + i, review_round: 3, verdict: 'approve',
   state: 'completed', comparison, accepted: true, commit: [head, 'b'.repeat(40), ''][i], host_checks: [{ criterion: 'offline', state: 'passed' }],
}));

function evidence(review) {
   return {
      ...sample, evidence_version: 1, review_status: review.expected, evidence_complete: !review.incomplete,
      changes_requested: review.blocked, stale_pending_rereview: review.stale,
      reviews: review.states.map((entry, index) => {
         const [author, state, sha] = entry.split(' ');
         return { review_id: String(index), author, state, commit_sha: sha === 'H' ? head : 'c'.repeat(40), stale: sha !== 'H' };
      }),
      checks: fixture.cancellations.map(({ job, expected }, index) => ({
         check_id: String(index), name: 'job-' + job.id, status: 'COMPLETED', conclusion: 'CANCELLED',
         started_at: job.started_at, completed_at: job.completed_at, result: expected, evidence_ref: 'job/' + job.id,
         details_url: 'javascript:alert(1)',
      })).concat([{ check_id: 'latest', name: 'matrix', run_attempt: 2, is_latest: true, status: 'QUEUED', result: 'running' }]),
      history: [{ check_id: 'old', name: 'matrix', run_attempt: 1, is_latest: false, conclusion: 'FAILURE', result: 'failed' }],
      internal,
   };
}

test('packaged PR evidence separates cached and control calls, external observations and authorized task products', {
   skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to run the listener-free browser fixture',
}, async () => {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
   try {
      const page = await browser.newPage({ locale: 'en-GB', reducedMotion: 'reduce', viewport: { width: 1440, height: 900 } });
      page.setDefaultTimeout(5000);
      const calls = [];
      const errors = [];
      let detail = evidence(parity('disagreement and old'));
      let actions = true;
      page.on('pageerror', (error) => errors.push(error.message));
      const wrap = (route, data) => route.fulfill({ json: { schema_version: 1, ok: true, data } });
      const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', base + 'assets/');
      await page.route(origin + '/**', async (route) => {
         const request = route.request();
         const { pathname, searchParams } = new URL(request.url());
         if (pathname.endsWith('/github/board')) return wrap(route, {
            year: Number(searchParams.get('year')), date: searchParams.get('date'), repos: [repo], available_repos: [],
            items: [{ ...sample, id: 'pr', item_type: 'pr', title: 'Review this change', state: 'OPEN', author: 'fixture', labels: [], url: '', created_at: '', updated_at: '', evidence: detail }],
            projects: [], heatmap: [], daily: { date: searchParams.get('date'), activities: [] }, sync_state: [],
         });
         if (pathname.endsWith('/github/pr-evidence')) {
            calls.push({ method: request.method(), params: Object.fromEntries(searchParams), body: request.postData(), key: request.headers()['idempotency-key'] });
            return wrap(route, detail);
         }
         if (pathname.includes('/api/v1/')) return wrap(route, {
            groups: [], snapshot_sequence: 1, assigned_count: 0, next_cursor: null,
            filters: { projects: [], display_phases: [], responsible: [], nodes: [] },
         });
         if (pathname.startsWith(base + 'assets/')) return route.fulfill({ path: fileURLToPath(new URL(pathname.slice(base.length), release)) });
         if (!pathname.startsWith(base)) return route.fulfill({ status: 404 });
         return route.fulfill({ contentType: 'text/html', body: html.replace('</head>', '<meta name="ato-board-actions" content="' + actions + '"></head>') });
      });

      const show = async () => {
         await page.goto(origin + base + 'github');
         await page.getByRole('tab', { name: 'Tracked items' }).click();
         await page.getByText('PR evidence', { exact: true }).waitFor();
      };
      const open = page.getByRole('button', { name: /PR evidence/ });
      const refresh = page.getByRole('button', { name: 'Refresh PR' });
      await show();
      assert.equal(calls.length, 0);
      await open.click();
      await page.getByText('task-visible-0', { exact: false }).waitFor();
      assert.deepEqual(calls.map(c => [c.method, c.params]), [['GET', { repo: 'alpha', number: '42' }]]);
      const content = await page.locator('body').innerText();
      for (const label of ['Reviewers disagree', 'Changes requested', 'Awaiting review', 'job-' + fixture.cancellations[0].job.id,
         'Cancelled before execution', 'Cancelled during execution', 'Cancelled at an unknown stage', 'Earlier attempt', 'Latest attempt',
         'FAILURE', 'QUEUED', 'observed_only', 'Commit matches', 'Commit differs', 'Incomparable', 'product-1', 'run-1', '3 · approve', 'offline']) {
         assert.ok(content.includes(label), 'missing ' + label + ' in ' + content);
      }
      assert.equal(await page.locator('a[href^="javascript:"]').count(), 0);
      assert.match(content, /CI · running/);
      assert.ok(content.includes('c'.repeat(40)));

      detail = { ...evidence(parity('incomplete')), evidence_version: 2, evidence_incomplete_reason: 'checks_truncated', internal: [] };
      await refresh.click();
      await page.getByText('Unavailable', { exact: true }).waitFor();
      assert.equal(calls[1].method, 'POST');
      assert.ok(calls[1].key);
      assert.deepEqual(JSON.parse(calls[1].body), { repo: 'alpha', number: 42, refresh: true });
      assert.match(await open.innerText(), /checks_truncated/);
      assert.doesNotMatch(await page.locator('body').innerText(), /task-visible|approved_current/);
      actions = false;
      await show();
      await open.click();
      await page.getByText('Unavailable', { exact: true }).waitFor();
      assert.equal(await refresh.count(), 0);
      assert.deepEqual(calls.map(c => c.method), ['GET', 'POST', 'GET']);
      for (const review of fixture.reviews) {
         detail = { ...evidence(review), evidence_version: 2, internal: [] };
         await open.click();
         await open.click();
         await page.getByText('Unavailable', { exact: true }).waitFor();
         const visible = await open.innerText();
         if (review.incomplete) assert.match(visible, /unknown_incomplete/);
         if (review.blocked) assert.match(visible, /Changes requested/);
         if (review.stale) assert.match(visible, /Awaiting review/);
         if (review.incomplete || review.stale || review.blocked) assert.doesNotMatch(visible, /Approved on this commit/);
         if (review.name === 'dismissal') assert.match(await page.locator('body').innerText(), /DISMISSED/);
      }
      detail = {
         ...evidence(parity('incomplete')), evidence_version: 2,
         internal: [{ ...internal[0], accepted: false }, { ...internal[1], commit: '' }],
         evidence_incomplete_reason: 'attempt_order_unknown',
         checks: ['source-A', 'source-B'].map((source, i) => ({
            source_id: source, check_id: String(i), is_latest: null, name: 'same-name',
            status: 'COMPLETED', conclusion: i ? 'SUCCESS' : 'FAILURE', result: i ? 'passed' : 'failed',
         })),
      };
      await open.click();
      await open.click();
      await page.getByText('offline · passed', { exact: true }).first().waitFor();
      const uncertain = await page.locator('body').innerText();
      assert.match(uncertain, /Acceptance unconfirmed/);
      assert.match(uncertain, /Incomparable/);
      assert.match(uncertain, /attempt_order_unknown/);
      assert.match(uncertain, /source-A/);
      assert.match(uncertain, /source-B/);
      assert.doesNotMatch(uncertain, /Commit matches|Commit differs|Latest attempt/);
      assert.deepEqual(errors, []);
   } finally {
      await browser.close();
   }
});

test('detail and refresh denials revoke the entire board generation', {
   skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to run the listener-free browser fixture',
}, async (t) => {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
   const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', base + 'assets/');
   const context = await browser.newContext({ locale: 'en-GB', reducedMotion: 'reduce', viewport: { width: 1440, height: 900 } });
   const detail = evidence(fixture.reviews[0]);
   const row = (n) => ({
      ...sample, number: n, id: 'pr-' + n, item_type: 'pr', title: 'Change ' + n, state: 'OPEN',
      author: 'fixture', labels: [], url: '', created_at: '', updated_at: '', evidence: sample,
   });
   try {
      for (const method of ['GET', 'POST']) {
         for (const status of [401, 403, 404]) {
            await t.test(method + ' ' + status, async () => {
               const page = await context.newPage();
               page.setDefaultTimeout(5000);
               const errors = [];
               page.on('pageerror', (e) => errors.push(e.message));
               let revoked = false;
               let boards = 0;
               // An adapter that delivers a response even after abort lets us
               // check the authorization fence independently of network timing.
               await page.addInitScript(({ detail, method, status }) => {
                  const original = window.fetch;
                  window.calls = [];
                  window.aborted = [];
                  window.late = [];
                  window.phase = 'initial';
                  window.fetch = async (url, init) => {
                     if (!url.includes('/github/pr-evidence')) return original(url, init);
                     const number = init.method === 'POST' ? JSON.parse(init.body).number : Number(new URL(url, location.href).searchParams.get('number'));
                     const kind = init.method;
                     window.calls.push([number, kind, window.phase]);
                     if (window.phase === 'denied' && number === 43 && kind === method) {
                        return new Response('{}', { status });
                     }
                     const id = window.phase + '-' + number;
                     if (window.phase === 'holding') {
                        init.signal.addEventListener('abort', () => window.aborted.push(kind));
                        await new Promise(resolve => window.late.push(resolve));
                     }
                     const data = { ...detail, number, internal: [{ ...detail.internal[0], task_id: id }] };
                     return Response.json({ schema_version: 1, ok: true, data });
                  };
               }, { detail, method, status });
               await page.route(origin + '/**', async (route) => {
                  const { pathname, searchParams } = new URL(route.request().url());
                  const ok = data => route.fulfill({ json: { schema_version: 1, ok: true, data } });
                  if (pathname.endsWith('/github/board')) {
                     boards++;
                     return ok({
                        year: Number(searchParams.get('year')), date: searchParams.get('date'),
                        repos: revoked ? [] : [repo], available_repos: [],
                        items: revoked ? [] : [row(42), row(43), row(44), row(45)].filter(item =>
                           status !== 404 || boards === 1 || item.number !== 43),
                        projects: [], heatmap: [], daily: { date: searchParams.get('date'), activities: [] }, sync_state: [],
                     });
                  }
                  if (pathname.includes('/api/v1/')) return ok({
                     groups: [], snapshot_sequence: 1, assigned_count: 0, next_cursor: null,
                     filters: { projects: [], display_phases: [], responsible: [], nodes: [] },
                  });
                  if (pathname.startsWith(base + 'assets/')) return route.fulfill({ path: fileURLToPath(new URL(pathname.slice(base.length), release)) });
                  return route.fulfill({ contentType: 'text/html', body: html.replace('</head>', '<meta name="ato-board-actions" content="true"></head>') });
               });
               await page.goto(origin + base + 'github');
               await page.getByRole('tab', { name: 'Tracked items' }).click();
               const item = (n) => page.locator('li').filter({ hasText: 'Change ' + n });
               const expand = (n) => item(n).getByRole('button', { name: /PR evidence/ }).click();
               const write = (n) => item(n).getByRole('button', { name: 'Refresh PR' });
               const visible = id => page.getByText(id, { exact: false }).waitFor();
               await expand(42);
               await visible('initial-42');
               if (method === 'POST') {
                  await expand(43);
                  await visible('initial-43');
               }
               await expand(45);
               await visible('initial-45');
               await page.evaluate(() => { window.phase = 'holding'; });
               await expand(44);
               await write(45).click();
               await page.waitForFunction(() => window.late.length === 2);
               revoked = status === 403 && method === 'GET';
               const before = boards;
               await page.evaluate(() => { window.phase = 'denied'; });
               if (method === 'GET') await expand(43);
               else await write(43).click();
               await page.waitForFunction(() => window.aborted.length === 2);
               assert.deepEqual(await page.evaluate(() => window.aborted.sort()), ['GET', 'POST']);
               await page.getByText('initial-42', { exact: false }).waitFor({ state: 'detached' });
               await page.evaluate(() => window.late.forEach(f => f()));
               await page.evaluate(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve))));
               assert.doesNotMatch(await page.locator('body').innerText(), /initial-|holding-/);
               if (status === 401) {
                  assert.equal(boards, before);
                  await page.getByRole('button', { name: 'Retry' }).click();
               } else {
                  assert.ok(boards > before, 'visibility was not rechecked');
               }
               if (revoked) {
                  assert.equal(await item(42).count(), 0);
                  revoked = false;
                  await page.reload();
                  await page.getByRole('tab', { name: 'Tracked items' }).click();
               }
               await page.evaluate(() => { window.phase = 'restored'; });
               await expand(42);
               await visible('restored-42');
               if (status === 404) assert.equal(await item(43).count(), 0);
               if (status === 403 && method === 'POST') {
                  assert.equal(await page.getByRole('button', { name: 'Refresh PR' }).count(), 0);
                  assert.deepEqual(await page.evaluate(() => window.calls.filter(([, , phase]) => phase === 'restored')),
                     [[42, 'GET', 'restored']]);
               }
               assert.doesNotMatch(await page.locator('body').innerText(), /initial-|holding-/);
               assert.deepEqual(await page.evaluate(() => window.calls.at(-1)), [42, 'GET', 'restored']);
               assert.deepEqual(errors, []);
               await page.close();
            });
         }
      }
   } finally {
      await browser.close();
   }
});
