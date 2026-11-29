"""Submission contract shared by task discovery and dispatch."""
from ato.server.spec_schema import ALIAS, array, integer, schema, task_spec_schema, text

PARENT_FIELDS = {"children", "max_parallel", "integration_node_id", "final_node_id"}


def is_parent_spec(raw):
    return bool(PARENT_FIELDS & raw.keys())


def submission_schema(*, mcp, cluster=False):
    single = task_spec_schema(mcp=mcp)
    task = task_spec_schema(mcp=True)
    fields = task["properties"]
    key = text(128, pattern="^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$")
    child = schema({"child_key": key, "depends_on": array(key, 64, uniqueItems=True),
                    "worker_contract": fields["worker_contract"], "reviewer": fields["reviewer"]},
                   ("child_key", "depends_on", "worker_contract"))
    properties = {name: fields[name] for name in
                  ("schema_version", "repo", "base_ref", "worker_contract", "reviewer", "guardrails")}
    properties["worker_contract"] = {**fields["worker_contract"],
        "description": "Parent constraints and final acceptance. This contract launches no generating worker."}
    properties.update(children=array(child, 64, 1), max_parallel=integer(1, 16))
    required = ["schema_version", "repo", "base_ref", "worker_contract", "children", "max_parallel"]
    if cluster:
        commit = text(64, pattern="^(?:[0-9a-f]{40}|[0-9a-f]{64})$")
        single["properties"]["base_ref"] = properties["base_ref"] = commit
        properties.update(integration_node_id=ALIAS, final_node_id=ALIAS)
        required += ["integration_node_id", "final_node_id"]
        child["properties"]["execution_node_id"] = ALIAS
        child["required"].append("execution_node_id")
    parent = schema(properties, required)
    return {**schema({**properties, **single["properties"]}, single["required"]), "oneOf": [single, parent],
            "description": "A standalone task or a parent task with children and explicit execution timeouts."}
