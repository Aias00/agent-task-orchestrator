"""Offline DSH routing and protocol tests. All DSH/provider effects are synthetic."""
import json
import os
from pathlib import Path
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from ato import config
from ato.adapters.base import WorkerRequest, get_worker_runner, run_bounded_subprocess
from ato.adapters.dsh import DSH_VERSION, ResultStream, _run, _settings, _versions, doctor, run_worker
from ato.adapters.sandbox import SandboxStatus
from ato.cluster.workflow_spec import local_document, worker_capability
from ato.executor import _worker_launch_options
from ato.task_contract import task_spec_schema
from ato.spec import TaskError


FIXTURE = Path(__file__).resolve().parent / "fixtures" / "dsh_stream.py"
KEY = "offline-example-provider-value"
FINGERPRINT = "a" * 64
VERSIONS = {"version": DSH_VERSION, "headless_version": DSH_VERSION, "base_version": DSH_VERSION,
            "node_version": "24.9.0", "fingerprint": FINGERPRINT}
COMPLETED = {"status": "completed", "summary": "fixture", "blocker": "", "next_step": ""}


class DshWorkerTests(unittest.TestCase):
    def setUp(self):
        directory = Path(tempfile.gettempdir()).resolve()
        # Linux hides host /tmp and /run, so the installed CLI must be outside them.
        if sys.platform == "linux" and (directory.is_relative_to("/tmp") or directory.is_relative_to("/run")):
            directory = Path("/var/tmp")
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory(dir=directory))).resolve()
        self.worktree = self.root / "worktree"
        self.runtime = self.root / "runtime"
        self.worktree.mkdir()
        self.runtime.mkdir()
        self.enterContext(patch.dict(os.environ, {"ATO_HOME": str(self.root / "ato"),
                                                  "CODEX_HOME": str(self.root / "codex"),
                                                  "ATO_DSH_PROVIDER_TEST_KEY": KEY}, clear=True))
        self.executable = self.root / "bin.js"
        self.executable.touch()
        self.node = self.root / "node"
        self.node.touch(mode=0o700)
        self.raw = {"executable": str(self.executable), "node": str(self.node),
                    "models": {"flash": {"provider": "deepseek-official", "model": "deepseek-flash"},
                               "pro": {"provider": "deepseek-official", "model": "deepseek-v4-pro"}},
                    "api_key_env": "ATO_DSH_PROVIDER_TEST_KEY", "default_model": "flash",
                    "verified_modes": {"workspace-write": FINGERPRINT}}
        config.save_settings({"dsh_worker": self.raw})
        self.settings = _settings()

    def launch_fixture(self, mode, **options):
        stream = ResultStream()
        proc = run_bounded_subprocess([sys.executable, str(FIXTURE), mode], cwd=self.worktree,
                                      env={}, prompt="task", stdout_lines=stream.lines, stderr_limit=128, **options)
        return stream, proc

    def test_stream_drains_over_eight_mib_of_stdout_and_stderr(self):
        stream, process = self.launch_fixture("long", timeout=10)
        self.assertEqual(process, (0, b"", b"e" * 128, "OK"))
        self.assertEqual(stream.failure(), "")
        self.assertEqual(stream.session_id, "session-fixture")
        self.assertEqual(stream.result(), COMPLETED)

    def test_rejects_spoof_and_invalid_streams(self):
        for mode, issue in (
            ("spoof", "DSH_MISSING_FINAL"), ("mismatch", "DSH_SESSION_MISMATCH"),
            ("duplicate", "DSH_DUPLICATE_FINAL"), ("partial", "DSH_OUTPUT_TRUNCATED"),
            ("large-line", "DSH_OUTPUT_TRUNCATED"), ("after", "DSH_EVENT_AFTER_FINAL"),
        ):
            with self.subTest(mode=mode):
                stream, _ = self.launch_fixture(mode)
                self.assertEqual(stream.failure(), issue)

    def test_stop_and_timeout_clear_tracked_child(self):
        for outcome in ("STOPPED", "TIMEOUT"):
            with self.subTest(outcome=outcome):
                children = []
                _, result = self.launch_fixture("wait", timeout=0.2,
                    stop_check=lambda: bool(children) and outcome == "STOPPED",
                    on_child=lambda *args: children.append(args))
                self.assertEqual(result[-1], outcome)
                self.assertIsInstance(children[0][0], int)
                self.assertEqual(children[-1], (None, None))

    def worker(self, fixture, raw=COMPLETED, *, outcome=None):
        def fake(req, argv, env, *, prompt, stdout_lines, dsh_overlay):
            self.assertEqual(argv, [str(self.node), str(self.executable), "--profile", "headless", "--patch", str(dsh_overlay),
                                    "--json", "--permission-mode", "workspace-write", "--approval-policy", "never", "-"])
            self.assertEqual(req.worktree, self.worktree)
            self.assertIn("additionalProperties", prompt)
            self.assertEqual(list(Path(env["DSH_HOME"]).iterdir()), [])
            self.assertEqual(env["ATO_DSH_PROVIDER_TEST_KEY"], KEY)
            self.assertNotIn("ATO_HOME", env)
            overlay = {item["id"]: item for item in json.loads(dsh_overlay.read_bytes())}
            self.assertTrue(overlay["tool-agent-team"]["disabled"])
            self.assertTrue(overlay["tool-subagent"]["disabled"])
            self.assertTrue(overlay["tool-bash"]["disabled"])
            self.assertNotIn("bash-sandbox", overlay)
            self.assertEqual(overlay["permission"]["config"]["defaultPreset"], req.sandbox)
            self.assertEqual(overlay["agent-default-model"]["config"], self.raw["models"]["pro"])
            self.assertNotIn(KEY, dsh_overlay.read_text())
            if fixture == "nonzero":
                rc, stdout, stderr, code = run_bounded_subprocess([sys.executable, str(FIXTURE), "nonzero"],
                    cwd=req.worktree, env={}, prompt="task", stdout_lines=stdout_lines)
                return rc, stdout, stderr, code
            events = [
                {"type": "session", "sessionId": "session-fixture"},
                {"type": "final", "sessionId": "session-fixture", "reason": {"kind": "completed"},
                 "text": raw if isinstance(raw, str) else json.dumps(raw)},
            ]
            for event in events:
                stdout_lines.feed(json.dumps(event).encode() + b"\n")
            if outcome == "CLEANUP_BLOCKED":
                raise TaskError(outcome)
            return ((-1 if outcome else 0), b"", b"", outcome or "OK")

        req = WorkerRequest("task-fixture", "dsh", self.worktree, self.runtime, "task", model="pro")
        with patch("ato.adapters.dsh.run_sandboxed", side_effect=fake):
            return _run(req, self.settings, self.settings.models["pro"], KEY)

    def test_only_full_final_result_used_and_metadata_present(self):
        for status in ("completed", "blocked", "needs_input"):
            result = self.worker("ok", {**COMPLETED, "status": status})
            self.assertEqual(result.status, status)
            self.assertEqual(result.metadata, {"version": DSH_VERSION, "model": "deepseek-v4-pro",
                                               "provider": "deepseek-official", "session_id": "session-fixture",
                                               "terminal_kind": "completed", "result": {**COMPLETED, "status": status}})
        for invalid in ('```json\n{}\n```', '{"status":"completed","status":"blocked"}',
                        {**COMPLETED, "summary": ""}, {**COMPLETED, "extra": True}):
            with self.subTest(invalid=invalid):
                self.assertEqual(self.worker("ok", invalid).blocker, "DSH_INVALID_FINAL_RESULT")
        self.assertEqual(self.worker("ok", {**COMPLETED, "summary": KEY}).blocker, "DSH_RESULT_CREDENTIAL")
        self.assertEqual(list(self.runtime.iterdir()), [])

    def test_process_outcomes_override_a_valid_final(self):
        self.assertEqual(self.worker("nonzero").blocker, "PROCESS_ERROR")
        for outcome in ("STOPPED", "TIMEOUT"):
            self.assertEqual(self.worker("ok", outcome=outcome).blocker, outcome)
        with self.assertRaisesRegex(TaskError, "cleanup"):
            self.worker("ok", outcome="CLEANUP_BLOCKED")

    def test_versions_reject_old_cli_or_mixed_headless(self):
        packages = [{"version": DSH_VERSION, "file": "/unused"}] * 2
        for cli, headless in (("0.2.1-rc.2", DSH_VERSION), (DSH_VERSION, "0.2.1-rc.2")):
            with self.subTest(cli=cli, headless=headless):
                data = {"node": "24.9.0", "packages": [{**packages[0], "version": headless}, packages[1]]}
                outputs = [(0, json.dumps(data).encode(), b"", "OK"), (0, cli.encode(), b"", "OK")]
                with patch("ato.adapters.dsh.run_bounded_subprocess", side_effect=outputs):
                    result = _versions(self.settings)
                self.assertEqual((result["version"], result["headless_version"]), (cli, headless))
                self.assertIsNone(result["fingerprint"])

    def test_doctor_and_cluster_admit_only_verified_modes_and_registered_models(self):
        with patch("ato.adapters.dsh._versions", return_value=VERSIONS) as versions, \
                patch("ato.adapters.dsh.sandbox_status", return_value=SandboxStatus("fixture")), \
                patch("ato.adapters.dsh._provider_probe") as provider:
            self.assertIsNone(doctor(probe=False)["protocol_compatible"])
            versions.assert_not_called()
            report = doctor(probe=True)
            provider.assert_not_called()
        self.assertTrue(report["modes"]["workspace-write"]["available"])
        self.assertFalse(report["modes"]["read-only"]["available"])
        self.assertEqual(report["provider_probe"]["status"], "not_run")
        facts = {"dsh_worker": report, "adapter_modes": {"workers": {"dsh": report["modes"]}}}
        contract = {"agent": {"kind": "dsh"}, "sandbox": "workspace-write"}
        worker_capability({"worker_contract": contract}, facts)
        worker_capability({"worker_contract": {**contract, "model": "pro"}}, facts)
        worker_capability({"worker_contract": {**contract, "model": "old",
                          "agent": {"kind": "dsh", "model": "pro"}}}, facts)
        for rejected in ({"model": "unregistered"}, {"sandbox": "read-only"},
                         {"permissions": {"network_access": False}}):
            with self.subTest(rejected=rejected), self.assertRaises(TaskError) as error:
                worker_capability({"worker_contract": {**contract, **rejected}}, facts)
            self.assertEqual(error.exception.code, "UNSUPPORTED_CAPABILITY")
        with self.assertRaises(TaskError):
            worker_capability({"worker_contract": contract}, {"workers": {"dsh": True}})

    def test_dispatch_and_static_worker_schema(self):
        self.assertIs(get_worker_runner("dsh"), run_worker)
        self.assertEqual(_worker_launch_options({"origin_kind": "codex", "origin_session_id": "legacy"}, "dsh", None),
                         (None, ()))
        schema = task_spec_schema()
        agent = schema["properties"]["worker_contract"]["properties"]["agent"]
        self.assertIn("dsh", agent["properties"]["kind"]["enum"])

    def test_mixed_workflow_admits_each_worker_at_its_own_site(self):
        base = "a" * 40
        raw = {"base_ref": base, "integration_node_id": "alpha", "final_node_id": "beta",
               "children": [{"child_key": "first", "execution_node_id": "alpha"},
                            {"child_key": "second", "execution_node_id": "beta"}]}
        entries = [{"id": name, "spec": {"worker_contract": {"agent": {"kind": kind}, "sandbox": "workspace-write"}}}
                   for name, kind in (("first", "dsh"), ("second", "codex"))]
        doc = {"base_commit": base, "nodes": entries, "parent": {}}
        compatible = {**VERSIONS, "protocol_compatible": True, "default_model": "flash", "models": self.raw["models"]}
        sites = {"alpha": {"dsh_worker": compatible, "adapter_modes": {"workers": {"dsh": {
            "workspace-write": {"available": True},
        }}}}, "beta": {"workers": {"codex": True}}}
        with patch("ato.cluster.workflow_spec.normalize", return_value=doc):
            for name, facts in sites.items():
                node = Mock(config=SimpleNamespace(node_id=name))
                node._repo.return_value = SimpleNamespace(root="/synthetic", key="fixture")
                node.capabilities.return_value = facts
                self.assertEqual(local_document(node, "demo", raw)["document"], doc)
            node.config.node_id = "alpha"
            with self.assertRaises(TaskError):
                local_document(node, "demo", raw)

    def test_provider_secret_is_removed_from_check_and_other_worker_environment(self):
        self.assertEqual(config.without_dsh_credentials({self.raw["api_key_env"]: KEY, "ALIAS": KEY,
                                                         "KEEP": "value"}), {"KEEP": "value"})
