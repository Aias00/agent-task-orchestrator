"""Sequential, fail-closed joint review and bounded public evidence views.

The host aggregate deliberately is not a single-reviewer wire verdict: it can
contain all 1024 findings and retains every member's source identity.
"""
from __future__ import annotations

from dataclasses import replace
import json
from pathlib import Path
import re
import unicodedata

from ato import config
from ato.adapters.base import ReviewResult, has_secret, redact_secrets, secret_values
from ato.spec import (FINDING_FIELDS, MAX_PANEL_MEMBERS, MIN_PANEL_MEMBERS, TaskError, canonical_json, require,
                      sha256_bytes, validate_cross_review, validate_review_response, validate_review_verdict)
from ato.worktree import shared_links_for, tree_fingerprint

# Fail closed on capacity instead of placing a runtime file outside a worker's
# readable sandbox or silently dropping blockers. The entire feedback is inline.
MAX_FEEDBACK_BYTES = 64 * 1024
MAX_PROMPT_BYTES = 128 * 1024
VERDICT_SECTIONS = ("findings", "checked_items", "residual_risks")
REVIEW_SECTIONS = ("groups", "members", *VERDICT_SECTIONS, "legacy", "responses",
                   *(f"revised_{section}" for section in VERDICT_SECTIONS))
HOST_PATH = re.compile(
    r"""(?:\bfile://|(?<![\w:/\.\]])/(?:Users|home|private|var|tmp|Volumes|opt)/)[^\s"'<>|,;)\]}]*""",
    re.IGNORECASE,
)


def is_panel(cfg) -> bool:
    return isinstance(cfg, dict) and "members" in cfg


def effective_reviewer(task, spec):
    return task.get("reviewer") or spec.get("reviewer")


def uses_acpx(cfg) -> bool:
    return bool(cfg and any(m["agent"]["kind"] == "codex_acpx" for m in cfg.get("members", [cfg])))


def assessment_fields(verdict: dict) -> dict:
    return {"assessments": verdict["assessments"]} if "assessments" in verdict else {}


def digest(cfg: dict) -> str:
    return sha256_bytes(canonical_json(cfg))


def effective_member(panel: dict, member: dict) -> dict:
    return {**member, "checklist": panel["checklist"] + member["checklist"],
            "design_docs": panel["design_docs"], "max_review_rounds": panel["max_review_rounds"]}


def aggregate(members: list[dict], *, unresolved=()) -> dict:
    require(MIN_PANEL_MEMBERS <= len(members) <= MAX_PANEL_MEMBERS
            and all(m["state"] == "completed" for m in members), "INVALID_EVIDENCE")
    findings, by_key, verdicts = [], {}, []
    checked, risks = [], []

    def add_finding(member_id, finding):
        # Paths and code indentation are significant. Normalize display title
        # spacing and textual Unicode/newlines only.
        key = {k: finding[k] for k in FINDING_FIELDS if k != "id"}
        key["title"] = " ".join(unicodedata.normalize("NFC", finding["title"]).split())
        for field in ("evidence", "required_fix"):
            key[field] = unicodedata.normalize("NFC", finding[field]).replace("\r\n", "\n")
        fingerprint = digest(key)
        source = {"member_id": member_id, "finding_id": finding["id"]}
        if fingerprint not in by_key:
            entry = {**finding, "id": "finding-" + fingerprint, "sources": []}
            by_key[fingerprint] = entry
            findings.append(entry)
        sources = by_key[fingerprint]["sources"]
        if source not in sources:
            sources.append(source)
            return 1
        return 0

    source_count = 0
    for member in members:
        verdict = validate_review_verdict(member["verdict"])
        verdicts.append(verdict["verdict"])
        for finding in verdict["findings"]:
            source_count += add_finding(member["member_id"], finding)
        checked.extend({"member_id": member["member_id"], "text": text} for text in verdict["checked_items"])
        risks.extend({"member_id": member["member_id"], "text": text} for text in verdict["residual_risks"])
    for member_id, finding in unresolved:
        source_count += add_finding(member_id, finding)
    decision = "blocked" if "blocked" in verdicts else (
        "request_changes" if "request_changes" in verdicts or unresolved else "approve")
    summary = f"All {len(members)} members completed; aggregate: {decision}."
    if unresolved:
        summary += f" {len(unresolved)} initial blocker(s) still need evidence."
    return {"type": "joint_review", "policy": "all", "verdict": decision,
            "summary": summary,
            "findings": findings, "checked_items": checked, "residual_risks": risks,
            "source_finding_count": source_count}


def panel_verdict(group: dict, cfg: dict) -> dict:
    """Reconstruct the all-policy result from the stored, scoped receipts."""
    members = group["members"]
    require(group["config_sha256"] == digest(cfg) and bool(group["cross_review"]) == cfg.get("cross_review", False)
            and len(members) == len(cfg["members"]), "INVALID_EVIDENCE")
    for i, (member, configured) in enumerate(zip(members, cfg["members"])):
        require(member["state"] == "completed" and member["position"] == i
                and member["member_id"] == configured["id"]
                and member["config_sha256"] == digest(effective_member(cfg, configured)) == digest(member["config"]),
                "INVALID_EVIDENCE")
    if not group["cross_review"]:
        return aggregate(members)
    validate_cross_review(cfg)
    require(group["product_id"] == "product-" + group["product_fingerprint"], "INVALID_EVIDENCE")
    initials = [{f["id"]: f for f in validate_review_verdict(m["verdict"])["findings"]} for m in members]
    revised, unresolved = [], []
    for i, member in enumerate(members):
        response = member["response"]
        require(response and response["state"] == "completed", "INVALID_EVIDENCE")
        peer = initials[1 - i]
        receipt = validate_review_response(response["receipt"], peer_finding_ids=set(peer))
        revised.append({**member, "verdict": receipt["verdict"]})
        for reply in receipt["responses"]:
            finding = peer[reply["finding_id"]]
            if reply["disposition"] == "needs_evidence" and finding["severity"] == "blocker":
                unresolved.append((members[1 - i]["member_id"], finding))
    return aggregate(revised, unresolved=unresolved)


def panel_approval_valid(group: dict, cfg: dict) -> bool:
    if group["state"] != "completed" or (group["verdict"] or {}).get("verdict") != "approve":
        return False
    try:
        return group["verdict"] == panel_verdict(group, cfg)
    except (TaskError, KeyError, TypeError, UnicodeError):
        return False


def run_panel(task, spec, run_id, *, round_num, store, product_id,
              previous_findings=None, stop_check=None, on_child=None, on_activity=None, runner_override=None) -> ReviewResult:
    from ato import host_git, product, review_package
    from ato.reviewer import run_review_turn

    require(store is not None and product_id is not None, "INVALID_EVIDENCE")
    panel = effective_reviewer(task, spec)
    cross_review = panel.get("cross_review", False)
    validate_cross_review(panel)
    config_sha256 = digest(panel)
    wt, ignored = Path(task["worktree_path"]), shared_links_for(task)
    fingerprint = tree_fingerprint(wt, ignored=ignored)
    current = product.product_id(task) if host_git.enabled(spec) else "product-" + fingerprint
    require(product_id == current, "PRODUCT_CHANGED", task["id"])
    package = review_package.collect(task, store, run_id, product_id)
    prior = store.review_group(task["id"])
    if not previous_findings and prior and prior["state"] == "completed" and prior["config_sha256"] == config_sha256:
        previous_findings = [f for f in prior["verdict"]["findings"] if f["severity"] == "blocker"]
    sessions = {}
    if prior and prior["state"] == "completed" and prior["run_id"] == run_id and prior["config_sha256"] == config_sha256:
        sessions = {m["member_id"]: (m.get("response") or {}).get("session_id") or m["session_id"]
                    for m in prior["members"]}
    members = [effective_member(panel, m) for m in panel["members"]]
    kinds = {m["id"]: m["agent"]["kind"] for m in members}
    group_id = store.begin_review_group(task["id"], run_id, round_num, product_id=product_id,
                                       product_fingerprint=current.removeprefix("product-"), config_sha256=config_sha256,
                                       members=members, cross_review=cross_review)

    def stopped():
        return bool((stop_check and stop_check()) or not store.review_group_owned(task["id"], group_id))

    def abort(code, detail="", *, member_id=None, result=None, witness=None):
        store.interrupt_review_group(task["id"], group_id, code, member_id=member_id, result=result)
        metadata = {"group_id": group_id}
        if witness:
            metadata["auth_witness"] = witness
        return ReviewResult(False, code, detail=detail, metadata=metadata)

    def turn(member, *, initial_receipts=None):
        mid = member["id"]
        response = initial_receipts is not None
        phase = {"review_phase": "response"} if response else {}
        if stopped():
            return abort("STOPPED")
        if tree_fingerprint(wt, ignored=ignored) != fingerprint:
            return abort("MUTATION_VIOLATION")
        if not store.start_review_member(task["id"], group_id, mid, **phase):
            return abort("STOPPED")
        if response and member["session_mode"] == "require_resume" and not sessions.get(mid):
            result = ReviewResult(False, "SESSION_MISMATCH")
        else:
            result = run_review_turn({**task, "reviewer": member}, spec, run_id, round_num=round_num,
                                     member_id=mid, resume_session_id=sessions.get(mid),
                                     previous_findings=previous_findings, stop_check=stopped,
                                     on_child=on_child, on_activity=on_activity, runner_override=runner_override, store=store,
                                     product_id=product_id, package=package, cross_review=cross_review,
                                     initial_receipts=initial_receipts, **phase)
        # Never accept an ACP receipt or ordinary approval after STOP/owner loss.
        if stopped():
            if result.code in ("MUTATION_VIOLATION", "CLEANUP_BLOCKED"):
                result = replace(result, verdict=None)
            return abort("STOPPED", member_id=mid, result=result)
        if tree_fingerprint(wt, ignored=ignored) != fingerprint:
            result = replace(result, ok=False, code="MUTATION_VIOLATION", verdict=None)
        pending = store.acpx_review(task["id"], unresolved=True)
        if result.ok and pending:
            from ato.adapters.acpx import recovery_blocker
            result = replace(result, ok=False, code=recovery_blocker(pending) or "CLEANUP_BLOCKED", verdict=None)
        if result.ok:
            if not response:
                try:
                    validate_review_verdict(result.verdict)
                    if cross_review:
                        canonical_json(result.verdict)
                except (TaskError, UnicodeError):
                    result = replace(result, ok=False, code="INVALID_PROTOCOL", verdict=None)
            if has_secret(result.verdict, secret_values()):
                result = replace(result, ok=False, code="SECRET_IN_REVIEW", verdict=None)
            if result.session_id and any(sid == result.session_id for other, sid in sessions.items()
                                         if other != mid and kinds[other] == kinds[mid]):
                result = replace(result, ok=False, code="SESSION_MISMATCH")
        if not result.ok:
            result = replace(result, verdict=None)
        if not store.save_review_member(task["id"], group_id, mid, result, **phase):
            return abort("STOPPED")
        if not result.ok:
            witness = result.metadata.get("auth_witness")
            if cross_review:
                stage = "response" if response else "initial review"
                return abort(result.code, f"Member {mid} failed during {stage} ({result.code}).", witness=witness)
            return abort(result.code, result.detail or f"Member {mid} failed: {result.code}.", witness=witness)
        sessions[mid] = result.session_id
        return None

    try:
        for member in members:
            failure = turn(member)
            if failure is not None:
                return failure
        if cross_review:
            # Load the durable initials once. Neither prompt is built from later response state.
            group = store.review_group(task["id"], group_id)
            require(group and len(group["members"]) == 2 and all(m["state"] == "completed" for m in group["members"]),
                    "INVALID_EVIDENCE")
            receipts = [{"member_id": m["member_id"], "agent_kind": m["config"]["agent"]["kind"],
                         "verdict": validate_review_verdict(m["verdict"])} for m in group["members"]]
            sessions = {m["member_id"]: m["session_id"] for m in group["members"]}
            for i, member in enumerate(members):
                failure = turn(member, initial_receipts={
                    "group_id": group_id, "product_id": product_id, "config_sha256": config_sha256,
                    "own": receipts[i], "peer": receipts[1 - i],
                })
                if failure is not None:
                    return failure
        if stopped():
            return abort("STOPPED")
        if tree_fingerprint(wt, ignored=ignored) != fingerprint:
            return abort("MUTATION_VIOLATION")
        verdict = store.finish_review_group(task["id"], group_id)
        if verdict is None:
            return abort("STOPPED")
        return ReviewResult(True, "OK", verdict=verdict, metadata={"group_id": group_id})
    except Exception as exc:
        code = exc.code if isinstance(exc, TaskError) else "REVIEW_EXECUTION_ERROR"
        return abort(code)


def completed_review_run(store, receipt: dict) -> bool:
    from ato import host_git

    run = store.get_run(receipt["run_id"])
    if run["outcome"] == "completed":
        return True
    task = store.get_task(run["task_id"])
    saved = host_git.receipt(task)
    return bool(saved and saved["state"] == "completed" and saved["verified_run_id"] == receipt["run_id"]
                and saved["product_id"] == receipt["product_id"])


def approved_group(store, task_id: str, product_id: str, cfg: dict) -> bool:
    group = store.review_group(task_id)
    return bool(group and group["product_id"] == product_id and panel_approval_valid(group, cfg)
                and completed_review_run(store, group)
                and (not cfg.get("cross_review") or not store.acpx_review(task_id, unresolved=True)))


def single_review_matches(receipt, product_id: str, cfg: dict) -> bool:
    return bool(receipt and receipt["product_id"] == product_id and receipt["reviewer_sha256"] == digest(cfg))


def verdict_blocker(verdict):
    if verdict == "approve":
        return None
    return "REVIEW_CHANGES_REQUESTED" if verdict == "request_changes" else "REVIEW_BLOCKED"


def approval_blocker(store, task_id: str, product_id: str, cfg) -> str | None:
    """Reason a frozen product cannot reuse the latest review receipts."""
    if not cfg:
        return None
    if is_panel(cfg):
        return None if approved_group(store, task_id, product_id, cfg) else "REVIEW_REQUIRED"
    receipt = store.latest_review(task_id)
    if not single_review_matches(receipt, product_id, cfg):
        return "REVIEW_REQUIRED"
    reason = verdict_blocker(receipt["verdict"])
    if reason:
        return reason
    return None if completed_review_run(store, receipt) else "REVIEW_REQUIRED"


def public(value, task: dict):
    """Strip secrets and host paths without truncating individual evidence fields."""
    if isinstance(value, dict):
        return {k: public(v, task) for k, v in value.items()}
    if isinstance(value, list):
        return [public(v, task) for v in value]
    if not isinstance(value, str):
        return value
    value = redact_secrets(value, (*secret_values(), *task.get("_review_sessions", [])))
    for path in sorted({str(config.runtime_dir()), str(config.ato_home()), str(config.codex_home()),
                        task.get("worktree_path") or "", task.get("repo_root") or "", str(Path.home())}, key=len, reverse=True):
        if path:
            value = value.replace("file://" + path, "[host-path]")
            value = value.replace(path, "[host-path]")
    value = re.sub(r"(?i)(bearer\s+|(?:api[_-]?key|token|password|secret)\s*[:=]\s*)[^\s,;]+", r"\1[redacted]", value)
    return HOST_PATH.sub("[host-path]", value)


def _public_context(task, group):
    turns = [turn for m in group["members"] for turn in (m, m.get("response")) if turn]
    return {**task, "_cross_review": bool(group["cross_review"]),
            "_review_sessions": [t["session_id"] for t in turns if t["session_id"]]}


def _public_response_receipt(member):
    response = member.get("response") or {}
    if response.get("state") != "completed":
        return None
    try:
        return validate_review_response(response["receipt"])
    except TaskError:
        return None


def member_summary(member: dict, *, include_assessments: bool = False) -> dict:
    verdict = member["verdict"]
    view = {"member_id": member["member_id"], "position": member["position"], "state": member["state"],
            "config_sha256": member["config_sha256"], "agent": member["config"]["agent"],
            "timeout_seconds": member["config"].get("timeout_seconds"), "error": member["error"],
            "verdict": verdict["verdict"] if verdict and member["state"] == "completed" else None,
            "reported_verdict": verdict["verdict"] if verdict else None,
            **(assessment_fields(verdict or {}) if include_assessments else {}),
            "finding_count": len(verdict["findings"]) if verdict else 0,
            "started_at": member["started_at"], "finished_at": member["finished_at"],
            **({"acpx": member["acpx"]} if "acpx" in member else {})}
    if "response" in member:
        response = member["response"] or {}
        receipt = _public_response_receipt(member)
        revised = receipt["verdict"] if receipt else None
        response_state = response.get("state")
        if response_state == "completed" and receipt is None:
            response_state = "invalid"
        view.update(initial_verdict=view["verdict"], verdict=revised["verdict"] if revised else None,
                    **({"revised_assessments": revised["assessments"]}
                       if include_assessments and revised and "assessments" in revised else {}),
                    response_state=response_state, response_error=response.get("error"),
                    revised_verdict=revised["verdict"] if revised else None,
                    revised_finding_count=len(revised["findings"]) if revised else 0,
                    response_count=len(receipt["responses"]) if receipt else 0)
    return view


def group_summary(group: dict) -> dict:
    verdict = group["verdict"]
    view = {"group_id": group["id"], "run_id": group["run_id"], "round": group["round"],
            "policy": group["policy"], "member_count": len(group["members"]), "state": group["state"], "complete": group["state"] == "completed",
            "product_id": group["product_id"], "config_sha256": group["config_sha256"], "error": group["error"],
            "verdict": verdict["verdict"] if verdict else None,
            "finding_count": len(verdict["findings"]) if verdict else sum(
                len(m["verdict"]["findings"]) for m in group["members"] if m["verdict"]),
            "source_finding_count": verdict["source_finding_count"] if verdict else None,
            "current_member": next((m["member_id"] for m in group["members"] if m["state"] == "running"), None),
            "members": [member_summary(m) for m in group["members"]],
            "created_at": group["created_at"], "finished_at": group["finished_at"]}
    if group["cross_review"]:
        initial_count = sum(m["state"] == "completed" for m in group["members"])
        responses = [m["response"] or {} for m in group["members"]]
        view.update(cross_review=True, phase="response" if initial_count == len(group["members"]) else "initial",
                    initial_completed=initial_count,
                    response_completed=sum(m["response_state"] == "completed" for m in view["members"]),
                    response_count=sum(m["response_count"] for m in view["members"]))
        if view["phase"] == "response":
            view["current_member"] = next((m["member_id"] for m, r in zip(group["members"], responses)
                                           if r.get("state") == "running"), None)
    return view


def observed_group(store, group: dict) -> dict:
    if group["state"] == "running":
        from ato.executor import _is_run_live
        if not _is_run_live(store.get_run(group["run_id"])):
            return {**group, "state": "incomplete", "error": group["error"] or "OWNER_NOT_LIVE"}
    return group


def status(store, task: dict) -> dict:
    cfg = effective_reviewer(task, task["spec"])
    group = store.review_group(task["id"])
    view = group_summary(group) if group else {"state": "not_started", "complete": False, "verdict": None}
    # An old aggregate remains historical evidence, never approval of a new config.
    view.update(policy=cfg["policy"], execution="sequential", history_operation="ato_reviews",
                config_matches=bool(group and group["config_sha256"] == digest(cfg)),
                configured_members=[{"id": m["id"], "agent": m["agent"], "session_mode": m["session_mode"],
                                     "timeout_seconds": m.get("timeout_seconds"),
                                     "timeout_source": task.get("reviewer_sources", {}).get(m["id"], "unknown" if "timeout_seconds" in m else None),
                                     "checklist_count": len(m["checklist"])} for m in cfg["members"]])
    if cfg.get("cross_review"):
        view["cross_review"] = True
        if not group:
            view.update(phase="initial", current_member=None, initial_completed=0, response_completed=0, response_count=0)
    if group and (not view["config_matches"] or (group["run_id"] != task["active_run_id"] and task["status"] != "completed")):
        view.update(historical_verdict=view["verdict"], verdict=None, complete=False,
                    state="config_changed" if not view["config_matches"] else "not_started_for_run")
    view["run_completed"] = bool(group and completed_review_run(store, group))
    view["approval_usable"] = bool(view["run_completed"] and view["complete"] and view["config_matches"]
                                  and view["verdict"] == "approve" and task["status"] == "completed"
                                  and (task.get("product") or {}).get("product_id") == group["product_id"]
                                  and (not cfg.get("cross_review") or panel_approval_valid(group, cfg)))
    if group and group["state"] == "running":
        from ato.executor import _is_run_live
        if not _is_run_live(store.get_run(group["run_id"])):
            view.update(state="incomplete", complete=False, verdict=None, error=group["error"] or "OWNER_NOT_LIVE")
    return public(view, _public_context(task, group) if group else task)


def reviews(store, task_id: str, *, group_id=None, member_id=None, review_id=None, section="groups", cursor=0, limit=20) -> dict:
    """Stable ID cursor for groups; immutable-array offset for selected evidence."""
    task = store.get_task(task_id)
    require(type(cursor) is int and 0 <= cursor <= 2**63 - 1 and type(limit) is int and 1 <= limit <= 20, "USAGE")
    require(section in REVIEW_SECTIONS, "USAGE")
    require(group_id is None or (type(group_id) is int and 1 <= group_id <= 2**63 - 1), "USAGE")
    if section == "legacy" or review_id is not None:
        require(group_id is None and member_id is None, "USAGE")
        return legacy_reviews(store, task, review_id=review_id, section=section, cursor=cursor, limit=limit)
    if group_id is None:
        require(section == "groups" and member_id is None, "USAGE")
        ids, total = store.review_group_ids(task_id, cursor=cursor, limit=limit + 1)
        rows = [group_summary(observed_group(store, store.review_group(task_id, gid))) for gid in ids[:limit]]
        next_cursor = ids[limit - 1] if len(ids) > limit else None
        return public({"task_id": task_id, "section": section, "items": rows, "total": total,
                       "next_cursor": next_cursor}, task)
    group = store.review_group(task_id, group_id)
    require(group is not None, "NOT_FOUND")
    group = observed_group(store, group)
    task = _public_context(task, group)
    member = next((m for m in group["members"] if m["member_id"] == member_id), None)
    require(member_id is None or member is not None, "NOT_FOUND")
    require(member_id is None or section != "groups", "USAGE")
    if section == "groups":
        items = [group_summary(group)]
        metadata = {}
    elif section == "members":
        selected = [member] if member else group["members"]
        items = [{**member_summary(m, include_assessments=True), "config": m["config"],
                  "summary": (m["verdict"] or {}).get("summary"),
                  "checked_item_count": len((m["verdict"] or {}).get("checked_items", [])),
                  "residual_risk_count": len((m["verdict"] or {}).get("residual_risks", []))} for m in selected]
        metadata = {}
    elif section == "responses":
        require(group["cross_review"], "USAGE", detail="responses requires a cross-review group.")
        items = []
        for m in ([member] if member else group["members"]):
            receipt = _public_response_receipt(m)
            if receipt:
                peer = group["members"][1 - m["position"]]["member_id"]
                items.extend({**reply, "member_id": m["member_id"], "peer_member_id": peer}
                             for reply in receipt["responses"])
        metadata = {}
    else:
        revised = section.startswith("revised_")
        if revised:
            require(group["cross_review"] and member is not None, "USAGE",
                    detail="Revised verdict sections require a cross-review group and member ID.")
            receipt = _public_response_receipt(member)
            verdict = receipt["verdict"] if receipt else None
        else:
            verdict = (member or group)["verdict"]
        require(verdict is not None, "INVALID_EVIDENCE", task_id,
                detail="The selected verdict has no receipt." if revised else
                       "No complete aggregate; select a member to read partial evidence.")
        items = verdict[section.removeprefix("revised_")]
        metadata = {"verdict": verdict["verdict"], "summary": verdict["summary"], **assessment_fields(verdict)}
    rows = items[cursor:cursor + limit]
    next_cursor = cursor + len(rows) if cursor + len(rows) < len(items) else None
    return public({"task_id": task_id, "group_id": group_id, "member_id": member_id, "section": section,
                   "items": rows, "total": len(items), "next_cursor": next_cursor, **metadata}, task)


def legacy_reviews(store, task, *, review_id, section, cursor, limit):
    """The old reviews table stays available without exposing session IDs."""
    require(review_id is None or (type(review_id) is int and 1 <= review_id <= 2**63 - 1), "USAGE")
    metadata = {}
    with store.tx(write=False) as con:
        if review_id is None:
            rows = con.execute("""SELECT * FROM reviews WHERE task_id = ? AND reviewer_kind != 'panel'
                                  AND id > ? ORDER BY id LIMIT ?""", (task["id"], cursor, limit + 1)).fetchall()
            total = con.execute("SELECT COUNT(*) FROM reviews WHERE task_id = ? AND reviewer_kind != 'panel'",
                                (task["id"],)).fetchone()[0]
            items = []
            for row in rows[:limit]:
                verdict = json.loads(row["verdict_json"])
                items.append({"review_id": row["id"], "run_id": row["run_id"], "round": row["round"],
                              "reviewer_kind": row["reviewer_kind"], "verdict": row["verdict"],
                              "product_id": row["product_id"], "summary": verdict["summary"],
                              "finding_count": len(verdict["findings"]), **assessment_fields(verdict)})
            next_cursor = rows[limit - 1]["id"] if len(rows) > limit else None
        else:
            require(section in ("findings", "checked_items", "residual_risks"), "USAGE")
            row = con.execute("SELECT * FROM reviews WHERE task_id = ? AND id = ? AND reviewer_kind != 'panel'",
                              (task["id"], review_id)).fetchone()
            require(row is not None, "NOT_FOUND")
            verdict = json.loads(row["verdict_json"])
            metadata = {"run_id": row["run_id"], "product_id": row["product_id"], **assessment_fields(verdict)}
            data = verdict[section]
            items, total = data[cursor:cursor + limit], len(data)
            next_cursor = cursor + len(items) if cursor + len(items) < total else None
    return public({"task_id": task["id"], "review_id": review_id, "section": section,
                   "items": items, "total": total, "next_cursor": next_cursor, **metadata}, task)
