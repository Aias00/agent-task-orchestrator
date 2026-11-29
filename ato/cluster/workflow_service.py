"""Cluster parent task submission and controls backed by PostgreSQL."""
from ato.adapters.base import has_secret, secret_values
from ato.cluster.store import digest
from ato.cluster.workflow_backend import ClusterEngine
from ato.cluster.workflow_spec import freeze
from ato.cluster.workflow_store import placement
from ato.spec import TaskError, canonical_json, require
from ato.workflows.interfaces import (child_view, evidence_operation, manifest_evidence,
                                      parent_view, submission_receipt, target)
from ato.workflows.spec import FINAL


def authorized(service, principal, parent, operation="list"):
    human = "human" in principal.scopes and service.operations[operation][0] != "control"
    require(parent["owner"] == principal.name or human, "NOT_FOUND")
    require(all(service.allowed(principal, node, parent["spec"]["repo_alias"])
                for node in parent["spec"]["bindings"]), "NOT_FOUND")


def submit(service, store, principal, operation, args, origin):
    require(not has_secret(args["spec"], secret_values()), "INVALID_SPEC")
    request = {"repo": args["repo"], "spec": args["spec"]}
    request_digest = digest(request)
    if operation == "submit":
        replay = service.store.request(principal.name, operation, args["request_id"], request)
        require(replay is None, "IDEMPOTENCY_CONFLICT")
        parent = store.find(principal.name, args["request_id"], request_digest)
        if parent:
            authorized(service, principal, parent, operation)
            return {**submission_receipt(ClusterEngine(store, service.client), parent),
                    "cluster_id": service.config.cluster_id}
    doc = freeze(service, principal, args["repo"], args["spec"])
    require(len(canonical_json(doc)) <= 4 * 1024 * 1024, "BODY_TOO_LARGE")
    if operation == "validate":
        return {"valid": True, "role": "parent", "backend": "cluster", "repo": args["repo"],
                "spec_sha256": digest(doc), "order": doc["order"], "max_parallel": doc["max_parallel"],
                "base_commit": doc["base_commit"], "bindings": {node: {"repo": args["repo"]} for node in doc["bindings"]},
                "capabilities": doc["capabilities"]}
    row = store.create(doc, owner=principal.name, key=args["request_id"], request_digest=request_digest,
                       origin=(origin, None))
    return {**submission_receipt(ClusterEngine(store, service.client), row),
            "cluster_id": service.config.cluster_id}


def read_child(engine, parent, name, operation, args):
    if operation in {"manifest", "history", "spec"}:
        return manifest_evidence(engine, parent, name, args)
    node = parent["state"]["nodes"][name]
    if not node.get("manifest"):
        if operation == "inbox":
            return {"requests": [], "count": 0}
        raise TaskError("NOT_FOUND", parent["id"])
    return engine.backend.rpc(parent, name, "workflow_evidence", {"operation": operation, "arguments": args}, read=True)


def _attach_history(engine, parent, name, args, result):
    if args.get("check_history") and (result.get("execution") or {}).get("run_id"):
        try:
            execution = read_child(engine, parent, name, "execution", {"check_history": True})
            result["check_history"] = execution.get("check_history", [])
        except TaskError as exc:
            result["remote_error"] = exc.code


def call(service, store, principal, parent, operation, args):
    authorized(service, principal, parent, operation)
    engine = ClusterEngine(store, service.client)
    name = target(parent, operation, args)
    if operation == "status":
        view = engine.status(parent["id"], name=name)
        if name is not None:
            result = child_view(engine, parent, view, name)
            _attach_history(engine, parent, name, args, result)
            return {**result, "cluster_id": service.config.cluster_id}
        cursor, limit = args.get("command_cursor", 0), args.get("command_limit", 20)
        commands = store.commands(parent["id"], cursor, limit + 1)
        result = parent_view(engine, parent, view)
        _attach_history(engine, parent, FINAL, args, result["final_acceptance"])
        return {**result, "cluster_id": service.config.cluster_id,
                "commands": commands[:limit], "control_epoch": parent["control_epoch"],
                "lease": {"owner_id": parent["lease_owner"], "fence": parent["fence"],
                          "expires_at": parent["lease_until"]},
                "next_command_cursor": commands[limit - 1]["seq"] if len(commands) > limit else None}
    if operation == "inbox":
        names = [name] if name is not None else [*parent["spec"]["order"], FINAL]
        requests, unavailable = [], []
        for child in names:
            try:
                requests.extend(read_child(engine, parent, child, "inbox", {})["requests"])
            except TaskError as exc:
                if exc.code != "NODE_UNAVAILABLE":
                    raise
                unavailable.append({"task_id": parent["state"]["nodes"][child]["task_id"],
                                    "execution_node_id": placement(parent, child), "error": exc.code})
        cursor, limit = args.get("cursor", 0), args.get("limit", 100)
        return {"task_id": args["task_id"], "requests": requests[cursor:cursor + limit], "count": len(requests),
                "unavailable": unavailable, "next_cursor": cursor + limit if cursor + limit < len(requests) else None}
    if operation in {"evidence", "diff", "reviews", "trace"}:
        if name is None:
            return parent_view(engine, parent, engine.status(parent["id"]))
        section, options = evidence_operation(operation, args)
        return read_child(engine, parent, name, section, options)
    require(operation in {"stop", "resume", "accept", "resolve", "answer"},
            "TASK_CONTROL_UNSUPPORTED", parent["id"])
    request = {k: v for k, v in args.items() if k != "request_id"}
    if operation == "accept":
        require({"product_id", "run_id", "generation", "input_sha256", "evidence"} <= request.keys(),
                "USAGE", parent["id"])
    command = {k: v for k, v in request.items() if k not in {"task_id", "child_task_id"}}
    if name is not None:
        command["node_id"] = name
    return store.enqueue(principal.name, operation, args["request_id"], request, parent["id"], command)


def list_tasks(service, store, principal, args):
    engine = ClusterEngine(store, service.client)
    parent_id = args.get("parent_task_id")
    if parent_id:
        row = store.get(parent_id)
        authorized(service, principal, row)
        ids = sorted(child["task_id"] for child in row["state"]["nodes"].values())
    cursor, limit = args.get("cursor", ""), args.get("limit", 100)
    items = []
    parent_cache = {}
    while len(items) <= limit:
        batch = ([{"task_id": task_id} for task_id in ids if task_id > cursor] if parent_id else
                 store.identities(cursor=cursor, limit=100))
        if not batch:
            break
        for item in batch:
            task_id = item["task_id"]
            task, parent = store.resolve(task_id)
            if task:
                if not service.allowed(principal, task["node_id"], task["repo"]):
                    continue
                result = service._summary(task)
            elif not parent:
                continue
            else:
                identity = parent["id"]
                if identity not in parent_cache:
                    try:
                        authorized(service, principal, parent)
                    except TaskError as exc:
                        if exc.code != "NOT_FOUND":
                            raise
                        parent_cache[identity] = None
                    else:
                        parent_cache[identity] = engine.view(parent)
                view = parent_cache[identity]
                if view is None:
                    continue
                if task_id == identity:
                    result = {"task_id": task_id, "role": "parent", "backend": "cluster",
                              "repo": parent["spec"]["repo_alias"], "status": view["status"],
                              "reason": view["reason"], "updated_at": parent["updated_at"]}
                else:
                    name = next(key for key, child in parent["state"]["nodes"].items()
                                if child["task_id"] == task_id)
                    result = child_view(engine, parent, view, name)
            if ("node" in args and result.get("execution_node_id") != args["node"]
                    or "repo" in args and result["repo"] != args["repo"]):
                continue
            items.append({**result, "cluster_id": service.config.cluster_id})
            if len(items) > limit:
                break
        cursor = batch[-1]["task_id"]
    return {"tasks": items[:limit], "next_cursor": items[limit - 1]["task_id"] if len(items) > limit else None}
