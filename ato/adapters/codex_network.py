"""Host opt-in for local socket tests in macOS workspace-write workers."""
from contextlib import ExitStack, contextmanager
import json
from pathlib import Path
import sys
from tempfile import TemporaryDirectory

from ato import config


@contextmanager
def worker_network(req):
    settings = config.load_settings()
    extra_dirs = settings.get("codex_worker_local_socket_dirs")
    sockets_enabled = (sys.platform == "darwin" and req.sandbox == "workspace-write"
                       and "network_access" not in (req.permissions or {})
                       and isinstance(extra_dirs, list)
                       and all(isinstance(p, str) and Path(p).is_absolute() for p in extra_dirs))
    build_root = settings.get("codex_worker_build_root") if req.sandbox == "workspace-write" else None
    if build_root is None and not sockets_enabled:
        yield [], req.runtime_dir / "tmp"
        return
    if build_root is not None and (not isinstance(build_root, str) or not Path(build_root).is_absolute()):
        raise ValueError("codex_worker_build_root must be an absolute directory")

    # Keep socket paths short and give each invocation a private, disposable build tree.
    with ExitStack() as cleanup:
        short_tmp = cleanup.enter_context(TemporaryDirectory(prefix="ato-w-", dir=build_root or "/private/tmp"))
        tmp = Path(short_tmp)
        env = {"GOTMPDIR": tmp, "GOCACHE": tmp / "go-build"}
        if build_root is not None:
            env.update(TMPDIR=tmp, GOMODCACHE=tmp / "go-mod")
        args = []
        for name, path in env.items():
            args.extend(["-c", f"shell_environment_policy.set.{name}={json.dumps(str(path))}"])
        if not sockets_enabled:
            yield args, tmp
            return
        # A shared external volume can have group-writable ancestors. The
        # listener tests validate every ancestor of the socket directory.
        socket_tmp = short_tmp
        if build_root:
            socket_tmp = cleanup.enter_context(TemporaryDirectory(prefix="ato-s-", dir="/private/tmp"))
        args.extend(["-c", f"shell_environment_policy.set.ATO_TEST_SOCKET_DIR={json.dumps(socket_tmp)}"])
        roots = {str(Path(p).resolve()) for p in [socket_tmp, short_tmp, req.worktree, *extra_dirs]}
        sockets = ", ".join(f'{json.dumps(p, ensure_ascii=False)} = "allow"' for p in sorted(roots))
        # Start a separate managed proxy per worker; port zero supports concurrent runs.
        proxy = ('features.network_proxy={enabled=true,allow_local_binding=true,'
                 'allow_upstream_proxy=false,proxy_url="http://127.0.0.1:0",'
                 'socks_url="socks5://127.0.0.1:0",unix_sockets={' + sockets + '}}')
        args = ["--strict-config", "-c", proxy, "-c", "sandbox_workspace_write.network_access=true", *args]
        yield args, tmp
