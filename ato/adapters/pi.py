"""Lightweight Pi CLI worker adapter (zero third-party dependencies)."""
from __future__ import annotations

import json
import os
from pathlib import Path

from ato import config
from ato.adapters.base import (
    WorkerRequest, WorkerResult, record_worker_output, redact_secrets, secret_values,
    validate_worker_result, without_origin,
)
from ato.adapters.sandbox import SandboxUnavailable, run_sandboxed
from ato.spec import WORKER_RESULT_SCHEMA


def _path_guard_mjs() -> Path:
    return Path(__file__).with_name("pi-path-guard.mjs")


def _decode_pi_cli(stdout: bytes) -> tuple[dict, dict]:
    records: list[dict] = []
    for line in stdout.splitlines():
        if line.strip():
            item = json.loads(line)
            if isinstance(item, dict):
                records.append(item)
    if not any(r.get("type") in ("agent_end", "agent_settled") for r in records):
        raise ValueError("Pi stream has no terminal lifecycle record")
    messages = [
        r["message"]
        for r in records
        if r.get("type") == "message_end"
        and isinstance(r.get("message"), dict)
        and r["message"].get("role") == "assistant"
    ]
    if not messages or messages[-1].get("stopReason") != "stop":
        raise ValueError("Pi final assistant response missing or truncated")
    msg = messages[-1]
    text = "".join(
        c.get("text", "")
        for c in msg.get("content", [])
        if isinstance(c, dict) and c.get("type") == "text"
    )
    session = next((r for r in records if r.get("type") == "session"), {})
    return json.loads(text), {"session_id": session.get("id"), "usage": msg.get("usage")}


def run_worker(req: WorkerRequest) -> WorkerResult:
    exe = config.resolve_executable("pi")
    if not exe:
        return WorkerResult(
            status="blocked",
            summary="pi CLI is not installed",
            blocker="EXECUTABLE_UNAVAILABLE",
        )
    guard = _path_guard_mjs()
    if not guard.is_file():
        return WorkerResult(status="blocked", summary="Installed Pi path guard is missing",
                            blocker="UNSUPPORTED_CAPABILITY")
    tools = "read,grep,find,ls" if req.sandbox == "read-only" else "read,grep,find,ls,edit,write"
    argv = [
        exe,
        "--mode",
        "json",
        "--print",
        "--tools",
        tools,
        "--no-extensions",
        "--no-skills",
        "--no-prompt-templates",
        "--no-themes",
        "--no-mcp",
        "--no-context-files",
        "--no-approve",
        "--offline",
        "--extension",
        str(guard),
        "--session",
        str(req.runtime_dir / "session.jsonl"),
    ]
    if req.model:
        argv.extend(["--model", req.model])
    env = without_origin(os.environ)
    env.update(
        TMPDIR=str(req.runtime_dir / "tmp"),
        JITI_CACHE=str(req.runtime_dir / "jiti"),
        PI_TELEMETRY="0",
        CTASK_AGENT_REPO=str(req.worktree),
        CTASK_AGENT_SANDBOX=req.sandbox,
    )
    prompt = (
        req.prompt
        + "\nFinal response must be one JSON object matching this schema:\n"
        + json.dumps(WORKER_RESULT_SCHEMA)
    )
    try:
        rc, stdout, stderr, code = run_sandboxed(req, argv, env, prompt=prompt)
    except SandboxUnavailable as exc:
        return exc.worker_result()
    except OSError:
        return WorkerResult(status="blocked", summary="Pi worker executable could not be launched",
                            blocker="EXECUTABLE_UNAVAILABLE")
    record_worker_output(req, stdout, stderr)
    if code in ("STOPPED", "TIMEOUT"):
        return WorkerResult(status="blocked", summary=f"pi worker {code.lower()}", blocker=code, raw_exit=rc)
    if b"no api key found" in stderr.lower():
        return WorkerResult(status="blocked", summary="Pi authentication required", blocker="AUTH_BLOCKED", raw_exit=rc)
    if rc != 0:
        return WorkerResult(
            status="failed",
            summary=f"pi exited {rc}",
            blocker=redact_secrets(stderr.decode("utf-8", "replace"), secret_values())[-500:],
            raw_exit=rc,
        )
    try:
        raw_val, meta = _decode_pi_cli(stdout)
        parsed = validate_worker_result(raw_val)
        return WorkerResult(
            status=parsed["status"],
            summary=parsed["summary"],
            blocker=parsed["blocker"],
            next_step=parsed["next_step"],
            raw_exit=rc,
            metadata=meta,
        )
    except Exception as exc:
        return WorkerResult(status="failed", summary=f"invalid pi result: {exc}", raw_exit=rc)
