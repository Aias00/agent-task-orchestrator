CREATE TABLE IF NOT EXISTS tasks (
  id TEXT PRIMARY KEY,
  repo_root TEXT NOT NULL,
  repo_key TEXT NOT NULL,
  base_commit TEXT NOT NULL,
  branch TEXT NOT NULL,
  worktree_path TEXT,
  worktree_state TEXT NOT NULL DEFAULT 'present',
  spec_json TEXT NOT NULL,
  spec_sha256 TEXT NOT NULL,
  spec_timeout_source TEXT,
  origin_kind TEXT NOT NULL DEFAULT 'cli',
  origin_session_id TEXT,
  status TEXT NOT NULL,
  reason TEXT,
  stop_requested INTEGER NOT NULL DEFAULT 0,
  revision INTEGER NOT NULL DEFAULT 1,
  active_run_id TEXT,
  product_json TEXT,
  acceptance_json TEXT,
  stage_json TEXT,
  next_step TEXT,
  reviewer_json TEXT,
  reviewer_sources_json TEXT,
  created_at REAL NOT NULL,
  updated_at REAL NOT NULL,
  delivery_json TEXT
);

CREATE TABLE IF NOT EXISTS runs (
  id TEXT PRIMARY KEY,
  task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  kind TEXT NOT NULL,
  phase TEXT NOT NULL,
  pid INTEGER,
  pid_identity TEXT,
  child_pid INTEGER,
  child_pid_identity TEXT,
  outcome TEXT,
  error_code TEXT,
  timeout_seconds INTEGER,
  timeout_source TEXT,
  worker_timed_out INTEGER,
  created_at REAL NOT NULL,
  settled_at REAL
);

CREATE TABLE IF NOT EXISTS checks (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  run_id TEXT NOT NULL,
  criterion_id TEXT NOT NULL,
  state TEXT NOT NULL,
  receipt_id TEXT NOT NULL,
  output_excerpt TEXT NOT NULL DEFAULT '',
  attempt INTEGER,
  diagnostic_json TEXT,
  product_id TEXT,
  base_commit TEXT,
  created_at REAL NOT NULL
);

CREATE TABLE IF NOT EXISTS reviews (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  run_id TEXT NOT NULL,
  round INTEGER NOT NULL,
  reviewer_kind TEXT NOT NULL,
  verdict TEXT NOT NULL,
  verdict_json TEXT NOT NULL,
  product_id TEXT,
  reviewer_sha256 TEXT,
  session_id TEXT,
  created_at REAL NOT NULL
);

CREATE TABLE IF NOT EXISTS review_groups (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  run_id TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
  round INTEGER NOT NULL,
  product_id TEXT NOT NULL,
  product_fingerprint TEXT NOT NULL,
  config_sha256 TEXT NOT NULL,
  policy TEXT NOT NULL CHECK(policy = 'all'),
  state TEXT NOT NULL DEFAULT 'running',
  verdict_json TEXT,
  error TEXT,
  created_at REAL NOT NULL,
  finished_at REAL,
  cross_review INTEGER NOT NULL DEFAULT 0 CHECK(cross_review IN (0,1)),
  UNIQUE(run_id, round)
);
CREATE INDEX IF NOT EXISTS idx_review_groups_task ON review_groups(task_id, id);
CREATE TABLE IF NOT EXISTS review_members (
  group_id INTEGER NOT NULL REFERENCES review_groups(id) ON DELETE CASCADE,
  member_id TEXT NOT NULL,
  position INTEGER NOT NULL,
  config_sha256 TEXT NOT NULL,
  config_json TEXT NOT NULL,
  state TEXT NOT NULL DEFAULT 'pending',
  verdict_json TEXT,
  error TEXT,
  session_id TEXT,
  started_at REAL,
  finished_at REAL,
  PRIMARY KEY(group_id, member_id),
  UNIQUE(group_id, position)
);

CREATE TABLE IF NOT EXISTS acpx_reviews (
  request_id TEXT PRIMARY KEY,
  task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  run_id TEXT NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
  round INTEGER NOT NULL,
  bridge_json TEXT NOT NULL,
  launch_json TEXT,
  dispatch_json TEXT,
  receipt_json TEXT,
  cleanup TEXT NOT NULL DEFAULT 'pending',
  bridge_closed INTEGER NOT NULL DEFAULT 0,
  member_id TEXT NOT NULL DEFAULT '',
  UNIQUE (run_id, round, member_id)
);

CREATE INDEX IF NOT EXISTS idx_acpx_reviews_task ON acpx_reviews(task_id);

CREATE TABLE IF NOT EXISTS questions (
  id TEXT PRIMARY KEY,
  task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  kind TEXT NOT NULL,
  question TEXT NOT NULL,
  reason TEXT NOT NULL,
  continuation TEXT,
  purpose_ref TEXT,
  answer TEXT,
  state TEXT NOT NULL,
  created_at REAL NOT NULL,
  answered_at REAL
);

CREATE TABLE IF NOT EXISTS watchdog_state (
  task_id TEXT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
  revision INTEGER,
  run_id TEXT,
  status TEXT,
  sampled_at REAL,
  sample_error TEXT,
  diff_error TEXT,
  evidence_complete INTEGER NOT NULL DEFAULT 0,
  last_progress_at REAL,
  progress_hash TEXT,
  metrics_json TEXT,
  pending_json TEXT NOT NULL DEFAULT '{}'
);

CREATE TABLE IF NOT EXISTS watchdog_alerts (
  id TEXT PRIMARY KEY,
  task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  run_id TEXT,
  code TEXT NOT NULL,
  state TEXT NOT NULL,
  evidence_json TEXT NOT NULL,
  first_seen REAL NOT NULL,
  last_seen REAL NOT NULL,
  resolved_at REAL,
  notification_state TEXT NOT NULL DEFAULT 'pending',
  notification_error TEXT
);

CREATE TABLE IF NOT EXISTS notifications (
  id TEXT PRIMARY KEY,
  dedupe_key TEXT UNIQUE NOT NULL,
  task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  kind TEXT NOT NULL,
  target_session TEXT,
  body TEXT NOT NULL,
  state TEXT NOT NULL,
  receipt_id TEXT,
  error TEXT,
  created_at REAL NOT NULL,
  updated_at REAL NOT NULL,
  delivery_json TEXT
);

CREATE TABLE IF NOT EXISTS events (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  run_id TEXT,
  kind TEXT NOT NULL,
  detail_json TEXT NOT NULL,
  created_at REAL NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_tasks_repo_updated ON tasks(repo_key, updated_at DESC, id);
CREATE INDEX IF NOT EXISTS idx_runs_task ON runs(task_id, created_at);
CREATE INDEX IF NOT EXISTS idx_checks_task ON checks(task_id, run_id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_checks_attempt ON checks(task_id,run_id,attempt,criterion_id) WHERE attempt IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_reviews_task ON reviews(task_id, run_id);
CREATE INDEX IF NOT EXISTS idx_questions_task ON questions(task_id, state);
CREATE INDEX IF NOT EXISTS idx_alerts_task ON watchdog_alerts(task_id, state);
CREATE INDEX IF NOT EXISTS idx_notifications_state ON notifications(state, created_at);
CREATE INDEX IF NOT EXISTS idx_notifications_task ON notifications(task_id);
CREATE INDEX IF NOT EXISTS idx_events_task ON events(task_id, id);
CREATE INDEX IF NOT EXISTS idx_events_task_kind ON events(task_id, kind, id);
