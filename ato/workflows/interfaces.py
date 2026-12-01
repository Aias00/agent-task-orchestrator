"""Task projections and evidence for the internal DAG engine."""
from ato import runtime_usage, executor, joint_review, product, task_material, task_status
from ato.evidence import trace
from ato.projections import diff_metadata, inbox_row
from ato.spec import EXECUTION_POLICY, NODE_OBSERVATION_ERRORS, TaskError, require, require_id
from ato.task_arguments import ACCEPTANCE
from ato.workflows.spec import FINAL, digest
from ato.workflows import collaboration, conflict_notice, conflict_repair


def select_child(parent, task_id=None):
    if task_id is not None:
        require_id(task_id, "task")
        for name, node in parent["state"]["nodes"].items():
            if node["task_id"] == task_id:
                return name
        raise TaskError("NOT_FOUND", parent["id"])
    return FINAL


def observed_status(node):
    if (node.get("execution") or {}).get("state") == "unknown":
        return "unknown"
    return "blocked" if node.get("artifact_current") is False else node["state"]


def child_view(engine, parent, view, name):
    node = view["nodes"][name]
    dependencies = [{"task_id": view["nodes"][dep]["task_id"],
                     "child_key": dep, "status": observed_status(view["nodes"][dep])}
                    for dep in engine._dependencies(parent, name)]
    spec = parent["spec"]
    site = integration = "local"
    if view["backend"] == "cluster":
        from ato.cluster.workflow_store import placement
        site = placement(parent, name)
        integration = placement(parent, name, integration=True)
    out = {k: v for k, v in node.items() if k not in {"manifest", "history", "state", "replace", "task_inputs", "conflict_repairs"}}
    repair = conflict_repair.visible(parent, node)
    if repair:
        out["conflict_repair"] = repair
    out.update(role="final_acceptance" if name == FINAL else "child", child_key=name,
               parent_task_id=parent["id"], parent_status=view["status"], backend=view["backend"],
               repo=spec.get("repo_alias", spec["repo_root"]), status=observed_status(node),
               execution_node_id=site, integration_node_id=integration, dependencies=dependencies,
               input_sha256=digest(node["manifest"]) if node.get("manifest") else None,
               updated_at=parent["updated_at"])
    if "blocked_by" in out:
        out["blocked_by"] = [view["nodes"][dep]["task_id"] for dep in node["blocked_by"]]
    observed = node.get("execution")
    if observed and observed["state"] == "unknown":
        out["error"] = observed.get("error")
    elif node.get("artifact_current") is False:
        out["error"] = node.get("error") or "PRODUCT_CHANGED"
    observed = observed or {}
    for field in ("reviewer_configured", "authentication_evidence", "criterion_evidence", "review", "pending", "runtime_evidence", "recovery"):
        if field in observed:
            out[field] = observed[field]
    if "watchdog" in observed:
        out["observation"] = observed["watchdog"]["observation"]
    if observed.get("error") in NODE_OBSERVATION_ERRORS:
        out["observation"] = {"state": "node_unreachable", "current": False,
                              "sampled_at": None, "transport_error": observed["error"]}
    capability = collaboration.FINAL_VERIFIER if name == FINAL else task_material.CAPABILITY
    out["input"] = task_status.input_view(observed.get("input"), len(collaboration.records(parent, name)),
                                         capability=capability)
    if parent["stop_requested"]:
        out["stop_requested"] = True
    out["explanation"] = task_status.explain(
        out, source="execution_node" if observed else "dag_checkpoint",
        at=observed.get("observed_at") or parent["updated_at"],
        current_execution=bool(observed and observed["state"] != "unknown"))
    if out["status"] == "waiting_input":
        out["next_step"] = f"Read the inbox for task {node['task_id']}; answer before resuming through parent task {parent['id']}."
    elif out["status"] == "awaiting_acceptance":
        out["next_step"] = f"Record acceptance for task {node['task_id']} using its product, run, generation and input digest."
    elif out["status"] == "integration_conflict":
        if (repair or {}).get("reason") == conflict_repair.CLEANUP_UNKNOWN:
            out["next_step"] = "Inspect the unverified repair process before resolving the conflict."
        elif (repair or {}).get("state") in {"running", "ready"}:
            out["next_step"] = "The host is processing this conflict."
        else:
            out["next_step"] = f"Record the resolved integration commit for task {node['task_id']} under parent task {parent['id']}."
    elif out["status"] in {"blocked", "stopped", "invalidated"}:
        out["next_step"] = f"Inspect evidence for task {node['task_id']} before resuming under parent task {parent['id']}."
    return out


def parent_view(engine, parent, view):
    result = {k: v for k, v in view.items() if k not in {"nodes", "origin", "notification", "cluster_mirror", "task_inputs", "receipt_outbox"}}
    result.update(EXECUTION_POLICY)
    notices = conflict_notice.history(parent)
    if notices:
        result["parent_exception_delivery"] = notices
    result.update(task_id=parent["id"], parent_task_id=None, role="parent", repo=parent["spec"].get("repo_alias", view["repo"]),
                  children=[child_view(engine, parent, view, name) for name in parent["spec"]["order"]],
                  final_acceptance=child_view(engine, parent, view, FINAL))
    result["runtime_evidence"] = runtime_usage.parent_report(result["children"], result["final_acceptance"])
    result["input"] = task_status.input_view(None, len(collaboration.records(parent, None)),
                                            capability=collaboration.CONTROLLER)
    result["explanation"] = task_status.explain(result, source="dag_checkpoint", at=parent["updated_at"],
                                                 current_execution=False)
    if view["status"] == "waiting_input":
        result["next_step"] = f"Inspect the inbox and children of task {parent['id']}."
    for key in ("integration_node_id", "final_node_id"):
        if key in parent["spec"]:
            result[key] = parent["spec"][key]
    return result


def submission_receipt(engine, parent):
    view = engine.view(parent)

    def identity(name):
        child = child_view(engine, parent, view, name)
        fields = ("task_id", "role", "parent_task_id", "child_key", "execution_node_id")
        return {key: child[key] for key in fields}

    return {"task_id": parent["id"], "role": "parent", "backend": view["backend"],
            "dispatch": "pending", "repo": parent["spec"].get("repo_alias", view["repo"]),
            "base_commit": view["base_commit"], "spec_sha256": view["spec_sha256"],
            "children": [identity(name) for name in parent["spec"]["order"]],
            "final_acceptance": identity(FINAL)}


def target(parent, operation, args):
    """Resolve an addressed child or an explicit selector within this parent."""
    child_id = args.get("child_task_id")
    if args["task_id"] != parent["id"]:
        require(child_id is None, "USAGE", parent["id"])
        child_id = args["task_id"]
    if operation == "stop":
        require(child_id is None, "PARENT_TASK_CONTROL", parent["id"])
    if operation in {"answer", "recover"} and child_id is None:
        raise TaskError("PARENT_TASK_CONTROL", parent["id"], "Select the task that owns the question.")
    if operation in {"status", "resume", "inbox", "stop"} or (
            operation == "evidence" and args.get("section", "manifest") in {"manifest", "runtime", "usage", "incidents"}):
        if child_id is None:
            return None
    return select_child(parent, child_id)


_CONTROL_FIELDS = {
    "stop": (),
    "resume": (),
    "recover": ("run_id", "recovery_token", "evidence_sha256"),
    "accept": (*ACCEPTANCE, "evidence"),
    "resolve": ("commit",),
    "answer": ("question_id", "answer"),
}
PARENT_CONTROLS = frozenset(_CONTROL_FIELDS)
EVIDENCE_READS = frozenset({"evidence", "diff", "reviews", "trace"})


def control_arguments(parent, operation, args, name):
    require(operation in PARENT_CONTROLS, "TASK_CONTROL_UNSUPPORTED", parent["id"])
    fields = _CONTROL_FIELDS[operation]
    require(all(key in args for key in fields), "USAGE", parent["id"])
    command = {key: args[key] for key in fields}
    if name is not None:
        command["node_id"] = name
    return command


def inbox_targets(parent, name):
    return [name] if name is not None else [*parent["spec"]["order"], FINAL]


def parent_summary(parent, view, repo):
    return {"task_id": parent["id"], "role": "parent", "backend": view["backend"], "repo": repo,
            "status": view["status"], "reason": view["reason"], "updated_at": parent["updated_at"]}


def task_evidence(engine, parent, name, operation, args, *, read_execution):
    section, options = evidence_operation(operation, args)
    if name is None:
        require(section not in {"usage", "incidents"}, "PARENT_TASK_CONTROL", parent["id"])
        result = parent_view(engine, parent, engine.status(parent["id"]))
        if section == "runtime":
            return {"task_id": parent["id"], **result["runtime_evidence"]}
        return result
    if section in {"manifest", "history", "spec"}:
        return manifest_evidence(engine, parent, name, options)
    return read_execution(engine, parent, name, section, options)


def has_execution_manifest(parent, name, operation):
    ready = bool(parent["state"]["nodes"][name].get("manifest"))
    require(ready or operation == "inbox", "NOT_FOUND", parent["id"])
    return ready


def manifest_evidence(engine, parent, name, args):
    node = parent["state"]["nodes"][name]
    section = args.get("section", "manifest")
    ids = {"task_id": node["task_id"], "parent_task_id": parent["id"], "child_key": name}
    if section == "manifest":
        view = child_view(engine, parent, engine.view(parent), name)
        manifest = node["manifest"]
        result = {**view, "manifest": manifest}
        integration = (manifest or {}).get("integration")
        if integration and integration.get("id"):
            result["integration_worktree_relative_to_ato_home"] = "v2/worktrees/" + integration["id"]
        return result
    if section == "history":
        cursor, limit = args.get("cursor", 0), args.get("limit", 5)
        rows = []
        for item in node["history"][cursor:cursor + limit]:
            public = {k: v for k, v in item.items() if k != "conflict_repairs"}
            if item.get("conflict_repairs"):
                public["conflict_repairs"] = [conflict_repair.public_receipt(r) for r in item["conflict_repairs"].values()]
            rows.append(public)
        end = cursor + len(rows)
        return {**ids, "items": rows, "next_cursor": end if end < len(node["history"]) else None}
    if section == "spec":
        return {**ids, "spec_sha256": parent["spec_digest"], "spec": engine._definition(parent, name)}
    raise TaskError("USAGE")


def execution_evidence(engine, parent, name, operation, args):
    node = parent["state"]["nodes"][name]
    task_id = node["task_id"]
    if not has_execution_manifest(parent, name, operation):
        return {"requests": [], "count": 0}
    if operation in {"inbox", "trace", "reviews"} and node["state"] == "passed" and node.get("artifact"):
        from ato.workflows.backend import LocalBackend
        report = (engine.backend.query(parent, name, verify_product=False)
                  if isinstance(engine.backend, LocalBackend) else engine.backend.query(parent, name))
    else:
        report = engine.backend.query(parent, name)
    if operation == "inbox" and report["state"] in {"absent", "prepared"}:
        return {"requests": [], "count": 0}
    require(report["state"] not in {"absent", "prepared"}, "NOT_FOUND", parent["id"])
    task = engine.tasks.get_task(task_id)
    require(task["repo_key"] == parent["spec"]["repo_key"] and task["repo_root"] == parent["spec"]["repo_root"],
            "BINDING_CHANGED", parent["id"])
    ids = {"task_id": task_id, "parent_task_id": parent["id"], "child_key": name}
    if operation in runtime_usage.SECTIONS:
        return {**ids, **runtime_usage.read(engine.tasks, task_id, operation, args)}
    if operation == "diff":
        return {**diff_metadata(task), **ids, **product.collect_diff(task, include_patch=not args.get("stat", False))}
    if operation == "reviews":
        opts = {k: args[k] for k in ("cursor", "limit", "group_id", "member_id", "review_id", "section") if k in args}
        return {**joint_review.reviews(engine.tasks, task_id, **opts), **ids}
    if operation == "trace":
        return {**ids, **trace(engine.tasks, task_id, args)}
    if operation == "inbox":
        rows = engine.tasks.list_questions(task_id, state="open")
        items = [{**inbox_row(row, task_id=task_id), **ids, "run_id": report.get("run_id")}
                 for row in rows]
        return {"requests": items, "count": len(items)}
    if operation == "execution":
        result = executor.task_status_view(engine.tasks, task_id, include_check_history=args.get("check_history", False))
        result["run_history"] = result.get("run_history", [])[-20:]
        if result.get("next_step"):
            result["next_step"] = f"Inspect task {task_id} and use parent task {parent['id']} for orchestration controls."
        if isinstance(result.get("repeated_worker_timeout"), dict):
            result["repeated_worker_timeout"].pop("next_step", None)
        return {**result, **ids}
    raise TaskError("USAGE")


def evidence_operation(operation, args):
    if operation != "evidence":
        return operation, args
    selected = args.get("section", "manifest")
    if selected in runtime_usage.SECTIONS:
        return selected, {k: args[k] for k in ("cursor", "limit") if k in args}
    if selected == "trace":
        require(set(args) <= {"task_id", "child_task_id", "section", "cursor", "limit"}, "USAGE")
    if selected in {"diff", "reviews", "trace", "execution"}:
        fields = {"diff": {"stat"}, "reviews": {"cursor", "limit", "group_id", "member_id", "review_id"},
                  "trace": {"cursor", "limit"}, "execution": {"check_history"}}
        options = {k: args[k] for k in {"task_id", *fields[selected]} if k in args}
        if selected == "reviews" and "review_section" in args:
            options["section"] = args["review_section"]
        return selected, options
    return selected, args
