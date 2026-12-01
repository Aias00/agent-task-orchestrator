"""DeepSeek Harness 0.2.2-rc.2 worker and local admission."""
from __future__ import annotations

from dataclasses import dataclass, replace
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
from urllib.parse import urlsplit
from uuid import uuid4

from ato import config
from ato.adapters.base import (BoundedLines, WorkerRequest, WorkerResult, has_secret, run_bounded_subprocess,
                               secret_values, validate_worker_result)
from ato.adapters.sandbox import MODES, SandboxUnavailable, run_sandboxed, sandbox_status
from ato.spec import (ID_TOKEN, MODEL_RE, TaskError, WORKER_RESULT_SCHEMA, canonical_json, require,
                      sha256_bytes, strict_json)

DSH_VERSION = "0.2.2-rc.2"
PROVIDER = "deepseek-official"
BASE_URL = "https://api.deepseek.com/anthropic"
BUILTIN_MODELS = {"deepseek-flash", "deepseek-v4-pro"}
REMOTE_ONLY = "DSH requires network access to a remote provider."
MAX_LINE_BYTES = 256 * 1024
MAX_EVENT_BYTES = 32 * 1024
TERMINAL_KINDS = ("completed", "aborted", "blocked", "error", "max-tokens", "interrupted", "forked")
SAFE_ENV = {"PATH": "/usr/local/bin:/usr/bin:/bin", "LANG": "C.UTF-8"}

# Rows from dsh-base and dsh-headless at e8f7b93a34. Keep the core
# agent/session/LLM services and the in-process filesystem tool surface.
# The permission service needs bash-sandbox and its supporting services.
# Don't expose its shell tool: DSH can launch detached process groups.
DISABLED_ROWS = (
    "tool-plugin-manager", "plugin-manager", "hmr", "config-editor", "settings",
    "credentials", "authorization", "deepseek-account", "llm-deepseek-account", "llm-pi-ai",
    "session-title-llm", "otel", "session-telemetry-otel",
    "pwsh-sandbox", "shell-env",
    "tool-bash", "tool-pwsh", "tool-fs-search", "tool-jobs", "jobs",
    "tool-working-directory", "skill", "skill-filesystem", "tool-skill",
    "command-feedback", "goal", "goal-round-driver", "command-goal", "tool-goal", "plan-mode",
    "subagent", "agent-team", "tool-agent-team", "subagent-spawn-in-process", "subagent-fork-in-process",
    "tool-subagent-control", "tool-subagent", "tool-subagent-fork",
    "ptc-runtime", "workflow-ptc", "tool-workflow", "tool-executor-ptc",
    "web", "web-search-deepseek", "web-deepseek-api", "web-fetch-http", "tool-web", "mcp-resources",
)
RESOLVE_HEADLESS = """
const {createRequire} = require('node:module');
const resolve = createRequire(process.argv[1]);
const packages = ['headless', 'base'].map(id => {
    const name = '@deepseek-ai/dsh-' + id;
    const file = resolve.resolve(name + '/package.json');
    if (resolve(file).name !== name) throw Error('unexpected package');
    return {version: resolve(file).version, file};
});
console.log(JSON.stringify({node: process.versions.node, packages}));
"""


@dataclass(frozen=True)
class Settings:
    executable: Path
    node: Path
    default_model: str
    models: dict
    api_key_env: str
    base_url: str
    ca_file: Path | None
    verified_modes: dict

    def overlay(self, mode: str, selection: dict) -> list[dict]:
        provider = {"baseURL": self.base_url, "apiKeyEnv": self.api_key_env}
        models = {value["model"] for value in self.models.values()}
        if models - BUILTIN_MODELS:
            provider["models"] = [{"id": name} for name in sorted(models)]
        return [
            *({"id": name, "disabled": True} for name in DISABLED_ROWS),
            {"id": "agent-default-model", "config": selection},
            {"id": "permission", "config": {"defaultPreset": mode, "presets": {
                name: {"sandbox": name, "approval": "never"} for name in MODES["worker"]
            }}},
            {"id": "approval", "config": {"policy": "never"}},
            {"id": "llm-deepseek", "config": provider},
            {"id": "tool-fs", "config": {"applyPatch": mode == "workspace-write", "readImage": False}},
        ]


def _installation_path(value: object, *, executable: bool = False) -> Path:
    if not isinstance(value, str) or not Path(value).is_absolute():
        raise ValueError
    path = Path(value).resolve(strict=True)
    hidden = (Path("/run"), Path("/tmp")) if sys.platform == "linux" else ()
    if (not path.is_file() or (executable and not os.access(path, os.X_OK))
            or any(path.is_relative_to(root) for root in (config.worktrees_dir(), config.runtime_dir(), *hidden))):
        raise ValueError
    return path


def _settings() -> Settings:
    raw = config.load_settings().get("dsh_worker")
    if raw is None:
        raise SandboxUnavailable("DSH worker is not configured in ATO settings.json.")
    try:
        required = {"executable", "node", "models", "default_model", "api_key_env"}
        if not isinstance(raw, dict) or not required <= raw.keys() <= required | {"base_url", "ca_file", "verified_modes"}:
            raise ValueError
        exe = _installation_path(raw["executable"])
        if exe.suffix not in {".js", ".mjs", ".cjs"}:
            raise ValueError
        node = _installation_path(raw["node"], executable=True)
        models = raw["models"]
        if not isinstance(models, dict) or not 1 <= len(models) <= 64 or raw["default_model"] not in models:
            raise ValueError
        for alias, model in models.items():
            if (not MODEL_RE.fullmatch(alias) or not isinstance(model, dict) or set(model) != {"provider", "model"}
                    or model["provider"] != PROVIDER or not MODEL_RE.fullmatch(model["model"])):
                raise ValueError
        ref = raw["api_key_env"]
        if not re.fullmatch(r"DEEPSEEK_API_KEY|ATO_DSH_PROVIDER_[A-Z0-9_]*KEY", ref):
            raise ValueError
        url = raw.get("base_url", BASE_URL)
        parsed = urlsplit(url)
        if (parsed.scheme != "https" or not parsed.hostname or parsed.username is not None
                or parsed.password is not None or parsed.query or parsed.fragment or parsed.port == 0
                or any(ord(c) < 33 or ord(c) == 127 for c in url)):
            raise ValueError
        ca = _installation_path(raw["ca_file"]) if "ca_file" in raw else None
        verified = raw.get("verified_modes", {})
        if (not isinstance(verified, dict) or set(verified) - set(MODES["worker"])
                or any(not re.fullmatch(r"[0-9a-f]{64}", value) for value in verified.values())):
            raise ValueError
        return Settings(exe, node, raw["default_model"], models, ref, url, ca, verified)
    except (OSError, RuntimeError, TypeError, ValueError):
        raise SandboxUnavailable("Invalid DSH worker settings or unavailable Node/DSH installation.") from None


def _file_stamp(path: Path) -> list:
    info = path.stat()
    return [str(path), info.st_dev, info.st_ino, info.st_size, info.st_mtime_ns, info.st_ctime_ns]


def _versions(settings: Settings, *, stop_check=None, on_child=None) -> dict:
    def probe(argv: list[str]) -> bytes:
        rc, stdout, _, code = run_bounded_subprocess(
            [str(settings.node), *argv], cwd=settings.executable.parent,
            env=SAFE_ENV, timeout=5, pipe_io=True, stderr_limit=0, stop_check=stop_check, on_child=on_child,
        )
        if code != "OK" or rc != 0 or len(stdout) > 16384:
            raise ValueError
        return stdout.strip()

    facts = {"version": None, "node_version": None, "headless_version": None, "base_version": None,
             "fingerprint": None}
    try:
        data = strict_json(probe(["-e", RESOLVE_HEADLESS, str(settings.executable)]))
        node = data["node"]
        if not re.fullmatch(r"\d+\.\d+\.\d+", node):
            return facts
        facts["node_version"] = node
        headless, base = data["packages"]
        for key, value in (("version", probe([str(settings.executable), "--version"]).decode()),
                           ("headless_version", headless["version"]), ("base_version", base["version"])):
            if isinstance(value, str) and re.fullmatch(r"[0-9A-Za-z.-]{1,80}", value):
                facts[key] = value
        if (tuple(map(int, node.split("."))) < (24, 9, 0)
                or facts["version"] != DSH_VERSION or facts["headless_version"] != DSH_VERSION
                or facts["base_version"] != DSH_VERSION):
            return facts

        headless_manifest = _installation_path(headless["file"])
        base_manifest = _installation_path(base["file"])
        lib = headless_manifest.parent / "lib"
        assets = [settings.node, settings.executable, headless_manifest, base_manifest,
                  lib / "startup.js", lib / "index.js",
                  headless_manifest.with_name("cordis.patch.yml"), base_manifest.with_name("cordis.patch.yml"),
                  *sorted(lib.glob("json-stream-*.js"))]
        if settings.ca_file:
            assets.append(settings.ca_file)
        directory = Path(__file__).parent
        facts["fingerprint"] = sha256_bytes(canonical_json({
            "host": list(os.uname()), "uid": os.getuid(), "ato_home": str(config.ato_home()),
            "files": [_file_stamp(path) for path in assets],
            "default_model": settings.default_model,
            "ato_sources": {name: sha256_bytes((directory / name).read_bytes())
                            for name in ("apparmor/ato-agent-v1", "sandbox.py", "base.py", "dsh.py")},
            "overlays": {mode: settings.overlay(mode, settings.models[settings.default_model])
                         for mode in MODES["worker"]},
            "models": settings.models, "node_version": node,
        }))
    except TaskError as exc:
        if exc.code == "CLEANUP_BLOCKED":
            raise
    except (OSError, KeyError, ValueError, TypeError, subprocess.SubprocessError):
        pass
    return facts


def _contract_model(contract: dict) -> str | None:
    return contract["agent"].get("model") or contract.get("model")


def _settings_reason(facts: dict, mode: str, model: str | None) -> str:
    item = facts.get("modes", {}).get(mode, {})
    if not item.get("available"):
        return item.get("reason") or "DSH sandbox mode is unavailable on this node."
    if model is not None and model not in facts.get("models", {}):
        return "DSH model is not registered on this node."
    if model is None and facts.get("default_model") not in facts.get("models", {}):
        return "DSH has no registered default model on this node."
    return ""


def require_worker(contract: dict, *, facts: dict | None = None, env: dict | None = None) -> None:
    """Standalone and cluster admission use the same node mode/model policy."""
    if contract.get("agent", {}).get("kind") != "dsh":
        return
    require(not has_secret(contract, secret_values(env)), "INVALID_SPEC",
            detail="Use a node credential reference for the DSH provider.")
    permissions = contract.get("permissions") or {}
    require(not permissions.get("writable_roots"), "UNSUPPORTED_CAPABILITY",
            detail="DSH workers do not accept additional writable roots.")
    require(permissions.get("network_access") is not False, "UNSUPPORTED_CAPABILITY", detail=REMOTE_ONLY)
    if facts is None:
        facts = doctor(probe=True, env=env, modes=(contract["sandbox"],))
    reason = _settings_reason(facts, contract["sandbox"], _contract_model(contract))
    require(not reason, "UNSUPPORTED_CAPABILITY", detail=reason)


class ResultStream:
    """Retain protocol state and one final answer; intermediate events are disposable."""

    def __init__(self):
        self.session_id: str | None = None
        self.final: dict | None = None
        self.error = ""
        self.lines = BoundedLines(self.consume, MAX_LINE_BYTES)

    def consume(self, line: bytes | None) -> None:
        if self.error:
            return
        if line is None:
            self.error = "DSH_OUTPUT_TRUNCATED"
            return
        try:
            event = strict_json(line)
        except TaskError:
            self.error = "DSH_INVALID_NDJSON"
            return
        kind = event.get("type")
        session = event.get("sessionId")
        if self.final is not None:
            self.error = "DSH_DUPLICATE_FINAL" if kind == "final" else "DSH_EVENT_AFTER_FINAL"
        elif kind == "error":
            self.error = "DSH_HEADLESS_ERROR"
        elif self.session_id is None:
            if kind != "session" or not isinstance(session, str) or not ID_TOKEN.fullmatch(session):
                self.error = "DSH_INVALID_SESSION"
            else:
                self.session_id = session
        elif kind == "final":
            self.final = event
            if session != self.session_id:
                self.error = "DSH_SESSION_MISMATCH"
        elif kind == "session" or kind not in ("status", "text", "thinking", "tool_call", "tool_result"):
            self.error = "DSH_UNEXPECTED_EVENT"
        if kind != "final" and len(line) >= MAX_EVENT_BYTES:
            self.error = "DSH_OUTPUT_TRUNCATED"

    def failure(self) -> str:
        if self.error:
            return self.error
        if self.session_id is None:
            return "DSH_MISSING_SESSION"
        if self.final is None:
            return "DSH_MISSING_FINAL"
        return ""

    def result(self) -> dict:
        return validate_worker_result(strict_json(self.final.get("text")))

    def terminal_kind(self) -> str | None:
        reason = self.final.get("reason") if self.final else None
        kind = reason.get("kind") if isinstance(reason, dict) else None
        return kind if kind in TERMINAL_KINDS else None


def _run(req: WorkerRequest, settings: Settings, selection: dict, key: str) -> WorkerResult:
    if has_secret(req.prompt, (key,)):
        return WorkerResult("blocked", "DSH prompt contains credential material.", blocker="DSH_PROMPT_CREDENTIAL")
    if os.path.lexists(req.worktree / ".env"):
        return WorkerResult("blocked", "DSH loads a project-root .env during boot.", blocker="UNSUPPORTED_CAPABILITY",
                            next_step="Use a worktree without a root .env file for the DSH worker.")
    stream = ResultStream()
    evidence = {"provider": selection["provider"], "model": selection["model"], "version": DSH_VERSION}
    try:
        with tempfile.TemporaryDirectory(prefix="dsh-", dir=req.runtime_dir) as tmp:
            # The overlay is outside the writable mount. DSH_HOME starts empty so
            # profile/home patches and earlier sessions cannot join this launch.
            private = Path(tmp) / "private"
            private.mkdir(mode=0o700)
            for child in ("home", "dsh", "tmp"):
                (private / child).mkdir(mode=0o700)
            overlay = Path(tmp) / "worker.yml"
            overlay.write_bytes(canonical_json(settings.overlay(req.sandbox, selection)))
            env = {**SAFE_ENV, "HOME": str(private / "home"), "DSH_HOME": str(private / "dsh"),
                   "TMPDIR": str(private / "tmp"), "DSH_TELEMETRY_DISABLED": "1",
                   "DSH_PERMISSION_MODE": req.sandbox, settings.api_key_env: key}
            if settings.ca_file:
                env["NODE_EXTRA_CA_CERTS"] = str(settings.ca_file)
            argv = [str(settings.node), str(settings.executable), "--profile", "headless", "--patch", str(overlay),
                    "--json", "--permission-mode", req.sandbox, "--approval-policy", "never", "-"]
            rc, _, stderr, code = run_sandboxed(
                replace(req, runtime_dir=private), argv, env,
                prompt=req.prompt + "\n\nReturn only one JSON object matching this schema, without code fences.\n"
                + json.dumps(WORKER_RESULT_SCHEMA),
                stdout_lines=stream.lines, dsh_overlay=overlay,
            )
    except SandboxUnavailable as exc:
        return exc.worker_result()
    except OSError:
        return WorkerResult("failed", "Could not start the DSH worker or prepare its private state.",
                            blocker="DSH_LAUNCH_FAILED", metadata=evidence)
    if stream.session_id and not has_secret(stream.session_id, (key,)):
        evidence["session_id"] = stream.session_id
    if code in ("STOPPED", "TIMEOUT"):
        return WorkerResult("blocked", f"DSH worker {code.lower()}.", blocker=code, raw_exit=rc, metadata=evidence)

    issue = stream.failure()
    terminal_kind = stream.terminal_kind() if not issue else None
    if terminal_kind:
        evidence["terminal_kind"] = terminal_kind
    if rc != 0 or code != "OK":
        evidence["protocol_diagnostic"] = issue or "DSH_NONZERO_EXIT"
        evidence["stderr_present"] = bool(stderr)
        return WorkerResult("failed", f"DSH worker exited with status {rc}.", blocker="PROCESS_ERROR",
                            raw_exit=rc, metadata=evidence)
    if issue:
        return WorkerResult("failed", "DSH stdout did not satisfy the headless protocol.", blocker=issue,
                            metadata=evidence)
    if terminal_kind != "completed":
        return WorkerResult("failed", "DSH did not report a completed turn.", blocker="DSH_NOT_COMPLETED",
                            metadata=evidence)
    try:
        result = stream.result()
    except ValueError:
        return WorkerResult("failed", "DSH final record did not contain a valid worker result.",
                            blocker="DSH_INVALID_FINAL_RESULT", metadata=evidence)
    if has_secret(result, (key,)):
        return WorkerResult("failed", "DSH worker result contained credential material.",
                            blocker="DSH_RESULT_CREDENTIAL", metadata=evidence)
    return WorkerResult(**result, metadata={**evidence, "result": result})


def run_worker(req: WorkerRequest) -> WorkerResult:
    if req.stop_check is not None and req.stop_check():
        return WorkerResult("blocked", "DSH worker stopped.", blocker="STOPPED")
    permissions = req.permissions or {}
    if permissions.get("network_access") is False or permissions.get("writable_roots"):
        return WorkerResult("blocked", "DSH requires network access and fixed writable roots.",
                            blocker="UNSUPPORTED_CAPABILITY")
    try:
        settings = _settings()
        report = doctor(probe=True, modes=(req.sandbox,), settings=settings,
                        stop_check=req.stop_check, on_child=req.on_child)
        if req.stop_check is not None and req.stop_check():
            return WorkerResult("blocked", "DSH worker stopped.", blocker="STOPPED")
        reason = _settings_reason(report, req.sandbox, req.model)
        if reason:
            raise SandboxUnavailable(reason)
        key = os.environ.get(settings.api_key_env)
        if not key:
            raise SandboxUnavailable("DSH provider credential reference is unavailable.")
        return _run(req, settings, settings.models[req.model or settings.default_model], key)
    except SandboxUnavailable as exc:
        return exc.worker_result()


def doctor(*, probe: bool, sandbox_reports=None, provider_mode: str | None = None, modes=MODES["worker"],
           settings: Settings | None = None, env: dict | None = None, stop_check=None, on_child=None,
           probe_sandbox: bool = True) -> dict:
    facts = {"kind": "dsh", "available": False, "executable": None, "node": None, "version": None, "node_version": None,
             "headless_version": None, "base_version": None, "protocol_compatible": None, "fingerprint": None,
             "provider_probe": {"status": "not_run"}, "models": {}, "default_model": None, "modes": {}}
    reason = ""
    try:
        settings = settings or _settings()
    except SandboxUnavailable as exc:
        reason = str(exc)
    if settings is not None:
        facts.update(available=True, executable=str(settings.executable), node=str(settings.node),
                     models=settings.models, default_model=settings.default_model)
        if probe:
            facts.update(_versions(settings, stop_check=stop_check, on_child=on_child))
            facts["protocol_compatible"] = bool(facts["fingerprint"])
    source = os.environ if env is None else env
    key = source.get(settings.api_key_env) if settings else None
    for mode in modes:
        status = sandbox_status("worker", "dsh", mode, reports=sandbox_reports, probe=probe_sandbox) if settings else None
        mode_reason = reason
        if settings:
            if not probe:
                mode_reason = "DSH local protocol version has not been probed."
            elif not facts["protocol_compatible"]:
                mode_reason = f"DSH CLI/base/headless {DSH_VERSION} and Node >=24.9.0 are required."
            elif not status.available:
                mode_reason = status.reason
            elif not key:
                mode_reason = "DSH provider credential reference is unavailable."
            elif settings.verified_modes.get(mode) != facts["fingerprint"]:
                mode_reason = f"DSH {mode} has no host acceptance for this installation fingerprint."
        facts["modes"][mode] = {
            "backend": status.backend if status else "none", "available": not mode_reason,
            "sandbox_available": bool(status and status.available), "reason": mode_reason or None,
            "network_disabled": {"available": False, "reason": REMOTE_ONLY},
        }
    if provider_mode:
        if settings and key and facts["protocol_compatible"] and facts["modes"].get(provider_mode, {}).get("sandbox_available"):
            facts["provider_probe"] = _provider_probe(settings, key, provider_mode)
        else:
            facts["provider_probe"] = {"status": "unavailable", "mode": provider_mode}
    return facts


def _provider_probe(settings: Settings, key: str, mode: str) -> dict:
    """Explicit live probe on a synthetic worktree. It does not enroll the mode."""
    try:
        directory = Path(tempfile.gettempdir()).resolve()
        if sys.platform == "linux" and any(directory.is_relative_to(path) for path in ("/tmp", "/run")):
            directory = Path("/var/tmp")
        with tempfile.TemporaryDirectory(prefix="ato-dsh-doctor-", dir=directory) as tmp:
            worktree, runtime = (Path(tmp) / name for name in ("workspace", "runtime"))
            worktree.mkdir()
            runtime.mkdir()
            challenge = uuid4().hex
            (worktree / "challenge.txt").write_text(challenge, encoding="utf-8")
            req = WorkerRequest("dsh-doctor", "dsh", worktree, runtime, sandbox=mode, timeout_seconds=90,
                                prompt="Use the read tool on challenge.txt. Set status to completed, summary to "
                                       "the exact text you read, and blocker and next_step to empty strings.")
            result = _run(req, settings, settings.models[settings.default_model], key)
            ok = result.status == "completed" and result.summary == challenge
            return {"status": "passed" if ok else "failed", "mode": mode,
                    "worker_code": result.blocker if result.status == "failed" else None}
    except (OSError, TaskError):
        return {"status": "failed", "mode": mode}
