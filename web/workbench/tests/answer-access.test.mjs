import assert from 'node:assert/strict';
import test from 'node:test';
import { createHTTPData } from '../src/data/board-data.ts';

for (const source of [undefined, 'desk', 'team']) {
   test('same login retires a delayed inbox for ' + (source ?? 'native'), async () => {
      const target = { task_id: 'fixture', root_task_id: 'fixture', task_source: source };
      const signal = new AbortController().signal;
      const headers = { 'ATO-Board-Session': 'fixture' };
      const ok = data => Response.json({ schema_version: 1, ok: true, data }, { headers });
      const pending = Promise.withResolvers();
      let access = true, inboxSignal;
      const client = createHTTPData('/api/', async (path, init) => {
         if (path.endsWith('/board/capabilities')) return ok({ can_answer: access, can_control: true, task_sources: ['desk', 'team'] });
         const url = new URL(path, 'https://ato.invalid');
         assert.equal(url.pathname, '/api/tasks/fixture/inbox');
         assert.equal(url.searchParams.get('source'), source ?? null);
         inboxSignal = init.signal;
         return pending.promise;
      }, 'fixture');
      await client.readCapabilities(signal);
      const delayed = client.readTaskData(target, '/inbox', {}, signal);
      assert.equal(inboxSignal.aborted, false);
      access = false;
      await client.readCapabilities(signal);
      assert.equal(inboxSignal.aborted, true);
      access = true;
      await client.readCapabilities(signal);
      pending.resolve(ok({ ...target, requests: [{ question: 'expired' }] }));
      await assert.rejects(delayed, { name: 'AbortError' });
   });
}

test('default local decisions and resume commands use the registered local authority', async () => {
   const writes = [];
   const signal = new AbortController().signal;
   const ok = data => Response.json({ schema_version: 1, ok: true, data });
   const client = createHTTPData('/api/', async (path, init) => {
      if (path.endsWith('/board/capabilities')) return ok({ can_answer: true, can_control: true, task_sources: ['desk', 'team'] });
      const body = JSON.parse(init.body);
      writes.push({ path, body, key: init.headers.get('Idempotency-Key') });
      return ok({ Task: { ID: body.child_task_id ?? 'root' }, State: 'prepared', task_source: body.source });
   });
   await client.readCapabilities(signal);
   const ref = { id: 'prompt', occurrenceId: 'current' };
   const binding = { run_id: 'review', generation: 3, control_epoch: 7 };
   for (const id of ['root', 'member', 'final']) {
      const target = { root_task_id: 'root', task_id: id };
      const selector = id === 'root' ? {} : { child_task_id: id };
      await client.answer(target, ref, '+2', 'answer-' + id, signal);
      await client.resume(target, 'resume-' + id, signal);
      await client.resume(target, 'review-' + id, signal, binding);
      assert.deepEqual(writes.splice(0), [
         { path: '/api/tasks/root/questions/prompt/answer', key: 'answer-' + id,
            body: { ...selector, source: 'desk', answer: '+2', occurrence_id: 'current' } },
         { path: '/api/tasks/root/resume', key: 'resume-' + id, body: { ...selector, source: 'desk' } },
         { path: '/api/tasks/root/resume', key: 'review-' + id,
            body: { ...selector, source: 'desk', expected_binding: { ...binding, only_if_blocked: true } } },
      ]);
   }
});
