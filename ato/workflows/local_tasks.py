"""Local task entrypoints for parent orchestration."""
from contextlib import ExitStack

from ato import config, joint_review
from ato.adapters.base import has_secret, secret_values
from ato.spec import TaskError, normalize_repository, require, result_envelope
from ato.task_identity import require_parent
from ato.workflows import daemon
from ato.workflows.backend import LocalBackend
from ato.workflows.engine import Engine
from ato.workflows.interfaces import (child_view, evidence_operation, execution_evidence, manifest_evidence,
                                      parent_view, submission_receipt, target)
from ato.workflows.spec import FINAL, digest, normalize, require_local_dsh_workers
from ato.workflows.store import WorkflowStore


def resolve(store, task_id):
    parent = store.lookup(task_id)
    member = store.member(task_id)
    require(not (parent and member), "TASK_ID_COLLISION")
    return parent or member


def engine_for(tasks, *, child_env=None):
    journal = WorkflowStore(tasks.db_file, readonly=True)
    return Engine(tasks, store=journal, backend=LocalBackend(tasks, journal, child_env=child_env))


def require_local(row):
    require_parent(row)
    require(row["state"]["backend"] == "local", "CLUSTER_TASK_CONFIG_REQUIRED", row["id"])


def validate(repo, raw, *, alias=None, spec_directory=None, child_env=None):
    require(not has_secret(raw, secret_values()), "INVALID_SPEC")
    doc = normalize(repo, raw, alias=alias, spec_directory=spec_directory)
    require_local_dsh_workers(doc, env=child_env)
    return {"valid": True, "role": "parent", "backend": "local", "repo": alias or doc["repo_root"],
            "spec_sha256": digest(doc), "base_commit": doc["base_commit"],
            "order": doc["order"], "max_parallel": doc["max_parallel"]}


def submit(tasks, repo, raw, *, key, owner, alias=None, origin=None, spec_directory=None,
           child_env=None, journal=None):
    require(not has_secret(raw, secret_values()), "INVALID_SPEC")
    engine = Engine(tasks, child_env=child_env)

    prepared = None

    def prepare():
        nonlocal prepared
        prepared = engine.prepare_submission(repo, raw, key=key, owner=owner, alias=alias,
                                             spec_directory=spec_directory)

    def receipt(parent):
        return result_envelope(data=public(submission_receipt(engine, parent), parent, alias))

    def effect():
        previous, doc, request_digest = prepared
        parent = previous or engine.store.create(doc, owner=owner, key=key, request_digest=request_digest,
                                                  origin=origin or config.detect_submission_origin())
        return receipt(parent)

    if journal is not None:
        bound = normalize_repository(repo)
        request = {"repo": alias or bound.root, "spec": raw,
                   "repository_binding": {"root": bound.root, "key": bound.key}}
        if spec_directory is not None:
            request["spec_directory"] = str(spec_directory)

        def recover():
            request_digest = engine.submission_digest(bound, raw, spec_directory)
            existing = engine.store.find(owner, key, request_digest)
            require(existing is not None, "REQUEST_UNRESOLVED")
            return receipt(existing)

        result = journal.perform(owner, key, "submit", request, None, effect, prepare=prepare, recover=recover)
    else:
        prepare()
        result = effect()
    daemon.start(tasks, child_env=child_env)
    return result["data"]


def page(items, args):
    cursor, limit = args.get("cursor", ""), args.get("limit", 100)
    ordered = sorted((row for row in items if row["task_id"] > cursor), key=lambda row: row["task_id"])
    return {"tasks": ordered[:limit], "next_cursor": ordered[limit - 1]["task_id"] if len(ordered) > limit else None}


def list_tasks(engine, args, *, standalone_summary, parent_repo):
    parent_id = args.get("parent_task_id")
    items = []
    if parent_id:
        row = engine.store.get(parent_id)
        require_local(row)
        parents = [row]
    else:
        for task in engine.tasks.list_tasks():
            if task["origin_kind"] in {"workflow", "child_task"} or engine.store.member(task["id"]):
                continue
            require(not engine.store.lookup(task["id"]), "TASK_ID_COLLISION")
            view = standalone_summary(task)
            if view:
                items.append({**view, "role": "standalone", "backend": "local",
                              "parent_task_id": None, "execution_node_id": None})
        parents = []
        offset = 0
        while batch := engine.store.list(limit=100, offset=offset):
            parents.extend(batch)
            offset += len(batch)
    for row in parents:
        if row["state"].get("cluster_mirror"):
            continue
        require_local(row)
        repo = parent_repo(row)
        if repo is None:
            continue
        view = engine.view(row)
        if not parent_id:
            items.append({"task_id": row["id"], "role": "parent", "repo": repo, "backend": "local",
                          "parent_task_id": None, "status": view["status"], "reason": view["reason"],
                          "updated_at": row["updated_at"]})
        for name in [*row["spec"]["order"], FINAL]:
            child = child_view(engine, row, view, name)
            fields = ("task_id", "role", "backend", "parent_task_id", "child_key", "status", "error",
                      "execution_node_id", "dependencies", "updated_at")
            items.append({**{key: child[key] for key in fields}, "repo": repo})
    return page(items, args)


def call(engine, parent, operation, args, *, actor, alias=None, journal=None):
    require_local(parent)
    identity = parent["id"]
    try:
        storage = engine.tasks.get_task(args["task_id"])
    except TaskError as exc:
        if exc.code != "NOT_FOUND":
            raise
    else:
        require(args["task_id"] != identity and storage["origin_kind"] == "child_task", "TASK_ID_COLLISION")
    selected = target(parent, operation, args)
    if operation == "status":
        view = engine.status(identity, name=selected)
        result = (parent_view(engine, parent, view) if selected is None else
                  child_view(engine, parent, view, selected))
        evidence_name = selected or FINAL
        observation = view["nodes"][evidence_name].get("execution") or {}
        if args.get("check_history") and observation.get("run_id"):
            detail = execution_evidence(engine, parent, evidence_name, "execution", args)
            entry = result if selected else result["final_acceptance"]
            entry["check_history"] = detail.get("check_history", [])
        if selected is None and parent["state"]["notification"]:
            notices = engine.tasks.list_notifications(view["nodes"][FINAL]["task_id"])
            for notice in notices:
                if notice["id"] == parent["state"]["notification"]:
                    result["completion_notification"] = {key: notice[key] for key in
                        ("id", "state", "receipt_id", "error", "updated_at")}
                    break
    elif operation == "inbox":
        names = [selected] if selected is not None else [*parent["spec"]["order"], FINAL]
        requests = [request for name in names
                    for request in execution_evidence(engine, parent, name, "inbox", args)["requests"]]
        cursor, limit = args.get("cursor", 0), args.get("limit", 100)
        result = {"task_id": args["task_id"], "requests": requests[cursor:cursor + limit], "count": len(requests),
                  "next_cursor": cursor + limit if cursor + limit < len(requests) else None}
    elif operation in {"evidence", "diff", "reviews", "trace"}:
        section, opts = evidence_operation(operation, args)
        if selected is None:
            result = parent_view(engine, parent, engine.status(identity))
        elif section in {"manifest", "history", "spec"}:
            result = manifest_evidence(engine, parent, selected, args)
        else:
            result = execution_evidence(engine, parent, selected, section, opts)
    else:
        require(operation in {"stop", "resume", "accept", "resolve", "answer"},
                "TASK_CONTROL_UNSUPPORTED", identity)
        kwargs = {} if operation == "stop" else {"node_id": selected}
        if operation == "accept":
            keys = ("product_id", "run_id", "generation", "input_sha256", "evidence")
            require(all(k in args for k in keys), "USAGE", identity)
            kwargs.update({k: args[k] for k in keys}, actor=actor)
        if operation == "answer":
            kwargs.update(question_id=args["question_id"], answer=args["answer"])
        if operation == "resolve":
            kwargs["commit"] = args["commit"]
        with ExitStack() as held:
            apply = None

            def prepare():
                nonlocal apply
                apply = held.enter_context(engine.prepare_control(identity, operation, **kwargs))

            def effect():
                receipt = apply()
                held.close()
                if operation == "answer":
                    return result_envelope(data={**receipt, "parent_task_id": identity})
                row = engine.store.get(identity)
                return result_envelope(data=public(parent_view(engine, row, engine.view(row)), row, alias))

            if journal is None:
                prepare()
                result = effect()
            else:
                canonical_args = {k: v for k, v in args.items() if k != "request_id"}
                result = journal.perform(actor, args["request_id"], operation, canonical_args,
                                         identity, effect, prepare=prepare)
        daemon.start(engine.tasks, child_env=engine.backend.child_env)
        return result["data"]
    return public(result, parent, alias)


def public(result, parent, alias):
    if alias:
        if "repo" in result:
            result["repo"] = alias
        for child in [*result.get("children", []), result.get("final_acceptance", {})]:
            if child:
                child["repo"] = alias
    return joint_review.public(result, parent["spec"]) if alias else result
