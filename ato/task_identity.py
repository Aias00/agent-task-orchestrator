"""Versioned public identity derived from the original durable orchestration key."""
from ato.spec import require, require_id, valid_id

IDENTITY_VERSION = 1
_PARENT_TAG = {"local": "8", "cluster": "9"}
_VERSION_INDEX = 12


def parent_task_id(row):
    token = require_id(row["id"], "workflow").split("-", 1)[1]
    require(token[_VERSION_INDEX] == "4"
            and row["state"].get("task_identity_version", IDENTITY_VERSION) == IDENTITY_VERSION,
            "STATE_CORRUPT")
    cluster = "bindings" in row["spec"] or row["state"].get("cluster_mirror")
    tag = _PARENT_TAG["cluster" if cluster else "local"]
    return "task-" + token[:_VERSION_INDEX] + tag + token[_VERSION_INDEX + 1:]


def parent_backend(task_id):
    if valid_id(task_id, "task"):
        return next((backend for backend, tag in _PARENT_TAG.items()
                     if task_id[5 + _VERSION_INDEX] == tag), None)
    return None


def journal_id(task_id, backend):
    if valid_id(task_id, "workflow"):
        return task_id
    require_id(task_id, "task")
    if parent_backend(task_id) != backend:
        return None
    token = task_id[5:]
    return "workflow-" + token[:_VERSION_INDEX] + "4" + token[_VERSION_INDEX + 1:]


def task_exists(tasks, task_id):
    if not tasks.db_file.exists():
        return False
    with tasks.tx(write=False) as con:
        return con.execute("SELECT 1 FROM tasks WHERE id=?", (task_id,)).fetchone() is not None
