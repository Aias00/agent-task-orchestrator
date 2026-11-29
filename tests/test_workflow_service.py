"""Authorization, schemas and routing for workflows; all effects are synthetic."""
from copy import deepcopy
from dataclasses import replace
import json
from pathlib import Path
import unittest
from unittest.mock import patch

from threading import Event, Thread

from ato import worktree
from ato.server.config import ServerConfig
from ato.server.http import openapi
from ato.server.service import MCP_OPERATIONS, OPERATIONS, Service
from ato.workflows import products
from ato.workflows.engine import Engine
from ato.workflows.spec import digest
from ato.workflows.store import stable_task_id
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
        return self.call("submit", {"repo": "demo", "spec": self.workflow_spec(), "request_id": "wf-submit"})

    def test_schema_discovery_has_no_required_timeouts_or_remote_placement(self):
        shape = MCP_OPERATIONS["submit"][1]["properties"]["spec"]["oneOf"][1]
        self.assertNotIn("timeout_seconds", shape["properties"]["worker_contract"]["required"])
        child = shape["properties"]["children"]["items"]["properties"]
        self.assertNotIn("timeout_seconds", child["worker_contract"]["required"])
        self.assertNotIn("execution_node_id", child)
        self.assertEqual(OPERATIONS["accept"][0], "human")
        self.assertFalse(any(op.startswith("workflow_") for op in OPERATIONS))
        self.assertFalse(any("/workflows" in path for path in openapi()["paths"]))

    def test_validate_has_no_worker_side_effects(self):
        raw = self.workflow_spec()
        result = self.call("validate", {"repo": "demo", "spec": raw}, origin="mcp")
        self.assertTrue(result["ok"])
        self.assertEqual(self.store.list_tasks(), [])
        self.launch.assert_not_called()
        self.driver.assert_not_called()
        raw["children"][0]["worker_contract"]["timeout_seconds"] = -1
        result = self.call("submit", {"repo": "demo", "spec": raw, "request_id": "bad"})
        self.assertFalse(result["ok"])
        self.assertEqual(self.store.list_tasks(), [])

    def test_submit_replays_durably_across_transports(self):
        first = self.submit_workflow()
        self.assertTrue(first["ok"])
        self.assertEqual(first["data"]["repo"], "demo")
        other_service = Service(self.cfg, self.db)
        second = other_service.call(self.bot, "submit", {"repo": "demo", "spec": self.workflow_spec(),
                                                                "request_id": "wf-submit"}, origin="mcp")
        self.assertEqual(first["data"]["task_id"], second["data"]["task_id"])
        changed = self.workflow_spec(); changed["max_parallel"] = 3
        result = self.call("submit", {"repo": "demo", "spec": changed, "request_id": "wf-submit"})
        self.assertEqual(result["error"]["code"], "IDEMPOTENCY_CONFLICT")

    def test_paging_after_authority_filters_and_parent_membership_are_stable(self):
        hidden = self.task("other")
        ordinary = self.task()
        parent = self.submit_workflow()["data"]
        allowed = {ordinary["id"], parent["task_id"], parent["final_acceptance"]["task_id"],
                   *(n["task_id"] for n in parent["children"])}
        seen, cursor = [], None
        for _ in range(len(allowed) + 1):
            args = {"limit": 1, **({"cursor": cursor} if cursor else {})}
            response = self.call("list", args)["data"]
            seen.extend(entry["task_id"] for entry in response["tasks"])
            cursor = response["next_cursor"]
            if cursor is None:
                break
        self.assertEqual(seen, sorted(allowed))
        self.assertNotIn(hidden["id"], seen)
        children = self.call("list", {"parent_task_id": parent["task_id"]})["data"]["tasks"]
        self.assertEqual({n["task_id"] for n in children}, allowed - {ordinary["id"], parent["task_id"]})
        self.assertTrue(all(n["parent_task_id"] == parent["task_id"] for n in children))
        join = next(n for n in children if n["child_key"] == "join")
        self.assertEqual({dep["task_id"] for dep in join["dependencies"]},
                         {n["task_id"] for n in children if n["child_key"] in {"a", "b", "c"}})

    def test_parent_submit_recovers_created_receipt_and_conflicts_with_single(self):
        from ato.workflows.store import WorkflowStore
        create = WorkflowStore.create
        parent_ids = []
        def lost_reply(store, *args, **kwargs):
            parent_ids.append(create(store, *args, **kwargs)["id"])
            raise OSError("synthetic crash after persisting parent")
        with patch.object(WorkflowStore, "create", new=lost_reply):
            first = self.submit_workflow()
        self.assertEqual(first["error"]["code"], "REQUEST_UNRESOLVED")
        self.assertEqual(self.submit_workflow()["data"]["task_id"], parent_ids[0])
        single = {"repo": "demo", "spec": self.spec(), "request_id": "wf-submit"}
        self.assertEqual(self.call("submit", single)["error"]["code"], "IDEMPOTENCY_CONFLICT")
        self.assertEqual(len(Engine(self.store).store.list()), 1)
        self.spawn.assert_not_called()

    def test_reserved_child_id_cannot_be_adopted_from_a_standalone_row(self):
        from ato.spec import TaskError
        from ato.workflows.store import stable_task_id

        ordinary = self.task()
        parent_id = "task-" + "a" * 32
        forced_child = stable_task_id(parent_id, "a")
        with self.store.tx() as con:
            con.execute("UPDATE tasks SET id=? WHERE id=?", (forced_child, ordinary["id"]))
        engine = Engine(self.store)
        with patch("ato.workflows.store.new_parent_id", return_value=parent_id):
            with self.assertRaises(TaskError) as caught:
                engine.submit(self.repos["demo"], self.workflow_spec(), key="collision", alias="demo")
        self.assertEqual(caught.exception.code, "TASK_ID_COLLISION")
        self.assertIsNone(engine.store.lookup(parent_id))
        self.assertIsNone(engine.store.member(forced_child))
        self.assertEqual(self.store.get_task(forced_child)["origin_kind"], "cli")

    def test_legacy_parent_history_remains_non_dispatchable(self):
        from ato.workflows.store import WorkflowStore
        from ato.spec import new_id
        workspace = WorkflowStore(self.db)
        legacy = "workflow-" + "0" * 32
        child = new_id("task")
        doc = {"repo_root": str(self.repos["demo"]), "repo_key": self.cfg.repositories["demo"].key}
        state = {"nodes": {"old": {"task_id": child}}, "status": "stopped"}
        with workspace.tx() as con:
            con.execute("INSERT INTO workflows VALUES (?, ?, ?, ?, ?, ?, ?, 0, 0, 0, 0, ?)",
                        (legacy, self.bot.name, "legacy", "digest", json.dumps(doc), digest(doc), json.dumps(state), "stopped"))
            con.execute("INSERT INTO workflow_tasks VALUES (?, ?)", (child, legacy))
        self.assertEqual(self.call("status", {"task_id": legacy})["error"]["code"], "USAGE")
        self.assertEqual(self.call("status", {"task_id": child})["error"]["code"], "LEGACY_TASK_STATE")
        self.assertEqual(self.call("list")["data"]["tasks"], [])
        self.assertEqual(workspace.list_active(), [])
        self.assertEqual(workspace.member(child)["id"], legacy)

    def test_repo_and_owner_controls_cannot_be_bypassed_with_child_task_id(self):
        identity = self.submit_workflow()["data"]["task_id"]
        engine = Engine(self.store); state = engine.tick(identity)
        child = state["nodes"]["a"]["task_id"]
        result = self.call("status", {"task_id": identity}, principal=self.cfg.principals["reader"])
        self.assertEqual(result["error"]["code"], "NOT_FOUND")
        result = self.call("status", {"task_id": child}, principal=self.cfg.principals["reader"])
        self.assertEqual(result["error"]["code"], "NOT_FOUND")
        result = self.call("stop", {"task_id": child, "request_id": "bypass"})
        self.assertEqual(result["error"]["code"], "PARENT_TASK_CONTROL")
        self.assertEqual(result["error"]["task_id"], identity)
        result = self.call("resume", {"task_id": child, "request_id": "override", "timeout_seconds": 60})
        self.assertIn(result["error"]["code"], {"NOT_RESUMABLE", "REQUEST_UNRESOLVED"})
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
        identity = self.submit_workflow()["data"]["task_id"]
        approval = {"task_id": identity, "product_id": "product-" + "0" * 64,
                    "evidence": "human decision", "request_id": "approve"}
        self.assertEqual(self.call("accept", approval)["error"]["code"], "FORBIDDEN")
        self.assertEqual(self.call("stop", {"task_id": identity, "request_id": "stop"},
                                   principal=self.human)["error"]["code"], "FORBIDDEN")
        self.assertTrue(self.call("status", {"task_id": identity}, principal=self.human)["ok"])
        # Human authority alone is insufficient: approval still needs the actual verified product.
        self.assertFalse(self.call("accept", approval, principal=self.human)["ok"])

    def test_parent_stop_rechecks_selection_and_grants_before_replay(self):
        parent = self.submit_workflow()["data"]
        identity = parent["task_id"]
        child = parent["children"][0]["task_id"]
        args = {"task_id": identity, "request_id": "stop-parent"}
        rejected = self.call("stop", {**args, "task_id": child})
        self.assertEqual(rejected["error"]["code"], "PARENT_TASK_CONTROL")
        accepted = self.call("stop", args)
        self.assertTrue(accepted["ok"], accepted)

        engine = Engine(self.store)
        self.assertTrue(engine.store.is_stop_requested(identity))
        reused_name = replace(self.bot, repositories=frozenset({"other"}))
        cfg = replace(self.cfg, principals={**self.cfg.principals, self.bot.name: reused_name})
        with patch.object(Engine, "prepare_control", side_effect=AssertionError("Do not replay STOP")) as prepare:
            self.assertEqual(self.call("stop", args, origin="mcp"), accepted)
            denied = Service(cfg, self.db).call(reused_name, "stop", args, origin="mcp")
            self.assertEqual(denied["error"]["code"], "NOT_FOUND")
            self.assertIsNone(denied["data"])
            prepare.assert_not_called()

    def test_accept_rejections_leave_key_reusable_and_replay_skips_preparation(self):
        raw = self.workflow_spec()
        raw["children"][0]["worker_contract"]["acceptance"] = [{"id": "human", "kind": "manual", "description": "Inspect"}]
        submitted = self.call("submit", {"repo": "demo", "spec": raw, "request_id": "manual"})
        identity = submitted["data"]["task_id"]
        engine = Engine(self.store)
        pid = "product-" + "0" * 64
        args = {"task_id": engine.store.get(identity)["state"]["nodes"]["a"]["task_id"], "product_id": pid, "evidence": "界" * 3000, "request_id": "human-key",
                "run_id": "run-" + "1" * 32, "generation": 0, "input_sha256": "1" * 64}
        def accept():
            return self.call("accept", args, principal=self.human)
        self.assertEqual(accept()["error"]["code"], "INVALID_EVIDENCE")
        args["evidence"] = "checked exact product"
        self.assertEqual(accept()["error"]["code"], "PRODUCT_CHANGED")
        engine.store.stop(identity)
        self.assertEqual(accept()["error"]["code"], "STOPPED")
        engine.store.stop(identity, False)
        row = engine.store.get(identity)
        node = row["state"]["nodes"]["a"]
        node["manifest"] = {"base_commit": row["spec"]["base_commit"]}
        engine.backend.prepare(row, "a")
        args["run_id"] = self.store.create_run(node["task_id"], "initial")["id"]
        self.store.update_run(args["run_id"], phase="settled", outcome="completed")
        self.store.update_task(node["task_id"], status="completed", product={"product_id": pid})
        node.update(state="awaiting_acceptance", run_id=args["run_id"],
                    artifact={"product_id": pid, "run_id": args["run_id"]})
        row["state"]["status"] = "waiting_input"
        engine.store.save(row)
        args["input_sha256"] = digest(node["manifest"])
        report = {"state": "verified", "run_id": args["run_id"], "product_id": pid}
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
        identity = self.submit_workflow()["data"]["task_id"]
        engine = Engine(self.store)
        row = engine.store.get(identity)
        head = row["spec"]["base_commit"]
        args = {"task_id": engine.store.get(identity)["state"]["nodes"]["a"]["task_id"], "commit": head, "request_id": "resolve-key"}
        def resolve():
            return self.call("resolve", args)
        self.assertEqual(resolve()["error"]["code"], "NOT_RESUMABLE")
        node = row["state"]["nodes"]["a"]
        integration = products.binding(row["spec"], stable_task_id(identity, "input/a/0"), head)
        products.ensure_worktree(integration)
        repo = Path(integration["worktree_path"])
        node.update(state="integration_conflict", manifest={"integration": integration,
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
        merge_head = Path(worktree.git_text(repo, "rev-parse", "--path-format=absolute", "--git-path", "MERGE_HEAD"))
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
        identity = self.submit_workflow()["data"]["task_id"]
        engine = Engine(self.store)
        args = {"task_id": engine.store.get(identity)["state"]["nodes"]["a"]["task_id"], "request_id": "resume-key"}
        def resume():
            return self.call("resume", args)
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
            answer = {"task_id": node["task_id"], "question_id": question["id"],
                      "answer": "Synthetic fixture", "request_id": "human-answer"}
            self.assertEqual(self.call("answer", answer)["error"]["code"], "FORBIDDEN")
            answered = self.call("answer", answer, principal=self.human)
            self.assertTrue(answered["ok"], answered)
            self.assertEqual(self.call("answer", answer, principal=self.human), answered)
            self.assertTrue(engine.store.is_stop_requested(identity))
            result = resume()
        self.assertTrue(result["ok"], result)
        self.assertEqual(next(n for n in result["data"]["children"] if n["child_key"] == "a")["status"], "retry_pending")

    def test_lease_collision_precedes_journal_and_brief_contention_succeeds(self):
        identity = self.submit_workflow()["data"]["task_id"]
        engine = Engine(self.store)
        row = engine.store.get(identity)
        row["state"]["status"] = "blocked"
        row["state"]["nodes"]["a"]["state"] = "blocked"
        engine.store.save(row)
        args = {"task_id": identity, "request_id": "contended"}
        with engine.store.lease(identity), patch("ato.workflows.engine.CONTROL_TIMEOUT", .05):
            result = self.call("resume", args)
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
                result = self.call("resume", args)
            self.assertTrue(result["ok"], result)
        finally:
            release.set()
            thread.join(3)
        self.assertFalse(thread.is_alive())

    def test_remote_and_expanded_permissions_are_rejected_before_dispatch(self):
        for change in ("remote", "permission"):
            raw = self.workflow_spec()
            if change == "remote": raw["children"][0]["execution_node_id"] = "remote"
            else: raw["children"][0]["worker_contract"]["permissions"] = {"writable_roots": ["/tmp"]}
            result = self.call("submit", {"repo": "demo", "spec": raw, "request_id": change})
            self.assertFalse(result["ok"])
        self.driver.assert_not_called()
        self.launch.assert_not_called()
        self.assertEqual(self.store.list_tasks(), [])


if __name__ == "__main__":
    unittest.main()
