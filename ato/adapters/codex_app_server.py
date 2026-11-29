"""Codex app-server stdio worker using the v2 protocol emitted by CLI 0.171.0."""
from __future__ import annotations

import errno
import os
import selectors
import subprocess
import time

from ato import __version__, config, process, runtime_usage, task_material
from ato.adapters.base import BoundedLines, WorkerResult, checked_worker_result, prepare_runtime
from ato.adapters.codex import _clean_env, worker_mcp_args, worker_overrides
from ato.runtime_failure import Failure
from ato.spec import TaskError, WORKER_RESULT_SCHEMA, canonical_json, sha256_bytes, strict_json

STARTUP_SECONDS = 15
STOP_SECONDS = 3
MAX_LINE = 1024 * 1024
TRANSPORT = "app_server"
ERRORS = {
    "contextWindowExceeded": "context_overflow",
    "sessionBudgetExceeded": "quota",
    "usageLimitExceeded": "quota",
    "rateLimitExceeded": "rate_limit",
    "serverOverloaded": "overload",
    "policyCapacityUnavailable": "overload",
    "flexUnavailable": "model_unavailable",
    "modelNotFound": "model_unavailable",
    "internalServerError": "provider_error",
    "unauthorized": "auth",
    "httpConnectionFailed": "network",
    "responseStreamConnectionFailed": "network",
    "responseStreamDisconnected": "network",
    "responseTooManyFailedAttempts": "provider_error",
    "threadRollbackFailed": "session_invalid",
    "sandboxError": "protocol",
    "badRequest": "protocol",
}


class Unavailable(Exception):
    pass


class Halted(Exception):
    pass


class RpcDeadline(Unavailable):
    pass


class RpcError(Exception):
    def __init__(self, code, data):
        self.code = code
        self.data = data


def _text(prompt):
    return [{"type": "text", "text": prompt}]


def _identifier(value):
    return isinstance(value, str) and 0 < len(value) <= 128 and all(
        ch.isascii() and (ch.isalnum() or ch in "-_.") for ch in value)


class Session:
    def __init__(self, proc, req, tmpdir=None):
        self.proc, self.req = proc, req
        self.tmpdir = tmpdir if tmpdir is not None else req.runtime_dir / "tmp"
        self.selector = selectors.DefaultSelector()
        self.lines = BoundedLines(self.receive, MAX_LINE)
        self.seq = 0
        self.waiting = None
        self.response = None
        self.outgoing = bytearray()
        self.thread = self.turn = None
        self.terminal = self.final = self.last_error = None
        self.submitted = False
        self.stop_at = None
        self.interrupted = False
        self.file_effect = False
        self.usage_total = None
        self.steering_paused = False

    def __enter__(self):
        try:
            for stream in (self.proc.stdin, self.proc.stdout):
                os.set_blocking(stream.fileno(), False)
            self.selector.register(self.proc.stdout, selectors.EVENT_READ)
            return self
        except BaseException:
            self.selector.close()
            raise

    def __exit__(self, *_exc):
        self.selector.close()

    def send(self, message):
        encoded = canonical_json(message) + b"\n"
        if len(self.outgoing) + len(encoded) > MAX_LINE:
            raise Unavailable
        if not self.outgoing:
            self.selector.register(self.proc.stdin, selectors.EVENT_WRITE)
        self.outgoing.extend(encoded)

    def receive(self, data):
        if data is None:
            raise Unavailable
        if not data.strip():
            return
        msg = strict_json(data, "INVALID_PROTOCOL")
        method = msg.get("method")
        if method is None:
            if type(msg.get("id")) is int and self.waiting is not None and msg["id"] == self.waiting:
                self.response = msg
            return
        if "id" in msg:
            # Approval policy 'never' remains authoritative. Decline server requests
            # for a tool, permission, credentials, or an approval via JSON-RPC.
            self.send({"id": msg["id"], "error": {"code": -32601, "message": "Interaction unavailable"}})
            return
        params = msg.get("params")
        if not isinstance(params, dict) or not self.thread or params.get("threadId") != self.thread:
            return
        turn = params.get("turn") if isinstance(params.get("turn"), dict) else {}
        turn_id = turn.get("id") or params.get("turnId")
        # The thread is fresh and only one turn/start is sent. Notifications can precede its reply.
        if not self.submitted or not _identifier(turn_id) or self.turn not in (None, turn_id):
            return
        if self.turn is None:
            self.turn = turn_id
        if self.req.on_activity:
            self.req.on_activity()
        if method == "turn/completed" and turn.get("status") in {"completed", "failed", "interrupted"}:
            self.terminal = turn
        elif method == "item/completed":
            item = params.get("item")
            if (isinstance(item, dict) and item.get("type") == "agentMessage"
                    and item.get("phase") in {None, "final_answer"} and isinstance(item.get("text"), str)):
                self.final = item["text"]
            elif (isinstance(item, dict) and item.get("type") == "fileChange"
                  and item.get("status") == "completed" and bool(item.get("changes"))):
                self.file_effect = True
        elif method == "error" and params.get("willRetry") is False:
            self.last_error = params.get("error")
        elif method == "thread/tokenUsage/updated":
            usage = params.get("tokenUsage")
            if isinstance(usage, dict) and isinstance(usage.get("total"), dict):
                total = usage["total"]
                count = total.get("totalTokens")
                if type(count) is int and 0 <= count and (
                        self.usage_total is None or count >= self.usage_total["totalTokens"]):
                    self.usage_total = total
                    self.record_usage()

    def pump(self, deadline=None):
        wait = 0.1
        if deadline is not None:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise RpcDeadline
            wait = min(wait, remaining)
        for key, _ in self.selector.select(wait):
            try:
                if key.fileobj is self.proc.stdin:
                    written = os.write(self.proc.stdin.fileno(), self.outgoing[:65536])
                    del self.outgoing[:written]
                    if not self.outgoing:
                        self.selector.unregister(self.proc.stdin)
                else:
                    data = os.read(self.proc.stdout.fileno(), 65536)
                    if not data:
                        raise Unavailable
                    self.lines.feed(data)
            except BlockingIOError:
                continue

    def stop_due(self):
        if self.stop_at is None:
            if self.req.stop_check and self.req.stop_check():
                self.stop_at = time.monotonic()
        return self.stop_at is not None

    def rpc(self, method, params, deadline=None, *, stopping=False):
        if not stopping and self.stop_due():
            raise Halted
        self.seq += 1
        self.waiting, self.response = self.seq, None
        try:
            self.send({"id": self.waiting, "method": method, "params": params})
            if method == "turn/start":
                self.submitted = True
            while self.response is None:
                # A correlated terminal notification can settle a turn whose start reply was delayed.
                if method == "turn/start" and self.terminal:
                    return {"turn": {"id": self.turn}}
                if not stopping and self.stop_due():
                    raise Halted
                if self.terminal and method == "turn/steer":
                    # An in-flight steer may have executed even with no response.
                    raise Halted
                self.pump(deadline)
            error = self.response.get("error")
            if isinstance(error, dict):
                raise RpcError(error.get("code"), error.get("data"))
            result = self.response.get("result")
            if not isinstance(result, dict):
                raise Unavailable
            return result
        finally:
            self.waiting, self.response = None, None

    def initialize(self):
        startup = time.monotonic() + STARTUP_SECONDS
        initialized = self.rpc("initialize", {"clientInfo": {"name": "ato", "version": __version__}}, startup)
        if not all(isinstance(initialized.get(key), str) and initialized[key]
                   for key in ("codexHome", "platformFamily", "platformOs", "userAgent")):
            raise Unavailable
        self.send({"method": "initialized"})
        req = self.req
        permissions = req.permissions or {}
        options = {"cwd": str(req.worktree), "approvalPolicy": "never", "sandbox": req.sandbox,
                   "ephemeral": True, "config": worker_overrides(req)}
        if req.model:
            options["model"] = req.model
        reply = self.rpc("thread/start", options, startup)
        sandbox = reply.get("sandbox")
        sandbox_kind = {"read-only": "readOnly", "workspace-write": "workspaceWrite"}[req.sandbox]
        allowed_roots = {str(req.worktree), str(self.tmpdir), *permissions.get("writable_roots", [])}
        if (not isinstance(sandbox, dict) or sandbox.get("type") != sandbox_kind
                or not isinstance(sandbox.get("writableRoots", []), list)
                or not all(isinstance(root, str) and root in allowed_roots for root in sandbox.get("writableRoots", []))
                or reply.get("approvalPolicy") != "never" or reply.get("cwd") != str(req.worktree)
                or permissions.get("network_access") is False and sandbox.get("networkAccess", False) is not False):
            raise Unavailable
        thread = reply.get("thread")
        if not isinstance(thread, dict) or not _identifier(thread.get("id")):
            raise Unavailable
        self.thread = thread["id"]
        policy_fields = ("type", "networkAccess", "writableRoots", "excludeTmpdirEnvVar", "excludeSlashTmp")
        self.sandbox = {key: sandbox[key] for key in policy_fields if key in sandbox}

    def work(self):
        self.initialize()
        if self.stop_due():
            raise Halted
        try:
            reply = self.rpc("turn/start", {"threadId": self.thread, "input": _text(self.req.prompt),
                             "outputSchema": WORKER_RESULT_SCHEMA, "approvalPolicy": "never",
                             "sandboxPolicy": self.sandbox})
            turn = reply.get("turn")
            if not isinstance(turn, dict) or not _identifier(turn.get("id")) or self.turn not in (None, turn["id"]):
                raise Unavailable
            self.turn = turn["id"]
            self.event("native_turn_started", {})
            while self.terminal is None and not self.stop_due():
                # Read available terminal notifications before considering another input.
                self.pump()
                if self.terminal is None and not self.stop_due() and not self.steering_paused and self.req.live_input:
                    self.steer()
        except Halted:
            if not self.submitted:
                raise
        except RpcError as exc:
            if exc.code == -32601 and self.turn is None:
                self.submitted = False
            raise
        if self.stop_at is not None and self.terminal is None:
            self.interrupt()
        if self.terminal is None:
            raise Unavailable
        self.event("native_turn_terminal", {"status": self.terminal["status"]})
        return self.result()

    def steer(self):
        record = self.req.live_input()
        if not record or self.stop_due() or self.terminal:
            return
        binding = {key: record[key] for key in ("input_id", "revision", "authority")}
        if self.event("native_input_offered", binding) is False:
            return
        try:
            result = self.rpc("turn/steer", {"threadId": self.thread, "expectedTurnId": self.turn,
                              "clientUserMessageId": record["input_id"],
                              "input": _text(task_material.prompt_section([record]))},
                              time.monotonic() + 5)
        except RpcError as exc:
            if (exc.code == -32601 or
                    isinstance(exc.data, dict) and "activeTurnNotSteerable" in exc.data):
                self.event("native_input_rejected", binding)
            self.steering_paused = True
            return
        except RpcDeadline:
            self.steering_paused = True
            return
        if result.get("turnId") != self.turn:
            self.steering_paused = True
            return
        self.event("native_input_ack", binding)

    def interrupt(self):
        deadline = self.stop_at + STOP_SECONDS
        try:
            if self.turn:
                self.rpc("turn/interrupt", {"threadId": self.thread, "turnId": self.turn}, deadline, stopping=True)
                self.interrupted = True
            while self.terminal is None:
                if self.turn and not self.interrupted:
                    self.rpc("turn/interrupt", {"threadId": self.thread, "turnId": self.turn}, deadline, stopping=True)
                    self.interrupted = True
                self.pump(deadline)
        except RpcError:
            # The turn may have completed concurrently. Only the notification settles it.
            while self.terminal is None:
                self.pump(deadline)

    def event(self, kind, detail):
        if self.req.runtime_event:
            return self.req.runtime_event(kind, {"thread_id": self.thread, "turn_id": self.turn, **detail})
        return None

    def failure(self, *, terminal=False):
        error = (self.terminal or {}).get("error") or self.last_error
        info = error.get("codexErrorInfo") if isinstance(error, dict) else None
        code = next(iter(info)) if isinstance(info, dict) and len(info) == 1 else info
        if not isinstance(code, str) or code not in ERRORS:
            code = "TURN_FAILED" if terminal else "TERMINAL_UNVERIFIED" if self.submitted else "CODEX_APP_UNSUPPORTED"
        category = ERRORS.get(code, "protocol" if not self.submitted else "unknown")
        if code == "httpConnectionFailed" and isinstance(info, dict) and isinstance(info.get(code), dict):
            status = info[code].get("httpStatusCode")
            if type(status) is int:
                category = {401: "auth", 402: "billing", 429: "rate_limit", 503: "overload"}.get(status, category)
                if category != "network":
                    code = f"httpConnectionFailed_{status}"
        # A failed turn is terminal at the protocol level. It may have executed tools
        # and a recognized transport failure may still have an unknown upstream outcome.
        return Failure("codex", TRANSPORT, "turn_event" if terminal else "stdio", code, category,
                       "terminal" if terminal else "submitted" if self.submitted else "pre_execution",
                       "unknown" if self.submitted else "none",
                       "occurred" if self.file_effect else "unknown" if self.submitted else "none",
                       "external" if category in {"network", "auth", "rate_limit", "quota", "overload",
                                                  "model_unavailable", "provider_error", "billing"} else "unknown")

    def result(self):
        phase = self.terminal["status"]
        if phase == "interrupted" and self.stop_at is not None:
            return WorkerResult("blocked", "Codex returned an interrupted turn.", blocker="STOPPED",
                                metadata={"reported_result": True})
        if phase != "completed":
            failure = self.failure(terminal=True)
            return WorkerResult("blocked", "Codex did not complete the turn.", blocker=failure.code,
                                metadata={"failure": failure})
        try:
            return checked_worker_result(strict_json(self.final, "INVALID_PROTOCOL"), 0)
        except (TypeError, TaskError, ValueError):
            failure = Failure("codex", TRANSPORT, "turn_event", "INVALID_PROTOCOL", "protocol", "terminal",
                              "occurred", "occurred" if self.file_effect else "unknown", "ato")
            return WorkerResult("failed", "Codex completed without a valid structured result.",
                                blocker="INVALID_PROTOCOL", metadata={"failure": failure})

    def record_usage(self):
        if self.usage_total is not None and self.req.usage_sample:
            total = self.usage_total
            event = sha256_bytes(canonical_json({key: total.get(key) for key in
                                 ("totalTokens", "inputTokens", "outputTokens", "cachedInputTokens", "cacheWriteInputTokens")}))
            self.req.usage_sample(runtime_usage.sample(
                "codex_app_server", total, event=event, scope="fresh_thread", thread=self.thread))


def run_worker(req, *, network_args=(), tmpdir=None):
    executable = config.resolve_executable("codex")
    if not executable:
        return WorkerResult("blocked", "Codex CLI is unavailable.", blocker="EXECUTABLE_UNAVAILABLE")
    prepare_runtime(req.runtime_dir)
    try:
        child = subprocess.Popen([executable, "app-server", *worker_mcp_args(), *network_args, "--listen", "stdio://"], cwd=req.worktree,
                                 env=_clean_env(req.runtime_dir, tmpdir), stdin=subprocess.PIPE,
                                 stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, start_new_session=True)
    except OSError as exc:
        transient = exc.errno == errno.EAGAIN
        failure = Failure("codex", TRANSPORT, "spawn", "EAGAIN" if transient else "CODEX_APP_UNSUPPORTED",
                          "provider_error" if transient else "protocol", "pre_execution", "none", "none", "ato")
        return WorkerResult("failed", "Codex app-server could not be launched.", blocker=failure.code,
                            metadata={"failure": failure})
    session = Session(child, req, tmpdir)
    try:
        birth = process.identity(child.pid)
        if req.on_child:
            req.on_child(child.pid, birth)
        with session:
            if not birth:
                raise Unavailable
            return session.work()
    except Halted:
        if not session.submitted:
            return WorkerResult("blocked", "Codex stopped before turn submission.", blocker="STOPPED",
                                metadata={"reported_result": True})
        failure = session.failure()
        return WorkerResult("blocked", "Codex turn outcome is unknown.", blocker=failure.code,
                            metadata={"failure": failure})
    except (OSError, Unavailable, RpcError, TaskError, ValueError):
        failure = session.failure()
        return WorkerResult("blocked", "Codex app-server did not return a usable terminal result.",
                            blocker=failure.code, metadata={"failure": failure})
    finally:
        try:
            process.terminate_popen(child)
        except (OSError, subprocess.SubprocessError):
            raise TaskError("CLEANUP_BLOCKED") from None
        finally:
            child.stdin.close()
            child.stdout.close()
        if req.on_child:
            req.on_child(None, None)
