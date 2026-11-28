"""Multi-controller reconciliation loop; no OS execution on control-plane hosts."""
from __future__ import annotations

import threading

from ato.cluster.store import ClusterStore
from ato.cluster.transport import NodeClient
from ato.spec import TaskError, new_id


class Scheduler:
    def __init__(self, config, *, store=None, client=None, owner_id=None):
        self.config = config
        self.store = store or ClusterStore(config.dsn, config.cluster_id, policy_sha256=config.policy_sha256)
        self.client = client or NodeClient(config)
        self.owner_id = owner_id or new_id("controller")
        from ato.cluster.workflow_scheduler import WorkflowScheduler
        self.workflows = WorkflowScheduler(self.store,self.client,self.owner_id,self.config.lease_seconds)

    def tick(self):
        task = self.store.claim(self.owner_id, self.config.lease_seconds)
        if task is None:
            return False
        task_id, epoch = task["task_id"], task["epoch"]
        control = {"task_id": task_id, "owner_id": self.owner_id, "epoch": epoch}
        command = None
        try:
            # Adopt the exact existing remote task/run before considering any persistent intent.
            self.client.call(task["node_id"], "reconcile", control)
            self.store.renew(task_id, self.owner_id, epoch, self.config.lease_seconds)
            command = self.store.pending(task_id)
            if command:
                self.client.call(task["node_id"], "apply", {**control, "command_id": command["command_id"]})
        except TaskError as exc:
            if command is None:
                command = self.store.pending(task_id)
            if command:
                self.store.unknown(task_id, command["command_id"], self.owner_id, epoch)
            else:
                # A lost response after node settlement is harmless; preserve that confirmed result.
                current = self.store.get(task_id)
                if current["reserved"]:
                    self.store.unreachable(task_id, self.owner_id, epoch, exc.code)
        finally:
            self.store.release(task_id, self.owner_id, epoch)
        return True

    def run(self, stopped=None):
        stopped = stopped or threading.Event()
        self.store.ready()
        while not stopped.is_set():
            busy = False
            for tick in (self.workflows.tick, self.tick):
                try:
                    busy = tick() or busy
                except TaskError:
                    pass  # One unavailable workflow cannot starve legacy tasks; DB loss closes both.
            stopped.wait(0.5 if busy else 2)
