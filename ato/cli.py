"""Strict CLI interface preserving ATO v1 command groups under the slim v2 engine (Choice 1A)."""
from __future__ import annotations

import argparse
import copy
from pathlib import Path
import json
import re
import sys

from ato import __version__, config, executor, inbox, joint_review, local_application, observer, product, runtime_control, runtime_usage
from ato.adapters.base import doctor_all
from ato.evidence import trace
from ato.spec import (
    DEFAULT_MAX_REVIEW_ROUNDS, EFFORTS, REVIEWER_KINDS,
    TaskError, legacy_timeout, normalize_repository, _normalize_reviewer,
    new_id, normalize_spec_document, read_regular_file, require, require_id, result_envelope, strict_json,
)
from ato.projections import diff_metadata, inbox_page, task_summary
from ato.store import Store
from ato.request_journal import Journal, request_arguments
from ato.task_arguments import ACCEPTANCE, KEY, OPERATIONS, validate_arguments
from ato.task_contract import is_parent_spec
from ato.workflows import collaboration, local_tasks
from ato.workflows.interfaces import EVIDENCE_READS, PARENT_CONTROLS, evidence_operation


class _Parser(argparse.ArgumentParser):
    def __init__(self, *args, **kwargs):
        super().__init__(*args, allow_abbrev=False, **kwargs)

    def error(self, message):
        raise TaskError("USAGE")


class _Once(argparse.Action):
    def __call__(self, parser, namespace, values, option_string=None):
        if hasattr(namespace, self.dest):
            parser.error("repeated option")
        setattr(namespace, self.dest, True if self.nargs == 0 else values)


def _opt(parser, name: str, *, required: bool = False, flag: bool = False) -> None:
    parser.add_argument("--" + name, action=_Once, default=argparse.SUPPRESS,
                        required=required, **({"nargs": 0} if flag else {}))


def _parse_timeout_seconds(value: str) -> int:
    detail = "--timeout-seconds is deprecated and accepts a nonnegative base-10 integer."
    require(re.fullmatch(r"[0-9]+", value) is not None, "USAGE", detail=detail)
    try:
        return legacy_timeout(int(value, 10), "USAGE")
    except ValueError:
        raise TaskError("USAGE", detail=detail) from None


def build_parser() -> _Parser:
    parser = _Parser(prog="ato", description="Submit and manage durable agent tasks in isolated Git worktrees.")
    parser.add_argument("--version", action="version", version=f"ato {__version__}")
    daily = parser.add_subparsers(dest="operation", required=True)

    def cmd(group, name: str, desc: str, identity: str | None = None):
        sub = group.add_parser(name, help=desc, description=desc)
        if identity:
            sub.add_argument(identity)
        return sub

    def spec_opts(sub):
        _opt(sub, "repo", required=True)
        _opt(sub, "spec", required=True)

    def listener_opts(sub, *, tls=False):
        for option in ("host", "port", "uds"):
            _opt(sub, option)
        if tls:
            for option in ("tls-cert", "tls-key"):
                _opt(sub, option)

    serve = cmd(daily, "serve", "Serve authenticated REST and MCP Streamable HTTP (requires server extra).")
    _opt(serve, "config", required=True)
    listener_opts(serve)
    mcp = cmd(daily, "mcp", "Serve MCP over local stdio with an explicitly configured principal.")
    _opt(mcp, "config", required=True)
    _opt(mcp, "stdio", required=True, flag=True)

    cluster = cmd(daily, "cluster", "Optional shared PostgreSQL control plane.")
    csub = cluster.add_subparsers(dest="subcommand", required=True)
    for name in ("init", "migrate", "configure", "serve", "mcp", "scheduler"):
        entry = cmd(csub, name, "Cluster " + name + "; uses explicit administrator configuration.")
        _opt(entry, "config", required=True)
        if name == "migrate":
            _opt(entry, "confirm", required=True, flag=True)
        if name == "configure":
            _opt(entry, "expected-policy-sha256", required=True)
            _opt(entry, "confirm", required=True, flag=True)
        if name == "serve":
            listener_opts(entry, tls=True)
    # This manifest contains stdlib schemas only; ordinary local commands do not import a database driver.
    from ato.cluster.service import CLUSTER_OPERATIONS
    for name, (_, shape, description) in CLUSTER_OPERATIONS.items():
        entry = cmd(csub, name.replace("_", "-") if name in collaboration.OPERATIONS or name.startswith("runtime_") else name, description)
        _opt(entry, "config", required=True)
        for field, rule in shape["properties"].items():
            _opt(entry, field.replace("_", "-"), required=field in shape["required"],
                 flag=rule["type"] == "boolean")
    node = cmd(daily, "node", "Run a persistent execution node with dedicated ATO_HOME/CODEX_HOME.")
    nsub = node.add_subparsers(dest="subcommand", required=True)
    entry = cmd(nsub, "serve", "Serve authenticated node protocol v1; does not migrate the database.")
    _opt(entry, "config", required=True)
    listener_opts(entry, tls=True)

    run = cmd(daily, "run", "Submit a task specification.")
    spec_opts(run)
    _opt(run, "foreground", flag=True)
    _opt(run, "request-id")

    guest_test = daily.add_parser("guest-test", usage="ato guest-test -- COMMAND [ARG ...]",
                                  help="Run a command in the configured macOS test VM.",
                                  description="Run from a Git worktree root and stream output from the macOS test VM.")
    guest_test.add_argument("command", nargs=argparse.REMAINDER, metavar="COMMAND [ARG ...]")

    listing = cmd(daily, "list", "List standalone, parent and child tasks.")
    for option in ("repo", "parent-task-id", "cursor", "limit"):
        _opt(listing, option)
    status = cmd(daily, "status", "Read task and execution status.", "task_id")
    _opt(status, "check-history", flag=True)
    _opt(status, "child-task-id")
    _opt(cmd(daily, "stop", "Request durable STOP for a task.", "task_id"), "request-id")

    res = cmd(daily, "resume", "Resume an eligible task or a selected child.", "task_id")
    _opt(res, "foreground", flag=True)
    for option in ("timeout-seconds", "child-task-id", "request-id"):
        _opt(res, option)

    # Use the same operation names and fields as REST/OpenAPI and MCP discovery.
    for operation in sorted(collaboration.OPERATIONS | {"recover"}):
        _, shape, description = OPERATIONS[operation]
        entry = cmd(daily, operation.replace("_", "-"), description, "task_id")
        for field in shape["properties"]:
            if field != "task_id":
                _opt(entry, field.replace("_", "-"), required=field in shape["required"])

    queue = cmd(daily, "inbox", "Read pending human questions.")
    for option in ("task-id", "child-task-id", "cursor", "limit"):
        _opt(queue, option)
    answer = cmd(daily, "answer", "Record an answer to a pending question.", "question_id")
    _opt(answer, "answer", required=True)
    for option in ("task-id", "child-task-id", "request-id"):
        _opt(answer, option)
    accept = cmd(daily, "accept", "Record human acceptance.", "task_id")
    for option in ("evidence", "child-task-id", "product-id", "run-id", "generation", "input-sha256", "request-id"):
        _opt(accept, option)
    resolve = cmd(daily, "resolve", "Record a resolved task integration commit.", "task_id")
    _opt(resolve, "commit", required=True)
    _opt(resolve, "child-task-id")
    _opt(resolve, "request-id")

    project = cmd(daily, "project", "Repository, diff, check, and worktree operations.")
    psub = project.add_subparsers(dest="subcommand", required=True)
    spec_opts(cmd(psub, "validate", "Validate and preview a task specification."))
    diff = cmd(psub, "diff", "Inspect repository changes for a task.", "task_id")
    _opt(diff, "stat", flag=True)
    _opt(diff, "child-task-id")
    timeline = cmd(psub, "trace", "Read recent task events or page forward by event ID.", "task_id")
    for option in ("child-task-id", "cursor", "limit"):
        _opt(timeline, option)
    history = cmd(psub, "reviews", "Read paginated review evidence, including responses and revised_findings for cross-review.", "task_id")
    for name in ("group-id", "member-id", "review-id", "section", "cursor", "limit", "child-task-id"):
        _opt(history, name)
    evidence = cmd(psub, "evidence", "Read retained task evidence.", "task_id")
    for option in ("child-task-id", "section", "cursor", "limit", "group-id", "member-id", "review-id", "review-section"):
        _opt(evidence, option)
    _opt(evidence, "stat", flag=True)
    _opt(evidence, "check-history", flag=True)
    recheck = cmd(psub, "recheck", "Re-run frozen checks and the configured reviewer.", "task_id")
    _opt(recheck, "checks-only", flag=True)
    _opt(recheck, "implementation-product")
    _opt(cmd(psub, "cleanup", "Commit accepted changes to branch and remove worktree.", "task_id"),
         "confirm", required=True, flag=True)

    agent = cmd(daily, "agent", "Adapter diagnostics, reviewer selection, and user questions.")
    asub = agent.add_subparsers(dest="subcommand", required=True)
    doctor = cmd(asub, "doctor", "Inspect installed agent CLI capabilities.")
    _opt(doctor, "probe-versions", flag=True)
    doctor.add_argument("--probe-dsh-provider", choices=("workspace-write", "read-only"),
                        help="Explicitly run a live DSH request in this sandbox mode.")
    cmd(asub, "binding", "Read task origin and reviewer configuration.", "task_id")
    rev = cmd(asub, "reviewer", "Update a task reviewer; panels require --reviewer-id for an existing member.", "task_id")
    _opt(rev, "kind", required=True)
    _opt(rev, "reviewer-id")
    _opt(rev, "model")
    _opt(rev, "effort")
    _opt(rev, "evidence")
    ask = cmd(asub, "ask", "Record a question for the user.", "task_id")
    for field in ("kind", "question", "reason"):
        _opt(ask, field, required=True)
    _opt(ask, "continuation")
    _opt(ask, "purpose-ref")

    system = cmd(daily, "system", "Runtime diagnostics and Observer controls.")
    ssub = system.add_subparsers(dest="subcommand", required=True)
    cmd(ssub, "status", "Read runtime, observer, and notification status.")
    cmd(ssub, "runtime-status", "Read runtime identity and drain inventory.")
    _opt(cmd(ssub, "drain", "Persist drain or reopen new execution admission."), "mode", required=True)
    migration = cmd(ssub, "notification-schema", "Upgrade or roll back the local notification schema after drain.")
    _opt(migration, "mode", required=True)
    _opt(cmd(ssub, "notification-policy", "Read notification policy and mute status."), "repo")
    cmd(ssub, "observer-start", "Start the background Observer/Watchdog daemon.")
    cmd(ssub, "observer-stop", "Stop the background Observer/Watchdog daemon.")
    return parser


def _journal(tasks):
    return Journal.for_task_db(tasks.db_file)


def _task_args(args, operation, *, exclude=()):
    rules = OPERATIONS[operation][1]["properties"]
    params = {key: value for key, value in vars(args).items() if key in rules and key not in exclude}
    for key, value in params.items():
        if rules[key]["type"] == "integer" and type(value) is not int:
            require(isinstance(value, str) and re.fullmatch(r"[0-9]{1,19}", value), "USAGE")
            params[key] = int(value)
    if isinstance(params.get("materials"), str):
        params["materials"] = parse_materials(params["materials"])
    return validate_arguments(operation, params)


def parse_materials(value):
    document = strict_json('{"materials":' + value + '}')
    require(set(document) == {"materials"}, "USAGE")
    return document["materials"]


def _standalone_acceptance_note(args):
    require(not any(hasattr(args, key) for key in ACCEPTANCE), "USAGE")
    if getattr(args, "evidence", None):
        return read_regular_file(args.evidence, code="INVALID_EVIDENCE")[1]
    return None


def dispatch(args, *, store: Store | None = None, worker_runner=None, reviewer_runner=None):
    if args.operation in {"cluster", "node"}:
        from ato.cluster.entrypoints import run
        return run(args)
    if args.operation in {"serve", "mcp"}:
        from ato.server.entrypoints import run
        return run(args)
    op = args.operation.replace("-", "_")
    timeout = _parse_timeout_seconds(args.timeout_seconds) if op == "resume" and hasattr(args, "timeout_seconds") else None
    sub = getattr(args, "subcommand", None)
    if op == "system" and sub == "notification-schema":
        require(args.mode in {"upgrade", "rollback"}, "USAGE")
        if args.mode == "upgrade":
            from ato.store import SCHEMA_VERSION
            Store(store.db_file if store else None, migrate_notifications=True)
            return {"schema_version": SCHEMA_VERSION}
        (store if store is not None else Store()).rollback_notification_schema()
        return {"schema_version": 5}
    st = store if store is not None else Store()
    if op == "run" or (op == "project" and sub == "validate"):
        path, content = read_regular_file(args.spec, code="INVALID_SPEC")
        raw = strict_json(content, "INVALID_JSON")
        parent_spec = is_parent_spec(raw)
        if op == "project":
            if parent_spec:
                return local_tasks.validate(args.repo, raw, spec_directory=path.parent)
            norm = normalize_spec_document(args.repo, raw, spec_directory=path.parent)
            executor.require_dsh_worker(norm.document["worker_contract"])
            return norm.preview()
        foreground = getattr(args, "foreground", False)
        key = getattr(args, "request_id", None)
        if parent_spec:
            require(not foreground, "TASK_CONTROL_UNSUPPORTED")
            return local_tasks.submit(st, args.repo, raw, key=key or new_id("request"),
                owner="@local", spec_directory=path.parent, journal=_journal(st) if key else None)
        request = None
        if key:
            bound = normalize_repository(args.repo)
            arguments = request_arguments(
                {"repo": bound.root, "spec": raw, "spec_directory": str(path.parent), "foreground": foreground},
                repository=bound,
            )
            request = local_application.LocalRequest(_journal(st), "@local", key, "cli", arguments)
        return local_application.submit(
            st, lambda: normalize_spec_document(args.repo, raw, spec_directory=path.parent),
            request=request, foreground=foreground, worker_runner=worker_runner, reviewer_runner=reviewer_runner,
        )["data"]

    if op == "list":
        repo_key = normalize_repository(args.repo).key if getattr(args, "repo", None) else None

        def summarize(task):
            if repo_key and task["repo_key"] != repo_key:
                return None
            return {**task_summary(task, repo=task["repo_root"]),
                    **({"legacy_advisory_completion": True} if task["legacy_advisory_completion"] else {})}

        return local_tasks.list_tasks(local_tasks.engine_for(st), _task_args(args, op, exclude={"repo"}),
            standalone_summary=summarize,
            parent_repo=lambda row: row["spec"]["repo_root"] if not repo_key or row["spec"]["repo_key"] == repo_key else None)

    if op == "answer":
        question = st.get_question(args.question_id)
        if not hasattr(args, "task_id"):
            args.task_id = question["task_id"]

    if hasattr(args, "task_id"):
        engine = local_tasks.engine_for(st)
        parent = local_tasks.resolve(engine.store, args.task_id)
        if parent:
            local_tasks.require_local(parent)
            operation = sub if op == "project" else op
            supported = {"status", "inbox"} | PARENT_CONTROLS | EVIDENCE_READS | collaboration.OPERATIONS
            require(op != "agent" and operation in supported and not getattr(args, "foreground", False),
                    "TASK_CONTROL_UNSUPPORTED", parent["id"])
            params = vars(args).copy()
            if op == "resume" and timeout is not None:
                params["timeout_seconds"] = timeout
            if operation == "accept" and "evidence" in params:
                try:
                    params["evidence"] = read_regular_file(params["evidence"], code="INVALID_EVIDENCE")[1].decode()
                except UnicodeDecodeError:
                    raise TaskError("INVALID_EVIDENCE", parent["id"]) from None
            if op == "answer" and params["task_id"] == parent["id"] and "child_task_id" not in params:
                params["child_task_id"] = question["task_id"]
            if operation in PARENT_CONTROLS:
                params.setdefault("request_id", new_id("request"))
            parsed = argparse.Namespace(**params)
            return local_tasks.call(engine, parent, operation, _task_args(parsed, operation, exclude={"foreground"}),
                                    actor="@local", journal=_journal(st) if getattr(args, "request_id", None) else None)
        require(not hasattr(args, "child_task_id"), "USAGE")
        require(st.get_task(args.task_id)["origin_kind"] not in {"workflow", "child_task"}, "LEGACY_TASK_STATE")

    if op in collaboration.OPERATIONS:
        return local_application.material(st, op, st.get_task(args.task_id), _task_args(args, op),
                                          actor="@local", origin="cli")
    if op in {"stop", "resume", "answer", "accept", "recover"}:
        params = {key: value for key, value in vars(args).items() if key != "operation"}
        key = params.get("request_id")
        request = (local_application.LocalRequest(
            _journal(st), "@local", key, "cli", request_arguments(params),
        ) if key else None)
        if op == "recover":
            _task_args(args, "recover")
        return local_application.control(
            st, op, args.task_id, {**params, "timeout_seconds": timeout}, request=request,
            acceptance_note=lambda: _standalone_acceptance_note(args), status_after_acceptance=True,
            foreground=getattr(args, "foreground", False), worker_runner=worker_runner, reviewer_runner=reviewer_runner,
        )["data"]

    if op == "status":
        return {"role": "standalone", "backend": "local", "parent_task_id": None, "execution_node_id": None,
                **executor.task_status_view(st, args.task_id, include_check_history=getattr(args, "check_history", False))}
    if op == "inbox":
        st_args = vars(args)
        requests = inbox.list_inbox(st)["requests"]
        engine = local_tasks.engine_for(st)
        requests = [row for row in requests if (
            row["task_id"] == args.task_id if "task_id" in st_args else
            not (binding := engine.store.member(row["task_id"])) or
            (binding["id"].startswith("task-") and not binding["state"].get("cluster_mirror")))]
        if "task_id" in st_args:
            options = _task_args(args, "inbox")
        else:
            require("child_task_id" not in st_args, "USAGE")
            options = _task_args(argparse.Namespace(**{**st_args, "task_id": new_id("task")}), "inbox")
        return inbox_page(requests, options)
    if op == "resolve":
        raise TaskError("TASK_CONTROL_UNSUPPORTED", args.task_id)

    if op == "project":
        if sub == "evidence":
            section, options = evidence_operation("evidence", _task_args(args, "evidence"))
            if section in {"manifest", "execution"}:
                return executor.task_status_view(st, args.task_id, include_check_history=options.get("check_history", False))
            if section in runtime_usage.SECTIONS:
                st.get_task(args.task_id)
                return {"task_id": args.task_id, **runtime_usage.read(st, args.task_id, section, options)}
            require(section in {"reviews", "trace", "diff"}, "TASK_CONTROL_UNSUPPORTED", args.task_id)
            nested = argparse.Namespace(**{**options, "operation": "project", "subcommand": section})
            return dispatch(nested, store=st)
        if sub == "diff":
            task = st.get_task(args.task_id)
            diff = product.collect_diff(task, include_patch=not getattr(args, "stat", False))
            return {
                **diff_metadata(task),
                "status": "blocked" if task["legacy_advisory_completion"] else task["status"],
                **diff,
            }
        if sub == "reviews":
            opts = {key: getattr(args, key) for key in
                    ("group_id", "member_id", "review_id", "section", "cursor", "limit") if hasattr(args, key)}
            for key in ("group_id", "review_id", "cursor", "limit"):
                if key in opts:
                    require(type(opts[key]) is int or re.fullmatch(r"[0-9]{1,19}", opts[key]) is not None, "USAGE")
                    opts[key] = int(opts[key])
            return joint_review.reviews(st, args.task_id, **opts)
        if sub == "trace":
            st.get_task(args.task_id)
            return {"task_id": args.task_id, **trace(st, args.task_id, _task_args(args, "trace"))}
        if sub == "recheck":
            return executor.recheck(
                st, args.task_id, checks_only=getattr(args, "checks_only", False),
                reviewer_runner=reviewer_runner,
                implementation_product=getattr(args, "implementation_product", None),
            )
        if sub == "cleanup":
            return executor.cleanup(st, args.task_id)

    if op == "agent":
        if sub == "doctor":
            return doctor_all(probe_versions=getattr(args, "probe_versions", False),
                              probe_dsh_provider=getattr(args, "probe_dsh_provider", None))
        if sub == "binding":
            task = st.get_task(args.task_id)
            return {
                "task_id": task["id"],
                "origin_kind": task["origin_kind"],
                "origin_session_id": task["origin_session_id"],
                "worker": task["spec"]["worker_contract"].get("agent"),
                "reviewer": task["reviewer"],
            }
        if sub == "reviewer":
            task = st.get_task(args.task_id)
            require(args.kind in REVIEWER_KINDS, "INVALID_SPEC")
            effort = getattr(args, "effort", None)
            require(effort in EFFORTS, "INVALID_SPEC")
            agent_cfg = {"kind": args.kind}
            if getattr(args, "model", None):
                agent_cfg["model"] = args.model
            if effort:
                agent_cfg["effort"] = effort
            existing = copy.deepcopy(task.get("reviewer") or {"session_mode": "fresh_only", "max_review_rounds": DEFAULT_MAX_REVIEW_ROUNDS, "checklist": [], "design_docs": []})
            mid = getattr(args, "reviewer_id", None)
            if joint_review.is_panel(existing):
                require(mid is not None, "USAGE", detail="Panel editing requires --reviewer-id ID; members cannot be added or removed.")
                selected = next((m for m in existing["members"] if m["id"] == mid), None)
                require(selected is not None, "INVALID_SPEC", detail="Unknown reviewer member ID.")
            else:
                require(mid is None, "USAGE", detail="--reviewer-id is only valid for a panel.")
                selected = existing
            selected["agent"] = agent_cfg
            selected["allowed_kinds"] = sorted(set(selected.get("allowed_kinds") or []) | {args.kind})
            existing["design_docs"] = [d["path"] for d in existing.get("design_docs", [])]
            existing = _normalize_reviewer(existing, Path(task["repo_root"]), task["base_commit"])
            st.set_reviewer(args.task_id, existing, expected_revision=task["revision"])
            return {"task_id": args.task_id, "reviewer": existing}
        if sub == "ask":
            q = inbox.ask_question(
                st, args.task_id, kind=args.kind, question=args.question, reason=args.reason,
                continuation=getattr(args, "continuation", None),
                purpose_ref=getattr(args, "purpose_ref", None),
            )
            return {"request_id": q["id"], "task_id": q["task_id"], "state": q["state"]}

    if op == "system":
        if sub == "drain":
            require(args.mode in {"drain", "open"}, "USAGE")
            return runtime_control.set_drain(st, args.mode == "drain", "local_operator")
        if sub == "runtime-status":
            return runtime_control.local_report(st)
        if sub == "status":
            return {
                "schema_version": 2,
                "version": __version__,
                "state_dir": str(config.state_dir()),
                "observer": observer.observer_status(),
                "runtime": runtime_control.local_report(st),
                "notifications": st.notification_counts(),
            }
        if sub == "notification-policy":
            settings = config.load_settings()
            repo_root = normalize_repository(args.repo).root if getattr(args, "repo", None) else None
            return {
                "notifications_enabled": bool(settings.get("notifications_enabled", True)),
                "muted_repos": settings.get("muted_repos", []),
                "repo": repo_root,
                "repo_muted": config.is_repo_muted(repo_root, settings) if repo_root else None,
            }
        if sub == "observer-start":
            return observer.start_daemon(st.db_file)
        if sub == "observer-stop":
            return observer.stop_daemon()

    raise TaskError("USAGE")


def main(argv: list[str] | None = None, *, store: Store | None = None,
         worker_runner=None, reviewer_runner=None) -> int:
    command_args = sys.argv[1:] if argv is None else argv
    mcp_command = bool(command_args) and (command_args[0] == "mcp" or command_args[:2] == ["cluster", "mcp"])
    try:
        args = build_parser().parse_args(argv)
        if args.operation == "guest-test":
            from ato import guest_test
            return guest_test.cli(args.command)
        if hasattr(args, "task_id"):
            require_id(args.task_id, "task")
        if hasattr(args, "question_id"):
            require_id(args.question_id, "request")
        if hasattr(args, "request_id") and args.operation != "cluster":
            require(re.fullmatch(KEY["pattern"], args.request_id), "USAGE")
        data = dispatch(args, store=store, worker_runner=worker_runner, reviewer_runner=reviewer_runner)
        if args.operation in {"serve", "mcp", "node"} or (args.operation == "cluster" and args.subcommand in {"serve", "mcp", "scheduler"}):
            return 0
        output = json.dumps(result_envelope(data=data), ensure_ascii=False, allow_nan=False)
        code = 0
    except TaskError as exc:
        output = json.dumps(result_envelope(error=exc), ensure_ascii=False)
        code = exc.exit_code
    except KeyboardInterrupt:
        err = TaskError("STOPPED")
        output, code = json.dumps(result_envelope(error=err)), err.exit_code
    except Exception:
        err = TaskError("INTERNAL_ERROR")
        output, code = json.dumps(result_envelope(error=err)), err.exit_code
    # Never contaminate an MCP stdout protocol stream with CLI diagnostics.
    print(output, file=sys.stderr if mcp_command else sys.stdout)
    return code


if __name__ == "__main__":
    raise SystemExit(main())
