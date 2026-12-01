"""Claude CLI worker and read-only reviewer adapter."""
from __future__ import annotations

import errno
import json
import os
import uuid

from ato import config
from ato.adapters.base import (
    authentication_failure, reviewer_authentication, worker_authentication, worker_interruption, worker_process_failure, checked_worker_result, checked_review_result,
    ReviewRequest, ReviewResult, WorkerRequest, WorkerResult,
    record_review_output, review_environment, safe_review_detail, secret_values,
    record_worker_output, without_origin,
)
from ato.adapters.sandbox import SandboxUnavailable, run_sandboxed
from ato.spec import WORKER_RESULT_SCHEMA, review_schema, strict_json


def _decode_stream(stdout: bytes) -> tuple[dict | None, dict | None]:
    terminal = None
    for line in stdout.splitlines():
        if not line.strip():
            continue
        try:
            row = json.loads(line)
        except ValueError:
            continue
        if isinstance(row, dict) and row.get("type") == "result":
            terminal = row
    if terminal is None:
        return None, None
    return terminal, terminal.get("structured_output") if isinstance(terminal.get("structured_output"), dict) else None


def _auth_witness(code, stderr, terminal):
    if code == "PROCESS_ERROR" and authentication_failure(stderr):
        return "stderr"
    if terminal and terminal.get("is_error") is True:
        errors = terminal.get("errors")
        if isinstance(errors, list) and any(authentication_failure(message) for message in errors):
            return "terminal_error"
    return None


def run_worker(req: WorkerRequest) -> WorkerResult:
    exe = config.resolve_executable("claude")
    if not exe:
        return WorkerResult(status="blocked", summary="claude CLI is not installed", blocker="EXECUTABLE_UNAVAILABLE")

    readonly = req.sandbox == "read-only"
    tools = "Read,Glob,Grep" if readonly else "Read,Glob,Grep,Edit,Write"
    sid = str(uuid.uuid4())
    argv = [
        exe,
        "--safe-mode", "--restricted", "--no-session-persistence", "--disable-slash-commands",
        "-p", "--output-format", "stream-json", "--verbose", "--permission-mode", "dontAsk",
        "--tools", tools, "--allowedTools", tools, "--strict-mcp-config",
        "--mcp-config", '{"mcpServers":{}}', "--session-id", sid,
        "--json-schema", json.dumps(WORKER_RESULT_SCHEMA),
    ]
    if req.model:
        argv.extend(["--model", req.model])
    env = dict(os.environ, TMPDIR=str(req.runtime_dir / "tmp"),
               CLAUDE_CODE_TMPDIR=str(req.runtime_dir / "tmp"), CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC="1")
    prompt = req.prompt + "\nFinal response must match this JSON schema:\n" + json.dumps(WORKER_RESULT_SCHEMA)
    try:
        rc, stdout, stderr, code = run_sandboxed(req, argv, without_origin(env), prompt=prompt)
    except SandboxUnavailable as exc:
        return exc.worker_result()
    except FileNotFoundError:
        return WorkerResult(status="blocked", summary="Claude worker executable could not be launched",
                            blocker="EXECUTABLE_UNAVAILABLE")
    record_worker_output(req, stdout, stderr)
    if interrupted := worker_interruption("claude", code, rc):
        return interrupted
    terminal, output = _decode_stream(stdout)
    if terminal and req.usage_sample:
        from ato.runtime_usage import sample
        req.usage_sample(sample("claude", terminal.get("usage"), event="result",
                                scope="invocation", thread=terminal.get("session_id"),
                                cost_usd=terminal.get("total_cost_usd")))
    if witness := _auth_witness(code, stderr, terminal):
        return worker_authentication("Claude", rc, witness)
    if rc != 0 or (terminal and terminal.get("is_error")):
        return worker_process_failure("claude", rc, stderr)
    if output is None:
        return WorkerResult("failed", "Claude did not return structured worker JSON.",
                            blocker="INVALID_PROTOCOL", raw_exit=rc)
    try:
        return checked_worker_result(output, rc, metadata={
            "session_id": terminal.get("session_id"), "cost_usd": terminal.get("total_cost_usd"),
        })
    except Exception as exc:
        return WorkerResult(status="failed", summary=f"invalid claude result: {exc}", blocker="INVALID_PROTOCOL", raw_exit=rc)


def run_review(req: ReviewRequest) -> ReviewResult:
    exe = config.resolve_executable("claude")
    if not exe:
        return ReviewResult(ok=False, code="EXECUTABLE_UNAVAILABLE")
    if req.session_mode == "require_resume":
        return ReviewResult(ok=False, code="RESUME_NOT_QUALIFIED")

    sid = str(uuid.uuid4())
    argv = [
        exe,
        "--safe-mode", "--restricted", "--disable-slash-commands", "-p",
        "--output-format", "stream-json", "--verbose", "--permission-mode", "dontAsk",
        "--tools", "Read,Glob,Grep", "--allowedTools", "Read,Glob,Grep",
        "--strict-mcp-config", "--mcp-config", '{"mcpServers":{}}',
        "--json-schema", json.dumps(review_schema(assessments_required=req.assessments_required)),
        "--no-session-persistence", "--session-id", sid,
    ]
    if req.model:
        argv.extend(["--model", req.model])
    if req.effort:
        argv.extend(["--effort", req.effort])
    env = dict(os.environ, TMPDIR=str(req.runtime_dir / "tmp"), CLAUDE_CODE_TMPDIR=str(req.runtime_dir / "tmp"))
    secrets = secret_values()
    try:
        rc, stdout, stderr, code = run_sandboxed(req, argv, review_environment(req, env), prompt=req.prompt)
    except SandboxUnavailable as exc:
        return exc.review_result()
    except FileNotFoundError:
        return ReviewResult(False, "EXECUTABLE_UNAVAILABLE")
    except OSError as exc:
        code = "REVIEW_LAUNCH_FAILED" if exc.errno in (errno.ENOEXEC, errno.EACCES, errno.EPERM) else "PROCESS_ERROR"
        return ReviewResult(ok=False, code=code)
    record_review_output(req, stdout, stderr)
    if code not in ("OK", "PROCESS_ERROR"):
        return ReviewResult(ok=False, code=code)
    terminal, output = _decode_stream(stdout)
    if witness := _auth_witness(code, stderr, terminal):
        return reviewer_authentication(witness)
    if rc != 0 or (terminal is not None and terminal.get("is_error")):
        return ReviewResult(ok=False, code="PROCESS_ERROR")
    if terminal is None or output is None:
        return ReviewResult(ok=False, code="INVALID_PROTOCOL", session_id=sid,
                            detail="receipt: expected a JSON result envelope with structured_output as an object.")
    try:
        return checked_review_result(strict_json(json.dumps(output)), req, sid, secrets)
    except Exception as exc:
        return ReviewResult(ok=False, code="INVALID_PROTOCOL", session_id=sid,
                            detail=safe_review_detail(exc, secrets))
