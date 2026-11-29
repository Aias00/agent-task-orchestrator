"""AGY read-only reviewer adapter."""
from __future__ import annotations

import errno
import json
import os

from ato import config
from ato.adapters.base import (
    MAX_ARG_BYTES, prepare_runtime, ReviewRequest, ReviewResult,
    record_review_output, review_environment, has_secret, safe_review_detail, secret_values,
)
from ato.adapters.sandbox import SandboxUnavailable, run_sandboxed
from ato.spec import (review_schema, strict_json,
                      validate_review_response, validate_review_verdict)


def run_review(req: ReviewRequest) -> ReviewResult:
    exe = config.resolve_executable("agy")
    if not exe:
        return ReviewResult(ok=False, code="EXECUTABLE_UNAVAILABLE")
    if len(req.prompt.encode("utf-8")) >= MAX_ARG_BYTES:
        return ReviewResult(ok=False, code="REVIEW_PROMPT_TOO_LARGE")

    prepare_runtime(req.runtime_dir)
    schema_path = req.runtime_dir / "review-schema.json"
    response = req.review_phase == "response"
    schema_path.write_text(json.dumps(review_schema(response=response, assessments_required=req.assessments_required)), encoding="utf-8")

    persistent = req.session_mode != "fresh_only"
    argv = [
        exe,
        "-p", req.prompt, "--output-format", "json",
        "--json-schema", str(schema_path), "--disable-slash-commands",
        "--print-timeout", f"{req.timeout_seconds}s",
    ]
    if persistent and req.resume_session_id:
        argv.extend(["--conversation", req.resume_session_id])
    if req.model:
        argv.extend(["--model", req.model])
    if req.effort:
        argv.extend(["--effort", req.effort])

    env = dict(os.environ, TMPDIR=str(req.runtime_dir / "tmp"))
    secrets = secret_values()
    try:
        rc, stdout, stderr, code = run_sandboxed(req, argv, review_environment(req, env))
    except SandboxUnavailable as exc:
        return exc.review_result()
    except OSError as exc:
        if exc.errno == errno.E2BIG:
            return ReviewResult(ok=False, code="REVIEW_PROMPT_TOO_LARGE")
        return ReviewResult(ok=False, code="PROCESS_ERROR")

    record_review_output(req, stdout, stderr)
    if code != "OK":
        if b"not logged in" in stderr.lower():
            return ReviewResult(ok=False, code="AUTH_BLOCKED")
        return ReviewResult(ok=False, code=code)
    sid = None
    try:
        envelope = strict_json(stdout)
        if envelope.get("status") != "SUCCESS":
            return ReviewResult(ok=False, code="INVALID_PROTOCOL", detail="envelope.status must be SUCCESS.")
        sid = envelope.get("conversation_id")
        if persistent and req.resume_session_id and sid != req.resume_session_id:
            return ReviewResult(ok=False, code="SESSION_MISMATCH")
        payload = envelope.get("structured_output")
        validate = validate_review_response if response else validate_review_verdict
        verdict = validate(payload, assessments_required=req.assessments_required)
        if has_secret(verdict, secrets):
            return ReviewResult(ok=False, code="SECRET_IN_REVIEW")
        return ReviewResult(ok=True, code="OK", verdict=verdict, session_id=sid)
    except Exception as exc:
        return ReviewResult(ok=False, code="INVALID_PROTOCOL", session_id=sid,
                            detail=safe_review_detail(exc, secrets))
