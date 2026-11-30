"""Synthetic local workflow coverage. Never uses installed homes or real providers.

These tests are delivery artifacts; execution requires the operator's separate authorization.
"""
from copy import deepcopy
import json
import os
import sqlite3
from pathlib import Path
import sys
from tempfile import TemporaryDirectory
from threading import Barrier, Event, Thread
import unittest
from unittest.mock import patch

from ato import config, executor, product, worktree
from ato.adapters.base import WorkerResult
from ato.spec import TaskError
from ato.store import Store
from ato.workflows import daemon, products, runner
from ato.workflows.engine import Engine, CAPACITY
from ato.workflows.interfaces import execution_evidence
from ato.workflows.spec import FINAL, digest, normalize
from ato.workflows.store import WorkflowStore, membership
from test_core_and_store import init_repo


def contract(name, *, manual=False, agent="codex"):
    criterion = ({"id": "human", "kind": "manual", "description": "Inspect exact synthetic product"} if manual else
                 {"id": "host", "kind": "command", "description": "Independent synthetic check",
                  "checks": [[sys.executable, "-c", "pass"]]})
    return {"objective": name, "scope": "Synthetic repository", "authorization": "Temporary local fixture only",
            "agent": {"kind": agent}, "timeout_seconds": 30, "acceptance": [criterion]}


def specification(repo, *, manual=False):
    return {"schema_version": 1, "repo": str(repo), "base_ref": "HEAD", "max_parallel": 2,
            "worker_contract": contract("Integrated result", manual=manual),
            "children": [{"child_key": name, "depends_on": deps, "worker_contract": contract(name, agent=agent)}
                      for name, deps, agent in (("a", [], "codex"), ("b", [], "claude"),
                                                ("c", [], "pi"), ("join", ["a", "b", "c"], "cursor"))]}


class WorkflowFixture(unittest.TestCase):
    def setUp(self):
        self.tmp = self.enterContext(TemporaryDirectory(prefix="ato-workflow-test-"))
        self.root = Path(self.tmp).resolve()
        self.enterContext(patch.dict(os.environ, {"PATH": os.defpath, "ATO_HOME": str(self.root / "ato"),
                                                  "CODEX_HOME": str(self.root / "codex")}, clear=True))
        self.repo = init_repo(self.root / "repo")
        self.tasks = Store(self.root / "ato/v2/ato.db")
        self.engine = Engine(self.tasks)
        self.launch = self.enterContext(patch.object(self.engine.backend, "launch"))
        self.enterContext(patch("ato.workflows.daemon.start"))
        self.enterContext(patch("ato.executor.get_worker_runner", side_effect=AssertionError("No provider allowed")))
        self.enterContext(patch("ato.reviewer.get_reviewer_runner", side_effect=AssertionError("No provider allowed")))

    def submit(self, raw=None, *, origin=None):
        return self.engine.submit(self.repo, raw or specification(self.repo), key="fixture", origin=origin)["task_id"]

    def node(self, identity, name):
        return self.engine.status(identity)["nodes"][name]

    def finish(self, identity, name, effect=None, reviewer=None):
        node = self.node(identity, name)
        def worker(request):
            if effect:
                return effect(request)
            (request.worktree / (name + ".txt")).write_text(name)
            return WorkerResult("completed", "Synthetic change")
        runner.run(self.tasks, identity, name, node["run_id"], worker_runner=worker, reviewer_runner=reviewer)

    def drain(self, identity):
        for _ in range(20):
            state = self.engine.tick(identity)
            for name, node in state["nodes"].items():
                if node["state"] == "launching":
                    self.finish(identity, name)
            if state["status"] in {"completed", "waiting_input"}:
                return state
        self.fail("Synthetic workflow did not settle")


class WorkflowTests(WorkflowFixture):
    def test_local_cli_pages_child_and_final_trace_with_parent_selectors(self):
        from test_execution_and_cli import run_cli

        identity = self.submit()
        state = self.drain(identity)
        for name in ("a", FINAL):
            with self.subTest(name=name):
                member = state["nodes"][name]["task_id"]
                old = self.tasks.list_events(member)[-1]["id"]
                for index in range(3):
                    self.tasks.append_event(member, "fixture", {"index": index})
                expected = self.tasks.list_events(member, cursor=old)
                addresses = [[member], [identity, "--child-task-id", member]]
                if name == FINAL:
                    addresses.append([identity])
                for address in addresses:
                    for op, section in (("trace", []), ("evidence", ["--section", "trace"])):
                        code, result = run_cli(["project", op, *address, *section, "--cursor", str(old),
                                                "--limit", "2"], store=self.tasks)
                        self.assertEqual(code, 0, result)
                        self.assertEqual(result["data"], {"task_id": member, "parent_task_id": identity,
                            "child_key": name, "events": expected[:2], "next_cursor": expected[1]["id"]})
                code, legacy = run_cli(["project", "trace", member], store=self.tasks)
                self.assertEqual(code, 0, legacy)
                self.assertEqual(set(legacy["data"]), {"task_id", "parent_task_id", "child_key", "events"})

    def test_invalid_dag_never_creates_task_or_worktree(self):
        raw = specification(self.repo)
        variants = []
        bad = deepcopy(raw); bad["children"][0]["depends_on"] = ["missing"]; variants.append(bad)
        bad = deepcopy(raw); bad["children"][0]["depends_on"] = ["join"]; variants.append(bad)
        bad = deepcopy(raw); bad["children"][1]["child_key"] = "a"; variants.append(bad)
        bad = deepcopy(raw); bad["max_parallel"] = True; variants.append(bad)
        bad = deepcopy(raw); bad["children"][0]["worker_contract"]["timeout_seconds"] = -1; variants.append(bad)
        bad = deepcopy(raw); bad["children"][0]["backend"] = "remote:node1"; variants.append(bad)
        bad = deepcopy(raw); bad["children"][0]["worker_contract"]["authorization"] = "Expanded authority"; variants.append(bad)
        bad = deepcopy(raw); bad["children"][0]["worker_contract"]["permissions"] = {"network_access": True}; variants.append(bad)
        bad = deepcopy(raw); bad["worker_contract"]["permissions"] = {"writable_roots": [str(self.root)]}; variants.append(bad)
        for value in variants:
            with self.subTest(value=value), self.assertRaises(TaskError):
                self.submit(value)
        self.assertEqual(self.tasks.list_tasks(), [])
        self.assertEqual(self.engine.store.list(), [])
        self.assertFalse(config.worktrees_dir().exists())

    def test_three_branches_join_exact_products_and_final_diff(self):
        identity = self.submit()
        first = self.engine.tick(identity)
        self.assertEqual(sum(n["state"] in CAPACITY for n in first["nodes"].values()), 2)
        self.assertEqual(first["nodes"]["c"]["state"], "pending")
        self.finish(identity, "a"); self.finish(identity, "b")
        self.engine.tick(identity)
        self.finish(identity, "c")
        self.engine.tick(identity)
        join = self.tasks.get_task(self.node(identity, "join")["task_id"])
        self.assertEqual({p.name for p in Path(join["worktree_path"]).glob("*.txt")}, {"a.txt", "b.txt", "c.txt"})
        self.finish(identity, "join")
        self.engine.tick(identity)
        self.finish(identity, FINAL)
        complete = self.engine.tick(identity)
        self.assertEqual(complete["status"], "completed")
        final = self.tasks.get_task(complete["nodes"][FINAL]["task_id"])
        self.assertEqual(final["base_commit"], complete["base_commit"])
        self.assertIn("a.txt", product.collect_diff(final)["summary"]["files_added"])
        self.assertEqual(worktree.git_text(self.repo, "rev-parse", "HEAD"), complete["base_commit"])
        notices = [n for n in self.tasks.list_notifications() if n["kind"] == "parent_task_completion"]
        self.engine.tick(identity)
        self.assertEqual(len(notices), 1)
        self.assertEqual(len([n for n in self.tasks.list_notifications() if n["kind"] == "parent_task_completion"]), 1)

    def test_parallel_workers_have_distinct_worktrees_and_agent_kinds(self):
        identity = self.submit(); self.engine.tick(identity)
        barrier, observed, errors = Barrier(2), [], []
        def effect(request):
            observed.append((request.kind, str(request.worktree)))
            barrier.wait(timeout=5)
            return WorkerResult("completed", "Parallel synthetic worker")
        def complete(name):
            try:
                self.finish(identity, name, effect)
            except BaseException as exc:
                errors.append(exc)
        threads = [Thread(target=complete, args=(name,)) for name in ("a", "b")]
        for thread in threads: thread.start()
        for thread in threads: thread.join(timeout=10)
        self.assertFalse(any(t.is_alive() for t in threads))
        self.assertEqual(errors, [])
        self.assertEqual({kind for kind, _ in observed}, {"codex", "claude"})
        self.assertEqual(len({path for _, path in observed}), 2)

    def test_repeat_tick_and_crash_after_task_create_reuse_ids(self):
        identity = self.submit()
        original = self.engine.backend.submit
        failed = False
        def crash(workflow, name):
            nonlocal failed
            run_id = original(workflow, name)
            if not failed:
                failed = True
                raise OSError("Synthetic crash after durable run creation")
            return run_id
        with patch.object(self.engine.backend, "submit", side_effect=crash):
            self.engine.tick(identity)
        self.engine.tick(identity)
        self.engine.tick(identity)
        self.assertEqual(len(self.tasks.list_tasks()), 2)
        for task in self.tasks.list_tasks():
            self.assertEqual(len(self.tasks.list_runs(task["id"])), 1)
        same = self.engine.submit(self.repo, specification(self.repo), key="fixture")
        self.assertEqual(same["task_id"], identity)
        with self.assertRaises(TaskError):
            self.engine.submit(self.repo, {**specification(self.repo), "max_parallel": 3}, key="fixture")

    def test_duplicate_runner_cannot_execute_twice(self):
        identity = self.submit(); self.engine.tick(identity)
        calls = []
        def effect(req):
            calls.append(req.task_id)
            return WorkerResult("completed", "Only once")
        self.finish(identity, "a", effect)
        self.finish(identity, "a", effect)
        self.assertEqual(len(calls), 1)

    def test_uncertain_launch_holds_capacity_until_explicit_stop(self):
        identity = self.submit(); self.engine.tick(identity)
        node = self.node(identity, "a")
        directory = config.ensure_private_dir(config.runtime_dir() / node["task_id"] / node["run_id"])
        (directory / "workflow-started").write_text("unresolved")
        state = self.engine.tick(identity)
        self.assertEqual(state["nodes"]["a"]["state"], "unknown")
        self.assertEqual(state["nodes"]["c"]["state"], "pending")
        with self.assertRaises(TaskError):
            self.engine.resume(identity)
        self.engine.stop(identity)
        self.engine.resume(identity)
        self.engine.tick(identity)
        self.assertEqual(self.node(identity, "a")["task_id"], node["task_id"])
        self.assertNotEqual(self.node(identity, "a")["run_id"], node["run_id"])

    def test_stop_intent_during_admission_prevents_provider(self):
        identity = self.submit()
        original = self.engine.backend.submit
        def stop_during_submit(workflow, name):
            run_id = original(workflow, name)
            self.engine.store.stop(identity)
            return run_id
        with patch.object(self.engine.backend, "submit", side_effect=stop_during_submit):
            self.engine.tick(identity)
        node = self.node(identity, "a")
        called = []
        self.finish(identity, "a", lambda req: called.append(req))
        self.assertEqual(called, [])
        self.engine.tick(identity)
        self.assertEqual(self.engine.status(identity)["status"], "stopped")
        self.assertEqual(self.node(identity, "b")["state"], "pending")

    def test_manual_gates_on_child_and_final_are_bound_to_product(self):
        raw = specification(self.repo, manual=True)
        raw["children"][0]["worker_contract"] = contract("a", manual=True)
        identity = self.submit(raw); self.engine.tick(identity)
        self.finish(identity, "a"); self.finish(identity, "b")
        self.engine.tick(identity); self.finish(identity, "c"); self.engine.tick(identity)
        a = self.node(identity, "a")
        self.assertEqual(a["state"], "awaiting_acceptance")
        self.assertEqual(self.node(identity, "join")["state"], "pending")
        with self.assertRaises(TaskError):
            self.engine.accept(identity, node_id="a", product_id="product-" + "0" * 64, evidence="human", actor="human", run_id=a["run_id"],
                               generation=a["generation"], input_sha256=digest(a["manifest"]))
        self.engine.accept(identity, node_id="a", product_id=a["artifact"]["product_id"], evidence="human", actor="human", run_id=a["run_id"],
                               generation=a["generation"], input_sha256=digest(a["manifest"]))
        row = self.engine.store.get(identity)
        child_evidence = execution_evidence(self.engine, row, "a", "execution", {})
        self.assertEqual(child_evidence["acceptance"]["disposition"], "accepted")
        self.assertEqual(child_evidence["criterion_evidence"][0]["state"], "passed")
        state = self.drain(identity)
        self.assertEqual(state["status"], "waiting_input")
        final = self.node(identity, FINAL)
        self.engine.accept(identity, node_id=FINAL, product_id=final["artifact"]["product_id"], evidence="human final", actor="human", run_id=final["run_id"],
                           generation=final["generation"], input_sha256=digest(final["manifest"]))
        self.assertEqual(self.engine.tick(identity)["status"], "completed")
        row = self.engine.store.get(identity)
        final_evidence = execution_evidence(self.engine, row, FINAL, "execution", {})
        self.assertEqual(final_evidence["acceptance"]["disposition"], "accepted")
        self.assertEqual(final_evidence["criterion_evidence"][0]["state"], "passed")
        with self.assertRaises(TaskError) as caught:
            self.engine.resume(identity)
        self.assertEqual(caught.exception.code, "NOT_RESUMABLE")
        self.assertEqual(self.engine.store.get(identity)["state"], row["state"])

    def test_failed_branch_does_not_block_independent_branch(self):
        identity = self.submit(); self.engine.tick(identity)
        self.finish(identity, "a", lambda _: WorkerResult("blocked", "Synthetic failure", "WORKER_BLOCKED"))
        self.finish(identity, "b")
        state = self.engine.tick(identity)
        self.assertEqual(state["nodes"]["a"]["state"], "blocked")
        self.assertEqual(state["nodes"]["c"]["state"], "launching")
        self.assertEqual(state["nodes"]["join"]["state"], "pending")
        self.engine.resume(identity, node_id="a")
        state = self.engine.tick(identity)
        self.assertLessEqual(sum(n["state"] in CAPACITY for n in state["nodes"].values()), 2)

    def test_diamond_shared_ancestor_is_merged_once(self):
        raw = specification(self.repo)
        raw["children"][1]["depends_on"] = ["a"]
        raw["children"][2]["depends_on"] = ["a"]
        identity = self.submit(raw)
        state = self.drain(identity)
        self.assertEqual(state["status"], "completed")
        a = state["nodes"]["a"]["artifact"]["commit"]
        history = worktree.git_text(self.repo, "rev-list", state["product"]["commit"]).splitlines()
        self.assertEqual(history.count(a), 1)

    def test_conflict_is_preserved_then_explicit_resolution_is_checked(self):
        identity = self.submit(); self.engine.tick(identity)
        def write(value):
            def effect(request):
                (request.worktree / "collision.txt").write_text(value)
                return WorkerResult("completed", "Conflicting product")
            return effect
        self.finish(identity, "a", write("left")); self.finish(identity, "b", write("right"))
        self.engine.tick(identity); self.finish(identity, "c")
        state = self.engine.tick(identity)
        join = state["nodes"]["join"]
        self.assertEqual(join["state"], "integration_conflict")
        self.assertIn("collision.txt", join["manifest"]["conflict"]["paths"])
        with self.assertRaises(TaskError):
            self.engine.resolve(identity, node_id="join", commit=state["base_commit"])
        wt = join["manifest"]["integration"]["worktree_path"]
        (Path(wt) / "collision.txt").write_text("both reviewed")
        env = dict(worktree.checkout_env(wt), **worktree.RETENTION_IDENTITY)
        worktree.git_run(wt, "add", "collision.txt", env=env)
        worktree.git_run(wt, "-c", "commit.gpgsign=false", "commit", "--no-edit", env=env)
        commit = worktree.git_text(wt, "rev-parse", "HEAD")
        branch = join["manifest"]["integration"]["branch"]
        worktree.git_run(wt, "checkout", "--detach", commit)
        with self.assertRaises(TaskError) as invalid_branch:
            self.engine.resolve(identity, node_id="join", commit=commit)
        self.assertEqual(invalid_branch.exception.code, "INVALID_EVIDENCE")
        worktree.git_run(wt, "checkout", branch)
        self.engine.resolve(identity, node_id="join", commit=commit)
        row = self.engine.store.get(identity)
        wrong = deepcopy(row["state"]["nodes"]["join"]["manifest"])
        wrong["resolution"]["commit"] = row["spec"]["base_commit"]
        with self.assertRaises(TaskError) as invalid_commit:
            products.integrate(row, "join", wrong)
        self.assertEqual(invalid_commit.exception.code, "INVALID_EVIDENCE")
        self.engine.tick(identity)
        self.assertEqual(self.node(identity, "join")["state"], "launching")
        self.assertEqual(self.node(identity, "join")["manifest"]["resolution"]["commit"], commit)

    def test_external_product_change_invalidates_dependents_and_manual_receipts(self):
        identity = self.submit()
        state = self.drain(identity)
        task = self.tasks.get_task(state["nodes"]["a"]["task_id"])
        (Path(task["worktree_path"]) / "a.txt").write_text("changed after approval")
        state = self.engine.tick(identity)
        for name in ("a", "join", FINAL):
            self.assertEqual(state["nodes"][name]["state"], "invalidated")
        self.assertNotEqual(state["status"], "completed")
        with self.assertRaises(TaskError):
            self.engine.resume(identity)

    def test_frozen_document_digest_detects_disk_tampering(self):
        identity = self.submit()
        with self.engine.store.tx() as con:
            con.execute("UPDATE workflows SET spec_digest=? WHERE id=?", ("0" * 64, identity))
        with self.assertRaises(TaskError):
            WorkflowStore(self.tasks.db_file).get(identity)

    def test_final_check_cannot_mutate_product_and_still_complete(self):
        raw = specification(self.repo)
        raw["worker_contract"]["acceptance"][0]["checks"] = [[sys.executable, "-c", "from pathlib import Path; Path('changed.txt').write_text('x')"]]
        identity = self.submit(raw)
        for _ in range(12):
            state = self.engine.tick(identity)
            for name, node in state["nodes"].items():
                if node["state"] == "launching": self.finish(identity, name)
        final = self.node(identity, FINAL)
        self.assertEqual((final["state"], final["error"]), ("blocked", "PRODUCT_CHANGED"))
        self.assertIsNone(final["artifact"])
        self.assertNotEqual(self.engine.status(identity)["status"], "completed")


class WorkflowBoundaryTests(WorkflowFixture):
    def test_cli_round_trip_and_frozen_child_controls(self):
        from test_execution_and_cli import run_cli
        path = self.root / "workflow.json"
        path.write_text(json.dumps(specification(self.repo)))
        code, result = run_cli(["project", "validate", "--repo", str(self.repo), "--spec", str(path)], store=self.tasks)
        self.assertEqual(code, 0, result)
        code, result = run_cli(["run", "--repo", str(self.repo), "--spec", str(path), "--request-id", "cli"], store=self.tasks)
        self.assertEqual(code, 0, result)
        identity = result["data"]["task_id"]
        self.engine.tick(identity)
        child = self.node(identity, "a")["task_id"]
        code, result = run_cli(["stop", child], store=self.tasks)
        self.assertEqual(result["error"]["code"], "PARENT_TASK_CONTROL")
        self.assertEqual(result["error"]["task_id"], identity)
        code, result = run_cli(["project", "evidence", identity, "--child-task-id", child, "--section", "manifest"], store=self.tasks)
        self.assertEqual(code, 0, result)
        self.assertEqual(result["data"]["task_id"], child)

    def test_stop_epoch_prevents_concurrent_resume_from_erasing_stop(self):
        identity = self.submit()
        initial = self.engine.store.get(identity)
        self.engine.store.stop(identity)
        with self.assertRaises(TaskError):
            self.engine.store.stop(identity, False, expected_epoch=initial["control_epoch"])
        self.assertTrue(self.engine.store.get(identity)["stop_requested"])

    def test_workflow_lease_excludes_another_scheduler(self):
        identity = self.submit()
        with self.engine.store.lease(identity):
            with self.assertRaises(TaskError):
                Engine(self.tasks).tick(identity)
        self.assertEqual(self.tasks.list_tasks(), [])

    def test_final_panel_uses_integrated_diff_and_requires_all_members(self):
        from test_joint_review import panel, result
        raw = specification(self.repo); raw["reviewer"] = panel()
        identity = self.submit(raw)
        seen = []
        def review(req):
            seen.append(req)
            self.assertIn("a.txt", req.prompt)
            return result()
        for _ in range(12):
            state = self.engine.tick(identity)
            for name, node in state["nodes"].items():
                if node["state"] == "launching": self.finish(identity, name, reviewer=review)
            if state["status"] == "completed": break
        self.assertEqual(self.engine.status(identity)["status"], "completed")
        self.assertEqual(len(seen), 2)
        self.assertEqual({r.timeout_seconds for r in seen}, {None})
        self.assertEqual(len({str(r.worktree) for r in seen}), 1)

    def test_final_panel_mutation_tripwire_cannot_be_approved(self):
        from test_joint_review import panel, result
        raw = specification(self.repo); raw["reviewer"] = panel()
        identity = self.submit(raw)
        def review(req):
            (req.worktree / "reviewer-change.txt").write_text("forbidden")
            return result()
        for _ in range(10):
            state = self.engine.tick(identity)
            for name, node in state["nodes"].items():
                if node["state"] == "launching": self.finish(identity, name, reviewer=review)
        self.assertNotEqual(self.engine.status(identity)["status"], "completed")
        self.assertEqual(self.node(identity, FINAL)["error"], "MUTATION_VIOLATION")

    def test_completed_upstream_retry_rebuilds_subtree_without_changing_task_ids(self):
        identity = self.submit(); before = self.drain(identity)
        prior = {name: self.tasks.get_task(n["task_id"]) for name, n in before["nodes"].items()}
        self.engine.resume(identity, node_id="a")
        self.engine.tick(identity)
        self.finish(identity, "a", lambda req: (
            (req.worktree / "a.txt").write_text("new input"), WorkerResult("completed", "Changed input"))[1])
        self.engine.tick(identity)
        join = self.tasks.get_task(self.node(identity, "join")["task_id"])
        self.assertEqual((Path(join["worktree_path"]) / "a.txt").read_text(), "new input")
        after = self.drain(identity)
        self.assertEqual(after["status"], "completed")
        for name in ("a", "join", FINAL):
            task = self.tasks.get_task(after["nodes"][name]["task_id"])
            self.assertEqual(task["id"], prior[name]["id"])
            self.assertNotEqual(task["worktree_path"], prior[name]["worktree_path"])
            self.assertNotEqual(task["active_run_id"], prior[name]["active_run_id"])
            self.assertTrue(Path(prior[name]["worktree_path"]).exists())
            self.assertEqual(len(after["nodes"][name]["history"]), 1)
            self.assertFalse(after["nodes"][name].get("replace"))
        self.assertEqual(after["nodes"]["b"]["run_id"], before["nodes"]["b"]["run_id"])

    def test_snapshot_oid_is_stable_across_crash_before_manifest_save(self):
        identity = self.submit(); self.engine.tick(identity); self.finish(identity, "a")
        task_id = self.node(identity, "a")["task_id"]
        before = self.tasks.get_task(task_id)
        first = self.engine.backend.artifact(task_id)
        second = Engine(self.tasks).backend.artifact(task_id)
        self.assertEqual(first, second)
        self.assertEqual(worktree.git_text(before["worktree_path"], "rev-parse", "HEAD"), before["base_commit"])
        self.assertEqual(self.tasks.get_task(task_id)["product"], before["product"])

    def test_crash_after_preparation_before_run_creation_is_reconciled(self):
        identity = self.submit()
        def fail_once(workflow, name):
            self.engine.backend.prepare(workflow, name)
            raise OSError("Synthetic lost submit result")
        with patch.object(self.engine.backend, "submit", side_effect=fail_once):
            self.engine.tick(identity)
        prepared = {t["id"] for t in self.tasks.list_tasks()}
        self.engine.tick(identity)
        self.assertEqual({t["id"] for t in self.tasks.list_tasks()}, prepared)
        for task_id in prepared:
            self.assertEqual(len(self.tasks.list_runs(task_id)), 1)

    def test_stop_race_at_runner_claim_never_calls_executor(self):
        identity = self.submit(); self.engine.tick(identity)
        with patch.object(self.tasks, "mark_run_running", return_value=False), patch("ato.executor.execute_run") as execute:
            self.finish(identity, "a")
        execute.assert_not_called()

    def test_parent_stop_is_observed_inside_the_executor(self):
        identity = self.submit(); self.engine.tick(identity)
        def worker(req):
            self.engine.store.stop(identity)
            return WorkerResult("completed", "Stop before independent checks")
        self.finish(identity, "a", worker)
        task = self.tasks.get_task(self.node(identity, "a")["task_id"])
        self.assertEqual(task["status"], "stopped")
        self.assertEqual(self.tasks.latest_checks(task["id"]), [])

    def test_invalidation_is_durable_even_if_cleanup_is_unresolved(self):
        identity = self.submit(); state = self.drain(identity)
        task = self.tasks.get_task(state["nodes"]["a"]["task_id"])
        (Path(task["worktree_path"]) / "a.txt").write_text("changed")
        with patch.object(self.engine.backend, "stop", side_effect=TaskError("CLEANUP_BLOCKED")):
            self.engine.tick(identity)
            state = self.engine.store.get(identity)["state"]
            self.assertTrue(all(state["nodes"][name]["state"] == "invalidating" for name in ("a", "join", FINAL)))
            self.assertIsNone(state["product"])
            self.assertIsNone(state["notification"])
        self.engine.tick(identity)
        self.assertEqual(self.node(identity, "a")["state"], "invalidated")

    def test_conflict_evidence_recovers_from_git_before_journal_write(self):
        from ato.workflows.products import integrate
        identity = self.submit(); self.engine.tick(identity)
        def change(value):
            def effect(req):
                (req.worktree / "collision.txt").write_text(value)
                return WorkerResult("completed", "Conflict fixture")
            return effect
        self.finish(identity, "a", change("left")); self.finish(identity, "b", change("right"))
        self.engine.tick(identity); self.finish(identity, "c")
        self.engine.tick(identity)
        workflow = self.engine.store.get(identity)
        manifest = workflow["state"]["nodes"]["join"]["manifest"]
        previous = deepcopy(manifest["conflict"])
        manifest.pop("conflict")
        with self.assertRaises(TaskError):
            integrate(workflow, "join", manifest)
        self.assertEqual(manifest["conflict"], previous)

    def test_explicit_network_policy_rejects_adapters_that_cannot_enforce_it(self):
        raw = specification(self.repo)
        raw["worker_contract"]["permissions"] = {"network_access": True}
        raw["children"][0]["worker_contract"].update(sandbox="read-only", permissions={"network_access": True})
        with self.assertRaises(TaskError) as caught:
            self.submit(raw)
        self.assertEqual(caught.exception.code, "UNSUPPORTED_CAPABILITY")
        self.assertEqual(self.tasks.list_tasks(), [])

    def test_worker_environment_removes_controller_credentials(self):
        from ato.workflows.backend import execution_environment
        env = execution_environment({"PATH": "/synthetic", "ATO_SERVER_TOKEN_TEST": "private-value",
                                     "COPIED": "prefix private-value", "CODEX_THREAD_ID": "origin",
                                     "ATO_CLUSTER_DSN": "dsn", "PGPASSWORD": "pw",
                                     "PGSSLKEY": "key", "PGPASSFILE": "passfile", "PROVIDER_SETTING": "model"})
        self.assertEqual(env, {"PATH": "/synthetic", "PROVIDER_SETTING": "model"})

    def test_submit_error_after_run_creation_does_not_release_capacity(self):
        identity = self.submit()
        original = self.engine.backend.submit
        def lose_result(workflow, name):
            original(workflow, name)
            raise TaskError("BUSY")
        with patch.object(self.engine.backend, "submit", side_effect=lose_result):
            state = self.engine.tick(identity)
        self.assertEqual(len(self.tasks.list_tasks()), 2)
        self.assertEqual(state["nodes"]["c"]["state"], "pending")
        self.assertEqual(sum(n["state"] in CAPACITY for n in state["nodes"].values()), 2)

    def test_generation_crash_before_task_replacement_can_resume_same_intent(self):
        identity = self.submit(); before = self.drain(identity)
        self.engine.resume(identity, node_id="a")
        with patch.object(self.engine.backend, "submit", side_effect=OSError("before replacement")):
            self.engine.tick(identity)
        self.engine.tick(identity)
        after = self.node(identity, "a")
        self.assertEqual(after["state"], "launching")
        self.assertEqual(after["task_id"], before["nodes"]["a"]["task_id"])
        self.assertNotEqual(after["run_id"], before["nodes"]["a"]["run_id"])

    def test_notification_checks_current_product_before_sending(self):
        from ato import observer
        target = "11111111-2222-3333-4444-555555555555"
        identity = self.submit(origin=("codex", target))
        state = self.drain(identity)
        notice = next(n for n in self.tasks.list_notifications() if n["kind"] == "parent_task_completion")
        self.assertEqual(notice["state"], "pending")
        task = self.tasks.get_task(state["nodes"]["a"]["task_id"])
        (Path(task["worktree_path"]) / "a.txt").write_text("stale")
        with patch("ato.codex_notify.send_queue_notice") as sender:
            observer.dispatch_pending(self.tasks, sender=sender)
        sender.assert_not_called()
        fresh = next(n for n in self.tasks.list_notifications() if n["id"] == notice["id"])
        self.assertEqual(fresh["state"], "cancelled")
        self.assertIsNone(self.engine.status(identity)["product"])


    def test_ambiguous_parent_notification_delivery_is_not_retried(self):
        from ato import observer

        target = "11111111-2222-3333-4444-555555555555"
        identity = self.submit(origin=("codex", target))
        self.drain(identity)
        notice = next(n for n in self.tasks.list_notifications() if n["kind"] == "parent_task_completion")
        self.assertEqual((notice["state"], notice["target_session"]), ("pending", target))
        with patch("ato.observer.codex_notify.send_queue_notice", side_effect=SystemExit) as sender:
            with self.assertRaises(SystemExit):
                observer.dispatch_pending(self.tasks)
            observer.dispatch_pending(self.tasks)
        sender.assert_called_once()
        receipt = next(n for n in self.tasks.list_notifications() if n["id"] == notice["id"])
        self.assertEqual(receipt["state"], "unknown")


class WorkflowStoreTests(WorkflowFixture):
    def test_v1_layout_is_rejected_without_rewriting_history(self):
        identity = self.submit()
        store = self.engine.store
        workflow = store.get(identity)
        workflow["state"]["status"] = "blocked"
        store.save(workflow)
        # Restore the exact v1 layout. Leave the old request key, JSON and timestamps intact.
        with store.tx() as con:
            con.execute("DROP TABLE workflow_tasks")
            con.execute("DROP INDEX workflows_active")
            con.execute("DROP INDEX workflows_status")
            con.execute("ALTER TABLE workflows DROP COLUMN status")
            con.execute("PRAGMA user_version=1")
        for readonly in (True, False):
            with self.assertRaises(TaskError) as err:
                WorkflowStore(self.tasks.db_file, readonly=readonly)
            self.assertEqual(err.exception.code, "UNSUPPORTED_VERSION")
        with store.tx(write=False) as con:
            self.assertEqual(con.execute("PRAGMA user_version").fetchone()[0], 1)
            self.assertEqual(con.execute("SELECT id FROM workflows").fetchone()[0], identity)

    def test_initialized_store_reads_during_writer_without_ddl_json_scan_or_stop_rehash(self):
        identity = self.submit()
        store = self.engine.store
        workflow = store.get(identity)
        statements = []
        connect = sqlite3.connect
        def traced(path, **opts):
            self.assertIn("mode=ro", path)
            con = connect(path, **opts)
            con.set_trace_callback(statements.append)
            return con
        with store.tx(), patch("sqlite3.connect", side_effect=traced):
            reader = WorkflowStore(self.tasks.db_file)
            self.assertEqual(reader.member(workflow["state"]["nodes"]["a"]["task_id"])["id"], identity)
            with patch("ato.workflows.store.digest", side_effect=AssertionError), patch("json.loads", side_effect=AssertionError):
                self.assertFalse(reader.is_stop_requested(identity))
                with self.assertRaises(TaskError) as err:
                    reader.is_stop_requested("task-" + "0" * 32)
                self.assertEqual(err.exception.code, "NOT_FOUND")
            with reader.tx(write=False) as con:
                with self.assertRaises(sqlite3.OperationalError):
                    con.execute("UPDATE workflows SET status='failed'")
        sql = " ".join(statements).upper()
        for forbidden in ("BEGIN IMMEDIATE", "JSON_EACH", "CREATE TABLE", "ALTER TABLE"):
            self.assertNotIn(forbidden, sql)
        self.assertIn("WORKFLOW_TASKS", sql)
        lookup = next(stmt for stmt in statements if "JOIN workflows" in stmt)
        with store.tx(write=False) as con:
            plan = [r["detail"] for r in con.execute("EXPLAIN QUERY PLAN " + lookup)]
        self.assertEqual(len([step for step in plan if step.startswith("SEARCH")]), 2, plan)

    def test_active_list_selects_status_and_outstanding_stop_intents(self):
        raw = specification(self.repo)
        store = self.engine.store
        identities = {}
        for status in ("queued", "running", "completed", "blocked", "waiting_input", "stopped"):
            identity = self.engine.submit(self.repo, raw, key=status)["task_id"]
            row = store.get(identity)
            row["state"]["status"] = status
            store.save(row)
            identities[status] = identity
        store.stop(identities["blocked"])
        store.stop(identities["stopped"])
        expected = {identities[s] for s in ("queued", "running", "blocked")}
        self.assertEqual({row["id"] for row in store.list_active()}, expected)
        pages = [store.list_active(limit=1, offset=i)[0]["id"] for i in range(3)]
        self.assertEqual(set(pages), expected)
        self.assertEqual(len(store.list()), len(identities))

        first = store.list_active(limit=1)[0]
        row = store.get(first["id"])
        row["state"]["status"] = "stopped"
        store.save(row)
        after = store.list_active(limit=100, before=(first["created_at"], first["id"]))
        self.assertEqual({r["id"] for r in after}, expected - {first["id"]})


class WorkflowStabilityTests(WorkflowFixture):
    def test_stop_continues_to_siblings_when_a_node_is_unreachable(self):
        identity = self.submit()
        self.engine.tick(identity)
        self.engine.store.stop(identity)
        row = self.engine.store.get(identity)
        nodes = row["state"]["nodes"]

        def query(workflow, name):
            if name == "a":
                raise TaskError("NODE_UNAVAILABLE")
            return {"state": "stopped"}

        with patch.object(self.engine.backend, "query", side_effect=query), patch.object(
                self.engine.backend, "stop") as stop:
            failure = self.engine._propagate_stop(row)
        self.assertEqual(failure.code, "NODE_UNAVAILABLE")
        self.assertEqual([c.args[0] for c in stop.call_args_list], [nodes[n]["task_id"] for n in ("a", "b")])
        self.assertEqual(nodes["b"]["state"], "stopped")
        self.assertEqual(self.engine.store.get(identity)["state"]["status"], "stopping")

    def test_answer_before_tick_works_after_backward_clock_shift_without_write_lock(self):
        identity = self.submit()
        self.engine.tick(identity)
        self.finish(identity, "a", lambda req: WorkerResult("needs_input", "Select option", "Need decision", "Which option?"))
        row = self.engine.store.get(identity)
        node = row["state"]["nodes"]["a"]
        self.assertEqual(node["state"], "launching")
        question = self.tasks.list_questions(node["task_id"], state="open")[0]
        run = self.tasks.get_run(node["run_id"])
        with self.tasks.tx(write=True) as con:
            con.execute("UPDATE questions SET created_at=? WHERE id=?", (run["created_at"] - 60, question["id"]))
        with self.engine.prepare_control(identity, "answer", node_id="a", question_id=question["id"], answer="One") as apply:
            with sqlite3.connect(self.engine.store.path, timeout=0) as writer:
                writer.execute("BEGIN IMMEDIATE")
            self.assertEqual(apply()["state"], "answered")
        self.assertEqual(self.tasks.get_question(question["id"])["answer"], "One")

    def test_resume_child_rejects_invalidating_sibling(self):
        identity = self.submit()
        row = self.engine.store.get(identity)
        row["state"]["nodes"]["a"]["state"] = "passed"
        row["state"]["nodes"]["b"]["state"] = "invalidating"
        self.engine.store.save(row)
        with self.assertRaises(TaskError) as caught:
            self.engine.resume(identity, node_id="a")
        self.assertEqual(caught.exception.code, "NOT_RESUMABLE")
        self.assertEqual(self.engine.store.get(identity)["state"], row["state"])

    def test_settled_read_and_background_tick_do_not_rehash_pinned_products(self):
        identity = self.submit()
        self.engine.tick(identity)
        self.finish(identity, "a")
        self.engine.tick(identity, return_status=False)
        row = self.engine.store.get(identity)
        self.assertEqual(row["state"]["nodes"]["a"]["state"], "passed")
        with patch.object(worktree, "tree_fingerprint", side_effect=AssertionError("unexpected full tree scan")):
            self.assertEqual(execution_evidence(self.engine, row, "a", "inbox", {})["count"], 0)
            self.assertIn("events", execution_evidence(self.engine, row, "a", "trace", {}))
            self.engine.tick(identity, return_status=False)

    def test_runner_polls_only_the_stop_bit(self):
        identity = self.submit()
        node = self.engine.tick(identity)["nodes"]["a"]
        def execute(*args, external_stop_check, **kwargs):
            with patch("ato.workflows.store.digest", side_effect=AssertionError):
                for _ in range(20):
                    self.assertFalse(external_stop_check())
                self.engine.store.stop(identity)
                self.assertTrue(external_stop_check())
        with patch.object(executor, "execute_run", side_effect=execute) as run:
            runner.run(self.tasks, identity, "a", node["run_id"])
            run.assert_called_once()

    def test_prepared_accept_publishes_neither_state_nor_ref_until_applied(self):
        raw = specification(self.repo)
        raw["children"][0]["worker_contract"] = contract("a", manual=True)
        identity = self.submit(raw)
        node = self.engine.tick(identity)["nodes"]["a"]
        self.finish(identity, "a")
        task = self.tasks.get_task(node["task_id"])
        args = {"actor": "human", "node_id": "a", "product_id": task["product"]["product_id"], "evidence": "checked",
                "run_id": node["run_id"], "generation": node["generation"], "input_sha256": digest(node["manifest"])}
        ref = f"refs/ato/workflow-products/{task['id']}/{args['product_id']}"
        before = self.engine.store.get(identity)["state"]
        with self.engine.prepare_control(identity, "accept", **args):
            self.assertEqual(self.engine.store.get(identity)["state"], before)
        self.assertEqual(self.engine.store.get(identity)["state"], before)
        self.assertEqual(worktree.git_run(self.repo, "rev-parse", "--verify", "--quiet", ref, allowed=(0, 1))[1], 1)
        accepted = self.engine.accept(identity, **args)["nodes"]["a"]
        self.assertEqual(accepted["state"], "passed")
        self.assertEqual(worktree.git_text(self.repo, "rev-parse", ref), accepted["artifact"]["commit"])

    def test_daemon_stops_inside_page_and_ticks_without_status(self):
        identity = self.submit()
        doc = specification(self.repo)
        self.engine.submit(self.repo, doc, key="second")
        stop = Event()
        with patch.object(Engine, "tick", side_effect=lambda *a, **kw: stop.set()) as tick:
            daemon.serve(self.tasks, stop_event=stop)
        self.assertEqual(tick.call_count, 1)
        self.assertEqual(tick.call_args.kwargs, {"return_status": False})

        self.engine.tick(identity, return_status=False)
        report = {"state": "running"}
        with patch.object(self.engine.backend, "query", return_value=report) as query, patch.object(self.engine, "status") as status:
            self.engine.tick(identity, return_status=False)
            query.reset_mock()
            with patch.object(self.engine.store, "save") as save:
                self.assertIsNone(self.engine.tick(identity, return_status=False))
                save.assert_not_called()
            self.assertEqual(query.call_count, 2)
            status.assert_not_called()

    def test_invalid_snapshot_blocks_and_can_rebuild_a_completed_run(self):
        identity = self.submit()
        self.engine.tick(identity)
        self.finish(identity, "a")
        with patch.object(self.engine.backend, "artifact", side_effect=TaskError("INVALID_EVIDENCE")):
            state = self.engine.tick(identity)
            self.assertEqual((state["nodes"]["a"]["state"], state["nodes"]["a"]["error"]),
                             ("blocked", "INVALID_EVIDENCE"))
            self.assertEqual(self.engine.stop(identity)["status"], "stopped")
            resumed = self.engine.resume(identity, node_id="a")
        self.assertEqual(resumed["nodes"]["a"]["state"], "resetting")
        self.assertEqual(self.engine.tick(identity)["nodes"]["a"]["state"], "launching")

    def test_stop_preserves_idle_reasons_and_settles_failed_verified_snapshot(self):
        identity = self.submit()
        workflow = self.engine.store.get(identity)
        nodes = workflow["state"]["nodes"]
        nodes["a"].update(state="blocked", error="CHECKS_FAILED")
        nodes["b"].update(state="waiting_input", error="NEEDS_INPUT")
        nodes["c"].update(state="running", manifest={"base_commit": workflow["spec"]["base_commit"]})
        self.engine.store.save(workflow)
        report = {"state": "verified", "run_id": "synthetic", "product_id": "product-x"}
        with patch.object(self.engine.backend, "query", return_value=report), patch.object(
                self.engine.backend, "artifact", side_effect=TaskError("INVALID_EVIDENCE")), patch.object(
                self.engine.backend, "stop") as stop:
            view = self.engine.stop(identity)
        stop.assert_called_once_with(nodes["c"]["task_id"])
        self.assertEqual(view["status"], "stopped")
        for name, error in (("a", "CHECKS_FAILED"), ("b", "NEEDS_INPUT"), ("c", "INVALID_EVIDENCE")):
            self.assertEqual(view["nodes"][name]["error"], error)

    def test_failed_generation_integration_without_base_never_queries_old_task(self):
        identity = self.submit()
        self.engine.tick(identity)
        workflow = self.engine.store.get(identity)
        node = workflow["state"]["nodes"]["a"]
        node.update(generation=1, replace=True, manifest={"dependencies": []}, error="LAUNCH_FAILED")
        for state in ("blocked", "unknown", "preparing"):
            node["state"] = state
            self.assertEqual(self.engine.backend.query(workflow, "a"), {"state": "absent"})
            with patch.object(self.engine.backend, "query", side_effect=AssertionError):
                self.engine._reconcile(workflow, "a")
            self.assertEqual(node["state"], state)

    def test_failed_launch_is_bounded_across_restarts_and_releases_sibling_capacity(self):
        identity = self.submit()
        self.engine.tick(identity)
        calls = []
        def fail(workflow, name):
            calls.append(name)
            if name == "a":
                raise OSError("runner launch failed")
            if name == "c":
                raise TaskError("LAUNCH_FAILED")
            return submit(workflow, name)  # Popen succeeded but no start marker ever appears.
        for _ in range(7):
            engine = Engine(self.tasks)
            submit = engine.backend.submit
            with patch.object(engine.backend, "launch"), patch.object(engine.backend, "submit", side_effect=fail):
                engine.tick(identity, return_status=False)
        state = self.engine.store.get(identity)["state"]
        self.assertEqual(calls.count("a"), 2)
        self.assertEqual(calls.count("b"), 2)
        self.assertEqual(calls.count("c"), 3)
        for name in ("a", "b", "c"):
            node = state["nodes"][name]
            self.assertEqual((node["state"], node["error"]), ("blocked", "LAUNCH_FAILED"))
            self.assertNotIn("launch_attempts", node)
        self.assertEqual(state["status"], "blocked")
        self.engine.resume(identity, node_id="a")
        self.assertEqual(self.engine.tick(identity)["nodes"]["a"]["launch_attempts"], 1)

    def test_subtree_epoch_race_rolls_back_reset_and_keeps_new_stop(self):
        identity = self.submit()
        store = self.engine.store
        workflow = store.get(identity)
        workflow["state"]["nodes"]["a"]["state"] = "passed"
        store.save(workflow)
        reset = self.engine._reset_subtree
        def racing_stop(row, name):
            reset(row, name)
            store.stop(identity)
        with patch.object(self.engine, "_reset_subtree", side_effect=racing_stop), self.assertRaises(TaskError) as err:
            self.engine.resume(identity, node_id="a")
        self.assertEqual(err.exception.code, "BUSY")
        persisted = store.get(identity)
        self.assertEqual(persisted["state"], workflow["state"])
        self.assertTrue(persisted["stop_requested"])

    def test_root_integration_and_fatal_git_errors(self):
        identity = self.submit()
        row = self.engine.store.get(identity)
        manifest = {"dependencies": []}
        with patch.object(products, "ensure_worktree") as ensure:
            self.assertEqual(products.integrate(row, "a", manifest), row["spec"]["base_commit"])
            ensure.assert_not_called()
        self.assertIsNone(manifest["integration"])
        worktree.git_run(self.repo, "commit", "--allow-empty", "-m", "dependency",
                         env=dict(worktree.checkout_env(self.repo), **worktree.RETENTION_IDENTITY))
        commit = worktree.git_text(self.repo, "rev-parse", "HEAD")
        git = worktree.git_run
        for code in (1, 128):
            def failed_merge(repo, *args, **opts):
                if "merge" not in args:
                    return git(repo, *args, **opts)
                if code not in opts["allowed"]:
                    raise ValueError(f"git merge failed ({code})")
                return b"", code
            manifest = {"dependencies": [{"node": "a", "commit": commit}]}
            with patch.object(worktree, "git_run", side_effect=failed_merge), self.assertRaises(TaskError) as err:
                products.integrate(row, "join", manifest)
            self.assertEqual(err.exception.code, "LAUNCH_FAILED")
            self.assertNotIn("conflict", manifest)


if __name__ == "__main__":
    unittest.main()
