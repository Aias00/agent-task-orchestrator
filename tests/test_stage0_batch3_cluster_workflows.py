"""Offline regressions for cluster transaction boundaries and durable commands."""
import base64
from contextlib import contextmanager, nullcontext
import os
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch
import zlib

from ato import worktree
from ato.cluster import workflow_node, workflow_service
from ato.cluster.artifacts import Artifacts, CHUNK_BYTES
from ato.cluster.journal import NodeJournal
from ato.cluster.node import NodeService
from ato.cluster.scheduler import Scheduler
from ato.cluster.service import ClusterService
from ato.cluster.store import digest
from ato.cluster.transport import NodeClient
from ato.cluster.workflow_backend import ClusterEngine, RemoteBackend
from ato.cluster.workflow_products import BUNDLE_FORMAT, Bundles, verify_pack_size
from ato.cluster.workflow_scheduler import WorkflowScheduler
from ato.spec import EXECUTION_POLICY, TaskError, canonical_json, new_id, result_envelope, sha256_bytes
from test_core_and_store import init_repo


class Transactions:
    def __init__(self):
        self.con = Mock()
        self.active = False

    @contextmanager
    def tx(self):
        if self.active:
            raise AssertionError("Nested authority transaction")
        self.active = True
        try:
            yield self.con
        finally:
            self.active = False


class SchedulerRegressions(unittest.TestCase):
    def test_reconcile_failure_does_not_dispatch_pending_intent(self):
        store = Mock()
        store.claim.return_value = {"task_id": "task", "node_id": "node", "epoch": 1}
        store.get.return_value = {"reserved": True}
        client = Mock()
        client.call.side_effect = TaskError("BUSY")
        scheduler = Scheduler(SimpleNamespace(lease_seconds=60), store=store, client=client, owner_id="controller")
        self.assertTrue(scheduler.tick())
        store.pending.assert_not_called()
        store.unknown.assert_not_called()
        store.unreachable.assert_called_once_with("task", "controller", 1, "BUSY")

    def test_terminal_apply_errors_settle_and_transport_errors_preserve_code(self):
        for code in ("FORBIDDEN", "STALE_REQUEST", "STOPPED", "BUSY"):
            with self.subTest(code=code):
                store = Mock()
                store.claim.return_value = {"task_id": "task", "node_id": "node", "epoch": 1}
                store.pending.return_value = {"command_id": "command", "kind": "resume"}
                client = Mock()
                client.call.side_effect = [EXECUTION_POLICY, TaskError(code)]
                scheduler = Scheduler(SimpleNamespace(lease_seconds=60), store=store, client=client, owner_id="controller")
                self.assertTrue(scheduler.tick())
                settle, other = (store.unknown, store.reject) if code == "BUSY" else (store.reject, store.unknown)
                settle.assert_called_once_with("task", "command", "controller", 1, code)
                other.assert_not_called()

    def test_workflow_claim_filters_idle_rows_and_takes_short_lock(self):
        authority = Transactions()
        authority.con.execute.return_value.fetchone.return_value = {"id": "task", "fence": 1}
        scheduler = WorkflowScheduler(authority, Mock(), "controller", 60)
        scheduler.command = Mock(return_value=None)
        scheduler.engine = Mock()

        def tick(identity, *, return_status):
            self.assertFalse(authority.active)
            self.assertEqual(scheduler.store.context.get()["fence"], 1)
            self.assertEqual(identity, "task")
            self.assertFalse(return_status)

        scheduler.engine.tick.side_effect = tick
        self.assertTrue(scheduler.tick())
        query = authority.con.execute.call_args_list[0].args[0]
        self.assertIn("NOT IN ('completed','stopped','blocked','waiting_input')", query)
        self.assertIn("w.stop_requested AND w.state->>'status' != 'stopped'", query)
        self.assertIn("c.state IN ('pending','executing','unknown')", query)
        self.assertIn("FOR UPDATE SKIP LOCKED", query)
        scheduler.engine.tick.assert_called_once_with("task", return_status=False)
        self.assertIsNone(scheduler.store.context.get())
        authority.con.execute.return_value.fetchone.return_value = None
        self.assertFalse(scheduler.tick())
        scheduler.engine.tick.assert_called_once()

    def test_busy_and_stop_propagation_error_remain_retryable(self):
        for operation, code in (("resume", "BUSY"), ("stop", "NODE_UNAVAILABLE"), ("stop", "FORBIDDEN")):
            with self.subTest(operation=operation, code=code):
                authority = Transactions()
                scheduler = WorkflowScheduler(authority, Mock(), "controller", 60)
                cmd = {"id": "command", "state": "pending", "principal": "bot",
                       "operation": operation, "arguments": {"_control_epoch": 1}}
                policy = {"principals": {"bot": {"scopes": ["control"], "grants": {"n": ["repo"]}}}}
                workflow = {"owner": "bot", "control_epoch": 1, "stop_requested": operation == "stop",
                            "spec": {"repo_alias": "repo", "bindings": {"n": {}}}}
                authority.con.execute.return_value.fetchone.side_effect = [cmd, {"policy": policy}]
                scheduler.store.get = Mock(return_value=workflow)
                scheduler.store.fence = Mock()

                def control(identity):
                    with authority.tx():
                        return {"workflow_id": identity}

                scheduler.store.control = control
                scheduler.engine = Mock()
                scheduler.engine.resume.side_effect = TaskError(code)
                scheduler.engine._propagate_stop.return_value = TaskError(code)
                scheduler.command("task")
                sql, args = authority.con.execute.call_args.args
                self.assertIn("SET state=%s,result=%s", sql)
                self.assertEqual(args[0], "unknown")
                self.assertIn(code, args[1])

    def test_completed_workflow_background_tick_never_reconciles(self):
        store = Mock()
        store.lease.side_effect = lambda identity: nullcontext()
        store.get.return_value = {"state": {"status": "completed", "nodes": {}}, "stop_requested": False}
        engine = ClusterEngine(store, Mock())
        engine.backend.query = Mock(side_effect=TaskError("NODE_UNAVAILABLE"))
        engine.tick("task", return_status=False)
        engine.backend.query.assert_not_called()
        store.save.assert_not_called()


class NodeAndTransferRegressions(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        self.enterContext(patch.dict(os.environ, {"ATO_HOME": str(self.root / "ato"),
                                                  "CODEX_HOME": str(self.root / "codex")}, clear=True))

    def test_apply_releases_authority_during_effect_and_snapshot(self):
        authority = Transactions()
        task_id, cmd_id = new_id("task"), new_id("command")
        config = SimpleNamespace(cluster_id="cluster", node_id="node")
        node = NodeService(config, authority=authority, local_store=Mock(),
                           journal=NodeJournal(self.root / "journal"))
        task = {"task_id": task_id, "control_version": 1, "repo": "repo"}
        body = {"task_id": task_id, "kind": "stop", "version": 1, "payload": {}}
        command = {**body, "digest": digest(body), "state": "pending", "principal": "bot", "command_id": cmd_id}
        authority.fence = Mock(return_value=task)
        authority.command = Mock(return_value=command)
        authority.observe = Mock(side_effect=lambda *_: self.assertTrue(authority.active))
        node._binding = Mock(return_value={"principals": {"bot": {"scopes": ["control"], "grants": {"node": ["repo"]}}}})
        node._local_task = Mock(side_effect=lambda _: self.assertFalse(authority.active))

        def run_effect(*_):
            self.assertFalse(authority.active)
            return result_envelope(data={})

        def snapshot(*_):
            self.assertFalse(authority.active)
            return {"execution": {**EXECUTION_POLICY, "state": "unknown", "verified": False, "run_id": None}}

        node._effect = run_effect
        node.snapshot = snapshot
        reply = node.apply({"task_id": task_id, "command_id": cmd_id, "owner_id": "controller", "epoch": 1})
        self.assertEqual(reply["state"], "acknowledged")
        self.assertEqual(authority.fence.call_count, 2)
        authority.observe.assert_called_once()

    def test_capabilities_probe_is_cached_until_expiry(self):
        cfg = SimpleNamespace(cluster_id="cluster", node_id="node")
        node = NodeService(cfg, authority=Mock(), local_store=Mock(), journal=NodeJournal(self.root / "journal"))
        with patch("ato.cluster.node.capabilities", return_value={"workers": {"codex": True}}) as probe:
            node.capabilities()["workers"]["codex"] = False
            self.assertTrue(node.capabilities()["workers"]["codex"])
            probe.assert_called_once()
            with patch("ato.cluster.node.monotonic", return_value=node._capabilities_until + 1):
                node.capabilities()
            self.assertEqual(probe.call_count, 2)

    def test_prepared_standalone_launch_observes_new_stop(self):
        authority = Transactions()
        task_id, cmd_id = new_id("task"), new_id("command")
        cfg = SimpleNamespace(cluster_id="cluster", node_id="node", worker_environment=dict)
        node = NodeService(cfg, authority=authority, local_store=Mock(), journal=NodeJournal(self.root / "journal"))
        task = {"task_id": task_id, "local_task_id": task_id, "control_version": 1, "desired": "run",
                "repo": "repo", "raw_spec": {}, "spec_sha256": "digest",
                "frozen": {"document": {}, "preview": EXECUTION_POLICY}}
        command = {"command_id": cmd_id, "kind": "submit", "version": 1, "payload": {}}
        authority.fence = Mock(return_value=task)
        node.freeze = Mock(return_value=SimpleNamespace(spec_sha256="digest", document={},
                                                       repository=SimpleNamespace(root=self.root)))

        def prepare(*args, on_prepared, **kwargs):
            self.assertFalse(authority.active)
            task.update(desired="stop", control_version=2)
            on_prepared(new_id("run"))
            self.fail("The fresh fence admitted launch after STOP")

        with patch.object(worktree, "git_run", return_value=(b"", 1)), patch(
                "ato.cluster.node.executor.submit_normalized", side_effect=prepare), self.assertRaises(TaskError) as exc:
            node._effect(task, command, {"owner_id": "controller", "epoch": 1})
        self.assertEqual(exc.exception.code, "STOPPED")
        node.freeze.assert_called_once_with("repo", {}, historical=False)
        authority.fence.assert_called_once()
        self.assertIsNone(node.journal.get(command))

    def test_workflow_rpc_releases_authority_for_reads_and_fences_after_writes(self):
        authority = Transactions()
        task_id = new_id("task")
        node = SimpleNamespace(authority=authority, config=SimpleNamespace(node_id="n"),
                               journal=NodeJournal(self.root / "journal"),
                               _binding=lambda _: {"principals": {"bot": {"scopes": ["control"],
                                                                          "grants": {"n": ["repo"]}}}})
        wf = {"id": new_id("task"), "owner": "bot", "control_epoch": 1,
              "spec": {"repo_alias": "repo", "nodes": [{"id": "a", "node_id": "n"}]},
              "state": {"nodes": {"a": {"task_id": task_id}}}}
        pg = Mock()
        pg.get.return_value = pg.fence.return_value = wf

        def effect(*args, **kwargs):
            self.assertFalse(authority.active)
            return {"ok": True}

        args = {"workflow_id": wf["id"], "name": "a"}
        with patch.object(workflow_node, "PgWorkflowStore", return_value=pg), patch.object(
                workflow_node, "_effect", side_effect=effect):
            self.assertEqual(workflow_node.call(node, "workflow_query", args), {"ok": True})
            pg.fence.assert_not_called()
            self.assertEqual(workflow_node.call(node, "workflow_stop",
                                               {**args, "fence": 1, "owner_id": "controller"}), {"ok": True})
            self.assertEqual(pg.fence.call_count, 2)

    def test_same_node_transfer_has_no_rpcs(self):
        backend = RemoteBackend(Mock(), Mock())
        backend.transfer({}, "b", "a", {"bundle_id": "bundle"}, "node", "node")
        backend.client.call.assert_not_called()

    def test_already_published_bundle_skips_chunks(self):
        backend = RemoteBackend(Mock(), Mock())
        backend.rpc = Mock(return_value={"published": True})
        bundle = {"bundle_id": "id", "manifest": {"commit": "head", "tree": "tree"}}
        self.assertEqual(backend.transfer({}, "b", "a", bundle, "source", "target"),
                         {"bundle_id": "id", "commit": "head", "tree": "tree"})
        backend.rpc.assert_called_once_with({}, "b", "workflow_bundle_status",
                                           {"source": "a", "bundle_id": "id"}, site="target", read=True)

    def test_corrupt_partial_is_replaced_and_valid_bundle_publishes(self):
        repo = init_repo(self.root / "repo")
        base = worktree.git_text(repo, "rev-parse", "HEAD")
        (repo / "new.txt").write_text("new" * 1000)
        worktree.git_run(repo, "add", "new.txt")
        worktree.git_run(repo, "commit", "-m", "fixture", env={**worktree.GIT_ENV, **worktree.RETENTION_IDENTITY})
        commit = worktree.git_text(repo, "rev-parse", "HEAD")
        tree = worktree.git_text(repo, "rev-parse", "HEAD^{tree}")
        source, target = Bundles(self.root / "source"), Bundles(self.root / "target")
        bundle = source.export(repo, {"fixture": True}, commit, tree, base)
        identity, manifest = bundle["bundle_id"], bundle["manifest"]
        part = source.read(identity, 0)
        target.path(identity, ".partial").write_bytes(b"bad prefix")
        target.receive(identity, manifest, 0, part["data"], part["sha256"])
        self.assertEqual(target.publish(repo, identity, manifest)["commit"], commit)
        self.assertFalse(target.path(identity, ".partial").exists())
        target.require_available(repo, identity, manifest)
        source.require_available(repo, identity, manifest, exported=True)

    def test_bare_prerequisite_is_invalid_and_failed_publish_cleans_partial(self):
        repo = init_repo(self.root / "repo")
        base = worktree.git_text(repo, "rev-parse", "HEAD")
        data = b"# v2 git bundle\n-\n\n"
        binding = {"fixture": True}
        manifest = {"format": BUNDLE_FORMAT, "bytes": len(data), "sha256": sha256_bytes(data),
                    "initial_base": base, "commit": "1" * 40, "tree": "2" * 40, "binding": binding,
                    "ref": "refs/ato/bundle-export/" + digest(binding)}
        identity = digest(manifest)
        bundles = Bundles(self.root / "bundles")
        bundles.receive(identity, manifest, 0, base64.b64encode(data).decode(), sha256_bytes(data))
        with self.assertRaises(TaskError) as exc:
            bundles.publish(repo, identity, manifest)
        self.assertEqual(exc.exception.code, "INVALID_EVIDENCE")
        self.assertFalse(bundles.path(identity, ".partial").exists())

    def test_pack_expansion_budget_checks_delta_result_before_git(self):
        delta = b"\x01\x41"  # One-byte base and a declared 65-byte result.
        data = b"PACK\x00\x00\x00\x02\x00\x00\x00\x01" + b"\x72" + b"\x00" * 20
        data += zlib.compress(delta) + b"\x00" * 20
        with patch("ato.cluster.workflow_products.MAX_OBJECT_BYTES", 64), self.assertRaises(TaskError) as exc:
            verify_pack_size(data, 20)
        self.assertEqual(exc.exception.code, "ARTIFACT_TOO_LARGE")

    def test_patch_chunks_reuse_verified_file_and_detect_replacement(self):
        artifacts = Artifacts(self.root / "artifacts")
        task_id = new_id("task")
        patch_bytes = b"x" * CHUNK_BYTES + b"end"
        manifest = canonical_json({"task_id": task_id, "patch_bytes": len(patch_bytes),
                                   "patch_sha256": sha256_bytes(patch_bytes)})
        identity = sha256_bytes(manifest)
        directory = artifacts._dir(task_id)
        path = directory / (identity + ".patch")
        (directory / (identity + ".json")).write_bytes(manifest)
        path.write_bytes(patch_bytes)
        import hashlib
        with patch("ato.cluster.artifacts.hashlib.file_digest", wraps=hashlib.file_digest) as checksum:
            offset = artifacts.read(task_id, identity)["next_offset"]
            second = artifacts.read(task_id, identity, offset)
            self.assertEqual(base64.b64decode(second["data_base64"]), b"end")
            checksum.assert_called_once()
            path.write_bytes(patch_bytes[:-1] + b"!")
            with self.assertRaises(TaskError) as exc:
                artifacts.read(task_id, identity, offset)
            self.assertEqual(exc.exception.code, "INVALID_EVIDENCE")

    def test_patch_chunk_detects_same_size_rewrite_with_unchanged_timestamps(self):
        artifacts = Artifacts(self.root / "artifacts")
        task_id = new_id("task")
        data = b"x" * CHUNK_BYTES + b"end"
        manifest = canonical_json({"task_id": task_id, "patch_bytes": len(data),
                                   "patch_sha256": sha256_bytes(data)})
        identity = sha256_bytes(manifest)
        directory = artifacts._dir(task_id)
        path = directory / (identity + ".patch")
        (directory / (identity + ".json")).write_bytes(manifest)
        path.write_bytes(data)
        original = path.stat()
        fstat = os.fstat

        def unchanged_patch_stat(fd):
            current = fstat(fd)
            if (current.st_dev, current.st_ino) == (original.st_dev, original.st_ino):
                return original
            return current

        offset = CHUNK_BYTES - 1
        with patch("ato.cluster.artifacts.os.fstat", side_effect=unchanged_patch_stat):
            artifacts.read(task_id, identity)
            chunk = artifacts.read(task_id, identity, offset)
            self.assertEqual(base64.b64decode(chunk["data_base64"]), b"xend")
            path.write_bytes(data[:-1] + b"!")
            with self.assertRaises(TaskError) as exc:
                artifacts.read(task_id, identity, offset)
            self.assertEqual(exc.exception.code, "INVALID_EVIDENCE")

    def test_bad_ca_path_is_an_rpc_error(self):
        config = SimpleNamespace(cluster_id="cluster", nodes={"node": {"url": "https://node.invalid",
                                 "token": "synthetic", "ca_file": str(self.root / "absent")}})
        with self.assertRaises(TaskError) as exc:
            NodeClient(config).call("node", "health", {})
        self.assertEqual(exc.exception.code, "NODE_UNAVAILABLE")

    def test_validation_reports_alias_without_remote_bindings(self):
        remote = "/mnt/node/checkout"
        doc = {"order": ["a"], "max_parallel": 1, "base_commit": "a" * 40,
               "bindings": {"n": {"root": remote, "key": remote + "/.git"}}, "capabilities": {"n": {}}}
        with patch.object(workflow_service, "freeze", return_value=doc):
            result = workflow_service.submit(Mock(), Mock(), Mock(), "validate", {"repo": "repo", "spec": {}}, "api")
        self.assertEqual(result["bindings"], {"n": {"repo": "repo"}})

    def test_controller_removes_remote_fields_from_manifest_and_spec(self):
        service = ClusterService(SimpleNamespace(), store=Mock(), client=Mock())
        remote = "/mnt/node/checkout"
        evidence = {"manifest": {"integration": {"worktree_path": remote, "repo_root": remote,
                                                "repo_key": remote + "/.git"}},
                    "spec": {"repo": remote}, "repo": "repo"}
        self.assertNotIn(remote, str(service._public(evidence, redact=True)))
        self.assertEqual(service._public(evidence)["repo"], "repo")
