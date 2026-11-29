"""Private controller-side ATO request journal. All MCP calls are made by DSH."""

import argparse
from contextlib import closing
import json
import os
from pathlib import Path
import re
import sqlite3
import stat
import sys
import uuid


OPERATIONS = ("submit", "stop", "resume", "resolve")
REQUEST_ID = re.compile(r"(?:submit|stop|resume|resolve)-[0-9a-f]{32}")
TASK_ID = re.compile(r"task-[0-9a-f]{32}")


def encode(value):
    return json.dumps(value, ensure_ascii=True, allow_nan=False, separators=(",", ":"))


def unique_object(items):
    result = dict(items)
    if len(result) != len(items):
        raise ValueError("Duplicate JSON key")
    return result


def prepare(db, options, arguments):
    if not isinstance(arguments, dict) or "request_id" in arguments:
        raise ValueError("Pass a JSON argument object without request_id")
    task_id = arguments.get("task_id")
    if options.operation != "submit" and not valid_task_id(task_id):
        raise ValueError("Control operations require a task_id")
    request_id = f"{options.operation}-{uuid.uuid4().hex}"
    arguments["request_id"] = request_id
    db.execute("INSERT INTO intents VALUES (?, ?, ?, ?, ?, 'prepared', ?, NULL)",
               (request_id, options.service, options.principal, options.operation, encode(arguments), task_id))
    return {"request_id": request_id, "arguments": arguments}


def valid_task_id(value):
    return isinstance(value, str) and TASK_ID.fullmatch(value) is not None


def record(db, row, receipt):
    if receipt is None:
        if row["outcome"] == "prepared":
            db.execute("UPDATE intents SET outcome = 'unknown' WHERE request_id = ?", (row["request_id"],))
        return
    if (not isinstance(receipt, dict) or set(receipt) != {"schema_version", "ok", "data", "error"}
            or type(receipt["schema_version"]) is not int or receipt["schema_version"] != 1):
        raise ValueError("Expected the ATO schema_version 1 envelope or null")

    if receipt["ok"] is True and isinstance(receipt["data"], dict) and receipt["error"] is None:
        task_id = receipt["data"].get("task_id")
        if not valid_task_id(task_id):
            raise ValueError("Successful receipt requires data.task_id")
        outcome, error_code = "resolved", None
    elif receipt["ok"] is False and isinstance(receipt["error"], dict) and receipt["data"] is None:
        error = receipt["error"]
        if set(error) != {"code", "message", "task_id"} or not isinstance(error["message"], str):
            raise ValueError("Invalid ATO error envelope")
        task_id = error["task_id"]
        error_code = error["code"]
        if not isinstance(error_code, str) or not re.fullmatch(r"[A-Z][A-Z0-9_]*", error_code):
            raise ValueError("Invalid ATO error code")
        if task_id is not None and not valid_task_id(task_id):
            raise ValueError("Invalid ATO error task_id")
        outcome = {
            "REQUEST_UNRESOLVED": "unresolved",
            "IDEMPOTENCY_CONFLICT": "unresolved",
            "BODY_TOO_LARGE": "unknown",
            "CLUSTER_UNAVAILABLE": "unknown",
            "INTERNAL_ERROR": "unknown",
        }.get(error_code, "resolved")
        if outcome == "resolved" and row["outcome"] in {"unknown", "unresolved"}:
            outcome = row["outcome"]
    else:
        raise ValueError("Invalid ATO envelope")

    # Keep known evidence when a parallel or late replay has a weaker outcome.
    if row["outcome"] == "resolved" or (row["outcome"] == "unresolved" and outcome == "unknown"):
        return
    db.execute("UPDATE intents SET outcome = ?, task_id = ?, error_code = ? WHERE request_id = ?",
               (outcome, task_id or row["task_id"], error_code, row["request_id"]))


def dispatch(db, options, payload):
    if options.action == "prepare":
        return prepare(db, options, payload)
    if options.action == "list":
        return [dict(row) for row in db.execute("""
            SELECT request_id, service, principal, operation, outcome, task_id, error_code
            FROM intents ORDER BY rowid DESC
        """)]

    if not REQUEST_ID.fullmatch(options.request_id):
        raise ValueError("Invalid controller request_id")
    row = db.execute("SELECT * FROM intents WHERE request_id = ?", (options.request_id,)).fetchone()
    if row is None:
        raise ValueError("Intent not found")
    if options.action == "record":
        record(db, row, payload)
        row = db.execute("SELECT * FROM intents WHERE request_id = ?", (options.request_id,)).fetchone()
    return {**dict(row), "arguments": json.loads(row["arguments"])}


def private_path(path, *, directory):
    info = path.lstat()
    expected = stat.S_ISDIR if directory else stat.S_ISREG
    if not expected(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o077:
        raise ValueError("Store paths must be owner-only directories and regular files")


def run(options):
    if not options.store.is_absolute():
        raise ValueError("Use an absolute --store path in the private controller workspace")
    os.umask(0o077)
    private_path(options.store.parent, directory=True)
    try:
        private_path(options.store, directory=False)
    except FileNotFoundError:
        if options.action != "prepare":
            raise ValueError("Intent store not found") from None

    write = options.action in {"prepare", "record"}
    payload = json.load(sys.stdin, object_pairs_hook=unique_object) if write else None
    with closing(sqlite3.connect(options.store, timeout=10, isolation_level=None)) as db:
        db.row_factory = sqlite3.Row
        db.execute("PRAGMA synchronous = EXTRA")
        with db:
            db.execute("BEGIN IMMEDIATE" if write else "BEGIN")
            if options.action == "prepare":
                db.execute("""CREATE TABLE IF NOT EXISTS intents (
                    request_id TEXT PRIMARY KEY, service TEXT NOT NULL, principal TEXT NOT NULL,
                    operation TEXT NOT NULL, arguments TEXT NOT NULL, outcome TEXT NOT NULL,
                    task_id TEXT, error_code TEXT)""")
            result = dispatch(db, options, payload)
        print(encode(result))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--store", required=True, type=Path)
    commands = parser.add_subparsers(dest="action", required=True)
    prepare_args = commands.add_parser("prepare", help="Save a new operation and its stdin JSON arguments")
    prepare_args.add_argument("service", help="Operator-provided identity of the persistent ATO service")
    prepare_args.add_argument("principal", help="ATO principal name")
    prepare_args.add_argument("operation", choices=OPERATIONS)
    commands.add_parser("list", help="List intent metadata and known task IDs")
    commands.add_parser("show", help="Read saved arguments for recovery").add_argument("request_id")
    commands.add_parser("record", help="Store a stdin ATO envelope or null for unknown delivery").add_argument("request_id")
    try:
        run(parser.parse_args())
    except (ValueError, OSError, sqlite3.Error) as error:
        parser.exit(1, f"Intent store: {error}\n")


if __name__ == "__main__":
    main()
