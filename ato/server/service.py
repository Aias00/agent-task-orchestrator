"""Transport-neutral authorized facade over the existing ATO business operations."""
from __future__ import annotations

from pathlib import Path
import threading

from ato import executor, product, joint_review, local_application, runtime_control, runtime_usage
from ato.spec import (TaskError, canonical_json, normalize_inline_spec, normalize_repository,
                      require, require_explicit_timeouts as require_mcp_timeouts, require_id, result_envelope)
from ato.projections import diff_metadata, inbox_row, task_summary
from ato.store import SCHEMA_VERSION, Store
from ato.server.config import Principal, ServerConfig
from ato.request_journal import Journal, request_arguments
from ato.task_arguments import ACCEPTANCE, OPERATIONS, MCP_OPERATIONS, MUTATIONS, validate_arguments
from ato.task_contract import is_parent_spec
from ato.workflows import collaboration, local_tasks


class Service:
    def __init__(self, config: ServerConfig, db_file: Path):
        self.config, self.db_file = config, Path(db_file).resolve()
        self.runtime = runtime_control.identity("service", SCHEMA_VERSION)
        self.journal = Journal.for_task_db(self.db_file)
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
            if operation == "runtime_status":
                return result_envelope(data={**runtime_control.local_report(store), "service": self.runtime})
            if operation == "runtime_drain":
                return self.journal.perform(principal.name, args["request_id"], operation,
                    {"mode": args["mode"]}, None,
                    lambda: result_envelope(data=runtime_control.set_drain(store, args["mode"] == "drain", principal.name)))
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
                                        alias=alias, journal=self.journal, origin=origin,
                                        protected_env=self.config.token_envs)
                require(len(canonical_json(data)) <= 4 * 1024 * 1024, "BODY_TOO_LARGE")
                return result_envelope(data=data)
            require("child_task_id" not in args, "USAGE")
            task = self._task(store, principal, args["task_id"]) if "task_id" in args else None
            require(operation != "resolve", "TASK_CONTROL_UNSUPPORTED", args.get("task_id"))
            if operation in collaboration.OPERATIONS:
                return result_envelope(data=local_application.material(
                    store, operation, task, args, actor=principal.name, origin=origin, journal=self.journal,
                    protected_env=self.config.token_envs))
            if operation not in MUTATIONS:
                if origin == "mcp" and operation == "validate":
                    require_mcp_timeouts(args["spec"])
                return result_envelope(data=self._read(store, principal, operation, args, task, repo))
            # Include the current repository binding so rebound aliases cannot expose old receipts.
            request = local_application.LocalRequest(
                self.journal, principal.name, args["request_id"], origin,
                request_arguments(args, repository=repo),
            )

            def present(result):
                if "repo" in result:
                    return {**result, "repo": args.get("repo") or self._alias(principal, task)}
                return result

            if operation == "submit":
                def normalize():
                    if origin == "mcp":
                        require_mcp_timeouts(args["spec"])
                    return normalize_inline_spec(repo.root, args["repo"], args["spec"])

                return local_application.submit(
                    store, normalize, request=request, origin=(origin, None),
                    worker_environment=self.config.worker_environment, present=present,
                )

            def acceptance_note():
                require(not ACCEPTANCE.keys() & args.keys(), "USAGE")
                return args["evidence"].encode() if "evidence" in args else None

            return local_application.control(
                store, operation, task["id"], args, request=request, acceptance_note=acceptance_note,
                worker_environment=self.config.worker_environment, present=present,
            )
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
            if section in runtime_usage.SECTIONS:
                return {"task_id": task_id, **runtime_usage.read(store, task_id, section, options)}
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
