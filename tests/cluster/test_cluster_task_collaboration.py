"""Isolated authority and pinned-node tests for standalone cluster material."""
import unittest
from unittest.mock import patch

from ato import executor
from ato.adapters.base import WorkerResult
from ato.cluster.service import CLUSTER_MCP_OPERATIONS, CLUSTER_OPERATIONS
from ato.server.http import openapi
from ato.spec import TaskError, new_id
from ato.task_arguments import MCP_OPERATIONS
from fixtures import ClusterFixture


execute_run = executor.execute_run


class ClusterMaterialTests(ClusterFixture, unittest.TestCase):
    def test_material_and_request_are_atomic(self):
        task_id = self.submit()["task_id"]
        args = {"task_id": task_id, "request_id": "atomic", "text": "Only one commit"}
        with patch.object(self.store, "record_request", side_effect=TaskError("CLUSTER_UNAVAILABLE")):
            self.assertEqual(self.call("input_add", args)["error"]["code"], "CLUSTER_UNAVAILABLE")
        self.assertEqual(self.store.material(task_id), [])
        row = self.call("input_add", args)["data"]
        self.assertEqual(row["revision"], 1)
        self.assertEqual(self.store.material(task_id), [row])

    def test_publication_seal_requires_the_same_idle_run_for_recovery(self):
        task_id = self.submit()["task_id"]
        control = self.claim()
        run_id = new_id("run")
        with self.store.tx() as con:
            con.execute("UPDATE ato_cluster.tasks SET input_publish_run=%s WHERE task_id=%s", (run_id, task_id))
        args = {"task_id": task_id, "request_id": "sealed", "text": "Competing input"}
        self.assertEqual(self.call("input_add", args)["error"]["code"], "BUSY")

        def observe(witness):
            with self.store.tx() as con:
                task = self.store.fence(con, task_id, control["owner_id"], control["epoch"])
                self.store.observe(con, task, {"status": "blocked", "reason": "HOST_GIT_FAILED",
                    "execution": {"state": "idle", "verified": True, "run_id": witness}})

        observe(new_id("run"))
        self.assertEqual(self.store.get(task_id)["input_publish_run"], run_id)
        observe(run_id)
        self.assertIsNone(self.store.get(task_id)["input_publish_run"])
        self.assertTrue(self.call("input_add", args)["ok"])

    def test_late_authority_append_is_reconciled_before_resume(self):
        receipt = self.submit(node="node-b")
        task_id = receipt["task_id"]
        initial = {"task_id": task_id, "request_id": "first-material", "text": "First cluster input"}
        late = {"task_id": task_id, "request_id": "late-material", "text": "Late cluster input"}
        stored = self.call("input_add", initial)["data"]
        self.assertEqual(self.call("input_add", initial, origin="mcp")["data"], stored)
        self.assertEqual(self.call("input_add", {**initial, "text": "Different"})["error"]["code"],
                         "IDEMPOTENCY_CONFLICT")
        self.assertEqual(self.call("input_list", {"task_id": task_id}, principal=self.human)["error"]["code"],
                         "NOT_FOUND")
        self.assertEqual(self.nodes["node-b"].local.list_tasks(), [])
        prompts = []

        def worker(req):
            prompts.append(req.prompt)
            if len(prompts) == 1:
                self.assertEqual(self.call("input_add", late)["data"]["revision"], 2)
            return WorkerResult("completed", "Synthetic cluster worker")

        def spawn(store, local_id, run_id, **kwargs):
            execute_run(store, local_id, run_id, worker_runner=worker)

        with patch("ato.executor._spawn_background_run", side_effect=spawn):
            self.assertTrue(self.scheduler.tick())
            status = self.call("status", {"task_id": task_id})["data"]
            self.assertEqual(status["status"], "blocked")
            self.assertEqual(status["explanation"]["reason_code"], "INPUT_PENDING")
            self.assertEqual(status["input"]["pending_count"], 1)
            self.assertIn("First cluster input", prompts[0])
            self.assertNotIn("Late cluster input", prompts[0])
            self.assertTrue(self.call("resume", {"task_id": task_id, "request_id": "resume-with-input"})["ok"])
            self.assertTrue(self.scheduler.tick())
        final = self.call("status", {"task_id": task_id})["data"]
        self.assertEqual(final["status"], "completed")
        self.assertEqual(final["input"]["covered_revision"], 2)
        self.assertIn("Late cluster input", prompts[1])
        self.assertFalse(self.nodes["node-a"].local.list_tasks())

    def test_discovery_and_offline_queued_material(self):
        for operation in ("input_add", "input_list", "receipts", "receipt_ack"):
            self.assertEqual(CLUSTER_MCP_OPERATIONS[operation], MCP_OPERATIONS[operation])
        self.assertIn("/api/v1/tasks/{task_id}/inputs", openapi(CLUSTER_OPERATIONS)["paths"])
        task_id = self.submit()["task_id"]
        self.transport.fail_before = "reconcile"
        self.scheduler.tick()
        self.assertTrue(self.call("input_add", {"task_id": task_id, "request_id": "offline",
                                                "text": "Available at next run"})["ok"])
        status = self.call("status", {"task_id": task_id})["data"]
        self.assertEqual(status["explanation"]["phase"], "node_offline")
        self.assertEqual(status["input"]["pending_count"], 1)
        self.assertIsNone(status["input"]["runtime_acknowledged"])
