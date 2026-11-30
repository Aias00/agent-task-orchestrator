"""Service authorization, journal safety and existing engine dispatch; stdlib only."""
from concurrent.futures import ThreadPoolExecutor
from dataclasses import replace
from contextlib import redirect_stderr, redirect_stdout
from io import StringIO
import json
import os
from pathlib import Path
import sqlite3
import threading
import unittest
from unittest.mock import patch

from ato import config, executor, product
from ato.cli import main
from ato.server.config import ServerConfig
from ato.request_journal import Journal
from ato.server.service import Service
from ato.spec import TaskError
from test_execution_and_cli import run_cli
from server_fixtures import BOT_TOKEN, ServerFixture


class ServiceTests(ServerFixture, unittest.TestCase):
    def test_trace_keyset_paging_is_task_scoped_and_keeps_legacy_shape(self):
        visible, hidden = self.task(), self.task("other")
        task_id = visible["id"]
        for index in range(224):
            self.store.append_event(task_id, "fixture", {"index": index})
            self.store.append_event(hidden["id"], "private", {"index": index})
        args = {"task_id": task_id}
        recent = self.call("trace", args)["data"]
        self.assertEqual(set(recent), {"task_id", "events"})
        self.assertEqual([e["detail"]["index"] for e in recent["events"]], list(range(24, 224)))
        self.assertEqual(self.call("evidence", {**args, "section": "trace"})["data"], recent)
        code, output = run_cli(["project", "trace", task_id], store=self.store)
        self.assertEqual(code, 0, output)
        self.assertEqual(output["data"], recent)
        seen, cursor = [], 0
        for _ in range(12):
            page_args = {**args, "cursor": cursor, "limit": 20}
            page = self.call("evidence", {**page_args, "section": "trace"})["data"]
            self.assertEqual(page, self.call("trace", page_args)["data"])
            events = page["events"]
            self.assertTrue(all(e["id"] > cursor and e["kind"] == "fixture" for e in events))
            seen.extend(events)
            cursor = page["next_cursor"]
            if cursor is None:
                break
            self.assertEqual(cursor, events[-1]["id"])
        self.assertIsNone(cursor)
        self.assertEqual([e["detail"]["index"] for e in seen], list(range(224)))
        self.assertEqual([e["id"] for e in seen], sorted({e["id"] for e in seen}))
        self.assertEqual(self.call("trace", {**args, "cursor": seen[-21]["id"]})["data"],
                         {"task_id": task_id, "events": seen[-20:], "next_cursor": None})
        self.assertEqual(self.call("trace", {**args, "cursor": 2**63 - 1})["data"],
                         {"task_id": task_id, "events": [], "next_cursor": None})
        for suffix, operation in (([], "trace"), (["--section", "trace"], "evidence")):
            code, output = run_cli(["project", operation, task_id, *suffix, "--limit", "1"], store=self.store)
            self.assertEqual(code, 0, output)
            self.assertEqual(output["data"], {"task_id": task_id, "events": seen[:1], "next_cursor": seen[0]["id"]})
        for invalid in ({"cursor": -1}, {"cursor": 2**63}, {"cursor": True}, {"cursor": "1"},
                        {"limit": 0}, {"limit": 21}, {"limit": 1.5}, {"review_id": 1}):
            self.assertEqual(self.call("evidence", {**args, "section": "trace", **invalid})["error"]["code"], "USAGE")
        code, output = run_cli(["project", "trace", task_id, "--cursor", "-1"], store=self.store)
        self.assertEqual(output["error"]["code"], "USAGE")
        self.assertNotEqual(code, 0)
        with patch.object(self.store.__class__, "list_events", side_effect=AssertionError("Unauthorized trace read")) as read:
            denied = self.call("evidence", {"task_id": hidden["id"], "section": "trace", "cursor": 0, "limit": 1})
        read.assert_not_called()
        self.assertEqual(denied["error"]["code"], "NOT_FOUND")

    def test_authentication_and_configuration_fail_closed(self):
        for credential in (None, "", "Basic xxx", "Bearer wrong"):
            with self.assertRaises(TaskError) as ctx:
                self.cfg.authenticate(credential)
            self.assertEqual(ctx.exception.code, "AUTH_REQUIRED")
            self.assertNotIn("wrong", str(ctx.exception))
        self.assertEqual(self.cfg.authenticate("Bearer " + BOT_TOKEN), self.bot)
        with patch.dict(os.environ, {"ATO_SERVER_TOKEN_BOT": ""}):
            with self.assertRaises(TaskError) as ctx:
                ServerConfig.load(self.config_file)
            self.assertEqual(ctx.exception.code, "INVALID_SERVER_CONFIG")
        self.raw_config["principals"]["bot"]["scopes"].append("human")
        self.config_file.write_text(json.dumps(self.raw_config))
        with self.assertRaises(TaskError):
            ServerConfig.load(self.config_file)

    def test_repo_and_question_authorization_before_any_effect(self):
        own, other = self.task(), self.task("other")
        question = self.store.create_question(other["id"], "permission", "Approve?", "Synthetic")
        self.assertEqual(self.call("repositories")["data"], {"repositories": [{"alias": "demo"}]})
        self.assertEqual([r["task_id"] for r in self.call("list")["data"]["tasks"]], [own["id"]])
        for op in ("status", "diff", "trace", "inbox", "stop", "resume"):
            args = {"task_id": other["id"]}
            if op in {"stop", "resume"}:
                args["request_id"] = "denied-" + op
            self.assertEqual(self.call(op, args)["error"]["code"], "NOT_FOUND", op)
        args = {"task_id": own["id"], "question_id": question["id"], "answer": "yes", "request_id": "answer1"}
        self.assertEqual(self.call("answer", args)["error"]["code"], "FORBIDDEN")
        self.assertEqual(self.call("answer", args, self.human)["error"]["code"], "NOT_FOUND")
        self.assertEqual(self.store.get_question(question["id"])["state"], "open")
        self.assertEqual(self.call("list", {"repo": "../other"})["error"]["code"], "NOT_FOUND")
        self.spawn.assert_not_called()

    def test_inline_validation_rejects_paths_unknown_fields_and_extra_writable_roots(self):
        valid = self.call("validate", {"repo": "demo", "spec": self.spec()})
        self.assertTrue(valid["ok"], valid)
        self.assertEqual(valid["data"]["repo"], "demo")
        for raw in ({**self.spec(), "repo": str(self.repos["other"])},
                    {**self.spec(), "repo": "../other"}, {**self.spec(), "unexpected": True}):
            self.assertFalse(self.call("validate", {"repo": "demo", "spec": raw})["ok"])
        raw = self.spec()
        raw["worker_contract"]["permissions"] = {"writable_roots": [str(self.repos["other"])]}
        self.assertEqual(self.call("validate", {"repo": "demo", "spec": raw})["error"]["code"], "FORBIDDEN")
        self.assertEqual(self.call("submit", {"repo": "demo", "spec": self.spec()})["error"]["code"], "USAGE")
        self.assertFalse(self.call("resume", {"task_id": "task-" + "a" * 32,
                                              "request_id": "r", "timeout_seconds": True})["ok"])
        self.spawn.assert_not_called()

    def test_submit_is_background_neutral_and_replay_shared_with_mcp(self):
        args = {"repo": "demo", "spec": self.spec(), "request_id": "submit-1"}
        result = self.call("submit", args)
        self.assertTrue(result["ok"], result)
        task = self.store.get_task(result["data"]["task_id"])
        self.assertEqual((task["origin_kind"], task["origin_session_id"]), ("api", None))
        self.assertEqual(task["status"], "queued")
        self.spawn.assert_called_once()
        child_env = self.spawn.call_args.kwargs["child_env"]
        self.assertFalse(any(k.startswith("ATO_SERVER_") for k in child_env))
        self.assertNotIn("CODEX_THREAD_ID", child_env)
        self.assertNotIn(BOT_TOKEN, json.dumps(child_env))
        self.assertEqual(config.detect_submission_origin()[0], "codex")  # CLI behavior remains intact.
        self.service = Service(self.cfg, self.db)  # persisted replay after process reconstruction
        self.assertEqual(self.call("submit", args, origin="mcp"), result)
        self.spawn.assert_called_once()
        changed = {**args, "spec": {**args["spec"], "base_ref": task["base_commit"]}}
        self.assertEqual(self.call("submit", changed)["error"]["code"], "IDEMPOTENCY_CONFLICT")
        self.assertEqual(self.call("stop", {"task_id": task["id"], "request_id": "submit-1"})["error"]["code"],
                         "IDEMPOTENCY_CONFLICT")
        self.assertNotIn(BOT_TOKEN.encode(), self.service.journal.path.read_bytes())
        self.assertEqual(self.service.journal.path.stat().st_mode & 0o777, 0o600)

    def test_human_answer_is_explicit_and_never_resumes_or_accepts(self):
        task = self.task()
        self.store.update_task(task["id"], status="waiting_input")
        question = self.store.create_question(task["id"], "permission", "Proceed?", "Needs authority")
        args = {"task_id": task["id"], "question_id": question["id"], "answer": "Proceed within scope",
                "request_id": "human-answer"}
        self.assertEqual(self.call("answer", args)["error"]["code"], "FORBIDDEN")
        result = self.call("answer", args, self.human, "mcp")
        self.assertTrue(result["ok"], result)
        self.assertEqual(self.call("answer", args, self.human), result)
        current = self.store.get_task(task["id"])
        self.assertEqual(current["status"], "waiting_input")
        self.assertIsNone(current["acceptance"])
        self.assertEqual(self.call("inbox", {"task_id": task["id"]})["data"]["count"], 0)
        self.spawn.assert_not_called()
        events = self.store.list_events(task["id"])
        self.assertTrue(any(e["kind"] == "transport_operation" for e in events))
        self.assertEqual(self.call("answer", args, replace(self.human, scopes=frozenset({"read"})))["error"]["code"],
                         "FORBIDDEN")

    def test_resume_uses_existing_engine_with_timeout_and_scrubbed_environment(self):
        task = self.admitted_task()
        self.store.update_task(task["id"], status="stopped")
        with patch("ato.executor.resume", return_value={"task_id": task["id"], "status": "queued"}) as resume:
            args = {"task_id": task["id"], "request_id": "resume-1", "timeout_seconds": 120}
            first = self.call("resume", args, origin="mcp")
            self.assertEqual(self.call("resume", args), first)
            resume.assert_called_once()
            self.assertEqual(resume.call_args.kwargs["timeout_seconds"], 120)
            self.assertNotIn("ATO_SERVER_TOKEN_BOT", resume.call_args.kwargs["child_env"])
            self.assertNotIn("foreground", resume.call_args.kwargs)

    def admitted_task(self):
        result = self.call("submit", {"repo": "demo", "spec": self.spec(), "request_id": "admit-for-preflight"})
        self.assertTrue(result["ok"], result)
        task = self.store.get_task(result["data"]["task_id"])
        self.store.update_run(task["active_run_id"], phase="settled", outcome="stopped")
        return task

    def assert_preflight_rejections_have_no_effect(self, task_id, expected, calls):
        with sqlite3.connect(self.service.journal.path) as con:
            before = con.execute("SELECT * FROM requests").fetchall()
            events = self.store.list_events(task_id)
            for call in calls:
                for _ in range(2):
                    self.assertEqual(call()["error"]["code"], expected)
            self.assertEqual(con.execute("SELECT * FROM requests").fetchall(), before)
            self.assertEqual(self.store.list_events(task_id), events)

    def test_standalone_resume_and_stop_rejections_leave_key_reusable(self):
        task = self.admitted_task()
        tid, missing = task["id"], "task-" + "0" * 32

        def cli(op, identity):
            return run_cli([op, identity, "--request-id", "control"], store=self.store)[1]

        def api(op, identity):
            return self.call(op, {"task_id": identity, "request_id": "control"})

        self.assert_preflight_rejections_have_no_effect(
            tid, "NOT_RESUMABLE", [lambda: cli("resume", tid), lambda: api("resume", tid)])
        self.store.update_run(task["active_run_id"], phase="launching")
        self.assert_preflight_rejections_have_no_effect(
            tid, "BUSY", [lambda: cli("resume", tid), lambda: api("resume", tid)])
        self.assert_preflight_rejections_have_no_effect(
            missing, "NOT_FOUND", [lambda: cli("stop", missing), lambda: api("stop", missing)])
        self.assertTrue(api("stop", tid)["ok"])
        self.assertTrue(cli("resume", tid)["ok"])

    def test_shared_stop_keeps_cli_and_api_intents_separate_after_lost_result(self):
        task = self.task()
        tid, key = task["id"], "same-key"
        argv = ["stop", tid, "--request-id", key]
        args = {"task_id": tid, "request_id": key}
        original = executor.request_stop
        intent_states = []

        def stop_with_lost_result(store, task_id):
            with sqlite3.connect(self.service.journal.path) as con:
                intent_states.append(dict(con.execute("SELECT principal, state FROM requests")))
            original(store, task_id)
            raise OSError("Synthetic response loss after STOP")

        cli_result = run_cli(argv, store=self.store)[1]
        self.assertTrue(cli_result["ok"], cli_result)
        with patch("ato.executor.request_stop", side_effect=stop_with_lost_result) as stop:
            lost = self.call("stop", args)
            self.assertEqual((lost["error"]["code"], lost["error"]["task_id"]), ("REQUEST_UNRESOLVED", tid))
            stop.assert_called_once()
        self.assertEqual(intent_states, [{"@local": "complete", self.bot.name: "unresolved"}])
        self.assertEqual(sum(event["kind"] == "stop_requested" for event in self.store.list_events(tid)), 2)
        self.assertTrue(self.store.get_task(tid)["stop_requested"])

        with patch("ato.executor.request_stop", side_effect=AssertionError("Do not replay STOP")) as stop:
            self.assertEqual(run_cli(argv, store=self.store)[1], cli_result)
            self.assertEqual(self.call("stop", args, origin="mcp"), lost)
            self.assertEqual(self.call("stop", {**args, "task_id": self.task()["id"]})["error"]["code"],
                             "IDEMPOTENCY_CONFLICT")
            self.assertEqual(self.call("stop", {**args, "task_id": self.task("other")["id"]})["error"]["code"],
                             "NOT_FOUND")
            stop.assert_not_called()

    def test_keyless_foreground_submission_injects_runners_without_opening_the_journal(self):
        raw = {**self.spec(), "repo": str(self.repos["demo"])}
        spec = self.root / "foreground.json"
        spec.write_text(json.dumps(raw))
        worker, reviewer = object(), object()
        with patch("ato.cli.Journal.for_task_db", side_effect=AssertionError("No CLI request key")) as journal, \
                patch("ato.executor.execute_run") as execute:
            code, result = run_cli(["run", "--repo", raw["repo"], "--spec", str(spec), "--foreground"],
                                   store=self.store, worker_runner=worker, reviewer_runner=reviewer)
        self.assertEqual(code, 0, result)
        self.assertEqual(result["data"]["repo"], raw["repo"])
        execute.assert_called_once_with(
            self.store, result["data"]["task_id"], result["data"]["execution"]["run_id"],
            worker_runner=worker, reviewer_runner=reviewer,
        )
        journal.assert_not_called()
        self.spawn.assert_not_called()

    def test_standalone_accept_rejections_leave_key_reusable(self):
        task = self.admitted_task()
        tid = task["id"]

        def cli(*args, key="decision"):
            return run_cli(["accept", tid, "--request-id", key, *args], store=self.store)[1]

        def api(key="decision", **args):
            return self.call("accept", {"task_id": tid, "request_id": key, **args}, self.human)

        self.assert_preflight_rejections_have_no_effect(tid, "CHECKS_REQUIRED", [cli, api])
        self.assert_preflight_rejections_have_no_effect(
            tid, "INVALID_EVIDENCE", [lambda: cli("--evidence", str(self.root / "missing"))])
        self.store.update_task(tid, status="completed", product=product.build_product(task, []))
        changed = Path(task["worktree_path"]) / "change.txt"
        changed.write_text("change")
        self.assert_preflight_rejections_have_no_effect(tid, "PRODUCT_CHANGED", [cli, api])
        changed.unlink()
        note = self.root / "acceptance.txt"
        note.write_text("accepted")
        self.assertTrue(api(evidence="accepted")["ok"])
        self.assertTrue(cli("--evidence", str(note))["ok"])
        note.write_text("different")
        self.assert_preflight_rejections_have_no_effect(tid, "DECISION_CONFLICT", [
            lambda: cli("--evidence", str(note), key="another-decision"),
            lambda: api(key="another-decision", evidence="different"),
        ])

    def test_standalone_answer_rejections_leave_key_reusable(self):
        tid = self.task()["id"]
        first, second = (self.store.create_question(tid, "permission", "Proceed?", "Synthetic")["id"]
                         for _ in range(2))
        self.store.answer_question(first, "yes")
        with self.store.tx() as con:
            con.execute("UPDATE questions SET state = 'cancelled' WHERE id = ?", (second,))

        def cli(question, answer):
            return run_cli(["answer", question, "--answer", answer, "--request-id", "answer"], store=self.store)[1]

        def api(question, answer):
            return self.call("answer", {"task_id": tid, "question_id": question, "answer": answer,
                                       "request_id": "answer"}, self.human)

        for code, question, answer in (("DECISION_CONFLICT", first, "no"), ("STALE_REQUEST", second, "yes"),
                                       ("USAGE", first, " ")):
            self.assert_preflight_rejections_have_no_effect(
                tid, code, [lambda: cli(question, answer), lambda: api(question, answer)])
        self.assertTrue(cli(first, "yes")["ok"])
        self.assertTrue(api(first, "yes")["ok"])

    def test_repositories_skips_task_database_and_service_reuses_store(self):
        db = self.root / "unused" / "ato.db"
        service = Service(self.cfg, db)
        with patch("ato.server.service.Store", wraps=type(self.store)) as create:
            self.assertTrue(service.call(self.bot, "repositories", {}, origin="api")["ok"])
            self.assertFalse(db.exists())
            create.assert_not_called()
            for _ in range(2):
                self.assertTrue(service.call(self.bot, "list", {}, origin="api")["ok"])
            create.assert_called_once_with(db)

    def test_worker_environment_removes_renamed_copies(self):
        with patch.dict(os.environ, {"COPIED_SECRET": "prefix:" + BOT_TOKEN}):
            self.assertNotIn("COPIED_SECRET", self.cfg.worker_environment())

    def test_cached_submit_does_not_revalidate_head_and_alias_changes_conflict(self):
        args = {"repo": "demo", "spec": self.spec(), "request_id": "stable"}
        result = self.call("submit", args)
        self.assertTrue(result["ok"], result)
        with patch("ato.server.service.normalize_inline_spec", side_effect=AssertionError("Replay must use the stored result")):
            self.assertEqual(self.call("submit", args), result)
        remapped = replace(self.cfg, repositories={**self.cfg.repositories, "demo": self.cfg.repositories["other"]})
        rebound = Service(remapped, self.db)
        self.assertEqual(rebound.call(self.bot, "submit", args, origin="mcp")["error"]["code"], "IDEMPOTENCY_CONFLICT")
        self.spawn.assert_called_once()

    def test_missing_optional_dependencies_and_stdio_errors_are_actionable(self):
        from ato.server.entrypoints import dependencies
        from importlib.metadata import PackageNotFoundError

        with patch("ato.server.entrypoints.version", side_effect=PackageNotFoundError("mcp")):
            with self.assertRaises(TaskError) as ctx:
                dependencies()
            self.assertEqual(ctx.exception.code, "UNSUPPORTED_CAPABILITY")
            self.assertIn(".[server]", str(ctx.exception))
        stdout, stderr = StringIO(), StringIO()
        with redirect_stdout(stdout), redirect_stderr(stderr):
            code = main(["mcp", "--stdio"])  # invalid arguments must not corrupt the protocol stream
        self.assertEqual(code, 2)
        self.assertEqual(stdout.getvalue(), "")
        self.assertEqual(json.loads(stderr.getvalue())["error"]["code"], "USAGE")

    def test_invalid_submission_does_not_consume_key_and_replay_rechecks_authority(self):
        args = {"repo": "demo", "spec": self.spec(), "request_id": "validated-first"}
        invalid = {**args, "spec": {**args["spec"], "unexpected": True}}
        self.assertFalse(self.call("submit", invalid)["ok"])
        with sqlite3.connect(self.service.journal.path) as con:
            self.assertEqual(con.execute("SELECT count(*) FROM requests").fetchone()[0], 0)
        result = self.call("submit", args)
        self.assertTrue(result["ok"], result)
        restricted = replace(self.bot, repositories=frozenset({"other"}))
        cfg = replace(self.cfg, principals={**self.cfg.principals, "bot": restricted})
        restarted = Service(cfg, self.db)
        denied = restarted.call(restricted, "submit", args, origin="mcp")
        self.assertEqual(denied["error"]["code"], "NOT_FOUND")
        self.assertIsNone(denied["data"])
        read_only = replace(self.bot, scopes=frozenset({"read"}))
        cfg = replace(self.cfg, principals={**self.cfg.principals, "bot": read_only})
        self.assertEqual(Service(cfg, self.db).call(read_only, "submit", args, origin="api")["error"]["code"],
                         "FORBIDDEN")
        self.spawn.assert_called_once()

    def test_mcp_submission_has_neutral_origin_and_scrubs_all_bindings(self):
        env = {"COPIED_SECRET": "Bearer " + BOT_TOKEN, "ATO_SERVER_MISC": "private",
               "ATO_SUBMISSION_KIND": "codex", "ANTIGRAVITY_CONVERSATION_ID": "ambient",
               "ATO_ACTOR_FILE": "/synthetic/actor"}
        with patch.dict(os.environ, env):
            result = self.call("submit", {"repo": "demo", "spec": self.spec(), "request_id": "mcp-origin"},
                               origin="mcp")
        self.assertTrue(result["ok"], result)
        task = self.store.get_task(result["data"]["task_id"])
        self.assertEqual((task["origin_kind"], task["origin_session_id"]), ("mcp", None))
        child_env = self.spawn.call_args.kwargs["child_env"]
        self.assertFalse(set(env) & child_env.keys())
        self.assertNotIn("CODEX_THREAD_ID", child_env)
        self.assertFalse(any(k.startswith("ATO_SERVER_") for k in child_env))

    def test_duplicate_credentials_roots_and_missing_stdio_credentials_fail_closed(self):
        with patch.dict(os.environ, {"ATO_SERVER_TOKEN_HUMAN": BOT_TOKEN}):
            with self.assertRaises(TaskError):
                ServerConfig.load(self.config_file)
        with patch.dict(os.environ, {"ATO_SERVER_TOKEN_READER": ""}):
            with self.assertRaises(TaskError):
                ServerConfig.load(self.config_file)
        self.raw_config["repositories"]["other"] = str(self.repos["demo"])
        self.config_file.write_text(json.dumps(self.raw_config))
        with self.assertRaises(TaskError):
            ServerConfig.load(self.config_file)


class JournalTests(ServerFixture, unittest.TestCase):
    def test_wal_prepare_allows_independent_writer_and_rechecks_duplicate(self):
        entered, release = threading.Event(), threading.Event()
        journal = self.service.journal

        def prepare():
            entered.set()
            self.assertTrue(release.wait(5))

        with ThreadPoolExecutor(max_workers=1) as pool:
            future = pool.submit(journal.perform, "bot", "racing-key", "stop", {}, None,
                                 lambda: self.fail("Duplicate effect"), prepare=prepare)
            try:
                self.assertTrue(entered.wait(5))
                with journal.connection() as con:
                    self.assertEqual(con.execute("PRAGMA journal_mode").fetchone()[0], "wal")
                    con.execute("PRAGMA busy_timeout = 0")
                    con.execute("BEGIN IMMEDIATE")
                    self.assertEqual(con.execute("SELECT count(*) FROM requests").fetchone()[0], 0)
                    con.execute("ROLLBACK")
                self.assertEqual(journal.perform("bot", "racing-key", "stop", {}, None, lambda: {"winner": True}),
                                 {"winner": True})
            finally:
                release.set()
            self.assertEqual(future.result(timeout=5), {"winner": True})

    def test_concurrent_intent_precedes_effect_and_duplicates_cannot_execute(self):
        entered, finish = threading.Event(), threading.Event()
        calls = []

        def effect():
            # The durable intent is visible through a different SQLite connection before the effect.
            with sqlite3.connect(self.service.journal.path) as con:
                self.assertEqual(con.execute("SELECT state FROM requests").fetchone()[0], "unresolved")
            calls.append(1)
            entered.set()
            self.assertTrue(finish.wait(5))
            return {"ok": True}

        journal = self.service.journal
        with ThreadPoolExecutor(max_workers=2) as pool:
            future = pool.submit(journal.perform, "bot", "key", "stop", {"task": "one"}, None, effect)
            try:
                self.assertTrue(entered.wait(5))
                with self.assertRaises(TaskError) as ctx:
                    Journal(journal.path).perform("bot", "key", "stop", {"task": "one"}, None, effect)
                self.assertEqual(ctx.exception.code, "REQUEST_UNRESOLVED")
            finally:
                finish.set()
            self.assertEqual(future.result(), {"ok": True})
        self.assertEqual(calls, [1])
        self.assertEqual(Journal(journal.path).perform("bot", "key", "stop", {"task": "one"}, None, effect), {"ok": True})
        self.assertEqual(calls, [1])

    def test_crash_is_unresolved_after_restart_and_principals_have_independent_keys(self):
        def crash():
            raise SystemExit("simulated crash after effect")
        with self.assertRaises(SystemExit):
            self.service.journal.perform("bot", "crash", "submit", {"repo": "demo"}, "task-" + "a" * 32, crash)
        with self.assertRaises(TaskError) as ctx:
            Journal(self.service.journal.path).perform("bot", "crash", "submit", {"repo": "demo"}, None,
                                                       lambda: self.fail("must not replay"))
        self.assertEqual(ctx.exception.code, "REQUEST_UNRESOLVED")
        self.assertEqual(ctx.exception.task_id, "task-" + "a" * 32)
        result = self.service.journal.perform("human", "crash", "answer", {}, None, lambda: {"separate": True})
        self.assertEqual(result, {"separate": True})


if __name__ == "__main__":
    unittest.main()
