"""Bounded PostgreSQL fixture for standalone host Git node authority."""
import sys
import unittest
from unittest.mock import patch

from ato import executor, host_git, worktree
from ato.adapters.base import WorkerResult
from ato.spec import TaskError
from fixtures import ClusterFixture

execute_run = executor.execute_run


class NodeHostGitTests(ClusterFixture, unittest.TestCase):
    def test_file_only_handoff_runs_frozen_checks_on_the_bound_node(self):
        spec = self.spec()
        spec["worker_contract"]["acceptance"].append({
            "id": "node-worktree", "kind": "command", "description": "Inspect node B's delivered file.",
            "checks": [[sys.executable, "-c", "import os; from pathlib import Path; "
                        "assert 'node-b' in Path.cwd().parts; "
                        "assert Path('artifact.bin').read_bytes() == b'node-b'; "
                        "assert 'ATO_CLUSTER_DSN' not in os.environ"]],
        })
        preview = self.call("validate", {"node": "node-b", "repo": "repo", "spec": spec})["data"]
        self.assertEqual(preview["execution_node_id"], "node-b")
        self.assertEqual(preview["host_validation"]["command_criteria"], ["node-worktree"])
        self.assertFalse(preview["host_validation"]["git_finalization"])
        receipt = self.submit(spec=spec, node="node-b")
        control = self.claim()

        def worker(req):
            (req.worktree / "artifact.bin").write_bytes(b"node-b")
            return WorkerResult("completed", "Delivered. Socket binding is confined by the worker environment.")

        def spawn(store, task_id, run_id, **kwargs):
            execute_run(store, task_id, run_id, worker_runner=worker)

        with patch("ato.executor._spawn_background_run", side_effect=spawn):
            result = self.apply(receipt, control)
        self.assertEqual(result["state"], "acknowledged")
        local_id = self.store.get(receipt["task_id"])["local_task_id"]
        local = self.nodes["node-b"].local
        status = executor.task_status_view(local, local_id)
        self.assertEqual(status["status"], "completed")
        self.assertEqual([check["state"] for check in status["checks"]], ["passed"])
        self.assertNotIn("host_finalization", status)
        with self.assertRaises(TaskError) as caught:
            executor.recheck(local, local_id)
        self.assertEqual(caught.exception.code, "CLUSTER_TASK_CONFIG_REQUIRED")
        with self.assertRaises(TaskError) as missing:
            self.nodes["node-a"].local.get_task(local_id)
        self.assertEqual(missing.exception.code, "NOT_FOUND")

    def prepare(self):
        spec = self.spec()
        spec["worker_contract"]["commit_on_completion"] = True
        receipt = self.submit(spec=spec, node="node-b")
        control = self.claim()

        def spawn(store, task_id, run_id, **kwargs):
            self.launches.append((task_id, run_id))
            def worker(req):
                (req.worktree / "artifact.bin").write_bytes(b"\x00node product")
                return WorkerResult(status="completed", summary="Fixture delivered")
            execute_run(store, task_id, run_id, worker_runner=worker)

        with patch("ato.executor._spawn_background_run", side_effect=spawn):
            result = self.apply(receipt, control)
        self.assertEqual(result["state"], "acknowledged", result)
        logical = self.store.get(receipt["task_id"])
        local = self.nodes["node-b"].local.get_task(logical["local_task_id"])
        self.assertEqual(local["reason"], host_git.PENDING)
        self.assertTrue(logical["reserved"])
        self.assertEqual(worktree.git_text(self.repo_b, "rev-parse", local["branch"]), self.base)
        return receipt, control, local

    def test_only_bound_execution_node_under_live_lease_publishes_and_exports(self):
        receipt, control, local = self.prepare()
        with self.assertRaises(TaskError) as other:
            self.transport.call("node-a", "reconcile", control)
        self.assertEqual(other.exception.code, "LEASE_LOST")
        stale = {**control, "owner_id": "stale-controller"}
        with self.assertRaises(TaskError) as wrong:
            self.transport.call("node-b", "reconcile", stale)
        self.assertEqual(wrong.exception.code, "LEASE_LOST")
        with self.assertRaises(TaskError) as local_entry:
            executor.resume(self.nodes["node-b"].local, local["id"])
        self.assertEqual(local_entry.exception.code, "CLUSTER_TASK_CONFIG_REQUIRED")

        snapshot = self.transport.call("node-b", "reconcile", control)
        commit = snapshot["host_finalization"]["commit"]
        self.assertEqual(snapshot["status"], "completed")
        self.assertEqual(worktree.git_text(self.repo_b, "rev-parse", local["branch"]), commit)
        self.assertEqual(worktree.git_text(self.repo_b, "rev-parse", "HEAD"), self.base)
        self.assertEqual(worktree.git_run(self.repo_a, "show-ref", "--verify", "--quiet",
                                         "refs/heads/" + local["branch"], allowed=(0, 1))[1], 1)
        self.assertEqual(len(self.launches), 1)
        public = self.call("status", {"task_id": receipt["task_id"]})
        self.assertEqual(public["data"]["snapshot"]["host_finalization"]["commit"], commit)
        artifact = self.call("artifact", {"task_id": receipt["task_id"]})
        self.assertTrue(artifact["ok"], artifact)
        manifest = artifact["data"]["manifest"]
        self.assertEqual(manifest["source_commit"], commit)
        self.assertEqual(manifest["target_tree"], snapshot["host_finalization"]["tree"])
        self.assertTrue(manifest["recorded_product_matches"])
        self.assertEqual(manifest["acceptance"]["disposition"], "not_recorded")

    def test_shared_stop_preempts_unpublished_node_product(self):
        receipt, control, local = self.prepare()
        stop = self.call("stop", {"task_id": receipt["task_id"], "request_id": "cancel-before-git"})
        self.assertTrue(stop["ok"], stop)
        self.transport.call("node-b", "reconcile", control)
        self.assertEqual(worktree.git_text(self.repo_b, "rev-parse", local["branch"]), self.base)
        result = self.apply(stop["data"], control)
        self.assertEqual(result["state"], "acknowledged")
        self.assertEqual(self.nodes["node-b"].local.get_task(local["id"])["status"], "stopped")
        self.assertEqual(len(self.launches), 1)
