"""Offline cluster contract tests. Written for later execution; no live state/providers."""
from copy import deepcopy
from dataclasses import replace
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock, patch

from ato.cluster.config import ClusterConfig, NodeConfig, endpoint
from ato.cluster.journal import NodeJournal
from ato.cluster.service import CLUSTER_OPERATIONS, CLUSTER_MCP_OPERATIONS, ClusterService
from ato.cluster.store import digest
from ato.server.http import openapi
from ato.server.service import OPERATIONS, validate_arguments
from ato.cli import build_parser
from ato.spec import TaskError, new_id
from ato.workflows.spec import FINAL


class ClusterContractTests(unittest.TestCase):
    def setUp(self):
        self.tmp = self.enterContext(tempfile.TemporaryDirectory(prefix="ato-cluster-contract-"))
        self.root = Path(self.tmp)
        self.enterContext(patch.dict(os.environ, {
            "ATO_HOME": str(self.root / "ato"), "CODEX_HOME": str(self.root / "codex"),
            "ATO_CLUSTER_DSN": "synthetic-never-connected",
            "ATO_CLUSTER_NODE_TOKEN": "synthetic-node-token-" + "n" * 32,
            "ATO_SERVER_TOKEN_BOT": "synthetic-bot-token-" + "b" * 32,
            "ATO_SERVER_TOKEN_HUMAN": "synthetic-human-token-" + "h" * 32,
        }, clear=True))
        self.raw = {"cluster_id": "synthetic", "dsn_env": "ATO_CLUSTER_DSN",
                    "nodes": {"node-a": {"url": "https://node-a.invalid", "token_env": "ATO_CLUSTER_NODE_TOKEN",
                                         "repositories": ["repo"], "capacity": 2}},
                    "principals": {"bot": {"token_env": "ATO_SERVER_TOKEN_BOT", "grants": {"node-a": ["repo"]},
                                            "scopes": ["read", "control"]}}, "stdio_principal": "bot"}

    def load(self):
        path = self.root / "config.json"
        path.write_text(json.dumps(self.raw))
        return ClusterConfig.load(path)

    def test_worker_environment_removes_database_credentials_and_session(self):
        private = ["PGPASSWORD", "PGPASSFILE", "PGSSLKEY", "PGSSLCERT", "CLAUDE_CODE_SESSION_ID"]
        with patch.dict(os.environ, {key: "synthetic-private" for key in private} | {"KEEP": "fixture"}):
            env = self.load().worker_environment()
            self.assertEqual(env["KEEP"], "fixture")
            self.assertFalse(set(private) & env.keys())

    def test_node_config_accepts_optional_boundary_limits_and_freezes_maps(self):
        path = self.root / "node.json"
        path.write_text(json.dumps({"cluster_id": "synthetic", "node_id": "node-a", "capacity": 2,
                                    "dsn_env": "ATO_CLUSTER_DSN", "token_env": "ATO_CLUSTER_NODE_TOKEN",
                                    "repositories": {"repo": str(self.root)}, "allowed_hosts": ["testserver"],
                                    "allowed_origins": ["https://testserver"], "max_body_bytes": 2048}))
        from types import SimpleNamespace
        repo = SimpleNamespace(root=str(self.root), key=str(self.root / ".git"))
        with patch("ato.cluster.config.normalize_repository", return_value=repo):
            cfg = NodeConfig.load(path)
        self.assertEqual(cfg.allowed_origins, frozenset({"https://testserver"}))
        self.assertEqual(cfg.max_body_bytes, 2048)
        with self.assertRaises(TypeError):
            cfg.repositories["other"] = repo
        with self.assertRaises(TypeError):
            self.load().nodes["node-a"]["url"] = "https://other.invalid"

    def test_controller_needs_no_local_repository_or_sqlite(self):
        with patch("ato.cluster.config.normalize_repository", side_effect=AssertionError("Controller path lookup")):
            cfg = self.load()
        self.assertEqual(cfg.repositories, {"repo": "repo"})
        self.assertEqual(cfg.authenticate("Bearer " + os.environ["ATO_SERVER_TOKEN_BOT"]).name, "bot")
        self.assertNotIn("synthetic-node-token", repr(cfg))
        self.assertNotIn("synthetic-never-connected", repr(cfg))
        env = cfg.worker_environment()
        self.assertFalse(any(k.startswith(("ATO_CLUSTER_", "ATO_SERVER_")) for k in env))

    def test_grants_are_node_repository_pairs_and_human_is_separate(self):
        self.raw["principals"]["bot"]["grants"] = {"other": ["repo"]}
        with self.assertRaises(TaskError):
            self.load()
        self.raw["principals"]["bot"]["grants"] = {"node-a": ["repo"]}
        self.raw["principals"]["bot"]["scopes"].append("human")
        with self.assertRaises(TaskError):
            self.load()

    def test_secrets_and_endpoint_identity_are_part_of_pinned_policy(self):
        first = self.load()
        with patch.dict(os.environ, {"ATO_CLUSTER_NODE_TOKEN": "changed-synthetic-token-" + "n" * 32}):
            second = self.load()
        self.assertNotEqual(first.policy_sha256, second.policy_sha256)
        for value in ("http://node.invalid", "https://user:secret@node.invalid", "https://node.invalid/path",
                      "https://node.invalid?url=https://other.invalid", "file:///etc/passwd"):
            with self.assertRaises(TaskError):
                endpoint(value)
        self.assertEqual(endpoint("http://node.invalid", True), "http://node.invalid")

    def test_shared_boundaries_keep_cluster_config_errors(self):
        original = deepcopy(self.raw)
        for change in ({"allowed_hosts": []}, {"allowed_hosts": ["UPPER"]},
                       {"allowed_origins": ["https://localhost:8765/"]},
                       {"allowed_origins": ["https://user:pass@localhost:8765"]},
                       {"allowed_origins": [12]}, {"allowed_origins": [{}]},
                       {"max_body_bytes": True},
                       {"max_body_bytes": 1023}, {"max_body_bytes": 4194305}):
            with self.subTest(change=change):
                self.raw = {**original, **change}
                with self.assertRaises(TaskError) as caught:
                    self.load()
                self.assertEqual(caught.exception.code, "INVALID_SERVER_CONFIG")
        self.raw = {**original, "allowed_hosts": ["localhost:8765"],
                    "allowed_origins": ["https://localhost:8765"], "max_body_bytes": 1024}
        cfg = self.load()
        self.assertEqual(cfg.allowed_origins, frozenset({"https://localhost:8765"}))
        self.assertEqual(cfg.max_body_bytes, 1024)
    def test_shared_token_validation_keeps_all_duplicate_and_namespace_checks(self):
        for variable in ("ATO_CLUSTER_NODE_TOKEN", "ATO_SERVER_TOKEN_BOT"):
            for value in ("short", "x" * 4097, "x" * 31 + " ", "x" * 31 + "é", "x" * 31 + "\n"):
                with self.subTest(variable=variable, value_length=len(value)), patch.dict(os.environ, {variable: value}):
                    with self.assertRaises(TaskError) as caught:
                        self.load()
                    self.assertEqual(caught.exception.code, "INVALID_SERVER_CONFIG")
        original = deepcopy(self.raw)
        for duplicate in ("node", "principal", "cross_role"):
            with self.subTest(duplicate=duplicate):
                self.raw = deepcopy(original)
                if duplicate == "node":
                    self.raw["nodes"]["node-b"] = deepcopy(self.raw["nodes"]["node-a"])
                elif duplicate == "principal":
                    self.raw["principals"]["bot-copy"] = deepcopy(self.raw["principals"]["bot"])
                with patch.dict(os.environ, {"ATO_SERVER_TOKEN_BOT": os.environ["ATO_CLUSTER_NODE_TOKEN"]}
                                if duplicate == "cross_role" else {}):
                    with self.assertRaises(TaskError) as caught:
                        self.load()
                    self.assertEqual(caught.exception.code, "INVALID_SERVER_CONFIG")
        self.raw = deepcopy(original)
        self.raw["nodes"]["node-a"]["token_env"] = "ATO_SERVER_TOKEN_BOT"
        with self.assertRaises(TaskError) as caught:
            self.load()
        self.assertEqual(caught.exception.code, "INVALID_SERVER_CONFIG")

    def test_cluster_schema_requires_node_and_fixed_commit_without_changing_local(self):
        self.assertNotIn("node", OPERATIONS["submit"][1]["properties"])
        self.assertIn("node", CLUSTER_OPERATIONS["submit"][1]["oneOf"][0]["required"])
        for manifest in (CLUSTER_OPERATIONS, CLUSTER_MCP_OPERATIONS):
            self.assertIn("[0-9a-f]{40}", manifest["submit"][1]["properties"]["spec"]["properties"]["base_ref"]["pattern"])
        with self.assertRaises(TaskError):
            validate_arguments("artifact_read", {"task_id": new_id("task"), "artifact_id": "../../secret"}, operations=CLUSTER_OPERATIONS)

    def test_cli_exposes_all_cluster_operations_and_node_selection(self):
        args = build_parser().parse_args(["cluster", "submit", "--config", "cluster.json", "--node", "node-a",
                                         "--repo", "repo", "--spec", "spec.json", "--request-id", "shared-key"])
        self.assertEqual((args.operation, args.subcommand, args.node, args.request_id), ("cluster", "submit", "node-a", "shared-key"))
        args = build_parser().parse_args(["cluster", "status", "--config", "cluster.json", "--task-id", new_id("task"),
                                         "--command-cursor", "12"])
        self.assertEqual(args.command_cursor, "12")

    def test_cluster_parent_cli_and_shared_timeout_schema(self):
        args = build_parser().parse_args(["cluster", "submit", "--config", "cluster.json",
            "--repo", "repo", "--spec", "dag.json", "--request-id", "dag-v1"])
        self.assertEqual(args.subcommand, "submit")
        for manifest in (CLUSTER_OPERATIONS, CLUSTER_MCP_OPERATIONS):
            spec = manifest["submit"][1]["properties"]["spec"]["oneOf"][1]
            self.assertIn("integration_node_id", spec["required"])
            self.assertIn("final_node_id", spec["required"])
            self.assertIn("execution_node_id", spec["properties"]["children"]["items"]["required"])
            self.assertNotIn("timeout_seconds", spec["properties"]["worker_contract"]["required"])
            self.assertIn("run_id", manifest["accept"][1]["properties"])
            self.assertEqual(manifest["answer"][0], "human")
        answer_path = "/api/v1/tasks/{task_id}/questions/{question_id}/answer"
        answer = openapi(CLUSTER_OPERATIONS)["paths"][answer_path]["post"]
        self.assertEqual(answer["operationId"], "answer")
        self.assertEqual({p["name"] for p in answer["parameters"]},
                         {"task_id", "question_id", "Idempotency-Key"})
        local_parent = OPERATIONS["submit"][1]["properties"]["spec"]["oneOf"][1]
        self.assertNotIn("execution_node_id", local_parent["properties"]["children"]["items"]["properties"])
        for argv in (["workflow", "list"], ["cluster", "workflow", "list"], ["cluster", "workflow_list"]):
            with self.subTest(argv=argv), self.assertRaises(TaskError):
                build_parser().parse_args(argv)

    def test_parent_evidence_options_and_partial_inbox_preserve_cluster_authority(self):
        cfg = self.load()
        bot = cfg.principals["bot"]
        identity, a, b, final = (new_id("task") for _ in range(4))
        parent = {"id": identity, "owner": bot.name, "spec": {
            "repo_alias": "repo", "bindings": {"node-a": {}}, "order": ["a", "b"],
            "nodes": [{"id": name, "node_id": "node-a"} for name in ("a", "b")],
        }, "state": {"nodes": {
            "a": {"task_id": a, "manifest": {"base_commit": "0" * 40}},
            "b": {"task_id": b, "manifest": {"base_commit": "0" * 40}},
            FINAL: {"task_id": final, "manifest": None},
        }}}
        authority, parents, client = Mock(), Mock(), Mock()
        parents.resolve.return_value = (None, parent)
        parents.context.get.return_value = None
        questions = [{"request_id": new_id("request"), "task_id": a} for _ in range(2)]

        def evidence(site, operation, args):
            self.assertEqual((site, operation), ("node-a", "workflow_evidence"))
            if args["name"] == "b":
                raise TaskError("NODE_UNAVAILABLE")
            return {"requests": questions}

        client.call.side_effect = evidence
        service = ClusterService(cfg, store=authority, client=client)
        with patch("ato.cluster.service.PgWorkflowStore", return_value=parents):
            args = {"task_id": identity, "cursor": 1, "limit": 1}
            page = service.call(bot, "inbox", args, origin="api")
            self.assertTrue(page["ok"], page)
            self.assertEqual(page["data"], {"task_id": identity, "requests": questions[1:], "count": 2,
                "next_cursor": None, "unavailable": [
                    {"task_id": b, "execution_node_id": "node-a", "error": "NODE_UNAVAILABLE"}]})
            self.assertEqual(client.call.call_count, 2)

            denied = ClusterService(replace(cfg, grants={bot.name: {}}), store=authority, client=client)
            self.assertEqual(denied.call(bot, "inbox", args, origin="api")["error"]["code"], "NOT_FOUND")
            self.assertEqual(client.call.call_count, 2)

            client.call.side_effect = None
            client.call.return_value = {"items": []}
            review = service.call(bot, "evidence", {"task_id": identity, "child_task_id": a,
                "section": "reviews", "review_section": "findings", "group_id": 3, "stat": True}, origin="mcp")
            self.assertEqual(review["data"], {"items": []})
            client.call.assert_called_with("node-a", "workflow_evidence", {"workflow_id": identity, "name": "a",
                "payload": {"operation": "reviews", "arguments": {
                    "task_id": identity, "section": "findings", "group_id": 3,
                }}})
            stop = service.call(bot, "stop", {"task_id": a, "request_id": "unsafe-stop"}, origin="api")
            self.assertEqual(stop["error"]["code"], "PARENT_TASK_CONTROL")
            parents.enqueue.assert_not_called()

    def test_durable_journal_survives_restart_and_refuses_digest_reuse(self):
        task_id, command_id = new_id("task"), new_id("command")
        command = {"task_id": task_id, "command_id": command_id, "version": 1, "kind": "submit", "digest": digest({"x": 1})}
        journal = NodeJournal(self.root / "journal")
        journal.reserve(command, 4)
        journal.prepared(command_id, new_id("run"))
        other = NodeJournal(self.root / "journal")
        self.assertEqual(journal.instance_id, other.instance_id)
        self.assertEqual(other.get(command)["state"], "launching")
        with self.assertRaises(TaskError):
            other.get({**command, "digest": digest({"x": 2})})
        with self.assertRaises(TaskError):
            other.reserve({**command, "command_id": new_id("command"), "version": 2}, 3)
        result = {"ok": True, "data": {"run_id": other.get(command)["run_id"]}}
        other.finish(command_id, result)
        self.assertEqual(NodeJournal(self.root / "journal").get(command)["result"], result)

    def test_host_task_lock_prevents_stop_from_overtaking_an_admitted_launch(self):
        journal = NodeJournal(self.root / "journal")
        task_id = new_id("task")
        with journal.lock(task_id):
            with self.assertRaises(TaskError) as caught:
                with NodeJournal(self.root / "journal").lock(task_id):
                    self.fail("must not admit a second node effect")
            self.assertEqual(caught.exception.code, "BUSY")

    def test_node_home_cannot_silently_switch_cluster_or_node_identity(self):
        journal = NodeJournal(self.root / "bound-journal")
        journal.bind("first", "node-a")
        with self.assertRaises(TaskError):
            NodeJournal(self.root / "bound-journal").bind("second", "node-a")
        with self.assertRaises(TaskError):
            NodeJournal(self.root / "bound-journal").bind("first", "node-b")
        task = new_id("task")
        journal.record_fence(task, 8, 4)
        with self.assertRaises(TaskError):
            journal.record_fence(task, 7, 4)
        with self.assertRaises(TaskError):
            journal.record_fence(task, 9, 3)

    def test_transport_refuses_redirects_wrong_identity_and_unregistered_urls(self):
        from email.message import Message
        import io
        from unittest.mock import Mock
        from ato.cluster.transport import NodeClient, NoRedirect
        cfg = self.load()
        client = NodeClient(cfg)
        headers = Message()
        headers["Content-Type"] = "application/json"
        class Response(io.BytesIO):
            status = 200
        body = {"protocol": 1, "cluster_id": cfg.cluster_id, "node_id": "wrong", "ok": True, "data": {}}
        response = Response(json.dumps(body).encode())
        response.headers = headers
        opener = Mock()
        opener.open.return_value = response
        with patch("ato.cluster.transport.ssl.create_default_context") as tls, patch("ato.cluster.transport.urllib.request.build_opener", return_value=opener) as build:
            with self.assertRaises(TaskError) as exc:
                client.call("node-a", "health", {})
            self.assertEqual(exc.exception.code, "NODE_IDENTITY_MISMATCH")
            tls.assert_called_once_with(cafile=None)
            self.assertEqual(build.call_args.args[0].proxies, {})
            self.assertIsInstance(build.call_args.args[1], NoRedirect)
            sent = opener.open.call_args.args[0]
            self.assertEqual(sent.full_url, "https://node-a.invalid/node/v1/rpc")
            self.assertEqual(sent.get_header("Authorization"), "Bearer " + os.environ["ATO_CLUSTER_NODE_TOKEN"])
            with self.assertRaises(TaskError):
                client.call("https://attacker.invalid", "health", {})
            self.assertEqual(opener.open.call_count, 1)
        self.assertIsNone(NoRedirect().redirect_request(None, None, 302, "", {}, "https://attacker.invalid"))
