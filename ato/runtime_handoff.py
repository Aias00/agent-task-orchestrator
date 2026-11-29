"""Bounded machine evidence for a newly launched worker."""
from __future__ import annotations

import os
import re
import subprocess
import time

from ato import worktree
from ato.adapters.base import redact_secrets, secret_values
from ato.spec import TaskError, canonical_json, sha256_bytes

PORTABLE_SECRET = re.compile(
    r"(?i)(?:bearer\s+[^\s,;\"']+|(?:api[_-]?key|password|access[_-]?token|secret)\s*[:=]\s*[^\s,;\"']+"
    r"|https?://[^/\s]+@|\b(?:sk|ghp|github_pat)-?_[A-Za-z0-9_-]{8,})"
)


def sanitize(text):
    return PORTABLE_SECRET.sub("[redacted]", redact_secrets(str(text), secret_values(os.environ)))


def build(store, task, run, snapshot, attempt, *, lineage=None, candidate=None, prior_failure=None, model_feedback=None):
    task_id, run_id = task["id"], run["id"]
    checks = store.latest_checks(task_id)
    previous_runs = store.list_runs(task_id)[-4:]
    review = store.latest_review(task_id)
    product = candidate or task.get("product") or {}
    events = store.list_events(task_id, limit=32)
    evidence_kinds = {"checks_finished", "worker_failure_evidence", "guardrail_violation",
                      "repeated_no_progress", "host_git_finalization", "worker_dispatch_open"}
    try:
        path = worktree.verify_worktree(task)
        head = worktree.git_text(path, "rev-parse", "--verify", "HEAD")
    except (TaskError, OSError, ValueError, subprocess.SubprocessError):
        head = None
    reconciliations = [{"event_id": row["id"], "run_id": row["run_id"],
                        "evidence_sha256": row["detail"]["evidence_sha256"],
                        "at": row["created_at"]} for row in events if row["kind"] == "runtime_reconciliation"]
    inputs = [{"input_id": row["detail"]["input_id"], "revision": row["detail"]["revision"],
               "state": row["kind"], "at": row["created_at"], "event_id": row["id"]}
              for row in events if row["kind"] in {"native_input_ack", "native_input_reconciled"}]
    facts = {
        "binding": {"task_id": task_id, "run_id": run_id, "attempt": attempt,
                    "base_commit": task["base_commit"], "head": head, "branch": sanitize(task["branch"]),
                    "parent_id": (lineage or {}).get("parent_id"), "generation": (lineage or {}).get("generation"),
                    "control_epoch": (lineage or {}).get("control_epoch"),
                    "repository_sha256": sha256_bytes(task["repo_key"].encode()),
                    "worktree_sha256": sha256_bytes(task["worktree_path"].encode()),
                    "task_revision": task["revision"], "spec_sha256": task["spec_sha256"],
                    "input_revision": snapshot["revision"], "input_sha256": snapshot["sha256"],
                    "provider_session": None},
        "product": {key: product.get(key) for key in ("product_id", "checks_sha256", "base")},
        "prior_native_input": inputs[:8],
        "checks": [{key: row.get(key) for key in ("criterion_id", "state", "receipt_id")}
                   for row in checks[:32]],
        "review": {key: review.get(key) for key in ("run_id", "product_id", "round", "verdict")}
                  if review else None,
        "runs": [{key: row.get(key) for key in ("id", "phase", "outcome", "error_code")} for row in previous_runs],
        "events": [{key: row.get(key) for key in ("id", "run_id", "kind", "created_at")}
                   for row in events if row["kind"] in evidence_kinds][:12],
        "open_question_ids": [row["id"] for row in store.list_questions(task_id, state="open")[:16]],
        "previous_failure": prior_failure,
        "operator_reconciliations": reconciliations[:4],
        "external_actions": ("Verify any previously requested push, release, or external write against authoritative evidence "
                             "before attempting it. Treat acknowledged or reconciled live inputs as historical context."),
    }
    payload = {"source": "ato.task_run_product_checks", "at": time.time(), "facts": facts,
               "facts_sha256": sha256_bytes(canonical_json(facts))}
    if model_feedback:
        clean = sanitize(model_feedback)[:2000]
        payload["model_feedback"] = {"source": "prior_reviewer", "text": clean,
                                     "sha256": sha256_bytes(clean.encode())}
    return payload
