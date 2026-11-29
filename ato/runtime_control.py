"""Persistent admission drain and witnessed runtime identities."""
from __future__ import annotations

from contextlib import contextmanager
import fcntl
import json
import os
import stat
import time

from ato import __version__, config, process
from ato.spec import EXECUTION_POLICY, require

HANDOVER_PROTOCOL = 1
MAINTENANCE_DDL = """CREATE TABLE IF NOT EXISTS runtime_maintenance(
    id INTEGER PRIMARY KEY CHECK(id=1), draining INTEGER NOT NULL,
    changed_at REAL NOT NULL, actor TEXT NOT NULL)"""


def declaration(role, schema):
    return {**EXECUTION_POLICY, "role": role, "version": __version__, "handover_protocol": HANDOVER_PROTOCOL,
            "schema_version": schema, "capabilities": ["drain", "run_reconciliation", "stop_fencing"]}


def identity(role, schema, *, pid=None, birth=None):
    pid = os.getpid() if pid is None else pid
    birth = birth or process.identity(pid)
    return {**declaration(role, schema), "pid": pid, "startup_identity": birth,
            "reported_at": time.time()}


def activity_recorder(task_id, run_id):
    """Publish a throttled timestamp when an adapter observes output or a tool event."""
    path = config.runtime_dir() / task_id / run_id / "last-activity"
    due = 0.0

    def record():
        nonlocal due
        now = time.monotonic()
        if now >= due:
            due = now + 5
            try:
                config.ensure_private_dir(path.parent)
                path.touch(mode=0o600)
            except OSError:
                pass  # Observation is advisory.

    return record


def activity_at(task_id, run_id):
    path = config.runtime_dir() / task_id / run_id / "last-activity"
    try:
        info = path.lstat()
        return info.st_mtime if stat.S_ISREG(info.st_mode) else None
    except OSError:
        return None


def compatible(record, schema):
    return bool(record and record.get("handover_protocol") == HANDOVER_PROTOCOL
                and record.get("schema_version") == schema and record.get("startup_identity"))


def current(con):
    if not con.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='runtime_maintenance'").fetchone():
        return {"draining": False, "changed_at": None}
    row = con.execute("SELECT draining,changed_at FROM runtime_maintenance WHERE id=1").fetchone()
    return {"draining": bool(row and row["draining"]), "changed_at": row["changed_at"] if row else None}


def require_admission(con):
    require(not current(con)["draining"], "RUNTIME_DRAINING")


@contextmanager
def lock(store, *, exclusive=False):
    lock_path = config.ensure_private_dir(store.db_file.parent) / (store.db_file.name + ".maintenance.lock")
    with lock_path.open("a+b") as stream:
        os.fchmod(stream.fileno(), 0o600)
        fcntl.flock(stream, fcntl.LOCK_EX if exclusive else fcntl.LOCK_SH)
        yield


@contextmanager
def admission(store):
    with lock(store):
        with store.tx(write=False) as con:
            require_admission(con)
        yield


def set_drain(store, draining, actor):
    # Initialization is deliberately part of the explicit maintenance mutation.
    with lock(store, exclusive=True), store.tx(admission=True) as con:
        con.execute(MAINTENANCE_DDL)
        con.execute("""INSERT INTO runtime_maintenance(id,draining,changed_at,actor) VALUES(1,?,?,?)
                     ON CONFLICT(id) DO UPDATE SET draining=excluded.draining,changed_at=excluded.changed_at,
                     actor=excluded.actor WHERE runtime_maintenance.draining<>excluded.draining""",
                    (int(draining), time.time(), actor))
        return current(con)


def run_identity(con, task_id, run_id, pid, birth):
    row = con.execute("""SELECT detail_json FROM events
        WHERE task_id=? AND run_id=? AND kind='runtime_run_owner' ORDER BY id DESC LIMIT 1""",
                      (task_id, run_id)).fetchone()
    reported = json.loads(row["detail_json"]) if row else None
    return reported if reported and reported["pid"] == pid and reported["startup_identity"] == birth else None


def local_report(store, *, limit=50):
    from ato import observer, runtime_failure, runtime_live
    from ato.store import SCHEMA_VERSION

    outstanding = []
    with store.tx(write=False) as con:
        maintenance = current(con)
        schema = con.execute("PRAGMA user_version").fetchone()[0]
        rows = con.execute("""
            SELECT t.id,t.status,t.stop_requested,r.id AS run_id,r.phase,r.pid,r.pid_identity,r.child_pid,r.child_pid_identity
            FROM tasks t LEFT JOIN runs r ON r.id=t.active_run_id
            WHERE t.status NOT IN ('completed','stopped') OR r.phase<>'settled' OR r.child_pid IS NOT NULL
               OR (t.status='stopped' AND EXISTS (SELECT 1 FROM events e WHERE e.task_id=t.id
                          AND e.run_id=t.active_run_id AND e.kind IN ('worker_dispatch_open','native_input_offered')))
            ORDER BY t.id
            """)
        total = 0
        ready = True
        for row in rows:
            run_pid = process.disposition(row["pid"], row["pid_identity"]) if row["pid"] else "absent"
            child = process.disposition(row["child_pid"], row["child_pid_identity"]) if row["child_pid"] else "absent"
            unknown = runtime_failure.pending(con, row["id"]) is not None or runtime_live.unknown(con, row["id"])
            settled = row["phase"] in (None, "settled")
            waiting = row["status"] in {"waiting_input", "awaiting_acceptance"}
            owner = run_identity(con, row["id"], row["run_id"], row["pid"], row["pid_identity"])
            unresolved = not settled or unknown or child not in {"absent", "reused"}
            if not (waiting or unresolved or row["status"] in {"queued", "blocked"}):
                continue
            total += 1
            # Even when execution remains live, protocol-compatible control can
            # observe it. A migration needs proof of a wholly quiet inventory.
            handover = ("compatible" if not settled and run_pid == "live" and compatible(owner, SCHEMA_VERSION)
                        else "unknown" if not settled and run_pid != "live" or unknown
                        else "incompatible" if not settled else "idle")
            ready = ready and not (unresolved or waiting or row["status"] == "queued")
            if len(outstanding) < limit:
                outstanding.append({"task_id": row["id"], "run_id": row["run_id"], "status": row["status"],
                                    "stop_requested": bool(row["stop_requested"]), "worker": run_pid,
                                    "child": child, "runtime": owner if run_pid == "live" else None,
                                    "handover": handover, "waits_for_human": waiting})
    from ato.workflows.store import WorkflowStore

    workflows = WorkflowStore(store.db_file, readonly=True)
    parents = {}
    if workflows.path.exists():
        with workflows.tx(write=False) as con:
            parents = {row["status"]: row["n"] for row in con.execute("""SELECT status,count(*) AS n
                FROM workflows WHERE id LIKE 'task-%' AND coalesce(json_extract(state_json,'$.cluster_mirror'),0)=0
                AND status NOT IN ('completed','stopped') GROUP BY status""")}
    return {"maintenance": maintenance, "workflow_status_counts": parents, "software": declaration("reporting_code", SCHEMA_VERSION),
            "schema_version": schema, "observer": observer.observer_status(),
            "outstanding": outstanding, "outstanding_count": total,
            "outstanding_truncated": total > len(outstanding),
            "quiescent": ready and not parents}
