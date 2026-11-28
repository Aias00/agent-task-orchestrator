"""Durable bounded local scheduling, controls and product-bound human acceptance."""
from __future__ import annotations

from copy import deepcopy
import time

from ato import config, worktree
from ato.spec import TaskError, normalize_repository, require, sha256_bytes
from ato.workflows.backend import LocalBackend
from ato.workflows.products import ancestor
from ato.workflows.spec import FINAL, digest, normalize
from ato.workflows.store import WorkflowStore

CAPACITY = {"reserved", "preparing", "launching", "running", "unknown", "resuming", "invalidating"}


class Engine:
    def __init__(self, tasks, *, backend=None, child_env=None, store=None):
        self.tasks = tasks
        self.store = store or WorkflowStore(tasks.db_file)
        self.backend = backend or LocalBackend(tasks, self.store, child_env=child_env)

    def submit(self, repo, raw, *, key, owner="local", alias=None, origin=None):
        require(isinstance(key, str) and 1 <= len(key) <= 128, "USAGE")
        bound = normalize_repository(repo)
        request_digest = digest({"repo": bound.root, "repo_key": bound.key, "spec": raw})
        previous = self.store.find(owner, key, request_digest)
        if previous:
            return self.view(previous)
        doc = normalize(repo, raw, alias=alias)
        row = self.store.create(doc, owner=owner, key=key, request_digest=request_digest,
                                origin=origin or config.detect_submission_origin())
        return self.view(row)

    def view(self, workflow):
        state = deepcopy(workflow["state"])
        if workflow["stop_requested"]:
            state["status"] = "stopping" if any(n["state"] in CAPACITY | {"resetting"} for n in state["nodes"].values()) else "stopped"
        return {"workflow_id": workflow["id"], "repo": workflow["spec"]["repo_root"],
                "schema_version": 1, "spec_sha256": workflow["spec_digest"],
                "base_commit": workflow["spec"]["base_commit"], "max_parallel": workflow["spec"]["max_parallel"],
                "stop_requested": workflow["stop_requested"], "updated_at": workflow["updated_at"], **state}

    def status(self, identity):
        workflow = self.store.get(identity)
        view = self.view(workflow)
        view["persisted_status"] = view["status"]
        for name, node in view["nodes"].items():
            if not (node.get("manifest") or {}).get("base_commit"):
                continue
            try:
                observed = self.backend.query(workflow, name)
            except TaskError as exc:
                observed = {"state": "unknown", "error": exc.code}
            node["execution"] = observed
            if node["state"] in {"passed", "awaiting_acceptance"} and (
                    observed["state"] != "verified" or observed.get("product_id") != (node["artifact"] or {}).get("product_id")
                    or observed.get("run_id") != (node["artifact"] or {}).get("run_id")):
                node["artifact_current"] = False
                view.update(status="blocked", reason="PRODUCT_CHANGED", product=None)
            elif observed["state"] == "unknown" and view["status"] in {"running", "completed"}:
                view.update(status="reconciling", reason="EXECUTION_UNKNOWN")
        return view

    def _definition(self, workflow, name):
        if name == FINAL:
            return workflow["spec"]["parent"]
        return next(n["spec"] for n in workflow["spec"]["nodes"] if n["id"] == name)

    def _dependencies(self, workflow, name):
        if name == FINAL:
            return workflow["spec"]["order"]
        return next(n["depends_on"] for n in workflow["spec"]["nodes"] if n["id"] == name)

    def _manifest(self, workflow, name):
        nodes = workflow["state"]["nodes"]
        return {"workflow_sha256": workflow["spec_digest"], "initial_base": workflow["spec"]["base_commit"],
                "dependencies": [{"node": dep, **nodes[dep]["artifact"]}
                                 for dep in self._dependencies(workflow, name)]}

    def _reconcile(self, workflow, name):
        node = workflow["state"]["nodes"][name]
        if node["state"] in {"pending", "integration_conflict", "invalidated", "invalidating", "resuming", "retry_pending", "resetting"}:
            return
        if node["state"] in {"reserved", "preparing"} and not (node["manifest"] or {}).get("base_commit"):
            return
        report = self.backend.query(workflow, name)
        if report["state"] in {"absent", "prepared"}:
            if node["state"] in {"reserved", "preparing"}:
                return
            if node["state"] == "unknown" and node["artifact"] is None:
                node.update(state="preparing", error=None)  # Known non-execution after an uncertain submit.
            else:
                node.update(state="blocked", error="DISPATCH_INCOMPLETE")
            return
        node["run_id"] = report.get("run_id", node["run_id"])
        if report["state"] == "verified":
            if node["artifact"] is None:
                node["artifact"] = self.backend.artifact(node["task_id"])
                if name == FINAL:
                    expected_tree = self.input_tree(workflow, name)
                    if node["artifact"]["tree"] != expected_tree:
                        self._invalidate(workflow, name)
                        return
            elif (node["artifact"]["product_id"] != report["product_id"]
                  or node["artifact"]["run_id"] != report["run_id"]):
                self._invalidate(workflow, name)
                return
            manuals = [c["id"] for c in self._definition(workflow, name)["worker_contract"]["acceptance"] if c["kind"] == "manual"]
            receipt = node.get("acceptance") or {}
            accepted = receipt.get("product_id") == node["artifact"]["product_id"] and receipt.get("run_id") == node["run_id"]
            node.update(state="passed" if not manuals or accepted else "awaiting_acceptance", error=None,
                        manual_criteria=manuals)
        elif node["artifact"] is not None:
            # Old products/checks are historical evidence only, never current dependency inputs.
            self._invalidate(workflow, name)
        else:
            node.update(state=report["state"], error=report.get("error"))

    def _invalidate(self, workflow, name):
        names = self._descendants(workflow, name)
        for child in names:
            node = workflow["state"]["nodes"][child]
            needs_cleanup = node["state"] not in {"pending", "invalidated", "integration_conflict"}
            node.update(state="invalidating" if needs_cleanup else "invalidated",
                        error="PRODUCT_CHANGED", acceptance=None)
        workflow["state"].update(status="blocked", reason="PRODUCT_CHANGED", product=None, notification=None)
        self.store.save(workflow)  # Descendant approvals are revoked BEFORE any fallible cleanup.
        self._finish_invalidations(workflow)

    def _finish_invalidations(self, workflow):
        for node in workflow["state"]["nodes"].values():
            if node["state"] != "invalidating":
                continue
            try:
                self.backend.stop(node["task_id"])
                node.update(state="invalidated", error="PRODUCT_CHANGED")
            except TaskError as exc:
                node["error"] = exc.code  # Unknown cleanup continues to occupy capacity.
        self.store.save(workflow)

    def _descendants(self, workflow, name):
        names = {name}
        for child in [*workflow["spec"]["order"], FINAL]:
            if names.intersection(self._dependencies(workflow, child)):
                names.add(child)
        return names

    def _reset_subtree(self, workflow, name):
        names = self._descendants(workflow, name)
        require(all(workflow["state"]["nodes"][child]["generation"] < 16 for child in names), "NOT_RESUMABLE",
                detail="Workflow generation limit reached; submit a new explicit workflow.")
        for child in names:
            node = workflow["state"]["nodes"][child]
            previous = {key: deepcopy(node.get(key)) for key in
                        ("generation", "run_id", "manifest", "artifact", "acceptance", "state", "error")}
            node["history"].append(previous)
            node.update(generation=node["generation"] + 1, state="resetting", run_id=None, manifest=None,
                        artifact=None, acceptance=None, error=None, replace=True)
        workflow["state"].update(status="queued", reason="REBUILDING_DEPENDENTS", product=None, notification=None)
        self.store.save(workflow)  # Invalidation and cleanup intent precede all process/Git effects.

    def _finish_resets(self, workflow):
        unresolved = False
        for node in workflow["state"]["nodes"].values():
            if node["state"] != "resetting":
                continue
            try:
                self.backend.stop(node["task_id"])
                node.update(state="pending", error=None)
            except TaskError as exc:
                node["error"] = exc.code
                unresolved = True
        self.store.save(workflow)
        return not unresolved

    def tick(self, identity):
        with self.store.lease(identity):
            workflow = self.store.get(identity)
            state, nodes = workflow["state"], workflow["state"]["nodes"]
            self._finish_invalidations(workflow)
            if not self._finish_resets(workflow):
                state.update(status="reconciling", reason="CLEANUP_BLOCKED")
                self.store.save(workflow)
                return self.status(identity)
            # Recovery never allocates a fresh task ID to escape an unresolved side effect.
            for name in [*workflow["spec"]["order"], FINAL]:
                try:
                    self._reconcile(workflow, name)
                except TaskError as exc:
                    nodes[name].update(state="unknown", error=exc.code)
            self.store.save(workflow)
            if self.store.get(identity)["stop_requested"]:
                self._propagate_stop(workflow)
                return self.status(identity)
            for name in [*workflow["spec"]["order"], FINAL]:
                node = nodes[name]
                if self.store.get(identity)["stop_requested"]:
                    break
                if node["state"] == "retry_pending":
                    if sum(n["state"] in CAPACITY for n in nodes.values()) >= workflow["spec"]["max_parallel"]:
                        continue
                    node["state"] = "resuming"
                    try:
                        self.store.save(workflow)
                    except TaskError as exc:
                        if exc.code not in {"NODE_CAPACITY", "NODE_UNAVAILABLE"}:
                            raise
                        node.update(state="retry_pending", error=exc.code)
                        continue
                if node["state"] == "launching":
                    node["run_id"] = self.backend.submit(workflow, name)
                    self.store.save(workflow)
                    continue
                if node["state"] == "resuming":
                    try:
                        node["run_id"] = self.backend.resume(workflow, name)
                        node["state"] = "launching"
                    except TaskError as exc:
                        node.update(state="unknown", error=exc.code)
                    except (OSError, ValueError):
                        node.update(state="unknown", error="DISPATCH_UNKNOWN")
                    self.store.save(workflow)
                    continue
                if node["state"] == "pending":
                    deps = self._dependencies(workflow, name)
                    if not all(nodes[d]["state"] == "passed" for d in deps):
                        node["blocked_by"] = [d for d in deps if nodes[d]["state"] != "passed"]
                        continue
                    if sum(n["state"] in CAPACITY for n in nodes.values()) >= workflow["spec"]["max_parallel"]:
                        continue
                    manifest = self._manifest(workflow, name)
                    previous = node.get("manifest")
                    if previous and previous["dependencies"] == manifest["dependencies"]:
                        manifest = previous
                    node.update(state="reserved", manifest=manifest, blocked_by=[])
                    try:
                        self.store.save(workflow)  # Capacity and stable identity precede effects.
                    except TaskError as exc:
                        if exc.code not in {"NODE_CAPACITY", "NODE_UNAVAILABLE"}:
                            raise
                        node.update(state="pending", error=exc.code)
                        continue
                if node["state"] not in {"reserved", "preparing"}:
                    continue
                dispatch_attempted = False
                try:
                    node["state"] = "preparing"
                    self.store.save(workflow)
                    self.integrate(workflow, name, node["manifest"])
                    self.store.save(workflow)
                    if self.store.get(identity)["stop_requested"]:
                        continue
                    dispatch_attempted = True
                    node["run_id"] = self.backend.submit(workflow, name)
                    node["state"] = "launching"
                except TaskError as exc:
                    failed_state = ("unknown" if dispatch_attempted or exc.code in {"NODE_UNAVAILABLE", "CLUSTER_UNAVAILABLE", "REQUEST_UNRESOLVED", "LEASE_LOST", "BUSY"} else
                                    "integration_conflict" if exc.code == "DECISION_CONFLICT" else "blocked")
                    node.update(state=failed_state, error=exc.code)
                except (OSError, ValueError):
                    node.update(state="unknown", error="DISPATCH_UNKNOWN")
                self.store.save(workflow)
            self._settle(workflow)
            self.store.save(workflow)
        return self.status(identity)

    def integrate(self, workflow, name, manifest):
        from ato.workflows.products import integrate
        return integrate(workflow, name, manifest)

    def input_tree(self, workflow, name):
        return worktree.git_text(workflow["spec"]["repo_root"], "rev-parse",
                                 workflow["state"]["nodes"][name]["manifest"]["base_commit"] + "^{tree}")

    def _settle(self, workflow):
        state, nodes = workflow["state"], workflow["state"]["nodes"]
        if self.store.get(workflow["id"])["stop_requested"]:
            state.update(status="stopping", reason="STOPPED")
            return
        if all(n["state"] == "passed" for n in nodes.values()):
            state.update(status="completed", reason=None, product=nodes[FINAL]["artifact"])
            self.store.save(workflow)
            if self.tasks is not None and not state["notification"]:
                # Delivery lives in the existing outbox. Child notices have no origin session.
                origin_kind, target = state["origin"]
                final = self.tasks.get_task(nodes[FINAL]["task_id"])
                notice = self.tasks.enqueue_notification(
                    dedupe_key="workflow-completed:" + workflow["id"] + ":" + nodes[FINAL]["artifact"]["commit"],
                    task_id=final["id"], kind="workflow_completion",
                    target_session=target,
                    body=f"ATO workflow {workflow['id']} 已通过最终验收。产物 {nodes[FINAL]['artifact']['commit']}",
                    initial_state="pending" if origin_kind == "codex" and target else "unsupported")
                state["notification"] = notice["id"]
        elif any(n["state"] in CAPACITY for n in nodes.values()):
            state.update(status="running", reason="BRANCHES_BLOCKED" if any(n["state"] in {"blocked", "invalidated", "integration_conflict"} for n in nodes.values()) else None)
        elif any(n["state"] in {"awaiting_acceptance", "waiting_input"} for n in nodes.values()):
            state.update(status="waiting_input", reason="HUMAN_REQUIRED")
        else:
            state.update(status="blocked", reason=next((n["error"] for n in nodes.values() if n["error"]), "DEPENDENCIES_BLOCKED"))

    def _propagate_stop(self, workflow):
        for name, node in workflow["state"]["nodes"].items():
            if node["state"] in {"pending", "passed", "awaiting_acceptance", "invalidated", "integration_conflict"}:
                continue
            if node["state"] == "invalidating":
                self._finish_invalidations(workflow)
                continue
            if node["state"] == "resetting":
                try:
                    self.backend.stop(node["task_id"])
                    node.update(state="pending", error=None)
                except TaskError as exc:
                    node["error"] = exc.code
                continue
            try:
                self.backend.stop(node["task_id"])
                report = self.backend.query(workflow, name)
                if report["state"] in {"prepared", "absent"}:
                    node["state"] = "pending"
                elif report["state"] == "verified":
                    node["state"] = "launching"
                    self._reconcile(workflow, name)
                else:
                    node["state"] = "stopped" if report["state"] in {"stopped", "blocked"} else report["state"]
            except TaskError as exc:
                node.update(state="unknown", error=exc.code)
        workflow["state"]["status"] = "stopping" if any(n["state"] in CAPACITY | {"resetting"} for n in workflow["state"]["nodes"].values()) else "stopped"
        self.store.save(workflow)

    def stop(self, identity):
        self.store.get(identity)
        self.store.stop(identity)  # Persist before acquiring the scheduler lock or invoking process cleanup.
        try:
            with self.store.lease(identity):
                self._propagate_stop(self.store.get(identity))
        except TaskError as exc:
            if exc.code != "BUSY":
                raise
            # The scheduler/runner also checks this intent at launch. Stop already-known tasks immediately.
            for node in self.store.get(identity)["state"]["nodes"].values():
                if node["state"] in CAPACITY:
                    try:
                        self.backend.stop(node["task_id"])
                    except TaskError:
                        pass  # Durable intent is retried, and status remains stopping/unknown.
        return self.status(identity)

    def resume(self, identity, *, node_id=None):
        with self.store.lease(identity):
            workflow = self.store.get(identity)
            nodes = workflow["state"]["nodes"]
            require(node_id is None or node_id in nodes, "NOT_FOUND")
            if node_id is not None and nodes[node_id]["state"] in {"passed", "awaiting_acceptance", "invalidated"}:
                self._reset_subtree(workflow, node_id)
                self.store.stop(identity, False, expected_epoch=workflow["control_epoch"])
                return self.status(identity)
            require(not any(n["state"] in {"invalidated", "invalidating"} for n in nodes.values()), "PRODUCT_CHANGED")
            selected = [node_id] if node_id is not None else list(nodes)
            for name in selected:
                self._reconcile(workflow, name)
                node = nodes[name]
                if node_id is not None:
                    require(node["state"] not in {"passed", "awaiting_acceptance", "invalidated"}, "NOT_RESUMABLE")
                require(node["state"] != "unknown", "REQUEST_UNRESOLVED")
                if node["state"] in {"stopped", "blocked", "waiting_input"}:
                    report = self.backend.query(workflow, name)
                    if report["state"] in {"absent", "prepared"}:
                        node.update(state="pending", error=None)
                    else:
                        # Reserve resume capacity at tick time, not by resetting all nodes to running.
                        node.update(state="retry_pending", resume_from=report.get("run_id"), error=None)
            self.store.stop(identity, False, expected_epoch=workflow["control_epoch"])
            workflow["state"].update(status="queued", reason=None)
            self.store.save(workflow)
        return self.status(identity)

    def accept(self, identity, *, node_id, product_id, evidence, actor):
        require(isinstance(evidence, str) and bool(evidence.strip()) and "\x00" not in evidence
                and len(evidence.encode()) <= 8192, "INVALID_EVIDENCE")
        with self.store.lease(identity):
            workflow = self.store.get(identity)
            require(not workflow["stop_requested"], "STOPPED")
            require(node_id in workflow["state"]["nodes"], "NOT_FOUND")
            self._reconcile(workflow, node_id)
            node = workflow["state"]["nodes"][node_id]
            require(node["state"] in {"awaiting_acceptance", "passed"} and node["artifact"]
                    and node["artifact"]["product_id"] == product_id, "PRODUCT_CHANGED")
            receipt = {"actor": actor, "product_id": product_id, "run_id": node["run_id"],
                       "evidence_sha256": sha256_bytes(evidence.encode()), "recorded_at": time.time()}
            prior = node.get("acceptance")
            require(prior is None or prior["evidence_sha256"] == receipt["evidence_sha256"], "DECISION_CONFLICT")
            node["acceptance"] = prior or receipt
            node["state"] = "passed"
            self.store.save(workflow)
        return self.status(identity)

    def resolve(self, identity, *, node_id, commit):
        with self.store.lease(identity):
            workflow = self.store.get(identity)
            node = workflow["state"]["nodes"].get(node_id)
            require(node is not None, "NOT_FOUND")
            require(node["state"] == "integration_conflict", "NOT_RESUMABLE")
            manifest = node["manifest"]
            wt = manifest["integration"]["worktree_path"]
            require(worktree.is_clean(wt) and worktree.git_text(wt, "rev-parse", "HEAD") == commit, "INVALID_EVIDENCE")
            require(worktree.git_run(wt, "rev-parse", "--verify", "--quiet", "MERGE_HEAD", allowed=(0, 1))[1] == 1,
                    "INVALID_EVIDENCE")
            require(ancestor(wt, workflow["spec"]["base_commit"], commit)
                    and ancestor(wt, manifest["conflict"]["previous_head"], commit)
                    and ancestor(wt, manifest["conflict"]["commit"], commit), "INVALID_EVIDENCE")
            manifest["resolution"] = {"commit": commit, "recorded_at": time.time()}
            node.update(state="pending", error=None)  # tick reuses the preserved integration worktree
            self.store.save(workflow)
        return self.status(identity)
