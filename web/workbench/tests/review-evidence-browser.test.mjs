import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';

const playwright = process.env.ATO_BOARD_PLAYWRIGHT;
const options = { skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to use Chromium', timeout: 30_000 };
const release = new URL('../release/', import.meta.url);
const origin = 'https://ato.invalid';
const base = '/workbench/board/';
const api = '/workbench/api/v1/';
const parent = 'task-' + '1'.repeat(32);
const child = 'task-' + '2'.repeat(32);
const run = 'run-' + '3'.repeat(32);
const product = 'product-' + 'a'.repeat(64);
const earlier = 'product-' + 'b'.repeat(64);
const occurrence = { task_id: child, question_id: 'budget', kind: 'answer', occurrence_id: 'review-occurrence', run_id: run, generation: 4 };
const budgetText = 'Grant more review rounds? Latest findings: Finding title 1, Finding title 5, Finding title 0, Finding title 2.';
const budgetRow = { task_id: child, request_id: 'budget', kind: 'review_budget', question: budgetText, occurrence };
const items = ['major', 'blocker', 'minor', 'nit', 'major', 'blocker'].map((severity, i) => ({
   id: 'F' + i, severity, category: 'correctness', file: 'src/file' + i + '.ts', lines: 'L' + (10 + i),
   title: 'Finding title ' + i, evidence: 'Original observation ' + i, required_fix: 'Requested change ' + i,
}));
const members = [{ member_id: 'worker-a', state: 'completed', finding_count: 3 }, { member_id: 'worker-b', state: 'completed', finding_count: 3 }];
const ref = { review_id: 53, round: 2, reviewer_kind: 'codex', product_id: product, run_id: run, verdict: 'request_changes', finding_count: 6 };
const group = { group_id: 71, round: 2, complete: true, members, config_sha256: 'f'.repeat(64),
   product_id: product, run_id: run, verdict: 'request_changes', finding_count: 6 };

function responsePage(query, records, idKey) {
   const cursor = Number(query.cursor || 0);
   const limit = Number(query.limit || 20);
   const remaining = idKey ? records.filter(r => r[idKey] > cursor) : records.slice(cursor);
   const items = remaining.slice(0, limit);
   const more = items.length < remaining.length;
   return { task_id: child, section: query.section, items, total: records.length,
      next_cursor: more ? idKey ? items.at(-1)[idKey] : cursor + items.length : null, has_more: more };
}

async function fixture(t, { panel = false, locale = 'en-GB', budget = false, inspectBudget = false, receiptOnly = false, observeEval = false } = {}) {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
   t.after(() => browser.close());
   const page = await browser.newPage({ locale, viewport: { width: 390, height: 760 } });
   if (observeEval) await page.addInitScript(() => {
      const fetch = window.fetch;
      window.fetch = (url, init) => {
         if (new URL(url, location.href).searchParams.get('section') === 'run_eval') window.evalReadSignal = init.signal;
         return fetch(url, init);
      };
   });
   page.setDefaultTimeout(5000);
   const errors = [], calls = [];
   page.on('pageerror', error => errors.push(error.message));
   const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', base + 'assets/')
      .replace('</head>', '<meta name="ato-board-actions" content="true"></head>');
   const state = { current: panel ? group : receiptOnly ? { ...ref, round: 1 } : ref, snapshot: 1, compare: false, pending: budget || inspectBudget ? [budgetRow] : [],
      reason: budget || inspectBudget ? undefined : 'REVIEW_CHANGES_REQUESTED' };
   await page.route('**/*', async route => {
      const req = route.request();
      const url = new URL(req.url());
      if (url.origin !== origin) return route.abort();
      if (!url.pathname.startsWith(api)) {
         if (url.pathname.startsWith(base + 'assets/')) return route.fulfill({ path: fileURLToPath(new URL(url.pathname.slice(base.length), release)) });
         if (url.pathname.startsWith(base)) return route.fulfill({ contentType: 'text/html', body: html });
         return route.abort();
      }
      const path = url.pathname.slice(api.length), q = Object.fromEntries(url.searchParams);
      calls.push({ method: req.method(), path, q, body: req.postData() });
      const ok = data => route.fulfill({ json: { schema_version: 1, ok: true, data } });
      const fail = (status, code = 'UNAVAILABLE') => route.fulfill({ status, json: { ok: false, error: { code } } });
      if (req.method() !== 'GET') return fail(405);
      const current = state.current;
      const selected = state.product ?? current.product_id;
      const taskPath = 'tasks/' + parent;
      if (path === 'execution-board') {
         const card = { task_id: child, root_task_id: parent, kind: 'child', title: 'Evidence fixture', run_id: run,
            generation: 4, product_id: selected, display_phase: 'blocked', raw_status: 'blocked', assigned_to_me: budget,
            allowed_actions: budget ? ['answer', 'stop'] : ['inspect'], can_resume_after_answer: budget,
            questions: budget || inspectBudget ? [{ question_id: 'budget', occurrence_id: occurrence.occurrence_id }] : [] };
         return ok({ snapshot_sequence: state.snapshot, assigned_count: Number(budget), filters: {}, groups: [{
            root: { task_id: parent, root_task_id: parent, title: 'Fixture workflow', display_phase: 'running', kind: 'parent' },
            members: [card], summary: {},
         }] });
      }
      if (path === taskPath && q.overview) return ok({ task_id: parent, children: [] });
      if (path === taskPath && q.child_task_id === child) {
         if (state.holdStatus) await state.holdStatus;
         if (state.taskHidden) return fail(404, 'NOT_FOUND');
         if (state.resumed) return ok({ task_id: child, parent_task_id: parent, role: 'child', status: 'blocked',
            execution: { run_id: state.laterRound.run_id }, generation: 4, product: { run_id: state.laterRound.run_id, product_id: state.laterRound.product_id } });
         // The public single-review summary may omit the numeric ID.
         const single = { ...current, ...(receiptOnly ? { receipt_id: 'first-round-receipt', current: null } : { current: true }) };
         delete single.review_id;
         return ok({ task_id: child, parent_task_id: parent, role: 'child', status: 'blocked', run_id: run, generation: 4,
            reason: state.reason, pending: state.pending, product: { run_id: run, product_id: selected, commit: 'commit-42' },
            ...(panel ? { review_panel: { ...current, current: true } } : { review: single }) });
      }
      if (path === taskPath + '/reviews') {
         if (q.child_task_id !== child) return fail(403);
         if (q.section === 'legacy' || q.section === 'groups') {
            const key = panel ? 'group_id' : 'review_id';
            const prior = { ...current, [key]: 49, product_id: earlier, round: 1, finding_count: 2 };
            const unrelated = Array.from({ length: 20 }, (_, i) => ({ ...current, [key]: i + 1, run_id: 'other' }));
            const history = current.round > 1 ? [prior] : [];
            if (state.laterRound) history.push({ ...current, [key]: 92, round: current.round + 1, ...state.laterRound });
            return ok(responsePage(q, [...unrelated, ...history, current, { ...current, [key]: 90, product_id: 'unrelated', verdict: 'approve' }]
               .sort((a, b) => a[key] - b[key]), key));
         }
         const id = Number(q.review_id || q.group_id);
         if (id === 49 && state.historyDenied) {
            await state.historyDenied;
            return fail(404, 'NOT_FOUND');
         }
         let findings;
         if (id === 49) findings = state.priorFindings ?? [{ ...items[1], title: 'Earlier finding', evidence: 'Earlier raw record' }, items[5]];
         else if (id !== current.review_id && id !== current.group_id) return fail(404);
         else if (q.member_id) findings = items.map((row, i) => ({ ...row, id: 'member-F' + i, title: 'Member record ' + q.member_id }))
            .filter((_, i) => members[i % 2].member_id === q.member_id);
         else findings = items.map((row, i) => ({ ...row, ...(panel && { sources: [{ member_id: members[i % 2].member_id, finding_id: 'member-F' + i }] }) }));
         if (id === 65) findings = findings.map(row => ({ ...row, evidence: 'Replacement product evidence ' + row.id }));
         if (state.missingEvidence) findings = findings.map(row => ({ ...row, evidence: undefined, required_fix: undefined }));
         const delayed = state.delay && q.cursor === '5';
         if (delayed) {
            state.pageStarted();
            await state.delay;
         }
         if (state.denied) return fail(403);
         const result = responsePage(q, findings);
         try {
            await ok({ ...result, ...(panel ? { group_id: id, member_id: q.member_id ?? null }
               : { review_id: id, run_id: run, product_id: id === 49 ? earlier : current.product_id }),
               ...state.wrongPage });
         } finally {
            if (delayed) state.pageFinished();
         }
         return;
      }
      if (path === 'tasks/' + child + '/goal') {
         if (state.goalError) return fail(state.goalError);
         return ok(state.goal ?? { task_id: child, anchor_task_id: parent, objective: 'Preserve archived exports' });
      }
      if (path === taskPath + '/evidence') {
         if (q.section === 'spec') return ok({ task_id: child, spec: { worker_contract: { objective: 'Check the archive reader' } } });
         if (q.section === 'checks') return ok({ task_id: child, run_id: run, generation: 4, product_id: state.checkProduct ?? selected,
            check_id: 'check-fixture', state: 'finished', result: { passed: true, event_id: 42, receipt_ids: ['check-receipt'] } });
         if (q.section === 'run_eval') {
            if (state.holdEval) await state.holdEval;
            if (state.evalHidden) return fail(404, 'NOT_FOUND');
            if (state.evalDenied) return fail(401, 'UNAUTHORIZED');
            return ok({ task_id: child, run_id: run, generation: 4,
               rework: [{ round: 2, previous_round: 1, receipt_ids: [state.compare ? 'check-receipt' : 'unrelated-receipt'],
                  new_blockers: ['Finding title 1'], possible_repeat_blockers: ['Finding title 5'], resolved_blockers: 1,
                  blocking_findings: 2, advisory_findings: 4, ...state.report }] });
         }
         return ok({ task_id: child });
      }
      if (path.endsWith('/inbox')) return ok({ task_id: parent, requests: [budgetRow] });
      if (path.endsWith('/trace')) return ok({ task_id: child, run_id: run, trace_version: 1, events: [] });
      if (path.endsWith('/activity/stream')) return route.fulfill({ contentType: 'text/event-stream', body: '' });
      if (path.endsWith('/activity')) return ok({ summary: { run_id: run, status: 'blocked', review_trend: [] }, events: [] });
      if (path.endsWith('/inputs')) return ok({ task_id: child, inputs: [] });
      return fail(404);
   });
   await page.goto(origin + base + 'tasks/' + parent + '/' + child);
   const toggle = page.locator('summary').filter({ hasText: locale === 'en-GB' ? 'Review details' : '审阅详情' });
   await toggle.waitFor();
   const details = toggle.locator('..');
   t.after(() => {
      assert.deepEqual(errors, []);
      assert.deepEqual(calls.filter(c => c.method !== 'GET' || c.body !== null), []);
      assert.ok(calls.filter(c => c.path.endsWith('/reviews')).every(c => c.path === 'tasks/' + parent + '/reviews' && c.q.child_task_id === child));
   });
   const reviews = () => calls.filter(c => c.path.endsWith('/reviews')).map(c => c.q);
   assert.deepEqual(reviews(), []);
   return { page, details, toggle, state, reviews, calls };
}

test('budget question opens all six single-review findings in blocking order without submitting a decision', options, async t => {
   const { page, details, toggle, reviews } = await fixture(t, { budget: true });
   const answer = page.locator('form').filter({ hasText: 'Grant more review rounds?' });
   assert.equal(await answer.locator('textarea').inputValue(), '+1');
   await toggle.focus();
   await page.keyboard.press('Enter');
   await details.getByText(/host checks passed for this product/).waitFor();
   await details.getByText(/Preserve archived exports/).waitFor();
   await details.getByText('2 blocking · 4 advisory').waitFor();
   const current = details.getByRole('region', { name: 'Current round 2' });
   assert.ok((await current.getByRole('link').getAttribute('href')).includes('review_id=53'));
   const next = current.getByRole('button', { name: 'Next finding' });
   const previous = current.getByRole('button', { name: 'Previous finding' });
   assert.ok(await previous.isDisabled());
   for (const [i, n] of [1, 5, 0, 2, 3, 4].entries()) {
      await current.getByText('Finding ' + (i + 1) + ' of 6', { exact: true }).waitFor();
      await current.getByText('Finding title ' + n, { exact: true }).waitFor();
      assert.equal(await current.getByRole('heading', { level: 4 }).count(), 1);
      assert.match(await current.innerText(), new RegExp('src/file' + n + '\\.ts · L' + (10 + n)));
      await current.getByText('Original observation ' + n).waitFor();
      await current.getByText('Requested change ' + n).waitFor();
      if (i < 5) { await next.focus(); await page.keyboard.press('Enter'); }
   }
   assert.ok(await next.isDisabled());
   await previous.click();
   await current.getByText('Finding title 3').waitFor();
   assert.deepEqual(reviews().map(q => [q.section, q.review_id, q.cursor]), [
      ['legacy', undefined, '0'], ['legacy', undefined, '20'], ['findings', '53', '0'], ['findings', '53', '5'],
   ]);
   await details.getByText('Compare with previous round').click();
   await details.getByText('Earlier raw record').waitFor();
   await details.getByText(/Comparison unavailable/).waitFor();
   assert.equal(await details.getByText(/Possible repeated blockers/).count(), 0);
   const bounds = await details.boundingBox();
   assert.ok(bounds.x >= 0 && bounds.x + bounds.width <= 391);
   await details.getByRole('button', { name: 'Leave budget undecided' }).click();
   assert.equal(await details.getAttribute('open'), null);
   assert.ok(await toggle.evaluate(node => document.activeElement === node));
   assert.equal(await answer.locator('textarea').inputValue(), '+1');
   assert.ok(await answer.getByRole('button', { name: 'Grant rounds and resume' }).isEnabled());
});

test('panel comparison, original finding references and incomplete member records stay scoped', options, async t => {
   const { page, details, toggle, state, reviews } = await fixture(t, { panel: true, locale: 'zh-CN' });
   state.compare = true;
   await toggle.click();
   const current = details.getByRole('region', { name: '当前第 2 轮' });
   await current.getByText('2 条阻塞 · 4 条建议').waitFor();
   await current.getByText('member_id worker-b · finding_id member-F1').waitFor();
   await details.getByRole('button', { name: '对照上一轮' }).click();
   await current.getByText('新增阻塞项 · Finding title 1').waitFor();
   await current.getByText('疑似重复阻塞项 · Finding title 5').waitFor();
   await current.getByText(/本轮未再出现 · 1 条/).waitFor();
   await current.getByLabel('审阅来源').selectOption('findings/worker-b');
   await current.getByText('Member record worker-b').waitFor();
   await current.getByText('finding_id member-F1', { exact: true }).waitFor();
   assert.equal(await current.getByText('member_id worker-b · finding_id member-F1').count(), 0);
   state.denied = true;
   await current.getByLabel('审阅来源').selectOption('findings/worker-a');
   await details.getByText('无权读取证据。').waitFor();
   assert.equal(await details.getByText('Earlier raw record').count(), 0);
   state.denied = false;
   state.current = { ...group, group_id: 84, complete: false, verdict: null, members: [members[0], { member_id: 'unfinished', state: 'running' }] };
   state.snapshot++;
   await page.getByRole('button', { name: '刷新任务状态' }).click();
   await toggle.click();
   await details.getByText(/审阅组不完整/).waitFor();
   assert.equal(await details.getByText('Member record worker-b').count(), 0);
   assert.equal(reviews().filter(q => q.group_id === '84').length, 0);
   await details.getByLabel('审阅来源').selectOption('findings/worker-a');
   await details.getByText('Member record worker-a').waitFor();
   assert.deepEqual(reviews().filter(q => q.group_id === '84').map(q => [q.member_id, q.section]), [['worker-a', 'findings']]);
});

test('late old-product page, mismatched metadata, historical receipts and denied reads cannot replace the selection', options, async t => {
   const { page, details, toggle, state, reviews } = await fixture(t);
   let release;
   const started = new Promise(resolve => { state.pageStarted = resolve; });
   const finished = new Promise(resolve => { state.pageFinished = resolve; });
   state.delay = new Promise(resolve => { release = resolve; });
   await toggle.click();
   await started;
   state.current = { ...ref, review_id: 65, product_id: earlier };
   state.snapshot++;
   state.checkProduct = product;
   state.delay = undefined;
   await page.getByRole('button', { name: 'Refresh task status' }).click();
   await toggle.click();
   await details.getByText('review_id 65').waitFor();
   await details.getByText('Finding 1 of 6').waitFor();
   release();
   await finished;
   await details.getByText('Replacement product evidence F1').waitFor();
   assert.equal(await details.getByText('review_id 53').count(), 0);
   assert.equal(await details.getByText(/host checks passed for this product/).count(), 0);
   state.wrongPage = { product_id: product };
   await toggle.click(); await toggle.click();
   await details.getByText(/Unknown review for this product/).waitFor();
   assert.equal(await details.getByText('Original observation 1').count(), 0);
   state.wrongPage = undefined;
   state.denied = true;
   await toggle.click(); await toggle.click();
   await details.getByText('Evidence inaccessible.').waitFor();
   assert.equal(await details.getByText(/Replacement product evidence/).count(), 0);
   state.product = product;
   state.snapshot++;
   await page.getByRole('button', { name: 'Refresh task status' }).click();
   const requests = reviews().length;
   await toggle.click();
   await details.getByText(/binding is historical or has changed/).waitFor();
   assert.equal(reviews().length, requests);
});

test('legacy metadata gaps, invalid cursors and incorrect panel selectors leave findings unknown', options, async t => {
   const { page, details, toggle, state, reviews } = await fixture(t, { panel: true });
   state.missingEvidence = true;
   await toggle.click();
   await details.getByText('Finding 1 of 6').waitFor();
   assert.deepEqual(await details.locator('dd').allTextContents(), ['Unknown', 'Unknown']);
   state.missingEvidence = false;
   await toggle.click();
   state.wrongPage = { group_id: 70 };
   await toggle.click();
   await details.getByText(/Unknown review for this product/).waitFor();
   state.wrongPage = { next_cursor: 0, has_more: true };
   await toggle.click(); await toggle.click();
   await details.getByText(/Review records are incomplete/).waitFor();
   assert.equal(await details.getByText('2 blocking · 4 advisory').count(), 0);
   state.wrongPage = { group_id: 71, member_id: 'worker-b' };
   await details.getByLabel('Review source').selectOption('findings/worker-a');
   await details.getByText(/Unknown review for this product/).waitFor();
   assert.equal(await details.getByText('Member record worker-a').count(), 0);
   const requests = reviews().length;
   state.current = { ...group, product_id: undefined };
   state.product = product;
   await page.getByRole('button', { name: 'Refresh task status' }).click();
   await toggle.click();
   await details.getByText(/Unknown review for this product/).waitFor();
   assert.equal(reviews().length, requests);
});

test('a product-matched receipt with current null never authorizes a current round', options, async t => {
   const { details, toggle, state, reviews } = await fixture(t, { receiptOnly: true, budget: true });
   for (const later of [false, true]) {
      state.laterRound = later;
      await toggle.click();
      const label = later ? 'Round 1 · historical receipt' : 'Round 1 · current round unconfirmed';
      const receipt = details.getByRole('region', { name: label, exact: true });
      await receipt.getByText('Original observation 1').waitFor();
      await receipt.getByText('review_id 53').waitFor();
      assert.equal(await details.getByText(/host checks passed for this product|Current round [0-9]/).count(), 0);
      assert.equal(await details.getByRole('button', { name: 'Compare with previous round' }).count(), 0);
      await toggle.click();
   }
   assert.deepEqual([...new Set(reviews().filter(q => q.section === 'findings').map(q => q.review_id))], ['53']);
});

test('a hidden history 404 clears the open review and cancels its pending comparison', options, async t => {
   const { details, toggle, page, state, reviews } = await fixture(t, { observeEval: true, budget: true });
   const form = page.locator('form').filter({ hasText: budgetText });
   const grant = page.getByRole('button', { name: 'Grant rounds and resume' });
   await form.locator('textarea').fill('+7');
   await toggle.click();
   await details.getByText('Original observation 1').waitFor();
   let finishEval, denyHistory;
   state.holdEval = new Promise(resolve => { finishEval = resolve; });
   state.historyDenied = new Promise(resolve => { denyHistory = resolve; });
   const pending = page.waitForRequest(req => new URL(req.url()).searchParams.get('section') === 'run_eval');
   await details.getByRole('button', { name: 'Compare with previous round' }).click();
   await pending;
   let allowStatus;
   state.holdStatus = new Promise(resolve => { allowStatus = resolve; });
   const recheck = page.waitForRequest(isChildStatus);
   denyHistory();
   await recheck;
   assert.equal(await form.count(), 0);
   assert.equal(await grant.count(), 0);
   allowStatus();
   await details.getByText('Evidence inaccessible.').waitFor();
   await form.waitFor();
   assert.equal(await form.locator('textarea').inputValue(), '+1');
   assert.ok(await grant.isEnabled());
   await page.waitForFunction(() => window.evalReadSignal?.aborted);
   finishEval();
   assert.equal(await details.getByText(/Original observation|Preserve archived exports|Earlier raw record/).count(), 0);
   assert.equal(await details.getByRole('button', { name: 'Next finding' }).count(), 0);
   assert.ok(reviews().some(q => q.review_id === '49'));

   // Restoring visibility requires fresh task and review reads.
   const count = reviews().length;
   state.historyDenied = false;
   state.snapshot++;
   await page.getByRole('button', { name: 'Refresh task status' }).click();
   await toggle.click();
   await details.getByText('Original observation 1').waitFor();
   assert.ok(reviews().slice(count).some(q => q.review_id === '53'));
});

function isChildStatus(req) {
   const url = new URL(req.url());
   return req.method() === 'GET' && url.pathname === api + 'tasks/' + parent && url.searchParams.get('child_task_id') === child;
}

test('comparison 404 removes the open budget before the task GET and keeps it hidden after a task 404', options, async t => {
   const { page, details, toggle, state, calls } = await fixture(t, { budget: true });
   const form = page.locator('form').filter({ hasText: budgetText });
   await form.locator('textarea').fill('+7');
   await toggle.click();
   await details.getByText('Original observation 1').waitFor();
   let finishEval, finishStatus;
   state.holdEval = new Promise(resolve => { finishEval = resolve; });
   state.holdStatus = new Promise(resolve => { finishStatus = resolve; });
   state.evalHidden = state.taskHidden = true;
   const recheck = page.waitForRequest(isChildStatus);
   await details.getByRole('button', { name: 'Compare with previous round' }).click();
   await details.getByText('Earlier raw record').waitFor();
   finishEval();
   await recheck;
   async function assertHidden() {
      assert.equal(await page.getByText(/Grant more review rounds|Finding title|Original observation|Earlier raw record|Preserve archived exports/).count(), 0);
      assert.equal(await page.locator('textarea[aria-label="Answer"], a[href*="/reviews?"]').count(), 0);
      assert.equal(await page.getByRole('button', { name: /Grant rounds and resume|Stop rework|Next finding/ }).count(), 0);
      assert.equal(await toggle.count(), 0);
   }
   await assertHidden();
   finishStatus();
   await page.getByText('This task or its evidence is inaccessible.').waitFor();
   await assertHidden();
   const reads = calls.slice(calls.findIndex(c => c.q.section === 'run_eval') + 1);
   assert.ok(reads.some(c => c.path === 'tasks/' + parent && c.q.child_task_id === child));
   assert.ok(!reads.some(c => c.path.endsWith('/inbox')));
});

for (const panel of [false, true]) {
   const kind = panel ? 'panel' : 'single reviewer';
   test(kind + ': a comparison 401 clears the open budget, both rounds and cached controls until a fresh task read', options, async t => {
      const { page, details, toggle, state, calls, reviews } = await fixture(t, { panel, budget: true });
      const form = page.locator('form').filter({ hasText: budgetText });
      const grant = page.getByRole('button', { name: 'Grant rounds and resume' });
      assert.ok(await grant.isEnabled());
      await form.locator('textarea').fill('+7');
      await toggle.click();
      await details.getByText('Original observation 1').waitFor();
      let finishEval;
      state.holdEval = new Promise(resolve => { finishEval = resolve; });
      state.evalDenied = true;
      await details.getByRole('button', { name: 'Compare with previous round' }).click();
      await details.getByText('Earlier raw record').waitFor();
      finishEval();
      await page.getByText('Sign in or check your workbench permissions.').waitFor();
      async function assertCleared() {
         assert.equal(await page.getByText(/Finding title|Grant more review rounds|Original observation|Earlier raw record|Comparison unavailable|Preserve archived exports/).count(), 0);
         assert.equal(await grant.count(), 0);
         assert.equal(await page.getByRole('button', { name: /Stop rework|Next finding|Leave budget undecided/ }).count(), 0);
         assert.equal(await toggle.count(), 0);
         assert.equal(await page.locator('a[href*="/reviews?"], textarea[aria-label="Answer"]').count(), 0);
      }
      await assertCleared();
      assert.deepEqual(calls.filter(c => c.q.section === 'run_eval').map(c => [c.path, c.q.child_task_id]), [['tasks/' + parent + '/evidence', child]]);

      let allowStatus;
      state.holdStatus = new Promise(resolve => { allowStatus = resolve; });
      const readStatus = page.waitForRequest(req => {
         const url = new URL(req.url());
         return url.pathname === api + 'tasks/' + parent && url.searchParams.get('child_task_id') === child;
      });
      const before = reviews().length;
      state.evalDenied = false;
      await page.getByRole('button', { name: 'Refresh', exact: true }).click();
      await readStatus;
      await assertCleared();
      allowStatus();
      await form.waitFor();
      assert.equal(await form.locator('textarea').inputValue(), '+1');
      assert.ok(await grant.isEnabled());
      await toggle.click();
      await details.getByText('Original observation 1').waitFor();
      assert.ok(reviews().slice(before).some(q => q.section === 'findings'));
   });

   test(kind + ': newer record IDs across runs require a fresh status check while keeping only the selected receipt', options, async t => {
      const { details, toggle, state, reviews, calls, page } = await fixture(t, { panel, budget: true });
      const key = panel ? 'group_id' : 'review_id';
      const id = panel ? '71' : '53';
      const otherRun = { run_id: 'run-' + '4'.repeat(32), product_id: 'product-' + 'c'.repeat(64) };
      const statusReads = () => calls.filter(c => c.path === 'tasks/' + parent && c.q.child_task_id === child).length;
      const before = statusReads();
      // The list already has older-run IDs 1 through 20 on its first page.
      await toggle.click();
      await details.getByRole('region', { name: 'Current round 2' }).getByText('Original observation 1').waitFor();
      await details.getByText(/host checks passed for this product/).waitFor();
      assert.equal(statusReads(), before);
      await toggle.click();

      state.laterRound = otherRun;
      state.resumed = true;
      let allowStatus;
      state.holdStatus = new Promise(resolve => { allowStatus = resolve; });
      const recheck = page.waitForRequest(isChildStatus);
      await toggle.click();
      await recheck;
      const unconfirmed = details.getByRole('region', { name: 'Round 2 · current round unconfirmed' });
      await unconfirmed.getByText('Original observation 1').waitFor();
      async function assertSelection() {
         assert.equal(await details.getByText(/Current round 2|host checks passed for this product/).count(), 0);
         assert.equal(await details.getByRole('button', { name: 'Compare with previous round' }).count(), 0);
         assert.ok(!(await details.innerText()).includes(otherRun.product_id));
         assert.deepEqual([...new Set(reviews().filter(q => q.section === 'findings').map(q => q[key]))], [id]);
      }
      await assertSelection();
      allowStatus();
      const history = details.getByRole('region', { name: 'Round 2 · historical receipt' });
      await history.getByText('Original observation 1').waitFor();
      await history.getByRole('link', { name: key + ' ' + id }).waitFor();
      await assertSelection();
      assert.equal(statusReads(), before + 1);
   });

   test(kind + ': a higher round on a new product keeps the selected product readable as history', options, async t => {
      const { page, details, toggle, state, reviews, calls } = await fixture(t, { panel, budget: true });
      const id = panel ? 'group_id' : 'review_id';
      const selected = panel ? '71' : '53';
      const later = { product_id: 'product-' + 'c'.repeat(64) };
      // The task status is already on screen when a later round appears in the list.
      state.laterRound = later;
      await toggle.click();
      const receipt = details.getByRole('region', { name: 'Round 2 · historical receipt', exact: true });
      await receipt.getByText('Requested change 1').waitFor();
      await receipt.getByRole('link', { name: id + ' ' + selected }).waitFor();
      assert.ok((await details.innerText()).includes(product));
      assert.ok(!(await details.innerText()).includes(later.product_id));
      assert.equal(await details.getByText(/Current round 2|host checks passed for this product/).count(), 0);
      assert.equal(await details.getByRole('button', { name: 'Compare with previous round' }).count(), 0);
      assert.deepEqual([...new Set(reviews().filter(q => q.section === 'findings').map(q => q[id]))], [selected]);
      assert.ok(!calls.some(c => c.q.section === 'run_eval'));
      assert.ok(await page.getByRole('button', { name: 'Grant rounds and resume' }).isEnabled());

      // A higher round in a different reviewer sequence cannot supersede this one.
      state.laterRound = { ...later, ...(panel ? { config_sha256: 'e'.repeat(64) } : { reviewer_kind: 'claude' }) };
      await toggle.click(); await toggle.click();
      await details.getByRole('region', { name: 'Current round 2' }).getByText('Requested change 1').waitFor();

      state.laterRound = { ...later, ...(panel ? { config_sha256: undefined } : { reviewer_kind: undefined }) };
      await toggle.click(); await toggle.click();
      await details.getByRole('region', { name: 'Round 2 · current round unconfirmed' }).getByText('Requested change 1').waitFor();
   });
}

test('inconsistent comparison counts or incomplete title coverage leave both original records visible', options, async t => {
   const { details, toggle, state } = await fixture(t);
   state.compare = true;
   await toggle.click();
   const compare = details.getByRole('button', { name: 'Compare with previous round' });
   for (const report of [
      { possible_repeat_blockers: [], resolved_blockers: 17 },
      { resolved_blockers: 17 },
      { possible_repeat_blockers: [] },
      { possible_repeat_blockers: ['Finding title 1'] },
   ]) {
      state.report = report;
      await compare.click();
      await details.getByText(/Comparison unavailable/).waitFor();
      await details.getByText('Earlier raw record').waitFor();
      await details.getByText('Original observation 1').waitFor();
      assert.equal(await details.getByText(/New blockers ·|Possible repeated blockers ·|absent from this round/).count(), 0);
      await compare.click();
   }
});

test('the goal anchor identifies the original objective and the fallback identifies the child contract', options, async t => {
   const { details, toggle, state, calls } = await fixture(t);
   const goals = () => calls.filter(c => c.path.endsWith('/goal'));
   assert.equal(goals().length, 0);
   await toggle.click();
   const original = details.locator('p').filter({ hasText: 'Original objective' });
   assert.match(await original.innerText(), /Preserve archived exports/);
   assert.ok((await original.innerText()).includes(parent));
   assert.equal(await details.getByText('Check the archive reader').count(), 0);
   assert.deepEqual(goals().map(c => c.path), ['tasks/' + child + '/goal']);
   await toggle.click();
   state.goalError = 503;
   await toggle.click();
   await details.getByText('The original objective could not be read.').waitFor();
   const contract = details.locator('p').filter({ hasText: 'Objective in this task’s frozen contract' });
   assert.match(await contract.innerText(), /Check the archive reader/);
   assert.ok(calls.some(c => c.path === 'tasks/' + parent + '/evidence' && c.q.section === 'spec' && c.q.child_task_id === child));
   await toggle.click();
   state.goalError = undefined;
   state.goal = { task_id: child };
   await toggle.click();
   await details.getByText('No original objective is available for this task.').waitFor();
   assert.match(await contract.innerText(), /Check the archive reader/);
});

test('a comparison needs the original blocker count and known severities from the previous round', options, async t => {
   const { details, toggle, state, reviews } = await fixture(t);
   state.compare = true;
   state.report = { new_blockers: ['Finding title 1', 'Finding title 5'], possible_repeat_blockers: [], resolved_blockers: 2 };
   await toggle.click();
   const compare = details.getByRole('button', { name: 'Compare with previous round' });
   for (const severity of ['major', undefined]) {
      state.priorFindings = [{ ...items[1], evidence: 'Earlier raw record' }, { ...items[0], severity }];
      if (!severity) state.report.resolved_blockers = 1;
      const before = reviews().length;
      await compare.click();
      await details.getByText('Earlier raw record').waitFor();
      await details.getByText(/Comparison unavailable/).waitFor();
      await details.getByText('Original observation 1').waitFor();
      assert.equal(await details.getByText(/New blockers ·|absent from this round/).count(), 0);
      assert.equal(reviews().slice(before).filter(q => q.review_id === '49').length, 1);
      await compare.click();
   }
});

test('inspect-only pending budget explains continuation without opening the inbox or authorizing an answer', options, async t => {
   const { page, details, toggle, state, calls } = await fixture(t, { inspectBudget: true });
   const refresh = page.getByRole('button', { name: 'Refresh task status' });
   for (const reason of [undefined, 'REVIEW_CHANGES_REQUESTED']) {
      if (reason) {
         state.reason = reason;
         await refresh.click();
      }
      await toggle.click();
      await details.getByText(/Resuming uses the recorded budget decision/).waitFor();
      await details.getByText('Original observation 1').waitFor();
      assert.equal(await page.getByRole('button', { name: /Grant rounds and resume|Stop rework/ }).count(), 0);
      assert.equal(await page.locator('textarea[aria-label="Answer"]').count(), 0);
      await details.getByRole('button', { name: 'Leave budget undecided' }).click();
   }
   for (const mismatch of [{ task_id: parent }, { run_id: 'other-run' }, { generation: 3 }, { question_id: 'other-question' }, { occurrence_id: 'replaced-occurrence' }, { occurrence_id: '' }]) {
      state.pending = [{ ...budgetRow, occurrence: { ...occurrence, ...mismatch } }];
      await refresh.click();
      await toggle.click();
      await details.getByText(/Continuing rework gives the worker/).waitFor();
      assert.equal(await details.getByText(/Resuming uses the recorded budget decision/).count(), 0);
      await toggle.click();
   }
   assert.equal(calls.filter(c => c.path.endsWith('/inbox')).length, 0);
});
