"""Claude CLI worker and read-only reviewer adapter."""
from __future__ import annotations

import json
import os
import uuid

from ato import config
from ato.adapters.base import (
    ReviewRequest, ReviewResult, WorkerRequest, WorkerResult,
    record_review_output, review_environment, has_secret, redact_secrets, safe_review_detail, secret_values,
    record_worker_output, validate_worker_result, without_origin,
)
from ato.adapters.sandbox import SandboxUnavailable, run_sandboxed
from ato.spec import WORKER_RESULT_SCHEMA, review_schema, strict_json, validate_review_verdict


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
    except OSError:
        return WorkerResult(status="blocked", summary="Claude worker executable could not be launched",
                            blocker="EXECUTABLE_UNAVAILABLE")
    record_worker_output(req, stdout, stderr)
    if code in ("STOPPED", "TIMEOUT"):
        return WorkerResult(status="blocked", summary=f"claude worker {code.lower()}", blocker=code, raw_exit=rc)
    terminal, output = _decode_stream(stdout)
    diag = stderr.lower() + (json.dumps(terminal).lower().encode() if terminal else b"")
    if any(m in diag for m in (b"not logged in", b"no api key", b"authentication required")):
        return WorkerResult(status="blocked", summary="Claude authentication required", blocker="AUTH_BLOCKED", raw_exit=rc)
    if rc != 0 or terminal is None or terminal.get("is_error") or output is None:
        return WorkerResult(status="failed", summary=f"claude exited {rc}",
                            blocker=redact_secrets(stderr.decode("utf-8", "replace"), secret_values())[-500:],
                            raw_exit=rc)
    try:
        parsed = validate_worker_result(output)
        return WorkerResult(
            status=parsed["status"], summary=parsed["summary"],
            blocker=parsed["blocker"], next_step=parsed["next_step"],
            raw_exit=rc, metadata={"session_id": terminal.get("session_id"), "cost_usd": terminal.get("total_cost_usd")},
        )
    except Exception as exc:
        return WorkerResult(status="failed", summary=f"invalid claude result: {exc}", raw_exit=rc)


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
    except OSError:
        return ReviewResult(ok=False, code="PROCESS_ERROR")
    record_review_output(req, stdout, stderr)
    if code not in ("OK", "PROCESS_ERROR"):
        return ReviewResult(ok=False, code=code)
    terminal, output = _decode_stream(stdout)
    diag = stderr.lower() + (json.dumps(terminal).lower().encode() if terminal else b"")
    if any(m in diag for m in (b"not logged in", b"not authenticated", b"login required")):
        return ReviewResult(ok=False, code="AUTH_BLOCKED")
    if rc != 0 or (terminal is not None and terminal.get("is_error")):
        return ReviewResult(ok=False, code="PROCESS_ERROR")
    if terminal is None or output is None:
        return ReviewResult(ok=False, code="INVALID_PROTOCOL", session_id=sid,
                            detail="receipt: expected a JSON result envelope with structured_output as an object.")
    try:
        verdict = validate_review_verdict(strict_json(json.dumps(output)), assessments_required=req.assessments_required)
        if has_secret(verdict, secrets):
            return ReviewResult(ok=False, code="SECRET_IN_REVIEW")
        return ReviewResult(ok=True, code="OK", verdict=verdict, session_id=sid)
    except Exception as exc:
        return ReviewResult(ok=False, code="INVALID_PROTOCOL", session_id=sid,
                            detail=safe_review_detail(exc, secrets))
