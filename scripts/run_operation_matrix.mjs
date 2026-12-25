// Execute the exact test selectors recorded in the operation matrix.
import { spawnSync, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { parseArgs } from 'node:util';
import { fileURLToPath } from 'node:url';
import net from 'node:net';

const root = fileURLToPath(new URL('../', import.meta.url));
const matrix = path.join(root, 'docs/go/operation-matrix.json');
const { values: opts } = parseArgs({
  options: {
    only: { type: 'string', multiple: true },
    plan: { type: 'boolean' },
    preflight: { type: 'boolean' },
    'postgres-bin': { type: 'string' },
    log: { type: 'string' },
    record: { type: 'string' },
  },
});
if (opts.preflight && opts.plan) throw Error('Choose --preflight or --plan');
const document = JSON.parse(fs.readFileSync(matrix));
const all = new Map(document.operations.map((row) => [row.operation, row]));
if (all.size !== 133 || all.size !== document.operations.length)
  throw Error('Expected 133 unique operation rows');
const selected = [...new Set(opts.only ?? all.keys())];
const groups = new Map(),
  suites = new Set();
for (const [name, row] of all) {
  const { validation: v } = row;
  if (row.implementation === 'retired' || v.status === 'retired') {
    if (Object.keys(v.cases ?? {}).length || Object.keys(v.results ?? {}).length || Object.keys(v.differences ?? {}).length)
      throw Error('Retired operation has active validation cases: ' + name);
    continue;
  }
  const cases = Object.keys(v.cases);
  if (!cases.length && !v.pending) throw Error('No assertions or pending evidence for ' + name);
  for (const key of [...Object.keys(v.results ?? {}), ...Object.keys(v.differences ?? {})]) {
    if (!cases.includes(key)) throw Error('Unmapped case ' + key);
  }
  for (const key of cases) {
    const match = /^(go|go_pg):(\.\/(?:internal|cmd)\/[a-z0-9_/]+)#(Test\w+(?:\/[\w.-]+)*)$/.exec(key);
    if (!match) throw Error('Invalid selector ' + key);
    if (!selected.includes(name)) continue;
    const [, suite, pkg, test] = match,
      parent = test.split('/').slice(0, -1).join('/');
    suites.add(suite);
    const id = [suite, pkg, parent].join(':');
    if (!groups.has(id)) groups.set(id, { suite, pkg, tests: new Map() });
    groups.get(id).tests.set(key, test);
  }
}
for (const name of selected) if (!all.has(name)) throw Error('Unknown operation ' + name);
const json = (data) => JSON.stringify(data, null, 2);
if (opts.plan) {
  const plan = Object.fromEntries(selected.map((n) => [n, all.get(n).validation]));
  await new Promise((resolve, reject) =>
    process.stdout.write(json(plan) + '\n', (err) => (err ? reject(err) : resolve())),
  );
  process.exit(0);
}

const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'ato-matrix-'));
let log;
try {
  const env = {};
  for (const k of [
    'PATH',
    'CC',
    'CXX',
    'CGO_ENABLED',
    'SDKROOT',
    'DEVELOPER_DIR',
    'ATO_TEST_SOCKET_DIR',
  ]) {
    if (process.env[k]) env[k] = process.env[k];
  }
  const goEnv = spawnSync('go', ['env', '-json', 'GOROOT', 'GOCACHE', 'GOMODCACHE', 'GOTMPDIR'], {
    cwd: root,
    encoding: 'utf8',
  });
  const toolchainError =
    goEnv.error?.message ??
    (goEnv.status === 0 ? null : goEnv.stderr.trim() || 'Unable to determine Go build paths');
  if (!toolchainError) {
    Object.assign(env, JSON.parse(goEnv.stdout));
    // Pin the toolchain selected by go.mod before isolating the test homes.
    env.PATH = path.join(env.GOROOT, 'bin') + path.delimiter + env.PATH;
  }
  for (const k of ['HOME', 'ATO_HOME', 'CODEX_HOME', 'TMPDIR']) {
    env[k] = path.join(tmp, k);
    fs.mkdirSync(env[k], { mode: 0o700 });
  }
  Object.assign(env, {
    GOENV: 'off',
    GOWORK: 'off',
    GOTOOLCHAIN: 'local',
    GOPROXY: 'off',
    GOSUMDB: 'off',
    GOFLAGS: '-mod=readonly',
    XCRUN_NOCACHE: '1',
    GIT_CONFIG_NOSYSTEM: '1',
    GIT_CONFIG_GLOBAL: '/dev/null',
    GIT_TERMINAL_PROMPT: '0',
    ATO_INTEGRATION_GIT: '1',
    LC_ALL: 'C',
  });
  const pg = opts['postgres-bin'] && path.resolve(opts['postgres-bin']);
  if (pg) env.PATH = pg + path.delimiter + env.PATH;
  const reasons = {};
  for (const suite of suites) {
    reasons[suite] = toolchainError;
    if (toolchainError) continue;
    if (suite !== 'go_pg') continue;
    try {
      if (!pg) throw Error('Pass --postgres-bin to authorize a disposable PostgreSQL fixture');
      for (const name of ['initdb', 'pg_ctl', 'createdb', 'postgres', 'pg_isready'])
        fs.accessSync(path.join(pg, name), fs.constants.X_OK);
      const dir = fs.mkdtempSync('/tmp/ato-mx-');
      try {
        const server = net.createServer();
        await new Promise((resolve, reject) =>
          server.once('error', reject).listen(path.join(dir, '.s.PGSQL.55432'), resolve),
        );
        await new Promise((resolve) => server.close(resolve));
      } finally {
        fs.rmSync(dir, { recursive: true, force: true });
      }
      execFileSync('go', ['run', './scripts/pg-fixture', '--check'], {
        cwd: root,
        env,
        stdio: ['ignore', 'pipe', 'pipe'],
      });
    } catch (e) {
      reasons[suite] = e.message;
    }
  }
  if (opts.preflight) {
    console.log(json(reasons));
    process.exitCode = Object.values(reasons).some(Boolean) ? 1 : 0;
  } else {
    const mod = fs.readFileSync(path.join(root, 'go.mod'), 'utf8').split('\n')[0].slice(7);
    log = opts.log ? fs.openSync(opts.log, 'w') : 2;
    const results = new Map();
    for (const { suite, pkg, tests } of groups.values()) {
      if (reasons[suite]) {
        for (const k of tests.keys()) results.set(k, { status: 'blocked', reason: reasons[suite] });
        continue;
      }
      const parts = [...tests.values()].map((n) => n.split('/'));
      const pattern = parts[0]
        .map(
          (_, i) =>
            '^(?:' + [...new Set(parts.map((p) => p[i].replaceAll('.', '\\.')))].join('|') + ')$',
        )
        .join('/');
      const args = ['test', '-json', '-count=1', '-timeout=3m', '-run', pattern, pkg];
      const proc = spawnSync('go', args, {
        cwd: root,
        env: suite === 'go_pg' ? { ...env, ATO_INTEGRATION_POSTGRES: '1' } : env,
        encoding: 'utf8',
        maxBuffer: 128 << 20,
      });
      if (proc.error) throw proc.error;
      fs.writeSync(log, '# ' + JSON.stringify(args) + '\n' + proc.stdout + proc.stderr);
      const outcomes = new Map();
      for (const line of proc.stdout.trimEnd().split('\n')) {
        if (!line) continue;
        let e;
        try {
          e = JSON.parse(line);
        } catch {
          continue;
        }
        if (e?.Package === mod + pkg.slice(1) && e.Test && ['pass', 'fail', 'skip'].includes(e.Action))
          outcomes.set(e.Test, e.Action);
      }
      for (const [key, name] of tests) {
        let status = outcomes.get(name) ?? 'missing';
        if (
          status === 'pass' &&
          [...outcomes].some(([n, s]) => n.startsWith(name + '/') && s === 'skip')
        )
          status = 'skip';
        if (status === 'pass' && proc.status !== 0 && ![...outcomes.values()].includes('fail'))
          status = 'fail';
        results.set(key, { status });
      }
    }
    const report = {};
    for (const name of selected) {
      const v = all.get(name).validation;
      if (all.get(name).implementation === 'retired' || v.status === 'retired') {
        report[name] = { status: 'retired', command: v.command, results: {}, pending: v.pending };
        continue;
      }
      const measured = Object.fromEntries(Object.keys(v.cases).map((k) => [k, results.get(k)]));
      const states = Object.values(measured).map((r) => r.status);
      let status = 'checked';
      if (states.includes('fail') || states.includes('missing')) status = 'failed';
      else if (!states.includes('pass')) status = 'blocked';
      else if (Object.keys(v.differences ?? {}).some((k) => measured[k].status === 'pass'))
        status = 'divergent';
      else if (v.pending || states.some((s) => s !== 'pass')) status = 'partial';
      report[name] = {
        status,
        command: v.command,
        results: measured,
        pending: v.pending,
        differences: v.differences,
      };
      if (opts.record) Object.assign(v, { status, tested_baseline: opts.record, results: measured });
    }
    if (opts.record) {
      const dir = fs.mkdtempSync(path.join(path.dirname(matrix), '.operation-matrix-'));
      try {
        const temp = path.join(dir, 'matrix');
        fs.writeFileSync(temp, json(document) + '\n', { mode: fs.statSync(matrix).mode });
        fs.renameSync(temp, matrix);
      } finally {
        fs.rmSync(dir, { recursive: true, force: true });
      }
    }
    console.log(json(report));
    if (Object.values(report).some((r) => r.status === 'failed')) process.exitCode = 1;
  }
} finally {
  if (log !== undefined && log !== 2) fs.closeSync(log);
  fs.rmSync(tmp, { recursive: true, force: true, maxRetries: 5 });
}
