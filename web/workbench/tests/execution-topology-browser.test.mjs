import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { completedParent, rejectedParent } from './parent-delivery-fixture.mjs';

const playwright = process.env.ATO_BOARD_PLAYWRIGHT;
const options = { skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to use Chromium', timeout: 60_000 };
const release = new URL('../release/', import.meta.url);
const origin = 'https://board.invalid';
const base = '/workbench/board/';
const api = '/workbench/api/v1/';
const root = 'parent-demo';
const parentPath = 'tasks/' + root;
const keys = ['alpha', 'beta', 'gamma', 'join'];
const child = key => ({ task_id: 'member-' + key, child_key: key, status: 'running',
   generation: 2, run_id: 'run-' + key });
const edge = member => ({ task_id: member.task_id, child_key: member.child_key, status: member.status,
   run_id: member.run_id, satisfied: false, gap: 'upstream_not_passed', deliverables: ['alpha.txt'] });

async function fixture(t, locale = 'en-GB', control = false, source) {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
   t.after(() => browser.close());
   const page = await browser.newPage({ locale, viewport: { width: 390, height: 780 }, serviceWorkers: 'block' });
   page.setDefaultTimeout(10_000);
   await page.clock.install({ time: new Date('2026-10-01T00:00:00Z') });
   const calls = [], unexpected = [];
   page.on('pageerror', error => unexpected.push(error.message));
   const children = keys.map(child);
   Object.assign(children[3], { status: 'pending', display_phase: 'waiting_dependency', run_id: undefined,
      waiting_for: [edge(children[0])] });
   const index = Object.fromEntries(children.map(member => [member.task_id, {}]));
   index['member-join'].depends_on = [edge(children[0])];
   index['member-alpha'].depended_by = [edge(children[3])];
   const overview = { task_id: root, status: 'running', source: 'parent_checkpoint', updated_at: 1700000000,
      children, dependency_index: index, final_acceptance: null };
   const state = { overview, statuses: {}, statusErrors: {}, revision: 1 };
   const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', base + 'assets/')
      .replace('</head>', '<meta name="ato-board-control" content="' + control + '"></head>');
   await page.route('**/*', async route => {
      const req = route.request(), url = new URL(req.url()), q = Object.fromEntries(url.searchParams);
      const path = url.pathname.slice(api.length);
      calls.push({ path, q, method: req.method(), url: url.href });
      const reject = () => { unexpected.push([req.method(), url.href]); return route.abort(); };
      if (url.origin === origin && state.workflow && url.pathname.startsWith(api + 'board/issues/')) return state.workflow(route, path);
      if (url.origin !== origin || req.method() !== 'GET' || req.postData() !== null) return reject();
      if (url.pathname.startsWith(base + 'assets/')) return route.fulfill({ path: fileURLToPath(new URL(url.pathname.slice(base.length), release)) });
      if (url.pathname === base + parentPath || url.pathname.startsWith(base + parentPath + '/')) return route.fulfill({ contentType: 'text/html', body: state.workflow ?
         html.replace('name="ato-api-base" content=""', 'name="ato-api-base" content="' + api + '"') : html });
      if (!url.pathname.startsWith(api)) return reject();
      const ok = data => route.fulfill({ json: { schema_version: 1, ok: true, data: path.startsWith(parentPath) ? { ...data, task_source: q.source } : data } });
      const fail = status => route.fulfill({ status, json: { ok: false, error: { code: 'UNAVAILABLE' } } });
      if (path === 'board/task-link') return ok({});
      if (path === 'board/capabilities') return ok({ task_sources: source && [source], can_control: control, can_answer: false, can_act: false, can_propose_repair: state.canRepair, can_confirm_repair: state.canRepair && control });
      if (path === 'execution-board') {
         if (state.revoked) return fail(403);
         const parent = { task_source: q.source, task_id: root, root_task_id: root, kind: 'parent', title: 'Parallel example', allowed_actions: ['stop'],
            raw_status: overview.status, display_phase: overview.status, reason: overview.reason, control_epoch: overview.control_epoch };
         const a = children[0];
         const first = { ...a, title: 'Alpha instructions', allowed_actions: ['input_add'], root_task_id: root, kind: 'child', raw_status: a.status,
            display_phase: a.status, node: 'example-node', activity: 'quiet', deliverables: ['alpha.txt'] };
         return ok({ groups: [{ root: parent, members: [first], next_member_cursor: 'next',
            summary: { child_count: 4, passed: 0, max_parallel: 3, execution_count: 3, observed_members: 1 } }],
            snapshot_sequence: state.revision, filters: {}, assigned_count: 0 });
      }
      const id = q.child_task_id || root;
      if (path === parentPath && q.overview === 'true') {
         if (state.overviewError) return fail(state.overviewError);
         if (state.holdOverview) { state.holdOverview.start(); await state.holdOverview.delay; }
         return ok(state.overview);
      }
      if (path === parentPath) {
         if (state.statusErrors[id]) return fail(state.statusErrors[id]);
         if (id === root) return ok({ task_id: root, role: 'parent', status: overview.status, reason: overview.reason, ...state.parentStatus });
         const member = [...children, overview.final_acceptance].find(row => row?.task_id === id);
         if (!member) return reject();
         const payload = { ...member, parent_task_id: root, role: member === overview.final_acceptance ? 'final_acceptance' : 'child',
            updated_at: 1700000000, active_run: { run_id: member.run_id, attempt: 2 },
            execution: { run_id: member.run_id, elapsed_seconds: 84 }, ...state.statuses[id] };
         const hold = state.hold?.id === id && state.hold;
         if (hold) { hold.start(); await hold.delay; }
         try { return await ok(payload); } finally { if (hold) hold.finish(); }
      }
      if (path === parentPath + '/evidence' && ['checks', 'manifest'].includes(q.section)) {
         const hold = state.sectionHold;
         if (hold?.id === id && hold.section === q.section) {
            hold.start();
            await hold.delay;
            return fail(hold.status);
         }
         const value = state[q.section];
         return ok(value?.task_id === id ? value : { task_id: id });
      }
      if (path === parentPath + '/evidence' && ['spec', 'run_usage'].includes(q.section)) return ok({ task_id: id });
      if (path === parentPath + '/reviews' && state.reviews) return ok({ task_id: id, section: q.section, items: state.reviews, next_cursor: null });
      if (path === parentPath + '/inputs') return ok({ task_id: id, stored_revision: 0, inputs: [] });
      if (path === parentPath + '/delivery-facts' && state.reports) return ok({ task_id: root, reports: state.reports, repair_link: state.link });
      if (path === parentPath + '/activity') return ok({ summary: { status: 'stopped' }, events: [] });
      if (path === parentPath + '/activity/stream') return route.fulfill({ contentType: 'text/event-stream', body: '' });
      if (path === parentPath + '/trace') return ok({ task_id: id, run_id: q.run_id, trace_version: 1, events: [] });
      return reject();
   });
   const toggle = page.getByRole('button', { name: locale === 'zh-CN' ? '执行拓扑' : 'Execution topology', exact: true });
   const panel = page.getByRole('region', { name: 'Execution topology', exact: true });
   const start = async () => { await page.goto(origin + base + parentPath + (source ? '?source=' + source : '')); await toggle.waitFor(); };
   const refresh = () => page.getByRole('button', { name: 'Refresh', exact: true }).click();
   const node = key => panel.locator('[data-node="member-' + key + '"]');
   const inspector = panel.getByRole('region', { name: 'Run evidence' });
   t.after(() => assert.deepEqual(unexpected, []));
   return { page, overview, state, calls, toggle, panel, node, inspector, start, refresh };
}

test('parent delivery is lazy, distinguishes integration and historical reports and retires withdrawn evidence', options, async t => {
   const { page, state, overview, calls, start, refresh } = await fixture(t);
   state.parentStatus = { ...completedParent(overview),
      parent_exception_delivery: [
         { kind: 'parent_task_completion', control_epoch: 3, state: 'sent', id: 'completion-record' },
         { kind: 'parent_task_completion', control_epoch: 2, state: 'sent', id: 'stale-record' },
      ] };
   state.reports = [{ source: 'historical_vcs', ref: 'prior-pr', state: 'merged', commit: 'historical-merge' },
      { source: 'issue.delivery_recorded', ref: 'external-report', error: 'external comment failed' }];
   await start();
   assert.ok(!calls.some(c => c.q.overview || c.path.endsWith('/delivery-facts')));
   await page.getByRole('button', { name: 'Delivery', exact: true }).click();
   const panel = page.getByRole('region', { name: 'Parent acceptance and delivery' });
   await panel.getByText(/all final receipts match/).waitFor();
   await panel.getByText(/Remote state is unknown/).waitFor();
   await panel.getByText(/Current writeback unconfirmed/).waitFor();
   await panel.getByText(/Delivery confirmed.*completion-record/).waitFor();
   assert.ok(!(await panel.textContent()).includes('stale-record'));
   assert.match(await panel.textContent(), /historical-merge/);
   assert.match(await panel.textContent(), /external comment failed/);
   assert.ok(!calls.some(c => c.q.section === 'standalone_delivery'));
   assert.equal(calls.filter(c => c.path.endsWith('/delivery-facts')).length, 1);
   assert.ok(await panel.evaluate(el => el.scrollWidth <= el.clientWidth + 1));
   const coverage = overview.requirement_coverage.pop();
   state.revision++;
   await refresh();
   await panel.getByText(/The parent recorded a pass. The visible evidence is incomplete/).waitFor();
   await panel.getByText(/Command check · No applicable execution receipt is visible/).waitFor();
   assert.doesNotMatch(await panel.textContent(), /all final receipts match|Final acceptance is pending/);
   overview.requirement_coverage.push(coverage);
   state.parentStatus.acceptance_detail.version.generation = 1;
   state.reports = [];
   state.revision++;
   await refresh();
   await panel.getByText(/integrated version or its inputs could not be confirmed/).waitFor();
   assert.doesNotMatch(await panel.textContent(), /all final receipts match|historical-merge/);
   state.revoked = true;
   await refresh();
   await panel.waitFor({ state: 'detached' });
   assert.ok(!calls.some(c => c.method !== 'GET'));
});

test('four visible members converge, only alpha feeds join, and a narrow keyboard user can inspect the plan', options, async t => {
   const { page, calls, toggle, panel, node, inspector, start } = await fixture(t);
   await start();
   assert.ok(!calls.some(c => c.q.overview || c.url.includes('assets/execution-topology-')));
   await toggle.focus();
   await page.keyboard.press('Enter');
   await node('gamma').waitFor();
   assert.equal(await panel.locator('[data-node]').count(), 5);
   assert.deepEqual(await panel.locator('[data-edge="dependency"]').evaluateAll(es => es.map(e => [e.dataset.from, e.dataset.to])),
      [['member-alpha', 'member-join']]);
   assert.equal(await panel.locator('[data-edge="integration"]').count(), 4);
   const y = async key => (await node(key).boundingBox()).y;
   assert.equal(await y('alpha'), await y('beta'));
   assert.equal(await y('beta'), await y('gamma'));
   assert.ok(await y('join') > await y('alpha'));
   await panel.getByRole('button', { name: /__final__.*Planned · no visible run receipt/ }).waitFor();
   assert.equal(calls.filter(c => c.q.child_task_id).length, 0);
   assert.equal(calls.filter(c => c.q.overview).length, 1);
   assert.equal(calls.filter(c => c.q.member_cursor).length, 0);
   await panel.getByRole('button', { name: /Parent orchestrator/ }).click();
   await panel.getByText(/This parent coordinates alpha, beta, gamma, join/).waitFor();
   await page.getByRole('button', { name: 'Expand graph' }).click();
   await page.getByRole('dialog', { name: 'Execution topology' }).waitFor();
   await page.keyboard.press('Escape');
   await page.getByRole('dialog').waitFor({ state: 'detached' });
   await node('join').focus();
   await page.keyboard.press('Space');
   await inspector.getByText('Waiting for alpha', { exact: true }).waitFor();
   await inspector.getByText(/alpha → join · Dependency outstanding.*alpha.txt/).waitFor();
   assert.match(await inspector.getByRole('link', { name: /View task/ }).getAttribute('href'), /tasks\/parent-demo\/member-join/);
   assert.equal(await node('join').getAttribute('aria-pressed'), 'true');
   assert.ok(await panel.evaluate(el => el.scrollWidth <= el.clientWidth));
   const viewport = panel.getByRole('region', { name: /arrow keys/ });
   await panel.getByRole('button', { name: 'Zoom in' }).click();
   await viewport.focus();
   await page.keyboard.press('ArrowRight');
   assert.ok(await viewport.evaluate(el => el.scrollLeft > 0));
   await panel.getByRole('button', { name: 'Fit graph' }).click();
   assert.equal(await viewport.evaluate(el => el.scrollLeft), 0);
   await inspector.getByRole('link', { name: /View task/ }).click();
   await page.waitForURL('**/member-join');
   assert.equal(await toggle.count(), 0);
});

test('retained product and scheduled recheck remain distinct from a passed final and the resumed original run', options, async t => {
   const { overview, state, node, panel, toggle, inspector, start, refresh, calls } = await fixture(t);
   Object.assign(overview, { reason: 'NODE_TIMEOUT', status: 'blocked', final_acceptance: {
      ...child('__final__'), status: 'passed', product_id: 'final-receipt' } });
   const a = overview.children[0];
   Object.assign(a, { status: 'blocked', reason: 'NODE_TIMEOUT', recheck_at: '2026-10-01T01:00:00Z',
      product_id: 'retained-A', product_state: 'pending_verification' });
   const run = a.run_id;
   state.statuses[a.task_id] = { execution_evidence: { run_id: run, execution_environment: { run_id: run, version: 1, declared: { agent: 'codex' } } },
      host_check_progress: { last_settled: { ...a, check_id: 'check-A', attempt: 1, result: { event_id: 42, passed: true } } },
      review: { current: true, round: 1, run_id: run, product_id: 'other', verdict: 'mismatched-verdict' } };
   await start(); await toggle.click();
   await node('__final__').getByText('Passed', { exact: true }).waitFor();
   await panel.locator('header').getByText(/Blocked.*NODE_TIMEOUT/).waitFor();
   await node('alpha').click();
   await inspector.getByText('codex', { exact: true }).waitFor();
   await inspector.getByText('Scheduled recheck').waitFor();
   await inspector.getByText(/Checks passed · check-A · #42/).waitFor();
   assert.match(await inspector.innerText(), /Independent review\s+Unknown/);
   assert.doesNotMatch(await panel.innerText(), /mismatched-verdict/);
   assert.equal(calls.filter(c => c.q.child_task_id && c.q.child_task_id !== a.task_id).length, 0);
   Object.assign(a, { status: 'running', reason: undefined, recheck_at: undefined });
   delete state.statuses[a.task_id].host_check_progress;
   overview.status = 'running'; delete overview.reason; state.revision++;
   await refresh();
   await inspector.getByText('codex', { exact: true }).waitFor();
   assert.equal(await inspector.getByText(run, { exact: true }).count(), 1);
   assert.doesNotMatch(await panel.innerText(), /check-A|Scheduled recheck|NODE_TIMEOUT/);
});

test('legacy member edges support fan-in and fan-out while hidden peers, empty and unavailable overviews preserve the list', options, async t => {
   const { overview, state, toggle, page, panel, node, inspector, start, refresh } = await fixture(t);
   delete overview.dependency_index;
   const [a,b,g,j] = overview.children;
   a.depended_by = [edge(b), edge(g)];
   j.depends_on = [edge(b), edge(g), { task_id: 'secret-task', child_key: 'secret-key', status: 'unknown' }];
   await start(); await toggle.click(); await node('join').waitFor();
   assert.deepEqual(await panel.locator('[data-edge="dependency"]').evaluateAll(es => es.map(e => [e.dataset.from,e.dataset.to])),
      [[a.task_id,b.task_id],[a.task_id,g.task_id],[b.task_id,j.task_id],[g.task_id,j.task_id]]);
   await node('join').click();
   await inspector.getByText('Some dependency information is unavailable.').waitFor();
   assert.doesNotMatch(await panel.innerText(), /secret/);
   state.overview = { task_id: root, updated_at: overview.updated_at + 1, children: [] };
   await refresh(); await panel.getByText('No child tasks are visible in this checkpoint.').waitFor();
   state.overviewError = 404;
   await refresh(); await page.getByText('Execution topology unavailable for this checkpoint.').waitFor();
   await page.getByRole('link', { name: /Alpha instructions/ }).first().waitFor();
   await page.getByRole('button', { name: 'Frozen instructions and input revisions' }).click();
   await page.getByRole('button', { name: 'Next members' }).waitFor();
});

test('late selected-run evidence is retired on selection, closure and revoked parent access', options, async t => {
   const { page, state, node, panel, toggle, inspector, start, refresh, calls } = await fixture(t);
   await start(); await toggle.click();
   for (const change of ['select', 'close', 'revoke']) {
      const started = Promise.withResolvers(), delayed = Promise.withResolvers(), finished = Promise.withResolvers();
      state.hold = { id: 'member-beta', start: started.resolve, delay: delayed.promise, finish: finished.resolve };
      state.statuses['member-beta'] = { execution_node_id: 'obsolete-' + change };
      await node('beta').click(); await started.promise;
      if (change === 'select') {
         await node('alpha').click(); await inspector.getByText('84 s').waitFor();
      } else if (change === 'close') {
         await toggle.click(); await panel.waitFor({ state: 'detached' });
      } else {
         state.revoked = true; await refresh(); await toggle.waitFor({ state: 'detached' });
      }
      delayed.resolve(); await finished.promise; delete state.hold;
      assert.equal(await panel.getByText('obsolete-' + change).count(), 0);
      if (change === 'close') {
         const before = calls.filter(c => c.q.overview).length;
         await page.clock.fastForward(16_000); await toggle.waitFor();
         assert.equal(calls.filter(c => c.q.overview).length, before);
         await toggle.click(); await node('alpha').waitFor();
      }
   }
});

test('a downstream manifest attests only the visible upstream product at the bound generation', options, async t => {
   const { start, toggle, overview, state, node, inspector, panel, refresh, calls } = await fixture(t);
   const [alpha, , , join] = overview.children;
   Object.assign(alpha, { status: 'passed', product_id: 'product-alpha', product_state: 'verified' });
   Object.assign(join, { status: 'running', display_phase: 'running', run_id: 'run-consumer', waiting_for: [] });
   overview.dependency_index[alpha.task_id].depended_by = [{ ...edge(join), satisfied: true, gap: undefined }];
   overview.dependency_index[join.task_id].depends_on = [{ ...edge(alpha), satisfied: true, gap: undefined, product_id: alpha.product_id }];
   const pin = { task_id: alpha.task_id, node: 'alpha', generation: alpha.generation, product_id: alpha.product_id, run_id: alpha.run_id };
   state.manifest = { task_id: join.task_id, generation: join.generation, run_id: join.run_id, manifest: { dependencies: [pin] } };
   await start(); await toggle.click(); await node('join').click();
   await inspector.getByText(/alpha → join · Dependency satisfied.*Downstream input binds product-alpha/).waitFor();
   assert.equal(await panel.locator('[data-edge="integration"][data-from="member-alpha"]').getAttribute('stroke-dasharray'), null);
   assert.deepEqual([...new Set(calls.flatMap(c => c.q.child_task_id || []))], [join.task_id]);
   pin.generation--;
   await refresh(); await inspector.getByText('84 s').waitFor();
   assert.doesNotMatch(await inspector.innerText(), /Downstream input binds/);
   const started = Promise.withResolvers(), delayed = Promise.withResolvers(), finished = Promise.withResolvers();
   state.hold = { id: join.task_id, start: started.resolve, delay: delayed.promise, finish: finished.resolve };
   state.statuses[join.task_id] = { generation: join.generation + 1, execution_node_id: 'replacement-only' };
   await refresh();
   await started.promise;
   await panel.locator('[aria-busy="true"]').waitFor();
   delayed.resolve(); await finished.promise;
   await panel.locator('[aria-busy="false"]').waitFor();
   assert.doesNotMatch(await inspector.innerText(), /84 s|replacement-only/);
});

test('Chinese parent entry and planned final are keyboard accessible', options, async t => {
   const { page, start, toggle } = await fixture(t, 'zh-CN');
   await start(); await toggle.focus(); await page.keyboard.press('Enter');
   const final = page.getByRole('button', { name: /最终验收.*__final__/ });
   await final.focus(); await page.keyboard.press('Enter');
   const panel = page.getByRole('region', { name: '运行证据' });
   await panel.getByText('计划中 · 暂无可见运行回执').waitFor();
   assert.equal(await panel.getByRole('link').count(), 0);
});

async function openAssignment(f) {
   const row = f.page.getByRole('listitem').filter({ has: f.page.getByRole('link', { name: /Alpha instructions/ }) });
   await row.getByRole('button', { name: 'Frozen instructions and input revisions' }).click();
   const editor = row.getByRole('textbox', { name: 'Additional task input' });
   await editor.fill('member draft');
   const stop = f.page.getByRole('button', { name: 'Stop task', exact: true });
   assert.ok(await stop.isEnabled());
   return { row, editor, stop };
}

async function assertAccessRetired(f, controls) {
   await f.toggle.waitFor({ state: 'detached' });
   for (const el of [controls.row, controls.editor, controls.stop, f.panel, f.inspector,
      f.page.getByRole('heading', { name: 'Parallel example' })]) assert.equal(await el.count(), 0);
   assert.doesNotMatch(await f.page.locator('body').innerText(), /member draft|Alpha instructions|execution-node-A|check-alpha|Downstream input binds/);
}

for (const code of [403, 404]) {
   test('overview ' + code + ' and denied parent status retire cached detail, assignments and controls', options, async t => {
      const f = await fixture(t, 'en-GB', true, 'example');
      await f.start();
      const controls = await openAssignment(f);
      f.state.overviewError = code;
      f.state.statusErrors[root] = code;
      await f.toggle.click();
      await assertAccessRetired(f, controls);
      assert.ok(f.calls.filter(c => c.path === parentPath).every(c => c.q.source === 'example'));
      assert.deepEqual(f.calls.filter(c => c.path === parentPath).map(c => c.q.overview || 'status'), ['true', 'status']);
   });

   test('member status ' + code + ' retires its existing row, draft, edges and actions', options, async t => {
      const f = await fixture(t, 'en-GB', true);
      await f.start();
      const controls = await openAssignment(f);
      await f.toggle.click();
      await f.node('alpha').click();
      await f.inspector.getByText('84 s').waitFor();
      await f.node('join').click();
      f.state.statusErrors['member-alpha'] = code;
      await f.node('alpha').click();
      await assertAccessRetired(f, controls);
   });
}

test('legacy overview 404 with an authorized parent preserves the open editor, navigation and controls', options, async t => {
   const f = await fixture(t, 'en-GB', true);
   await f.start();
   const controls = await openAssignment(f);
   f.state.overviewError = 404;
   await f.toggle.click();
   await f.page.getByText('Execution topology unavailable for this checkpoint.').waitFor();
   assert.equal(await controls.editor.inputValue(), 'member draft');
   assert.ok(await controls.stop.isEnabled());
   assert.ok(await f.page.getByRole('button', { name: 'Next members' }).isEnabled());
   assert.deepEqual(f.calls.filter(c => c.path === parentPath).map(c => c.q.overview || 'status'), ['true', 'status']);
});

function configureEvidence(f) {
   const [alpha, beta] = f.overview.children;
   Object.assign(beta, { status: 'passed', product_id: 'product-beta' });
   Object.assign(alpha, { product_id: 'product-alpha' });
   f.overview.dependency_index[alpha.task_id].depends_on = [{ ...edge(beta), satisfied: true, gap: undefined }];
   f.state.manifest = { ...alpha, manifest: { dependencies: [{ ...beta, node: beta.child_key }] } };
   f.state.checks = { ...alpha, check_id: 'check-alpha', attempt: 2, result: { event_id: 7, passed: true } };
   f.state.statuses[alpha.task_id] = { execution_node_id: 'execution-node-A' };
}

async function readAuthorizedEvidence(f) {
   await f.toggle.click();
   await f.node('alpha').click();
   await f.inspector.getByText('execution-node-A', { exact: true }).waitFor();
   await f.inspector.getByText(/Checks passed · check-alpha/).waitFor();
   await f.inspector.getByText(/Downstream input binds product-beta/).waitFor();
}

async function delaySection(f, section, status) {
   await f.node('join').click();
   const started = Promise.withResolvers(), release = Promise.withResolvers();
   f.state.sectionHold = { id: 'member-alpha', section, status, start: started.resolve, delay: release.promise };
   const sibling = section === 'checks' ? 'manifest' : 'checks';
   const received = f.page.waitForResponse(res => {
      const q = new URL(res.url()).searchParams;
      return q.get('child_task_id') === 'member-alpha' && q.get('section') === sibling && res.status() === 200;
   });
   await f.node('alpha').click();
   await started.promise;
   await (await received).finished();
   return release.resolve;
}

for (const section of ['manifest', 'checks']) {
   for (const code of [403, 404]) {
      test('late ' + section + ' ' + code + ' after member revocation clears successful sibling evidence', options, async t => {
         const f = await fixture(t, 'en-GB', true);
         configureEvidence(f);
         await f.start();
         const controls = await openAssignment(f);
         await readAuthorizedEvidence(f);
         const release = await delaySection(f, section, code);
         const before = f.calls.length;
         f.state.statusErrors['member-alpha'] = code;
         release();
         await assertAccessRetired(f, controls);
         assert.deepEqual(f.calls.slice(before).filter(c => c.path === parentPath).map(c => c.q.child_task_id), ['member-alpha']);
      });
   }

   test('restricted ' + section + ' with authorized member retains fresh status and permitted sibling', options, async t => {
      const f = await fixture(t, 'en-GB', true);
      configureEvidence(f);
      await f.start();
      const controls = await openAssignment(f);
      await readAuthorizedEvidence(f);
      const release = await delaySection(f, section, 403);
      f.state.statuses['member-alpha'].execution_node_id = 'rechecked-node';
      release();
      await f.inspector.getByText('rechecked-node').waitFor();
      const checksDenied = section === 'checks';
      await f.inspector.getByText(checksDenied ? 'Host check evidence is inaccessible.' : 'The input manifest is inaccessible.').waitFor();
      const body = await f.inspector.innerText();
      assert.equal(body.includes('Checks passed · check-alpha'), !checksDenied);
      assert.equal(body.includes('Downstream input binds product-beta'), checksDenied);
      assert.equal(await controls.editor.inputValue(), 'member draft');
      assert.ok(await controls.stop.isEnabled());
   });
}

test('member removal cancels the selected read and reauthorization requires a new selection', options, async t => {
   const f = await fixture(t);
   configureEvidence(f);
   await f.start();
   await readAuthorizedEvidence(f);
   await f.node('join').click();
   const started = Promise.withResolvers(), delayed = Promise.withResolvers(), finished = Promise.withResolvers();
   f.state.statuses['member-alpha'].execution_node_id = 'retired-node';
   f.state.hold = { id: 'member-alpha', start: started.resolve, delay: delayed.promise, finish: finished.resolve };
   await f.node('alpha').click();
   await started.promise;
   const version = f.overview.updated_at;
   f.state.overview = { ...f.overview, updated_at: version + 1, children: f.overview.children.slice(1) };
   await f.refresh();
   await f.node('beta').waitFor();
   assert.equal(await f.node('alpha').count(), 0);
   assert.equal(await f.panel.locator('[data-from="member-alpha"],[data-to="member-alpha"]').count(), 0);
   delayed.resolve(); await finished.promise; delete f.state.hold;
   assert.equal(await f.inspector.count(), 0);
   const reads = () => f.calls.filter(c => c.path === parentPath && c.q.child_task_id === 'member-alpha').length;
   const prior = reads();
   f.state.overview = { ...f.overview, updated_at: version + 2 };
   f.state.statuses['member-alpha'].execution_node_id = 'reauthorized-node';
   await f.refresh();
   await f.node('alpha').waitFor();
   assert.equal(await f.node('alpha').getAttribute('aria-pressed'), 'false');
   assert.equal(await f.inspector.count(), 0);
   assert.equal(reads(), prior);
   await f.node('alpha').click();
   await f.inspector.getByText('reauthorized-node').waitFor();
   assert.equal(reads(), prior + 1);
   assert.doesNotMatch(await f.panel.innerText(), /retired-node/);
});

test('an expanded graph retains zoom, pan and keyboard focus through the fifteen-second checkpoint refresh', options, async t => {
   const f = await fixture(t);
   await f.page.emulateMedia({ colorScheme: 'dark' });
   await f.start(); await f.toggle.click();
   await f.page.getByRole('button', { name: 'Expand graph' }).click();
   const dialog = f.page.getByRole('dialog', { name: 'Execution topology' });
   assert.ok(await dialog.evaluate(el => el.closest('.dark') !== null));
   const viewport = dialog.getByRole('region', { name: /arrow keys/ });
   const zoom = dialog.getByRole('button', { name: 'Zoom in' });
   await zoom.click(); await zoom.click();
   await viewport.focus(); await f.page.keyboard.press('ArrowRight');
   await f.node('alpha').focus();
   const position = () => viewport.evaluate(el => ({ left: el.scrollLeft, width: el.scrollWidth }));
   await viewport.evaluate(el => el.scrollTo(60, 0));
   const before = await position();
   assert.ok(before.left > 0);
   const started = Promise.withResolvers(), release = Promise.withResolvers();
   f.state.holdOverview = { start: started.resolve, delay: release.promise };
   await f.page.clock.fastForward(16_000);
   await started.promise;
   assert.ok(await dialog.isVisible());
   assert.equal(await dialog.locator('[data-node]').count(), 0);
   release.resolve();
   await f.node('alpha').waitFor();
   assert.deepEqual(await position(), before);
   assert.equal(await f.node('alpha').evaluate(el => el === document.activeElement), true);
});

test('a replacement product at the same generation cannot receive late checks, review or pins from the prior product', options, async t => {
   const f = await fixture(t);
   configureEvidence(f);
   const alpha = f.overview.children[0];
   const review = { run_id: alpha.run_id, product_id: alpha.product_id, round: 1, review_id: 2,
      current: true, reviewer_kind: 'example', verdict: 'original-verdict' };
   f.state.statuses[alpha.task_id].product = { run_id: alpha.run_id, product_id: alpha.product_id };
   f.state.statuses[alpha.task_id].review = review;
   f.state.reviews = [review];
   await f.start(); await readAuthorizedEvidence(f);
   await f.inspector.getByText(/original-verdict/).waitFor();
   const started = Promise.withResolvers(), delayed = Promise.withResolvers(), finished = Promise.withResolvers();
   f.state.hold = { id: alpha.task_id, start: started.resolve, delay: delayed.promise, finish: finished.resolve };
   alpha.product_id = 'replacement';
   await f.refresh(); await started.promise;
   await f.inspector.getByText('replacement', { exact: true }).waitFor();
   delayed.resolve(); await finished.promise;
   await f.panel.locator('[aria-busy="false"]').waitFor();
   assert.doesNotMatch(await f.inspector.innerText(), /original-verdict|Downstream input binds|check-alpha|execution-node-A/);
});

test('dated checkpoints cannot restore a removed member through an older, undated or malformed replay', options, async t => {
   const f = await fixture(t);
   await f.start(); await f.toggle.click(); await f.node('alpha').waitFor();
   const version = f.overview.updated_at;
   f.state.overview = { ...f.overview, updated_at: version + 1, children: f.overview.children.slice(1) };
   await f.refresh(); await f.node('beta').waitFor();
   assert.equal(await f.node('alpha').count(), 0);
   for (const updated_at of [version, undefined, 'invalid']) {
      f.state.overview = { ...f.overview, updated_at };
      const received = f.page.waitForResponse(res => new URL(res.url()).searchParams.get('overview') === 'true');
      await f.refresh(); await (await received).finished();
      await f.page.getByText('Execution topology unavailable for this checkpoint.').waitFor();
      assert.equal(await f.node('alpha').count(), 0);
   }
});

test('member status cannot move the same binding back to an earlier observation', options, async t => {
   const f = await fixture(t);
   const id = 'member-alpha';
   f.state.statuses[id] = { updated_at: 20, stage: { stage_id: 'verify', turn: 3 }, execution_node_id: 'current-node' };
   await f.start(); await f.toggle.click(); await f.node('alpha').click();
   await f.inspector.getByText('current-node').waitFor();
   f.state.statuses[id] = { updated_at: 10, stage: { stage_id: 'verify', turn: 1 }, execution_node_id: 'earlier-node' };
   const received = f.page.waitForResponse(res => new URL(res.url()).searchParams.get('section') === 'checks');
   await f.refresh(); await (await received).finished();
   await f.panel.locator('[aria-busy="false"]').waitFor();
   assert.doesNotMatch(await f.inspector.innerText(), /earlier-node|current-node/);
});

test('Chinese retained-product recheck shows the localized waiting instruction and phase', options, async t => {
   const f = await fixture(t, 'zh-CN');
   Object.assign(f.overview.children[0], { status: 'blocked', reason: 'NODE_TIMEOUT', display_phase: 'reconciling',
      product_state: 'pending_verification', next_step: 'Wait for read-only verification of the retained product' });
   await f.start(); await f.toggle.click();
   await f.page.locator('[data-node="member-alpha"]').click();
   const inspector = f.page.getByRole('region', { name: '运行证据' });
   await inspector.getByText(/NODE_TIMEOUT · 等待对保留的产物进行只读复核/).waitFor();
   assert.doesNotMatch(await inspector.innerText(), /reconciling|pending_verification|Wait for read-only/);
});

test('targeted repair needs a saved impact and a second decision, lost approval reuses its key', options, async t => {
   const { page, state, overview, start, refresh } = await fixture(t, 'en-GB', true);
   const { status, link, preview, facts } = rejectedParent(overview);
   state.parentStatus = status;
   state.link = link;
   state.canRepair = true;
   state.reports = [];
   const path = 'board/issues/' + link.issue_id + '/workflow';
   const writes = [];
   let proposal;
   state.workflow = async (route, url) => {
      const req = route.request();
      const ok = data => route.fulfill({ json: { schema_version: 1, ok: true, data } });
      if (url === path + '/evidence') {
         assert.deepEqual(req.postDataJSON(), { target: facts.target });
         return ok(facts);
      }
      assert.equal(url, path);
      if (req.method() === 'GET') return ok({ repair: proposal });
      const body = req.postDataJSON();
      const key = req.headers()['idempotency-key'];
      writes.push({ body, key });
      if (body.action === 'propose_repair') {
         proposal = { preview, request_id: key, actor: 'owner', request: { ...body.repair, reason: body.reason, impact_sha256: preview.impact_sha256 } };
         return ok({ repair: proposal });
      }
      if (writes.length === 2) return route.abort('failed');
      return ok({ repair: { ...proposal, apply_key: key, receipt: { ...preview, input_id: 'new-material', input_revision: 1 } } });
   };
   await start();
   const button = name => page.getByRole('button', { name, exact: true });
   await button('Delivery').click();
   const panel = page.getByRole('region', { name: 'Parent acceptance and delivery' });
   await button('Prepare targeted repair').click();
   await panel.getByLabel('Feedback for the member').fill('Handle empty pages');
   assert.ok(await button('Save proposal and show impact').isDisabled());
   await panel.getByLabel('Member to rebuild').selectOption('member-alpha');
   assert.equal(writes.length, 0);
   await button('Save proposal and show impact').click();
   await panel.getByText(/Impact digest/).waitFor();
   assert.ok(await button('Confirm this rebuild').isDisabled());
   assert.match(await panel.textContent(), /Includes a manual approval/);
   assert.match(await panel.textContent(), /git-alpha.*git-join.*Products to keep.*git-beta/);
   assert.ok(await panel.evaluate(el => el.scrollWidth <= el.clientWidth + 1));
   assert.equal(writes.length, 1);
   assert.equal(writes[0].body.expected_revision, 3);
   assert.deepEqual(writes[0].body.repair.final, { final_run_id: 'run-final', final_generation: 2,
      parent_criterion: 'page-budget', receipt_id: 'proof-page-budget' });
   link.pending = true;
   link.revision++;
   state.revision++;
   await page.reload();
   await button('Delivery').click();
   await button('Inspect pending proposal').click();
   await panel.getByLabel('Decision reason').fill('Checked the retained changes');
   assert.equal(writes.length, 1);
   await button('Confirm this rebuild').click();
   await button('Retry original request').click();
   await panel.getByText(/Rebuild recorded/).waitFor();
   assert.deepEqual(writes[1], writes[2]);
   assert.ok(writes[1].key && writes[1].key !== writes[0].key);
   assert.deepEqual(writes[1].body, { action: 'apply_repair', expected_revision: 4, reason: 'Checked the retained changes',
      impact_sha256: preview.impact_sha256 });
   state.canRepair = false;
   state.revision++;
   await refresh();
   await panel.getByText(/Rebuild recorded/).waitFor({ state: 'detached' });
   assert.equal(await button('Inspect pending proposal').count(), 0);
   assert.equal(writes.length, 3);
});
