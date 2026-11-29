"""Shared CLI/REST/MCP facade. Cluster task IDs never resolve through local SQLite."""
from __future__ import annotations

import copy
from datetime import datetime
import time

from ato.cluster.store import ClusterStore
from ato.cluster.transport import NodeClient
from ato import joint_review, task_material, task_status
from ato.cluster import workflow_service
from ato.cluster.workflow_store import PgWorkflowStore
from ato.task_arguments import ACCEPTANCE, OPERATIONS, MCP_OPERATIONS, MUTATIONS, validate_arguments
from ato.task_contract import ALIAS, integer, is_parent_spec, schema, submission_schema
from ato.workflows import collaboration
from ato.workflows.interfaces import evidence_operation
from ato import runtime_control, runtime_usage
from ato.cluster import SCHEMA_VERSION
from ato.spec import COMMIT_RE, EXECUTION_POLICY, NODE_OBSERVATION_ERRORS, TaskError, canonical_json, require, result_envelope

CLUSTER_OPERATIONS = copy.deepcopy(OPERATIONS)
CLUSTER_MCP_OPERATIONS = copy.deepcopy(MCP_OPERATIONS)
for manifest in (CLUSTER_OPERATIONS, CLUSTER_MCP_OPERATIONS):
    for operation in ("validate", "submit"):
        scope, shape, description = manifest[operation]
        shape["properties"].update(node=ALIAS, spec=submission_schema(cluster=True))
        shape["oneOf"] = [
            {"required": ["node"], "properties": {"spec": shape["properties"]["spec"]["oneOf"][0]}},
            {"not": {"required": ["node"]}, "properties": {"spec": shape["properties"]["spec"]["oneOf"][1]}},
        ]
        manifest[operation] = (scope, shape, description +
            " Standalone tasks require node. Parent placement is explicit inside the spec. Both require a fixed commit.")
    manifest["nodes"] = ("read", schema(), "Discover allowed nodes, capacity reservations, heartbeat and actual adapter capabilities.")
    manifest["list"][1]["properties"]["node"] = ALIAS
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



def public(value):
    if isinstance(value, datetime):
        return value.isoformat()
    if isinstance(value, dict):
        return {k: ("[host-path]" if isinstance(v, str) and v.startswith("/")
                    and k in {"repo", "root", "key", "repo_root", "repo_key", "worktree_path", "worktree",
                              "previous_worktree", "cwd"}
                    else public(v)) for k, v in value.items()}
    if isinstance(value, (list, tuple)):
        return [public(v) for v in value]
    return value


def node_observation(health, observed, *, remote_error=None):
    """Qualify node-authored samples using the controller's own reachability evidence."""
    sample = (observed.get("watchdog") or {}).get("observation") or {}
    unreachable = remote_error in NODE_OBSERVATION_ERRORS or not health.get("ready")
    heartbeat = health.get("heartbeat")
    # A persisted snapshot may outlive the Observer or the entire node service.
    freshness = max(180, 3 * ((sample.get("last_sample") or {}).get("interval_seconds") or 60))
    sampled = sample.get("sampled_at")
    fresh = isinstance(sampled, (int, float)) and 0 <= time.time() - sampled <= freshness
    observer_heartbeat = sample.get("observer_heartbeat")
    observer_fresh = isinstance(observer_heartbeat, (int, float)) and (
        0 <= time.time() - observer_heartbeat <= sample.get("heartbeat_fresh_seconds", 15))
    current = bool(sample.get("current") and fresh and observer_fresh and not unreachable)
    state = "node_unreachable" if unreachable else "observer_unavailable" if not observer_fresh else "unknown"
    if not unreachable and sample.get("state") == "observer_unavailable":
        state = "observer_unavailable"
    if current or (sample.get("state") == "exited" and (sample.get("last_sample") or {}).get("execution_verified")
                   and fresh and not unreachable):
        state = sample["state"]
    return {**sample, "state": state, "current": current, "node_id": health.get("node_id"),
            "node_heartbeat": heartbeat, "node_observed_at": observed.get("node_observed_at", observed.get("observed_at")),
            "transport_error": remote_error}


class ClusterService:
    mutations = MUTATIONS
    operations = CLUSTER_OPERATIONS
    mcp_operations = CLUSTER_MCP_OPERATIONS

    def __init__(self, config, *, store=None, client=None):
        self.config = config
        self.runtime = runtime_control.identity("cluster_service", SCHEMA_VERSION)
        self.store = store or ClusterStore(config.dsn, config.cluster_id, policy_sha256=config.policy_sha256)
        self.client = client or NodeClient(config)

    def allowed(self, principal, node, repo):
        return repo in self.config.grants.get(principal.name, {}).get(node, [])

    def call(self, principal, operation, arguments, *, origin):
        try:
            require(origin in {"api", "mcp", "cli"} and self.config.principals.get(principal.name) == principal, "FORBIDDEN")
            args = validate_arguments(operation, arguments, operations=self.operations)
            require(self.operations[operation][0] in principal.scopes, "FORBIDDEN")
            require(len(canonical_json(args)) <= self.config.max_body_bytes, "BODY_TOO_LARGE")
            if operation == "runtime_status":
                return result_envelope(data=self._public({**self.store.runtime_report(), "service": self.runtime}))
            if operation == "runtime_drain":
                return result_envelope(data=self._public(self.store.set_drain(principal.name, args)))
            parents = PgWorkflowStore(self.store)
            if operation in {"submit", "validate"} and is_parent_spec(args["spec"]):
                require("node" not in args, "INVALID_SPEC")
                data = workflow_service.submit(self, parents, principal, operation, args, origin)
                return result_envelope(data=self._public(data, redact=True))
            if operation == "list":
                return result_envelope(data=self._public(workflow_service.list_tasks(self, parents, principal, args)))
            task, parent = parents.resolve(args["task_id"]) if "task_id" in args else (None, None)
            if parent:
                data = workflow_service.call(self, parents, principal, parent, operation, args, origin=origin)
                return result_envelope(data=self._public(data, redact=operation not in {"input_add", "input_list"}))
            require("child_task_id" not in args, "USAGE")
            if "task_id" in args:
                require(task and self.allowed(principal, task["node_id"], task["repo"]), "NOT_FOUND")
            if operation in {"submit", "validate"}:
                require("node" in args, "USAGE")
                require(self.allowed(principal, args["node"], args["repo"]), "NOT_FOUND")
            require(operation != "resolve", "TASK_CONTROL_UNSUPPORTED", args.get("task_id"))
            if operation == "accept":
                require(not ACCEPTANCE.keys() & args.keys(), "USAGE")
            if operation == "input_add":
                data = self.store.add_material(principal.name, args, origin, protected_env=self.config.token_envs)
            elif operation == "input_list":
                data = task_material.page(self.store.material(task["task_id"]), args)
            elif operation in collaboration.OPERATIONS:
                raise TaskError("TASK_CONTROL_UNSUPPORTED", args["task_id"])
            elif operation in self.mutations:
                request = {k: v for k, v in args.items() if k != "request_id"}
                replay = self.store.request(principal.name, operation, args["request_id"], request)
                if replay is not None:
                    return result_envelope(data=self._public(replay))
                frozen = None
                if operation == "submit":
                    frozen = self._validate(args)
                if operation == "answer":
                    require(args["answer"].strip() and len(args["answer"].encode()) <= 8192, "USAGE")
                data = self.store.admit(principal.name, operation, args["request_id"], request, frozen=frozen)
            elif operation == "validate":
                frozen = self._validate(args)
                data = {**frozen["preview"], "valid": True, "node_id": args["node"], "cluster_id": self.config.cluster_id}
            else:
                data = self._read(principal, operation, args, task)
            return result_envelope(data=self._public(data))
        except TaskError as exc:
            return result_envelope(error=TaskError(exc.code, task_id=exc.task_id))
        except Exception:
            return result_envelope(error=TaskError("INTERNAL_ERROR"))

    def _public(self, data, *, redact=False):
        data = public(data)
        clean = joint_review.public(data, {}) if redact else data
        require(len(canonical_json(clean)) <= 8 * 1024 * 1024, "BODY_TOO_LARGE")
        return clean

    def _validate(self, args):
        self.store.ready()  # DB unavailable: do not even request new node admission.
        require(isinstance(args["spec"].get("base_ref"), str)
                and COMMIT_RE.fullmatch(args["spec"]["base_ref"]), "INVALID_SPEC")
        frozen = self.client.call(args["node"], "validate", {"repo": args["repo"], "spec": args["spec"]})
        require(frozen["preview"].get("execution_policy") == EXECUTION_POLICY["execution_policy"],
                "RUNTIME_HANDOVER_INCOMPATIBLE")
        if (args["spec"].get("worker_contract") or {}).get("commit_on_completion") is True:
            require(frozen["document"]["worker_contract"].get("commit_on_completion") is True,
                    "UNSUPPORTED_CAPABILITY")
        return frozen

    def _summary(self, task):
        return {"task_id": task["task_id"], "cluster_id": self.config.cluster_id, "node_id": task["node_id"],
                "role": "standalone", "backend": "cluster", "parent_task_id": None,
                "execution_node_id": task["node_id"],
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
        if operation == "evidence":
            section, options = evidence_operation(operation, args)
            if section in {"manifest", "execution"}:
                section = "status"
                options = {**options, "check_history": args.get("check_history", False)}
            if section in runtime_usage.SECTIONS:
                return self.client.call(task["node_id"], "evidence", {
                    "task_id": task["task_id"], "operation": "evidence",
                    "arguments": {**{k: v for k, v in options.items() if k != "task_id"}, "section": section},
                })
            require(section in {"status", "diff", "trace", "reviews"}, "TASK_CONTROL_UNSUPPORTED", task["task_id"])
            return self._read(principal, section, options, task)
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
            shared = self._summary(task)
            latest = len(self.store.material(task["task_id"]))
            inputs = task_status.input_view((snapshot or {}).get("input"), latest)
            observed = snapshot or {}
            persisted = task["snapshot"] or {}
            cause = remote_error or task["error"] or persisted.get("reason") or observed.get("reason")
            explanation = task_status.explain(
                {**observed, **shared, "reason": cause,
                 "input": inputs, "stop_requested": task["desired"] == "stop",
                 "authority_confirmed_idle": not task["reserved"] and not task["error"],
                 "publication_sealed": bool(task.get("input_publish_run"))},
                source="execution_node" if snapshot_source == "node_read" else "cluster_authority",
                at=observed.get("updated_at") if snapshot_source == "node_read" else task["observed_at"],
                current_execution=snapshot_source == "node_read")
            health = self.store.node_health(task["node_id"])
            observation = node_observation(health, observed, remote_error=remote_error or task["error"])
            return {**shared, "input": inputs, "explanation": explanation, "observation": observation,
                    "runtime_evidence": runtime_usage.rebind(observed.get("runtime_evidence"), task["task_id"]),
                    "recovery": observed.get("recovery"),
                    "snapshot": snapshot, "snapshot_source": snapshot_source, "remote_error": remote_error,
                    "commands": commands, "next_command_cursor": commands[-1]["seq"] if len(commands) == args.get("command_limit", 20) else None,
                    "observation_note": "Snapshot is the last observation, not proof of current connectivity or process exit."}
        return self.client.call(task["node_id"], "evidence", {"task_id": task["task_id"], "operation": operation,
                                "arguments": {k: v for k, v in args.items() if k != "task_id"}})

    def health(self):
        return self.store.ready()
