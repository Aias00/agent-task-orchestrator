import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';

const playwright = process.env.ATO_BOARD_PLAYWRIGHT;
const options = { skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to use Chromium', timeout: 35_000 };
const release = new URL('../release/', import.meta.url);
const origin = 'https://ato.invalid';
const base = '/workbench/board/';
const api = '/workbench/api/v1/';
const task = n => 'task-' + String(n).repeat(32);
const root = task(1), a = task(2), b = task(3);
const run = 'run-' + 'a'.repeat(32);
const stamp = 1767355200;
const at = new Date(stamp * 1000).toISOString();
const isoText = new Date(stamp * 1000).toLocaleString('en', { timeZone: 'UTC' });
const parent = { root_task_id: root, task_id: root, title: 'Export workflow', kind: 'parent', display_phase: 'running' };
const member = (id, extra) => ({ root_task_id: root, task_id: id, run_id: run, generation: 4, kind: 'child',
   title: id === a ? 'Export rows' : 'Inspect archive', display_phase: 'blocked', ...extra });
const status = (id, extra) => ({ task_id: id, parent_task_id: root, role: 'child', run_id: run, generation: 4, status: 'blocked', ...extra });
const board = (members, assigned_count = 0, extra = {}) => ({ groups: [{ root: parent, members, summary: {
   child_count: members.length, matched_count: members.length, total_count: members.length + 1,
   max_parallel: 2, observed_members: members.length, execution_count: 2, passed: 0,
} }], filters: {}, assigned_count, snapshot_sequence: 1, ...extra });
const ok = data => ({ json: { schema_version: 1, ok: true, data } });
const fail = code => ({ status: code, json: { schema_version: 1, ok: false, error: { code: 'UNAVAILABLE' } } });
const taskPath = 'tasks/' + root;

async function fixture(t, handle, { width = 1100, locale = 'en-GB' } = {}) {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
   t.after(() => browser.close());
   const page = await browser.newPage({ locale, timezoneId: 'UTC', viewport: { width, height: 800 }, serviceWorkers: 'block' });
   page.setDefaultTimeout(4500);
   const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', base + 'assets/')
      .replace('</head>', '<meta name="ato-board-answer" content="true"></head>');
   const calls = [], errors = [], outside = [];
   page.on('pageerror', error => errors.push(error.message));
   await page.route('**/*', async route => {
      const req = route.request(), url = new URL(req.url());
      if (url.origin !== origin) { outside.push(url.origin); return route.abort(); }
      const path = url.pathname;
      if (path.startsWith(base + 'assets/')) return route.fulfill({ path: fileURLToPath(new URL(path.slice(base.length), release)) });
      if (path.startsWith(base)) return route.fulfill({ contentType: 'text/html', body: html });
      if (!path.startsWith(api)) return route.abort();
      const call = { path: path.slice(api.length), query: Object.fromEntries(url.searchParams), method: req.method(), body: req.postDataJSON() };
      calls.push(call);
      const reply = await handle(call);
      if (reply) return route.fulfill(reply);
      const id = call.query.child_task_id;
      if (call.method === 'GET' && call.path === taskPath && call.query.overview) return route.fulfill(ok({ task_id: root, children: [] }));
      if (call.method === 'GET' && id && call.path === taskPath + '/evidence') return route.fulfill(ok({ task_id: id, runs: [] }));
      if (call.method === 'GET' && id && call.path === taskPath + '/trace') return route.fulfill(ok({ task_id: id, run_id: run, trace_version: 1, events: [] }));
      return route.fulfill(fail(404));
   });
   t.after(() => { assert.deepEqual(errors, []); assert.deepEqual(outside, []); });
   return { page, calls, summary: page.getByRole('region', { name: 'Task summary' }) };
}

test('third verify attempt keeps the earlier receipt historical and uses a matching host observation for running', options, async t => {
   const check = { task_id: a, run_id: run, generation: 4, product_id: 'export-v1', check_id: 'earlier-check',
      attempt: 2, state: 'finished', source_instance: 'host-A', result: { passed: true, event_id: 19, receipt_ids: ['rows-receipt'] } };
   const card = member(a, { root_task_id: a, kind: 'standalone', display_phase: 'verifying', product_id: 'export-v1', checks_passed_at: at, active_worker: true,
      responsible: 'execution_host', node: 'build-node' });
   const pathA = 'tasks/' + a;
   const eventID = 'sqlite:' + a + ':19';
   let running = false;
   let statusProduct;
   const { page, calls, summary } = await fixture(t, ({ path, query }) => {
      if (path === 'execution-board') return ok(board([], 0, { groups: [{ root: card, members: [], summary: {} }] }));
      if (path === pathA) return ok(status(a, { parent_task_id: null, role: 'standalone', status: 'running', stage: { stage_id: 'verify', turn: 3 },
         product: statusProduct && { run_id: run, product_id: statusProduct },
         host_check_progress: { last_settled: check, current: { ...check, state: 'running', result: undefined,
            attempt: 3, generation: running ? 4 : 3, check_id: running ? 'current-check' : 'wrong-generation' } } }));
      if (path === pathA + '/evidence' && query.section === 'checks') return ok(statusProduct ? { ...check, attempt: 3 } : check);
      if (path === pathA + '/trace') return ok({ task_id: a, run_id: run, source_instance: 'host-A', trace_version: 1,
         events: [{ id: 19, kind: 'checks_finished', run_id: run, created_at: stamp,
            evidence_ref: { task_id: a, run_id: run, source_instance: 'host-A', event_id: 19 } }] });
      if (path === 'brief') return ok({ considered: 1, tasks: [{ task_id: a, run_id: run, state: 'running', stage: 'verify',
         attempt: 3, event_id: eventID, objective: 'Keep archived exports readable.' }] });
      if (path === pathA + '/events/' + eventID) return ok({ event_id: eventID, task_id: a, run_id: run, at,
         kind: 'checks_finished', facts: { passed: true, attempt: 2 } });
      if (path === pathA + '/goal') return ok({ task_id: a, anchor_task_id: root, objective: 'Keep archived exports readable.' });
   });
   await page.goto(origin + base + pathA);
   await summary.getByText('Verify · Attempt 3 · Host check: Unknown').waitFor();
   await summary.getByText(/Execution host · build-node/i).waitFor();
   await summary.getByText(/Await the execution host/).waitFor();
   const receipt = page.getByText(/Earlier host check · Attempt 2 · Passed/);
   assert.ok((await receipt.innerText()).includes('host-A · earlier-check · Trace #19 · rows-receipt · ' + isoText));
   assert.doesNotMatch(await page.locator('article').innerText(), /wrong-generation|Checks passed at/);
   await summary.getByRole('button', { name: 'Original objective' }).press('Enter');
   await page.getByRole('dialog').getByText('Keep archived exports readable.').waitFor();
   const panel = page.getByRole('dialog');
   await panel.getByRole('button', { name: 'Brief', exact: true }).click();
   await panel.getByRole('button', { name: 'Latest change' }).press('Enter');
   await panel.getByText('Check result · Passed').waitFor();
   await panel.getByText(/does not confirm the host check for attempt 3/).waitFor();
   assert.ok((await panel.innerText()).includes(isoText));
   await page.keyboard.press('Escape');
   running = true;
   await page.keyboard.press('r');
   await summary.getByText('Verify · Attempt 3 · Host check: Running').waitFor();
   await page.getByText(/Running · current-check/).waitFor();
   delete card.product_id;
   statusProduct = 'export-v2';
   await page.reload();
   await summary.getByText('Verify · Attempt 3 · Host check: Unknown').waitFor();
   assert.doesNotMatch(await page.locator('article').innerText(), /current-check|earlier-check|rows-receipt/);
   assert.ok(calls.some(c => c.path === pathA + '/evidence' && !c.query.child_task_id && c.query.section === 'checks'));
   assert.ok(calls.every(c => c.method === 'GET'));
});

test('quiet process sample and provider access receipt have separate sources, times and channel states', options, async t => {
   const card = member(a, { responsible: 'operator', node: 'build-node', activity: 'quiet', active_worker: true, needs_intervention: true, assigned_to_me: true });
   let evidence = true;
   const { page, calls, summary } = await fixture(t, ({ path, query }) => {
      if (path === 'execution-board') return ok(board([card], 1));
      if (path === taskPath && query.child_task_id === a) return ok(status(a, { reason: 'AUTH_BLOCKED',
         authentication_evidence: evidence ? { source: 'worker_finished', witness: 'terminal_error', at: stamp, event_id: 42 } : undefined,
         watchdog: { observation: { current: false, sampled_at: stamp - 100, worker_activity: {
            run_id: run, state: 'live_quiet', basis: 'worker_process', coverage: 'partial', next_step: 'observe' } } },
         intervention_notice: { task_id: a, run_id: run, generation: 4, event: 'blocked', occurrence: 'block-42', reason: 'AUTH_BLOCKED',
            deliveries: [{ destination: 'feishu', state: 'sent', updated_at: at }, { destination: 'codex', state: 'unknown' },
               { destination: 'origin_codex', state: 'not_queued' }, { destination: 'feishu', route_id: 'route-B', state: 'pending' }] } }));
   }, { width: 390 });
   await page.goto(origin + base + 'inbox');
   await page.getByRole('button', { name: /Preview Export rows/ }).press('Enter');
   await summary.getByText(/Provider authentication required.*System prompt unverified/).waitFor();
   await summary.getByText(/worker_finished · terminal_error · Trace #42/).waitFor();
   assert.ok((await summary.innerText()).includes(isoText));
   await page.locator('summary').filter({ hasText: 'Last known sample' }).press('Enter');
   await page.getByText(/sample witnessed a live process/).waitFor();
   const props = page.locator('aside').filter({ hasText: 'intervention_notice · blocked · block-42' });
   for (const match of [/Feishu · Delivery confirmed/, /Delivery unconfirmed · Unknown/, /No send was queued · Unknown/,
      /Feishu · Queued/, /Read status unknown/]) await props.getByText(match).first().waitFor();
   assert.equal(await page.getByRole('textbox', { name: 'Answer', exact: true }).count(), 0);
   evidence = false;
   await page.keyboard.press('r');
   await summary.getByText(/underlying cause and any system prompt are unverified/).waitFor();
   assert.doesNotMatch(await summary.innerText(), /Trace #42|Provider authentication required/);
   assert.ok(calls.every(c => c.method === 'GET' && !c.path.endsWith('/inbox')));
});

test('filtered empty inbox with a disconnected source follows pending acceptance and a partial brief on demand', options, async t => {
   const gap = { task_id: b, source: 'cluster_snapshot', code: 'source_unavailable' };
   const { page, calls } = await fixture(t, ({ path, query }) => {
      if (path === 'execution-board') return ok(board([], 0, { groups: [], missing_sources: [gap] }));
      if (path === 'tasks' && query.history_view === 'pending-acceptance') return ok({ tasks: [{ task_id: b,
         parent_task_id: root, status: 'awaiting_acceptance', pending_acceptance: true }] });
      if (path === 'tasks/' + b + '/goal') return ok({ task_id: b, anchor_task_id: root, objective: 'Retain exports.',
         criteria: [{ id: 'export-review', kind: 'manual', state: 'uncovered', description: 'Inspect retained files.' }] });
      if (path === 'brief') return ok({ considered: 3, omitted: 1, unknown: 1, partial: true, tasks: [] });
   }, { width: 390, locale: 'zh-CN' });
   await page.goto(origin + base + 'inbox?node=offline-node');
   await page.getByText(/本页仅显示当前筛选/).waitFor();
   await page.getByText(/节点来源不可用/).waitFor();
   await page.getByText('节点 · offline-node', { exact: true }).waitFor();
   assert.equal(calls.filter(c => c.path === 'tasks' || c.path === 'brief').length, 0);
   assert.ok(calls.some(c => c.path === 'execution-board' && c.query.assigned_to_me === 'true' && c.query.node === 'offline-node'));
   await page.getByRole('button', { name: '查看待验收事项' }).press('Enter');
   const panel = page.getByRole('dialog');
   assert.equal(await panel.getByRole('link', { name: '查看原任务页' }).getAttribute('href'), '/tasks/' + b);
   await panel.getByRole('button', { name: b }).press('Enter');
   await panel.locator('summary', { hasText: 'export-review' }).press('Enter');
   await panel.getByText('Inspect retained files.').waitFor();
   await panel.getByRole('button', { name: '简报', exact: true }).click();
   await panel.getByText(/本简报覆盖不全/).waitFor();
   assert.ok(calls.some(c => c.path === 'tasks' && c.query.history_view === 'pending-acceptance'));
   assert.ok(calls.every(c => c.method === 'GET' && !c.path.includes('action-items')));
});

test('one prepared answer in a workflow, one recorded occurrence, and one still-open sibling', options, async t => {
   const ref = (id, instance) => ({ question_id: 'destination', occurrence_id: instance, task_id: id, kind: 'answer', run_id: run, generation: 4 });
   const first = ref(a, 'export-1'), second = ref(b, 'archive-1'), later = ref(a, 'export-2');
   let recorded = false, replaced = false;
   const question = o => member(o.task_id, { display_phase: 'needs_input', assigned_to_me: true, allowed_actions: ['answer'], questions: [o] });
   const { page, calls } = await fixture(t, ({ path, query, method }) => {
      const left = replaced ? later : recorded ? undefined : first;
      if (path === 'execution-board') return ok(board([left && question(left), question(second)].filter(Boolean), left ? 2 : 1));
      if (path === taskPath && query.child_task_id) return ok(status(query.child_task_id, { status: 'waiting_input' }));
      if (path === taskPath + '/inbox') return ok({ task_id: root, requests: [left, second].filter(Boolean).map(o => ({
         request_id: o.question_id, occurrence: o, task_id: o.task_id,
         question: o === first ? 'Where should exports go?' : o === later ? 'Replacement question?' : 'Which archive format?' })) });
      if (path === taskPath + '/questions/destination/answer' && method === 'POST') return ok({ Task: { ID: a }, State: 'prepared' });
      if (path === taskPath + '/decisions/export-1') return recorded
         ? ok({ version: 1, state: 'recorded', receipt_id: 'decision-7', occurrence: first, recorded_at: stamp }) : fail(404);
   });
   await page.goto(origin + base + 'inbox');
   await page.getByLabel('2 action items').waitFor();
   await page.getByRole('button', { name: /Preview Export rows/ }).press('Enter');
   await page.getByText('Where should exports go?').waitFor();
   const firstURL = new URL(page.url());
   assert.equal(firstURL.pathname, base + 'tasks/' + root + '/' + a);
   assert.equal(firstURL.searchParams.get('occurrence_id'), first.occurrence_id);
   await page.getByRole('textbox', { name: 'Answer', exact: true }).fill('Local archive.');
   await page.getByRole('button', { name: 'Submit answer' }).click();
   await page.getByText('Submitted. Waiting for a decision receipt.').waitFor();
   assert.equal(await page.getByText('Answer recorded', { exact: true }).count(), 0);
   await page.goBack();
   await page.getByRole('button', { name: /Preview Inspect archive/ }).press('Enter');
   await page.getByText('Which archive format?').waitFor();
   assert.equal(new URL(page.url()).searchParams.get('occurrence_id'), second.occurrence_id);
   recorded = true;
   await page.goto(origin + base + 'inbox');
   await page.getByLabel('1 action item', { exact: true }).waitFor();
   await page.getByRole('button', { name: /Preview Inspect archive/ }).waitFor();
   assert.equal(await page.getByRole('button', { name: /Preview Export rows/ }).count(), 0);
   replaced = true;
   await page.goto(firstURL.href);
   await page.getByText('The question has a recorded answer').waitFor();
   const receipt = page.getByText(/Decision receipt decision-7/);
   assert.ok((await receipt.innerText()).includes(isoText));
   assert.equal(await page.getByRole('textbox', { name: 'Answer', exact: true }).count(), 0);
   assert.equal(await page.getByText('Replacement question?', { exact: true }).count(), 0);
   const writes = calls.filter(c => c.method !== 'GET');
   assert.deepEqual(writes.map(c => [c.method, c.path, c.body]), [['POST', taskPath + '/questions/destination/answer',
      { child_task_id: a, answer: 'Local archive.', occurrence_id: first.occurrence_id }]]);
   const lookups = calls.filter(c => c.path.includes('/decisions/'));
   assert.ok(lookups.length && lookups.every(c => c.path === taskPath + '/decisions/export-1' && c.query.child_task_id === a));
   assert.ok(calls.some(c => c.path === taskPath + '/inbox' && c.query.child_task_id === b));
});
