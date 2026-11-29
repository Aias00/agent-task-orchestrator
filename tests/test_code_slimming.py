"""Offline regressions for the shared projections and launcher boundaries."""
from copy import deepcopy
import hashlib
import hmac
import json
import logging
import os
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from ato import cli
from ato.server.config import ServerConfig
from ato.server import entrypoints
from ato.cluster import entrypoints as cluster_entrypoints
from ato.spec import TaskError
from ato.workflows.engine import Engine
from server_fixtures import BOT_TOKEN, ServerFixture
from test_workflows import specification


class ProjectionTests(ServerFixture, unittest.TestCase):
    def local(self, *args):
        return cli.dispatch(cli.build_parser().parse_args(args), store=self.store)

    def test_task_list_keeps_path_alias_and_legacy_field_distinctions(self):
        task = self.task()
        self.task("other")
        for legacy in (False, True):
            with self.subTest(legacy=legacy):
                self.store.update_task(task["id"], status="completed", reason="CHECKS_FAILED" if legacy else None)
                current = self.store.get_task(task["id"])
                common = {"task_id": task["id"], "status": "blocked" if legacy else "completed",
                          "reason": current["reason"], "updated_at": current["updated_at"],
                          "role": "standalone", "backend": "local", "parent_task_id": None, "execution_node_id": None}
                self.assertEqual(self.local("list", "--repo", str(self.repos["demo"])),
                                 {"tasks": [{**common, "repo": str(self.repos["demo"]),
                                             **({"legacy_advisory_completion": True} if legacy else {})}],
                                  "next_cursor": None})
                self.assertEqual(self.call("list")["data"], {"tasks": [{**common, "repo": "demo"}],
                                                             "next_cursor": None})

    def test_task_list_applies_parent_ownership_to_materialized_children(self):
        standalone = self.task()
        engine = Engine(self.store)
        repo = self.repos["demo"]
        parent_id = engine.submit(repo, specification(repo), key="ownership", owner="another-controller")["task_id"]
        with patch.object(engine.backend, "launch"):
            child_id = engine.tick(parent_id)["nodes"]["a"]["task_id"]
        self.assertEqual(self.store.get_task(child_id)["origin_kind"], "child_task")
        self.assertEqual([row["task_id"] for row in self.call("list")["data"]["tasks"]], [standalone["id"]])
        self.assertEqual(self.call("list", {"parent_task_id": parent_id})["error"]["code"], "NOT_FOUND")
        visible = {row["task_id"]: row for row in self.call("list", principal=self.human)["data"]["tasks"]}
        self.assertEqual(visible[parent_id]["role"], "parent")
        self.assertEqual({key: visible[child_id][key] for key in
                          ("role", "backend", "parent_task_id", "execution_node_id")},
                         {"role": "child", "backend": "local", "parent_task_id": parent_id, "execution_node_id": "local"})

    def test_diff_retains_cli_status_and_same_metadata_without_extra_server_fields(self):
        task = self.task()
        self.store.update_task(task["id"], status="completed", reason="CHECKS_FAILED")
        current = self.store.get_task(task["id"])
        diff = {"files": [], "summary": {"truncated": False}, "patch": "synthetic patch"}
        expected = {"task_id": task["id"], "base": task["base_commit"], "branch": task["branch"],
                    "worktree_state": current["worktree_state"], **diff}
        with patch("ato.product.collect_diff", return_value=diff) as collect:
            self.assertEqual(self.local("project", "diff", task["id"]), {**expected, "status": "blocked"})
            self.assertEqual(self.call("diff", {"task_id": task["id"]})["data"], expected)
            self.assertEqual([c.kwargs for c in collect.call_args_list], [{"include_patch": True}] * 2)
            self.local("project", "diff", task["id"], "--stat")
            self.call("diff", {"task_id": task["id"], "stat": True})
            self.assertEqual([c.kwargs for c in collect.call_args_list[-2:]], [{"include_patch": False}] * 2)

    def test_inbox_is_global_in_cli_and_task_scoped_after_server_authorization(self):
        own, sibling, denied = self.task(), self.task(), self.task("other")
        questions = [self.store.create_question(t["id"], "permission", "Proceed?", "Synthetic",
                                               continuation="Resume", purpose_ref="private-purpose")
                     for t in (own, sibling, denied)]
        def expected(row):
            return {"request_id": row["id"], "task_id": row["task_id"], "kind": "permission",
                    "question": "Proceed?", "reason": "Synthetic", "continuation": "Resume",
                    "created_at": row["created_at"]}
        local = self.local("inbox")
        self.assertEqual(local["count"], 3)
        self.assertIsNone(local["next_cursor"])
        self.assertCountEqual(local["requests"], [expected(q) for q in questions])
        self.assertEqual(self.call("inbox", {"task_id": own["id"]})["data"],
                         {"requests": [expected(questions[0])], "count": 1, "next_cursor": None})
        with patch("ato.server.service.inbox_row", side_effect=AssertionError("Unauthorized projection")):
            self.assertEqual(self.call("inbox", {"task_id": denied["id"]})["error"]["code"], "NOT_FOUND")
        self.store.answer_question(questions[0]["id"], "Yes")
        self.assertEqual(self.call("inbox", {"task_id": own["id"]})["data"],
                         {"requests": [], "count": 0, "next_cursor": None})

    def test_server_config_rejects_bad_boundaries_and_duplicate_tokens(self):
        for change in ({"allowed_hosts": []}, {"allowed_hosts": ["UPPER"]},
                       {"allowed_origins": ["https://testserver/"]}, {"allowed_origins": [12]},
                       {"allowed_origins": ["https://user:pass@testserver"]},
                       {"max_body_bytes": True}, {"max_body_bytes": 1023}, {"max_body_bytes": 4194305}):
            with self.subTest(change=change):
                self.config_file.write_text(json.dumps({**self.raw_config, **change}))
                with self.assertRaises(TaskError) as caught:
                    ServerConfig.load(self.config_file)
                self.assertEqual(caught.exception.code, "INVALID_SERVER_CONFIG")
        raw = deepcopy(self.raw_config)
        raw["principals"]["human"]["token_env"] = "ATO_SERVER_TOKEN_BOT"
        self.config_file.write_text(json.dumps(raw))
        with self.assertRaises(TaskError) as caught:
            ServerConfig.load(self.config_file)
        self.assertEqual(caught.exception.code, "INVALID_SERVER_CONFIG")

    def test_authentication_compares_every_digest_even_after_a_match(self):
        for header, allowed in (("Bearer " + BOT_TOKEN, True), ("Bearer " + "x" * 32, False)):
            with self.subTest(allowed=allowed), patch("ato.server.config.hmac.compare_digest", wraps=hmac.compare_digest) as compare:
                if allowed:
                    self.assertEqual(self.cfg.authenticate(header), self.bot)
                else:
                    with self.assertRaises(TaskError) as caught:
                        self.cfg.authenticate(header)
                    self.assertEqual(caught.exception.code, "AUTH_REQUIRED")
                self.assertEqual(compare.call_count, len(self.cfg.token_hashes))
                self.assertEqual([c.args[0] for c in compare.call_args_list],
                                 [hashlib.sha256(header[7:].encode()).digest()] * len(self.cfg.token_hashes))


class LauncherTests(unittest.TestCase):
    def setUp(self):
        root = Path(self.enterContext(TemporaryDirectory(prefix="ato-launcher-")))
        self.enterContext(patch.dict(os.environ, {"ATO_HOME": str(root / "ato"),
                                                "CODEX_HOME": str(root / "codex")}, clear=True))
        self.uvicorn = SimpleNamespace(run=Mock())
        self.enterContext(patch.dict(sys.modules, {"uvicorn": self.uvicorn}))

    def test_listener_options_and_tls_pair_remain_distinct(self):
        app = object()
        args = SimpleNamespace(host="127.0.0.1", port="08765", tls_cert="synthetic.crt", tls_key="synthetic.key")
        common = dict(host="127.0.0.1", port=8765, proxy_headers=False, access_log=False,
                      log_level="critical", limit_concurrency=64, timeout_keep_alive=5)
        entrypoints.listener(app, args)
        self.uvicorn.run.assert_called_once_with(app, **common)
        self.uvicorn.run.reset_mock()
        cluster_entrypoints.listener(app, args)
        self.uvicorn.run.assert_called_once_with(app, **common, ssl_certfile="synthetic.crt", ssl_keyfile="synthetic.key")
        self.uvicorn.run.reset_mock()
        for cert, key in (("synthetic.crt", None), (None, "synthetic.key")):
            with self.assertRaises(TaskError) as caught:
                cluster_entrypoints.listener(app, SimpleNamespace(tls_cert=cert, tls_key=key))
            self.assertEqual(caught.exception.code, "USAGE")
        for port in ("0", "65536", "123456", "１２３", " 123", "123\n", True):
            for launch in (entrypoints.listener, cluster_entrypoints.listener):
                with self.subTest(port=port, launch=launch.__module__), self.assertRaises(TaskError) as caught:
                    launch(app, SimpleNamespace(port=port))
                self.assertEqual(caught.exception.code, "USAGE")
        self.uvicorn.run.assert_not_called()

    def test_logging_keeps_cluster_only_psycopg_suppression(self):
        for quiet, names in ((entrypoints.quiet_logs, ("mcp", "httpx", "httpx2", "httpcore")),
                             (cluster_entrypoints.quiet_logs, ("mcp", "httpx", "httpx2", "httpcore", "psycopg"))):
            loggers = {name: Mock() for name in names}
            with patch("ato.server.entrypoints.logging.getLogger", side_effect=loggers.__getitem__) as get:
                quiet()
            self.assertEqual([c.args[0] for c in get.call_args_list], list(names))
            for logger in loggers.values():
                self.assertFalse(logger.propagate)
                self.assertIsInstance(logger.handlers[0], logging.NullHandler)
                logger.setLevel.assert_called_once_with(logging.CRITICAL)

    def test_entrypoints_import_without_optional_dependencies(self):
        source = '''
import builtins
original = builtins.__import__
def isolated(name, *args, **kwargs):
    if name.split('.')[0] in {'uvicorn', 'anyio', 'mcp', 'starlette', 'psycopg'}:
        raise ImportError('synthetic missing optional dependency')
    return original(name, *args, **kwargs)
builtins.__import__ = isolated
import ato.cli
import ato.server.entrypoints
import ato.cluster.entrypoints
'''
        result = subprocess.run([sys.executable, "-c", source], cwd=Path(__file__).resolve().parents[1],
                                env=dict(os.environ), capture_output=True, text=True, timeout=10)
        self.assertEqual(result.returncode, 0, result.stderr)
