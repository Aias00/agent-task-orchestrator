import { readFile } from 'node:fs/promises';
import { fileURLToPath, pathToFileURL } from 'node:url';

const playwright = process.env.ATO_BOARD_PLAYWRIGHT;
const options = { skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to use Chromium', timeout: 40_000 };
const origin = 'https://ato.invalid';
const base = '/workbench/board/';
const api = '/workbench/api/v1/';
const release = new URL('../release/', import.meta.url);
const parent = 'task-' + '1'.repeat(32);
const task = 'task-' + '2'.repeat(32);
const run = 'run-' + '3'.repeat(32);
const product = 'product-' + '4'.repeat(64);
const replacement = 'product-' + '5'.repeat(64);
const source = '6'.repeat(64);
const taskPath = 'tasks/' + parent;
const occurrence = { version: 1, kind: 'answer', task_id: task, generation: 2, run_id: run,
   question_id: 'budget', occurrence_id: 'occurrence-' + '7'.repeat(64) };
const answerPath = taskPath + '/questions/budget/answer';
const decisionPath = taskPath + '/decisions/' + occurrence.occurrence_id;
const time = Math.floor(Date.now() / 1000);
const decision = { version: 1, receipt_id: 'original-answer', state: 'recorded', occurrence, recorded_at: time };
const selection = origin + base + taskPath + '/' + task;
const eventRef = event => ({ task_id: task, run_id: run, source_instance: source, event_id: event });
const attempt = (id, number, state) => ({ attempt: number, dispatch_event_id: id, dispatch_state: state, selected_input_revision: 1,
   known_bytes: 0, groups: { contract_and_inputs: [], current_stage: [], historical_handoff: [] } });
const originalContext = { task_id: task, run_id: run, generation: 2, attempts: [attempt(8, 1, 'applied'), attempt(42, 2, 'open')], limit_bytes: 65536 };

async function fixture(t, ask = false) {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', base + 'assets/');
   const calls = [], errors = [];
   const state = { ask, product, snapshot: 1, context: originalContext, denyContext: false, reason: ask ? undefined : 'EXECUTION_UNKNOWN',
      occurrence, resumeAllowed: true, control: true, traceGeneration: 2, scope: true, live: true, recorded: false };
   const open = async (device, { write = true, resume = true } = {}) => {
      const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
      t.after(() => browser.close());
      const page = await browser.newPage({ locale: 'en-GB', viewport: { width: 390, height: 780 } });
      if (state.init) await page.addInitScript(state.init);
      page.setDefaultTimeout(6000);
      page.on('pageerror', error => errors.push(String(error)));
      await page.route('**/*', async route => {
         const req = route.request();
         const url = new URL(req.url());
         if (url.origin !== origin) { errors.push('Unexpected origin'); return route.abort(); }
         if (url.pathname.startsWith(base + 'assets/')) return route.fulfill({ path: fileURLToPath(new URL(url.pathname.slice(base.length), release)) });
         if (url.pathname.startsWith(base)) return route.fulfill({ contentType: 'text/html', body: html.replace('</head>',
            '<meta name="ato-board-cluster" content="' + !state.embedded + '"><meta name="ato-board-actions" content="' + write + '"></head>') });
         if (!url.pathname.startsWith(api)) return route.abort();
         const path = url.pathname.slice(api.length);
         const query = Object.fromEntries(url.searchParams);
         const method = req.method();
         const body = req.postDataJSON();
         const key = req.headers()['idempotency-key'];
         const call = { device, path, query, method, body, key };
         calls.push(call);
         const ok = data => {
            if (path === taskPath && query.child_task_id === task) call.memberStatus = data;
            return route.fulfill({ json: { schema_version: 1, ok: true, data } });
         };
         const fail = (status, code) => route.fulfill({ status, json: { ok: false, error: { code } } });
         if (method !== 'GET') {
            if (path === taskPath + '/resume' && method === 'POST' && state.resume) return state.resume({ ok });
            if (path !== answerPath || method !== 'POST' || !state.answer) return fail(405, 'UNEXPECTED_WRITE');
            return state.answer({ device, ok, fail, key, body });
         }
         if (state.preview && query.section === 'merge_preview') return state.preview({ path, query, ok, fail });
         if (state.read && query.section === 'stall_diagnosis') return state.read({ path, query, ok, fail });
         const allowed = write && state.scope;
         if (path === 'execution-board' && query.root_task_id && state.boardError) return fail(state.boardError, 'UNAVAILABLE');
         if (state.launchOnly && path === 'execution-board') return ok({ groups: [{
            root: { task_id: parent, root_task_id: parent, title: 'Remote launch', kind: 'standalone', node: 'test-node', run_id: state.launchRun,
               display_phase: 'unknown', allowed_actions: ['inspect'] }, members: [], summary: {},
         }], snapshot_sequence: 1, filters: {}, assigned_count: 0 });
         if (state.launchOnly && path === taskPath) return ok({
            task_id: parent, role: 'standalone', status: 'dispatch_unknown', execution_node_id: 'test-node', run_id: state.launchRun,
            commands: [
               { ID: 'launch-18', TaskID: parent, Sequence: 18, Kind: 'submit', State: 'dispatch_unknown', CreatedAt: new Date(time * 1000).toISOString() },
               { ID: 'foreign-launch', TaskID: task, Sequence: 19, Kind: 'submit', State: 'acknowledged' },
            ],
         });
         if (state.launchOnly && path.startsWith(taskPath + '/')) {
            if (path.endsWith('/trace')) return ok({ trace_version: 1, task_id: parent, run_id: query.run_id, events: [] });
            if (path.endsWith('/activity/stream')) return route.fulfill({ contentType: 'text/event-stream', body: '' });
            return ok({ task_id: parent, inputs: [], stored_revision: 0 });
         }
         if (path === 'board/capabilities') return ok({ can_control: allowed && state.control, can_answer: allowed, can_act: allowed, can_submit: false });
         if (path === 'execution-board') return ok({ snapshot_sequence: state.snapshot, filters: {}, assigned_count: Number(state.ask),
            groups: [{ root: { task_id: parent, root_task_id: parent, title: 'Remote graph', kind: 'parent', display_phase: state.graphPhase ?? 'running' }, members: [{
               task_id: task, root_task_id: parent, kind: 'child', title: 'Remote member', node: 'test-node',
               raw_status: 'blocked', display_phase: 'blocked', run_id: run, generation: 2, product_id: state.product,
               reason: state.reason, assigned_to_me: state.ask, can_resume_after_answer: allowed && resume && state.resumeAllowed && state.ask,
               allowed_actions: state.ask ? ['answer', 'input_add'] : state.resumeAllowed ? ['resume', 'input_add'] : ['input_add'],
               questions: state.ask ? [{ question_id: 'budget', occurrence_id: state.occurrence.occurrence_id }] : [],
            }, ...(state.siblings ?? [])], summary: {} }] });
         if (path === 'nodes') {
            if (state.inventoryDenied) return fail(403, 'FORBIDDEN');
            const past = new Date((time - 3600) * 1000).toISOString();
            const fact = source => ({ source, state: 'passed', observed_at: past, expires_at: new Date((time + 500) * 1000).toISOString() });
            return ok({ nodes: [{ node_id: 'test-node', current: Boolean(state.embedded), ready: true, heartbeat_at: time - 3600, worker_diagnostics: {
               repositories: [{ alias: 'fixture', access: fact('local_repository') }], worktree_storage: fact('worktree_storage'),
               run_receipts: [task, parent].map((task_id, index) => ({ task_id, run_id: run, provider: 'codex', protocol: 'app_server',
                  kind: 'cli_login', event_id: 123 + index, fact: fact('worker_failure_receipt') })),
               workers: [{ provider: 'codex', protocol: 'app_server', selection: 'selected', measured_version: '1.2.3', cli_login: fact('worker_preflight') }],
            } }] });
         }
         if (path === taskPath && query.overview) return ok({ task_id: parent, children: [] });
         if (path === taskPath && !query.child_task_id) return ok({ task_id: parent, role: 'parent', status: state.graphPhase ?? 'running' });
         const sibling = state.siblings?.find(m => m.task_id === query.child_task_id);
         if (sibling && path === taskPath) return ok({ ...sibling, parent_task_id: parent, role: 'child', status: sibling.raw_status });
         if (sibling && query.section === 'context') return ok({ ...originalContext, task_id: sibling.task_id });
         if (sibling && path === taskPath + '/trace') return fail(404, 'NOT_FOUND');
         if (sibling && path === taskPath + '/inputs') return ok({ task_id: sibling.task_id, stored_revision: 0, inputs: [] });
         if (sibling && path.endsWith('/activity/stream')) return route.fulfill({ contentType: 'text/event-stream', body: '' });
         if (sibling && path.endsWith('/activity')) return ok({ task_id: sibling.task_id, events: [], summary: { run_id: run, status: 'stopped', review_trend: [] } });
         if (sibling && path.startsWith(taskPath + '/')) return ok({ task_id: sibling.task_id });
         if (!path.startsWith(taskPath) || query.child_task_id !== task) return fail(404, 'NOT_FOUND');
         const question = { task_id: task, request_id: 'budget', question: 'Grant more review rounds?', kind: 'review_budget', occurrence: state.occurrence };
         if (path === taskPath && state.holdStatus) await state.holdStatus(device);
         if (path === taskPath && state.hidden) return fail(404, 'NOT_FOUND');
         if (path === taskPath) return ok({ task_id: task, parent_task_id: parent, role: 'child', repo: 'fixture',
            status: 'blocked', reason: state.reason, run_id: run, run_history: state.runs, generation: 2, execution_node_id: 'test-node', pending: state.ask ? [question] : [],
            product: { run_id: run, product_id: state.product }, acceptance_occurrence: state.productOccurrence, acceptance: state.acceptance,
            recovery: { run_id: run, worker_event_id: 42 }, execution_uncertainty: state.reason === 'EXECUTION_UNKNOWN'
               ? { execution: 'unknown', event_id: 42, run_id: run, dispatch_kind: 'worker_dispatch_open' } : undefined,
            input: { stored_revision: 4, selected_revision: 1, native_offered_revision: 4, native_ack_revision: 3,
               covered_revision: 1, delivery_mode: state.live ? 'native' : 'batch_next_run', pending: true,
               native_delivery_state: state.live ? 'delivery_unknown' : undefined } });
         if (path === taskPath + '/trace') {
            if (state.runs && query.run_id !== run) return fail(404, 'NOT_FOUND');
            const activity = (id, n, dispatch) => ({ id, run_id: run, kind: 'worker_protocol_activity', evidence_ref: eventRef(id), created_at: time,
               worker_activity: { phase: 'completed', transport: 'app_server', dispatch_id: dispatch, attempt: n } });
            return ok({ trace_version: 1, task_id: task, run_id: run, generation: state.traceGeneration, source: 'test-node',
               source_instance: source, observed_at: time, checkpoint_cursor: 'takeover-checkpoint',
               events: query.page_cursor ? [activity(52, 2, 42)] : [activity(12, 1, 8), activity(48, 2, 39)],
               execution_environment_ref: { section: 'execution', run_id: run, task_id: task, source_instance: source } });
         }
         if (path === taskPath + '/evidence') {
            if (query.section === 'context') {
               if (state.holdContext) return state.holdContext(ok, fail);
               return state.denyContext ? fail(403, 'DENIED') : ok(state.context);
            }
            return ok({ task_id: task });
         }
         if (path === taskPath + '/inbox') return ok({ task_id: task, requests: state.ask ? [question] : [] });
         if (path === decisionPath) return state.recorded ? ok(state.questionReceipt ?? decision) : fail(404, 'NOT_FOUND');
         if (path === taskPath + '/inputs') return ok({ task_id: task, stored_revision: 4, inputs: [] });
         if (path === taskPath + '/surface') return ok({ task: { task_id: task, run_id: run, generation: 2,
            inputs: { stored_revision: 4, coverage: { run_id: run, generation: 2, product_id: replacement, revision: 3 } } },
            details: { input_receipts: [
               { stage: 'offered', revision: 4, event_id: 45, run_id: run, generation: 2, attempt: 2, dispatch_event_id: 42 },
               { stage: 'acknowledged', revision: 3, event_id: 31, run_id: run, generation: 2 },
               { stage: 'covered', revision: 3, event_id: 41, run_id: run, generation: 2, product_id: replacement },
               { stage: 'acknowledged', revision: 4, event_id: 99, run_id: run, generation: 1 },
            ] } });
         if (path.endsWith('/activity/stream')) return route.fulfill({ contentType: 'text/event-stream', body: '' });
         if (path.endsWith('/activity')) return ok({ task_id: task, events: [], summary: { run_id: run, status: 'stopped', review_trend: [] } });
         return fail(404, 'NOT_FOUND');
      });
      await page.goto(state.launchOnly ? origin + base + taskPath : selection);
      await page.getByRole('heading', { name: state.launchOnly ? 'Remote launch' : 'Remote member', exact: true }).waitFor();
      return page;
   };
   return { open, calls, state, errors };
}

export { options, origin, api, parent, task, run, product, replacement, source, taskPath, occurrence, answerPath, decisionPath, decision, selection, attempt, originalContext, fixture };
