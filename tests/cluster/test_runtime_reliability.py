"""Runtime admission and steering checks for the isolated cluster launcher."""
import os
import unittest
from unittest.mock import patch

from ato import process, runtime_live, task_material
from ato.cluster.scheduler import Scheduler
from ato.spec import TaskError
from cluster.fixtures import ClusterFixture, FACTS


class ClusterRuntimeReliabilityTests(ClusterFixture, unittest.TestCase):
    def test_drain_preserves_pending_work_and_stop_across_scheduler_restart(self):
        accepted = self.submit("admitted-before-drain")
        self.store.set_drain("operator", {"mode": "drain", "request_id": "fixture-drain"})
        new = self.call("submit", {"repo": "repo", "node": "node-a", "spec": self.spec(),
                                   "request_id": "during-drain"})
        self.assertEqual(new["error"]["code"], "RUNTIME_DRAINING")
        restarted = Scheduler(self.cfg, store=self.store, client=self.transport)
        restarted.tick()
        self.assertFalse(self.launches)
        self.assertEqual(self.store.pending(accepted["task_id"])["kind"], "submit")
        self.assertFalse(self.store.runtime_report()["quiescent"])
        self.assertEqual(self.call("runtime_status", {})["error"]["code"], "FORBIDDEN")
        stopped = self.call("stop", {"task_id": accepted["task_id"], "request_id": "during-drain-stop"})
        self.assertTrue(stopped["ok"])
        restarted.tick()
        view = self.call("status", {"task_id": accepted["task_id"]})["data"]
        self.assertEqual(view["status"], "stopped")
        self.assertFalse(self.launches)
        self.assertTrue(self.store.runtime_report()["maintenance"]["draining"])

    def test_live_input_is_authority_stored_and_only_matching_node_may_grant(self):
        facts = {**FACTS, "codex_app_server": {"declared": True, "installed": True}}
        with patch("ato.cluster.node.capabilities", return_value=facts):
            for name, node in self.nodes.items():
                node._capabilities = None
                with patch.dict(os.environ, self.node_env[name]):
                    node.heartbeat()
            spec = self.spec()
            spec["worker_contract"]["agent"] = {"kind": "codex", "transport": "app_server"}
            submitted = self.submit("native-worker", spec=spec)
            local_id, authority_id = submitted["local_task_id"], submitted["task_id"]
            pid, birth = os.getpid(), process.identity(os.getpid())

            def mark(store, task_id, run_id, **_):
                self.assertTrue(store.claim_run_execution(task_id, run_id, pid, birth))

            control = self.claim()
            with patch("ato.executor._spawn_background_run", side_effect=mark):
                self.apply(submitted, control)
            node = self.nodes["node-a"]
            local = node.local.get_task(local_id)
            run_id = local["active_run_id"]
            snapshot, _ = task_material.freeze(node.local, local_id, run_id)
            material = {"task_id": authority_id, "request_id": "live-material", "text": "fixture input"}
            appended = self.call("input_add", material)["data"]
            self.assertEqual(appended, self.call("input_add", material, origin="mcp")["data"])
            self.assertEqual(task_material.read_local(node.local, {"task_id": local_id})["stored_revision"], 0)
            with self.assertRaises(TaskError):
                self.transport.call("node-b", "reconcile", control)
            self.transport.call("node-a", "reconcile", control)
            adapter = runtime_live.Delivery(node.local, local, run_id, 1, snapshot, bound=True)
            queued = adapter.next()
            self.assertEqual(queued["input_id"], appended["input_id"])
            self.assertEqual(queued["authority"]["epoch"], control["epoch"])
            self.assertEqual(queued["authority"]["node_id"], "node-a")
            self.assertEqual(queued["authority"]["run_id"], run_id)
            for section in ("usage", "incidents"):
                args = {"task_id": authority_id, "section": section}
                self.assertTrue(self.call("evidence", args)["ok"])
                self.assertEqual(self.call("evidence", args, principal=self.cfg.principals["reader"])["error"]["code"],
                                 "NOT_FOUND")
