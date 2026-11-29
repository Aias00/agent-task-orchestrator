"""Exact products and deterministic, ancestry-preserving Git integration."""
from __future__ import annotations

from pathlib import Path
import subprocess

from ato import config, worktree
from ato.spec import TaskError, require
from ato.workflows.store import stable_task_id


def binding(repo: dict, task_id: str, base: str) -> dict:
    return {"id": task_id, "repo_root": repo["repo_root"], "repo_key": repo["repo_key"],
            "base_commit": base, "branch": "ato/" + task_id,
            "worktree_path": str(config.worktrees_dir() / task_id), "worktree_state": "present"}


def ensure_worktree(task: dict):
    path = Path(task["worktree_path"])
    if not path.exists():
        # A branch-only crash is recoverable without deleting any retained product.
        ref = "refs/heads/" + task["branch"]
        out, code = worktree.git_run(task["repo_root"], "rev-parse", "--verify", "--quiet", ref, allowed=(0, 1))
        if code == 0:
            require(out.decode().strip() == task["base_commit"], "BINDING_CHANGED")
            worktree.git_run(task["repo_root"], "worktree", "add", str(path), task["branch"],
                             env=worktree.checkout_env(task["repo_root"]))
        else:
            worktree.create_worktree(task["repo_root"], task["id"], task["base_commit"])
    worktree.verify_worktree(task)
    require(worktree.git_text(path, "symbolic-ref", "HEAD") == "refs/heads/" + task["branch"], "BINDING_CHANGED")


def ancestor(repo, before, after):
    return worktree.git_run(repo, "merge-base", "--is-ancestor", before, after, allowed=(0, 1))[1] == 0


def integrate(workflow, name, manifest):
    """Resume after any merge boundary. Conflicts are preserved for explicit resolution."""
    try:
        return _integrate(workflow, name, manifest)
    except subprocess.TimeoutExpired:
        raise TaskError("LAUNCH_FAILED") from None


def _integrate(workflow, name, manifest):
    doc = workflow["spec"]
    if not manifest["dependencies"]:
        require(not manifest.get("resolution"), "INVALID_EVIDENCE")
        manifest.update(base_commit=doc["base_commit"], integration=None)
        return doc["base_commit"]
    generation = workflow["state"]["nodes"][name]["generation"]
    task = binding(doc, stable_task_id(workflow["id"], f"input/{name}/{generation}"), doc["base_commit"])
    ensure_worktree(task)
    wt = task["worktree_path"]
    manifest["integration"] = task
    env = dict(worktree.checkout_env(wt), **worktree.RETENTION_IDENTITY,
               GIT_AUTHOR_DATE="2000-01-01T00:00:00+00:00", GIT_COMMITTER_DATE="2000-01-01T00:00:00+00:00")
    if worktree.git_run(wt, "rev-parse", "--verify", "--quiet", "MERGE_HEAD", allowed=(0, 1))[1] == 0:
        # Recover the conflict evidence even if the driver died before its journal write.
        commit = worktree.git_text(wt, "rev-parse", "MERGE_HEAD")
        source = next((s["node"] for s in manifest["dependencies"] if s["commit"] == commit), None)
        require(source is not None, "INVALID_EVIDENCE")
        manifest["conflict"] = {"source": source, "commit": commit,
            "previous_head": worktree.git_text(wt, "rev-parse", "HEAD"),
            "paths": worktree.git_text(wt, "diff", "--name-only", "--diff-filter=U").splitlines()[:200]}
        raise TaskError("DECISION_CONFLICT")
    require(worktree.is_clean(wt), "PRODUCT_CHANGED")
    if resolution := manifest.get("resolution"):
        head = worktree.git_text(wt, "rev-parse", "HEAD")
        commit = resolution["commit"]
        require(head == commit or (head == manifest.get("base_commit") and ancestor(wt, commit, head)),
                "INVALID_EVIDENCE")
    sources = manifest["dependencies"]
    # Integrate maximal heads first. A downstream merge may already contain the explicit
    # resolution of conflicting ancestors; replaying those ancestors first would recreate it.
    heads = [source for index, source in enumerate(sources) if not any(
        (other["commit"] != source["commit"] or other_index < index)
        and ancestor(wt, source["commit"], other["commit"])
        for other_index, other in enumerate(sources) if other_index != index)]
    for source in heads:
        commit = source["commit"]
        head = worktree.git_text(wt, "rev-parse", "HEAD")
        require(ancestor(wt, doc["base_commit"], commit), "INVALID_EVIDENCE")
        if ancestor(wt, commit, head):
            continue
        # Merge commits preserve ancestry at diamonds. Never replay/cherry-pick shared changes.
        try:
            _, code = worktree.git_run(wt, "-c", "commit.gpgsign=false", "-c", "rerere.enabled=false",
                                       "-c", "merge.autoStash=false", "merge", "--no-ff", "--no-edit",
                                       "--no-verify", "-s", "ort", commit, env=env, allowed=(0, 1))
        except (OSError, ValueError) as exc:
            raise TaskError("LAUNCH_FAILED") from exc
        if code:
            require(code == 1, "LAUNCH_FAILED")
            paths = worktree.git_text(wt, "diff", "--name-only", "--diff-filter=U").splitlines()[:200]
            require(paths or worktree.git_run(wt, "rev-parse", "--verify", "--quiet", "MERGE_HEAD",
                                              allowed=(0, 1))[1] == 0, "LAUNCH_FAILED")
            manifest["conflict"] = {"source": source["node"], "commit": commit, "previous_head": head,
                                    "paths": paths}
            raise TaskError("DECISION_CONFLICT")
    manifest.pop("conflict", None)
    manifest["base_commit"] = worktree.git_text(wt, "rev-parse", "HEAD")
    return manifest["base_commit"]


def snapshot(task, product_id, *, retain=True):
    wt = worktree.verify_worktree(task)
    before = "product-" + worktree.tree_fingerprint(wt, ignored=worktree.shared_links_for(task))
    require(before == product_id, "PRODUCT_CHANGED")
    # Unlike cleanup retention, this does not move HEAD and invalidate existing check/review receipts.
    commit = worktree.commit_worktree_product(task, update_branch=False)
    require(before == "product-" + worktree.tree_fingerprint(wt, ignored=worktree.shared_links_for(task)), "PRODUCT_CHANGED")
    require(ancestor(wt, task["base_commit"], commit), "INVALID_EVIDENCE")
    artifact = {"commit": commit, "tree": worktree.git_text(wt, "rev-parse", commit + "^{tree}"),
                "product_id": product_id, "task_id": task["id"], "run_id": task["active_run_id"]}
    material = (task["product"] or {}).get("task_input")
    if material and material["revision"]:
        artifact.update(input_revision=material["revision"], input_material_sha256=material["sha256"])
    if retain:
        retain_artifact(wt, artifact)
    return artifact


def retain_artifact(repo, artifact):
    ref = f"refs/ato/workflow-products/{artifact['task_id']}/{artifact['product_id']}"
    try:
        worktree.git_run(repo, "update-ref", ref, artifact["commit"])
    except subprocess.TimeoutExpired:
        raise TaskError("INVALID_EVIDENCE") from None
