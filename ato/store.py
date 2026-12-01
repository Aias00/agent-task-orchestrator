"""Single-source-of-truth SQLite WAL store for ATO v2."""
from __future__ import annotations

from contextlib import closing, contextmanager, nullcontext
from functools import wraps
import fcntl
import json
import os
from pathlib import Path
import sqlite3
import time

from ato import config, host_git
from ato.spec import TaskError, canonical_json, new_id, require, require_id, sha256_bytes

SCHEMA_VERSION = 6
SQLITE_BUSY_TIMEOUT = 0.5
NOTICE_CLAIM_SECONDS = 60
_PARENT_EXCEPTION_KINDS = {"parent_task_blocked", "parent_task_waiting_input"}
_NOTICE_KINDS = {"completion", "failure", "question", "watchdog", "parent_task_completion", *_PARENT_EXCEPTION_KINDS}
_NOTICE_DISPOSITIONS = {"muted", "cancelled", "unsupported"}
_NOTICE_PUBLIC_ERRORS = {"DELIVERY_UNCONFIRMED", "LEGACY_DELIVERY_UNCONFIRMED",
                         "TASK_NOT_FOUND", "PARENT_TASK_NOT_COMPLETED", "PARENT_EXCEPTION_RESOLVED", "QUESTION_NOT_OPEN",
                         "WATCHDOG_RESOLVED"}
_NOTICE_PAYLOAD = ("id", "task_id", "kind", "dedupe_key", "target_session", "body")
_NOTICE_ORIGIN = ("origin_kind", "origin_session_id", "repo_root", "repo_key")
_NOTICE_QUARANTINE = """delivery_json = json_object('previous_state', state, 'previous_error', error,
                                                  'previous_updated_at', updated_at),
                         state = 'unknown', error = 'LEGACY_DELIVERY_UNCONFIRMED', receipt_id = NULL"""
_NOTICE_LEGACY_INSERT_DDL = f"""CREATE TRIGGER IF NOT EXISTS notifications_legacy_insert
    AFTER INSERT ON notifications WHEN NEW.delivery_json IS NULL AND NEW.state IN ('pending', 'claimed')
    BEGIN
        UPDATE notifications SET {_NOTICE_QUARANTINE} WHERE id = NEW.id;
    END"""

_REVIEW_RESPONSES_DDL = """
CREATE TABLE IF NOT EXISTS review_responses (
  group_id INTEGER NOT NULL,
  member_id TEXT NOT NULL,
  state TEXT NOT NULL DEFAULT 'pending',
  receipt_json TEXT,
  error TEXT,
  session_id TEXT,
  started_at REAL,
  finished_at REAL,
  PRIMARY KEY(group_id, member_id),
  FOREIGN KEY(group_id, member_id) REFERENCES review_members(group_id, member_id) ON DELETE CASCADE
)
"""

_DDL = """
PRAGMA foreign_keys = ON;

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
  updated_at REAL NOT NULL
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
  updated_at REAL NOT NULL
);

CREATE TABLE IF NOT EXISTS events (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  run_id TEXT,
  kind TEXT NOT NULL,
  detail_json TEXT NOT NULL,
  created_at REAL NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_runs_task ON runs(task_id, created_at);
CREATE INDEX IF NOT EXISTS idx_checks_task ON checks(task_id, run_id);
CREATE INDEX IF NOT EXISTS idx_reviews_task ON reviews(task_id, run_id);
CREATE INDEX IF NOT EXISTS idx_questions_task ON questions(task_id, state);
CREATE INDEX IF NOT EXISTS idx_alerts_task ON watchdog_alerts(task_id, state);
CREATE INDEX IF NOT EXISTS idx_notifications_state ON notifications(state, created_at);
CREATE INDEX IF NOT EXISTS idx_events_task ON events(task_id, id);
"""


_ACPX_UNRESOLVED = "(bridge_closed = 0 OR (dispatch_json IS NOT NULL AND receipt_json IS NULL) OR json_extract(receipt_json, '$.delivery') = 'unknown')"


def _is_busy(exc: sqlite3.Error) -> bool:
    code = (getattr(exc, "sqlite_errorcode", None) or 0) & 0xFF
    if code in (sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED):
        return True
    msg = str(exc).lower()
    return "locked" in msg or "busy" in msg


def _retry(fn):
    deadline = time.monotonic() + 5.0
    delay = 0.01
    while True:
        try:
            return fn()
        except sqlite3.Error as exc:
            if not _is_busy(exc) or time.monotonic() >= deadline:
                raise TaskError("BUSY" if _is_busy(exc) else "STATE_CORRUPT") from None
            time.sleep(min(delay, max(0.0, deadline - time.monotonic())))
            delay = min(delay * 2, 0.1)


def _retry_sqlite(method):
    @wraps(method)
    def call(*args, **kwargs):
        return _retry(lambda: method(*args, **kwargs))
    return call


class Store:
    """Thin ACID SQLite persistence layer for all ATO v2 state."""

    def __init__(self, db_file: Path | None = None, *, migrate_notifications: bool = False):
        self.db_file = Path(db_file) if db_file is not None else config.db_path()
        with self._notification_maintenance() if migrate_notifications else nullcontext():
            self._init_schema(migrate_notifications=migrate_notifications)

    def _connect(self, *, readonly: bool = False) -> sqlite3.Connection:
        if not readonly:
            config.ensure_private_dir(self.db_file.parent)
            con = sqlite3.connect(str(self.db_file), timeout=SQLITE_BUSY_TIMEOUT, isolation_level=None)
        else:
            con = sqlite3.connect(self.db_file.absolute().as_uri() + "?mode=ro", uri=True, timeout=SQLITE_BUSY_TIMEOUT, isolation_level=None)
        con.row_factory = sqlite3.Row
        con.execute("PRAGMA foreign_keys = ON")
        return con

    @contextmanager
    def _notification_maintenance(self):
        from ato import runtime_control

        path = config.observer_lock_path()
        config.ensure_private_dir(path.parent)
        with runtime_control.lock(self, exclusive=True), path.open("a+b") as stream:
            os.fchmod(stream.fileno(), 0o600)
            try:
                fcntl.flock(stream, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                raise TaskError("BUSY", detail="Stop the Observer before changing the notification schema.") from None
            yield

    @staticmethod
    def _quarantine_notifications(con, *, legacy_only: bool) -> None:
        legacy = " AND delivery_json IS NULL" if legacy_only else ""
        con.execute(f"""UPDATE notifications SET {_NOTICE_QUARANTINE}, updated_at = ?
                       WHERE state IN ('pending', 'claimed'){legacy}""", (time.time(),))

    def _init_schema(self, *, migrate_notifications: bool = False) -> None:
        def op():
            if self.db_file.exists():
                with closing(self._connect(readonly=True)) as con:
                    version = con.execute("PRAGMA user_version").fetchone()[0]
                require(version <= SCHEMA_VERSION, "STATE_CORRUPT")
                if version == SCHEMA_VERSION:
                    return
                require(version != 5 or migrate_notifications, "LOCAL_SCHEMA_MISMATCH")

            with closing(self._connect()) as con:
                con.execute("PRAGMA journal_mode = WAL")
                con.execute("PRAGMA synchronous = FULL" if migrate_notifications else "PRAGMA synchronous = NORMAL")
                # Serialize schema creation and migration, including the version check.
                con.execute("BEGIN IMMEDIATE")
                version = con.execute("PRAGMA user_version").fetchone()[0]
                require(version <= SCHEMA_VERSION, "STATE_CORRUPT")
                if version == SCHEMA_VERSION:
                    return
                require(version != 5 or migrate_notifications, "LOCAL_SCHEMA_MISMATCH")
                if migrate_notifications and version:
                    from ato import runtime_control
                    require(runtime_control.current(con)["draining"], "BUSY",
                            detail="Drain this task database before changing the notification schema.")
                for statement in _DDL.split(";"):
                    if statement.strip():
                        con.execute(statement)
                for table, additions in (
                    ("tasks", (("spec_timeout_source", "TEXT"), ("reviewer_sources_json", "TEXT"))),
                    ("runs", (("timeout_seconds", "INTEGER"), ("timeout_source", "TEXT"),
                              ("child_pid", "INTEGER"), ("child_pid_identity", "TEXT"),
                              ("worker_timed_out", "INTEGER"))),
                    ("checks", (("attempt", "INTEGER"), ("diagnostic_json", "TEXT"),
                                ("product_id", "TEXT"), ("base_commit", "TEXT"))),
                    ("reviews", (("product_id", "TEXT"), ("reviewer_sha256", "TEXT"))),
                    ("review_groups", (("cross_review", "INTEGER NOT NULL DEFAULT 0 CHECK(cross_review IN (0, 1))"),)),
                    ("notifications", (("delivery_json", "TEXT"),)),
                ):
                    columns = {row["name"] for row in con.execute(f"PRAGMA table_info({table})")}
                    for name, sql_type in additions:
                        if name not in columns:
                            con.execute(f"ALTER TABLE {table} ADD COLUMN {name} {sql_type}")
                legacy = con.execute("""SELECT 1 FROM notifications WHERE delivery_json IS NULL
                                     AND state IN ('pending', 'claimed') LIMIT 1""").fetchone()
                if legacy:
                    require(migrate_notifications, "LOCAL_SCHEMA_MISMATCH")
                    self._quarantine_notifications(con, legacy_only=True)
                con.execute(_NOTICE_LEGACY_INSERT_DDL)
                con.execute(_REVIEW_RESPONSES_DDL)
                # Rebuild the old ACP uniqueness constraint atomically. No live DB
                # is opened by development tooling; this runs on a future Store open.
                if "member_id" not in {r["name"] for r in con.execute("PRAGMA table_info(acpx_reviews)")}:
                    con.execute("ALTER TABLE acpx_reviews RENAME TO acpx_reviews_legacy")
                    start = _DDL.index("CREATE TABLE IF NOT EXISTS acpx_reviews (")
                    end = _DDL.index(";", start)
                    con.execute(_DDL[start:end])
                    columns = [r["name"] for r in con.execute("PRAGMA table_info(acpx_reviews_legacy)")]
                    names = ", ".join(columns)
                    con.execute(f"INSERT INTO acpx_reviews ({names}, member_id) SELECT {names}, '' FROM acpx_reviews_legacy ORDER BY rowid")
                    con.execute("DROP TABLE acpx_reviews_legacy")
                    con.execute("CREATE INDEX idx_acpx_reviews_task ON acpx_reviews(task_id)")
                con.execute("""CREATE UNIQUE INDEX IF NOT EXISTS idx_checks_attempt
                               ON checks(task_id, run_id, attempt, criterion_id) WHERE attempt IS NOT NULL""")
                con.execute(f"PRAGMA user_version = {SCHEMA_VERSION}")
                con.execute("COMMIT")
                try:
                    os.chmod(self.db_file, 0o600)
                except OSError:
                    pass
        _retry(op)

    @_retry_sqlite
    def rollback_notification_schema(self) -> None:
        from ato import runtime_control

        with self._notification_maintenance(), self.tx(admission=True) as con:
            require(runtime_control.current(con)["draining"], "BUSY",
                    detail="Drain this task database before changing the notification schema.")
            self._quarantine_notifications(con, legacy_only=False)
            con.execute("DROP TRIGGER notifications_legacy_insert")
            # v5 ignores this additive column. Retain it to preserve delivery evidence.
            con.execute("PRAGMA user_version = 5")

    @contextmanager
    def tx(self, *, write: bool = True, admission: bool = False):
        with closing(self._connect(readonly=not write)) as con:
            if admission:
                con.execute("PRAGMA synchronous = FULL")
            with con:
                if write:
                    con.execute("BEGIN IMMEDIATE")
                    # An already-open writer must also respect an explicit rollback.
                    require(con.execute("PRAGMA user_version").fetchone()[0] == SCHEMA_VERSION,
                            "LOCAL_SCHEMA_MISMATCH")
                yield con

    def create_task(self, *, task_id: str, repo_root: str, repo_key: str, base_commit: str,
                    branch: str, worktree_path: str, spec_doc: dict, spec_sha256: str,
                    origin_kind: str, origin_session_id: str | None,
                    spec_timeout_source: str | None = None, reviewer_sources: dict | None = None) -> dict:
        now = time.time()
        def op():
            with self.tx(write=True) as con:
                con.execute(
                    """INSERT INTO tasks(id, repo_root, repo_key, base_commit, branch, worktree_path,
                       worktree_state, spec_json, spec_sha256, origin_kind, origin_session_id,
                       status, reason, stop_requested, revision, reviewer_json, created_at, updated_at,
                       spec_timeout_source, reviewer_sources_json)
                       VALUES (?, ?, ?, ?, ?, ?, 'present', ?, ?, ?, ?, 'queued', NULL, 0, 1, ?, ?, ?, ?, ?)""",
                    (task_id, repo_root, repo_key, base_commit, branch, worktree_path,
                     json.dumps(spec_doc, ensure_ascii=False), spec_sha256, origin_kind, origin_session_id,
                     json.dumps(spec_doc["reviewer"]) if spec_doc.get("reviewer") else None, now, now,
                     spec_timeout_source, json.dumps(reviewer_sources) if reviewer_sources else None),
                )
        _retry(op)
        return self.get_task(task_id)

    def get_task(self, task_id: str) -> dict:
        require_id(task_id, "task")
        def op():
            with self.tx(write=False) as con:
                row = con.execute("SELECT * FROM tasks WHERE id = ?", (task_id,)).fetchone()
                require(row is not None, "NOT_FOUND")
                return self._decode_task(row)
        return _retry(op)

    def _decode_task(self, row: sqlite3.Row) -> dict:
        d = dict(row)
        d["spec"] = json.loads(d.pop("spec_json"))
        d["product"] = json.loads(d["product_json"]) if d["product_json"] else None
        d["acceptance"] = json.loads(d["acceptance_json"]) if d["acceptance_json"] else None
        d["stage"] = json.loads(d["stage_json"]) if d["stage_json"] else None
        d["reviewer"] = json.loads(d["reviewer_json"]) if d["reviewer_json"] else None
        d["reviewer_sources"] = json.loads(d.pop("reviewer_sources_json") or "{}")
        d["stop_requested"] = bool(d["stop_requested"])
        d["legacy_advisory_completion"] = d["status"] == "completed" and d["reason"] == "CHECKS_FAILED"
        return d

    def list_tasks(self, repo_key: str | None = None) -> list[dict]:
        def op():
            with self.tx(write=False) as con:
                if repo_key:
                    rows = con.execute("SELECT * FROM tasks WHERE repo_key = ? ORDER BY updated_at DESC",
                                       (repo_key,)).fetchall()
                else:
                    rows = con.execute("SELECT * FROM tasks ORDER BY updated_at DESC").fetchall()
                return [self._decode_task(r) for r in rows]
        return _retry(op)

    def update_task(self, task_id: str, *, expected_revision: int | None = None, **fields) -> dict:
        allowed = {
            "status", "reason", "stop_requested", "active_run_id", "worktree_state",
            "worktree_path", "product", "acceptance", "stage", "next_step", "reviewer",
        }
        unknown = set(fields) - allowed
        require(not unknown, "INTERNAL_ERROR")
        cols, vals = [], []
        for k, v in fields.items():
            if k in ("product", "acceptance", "stage", "reviewer"):
                cols.append(f"{k}_json = ?")
                vals.append(json.dumps(v, ensure_ascii=False) if v is not None else None)
            elif k == "stop_requested":
                cols.append("stop_requested = ?")
                vals.append(1 if v else 0)
            else:
                cols.append(f"{k} = ?")
                vals.append(v)
        now = time.time()
        cols.extend(["revision = revision + 1", "updated_at = ?"])
        vals.extend([now, task_id])
        revision_filter = "" if expected_revision is None else " AND revision = ?"
        if expected_revision is not None:
            vals.append(expected_revision)
        def op():
            with self.tx(write=True) as con:
                cur = con.execute(f"UPDATE tasks SET {', '.join(cols)} WHERE id = ?{revision_filter}", vals)
                require(cur.rowcount == 1, "NOT_FOUND" if expected_revision is None else "BUSY")
        _retry(op)
        return self.get_task(task_id)

    def create_run(self, task_id: str, kind: str, *, timeout_seconds: int | None = None,
                   timeout_source: str | None = None, expected_revision: int | None = None,
                   owner: tuple[int, str] | None = None) -> dict:
        from ato import runtime_control, runtime_failure, runtime_live, task_material

        run_id = new_id("run")
        now = time.time()
        def op():
            with self.tx(write=True, admission=kind == "host_finalize") as con:
                if kind == "resume" and expected_revision is not None:
                    runtime_control.require_admission(con)
                require(runtime_failure.pending(con, task_id) is None, "EXECUTION_UNKNOWN", task_id)
                require(not runtime_live.unknown(con, task_id), "INPUT_DELIVERY_UNKNOWN", task_id)
                if expected_revision is not None:
                    task = con.execute("SELECT * FROM tasks WHERE id = ?", (task_id,)).fetchone()
                    require(task is not None and task["revision"] == expected_revision, "BUSY", task_id)
                    pending = con.execute(f"SELECT 1 FROM acpx_reviews WHERE task_id = ? AND {_ACPX_UNRESOLVED}",
                                          (task_id,)).fetchone()
                    require(pending is None, "CLEANUP_BLOCKED", task_id)
                host_retry = kind == "host_finalize"
                if host_retry:
                    require(expected_revision is not None and owner and host_git.pending(self._decode_task(task)),
                            "NOT_RESUMABLE", task_id)
                    previous = json.loads(task["product_json"])
                    saved = {**previous["host_finalization"], "state": "pending", "run_id": run_id}
                    saved.pop("error_code", None)
                    previous["host_finalization"] = saved
                row = con.execute(
                    """INSERT INTO runs(id, task_id, kind, phase, created_at, timeout_seconds, timeout_source,
                       pid, pid_identity, outcome, error_code, settled_at)
                       VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING *""",
                    (run_id, task_id, kind, "settled" if host_retry else ("running" if owner else "launching"), now,
                     timeout_seconds, timeout_source, *(owner or (None, None)),
                     *(("blocked", host_git.PENDING, now) if host_retry else (None, None, None))),
                ).fetchone()
                if host_retry:
                    con.execute("""UPDATE tasks SET status = 'blocked', reason = ?, stop_requested = 0,
                                   product_json = ?, stage_json = ?, next_step = ? WHERE id = ?""",
                                (host_git.PENDING, json.dumps(previous), json.dumps(self._host_git_stage("pending")),
                                 f"Resume {task_id} to retry pending host Git finalization.", task_id))
                    self._host_git_event(con, task_id, saved)
                state = ""
                if kind == "resume":
                    state = "stop_requested = 0, status = 'queued', reason = NULL,"
                elif kind == "recheck" and owner:
                    state = "stop_requested = 0, status = 'running', reason = NULL, next_step = NULL, stage_json = NULL,"
                    task_material._event(con, task_id, "runtime_run_owner", runtime_control.identity(
                        "executor", SCHEMA_VERSION, pid=owner[0], birth=owner[1]), run_id)
                con.execute(f"UPDATE tasks SET {state} active_run_id = ?, revision = revision + 1, updated_at = ? WHERE id = ?",
                            (run_id, now, task_id))
                return dict(row)
        with self._worktree_lease(task_id) if expected_revision is not None else nullcontext():
            return _retry(op)

    @staticmethod
    def _acpx_owner(con, task_id: str, run_id: str) -> bool:
        from ato import process

        row = con.execute("""SELECT r.pid, r.pid_identity FROM tasks t JOIN runs r ON r.id = t.active_run_id
                             WHERE t.id = ? AND r.id = ? AND r.task_id = t.id
                               AND t.stop_requested = 0 AND t.worktree_state = 'present' AND r.phase = 'running'""",
                          (task_id, run_id)).fetchone()
        return bool(row and row['pid'] == os.getpid() and row['pid_identity']
                    and process.identity(row['pid']) == row['pid_identity'])

    @classmethod
    def _acpx_member_owned(cls, con, row) -> bool:
        if not cls._acpx_owner(con, row["task_id"], row["run_id"]):
            return False
        if not row["member_id"]:
            return True
        return con.execute("""SELECT 1 FROM review_groups g JOIN review_members m ON m.group_id = g.id
                              WHERE g.task_id = ? AND g.run_id = ? AND g.round = ? AND g.state = 'running'
                                AND m.member_id = ? AND m.state = 'running'""",
                           (row["task_id"], row["run_id"], row["round"], row["member_id"])).fetchone() is not None

    @_retry_sqlite
    def begin_acpx_review(self, task_id: str, run_id: str, round_num: int, request_id: str, bridge: dict, *, member_id: str = "") -> bool:
        with self.tx(admission=True) as con:
            if not self._acpx_owner(con, task_id, run_id):
                return False
            cfg = json.loads(con.execute("SELECT reviewer_json FROM tasks WHERE id = ?", (task_id,)).fetchone()[0] or "null")
            if bool(cfg and "members" in cfg) != bool(member_id):
                return False
            if member_id and not con.execute("""SELECT 1 FROM review_groups g JOIN review_members m ON m.group_id = g.id
                    WHERE g.task_id = ? AND g.run_id = ? AND g.round = ? AND g.state = 'running'
                    AND m.member_id = ? AND m.state = 'running'""", (task_id, run_id, round_num, member_id)).fetchone():
                return False
            if con.execute(f"SELECT 1 FROM acpx_reviews WHERE task_id = ? AND {_ACPX_UNRESOLVED}",
                           (task_id,)).fetchone():
                return False
            con.execute("INSERT INTO acpx_reviews(request_id, task_id, run_id, round, bridge_json, member_id) VALUES (?, ?, ?, ?, ?, ?)",
                        (request_id, task_id, run_id, round_num, json.dumps(bridge), member_id))
            return True

    @_retry_sqlite
    def record_acpx_launch(self, request_id: str, launch: dict) -> bool:
        # Journal a verified child even if STOP already revoked dispatch authority.
        with self.tx(admission=True) as con:
            return con.execute("""UPDATE acpx_reviews SET launch_json = ?
                                  WHERE request_id = ? AND launch_json IS NULL AND bridge_closed = 0""",
                               (json.dumps(launch), request_id)).rowcount == 1

    @_retry_sqlite
    def authorize_acpx_dispatch(self, request_id: str, dispatch: dict, witnesses: dict[int, str]) -> bool:
        with self.tx(admission=True) as con:
            row = con.execute("SELECT * FROM acpx_reviews WHERE request_id = ?", (request_id,)).fetchone()
            if (not row or row['bridge_closed'] or row['dispatch_json'] or not row['launch_json']
                    or json.loads(row['launch_json'])['launch_id'] != dispatch['launch_id']
                    or not self._acpx_member_owned(con, row)):
                return False
            launch = json.loads(row['launch_json'])
            launch['witnesses'] = witnesses
            con.execute("UPDATE acpx_reviews SET dispatch_json = ?, launch_json = ? WHERE request_id = ?",
                        (json.dumps(dispatch), json.dumps(launch), request_id))
            return True

    def ack_acpx(self, request_id: str, record: str, send) -> bool:
        # The prior commit is durable. Serialize the final nonblocking ACK with STOP.
        def op():
            sent = False
            try:
                with self.tx(admission=True) as con:
                    row = con.execute("SELECT * FROM acpx_reviews WHERE request_id = ?", (request_id,)).fetchone()
                    if (row and not row['bridge_closed'] and row[record] and row['cleanup'] == 'pending'
                            and self._acpx_member_owned(con, row)):
                        sent = True
                        send()
                        return True
                    return False
            except sqlite3.Error as exc:
                # An attempted ACK must never be repeated on a commit failure.
                if sent:
                    raise TaskError("BUSY" if _is_busy(exc) else "STATE_CORRUPT") from None
                raise

        return _retry(op)

    @_retry_sqlite
    def record_acpx_receipt(self, request_id: str, receipt: dict) -> None:
        with self.tx(admission=True) as con:
            con.execute("UPDATE acpx_reviews SET receipt_json = ? WHERE request_id = ? AND receipt_json IS NULL",
                        (json.dumps(receipt), request_id))

    @_retry_sqlite
    def record_acpx_cleanup(self, request_id: str, cleanup: str, *, bridge_closed: bool = False) -> None:
        with self.tx(admission=True) as con:
            con.execute("""UPDATE acpx_reviews SET cleanup = CASE
                             WHEN cleanup IN ('verified_gone', 'no_process') THEN cleanup ELSE ? END,
                             bridge_closed = MAX(bridge_closed, ?) WHERE request_id = ?""",
                        (cleanup, bridge_closed, request_id))

    @_retry_sqlite
    def acpx_review(self, task_id: str, *, unresolved: bool = False, request_id: str | None = None,
                    run_id: str | None = None) -> dict | None:
        with self.tx(write=False) as con:
            where = f"AND {_ACPX_UNRESOLVED}" if unresolved else ""
            params = [task_id]
            if request_id is not None:
                where += " AND request_id = ?"
                params.append(request_id)
            if run_id is not None:
                where += " AND run_id = ?"
                params.append(run_id)
            row = con.execute(f"SELECT * FROM acpx_reviews WHERE task_id = ? {where} ORDER BY rowid DESC LIMIT 1",
                              params).fetchone()
        if row is None:
            return None
        result = dict(row)
        for field in ('bridge', 'launch', 'dispatch', 'receipt'):
            raw = result.pop(field + '_json')
            result[field] = json.loads(raw) if raw is not None else None
        return result

    def complete_acpx_run(self, task_id: str, run_id: str, product: dict, *,
                          stage: dict | None = None, reason: str | None = None) -> bool:
        return self.settle_owned_run(task_id, run_id, reason=reason, product=product, next_step=None,
                                     stage=stage, acpx=True, status="completed")

    def settle_acpx_stop(self, task_id: str, run_id: str, blocker: str | None) -> None:
        self.settle_requested_stop(task_id, run_id, blocker=blocker)

    @_retry_sqlite
    def settle_requested_stop(self, task_id: str, run_id: str | None, *, blocker: str | None = None,
                              clear_child: bool = False, cleanup_failed: bool = False) -> None:
        with self.tx() as con:
            row = con.execute("SELECT active_run_id, status, reason, stop_requested FROM tasks WHERE id = ?",
                              (task_id,)).fetchone()
            if not row or row["active_run_id"] != run_id or not row["stop_requested"]:
                return
            if clear_child and run_id:
                con.execute("UPDATE runs SET child_pid = NULL, child_pid_identity = NULL WHERE id = ?", (run_id,))
            self._settle_stop(con, task_id, run_id, row, blocker=blocker, cleanup_failed=cleanup_failed)

    @staticmethod
    def _settle_stop(con, task_id, run_id, task, *, blocker=None, stage=None, cleanup_failed=False):
        if task["status"] == "completed" or task["reason"] == "MUTATION_VIOLATION":
            return
        pending = con.execute(f"""SELECT 1,
            EXISTS (SELECT 1 FROM acpx_reviews WHERE task_id = ? AND (
                json_extract(receipt_json, '$.delivery') = 'unknown' OR
                (dispatch_json IS NOT NULL AND receipt_json IS NULL))) AS unknown_delivery
            FROM acpx_reviews WHERE task_id = ? AND {_ACPX_UNRESOLVED} LIMIT 1""", (task_id, task_id)).fetchone()
        if pending:
            blocker = "ACPX_DELIVERY_UNKNOWN" if pending["unknown_delivery"] else "CLEANUP_BLOCKED"
        from ato import runtime_failure, runtime_live
        if not blocker and runtime_failure.pending(con, task_id):
            blocker = "EXECUTION_UNKNOWN"
        if not blocker and runtime_live.unknown(con, task_id):
            blocker = "INPUT_DELIVERY_UNKNOWN"
        state, reason = ("blocked", blocker) if blocker else ("stopped", "STOPPED")
        now = time.time()
        # An external cleanup failure may leave the run alive so STOP can retry it.
        if run_id and not cleanup_failed:
            con.execute("""UPDATE runs SET phase = 'settled', outcome = ?, error_code = ?, settled_at = ?
                           WHERE id = ? AND phase != 'settled'""", (state, reason, now, run_id))
        if (task["status"], task["reason"]) != (state, reason) or stage is not None:
            con.execute("""UPDATE tasks SET status = ?, reason = ?, stage_json = COALESCE(?, stage_json),
                           revision = revision + 1, updated_at = ? WHERE id = ?""",
                        (state, reason, json.dumps(stage) if stage is not None else None, now, task_id))

    @contextmanager
    def _worktree_lease(self, task_id: str):
        require_id(task_id, "task")
        path = config.ensure_private_dir(self.db_file.parent / "worktree-locks") / task_id
        with path.open("ab") as lock:
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                raise TaskError("BUSY", task_id) from None
            yield

    @contextmanager
    def remove_worktree(self, task_id: str, expected_revision: int):
        # Fence recovery Run claims through the commit and removal without holding the SQLite writer.
        with self._worktree_lease(task_id):
            task = self.get_task(task_id)
            require(task['revision'] == expected_revision, "BUSY", task_id)
            require(self.acpx_review(task_id, unresolved=True) is None, "CLEANUP_BLOCKED", task_id)
            fields = {}
            yield fields
            self.update_task(task_id, worktree_state="removed", stage=None, **fields)

    def get_run(self, run_id: str) -> dict:
        def op():
            with self.tx(write=False) as con:
                row = con.execute("SELECT * FROM runs WHERE id = ?", (run_id,)).fetchone()
                require(row is not None, "NOT_FOUND")
                return dict(row)
        return _retry(op)

    def settle_owned_run(self, task_id: str, run_id: str, *, reason: str | None,
                         product: dict | None, next_step: str | None, stage: dict | None = None,
                         expected_revision: int | None = None,
                         acpx: bool = False, notice: dict | None = None,
                         status: str | None = None, outcome: str | None = None,
                         host_pending: bool = False) -> bool:
        """Settle a result without overwriting STOP or another controller's Run."""
        from ato import process, task_material

        now = time.time()
        state = status or ("blocked" if reason else "completed")
        pid = os.getpid()
        birth = process.identity(pid)

        def op():
            panel_snapshot = None
            if state == "completed":
                candidate = self.get_task(task_id)
                if (candidate["active_run_id"] == run_id and not candidate["stop_requested"]
                        and candidate["worktree_state"] == "present" and "members" in (candidate["reviewer"] or {})):
                    from ato.product import product_id
                    panel_snapshot = (candidate["revision"], product_id(candidate))
            with self.tx(admission=host_pending or notice is not None) as con:
                row = con.execute(
                    """SELECT t.*, r.child_pid FROM tasks t JOIN runs r ON r.id = t.active_run_id AND r.task_id = t.id
                       WHERE t.id = ? AND r.id = ? AND r.phase = 'running'
                         AND r.pid = ? AND (r.pid_identity IS NULL OR r.pid_identity = ?)
                         AND t.stop_requested = 0 AND t.worktree_state = 'present'""",
                    (task_id, run_id, pid, birth),
                ).fetchone()
                if row is None:
                    return False
                require(expected_revision is None or row["revision"] == expected_revision, "BUSY", task_id)
                cfg = json.loads(row["reviewer_json"] or "null")
                if cfg and "members" in cfg and not self._acpx_owner(con, task_id, run_id):
                    return False
                if acpx:
                    if not self._acpx_owner(con, task_id, run_id):
                        return False
                    require(con.execute(f"SELECT 1 FROM acpx_reviews WHERE task_id = ? AND {_ACPX_UNRESOLVED}",
                                        (task_id,)).fetchone() is None, "CLEANUP_BLOCKED", task_id)
                saved_product = product
                final_state, final_reason, final_stage = state, reason, stage
                final_next, final_notice, final_outcome = next_step, notice, outcome
                publish = host_pending
                if state == "completed" or host_pending:
                    latest = task_material.stored_revision(con, task_id)
                    if latest > task_material.revision(product):
                        final_state, final_reason = "blocked", task_material.PENDING
                        final_outcome, final_notice = None, None
                        final_next = task_material.resume_hint(task_id)
                        final_stage = {"stage_id": "input_pending", "steps": []}
                        task_material.record_uncovered(con, task_id, run_id, latest, product)
                        publish = False
                if publish:
                    task = self._decode_task(row)
                    require(host_git.enabled(task["spec"]) and reason == host_git.PENDING and product is not None,
                            "STATE_CORRUPT", task_id)
                    require(self._acpx_owner(con, task_id, run_id), "STOPPED", task_id)
                    saved = {"state": "pending", "run_id": run_id, "verified_run_id": run_id,
                             "spec_sha256": task["spec_sha256"],
                             "branch": task["branch"], "base_commit": task["base_commit"],
                             "product_id": product["product_id"], "reviewer_sha256": sha256_bytes(canonical_json(cfg))}
                    saved_product = {**product, "host_finalization": saved}
                    self._require_host_evidence(con, task, saved_product, row["child_pid"])
                    self._host_git_event(con, task_id, saved)
                if final_state == "completed":
                    if host_git.enabled(json.loads(row["spec_json"])):
                        require(saved_product and saved_product.get("host_finalization", {}).get("state") == "completed"
                                and saved_product["host_finalization"]["product_id"] == saved_product["product_id"],
                                "INVALID_EVIDENCE", task_id)
                    self._require_panel_approval(con, task_id, run_id, product, cfg, row["revision"], panel_snapshot)
                con.execute("""UPDATE tasks SET status = ?, reason = ?, product_json = ?,
                               next_step = ?, stage_json = ?, revision = revision + 1, updated_at = ?
                               WHERE id = ?""",
                            (final_state, final_reason, json.dumps(saved_product) if saved_product is not None else None, final_next,
                             json.dumps(final_stage) if final_stage is not None else None, now, task_id))
                con.execute("UPDATE runs SET phase = 'settled', outcome = ?, error_code = ?, settled_at = ? WHERE id = ?",
                            (final_outcome or final_state, final_reason, now, run_id))
                if final_notice is not None:
                    self._insert_notification(con, **final_notice)
                return True

        return _retry(op)

    @staticmethod
    def _host_git_event(con, task_id, saved):
        con.execute("""INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
                       VALUES (?,?,'host_git_finalization',?,?)""",
                    (task_id, saved["run_id"], json.dumps(saved), time.time()))

    @classmethod
    def _require_host_evidence(cls, con, task, saved_product, child_pid):
        from ato.joint_review import effective_reviewer, is_panel, panel_approval_valid, single_review_matches

        task_id = task["id"]
        saved = saved_product["host_finalization"]
        base, identity, source = saved["base_commit"], saved["product_id"], saved["verified_run_id"]
        require(base == task["base_commit"] == saved_product["base"] and identity == saved_product["product_id"]
                and saved["spec_sha256"] == task["spec_sha256"]
                and saved["branch"] == task["branch"] == saved_product["branch"], "INVALID_EVIDENCE", task_id)
        require(child_pid is None and con.execute(
            f"SELECT 1 FROM acpx_reviews WHERE task_id = ? AND {_ACPX_UNRESOLVED}", (task_id,)
        ).fetchone() is None, "CLEANUP_BLOCKED", task_id)
        events = {}
        for kind in ("worker_started", "worker_finished", "checks_finished"):
            row = con.execute("""SELECT detail_json FROM events WHERE task_id = ? AND run_id = ? AND kind = ?
                                 ORDER BY id DESC LIMIT 1""", (task_id, source, kind)).fetchone()
            require(row is not None, "INVALID_EVIDENCE", task_id)
            events[kind] = json.loads(row["detail_json"])
        checked = events["checks_finished"]
        require(events["worker_started"]["attempt"] == checked["attempt"]
                and events["worker_finished"] == {"status": "completed", "attempt": checked["attempt"]}
                and checked["passed"] is True, "INVALID_EVIDENCE", task_id)
        checks = con.execute("""SELECT criterion_id,state,receipt_id,base_commit,product_id FROM checks
                                 WHERE task_id = ? AND run_id = ? AND attempt = ? ORDER BY id""",
                             (task_id, source, checked["attempt"])).fetchall()
        criteria = {c["id"] for c in task["spec"]["worker_contract"]["acceptance"] if c["kind"] == "command"}
        require(len(checks) == len(criteria) and {c["criterion_id"] for c in checks} == criteria
                and all((c["state"], c["base_commit"], c["product_id"]) == ("passed", base, identity) for c in checks)
                and saved_product["checks_sha256"] == sha256_bytes(canonical_json([c["receipt_id"] for c in checks])),
                "INVALID_EVIDENCE", task_id)
        cfg = effective_reviewer(task, task["spec"])
        require(saved["reviewer_sha256"] == sha256_bytes(canonical_json(cfg)), "INVALID_EVIDENCE", task_id)
        if is_panel(cfg):
            group = con.execute("SELECT * FROM review_groups WHERE task_id = ? ORDER BY id DESC LIMIT 1",
                                (task_id,)).fetchone()
            require(group is not None and group["run_id"] == source and group["product_id"] == identity
                    and panel_approval_valid(cls._decode_group(con, group), cfg), "INVALID_EVIDENCE", task_id)
        elif cfg:
            review = con.execute("SELECT * FROM reviews WHERE task_id = ? ORDER BY id DESC LIMIT 1",
                                 (task_id,)).fetchone()
            require(review is not None and review["run_id"] == source and review["verdict"] == "approve"
                    and single_review_matches(dict(review), identity, cfg), "INVALID_EVIDENCE", task_id)

    @_retry_sqlite
    def finalize_host_git(self, task_id, run_id, *, stop_check=None, authority=None, notice=None):
        """Persist a candidate before fencing ref publication and terminal settlement."""
        from ato import process, task_material

        def owned(con):
            row = con.execute("SELECT * FROM tasks WHERE id = ?", (task_id,)).fetchone()
            if (not row or row["active_run_id"] != run_id or row["stop_requested"]
                    or row["reason"] != host_git.PENDING or row["worktree_state"] != "present"):
                return None
            task = self._decode_task(row)
            run = con.execute("SELECT * FROM runs WHERE id = ? AND task_id = ?", (run_id, task_id)).fetchone()
            require((task["origin_kind"] == host_git.CLUSTER_ORIGIN) == (authority is not None),
                    "FORBIDDEN", task_id)
            saved = host_git.receipt(task)
            require(host_git.enabled(task["spec"]) and saved and saved["state"] == "pending"
                    and saved["run_id"] == run_id and run and run["phase"] == "settled"
                    and run["error_code"] == host_git.PENDING, "INVALID_EVIDENCE", task_id)
            if authority is None and (run["pid"] != os.getpid() or not run["pid_identity"]
                                      or process.identity(run["pid"]) != run["pid_identity"]):
                return None
            return task, run

        def check_stop():
            if stop_check and stop_check():
                raise TaskError("STOPPED", task_id)

        with self._worktree_lease(task_id):
            with self.tx(write=False) as con:
                bound = owned(con)
                if bound is None:
                    return False
                task, run = bound
                saved = host_git.receipt(task)
                prep_error = None
                try:
                    self._require_host_evidence(con, task, task["product"], run["child_pid"])
                except TaskError as exc:
                    prep_error = exc
            if prep_error is None and "candidate_commit" not in saved:
                try:
                    check_stop()
                    prepared = host_git.prepare_commit(task, saved)
                except TaskError as exc:
                    prep_error = exc
                else:
                    with self.tx(admission=True) as con:
                        bound = owned(con)
                        if bound is None:
                            return False
                        current, _ = bound
                        saved = {**host_git.receipt(current), **prepared}
                        con.execute("UPDATE tasks SET product_json = ?, revision = revision + 1 WHERE id = ?",
                                    (json.dumps({**current["product"], "host_finalization": saved}), task_id))
                        self._host_git_event(con, task_id, saved)

            # The cluster authority locks its task row before the SQLite writer.
            # Local STOP and any run/owner changes serialize with the ref update here.
            gate = authority() if authority else nullcontext()
            with gate as external_check, self.tx(admission=True) as con:
                bound = owned(con)
                if bound is None:
                    return False
                task, run = bound
                saved = host_git.receipt(task)
                latest = task_material.stored_revision(con, task_id)
                if latest > task_material.revision(task["product"]):
                    row = con.execute("SELECT * FROM tasks WHERE id=?", (task_id,)).fetchone()
                    task_material.require_fresh_completion(con, row, latest)
                    return False

                def before_ref():
                    check_stop()
                    if external_check:
                        external_check()

                reason = None
                try:
                    if prep_error:
                        raise prep_error
                    self._require_host_evidence(con, task, task["product"], run["child_pid"])
                    before_ref()
                    commit = host_git.publish(task, saved, before_ref=before_ref)
                    saved = {**saved, "state": "completed", "commit": commit}
                except TaskError as exc:
                    if exc.code == "STOPPED" and authority is None:
                        self._settle_stop(con, task_id, run_id, task)
                        return False
                    if exc.code in {"LEASE_LOST", "CLUSTER_UNAVAILABLE", "STOPPED"} and authority:
                        raise
                    reason = exc.code
                    saved = {**saved, "state": "blocked", "error_code": reason}
                self._settle_host_git(con, task, run_id, saved, reason, notice)
                return True

    @staticmethod
    def _host_git_stage(state):
        return {"stage_id": "host_finalization", "execution_location": "execution_host", "steps": [
            {"stage_id": "host_finalization", "step_id": "git_commit", "state": state, "attempts": 1}]}

    def _settle_host_git(self, con, task, run_id, saved, reason, notice):
        task_id = task["id"]
        now = time.time()
        state = "blocked" if reason else "completed"
        stage = self._host_git_stage(state)
        con.execute("""UPDATE tasks SET status=?, reason=?, product_json=?, next_step=?, stage_json=?,
                       revision=revision+1, updated_at=? WHERE id=?""",
                    (state, reason, json.dumps({**task["product"], "host_finalization": saved}),
                     f"Inspect host Git finalization ({reason}), then resume {task_id}." if reason else None,
                     json.dumps(stage), now, task_id))
        con.execute("UPDATE runs SET outcome=?, error_code=?, settled_at=? WHERE id=?", (state, reason, now, run_id))
        self._host_git_event(con, task_id, saved)
        if not reason and notice:
            self._insert_notification(con, **notice)

    def _transition_running(self, task_id: str, run_id: str, pid: int,
                            pid_identity: str | None, *, launching_only: bool) -> bool:
        from ato import runtime_control, task_material

        def op():
            with self.tx(write=True, admission=not launching_only) as con:
                if not launching_only and (not pid_identity or con.execute("""SELECT 1 FROM events
                      WHERE task_id=? AND run_id=? AND kind='runtime_run_owner' LIMIT 1""",
                      (task_id, run_id)).fetchone()):
                    return False
                phase = "phase = 'launching'" if launching_only else "phase != 'settled'"
                status = "AND status = 'queued'" if launching_only else ""
                owner = ""
                params = (pid, pid_identity, run_id, task_id, task_id, run_id)
                if not launching_only:
                    owner = "AND (phase = 'launching' OR (pid = ? AND pid_identity = ?))"
                    params += (pid, pid_identity)
                cur = con.execute(
                    f"""UPDATE runs SET phase = 'running', pid = ?, pid_identity = ?
                        WHERE id = ? AND task_id = ? AND {phase}
                        AND EXISTS (SELECT 1 FROM tasks WHERE id = ? AND stop_requested = 0
                                    AND active_run_id = ? {status}) {owner}""",
                    params,
                )
                if cur.rowcount != 1:
                    return False
                if not launching_only:
                    task_material._event(con, task_id, "runtime_run_owner", runtime_control.identity(
                        "executor", SCHEMA_VERSION, pid=pid, birth=pid_identity), run_id)
                con.execute(
                    """UPDATE tasks SET status = 'running', reason = NULL,
                       revision = revision + 1, updated_at = ? WHERE id = ?""",
                    (time.time(), task_id),
                )
                return True
        return _retry(op)

    def mark_run_running(self, task_id: str, run_id: str, pid: int, pid_identity: str | None) -> bool:
        return self._transition_running(task_id, run_id, pid, pid_identity, launching_only=True)

    def claim_run_execution(self, task_id: str, run_id: str, pid: int, pid_identity: str | None) -> bool:
        return self._transition_running(task_id, run_id, pid, pid_identity, launching_only=False)

    def update_run(self, run_id: str, **fields) -> dict:
        allowed = {"phase", "pid", "pid_identity", "child_pid", "child_pid_identity", "outcome", "error_code", "settled_at"}
        require(set(fields) <= allowed, "INTERNAL_ERROR")
        cols = [f"{k} = ?" for k in fields]
        vals = list(fields.values()) + [run_id]
        def op():
            with self.tx(write=True) as con:
                con.execute(f"UPDATE runs SET {', '.join(cols)} WHERE id = ?", vals)
        _retry(op)
        return self.get_run(run_id)

    def list_runs(self, task_id: str) -> list[dict]:
        def op():
            with self.tx(write=False) as con:
                rows = con.execute("SELECT * FROM runs WHERE task_id = ? ORDER BY rowid", (task_id,)).fetchall()
                return [dict(r) for r in rows]
        return _retry(op)

    def save_checks(self, task_id: str, run_id: str, rows: list[dict], *, attempt: int, passed: bool,
                    base_commit: str | None = None) -> None:
        now = time.time()
        detail = {"attempt": attempt, "passed": passed,
                  "failed_criteria": sorted(r["criterion_id"] for r in rows if r["state"] != "passed")}
        receipts = [(r["criterion_id"], r["state"], r["receipt_id"], json.dumps(r.get("diagnostic"), sort_keys=True),
                     r.get("product_id"), base_commit)
                    for r in rows]

        def op():
            with self.tx(write=True) as con:
                existing = con.execute(
                    """SELECT detail_json FROM events WHERE task_id = ? AND run_id = ? AND kind = 'checks_finished'
                       AND json_extract(detail_json, '$.attempt') = ?
                       AND json_type(detail_json, '$.failed_criteria') = 'array'""",
                    (task_id, run_id, attempt),
                ).fetchone()
                if existing:
                    saved = con.execute(
                        """SELECT criterion_id, state, receipt_id, diagnostic_json, product_id, base_commit FROM checks
                           WHERE task_id = ? AND run_id = ? AND attempt = ? ORDER BY id""",
                        (task_id, run_id, attempt),
                    )
                    require(json.loads(existing["detail_json"]) == detail
                            and ([tuple(row) for row in saved] == receipts if base_commit is not None
                                 else [tuple(row)[:4] for row in saved] == [receipt[:4] for receipt in receipts]),
                            "STATE_CORRUPT", task_id)
                    return
                con.executemany(
                    """INSERT INTO checks(task_id, run_id, attempt, criterion_id, state, receipt_id,
                                          diagnostic_json, product_id, base_commit, created_at)
                       VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)""",
                    [(task_id, run_id, attempt, *receipt, now) for receipt in receipts],
                )
                con.execute(
                    "INSERT INTO events(task_id, run_id, kind, detail_json, created_at) VALUES (?, ?, 'checks_finished', ?, ?)",
                    (task_id, run_id, json.dumps(detail), now),
                )
        _retry(op)

    def latest_checks(self, task_id: str, run_id: str | None = None) -> list[dict]:
        def op():
            with self.tx(write=False) as con:
                rows = con.execute(
                    """WITH latest AS (
                           SELECT c.run_id, c.attempt FROM checks c
                           LEFT JOIN runs r ON r.id = c.run_id AND r.task_id = c.task_id
                           WHERE c.task_id = ? AND (? IS NULL OR c.run_id = ?)
                           ORDER BY r.rowid DESC, c.attempt DESC, c.id DESC LIMIT 1
                       )
                       SELECT c.criterion_id, c.state, c.receipt_id FROM checks c JOIN latest l
                         ON c.run_id = l.run_id AND c.attempt IS l.attempt
                       WHERE c.task_id = ? ORDER BY c.id""", (task_id, run_id, run_id, task_id),
                )
                return [dict(row) for row in rows]
        return _retry(op)

    def check_history(self, task_id: str) -> list[dict]:
        def op():
            with self.tx(write=False) as con:
                rows = con.execute(
                    """SELECT c.run_id, c.attempt, c.criterion_id, c.state, c.receipt_id, c.diagnostic_json
                       FROM checks c LEFT JOIN runs r ON r.id = c.run_id AND r.task_id = c.task_id
                       WHERE c.task_id = ? ORDER BY r.rowid, c.attempt, c.id""", (task_id,),
                )
                rounds: dict[tuple[str, int | None], list[dict]] = {}
                for row in rows:
                    check = dict(row)
                    identity = (check.pop("run_id"), check.pop("attempt"))
                    diagnostic = check.pop("diagnostic_json")
                    check["diagnostic"] = json.loads(diagnostic) if diagnostic else None
                    rounds.setdefault(identity, []).append(check)
                return [{"run_id": run_id, "attempt": attempt, "checks": checks}
                        for (run_id, attempt), checks in rounds.items()]
        return _retry(op)

    def criterion_checks(self, task_id: str, run_id: str | None) -> list[dict]:
        """Latest check batch, including snapshot identity and supersession."""
        def op():
            with self.tx(write=False) as con:
                rows = con.execute(
                    """WITH latest AS (
                           SELECT c.run_id, c.attempt FROM checks c
                           LEFT JOIN runs r ON r.id = c.run_id AND r.task_id = c.task_id WHERE c.task_id = ?
                           ORDER BY r.rowid DESC, c.attempt DESC, c.id DESC LIMIT 1
                       ), worker AS (
                           SELECT json_extract(detail_json, '$.attempt') AS attempt FROM events
                           WHERE task_id = ? AND run_id = ? AND kind = 'worker_started'
                           ORDER BY id DESC LIMIT 1
                       )
                       SELECT c.run_id, c.attempt, c.criterion_id, c.state, c.receipt_id,
                              c.product_id, c.base_commit, COALESCE((SELECT attempt FROM worker) > c.attempt, 0) AS superseded
                       FROM checks c JOIN latest l ON c.run_id = l.run_id AND c.attempt IS l.attempt
                       WHERE c.task_id = ? ORDER BY c.id""",
                    (task_id, task_id, run_id, task_id),
                )
                return [dict(row) for row in rows]
        return _retry(op)

    @_retry_sqlite
    def settle_panel_stop(self, task_id: str, run_id: str, stage: dict | None = None) -> None:
        from ato import process

        pid = os.getpid()
        birth = process.identity(pid)
        with self.tx() as con:
            row = con.execute("""SELECT t.status, t.reason
                                 FROM runs r JOIN tasks t ON t.active_run_id = r.id
                                 WHERE t.id = ? AND r.id = ? AND r.phase = 'running'
                                   AND r.pid = ? AND (r.pid_identity IS NULL OR r.pid_identity = ?)""",
                              (task_id, run_id, pid, birth)).fetchone()
            if not row:
                return
            self._settle_stop(con, task_id, run_id, row, stage=stage)

    @_retry_sqlite
    def set_reviewer(self, task_id: str, reviewer: dict, *, expected_revision: int) -> None:
        """CAS under the same worktree lease as run admission and cleanup."""
        from ato.executor import _ensure_idle
        from ato.spec import validate_cross_review
        with self._worktree_lease(task_id):
            task = self.get_task(task_id)
            _ensure_idle(self, task)
            with self.tx() as con:
                require(con.execute(f"SELECT 1 FROM acpx_reviews WHERE task_id = ? AND {_ACPX_UNRESOLVED}",
                                    (task_id,)).fetchone() is None, "CLEANUP_BLOCKED", task_id)
                validate_cross_review(reviewer)
                invalidate = task["reviewer"] != reviewer and task["status"] == "completed"
                changed = con.execute("""UPDATE tasks SET reviewer_json = ?, revision = revision + 1, updated_at = ?,
                                         status = CASE WHEN ? THEN 'blocked' ELSE status END,
                                         reason = CASE WHEN ? THEN 'REVIEW_REQUIRED' ELSE reason END,
                                         next_step = CASE WHEN ? THEN ? ELSE next_step END
                                         WHERE id = ? AND revision = ?""",
                                      (json.dumps(reviewer), time.time(), invalidate, invalidate, invalidate,
                                       f"Run ato project recheck {task_id} for the changed reviewer configuration.",
                                       task_id, expected_revision)).rowcount
                require(changed == 1, "BUSY", task_id)

    @staticmethod
    def _decode_group(con, row) -> dict:
        group = dict(row)
        group["verdict"] = json.loads(group.pop("verdict_json") or "null")
        responses = {}
        if group["cross_review"]:
            for response in con.execute("SELECT * FROM review_responses WHERE group_id = ?", (row["id"],)):
                response = dict(response)
                try:
                    response["receipt"] = json.loads(response.pop("receipt_json") or "null")
                except (ValueError, RecursionError):
                    response["receipt"] = None
                responses[response["member_id"]] = response
        group["members"] = []
        for member in con.execute("SELECT * FROM review_members WHERE group_id = ? ORDER BY position", (row["id"],)):
            member = dict(member)
            member["verdict"] = json.loads(member.pop("verdict_json") or "null")
            member["config"] = json.loads(member.pop("config_json"))
            if group["cross_review"]:
                member["response"] = responses.get(member["member_id"])
            group["members"].append(member)
        return group

    @_retry_sqlite
    def review_group(self, task_id: str, group_id: int | None = None) -> dict | None:
        with self.tx(write=False) as con:
            # Read the phase states and their receipts from one SQLite snapshot.
            con.execute("BEGIN")
            row = con.execute("SELECT * FROM review_groups WHERE task_id = ? " +
                              ("AND id = ? " if group_id is not None else "") + "ORDER BY id DESC LIMIT 1",
                              (task_id, group_id) if group_id is not None else (task_id,)).fetchone()
            if row is None:
                return None
            group = self._decode_group(con, row)
            acpx_rows = con.execute("SELECT * FROM acpx_reviews WHERE task_id = ? AND run_id = ? AND round = ?",
                                    (task_id, row["run_id"], row["round"])).fetchall()
            by_member = {r["member_id"]: r for r in acpx_rows}
            for member in group["members"]:
                acpx = by_member.get(member["member_id"])
                if acpx:
                    receipt = json.loads(acpx["receipt_json"] or "{}")
                    member["acpx"] = {"request_id": acpx["request_id"],
                                      "dispatch_recorded": acpx["dispatch_json"] is not None,
                                      "delivery": receipt.get("delivery", "unknown" if acpx["dispatch_json"] else "not_dispatched"),
                                      "cleanup": acpx["cleanup"], "bridge_closed": bool(acpx["bridge_closed"]),
                                      **{k: receipt.get(k) for k in ("transport", "cancel_requested", "cancel_written", "cancel_acknowledged")}}
            return group

    @_retry_sqlite
    def review_group_ids(self, task_id: str, *, cursor: int, limit: int) -> tuple[list[int], int]:
        with self.tx(write=False) as con:
            rows = con.execute("SELECT id FROM review_groups WHERE task_id = ? AND id > ? ORDER BY id LIMIT ?",
                               (task_id, cursor, limit)).fetchall()
            total = con.execute("SELECT COUNT(*) FROM review_groups WHERE task_id = ?", (task_id,)).fetchone()[0]
            return [r["id"] for r in rows], total

    @_retry_sqlite
    def begin_review_group(self, task_id: str, run_id: str, round_num: int, *, product_id: str,
                           product_fingerprint: str, config_sha256: str, members: list[dict],
                           cross_review: bool = False) -> int:
        from ato.spec import canonical_json, sha256_bytes
        with self.tx(admission=True) as con:
            require(self._acpx_owner(con, task_id, run_id), "STOPPED", task_id)
            require(con.execute(f"SELECT 1 FROM acpx_reviews WHERE task_id = ? AND {_ACPX_UNRESOLVED}",
                                (task_id,)).fetchone() is None, "CLEANUP_BLOCKED", task_id)
            cur = con.execute("""INSERT INTO review_groups(task_id, run_id, round, product_id,
                                 product_fingerprint, config_sha256, policy, cross_review, created_at)
                                 VALUES (?, ?, ?, ?, ?, ?, 'all', ?, ?)""",
                              (task_id, run_id, round_num, product_id, product_fingerprint, config_sha256,
                               cross_review, time.time()))
            group_id = cur.lastrowid
            for position, member in enumerate(members):
                con.execute("""INSERT INTO review_members(group_id, member_id, position, config_sha256, config_json)
                               VALUES (?, ?, ?, ?, ?)""",
                            (group_id, member["id"], position, sha256_bytes(canonical_json(member)), json.dumps(member)))
                if cross_review:
                    con.execute("INSERT INTO review_responses(group_id, member_id) VALUES (?, ?)", (group_id, member["id"]))
            return group_id

    @classmethod
    def _owned_review_group(cls, con, task_id, group_id):
        from ato.spec import canonical_json, sha256_bytes
        group = con.execute("SELECT * FROM review_groups WHERE id = ? AND task_id = ?",
                            (group_id, task_id)).fetchone()
        if group and group["state"] == "running" and cls._acpx_owner(con, task_id, group["run_id"]):
            cfg = con.execute("SELECT reviewer_json FROM tasks WHERE id = ?", (task_id,)).fetchone()[0]
            if sha256_bytes(canonical_json(json.loads(cfg or "null"))) == group["config_sha256"]:
                return group
        return None

    @_retry_sqlite
    def review_group_owned(self, task_id: str, group_id: int) -> bool:
        with self.tx(write=False) as con:
            return self._owned_review_group(con, task_id, group_id) is not None

    @staticmethod
    def _review_turn_event(con, group, member_id, review_phase, kind, now):
        detail = {"group_id": group["id"], "round": group["round"], "member_id": member_id,
                  "review_phase": review_phase}
        con.execute("INSERT INTO events(task_id, run_id, kind, detail_json, created_at) VALUES (?, ?, ?, ?, ?)",
                    (group["task_id"], group["run_id"], kind, json.dumps(detail), now))

    @_retry_sqlite
    def start_review_member(self, task_id: str, group_id: int, member_id: str, *, review_phase="initial") -> bool:
        with self.tx(admission=True) as con:
            group = self._owned_review_group(con, task_id, group_id)
            if not group:
                return False
            response = review_phase == "response"
            table = "review_responses" if response else "review_members"
            if response:
                require(group["cross_review"], "INVALID_EVIDENCE", task_id)
                if con.execute("""SELECT COUNT(*) FROM review_members
                                  WHERE group_id = ? AND state = 'completed'""", (group_id,)).fetchone()[0] != 2:
                    return False
            if group["cross_review"]:
                next_member = con.execute(f"""SELECT m.member_id, t.state FROM review_members m JOIN {table} t
                                             USING(group_id, member_id) WHERE m.group_id = ? AND t.state != 'completed'
                                             ORDER BY m.position LIMIT 1""", (group_id,)).fetchone()
                if not next_member or (next_member["member_id"], next_member["state"]) != (member_id, "pending"):
                    return False
            now = time.time()
            changed = con.execute(f"""UPDATE {table} SET state = 'running', started_at = ?
                                      WHERE group_id = ? AND member_id = ? AND state = 'pending'""",
                                  (now, group_id, member_id)).rowcount == 1
            if changed and group["cross_review"]:
                self._review_turn_event(con, group, member_id, review_phase, "review_turn_started", now)
            return changed

    @_retry_sqlite
    def save_review_member(self, task_id: str, group_id: int, member_id: str, result, *, review_phase="initial") -> bool:
        with self.tx(admission=True) as con:
            group = self._owned_review_group(con, task_id, group_id)
            if not group:
                return False
            state = "completed" if result.ok else "error"
            error = None if result.ok else result.code
            receipt = json.dumps(result.verdict) if result.verdict and (result.ok or not group["cross_review"]) else None
            now = time.time()
            table, column = ("review_responses", "receipt_json") if review_phase == "response" else ("review_members", "verdict_json")
            changed = con.execute(f"""UPDATE {table} SET state = ?, {column} = ?, error = ?, session_id = ?,
                                      finished_at = ? WHERE group_id = ? AND member_id = ? AND state = 'running'""",
                                  (state, receipt, error, result.session_id, now, group_id, member_id)).rowcount == 1
            if changed and group["cross_review"]:
                kind = "review_turn_recorded" if result.ok else "review_turn_failed"
                self._review_turn_event(con, group, member_id, review_phase, kind, now)
            return changed

    @_retry_sqlite
    def interrupt_review_group(self, task_id: str, group_id: int, code: str, *, member_id=None, result=None) -> None:
        # Evidence only: never settle a task, grant approval, or overwrite completed members.
        with self.tx(admission=True) as con:
            row = con.execute("SELECT * FROM review_groups WHERE id = ? AND task_id = ?",
                              (group_id, task_id)).fetchone()
            if row is None or row["state"] != "running":
                return
            now = time.time()
            if member_id is not None and result is not None and not row["cross_review"]:
                from ato.adapters.base import has_secret, secret_values
                # Store a late receipt as unaccepted evidence only. Never revive a group.
                verdict = result.verdict if not has_secret(result.verdict, secret_values()) else None
                con.execute("""UPDATE review_members SET verdict_json = ?, session_id = ?
                               WHERE group_id = ? AND member_id = ? AND state = 'running'""",
                            (json.dumps(verdict) if verdict else None, result.session_id, group_id, member_id))
            con.execute("UPDATE review_groups SET state = 'incomplete', error = ?, finished_at = ? WHERE id = ?",
                        (code, now, group_id))
            con.execute("""UPDATE review_members SET state = CASE WHEN state = 'pending' THEN 'not_run' ELSE 'error' END,
                           error = ?, finished_at = ? WHERE group_id = ? AND state IN ('pending', 'running')""",
                        (code, now, group_id))
            if row["cross_review"]:
                con.execute("""UPDATE review_responses SET state = CASE WHEN state = 'pending' THEN 'not_run' ELSE 'error' END,
                               error = ?, finished_at = ? WHERE group_id = ? AND state IN ('pending', 'running')""",
                            (code, now, group_id))
                con.execute("""INSERT INTO events(task_id, run_id, kind, detail_json, created_at)
                               VALUES (?, ?, 'review_group_interrupted', ?, ?)""",
                            (task_id, row["run_id"], json.dumps({"group_id": group_id, "round": row["round"]}), now))

    @_retry_sqlite
    def finish_review_group(self, task_id: str, group_id: int) -> dict | None:
        from ato.joint_review import panel_verdict
        from ato.worktree import shared_links_for, tree_fingerprint
        snapshot = None
        with self.tx(write=False) as con:
            row = self._owned_review_group(con, task_id, group_id)
            if row is None:
                return None
        if row["cross_review"]:
            task = self.get_task(task_id)
            if host_git.enabled(task["spec"]):
                fingerprint = host_git.current_id(task).removeprefix("product-")
            else:
                fingerprint = tree_fingerprint(task["worktree_path"], ignored=shared_links_for(task))
            snapshot = (task["revision"], row["product_id"], fingerprint)
        with self.tx(admission=True) as con:
            row = self._owned_review_group(con, task_id, group_id)
            if row is None:
                return None
            task = con.execute("SELECT * FROM tasks WHERE id = ?", (task_id,)).fetchone()
            require(con.execute(f"SELECT 1 FROM acpx_reviews WHERE task_id = ? AND {_ACPX_UNRESOLVED}",
                                (task_id,)).fetchone() is None, "CLEANUP_BLOCKED", task_id)
            if row["cross_review"]:
                require(snapshot == (task["revision"], row["product_id"], row["product_fingerprint"]),
                        "PRODUCT_CHANGED", task_id)
            verdict = panel_verdict(self._decode_group(con, row), json.loads(task["reviewer_json"]))
            now = time.time()
            con.execute("UPDATE review_groups SET state = 'completed', verdict_json = ?, finished_at = ? WHERE id = ?",
                        (json.dumps(verdict), now, group_id))
            con.execute("""INSERT INTO reviews(task_id, run_id, round, reviewer_kind, verdict, verdict_json,
                           product_id, reviewer_sha256, created_at) VALUES (?, ?, ?, 'panel', ?, ?, ?, ?, ?)""",
                        (task_id, row["run_id"], row["round"], verdict["verdict"], json.dumps(verdict),
                         row["product_id"], row["config_sha256"], now))
            return verdict

    @staticmethod
    def _require_panel_approval(con, task_id: str, run_id: str, product: dict | None,
                                cfg: dict | None, revision: int, snapshot: tuple[int, str] | None) -> None:
        from ato.spec import canonical_json, sha256_bytes
        if not cfg or "members" not in cfg:
            return
        require(product is not None and snapshot == (revision, product["product_id"]), "PRODUCT_CHANGED", task_id)
        require(Store._acpx_owner(con, task_id, run_id), "STOPPED", task_id)
        require(con.execute(f"SELECT 1 FROM acpx_reviews WHERE task_id = ? AND {_ACPX_UNRESOLVED}",
                            (task_id,)).fetchone() is None, "CLEANUP_BLOCKED", task_id)
        group = con.execute("""SELECT g.*, r.outcome FROM review_groups g JOIN runs r ON r.id = g.run_id
                               WHERE g.task_id = ? ORDER BY g.id DESC LIMIT 1""", (task_id,)).fetchone()
        require(group is not None and group["state"] == "completed" and product is not None
                and group["product_id"] == product["product_id"]
                and group["config_sha256"] == sha256_bytes(canonical_json(cfg))
                and json.loads(group["verdict_json"])["verdict"] == "approve"
                and (group["run_id"] == run_id or group["outcome"] == "completed"
                     or (product.get("host_finalization", {}).get("state") == "completed"
                         and product["host_finalization"]["verified_run_id"] == group["run_id"]
                         and product["host_finalization"]["product_id"] == group["product_id"])),
                "INVALID_EVIDENCE", task_id)
        from ato.joint_review import panel_approval_valid
        require(panel_approval_valid(Store._decode_group(con, group), cfg), "INVALID_EVIDENCE", task_id)

    def add_review(self, task_id: str, run_id: str, round_num: int, reviewer_kind: str,
                   verdict: dict, session_id: str | None = None, *, product_id: str,
                   reviewer_sha256: str) -> None:
        now = time.time()
        def op():
            with self.tx(write=True) as con:
                con.execute(
                    """INSERT INTO reviews(task_id, run_id, round, reviewer_kind, verdict, verdict_json,
                                            session_id, product_id, reviewer_sha256, created_at)
                       VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)""",
                    (task_id, run_id, round_num, reviewer_kind, verdict["verdict"],
                     json.dumps(verdict, ensure_ascii=False), session_id, product_id, reviewer_sha256, now),
                )
        _retry(op)

    def latest_review(self, task_id: str) -> dict | None:
        def op():
            with self.tx(write=False) as con:
                row = con.execute(
                    "SELECT * FROM reviews WHERE task_id = ? ORDER BY id DESC LIMIT 1", (task_id,)
                ).fetchone()
                if row is None:
                    return None
                d = dict(row)
                d["detail"] = json.loads(d.pop("verdict_json"))
                return d
        return _retry(op)

    def create_question(self, task_id: str, kind: str, question: str, reason: str,
                        continuation: str | None = None, purpose_ref: str | None = None,
                        *, publish: bool = False) -> dict:
        qid = new_id("request")
        now = time.time()
        def op():
            with self.tx(admission=publish) as con:
                con.execute(
                    """INSERT INTO questions(id, task_id, kind, question, reason, continuation, purpose_ref, state, created_at)
                       VALUES (?, ?, ?, ?, ?, ?, ?, 'open', ?)""",
                    (qid, task_id, kind, question, reason, continuation, purpose_ref, now),
                )
                if publish:
                    task = con.execute("SELECT origin_kind, origin_session_id FROM tasks WHERE id = ?",
                                       (task_id,)).fetchone()
                    con.execute("""INSERT INTO events(task_id, kind, detail_json, created_at)
                                   VALUES (?, 'question_opened', ?, ?)""",
                                (task_id, json.dumps({"request_id": qid, "kind": kind}), now))
                    con.execute("""UPDATE tasks SET status='waiting_input', reason='NEEDS_INPUT',
                                   next_step=?, revision=revision+1, updated_at=? WHERE id=?
                                   AND stop_requested=0 AND status NOT IN ('completed', 'stopped')""",
                                (f"Answer {qid} via `ato answer {qid} --answer ...`", now, task_id))
                    if task["origin_kind"] == "codex" and task["origin_session_id"]:
                        self._insert_notification(
                            con, dedupe_key=f"question:{qid}", task_id=task_id, kind="question",
                            target_session=task["origin_session_id"],
                            body=f"ATO 任务 {task_id} 需要你的确认 ({qid}): {question[:200]}。"
                                 "请用 ato inbox 查看并用 ato answer 回复。",
                        )
        _retry(op)
        return self.get_question(qid)

    def get_question(self, request_id: str) -> dict:
        require_id(request_id, "request")
        def op():
            with self.tx(write=False) as con:
                row = con.execute("SELECT * FROM questions WHERE id = ?", (request_id,)).fetchone()
                require(row is not None, "NOT_FOUND")
                return dict(row)
        return _retry(op)

    def list_questions(self, task_id: str | None = None, *, state: str | None = None) -> list[dict]:
        def op():
            with self.tx(write=False) as con:
                clauses, vals = [], []
                if task_id is not None:
                    clauses.append("task_id = ?")
                    vals.append(task_id)
                if state is not None:
                    clauses.append("state = ?")
                    vals.append(state)
                where = (" WHERE " + " AND ".join(clauses)) if clauses else ""
                rows = con.execute(f"SELECT * FROM questions{where} ORDER BY created_at ASC", vals).fetchall()
                return [dict(r) for r in rows]
        return _retry(op)

    @staticmethod
    def _require_answerable(row, answer: str) -> None:
        require(row is not None, "NOT_FOUND")
        if row["state"] == "answered":
            require(row["answer"] == answer, "DECISION_CONFLICT")
        else:
            require(row["state"] == "open", "STALE_REQUEST")

    def validate_answer(self, request_id: str, task_id: str, answer: str) -> None:
        row = self.get_question(request_id)
        require(row["task_id"] == task_id, "NOT_FOUND")
        require(isinstance(answer, str) and bool(answer.strip())
                and len(answer.encode("utf-8")) <= 8192 and "\x00" not in answer, "USAGE")
        self._require_answerable(row, answer)

    def answer_question(self, request_id: str, answer: str) -> dict:
        now = time.time()
        def op():
            with self.tx(write=True) as con:
                row = con.execute("SELECT * FROM questions WHERE id = ?", (request_id,)).fetchone()
                self._require_answerable(row, answer)
                if row["state"] == "answered":
                    return
                con.execute(
                    "UPDATE questions SET answer = ?, state = 'answered', answered_at = ? WHERE id = ?",
                    (answer, now, request_id),
                )
        _retry(op)
        return self.get_question(request_id)

    @staticmethod
    def _insert_notification(con, *, dedupe_key: str, task_id: str, kind: str,
                             target_session: str | None, body: str, initial_state: str = "pending") -> None:
        now = time.time()
        con.execute(
            """INSERT OR IGNORE INTO notifications
               (id, dedupe_key, task_id, kind, target_session, body, state, created_at, updated_at, delivery_json)
               VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '{}')""",
            (new_id("notice"), dedupe_key, task_id, kind, target_session, body, initial_state, now, now),
        )

    def enqueue_notification(self, *, dedupe_key: str, task_id: str, kind: str,
                             target_session: str | None, body: str, initial_state: str = "pending") -> dict:
        def op():
            with self.tx(admission=True) as con:
                self._insert_notification(con, dedupe_key=dedupe_key, task_id=task_id, kind=kind,
                                          target_session=target_session, body=body, initial_state=initial_state)
                row = con.execute("SELECT * FROM notifications WHERE dedupe_key = ?", (dedupe_key,)).fetchone()
                return self._notification_row(row)
        return _retry(op)

    @staticmethod
    def _notification_row(row):
        result = dict(row)
        result.pop("delivery_json")
        if result["state"] == "claimed":
            result["receipt_id"] = None
        return result

    @staticmethod
    def public_notification_error(error: str | None, state: str) -> str | None:
        if error is None or error in _NOTICE_PUBLIC_ERRORS:
            return error
        return "DELIVERY_UNCONFIRMED" if state == "unknown" else "DELIVERY_FAILED"

    def pending_notifications(self) -> list[dict]:
        def op():
            with self.tx(write=False) as con:
                rows = con.execute(
                    """SELECT n.* FROM notifications n JOIN tasks t ON t.id=n.task_id
                       WHERE t.origin_kind <> 'workflow' AND n.delivery_json IS NOT NULL AND
                       (n.state='pending' OR (n.state='claimed' AND n.updated_at < ?))
                       ORDER BY n.created_at ASC""", (time.time() - NOTICE_CLAIM_SECONDS,)
                ).fetchall()
                return [self._notification_row(r) for r in rows]
        return _retry(op)

    @staticmethod
    def _delivery_row(con, notice_id):
        return con.execute("""SELECT n.*, t.origin_kind, t.origin_session_id, t.repo_root, t.repo_key,
                                     t.active_run_id, t.stop_requested, t.status AS task_status
                              FROM notifications n JOIN tasks t ON t.id=n.task_id
                              WHERE n.id=? AND n.delivery_json IS NOT NULL""", (notice_id,)).fetchone()

    @staticmethod
    def _delivery_binding(row):
        return sha256_bytes(canonical_json([row[key] for key in (*_NOTICE_PAYLOAD, *_NOTICE_ORIGIN)]))

    @classmethod
    def _matching_notification_claim(cls, row, claim, now):
        return (row is not None and row["state"] == "claimed"
                and row["updated_at"] >= now - NOTICE_CLAIM_SECONDS
                and json.loads(row["delivery_json"]) == {"claim": claim, "binding": cls._delivery_binding(row)})

    @_retry_sqlite
    def claim_notification_delivery(self, notice: dict) -> str | None:
        with self.tx(admission=True) as con:
            now = time.time()
            row = self._delivery_row(con, notice["id"])
            if row is None or row["origin_kind"] == "workflow" or row["kind"] not in _NOTICE_KINDS:
                return None
            if any(row[key] != notice[key] for key in _NOTICE_PAYLOAD):
                return None
            if row["state"] != "pending" and not (row["state"] == "claimed"
                                                 and row["updated_at"] < now - NOTICE_CLAIM_SECONDS):
                return None
            claim = new_id("claim")
            binding = self._delivery_binding(row)
            con.execute("""UPDATE notifications SET state='claimed', receipt_id=NULL, error=NULL,
                           updated_at=?, delivery_json=? WHERE id=?""",
                        (now, json.dumps({"claim": claim, "binding": binding}), row["id"]))
            return claim

    @_retry_sqlite
    def begin_notification_delivery(self, notice_id: str, claim: str, *, parent_target: str | None = None,
                                    parent_exception: tuple[str | None, str] | None = None) -> str | None:
        """Commit the attempt before crossing the external send boundary."""
        with self.tx(admission=True) as con:
            row = self._delivery_row(con, notice_id)
            now = time.time()
            if not self._matching_notification_claim(row, claim, now):
                return None
            target = row["target_session"]
            kind = row["kind"]
            if kind == "parent_task_completion" or kind in _PARENT_EXCEPTION_KINDS:
                origin_matches = row["origin_kind"] == "child_task" and parent_target == target
            else:
                origin_matches = row["origin_kind"] == "codex" and row["origin_session_id"] == target
            if not target or not origin_matches or kind not in _NOTICE_KINDS:
                return None
            error = None
            if kind == "question" and not con.execute("""SELECT 1 FROM questions
                    WHERE id=? AND task_id=? AND state='open'""",
                    (row["dedupe_key"].removeprefix("question:"), row["task_id"])).fetchone():
                error = "QUESTION_NOT_OPEN"
            if kind in _PARENT_EXCEPTION_KINDS:
                if parent_exception is None:
                    return None
                run, phase = parent_exception
                if run and (row["stop_requested"] or row["active_run_id"] != run):
                    error = "PARENT_EXCEPTION_RESOLVED"
                if phase == "waiting_input" and (
                    row["task_status"] != "waiting_input" or not con.execute(
                        "SELECT 1 FROM questions WHERE task_id=? AND state='open' LIMIT 1", (row["task_id"],)
                    ).fetchone()
                ):
                    error = "PARENT_EXCEPTION_RESOLVED"
            if kind == "watchdog" and row["dedupe_key"].startswith("watchdog:") and not con.execute(
                "SELECT 1 FROM watchdog_alerts WHERE id=? AND task_id=? AND state='active'",
                (row["dedupe_key"].removeprefix("watchdog:"), row["task_id"]),
            ).fetchone():
                error = "WATCHDOG_RESOLVED"
            if error:
                con.execute("""UPDATE notifications SET state='cancelled', error=?,
                               updated_at=?, delivery_json='{}' WHERE id=?""", (error, now, notice_id))
                return None
            attempt = new_id("claim")
            binding = self._delivery_binding(row)
            con.execute("""UPDATE notifications SET state='unknown', error='DELIVERY_UNCONFIRMED',
                           updated_at=?, delivery_json=? WHERE id=?""",
                        (now, json.dumps({"attempt": attempt, "binding": binding}), notice_id))
            return attempt

    @_retry_sqlite
    def finish_notification_delivery(self, notice: dict, attempt: str, *,
                                     target_session: str, receipt_id: str | None) -> bool:
        """Settle a queue witness against the attempt and binding committed by begin."""
        from ato.codex_notify import queue_message_id

        receipt = queue_message_id(receipt_id)
        if receipt is None or receipt == queue_message_id(target_session) or notice["target_session"] != target_session:
            return False
        with self.tx(admission=True) as con:
            row = self._delivery_row(con, notice["id"])
            if row is None or any(row[key] != notice[key] for key in _NOTICE_PAYLOAD):
                return False
            if json.loads(row["delivery_json"]) != {"attempt": attempt, "binding": self._delivery_binding(row)}:
                return False
            if row["state"] == "sent":
                return row["receipt_id"] == receipt
            if row["state"] != "unknown":
                return False
            con.execute("""UPDATE notifications SET state='sent', receipt_id=?, error=NULL, updated_at=?
                           WHERE id=?""", (receipt, time.time(), row["id"]))
            return True

    @_retry_sqlite
    def update_notification(self, notice_id: str, *, state: str, claim: str | None = None,
                            error: str | None = None) -> bool:
        """Apply a pre-send disposition or release a claim before begin."""
        require(state in _NOTICE_DISPOSITIONS or (state == "pending" and claim is not None), "USAGE")
        with self.tx(admission=True) as con:
            row = self._delivery_row(con, notice_id)
            now = time.time()
            if row is None or not (claim is None and row["state"] == "pending"
                                   or claim is not None and self._matching_notification_claim(row, claim, now)):
                return False
            con.execute("""UPDATE notifications SET state=?, error=?, updated_at=?, delivery_json='{}'
                           WHERE id=?""", (state, error, now, notice_id))
            return True

    def list_notifications(self, task_id: str | None = None) -> list[dict]:
        def op():
            with self.tx(write=False) as con:
                if task_id:
                    rows = con.execute("SELECT * FROM notifications WHERE task_id = ? ORDER BY created_at ASC",
                                       (task_id,)).fetchall()
                else:
                    rows = con.execute("SELECT * FROM notifications ORDER BY created_at ASC").fetchall()
                return [self._notification_row(r) for r in rows]
        return _retry(op)

    def notification_counts(self) -> dict[str, int]:
        def op():
            with self.tx(write=False) as con:
                rows = con.execute("SELECT state, COUNT(*) AS n FROM notifications GROUP BY state").fetchall()
                return {r["state"]: r["n"] for r in rows}
        return _retry(op)

    def append_event(self, task_id: str, kind: str, detail: dict, *, run_id: str | None = None,
                     durable: bool = False) -> None:
        now = time.time()
        def op():
            with self.tx(write=True, admission=durable) as con:
                con.execute(
                    "INSERT INTO events(task_id, run_id, kind, detail_json, created_at) VALUES (?, ?, ?, ?, ?)",
                    (task_id, run_id, kind, json.dumps(detail, ensure_ascii=False), now),
                )
        _retry(op)

    def list_events(self, task_id: str, *, limit: int = 200, cursor: int | None = None,
                    run_id: str | None = None, kinds: tuple[str, ...] = ()) -> list[dict]:
        conditions = ["task_id = ?"]
        params = [task_id]
        if run_id is not None:
            conditions.append("run_id = ?")
            params.append(run_id)
        if kinds:
            conditions.append("kind IN (" + ", ".join("?" for _ in kinds) + ")")
            params.extend(kinds)
        if cursor is not None:
            conditions.append("id > ?")
            params.append(cursor)
        order = "DESC" if cursor is None else "ASC"

        def op():
            with self.tx(write=False) as con:
                rows = con.execute(
                    "SELECT id, run_id, kind, detail_json, created_at FROM events WHERE "
                    + " AND ".join(conditions) + f" ORDER BY id {order} LIMIT ?", (*params, limit),
                ).fetchall()
                if cursor is None:
                    rows.reverse()
                return [
                    {"id": r["id"], "run_id": r["run_id"], "kind": r["kind"],
                     "detail": json.loads(r["detail_json"]), "created_at": r["created_at"]}
                    for r in rows
                ]
        return _retry(op)

    def get_watchdog(self, task_id: str) -> tuple[dict | None, list[dict]]:
        def op():
            with self.tx(write=False) as con:
                st = con.execute("SELECT * FROM watchdog_state WHERE task_id = ?", (task_id,)).fetchone()
                alerts = con.execute(
                    """SELECT a.*, n.state AS delivery_state, n.error AS delivery_error FROM watchdog_alerts a
                       LEFT JOIN notifications n ON n.dedupe_key = 'watchdog:' || a.id
                           AND n.task_id=a.task_id AND n.kind='watchdog'
                       WHERE a.task_id=? ORDER BY a.first_seen ASC""", (task_id,)
                ).fetchall()
                state_dict = None
                if st is not None:
                    state_dict = dict(st)
                    state_dict["evidence_complete"] = bool(state_dict["evidence_complete"])
                    state_dict["metrics"] = json.loads(state_dict.pop("metrics_json")) if state_dict["metrics_json"] else None
                    state_dict["pending"] = json.loads(state_dict.pop("pending_json") or "{}")
                alert_list = []
                for a in alerts:
                    item = dict(a)
                    delivery_state = item.pop("delivery_state")
                    delivery_error = item.pop("delivery_error")
                    if delivery_state is not None:
                        item["notification_state"] = delivery_state
                        item["notification_error"] = delivery_error
                    item["evidence"] = json.loads(item.pop("evidence_json"))
                    alert_list.append(item)
                return state_dict, alert_list
        return _retry(op)

    def save_watchdog(self, task_id: str, state: dict, alerts: list[dict]) -> None:
        def op():
            with self.tx(write=True) as con:
                con.execute(
                    """INSERT INTO watchdog_state
                       (task_id, revision, run_id, status, sampled_at, sample_error, diff_error,
                        evidence_complete, last_progress_at, progress_hash, metrics_json, pending_json)
                       VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
                       ON CONFLICT(task_id) DO UPDATE SET
                        revision=excluded.revision, run_id=excluded.run_id, status=excluded.status,
                        sampled_at=excluded.sampled_at, sample_error=excluded.sample_error,
                        diff_error=excluded.diff_error, evidence_complete=excluded.evidence_complete,
                        last_progress_at=excluded.last_progress_at, progress_hash=excluded.progress_hash,
                        metrics_json=excluded.metrics_json, pending_json=excluded.pending_json""",
                    (task_id, state.get("revision"), state.get("run_id"), state.get("status"),
                     state.get("sampled_at"), state.get("sample_error"), state.get("diff_error"),
                     1 if state.get("evidence_complete") else 0, state.get("last_progress_at"),
                     state.get("progress_hash"),
                     json.dumps(state["metrics"]) if state.get("metrics") is not None else None,
                     json.dumps(state.get("pending") or {})),
                )
                con.execute("DELETE FROM watchdog_alerts WHERE task_id = ?", (task_id,))
                for a in alerts:
                    con.execute(
                        """INSERT INTO watchdog_alerts
                           (id, task_id, run_id, code, state, evidence_json, first_seen, last_seen,
                            resolved_at, notification_state, notification_error)
                           VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)""",
                        (a["id"], task_id, a.get("run_id"), a["code"], a["state"],
                         json.dumps(a["evidence"], ensure_ascii=False), a["first_seen"], a["last_seen"],
                         a.get("resolved_at"), a.get("notification_state", "pending"),
                         a.get("notification_error")),
                    )
        _retry(op)
