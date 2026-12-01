"""Offline settlement, check receipt migration, and worker timeout history."""
from __future__ import annotations

import errno
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import Mock, patch

from ato import config, executor, observer, product, watchdog
from ato.adapters import claude, sandbox
from ato.adapters.base import ReviewResult, WorkerResult, validate_worker_result
from ato.runtime_failure import Failure
from ato.spec import TaskError, canonical_json, sha256_bytes
from ato.store import SCHEMA_VERSION, Store
from test_core_and_store import init_repo, make_spec
from test_execution_and_cli import run_cli
from test_reviewer_and_inbox import _verdict
from test_retry_tracks import blocker


def complete(req):
    return WorkerResult(status="completed", summary="Synthetic completion")


def timeout(req):
    return WorkerResult(status="blocked", blocker="TIMEOUT", summary="Synthetic worker timeout",
                        metadata={"failure": Failure("codex", "batch", "fixture", "TIMEOUT", "unknown",
                                                     "pre_execution", "none", "none")})


def approve(req):
    return ReviewResult(ok=True, code="OK", verdict=_verdict("approve", []))


class VerificationSettlementTests(unittest.TestCase):
    def setUp(self):
        tmp = TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.base = Path(tmp.name).resolve()
        env = patch.dict(os.environ, {
            "ATO_HOME": str(self.base / "ato"), "CODEX_HOME": str(self.base / "codex"),
            "ATO_SUBMISSION_KIND": "agy", "ATO_TEST_SECRET": "synthetic-secret-not-public",
        })
        env.start()
        self.addCleanup(env.stop)
        self.repo = init_repo(self.base / "repo")
        self.spec = make_spec(self.repo, self.base / "spec.json")
        self.store = Store()
        self.gate = self.base / "verification-ready"

    def configure(self, *, criteria=None, attempts=1, review=False):
        raw = json.loads(self.spec.read_text())
        if criteria is not None:
            raw["worker_contract"]["acceptance"] = [
                {"id": cid, "kind": "command", "description": cid, "checks": checks}
                for cid, checks in criteria
            ]
        raw["worker_contract"]["max_attempts"] = attempts
        if review:
            raw["reviewer"] = {"agent": {"kind": "codex"}, "max_review_rounds": 1}
        self.spec.write_text(json.dumps(raw))

    def gate_command(self):
        return [sys.executable, "-c",
                "import os, sys; from pathlib import Path; "
                "assert 'ATO_TEST_SECRET' not in os.environ; sys.exit(0 if Path(sys.argv[1]).exists() else 7)",
                str(self.gate)]

    def cli(self, *args, worker=None, review=None, expected=0):
        code, result = run_cli(list(args), store=self.store, worker_runner=worker, reviewer_runner=review)
        self.assertEqual(code, expected, result)
        return result["data"] if expected == 0 else result["error"]

    def submit(self, worker=complete, review=None):
        return self.cli("run", "--repo", str(self.repo), "--spec", str(self.spec), "--foreground",
                        worker=worker, review=review)


    def use_claude(self):
        raw = json.loads(self.spec.read_text())
        raw["reviewer"] = {"agent": {"kind": "claude"}, "session_mode": "fresh_only",
                           "timeout_seconds": 900, "allowed_kinds": ["claude", "agy", "codex"]}
        self.spec.write_text(json.dumps(raw))

    def test_worker_handoff_runs_real_host_commands_and_the_configured_reviewer(self):
        self.configure(criteria=[
            ("worktree", [[sys.executable, "-c",
                           "from pathlib import Path; assert Path('app.py').read_text() == '# delivered\\n'"]]),
            ("credentials", [[sys.executable, "-c", "import os; assert 'ATO_TEST_SECRET' not in os.environ"]]),
        ])
        self.use_claude()

        def worker(req):
            self.assertIn("execution host (claude)", req.prompt)
            self.assertIn("Host Git finalization is disabled", req.prompt)
            self.assertEqual((req.sandbox, req.permissions), ("workspace-write", None))
            (req.worktree / "app.py").write_text("# delivered\n")
            return WorkerResult("completed", "Implemented. Worker could not bind a socket or start sandbox-exec.",
                                next_step="ATO runs the frozen checks and review")

        def review(req):
            self.assertEqual((req.kind, req.session_mode, req.timeout_seconds), ("claude", "fresh_only", None))
            self.assertEqual(len(self.store.latest_checks(req.task_id, run_id=req.run_id)), 2)
            return approve(req)

        result = self.submit(worker, review)
        self.assertEqual(result["status"], "completed")
        self.assertEqual([c["state"] for c in result["checks"]], ["passed", "passed"])
        self.assertEqual(result["review"]["reviewer_kind"], "claude")
        self.assertNotIn("host_finalization", result)
        kinds = [event["kind"] for event in self.store.list_events(result["task_id"])]
        self.assertLess(kinds.index("implementation_handoff"), kinds.index("host_checks_started"))
        self.assertLess(kinds.index("checks_finished"), kinds.index("host_review_started"))
        legacy = {"status": "completed", "summary": "legacy", "blocker": "", "next_step": ""}
        self.assertEqual(validate_worker_result(legacy), legacy)

    def test_unfinished_worker_cannot_enter_host_checks_or_attest_as_a_legacy_run(self):
        self.use_claude()
        with patch("ato.executor.product.run_checks") as checks, patch("ato.reviewer.run_review_turn") as review:
            blocked = self.submit(lambda req: WorkerResult("blocked", "Implementation incomplete", "permission denied",
                                                          metadata={"reported_result": True}))
            waiting = self.submit(lambda req: WorkerResult("needs_input", "Which input file should I use?"))
            inconsistent = self.submit(lambda req: WorkerResult("completed", "Unfinished", "missing file"))
            for result, status in ((blocked, "blocked"), (waiting, "waiting_input"), (inconsistent, "blocked")):
                self.assertEqual(result["status"], status)
                self.assertEqual(result["checks"], [])
            self.assertEqual(self.cli("project", "recheck", blocked["task_id"], expected=4)["code"],
                             "IMPLEMENTATION_REQUIRED")
            self.assertEqual(self.cli("project", "recheck", blocked["task_id"], "--implementation-product",
                                      blocked["current_product_id"], expected=4)["code"], "NOT_RESUMABLE")
            checks.assert_not_called()
            review.assert_not_called()

    def test_real_host_check_denial_stays_failed_and_remaining_frozen_commands_run(self):
        self.configure(attempts=3, criteria=[
            ("socket", [[sys.executable, "-c",
                         "import sys; sys.exit('listen unix /fixture: bind: Operation not permitted')"], ["true"]]),
            ("sandbox", [[sys.executable, "-c",
                          "import sys; sys.exit('sandbox-exec: sandbox_apply: Operation not permitted')"]]),
            ("later", [["true"]]),
        ])
        self.use_claude()
        worker = Mock(side_effect=complete)
        review = Mock(side_effect=AssertionError("Review cannot run after a failed host check"))
        with patch("ato.product.run_bounded_subprocess", wraps=product.run_bounded_subprocess) as commands:
            result = self.submit(worker, review)
        self.assertEqual((result["status"], result["reason"]), ("blocked", "HOST_CHECK_ENVIRONMENT_BLOCKED"))
        self.assertEqual(result["stage"]["execution_location"], "execution_host")
        self.assertEqual([c["state"] for c in result["checks"]], ["failed", "failed", "passed"])
        history = self.store.check_history(result["task_id"])
        self.assertEqual([c["diagnostic"]["code"] for c in history[0]["checks"][:2]],
                         ["HOST_CHECK_ENVIRONMENT_BLOCKED"] * 2)
        worker.assert_called_once()
        self.assertEqual(commands.call_count, 4)
        review.assert_not_called()

    def test_claude_static_discovery_is_distinct_from_runtime_failure(self):
        self.use_claude()
        for expected in ("EXECUTABLE_UNAVAILABLE", "AUTH_BLOCKED", "REVIEW_LAUNCH_FAILED"):
            available = expected != "EXECUTABLE_UNAVAILABLE"
            failure = PermissionError(errno.EACCES, "denied") if expected == "REVIEW_LAUNCH_FAILED" else None
            with self.subTest(expected=expected), \
                    patch.object(config, "resolve_executable", return_value=sys.executable if available else None), \
                    patch.object(sandbox, "backend_requirements", return_value=sandbox.SandboxStatus("seatbelt")), \
                    patch.object(sandbox, "backend_status", side_effect=AssertionError("Preview must not launch a sandbox")), \
                    patch.object(claude, "run_sandboxed",
                                 side_effect=failure,
                                 return_value=(1, b"", b"Login required", "PROCESS_ERROR")) as launch:
                preview = self.cli("project", "validate", "--repo", str(self.repo), "--spec", str(self.spec))
                static = preview["host_validation"]["reviewers"][0]
                self.assertTrue(static["declared"])
                self.assertEqual(static["provider_state"], "unverified")
                self.assertEqual(static["static_error"], None if available else "EXECUTABLE_UNAVAILABLE")
                launch.assert_not_called()
                result = self.submit()
                self.assertEqual(result["status"], "blocked")
                self.assertEqual(result["reason"], expected)
                self.assertEqual(launch.call_count, int(available))
                self.assertEqual(result["checks"][0]["state"], "passed")

    def test_legacy_worker_block_requires_attestation_of_the_inspected_product(self):
        self.use_claude()
        append = self.store.append_event

        def legacy_event(task_id, kind, detail, **kwargs):
            if kind == "worker_started":
                detail = {k: v for k, v in detail.items() if k != "implementation_handoff"}
            return append(task_id, kind, detail, **kwargs)

        def worker(req):
            (req.worktree / "app.py").write_text("# legacy implementation\n")
            return WorkerResult("blocked", "Implementation done. Worker could not run independent review.",
                                "Claude unavailable inside worker", metadata={"reported_result": True})

        with patch.object(self.store, "append_event", side_effect=legacy_event):
            before = self.submit(worker)
        tid = before["task_id"]
        command = ("project", "recheck", tid)
        with patch("ato.executor.product.run_checks") as checks:
            self.assertEqual(self.cli(*command, expected=4)["code"], "IMPLEMENTATION_REQUIRED")
            self.assertEqual(self.cli(*command, "--implementation-product", "product-" + "0" * 64,
                                      expected=4)["code"], "PRODUCT_CHANGED")
            checks.assert_not_called()
        after = self.cli(*command, "--implementation-product", before["current_product_id"], review=approve)
        self.assertEqual(after["status"], "completed")
        self.assertEqual(after["spec_sha256"], before["spec_sha256"])
        self.assertEqual(after["run_history"][0], before["run_history"][0])
        self.assertEqual(after["review"]["reviewer_kind"], "claude")
        self.assertEqual(after["acceptance"]["disposition"], "not_recorded")
        attestation = next(e for e in self.store.list_events(tid) if e["kind"] == "implementation_confirmed")
        self.assertEqual(attestation["detail"]["source_run_id"], before["execution"]["run_id"])

    def test_recheck_refuses_unknown_execution_and_mutating_checks_never_reach_review(self):
        self.configure(criteria=[("mutation", [[sys.executable, "-c",
                                                "from pathlib import Path; Path('app.py').write_text('# changed by check')"]])])
        self.use_claude()
        review = Mock(side_effect=AssertionError("Review must not run on a changed product"))
        result = self.submit(review=review)
        self.assertEqual((result["status"], result["reason"]), ("blocked", "PRODUCT_CHANGED"))
        run_id = result["execution"]["run_id"]
        self.store.update_run(run_id, phase="running", pid_identity="unverified")
        self.assertEqual(self.cli("status", result["task_id"])["execution"]["state"], "unknown")
        self.assertEqual(self.cli("project", "recheck", result["task_id"], expected=4)["code"], "CLEANUP_BLOCKED")
        review.assert_not_called()

    def test_run_and_recheck_keep_guardrails_checks_receipts_product_order(self):
        self.configure()
        steps, diffs = [], []
        collect, guard, checks, save, build = (product.collect_diff, product.check_guardrails,
                                             product.run_checks, self.store.save_checks, product.build_product)

        def collect_diff(*args, **kwargs):
            steps.append("diff")
            result = collect(*args, **kwargs)
            diffs.append(result)
            return result

        def guardrails(*args, **kwargs):
            steps.append("guardrails")
            self.assertIs(kwargs["diff"], diffs[-1])
            return guard(*args, **kwargs)

        def run_checks(*args, **kwargs):
            steps.append("checks")
            self.assertFalse(kwargs["stop_check"]())
            self.assertNotIn("timeout_per_cmd", kwargs)
            return checks(*args, **kwargs)

        def save_checks(*args, **kwargs):
            steps.append("receipts")
            self.assertEqual(kwargs["attempt"], 1)
            return save(*args, **kwargs)

        def build_product(*args, **kwargs):
            steps.append("product")
            self.assertIs(kwargs["diff_data"], diffs[-1])
            return build(*args, **kwargs)

        with patch("ato.executor.product.collect_diff", side_effect=collect_diff), \
                patch("ato.executor.product.check_guardrails", side_effect=guardrails), \
                patch("ato.executor.product.run_checks", side_effect=run_checks), \
                patch.object(self.store, "save_checks", side_effect=save_checks), \
                patch("ato.executor.product.build_product", side_effect=build_product):
            initial = self.submit()
            self.assertEqual(initial["status"], "completed")
            tid = initial["task_id"]
            self.assertEqual(steps, ["diff", "guardrails", "checks", "receipts", "product"])
            steps.clear()
            rechecked = self.cli("project", "recheck", tid, "--checks-only")
            self.assertEqual(rechecked["status"], "completed")
            self.assertEqual(steps, ["diff", "guardrails", "checks", "receipts", "product"])
        self.assertEqual(len(diffs), 2)
        self.assertIsNot(diffs[0], diffs[1])  # Each round collects current worktree facts.
        for view in (initial, rechecked):
            rows = self.store.latest_checks(tid, view["execution"]["run_id"])
            self.assertTrue(rows)
            self.assertEqual(view["product"]["checks_sha256"],
                             sha256_bytes(canonical_json([r["receipt_id"] for r in rows])))

    def test_guardrail_violation_blocks_both_paths_before_checks_or_product(self):
        self.configure()
        raw = json.loads(self.spec.read_text())
        raw["guardrails"] = {"protected_paths": ["app.py"]}
        self.spec.write_text(json.dumps(raw))

        def worker(req):
            (req.worktree / "app.py").write_text("# forbidden edit\n")
            return complete(req)

        with patch("ato.executor.product.run_checks", side_effect=AssertionError("Guardrail must run first")) as checks, \
                patch("ato.executor.product.build_product", side_effect=AssertionError("No violating product")) as build:
            initial = self.submit(worker=worker)
            rechecked = self.cli("project", "recheck", initial["task_id"])
            for view in (initial, rechecked):
                self.assertEqual((view["status"], view["reason"]), ("blocked", "GUARDRAIL_VIOLATION"))
                self.assertIsNone(view["product"])
                self.assertEqual(view["checks"], [])
            checks.assert_not_called()
            build.assert_not_called()

    def test_stop_during_checks_prevents_receipts_and_product_in_both_paths(self):
        self.configure()

        def stop_during_checks(task, spec, **kwargs):
            self.store.update_task(task["id"], stop_requested=True)
            return [], True

        with patch("ato.executor.product.run_checks", side_effect=stop_during_checks), \
                patch.object(self.store, "save_checks", side_effect=AssertionError("No receipts after STOP")) as save, \
                patch("ato.executor.product.build_product", side_effect=AssertionError("No product after STOP")) as build:
            initial = self.submit()
            rechecked = self.cli("project", "recheck", initial["task_id"])
            for view in (initial, rechecked):
                self.assertEqual((view["status"], view["reason"]), ("stopped", "STOPPED"))
                self.assertEqual(view["run_history"][-1]["outcome"], "stopped")
                self.assertIsNone(view["product"])
            save.assert_not_called()
            build.assert_not_called()

    def test_frozen_check_rounds_failed_recheck_and_recovery(self):
        self.configure(attempts=2, criteria=[
            ("artifact", [["true"], ["test", "-f", "artifact"]]),
            ("gate", [self.gate_command()]),
        ])
        self.assertNotIn("advisory_checks", config.load_settings())
        self.assertNotIn("time_policy", config.load_settings())
        config.save_settings({"advisory_checks": True, "time_policy": "advisory", "notifications_enabled": False})
        self.assertTrue(config.load_settings()["advisory_checks"])  # Existing files remain readable.
        self.assertFalse(config.load_settings()["notifications_enabled"])
        system = self.cli("system", "status")
        self.assertNotIn("advisory_checks", system)
        self.assertNotIn("time_policy", system)
        config.save_settings({"advisory_checks": True, "time_policy": "advisory"})
        frozen_bytes = self.spec.read_bytes()
        turns = []

        def worker(req):
            path = req.worktree / "artifact"
            turns.append(req)
            if len(turns) == 1:
                path.touch()
            else:
                path.unlink()
                (req.worktree / "product.txt").write_text("worker product\n")
            return complete(req)

        initial = self.submit(worker)
        tid = initial["task_id"]
        initial_run = initial["execution"]["run_id"]
        self.assertEqual(len(turns), 2)
        self.assertEqual((initial["status"], initial["reason"]), ("blocked", "CHECKS_FAILED"))
        self.assertEqual(initial["run_history"][-1]["outcome"], "blocked")
        self.assertEqual([c["state"] for c in initial["checks"]], ["failed", "failed"])
        self.assertIn("ato project recheck", initial["next_step"])
        self.assertEqual(initial["product"]["diff_summary"]["files_added"], ["product.txt"])
        self.assertEqual(initial["delivery"][0]["kind"], "failure")
        self.assertEqual(initial["delivery"][0]["state"], "unsupported")
        self.assertEqual(initial["completion_notification"]["state"], "unsupported")

        failed = self.cli("project", "recheck", tid)
        self.assertEqual((failed["status"], failed["reason"]), ("blocked", "CHECKS_FAILED"))
        self.assertEqual(failed["product"], initial["product"])
        self.assertNotEqual(failed["execution"]["run_id"], initial_run)
        self.assertEqual(failed["run_history"][-1]["error_code"], "CHECKS_FAILED")
        self.assertEqual([n["kind"] for n in failed["delivery"]], ["failure", "failure"])
        self.assertEqual(self.cli("accept", tid, expected=4)["code"], "CHECKS_REQUIRED")

        self.gate.touch()
        (Path(failed["product"]["worktree"]) / "artifact").touch()
        passed = self.cli("project", "recheck", tid, "--checks-only")
        self.assertEqual((passed["status"], passed["reason"], passed["next_step"]), ("completed", None, None))
        self.assertEqual(passed["spec_sha256"], initial["spec_sha256"])
        self.assertEqual(passed["product"]["branch"], initial["product"]["branch"])
        self.assertEqual(self.spec.read_bytes(), frozen_bytes)

        history = self.cli("status", tid, "--check-history")
        rounds = history["check_history"]
        self.assertEqual([(r["run_id"], r["attempt"]) for r in rounds], [
            (initial_run, 1), (initial_run, 2), (failed["execution"]["run_id"], 1),
            (passed["execution"]["run_id"], 1),
        ])
        self.assertEqual([[c["state"] for c in r["checks"]] for r in rounds],
                         [["passed", "failed"], ["failed", "failed"], ["failed", "failed"], ["passed", "passed"]])
        self.assertEqual(rounds[1]["checks"][0]["diagnostic"],
                         {"command_index": 2, "code": "PROCESS_ERROR", "returncode": 1})
        self.assertEqual(rounds[1]["checks"][1]["diagnostic"]["returncode"], 7)
        self.assertEqual(history["checks"], passed["checks"])
        self.assertNotEqual(rounds[0]["checks"][0]["receipt_id"], rounds[1]["checks"][0]["receipt_id"])
        trace = self.cli("project", "trace", tid)
        self.assertEqual([e["detail"] for e in trace["events"] if e["kind"] == "checks_finished"], [
            {"attempt": 1, "passed": False, "failed_criteria": ["gate"]},
            {"attempt": 2, "passed": False, "failed_criteria": ["artifact", "gate"]},
            {"attempt": 1, "passed": False, "failed_criteria": ["artifact", "gate"]},
            {"attempt": 1, "passed": True, "failed_criteria": []},
        ])
        self.assertNotIn("synthetic-secret-not-public", json.dumps([history, trace]))
        self.assertNotIn(str(self.gate), json.dumps([history, trace]))

        self.store.save_checks(tid, initial_run, rounds[0]["checks"], attempt=1, passed=False)
        with self.assertRaises(TaskError) as conflicting:
            self.store.save_checks(tid, initial_run, rounds[3]["checks"], attempt=1, passed=True)
        self.assertEqual(conflicting.exception.code, "STATE_CORRUPT")
        self.store = Store(self.store.db_file)
        self.assertEqual(self.cli("status", tid, "--check-history")["check_history"], rounds)
        self.assertEqual(self.cli("project", "trace", tid), trace)

    def test_legacy_rows_remain_readable_and_recoverable(self):
        self.gate.touch()
        self.configure(criteria=[("gate", [self.gate_command()])], review=True)
        initial = self.submit(review=approve)
        resumable = self.submit(review=approve)
        tid, rid = initial["task_id"], initial["execution"]["run_id"]
        acceptance = self.cli("accept", tid)["acceptance"]
        for view in (initial, resumable):
            self.store.update_task(view["task_id"], reason="CHECKS_FAILED")
        notices, runs = self.store.list_notifications(tid), self.store.list_runs(tid)
        with sqlite3.connect(self.store.db_file) as con:
            con.execute("PRAGMA user_version = 2")
            con.execute("DROP INDEX idx_checks_attempt")
            for table, columns in {
                "checks": ("attempt", "diagnostic_json"),
                "reviews": ("product_id", "reviewer_sha256"),
                "runs": ("worker_timed_out",),
            }.items():
                for column in columns:
                    con.execute(f"ALTER TABLE {table} DROP COLUMN {column}")
            con.execute(
                "UPDATE checks SET state='failed', receipt_id='old-receipt', output_excerpt='old-private-output'",
            )
            con.execute("""UPDATE events SET detail_json = '{"attempt":1,"passed":false}'
                           WHERE kind = 'checks_finished'""")

        for _ in range(2):
            self.store = Store(self.store.db_file)
            view = self.cli("status", tid, "--check-history")
            self.assertEqual((view["status"], view["reason"]), ("blocked", "CHECKS_FAILED"))
            self.assertTrue(view["legacy_advisory_completion"])
            self.assertEqual(view["legacy_acceptance"], acceptance)
            self.assertEqual(view["acceptance"]["disposition"], "not_recorded")
            self.assertEqual(view["product"], initial["product"])
            self.assertEqual(view["checks"][0]["receipt_id"], "old-receipt")
            self.assertEqual(view["check_history"], [{"run_id": rid, "attempt": None, "checks": [
                {"criterion_id": "gate", "state": "failed", "receipt_id": "old-receipt", "diagnostic": None}]}])
            self.assertNotIn("old-private-output", json.dumps(view))
            self.assertEqual(self.store.get_task(tid)["status"], "completed")
            self.assertIsNone(self.store.latest_review(tid)["product_id"])
            self.assertEqual(self.store.list_runs(tid), runs)
            self.assertEqual(self.store.list_notifications(tid), notices)
            with sqlite3.connect(self.store.db_file) as con:
                self.assertEqual(con.execute("PRAGMA user_version").fetchone(), (SCHEMA_VERSION,))
                self.assertEqual(con.execute("PRAGMA integrity_check").fetchone(), ("ok",))
                self.assertEqual(con.execute("PRAGMA foreign_key_check").fetchall(), [])
                self.assertEqual(con.execute("SELECT output_excerpt FROM checks WHERE run_id=?", (rid,)).fetchone(),
                                 ("old-private-output",))

        self.assertTrue(all(t["status"] == "blocked" for t in self.cli("list")["tasks"]))
        self.assertNotIn("UNHANDLED_FAILURE", watchdog.findings(watchdog.collect(self.store, tid)))
        self.assertEqual(self.cli("accept", tid, expected=4)["code"], "CHECKS_REQUIRED")
        self.assertEqual(self.cli("project", "cleanup", tid, "--confirm", expected=4)["code"], "CLEANUP_BLOCKED")
        self.assertEqual(self.cli("project", "recheck", tid, "--checks-only")["reason"], "REVIEW_REQUIRED")
        self.assertEqual(self.cli("project", "recheck", tid, review=approve)["status"], "completed")
        self.assertEqual(self.store.list_runs(tid)[:-2], runs)
        self.assertEqual(self.store.list_notifications(tid), notices)
        self.assertEqual(self.cli("status", tid, "--check-history")["check_history"][0]["attempt"], None)
        self.assertEqual(self.cli("resume", resumable["task_id"], "--foreground", worker=complete,
                                  review=approve)["status"], "completed")

    def test_checks_only_requires_review_for_the_exact_product_and_config(self):
        self.configure(criteria=[("gate", [self.gate_command()])], review=True)
        reviewer = Mock(side_effect=approve)
        initial = self.submit(review=reviewer)
        tid = initial["task_id"]
        self.gate.touch()
        checking = self.cli("project", "recheck", tid, "--checks-only", review=reviewer)
        self.assertEqual((checking["status"], checking["reason"]), ("blocked", "REVIEW_REQUIRED"))
        reviewer.assert_not_called()

        approved = self.cli("project", "recheck", tid, review=reviewer)
        self.assertEqual(approved["status"], "completed")
        reviewer.assert_called_once()
        self.gate.unlink()
        self.assertEqual(self.cli("project", "recheck", tid, "--checks-only")["reason"], "CHECKS_FAILED")
        self.gate.touch()
        self.assertEqual(self.cli("project", "recheck", tid, "--checks-only")["status"], "completed")

        (Path(approved["product"]["worktree"]) / "changed.txt").touch()
        self.assertEqual(self.cli("project", "recheck", tid, "--checks-only")["reason"], "REVIEW_REQUIRED")
        (Path(approved["product"]["worktree"]) / "changed.txt").unlink()
        self.cli("agent", "reviewer", tid, "--kind", "codex", "--model", "new-model")
        self.assertEqual(self.cli("project", "recheck", tid, "--checks-only")["reason"], "REVIEW_REQUIRED")

    def test_recheck_keeps_reviewer_rejection_and_mutation_distinct(self):
        self.configure(review=True)

        def reject(req):
            return ReviewResult(ok=True, code="OK", verdict=_verdict("request_changes", [blocker()]))

        initial = self.submit(review=reject)
        tid = initial["task_id"]
        self.assertEqual(initial["reason"], "REVIEW_CHANGES_REQUESTED")
        rechecked = self.cli("project", "recheck", tid, "--checks-only")
        self.assertEqual((rechecked["status"], rechecked["reason"]), ("blocked", "REVIEW_CHANGES_REQUESTED"))

        def mutate(req):
            (req.worktree / "new-file").touch()
            return approve(req)

        rechecked = self.cli("project", "recheck", tid, review=mutate)
        self.assertEqual((rechecked["status"], rechecked["reason"]), ("blocked", "MUTATION_VIOLATION"))
        self.assertEqual(self.cli("project", "recheck", tid, "--checks-only")["reason"], "REVIEW_REQUIRED")

    def test_stop_wins_before_failed_recheck_settlement(self):
        self.configure(criteria=[("gate", [self.gate_command()])])
        initial = self.submit()
        tid = initial["task_id"]
        settle = self.store.settle_owned_run

        def stop_before_settlement(*args, **kwargs):
            executor.request_stop(self.store, tid)
            return settle(*args, **kwargs)

        with patch.object(self.store, "settle_owned_run", side_effect=stop_before_settlement):
            rechecked = self.cli("project", "recheck", tid)
        self.assertEqual((rechecked["status"], rechecked["reason"]), ("stopped", "STOPPED"))
        self.assertEqual(rechecked["run_history"][-1]["outcome"], "stopped")
        self.assertEqual(rechecked["delivery"], initial["delivery"])

    def test_exception_settles_non_panel_recheck(self):
        initial = self.submit()
        tid = initial["task_id"]
        for error, reason in ((TaskError("PRODUCT_CHANGED"), "PRODUCT_CHANGED"),
                              (OSError("synthetic"), "INTERNAL_ERROR"),
                              (ValueError("synthetic"), "INTERNAL_ERROR"),
                              (sqlite3.OperationalError("synthetic"), "INTERNAL_ERROR"),
                              (subprocess.SubprocessError("synthetic"), "INTERNAL_ERROR")):
            with (self.subTest(error=type(error)),
                  patch("ato.executor._recheck", side_effect=error), self.assertRaises(type(error))):
                executor.recheck(self.store, tid)
            task = self.store.get_task(tid)
            run = self.store.get_run(task["active_run_id"])
            self.assertEqual((task["status"], task["reason"]), ("blocked", reason))
            self.assertEqual((run["phase"], run["error_code"]), ("settled", reason))

    def test_worker_block_cannot_overwrite_stop(self):
        settle = self.store.settle_owned_run

        def stop_before_settlement(task_id, run_id, **kwargs):
            current = self.store.get_task(task_id)
            self.store.update_task(task_id, stop_requested=True, expected_revision=current["revision"])
            return settle(task_id, run_id, **kwargs)

        with patch.object(self.store, "settle_owned_run", side_effect=stop_before_settlement) as settle_block:
            result = self.submit(worker=lambda req: WorkerResult("blocked", "Synthetic worker block"))
        self.assertEqual(settle_block.call_args.kwargs["reason"], "WORKER_BLOCKED")
        self.assertEqual((result["status"], result["reason"]), ("stopped", "STOPPED"))
        run = self.store.get_run(result["execution"]["run_id"])
        self.assertEqual((run["phase"], run["outcome"]), ("settled", "stopped"))
        self.assertEqual(self.store.list_notifications(result["task_id"]), [])

    def test_checks_that_edit_protected_path_block_execution_and_recheck(self):
        self.configure(criteria=[("writes", [[sys.executable, "-c",
            "from pathlib import Path; Path('README.md').write_text('check edit')"]])])
        raw = json.loads(self.spec.read_text())
        raw["guardrails"] = {"protected_paths": ["README.md"]}
        self.spec.write_text(json.dumps(raw))
        initial = self.submit()
        tid = initial["task_id"]
        self.assertEqual((initial["status"], initial["reason"]), ("blocked", "GUARDRAIL_VIOLATION"))
        (Path(initial["product"]["worktree"]) / "README.md").write_bytes((self.repo / "README.md").read_bytes())
        rechecked = self.cli("project", "recheck", tid)
        self.assertEqual((rechecked["status"], rechecked["reason"]), ("blocked", "GUARDRAIL_VIOLATION"))
        violations = [event for event in self.store.list_events(tid) if event["kind"] == "guardrail_violation"]
        self.assertEqual(len(violations), 2)

    def test_historical_worker_timeout_streak_survives_recheck_and_unlimited_resume(self):
        self.configure(review=True)
        initial = self.submit(worker=timeout)
        tid = initial["task_id"]
        second = self.cli("resume", tid, "--foreground", "--timeout-seconds", "600", worker=timeout)
        first_run = initial["execution"]["run_id"]
        second_run = second["execution"]["run_id"]
        with self.store.tx() as con:
            for run_id, source in ((first_run, "default"), (second_run, "resume_override")):
                con.execute("""UPDATE runs SET worker_timed_out=1, timeout_seconds=600, timeout_source=?
                               WHERE id=? AND phase='settled' AND error_code='TIMEOUT'""", (source, run_id))
        old_runs = self.store.list_runs(tid)

        with patch("ato.product.run_bounded_subprocess") as run_check:
            self.assertEqual(self.cli("project", "recheck", tid, expected=4)["code"], "IMPLEMENTATION_REQUIRED")
        run_check.assert_not_called()
        self.assertEqual(self.store.list_runs(tid), old_runs)

        self.store = Store(self.store.db_file)
        streak = self.cli("status", tid)["repeated_worker_timeout"]
        self.assertEqual((streak["count"], streak["timeout_seconds"], streak["timeout_source"]),
                         (2, 600, "resume_override"))
        self.assertEqual((streak["first_run_id"], streak["last_run_id"]), (first_run, second_run))
        self.assertEqual(streak["timeout_sources"], ["default", "resume_override"])
        self.assertIn(f"ato resume {tid}", streak["next_step"])

        def worker(req):
            self.assertIsNone(req.timeout_seconds)
            return complete(req)

        def reject(req):
            self.assertIsNone(req.timeout_seconds)
            return ReviewResult(ok=False, code="PROCESS_ERROR")

        resumed = self.cli("resume", tid, "--foreground", worker=worker, review=reject)
        self.assertEqual(resumed["reason"], "PROCESS_ERROR")
        self.assertIsNone(resumed["execution"]["execution_deadline"])
        self.assertFalse(resumed["run_history"][-1]["worker_timed_out"])
        self.assertIsNone(resumed["repeated_worker_timeout"])
        self.assertEqual(self.store.list_runs(tid)[:2], old_runs)
        self.assertEqual(resumed["spec_sha256"], initial["spec_sha256"])

    def test_codex_failure_notices_use_existing_policy_without_duplicate_watchdog_notices(self):
        session = "11111111-2222-3333-4444-555555555555"
        with patch.dict(os.environ, {"ATO_SUBMISSION_KIND": "codex", "CODEX_THREAD_ID": session}), \
                patch("ato.codex_notify.session_path", return_value=str(self.base / "synthetic.jsonl")):
            self.configure(criteria=[("gate", [self.gate_command()])])
            initial = self.submit()
            tid = initial["task_id"]
            for args, worker in ((("project", "recheck", tid), None), (("resume", tid, "--foreground"), complete)):
                result = self.cli(*args, worker=worker)
                sample = watchdog.collect(self.store, tid)
                state, alerts = watchdog.reduce_sample(None, [], sample)
                self.store.save_watchdog(tid, state, alerts)
                watchdog.sync_alert_notifications(self.store, tid)
                watchdog.sync_alert_notifications(self.store, tid)
                self.assertEqual(self.store.get_watchdog(tid)[1][0]["notification_state"], "cancelled")
                self.assertEqual(sample["run_id"], result["execution"]["run_id"])

        notices = self.store.list_notifications(tid)
        self.assertEqual([n["kind"] for n in notices], ["failure", "failure", "failure"])
        self.assertEqual(len({n["dedupe_key"] for n in notices}), 3)
        receipts = [f"aaaaaaaa-bbbb-cccc-dddd-{i:012x}" for i in range(3)]
        sender = Mock(side_effect=[(True, receipt, "") for receipt in receipts])
        self.assertEqual(observer.dispatch_pending(self.store, sender=sender)["sent"], 3)
        self.assertEqual({row["receipt_id"] for row in self.store.list_notifications(tid)}, set(receipts))
        self.assertEqual(observer.dispatch_pending(self.store, sender=sender)["sent"], 0)
        self.assertEqual(sender.call_count, 3)
        self.assertTrue(all(call.args[1] == session for call in sender.call_args_list))

        config.save_settings({"muted_repos": [str(self.repo)]})
        self.assertEqual(self.cli("project", "recheck", tid)["delivery"][-1]["state"], "muted")
        self.assertEqual(self.store.pending_notifications(), [])
