"""Parent submission schema and compatibility conversion shared by all transports."""
from copy import deepcopy

from ato.spec import require

_PARENT_FIELDS = {"children", "max_parallel", "integration_node_id", "final_node_id"}


def is_parent_spec(raw):
    return bool(_PARENT_FIELDS & raw.keys())


def orchestration_spec(raw):
    """Produce exactly the historical input used for the submit request digest."""
    spec = deepcopy(raw)
    require("children" in spec and isinstance(spec["children"], list)
            and "worker_contract" in spec and not {"parent", "nodes"} & spec.keys(), "INVALID_SPEC")
    spec["parent"] = spec.pop("worker_contract")
    children = spec.pop("children")
    for child in children:
        require(isinstance(child, dict) and "child_key" in child and not {"id", "node_id"} & child.keys(),
                "INVALID_SPEC")
        child["id"] = child.pop("child_key")
        if "execution_node_id" in child:
            child["node_id"] = child.pop("execution_node_id")
    spec["nodes"] = children
    return spec


def submission_schema(standalone, orchestration):
    parent = deepcopy(orchestration)
    for old, new in (("parent", "worker_contract"), ("nodes", "children")):
        parent["properties"][new] = parent["properties"].pop(old)
        parent["required"][parent["required"].index(old)] = new
    parent["properties"]["worker_contract"]["description"] = (
        "Parent authorization and final checks. Set timeout_seconds explicitly. No parent worker is launched."
    )
    child = parent["properties"]["children"]["items"]
    child["properties"].pop("backend", None)
    for old, new in (("id", "child_key"), ("node_id", "execution_node_id")):
        if old in child["properties"]:
            child["properties"][new] = child["properties"].pop(old)
            child["required"][child["required"].index(old)] = new
    child["properties"]["depends_on"]["description"] = "Sibling child_key values."
    return {**standalone, "anyOf": [standalone, parent],
            "properties": {**standalone["properties"], **parent["properties"]}, "required": [],
            "description": "Submit one standalone worker or one parent with children and explicit timeouts."}
