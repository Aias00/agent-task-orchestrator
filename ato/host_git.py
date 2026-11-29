"""Content binding and hook-free publication for opted-in standalone tasks."""
from contextlib import contextmanager
import errno
import hashlib
import os
from pathlib import Path
import stat
import subprocess

from ato import worktree
from ato.spec import COMMIT_RE, TaskError, canonical_json, require, sha256_bytes, valid_id

PENDING = "HOST_FINALIZATION_PENDING"
FAILURE = "HOST_GIT_FAILED"
CONFLICT = "HOST_GIT_CONFLICT"
CLUSTER_ORIGIN = "cluster_host_git"
_IO_ERRORS = (OSError, ValueError, subprocess.SubprocessError)


def enabled(spec):
    return spec.get("worker_contract", {}).get("commit_on_completion") is True


def receipt(task):
    return (task.get("product") or {}).get("host_finalization")


def pending(task):
    saved = receipt(task)
    return saved is not None and saved["state"] in {"pending", "blocked"}


def _branch_oid(task, wt, env):
    ref = "refs/heads/" + task["branch"]
    require(valid_id(task["id"], "task") and task["branch"] == "ato/" + task["id"]
            and task["base_commit"] == task["spec"]["base_ref"]
            and COMMIT_RE.fullmatch(task["base_commit"]), "BINDING_CHANGED")
    git_dir = Path(worktree.git_text(wt, "rev-parse", "--absolute-git-dir", env=env)).resolve(strict=True)
    require(git_dir.parent == Path(task["repo_key"]) / "worktrees"
            and not (wt / ".git").is_symlink()
            and Path((git_dir / "gitdir").read_text().rstrip("\n")) == wt / ".git", "BINDING_CHANGED")
    symbolic, code = worktree.git_run(wt, "symbolic-ref", "--quiet", "--no-recurse", "HEAD",
                                      allowed=(0, 1), env=env)
    require(code == 0 and symbolic == (ref + "\n").encode(), "BINDING_CHANGED")
    _, code = worktree.git_run(wt, "symbolic-ref", "--quiet", "--no-recurse", ref,
                               allowed=(0, 1), env=env)
    require(code == 1, CONFLICT)
    oid, code = worktree.git_run(wt, "rev-parse", "--verify", "--quiet", ref, allowed=(0, 1), env=env)
    value = oid.decode("ascii").strip()
    require(code == 0 and COMMIT_RE.fullmatch(value), CONFLICT)
    return value


def _excluded(task, name):
    return any(name == root or name.startswith(root + "/")
               for root in {".codex/tasks", *worktree.shared_links_for(task)})


@contextmanager
def _entry_parent(root_fd, parts):
    # A tracked directory may have been replaced with a symlink. Never traverse it.
    fd = os.dup(root_fd)
    try:
        for part in parts:
            try:
                child = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=fd)
            except OSError as exc:
                if exc.errno == errno.ELOOP:
                    raise NotADirectoryError from None
                raise
            os.close(fd)
            fd = child
        yield fd
    finally:
        os.close(fd)


def _read_entry(root_fd, name):
    parts = name.split("/")
    require(not any(p in {"", ".", "..", ".git"} for p in parts), FAILURE)
    try:
        with _entry_parent(root_fd, parts[:-1]) as parent:
            leaf = parts[-1]
            st = os.stat(leaf, dir_fd=parent, follow_symlinks=False)
            if stat.S_ISLNK(st.st_mode):
                return "120000", os.fsencode(os.readlink(leaf, dir_fd=parent))
            if stat.S_ISDIR(st.st_mode):
                return None
            require(stat.S_ISREG(st.st_mode), FAILURE)
            fd = os.open(leaf, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=parent)
            with os.fdopen(fd, "rb") as stream:
                before = os.fstat(stream.fileno())
                require(stat.S_ISREG(before.st_mode), FAILURE)
                data = stream.read()
                after = os.fstat(stream.fileno())
                require((before.st_size, before.st_mtime_ns, before.st_ctime_ns) ==
                        (after.st_size, after.st_mtime_ns, after.st_ctime_ns), "PRODUCT_CHANGED")
                return ("100755" if before.st_mode & stat.S_IXUSR else "100644"), data
    except (FileNotFoundError, NotADirectoryError):
        return None


def _entries(raw, *, index=False):
    rows = {}
    for row in raw.split(b"\0"):
        if not row:
            continue
        meta, name = row.split(b"\t", 1)
        mode, first, second = meta.decode("ascii").split()
        require(not index or second == "0", FAILURE)
        rows[os.fsdecode(name)] = (mode, first if index else second)
    return rows


def _snapshot(task, *, write=False, expected_entries=None):
    wt = worktree.verify_worktree(task)
    env = worktree.checkout_env(wt)
    base = task["base_commit"]
    baseline = _entries(worktree.git_run(wt, "ls-tree", "-rz", "--full-tree", base, env=env)[0])
    staged = _entries(worktree.git_run(wt, "ls-files", "--stage", "-z", env=env)[0], index=True)
    other = {os.fsdecode(p) for p in worktree.git_run(
        wt, "ls-files", "--others", "--exclude-standard", "-z", env=env)[0].split(b"\0") if p}
    ignored_staged = {os.fsdecode(p) for p in worktree.git_run(
        wt, "ls-files", "--cached", "--ignored", "--exclude-standard", "-z", env=env)[0].split(b"\0") if p}
    # A nested repository is outside the product. Git reports it as a directory.
    names = sorted(set(baseline) | (set(staged) - ignored_staged) | {p for p in other if not p.endswith("/")})
    object_format = worktree.git_text(wt, "rev-parse", "--show-object-format", env=env)
    rows, entries = [], {}
    root_fd = os.open(wt, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        for name in names:
            original = baseline.get(name)
            if _excluded(task, name):
                if original:
                    entries[name] = original
                continue
            entry = staged.get(name)
            visible = _read_entry(root_fd, name)
            if visible is None and entry and entry[0] == "160000":
                entries[name] = entry
                rows.append([os.fsencode(name).hex(), *entry])
                continue
            if visible is None:
                continue
            mode, data = visible
            blob = hashlib.new(object_format)
            blob.update(f"blob {len(data)}\0".encode("ascii"))
            blob.update(data)
            oid = blob.hexdigest()
            entries[name] = (mode, oid)
            rows.append([os.fsencode(name).hex(), mode, sha256_bytes(data)])
            if write and (not original or original[1] != oid):
                require(expected_entries is None or entries[name] == expected_entries.get(name), "PRODUCT_CHANGED")
                written = worktree.git_run(wt, "hash-object", "-w", "--stdin", env=env, input_data=data)[0]
                require(written.strip().decode("ascii") == oid, FAILURE)
    finally:
        os.close(root_fd)
    identity = "product-" + sha256_bytes(canonical_json(["host-git-v1", base, rows]))
    return wt, env, baseline, entries, identity


def snapshot(task):
    try:
        return _snapshot(task)
    except TaskError:
        raise
    except _IO_ERRORS:
        raise TaskError(FAILURE, task["id"]) from None


def current_id(task):
    wt, env, _, _, identity = snapshot(task)
    saved = receipt(task)
    if saved and saved["state"] == "completed":
        require(_branch_oid(task, wt, env) == saved["commit"], CONFLICT, task["id"])
    return identity


def _tree(wt, env, entries):
    lines = b"".join(f"{mode} {oid}\t".encode("ascii") + os.fsencode(name) + b"\0"
                     for name, (mode, oid) in entries.items())
    return worktree.write_product_tree(wt, env, lines)


def artifact_tree(task):
    wt, env, _, entries, identity = _snapshot(task, write=True)
    return _tree(wt, env, entries), identity


def prepare_commit(task, saved):
    """Construct a deterministic candidate without updating any ref."""
    from ato.product import guardrail_violations

    try:
        wt, env, baseline, entries, identity = snapshot(task)
        observed = _branch_oid(task, wt, env)
        base = task["base_commit"]
        require(identity == saved["product_id"], "PRODUCT_CHANGED", task["id"])
        # With no durable intent yet, only the frozen base is admissible.
        require(observed == base, CONFLICT, task["id"])
        require(not guardrail_violations(task["spec"], delta(baseline, entries)), "GUARDRAIL_VIOLATION", task["id"])
        _, _, _, _, written_id = _snapshot(task, write=True, expected_entries=entries)
        require(written_id == identity, "PRODUCT_CHANGED", task["id"])
        tree = _tree(wt, env, entries)
        candidate = base
        if entries != baseline:
            commit_env = {**env, **worktree.RETENTION_IDENTITY,
                          "GIT_AUTHOR_DATE": "2000-01-01T00:00:00+00:00",
                          "GIT_COMMITTER_DATE": "2000-01-01T00:00:00+00:00"}
            candidate = worktree.create_product_commit(
                wt, commit_env, tree, base,
                f"Complete ATO task {task['id']}\n\nVerified run: {saved['verified_run_id']}\nProduct: {identity}",
            )
        return {"candidate_commit": candidate, "tree": tree, "changed": candidate != base}
    except TaskError:
        raise
    except _IO_ERRORS:
        raise TaskError(FAILURE, task["id"]) from None


def publish(task, saved, *, before_ref):
    """Publish by CAS, or recognize the precise candidate from the durable intent."""
    try:
        from ato.product import guardrail_violations

        wt = worktree.verify_worktree(task)
        env = worktree.checkout_env(wt)
        observed = _branch_oid(task, wt, env)
        base, candidate = task["base_commit"], saved["candidate_commit"]
        require(observed in {base, candidate}, CONFLICT, task["id"])
        require(worktree.git_text(wt, "rev-parse", "--verify", candidate + "^{tree}", env=env) == saved["tree"],
                "INVALID_EVIDENCE", task["id"])
        before_ref()
        _, _, baseline, entries, identity = snapshot(task)
        require(identity == saved["product_id"], "PRODUCT_CHANGED", task["id"])
        require(not guardrail_violations(task["spec"], delta(baseline, entries)), "GUARDRAIL_VIOLATION", task["id"])
        before_ref()
        if observed != candidate:
            _, code = worktree.git_run(wt, "update-ref", "--no-deref", "refs/heads/" + task["branch"],
                                      candidate, base, allowed=(0, 1, 128), env=env)
            if code:
                require(_branch_oid(task, wt, env) == base, CONFLICT, task["id"])
                raise TaskError(FAILURE, task["id"])
        before_ref()
        require(_branch_oid(task, wt, env) == candidate, CONFLICT, task["id"])
        require(snapshot(task)[-1] == identity, "PRODUCT_CHANGED", task["id"])
        before_ref()
        return candidate
    except TaskError:
        raise
    except _IO_ERRORS:
        raise TaskError(FAILURE, task["id"]) from None


def delta(baseline, entries):
    return [{"path": name, "status": "M" if name in baseline and name in entries else
             ("D" if name in baseline else "A")}
            for name in sorted(baseline.keys() | entries.keys()) if baseline.get(name) != entries.get(name)]
