"""Adapter outcome regressions using synthetic subprocess results only."""
import json
import os
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch

from ato.adapters import agy, claude, codex, cursor, pi, sandbox
from ato.adapters.base import ReviewRequest, WorkerRequest, record_worker_output


class AdapterBoilerplateTests(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(TemporaryDirectory(prefix="ato-adapter-"))).resolve()
        self.worktree = self.root / "worktree"
        self.worktree.mkdir()
        private_tmp = self.root / "tmp"
        private_tmp.mkdir()
        self.enterContext(patch.dict(os.environ, {
            "HOME": str(self.root), "ATO_HOME": str(self.root / "ato"),
            "CODEX_HOME": str(self.root / "codex"),
        }, clear=True))
        self.enterContext(patch.object(sandbox, "PRIVATE_TMP", private_tmp))
        self.enterContext(patch.object(sandbox, "backend_status", return_value=sandbox.SandboxStatus("seatbelt")))
        self.enterContext(patch("ato.config.resolve_executable", return_value=str(self.root / "synthetic-cli")))
        # A fixture failure must never fall through to a real subprocess/provider.
        for launcher in (codex, sandbox):
            self.enterContext(patch.object(launcher, "run_bounded_subprocess",
                                          side_effect=AssertionError("No real provider calls")))

    def test_workers_retain_streams_before_reporting_timeout_auth_or_protocol_failure(self):
        for adapter in (codex, claude, pi):
            for code, stderr, status, blocker in (
                    ("TIMEOUT", b"synthetic timeout", "blocked", "TIMEOUT"),
                    ("STOPPED", b"synthetic stop", "blocked", "STOPPED"),
                    ("PROCESS_ERROR", b"not logged in; No API key found", "blocked", "AUTH_BLOCKED"),
                    ("OK", b"synthetic stderr", "failed", None)):
                with self.subTest(adapter=adapter.__name__, code=code):
                    runtime = self.root / adapter.__name__ / code
                    req = WorkerRequest("task-" + "1" * 32, adapter.__name__.split(".")[-1],
                                        self.worktree, runtime, "Synthetic task")
                    stdout = b"malformed result\xff"
                    rc = 0 if code == "OK" else -1
                    with patch.object(codex if adapter is codex else sandbox, "run_bounded_subprocess", return_value=(rc, stdout, stderr, code)):
                        result = adapter.run_worker(req)
                    self.assertEqual(result.status, status)
                    if blocker is not None:
                        self.assertEqual(result.blocker, blocker)
                    self.assertEqual(result.raw_exit, rc)
                    self.assertTrue((runtime / "tmp").is_dir())
                    self.assertEqual((runtime / "stdout.jsonl").read_bytes(), stdout)
                    self.assertEqual((runtime / "stderr.log").read_bytes(), stderr)

    def test_worker_stream_redaction_preserves_other_bytes(self):
        runtime = self.root / "redaction"
        runtime.mkdir()
        req = WorkerRequest("task-fixture", "codex", self.worktree, runtime, "Synthetic task")
        secret = "synthetic-worker-secret-123"
        with patch.dict(os.environ, {"ATO_TEST_API_KEY": secret}):
            record_worker_output(req, b"\xff" + secret.encode() + b"\x00\r\n",
                                 b"\xfe" + secret.encode() + b"\r")
        self.assertEqual((runtime / "stdout.jsonl").read_bytes(), b"\xff[redacted]\x00\r\n")
        self.assertEqual((runtime / "stderr.log").read_bytes(), b"\xfe[redacted]\r")

    def test_successful_workers_keep_vendor_envelope_parsing_and_default_sandbox(self):
        output = {"status": "completed", "summary": "Synthetic completion", "blocker": "", "next_step": ""}
        streams = {
            codex: b'{"type":"thread.started","thread_id":"synthetic"}\n',
            claude: json.dumps({"type": "result", "structured_output": output, "session_id": "synthetic"}).encode(),
            pi: (json.dumps({"type": "message_end", "message": {"role": "assistant", "stopReason": "stop",
                           "content": [{"type": "text", "text": json.dumps(output)}]}}) + '\n' +
                 json.dumps({"type": "agent_end"})).encode(),
        }
        for adapter, stdout in streams.items():
            with self.subTest(adapter=adapter.__name__):
                req = WorkerRequest("task-" + "2" * 32, adapter.__name__.split(".")[-1],
                                    self.worktree, self.root / adapter.__name__ / "success", "Synthetic task")
                def respond(argv, **kwargs):
                    self.assertTrue((req.runtime_dir / "tmp").is_dir())
                    self.assertEqual(kwargs["env"]["TMPDIR"], str(req.runtime_dir / "tmp"))
                    if adapter is codex:
                        (req.runtime_dir / "worker-result.json").write_text(json.dumps(output))
                        self.assertEqual(argv[argv.index("--sandbox") + 1], "workspace-write")
                        self.assertIn('approval_policy="never"', argv)
                    else:
                        self.assertIn("(allow file-write*", (req.runtime_dir / "sandbox.sb").read_text())
                    return 0, stdout, b"diagnostic", "OK"
                with patch.object(codex if adapter is codex else sandbox, "run_bounded_subprocess", side_effect=respond):
                    result = adapter.run_worker(req)
                self.assertEqual((result.status, result.summary, result.raw_exit), ("completed", output["summary"], 0))
                self.assertEqual((req.runtime_dir / "stdout.jsonl").read_bytes(), stdout)

    def test_review_runtime_keeps_private_redaction_and_readonly_argv(self):
        secret = "synthetic-review-secret-123456789"
        with patch.dict(os.environ, {"ATO_TEST_API_KEY": secret}):
            for adapter in (codex, claude, agy):
                with self.subTest(adapter=adapter.__name__):
                    runtime = self.root / adapter.__name__ / "review"
                    req = ReviewRequest("task-" + "3" * 32, adapter.__name__.split(".")[-1],
                                        self.worktree, runtime, "Synthetic review", member_id="member")
                    with patch.object(codex if adapter is codex else sandbox, "run_bounded_subprocess",
                                      return_value=(-1, secret.encode(), b"timeout", "TIMEOUT")) as run:
                        result = adapter.run_review(req)
                    self.assertFalse(result.ok)
                    self.assertEqual(result.code, "TIMEOUT")
                    self.assertTrue((runtime / "tmp").is_dir())
                    self.assertEqual((runtime / "stdout.log").read_text(), "[redacted]")
                    self.assertEqual((runtime / "stdout.log").stat().st_mode & 0o777, 0o600)
                    self.assertFalse((runtime / "stdout.jsonl").exists())
                    argv = run.call_args.args[0]
                    if adapter is codex:
                        self.assertEqual(argv[argv.index("--sandbox") + 1], "read-only")
                    else:
                        self.assertIn('(deny file-write* (subpath', (runtime / "review.sb").read_text())

    def test_cursor_keeps_its_distinct_leakage_retention(self):
        secret = "synthetic-cursor-secret-123456789"
        output = {"status": "completed", "summary": secret, "blocker": "", "next_step": ""}
        runtime = self.root / "cursor"
        req = WorkerRequest("task-" + "4" * 32, "cursor", self.worktree, runtime, "Synthetic task")
        with patch.dict(os.environ, {"ATO_TEST_API_KEY": secret}), patch.object(
                sandbox, "run_bounded_subprocess", return_value=(0, json.dumps(output).encode(), b"diagnostic", "OK")):
            result = cursor.run_worker(req)
        self.assertEqual((result.status, result.blocker), ("failed", "SECRET_IN_WORKER_OUTPUT"))
        self.assertTrue((runtime / "tmp").is_dir())
        for filename in ("stdout.jsonl", "stderr.log"):
            self.assertEqual((runtime / filename).read_bytes(), b"[REDACTED]\n")
