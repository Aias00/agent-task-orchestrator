"""Frozen workflow specifications. Validation has no execution side effects."""
from __future__ import annotations

from copy import deepcopy
from pathlib import Path

from ato.spec import (ID_TOKEN, MAX_SPEC_BYTES, NormalizedSpec, _fields, canonical_json,
                      normalize_spec_document, require, sha256_bytes)
from ato.server.spec_schema import require_mcp_timeouts

FINAL = "__final__"
MAX_NODES = 64


def normalize(repo, raw: dict, *, alias: str | None = None) -> dict:
    _fields(raw, ("schema_version", "repo", "base_ref", "parent", "nodes", "max_parallel"),
            ("reviewer", "guardrails"), code="INVALID_SPEC")
    require(type(raw["schema_version"]) is int and raw["schema_version"] == 1, "UNSUPPORTED_VERSION")
    require(len(canonical_json(raw)) <= MAX_SPEC_BYTES, "INVALID_SPEC")
    require(type(raw["max_parallel"]) is int and 1 <= raw["max_parallel"] <= 16, "INVALID_SPEC")
    require(isinstance(raw["nodes"], list) and 1 <= len(raw["nodes"]) <= MAX_NODES, "INVALID_SPEC")
    if alias is not None:
        require(raw["repo"] == alias, "INVALID_REPO")
    parent_raw = {"schema_version": 1, "repo": str(repo) if alias else raw["repo"],
                  "base_ref": raw["base_ref"], "worker_contract": raw["parent"],
                  "reviewer": raw.get("reviewer")}
    if "guardrails" in raw:
        parent_raw["guardrails"] = raw["guardrails"]
    require_mcp_timeouts(parent_raw)  # Explicit on *every* transport, including CLI.
    parent = normalize_spec_document(repo, parent_raw, spec_directory=Path(repo))
    contract = parent.document["worker_contract"]
    require(not (contract.get("permissions") or {}).get("writable_roots"), "FORBIDDEN")
    contract["permissions"] = {**(contract.get("permissions") or {}), "writable_roots": []}
    nodes, seen = [], set()
    for item in raw["nodes"]:
        _fields(item, ("id", "depends_on", "worker_contract"), ("reviewer", "backend"), code="INVALID_SPEC")
        name = item["id"]
        require(isinstance(name, str) and ID_TOKEN.fullmatch(name) is not None and name not in seen,
                "INVALID_SPEC")
        seen.add(name)
        require(item.get("backend", "local") == "local", "UNSUPPORTED_CAPABILITY",
                detail="Remote workflow backends are not connected; no local fallback is permitted.")
        deps = item["depends_on"]
        require(isinstance(deps, list) and len(deps) <= MAX_NODES
                and all(isinstance(d, str) for d in deps) and len(set(deps)) == len(deps), "INVALID_SPEC")
        child_raw = {**parent_raw, "base_ref": parent.document["base_ref"],
                     "worker_contract": deepcopy(item["worker_contract"]), "reviewer": item.get("reviewer")}
        require_mcp_timeouts(child_raw)
        child = normalize_spec_document(repo, child_raw, spec_directory=Path(repo)).document
        cc = child["worker_contract"]
        # Free text cannot be proven to be a subset. In v1 the authorization is inherited verbatim.
        require(cc["authorization"] == contract["authorization"], "FORBIDDEN")
        cp = {**contract["permissions"], **(cc.get("permissions") or {})}
        require(not cp.get("writable_roots"), "FORBIDDEN")
        require(cp.get("network_access") is not True or contract["permissions"].get("network_access") is True,
                "FORBIDDEN")
        require(contract["sandbox"] != "read-only" or cc["sandbox"] == "read-only", "FORBIDDEN")
        # Do not claim enforcement that the existing adapter does not implement.
        require("network_access" not in cp or cc["agent"]["kind"] in {"codex", "cursor"},
                "UNSUPPORTED_CAPABILITY", detail="This worker adapter cannot enforce explicit network permissions.")
        require(not (cc["agent"]["kind"] == "codex" and cc["sandbox"] == "read-only"
                     and cp.get("network_access") is True), "UNSUPPORTED_CAPABILITY")
        cc["permissions"] = cp
        # The parent objective/scope remain visible constraints, not ambient session knowledge.
        cc["scope"] = "Parent objective: " + contract["objective"] + "\nParent scope: " + contract["scope"] + "\nChild scope: " + cc["scope"]
        nodes.append({"id": name, "depends_on": sorted(deps), "backend": "local", "spec": child})
    require(all(set(n["depends_on"]) <= seen and n["id"] not in n["depends_on"] for n in nodes), "INVALID_SPEC")
    order, remaining = [], {n["id"]: n for n in nodes}
    while remaining:
        ready = sorted(k for k, n in remaining.items() if set(n["depends_on"]) <= set(order))
        require(bool(ready), "INVALID_SPEC", detail="Workflow dependencies contain a cycle.")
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


def task_spec(document: dict, base: str) -> NormalizedSpec:
    from ato.spec import Repository
    doc = deepcopy(document)
    doc["base_ref"] = base
    data = canonical_json(doc)
    reviewer = doc.get("reviewer") or {}
    return NormalizedSpec(Repository(doc["repo"], doc["repo_key"]), doc, data, sha256_bytes(data),
                          timeout_source="spec", reviewer_timeout_source="spec" if reviewer else None,
                          reviewer_member_timeout_sources={m["id"]: "spec" for m in reviewer.get("members", [])} or None)
