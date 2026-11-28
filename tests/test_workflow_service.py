"""Authorization, schemas and routing for workflows; all effects are synthetic."""
from copy import deepcopy
import json
import unittest
from unittest.mock import patch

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
