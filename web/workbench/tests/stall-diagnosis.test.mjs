import assert from 'node:assert/strict';
import test from 'node:test';
import { createHTTPData } from '../src/data/board-data.ts';
import { readStallDiagnosis } from '../src/data/stall-diagnosis.ts';

const target = { root_task_id: 'root', task_id: 'child', kind: 'child', generation: 3, run_id: 'active', product_id: 'latest' };
const binding = { task_id: 'root', child_task_id: 'child', generation: 3, run_id: 'active', product_id: 'latest', revision: 1 };
const report = { binding, historical: false, event_watermark: 6, attempt_deltas: [], category: 'unknown',
   recommended_action: 'none', remaining_budget: {}, missing_evidence: [], constraints: [] };
const reply = (d, task = 'child') => ({
   task_id: task, ...(task === 'child' && { parent_task_id: 'root' }),
   stall_diagnosis: d, takeover_brief: d, takeover_text: JSON.stringify(d), exportable: true,
});

async function read(result, card = target, selectedRun = card.run_id) {
   const signal = new AbortController().signal;
   const data = createHTTPData('/workbench/api/v1/', async (url, init) => {
      const request = new URL(url, 'https://ato.invalid');
      assert.equal(request.pathname, '/workbench/api/v1/tasks/root/evidence');
      assert.deepEqual(Object.fromEntries(request.searchParams), { section: 'stall_diagnosis',
         ...(card.task_id !== 'root' && { child_task_id: card.task_id }), ...(selectedRun && { run_id: selectedRun }) });
      assert.equal(init.method, 'GET');
      assert.equal(init.cache, 'no-store');
      assert.equal(init.signal, signal);
      return Response.json({ schema_version: 1, ok: true, data: result });
   });
   return readStallDiagnosis(data, { card, selectedRun }, signal);
}

test('one exact selector, including history, retained members, graph and pre-dispatch', async () => {
   for (const wrong of [{ task_id: 'different' }, { child_task_id: 'sibling' }, { generation: 4 },
      { run_id: 'other' }, { product_id: 'different' }, { parent_graph: true }]) {
      await assert.rejects(read(reply({ ...report, binding: { ...binding, ...wrong } })), { messageKey: 'runBindingChanged' });
   }
   await assert.rejects(read({ ...reply(report), parent_task_id: 'different' }), { messageKey: 'runBindingChanged' });
   await assert.rejects(read(reply(report), target, 'older'), { messageKey: 'runBindingChanged' });
   const history = { ...report, historical: true, binding: { ...binding, run_id: 'older', product_id: 'earlier' } };
   assert.equal((await read(reply(history), target, 'older')).diagnosis.historical, true);
   const undispatched = { ...binding, run_id: undefined, product_id: undefined, undispatched: true };
   const staged = await read(reply({ ...report, binding: undispatched }), { ...target, run_id: undefined, product_id: undefined });
   assert.ok(staged.text);
   const root = { root_task_id: 'root', task_id: 'root', kind: 'parent' };
   const graph = { ...report, binding: { task_id: 'root', parent_graph: true, revision: 32 }, members: [{ binding }] };
   assert.ok((await read(reply(graph, 'root'), root)).text);
   await assert.rejects(read(reply({ ...graph, members: [{ binding: { ...binding, task_id: 'foreign' } }] }, 'root'), root));
   const standalone = { ...report, binding: { task_id: 'root', revision: 1, run_id: 'active' } };
   assert.ok((await read(reply(standalone, 'root'), { ...root, kind: 'standalone', run_id: 'active' })).text);
});

test('only the aligned public brief is exportable, optional gaps survive and critical gaps block copying', async () => {
   const d = { ...report, missing_evidence: [{ scope: 'diff', reason: 'redacted_path' }] };
   const envelope = reply(d);
   const reversed = Object.fromEntries(Object.entries(d).reverse());
   const exported = await read({ ...envelope, takeover_brief: reversed, private_details: 'excluded' });
   assert.equal(exported.text, envelope.takeover_text);
   assert.deepEqual(JSON.parse(exported.text).missing_evidence, d.missing_evidence);
   const mismatches = [
      { exportable: false }, { takeover_text: undefined }, { takeover_text: '{' }, { takeover_brief: null },
      { takeover_brief: { ...d, binding: { ...binding, revision: 2 } } },
      { takeover_text: JSON.stringify({ ...d, private_details: 'excluded' }) },
   ];
   for (const change of mismatches) assert.equal((await read({ ...envelope, ...change })).text, undefined);
   for (const gap of [{ scope: 'binding' }, { scope: 'snapshot' }, { scope: 'verification', critical: true }]) {
      const snapshot = await read(reply({ ...report, missing_evidence: [gap] }));
      assert.equal(snapshot.text, undefined);
      assert.deepEqual(snapshot.diagnosis.missing_evidence, [gap]);
   }
});
