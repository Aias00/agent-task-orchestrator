"""Frozen workflow specifications. Validation has no execution side effects."""
from __future__ import annotations

from copy import deepcopy
from pathlib import Path

from ato.spec import (ID_TOKEN, MAX_CHILDREN, MAX_PARALLEL_CHILDREN, MAX_SPEC_BYTES, PARENT_CHILD_REQUIRED,
                      PARENT_SPEC_REQUIRED, NormalizedSpec, _fields, canonical_json, normalize_spec_document,
                      require, require_explicit_timeouts, sha256_bytes)

FINAL = "__final__"


def normalize(repo, raw: dict, *, alias: str | None = None, spec_directory=None, cluster=False) -> dict:
    placement = ("integration_node_id", "final_node_id") if cluster else ()
    _fields(raw, (*PARENT_SPEC_REQUIRED, *placement),
            ("reviewer", "guardrails"), code="INVALID_SPEC")
    require(type(raw["schema_version"]) is int and raw["schema_version"] == 1, "UNSUPPORTED_VERSION")
    require(len(canonical_json(raw)) <= MAX_SPEC_BYTES, "INVALID_SPEC")
    require(type(raw["max_parallel"]) is int and 1 <= raw["max_parallel"] <= MAX_PARALLEL_CHILDREN, "INVALID_SPEC")
    require(isinstance(raw["children"], list) and 1 <= len(raw["children"]) <= MAX_CHILDREN, "INVALID_SPEC")
    if alias is not None:
        require(raw["repo"] == alias, "INVALID_REPO")
    parent_raw = {"schema_version": 1, "repo": str(repo) if alias else raw["repo"],
                  "base_ref": raw["base_ref"], "worker_contract": raw["worker_contract"],
                  "reviewer": raw.get("reviewer")}
    if "guardrails" in raw:
        parent_raw["guardrails"] = raw["guardrails"]
    require_explicit_timeouts(parent_raw)  # Explicit on *every* transport, including CLI.
    parent = normalize_spec_document(repo, parent_raw, spec_directory=spec_directory or Path(repo))
    contract = parent.document["worker_contract"]
    require(not contract.get("commit_on_completion"), "HOST_GIT_SCOPE_UNSUPPORTED")
    require(not (contract.get("permissions") or {}).get("writable_roots"), "FORBIDDEN")
    contract["permissions"] = {**(contract.get("permissions") or {}), "writable_roots": []}
    nodes, seen = [], set()
    for item in raw["children"]:
        placement = ("execution_node_id",) if cluster else ()
        _fields(item, (*PARENT_CHILD_REQUIRED, *placement), ("reviewer",), code="INVALID_SPEC")
        name = item["child_key"]
        require(isinstance(name, str) and ID_TOKEN.fullmatch(name) is not None and name not in seen,
                "INVALID_SPEC")
        seen.add(name)
        deps = item["depends_on"]
        require(isinstance(deps, list) and len(deps) <= MAX_CHILDREN
                and all(isinstance(d, str) for d in deps) and len(set(deps)) == len(deps), "INVALID_SPEC")
        child_raw = {**parent_raw, "base_ref": parent.document["base_ref"],
                     "worker_contract": deepcopy(item["worker_contract"]), "reviewer": item.get("reviewer")}
        require_explicit_timeouts(child_raw)
        child = normalize_spec_document(repo, child_raw, spec_directory=spec_directory or Path(repo)).document
        cc = child["worker_contract"]
        require(not cc.get("commit_on_completion"), "HOST_GIT_SCOPE_UNSUPPORTED")
        # Free text cannot be proven to be a subset. In v1 the authorization is inherited verbatim.
        require(cc["authorization"] == contract["authorization"], "FORBIDDEN")
        cp = {**contract["permissions"], **(cc.get("permissions") or {})}
        require(not cp.get("writable_roots"), "FORBIDDEN")
        require(cp.get("network_access") is not True or contract["permissions"].get("network_access") is True,
                "FORBIDDEN")
        require(contract["sandbox"] != "read-only" or cc["sandbox"] == "read-only", "FORBIDDEN")
        require(not (cc["agent"]["kind"] == "codex" and cc["sandbox"] == "read-only"
                     and cp.get("network_access") is True), "UNSUPPORTED_CAPABILITY")
        cc["permissions"] = cp
        # The parent objective/scope remain visible constraints, not ambient session knowledge.
        cc["scope"] = "Parent objective: " + contract["objective"] + "\nParent scope: " + contract["scope"] + "\nChild scope: " + cc["scope"]
        entry = {"id": name, "depends_on": sorted(deps), "spec": child}
        if cluster:
            entry["node_id"] = item["execution_node_id"]
        nodes.append(entry)
    require(all(set(n["depends_on"]) <= seen and n["id"] not in n["depends_on"] for n in nodes), "INVALID_SPEC")
    order, remaining = [], {n["id"]: n for n in nodes}
    while remaining:
        ready = sorted(k for k, n in remaining.items() if set(n["depends_on"]) <= set(order))
        require(bool(ready), "INVALID_SPEC", detail="Task dependencies contain a cycle.")
        for name in ready:
            order.append(name)
            del remaining[name]
    # This task only verifies the integrated product; it never calls a worker provider.
    contract["max_attempts"] = 1
    parent.document["worker_contract"] = contract
    doc = {"schema_version": 1, "repo_root": parent.repository.root, "repo_key": parent.repository.key,
           "base_commit": parent.document["base_ref"], "parent": parent.document,
           "max_parallel": raw["max_parallel"], "failure_policy": "continue_independent",
           "order": order, "nodes": sorted(nodes, key=lambda n: order.index(n["id"]))}
    require(len(canonical_json(doc)) <= 4 * MAX_SPEC_BYTES, "INVALID_SPEC")
    return doc


def digest(document: dict) -> str:
    return sha256_bytes(canonical_json(document))


def require_local_dsh_workers(document: dict, *, env=None) -> None:
    from ato.adapters.dsh import doctor, require_worker

    workers = [node["spec"]["worker_contract"] for node in document["nodes"]]
    dsh = [contract for contract in workers if contract["agent"]["kind"] == "dsh"]
    if dsh:
        facts = doctor(probe=True, env=env, modes=sorted({contract["sandbox"] for contract in dsh}))
        for contract in dsh:
            require_worker(contract, facts=facts, env=env)


def task_spec(document: dict, base: str) -> NormalizedSpec:
    from ato.spec import Repository
    doc = deepcopy(document)
    doc["base_ref"] = base
    data = canonical_json(doc)
    reviewer = doc.get("reviewer") or {}
    return NormalizedSpec(Repository(doc["repo"], doc["repo_key"]), doc, data, sha256_bytes(data),
                          timeout_source="spec", reviewer_timeout_source="spec" if reviewer else None,
                          reviewer_member_timeout_sources={m["id"]: "spec" for m in reviewer.get("members", [])} or None)
