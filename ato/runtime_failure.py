"""Machine failure evidence and the worker replay gate."""
from __future__ import annotations

from contextlib import contextmanager
from dataclasses import asdict, dataclass
import json
import random
import time

from ato.spec import TaskError, canonical_json, sha256_bytes

CATEGORIES = {
    "network", "rate_limit", "overload", "provider_error", "quota", "billing", "auth",
    "model_unavailable", "context_overflow", "session_invalid", "protocol", "unknown",
}
TRANSIENT = {"network", "rate_limit", "overload", "provider_error"}
PREFLIGHT = {"EXECUTABLE_UNAVAILABLE", "SANDBOX_UNAVAILABLE", "CODEX_APP_UNSUPPORTED"}
MAX_BACKOFF_SECONDS = 30


@dataclass(frozen=True)
class Failure:
    provider: str
    runtime: str
    source: str
    code: str
    category: str
    phase: str
    execution: str = "unknown"
    side_effects: str = "unknown"
    origin: str = "unknown"
    retry_after_seconds: float | None = None

    def __post_init__(self):
        if self.category not in CATEGORIES:
            raise ValueError("unknown failure category")

    @property
    def safe_to_retry(self):
        return (self.phase == "pre_execution" and self.execution == self.side_effects == "none"
                and self.category in TRANSIENT)

    def evidence(self, attempt, delay=None):
        fingerprint = sha256_bytes(canonical_json([
            self.provider, self.runtime, self.source, self.code, self.category, self.phase,
        ]))
        action = ("retry" if delay is not None else "reconcile" if self.execution == "unknown"
                  else "inspect_configuration" if self.phase == "pre_execution" else "inspect_evidence")
        return {**asdict(self), "fingerprint": fingerprint, "attempt": attempt,
                "safe_to_retry": self.safe_to_retry, "next_action": action,
                "retry_at": time.time() + delay if delay is not None else None}


def delay_for(failure, attempt, limit):
    if not failure.safe_to_retry or attempt >= limit:
        return None
    retry_after = failure.retry_after_seconds
    if retry_after is not None and not 0 <= retry_after <= MAX_BACKOFF_SECONDS:
        return None
    return max(retry_after or 0, random.uniform(0.5, 1) * min(2 ** min(attempt, 5), MAX_BACKOFF_SECONDS))


def wait(delay, stopped):
    end = time.monotonic() + delay
    while not stopped() and (remaining := end - time.monotonic()) > 0:
        time.sleep(min(remaining, 0.1))
    return not stopped()


def classify(provider, runtime, result):
    failure = result.metadata.get("failure")
    if isinstance(failure, Failure):
        return failure
    if result.metadata.get("reported_result") or "result" in result.metadata and provider == "dsh":
        return None
    code = result.blocker
    if code == "AUTH_BLOCKED" and result.metadata.get("auth_witness"):
        return Failure(provider, runtime, result.metadata["auth_witness"], code, "auth", "submitted",
                       origin="external")
    if code in PREFLIGHT:
        return Failure(provider, runtime, "adapter", code, "protocol", "pre_execution",
                       "none", "none", "ato")
    if code in {"INVALID_PROTOCOL", "SECRET_IN_WORKER_OUTPUT"} or str(code).startswith("DSH_INVALID_"):
        return Failure(provider, runtime, "adapter", "INVALID_PROTOCOL", "protocol", "submitted", origin="ato")
    if result.status in {"failed", "blocked"}:
        code = code if code in {"TIMEOUT", "STOPPED", "CLEANUP_BLOCKED"} else "TERMINAL_UNVERIFIED"
        return Failure(provider, runtime, "adapter", code, "unknown", "submitted")
    return None


@contextmanager
def verification_dispatch(store, task_id, run_id, phase):
    """Fence a launched verification phase whose owner might die before collecting the result."""
    store.append_event(task_id, "verification_dispatch_open", {
        "source": phase, "execution": "unknown", "side_effects": "unknown",
    }, run_id=run_id, durable=True)
    try:
        yield
    except TaskError as exc:
        if exc.code != "STOPPED":
            raise
        # STOP from the command runner follows verified cleanup.
        store.append_event(task_id, "verification_dispatch_resolved", {"source": phase, "stopped": True},
                           run_id=run_id, durable=True)
        raise
    else:
        store.append_event(task_id, "verification_dispatch_resolved", {"source": phase}, run_id=run_id, durable=True)


def pending(con, task_id):
    """Find the most recent dispatch fence, including interrupted controller writes."""
    row = con.execute("""
        SELECT kind, id, run_id, detail_json FROM events WHERE task_id=?
        AND kind IN ('worker_dispatch_open','worker_dispatch_resolved','worker_failure_evidence',
                     'verification_dispatch_open','verification_dispatch_resolved')
        ORDER BY id DESC LIMIT 1
        """, (task_id,)).fetchone()
    if row is None:
        legacy = con.execute("""SELECT e.id,e.run_id FROM events e WHERE e.task_id=? AND e.kind='worker_started'
            AND NOT EXISTS (SELECT 1 FROM events f WHERE f.task_id=e.task_id AND f.run_id=e.run_id
                AND f.kind='worker_finished' AND f.id>e.id) ORDER BY e.id DESC LIMIT 1""", (task_id,)).fetchone()
        return ({"event_id": legacy["id"], "run_id": legacy["run_id"], "execution": "unknown",
                 "side_effects": "unknown", "source": "legacy_worker_start"} if legacy else None)
    if row["kind"] in {"worker_dispatch_resolved", "verification_dispatch_resolved"}:
        return None
    detail = json.loads(row["detail_json"])
    if row["kind"] == "worker_failure_evidence" and detail["execution"] != "unknown":
        return None
    return {"event_id": row["id"], "run_id": row["run_id"], "dispatch_kind": row["kind"], **detail}


def latest_failure(store, task_id, *, run_id=None):
    with store.tx(write=False) as con:
        row = con.execute("""SELECT id, run_id, detail_json, created_at FROM events
            WHERE task_id=? AND (? IS NULL OR run_id=?) AND kind IN ('worker_failure_evidence','runtime_incident')
            ORDER BY id DESC LIMIT 1""", (task_id, run_id, run_id)).fetchone()
    return ({"event_id": row["id"], "run_id": row["run_id"], "at": row["created_at"],
             **json.loads(row["detail_json"])} if row else None)
