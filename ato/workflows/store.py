"""SQLite intent journal plus OS leases. No two-database atomicity is assumed."""
from __future__ import annotations

from contextlib import contextmanager
import fcntl
import json
import os
from pathlib import Path
import sqlite3
import time
import uuid

from ato import config
from ato.spec import canonical_json, require, require_id
from ato.workflows.spec import FINAL, digest


def stable_task_id(workflow_id: str, node: str) -> str:
    return "task-" + uuid.uuid5(uuid.NAMESPACE_URL, workflow_id + "/" + node).hex


class WorkflowStore:
    def __init__(self, task_db: Path):
        self.path = Path(task_db).with_name(Path(task_db).stem + "-workflows.db")
        self.locks = config.ensure_private_dir(self.path.parent / (self.path.stem + "-locks"))
        fd = os.open(self.path, os.O_CREAT | os.O_RDWR, 0o600)
        os.close(fd)
        os.chmod(self.path, 0o600)
        with self.tx() as con:
            version = con.execute("PRAGMA user_version").fetchone()[0]
            require(version in (0, 1), "UNSUPPORTED_VERSION")
            con.execute("""CREATE TABLE IF NOT EXISTS workflows (
                id TEXT PRIMARY KEY, owner TEXT NOT NULL, request_key TEXT NOT NULL,
                request_digest TEXT NOT NULL, spec_json TEXT NOT NULL, spec_digest TEXT NOT NULL,
                state_json TEXT NOT NULL, stop_requested INTEGER NOT NULL DEFAULT 0,
                control_epoch INTEGER NOT NULL DEFAULT 0,
                created_at REAL NOT NULL, updated_at REAL NOT NULL,
                UNIQUE(owner, request_key))""")
            con.execute("PRAGMA user_version=1")

    @contextmanager
    def tx(self):
        con = sqlite3.connect(self.path, timeout=30, isolation_level=None)
        con.row_factory = sqlite3.Row
        con.execute("PRAGMA synchronous=FULL")
        try:
            con.execute("BEGIN IMMEDIATE")
            yield con
            con.execute("COMMIT")
        except BaseException:
            con.execute("ROLLBACK")
            raise
        finally:
            con.close()

    @contextmanager
    def lease(self, identity: str, *, blocking: bool = False):
        require_id(identity, "workflow")
        require(not self.get(identity)["state"].get("cluster_mirror"), "FORBIDDEN")
        with (self.locks / (identity + ".lock")).open("a+") as stream:
            os.chmod(stream.name, 0o600)
            try:
                fcntl.flock(stream, fcntl.LOCK_EX | (0 if blocking else fcntl.LOCK_NB))
            except BlockingIOError:
                from ato.spec import TaskError
                raise TaskError("BUSY") from None
            try:
                yield
            finally:
                fcntl.flock(stream, fcntl.LOCK_UN)

    def find(self, owner, key, request_digest):
        with self.tx() as con:
            row = con.execute("SELECT * FROM workflows WHERE owner=? AND request_key=?", (owner, key)).fetchone()
        if row is None:
            return None
        require(row["request_digest"] == request_digest, "IDEMPOTENCY_CONFLICT")
        return self._decode(row)

    def create(self, doc, *, owner, key, request_digest, origin):
        identity = "workflow-" + uuid.uuid4().hex
        now = time.time()
        nodes = {name: {"task_id": stable_task_id(identity, name), "state": "pending", "run_id": None,
                        "manifest": None, "artifact": None, "error": None, "generation": 0, "history": []}
                 for name in [*doc["order"], FINAL]}
        state = {"status": "queued", "reason": None, "nodes": nodes, "origin": origin, "notification": None}
        with self.tx() as con:
            existing = con.execute("SELECT * FROM workflows WHERE owner=? AND request_key=?", (owner, key)).fetchone()
            if existing:
                require(existing["request_digest"] == request_digest, "IDEMPOTENCY_CONFLICT")
                return self._decode(existing)
            con.execute("INSERT INTO workflows VALUES (?, ?, ?, ?, ?, ?, ?, 0, 0, ?, ?)",
                        (identity, owner, key, request_digest, canonical_json(doc).decode(), digest(doc),
                         canonical_json(state).decode(), now, now))
        return self.get(identity)

    def _decode(self, row):
        out = dict(row)
        out["spec"] = json.loads(out.pop("spec_json"))
        require(digest(out["spec"]) == out["spec_digest"], "STATE_CORRUPT")
        out["state"] = json.loads(out.pop("state_json"))
        out["stop_requested"] = bool(out["stop_requested"])
        return out

    def get(self, identity):
        require_id(identity, "workflow")
        with self.tx() as con:
            row = con.execute("SELECT * FROM workflows WHERE id=?", (identity,)).fetchone()
            require(row is not None, "NOT_FOUND")
            return self._decode(row)

    def list(self, *, limit=100, offset=0):
        with self.tx() as con:
            rows = con.execute("SELECT * FROM workflows ORDER BY created_at DESC LIMIT ? OFFSET ?",
                               (limit, offset)).fetchall()
        return [self._decode(row) for row in rows]

    def save(self, workflow):
        # Caller holds the workflow lease. STOP lives in a separate column and cannot be overwritten.
        with self.tx() as con:
            con.execute("UPDATE workflows SET state_json=?, updated_at=? WHERE id=?",
                        (canonical_json(workflow["state"]).decode(), time.time(), workflow["id"]))

    def stop(self, identity, value=True, *, expected_epoch=None):
        with self.tx() as con:
            row = con.execute("SELECT control_epoch, state_json FROM workflows WHERE id=?", (identity,)).fetchone()
            require(row is not None, "NOT_FOUND")
            require(not json.loads(row["state_json"]).get("cluster_mirror"), "FORBIDDEN")
            require(expected_epoch is None or row["control_epoch"] == expected_epoch, "BUSY")
            con.execute("UPDATE workflows SET stop_requested=?, control_epoch=control_epoch+1, updated_at=? WHERE id=?",
                        (int(value), time.time(), identity))

    def member(self, task_id):
        with self.tx() as con:
            row = con.execute("""SELECT w.* FROM workflows w, json_each(w.state_json, '$.nodes') n
                                 WHERE json_extract(n.value, '$.task_id')=? LIMIT 1""", (task_id,)).fetchone()
        return self._decode(row) if row else None


def membership(tasks, task_id):
    path = tasks.db_file.with_name(tasks.db_file.stem + "-workflows.db")
    return WorkflowStore(tasks.db_file).member(task_id) if path.exists() else None
