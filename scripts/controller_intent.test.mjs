import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { chmodSync, mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';

const helper = fileURLToPath(new URL('../skills/ato/scripts/dsh_intent.mjs', import.meta.url));
const task = 'task-' + 'a'.repeat(32);

function store(t) {
  const dir = mkdtempSync(join(tmpdir(), 'ato-intent-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  return {
    dir,
    run(args, input) {
      return spawnSync(process.execPath, [helper, '--store', join(dir, 'store'), ...args],
        { input, encoding: 'utf8' });
    },
  };
}

function read(run, args, input) {
  const { status, stdout, stderr } = run(args, input);
  assert.equal(status, 0, stderr);
  return JSON.parse(stdout);
}

test('replay preserves the key, principal, selector and full-width timeout across processes', t => {
  const { run } = store(t);
  const input = `{"task_id":"${task}","timeout_seconds":9223372036854775807,"child_task_id":"child"}`;
  const key = read(run, ['prepare', 'service', 'principal', 'resume'], input).request_id;
  const reply = run(['show', key]);
  assert.equal(reply.status, 0, reply.stderr);
  assert.match(reply.stdout, /"timeout_seconds":9223372036854775807\b/);
  const row = JSON.parse(reply.stdout);
  assert.equal(row.arguments.request_id, key);
  assert.equal(row.arguments.child_task_id, 'child');
  assert.equal(row.service, 'service');
  assert.equal(row.principal, 'principal');
  assert.equal(row.outcome, 'prepared');
});

test('lost delivery and ambiguous errors persist until a success receipt', t => {
  const { run } = store(t);
  const key = read(run, ['prepare', 'service', 'principal', 'submit'], '{}').request_id;
  const record = value => read(run, ['record', key], JSON.stringify(value));
  assert.equal(record(null).outcome, 'unknown');
  const error = code => ({ schema_version: 1, ok: false, data: null, error: { code, message: code, task_id: null } });
  assert.equal(record(error('REQUEST_UNRESOLVED')).outcome, 'unresolved');
  assert.equal(record(error('NOT_FOUND')).outcome, 'unresolved');
  const success = { schema_version: 1, ok: true, data: { task_id: task }, error: null,
    ingress_id: 'ingress-' + 'b'.repeat(32), ingress_state: 'unconfirmed' };
  for (const changes of [{ ingress_id: 'invalid' }, { ingress_state: 'unexpected' }, { extra: true }]) {
    assert.notEqual(run(['record', key], JSON.stringify({ ...success, ...changes })).status, 0);
    assert.equal(read(run, ['show', key]).outcome, 'unresolved');
  }
  assert.equal(record(success).task_id, task);
  assert.equal(record(null).outcome, 'resolved');
});

test('rejects missing bindings, duplicate JSON fields and a non-private intent directory', t => {
  const { dir, run } = store(t);
  for (const [service, principal] of [['', 'principal'], ['service', '  ']]) {
    const result = run(['prepare', service, principal, 'submit'], '{}');
    assert.match(result.stderr, /Expected service and principal/);
  }
  const prepare = ['prepare', 'service', 'principal', 'submit'];
  assert.match(run(prepare, '{"spec":{"x":1,"x":2}}').stderr, /Duplicate JSON key/);
  chmodSync(dir, 0o755);
  assert.match(run(prepare, '{}').stderr, /must be private/);
});
