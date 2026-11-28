"""Shared CLI and authenticated REST/MCP workflow facade and discovery schema."""
from __future__ import annotations

from contextlib import ExitStack

from ato import joint_review, product
from ato.adapters.base import has_secret, secret_values
from ato.spec import TaskError, canonical_json, require, result_envelope
from ato.server.spec_schema import ALIAS, array, integer, schema, task_spec_schema, text
from ato.workflows import daemon
from ato.workflows.engine import Engine
from ato.workflows.spec import FINAL, digest, normalize

WF = {"type": "string", "pattern": "^workflow-[0-9a-f]{32}$"}
NODE = {"type": "string", "pattern": "^(?:[A-Za-z0-9][A-Za-z0-9_-]{0,127}|__final__)$"}
KEY = {"type": "string", "pattern": "^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$"}


def spec_schema():
    task = task_spec_schema(mcp=True)["properties"]
    child_id = text(128, pattern="^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$")
    child = schema({"id": child_id, "depends_on": array(child_id, 64, uniqueItems=True),
                    "worker_contract": task["worker_contract"], "reviewer": task["reviewer"],
                    "backend": {"type": "string", "enum": ["local"], "default": "local"}},
                   ("id", "depends_on", "worker_contract"))
    return schema({"schema_version": {"type": "integer", "const": 1}, "repo": ALIAS,
                   "base_ref": task["base_ref"], "parent": task["worker_contract"],
                   "reviewer": task["reviewer"], "guardrails": task["guardrails"],
                   "max_parallel": integer(1, 16), "nodes": array(child, 64, 1)},
                  ("schema_version", "repo", "base_ref", "parent", "nodes", "max_parallel"))


def operations():
    wf = {"workflow_id": WF}
    mut = {**wf, "request_id": KEY}
    desc = (" Frozen required-node DAG: 1..64 nodes, max_parallel 1..16, unique IDs, existing dependencies and no cycles; "
            "all execution timeouts explicit, child authorization inherited verbatim and permissions bounded by parent. "
            "Local backend only; remote is rejected, never silently substituted. Child completion is not parent acceptance.")
    return {
        "workflow_validate": ("control", schema({"repo": ALIAS, "spec": spec_schema()}, ("repo", "spec")), "Validate without launching workers." + desc),
        "workflow_submit": ("control", schema({"repo": ALIAS, "spec": spec_schema(), "request_id": KEY}, ("repo", "spec", "request_id")), "Persist and start an asynchronous workflow." + desc),
        "workflow_list": ("read", schema({"repo": ALIAS, "cursor": integer(0, 2**31), "limit": integer(1, 100)}), "List authorized workflows with offset pagination."),
        "workflow_status": ("read", schema(wf, ("workflow_id",)), "Read persisted parent/child state, exact products and blocking reasons."),
        "workflow_evidence": ("read", schema({**wf, "node_id": NODE,
            "section": {"type": "string", "enum": ["manifest", "history", "spec", "execution", "diff", "reviews", "trace"]},
            "cursor": integer(0, 2**63 - 1), "limit": integer(1, 20), "group_id": integer(1, 2**63 - 1),
            "member_id": NODE, "review_section": {"type": "string", "enum": ["groups", "members", "findings", "checked_items", "residual_risks", "legacy"]}},
            ("workflow_id", "node_id")), "Read one child or __final__ evidence; paginated review details retain complete findings."),
        "workflow_stop": ("control", schema(mut, ("workflow_id", "request_id")), "Persist STOP before propagation; unknown cleanup is not stopped."),
        "workflow_resume": ("control", schema({**mut, "node_id": NODE}, ("workflow_id", "request_id")), "Resume incomplete nodes under frozen timeouts. Explicitly selecting a passed/invalidated node rebuilds its subtree with new runs/worktrees and invalidates old approvals; at most 16 generations."),
        "workflow_resolve": ("control", schema({**mut, "node_id": NODE, "commit": text(64, pattern="^[0-9a-f]{40}(?:[0-9a-f]{24})?$")},
                                               ("workflow_id", "request_id", "node_id", "commit")), "Record an explicitly resolved merge commit in the retained integration worktree, then continue merging/checks."),
        "workflow_accept": ("human", schema({**mut, "node_id": NODE,
            "product_id": text(72, pattern="^product-[0-9a-f]{64}$"), "evidence": text(8192)},
            ("workflow_id", "request_id", "node_id", "product_id", "evidence")), "Record human acceptance bound to an exact node product/run. Control credentials cannot approve."),
    }


MUTATIONS = {"workflow_submit", "workflow_stop", "workflow_resume", "workflow_resolve", "workflow_accept"}


def evidence(engine, workflow, args):
    name = args["node_id"]
    node = workflow["state"]["nodes"].get(name)
    require(node is not None, "NOT_FOUND")
    section = args.get("section", "manifest")
    if section == "manifest":
        return {"workflow_id": workflow["id"], "node_id": name, **{k: v for k, v in node.items() if k != "history"}}
    if section == "history":
        cursor, limit = args.get("cursor", 0), args.get("limit", 5)
        require(type(cursor) is int and cursor >= 0 and type(limit) is int and 1 <= limit <= 20, "USAGE")
        rows = node["history"][cursor:cursor + limit]
        return {"items": rows, "next_cursor": cursor + len(rows) if cursor + len(rows) < len(node["history"]) else None}
    if section == "spec":
        return {"workflow_sha256": workflow["spec_digest"], "spec": engine._definition(workflow, name)}
    task = engine.tasks.get_task(node["task_id"])
    require(task["repo_key"] == workflow["spec"]["repo_key"] and task["repo_root"] == workflow["spec"]["repo_root"], "NOT_FOUND")
    if section == "diff":
        return product.collect_diff(task, include_patch=True)
    if section == "reviews":
        opts = {k: args[k] for k in ("cursor", "limit", "group_id", "member_id") if k in args}
        return joint_review.reviews(engine.tasks, task["id"], section=args.get("review_section", "groups"), **opts)
    if section == "trace":
        return {"events": engine.tasks.list_events(task["id"])}
    if section == "execution":
        result = engine.backend.evidence(task["id"])
        result["run_history"] = result.get("run_history", [])[-20:]
        return result
    raise TaskError("USAGE")


def summary(view):
    # Dependency manifests may be large; evidence reads retrieve one node at a time.
    return {**{k: v for k, v in view.items() if k != "origin"}, "nodes": {name: {k: v for k, v in node.items() if k not in {"manifest", "history"}}
                               for name, node in view["nodes"].items()}}


def authorized(service, principal, workflow):
    alias = service._alias(principal, workflow["spec"])
    require(alias is not None, "NOT_FOUND")
    service._repo(principal, alias)
    # Human credentials are a separate, repo-scoped authority, never the controller credential.
    require(workflow["owner"] == principal.name or "human" in principal.scopes, "NOT_FOUND")
    return alias


def call(service, tasks, principal, operation, args, origin):
    engine = Engine(tasks, child_env=service.config.worker_environment())
    repo = service._repo(principal, args["repo"]) if "repo" in args else None
    workflow = engine.store.get(args["workflow_id"]) if "workflow_id" in args else None
    alias = authorized(service, principal, workflow) if workflow else args.get("repo")
    if operation in {"workflow_validate", "workflow_submit"}:
        require(not has_secret(args["spec"], secret_values()), "INVALID_SPEC")
    if operation == "workflow_validate":
        doc = normalize(repo.root, args["spec"], alias=alias)
        result = {"valid": True, "spec_sha256": digest(doc), "repo": alias, "order": doc["order"],
                  "max_parallel": doc["max_parallel"], "base_commit": doc["base_commit"], "backend": "local"}
    elif operation == "workflow_list":
        cursor, limit = args.get("cursor", 0), args.get("limit", 20)
        rows = engine.store.list(limit=limit, offset=cursor)
        items = []
        for row in rows:
            try:
                selected_alias = authorized(service, principal, row)
            except TaskError:
                continue
            if repo and row["spec"]["repo_key"] != repo.key:
                continue
            items.append({"workflow_id": row["id"], "repo": selected_alias, "status": engine.view(row)["status"],
                          "updated_at": row["updated_at"]})
        result = {"workflows": items, "next_cursor": cursor + len(rows) if len(rows) == limit else None}
    elif operation == "workflow_status":
        result = summary(engine.status(workflow["id"]))
    elif operation == "workflow_evidence":
        result = evidence(engine, workflow, args)
    elif operation == "workflow_submit":
        # The workflow journal itself owns submit idempotency, including the crash-before-driver-start window.
        result = engine.submit(repo.root, args["spec"], key=args["request_id"], owner=principal.name,
                               alias=alias, origin=(origin, None))
        daemon.start(tasks, child_env=service.config.worker_environment())
        result = summary(result)
    else:
        identity = workflow["id"]
        command = operation.removeprefix("workflow_")
        arguments = {k: v for k, v in args.items() if k not in {"request_id", "workflow_id"}}
        if command == "accept":
            arguments["actor"] = principal.name
        with ExitStack() as held:
            def prepare():
                nonlocal apply
                apply = held.enter_context(engine.prepare_control(identity, command, **arguments))

            def effect():
                apply()
                held.close()
                view = engine.status(identity)
                daemon.start(tasks, child_env=service.config.worker_environment())
                return result_envelope(data=joint_review.public({**summary(view), "repo": alias}, workflow["spec"]))

            apply = None
            return service.journal.perform(principal.name, args["request_id"], operation,
                {k: v for k, v in args.items() if k != "request_id"}, None, effect, prepare=prepare)
    result = joint_review.public(result, workflow["spec"] if workflow else {})
    if isinstance(result, dict) and "repo" in result:
        result["repo"] = alias
    require(len(canonical_json(result)) <= 4 * 1024 * 1024, "BODY_TOO_LARGE")
    return result_envelope(data=result)
