"""One-shot wrapper for local workflow runs, including the worker-free final verifier."""
from __future__ import annotations

import fcntl
import os
from pathlib import Path
import sys

from ato import config, executor, process
from ato.adapters.base import WorkerResult
from ato.store import Store
from ato.workflows.spec import FINAL
from ato.workflows.store import WorkflowStore


def run(tasks, workflow_id, name, run_id, *, worker_runner=None, reviewer_runner=None):
    journal = WorkflowStore(tasks.db_file)
    workflow = journal.get(workflow_id)
    node = workflow["state"]["nodes"][name]
    task_id = node["task_id"]
    directory = config.ensure_private_dir(config.runtime_dir() / task_id / run_id)
    with (directory / "workflow-run.lock").open("a+") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            return
        task = tasks.get_task(task_id)
        run_row = tasks.get_run(run_id)
        if (journal.is_stop_requested(workflow_id) or task["stop_requested"]
                or task["active_run_id"] != run_id or run_row["phase"] != "launching"
                or node["state"] not in {"preparing", "launching", "running", "resuming"}):
            return
        try:
            fd = os.open(directory / "workflow-started", os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        except FileExistsError:
            return  # A prior start, including an uncertain/crashed start, is never replayed.
        with os.fdopen(fd, "w") as marker:
            marker.write(str(os.getpid()) + "\n")
            marker.flush()
            os.fsync(marker.fileno())
        if not tasks.mark_run_running(task_id, run_id, os.getpid(), process.identity(os.getpid())):
            return
        if name == FINAL:
            worker_runner = lambda request: WorkerResult("completed", "Verify the frozen integrated product without a worker provider.")
        executor.execute_run(tasks, task_id, run_id, worker_runner=worker_runner, reviewer_runner=reviewer_runner,
                             verification_only=name == FINAL,
                             lineage={"parent_id": workflow_id, "generation": node["generation"],
                                      "control_epoch": workflow["control_epoch"]},
                             check_timeout_seconds=task["spec"]["worker_contract"]["timeout_seconds"],
                             external_stop_check=lambda: journal.is_stop_requested(workflow_id))


if __name__ == "__main__":
    run(Store(Path(sys.argv[1])), sys.argv[2], sys.argv[3], sys.argv[4])
