"""Execution-policy regressions using synthetic process, clock and RPC boundaries."""
from pathlib import Path
from types import SimpleNamespace
from tempfile import TemporaryDirectory
import json
import os
import unittest
from unittest.mock import Mock, call, patch

from ato import config, observer, process, runtime_failure, watchdog
from ato.adapters import acpx, base, codex_app_server
from ato.cluster.scheduler import Scheduler
from ato.cluster.service import node_observation
from ato.spec import TaskError, new_id
from ato.store import Store


class VirtualClock:
    def __init__(self):
        self.now = 0.0

    def monotonic(self):
        return self.now


class ExecutionPolicyTests(unittest.TestCase):
    def test_both_subprocess_input_modes_can_exceed_old_deadlines_and_stop(self):
        for pipe_input in (False, True):
            for stopping in (False, True):
                with self.subTest(pipe_input=pipe_input, stopping=stopping), TemporaryDirectory() as root:
                    clock = VirtualClock()
                    timestamps = iter((601, 3601, 7201, 86401))
                    proc = Mock(pid=123, returncode=0, stdin=Mock() if pipe_input else None)
                    selector = Mock()
                    selector.get_map.return_value = {"stdout": proc.stdout}
                    checkpoints = []

                    def select(wait):
                        self.assertGreater(wait, 0)
                        checkpoints.append(next(timestamps))
                        clock.now = checkpoints[-1]
                        return []

                    selector.select.side_effect = select
                    events = Mock()

                    def cleanup(child):
                        events.cleanup(child)
                        selector.get_map.return_value = {}

                    with patch.object(base, "time", clock), patch.object(base, "_spawn", return_value=proc) as spawn, \
                         patch.object(base.os, "set_blocking"), patch.object(process, "identity", return_value="birth"), \
                         patch.object(process, "probe_exited", side_effect=lambda _: not stopping and clock.now >= 86401), \
                         patch.object(base.selectors, "DefaultSelector") as selector_type, \
                         patch.object(base, "terminate_popen", side_effect=cleanup):
                        selector_type.return_value.__enter__.return_value = selector
                        result = base.run_bounded_subprocess(
                            ["synthetic"], cwd=Path(root), env={}, prompt="fixture", pipe_io=pipe_input, timeout=None,
                            stop_check=lambda: stopping and clock.now >= 86401, on_child=events.child,
                        )
                    self.assertEqual(result[-1], "STOPPED" if stopping else "OK")
                    self.assertEqual(checkpoints, [601, 3601, 7201, 86401])
                    self.assertEqual(events.mock_calls, [call.child(123, "birth"), call.cleanup(proc), call.child(None, None)])
                    self.assertEqual(spawn.call_args.kwargs["stdin"] == base.subprocess.PIPE, pipe_input)

    def test_native_late_ack_and_correlated_terminal_have_no_execution_deadline(self):
        clock = VirtualClock()
        request = SimpleNamespace(prompt="fixture", runtime_dir=Path("/synthetic/runtime"),
                                  stop_check=lambda: False, live_input=None,
                                  runtime_event=Mock(), on_activity=Mock())
        session = codex_app_server.Session(Mock(), request)
        self.addCleanup(session.selector.close)
        session.thread, session.sandbox = "thread", {}

        def pump(deadline=None):
            self.assertIsNone(deadline)
            if session.waiting:
                clock.now = 7201
                session.response = {"result": {"turn": {"id": "turn"}}}
                return
            clock.now = 86401
            session.receive(json.dumps({"method": "item/completed", "params": {
                "threadId": "thread", "turnId": "turn",
                "item": {"type": "agentMessage", "text": json.dumps({
                    "status": "completed", "summary": "fixture pass", "blocker": "", "next_step": "",
                })}}}).encode())
            session.receive(b'{"method":"turn/completed","params":{"threadId":"thread","turn":{"id":"turn","status":"completed"}}}')

        with patch.object(codex_app_server, "time", clock), patch.object(session, "initialize"), \
             patch.object(session, "send"), patch.object(session, "pump", side_effect=pump):
            result = session.work()
        self.assertEqual(result.status, "completed")
        self.assertEqual(clock.now, 86401)
        self.assertEqual(request.runtime_event.call_args.args[0], "native_turn_terminal")

    def test_native_stop_keeps_a_short_interrupt_deadline(self):
        clock = VirtualClock()
        request = SimpleNamespace(prompt="fixture", runtime_dir=Path("/synthetic/runtime"),
                                  stop_check=lambda: clock.now >= 7201,
                                  live_input=None, runtime_event=None)
        session = codex_app_server.Session(Mock(), request)
        self.addCleanup(session.selector.close)
        session.thread, session.sandbox = "thread", {}

        def rpc(method, params, deadline=None, *, stopping=False):
            if method == "turn/start":
                self.assertIsNone(deadline)
                session.submitted = True
                return {"turn": {"id": "turn"}}
            self.assertEqual(method, "turn/interrupt")
            self.assertTrue(stopping)
            self.assertEqual(deadline, 7201 + codex_app_server.STOP_SECONDS)
            session.terminal = {"id": "turn", "status": "interrupted"}

        def pump(deadline=None):
            self.assertIsNone(deadline)
            clock.now = 7201

        with patch.object(codex_app_server, "time", clock), patch.object(session, "initialize"), \
             patch.object(session, "rpc", side_effect=rpc), patch.object(session, "pump", side_effect=pump):
            self.assertEqual(session.work().blocker, "STOPPED")

    def test_acpx_review_receipt_wait_after_dispatch_has_no_wall_clock_limit(self):
        clock = VirtualClock()
        bridge = object.__new__(acpx._BridgeReview)
        bridge.req = SimpleNamespace(worktree=Path("/synthetic"), prompt="fixture",
                                     stop_check=lambda: False, on_activity=Mock())
        bridge.request_id, bridge.input_fd, bridge.output_fd = "fixture", 41, 42
        bridge.done, bridge.dispatch, bridge.stopping = None, None, False
        times = iter((1, 601, 3601, 7201, 86401, 86401.25))

        def select(*args):
            clock.now = next(times)
            return ([42] if clock.now in {1, 7201, 86401, 86401.25} else [], [], [])

        def frame(record):
            if record["type"] == "dispatched":
                bridge.dispatch = {"accepted": True}
            else:
                bridge.done = record

        with patch.object(acpx, "time", clock), patch.object(acpx, "_write_start") as start, \
             patch.object(acpx.select, "select", side_effect=select), patch.object(bridge, "handle", side_effect=frame), \
             patch.object(acpx.os, "read", side_effect=[
                 b'{"type":"dispatched"}\n', b'{"type":"activity","request_id":"fixture"}\n' * 6,
                 b'{"type":"done"}\n', b"",
             ]):
            bridge.exchange({"launcher": "/fixture-launcher", "runtime": "/fixture-runtime"})
        self.assertNotIn("timeout_ms", json.loads(start.call_args.args[1]))
        self.assertEqual(bridge.done["type"], "done")
        self.assertEqual(bridge.req.on_activity.call_count, 6)


class ObservationPolicyTests(unittest.TestCase):
    def sample(self, when, *, execution="active", progress="initial", disposition="live", baseline=False):
        return {"task_id": "task-fixture", "run_id": "run-fixture", "revision": 1, "created_at": 1,
                "sampled_at": when, "interval_seconds": 30, "observer_started_at": 1, "baseline": baseline,
                "status": "running", "reason": None, "execution": {"state": execution, "run_id": "run-fixture"},
                "stage": {"category": "execution", "steps": []}, "run_history": [{"phase": "running", "kind": "initial"}],
                "evidence_complete": True, "diff_error": None, "violations": [], "progress": progress,
                "observation": {"phase": "running", "owner": {"disposition": disposition}}}

    def test_quiet_ticks_and_restart_leave_execution_alone(self):
        state, alerts = watchdog.reduce_sample(None, [], self.sample(10))
        self.assertEqual(state["metrics"]["observation"]["state"], "active")
        for now in range(40, 86442, 30):
            sample = self.sample(now)
            state, alerts = watchdog.reduce_sample(state, alerts, sample)
            self.assertEqual(watchdog.reduce_sample(state, alerts, sample), (state, alerts))
            self.assertEqual(state["metrics"]["observation"]["state"], "quiet")
            self.assertFalse(alerts)
        self.assertGreater(state["metrics"]["observed_active_seconds"], 7200)
        restarted = {**self.sample(90001), "observer_started_at": 90000}
        state, alerts = watchdog.reduce_sample(state, alerts, restarted)
        self.assertEqual(state["metrics"]["observation"]["state"], "active")
        state, _ = watchdog.reduce_sample(state, alerts, {**restarted, "progress": "output", "sampled_at": 90031})
        self.assertEqual(state["metrics"]["observation"]["state"], "progressing")

    def test_confirmed_owner_loss_retains_uncertainty_and_deduplication(self):
        lost = self.sample(100, execution="unknown", disposition="absent")
        state, alerts = watchdog.reduce_sample(None, [], lost)
        self.assertFalse(alerts)
        state, alerts = watchdog.reduce_sample(state, alerts, {**lost, "sampled_at": 130})
        self.assertEqual([alert["code"] for alert in alerts], ["EXECUTION_UNVERIFIED"])
        alerts[0]["notification_state"] = "unknown"
        restarted = {**lost, "sampled_at": 9999, "observer_started_at": 9998}
        state, retained = watchdog.reduce_sample(state, alerts, restarted)
        self.assertEqual(retained[0]["id"], alerts[0]["id"])
        self.assertEqual(retained[0]["notification_state"], "unknown")
        self.assertFalse(state["metrics"]["observation"]["execution_verified"])
        self.assertEqual(state["metrics"]["observation"]["state"], "exited")

    def test_observer_stop_and_restart_only_qualify_current_samples(self):
        with TemporaryDirectory() as root, patch.dict(os.environ, {"ATO_HOME": root, "CODEX_HOME": root}):
            store = Mock(db_file=config.db_path())
            store.get_task.return_value = {"revision": 1, "active_run_id": "run-fixture", "status": "running"}
            store.get_watchdog.return_value = watchdog.reduce_sample(None, [], self.sample(100))
            row = {"state": "watching", "pid": 123, "pid_identity": "observer-birth", "database": str(store.db_file),
                   "heartbeat": 100, "started_at": 1}
            observer._write_state(config.observer_state_path(), row)
            with patch.object(process, "disposition", return_value="live"), \
                 patch.object(process, "stop_pid_group", return_value=True) as stop:
                self.assertEqual(watchdog.public_status(store, "task-fixture", now=101)["observation"]["state"], "active")
                observer.stop_daemon()
                stop.assert_called_once_with(123, "observer-birth")
                stopped = watchdog.public_status(store, "task-fixture", now=102)["observation"]
                self.assertEqual(stopped["state"], "observer_unavailable")
                self.assertEqual(stopped["last_sample"]["state"], "active")

                observer._write_state(config.observer_state_path(), {**row, "pid": 456, "started_at": 103, "heartbeat": 103})
                restarted = watchdog.public_status(store, "task-fixture", now=104)["observation"]
                self.assertEqual(restarted["state"], "unknown")
                self.assertFalse(restarted["current"])

    def test_unknown_watchdog_send_is_not_repeated_after_restart(self):
        with TemporaryDirectory() as root, patch.dict(os.environ, {"ATO_HOME": root, "CODEX_HOME": root}):
            store = Store()
            task_id = new_id("task")
            store.create_task(task_id=task_id, repo_root=root, repo_key=root, base_commit="a" * 40,
                              branch="ato/" + task_id, worktree_path=root, spec_doc={}, spec_sha256="b" * 64,
                              origin_kind="codex", origin_session_id="synthetic")
            store.save_watchdog(task_id, {"status": "running"}, [
                {"id": "fixture", "code": "SYNTHETIC", "state": "active", "evidence": {},
                 "first_seen": 1, "last_seen": 1},
            ])
            store.enqueue_notification(dedupe_key="watchdog:fixture", task_id=task_id, kind="watchdog",
                                       target_session="synthetic", body="fixture")
            sender = Mock(side_effect=TimeoutError)
            self.assertEqual(observer.dispatch_pending(store, sender=sender)["unknown"], 1)
            self.assertEqual(observer.dispatch_pending(Store(), sender=sender)["unknown"], 0)
            sender.assert_called_once()
            self.assertEqual(store.list_notifications(task_id)[0]["state"], "unknown")

    def test_rpc_timeout_preserves_remote_reservation_and_last_sample(self):
        authority = Mock()
        authority.claim.return_value = {"task_id": "task-fixture", "node_id": "node-a", "epoch": 7}
        authority.get.return_value = {"reserved": True}
        client = Mock()
        client.call.side_effect = TaskError("NODE_TIMEOUT")
        scheduler = Scheduler(SimpleNamespace(lease_seconds=30), store=authority, client=client, owner_id="fixture")
        self.assertTrue(scheduler.tick())
        authority.unreachable.assert_called_once_with("task-fixture", "fixture", 7, "NODE_TIMEOUT")
        authority.observe.assert_not_called()
        authority.release.assert_called_once_with("task-fixture", "fixture", 7)  # Lease release only.
        sample = {"state": "active", "current": True, "sampled_at": 100, "last_sample": {"state": "active"}}
        health = {"node_id": "node-a", "ready": True, "heartbeat": 101}
        with patch("ato.cluster.service.time.time", return_value=102):
            view = node_observation(health, {"watchdog": {"observation": sample}}, remote_error="NODE_TIMEOUT")
        self.assertEqual(view["state"], "node_unreachable")
        self.assertFalse(view["current"])
        self.assertEqual(view["last_sample"], {"state": "active"})

    def test_verification_owner_loss_uses_existing_unknown_dispatch_gate(self):
        store = Mock()
        with self.assertRaises(RuntimeError):
            with runtime_failure.verification_dispatch(store, "task-fixture", "run-fixture", "host_checks"):
                raise RuntimeError("abrupt exit")
        self.assertEqual([entry.args[1] for entry in store.append_event.call_args_list], ["verification_dispatch_open"])
        self.assertTrue(store.append_event.call_args.kwargs["durable"])
