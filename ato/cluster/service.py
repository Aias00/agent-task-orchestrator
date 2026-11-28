"""Shared CLI/REST/MCP facade. Cluster task IDs never resolve through local SQLite."""
from __future__ import annotations

import copy
from datetime import datetime

from ato.cluster.store import ClusterStore
from ato.cluster.transport import NodeClient
from ato.server.service import OPERATIONS, MCP_OPERATIONS, MUTATIONS, validate_arguments
from ato.server.spec_schema import ALIAS, integer, schema, require_mcp_timeouts
from ato.spec import COMMIT_RE, TaskError, canonical_json, require, result_envelope

# Keep single-task shapes separate; cluster workflow manifests are wired below.
# Local SQLite workflow handlers are never invoked by a cluster controller.
CLUSTER_OPERATIONS = copy.deepcopy({k: v for k, v in OPERATIONS.items() if not k.startswith("workflow_")})
CLUSTER_MCP_OPERATIONS = copy.deepcopy({k: v for k, v in MCP_OPERATIONS.items() if not k.startswith("workflow_")})
for manifest in (CLUSTER_OPERATIONS, CLUSTER_MCP_OPERATIONS):
    for operation in ("validate", "submit"):
        scope, shape, description = manifest[operation]
        shape["properties"]["node"] = ALIAS
        shape["required"].append("node")
        shape["properties"]["spec"]["properties"]["base_ref"] = {
            "type": "string", "pattern": "^(?:[0-9a-f]{40}|[0-9a-f]{64})$",
            "description": "Full fixed commit already present on the selected node; symbolic refs and fetch URLs are rejected."}
        manifest[operation] = (scope, shape, description + " Cluster mode requires an explicit node and fixed base commit.")
    manifest["accept"] = ("human", schema({
        "task_id": OPERATIONS["status"][1]["properties"]["task_id"],
        "request_id": OPERATIONS["answer"][1]["properties"]["request_id"],
        "evidence": {"type": "string", "minLength": 1, "maxLength": 8192}}, ("task_id", "request_id")),
        "Record explicit human acceptance against the current completed product; requires separate human authority.")
    manifest["nodes"] = ("read", schema(), "Discover allowed nodes, capacity reservations, heartbeat and actual adapter capabilities.")
    manifest["list"][1]["properties"].update(node=ALIAS, cursor={"type": "string", "maxLength": 37}, limit=integer(1, 100))
    manifest["inbox"][1]["properties"].update(cursor=integer(0, 2**63-1), limit=integer(1, 100))
    manifest["status"][1]["properties"].update(command_cursor=integer(0, 2**63-1), command_limit=integer(1, 100))
    manifest["status"] = ("read", manifest["status"][1],
        "Read shared logical status, last node snapshot, lease, remote IDs and paginated command receipts. check_history requests fresh node checks; observation timestamps are not liveness proof.")
    manifest["artifact"] = ("read", schema({"task_id": OPERATIONS["status"][1]["properties"]["task_id"]}, ("task_id",)),
                            "Export an idle task's complete binary patch and verifiable manifest without changing the branch/index.")
    manifest["artifact_read"] = ("read", schema({
        "task_id": OPERATIONS["status"][1]["properties"]["task_id"],
        "artifact_id": {"type": "string", "pattern": "^[0-9a-f]{64}$"},
        "offset": integer(0, 4 * 1024 * 1024)}, ("task_id", "artifact_id")),
        "Read a bounded base64 artifact chunk. Verify manifest, chunk and full patch SHA-256; follow next_offset.")


from ato.cluster.workflow_service import manifests as workflow_manifests
for manifest in (CLUSTER_OPERATIONS, CLUSTER_MCP_OPERATIONS):
    manifest.update(workflow_manifests())


def public(value):
    if isinstance(value, datetime):
        return value.isoformat()
    if isinstance(value, dict):
        return {k: public(v) for k, v in value.items()}
    if isinstance(value, (list, tuple)):
        return [public(v) for v in value]
    return value


class ClusterService:
    mutations = (MUTATIONS & CLUSTER_OPERATIONS.keys()) | {"accept", "workflow_answer"}
    async_operations = {"submit", "resume", "workflow_submit", "workflow_resume", "workflow_stop", "workflow_resolve", "workflow_accept", "workflow_answer"}
    operations = CLUSTER_OPERATIONS
    mcp_operations = CLUSTER_MCP_OPERATIONS

    def __init__(self, config, *, store=None, client=None):
        self.config = config
        self.store = store or ClusterStore(config.dsn, config.cluster_id, policy_sha256=config.policy_sha256)
        self.client = client or NodeClient(config)

    def allowed(self, principal, node, repo):
        return repo in self.config.grants.get(principal.name, {}).get(node, [])

    def _task(self, principal, task_id):
        task = self.store.get(task_id)
        require(self.allowed(principal, task["node_id"], task["repo"]), "NOT_FOUND")
        return task

    def call(self, principal, operation, arguments, *, origin):
        try:
            require(origin in {"api", "mcp", "cli"} and self.config.principals.get(principal.name) == principal, "FORBIDDEN")
            args = validate_arguments(operation, arguments, operations=self.operations)
            require(self.operations[operation][0] in principal.scopes, "FORBIDDEN")
            require(len(canonical_json(args)) <= self.config.max_body_bytes, "BODY_TOO_LARGE")
            if operation.startswith("workflow_"):
                from ato.cluster.workflow_service import call
                from ato import joint_review
                data = joint_review.public(public(call(self, principal, operation, args, origin)), {})
                require(len(canonical_json(data)) <= 8 * 1024 * 1024, "BODY_TOO_LARGE")
                return result_envelope(data=data)
            task = self._task(principal, args["task_id"]) if "task_id" in args else None
            if operation in {"submit", "validate"}:
                require(self.allowed(principal, args["node"], args["repo"]), "NOT_FOUND")
            if operation in self.mutations:
                request = {k: v for k, v in args.items() if k != "request_id"}
                replay = self.store.request(principal.name, operation, args["request_id"], request)
                if replay is not None:
                    return result_envelope(data=replay)
                frozen = None
                if operation == "submit":
                    frozen = self._validate(args, origin)
                if operation == "answer":
                    require(args["answer"].strip() and len(args["answer"].encode()) <= 8192, "USAGE")
                data = self.store.admit(principal.name, operation, args["request_id"], request, frozen=frozen)
            elif operation == "validate":
                frozen = self._validate(args, origin)
                data = {**frozen["preview"], "valid": True, "node_id": args["node"], "cluster_id": self.config.cluster_id}
            else:
                data = self._read(principal, operation, args, task)
            require(len(canonical_json(public(data))) <= 8 * 1024 * 1024, "BODY_TOO_LARGE")
            return result_envelope(data=public(data))
        except TaskError as exc:
            detail = str(exc) if exc.code == "MCP_REVIEWER_TIMEOUT_REQUIRED" else None
            return result_envelope(error=TaskError(exc.code, detail=detail))
        except Exception:
            return result_envelope(error=TaskError("INTERNAL_ERROR"))

    def _validate(self, args, origin):
        self.store.ready()  # DB unavailable: do not even request new node admission.
        if origin == "mcp":
            require_mcp_timeouts(args["spec"])
        require(isinstance(args["spec"].get("base_ref"), str)
                and COMMIT_RE.fullmatch(args["spec"]["base_ref"]), "INVALID_SPEC")
        return self.client.call(args["node"], "validate", {"repo": args["repo"], "spec": args["spec"]})

    def _summary(self, task):
        return {"task_id": task["task_id"], "cluster_id": self.config.cluster_id, "node_id": task["node_id"],
                "repo": task["repo"], "base_commit": task["base_commit"], "spec_sha256": task["spec_sha256"],
                "status": task["status"], "desired": task["desired"], "control_version": task["control_version"],
                "lease": {"owner_id": task["owner_id"], "epoch": task["epoch"], "expires_at": task["lease_until"]},
                "remote": {"local_task_id": task["local_task_id"], "run_id": (task["snapshot"] or {}).get("execution", {}).get("run_id")},
                "capacity_reserved": task["reserved"], "observed_at": task["observed_at"],
                "updated_at": task["updated_at"], "control_error": task["error"]}

    def _read(self, principal, operation, args, task):
        if operation == "repositories":
            self.store.ready()
            return {"repositories": [{"alias": alias, "nodes": sorted(n for n, repos in self.config.grants[principal.name].items() if alias in repos)}
                                     for alias in sorted(principal.repositories)]}
        if operation == "nodes":
            return {"nodes": [{**row, "repositories": self.config.grants[principal.name][row["node_id"]]}
                              for row in self.store.nodes() if row["node_id"] in self.config.grants[principal.name]]}
        if operation == "list":
            rows = self.store.tasks(cursor=args.get("cursor", ""), limit=args.get("limit", 100))
            selected = [t for t in rows if self.allowed(principal, t["node_id"], t["repo"])
                        and ("node" not in args or t["node_id"] == args["node"])
                        and ("repo" not in args or t["repo"] == args["repo"])]
            # Cursor is the scanned boundary even when this principal sees no row in a page.
            return {"tasks": [self._summary(t) for t in selected],
                    "next_cursor": rows[-1]["task_id"] if len(rows) == args.get("limit", 100) else None}
        if operation == "status":
            commands = self.store.command_history(task["task_id"], cursor=args.get("command_cursor", 0),
                                                  limit=args.get("command_limit", 20))
            snapshot = task["snapshot"]
            remote_error = None
            snapshot_source = "shared"
            if args.get("check_history"):
                try:
                    snapshot = self.client.call(task["node_id"], "evidence", {"task_id": task["task_id"], "operation": "status",
                                                 "arguments": {"check_history": True}})
                    snapshot_source = "node_read"
                except TaskError as exc:
                    remote_error = exc.code
            return {**self._summary(task), "snapshot": snapshot, "snapshot_source": snapshot_source, "remote_error": remote_error,
                    "commands": commands, "next_command_cursor": commands[-1]["seq"] if len(commands) == args.get("command_limit", 20) else None,
                    "observation_note": "Snapshot is the last observation, not proof of current connectivity or process exit."}
        return self.client.call(task["node_id"], "evidence", {"task_id": task["task_id"], "operation": operation,
                                "arguments": {k: v for k, v in args.items() if k != "task_id"}})

    def health(self):
        return self.store.ready()
