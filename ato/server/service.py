"""Transport-neutral authorized facade over the existing ATO business operations."""
from __future__ import annotations

from pathlib import Path
import re
import threading

from ato import executor, inbox, product, joint_review
from ato.spec import (TaskError, canonical_json, new_id, normalize_inline_spec, normalize_repository,
                      require, require_id, result_envelope, MIN_WORKER_TIMEOUT_SECONDS, MAX_WORKER_TIMEOUT_SECONDS)
from ato.projections import diff_metadata, inbox_row, task_summary
from ato.store import Store
from ato.server.config import Principal, ServerConfig
from ato.server.idempotency import Journal
from ato.server.spec_schema import ALIAS, integer, require_mcp_timeouts, schema, text
from ato.task_contract import is_parent_spec, submission_schema
from ato.workflows import local_tasks


TEXT = {"type": "string", "minLength": 1}
TASK = {"type": "string", "pattern": "^task-[0-9a-f]{32}$"}
KEY = {"type": "string", "pattern": "^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$"}
CURSOR = {"type": "string", "pattern": TASK["pattern"], "maxLength": 37}
CHILD = {"child_task_id": TASK}
RANGE = {"cursor": integer(0, 2**63 - 1), "limit": integer(1, 100)}
ACCEPTANCE = {"product_id": text(72, pattern="^product-[0-9a-f]{64}$"),
              "run_id": text(36, pattern="^run-[0-9a-f]{32}$"), "generation": integer(0, 16),
              "input_sha256": text(64, pattern="^[0-9a-f]{64}$")}
SPEC = schema({"repo": TEXT, "spec": submission_schema(mcp=False)}, ("repo", "spec"))
OPERATIONS = {
    "repositories": ("read", schema(), "List repository aliases available to this principal."),
    "validate": ("control", SPEC, "Validate an inline spec naming an allowed repository alias."),
    "submit": ("control", schema({**SPEC["properties"], "request_id": KEY}, ("repo", "spec", "request_id")),
               "Submit asynchronously. Poll status; submission is not completion. Trusted controllers only."),
    "list": ("read", schema({"repo": TEXT, "parent_task_id": TASK, "cursor": CURSOR, "limit": integer(1, 100)}),
             "List authorized standalone tasks, parents and children. Filter children by parent_task_id."),
    "status": ("read", schema({"task_id": TASK, **CHILD, "check_history": {"type": "boolean"}}, ("task_id",)),
               "Read current task, run, check, reviewer and STOP facts."),
    "diff": ("read", schema({"task_id": TASK, **CHILD, "stat": {"type": "boolean"}}, ("task_id",)), "Read bounded task changes."),
    "reviews": ("read", schema({"task_id": TASK, **CHILD, "group_id": integer(1, 2**63 - 1),
                                "review_id": integer(1, 2**63 - 1),
                                "member_id": {"type": "string", "pattern": "^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$"},
                                "section": {"type": "string", "enum": list(joint_review.REVIEW_SECTIONS)},
                                "cursor": integer(0, 2**63 - 1), "limit": integer(1, 20)}, ("task_id",)),
                "Read paginated review history. Cross-review groups support responses and per-member revised_findings, revised_checked_items and revised_residual_risks."),
    "trace": ("read", schema({"task_id": TASK, **CHILD}, ("task_id",)), "Read the bounded task event timeline."),
    "stop": ("control", schema({"task_id": TASK, "request_id": KEY}, ("task_id", "request_id")), "Request durable STOP."),
    "resume": ("control", schema({"task_id": TASK, **CHILD, "request_id": KEY,
                                 "timeout_seconds": integer(MIN_WORKER_TIMEOUT_SECONDS, MAX_WORKER_TIMEOUT_SECONDS)},
                                ("task_id", "request_id")), "Resume an eligible task asynchronously."),
    "inbox": ("read", schema({"task_id": TASK, **CHILD, **RANGE}, ("task_id",)), "Read open human questions for one allowed task."),
    "answer": ("human", schema({"task_id": TASK, **CHILD, "question_id": {"type": "string", "pattern": "^request-[0-9a-f]{32}$"},
                                "answer": {"type": "string", "minLength": 1, "maxLength": 8192}, "request_id": KEY},
                               ("task_id", "question_id", "answer", "request_id")),
               "Record an explicit human answer. Requires separate human authority; does not resume or accept."),
    "accept": ("human", schema({"task_id": TASK, **CHILD, "request_id": KEY, **ACCEPTANCE,
                                 "evidence": text(8192)}, ("task_id", "request_id")),
               "Record human acceptance. For a child or final verifier supply evidence, product_id, run_id, generation and input_sha256."),
    "resolve": ("control", schema({"task_id": TASK, **CHILD, "request_id": KEY,
                                    "commit": text(64, pattern="^[0-9a-f]{40}(?:[0-9a-f]{24})?$")},
                                   ("task_id", "request_id", "commit")),
                "Record the exact resolved integration commit for a child or final verifier."),
    "evidence": ("read", schema({"task_id": TASK, **CHILD,
        "section": {"type": "string", "enum": ["manifest", "history", "spec", "execution", "diff", "reviews", "trace"]},
        "review_section": {"type": "string", "enum": list(joint_review.REVIEW_SECTIONS)},
        "stat": {"type": "boolean"}, "check_history": {"type": "boolean"},
        "cursor": integer(0, 2**63 - 1), "limit": integer(1, 20),
        "group_id": integer(1, 2**63 - 1), "review_id": integer(1, 2**63 - 1),
        "member_id": text(128, pattern="^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$")}, ("task_id",)),
        "Read task evidence. Select a child by task ID or use the parent for final acceptance evidence."),
}
MUTATIONS = frozenset({"submit", "resume", "stop", "answer", "accept", "resolve"})
# Discovery differs only for new MCP task inputs. Top-level argument validation
# stays shared and nonrecursive so historical journal replay remains reachable.
MCP_OPERATIONS = dict(OPERATIONS)
for _operation in ("validate", "submit"):
    _scope, _shape, _description = OPERATIONS[_operation]
    MCP_OPERATIONS[_operation] = (_scope, schema(
        {**_shape["properties"], "repo": ALIAS, "spec": submission_schema(mcp=True)}, _shape["required"]),
        _description + " Explicit worker timeout_seconds is required, plus single reviewer timeout_seconds or every panel members[i].timeout_seconds. "
        "Validate previews effective settings without starting a worker; inspect timeout/source in receipts.")


def validate_arguments(operation: str, arguments: dict, *, operations=None) -> dict:
    operations = OPERATIONS if operations is None else operations
    require(operation in operations, "NOT_FOUND")
    shape = operations[operation][1]
    require(isinstance(arguments, dict) and set(shape["required"]) <= arguments.keys()
            <= shape["properties"].keys(), "USAGE")
    for key, value in arguments.items():
        rule = shape["properties"][key]
        types = {"string": str, "object": dict, "boolean": bool, "integer": int}
        require(type(value) is types[rule["type"]], "USAGE")
        if isinstance(value, str):
            require("\x00" not in value and len(value) >= rule.get("minLength", 0)
                    and len(value) <= rule.get("maxLength", 8192), "USAGE")
            require(not rule.get("pattern") or re.fullmatch(rule["pattern"], value) is not None, "USAGE")
        require("enum" not in rule or value in rule["enum"], "USAGE")
        if type(value) is int:
            require(rule.get("minimum", value) <= value <= rule.get("maximum", value), "USAGE")
    args = dict(arguments)
    if operation == "status":
        args.setdefault("check_history", False)
    if operation == "diff":
        args.setdefault("stat", False)
    return args


class Service:
    def __init__(self, config: ServerConfig, db_file: Path):
        self.config, self.db_file = config, Path(db_file).resolve()
        self.journal = Journal(self.db_file.parent / "transport-requests.db")
        self._store: Store | None = None
        self._store_lock = threading.Lock()

    def _task_store(self) -> Store:
        with self._store_lock:
            if self._store is None:
                self._store = Store(self.db_file)
            return self._store

    def _repo(self, principal: Principal, alias: str):
        require(alias in principal.repositories and alias in self.config.repositories, "NOT_FOUND")
        bound = self.config.repositories[alias]
        require(normalize_repository(bound.root) == bound, "BINDING_CHANGED")
        return bound

    def _task(self, store: Store, principal: Principal, task_id: str):
        require_id(task_id, "task")
        task = store.get_task(task_id)
        alias = self._alias(principal, task)
        require(alias is not None, "NOT_FOUND")
        self._repo(principal, alias)
        if task["origin_kind"] in {"workflow", "child_task"}:
            raise TaskError("LEGACY_TASK_STATE")
        return task

    def _alias(self, principal: Principal, task: dict):
        return next((alias for alias in sorted(principal.repositories)
                     if task["repo_root"] == self.config.repositories[alias].root
                     and task["repo_key"] == self.config.repositories[alias].key), None)

    def _parent_repo(self, principal, parent, operation="list"):
        alias = self._alias(principal, parent["spec"])
        require(alias is not None, "NOT_FOUND")
        require(parent["owner"] == principal.name or (
            "human" in principal.scopes and OPERATIONS[operation][0] != "control"), "NOT_FOUND")
        self._repo(principal, alias)
        return alias

    def call(self, principal: Principal, operation: str, arguments: dict, *, origin: str) -> dict:
        """Return the same envelope for REST and MCP; never return exception/request text."""
        try:
            require(origin in {"api", "mcp"}, "FORBIDDEN")
            require(self.config.principals.get(principal.name) == principal, "FORBIDDEN")
            args = validate_arguments(operation, arguments)
            require(OPERATIONS[operation][0] in principal.scopes, "FORBIDDEN")
            require(len(canonical_json(args)) <= self.config.max_body_bytes, "BODY_TOO_LARGE")
            if operation == "repositories":
                return result_envelope(data={"repositories": [{"alias": alias} for alias in sorted(principal.repositories)]})
            store = self._task_store()
            repo = self._repo(principal, args["repo"]) if "repo" in args else None
            if operation in {"validate", "submit"} and is_parent_spec(args["spec"]):
                if operation == "validate":
                    data = local_tasks.validate(repo.root, args["spec"], alias=args["repo"],
                                                child_env=self.config.worker_environment())
                else:
                    data = local_tasks.submit(store, repo.root, args["spec"], key=args["request_id"],
                        owner=principal.name, alias=args["repo"], origin=(origin, None),
                        child_env=self.config.worker_environment(), journal=self.journal)
                return result_envelope(data=data)
            tasks = local_tasks.engine_for(store, child_env=self.config.worker_environment()) if (
                "task_id" in args or operation == "list") else None
            if operation == "list":
                if "parent_task_id" in args:
                    self._parent_repo(principal, tasks.store.get(args["parent_task_id"]))

                def parent_repo(row):
                    try:
                        alias = self._parent_repo(principal, row)
                    except TaskError as exc:
                        if exc.code == "NOT_FOUND":
                            return None
                        raise
                    return alias if not repo or row["spec"]["repo_key"] == repo.key else None

                def standalone_summary(task):
                    alias = self._alias(principal, task)
                    return task_summary(task, repo=alias) if alias and (not repo or task["repo_key"] == repo.key) else None

                return result_envelope(data=local_tasks.list_tasks(
                    tasks, args, standalone_summary=standalone_summary, parent_repo=parent_repo))
            parent = local_tasks.resolve(tasks.store, args["task_id"]) if tasks else None
            if parent:
                # A node-local mirror has no controller ownership or effect authority.
                if parent["state"].get("cluster_mirror"):
                    require(self._alias(principal, parent["spec"]) is not None, "NOT_FOUND")
                    raise TaskError("CLUSTER_TASK_CONFIG_REQUIRED", parent["id"])
                alias = self._parent_repo(principal, parent, operation)
                data = local_tasks.call(tasks, parent, operation, args, actor=principal.name,
                                        alias=alias, journal=self.journal)
                require(len(canonical_json(data)) <= 4 * 1024 * 1024, "BODY_TOO_LARGE")
                return result_envelope(data=data)
            require("child_task_id" not in args, "USAGE")
            task = self._task(store, principal, args["task_id"]) if "task_id" in args else None
            require(operation != "resolve", "TASK_CONTROL_UNSUPPORTED", args.get("task_id"))
            if operation not in MUTATIONS:
                if origin == "mcp" and operation == "validate":
                    require_mcp_timeouts(args["spec"])
                return result_envelope(data=self._read(store, principal, operation, args, task, repo))
            task_id = task["id"] if task else new_id("task")
            # Digest caller arguments, not resolved HEAD or origin, so cross-transport retries match.
            canonical_args = {k: v for k, v in args.items() if k != "request_id"}
            if repo is not None:
                # A host changing an alias must not reveal a cached result for the old repository.
                canonical_args["repository_binding"] = {"root": repo.root, "key": repo.key}
            norm = None
            evidence = args.get("evidence")
            note = evidence.encode() if evidence is not None else None

            def prepare():
                nonlocal norm
                if operation == "submit":
                    # Journal checks replay/collision first, then validates new
                    # input before persisting intent or admitting any task.
                    if origin == "mcp":
                        require_mcp_timeouts(args["spec"])
                    norm = normalize_inline_spec(repo.root, args["repo"], args["spec"])
                    executor.require_dsh_worker(norm.document["worker_contract"], env=self.config.worker_environment())
                elif operation == "resume":
                    executor.validate_resume(store, task_id, args.get("timeout_seconds"),
                                             child_env=self.config.worker_environment())
                elif operation == "stop":
                    store.get_task(task_id)
                elif operation == "accept":
                    require(not ACCEPTANCE.keys() & args.keys(), "USAGE")
                    product.validate_acceptance(store.get_task(task_id), note)
                elif operation == "answer":
                    store.validate_answer(args["question_id"], task_id, args["answer"])

            def effect():
                if operation == "submit":
                    result = executor.submit_normalized(store, norm, origin=(origin, None), task_id=task_id,
                                                        child_env=self.config.worker_environment())
                else:
                    if operation == "resume":
                        result = executor.resume(store, task_id, timeout_seconds=args.get("timeout_seconds"),
                                                 child_env=self.config.worker_environment())
                    elif operation == "stop":
                        result = executor.request_stop(store, task_id)
                    elif operation == "accept":
                        result = inbox.record_acceptance(store, task_id, note_bytes=note)
                    else:
                        result = inbox.record_answer(store, args["question_id"], args["answer"])
                    store.append_event(task_id, "transport_operation", {"origin": origin, "principal": principal.name,
                                                                         "operation": operation})
                if "repo" in result:
                    result = {**result, "repo": args.get("repo") or self._alias(principal, task)}
                return result_envelope(data=result)

            return self.journal.perform(principal.name, args["request_id"], operation, canonical_args, task_id,
                                        effect, prepare=prepare)
        except TaskError as exc:
            # Only this field-only diagnostic is safe to return verbatim.
            detail = str(exc) if exc.code == "MCP_REVIEWER_TIMEOUT_REQUIRED" else None
            return result_envelope(error=TaskError(exc.code, task_id=exc.task_id, detail=detail))
        except Exception:
            return result_envelope(error=TaskError("INTERNAL_ERROR"))

    def _read(self, store, principal, operation, args, task, repo):
        if operation == "validate":
            norm = normalize_inline_spec(repo.root, args["repo"], args["spec"])
            preview = norm.preview()
            contract = norm.document["worker_contract"]
            executor.require_dsh_worker(contract, env=self.config.worker_environment())
            # Replace the canonical filesystem root with the public alias.
            return {**preview, "repo": args["repo"], "valid": True,
                    "worker_kind": contract["agent"]["kind"], "sandbox": contract["sandbox"]}
        task_id = task["id"]
        if operation == "evidence":
            from ato.workflows.interfaces import evidence_operation
            section, options = evidence_operation(operation, args)
            if section in {"manifest", "execution"}:
                section = "status"
                options = {**options, "check_history": args.get("check_history", False)}
            require(section in {"status", "diff", "trace", "reviews"}, "TASK_CONTROL_UNSUPPORTED", task_id)
            return self._read(store, principal, section, options, task, repo)
        if operation == "status":
            return {"role": "standalone", "backend": "local", "parent_task_id": None, "execution_node_id": None,
                    **executor.task_status_view(store, task_id, include_check_history=args.get("check_history", False)),
                    "repo": self._alias(principal, task)}
        if operation == "diff":
            return {**diff_metadata(task),
                    **product.collect_diff(task, include_patch=not args.get("stat", False))}
        if operation == "reviews":
            return joint_review.reviews(store, task_id, **{k: v for k, v in args.items() if k != "task_id"})
        if operation == "trace":
            return {"task_id": task_id, "events": store.list_events(task_id)}
        if operation == "inbox":
            rows = store.list_questions(task_id, state="open")
            cursor, limit = args.get("cursor", 0), args.get("limit", 100)
            return {"requests": [inbox_row(row, task_id=task_id) for row in rows[cursor:cursor + limit]],
                    "count": len(rows), "next_cursor": cursor + limit if cursor + limit < len(rows) else None}
        raise TaskError("NOT_FOUND")
