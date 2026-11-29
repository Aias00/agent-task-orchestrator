"""Codex CLI worker and read-only reviewer adapter (preserves P0-3 workspace-write defaults)."""
from __future__ import annotations

import json
import os
from pathlib import Path

from ato import config
from ato.adapters.base import (
    prepare_runtime, record_worker_output,
    ReviewRequest, ReviewResult, WorkerRequest, WorkerResult,
    record_review_output, review_environment, has_secret, redact_secrets, run_bounded_subprocess,
    safe_review_detail, secret_values, validate_worker_result, without_origin,
)
from ato.spec import (WORKER_RESULT_SCHEMA, review_schema, strict_json,
                      validate_review_response, validate_review_verdict)


def build_worker_argv(executable: str, req: WorkerRequest, schema_path: Path, output_path: Path) -> list[str]:
    """Use the frozen sandbox and inherit only model settings from the origin."""
    options = ["--sandbox", req.sandbox, "-c", 'approval_policy="never"']
    perms = req.permissions or {}
    if req.sandbox == "workspace-write":
        for key in ("network_access", "writable_roots"):
            if key in perms:
                options.extend(["-c", f"sandbox_workspace_write.{key}={json.dumps(perms[key])}"])
    if req.model:
        options.extend(["--model", req.model])
    else:
        for flag, setting in zip(req.controller_args, req.controller_args[1:]):
            key, _, encoded = setting.partition("=")
            if flag != "-c" or key not in {"model", "model_reasoning_effort"}:
                continue
            try:
                value = json.loads(encoded)
            except ValueError:
                continue
            if isinstance(value, str) and value and "\0" not in value:
                options.extend(["-c", f"{key}={json.dumps(value)}"])

    return [
        executable, "exec", *options,
        "--json", "--output-schema", str(schema_path), "-o", str(output_path), "-",
    ]


def _clean_env(runtime: Path) -> dict[str, str]:
    env = without_origin(os.environ)
    env["TMPDIR"] = str(runtime / "tmp")
    return env


def run_worker(req: WorkerRequest) -> WorkerResult:
    exe = config.resolve_executable("codex")
    if not exe:
        return WorkerResult(status="blocked", summary="codex CLI is not installed",
                            blocker="EXECUTABLE_UNAVAILABLE", next_step="Install codex CLI and resume.")
    prepare_runtime(req.runtime_dir)
    schema_path = req.runtime_dir / "worker-schema.json"
    output_path = req.runtime_dir / "worker-result.json"
    schema_path.write_text(json.dumps(WORKER_RESULT_SCHEMA), encoding="utf-8")

    argv = build_worker_argv(exe, req, schema_path, output_path)
    rc, stdout, stderr, code = run_bounded_subprocess(
        argv, cwd=req.worktree, env=_clean_env(req.runtime_dir),
        prompt=req.prompt, timeout=req.timeout_seconds, stop_check=req.stop_check, on_child=req.on_child,
    )
    record_worker_output(req, stdout, stderr)
    if code in ("STOPPED", "TIMEOUT"):
        return WorkerResult(status="blocked", summary=f"codex worker {code.lower()}", blocker=code, raw_exit=rc)
    if b"not logged in" in stderr.lower():
        return WorkerResult(status="blocked", summary="Codex authentication required",
                            blocker="AUTH_BLOCKED", next_step="Run codex login and resume.", raw_exit=rc)
    if rc != 0 or not output_path.is_file():
        return WorkerResult(status="failed", summary=f"codex exited {rc}",
                            blocker=redact_secrets(stderr.decode("utf-8", "replace"), secret_values())[-500:],
                            raw_exit=rc)
    try:
        parsed = validate_worker_result(strict_json(output_path.read_bytes()))
        return WorkerResult(
            status=parsed["status"], summary=parsed["summary"],
            blocker=parsed["blocker"], next_step=parsed["next_step"], raw_exit=rc,
        )
    except Exception as exc:
        return WorkerResult(status="failed", summary=f"invalid worker JSON: {exc}", raw_exit=rc)


def run_review(req: ReviewRequest) -> ReviewResult:
    exe = config.resolve_executable("codex")
    if not exe:
        return ReviewResult(ok=False, code="EXECUTABLE_UNAVAILABLE")
    prepare_runtime(req.runtime_dir)
    schema_path = req.runtime_dir / "review-schema.json"
    output_path = req.runtime_dir / "review-output.json"
    response = req.review_phase == "response"
    schema_path.write_text(json.dumps(review_schema(response=response, assessments_required=req.assessments_required)), encoding="utf-8")

    resumed = req.session_mode != "fresh_only" and bool(req.resume_session_id)
    argv = [exe, "exec"]
    if resumed and req.resume_session_id:
        argv.extend(["resume", req.resume_session_id])
        argv.extend(["-c", 'sandbox_mode="read-only"'])
    else:
        argv.extend(["--sandbox", "read-only"])
    argv.extend(["-c", 'approval_policy="never"', "--json",
                 "--output-schema", str(schema_path), "-o", str(output_path)])
    if req.model:
        argv.extend(["--model", req.model])
    if req.effort:
        argv.extend(["-c", f"model_reasoning_effort={json.dumps(req.effort)}"])
    argv.append("-")

    secrets = secret_values()
    rc, stdout, stderr, code = run_bounded_subprocess(
        argv, cwd=req.worktree, env=review_environment(req, _clean_env(req.runtime_dir)),
        prompt=req.prompt, timeout=req.timeout_seconds, stop_check=req.stop_check, on_child=req.on_child,
    )
    record_review_output(req, stdout, stderr)
    if code != "OK":
        if b"not logged in" in stderr.lower():
            return ReviewResult(ok=False, code="AUTH_BLOCKED")
        return ReviewResult(ok=False, code=code)
    sid = None
    try:
        events = [strict_json(line) for line in stdout.splitlines() if line.strip()]
        started = [e.get("thread_id") for e in events if e.get("type") == "thread.started"]
        sid = started[0] if len(started) == 1 and isinstance(started[0], str) else None
        if resumed and sid != req.resume_session_id:
            return ReviewResult(ok=False, code="SESSION_MISMATCH")
        payload = strict_json(output_path.read_bytes())
        validate = validate_review_response if response else validate_review_verdict
        verdict = validate(payload, assessments_required=req.assessments_required)
        if has_secret(verdict, secrets):
            return ReviewResult(ok=False, code="SECRET_IN_REVIEW")
        return ReviewResult(ok=True, code="OK", verdict=verdict, session_id=sid)
    except Exception as exc:
        return ReviewResult(ok=False, code="INVALID_PROTOCOL", session_id=sid,
                            detail=safe_review_detail(exc, secrets))
