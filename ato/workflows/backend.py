"""Local backend adapter to the existing task executor.

Remote adapters must preserve stable task IDs, idempotent run admission, explicit
unknown outcomes and exact content-addressed products. Never select local as fallback.
"""
from __future__ import annotations

import os
import json
import subprocess
import sys
import time

from ato import config, executor, joint_review, process, product, runtime_control, runtime_failure, runtime_live, runtime_recovery, runtime_usage, task_material, task_status, worktree
from ato.spec import TaskError, canonical_json, require, sha256_bytes
from ato.workflows import collaboration, products
from ato.workflows.spec import FINAL, task_spec
from ato.workflows.store import stable_task_id


def execution_environment(source=None):
    source = dict(os.environ if source is None else source)
    secrets = {v for k, v in source.items() if k.startswith("ATO_SERVER_TOKEN_") and v}
    return {k: v for k, v in source.items() if not k.startswith(("ATO_SERVER_", "ATO_CLUSTER_"))
            and k not in {"CODEX_THREAD_ID", "ATO_SUBMISSION_KIND", "ANTIGRAVITY_CONVERSATION_ID", "ATO_ACTOR_FILE",
                          "PGPASSWORD", "PGPASSFILE", "PGSSLKEY", "PGSSLCERT", "CLAUDE_CODE_SESSION_ID"}
            and not any(secret in v for secret in secrets)}


class LocalBackend:
    def __init__(self, tasks, workflows, *, child_env=None):
        self.tasks, self.workflows, self.child_env = tasks, workflows, child_env

    def prepare(self, workflow, name):
        node = workflow["state"]["nodes"][name]
        doc = workflow["spec"]
        spec = doc["parent"] if name == FINAL else next(n["spec"] for n in doc["nodes"] if n["id"] == name)
        require((node.get("manifest") or {}).get("base_commit"), "STATE_CORRUPT")
        # Final checkout is the integration commit, but its review/guardrail diff spans the original base.
        norm = task_spec(spec, doc["base_commit"] if name == FINAL else node["manifest"]["base_commit"])
        workspace_id = (node["task_id"] if node["generation"] == 0 else
                        stable_task_id(workflow["id"], f"execution/{name}/{node['generation']}"))
        target = products.binding(doc, workspace_id, node["manifest"]["base_commit"])
        existing = None
        try:
            existing = self.tasks.get_task(node["task_id"])
        except TaskError as exc:
            if exc.code != "NOT_FOUND":
                raise
        if existing:
            require(existing["origin_kind"] == "child_task", "TASK_ID_COLLISION")
        if existing and existing["worktree_path"] == target["worktree_path"]:
            require(existing["spec_sha256"] == norm.spec_sha256 and existing["repo_key"] == doc["repo_key"]
                    and existing["repo_root"] == doc["repo_root"] and existing["branch"] == target["branch"]
                    and existing["base_commit"] == norm.document["base_ref"], "STATE_CORRUPT")
            require(sha256_bytes(canonical_json(existing["spec"])) == norm.spec_sha256
                    and existing["reviewer"] == norm.document.get("reviewer"), "STATE_CORRUPT")
            node.pop("replace", None)
            return existing
        task = target
        products.ensure_worktree(task)
        require(worktree.git_text(task["worktree_path"], "rev-parse", "HEAD") == task["base_commit"]
                and worktree.is_clean(task["worktree_path"]), "PRODUCT_CHANGED")
        if existing:
            require(node["generation"] > 0 and node.get("replace"), "STATE_CORRUPT")
            require(existing["repo_root"] == doc["repo_root"] and existing["repo_key"] == doc["repo_key"],
                    "STATE_CORRUPT")
            executor._ensure_idle(self.tasks, existing)
            old_run = self.tasks.get_run(existing["active_run_id"]) if existing["active_run_id"] else None
            require(old_run is None or old_run["phase"] == "settled", "CLEANUP_BLOCKED")
            # This is a new generation of the SAME task. Old runs/worktrees/refs remain evidence.
            # A crash after this transaction is recognized by the deterministic workspace path.
            with self.tasks._worktree_lease(existing["id"]), self.tasks.tx() as con:
                changed = con.execute("""UPDATE tasks SET base_commit=?, branch=?, worktree_path=?, worktree_state='present',
                    spec_json=?, spec_sha256=?, reviewer_json=?, product_json=NULL, acceptance_json=NULL, stage_json=NULL,
                    active_run_id=NULL, stop_requested=0, status='queued', reason=NULL, next_step=NULL,
                    revision=revision+1, updated_at=? WHERE id=? AND revision=?""",
                    (norm.document["base_ref"], task["branch"], task["worktree_path"], norm.canonical.decode(),
                     norm.spec_sha256, json.dumps(norm.document.get("reviewer")), time.time(), existing["id"], existing["revision"]))
                require(changed.rowcount == 1, "BUSY")
                con.execute("UPDATE questions SET state='superseded' WHERE task_id=? AND state IN ('open','answered')", (existing["id"],))
            node.pop("replace", None)
            self.tasks.append_event(existing["id"], "task_generation", {
                "parent_task_id": workflow["id"], "generation": node["generation"],
                "previous_worktree": existing["worktree_path"], "worktree": task["worktree_path"],
                "input_digest": sha256_bytes(canonical_json(node["manifest"]))})
            return self.tasks.get_task(existing["id"])
        created = self.tasks.create_task(task_id=node["task_id"], repo_root=doc["repo_root"], repo_key=doc["repo_key"],
            base_commit=norm.document["base_ref"], branch=task["branch"], worktree_path=task["worktree_path"],
            spec_doc=norm.document, spec_sha256=norm.spec_sha256, spec_timeout_source=norm.timeout_source,
            reviewer_sources=norm.reviewer_member_timeout_sources,
            origin_kind="child_task", origin_session_id=None)
        node.pop("replace", None)
        return created

    def submit(self, workflow, name):
        if name != FINAL:
            spec = next(n["spec"] for n in workflow["spec"]["nodes"] if n["id"] == name)
            executor.require_dsh_worker(spec["worker_contract"], env=self.child_env)
        task = self.prepare(workflow, name)
        require(not self.workflows.is_stop_requested(workflow["id"]), "STOPPED")
        task_material.synchronize(self.tasks, task["id"], collaboration.records(workflow, name))
        if task["active_run_id"] is None:
            run = self.tasks.create_run(task["id"], "resume" if task["stop_requested"] or node_generation(workflow, name) else "initial",
                **executor._run_timeout(task))
        else:
            run = self.tasks.get_run(task["active_run_id"])
        self.launch(workflow, name, run)
        return run["id"]

    def launch(self, workflow, name, run, *, on_prepared=None):
        if run["phase"] != "launching" or self.workflows.is_stop_requested(workflow["id"]):
            return
        # Duplicated Popen attempts for the SAME run are safe: runner has a durable one-shot gate.
        env = {key: value for key, value in execution_environment(self.child_env).items()
               if not key.startswith("ATO_CONFLICT_REPAIR_")}
        env.update(ATO_HOME=str(config.ato_home()), CODEX_HOME=str(config.codex_home()))
        directory = config.ensure_private_dir(config.runtime_dir() / run["task_id"] / run["id"])
        with (directory / "runner.log").open("ab") as log:
            if on_prepared is not None:
                on_prepared()
            subprocess.Popen([sys.executable, "-m", "ato.workflows.runner", str(self.tasks.db_file),
                              workflow["id"], name, run["id"]], stdin=subprocess.DEVNULL,
                             stdout=log, stderr=subprocess.STDOUT, env=env, start_new_session=True, close_fds=True)

    def sync_live(self, workflow, name, *, authority=None):
        node = workflow["state"]["nodes"][name]
        if (name == FINAL or workflow["stop_requested"] or node["state"] not in {"running", "launching"}
                or not node.get("run_id") or not collaboration.records(workflow, name)):
            return
        task = self.tasks.get_task(node["task_id"])
        if not runtime_live.enabled(task):
            return
        require(task["active_run_id"] == node["run_id"], "STALE_REQUEST")
        records = collaboration.records(workflow, name)
        task_material.synchronize(self.tasks, task["id"], records)
        runtime_live.grant(self.tasks, task, records, {
            **(authority or {"kind": "local_parent", "epoch": workflow["control_epoch"]}),
            "parent_id": workflow["id"], "generation": node["generation"], "run_id": node["run_id"],
        })

    def query(self, workflow, name, *, verify_product=True):
        node = workflow["state"]["nodes"][name]
        if not (node.get("manifest") or {}).get("base_commit"):
            require(node["state"] not in {"launching", "running"}, "STATE_CORRUPT")
            return {"state": "absent"}
        try:
            task = self.tasks.get_task(node["task_id"])
        except TaskError as exc:
            if exc.code == "NOT_FOUND":
                return {"state": "absent"}
            raise
        require(task["origin_kind"] == "child_task", "TASK_ID_COLLISION")
        doc = workflow["spec"]
        spec = doc["parent"] if name == FINAL else next(n["spec"] for n in doc["nodes"] if n["id"] == name)
        expected = task_spec(spec, doc["base_commit"] if name == FINAL else node["manifest"]["base_commit"])
        workspace_id = (node["task_id"] if node["generation"] == 0 else
                        stable_task_id(workflow["id"], f"execution/{name}/{node['generation']}"))
        target = products.binding(doc, workspace_id, node["manifest"]["base_commit"])
        if node["generation"] > 0 and node.get("replace") and task["worktree_path"] != target["worktree_path"]:
            # Journal replacement intent can precede the task-DB generation switch.
            prior_ids = [node["task_id"], *(stable_task_id(workflow["id"], f"execution/{name}/{g}")
                                          for g in range(1, node["generation"]))]
            require(task["repo_root"] == doc["repo_root"] and task["repo_key"] == doc["repo_key"]
                    and any(task["worktree_path"] == str(config.worktrees_dir() / previous)
                            and task["branch"] == "ato/" + previous for previous in prior_ids), "STATE_CORRUPT")
            old = self.tasks.get_run(task["active_run_id"]) if task["active_run_id"] else None
            dirty = old and (old["phase"] != "settled" or (old["child_pid"] and
                    process.disposition(old["child_pid"], old["child_pid_identity"]) not in {"absent", "reused"}))
            if dirty or self.tasks.acpx_review(task["id"], unresolved=True):
                return {"state": "unknown", "error": "CLEANUP_BLOCKED"}
            return {"state": "prepared"}
        require(task["repo_root"] == doc["repo_root"] and task["repo_key"] == doc["repo_key"]
                and task["worktree_path"] == target["worktree_path"] and task["branch"] == target["branch"]
                and task["base_commit"] == expected.document["base_ref"]
                and task["spec_sha256"] == expected.spec_sha256
                and sha256_bytes(canonical_json(task["spec"])) == expected.spec_sha256
                and task["reviewer"] == expected.document.get("reviewer"), "STATE_CORRUPT")
        node.pop("replace", None)  # Recover a replacement committed before its workflow checkpoint.
        if not task["active_run_id"]:
            return {"state": "prepared"}
        run = self.tasks.get_run(task["active_run_id"])
        require(run["task_id"] == node["task_id"], "STATE_CORRUPT")
        material = task_material.local_progress(self.tasks, task, run["id"])
        from ato.watchdog import public_status
        common = {**executor.execution_policy(task, run), "watchdog": public_status(self.tasks, task["id"]),
                  "run_id": run["id"], "task_status": task["status"], "run_outcome": run["outcome"],
                  "run_error": run["error_code"], "settled_at": run["settled_at"],
                  "input_revision": material["covered_revision"] if run["outcome"] == "completed" else
                                    (material["snapshot"] or {}).get("revision"),
                  "input": material, "input_material_sha256": (material["snapshot"] or {}).get("sha256"),
                  "runtime_evidence": runtime_usage.report(self.tasks, task["id"], limit=10),
                  "stage": task["stage"], "observed_at": time.time(),
                  "elapsed_seconds": max(0, (run["settled_at"] or time.time()) - run["created_at"]),
                  "reviewer_configured": bool(joint_review.effective_reviewer(task, task["spec"])),
                  "authentication_evidence": task_status.auth_evidence(
                      self.tasks, task["id"], run["id"], task["reason"])}
        if task["status"] in {"waiting_input", "stopped"}:
            common["pending"] = [{"request_id": q["id"]} for q in self.tasks.list_questions(task["id"], state="open")]
        if run["phase"] != "settled":
            if run["phase"] == "launching":
                marker = config.runtime_dir() / task["id"] / run["id"] / "workflow-started"
                if not marker.exists():
                    return {**common, "state": "launching"}
            live = bool(run["pid"] and run["pid_identity"] and process.disposition(run["pid"], run["pid_identity"]) == "live")
            from ato.store import SCHEMA_VERSION
            with self.tasks.tx(write=False) as con:
                owner = runtime_control.run_identity(con, task["id"], run["id"], run["pid"], run["pid_identity"]) if live else None
            return {**common, "state": "running" if live else "unknown",
                    **executor.execution_policy(task, run, owner),
                    "runtime": owner, "handover": "compatible" if runtime_control.compatible(owner, SCHEMA_VERSION) else "unknown",
                    "error": None if live else "EXECUTION_UNKNOWN"}
        # A settled controller is not proof that its subprocess cleanup completed.
        if run["child_pid"] and process.disposition(run["child_pid"], run["child_pid_identity"]) not in {"absent", "reused"}:
            return {**common, "state": "unknown", "error": "CLEANUP_BLOCKED"}
        with self.tasks.tx(write=False) as con:
            common["recovery"] = runtime_recovery.view(con, task["id"], run["id"])
            if runtime_failure.pending(con, task["id"]) is not None:
                return {**common, "state": "unknown", "error": "EXECUTION_UNKNOWN"}
            if runtime_live.unknown(con, task["id"]):
                return {**common, "state": "unknown", "error": "INPUT_DELIVERY_UNKNOWN"}
        if task["stop_requested"] and task["status"] != "completed":
            return {**common, "state": "stopped", "error": "STOPPED"}
        if task["status"] != "completed" or task["reason"] or run["outcome"] != "completed":
            return {**common, "state": "waiting_input" if task["status"] == "waiting_input" else "blocked",
                    "error": task["reason"] or "INCOMPLETE"}
        if not verify_product:
            return {**common, "state": "settled"}
        try:
            self.require_pass(task)
        except TaskError as exc:
            return {**common, "state": "blocked", "error": exc.code}
        except (OSError, ValueError, subprocess.TimeoutExpired):
            return {**common, "state": "blocked", "error": "INVALID_EVIDENCE"}
        from ato.evidence import criterion_evidence
        saved = task["product"]
        criteria = criterion_evidence(self.tasks, task, product_id=saved["product_id"], run_id=run["id"])
        cfg = joint_review.effective_reviewer(task, task["spec"])
        return {**common, "state": "verified", "product_id": saved["product_id"], "criterion_evidence": criteria,
                "review": {"approval_usable": True} if cfg else None}

    def require_pass(self, task):
        require(task["status"] == "completed" and not task["reason"] and task["product"], "CHECKS_REQUIRED")
        run = self.tasks.get_run(task["active_run_id"])
        require(run["phase"] == "settled" and run["outcome"] == "completed", "CHECKS_REQUIRED")
        require(not self.tasks.list_questions(task["id"], state="open"), "CHECKS_REQUIRED")
        require(not self.tasks.acpx_review(task["id"], unresolved=True), "CLEANUP_BLOCKED")
        worktree.verify_worktree(task)
        current = product.product_id(task)
        require(current == task["product"]["product_id"], "PRODUCT_CHANGED")
        if task["spec"].get("guardrails"):
            require(not product.check_guardrails(task, task["spec"]), "GUARDRAIL_VIOLATION")
        checks = self.tasks.latest_checks(task["id"], run["id"])
        expected = {c["id"] for c in task["spec"]["worker_contract"]["acceptance"] if c["kind"] == "command"}
        require({c["criterion_id"] for c in checks} == expected and all(c["state"] == "passed" for c in checks), "CHECKS_REQUIRED")
        require(task["product"]["checks_sha256"] == sha256_bytes(canonical_json([c["receipt_id"] for c in checks])), "CHECKS_REQUIRED")
        cfg = joint_review.effective_reviewer(task, task["spec"])
        require(joint_review.approval_blocker(self.tasks, task["id"], current, cfg) is None, "CHECKS_REQUIRED")

    def stop(self, task_id):
        try:
            task = self.tasks.get_task(task_id)
            require(task["origin_kind"] == "child_task", "TASK_ID_COLLISION")
            executor.request_stop(self.tasks, task_id)
            task = self.tasks.get_task(task_id)
            run = self.tasks.get_run(task["active_run_id"]) if task["active_run_id"] else None
            require(run is None or run["phase"] == "settled", "CLEANUP_BLOCKED")
            require(not self.tasks.acpx_review(task_id, unresolved=True), "CLEANUP_BLOCKED")
            if run and run["child_pid"]:
                require(process.disposition(run["child_pid"], run["child_pid_identity"]) in {"absent", "reused"},
                        "CLEANUP_BLOCKED")
        except TaskError as exc:
            if exc.code != "NOT_FOUND":
                raise

    def resume(self, workflow, name):
        node = workflow["state"]["nodes"][name]
        task = self.tasks.get_task(node["task_id"])
        if name != FINAL:
            contract = task["spec"]["worker_contract"]
            if contract.get("agent", {}).get("kind") == "dsh":
                require(task["reason"] != "CLEANUP_BLOCKED", "CLEANUP_BLOCKED", task["id"])
            executor.require_dsh_worker(contract, env=self.child_env)
        require(not self.workflows.is_stop_requested(workflow["id"]), "STOPPED")
        task_material.synchronize(self.tasks, task["id"], collaboration.records(workflow, name))
        # The resume intent records the previous run before creating its replacement.
        if task["active_run_id"] == node["resume_from"]:
            executor._ensure_idle(self.tasks, task)
            require(task["status"] in ("blocked", "stopped", "waiting_input"), "NOT_RESUMABLE")
            require(not self.tasks.list_questions(task["id"], state="open"), "NOT_RESUMABLE")
            run = self.tasks.create_run(task["id"], "resume", expected_revision=task["revision"],
                **executor._run_timeout(task))
        else:
            run = self.tasks.get_run(task["active_run_id"])
        self.launch(workflow, name, run)
        return run["id"]

    def sync_acceptance(self, node):
        approval = node.get("acceptance")
        if (not approval or approval["generation"] != node["generation"]
                or approval["input_sha256"] != sha256_bytes(canonical_json(node["manifest"]))):
            return
        task = self.tasks.get_task(node["task_id"])
        if (task["status"] != "completed" or approval["run_id"] != task["active_run_id"]
                or approval["product_id"] != (task.get("product") or {}).get("product_id")):
            return
        receipt = {
            "disposition": "accepted",
            "criteria": [c["id"] for c in task["spec"]["worker_contract"]["acceptance"] if c["kind"] == "manual"],
            "product_id": approval["product_id"],
            "base_commit": task["base_commit"],
            "run_id": approval["run_id"],
            "attachment_sha256": approval["evidence_sha256"],
            "recorded_at": approval["recorded_at"],
        }
        receipt["receipt_id"] = sha256_bytes(canonical_json(receipt))
        if task["acceptance"] != receipt:
            self.tasks.update_task(task["id"], acceptance=receipt, expected_revision=task["revision"])

    def artifact(self, task_id, *, retain=True):
        task = self.tasks.get_task(task_id)
        try:
            self.require_pass(task)
            return products.snapshot(task, task["product"]["product_id"], retain=retain)
        except subprocess.TimeoutExpired:
            raise TaskError("INVALID_EVIDENCE") from None

    def evidence(self, task_id):
        return executor.task_status_view(self.tasks, task_id)


def node_generation(workflow, name):
    return workflow["state"]["nodes"][name]["generation"]
