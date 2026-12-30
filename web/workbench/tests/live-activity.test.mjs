import assert from 'node:assert/strict';
import test from 'node:test';
import { trackActivity } from '../src/data/live-activity.ts';
import { BoardRequestError, invalidateBoardAccess } from '../src/data/board-data.ts';

test('a detail denial prevents an in-flight activity fallback from restoring the previous stream', async () => {
   const previous = globalThis.EventSource;
   let stream;
   globalThis.EventSource = class extends EventTarget {
      constructor() { super(); stream = this; }
      close() {}
   };
   const response = Promise.withResolvers();
   let signal;
   const data = {
      activityStream: () => '/stream',
      readActivity(_target, _cursor, request) { signal = request; return response.promise; },
   };
   const target = { task_source: 'team', root_task_id: 'root', task_id: 'child' };
   const page = { ...target, summary: { status: 'running', review_trend: [] }, events: [{ cursor: '1' }], next_cursor: '1' };
   const seen = [];
   const stop = trackActivity(data, target, value => seen.push(value.next_cursor), denied => seen.push(denied));
   try {
      stream.dispatchEvent(new MessageEvent('activity', { data: JSON.stringify(page) }));
      stream.onerror();
      invalidateBoardAccess(data, new BoardRequestError(403), 'desk');
      assert.equal(signal.aborted, false);
      invalidateBoardAccess(data, new BoardRequestError(403), 'team');
      assert.equal(signal.aborted, true);
      response.resolve({ ...page, next_cursor: '2' });
      await response.promise;
      assert.deepEqual(seen, ['1', true]);
   } finally {
      stop();
      if (previous) globalThis.EventSource = previous;
      else delete globalThis.EventSource;
   }
});

test('activity rejects a same-ID event from another authority before advancing the cursor', async () => {
   let stream;
   class MockSource extends EventTarget {
      constructor() { super(); stream = this; }
      close() { this.closed = true; }
   }
   const before = globalThis.EventSource;
   globalThis.EventSource = MockSource;
   const target = { task_source: 'team', task_id: 'task-member', root_task_id: 'task-root' };
   const page = { task_id: target.task_id, task_source: 'team', next_cursor: '1', has_more: false,
      events: [{ cursor: '1', summary: 'current' }], summary: { status: 'completed', review_trend: [] } };
   const pages = [], reads = [];
   const stop = trackActivity({
      activityStream: () => '/stream',
      async readActivity(task, cursor) { reads.push({ task, cursor }); return page; },
   }, target, value => pages.push(value), () => assert.fail('expected authorized fallback'));
   try {
      const foreign = { ...page, task_source: 'desk', next_cursor: '99', events: [{ cursor: '99', summary: 'private' }] };
      stream.dispatchEvent(new MessageEvent('activity', { data: JSON.stringify(foreign) }));
      await Promise.resolve();
      assert.ok(stream.closed);
      assert.deepEqual(reads, [{ task: target, cursor: '' }]);
      assert.deepEqual(pages, [page]);
   } finally {
      stop();
      if (before) globalThis.EventSource = before;
      else delete globalThis.EventSource;
   }
});

test('a broken stream resumes from the last cursor and drains terminal pages', async () => {
   let stream;
   class MockSource extends EventTarget {
      constructor() { super(); stream = this; }
      close() { this.closed = true; }
   }
   const before = globalThis.EventSource;
   globalThis.EventSource = MockSource;
   const page = (cursor, status, has_more) => ({
      summary: { run_id: 'run', status, review_trend: [] }, events: [{ cursor }], next_cursor: cursor, has_more,
   });
   const cursors = [];
   const done = Promise.withResolvers();
   const stop = trackActivity({
      activityStream: () => '/stream',
      async readActivity(_target, after) {
         cursors.push(after);
         return after === '1' ? page('2', 'completed', true) : page('3', 'completed', false);
      },
   }, {}, value => {
      if (value.next_cursor === '3') done.resolve(value.events);
   }, err => done.reject(err));
   try {
      stream.dispatchEvent(new MessageEvent('activity', { data: JSON.stringify(page('1', 'running', false)) }));
      stream.onerror();
      assert.equal(stream.closed, true);
      assert.deepEqual(await done.promise, [{ cursor: '1' }, { cursor: '2' }, { cursor: '3' }]);
      assert.deepEqual(cursors, ['1', '2']);
   } finally {
      stop();
      if (before) globalThis.EventSource = before;
      else delete globalThis.EventSource;
   }
});
