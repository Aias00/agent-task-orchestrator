"""Isolated repository fixtures for opt-in host Git publication."""
from copy import deepcopy
import json
import os
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import Mock, patch

from ato import executor, host_git, inbox, product, worktree
from ato.adapters.base import ReviewResult, WorkerResult
from ato.spec import TaskError, canonical_json, normalize_spec_document, sha256_bytes
from ato.store import Store
from ato.workflows.spec import normalize as normalize_workflow
from test_core_and_store import init_repo, make_spec
from test_reviewer_and_inbox import _verdict


class HostGitTests(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(TemporaryDirectory())).resolve()
        self.enterContext(patch.dict(os.environ, {"ATO_HOME": str(self.root / "ato"),
                                                  "CODEX_HOME": str(self.root / "codex")}))
        self.repo = init_repo(self.root / "repo")
        self.base = worktree.git_text(self.repo, "rev-parse", "HEAD")
        self.raw = json.loads(make_spec(self.repo, self.root / "spec.json").read_text())
        self.raw["worker_contract"]["timeout_seconds"] = 60
        self.raw["worker_contract"]["acceptance"].append(
            {"id": "manual", "kind": "manual", "description": "Human fixture acceptance"})
        self.store = Store()

    def normalize(self, raw):
        return normalize_spec_document(self.repo, raw, spec_directory=self.root)

    def submit(self, *, enabled=True, worker=None, reviewer=None, origin=("api", None)):
        raw = deepcopy(self.raw)
        if enabled is not None:
            raw["worker_contract"]["commit_on_completion"] = enabled
        if reviewer:
            raw["reviewer"] = {"agent": {"kind": "codex"}, "timeout_seconds": 60}
        return executor.submit_normalized(self.store, self.normalize(raw), foreground=True, origin=origin,
                                          worker_runner=worker or self.deliver, reviewer_runner=reviewer)

    @staticmethod
    def deliver(req):
        (req.worktree / "new.bin").write_bytes(b"\x00approved\xff")
        return WorkerResult(status="completed", summary="Synthetic completion")

    def head(self, status):
        return worktree.git_text(self.repo, "rev-parse", "refs/heads/" + status["product"]["branch"])

    def test_opt_in_is_frozen_and_workflow_roles_reject_it(self):
        legacy = self.normalize(self.raw)
        self.assertNotIn("commit_on_completion", legacy.document["worker_contract"])
        self.assertEqual(legacy.spec_sha256, sha256_bytes(canonical_json(legacy.document)))
        self.assertFalse(legacy.preview()["commit_on_completion"])
        for value in (True, False, "true", 1, None):
            raw = deepcopy(self.raw)
            raw["worker_contract"]["commit_on_completion"] = value
            if type(value) is bool:
                current = self.normalize(raw)
                self.assertIs(current.preview()["commit_on_completion"], value)
                self.assertIs(current.document["worker_contract"]["commit_on_completion"], value)
                self.assertNotEqual(current.spec_sha256, legacy.spec_sha256)
            else:
                with self.assertRaisesRegex(TaskError, "Invalid task specification"):
                    self.normalize(raw)

        work = {**deepcopy(self.raw), "max_parallel": 1,
                "children": [{"child_key": "child", "depends_on": [],
                              "worker_contract": deepcopy(self.raw["worker_contract"])}]}
        for contract in (work["worker_contract"], work["children"][0]["worker_contract"]):
            contract["commit_on_completion"] = True
            with self.assertRaises(TaskError) as blocked:
                normalize_workflow(self.repo, work)
            self.assertEqual(blocked.exception.code, "HOST_GIT_SCOPE_UNSUPPORTED")
            contract.pop("commit_on_completion")

    def test_no_free_text_inference_and_no_default_prompt_promise(self):
        self.raw["worker_contract"]["authorization"] += ". Commit to the task branch."
        def worker(req):
            self.assertNotIn("the host commits", req.prompt)
            return self.deliver(req)
        for value in (None, False):
            with self.subTest(value=value):
                result = self.submit(enabled=value, worker=worker)
                self.assertEqual(result["status"], "completed")
                self.assertNotIn("host_finalization", result)
                self.assertEqual(self.head(result), self.base)

    def test_workspace_write_delivers_only_files_and_host_preserves_evidence(self):
        self.raw["worktree"] = {"shared_env_links": ["node_modules"]}
        (self.repo / "node_modules").mkdir()
        (self.repo / "node_modules" / "secret").write_text("outside product")
        metadata_witness = []
        finalize = executor._finalize_host_git

        def worker(req):
            self.assertEqual(req.sandbox, "workspace-write")
            self.assertIn("Git metadata is managed by the ATO execution host", req.prompt)
            self.assertIn("return completed", req.prompt)
            self.assertIn("or use a temporary repository, alternate index or bundle", req.prompt)
            git_dir = Path(worktree.git_text(req.worktree, "rev-parse", "--absolute-git-dir"))
            index = git_dir / "index"
            mode = git_dir.stat().st_mode & 0o777
            metadata_witness.append((index, index.read_bytes(), mode))
            self.addCleanup(lambda: git_dir.chmod(mode) if git_dir.exists() else None)
            git_dir.chmod(0o500)
            # Worker, checks and review only require read access to linked Git metadata.
            self.deliver(req)
            (req.worktree / "new.bin").chmod(0o755)
            (req.worktree / "link").symlink_to("new.bin")
            (req.worktree / "README.md").unlink()
            (req.worktree / ".gitignore").write_text(".codex/tasks/\n.env.synthetic\n")
            (req.worktree / ".env.synthetic").write_text("ignored")
            runtime = req.worktree / ".codex" / "tasks"
            runtime.mkdir(parents=True)
            (runtime / "proof.json").write_text("private runtime")
            self.assertEqual(worktree.git_text(req.worktree, "rev-parse", "HEAD"), self.base)
            return WorkerResult(status="completed", summary="Writes limited to the worktree")
        def review(req):
            self.assertEqual(worktree.git_text(req.worktree, "rev-parse", "HEAD"), self.base)
            return ReviewResult(ok=True, code="OK", verdict=_verdict("approve", []))

        def host(store, task, run_id, **kwargs):
            index, _, mode = metadata_witness[0]
            self.assertEqual(index.parent.stat().st_mode & 0o777, 0o500)
            index.parent.chmod(mode)
            return finalize(store, task, run_id, **kwargs)

        with patch.object(executor, "_finalize_host_git", side_effect=host):
            result = self.submit(worker=worker, reviewer=review)
        tid = result["task_id"]
        saved = result["host_finalization"]
        self.assertEqual((result["status"], saved["state"], result["worktree_state"]),
                         ("completed", "completed", "present"))
        self.assertEqual(saved["product_id"], result["product"]["product_id"])
        self.assertEqual(saved["verified_run_id"], result["execution"]["run_id"])
        self.assertEqual(saved["commit"], self.head(result))
        self.assertEqual(worktree.git_text(self.repo, "rev-parse", saved["commit"] + "^"), self.base)
        self.assertEqual(worktree.git_text(self.repo, "rev-parse", "HEAD"), self.base)
        self.assertEqual(worktree.git_run(self.repo, "show", saved["commit"] + ":new.bin")[0], b"\x00approved\xff")
        tree = worktree.git_text(self.repo, "ls-tree", "-r", saved["commit"])
        self.assertIn("100755 blob ", tree)
        self.assertIn("120000 blob ", tree)
        for excluded in ("README.md", ".env.synthetic", ".codex/tasks", "node_modules"):
            self.assertNotIn(excluded, tree)
        index, original_index, _ = metadata_witness[0]
        self.assertEqual(index.read_bytes(), original_index)
        self.assertTrue(result["review"]["current"])
        self.assertEqual(result["acceptance"]["disposition"], "not_recorded")
        self.assertEqual([e["state"] for e in result["criterion_evidence"]], ["passed", "pending"])
        manual = inbox.record_acceptance(self.store, tid)
        self.assertEqual(manual["criteria"], ["manual"])
        self.assertEqual(manual["product_id"], saved["product_id"])
        retained = executor.cleanup(self.store, tid)
        self.assertEqual(retained["product"]["retained_commit"], saved["commit"])
        self.assertEqual(retained["acceptance"]["receipt_id"], manual["receipt_id"])

    def test_guardrail_sees_raw_executable_mode_even_when_git_filemode_is_disabled(self):
        self.raw["guardrails"] = {"protected_paths": ["app.py"]}
        self.raw["worker_contract"]["max_attempts"] = 1
        worktree.git_run(self.repo, "config", "core.filemode", "false")

        def worker(req):
            (req.worktree / "app.py").chmod(0o755)
            return WorkerResult(status="completed", summary="Changes raw executable mode")

        result = self.submit(worker=worker)
        self.assertEqual((result["status"], result["reason"]), ("blocked", "GUARDRAIL_VIOLATION"))
        self.assertIsNone(result["host_finalization"])
        task = self.store.get_task(result["task_id"])
        self.assertEqual(worktree.git_text(self.repo, "rev-parse", task["branch"]), self.base)

    def test_cas_failure_does_not_reset_concurrent_branch(self):
        git_run = worktree.git_run
        competing = []
        def race(repo, *args, **kwargs):
            if args[:2] == ("update-ref", "--no-deref"):
                tree = worktree.git_text(self.repo, "rev-parse", self.base + "^{tree}")
                other = worktree.create_product_commit(self.repo,
                            {**worktree.GIT_ENV, **worktree.RETENTION_IDENTITY}, tree, self.base, "Concurrent commit")
                competing.append(other)
                git_run(repo, "update-ref", args[2], other, self.base)
            return git_run(repo, *args, **kwargs)
        with patch("ato.worktree.git_run", side_effect=race):
            result = self.submit()
        self.assertEqual(result["host_finalization"]["error_code"], host_git.CONFLICT)
        self.assertEqual(self.head(result), competing[0])
        self.assertEqual(result["status"], "blocked")

    def test_stop_or_lost_run_owner_cannot_publish(self):
        finalize = executor._finalize_host_git
        for loss in ("stop", "owner"):
            def interrupt(store, task, run_id, **kwargs):
                if loss == "stop":
                    executor.request_stop(store, task["id"])
                else:
                    store.update_run(run_id, pid_identity="changed-run-owner")
                return finalize(store, task, run_id, **kwargs)
            with self.subTest(loss=loss), patch.object(executor, "_finalize_host_git", side_effect=interrupt):
                result = self.submit()
                self.assertNotEqual(result["status"], "completed")
                self.assertEqual(self.head(result), self.base)

    def test_drift_and_host_failure_resume_only_the_verified_product(self):
        worker = Mock(side_effect=self.deliver)
        def drift(task, saved, **kwargs):
            (Path(task["worktree_path"]) / "new.bin").write_bytes(b"changed after checks")
            return publish(task, saved, **kwargs)
        publish = host_git.publish
        with patch.object(host_git, "publish", side_effect=drift):
            result = self.submit(worker=worker)
        task_id = result["task_id"]
        self.assertEqual(result["host_finalization"]["error_code"], "PRODUCT_CHANGED")
        self.assertEqual(self.head(result), self.base)
        (Path(result["product"]["worktree"]) / "new.bin").write_bytes(b"\x00approved\xff")
        with patch.object(host_git, "publish", side_effect=TaskError(host_git.FAILURE)):
            blocked = executor.resume(self.store, task_id, foreground=True, worker_runner=worker)
        self.assertEqual(blocked["reason"], host_git.FAILURE)
        recovered = executor.resume(self.store, task_id, foreground=True, worker_runner=worker)
        worker.assert_called_once()
        self.assertEqual(recovered["status"], "completed")
        self.assertEqual(recovered["host_finalization"]["verified_run_id"], result["execution"]["run_id"])
        self.assertEqual(len(self.store.check_history(task_id)), 1)

    def test_recovery_rejects_a_mismatched_check_receipt(self):
        worker = Mock(side_effect=self.deliver)
        with patch.object(host_git, "publish", side_effect=TaskError(host_git.FAILURE)):
            result = self.submit(worker=worker)
        task_id = result["task_id"]
        with self.store.tx() as con:
            con.execute("UPDATE checks SET product_id = ? WHERE task_id = ?",
                        ("product-" + "1" * 64, task_id))
        retry = executor.resume(self.store, task_id, foreground=True, worker_runner=worker)
        worker.assert_called_once()
        self.assertEqual(retry["reason"], "INVALID_EVIDENCE")
        self.assertEqual(self.head(retry), self.base)

    def test_unverified_child_cleanup_prevents_publication(self):
        def worker(req):
            req.on_child(123456, "synthetic-child-birth")
            return self.deliver(req)
        result = self.submit(worker=worker)
        task = self.store.get_task(result["task_id"])
        self.assertEqual(result["reason"], "CLEANUP_BLOCKED")
        self.assertIsNone(result["host_finalization"])
        self.assertEqual(worktree.git_text(self.repo, "rev-parse", task["branch"]), self.base)

    def test_ref_published_before_receipt_crash_does_not_repeat_worker_or_commit(self):
        worker = Mock(side_effect=self.deliver)
        with patch.object(self.store, "_settle_host_git", side_effect=RuntimeError("synthetic crash after CAS")):
            result = self.submit(worker=worker)
        task_id = result["task_id"]
        planned = result["host_finalization"]["candidate_commit"]
        self.assertEqual(self.head(result), planned)
        self.assertEqual(result["host_finalization"]["state"], "pending")
        with patch.object(host_git, "prepare_commit", side_effect=AssertionError("candidate already durable")):
            recovered = executor.resume(Store(self.store.db_file), task_id, foreground=True, worker_runner=worker)
        worker.assert_called_once()
        self.assertEqual(recovered["status"], "completed")
        self.assertEqual(recovered["host_finalization"]["commit"], planned)
        self.assertEqual(product.product_id(self.store.get_task(task_id)), result["product"]["product_id"])
        self.assertEqual(recovered["acceptance"]["disposition"], "not_recorded")
        events = self.store.list_events(task_id)
        self.assertEqual(sum(e["kind"] == "worker_started" for e in events), 1)
        self.assertEqual([e["detail"]["commit"] for e in events if e["kind"] == "host_git_finalization"
                          and e["detail"]["state"] == "completed"], [planned])

    def test_true_worker_failure_uses_normal_resume(self):
        worker = Mock(side_effect=[WorkerResult(status="blocked", summary="fixture blocker"),
                                   WorkerResult(status="completed", summary="recovered worker")])
        result = self.submit(worker=worker)
        self.assertIsNone(result["host_finalization"])
        recovered = executor.resume(self.store, result["task_id"], foreground=True, worker_runner=worker)
        self.assertEqual(worker.call_count, 2)
        self.assertEqual(recovered["status"], "completed")
        self.assertFalse(recovered["host_finalization"]["changed"])
        self.assertEqual(self.head(recovered), self.base)
