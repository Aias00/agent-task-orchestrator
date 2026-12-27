import assert from 'node:assert/strict';
import test from 'node:test';
import { trackActivity } from '../src/data/live-activity.ts';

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
