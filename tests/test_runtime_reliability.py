"""Isolated source fixtures for execution policy, drain, handoff and native input."""
import json
import os
from pathlib import Path
import sys
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import Mock, patch

from ato import executor, process, runtime_control, runtime_failure, runtime_live, runtime_recovery, runtime_usage, task_material
from ato.adapters import codex_app_server
from ato.adapters.base import WorkerRequest, WorkerResult
from ato.spec import TaskError, new_id
from ato.store import SCHEMA_VERSION, Store
from server_fixtures import ServerFixture
from test_core_and_store import init_repo, make_spec


class RuntimeReliabilityTests(unittest.TestCase):
    def setUp(self):
        self.tmp = self.enterContext(TemporaryDirectory())
        self.root = Path(self.tmp).resolve()
        self.enterContext(patch.dict(os.environ, {"ATO_HOME": str(self.root / "ato"),
                                                "CODEX_HOME": str(self.root / "codex"),
                                                "ATO_SUBMISSION_KIND": "agy"}))
        self.repo = init_repo(self.root / "repo")
        self.spec = make_spec(self.repo, self.root / "spec.json")
        self.store = Store()

    def test_retry_handoff_and_retry_after_stop(self):
        failure = runtime_failure.Failure("codex", "batch", "fixture", "TEMPORARY", "rate_limit",
                                          "pre_execution", "none", "none", "external", 3)
        transient = WorkerResult("failed", "synthetic temporary failure", metadata={"failure": failure})
        done = WorkerResult("completed", "fixture")
        runner = Mock(side_effect=[transient, done])
        with patch("ato.runtime_failure.wait", return_value=True) as wait:
            view = executor.submit(self.store, self.repo, self.spec, foreground=True, worker_runner=runner)
        self.assertEqual(view["status"], "completed")
        self.assertEqual(runner.call_count, 2)
        self.assertGreaterEqual(wait.call_args.args[0], 3)
        self.assertEqual(view["runtime_evidence"]["incidents"][0]["category"], "rate_limit")
        prompt = runner.call_args.args[0].prompt
        self.assertIn("ATO handoff", prompt)
        self.assertIn("Verify any previously requested push", prompt)
        self.assertIn("Authorization:", prompt)
        self.assertIn("Acceptance criteria:", prompt)

        stop_runner = Mock(return_value=transient)
        def stop_in_backoff(_delay, stop_check):
            task_id = stop_runner.call_args.args[0].task_id
            self.store.update_task(task_id, stop_requested=True)
            return not stop_check()
        with patch("ato.runtime_failure.wait", side_effect=stop_in_backoff):
            stopped = executor.submit(self.store, self.repo, self.spec, foreground=True, worker_runner=stop_runner)
        self.assertEqual(stopped["status"], "stopped")
        self.assertTrue(stopped["execution"]["stop_requested"])
        self.assertEqual(stop_runner.call_count, 1)

    def test_stream_loss_is_unknown_until_bound_human_evidence(self):
        failure = runtime_failure.Failure("codex", "app_server", "stdio", "STREAM_LOST", "network",
                                          "submitted", side_effects="occurred")
        runner = Mock(return_value=WorkerResult("failed", "token=synthetic-secret-value",
                                               metadata={"failure": failure}))
        view = executor.submit(self.store, self.repo, self.spec, foreground=True, worker_runner=runner)
        task_id = view["task_id"]
        self.assertEqual(view["execution"]["state"], "unknown")
        self.assertEqual(runner.call_count, 1)
        self.assertNotIn("synthetic-secret-value", json.dumps(view["runtime_evidence"]))
        with self.assertRaisesRegex(TaskError, "verified outcome"):
            executor.validate_resume(self.store, task_id)

        pending = view["recovery"]
        args = {"run_id": pending["run_id"], "recovery_token": pending["recovery_token"],
                "evidence_sha256": "a" * 64, "actor": "fixture-human"}
        with self.assertRaises(TaskError):
            runtime_recovery.record(self.store, task_id, **{**args, "recovery_token": "0" * 64})
        receipt = runtime_recovery.record(self.store, task_id, **args)
        self.assertEqual(receipt, runtime_recovery.record(self.store, task_id, **args))
        self.assertEqual(self.store.get_task(task_id)["active_run_id"], args["run_id"])
        done = Mock(return_value=WorkerResult("completed", "fixture"))
        resumed = executor.resume(self.store, task_id, foreground=True, worker_runner=done)
        self.assertEqual(resumed["status"], "completed")
        self.assertIn(receipt["evidence_sha256"], done.call_args.args[0].prompt)

    def test_drain_survives_reopening_state_and_preserves_stop_and_run_claim(self):
        with patch("ato.executor._spawn_background_run"):
            queued = executor.submit(self.store, self.repo, self.spec)
        task = queued["task_id"]
        run = queued["execution"]["run_id"]
        pid, birth = os.getpid(), process.identity(os.getpid())
        self.assertTrue(self.store.mark_run_running(task, run, pid, birth))
        self.assertFalse(self.store.claim_run_execution(task, run, pid, "reused"))
        self.assertTrue(self.store.claim_run_execution(task, run, pid, birth))
        runtime_control.set_drain(self.store, True, "fixture")
        reopened = Store(self.store.db_file)
        observed = runtime_control.local_report(reopened)
        self.assertTrue(observed["maintenance"]["draining"])
        self.assertFalse(observed["quiescent"])
        self.assertEqual(observed["outstanding"][0]["handover"], "compatible")
        self.assertFalse(reopened.claim_run_execution(task, run, pid, birth))
        owner = observed["outstanding"][0]["runtime"]
        self.assertFalse(runtime_control.compatible({**owner, "handover_protocol": 0}, SCHEMA_VERSION))
        with self.assertRaisesRegex(TaskError, "Maintenance drain"):
            executor.submit(reopened, self.repo, self.spec)
        # Model a controller that has already exited without signalling the test process.
        reopened.update_run(run, phase="settled", outcome="blocked")
        reopened.update_task(task, status="blocked")
        self.assertEqual(executor.request_stop(reopened, task)["status"], "stopped")
        runtime_control.set_drain(reopened, False, "fixture")
        self.assertFalse(runtime_control.local_report(reopened)["maintenance"]["draining"])

    def test_node_grants_bind_live_input_to_epoch_and_delivery_is_single_offer(self):
        raw = json.loads(self.spec.read_text())
        raw["worker_contract"]["agent"] = {"kind": "codex", "transport": "app_server"}
        self.spec.write_text(json.dumps(raw))
        with patch("ato.executor._spawn_background_run"):
            queued = executor.submit(self.store, self.repo, self.spec)
        tid, rid = queued["task_id"], queued["execution"]["run_id"]
        pid = os.getpid()
        self.assertTrue(self.store.claim_run_execution(tid, rid, pid, process.identity(pid)))
        snapshot, _ = task_material.freeze(self.store, tid, rid)
        row = task_material.add_local(self.store, tid, {"request_id": "late", "text": "fixture"},
                                      actor="fixture", origin="api")
        task = self.store.get_task(tid)
        live = runtime_live.Delivery(self.store, task, rid, 1, snapshot, bound=True)
        self.assertIsNone(live.next())
        runtime_live.grant(self.store, task, [row], {"kind": "cluster_task", "epoch": 1})
        live.poll_after = 0
        choose = live.next()
        self.assertEqual(choose["authority"]["epoch"], 1)
        binding = {"authority": choose["authority"], "input_id": row["input_id"], "revision": row["revision"],
                   "thread_id": "fixture-thread", "turn_id": "fixture-turn"}
        runtime_live.grant(self.store, task, [row], {"kind": "cluster_task", "epoch": 2})
        self.assertFalse(live.event("native_input_offered", binding))
        live.poll_after = 0
        binding["authority"] = live.next()["authority"]
        self.assertTrue(live.event("native_input_offered", binding))
        self.assertFalse(live.event("native_input_offered", binding))
        with self.store.tx(write=False) as con:
            self.assertTrue(runtime_live.unknown(con, tid))
        self.assertTrue(live.event("native_input_ack", binding))
        status = task_material.local_progress(self.store, task, rid)
        self.assertEqual(status["runtime_acknowledged"], 1)
        self.assertIsNone(status["covered_revision"])
        self.assertFalse(status["acknowledgement_unknown"])

    def test_usage_deduplication_and_unknown_cost(self):
        with patch("ato.executor._spawn_background_run"):
            view = executor.submit(self.store, self.repo, self.spec)
        tid, rid = view["task_id"], view["execution"]["run_id"]
        self.store.append_event(tid, "worker_dispatch_open", {"attempt": 1}, run_id=rid)
        source, usage = "codex_app_server", {"inputTokens": 2, "outputTokens": 3, "cachedInputTokens": 0}
        small = runtime_usage.sample(source, usage, event="initial", scope="fresh_thread", thread="fixture")
        latest = runtime_usage.sample(source, {**usage, "inputTokens": 5}, event="latest",
                                      scope="fresh_thread", thread="fixture")
        runtime_usage.record(self.store, tid, rid, 1, "codex", [small, latest, small, latest])
        pi = runtime_usage.sample("pi", {"input": 3, "output": 4, "cacheRead": 0, "cacheWrite": 0,
                                         "cost": {"total": 0.1}}, event="turn-1", scope="invocation", mode="delta")
        self.store.append_event(tid, "worker_dispatch_open", {"attempt": 2}, run_id=rid)
        runtime_usage.record(self.store, tid, rid, 2, "pi", [pi, pi, {**pi, "event": "turn-2"}])
        report = runtime_usage.report(self.store, tid)["usage"]
        self.assertEqual((report["samples"], report["input_tokens"], report["output_tokens"]), (3, 11, 11))
        self.assertIsNone(report["native_cost"])
        self.assertIsNone(report["cache_write_tokens"])
        self.assertIsNone(report["estimated_cost"])
        page = runtime_usage.report(self.store, tid, limit=1, section="samples")
        self.assertEqual(len(page["samples"]), 1)
        self.assertIsNotNone(page["next_cursor"])

    def native(self, mode):
        fixture = Path(__file__).parent / "fixtures" / "codex_native_rpc.py"
        executable = self.root / new_id("synthetic")
        executable.write_text("#!" + sys.executable + "\n" + fixture.read_text())
        executable.chmod(0o700)
        events, children, usage = [], [], []
        row = {"input_id": new_id("input"), "revision": 1, "text": "fixture material",
               "actor": "fixture", "source": "api", "materials": [], "authority": {"kind": "local", "epoch": 0}}
        getter = Mock(side_effect=[row, None, None])
        def stopped():
            return mode in {"interrupt", "interrupt_unknown"} and bool(events)
        req = WorkerRequest(new_id("task"), "codex", self.repo, self.root / new_id("runtime"), "fixture prompt",
                            permissions={"network_access": False}, timeout_seconds=5, transport="app_server",
                            on_child=lambda pid, birth: children.append((pid, birth)),
                            stop_check=stopped, runtime_event=lambda kind, detail: events.append((kind, detail)),
                            live_input=getter, usage_sample=usage.append)
        with patch.dict(os.environ, {"ATO_FIXTURE_NATIVE_MODE": mode}), patch(
                "ato.config.resolve_executable", return_value=str(executable)):
            result = codex_app_server.run_worker(req)
        self.assertEqual(children[-1], (None, None))
        self.assertIn(process.disposition(*children[0]), {"absent", "reused"})
        return result, [name for name, _ in events], getter, usage

    def test_native_peer_terminal_steer_and_duplicate_usage(self):
        result, events, _, usage = self.native("steer")
        self.assertEqual(result.status, "completed")
        self.assertEqual(events, ["native_turn_started", "native_input_offered", "native_input_ack", "native_turn_terminal"])
        self.assertEqual({sample["event"] for sample in usage}, {usage[0]["event"]})
        self.assertEqual(usage[0]["input_tokens"], 4)

    def test_native_peer_late_rejected_and_unknown_ack_are_distinct(self):
        result, events, getter, _ = self.native("late")
        self.assertEqual(result.status, "completed")
        getter.assert_not_called()
        self.assertNotIn("native_input_offered", events)
        for mode in ("reject", "ack_unknown"):
            with self.subTest(mode=mode):
                _, events, _, _ = self.native(mode)
                self.assertIn("native_input_offered", events)
                self.assertNotIn("native_input_ack", events)
                self.assertEqual("native_input_rejected" in events, mode == "reject")

    def test_native_peer_refuses_unsafe_policy_and_disconnect_is_unknown(self):
        for mode, state in (("unsafe", "none"), ("unsupported", "none"), ("disconnect", "unknown"),
                            ("interrupt_unknown", "unknown")):
            with self.subTest(mode=mode):
                result, events, _, _ = self.native(mode)
                self.assertEqual(result.metadata["failure"].execution, state)
                self.assertNotIn("native_turn_terminal", events)
        stopped, events, _, _ = self.native("interrupt")
        self.assertEqual(stopped.blocker, "STOPPED")
        self.assertIn("native_turn_terminal", events)


class RuntimeServiceAuthorizationTests(ServerFixture, unittest.TestCase):
    def test_usage_incidents_and_global_drain_share_authorization(self):
        task = self.task()
        for operation, args in (("runtime_status", {}), ("runtime_drain", {"mode": "drain", "request_id": "drain"})):
            self.assertEqual(self.call(operation, args)["error"]["code"], "FORBIDDEN")
        for section in ("runtime", "usage", "incidents"):
            args = {"task_id": task["id"], "section": section}
            self.assertTrue(self.call("evidence", args, origin="mcp")["ok"])
            forbidden = {**args, "task_id": self.task("other")["id"]}
            self.assertEqual(self.call("evidence", forbidden)["error"]["code"], "NOT_FOUND")
