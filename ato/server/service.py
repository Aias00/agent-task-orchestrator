"""Transport-neutral authorized facade over the existing ATO business operations."""
from __future__ import annotations

from pathlib import Path
import re

from ato import executor, inbox, product, joint_review
from ato.spec import (TaskError, canonical_json, new_id, normalize_inline_spec, normalize_repository,
                      require, require_id, result_envelope, MIN_WORKER_TIMEOUT_SECONDS, MAX_WORKER_TIMEOUT_SECONDS)
from ato.store import Store
from ato.server.config import Principal, ServerConfig
from ato.server.idempotency import Journal
from ato.server.spec_schema import ALIAS, integer, require_mcp_timeouts, schema, task_spec_schema


TEXT = {"type": "string", "minLength": 1}
TASK = {"type": "string", "pattern": "^task-[0-9a-f]{32}$"}
KEY = {"type": "string", "pattern": "^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$"}
SPEC = schema({"repo": TEXT, "spec": task_spec_schema(mcp=False)}, ("repo", "spec"))
OPERATIONS = {
    "repositories": ("read", schema(), "List repository aliases available to this principal."),
    "validate": ("control", SPEC, "Validate an inline spec naming an allowed repository alias."),
    "submit": ("control", schema({**SPEC["properties"], "request_id": KEY}, ("repo", "spec", "request_id")),
               "Submit asynchronously. Poll status; submission is not completion. Trusted controllers only."),
    "list": ("read", schema({"repo": TEXT}), "List tasks within the caller's allowed repositories."),
    "status": ("read", schema({"task_id": TASK, "check_history": {"type": "boolean"}}, ("task_id",)),
               "Read current task, run, check, reviewer and STOP facts."),
    "diff": ("read", schema({"task_id": TASK, "stat": {"type": "boolean"}}, ("task_id",)), "Read bounded task changes."),
    "reviews": ("read", schema({"task_id": TASK, "group_id": integer(1, 2**63 - 1),
                                "review_id": integer(1, 2**63 - 1),
                                "member_id": {"type": "string", "pattern": "^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$"},
                                "section": {"type": "string", "enum": ["groups", "members", "findings", "checked_items", "residual_risks", "legacy"]},
                                "cursor": integer(0, 2**63 - 1), "limit": integer(1, 20)}, ("task_id",)),
                "Read paginated joint review history and complete member evidence. Use group_id/member_id and section; follow next_cursor."),
    "trace": ("read", schema({"task_id": TASK}, ("task_id",)), "Read the bounded task event timeline."),
    "stop": ("control", schema({"task_id": TASK, "request_id": KEY}, ("task_id", "request_id")), "Request durable STOP."),
    "resume": ("control", schema({"task_id": TASK, "request_id": KEY,
                                 "timeout_seconds": integer(MIN_WORKER_TIMEOUT_SECONDS, MAX_WORKER_TIMEOUT_SECONDS)},
                                ("task_id", "request_id")), "Resume an eligible task asynchronously."),
    "inbox": ("read", schema({"task_id": TASK}, ("task_id",)), "Read open human questions for one allowed task."),
    "answer": ("human", schema({"task_id": TASK, "question_id": {"type": "string", "pattern": "^request-[0-9a-f]{32}$"},
                                "answer": {"type": "string", "minLength": 1, "maxLength": 8192}, "request_id": KEY},
                               ("task_id", "question_id", "answer", "request_id")),
               "Record an explicit human answer. Requires separate human authority; does not resume or accept."),
}
from ato.workflows.interfaces import operations as workflow_operations, MUTATIONS as WORKFLOW_MUTATIONS

OPERATIONS.update(workflow_operations())
MUTATIONS = frozenset({"submit", "resume", "stop", "answer"} | WORKFLOW_MUTATIONS)
# Discovery differs only for new MCP task inputs. Top-level argument validation
# stays shared and nonrecursive so historical journal replay remains reachable.
MCP_OPERATIONS = dict(OPERATIONS)
for _operation in ("validate", "submit"):
    _scope, _shape, _description = OPERATIONS[_operation]
    MCP_OPERATIONS[_operation] = (_scope, schema(
        {**_shape["properties"], "repo": ALIAS, "spec": task_spec_schema(mcp=True)}, _shape["required"]),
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
        from ato.workflows.store import membership
        workflow = membership(store, task_id)
        if workflow:
            from ato.workflows.interfaces import authorized
            authorized(self, principal, workflow)
        return task

    def _alias(self, principal: Principal, task: dict):
        return next((alias for alias in sorted(principal.repositories)
                     if task["repo_root"] == self.config.repositories[alias].root
                     and task["repo_key"] == self.config.repositories[alias].key), None)

    def call(self, principal: Principal, operation: str, arguments: dict, *, origin: str) -> dict:
        """Return the same envelope for REST and MCP; never return exception/request text."""
        try:
            require(origin in {"api", "mcp"}, "FORBIDDEN")
            require(self.config.principals.get(principal.name) == principal, "FORBIDDEN")
            args = validate_arguments(operation, arguments)
            require(OPERATIONS[operation][0] in principal.scopes, "FORBIDDEN")
            require(len(canonical_json(args)) <= self.config.max_body_bytes, "BODY_TOO_LARGE")
            store = Store(self.db_file)  # Store opens/closes its own connection for every transaction.
            if operation.startswith("workflow_"):
                from ato.workflows.interfaces import call as workflow_call
                return workflow_call(self, store, principal, operation, args, origin)
            task = self._task(store, principal, args["task_id"]) if "task_id" in args else None
            if task and operation in {"resume", "stop"}:
                from ato.workflows.store import membership
                require(membership(store, task["id"]) is None, "FORBIDDEN")
            repo = self._repo(principal, args["repo"]) if "repo" in args else None
            if operation == "answer":
                question = store.get_question(args["question_id"])
                require(question["task_id"] == task["id"], "NOT_FOUND")
                require(bool(args["answer"].strip()) and len(args["answer"].encode()) <= 8192, "USAGE")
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

            def prepare():
                nonlocal norm
                if operation == "submit":
                    # Journal checks replay/collision first, then validates new
                    # input before persisting intent or admitting any task.
                    if origin == "mcp":
                        require_mcp_timeouts(args["spec"])
                    norm = normalize_inline_spec(repo.root, args["repo"], args["spec"])

            def effect():
                if operation == "submit":
                    result = executor.submit_normalized(store, norm, origin=(origin, None), task_id=task_id,
                                                        child_env=self.config.worker_environment())
                else:
                    store.append_event(task_id, "transport_operation", {"origin": origin, "principal": principal.name,
                                                                         "operation": operation})
                    if operation == "resume":
                        result = executor.resume(store, task_id, timeout_seconds=args.get("timeout_seconds"),
                                                 child_env=self.config.worker_environment())
                    elif operation == "stop":
                        result = executor.request_stop(store, task_id)
                    else:
                        result = inbox.record_answer(store, args["question_id"], args["answer"])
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
        if operation == "repositories":
            return {"repositories": [{"alias": alias} for alias in sorted(principal.repositories)]}
        if operation == "validate":
            norm = normalize_inline_spec(repo.root, args["repo"], args["spec"])
            preview = norm.preview()
            contract = norm.document["worker_contract"]
            # Replace the canonical filesystem root with the public alias.
            return {**preview, "repo": args["repo"], "valid": True,
                    "worker_kind": contract["agent"]["kind"], "sandbox": contract["sandbox"]}
        if operation == "list":
            rows = []
            for item in store.list_tasks(repo_key=repo.key if repo else None):
                from ato.workflows.store import membership
                workflow = membership(store, item["id"])
                if workflow and workflow["owner"] != principal.name and "human" not in principal.scopes:
                    continue
                alias = self._alias(principal, item)
                if alias is not None:
                    rows.append({"task_id": item["id"], "repo": alias,
                                 "status": "blocked" if item["legacy_advisory_completion"] else item["status"],
                                 "reason": item["reason"], "updated_at": item["updated_at"]})
            return {"tasks": rows}
        task_id = task["id"]
        if operation == "status":
            return {**executor.task_status_view(store, task_id, include_check_history=args["check_history"]),
                    "repo": self._alias(principal, task)}
        if operation == "diff":
            return {"task_id": task_id, "base": task["base_commit"], "branch": task["branch"],
                    "worktree_state": task["worktree_state"],
                    **product.collect_diff(task, include_patch=not args["stat"])}
        if operation == "reviews":
            return joint_review.reviews(store, task_id, **{k: v for k, v in args.items() if k != "task_id"})
        if operation == "trace":
            return {"task_id": task_id, "events": store.list_events(task_id)}
        if operation == "inbox":
            rows = store.list_questions(task_id, state="open")
            return {"requests": [{"request_id": row["id"], "task_id": task_id,
                                  **{key: row[key] for key in ("kind", "question", "reason", "continuation", "created_at")}}
                                 for row in rows], "count": len(rows)}
        raise TaskError("NOT_FOUND")
