import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import test from 'node:test';
import { setImmediate } from 'node:timers/promises';
import { createElement, isValidElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import ts from 'typescript';
import * as boardData from '../src/data/board-data.ts';
import * as boardModel from '../src/model/board-model.ts';
import * as locale from '../src/i18n/locale.ts';
import * as acceptanceData from '../src/data/acceptance-data.ts';
import * as taskData from '../src/data/task-data.ts';
import * as standaloneDelivery from '../src/model/standalone-delivery.ts';
import * as workerEvidence from '../src/model/worker-evidence.ts';
import { fourQuestions } from '../src/model/four-questions-model.ts';

const require = createRequire(import.meta.url);
const Button = () => null;
const ActivityFeed = () => null;
const stub = () => null;
const localeContext = { t: (key) => key, formatNumber: String, formatNotice: (message) => message.key };
const target = { task_id: 'task-fixture', root_task_id: 'task-fixture' };
const linkFor = ({ run_id }) => '#' + run_id;

// Exercise the detail components' JSX and callback state with the locked
// compiler. Stub surrounding UI and leave DOM behavior to the browser fixtures.
function loadDetail(name, imports) {
   const source = readFileSync(new URL(`../src/components/task/${name}.tsx`, import.meta.url), 'utf8');
   const { outputText } = ts.transpileModule(source, { compilerOptions: {
      module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022, jsx: ts.JsxEmit.ReactJSX,
   } });
   const dependencies = {
      '@/data/board-data': boardData,
      '@/data/task-data': taskData,
      '@/data/acceptance-data': acceptanceData,
      '@/model/board-model': boardModel,
      '@/model/worker-evidence': workerEvidence,
      '@/i18n/locale': locale,
      '@/i18n/locale-provider': { useLocale: () => localeContext },
      '@/components/ui/button': { Button },
      './product-acceptance': { ProductAcceptance: stub },
      './preflight': { PlannedHandoffs: stub },
      './merge-preview': { ScopeComparisons: stub, MergePreview: stub },
      './execution-result': { ExecutionResultPanel: stub },
      './content-blocks': { ContentBlocks: stub },
      './four-questions': { FourQuestions: stub },
      './standalone-delivery': { StandaloneDeliveryEvidence: stub },
      './usage-details': { EffectiveUsage: stub },
      './worker-environment': { WorkerEnvironment: stub },
      './worker-activity': { WorkerActivitySummary: stub },
      './worker-context': { WorkerContext: stub },
      './input-receipts': { InputDeliverySummary: stub, InputReceiptHistory: stub },
      ...imports,
   };
   const exports = {};
   new Function('require', 'exports', outputText)((id) => dependencies[id] ?? require(id), exports);
   return exports;
}

test('bounded scope results retain write risk and show omitted overlaps', () => {
   const { ScopeComparisons } = loadDetail('merge-preview', { '@/data/merge-preview': {}, '@/components/ui/input': { Input: stub },
      '@/i18n/locale-provider': { useLocale: () => ({ t: (key, values) => key === 'mergeOmitted' ? key + values.count : key }) } });
   for (const [count, shown] of [[32, 11], [64, 2]]) {
      const overlaps = Array.from({ length: shown }, (_, i) => ({
         kind: 'potential_write_overlap', path: 'src/' + 'a'.repeat(40) + String(i).padStart(3, '0'),
      }));
      const rows = [];
      for (let right = 1; right < count; right++) {
         for (let left = 0; left < right; left++) {
            rows.push({ left: 'child' + left, right: 'child' + right, status: 'potential_write_overlap',
               read_scope_unknown: true, overlaps, omitted_overlaps: 128 - shown });
         }
      }
      const markup = renderToStaticMarkup(createElement(ScopeComparisons, { rows }));
      for (const label of ['child0', 'child' + (count - 1), 'mergeWrites', overlaps[0].path]) {
         assert.ok(markup.includes(label), label);
      }
      for (const label of ['mergeReadUnknown', 'mergeOmitted' + (128 - shown)]) {
         assert.equal(markup.split(label).length - 1, count * (count - 1) / 2, label);
      }
   }
});

test('preview denials clear older evidence and notify the active session', async () => {
   for (const [buttonName, index] of [['mergeScopes', 0], ['mergePlan', 0], ['mergeCached', 0], ['mergePair', 0], ['mergeCached', 1]]) {
      for (const status of [401, 403, 404, 500]) {
         const denied = [];
         const request = new AbortController();
         const props = { card: { ...target, kind: 'child' }, signal: request.signal,
            onDenied: error => { denied.push(error.status); request.abort(); } };
         let reply = () => ({ members: { team: 'member-secret' } });
         const render = mount(hooks => loadDetail('merge-preview', {
            react: { ...hooks, useLayoutEffect: hooks.useEffect }, '@/components/ui/input': { Input: stub },
            '@/data/merge-preview': { readMergePreview: () => reply() },
         }).MergePreview, true);
         const click = () => {
            const controls = [];
            function buttons(node) {
               if (Array.isArray(node)) return node.forEach(buttons);
               if (!isValidElement(node)) return;
               if (node.type === Button && node.props.children === buttonName) controls.push(node.props);
               buttons(node.props.children);
            }
            buttons(render(props));
            controls[index].onClick();
         };
         click();
         await setImmediate();
         assert.ok(find(render(props), 'p', p => p.children?.includes('member-secret')));
         reply = () => { throw new boardData.BoardRequestError(status); };
         click();
         await setImmediate();
         const tree = render(props);
         assert.equal(find(tree, 'p', p => p.children?.includes('member-secret')), undefined);
         assert.deepEqual(denied, status === 500 ? [] : [status]);
         assert.equal(request.signal.aborted, status !== 500);
      }
   }
});

test('a contradictory reply clears the previous preview in the panel', async () => {
   const { readMergePreview } = await import('../src/data/merge-preview.ts');
   const { orderedClean } = await import('./merge-preview-fixture.mjs');
   const card = { ...target, kind: 'parent' };
   for (const cached of [false, true]) {
      let report = { ...orderedClean, cached };
      const data = { readTaskData: async () => ({ task_id: card.task_id, merge_preview: report }) };
      const props = { data, card, onDenied: assert.fail };
      const render = mount(hooks => loadDetail('merge-preview', {
         react: { ...hooks, useLayoutEffect: hooks.useEffect }, '@/components/ui/input': { Input: stub },
         '@/data/merge-preview': { readMergePreview },
      }).MergePreview, true);
      const click = () => button(render(props), cached ? 'mergeCached' : 'mergePlan').onClick();
      const displayed = () => find(render(props), undefined, props => props.report !== undefined);
      click();
      await setImmediate();
      assert.equal(displayed()?.props.report.status, 'clean');
      report = { ...report, steps: [] };
      click();
      assert.equal(displayed(), undefined);
      await setImmediate();
      assert.equal(displayed(), undefined);
      assert.equal(find(render(props), 'p', props => props.role === 'alert')?.props.children, 'evidenceUnavailable');
   }
});

function mount(Component, runEffects = false) {
   const state = [];
   const effects = [];
   let index = 0;
   function useState(initial) {
      const slot = index++;
      if (!(slot in state)) state[slot] = typeof initial === 'function' ? initial() : initial;
      return [state[slot], (value) => { state[slot] = typeof value === 'function' ? value(state[slot]) : value; }];
   }
   function useEffect(effect, dependencies) {
      if (!runEffects) return;
      const slot = index++;
      const previous = effects[slot];
      if (previous && dependencies?.every((value, i) => Object.is(value, previous.dependencies?.[i]))) return;
      effects[slot] = { dependencies, run: () => {
         previous?.cleanup?.();
         effects[slot].cleanup = effect();
         effects[slot].run = undefined;
      } };
   }
   const hooks = {
      useState, useRef: (initial) => useState({ current: initial })[0],
      useCallback: (callback) => callback, useEffect, useLayoutEffect: stub,
   };
   const render = Component(hooks);
   return (props) => {
      index = 0;
      const tree = render(props);
      for (const effect of effects) effect?.run?.();
      return tree;
   };
}

function find(node, type, predicate = () => true) {
   if (Array.isArray(node)) return node.map((child) => find(child, type, predicate)).find(Boolean);
   if (!isValidElement(node)) return undefined;
   return (!type || node.type === type) && predicate(node.props) ? node : find(node.props.children, type, predicate);
}

function button(tree, message) {
   const element = find(tree, Button, ({ children }) => children === message);
   assert.ok(element, `Expected button ${message}`);
   return element.props;
}

test('detail summary attributes checkpoint waits, authorized dependents and registered products', () => {
   const run = 'run-fixture';
   const gap = 'waiting_parent_checkpoint_registration';
   const consumer = { task_id: 'task-consumer', child_key: 'consumer', status: 'pending', satisfied: false };
   const evidence = { source: 'parent_checkpoint', at: 123 };
   const member = { ...target, generation: 2, status: 'completed', run_id: run, registration_gap: gap };
   const detail = {
      card: { ...target, kind: 'child', run_id: run, raw_status: 'completed', responsible: 'parent_scheduler' },
      checkpoint: { member, edges: { depended_by: [consumer, { ...consumer, task_id: undefined, child_key: 'hidden' }] }, evidence },
      selectedRun: run,
   };
   const summary = fourQuestions(detail, locale.translator('en'));
   assert.deepEqual(summary.map(({ question }) => question),
      ['questionHandling', 'questionWaitingOn', 'questionWaitingOnThis', 'questionDelivered']);
   assert.equal(summary[0].values[0].text, 'Parent scheduler');
   assert.equal(summary[1].values[0].text, 'Waiting for parent checkpoint registration');
   assert.equal(summary[1].at, 123);
   assert.deepEqual(summary[2].values, [{ text: 'consumer', taskId: 'task-consumer' }]);
   assert.equal(summary[2].source, 'parent_checkpoint');
   assert.equal(fourQuestions(detail, locale.translator('zh-CN'))[1].values[0].text, '等待父任务登记产物');

   const upstream = { ...consumer, task_id: 'task-provider', child_key: 'provider', gap };
   const pending = { ...detail, card: { ...detail.card, raw_status: 'pending', waiting_for: [{ upstream_task_id: upstream.task_id }] },
      checkpoint: { ...detail.checkpoint, member: { ...member, registration_gap: undefined }, edges: { depends_on: [upstream] } } };
   assert.equal(fourQuestions(pending, locale.translator('en'))[1].values[0].text,
      'provider · Waiting for parent checkpoint registration');
   assert.equal(fourQuestions({ ...detail, checkpoint: undefined }, locale.translator('en'))[2].values[0].text, 'Unknown');
   const candidate = fourQuestions({ ...detail, checkpoint: undefined, card: {
      ...detail.card, display_phase: 'awaiting_parent_receipt', product_id: 'candidate',
      next_step: 'Wait for the parent to record the current product',
   } }, locale.translator('en'));
   assert.equal(candidate[1].values[0].text, 'Waiting for parent checkpoint registration');
   assert.match(candidate[3].values[0].text, /^Candidate next step/);

   const registered = { ...detail, checkpoint: { ...detail.checkpoint, edges: {}, member: {
      ...member, registration_gap: undefined, product_id: 'product-fixture', commit: 'abc123',
   } } };
   const after = fourQuestions(registered, locale.translator('en'));
   assert.equal(after[2].values[0].text, 'None');
   assert.deepEqual(after[3].values.map(({ text }) => text), ['Registered product product-fixture', 'Commit abc123', 'Run run-fixture']);
   const historical = fourQuestions({ ...registered, selectedRun: 'old-run' }, locale.translator('en'));
   assert.equal(historical[3].values[0].text, 'Unknown');
});

function mountAnswer(question) {
   return mount((hooks) => {
      const react = { ...hooks, useEffect: stub, useRef: () => ({ current: null }), useState: () => [[], stub] };
      const { TaskActions } = loadDetail('task-actions', { react });
      const tree = TaskActions({ detail: { questions: [question] }, actions: true, ready: true, target });
      const answer = find(tree, 'div', ({ children }) => isValidElement(children) && children.type.name === 'Answer').props.children;
      Object.assign(react, hooks);
      return (props) => answer.type({ ...answer.props, ...props });
   }, true);
}

test('answer conflicts keep drafts through refresh and require an explicit new submission', async () => {
   const question = { id: 'question', occurrenceId: 'occurrence', text: 'Current question' };
   for (const code of [undefined, 'CONFLICT', 'ISSUE_CONFLICT', 'STALE_REQUEST', 'DECISION_CONFLICT']) {
      const render = mountAnswer(question);
      const sends = [];
      let refreshes = 0;
      let receiptReads = 0;
      const alreadyRecorded = code === 'DECISION_CONFLICT';
      const props = { current: question, target, refresh: () => { refreshes++; }, onDenied: assert.fail, data: {
         async answer(_target, _question, text, key) {
            sends.push({ text, key });
            if (sends.length === 1) throw new boardData.BoardRequestError(409, code);
            return { decision: { receipt_id: 'new-receipt' }, recordedByRequest: true };
         },
         async readDecision() {
            receiptReads++;
            if (alreadyRecorded) return { receipt_id: 'existing-receipt' };
            throw new boardData.BoardRequestError(404);
         },
      } };
      const event = { preventDefault: stub };
      find(render(props), 'textarea').props.onChange({ target: { value: 'Draft to keep' } });
      await find(render(props), 'form').props.onSubmit(event);
      assert.equal(refreshes, 1);
      const duringRefresh = render({ ...props, current: undefined });
      assert.equal(find(duringRefresh, 'textarea').props.value, 'Draft to keep');
      assert.equal(find(duringRefresh, 'textarea').props.readOnly, true);
      assert.equal(find(duringRefresh, 'p', ({ role }) => role === 'alert').props.children, 'reviewConflict');
      await setImmediate();
      const refreshed = render(props);
      assert.equal(receiptReads, 1);
      assert.equal(sends.length, 1);
      assert.equal(button(refreshed, 'confirmAgain').disabled, alreadyRecorded);
      if (alreadyRecorded) {
         await find(refreshed, 'form').props.onSubmit(event);
         assert.equal(sends.length, 1);
      } else {
         await find(refreshed, 'form').props.onSubmit(event);
         assert.equal(sends[1].text, 'Draft to keep');
         assert.notEqual(sends[1].key, sends[0].key);
      }
   }
});

test('preflight conflict preserves all inputs and only validates again on confirmation', async () => {
   const PopoverContent = () => null;
   const Input = () => null;
   const calls = [];
   let refreshes = 0;
   const props = { refresh: () => { refreshes++; }, data: { async validateSpec(spec, repo, node) {
      calls.push({ spec, repo, node });
      if (calls.length === 1) throw new boardData.BoardRequestError(409, 'ISSUE_CONFLICT');
      return { valid: true };
   } } };
   const render = mount((react) => {
      const { Preflight } = loadDetail('preflight', { react,
         '@/components/ui/input': { Input },
         '@/components/ui/popover': { Popover: stub, PopoverContent, PopoverTrigger: stub },
      });
      const preview = find(Preflight(props), PopoverContent).props.children;
      return () => preview.type(preview.props);
   });
   const form = render();
   find(form, 'label', ({ children }) => children[0] === 'repoAlias').props.children[1].props.onChange({ target: { value: 'repo' } });
   find(form, 'label', ({ children }) => children[0] === 'clusterExecutionNode').props.children[1].props.onChange({ target: { value: 'host' } });
   find(form, 'textarea').props.onChange({ target: { value: '{"goal":"fixture"}' } });
   render().props.onSubmit({ preventDefault: stub });
   await setImmediate();
   const conflicted = render();
   assert.equal(find(conflicted, 'p', ({ role }) => role === 'alert').props.children, 'reviewPreflightConflict · ISSUE_CONFLICT');
   assert.equal(find(conflicted, 'textarea').props.value, '{"goal":"fixture"}');
   assert.equal(refreshes, 1);
   assert.deepEqual(calls, [{ spec: { goal: 'fixture' }, repo: 'repo', node: 'host' }]);
   assert.ok(button(conflicted, 'confirmPreflightAgain'));
   conflicted.props.onSubmit({ preventDefault: stub });
   await setImmediate();
   assert.deepEqual(calls, [calls[0], calls[0]]);
});

test('input submission conflict refreshes revisions and retains the draft', async () => {
   const sends = [];
   let reads = 0;
   const props = {
      card: { ...target, display_phase: 'running', allowed_actions: ['input_add'] }, actions: true,
      refresh: assert.fail, onDenied: assert.fail,
      data: {
         async readInputs() { return { stored_revision: ++reads, inputs: [] }; },
         async addInput(_target, body, key) {
            sends.push({ body, key });
            if (sends.length === 1) throw new boardData.BoardRequestError(409, 'STALE_REQUEST');
            return { Revision: 3 };
         },
      },
   };
   const render = mount((react) => {
      const { Assignment } = loadDetail('assignment', { react, '@/hooks/use-board': {}, '../board/issue-grid': {} });
      const input = Assignment(props).props.children[1];
      return () => input.type(input.props);
   }, true);
   render();
   await setImmediate();
   find(render(), 'textarea').props.onChange({ target: { value: 'Supplemental draft' } });
   find(render(), 'form').props.onSubmit({ preventDefault: stub });
   await setImmediate();
   assert.equal(find(render(), 'p', ({ role }) => role === 'alert').props.children, 'reviewConflict');
   assert.equal(find(render(), 'textarea').props.value, 'Supplemental draft');
   await setImmediate();
   assert.equal(sends.length, 1);
   assert.equal(reads, 2);
   assert.equal(button(render(), 'confirmAgain').disabled, false);
   find(render(), 'form').props.onSubmit({ preventDefault: stub });
   await setImmediate();
   assert.deepEqual(sends[1].body, sends[0].body);
   assert.notEqual(sends[1].key, sends[0].key);
});

test('parent detail binds continuation requests and pagination state to the current sort', () => {
   const calls = [];
   const assignment = loadDetail('assignment', {
      react: { useState: (...args) => hooks.useState(...args), useEffect: stub },
      '@/hooks/use-board': { useBoard: (...args) => { calls.push(args); return {}; } }, '../board/issue-grid': {},
      '../issue-grid': { PhaseBadge: stub },
   });
   const { default: IssueDetails } = loadDetail('issue-details', {
      './assignment': assignment,
      './live-activity': { LiveActivity: stub },
      './issue-properties-panel': { IssuePropertiesPanel: stub },
      './run-evidence': { RunEvidence: stub },
      '@/model/execution-labels': {},
   });
   let hooks;
   const mountAssignments = () => mount((state) => (props) => {
      hooks = state;
      return assignment.ParentAssignments(props);
   });
   const data = {};
   const detail = { card: { ...target, kind: 'parent' }, unavailable: [] };
   const props = { target, data, linkFor };
   const member = { ...target, task_id: 'task-member', kind: 'child', title: 'Member' };
   const detailAssignments = (sort, refreshVersion) => find(IssueDetails({
      ...props, sort, refreshVersion,
      detail: { ...detail, parentLane: { ...target, summary: {}, cards: [member], next_member_cursor: 'member-' + sort } },
   }), assignment.ParentAssignments);

   const first = detailAssignments('created_desc', 3);
   const render = mountAssignments();
   const editor = (tree) => find(tree, undefined, (props) => props.target?.task_id === member.task_id && typeof props.render === 'function');
   button(render(first.props), 'instructionsAndInputs').onClick();
   const expanded = editor(render(first.props));
   const expandedAfterRefresh = editor(render(detailAssignments('created_desc', 4).props));
   assert.equal(expandedAfterRefresh.type, expanded.type);
   assert.equal(expandedAfterRefresh.key, expanded.key);
   assert.equal(expandedAfterRefresh.props.active, true);
   assert.equal(expandedAfterRefresh.props.refreshVersion, 4);
   button(render(first.props), 'nextMembers').onClick();
   const awaitingPage = editor(render(first.props));
   assert.equal(awaitingPage.type, expanded.type);
   assert.equal(awaitingPage.key, expanded.key);
   assert.equal(awaitingPage.props.active, false);
   assert.deepEqual(calls.at(-1), [data, { sort: 'created_desc' }, { root: target.task_id, memberCursor: 'member-created_desc' }, 3]);

   const refreshed = detailAssignments('created_desc', 4);
   assert.equal(refreshed.key, first.key);
   render(refreshed.props);
   assert.equal(calls.at(-1)[3], 4);

   const reordered = detailAssignments('updated_asc', 4);
   assert.notEqual(reordered.key, refreshed.key);
   const renderReordered = mountAssignments();
   const firstPage = renderReordered(reordered.props);
   assert.deepEqual(calls.at(-1), [undefined, { sort: 'updated_asc' }, { root: target.task_id, memberCursor: undefined }, 4]);
   assert.equal(button(firstPage, 'previousMembers').disabled, true);
   button(firstPage, 'nextMembers').onClick();
   renderReordered(reordered.props);
   assert.deepEqual(calls.at(-1), [data, { sort: 'updated_asc' }, { root: target.task_id, memberCursor: 'member-updated_asc' }, 4]);
});

test('run evidence refresh replaces stale first-page data and preserves explicit trace pagination', async () => {
   const run = 'run-fixture';
   const trace = (events, cursors) => ({ task_id: target.task_id, run_id: run, trace_version: 1, source_instance: 'fixture', events, ...cursors });
   const event = (id, kind) => ({ id, kind, run_id: run, evidence_ref: { ...target, run_id: run, event_id: id, source_instance: 'fixture' } });
   const traceQueries = [];
   const usageQueries = [];
   const data = {
      async readTaskData(_target, path, query) {
         if (path === '/trace') {
            traceQueries.push(query.page_cursor);
            return query.page_cursor === 'older'
               ? trace([event(2, 'paged')], { checkpoint_cursor: 'checkpoint' })
               : trace([event(4, 'checkpoint')]);
         }
         assert.equal(path, '/evidence');
         usageQueries.push(query.cursor);
         return { task_id: target.task_id, runs: [{ run_id: 'older-run' }] };
      },
   };
   const render = mount((react) => loadDetail('run-evidence', {
      react,
      '@/data/task-data': taskData,
      '@/data/acceptance-data': acceptanceData,
      '@/model/execution-labels': {},
      '@/data/insights-data': { money: stub },
      './activity-feed': { ActivityFeed },
   }).RunEvidence);
   const props = { run, data, target, linkFor, onDenied: assert.fail };
   const detail = { card: { ...target, run_id: run }, runs: [{ run_id: run }], nextUsageCursor: 20,
      timeline: trace([event(1, 'initial')], { next_cursor: 'older' }) };
   const view = (snapshot) => render({ ...props, detail: snapshot });
   const feed = (tree) => find(tree, ActivityFeed).props;

   button(view(detail), 'moreEvents').onClick();
   await setImmediate();
   assert.deepEqual(feed(view(detail)).events.map(({ kind }) => kind), ['initial', 'paged']);
   button(view(detail), 'moreRuns').onClick();
   await setImmediate();
   assert.ok(find(view(detail), 'a', ({ children }) => children === 'older-run'));
   assert.equal(find(view(detail), Button, ({ children }) => children === 'moreRuns'), undefined);

   const refreshed = { ...detail, nextUsageCursor: 30,
      timeline: trace([event(1, 'refreshed'), event(3, 'new')]) };
   assert.equal(feed(view(refreshed)).timeline, refreshed.timeline);
   assert.deepEqual(feed(view(refreshed)).events.map(({ kind }) => kind), ['refreshed', 'paged', 'new']);
   button(view(refreshed), 'moreRuns').onClick();
   await setImmediate();
   assert.deepEqual(usageQueries, ['20', '30']);
   button(view(refreshed), 'refreshTrace').onClick();
   await setImmediate();
   assert.deepEqual(traceQueries, ['older', 'checkpoint']);
   assert.deepEqual(feed(view(refreshed)).events.map(({ kind }) => kind), ['refreshed', 'paged', 'new', 'checkpoint']);
});

test('run evidence retries the saved cursor after automatic and explicit source outages', async () => {
   const run = 'run-fixture';
   const binding = { task_id: target.task_id, run_id: run, trace_version: 1, source: 'worker', generation: 2 };
   const event = (id) => ({ id, kind: 'fixture', run_id: run, evidence_ref: { ...target, run_id: run, event_id: id, source_instance: 'instance' } });
   const trace = (id, next_cursor) => ({ ...binding, source_instance: 'instance', events: [event(id)], next_cursor });
   const offline = (last_observed_at) => ({
      ...binding, source_instance: '', observed_at: 0, high_watermark: 0, events: [], has_more: false,
      next_cursor: null, checkpoint_cursor: null, gap: { reason: 'source_unavailable', last_observed_at },
   });
   const queries = [];
   let response = trace(2, 'saved');
   const data = {
      async readTaskData(_target, path, query) {
         assert.equal(path, '/trace');
         queries.push(query.page_cursor);
         return response;
      },
   };
   const render = mount((react) => loadDetail('run-evidence', {
      react,
      '@/data/task-data': taskData,
      '@/data/acceptance-data': acceptanceData,
      '@/model/execution-labels': {},
      '@/data/insights-data': { money: stub },
      './activity-feed': { ActivityFeed },
   }).RunEvidence);
   const props = { run, data, target, linkFor, onDenied: assert.fail };
   const detail = { card: { ...target, run_id: run }, runs: [], timeline: trace(1, 'first') };
   const view = (snapshot) => render({ ...props, detail: snapshot });
   const feed = (snapshot) => find(view(snapshot), ActivityFeed).props;

   button(view(detail), 'moreEvents').onClick();
   await setImmediate();
   assert.deepEqual(feed(detail).events.map(({ id }) => id), [1, 2]);

   const disconnected = { ...detail, timeline: offline(10) };
   assert.deepEqual(feed(disconnected).timeline.gap, { reason: 'source_unavailable', last_observed_at: 10 });
   assert.deepEqual(feed(disconnected).events.map(({ id }) => id), [1, 2]);
   response = offline(20);
   button(view(disconnected), 'moreEvents').onClick();
   await setImmediate();
   assert.deepEqual(feed(disconnected).timeline.gap, { reason: 'source_unavailable', last_observed_at: 20 });
   assert.deepEqual(feed(disconnected).events.map(({ id }) => id), [1, 2]);

   response = trace(3);
   button(view(disconnected), 'moreEvents').onClick();
   await setImmediate();
   assert.deepEqual(queries, ['first', 'saved', 'saved']);
   assert.equal(feed(disconnected).timeline.gap, undefined);
   assert.deepEqual(feed(disconnected).events.map(({ id }) => id), [1, 2, 3]);
});

test('W6-3 delivery shows independent evidence and reloads the authorized reports', async () => {
   const { task_id } = target;
   const run_id = 'run-accepted';
   const older = 'run-older';
   const source_instance = 'a'.repeat(64);
   const worktree = { state: 'archived', last_completion: { kind: 'worktree_archived', event_id: 29, at: 145 } };
   const host = { run_id, product_id: 'product-w6', commit: null, product_source: 'task_product',
      checks_passed: true, checks_event_id: 11, checks_at: 100,
      checks: ['lint', 'tests'].map((criterion_id) => ({ criterion_id, state: 'passed',
         receipt_id: 'receipt-' + criterion_id, source_instance, recorded_at: 99, product_id: 'product-w6',
      })),
   };
   const history = [
      { source: 'issue.delivery_recorded', ref: 'issue-fixture@3', actor: 'Controller',
         url: 'https://fixture.invalid/commit/04e08151', at: '2026-01-01T10:01:00Z' },
      { source: 'historical_vcs', ref: 'historical-receipt', provider: 'GitHub', base: 'main', commit: '04e08151',
         at: '2026-01-01T10:00:00Z', state: 'merged' },
   ];
   let reports = history;
   let denied = false;
   let mismatched = false;
   const calls = [];
   const data = boardData.createHTTPData('https://local.fixture/workbench/api/v1/', async (url, init) => {
      const { pathname, searchParams } = new URL(url);
      calls.push([pathname, searchParams, init.method]);
      const wrap = (data) => Response.json({ schema_version: 1, ok: true, data });
      if (pathname.endsWith('/execution-board')) {
         const card = { ...target, title: 'W6-3', kind: 'standalone', status: 'completed', run_id };
         return wrap({ groups: [{ root: card, members: [], summary: {} }], filters: {}, snapshot_sequence: 1, assigned_count: 0 });
      }
      if (pathname.endsWith('/delivery-facts')) {
         if (denied) return Response.json({ schema_version: 1, ok: false, error: { code: 'NOT_FOUND' } }, { status: 404 });
         return wrap({ task_id, reports });
      }
      if (pathname.endsWith('/trace')) {
         return wrap({ task_id, run_id: searchParams.get('run_id'), trace_version: 1, events: [] });
      }
      if (searchParams.get('section') === 'standalone_delivery') {
         const chosen = searchParams.get('run_id');
         return wrap({
            task_id, source_instance, disposition: worktree,
            run: mismatched || chosen === run_id ? host : { run_id: chosen, checks: [], product_id: null, commit: null },
            cleanup: { ingress_id: 'cleanup-fixture', outcome: 'failed', reason: 'PRODUCT_CHANGED', finished_at: '2026-01-01T11:00:00Z' },
         });
      }
      if (pathname.endsWith('/evidence')) return wrap({ task_id, runs: [] });
      return wrap({ task_id, run_id, role: 'standalone', status: 'completed', run_history: [{ run_id: older }],
         product: { run_id, product_id: host.product_id }, criterion_evidence: host.checks.map(c => ({
            criterion_id: c.criterion_id, kind: 'command', state: 'passed', evidence: { source: 'host_check',
               run_id, product_id: host.product_id, base_commit: 'a'.repeat(40), receipt_id: c.receipt_id },
         })) });
   });

   function render(detail, language = 'en') {
      const t = locale.translator(language);
      const useLocale = () => ({ t, formatTime: (value) => locale.timeLabel(value, language, t), formatList: (items) => items.join(', ') });
      const evidence = loadDetail('standalone-delivery', {
         '@/i18n/locale-provider': { useLocale }, '@/model/standalone-delivery': standaloneDelivery,
      });
      const { default: IssueDetails } = loadDetail('issue-details', {
         './assignment': { Assignment: stub },
         './issue-properties-panel': { IssuePropertiesPanel: stub },
         './run-evidence': { RunEvidence: stub },
         './standalone-delivery': evidence,
         './live-activity': { LiveActivity: stub },
         '@/i18n/locale-provider': { useLocale },
      });
      return renderToStaticMarkup(createElement(IssueDetails, { detail, target, data, linkFor }));
   }

   const read = (run) => taskData.readTask(data, { ...target, run_id: run }, new AbortController().signal);
   const detail = await read();
   assert.equal(detail.card.raw_status, 'completed');
   const english = render(detail);
   for (const phrase of [
      'Host checks 2/2 passed', 'Task commit unrecorded', 'Reported by Controller',
      'GitHub · main@04e08151', 'Archived', 'PRODUCT_CHANGED', 'Product binding and live remote state are unverified',
   ]) assert.ok(english.includes(phrase), phrase);
   assert.match(english, /href="[^"]+trace\?trace_version=1&amp;event_id=11/);
   const chinese = render(detail, 'zh-CN');
   for (const phrase of ['宿主检查 2/2 通过', '任务提交未记录', 'Controller 报告', '已归档', 'PRODUCT_CHANGED']) {
      assert.ok(chinese.includes(phrase), phrase);
   }

   reports = [];
   const absent = render(await read());
   assert.match(absent, /No external reports recorded/);
   assert.match(absent, /Host checks 2\/2 passed/);
   assert.doesNotMatch(absent, /04e08151/);

   reports = history;
   const old = await read(older);
   assert.equal(old.selectedRun, older);
   assert.match(render(old), /No host check results available for this run/);
   assert.match(render(old), /main@04e08151/);
   assert.doesNotMatch(render(old), /Host checks 2\/2 passed/);
   mismatched = true;
   assert.doesNotMatch(render(await read(older)), /receipt-lint/);
   assert.ok(calls.some(([path, params]) => path.endsWith('/evidence') &&
      params.get('section') === 'standalone_delivery' && params.get('run_id') === older));

   denied = true;
   const refreshed = render(await read());
   assert.match(refreshed, /Host checks 2\/2 passed/);
   assert.doesNotMatch(refreshed, /04e08151|fixture\.invalid\/commit/);
   assert.ok(calls.every(([, , method]) => method === 'GET'));
   assert.equal(standaloneDelivery.deliveryReportURL('javascript:alert(1)'), undefined);
});


test('execution result renders bilingual text, missing evidence and escaped agent content', () => {
 for (const language of ['en', 'zh-CN']) {
  localeContext.locale = language;
  const { ExecutionResultPanel } = loadDetail('execution-result', {});
  const empty = renderToStaticMarkup(createElement(ExecutionResultPanel, {}));
  assert.match(empty, language === 'zh-CN' ? /未提供/ : /Not provided/);
  const html = renderToStaticMarkup(createElement(ExecutionResultPanel, {result: {
   run_id:'run',attempt:2,product_id:'product',base:'abc',summary:'<script>alert(1)</script>',
   files:['src/main.go'],files_known:true,omitted:2,checks:['invalidated'],risks:[],checks_omitted:1,risks_omitted:2,
  }}));
  assert.ok(!html.includes('<script>'));
  assert.match(html,/&lt;script&gt;/);
  assert.match(html,/src\/main.go/);
  assert.match(html, language === 'zh-CN' ? /检查记录已截断/ : /Check records truncated/);
  assert.match(html, language === 'zh-CN' ? /未提供/ : /Not provided/);
 }
});
