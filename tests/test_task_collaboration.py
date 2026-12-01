"""Source fixtures for task material, durable receipts and status evidence."""
from pathlib import Path
import unittest
from unittest.mock import Mock, patch

from ato import executor, task_material
from ato.adapters import claude
from ato.adapters.base import ReviewRequest, WorkerResult
from ato.server.http import openapi
from ato.spec import TaskError
from ato.task_arguments import MCP_OPERATIONS
from ato.task_status import explain
from ato.workflows import collaboration
from ato.workflows.spec import FINAL
from server_fixtures import BOT_TOKEN, ServerFixture
from test_core_and_store import make_spec
from test_execution_and_cli import run_cli
from test_workflows import WorkflowFixture, specification


class MaterialServiceTests(ServerFixture, unittest.TestCase):
    def test_bound_append_and_idempotency_across_transports(self):
        task = self.task()
        args = {"task_id": task["id"], "request_id": "input-1", "text": "Use the existing helper.",
                "materials": [{"path": "app.py", "commit": task["base_commit"]}]}
        row = self.call("input_add", args)["data"]
        self.assertEqual(row["revision"], 1)
        self.assertEqual(row["source"], "api")
        self.assertEqual(self.call("input_add", args, origin="mcp")["data"], row)
        self.assertEqual(self.call("input_add", {**args, "text": "Changed payload"})["error"]["code"],
                         "IDEMPOTENCY_CONFLICT")
        self.assertEqual(self.call("input_add", args, principal=self.human)["error"]["code"], "FORBIDDEN")
        other = self.task("other")
        self.assertEqual(self.call("input_list", {"task_id": other["id"]})["error"]["code"], "NOT_FOUND")
        self.assertEqual(self.call("input_add", {**args, "task_id": other["id"], "request_id": "other"})["error"]["code"],
                         "NOT_FOUND")
        for material in ({"path": "/etc/passwd"}, {"path": "src/../../secret"}, {"path": ".git/config"},
                         {"path": "src/.env.local"}, {"url": "https://example.invalid/input"}, {"commit": "HEAD"}):
            result = self.call("input_add", {**args, "request_id": "bad", "materials": [material]})
            self.assertEqual(result["error"]["code"], "USAGE")
        self.assertEqual(self.call("input_add", {**args, "request_id": "secret", "text": BOT_TOKEN})["error"]["code"],
                         "INVALID_EVIDENCE")
        self.assertEqual(self.call("input_list", {"task_id": task["id"]})["data"]["inputs"], [row])
        self.assertEqual(self.store.get_task(task["id"])["spec"], task["spec"])
        self.spawn.assert_not_called()

    def test_journal_recovers_if_process_loses_committed_input_reply(self):
        task_id = self.task()["id"]
        args = {"task_id": task_id, "request_id": "retry", "text": "Synthetic material"}
        add = task_material.add_local

        def lose_receipt(*pos, **kwargs):
            add(*pos, **kwargs)
            raise OSError("synthetic crash after task-store commit")

        with patch.object(task_material, "add_local", side_effect=lose_receipt):
            self.assertEqual(self.call("input_add", args)["error"]["code"], "REQUEST_UNRESOLVED")
        result = self.call("input_add", args)["data"]
        self.assertEqual(self.call("input_list", {"task_id": task_id})["data"]["inputs"], [result])

    def test_discovery_and_completed_rejection(self):
        task = self.task()
        self.store.update_task(task["id"], status="completed")
        args = {"task_id": task["id"], "request_id": "future", "text": "Follow-up"}
        self.assertEqual(self.call("input_add", args)["error"]["code"], "INPUT_TASK_COMPLETED")
        self.assertIn("materials", MCP_OPERATIONS["input_add"][1]["properties"])
        paths = openapi()["paths"]
        self.assertEqual(paths["/api/v1/tasks/{task_id}/inputs"]["post"]["operationId"], "input_add")
        self.assertEqual(paths["/api/v1/tasks/{task_id}/receipts/ack"]["post"]["operationId"], "receipt_ack")

    def test_receipt_consumer_requires_parent_control_and_matching_cursor(self):
        spec = specification("demo")
        with patch("ato.workflows.daemon.start"):
            parent = self.call("submit", {"repo": "demo", "request_id": "parent", "spec": spec})["data"]
        parent_id = parent["task_id"]
        from ato.workflows.store import WorkflowStore
        store = WorkflowStore(self.db)
        with store.lease(parent_id):
            row = store.get(parent_id)
            row["state"]["nodes"]["a"].update(state="blocked", error="CHECKS_FAILED")
            store.save(row)
        args = {"task_id": parent_id, "consumer": "controller"}
        event = self.call("receipts", args)["data"]["receipts"][0]
        self.assertEqual(event["delivery"], "pending")
        self.assertEqual(self.call("receipts", args, principal=self.human)["error"]["code"], "NOT_FOUND")
        self.assertEqual(self.call("receipts", {**args, "task_id": event["child_id"]})["error"]["code"],
                         "PARENT_TASK_CONTROL")
        ack = {**args, "request_id": "ack", "cursor": event["cursor"], "receipt_id": event["receipt_id"]}
        self.assertEqual(self.call("receipt_ack", ack, principal=self.human)["error"]["code"], "FORBIDDEN")
        self.assertEqual(self.call("receipt_ack", {**ack, "cursor": event["cursor"] + 1})["error"]["code"],
                         "STALE_REQUEST")
        self.assertTrue(self.call("receipt_ack", {**ack, "request_id": "ack-valid"})["ok"])
        self.assertFalse(self.call("receipts", args)["data"]["receipts"])
        self.assertEqual(self.call("receipts", args)["data"]["acknowledged_cursor"], event["cursor"])
        alternate = {**ack, "request_id": "ack-valid", "consumer": "another"}
        self.assertEqual(self.call("receipt_ack", alternate)["error"]["code"], "IDEMPOTENCY_CONFLICT")
        self.assertEqual(self.call("receipts", {**args, "consumer": "another"})["data"]["receipts"][0]["delivery"],
                         "pending")
        self.assertEqual(store.get(parent_id)["state"]["nodes"]["a"]["state"], "blocked")


class ExecutionMaterialTests(WorkflowFixture):
    def test_running_append_is_pending_and_resume_freezes_a_new_revision(self):
        spec = make_spec(self.repo, self.root / "standalone.json")
        prompts = []

        def worker(req):
            prompts.append(req.prompt)
            code, result = run_cli(["input-add", req.task_id, "--request-id", "late",
                                    "--text", "Use synthetic revision one."], store=self.tasks)
            self.assertEqual(code, 0, result)
            self.assertEqual(result["data"]["state"], "stored")
            return WorkerResult("completed", "Synthetic worker")

        code, result = run_cli(["run", "--repo", str(self.repo), "--spec", str(spec), "--foreground"],
                               store=self.tasks, worker_runner=worker)
        self.assertEqual(code, 0, result)
        self.assertEqual(result["data"]["reason"], "INPUT_PENDING")
        old = result["data"]["execution"]["run_id"]
        self.assertNotIn("synthetic revision one", prompts[0])
        self.assertEqual(result["data"]["input"]["pending_count"], 1)
        self.assertFalse(result["data"]["input"]["capability"]["live_steer"])

        def resumed(req):
            prompts.append(req.prompt)
            return WorkerResult("completed", "Synthetic resume")

        task_id = result["data"]["task_id"]
        code, result = run_cli(["resume", task_id, "--foreground"], store=self.tasks, worker_runner=resumed)
        self.assertEqual(code, 0, result)
        status = result["data"]
        self.assertEqual(status["status"], "completed")
        self.assertIn("Use synthetic revision one.", prompts[1])
        self.assertEqual(status["input"]["covered_revision"], 1)
        self.assertIsNone(status["input"]["runtime_acknowledged"])
        self.assertEqual(status["input"]["offered"]["state"], "prepared_for_adapter")
        self.assertEqual(next(r for r in status["run_history"] if r["run_id"] == old)["input_snapshot"]["revision"], 0)

    def test_append_to_unknown_or_stopped_does_not_resolve_execution(self):
        from ato.spec import normalize_spec

        spec = make_spec(self.repo, self.root / "unknown.json")
        with patch("ato.executor._spawn_background_run") as spawn:
            initial = executor.submit_normalized(self.tasks, normalize_spec(self.repo, spec), origin=("cli", None))
        task_id, run_id = initial["task_id"], initial["execution"]["run_id"]
        args = {"task_id": task_id, "request_id": "unknown", "text": "Queued input"}
        task_material.add_local(self.tasks, task_id, args, actor="fixture", origin="cli")
        self.assertEqual(self.tasks.get_run(run_id)["phase"], "launching")
        self.assertEqual(executor.task_status_view(self.tasks, task_id)["execution"]["state"], "unknown")
        executor.request_stop(self.tasks, task_id)
        task_material.add_local(self.tasks, task_id, {**args, "request_id": "stopped"}, actor="fixture", origin="cli")
        stopped = self.tasks.get_task(task_id)
        self.assertTrue(stopped["stop_requested"])
        self.assertEqual(stopped["status"], "stopped")
        self.assertEqual(stopped["active_run_id"], run_id)
        spawn.assert_called_once()

    def test_late_child_input_blocks_descendants_and_resume_changes_generation(self):
        identity = self.submit()
        first = self.engine.tick(identity)
        child = first["nodes"]["a"]["task_id"]
        result = self.finish(identity, "a")
        self.assertIsNone(result)
        code, result = run_cli(["input-add", child, "--request-id", "late-child",
                                "--text", "Use the updated synthetic context."], store=self.tasks)
        self.assertEqual(code, 0, result)
        blocked = self.engine.tick(identity)
        self.assertEqual(blocked["nodes"]["a"]["error"], "INPUT_PENDING")
        self.assertEqual(blocked["nodes"]["join"]["state"], "pending")
        args = {"task_id": identity, "consumer": "workflow-controller"}
        prior = collaboration.read_receipts(self.engine.store.get(identity), args, "@local")["receipts"]
        self.assertTrue(any(e["child_id"] == child and e["reason"] == "INPUT_PENDING" for e in prior))
        # The scheduler used the vacant slot to launch c while a was blocked.
        self.finish(identity, "b")
        self.engine.resume(identity, node_id="a")
        self.launch.reset_mock()
        restarted = self.engine.tick(identity)["nodes"]["a"]
        self.assertEqual(restarted["state"], "launching")
        self.assertNotEqual(restarted["run_id"], first["nodes"]["a"]["run_id"])
        prompts = []

        def worker(req):
            prompts.append(req.prompt)
            return WorkerResult("completed", "Updated fixture")

        self.finish(identity, "a", worker)
        self.engine.tick(identity)
        self.assertIn("Use the updated synthetic context.", prompts[0])
        refreshed = self.engine.store.get(identity)
        self.assertEqual(refreshed["state"]["nodes"]["a"]["generation"], 1)
        self.assertEqual(refreshed["state"]["nodes"]["join"]["generation"], 1)
        self.assertEqual(refreshed["state"]["nodes"][FINAL]["generation"], 1)
        rows = collaboration.read_receipts(refreshed, args, "@local")["receipts"]
        self.assertTrue(any(e["child_id"] == child and not e["current_generation"] for e in rows))

    def test_dag_transition_and_receipt_commit_or_rollback_together(self):
        identity = self.submit()
        store = self.engine.store
        with store.lease(identity):
            row = store.get(identity)
            row["state"]["nodes"]["a"].update(state="unknown", error="NODE_UNAVAILABLE")
            with self.assertRaises(RuntimeError), store.tx() as con:
                store.save(row, connection=con)
                raise RuntimeError("crash before DAG transaction commit")
            persisted = store.get(identity)
            self.assertEqual(persisted["state"]["nodes"]["a"]["state"], "pending")
            self.assertNotIn("receipt_outbox", persisted["state"])
            store.save(row)
            store.save(row)
        receipts = collaboration.read_receipts(store.get(identity),
                                               {"task_id": identity, "consumer": "controller"}, "@local")
        self.assertEqual(len(receipts["receipts"]), 1)
        self.assertEqual(receipts["receipts"][0]["type"], "execution_unknown")

    def test_final_manual_material_preserves_human_gate_and_is_not_broadcast(self):
        identity = self.submit(specification(self.repo, manual=True))
        final_id = self.engine.store.get(identity)["state"]["nodes"][FINAL]["task_id"]
        code, result = run_cli(["input-add", final_id, "--request-id", "final-input",
                                "--text", "Synthetic manual verification context."], store=self.tasks)
        self.assertEqual(code, 0, result)
        state = self.drain(identity)
        self.assertEqual(state["status"], "waiting_input")
        self.assertEqual(state["nodes"][FINAL]["state"], "awaiting_acceptance")
        code, result = run_cli(["status", final_id], store=self.tasks)
        self.assertEqual(code, 0, result)
        self.assertEqual(result["data"]["input"]["snapshot"]["revision"], 1)
        self.assertIsNone(result["data"]["input"]["offered"])
        self.assertEqual(result["data"]["explanation"]["manual_acceptance"], "pending")
        for name in ("a", "b", "c", "join"):
            self.assertEqual(state["nodes"][name]["execution"]["input"]["stored_revision"], 0)

    def test_native_outbox_claim_is_recoverable_before_send_but_unknown_is_not(self):
        from ato.spec import normalize_spec

        spec = make_spec(self.repo, self.root / "notice.json")
        target = "11111111-2222-3333-4444-555555555555"
        with patch("ato.executor._spawn_background_run"), patch("ato.codex_notify.session_path"):
            task = executor.submit_normalized(self.tasks, normalize_spec(self.repo, spec), origin=("codex", target))
        row = self.tasks.enqueue_notification(dedupe_key="synthetic", task_id=task["task_id"],
            kind="completion", target_session=target, body="Synthetic")
        claim = self.tasks.claim_notification_delivery(row)
        self.assertEqual(self.tasks.list_notifications()[0]["state"], "claimed")
        with self.tasks.tx() as con:
            con.execute("UPDATE notifications SET updated_at=0 WHERE id=?", (row["id"],))
        new_claim = self.tasks.claim_notification_delivery(row)
        self.assertFalse(self.tasks.begin_notification_delivery(row["id"], claim))
        self.assertTrue(self.tasks.begin_notification_delivery(row["id"], new_claim))
        self.assertEqual(self.tasks.list_notifications()[0]["state"], "unknown")
        self.assertIsNone(self.tasks.claim_notification_delivery(row))


class StatusEvidenceTests(WorkflowFixture):
    def test_protocol_with_auth_words_and_actual_auth_failure_are_distinct(self):
        req = ReviewRequest("task-" + "a" * 32, "claude", self.repo, Path(self.root / "review"), "Fixture")
        misleading = b'{"type":"result","result":"Test case not logged in"}'
        with patch("ato.config.resolve_executable", return_value="synthetic"), patch.object(
                claude, "record_review_output"), patch.object(claude, "run_sandboxed",
                    return_value=(0, misleading, b"", "OK")):
            self.assertEqual(claude.run_review(req).code, "INVALID_PROTOCOL")
        with patch("ato.config.resolve_executable", return_value="synthetic"), patch.object(
                claude, "record_review_output"), patch.object(claude, "run_sandboxed",
                    return_value=(1, b"", b"not logged in", "PROCESS_ERROR")):
            result = claude.run_review(req)
            self.assertEqual(result.code, "AUTH_BLOCKED")
            self.assertEqual(result.metadata["auth_witness"], "stderr")
        events = Mock()
        detail = executor._record_review_result(events, {"id": req.task_id}, {}, "synthetic-run", 1,
                                               None, result, session_id=None)
        self.assertIn("AUTH_BLOCKED", detail)
        self.assertNotIn("strict JSON", detail)
        base = {"status": "blocked", "execution": {"state": "idle"}, "reviewer_configured": False}
        for reason, category in (("INVALID_PROTOCOL", "protocol"), ("TIMEOUT", "timeout"),
                                 ("EXECUTABLE_UNAVAILABLE", "executable"),
                                 ("UNSUPPORTED_CAPABILITY", "capability"), ("NODE_UNAVAILABLE", "connectivity"),
                                 ("AUTH_BLOCKED", None)):
            with self.subTest(reason=reason):
                row = explain({**base, "reason": reason}, source="fixture", at=17)
                self.assertEqual(row["reason_category"], category)
                self.assertEqual(row["review"], "disabled")
                self.assertEqual(row["evidence"]["at"], 17)
        self.assertEqual(explain({**base, "reason": "AUTH_BLOCKED"}, source="fixture")["reason_code"],
                         "AUTH_EVIDENCE_UNKNOWN")
