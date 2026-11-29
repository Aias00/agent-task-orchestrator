"""Evidence-backed status explanation shared by local and cluster task views."""
import json
import time

from ato import task_material
from ato.spec import NODE_OBSERVATION_ERRORS

PROTOCOL_CODES = {
    "INVALID_PROTOCOL", "SESSION_MISMATCH", "DSH_INVALID_FINAL_RESULT", "DSH_NOT_COMPLETED",
    "ACPX_BRIDGE_FAILED", "ACPX_PROTOCOL_ERROR", "UNSUPPORTED_PROTOCOL", "NODE_PROTOCOL_ERROR",
    "NODE_IDENTITY_MISMATCH",
}
OFFLINE_CODES = {"NODE_UNAVAILABLE", "CLUSTER_UNAVAILABLE"}
AUTH_SOURCES = {"stderr", "stdout_diagnostic", "terminal_error"}


def auth_evidence(store, task_id, run_id, reason):
    if reason != "AUTH_BLOCKED" or not run_id:
        return None
    with store.tx(write=False) as con:
        for row in con.execute("""SELECT id,kind,detail_json,created_at FROM events
            WHERE task_id=? AND run_id=? AND kind IN ('review_failed','worker_finished')
            ORDER BY id DESC LIMIT 1""", (task_id, run_id)):
            detail = json.loads(row["detail_json"])
            if detail.get("code") == reason and detail.get("auth_witness") in AUTH_SOURCES:
                return {"source": row["kind"], "event_id": row["id"], "at": row["created_at"],
                        "witness": detail["auth_witness"]}
    return None


def input_view(view, latest, *, capability=task_material.CAPABILITY):
    old = view or {}
    material = task_material.progress(latest, run_id=old.get("run_id"), snapshot=old.get("snapshot"),
                                      offered=old.get("offered"), covered=old.get("covered_revision"),
                                      capability=old.get("capability", capability))
    for field in ("runtime_acknowledged", "delivery", "queued_count", "acknowledgement_unknown"):
        if field in old:
            material[field] = old[field]
    if "queued_count" in old:
        material["queued_count"] += max(0, latest - old["stored_revision"])
    return material


def explain(view, *, source, at=None, current_execution=True):
    status = view.get("status", "unknown")
    execution = view.get("execution") or {}
    state = execution.get("state", "unknown")
    stopped = bool(execution.get("stop_requested") or view.get("stop_requested") or status == "stop_requested")
    idle = state in {"idle", "stopped", "verified", "blocked"} and (
        current_execution or view.get("authority_confirmed_idle") is True)
    raw_reason = view.get("reason") or view.get("error")
    code = raw_reason or "UNKNOWN"
    auth = view.get("authentication_evidence")
    stage = view.get("stage") or execution.get("stage") or {}
    stage_id = stage.get("stage_id")
    run_id = execution.get("run_id") or view.get("run_id")
    phase, responsible, actions = "unknown", "operator", ["inspect_evidence"]
    criteria = view.get("criterion_evidence")
    manual = [c for c in criteria or [] if c["kind"] == "manual"]
    command = [c for c in criteria or [] if c["kind"] == "command"]
    review = view.get("review_panel") or view.get("review")
    product_allowed = status in {"passed", "completed", "awaiting_acceptance"}
    explicit_manual = view.get("manual_criteria", [])
    check_state = "unknown"
    if criteria is not None:
        check_state = ("not_configured" if not command else "failed" if any(c["state"] == "failed" for c in command)
                       else "passed" if all(c["state"] == "passed" for c in command) else "pending")
    review_state = ("disabled" if view.get("reviewer_configured") is False
                    else "approved" if product_allowed and review and (
                            review.get("approval_usable") is True or (
                                review.get("current") is True and review.get("verdict") == "approve"))
                    else "unknown")
    manual_state = ("accepted" if product_allowed and (
                          (manual and all(c["state"] == "passed" for c in manual))
                          or (explicit_manual and view.get("acceptance")))
                    else "pending" if manual or explicit_manual else "not_configured" if criteria is not None else "unknown")

    if raw_reason in OFFLINE_CODES | NODE_OBSERVATION_ERRORS:
        phase, actions = ("node_offline" if raw_reason == "NODE_UNAVAILABLE" else "unknown"), ["inspect_node"]
    elif not stopped and status not in {"queued", "completed"} and (
            raw_reason == "HOST_FINALIZATION_PENDING" or view.get("publication_sealed")):
        phase, responsible, code = "finalization", "execution_host", "HOST_FINALIZATION_PENDING"
    elif status in {"queued", "pending", "reserved", "launching", "retry_pending"} and not stopped:
        phase, responsible, actions = "queued", "scheduler", []
        code = raw_reason or "QUEUED"
        if view.get("blocked_by") or any(dep["status"] not in {"passed", "completed"} for dep in view.get("dependencies", [])):
            phase, code = "dependency_wait", "DEPENDENCIES_PENDING"
    elif status in {"unknown", "dispatch_unknown", "reconciling", "stopping", "stop_requested"} or state == "unknown" and (
            run_id or (execution and status not in {"passed", "completed", "stopped", "awaiting_acceptance"})):
        code = raw_reason or ("STOP_REQUESTED" if stopped else "EXECUTION_UNKNOWN")
        actions = ["inspect_evidence", "stop"] if not stopped else ["inspect_evidence"]
    elif status == "stopped" or stopped and status not in {"passed", "completed"}:
        phase, code = "stopped", "STOPPED"
        if view.get("pending"):
            responsible, actions = "human", ["inspect_inbox", "answer"]
        elif idle:
            actions = ["resume"]
    elif view.get("pending") or status in {"waiting_input", "awaiting_acceptance"}:
        phase, responsible = "waiting_human", "human"
        if status == "awaiting_acceptance":
            code, actions = "MANUAL_REQUIRED", ["accept"]
        elif view.get("pending") == [] and idle:
            code, responsible, actions = "ANSWER_RECORDED", "controller", ["resume"]
        else:
            code, actions = raw_reason or "NEEDS_INPUT", ["inspect_inbox", "answer"]
    elif status in {"passed", "completed"}:
        phase, responsible, actions = "completed", None, []
        code = "COMPLETED"
        if manual_state == "pending":
            responsible, actions = "human", ["accept"]
    elif raw_reason == task_material.PENDING:
        phase, responsible = "input_pending", "controller"
        if idle:
            actions = ["resume"]
    elif raw_reason == "REPEATED_NO_PROGRESS" or (
            state in {"active", "running"} and (stage.get("no_progress_streak") or 0) > 0):
        phase, code = "no_progress", "REPEATED_NO_PROGRESS"
        actions = ["inspect_evidence", "stop"] if state in {"active", "running"} else ["inspect_evidence"]
    elif stage_id == "host_finalization":
        phase, responsible = "finalization", "execution_host"
    elif stage_id == "verify" or raw_reason in {"CHECKS_FAILED", "CHECKS_REQUIRED", "GUARDRAIL_VIOLATION"}:
        phase, responsible = "host_checks", "execution_host"
        code = raw_reason or "HOST_CHECKS_RUNNING"
    elif stage_id in {"review", "review_rework"} or raw_reason in {"REVIEW_REQUIRED", "REVIEW_CHANGES_REQUESTED", "REVIEW_BLOCKED"}:
        phase, responsible = "review", "reviewer"
        code = raw_reason or "REVIEW_RUNNING"
    elif state in {"active", "running"} and stage_id:
        phase, responsible, actions = "worker_running", "worker", ["inspect_evidence", "stop"]
        code = raw_reason or "WORKER_RUNNING"
    elif status in {"preparing", "integrating", "resetting", "invalidating", "integration_conflict"}:
        phase, responsible = "integration", "scheduler"
        if status == "integration_conflict":
            actions = ["inspect_evidence", "resolve"]
    elif status in {"blocked", "invalidated"}:
        phase = "blocked"
    elif status == "running" and view.get("role") == "parent":
        phase, responsible, actions = "orchestrating", "scheduler", ["inspect_evidence", "stop"]

    if view.get("recovery") and state == "unknown":
        phase, responsible, actions = "unknown", "human", ["inspect_evidence", "recover"]
    if code == "AUTH_BLOCKED" and (auth or {}).get("witness") not in AUTH_SOURCES:
        code = "AUTH_EVIDENCE_UNKNOWN"
    category = None
    if code == "AUTH_BLOCKED":
        category = "authentication"
    elif code == "NODE_AUTH_REQUIRED":
        category = "node_authentication"
    elif code in PROTOCOL_CODES or code.startswith("DSH_INVALID_"):
        category = "protocol"
    elif code == "EXECUTABLE_UNAVAILABLE":
        category = "executable"
    elif code in {"UNSUPPORTED_CAPABILITY", "SANDBOX_UNAVAILABLE"}:
        category = "capability"
    elif code in OFFLINE_CODES | NODE_OBSERVATION_ERRORS:
        category = "connectivity"
    elif code == "TIMEOUT" or code.endswith("_TIMEOUT"):
        category = "timeout"
    elif code in {"PROCESS_ERROR", "WORKER_FAILED", "LAUNCH_FAILED"}:
        category = "process"
    if category in {"authentication", "executable", "capability"}:
        responsible = "operator"
    reported = state
    if not current_execution:
        state = "unknown"
    elif state in {"active", "running"}:
        state = "active"
    elif state in {"idle", "verified", "waiting_input", "blocked", "stopped", "settled"}:
        state = "idle"
    else:
        state = "unknown"
    evidence = {"source": source, "at": at if at is not None else view.get("updated_at"),
                "recorded_at": view.get("updated_at"), "run_id": run_id}
    if code == "AUTH_BLOCKED":
        evidence = {**evidence, **auth}
    targets = {action: (view.get("parent_task_id") or view.get("task_id"))
               if action == "stop" else view.get("task_id") for action in actions}
    return {"execution": {"state": state, "reported_state": reported, "run_id": run_id,
                           "verified": current_execution and state != "unknown",
                           "stop_requested": stopped},
            "phase": phase, "responsible": responsible, "reason_code": code, "reason_category": category,
            "input": view.get("input"), "host_checks": check_state, "review": review_state,
            "manual_acceptance": manual_state, "evidence": evidence, "next_action": actions[0] if actions else None,
            "allowed_next_actions": actions, "action_task_ids": targets}
