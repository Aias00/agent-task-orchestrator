"""Local, content-only conflict repair. The DAG lease owns every journal transition."""
from __future__ import annotations

from contextlib import contextmanager
import json
import os
from pathlib import Path
import re
import shutil
import stat
import time
import subprocess
import sys
import tempfile

from ato import config, process, product, worktree
from ato.adapters.base import run_bounded_subprocess
from ato.spec import TaskError, canonical_json, require as require_task, sha256_bytes, strict_json
from ato.workflows import products
from ato.workflows.spec import digest

MAX_PATHS = 32
MAX_FILE = 32 * 1024
MAX_REQUEST = 512 * 1024
WORKER_SECONDS = 120
CHECK_SECONDS = 60
TERMINAL = {"unavailable", "failed", "needs_input", "unknown", "stale"}
CLEANUP_UNKNOWN = "REPAIR_CLEANUP_UNVERIFIED"
BUILTIN = "builtin-text-v1"
SEATBELT = "/usr/bin/sandbox-exec"
PATH = re.compile(r"[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)*\Z")
MARKER = re.compile(r"^(?:<{7,}|={7,}|>{7,}|\|{7,})(?:\s|$)", re.M)


class RepairError(ValueError):
    def __init__(self, code):
        self.code = code
        super().__init__(code)


def require(condition, code):
    if code.startswith("REPAIR_"):
        if not condition:
            raise RepairError(code)
    else:
        require_task(condition, code)


def repair_parents():
    raw = os.environ.get("ATO_CONFLICT_REPAIR_PARENTS")
    if raw is None:
        return None
    return {part.strip() for part in raw.split(",")
            if re.fullmatch(r"task-[0-9a-f]{32}", part.strip())}


def repair_allowed(identity):
    parents = repair_parents()
    return parents is None or identity in parents


def can_reopen(identity, receipt):
    return repair_allowed(identity) and (
        receipt.get("reason") == "REPAIR_NOT_AUTHORIZED"
        or receipt.get("reason") == "REPAIR_WORKER_UNAVAILABLE" and not receipt.get("selection_version"))


def conflict_key(parent, node):
    conflict = (node.get("manifest") or {}).get("conflict") or {}
    return ":".join(("parent-conflict", parent["id"], node["task_id"], str(node["generation"]),
                     conflict["previous_head"], conflict["commit"]))


def current(parent, node):
    if node["state"] != "integration_conflict" or not (node.get("manifest") or {}).get("conflict"):
        return None
    return (node.get("conflict_repairs") or {}).get(conflict_key(parent, node))


def public_receipt(receipt):
    return {field: receipt[field] for field in ("state", "reason", "program", "commit", "checks_sha256")
            if receipt.get(field)}


def visible(parent, node):
    active = current(parent, node)
    if active:
        return public_receipt(active)
    commit = ((node.get("manifest") or {}).get("resolution") or {}).get("commit")
    return next((public_receipt(r) for r in (node.get("conflict_repairs") or {}).values()
                 if commit and r.get("commit") == commit and r["state"] == "resolved"), None)


def authorization(parent, target):
    source = parent["spec"]["parent"]["worker_contract"]
    if (parent["state"].get("backend") != "local" or parent["state"].get("cluster_mirror")
            or not isinstance(source.get("authorization"), str) or not source["authorization"].strip()
            or source["authorization"] != target.get("authorization")
            or any(c.get("sandbox") != "workspace-write" or (c.get("permissions") or {}).get("writable_roots")
                   for c in (source, target))):
        return None
    return digest([source["authorization"], source["scope"], target["scope"]])


def _seatbelt_available():
    return sys.platform == "darwin" and os.access(SEATBELT, os.X_OK)


def worker_command(repo):
    raw = os.environ.get("ATO_CONFLICT_REPAIR_WORKER")
    if raw is None:
        return BUILTIN
    path = Path(raw)
    if not _seatbelt_available() or not path.is_absolute():
        return None
    try:
        path = path.resolve(strict=True)
        if (any(path.is_relative_to(root.resolve()) for root in (Path(repo), config.worktrees_dir()))
                or not path.is_file() or not os.access(path, os.X_OK)):
            return None
    except (OSError, RuntimeError):
        return None
    return path


def _sandbox(program, cwd, scratch, *, check=False):
    literal = json.dumps(str(program))
    runtime = json.dumps(str(scratch))
    profile = ('(version 1)(deny default)(allow process-fork)(allow sysctl-read)'
               f'(allow process-exec (literal {literal}))'
               f'(allow file-read* (literal {literal}) (literal {runtime})'
               ' (subpath "/System/Library") (subpath "/usr/lib") (literal "/dev/null"))')
    if check:
        profile += (f'(allow file-read* (subpath {json.dumps(str(cwd))}) (subpath {runtime})'
                    ' (subpath "/usr/bin") (subpath "/bin"))'
                    f'(allow file-write* (subpath {runtime}) (literal "/dev/null"))'
                    ' (allow process-exec (subpath "/usr/bin") (subpath "/bin"))')
    return [SEATBELT, "-p", profile, str(program)]


def isolated_worker(program, request, *, cwd, stop_check, on_child):
    return run_bounded_subprocess(_sandbox(program, cwd, cwd), cwd=cwd,
                                  env={"PATH": os.defpath, "LANG": "C", "HOME": str(cwd)},
                                  prompt=canonical_json(request).decode(), timeout=WORKER_SECONDS,
                                  stop_check=stop_check, on_child=on_child, stderr_limit=4096)


def isolated_check(argv, *, cwd, timeout, stop_check, on_child):
    # This exact grep invocation needs one data file and runs unchanged in a
    # private directory. Other commands must run in the checkout sandbox.
    with tempfile.TemporaryDirectory(prefix="ato-conflict-check-") as runtime:
        scratch = Path(runtime).resolve()
        env = {"PATH": os.defpath, "LANG": "C", "HOME": str(scratch), "TMPDIR": str(scratch)}
        if len(argv) == 6 and argv[:3] == ["/usr/bin/grep", "-Fqx", "-e"] and argv[4] == "--":
            name = argv[5]
            require(name != "-" and _safe_path(name), "REPAIR_CHECKS_FAILED")
            contents = _file(cwd, name)
            clone = scratch / name
            clone.parent.mkdir(parents=True, exist_ok=True)
            clone.write_bytes(contents.encode())
            clone.chmod(0o400)
            command, directory = argv, scratch
        else:
            require(_seatbelt_available(), "REPAIR_CHECK_SANDBOX_UNAVAILABLE")
            command, directory = _check_command(argv, cwd, scratch), cwd
        result = run_bounded_subprocess(command, cwd=directory, env=env, timeout=timeout,
                                        stop_check=stop_check, on_child=on_child, stderr_limit=4096)
        require(not (result[0] and result[2].startswith(b"sandbox-exec:")), "REPAIR_CHECK_SANDBOX_UNAVAILABLE")
        return result


def _check_command(argv, cwd, scratch):
    name = argv[0]
    path = (cwd / name) if "/" in name else shutil.which(name)
    if not path:
        raise RepairError("REPAIR_CHECKS_FAILED")
    program = Path(path).resolve(strict=True)
    return [*_sandbox(program, cwd, scratch, check=True), *argv[1:]]


def _git(path, *args, **kwargs):
    return worktree.git_run(path, *args, env=worktree.checkout_env(path), **kwargs)


def _text(path, *args):
    return _git(path, *args)[0].decode().removesuffix("\n")


def _safe_path(path):
    return PATH.fullmatch(path) and all(part.lower() not in {".", "..", ".git", ".gitattributes"}
                                       for part in path.split("/"))


def _paths(index):
    stages = {}
    for entry in index.split(b"\0"):
        if not entry:
            continue
        header, raw = entry.split(b"\t", 1)
        mode, oid, stage = header.decode().split()
        if stage == "0":
            continue
        path = _repair_text(raw)
        require(_safe_path(path), "REPAIR_UNSUPPORTED_PATH")
        stages.setdefault(path, {})[stage] = (mode, oid)
    require(0 < len(stages) <= MAX_PATHS, "REPAIR_UNSUPPORTED_PATH")
    for versions in stages.values():
        require(set(versions) == {"1", "2", "3"} and {mode for mode, _ in versions.values()} <= {"100644"},
                "REPAIR_UNSUPPORTED_PATH")
    return stages


def _file(path, name):
    target = path / name
    st = target.lstat()
    require(target.resolve() == target and stat.S_ISREG(st.st_mode) and st.st_nlink == 1
            and st.st_size <= MAX_FILE, "REPAIR_UNSUPPORTED_PATH")
    return _repair_text(target.read_bytes())


def _repair_text(data):
    require(b"\0" not in data, "REPAIR_UNSUPPORTED_PATH")
    try:
        return data.decode()
    except UnicodeDecodeError as exc:
        raise RepairError("REPAIR_UNSUPPORTED_PATH") from exc


def _witness(path, prior, incoming, branch, *, staged=None):
    require(_text(path, "symbolic-ref", "HEAD") == "refs/heads/" + branch
            and _text(path, "rev-parse", "HEAD") == prior
            and _text(path, "rev-parse", "--verify", "MERGE_HEAD") == incoming,
            "REPAIR_STALE")
    index = _git(path, "ls-files", "-s", "-z")[0]
    require(staged is None or index == staged, "REPAIR_STALE")
    flags = _git(path, "ls-files", "-v", "-z")[0].split(b"\0")
    require(not any(row[:1] == b"S" or row[:1].islower() for row in flags), "REPAIR_STALE")
    paths = _paths(index)
    dirty = _git(path, "diff", "--no-ext-diff", "--no-textconv", "--name-only", "-z")[0]
    require({_repair_text(part) for part in dirty.split(b"\0") if part} == set(paths)
            and not _git(path, "ls-files", "--others", "-z")[0], "REPAIR_STALE")
    files = {name: _file(path, name) for name in paths}
    return index, paths, files


def _blob(path, oid):
    require(int(_text(path, "cat-file", "-s", oid)) <= MAX_FILE, "REPAIR_UNSUPPORTED_PATH")
    return _repair_text(_git(path, "cat-file", "blob", oid)[0])


def _checks(engine, workflow, name, path, commit, stop, on_child):
    definitions = [engine._definition(workflow, dep) for dep in engine._dependencies(workflow, name)]
    receipts = []
    deadline = time.monotonic() + CHECK_SECONDS
    for spec in definitions:
        commands = [criterion for criterion in spec["worker_contract"]["acceptance"] if criterion["kind"] == "command"]
        require(commands, "REPAIR_CHECKS_REQUIRED")
        for criterion in commands:
            for argv in criterion["checks"]:
                remaining = deadline - time.monotonic()
                require(remaining > 0 and not stop(), "REPAIR_CHECKS_FAILED")
                rc, _, _, result = isolated_check(argv, cwd=path, timeout=remaining, stop_check=stop, on_child=on_child)
                require(rc == 0 and result == "OK" and _clean_at(path, commit), "REPAIR_CHECKS_FAILED")
            receipts.append([spec["worker_contract"]["objective"], criterion["id"]])
    return digest(receipts)


def _clean_at(path, commit):
    return (_text(path, "rev-parse", "HEAD") == commit
            and _git(path, "rev-parse", "--verify", "--quiet", "MERGE_HEAD", allowed=(0, 1))[1] == 1
            and not _git(path, "status", "--porcelain=v1", "-z", "--untracked-files=all")[0])


def _commit(path, prior, incoming):
    tree = _text(path, "write-tree")
    env = dict(worktree.checkout_env(path), **worktree.RETENTION_IDENTITY,
               GIT_AUTHOR_DATE="2000-01-01T00:00:00+00:00", GIT_COMMITTER_DATE="2000-01-01T00:00:00+00:00")
    return worktree.git_run(path, "-c", "commit.gpgsign=false", "commit-tree", tree, "-p", prior, "-p", incoming,
                            input_data=b"ATO conflict repair\n", env=env)[0].decode().strip()


def _integration(workflow, name, node):
    manifest = node["manifest"]
    expected = products.binding(workflow["spec"], products.stable_task_id(
        workflow["id"], f"input/{name}/{node['generation']}"), workflow["spec"]["base_commit"])
    require(manifest["integration"] == expected and manifest["parent_spec_sha256"] == workflow["spec_digest"], "REPAIR_STALE")
    path = worktree.verify_worktree(expected)
    conflict = manifest["conflict"]
    prior, incoming = conflict["previous_head"], conflict["commit"]
    require(any(d["node"] == conflict["source"] and d["commit"] == incoming
                and _text(path, "rev-parse", incoming + "^{tree}") == d["tree"] for d in manifest["dependencies"])
            and all(products.ancestor(path, expected["base_commit"], x) for x in (prior, incoming))
            and not _git(path, "config", "--get-regexp", r"^merge\..*\.driver$", allowed=(0, 1))[0],
            "REPAIR_STALE")
    return path, expected["branch"], prior, incoming


def _lines(text):
    *terminated, tail = text.split("\n")
    return [line + "\n" for line in terminated] + ([tail] if tail else [])


def _edit(base, side):
    limit = min(len(base), len(side))
    start = suffix = 0
    while start < limit and base[start] == side[start]:
        start += 1
    while suffix < limit and base[-suffix - 1] == side[-suffix - 1]:
        suffix += 1
    # If the unchanged ends overlap, repeated lines allow more than one
    # placement of an insertion or deletion.
    require(start + suffix <= limit, "REPAIR_AMBIGUOUS")
    return start, len(base) - suffix, side[start:len(side) - suffix]


def _merge_text(base, ours, theirs):
    if ours == theirs or theirs == base:
        return ours
    if ours == base:
        return theirs
    original = _lines(base)
    left, right = sorted((_edit(original, _lines(ours)), _edit(original, _lines(theirs))),
                         key=lambda edit: edit[0])
    start, end, replacement = left
    other_start, other_end, other_replacement = right
    # Adjacent replacements commute. An insertion at a shared boundary
    # leaves ordering undefined, as does any overlap between the edits.
    require(end < other_start or end == other_start and start < end and other_start < other_end,
            "REPAIR_AMBIGUOUS")
    return "".join(original[:start] + replacement + original[end:other_start]
                   + other_replacement + original[other_end:])


def _propose(program, request, *, stop, on_child):
    if program == BUILTIN:
        return {path: _merge_text(**versions) for path, versions in request["files"].items()}
    with tempfile.TemporaryDirectory(prefix="ato-conflict-worker-") as runtime:
        rc, stdout, stderr, result = isolated_worker(program, request, cwd=Path(runtime).resolve(),
                                                     stop_check=stop, on_child=on_child)
    require(not (rc and stderr.startswith(b"sandbox-exec:")), "REPAIR_WORKER_UNAVAILABLE")
    require(rc == 0 and result == "OK" and len(stdout) <= MAX_REQUEST, "REPAIR_WORKER_FAILED")
    reply = strict_json(stdout)
    if reply == {"status": "needs_input"}:
        raise RepairError("REPAIR_AMBIGUOUS")
    require(isinstance(reply, dict) and reply.keys() == {"status", "files"} and reply["status"] == "resolved"
            and isinstance(reply["files"], dict), "REPAIR_INVALID_CONTENT")
    return reply["files"]


def _candidate(engine, workflow, name, node, receipt, program, *, stop, on_child):
    authority, branch, prior, incoming = _integration(workflow, name, node)
    index, paths, files = _witness(authority, prior, incoming, branch)
    require(set(paths) == set(node["manifest"]["conflict"]["paths"]), "REPAIR_STALE")
    require(all(MARKER.search(contents) for contents in files.values()), "REPAIR_UNSUPPORTED_PATH")
    spec = engine._definition(workflow, name)
    rows = [{"path": path, "status": "M"} for path in paths]
    require(not any(product.guardrail_violations(s, rows) for s in (workflow["spec"]["parent"], spec)),
            "REPAIR_GUARDRAILS")
    require(all(any(c["kind"] == "command" for c in engine._definition(workflow, d)["worker_contract"]["acceptance"])
                for d in engine._dependencies(workflow, name)), "REPAIR_CHECKS_REQUIRED")

    binding = _proof_binding(workflow, receipt, prior)
    products.ensure_worktree(binding)
    proof = Path(binding["worktree_path"])
    env = dict(worktree.checkout_env(proof), **worktree.RETENTION_IDENTITY)
    _, code = worktree.git_run(proof, "-c", "commit.gpgsign=false", "-c", "rerere.enabled=false", "-c", "merge.autoStash=false",
                   "merge", "--no-ff", "--no-edit", "--no-verify", "-s", "ort", incoming, allowed=(0, 1), env=env)
    require(code == 1, "REPAIR_STALE")
    _, _, replay = _witness(proof, prior, incoming, binding["branch"], staged=index)
    require(replay == files, "REPAIR_STALE")
    request = {"version": 1, "request_key": receipt["key"], "objective": spec["worker_contract"]["objective"],
               "scope": spec["worker_contract"]["scope"], "files": {
                   path: {"base": _blob(proof, versions["1"][1]), "ours": _blob(proof, versions["2"][1]),
                          "theirs": _blob(proof, versions["3"][1])} for path, versions in paths.items()}}
    require(len(canonical_json(request)) <= MAX_REQUEST and not stop(), "REPAIR_UNSUPPORTED_PATH")
    proposed = _propose(program, request, stop=stop, on_child=on_child)
    require(not stop(), "REPAIR_STALE")
    _, _, current_files = _witness(authority, prior, incoming, branch, staged=index)
    require(current_files == files, "REPAIR_STALE")
    require(proposed.keys() == paths.keys() and len(canonical_json(proposed)) <= MAX_REQUEST, "REPAIR_INVALID_CONTENT")
    for path, contents in proposed.items():
        require(isinstance(contents, str) and len(contents.encode()) <= MAX_FILE
                and "\0" not in contents and not MARKER.search(contents) and contents != files[path],
                "REPAIR_INVALID_CONTENT")
        (proof / path).write_bytes(contents.encode())
    _git(proof, "--literal-pathspecs", "add", "--", *paths)
    after = _git(proof, "ls-files", "-s", "-z")[0]

    def unaffected(entries):
        return {line for line in entries.split(b"\0") if line and line.split(b"\t", 1)[1].decode() not in paths}

    require(unaffected(after) == unaffected(index) and not _git(proof, "ls-files", "-u", "-z")[0],
            "REPAIR_INVALID_CONTENT")
    for path, contents in proposed.items():
        require(_git(proof, "cat-file", "blob", ":" + path)[0] == contents.encode(),
                "REPAIR_INVALID_CONTENT")
    commit = _commit(proof, prior, incoming)
    _git(proof, "reset", "--hard", commit)
    checks = _checks(engine, workflow, name, proof, commit, stop, on_child)
    ref = _candidate_ref(receipt)
    _git(proof, "update-ref", "--no-deref", ref, commit, "0" * len(commit))
    return {"commit": commit, "checks_sha256": checks, "witness": digest([sha256_bytes(index), files])}


def _proof_binding(workflow, receipt, prior):
    return products.binding(workflow["spec"], products.stable_task_id(workflow["id"], "repair/" + receipt["key"]), prior)


def _remove_proof(workflow, receipt, prior):
    binding = _proof_binding(workflow, receipt, prior)
    if Path(binding["worktree_path"]).exists():
        worktree.verify_worktree(binding)
        _git(binding["repo_root"], "worktree", "remove", "--force", binding["worktree_path"])
    root = binding["repo_root"]
    ref = "refs/heads/" + binding["branch"]
    head, code = _git(root, "rev-parse", "--verify", "--quiet", ref, allowed=(0, 1))
    if code == 0:
        require(_git(root, "symbolic-ref", "--quiet", ref, allowed=(0, 1))[1] == 1, "REPAIR_STALE")
        _git(root, "update-ref", "--no-deref", "-d", ref, head.decode().strip())


def _candidate_ref(receipt):
    return "refs/ato/conflict-repairs/" + sha256_bytes(receipt["key"].encode())


@contextmanager
def _fence(engine, workflow, name, receipt):
    with engine.store.tx() as con:
        row = con.execute("SELECT * FROM workflows WHERE id=?", (workflow["id"],)).fetchone()
        fresh = engine.store._decode(row)
        member = fresh["state"]["nodes"][name]
        require(not fresh["stop_requested"], "STOPPED")
        require(fresh["owner"] == receipt["owner"] and fresh["spec_digest"] == receipt["spec_sha256"]
                and fresh["control_epoch"] == receipt["epoch"] and member["state"] == "integration_conflict"
                and (current(fresh, member) or {}).get("key") == receipt["key"]
                and digest(member["manifest"]) == receipt["manifest_sha256"], "REPAIR_STALE")
        yield con


def _apply(engine, workflow, name, node, receipt):
    authority, branch, prior, incoming = _integration(workflow, name, node)
    commit = receipt["commit"]
    with _fence(engine, workflow, name, receipt) as con:
        require(_text(authority, "symbolic-ref", "HEAD") == "refs/heads/" + branch
                and _git(authority, "symbolic-ref", "--quiet", _candidate_ref(receipt), allowed=(0, 1))[1] == 1
                and _text(authority, "rev-parse", _candidate_ref(receipt)) == commit
                and _text(authority, "show", "-s", "--format=%P", commit) == prior + " " + incoming,
                "REPAIR_STALE")
        if not _clean_at(authority, commit):
            index, _, files = _witness(authority, prior, incoming, branch)
            require(digest([sha256_bytes(index), files]) == receipt["witness"], "REPAIR_STALE")
            _git(authority, "reset", "--hard", commit)
        engine._plan_resolve(workflow, name, commit)
        receipt.update(state="resolved", reason=None)
        engine.store.save(workflow, connection=con)


def cleanup(workflow, node, receipt):
    pid, birth = receipt.get("pid"), receipt.get("birth")
    if pid and (not birth or not process.stop_owned_group(pid, birth)):
        return False
    _remove_proof(workflow, receipt, node["manifest"]["conflict"]["previous_head"])
    return True


def recover(engine, workflow, name, *, stopped=False):
    node = workflow["state"]["nodes"][name]
    receipt = current(workflow, node)
    if not receipt or receipt["state"] != "running":
        return True
    try:
        cleaned = cleanup(workflow, node, receipt)
    except (TaskError, OSError, ValueError, subprocess.TimeoutExpired):
        cleaned = False
    if not cleaned:
        receipt["reason"] = CLEANUP_UNKNOWN
        engine._save(workflow)
        return False
    receipt.update(state="stale" if stopped else "unknown",
                   reason="STOPPED" if stopped else "REPAIR_DELIVERY_UNKNOWN")
    receipt.pop("pid", None)
    receipt.pop("birth", None)
    engine._save(workflow)
    return True


def drive(engine, workflow, name):
    node = workflow["state"]["nodes"][name]
    key = conflict_key(workflow, node)
    receipts = node.setdefault("conflict_repairs", {})
    prior = receipts.get(key)
    allowed = repair_allowed(workflow["id"])
    if prior and prior["state"] in TERMINAL and not can_reopen(workflow["id"], prior):
        return
    auth = authorization(workflow, engine._definition(workflow, name)["worker_contract"])
    # Do not issue or import a proposal after authority changes. A previously
    # accepted automatic candidate is only replayable with current authority.
    if prior and prior["state"] in {"running", "ready", "resolved"}:
        receipt = prior
        if receipt["state"] == "running":
            return  # Abandoned claims are recovered before observing dependencies.
        if (receipt["state"] != "ready" or not allowed or not auth or receipt["authorization_sha256"] != auth
                or receipt["owner"] != workflow["owner"] or receipt["epoch"] != workflow["control_epoch"]
                or receipt["spec_sha256"] != workflow["spec_digest"]
                or receipt["manifest_sha256"] != digest(node["manifest"])):
            receipt.update(state="stale", reason="REPAIR_STALE")
            engine._save(workflow)
            return
    else:
        receipt = receipts[key] = {
            "key": key, "epoch": workflow["control_epoch"], "owner": workflow["owner"],
            "spec_sha256": workflow["spec_digest"], "manifest_sha256": digest(node["manifest"]),
            "authorization_sha256": auth, "state": "running", "reason": None, "selection_version": 1,
        }
        if prior:
            receipt["previous"] = prior
        program = worker_command(workflow["spec"]["repo_root"]) if allowed and auth else None
        if not program:
            receipt.update(state="unavailable", reason=("REPAIR_NOT_AUTHORIZED" if not allowed else
                                                       "REPAIR_AUTHORITY_MISSING" if not auth else "REPAIR_WORKER_UNAVAILABLE"))
        if program:
            receipt["program"] = str(program)
            workflow["state"].update(status="running", reason=None)
        engine._save(workflow)
        if not program:
            return

        def stop():
            fresh = engine.store.get(workflow["id"])
            return (fresh["stop_requested"] or fresh["control_epoch"] != receipt["epoch"]
                    or fresh["owner"] != receipt["owner"] or fresh["spec_digest"] != receipt["spec_sha256"])

        def launched(pid, birth):
            if pid is not None:
                require(birth, "REPAIR_DELIVERY_UNKNOWN")
                with _fence(engine, workflow, name, receipt) as con:
                    receipt.update(pid=pid, birth=birth)
                    engine.store.save(workflow, connection=con)

        try:
            witness = _candidate(engine, workflow, name, node, receipt, program, stop=stop, on_child=launched)
            if not cleanup(workflow, node, receipt):
                return
            with _fence(engine, workflow, name, receipt) as con:
                receipt.update(witness, state="ready")
                receipt.pop("pid", None)
                receipt.pop("birth", None)
                engine.store.save(workflow, connection=con)
        except (TaskError, OSError, ValueError, subprocess.TimeoutExpired) as exc:
            reason = exc.code if isinstance(exc, RepairError) else "REPAIR_INVALID_EVIDENCE"
            if not cleanup(workflow, node, receipt):
                return
            receipt.pop("pid", None)
            receipt.pop("birth", None)
            receipt.update(state="needs_input" if reason in {"REPAIR_AMBIGUOUS", "REPAIR_CHECKS_REQUIRED"}
                           else "stale" if reason == "REPAIR_STALE" or stop()
                           else "unavailable" if reason in {"REPAIR_WORKER_UNAVAILABLE", "REPAIR_CHECK_SANDBOX_UNAVAILABLE"}
                           else "failed", reason=reason)
            engine._save(workflow)
            return
    for dep in engine._dependencies(workflow, name):
        report = engine._reconcile(workflow, dep)
        pinned = workflow["state"]["nodes"][dep]
        if (not report or report["state"] != "verified" or pinned["state"] != "passed"
                or node["state"] != "integration_conflict"
                or next((d for d in node["manifest"]["dependencies"] if d["node"] == dep), None)
                != {"node": dep, **pinned["artifact"]}):
            return
    try:
        _apply(engine, workflow, name, node, receipt)
    except (TaskError, OSError, ValueError, subprocess.TimeoutExpired) as exc:
        if isinstance(exc, TaskError) and exc.code == "STOPPED":
            return
        receipt.update(state="stale", reason="REPAIR_STALE")
        engine._save(workflow)
