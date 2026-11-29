"""Lightweight Pi CLI worker adapter (zero third-party dependencies)."""
from __future__ import annotations

import json
import os
from pathlib import Path

from ato import config
from ato.adapters.base import (
    authentication_failure, worker_authentication, worker_interruption, worker_process_failure, checked_worker_result,
    WorkerRequest, WorkerResult, record_worker_output, without_origin,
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
    return json.loads(text), {"session_id": session.get("id"), "usage": msg.get("usage"),
                              "assistant_usage": [(m.get("id"), m.get("timestamp"), m.get("usage")) for m in messages]}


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
    except FileNotFoundError:
        return WorkerResult(status="blocked", summary="Pi worker executable could not be launched",
                            blocker="EXECUTABLE_UNAVAILABLE")
    record_worker_output(req, stdout, stderr)
    if interrupted := worker_interruption("pi", code, rc):
        return interrupted
    if code == "PROCESS_ERROR" and authentication_failure(stderr):
        return worker_authentication("Pi", rc)
    if rc != 0:
        return worker_process_failure("pi", rc, stderr)
    try:
        raw_val, meta = _decode_pi_cli(stdout)
        if req.usage_sample:
            from ato.runtime_usage import sample
            from ato.spec import canonical_json, sha256_bytes
            for index, (message_id, timestamp, usage) in enumerate(meta.pop("assistant_usage")):
                key = [message_id, timestamp] if isinstance(message_id, str) or type(timestamp) is int else [index]
                event = sha256_bytes(canonical_json(key))
                req.usage_sample(sample("pi", usage, event=event, scope="invocation",
                                        thread=meta["session_id"], mode="delta"))
        else:
            meta.pop("assistant_usage", None)
        return checked_worker_result(raw_val, rc, metadata=meta)
    except Exception as exc:
        return WorkerResult(status="failed", summary=f"invalid pi result: {exc}", blocker="INVALID_PROTOCOL", raw_exit=rc)
