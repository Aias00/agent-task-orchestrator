"""Durable intent-before-effect journal. Pending is unresolved, never a replay lease."""
from __future__ import annotations

from contextlib import closing, contextmanager
import json
import os
from pathlib import Path
import sqlite3
import time

from ato import config
from ato.spec import TaskError, canonical_json, require, sha256_bytes
from ato.store import SQLITE_BUSY_TIMEOUT, _retry


def request_arguments(args, *, repository=None):
    result = {key: value for key, value in args.items() if key != "request_id"}
    if repository is not None:
        result["repository_binding"] = {"root": repository.root, "key": repository.key}
    return result


class Journal:
    @classmethod
    def for_task_db(cls, path: Path):
        return cls(path.parent / "transport-requests.db")

    def __init__(self, path: Path):
        self.path = path
        config.ensure_private_dir(path.parent)
        # Establish private permissions before SQLite can put anything in the file.
        fd = os.open(path, os.O_CREAT | os.O_RDWR, 0o600)
        os.close(fd)
        os.chmod(path, 0o600)

        def initialize():
            with self.connection() as con:
                if con.execute("PRAGMA journal_mode").fetchone()[0] != "wal":
                    require(con.execute("PRAGMA journal_mode=WAL").fetchone()[0] == "wal", "STATE_CORRUPT")
                con.execute("""CREATE TABLE IF NOT EXISTS requests (
                    principal TEXT NOT NULL, key_hash TEXT NOT NULL, args_hash TEXT NOT NULL,
                    operation TEXT NOT NULL, task_id TEXT, state TEXT NOT NULL,
                    result_json TEXT, created_at REAL NOT NULL,
                    PRIMARY KEY(principal, key_hash))""")

        _retry(initialize)

    @contextmanager
    def connection(self):
        with closing(sqlite3.connect(self.path, timeout=SQLITE_BUSY_TIMEOUT, isolation_level=None)) as con:
            con.row_factory = sqlite3.Row
            con.execute("PRAGMA synchronous=FULL")
            yield con

    def _lookup(self, principal, key_hash):
        def read():
            with self.connection() as con:
                return con.execute("SELECT * FROM requests WHERE principal=? AND key_hash=?",
                                   (principal, key_hash)).fetchone()
        return _retry(read)

    def perform(self, principal: str, key: str, operation: str, args: dict, task_id: str | None, effect,
                *, prepare=None, recover=None, retry_safe=False):
        key_hash = sha256_bytes(key.encode())
        digest = sha256_bytes(canonical_json({"operation": operation, "arguments": args}))
        row = self._lookup(principal, key_hash)
        if row is None and prepare is not None:
            # Preflight may inspect another database or the repository. It holds no journal lock.
            try:
                prepare()
            except TaskError:
                # Another caller may have admitted the request while preflight was running.
                row = self._lookup(principal, key_hash)
                if row is None:
                    raise

        def reserve():
            with self.connection() as con:
                with con:
                    con.execute("BEGIN IMMEDIATE")
                    existing = con.execute("SELECT * FROM requests WHERE principal=? AND key_hash=?",
                                           (principal, key_hash)).fetchone()
                    if existing is None:
                        con.execute("INSERT INTO requests VALUES (?, ?, ?, ?, ?, 'unresolved', NULL, ?)",
                                    (principal, key_hash, digest, operation, task_id, time.time()))
                    return existing

        if row is None:
            row = _retry(reserve)
        if row is not None:
            require(row["args_hash"] == digest, "IDEMPOTENCY_CONFLICT")
            if row["state"] == "complete":
                return json.loads(row["result_json"])
            if recover is None and not retry_safe:
                raise TaskError("REQUEST_UNRESOLVED", task_id=row["task_id"])
            task_id = row["task_id"]
            if recover is not None:
                effect = recover

        # Duplicates either see an unresolved intent or recover its durable parent receipt.
        # A recovery callback may only read an already-persisted effect.
        try:
            result = effect()
            encoded = canonical_json(result).decode()

            def complete():
                with self.connection() as con:
                    con.execute("UPDATE requests SET state='complete', result_json=? WHERE principal=? AND key_hash=?",
                                (encoded, principal, key_hash))

            _retry(complete)
            return result
        except TaskError:
            if retry_safe:
                raise
            raise TaskError("REQUEST_UNRESOLVED", task_id=task_id) from None
        except Exception:
            # Even an engine error may follow task/worktree creation or a delivered STOP.
            raise TaskError("REQUEST_UNRESOLVED", task_id=task_id) from None
