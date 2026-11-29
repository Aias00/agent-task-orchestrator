"""Durable node command receipts, a pinned instance identity and per-task OS locks."""
from contextlib import closing, contextmanager
import fcntl
import json
from pathlib import Path
import sqlite3

from ato import config
from ato.spec import new_id, require, require_id


class NodeJournal:
    def __init__(self, directory):
        self.directory = config.ensure_private_dir(Path(directory))
        self.path = self.directory / "node-journal.db"
        with closing(sqlite3.connect(self.path, timeout=10)) as con:
            con.execute("PRAGMA journal_mode=WAL")
        with self.tx() as con:
            version = con.execute("PRAGMA user_version").fetchone()[0]
            require(version in (0, 1), "CLUSTER_SCHEMA_MISMATCH")
            con.executescript("""
                CREATE TABLE IF NOT EXISTS identity(id INTEGER PRIMARY KEY CHECK(id=1), instance TEXT NOT NULL, cluster_id TEXT, node_id TEXT);
                CREATE TABLE IF NOT EXISTS commands(
                    id TEXT PRIMARY KEY, task_id TEXT NOT NULL, digest TEXT NOT NULL,
                    state TEXT NOT NULL, run_id TEXT, previous_run_id TEXT, result TEXT);
                CREATE TABLE IF NOT EXISTS fences(task_id TEXT PRIMARY KEY, version INTEGER NOT NULL, epoch INTEGER NOT NULL);
            """)
            con.execute("INSERT OR IGNORE INTO identity(id,instance) VALUES(1, ?)", (new_id("node"),))
            self.instance_id = con.execute("SELECT instance FROM identity WHERE id=1").fetchone()[0]
            con.execute("PRAGMA user_version=1")
        self.path.chmod(0o600)

    def bind(self, cluster_id, node_id):
        with self.tx() as con:
            row = con.execute("SELECT * FROM identity WHERE id=1").fetchone()
            require(row["cluster_id"] is None or (row["cluster_id"] == cluster_id and row["node_id"] == node_id),
                    "BINDING_CHANGED")
            con.execute("UPDATE identity SET cluster_id=?,node_id=? WHERE id=1", (cluster_id, node_id))

    @contextmanager
    def tx(self, *, write=True):
        con = sqlite3.connect(self.path.absolute().as_uri() + ("?mode=rw" if write else "?mode=ro"),
                              uri=True, timeout=10)
        con.row_factory = sqlite3.Row
        try:
            if write:
                con.execute("PRAGMA synchronous=FULL")
            con.execute("BEGIN IMMEDIATE" if write else "BEGIN")
            yield con
            con.commit()
        finally:
            con.close()

    @contextmanager
    def lock(self, task_id):
        require_id(task_id, "task")
        with (self.directory / (task_id + ".lock")).open("a+b") as fh:
            # A timed-out RPC must not leave an unbounded queue of blocked request threads.
            try:
                fcntl.flock(fh, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                from ato.spec import TaskError
                raise TaskError("BUSY") from None
            try:
                yield
            finally:
                fcntl.flock(fh, fcntl.LOCK_UN)

    def get(self, command):
        with self.tx(write=False) as con:
            row = con.execute("SELECT * FROM commands WHERE id=?", (command["command_id"],)).fetchone()
            if row is None:
                return None
            require(row["digest"] == command["digest"] and row["task_id"] == command["task_id"], "IDEMPOTENCY_CONFLICT")
            result = dict(row)
            result["result"] = json.loads(result["result"]) if result["result"] else None
            return result

    def last_run(self, task_id):
        with self.tx(write=False) as con:
            row = con.execute("""SELECT run_id FROM commands WHERE task_id=? AND run_id IS NOT NULL
                               ORDER BY rowid DESC LIMIT 1""", (task_id,)).fetchone()
            return row["run_id"] if row else None

    def record_fence(self, task_id, epoch, version):
        """Only after PostgreSQL validation; also reject an authority restored behind this node."""
        with self.tx() as con:
            old = con.execute("SELECT * FROM fences WHERE task_id=?", (task_id,)).fetchone()
            require(old is None or (epoch >= old["epoch"] and version >= old["version"]), "LEASE_LOST")
            con.execute("""INSERT INTO fences VALUES(?,?,?) ON CONFLICT(task_id) DO UPDATE SET
                         version=excluded.version,epoch=excluded.epoch""", (task_id, version, epoch))

    def reserve(self, command, epoch, previous_run_id=None):
        with self.tx() as con:
            old = con.execute("SELECT * FROM fences WHERE task_id=?", (command["task_id"],)).fetchone()
            require(old is None or (epoch >= old["epoch"] and (command["kind"] in {"answer", "accept"} or command["version"] >= old["version"])), "LEASE_LOST")
            con.execute("""INSERT INTO fences VALUES(?,?,?) ON CONFLICT(task_id) DO UPDATE SET
                         version=excluded.version,epoch=excluded.epoch""", (command["task_id"], max(command["version"], old["version"] if old else 0), epoch))
            con.execute("INSERT INTO commands(id,task_id,digest,state,previous_run_id) VALUES(?,?,?,'reserved',?)",
                        (command["command_id"], command["task_id"], command["digest"], previous_run_id))

    def prepared(self, command_id, run_id):
        with self.tx() as con:
            con.execute("UPDATE commands SET state='launching',run_id=? WHERE id=?", (run_id, command_id))

    def finish(self, command_id, result):
        with self.tx() as con:
            con.execute("UPDATE commands SET state='recorded',result=? WHERE id=?", (json.dumps(result), command_id))
