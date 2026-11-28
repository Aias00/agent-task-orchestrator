"""Workflow command group; local CLI is the operator/human boundary."""
from __future__ import annotations

import re

from ato import config
from ato.adapters.base import has_secret, secret_values
from ato.spec import normalize_repository, read_regular_file, require, strict_json
from ato.workflows import daemon
from ato.workflows.engine import Engine
from ato.workflows.interfaces import evidence, summary
from ato.workflows.spec import digest, normalize


def add_commands(daily, cmd, opt):
    group = cmd(daily, "workflow", "Frozen DAG workflow submission, controls and evidence.")
    sub = group.add_subparsers(dest="subcommand", required=True)
    for name in ("validate", "submit"):
        parser = cmd(sub, name, "Validate/submit a workflow specification.")
        opt(parser, "repo", required=True)
        opt(parser, "spec", required=True)
        if name == "submit":
            opt(parser, "key", required=True)
    parser = cmd(sub, "list", "List persisted workflows.")
    opt(parser, "repo")
    opt(parser, "cursor")
    opt(parser, "limit")
    for name in ("status", "stop", "resume", "tick", "accept", "resolve", "evidence"):
        parser = cmd(sub, name, "Workflow " + name + ".", "workflow_id")
        if name in ("accept", "resolve", "evidence"):
            opt(parser, "node-id", required=True)
        if name == "resume":
            opt(parser, "node-id")
        if name == "accept":
            opt(parser, "product-id", required=True)
            opt(parser, "evidence", required=True)
        if name == "resolve":
            opt(parser, "commit", required=True)
        if name == "evidence":
            for field in ("section", "cursor", "limit", "group-id", "member-id", "review-section"):
                opt(parser, field)
    cmd(sub, "serve", "Run the durable workflow driver in the foreground.")


def dispatch(args, tasks):
    engine = Engine(tasks)
    op = args.subcommand
    if op in {"validate", "submit"}:
        raw = strict_json(read_regular_file(args.spec)[1])
        require(not has_secret(raw, secret_values()), "INVALID_SPEC")
        if op == "validate":
            doc = normalize(args.repo, raw)
            return {"valid": True, "spec_sha256": digest(doc), "base_commit": doc["base_commit"],
                    "order": doc["order"], "max_parallel": doc["max_parallel"], "backend": "local"}
        require(re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}", args.key) is not None, "USAGE")
        view = engine.submit(args.repo, raw, key=args.key, origin=config.detect_submission_origin())
        daemon.start(tasks)
        return summary(view)
    if op == "serve":
        daemon.serve(tasks)
        return {"state": "driver_stopped"}
    if op == "list":
        for field in ("cursor", "limit"):
            require(re.fullmatch(r"[0-9]{1,10}", getattr(args, field, "0")) is not None, "USAGE")
        offset, limit = int(getattr(args, "cursor", 0)), int(getattr(args, "limit", 20))
        require(0 <= offset <= 2**31 and 1 <= limit <= 100, "USAGE")
        repo = normalize_repository(args.repo) if hasattr(args, "repo") else None
        rows = engine.store.list(limit=limit, offset=offset)
        return {"workflows": [summary(engine.view(row)) for row in rows
                              if repo is None or row["spec"]["repo_key"] == repo.key],
                "next_cursor": offset + len(rows) if len(rows) == limit else None}
    if op == "status":
        return summary(engine.status(args.workflow_id))
    if op == "evidence":
        fields = {key: getattr(args, key) for key in ("node_id", "section", "cursor", "limit", "group_id", "member_id", "review_section") if hasattr(args, key)}
        for key in ("cursor", "limit", "group_id"):
            if key in fields:
                require(re.fullmatch(r"[0-9]{1,19}", fields[key]) is not None, "USAGE")
                fields[key] = int(fields[key])
        return evidence(engine, engine.store.get(args.workflow_id), fields)
    if op == "stop":
        result = engine.stop(args.workflow_id)
    elif op == "resume":
        result = engine.resume(args.workflow_id, node_id=getattr(args, "node_id", None))
    elif op == "tick":
        result = engine.tick(args.workflow_id)
    elif op == "accept":
        result = engine.accept(args.workflow_id, node_id=args.node_id, product_id=args.product_id,
                               evidence=args.evidence, actor="local-human")
    else:
        result = engine.resolve(args.workflow_id, node_id=args.node_id, commit=args.commit)
    if op != "tick":
        daemon.start(tasks)
    return summary(result)
