"""Multi-controller reconciliation loop; no OS execution on control-plane hosts."""
from __future__ import annotations

import signal
import threading
import time

from ato.runtime_control import identity
from ato.cluster import SCHEMA_VERSION

from ato.cluster.store import ClusterStore
from ato.cluster.transport import NodeClient
from ato.spec import EXECUTION_POLICY, TaskError, new_id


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
            observed = self.client.call(task["node_id"], "reconcile", control)
            self.store.renew(task_id, self.owner_id, epoch, self.config.lease_seconds)
            command = self.store.pending(task_id)
            if command:
                if command["kind"] in {"submit", "resume"} and (
                        observed.get("execution_policy") != EXECUTION_POLICY["execution_policy"]):
                    self.store.unreachable(task_id, self.owner_id, epoch, "RUNTIME_HANDOVER_INCOMPATIBLE")
                    return True
                self.client.call(task["node_id"], "apply", {**control, "command_id": command["command_id"]})
        except TaskError as exc:
            if exc.code == "RUNTIME_DRAINING":
                return False
            if command and exc.code in {"FORBIDDEN", "STALE_REQUEST", "STOPPED"}:
                self.store.reject(task_id, command["command_id"], self.owner_id, epoch, exc.code)
            elif command:
                self.store.unknown(task_id, command["command_id"], self.owner_id, epoch, exc.code)
            elif self.store.get(task_id)["reserved"]:
                self.store.unreachable(task_id, self.owner_id, epoch, exc.code)
        finally:
            self.store.release(task_id, self.owner_id, epoch)
        return True

    def run(self, stopped=None):
        stopped = stopped or threading.Event()
        handlers = {}
        if threading.current_thread() is threading.main_thread():
            for sig in (signal.SIGTERM, signal.SIGINT):
                handlers[sig] = signal.signal(sig, lambda *_: stopped.set())
        try:
            self.store.ready()
            runtime = identity("scheduler", SCHEMA_VERSION)
            report_after = 0.0
            while not stopped.is_set():
                if time.monotonic() >= report_after:
                    try:
                        self.store.record_runtime(self.owner_id, runtime)
                    except TaskError:
                        pass
                    report_after = time.monotonic() + 15
                busy = False
                for tick in (self.workflows.tick, self.tick):
                    if stopped.is_set():
                        break
                    try:
                        busy = tick() or busy
                    except TaskError:
                        pass  # One unavailable workflow cannot starve standalone tasks.
                stopped.wait(0.5 if busy else 2)
        finally:
            for sig, handler in handlers.items():
                signal.signal(sig, handler)
