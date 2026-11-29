"""Actual PostgreSQL transactions with synthetic node/runner effects. Not a multi-host certification."""
from concurrent.futures import ThreadPoolExecutor
import copy
import os
import threading
import unittest
from unittest.mock import patch

from fixtures import ClusterFixture
from ato.cluster.node import NodeService
from ato.cluster.scheduler import Scheduler
from ato.cluster.service import ClusterService
from ato.cluster.store import ClusterStore
from ato.spec import TaskError, legacy_frozen_input, new_id


class ControlTests(ClusterFixture, unittest.TestCase):
    def test_undispatched_legacy_frozen_spec_launches_with_its_original_digest(self):
        raw = self.spec()
        del raw["worker_contract"]["timeout_seconds"]
        frozen = self.transport.call("node-a", "validate", {"repo": "repo", "spec": legacy_frozen_input(raw)})
        del frozen["preview"]["execution_policy"]
        del frozen["preview"]["execution_deadline"]
        frozen["preview"]["timeout_source"] = "default"
        receipt = self.store.admit(self.bot.name, "submit", "pre-upgrade", {
            "repo": "repo", "node": "node-a", "spec": raw,
        }, frozen=frozen)
        self.assertTrue(self.scheduler.tick())
        result = self.call("status", {"task_id": receipt["task_id"]})["data"]
        self.assertIsNone(result["snapshot"]["execution"]["execution_deadline"])
        local = self.nodes["node-a"].local.get_task(receipt["local_task_id"])
        self.assertEqual(local["spec"], frozen["document"])
        self.assertEqual(local["spec_sha256"], frozen["spec_sha256"])
        self.assertEqual(result["snapshot"]["execution"]["legacy_timeout_seconds"], 600)

    def test_two_controllers_compete_and_expired_owner_is_fenced_at_node(self):
        receipt = self.submit()
        barrier = threading.Barrier(2)
        def claim(owner):
            barrier.wait()
            return self.store.claim(owner, 60)
        with ThreadPoolExecutor(max_workers=2) as pool:
            claims = list(pool.map(claim, ["one", "two"]))
        winner = next(c for c in claims if c)
        self.assertEqual(sum(c is not None for c in claims), 1)
        with self.store.tx() as con:
            con.execute("UPDATE ato_cluster.tasks SET lease_until=clock_timestamp()-interval '1 second' WHERE task_id=%s",
                        (receipt["task_id"],))
        new = self.claim("new-owner")
        self.assertEqual(new["epoch"], winner["epoch"] + 1)
        with self.assertRaises(TaskError) as exc:
            self.apply(receipt, {"task_id": receipt["task_id"], "owner_id": winner["owner_id"], "epoch": winner["epoch"]})
        self.assertEqual(exc.exception.code, "LEASE_LOST")
        self.assertEqual(self.launches, [])
        self.apply(receipt, new)
        self.assertEqual(len(self.launches), 1)

    def test_unknown_first_epoch_is_not_authority(self):
        receipt = self.submit()
        with self.assertRaises(TaskError):
            self.apply(receipt, {"task_id": receipt["task_id"], "owner_id": "forged", "epoch": 999999})
        self.assertFalse(self.launches)

    def test_shared_request_id_replays_across_entrypoints_without_remote_connection(self):
        receipt = self.submit()
        other = ClusterService(self.cfg, client=self.transport)
        args = {"node": "node-a", "repo": "repo", "spec": self.spec(), "request_id": "submit-1"}
        self.transport.fail_before = "validate"
        self.assertEqual(self.call("submit", args, origin="mcp", service=other)["data"], receipt)
        args["spec"]["worker_contract"]["objective"] = "different objective"
        self.assertEqual(self.call("submit", args, service=other)["error"]["code"], "IDEMPOTENCY_CONFLICT")
        self.assertEqual(len(self.store.tasks()), 1)

    def test_concurrent_admission_deduplicates_and_reserves_capacity_transactionally(self):
        arguments = {"node": "node-a", "repo": "repo", "spec": self.spec()}
        frozen = self.transport.call("node-a", "validate", {"repo": "repo", "spec": self.spec()})
        barrier = threading.Barrier(2)
        def admit(_):
            barrier.wait()
            return self.store.admit("bot", "submit", "one-key", arguments, frozen=frozen)
        with ThreadPoolExecutor(max_workers=2) as pool:
            receipts = list(pool.map(admit, range(2)))
        self.assertEqual(receipts[0], receipts[1])
        self.submit("second")
        denied = self.call("submit", {**arguments, "request_id": "third"})
        self.assertEqual(denied["error"]["code"], "NODE_CAPACITY")
        self.assertEqual(self.store.nodes()[0]["reserved"], 2)

    def test_controller_dies_before_send_new_owner_uses_same_command(self):
        receipt = self.submit()
        old = self.claim("old")
        self.store.release(receipt["task_id"], "old", old["epoch"])
        self.scheduler.tick()
        task = self.store.get(receipt["task_id"])
        self.assertEqual(task["local_task_id"], self.launches[0][0])
        self.assertEqual(len(self.store.command_history(task["task_id"])), 1)
        self.assertFalse(task["reserved"])

    def test_lost_reply_does_not_undo_node_confirmation_or_launch_again(self):
        receipt = self.submit()
        self.transport.fail_after = "apply"
        self.scheduler.tick()
        self.assertEqual(len(self.launches), 1)
        task = self.store.get(receipt["task_id"])
        self.assertEqual(task["status"], "blocked")
        self.assertEqual(self.store.command_history(task["task_id"])[0]["state"], "acknowledged")
        self.transport.fail_after = None
        self.scheduler.tick()
        self.assertEqual(len(self.launches), 1)

    def test_database_commit_loss_after_effect_is_recovered_from_persistent_node_receipt(self):
        receipt = self.submit()
        control = self.claim()
        node = self.nodes["node-a"]
        with patch.object(node.authority, "observe", side_effect=TaskError("CLUSTER_UNAVAILABLE")):
            with self.assertRaises(TaskError):
                self.apply(receipt, control)
        self.assertEqual(len(self.launches), 1)
        self.assertEqual(self.store.command_history(receipt["task_id"])[0]["state"], "pending")
        # Simulated node process restart, using the same persistent ATO_HOME journal/store.
        self.nodes["node-a"] = NodeService(node.config, local_store=node.local)
        self.apply(receipt, control)
        self.assertEqual(len(self.launches), 1)
        self.assertEqual(self.store.command_history(receipt["task_id"])[0]["state"], "acknowledged")

    def test_launch_window_unknown_never_replays_until_explicit_stop(self):
        receipt = self.submit()
        control = self.claim()
        with patch("ato.executor._spawn_background_run", side_effect=RuntimeError("synthetic launch-window crash")):
            with self.assertRaises(TaskError):
                self.apply(receipt, control)
        node = self.nodes["node-a"]
        self.nodes["node-a"] = NodeService(node.config, local_store=node.local)
        with self.assertRaises(TaskError) as exc:
            self.apply(receipt, control)
        self.assertEqual(exc.exception.code, "REQUEST_UNRESOLVED")
        self.assertEqual(self.launches, [])
        self.assertTrue(self.store.get(receipt["task_id"])["reserved"])
        stopped = self.call("stop", {"task_id": receipt["task_id"], "request_id": "stop-unknown"})["data"]
        self.apply(stopped, control)
        self.assertEqual(self.store.get(receipt["task_id"])["status"], "stopped")
        resumed = self.call("resume", {"task_id": receipt["task_id"], "request_id": "resume-after-stop"})
        self.assertTrue(resumed["ok"], resumed)
        self.apply(resumed["data"], control)
        self.assertEqual(len(self.launches), 1)
        self.assertEqual(len(node.local.list_runs(receipt["local_task_id"])), 2)

    def test_stop_before_submit_and_resume_cancels_late_deliveries(self):
        receipt = self.submit()
        control = self.claim()
        stop = self.call("stop", {"task_id": receipt["task_id"], "request_id": "stop-before-send"})["data"]
        self.apply(stop, control)
        self.assertEqual(self.apply(receipt, control)["state"], "superseded")
        self.assertFalse(self.launches)
        # A second task has a real local task to resume.
        self.store.release(receipt["task_id"], control["owner_id"], control["epoch"])
        second = self.submit("second")
        ctl = self.claim()
        self.apply(second, ctl)
        resumed = self.call("resume", {"task_id": second["task_id"], "request_id": "resume"})["data"]
        stop = self.call("stop", {"task_id": second["task_id"], "request_id": "stop-resume"})["data"]
        self.apply(stop, ctl)
        self.assertEqual(self.apply(resumed, ctl)["state"], "superseded")
        self.assertEqual(len(self.launches), 1)

    def test_network_partition_does_not_release_capacity_or_reassign(self):
        receipt = self.submit()
        self.transport.fail_before = "apply"
        self.scheduler.tick()
        task = self.store.get(receipt["task_id"])
        self.assertEqual(task["status"], "dispatch_unknown")
        self.assertTrue(task["reserved"])
        self.assertEqual(task["node_id"], "node-a")
        denied = self.call("resume", {"task_id": task["task_id"], "request_id": "not-a-retry"})
        self.assertFalse(denied["ok"])
        self.transport.fail_before = None
        self.scheduler.tick()
        self.assertEqual(len(self.launches), 1)
        self.assertEqual(self.launches[0][0], task["local_task_id"])

    def test_database_unavailable_does_not_accept_new_dispatch(self):
        receipt = self.submit()
        control = self.claim()
        with patch.object(self.nodes["node-a"].authority, "tx", side_effect=TaskError("CLUSTER_UNAVAILABLE")):
            with self.assertRaises(TaskError):
                self.apply(receipt, control)
        self.assertFalse(self.launches)
        with patch.object(self.store, "request", side_effect=TaskError("CLUSTER_UNAVAILABLE")):
            denied = self.call("submit", {"node": "node-a", "repo": "repo", "spec": self.spec(), "request_id": "outage"})
        self.assertEqual(denied["error"]["code"], "CLUSTER_UNAVAILABLE")
        self.assertEqual(len(self.store.tasks()), 1)

    def test_wrong_node_repository_missing_baseline_and_duplicate_identity_fail_closed(self):
        receipt = self.submit()
        denied = self.call("status", {"task_id": receipt["task_id"]}, principal=self.cfg.principals["reader"])
        self.assertEqual(denied["error"]["code"], "NOT_FOUND")
        spec = self.spec()
        spec["base_ref"] = "f" * 40
        denied = self.call("validate", {"node": "node-a", "repo": "repo", "spec": spec})
        self.assertEqual(denied["error"]["code"], "BASE_COMMIT_UNAVAILABLE")
        ctl = self.claim()
        with self.assertRaises(TaskError):
            self.transport.call("node-b", "apply", {**ctl, "command_id": receipt["command_id"]})
        from ato.cluster.journal import NodeJournal
        duplicate = NodeService(self.nodes["node-a"].config, local_store=self.nodes["node-a"].local,
                                journal=NodeJournal(self.root / "another-home"))
        with self.assertRaises(TaskError) as exc:
            duplicate.heartbeat()
        self.assertEqual(exc.exception.code, "BINDING_CHANGED")
        self.assertFalse(self.launches)

    def test_whole_task_uses_selected_node_path_and_original_runner_contract(self):
        spec = self.spec()
        spec["reviewer"] = {"members": [{"id": "one", "agent": {"kind": "codex"}, "timeout_seconds": 40},
                                         {"id": "two", "agent": {"kind": "claude"}, "timeout_seconds": 50}]}
        receipt = self.submit(node="node-b", spec=spec)
        self.scheduler.tick()
        local = self.nodes["node-b"].local.get_task(receipt["local_task_id"])
        self.assertEqual(local["repo_root"], str(self.repo_b))
        self.assertEqual(local["base_commit"], self.base)
        self.assertEqual(local["spec"]["worker_contract"]["sandbox"], "workspace-write")
        self.assertEqual([m["timeout_seconds"] for m in local["reviewer"]["members"]], [40, 50])
        self.assertEqual(self.nodes["node-a"].local.list_tasks(), [])
        with patch("ato.cluster.node.joint_review.reviews", return_value={"items": [{"member_id": "two"}], "next_cursor": 20}) as review:
            result = self.call("reviews", {"task_id": receipt["task_id"], "member_id": "two", "limit": 2})
        self.assertTrue(result["ok"], result)
        self.assertEqual(result["data"]["next_cursor"], 20)
        self.assertEqual(review.call_args.args[1], receipt["local_task_id"])
        self.assertEqual(review.call_args.kwargs, {"member_id": "two", "limit": 2})

    def test_explicit_policy_rotation_requires_drain_and_expected_digest(self):
        import json
        from ato.cluster.config import ClusterConfig
        receipt = self.submit()
        raw = copy.deepcopy(self.raw)
        raw["nodes"]["node-a"]["capacity"] = 3
        path = self.root / "changed-policy.json"
        path.write_text(json.dumps(raw))
        changed = ClusterConfig.load(path)
        with self.assertRaises(TaskError) as exc:
            self.store.configure(changed, self.cfg.policy_sha256)
        self.assertEqual(exc.exception.code, "BUSY")
        self.scheduler.tick()
        with self.assertRaises(TaskError):
            self.store.configure(changed, "0" * 64)
        result = self.store.configure(changed, self.cfg.policy_sha256)
        self.assertEqual(result["policy_sha256"], changed.policy_sha256)
        with self.assertRaises(TaskError) as exc:
            self.store.ready()  # An entrypoint still using the old policy is fenced.
        self.assertEqual(exc.exception.code, "BINDING_CHANGED")
        current = ClusterStore(changed.dsn, changed.cluster_id, policy_sha256=changed.policy_sha256)
        self.assertEqual(current.get(receipt["task_id"])["local_task_id"], receipt["local_task_id"])

    def test_renewal_uses_database_time_and_expired_lease_cannot_be_revived(self):
        receipt = self.submit()
        ctl = self.claim()
        self.store.renew(receipt["task_id"], ctl["owner_id"], ctl["epoch"], 60)
        with self.store.tx() as con:
            con.execute("UPDATE ato_cluster.tasks SET lease_until=clock_timestamp()-interval '1 second' WHERE task_id=%s",
                        (receipt["task_id"],))
        with self.assertRaises(TaskError) as exc:
            self.store.renew(receipt["task_id"], ctl["owner_id"], ctl["epoch"], 60)
        self.assertEqual(exc.exception.code, "LEASE_LOST")

    def test_lost_authority_during_worktree_preparation_does_not_spawn(self):
        receipt = self.submit()
        ctl = self.claim()
        node = self.nodes["node-a"]
        actual = node.authority.fence
        calls = []
        def lose_at_popen(*args, **kwargs):
            calls.append(True)
            if len(calls) > 1:
                raise TaskError("CLUSTER_UNAVAILABLE")
            return actual(*args, **kwargs)
        with patch.object(node.authority, "fence", side_effect=lose_at_popen):
            with self.assertRaises(TaskError):
                self.apply(receipt, ctl)
        self.assertFalse(self.launches)
        self.assertEqual(len(calls), 2)
        self.assertTrue(self.store.get(receipt["task_id"])["reserved"])

    def test_resume_after_stop_before_first_dispatch_preserves_task_and_frozen_spec(self):
        receipt = self.submit()
        ctl = self.claim()
        stop = self.call("stop", {"task_id": receipt["task_id"], "request_id": "stop-unstarted"})["data"]
        self.apply(stop, ctl)
        self.assertFalse(self.launches)
        resume = self.call("resume", {"task_id": receipt["task_id"], "request_id": "resume-unstarted", "timeout_seconds": 120})
        self.assertTrue(resume["ok"], resume)
        self.apply(resume["data"], ctl)
        self.assertEqual(self.apply(receipt, ctl)["state"], "superseded")
        self.assertEqual(len(self.launches), 1)
        local = self.nodes["node-a"].local.get_task(receipt["local_task_id"])
        runs = self.nodes["node-a"].local.list_runs(local["id"])
        self.assertEqual(local["spec_sha256"], receipt["spec_sha256"])
        self.assertEqual(local["spec"]["worker_contract"]["timeout_seconds"], 60)
        self.assertEqual((runs[0]["kind"], runs[0]["timeout_seconds"], runs[0]["timeout_source"]), ("resume", 120, "resume_override"))

    def test_orphan_branch_is_retained_when_resuming_an_unprepared_task(self):
        from ato.worktree import git_run, git_text
        receipt = self.submit()
        ctl = self.claim()
        stop = self.call("stop", {"task_id": receipt["task_id"], "request_id": "stop-orphan"})["data"]
        self.apply(stop, ctl)
        branch = "ato/" + receipt["local_task_id"]
        git_run(self.repo_a, "branch", branch, self.base)
        resume = self.call("resume", {"task_id": receipt["task_id"], "request_id": "resume-orphan"})["data"]
        response = self.apply(resume, ctl)
        self.assertEqual(response["result"]["error"]["code"], "BINDING_CHANGED")
        self.assertEqual(git_text(self.repo_a, "rev-parse", "refs/heads/" + branch), self.base)
        self.assertFalse(self.launches)
