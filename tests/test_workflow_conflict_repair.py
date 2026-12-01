"""Drive real local DAG conflicts using temporary products and origin sessions."""
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
from threading import Event, Thread
from unittest.mock import patch

from ato import observer, worktree
from ato.adapters.base import WorkerResult, run_bounded_subprocess
from ato.spec import TaskError
from ato.workflows import conflict_repair
from ato.workflows.engine import Engine
from ato.workflows.interfaces import child_view
from test_workflows import WorkflowFixture, specification

SESSION = "8b30d075-d02c-42c9-a355-2ef6ce607146"
MESSAGE = "52a1a260-3c61-4a0d-8c6c-ed51fb96ac70"


class ConflictRepairTests(WorkflowFixture):
    def setup_conflict(self, *, allowed=None, compatible=False, mock_isolation=True):
        home = Path(os.environ["CODEX_HOME"])
        home.mkdir()
        rollout = home / "rollout.jsonl"
        rollout.write_text(json.dumps({"payload": {"id": SESSION}}) + "\n")
        with sqlite3.connect(home / "state_1.sqlite") as con:
            con.execute("CREATE TABLE threads(id TEXT PRIMARY KEY, rollout_path TEXT)")
            con.execute("INSERT INTO threads VALUES (?,?)", (SESSION, str(rollout)))
        base = "old-left\nold-right\n" if compatible else "base\n"
        variants = ("left\nold-right\n", "old-left\nright\n") if compatible else ("left\n", "right\n")
        (self.repo / "collision.txt").write_text(base)
        worktree.git_run(self.repo, "add", "collision.txt")
        worktree.git_run(self.repo, "commit", "-m", "conflict fixture")
        raw = specification(self.repo)
        raw["children"] = [x for x in raw["children"] if x["child_key"] != "c"]
        raw["children"][-1]["depends_on"] = ["a", "b"]
        for child, side in zip(raw["children"], ("left", "right")):
            child["worker_contract"]["acceptance"][0]["checks"] = [
                ["/usr/bin/grep", "-Fqx", "-e", side, "--", "collision.txt"]]
        identity = self.submit(raw, origin=("codex", SESSION))
        if allowed is not None:
            os.environ["ATO_CONFLICT_REPAIR_PARENTS"] = identity if allowed else ""
        self.engine.tick(identity)
        for node, contents in zip(("a", "b"), variants):
            def edit(request):
                (request.worktree / "collision.txt").write_text(contents)
                return WorkerResult("completed", "fixture")
            self.finish(identity, node, edit)
        state = self.engine.tick(identity)
        join = state["nodes"]["join"]
        self.assertEqual(join["state"], "integration_conflict")
        self.assertIsNone(join["run_id"])
        self.wt = Path(join["manifest"]["integration"]["worktree_path"])
        self.recorded = join["manifest"]["conflict"]
        if mock_isolation:
            self.enterContext(patch.object(conflict_repair, "worker_command", return_value=Path("/usr/bin/true")))
            self.enterContext(patch.object(conflict_repair, "isolated_check", side_effect=self.offline_check))
        return identity

    @staticmethod
    def offline_check(argv, **kwargs):
        # Keep even instant checks alive until run_bounded_subprocess records the
        # synthetic process identity. The runner sends stdin after that callback.
        launch = "import os, sys; sys.stdin.read(1); os.execvp(sys.argv[1], sys.argv[1:])"
        return run_bounded_subprocess([sys.executable, "-c", launch, *argv], env={"PATH": os.defpath},
                                      prompt="1", **kwargs)

    def provider(self, _program, request, *, cwd, **_kwargs):
        self.assertFalse(list(cwd.iterdir()))
        self.assertEqual(request["files"], {"collision.txt": {"base": "base\n", "ours": "left\n", "theirs": "right\n"}})
        return 0, b'{"status":"resolved","files":{"collision.txt":"left\\nright\\n"}}', b"", "OK"

    def restart(self):
        self.engine = Engine(self.tasks)
        self.enterContext(patch.object(self.engine.backend, "launch"))

    def notices(self, identity):
        from ato.workflows.conflict_notice import history
        return history(self.engine.store.get(identity))

    def repair_status(self, identity):
        return child_view(self.engine, self.engine.store.get(identity), self.engine.status(identity), "join")["conflict_repair"]

    def test_installed_driver_repairs_adjacent_changes_and_continues(self):
        identity = self.setup_conflict(compatible=True, mock_isolation=False)
        self.assertTrue(worktree.git_run(self.wt, "ls-files", "-u")[0])
        self.assertIn(identity, [row["id"] for row in self.engine.store.list_active()])
        self.assertNotIn("ATO_CONFLICT_REPAIR_PARENTS", os.environ)
        self.assertNotIn("ATO_CONFLICT_REPAIR_WORKER", os.environ)
        install = Path(__file__).resolve().parents[1] / "install.sh"
        venv = self.root / "venv"
        installed = subprocess.run(["/bin/sh", str(install), "--venv-dir", str(venv), "--bin-dir", str(self.root / "bin")],
                                   cwd=self.root, env=dict(os.environ, HOME=str(self.root), ATO_INSTALL_PYTHON=sys.executable),
                                   capture_output=True, text=True)
        self.assertEqual(installed.returncode, 0, installed.stderr)
        driver = """
import sys
from pathlib import Path
from ato.store import Store
from ato.workflows.engine import Engine
assert Path(sys.prefix) in Path(sys.modules['ato'].__file__).parents
Engine(Store(Path(sys.argv[1]))).tick(sys.argv[2], return_status=False)
"""
        tick = subprocess.run([str(venv / "bin/python"), "-c", driver, str(self.tasks.db_file), identity],
                              cwd=self.root, capture_output=True, text=True)
        self.assertEqual(tick.returncode, 0, tick.stderr)
        join = self.node(identity, "join")
        repair = self.repair_status(identity)
        self.assertEqual((repair["state"], repair["program"]), ("resolved", "builtin-text-v1"))
        self.assertTrue(repair["checks_sha256"])
        self.assertEqual(join["state"], "pending")
        self.assertEqual((self.wt / "collision.txt").read_text(), "left\nright\n")
        self.assertEqual(worktree.git_text(self.wt, "show", "-s", "--format=%P", repair["commit"]).split(),
                         [self.recorded["previous_head"], self.recorded["commit"]])
        self.assertEqual(self.drain(identity)["status"], "completed")
        self.assertEqual(self.notices(identity), [])

    def test_unavailable_explicit_worker_never_falls_back_or_retries(self):
        identity = self.setup_conflict(compatible=True, mock_isolation=False)
        os.environ["ATO_CONFLICT_REPAIR_WORKER"] = "grep"
        self.engine.tick(identity)
        receipt = self.repair_status(identity)
        self.assertEqual(receipt, {"state": "unavailable", "reason": "REPAIR_WORKER_UNAVAILABLE"})
        del os.environ["ATO_CONFLICT_REPAIR_WORKER"]
        self.assertNotIn(identity, [row["id"] for row in self.engine.store.list_active()])
        self.engine.tick(identity)
        self.assertEqual(self.repair_status(identity), receipt)
        self.assertIn("REPAIR_WORKER_UNAVAILABLE", observer_body(self.tasks))
        self.assertEqual(observer_body(self.tasks), "")
        self.assertTrue(worktree.git_run(self.wt, "ls-files", "-u")[0])

    def test_explicit_worker_absolute_path_precedes_builtin_outside_worktrees(self):
        if not conflict_repair._seatbelt_available():
            return
        os.environ["ATO_CONFLICT_REPAIR_WORKER"] = "/usr/bin/true"
        self.assertEqual(conflict_repair.worker_command(self.repo), Path("/usr/bin/true").resolve())
        program = self.repo / "worker"
        program.write_text("#!/bin/sh\n")
        program.chmod(0o700)
        os.environ["ATO_CONFLICT_REPAIR_WORKER"] = str(program)
        self.assertIsNone(conflict_repair.worker_command(self.repo))

    def test_invalid_text_is_classified_as_unsupported_conflict_material(self):
        for data in (b"binary\0text", b"invalid\xff"):
            with self.subTest(data=data), self.assertRaises(conflict_repair.RepairError) as caught:
                conflict_repair._repair_text(data)
            self.assertEqual(caught.exception.code, "REPAIR_UNSUPPORTED_PATH")

    def test_legacy_missing_worker_reopens_and_retains_receipt(self):
        identity = self.setup_conflict(compatible=True, mock_isolation=False)
        os.environ["ATO_CONFLICT_REPAIR_WORKER"] = "missing"
        self.engine.tick(identity)
        row = self.engine.store.get(identity)
        receipt = conflict_repair.current(row, row["state"]["nodes"]["join"])
        del receipt["selection_version"]
        with self.engine.store.lease(identity):
            self.engine.store.save(row)
        del os.environ["ATO_CONFLICT_REPAIR_WORKER"]
        self.assertIn(identity, [row["id"] for row in self.engine.store.list_active()])
        self.engine.tick(identity)
        row = self.engine.store.get(identity)
        new = row["state"]["nodes"]["join"]["conflict_repairs"][receipt["key"]]
        self.assertEqual((new["state"], new["program"], new["previous"]), ("resolved", "builtin-text-v1", receipt))
        self.assertEqual(observer_body(self.tasks), "")

    def test_ready_replays_after_git_apply_and_keeps_both_histories(self):
        identity = self.setup_conflict()
        with patch.object(conflict_repair, "isolated_worker", side_effect=self.provider) as worker:
            with patch.object(self.engine, "_plan_resolve", side_effect=KeyboardInterrupt):
                with self.assertRaises(KeyboardInterrupt):
                    self.engine.tick(identity)
            commit = worktree.git_text(self.wt, "rev-parse", "HEAD")
            self.assertEqual(worktree.git_text(self.wt, "show", "-s", "--format=%P", commit).split(),
                             [self.recorded["previous_head"], self.recorded["commit"]])
            self.assertEqual((self.wt / "collision.txt").read_text(), "left\nright\n")
            self.assertEqual(self.notices(identity), [])
            self.restart()
            child = self.engine.tick(identity)["nodes"]["join"]
            self.assertEqual(child["state"], "pending")
            self.assertEqual(child["manifest"]["resolution"]["commit"], commit)
            complete = self.drain(identity)
            self.assertEqual(complete["status"], "completed")
            self.assertEqual(worker.call_count, 1)
            self.assertEqual(self.notices(identity), [])

    def test_failed_host_check_and_disconnect_notify_once(self):
        identity = self.setup_conflict()
        with patch.object(conflict_repair, "isolated_worker",
                          return_value=(0, b'{"status":"resolved","files":{"collision.txt":"left"}}', b"", "OK")) as worker:
            self.engine.tick(identity)
            self.restart()
            self.engine.tick(identity)
            self.assertEqual(worker.call_count, 1)
        self.assertIn("<<<<<<<", (self.wt / "collision.txt").read_text())
        delivered = []
        def disconnected(*args, **_kwargs):
            delivered.append(args[1:])
            raise OSError("synthetic disconnect")
        observer.dispatch_pending(self.tasks, sender=disconnected)
        observer.dispatch_pending(self.tasks, sender=disconnected)
        self.assertEqual(len(delivered), 1)
        self.assertEqual(delivered[0][0], SESSION)
        self.assertIn("REPAIR_CHECKS_FAILED", delivered[0][1])
        self.assertEqual(self.notices(identity)[0]["state"], "unknown")

    def test_ambiguity_sends_once_for_verified_origin(self):
        identity = self.setup_conflict(mock_isolation=False)
        self.engine.tick(identity)
        self.engine.tick(identity)
        self.assertEqual(self.repair_status(identity)["program"], "builtin-text-v1")
        self.assertTrue(worktree.git_run(self.wt, "ls-files", "-u")[0])
        def send(_home, target, text, **_kwargs):
            self.assertEqual(target, SESSION)
            self.assertIn("REPAIR_AMBIGUOUS", text)
            return True, MESSAGE, ""
        self.assertEqual(observer.dispatch_pending(self.tasks, sender=send)["sent"], 1)
        self.assertEqual(observer.dispatch_pending(self.tasks, sender=send)["sent"], 0)
        self.assertEqual(self.notices(identity)[0]["state"], "sent")

    def test_historical_unapproved_conflict_can_be_enabled_without_duplicate_dispatch(self):
        identity = self.setup_conflict(allowed=False)
        with patch.object(conflict_repair, "isolated_worker", side_effect=self.provider) as worker:
            self.assertIn(identity, [row["id"] for row in self.engine.store.list_active()])
            self.engine.tick(identity)
            worker.assert_not_called()
            self.assertEqual(self.notices(identity)[0]["state"], "pending")
            del os.environ["ATO_CONFLICT_REPAIR_PARENTS"]
            self.restart()
            self.assertIn(identity, [row["id"] for row in self.engine.store.list_active()])
            self.engine.tick(identity)
            self.engine.tick(identity)
            self.assertEqual(worker.call_count, 1)
        self.assertEqual(observer.dispatch_pending(self.tasks, sender=lambda *_a, **_k: self.fail("stale notice"))["sent"], 0)
        self.assertEqual(self.notices(identity)[0]["state"], "cancelled")

    def test_stop_and_concurrent_tick_do_not_publish(self):
        identity = self.setup_conflict()
        started, resume = Event(), Event()
        errors = []
        def slow(*args, **kwargs):
            started.set()
            self.assertTrue(resume.wait(10))
            return self.provider(*args, **kwargs)
        def drive():
            try:
                self.engine.tick(identity)
            except BaseException as exc:
                errors.append(exc)
        with patch.object(conflict_repair, "isolated_worker", side_effect=slow) as worker:
            driver = Thread(target=drive)
            driver.start()
            self.assertTrue(started.wait(10))
            try:
                with self.assertRaises(TaskError) as busy:
                    Engine(self.tasks).tick(identity)
                self.assertEqual(busy.exception.code, "BUSY")
                self.engine.store.stop(identity)
            finally:
                resume.set()
                driver.join(10)
            self.assertFalse(driver.is_alive())
            self.assertEqual(errors, [])
            self.assertEqual(worker.call_count, 1)
        self.restart()
        self.assertEqual(self.engine.tick(identity)["status"], "stopped")
        self.assertEqual(worktree.git_text(self.wt, "rev-parse", "HEAD"), self.recorded["previous_head"])
        self.assertEqual(self.notices(identity), [])

    def test_operator_edit_during_worker_rejects_verified_candidate(self):
        identity = self.setup_conflict()
        def edited(*args, **kwargs):
            (self.wt / "collision.txt").write_text("operator resolution\n")
            return self.provider(*args, **kwargs)
        with patch.object(conflict_repair, "isolated_worker", side_effect=edited) as worker:
            self.engine.tick(identity)
            self.restart()
            state = self.engine.tick(identity)["nodes"]["join"]
            self.assertEqual(worker.call_count, 1)
        self.assertEqual(state["state"], "integration_conflict")
        self.assertIsNone(state["run_id"])
        self.assertEqual((self.wt / "collision.txt").read_text(), "operator resolution\n")
        self.assertEqual(worktree.git_text(self.wt, "rev-parse", "HEAD"), self.recorded["previous_head"])
        self.assertIn("REPAIR_STALE", observer_body(self.tasks))

    def test_new_owner_cannot_publish_ready_candidate(self):
        identity = self.setup_conflict()
        with patch.object(conflict_repair, "isolated_worker", side_effect=self.provider) as worker:
            with patch.object(conflict_repair, "_apply", side_effect=KeyboardInterrupt):
                with self.assertRaises(KeyboardInterrupt):
                    self.engine.tick(identity)
            with self.engine.store.tx() as con:
                con.execute("UPDATE workflows SET owner='new-owner' WHERE id=?", (identity,))
            self.restart()
            node = self.engine.tick(identity)["nodes"]["join"]
            self.assertEqual(worker.call_count, 1)
        self.assertEqual(node["state"], "integration_conflict")
        self.assertEqual(worktree.git_text(self.wt, "rev-parse", "HEAD"), self.recorded["previous_head"])
        self.assertEqual(self.notices(identity), [])

    def test_unverified_session_never_reaches_sender(self):
        identity = self.setup_conflict()
        (Path(os.environ["CODEX_HOME"]) / "state_1.sqlite").unlink()
        with patch.object(conflict_repair, "isolated_worker", return_value=(0, b'{"status":"needs_input"}', b"", "OK")):
            self.engine.tick(identity)
        stats = observer.dispatch_pending(self.tasks, sender=lambda *_a, **_k: self.fail("unverified origin"))
        self.assertEqual(stats["unsupported"], 1)
        self.assertEqual(self.notices(identity)[0]["state"], "unsupported")

    def test_operator_edits_fence_proposal_and_crash_does_not_redispatch(self):
        identity = self.setup_conflict()
        def crashed(*args, **kwargs):
            (self.wt / "collision.txt").write_text("operator resolution in progress\n")
            raise KeyboardInterrupt
        with patch.object(conflict_repair, "isolated_worker", side_effect=crashed) as worker:
            with self.assertRaises(KeyboardInterrupt):
                self.engine.tick(identity)
            self.restart()
            self.engine.tick(identity)
            self.engine.tick(identity)
            self.assertEqual(worker.call_count, 1)
        self.assertEqual((self.wt / "collision.txt").read_text(), "operator resolution in progress\n")
        self.assertIn("REPAIR_DELIVERY_UNKNOWN",
                      observer_body(self.tasks))


def observer_body(tasks):
    bodies = []
    observer.dispatch_pending(tasks, sender=lambda _home, _target, body, **_kwargs:
                              (bodies.append(body) is None, MESSAGE, ""))
    return "\n".join(bodies)
