"""Cursor CLI worker with strict results and an outer write sandbox."""
from __future__ import annotations

import json
import os
import re

from ato import config
from ato.adapters.base import (
    authentication_failure, worker_authentication,
    worker_interruption,
    WorkerRequest, WorkerResult, has_secret, redact_secrets, secret_values, validate_worker_result, without_origin,
)
from ato.adapters.sandbox import SandboxUnavailable, run_sandboxed
from ato.spec import MODEL_RE, WORKER_RESULT_SCHEMA, strict_json


def _result_object(value: object) -> dict:
    if isinstance(value, str):
        text = value.strip()
        fence = re.fullmatch(r"```json\s*\n(.*?)\n```", text, re.DOTALL)
        value = strict_json(fence.group(1) if fence else text)
    return validate_worker_result(value)


def _decode_stream(stdout: bytes) -> tuple[object, bool, str]:
    """Use the last result or assistant message, never tool output or an earlier answer."""
    text = stdout.decode("utf-8").strip()
    if text.startswith("```json"):
        return _result_object(text), False, ""
    try:
        whole = strict_json(text)
    except ValueError:
        whole = None
    if whole is not None and "type" not in whole:
        return whole, False, ""

    assistant = None
    terminal = None
    errors = []
    for line in text.splitlines():
        if not line.strip():
            continue
        row = strict_json(line)
        kind = row.get("type")
        if kind == "assistant":
            message = row.get("message")
            content = message.get("content") if isinstance(message, dict) else None
            if isinstance(content, list):
                assistant = "".join(
                    part["text"] for part in content
                    if isinstance(part, dict) and part.get("type") == "text" and isinstance(part.get("text"), str)
                )
            else:
                assistant = content
        elif kind == "result":
            terminal = row
        if kind == "error" or row.get("is_error") or (
            kind == "result" and str(row.get("subtype", "")).startswith("error")
        ):
            errors.append(json.dumps(row))
    if terminal is not None and "result" in terminal:
        final_result = terminal["result"]
        if (isinstance(final_result, str) and isinstance(assistant, str) and assistant.strip()
                and final_result.strip().endswith(assistant.strip())):
            try:
                _result_object(final_result)
            except (ValueError, TypeError, RecursionError):
                return assistant, bool(errors), "\n".join(errors)
        return final_result, bool(errors), "\n".join(errors)
    return None, bool(errors), "\n".join(errors)


def _redact(data: bytes, secrets: tuple[str, ...]) -> bytes:
    return redact_secrets(data.decode("utf-8", "surrogateescape"), secrets,
                          replacement="[REDACTED]").encode("utf-8", "surrogateescape")


def run_worker(req: WorkerRequest) -> WorkerResult:
    exe = config.resolve_executable("cursor")
    if not exe:
        return WorkerResult(status="blocked", summary="Cursor CLI is not installed",
                            blocker="EXECUTABLE_UNAVAILABLE", next_step="Install cursor-agent and resume.")
    if req.model is not None and not MODEL_RE.fullmatch(req.model):
        from ato.runtime_failure import Failure
        return WorkerResult(status="failed", summary="Invalid Cursor model", blocker="INVALID_SPEC", metadata={
            "failure": Failure("cursor", "batch", "adapter", "INVALID_SPEC",
                               "model_unavailable", "pre_execution", "none", "none", "ato"),
        })

    secrets = secret_values()
    argv = [exe,
            "-p", "--output-format", "stream-json", "--workspace", str(req.worktree),
            "--sandbox", "disabled"]
    if req.sandbox == "read-only":
        argv.extend(["--mode", "plan"])
    else:
        argv.extend(["--trust", "--force"])
    if req.model:
        argv.extend(["--model", req.model])
    if has_secret(argv, secrets):
        return WorkerResult(status="blocked", summary="Cursor arguments contain a secret",
                            blocker="SECRET_IN_ARGUMENTS")

    env = without_origin(os.environ)
    env["TMPDIR"] = str(req.runtime_dir / "tmp")
    prompt = req.prompt + (
        "\nFinal response must be exactly one JSON object (or one ```json code block) "
        "matching this schema. Do not include surrounding prose:\n" + json.dumps(WORKER_RESULT_SCHEMA)
    )
    try:
        rc, stdout, stderr, code = run_sandboxed(req, argv, env, prompt=prompt)
    except SandboxUnavailable as exc:
        return exc.worker_result()
    except FileNotFoundError:
        return WorkerResult(status="blocked", summary="Cursor worker executable could not be launched",
                            blocker="EXECUTABLE_UNAVAILABLE")

    safe_stdout, safe_stderr = _redact(stdout, secrets), _redact(stderr, secrets)
    output = None
    stream_error = False
    invalid = False
    parsed = None
    try:
        output, stream_error, _ = _decode_stream(stdout)
        parsed = _result_object(output)
    except (ValueError, TypeError, RecursionError):
        invalid = True
    leaked = (safe_stdout != stdout or safe_stderr != stderr
              or has_secret(output, secrets) or has_secret(parsed, secrets))
    # Suppress both streams on leakage, including unusually escaped JSON secrets.
    (req.runtime_dir / "stdout.jsonl").write_bytes(b"[REDACTED]\n" if leaked else safe_stdout)
    (req.runtime_dir / "stderr.log").write_bytes(b"[REDACTED]\n" if leaked else safe_stderr)
    if interrupted := worker_interruption("Cursor", code, rc):
        return interrupted
    if leaked:
        return WorkerResult(status="failed", summary="Cursor output contained a secret",
                            blocker="SECRET_IN_WORKER_OUTPUT", raw_exit=rc)

    diagnostic_line = stderr.decode("utf-8", "replace").strip().lower()
    if code == "PROCESS_ERROR" and authentication_failure(stderr):
        return worker_authentication("Cursor", rc)
    limit = {"quota exhausted": ("QUOTA_EXHAUSTED", "quota"),
             "rate limit exceeded": ("RATE_LIMIT_EXCEEDED", "rate_limit"),
             "too many requests": ("RATE_LIMIT_EXCEEDED", "rate_limit")}.get(diagnostic_line.rstrip("."))
    if code == "PROCESS_ERROR" and limit:
        from ato.runtime_failure import Failure
        return WorkerResult(status="blocked", summary="Cursor returned a provider limit diagnostic.",
                            blocker="PROVIDER_UNAVAILABLE", raw_exit=rc, metadata={
                                "failure": Failure("cursor", "batch", "stderr", *limit, "submitted", origin="external"),
                            })
    if code == "PROCESS_ERROR" and diagnostic_line.startswith(("sandbox_init:", "sandbox-exec:")):
        return WorkerResult(status="blocked", summary="Cursor outer sandbox could not be initialized",
                            blocker="UNSUPPORTED_CAPABILITY", raw_exit=rc)
    if rc != 0 or stream_error or code != "OK":
        return WorkerResult(status="failed", summary=f"Cursor worker process failed (exit {rc})",
                            blocker="PROCESS_ERROR", raw_exit=rc)
    if invalid:
        return WorkerResult(status="failed", summary="Cursor did not return valid worker JSON",
                            blocker="INVALID_PROTOCOL", raw_exit=rc)
    return WorkerResult(**parsed, raw_exit=rc, metadata={"reported_result": True})
