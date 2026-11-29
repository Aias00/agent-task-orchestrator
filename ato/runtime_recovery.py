"""Record a human reconciliation of a specific execution uncertainty."""
from __future__ import annotations

import json
import time

from ato import process, runtime_failure, runtime_live, task_material
from ato.spec import canonical_json, require, sha256_bytes


def view(con, task_id, run_id):
    failure = runtime_failure.pending(con, task_id)
    offers = runtime_live.unresolved_offers(con, task_id)
    if not failure and not offers:
        return None
    event_id = failure["event_id"] if failure else None
    intent = [task_id, run_id, event_id, [offer["id"] for offer in offers]]
    return {"run_id": run_id, "worker_event_id": event_id,
            "input_ids": [json.loads(item["detail_json"])["input_id"] for item in offers],
            "recovery_token": sha256_bytes(canonical_json(intent))}


def record(store, task_id, *, run_id, recovery_token, evidence_sha256, actor, cluster_host=False):
    with store._worktree_lease(task_id), store.tx(admission=True) as con:
        task = con.execute("SELECT * FROM tasks WHERE id=?", (task_id,)).fetchone()
        require(task, "NOT_FOUND", task_id)
        require(cluster_host or not (store.db_file.parent / "cluster-node" / "node-journal.db").exists(),
                "CLUSTER_TASK_CONFIG_REQUIRED", task_id)
        old = con.execute("""SELECT detail_json FROM events WHERE task_id=? AND run_id=?
            AND kind='runtime_reconciliation' AND json_extract(detail_json,'$.recovery_token')=?""",
                          (task_id, run_id, recovery_token)).fetchone()
        if old:
            receipt = json.loads(old["detail_json"])
            require(receipt["evidence_sha256"] == evidence_sha256, "IDEMPOTENCY_CONFLICT", task_id)
            return receipt
        require(task["active_run_id"] == run_id, "STALE_REQUEST", task_id)
        run = con.execute("SELECT * FROM runs WHERE id=? AND task_id=?", (run_id, task_id)).fetchone()
        require(run and run["phase"] == "settled" and task["status"] in {"blocked", "stopped"}, "BUSY", task_id)
        require(not run["child_pid"] or process.disposition(run["child_pid"], run["child_pid_identity"]) in {
            "absent", "reused"}, "CLEANUP_BLOCKED", task_id)
        recovery = view(con, task_id, run_id)
        require(recovery and recovery["recovery_token"] == recovery_token, "STALE_REQUEST", task_id)
        receipt = {**recovery, "actor": actor, "task_id": task_id, "evidence_sha256": evidence_sha256,
                   "state": "operator_reconciled"}
        if recovery["worker_event_id"]:
            failure = runtime_failure.pending(con, task_id)
            kind = ("verification_dispatch_resolved" if failure.get("dispatch_kind") == "verification_dispatch_open"
                    else "worker_dispatch_resolved")
            task_material._event(con, task_id, kind, {"reconciled_event_id": recovery["worker_event_id"]}, run_id)
        for offer in runtime_live.unresolved_offers(con, task_id):
            data = json.loads(offer["detail_json"])
            task_material._event(con, task_id, "native_input_reconciled", data, offer["run_id"])
        task_material._event(con, task_id, "runtime_reconciliation", receipt, run_id)
        status, reason = ("stopped", "STOPPED") if task["stop_requested"] else ("blocked", "RECOVERY_RECORDED")
        con.execute("""UPDATE tasks SET status=?,reason=?,next_step=?,revision=revision+1,
            updated_at=? WHERE id=?""",
                    (status, reason, "Inspect the reconciliation and request a separate resume if authorized.", time.time(), task_id))
        return receipt
