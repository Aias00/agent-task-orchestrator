"""Diff inspection, opt-in guardrails, product fingerprinting, and independent host checks."""
from __future__ import annotations

import difflib
import errno
import os
from pathlib import Path, PurePosixPath
import re
import stat
import subprocess

from ato import host_git
from ato.adapters.base import redact_secrets, run_bounded_subprocess, secret_values, without_origin
from ato.spec import TaskError, canonical_json, require, sha256_bytes
from ato.worktree import checkout_env, git_argv, git_run, shared_links_for, tree_fingerprint

MAX_DIFF_LIST = 200
MAX_PATCH_BYTES = 256 * 1024
MAX_UNTRACKED_BYTES = 1024 * 1024
MAX_CHECK_LOG = 8192
_DIFF_FLAGS = ("--no-renames", "--no-ext-diff", "--no-textconv", "--no-color", "--ignore-submodules=dirty")
_CHANGE = {"A": "added", "D": "deleted", "M": "modified"}
_TEST_DIRS = {"test", "tests", "__tests__", "spec", "specs"}
_TEST_FILE = re.compile(r"(?:_test|\.test|\.spec|Tests?)\.[^.]+$")

_CHECK_CREDENTIAL_NAME = re.compile(
    r"secret|token|password|passwd|credential|api.?key|private.?key|(?:^|_)(?:dsn|database_url)(?:$|_)", re.I)
_CHECK_CREDENTIAL_PREFIXES = (
    "ATO_SERVER_", "ATO_CLUSTER_", "AWS_", "PG", "MYSQL_", "REDIS_", "MONGO",
    "KUBECONFIG", "GOOGLE_APPLICATION_CREDENTIALS", "SSH_AUTH_SOCK", "GIT_ASKPASS",
)
_CHECK_ENVIRONMENT_DENIAL = re.compile(
    rb"(?im)^(?:sandbox-exec:|bwrap:|aa-exec:|ATO Linux sandbox setup:)[^\n]*"
    rb"(?:operation not permitted|permission denied|not allowed)"
    rb"|\b(?:listen tcp[46]?|listen unix(?:gram)?|bind(?:\(2\))?:|socket(?:\(2\))?:)[^\n]{0,200}"
    rb"(?:operation not permitted|permission denied)"
    rb"|^[ \t]*[^\n]*(?:\.bind\(|\.listen\(|socket\.socket\()[^\n]*\n"
    rb"(?:[ \t]+[\^~]+[^\n]*\n)?(?:PermissionError|OSError): \[Errno (?:1|13)\]",
)
HOST_CHECK_ERRORS = {"HOST_CHECK_ENVIRONMENT_BLOCKED", "HOST_CHECK_EXECUTABLE_UNAVAILABLE"}


def _check_environment() -> tuple[dict[str, str], tuple[str, ...]]:
    source = dict(os.environ)
    env = without_origin(source)
    private = {key for key in env if _CHECK_CREDENTIAL_NAME.search(key)
               or key.startswith(_CHECK_CREDENTIAL_PREFIXES)}
    removed = (source.keys() - env.keys()) | private
    secrets = tuple({*secret_values(source), *(source[key] for key in removed if len(source[key]) >= 8)})
    return {key: value for key, value in env.items()
            if key not in private and not any(secret in value for secret in secrets)}, secrets


def is_test_path(name: str) -> bool:
    p = PurePosixPath(name)
    return bool(set(p.parts[:-1]) & _TEST_DIRS) or p.name.startswith("test_") or bool(_TEST_FILE.search(p.name))


def _ignored(name: str, task: dict) -> bool:
    return name == ".codex/tasks" or name.startswith(".codex/tasks/") or name in shared_links_for(task)


def _names(data: bytes) -> list[str]:
    return [raw.decode("utf-8") for raw in data.split(b"\0") if raw]


def _base_entries(root: Path, base: str, env: dict[str, str]) -> dict[str, tuple[str, str]]:
    out: dict[str, tuple[str, str]] = {}
    for row in _names(git_run(root, "ls-tree", "-rz", "--full-tree", base, env=env)[0]):
        meta, name = row.split("\t", 1)
        mode, _, oid = meta.split()
        out[name] = (mode, oid)
    return out


def _diff_row(name: str, status: str, added: int | None, deleted: int | None, *, binary: bool | None = None) -> dict:
    return {
        "path": name,
        "status": status,
        "lines_added": added,
        "lines_deleted": deleted,
        "binary": (added is None) if binary is None else binary,
        "is_test": is_test_path(name),
    }


def _git_patch(root: Path, env: dict[str, str], args: list[str]) -> bytearray:
    argv = git_argv(root, "diff", *_DIFF_FLAGS, *args)
    with subprocess.Popen(argv, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, env=env) as proc:
        assert proc.stdout is not None
        data = proc.stdout.read(MAX_PATCH_BYTES + 1)
        if len(data) > MAX_PATCH_BYTES:
            proc.kill()
            proc.wait()
        else:
            try:
                require(proc.wait(timeout=30) == 0, "BINDING_CHANGED")
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()
                raise
    return bytearray(data)


def _add_untracked(root: Path, env: dict[str, str], tree: dict[str, tuple[str, str]],
                   name: str, rows: dict[str, dict], patch: bytearray | None, truncated: bool,
                   gaps: dict[str, str] | None = None) -> bool:
    p = root / name
    try:
        st = p.lstat()
    except FileNotFoundError:
        if gaps is not None and name in tree:
            gaps[name] = "worktree_path_unavailable"
            rows[name] = _diff_row(name, "D", None, None, binary=False)
        return truncated
    if gaps is not None:
        oldmode = tree.get(name, (None, None))[0]
        if oldmode == "120000" or stat.S_ISLNK(st.st_mode):
            gaps[name] = "symlink"
        elif oldmode == "160000" or not stat.S_ISREG(st.st_mode):
            gaps[name] = "submodule" if oldmode == "160000" else "non_regular_entry"
        if name in gaps:
            rows[name] = _diff_row(name, "M" if name in tree else "A", None, None, binary=False)
            return truncated
    if stat.S_ISLNK(st.st_mode):
        mode = "120000"
        data = os.fsencode(os.readlink(p))
        partial = False
    elif stat.S_ISREG(st.st_mode):
        mode = "100755" if st.st_mode & stat.S_IXUSR else "100644"
        with p.open("rb") as fh:
            raw = fh.read(MAX_UNTRACKED_BYTES + 1)
        partial = len(raw) > MAX_UNTRACKED_BYTES
        data = raw[:MAX_UNTRACKED_BYTES]
    else:
        return truncated

    old = b""
    before = "/dev/null"
    if partial and gaps is not None:
        gaps[name] = "file_exceeds_collection_limit"
        rows[name] = _diff_row(name, "M" if name in tree else "A", None, None, binary=b"\0" in data)
        return truncated
    if name in tree:
        oldmode, oid = tree[name]
        if oldmode == "160000":
            old = f"Subproject commit {oid}\n".encode("ascii")
        else:
            size = int(git_run(root, "cat-file", "-s", oid, env=env)[0])
            if size > MAX_UNTRACKED_BYTES:
                binary = b"\0" in data or mode == "120000"
                rows[name] = _diff_row(name, "M", None, None, binary=binary)
                if gaps is not None:
                    gaps[name] = "file_exceeds_collection_limit"
                    return truncated
                return truncated or (patch is not None)
            old = git_run(root, "cat-file", "-p", oid, env=env)[0]
        if not partial and mode == oldmode and data == old:
            return truncated
        before = "a/" + name

    binary = b"\0" in old or b"\0" in data or mode == "120000"
    status = "M" if name in tree else "A"
    added = deleted = None
    hunks: list[bytes] = []
    if not binary:
        left, right = old.splitlines(True), data.splitlines(True)
        if not left:
            added, deleted = len(right), 0
        else:
            matches = difflib.SequenceMatcher(None, left, right).get_matching_blocks()
            equal = sum(m.size for m in matches)
            added, deleted = len(right) - equal, len(left) - equal
        if patch is not None and not truncated:
            hunks = list(difflib.diff_bytes(difflib.unified_diff, left, right, before.encode(), ("b/" + name).encode()))
    rows[name] = _diff_row(name, status, None if partial else added, None if partial else deleted, binary=binary)

    if patch is not None and not truncated:
        if mode == "120000":
            target = os.fsdecode(data)
            resolved = os.path.normpath(os.path.join(os.path.dirname(name), target))
            shown = b"[external symlink]" if (os.path.isabs(resolved) or resolved == ".." or resolved.startswith("../")) else data
            hunks = [f"--- {before}\n+++ b/{name}\n@@ -0,0 +1 @@\n".encode(), b"+" + shown + b"\n"]
        elif binary:
            hunks = [f"Binary files {before} and b/{name} differ\n".encode()]
        elif gaps is not None and (name not in tree or oldmode != mode):
            mode_change = (f"old mode {oldmode}\nnew mode {mode}" if name in tree else f"new file mode {mode}")
            hunks[:0] = [f"diff --git a/{name} b/{name}\n{mode_change}\n".encode()]
        elif not old and not data:
            hunks = [f"diff --git a/{name} b/{name}\nnew file mode {mode}\n".encode()]
        for line in hunks:
            if not line.endswith(b"\n"):
                line += b"\n\\ No newline at end of file\n"
            patch.extend(line[:MAX_PATCH_BYTES + 1 - len(patch)])
            if len(patch) > MAX_PATCH_BYTES:
                truncated = True
                break
        truncated = truncated or (partial and not binary)
    return truncated


def _summary(base: str, files: list[dict]) -> dict:
    out: dict = {"base": base, "truncated": len(files) > MAX_DIFF_LIST}
    for code, label in _CHANGE.items():
        names = [row["path"] for row in files if row["status"] == code]
        out[label + "_count"] = len(names)
        out["files_" + label] = names[:MAX_DIFF_LIST]
        if code != "A":
            out["tests_" + label] = [n for n in names if is_test_path(n)][:MAX_DIFF_LIST]
    out["lines_added"] = sum(row["lines_added"] or 0 for row in files)
    out["lines_deleted"] = sum(row["lines_deleted"] or 0 for row in files)
    return out


def _collect_diff_data(task: dict, *, include_patch: bool = False, for_review: bool = False) -> dict:
    base = task["base_commit"]
    removed = task["worktree_state"] == "removed"
    root = Path(task["repo_root"] if removed else task["worktree_path"]).resolve()
    env = checkout_env(root)
    revisions = [base]
    if removed:
        ref = "refs/heads/" + task["branch"]
        out, code = git_run(root, "rev-parse", "--verify", "--quiet", ref + "^{commit}", allowed=(0, 1), env=env)
        require(code == 0, "BINDING_CHANGED")
        revisions.append(out.decode("ascii").strip())
    exclusions = [".codex/tasks", *sorted(shared_links_for(task))]
    untracked = (
        [] if removed else sorted(
            name for name in _names(git_run(root, "ls-files", "--others", "--exclude-standard", "-z", env=env)[0])
            if not _ignored(name, task)
        )
    )
    # Git can omit worktree edits to tracked paths marked assume-unchanged or skip-worktree.
    # Compare their visible content directly and leave the real index untouched.
    hidden = set()
    if for_review and not removed:
        hidden = {entry[2:] for entry in _names(git_run(root, "ls-files", "-v", "-z", env=env)[0])
                  if (entry[0] == "S" or entry[0].islower()) and not _ignored(entry[2:], task)}
    direct = sorted(set(untracked) | hidden)
    tree = _base_entries(root, base, env) if direct else {}
    exclusions.extend(name for name in untracked if name in tree)
    exclusions.extend(sorted(hidden))
    args = [*revisions, "--", ".", *[":(exclude,literal)" + name for name in exclusions]]
    raw = git_run(root, "diff", *_DIFF_FLAGS, "--raw", "-z", *args, env=env)[0].split(b"\0")
    states = {name.decode("utf-8"): header.split()[-1].decode("utf-8") for header, name in zip(raw[::2], raw[1::2]) if name}
    gaps = {} if for_review else None
    if gaps is not None:
        for header, name in zip(raw[::2], raw[1::2]):
            modes = header.removeprefix(b":").split()[:2]
            if b"120000" in modes or b"160000" in modes:
                gaps[name.decode("utf-8")] = "symlink" if b"120000" in modes else "submodule"
    rows: dict[str, dict] = {}
    collection_gaps = []
    try:
        stats = _names(git_run(root, "diff", *_DIFF_FLAGS, "--numstat", "-z", *args, env=env)[0])
    except (OSError, ValueError, subprocess.SubprocessError):
        if not for_review:
            raise
        stats = []
        collection_gaps.append("line_statistics_unavailable")
        for name, state in states.items():
            rows[name] = _diff_row(name, state if state in _CHANGE else "M", None, None, binary=False)
    for record in stats:
        added, deleted, name = record.split("\t", 2)
        state = states.get(name, "M")
        rows[name] = _diff_row(
            name, state if state in _CHANGE else "M",
            None if added == "-" else int(added), None if deleted == "-" else int(deleted),
        )
    patch_args = [*args, *[":(exclude,literal)" + name for name in (gaps or {})]]
    try:
        patch = _git_patch(root, env, patch_args) if include_patch else None
    except (OSError, ValueError, subprocess.SubprocessError):
        if not for_review:
            raise
        patch = bytearray()
        collection_gaps.append("tracked_patch_unavailable")
    truncated = patch is not None and len(patch) > MAX_PATCH_BYTES
    for name in direct:
        try:
            truncated = _add_untracked(root, env, tree, name, rows, patch, truncated, gaps)
        except PermissionError:
            if gaps is None:
                raise
            gaps[name] = "permission_denied"
            rows[name] = _diff_row(name, "M" if name in tree else "A", None, None, binary=False)
    files = [rows[name] for name in sorted(rows)]
    rendered = patch[:MAX_PATCH_BYTES].decode("utf-8", "replace").encode("utf-8") if include_patch and patch is not None else b""
    diff = {
        "summary": _summary(base, files),
        "files": files,
        "patch": rendered[:MAX_PATCH_BYTES].decode("utf-8", "ignore") if include_patch else None,
        "patch_truncated": truncated or len(rendered) > MAX_PATCH_BYTES,
        **({"gaps": gaps, "collection_gaps": collection_gaps,
            "patch_decoding_loss": bytes(patch[:MAX_PATCH_BYTES]) != rendered}
           if gaps is not None else {}),
    }

    if not removed and host_git.enabled(task.get("spec") or {}):
        _, _, baseline, entries, _ = host_git.snapshot(task)
        selected = {row["path"]: row["status"] for row in host_git.delta(baseline, entries)}
        visible = {row["path"]: row["status"] for row in files}
        if selected != visible:
            # Git attributes and index flags may hide raw changes. The receipt
            # reports the selected paths even when Git's patch is incomplete.
            diff["files"] = [rows[name] if visible.get(name) == status
                             else _diff_row(name, status, None, None, binary=False)
                             for name, status in selected.items()]
            diff["summary"] = _summary(base, diff["files"])
            if include_patch:
                diff.update(patch="", patch_truncated=not for_review)
            if for_review:
                diff["gaps"] = {name: "inspect_raw_product" for name in selected}
                diff["collection_gaps"].append("git_diff_differs_from_raw_product")
    return diff


def _collect_diff_rows(task: dict, *, include_patch: bool = False) -> list[dict]:
    """Full changed-file set, independent of public display limits."""
    return _collect_diff_data(task, include_patch=include_patch)["files"]


def collect_diff(task: dict, *, include_patch: bool = False) -> dict:
    data = _collect_diff_data(task, include_patch=include_patch)
    data["files"] = data["files"][:MAX_DIFF_LIST]
    return data


def collect_review_diff(task: dict) -> dict:
    return _collect_diff_data(task, include_patch=True, for_review=True)


def _matching_rules(path: str, rules: dict[str, list[str]]) -> list[str]:
    return [rule for rule, prefixes in rules.items()
            if any(path == prefix or path.startswith(prefix + "/") for prefix in prefixes)]


def check_guardrails(task: dict, spec: dict, *, diff: dict | None = None) -> list[dict]:
    if not any((spec.get("guardrails") or {}).values()):
        return []
    rows = (_collect_diff_rows(task) if diff is None or diff.get("summary", {}).get("truncated")
            else diff["files"])
    return guardrail_violations(spec, rows)


def guardrail_violations(spec: dict, rows: list[dict]) -> list[dict]:
    rules = spec.get("guardrails") or {}
    violations: list[dict] = []
    for row in rows:
        path, change = row["path"], row["status"]
        for rule in sorted(_matching_rules(path, rules)):
            if rule == "protected_paths" or change == "D":
                violations.append({"rule": rule, "path": path, "change": _CHANGE.get(change, change)})
                if len(violations) >= MAX_DIFF_LIST:
                    return violations
    return violations


def product_id(task: dict) -> str:
    if host_git.enabled(task.get("spec") or {}):
        return host_git.current_id(task)
    return "product-" + tree_fingerprint(task["worktree_path"], ignored=shared_links_for(task))


def validate_acceptance(task: dict, note_bytes: bytes | None) -> tuple[dict | None, str | None]:
    """Check the product binding and return a matching receipt and attachment digest."""
    from ato.evidence import current_product_id

    saved = task["product"]
    require(task["status"] == "completed" and saved is not None
            and not task["legacy_advisory_completion"], "CHECKS_REQUIRED")
    require(saved["base"] == task["base_commit"] and current_product_id(task) == saved["product_id"],
            "PRODUCT_CHANGED", task["id"])
    attachment_sha = sha256_bytes(note_bytes) if note_bytes is not None else None
    existing = task["acceptance"]
    if (existing is not None and existing.get("product_id") == saved["product_id"]
            and existing.get("base_commit", task["spec"].get("base_ref")) == task["base_commit"]):
        require(attachment_sha is None or existing.get("attachment_sha256") == attachment_sha,
                "DECISION_CONFLICT", task["id"])
        return existing, attachment_sha
    return None, attachment_sha


def build_product(task: dict, checks: list[dict], *, diff_data: dict | None = None,
                  snapshot_id: str | None = None) -> dict:
    checks_sha = sha256_bytes(canonical_json([c["receipt_id"] for c in checks]))
    product: dict = {
        "product_id": snapshot_id or product_id(task),
        "base": task["base_commit"],
        "branch": task["branch"],
        "worktree": task["worktree_path"],
        "checks_sha256": checks_sha,
    }
    try:
        d = collect_diff(task) if diff_data is None else diff_data
        product["diff_summary"] = d["summary"]
    except (OSError, ValueError, subprocess.SubprocessError):
        pass
    return product


def run_checks(task: dict, spec: dict, *,
               stop_check=None, on_child: object = None, on_activity=None,
               initial_product_id: str | None = None) -> tuple[list[dict], bool]:
    """Run all frozen host command acceptance checks independently of the worker."""
    wt = Path(task["worktree_path"]).resolve()
    env, secrets = _check_environment()
    results: list[dict] = []
    all_passed = True
    snapshot = initial_product_id
    for criterion in spec["worker_contract"]["acceptance"]:
        if criterion["kind"] != "command":
            continue
        cid = criterion["id"]
        passed = True
        excerpts: list[str] = []
        invocations: list[dict] = []
        diagnostic = None
        criterion_snapshot = snapshot
        for argv in criterion["checks"]:
            if stop_check is not None and stop_check():
                raise TaskError("STOPPED", task["id"])
            try:
                rc, stdout, stderr, code = run_bounded_subprocess(
                    argv, cwd=wt, env=env, timeout=None,
                    stop_check=stop_check, on_child=on_child, on_activity=on_activity,
                )
            except OSError as exc:
                code = {
                    errno.EACCES: "HOST_CHECK_ENVIRONMENT_BLOCKED", errno.EPERM: "HOST_CHECK_ENVIRONMENT_BLOCKED",
                    errno.ENOENT: "HOST_CHECK_EXECUTABLE_UNAVAILABLE", errno.ENOEXEC: "HOST_CHECK_EXECUTABLE_UNAVAILABLE",
                }.get(exc.errno, "PROCESS_ERROR")
                rc, stdout, stderr = -1, b"[check invocation failed]", b""
            if code == "STOPPED":
                raise TaskError("STOPPED", task["id"])
            if snapshot is not None:
                snapshot = product_id(task)
                if snapshot != criterion_snapshot:
                    criterion_snapshot = None
            if code == "PROCESS_ERROR" and any(
                _CHECK_ENVIRONMENT_DENIAL.search(stream[-MAX_CHECK_LOG:]) for stream in (stdout, stderr)
            ):
                code = "HOST_CHECK_ENVIRONMENT_BLOCKED"
            text = redact_secrets(b"\n".join((stdout, stderr)).decode("utf-8", "replace"), secrets)[-MAX_CHECK_LOG:]
            cmd_ok = rc == 0 and code == "OK"
            invocations.append({"argv": argv, "returncode": rc, "passed": cmd_ok})
            excerpts.append(text)
            if not cmd_ok:
                passed = False
                if diagnostic is None or (code in HOST_CHECK_ERRORS and diagnostic["code"] not in HOST_CHECK_ERRORS):
                    diagnostic = {"command_index": len(invocations), "code": code, "returncode": rc}
            if initial_product_id is not None and criterion_snapshot is None:
                break  # Subsequent invocations cannot attest to the original product.
        state = "passed" if passed else "failed"
        if not passed:
            all_passed = False
        receipt_id = sha256_bytes(canonical_json({
            "task_id": task["id"], "criterion_id": cid, "state": state, "invocations": invocations,
        }))
        results.append({
            "criterion_id": cid,
            "state": state,
            "receipt_id": receipt_id,
            "diagnostic": diagnostic,
            "output_excerpt": "\n".join(excerpts)[-MAX_CHECK_LOG:],
            **({"product_id": criterion_snapshot} if initial_product_id is not None else {}),
        })
    return results, all_passed
