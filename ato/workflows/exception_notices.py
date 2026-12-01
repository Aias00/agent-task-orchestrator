"""Route actionable local DAG exceptions through the existing Codex outbox."""
import re

from ato import codex_notify
from ato.spec import TaskError
from ato.workflows.store import WorkflowStore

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
        if phase not in {"blocked", "waiting_input", "awaiting_acceptance", "integration_conflict", "invalidated"}:
            continue
        member = node["task_id"]
        run = node.get("run_id")
        # A merge conflict can precede creation of the dependent member. Its
        # input product supplies an existing child FK in the same local graph.
        candidates = [member]
        if not run:
            candidates.extend(dep["task_id"] for dep in (node.get("manifest") or {}).get("dependencies", [])
                              if dep.get("task_id"))
        for anchor in candidates:
            try:
                task = tasks.get_task(anchor)
            except TaskError as err:
                if err.code != "NOT_FOUND":
                    raise
                continue
            if (task["origin_kind"] == "child_task" and task["repo_key"] == workflow["spec"]["repo_key"]
                    and task["repo_root"] == workflow["spec"]["repo_root"]):
                break
        else:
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
        yield dict(kind=kind, task_id=anchor, target_session=target, dedupe_key=key, body=body)


def sample(tasks):
    workflows = WorkflowStore(tasks.db_file, readonly=True)
    if workflows.version != 3:
        return
    with workflows.tx(write=False) as con:
        rows = con.execute("""SELECT id FROM workflows WHERE id LIKE 'task-%' AND stop_requested=0
            AND (status IN ('blocked','waiting_input') OR
                (status='running' AND json_extract(state_json, '$.reason')='BRANCHES_BLOCKED'))
            AND COALESCE(json_extract(state_json, '$.cluster_mirror'),0)=0""").fetchall()
    for row in rows:
        workflow = workflows.get(row["id"])
        for notice in _current(tasks, workflow):
            if not any(old["dedupe_key"] == notice["dedupe_key"] for old in tasks.list_notifications(notice["task_id"])):
                tasks.enqueue_notification(**notice)


def begin(tasks, notice, claim):
    workflows = WorkflowStore(tasks.db_file, readonly=True)
    # Hold the parent DB write fence across the outbox begin. A concurrent
    # STOP, resume, or generation replacement cannot slip between these steps.
    with workflows.tx() as con:
        row = con.execute("""SELECT w.* FROM workflows w JOIN workflow_tasks m ON m.workflow_id=w.id
                             WHERE m.task_id=?""", (notice["task_id"],)).fetchone()
        if row:
            for current in _current(tasks, workflows._decode(row)):
                if all(notice[k] == v for k, v in current.items()):
                    return tasks.begin_notification_delivery(notice["id"], claim, parent_target=current["target_session"])
        tasks.update_notification(notice["id"], state="cancelled", claim=claim, error="PARENT_EXCEPTION_RESOLVED")
