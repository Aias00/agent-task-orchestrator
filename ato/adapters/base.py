"""Shared adapter contracts, macOS sandbox profiles, result validation, and doctor."""
from __future__ import annotations

from contextlib import nullcontext
from dataclasses import dataclass, field
import errno
import json
import os
from pathlib import Path
import re
import selectors
import subprocess
import sys
import tempfile
import time

from ato import config, process
from ato.process import terminate_popen
from ato.spec import TaskError, WORKER_RESULT_SCHEMA, validate_review_response, validate_review_verdict
from ato.store import Store

SENSITIVE_PATHS = (".git", ".codex", ".cursor", ".ato", ".pi", ".aws", ".ssh",
                   ".claude", ".gemini", ".mcp.json", ".env", ".env.*", ".envrc")
SANDBOX_EXEC = Path("/usr/bin/sandbox-exec")
MAX_OUTPUT_BYTES = 8 * 1024 * 1024
MAX_ARG_BYTES = 128 * 1024 - 1  # Linux MAX_ARG_STRLEN includes the terminating NUL.
ORIGIN_ENV = frozenset({
    "CODEX_THREAD_ID", "ANTIGRAVITY_CONVERSATION_ID", "ATO_SUBMISSION_KIND",
    "ATO_ACTOR_FILE", "CLAUDE_CODE_SESSION_ID",
})


@dataclass(frozen=True)
class WorkerRequest:
    task_id: str
    kind: str
    worktree: Path
    runtime_dir: Path
    prompt: str
    sandbox: str = "workspace-write"
    model: str | None = None
    permissions: dict | None = None
    controller_args: tuple[str, ...] = ()
    timeout_seconds: int | None = None
    stop_check: object = None
    on_child: object = None
    on_activity: object = None
    transport: str = "batch"
    live_input: object = None
    runtime_event: object = None
    usage_sample: object = None


@dataclass(frozen=True)
class WorkerResult:
    status: str  # completed | blocked | needs_input | failed
    summary: str
    blocker: str = ""
    next_step: str = ""
    raw_exit: int = 0
    metadata: dict = field(default_factory=dict)


@dataclass(frozen=True)
class ReviewRequest:
    task_id: str
    kind: str
    worktree: Path
    runtime_dir: Path
    prompt: str
    model: str | None = None
    effort: str | None = None
    session_mode: str = "fresh_only"
    resume_session_id: str | None = None
    timeout_seconds: int | None = None
    stop_check: object = None
    on_child: object = None
    on_activity: object = None
    store: Store | None = None
    run_id: str | None = None
    round_num: int = 1
    member_id: str = ""
    review_phase: str = "initial"
    assessments_required: bool = False


@dataclass(frozen=True)
class ReviewResult:
    ok: bool
    code: str
    verdict: dict | None = None
    session_id: str | None = None
    metadata: dict = field(default_factory=dict)
    detail: str = ""


def worker_interruption(provider, code, raw_exit) -> WorkerResult | None:
    if code in ("STOPPED", "TIMEOUT"):
        return WorkerResult(status="blocked", summary=f"{provider} worker {code.lower()}", blocker=code, raw_exit=raw_exit)
    return None


AUTH_DIAGNOSTIC = re.compile(
    r"(?:error:\s*)?(?:not logged in|not authenticated|authentication required|auth required|"
    r"login required|invalid api key|no api key(?: found)?)(?:[.!]|; no api key found)?",
    re.IGNORECASE,
)


def authentication_failure(output):
    """Recognize standalone provider diagnostics without searching model prose or JSON."""
    if isinstance(output, bytes):
        output = output.decode("utf-8", "replace")
    return isinstance(output, str) and bool(AUTH_DIAGNOSTIC.fullmatch(output.strip()))


def worker_authentication(provider, raw_exit, witness="stderr"):
    return WorkerResult("blocked", f"{provider} authentication required", blocker="AUTH_BLOCKED",
                        raw_exit=raw_exit, metadata={"auth_witness": witness})


def reviewer_authentication(witness="stderr"):
    return ReviewResult(False, "AUTH_BLOCKED", metadata={"auth_witness": witness})


def worker_process_failure(provider, raw_exit, stderr) -> WorkerResult:
    detail = redact_secrets(stderr.decode("utf-8", "replace"), secret_values())[-500:]
    return WorkerResult(status="failed", summary=f"{provider} exited {raw_exit}", blocker=detail, raw_exit=raw_exit,
                        metadata={"failure_code": "PROCESS_ERROR"})


def checked_worker_result(payload, raw_exit, *, metadata=None) -> WorkerResult:
    return WorkerResult(**validate_worker_result(payload), raw_exit=raw_exit,
                        metadata={**(metadata or {}), "reported_result": True})


def checked_review_result(payload, req, session_id, secrets, *, response=False) -> ReviewResult:
    validate = validate_review_response if response else validate_review_verdict
    verdict = validate(payload, assessments_required=req.assessments_required)
    if has_secret(verdict, secrets):
        return ReviewResult(ok=False, code="SECRET_IN_REVIEW")
    return ReviewResult(ok=True, code="OK", verdict=verdict, session_id=session_id)


def prepare_runtime(runtime: Path) -> None:
    runtime.mkdir(parents=True, exist_ok=True, mode=0o700)
    (runtime / "tmp").mkdir(exist_ok=True)


def record_worker_output(req: WorkerRequest, stdout: bytes, stderr: bytes) -> None:
    secrets = secret_values()
    for name, data in (("stdout.jsonl", stdout), ("stderr.log", stderr)):
        safe = redact_secrets(data.decode("utf-8", "surrogateescape"), secrets)
        (req.runtime_dir / name).write_bytes(safe.encode("utf-8", "surrogateescape"))


def record_review_output(req: ReviewRequest, stdout: bytes, stderr: bytes) -> None:
    """Member-private diagnostic files; never part of public history/trace."""
    if not req.member_id:
        return
    for name, data in (("stdout.log", stdout), ("stderr.log", stderr)):
        text = redact_secrets(data.decode("utf-8", "replace"), secret_values())
        path = req.runtime_dir / name
        path.write_text(text, encoding="utf-8")
        path.chmod(0o600)


def review_environment(req: ReviewRequest, env: dict[str, str]) -> dict[str, str]:
    return without_origin(env)


def without_origin(env: dict[str, str]) -> dict[str, str]:
    return config.without_dsh_credentials({k: v for k, v in env.items() if k not in ORIGIN_ENV})


def safe_review_detail(exc: Exception, secrets: tuple[str, ...]) -> str:
    if isinstance(exc, TaskError) and exc.code != "INVALID_EVIDENCE":
        return "receipt: must be valid UTF-8 JSON with one object, no duplicate keys or nonfinite numbers."
    detail = str(exc) or "Receipt must be a strict JSON object matching REVIEW_VERDICT_SCHEMA."
    return redact_secrets(detail, secrets)[:8192]


def validate_worker_result(value: object) -> dict:
    if not isinstance(value, dict):
        raise ValueError("worker result must be a JSON object")
    required = set(WORKER_RESULT_SCHEMA["required"])
    if set(value) != required:
        raise ValueError(f"worker result fields mismatch: {sorted(value)}")
    if value["status"] not in ("completed", "blocked", "needs_input"):
        raise ValueError("invalid worker status")
    for key in required:
        if not isinstance(value[key], str):
            raise ValueError(f"worker result field {key} must be string")
        if len(value[key]) > WORKER_RESULT_SCHEMA["properties"][key].get("maxLength", float("inf")):
            raise ValueError(f"worker result field {key} is too long")
    if not value["summary"].strip():
        raise ValueError("worker summary must be non-empty")
    return value


def secret_values(env: dict[str, str] | None = None) -> tuple[str, ...]:
    source = os.environ if env is None else env
    return tuple(
        str(val) for k, val in source.items()
        if val and len(str(val)) >= 8 and re.search(r"(secret|token|password|credential|api.?key|actor)", k, re.I)
    )


def _secret_forms(secrets: tuple[str, ...]) -> set[str]:
    return {form for secret in secrets if secret for form in (
        secret, json.dumps(secret)[1:-1], json.dumps(secret, ensure_ascii=False)[1:-1],
    )}


def redact_secrets(text: str, secrets: tuple[str, ...], *, replacement: str = "[redacted]") -> str:
    from ato.adapters.acpx import CREDENTIAL_PATTERN

    for form in sorted(_secret_forms(secrets), key=len, reverse=True):
        text = text.replace(form, replacement)
    return CREDENTIAL_PATTERN.sub(replacement, text)


def has_secret(value: object, secrets: tuple[str, ...]) -> bool:
    from ato.adapters.acpx import CREDENTIAL_PATTERN

    forms = _secret_forms(secrets)

    def contains(item: object) -> bool:
        if isinstance(item, dict):
            return any(contains(k) or contains(v) for k, v in item.items())
        if isinstance(item, (list, tuple)):
            return any(contains(entry) for entry in item)
        text = str(item)
        return bool(CREDENTIAL_PATTERN.search(text) or any(form in text for form in forms))

    return contains(value)


def sensitive_path_component(name: str) -> bool:
    name = name.lower()
    return name in SENSITIVE_PATHS or name.startswith(".env.")


def _sbpl_ere_literal(value: str) -> str:
    # SBPL regex filters use POSIX ERE. Escape only its metacharacters.
    return "".join(
        f"[{c.lower()}{c.upper()}]" if c.isascii() and c.isalpha()
        else "\\" + c if c in r".^$*+?{}[]\|()" else c
        for c in value
    )


def worker_sandbox_profile(repo: Path, runtime: Path, mode: str, *, writable_native: tuple[Path, ...] = ()) -> str:
    if mode == "read-only":
        return readonly_sandbox_profile(runtime, repo, writable_native=writable_native)
    q = lambda p: json.dumps(str(Path(p).resolve()), ensure_ascii=False)
    rules = [
        "(version 1)",
        "(allow default)",
        "(deny file-write*)",
        f'(allow file-write* (literal "/dev/null") (subpath {q(runtime)}))',
    ]
    for path in writable_native:
        rules.append(f"(allow file-write* (subpath {q(path)}))")
    if mode == "workspace-write":
        exclusions = " ".join(f"(require-not (subpath {q(repo / name)}))" for name in SENSITIVE_PATHS)
        names = [_sbpl_ere_literal(name.removesuffix("*")) + ("[^/]*" if name.endswith("*") else "")
                 for name in SENSITIVE_PATHS]
        pattern = "^" + _sbpl_ere_literal(str(repo.resolve())) + "/([^/]+/)*(" + "|".join(names) + ")(/|$)"
        rules.append(
            f"(allow file-write* (require-all (subpath {q(repo)}) {exclusions} "
            f"(require-not (regex {json.dumps(pattern, ensure_ascii=False)}))))"
        )
    return "\n".join(rules) + "\n"


def readonly_sandbox_profile(runtime: Path, workspace: Path, *, writable_native: tuple[Path, ...] = ()) -> str:
    q = lambda p: json.dumps(str(Path(p).resolve()), ensure_ascii=False)
    rules = [
        "(version 1)",
        "(allow default)",
        "(deny file-write*)",
        '(allow file-write* (literal "/dev/null"))',
        f"(allow file-write* (subpath {q(runtime)}))",
    ]
    for path in writable_native:
        rules.append(f"(allow file-write* (subpath {q(path)}))")
    rules.append(f"(deny file-write* (subpath {q(workspace)}))")
    return "\n".join(rules) + "\n"


class SpawnTemporarilyUnavailable(OSError):
    """The OS rejected Popen before any worker process was created."""


def _spawn(argv, **kwargs):
    try:
        return subprocess.Popen(argv, **kwargs)
    except OSError as exc:
        if exc.errno == errno.EAGAIN:
            raise SpawnTemporarilyUnavailable(exc.errno, "process resources temporarily unavailable") from None
        raise


def run_bounded_subprocess(argv: list[str], *, cwd: Path, env: dict[str, str],
                           prompt: str | None = None, timeout: float | None = None,
                           stop_check=None, on_child: object = None, on_activity=None,
                           pipe_io: bool = False, stdout_lines: BoundedLines | None = None,
                           stderr_limit: int = MAX_OUTPUT_BYTES) -> tuple[int, bytes, bytes, str]:
    """Poll an isolated child; sweep its group before reaping on every exit path."""
    # Keep seekable stdin for CLI callers that use a file. Always drain and cap output.
    piped_input = pipe_io or stdout_lines is not None
    with (tempfile.TemporaryFile() if prompt is not None and not piped_input else nullcontext()) as input_file:
        if input_file is not None:
            input_file.write(prompt.encode("utf-8"))
            input_file.seek(0)
        return _run_piped_subprocess(
            argv, cwd=cwd, env=env, prompt=prompt if piped_input else None, input_file=input_file,
            timeout=timeout, stop_check=stop_check, on_child=on_child, on_activity=on_activity,
            stdout_lines=stdout_lines, stderr_limit=stderr_limit,
        )


class BoundedLines:
    """Consume LF-delimited byte records, reporting oversized or partial records as None."""

    def __init__(self, consume, limit: int):
        self.consume = consume
        self.limit = limit
        self.pending = bytearray()
        self.discard = False

    def feed(self, data: bytes) -> None:
        parts = data.split(b"\n")
        for index, part in enumerate(parts):
            if not self.discard:
                if len(self.pending) + len(part) > self.limit:
                    self.pending.clear()
                    self.discard = True
                    self.consume(None)
                else:
                    self.pending.extend(part)
            if index < len(parts) - 1:
                if not self.discard:
                    self.consume(bytes(self.pending))
                self.pending.clear()
                self.discard = False

    def finish(self, *, eof: bool) -> None:
        if (not eof or self.pending) and not self.discard:
            self.consume(None)


def _run_piped_subprocess(argv, *, cwd, env, prompt, input_file, timeout, stop_check, on_child,
                          on_activity, stdout_lines, stderr_limit):
    """Drain anonymous stdio while bounding captures and optionally consuming stdout records."""
    stdin = input_file if input_file is not None else subprocess.PIPE if prompt is not None else subprocess.DEVNULL
    pending = memoryview(prompt.encode("utf-8") if prompt is not None else b"")
    stdout_eof = False
    code = "OK"
    with selectors.DefaultSelector() as selector:
        proc = _spawn(argv, cwd=cwd, env=env, stdin=stdin, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                      start_new_session=True)
        buffers = {proc.stdout: bytearray(), proc.stderr: bytearray()}
        limits = {proc.stdout: MAX_OUTPUT_BYTES, proc.stderr: stderr_limit}

        def pump(events):
            nonlocal pending, stdout_eof
            for ready, event in events:
                stream = ready.fileobj
                try:
                    if event == selectors.EVENT_WRITE:
                        pending = pending[os.write(stream.fileno(), pending[:65536]):]
                        if pending:
                            continue
                    else:
                        data = os.read(stream.fileno(), 65536)
                        if data:
                            if on_activity is not None:
                                on_activity()
                            if stream is proc.stdout and stdout_lines is not None:
                                stdout_lines.feed(data)
                            else:
                                buf = buffers[stream]
                                buf.extend(data[:limits[stream] - len(buf)])
                            continue
                        if stream is proc.stdout:
                            stdout_eof = True
                except BlockingIOError:
                    continue
                except BrokenPipeError:
                    pass
                selector.unregister(stream)
                stream.close()

        try:
            for stream in buffers:
                os.set_blocking(stream.fileno(), False)
                selector.register(stream, selectors.EVENT_READ)
            if proc.stdin is not None:
                os.set_blocking(proc.stdin.fileno(), False)
                selector.register(proc.stdin, selectors.EVENT_WRITE)
            if on_child is not None:
                on_child(proc.pid, process.identity(proc.pid))
            deadline = time.monotonic() + timeout if timeout is not None else None
            while True:
                if stop_check is not None and stop_check():
                    code = "STOPPED"
                    break
                if process.probe_exited(proc):
                    break
                if deadline is not None and time.monotonic() >= deadline:
                    code = "TIMEOUT"
                    break
                if selector.get_map():
                    pump(selector.select(0.05))
                else:
                    time.sleep(0.05)
        finally:
            try:
                try:
                    terminate_popen(proc)
                except (OSError, subprocess.SubprocessError):
                    raise TaskError("CLEANUP_BLOCKED") from None
                if proc.stdin is not None and not proc.stdin.closed:
                    selector.unregister(proc.stdin)
                    proc.stdin.close()
                # Read until EOF or the output cap, with a deadline for escaped writers.
                drain_deadline = time.monotonic() + 0.25
                while selector.get_map() and (remaining := drain_deadline - time.monotonic()) > 0:
                    for stream, output in buffers.items():
                        if stdout_lines is None and not stream.closed and len(output) >= limits[stream]:
                            selector.unregister(stream)
                            stream.close()
                    if selector.get_map():
                        pump(selector.select(remaining))
            finally:
                for stream in (*buffers, proc.stdin):
                    if stream is not None:
                        stream.close()
            if on_child is not None:
                on_child(None, None)
    if stdout_lines is not None:
        stdout_lines.finish(eof=stdout_eof)
    stdout, stderr = map(bytes, buffers.values())
    rc = proc.returncode
    if code != "OK":
        return -1, stdout, stderr, code
    return rc, stdout, stderr, "OK" if rc == 0 else "PROCESS_ERROR"


def get_worker_runner(kind: str):
    if kind == "codex":
        from ato.adapters.codex import run_worker
        return run_worker
    if kind == "claude":
        from ato.adapters.claude import run_worker
        return run_worker
    if kind == "cursor":
        from ato.adapters.cursor import run_worker
        return run_worker
    if kind == "pi":
        from ato.adapters.pi import run_worker
        return run_worker
    if kind == "dsh":
        from ato.adapters.dsh import run_worker
        return run_worker
    raise TaskError("UNSUPPORTED_CAPABILITY", detail=f"Unknown worker kind: {kind}")


def get_reviewer_runner(kind: str):
    if kind == "codex":
        from ato.adapters.codex import run_review
        return run_review
    if kind == "codex_acpx":
        from ato.adapters.acpx import run_review
        return run_review
    if kind == "claude":
        from ato.adapters.claude import run_review
        return run_review
    if kind == "agy":
        from ato.adapters.agy import run_review
        return run_review
    raise TaskError("UNSUPPORTED_CAPABILITY", detail=f"Unknown reviewer kind: {kind}")


def doctor_all(*, probe_versions: bool = False, probe_dsh_local: bool = False,
               probe_dsh_provider: str | None = None, dsh_env: dict | None = None, probe_sandbox: bool = True) -> dict:
    """Report CLI discovery separately from enforcement. Version calls are opt-in."""
    from ato.adapters.acpx import host_configuration
    from ato.adapters.pi import _path_guard_mjs
    from ato.adapters.sandbox import MODES, OUTER_ROLES, SandboxStatus, sandbox_status
    from ato.adapters.dsh import doctor as dsh_doctor
    from ato.task_material import CAPABILITY

    reports = {}
    executables = {kind: config.resolve_executable(kind)
                   for kind in ("codex", "claude", "cursor", "agy", "pi")}
    versions = {}
    acpx = host_configuration()
    acpx_available = acpx is not None
    if probe_versions:
        version_env = config.without_dsh_credentials(dict(os.environ))
        for kind, exe in executables.items():
            if exe:
                try:
                    res = subprocess.run([exe, "--version"], env=version_env, capture_output=True, text=True, timeout=10)
                    if res.returncode == 0:
                        versions[kind] = (res.stdout.strip().splitlines() or [""])[0][:120]
                except (OSError, subprocess.SubprocessError):
                    pass
        if acpx:
            acpx_available = False
            try:
                res = subprocess.run([acpx["node"], "--version"], env=version_env,
                                     capture_output=True, text=True, timeout=10)
                if res.returncode == 0:
                    version = (res.stdout.strip().splitlines() or [""])[0][:120]
                    match = re.fullmatch(r"v?(\d+)\.\d+\.\d+(?:[-+].*)?", version)
                    versions["codex_acpx"] = version
                    acpx_available = bool(match and int(match[1]) >= 16)
            except (OSError, subprocess.SubprocessError):
                pass

    def inspect(role, kind):
        exe = (acpx or {}).get("launcher") if kind == "codex_acpx" else executables.get(kind)
        available = acpx_available if kind == "codex_acpx" else bool(exe)
        outer = kind in OUTER_ROLES[role]
        modes = {}
        for mode in MODES[role]:
            status = (sandbox_status(role, kind, mode, reports=reports, probe=probe_sandbox) if outer
                      else SandboxStatus(kind))
            denied = (sandbox_status(role, kind, mode, network=False, reports=reports, probe=probe_sandbox)
                      if outer and role == "worker" else status)
            reason = "CLI or configured launcher is unavailable." if not available else ""
            if kind == "pi" and not _path_guard_mjs().is_file():
                reason = "Installed Pi path guard is missing."
            item = status.report()
            item["sandbox_available"] = status.available
            item["available"] = available and status.available and not reason
            if reason and status.available:
                item["reason"] = reason
            if role == "worker":
                item["network_disabled"] = {
                    "available": available and denied.available and not reason,
                    "reason": denied.reason or reason or None,
                }
            modes[mode] = item
        return {"kind": kind, "available": available, "executable": exe,
                "version": versions.get(kind), "modes": modes}

    return {
        "worker": {**{k: {**inspect("worker", k), "task_input": CAPABILITY} for k in ("claude", "cursor", "pi")},
                   "codex": {**inspect("worker", "codex"), "task_input": CAPABILITY,
                             "app_server": {"declared": True, "installed_cli": bool(executables["codex"]),
                                            "protocol_verified": None, "authentication_verified": None,
                                            "provider_verified": None}},
                   "dsh": dsh_doctor(probe=probe_versions or probe_dsh_local or bool(probe_dsh_provider),
                                     sandbox_reports=reports, provider_mode=probe_dsh_provider, env=dsh_env,
                                     probe_sandbox=probe_sandbox) | {"task_input": CAPABILITY}},
        "reviewer_kinds": ["codex", "claude", "agy", "codex_acpx"],
        "reviewers": {k: inspect("reviewer", k) for k in ("codex", "claude", "agy", "codex_acpx")},
        "sandbox_available": sys.platform == "darwin" and SANDBOX_EXEC.is_file(),
    }
