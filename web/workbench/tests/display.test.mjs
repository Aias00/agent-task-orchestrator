import assert from 'node:assert/strict';
import test from 'node:test';
import { boardColumn, temporalSorts, visibleGroups } from '../src/model/board-model.ts';
import { displayPage, endedColumn, ENDED_COLUMN_COLLAPSE_THRESHOLD } from '../src/model/display-model.ts';
import {
   defaultBrowserDisplay, displayCollection, displayStorageKey, namedDisplay, readDisplays, writeDisplays,
} from '../src/model/display-preferences.ts';
import { openSavedView, saveView } from '../src/data/insights-data.ts';

test('ended column folds only overflow and keeps the first ten in display order', () => {
   assert.equal(ENDED_COLUMN_COLLAPSE_THRESHOLD, 10);
   const cards = Array.from({ length: 13 }, (_, index) => ({ task_id: 'ended-' + index }));
   for (const count of [0, 1, 10]) {
      const items = cards.slice(0, count);
      assert.deepEqual(endedColumn(items, false), { visible: items, overflow: 0 });
   }
   assert.deepEqual(endedColumn(cards, false), { visible: cards.slice(0, 10), overflow: 3 });
   assert.deepEqual(endedColumn(cards, true), { visible: cards, overflow: 3 });
   assert.deepEqual(endedColumn(cards, false).visible, cards.slice(0, 10));
});

test('display storage restores browser settings, fills older defaults and tolerates unavailable storage', () => {
   const storage = new Map();
   const browser = { getItem: key => storage.get(key), setItem: (key, value) => storage.set(key, value) };
   assert.deepEqual(readDisplays(browser), {});
   assert.equal(defaultBrowserDisplay('board').layout, 'board');
   assert.equal(defaultBrowserDisplay('inbox').layout, 'list');
   assert.equal(displayCollection('board', 'alpha'), 'project');
   assert.equal(displayCollection('inbox', 'alpha'), 'inbox');

   browser.setItem(displayStorageKey, 'invalid JSON');
   assert.deepEqual(readDisplays(browser), {});
   browser.setItem(displayStorageKey, JSON.stringify({
      inbox: { layout: 'board', group_by: 'responsible', show_children: false, properties: [], local_properties: ['run_id', 'run_id', 'bad'] },
      project: { layout: 'calendar', hide_passed: 'true', properties: null },
      board: { group_by: 'parent', sort: 'title', properties: ['node'] },
      privateProjectName: { search: 'task record' },
   }));
   const displays = readDisplays(browser);
   assert.deepEqual(displays.inbox, {
      ...defaultBrowserDisplay('inbox'), layout: 'board', group_by: 'responsible', show_children: false, properties: [], local_properties: ['run_id'],
   });
   assert.deepEqual(displays.project, defaultBrowserDisplay('project'));
   assert.deepEqual(displays.board, { ...defaultBrowserDisplay('board'), group_by: 'parent', sort: 'title', properties: ['node'] });
   writeDisplays(browser, displays);
   assert.deepEqual(readDisplays(browser), displays);
   assert.deepEqual(Object.keys(JSON.parse(storage.get(displayStorageKey))).sort(), ['board', 'inbox', 'project']);

   const unavailable = () => { throw new Error('Storage is disabled'); };
   assert.deepEqual(readDisplays({ getItem: unavailable }), {});
   assert.doesNotThrow(() => writeDisplays({ setItem: unavailable }, displays));
});

test('the named-view projection requires supported grouping and saves only server fields', () => {
   const defaults = defaultBrowserDisplay('project');
   for (const group_by of ['project', 'responsible']) {
      assert.equal(namedDisplay({ ...defaults, group_by }), undefined);
   }
   const browser = {
      ...defaults, group_by: 'parent', layout: 'list', sort: 'recent', properties: [],
      show_children: false, local_properties: ['last_observed_at'],
   };
   const legacy = { id: 'fixture', revision: 1, layout: 'board', project_id: 'alpha', name: 'Legacy', stage: 'blocked' };
   const restored = openSavedView(legacy);
   assert.equal(restored.display.group_by, 'none');
   const projected = namedDisplay(browser);
   const named = saveView('alpha', 'Renamed', 'board', { display_phase: 'passed' }, projected, legacy);
   assert.equal(named.stage, 'blocked');
   assert.deepEqual(openSavedView(named).display, projected);
   assert.equal(named.execution.display_phase, 'passed');
   assert.deepEqual(Object.keys(named.execution).sort(),
      ['assigned_to_me', 'display_phase', 'group_by', 'hide_passed', 'node', 'properties', 'responsible', 'search', 'sort', 'view']);
});

test('all temporal choices round trip through personal views and browser preferences', () => {
   for (const [sort] of temporalSorts) {
      const browser = { ...defaultBrowserDisplay('project'), sort, local_properties: ['last_observed_at'] };
      const saved = saveView('alpha', 'Task time', 'board', { sort, search: 'fixture' }, namedDisplay(browser));
      assert.equal(saved.execution.sort, sort);
      assert.equal(Object.hasOwn(saved.execution, 'local_properties'), false);
      assert.equal(openSavedView(saved).display.sort, sort);
      assert.equal(openSavedView(saved).route.filters.sort, sort);
      assert.equal(readDisplays({ getItem: () => JSON.stringify({ project: browser }) }).project.sort, sort);
   }
});

const root = { task_id: 'root', root_task_id: 'root', title: 'Coordinator', display_phase: 'running', kind: 'parent', project_id: 'alpha', responsible: 'controller' };
const eligible = { assigned_to_me: true, allowed_actions: ['answer'], questions: [{ occurrence_id: 'occurrence' }] };
const child = { ...root, ...eligible, task_id: 'child', title: 'Zoo', display_phase: 'needs_input', kind: 'child', responsible: 'human' };
const final = { ...child, task_id: 'final', title: 'Acceptance', display_phase: 'awaiting_acceptance', kind: 'final' };
const passed = { ...child, task_id: 'passed', title: 'Done', display_phase: 'passed', assigned_to_me: false, last_observed_at: '2026-12-05T00:00:00Z' };
const solo = { ...root, task_id: 'solo', root_task_id: 'solo', title: 'Standalone', kind: 'standalone', project_id: null, responsible: 'worker' };
const lane = { root, root_task_id: 'root', title: root.title, kind: 'parent', root_matched: true, cards: [child, passed, final], summary: { passed: 1 } };
const soloLane = { root: solo, root_task_id: 'solo', title: solo.title, kind: 'standalone', cards: [solo] };
const ids = (cards) => cards.map(({ task_id }) => task_id);

test('current-page grouping, visibility and filters use matched tasks and preserve final acceptance', () => {
   const defaults = defaultBrowserDisplay('board');
   const page = (patch, phase) => displayPage([lane, soloLane], { ...defaults, ...patch }, false, phase);
   assert.deepEqual(ids(page({}).cards), ['root', 'child', 'passed', 'final', 'solo']);
   assert.deepEqual(ids(page({ show_children: false }).cards), ['root', 'final', 'solo']);
   assert.deepEqual(ids(page({ hide_passed: true }).cards), ['root', 'child', 'final', 'solo']);
   assert.equal(page({ hide_passed: true }).collapsedCount, 1);
   assert.ok(ids(page({ hide_passed: true }, 'passed').cards).includes('passed'));
   assert.deepEqual(ids(page({ sort: 'title' }).cards), ['final', 'root', 'passed', 'solo', 'child']);
   assert.equal(page({ sort: 'recent' }).cards[0], passed);
   assert.deepEqual(page({ group_by: 'parent' }).sections.map(({ key }) => key), ['root', null]);
   assert.deepEqual(page({ group_by: 'project' }).sections.map(({ key, cards }) => [key, ids(cards)]),
      [['alpha', ['root', 'child', 'passed', 'final']], ['', ['solo']]]);
   assert.deepEqual(page({ group_by: 'responsible' }).sections.map(({ key, cards }) => [key, cards.map(boardColumn)]),
      [['controller', ['running']], ['human', ['attention', 'ended', 'attention']], ['worker', ['running']]]);
   const filtered = displayPage([{ ...lane, root_matched: false, cards: [child] }], { ...defaults, group_by: 'parent' }, false, 'needs_input');
   assert.deepEqual(ids(filtered.cards), ['child']);
   assert.equal(filtered.sections[0].lane.root, root);
});

test('temporal rendering keeps root and member order from the current authority page', () => {
   const first = { ...passed, updated_at: '2026-12-02T00:00:00Z' };
   const last = { ...child, updated_at: '2026-12-01T00:00:00Z' };
   const finalNewer = { ...final, updated_at: '2026-12-05T00:00:00Z' };
   const ordered = [{ ...lane, cards: [first, last, finalNewer] }, soloLane];
   for (const layout of ['list', 'board']) {
      const show = displayPage(ordered, { ...defaultBrowserDisplay('board'), sort: 'updated_desc', layout }, false);
      assert.deepEqual(ids(show.cards), ['root', 'passed', 'child', 'final', 'solo']);
   }
});

test('Inbox guards roots, children and pending acceptance across every grouping and layout', () => {
   const defaults = defaultBrowserDisplay('inbox');
   const answerableRoot = { ...root, ...eligible, display_phase: 'needs_input' };
   const unbound = { ...child, task_id: 'unbound', questions: [{ question_id: 'no-occurrence' }] };
   const forbidden = { ...child, task_id: 'forbidden', allowed_actions: ['inspect'] };
   const snapshot = { assigned_count: 7, groups: [{ ...lane, root: answerableRoot, root_matched: false, cards: [child, final, unbound, forbidden] }, soloLane] };
   for (const layout of ['list', 'board']) {
      for (const group_by of ['none', 'parent', 'project', 'responsible']) {
         const shown = displayPage(visibleGroups(snapshot, 'inbox'), { ...defaults, layout, group_by, show_children: false }, true);
         assert.deepEqual(ids(shown.cards), ['child']);
         assert.deepEqual(ids(shown.sections.flatMap(({ cards }) => cards)), ['child']);
         assert.equal(snapshot.assigned_count, 7);
      }
   }
   snapshot.groups[0].root_matched = true;
   assert.deepEqual(ids(visibleGroups(snapshot, 'inbox')[0].cards), ['root', 'child']);
   snapshot.groups[0].root = root;
   assert.deepEqual(ids(visibleGroups(snapshot, 'inbox')[0].cards), ['child']);
});

test('project and responsible ordering use actual card data, put missing values last and stay local', () => {
   const card = (task_id, project_id, responsible) => ({ task_id, title: task_id, project_id, responsible });
   const cards = [card('A', undefined, 'agent'), card('B', 'zeta', null), card('C', 'alpha', 'operator')];
   const lanes = cards.map(root => ({ root, kind: 'standalone', cards: [root] }));
   for (const [sort, ids] of [['project', ['C', 'B', 'A']], ['responsible', ['A', 'C', 'B']]]) {
      const display = { ...defaultBrowserDisplay('board'), sort };
      assert.deepEqual(displayPage(lanes, display, false, undefined, 'en').cards.map(card => card.task_id), ids);
      assert.equal(namedDisplay(display), undefined);
      assert.equal(readDisplays({ getItem: () => JSON.stringify({ board: display }) }).board.sort, sort);
   }
});
