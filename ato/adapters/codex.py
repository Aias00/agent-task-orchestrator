"""Codex CLI worker and read-only reviewer adapter (preserves P0-3 workspace-write defaults)."""
from __future__ import annotations

import json
import os
from pathlib import Path
import re
import tomllib

from ato import config
from ato.adapters.codex_network import worker_network
from ato.adapters.base import (
    authentication_failure, reviewer_authentication, worker_authentication, worker_interruption, worker_process_failure, checked_worker_result, checked_review_result,
    prepare_runtime, record_worker_output, SpawnTemporarilyUnavailable,
    ReviewRequest, ReviewResult, WorkerRequest, WorkerResult,
    record_review_output, review_environment, run_bounded_subprocess,
    safe_review_detail, secret_values, without_origin,
)
from ato.spec import WORKER_RESULT_SCHEMA, review_schema, strict_json


def worker_mcp_args() -> list[str]:
    disabled = config.load_settings().get("codex_worker_disabled_mcp_servers")
    if not isinstance(disabled, list) or not disabled:
        return []
    # Codex rejects enabled=false on a missing server because it lacks a transport.
    try:
        with (config.codex_home() / "config.toml").open("rb") as stream:
            servers = tomllib.load(stream).get("mcp_servers", {})
    except (OSError, ValueError):
        return []
    args = []
    for name in disabled:
        if isinstance(name, str) and re.fullmatch(r"[A-Za-z0-9_-]+", name) and name in servers:
            args.extend(["-c", f"mcp_servers.{name}.enabled=false"])
    return args


def worker_overrides(req: WorkerRequest) -> dict:
    options = {"approval_policy": "never"}
    perms = req.permissions or {}
    if req.sandbox == "workspace-write":
        for key in ("network_access", "writable_roots"):
            if key in perms:
                options[f"sandbox_workspace_write.{key}"] = perms[key]
    if req.model is None:
        for flag, setting in zip(req.controller_args, req.controller_args[1:]):
            key, _, encoded = setting.partition("=")
            if flag != "-c" or key not in {"model", "model_reasoning_effort"}:
                continue
            try:
                value = json.loads(encoded)
            except ValueError:
                continue
            if isinstance(value, str) and value and "\0" not in value:
                options[key] = value
    return options


def build_worker_argv(executable: str, req: WorkerRequest, schema_path: Path, output_path: Path, *, network_args=()) -> list[str]:
    """Use the frozen sandbox and inherit only model settings from the origin."""
    options = ["--sandbox", req.sandbox, *worker_mcp_args(), *network_args]
    for key, value in worker_overrides(req).items():
        options.extend(["-c", f"{key}={json.dumps(value)}"])
    if req.model:
        options.extend(["--model", req.model])
    return [executable, "exec", *options, "--json", "--output-schema", str(schema_path), "-o", str(output_path), "-"]


def _clean_env(runtime: Path, tmpdir: Path | None = None) -> dict[str, str]:
    env = without_origin(os.environ)
    env["TMPDIR"] = str(tmpdir if tmpdir is not None else runtime / "tmp")
    return env


def run_worker(req: WorkerRequest) -> WorkerResult:
    with worker_network(req) as (network_args, tmpdir):
        if req.transport == "app_server":
            from ato.adapters.codex_app_server import run_worker as run_native
            return run_native(req, network_args=network_args, tmpdir=tmpdir)
        return _run_batch(req, network_args, tmpdir)


def _run_batch(req: WorkerRequest, network_args: list[str], tmpdir: Path) -> WorkerResult:
    exe = config.resolve_executable("codex")
    if not exe:
        return WorkerResult(status="blocked", summary="codex CLI is not installed",
                            blocker="EXECUTABLE_UNAVAILABLE", next_step="Install codex CLI and resume.")
    prepare_runtime(req.runtime_dir)
    schema_path = req.runtime_dir / "worker-schema.json"
    output_path = req.runtime_dir / "worker-result.json"
    schema_path.write_text(json.dumps(WORKER_RESULT_SCHEMA), encoding="utf-8")

    argv = build_worker_argv(exe, req, schema_path, output_path, network_args=network_args)
    try:
        rc, stdout, stderr, code = run_bounded_subprocess(
            argv, cwd=req.worktree, env=_clean_env(req.runtime_dir, tmpdir),
            prompt=req.prompt, timeout=req.timeout_seconds, stop_check=req.stop_check, on_child=req.on_child,
            on_activity=req.on_activity,
        )
    except FileNotFoundError:
        return WorkerResult("blocked", "Codex worker executable could not be launched.",
                            blocker="EXECUTABLE_UNAVAILABLE")
    except SpawnTemporarilyUnavailable:
        from ato.runtime_failure import Failure
        return WorkerResult("failed", "Codex could not start because local process resources are temporarily unavailable.",
                            metadata={"failure": Failure("codex", "batch", "spawn", "EAGAIN", "provider_error",
                                                         "pre_execution", "none", "none", "ato")})
    record_worker_output(req, stdout, stderr)
    if req.usage_sample:
        _record_usage(req, stdout)
    if interrupted := worker_interruption("codex", code, rc):
        return interrupted
    if code == "PROCESS_ERROR" and authentication_failure(stderr):
        return worker_authentication("Codex", rc)
    if rc != 0 or code != "OK":
        return worker_process_failure("codex", rc, stderr)
    try:
        return checked_worker_result(strict_json(output_path.read_bytes()), rc)
    except Exception as exc:
        return WorkerResult(status="failed", summary=f"invalid worker JSON: {exc}", blocker="INVALID_PROTOCOL", raw_exit=rc)


def _record_usage(req, stdout):
    from ato.runtime_usage import sample
    from ato.spec import TaskError

    thread = None
    turns = 0
    for line in stdout.splitlines():
        try:
            event = strict_json(line)
        except TaskError:
            continue
        if event.get("type") == "thread.started":
            thread = event.get("thread_id")
        elif event.get("type") == "turn.completed" and turns == 0:
            turns += 1
            req.usage_sample(sample("codex_exec", event.get("usage"), event="turn.completed",
                                    scope="invocation", thread=thread))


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
    try:
        rc, stdout, stderr, code = run_bounded_subprocess(
            argv, cwd=req.worktree, env=review_environment(req, _clean_env(req.runtime_dir)),
            prompt=req.prompt, timeout=req.timeout_seconds, stop_check=req.stop_check, on_child=req.on_child,
            on_activity=req.on_activity,
        )
    except FileNotFoundError:
        return ReviewResult(False, "EXECUTABLE_UNAVAILABLE")
    except OSError:
        return ReviewResult(False, "PROCESS_ERROR")
    record_review_output(req, stdout, stderr)
    if code != "OK":
        if code == "PROCESS_ERROR" and authentication_failure(stderr):
            return reviewer_authentication()
        return ReviewResult(ok=False, code=code)
    sid = None
    try:
        events = [strict_json(line) for line in stdout.splitlines() if line.strip()]
        started = [e.get("thread_id") for e in events if e.get("type") == "thread.started"]
        sid = started[0] if len(started) == 1 and isinstance(started[0], str) else None
        if resumed and sid != req.resume_session_id:
            return ReviewResult(ok=False, code="SESSION_MISMATCH")
        payload = strict_json(output_path.read_bytes())
        return checked_review_result(payload, req, sid, secrets, response=response)
    except Exception as exc:
        return ReviewResult(ok=False, code="INVALID_PROTOCOL", session_id=sid,
                            detail=safe_review_detail(exc, secrets))
