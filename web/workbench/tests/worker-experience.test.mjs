import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';

const playwright = process.env.ATO_BOARD_PLAYWRIGHT;
const release = new URL('../release/', import.meta.url);
const origin = 'https://ato.invalid';
const base = '/workbench/board/';
const secret = '/private/synthetic/worker-secret';
const run = 'run-' + 'a'.repeat(32);
const oldRun = 'run-' + 'b'.repeat(32);
const product = 'product-' + 'c'.repeat(64);
const now = Math.floor(Date.now() / 1000);
const observed = new Date(now * 1000).toISOString();
const expires = new Date((now + 900) * 1000).toISOString();
const options = { skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to use Chromium', timeout: 30_000 };

async function fixture(t, { viewport, flags, handler }) {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
   t.after(() => browser.close());
   const page = await browser.newPage({ locale: 'en-GB', viewport });
   page.setDefaultTimeout(5_000);
   const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', base + 'assets/');
   const meta = flags.map(flag => '<meta name="ato-board-' + flag + '" content="true">').join('');
   await page.route('**/*', async route => {
      const request = route.request();
      const url = new URL(request.url());
      if (url.origin !== origin) return route.abort();
      if (url.pathname.startsWith('/workbench/api/v1/')) {
         const wrap = (data) => route.fulfill({ json: { schema_version: 1, ok: true, data } });
         const fail = (status) => route.fulfill({ status, json: { schema_version: 1, ok: false, error: { message: secret } } });
         return handler(url, request, wrap, fail, route);
      }
      if (url.pathname.startsWith(base + 'assets/')) return route.fulfill({ path: fileURLToPath(new URL(url.pathname.slice(base.length), release)) });
      if (url.pathname.startsWith(base)) return route.fulfill({ contentType: 'text/html', body: html.replace('</head>', meta + '</head>') });
      return route.abort();
   });
   return page;
}

function board(cards, snapshot_sequence = 1) {
   return { groups: cards.map(root => ({ root, members: [], summary: {} })), filters: {}, assigned_count: 0, snapshot_sequence };
}

test('preflight compares successful drafts in one popover and makes no submission', options, async t => {
   const posts = [];
   const page = await fixture(t, {
      viewport: { width: 390, height: 760 }, flags: ['validate'],
      handler({ pathname }, request, wrap, fail) {
         if (pathname.endsWith('/execution-board')) return wrap(board([]));
         if (request.method() !== 'POST') return fail(404);
         const { spec } = request.postDataJSON();
         posts.push(pathname);
         if (spec.invalid) return fail(400);
         if (spec.denied) return fail(403);
         return wrap({ valid: true, role: 'parent', backend: 'local', repo: 'demo', max_parallel: 2,
            dependency_graph: { nodes: [
               { child_key: 'repro', depends_on: [], deliverables: ['sample'] },
               { child_key: 'fix', depends_on: ['repro'], deliverables: ['patch'], spec_sha256: spec.edition },
               { child_key: 'bench', depends_on: ['fix'], deliverables: [] },
            ], handoffs: [
               { provider_child_key: 'repro', consumer_child_key: 'bench', relation: 'ancestor', deliverable: 'sample', status: 'declared' },
               { provider_child_key: 'fix', consumer_child_key: 'bench', relation: 'direct', deliverable: 'bad', status: 'unassigned' },
            ] },
            evidence_plan: [
               { criterion_id: 'pages', description: 'page limit', kind: 'command', status: spec.edition === 1 ? 'unmapped' : 'child_mapped',
                  contributions: spec.edition === 1 ? [] : [{ child_key: 'bench', criterion_id: 'count' }] },
               { criterion_id: 'integrated', description: 'field names', kind: 'command', status: 'final_only', contributions: [] },
            ],
         });
      },
   });
   await page.goto(origin + base);
   const trigger = page.getByRole('button', { name: 'Dispatch preflight' });
   const spec = page.getByLabel('Task spec JSON');
   const submit = page.getByRole('button', { name: 'Validate and preview' });
   const preview = async values => {
      await spec.fill(JSON.stringify(values));
      await submit.click();
      await page.getByText('Spec passed validation', { exact: true }).waitFor();
   };
   await trigger.click();
   await preview({ edition: 1 });
   await page.getByText(/Input from an indirect ancestor/).waitFor();
   await page.getByText(/No matching output/).waitFor();
   await page.getByText(/No mapping/).waitFor();
   await page.getByText(/Execution environment evidence unavailable/).waitFor();
   await spec.fill('{"invalid":true}');
   await submit.click();
   await submit.locator('..').getByRole('status').waitFor();
   assert.equal(await spec.inputValue(), '{"invalid":true}');
   assert.equal(await page.getByText('Spec passed validation').count(), 0);
   await preview({ edition: 2 });
   await page.getByText('Members · Changed · fix').waitFor();
   await page.getByText('Parent acceptance criteria · Changed · pages').waitFor();
   await page.getByText(/Child evidence from bench \/ count/).waitFor();
   await page.getByText('Checked at final acceptance only').waitFor();
   assert.ok(await submit.locator('..').evaluate(el => el.scrollWidth <= el.clientWidth + 1));
   await spec.fill('{"denied":true}');
   await submit.click();
   await submit.locator('..').getByRole('status').waitFor();
   await preview({ edition: 3 });
   assert.equal(await page.getByText(/Changes since/).count(), 0);
   await page.keyboard.press('Escape');
   await trigger.click();
   await preview({ edition: 4 });
   assert.equal(await page.getByText(/Changes since/).count(), 0);
   assert.deepEqual(posts, Array(6).fill('/workbench/api/v1/validate'));
});

test('packaged dispatch forms show saved node evidence, using keyboard and a narrow viewport', options, async t => {
   let denied = false;
   const calls = [];
   const fact = (state, source, next_step) => ({ state, source, next_step, observed_at: observed, expires_at: expires, raw: secret });
   const worker = {
      provider: 'cursor', protocol: 'batch', declared: true, selection: 'selected', selection_reason: 'identity_and_protocol_match',
      selected_version: '2026.12.9-abcdef0', selected_version_source: 'layout', measured_version: '3.2.1', required_version: secret,
      preflight: fact('passed', 'worker_preflight', 'none'), cli_login: { state: 'unknown', next_step: 'verify_cli_login' },
      candidates: [
         { source: 'path', state: 'rejected', reason: 'identity_mismatch', path: secret },
         { source: 'cursor_versions', state: 'selected', reason: 'identity_and_protocol_match' },
         { source: secret, state: 'selected', reason: secret },
      ],
   };
   const node = { node_id: 'node-current', current: true, ready: true, heartbeat_at: now, worker_diagnostics: {
      workers: [worker], repositories: [
         { alias: 'fixture', access: fact('passed', 'local_repository', 'none') },
         { alias: 'other-repo', access: fact('failed', 'local_repository', 'check_repository') },
      ],
      worktree_storage: fact('failed', 'worktree_storage', 'check_storage'),
      run_receipts: [{ provider: 'cursor', protocol: 'batch', kind: 'cli_login', run_id: run, event_id: 19,
         fact: fact('failed', 'worker_failure_receipt', 'verify_cli_login'), account: secret }],
   } };
   const stale = { ...node, node_id: 'node-stale', current: false, ready: false };
   const legacy = { node_id: 'node-legacy', heartbeat_at: now };
   const page = await fixture(t, {
      viewport: { width: 390, height: 760 }, flags: ['cluster', 'submit', 'validate'],
      handler({ pathname }, request, wrap, fail) {
         calls.push([pathname, request.method()]);
         if (pathname.endsWith('/nodes')) return denied ? fail(403) : wrap({ nodes: [node, stale, legacy] });
         if (pathname.endsWith('/repositories')) return wrap({ repositories: [{ alias: 'fixture' }] });
         if (pathname.endsWith('/execution-board')) return wrap(board([]));
         return fail(404);
      },
   });
   await page.goto(origin + base);
   const preflight = page.getByRole('button', { name: 'Dispatch preflight' });
   await preflight.focus();
   await page.keyboard.press('Enter');
   const repo = page.getByLabel('Repository alias');
   const selected = page.getByLabel('Execution node (cluster)');
   await repo.fill('fixture');
   await selected.fill('node-current');
   const summary = page.locator('summary').filter({ hasText: 'Worker environment' });
   assert.ok(!calls.some(([path]) => path.endsWith('/nodes')));
   await summary.focus();
   await page.keyboard.press('Space');
   await summary.filter({ hasText: /Node ready at observation/ }).waitFor();
   const env = page.locator('details').filter({ has: summary }).first();
   await env.getByText(/Saved node heartbeat/).waitFor();
   assert.match(await env.getByText('Repository disk access', { exact: true }).locator('..').innerText(), /Passed/);
   assert.match(await env.getByText('Worktree disk access', { exact: true }).locator('..').innerText(), /Failed/);
   const protocol = env.locator('summary').filter({ hasText: 'Cursor batch' });
   await protocol.focus();
   await page.keyboard.press('Enter');
   await env.getByText('Measured CLI version', { exact: true }).waitFor();
   await env.getByText('3.2.1', { exact: true }).waitFor();
   await env.getByText(/PATH · Rejected · Provider identity mismatch/).waitFor();
   assert.match(await protocol.locator('..').getByText('CLI authentication', { exact: true }).locator('..').innerText(), /Unknown/);
   await env.getByText('Recent run diagnostics', { exact: true }).click();
   await env.getByText(/Failed · Recorded Worker failure/).waitFor();
   assert.ok(!(await env.textContent()).includes(secret));
   await repo.fill('other-repo');
   await env.getByText('Check repository access on the execution host.').waitFor();

   await selected.fill('node-stale');
   await env.getByText(/Node snapshot stale/).waitFor();
   assert.match(await env.getByText('Repository disk access', { exact: true }).locator('..').innerText(), /Expired evidence/);
   await selected.fill('node-legacy');
   await env.getByText('Worker diagnostics unavailable for this node.').waitFor();
   assert.equal(await env.getByText('3.2.1', { exact: true }).count(), 0);
   denied = true;
   await selected.fill('node-current');
   await env.getByText('Evidence inaccessible.').waitFor();
   assert.ok(!(await env.textContent()).includes(secret));

   await page.keyboard.press('Escape');
   await page.getByRole('button', { name: 'Create task', exact: true }).click();
   denied = false;
   const create = page.getByRole('dialog', { name: 'Create task' });
   assert.equal(await create.getByRole('button', { name: 'Add local repository' }).count(), 0);
   await create.getByLabel('Execution node (cluster)').fill('node-current');
   await create.locator('summary').filter({ hasText: 'Worker environment' }).click();
   await create.getByText(/Node ready at observation/).waitFor();
   const bounds = await create.boundingBox();
   assert.ok(bounds.x >= 0 && bounds.x + bounds.width <= 391);
   assert.ok(calls.some(([path]) => path.endsWith('/nodes')));
   assert.ok(calls.every(([, method]) => method === 'GET'));
});

const task = 'task-' + '1'.repeat(32);
const otherTask = 'task-' + '2'.repeat(32);
const cards = [
   { root_task_id: task, task_id: task, title: 'Input evidence task', run_id: run, kind: 'standalone',
      display_phase: 'running', allowed_actions: ['input_add'] },
   { root_task_id: otherTask, task_id: otherTask, title: 'Legacy worker task', run_id: oldRun, kind: 'standalone',
      display_phase: 'running' },
];
const native = { attempt: 2, dispatch_id: 10, sequence: 3, transport: 'app_server', phase: 'waiting', tool: 'native_agent',
   stream: '1'.repeat(32), call: '2'.repeat(32), native_children: ['3'.repeat(32), secret], prompt: secret, native_thread: secret };
const waiting = { event_id: 13, at: observed, fact: native };

test('packaged task Worker activity and input receipts follow the authorized task, run, refresh and cursors', options, async t => {
   let state = 'delivery_unknown';
   let revision = 3;
   let disconnected = false;
   let denied = false;
   let sequence = 1;
   const cursors = [];
   const receiptCursors = [];
   const writes = [];
   const page = await fixture(t, {
      viewport: { width: 390, height: 760 }, flags: ['actions'],
      handler({ pathname, searchParams }, request, wrap, fail, route) {
         if (pathname.endsWith('/execution-board')) return wrap(board(cards, sequence));
         const id = cards.find(({ task_id }) => pathname.includes('/tasks/' + task_id))?.task_id;
         const selectedRun = searchParams.get('run_id');
         const traceEvent = (event, fact) => ({
            id: event, kind: 'worker_protocol_activity', run_id: selectedRun, created_at: now, worker_activity: fact,
            evidence_ref: { task_id: id, run_id: selectedRun, source_instance: 'fixture-source', event_id: event },
         });
         if (pathname.endsWith('/trace')) {
            const cursor = searchParams.get('page_cursor');
            cursors.push([id, selectedRun, cursor]);
            const timeline = { task_id: id, run_id: selectedRun, trace_version: 1, source: 'fixture-node', source_instance: 'fixture-source' };
            if (id !== task || selectedRun !== run) return wrap({ ...timeline, events: [] });
            if (cursor && disconnected) return wrap({ ...timeline, source_instance: '', events: [],
               gap: { reason: 'source_unavailable', last_observed_at: now } });
            return wrap({ ...timeline, events: cursor ? [traceEvent(20, { ...native, phase: 'completed', tool: 'mcp' })]
               : [traceEvent(13, native)], checkpoint_cursor: 'trace-checkpoint' });
         }
         if (pathname.endsWith('/activity/stream')) return route.fulfill({ contentType: 'text/event-stream', body: '' });
         if (pathname.endsWith('/activity')) return wrap({ events: [], summary: { run_id: id === task ? run : oldRun, status: 'stopped', review_trend: [] } });
         if (pathname.endsWith('/evidence')) return wrap({ task_id: id });
         if (pathname.endsWith('/surface')) {
            receiptCursors.push([id, searchParams.get('cursor')]);
            assert.equal(searchParams.get('details'), 'true');
            if (id === otherTask) return wrap({ task: { task_id: id } });
            if (denied) return fail(403);
            const receipt = (stage, event_id, input, extra = {}) => ({
               stage, event_id, revision: input, run_id: run, attempt: 2, at: observed, ...extra,
            });
            const rows = searchParams.has('cursor') ? [
               receipt('covered', 29, 2, { product_id: product, attempt: null }),
               receipt('covered', 30, 3, { product_id: secret }),
               receipt('native_rejected', 31, 3, { rejection: 'turn_not_steerable' }),
            ] : [
               receipt('offered', 22, 3, { prompt: secret }),
               receipt('acknowledged', 23, 2, { recipient: secret }),
               receipt('acknowledged', 24, 3, { run_id: oldRun, attempt: 1 }),
               receipt(secret, 25, 3, { product_id: secret }),
            ];
            return wrap({ task: { task_id: id, run_id: run, inputs: { stored_revision: revision,
               coverage: { revision: 2, run_id: run, product_id: product, recorded_at: observed } } },
               details: { input_receipts: rows, ...(!searchParams.has('cursor') && { next_cursor: 25 }) } });
         }
         if (pathname.endsWith('/inputs')) {
            if (request.method() === 'POST') {
               writes.push(request.postDataJSON());
               revision = 4;
               return wrap({ TaskID: id, ID: 'input-fixture', Revision: revision });
            }
            return wrap({ task_id: id, stored_revision: id === task ? revision : 1, inputs: [] });
         }
         if (pathname === '/workbench/api/v1/tasks/' + id) {
            return wrap(id === task ? { task_id: id, role: 'standalone', status: 'running', run_id: run, run_history: [{ run_id: oldRun }],
               watchdog: { observation: { sampled_at: now, worker_activity: {
                  run_id: run, state: 'waiting_tool', basis: 'provider_item', coverage: 'open', pending_tools: 1,
                  waiting_for: 'provider_tool', next_step: 'inspect_trace', attempt: 2, recent: waiting, waiting,
               } } },
               input: { stored_revision: revision, selected_revision: 2, native_offered_revision: 3,
                  native_ack_revision: 2, covered_revision: 2, native_delivery_state: state,
                  delivery_mode: state ? 'native' : 'batch_next_run', pending: true },
            } : { task_id: id, role: 'standalone', status: 'running', run_id: oldRun });
         }
         return fail(404);
      },
   });

   await page.goto(origin + base + 'tasks/' + task);
   const worker = page.locator('summary').filter({ hasText: 'Worker activity evidence' });
   await worker.getByText(/Waiting for a provider tool · Native sub-agent/).waitFor();
   await worker.focus();
   await page.keyboard.press('Enter');
   await page.getByText('Next step · Inspect the run Trace.').waitFor();
   await page.getByText(/Associated native sub-agents 33333333/).first().waitFor();
   const trace = page.getByRole('region', { name: 'Run evidence' });
   await trace.getByText(/worker_protocol_activity · Trace #13/).waitFor();
   disconnected = true;
   await trace.getByRole('button', { name: 'Refresh Trace' }).click();
   await trace.getByText(/Observation gap source_unavailable/).waitFor();
   disconnected = false;
   await trace.getByRole('button', { name: 'Refresh Trace' }).click();
   await trace.getByText(/MCP tool · Completed/).waitFor();
   assert.deepEqual(cursors.slice(0, 3).map((row) => row[2]), [null, 'trace-checkpoint', 'trace-checkpoint']);

   await page.getByText('Revision 3 · Native delivery outcome unknown', { exact: true }).waitFor();
   const receiptSummary = page.locator('summary').filter({ hasText: 'Input receipt history' });
   await receiptSummary.focus();
   await page.keyboard.press('Enter');
   const history = page.locator('details').filter({ has: receiptSummary }).first();
   await history.getByText('Revision 2 · Provider acknowledged', { exact: true }).waitFor();
   await history.getByText('Revision 3 · Native delivery offered', { exact: true }).waitFor();
   assert.equal(await history.getByText('Revision 3 · Provider acknowledged', { exact: true }).count(), 0);
   await history.getByRole('button', { name: 'Next page' }).click();
   await history.getByText('Revision 2 · Product coverage recorded', { exact: true }).waitFor();
   await history.getByText('Revision 3 · Native delivery rejected · Turn did not accept live input', { exact: true }).waitFor();
   assert.deepEqual(receiptCursors.slice(0, 2), [[task, null], [task, '25']]);
   assert.ok(!(await page.locator('body').textContent()).includes(secret));

   await page.getByRole('textbox', { name: 'Additional task input' }).fill('Synthetic update');
   await page.getByRole('button', { name: 'Append input' }).click();
   await page.getByText('Stored input revision 4', { exact: true }).waitFor();
   assert.deepEqual(writes, [{ text: 'Synthetic update' }]);
   assert.equal(await history.getByText(/Revision 4 · (Provider acknowledged|Product coverage recorded)/).count(), 0);

   denied = true;
   state = '';
   sequence++;
   await page.getByRole('button', { name: 'Refresh task status' }).click();
   await history.getByText('Evidence inaccessible.').waitFor();
   await page.getByText('Revisions 3–4 pending later run selection').waitFor();
   assert.equal(await history.getByText(/Retained product/).count(), 0);

   denied = false;
   await trace.getByRole('link', { name: oldRun, exact: true }).click();
   await worker.getByText(/Unknown/).waitFor();
   assert.equal(await page.getByText('Revisions 3–4 pending later run selection').count(), 0);
   await receiptSummary.click();
   await history.getByText('Revision 3 · Provider acknowledged', { exact: true }).waitFor();
   assert.equal(await history.getByText('Revision 2 · Provider acknowledged', { exact: true }).count(), 0);

   await page.getByRole('link', { name: /^Back to/ }).click();
   await page.getByRole('button', { name: /Legacy worker task/ }).click();
   await page.getByRole('dialog').getByRole('link', { name: 'Legacy worker task' }).click();
   await page.getByRole('heading', { name: 'Legacy worker task', exact: true }).waitFor();
   await receiptSummary.click();
   await history.getByText('Input receipt history unavailable.').waitFor();
   assert.equal(await page.getByText(/Associated native sub-agents/).count(), 0);
   assert.equal(await history.getByText(/Provider acknowledged/).count(), 0);
   await page.getByRole('combobox', { name: 'Interface language' }).selectOption('zh-CN');
   await page.locator('summary').filter({ hasText: '执行器活动证据 · 未知' }).click();
   await page.getByText('协议证据不可用。').waitFor();
   await page.getByText('输入回执记录不可用。').waitFor();
});

test('Worker context loads on expansion, shows dispatch evidence and stays bound to the current run', options, async t => {
   const item = { kind: 'input_snapshot', required: true, included: true, bytes: 512, prompt: secret };
   const first = { attempt: 1, dispatch_event_id: 10, dispatch_state: 'applied', dispatch_reason: null,
      selected_input_revision: 0, known_bytes: 640,
      groups: { contract_and_inputs: [item], current_stage: [],
         historical_handoff: [{ kind: 'handoff_delta', required: false, included: true, bytes: 128 }] } };
   const second = { attempt: 2, dispatch_event_id: 20, dispatch_state: 'rejected', dispatch_reason: 'AUTH_BLOCKED',
      selected_input_revision: 3, known_bytes: 768,
      missing_bytes_items: ['controller_profile'],
      groups: {
         contract_and_inputs: [item, { kind: 'controller_profile', required: true, included: true }],
         current_stage: [{ ...item, kind: 'host_check_receipt', bytes: 256 },
            { kind: 'review_feedback', required: false, included: false, reason: 'context_budget_exceeded' }],
         historical_handoff: [{ kind: 'handoff_delta', required: false, included: false, reason: 'context_budget_exceeded' }],
      },
      diff: { compared_to_attempt: 1, added: ['host_check_receipt'], removed: ['handoff_delta'],
         changed: [{ kind: 'input_snapshot', change: 'replaced' }, { kind: 'handoff_delta', change: 'omitted' }] },
   };
   const context = { task_id: task, run_id: run, attempts: [first, second], limit_bytes: 131072 };
   const parentTask = 'task-' + '3'.repeat(32);
   const parentCard = { ...cards[1], root_task_id: parentTask, task_id: parentTask, kind: 'parent' };
   const childCard = { ...cards[0], root_task_id: parentTask, kind: 'child' };
   const emptyGroups = { contract_and_inputs: [], current_stage: [], historical_handoff: [] };
   const open = { attempt: 3, dispatch_event_id: 30, dispatch_state: 'open', selected_input_revision: 3, known_bytes: 0, groups: emptyGroups };
   const notIssued = { attempt: 4, dispatch_event_id: 40, dispatch_state: 'not_issued', dispatch_reason: 'PROVIDER_PROBE_FAILED',
      selected_input_revision: 3, known_bytes: 0, groups: emptyGroups };
   const unknown = { attempt: 5, dispatch_event_id: 50, dispatch_state: secret, dispatch_reason: secret,
      selected_input_revision: 3, known_bytes: 0, groups: emptyGroups };
   const legacy = { attempt: 6, dispatch_event_id: 60, selected_input_revision: 2, known_bytes: 0, groups: emptyGroups };
   let response = context;
   const reads = [];
   const rawTraces = [];
   const page = await fixture(t, {
      viewport: { width: 390, height: 760 }, flags: [],
      handler({ pathname, searchParams }, request, wrap, fail, route) {
         if (pathname.endsWith('/execution-board')) {
            if (searchParams.get('root_task_id') === parentTask) return wrap({
               groups: [{ root: parentCard, members: [childCard], summary: {} }], filters: {}, assigned_count: 0, snapshot_sequence: 1,
            });
            return wrap(board([cards[0]]));
         }
         if (pathname.endsWith('/tasks/' + parentTask)) {
            if (searchParams.get('overview') === 'true') return wrap({ task_id: parentTask, children: [] });
            return wrap({ task_id: task, parent_task_id: parentTask, role: 'child', run_id: run, status: 'running' });
         }
         if (pathname.endsWith('/tasks/' + task)) return wrap({ task_id: task, role: 'standalone', run_id: run,
            status: 'running', run_history: [{ run_id: oldRun }] });
         if (pathname.endsWith('/trace')) {
            const event = searchParams.get('event_id');
            if (event) {
               rawTraces.push(Object.fromEntries(searchParams));
               return wrap({ task_id: task, run_id: run, trace_version: 1, events: [], event: {
                  id: Number(event), kind: 'worker_dispatch_open', run_id: run, created_at: now,
                  evidence_ref: { task_id: task, run_id: run, source_instance: 'fixture-source', event_id: Number(event) },
               } });
            }
            return wrap({ task_id: task, run_id: searchParams.get('run_id'), trace_version: 1, events: [] });
         }
         if (pathname.endsWith('/inputs')) return wrap({ task_id: task, stored_revision: 3, inputs: [] });
         if (pathname.endsWith('/activity')) return wrap({ events: [], summary: { run_id: run, status: 'stopped', review_trend: [] } });
         if (pathname.endsWith('/activity/stream')) return route.fulfill({ contentType: 'text/event-stream', body: '' });
         if (pathname.endsWith('/evidence') && searchParams.get('section') === 'context') {
            reads.push(request.method());
            return typeof response === 'number' ? fail(response) : wrap(response);
         }
         return wrap({ task_id: task });
      },
   });
   await page.goto(origin + base + 'tasks/' + task);
   const summary = page.locator('summary').filter({ hasText: 'Worker context' });
   const panel = summary.locator('..');
   await summary.focus();
   assert.deepEqual(reads, []);
   await page.keyboard.press('Enter');
   await panel.getByText(/Input revision 3 · Dispatch Trace #20/).waitFor();
   await panel.getByText('Dispatch state · Dispatch rejected', { exact: true }).waitFor();
   await panel.getByText('Dispatch reason · Provider authentication required', { exact: true }).waitFor();
   const traceHref = await panel.getByRole('link', { name: 'Dispatch Trace #20', exact: true }).getAttribute('href');
   const traceURL = new URL(traceHref, origin);
   assert.equal(traceURL.pathname, '/workbench/api/v1/tasks/' + task + '/trace');
   assert.deepEqual(Object.fromEntries(traceURL.searchParams), { trace_version: '1', run_id: run, event_id: '20' });
   assert.deepEqual(reads, ['GET']);
   const text = await panel.innerText();
   assert.match(text, /Known material size 768 B · Context limit 131,072 B/);
   assert.match(text, /Size unknown for Controller profile/);
   assert.match(text, /Omitted · Context limit exceeded/);
   assert.match(text, /Added Host check receipt/);
   assert.match(text, /Retained review findings/);
   assert.match(text, /Replaced Input snapshot/);
   assert.match(text, /Removed Handoff changes/);
   assert.ok(!text.includes(secret));
   assert.ok(await panel.evaluate(el => el.scrollWidth <= el.clientWidth));
   await panel.getByRole('button', { name: 'Attempt 1' }).click();
   await panel.getByText(/Input revision 0 · Dispatch Trace #10/).waitFor();
   await panel.getByText('Dispatch state · Dispatched', { exact: true }).waitFor();
   assert.equal(await panel.getByText(/Dispatch reason ·/).count(), 0);
   assert.doesNotMatch(await panel.innerText(), /Changes since/);

   const refresh = () => page.getByRole('button', { name: 'Refresh task status' }).click();
   response = { ...context, run_id: oldRun };
   await refresh();
   await panel.getByText('The run binding changed. Refresh to view evidence.').waitFor();
   assert.doesNotMatch(await panel.innerText(), /Dispatch Trace #10/);
   response = { ...context, attempts: null,
      rejections: [{ attempt: 1, event_id: 31, code: 'WORKER_CONTEXT_TOO_LARGE', bytes: 140000, limit_bytes: 131072 }] };
   await refresh();
   await panel.getByText(/WORKER_CONTEXT_TOO_LARGE · Trace #31/).waitFor();
   assert.doesNotMatch(await panel.innerText(), /Dispatch Trace #10/);
   response = 403;
   await refresh();
   await panel.getByText('Evidence inaccessible.').waitFor();
   assert.doesNotMatch(await panel.innerText(), /WORKER_CONTEXT_TOO_LARGE/);
   assert.ok(!(await panel.innerText()).includes(secret));
   response = 404;
   await refresh();
   await panel.getByText('Evidence is currently unavailable').waitFor();
   response = { ...context, attempts: [] };
   await refresh();
   await panel.getByText('No context records for this run.').waitFor();
   response = context;
   await refresh();
   await panel.getByText(/Input revision 0 · Dispatch Trace #10/).waitFor();
   await panel.getByRole('button', { name: 'Attempt 2' }).click();
   await panel.getByText(/Changes since attempt 1/).waitFor();

   response = { ...context, attempts: [open, notIssued, unknown, legacy] };
   await refresh();
   await panel.getByText(/Input revision 2 · Dispatch Trace #60/).waitFor();
   await panel.getByText('Evidence is currently unavailable', { exact: true }).waitFor();
   assert.equal(await panel.getByText(/Dispatch state ·/).count(), 0);
   assert.equal(await panel.getByText(/Dispatch reason ·/).count(), 0);
   await panel.getByRole('button', { name: 'Attempt 3' }).click();
   await panel.getByText('Dispatch state · Awaiting dispatch receipt', { exact: true }).waitFor();
   await panel.getByRole('link', { name: 'Dispatch Trace #30', exact: true }).waitFor();
   await panel.getByText('Evidence is currently unavailable', { exact: true }).waitFor();
   assert.equal(await panel.getByText(/Dispatch reason ·/).count(), 0);
   await panel.getByRole('button', { name: 'Attempt 4' }).click();
   await panel.getByText('Dispatch state · Not issued', { exact: true }).waitFor();
   await panel.getByText('Dispatch reason · Probe failed', { exact: true }).waitFor();
   await panel.getByRole('button', { name: 'Attempt 5' }).click();
   await panel.getByText('Dispatch state · Unknown', { exact: true }).waitFor();
   await panel.getByText('Dispatch reason · Unknown', { exact: true }).waitFor();
   assert.ok(!(await panel.innerText()).includes(secret));

   response = context;
   await refresh();
   await panel.getByText('Dispatch state · Dispatch rejected', { exact: true }).waitFor();
   await page.getByRole('combobox', { name: 'Interface language' }).selectOption('zh-CN');
   await page.getByText('相比第 1 轮的变化').waitFor();
   await page.getByText('派发状态 · 派发被拒绝', { exact: true }).waitFor();
   await page.getByText('派发原因 · 厂商需要认证', { exact: true }).waitFor();
   const count = reads.length;
   await page.getByRole('link', { name: oldRun, exact: true }).click();
   await page.getByRole('link', { name: oldRun, exact: true }).and(page.locator('[aria-current="page"]')).waitFor();
   assert.equal(await page.locator('summary').filter({ hasText: 'Worker 上下文' }).count(), 0);
   assert.equal(reads.length, count);

   await page.goto(origin + base + 'tasks/' + parentTask + '/' + task);
   const currentSummary = page.locator('summary').filter({ hasText: 'Worker 上下文' });
   await currentSummary.click();
   const childTrace = currentSummary.locator('..').getByRole('link', { name: '派发事件 Trace #20', exact: true });
   const childTraceURL = new URL(await childTrace.getAttribute('href'), origin);
   assert.equal(childTraceURL.pathname, '/workbench/api/v1/tasks/' + parentTask + '/trace');
   assert.deepEqual(Object.fromEntries(childTraceURL.searchParams), {
      trace_version: '1', run_id: run, event_id: '20', child_task_id: task,
   });
   await childTrace.click();
   await page.getByText(/worker_dispatch_open/).waitFor();
   assert.deepEqual(rawTraces, [{ trace_version: '1', run_id: run, event_id: '20', child_task_id: task }]);
   assert.equal(await page.getByText(/worker_finished/).count(), 0);
});

test('local repository setup keeps drafts and selects only an allowed alias', options, async t => {
   let aliases = [];
   let denied = false;
   const calls = [];
   const page = await fixture(t, {
      viewport: { width: 390, height: 760 }, flags: ['submit'],
      handler({ pathname, search }, request, wrap, fail) {
         calls.push([pathname + search, request.method()]);
         if (pathname.endsWith('/execution-board')) return wrap(board([]));
         if (pathname.endsWith('/repositories')) return denied ? fail(403)
            : wrap({ repositories: aliases.map(alias => ({ alias, root: secret })) });
         return fail(404);
      },
   });
   await page.goto(origin + base);
   await page.getByRole('button', { name: 'Create task' }).click();
   const draft = page.getByRole('dialog', { name: 'Create task' });
   const picker = draft.locator('select[name=repo]');
   const submit = draft.locator('button[type=submit]');
   const setup = page.getByRole('dialog', { name: 'Add local repository' });
   const open = draft.getByRole('button', { name: 'Add local repository' });
   const alias = setup.getByRole('textbox');
   const refresh = setup.getByRole('button', { name: 'Refresh and select' });
   await draft.getByText(/No registered repositories/).waitFor();
   assert.equal(await submit.isDisabled(), true);
   const fields = { base: 'release', objective: 'Draft task', authorization: 'Only docs', acceptance: 'Readme updated' };
   await draft.getByRole('spinbutton').fill('4');
   for (const [name, value] of Object.entries(fields)) await draft.locator('[name=' + name + ']').fill(value);
   await open.click();
   await alias.fill('bad;echo unsafe');
   assert.equal(await refresh.isDisabled(), true);
   assert.equal(await setup.locator('code').count(), 0);
   await alias.fill('repo_2');
   assert.equal(await setup.locator('code').innerText(), 'ato repository add --config "$ATO_CONFIG" --alias repo_2 --repo . --confirm');
   await alias.press('Enter');
   await refresh.click();
   await setup.getByText(/Alias unavailable/).waitFor();
   denied = true;
   await refresh.click();
   await setup.getByText(/Sign in or check/).waitFor();
   assert.ok(!(await setup.innerText()).includes(secret));
   denied = false;
   aliases = ['first', 'repo_2'];
   await refresh.click();
   await open.waitFor();
   assert.equal(await picker.inputValue(), 'repo_2');
   assert.equal(await submit.isDisabled(), false);
   await open.click();
   await alias.fill('first');
   await setup.getByText(/already available/).waitFor();
   assert.equal(await setup.locator('code').count(), 0);
   await alias.fill('third');
   await page.keyboard.press('Escape');
   await open.waitFor();
   assert.equal(await picker.inputValue(), 'repo_2');
   for (const [name, value] of Object.entries(fields)) assert.equal(await draft.locator('[name=' + name + ']').inputValue(), value);
   assert.equal(await draft.getByRole('spinbutton').inputValue(), '4');
   assert.ok(calls.every(([path, method]) => method === 'GET' && !path.includes('repo_2')));
   assert.ok(!(await draft.innerText()).includes(secret));
});
