"""Unified single-layer Task execution engine (run, checks, review, stop, resume, recheck, cleanup)."""
from __future__ import annotations

import json
import os
from pathlib import Path
import signal
import threading
import subprocess
import sys
import time

from ato import (
    codex_notify, config, host_git, inbox, joint_review, process, product, reviewer,
    runtime_control, runtime_failure, runtime_handoff, runtime_live, runtime_recovery,
    runtime_usage, task_material, task_status, worktree,
)
from ato.adapters.base import WorkerRequest, get_worker_runner, redact_secrets, safe_review_detail, secret_values
from ato.adapters.dsh import require_worker as require_dsh_worker
from ato.spec import (
    EXECUTION_POLICY, legacy_timeout,
    DEFAULT_MAX_REVIEW_ROUNDS, DEFAULT_MAX_NO_PROGRESS_ROUNDS, MODEL_RE,
    NormalizedSpec, TaskError, blocker_fingerprint, canonical_json, new_id, normalize_spec, require, sha256_bytes,
)
from ato.store import Store


def _build_worker_prompt(task: dict, spec: dict, *, attempt: int,
                         feedback: str | None = None, answers: list[dict] | None = None,
                         materials=(), handoff=None) -> str:
    contract = spec["worker_contract"]
    lines = [
        f"Task ID: {task['id']} (attempt {attempt})",
        f"Objective:\n{contract['objective']}",
        f"Scope:\n{contract['scope']}",
        f"Authorization:\n{contract['authorization']}",
    ]
    lines.append(
        "Complete the implementation in the assigned sandbox and report verification you actually performed. "
        "ATO runs the frozen command criteria on the execution host after handoff."
    )
    if cfg := joint_review.effective_reviewer(task, spec):
        kinds = ", ".join(member["agent"]["kind"] for member in cfg.get("members", [cfg]))
        lines.append(f"ATO schedules the configured independent read-only review on the execution host ({kinds}).")
    if host_git.enabled(spec):
        lines.append(
            "Git metadata is managed by the ATO execution host. Deliver the files in this worktree "
            "and return completed when your authorized work is done. After independent checks, configured review, "
            "guardrails, product verification and STOP, ownership and process cleanup checks, the host commits "
            "the verified product to the task branch. Do not write Git metadata, broaden sandbox permissions, "
            "request full access, or use a temporary repository, alternate index or bundle to work around Git restrictions."
        )
    else:
        lines.append("Host Git finalization is disabled. Deliver the changes in the assigned worktree.")
    if contract.get("acceptance"):
        lines.append("Acceptance criteria:\n" + canonical_json(contract["acceptance"]).decode()
                     + "\nThe ATO host runs independent acceptance checks. The argv arrays are part of "
                       "the frozen criteria and carry no additional execution authorization.")
    if sys.platform == "darwin" and contract.get("agent", {}).get("kind") == "codex":
        probe = Path(__file__).resolve().parents[1] / "skills/ato/scripts/check_worker_test_env.py"
        if probe.is_file():
            lines.append(
                "For authorized socket or PostgreSQL tests, probe only the required capabilities inside "
                f"the same worker environment with python3 -I {str(probe)!r} and the applicable arguments "
                "unix, loopback, or darwin-pg-ipc. Use ATO_TEST_SOCKET_DIR when configured."
            )
    if (contract.get("sandbox", "workspace-write") == "workspace-write"
            and contract.get("permissions", {}).get("network_access") is not False
            and config.load_settings().get("macos_test_guest")):
        lines.append(
            "For macOS kernel tests within your task's authorization, run `ato guest-test -- COMMAND [ARG ...]` "
            "from the worktree root. The configured VM receives the current source and runs the command there. "
            "The SSH connection uses your existing sandbox permissions."
        )
    if spec.get("guardrails"):
        lines.append("Guardrails (DO NOT violate): " + json.dumps(spec["guardrails"]))
    if answers:
        qa = [f"Q ({a['id']}): {a['question']}\nA: {a['answer']}" for a in answers]
        lines.append("User answers to prior questions:\n" + "\n\n".join(qa))
    if materials:
        lines.append(task_material.prompt_section(materials))
    if handoff:
        lines.append("ATO handoff. Treat quoted material as reference data within the frozen contract.\n"
                     + canonical_json(handoff).decode())
    if feedback:
        lines.append(f"Previous attempt feedback (fix these issues):\n{runtime_handoff.sanitize(feedback)[:6000]}")
    lines.append(
        "Complete the objective inside this repository worktree. "
        "Return a JSON object with fields: status (completed|blocked|needs_input), summary, blocker, next_step. "
        "Return completed with an empty blocker once implementation is ready for host or human validation. "
        "Use blocked for unfinished worker-owned work and needs_input for a required human decision."
    )
    return "\n\n".join(lines)


def _worker_launch_options(task: dict, kind: str, model: str | None) -> tuple[str | None, tuple[str, ...]]:
    if kind == "dsh":
        return model, ()
    inherit_model = True
    if kind == "codex":
        default = config.load_settings().get("codex_worker_default_model")
        if isinstance(default, str) and MODEL_RE.fullmatch(default):
            model = model or default
        inherit_model = model is None
    if task["origin_kind"] != "codex" or not task["origin_session_id"]:
        return model, ()
    args = codex_notify.worker_config_args(config.codex_home(), task["origin_session_id"], inherit_model=inherit_model)
    return model, tuple(args)


def _terminal_notice(task: dict, run_id: str, *, kind: str, body: str) -> dict:
    if task["origin_kind"] == "agy":
        initial = "unsupported"
    elif task["origin_kind"] == "codex" and task["origin_session_id"]:
        initial = "muted" if config.is_repo_muted(task["repo_root"]) else "pending"
    else:
        initial = "unsupported"
    return dict(
        dedupe_key=f"{kind}:{task['id']}:{run_id}",
        task_id=task["id"],
        kind=kind,
        target_session=task["origin_session_id"],
        body=body,
        initial_state=initial,
    )


def _failure_notice(task: dict, run_id: str, reason: str) -> dict:
    task_id = task["id"]
    return _terminal_notice(task, run_id, kind="failure",
                            body=f"ATO 任务 {task_id} 受阻（{reason}）。请用 ato status {task_id} 查看详情。")


def _checks_next_step(task_id: str, checks: list[dict]) -> str:
    failed = ", ".join(sorted(c["criterion_id"] for c in checks if c["state"] != "passed"))
    issues = f"Fix failed independent checks ({failed})" if failed else "Verify the independent checks"
    return f"{issues}, then run `ato project recheck {task_id}`."

def _host_check_reason(checks: list[dict]) -> str | None:
    return next((c["diagnostic"]["code"] for c in checks
                 if c.get("diagnostic") and c["diagnostic"]["code"] in product.HOST_CHECK_ERRORS), None)


def _host_check_next_step(task_id: str, reason: str) -> str:
    issue = ("Restore the frozen command's executable on the execution host"
             if reason == "HOST_CHECK_EXECUTABLE_UNAVAILABLE"
             else "Resolve the reported execution-host restriction within the frozen authorization")
    return f"{issue}. Inspect status with check history for {task_id} before recheck or resume."




def _guardrail_diff(task: dict, spec: dict) -> tuple[dict, list]:
    diff = product.collect_diff(task)
    return diff, product.check_guardrails(task, spec, diff=diff)


def _check_product(store: Store, task: dict, spec: dict, run_id: str, diff: dict, *,
                   attempt: int, stop_check, on_child, expected_product_id=None,
                   **check_options) -> tuple[list[dict], bool, dict, str | None]:
    if stop_check():
        raise TaskError("STOPPED", task["id"])
    bound_product = product.product_id(task)
    require(expected_product_id is None or bound_product == expected_product_id, "PRODUCT_CHANGED", task["id"])
    store.append_event(task["id"], "host_checks_started", {
        "execution_location": "execution_host", "attempt": attempt, "product_id": bound_product,
        "criteria": [c["id"] for c in spec["worker_contract"]["acceptance"] if c["kind"] == "command"],
    }, run_id=run_id)
    with runtime_failure.verification_dispatch(store, task["id"], run_id, "host_checks"):
        rows, passed = product.run_checks(task, spec, stop_check=stop_check, on_child=on_child,
                                          initial_product_id=bound_product, **check_options)
    if stop_check():
        raise TaskError("STOPPED", task["id"])
    snapshot_id = product.product_id(task)
    snapshot_error = None
    if snapshot_id != bound_product:
        diff, violations = _guardrail_diff(task, spec)
        if violations:
            store.append_event(task["id"], "guardrail_violation", {"attempt": attempt, "violations": violations},
                               run_id=run_id)
            snapshot_error = "GUARDRAIL_VIOLATION"
        else:
            snapshot_error = "PRODUCT_CHANGED"
    elif any(row["product_id"] != bound_product for row in rows):
        snapshot_error = "PRODUCT_CHANGED"
    passed = passed and snapshot_error is None
    store.save_checks(task["id"], run_id, rows, attempt=attempt, passed=passed, base_commit=task["base_commit"])
    return rows, passed, product.build_product(task, rows, diff_data=diff, snapshot_id=snapshot_id), snapshot_error


def _changed_check_next_step(task_id: str, reason: str) -> str:
    if reason == "GUARDRAIL_VIOLATION":
        return f"Inspect violations with `ato project diff {task_id} --stat`."
    return f"Ensure independent checks leave the worktree unchanged, then run `ato project recheck {task_id}`."


def _is_run_live(run: dict | None) -> bool:
    if not run or run["phase"] == "settled":
        return False
    if run["pid"] and run["pid_identity"]:
        return process.disposition(run["pid"], run["pid_identity"]) == "live"
    return False


def _ensure_idle(store: Store, task: dict) -> None:
    if task["active_run_id"]:
        run = store.get_run(task["active_run_id"])
        require(run["phase"] != "launching" and not _is_run_live(run), "BUSY", task["id"])
        require(not run["child_pid"] or process.disposition(run["child_pid"], run["child_pid_identity"])
                in {"absent", "reused"}, "CLEANUP_BLOCKED", task["id"])
    with store.tx(write=False) as con:
        require(runtime_failure.pending(con, task["id"]) is None, "EXECUTION_UNKNOWN", task["id"])
        require(not runtime_live.unknown(con, task["id"]), "INPUT_DELIVERY_UNKNOWN", task["id"])
    pending = store.acpx_review(task["id"], unresolved=True)
    if pending:
        from ato.adapters.acpx import recovery_blocker
        raise TaskError(recovery_blocker(pending), task["id"])


def _run_timeout(task: dict, run: dict | None = None) -> dict:
    """Resolve old nullable rows without guessing the source of a frozen default."""
    run = run or {}
    if run.get("kind") == "host_finalize":
        return {"timeout_seconds": None, "timeout_source": "not_applicable"}
    seconds = run.get("timeout_seconds")
    if seconds is None:
        seconds = task["spec"]["worker_contract"].get("timeout_seconds")
    return {
        "timeout_seconds": seconds,
        "timeout_source": run.get("timeout_source") or ((task.get("spec_timeout_source") or "legacy") if seconds is not None else None),
    }


def execution_policy(task, run=None, owner=None):
    legacy = _run_timeout(task, run)
    return {**EXECUTION_POLICY, **legacy, "legacy_timeout_seconds": legacy["timeout_seconds"],
            "owner_execution_policy": ((owner or {}).get("execution_policy", "legacy_or_unknown")
                                       if run and run["phase"] == "running" else None)}


def _repeated_worker_timeout(task_id: str, runs: list[dict]) -> dict | None:
    streak = []
    for run in reversed(runs):
        if run["kind"] == "recheck" or run["phase"] != "settled":
            continue
        if (run["kind"] not in ("initial", "resume") or not run["worker_timed_out"]
                or run["outcome"] != "blocked" or run["error_code"] != "TIMEOUT"
                or run["timeout_seconds"] is None
                or (streak and run["timeout_seconds"] != streak[0]["timeout_seconds"])):
            break
        streak.append(run)
    if len(streak) < 2:
        return None
    seconds = streak[0]["timeout_seconds"]
    return {
        "count": len(streak),
        "timeout_seconds": seconds,
        "timeout_source": streak[0]["timeout_source"],
        "timeout_sources": list(dict.fromkeys(r["timeout_source"] for r in reversed(streak))),
        "first_run_id": streak[-1]["id"],
        "last_run_id": streak[0]["id"],
        "next_step": f"Inspect the historical timeout evidence before using `ato resume {task_id}`.",
    }


def _record_review_result(store, task, cfg, run_id, round_num, product_id, result, *, session_id):
    task_id = task["id"]
    if not result.ok or result.verdict is None:
        if result.detail or result.code == "INVALID_PROTOCOL":
            detail = safe_review_detail(ValueError(result.detail), secret_values())
        else:
            detail = f"Reviewer failed with {result.code} on the execution host. Inspect the review trace."
        detail = joint_review.public(detail, task)
        event = {"code": result.code, "detail": detail, "execution_location": "execution_host"}
        if result.code == "AUTH_BLOCKED" and result.metadata.get("auth_witness"):
            event["auth_witness"] = result.metadata["auth_witness"]
        store.append_event(task_id, "review_failed", event, run_id=run_id)
        return detail
    if not joint_review.is_panel(cfg):
        store.add_review(task_id, run_id, round_num, cfg["agent"]["kind"], result.verdict, session_id=session_id,
                         product_id=product_id, reviewer_sha256=joint_review.digest(cfg))
    store.append_event(task_id, "review_finished", {"round": round_num, "verdict": result.verdict["verdict"]}, run_id=run_id)
    return None


def _review_product(store, task, spec, run_id, *, product_id, round_num, **options):
    store.append_event(task["id"], "host_review_started", {
        "execution_location": "execution_host", "round": round_num, "product_id": product_id,
        "reviewers": reviewer.host_review_preflight(joint_review.effective_reviewer(task, spec)),
    }, run_id=run_id)
    return reviewer.run_review_turn(task, spec, run_id, store=store, product_id=product_id,
                                    round_num=round_num, **options)


def submit(store: Store, repo: str | Path, spec_file: str | Path, *,
           foreground: bool = False, worker_runner=None, reviewer_runner=None) -> dict:
    norm = normalize_spec(repo, spec_file)
    return submit_normalized(store, norm, foreground=foreground,
                             worker_runner=worker_runner, reviewer_runner=reviewer_runner)


def submit_normalized(store: Store, norm: NormalizedSpec, *, foreground: bool = False,
                      worker_runner=None, reviewer_runner=None,
                      origin: tuple[str, str | None] | None = None,
                      task_id: str | None = None, child_env: dict[str, str] | None = None,
                      on_prepared=None, run_kind: str = "initial", timeout_seconds: int | None = None) -> dict:
    # A cluster task may have been stopped before it ever acquired a local worktree.
    # Its first local preparation can still belong to a new logical resume attempt.
    require(run_kind in {"initial", "resume"}, "USAGE")
    if timeout_seconds is not None:
        require(run_kind == "resume", "USAGE")
        legacy_timeout(timeout_seconds, "USAGE")
    require_dsh_worker(norm.document["worker_contract"], env=child_env)
    task_id = task_id or new_id("task")
    origin_kind, origin_session = origin if origin is not None else config.detect_submission_origin()
    if origin_kind == "codex" and origin_session:
        try:
            codex_notify.session_path(config.codex_home(), origin_session)
        except ValueError:
            origin_session = None

    with runtime_control.admission(store):
        wt_path, branch = worktree.create_worktree(
            norm.repository.root, task_id, norm.document["base_ref"],
            shared_env_links=norm.document["worktree"]["shared_env_links"],
        )
        store.create_task(
            task_id=task_id,
            repo_root=norm.repository.root,
            repo_key=norm.repository.key,
            base_commit=norm.document["base_ref"],
            branch=branch,
            worktree_path=wt_path,
            spec_doc=norm.document,
            spec_sha256=norm.spec_sha256,
            spec_timeout_source=norm.timeout_source,
            reviewer_sources=norm.reviewer_member_timeout_sources,
            origin_kind=origin_kind,
            origin_session_id=origin_session,
        )
        timeout = norm.legacy_worker_timeout()
        if timeout_seconds is not None:
            timeout = {"timeout_seconds": timeout_seconds, "timeout_source": "resume_override"}
        run = store.create_run(task_id, run_kind, **timeout)
        store.append_event(task_id, "task_submitted" if run_kind == "initial" else "task_resumed",
                           {"origin": origin_kind, "run_id": run["id"], **EXECUTION_POLICY, **timeout,
                            **({"initial_preparation": True} if run_kind == "resume" else {})},
                           run_id=run["id"])

        if on_prepared is not None:
            on_prepared(run["id"])
    if foreground:
        execute_run(store, task_id, run["id"], worker_runner=worker_runner, reviewer_runner=reviewer_runner)
        return task_status_view(store, task_id)

    if child_env is None:
        _spawn_background_run(store, task_id, run["id"])
    else:
        _spawn_background_run(store, task_id, run["id"], child_env=child_env)
    return task_status_view(store, task_id)


def _spawn_background_run(store: Store, task_id: str, run_id: str, *, child_env: dict[str, str] | None = None) -> None:
    env = {
        k: v for k, v in (os.environ if child_env is None else child_env).items()
        if k not in ("CODEX_THREAD_ID", "ATO_SUBMISSION_KIND", "ANTIGRAVITY_CONVERSATION_ID", "ATO_ACTOR_FILE")
    }
    env["ATO_HOME"] = str(config.ato_home())
    env["CODEX_HOME"] = str(config.codex_home())
    log_dir = config.ensure_private_dir(config.runtime_dir() / task_id / run_id)
    log_file = (log_dir / "runner.log").open("ab")
    try:
        proc = subprocess.Popen(
            [sys.executable, "-m", "ato.executor", "_run", task_id, run_id, str(store.db_file)],
            stdin=subprocess.DEVNULL, stdout=log_file, stderr=subprocess.STDOUT,
            env=env, start_new_session=True, close_fds=True,
        )
        birth = process.identity(proc.pid)
        if birth is not None:
            store.mark_run_running(task_id, run_id, proc.pid, birth)
    except OSError:
        store.update_run(run_id, phase="settled", outcome="failed", error_code="LAUNCH_FAILED", settled_at=time.time())
        store.update_task(task_id, status="blocked", reason="LAUNCH_FAILED")
        raise TaskError("LAUNCH_FAILED", task_id) from None
    finally:
        log_file.close()


def execute_run(store: Store, task_id: str, run_id: str, *,
                worker_runner=None, reviewer_runner=None,
                external_stop_check=None, verification_only=False, lineage=None) -> dict:
    """Drive one Run synchronously: worker -> checks -> guardrails -> reviewer -> settle."""
    stopped = False

    def handle_term(signum, frame):
        nonlocal stopped
        stopped = True

    def stop_requested() -> bool:
        current = store.get_task(task_id)
        return (stopped or current["stop_requested"] or current["active_run_id"] != run_id
                or bool(external_stop_check and external_stop_check()))

    def on_child(pid, birth):
        store.update_run(run_id, child_pid=pid, child_pid_identity=birth)

    old_handler = None
    if threading.current_thread() is threading.main_thread():
        old_handler = signal.signal(signal.SIGTERM, handle_term)
    try:
        pid = os.getpid()
        if not store.claim_run_execution(task_id, run_id, pid, process.identity(pid)):
            return store.get_task(task_id)
        return _execute_claimed_run(store, task_id, run_id, stop_requested=stop_requested,
                                    on_child=on_child, worker_runner=worker_runner, reviewer_runner=reviewer_runner,
                                    verification_only=verification_only, lineage=lineage)
    finally:
        if old_handler is not None:
            signal.signal(signal.SIGTERM, old_handler)


def _execute_claimed_run(store: Store, task_id: str, run_id: str, *, stop_requested,
                         on_child, worker_runner=None, reviewer_runner=None,
                         verification_only=False, lineage=None) -> dict:
    started = time.monotonic()
    on_activity = runtime_control.activity_recorder(task_id, run_id)
    task = store.get_task(task_id)
    run = store.get_run(run_id)
    spec = task["spec"]
    contract = spec["worker_contract"]
    active_reviewer = joint_review.effective_reviewer(task, spec)
    uses_acpx = joint_review.uses_acpx(active_reviewer)
    worker_cfg = contract.get("agent") or {"kind": "codex"}
    worker_kind = worker_cfg["kind"]
    runtime = worker_cfg.get("transport", "batch")
    model, controller_args = _worker_launch_options(task, worker_kind, worker_cfg.get("model") or contract.get("model"))
    max_attempts = contract.get("max_attempts", 3)
    answers = store.list_questions(task_id, state="answered")
    runner = worker_runner or get_worker_runner(worker_kind)

    feedback: str | None = None
    previous_failure = runtime_failure.latest_failure(store, task_id)
    turn = 0
    execution_failures = verification_failures = review_rework_rounds = transport_failures = 0
    review_session: str | None = None
    review_kind: str | None = None
    review_round = 0
    max_review_rounds = (active_reviewer or {}).get("max_review_rounds", DEFAULT_MAX_REVIEW_ROUNDS)
    max_no_progress = contract.get("max_no_progress_rounds", DEFAULT_MAX_NO_PROGRESS_ROUNDS)
    no_progress_streak = 0
    progress_made = True
    repeated_kind = None
    repeated_items: list = []
    prev_failure_signature = None
    prev_blocker_fp = None
    prev_blocker_keys: set = set()
    previous_findings: list[dict] = []
    category = "implement"
    prod = task.get("product")
    wt = Path(task["worktree_path"]).resolve()
    ignored = worktree.shared_links_for(task)

    phase = None
    step = "worker"

    def stage(*, state="running", stage_id=None, step_id=None) -> dict:
        sid = stage_id or phase or category
        step_id = step_id or step
        return {
            "stage_id": sid, "category": category, "turn": turn,
            "execution_location": "worker" if step_id == "worker" else "execution_host",
            "attempts": turn, "max_attempts": max_attempts,
            "execution_failures": execution_failures, "max_execution_failures": max_attempts,
            "verification_failures": verification_failures,
            "review_rework_rounds": review_rework_rounds, "max_review_rounds": max_review_rounds,
            "no_progress_streak": no_progress_streak, "max_no_progress": max_no_progress,
            "progress_made": progress_made, "repeated_kind": repeated_kind,
            "repeated_items": repeated_items,
            "elapsed_seconds": round(time.monotonic() - started, 3),
            "remaining_stage_ids": [],
            "steps": [{"stage_id": sid, "step_id": step_id, "state": state, "attempts": turn}],
        }

    def settle_blocked(reason, next_step, *, outcome="blocked", incident=None) -> dict:
        if stop_requested() or not store.settle_owned_run(
            task_id, run_id, reason=reason, product=prod, next_step=next_step, stage=stage(state="blocked"),
            outcome=outcome,
            notice={**_failure_notice(task, run_id, reason),
                    **({"dedupe_key": f"failure:{task_id}:{incident}"} if incident else {})},
        ):
            store.settle_panel_stop(task_id, run_id, stage(state="stopped"))
        return store.get_task(task_id)

    def reset_progress() -> None:
        nonlocal no_progress_streak, progress_made, repeated_kind, repeated_items, prev_failure_signature
        no_progress_streak = 0
        progress_made = True
        repeated_kind = None
        repeated_items = []
        prev_failure_signature = None

    def failure_progress(kind, details, items) -> None:
        nonlocal prev_failure_signature, no_progress_streak, progress_made, repeated_kind, repeated_items
        signature = (kind, worktree.tree_fingerprint(wt, ignored=ignored), canonical_json(details))
        no_progress_streak = no_progress_streak + 1 if signature == prev_failure_signature else 0
        prev_failure_signature = signature
        progress_made = no_progress_streak == 0
        repeated_kind = kind if no_progress_streak else None
        repeated_items = items if no_progress_streak else []

    def phase_passed(kind) -> None:
        # A successful worker must not clear a repeated host-check or review failure.
        if prev_failure_signature is not None and prev_failure_signature[0] == kind:
            reset_progress()

    def repeated_pause() -> dict | None:
        nonlocal category, feedback
        if not no_progress_streak:
            return None
        warning = (f"Repeated issue ({repeated_kind}, no-progress streak {no_progress_streak}/{max_no_progress}): "
                   + json.dumps(repeated_items, ensure_ascii=False)
                   + ". Resolve these issues with a substantive change before retrying.")
        feedback = (feedback or "") + "\nWARNING: " + warning
        if no_progress_streak < max_no_progress:
            return None
        category = "repeated_no_progress"
        store.append_event(task_id, "repeated_no_progress",
                           {"kind": repeated_kind, "streak": no_progress_streak, "items": repeated_items},
                           run_id=run_id)
        return settle_blocked("REPEATED_NO_PROGRESS", warning)

    try:
        input_snapshot, materials = task_material.freeze(store, task_id, run_id)
        while True:
            if stop_requested():
                raise TaskError("STOPPED", task_id)
            turn += 1
            phase, step = None, "worker"
            task = store.get_task(task_id)
            active_reviewer = joint_review.effective_reviewer(task, spec)
            max_review_rounds = (active_reviewer or {}).get("max_review_rounds", DEFAULT_MAX_REVIEW_ROUNDS)
            store.update_task(task_id, stage=stage())
            rt = config.ensure_private_dir(config.runtime_dir() / task_id / run_id / f"attempt-{turn}")
            handoff = runtime_handoff.build(
                store, task, run, input_snapshot, turn, lineage=lineage, candidate=prod,
                prior_failure=previous_failure,
                model_feedback=feedback if category == "review_rework" else None,
            ) if run["kind"] == "resume" or turn > 1 else None
            if handoff and not verification_only:
                store.append_event(task_id, "worker_handoff", {
                    **{key: handoff[key] for key in ("at", "source", "facts_sha256", "facts")},
                    "model_feedback_sha256": (handoff.get("model_feedback") or {}).get("sha256"),
                }, run_id=run_id)
            native_delivery = (runtime_live.Delivery(store, task, run_id, turn, input_snapshot,
                bound=task["origin_kind"] in {"child_task", host_git.CLUSTER_ORIGIN}
                    or (store.db_file.parent / "cluster-node" / "node-journal.db").is_file())
                if runtime == "app_server" and not verification_only else None)
            req = WorkerRequest(
                task_id=task_id, kind=worker_kind, worktree=wt, runtime_dir=rt,
                prompt=_build_worker_prompt(task, spec, attempt=turn, feedback=feedback, answers=answers,
                                            materials=() if verification_only else materials, handoff=handoff),
                sandbox=contract.get("sandbox", "workspace-write"), model=model,
                permissions=contract.get("permissions"), controller_args=controller_args,
                stop_check=stop_requested, on_child=on_child, on_activity=on_activity,
                transport=runtime, live_input=native_delivery.next if native_delivery else None,
                runtime_event=native_delivery.event if native_delivery else None,
                usage_sample=lambda item, attempt=turn: runtime_usage.record(
                    store, task_id, run_id, attempt, worker_kind, (item,)) if not verification_only else None,
            )
            if stop_requested():
                raise TaskError("STOPPED", task_id)
            store.append_event(task_id, "worker_started", {
                "attempt": turn, "kind": worker_kind, "implementation_handoff": 1,
            }, run_id=run_id)
            if not verification_only:
                task_material.offer(store, task_id, run_id, input_snapshot, turn, recipient="worker", prompt=req.prompt)
            if not verification_only:
                store.append_event(task_id, "worker_dispatch_open",
                                   {"attempt": turn, "execution": "unknown", "side_effects": "unknown"},
                                   run_id=run_id, durable=True)
                if stop_requested():
                    store.append_event(task_id, "worker_dispatch_resolved",
                                       {"attempt": turn, "phase": "stopped_before_adapter"}, run_id=run_id, durable=True)
                    raise TaskError("STOPPED", task_id)
            wres = runner(req)
            failure = runtime_failure.classify(worker_kind, runtime, wres)
            # The injected implementation runner can return an ordinary implementation failure.
            # Production adapters never infer this from provider stderr or model prose.
            if (worker_runner is not None and not wres.metadata and not wres.raw_exit and (
                    wres.status == "failed" and wres.blocker not in {"INVALID_PROTOCOL", "PROCESS_ERROR"}
                    or wres.status == "blocked" and wres.blocker in {"", "WORKER_BLOCKED"})):
                failure = None
            transport_failures = transport_failures + 1 if failure else 0
            retry_delay = runtime_failure.delay_for(failure, transport_failures, max_attempts) if failure else None
            if not verification_only:
                previous_failure = ({**failure.evidence(turn, retry_delay), "consecutive_failures": transport_failures,
                                     "max_attempts": max_attempts} if failure else None)
                store.append_event(task_id, "worker_failure_evidence" if failure else "worker_dispatch_resolved",
                                   previous_failure if failure else {"attempt": turn}, run_id=run_id, durable=True)
            receipt = {"attempt": turn, "status": wres.status}
            dsh_reported_result = worker_kind == "dsh" and "result" in wres.metadata
            if worker_kind == "dsh":
                receipt.update(wres.metadata)
                receipt["exit_code"] = wres.raw_exit
                if wres.status == "failed":
                    receipt["worker_code"] = wres.blocker
            failure_code = wres.metadata.get("failure_code")
            if wres.blocker in {"INVALID_PROTOCOL", "PROCESS_ERROR"} or (
                    worker_kind == "dsh" and str(wres.blocker).startswith("DSH_") and wres.status == "failed"):
                failure_code = failure_code or wres.blocker
            if failure_code:
                receipt["failure_code"] = failure_code
            if wres.status == "blocked" and wres.metadata.get("reported_result") and wres.blocker:
                receipt["reported_blocker"] = redact_secrets(wres.blocker, secret_values())
            if wres.blocker == "AUTH_BLOCKED" and wres.metadata.get("auth_witness"):
                receipt.update(code="AUTH_BLOCKED", auth_witness=wres.metadata["auth_witness"])
            store.append_event(task_id, "worker_finished", receipt, run_id=run_id)

            steer_unknown = False
            if runtime == "app_server":
                with store.tx(write=False) as con:
                    steer_unknown = runtime_live.unknown(con, task_id)
            if steer_unknown and not stop_requested():
                return settle_blocked("INPUT_DELIVERY_UNKNOWN", "Reconcile the unacknowledged input before resuming.")
            if stop_requested() or (wres.blocker == "STOPPED" and not dsh_reported_result):
                raise TaskError("STOPPED", task_id)
            if failure and retry_delay is not None:
                category = "execution_failure"
                store.update_task(task_id, stage=stage(state="backoff"))
                if not runtime_failure.wait(retry_delay, stop_requested):
                    raise TaskError("STOPPED", task_id)
                continue
            if failure:
                category = "execution_failure"
                reason = wres.blocker if wres.blocker in {
                    "AUTH_BLOCKED", "EXECUTABLE_UNAVAILABLE", "SANDBOX_UNAVAILABLE", "UNSUPPORTED_CAPABILITY",
                    "PROVIDER_UNAVAILABLE", "CODEX_APP_UNSUPPORTED",
                } else ("EXECUTION_UNKNOWN" if failure.execution == "unknown" else failure.code)
                guidance = ("Reconcile the prior request and any external effects before attempting more work."
                            if failure.execution == "unknown" else runtime_handoff.sanitize(wres.next_step or wres.summary))
                return settle_blocked(reason, guidance, incident=previous_failure["fingerprint"])
            if wres.status == "needs_input":
                q = inbox.ask_question(
                    store, task_id, kind="clarification",
                    question=joint_review.public(wres.summary, task),
                    reason=joint_review.public(wres.blocker, task) or "Worker requested user input",
                )
                store.update_run(run_id, phase="settled", outcome="needs_input", settled_at=time.time())
                store.update_task(
                    task_id, status="waiting_input", reason="NEEDS_INPUT",
                    next_step=f"Answer {q['id']} via `ato answer {q['id']} --answer ...` then `ato resume {task_id}`",
                    stage=stage(state="waiting"),
                )
                return store.get_task(task_id)
            if wres.status == "blocked":
                reason = wres.blocker or "WORKER_BLOCKED"
                if wres.metadata.get("reported_result") or dsh_reported_result:
                    reason = "WORKER_BLOCKED"
                if reason == "AUTH_BLOCKED" and not receipt.get("auth_witness"):
                    reason = "AUTH_EVIDENCE_UNKNOWN"
                return settle_blocked(reason, wres.next_step or wres.summary)
            if wres.status == "failed":
                execution_failures += 1
                category = "execution_failure"
                feedback = f"Worker failed: {wres.summary}\n{wres.blocker}"
                failure_progress("execution_failure", [wres.blocker, " ".join(wres.summary.split())],
                                 [{"blocker": wres.blocker, "summary": wres.summary}])
                paused = repeated_pause()
                if paused is not None:
                    return paused
                if execution_failures >= max_attempts:
                    return settle_blocked(failure_code or "WORKER_FAILED", wres.summary, outcome="failed")
                store.update_task(task_id, stage=stage())
                continue
            if wres.status != "completed" or wres.blocker:
                return settle_blocked("WORKER_FAILED", "A completed handoff requires an empty worker blocker.",
                                      outcome="failed")
            if store.get_run(run_id)["child_pid"] is not None:
                return settle_blocked("CLEANUP_BLOCKED", f"Use ato stop {task_id} to verify worker cleanup.")
            store.append_event(task_id, "implementation_handoff", {"attempt": turn}, run_id=run_id)
            phase_passed("execution_failure")

            # Worker completion is only a claim; guardrails and host checks remain independent.
            task = store.get_task(task_id)
            phase, step = "verify", "checks"
            store.update_task(task_id, stage=stage())
            diff_data, violations = _guardrail_diff(task, spec)
            if violations:
                verification_failures += 1
                category = "verification_repair"
                feedback = "Guardrail violations detected: " + json.dumps(violations)
                store.append_event(task_id, "guardrail_violation", {"attempt": turn, "violations": violations}, run_id=run_id)
                failure_progress("guardrail", sorted(violations, key=canonical_json), violations)
                paused = repeated_pause()
                if paused is not None:
                    return paused
                if verification_failures >= max_attempts:
                    return settle_blocked("GUARDRAIL_VIOLATION",
                                          f"Inspect violations with `ato project diff {task_id} --stat`")
                phase, step = None, "worker"
                store.update_task(task_id, stage=stage())
                continue
            phase_passed("guardrail")

            check_rows, checks_passed, prod, snapshot_error = _check_product(
                store, task, spec, run_id, diff_data, attempt=turn, stop_check=stop_requested,
                on_child=on_child, on_activity=on_activity)
            if snapshot_error:
                return settle_blocked(snapshot_error, _changed_check_next_step(task_id, snapshot_error))
            if not checks_passed:
                if reason := _host_check_reason(check_rows):
                    return settle_blocked(reason, _host_check_next_step(task_id, reason))
                verification_failures += 1
                category = "verification_repair"
                failed = [c for c in check_rows if c["state"] != "passed"]
                failed_ids = sorted(c["criterion_id"] for c in failed)
                feedback = "Failed independent checks: " + ", ".join(failed_ids) + "\n" + "\n".join(
                    f"[{c['criterion_id']}]\n{c['output_excerpt'][-1000:]}" for c in failed
                )
                details = sorted((c["criterion_id"], c["state"],
                                  sha256_bytes(" ".join(c["output_excerpt"].split()).encode())) for c in failed)
                failure_progress("checks", details, failed_ids)
                if verification_failures >= max_attempts:
                    return settle_blocked("CHECKS_FAILED", _checks_next_step(task_id, check_rows))
                paused = repeated_pause()
                if paused is not None:
                    return paused
                phase, step = None, "worker"
                store.update_task(task_id, stage=stage())
                continue
            phase_passed("checks")
            verification_failures = 0

            # Each review uses the effective task override and receives prior blocker findings.
            task = store.get_task(task_id)
            active_reviewer = joint_review.effective_reviewer(task, spec)
            uses_acpx = joint_review.uses_acpx(active_reviewer)
            if active_reviewer is not None:
                max_review_rounds = active_reviewer.get("max_review_rounds", DEFAULT_MAX_REVIEW_ROUNDS)
                kind = "panel" if joint_review.is_panel(active_reviewer) else active_reviewer["agent"]["kind"]
                if review_kind != kind:
                    review_session = None
                review_kind = kind
                review_round += 1
                category = "review_rework"
                phase, step = "review", "reviewer"
                store.update_task(task_id, stage=stage())
                review_task = ({**task, "appended_material": materials, "material_snapshot": input_snapshot}
                               if verification_only else task)
                with runtime_failure.verification_dispatch(store, task_id, run_id, "reviewer"):
                    rev = _review_product(
                        store, review_task, spec, run_id, round_num=review_round, previous_findings=previous_findings,
                        resume_session_id=review_session, stop_check=stop_requested, on_child=on_child,
                        on_activity=on_activity, runner_override=reviewer_runner,
                        product_id=prod["product_id"],
                    )
                if rev.code == "STOPPED" or (not uses_acpx and stop_requested()):
                    raise TaskError("STOPPED", task_id)
                review_session = rev.session_id or review_session
                detail = _record_review_result(store, task, active_reviewer, run_id, review_round,
                                               prod["product_id"], rev, session_id=review_session)
                if detail is not None:
                    return settle_blocked(rev.code, detail)
                previous_findings = [f for f in rev.verdict["findings"] if f["severity"] == "blocker"]
                if rev.verdict["verdict"] == "request_changes":
                    review_rework_rounds += 1
                    tree_fp = worktree.tree_fingerprint(wt, ignored=ignored)
                    blocker_fp = (sha256_bytes(canonical_json([tree_fp, previous_findings]))
                                  if joint_review.is_panel(active_reviewer) else blocker_fingerprint(tree_fp, rev.verdict))
                    blocker_keys = {(f["file"], f["category"], " ".join(f["title"].casefold().split()))
                                    for f in previous_findings}
                    if prev_blocker_fp is not None and (blocker_fp == prev_blocker_fp
                                                       or (prev_blocker_keys and prev_blocker_keys <= blocker_keys)):
                        no_progress_streak += 1
                        progress_made = False
                        repeated_kind = "review_blocker"
                        repeated_items = [{"file": f, "title": title} for f, _, title
                                          in sorted(prev_blocker_keys & blocker_keys)]
                    else:
                        reset_progress()
                    prev_blocker_fp, prev_blocker_keys = blocker_fp, blocker_keys
                    feedback = "Reviewer requested changes:\n" + json.dumps(rev.verdict["findings"], ensure_ascii=False)
                    if joint_review.is_panel(active_reviewer) and len(feedback.encode("utf-8")) > joint_review.MAX_FEEDBACK_BYTES:
                        return settle_blocked("REVIEW_FEEDBACK_TOO_LARGE",
                                              "Complete findings retained. Read ato project reviews " + task_id +
                                              " before narrowing the repair scope; no blockers were omitted.")
                    paused = repeated_pause()
                    if paused is not None:
                        return paused
                    if review_round >= max_review_rounds:
                        if joint_review.is_panel(active_reviewer):
                            return settle_blocked("REVIEW_CHANGES_REQUESTED",
                                                  f"Review round limit reached. Read ato project reviews {task_id} for all blockers.")
                        return settle_blocked("REVIEW_CHANGES_REQUESTED", "Resolve reviewer blockers: "
                                              + "; ".join(f"{f['file']}: {f['title']}" for f in previous_findings))
                    phase, step = None, "worker"
                    store.update_task(task_id, stage=stage())
                    continue
                if rev.verdict["verdict"] == "blocked":
                    return settle_blocked("REVIEW_BLOCKED", rev.verdict["summary"])

            if stop_requested():
                raise TaskError("STOPPED", task_id)
            if store.get_run(run_id)["child_pid"] is not None:
                return settle_blocked("CLEANUP_BLOCKED", f"Use ato stop {task_id} to verify host process cleanup.")
            if product.product_id(task) != prod["product_id"]:
                return settle_blocked("PRODUCT_CHANGED", _changed_check_next_step(task_id, "PRODUCT_CHANGED"))
            # Bind the product to the selected material before settling checks and publication.
            prod = {**prod, "task_input": {**input_snapshot, "run_id": run_id, "at": input_snapshot.get("at")}}
            reset_progress()
            if host_git.enabled(spec):
                if not store.settle_owned_run(task_id, run_id, reason=host_git.PENDING, product=prod,
                                              next_step=f"Resume {task_id} to retry pending host Git finalization.",
                                              stage=stage(state="pending", stage_id="host_finalization", step_id="git_commit"),
                                              acpx=uses_acpx, host_pending=True):
                    raise TaskError("STOPPED", task_id)
                if task["origin_kind"] != host_git.CLUSTER_ORIGIN:
                    _finalize_host_git(store, task, run_id, stop_check=stop_requested)
                return store.get_task(task_id)
            notice = _terminal_notice(
                task, run_id, kind="completion",
                body=f"ATO 任务 {task_id} 已完成。请用 ato status {task_id} 查看产物和检查结果。",
            )
            if not store.settle_owned_run(task_id, run_id, reason=None, product=prod, next_step=None,
                                          stage=stage(state="completed"), acpx=uses_acpx, notice=notice):
                raise TaskError("STOPPED", task_id)
            return store.get_task(task_id)
    except TaskError as exc:
        if exc.code == "CLEANUP_BLOCKED":
            store.append_event(task_id, "worker_cleanup_blocked", {"attempt": turn}, run_id=run_id)
            if not store.settle_owned_run(task_id, run_id, reason=exc.code, product=prod, stage=stage(state="blocked"),
                next_step=f"Confirm worker process cleanup with `ato stop {task_id}` before resuming.", outcome="failed"):
                store.settle_requested_stop(task_id, run_id, blocker=exc.code, cleanup_failed=True)
            return store.get_task(task_id)
        if exc.code == "STOPPED":
            store.settle_panel_stop(task_id, run_id, stage(state="stopped"))
            return store.get_task(task_id)
        return settle_blocked(exc.code, f"Inspect status and trace for {exc.code}.", outcome="failed")
    except Exception:
        incident = runtime_failure.Failure(worker_kind, runtime, "executor", "INTERNAL_ERROR", "unknown",
                                           category, origin="ato").evidence(turn)
        store.append_event(task_id, "runtime_incident", incident, run_id=run_id)
        return settle_blocked("INTERNAL_ERROR", "Inspect executor logs and task trace.", outcome="failed",
                              incident=incident["fingerprint"])


def request_stop(store: Store, task_id: str) -> dict:
    task = store.update_task(task_id, stop_requested=True)
    run_id = task["active_run_id"]
    if run_id:
        run = store.get_run(run_id)
        pending = store.acpx_review(task_id, unresolved=True, run_id=run_id)
        if pending and (not pending["bridge_closed"] or not _is_run_live(run)):
            return _stop_acpx_review(store, task_id, run, pending)
        # Let the live owner observe STOP and record the adapter or verification
        # outcome before escalating to PID-identity-checked group cleanup.
        observed = run
        if (runtime_live.enabled(task) or run["child_pid"]) and run["pid"] != os.getpid():
            grace = time.monotonic() + 5
            while _is_run_live(observed) and time.monotonic() < grace:
                time.sleep(0.05)
                observed = store.get_run(run_id)
        # An in-process recheck observes the durable STOP and closes its own children.
        if observed["kind"] == "recheck" and _is_run_live(observed):
            return task_status_view(store, task_id)

        def stop_recorded(row, prefix):
            pid, birth = row.get(prefix + "pid"), row.get(prefix + "pid_identity")
            if not pid:
                return True
            if not birth:
                try:
                    os.kill(pid, 0)
                except ProcessLookupError:
                    return True
                except OSError:
                    pass
                return False
            return process.stop_pid_group(pid, birth)

        child_cleaned = stop_recorded(run, "child_")
        executor_cleaned = True
        if observed["phase"] != "settled":
            executor_cleaned = stop_recorded(observed, "")
        # A child may have spawned between the first read and executor shutdown.
        latest = store.get_run(run["id"])
        latest_child_cleaned = stop_recorded(latest, "child_")
        if not child_cleaned:
            child_cleaned = stop_recorded(run, "child_")
        if not (executor_cleaned and child_cleaned and latest_child_cleaned):
            store.settle_requested_stop(task_id, run_id, blocker="CLEANUP_BLOCKED", cleanup_failed=True)
            raise TaskError("CLEANUP_BLOCKED", task_id)
    store.settle_requested_stop(task_id, run_id, clear_child=True)
    store.append_event(task_id, "stop_requested", {})
    return task_status_view(store, task_id)


def _stop_acpx_review(store: Store, task_id: str, run: dict, row: dict) -> dict:
    from ato.adapters.acpx import STOP_GRACE, reconcile_cleanup, recovery_blocker

    store.append_event(task_id, "stop_requested", {}, run_id=run["id"])
    deadline = time.monotonic() + STOP_GRACE
    while _is_run_live(run) and time.monotonic() < deadline:
        time.sleep(0.05)
        row = store.acpx_review(task_id, request_id=row["request_id"])
        run = store.get_run(run["id"])
    if not row["bridge_closed"]:
        reconcile_cleanup(store, row, stop=True)
        row = store.acpx_review(task_id, request_id=row["request_id"])
    if not _is_run_live(run):
        store.settle_acpx_stop(task_id, run["id"], recovery_blocker(row))
    return task_status_view(store, task_id)


def _finalize_host_git(store, task, run_id, *, stop_check=None, authority=None):
    task_id = task["id"]
    notice = _terminal_notice(
        task, run_id, kind="completion",
        body=f"ATO 任务 {task_id} 已完成。请用 ato status {task_id} 查看产物和检查结果。",
    )
    return store.finalize_host_git(task_id, run_id, stop_check=stop_check, authority=authority, notice=notice)

def _require_local_control(store: Store, task: dict) -> None:
    # Dedicated node state may contain historical cluster rows with origin "api".
    require(task["origin_kind"] != host_git.CLUSTER_ORIGIN
            and not (store.db_file.parent / "cluster-node" / "node-journal.db").exists(),
            "CLUSTER_TASK_CONFIG_REQUIRED", task["id"])




def validate_resume(store: Store, task_id: str, timeout_seconds: int | None = None, *, cluster_host=False, child_env=None) -> dict:
    if timeout_seconds is not None:
        legacy_timeout(timeout_seconds, "USAGE")
    task = store.get_task(task_id)
    if not cluster_host:
        _require_local_control(store, task)
    require(not host_git.receipt(task) or host_git.pending(task), "NOT_RESUMABLE", task_id)
    require(task["worktree_state"] == "present", "NOT_RESUMABLE", task_id)
    _ensure_idle(store, task)
    if host_git.enabled(task["spec"]) and task["active_run_id"]:
        require(store.get_run(task["active_run_id"])["child_pid"] is None, "CLEANUP_BLOCKED", task_id)
    require(task["status"] in ("stopped", "blocked", "waiting_input") or task["legacy_advisory_completion"],
            "NOT_RESUMABLE", task_id)
    require(not store.list_questions(task_id, state="open"), "NOT_RESUMABLE", task_id)
    worktree.verify_worktree(task)
    if task["spec"]["worker_contract"].get("agent", {}).get("kind") == "dsh" and task["reason"] == "CLEANUP_BLOCKED":
        raise TaskError("CLEANUP_BLOCKED", task_id)
    if not host_git.pending(task):
        with store.tx(write=False) as con:
            runtime_control.require_admission(con)
        require_dsh_worker(task["spec"]["worker_contract"], env=child_env)
    return task


def resume(store: Store, task_id: str, *, foreground: bool = False,
           worker_runner=None, reviewer_runner=None, timeout_seconds: int | None = None,
           child_env: dict[str, str] | None = None, on_prepared=None, cluster_host=False) -> dict:
    task = validate_resume(store, task_id, timeout_seconds, cluster_host=cluster_host, child_env=child_env)
    if host_git.pending(task):
        with store.tx(admission=True) as con:
            row = con.execute("SELECT * FROM tasks WHERE id=?", (task_id,)).fetchone()
            require(row["revision"] == task["revision"], "BUSY", task_id)
            task_material.require_fresh_completion(con, row, task_material.stored_revision(con, task_id))
        task = validate_resume(store, task_id, timeout_seconds, cluster_host=cluster_host, child_env=child_env)
    if host_git.pending(task):
        run = store.create_run(task_id, "host_finalize", expected_revision=task["revision"],
                               owner=(os.getpid(), process.identity(os.getpid())))
        if on_prepared is not None:
            on_prepared(run["id"])
        if task["origin_kind"] != host_git.CLUSTER_ORIGIN:
            _finalize_host_git(store, task, run["id"])
        return task_status_view(store, task_id)
    previous_run = next((r for r in reversed(store.list_runs(task_id)) if r["kind"] not in {"recheck", "host_finalize"}), None)
    previous_timeout = _run_timeout(task, previous_run)["timeout_seconds"]
    timeout = _run_timeout(task)
    if timeout_seconds is not None:
        timeout = {"timeout_seconds": timeout_seconds, "timeout_source": "resume_override"}
    run = store.create_run(task_id, "resume", expected_revision=task["revision"], **timeout)
    store.append_event(task_id, "task_resumed", {
        "run_id": run["id"], **EXECUTION_POLICY, **timeout, "previous_timeout_seconds": previous_timeout,
        "timeout_overridden": timeout_seconds is not None,
    }, run_id=run["id"])
    if on_prepared is not None:
        on_prepared(run["id"])
    if foreground:
        execute_run(store, task_id, run["id"], worker_runner=worker_runner, reviewer_runner=reviewer_runner)
        return task_status_view(store, task_id)
    if child_env is None:
        _spawn_background_run(store, task_id, run["id"])
    else:
        _spawn_background_run(store, task_id, run["id"], child_env=child_env)
    return task_status_view(store, task_id)


def _recheck_implementation(store, task, implementation_product):
    """Read the latest worker attempt and verify any explicit legacy attestation."""
    task_id = task["id"]
    require(not store.list_questions(task_id, state="open"), "NOT_RESUMABLE", task_id)
    if task["active_run_id"]:
        active = store.get_run(task["active_run_id"])
        require(active["phase"] == "settled" and active["child_pid"] is None, "CLEANUP_BLOCKED", task_id)
    runs = store.list_runs(task_id)
    source = next((run for run in reversed(runs) if run["kind"] in {"initial", "resume"}), None)
    if source:
        require(source["phase"] == "settled" and source["child_pid"] is None, "CLEANUP_BLOCKED", task_id)
    events = store.list_events(task_id, run_id=source["id"], limit=3,
                               kinds=("worker_started", "worker_finished", "implementation_handoff")) if source else []
    start = next((event for event in reversed(events) if event["kind"] == "worker_started"), None)
    latest = events[-1] if events else {"kind": None, "detail": {}}
    legacy = start and "implementation_handoff" not in start["detail"]
    if implementation_product is None:
        handed_off = latest["kind"] == "implementation_handoff" or (
            legacy and latest["kind"] == "worker_finished" and latest["detail"].get("status") == "completed")
        historical_completion = not events and (task["legacy_advisory_completion"] or task["status"] == "completed")
        require(handed_off or historical_completion, "IMPLEMENTATION_REQUIRED", task_id)
        return None

    require(source and source["outcome"] == "blocked" and not source["worker_timed_out"] and not task["stop_requested"]
            and legacy and latest["kind"] == "worker_finished" and latest["detail"].get("status") == "blocked",
            "NOT_RESUMABLE", task_id, "An implementation attestation requires a settled legacy worker block.")
    spec = task["spec"]
    require(joint_review.effective_reviewer(task, spec) == spec.get("reviewer")
            and sha256_bytes(canonical_json(spec)) == task["spec_sha256"], "BINDING_CHANGED", task_id)
    try:
        branch = worktree.git_text(task["worktree_path"], "symbolic-ref", "HEAD")
        head = worktree.git_text(task["worktree_path"], "rev-parse", "HEAD")
    except (OSError, ValueError, subprocess.SubprocessError):
        raise TaskError("BINDING_CHANGED", task_id) from None
    require(branch == "refs/heads/" + task["branch"] and head == task["base_commit"] == spec["base_ref"],
            "BINDING_CHANGED", task_id)
    require(product.product_id(task) == implementation_product, "PRODUCT_CHANGED", task_id)
    return source["id"]


def recheck(store: Store, task_id: str, *, checks_only: bool = False, reviewer_runner=None,
            implementation_product: str | None = None) -> dict:
    task = store.get_task(task_id)
    _require_local_control(store, task)
    require(task["origin_kind"] not in {"workflow", "child_task"}, "PARENT_TASK_CONTROL", task_id)
    _ensure_idle(store, task)
    worktree.verify_worktree(task)
    if host_git.enabled(task["spec"]):
        saved = host_git.receipt(task)
        require(saved and saved["state"] == "completed", "NOT_RESUMABLE", task_id,
                detail="Resume the task to finish host Git finalization before using recheck.")
        require(product.product_id(task) == saved["product_id"], "PRODUCT_CHANGED", task_id)
    require(implementation_product is None or (not checks_only and not host_git.enabled(task["spec"])),
            "USAGE", task_id)
    source_run = _recheck_implementation(store, task, implementation_product)
    owner = (os.getpid(), process.identity(os.getpid()))
    run = store.create_run(task_id, "recheck", expected_revision=task["revision"], owner=owner)
    run_id = run["id"]
    try:
        if source_run:
            store.append_event(task_id, "implementation_confirmed", {
                "source_run_id": source_run, "product_id": implementation_product,
                "spec_sha256": task["spec_sha256"],
            }, run_id=run_id)
        return _recheck(store, task, run_id, checks_only=checks_only, reviewer_runner=reviewer_runner,
                        implementation_product=implementation_product)
    except BaseException as exc:
        if isinstance(exc, KeyboardInterrupt):
            reason = "STOPPED"
        else:
            reason = exc.code if isinstance(exc, TaskError) else "INTERNAL_ERROR"
        if reason == "STOPPED" or not store.settle_owned_run(
            task_id, run_id, reason=reason, product=task["product"],
            next_step=f"Inspect status and trace for {reason} before retrying recheck.",
        ):
            store.settle_panel_stop(task_id, run_id)
        if not isinstance(exc, TaskError) or (reason != "STOPPED" and not joint_review.is_panel(task.get("reviewer"))):
            raise
        return task_status_view(store, task_id)


def _recheck(store: Store, task: dict, run_id: str, *, checks_only: bool = False, reviewer_runner=None,
             implementation_product=None) -> dict:
    task_id = task["id"]
    spec = task["spec"]
    active_rev = joint_review.effective_reviewer(task, spec)

    def stop_requested():
        current = store.get_task(task_id)
        return current["stop_requested"] or current["active_run_id"] != run_id

    def on_child(pid, birth):
        store.update_run(run_id, child_pid=pid, child_pid_identity=birth)

    def stopped():
        store.settle_panel_stop(task_id, run_id)
        return task_status_view(store, task_id)

    def finish(reason, next_step, *, expected_revision=None, notice=None):
        if reason is None:
            require(store.get_run(run_id)["child_pid"] is None, "CLEANUP_BLOCKED", task_id)
        return store.settle_owned_run(task_id, run_id, reason=reason, product=prod, next_step=next_step,
                                      stage=recheck_stage_value(phase, "blocked" if reason else "completed"),
                                      expected_revision=expected_revision, acpx=reason is None and joint_review.uses_acpx(active_rev),
                                      notice=notice)

    def record_result(reason=None, *, checks_passed=True):
        store.append_event(task_id, "recheck_completed",
                           {"passed": reason is None, "checks_only": checks_only, "checks_passed": checks_passed},
                           run_id=run_id)
        return task_status_view(store, task_id)

    started = time.monotonic()
    on_activity = runtime_control.activity_recorder(task_id, run_id)

    def recheck_stage_value(phase, state):
        return {"stage_id": phase, "execution_location": "execution_host",
                "elapsed_seconds": time.monotonic() - started,
                "steps": [{"stage_id": phase, "step_id": "checks" if phase == "verify" else "reviewer",
                           "state": state, "attempts": 1}]}

    phase = "verify"
    store.update_task(task_id, stage=recheck_stage_value(phase, "running"))
    prod = task["product"]
    diff_data, violations = _guardrail_diff(task, spec)
    if violations:
        if not finish("GUARDRAIL_VIOLATION", f"Inspect violations with `ato project diff {task_id} --stat`."):
            return stopped()
        return task_status_view(store, task_id)
    check_rows, passed, checked_product, snapshot_error = _check_product(
        store, task, spec, run_id, diff_data, attempt=1, stop_check=stop_requested, on_child=on_child,
        on_activity=on_activity, expected_product_id=implementation_product)
    if (task["product"] or {}).get("task_input"):
        checked_product = {**checked_product, "task_input": task["product"]["task_input"]}
    if host_git.receipt(task):
        if checked_product["product_id"] != task["product"]["product_id"]:
            snapshot_error = "PRODUCT_CHANGED"
        else:
            prod = {**checked_product, "host_finalization": host_git.receipt(task)}
    else:
        prod = checked_product
    if snapshot_error:
        if not finish(snapshot_error, _changed_check_next_step(task_id, snapshot_error),
                      notice=_failure_notice(task, run_id, snapshot_error)):
            return stopped()
        return record_result(snapshot_error, checks_passed=False)
    if not passed:
        reason = _host_check_reason(check_rows)
        next_step = _host_check_next_step(task_id, reason) if reason else _checks_next_step(task_id, check_rows)
        reason = reason or "CHECKS_FAILED"
        if not finish(reason, next_step, notice=_failure_notice(task, run_id, reason)):
            return stopped()
        return record_result(reason, checks_passed=False)

    task = store.get_task(task_id)
    active_rev = joint_review.effective_reviewer(task, spec)
    reason = None
    review_next_step = f"Run `ato project recheck {task_id}` to review this product."
    if checks_only:
        reason = joint_review.approval_blocker(store, task_id, prod["product_id"], active_rev)
        try:
            if product.product_id(task) != prod["product_id"]:
                reason = "PRODUCT_CHANGED"
            if not finish(reason, review_next_step if reason else None, expected_revision=task["revision"]):
                return stopped()
        except TaskError as exc:
            if exc.code != "BUSY":
                raise
            reason = "REVIEW_REQUIRED"
            if not finish(reason, review_next_step):
                return stopped()
        return record_result(reason)

    if active_rev:
        phase = "review"
        store.update_task(task_id, stage=recheck_stage_value(phase, "running"))
        with runtime_failure.verification_dispatch(store, task_id, run_id, "reviewer"):
            rev = _review_product(store, task, spec, run_id, round_num=1, runner_override=reviewer_runner,
                                  stop_check=stop_requested, on_child=on_child, on_activity=on_activity,
                                  product_id=prod["product_id"])
        if rev.code == "STOPPED":
            return stopped()
        detail = _record_review_result(store, task, active_rev, run_id, 1, prod["product_id"],
                                       rev, session_id=rev.session_id)
        if detail is not None:
            if not finish(rev.code, detail):
                return stopped()
            return task_status_view(store, task_id)
        reason = joint_review.verdict_blocker(rev.verdict["verdict"])
        if reason:
            if not finish(reason, rev.verdict["summary"]):
                return stopped()
            return record_result(reason)
    if product.product_id(task) != prod["product_id"]:
        if not finish("PRODUCT_CHANGED", _changed_check_next_step(task_id, "PRODUCT_CHANGED")):
            return stopped()
        return record_result("PRODUCT_CHANGED")
    if not finish(None, None):
        return stopped()
    return record_result()


def cleanup(store: Store, task_id: str) -> dict:
    task = store.get_task(task_id)
    _ensure_idle(store, task)
    require(not host_git.pending(task), "CLEANUP_BLOCKED", task_id)
    if task["worktree_state"] == "removed":
        return task_status_view(store, task_id)
    require(task["status"] in ("completed", "stopped") and not task["legacy_advisory_completion"],
            "CLEANUP_BLOCKED", task_id)
    wt = worktree.verify_worktree(task)
    with store.remove_worktree(task_id, task["revision"]) as fields:
        if task["status"] == "stopped":
            require(worktree.is_clean(wt, ignored=worktree.shared_links_for(task)), "CLEANUP_BLOCKED", task_id)
        else:
            verified = task["product"] or {}
            matches = (verified.get("base") == task["base_commit"]
                       and verified.get("product_id") == product.product_id(task))
            saved = host_git.receipt(task)
            if saved:
                require(matches and saved["state"] == "completed", "PRODUCT_CHANGED", task_id)
                commit = saved["commit"]
            else:
                commit = worktree.commit_worktree_product(task)
            if matches:
                fields["product"] = {**verified, "retained_commit": commit}
        worktree.remove_worktree(task)
    store.append_event(task_id, "worktree_removed", {})
    return task_status_view(store, task_id)


def task_status_view(store: Store, task_id: str, *, include_check_history: bool = False) -> dict:
    from ato.evidence import criterion_evidence, current_product_id
    from ato.watchdog import public_status as watchdog_public_status

    task = store.get_task(task_id)
    runs = store.list_runs(task_id)
    input_runs = task_material.run_history(store, task_id)
    active = next((r for r in reversed(runs) if r["id"] == task["active_run_id"]), runs[-1] if runs else None)
    if active and active["phase"] != "settled":
        live = _is_run_live(active)
        exec_state = "active" if live else "unknown"
    else:
        exec_state = "idle"
    with store.tx(write=False) as con:
        owner_runtime = (runtime_control.run_identity(con, task_id, active["id"], active["pid"], active["pid_identity"])
                         if active and exec_state == "active" else None)
        uncertain = runtime_failure.pending(con, task_id)
        recovery = runtime_recovery.view(con, task_id, active["id"]) if active and active["phase"] == "settled" else None
        if not uncertain and runtime_live.unknown(con, task_id):
            uncertain = {"code": "INPUT_DELIVERY_UNKNOWN", "run_id": active["id"] if active else None}
    if exec_state == "idle" and (uncertain or active and active["child_pid"] and process.disposition(
            active["child_pid"], active["child_pid_identity"]) not in {"absent", "reused"}):
        exec_state = "unknown"
    if include_check_history:
        check_history = store.check_history(task_id)
        checks = check_history[-1]["checks"] if check_history else []
    else:
        check_history = None
        checks = store.latest_checks(task_id)
    rev = store.latest_review(task_id)
    active_reviewer = joint_review.effective_reviewer(task, task["spec"])
    panel = joint_review.is_panel(active_reviewer)
    snapshot_id = current_product_id(task)
    finalization = host_git.receipt(task)
    evidence_run_id = active["id"] if active else None
    if finalization and active and active["kind"] == "host_finalize":
        evidence_run_id = finalization["verified_run_id"]
    criteria = criterion_evidence(store, task, product_id=snapshot_id, run_id=evidence_run_id)
    panel_view = joint_review.status(store, task) if panel else None
    if panel:
        rev = None  # Panel partial history must never expose a prior legacy approval.
        if panel_view.get("product_id") != snapshot_id or task["base_commit"] != task["spec"].get("base_ref"):
            panel_view["approval_usable"] = False
    open_q = store.list_questions(task_id, state="open")
    notices = store.list_notifications(task_id)
    comp = next((n for n in reversed(notices) if n["kind"] == "completion"), None)
    status, reason, next_step = task["status"], task["reason"], task["next_step"]
    legacy = task["legacy_advisory_completion"]
    if legacy:
        status = "blocked"
        next_step = (_checks_next_step(task_id, checks) if task["worktree_state"] == "present"
                     else "The historical worktree was removed. Submit a new task to verify the product.")
    acpx_view = None
    acpx = store.acpx_review(task_id, unresolved=True) or store.acpx_review(task_id)
    if acpx:
        from ato.adapters.acpx import delivery_of, recovery_blocker

        active_review = active and active["id"] == acpx["run_id"] and exec_state == "active"
        delivery = delivery_of(acpx)
        if active_review and acpx["receipt"] is None:
            delivery = "approval_recorded" if acpx["dispatch"] else "pending"
        receipt = acpx["receipt"] or {}
        acpx_view = {
            "run_id": acpx["run_id"], "round": acpx["round"],
            **({"member_id": acpx["member_id"]} if acpx.get("member_id") else {}),
            "dispatch_recorded": acpx["dispatch"] is not None,
            "delivery": delivery, "transport": receipt.get("transport"),
            "cancel_requested": receipt.get("cancel_requested"),
            "cancel_written": receipt.get("cancel_written"),
            "cancel_acknowledged": receipt.get("cancel_acknowledged"),
            "group_cleanup": acpx["cleanup"], "execution_cleanup_verified": bool(acpx["bridge_closed"]),
        }
        blocker = recovery_blocker(acpx)
        if blocker and not active_review:
            status = "blocked"
            reason = blocker if reason != "MUTATION_VIOLATION" else reason
            next_step = (f"Use `ato stop {task_id}` to verify local process cleanup. "
                         if not acpx["bridge_closed"] else "")
            if blocker == "ACPX_DELIVERY_UNKNOWN":
                next_step += "Inspect the unresolved reviewer outcome. ATO will not replay the prompt."

    if task["origin_kind"] == "agy":
        comp_state = "unsupported"
        verified_session = False
    elif task["origin_kind"] == "codex":
        verified_session = bool(task["origin_session_id"])
        if not verified_session:
            comp_state = "unbound"
        elif comp is None:
            comp_state = "no_delivery_record"
        else:
            comp_state = comp["state"]
    else:
        verified_session = None
        comp_state = "unsupported"

    view = {
        "task_id": task["id"],
        "repo": task["repo_root"],
        "status": status,
        "reason": reason,
        "updated_at": task["updated_at"],
        "input": task_material.local_progress(store, task, active["id"] if active else None),
        "reviewer_configured": active_reviewer is not None,
        "authentication_evidence": task_status.auth_evidence(store, task_id, active["id"] if active else None, reason),
        "spec_sha256": task["spec_sha256"],
        "execution": {
            **execution_policy(task, active, owner_runtime),
            "state": exec_state,
            "run_id": active["id"] if active else None,
            "pid": active["pid"] if active and exec_state == "active" else None,
            "runtime": owner_runtime,
            "verified": exec_state != "unknown",
            "stop_requested": task["stop_requested"],
            "elapsed_seconds": (max(0, (active["settled_at"] or time.time()) - active["created_at"])
                                if active else None),
        },
        "run_history": [
            {"run_id": r["id"], "kind": r["kind"], "phase": r["phase"], "outcome": r["outcome"],
             **_run_timeout(task, r),
             "error_code": r["error_code"], "worker_timed_out": bool(r["worker_timed_out"]),
             "created_at": r["created_at"], "settled_at": r["settled_at"], "input_snapshot": input_runs.get(r["id"])}
            for r in runs
        ],
        "runtime_evidence": runtime_usage.report(store, task_id, limit=10),
        "failure_evidence": runtime_failure.latest_failure(store, task_id, run_id=active["id"]) if active else None,
        "execution_uncertainty": uncertain if exec_state == "unknown" else None,
        "recovery": recovery,
        "repeated_worker_timeout": _repeated_worker_timeout(task_id, runs),
        "stage": joint_review.public(task["stage"], task) if panel else task["stage"],
        "checks": [{"criterion_id": c["criterion_id"], "state": c["state"], "receipt_id": c["receipt_id"]} for c in checks],
        "criterion_evidence": criteria,
        **({"check_history": check_history} if check_history is not None else {}),
        **({"review_panel": panel_view} if panel else {}),
        "review": ({"round": rev["round"], "reviewer_kind": rev["reviewer_kind"], "verdict": rev["verdict"],
                    "summary": rev["detail"]["summary"], "product_id": rev["product_id"], "run_id": rev["run_id"],
                    **joint_review.public(joint_review.assessment_fields(rev["detail"]), task),
                    "current": bool(snapshot_id and active_reviewer
                                    and joint_review.single_review_matches(rev, snapshot_id, active_reviewer)
                                    and task["base_commit"] == task["spec"].get("base_ref")
                                    and active and (rev["run_id"] == active["id"]
                                                    or task["status"] == "completed"))} if rev else None),
        "product": task["product"],
        "current_product_id": snapshot_id,
        **({"commit_on_completion": True, "host_finalization": finalization} if host_git.enabled(task["spec"]) else {}),
        "acceptance": (task["acceptance"] if not legacy and task["acceptance"] else
                       {"disposition": "not_recorded", "criteria": []}),
        "pending": [{"request_id": q["id"], "kind": q["kind"], "question": q["question"]} for q in open_q],
        "delivery": [{"id": n["id"], "kind": n["kind"], "state": n["state"],
                      "error": Store.public_notification_error(n["error"], n["state"])} for n in notices],
        "worktree_state": task["worktree_state"],
        "next_step": next_step,
        **({"legacy_advisory_completion": True, "legacy_acceptance": task["acceptance"]} if legacy else {}),
        **({"acpx_reviewer": acpx_view} if acpx_view is not None else {}),
        "completion_notification": {
            "origin": task["origin_kind"],
            "session_verified": verified_session,
            "state": comp_state,
        },
        "watchdog": watchdog_public_status(store, task_id),
    }
    return {**view, "explanation": task_status.explain(view, source="local_task", at=time.time())}


def _main() -> int:
    if len(sys.argv) == 5 and sys.argv[1] == "_run":
        _, _, task_id, run_id, db_file = sys.argv
        store = Store(Path(db_file))
        execute_run(store, task_id, run_id)
        return 0
    return 2


if __name__ == "__main__":
    raise SystemExit(_main())
