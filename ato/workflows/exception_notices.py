"""Route actionable local DAG exceptions through the existing Codex outbox."""
import re

from ato import codex_notify, config
from ato.spec import TaskError
from ato.workflows.store import SCHEMA_VERSION, WorkflowStore

BLOCKED = "parent_task_blocked"
INPUT = "parent_task_waiting_input"
KINDS = {BLOCKED, INPUT}


def _current(tasks, workflow):
    state = workflow["state"]
    origin, target = state["origin"]
    if (workflow["stop_requested"] or state.get("cluster_mirror") or state.get("backend") != "local"
            or state["status"] not in {"blocked", "waiting_input", "running"}
            or origin != "codex" or not codex_notify.queue_message_id(target)):
        return
    for name, node in state["nodes"].items():
        phase = node["state"]
        # Git conflicts already have an authority-bound delivery journal.
        if phase not in {"blocked", "waiting_input", "awaiting_acceptance", "invalidated"}:
            continue
        member = node["task_id"]
        run = node.get("run_id")
        try:
            task = tasks.get_task(member)
        except TaskError as err:
            if err.code != "NOT_FOUND":
                raise
            continue
        if (task["origin_kind"] != "child_task" or task["repo_key"] != workflow["spec"]["repo_key"]
                or task["repo_root"] != workflow["spec"]["repo_root"]):
            continue
        if run and (task["stop_requested"] or task["active_run_id"] != run):
            continue
        if phase == "waiting_input" and (task["status"] != "waiting_input" or not tasks.list_questions(member, state="open")):
            continue
        if phase == "awaiting_acceptance" and (not node.get("artifact") or node.get("acceptance")):
            continue
        kind = INPUT if phase in {"waiting_input", "awaiting_acceptance"} else BLOCKED
        reason = node.get("error") or ("HUMAN_REQUIRED" if kind == INPUT else "BLOCKED")
        if not re.fullmatch(r"[A-Z][A-Z0-9_]{0,79}", reason):
            reason = "BLOCKED" if kind == BLOCKED else "HUMAN_REQUIRED"
        key = f"{kind}:{workflow['id']}:{member}:{node['generation']}:{run or 'preparation'}:{phase}:{reason}"
        body = (f"ATO 父任务 {workflow['id']} 的阶段 {name}（子任务 {member}）需要处理，原因 {reason}。"
                f"请用 ato status {workflow['id']} 查看当前阻塞和后续操作。")
        yield dict(kind=kind, task_id=member, target_session=target, dedupe_key=key, body=body), run, phase


def sample(tasks):
    workflows = WorkflowStore(tasks.db_file, readonly=True)
    if workflows.version != SCHEMA_VERSION:
        return
    with workflows.tx(write=False) as con:
        rows = con.execute("""SELECT id FROM workflows WHERE id LIKE 'task-%' AND stop_requested=0
            AND (status IN ('blocked','waiting_input') OR
                (status='running' AND EXISTS (SELECT 1 FROM json_each(state_json, '$.nodes') n
                 WHERE json_extract(n.value, '$.state') IN ('blocked','waiting_input','awaiting_acceptance','invalidated'))))
            AND COALESCE(json_extract(state_json, '$.cluster_mirror'),0)=0""").fetchall()
    for row in rows:
        workflow = workflows.get(row["id"])
        for notice, _, _ in _current(tasks, workflow):
            tasks.enqueue_notification(**notice)


def begin(tasks, notice, claim):
    workflows = WorkflowStore(tasks.db_file, readonly=True)
    parent = workflows.member(notice["task_id"])
    # STOP is independent of the DAG lease. Hold both fences until the
    # intent is recorded, then release them before invoking the sender.
    if parent and not parent["state"].get("cluster_mirror"):
        try:
            codex_notify.session_path(config.codex_home(), notice["target_session"])
        except (ValueError, TypeError):
            tasks.update_notification(notice["id"], state="unsupported", claim=claim)
            return None
        with workflows.lease(parent["id"]), workflows.tx() as con:
            row = con.execute("SELECT * FROM workflows WHERE id=?", (parent["id"],)).fetchone()
            for current, run, phase in _current(tasks, workflows._decode(row)):
                if all(notice[k] == v for k, v in current.items()):
                    return tasks.begin_notification_delivery(notice["id"], claim, parent_target=current["target_session"],
                                                             parent_exception=(run, phase))
    tasks.update_notification(notice["id"], state="cancelled", claim=claim, error="PARENT_EXCEPTION_RESOLVED")
