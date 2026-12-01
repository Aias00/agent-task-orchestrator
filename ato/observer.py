"""Lightweight single-user Observer daemon: dispatches Codex notifications and drives Watchdog."""
from __future__ import annotations

import fcntl
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
from threading import Event
import time

from ato import codex_notify, config, process, watchdog
from ato.spec import TaskError
from ato.store import Store
from ato.workflows import exception_notices


def dispatch_pending(store: Store, *, sender=None) -> dict[str, int]:
    """Deliver all pending notifications independently (zero FIFO head-of-line blocking)."""
    send_fn = sender or codex_notify.send_queue_notice
    stats = {"sent": 0, "muted": 0, "unsupported": 0, "failed": 0, "unknown": 0}

    for notice in store.pending_notifications():
        nid = notice["id"]
        claim = store.claim_notification_delivery(notice)
        if claim is None:
            continue
        try:
            task = store.get_task(notice["task_id"])
        except TaskError as exc:
            if exc.code == "NOT_FOUND":
                store.update_notification(nid, state="cancelled", claim=claim, error="TASK_NOT_FOUND")
            continue

        if task["origin_kind"] == "workflow":
            continue  # Retired task evidence and delivery receipts are preserved.
        settings = config.load_settings()
        if not settings.get("notifications_enabled", True) or config.is_repo_muted(task["repo_root"], settings):
            if store.update_notification(nid, state="muted", claim=claim):
                stats["muted"] += 1
            continue

        target = notice["target_session"]
        if notice["kind"] == "parent_task_completion" or notice["kind"] in exception_notices.KINDS:
            try:
                begin = exception_notices.begin if notice["kind"] in exception_notices.KINDS else _begin_parent_notice
                attempt = begin(store, notice, claim)
            except Exception:
                store.update_notification(nid, state="pending", claim=claim)
                continue
        elif not target or task["origin_kind"] != "codex" or task["origin_session_id"] != target:
            if store.update_notification(nid, state="unsupported", claim=claim):
                stats["unsupported"] += 1
            continue
        else:
            attempt = store.begin_notification_delivery(nid, claim)
        if attempt is None:
            continue
        try:
            ok, receipt_id, _ = send_fn(config.codex_home(), target, notice["body"],
                                        queue_bin=settings.get("codex_queue_bin"))
            if ok and store.finish_notification_delivery(
                notice, attempt, target_session=target, receipt_id=receipt_id,
            ):
                stats["sent"] += 1
                continue
        except Exception:
            pass  # The attempt is already durable. Never replay an ambiguous send.
        stats["unknown"] += 1
    from ato.workflows import conflict_notice

    if isinstance(store.db_file, Path):
        conflict_notice.dispatch(store, send_fn, stats)
    return stats


def _begin_parent_notice(store: Store, notice: dict, claim: str) -> str | None:
    from ato.workflows.engine import Engine
    from ato.workflows.spec import FINAL
    from ato.workflows.store import membership

    def cancel():
        store.update_notification(notice["id"], state="cancelled", claim=claim, error="PARENT_TASK_NOT_COMPLETED")

    bound = membership(store, notice["task_id"])
    if not bound or bound["state"].get("cluster_mirror"):
        cancel()
        return None
    engine = Engine(store)
    identity = bound["id"]
    with engine.store.lease(identity):
        workflow = engine.store.get(identity)
        state = workflow["state"]
        commit = (state.get("product") or {}).get("commit")
        origin, target = state["origin"]
        if (workflow["stop_requested"] or not commit or origin != "codex" or not target
                or target != notice["target_session"] or state["nodes"][FINAL]["task_id"] != notice["task_id"]
                or notice["dedupe_key"] != f"task-completed:{identity}:{commit}"):
            cancel()
            return None
        status = engine.status(identity)["status"]
        if status == "reconciling":
            store.update_notification(notice["id"], state="pending", claim=claim)
            return None
        if status != "completed":
            cancel()
            return None
        # STOP can commit independently of the DAG lease. Serialize this last check
        # with the local intent commit, and release both fences before launching queue.
        with engine.store.tx() as con:
            if engine.store.is_stop_requested(identity, connection=con):
                cancel()
                return None
            return store.begin_notification_delivery(notice["id"], claim, parent_target=target)


def _write_state(path: Path, payload: dict) -> None:
    config.ensure_private_dir(path.parent)
    tmp = path.with_suffix(f".{os.getpid()}.tmp")
    tmp.write_text(json.dumps(payload, sort_keys=True) + "\n", encoding="utf-8")
    os.chmod(tmp, 0o600)
    os.replace(tmp, path)


def observer_status(db_file: Path | None = None) -> dict:
    path = config.observer_state_path()
    if not path.is_file():
        return {"pid": None, "state": "stopped", "watchdog_error": None, "heartbeat": None}
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return {"pid": None, "state": "unknown", "watchdog_error": None, "heartbeat": None}
    pid, birth = data.get("pid"), data.get("pid_identity")
    live = bool(pid and birth and process.disposition(pid, birth) == "live")
    if db_file is not None and data.get("database") != str(db_file.resolve()):
        live = False
    return {
        "pid": pid if live else None,
        "state": data.get("state", "watching") if live else "stopped",
        "watchdog_error": data.get("watchdog_error"),
        "runtime": data.get("runtime") if live else None,
        "heartbeat": data.get("heartbeat"),
        "started_at": data.get("started_at"),
        "sample_interval_seconds": data.get("sample_interval_seconds"),
        "heartbeat_fresh_seconds": data.get("heartbeat_fresh_seconds", 15),
    }


def start_daemon(db_file: Path | None = None, *, child_env: dict[str, str] | None = None) -> dict:
    current = observer_status(db_file or config.db_path())
    if current["state"] == "watching" and current["pid"]:
        return current
    config.ensure_private_dir(config.state_dir())
    log_path = config.state_dir() / "observer.log"
    target_db = str(db_file or config.db_path())
    env = dict(os.environ if child_env is None else child_env,
               ATO_HOME=str(config.ato_home()), CODEX_HOME=str(config.codex_home()))
    with log_path.open("ab") as log:
        subprocess.Popen(
            [sys.executable, "-m", "ato.observer", "_serve", target_db],
            stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT,
            env=env, start_new_session=True, close_fds=True,
        )
    deadline = time.monotonic() + 5.0
    while time.monotonic() < deadline:
        st = observer_status(Path(target_db))
        if st["state"] == "watching" and st["pid"]:
            return st
        time.sleep(0.1)
    return observer_status(Path(target_db))


def stop_daemon() -> dict:
    path = config.observer_state_path()
    if not path.is_file():
        return {"pid": None, "state": "stopped"}
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return {"pid": None, "state": "stopped"}
    pid, birth = data.get("pid"), data.get("pid_identity")
    if pid and birth and not process.stop_pid_group(pid, birth):
        return observer_status()
    data["state"] = "stopped"
    data["heartbeat"] = time.time()
    _write_state(path, data)
    return {"pid": None, "state": "stopped"}


def serve(store: Store, *, poll_seconds: float = 2.0, stop_event: Event | None = None) -> None:
    config.ensure_private_dir(config.state_dir())
    lock_file = config.observer_lock_path().open("a+")
    os.chmod(config.observer_lock_path(), 0o600)
    try:
        fcntl.flock(lock_file, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except BlockingIOError:
        lock_file.close()
        return

    stop = stop_event or Event()
    if stop_event is None:
        for sig in (signal.SIGINT, signal.SIGTERM):
            signal.signal(sig, lambda *_: stop.set())

    pid = os.getpid()
    birth = process.identity(pid)
    state_path = config.observer_state_path()
    started = time.time()
    sampler = watchdog.Sampler(store, started_at=started)
    from ato.runtime_control import identity
    from ato.store import SCHEMA_VERSION
    row = {"runtime": identity("observer", SCHEMA_VERSION, pid=pid, birth=birth),
           "pid": pid, "pid_identity": birth, "state": "watching", "watchdog_error": None,
           "database": str(store.db_file.resolve()), "started_at": started, "heartbeat": started,
           "sample_interval_seconds": sampler.interval, "heartbeat_fresh_seconds": max(15, 3 * poll_seconds)}
    _write_state(state_path, row)
    workflow_db = store.db_file.with_name(store.db_file.stem + "-workflows.db")
    node_journal = store.db_file.parent / "cluster-node" / "node-journal.db"
    next_exception_sample = 0.0
    try:
        while not stop.is_set():
            if workflow_db.exists() and not node_journal.exists():
                try:
                    from ato.workflows.daemon import start as start_workflows
                    start_workflows(store)
                except Exception:
                    row["parent_task_error"] = "DRIVER_UNAVAILABLE"
                else:
                    row.pop("parent_task_error", None)
            else:
                row.pop("parent_task_error", None)
            if workflow_db.exists() and not node_journal.exists() and time.monotonic() >= next_exception_sample:
                try:
                    exception_notices.sample(store)
                    row.pop("parent_notification_error", None)
                except Exception:
                    row["parent_notification_error"] = "PARENT_NOTIFICATION_SAMPLE_FAILED"
                next_exception_sample = time.monotonic() + 15
            try:
                dispatch_pending(store)
            except Exception:
                pass
            try:
                sampled = sampler.poll()
                if sampled and sampler.last_error is None:
                    watchdog.sync_alert_notifications(store, sampled)
                    dispatch_pending(store)
                row["watchdog_error"] = sampler.last_error
            except Exception:
                row["watchdog_error"] = "MONITOR_UNAVAILABLE"
            row["heartbeat"] = time.time()
            _write_state(state_path, row)
            stop.wait(poll_seconds)
    finally:
        sampler.close()
        row.update(state="stopped", heartbeat=time.time())
        _write_state(state_path, row)
        lock_file.close()


def _main() -> int:
    if len(sys.argv) == 3 and sys.argv[1] == "_serve":
        serve(Store(Path(sys.argv[2])))
        return 0
    return 2


if __name__ == "__main__":
    raise SystemExit(_main())
