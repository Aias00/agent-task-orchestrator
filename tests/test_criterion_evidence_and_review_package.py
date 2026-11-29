"""Exercise current criterion evidence and review context through normal CLI paths."""
from __future__ import annotations

import json
import os
from pathlib import Path
import sqlite3
import sys
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch

from ato import config, worktree
from ato.adapters.base import ReviewResult, WorkerResult
from ato.spec import validate_review_verdict
from ato.store import Store
from test_core_and_store import init_repo, make_spec
from test_execution_and_cli import run_cli
from test_joint_review import finding
from test_reviewer_and_inbox import _verdict


class CriterionAndPackageTests(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(TemporaryDirectory(prefix="ato-evidence-"))).resolve()
        self.enterContext(patch.dict(os.environ, {
            "ATO_HOME": str(self.root / "ato"), "CODEX_HOME": str(self.root / "codex"),
            "ATO_SUBMISSION_KIND": "cli", "ATO_TEST_SECRET": "synthetic-review-secret-value",
        }))
        self.repo = init_repo(self.root / "repo")
        self.store = Store()

    def cli(self, *argv, worker=None, review=None, expected=0):
        code, result = run_cli(list(argv), store=self.store, worker_runner=worker, reviewer_runner=review)
        self.assertEqual(code, expected, result)
        return result["data"] if code == 0 else result["error"]

    def specification(self, **kwargs):
        contract = {"objective": "Implement cumulative feature", "scope": "Repository files",
                    "authorization": "Offline read-only review and local checks",
                    "max_attempts": 1,
                    "acceptance": [
                        {"id": "macos", "kind": "command", "description": "Synthetic macOS check",
                         "checks": [[sys.executable, "-c", "print('macOS fixture passed')"]]},
                        {"id": "ubuntu", "kind": "manual", "description": "Supply Ubuntu check result"},
                    ]}
        return make_spec(self.repo, self.root / "spec.json", worker_contract=contract, **kwargs)

    def submit(self, spec, **kwargs):
        return self.cli("run", "--repo", str(self.repo), "--spec", str(spec), "--foreground", **kwargs)

    def synthetic_codex(self, replies):
        """Run the real adapter against an executable that records what it receives."""
        executable = self.root / "codex-fixture"
        transcript = self.root / "turns.jsonl"
        executable.write_text(f"#!{sys.executable}\n" + r'''
import json
from pathlib import Path
import sys

argv = sys.argv[1:]
schema = json.loads(Path(argv[argv.index("--output-schema") + 1]).read_text())
with Path("TRANSCRIPT").open("a") as stream:
    stream.write(json.dumps({"argv": argv, "schema": schema, "prompt": sys.stdin.read()}) + "\n")
replies = Path("REPLIES")
queue = json.loads(replies.read_text())
Path(argv[argv.index("-o") + 1]).write_text(json.dumps(queue.pop(0)))
replies.write_text(json.dumps(queue))
'''.replace('"TRANSCRIPT"', repr(str(transcript))).replace('"REPLIES"', repr(str(self.root / "replies.json"))))
        executable.chmod(0o700)
        (self.root / "replies.json").write_text(json.dumps(replies))
        self.enterContext(patch.dict(os.environ, {"ATO_CODEX_BIN": str(executable)}))
        return transcript

    def test_completed_macos_without_ubuntu_evidence_then_snapshot_changes(self):
        spec = self.specification()

        def worker(req):
            status = self.cli("status", req.task_id)
            self.assertEqual([row["state"] for row in status["criterion_evidence"]], ["pending", "pending"])
            ci = req.worktree / ".github/workflows"
            ci.mkdir(parents=True)
            (ci / "ci.yml").write_text("runs-on: ubuntu-latest\n")
            return WorkerResult("completed", "Worker claims every platform passed")

        done = self.submit(spec, worker=worker)
        tid = done["task_id"]
        observed = self.cli("status", tid, "--check-history")
        self.assertEqual(observed["status"], "completed")
        self.assertEqual(observed["acceptance"]["disposition"], "not_recorded")
        mac, ubuntu = observed["criterion_evidence"]
        self.assertEqual((mac["criterion_id"], mac["kind"], mac["state"]), ("macos", "command", "passed"))
        self.assertEqual(mac["evidence"], {"source": "host_check", "receipt_id": observed["checks"][0]["receipt_id"],
                         "product_id": observed["product"]["product_id"], "base_commit": observed["product"]["base"],
                         "run_id": observed["execution"]["run_id"], "attempt": 1, "state": "passed"})
        self.assertEqual((ubuntu["criterion_id"], ubuntu["kind"], ubuntu["state"], ubuntu["evidence"]),
                         ("ubuntu", "manual", "pending", None))

        worktree.git_run(self.repo, "commit", "--allow-empty", "-qm", "Alternate baseline")
        alternate_base = worktree.git_text(self.repo, "rev-parse", "HEAD")
        with self.store.tx() as con:
            con.execute("UPDATE tasks SET base_commit = ? WHERE id = ?", (alternate_base, tid))
        self.assertEqual(self.cli("status", tid)["criterion_evidence"][0]["reason"], "snapshot_mismatch")
        with self.store.tx() as con:
            con.execute("UPDATE tasks SET base_commit = ? WHERE id = ?", (observed["product"]["base"], tid))

        receipt = self.cli("accept", tid)["acceptance"]
        manual = self.cli("status", tid)["criterion_evidence"][1]
        self.assertEqual((manual["state"], manual["evidence"]["source"], manual["evidence"]["receipt_id"]),
                         ("passed", "human_acceptance", receipt["receipt_id"]))

        wt = Path(done["product"]["worktree"])
        (wt / "app.py").write_text("# changed product\n")
        changed = self.cli("status", tid)
        self.assertEqual([row["reason"] for row in changed["criterion_evidence"]], ["snapshot_mismatch"] * 2)
        self.assertEqual(changed["checks"], observed["checks"])
        self.assertEqual(self.cli("accept", tid, expected=4)["code"], "PRODUCT_CHANGED")
        rechecked = self.cli("project", "recheck", tid, "--checks-only")
        self.assertEqual([row["state"] for row in rechecked["criterion_evidence"]], ["passed", "pending"])
        self.assertNotEqual(rechecked["criterion_evidence"][0]["evidence"]["run_id"], mac["evidence"]["run_id"])
        self.assertNotEqual(self.cli("accept", tid)["acceptance"]["receipt_id"], receipt["receipt_id"])
        cleaned = self.cli("project", "cleanup", tid, "--confirm")
        self.assertEqual([row["state"] for row in cleaned["criterion_evidence"]], ["passed", "passed"])
        self.assertIn("retained_commit", cleaned["product"])
        worktree.git_run(self.repo, "update-ref", "refs/heads/" + cleaned["product"]["branch"], done["product"]["base"])
        self.assertEqual([row["state"] for row in self.cli("status", tid)["criterion_evidence"]], ["pending", "pending"])

    def test_legacy_receipts_are_readable_without_claiming_current_results(self):
        done = self.submit(self.specification(reviewer={"agent": {"kind": "codex"}}),
                           worker=lambda req: WorkerResult("completed", "Synthetic"),
                           review=lambda req: ReviewResult(True, "OK", _verdict("approve")))
        tid = done["task_id"]
        old = _verdict("approve")
        del old["assessments"]
        self.assertEqual(validate_review_verdict(old), old)
        with sqlite3.connect(self.store.db_file) as con:
            con.execute("PRAGMA user_version = 2")
            con.execute("ALTER TABLE checks DROP COLUMN product_id")
            con.execute("ALTER TABLE checks DROP COLUMN base_commit")
            con.execute("UPDATE reviews SET verdict_json = ?, product_id = NULL WHERE task_id = ?", (json.dumps(old), tid))
        self.store = Store(self.store.db_file)
        status = self.cli("status", tid, "--check-history")
        self.assertEqual(status["status"], "completed")
        self.assertEqual(status["checks"][0]["state"], "passed")
        evidence = status["criterion_evidence"][0]
        self.assertEqual((evidence["state"], evidence["reason"]), ("pending", "unbound_receipt"))
        self.assertEqual(evidence["evidence"]["receipt_id"], status["checks"][0]["receipt_id"])
        self.assertFalse(status["review"]["current"])
        reviews = self.cli("project", "reviews", tid, "--section", "legacy")
        self.assertEqual(reviews["items"][0]["verdict"], "approve")
        self.assertNotIn("assessments", reviews["items"][0])

    def test_failed_current_check_and_check_that_edits_product(self):
        spec = self.specification()
        raw = json.loads(spec.read_text())
        host_check = raw["worker_contract"]["acceptance"][0]
        synthetic_worker = lambda req: WorkerResult("completed", "Synthetic")
        host_check["checks"][0][-1] = "raise SystemExit(7)"
        spec.write_text(json.dumps(raw))
        failed = self.submit(spec, worker=synthetic_worker)
        self.assertEqual((failed["status"], failed["reason"]), ("blocked", "CHECKS_FAILED"))
        self.assertEqual(failed["criterion_evidence"][0]["state"], "failed")

        host_check["checks"][0][-1] = "from pathlib import Path; Path('app.py').write_text('# check edit')"
        spec.write_text(json.dumps(raw))
        edited = self.submit(spec, worker=synthetic_worker)
        self.assertEqual((edited["status"], edited["reason"]), ("blocked", "PRODUCT_CHANGED"))
        self.assertEqual(edited["checks"][0]["state"], "passed")
        (Path(edited["product"]["worktree"]) / "app.py").write_bytes((self.repo / "app.py").read_bytes())
        evidence = self.cli("status", edited["task_id"])["criterion_evidence"][0]
        self.assertEqual((evidence["state"], evidence["reason"]), ("pending", "check_changed_snapshot"))

        original = (self.repo / "app.py").read_bytes()
        host_check["checks"].append([sys.executable, "-c",
                                    f"from pathlib import Path; Path('app.py').write_bytes({original!r})"])
        spec.write_text(json.dumps(raw))
        restored = self.submit(spec, worker=synthetic_worker)
        self.assertEqual((restored["status"], restored["reason"]), ("blocked", "PRODUCT_CHANGED"))
        self.assertEqual(restored["checks"][0]["state"], "passed")
        self.assertEqual(restored["criterion_evidence"][0]["reason"], "check_changed_snapshot")

    def test_worker_model_precedence_in_actual_launch(self):
        sid = "11111111-2222-3333-4444-555555555555"
        codex_home = config.codex_home()
        codex_home.mkdir()
        rollout = codex_home / "rollout.jsonl"
        rollout.write_text("\n".join(map(json.dumps, [
            {"type": "session_meta", "payload": {"id": sid}},
            {"type": "turn_context", "payload": {"model": "controller-model", "effort": "high",
             "approval_policy": "on-request", "sandbox_policy": {"type": "workspace-write", "network_access": False}}},
        ])) + "\n")
        with sqlite3.connect(codex_home / "state_1.sqlite") as con:
            con.execute("CREATE TABLE threads(id TEXT PRIMARY KEY, rollout_path TEXT)")
            con.execute("INSERT INTO threads VALUES (?, ?)", (sid, str(rollout)))
        self.enterContext(patch.dict(os.environ, {"ATO_SUBMISSION_KIND": "codex", "CODEX_THREAD_ID": sid}))
        cases = [(None, "task-model"), ("local-default", "task-model"), (None, None), ("local-default", None)]
        transcript = self.synthetic_codex([{"status": "completed", "summary": "fixture", "blocker": "", "next_step": ""}]
                                          * len(cases))
        for local_default, explicit in cases:
            with self.subTest(local_default=local_default, explicit=explicit):
                config.save_settings({"codex_worker_default_model": local_default} if local_default else {})
                spec = self.specification()
                raw = json.loads(spec.read_text())
                raw["worker_contract"]["permissions"] = {"network_access": False}
                if explicit:
                    if local_default:
                        raw["worker_contract"]["model"] = explicit
                    else:
                        raw["worker_contract"]["agent"] = {"kind": "codex", "model": explicit}
                spec.write_text(json.dumps(raw))
                self.assertEqual(self.submit(spec)["status"], "completed")
                argv = json.loads(transcript.read_text().splitlines()[-1])["argv"]
                if explicit or local_default:
                    self.assertEqual(argv[argv.index("--model") + 1], explicit or local_default)
                    self.assertNotIn('model="controller-model"', argv)
                    self.assertNotIn('model_reasoning_effort="high"', argv)
                else:
                    self.assertNotIn("--model", argv)
                    self.assertIn('model="controller-model"', argv)
                    self.assertIn('model_reasoning_effort="high"', argv)
                self.assertNotIn('approval_policy="on-request"', argv)
                self.assertIn('approval_policy="never"', argv)
                self.assertEqual(argv[argv.index("--sandbox") + 1], "workspace-write")
                self.assertIn("sandbox_workspace_write.network_access=false", argv)

    def test_real_reviewer_adapter_gets_cumulative_package_and_persists_two_conclusions(self):
        baseline = worktree.git_text(self.repo, "rev-parse", "HEAD")
        worktree.git_run(self.repo, "commit", "--allow-empty", "-qm", "Unrelated source HEAD")
        spec = self.specification(base_ref=baseline, guardrails={"protected_paths": ["README.md"]},
                                  reviewer={"agent": {"kind": "codex"}, "max_review_rounds": 2})
        first = _verdict("request_changes", [finding()])
        verdict = _verdict("approve")
        verdict["assessments"]["requirements"] = {"conclusion": "needs_evidence", "summary": "Ubuntu result missing"}
        verdict["assessments"]["missing_evidence"] = ["ubuntu: run the checks on Ubuntu"]
        transcript = self.synthetic_codex([first, verdict])
        snapshots = []

        def worker(req):
            wt = req.worktree
            if not snapshots:
                (wt / "app.py").write_text("# first round without commits\n")
                (wt / "from-first.txt").write_text("first addition\n")
            else:
                in_repair = self.cli("status", req.task_id)
                self.assertEqual(in_repair["criterion_evidence"][0]["reason"], "superseded_check")
                worktree.git_run(wt, "add", ".")
                worktree.git_run(wt, "commit", "-qm", "Retain first changes")
                worktree.git_run(wt, "update-index", "--assume-unchanged", "app.py")
                (wt / "app.py").write_text("# second uncommitted tracked edit\n")
                (wt / "new-file.txt").write_text("new untracked content\n")
                (wt / "binary.dat").write_bytes(b"a\0b")
                (wt / "sensitive.txt").write_text(os.environ["ATO_TEST_SECRET"] + "\n")
            snapshots.append(worktree.tree_fingerprint(wt))
            return WorkerResult("completed", "Synthetic")

        view = self.submit(spec, worker=worker)
        self.assertEqual(view["status"], "completed", view)
        turns = [json.loads(line) for line in transcript.read_text().splitlines()]
        self.assertEqual(len(turns), 2)
        first_prompt, final_prompt = [turn["prompt"] for turn in turns]
        self.assertIn("+first addition", first_prompt)
        self.assertIn("+first addition", final_prompt)
        self.assertIn("-    return a + b", final_prompt)
        self.assertIn("+# second uncommitted tracked edit", final_prompt)
        self.assertIn("+new untracked content", final_prompt)
        self.assertIn('"path": "binary.dat", "status": "A", "gap": "binary"', final_prompt)
        self.assertIn("patch_contains_redactions", final_prompt)
        self.assertNotIn(os.environ["ATO_TEST_SECRET"], final_prompt)
        self.assertNotIn("+# first round without commits", final_prompt)
        for turn, snapshot in zip(turns, snapshots):
            self.assertIn("--sandbox", turn["argv"])
            self.assertEqual(turn["argv"][turn["argv"].index("--sandbox") + 1], "read-only")
            self.assertIn("assessments", turn["schema"]["required"])
            self.assertIn(f'"product_id": "product-{snapshot}"', turn["prompt"])
            self.assertIn(f'"base_commit": "{baseline}"', turn["prompt"])
            for item in ("Implement cumulative feature", "Offline read-only review", "README.md",
                         "Supply Ubuntu check result", '"source": "host_check"'):
                self.assertIn(item, turn["prompt"])
        self.assertEqual(worktree.tree_fingerprint(view["product"]["worktree"]), snapshots[-1])
        self.assertEqual(worktree.git_text(view["product"]["worktree"], "ls-files", "-v", "--", "app.py"), "h app.py")
        status = self.cli("status", view["task_id"])
        self.assertEqual(status["review"]["assessments"], verdict["assessments"])
        receipt = self.cli("project", "reviews", view["task_id"], "--section", "legacy")["items"][-1]
        self.assertEqual(receipt["product_id"], view["product"]["product_id"])
        self.assertEqual(receipt["assessments"], verdict["assessments"])
        self.assertEqual(status["acceptance"]["disposition"], "not_recorded")
        self.assertEqual(status["criterion_evidence"][1]["state"], "pending")

    def test_oversize_package_names_scope_and_read_only_fallback(self):
        spec = self.specification(reviewer={"agent": {"kind": "codex"}})
        prompts = []

        def worker(req):
            (req.worktree / "large.txt").write_text("X" * (160 * 1024))
            (req.worktree / "external").symlink_to(self.root / "outside")
            return WorkerResult("completed", "Synthetic")

        def review(req):
            prompts.append(req.prompt)
            return ReviewResult(True, "OK", _verdict("approve"))

        view = self.submit(spec, worker=worker, review=review)
        self.assertEqual(view["status"], "completed", view)
        self.assertEqual(len(prompts), 1)
        self.assertIn("patch_exceeds_inline_budget", prompts[0])
        self.assertIn('"path": "large.txt", "status": "A"', prompts[0])
        self.assertIn('"path": "external", "status": "A", "gap": "symlink"', prompts[0])
        self.assertIn("git ls-files --others --exclude-standard", prompts[0])
        self.assertNotIn("Cumulative patch:\n", prompts[0])

    def test_large_direct_files_leave_other_patches_available(self):
        (self.repo / "large-tracked.txt").write_bytes(b"x" * (1024 * 1024 + 1))
        worktree.git_run(self.repo, "add", "large-tracked.txt")
        worktree.git_run(self.repo, "commit", "-qm", "Add tracked fixture")
        spec = self.specification(reviewer={"agent": {"kind": "codex"}})
        prompts = []

        def worker(req):
            worktree.git_run(req.worktree, "update-index", "--assume-unchanged", "large-tracked.txt")
            (req.worktree / "large-untracked.txt").write_bytes(b"x" * (1024 * 1024 + 1))
            (req.worktree / "app.py").write_text("# normal tracked edit\n")
            (req.worktree / "new.txt").write_text("normal untracked edit\n")
            return WorkerResult("completed", "Synthetic")

        def review(req):
            prompts.append(req.prompt)
            return ReviewResult(True, "OK", _verdict("approve"))

        view = self.submit(spec, worker=worker, review=review)
        self.assertEqual(view["status"], "completed", view)
        prompt, = prompts
        self.assertIn('"file_exceeds_collection_limit": 2', prompt)
        self.assertIn("+# normal tracked edit", prompt)
        self.assertIn("+normal untracked edit", prompt)
        self.assertNotIn("patch_exceeds_collection_limit", prompt)
