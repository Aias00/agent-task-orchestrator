"""Synthetic regression coverage for the outer sandboxes and review boundaries."""
from dataclasses import replace
import errno
import hashlib
import json
import os
from pathlib import Path
import re
import select
import shutil
import subprocess
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from ato import joint_review, review_package, reviewer
from ato.adapters import agy, base, claude, codex, pi, sandbox


class Batch2SecurityTests(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(TemporaryDirectory())).resolve()
        self.home = self.root / "home"
        self.workspace = self.root / "work-tree + [fixture]"
        self.runtime = self.root / "runtime"
        for directory in (self.home, self.workspace, self.runtime):
            directory.mkdir()
        self.enterContext(patch.dict(os.environ, HOME=str(self.home), ATO_HOME=str(self.root / "state"),
                                     CODEX_HOME=str(self.root / "codex"), PI_CODING_AGENT_DIR=""))
        self.worker = base.WorkerRequest("fixture", "pi", self.workspace, self.runtime, "fixture")
        self.review = base.ReviewRequest("fixture", "agy", self.workspace, self.runtime, "fixture")

    def test_seatbelt_sensitive_ere_and_readonly(self):
        profile = base.worker_sandbox_profile(self.workspace, self.runtime, "workspace-write")
        pattern = json.loads(re.search(r'\(regex ("(?:\\.|[^"\\])*")\)', profile)[1])
        sensitive = (".git", ".claude", ".gemini", ".mcp.json", ".env", ".env.local", ".env.production", ".envrc")
        for name in sensitive:
            with self.subTest(name=name):
                for spelling in (name, name.upper()):
                    path = self.workspace / "nested" / spelling / "config"
                    result = subprocess.run(["grep", "-Eq", pattern], input=f"{path}\n", text=True)
                    self.assertEqual(result.returncode, 0)
        self.assertNotRegex(str(self.workspace / "nested" / ".env-example"), pattern)
        self.assertNotRegex(str(self.workspace.parent / ".claude" / "file"), pattern)
        ro = base.worker_sandbox_profile(self.workspace, self.runtime, "read-only")
        self.assertIn(f'(deny file-write* (subpath "{self.workspace}"))', ro)

    def test_seatbelt_claude_tmp_rejects_symlink_and_wrong_owner(self):
        private_tmp = self.root / "tmp"
        private_tmp.mkdir()
        claude_tmp = private_tmp / f"claude-{os.getuid()}"
        claude_tmp.symlink_to(self.home, target_is_directory=True)
        req = replace(self.worker, kind="claude")
        with patch.object(sandbox, "PRIVATE_TMP", private_tmp), \
                patch.object(sandbox, "sandbox_status", return_value=sandbox.SandboxStatus("seatbelt")), \
                patch.object(sandbox, "run_bounded_subprocess") as launch:
            with self.assertRaisesRegex(sandbox.SandboxUnavailable, "owned"):
                sandbox.run_sandboxed(req, ["/bin/fixture"], {})
            launch.assert_not_called()
            claude_tmp.unlink()
            foreign_uid = os.getuid() + 1
            (private_tmp / f"claude-{foreign_uid}").mkdir()
            with patch.object(sandbox.os, "getuid", return_value=foreign_uid), \
                    self.assertRaisesRegex(sandbox.SandboxUnavailable, "owned"):
                sandbox.run_sandboxed(req, ["/bin/fixture"], {})
            launch.assert_not_called()

    def test_native_paths_cannot_overlap_protected_roots_on_either_host(self):
        gitdir = self.root / "gitdir"
        gitdir.mkdir()
        (self.workspace / ".git").write_text(f"gitdir: {gitdir}\n")
        candidates = (self.workspace / "child", self.runtime, gitdir, self.home / ".cursor",
                      self.root / "state" / "v2" / "child", self.root / "codex")
        for backend in ("seatbelt", "bubblewrap-apparmor"):
            for candidate in candidates:
                with self.subTest(backend=backend, candidate=candidate), \
                        patch.dict(os.environ, PI_CODING_AGENT_DIR=str(candidate)), \
                        patch.object(sandbox, "sandbox_status", return_value=sandbox.SandboxStatus(backend)), \
                        patch.object(sandbox, "run_bounded_subprocess") as launch:
                    with self.assertRaisesRegex(sandbox.SandboxUnavailable, "protected location"):
                        sandbox.run_sandboxed(self.worker, ["/bin/fixture"], {})
                    launch.assert_not_called()

    def test_linux_writable_root_may_itself_be_a_mount(self):
        root = self.root / "mount"
        root.mkdir()
        mounted = f"14 13 0:42 / {root} rw - tmpfs tmpfs rw\n"
        nested = f"15 14 0:43 / {root}/nested rw - tmpfs tmpfs rw\n"
        with patch.object(Path, "read_text", return_value=mounted):
            sandbox._check_writable_sources((root,))
        with patch.object(Path, "read_text", return_value=mounted + nested):
            with self.assertRaisesRegex(sandbox.SandboxUnavailable, "separate mount"):
                sandbox._check_writable_sources((root,))

    def test_linux_translates_aliased_roots_and_removes_launch_files(self):
        alias = self.root / "alias"
        alias.symlink_to(self.root, target_is_directory=True)
        req = replace(self.worker, worktree=alias / self.workspace.name, runtime_dir=alias / self.runtime.name)
        metadata = self.root / "gitdir"
        metadata.mkdir()
        (self.workspace / ".git").write_text("gitdir: ../gitdir\n")
        launch_env = {
            "TMPDIR": str(req.runtime_dir / "tmp"),
            "CTASK_AGENT_REPO": str(req.worktree),
            "JITI_CACHE": str(req.runtime_dir / "jiti"),
        }

        def launch(args, **kwargs):
            self.assertIn(("--tmpfs", "/tmp"), tuple(zip(args, args[1:])))
            self.assertNotIn(("--remount-ro", "/proc"), tuple(zip(args, args[1:])))
            self.assertEqual(args[-2:], ["--session", str(sandbox.RUNTIME / "session.jsonl")])
            self.assertEqual(kwargs["env"]["TMPDIR"], str(sandbox.RUNTIME / "tmp"))
            self.assertEqual(kwargs["env"]["JITI_CACHE"], str(sandbox.RUNTIME / "jiti"))
            self.assertEqual(kwargs["env"]["CTASK_AGENT_REPO"], str(sandbox.WORKSPACE))
            self.assertEqual(len(list(self.runtime.glob("sandbox-data-*"))), 1)
            git_pointer, = self.runtime.glob("sandbox-git-*")
            gitdir = (sandbox.ROOT / "host-tmp" / metadata.relative_to("/tmp")
                      if metadata.is_relative_to("/tmp") else metadata)
            self.assertEqual(git_pointer.read_text(), f"gitdir: {gitdir}\n")
            raise OSError(errno.E2BIG, "synthetic argument limit")

        with patch.object(sandbox, "sandbox_status", return_value=sandbox.SandboxStatus("bubblewrap-apparmor")), \
                patch.object(sandbox, "_check_writable_sources"), \
                patch.object(sandbox, "run_bounded_subprocess", side_effect=launch):
            with self.assertRaises(OSError) as raised:
                sandbox.run_sandboxed(req, ["/bin/fixture", "--session", str(req.runtime_dir / "session.jsonl")], launch_env)
            self.assertEqual(raised.exception.errno, errno.E2BIG)
        self.assertEqual(list(self.runtime.glob("sandbox-*")), [])

    def test_agy_reports_argument_limit_before_or_during_linux_launch(self):
        oversized = replace(self.review, prompt="é" * 65536)
        with patch("ato.config.resolve_executable", return_value="/bin/fixture"), \
                patch.object(sandbox, "sandbox_status", return_value=sandbox.SandboxStatus("bubblewrap-apparmor")), \
                patch.object(sandbox, "_check_writable_sources"), \
                patch.object(sandbox, "run_bounded_subprocess", side_effect=OSError(errno.E2BIG, "too large")) as launch:
            self.assertEqual(agy.run_review(oversized).code, "REVIEW_PROMPT_TOO_LARGE")
            launch.assert_not_called()
            self.assertEqual(agy.run_review(self.review).code, "REVIEW_PROMPT_TOO_LARGE")
            launch.assert_called_once()
        self.assertEqual(list(self.runtime.glob("sandbox-*")), [])

    def test_post_exit_pipe_drain_reads_past_32_chunks(self):
        payload = b"x" * 768 + b'{"verdict": "approve"}\n'
        out_fd, write_fd = os.pipe()
        err_fd, empty_fd = os.pipe()
        os.write(write_fd, payload)
        os.close(write_fd)
        os.close(empty_fd)
        read = os.read
        with os.fdopen(out_fd, "rb") as stdout, os.fdopen(err_fd, "rb") as stderr:
            proc = SimpleNamespace(stdout=stdout, stderr=stderr, stdin=None, returncode=0)
            with patch.object(base.subprocess, "Popen", return_value=proc) as popen, \
                    patch.object(base.os, "read", side_effect=lambda fd, size: read(fd, min(7, size))), \
                    patch.object(base.process, "probe_exited", return_value=True), \
                    patch.object(base, "terminate_popen"):
                result = base.run_bounded_subprocess(["/bin/fixture"], cwd=self.workspace, env={}, prompt="", pipe_io=True)
            self.assertEqual(popen.call_args.kwargs["stdin"], subprocess.PIPE)
        self.assertEqual(result, (0, payload, b"", "OK"))

    def test_review_env_and_worker_errors_scrub_origin_and_secrets(self):
        origin = {key: "controller-session-fixture" for key in base.ORIGIN_ENV}
        for request in (self.review, replace(self.review, member_id="member")):
            self.assertEqual(base.review_environment(request, {**origin, "LANG": "C"}), {"LANG": "C"})
        secret = 'fixture-token-"quoted"'
        escaped = json.dumps(secret)[1:-1]
        token = "ghp_1234567890abcdef1234567890abcdef"
        self.assertTrue(base.has_secret({"value": escaped}, (secret,)))
        self.assertTrue(base.has_secret(token, ()))
        self.assertTrue(base.has_secret("sk-1234567890abcdef1234", ()))
        self.assertTrue(base.has_secret("eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0In0.syntheticSignature", ()))
        diagnostic = f"{escaped} {token} failure".encode()
        for adapter in (codex, claude, pi):
            launcher = "run_bounded_subprocess" if adapter is codex else "run_sandboxed"
            with self.subTest(adapter=adapter), \
                    patch.dict(os.environ, {**origin, "FIXTURE_API_KEY": secret}), \
                    patch("ato.config.resolve_executable", return_value="/bin/fixture"), \
                    patch.object(adapter, launcher, return_value=(1, b"", diagnostic, "PROCESS_ERROR")) as launch:
                result = adapter.run_worker(replace(self.worker, kind=adapter.__name__.split(".")[-1]))
                self.assertEqual(result.blocker, "[redacted] [redacted] failure")
                env = launch.call_args.kwargs.get("env") if adapter is codex else launch.call_args.args[2]
                self.assertTrue(base.ORIGIN_ENV.isdisjoint(env))
                if adapter is not codex:
                    launch.side_effect = OSError(errno.ENOENT, "synthetic")
                    self.assertEqual(adapter.run_worker(self.worker).blocker, "EXECUTABLE_UNAVAILABLE")

    def test_review_prompt_scrubs_all_peer_sections_and_preserves_api_paths(self):
        task = {"id": "fixture", "worktree_path": str(self.workspace), "_cross_review": True}
        spec = {"worker_contract": {"objective": "Review", "scope": "Fixture", "authorization": "Read",
                                    "acceptance": []}}
        package = {"gaps": [], "changed_files": [], "patch": ""}
        endpoints = "/api/v1/tasks /tasks/{id} /health /dev/null"
        host_paths = "/Users/fixture/work /home/fixture/work /var/lib/ato.db /private/cache /tmp/log /Volumes/host"
        value = f"{endpoints} {host_paths} file:///run/secret {self.workspace}/fixture"
        sanitized = joint_review.public(value, task)
        self.assertIn(endpoints, sanitized)
        self.assertEqual(sanitized.count("[host-path]"), 8)
        with patch.dict(os.environ, FIXTURE_API_KEY="local-review-fixture-key"):
            prompt = reviewer.build_review_prompt(
                task, spec, round_num=1, package=package,
                previous_findings=[{"evidence": "/Users/prior/private local-review-fixture-key"}],
                initial_receipts={"peer": {"evidence": "/home/peer/private local-review-fixture-key " + endpoints}},
                format_feedback="file:///runtime/reviewer-error local-review-fixture-key",
            )
        self.assertIn(endpoints, prompt)
        for private in ("local-review-fixture-key", "/Users/prior", "/home/peer", "file:///runtime"):
            self.assertNotIn(private, prompt)

    def test_package_gap_markers_fit_the_render_budget(self):
        package = {
            "gaps": [], "patch": "z" * 1024,
            "changed_files": [{"path": name * length} for name, length in (("é", 60), ("b", 240))],
        }
        for budget in range(0, 500):
            self.assertLessEqual(len(review_package.render(package, budget=budget).encode()), budget)
        rendered = review_package.render(package, budget=250)
        self.assertIn("changed_file_list_limited", rendered)
        self.assertIn("patch_exceeds_inline_budget", rendered)

    def test_acpx_emits_dispatch_receipt_when_result_or_stream_rejects(self):
        node = shutil.which("node")
        self.assertIsNotNone(node)
        bridge = Path(sandbox.__file__).with_name("acpx_bridge.mjs")
        runtime = self.root / "fixture-runtime.mjs"
        runtime.write_text("""
export const createMemorySessionStore = () => ({});
export const createAgentRegistry = () => ({});
export function createAcpRuntime(options) {
    const session = "fixture-session";
    const lifecycle = options.processLifecycle;
    return {
        async ensureSession() {
            await lifecycle.onOwnedProcessStarted({
                launchId: "fixture-launch", pid: 1, processGroupId: 1, birthIdentity: "fixture",
            });
            options.onAcpMessage("outbound", {id: 1, method: "session/new"});
            options.onAcpMessage("inbound", {id: 1, result: {sessionId: session, modes: {
                availableModes: [{id: "read-only"}], currentModeId: "read-only",
            }}});
            return {backendSessionId: session};
        },
        startTurn(input) {
            const ids = {requestId: input.requestId, turnId: "turn", acpxRecordId: "record",
                         backendSessionId: session, rpcRequestId: 2};
            const dispatch = input.beforePromptDispatch({...ids, launchId: "fixture-launch",
                backendSessionIdSha256: "SESSION_SHA"});
            return {
                promptStarted: dispatch,
                async *eventsGenerator() {
                    if (!await dispatch || input.text === "output") throw Error("stream failure");
                    yield {type: "text_delta", tag: "agent_message_chunk", text: "{}"};
                },
                get events() { return this.eventsGenerator(); },
                result: dispatch.then(ok => {
                    if (!ok || input.text === "result") throw Error("turn failure");
                    return {status: "completed", stopReason: "end_turn"};
                }),
                assurance: dispatch.then(ok => ({
                    schemaVersion: 1, delivery: ok ? "finished" : "unsent", identity: ids,
                    transport: "response", turnStatus: "completed",
                    cancellation: {requested: false, notificationWritten: false, acknowledged: false},
                })),
                cancel: async () => {},
            };
        },
        async shutdown() {
            lifecycle.onOwnedProcessCleanup({launchId: "fixture-launch", groupDisposition: "gone", rootExit: 0});
        },
    };
}
""".replace("SESSION_SHA", hashlib.sha256(b"fixture-session").hexdigest()))
        for failed in ("result", "output"):
            with self.subTest(failed=failed), subprocess.Popen(
                [node, str(bridge)], stdin=subprocess.PIPE, stdout=subprocess.PIPE, bufsize=0,
            ) as proc:
                def send(frame):
                    proc.stdin.write(json.dumps(frame).encode() + b"\n")

                def receive():
                    self.assertTrue(select.select([proc.stdout], [], [], 5)[0], "bridge did not emit a frame")
                    return json.loads(proc.stdout.readline())

                try:
                    send({"type": "start", "cwd": str(self.workspace), "runtime": str(runtime),
                          "request_id": "fixture-request", "prompt": failed, "timeout_ms": 1000})
                    for stage in ("launch", "dispatch"):
                        self.assertEqual(receive()["type"], stage)
                        send({"type": "ack", "for": stage, "ok": True})
                    receipt = receive()
                    self.assertEqual((receipt["type"], receipt["delivery"]), ("receipt", "finished"))
                    self.assertEqual(receive()["type"], "cleanup")
                    done = receive()
                    self.assertEqual((done["type"], done["code"]), ("done", "ACPX_REVIEW_FAILED"))
                    self.assertEqual(proc.wait(timeout=5), 0)
                finally:
                    if proc.poll() is None:
                        proc.kill()
