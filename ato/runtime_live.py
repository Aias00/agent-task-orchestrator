"""Durable steer intents owned by the execution node and a single local Run."""
from __future__ import annotations

import json
import os
import time

from ato import process, task_material
from ato.spec import require

GRANT_TTL = 10
CAPABILITY = {"delivery": "codex_app_server", "live_steer": True, "runtime_acknowledgment": True}


def enabled(task):
    return ((task.get("spec") or {}).get("worker_contract", {}).get("agent") or {}).get("transport") == "app_server"


def grant(store, task, records, authority):
    """Caller already holds the authority's lease/fence. This never sends a prompt."""
    if not enabled(task) or not task["active_run_id"] or task["stop_requested"]:
        return
    run_id = task["active_run_id"]
    with store.tx(admission=True) as con:
        run = con.execute("""SELECT r.phase FROM runs r JOIN tasks t ON t.active_run_id=r.id
            WHERE r.id=? AND t.id=? AND t.stop_requested=0""", (run_id, task["id"])).fetchone()
        if not run or run["phase"] == "settled":
            return
        snapshot = task_material.selected(con, task["id"], run_id)
        if not snapshot or len(records) <= snapshot["revision"]:
            return
        payload = {**authority, "revision": len(records), "expires_at": time.time() + GRANT_TTL}
        current = task_material._latest(con, task["id"], "native_input_grant", run_id)
        if current:
            con.execute("""UPDATE events SET detail_json=?,created_at=?
                       WHERE task_id=? AND run_id=? AND kind='native_input_grant'""",
                        (json.dumps(payload), time.time(), task["id"], run_id))
        else:
            task_material._event(con, task["id"], "native_input_grant", payload, run_id)


def revoke(store, task):
    if not enabled(task) or not task["active_run_id"]:
        return
    with store.tx(admission=True) as con:
        con.execute("""DELETE FROM events WHERE task_id=? AND run_id=? AND kind='native_input_grant'""",
                    (task["id"], task["active_run_id"]))


def unresolved_offers(con, task_id):
    return con.execute("""
        SELECT offer.id, offer.run_id, offer.detail_json FROM events offer WHERE offer.task_id=? AND offer.kind='native_input_offered'
        AND NOT EXISTS (SELECT 1 FROM events result WHERE result.task_id=offer.task_id
            AND result.run_id=offer.run_id AND result.id>offer.id
            AND result.kind IN ('native_input_ack','native_input_rejected','native_input_reconciled')
            AND json_extract(result.detail_json,'$.input_id')=json_extract(offer.detail_json,'$.input_id')
            AND json_extract(result.detail_json,'$.turn_id')=json_extract(offer.detail_json,'$.turn_id')
            AND json_extract(result.detail_json,'$.thread_id')=json_extract(offer.detail_json,'$.thread_id')
            AND json_extract(result.detail_json,'$.authority.epoch')=json_extract(offer.detail_json,'$.authority.epoch'))
        ORDER BY offer.id
        """, (task_id,)).fetchall()


def unknown(con, task_id):
    return bool(unresolved_offers(con, task_id))


class Delivery:
    def __init__(self, store, task, run_id, attempt, snapshot, *, bound):
        self.store, self.task_id, self.run_id = store, task["id"], run_id
        self.attempt, self.snapshot = attempt, snapshot["revision"]
        self.bound = bound
        self.pid, self.birth = os.getpid(), process.identity(os.getpid())
        self.poll_after = 0.0

    def current_grant(self, con):
        if not self.bound:
            return {"kind": "local", "epoch": 0}
        grant_record = task_material._latest(con, self.task_id, "native_input_grant", self.run_id)
        if grant_record and grant_record["expires_at"] >= time.time():
            return grant_record
        return None

    def next(self):
        if time.monotonic() < self.poll_after:
            return None
        self.poll_after = time.monotonic() + 0.25
        with self.store.tx(write=False) as con:
            authority = self.current_grant(con)
            if not authority or unknown(con, self.task_id):
                return None
            seen = {json.loads(row[0])["input_id"] for row in con.execute(
                "SELECT detail_json FROM events WHERE task_id=? AND kind='native_input_offered'", (self.task_id,))}
            for record in task_material.stored(con, self.task_id)[self.snapshot:authority.get("revision")]:
                if record["input_id"] not in seen:
                    return {**record, "authority": authority}
        return None

    def event(self, kind, detail):
        with self.store.tx(admission=True) as con:
            owned = con.execute("""SELECT t.stop_requested,r.pid,r.pid_identity FROM tasks t JOIN runs r
                 ON r.id=t.active_run_id AND r.task_id=t.id
                 WHERE t.id=? AND r.id=? AND r.phase='running'""", (self.task_id, self.run_id)).fetchone()
            require(owned and self.birth and owned["pid"] == self.pid and owned["pid_identity"] == self.birth,
                    "EXECUTION_UNKNOWN", self.task_id)
            if kind == "native_input_offered":
                if owned["stop_requested"] or self.current_grant(con) != detail["authority"] or unknown(con, self.task_id):
                    return False
                duplicate = con.execute("""SELECT 1 FROM events WHERE task_id=? AND kind='native_input_offered'
                       AND json_extract(detail_json,'$.input_id')=?""", (self.task_id, detail["input_id"])).fetchone()
                if duplicate:
                    return False
                records = task_material.stored(con, self.task_id)
                revision = detail["revision"]
                if (not self.snapshot < revision <= min(len(records), detail["authority"].get("revision", len(records)))
                        or records[revision - 1]["input_id"] != detail["input_id"]):
                    return False
            elif kind in {"native_input_ack", "native_input_rejected"}:
                offers = unresolved_offers(con, self.task_id)
                expected = {**detail, "attempt": self.attempt}
                require(any(row["run_id"] == self.run_id and json.loads(row["detail_json"]) == expected
                            for row in offers), "STALE_REQUEST", self.task_id)
            task_material._event(con, self.task_id, kind, {**detail, "attempt": self.attempt}, self.run_id)
            return True


def progress(con, task_id, run_id, snapshot, latest):
    entries = list(con.execute("""SELECT kind, detail_json FROM events WHERE task_id=? AND run_id=?
                     AND kind IN ('native_input_offered','native_input_ack','native_input_rejected','native_input_reconciled') ORDER BY id""",
                               (task_id, run_id)))
    by_input = {}
    for row in entries:
        value = json.loads(row["detail_json"])
        old = by_input.get(value["input_id"], {})
        by_input[value["input_id"]] = {**old, "input_id": value["input_id"], "revision": value["revision"],
                                     "state": {"native_input_offered": "offered", "native_input_ack": "runtime_acknowledged",
                                               "native_input_rejected": "queued_next_run",
                                               "native_input_reconciled": "operator_reconciled"}[row["kind"]],
                                     "thread_id": value["thread_id"], "turn_id": value["turn_id"],
                                     "attempt": value["attempt"], "epoch": value["authority"]["epoch"]}
    selected_revision = (snapshot or {}).get("revision", 0)
    ack = [r["revision"] for r in by_input.values() if r["state"] == "runtime_acknowledged"]
    return {"delivery": list(by_input.values()), "runtime_acknowledged": max(ack, default=None),
            "queued_count": max(0, latest - selected_revision - len(by_input)) +
            sum(r["state"] == "queued_next_run" for r in by_input.values()),
            "acknowledgement_unknown": unknown(con, task_id)}
