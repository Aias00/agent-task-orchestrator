"""Identity of a parent task persisted by its execution authority."""
import uuid

from ato.spec import require, require_id, valid_id


def new_parent_id():
    # Separate minted IDs from standalone UUID4 IDs. No bits encode the backend.
    return "task-" + uuid.uuid5(uuid.uuid4(), "ato/parent").hex


def current_parent(row):
    return valid_id(row["id"], "task")


def require_parent(row, backend=None):
    require(current_parent(row), "LEGACY_TASK_STATE")
    require_id(row["id"], "task")
    version = row["state"].get("format_version")
    require(type(version) is int and version == 1 and "graph_revisions" not in row["state"], "UNSUPPORTED_VERSION")
    binding = row["state"].get("backend")
    require(binding in {"local", "cluster"} and (backend is None or binding == backend), "STATE_CORRUPT")
    return row
