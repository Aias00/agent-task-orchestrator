import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { test } from 'node:test';

const script = fileURLToPath(new URL('./check_tracked_artifacts.mjs', import.meta.url));

function fixture(t) {
  const root = mkdtempSync(join(tmpdir(), 'ato-tracked-artifacts-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const env = {
    PATH: process.env.PATH,
    HOME: join(root, 'home'),
    ATO_HOME: join(root, 'ato'),
    CODEX_HOME: join(root, 'codex'),
    GIT_CONFIG_NOSYSTEM: '1',
    GIT_CONFIG_GLOBAL: '/dev/null',
  };
  const cwd = join(root, 'repo');
  for (const dir of [cwd, env.HOME, env.ATO_HOME, env.CODEX_HOME]) mkdirSync(dir);
  const git = (...args) => execFileSync('git', args, { cwd, env, stdio: 'pipe' });
  const write = (path, content = 'synthetic fixture\n') => {
    const file = join(cwd, path);
    mkdirSync(dirname(file), { recursive: true });
    writeFileSync(file, content);
  };
  const check = (dir = cwd) => spawnSync(process.execPath, [script], {
    cwd: dir, env, encoding: 'utf8',
  });
  return { cwd, git, write, check };
}

test('rejects force-added runtime artifacts and reports only their tracked paths', t => {
  const { cwd, git, write, check } = fixture(t);
  git('init', '--quiet', '--template=');
  write('.gitignore', '.codex/\n.ato/\n.verification/\n.env.*\n');
  const cases = [
    ['task state', '.codex/tasks/task-example/result.json'],
    ['task state', 'backup/.ato/v2/ato.db'],
    ['task state', '.local/share/ato/v2/runtime/run-example/stdout.jsonl'],
    ['task state', 'tasks-workflows.db-wal'],
    ['task state', 'v2/ato.db'],
    ['task state', 'v2/cluster-node/node-journal.db-shm'],
    ['native conversation history', '.codex/sessions/2026/12/05/rollout-synthetic.jsonl'],
    ['native conversation history', 'backup/.codex/archived_sessions/rollout-synthetic.jsonl'],
    ['native conversation history', '.codex/history.jsonl'],
    ['native conversation history', '.codex/state_5.sqlite-shm'],
    ['native conversation history', '.claude/projects/example/session/subagents/agent.jsonl'],
    ['native conversation history', '.cursor/projects/example/agent-transcripts/session.jsonl'],
    ['native conversation history', '.pi/agent/sessions/project/session.jsonl'],
    ['credentials', '.env'],
    ['credentials', 'deployment/.env.production.local'],
    ['credentials', '.codex/auth.json'],
    ['credentials', '.pi/agent/auth.json'],
    ['credentials', '.aws/credentials'],
    ['credentials', '.ssh/id_ed25519'],
    ['operator evidence', '.verification/run example/raw\nrecord.jsonl'],
    ['operator evidence', '.smoke/run/receipt.json'],
    ['operator evidence', 'backup/operator-evidence/receipt.json'],
  ];
  for (const [, path] of cases) write(path);
  git('add', '-f', '--', '.gitignore', ...cases.map(([, path]) => path));
  rmSync(join(cwd, '.codex/auth.json'));

  const result = check(join(cwd, 'backup'));
  assert.equal(result.status, 1, result.error?.message);
  assert.equal(result.stdout, '');
  assert.deepEqual(result.stderr.trimEnd().split('\n').sort(), cases.map(([kind, path]) =>
    `Forbidden tracked ${kind}: ${JSON.stringify(path)}`).sort());
});

test('allows fixture paths and skips ignored or untracked artifacts', t => {
  const { git, write, check } = fixture(t);
  git('init', '--quiet', '--template=');
  write('.gitignore', '.codex/\n');
  write('.codex/auth.json');
  write('operator-evidence/untracked.json');
  const allowed = [
    'testdata/compat/provider/claude.jsonl',
    'testdata/compat/provider/cursor.jsonl',
    'testdata/compat/provider/dsh.jsonl',
    'testdata/compat/provider/pi.jsonl',
    'testdata/fixtures/codex_native_rpc.cjs',
    'tests/fixtures/auth.json',
    'tests/fixtures/credentials',
    'tests/fixtures/tasks.db',
    'tests/fixtures/example.key',
    'tests/fixtures/example.pem',
    'tests/fixtures/.env.example',
    'tests/fixtures/.ssh/id_ed25519.pub',
    '.codex/config.toml',
    '.claude/commands/example.md',
    'docs/operator-evidence.md',
    'docs/lobehub-reference/evidence.md',
  ];
  for (const path of allowed) write(path);
  git('add', '-f', '--', '.gitignore', ...allowed);

  const result = check();
  assert.equal(result.status, 0, result.error?.message ?? result.stderr);
  assert.equal(result.stderr, '');

  const lookalike = 'tests/fixtures/.codex/auth.json';
  write(lookalike);
  git('add', '-f', '--', lookalike);
  const rejected = check();
  assert.equal(rejected.status, 1, rejected.error?.message);
  assert.equal(rejected.stderr, `Forbidden tracked credentials: ${JSON.stringify(lookalike)}\n`);
});

test('fails closed when Git cannot list the index', t => {
  const result = fixture(t).check();
  assert.equal(result.status, 2, result.error?.message);
  assert.match(result.stderr, /Unable to list tracked artifacts/);
});

test('detects a private key in the index under an ordinary filename', t => {
  const { cwd, git, write, check } = fixture(t);
  git('init', '--quiet', '--template=');
  write('notes/example.txt', ['-----BEGIN OPENSSH PRIVATE KEY-----', 'synthetic body'].join('\n'));
  git('add', '--', 'notes/example.txt');
  write('notes/example.txt', 'working tree is clean of private material');
  const result = check(join(cwd, 'notes'));
  assert.equal(result.status, 1);
  assert.equal(result.stderr, 'Forbidden tracked private key: "notes/example.txt"\n');
});


test('rejects personal deployment domains from staged source, allowing documentation', t => {
  const { cwd, git, write, check } = fixture(t);
  git('init', '--quiet', '--template=');
  const domain = ['aias', 'eu', 'org'].join('.');
  write('README.md', domain);
  write('docs/deployment.md', domain);
  write('src/example.js', 'https://app.' + domain);
  git('add', '.');
  write('src/example.js', 'clean working copy');
  const result = check();
  assert.equal(result.status, 1);
  assert.equal(result.stderr.trim(), 'Forbidden tracked personal deployment domain: "src/example.js"');
  assert.equal(result.stdout, '');
  git('add', 'src/example.js');
  assert.equal(check().status, 0);
});
