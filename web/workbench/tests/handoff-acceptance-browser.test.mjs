import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';

const playwright = process.env.ATO_BOARD_PLAYWRIGHT;
const options = { skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to use Chromium', timeout: 30_000 };
const release = new URL('../release/', import.meta.url);
const origin = 'https://board.invalid';
const base = '/workbench/board/';
const api = '/workbench/api/v1/';
const root = 'task-' + '1'.repeat(32);
const member = 'task-' + '2'.repeat(32);
const author = 'task-' + '3'.repeat(32);
const run = 'run-' + '4'.repeat(32);
const old = 'product-' + 'a'.repeat(64);
const product = 'product-' + 'b'.repeat(64);
const head = 'b'.repeat(40);
const criteria = [
   { id: 'examples', kind: 'command', description: 'Execute the documented examples' },
   { id: 'contract', kind: 'manual', description: 'Compare the upstream contract' },
   { id: 'layout', kind: 'manual', description: 'Read the narrow preview' },
];

async function fixture(t, kind = 'child') {
   const standalone = kind === 'standalone';
   const parent = kind === 'parent';
   const { chromium } = await import(pathToFileURL(playwright).href);
   const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
   t.after(() => browser.close());
   const page = await browser.newPage({ locale: 'en-GB', viewport: { width: 390, height: 780 }, serviceWorkers: 'block' });
   page.setDefaultTimeout(5000);
   const calls = [], unexpected = [];
   page.on('pageerror', e => unexpected.push(String(e)));
   const task = standalone ? root : member;
   const path = 'tasks/' + root;
   const state = { generation: standalone ? undefined : 2, product, commit: head, revision: 1, review: undefined,
      rows: criteria.slice(0, 2).map(c => ({ criterion_id: c.id, kind: c.kind, description: c.description, state: 'pending', reason: 'no_evidence' })),
      reports: [{ ref: 'pr-15', source: 'historical_vcs', state: 'open', provider: 'github', repository: 'docs/guide',
         base: 'main', url: 'https://vcs.invalid/pull/15' }],
      reminders: [], inputs: [], environment: undefined, decision: undefined };
   const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', base + 'assets/');
   await page.route('**/*', async route => {
      const req = route.request(), url = new URL(req.url()), query = Object.fromEntries(url.searchParams);
      const call = { origin: url.origin, path: url.pathname, query, method: req.method(), body: req.postData() };
      calls.push(call);
      const reject = () => { unexpected.push(call); return route.abort(); };
      if (url.origin !== origin || call.method !== 'GET' || call.body !== null) return reject();
      if (url.pathname.startsWith(base + 'assets/')) return route.fulfill({ path: fileURLToPath(new URL(url.pathname.slice(base.length), release)) });
      if (url.pathname === base + path + (standalone || parent ? '' : '/' + task)) return route.fulfill({ contentType: 'text/html', body: state.answer ? html.replace('</head>', '<meta name="ato-board-actions" content="true"></head>') : html });
      const endpoint = url.pathname.slice(api.length);
      const ok = data => route.fulfill({ json: { schema_version: 1, ok: true, data } });
      const denied = () => route.fulfill({ status: 403, json: { ok: false, error: { code: 'FORBIDDEN' } } });
      if (!url.pathname.startsWith(api)) return reject();
      if (endpoint === 'board/capabilities') return ok({ can_control: false, can_answer: !!state.answer, can_act: false });
      if (endpoint === 'execution-board') {
         const card = { root_task_id: root, task_id: task, kind: parent ? 'child' : kind, child_key: standalone ? undefined : 'reviewer',
            title: 'Correct the API guide', raw_status: 'completed', display_phase: 'passed', allowed_actions: ['inspect'],
            run_id: run, generation: state.generation, product_id: state.product,
            ...state.card, planned_handoffs: state.plans, dependencies: state.dependencies ?? (standalone ? [] : [{ upstream_task_id: author, upstream_key: 'research', expected_product: 'Contract report', criterion_id: 'contract' }]) };
         return ok({ snapshot_sequence: state.revision, filters: {}, assigned_count: 0, groups: [{
            root: standalone ? card : { root_task_id: root, task_id: root, kind: 'parent', title: 'Documentation', display_phase: 'running' },
            members: standalone || state.memberHidden ? [] : [card], summary: {} }] });
      }
      if (!standalone && endpoint === path && query.overview === 'true' && !query.child_task_id) return ok({ task_id: root, children: [] });
      if (endpoint === 'tasks/' + task + '/goal' && state.reviewReader && !query.child_task_id) {
         return ok({ task_id: task, anchor_task_id: root, objective: 'Correct the API guide' });
      }
      if (parent && !query.child_task_id && endpoint === path + '/inputs') return ok({ task_id: root, stored_revision: 0, inputs: [] });
      if (parent && !query.child_task_id && endpoint === path + '/evidence' && query.section === 'spec') return ok({ task_id: root });
      if (query.child_task_id !== (standalone ? undefined : member)) return reject();
      if (state.reject && (state.reject === query.section || endpoint === path + '/' + state.reject || state.reject === 'status' && endpoint === path)) return denied();
      if (endpoint === path + '/inbox' && state.card?.questions) return ok({ task_id: task, requests: [{ request_id: 'q', task_id: task, question: 'Which report revision?', occurrence: { kind: 'answer', task_id: task, question_id: 'q', occurrence_id: 'ask-q', run_id: run, generation: state.generation } }] });
      if (endpoint === path + '/reviews' && (state.review || state.panel)) {
         if (state.groupPage) return ok(await state.groupPage(query));
         const rec = { ...state.review, assessments: state.safeAssessments, review_id: 72 };
         const common = { task_id: task, section: query.section, next_cursor: null };
         if (query.section === 'legacy') return ok({ ...common, items: [rec, ...state.later ?? []], total: 1 + (state.later?.length ?? 0) });
         if (query.review_id !== '72') return reject();
         const bound = { ...common, review_id: 72, product_id: rec.product_id, run_id: rec.run_id };
         if (query.section === 'findings') return ok({ ...bound, items: [], total: 0 });
         if (query.section === 'checked_items') {
            if (state.holdItems) await state.holdItems();
            try {
               await ok({ ...bound, items: ['Compared API index revision 1, section 4.'], total: 1 });
            } finally {
               state.itemsFinished?.();
            }
            return;
         }
      }
      if (endpoint === path) return ok({ task_id: task, parent_task_id: standalone ? undefined : root, role: kind === 'final' ? 'final_acceptance' : kind, status: 'completed',
         run_id: run, generation: state.generation, product: { product_id: state.product, run_id: run, commit: state.commit },
         criterion_evidence: state.rows, reviewer_configured: true, review: state.review, review_panel: state.panel, remote_delivery: state.remote,
         input: { stored_revision: 2, selected_revision: 2, native_ack_revision: 2 },
         execution_evidence: { run_id: run, handoff: { selected_revision: 2, dispatch_event_id: 40 }, execution_environment: state.environment },
         ...state.status, ...state.decision });
      if (endpoint === path + '/trace') return ok({ task_id: task, run_id: query.run_id ?? run, trace_version: 1, events: [] });
      if (endpoint === path + '/activity') return ok({ summary: { run_id: run, status: 'stopped', review_trend: [] }, events: [] });
      if (endpoint === path + '/activity/stream') return route.fulfill({ contentType: 'text/event-stream', body: '' });
      if (endpoint === path + '/inputs') {
         const response = { task_id: task, inputs: state.inputs, stored_revision: state.stored ?? 2 };
         const hold = state.holdInputs;
         if (hold) { hold.started(); await hold.delay; }
         try { return await (state.denied && !hold ? denied() : ok(response)); }
         finally { hold?.finished(); }
      }
      if (endpoint === path + '/evidence') {
         if (query.section === 'spec') {
            const result = { task_id: task, spec: { worker_contract: { objective: 'Correct the API guide',
               scope: 'Open the documentation PR at the reviewed commit.', authorization: 'Open a PR only.', acceptance: criteria } } };
            return ok(result);
         }
         if (query.section === 'manifest' && !standalone) return ok({ task_id: task, generation: state.generation, run_id: run,
            registered_receipt: state.registration, manifest: { dependencies: [{ task_id: author, node: 'research', generation: 1, run_id: 'run-author', product_id: 'product-report' }] } });
         if (query.section === 'standalone_delivery' && standalone && query.run_id === (state.card?.run_id ?? run)) return ok({ task_id: task,
            run: { run_id: query.run_id, commit: state.commit, product_id: state.product, checks: [], ...state.batch }, disposition: { state: 'present' },
            cleanup: null, delivery_reminders: state.reminders });
         if (query.section === 'checks') return ok({ task_id: task });
         if (query.section === 'run_usage') return ok({ task_id: task, runs: [{ run_id: state.card?.run_id ?? run }] });
      }
      if (standalone && endpoint === path + '/delivery-facts') return ok({ task_id: root,
         reports: state.reports });
      return reject();
   });
   const start = async () => {
      await page.goto(origin + base + path + (standalone || parent ? '' : '/' + member));
      await page.getByRole('heading', { name: parent ? 'Documentation' : 'Correct the API guide', exact: true }).waitFor();
   };
   t.after(() => assert.deepEqual(unexpected, []));
   return { page, start, state, calls };
}

function hostPass(task) {
   return { criterion_id: 'examples', kind: 'command', description: criteria[0].description, state: 'passed',
      evidence: { source: 'host_check', base_commit: '1'.repeat(40), run_id: run, product_id: product, receipt_id: 'host-B', event_id: 61 },
      provenance: [{ task_id: task, kind: 'input_revision', state: 'verified', input_id: 'example-index', revision: 1, covered_by_check: true }] };
}

async function openAcceptance(page) {
   await page.getByRole('button', { name: 'Delivery', exact: true }).click();
   const entry = page.getByRole('button', { name: 'Product acceptance', exact: true });
   await entry.focus();
   await page.keyboard.press('Enter');
   const panel = page.locator('#product-acceptance');
   await panel.getByRole('heading', { name: 'Independent review' }).waitFor();
   assert.ok(await panel.evaluate(el => el.open && el.scrollWidth <= el.clientWidth));
   return panel;
}

test('saved report and acknowledged handoff leave the affected criterion open when the reviewer lacks access', options, async t => {
   const { page, state, start, calls } = await fixture(t);
   state.rows[0] = hostPass(member);
   state.rows[1].provenance = [{ kind: 'input_revision', state: 'forbidden', input_id: 'hidden-reference' }];
   state.inputs = [{ id: 'moved', revision: 2, actor: 'research', origin: 'cli', text: 'Report saved separately. See the updated index.',
      materials: [{ path: 'reports/contract-v2.md', commit: head }] }];
   state.review = { current: true, round: 2, run_id: run, product_id: product, verdict: 'request_changes', reviewer_kind: 'codex',
      assessments: { requirements: { conclusion: 'needs_evidence', summary: 'Examples verified against index revision 1.' },
         missing_evidence: ['Contract report revision 2 denied to reviewer. Research must provide a readable copy of reports/contract-v2.md.'] } };
   state.safeAssessments = { ...state.review.assessments,
      code_quality: { conclusion: 'met', summary: 'Reviewed reports/quality.md revision 1.' } };
   state.review.assessments = {
      requirements: { conclusion: 'met', summary: '/private/synthetic/requirements' },
      code_quality: { conclusion: 'met', summary: '/private/synthetic/quality' },
      missing_evidence: ['/private/synthetic/missing'],
   };
   await start();
   await page.getByText('Saved material reference · reports/contract-v2.md · ' + head).waitFor();
   const panel = await openAcceptance(page);
   const report = panel.getByRole('listitem').filter({ hasText: criteria[1].description });
   await report.getByText(/research → reviewer · Contract report/).waitFor();
   await report.getByText(/Downstream input binds product-report/).waitFor();
   await report.getByText(/Manual criterion · Unverified/).waitFor();
   await report.getByText(/Access to the source for this criterion was denied/).waitFor();
   await panel.getByText(/Evidence requested by reviewer · Contract report revision 2 denied.*reports\/contract-v2.md/).waitFor();
   await panel.getByText(/Examples verified against index revision 1/).waitFor();
   await panel.getByText('Host checks · Passed').waitFor();
   await panel.getByText(/Reviewed reports\/quality.md revision 1/).waitFor();
   assert.doesNotMatch(await page.content(), /private\/synthetic/);
   await panel.getByText('This host check covered the input revision.').waitFor();
   await panel.getByText(/Included in the selected input at dispatch · Trace #40/).waitFor();
   assert.doesNotMatch(await report.innerText(), /covered the input revision|host-B|Manually accepted|hidden-reference/);
   const status = new URL(await panel.getByRole('link', { name: /criterion evidence in task status/ }).getAttribute('href'), origin);
   assert.equal(status.pathname, api + 'tasks/' + root);
   assert.equal(status.searchParams.get('child_task_id'), member);
   assert.ok(calls.some(c => c.query.section === 'manifest' && c.query.child_task_id === member));
   assert.ok(calls.some(c => c.path.endsWith('/inputs') && c.query.child_task_id === member));
   assert.deepEqual(calls.filter(c => c.path.endsWith('/reviews')).map(c => c.query),
      [{ section: 'legacy', cursor: '0', limit: '20', child_task_id: member }]);
   assert.ok(!calls.some(c => c.path.endsWith('/delivery-facts')));
});

test('review citations load only for the selected round and a late page cannot attest to a replacement', options, async t => {
   const { page, state, start, calls } = await fixture(t);
   state.reviewReader = true;
   state.review = { current: true, round: 1, run_id: run, product_id: product, verdict: 'approve', reviewer_kind: 'codex' };
   await start();
   const report = await openAcceptance(page);
   await report.getByRole('button', { name: 'Review details' }).click();
   const records = page.locator('#task-review-evidence');
   const items = records.locator('summary').filter({ hasText: 'Items cited by the reviewer' });
   await items.waitFor();
   assert.ok(!calls.some(c => c.query.section === 'checked_items'));
   await items.click();
   await records.getByText('Compared API index revision 1, section 4.').waitFor();
   const requests = calls.filter(c => c.query.section === 'checked_items');
   assert.equal(requests.length, 1);
   assert.deepEqual(requests[0].query, { section: 'checked_items', review_id: '72', cursor: '0', limit: '5', child_task_id: member });
   await items.click();
   const finished = new Promise(resolve => { state.itemsFinished = resolve; });
   let started, releasePage;
   const startedReading = new Promise(resolve => { started = resolve; });
   const delayed = new Promise(resolve => { releasePage = resolve; });
   state.holdItems = async () => { started(); await delayed; };
   await items.click();
   await startedReading;
   state.product = old;
   state.generation++;
   state.revision++;
   state.denied = true;
   state.review.current = false;
   await page.getByRole('button', { name: 'Refresh task status' }).click();
   const replacement = await openAcceptance(page);
   await replacement.getByText(/Reviewer configured. A verdict for this product is still unverified/).waitFor();
   releasePage();
   await finished;
   await page.evaluate(() => new Promise(requestAnimationFrame));
   assert.equal(await page.getByText('Compared API index revision 1, section 4.').count(), 0);
   assert.equal(await page.locator('#task-review-evidence').count(), 0);
});

test('PR-only product change retires old checks and review while keeping the frozen untested criterion', options, async t => {
   const { page, state, start, calls } = await fixture(t, 'standalone');
   state.product = old;
   state.commit = 'a'.repeat(40);
   state.rows[0] = hostPass(root);
   state.rows[0].evidence = { ...state.rows[0].evidence, product_id: old, receipt_id: 'host-A' };
   state.review = { current: true, run_id: run, product_id: old, round: 1, verdict: 'approve', reviewer_kind: 'codex' };
   await start();
   await page.getByRole('button', { name: 'Delivery', exact: true }).click();
   await page.getByText('PR reported. Head commit unverified in delivery facts.').waitFor();
   await page.getByRole('link', { name: state.reports[0].url }).waitFor();
   let panel = await openAcceptance(page);
   await panel.getByText('Status records round 1 · approve').waitFor();
   await panel.getByText('Host checks · Passed').waitFor();
   state.product = product;
   state.commit = head;
   state.revision++;
   await page.getByRole('button', { name: 'Refresh task status' }).click();
   panel = await openAcceptance(page);
   await panel.getByText(/Round 1 · historical receipt.*approve/).waitFor();
   await panel.getByText(/Reviewer configured. A verdict for this product is still unverified/).waitFor();
   await panel.getByText('Host checks · Historical evidence only').waitFor();
   await panel.getByRole('listitem').filter({ hasText: criteria[2].description }).getByText('Manual criterion · Unverified for this product').waitFor();
   assert.doesNotMatch(await panel.innerText(), /Status records round|Host checks · Passed|This host check covered/);
   await page.getByRole('combobox', { name: 'Interface language' }).selectOption('zh-CN');
   await panel.getByText('宿主检查 · 仅有历史证据').waitFor();
   assert.deepEqual(calls.filter(c => c.path.endsWith('/reviews')).map(c => c.query), [{ section: 'legacy', cursor: '0', limit: '20' }]);
   assert.deepEqual(calls.filter(c => c.path.endsWith('/delivery-facts')).map(c => [c.method, c.path, c.query]),
      Array(2).fill(['GET', api + 'tasks/' + root + '/delivery-facts', {}]));
});

test('product decision, PR report, remote containment, process release and worktree each need their own record', options, async t => {
   const { page, state, start, calls } = await fixture(t, 'standalone');
   const occurrence = { kind: 'accept', task_id: root, run_id: run, product_id: product, occurrence_id: 'decision-B' };
   state.decision = { acceptance_occurrence: occurrence, acceptance: { disposition: 'accepted', run_id: run, product_id: product,
      decision: { version: 1, state: 'recorded', receipt_id: 'accepted-B', occurrence } } };
   state.environment = { run_id: run, version: 1, cleanup: 'released', process_groups: [] };
   await start();
   await page.getByRole('button', { name: 'Delivery', exact: true }).click();
   await page.getByText('Product decision · Manually accepted · accepted-B').waitFor();
   await page.getByText(/Process release unverified/).waitFor();
   await page.getByText(/No target branch declared in the visible delivery records/).waitFor();
   await page.getByText(/For a PR-only task/).waitFor();
   const delivery = page.locator('section[aria-labelledby=standalone-delivery-title]');
   await delivery.getByRole('link', { name: 'https://vcs.invalid/pull/15' }).waitFor();
   assert.doesNotMatch(await delivery.innerText(), /Contained in target branch|Archived|Removed|Merged/);
   const refresh = async () => {
      await page.getByRole('button', { name: 'Overview', exact: true }).click();
      await page.getByRole('button', { name: 'Refresh task status' }).click();
      await page.getByRole('button', { name: 'Delivery', exact: true }).click();
   };
   state.reminders = [{ target_ref: 'refs/heads/release', source_commit: state.commit, state: 'unobserved', guidance: 'reconcile_target' }];
   state.revision++;
   await refresh();
   await delivery.getByText(/refs\/heads\/release · Intent recorded, unobserved/).waitFor();
   state.reminders[0] = { ...state.reminders[0], state: 'verified', guidance: 'verified', source_commit: 'a'.repeat(40),
      latest_observation: { state: 'verified', remote_head: 'c'.repeat(40), observed_at: '2026-01-02T12:00:00Z' } };
   state.revision++;
   await refresh();
   await delivery.getByText(new RegExp('Target observation does not establish containment.*Historical evidence only.*' + 'a'.repeat(40))).waitFor();
   assert.doesNotMatch(await delivery.innerText(), /Contained in target branch/);
   state.reminders[0].source_commit = head;
   state.revision++;
   await refresh();
   await delivery.getByText(/Stored observation recorded containment/).waitFor();
   await delivery.getByText(/Current run, product and remote binding unverified/).waitFor();
   assert.doesNotMatch(await delivery.innerText(), /refs\/heads\/release · Contained in target branch/);
   state.remote = [{ ...state.reminders[0], task_id: root, run_id: run, product_id: product, origin_sha256: '9'.repeat(64) }];
   state.environment.process_groups = [{ process_identity_ref: 24, evidence_event_id: 50, source: 'executor_cleanup', disposition: 'exited' }];
   state.revision++;
   await refresh();
   await delivery.getByText('refs/heads/release · Contained in target branch').waitFor();
   await page.getByText('Recorded process groups released · run environment').waitFor();
   assert.ok(calls.some(c => c.query.section === 'standalone_delivery' && c.query.run_id === run));
   assert.ok(calls.some(c => c.path.endsWith('/delivery-facts')));
   assert.ok(!calls.some(c => c.query.section === 'manifest' || c.path.includes('cleanup')));
});

for (const [kind, label] of [['child', 'Member acceptance'], ['final', 'Final acceptance']]) {
   test(kind + ' decision remains scoped to its own generation', options, async t => {
      const { page, state, start } = await fixture(t, kind);
      const occurrence = { kind: 'accept', task_id: member, run_id: run, product_id: product, generation: state.generation,
         occurrence_id: 'decision-' + kind };
      state.decision = { acceptance_occurrence: occurrence, acceptance: { disposition: 'accepted', run_id: run, product_id: product,
         decision: { version: 1, state: 'recorded', receipt_id: 'accepted-' + kind, occurrence } } };
      await start();
      const delivery = page.getByRole('button', { name: 'Delivery', exact: true });
      await delivery.click();
      await page.getByText(label + ' · Manually accepted · accepted-' + kind).waitFor();
      const parent = page.getByRole('link', { name: 'Inspect final acceptance in the parent task' });
      if (kind === 'child') {
         assert.equal(new URL(await parent.getAttribute('href'), origin).pathname, base + 'tasks/' + root);
         assert.equal(await page.getByText(/^Final acceptance ·/).count(), 0);
      } else assert.equal(await parent.count(), 0);
      state.generation++;
      state.revision++;
      await page.getByRole('button', { name: 'Overview', exact: true }).click();
      await page.getByRole('button', { name: 'Refresh task status' }).click();
      await delivery.click();
      await page.getByText(label + ' · Unverified for this product').waitFor();
      assert.equal(await page.getByText(label + ' · Manually accepted · accepted-' + kind).count(), 0);
   });
}

function refresh(page) {
   return page.getByRole('button', { name: 'Refresh task status' }).first().click();
}

for (const kind of ['standalone', 'child', 'final']) {
   test(kind + ' human_decision applies only to the approved criterion and current binding', options, async t => {
      const { page, state, start } = await fixture(t, kind);
      const standalone = kind === 'standalone';

      const row = state.rows[1];
      Object.assign(row, { reason: 'human_decision', eligibility: 'reference_only', state: 'passed',
         evidence: { source: 'human_acceptance', product_id: product, run_id: run, base_commit: head,
            receipt_id: standalone ? 'human-contract' : '' } });
      state.registration = standalone ? undefined : { receipt_id: 'parent-registration', run_id: run, task_id: member,
         generation: state.generation, product_id: product };
      state.decision = { acceptance: { state: 'accepted', run_id: run } };
      await start();
      const panel = await openAcceptance(page);
      const approved = panel.getByRole('listitem').filter({ hasText: criteria[1].description });
      await approved.getByText('Manual criterion · Manually accepted').waitFor();
      await approved.getByText(standalone ? /human_acceptance · human-contract/ : /human_acceptance/).waitFor();
      await panel.getByRole('listitem').filter({ hasText: criteria[2].description }).getByText(/Manual criterion · Unverified/).waitFor();
      await page.getByRole('button', { name: 'Delivery', exact: true }).click();
      await page.getByText(/^(Product decision|Member acceptance|Final acceptance) · Unverified/).waitFor();
      if (!standalone) await page.getByText('Parent registration receipt parent-registration', { exact: true }).waitFor();
      if (standalone) state.product = old;
      else {
         state.generation++;
         state.registration.generation++;
         Object.assign(row, { state: 'pending', reason: 'generation_mismatch', evidence: undefined });
      }
      state.revision++;
      await page.getByRole('button', { name: 'Overview', exact: true }).click();
      await refresh(page);
      const changed = await openAcceptance(page);
      assert.doesNotMatch(await changed.innerText(), /Manual criterion · Manually accepted/);
      if (standalone) {
         state.product = product;
         state.card = { run_id: 'run-next' };
         state.status = { run_id: 'run-next', product: { run_id: 'run-next', product_id: product, commit: head } };
         await refresh(page);
         await openAcceptance(page);
         await changed.getByText('Manual criterion · Historical evidence only').waitFor();
      } else {
         await page.getByRole('button', { name: 'Delivery', exact: true }).click();
         await page.getByText('Parent registration receipt parent-registration', { exact: true }).waitFor();
         await page.getByText(/^(Member acceptance|Final acceptance) · Unverified/).waitFor();
      }
   });
}

test('each restricted auxiliary source leaves the authorized status evidence readable', options, async t => {
   const { page, state, start, calls } = await fixture(t);
   state.answer = true;
   state.card = { assigned_to_me: true, allowed_actions: ['inspect', 'answer'], questions: [{ question_id: 'q', occurrence_id: 'ask-q' }] };
   state.rows[0] = hostPass(member);
   await start();
   const panel = await openAcceptance(page);
   await page.getByRole('textbox', { name: 'Answer', exact: true }).waitFor();
   for (const section of ['manifest', 'checks', 'run_usage', 'trace', 'inbox']) {
      const before = calls.length;
      state.reject = section;
      state.revision++;
      await refresh(page);
      await openAcceptance(page);
      await panel.getByText('Host checks · Passed').waitFor();
      await panel.getByText(/example-index/).waitFor();
      assert.ok(calls.slice(before).some(c => c.query.section === section || c.path.endsWith('/' + section)), section);
      if (section === 'manifest') await panel.getByText(/dependency manifest could not be read/).waitFor();
      if (section === 'trace') {
         await page.getByRole('button', { name: 'Delivery', exact: true }).click();
         await page.getByText(/Process release unverified/).waitFor();
         assert.equal(await page.locator('a[href*="section=run_environment"]').count(), 0);
         await page.getByRole('button', { name: 'Overview', exact: true }).click();
      }
      if (section === 'inbox') assert.equal(await page.getByRole('textbox', { name: 'Answer', exact: true }).count(), 0);
   }
   state.reject = undefined;
   state.reviewReader = true;
   state.review = { current: true, round: 1, run_id: run, product_id: product, reviewer_kind: 'codex', verdict: 'approve' };
   await refresh(page);
   await openAcceptance(page);
   await panel.getByRole('button', { name: 'Review details' }).click();
   let releaseItems, itemsStarted;
   const delay = new Promise(r => { releaseItems = r; });
   const pending = new Promise(r => { itemsStarted = r; });
   const finished = new Promise(r => { state.itemsFinished = r; });
   state.holdItems = () => { itemsStarted(); return delay; };
   await page.locator('#task-review-evidence summary').filter({ hasText: 'Items cited by the reviewer' }).click();
   await pending;
   state.reject = 'status';
   await refresh(page);
   await page.getByRole('heading', { name: 'Correct the API guide', exact: true }).waitFor({ state: 'detached' });
   releaseItems();
   await finished;
   assert.equal(await page.locator('#product-acceptance').count(), 0);
   assert.equal(await page.getByText('Compared API index revision 1, section 4.').count(), 0);
   assert.doesNotMatch(await page.locator('body').innerText(), /example-index|host-B/);
});

test('the plan, manifest pin, unmapped candidates and saved pre-dispatch sources have distinct meanings', options, async t => {
   const { page, state, start, calls } = await fixture(t);
   state.dependencies = [{ upstream_key: 'research', upstream_task_id: author }];
   state.plans = ['Contract report', 'Layout report'].map(deliverable => ({
      provider_child_key: 'research', consumer_child_key: 'reviewer', status: 'declared', deliverable, available_when: 'provider_passed',
   }));
   state.card = { raw_status: 'queued', display_phase: 'queued', run_id: undefined, product_id: undefined };
   state.status = { status: 'queued', run_id: undefined, product: undefined, execution: { run_id: null },
      execution_evidence: undefined, input: { stored_revision: 2 } };
   state.rows[1].provenance = [
      { kind: 'input_revision', state: 'verified', task_id: member, revision: 2, input_id: 'stored-index' },
      { kind: 'unknown', state: 'unknown' }, { kind: 'input_revision', state: 'invalid_binding', input_id: 'unsafe-id' },
   ];
   await start();
   const panel = await openAcceptance(page);
   const criterion = panel.getByRole('listitem').filter({ hasText: criteria[1].description });
   await criterion.getByText(/Saved input revision 2 · stored-index/).waitFor();
   await panel.getByText(/No selected run. Dispatch and review are unverified/).waitFor();
   await criterion.getByText('Criterion source unknown.').waitFor();
   await criterion.getByText('Source binding is invalid. The revision cannot be identified.').waitFor();
   assert.doesNotMatch(await panel.innerText(), /unsafe-id|at dispatch · Trace|historical run/i);
   for (const plan of state.plans) await panel.getByText('research → reviewer · ' + plan.deliverable + ' · Planned handoff · input binding unverified').waitFor();
   assert.ok(!calls.some(c => c.path.endsWith('/reviews') || c.query.section === 'checks' || c.query.section === 'run_usage'));
   state.card = {};
   state.status = {};
   state.rows[1].provenance = [{ kind: 'input_revision', state: 'forbidden' }];
   state.revision++;
   await refresh(page);
   await openAcceptance(page);
   await panel.getByText(/does not map these candidates to individual criteria/).waitFor();
   await panel.getByText(/Contract report.*product-report.*run-author/).waitFor();
   await panel.getByText(/Layout report.*product-report.*run-author/).waitFor();
   await criterion.getByText(/denied to this viewer/).waitFor();
   await criterion.getByText(/recipient’s review for a citation to this item and version/).waitFor();
   assert.doesNotMatch(await criterion.innerText(), /product-report|stored-index/);
   assert.equal(await panel.getByText(/Evidence requested by reviewer/).count(), 0);
});

test('a restricted review page leaves the visible verdict scoped and omits status assessment text', options, async t => {
   const { page, state, start } = await fixture(t);
   state.review = { current: true, round: 1, run_id: run, product_id: product, verdict: 'approve', reviewer_kind: 'codex',
      assessments: { requirements: { summary: '/private/synthetic/unreadable' } } };
   state.reject = 'legacy';
   await start();
   const denied = page.waitForResponse(r => new URL(r.url()).searchParams.get('section') === 'legacy' && r.status() === 403);
   const panel = await openAcceptance(page);
   await denied;
   await panel.getByText(/current round unconfirmed.*approve/).waitFor();
   await panel.getByText(/requires a readable, matching redacted review page/).waitFor();
   assert.doesNotMatch(await page.content(), /private\/synthetic/);
});

function jointReview(state) {
   state.reviewReader = true;
   const members = ['reader-a', 'reader-b'].map(member_id => ({ member_id, state: 'completed', response_state: 'completed', finding_count: 0 }));
   const record = { group_id: 18, run_id: run, product_id: product, round: 1, config_sha256: 'f'.repeat(64),
      current: true, complete: true, verdict: 'approve', members, finding_count: 0 };
   state.panel = record;
   state.groupPage = async q => {
      const common = { section: q.section, task_id: member, next_cursor: null };
      if (q.section === 'groups') return { ...common, items: [record, ...state.later ?? []] };
      assert.equal(q.group_id, '18');
      const revised = q.section.startsWith('revised_');
      const version = (q.member_id || 'group') + (revised ? '-revised' : '-original');
      const items = q.section.endsWith('checked_items') ? q.member_id ? ['reports/guide.md rev 2'] :
         members.map(m => ({ member_id: m.member_id, text: 'reports/guide.md rev 2' })) : [];
      const response = { ...common, items, group_id: 18, member_id: q.member_id,
         assessments: { requirements: { conclusion: 'met', summary: version + ' requirements' },
            code_quality: { conclusion: 'met', summary: version + ' quality' }, missing_evidence: [version + ' missing reports/preview.md'] } };
      if (state.holdSource && state.holdSource.section === q.section && state.holdSource.member === q.member_id) {
         state.holdSource.started();
         await state.holdSource.delay;
      }
      return response;
   };
   return record;
}

test('joint review preserves both citation owners and replaces original assessments with the selected revision', options, async t => {
   const { page, state, start } = await fixture(t);
   jointReview(state);
   await start();
   const panel = await openAcceptance(page);
   await panel.getByRole('button', { name: 'Review details' }).click();
   const records = page.locator('#task-review-evidence');
   const citations = records.locator('summary').filter({ hasText: 'Items cited by the reviewer' });
   await citations.click();
   for (const id of ['reader-a', 'reader-b']) await records.getByText('member_id ' + id + ' · reports/guide.md rev 2').waitFor();
   const select = records.getByRole('combobox');
   await select.selectOption('findings/reader-a');
   for (const text of ['requirements', 'quality', 'missing reports/preview.md']) await records.getByText('reader-a-original ' + text, { exact: false }).waitFor();
   let release;
   const delay = new Promise(resolve => { release = resolve; });
   const started = new Promise(resolve => { state.holdSource = { section: 'findings', member: 'reader-b', started: resolve, delay }; });
   await select.selectOption('findings/reader-b');
   await started;
   assert.doesNotMatch(await records.innerText(), /reader-a-original/);
   await select.selectOption('revised_findings/reader-a');
   for (const text of ['requirements', 'quality', 'missing reports/preview.md']) await records.getByText('reader-a-revised ' + text, { exact: false }).waitFor();
   assert.match(await records.getByRole('link', { name: /group_id 18/ }).getAttribute('href'), /section=revised_findings.*member_id=reader-a/);
   await citations.click();
   await records.getByText('member_id reader-a · reports/guide.md rev 2').waitFor();
   release();
   await page.evaluate(() => new Promise(requestAnimationFrame));
   assert.doesNotMatch(await records.innerText(), /reader-b-original|reader-a-original/);
});

for (const panelReview of [false, true]) {
   test((panelReview ? 'joint' : 'single') + ' acceptance and review details share the list position and run recheck', options, async t => {
      const { page, state, start, calls } = await fixture(t);
      state.reviewReader = true;
      const rec = panelReview ? jointReview(state) : (state.review = { review_id: 72, current: true, run_id: run,
         product_id: product, round: 1, verdict: 'approve', reviewer_kind: 'codex' });
      const sequence = panelReview ? 'config_sha256' : 'reviewer_kind';
      const later = { ...rec, round: 2, [panelReview ? 'group_id' : 'review_id']: 90 };
      await start();
      for (const [change, position] of [
         [undefined, 'current'], [later, 'historical'], [{ ...later, [sequence]: undefined }, 'unconfirmed'],
         [{ ...later, [sequence]: 'other' }, 'current'], [{ ...later, run_id: 'run-next' }, 'unconfirmed'],
      ]) {
         if (change) {
            state.later = [change];
            state.revision++;
            await refresh(page);
         }
         const before = calls.length;
         const acceptance = await openAcceptance(page);
         const label = position === 'current' ? 'Current round 1' : position === 'historical' ?
            'Round 1 · historical receipt' : 'Round 1 · current round unconfirmed';
         await acceptance.getByText(position === 'current' ? 'Status records round 1 · approve' : new RegExp(label + '.*approve')).waitFor();
         await acceptance.getByRole('button', { name: 'Review details' }).click();
         await page.locator('#task-review-evidence').getByRole('region', { name: label }).waitFor();
         assert.equal(calls.slice(before).filter(c => ['legacy', 'groups'].includes(c.query.section)).length, 1);
         if (position !== 'current') assert.doesNotMatch(await acceptance.innerText(), /Status records round 1/);
         if (change?.run_id === 'run-next') assert.ok(calls.slice(before).some(c => c.path === api + 'tasks/' + root && c.query.child_task_id === member));
      }
      if (panelReview) {
         state.product = old;
         state.later = [];
         state.panel = { group_id: rec.group_id, current: false };
         state.revision++;
         await refresh(page);
         const acceptance = await openAcceptance(page);
         await acceptance.getByText(/Round 1 · historical receipt.*approve/).waitFor();
         await acceptance.getByRole('button', { name: 'Review details' }).click();
         await page.locator('#task-review-evidence').getByRole('region', { name: 'Round 1 · historical receipt' }).getByRole('link', { name: 'group_id 18' }).waitFor();
      }
   });
}

test('standalone delivery counts applicable criteria and labels retained run records separately', options, async t => {
   const { page, state, start } = await fixture(t, 'standalone');
   const row = hostPass(root);
   row.evidence.attempt = 1;
   state.rows[0] = row;
   const check = { criterion_id: row.criterion_id, product_id: product, attempt: 1, receipt_id: row.evidence.receipt_id, state: 'passed' };
   state.batch = { checks: [check], checks_passed: true, checks_event_id: 87 };
   state.status = { stage: { stage_id: 'verify', turn: 1 } };
   await start();
   const delivery = page.getByRole('region', { name: 'Delivery evidence' });
   const change = async () => {
      state.revision++;
      await page.getByRole('button', { name: 'Overview', exact: true }).click();
      await refresh(page);
      await openAcceptance(page);
   };
   const showDelivery = () => page.getByRole('button', { name: 'Delivery', exact: true }).click();
   await showDelivery();
   await delivery.getByText('Host checks 1/1 passed').waitFor();
   for (const reason of ['attempt_mismatch', 'input_snapshot_mismatch', 'missing_closed_inputs', 'missing_dispatch_binding', 'no_product', 'other_product']) {
      state.status.stage.turn = reason === 'attempt_mismatch' ? 2 : 1;
      row.reason = ['attempt_mismatch', 'no_product', 'other_product'].includes(reason) ? undefined : reason;
      row.evidence.product_id = check.product_id = reason === 'no_product' ? undefined : reason === 'other_product' ? old : product;
      state.batch.checks_failure = 'OLD_FAILURE';
      await change();
      assert.doesNotMatch(await page.locator('#product-acceptance').innerText(), /Host checks · Passed/);
      await showDelivery();
      await delivery.getByText(/Recorded checks outside the applicable criterion receipts/).waitFor();
      assert.doesNotMatch(await delivery.innerText(), /Host checks 1\/1 passed|Checks passed|OLD_FAILURE/);
      assert.equal(await delivery.locator('a[href*="event_id=87"]').count(), 0);
   }
   state.batch = { checks: [], checks_passed: true };
   await change();
   await showDelivery();
   await delivery.getByText(/Recorded run batch · Checks passed · Unverified/).waitFor();
   assert.doesNotMatch(await delivery.innerText(), /Host checks 1\/1 passed/);
   row.evidence.product_id = check.product_id = product;
   row.state = check.state = 'failed';
   state.batch = { checks: [check], checks_passed: false };
   await change();
   await page.locator('#product-acceptance').getByText('Host checks · Failed').waitFor();
   await showDelivery();
   await delivery.getByText(/Execute the documented examples · Failed/).waitFor();
   await delivery.getByText('Host checks 0/1 passed').waitFor();
});

test('missing reminder fields, scoped remote receipts and historical PR reports retain their separate meanings', options, async t => {
   const { page, state, start, calls } = await fixture(t, 'standalone');
   state.reminders = undefined;
   state.status = { worktree_state: 'archived' };
   state.reject = 'standalone_delivery';
   await start();
   const delivery = page.getByRole('region', { name: 'Delivery evidence' });
   const show = () => page.getByRole('button', { name: 'Delivery', exact: true }).click();
   const change = async () => {
      state.revision++;
      await page.getByRole('button', { name: 'Overview', exact: true }).click();
      await refresh(page);
      await show();
   };
   await show();
   await delivery.getByText('Target branch declaration unavailable.').waitFor();
   await delivery.getByText('Archived', { exact: true }).waitFor();
   await delivery.getByText('Task status', { exact: true }).waitFor();
   await delivery.getByText('No operation receipt recorded').waitFor();
   state.reject = undefined;
   await change();
   await delivery.getByText('Target branch declaration unavailable.').waitFor();
   const scope = { task_id: root, run_id: run, product_id: product, origin_sha256: '7'.repeat(64),
      target_ref: 'refs/heads/main', source_commit: head };
   const obs = { state: 'verified', remote_head: 'c'.repeat(40), observed_at: '2026-01-02T12:00:00Z' };
   state.remote = [{ ...scope, state: 'intent' }, { ...scope, run_id: 'older-run', origin_sha256: '8'.repeat(64), latest_observation: obs }];
   state.reports = [{ ...state.reports[0], state: 'merged', commit: 'f'.repeat(40) },
      { source: 'issue.delivery_recorded', ref: 'issue@1', url: 'https://vcs.invalid/issue/report' },
      { source: 'historical_settlement', ref: 'settled', url: 'https://vcs.invalid/settlement' }];
   await change();
   const targets = delivery.getByRole('listitem');
   await targets.filter({ hasText: scope.origin_sha256 }).getByText('refs/heads/main · Intent recorded, unobserved').waitFor();
   await targets.filter({ hasText: 'older-run' }).getByText(/Current run, product and remote binding unverified/).waitFor();
   assert.doesNotMatch(await delivery.innerText(), /Contained in target branch|No target branch declared/);
   await delivery.getByText('Merge record commit · ' + 'f'.repeat(40)).waitFor();
   await delivery.getByText(/PR reported. Head commit unverified/).waitFor();
   await delivery.getByText(/Last-known reports. Product binding and live remote state are unverified/).waitFor();
   for (const report of state.reports) await delivery.getByRole('link', { name: report.url }).waitFor();
   assert.deepEqual(calls.filter(c => c.path.endsWith('/delivery-facts')).map(c => [c.path, c.query]), Array(3).fill([api + 'tasks/' + root + '/delivery-facts', {}]));
});

function holdInput(state) {
   let started, finished, release;
   const reading = new Promise(r => { started = r; });
   const done = new Promise(r => { finished = r; });
   const delay = new Promise(r => { release = r; });
   state.holdInputs = { started, finished, delay };
   return { reading, done, release };
}

test('expanded parent member clears saved material when its binding or authorized page changes', options, async t => {
   const { page, state, start } = await fixture(t, 'parent');
   const setMaterial = (revision, path) => {
      state.stored = revision;
      state.inputs = [{ id: 'material-' + revision, revision, actor: 'research', origin: 'cli', materials: [{ path }] }];
   };
   setMaterial(8, 'notes/guide(v2).md');
   await start();
   const expand = page.getByRole('button', { name: 'Frozen instructions and input revisions' });
   await expand.click();
   const material = path => page.getByText('Saved material reference · ' + path, { exact: true });
   await material('notes/guide(v2).md').waitFor();
   const reload = async () => { state.revision++; await refresh(page); };
   await reload();
   await material('notes/guide(v2).md').waitFor();
   const pending = holdInput(state);
   await reload();
   await pending.reading;
   state.memberHidden = true;
   await reload();
   await expand.waitFor({ state: 'detached' });
   assert.equal(await material('notes/guide(v2).md').count(), 0);
   state.memberHidden = false;
   state.card = { node: 'node-b', run_id: 'run-b', generation: 3, product_id: 'product-b' };
   setMaterial(1, 'notes/current.md');
   const current = holdInput(state);
   await reload();
   await current.reading;
   await expand.waitFor();
   assert.equal(await material('notes/guide(v2).md').count(), 0);
   current.release();
   await material('notes/current.md').waitFor();
   pending.release();
   await pending.done;
   assert.equal(await material('notes/guide(v2).md').count(), 0);
   for (const [field, value] of [['node', 'node-c'], ['run_id', 'run-c'], ['generation', 4], ['product_id', 'product-c']]) {
      const previous = state.inputs[0].materials[0].path;
      const next = 'notes/' + field + '.md';
      const held = holdInput(state);
      state.card[field] = value;
      setMaterial(1, next);
      await reload();
      await material(previous).waitFor({ state: 'detached' });
      await held.reading;
      held.release();
      await material(next).waitFor();
   }
   const late = holdInput(state);
   await reload();
   await late.reading;
   state.holdInputs = undefined;
   state.denied = true;
   await reload();
   await material('notes/product_id.md').waitFor({ state: 'detached' });
   late.release();
   await late.done;
   await page.evaluate(() => new Promise(requestAnimationFrame));
   assert.equal(await material('notes/product_id.md').count(), 0);
});

test('an issue link or historical settlement alone identifies only the reported task-level destination', options, async t => {
   const { page, state, start, calls } = await fixture(t, 'standalone');
   const delivery = page.getByRole('region', { name: 'Delivery evidence' });
   for (const source of ['issue.delivery_recorded', 'historical_settlement']) {
      const report = { source, ref: 'stored-record', url: 'https://vcs.invalid/' + source };
      state.reports = [report];
      if (source === 'issue.delivery_recorded') await start();
      else {
         state.revision++;
         await page.getByRole('button', { name: 'Overview', exact: true }).click();
         await refresh(page);
      }
      await page.getByRole('button', { name: 'Delivery', exact: true }).click();
      await delivery.getByRole('link', { name: report.url }).waitFor();
      await delivery.getByText(/Product binding and live remote state are unverified/).waitFor();
      assert.doesNotMatch(await delivery.innerText(), /PR reported\.|Merge record commit|Contained in target branch/);
   }
   assert.deepEqual(calls.filter(c => c.path.endsWith('/delivery-facts')).map(c => [c.method, c.path, c.query]),
      Array(2).fill(['GET', api + 'tasks/' + root + '/delivery-facts', {}]));
});
