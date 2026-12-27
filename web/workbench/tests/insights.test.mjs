import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { createHTTPData, BoardRequestError } from '../src/data/board-data.ts';
import { defaultDisplay, money, openSavedView, saveView, usageCoverage } from '../src/data/insights-data.ts';
import { readTask } from '../src/data/task-data.ts';
import { translator } from '../src/i18n/locale.ts';

const origin = 'https://ato.invalid';
const base = '/cluster/workbench/api/v1/';
const signal = new AbortController().signal;
const project = 'project-fixture';
const parent = { root_task_id: 'task-root', task_id: 'task-root' };
const member = { ...parent, task_id: 'task-child' };
const standalone = { root_task_id: 'task-solo', task_id: 'task-solo' };
const wrap = (data) => Response.json({ ok: true, schema_version: 1, data, error: null });

function fixture(respond) {
   const calls = [];
   const client = createHTTPData(base, async (path, options) => {
      const url = new URL(path, origin);
      const call = { url, options, json: options.body && JSON.parse(options.body) };
      calls.push(call);
      assert.equal(url.origin, origin);
      assert.equal(options.credentials, 'same-origin');
      assert.equal(options.redirect, 'error');
      assert.equal(options.cache, 'no-store');
      assert.equal(options.signal, signal);
      return respond(call);
   });
   return { client, calls };
}

test('personal views keep legacy issue fields and re-query current execution filters without a saved result', async () => {
   const legacy = { id: 'view-legacy', project_id: project, revision: 1, name: '旧版', layout: 'list', stage: 'backlog', search: 'issue' };
   const display = { ...defaultDisplay, group_by: 'none', sort: 'recent', properties: [], hide_passed: false };
   assert.equal(openSavedView(legacy).route.filters.search, 'issue');
   assert.equal(defaultDisplay.group_by, 'none');
   assert.equal(openSavedView(legacy).display.group_by, 'none');
   assert.equal(openSavedView({ ...legacy, execution: { group_by: 'parent' } }).display.group_by, 'parent');
   const saved = saveView(project, '核对失败', 'board', { search: 'error:CHECK_FAILED', node: 'node-a' }, display, legacy);
   assert.equal(saved.stage, 'backlog');
   assert.equal(saved.search, 'issue');
   const { client, calls } = fixture(({ url, json }) => {
      if (json) return wrap({ ...json.view, revision: 2 });
      if (url.pathname.endsWith('/views')) return wrap({ items: [legacy], has_more: true, next_cursor: 'next' });
      return wrap({ groups: [], filters: {}, assigned_count: 0, snapshot_sequence: 2 });
   });
   const views = await client.readViews(project, signal, 'cursor+2');
   assert.deepEqual(views.items, [legacy]);
   const revision = await client.saveView(saved, 'save-view-key', signal);
   assert.equal(revision.revision, 2);
   assert.equal(calls[0].url.pathname, base + 'projects/' + project + '/views');
   assert.equal(calls[0].url.searchParams.get('cursor'), 'cursor+2');
   assert.equal(calls[1].options.headers.get('Idempotency-Key'), 'save-view-key');
   const opened = openSavedView(revision);
   assert.deepEqual(opened.display, display);
   assert.equal((await client.readBoard(opened.route.filters, {}, undefined, signal)).page.groups.length, 0);
   assert.deepEqual(Object.fromEntries(calls[2].url.searchParams), {
      project_id: project, node: 'node-a', search: 'error:CHECK_FAILED',
   });

   const denied = fixture(() => new Response(null, { status: 403 }));
   await assert.rejects(denied.client.readViews(project, signal), { status: 403 });
   const wrong = fixture(() => wrap({ items: [{ ...legacy, project_id: 'other' }], has_more: false }));
   await assert.rejects(wrong.client.readViews(project, signal), { messageKey: 'wrongProjectViews' });
});

const handoff = {
   provider_child_key: 'compile', consumer_child_key: 'publish', deliverable: 'schema',
   status: 'unassigned', available_when: null,
};
const parentCard = { ...parent, title: '协调', kind: 'parent', display_phase: 'running', worker_starts: null };
const memberCard = {
   ...member, kind: 'child', title: '发布', display_phase: 'blocked', run_id: 'run-new', generation: 2,
   allowed_actions: ['inspect', 'input_add'], planned_handoffs: [handoff], deliverables: ['receipt'], worker_starts: 2,
};
const soloCard = { ...standalone, kind: 'standalone', title: '独立', display_phase: 'queued', worker_starts: 0 };
const group = {
   root: parentCard, root_matched: false, members: [memberCard], final_acceptance: null, next_member_cursor: 'next-member',
   summary: { child_count: 1, execution_count: 1, worker_starts: 2, max_parallel: 1 },
};
const board = {
   groups: [group, { root: soloCard, root_matched: true, members: [], summary: {} }], filters: {},
   assigned_count: 0, snapshot_sequence: 100, next_cursor: 'search-next',
};

test('qualified cross-task search, split/run counts and parent preflight use authorized Go results', async () => {
   const graph = { nodes: [{ child_key: 'publish', depends_on: ['compile'], deliverables: ['receipt'] }], handoffs: [handoff] };
   const { client, calls } = fixture(({ url }) => url.pathname.endsWith('/validate')
      ? wrap({ valid: true, role: 'parent', dependency_graph: graph }) : wrap(board));
   const first = await client.readBoard({ search: 'product:product-visible' }, {}, undefined, signal);
   assert.equal(first.page.groups[0].root_matched, false);
   assert.equal(first.page.groups[0].summary.child_count, 1);
   assert.equal(first.page.groups[0].summary.execution_count, 1);
   assert.equal(first.page.groups[0].summary.worker_starts, 2);
   assert.deepEqual(first.page.groups[0].cards[0].planned_handoffs, [handoff]);
   assert.equal(first.page.groups[1].cards[0].worker_starts, 0);
   await client.readBoard({ search: 'product:product-visible' }, { cursor: first.page.next_cursor }, undefined, signal);
   assert.equal(calls[1].url.searchParams.get('search'), 'product:product-visible');
   assert.equal(calls[1].url.searchParams.get('cursor'), 'search-next');
   const detail = await readTask(client, parent, signal);
   assert.equal(detail.parentLane.next_member_cursor, 'next-member');
   assert.equal(calls[2].url.searchParams.get('root_task_id'), parent.task_id);
   const spec = { schema_version: 2, children: [] };
   assert.deepEqual((await client.validateSpec(spec, 'repo-a', 'node-a', signal)).dependency_graph, graph);
   assert.deepEqual(calls[3].json, { spec, repo: 'repo-a', node: 'node-a' });
   assert.equal(calls[3].options.headers.get('Idempotency-Key'), null);
   assert.equal(calls[3].url.pathname, base + 'validate');
});

test('frozen instructions and input revisions bind to the authorized root, member or standalone target', async () => {
   const instructions = { objective: '冻结', scope: '成员', authorization: '局部' };
   const { client, calls } = fixture(({ url, json }) => {
      const id = json?.child_task_id || url.searchParams.get('child_task_id') || url.pathname.split('/').at(-2);
      if (json) return wrap({ TaskID: id, ID: 'input-2', Revision: 2 });
      if (url.pathname.endsWith('/evidence')) return wrap({ task_id: id, ...(id === member.task_id
         ? { spec: { worker_contract: instructions } } : { document: { spec: { worker_contract: instructions } } }) });
      return wrap({ task_id: id, stored_revision: 2, next_cursor: 7, inputs: [{ id: 'input-1', revision: 1 }] });
   });
   for (const target of [member, standalone, parent]) {
      assert.deepEqual(await client.readInstructions(target, signal), instructions);
      assert.equal((await client.readInputs(target, signal, 7)).stored_revision, 2);
   }
   assert.equal(calls[0].url.searchParams.get('child_task_id'), member.task_id);
   assert.equal(calls[1].url.searchParams.get('cursor'), '7');
   assert.equal(calls[2].url.searchParams.has('child_task_id'), false);
   const amendment = { text: '新的材料', supersedes_input_id: 'input-1' };
   await client.addInput(member, amendment, 'same-request-key', signal);
   assert.equal((await client.addInput(member, amendment, 'same-request-key', signal)).Revision, 2);
   assert.deepEqual(calls[6].json, { child_task_id: member.task_id, ...amendment });
   assert.equal(calls[7].options.body, calls[6].options.body);
   assert.equal(calls[7].options.headers.get('Idempotency-Key'), calls[6].options.headers.get('Idempotency-Key'));
   const wrong = fixture(() => wrap({ TaskID: standalone.task_id, ID: 'wrong', Revision: 2 }));
   await assert.rejects(wrong.client.addInput(member, amendment, 'key', signal), { messageKey: 'wrongInputRevision' });
});

test('failure attribution and prices come from run-bound Go records; sample totals follow coverage and currency', async () => {
   const old = { run_id: 'run-old', event_id: 1, product_id: 'product-old', issues: [{ attribution: 'implementation', code: 'CHECK_FAILED' }] };
   const latest = { run_id: 'run-new', event_id: 2, product_id: 'product-new',
      issues: [{ attribution: 'host_environment', responsible: 'execution_host', code: 'HOST_CHECK_TOOL_MISSING' }] };
   const estimate = { amount: 0, currency: 'EUR', price_version: 'example-v1' };
   const usage = { samples: 2, observed_attempts: 1, recorded_attempts: 2, historical_unknown: false,
      input_tokens: null, native_cost: null, currency: null, estimated_cost: null };
   const effective = { cursor: 10, run_id: 'run-new', input_tokens: 0, native_cost: 0, currency: 'USD',
      estimated_cost: 0.1, estimated_currency: 'EUR' };
   const { client, calls } = fixture(({ url }) => {
      if (url.pathname.endsWith('/execution-board')) return wrap(board);
      if (url.searchParams.has('overview')) return wrap({ task_id: parent.task_id });
      if (url.pathname.endsWith('/trace')) return wrap({ task_id: member.task_id, trace_version: 1,
         run_id: url.searchParams.get('run_id'), events: [] });
      switch (url.searchParams.get('section')) {
         case 'usage': return wrap({ task_id: member.task_id, usage, samples: [effective], next_cursor: 10 });
         case 'run_usage': return wrap(url.searchParams.has('run_id')
            ? { task_id: member.task_id, runs: [{ run_id: 'run-old', input_tokens: 9 }], next_cursor: null }
            : { task_id: member.task_id, runs: [{ run_id: 'run-new', input_tokens: 0 }],
               price_estimates: { 'run-new': estimate } });
         case 'checks':
         case 'manifest': return wrap({ task_id: member.task_id, generation: 2, run_id: 'run-new' });
         default: return wrap({ ...member, parent_task_id: parent.task_id, generation: 2, role: 'child',
            status: 'blocked', run_id: 'run-new', verification_ledger: { latest, history: [old, latest] } });
      }
   });
   const current = await readTask(client, member, signal);
   assert.deepEqual(current.verification, latest);
   assert.deepEqual(current.priceEstimate, estimate);
   const historical = await readTask(client, { ...member, run_id: 'run-old' }, signal);
   assert.deepEqual(historical.verification, old);
   assert.equal(historical.usage.input_tokens, 9);
   assert.equal(historical.priceEstimate, undefined);
   assert.ok(calls.some(({ url }) => url.searchParams.get('check_history') === 'true'));
   assert.ok(calls.some(({ url }) => url.searchParams.get('section') === 'run_usage' && url.searchParams.get('run_id') === 'run-old'));
   const page = await client.readEffectiveUsage(member, signal, 10);
   assert.equal(calls.at(-1).url.searchParams.get('child_task_id'), member.task_id);
   assert.equal(calls.at(-1).url.searchParams.get('cursor'), '10');
   assert.equal(page.usage.input_tokens, null);
   assert.deepEqual(usageCoverage(page.usage), { observed: 1, recorded: 2, historical: false, complete: false });
   assert.equal(usageCoverage({ ...usage, historical_unknown: true, recorded_attempts: 1 }).complete, false);
   const zhMoney = (amount, currency) => money(translator('zh-CN'), new Intl.NumberFormat('zh-CN').format, amount, currency);
   assert.equal(zhMoney(page.samples[0].native_cost, page.samples[0].currency), '0 USD');
   assert.equal(zhMoney(page.samples[0].estimated_cost, page.samples[0].estimated_currency), '0.1 EUR');
   assert.equal(zhMoney(estimate.amount, estimate.currency), '0 EUR');
   assert.equal(zhMoney(page.usage.native_cost, page.usage.currency), '未知');
   assert.equal(zhMoney(8, undefined), '未知');
   const denied = fixture(() => new Response(null, { status: 403 }));
   await assert.rejects(denied.client.readEffectiveUsage(standalone, signal), (error) => error instanceof BoardRequestError && error.status === 403);
});

test('the shipped Vite entry includes the views, preflight and evidence UI', async () => {
   const release = new URL('../release/', import.meta.url);
   const read = (name) => readFile(new URL(name, release), 'utf8');
   const manifest = JSON.parse(await read('.vite/manifest.json'));
   const entryChunk = manifest['index.html'];
   const entry = entryChunk.file;
   assert.match(entry, /^assets\/.+-[\w-]{8}\.js$/);
   assert.ok((await read('index.html')).includes('./' + entry));
   const startupFiles = [entry, ...(entryChunk.imports ?? []).map((key) => manifest[key].file)];
   const script = (await Promise.all(startupFiles.map(read))).join('\n');
   for (const label of ['个人保存视图', '输入修订', '派发预检', '父任务分工', '验证失败归因', '任务累计与有效样本',
      'Personal saved views', 'Dispatch preflight', 'Parent task assignments', 'Verification failure attribution', 'Task usage and effective samples']) {
      assert.ok(script.includes(label), label);
   }
   for (const contract of ['price_estimates', 'planned_handoffs', 'worker_starts', 'supersedes_input_id', 'child_task_id']) {
      assert.ok(script.includes(contract), contract);
   }
});
