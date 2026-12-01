"""Execution-node bridge. Short authority transactions fence host-local effects.

Lease expiration does not undo an already admitted effect. Host-local locking
serializes it with a later STOP even when the database connection is lost. An
uncertain launch is never executed again, including after a node process restart.
"""
from __future__ import annotations

from contextlib import contextmanager
from copy import deepcopy
from dataclasses import replace
import os
import platform
from threading import Lock
from time import monotonic, time

from ato import config, executor, host_git, inbox, joint_review, product, runtime_control, runtime_live, runtime_recovery, task_material, worktree
from ato.adapters.base import doctor_all
from ato.cluster import PROTOCOL_VERSION, SCHEMA_VERSION
from ato.cluster.artifacts import Artifacts
from ato.cluster.journal import NodeJournal
from ato.cluster.store import ClusterStore, digest, packed
from ato.evidence import trace
from ato.spec import (COMMIT_RE, EXECUTION_POLICY, TaskError, canonical_json, legacy_frozen_input,
                      normalize_inline_spec, normalize_repository,
                      require, require_id, result_envelope)
from ato.store import Store


def capabilities(*, worker_env=None, preview=False):
    from ato.cluster.workflow_products import BUNDLE_FORMAT
    facts = doctor_all(probe_dsh_local=not preview, dsh_env=worker_env, probe_sandbox=not preview)
    modes = {role: {kind: item["modes"] for kind, item in entries.items()}
             for role, entries in (("workers", facts["worker"]), ("reviewers", facts["reviewers"]))}
    dsh = facts["worker"]["dsh"]
    return {"protocol": PROTOCOL_VERSION, "platform": platform.system().lower(), "machine": platform.machine(),
            "workers": {k: any(m["available"] for m in v.values()) for k, v in modes["workers"].items()},
            "reviewers": {k: v["read-only"]["available"] for k, v in modes["reviewers"].items()},
            "sandbox_exec": facts["sandbox_available"], "providers_probed": False,
            "host_git_finalization": True,
            "task_input": task_material.CAPABILITY,
            "codex_app_server": {"declared": True, "installed": facts["worker"]["codex"]["available"],
                                 "protocol_preflight": "per_execution", "provider_verified": None},
            "adapter_modes": modes,
            "dsh_worker": {key: dsh[key] for key in ("version", "headless_version", "base_version", "node_version",
                                                    "protocol_compatible", "default_model", "models")},
            "cli_available": {"workers": {k: v["available"] for k, v in facts["worker"].items()},
                              "reviewers": {k: v["available"] for k, v in facts["reviewers"].items()}},
            "parent_tasks": {"schema_version": 1, "bundle_format": BUNDLE_FORMAT,
                         "max_bundle_bytes": 32 * 1024 * 1024, "chunk_bytes": 192 * 1024,
                         "explicit_placement": True, "final_verifier": True}}


def require_node_adapter(facts, role, kind, mode, *, network=True):
    modes = facts.get("adapter_modes")
    if modes is None:  # Older protocol-1 nodes only report the role booleans.
        require(facts[role].get(kind), "UNSUPPORTED_CAPABILITY")
        return
    item = modes.get(role, {}).get(kind, {}).get(mode, {})
    if not network:
        item = item.get("network_disabled", {})
    require(item.get("available"), "UNSUPPORTED_CAPABILITY",
            detail=item.get("reason") or f"{kind} {mode} is unavailable on this node.")


class NodeService:
    def __init__(self, node_config, *, authority=None, local_store=None, journal=None):
        self.config = node_config
        self.runtime = runtime_control.identity("node", SCHEMA_VERSION)
        self.authority = authority or ClusterStore(node_config.dsn, node_config.cluster_id)
        self.local = local_store or Store(config.db_path())
        self.journal = journal or NodeJournal(self.local.db_file.parent / "cluster-node")
        self.journal.bind(node_config.cluster_id, node_config.node_id)
        self.artifacts = Artifacts(self.journal.directory / "artifacts")
        self._capabilities_lock = Lock()
        self._capabilities = None
        self._capabilities_until = 0

    def capabilities(self):
        with self._capabilities_lock:
            if self._capabilities is None or monotonic() >= self._capabilities_until:
                environment = getattr(self.config, "worker_environment", None)
                self._capabilities = capabilities(worker_env=environment() if environment else None)
                self._capabilities_until = monotonic() + 45
            return {**deepcopy(self._capabilities), "runtime": self.runtime}

    def heartbeat(self):
        self.authority.heartbeat(self.config, self.journal.instance_id, self.capabilities())

    def _binding(self, con):
        row = con.execute("SELECT * FROM ato_cluster.nodes WHERE node_id=%s", (self.config.node_id,)).fetchone()
        expected = {k: {"root": r.root, "key": r.key} for k, r in self.config.repositories.items()}
        require(row and row["binding"] == expected and row["instance_id"] == self.journal.instance_id
                and row["capacity"] == self.config.capacity and set(row["repositories"]) == set(expected), "BINDING_CHANGED")
        policy = con.execute("SELECT policy FROM ato_cluster.meta WHERE singleton").fetchone()["policy"]
        require(policy["nodes"][self.config.node_id]["token_sha256"] == self.config.token_hashes["controller"].hex(), "FORBIDDEN")
        return policy

    def _repo(self, alias):
        require(alias in self.config.repositories, "NOT_FOUND")
        repo = self.config.repositories[alias]
        require(normalize_repository(repo.root) == repo, "BINDING_CHANGED")
        return repo

    def freeze(self, alias, raw, *, historical=False, preview=False):
        repo = self._repo(alias)
        require(isinstance(raw, dict) and isinstance(raw.get("base_ref"), str)
                and COMMIT_RE.fullmatch(raw["base_ref"]), "INVALID_SPEC")
        try:
            actual = worktree.git_text(repo.root, "rev-parse", "--verify", "--end-of-options", raw["base_ref"] + "^{commit}")
        except (ValueError, OSError):
            raise TaskError("BASE_COMMIT_UNAVAILABLE") from None
        require(actual == raw["base_ref"], "BASE_COMMIT_UNAVAILABLE")
        if historical:
            prior = normalize_inline_spec(repo.root, alias, legacy_frozen_input(raw))
            reviewer = raw.get("reviewer") or {}
            norm = replace(prior, timeout_source="spec" if "timeout_seconds" in raw["worker_contract"] else "default",
                           reviewer_timeout_source=("spec" if "timeout_seconds" in reviewer else "default") if reviewer else None,
                           reviewer_member_timeout_sources={m["id"]: "spec" if "timeout_seconds" in m else "default"
                                                            for m in reviewer.get("members", [])} or None)
        else:
            norm = normalize_inline_spec(repo.root, alias, raw)
        contract = norm.document["worker_contract"]
        if preview and contract["agent"]["kind"] != "dsh":
            facts = capabilities(preview=True)
        else:
            facts = self.capabilities()
        from ato.cluster.workflow_spec import review_capability, worker_capability
        worker_capability(norm.document, facts)
        if not preview:
            review_capability(norm.document, facts)
        return norm

    def _local_task(self, task):
        try:
            local = self.local.get_task(task["local_task_id"])
        except TaskError as exc:
            if exc.code == "NOT_FOUND":
                return None
            raise
        repo = self._repo(task["repo"])
        require(local["repo_root"] == repo.root and local["repo_key"] == repo.key
                and local["spec_sha256"] == task["spec_sha256"] and local["base_commit"] == task["base_commit"], "BINDING_CHANGED")
        if host_git.enabled(local["spec"]):
            require(local["origin_kind"] == host_git.CLUSTER_ORIGIN, "BINDING_CHANGED")
        return local

    def snapshot(self, task, *, check_history=False):
        local = self._local_task(task)
        if local is None:
            run_id = (task.get("snapshot") or {}).get("execution", {}).get("run_id") or self.journal.last_run(task["task_id"])
            return {"task_id": task["task_id"], "repo": task["repo"], "status": "reconciling",
                    "execution": {**EXECUTION_POLICY, "state": "unknown", "verified": False,
                                  "run_id": run_id, "stop_requested": False},
                    "node_observed_at": time(), "reason": "BINDING_CHANGED" if run_id else None,
                    "pending": [], "local_task_id": task["local_task_id"]}
        result = executor.task_status_view(self.local, local["id"], include_check_history=check_history)
        hints = {
            "waiting_input": "Read cluster inbox; only an authorized human may answer. Resume separately after answers are recorded.",
            "stopped": "Inspect the shared STOP receipt and resume this cluster task explicitly if authorized.",
            "blocked": "Read cluster status/check history/reviews/diff; resolve the blocker before requesting cluster resume.",
            "completed": "Read cluster evidence and export the artifact; human acceptance is separate from execution completion.",
        }
        if result["reason"] == host_git.PENDING:
            hints["blocked"] = "The execution node will finish the verified Git product under a live scheduler lease."
        from ato import runtime_usage
        result["runtime_evidence"] = runtime_usage.rebind(result.get("runtime_evidence"), task["task_id"])
        return {**result, "task_id": task["task_id"], "repo": task["repo"], "local_task_id": local["id"],
                "node_observed_at": time(),
                "node_next_step": result.get("next_step"),
                "next_step": hints.get(result["status"], "Poll this cluster task; never use local IDs at a controller entrypoint.")}

    def _recover(self, task, command, receipt):
        if receipt["result"] is not None:
            return receipt["result"]
        if command["kind"] not in {"submit", "resume"}:
            # STOP and an identical human answer are naturally idempotent. Reapply under the fresh fence.
            return None
        local = self._local_task(task)
        if local:
            run_id = receipt["run_id"] or local["active_run_id"]
            if run_id and run_id != receipt["previous_run_id"]:
                run = self.local.get_run(run_id)
                if run["phase"] != "settled" and executor._is_run_live(run):
                    from ato.store import SCHEMA_VERSION as LOCAL_SCHEMA
                    with self.local.tx(write=False) as con:
                        owner = runtime_control.run_identity(con, local["id"], run_id, run["pid"], run["pid_identity"])
                    require(runtime_control.compatible(owner, LOCAL_SCHEMA), "RUNTIME_HANDOVER_INCOMPATIBLE")
                if run["phase"] == "settled" or executor._is_run_live(run):
                    result = result_envelope(data={"local_task_id": local["id"], "run_id": run_id, "reconciled": True})
                    self.journal.finish(command["command_id"], result)
                    return result
        raise TaskError("REQUEST_UNRESOLVED")

    def apply(self, args):
        require(set(args) == {"task_id", "command_id", "owner_id", "epoch"}, "USAGE")
        require_id(args["task_id"], "task")
        require_id(args["command_id"], "command")
        require(type(args["epoch"]) is int and args["epoch"] > 0 and isinstance(args["owner_id"], str)
                and 1 <= len(args["owner_id"]) <= 128, "USAGE")
        with self.journal.lock(args["task_id"]):
            with self.authority.tx() as con:
                policy = self._binding(con)
                task = self.authority.fence(con, args["task_id"], args["owner_id"], args["epoch"], node_id=self.config.node_id)
                command = self.authority.command(con, args["command_id"], task["task_id"])
                require(command["digest"] == digest({"task_id": task["task_id"], "kind": command["kind"],
                                                    "version": command["version"], "payload": command["payload"]}), "STATE_CORRUPT")
                if command["state"] in {"acknowledged", "failed", "superseded"}:
                    return {"command_id": command["command_id"], "state": command["state"], "result": command["result"]}
                principal = policy["principals"].get(command["principal"], {})
                scope = "human" if command["kind"] in {"answer", "accept", "recover"} else "control"
                require(scope in principal.get("scopes", [])
                        and task["repo"] in principal.get("grants", {}).get(self.config.node_id, []), "FORBIDDEN")
                if command["kind"] not in {"answer", "accept"}:
                    require(command["version"] == task["control_version"], "STALE_REQUEST")
                receipt = self.journal.get(command)
                launch = command["kind"] in {"submit", "resume"}
                if launch:
                    if receipt is None:
                        self.authority.require_admission(con)
                    require(task["desired"] == "run" and task["reserved"], "STOPPED")
                # STOP and evidence reconciliation can proceed while execution is unresolved.
                if command["kind"] not in {"stop", "recover"}:
                    earlier = con.execute("""SELECT 1 FROM ato_cluster.commands WHERE task_id=%s AND seq<%s
                        AND state IN ('pending','dispatch_unknown')""", (task["task_id"], command["seq"])).fetchone()
                    require(not earlier, "REQUEST_UNRESOLVED")
                if launch and receipt is None:
                    local = self._local_task(task)
                    self.journal.reserve(command, args["epoch"], local["active_run_id"] if local else None)
            self.journal.record_fence(task["task_id"], args["epoch"], task["control_version"])
            result = self._recover(task, command, receipt) if receipt else None
            if result is None:
                local = self._local_task(task)
                if receipt is None and not launch:
                    self.journal.reserve(command, args["epoch"], local["active_run_id"] if local else None)
                try:
                    result = self._effect(task, command, args)
                except TaskError as exc:
                    if exc.code in {"CLUSTER_UNAVAILABLE", "LEASE_LOST"}:
                        raise
                    # If a launch may have reached Popen, keep the reservation unresolved.
                    entry = self.journal.get(command)
                    current = self._local_task(task)
                    new_run = entry["run_id"] or (current["active_run_id"] if current and current["active_run_id"] != entry["previous_run_id"] else None)
                    if command["kind"] in {"submit", "resume"} and new_run and self.local.get_run(new_run)["phase"] != "settled":
                        raise TaskError("REQUEST_UNRESOLVED") from None
                    result = result_envelope(error=TaskError(exc.code))
                self.journal.finish(command["command_id"], result)
            state = "acknowledged" if result["ok"] else "failed"
            snap = self.snapshot(task)
            if (self._local_task(task) is None and not snap["execution"]["run_id"]
                    and (command["kind"] == "stop" or not result["ok"])):
                # With the host task lock held, no in-flight launcher can cross this absence proof.
                snap.update(status="stopped" if command["kind"] == "stop" else "blocked",
                            execution={"state": "idle", "verified": True, "run_id": None,
                                       "stop_requested": command["kind"] == "stop"})
            with self.authority.tx() as con:
                current = self.authority.fence(con, task["task_id"], args["owner_id"], args["epoch"],
                                               node_id=self.config.node_id)
                latest = self.authority.command(con, command["command_id"], task["task_id"])
                if latest["state"] in {"pending", "dispatch_unknown"}:
                    con.execute("UPDATE ato_cluster.commands SET state=%s,result=%s::jsonb WHERE command_id=%s",
                                (state, packed(result), command["command_id"]))
                else:
                    state, result = latest["state"], latest["result"]
                self.authority.observe(con, current, snap)
            return {"command_id": command["command_id"], "state": state, "result": result}

    def _effect(self, task, command, control):
        kind, payload = command["kind"], command["payload"]
        local_id = task["local_task_id"]
        def prepared(run_id):
            # Worktree preparation may take time. Check live authority again at the actual Popen boundary.
            with self.authority.tx() as con:
                current = self.authority.fence(con, task["task_id"], control["owner_id"], control["epoch"],
                                               node_id=self.config.node_id)
                require(current["desired"] == "run" and current["control_version"] == command["version"], "STOPPED")
                task_material.synchronize(self.local, local_id, self.authority.material(current["task_id"], con),
                                          cluster_standalone=True)
            self.journal.prepared(command["command_id"], run_id)
        if kind == "submit" or (kind == "resume" and self._local_task(task) is None):
            historical = "execution_policy" not in task["frozen"]["preview"]
            norm = self.freeze(task["repo"], task["raw_spec"], historical=historical)
            require(norm.spec_sha256 == task["spec_sha256"] and norm.document == task["frozen"]["document"], "BINDING_CHANGED")
            # Original single-host creation assumes a fresh ID. A recovered cluster ID may
            # have an orphan branch/worktree; never enter its cleanup-on-error path in that case.
            _, exists = worktree.git_run(norm.repository.root, "show-ref", "--verify", "--quiet",
                                         "refs/heads/ato/" + local_id, allowed=(0, 1))
            require(exists == 1 and not os.path.lexists(config.worktrees_dir() / local_id), "BINDING_CHANGED")
            data = executor.submit_normalized(self.local, norm, task_id=local_id,
                        origin=(host_git.CLUSTER_ORIGIN if host_git.enabled(norm.document) else "api", None),
                        child_env=self.config.worker_environment(), on_prepared=prepared,
                        run_kind="resume" if kind == "resume" else "initial",
                        timeout_seconds=payload.get("timeout_seconds") if kind == "resume" else None)
            return result_envelope(data={"local_task_id": local_id, "run_id": data["execution"]["run_id"]})
        if kind == "resume":
            require(self._local_task(task), "NOT_RESUMABLE")
            with self.authority.tx() as con:
                current = self.authority.fence(con, task["task_id"], control["owner_id"], control["epoch"],
                                               node_id=self.config.node_id)
                task_material.synchronize(self.local, local_id, self.authority.material(current["task_id"], con),
                                          cluster_standalone=True)
            data = executor.resume(self.local, local_id, timeout_seconds=payload.get("timeout_seconds"),
                                   child_env=self.config.worker_environment(), on_prepared=prepared, cluster_host=True)
            return result_envelope(data={"local_task_id": local_id, "run_id": data["execution"]["run_id"]})
        if kind == "stop":
            local = self._local_task(task)
            if local:
                executor.request_stop(self.local, local_id)
            else:
                require(not self.snapshot(task)["execution"]["run_id"], "EXECUTION_UNKNOWN")
            return result_envelope(data={"stop_acknowledged": True, "local_task_id": local_id})
        if kind == "recover":
            require(self._local_task(task), "NOT_FOUND")
            with self.authority.tx() as con:
                current = self.authority.fence(con, task["task_id"], control["owner_id"], control["epoch"],
                                               node_id=self.config.node_id)
                require(current["control_version"] == command["version"], "STALE_REQUEST")
                return result_envelope(data={**runtime_recovery.record(
                    self.local, local_id, actor=command["principal"], cluster_host=True, **payload),
                    "task_id": task["task_id"]})
        if kind == "accept":
            evidence = payload.get("evidence")
            with self.authority.tx() as con:
                current = self.authority.fence(con, task["task_id"], control["owner_id"], control["epoch"],
                                               node_id=self.config.node_id)
                task_material.synchronize(self.local, local_id, self.authority.material(current["task_id"], con),
                                          cluster_standalone=True)
                return result_envelope(data=inbox.record_acceptance(
                    self.local, local_id, note_bytes=evidence.encode() if evidence is not None else None))
        require(kind == "answer", "USAGE")
        question = self.local.get_question(payload["question_id"])
        require(question["task_id"] == local_id, "NOT_FOUND")
        answer = inbox.record_answer(self.local, payload["question_id"], payload["answer"])
        return result_envelope(data={**answer, "task_id": task["task_id"], "local_task_id": local_id})

    def reconcile(self, args):
        require(set(args) == {"task_id", "owner_id", "epoch"}, "USAGE")
        require(type(args["epoch"]) is int and args["epoch"] > 0 and isinstance(args["owner_id"], str)
                and 1 <= len(args["owner_id"]) <= 128, "USAGE")
        require_id(args["task_id"], "task")
        with self.journal.lock(args["task_id"]):
            with self.authority.tx() as con:
                self._binding(con)
                task = self.authority.fence(con, args["task_id"], args["owner_id"], args["epoch"], node_id=self.config.node_id)
            self.journal.record_fence(task["task_id"], args["epoch"], task["control_version"])
            local = self._local_task(task)
            if local:
                with self.authority.tx() as con:
                    current = self.authority.fence(con, task["task_id"], args["owner_id"], args["epoch"],
                                                   node_id=self.config.node_id)
                    records = self.authority.material(current["task_id"], con)
                    task_material.synchronize(self.local, local["id"], records, cluster_standalone=True)
                    if current["desired"] != "run":
                        runtime_live.revoke(self.local, local)
                    elif current["reserved"]:
                        runtime_live.grant(self.local, local, records, {
                            "kind": "cluster_task", "epoch": args["epoch"], "node_id": self.config.node_id,
                            "task_id": current["task_id"], "control_version": current["control_version"],
                            "run_id": local["active_run_id"],
                        })
                local = self._local_task(task)
            if (local and local["reason"] == host_git.PENDING and not local["stop_requested"]
                    and task["desired"] == "run" and task["reserved"]):
                self._finalize_git(task, local, args)
            snap = self.snapshot(task)
            if local is None and not snap["execution"]["run_id"]:
                # A pinned journal with no retained task/run establishes pre-dispatch absence.
                snap = {**(task["snapshot"] or snap)}
                if snap["execution"]["state"] != "idle":
                    snap.update(status="blocked",
                                execution={"state": "idle", "verified": True, "run_id": None,
                                           "stop_requested": False})
            with self.authority.tx() as con:
                current = self.authority.fence(con, args["task_id"], args["owner_id"], args["epoch"],
                                               node_id=self.config.node_id)
                self.authority.observe(con, current, snap)
            return {**snap, **EXECUTION_POLICY}

    def _finalize_git(self, task, local, args):
        run_id = local["active_run_id"]
        # Persist a publication intent before any ref write. Admission stays closed
        # across a lost response until this exact run has an idle terminal observation.
        with self.authority.tx() as con:
            current = self.authority.fence(con, task["task_id"], args["owner_id"], args["epoch"],
                                           node_id=self.config.node_id)
            require(current["desired"] == "run" and current["reserved"], "STOPPED")
            if self.authority.material_revision(con, task["task_id"]) > task_material.revision(local["product"]):
                task_material.synchronize(self.local, local["id"], self.authority.material(task["task_id"], con),
                                          cluster_standalone=True)
                return
            require(current["input_publish_run"] in (None, run_id), "LEASE_LOST")
            con.execute("UPDATE ato_cluster.tasks SET input_publish_run=%s WHERE task_id=%s", (run_id, task["task_id"]))

        @contextmanager
        def authority():
            # STOP and lease takeover acquire the same task row lock.
            with self.authority.tx() as con:
                self._binding(con)

                def check():
                    current = self.authority.fence(con, task["task_id"], args["owner_id"], args["epoch"],
                                                   node_id=self.config.node_id)
                    require(current["desired"] == "run" and current["reserved"], "STOPPED")
                    require(current["control_version"] == task["control_version"]
                            and current["input_publish_run"] == run_id, "LEASE_LOST")
                check()
                yield check

        executor._finalize_host_git(self.local, local, local["active_run_id"], authority=authority)

    def evidence(self, args):
        from ato import runtime_usage
        require(set(args) == {"task_id", "operation", "arguments"}, "USAGE")
        require_id(args["task_id"], "task")
        operation, params = args["operation"], args["arguments"]
        require(isinstance(params, dict) and "task_id" not in params, "USAGE")
        from ato.cluster.service import CLUSTER_OPERATIONS
        from ato.task_arguments import validate_arguments
        from ato.workflows.interfaces import evidence_operation
        require(operation in {"status", "diff", "trace", "reviews", "inbox", "artifact", "artifact_read", "evidence"}, "USAGE")
        params = validate_arguments(operation, {**params, "task_id": args["task_id"]}, operations=CLUSTER_OPERATIONS)
        with self.authority.tx() as con:
            self._binding(con)
            task = self.authority.get(args["task_id"], con)
            require(task["node_id"] == self.config.node_id, "NOT_FOUND")
        with self.journal.lock(task["task_id"]):
            if operation == "status":
                return self.snapshot(task, check_history=params.get("check_history", False))
            if operation == "artifact_read":
                return self.artifacts.read(task["task_id"], params["artifact_id"], params.get("offset", 0))
            local = self._local_task(task)
            require(local, "NOT_FOUND")
            local_id = local["id"]
            if operation == "evidence":
                operation, params = evidence_operation(operation, params)
                if operation in runtime_usage.SECTIONS:
                    evidence = runtime_usage.read(self.local, local_id, operation, params)
                    return {"task_id": task["task_id"], **runtime_usage.rebind(evidence, task["task_id"])}
                require(operation == "trace", "TASK_CONTROL_UNSUPPORTED")
            if operation == "artifact":
                return self.artifacts.export(self.local, local, task)
            if operation == "diff":
                return {"task_id": task["task_id"], "base": task["base_commit"],
                        **product.collect_diff(local, include_patch=not params.get("stat", False))}
            if operation == "trace":
                return {"task_id": task["task_id"], **trace(self.local, local_id, params)}
            if operation == "reviews":
                return {**joint_review.reviews(self.local, local_id, **{k: v for k, v in params.items() if k != "task_id"}),
                        "task_id": task["task_id"]}
            rows = self.local.list_questions(local_id, state="open")
            cursor, limit = params.get("cursor", 0), params.get("limit", 20)
            selected = rows[cursor:cursor + limit]
            return {"requests": [{"request_id": r["id"], "task_id": task["task_id"],
                                  **{k: r[k] for k in ("kind", "question", "reason", "continuation", "created_at")}}
                                 for r in selected], "count": len(rows),
                    "next_cursor": cursor + limit if cursor + limit < len(rows) else None}

    def call(self, message):
        try:
            require(isinstance(message, dict) and set(message) == {"protocol", "cluster_id", "node_id", "operation", "arguments"}, "USAGE")
            require(type(message["protocol"]) is int and message["protocol"] == PROTOCOL_VERSION, "UNSUPPORTED_VERSION")
            require(message["cluster_id"] == self.config.cluster_id and message["node_id"] == self.config.node_id, "NODE_IDENTITY_MISMATCH")
            operation, args = message["operation"], message["arguments"]
            require(isinstance(args, dict), "USAGE")
            if operation.startswith("workflow_"):
                from ato.cluster.workflow_node import call
                data = call(self, operation, args)
            elif operation in {"health", "validate"}:
                with self.authority.tx() as con:
                    self._binding(con)
                if operation == "health":
                    require(not args, "USAGE")
                    data = {"ready": True, "capabilities": self.capabilities()}
                else:
                    require(set(args) == {"repo", "spec"}, "USAGE")
                    norm = self.freeze(args["repo"], args["spec"], preview=True)
                    data = {"document": norm.document, "spec_sha256": norm.spec_sha256,
                            "preview": {**norm.preview(), "repo": args["repo"], "execution_node_id": self.config.node_id,
                                        "worker_kind": norm.document["worker_contract"]["agent"]["kind"],
                                        "sandbox": norm.document["worker_contract"]["sandbox"]}}
            elif operation == "apply":
                data = self.apply(args)
            elif operation == "reconcile":
                data = self.reconcile(args)
            elif operation == "evidence":
                data = self.evidence(args)
            else:
                raise TaskError("NOT_FOUND")
            require(len(canonical_json(data)) <= 7 * 1024 * 1024, "BODY_TOO_LARGE")
            result = result_envelope(data=data)
        except TaskError as exc:
            result = result_envelope(error=TaskError(exc.code))
        except Exception:
            result = result_envelope(error=TaskError("INTERNAL_ERROR"))
        return {**result, "protocol": PROTOCOL_VERSION, "cluster_id": self.config.cluster_id, "node_id": self.config.node_id}
