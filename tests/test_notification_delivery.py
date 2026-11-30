"""Synthetic outbox fault windows, receipt binding and local schema transitions."""
from concurrent.futures import ThreadPoolExecutor
from contextlib import closing
import fcntl
import json
import os
from pathlib import Path
import sqlite3
from tempfile import TemporaryDirectory
from threading import Barrier
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from ato import codex_notify, config, inbox, observer, runtime_control
from ato.spec import TaskError, new_id
from ato.store import SCHEMA_VERSION, Store
from ato.workflows.engine import Engine
from ato.workflows.spec import FINAL
from test_execution_and_cli import run_cli


TARGET = "11111111-2222-3333-4444-555555555555"
OTHER = "22222222-3333-4444-5555-666666666666"
RECEIPT = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
OTHER_RECEIPT = "bbbbbbbb-cccc-dddd-eeee-ffffffffffff"
KINDS = ("completion", "failure", "question", "watchdog", "parent_task_completion")


class NotificationDeliveryTests(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(TemporaryDirectory()))
        self.enterContext(patch.dict(os.environ, {"ATO_HOME": str(self.root / "ato"),
                                                 "CODEX_HOME": str(self.root / "codex"),
                                                 "ATO_QUEUE_BIN": "synthetic-queue"}, clear=True))
        self.store = Store()
        self.task_id = self.task()

    def task(self, task_id=None, *, origin=("codex", TARGET)):
        task_id = task_id or new_id("task")
        self.store.create_task(task_id=task_id, repo_root=str(self.root), repo_key=str(self.root / ".git"),
                               base_commit="a" * 40, branch="ato/" + task_id, worktree_path=str(self.root),
                               spec_doc={}, spec_sha256="b" * 64, origin_kind=origin[0], origin_session_id=origin[1])
        return task_id

    def notice(self, kind):
        if kind == "question":
            question = inbox.ask_question(self.store, self.task_id, kind="clarification",
                                          question="Synthetic question?", reason="Fixture")
            return next(n for n in self.store.list_notifications(self.task_id)
                        if n["dedupe_key"] == f"question:{question['id']}")
        task_id, key = self.task_id, new_id("notice")
        if kind == "parent_task_completion":
            engine = Engine(self.store)
            parent = engine.store.create({"order": []}, owner="fixture", key=key, request_digest=key,
                                         origin=("codex", TARGET))
            parent["state"].update(status="completed", product={"commit": "c" * 40})
            with engine.store.lease(parent["id"]):
                engine.store.save(parent)
            task_id = self.task(parent["state"]["nodes"][FINAL]["task_id"], origin=("child_task", None))
            key = f"task-completed:{parent['id']}:{'c' * 40}"
        return self.store.enqueue_notification(dedupe_key=key, task_id=task_id, kind=kind, target_session=TARGET,
                                               body="private notification fixture")

    def persisted(self, notice):
        return next(n for n in Store().list_notifications(notice["task_id"]) if n["id"] == notice["id"])

    def expire(self, notice):
        with self.store.tx() as con:
            con.execute("UPDATE notifications SET updated_at=0 WHERE id=?", (notice["id"],))

    def test_each_kind_recovers_expired_claim_and_keeps_begun_attempt_unknown_after_restart(self):
        for kind in KINDS:
            with self.subTest(kind=kind):
                notice = self.notice(kind)
                claim = self.store.claim_notification_delivery(notice)
                self.assertIsNotNone(claim)
                claimed = self.persisted(notice)
                self.assertEqual((claimed["state"], claimed["receipt_id"]), ("claimed", None))
                self.assertNotIn(claim, json.dumps(claimed))
                self.assertNotIn("delivery_json", claimed)
                sender = Mock(side_effect=SystemExit)
                with patch.object(Engine, "status", return_value={"status": "completed"}):
                    observer.dispatch_pending(Store(), sender=sender)
                    sender.assert_not_called()
                    self.expire(notice)
                    self.assertIsNone(self.store.begin_notification_delivery(notice["id"], claim))
                    with self.assertRaises(SystemExit):
                        observer.dispatch_pending(Store(), sender=sender)
                    observer.dispatch_pending(Store(), sender=sender)
                self.assertEqual(self.persisted(notice)["state"], "unknown")
                self.assertIsNone(self.store.claim_notification_delivery(notice))
                sender.assert_called_once()

    def test_each_kind_settles_valid_queue_receipt_and_leaves_unconfirmed_send_unknown(self):
        for kind in KINDS:
            for confirmed in (False, True):
                with self.subTest(kind=kind, confirmed=confirmed):
                    notice = self.notice(kind)
                    stdout = f"Queued message {RECEIPT.upper()} for thread {TARGET}.\n" if confirmed else ""
                    with patch.object(Engine, "status", return_value={"status": "completed"}), \
                         patch.object(codex_notify, "session_path"), \
                         patch("ato.codex_notify.subprocess.run",
                               return_value=SimpleNamespace(returncode=0, stdout=stdout, stderr="")) as queue:
                        stats = observer.dispatch_pending(self.store)
                        self.assertEqual(stats["sent" if confirmed else "unknown"], 1)
                        self.assertEqual(observer.dispatch_pending(Store())["sent"], 0)
                    queue.assert_called_once()
                    row = self.persisted(notice)
                    self.assertEqual((row["state"], row["receipt_id"]),
                                     ("sent", RECEIPT) if confirmed else ("unknown", None))

    def test_queue_requires_one_valid_same_target_receipt_even_on_exit_zero(self):
        valid = f"Queued message {RECEIPT} for thread {TARGET}."
        wrong = f"Queued message {OTHER_RECEIPT} for thread {OTHER}."
        for code, stdout in ((0, ""), (0, wrong), (0, valid + "\n" + wrong), (0, valid + "\n" + valid),
                             (0, f"Queued message broken for thread {TARGET}."), (1, valid),
                             (0, f"Queued message {TARGET} for thread {TARGET}.")):
            with self.subTest(code=code, stdout=stdout), patch.object(codex_notify, "session_path"), \
                    patch("ato.codex_notify.subprocess.run",
                          return_value=SimpleNamespace(returncode=code, stdout=stdout, stderr="")):
                ok, receipt, _ = codex_notify.send_queue_notice(self.root / "codex", TARGET, "fixture", queue_bin="fake")
                self.assertFalse(ok)
                self.assertIsNone(receipt)

    def test_competing_claims_and_conflicting_receipts_settle_only_one_attempt(self):
        notice = self.notice("completion")
        gate = Barrier(2)

        def claim(_):
            store = Store()
            gate.wait(timeout=5)
            return store.claim_notification_delivery(notice)

        with ThreadPoolExecutor(2) as workers:
            claims = list(workers.map(claim, range(2)))
        original, = [token for token in claims if token is not None]
        self.expire(notice)
        fresh = self.store.claim_notification_delivery(notice)
        self.assertNotEqual(original, fresh)
        self.assertFalse(self.store.update_notification(notice["id"], state="muted", claim=original))
        self.assertIsNone(self.store.begin_notification_delivery(notice["id"], original))
        attempt = self.store.begin_notification_delivery(notice["id"], fresh)
        self.assertIsNotNone(attempt)
        self.assertIsNone(self.store.begin_notification_delivery(notice["id"], fresh))
        for disposition in ("muted", "cancelled", "unsupported", "pending"):
            self.assertFalse(self.store.update_notification(notice["id"], state=disposition, claim=fresh))
        self.assertFalse(self.store.update_notification(notice["id"], state="cancelled"))
        with self.assertRaises(TaskError):
            self.store.update_notification(notice["id"], state="sent")
        self.assertFalse(self.store.finish_notification_delivery(notice, original, target_session=TARGET,
                                                                receipt_id=RECEIPT))
        self.assertFalse(self.store.finish_notification_delivery(notice, attempt, target_session=OTHER,
                                                                receipt_id=RECEIPT))

        def finish(receipt):
            store = Store()
            gate.wait(timeout=5)
            return store.finish_notification_delivery(notice, attempt, target_session=TARGET, receipt_id=receipt)

        with ThreadPoolExecutor(2) as workers:
            receipts = (RECEIPT, OTHER_RECEIPT)
            self.assertEqual(sum(workers.map(finish, receipts)), 1)
        row = self.persisted(notice)
        self.assertIn(row["receipt_id"], receipts)
        self.assertTrue(self.store.finish_notification_delivery(notice, attempt, target_session=TARGET,
                                                               receipt_id=row["receipt_id"].upper()))
        self.assertEqual(self.persisted(notice), row)

    def test_changed_payload_or_origin_rejects_begin_and_late_receipts(self):
        for field, changed in (("body", "new text"), ("target_session", OTHER), ("origin_session_id", OTHER)):
            with self.subTest(field=field):
                notice = self.notice("failure")
                claim = self.store.claim_notification_delivery(notice)
                table, key = ("tasks", notice["task_id"]) if field == "origin_session_id" else ("notifications", notice["id"])
                original = TARGET if field.endswith("session_id") else notice[field]
                with self.store.tx() as con:
                    con.execute(f"UPDATE {table} SET {field}=? WHERE id=?", (changed, key))
                self.assertIsNone(self.store.begin_notification_delivery(notice["id"], claim))
                with self.store.tx() as con:
                    con.execute(f"UPDATE {table} SET {field}=? WHERE id=?", (original, key))
                attempt = self.store.begin_notification_delivery(notice["id"], claim)
                self.assertIsNotNone(attempt)
                with self.store.tx() as con:
                    con.execute(f"UPDATE {table} SET {field}=? WHERE id=?", (changed, key))
                self.assertFalse(Store().finish_notification_delivery(notice, attempt, target_session=TARGET,
                                                                      receipt_id=RECEIPT))
                self.assertEqual(self.persisted(notice)["state"], "unknown")
                if field == "origin_session_id":
                    with self.store.tx() as con:
                        con.execute("UPDATE tasks SET origin_session_id=? WHERE id=?", (TARGET, key))

    def test_question_and_outbox_rollback_together_and_answer_wins_before_begin(self):
        with patch.object(Store, "_insert_notification", side_effect=RuntimeError("outbox write interrupted")):
            with self.assertRaises(RuntimeError):
                self.notice("question")
        self.assertEqual(self.store.list_questions(self.task_id), [])
        self.assertEqual(self.store.list_events(self.task_id), [])
        self.assertEqual(self.store.list_notifications(self.task_id), [])
        self.assertEqual(self.store.get_task(self.task_id)["status"], "queued")
        notice = self.notice("question")
        claim = self.store.claim_notification_delivery(notice)
        self.store.answer_question(notice["dedupe_key"].removeprefix("question:"), "fixture answer")
        self.assertIsNone(self.store.begin_notification_delivery(notice["id"], claim))
        self.assertEqual(self.persisted(notice)["error"], "QUESTION_NOT_OPEN")
        sender = Mock()
        observer.dispatch_pending(self.store, sender=sender)
        sender.assert_not_called()

    def test_parent_stop_committed_during_product_observation_prevents_begin(self):
        from ato.workflows.store import membership

        notice = self.notice("parent_task_completion")
        parent = membership(self.store, notice["task_id"])

        def observe(identity):
            self.assertEqual(identity, parent["id"])
            Engine(self.store).store.stop(identity)
            return {"status": "completed"}

        sender = Mock()
        with patch.object(Engine, "status", side_effect=observe):
            observer.dispatch_pending(self.store, sender=sender)
        sender.assert_not_called()
        self.assertEqual(self.persisted(notice)["state"], "cancelled")

    def test_watchdog_state_is_projected_from_outbox_when_a_sample_is_stale(self):
        alert = new_id("notice")
        state = {"revision": 1, "run_id": None, "status": "queued", "sampled_at": 1}
        snapshot = [{"id": alert, "code": "SYNTHETIC", "state": "active", "evidence": {},
                     "first_seen": 1, "last_seen": 1, "notification_state": "pending"}]
        self.store.save_watchdog(self.task_id, state, snapshot)
        self.store.enqueue_notification(dedupe_key=f"watchdog:{alert}", task_id=self.task_id, kind="watchdog",
                                        target_session=TARGET, body="fixture")
        self.assertEqual(observer.dispatch_pending(self.store, sender=Mock(side_effect=TimeoutError))["unknown"], 1)
        self.store.save_watchdog(self.task_id, state, snapshot)
        self.assertEqual(self.store.get_watchdog(self.task_id)[1][0]["notification_state"], "unknown")

    def test_explicit_upgrade_and_rollback_quarantine_legacy_and_keep_started_history(self):
        runtime_control.set_drain(self.store, False, "fixture")
        db = self.store.db_file

        def legacy_insert(con, state, receipt=None):
            notice_id = new_id("notice")
            con.execute("""INSERT INTO notifications(id,dedupe_key,task_id,kind,target_session,body,state,
                           receipt_id,error,created_at,updated_at)
                           VALUES (?, ?, ?, 'completion', ?, 'legacy', ?, ?, 'old evidence', 1, 2)""",
                        (notice_id, notice_id, self.task_id, TARGET, state, receipt))
            return notice_id

        with closing(sqlite3.connect(db)) as con, con:
            con.execute("DROP TRIGGER notifications_legacy_insert")
            con.execute("ALTER TABLE notifications DROP COLUMN delivery_json")
            con.execute("PRAGMA user_version=5")
            old = {state: legacy_insert(con, state, receipt) for state, receipt in (
                ("pending", None), ("claimed", "old-claim"), ("sent", RECEIPT), ("unknown", None))}
        with self.assertRaises(TaskError) as caught:
            Store(db)
        self.assertEqual(caught.exception.code, "LOCAL_SCHEMA_MISMATCH")
        with self.assertRaises(TaskError):
            Store(db, migrate_notifications=True)
        with closing(sqlite3.connect(db)) as con, con:
            self.assertEqual(con.execute("PRAGMA user_version").fetchone()[0], 5)
            con.execute("UPDATE runtime_maintenance SET draining=1 WHERE id=1")
        with config.observer_lock_path().open("a+b") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            with self.assertRaises(TaskError):
                Store(db, migrate_notifications=True)
        code, migrated = run_cli(["system", "notification-schema", "--mode", "upgrade"], store=self.store)
        self.assertEqual(code, 0, migrated)
        self.assertEqual(migrated["data"]["schema_version"], SCHEMA_VERSION)
        rows = {n["id"]: n for n in Store(db).list_notifications()}
        for state in ("pending", "claimed"):
            self.assertEqual((rows[old[state]]["state"], rows[old[state]]["receipt_id"],
                              rows[old[state]]["error"]), ("unknown", None, "LEGACY_DELIVERY_UNCONFIRMED"))
        for state in ("sent", "unknown"):
            item = rows[old[state]]
            self.assertEqual((item["state"], item["error"], item["updated_at"]), (state, "old evidence", 2))
        self.assertEqual(rows[old["sent"]]["receipt_id"], RECEIPT)
        with closing(sqlite3.connect(db)) as con, con:
            late = legacy_insert(con, "pending")
        self.assertEqual(self.persisted({"task_id": self.task_id, "id": late})["state"], "unknown")
        self.assertEqual(self.store.pending_notifications(), [])

        started = self.notice("failure")
        attempt = self.store.begin_notification_delivery(started["id"], self.store.claim_notification_delivery(started))
        pending = self.notice("completion")
        code, rolled_back = run_cli(["system", "notification-schema", "--mode", "rollback"], store=self.store)
        self.assertEqual(code, 0, rolled_back)
        with self.assertRaises(TaskError):
            self.store.finish_notification_delivery(started, attempt, target_session=TARGET, receipt_id=RECEIPT)
        with closing(sqlite3.connect(db)) as con:
            self.assertEqual(con.execute("PRAGMA user_version").fetchone()[0], 5)
            self.assertEqual(con.execute("SELECT COUNT(*) FROM notifications WHERE state IN ('pending','claimed')").fetchone()[0], 0)
            self.assertEqual(con.execute("SELECT json_extract(delivery_json,'$.attempt') FROM notifications WHERE id=?",
                                         (started["id"],)).fetchone()[0], attempt)
        self.store = Store(db, migrate_notifications=True)
        self.assertEqual(self.persisted(pending)["state"], "unknown")
        self.assertEqual(self.persisted(started)["state"], "unknown")
        self.assertEqual(self.store.pending_notifications(), [])
