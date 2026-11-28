"""Field-only projections. Callers select and authorize rows before projecting them."""


def task_summary(task: dict, *, repo: str) -> dict:
    return {"task_id": task["id"], "repo": repo,
            "status": "blocked" if task["legacy_advisory_completion"] else task["status"],
            "reason": task["reason"], "updated_at": task["updated_at"]}


def diff_metadata(task: dict) -> dict:
    return {"task_id": task["id"], "base": task["base_commit"], "branch": task["branch"],
            "worktree_state": task["worktree_state"]}


def inbox_row(row: dict, *, task_id: str) -> dict:
    return {"request_id": row["id"], "task_id": task_id,
            **{key: row[key] for key in ("kind", "question", "reason", "continuation", "created_at")}}
