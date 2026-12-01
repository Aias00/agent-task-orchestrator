"""Tests for Codex worker/reviewer argv (P0-3), session lookup/queue delivery, and adapter profiles."""
from __future__ import annotations

import json
import os
from pathlib import Path
import sqlite3
import stat
import sys
from tempfile import TemporaryDirectory
import tomllib
import unittest
from unittest.mock import patch

from ato import codex_notify
from ato.adapters import base, codex
from ato.adapters.base import WorkerRequest
from ato.adapters.codex_network import worker_network


class CodexAndAdaptersTests(unittest.TestCase):
    @unittest.skipUnless(sys.platform == "darwin", "macOS worker socket policy")
    def test_socket_policy_is_scoped_to_an_opted_in_workspace_worker(self):
        with TemporaryDirectory() as root:
            p = Path(root).resolve()
            req = WorkerRequest("task", "codex", p, p, "test")
            with patch("ato.config.load_settings", return_value={"codex_worker_local_socket_dirs": []}):
                with worker_network(req) as (argv, tmp):
                    self.assertTrue(tmp.is_dir())
                    self.assertLess(len(os.fsencode(tmp / "probe.sock")), 104)
                    setting = next(arg for arg in argv if arg.startswith("features.network_proxy="))
                    proxy = tomllib.loads(setting)["features"]["network_proxy"]
                    self.assertTrue(proxy["enabled"] and proxy["allow_local_binding"])
                    self.assertFalse(proxy["allow_upstream_proxy"])
                    self.assertEqual(proxy["unix_sockets"], {str(tmp): "allow", str(p): "allow"})
                self.assertFalse(tmp.exists())
                for sandbox, permissions in [("read-only", None), ("workspace-write", {"network_access": False}),
                                             ("workspace-write", {"network_access": True})]:
                    req = WorkerRequest("task", "codex", p, p, "test", sandbox=sandbox, permissions=permissions)
                    with worker_network(req) as policy:
                        self.assertEqual(policy, ([], p / "tmp"))

    def test_worker_build_root_is_private_and_respects_frozen_network_denial(self):
        with TemporaryDirectory() as root:
            path = Path(root).resolve()
            req = WorkerRequest("task", "codex", path, path, "test",
                                permissions={"network_access": False})
            settings = {"codex_worker_build_root": str(path), "codex_worker_local_socket_dirs": []}
            with patch("ato.config.load_settings", return_value=settings):
                with worker_network(req) as (argv, tmp):
                    self.assertEqual(tmp.parent, path)
                    self.assertEqual(stat.S_IMODE(tmp.stat().st_mode), 0o700)
                    for key, value in (("TMPDIR", tmp), ("GOTMPDIR", tmp),
                                       ("GOCACHE", tmp / "go-build"), ("GOMODCACHE", tmp / "go-mod")):
                        self.assertIn(f"shell_environment_policy.set.{key}={json.dumps(str(value))}", argv)
                    self.assertFalse(any("network_access" in arg or "network_proxy" in arg for arg in argv))
                self.assertFalse(tmp.exists())

    def test_p0_3_codex_worker_preserves_workspace_write_and_approval_defaults(self):
        with TemporaryDirectory() as tmp:
            p = Path(tmp).resolve()
            # AGY / plain CLI submission (empty controller_args): keeps workspace-write & approval_policy=never.
            req = WorkerRequest(
                task_id="task-" + "1" * 32, kind="codex", worktree=p, runtime_dir=p, prompt="hi",
                sandbox="workspace-write", model="gpt-5", permissions={"network_access": False},
                controller_args=(),
            )
            argv = codex.build_worker_argv("/usr/bin/codex", req, p / "schema.json", p / "out.json")
            self.assertIn("--sandbox", argv)
            self.assertEqual(argv[argv.index("--sandbox") + 1], "workspace-write")
            self.assertIn('approval_policy="never"', argv)
            self.assertIn("--model", argv)
            self.assertIn('sandbox_workspace_write.network_access=false', argv)

            for mode in ("workspace-write", "read-only"):
                with self.subTest(mode=mode):
                    req_override = WorkerRequest(
                        task_id="task-" + "1" * 32, kind="codex", worktree=p, runtime_dir=p, prompt="hi",
                        sandbox=mode, permissions={"network_access": False, "writable_roots": []},
                        controller_args=("--sandbox", "danger-full-access", "-c", 'approval_policy="on-request"',
                                         "-c", 'sandbox_mode="danger-full-access"',
                                         "-c", 'sandbox_workspace_write.network_access=true',
                                         "-c", 'sandbox_workspace_write.writable_roots=["/"]',
                                         "--dangerously-bypass-approvals-and-sandbox", "-c", 'model="o3"'),
                    )
                    argv2 = codex.build_worker_argv("/usr/bin/codex", req_override, p / "schema.json", p / "out.json")
                    self.assertEqual(argv2.count("--sandbox"), 1)
                    self.assertEqual(argv2[argv2.index("--sandbox") + 1], mode)
                    self.assertIn('model="o3"', argv2)
                    self.assertIn('approval_policy="never"', argv2)
                    self.assertNotIn('approval_policy="on-request"', argv2)
                    self.assertNotIn("danger-full-access", " ".join(argv2))
                    self.assertNotIn("--dangerously-bypass-approvals-and-sandbox", argv2)
                    self.assertNotIn("sandbox_workspace_write.network_access=true", argv2)
                    if mode == "workspace-write":
                        self.assertIn("sandbox_workspace_write.network_access=false", argv2)
                        self.assertIn("sandbox_workspace_write.writable_roots=[]", argv2)

    def test_codex_session_lookup_config_extraction_and_queue_receipt(self):
        with TemporaryDirectory() as tmp:
            home = Path(tmp).resolve()
            tid = "11111111-2222-3333-4444-555555555555"
            rollout = home / "rollout.jsonl"
            rollout.write_text(
                json.dumps({"type": "session_meta", "payload": {"id": tid}}) + "\n"
                + json.dumps({
                    "type": "turn_context",
                    "payload": {
                        "model": "o4-mini",
                        "effort": "high",
                        "approval_policy": "never",
                        "sandbox_policy": {"type": "workspace-write", "network_access": False},
                    },
                }) + "\n",
                encoding="utf-8",
            )
            db = home / "state_1.sqlite"
            with sqlite3.connect(db) as con:
                con.execute("CREATE TABLE threads(id TEXT PRIMARY KEY, rollout_path TEXT)")
                con.execute("INSERT INTO threads VALUES (?, ?)", (tid, str(rollout)))

            self.assertEqual(codex_notify.session_path(home, tid), str(rollout.resolve()))
            args = codex_notify.worker_config_args(home, tid)
            self.assertEqual(args, ["-c", 'model="o4-mini"', "-c", 'model_reasoning_effort="high"'])
            self.assertEqual(codex_notify.worker_config_args(home, tid, inherit_model=False), [])

            # Synthetic `codex queue` binary returning exact receipt
            fake_bin = home / "fake-codex"
            receipt = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
            fake_bin.write_text(f"#!/bin/sh\necho 'Queued message {receipt} for thread {tid}.'\n", encoding="utf-8")
            os.chmod(fake_bin, stat.S_IRWXU)
            ok, got_receipt, err = codex_notify.send_queue_notice(home, tid, "hello", queue_bin=str(fake_bin))
            self.assertTrue(ok)
            self.assertEqual(got_receipt, receipt)
            self.assertEqual(err, "")

    def test_sandbox_profiles_secrets_and_doctor(self):
        with TemporaryDirectory() as tmp:
            base_dir = Path(tmp).resolve()
            wt = base_dir / "wt"
            rt = base_dir / "rt"
            wt.mkdir()
            rt.mkdir()
            prof = base.worker_sandbox_profile(wt, rt, "workspace-write")
            self.assertIn("(deny file-write*)", prof)
            self.assertIn(".git", prof)
            ro = base.readonly_sandbox_profile(rt, wt)
            self.assertIn(f'(deny file-write* (subpath "{wt}"))', ro)

            secrets = base.secret_values({"MY_API_KEY": "super-secret-value-99", "NORMAL": "hello"})
            self.assertTrue(base.has_secret({"text": "leaked super-secret-value-99"}, secrets))
            self.assertFalse(base.has_secret({"text": "clean"}, secrets))

            doc = base.doctor_all(probe_versions=False)
            self.assertEqual(set(doc["reviewer_kinds"]), {"codex", "claude", "agy", "codex_acpx"})
            self.assertIn("pi", doc["worker"])
            self.assertNotIn("acp_pi", doc["worker"])

    def test_run_bounded_subprocess_handles_large_stdout_stderr_without_pipe_deadlock(self):
        import sys
        with TemporaryDirectory() as tmp:
            for pipe_io in (False, True):
                with self.subTest(pipe_io=pipe_io):
                    rc, out, err, code = base.run_bounded_subprocess(
                        [sys.executable, "-c",
                         "import sys; sys.stdout.write('A' * 262144); "
                         "assert len(sys.stdin.read()) == 262144; sys.stderr.write('B' * 262144)"],
                        cwd=Path(tmp), env=dict(os.environ), timeout=10, prompt="P" * 262144, pipe_io=pipe_io,
                    )
                    self.assertEqual((rc, code), (0, "OK"))
                    self.assertEqual(out, b"A" * 262144)
                    self.assertEqual(err, b"B" * 262144)

    def test_outer_capabilities_distinguish_roles_modes_and_network_on_protocol_one(self):
        from ato.adapters import sandbox
        from ato.cluster.node import capabilities, require_node_adapter
        from ato.spec import TaskError

        def probe(mode, *, network=True):
            if mode == "workspace-write":
                return sandbox.SandboxStatus("synthetic", "workspace denied by the host")
            return sandbox.SandboxStatus("synthetic", "" if network else "network isolation unavailable")

        with patch("ato.config.resolve_executable", side_effect=lambda kind: None if kind == "pi" else "/fixture"), \
                patch("ato.adapters.acpx.host_configuration", return_value=None), \
                patch.object(sandbox, "backend_status", side_effect=probe) as inspect:
            doc = base.doctor_all()
            self.assertEqual(inspect.call_count, 4)
            facts = capabilities()
        self.assertTrue(doc["worker"]["cursor"]["available"])
        self.assertFalse(facts["cli_available"]["workers"]["pi"])
        self.assertTrue(doc["worker"]["pi"]["modes"]["read-only"]["sandbox_available"])
        self.assertFalse(doc["worker"]["pi"]["modes"]["read-only"]["available"])
        require_node_adapter(facts, "workers", "cursor", "read-only")
        require_node_adapter(facts, "reviewers", "agy", "read-only")
        require_node_adapter(facts, "workers", "codex", "workspace-write")
        for mode, network, reason in (("workspace-write", True, "workspace denied"),
                                      ("read-only", False, "network isolation unavailable")):
            with self.subTest(mode=mode), self.assertRaisesRegex(TaskError, reason):
                require_node_adapter(facts, "workers", "cursor", mode, network=network)
        require_node_adapter({"workers": {"cursor": True}}, "workers", "cursor", "workspace-write")


if __name__ == "__main__":
    unittest.main()
