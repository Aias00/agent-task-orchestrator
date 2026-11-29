"""Lazy CLI startup. No serving imports are needed for ordinary ATO commands."""
from __future__ import annotations

from importlib.metadata import PackageNotFoundError, version
import logging

from ato import config
from ato.spec import TaskError, require
from ato.server.config import ServerConfig
from ato.server.listener import deferred_signals, unix_path, unix_socket
from ato.server.service import Service

INSTALL_HINT = "Install optional serving dependencies in this Python environment: python -m pip install '.[server]' (from the checkout), or sh ./install.sh --server. Requires MCP SDK 2.3.x."


def dependencies():
    try:
        require(version("mcp").startswith("2.3."), "UNSUPPORTED_CAPABILITY", detail=INSTALL_HINT)
        import anyio
        import mcp.server.lowlevel
        import starlette
        import uvicorn
    except (ImportError, PackageNotFoundError):
        raise TaskError("UNSUPPORTED_CAPABILITY", detail=INSTALL_HINT) from None


def quiet_logs(*extra):
    # Protocol/debug logging can contain request parameters. The supported launcher
    # disables these SDK logs and HTTP access logs; errors are returned as safe envelopes.
    for name in ("mcp", "httpx", "httpx2", "httpcore", *extra):
        logger = logging.getLogger(name)
        logger.handlers = [logging.NullHandler()]
        logger.propagate = False
        logger.setLevel(logging.CRITICAL)


def listener_port(args):
    port = getattr(args, "port", "8765")
    require(isinstance(port, str) and 1 <= len(port) <= 5 and port.isascii() and port.isdecimal()
            and 1 <= int(port) <= 65535, "USAGE")
    return int(port)


def listener_options(args, *, tls=False):
    if hasattr(args, "uds"):
        require(not any(hasattr(args, name) for name in ("host", "port", "tls_cert", "tls_key")),
                "USAGE", detail="--uds cannot be combined with --host, --port, --tls-cert or --tls-key.")
        return {"uds": unix_path(args.uds)}
    options = {"host": getattr(args, "host", "127.0.0.1"), "port": listener_port(args)}
    if tls:
        cert, key = getattr(args, "tls_cert", None), getattr(args, "tls_key", None)
        require(bool(cert) == bool(key), "USAGE")
        options.update(ssl_certfile=cert, ssl_keyfile=key)
    return options


def listener(app, args, *, tls=False, options=None):
    import uvicorn

    options = listener_options(args, tls=tls) if options is None else options
    common = dict(proxy_headers=False, access_log=False, log_level="critical", limit_concurrency=64,
                  timeout_keep_alive=5)
    if "uds" not in options:
        uvicorn.run(app, **options, **common)
        return

    # Pass an open socket so Uvicorn's pathname handling cannot chmod or unlink it.
    server = uvicorn.Server(uvicorn.Config(app, workers=1, **common))
    with deferred_signals(server) as pending, unix_socket(options["uds"]) as sock, sock.dup() as server_socket:
        if not pending:
            server.run(sockets=[server_socket])
            require(server.started, "INVALID_SERVER_CONFIG", detail="The Unix socket server failed to start.")


def run(args):
    options = listener_options(args) if args.operation == "serve" else None
    dependencies()
    cfg = ServerConfig.load(args.config)
    quiet_logs()
    from ato.workflows.daemon import recover
    recover(config.db_path(), child_env=cfg.worker_environment())
    if args.operation == "mcp":
        import anyio
        from ato.server.mcp import run_stdio
        require(cfg.stdio_principal is not None, "INVALID_SERVER_CONFIG")
        service = Service(cfg, config.db_path())
        anyio.run(run_stdio, service, cfg.principals[cfg.stdio_principal])
        return None
    from ato.server.http import create_app
    service = Service(cfg, config.db_path())
    listener(create_app(service), args, options=options)
    return None
