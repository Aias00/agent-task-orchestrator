"""Python reference for the Go matrix tests. Input and state are synthetic."""
from contextlib import redirect_stdout
import hashlib
from io import StringIO
import json
import os
from pathlib import Path
import sys

from ato import __version__
from ato.cli import main as cli
from ato.cluster.service import CLUSTER_OPERATIONS, ClusterService
from ato.server.config import Principal, ServerConfig
from ato.server.http import http_status, openapi
from ato.server.service import MCP_OPERATIONS, Service


def project(reply):
    return {
        "status": http_status(reply),
        "schema_version": reply["schema_version"],
        "code": reply["error"]["code"] if reply["error"] else "",
    }


def main():
    case = json.load(sys.stdin)
    operation = case["operation"]
    if operation == "version":
        stdout = StringIO()
        with redirect_stdout(stdout):
            try:
                cli(["--version"])
            except SystemExit as exc:
                if exc.code != 0:
                    raise
        return {"display": stdout.getvalue().strip(), "version": __version__,
                "created_state": bool(list(Path(os.environ["ATO_HOME"]).iterdir()))}
    token = "synthetic-matrix-token"
    expected_scope = case.get("scope", "")
    principal = Principal("fixture", frozenset({"demo"}), frozenset({expected_scope}))
    denied = Principal("denied", principal.repositories, frozenset())
    config = ServerConfig({"demo": object()}, {p.name: p for p in (principal, denied)},
                          {principal.name: hashlib.sha256(token.encode()).digest()}, frozenset())
    database = Path(os.environ["ATO_HOME"]) / "probe.db"
    # Never instantiate the real controller DB or HTTP node client here.
    service = ClusterService(config, store=object(), client=object()) if case["cluster"] else Service(config, database)
    if operation == "openapi":
        document = openapi(CLUSTER_OPERATIONS)
        return {"version": document["openapi"], "has_security": bool(document["security"]),
                "has_operation": document["paths"]["/api/v1/tasks"]["get"]["operationId"] == "list"}
    if operation == "mcp.tools_list":
        return {"status_required": MCP_OPERATIONS["status"][1]["required"]}
    if operation == "authority":
        # A non-existent operation is rejected by Python's cluster service.
        return project(service.call(principal, case["arguments"]["operation"], {}, origin="cli"))

    args = case["arguments"]
    rejected = project(service.call(denied, operation, args, origin="api"))
    if database.exists():
        raise AssertionError("scope denial opened the task DB")
    result = {"scope_denied": rejected}
    if case["allowed_case"]:
        reply = service.call(principal, operation, args, origin="api")
        result["allowed"] = project(reply)
        if operation == "repositories":
            result["projection"] = reply["data"]["repositories"]
        elif operation == "list":
            result["projection"] = reply["data"]["tasks"]
        elif operation == "runtime_status":
            result["projection"] = reply["data"]["maintenance"]["draining"]
        elif operation == "runtime_drain":
            result["projection"] = reply["data"]["draining"]
        if operation == "runtime_drain":
            reopened = Service(config, database)
            replay = reopened.call(principal, operation, args, origin="api")
            report = reopened.call(principal, "runtime_status", {}, origin="api")
            conflict = reopened.call(principal, operation, {**args, "mode": "open"}, origin="api")
            result["drain"] = {"replay": replay == reply, "persisted": report["data"]["maintenance"]["draining"],
                               "conflict": project(conflict)}
    return result


if __name__ == "__main__":
    print(json.dumps(main()))
