"""Material scoping and the durable, pull-only parent receipt outbox."""
import time

from ato import task_material
from ato.spec import require
from ato.workflows.spec import FINAL, digest

OPERATIONS = frozenset({"input_add", "input_list", "receipts", "receipt_ack"})
CONTROLLER = {"delivery": "controller_pull", "live_steer": False, "runtime_acknowledgment": False}
FINAL_VERIFIER = {"delivery": "next_verification_run", "live_steer": False, "runtime_acknowledgment": False}

EVENT_TYPES = {
    "passed": "passed",
    "blocked": "blocked",
    "waiting_input": "human_input_required",
    "awaiting_acceptance": "manual_acceptance_required",
    "unknown": "execution_unknown",
    "stopped": "stopped",
    "invalidating": "product_invalidating",
    "invalidated": "product_invalidated",
    "integration_conflict": "integration_conflict",
}


def records(parent, name):
    state = parent["state"] if name is None else parent["state"]["nodes"][name]
    return state.get("task_inputs", [])


def append(parent, name, args, *, actor, origin):
    state = parent["state"]
    target = state if name is None else state["nodes"][name]

    def admit():
        require(state["status"] not in {"completed", "notifying"}, "INPUT_TASK_COMPLETED", args["task_id"])
        if name is not None:
            # Revoking a pinned product is the explicit rebuild operation's work.
            require(not target.get("artifact") and target["state"] not in {"passed", "awaiting_acceptance",
                         "invalidating", "invalidated"}, "INPUT_REBUILD_REQUIRED", args["task_id"])
        if name == FINAL:
            spec = parent["spec"]["parent"]
            require(spec.get("reviewer") or any(c["kind"] == "manual" for c in spec["worker_contract"]["acceptance"]),
                    "TASK_CONTROL_UNSUPPORTED", args["task_id"])

    row, created = task_material.append(records(parent, name), args["task_id"], args,
                                        actor=actor, origin=origin, admit=admit)
    if created:
        target.setdefault("task_inputs", []).append(row)
    return row, created


def capture(parent, *, name=None):
    """Invoked inside each authoritative DAG save, before the same transaction commits."""
    state = parent["state"]
    outbox = state.get("receipt_outbox")
    known = outbox["keys"] if outbox else {}
    nodes = state["nodes"]
    selected = nodes.items() if name is None else [(name, nodes[name])]
    for name, node in selected:
        kind = EVENT_TYPES.get(node["state"])
        if kind is None:
            continue
        artifact = node.get("artifact") or {}
        if kind == "blocked" and node.get("run_outcome") == "failed":
            kind = "failed"
        if name == FINAL and kind == "passed":
            kind = "final_acceptance_passed"
        body = {
            "parent_id": parent["id"], "child_id": node["task_id"], "child_key": name,
            "role": "final_acceptance" if name == FINAL else "child",
            "generation": node["generation"], "run_id": node.get("run_id"),
            "run_outcome": node.get("run_outcome"), "run_error": node.get("run_error"),
            "product_id": artifact.get("product_id") or node.get("observed_product_id"),
            "input_revision": node.get("input_revision"),
            "input_material_sha256": node.get("input_material_sha256"),
            "input_sha256": digest(node["manifest"]) if node.get("manifest") else None,
            "type": kind, "reason": node.get("error") or {
                "human_input_required": "NEEDS_INPUT", "manual_acceptance_required": "MANUAL_REQUIRED",
                "execution_unknown": "EXECUTION_UNKNOWN",
            }.get(kind),
        }
        receipt_id = "receipt-" + digest(body)
        if receipt_id in known:
            continue
        if outbox is None:
            outbox = state["receipt_outbox"] = {"events": [], "keys": known, "consumers": {}}
        cursor = len(outbox["events"]) + 1
        known[receipt_id] = cursor
        outbox["events"].append({
            **body, "receipt_id": receipt_id, "cursor": cursor, "created_at": time.time(),
            "evidence": {"task_id": node["task_id"], "run_id": body["run_id"],
                         "generation": body["generation"], "operation": "evidence",
                         "section": "execution", "historical_section": "history"},
        })


def _consumer(actor, name):
    return digest([actor, name])


def read_receipts(parent, args, actor):
    outbox = parent["state"].get("receipt_outbox") or {"events": [], "consumers": {}}
    checkpoint = outbox["consumers"].get(_consumer(actor, args["consumer"]), {})
    acknowledged = checkpoint.get("cursor", 0)
    cursor, limit = args.get("cursor", acknowledged), args.get("limit", 20)
    events = outbox["events"]
    require(cursor <= len(events), "STALE_REQUEST", parent["id"])
    rows = []
    for event in events[cursor:cursor + limit]:
        node = parent["state"]["nodes"][event["child_key"]]
        current_generation = node["generation"] == event["generation"]
        rows.append({**event, "delivery": "acknowledged" if event["cursor"] <= acknowledged else "pending",
                     "current_generation": current_generation,
                     "current_run": current_generation and event["run_id"] is not None
                                    and event["run_id"] == node["run_id"]})
    return {"parent_id": parent["id"], "consumer": args["consumer"], "acknowledged_cursor": acknowledged,
            "receipts": rows, "next_cursor": rows[-1]["cursor"] if rows else cursor,
            "has_more": cursor + len(rows) < len(events), "delivery_transport": "pull"}


def acknowledge(parent, args, actor):
    outbox = parent["state"].get("receipt_outbox")
    cursor = args["cursor"]
    require(outbox and cursor <= len(outbox["events"]), "STALE_REQUEST", parent["id"])
    event = outbox["events"][cursor - 1]
    require(event["receipt_id"] == args["receipt_id"], "STALE_REQUEST", parent["id"])
    key = _consumer(actor, args["consumer"])
    prior = outbox["consumers"].get(key)
    changed = prior is None or cursor > prior["cursor"]
    if changed:
        # Bound consumer metadata without removing any historical event.
        require(prior is not None or len(outbox["consumers"]) < 128, "INPUT_LIMIT", parent["id"])
        outbox["consumers"][key] = {"cursor": cursor, "acknowledged_at": time.time()}
    return {"parent_id": parent["id"], "consumer": args["consumer"], "cursor": cursor,
            "receipt_id": args["receipt_id"], "state": "acknowledged"}, changed


def call(parent, store, operation, args, *, actor, origin, journal=None, protected_env=()):
    from ato.workflows.interfaces import select_child

    parent_id = parent["id"]
    child_id = args.get("child_task_id")
    if args["task_id"] != parent_id:
        require(child_id is None, "USAGE", parent_id)
        child_id = args["task_id"]
    name = select_child(parent, child_id) if child_id else None
    if operation in {"receipts", "receipt_ack"}:
        require(name is None, "PARENT_TASK_CONTROL", parent_id)
    if operation == "receipts":
        return read_receipts(parent, args, actor)
    if operation == "input_list":
        target_id = parent_id if name is None else parent["state"]["nodes"][name]["task_id"]
        return task_material.page(records(parent, name), {**args, "task_id": target_id})
    if operation == "input_add":
        task_material.validate_material(args, protected_env=protected_env)

    if hasattr(store, "collaborate"):
        return store.collaborate(parent_id, name, operation, args, actor=actor, origin=origin)

    def effect():
        with store.lease(parent_id, timeout=2.5):
            current = store.get(parent_id)
            result, changed = mutate(current, name, operation, args, actor=actor, origin=origin)
            if changed:
                store.save(current)
            return result

    return task_material.via_journal(journal, operation, args, actor, parent_id, effect)


def mutate(parent, name, operation, args, *, actor, origin):
    if operation == "receipt_ack":
        return acknowledge(parent, args, actor)
    identity = parent["id"] if name is None else parent["state"]["nodes"][name]["task_id"]
    return append(parent, name, {**args, "task_id": identity}, actor=actor, origin=origin)
