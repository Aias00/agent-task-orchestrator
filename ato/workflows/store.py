"""SQLite intent journal plus OS leases. No two-database atomicity is assumed."""
from __future__ import annotations

from contextlib import closing, contextmanager, nullcontext
import fcntl
import json
import os
from pathlib import Path
import sqlite3
import time
import uuid

from ato import config
from ato.spec import TaskError, canonical_json, require, require_id
from ato.workflows.spec import FINAL, digest
from ato.workflows.collaboration import capture
from ato.task_identity import current_parent, new_parent_id, require_parent


SCHEMA_VERSION = 3
ACTIVE = """(status NOT IN ('completed', 'stopped', 'blocked', 'waiting_input')
             OR (stop_requested = 1 AND status != 'stopped'))
            AND COALESCE(json_extract(state_json, '$.cluster_mirror'), 0) = 0"""


def stable_task_id(workflow_id: str, node: str) -> str:
    return "task-" + uuid.uuid5(uuid.NAMESPACE_URL, workflow_id + "/" + node).hex


class WorkflowStore:
    def __init__(self, task_db: Path, *, readonly=False):
        self.path = Path(task_db).with_name(Path(task_db).stem + "-workflows.db")
        self.task_db = Path(task_db)
        self.locks = self.path.parent / (self.path.stem + "-locks")
        self.version = 0
        if self.path.exists():
            with self.connection(write=False) as con:
                self.version = con.execute("PRAGMA user_version").fetchone()[0]
            require(self.version in (2, SCHEMA_VERSION) or (not readonly and self.version == 0), "UNSUPPORTED_VERSION")
        if readonly:
            return
        config.ensure_private_dir(self.locks)
        if self.version == SCHEMA_VERSION:
            return
        self.version = SCHEMA_VERSION
        # Changing journal mode cannot run inside the DDL transaction. Serialize initializers
        # across both operations and recheck the version after acquiring the lock.
        with (self.locks / "schema.lock").open("a+") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            fd = os.open(self.path, os.O_CREAT | os.O_RDWR, 0o600)
            os.close(fd)
            os.chmod(self.path, 0o600)
            with self.connection(write=True) as con:
                version = con.execute("PRAGMA user_version").fetchone()[0]
                require(version in (0, 2, SCHEMA_VERSION), "UNSUPPORTED_VERSION")
                if version == SCHEMA_VERSION:
                    return
                if version == 0:
                    con.execute("PRAGMA journal_mode=WAL")
                con.execute("BEGIN IMMEDIATE")
                if version == 0:
                    con.execute("""CREATE TABLE workflows (
                        id TEXT PRIMARY KEY, owner TEXT NOT NULL, request_key TEXT NOT NULL,
                        request_digest TEXT NOT NULL, spec_json TEXT NOT NULL, spec_digest TEXT NOT NULL,
                        state_json TEXT NOT NULL, stop_requested INTEGER NOT NULL DEFAULT 0,
                        control_epoch INTEGER NOT NULL DEFAULT 0,
                        created_at REAL NOT NULL, updated_at REAL NOT NULL, status TEXT NOT NULL,
                        UNIQUE(owner, request_key))""")
                    con.execute("CREATE INDEX workflows_status ON workflows(status, stop_requested, created_at)")
                    con.execute("CREATE TABLE workflow_tasks(task_id TEXT PRIMARY KEY, workflow_id TEXT NOT NULL)")
                    con.execute("CREATE INDEX workflow_tasks_workflow ON workflow_tasks(workflow_id)")
                else:
                    con.execute("DROP INDEX IF EXISTS workflows_active")
                con.execute(f"CREATE INDEX workflows_active ON workflows(created_at DESC, id) WHERE {ACTIVE}")
                con.execute(f"PRAGMA user_version={SCHEMA_VERSION}")
                con.commit()

    @contextmanager
    def connection(self, *, write):
        uri = self.path.absolute().as_uri() + ("?mode=rw" if write else "?mode=ro")
        con = sqlite3.connect(uri, uri=True, timeout=30, isolation_level=None)
        try:
            con.row_factory = sqlite3.Row
            if write:
                con.execute("PRAGMA synchronous=FULL")
            yield con
        finally:
            con.close()

    @contextmanager
    def tx(self, *, write=True):
        with self.connection(write=write) as con:
            con.execute("BEGIN IMMEDIATE" if write else "BEGIN")
            yield con
            con.commit()

    @contextmanager
    def lease(self, identity: str, *, blocking: bool = False, timeout=None):
        require_id(identity, "task")
        require(not self.get(identity)["state"].get("cluster_mirror"), "FORBIDDEN")
        config.ensure_private_dir(self.locks)
        deadline = time.monotonic() + timeout if timeout is not None else None
        flags = fcntl.LOCK_EX | (0 if blocking and deadline is None else fcntl.LOCK_NB)
        with (self.locks / (identity + ".lock")).open("a+") as stream:
            os.chmod(stream.name, 0o600)
            while True:
                try:
                    fcntl.flock(stream, flags)
                    break
                except BlockingIOError:
                    remaining = deadline - time.monotonic() if deadline is not None else 0
                    if remaining <= 0:
                        raise TaskError("BUSY") from None
                    time.sleep(min(.025, remaining))
            try:
                yield
            finally:
                fcntl.flock(stream, fcntl.LOCK_UN)

    def find(self, owner, key, request_digest):
        with self.tx(write=False) as con:
            row = con.execute("SELECT * FROM workflows WHERE owner=? AND request_key=?", (owner, key)).fetchone()
        if row is None:
            return None
        require(current_parent(row), "LEGACY_TASK_STATE")
        require(row["request_digest"] == request_digest, "IDEMPOTENCY_CONFLICT")
        return require_parent(self._decode(row), "local")

    def create(self, doc, *, owner, key, request_digest, origin):
        identity = new_parent_id()
        now = time.time()
        nodes = {name: {"task_id": stable_task_id(identity, name), "state": "pending", "run_id": None,
                        "manifest": None, "artifact": None, "error": None, "generation": 0, "history": []}
                 for name in [*doc["order"], FINAL]}
        state = {"status": "queued", "reason": None, "nodes": nodes, "origin": origin,
                 "notification": None, "backend": "local", "format_version": 1}
        with self.tx() as con:
            existing = con.execute("SELECT * FROM workflows WHERE owner=? AND request_key=?", (owner, key)).fetchone()
            if existing:
                require(current_parent(existing), "LEGACY_TASK_STATE")
                require(existing["request_digest"] == request_digest, "IDEMPOTENCY_CONFLICT")
                return require_parent(self._decode(existing), "local")
            self.check_admission(con)
            self.reserve_identities(con, identity, [n["task_id"] for n in nodes.values()])
            con.execute("INSERT INTO workflows VALUES (?, ?, ?, ?, ?, ?, ?, 0, 0, ?, ?, ?)",
                        (identity, owner, key, request_digest, canonical_json(doc).decode(), digest(doc),
                         canonical_json(state).decode(), now, now, state["status"]))
            con.executemany("INSERT INTO workflow_tasks VALUES (?, ?)",
                            ((node["task_id"], identity) for node in nodes.values()))
        return self.get(identity)

    def check_admission(self, con=None):
        with (self.tx(write=False) if con is None else nullcontext(con)) as db:
            require(not db.execute("""SELECT 1 FROM workflows WHERE id LIKE 'workflow-%'
                AND status NOT IN ('completed','stopped') AND coalesce(json_extract(state_json, '$.cluster_mirror'), 0)=0
                LIMIT 1""").fetchone(), "LEGACY_TASK_STATE")

    def reserve_identities(self, con, identity, children):
        ids = [identity, *children]
        require(len(ids) == len(set(ids)), "TASK_ID_COLLISION")
        if self.task_db.exists():
            uri = self.task_db.absolute().as_uri() + "?mode=ro"
            with closing(sqlite3.connect(uri, uri=True)) as tasks:
                rows = tasks.execute(
                    f"SELECT id FROM tasks WHERE id IN ({','.join('?' for _ in ids)})", ids).fetchall()
            require(not rows, "TASK_ID_COLLISION")
        for task_id in ids:
            require(not con.execute("""SELECT 1 FROM workflow_tasks WHERE task_id=?
                UNION ALL SELECT 1 FROM workflows WHERE id=? LIMIT 1""",
                (task_id, task_id)).fetchone(), "TASK_ID_COLLISION")

    def _decode(self, row):
        out = dict(row)
        out["spec"] = json.loads(out.pop("spec_json"))
        require(digest(out["spec"]) == out["spec_digest"], "STATE_CORRUPT")
        out["state"] = json.loads(out.pop("state_json"))
        out["stop_requested"] = bool(out["stop_requested"])
        return out

    def get(self, identity):
        row = self.lookup(identity)
        require(row is not None, "NOT_FOUND")
        return row

    def lookup(self, identity):
        require_id(identity, "task")
        if self.version == 0:
            return None
        with self.tx(write=False) as con:
            row = con.execute("SELECT * FROM workflows WHERE id=?", (identity,)).fetchone()
        return require_parent(self._decode(row)) if row else None

    def is_stop_requested(self, identity, *, connection=None):
        require_id(identity, "task")
        with (self.tx(write=False) if connection is None else nullcontext(connection)) as con:
            row = con.execute("SELECT stop_requested FROM workflows WHERE id=?", (identity,)).fetchone()
            require(row is not None, "NOT_FOUND")
            return bool(row[0])

    def list_active(self, limit=100, offset=0, *, before=None):
        """Scheduler candidates. Loading and verifying each document is the lease holder's job."""
        if self.version == 0:
            return []
        from ato.workflows.conflict_repair import repair_parents

        # Newly discovered and historical conflicts need a tick even when the
        # ordinary task scheduler has no runnable child.
        parents = repair_parents()
        allowed = sorted(parents or ())
        filter_ids = f"AND workflows.id IN ({','.join('?' for _ in allowed)})" if allowed else ""
        reopen = f""" OR ((json_extract(r.value,'$.reason')='REPAIR_NOT_AUTHORIZED'
            OR (json_extract(r.value,'$.reason')='REPAIR_WORKER_UNAVAILABLE'
                AND coalesce(json_extract(r.value,'$.selection_version'),0)=0)) {filter_ids})""" if parents is None or allowed else ""
        conflict = f"""status IN ('blocked','waiting_input') AND stop_requested=0
            AND coalesce(json_extract(state_json, '$.cluster_mirror'),0)=0
            AND EXISTS (SELECT 1 FROM json_each(state_json,'$.nodes') n
                LEFT JOIN json_each(n.value,'$.conflict_repairs') r ON r.key =
                   'parent-conflict:' || workflows.id || ':' || json_extract(n.value,'$.task_id') || ':' ||
                   json_extract(n.value,'$.generation') || ':' || json_extract(n.value,'$.manifest.conflict.previous_head') ||
                   ':' || json_extract(n.value,'$.manifest.conflict.commit')
                WHERE json_extract(n.value,'$.state')='integration_conflict'
                AND (r.value IS NULL OR json_extract(r.value,'$.state') IN ('running','ready') {reopen}))"""
        where = f"id LIKE 'task-%' AND json_type(state_json, '$.graph_revisions') IS NULL AND (({ACTIVE}) OR ({conflict}))"
        params = allowed
        if before is not None:
            stamp, identity = before
            where += " AND (created_at < ? OR (created_at = ? AND id > ?))"
            params.extend((stamp, stamp, identity))
        with self.tx(write=False) as con:
            rows = con.execute(f"""SELECT id, status, stop_requested, created_at,
                json_extract(state_json, '$.cluster_mirror') AS cluster_mirror FROM workflows WHERE {where}
                ORDER BY created_at DESC, id LIMIT ? OFFSET ?""", (*params, limit, offset)).fetchall()
        return [dict(row) for row in rows]

    def list(self, *, limit=100, offset=0):
        if self.version == 0:
            return []
        with self.tx(write=False) as con:
            rows = con.execute("SELECT * FROM workflows WHERE id LIKE 'task-%' ORDER BY created_at DESC, id LIMIT ? OFFSET ?",
                               (limit, offset)).fetchall()
        return [self._decode(row) for row in rows]

    def save(self, workflow, *, connection=None):
        # Caller holds the workflow lease. STOP lives in a separate column and cannot be overwritten.
        with (self.tx() if connection is None else nullcontext(connection)) as con:
            from ato.workflows import conflict_notice

            capture(workflow)
            control = con.execute(f"""SELECT stop_requested, control_epoch,
                json_extract(state_json, '$.receipt_outbox.{conflict_notice.FIELD}') AS notice_journal
                FROM workflows WHERE id=?""", (workflow["id"],)).fetchone()
            if control["notice_journal"]:
                workflow["state"]["receipt_outbox"][conflict_notice.FIELD] = json.loads(control["notice_journal"])
            conflict_notice.capture({**workflow, "stop_requested": bool(control["stop_requested"]),
                                     "control_epoch": control["control_epoch"]})
            con.execute("UPDATE workflows SET state_json=?, status=?, updated_at=? WHERE id=?",
                        (canonical_json(workflow["state"]).decode(), workflow["state"]["status"],
                         time.time(), workflow["id"]))

    def stop(self, identity, value=True, *, expected_epoch=None, connection=None):
        with (self.tx() if connection is None else nullcontext(connection)) as con:
            row = con.execute("SELECT control_epoch, state_json FROM workflows WHERE id=?", (identity,)).fetchone()
            require(row is not None, "NOT_FOUND")
            require(not json.loads(row["state_json"]).get("cluster_mirror"), "FORBIDDEN")
            require(expected_epoch is None or row["control_epoch"] == expected_epoch, "BUSY")
            con.execute("UPDATE workflows SET stop_requested=?, control_epoch=control_epoch+1, updated_at=? WHERE id=?",
                        (int(value), time.time(), identity))

    def member(self, task_id):
        if self.version == 0:
            return None
        with self.tx(write=False) as con:
            row = con.execute("""SELECT w.* FROM workflow_tasks t JOIN workflows w ON w.id=t.workflow_id
                                 WHERE t.task_id=?""", (task_id,)).fetchone()
        return self._decode(row) if row else None



def membership(tasks, task_id):
    return WorkflowStore(tasks.db_file, readonly=True).member(task_id)
