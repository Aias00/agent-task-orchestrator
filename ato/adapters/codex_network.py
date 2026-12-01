"""Host opt-in for local socket tests in macOS workspace-write workers."""
from contextlib import contextmanager
import json
from pathlib import Path
import sys
from tempfile import TemporaryDirectory

from ato import config


@contextmanager
def worker_network(req):
    extra_dirs = config.load_settings().get("codex_worker_local_socket_dirs")
    if (sys.platform != "darwin" or req.sandbox != "workspace-write"
            or "network_access" in (req.permissions or {}) or not isinstance(extra_dirs, list)
            or not all(isinstance(p, str) and Path(p).is_absolute() for p in extra_dirs)):
        yield [], req.runtime_dir / "tmp"
        return

    # The normal run directory can already exceed Darwin's AF_UNIX pathname limit.
    with TemporaryDirectory(prefix="ato-w-", dir="/private/tmp") as short_tmp:
        roots = {str(Path(p).resolve()) for p in [short_tmp, req.worktree, *extra_dirs]}
        sockets = ", ".join(f'{json.dumps(p, ensure_ascii=False)} = "allow"' for p in sorted(roots))
        # Start a separate managed proxy per worker; port zero supports concurrent runs.
        proxy = ('features.network_proxy={enabled=true,allow_local_binding=true,'
                 'allow_upstream_proxy=false,proxy_url="http://127.0.0.1:0",'
                 'socks_url="socks5://127.0.0.1:0",unix_sockets={' + sockets + '}}')
        tmp = Path(short_tmp)
        # Host go env -w settings can point outside the writable sandbox.
        args = ["--strict-config", "-c", proxy, "-c", "sandbox_workspace_write.network_access=true",
                "-c", f"shell_environment_policy.set.ATO_TEST_SOCKET_DIR={json.dumps(short_tmp)}",
                "-c", f"shell_environment_policy.set.GOTMPDIR={json.dumps(short_tmp)}",
                "-c", f"shell_environment_policy.set.GOCACHE={json.dumps(str(tmp / 'go-build'))}"]
        yield args, tmp
