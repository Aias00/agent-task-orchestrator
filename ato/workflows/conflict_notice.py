"""Parent-authority conflict notices, using the Go parent exception journal format."""
from datetime import datetime, timezone
import json

from ato import codex_notify, config
from ato.spec import TaskError, new_id, sha256_bytes
from ato.workflows.conflict_repair import CLEANUP_UNKNOWN, TERMINAL, current, opted_in
from ato.workflows.spec import digest

FIELD = "go_parent_exception_outbox"
KIND = "parent_task_blocked"


def _now():
    return datetime.now(timezone.utc).isoformat().replace("+00:00", "Z")


def _active(parent, node, repair):
    if not node or not repair:
        return False
    pins = (node.get("manifest") or {}).get("dependencies") or []
    sources = parent["state"]["nodes"]
    return (not parent["stop_requested"] and parent["state"].get("backend") == "local"
            and not parent["state"].get("cluster_mirror") and node.get("run_id") is None
            and repair["manifest_sha256"] == digest(node["manifest"])
            and repair["epoch"] == parent["control_epoch"]
            and repair["owner"] == parent["owner"] and repair["spec_sha256"] == parent["spec_digest"]
            and (repair["state"] in TERMINAL or repair["reason"] == CLEANUP_UNKNOWN)
            and all((source := sources.get(pin["node"])) and source["state"] == "passed"
                    and pin == {"node": pin["node"], **(source.get("artifact") or {})} for pin in pins)
            and not (repair["reason"] == "REPAIR_NOT_AUTHORIZED" and parent["id"] in opted_in()))


def capture(parent):
    state = parent["state"]
    origin, target = state["origin"]
    if origin != "codex" or not codex_notify.queue_message_id(target):
        return
    for name, node in state["nodes"].items():
        repair = current(parent, node)
        if not _active(parent, node, repair):
            continue
        key = repair["key"]
        ident = "notice-" + sha256_bytes(key.encode())[:32]
        journal = state["receipt_outbox"].setdefault(FIELD, {})
        previous = journal.get(ident)
        if previous and (previous.get("Attempt") or previous["Epoch"] != repair["epoch"]
                         or previous["Notice"]["State"] not in {"pending", "claimed", "cancelled"}
                         or (previous["Notice"]["State"] != "cancelled" and previous.get("RepairReason") == repair["reason"])):
            continue
        if any(n["MemberID"] == node["task_id"] and n["Generation"] == node["generation"]
                                   and n["Epoch"] == parent["control_epoch"] and n["Notice"]["Kind"] == KIND
                                   and not n["Notice"]["DedupeKey"].startswith("parent-conflict:")
                                   and n["Notice"]["State"] in {"sent", "unknown", "muted"}
                                   for n in journal.values()):
            continue
        spec = parent["spec"]
        journal[ident] = {
            "Owner": parent["owner"], "Member": name, "MemberID": node["task_id"],
            "Generation": node["generation"], "Epoch": parent["control_epoch"], "RepairReason": repair["reason"],
            "Notice": {"ID": ident, "TaskID": parent["id"], "Kind": KIND, "DedupeKey": key,
                       "Target": target, "Origin": {"Kind": "codex", "SessionID": target},
                       "Repository": {"Alias": spec.get("repo_alias", ""), "Key": spec["repo_key"],
                                      "Root": spec["repo_root"]},
                       "Body": f"ATO 父任务 {parent['id']} 的阶段 {name} 需要处理 Git 集成冲突（{repair['reason']}）。请查看状态并通过父任务执行 resolve。",
                       "State": "pending", "UpdatedAt": _now()},
        }


def history(parent):
    rows = parent["state"].get("receipt_outbox", {}).get(FIELD, {})
    return [{"id": n["ID"], "kind": n["Kind"], "state": n["State"], "child_key": row["Member"],
             "child_task_id": row["MemberID"], "generation": row["Generation"], "control_epoch": row["Epoch"],
             "updated_at": datetime.fromisoformat(n["UpdatedAt"]).timestamp(),
             "error": "DELIVERY_UNCONFIRMED" if n["State"] == "unknown" else n.get("Reason")}
            for row in rows.values() if (n := row["Notice"])["DedupeKey"].startswith("parent-conflict:")]


def _transition(store, identity, ident, callback):
    with store.lease(identity, timeout=0.25), store.tx() as con:
        raw = con.execute("SELECT * FROM workflows WHERE id=?", (identity,)).fetchone()
        parent = store._decode(raw)
        journal = parent["state"].get("receipt_outbox", {}).get(FIELD, {})
        row = journal.get(ident)
        if not row or not callback(parent, row):
            return False
        con.execute("UPDATE workflows SET state_json=? WHERE id=?",
                    (json.dumps(parent["state"], ensure_ascii=False, sort_keys=True, separators=(",", ":")), identity))
        return True


def dispatch(tasks, sender, stats):
    from ato.workflows.store import WorkflowStore

    store = WorkflowStore(tasks.db_file, readonly=True)
    if not store.version:
        return
    with store.tx(write=False) as con:
        pending = con.execute(f"""SELECT w.id, n.key, n.value FROM workflows w
            JOIN json_each(w.state_json,'$.receipt_outbox.{FIELD}') n
            WHERE json_extract(n.value,'$.Notice.DedupeKey') LIKE 'parent-conflict:%'
              AND (json_extract(n.value,'$.Notice.State')='pending' OR
                  (json_extract(n.value,'$.Notice.State')='claimed'
                   AND julianday(json_extract(n.value,'$.Expires'))<=julianday('now')))
            ORDER BY json_extract(n.value,'$.Notice.UpdatedAt'), n.key LIMIT 100""").fetchall()
    settings = config.load_settings()
    for identity, ident, raw in pending:
        sampled = json.loads(raw)
        notice = sampled["Notice"]
        target = notice["Target"]
        disposition = "unknown"
        if not settings.get("notifications_enabled", True) or config.is_repo_muted(notice["Repository"]["Root"], settings):
            disposition = "muted"
        else:
            try:
                codex_notify.session_path(config.codex_home(), target)
            except (ValueError, TypeError):
                disposition = "unsupported"
        attempt = new_id("claim")

        outcome = None

        def begin(parent, row):
            nonlocal outcome
            if row != sampled:
                return False
            node = parent["state"]["nodes"].get(row["Member"])
            repair = current(parent, node) if node else None
            active = (_active(parent, node, repair) and repair["key"] == notice["DedupeKey"]
                      and repair["reason"] == row.get("RepairReason")
                      and parent["owner"] == row["Owner"] and parent["control_epoch"] == row["Epoch"]
                      and node["task_id"] == row["MemberID"] and node["generation"] == row["Generation"]
                      and list(parent["state"]["origin"]) == ["codex", target]
                      and parent["spec"]["repo_root"] == notice["Repository"]["Root"]
                      and parent["spec"]["repo_key"] == notice["Repository"]["Key"])
            outcome = disposition if active else "cancelled"
            row["Notice"].update(State=outcome, UpdatedAt=_now())
            if outcome == "unknown":
                row.update(Attempt=attempt, Started=_now())
            return True

        try:
            if not _transition(store, identity, ident, begin):
                continue
        except TaskError as exc:
            if exc.code in {"BUSY", "FORBIDDEN", "NOT_FOUND"}:
                continue
            raise
        if outcome != "unknown":
            if outcome in stats:
                stats[outcome] += 1
            continue
        try:
            ok, receipt_id, _ = sender(config.codex_home(), target, notice["Body"],
                                       queue_bin=settings.get("codex_queue_bin"))
            receipt = codex_notify.queue_message_id(receipt_id)
            if ok and receipt and receipt != codex_notify.queue_message_id(target):
                def finish(_, row):
                    if row.get("Attempt") != attempt or row["Notice"]["State"] != "unknown":
                        return False
                    row["Notice"].update(State="sent", ReceiptID=receipt, UpdatedAt=_now())
                    return True

                if _transition(store, identity, ident, finish):
                    stats["sent"] += 1
                    continue
        except Exception:
            pass  # The send intent is durable and deliberately never replayed.
        stats["unknown"] += 1
