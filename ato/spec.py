"""Task specification validation, error taxonomy, and review verdict contracts."""
from __future__ import annotations

from dataclasses import dataclass
import hashlib
import json
import math
import os
from pathlib import Path
import re
import subprocess
import uuid

from ato import config


ERRORS: dict[int, dict[str, str]] = {
    2: {
        "USAGE": "Invalid command arguments.",
        "INVALID_ID": "Invalid identifier.",
        "INVALID_REPO": "The repository binding is invalid.",
        "INVALID_JSON": "Invalid JSON document.",
        "UNSUPPORTED_VERSION": "Unsupported schema version.",
        "INVALID_SPEC": "Invalid task specification.",
        "INVALID_EVIDENCE": "Invalid evidence.",
        "UNSUPPORTED_CAPABILITY": "The requested capability is unavailable.",
        "INVALID_SERVER_CONFIG": "Invalid server configuration or missing token environment variable.",
        "BODY_TOO_LARGE": "The request body exceeds the configured limit.",
        "METHOD_NOT_ALLOWED": "The HTTP method is not allowed.",
    },
    3: {
        "NOT_FOUND": "The requested record is unavailable.",
        "FORBIDDEN": "The operation is not permitted.",
        "AUTH_REQUIRED": "A valid bearer credential is required.",
    },
    4: {
        "LEGACY_TASK_STATE": "This record belongs to a retired orchestration format.",
        "TASK_ID_COLLISION": "A task identity is ambiguous.",
        "PARENT_TASK_CONTROL": "Use the parent task and select a child task where required.",
        "TASK_CONTROL_UNSUPPORTED": "The parent task's frozen contract does not support this operation.",
        "CLUSTER_TASK_CONFIG_REQUIRED": "Use the configured cluster task entrypoint for this task.",
        "CLUSTER_SCHEMA_MISMATCH": "Initialize or migrate the cluster schema explicitly with the matching release.",
        "LOCAL_SCHEMA_MISMATCH": "Upgrade the local notification schema explicitly with the matching release.",
        "CLUSTER_UNAVAILABLE": "Shared authority is unavailable; new dispatch is closed.",
        "LEASE_LOST": "The task lease or fencing epoch is no longer valid.",
        "NODE_UNAVAILABLE": "The configured execution node is unavailable; execution may continue.",
        "NODE_PROTOCOL_ERROR": "The execution node reply did not satisfy the RPC protocol.",
        "NODE_TIMEOUT": "The execution node request timed out. Execution may continue.",
        "NODE_AUTH_REQUIRED": "The execution node rejected the controller credential.",
        "NODE_IDENTITY_MISMATCH": "The response does not match the configured cluster and node identity.",
        "NODE_CAPACITY": "The selected node has no verified free capacity.",
        "BASE_COMMIT_UNAVAILABLE": "The fixed base commit is not available in the node repository.",
        "ARTIFACT_TOO_LARGE": "The complete artifact exceeds the export limit.",
        "RUNTIME_HANDOVER_INCOMPATIBLE": "The live process did not report a compatible runtime and startup identity.",
        "RUNTIME_DRAINING": "Maintenance drain blocks new execution admission.",
        "EXECUTION_UNKNOWN": "A submitted worker request has no verified outcome.",
        "INPUT_DELIVERY_UNKNOWN": "Live input may have reached its turn. Reconcile delivery before replay.",
        "CODEX_APP_UNSUPPORTED": "The Codex app-server failed its protocol or sandbox preflight.",
        "BUSY": "The record is busy or its state changed concurrently.",
        "NOT_RESUMABLE": "The task cannot resume.",
        "STOPPED": "The run was stopped.",
        "STALE_REQUEST": "The request is stale.",
        "BINDING_CHANGED": "The repository or worktree binding changed.",
        "DECISION_CONFLICT": "A different decision is already recorded.",
        "PRODUCT_CHANGED": "The bound product changed.",
        "GUARDRAIL_VIOLATION": "The product violated a declared specification guardrail.",
        "INPUT_PENDING": "The current run did not cover the latest input. Resume the task when execution is verified idle.",
        "INPUT_TASK_COMPLETED": "This task has a completed result. Submit a new task for further input.",
        "INPUT_REBUILD_REQUIRED": "Explicitly resume the child to rebuild its generation before appending input.",
        "INPUT_LIMIT": "This task reached its input limit. Submit a new task for additional material.",
        "CHECKS_REQUIRED": "Current independent checks are required.",
        "IMPLEMENTATION_REQUIRED": "The current worker run has no completed implementation handoff.",
        "HOST_CHECK_ENVIRONMENT_BLOCKED": "The execution host could not run a frozen check in its environment.",
        "HOST_CHECK_EXECUTABLE_UNAVAILABLE": "A frozen check executable is unavailable on the execution host.",
        "HOST_FINALIZATION_PENDING": "The verified product is waiting for host Git finalization.",
        "HOST_GIT_SCOPE_UNSUPPORTED": "Host Git finalization is available for standalone tasks only.",
        "HOST_GIT_CONFLICT": "The task ref differs from the frozen base and the verified candidate.",
        "HOST_GIT_FAILED": "Host Git finalization could not publish the verified product.",
        "LAUNCH_FAILED": "The run failed to start.",
        "CLEANUP_BLOCKED": "Execution cleanup could not be verified.",
        "ACPX_DELIVERY_UNKNOWN": "An ACP review prompt may have been sent. Its outcome is unresolved.",
        "IDEMPOTENCY_CONFLICT": "The request key was already used with different arguments.",
        "REQUEST_UNRESOLVED": "The operation is in flight or its outcome is uncertain. Inspect task state; do not blindly replay with a new key.",
    },
    5: {
        "STATE_CORRUPT": "A trusted record could not be verified.",
        "INTERNAL_ERROR": "The operation could not be completed.",
    },
}
_ERROR_DETAILS = {code: (status, msg) for status, codes in ERRORS.items() for code, msg in codes.items()}

NODE_OBSERVATION_ERRORS = frozenset({"NODE_UNAVAILABLE", "NODE_TIMEOUT", "NODE_PROTOCOL_ERROR",
                                     "NODE_IDENTITY_MISMATCH", "NODE_AUTH_REQUIRED"})

MAX_ID_LENGTH = 128
MAX_ALIAS_LENGTH = 64
ID_TOKEN = re.compile(rf"[A-Za-z0-9][A-Za-z0-9_-]{{0,{MAX_ID_LENGTH - 1}}}")
ALIAS_RE = re.compile(rf"[A-Za-z0-9][A-Za-z0-9_-]{{0,{MAX_ALIAS_LENGTH - 1}}}\Z")
COMMIT_RE = re.compile(r"(?:[0-9a-f]{40}|[0-9a-f]{64})")
MODEL_RE = re.compile(
    r"(?=.{1,256}\Z)[A-Za-z0-9][A-Za-z0-9_.:/-]*"
    r"(?:\[[A-Za-z][A-Za-z0-9_-]*=[A-Za-z0-9_.:/-]+"
    r"(?:,[A-Za-z][A-Za-z0-9_-]*=[A-Za-z0-9_.:/-]+)*\])?"
)
WORKER_KINDS = ("codex", "claude", "cursor", "pi", "dsh")
WORKER_SANDBOXES = ("workspace-write", "read-only")
REVIEWER_KINDS = ("codex", "claude", "agy", "codex_acpx")
DEFAULT_MAX_REVIEW_ROUNDS = 10
MAX_REVIEW_ROUNDS = 50
DEFAULT_MAX_NO_PROGRESS_ROUNDS = 2
MAX_NO_PROGRESS_ROUNDS = 10
SESSION_MODES = ("fresh_only", "resume_if_supported", "require_resume")
EFFORTS = (None, "minimal", "low", "medium", "high", "xhigh", "max")
SHARED_ENV_LINKS = frozenset((".venv", "venv", "node_modules"))
SEVERITIES = ("blocker", "major", "minor", "nit")
CATEGORIES = ("security", "correctness", "architecture", "tests", "scope", "docs")
MAX_SPEC_BYTES = 1024 * 1024
# Read-only compatibility for previously frozen cluster submissions.
DEFAULT_WORKER_TIMEOUT_SECONDS = 600
EXECUTION_POLICY = {"execution_policy": "observer_only", "execution_deadline": None}
DEFAULT_REVIEWER_TIMEOUT_SECONDS = 300
MAX_LEGACY_TIMEOUT_VALUE = 2**63 - 1  # SQLite integer storage

TASK_SPEC_REQUIRED = ("schema_version", "repo", "base_ref", "worker_contract")
PARENT_SPEC_REQUIRED = (*TASK_SPEC_REQUIRED, "children", "max_parallel")
PARENT_CHILD_REQUIRED = ("child_key", "depends_on", "worker_contract")
MAX_CHILDREN = 64
MAX_PARALLEL_CHILDREN = 16
MAX_CHILD_GENERATION = 16
MAX_BASE_REF_LENGTH = 255
MAX_RELATIVE_PATH_LENGTH = 1024
WORKER_TEXT_LIMITS = {"objective": 32768, "scope": 16384, "authorization": 16384}
WORKER_REQUIRED = (*WORKER_TEXT_LIMITS, "acceptance")
DEFAULT_WORKER_KIND = "codex"
DEFAULT_WORKER_SANDBOX = "workspace-write"
DEFAULT_MAX_ATTEMPTS = 3
MAX_ATTEMPTS = 10
CRITERION_REQUIRED = ("id", "kind", "description")
CRITERION_KINDS = ("command", "manual")
MAX_CRITERIA = 64
MAX_CRITERION_DESCRIPTION_LENGTH = 4096
MAX_CHECK_COMMANDS = 32
MAX_CHECK_ARGV = 128
DEFAULT_REVIEWER_SESSION_MODE = "fresh_only"
MIN_PANEL_MEMBERS = 2
MAX_PANEL_MEMBERS = 8
MAX_REVIEW_CHECKLIST_ITEMS = 128
MAX_REVIEW_CHECKLIST_ITEM_LENGTH = 4096
MAX_REVIEW_DESIGN_DOCS = 128
GUARDRAIL_PATH_FIELDS = ("protected_paths", "forbid_delete_paths")
MAX_GUARDRAIL_PATHS = 128

WORKER_RESULT_SCHEMA = {
    "type": "object",
    "additionalProperties": False,
    "required": ["status", "summary", "blocker", "next_step"],
    "properties": {
        "status": {"type": "string", "enum": ["completed", "blocked", "needs_input"],
                   "description": "completed hands a finished implementation to ATO for independent host validation. "
                                  "Use blocked for unfinished worker-owned work and needs_input for a required human decision."},
        "summary": {"type": "string", "minLength": 1, "maxLength": 8192,
                    "description": "Describe the implementation, verification actually performed and relevant worker environment limits."},
        "blocker": {"type": "string", "maxLength": 4096,
                    "description": "Use an empty string for completed. Describe an unresolved worker-owned blocker or input need otherwise."},
        "next_step": {"type": "string", "maxLength": 4096,
                      "description": "Identify pending frozen host stages or the action needed to resolve the worker blocker."},
    },
}

FINDING_FIELDS = ("id", "severity", "file", "lines", "category", "title", "evidence", "required_fix")
REVIEW_VERDICT_SCHEMA = {
    "type": "object",
    "additionalProperties": False,
    "required": ["verdict", "summary", "findings", "checked_items", "residual_risks"],
    "properties": {
        "verdict": {"type": "string", "enum": ["approve", "request_changes", "blocked"]},
        "summary": {"type": "string", "minLength": 1, "maxLength": 8192},
        "findings": {
            "type": "array",
            "maxItems": 128,
            "items": {
                "type": "object",
                "additionalProperties": False,
                "required": list(FINDING_FIELDS),
                "properties": {
                    **{name: {"type": "string", "minLength": 1, "maxLength": 8192} for name in FINDING_FIELDS},
                    "id": {"type": "string", "pattern": "^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$"},
                    "severity": {"type": "string", "enum": list(SEVERITIES)},
                    "category": {"type": "string", "enum": list(CATEGORIES)},
                    "lines": {"type": "string", "maxLength": 8192, "pattern": "^L[1-9][0-9]*(-L[1-9][0-9]*)?$"},
                    "file": {"type": "string", "minLength": 1, "maxLength": 1024},
                },
            },
        },
        "checked_items": {"type": "array", "maxItems": 128, "items": {"type": "string", "minLength": 1, "maxLength": 8192}},
        "residual_risks": {"type": "array", "maxItems": 128, "items": {"type": "string", "minLength": 1, "maxLength": 8192}},
    },
}

RESPONSE_DISPOSITIONS = ("agree", "disagree", "needs_evidence")
REVIEW_RESPONSE_SCHEMA = {
    "type": "object",
    "additionalProperties": False,
    "required": ["responses", "verdict"],
    "properties": {
        "responses": {
            "type": "array",
            "maxItems": 128,
            "items": {
                "type": "object",
                "additionalProperties": False,
                "required": ["finding_id", "disposition", "rationale"],
                "properties": {
                    "finding_id": REVIEW_VERDICT_SCHEMA["properties"]["findings"]["items"]["properties"]["id"],
                    "disposition": {"type": "string", "enum": list(RESPONSE_DISPOSITIONS)},
                    "rationale": {"type": "string", "minLength": 1, "maxLength": 8192},
                },
            },
        },
        "verdict": REVIEW_VERDICT_SCHEMA,
    },
}

ASSESSMENT_CONCLUSIONS = ("pass", "fail", "needs_evidence")
_ASSESSMENT = {
    "type": "object",
    "additionalProperties": False,
    "required": ["conclusion", "summary"],
    "properties": {
        "conclusion": {"type": "string", "enum": list(ASSESSMENT_CONCLUSIONS)},
        "summary": REVIEW_VERDICT_SCHEMA["properties"]["summary"],
    },
}
REVIEW_ASSESSMENTS_SCHEMA = {
    "type": "object",
    "additionalProperties": False,
    "required": ["requirements", "code_quality", "missing_evidence"],
    "properties": {
        "requirements": _ASSESSMENT,
        "code_quality": _ASSESSMENT,
        "missing_evidence": REVIEW_VERDICT_SCHEMA["properties"]["checked_items"],
    },
}


def review_schema(*, response: bool = False, assessments_required: bool = False) -> dict:
    verdict = REVIEW_VERDICT_SCHEMA
    if assessments_required:
        verdict = {**verdict, "required": [*verdict["required"], "assessments"],
                   "properties": {**verdict["properties"], "assessments": REVIEW_ASSESSMENTS_SCHEMA}}
    if response:
        return {**REVIEW_RESPONSE_SCHEMA, "properties": {**REVIEW_RESPONSE_SCHEMA["properties"], "verdict": verdict}}
    return verdict


class TaskError(ValueError):
    """Stable service error mapped to a deterministic CLI exit code."""

    def __init__(self, code: str, task_id: str | None = None, detail: str | None = None):
        self.code = code if code in _ERROR_DETAILS else "INTERNAL_ERROR"
        self.exit_code, default_msg = _ERROR_DETAILS[self.code]
        self.task_id = task_id if self.exit_code != 3 and valid_id(task_id, "task") else None
        super().__init__(detail or default_msg)


def require(condition: bool, code: str = "STATE_CORRUPT", task_id: str | None = None, detail: str | None = None) -> None:
    if not condition:
        raise TaskError(code, task_id=task_id, detail=detail)


def result_envelope(*, data=None, error: Exception | None = None) -> dict:
    if error is not None:
        if not isinstance(error, TaskError):
            error = TaskError("INTERNAL_ERROR")
        return {
            "schema_version": 1,
            "ok": False,
            "data": None,
            "error": {"code": error.code, "message": str(error), "task_id": error.task_id},
        }
    return {"schema_version": 1, "ok": True, "data": data, "error": None}


def valid_id(value: object, kind: str) -> bool:
    return isinstance(value, str) and re.fullmatch(kind + r"-[0-9a-f]{32}", value) is not None


def require_id(value: object, kind: str) -> str:
    require(valid_id(value, kind), "INVALID_ID")
    return str(value)


def new_id(kind: str) -> str:
    require(kind in ("task", "run", "request", "notice", "alert", "command", "controller", "node",
                     "input", "claim"), "INVALID_ID")
    return f"{kind}-{uuid.uuid4().hex}"


def sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def canonical_json(value: object) -> bytes:
    return json.dumps(value, sort_keys=True, separators=(",", ":"), ensure_ascii=False, allow_nan=False).encode("utf-8")


def _no_duplicate_keys(pairs: list[tuple[str, object]]) -> dict:
    out: dict = {}
    for k, v in pairs:
        if k in out:
            raise ValueError("duplicate JSON key")
        out[k] = v
    return out


def strict_json(data: bytes | str, code: str = "INVALID_JSON") -> dict:
    try:
        raw = data.decode("utf-8") if isinstance(data, bytes) else data
        require(isinstance(raw, str) and len(raw.encode("utf-8")) <= 16 * 1024 * 1024, code)
        def _finite(val: str) -> float:
            num = float(val)
            if not math.isfinite(num):
                raise ValueError("nonfinite")
            return num
        parsed = json.loads(raw, object_pairs_hook=_no_duplicate_keys, parse_float=_finite,
                            parse_constant=lambda _: (_ for _ in ()).throw(ValueError("constant")))
        require(isinstance(parsed, dict), code)
        canonical_json(parsed)
        return parsed
    except TaskError:
        raise
    except (UnicodeError, ValueError, TypeError, RecursionError, OverflowError):
        raise TaskError(code) from None


def _text(value: object, maximum: int = 8192, *, nonblank: bool = True, code: str = "INVALID_SPEC") -> str:
    require(isinstance(value, str) and 0 < len(value.encode("utf-8")) <= maximum
            and "\x00" not in value and (not nonblank or bool(value.strip())), code)
    return str(value)


def _relative_path(value: object, *, maximum: int = MAX_RELATIVE_PATH_LENGTH, code: str = "INVALID_SPEC") -> str:
    text = _text(value, maximum, code=code)
    require(not text.startswith(("/", "\\", "-")) and "\\" not in text
            and all(part not in ("", ".", "..") for part in text.split("/")), code)
    return text


def _fields(obj: object, required: tuple[str, ...], optional: tuple[str, ...] = (), *, code: str = "INVALID_SPEC") -> None:
    require(isinstance(obj, dict) and set(required) <= obj.keys() <= (set(required) | set(optional)), code)


def validate_review_verdict(value: object, *, assessments_required: bool = False) -> dict:
    def check(condition: bool, field: str, rule: str) -> None:
        require(condition, "INVALID_EVIDENCE", detail=f"{field}: {rule}")

    def fields(obj, expected, field):
        check(isinstance(obj, dict), field, "must be a JSON object")
        missing = [name for name in expected if name not in obj]
        extra = [str(name) for name in obj if name not in expected]
        check(not missing and not extra, field,
              "must contain exactly these fields: " + ", ".join(expected)
              + "; missing: " + (", ".join(missing) or "none")
              + "; unexpected: " + (", ".join(extra) or "none"))

    def text(item, field, maximum=8192):
        check(isinstance(item, str), field, "must be a string")
        check(1 <= len(item) <= maximum, field, f"length must be 1..{maximum} characters")
        check(bool(item.strip()), field, "must not be blank")
        check("\x00" not in item, field, "must not contain NUL bytes")

    def items(item, field):
        check(isinstance(item, list), field, "must be an array")
        check(len(item) <= 128, field, "must contain at most 128 items")

    has_assessments = assessments_required or (isinstance(value, dict) and "assessments" in value)
    fields(value, review_schema(assessments_required=has_assessments)["required"], "receipt")
    check(value["verdict"] in ("approve", "request_changes", "blocked"), "verdict",
          "must be approve, request_changes, or blocked")
    text(value["summary"], "summary")
    items(value["findings"], "findings")
    seen: set[str] = set()
    for idx, finding in enumerate(value["findings"]):
        prefix = f"findings[{idx}]"
        fields(finding, FINDING_FIELDS, prefix)
        for field in FINDING_FIELDS:
            text(finding[field], f"{prefix}.{field}", 1024 if field == "file" else 8192)
        check(ID_TOKEN.fullmatch(finding["id"]) is not None, prefix + ".id",
              "must match ^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$")
        check(finding["id"] not in seen, prefix + ".id", "duplicate id; each finding id must be unique")
        seen.add(finding["id"])
        check(finding["severity"] in SEVERITIES, prefix + ".severity", "must be one of: " + ", ".join(SEVERITIES))
        check(finding["category"] in CATEGORIES, prefix + ".category", "must be one of: " + ", ".join(CATEGORIES))
        file = finding["file"]
        check(not file.startswith(("/", "\\", "-")) and "\\" not in file
              and all(part not in ("", ".", "..") for part in file.split("/")), prefix + ".file",
              "must be a relative repository path; no leading slash, backslash, dash, empty, . or .. segments")
        check(re.fullmatch(r"L[1-9][0-9]*(?:-L[1-9][0-9]*)?", finding["lines"]) is not None,
              prefix + ".lines", "must use L1 or L1-L2 format with positive line numbers")
    for key in ("checked_items", "residual_risks"):
        items(value[key], key)
        for idx, item in enumerate(value[key]):
            text(item, f"{key}[{idx}]")
    if has_assessments:
        assessments = value["assessments"]
        fields(assessments, REVIEW_ASSESSMENTS_SCHEMA["required"], "assessments")
        for key in ("requirements", "code_quality"):
            assessment = assessments[key]
            prefix = "assessments." + key
            fields(assessment, _ASSESSMENT["required"], prefix)
            check(assessment["conclusion"] in ASSESSMENT_CONCLUSIONS, prefix + ".conclusion",
                  "must be pass, fail, or needs_evidence")
            text(assessment["summary"], prefix + ".summary")
        missing = assessments["missing_evidence"]
        items(missing, "assessments.missing_evidence")
        if any(assessments[key]["conclusion"] == "needs_evidence" for key in ("requirements", "code_quality")):
            check(bool(missing), "assessments.missing_evidence", "list the evidence needed for the assessment")
        for idx, item in enumerate(missing):
            text(item, f"assessments.missing_evidence[{idx}]")
    has_blocker = any(f["severity"] == "blocker" for f in value["findings"])
    check(not (value["verdict"] == "approve" and has_blocker), "verdict", "approve must not contain blocker findings")
    check(not (value["verdict"] == "request_changes" and not has_blocker), "verdict",
          "request_changes requires at least one blocker finding")
    return value


def validate_review_response(value: object, *, peer_finding_ids: set[str] | None = None,
                             assessments_required: bool = False) -> dict:
    def check(condition, detail):
        require(condition, "INVALID_EVIDENCE", detail=detail)

    check(isinstance(value, dict) and value.keys() == {"responses", "verdict"},
          "The response receipt must contain exactly responses and verdict.")
    responses = value["responses"]
    check(isinstance(responses, list) and len(responses) <= 128,
          "responses must be an array of at most 128 replies.")
    seen = set()
    for reply in responses:
        check(isinstance(reply, dict) and reply.keys() == {"finding_id", "disposition", "rationale"},
              "Each reply must contain exactly finding_id, disposition and rationale.")
        fid = reply["finding_id"]
        check(isinstance(fid, str) and ID_TOKEN.fullmatch(fid) is not None,
              "finding_id must match the review finding ID format.")
        check(fid not in seen, "A peer finding ID may occur only once.")
        seen.add(fid)
        check(reply["disposition"] in RESPONSE_DISPOSITIONS,
              "disposition must be agree, disagree or needs_evidence.")
        rationale = reply["rationale"]
        check(isinstance(rationale, str) and 1 <= len(rationale) <= 8192
              and bool(rationale.strip()) and "\x00" not in rationale,
              "rationale must contain 1..8192 characters of nonblank text without NUL.")
    check(peer_finding_ids is None or seen == peer_finding_ids,
          "Reply to every finding ID in the frozen peer receipt exactly once, including when the array is empty.")
    validate_review_verdict(value["verdict"], assessments_required=assessments_required)
    try:
        canonical_json(value)
    except (ValueError, TypeError, UnicodeError):
        raise TaskError("INVALID_EVIDENCE", detail="The response receipt must be valid UTF-8 JSON.") from None
    return value


def blocker_fingerprint(tree_sha: str, verdict: dict) -> str:
    validate_review_verdict(verdict)
    items = sorted(
        (f["file"], f["category"], " ".join(f["title"].casefold().split()))
        for f in verdict["findings"] if f["severity"] == "blocker"
    )
    return sha256_bytes(canonical_json([tree_sha, items]))


@dataclass(frozen=True)
class Repository:
    root: str
    key: str


@dataclass(frozen=True)
class NormalizedSpec:
    repository: Repository
    document: dict
    canonical: bytes
    spec_sha256: str
    timeout_source: str | None = None
    reviewer_timeout_source: str | None = None
    reviewer_member_timeout_sources: dict | None = None

    def preview(self) -> dict:
        from ato.reviewer import host_review_preflight

        contract = self.document["worker_contract"]
        preview = {
            "repo": self.repository.root,
            "base_commit": self.document["base_ref"],
            "spec_sha256": self.spec_sha256,
            **EXECUTION_POLICY,
            **self.legacy_worker_timeout(),
            "commit_on_completion": contract.get("commit_on_completion", False),
            "host_validation": {
                "execution_location": "execution_host",
                "command_criteria": [c["id"] for c in contract["acceptance"] if c["kind"] == "command"],
                "reviewers": host_review_preflight(self.document.get("reviewer")),
                "git_finalization": contract.get("commit_on_completion", False),
                "manual_criteria": [c["id"] for c in contract["acceptance"] if c["kind"] == "manual"],
            },
        }
        if (self.document.get("reviewer") or {}).get("members"):
            preview["reviewer"] = {**self.document["reviewer"], "execution": "sequential",
                "members": [{**m, **EXECUTION_POLICY,
                             "timeout_source": (self.reviewer_member_timeout_sources or {}).get(m["id"])}
                            for m in self.document["reviewer"]["members"]]}
            return preview
        if (self.document.get("reviewer") or {}).get("timeout_seconds") is not None:
            preview.update(
                reviewer_timeout_seconds=self.document["reviewer"]["timeout_seconds"],
                reviewer_timeout_source=self.reviewer_timeout_source,
            )
        return preview

    def legacy_worker_timeout(self) -> dict:
        seconds = self.document["worker_contract"].get("timeout_seconds")
        return {"timeout_seconds": seconds, "timeout_source": self.timeout_source}


def _git_quick(repo: Path, *args: str) -> str:
    from ato.worktree import git_text
    return git_text(repo, *args)


def normalize_repository(value: str | Path) -> Repository:
    try:
        selected = Path(value).expanduser().resolve(strict=True)
        require(selected.is_dir(), "INVALID_REPO")
        lines = _git_quick(selected, "rev-parse", "--path-format=absolute",
                           "--show-toplevel", "--git-common-dir").splitlines()
        require(len(lines) == 2, "INVALID_REPO")
        top, common = Path(lines[0]).resolve(strict=True), Path(lines[1]).resolve(strict=True)
        require(top == selected, "INVALID_REPO")
        # Resolve primary worktree root so linked worktrees map to the same project.
        wt_out = _git_quick(selected, "worktree", "list", "--porcelain")
        primary = top
        for line in wt_out.splitlines():
            if line.startswith("worktree "):
                primary = Path(line.split(" ", 1)[1]).resolve(strict=True)
                break
        home = config.ato_home()
        require(not (primary == home or primary.is_relative_to(home) or home.is_relative_to(primary)), "INVALID_REPO")
        return Repository(root=str(primary), key=str(common))
    except TaskError:
        raise
    except (OSError, ValueError, subprocess.SubprocessError):
        raise TaskError("INVALID_REPO") from None


def _normalize_worker_contract(raw: object) -> dict:
    _fields(
        raw,
        WORKER_REQUIRED,
        ("agent", "model", "sandbox", "permissions", "max_attempts", "max_no_progress_rounds", "timeout_seconds", "memory",
         "commit_on_completion"),
        code="INVALID_SPEC",
    )
    assert isinstance(raw, dict)
    contract = {field: _text(raw[field], limit) for field, limit in WORKER_TEXT_LIMITS.items()}
    if "commit_on_completion" in raw:
        require(type(raw["commit_on_completion"]) is bool, "INVALID_SPEC")
        contract["commit_on_completion"] = raw["commit_on_completion"]
    agent = raw.get("agent")
    if agent is not None:
        _fields(agent, ("kind",), ("model", "transport"), code="INVALID_SPEC")
        require(agent["kind"] in WORKER_KINDS, "INVALID_SPEC")
        norm_agent = {"kind": agent["kind"]}
        if "transport" in agent:
            require(agent["kind"] == "codex" and agent["transport"] == "app_server", "INVALID_SPEC")
            norm_agent["transport"] = agent["transport"]
        if "model" in agent and agent["model"] is not None:
            require(isinstance(agent["model"], str) and MODEL_RE.fullmatch(agent["model"]) is not None, "INVALID_SPEC")
            norm_agent["model"] = agent["model"]
        contract["agent"] = norm_agent
    else:
        contract["agent"] = {"kind": DEFAULT_WORKER_KIND}
    if "model" in raw and raw["model"] is not None:
        require(isinstance(raw["model"], str) and MODEL_RE.fullmatch(raw["model"]) is not None, "INVALID_SPEC")
        contract["model"] = raw["model"]
    sandbox = raw.get("sandbox", DEFAULT_WORKER_SANDBOX)
    require(sandbox in WORKER_SANDBOXES, "INVALID_SPEC")
    contract["sandbox"] = sandbox
    if "permissions" in raw and raw["permissions"] is not None:
        perms = raw["permissions"]
        _fields(perms, (), ("network_access", "writable_roots"), code="INVALID_SPEC")
        norm_perms = {}
        if "network_access" in perms:
            require(type(perms["network_access"]) is bool, "INVALID_SPEC")
            norm_perms["network_access"] = perms["network_access"]
        if "writable_roots" in perms:
            roots = perms["writable_roots"]
            require(isinstance(roots, list) and all(isinstance(r, str) and os.path.isabs(r) for r in roots),
                    "INVALID_SPEC")
            norm_perms["writable_roots"] = roots
        contract["permissions"] = norm_perms
    max_attempts = raw.get("max_attempts", DEFAULT_MAX_ATTEMPTS)
    require(type(max_attempts) is int and 1 <= max_attempts <= MAX_ATTEMPTS, "INVALID_SPEC")
    contract["max_attempts"] = max_attempts
    if "max_no_progress_rounds" in raw:
        no_progress = raw["max_no_progress_rounds"]
        require(type(no_progress) is int and 1 <= no_progress <= MAX_NO_PROGRESS_ROUNDS, "INVALID_SPEC")
        contract["max_no_progress_rounds"] = no_progress
    if "timeout_seconds" in raw:
        contract["timeout_seconds"] = legacy_timeout(raw["timeout_seconds"])

    acc = raw["acceptance"]
    require(isinstance(acc, list) and 1 <= len(acc) <= MAX_CRITERIA, "INVALID_SPEC")
    seen: set[str] = set()
    criteria = []
    for item in acc:
        _fields(item, CRITERION_REQUIRED, ("checks",), code="INVALID_SPEC")
        cid = item["id"]
        require(isinstance(cid, str) and ID_TOKEN.fullmatch(cid) is not None and cid not in seen, "INVALID_SPEC")
        seen.add(cid)
        kind = item["kind"]
        require(kind in CRITERION_KINDS, "INVALID_SPEC")
        entry: dict = {"id": cid, "kind": kind, "description": _text(item["description"], MAX_CRITERION_DESCRIPTION_LENGTH)}
        if kind == "command":
            checks = item.get("checks")
            require(isinstance(checks, list) and 1 <= len(checks) <= MAX_CHECK_COMMANDS, "INVALID_SPEC")
            norm_checks = []
            for argv in checks:
                require(isinstance(argv, list) and 1 <= len(argv) <= MAX_CHECK_ARGV
                        and all(isinstance(tok, str) and tok != "" and "\x00" not in tok for tok in argv),
                        "INVALID_SPEC")
                norm_checks.append(list(argv))
            entry["checks"] = norm_checks
        else:
            require("checks" not in item or not item["checks"], "INVALID_SPEC")
        criteria.append(entry)
    contract["acceptance"] = criteria
    return contract


def validate_cross_review(panel: dict) -> None:
    cross_review = panel.get("cross_review", False)
    require(type(cross_review) is bool, "INVALID_SPEC", detail="cross_review must be a boolean.")
    if cross_review:
        members = panel.get("members", [])
        require(len(members) == 2 and {m["agent"]["kind"] for m in members} == {"agy", "codex"},
                "INVALID_SPEC", detail="cross_review requires exactly one AGY and one Codex CLI member.")


def _normalize_reviewer(raw: object, repo: Path, base: str) -> dict | None:
    if raw is None:
        return None
    if isinstance(raw, dict) and "members" in raw:
        _fields(raw, ("members",), ("policy", "max_review_rounds", "checklist", "design_docs", "cross_review"))
        require(raw.get("policy", "all") == "all", "INVALID_SPEC")
        members = raw["members"]
        require(isinstance(members, list) and MIN_PANEL_MEMBERS <= len(members) <= MAX_PANEL_MEMBERS, "INVALID_SPEC")
        # Reuse the single-reviewer constraints without changing its canonical form.
        common = _normalize_reviewer({"agent": {"kind": "codex"},
                    **{k: v for k, v in raw.items() if k not in ("members", "policy", "cross_review")}}, repo, base)
        normalized, seen = [], set()
        for member in members:
            _fields(member, ("id", "agent"), ("allowed_kinds", "session_mode", "timeout_seconds", "checklist"))
            mid = member["id"]
            require(isinstance(mid, str) and ID_TOKEN.fullmatch(mid) is not None and mid not in seen,
                    "INVALID_SPEC")
            seen.add(mid)
            cfg = _normalize_reviewer({k: v for k, v in member.items() if k != "id"}, repo, base)
            normalized.append({"id": mid, **{k: v for k, v in cfg.items()
                                              if k not in ("max_review_rounds", "design_docs")}})
        panel = {"policy": "all", "max_review_rounds": common["max_review_rounds"],
                 "checklist": common["checklist"], "design_docs": common["design_docs"], "members": normalized,
                 "cross_review": raw.get("cross_review", False)}
        validate_cross_review(panel)
        if not panel["cross_review"]:
            del panel["cross_review"]
        return panel
    _fields(raw, ("agent",), ("allowed_kinds", "session_mode", "max_review_rounds",
                              "timeout_seconds", "checklist", "design_docs"), code="INVALID_SPEC")
    assert isinstance(raw, dict)
    agent = raw["agent"]
    _fields(agent, ("kind",), ("model", "effort"), code="INVALID_SPEC")
    require(agent["kind"] in REVIEWER_KINDS, "INVALID_SPEC")
    norm_agent: dict = {"kind": agent["kind"]}
    if "model" in agent and agent["model"] is not None:
        require(isinstance(agent["model"], str) and MODEL_RE.fullmatch(agent["model"]) is not None, "INVALID_SPEC")
        norm_agent["model"] = agent["model"]
    if "effort" in agent and agent["effort"] is not None:
        require(agent["effort"] in EFFORTS[1:], "INVALID_SPEC")
        norm_agent["effort"] = agent["effort"]
    allowed = raw.get("allowed_kinds", [agent["kind"]])
    require(isinstance(allowed, list) and all(k in REVIEWER_KINDS for k in allowed)
            and len(allowed) == len(set(allowed)) and agent["kind"] in allowed, "INVALID_SPEC")
    session_mode = raw.get("session_mode", DEFAULT_REVIEWER_SESSION_MODE)
    require(session_mode in SESSION_MODES, "INVALID_SPEC")
    if agent["kind"] == "codex_acpx":
        require(session_mode == "fresh_only" and set(norm_agent) == {"kind"}, "INVALID_SPEC",
                detail="codex_acpx requires fresh_only with the host launcher defaults.")
    rounds = raw.get("max_review_rounds", DEFAULT_MAX_REVIEW_ROUNDS)
    require(type(rounds) is int and 1 <= rounds <= MAX_REVIEW_ROUNDS, "INVALID_SPEC")
    checklist = raw.get("checklist", [])
    require(isinstance(checklist, list) and len(checklist) <= MAX_REVIEW_CHECKLIST_ITEMS, "INVALID_SPEC")
    checklist = [_text(c, MAX_REVIEW_CHECKLIST_ITEM_LENGTH) for c in checklist]
    design_docs = raw.get("design_docs", [])
    require(isinstance(design_docs, list) and len(design_docs) <= MAX_REVIEW_DESIGN_DOCS, "INVALID_SPEC")
    resolved_docs = []
    from ato.worktree import git_run
    for doc_name in design_docs:
        rel = _relative_path(doc_name)
        out, code = git_run(repo, "rev-parse", "--verify", "--quiet", f"{base}:{rel}", allowed=(0, 1))
        require(code == 0, "INVALID_SPEC")
        blob = git_run(repo, "cat-file", "blob", out.decode("ascii").strip())[0]
        require(len(blob) <= MAX_SPEC_BYTES, "INVALID_SPEC")
        resolved_docs.append({"path": rel, "sha256": sha256_bytes(blob)})
    return {
        "agent": norm_agent,
        "allowed_kinds": list(allowed),
        "session_mode": session_mode,
        "max_review_rounds": rounds,
        **({"timeout_seconds": legacy_timeout(raw["timeout_seconds"])} if "timeout_seconds" in raw else {}),
        "checklist": checklist,
        "design_docs": resolved_docs,
    }


def _normalize_guardrails(raw: object) -> dict:
    _fields(raw, (), GUARDRAIL_PATH_FIELDS, code="INVALID_SPEC")
    assert isinstance(raw, dict)
    out: dict[str, list[str]] = {}
    for key in GUARDRAIL_PATH_FIELDS:
        paths = raw.get(key, [])
        require(isinstance(paths, list) and len(paths) <= MAX_GUARDRAIL_PATHS, "INVALID_SPEC")
        cleaned = []
        for item in paths:
            require(isinstance(item, str) and item.strip() and all(ord(c) >= 32 and ord(c) != 127 for c in item),
                    "INVALID_SPEC")
            rel = _relative_path(item.removesuffix("/"))
            require(".git" not in rel.split("/") and rel != ".codex/tasks"
                    and not rel.startswith(".codex/tasks/"), "INVALID_SPEC")
            cleaned.append(rel)
        require(len(set(cleaned)) == len(cleaned), "INVALID_SPEC")
        out[key] = sorted(cleaned)
    return out


def read_regular_file(path_str: str | Path, *, code: str = "INVALID_SPEC", limit: int = MAX_SPEC_BYTES) -> tuple[Path, bytes]:
    try:
        path = Path(path_str).expanduser().resolve(strict=True)
        require(path.is_file() and path.stat().st_size <= limit, code)
        return path, path.read_bytes()
    except TaskError:
        raise
    except OSError:
        raise TaskError(code) from None


def normalize_spec(repo: str | Path, spec_file: str | Path) -> NormalizedSpec:
    path, data = read_regular_file(spec_file, code="INVALID_SPEC")
    raw = strict_json(data, "INVALID_JSON")
    return normalize_spec_document(repo, raw, spec_directory=path.parent)


def normalize_inline_spec(repo: str | Path, alias: str, raw: dict) -> NormalizedSpec:
    """Inline specs name an alias, never a client-selected filesystem path."""
    require(isinstance(raw, dict) and raw.get("repo") == alias, "INVALID_REPO")
    require(len(canonical_json(raw)) <= MAX_SPEC_BYTES, "INVALID_SPEC")
    contract = raw.get("worker_contract")
    if isinstance(contract, dict) and isinstance(contract.get("permissions"), dict):
        require(not contract["permissions"].get("writable_roots"), "FORBIDDEN")
    return normalize_spec_document(repo, {**raw, "repo": str(repo)}, spec_directory=Path(repo))


def legacy_timeout(value, code="INVALID_SPEC") -> int:
    require(type(value) is int and 0 <= value <= MAX_LEGACY_TIMEOUT_VALUE, code,
            detail="Deprecated timeout_seconds must be a nonnegative 64-bit integer.")
    return value


def legacy_frozen_input(raw: dict) -> dict:
    """Reproduce defaults from the former normalizer when checking an old frozen admission."""
    worker = {"timeout_seconds": DEFAULT_WORKER_TIMEOUT_SECONDS, **raw["worker_contract"]}
    reviewer = raw.get("reviewer")
    if isinstance(reviewer, dict):
        if "members" in reviewer:
            reviewer = {**reviewer, "members": [
                {"timeout_seconds": DEFAULT_REVIEWER_TIMEOUT_SECONDS, **member} for member in reviewer["members"]
            ]}
        else:
            reviewer = {"timeout_seconds": DEFAULT_REVIEWER_TIMEOUT_SECONDS, **reviewer}
    return {**raw, "worker_contract": worker, "reviewer": reviewer}


def normalize_spec_document(repo: str | Path, raw: dict, *, spec_directory: Path) -> NormalizedSpec:
    require("schema_version" in raw and type(raw["schema_version"]) is int, "INVALID_SPEC")
    require(raw["schema_version"] == 1, "UNSUPPORTED_VERSION")
    _fields(raw, TASK_SPEC_REQUIRED,
            ("reviewer", "worktree", "guardrails"), code="INVALID_SPEC")
    repository = normalize_repository(repo)
    spec_repo_raw = _text(raw["repo"], 4096)
    spec_repo = normalize_repository(spec_directory / spec_repo_raw)
    require(spec_repo == repository, "INVALID_REPO")
    root = Path(repository.root)
    selector = _text(raw["base_ref"], MAX_BASE_REF_LENGTH)
    require(not selector.startswith("-") and not any(
        c.isspace() or ord(c) < 32 or ord(c) == 127 or c in "$`\\;&|<>()" for c in selector), "INVALID_SPEC")
    try:
        base = _git_quick(root, "rev-parse", "--verify", "--end-of-options", selector + "^{commit}")
        require(COMMIT_RE.fullmatch(base) is not None, "INVALID_SPEC")
    except (ValueError, OSError, subprocess.SubprocessError):
        raise TaskError("INVALID_SPEC") from None

    worktree_raw = raw.get("worktree") or {}
    _fields(worktree_raw, (), ("shared_env_links",), code="INVALID_SPEC")
    links = worktree_raw.get("shared_env_links", [])
    require(isinstance(links, list) and all(name in SHARED_ENV_LINKS for name in links)
            and len(links) == len(set(links)), "INVALID_SPEC")

    doc: dict = {
        "schema_version": 1,
        "repo": repository.root,
        "repo_key": repository.key,
        "base_ref": base,
        "worker_contract": _normalize_worker_contract(raw["worker_contract"]),
        "reviewer": _normalize_reviewer(raw.get("reviewer"), root, base),
        "worktree": {"shared_env_links": list(links)},
    }
    if raw.get("guardrails") is not None:
        doc["guardrails"] = _normalize_guardrails(raw["guardrails"])
    canonical = canonical_json(doc)
    require(len(canonical) <= MAX_SPEC_BYTES, "INVALID_SPEC")
    return NormalizedSpec(
        repository=repository, document=doc, canonical=canonical, spec_sha256=sha256_bytes(canonical),
        timeout_source="spec" if "timeout_seconds" in raw["worker_contract"] else None,
        reviewer_member_timeout_sources={m["id"]: "spec" for m in (doc["reviewer"] or {}).get("members", [])
                                         if "timeout_seconds" in m} or None,
        reviewer_timeout_source="spec" if "timeout_seconds" in (doc["reviewer"] or {}) else None,
    )
