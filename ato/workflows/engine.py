"""Durable bounded local scheduling, controls and product-bound human acceptance."""
from __future__ import annotations

from contextlib import contextmanager, nullcontext
from copy import deepcopy
import subprocess
import time

from ato import config, inbox, runtime_control, task_material, worktree
from ato.spec import (MAX_CHILD_GENERATION, NODE_OBSERVATION_ERRORS, TaskError, canonical_json,
                      normalize_repository, require, sha256_bytes)
from ato.workflows.backend import LocalBackend
from ato.workflows import collaboration, conflict_repair, products
from ato.workflows.spec import FINAL, digest, normalize, require_local_dsh_workers
from ato.workflows.store import WorkflowStore

CAPACITY = {"reserved", "preparing", "launching", "running", "unknown", "resuming", "invalidating"}
CONTROL_TIMEOUT = 2.5
MAX_LAUNCH_ATTEMPTS = 3


class Engine:
    def __init__(self, tasks, *, backend=None, child_env=None, store=None):
        self.tasks = tasks
        self.store = store or WorkflowStore(tasks.db_file)
        self.backend = backend or LocalBackend(tasks, self.store, child_env=child_env)
        self.child_env = child_env

    @staticmethod
    def submission_digest(bound, raw, spec_directory):
        return digest({"repo": bound.root, "repo_key": bound.key, "spec": raw,
                       "spec_directory": str(spec_directory) if spec_directory else None})

    def prepare_submission(self, repo, raw, *, key, owner, alias=None, spec_directory=None):
        require(isinstance(key, str) and 1 <= len(key) <= 128, "USAGE")
        bound = normalize_repository(repo)
        request_digest = self.submission_digest(bound, raw, spec_directory)
        previous = self.store.find(owner, key, request_digest)
        if previous:
            return previous, None, request_digest
        self.store.check_admission()
        if self.tasks is not None:
            with self.tasks.tx(write=False) as con:
                runtime_control.require_admission(con)
        doc = normalize(repo, raw, alias=alias, spec_directory=spec_directory)
        require_local_dsh_workers(doc, env=self.child_env)
        return None, doc, request_digest

    def submit(self, repo, raw, *, key, owner="local", alias=None, origin=None, spec_directory=None):
        previous, doc, request_digest = self.prepare_submission(
            repo, raw, key=key, owner=owner, alias=alias, spec_directory=spec_directory)
        row = previous or self.store.create(doc, owner=owner, key=key, request_digest=request_digest,
                                           origin=origin or config.detect_submission_origin())
        return self.view(row)

    def view(self, workflow):
        state = deepcopy(workflow["state"])
        if state["status"] == "notifying":
            state["status"] = "completed"
        if workflow["stop_requested"]:
            state["status"] = "stopping" if state["status"] == "stopping" or any(
                n["state"] in CAPACITY | {"resetting"} for n in state["nodes"].values()) else "stopped"
        return {"task_id": workflow["id"], "repo": workflow["spec"]["repo_root"],
                "schema_version": 1, "spec_sha256": workflow["spec_digest"],
                "base_commit": workflow["spec"]["base_commit"], "max_parallel": workflow["spec"]["max_parallel"],
                "stop_requested": workflow["stop_requested"], "updated_at": workflow["updated_at"], **state}

    def status(self, identity, *, name=None):
        workflow = self.store.get(identity)
        view = self.view(workflow)
        view["persisted_status"] = view["status"]
        for child, node in view["nodes"].items():
            if name is not None and child != name:
                continue
            if not (node.get("manifest") or {}).get("base_commit"):
                continue
            try:
                observed = self.backend.query(workflow, child)
            except TaskError as exc:
                observed = {"state": "unknown", "error": exc.code, "observed_at": time.time()}
            except (OSError, ValueError, subprocess.TimeoutExpired):
                observed = {"state": "unknown", "error": "INVALID_EVIDENCE"}
            node["execution"] = observed
            if self._uncovered(workflow, child, observed):
                node.update(state="blocked", error=task_material.PENDING, artifact_current=False)
                if not workflow["stop_requested"]:
                    view.update(status="blocked", reason=task_material.PENDING, product=None)
            if observed["state"] == "unknown":
                if view["status"] in {"running", "completed", "waiting_input"}:
                    view.update(status="reconciling", reason="EXECUTION_UNKNOWN", product=None)
            elif node["state"] in {"passed", "awaiting_acceptance"} and (
                    observed["state"] != "verified" or observed.get("product_id") != (node["artifact"] or {}).get("product_id")
                    or observed.get("run_id") != (node["artifact"] or {}).get("run_id")):
                node["artifact_current"] = False
                view.update(status="blocked", reason=node.get("error") or "PRODUCT_CHANGED", product=None)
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
        return {"parent_spec_sha256": workflow["spec_digest"], "initial_base": workflow["spec"]["base_commit"],
                "dependencies": [{"node": dep, **nodes[dep]["artifact"]}
                                 for dep in self._dependencies(workflow, name)]}

    @staticmethod
    def _uncovered(workflow, name, report):
        revision = report.get("input_revision") or 0
        return report["state"] == "verified" and len(collaboration.records(workflow, name)) > revision

    def _reconcile(self, workflow, name, *, report=None, staged_artifacts=None):
        result = self._reconcile_execution(workflow, name, report=report, staged_artifacts=staged_artifacts)
        # A control can reconcile and then immediately move to a retry. Preserve
        # the observed outcome in that control's eventual authority transaction.
        collaboration.capture(workflow, name=name)
        return result

    def _reconcile_execution(self, workflow, name, *, report=None, staged_artifacts=None):
        node = workflow["state"]["nodes"][name]
        if node["state"] in {"pending", "integration_conflict", "invalidated", "invalidating", "resuming", "retry_pending", "resetting"}:
            return
        if not (node.get("manifest") or {}).get("base_commit"):
            if node["state"] in {"launching", "running"}:
                node.update(state="unknown", error="STATE_CORRUPT")
            elif (node["state"] == "unknown" and node.get("manifest") and not node["run_id"]
                  and node["error"] != "STATE_CORRUPT"):
                # A worker cannot start before its integrated base is persisted.
                # Retry the same retained integration input after an uncertain reply.
                node.update(state="preparing", error=None)
            return
        if report is None:
            report = self.backend.query(workflow, name)
        if node["state"] == "blocked" and node.get("error") == "LAUNCH_FAILED" and report["state"] in {
                "launching", "prepared", "absent", "stopped"}:
            return report
        if report["state"] in {"absent", "prepared"}:
            if node["state"] in {"reserved", "preparing", "launching"}:
                return report
            if node["state"] == "unknown" and node["artifact"] is None:
                node.update(state="preparing", error=None)  # Known non-execution after an uncertain submit.
            else:
                node.update(state="blocked", error="DISPATCH_INCOMPLETE")
            return report
        node["run_id"] = report.get("run_id", node["run_id"])
        node["run_outcome"] = report.get("run_outcome")
        node["run_error"] = report.get("run_error")
        node["input_revision"] = report.get("input_revision")
        node["input_material_sha256"] = report.get("input_material_sha256")
        node["observed_product_id"] = report.get("product_id")
        if self._uncovered(workflow, name, report):
            node.update(state="blocked", error=task_material.PENDING)
            return report
        if report["state"] == "unknown":
            node.update(state="unknown", error=report.get("error"))
            return report
        if report["state"] == "verified":
            if node["artifact"] is None:
                try:
                    if staged_artifacts is not None and isinstance(self.backend, LocalBackend):
                        # Compute the immutable Git objects now. Publish their retention
                        # refs only after the control request has passed journal admission.
                        node["artifact"] = self.backend.artifact(node["task_id"], retain=False)
                        staged_artifacts.append(node["artifact"])
                    else:
                        node["artifact"] = self.backend.artifact(node["task_id"])
                except TaskError as exc:
                    node.update(state="blocked", error=exc.code)
                    return report
                except (OSError, ValueError, subprocess.TimeoutExpired):
                    node.update(state="blocked", error="INVALID_EVIDENCE")
                    return report
                if name == FINAL:
                    expected_tree = self.input_tree(workflow, name)
                    if node["artifact"]["tree"] != expected_tree:
                        self._invalidate(workflow, name, validating=staged_artifacts is not None)
                        return report
            if (node["artifact"]["product_id"] != report["product_id"]
                    or node["artifact"]["run_id"] != report["run_id"]
                    or node["artifact"].get("input_revision", 0) != (report.get("input_revision") or 0)):
                self._invalidate(workflow, name, validating=staged_artifacts is not None)
                return report
            manuals = [c["id"] for c in self._definition(workflow, name)["worker_contract"]["acceptance"] if c["kind"] == "manual"]
            receipt = node.get("acceptance") or {}
            accepted = (receipt.get("product_id") == node["artifact"]["product_id"] and receipt.get("run_id") == node["run_id"]
                        and receipt.get("generation") == node["generation"]
                        and receipt.get("input_sha256") == digest(node["manifest"]))
            node.update(state="passed" if not manuals or accepted else "awaiting_acceptance", error=None,
                        manual_criteria=manuals)
        elif node["artifact"] is not None:
            # Old products/checks are historical evidence only, never current dependency inputs.
            self._invalidate(workflow, name, validating=staged_artifacts is not None)
        else:
            node.update(state=report["state"], error=report.get("error"))
        return report

    def _invalidate(self, workflow, name, *, validating=False):
        require(not validating, "PRODUCT_CHANGED")
        names = self._descendants(workflow, name)
        for child in names:
            node = workflow["state"]["nodes"][child]
            needs_cleanup = node["state"] not in {"pending", "invalidated", "integration_conflict"}
            node.update(state="invalidating" if needs_cleanup else "invalidated",
                        error="PRODUCT_CHANGED", acceptance=None)
        workflow["state"].update(status="reconciling", reason="PRODUCT_CHANGED", product=None, notification=None)
        self._save(workflow)  # Descendant approvals are revoked BEFORE any fallible cleanup.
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
            except (OSError, ValueError, subprocess.TimeoutExpired):
                node["error"] = "CLEANUP_BLOCKED"
        self._save(workflow)

    def _descendants(self, workflow, name):
        names = {name}
        for child in [*workflow["spec"]["order"], FINAL]:
            if names.intersection(self._dependencies(workflow, child)):
                names.add(child)
        return names

    def _reset_subtree(self, workflow, name):
        names = self._descendants(workflow, name)
        require(all(workflow["state"]["nodes"][child]["generation"] < MAX_CHILD_GENERATION for child in names), "NOT_RESUMABLE",
                detail="Task generation limit reached. Submit a new parent task.")
        for child in names:
            node = workflow["state"]["nodes"][child]
            previous = {key: deepcopy(node.get(key)) for key in
                        ("generation", "run_id", "manifest", "artifact", "acceptance", "state", "error",
                         "input_revision", "input_material_sha256", "observed_product_id", "run_outcome", "run_error",
                         "conflict_repairs")}
            node["history"].append(previous)
            node.pop("launch_attempts", None)
            node.pop("conflict_repairs", None)
            node.update(generation=node["generation"] + 1, state="resetting", run_id=None, manifest=None,
                        artifact=None, acceptance=None, error=None, replace=True, input_revision=None,
                        input_material_sha256=None, observed_product_id=None, run_outcome=None, run_error=None)
        workflow["state"].update(status="queued", reason="REBUILDING_DEPENDENTS", product=None, notification=None)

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
        self._save(workflow)
        return not unresolved

    def _save(self, workflow):
        # A tick holds the workflow lease. Keep its last durable checkpoint in memory,
        # including saves made by cleanup helpers, without caching across lease holders.
        serialized = canonical_json(workflow["state"]).decode()
        if serialized != workflow.get("_saved_state"):
            self.store.save(workflow)
            workflow["_saved_state"] = canonical_json(workflow["state"]).decode()

    def _launch(self, workflow, name):
        node = workflow["state"]["nodes"][name]
        attempts = node.get("launch_attempts", 0)
        if attempts >= MAX_LAUNCH_ATTEMPTS:
            # Settle the unclaimed run before freeing capacity or allowing a new run.
            try:
                self.backend.stop(node["task_id"])
            except (TaskError, OSError, ValueError, subprocess.TimeoutExpired):
                node.update(error="CLEANUP_BLOCKED")
                return
            node.update(state="blocked", error="LAUNCH_FAILED")
            node.pop("launch_attempts", None)
            return
        node.update(state="launching", launch_attempts=attempts + 1)
        self._save(workflow)  # Count even a Popen whose result the driver never sees.
        try:
            node.update(run_id=self.backend.submit(workflow, name), error=None)
        except TaskError as exc:
            node["error"] = exc.code
            if exc.code in {"RUNTIME_DRAINING", "RUNTIME_HANDOVER_INCOMPATIBLE"}:
                node["launch_attempts"] = attempts
        except (OSError, ValueError, subprocess.TimeoutExpired):
            node["error"] = "DISPATCH_UNKNOWN"

    def tick(self, identity, *, return_status=True):
        with self.store.lease(identity):
            workflow = self.store.get(identity)
            workflow["_saved_state"] = canonical_json(workflow["state"]).decode()
            state, nodes = workflow["state"], workflow["state"]["nodes"]
            if state["status"] == "completed" and not workflow["stop_requested"] and (
                    self.tasks is None or not return_status):
                return self.status(identity) if return_status else None
            if self.tasks is not None and isinstance(self.backend, LocalBackend) and not workflow["stop_requested"]:
                for name in nodes:
                    if not conflict_repair.recover(self, workflow, name):
                        return self.status(identity) if return_status else None
            self._finish_invalidations(workflow)
            if not self._finish_resets(workflow):
                state.update(status="reconciling", reason="CLEANUP_BLOCKED")
                self._save(workflow)
                return self.status(identity) if return_status else None
            # Poll live execution. Pinned products are rechecked when they authorize
            # a new dependency or completion, or when the caller requests fresh status.
            verified = set()

            def reconcile(name):
                try:
                    sync_live = getattr(self.backend, "sync_live", None)
                    if sync_live:
                        sync_live(workflow, name)
                    self._reconcile(workflow, name)
                    if nodes[name]["state"] == "passed":
                        verified.add(name)
                except TaskError as exc:
                    nodes[name].update(state="unknown", error=exc.code)
                except (OSError, ValueError, subprocess.TimeoutExpired):
                    nodes[name].update(state="unknown", error="INVALID_EVIDENCE")

            for name in [*workflow["spec"]["order"], FINAL]:
                node = nodes[name]
                if not return_status and node["state"] == "passed" and node.get("artifact"):
                    if isinstance(self.backend, LocalBackend):
                        self.backend.sync_acceptance(node)
                    continue
                reconcile(name)
                if node["state"] != "launching":
                    node.pop("launch_attempts", None)
            self._save(workflow)
            if self.store.is_stop_requested(identity):
                self._propagate_stop(workflow)
                return self.status(identity) if return_status else None
            gate = runtime_control.lock(self.tasks) if self.tasks is not None else nullcontext()
            with gate:
                if self.tasks is not None:
                    with self.tasks.tx(write=False) as con:
                        admission_open = not runtime_control.current(con)["draining"]
                else:
                    admission_open = self.store.authority.admission_open()
                if admission_open:
                    self._dispatch_pending(workflow, verified, reconcile)
            if state["status"] not in {"completed", "notifying"} and all(n["state"] == "passed" for n in nodes.values()):
                for name in nodes:
                    if nodes[name]["state"] == "passed" and name not in verified:
                        reconcile(name)
            self._settle(workflow)
            self._save(workflow)
        return self.status(identity) if return_status else None

    def _dispatch_pending(self, workflow, verified, reconcile):
        identity, nodes = workflow["id"], workflow["state"]["nodes"]
        for name in [*workflow["spec"]["order"], FINAL]:
            node = nodes[name]
            if self.store.is_stop_requested(identity):
                break
            if (node["state"] == "integration_conflict" and self.tasks is not None
                    and isinstance(self.backend, LocalBackend)):
                deps = self._dependencies(workflow, name)
                for dep in deps:
                    if dep not in verified:
                        reconcile(dep)
                if node["state"] == "integration_conflict" and all(
                        nodes[dep]["state"] == "passed"
                        and next((d for d in node["manifest"]["dependencies"] if d["node"] == dep), None)
                        == {"node": dep, **nodes[dep]["artifact"]} for dep in deps):
                    conflict_repair.drive(self, workflow, name)
                continue
            if node["state"] == "retry_pending":
                if sum(n["state"] in CAPACITY for n in nodes.values()) >= workflow["spec"]["max_parallel"]:
                    continue
                node["state"] = "resuming"
                try:
                    self._save(workflow)
                except TaskError as exc:
                    if exc.code not in {"NODE_CAPACITY", "NODE_UNAVAILABLE"}:
                        raise
                    node.update(state="retry_pending", error=exc.code)
                    continue
            if node["state"] == "launching":
                self._launch(workflow, name)
                self._save(workflow)
                continue
            if node["state"] == "resuming":
                try:
                    node["run_id"] = self.backend.resume(workflow, name)
                    node.update(state="launching", launch_attempts=1)
                except TaskError as exc:
                    node.update(state="resuming" if exc.code in {"RUNTIME_DRAINING", "RUNTIME_HANDOVER_INCOMPATIBLE"}
                                else "unknown",
                                error=exc.code)
                except (OSError, ValueError, subprocess.TimeoutExpired):
                    node.update(state="unknown", error="DISPATCH_UNKNOWN")
                self._save(workflow)
                continue
            if node["state"] == "pending":
                deps = self._dependencies(workflow, name)
                if not all(nodes[d]["state"] == "passed" for d in deps):
                    node["blocked_by"] = [d for d in deps if nodes[d]["state"] != "passed"]
                    continue
                if sum(n["state"] in CAPACITY for n in nodes.values()) >= workflow["spec"]["max_parallel"]:
                    continue
                for dep in deps:
                    if dep not in verified:
                        reconcile(dep)
                if node["state"] != "pending" or not all(nodes[d]["state"] == "passed" for d in deps):
                    continue
                manifest = self._manifest(workflow, name)
                previous = node.get("manifest")
                if previous and previous["dependencies"] == manifest["dependencies"]:
                    manifest = previous
                node.update(state="reserved", manifest=manifest, blocked_by=[])
                try:
                    self._save(workflow)  # Capacity and stable identity precede effects.
                except TaskError as exc:
                    if exc.code not in {"NODE_CAPACITY", "NODE_UNAVAILABLE"}:
                        raise
                    node.update(state="pending", error=exc.code)
                    continue
            if node["state"] not in {"reserved", "preparing"}:
                continue
            try:
                node["state"] = "preparing"
                self._save(workflow)
                self.integrate(workflow, name, node["manifest"])
                self._save(workflow)
                if self.store.is_stop_requested(identity):
                    continue
                self._launch(workflow, name)
            except TaskError as exc:
                failed_state = ("unknown" if exc.code in NODE_OBSERVATION_ERRORS | {"CLUSTER_UNAVAILABLE", "REQUEST_UNRESOLVED", "LEASE_LOST", "BUSY"} else
                                "integration_conflict" if exc.code == "DECISION_CONFLICT" else "blocked")
                node.update(state="preparing" if exc.code == "RUNTIME_DRAINING" else failed_state,
                            error=exc.code)
            except (OSError, ValueError, subprocess.TimeoutExpired):
                node.update(state="blocked", error="LAUNCH_FAILED")
            self._save(workflow)

    def integrate(self, workflow, name, manifest):
        from ato.workflows.products import integrate
        return integrate(workflow, name, manifest)

    def input_tree(self, workflow, name):
        return worktree.git_text(workflow["spec"]["repo_root"], "rev-parse",
                                 workflow["state"]["nodes"][name]["manifest"]["base_commit"] + "^{tree}")

    def _settle(self, workflow):
        state, nodes = workflow["state"], workflow["state"]["nodes"]
        if self.store.is_stop_requested(workflow["id"]):
            state.update(status="stopping", reason="STOPPED")
            return
        if all(n["state"] == "passed" for n in nodes.values()):
            state.update(status="completed", reason=None, product=nodes[FINAL]["artifact"])
            if self.tasks is not None and not state["notification"]:
                # The observer requires a visible completed product. Remain pollable
                # until its deduplicated outbox receipt is recorded.
                state["status"] = "notifying"
                self._save(workflow)
                # Delivery lives in the existing outbox. Child notices have no origin session.
                origin_kind, target = state["origin"]
                final = self.tasks.get_task(nodes[FINAL]["task_id"])
                notice = self.tasks.enqueue_notification(
                    dedupe_key="task-completed:" + workflow["id"] + ":" + nodes[FINAL]["artifact"]["commit"],
                    task_id=final["id"], kind="parent_task_completion",
                    target_session=target,
                    body=f"ATO 父任务 {workflow['id']} 已通过最终验收。产物 {nodes[FINAL]['artifact']['commit']}",
                    initial_state="pending" if origin_kind == "codex" and target else "unsupported")
                state.update(notification=notice["id"], status="completed")
        elif any(n["state"] in CAPACITY for n in nodes.values()):
            state.update(status="running", reason="BRANCHES_BLOCKED" if any(n["state"] in {"blocked", "invalidated", "integration_conflict"} for n in nodes.values()) else None)
        elif any(n["state"] == "retry_pending" or (n["state"] == "pending" and
                 all(nodes[d]["state"] == "passed" for d in self._dependencies(workflow, name)))
                 for name, n in nodes.items()):
            state.update(status="queued", reason=None)
        elif any(n["state"] in {"awaiting_acceptance", "waiting_input"} for n in nodes.values()):
            state.update(status="waiting_input", reason="HUMAN_REQUIRED")
        else:
            state.update(status="blocked", reason=next((n["error"] for n in nodes.values() if n["error"]), "DEPENDENCIES_BLOCKED"))

    def _propagate_stop(self, workflow):
        error = None
        self._finish_invalidations(workflow)
        for name in workflow["state"]["nodes"]:
            try:
                if not conflict_repair.recover(self, workflow, name, stopped=True):
                    error = error or TaskError("CLEANUP_BLOCKED")
            except (TaskError, OSError, ValueError, subprocess.TimeoutExpired):
                error = error or TaskError("CLEANUP_BLOCKED")
        for name, node in workflow["state"]["nodes"].items():
            if node["state"] in {"pending", "passed", "awaiting_acceptance", "invalidated", "integration_conflict",
                                 "blocked", "waiting_input", "stopped"}:
                continue
            if node["state"] == "invalidating":
                error = error or TaskError(node.get("error") or "CLEANUP_BLOCKED")
                continue
            if node["state"] == "resetting":
                try:
                    self.backend.stop(node["task_id"])
                    node.update(state="pending", error=None)
                except TaskError as exc:
                    node["error"] = exc.code
                    error = error or exc
                except (OSError, ValueError, subprocess.TimeoutExpired):
                    node["error"] = "CLEANUP_BLOCKED"
                    error = error or TaskError(node["error"])
                continue
            try:
                report = self.backend.query(workflow, name)
            except (TaskError, OSError, ValueError, subprocess.TimeoutExpired):
                report = {}  # A failed observation still requires process cleanup.
            if report.get("state") in {"blocked", "waiting_input"}:
                node.update(state=report["state"], error=report.get("error"), run_id=report.get("run_id"))
                continue
            try:
                self.backend.stop(node["task_id"])
                report = self.backend.query(workflow, name)
                if report["state"] in {"prepared", "absent"}:
                    node["state"] = "pending"
                elif report["state"] == "verified":
                    node["state"] = "launching"
                    self._reconcile(workflow, name, report=report)
                else:
                    node["state"] = "stopped" if report["state"] in {"stopped", "blocked"} else report["state"]
            except TaskError as exc:
                node.update(state="unknown", error=exc.code)
                error = error or exc
            except (OSError, ValueError, subprocess.TimeoutExpired):
                node.update(state="unknown", error="CLEANUP_BLOCKED")
                error = error or TaskError(node["error"])
        for node in workflow["state"]["nodes"].values():
            if node["state"] != "launching":
                node.pop("launch_attempts", None)
        workflow["state"]["status"] = "stopping" if error or any(
            n["state"] in CAPACITY | {"resetting"} for n in workflow["state"]["nodes"].values()) else "stopped"
        self._save(workflow)
        return error

    def _request_stop(self, identity):
        self.store.stop(identity)  # Persist before acquiring the scheduler lock or invoking process cleanup.
        try:
            with self.store.lease(identity, timeout=CONTROL_TIMEOUT):
                workflow = self.store.get(identity)
                if workflow["stop_requested"]:
                    self._propagate_stop(workflow)
        except TaskError as exc:
            if exc.code != "BUSY":
                raise
            # The scheduler/runner also checks this intent at launch. Stop already-known tasks immediately.
            workflow = self.store.get(identity)
            for node in workflow["state"]["nodes"].values():
                if not self.store.is_stop_requested(identity):
                    break
                if node["state"] in CAPACITY:
                    try:
                        self.backend.stop(node["task_id"])
                    except TaskError:
                        pass  # Durable intent is retried, and status remains stopping/unknown.

    def _open_questions(self, task_id):
        return self.tasks.list_questions(task_id, state="open")

    def _plan_resume(self, workflow, staged_artifacts, node_id=None):
        nodes = workflow["state"]["nodes"]
        require(node_id is None or node_id in nodes, "NOT_FOUND")
        resumable = {"stopped", "blocked", "waiting_input"}
        rebuild = {"passed", "awaiting_acceptance", "invalidated"}
        if node_id is None:
            require(workflow["state"]["status"] != "completed"
                    and any(node["state"] in resumable for node in nodes.values()), "NOT_RESUMABLE")
        else:
            require(not any(node["state"] == "invalidating" for other, node in nodes.items() if other != node_id),
                    "NOT_RESUMABLE")
            target = nodes[node_id]["state"]
            require(target in resumable | rebuild | {"unknown"}, "NOT_RESUMABLE")
            for other, node in nodes.items():
                if other != node_id and node["state"] == "unknown":
                    self._reconcile(workflow, other, staged_artifacts=staged_artifacts)
                    require(node["state"] != "unknown", "REQUEST_UNRESOLVED")
            if target in rebuild:
                self._reset_subtree(workflow, node_id)
                return
        require(not any(n["state"] in {"invalidated", "invalidating"} for n in nodes.values()), "PRODUCT_CHANGED")
        resumed = False
        for name in ([node_id] if node_id is not None else nodes):
            node = nodes[name]
            was_waiting = node["state"] == "waiting_input"
            report = self._reconcile(workflow, name, staged_artifacts=staged_artifacts)
            if was_waiting or node["state"] in resumable:
                require(not self._open_questions(node["task_id"]), "NOT_RESUMABLE")
            require(node["state"] != "unknown", "REQUEST_UNRESOLVED")
            if node_id is not None:
                require(node["state"] in resumable | {"passed", "awaiting_acceptance", "preparing"}, "NOT_RESUMABLE")
            if node["state"] in resumable:
                resumed = True
                if report is None or report["state"] in {"absent", "prepared"}:
                    node.update(state="pending", error=None)
                elif report["state"] == "verified" or report.get("task_status") == "completed":
                    # A settled completed run with unusable evidence needs a fresh workspace.
                    self._reset_subtree(workflow, name)
                else:
                    node.update(state="retry_pending", resume_from=report.get("run_id"), error=None)
        require(node_id is not None or resumed, "NOT_RESUMABLE")
        workflow["state"].update(status="queued", reason=None)

    def _plan_accept(self, workflow, staged_artifacts, node_id, product_id, evidence, actor,
                     run_id, generation, input_sha256):
        require(isinstance(evidence, str) and bool(evidence.strip()) and "\x00" not in evidence
                and len(evidence.encode()) <= 8192, "INVALID_EVIDENCE")
        require(not workflow["stop_requested"], "STOPPED")
        node = workflow["state"]["nodes"].get(node_id)
        require(node is not None, "NOT_FOUND")
        require(node["generation"] == generation and node["run_id"] == run_id
                and node["manifest"] is not None and digest(node["manifest"]) == input_sha256,
                "PRODUCT_CHANGED", workflow["id"])
        report = self._reconcile(workflow, node_id, staged_artifacts=staged_artifacts)
        if report and report["state"] == "verified" and node["state"] == "blocked":
            raise TaskError(node["error"])
        require(report and report["state"] == "verified" and report["product_id"] == product_id
                and node["state"] in {"awaiting_acceptance", "passed"} and node["artifact"]
                and node["artifact"]["product_id"] == product_id and report["run_id"] == run_id, "PRODUCT_CHANGED")
        receipt = {"actor": actor, "product_id": product_id, "run_id": node["run_id"],
                   "generation": generation, "input_sha256": input_sha256,
                   "evidence_sha256": sha256_bytes(evidence.encode()), "recorded_at": time.time()}
        prior = node.get("acceptance")
        require(prior is None or prior["evidence_sha256"] == receipt["evidence_sha256"], "DECISION_CONFLICT")
        if node["state"] == "awaiting_acceptance":
            workflow["state"].update(status="queued", reason=None)
        node.update(acceptance=prior or receipt, state="passed")

    def _plan_resolve(self, workflow, node_id, commit):
        require(not workflow["stop_requested"], "STOPPED", workflow["id"])
        node = workflow["state"]["nodes"].get(node_id)
        require(node is not None, "NOT_FOUND")
        require(node["state"] == "integration_conflict", "NOT_RESUMABLE")
        require((conflict_repair.current(workflow, node) or {}).get("state") != "running", "BUSY")
        manifest = node["manifest"]
        expected = products.binding(workflow["spec"], products.stable_task_id(
            workflow["id"], f"input/{node_id}/{node['generation']}"), workflow["spec"]["base_commit"])
        try:
            require(manifest["integration"] == expected, "INVALID_EVIDENCE")
            wt = worktree.verify_worktree(expected)
            require(worktree.git_text(wt, "symbolic-ref", "HEAD") == "refs/heads/" + expected["branch"],
                    "INVALID_EVIDENCE")
            require(worktree.is_clean(wt) and worktree.git_text(wt, "rev-parse", "HEAD") == commit, "INVALID_EVIDENCE")
            require(worktree.git_run(wt, "rev-parse", "--verify", "--quiet", "MERGE_HEAD", allowed=(0, 1))[1] == 1,
                    "INVALID_EVIDENCE")
            require(products.ancestor(wt, workflow["spec"]["base_commit"], commit)
                    and products.ancestor(wt, manifest["conflict"]["previous_head"], commit)
                    and products.ancestor(wt, manifest["conflict"]["commit"], commit), "INVALID_EVIDENCE")
        except TaskError as exc:
            if exc.code != "BINDING_CHANGED":
                raise
            raise TaskError("INVALID_EVIDENCE") from exc
        except (OSError, ValueError, subprocess.TimeoutExpired) as exc:
            raise TaskError("INVALID_EVIDENCE") from exc
        manifest["resolution"] = {"commit": commit, "recorded_at": time.time()}
        node.update(state="pending", error=None)
        workflow["state"].update(status="queued", reason=None)

    def validate_answer(self, workflow, name, question_id, answer):
        node = workflow["state"]["nodes"][name]
        require(node.get("manifest") and not node.get("artifact"), "STALE_REQUEST", workflow["id"])
        report = self.backend.query(workflow, name)
        require(report.get("run_id") and report["state"] in {"waiting_input", "stopped"},
                "STALE_REQUEST", workflow["id"])
        reconciled = self._reconcile(workflow, name, report=report)
        require(reconciled and report["run_id"] == node["run_id"], "STALE_REQUEST", workflow["id"])
        # Resuming a child requires that all of its questions are answered. An open
        # question still belongs to the stopped or waiting child across clock shifts.
        self.tasks.validate_answer(question_id, node["task_id"], answer)

    def record_answer(self, workflow, name, question_id, answer):
        self.validate_answer(workflow, name, question_id, answer)
        return inbox.record_answer(self.tasks, question_id, answer)

    @contextmanager
    def prepare_control(self, identity, operation, **arguments):
        """Validate under the lease. Publish the staged transaction only after journal admission."""
        if operation == "stop":
            self.store.is_stop_requested(identity)  # STOP only requires an existing workflow.
            yield lambda: self._request_stop(identity)
            return
        with self.store.lease(identity, timeout=CONTROL_TIMEOUT):
            workflow = self.store.get(identity)
            staged_artifacts = []
            if operation == "answer":
                self.validate_answer(workflow, arguments["node_id"], arguments["question_id"], arguments["answer"])
                with self.store.tx(write=False) as con:
                    row = con.execute("SELECT control_epoch FROM workflows WHERE id=?", (identity,)).fetchone()
                    require(row["control_epoch"] == workflow["control_epoch"], "STALE_REQUEST", identity)
                yield lambda: inbox.record_answer(self.tasks, arguments["question_id"], arguments["answer"])
                return
            if operation == "resume":
                if self.tasks is not None:
                    with self.tasks.tx(write=False) as con:
                        runtime_control.require_admission(con)
                self._plan_resume(workflow, staged_artifacts, **arguments)
            elif operation == "accept":
                self._plan_accept(workflow, staged_artifacts, **arguments)
            else:
                require(operation == "resolve", "USAGE")
                self._plan_resolve(workflow, **arguments)
            # STOP can advance the epoch independently of this lease. Check after all
            # Git reads and keep the check and state update in one short transaction.
            with self.store.connection(write=True) as con:
                con.execute("BEGIN IMMEDIATE")
                if operation == "resume":
                    self.store.stop(identity, False, expected_epoch=workflow["control_epoch"], connection=con)
                elif operation in {"accept", "resolve"}:
                    require(not self.store.is_stop_requested(identity, connection=con), "STOPPED")
                self.store.save(workflow, connection=con)

                def apply():
                    for artifact in staged_artifacts:
                        products.retain_artifact(workflow["spec"]["repo_root"], artifact)
                    con.commit()
                    if operation == "accept":
                        self.backend.sync_acceptance(workflow["state"]["nodes"][arguments["node_id"]])

                yield apply

    def _control(self, identity, operation, **arguments):
        with self.prepare_control(identity, operation, **arguments) as apply:
            apply()
        return self.status(identity)

    def stop(self, identity):
        return self._control(identity, "stop")

    def resume(self, identity, *, node_id=None):
        return self._control(identity, "resume", node_id=node_id)

    def accept(self, identity, **arguments):
        return self._control(identity, "accept", **arguments)

    def resolve(self, identity, *, node_id, commit):
        return self._control(identity, "resolve", node_id=node_id, commit=commit)
