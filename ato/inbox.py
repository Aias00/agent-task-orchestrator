"""Single-user human inbox (ask/answer) and optional manual product approval."""
from __future__ import annotations

import time

from ato.product import validate_acceptance
from ato.spec import canonical_json, require, require_id, sha256_bytes
from ato.projections import inbox_row
from ato.store import Store


def ask_question(store: Store, task_id: str, *, kind: str, question: str, reason: str,
                 continuation: str | None = None, purpose_ref: str | None = None) -> dict:
    store.get_task(task_id)
    require(bool(question.strip()) and len(question.encode("utf-8")) <= 8192 and "\x00" not in question, "INVALID_SPEC")
    require(bool(reason.strip()) and len(reason.encode("utf-8")) <= 4096 and "\x00" not in reason, "INVALID_SPEC")
    return store.create_question(task_id, kind, question, reason, continuation=continuation,
                                 purpose_ref=purpose_ref, publish=True)


def list_inbox(store: Store) -> dict:
    rows = store.list_questions(state="open")
    items = [inbox_row(row, task_id=row["task_id"]) for row in rows]
    return {"requests": items, "count": len(items)}


def record_answer(store: Store, request_id: str, answer: str) -> dict:
    require_id(request_id, "request")
    require(isinstance(answer, str) and bool(answer.strip())
            and len(answer.encode("utf-8")) <= 8192 and "\x00" not in answer, "USAGE")
    row = store.answer_question(request_id, answer)
    store.append_event(row["task_id"], "question_answered", {"request_id": request_id})
    task = store.get_task(row["task_id"])
    open_left = store.list_questions(row["task_id"], state="open")
    if task["status"] == "waiting_input" and not open_left:
        store.update_task(row["task_id"], next_step=f"Resume task with `ato resume {row['task_id']}`")
    return {
        "request_id": row["id"],
        "task_id": row["task_id"],
        "state": row["state"],
        "answer": row["answer"],
        "answered_at": row["answered_at"],
    }


def record_acceptance(store: Store, task_id: str, *, note_bytes: bytes | None = None) -> dict:
    """Record optional user approval receipt separately from automated checks and review."""
    task = store.get_task(task_id)
    existing, attachment_sha = validate_acceptance(task, note_bytes)
    if existing is not None:
        return existing
    product_id = task["product"]["product_id"]
    manual_ids = [c["id"] for c in task["spec"]["worker_contract"]["acceptance"] if c["kind"] == "manual"]
    receipt = {
        "disposition": "accepted",
        "criteria": manual_ids,
        "product_id": product_id,
        "base_commit": task["base_commit"],
        "run_id": task["active_run_id"],
        "attachment_sha256": attachment_sha,
        "recorded_at": time.time(),
    }
    receipt["receipt_id"] = sha256_bytes(canonical_json(receipt))
    store.update_task(task_id, acceptance=receipt, expected_revision=task["revision"])
    store.append_event(task_id, "acceptance_recorded",
                       {k: receipt[k] for k in ("product_id", "base_commit", "receipt_id")}, run_id=receipt["run_id"])
    return receipt
