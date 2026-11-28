"""Authorization, schemas and routing for workflows; all effects are synthetic."""
from copy import deepcopy
import json
import unittest
from unittest.mock import patch

from threading import Event, Thread

from ato.server.config import ServerConfig
from ato.server.http import ROUTES, openapi
from ato.server.service import MCP_OPERATIONS, OPERATIONS, Service
from ato.workflows.engine import Engine
from ato.workflows.spec import FINAL
from server_fixtures import ServerFixture
from test_workflows import specification


class WorkflowServiceTests(ServerFixture, unittest.TestCase):
    def setUp(self):
        super().setUp()
        self.driver = self.enterContext(patch("ato.workflows.daemon.start"))
        self.launch = self.enterContext(patch("ato.workflows.backend.LocalBackend.launch"))

    def workflow_spec(self):
        return specification("demo")

    def submit_workflow(self):
        return self.call("workflow_submit", {"repo": "demo", "spec": self.workflow_spec(), "request_id": "wf-submit"})

    def test_schema_discovery_requires_all_timeouts_and_no_remote(self):
        shape = MCP_OPERATIONS["workflow_submit"][1]["properties"]["spec"]
        self.assertIn("timeout_seconds", shape["properties"]["parent"]["required"])
        node = shape["properties"]["nodes"]["items"]["properties"]
        self.assertIn("timeout_seconds", node["worker_contract"]["required"])
        self.assertEqual(node["backend"]["enum"], ["local"])
        self.assertEqual(OPERATIONS["workflow_accept"][0], "human")
        self.assertEqual({op for _, _, op in ROUTES if op.startswith("workflow_")},
                         {op for op in OPERATIONS if op.startswith("workflow_")})
        self.assertIn("/api/v1/workflows/{workflow_id}/accept", openapi()["paths"])

    def test_validate_has_no_worker_side_effects(self):
        raw = self.workflow_spec()
        result = self.call("workflow_validate", {"repo": "demo", "spec": raw}, origin="mcp")
        self.assertTrue(result["ok"])
        self.assertEqual(self.store.list_tasks(), [])
        self.launch.assert_not_called()
        self.driver.assert_not_called()
        del raw["nodes"][0]["worker_contract"]["timeout_seconds"]
        result = self.call("workflow_submit", {"repo": "demo", "spec": raw, "request_id": "bad"})
        self.assertFalse(result["ok"])
        self.assertEqual(self.store.list_tasks(), [])

    def test_submit_replays_durably_across_transports(self):
        first = self.submit_workflow()
        self.assertTrue(first["ok"])
        self.assertEqual(first["data"]["repo"], "demo")
        other_service = Service(self.cfg, self.db)
        second = other_service.call(self.bot, "workflow_submit", {"repo": "demo", "spec": self.workflow_spec(),
                                                                "request_id": "wf-submit"}, origin="mcp")
        self.assertEqual(first["data"]["workflow_id"], second["data"]["workflow_id"])
        changed = self.workflow_spec(); changed["max_parallel"] = 3
        result = self.call("workflow_submit", {"repo": "demo", "spec": changed, "request_id": "wf-submit"})
        self.assertEqual(result["error"]["code"], "IDEMPOTENCY_CONFLICT")

    def test_repo_and_owner_controls_cannot_be_bypassed_with_child_task_id(self):
        identity = self.submit_workflow()["data"]["workflow_id"]
        engine = Engine(self.store); state = engine.tick(identity)
        child = state["nodes"]["a"]["task_id"]
        result = self.call("workflow_status", {"workflow_id": identity}, principal=self.cfg.principals["reader"])
        self.assertEqual(result["error"]["code"], "NOT_FOUND")
        result = self.call("status", {"task_id": child}, principal=self.cfg.principals["reader"])
        self.assertEqual(result["error"]["code"], "NOT_FOUND")
        result = self.call("resume", {"task_id": child, "request_id": "bypass"})
        self.assertEqual(result["error"]["code"], "FORBIDDEN")
        config = deepcopy(self.raw_config)
        config["principals"]["reader"]["repositories"] = ["demo"]
        self.config_file.write_text(json.dumps(config))
        cfg = ServerConfig.load(self.config_file)
        service = Service(cfg, self.db)
        result = service.call(cfg.principals["reader"], "status", {"task_id": child}, origin="api")
        self.assertEqual(result["error"]["code"], "NOT_FOUND")
        listed = service.call(cfg.principals["reader"], "list", {}, origin="api")
        self.assertEqual(listed["data"]["tasks"], [])

    def test_controller_cannot_approve_and_human_cannot_control(self):
        identity = self.submit_workflow()["data"]["workflow_id"]
        approval = {"workflow_id": identity, "node_id": FINAL, "product_id": "product-" + "0" * 64,
                    "evidence": "human decision", "request_id": "approve"}
        self.assertEqual(self.call("workflow_accept", approval)["error"]["code"], "FORBIDDEN")
        self.assertEqual(self.call("workflow_stop", {"workflow_id": identity, "request_id": "stop"},
                                   principal=self.human)["error"]["code"], "FORBIDDEN")
        self.assertTrue(self.call("workflow_status", {"workflow_id": identity}, principal=self.human)["ok"])
        # Human authority alone is insufficient: approval still needs the actual verified product.
        self.assertFalse(self.call("workflow_accept", approval, principal=self.human)["ok"])

    def test_accept_rejections_leave_key_reusable_and_replay_skips_preparation(self):
        raw = self.workflow_spec()
        raw["nodes"][0]["worker_contract"]["acceptance"] = [{"id": "human", "kind": "manual", "description": "Inspect"}]
        submitted = self.call("workflow_submit", {"repo": "demo", "spec": raw, "request_id": "manual"})
        identity = submitted["data"]["workflow_id"]
        engine = Engine(self.store)
        pid = "product-" + "0" * 64
        args = {"workflow_id": identity, "node_id": "a", "product_id": pid, "evidence": "界" * 3000, "request_id": "human-key"}
        def accept():
            return self.call("workflow_accept", args, principal=self.human)
        self.assertEqual(accept()["error"]["code"], "INVALID_EVIDENCE")
        args["evidence"] = "checked exact product"
        self.assertEqual(accept()["error"]["code"], "PRODUCT_CHANGED")
        engine.store.stop(identity)
        self.assertEqual(accept()["error"]["code"], "STOPPED")
        engine.store.stop(identity, False)
        row = engine.store.get(identity)
        node = row["state"]["nodes"]["a"]
        node.update(state="awaiting_acceptance", manifest={"base_commit": row["spec"]["base_commit"]},
                    run_id="run", artifact={"product_id": pid, "run_id": "run"})
        row["state"]["status"] = "waiting_input"
        engine.store.save(row)
        report = {"state": "verified", "run_id": "run", "product_id": pid}
        with patch("ato.workflows.backend.LocalBackend.query", return_value=report):
            result = accept()
            self.assertTrue(result["ok"], result)
            with patch.object(Engine, "prepare_control", side_effect=AssertionError):
                self.assertEqual(accept(), result)
            args.update(request_id="decision", evidence="different decision")
            self.assertEqual(accept()["error"]["code"], "DECISION_CONFLICT")
            args["evidence"] = "checked exact product"
            self.assertTrue(accept()["ok"])

    def test_resolve_checks_worktree_and_ancestry_before_admission(self):
        identity = self.submit_workflow()["data"]["workflow_id"]
        engine = Engine(self.store)
        row = engine.store.get(identity)
        head = row["spec"]["base_commit"]
        args = {"workflow_id": identity, "node_id": "a", "commit": head, "request_id": "resolve-key"}
        def resolve():
            return self.call("workflow_resolve", args)
        self.assertEqual(resolve()["error"]["code"], "NOT_RESUMABLE")
        repo = self.repos["demo"]
        node = row["state"]["nodes"]["a"]
        node.update(state="integration_conflict", manifest={"integration": {"worktree_path": str(repo)},
                    "conflict": {"previous_head": head, "commit": head}})
        row["state"]["status"] = "blocked"
        engine.store.save(row)
        args["commit"] = "0" * 40
        self.assertEqual(resolve()["error"]["code"], "INVALID_EVIDENCE")
        args["commit"] = head
        dirty = repo / "untracked"
        dirty.write_text("unresolved")
        self.assertEqual(resolve()["error"]["code"], "INVALID_EVIDENCE")
        dirty.unlink()
        merge_head = repo / ".git" / "MERGE_HEAD"
        merge_head.write_text(head + "\n")
        self.assertEqual(resolve()["error"]["code"], "INVALID_EVIDENCE")
        merge_head.unlink()
        with patch("ato.workflows.products.ancestor", return_value=False):
            self.assertEqual(resolve()["error"]["code"], "INVALID_EVIDENCE")
        result = resolve()
        self.assertTrue(result["ok"], result)
        self.assertEqual(result["data"]["status"], "queued")
        self.assertEqual(engine.store.list_active()[0]["id"], identity)

    def test_resume_rejection_checks_open_questions_and_explicit_node_state(self):
        identity = self.submit_workflow()["data"]["workflow_id"]
        engine = Engine(self.store)
        args = {"workflow_id": identity, "node_id": "a", "request_id": "resume-key"}
        def resume():
            return self.call("workflow_resume", args)
        self.assertEqual(resume()["error"]["code"], "NOT_RESUMABLE")
        engine.tick(identity)
        row = engine.store.get(identity)
        node = row["state"]["nodes"]["a"]
        engine.store.stop(identity)
        for state in ("running", "integration_conflict"):
            node["state"] = state
            engine.store.save(row)
            self.assertEqual(resume()["error"]["code"], "NOT_RESUMABLE")
            self.assertTrue(engine.store.is_stop_requested(identity))
        node["state"] = "waiting_input"
        engine.store.save(row)
        question = self.store.create_question(node["task_id"], "clarification", "Which fixture?", "NEEDS_INPUT")
        report = {"state": "waiting_input", "run_id": node["run_id"], "error": "NEEDS_INPUT"}
        with patch("ato.workflows.backend.LocalBackend.query", return_value=report):
            self.assertEqual(resume()["error"]["code"], "NOT_RESUMABLE")
            self.assertEqual(engine.store.get(identity)["state"], row["state"])
            self.store.answer_question(question["id"], "Synthetic fixture")
            result = resume()
        self.assertTrue(result["ok"], result)
        self.assertEqual(result["data"]["nodes"]["a"]["state"], "retry_pending")

    def test_lease_collision_precedes_journal_and_brief_contention_succeeds(self):
        identity = self.submit_workflow()["data"]["workflow_id"]
        engine = Engine(self.store)
        args = {"workflow_id": identity, "request_id": "contended"}
        with engine.store.lease(identity), patch("ato.workflows.engine.CONTROL_TIMEOUT", .05):
            result = self.call("workflow_resume", args)
            self.assertEqual(result["error"]["code"], "BUSY")
        acquired, release = Event(), Event()
        def scheduler():
            with engine.store.lease(identity):
                acquired.set()
                release.wait(3)
        thread = Thread(target=scheduler)
        thread.start()
        try:
            self.assertTrue(acquired.wait(2))
            # Release during the actual nonblocking flock retry, exercises the bounded wait.
            from time import sleep
            def during_wait(seconds):
                release.set()
                sleep(seconds)
            with patch("ato.workflows.store.time.sleep", side_effect=during_wait):
                result = self.call("workflow_resume", args)
            self.assertTrue(result["ok"], result)
        finally:
            release.set()
            thread.join(3)
        self.assertFalse(thread.is_alive())

    def test_remote_and_expanded_permissions_are_rejected_before_dispatch(self):
        for change in ("remote", "permission"):
            raw = self.workflow_spec()
            if change == "remote": raw["nodes"][0]["backend"] = "node:remote"
            else: raw["nodes"][0]["worker_contract"]["permissions"] = {"writable_roots": ["/tmp"]}
            result = self.call("workflow_submit", {"repo": "demo", "spec": raw, "request_id": change})
            self.assertFalse(result["ok"])
        self.driver.assert_not_called()
        self.launch.assert_not_called()
        self.assertEqual(self.store.list_tasks(), [])


if __name__ == "__main__":
    unittest.main()
