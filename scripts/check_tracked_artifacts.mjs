import { execFileSync, spawnSync } from 'node:child_process';

// Match runtime layouts and credential paths. Compatibility fixtures under
// testdata/compat/provider use their own filenames and remain trackable.
const rules = [
  ['task state', [
    /(?:^|\/)(?:\.ato|\.local\/share\/ato|\.codex\/tasks)(?:\/|$)/i,
    /^(?:tasks(?:-workflows|-collaboration)?\.db|v2\/ato(?:-workflows|-collaboration|-requests)?\.db|(?:v2\/)?transport-requests\.db|v2\/cluster-node\/node-journal\.db)(?:-(?:wal|shm|journal))?$/i,
  ]],
  ['native conversation history', [
    /(?:^|\/)\.codex\/(?:sessions|archived_sessions)(?:\/|$)/i,
    /(?:^|\/)\.codex\/(?:history\.jsonl|state_\d+\.sqlite(?:-(?:wal|shm|journal))?)$/i,
    /(?:^|\/)\.claude\/(?:history\.jsonl|projects\/[^/]+\/(?:[^/]+\/)*[^/]+\.jsonl)$/i,
    /(?:^|\/)\.cursor\/(?:chats|projects\/[^/]+\/agent-transcripts)(?:\/|$)/i,
    /(?:^|\/)\.pi\/agent\/sessions(?:\/|$)/i,
  ]],
  ['credentials', [
    /(?:^|\/)\.env(?:\.(?:development|production|staging|test))?(?:\.local)?$/i,
    /(?:^|\/)(?:\.codex\/auth\.json|\.claude\/\.credentials\.json|\.pi\/agent\/(?:auth|models)\.json)$/i,
    /(?:^|\/)(?:\.aws\/credentials|\.ssh\/id_(?:rsa|dsa|ecdsa|ed25519)(?:_sk)?|\.git-credentials|\.netrc)$/i,
  ]],
  ['operator evidence', [
    /(?:^|\/)(?:\.verification|\.smoke|operator-evidence)(?:\/|$)/i,
  ]],
];

function checkTrackedArtifacts() {
  let tracked;
  try {
    // Read the full index even when invoked below the repository root. NUL
    // separators preserve paths containing whitespace or newlines.
    tracked = execFileSync('git', ['ls-files', '--cached', '--full-name', '-z', '--', ':/'], {
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'pipe'],
    });
  } catch {
    console.error('Unable to list tracked artifacts. Run this check inside a Git checkout.');
    return 2;
  }

  let status = 0;
  for (const path of new Set(tracked.split('\0'))) {
    const rule = rules.find(([, patterns]) => patterns.some(pattern => pattern.test(path)));
    if (rule) {
      console.error(`Forbidden tracked ${rule[0]}: ${JSON.stringify(path)}`);
      status = 1;
    }
  }
  const keys = spawnSync('git', ['grep', '--cached', '--full-name', '-IlzE', '-e',
    '^-----BEGIN ((OPENSSH |ENCRYPTED |RSA |DSA |EC )?PRIVATE KEY|PGP PRIVATE KEY BLOCK)-----', '--', ':/'],
    { encoding: 'utf8' });
  if (keys.error || (keys.status !== 0 && keys.status !== 1)) {
    console.error('Unable to inspect staged blobs for private keys.');
    return 2;
  }
  for (const path of keys.stdout.split('\0').filter(Boolean)) {
    console.error(`Forbidden tracked private key: ${JSON.stringify(path)}`);
    status = 1;
  }
  const domains = spawnSync('git', ['grep', '--cached', '--full-name', '-IlziE', '-e',
    'aias[.]eu[.]org', '--', ':/', ':(exclude,glob)**/*.md', ':(exclude,glob)**/*.rst'],
    { encoding: 'utf8' });
  if (domains.error || (domains.status !== 0 && domains.status !== 1)) {
    console.error('Unable to inspect staged blobs for personal deployment domains.');
    return 2;
  }
  for (const path of domains.stdout.split('\0').filter(Boolean)) {
    console.error(`Forbidden tracked personal deployment domain: ${JSON.stringify(path)}`);
    status = 1;
  }
  return status;
}

process.exitCode = checkTrackedArtifacts();
