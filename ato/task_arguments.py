"""Task operation discovery and shallow argument validation shared by transports."""
import re

from ato.joint_review import REVIEW_SECTIONS
from ato.spec import (ID_TOKEN, MAX_CHILD_GENERATION, MAX_ID_LENGTH, MAX_WORKER_TIMEOUT_SECONDS,
                      MIN_WORKER_TIMEOUT_SECONDS, require)
from ato.task_contract import ALIAS, integer, schema, submission_schema, text


MEMBER_PATTERN = "^" + ID_TOKEN.pattern + "$"
TEXT = {"type": "string", "minLength": 1}
TASK = {"type": "string", "pattern": "^task-[0-9a-f]{32}$"}
KEY = {"type": "string", "pattern": "^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$"}
CURSOR = {"type": "string", "pattern": TASK["pattern"], "maxLength": 37}
CHILD = {"child_task_id": TASK}
RANGE = {"cursor": integer(0, 2**63 - 1), "limit": integer(1, 100)}
ACCEPTANCE = {"product_id": text(72, pattern="^product-[0-9a-f]{64}$"),
              "run_id": text(36, pattern="^run-[0-9a-f]{32}$"), "generation": integer(0, MAX_CHILD_GENERATION),
              "input_sha256": text(64, pattern="^[0-9a-f]{64}$")}
SPEC = schema({"repo": TEXT, "spec": submission_schema(mcp=False)}, ("repo", "spec"))
OPERATIONS = {
    "runtime_status": ("maintain", schema(), "Read witnessed service identity, compatibility and drain inventory."),
    "runtime_drain": ("maintain", schema({"mode": {"type": "string", "enum": ["drain", "open"]},
                                          "request_id": KEY}, ("mode", "request_id")),
                      "Persist a runtime admission drain or reopen admission."),
    "repositories": ("read", schema(), "List repository aliases available to this principal."),
    "validate": ("control", SPEC, "Validate an inline spec naming an allowed repository alias."),
    "submit": ("control", schema({**SPEC["properties"], "request_id": KEY}, ("repo", "spec", "request_id")),
               "Submit asynchronously. Poll status; submission is not completion. Trusted controllers only."),
    "list": ("read", schema({"repo": TEXT, "parent_task_id": TASK, "cursor": CURSOR, "limit": integer(1, 100)}),
             "List authorized standalone tasks, parents and children. Filter children by parent_task_id."),
    "status": ("read", schema({"task_id": TASK, **CHILD, "check_history": {"type": "boolean"}}, ("task_id",)),
               "Read current task, run, check, reviewer, STOP and opt-in host Git finalization facts."),
    "diff": ("read", schema({"task_id": TASK, **CHILD, "stat": {"type": "boolean"}}, ("task_id",)), "Read bounded task changes."),
    "reviews": ("read", schema({"task_id": TASK, **CHILD, "group_id": integer(1, 2**63 - 1),
                                "review_id": integer(1, 2**63 - 1),
                                "member_id": {"type": "string", "pattern": MEMBER_PATTERN},
                                "section": {"type": "string", "enum": list(REVIEW_SECTIONS)},
                                "cursor": integer(0, 2**63 - 1), "limit": integer(1, 20)}, ("task_id",)),
                "Read paginated review history. Cross-review groups support responses and per-member revised_findings, revised_checked_items and revised_residual_risks."),
    "trace": ("read", schema({"task_id": TASK, **CHILD}, ("task_id",)), "Read the bounded task event timeline, including host Git finalization receipts when enabled."),
    "stop": ("control", schema({"task_id": TASK, "request_id": KEY}, ("task_id", "request_id")), "Request durable STOP."),
    "recover": ("human", schema({"task_id": TASK, **CHILD, "request_id": KEY,
        "run_id": {"type": "string", "pattern": "^run-[0-9a-f]{32}$"}, "recovery_token": text(64, pattern="^[0-9a-f]{64}$"),
        "evidence_sha256": text(64, pattern="^[0-9a-f]{64}$")},
        ("task_id", "request_id", "run_id", "recovery_token", "evidence_sha256")),
        "Record a human reconciliation of the specific unknown execution or input delivery. Does not resume."),
    "resume": ("control", schema({"task_id": TASK, **CHILD, "request_id": KEY,
                                 "timeout_seconds": integer(MIN_WORKER_TIMEOUT_SECONDS, MAX_WORKER_TIMEOUT_SECONDS)},
                                ("task_id", "request_id")), "Resume an eligible task. A pending or blocked host Git finalization retries only the verified publication."),
    "input_add": ("control", schema({"task_id": TASK, **CHILD, "request_id": KEY, "text": text(8192),
        "materials": {"type": "array", "maxItems": 8, "items": {
            "type": "object", "minProperties": 1, "additionalProperties": False,
            "properties": {"path": text(512), "commit": text(64, pattern="^[0-9a-f]{40}(?:[0-9a-f]{24})?$")}}}},
        ("task_id", "request_id", "text")), "Persist bounded task material. An enabled native turn can receive it before the next run."),
    "input_list": ("read", schema({"task_id": TASK, **CHILD, **RANGE}, ("task_id",)),
                   "Read ordered task input records and inspect status for snapshot and pending revisions."),
    "receipts": ("read", schema({"task_id": TASK, "consumer": KEY, **RANGE}, ("task_id", "consumer")),
                 "Read a parent receipt page. Omit cursor to start at the consumer's acknowledged position."),
    "receipt_ack": ("control", schema({"task_id": TASK, "consumer": KEY, "request_id": KEY,
                    "cursor": integer(1, 2**63 - 1), "receipt_id": text(72, pattern="^receipt-[0-9a-f]{64}$")},
                   ("task_id", "consumer", "request_id", "cursor", "receipt_id")),
                   "Acknowledge processing through a receipt cursor for this parent, principal and consumer."),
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
        "section": {"type": "string", "enum": ["manifest", "history", "spec", "execution", "diff", "reviews", "trace", "runtime", "usage", "incidents"]},
        "review_section": {"type": "string", "enum": list(REVIEW_SECTIONS)},
        "stat": {"type": "boolean"}, "check_history": {"type": "boolean"},
        "cursor": integer(0, 2**63 - 1), "limit": integer(1, 20),
        "group_id": integer(1, 2**63 - 1), "review_id": integer(1, 2**63 - 1),
        "member_id": text(MAX_ID_LENGTH, pattern=MEMBER_PATTERN)}, ("task_id",)),
        "Read task evidence. Select a child by task ID or use the parent for final acceptance evidence."),
}
MUTATIONS = frozenset({"runtime_drain", "submit", "resume", "recover", "stop", "answer", "accept", "resolve", "input_add", "receipt_ack"})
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
        types = {"string": str, "object": dict, "boolean": bool, "integer": int, "array": list}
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
    if operation == "input_add":
        args.setdefault("materials", [])
    return args
