"""Temporary PostgreSQL fixture; accepted only from the isolated cluster test launcher."""
import json
import os
from pathlib import Path
import tempfile
from unittest.mock import patch

from ato.cluster.config import ClusterConfig, NodeConfig
from ato.cluster.node import NodeService
from ato.cluster.scheduler import Scheduler
from ato.cluster.service import ClusterService
from ato.cluster.store import ClusterStore
from ato.spec import TaskError, new_id
from ato.store import Store
from ato.worktree import git_text, git_run
from test_core_and_store import init_repo

FACTS = {"protocol": 1, "platform": "synthetic", "machine": "fixture", "sandbox_exec": True,
         "workers": {"codex": True, "claude": True, "cursor": True, "pi": True},
         "reviewers": {"codex": True, "claude": True, "agy": True, "codex_acpx": True}, "providers_probed": False}


class DirectTransport:
    def __init__(self, fixture):
        self.fixture = fixture
        self.calls = []
        self.fail_before = None
        self.fail_after = None

    def call(self, node_id, operation, args):
        self.calls.append((node_id, operation, args))
        if self.fail_before == operation:
            raise TaskError("NODE_UNAVAILABLE")
        node = self.fixture.nodes[node_id]
        with patch.dict(os.environ, self.fixture.node_env[node_id]):
            result = node.call({"protocol": 1, "cluster_id": "synthetic", "node_id": node_id,
                                "operation": operation, "arguments": args})
        if self.fail_after == operation:
            raise TaskError("NODE_UNAVAILABLE")
        if not result["ok"]:
            raise TaskError(result["error"]["code"])
        return result["data"]


class ClusterFixture:
    def setUp(self):
        import psycopg
        from psycopg.conninfo import conninfo_to_dict
        dsn = os.environ.get("ATO_ISOLATED_TEST_DSN", "")
        root = Path(os.environ.get("ATO_ISOLATED_TEST_ROOT", "/nonexistent"))
        params = conninfo_to_dict(dsn)
        if not (root.is_dir() and (root / "isolated-cluster-test").is_file()
                and params.get("host") == str(root) and params.get("dbname") == "ato_synthetic"):
            raise RuntimeError("Run only with scripts/run_cluster_tests.py; arbitrary/existing database DSNs are refused")
        self.tmp = self.enterContext(tempfile.TemporaryDirectory(prefix="fixture-", dir=root))
        self.root = Path(self.tmp)
        env = {"PATH": os.defpath, "HOME": str(self.root), "ATO_HOME": str(self.root / "control"),
               "CODEX_HOME": str(self.root / "codex"), "ATO_CLUSTER_DSN": dsn,
               "ATO_CLUSTER_NODE_A": "synthetic-node-a-" + "a" * 32,
               "ATO_CLUSTER_NODE_B": "synthetic-node-b-" + "b" * 32,
               "ATO_SERVER_TOKEN_BOT": "synthetic-bot-" + "c" * 32,
               "ATO_SERVER_TOKEN_HUMAN": "synthetic-human-" + "h" * 32,
               "ATO_SERVER_TOKEN_READER": "synthetic-reader-" + "r" * 32,
               "ATO_ISOLATED_TEST_DSN": dsn, "ATO_ISOLATED_TEST_ROOT": str(root)}
        self.enterContext(patch.dict(os.environ, env, clear=True))
        self.enterContext(patch("ato.cluster.node.capabilities", return_value=FACTS))
        self.enterContext(patch("ato.executor.execute_run", side_effect=AssertionError("No actual provider")))
        self.launches = []

        def spawn(store, task_id, run_id, **kwargs):
            self.launches.append((task_id, run_id))
            store.update_run(run_id, phase="settled", outcome="blocked", error_code="SYNTHETIC")
            store.update_task(task_id, status="blocked", reason="SYNTHETIC")
        self.spawn = self.enterContext(patch("ato.executor._spawn_background_run", side_effect=spawn))
        with psycopg.connect(dsn) as con:
            con.execute("DROP SCHEMA IF EXISTS ato_cluster CASCADE")
        self.repo_a = init_repo(self.root / "host-a" / "repo")
        self.repo_b = self.root / "host-b" / "repo"
        self.repo_b.parent.mkdir(parents=True)
        # Local synthetic Git transport is allowed only in this isolated fixture.
        import subprocess
        subprocess.run(["git", "clone", "--no-local", str(self.repo_a), str(self.repo_b)], check=True, capture_output=True)
        self.base = git_text(self.repo_a, "rev-parse", "HEAD")
        self.raw = {"cluster_id": "synthetic", "dsn_env": "ATO_CLUSTER_DSN", "stdio_principal": "bot",
                    "allowed_hosts": ["testserver"], "nodes": {},
                    "principals": {"bot": {"token_env": "ATO_SERVER_TOKEN_BOT", "scopes": ["read", "control"],
                                           "grants": {"node-a": ["repo"], "node-b": ["repo"]}},
                                   "human": {"token_env": "ATO_SERVER_TOKEN_HUMAN", "scopes": ["read", "human"],
                                             "grants": {"node-a": ["repo"]}},
                                   "reader": {"token_env": "ATO_SERVER_TOKEN_READER", "scopes": ["read"],
                                              "grants": {"node-b": ["repo"]}}}}
        for label in ("a", "b"):
            self.raw["nodes"]["node-" + label] = {"url": "https://node-" + label + ".invalid",
                "token_env": "ATO_CLUSTER_NODE_" + label.upper(), "repositories": ["repo"], "capacity": 2}
        self.config_path = self.root / "cluster.json"
        self.config_path.write_text(json.dumps(self.raw))
        self.cfg = ClusterConfig.load(self.config_path)
        self.store = ClusterStore(dsn, "synthetic", policy_sha256=self.cfg.policy_sha256)
        self.store.initialize(self.cfg)
        self.nodes, self.node_env = {}, {}
        for label, repo in (("a", self.repo_a), ("b", self.repo_b)):
            nid = "node-" + label
            self.node_env[nid] = {"ATO_HOME": str(self.root / nid), "CODEX_HOME": str(self.root / (nid + "-codex"))}
            cfg_path = self.root / (nid + ".json")
            cfg_path.write_text(json.dumps({"cluster_id": "synthetic", "node_id": nid, "dsn_env": "ATO_CLUSTER_DSN",
                "token_env": "ATO_CLUSTER_NODE_" + label.upper(), "repositories": {"repo": str(repo)},
                "capacity": 2, "allowed_hosts": ["testserver"]}))
            cfg = NodeConfig.load(cfg_path)
            with patch.dict(os.environ, self.node_env[nid]):
                self.nodes[nid] = NodeService(cfg)
                self.nodes[nid].heartbeat()
        self.transport = DirectTransport(self)
        self.service = ClusterService(self.cfg, store=self.store, client=self.transport)
        self.bot, self.human = self.cfg.principals["bot"], self.cfg.principals["human"]
        self.scheduler = Scheduler(self.cfg, store=self.store, client=self.transport)

    def spec(self):
        return {"schema_version": 1, "repo": "repo", "base_ref": self.base,
                "worker_contract": {"objective": "Synthetic cluster task", "scope": "app.py", "authorization": "Isolated fixture only",
                                    "timeout_seconds": 60, "acceptance": [{"id": "manual", "kind": "manual", "description": "Fixture"}]}}

    def call(self, operation, args=None, principal=None, origin="api", service=None):
        return (service or self.service).call(principal or self.bot, operation, args or {}, origin=origin)

    def submit(self, key="submit-1", node="node-a", spec=None):
        result = self.call("submit", {"node": node, "repo": "repo", "spec": spec or self.spec(), "request_id": key})
        self.assertTrue(result["ok"], result)
        return result["data"]

    def claim(self, owner="synthetic-controller"):
        task = self.store.claim(owner, 60)
        self.assertIsNotNone(task)
        return {"task_id": task["task_id"], "owner_id": owner, "epoch": task["epoch"]}

    def apply(self, receipt, control=None):
        control = control or self.claim()
        task = self.store.get(receipt["task_id"])
        return self.transport.call(task["node_id"], "apply", {**control, "command_id": receipt["command_id"]})
