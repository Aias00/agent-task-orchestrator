import assert from 'node:assert/strict';
import test from 'node:test';
import { BoardRequestError, canKeepPreviousPage, createHTTPData, isUncertainWrite, normalizeBoard, preferBoardPage } from '../src/data/board-data.ts';
import { insightsBreakdown } from '../src/model/board-insights.ts';
import { listLabel, timeLabel, translator } from '../src/i18n/locale.ts';
import { boardColumn, boardColumns, canAppearInInbox, currentIntervention, gapText, hostCheckProgress, sameTask, visibleGroups } from '../src/model/board-model.ts';
import { activeFilterCount, readRoute, routeHref } from '../src/model/board-routes.ts';
import { readContextManifest, readTask, readTimeline, readUsage } from '../src/data/task-data.ts';
import { fourQuestions } from '../src/model/four-questions-model.ts';

const zh = translator('zh-CN');
const zhTime = (value) => timeLabel(value, 'zh-CN', zh);
const origin = 'https://ato.invalid';
const base = '/cluster/workbench/board/';
const api = '/cluster/workbench/api/v1/';
const signal = new AbortController().signal;
const root = 'task-parent';
const source = 'task-source';
const child = 'task-child';
const run = 'run-child-2';
const oldRun = 'run-child-1';
const target = { root_task_id: root, task_id: child, run_id: run };
const pin = { task_id: source, run_id: 'run-source', generation: 0, product_id: 'product-source' };
const edge = { upstream_key: 'build', upstream_task_id: source, product: pin, criterion_id: 'build-check' };
const question = { question_id: 'question-1', occurrence_id: 'instance-1' };
const gap = { task_id: child, code: 'observation_stale', source: 'node-a', observed_at: '2026-12-02T04:00:00Z' };
const card = (task_id, display_phase, extra = {}) => ({
   root_task_id: root, task_id, run_id: null, generation: 0, title: task_id, kind: 'child',
   display_phase, allowed_actions: ['inspect'], raw_status: 'running', ...extra,
});
const current = card(child, 'needs_input', {
   generation: 2, run_id: run, product_id: 'product-child',
   assigned_to_me: true, allowed_actions: ['inspect', 'answer'], questions: [question],
   dependencies: [edge], waiting_for: [{ upstream_task_id: 'task-pending', upstream_key: 'audit' }],
});
const manual = card('task-manual', 'awaiting_acceptance', { ...current, task_id: 'task-manual', display_phase: 'awaiting_acceptance' });
const group = {
   project_id: 'project-test',
   root: card(root, 'notifying', { kind: 'parent', generation: null, raw_status: 'notifying' }),
   members: [current, card(source, 'passed'), card('task-parallel', 'running'), manual],
   final_acceptance: card('task-final', 'waiting_dependency', { kind: 'final' }),
   next_member_cursor: 'member+next',
   missing_sources: [gap],
   summary: {
      active_workers: 0, observed_members: 2, max_parallel: 3, execution_count: 5,
      passed: 1, child_count: 4, matched_count: 5, total_count: 6,
      waiting_on: { task_id: child, display_phase: 'needs_input', responsible: 'human' },
   },
};
const alone = card('task-standalone', 'queued', { root_task_id: 'task-standalone', kind: 'standalone', generation: null });
const wirePage = {
   snapshot_sequence: 100, assigned_count: 1, next_cursor: 'root-next', missing_sources: [gap],
   filters: { projects: ['project-test'], display_phases: ['running', 'notifying'], responsible: ['human'], nodes: null },
   groups: [group, {
      project_id: null, root: alone, members: [], final_acceptance: null, next_member_cursor: null,
      missing_sources: [], summary: { ...group.summary, active_workers: null },
   }],
};
const envelope = (data, headers) => Response.json({ ok: true, schema_version: 1, data, error: null }, { headers });

test('the unresolved creation response retains its request and placement binding', async () => {
   const binding = { task_source: 'team', node_ref: 'team:east', request_id: 'first' };
   const data = createHTTPData(api, async () => Response.json(
      { schema_version: 1, ok: false, error: { code: 'REQUEST_UNRESOLVED' }, data: binding }, { status: 409 }));
   await assert.rejects(data.createTask({ repo: 'demo' }, 'team:east', 'first', signal), (error) => {
      assert.equal(error.status, 409);
      assert.ok(isUncertainWrite(error));
      assert.deepEqual(error.binding, binding);
      return true;
   });
});

test('filter count excludes assignment scope, sort and empty selections', () => {
   const inbox = readRoute(new URL(base + 'inbox?sort=updated_asc', origin), base);
   assert.equal(activeFilterCount(inbox.filters), 0);
   assert.equal(activeFilterCount({ ...inbox.filters, project_id: undefined, search: '  ' }), 0);
   assert.equal(activeFilterCount({ ...inbox.filters, search: 'task:demo', node: 'node-a' }), 2);
});

test('joined board reads bind the selector, parent reference and refreshed policy', async () => {
   const requests = [];
   const apiData = createHTTPData(api, async (url) => {
      requests.push(Object.fromEntries(new URL(url, origin).searchParams));
      return envelope({
         ...wirePage, sources: ['desk', 'team'], view_digest: 'policy-one', partial: true,
         source_errors: [{ task_source: 'team', code: 'AUTH_REQUIRED' }],
         groups: [{ ...group, root: { ...group.root, task_source: 'desk', task_ref: 'desk:' + root } }],
      });
   });
   const { page } = await apiData.readBoard({}, { source: 'desk', root, memberCursor: 'after' }, undefined, signal);
   assert.deepEqual(requests, [{ source: 'desk', root_task_id: root, member_cursor: 'after' }]);
   assert.equal(page.groups[0].root_task_ref, 'desk:' + root);
   const member = { ...target, task_source: 'team' };
   const detail = new URL(apiData.taskReadHref(member, '/trace'), origin);
   assert.deepEqual(Object.fromEntries(detail.searchParams), { source: 'team', child_task_id: child });
   assert.equal(new URL(apiData.activityStream(member), origin).searchParams.get('source'), 'team');
   assert.equal(page.source_errors[0].task_source, 'team');
   assert.equal(page.partial, true);
   assert.ok(preferBoardPage(page, { ...page, view_digest: 'policy-two', snapshot_sequence: 1 }));
});

test('temporal routes carry both sort and direction through mounts, details and continuation requests', async () => {
   const queries = [];
   const data = createHTTPData(api, async (url) => {
      queries.push(Object.fromEntries(new URL(url, origin).searchParams));
      return envelope(wirePage);
   });
   for (const mount of ['/workbench/board/', '/local/workbench/board/', base]) {
      const route = { view: 'inbox', filters: { project_id: 'project-test', assigned_to_me: true, sort: 'updated_asc' }, target };
      assert.deepEqual(readRoute(new URL(routeHref(mount, route), origin), mount), route);
   }
   const notification = readRoute(new URL(base + '?task_id=' + child + '&occurrence_id=occ&sort=created_desc', origin), base);
   assert.equal(notification.filters.sort, 'created_desc');
   const filters = { project_id: 'project-test', sort: 'created_desc', assigned_to_me: true };
   await data.readBoard(filters, { cursor: 'root-next' }, undefined, signal);
   await data.readBoard(filters, { root, memberCursor: 'member-next' }, undefined, signal);
   await data.readBoard({ sort: 'recent' }, {}, undefined, signal);
   await data.readBoard({ sort: 'updated_asc' }, { standaloneOnly: true }, undefined, signal);
   assert.deepEqual(queries, [
      { ...filters, assigned_to_me: 'true', cursor: 'root-next' },
      { ...filters, assigned_to_me: 'true', root_task_id: root, member_cursor: 'member-next' },
      {}, { sort: 'updated_asc', standalone_only: 'true' },
   ]);
   assert.deepEqual(readRoute(new URL(base + '?sort=invalid', origin), base).filters, {});
});

test('optional board insights retain all-page arithmetic and distinguish empty, missing and unfamiliar values', () => {
   const bucket = (display_phase, responsible, count) => ({ display_phase, responsible, count });
   const matching = [bucket('running', 'worker', 9), bucket('unknown', 'operator', 2),
      bucket('running', 'controller', 3), bucket('future-phase', 'future-owner', 1), bucket('running', 'worker', 2)];
   const page = normalizeBoard({ ...wirePage, insights: { matching, standalone: [], inbox: [bucket('needs_input', 'human', 1)] } });
   const chart = insightsBreakdown(page.insights.matching);
   assert.equal(chart.total, 17);
   assert.deepEqual(chart.rows.map(({ phase, total }) => [phase, total]), [['running', 14], ['unknown', 2], ['other', 1]]);
   assert.equal(chart.rows[0].counts.get('worker'), 11);
   assert.equal(chart.rows[0].counts.get('controller'), 3);
   assert.equal(chart.rows[2].counts.get('unknown'), 1);
   assert.deepEqual(chart.series.map(([id]) => id), ['operator', 'controller', 'worker', 'unknown']);
   assert.equal(insightsBreakdown(page.insights.standalone).total, 0);
   assert.equal(insightsBreakdown(page.insights.inbox).total, 1);
   assert.equal(normalizeBoard(wirePage).insights, undefined);
   assert.equal(normalizeBoard({ ...wirePage, insights: { matching: [bucket('running', 'worker', -4)], standalone: [], inbox: [] } }).insights, undefined);
});

test('Go root, ordinary members and final acceptance project to authorized lanes without changing progress', () => {
   const page = normalizeBoard(wirePage);
   const [parent, standalone] = page.groups;
   assert.equal(parent.root.display_phase, 'notifying');
   assert.equal(parent.summary.passed, 1);
   assert.equal(parent.summary.child_count, 4);
   assert.equal(parent.summary.max_parallel, 3);
   assert.equal(parent.summary.active_workers, 0);
   assert.equal(parent.summary.waiting_on.task_id, child);
   assert.equal(parent.cards.length, 5);
   assert.equal(parent.cards.at(-1).kind, 'final');
   assert.equal(parent.next_member_cursor, 'member+next');
   assert.equal(standalone.summary.active_workers, null);
   assert.deepEqual(standalone.cards, [{ ...alone, project_id: null }]);
   assert.deepEqual(visibleGroups(page, 'standalone').flatMap(({ cards }) => cards), standalone.cards);
   assert.deepEqual(visibleGroups(page, 'inbox').flatMap(({ cards }) => cards).map((c) => c.task_id), [child]);
   assert.equal(page.assigned_count, 1);
   assert.match(gapText(page.missing_sources[0], zh, zhTime), /node-a.*最近一次执行采样已过期.*2026/);
   assert.match(gapText({ ...gap, code: 'diff_unavailable' }, zh, zhTime), /node-a.*无法读取 Git 差异.*2026/);
   assert.deepEqual(page.filters.phases, [{ id: 'running', label: 'running' }, { id: 'notifying', label: 'notifying' }]);
   assert.deepEqual(boardColumns.map(([, label]) => zh(label)), ['等待中', '执行中', '校验中', '待处理', '已结束']);
   assert.deepEqual(parent.cards.map(boardColumn), ['attention', 'ended', 'running', 'attention', 'waiting']);
   assert.equal(boardColumn(parent.root), null);
   assert.equal(boardColumn(card(child, 'unknown')), null);
   assert.equal(boardColumn(card(child, 'awaiting_parent_receipt')), 'checking');
   assert.equal(boardColumn(card(child, 'reconciling', { responsible: 'operator' })), 'attention');
   assert.equal(boardColumn(card(child, 'reconciling', { responsible: 'parent_scheduler' })), 'running');
   assert.ok(sameTask(current, { ...current, run_id: oldRun }));
   assert.ok(!preferBoardPage(page, { ...page, snapshot_sequence: 99 }));
});

test('first, root continuation and member continuation use the Go query and one ETag per query', async () => {
   const calls = [];
   const replies = [envelope(wirePage, { ETag: '"v1"' }), new Response(null, { status: 304 }), envelope(wirePage),
      envelope(wirePage), new Response(null, { status: 403 }), Response.json(wirePage)];
   const data = createHTTPData(api, async (path, request) => {
      calls.push({ url: new URL(path, origin), request });
      return replies.shift();
   });
   const filters = { search: '检查 & 收据', assigned_to_me: true, display_phase: 'needs_input' };
   const initial = await data.readBoard(filters, {}, undefined, signal);
   assert.equal(initial.etag, '"v1"');
   assert.deepEqual(await data.readBoard(filters, {}, initial.etag, signal), { notModified: true });
   await data.readBoard(filters, { cursor: initial.page.next_cursor }, undefined, signal);
   await data.readBoard(filters, { root, memberCursor: group.next_member_cursor }, undefined, signal);
   await assert.rejects(data.readBoard(filters, {}, initial.etag, signal),
      (error) => error instanceof BoardRequestError && error.status === 403 && !canKeepPreviousPage(error));
   await assert.rejects(data.readBoard({}, {}, undefined, signal), { messageKey: 'invalidResponse' });
   assert.equal(calls[0].url.pathname, api + 'execution-board');
   assert.deepEqual(Object.fromEntries(calls[0].url.searchParams), {
      assigned_to_me: 'true', display_phase: 'needs_input', search: '检查 & 收据',
   });
   assert.deepEqual(calls.map(({ request }) => request.headers.get('If-None-Match')), [null, '"v1"', null, null, '"v1"', null]);
   assert.equal(calls[2].url.searchParams.get('cursor'), 'root-next');
   assert.equal(calls[3].url.searchParams.get('root_task_id'), root);
   assert.equal(calls[3].url.searchParams.get('member_cursor'), 'member+next');
   assert.equal(calls[3].url.searchParams.has('cursor'), false);
   assert.ok(calls.every(({ request }) => request.method === 'GET' && request.credentials === 'same-origin' &&
      request.cache === 'no-store' && request.redirect === 'error' && request.signal === signal));
});

const usage = { run_id: run, input_tokens: 0, output_tokens: null, native_cost: 0, currency: 'USD' };
const timeline = {
   task_id: child, run_id: run, trace_version: 1, generation: 2, source: 'node-a', source_instance: 'instance',
   next_cursor: 'signed+next', events: [{
      id: 11, run_id: run, kind: 'checks_finished', created_at: 1796180400,
      evidence_ref: { source_instance: 'instance', task_id: child, run_id: run, event_id: 11 },
   }],
};
const manifest = {
   task_id: child, run_id: run, generation: 2, input_sha256: 'digest',
   registered_receipt: { task_id: child, run_id: run, generation: 2, product_id: current.product_id, receipt_id: 'receipt-parent', at: 1796180401 },
   manifest: { dependencies: [{ ...pin, node: 'build', commit: 'commit' }, { ...pin, task_id: 'hidden', node: 'hidden' }] },
};
const checks = {
   task_id: child, run_id: run, generation: 2, product_id: current.product_id, check_id: 'check-1',
   state: 'finished', result: { event_id: 11, passed: false, failure: 'CHECKS_FAILED', receipt_ids: ['receipt-1'],
      diagnostics: [{ criterion_id: 'build-check', command_index: 1, code: 'CHECK_FAILED', returncode: 1 }] },
};

function mockRead(overrides = {}) {
   const calls = [];
   const replies = {
      board: wirePage,
      status: { task_id: child, role: 'child', parent_task_id: root, generation: 2, status: 'running', active_run: { run_id: run },
         execution_evidence: { run_id: run, handoff: { status: 'prepared', selected_revision: 0, dispatch_event_id: 10 } } },
      manifest, checks,
      overview: {
         task_id: root, source: 'parent_checkpoint', updated_at: 100,
         children: [{ task_id: child, generation: 2, run_id: run, status: 'running' }],
         dependency_index: { [child]: { depended_by: [{ task_id: 'authorized-consumer', child_key: 'consumer', status: 'pending', satisfied: false }] } },
      },
      run_usage: { task_id: child, runs: [usage, { run_id: oldRun, input_tokens: 8 }], next_cursor: 20 },
      trace: timeline,
      inbox: { task_id: root, requests: [
         { task_id: child, request_id: question.question_id, question: 'current question',
            occurrence: { kind: 'answer', task_id: child, question_id: question.question_id, run_id: run, generation: 2,
               occurrence_id: question.occurrence_id } },
         { task_id: child, request_id: question.question_id, question: 'stale question',
            occurrence: { run_id: oldRun, occurrence_id: 'old-instance' } },
      ] },
      ...overrides,
   };
   const dataFetch = async (href, request) => {
      const url = new URL(href, origin);
      const segment = url.pathname.split('/').at(-1);
      const key = segment === 'execution-board' ? 'board' : segment === root ? url.searchParams.has('overview') ? 'overview' : 'status'
         : segment === 'evidence' ? url.searchParams.get('section') : segment;
      calls.push({ key, url, request });
      if (!['board', 'status', 'overview'].includes(key)) assert.equal(url.searchParams.get('child_task_id'), child);
      assert.ok(replies[key], 'unexpected request ' + url.href);
      return replies[key] instanceof Response ? replies[key] : envelope(replies[key]);
   };
   return { data: createHTTPData(api, dataFetch), calls, dataFetch };
}

test('targeted member reads keep planned inputs, authorized pins, usage and check diagnostics tied to identity', async () => {
   const { data, calls } = mockRead();
   const detail = await readTask(data, target, signal);
   assert.equal(detail.card.task_id, child);
   assert.equal(detail.selectedRun, run);
   assert.equal(detail.dependencies[0].product.product_id, 'product-source');
   assert.equal(detail.dependencies[0].pin.run_id, 'run-source');
   assert.equal(detail.dependencies[1].waiting, true);
   assert.equal(detail.dependencies.some((edge) => edge.upstream_task_id === 'hidden'), false);
   assert.equal(detail.usage.input_tokens, 0);
   assert.equal(detail.usage.output_tokens, null);
   assert.equal(detail.usage.native_cost, 0);
   assert.equal(detail.executionHandoff.dispatch_event_id, 10);
   assert.equal(detail.registeredReceipt.receipt_id, 'receipt-parent');
   assert.equal(detail.checkpoint.edges.depended_by[0].task_id, 'authorized-consumer');
   assert.equal(calls.find(({ key }) => key === 'overview').url.searchParams.has('child_task_id'), false);
   assert.equal(detail.checks.result.diagnostics[0].code, 'CHECK_FAILED');
   assert.deepEqual(detail.questions, [{ id: question.question_id, occurrenceId: question.occurrence_id,
      text: 'current question', runId: run, generation: 2 }]);
   assert.equal(detail.timeline.events[0].evidence_ref.event_id, detail.checks.result.event_id);
   assert.equal(calls.find(({ key }) => key === 'status').url.searchParams.get('child_task_id'), child);
   assert.equal(calls.find(({ key }) => key === 'board').url.searchParams.get('search'), child);
   assert.equal(calls.find(({ key }) => key === 'trace').url.searchParams.get('trace_version'), '1');
   await readTimeline(data, target, run, signal, detail.timeline.next_cursor);
   assert.equal(calls.at(-1).url.searchParams.get('page_cursor'), 'signed+next');
   await readUsage(data, target, signal, detail.nextUsageCursor);
   assert.equal(calls.at(-1).url.searchParams.get('cursor'), '20');
});

test('host check receipts and running observations belong to the selected product', async t => {
   const receipt = { ...checks, product_id: 'A', attempt: 3, result: { event_id: 11, passed: true } };
   const row = card(child, 'verifying', { run_id: run, generation: 2 });
   async function read({ member = row, statusProduct = 'B', evidence = { task_id: child }, progress }) {
      const { data, calls } = mockRead({
         board: { ...wirePage, groups: [{ ...group, members: member ? [member] : [] }] },
         status: { task_id: child, role: 'child', parent_task_id: root, generation: 2, run_id: run,
            status: 'running', stage: { stage_id: 'verify', turn: 3 },
            product: statusProduct && { run_id: run, product_id: statusProduct }, host_check_progress: progress },
         checks: evidence,
      });
      const detail = await readTask(data, target, signal);
      assert.ok(calls.every(({ request }) => request.method === 'GET'));
      return detail;
   }
   await t.test('status product excludes another product’s same-attempt receipt when the row omits product', async () => {
      const detail = await read({ evidence: receipt });
      assert.equal(detail.verifyAttempt, 3);
      assert.equal(detail.checks, undefined);
   });
   await t.test('status product excludes the same receipt when the member row is absent', async () => {
      const detail = await read({ member: null, evidence: receipt });
      assert.equal(detail.verifyAttempt, 3);
      assert.equal(detail.checks, undefined);
   });
   await t.test('current progress for another product cannot establish a running check', async () => {
      const current = { ...receipt, state: 'running', result: undefined };
      const detail = await read({ progress: { current } });
      assert.equal(detail.checks, undefined);
      assert.equal(detail.checkSource, undefined);
   });
   await t.test('last settled progress for another product supplies neither current nor earlier receipts', async () => {
      for (const attempt of [3, 2]) {
         const detail = await read({ progress: { last_settled: { ...receipt, attempt } } });
         assert.equal(detail.checks, undefined);
         assert.equal(detail.priorCheck, undefined);
      }
   });
   await t.test('board product binds receipts and conflicts with a different status product', async () => {
      const member = { ...row, product_id: 'A' };
      assert.deepEqual((await read({ member, statusProduct: null, evidence: receipt })).checks, receipt);
      assert.equal((await read({ member, statusProduct: null, evidence: { ...receipt, product_id: 'B' } })).checks, undefined);
      const conflict = await read({ member, evidence: receipt });
      assert.deepEqual(conflict.unavailable, ['runBindingChanged']);
      assert.equal(conflict.checks, undefined);
   });
   await t.test('a matching same-run status product admits the current receipt', async () => {
      const matching = { ...receipt, product_id: 'B' };
      const detail = await read({ evidence: matching });
      assert.deepEqual(detail.checks, matching);
      assert.equal(detail.checkSource, 'evidence / checks');
   });
});

test('historical run deep links keep filters and never use current-check or current-question evidence', async () => {
   const route = { view: 'board', filters: { display_phase: 'running', search: 'release' }, target: { ...target, run_id: oldRun } };
   assert.deepEqual(readRoute(new URL(routeHref(base, route), origin), base), route);
   const { data, calls } = mockRead({ trace: { ...timeline, run_id: oldRun, events: [] } });
   const detail = await readTask(data, route.target, signal);
   assert.equal(detail.selectedRun, oldRun);
   assert.equal(detail.usage.input_tokens, 8);
   assert.equal(detail.checks, undefined);
   assert.equal(detail.questions, undefined);
   assert.equal(detail.executionHandoff, undefined);
   assert.equal(detail.dependencies[0].pin, undefined);
   assert.deepEqual(calls.map(({ key }) => key), ['board', 'status', 'run_usage', 'trace', 'overview']);
   assert.equal(calls.find(({ key }) => key === 'trace').url.searchParams.get('run_id'), oldRun);
});

test('member details discard denied and mismatched parent dependency data', async () => {
   const denied = mockRead({ overview: new Response(null, { status: 403 }) });
   assert.equal((await readTask(denied.data, target, signal)).checkpoint, undefined);
   const mismatched = mockRead({ overview: {
      task_id: root, children: [{ task_id: child, generation: 1, run_id: run }],
      dependency_index: { [child]: { depended_by: [{ task_id: 'stale-consumer' }] } },
   } });
   assert.equal((await readTask(mismatched.data, target, signal)).checkpoint, undefined);
});

test('context reads target the current member and reject evidence for another task, run or generation', async () => {
   const context = { task_id: child, run_id: run, generation: 2, attempts: null, limit_bytes: 131072,
      rejections: [{ attempt: 1, event_id: 4, code: 'WORKER_CONTEXT_TOO_LARGE', bytes: 140000, limit_bytes: 131072 }] };
   const { data, calls } = mockRead({ context });
   const detail = await readTask(data, target, signal);
   assert.ok(!calls.some(call => call.key === 'context'));
   assert.deepEqual(await readContextManifest(data, detail.card, signal), context);
   const { url, request } = calls.at(-1);
   assert.equal(request.method, 'GET');
   assert.equal(url.pathname, api + 'tasks/' + root + '/evidence');
   assert.deepEqual(Object.fromEntries(url.searchParams), { section: 'context', child_task_id: child });
   for (const change of [{ task_id: source }, { run_id: oldRun }, { generation: 1 }, { generation: undefined }]) {
      const wrong = mockRead({ context: { ...context, ...change } });
      await assert.rejects(readContextManifest(wrong.data, current, signal), {
         messageKey: change.task_id ? 'wrongTask' : 'runBindingChanged',
      });
   }
   for (const change of [{ attempts: [{ attempt: 1, dispatch_event_id: 10 }] }, { rejections: [{ code: 'unknown' }] }]) {
      const malformed = mockRead({ context: { ...context, ...change } });
      await assert.rejects(readContextManifest(malformed.data, current, signal), { messageKey: 'invalidResponse' });
   }
});

test('a revoked task, mismatched trace or stale result cannot be displayed', async () => {
   const denied = mockRead({ status: new Response(null, { status: 403 }) });
   await assert.rejects(readTask(denied.data, target, signal), (err) => err.status === 403);
   assert.deepEqual(denied.calls.map(({ key }) => key), ['board', 'status']);
   const wrong = mockRead({ trace: { ...timeline, events: [{ ...timeline.events[0], run_id: oldRun }] } });
   await assert.rejects(readTimeline(wrong.data, target, run, signal), { messageKey: 'wrongTraceRun' });
   const changed = mockRead({ checks: { ...checks, generation: 0 }, manifest: { ...manifest, run_id: oldRun } });
   const detail = await readTask(changed.data, target, signal);
   assert.equal(detail.checks, undefined);
   assert.equal(detail.registeredReceipt, undefined);
   assert.equal(detail.dependencies[0].pin, undefined);
});

test('parent preview consumes the cached board projection without fanning out to member status endpoints', async () => {
   const { data, calls } = mockRead();
   const detail = await readTask(data, { task_id: root, root_task_id: root }, signal, true);
   assert.equal(detail.card.title, root);
   assert.equal(detail.card.kind, 'parent');
   assert.deepEqual(calls.map(({ key }) => key), ['board']);
});

test('notification query links under a mount open the precise task, member and occurrence', () => {
   const url = new URL(base.slice(0, -1), origin);
   url.search = new URLSearchParams({ root_task_id: root, task_id: child, occurrence_id: question.occurrence_id });
   const route = readRoute(url, base);
   assert.equal(route.view, 'inbox');
   assert.equal(route.filters.assigned_to_me, true);
   assert.deepEqual(route.target, { root_task_id: root, task_id: child, occurrence_id: question.occurrence_id });
   assert.equal(readRoute(new URL(routeHref(base, route), origin), base).target.occurrence_id, question.occurrence_id);
   url.searchParams.delete('root_task_id');
   assert.equal(readRoute(url, base).target.root_task_id, child);
});

test('workbench reads and activity streams need no extra page identifier', async () => {
   const client = createHTTPData(api, async (path, init) => {
      assert.equal(init.credentials, 'same-origin');
      assert.equal(init.headers.has('ATO-Board-Session'), false);
      if (path.endsWith('/board/capabilities')) return envelope({ can_answer: true });
      return new Response(null, { status: 304 });
   }, { onUnauthorized: assert.fail });
   assert.equal((await client.readCapabilities(signal)).can_answer, true);
   assert.equal((await client.readBoard({}, {}, '"old"', signal)).notModified, true);
   const url = new URL(client.activityStream(target), origin);
   assert.equal(url.searchParams.has('board_session'), false);
   assert.equal(url.searchParams.get('child_task_id'), child);
});

test('an HTTP 401 retires pending reads and answer retries', async () => {
   const late = Promise.withResolvers();
   const calls = [];
   let ended = 0;
   const client = createHTTPData(api, async (path, init) => {
      calls.push(init);
      assert.equal(init.credentials, 'same-origin');
      if (path.endsWith('/execution-board')) return late.promise;
      return new Response(null, { status: 401 });
   }, { onUnauthorized: () => { ended++; } });
   const refresh = client.readBoard({}, {}, '"old"', signal);
   await assert.rejects(client.readCapabilities(signal), { status: 401 });
   assert.equal(calls[0].signal.aborted, true);
   late.resolve(new Response(null, { status: 304 }));
   await assert.rejects(refresh, { name: 'AbortError' });
   const ref = { id: question.question_id, occurrenceId: question.occurrence_id };
   await assert.rejects(client.readDecision(target, ref, signal), { status: 401 });
   await assert.rejects(client.answer(target, ref, 'draft', 'original-key', signal), { status: 401 });
   assert.equal(calls.length, 2);
   assert.equal(ended, 1);
});

test('an answer downgrade aborts in-flight receipts and discards an older capability response', async () => {
   const pending = Promise.withResolvers();
   const lateCaps = Promise.withResolvers();
   let checks = 0;
   let receiptSignal;
   const authorized = { can_answer: true };
   const capChanges = [];
   const client = createHTTPData(api, async (path, init) => {
      if (path.includes('/decisions/')) {
         receiptSignal = init.signal;
         return pending.promise;
      }
      assert.ok(path.endsWith('/board/capabilities'));
      checks++;
      if (checks === 2) return lateCaps.promise;
      return envelope(checks === 3 ? { can_answer: false } : authorized);
   });
   const stop = client.watchCapabilities(caps => capChanges.push(caps.can_answer));
   await client.readCapabilities(signal);
   const ref = { id: question.question_id, occurrenceId: question.occurrence_id };
   const receipt = client.readDecision(target, ref, signal);
   const previous = client.readCapabilities(signal);
   await client.readCapabilities(signal);
   assert.ok(receiptSignal.aborted);
   pending.resolve(envelope({ receipt_id: 'private-receipt' }));
   await assert.rejects(receipt, { name: 'AbortError' });
   lateCaps.resolve(envelope(authorized));
   await previous;
   assert.deepEqual(capChanges, [true, false]);
   await assert.rejects(client.answer(target, ref, 'old draft', 'old-key', signal), { status: 403 });
   await client.readCapabilities(signal);
   assert.deepEqual(capChanges, [true, false, true]);
   stop();
});

test('answer and resume use scoped idempotent writes and the exact question receipt', async () => {
   const calls = [];
   const ref = { id: question.question_id, occurrenceId: question.occurrence_id };
   const receipt = { version: 1, receipt_id: 'decision-fixture', state: 'recorded', occurrence: {
      task_id: child, occurrence_id: ref.occurrenceId, question_id: ref.id, kind: 'answer',
   } };
   const prepared = { Task: { ID: child }, State: 'prepared' };
   const replies = [
      envelope(prepared), envelope(receipt),
      envelope({ ...prepared, State: 'applied', Detail: { decision: receipt, answer_recorded_by_request: true } }),
      envelope(prepared),
      envelope({ ...receipt, occurrence: { ...receipt.occurrence, task_id: 'other' } }),
      Response.json({ error: { code: 'DECISION_CONFLICT' } }, { status: 409 }),
   ];
   const data = createHTTPData(api, async (path, request) => {
      calls.push({ url: new URL(path, origin), request });
      return replies.shift();
   });
   assert.equal(await data.answer(target, ref, 'yes', 'answer-key', signal), undefined);
   assert.deepEqual(await data.readDecision(target, ref, signal), receipt);
   assert.deepEqual(await data.answer(target, ref, 'yes', 'answer-key', signal), { decision: receipt, recordedByRequest: true });
   assert.equal((await data.resume(target, 'resume-key', signal)).State, 'prepared');
   await assert.rejects(data.readDecision(target, ref, signal), { messageKey: 'wrongDecision' });
   await assert.rejects(data.answer(target, ref, 'no', 'conflict-key', signal), { status: 409, code: 'DECISION_CONFLICT' });
   assert.equal(calls[0].url.pathname, api + 'tasks/' + root + '/questions/' + ref.id + '/answer');
   assert.equal(calls[0].request.headers.get('Idempotency-Key'), 'answer-key');
   assert.equal(calls[0].request.body, calls[2].request.body);
   assert.deepEqual(JSON.parse(calls[0].request.body), { child_task_id: child, answer: 'yes', occurrence_id: ref.occurrenceId });
   assert.equal(calls[1].url.pathname, api + 'tasks/' + root + '/decisions/' + ref.occurrenceId);
   assert.equal(calls[1].url.searchParams.get('child_task_id'), child);
   assert.equal(calls[3].request.headers.get('Idempotency-Key'), 'resume-key');
   assert.deepEqual(JSON.parse(calls[3].request.body), { child_task_id: child });
});

test('qualified controls and decision lookups stay on the selected task source', async () => {
   const subject = { ...target, task_source: 'team' };
   const ref = { id: question.question_id, occurrenceId: question.occurrence_id };
   const decision = { version: 1, receipt_id: 'fixture', state: 'recorded', task_source: 'team', occurrence: {
      task_id: child, occurrence_id: ref.occurrenceId, question_id: ref.id, kind: 'answer',
   } };
   const calls = [];
   const responses = [
      envelope({ Task: { ID: child }, State: 'prepared', task_source: 'team' }),
      envelope(decision),
      envelope({ ...decision, task_source: 'desk' }),
      envelope({ Task: { ID: child }, State: 'prepared', task_source: 'desk' }),
   ];
   const data = createHTTPData(api, async (path, request) => {
      calls.push({ url: new URL(path, origin), request });
      return responses.shift();
   });
   assert.equal(await data.answer(subject, ref, '2', 'answer-key', signal), undefined);
   assert.deepEqual(JSON.parse(calls[0].request.body), {
      child_task_id: child, answer: '2', occurrence_id: ref.occurrenceId, source: 'team',
   });
   assert.equal((await data.readDecision(subject, ref, signal)).receipt_id, decision.receipt_id);
   assert.equal(calls[1].url.searchParams.get('source'), 'team');
   assert.equal(calls[1].url.searchParams.get('child_task_id'), child);
   await assert.rejects(data.readDecision(subject, ref, signal), { messageKey: 'wrongTask' });
   await assert.rejects(data.resume(subject, 'resume-key', signal), { messageKey: 'invalidControlResult' });
});

test('host check cards show durable ownership and outcomes for the selected current run', () => {
   const progress = (display_phase, host_check_handoff) => hostCheckProgress(card(child, display_phase, {
      run_id: run, host_check_handoff,
   }), zh, (values) => listLabel(values, 'zh-CN'));
   const pending = { phase: 'waiting_host', origin_run_id: run, suggested_owner: 'checker', missing: ['successful host loopback probe'] };
   assert.equal(progress('blocked', pending).phase, '等待授权宿主');
   assert.equal(progress('blocked', pending).assignee, undefined);
   assert.equal(progress('blocked', pending).missing, 'successful host loopback probe');
   assert.equal(progress('verifying', { ...pending, phase: 'host_check_claimed', assigned_node: { node: 'checker' } }).assignee, 'checker');

   const receipt = {
      origin_run_id: oldRun, continuation_run_id: run, receipt_event_id: 32,
      host_result: 'failed', receipt_node: { node: 'checker' }, failed_criteria: ['behavior'],
      last_progress: 'worker_continuation_prepared', last_progress_at: '2026-12-02T04:01:00Z',
   };
   const reconciling = progress('verifying', { ...receipt, phase: 'worker_reconciliation' });
   assert.equal(reconciling.assignee, undefined);
   assert.equal(reconciling.hostReceipt, '失败 · checker · #32');
   assert.equal(reconciling.lastProgress, '已准备同任务续跑');
   assert.equal(progress('blocked', { ...receipt, phase: 'product_repair' }).failedCriteria, 'behavior');
   assert.equal(progress('running', { ...pending, origin_run_id: oldRun }), undefined);
   assert.equal(progress('needs_input', { ...receipt, phase: '' }), undefined);
});

test('intervention notices bind to the displayed run and generation', () => {
   const blocked = card(child, 'blocked', { run_id: run, generation: 2, assigned_to_me: true, needs_intervention: true });
   const notice = { task_id: child, run_id: run, generation: 2, event: 'blocked', deliveries: [{ destination: 'feishu', state: 'unknown' }] };
   assert.equal(canAppearInInbox(blocked), true);
   assert.equal(canAppearInInbox({ ...blocked, needs_intervention: false }), false);
   assert.equal(currentIntervention(blocked, notice, run), notice);
   assert.equal(currentIntervention(blocked, notice, oldRun), undefined);
   assert.equal(currentIntervention(blocked, { ...notice, generation: 1 }), undefined);
   assert.equal(currentIntervention(blocked, { ...notice, task_id: source }), undefined);
});

test('read-only capabilities prevent the optional inbox read while task denial still propagates', async () => {
   const fixture = mockRead({ inbox: new Response(null, { status: 403 }) });
   const client = createHTTPData(api, async (href, options) => {
      if (href.endsWith('board/capabilities')) return envelope({ can_answer: false });
      return fixture.dataFetch(href, options);
   });
   await client.readCapabilities(signal);
   const detail = await readTask(client, target, signal);
   assert.equal(detail.card.task_id, child);
   assert.equal(detail.questions, undefined);
   assert.equal(fixture.calls.some(({ key }) => key === 'inbox'), false);
   for (const status of [401, 403]) {
      const revoked = mockRead({ status: new Response(null, { status }) });
      await assert.rejects(readTask(revoked.data, target, signal), err => err.status === status);
   }
});

test('current node status replaces review decisions within one run in standalone and member details and previews', async () => {
   for (const member of [false, true]) for (const preview of [false, true]) {
      const task_id = member ? child : root;
      const ref = { root_task_id: root, task_id, task_source: 'team', run_id: run, generation: member ? 2 : null };
      const pending = { task_id, task_source: 'team', kind: 'review_budget', reason: 'REVIEW_CHANGES_REQUESTED',
         request_id: question.question_id, occurrence: { ...question, kind: 'answer', task_id, run_id: run, generation: ref.generation } };
      const open = { ...ref, review: 'awaiting_review_budget', responsible: 'human', display_phase: 'blocked',
         reason: pending.reason, next_step: 'Grant extra stale rounds', questions: [question], assigned_to_me: true,
         allowed_actions: ['inspect', 'answer'], can_resume_after_answer: true };
      let projection = { ...ref, review: 'pending', responsible: 'operator', next_step: 'Inspect the current blocker' };
      const evidence = { run_id: run, source: 'node_read', at: 123 };
      const live = { ...ref, status: 'blocked', role: member ? 'child' : 'standalone', execution: { run_id: run },
         ...(member && { parent_task_id: root }), pending_current: true, pending: [pending], review_state: open.review,
         explanation: { evidence, responsible: 'human', reason_code: pending.reason, review: open.review },
         next_step: 'Read the current findings' };
      let status = live;
      let inboxReads = 0;
      const data = createHTTPData(api, async (href) => {
         const url = new URL(href, origin);
         assert.equal(url.searchParams.get('source'), 'team');
         const path = url.pathname.split('/').at(-1);
         const base = { task_id, task_source: 'team' };
         if (path === 'execution-board') {
            const row = { ...current, ...projection, kind: member ? 'child' : 'standalone' };
            const parent = { ...group.root, task_source: 'team' };
            return envelope({ ...wirePage, sources: ['team'], groups: [
               { ...group, task_source: 'team', root: member ? parent : row, members: member ? [row] : [], final_acceptance: null },
            ] });
         }
         if (path === 'inbox') {
            inboxReads++;
            return new Response(null, { status: 403 });
         }
         if (path === root) return envelope(url.searchParams.has('overview') ? { ...base, task_id: root } : status);
         if (path === 'trace') return envelope({ ...base, trace_version: 1, run_id: run, events: [] });
         return envelope({ ...base, run_id: run, runs: [{ run_id: run }] });
      });
      const read = () => readTask(data, ref, signal, preview);
      const verifyOpen = (detail) => {
         assert.equal(detail.card.review, open.review);
         assert.equal(detail.card.reason, pending.reason);
         assert.equal(detail.card.responsible, 'human');
         assert.equal(detail.card.next_step, live.next_step);
         const [handling, waiting] = fourQuestions(detail, zh);
         assert.equal(handling.source, 'node_read');
         assert.equal(waiting.at, 123);
         assert.equal(waiting.values[0].text, live.next_step);
      };
      verifyOpen(await read());
      projection = open;
      const closed = { ...live, pending: [], review_state: undefined, next_step: 'Inspect the current blocker',
         explanation: { evidence, phase: 'blocked', responsible: 'operator', reason_code: pending.reason } };
      const restricted = { ...live, pending: undefined, pending_restricted: true, next_step: undefined };
      status = restricted;
      const readOnly = await read();
      assert.equal(readOnly.card.review, open.review);
      assert.equal(readOnly.card.responsible, 'human');
      assert.equal(readOnly.card.reason, pending.reason);
      assert.equal(readOnly.card.next_step, 'Wait for an authorized person to review the request.');
      assert.equal(readOnly.card.questions, undefined);
      assert.equal(readOnly.card.allowed_actions?.includes('answer'), false);
      assert.equal(readOnly.card.can_resume_after_answer, false);
      status = { ...closed, pending: undefined, pending_restricted: true };
      assert.equal((await read()).card.responsible, 'operator');
      for (status of [closed, { ...live, pending_current: false },
         { ...restricted, pending_current: false },
         { ...restricted, explanation: { ...live.explanation, evidence: { ...evidence, run_id: oldRun } } },
         { ...restricted, explanation: { ...live.explanation, evidence: { ...evidence, source: 'cluster_snapshot' } } }, { ...live, pending: [] },
         { ...live, pending: [{ ...pending, occurrence: { ...pending.occurrence, run_id: oldRun } }] },
         { ...live, pending: [{ ...pending, occurrence: { ...pending.occurrence, generation: 8 } }] },
         { ...live, pending: [{ ...pending, task_source: 'desk' }] }]) {
         const detail = await read();
         assert.equal(detail.card.review, undefined);
         assert.equal(detail.card.questions, undefined);
         assert.equal(detail.card.allowed_actions?.includes('answer'), false);
         assert.equal(detail.card.can_resume_after_answer, false);
         assert.equal(detail.questions, undefined);
         assert.doesNotMatch(JSON.stringify(fourQuestions(detail, zh)), /Grant extra stale rounds|Read the current findings/);
         if (status === closed) {
            assert.equal(detail.card.responsible, 'operator');
            assert.equal(detail.card.next_step, closed.next_step);
            assert.equal(detail.card.reason, pending.reason);
         }
      }
      status = live;
      verifyOpen(await read());
      assert.equal(inboxReads, 0, 'a remote question flag must not request a locally forbidden workbench inbox');
      // Node status may have no top-level next_step. The evidence clock is Unix seconds.
      status = { ...closed, next_step: undefined, explanation: { ...closed.explanation, next_action: 'inspect_evidence' } };
      const answered = await read();
      assert.equal(answered.card.next_step, 'Inspect the current blocker');
      assert.equal(answered.card.last_observed_at, '1970-01-01T00:02:03.000Z');
      const answeredWait = fourQuestions(answered, zh)[1];
      assert.equal(answeredWait.values[0].text, '查看当前阻塞原因');
      assert.equal(answeredWait.source, evidence.source);
      assert.equal(answeredWait.at, evidence.at);
      status = { ...closed, next_step: undefined, status: 'running', explanation: { phase: 'review', review: 'reviewing', responsible: 'reviewer', evidence } };
      const running = await read();
      assert.equal(running.card.review, 'reviewing');
      assert.equal(running.card.next_step, 'Wait for the reviewer to finish the current round.');
      assert.equal(running.card.last_observed_at, answered.card.last_observed_at);
      assert.equal(running.card.responsible, 'reviewer');
      assert.equal(running.card.questions, undefined);
      const reviewingWait = fourQuestions(running, zh)[1];
      assert.equal(reviewingWait.values[0].text, '等待审阅方完成本轮审阅。');
      assert.equal(reviewingWait.source, evidence.source);
      assert.equal(reviewingWait.at, evidence.at);
   }
});

test('identical parent and child IDs keep their authority through links and every detail read', async () => {
   const desk = { ...target, task_source: 'desk' };
   const team = { ...target, task_source: 'team' };
   assert.equal(sameTask(desk, team), false);
   assert.equal(sameTask(team, target), false);
   for (const task_source of ['team', 'desk', undefined]) {
      const { dataFetch, calls } = mockRead();
      const joined = createHTTPData(api, async (href, init) => {
         const url = new URL(href, origin);
         assert.equal(url.searchParams.get('source'), task_source ?? null);
         const raw = await dataFetch(href, init);
         if (!task_source) return raw;
         const { data: doc } = await raw.json();
         if (doc.groups) doc.groups = [{ ...group, root: { ...group.root, task_source, title: task_source } }];
         return envelope({ ...doc, task_source });
      });
      for (const task_id of [root, child]) {
         const route = { view: 'board', filters: {}, target: { ...target, task_id, task_source } };
         const href = new URL(routeHref(base, route), origin);
         const parsed = readRoute(href, base);
         assert.ok(sameTask(route.target, parsed.target));
         const detail = await readTask(joined, parsed.target, signal);
         assert.equal(detail.card.task_source, task_source);
         if (task_id === root) assert.equal(detail.card.title, task_source ?? group.root.title);
         else assert.ok(calls.some(call => call.key === 'overview'));
      }
   }
   const mismatch = createHTTPData(api, async () => envelope({ ...wirePage, groups: [group] }));
   await assert.rejects(readTask(mismatch, team, signal));
   await assert.rejects(mismatch.readTaskData(team, '', {}, signal));
});

test('source and node board selectors survive a qualified detail without overriding the detail reader', async () => {
   const url = new URL(base + '?source=all&node=east', origin);
   const route = readRoute(url, base);
   assert.equal(route.filters.board_source, 'all');
   const linked = { ...route, target: { ...target, task_source: 'team' } };
   const href = new URL(routeHref(base, linked), origin);
   assert.equal(href.searchParams.get('source'), 'team');
   assert.equal(href.searchParams.get('board_source'), 'all');
   assert.deepEqual(readRoute(href, base), linked);
   const calls = [];
   const data = createHTTPData(api, async path => {
      calls.push(Object.fromEntries(new URL(path, origin).searchParams));
      return envelope({ ...wirePage, groups: [] });
   });
   await data.readBoard(route.filters, {}, undefined, signal);
   await data.readBoard(route.filters, { root, source: 'team', memberCursor: 'opaque' }, undefined, signal);
   assert.deepEqual(calls, [
      { source: 'all', node: 'east' },
      { source: 'team', node: 'east', root_task_id: root, member_cursor: 'opaque' },
   ]);
});
