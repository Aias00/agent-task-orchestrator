"""Complete binary Git patch + manifest, bounded and addressed by content hash.

A private temporary index prevents changes to the user's index or branch. No
arbitrary path/download IDs are accepted. Export never commits, merges or pushes.
"""
from __future__ import annotations

import base64
from collections import OrderedDict
import hashlib
import io
import os
from pathlib import Path
import re
import stat
import subprocess
import tempfile
import threading

from ato import config, executor, host_git, product, worktree
from ato.spec import TaskError, canonical_json, read_regular_file, require, sha256_bytes, strict_json

MAX_ARTIFACT = 4 * 1024 * 1024
CHUNK_BYTES = 192 * 1024


class Artifacts:
    def __init__(self, directory):
        self.directory = config.ensure_private_dir(Path(directory))
        self._verified = OrderedDict()
        self._verified_lock = threading.Lock()

    def _dir(self, task_id):
        from ato.spec import require_id
        require_id(task_id, "task")
        return config.ensure_private_dir(self.directory / task_id)

    def export(self, store, task, logical):
        with store._worktree_lease(task["id"]):
            snapshot = executor.task_status_view(store, task["id"])
            require(snapshot["execution"]["state"] == "idle" and snapshot["execution"]["verified"], "BUSY")
            root = worktree.verify_worktree(task)
            env = worktree.checkout_env(root)
            excluded = [".codex/tasks", *sorted(worktree.shared_links_for(task))]
            paths = [".", *[":(exclude,literal)" + p for p in excluded]]
            flags = ("--binary", "--full-index", "--no-ext-diff", "--no-textconv", "--no-renames", "--no-color")
            if host_git.enabled(task["spec"]):
                # Diff the exact selected bytes, even with CRLF conversion or an unchanged real index.
                before = product.product_id(task)
                target_tree, identity = host_git.artifact_tree(task)
                require(identity == before, "PRODUCT_CHANGED")
                patch = self._patch(root, env, *flags, task["base_commit"], target_tree, "--", *paths)
                require(product.product_id(task) == before, "PRODUCT_CHANGED")
                product_id = before
                before = before.removeprefix("product-")
            else:
                before = worktree.tree_fingerprint(root, ignored=worktree.shared_links_for(task))
                with tempfile.TemporaryDirectory(prefix="export-", dir=self.directory) as tmp:
                    env["GIT_INDEX_FILE"] = str(Path(tmp) / "index")
                    worktree.git_run(root, "read-tree", task["base_commit"], env=env)
                    worktree.git_run(root, "add", "-A", "--", *paths, env=env)
                    target_tree = worktree.git_text(root, "write-tree", env=env)
                    patch = self._patch(root, env, "--cached", *flags, task["base_commit"], "--", *paths)
                require(worktree.tree_fingerprint(root, ignored=worktree.shared_links_for(task)) == before, "PRODUCT_CHANGED")
                product_id = "product-" + before
            recorded_product = (task.get("product") or {}).get("product_id")
            manifest = {"format": "ato-git-patch-v1", "task_id": logical["task_id"], "node_id": logical["node_id"],
                        "repo": logical["repo"], "local_task_id": task["id"], "base_commit": task["base_commit"],
                        "source_commit": worktree.git_text(root, "rev-parse", "HEAD"),
                        "target_tree": target_tree, "spec_sha256": logical["spec_sha256"],
                        "product_id": product_id, "recorded_product_id": recorded_product,
                        "recorded_product_matches": recorded_product == product_id,
                        "fingerprint": before, "run_id": snapshot["execution"]["run_id"],
                        "patch_sha256": sha256_bytes(patch), "patch_bytes": len(patch),
                        "excluded": excluded, "acceptance": snapshot["acceptance"] if recorded_product == product_id
                        else {"disposition": "not_recorded", "criteria": []}}
            artifact_id = sha256_bytes(canonical_json(manifest))
            directory = self._dir(logical["task_id"])
            # Immutable, atomic files. A crash before manifest publication leaves no readable export.
            for suffix, data in (("patch", patch), ("json", canonical_json(manifest))):
                temp = None
                try:
                    with tempfile.NamedTemporaryFile(dir=directory, delete=False) as fh:
                        temp = Path(fh.name)
                        fh.write(data)
                        fh.flush()
                        os.fsync(fh.fileno())
                    os.replace(temp, directory / (artifact_id + "." + suffix))
                finally:
                    if temp is not None:
                        temp.unlink(missing_ok=True)
            directory_fd = os.open(directory, os.O_RDONLY | os.O_DIRECTORY)
            try:
                os.fsync(directory_fd)
            finally:
                os.close(directory_fd)
            return {"artifact_id": artifact_id, "manifest_sha256": artifact_id, "manifest": manifest,
                    "chunk_bytes": CHUNK_BYTES}

    @staticmethod
    def _patch(root, env, *args):
        argv = worktree.git_argv(root, "diff", *args)
        process = subprocess.Popen(argv, env=env, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
        timer = threading.Timer(30, process.kill)
        timer.daemon = True
        timer.start()
        try:
            patch = process.stdout.read(MAX_ARTIFACT + 1)
            require(len(patch) <= MAX_ARTIFACT, "ARTIFACT_TOO_LARGE")
            require(process.wait(timeout=5) == 0, "BINDING_CHANGED")
            return patch
        finally:
            timer.cancel()
            if process.poll() is None:
                process.kill()
                process.wait()
            process.stdout.close()

    def read(self, task_id, artifact_id, offset=0):
        require(isinstance(artifact_id, str) and re.fullmatch(r"[0-9a-f]{64}", artifact_id), "USAGE")
        require(type(offset) is int and 0 <= offset <= MAX_ARTIFACT, "USAGE")
        directory = self._dir(task_id)
        manifest_bytes = read_regular_file(directory / (artifact_id + ".json"), limit=65536)[1]
        require(sha256_bytes(manifest_bytes) == artifact_id, "INVALID_EVIDENCE")
        manifest = strict_json(manifest_bytes)
        size = manifest["patch_bytes"]
        require(manifest["task_id"] == task_id and type(size) is int and 0 <= size <= MAX_ARTIFACT,
                "INVALID_EVIDENCE")
        require(offset <= size, "USAGE")
        try:
            fd = os.open(directory / (artifact_id + ".patch"), os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
            with os.fdopen(fd, "rb") as patch:
                before = os.fstat(fd)
                require(stat.S_ISREG(before.st_mode) and before.st_size == size, "INVALID_EVIDENCE")
                witness = (before.st_dev, before.st_ino, before.st_size, before.st_mtime_ns, before.st_ctime_ns)
                end = min(offset + CHUNK_BYTES, size)
                with self._verified_lock:
                    cached_witness, hashes = self._verified.get(artifact_id, (None, ()))
                if cached_witness != witness:
                    data = patch.read(size + 1)
                    require(len(data) == size, "INVALID_EVIDENCE")
                    checksum = hashlib.file_digest(io.BytesIO(data), "sha256").hexdigest()
                    require(checksum == manifest["patch_sha256"], "INVALID_EVIDENCE")
                    hashes = tuple(sha256_bytes(data[start:start + CHUNK_BYTES])
                                   for start in range(0, size, CHUNK_BYTES))
                    chunk = data[offset:end]
                else:
                    # A same-size rewrite can leave both timestamps unchanged. Verify
                    # the complete blocks covering the returned bytes, even at unaligned offsets.
                    first = offset // CHUNK_BYTES
                    patch.seek(first * CHUNK_BYTES)
                    blocks = []
                    for index in range(first, (end + CHUNK_BYTES - 1) // CHUNK_BYTES):
                        block = patch.read(CHUNK_BYTES)
                        require(sha256_bytes(block) == hashes[index], "INVALID_EVIDENCE")
                        blocks.append(block)
                    skip = offset % CHUNK_BYTES
                    chunk = b"".join(blocks)[skip:skip + end - offset]
                after = os.fstat(fd)
                require(len(chunk) == end - offset
                        and (after.st_size, after.st_mtime_ns, after.st_ctime_ns) == witness[2:], "INVALID_EVIDENCE")
                with self._verified_lock:
                    self._verified[artifact_id] = (witness, hashes)
                    self._verified.move_to_end(artifact_id)
                    if len(self._verified) > 128:
                        self._verified.popitem(last=False)
        except OSError:
            raise TaskError("NOT_FOUND") from None
        return {"artifact_id": artifact_id, "offset": offset, "data_base64": base64.b64encode(chunk).decode(),
                "chunk_sha256": sha256_bytes(chunk), "next_offset": end if end < size else None,
                "manifest": manifest, "manifest_sha256": artifact_id}
