"""Explicit cluster/node launchers and shared CLI dispatch (no implicit migrations)."""
from __future__ import annotations

from contextlib import asynccontextmanager
import fcntl
import logging
import os
import threading

from ato import config
from ato.cluster.config import ClusterConfig, NodeConfig
from ato.cluster.node import NodeService
from ato.cluster.scheduler import Scheduler
from ato.cluster.service import ClusterService
from ato.cluster.store import ClusterStore
from ato.spec import TaskError, read_regular_file, require, strict_json


def quiet_logs():
    for name in ("mcp", "httpx", "httpx2", "httpcore", "psycopg"):
        logger = logging.getLogger(name)
        logger.handlers = [logging.NullHandler()]
        logger.propagate = False
        logger.setLevel(logging.CRITICAL)


def listener(app, args):
    import uvicorn
    port = getattr(args, "port", "8765")
    require(isinstance(port, str) and 1 <= len(port) <= 5 and port.isascii() and port.isdecimal()
            and 1 <= int(port) <= 65535, "USAGE")
    cert, key = getattr(args, "tls_cert", None), getattr(args, "tls_key", None)
    require(bool(cert) == bool(key), "USAGE")
    uvicorn.run(app, host=getattr(args, "host", "127.0.0.1"), port=int(port),
                ssl_certfile=cert, ssl_keyfile=key, proxy_headers=False, access_log=False,
                log_level="critical", limit_concurrency=64, timeout_keep_alive=5)


def node_app(service):
    import anyio
    from starlette.applications import Starlette
    from starlette.responses import JSONResponse
    from starlette.routing import Route
    from ato.server.http import Boundary, http_status

    stopped = threading.Event()

    def heartbeats():
        while not stopped.wait(15):
            try:
                service.heartbeat()
            except TaskError:
                pass  # Existing runs keep their local evidence; request paths independently fail closed.

    @asynccontextmanager
    async def lifespan(app):
        stopped.clear()
        await anyio.to_thread.run_sync(service.heartbeat)
        thread = threading.Thread(target=heartbeats, name="ato-node-heartbeat", daemon=True)
        thread.start()
        try:
            yield
        finally:
            stopped.set()
            await anyio.to_thread.run_sync(lambda: thread.join(timeout=6))

    async def rpc(request):
        require(not request.query_params, "USAGE")
        message = strict_json(await request.body())
        result = await anyio.to_thread.run_sync(lambda: service.call(message))
        return JSONResponse(result, status_code=http_status(result))

    async def error(request, exc):
        from ato.spec import result_envelope
        from ato.cluster import PROTOCOL_VERSION
        result = {**result_envelope(error=TaskError(exc.code if isinstance(exc, TaskError) else "NOT_FOUND")),
                  "protocol": PROTOCOL_VERSION, "cluster_id": service.config.cluster_id, "node_id": service.config.node_id}
        return JSONResponse(result, status_code=http_status(result))

    app = Starlette(routes=[Route("/node/v1/rpc", rpc, methods=["POST"])], lifespan=lifespan,
                    exception_handlers={Exception: error})
    app.router.redirect_slashes = False
    return Boundary(app, service.config)


def run(args):
    quiet_logs()
    sub = args.subcommand
    if args.operation == "node":
        # Dedicated persistent node state is mandatory, never silently borrow a developer's default home.
        require(bool(os.environ.get("ATO_HOME")) and bool(os.environ.get("CODEX_HOME")), "INVALID_SERVER_CONFIG")
        cfg = NodeConfig.load(args.config)
        directory = config.ensure_private_dir(config.state_dir() / "cluster-node")
        with (directory / "service.lock").open("a+b") as lock:
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                raise TaskError("BUSY") from None
            service = NodeService(cfg)
            listener(node_app(service), args)
        return None
    cfg = ClusterConfig.load(args.config)
    store = ClusterStore(cfg.dsn, cfg.cluster_id, policy_sha256=cfg.policy_sha256)
    if sub == "init":
        return store.initialize(cfg)
    if sub == "migrate":
        require(getattr(args, "confirm", False), "USAGE")
        return store.migrate()
    if sub == "configure":
        return store.configure(cfg, args.expected_policy_sha256)
    if sub == "scheduler":
        Scheduler(cfg, store=store).run()
        return None
    service = ClusterService(cfg, store=store)
    if sub in {"serve", "mcp"}:
        from ato.server.entrypoints import dependencies
        dependencies()
        store.ready()
        if sub == "mcp":
            import anyio
            from ato.server.mcp import run_stdio
            require(cfg.stdio_principal is not None, "INVALID_SERVER_CONFIG")
            anyio.run(run_stdio, service, cfg.principals[cfg.stdio_principal])
        else:
            from ato.server.http import create_app
            listener(create_app(service), args)
        return None
    require(cfg.stdio_principal is not None, "INVALID_SERVER_CONFIG")
    params = {key: getattr(args, key) for key in service.operations[sub][1]["properties"] if hasattr(args, key)}
    for key, rule in service.operations[sub][1]["properties"].items():
        if key in params and rule["type"] == "integer":
            require(params[key].isascii() and params[key].isdecimal() and len(params[key]) <= 19, "USAGE")
            params[key] = int(params[key])
    if "spec" in params:
        params["spec"] = strict_json(read_regular_file(params["spec"])[1])
    result = service.call(cfg.principals[cfg.stdio_principal], sub, params, origin="cli")
    if not result["ok"]:
        raise TaskError(result["error"]["code"])
    return result["data"]
