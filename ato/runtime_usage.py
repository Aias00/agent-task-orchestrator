"""Task-scoped native usage and sanitized incident projections."""
from __future__ import annotations

import json
import math

from ato.spec import canonical_json, sha256_bytes

TOKENS = ("input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens")
SAMPLE_KEYS = {
    "codex_exec": ("input_tokens", "output_tokens", "cached_input_tokens", None),
    "codex_app_server": ("inputTokens", "outputTokens", "cachedInputTokens", "cacheWriteInputTokens"),
    "claude": ("input_tokens", "output_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"),
    "pi": ("input", "output", "cacheRead", "cacheWrite"),
}


def sample(source, usage, *, event, scope, thread=None, cost_usd=None, mode="cumulative"):
    data = usage if isinstance(usage, dict) else {}
    values = {}
    for key, native in zip(TOKENS, SAMPLE_KEYS[source]):
        number = data.get(native)
        values[key] = number if type(number) is int and 0 <= number < 2 ** 53 else None
    estimate_usd = data["cost"].get("total") if source == "pi" and isinstance(data.get("cost"), dict) else None
    def valid_cost(number):
        return type(number) in {float, int} and 0 <= number < 2 ** 53 and math.isfinite(number)
    native = float(cost_usd) if valid_cost(cost_usd) else None
    estimate = float(estimate_usd) if valid_cost(estimate_usd) else None
    return {"source": source, "scope": scope, "mode": mode,
            "thread_sha256": sha256_bytes(thread.encode()) if isinstance(thread, str) and 0 < len(thread) <= 256 else None,
            "event": event, **values, "native_cost": native, "currency": "USD" if native is not None else None,
            "estimated_cost": estimate, "estimated_currency": "USD" if estimate is not None else None}


def record(store, task_id, run_id, attempt, provider, samples):
    if not samples:
        return
    with store.tx() as con:
        for value in samples:
            data = {**value, "attempt": attempt, "provider": provider}
            identity = sha256_bytes(canonical_json([
                run_id, attempt, provider, data["source"], data["thread_sha256"], data["scope"], data["event"],
            ]))
            if con.execute("""SELECT 1 FROM events WHERE task_id=? AND run_id=? AND kind='worker_usage'
               AND json_extract(detail_json,'$.sample_id')=?""", (task_id, run_id, identity)).fetchone():
                continue
            if data["mode"] == "cumulative":
                previous = con.execute("""SELECT detail_json FROM events WHERE task_id=? AND run_id=?
                    AND kind='worker_usage' AND json_extract(detail_json,'$.mode')='cumulative'
                    AND json_extract(detail_json,'$.attempt')=? AND json_extract(detail_json,'$.provider')=?
                    AND json_extract(detail_json,'$.source')=? AND json_extract(detail_json,'$.scope')=?
                    AND json_extract(detail_json,'$.thread_sha256') IS ? ORDER BY id DESC LIMIT 1""",
                    (task_id, run_id, attempt, provider, data["source"], data["scope"], data["thread_sha256"])).fetchone()
                if previous:
                    earlier = json.loads(previous["detail_json"])
                    if any(earlier[key] is not None and data[key] is not None and data[key] < earlier[key]
                           for key in (*TOKENS, "native_cost")):
                        continue
            from ato.task_material import _event
            _event(con, task_id, "worker_usage", {**data, "sample_id": identity}, run_id)


def _sum(values):
    return sum(values) if values and all(value is not None for value in values) else None


def totals(rows):
    return {**{key: _sum([r[key] for r in rows]) for key in TOKENS},
            "native_cost": _sum([r["native_cost"] for r in rows]),
            "currency": "USD" if rows and all(r["currency"] == "USD" for r in rows) else None,
            "estimated_cost": _sum([r.get("estimated_cost") for r in rows]),
            "estimated_currency": "USD" if rows and all(r.get("estimated_currency") == "USD" for r in rows) else None}


# Select one monotonic cumulative snapshot per scope; independent deltas each count once.
_EFFECTIVE_USAGE = """
WITH samples AS (
    SELECT id,run_id,detail_json,
           row_number() OVER (PARTITION BY run_id,
               json_extract(detail_json,'$.attempt'),json_extract(detail_json,'$.provider'),
               json_extract(detail_json,'$.source'),json_extract(detail_json,'$.thread_sha256'),
               json_extract(detail_json,'$.scope'), CASE WHEN json_extract(detail_json,'$.mode')='delta' THEN id END
               ORDER BY id DESC) AS rank
    FROM events WHERE task_id=? AND kind='worker_usage'
)
SELECT id,run_id,detail_json FROM samples s WHERE rank=1
AND (json_extract(s.detail_json,'$.mode')='cumulative' OR NOT EXISTS (
    SELECT 1 FROM samples c WHERE c.run_id=s.run_id
    AND json_extract(c.detail_json,'$.mode')='cumulative'
    AND json_extract(c.detail_json,'$.attempt')=json_extract(s.detail_json,'$.attempt')
    AND json_extract(c.detail_json,'$.provider')=json_extract(s.detail_json,'$.provider')
    AND json_extract(c.detail_json,'$.source')=json_extract(s.detail_json,'$.source')
    AND json_extract(c.detail_json,'$.scope')=json_extract(s.detail_json,'$.scope')
    AND json_extract(c.detail_json,'$.thread_sha256') IS json_extract(s.detail_json,'$.thread_sha256')
))
"""


def report(store, task_id, *, cursor=0, limit=20, section="summary"):
    with store.tx(write=False) as con:
        if section == "samples":
            rows = con.execute(_EFFECTIVE_USAGE + " AND id>? ORDER BY id LIMIT ?", (task_id, cursor, limit + 1)).fetchall()
            return {"samples": [{"cursor": row["id"], "run_id": row["run_id"], **json.loads(row["detail_json"])}
                                for row in rows[:limit]],
                    "next_cursor": rows[limit - 1]["id"] if len(rows) > limit else None}
        incident_rows = con.execute("""
            SELECT min(id) AS cursor,max(id) AS latest_event,min(created_at) AS first_seen,
                   max(created_at) AS last_seen,count(*) AS occurrences,
                   json_extract(detail_json,'$.fingerprint') AS fingerprint,
                   json_extract(detail_json,'$.provider') AS provider,
                   json_extract(detail_json,'$.category') AS category,
                   json_extract(detail_json,'$.phase') AS phase,
                   json_extract(detail_json,'$.origin') AS origin,
                   json_extract(detail_json,'$.code') AS code
            FROM events WHERE task_id=? AND kind IN ('worker_failure_evidence','runtime_incident')
            GROUP BY fingerprint HAVING min(id)>? ORDER BY min(id) LIMIT ?
            """, (task_id, cursor, limit + 1)).fetchall()
        incidents = [{"task_id": task_id, **dict(row)} for row in incident_rows[:limit]]
        if section == "incidents":
            return {"incidents": incidents, "next_cursor": incidents[-1]["cursor"] if len(incident_rows) > limit else None}
        rows = con.execute(_EFFECTIVE_USAGE, (task_id,))
        metrics = dict.fromkeys((*TOKENS, "native_cost", "estimated_cost"), 0)
        counted = 0
        for row in rows:
            counted += 1
            data = json.loads(row["detail_json"])
            for key, value in metrics.items():
                metrics[key] = value + data[key] if value is not None and data[key] is not None else None
        attempts = con.execute("SELECT count(*) FROM events WHERE task_id=? AND kind='worker_dispatch_open'",
                               (task_id,)).fetchone()[0]
        known_attempts = con.execute("""
            SELECT count(*) FROM (SELECT 1 FROM events WHERE task_id=? AND kind='worker_usage'
                GROUP BY run_id,json_extract(detail_json,'$.attempt'))
            """, (task_id,)).fetchone()[0]
        # Historical attempts without instrumentation cannot contribute a true total.
        historical = con.execute("""SELECT 1 FROM events e WHERE e.task_id=? AND e.kind='worker_started'
            AND NOT EXISTS (SELECT 1 FROM events d WHERE d.task_id=e.task_id AND d.run_id=e.run_id
                AND d.kind='worker_dispatch_open') LIMIT 1""", (task_id,)).fetchone()
    complete = bool(counted) and attempts == known_attempts and not historical
    usage = {key: value if complete else None for key, value in metrics.items()}
    return {"usage": {**usage, "currency": "USD" if usage["native_cost"] is not None else None,
                      "estimated_currency": "USD" if usage["estimated_cost"] is not None else None,
                      "sampling": "worker_invocations", "samples": counted, "observed_attempts": known_attempts,
                      "recorded_attempts": attempts, "historical_unknown": bool(historical)},
            "incidents": incidents, "incidents_truncated": len(incident_rows) > limit}


SECTIONS = {"runtime": "summary", "usage": "samples", "incidents": "incidents"}


def read(store, task_id, section, arguments):
    return report(store, task_id, limit=arguments.get("limit", 20), cursor=arguments.get("cursor", 0),
                  section=SECTIONS[section])


def rebind(result, public_task_id):
    if result is None:
        return None
    if "incidents" not in result:
        return result
    return {**result, "incidents": [{**incident, "task_id": public_task_id} for incident in result["incidents"]]}


def parent_report(children, final):
    by_task = {item["task_id"]: item.get("runtime_evidence") for item in (*children, final)}
    counts_as_worker = [by_task[child["task_id"]] for child in children]
    usage = totals([(item or {}).get("usage") or dict.fromkeys((*TOKENS, "native_cost", "currency"))
                    for item in counts_as_worker])
    groups = {}
    for task_id, evidence in by_task.items():
        for incident in (evidence or {}).get("incidents", ()):
            fingerprint = incident["fingerprint"]
            if fingerprint not in groups:
                groups[fingerprint] = {key: incident[key] for key in
                                       ("fingerprint", "provider", "category", "phase", "origin", "code",
                                        "first_seen", "last_seen", "occurrences")}
                groups[fingerprint]["occurrences"] = 0
                groups[fingerprint]["evidence"] = []
            group = groups[fingerprint]
            group["first_seen"] = min(group["first_seen"], incident["first_seen"])
            group["last_seen"] = max(group["last_seen"], incident["last_seen"])
            group["occurrences"] += incident["occurrences"]
            group["evidence"].append({"task_id": task_id, "latest_event": incident["latest_event"]})
    incidents = sorted(groups.values(), key=lambda value: (-value["last_seen"], value["fingerprint"]))
    return {"usage": usage, "incidents": incidents[:20],
            "incidents_truncated": len(incidents) > 20 or any(
                evidence and evidence.get("incidents_truncated") for evidence in by_task.values()),
            "unobserved_tasks": [task_id for task_id, evidence in by_task.items() if evidence is None]}
