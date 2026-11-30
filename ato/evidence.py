"""Snapshot-bound evidence for frozen Task criteria."""
from __future__ import annotations

import subprocess

from ato import product, worktree
from ato.spec import TaskError, require
from ato.task_arguments import TRACE_PAGE_LIMIT


def trace(store, task_id: str, args: dict) -> dict:
    """Read events for a task whose storage binding the caller already authorized."""
    if "cursor" not in args and "limit" not in args:
        return {"events": store.list_events(task_id)}
    cursor = args.get("cursor", 0)
    limit = args.get("limit", TRACE_PAGE_LIMIT)
    require(type(cursor) is int and 0 <= cursor <= 2**63 - 1, "USAGE")
    require(type(limit) is int and 1 <= limit <= TRACE_PAGE_LIMIT, "USAGE")
    rows = store.list_events(task_id, cursor=cursor, limit=limit + 1)
    return {"events": rows[:limit], "next_cursor": rows[limit - 1]["id"] if len(rows) > limit else None}


def current_product_id(task: dict) -> str | None:
    try:
        if task["worktree_state"] == "present":
            worktree.verify_worktree(task)
            return product.product_id(task)
        retained = task["product"] or {}
        if retained.get("retained_commit") and retained.get("base") == task["base_commit"]:
            commit = worktree.git_text(task["repo_root"], "rev-parse", "--verify", "refs/heads/" + task["branch"])
            if commit == retained["retained_commit"]:
                return retained["product_id"]
    except (TaskError, OSError, ValueError, subprocess.SubprocessError):
        pass
    return None


def criterion_evidence(store, task: dict, *, product_id: str | None, run_id: str | None) -> list[dict]:
    checks = {row["criterion_id"]: row for row in store.criterion_checks(task["id"], run_id)} if store else {}
    acceptance = task.get("acceptance") or {}
    accepted_base = acceptance.get("base_commit", task["spec"].get("base_ref"))
    results = []
    for criterion in task["spec"]["worker_contract"]["acceptance"]:
        cid = criterion["id"]
        row = {"criterion_id": cid, "kind": criterion["kind"], "description": criterion["description"],
               "state": "pending", "evidence": None, "reason": "no_evidence"}
        if criterion["kind"] == "command" and (check := checks.get(cid)):
            row["evidence"] = {"source": "host_check", **{k: check[k] for k in
                               ("receipt_id", "run_id", "attempt", "product_id", "base_commit", "state")}}
            if check["run_id"] != run_id or check["superseded"]:
                row["reason"] = "superseded_check"
            elif not check["base_commit"]:
                row["reason"] = "unbound_receipt"
            elif not check["product_id"]:
                row["reason"] = "check_changed_snapshot"
            elif not product_id or (check["product_id"], check["base_commit"]) != (product_id, task["base_commit"]):
                row["reason"] = "snapshot_mismatch"
            elif check["state"] in ("passed", "failed"):
                row.update(state=check["state"], reason=None)
        elif (criterion["kind"] == "manual" and cid in acceptance.get("criteria", [])
              and acceptance.get("disposition") == "accepted"):
            row["evidence"] = {"source": "human_acceptance", "base_commit": accepted_base,
                               **{k: acceptance.get(k) for k in ("receipt_id", "run_id", "product_id",
                                                                "attachment_sha256", "recorded_at")}}
            if task.get("legacy_advisory_completion") or not acceptance.get("product_id") or not accepted_base:
                row["reason"] = "unbound_receipt"
            elif not product_id or (acceptance["product_id"], accepted_base) != (product_id, task["base_commit"]):
                row["reason"] = "snapshot_mismatch"
            else:
                row.update(state="passed", reason=None)
        results.append(row)
    return results
