from unittest.mock import Mock, patch

from ato import inbox, observer
from ato.adapters.base import WorkerResult
from ato.workflows import exception_notices
from test_workflows import WorkflowFixture, specification


class WorkflowExceptionNoticeTests(WorkflowFixture):
    def setUp(self):
        super().setUp()
        self.enterContext(patch("ato.codex_notify.session_path", return_value="/synthetic/rollout.jsonl"))

    def blocked(self):
        spec = specification(self.repo)
        spec["children"] = spec["children"][:1]
        parent = self.submit(spec, origin=("codex", "11111111-2222-3333-4444-555555555555"))
        self.engine.tick(parent)
        self.finish(parent, "a", lambda _: WorkerResult("blocked", "Missing synthetic fixture", blocker="WORKER_BLOCKED"))
        self.assertEqual(self.engine.tick(parent)["status"], "blocked")
        return parent

    def test_current_block_sends_once_and_survives_resampling(self):
        parent = self.blocked()
        sender = Mock(return_value=(True, "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", None))
        for _ in range(2):
            exception_notices.sample(self.tasks)
            observer.dispatch_pending(self.tasks, sender=sender)
        sender.assert_called_once()
        self.assertIn(parent, sender.call_args.args[2])
        notices = [n for n in self.tasks.list_notifications() if n["kind"] == exception_notices.BLOCKED]
        self.assertEqual([(n["state"], n["receipt_id"]) for n in notices],
                         [("sent", "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee")])

    def test_stop_cancels_queued_block_before_delivery(self):
        parent = self.blocked()
        exception_notices.sample(self.tasks)
        self.engine.stop(parent)
        sender = Mock()
        observer.dispatch_pending(self.tasks, sender=sender)
        sender.assert_not_called()
        self.assertIn("cancelled", [n["state"] for n in self.tasks.list_notifications() if n["kind"] == exception_notices.BLOCKED])

    def test_answer_cancels_waiting_input_even_before_next_parent_tick(self):
        spec = specification(self.repo)
        spec["children"] = spec["children"][:1]
        parent = self.submit(spec, origin=("codex", "11111111-2222-3333-4444-555555555555"))
        self.engine.tick(parent)
        self.finish(parent, "a", lambda _: WorkerResult("needs_input", "Which synthetic input?"))
        view = self.engine.tick(parent)
        self.assertEqual(view["status"], "waiting_input")
        child = view["nodes"]["a"]["task_id"]
        question, = self.tasks.list_questions(child, state="open")
        exception_notices.sample(self.tasks)
        inbox.record_answer(self.tasks, question["id"], "Fixture")
        sender = Mock()
        observer.dispatch_pending(self.tasks, sender=sender)
        sender.assert_not_called()
        notice, = [n for n in self.tasks.list_notifications() if n["kind"] == exception_notices.INPUT]
        self.assertEqual((notice["state"], notice["error"]), ("cancelled", "PARENT_EXCEPTION_RESOLVED"))
