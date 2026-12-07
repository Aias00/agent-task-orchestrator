import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import test from 'node:test';
import { setImmediate } from 'node:timers/promises';
import { isValidElement } from 'react';
import ts from 'typescript';
import * as boardData from '../src/board-data.ts';
import * as boardModel from '../src/board-model.ts';
import * as locale from '../src/locale.ts';
import * as taskData from '../src/task-data.ts';

const require = createRequire(import.meta.url);
const Button = () => null;
const ActivityFeed = () => null;
const stub = () => null;
const localeContext = { t: (key) => key, formatNumber: String };
const target = { task_id: 'task-fixture', root_task_id: 'task-fixture' };
const linkFor = ({ run_id }) => '#' + run_id;

// Exercise the detail components' JSX and callback state with the locked
// compiler. Stub surrounding UI and leave DOM behavior to the browser fixtures.
function loadDetail(name, imports) {
   const source = readFileSync(new URL(`../src/components/common/issues/details/${name}.tsx`, import.meta.url), 'utf8');
   const { outputText } = ts.transpileModule(source, { compilerOptions: {
      module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022, jsx: ts.JsxEmit.ReactJSX,
   } });
   const dependencies = {
      '@/board-data': boardData,
      '@/board-model': boardModel,
      '@/locale': locale,
      '@/locale-provider': { useLocale: () => localeContext },
      '@/components/ui/button': { Button },
      './preflight': { PlannedHandoffs: stub },
      './content-blocks': { ContentBlocks: stub },
      './usage-details': { EffectiveUsage: stub },
      ...imports,
   };
   const exports = {};
   new Function('require', 'exports', outputText)((id) => dependencies[id] ?? require(id), exports);
   return exports;
}

function mount(Component) {
   const state = [];
   let index = 0;
   function useState(initial) {
      const slot = index++;
      if (!(slot in state)) state[slot] = initial;
      return [state[slot], (value) => { state[slot] = value; }];
   }
   const hooks = { useState, useRef: (initial) => useState({ current: initial })[0], useEffect: stub, useLayoutEffect: stub };
   const render = Component(hooks);
   return (props) => { index = 0; return render(props); };
}

function find(node, type, predicate = () => true) {
   if (Array.isArray(node)) return node.map((child) => find(child, type, predicate)).find(Boolean);
   if (!isValidElement(node)) return undefined;
   return node.type === type && predicate(node.props) ? node : find(node.props.children, type, predicate);
}

function button(tree, message) {
   const element = find(tree, Button, ({ children }) => children === message);
   assert.ok(element, `Expected button ${message}`);
   return element.props;
}

test('parent detail binds continuation requests and pagination state to the current sort', () => {
   const calls = [];
   const assignment = loadDetail('assignment', {
      react: { useState: (...args) => hooks.useState(...args), useEffect: stub },
      '@/use-board': { useBoard: (...args) => { calls.push(args); return {}; } },
      '../issue-grid': { PhaseBadge: stub },
   });
   const { default: IssueDetails } = loadDetail('issue-details', {
      './assignment': assignment,
      './issue-properties-panel': { IssuePropertiesPanel: stub },
      './run-evidence': { RunEvidence: stub },
      '@/execution-labels': {},
   });
   let hooks;
   const mountAssignments = () => mount((state) => (props) => {
      hooks = state;
      return assignment.ParentAssignments(props);
   });
   const data = {};
   const detail = { card: { ...target, kind: 'parent' }, unavailable: [] };
   const props = { target, data, linkFor };
   const detailAssignments = (sort, refreshVersion) => find(IssueDetails({
      ...props, sort, refreshVersion,
      detail: { ...detail, parentLane: { ...target, summary: {}, cards: [], next_member_cursor: 'member-' + sort } },
   }), assignment.ParentAssignments);

   const first = detailAssignments('created_desc', 3);
   const render = mountAssignments();
   button(render(first.props), 'nextMembers').onClick();
   render(first.props);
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
      '@/task-data': taskData,
      '@/execution-labels': {},
      '@/insights-data': { money: stub },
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
      '@/task-data': taskData,
      '@/execution-labels': {},
      '@/insights-data': { money: stub },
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
