// Rehearse a Go Node v2 cutover with private journals, processes and repositories.
import assert from 'node:assert/strict';
import { spawn, spawnSync } from 'node:child_process';
import { createHash, randomBytes } from 'node:crypto';
import { once } from 'node:events';
import fs from 'node:fs';
import net from 'node:net';
import { dirname, join } from 'node:path';
import { createInterface } from 'node:readline';
import { DatabaseSync } from 'node:sqlite';
import { setTimeout as delay } from 'node:timers/promises';
import { parseArgs } from 'node:util';
import { fileURLToPath } from 'node:url';

const nodes = ['edge-a', 'edge-b'];
const project = fileURLToPath(new URL('../', import.meta.url));
const interrupted = new AbortController();
for (const signal of ['SIGTERM', 'SIGINT']) {
  process.on(signal, () => interrupted.abort(new Error(signal)));
}

function run(env, executable, args, { cwd, input, error } = {}) {
  const child = spawnSync(executable, args, { cwd, env, input, encoding: 'utf8', timeout: 45000 });
  if (child.error) throw child.error;
  if (child.status !== 0 && !error)
    throw Error(executable + ' ' + args[0] + ': ' + child.stdout + child.stderr);
  if (error) {
    assert.notEqual(child.status, 0);
    assert.equal(JSON.parse(child.stdout).error.code, error);
  }
  return child.stdout.trim();
}
function ato(env, executable, args, error) {
  const doc = JSON.parse(run(env, executable, args, { error }));
  assert.equal(doc.ok, !error);
  return doc.data;
}
function write(file, value) {
  fs.writeFileSync(file, JSON.stringify(value));
  return file;
}
function environment(root, name) {
  const env = {
    PATH: '/usr/bin:/bin',
    LC_ALL: 'C',
    GIT_CONFIG_NOSYSTEM: '1',
    GIT_CONFIG_GLOBAL: '/dev/null',
    GIT_TERMINAL_PROMPT: '0',
  };
  for (const [key, leaf] of Object.entries({
    HOME: 'home',
    ATO_HOME: 'ato',
    CODEX_HOME: 'codex',
    TMPDIR: 'tmp',
  })) {
    env[key] = join(root, name, leaf);
    fs.mkdirSync(env[key], { recursive: true, mode: 0o700 });
  }
  return env;
}
function query(env, name, sql, ...params) {
  const db = new DatabaseSync(join(env.ATO_HOME, 'v2', name), { readOnly: true });
  try {
    return db.prepare(sql).all(...params);
  } finally {
    db.close();
  }
}
function instance(env) {
  return query(env, 'cluster-node/node-journal.db', 'SELECT instance FROM identity WHERE id=1')[0]
    .instance;
}
function initialize(env, binary, target) {
  ato(env, binary, ['system', 'initialize', '--target', target, '--confirm']);
  write(join(env.ATO_HOME, 'v2/settings.json'), { notifications_enabled: false });
}
function provider(env, node) {
  const executable = join(env.HOME, '.local/share/ctask-agent-clis/node_modules/.bin/codex');
  fs.mkdirSync(dirname(executable), { recursive: true });
  const script = [
    '#!/bin/sh',
    'set -eu',
    'test "$1" = exec',
    'cat >/dev/null',
    'while test "$1" != -o; do shift; done',
  ];
  if (node === nodes[1]) script.push('test "$(cat edge-a.txt)" = edge-a');
  script.push(
    "printf '%s\\n' " + node + ' > ' + node + '.txt',
    'echo \'{"status":"completed","summary":"Synthetic file written.","blocker":"","next_step":""}\' > "$2"',
    '',
  );
  fs.writeFileSync(executable, script.join('\n'), { mode: 0o700 });
}
function worker(objective, files) {
  return {
    objective,
    scope: 'Only the synthetic checkout.',
    authorization: 'Fixture edits and checks only.',
    agent: { kind: 'codex' },
    sandbox: 'workspace-write',
    permissions: { network_access: false, writable_roots: [] },
    acceptance: [
      {
        id: 'content',
        kind: 'command',
        description: 'Verify fixture files.',
        checks: files.map((node) => [
          '/bin/sh',
          '-c',
          'printf "%s\\n" "$1" | /usr/bin/cmp - "$1.txt"',
          'check-content',
          node,
        ]),
      },
    ],
  };
}
async function eventually(read, ready, label, timeout = 40000) {
  const end = performance.now() + timeout;
  let last;
  while (performance.now() < end) {
    interrupted.signal.throwIfAborted();
    last = await read();
    if (ready(last)) return last;
    await delay(200);
  }
  throw Error(label + ' timed out: ' + JSON.stringify(last));
}
async function scope(action) {
  const cleanup = [];
  try {
    return await action(cleanup);
  } finally {
    const errors = [];
    for (const stop of cleanup.reverse()) {
      try {
        await stop();
      } catch (e) {
        errors.push(e);
      }
    }
    if (errors.length) throw new AggregateError(errors, 'Fixture cleanup failed');
  }
}
function launch(cleanup, root, name, binary, args, env, pg = false) {
  const file = join(root, name + '.log');
  const log = fs.openSync(file, 'w');
  let child;
  try {
    child = spawn(binary, args, {
      cwd: root,
      env,
      stdio: pg ? ['pipe', 'pipe', log] : ['ignore', log, log],
    });
  } finally {
    fs.closeSync(log);
  }
  const closed = new Promise((resolve) => {
    child.once('error', (e) => resolve({ error: e }));
    child.once('close', (code, signal) => resolve({ code, signal }));
  });
  cleanup.push(async () => {
    const stopping = child.exitCode === null && child.signalCode === null;
    if (stopping) {
      if (pg) child.stdin.end();
      else child.kill('SIGTERM');
    }
    let timer;
    try {
      const status = await Promise.race([
        closed,
        new Promise((resolve) => {
          timer = setTimeout(() => resolve(null), pg ? 30000 : 10000);
        }),
      ]);
      if (!status) {
        fs.writeFileSync(join(root, 'preserve-fixture'), name + ' shutdown timed out');
        if (!pg) {
          child.kill('SIGKILL');
          await closed;
        }
        throw Error(name + ' shutdown timed out');
      }
      if (status.error || !(status.code === 0 || (!pg && stopping && status.signal === 'SIGTERM'))) {
        throw Error(name + ' exited: ' + (status.error ?? fs.readFileSync(file, 'utf8').slice(-8192)));
      }
    } finally {
      clearTimeout(timer);
    }
  });
  return child;
}
async function fixturePorts(root) {
  return scope(async (cleanup) => {
    const unix = net.createServer();
    unix.listen(join(root, '.s.PGSQL.55432'));
    await once(unix, 'listening');
    cleanup.push(() => new Promise((resolve) => unix.close(resolve)));
    const ports = [];
    for (let i = 0; i < 3; i++) {
      const server = net.createServer();
      server.listen(0, '127.0.0.1');
      await once(server, 'listening');
      cleanup.push(() => new Promise((resolve) => server.close(resolve)));
      ports.push(server.address().port);
    }
    return ports;
  });
}
function prepare(root, binary, ports) {
  const env = environment(root, 'controller');
  env.ATO_CLUSTER_FIXTURE_DSN =
    'host=' + root + ' port=55432 dbname=postgres user=fixture sslmode=disable';
  env.ATO_SERVER_TOKEN_FIXTURE = randomBytes(24).toString('hex');
  const common = { cluster_id: 'cutover', dsn_env: 'ATO_CLUSTER_FIXTURE_DSN' };
  const control = {
    ...common,
    allowed_hosts: ['127.0.0.1:' + ports[2]],
    stdio_principal: 'fixture',
    nodes: {},
    principals: {
      fixture: {
        token_env: 'ATO_SERVER_TOKEN_FIXTURE',
        grants: Object.fromEntries(nodes.map((n) => [n, ['demo']])),
        scopes: ['read', 'control', 'maintain'],
      },
    },
  };
  const hosts = {},
    instances = {};
  let base;
  for (const [i, node] of nodes.entries()) {
    const host = (hosts[node] = environment(root, node));
    const token = 'ATO_CLUSTER_' + node.toUpperCase().replace('-', '_');
    env[token] = host[token] = randomBytes(24).toString('hex');
    host.ATO_CLUSTER_FIXTURE_DSN = env.ATO_CLUSTER_FIXTURE_DSN;
    const address = '127.0.0.1:' + ports[i];
    control.nodes[node] = {
      url: 'http://' + address,
      token_env: token,
      repositories: ['demo'],
      capacity: 1,
      allow_http: true,
    };
    const repo = join(root, node + '-repo');
    if (i === 0) {
      fs.mkdirSync(repo);
      const git = (...args) => run(host, '/usr/bin/git', ['-C', repo, ...args]);
      git('init', '-q');
      git(
        '-c',
        'user.name=Fixture',
        '-c',
        'user.email=fixture@example.invalid',
        'commit',
        '--allow-empty',
        '-qm',
        'base',
      );
      base = git('rev-parse', 'HEAD');
    } else
      run(host, '/usr/bin/git', ['clone', '-q', '--no-local', join(root, nodes[0] + '-repo'), repo]);
    provider(host, node);
    initialize(host, binary, 'node');
    instances[node] = instance(host);
    write(join(root, node + '.json'), {
      ...common,
      node_id: node,
      token_env: token,
      capacity: 1,
      repositories: { demo: repo },
      allowed_hosts: [address],
    });
  }
  return { env, hosts, instances, base, config: write(join(root, 'controller.json'), control) };
}
function witness(env, member, checkpoint, runtime = null) {
  const {
    task_id: task,
    run_id: run,
    generation,
    child_key,
    parent_task_id,
    execution_node_id: node,
  } = member;
  const read = (sql, ...params) => query(env, 'ato.db', sql, ...params);
  const checks = read(
    "SELECT id,attempt,state,receipt_id,product_id FROM checks WHERE task_id=? AND run_id=? AND criterion_id='content'",
    task,
    run,
  );
  const [execution] = read(
    'SELECT phase,outcome,error_code AS error,pid,pid_identity AS birth FROM runs WHERE task_id=? AND id=?',
    task,
    run,
  );
  const [row] = read('SELECT active_run_id,product_json FROM tasks WHERE id=?', task);
  const product = JSON.parse(row?.product_json || 'null');
  const admission = [],
    verification = [];
  for (const event of read(
    "SELECT id,kind,detail_json FROM events WHERE task_id=? AND ((kind='dependency_manifest' AND run_id IS NULL) OR (kind='checks_finished' AND run_id=?)) ORDER BY id",
    task,
    run,
  )) {
    const detail = JSON.parse(event.detail_json);
    if (event.kind === 'dependency_manifest')
      admission.push({
        event_id: event.id,
        generation: detail.generation,
        sha256: detail.input_digest,
        parent_task_id: detail.parent_task_id,
        child_key: detail.child_name,
      });
    else
      verification.push({
        event_id: event.id,
        binding: detail.check_binding,
        passed: detail.passed,
        attempt: detail.attempt,
        dispatch_id: detail.dispatch_id,
        check_row_ids: detail.check_row_ids,
        product_id: detail.product_id,
      });
  }
  const commands = runtime
    ? query(
        env,
        'cluster-node/node-journal.db',
        'SELECT id AS command_id,state,run_id,result FROM commands WHERE task_id=? ORDER BY id',
        task,
      ).map(({ result, ...values }) => ({ ...values, receipt: JSON.parse(result || 'null') }))
    : [];
  return {
    task_id: task,
    run_id: run,
    generation,
    node,
    child_key,
    parent_task_id,
    node_runtime: runtime,
    state: checkpoint.state,
    error: checkpoint.error,
    checkpoint_run_id: checkpoint.run_id,
    checkpoint_generation: checkpoint.generation,
    observed_product_id: checkpoint.observed_product_id,
    artifact: checkpoint.artifact?.product_id,
    active_run_id: row?.active_run_id,
    commands,
    product: product && {
      product_id: product.product_id,
      run_id: product.run_id,
      checks_sha256: product.checks_sha256,
    },
    run: execution,
    checks,
    admission,
    verification,
  };
}
function verify(w) {
  assert.equal(w.state, 'passed');
  assert.equal(w.error, null);
  assert.equal(w.run.phase, 'settled');
  assert.equal(w.run.outcome, 'completed');
  assert(w.run.pid > 0 && w.run.birth);
  for (const rows of [w.checks, w.verification, w.admission]) assert.equal(rows.length, 1);
  const [c] = w.checks,
    [v] = w.verification,
    [a] = w.admission;
  for (const run of [w.checkpoint_run_id, w.active_run_id, w.product.run_id])
    assert.equal(run, w.run_id);
  assert.equal(c.state, 'passed');
  assert(c.receipt_id);
  assert.equal(c.attempt, v.attempt);
  assert(a.event_id > 0 && a.event_id < v.dispatch_id && v.dispatch_id < v.event_id);
  assert(v.check_row_ids.includes(c.id) && v.passed);
  assert(w.artifact);
  for (const product of [c.product_id, v.product_id, w.product.product_id, w.observed_product_id])
    assert.equal(product, w.artifact);
  assert.equal(
    w.product.checks_sha256,
    createHash('sha256')
      .update(JSON.stringify([c.receipt_id]))
      .digest('hex'),
  );
  assert.equal(a.parent_task_id, w.parent_task_id);
  assert.equal(a.child_key, w.child_key);
  for (const gen of [a.generation, v.binding.generation, w.checkpoint_generation])
    assert.equal(gen, w.generation);
  if (w.node_runtime) {
    assert.equal(w.commands.length, 1);
    const [command] = w.commands;
    assert.equal(command.state, 'recorded');
    assert.equal(command.run_id, w.run_id);
    assert.equal(command.receipt.run_id, w.run_id);
    assert.deepEqual(v.binding.node, {
      Cluster: 'cutover',
      Node: w.node,
      Instance: w.node_runtime.instance_id,
    });
  }
}
const terminal = (status) => ['completed', 'blocked', 'stopped'].includes(status);
async function localParent(root, binary, { base, instances }) {
  const env = environment(root, 'local'),
    node = nodes[0],
    repo = join(root, node + '-repo');
  initialize(env, binary, 'local');
  provider(env, node);
  const contract = worker('Create the local fixture file.', [node]);
  const spec = write(join(root, 'local-parent.json'), {
    schema_version: 1,
    repo,
    base_ref: base,
    worker_contract: contract,
    max_parallel: 1,
    children: [{ child_key: node, depends_on: [], worker_contract: contract }],
  });
  const args = ['--repo', repo, '--spec', spec];
  const preview = ato(env, binary, ['project', 'validate', ...args]);
  const submit = ['run', ...args, '--request-id', 'local-parent'];
  const receipt = ato(env, binary, submit);
  assert.equal(preview.role, 'parent');
  assert.deepEqual(ato(env, binary, submit), receipt);
  const checkpoint = await scope(async (cleanup) => {
    launch(cleanup, root, 'local-parent-scheduler', binary, ['system', 'parent-scheduler'], env);
    return eventually(
      () =>
        query(
          env,
          'ato-workflows.db',
          'SELECT status,spec_digest,state_json FROM workflows WHERE id=?',
          receipt.task_id,
        )[0],
      (row) => terminal(row?.status),
      'local parent',
      45000,
    );
  });
  const status = ato(env, binary, ['status', receipt.task_id, '--check-history']);
  assert.equal(status.status, 'completed', JSON.stringify(status));
  assert.equal(checkpoint.status, 'completed');
  assert.equal(checkpoint.spec_digest, preview.spec_sha256);
  const records = JSON.parse(checkpoint.state_json).nodes;
  const members = [...status.children, status.final_acceptance].map((m) =>
    witness(env, m, records[m.child_key]),
  );
  members.forEach(verify);
  return {
    fixture: 'prepared',
    node_journals: Object.keys(instances),
    local_parent: 'completed',
    host_check_receipts: members.map((w) => w.checks[0].receipt_id),
    members,
  };
}
async function request(port, path, token, body) {
  const response = await fetch('http://127.0.0.1:' + port + path, {
    method: body ? 'POST' : 'GET',
    body: JSON.stringify(body),
    headers: { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' },
    signal: AbortSignal.timeout(2000),
  });
  return {
    status: response.status,
    data: response.headers.get('content-type')?.startsWith('application/json')
      ? await response.json()
      : null,
  };
}
async function health(child, port, path, token, body) {
  return eventually(
    async () => {
      assert(child.exitCode === null && child.signalCode === null, 'role exited before becoming ready');
      try {
        return await request(port, path, token, body);
      } catch (e) {
        if (e.cause?.code === 'ECONNREFUSED' || e.name === 'TimeoutError') return null;
        throw e;
      }
    },
    (r) => r?.status === 200 && r.data?.ok,
    path,
  );
}
async function cluster(root, binary, previous, pg, ports, { env, hosts, instances, config, base }) {
  const cli = (exe, action, args = [], error) =>
    ato(env, exe, ['cluster', action, '--config', config, ...args], error);
  const sql = (input) =>
    run(
      env,
      join(pg, 'psql'),
      ['-XAt', '-v', 'ON_ERROR_STOP=1', '-h', root, '-p', '55432', '-U', 'fixture', '-d', 'postgres'],
      { input },
    );
  async function roles(cleanup, exe, phase) {
    const runtimes = {};
    for (const [i, node] of nodes.entries()) {
      const host = hosts[node],
        port = ports[i],
        path = '/node/v2/rpc';
      cleanup.push(() => ato(host, exe, ['system', 'observer-stop']));
      const child = launch(
        cleanup,
        root,
        phase + '-' + node,
        exe,
        ['node', 'serve', '--config', join(root, node + '.json'), '--port', String(port)],
        host,
      );
      const wire = {
        protocol: 2,
        cluster_id: 'cutover',
        node_id: node,
        instance_id: instances[node],
        operation: 'health',
        arguments: {},
      };
      const token = env['ATO_CLUSTER_' + node.toUpperCase().replace('-', '_')];
      const { data } = await health(child, port, path, token, wire);
      assert.equal(data.protocol, 2);
      assert.equal(data.instance_id, instances[node]);
      const { PID, Birth } = data.data.Runtime.Process;
      assert.equal(PID, child.pid);
      assert(Birth);
      runtimes[node] = { pid: PID, birth: Birth, instance_id: instances[node] };
      assert.equal((await request(port, '/node/v1/rpc', token, wire)).status, 404);
      for (const [mutation, code] of [
        [{ protocol: 1 }, 'UNSUPPORTED_VERSION'],
        [{ instance_id: 'other' }, 'NODE_IDENTITY_MISMATCH'],
      ]) {
        assert.equal(
          (await request(port, path, token, { ...wire, ...mutation })).data.error.code,
          code,
        );
      }
    }
    assert.equal(
      sql(
        "SELECT count(*) FROM ato_cluster.nodes WHERE capabilities->>'protocol'='2' AND heartbeat > clock_timestamp()-interval '20 seconds'",
      ),
      '2',
    );
    assert.deepEqual(
      cli(exe, 'nodes')
        .nodes.filter((n) => n.ready)
        .map((n) => n.node_id)
        .sort(),
      nodes,
    );
    const api = launch(
      cleanup,
      root,
      phase + '-api',
      exe,
      ['cluster', 'serve', '--config', config, '--port', String(ports[2])],
      env,
    );
    await health(api, ports[2], '/health', env.ATO_SERVER_TOKEN_FIXTURE);
    return runtimes;
  }
  return scope(async (cleanup) => {
    const fixture = join(root, 'pg-fixture');
    run(process.env, 'go', ['build', '-o', fixture, './scripts/pg-fixture'], { cwd: project });
    const child = launch(
      cleanup,
      root,
      'pg-fixture',
      fixture,
      ['--root', root, '--pg-bin', pg],
      env,
      true,
    );
    const lines = createInterface({ input: child.stdout });
    try {
      const first = await lines[Symbol.asyncIterator]().next();
      assert.equal(first.value, 'ready', 'PostgreSQL fixture startup failed');
    } finally {
      lines.close();
    }
    cli(binary, 'init');
    cli(binary, 'project-migrate', ['--confirm']);
    cli(binary, 'runtime-drain', ['--mode', 'drain', '--request-id', 'initial-drain']);
    await scope((cleanup) => roles(cleanup, binary, 'first'));
    await scope((cleanup) => roles(cleanup, previous, 'backout'));
    const spec = write(join(root, 'parent.json'), {
      schema_version: 1,
      repo: 'demo',
      base_ref: base,
      worker_contract: worker('Check the integrated fixture files.', nodes),
      max_parallel: 1,
      integration_node_id: nodes[0],
      final_node_id: nodes[1],
      children: nodes.map((n, i) => ({
        child_key: n,
        execution_node_id: n,
        depends_on: nodes.slice(0, i),
        worker_contract: worker('Create ' + n + '.txt.', [n]),
      })),
    });
    const submit = ['--repo', 'demo', '--spec', spec, '--request-id', 'cutover-parent'];
    let receipt, members;
    await scope(async (active) => {
      const runtimes = await roles(active, binary, 'forward');
      const preview = cli(binary, 'validate', ['--repo', 'demo', '--spec', spec]);
      assert(preview.valid && preview.role === 'parent' && preview.base_commit === base);
      cli(binary, 'submit', submit, 'RUNTIME_DRAINING');
      cli(binary, 'runtime-drain', ['--mode', 'open', '--request-id', 'cutover-open']);
      receipt = cli(binary, 'submit', submit);
      launch(active, root, 'scheduler', binary, ['cluster', 'scheduler', '--config', config], env);
      await eventually(
        () => sql("SELECT state->>'status' FROM ato_cluster.workflows"),
        terminal,
        'cluster parent',
        90000,
      );
      const status = cli(binary, 'status', ['--task-id', receipt.task_id]);
      assert.equal(status.status, 'completed', JSON.stringify(status));
      assert.deepEqual(status.children.map((c) => c.execution_node_id).sort(), nodes);
      assert.equal(status.final_acceptance.execution_node_id, nodes[1]);
      assert(status.final_acceptance.run_id);
      const records = JSON.parse(sql('SELECT state FROM ato_cluster.workflows')).nodes;
      members = [...status.children, status.final_acceptance].map((m) =>
        witness(hosts[m.execution_node_id], m, records[m.child_key], runtimes[m.execution_node_id]),
      );
      members.forEach(verify);
      cli(binary, 'runtime-drain', ['--mode', 'drain', '--request-id', 'cutover-drain']);
      await eventually(
        () => sql('SELECT count(*) FROM ato_cluster.workflows WHERE lease_until > clock_timestamp()'),
        (n) => n === '0',
        'lease release',
      );
    });
    assert.deepEqual(cli(binary, 'submit', submit), receipt);
    for (const node of nodes) assert.equal(instance(hosts[node]), instances[node]);
    return {
      cutover: 'passed',
      node_protocol: 2,
      node_instances_preserved: 2,
      previous_go_backout: 'passed',
      parent_task_id: receipt.task_id,
      host_check_receipts: Object.fromEntries(members.map((w) => [w.task_id, w.checks[0].receipt_id])),
      members,
    };
  });
}
async function main() {
  const { values: args } = parseArgs({
    options: {
      ato: { type: 'string' },
      'previous-ato': { type: 'string' },
      'pg-bin': { type: 'string' },
      'prepare-only': { type: 'boolean' },
    },
  });
  const binary = fs.realpathSync(args.ato);
  const previous = args['previous-ato'] && fs.realpathSync(args['previous-ato']);
  const pg = args['pg-bin'] && fs.realpathSync(args['pg-bin']);
  assert(args['prepare-only'] || (previous && pg), '--previous-ato and --pg-bin required');
  if (previous) {
    const a = fs.statSync(binary),
      b = fs.statSync(previous);
    assert(a.dev !== b.dev || a.ino !== b.ino, 'Use distinct candidate and previous executables');
  }
  process.umask(0o077);
  const root = fs.realpathSync(fs.mkdtempSync('/tmp/ato-v2-'));
  try {
    const addresses = args['prepare-only'] ? [37800, 37801, 37802] : await fixturePorts(root);
    const fixture = prepare(root, binary, addresses);
    const report = args['prepare-only']
      ? await localParent(root, binary, fixture)
      : await cluster(root, binary, previous, pg, addresses, fixture);
    console.log(JSON.stringify(report));
  } finally {
    if (
      fs.existsSync(join(root, 'preserve-fixture')) ||
      fs.existsSync(join(root, 'pg/postmaster.pid'))
    ) {
      throw Error('PostgreSQL cleanup requires inspection. Fixture preserved at ' + root);
    }
    fs.rmSync(root, { recursive: true, force: true });
  }
}
main().catch((e) => {
  console.error(e);
  process.exitCode = 1;
});
