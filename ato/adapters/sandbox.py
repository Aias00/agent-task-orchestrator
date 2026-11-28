"""Host sandbox selection and enforcement for CLI adapters without a native ATO sandbox."""
from __future__ import annotations

from dataclasses import dataclass
import os
from pathlib import Path
import re
import stat
import subprocess
import sys
import tempfile

from ato import config
from ato.adapters.base import (
    ReviewRequest, ReviewResult, SANDBOX_EXEC, SENSITIVE_PATHS, WorkerRequest, WorkerResult,
    prepare_runtime, readonly_sandbox_profile, run_bounded_subprocess, worker_sandbox_profile,
)

BWRAP = Path("/usr/bin/bwrap")
AA_EXEC = Path("/usr/bin/aa-exec")
LINUX_PROFILE = "ato-agent-v1"
ROOT = Path("/run/ato")
WORKSPACE = ROOT / "workspace"
RUNTIME = ROOT / "runtime"
HOME_VIEW = ROOT / "home"
PI_STATE = ROOT / "pi"
OUTER_ROLES = {
    "worker": {"claude", "cursor", "pi"},
    "reviewer": {"claude", "agy"},
}
MODES = {"worker": ("workspace-write", "read-only"), "reviewer": ("read-only",)}
SETUP_FAILURE = b"ATO Linux sandbox setup:"

# Run inside both the mount namespace and the AppArmor domain before the CLI.
# Check the effective mode, including when aa-exec can select a complain profile.
_GATE = """
import os, sys
from pathlib import Path

try:
    label, worktree, runtime, mode, host_network = sys.argv[1:6]
    if Path('/proc/self/attr/apparmor/current').read_text().strip() != label + ' (enforce)':
        raise ValueError('expected an enforcing AppArmor profile ' + label)
    mounts = {row.split()[4]: row.split()[5].split(',')
              for row in Path('/proc/self/mountinfo').read_text().splitlines()}
    if ('ro' not in mounts['/'] or 'rw' not in mounts[runtime]
            or ('ro' if mode == 'read-only' else 'rw') not in mounts[worktree]):
        raise ValueError('unexpected sandbox mount permissions')
    if host_network and os.readlink('/proc/self/ns/net') == host_network:
        raise ValueError('network namespace isolation is unavailable')
    old_config = Path('/run/ato/claude-config')
    if old_config.is_file():
        Path('/run/ato/home/.claude.json').write_bytes(old_config.read_bytes())
except (OSError, ValueError, KeyError) as exc:
    sys.exit('ATO Linux sandbox setup: ' + str(exc))
os.execv(sys.argv[6], sys.argv[6:])
"""

_PROBE = """
from pathlib import Path
import errno, sys

worktree, runtime, outside = map(Path, sys.argv[1:4])
def denied(target):
    try:
        target.write_text('denied')
    except OSError as exc:
        if exc.errno in (errno.EACCES, errno.EPERM, errno.EROFS):
            return
        raise
    raise RuntimeError('write unexpectedly allowed: ' + str(target))

(runtime / 'runtime-ok').write_text('ok')
denied(outside)
if sys.argv[4] == 'read-only':
    denied(worktree / 'normal')
else:
    (worktree / 'normal').write_text('ok')
    parent = worktree / 'first' / 'later'
    parent.mkdir(parents=True)
    for name in sys.argv[6:]:
        denied(parent / name)
    if sys.argv[5] == 'deny-links':
        try:
            (worktree / 'hardlink').hardlink_to(worktree / 'normal')
        except OSError as exc:
            if exc.errno not in (errno.EACCES, errno.EPERM, errno.EROFS):
                raise
        else:
            raise RuntimeError('hard link unexpectedly allowed')
print('ato-sandbox-probe-ok')
"""


@dataclass(frozen=True)
class SandboxStatus:
    backend: str
    reason: str = ""

    @property
    def available(self) -> bool:
        return not self.reason

    def report(self) -> dict:
        return {"backend": self.backend, "available": self.available, "reason": self.reason or None}


class SandboxUnavailable(Exception):
    def worker_result(self) -> WorkerResult:
        return WorkerResult(status="blocked", summary=str(self), blocker="UNSUPPORTED_CAPABILITY")

    def review_result(self) -> ReviewResult:
        return ReviewResult(ok=False, code="UNSUPPORTED_CAPABILITY", detail=str(self))


def _bin_available(path: Path) -> bool:
    return path.is_file() and os.access(path, os.X_OK)


def _linux_prefix(worktree: Path, runtime: Path, home: Path, mode: str, network: bool,
                  native: tuple[tuple[Path, Path], ...], *, claude_home: bool = False,
                  git_pointer: Path | None = None) -> list[str]:
    args = [str(BWRAP), "--unshare-user", "--disable-userns", "--unshare-pid", "--unshare-ipc",
            "--die-with-parent", "--cap-drop", "ALL"]
    if not network:
        args.append("--unshare-net")
    args.extend(("--ro-bind", "/", "/", "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/run"))
    # Ubuntu's resolv.conf often points into /run. Expose just the resolver file.
    resolv = Path("/etc/resolv.conf").resolve()
    if resolv.is_relative_to("/run") and resolv.is_file():
        args.extend(("--ro-bind", str(resolv), str(resolv)))
    if claude_home:
        # Claude updates its top-level JSON by rename. Give it a private copy
        # and keep the rest of HOME visible through the read-only host view.
        args.extend(("--perms", "0777", "--tmpfs", str(HOME_VIEW)))
        for entry in sorted(home.iterdir()):
            if entry.name not in {".claude", ".claude.json"}:
                args.extend(("--symlink", str(entry), str(HOME_VIEW / entry.name)))
        old_config = home / ".claude.json"
        if old_config.is_file():
            args.extend(("--ro-bind", str(old_config), str(ROOT / "claude-config")))
    else:
        args.extend(("--ro-bind", str(home), str(HOME_VIEW)))
    args.extend(("--bind" if mode == "workspace-write" else "--ro-bind", str(worktree), str(WORKSPACE),
                 "--bind", str(runtime), str(RUNTIME)))
    for source, target in native:
        args.extend(("--bind", str(source), str(target)))
    if git_pointer is not None:
        args.extend(("--ro-bind", str(git_pointer), str(WORKSPACE / ".git")))
    args.extend(("--remount-ro", "/run", "--remount-ro", "/proc", "--chdir", str(WORKSPACE),
                 "--", str(AA_EXEC), "-p", LINUX_PROFILE, "--", sys.executable, "-I", "-S",
                 "-c", _GATE, LINUX_PROFILE, str(WORKSPACE), str(RUNTIME), mode,
                 "" if network else os.readlink("/proc/self/ns/net")))
    return args


def backend_status(mode: str, *, network: bool = True) -> SandboxStatus:
    """Bounded local proof using only synthetic data and the ATO Python interpreter."""
    if sys.platform == "darwin":
        backend = "seatbelt"
        if not _bin_available(SANDBOX_EXEC):
            return SandboxStatus(backend, "macOS sandbox-exec is missing or is not executable.")
    elif sys.platform == "linux":
        backend = "bubblewrap-apparmor"
        if not _bin_available(BWRAP) or not _bin_available(AA_EXEC):
            return SandboxStatus(backend, "Install Ubuntu bubblewrap and apparmor (/usr/bin/bwrap and /usr/bin/aa-exec).")
    else:
        return SandboxStatus("none", "No outer sandbox is supported on this host.")
    if mode not in MODES["worker"]:
        return SandboxStatus(backend, f"Unsupported outer sandbox mode: {mode}.")

    try:
        with tempfile.TemporaryDirectory(prefix="ato-sandbox-", dir="/tmp") as tmp:
            root = Path(tmp).resolve()
            worktree, runtime, home = (root / name for name in ("workspace", "runtime", "home"))
            for path in (worktree, runtime, home):
                path.mkdir()
            outside = root / "external"
            outside.touch()
            env = {"PATH": os.defpath, "HOME": str(home), "LC_ALL": "C"}
            if backend == "seatbelt":
                policy = worker_sandbox_profile(worktree, runtime, mode)
                if not network:
                    policy += "(deny network*)\n"
                prefix = [str(SANDBOX_EXEC), "-p", policy]
            else:
                prefix = _linux_prefix(worktree, runtime, home, mode, network, ())
                worktree, runtime = WORKSPACE, RUNTIME
                env["HOME"] = str(HOME_VIEW)
            result = subprocess.run(
                [*prefix, sys.executable, "-I", "-S", "-c", _PROBE,
                 str(worktree), str(runtime), str(outside), mode,
                 "deny-links" if backend == "bubblewrap-apparmor" else "check-paths",
                 *(SENSITIVE_PATHS if backend == "bubblewrap-apparmor" else (".git",))],
                env=env, stdin=subprocess.DEVNULL, capture_output=True, timeout=4,
            )
            if result.returncode == 0 and result.stdout.strip() == b"ato-sandbox-probe-ok":
                return SandboxStatus(backend)
            diagnostic = _setup_diagnostic(result.stderr)
            if not diagnostic:
                diagnostic = result.stderr.decode("utf-8", "replace").strip().splitlines()
                diagnostic = diagnostic[-1][:250] if diagnostic else f"exit {result.returncode}"
    except (OSError, subprocess.SubprocessError, ValueError) as exc:
        diagnostic = str(exc).splitlines()[0][:250]
    hint = (" Load the ATO v1 AppArmor profiles and verify unprivileged user namespaces."
            if backend == "bubblewrap-apparmor" else "")
    return SandboxStatus(backend, f"{backend} {mode} probe failed: {diagnostic}.{hint}")


def sandbox_status(role: str, kind: str, mode: str, *, network: bool = True,
                   reports: dict | None = None) -> SandboxStatus:
    if mode not in MODES[role] or kind not in OUTER_ROLES[role]:
        return SandboxStatus("none", f"Unsupported outer sandbox for {role} {kind} ({mode}).")
    key = (mode, network)
    if reports is None:
        return backend_status(mode, network=network)
    if key not in reports:
        reports[key] = backend_status(mode, network=network)
    return reports[key]


def _setup_diagnostic(stderr: bytes) -> str:
    for line in stderr.splitlines():
        if line.startswith((b"bwrap:", b"aa-exec:", SETUP_FAILURE, b"sandbox-exec:")):
            return line.decode("utf-8", "replace")[:300]
    return ""


def _native_paths(req: WorkerRequest | ReviewRequest, home: Path) -> tuple[tuple[Path, Path], ...]:
    if req.kind == "claude":
        return ((home / ".claude", HOME_VIEW / ".claude"),
                (home / ".claude.json", HOME_VIEW / ".claude.json"))
    if req.kind == "cursor":
        return ((home / ".cursor", HOME_VIEW / ".cursor"),)
    if req.kind == "pi":
        return ((config.pi_agent_dir(), PI_STATE),)
    if req.kind == "agy" and req.session_mode != "fresh_only":
        return ((home / ".gemini/antigravity-cli", HOME_VIEW / ".gemini/antigravity-cli"),)
    return ()


def _overlap(first: Path, second: Path) -> bool:
    return first.is_relative_to(second) or second.is_relative_to(first)


def _git_metadata(worktree: Path) -> tuple[tuple[Path, ...], Path | None]:
    marker = (worktree / ".git").resolve()
    if marker.is_file():
        with marker.open("rb") as fh:
            line = os.fsdecode(fh.readline(65536)).strip()
        if not line.startswith("gitdir: "):
            raise SandboxUnavailable("Cannot validate linked-worktree Git metadata.")
        target = Path(line.removeprefix("gitdir: "))
        gitdir = (worktree / target).resolve(strict=True)
        paths = (gitdir,)
        common = gitdir / "commondir"
        if common.is_file():
            with common.open("rb") as fh:
                paths += ((gitdir / os.fsdecode(fh.readline(65536)).strip()).resolve(strict=True),)
        return paths, None if target.is_absolute() else gitdir
    return (marker,), None


def _check_writable_sources(roots: tuple[Path, ...]) -> None:
    """Reject host inode aliases before exposing writable mounts to the CLI."""
    def fail(exc: OSError):
        raise exc

    def check(path: Path):
        info = path.lstat()
        if (not stat.S_ISDIR(info.st_mode) and info.st_nlink > 1) or stat.S_ISSOCK(info.st_mode):
            raise SandboxUnavailable(f"Writable sandbox source contains a hard link or socket: {path}")

    for line in Path("/proc/self/mountinfo").read_text().splitlines():
        mount = Path(re.sub(r"\\([0-7]{3})", lambda m: chr(int(m[1], 8)), line.split()[4]))
        if any(mount.is_relative_to(root) for root in roots):
            raise SandboxUnavailable(f"Writable sandbox source contains a separate mount: {mount}")
    for root in roots:
        check(root)
        if root.is_dir():
            for directory, dirs, files in os.walk(root, followlinks=False, onerror=fail):
                for name in (*dirs, *files):
                    check(Path(directory) / name)


def _linux_launch(req: WorkerRequest | ReviewRequest, mode: str, network: bool,
                  argv: list[str], env: dict[str, str]) -> tuple[list[str], dict[str, str]]:
    worktree, runtime, home = (p.resolve(strict=True) for p in (req.worktree, req.runtime_dir, Path.home()))
    metadata, relative_gitdir = _git_metadata(worktree)
    if _overlap(worktree, runtime) or any(_overlap(runtime, path) for path in metadata):
        raise SandboxUnavailable("Sandbox runtime overlaps the worktree or Git metadata.")
    if any(_overlap(worktree, path) and path != worktree / ".git" for path in metadata):
        raise SandboxUnavailable("Linked-worktree Git metadata overlaps the worktree.")
    native = []
    for requested, target in _native_paths(req, home):
        if target.name == ".claude.json":
            continue  # Linux initializes a private copy in the sandbox.
        source = requested.resolve()
        forbidden = (worktree, runtime, config.state_dir(), config.codex_home(), *metadata)
        reserved = any(name.lower() in SENSITIVE_PATHS and name.lower() not in {".cursor", ".pi"}
                       for name in source.parts)
        if (source != requested or reserved or home.is_relative_to(source)
                or source.is_relative_to("/run") or source.is_relative_to("/proc")
                or source.is_relative_to("/sys") or source.is_relative_to("/dev")
                or any(_overlap(source, p) for p in forbidden)):
            raise SandboxUnavailable(f"CLI state path overlaps a protected location or uses an alias: {requested}")
        source.mkdir(parents=True, exist_ok=True, mode=0o700)
        if source.stat().st_uid != os.getuid():
            raise SandboxUnavailable(f"CLI state directory is not owned by the ATO user: {source}")
        native.append((source, target))
    scratch = Path(tempfile.mkdtemp(prefix="sandbox-data-", dir=runtime))
    (scratch / "tmp").mkdir()
    roots = (scratch, *(p for p, _ in native))
    _check_writable_sources((worktree, *roots) if mode == "workspace-write" else roots)
    git_pointer = None
    if relative_gitdir is not None:
        # The original relative pointer is interpreted from the mapped cwd.
        # Give Git the absolute pointer only in its read-only sandbox view.
        with tempfile.NamedTemporaryFile(dir=runtime, prefix="sandbox-git-", delete=False) as fh:
            fh.write(b"gitdir: " + os.fsencode(relative_gitdir) + b"\n")
            git_pointer = Path(fh.name)
    prefix = _linux_prefix(worktree, scratch, home, mode, network, tuple(native),
                           claude_home=req.kind == "claude", git_pointer=git_pointer)

    def translate(value: str) -> str:
        path = Path(value)
        for original, mount in ((worktree, WORKSPACE), (runtime, RUNTIME)):
            if path.is_relative_to(original):
                return str(mount / path.relative_to(original))
        return value

    command = list(argv)
    for index, flag in enumerate(argv[:-1]):
        if flag in {"--workspace", "--session"}:
            command[index + 1] = translate(argv[index + 1])
    env = {**env, "HOME": str(HOME_VIEW), "PWD": str(WORKSPACE)}
    for name in ("TMPDIR", "CLAUDE_CODE_TMPDIR", "CTASK_AGENT_REPO", "JITI_CACHE"):
        if name in env:
            env[name] = translate(env[name])
    if req.kind == "pi":
        env["PI_CODING_AGENT_DIR"] = str(PI_STATE)
    return [*prefix, *command], env


def run_sandboxed(req: WorkerRequest | ReviewRequest, argv: list[str], env: dict[str, str],
                  *, prompt: str | None = None) -> tuple[int, bytes, bytes, str]:
    worker = isinstance(req, WorkerRequest)
    role = "worker" if worker else "reviewer"
    mode = req.sandbox if worker else "read-only"
    permissions = (req.permissions or {}) if worker else {}
    if permissions.get("writable_roots"):
        raise SandboxUnavailable("Outer sandbox adapters do not grant additional writable roots.")
    network = permissions.get("network_access") is not False
    status = sandbox_status(role, req.kind, mode, network=network)
    if not status.available:
        raise SandboxUnavailable(status.reason)
    linux = status.backend == "bubblewrap-apparmor"
    if linux:
        req.runtime_dir.mkdir(parents=True, exist_ok=True, mode=0o700)
        try:
            argv, env = _linux_launch(req, mode, network, argv, env)
        except (OSError, RuntimeError, ValueError) as exc:
            raise SandboxUnavailable(f"Could not prepare Linux sandbox mounts: {exc}") from None
    else:
        prepare_runtime(req.runtime_dir)
        native = tuple(p for p, _ in _native_paths(req, Path.home()))
        if req.kind == "claude":
            native += (Path("/tmp") / f"claude-{os.getuid()}",)
        profile = req.runtime_dir / ("sandbox.sb" if worker else "review.sb")
        if not worker or (req.kind == "cursor" and mode == "read-only"):
            policy = readonly_sandbox_profile(req.runtime_dir, req.worktree, writable_native=native)
        else:
            policy = worker_sandbox_profile(req.worktree, req.runtime_dir, mode, writable_native=native)
        if not network:
            policy += "(deny network*)\n"
        profile.write_text(policy, encoding="utf-8")
        argv = [str(SANDBOX_EXEC), "-f", str(profile), *argv]
    if req.stop_check is not None and req.stop_check():
        return -1, b"", b"", "STOPPED"
    kwargs = {"pipe_io": True} if linux else {}
    try:
        result = run_bounded_subprocess(argv, cwd=req.worktree, env=env, prompt=prompt,
                                        timeout=req.timeout_seconds, stop_check=req.stop_check,
                                        on_child=req.on_child, **kwargs)
    except OSError as exc:
        if not linux:
            raise
        raise SandboxUnavailable(f"Could not launch bubblewrap: {exc.strerror or type(exc).__name__}.") from None
    rc, _, stderr, code = result
    if rc and code == "PROCESS_ERROR" and (diagnostic := _setup_diagnostic(stderr)):
        # Avoid propagating runtime/CLI output into a public capability receipt.
        raise SandboxUnavailable(diagnostic.split(":", 1)[0] + " could not establish the outer sandbox.")
    return result
