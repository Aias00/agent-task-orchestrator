"""Core task submission discovery schemas.

Normalization remains authoritative for UTF-8 byte limits, Git bindings, unique
criterion IDs, allowed reviewer membership and normalized path uniqueness.
Schema validation must not run ahead of the journal's historical replay lookup.
"""
from ato.spec import (
    ALIAS_RE, COMMIT_RE, CRITERION_KINDS, CRITERION_REQUIRED, DEFAULT_MAX_ATTEMPTS,
    DEFAULT_MAX_NO_PROGRESS_ROUNDS, DEFAULT_MAX_REVIEW_ROUNDS, DEFAULT_REVIEWER_SESSION_MODE,
    DEFAULT_REVIEWER_TIMEOUT_SECONDS, DEFAULT_WORKER_KIND, DEFAULT_WORKER_SANDBOX,
    DEFAULT_WORKER_TIMEOUT_SECONDS, EFFORTS, GUARDRAIL_PATH_FIELDS, ID_TOKEN,
    MAX_ALIAS_LENGTH, MAX_ATTEMPTS, MAX_BASE_REF_LENGTH, MAX_CHECK_ARGV, MAX_CHECK_COMMANDS,
    MAX_CHILDREN, MAX_CRITERIA, MAX_CRITERION_DESCRIPTION_LENGTH, MAX_GUARDRAIL_PATHS, MAX_ID_LENGTH,
    MAX_NO_PROGRESS_ROUNDS, MAX_PANEL_MEMBERS, MAX_PARALLEL_CHILDREN, MAX_RELATIVE_PATH_LENGTH,
    MAX_REVIEW_CHECKLIST_ITEM_LENGTH, MAX_REVIEW_CHECKLIST_ITEMS, MAX_REVIEW_DESIGN_DOCS,
    MAX_REVIEW_ROUNDS, MAX_REVIEWER_TIMEOUT_SECONDS, MAX_SPEC_BYTES, MAX_WORKER_TIMEOUT_SECONDS,
    MIN_PANEL_MEMBERS, MIN_REVIEWER_TIMEOUT_SECONDS, MIN_WORKER_TIMEOUT_SECONDS, MODEL_RE,
    PARENT_CHILD_REQUIRED, PARENT_SPEC_REQUIRED, REVIEWER_KINDS, SESSION_MODES, SHARED_ENV_LINKS,
    TASK_SPEC_REQUIRED, WORKER_KINDS, WORKER_REQUIRED, WORKER_SANDBOXES, WORKER_TEXT_LIMITS,
)


def schema(properties=None, required=()):
    return {"type": "object", "properties": properties or {},
            "required": list(required), "additionalProperties": False}


def text(maximum, *, pattern=r"^(?=[\s\S]*\S)[^\u0000]+$"):
    return {"type": "string", "minLength": 1, "maxLength": maximum, "pattern": pattern}


def integer(minimum, maximum, **annotations):
    return {"type": "integer", "minimum": minimum, "maximum": maximum, **annotations}


def array(items, maximum, minimum=0, **annotations):
    return {"type": "array", "items": items, "minItems": minimum, "maxItems": maximum, **annotations}


def nullable(shape):
    return {**shape, "type": [shape["type"], "null"]}


ALIAS = text(MAX_ALIAS_LENGTH, pattern="^" + ALIAS_RE.pattern.replace(r"\Z", "$"))
RELATIVE_PATH = text(MAX_RELATIVE_PATH_LENGTH, pattern=r"^(?![/\\-])(?!.*\\)(?!\.{1,2}(?:/|$))(?!.*\/\.{1,2}(?:/|$))[^\u0000/]+(?:/[^\u0000/]+)*$")
RELATIVE_PATH["description"] = "Repository-relative path; no empty, dot, dot-dot or backslash segments."
MODEL = nullable(text(256, pattern="^" + MODEL_RE.pattern.replace(r"\Z", "$") + "$"))


def task_spec_schema(*, mcp: bool):
    """REST keeps historical optional defaults; new MCP submissions require timeouts."""
    worker_timeout = integer(MIN_WORKER_TIMEOUT_SECONDS, MAX_WORKER_TIMEOUT_SECONDS,
                             description="Worker execution deadline in seconds, not an MCP network timeout.")
    reviewer_timeout = integer(MIN_REVIEWER_TIMEOUT_SECONDS, MAX_REVIEWER_TIMEOUT_SECONDS)
    if not mcp:
        worker_timeout["default"] = DEFAULT_WORKER_TIMEOUT_SECONDS
        reviewer_timeout["default"] = DEFAULT_REVIEWER_TIMEOUT_SECONDS
    criterion = schema({
        "id": text(MAX_ID_LENGTH, pattern="^" + ID_TOKEN.pattern + "$"),
        "kind": {"type": "string", "enum": list(CRITERION_KINDS)},
        "description": text(MAX_CRITERION_DESCRIPTION_LENGTH),
        "checks": array(array(text(MAX_SPEC_BYTES, pattern=r"^[^\u0000]+$"), MAX_CHECK_ARGV, 1), MAX_CHECK_COMMANDS, 1),
    }, CRITERION_REQUIRED)
    # Manual checks may only carry an empty/falsy value in the existing normalizer.
    criterion["properties"]["checks"] = {"anyOf": [criterion["properties"]["checks"],
                                                     {"enum": [None, False, 0, "", [], {}]}]}
    criterion["allOf"] = [{
        "if": {"properties": {"kind": {"const": "command"}}},
        "then": {"required": ["checks"], "properties": {"checks": {"type": "array", "minItems": 1}}},
        "else": {"properties": {"checks": {"enum": [None, False, 0, "", [], {}]}}},
    }]
    worker = schema({
        **{field: text(limit) for field, limit in WORKER_TEXT_LIMITS.items()},
        "acceptance": array(criterion, MAX_CRITERIA, 1, description="Unique criterion IDs; command checks are argv arrays; manual criteria await human acceptance."),
        "agent": {**nullable(schema({"kind": {"type": "string", "enum": list(WORKER_KINDS)},
                                     "transport": {"type": "string", "const": "app_server", "description": "Optional Codex native stdio transport."},
                                     "model": {**MODEL, "description": "DSH uses a model alias registered on the execution node."}},
                                    ("kind",))), "default": {"kind": DEFAULT_WORKER_KIND}},
        "model": {**MODEL, "description": "Legacy model fallback; agent.model takes precedence."},
        "sandbox": {"type": "string", "enum": list(WORKER_SANDBOXES), "default": DEFAULT_WORKER_SANDBOX},
        "permissions": nullable(schema({
            "network_access": {"type": "boolean", "description": "Omit to retain the adapter/host policy. DSH requires remote provider access."},
            "writable_roots": array({"type": "string"}, 0, description="Inline submissions cannot choose writable roots; only an empty list is accepted."),
        })),
        "commit_on_completion": {
            "type": "boolean", "default": False,
            "description": "Standalone only. Authorize the execution host to commit the verified product to the task branch.",
        },
        "max_attempts": integer(1, MAX_ATTEMPTS, default=DEFAULT_MAX_ATTEMPTS),
        "max_no_progress_rounds": integer(1, MAX_NO_PROGRESS_ROUNDS, default=DEFAULT_MAX_NO_PROGRESS_ROUNDS),
        "timeout_seconds": worker_timeout,
        "memory": {"description": "Legacy compatibility field, ignored by normalization; does not load files or alter execution.", "deprecated": True},
    }, WORKER_REQUIRED + (("timeout_seconds",) if mcp else ()))
    reviewer = nullable(schema({
        "agent": schema({"kind": {"type": "string", "enum": list(REVIEWER_KINDS)}, "model": MODEL,
                         "effort": {"type": ["string", "null"], "enum": list(EFFORTS)}}, ("kind",)),
        "allowed_kinds": array({"type": "string", "enum": list(REVIEWER_KINDS)}, len(REVIEWER_KINDS), 1,
                               uniqueItems=True, description="Defaults to [agent.kind]; must include agent.kind."),
        "session_mode": {"type": "string", "enum": list(SESSION_MODES), "default": DEFAULT_REVIEWER_SESSION_MODE},
        "max_review_rounds": integer(1, MAX_REVIEW_ROUNDS, default=DEFAULT_MAX_REVIEW_ROUNDS),
        "timeout_seconds": reviewer_timeout,
        "checklist": array(text(MAX_REVIEW_CHECKLIST_ITEM_LENGTH), MAX_REVIEW_CHECKLIST_ITEMS, default=[]),
        "design_docs": array(RELATIVE_PATH, MAX_REVIEW_DESIGN_DOCS, default=[], description="Tracked repository blobs at base_ref, at most 1 MiB each; never arbitrary host files."),
    }, ("agent",) + (("timeout_seconds",) if mcp else ())))
    reviewer["description"] = "Omit or null to disable. codex_acpx requires fresh_only and host launcher model/effort defaults."
    reviewer["allOf"] = [{
        "if": {"type": "object", "required": ["agent"], "properties": {
            "agent": {"required": ["kind"], "properties": {"kind": {"const": "codex_acpx"}}}}},
        "then": {"properties": {"session_mode": {"const": "fresh_only"}, "agent": {
            "properties": {"model": {"type": "null"}, "effort": {"type": "null"}}}}},
    }]
    member = schema({"id": text(MAX_ID_LENGTH, pattern="^" + ID_TOKEN.pattern + "$"),
                     **{k: v for k, v in reviewer["properties"].items()
                        if k not in ("max_review_rounds", "design_docs")}},
                    ("id", "agent") + (("timeout_seconds",) if mcp else ()))
    member["allOf"] = reviewer["allOf"]
    panel = schema({"policy": {"type": "string", "enum": ["all"], "default": "all"},
                    **{k: reviewer["properties"][k] for k in ("max_review_rounds", "checklist", "design_docs")},
                    "cross_review": {"type": "boolean", "default": False,
                                     "description": "Exchange initial findings and collect revised verdicts. Requires one AGY and one Codex CLI member."},
                    "members": array(member, MAX_PANEL_MEMBERS, MIN_PANEL_MEMBERS, description="Unique stable IDs; independent sequential reviews, all required.")},
                   ("members",))
    panel["allOf"] = [{
        "if": {"required": ["cross_review"], "properties": {"cross_review": {"const": True}}},
        "then": {"properties": {"members": {
            "minItems": 2, "maxItems": 2,
            "allOf": [{"contains": {"properties": {"agent": {"properties": {"kind": {"const": kind}}}}}}
                      for kind in ("agy", "codex")],
        }}},
    }]
    reviewer = {"oneOf": [reviewer, panel]}
    guard_path = {**RELATIVE_PATH, "maxLength": MAX_RELATIVE_PATH_LENGTH + 1,
                  "description": "Repository-relative path, optional trailing slash; no control characters, .git segments or .codex/tasks subtree."}
    # Guardrails allow a trailing slash which normalization removes.
    guard_path["pattern"] = RELATIVE_PATH["pattern"].removesuffix("$") + "/?$"
    return schema({
        "schema_version": {"type": "integer", "const": 1},
        "repo": {**ALIAS, "description": "Must equal the outer repo alias returned by ato_repositories; never a filesystem path."},
        "base_ref": text(MAX_BASE_REF_LENGTH, pattern=r"^(?!-)[^\s\u0000-\u001f\u007f$`\\;&|<>()]+$"),
        "worker_contract": worker,
        "reviewer": reviewer,
        "worktree": nullable(schema({"shared_env_links": array(
            {"type": "string", "enum": sorted(SHARED_ENV_LINKS)}, len(SHARED_ENV_LINKS),
            uniqueItems=True, default=[])})),
        "guardrails": nullable(schema({name: array(guard_path, MAX_GUARDRAIL_PATHS, uniqueItems=True, default=[])
                                       for name in GUARDRAIL_PATH_FIELDS})),
    }, TASK_SPEC_REQUIRED)


PARENT_FIELDS = {"children", "max_parallel", "integration_node_id", "final_node_id"}


def is_parent_spec(raw):
    return bool(PARENT_FIELDS & raw.keys())


def submission_schema(*, mcp, cluster=False):
    single = task_spec_schema(mcp=mcp)
    task = task_spec_schema(mcp=True)
    fields = task["properties"]
    key = text(MAX_ID_LENGTH, pattern="^" + ID_TOKEN.pattern + "$")
    worker = fields["worker_contract"]
    workflow_worker = {**worker, "properties": {**worker["properties"],
        "commit_on_completion": {"type": "boolean", "const": False, "default": False,
                                 "description": "DAG roles use the workflow product protocol."}}}
    child = schema({"child_key": key, "depends_on": array(key, MAX_CHILDREN, uniqueItems=True),
                    "worker_contract": workflow_worker, "reviewer": fields["reviewer"]},
                   PARENT_CHILD_REQUIRED)
    properties = {name: fields[name] for name in
                  ("schema_version", "repo", "base_ref", "worker_contract", "reviewer", "guardrails")}
    properties["worker_contract"] = {**workflow_worker,
        "description": "Parent constraints and final acceptance. This contract launches no generating worker."}
    properties.update(children=array(child, MAX_CHILDREN, 1), max_parallel=integer(1, MAX_PARALLEL_CHILDREN))
    required = list(PARENT_SPEC_REQUIRED)
    if cluster:
        commit = text(64, pattern="^" + COMMIT_RE.pattern + "$")
        single["properties"]["base_ref"] = properties["base_ref"] = commit
        properties.update(integration_node_id=ALIAS, final_node_id=ALIAS)
        required += ["integration_node_id", "final_node_id"]
        child["properties"]["execution_node_id"] = ALIAS
        child["required"].append("execution_node_id")
    parent = schema(properties, required)
    return {**schema({**properties, **single["properties"]}, single["required"]), "oneOf": [single, parent],
            "description": "A standalone task or a parent task with children and explicit execution timeouts."}
