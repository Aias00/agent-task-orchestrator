"""Independent versioned PostgreSQL authority; SQLite is never shared between hosts.

Lock order: node (capacity admission only), task, command. Node effects additionally
hold a host-local task flock *before* the task row lock. Database time is authoritative.
"""
from __future__ import annotations

from contextlib import contextmanager
import hashlib

from ato.cluster import PROTOCOL_VERSION, SCHEMA_VERSION
from ato import runtime_control
from ato import host_git, task_material, task_status
from ato.spec import EXECUTION_POLICY, TaskError, canonical_json, new_id, require

DDL = """
CREATE SCHEMA IF NOT EXISTS ato_cluster;
CREATE TABLE IF NOT EXISTS ato_cluster.meta (
 singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
 version integer NOT NULL, cluster_id text NOT NULL, policy_sha256 text NOT NULL, policy jsonb NOT NULL
);
CREATE TABLE IF NOT EXISTS ato_cluster.nodes (
 node_id text PRIMARY KEY, capacity integer NOT NULL CHECK(capacity > 0),
 repositories jsonb NOT NULL, binding jsonb, instance_id text, heartbeat timestamptz, capabilities jsonb
);
CREATE TABLE IF NOT EXISTS ato_cluster.tasks (
 task_id text PRIMARY KEY, node_id text NOT NULL REFERENCES ato_cluster.nodes,
 repo text NOT NULL, base_commit text NOT NULL, spec_sha256 text NOT NULL,
 raw_spec jsonb NOT NULL, frozen jsonb NOT NULL, local_task_id text NOT NULL UNIQUE,
 status text NOT NULL DEFAULT 'queued', desired text NOT NULL DEFAULT 'run',
 control_version bigint NOT NULL DEFAULT 1, epoch bigint NOT NULL DEFAULT 0,
 owner_id text, lease_until timestamptz, reserved boolean NOT NULL DEFAULT true,
 snapshot jsonb, observed_at timestamptz, error text,
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 updated_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE TABLE IF NOT EXISTS ato_cluster.commands (
 command_id text PRIMARY KEY, task_id text NOT NULL REFERENCES ato_cluster.tasks,
 seq bigint GENERATED ALWAYS AS IDENTITY, kind text NOT NULL,
 principal text NOT NULL, version bigint NOT NULL, payload jsonb NOT NULL,
 digest text NOT NULL, state text NOT NULL DEFAULT 'pending', result jsonb,
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 UNIQUE(task_id, seq)
);
CREATE INDEX IF NOT EXISTS cluster_commands_pending ON ato_cluster.commands(task_id, seq)
 WHERE state IN ('pending','dispatch_unknown');
CREATE INDEX IF NOT EXISTS cluster_tasks_node ON ato_cluster.tasks(node_id) WHERE reserved;
CREATE TABLE IF NOT EXISTS ato_cluster.requests (
 cluster_id text NOT NULL, principal text NOT NULL, operation text NOT NULL, request_id text NOT NULL,
 digest text NOT NULL, receipt jsonb NOT NULL,
 PRIMARY KEY(cluster_id, principal, operation, request_id)
);
"""


COLLABORATION_DDL = """
ALTER TABLE ato_cluster.tasks ADD COLUMN IF NOT EXISTS input_publish_run text;
CREATE TABLE IF NOT EXISTS ato_cluster.task_inputs (
 task_id text NOT NULL REFERENCES ato_cluster.tasks, revision integer NOT NULL,
 record jsonb NOT NULL, PRIMARY KEY(task_id, revision)
);
"""


RUNTIME_DDL = """
ALTER TABLE ato_cluster.meta ADD COLUMN IF NOT EXISTS draining boolean NOT NULL DEFAULT false;
ALTER TABLE ato_cluster.meta ADD COLUMN IF NOT EXISTS maintenance_changed_at timestamptz;
CREATE TABLE IF NOT EXISTS ato_cluster.runtime_instances (
 instance_id text PRIMARY KEY, report jsonb NOT NULL, observed_at timestamptz NOT NULL
);
"""


def digest(value):
    return hashlib.sha256(canonical_json(value)).hexdigest()


def policy_document(policy):
    from collections.abc import Mapping
    return {key: policy_document(value) if isinstance(value, Mapping) else value
            for key, value in policy.items()}


def packed(value):
    return canonical_json(value).decode()


class ClusterStore:
    def __init__(self, dsn, cluster_id, *, policy_sha256=None, connect=None):
        self.dsn, self.cluster_id, self.policy_sha256 = dsn, cluster_id, policy_sha256
        self._connect = connect

    @contextmanager
    def tx(self, *, check=True):
        try:
            if self._connect is None:
                try:
                    import psycopg
                    from psycopg.rows import dict_row
                except ImportError:
                    raise TaskError("UNSUPPORTED_CAPABILITY", detail="Install the optional cluster extra: pip install '.[cluster]'.") from None
                con = psycopg.connect(self.dsn, row_factory=dict_row, connect_timeout=5)
            else:
                con = self._connect()
            with con:
                con.execute("SET LOCAL lock_timeout = '5s'")
                con.execute("SET LOCAL statement_timeout = '15s'")
                con.execute("SET LOCAL idle_in_transaction_session_timeout = '180s'")
                if check:
                    con.execute("SELECT pg_advisory_xact_lock_shared(817263020)")
                    meta = con.execute("SELECT * FROM ato_cluster.meta WHERE singleton").fetchone()
                    require(meta and meta["version"] == SCHEMA_VERSION and meta["cluster_id"] == self.cluster_id,
                            "CLUSTER_SCHEMA_MISMATCH")
                    require(self.policy_sha256 is None or meta["policy_sha256"] == self.policy_sha256,
                            "BINDING_CHANGED")
                yield con
        except TaskError:
            raise
        except Exception:
            # No DSN, SQL parameters, driver exception or credentials in public output.
            raise TaskError("CLUSTER_UNAVAILABLE") from None

    def initialize(self, config):
        """Explicit admin command only. Existing schemas/policies are never silently upgraded."""
        with self.tx(check=False) as con:
            con.execute("SELECT pg_advisory_xact_lock(817263019)")
            exists = con.execute("SELECT to_regclass('ato_cluster.meta') AS name").fetchone()["name"]
            if exists:
                old = con.execute("SELECT * FROM ato_cluster.meta WHERE singleton").fetchone()
                require(old and old["version"] == SCHEMA_VERSION and old["cluster_id"] == self.cluster_id,
                        "CLUSTER_SCHEMA_MISMATCH")
                require(old["policy_sha256"] == config.policy_sha256, "BINDING_CHANGED")
            con.execute(DDL)
            con.execute(COLLABORATION_DDL)
            con.execute(RUNTIME_DDL)
            from ato.cluster.workflow_store import DDL as WORKFLOW_DDL
            con.execute(WORKFLOW_DDL)
            con.execute("""INSERT INTO ato_cluster.meta(singleton,version,cluster_id,policy_sha256,policy)
                         VALUES(true,%s,%s,%s,%s::jsonb) ON CONFLICT DO NOTHING""",
                        (SCHEMA_VERSION, self.cluster_id, config.policy_sha256, packed(policy_document(config.policy))))
            for nid, node in config.nodes.items():
                con.execute("""INSERT INTO ato_cluster.nodes(node_id,capacity,repositories) VALUES(%s,%s,%s::jsonb)
                             ON CONFLICT DO NOTHING""", (nid, node["capacity"], packed(node["repositories"])))
        return {"cluster_id": self.cluster_id, "schema_version": SCHEMA_VERSION, "initialized": True,
                "policy_sha256": config.policy_sha256}

    def migrate(self):
        """Explicit offline upgrade; preserve all settled legacy records."""
        from ato.cluster.workflow_store import DDL as WORKFLOW_DDL
        with self.tx(check=False) as con:
            con.execute("SELECT pg_advisory_xact_lock(817263019)")
            con.execute("SELECT pg_advisory_xact_lock(817263020)")
            old = con.execute("SELECT * FROM ato_cluster.meta WHERE singleton FOR UPDATE").fetchone()
            require(old and old["cluster_id"] == self.cluster_id and old["version"] in (1, 2, 3, 4, SCHEMA_VERSION), "CLUSTER_SCHEMA_MISMATCH")
            require(old["policy_sha256"] == self.policy_sha256, "BINDING_CHANGED")
            require(not con.execute("""SELECT 1 FROM ato_cluster.tasks WHERE reserved OR lease_until>clock_timestamp()
                UNION ALL SELECT 1 FROM ato_cluster.commands WHERE state IN ('pending','dispatch_unknown') LIMIT 1""").fetchone(), "BUSY")
            con.execute(WORKFLOW_DDL)
            require(not con.execute("""SELECT 1 FROM ato_cluster.workflows
                WHERE lease_until>clock_timestamp() OR (id LIKE 'workflow-%'
                    AND state->>'status' NOT IN ('completed','stopped'))
                UNION ALL SELECT 1 FROM ato_cluster.workflow_slots
                UNION ALL SELECT 1 FROM ato_cluster.workflow_commands
                    WHERE state IN ('pending','executing','unknown') LIMIT 1""").fetchone(), "BUSY")
            con.execute(COLLABORATION_DDL)
            con.execute(RUNTIME_DDL)
            con.execute("UPDATE ato_cluster.meta SET version=%s WHERE singleton", (SCHEMA_VERSION,))
        return {"schema_version": SCHEMA_VERSION, "migrated": True}

    def configure(self, config, expected_policy_sha256):
        """Explicit quiescent policy replacement. Shared policy locks fence old-policy transactions."""
        with self.tx(check=False) as con:
            con.execute("SELECT pg_advisory_xact_lock(817263020)")
            old = con.execute("SELECT * FROM ato_cluster.meta WHERE singleton FOR UPDATE").fetchone()
            require(old and old["version"] == SCHEMA_VERSION and old["cluster_id"] == self.cluster_id,
                    "CLUSTER_SCHEMA_MISMATCH")
            require(old["policy_sha256"] == expected_policy_sha256, "BINDING_CHANGED")
            busy = con.execute("""SELECT 1 FROM ato_cluster.tasks WHERE reserved OR lease_until>clock_timestamp()
                UNION ALL SELECT 1 FROM ato_cluster.commands WHERE state IN ('pending','dispatch_unknown')
                UNION ALL SELECT 1 FROM ato_cluster.workflow_slots
                UNION ALL SELECT 1 FROM ato_cluster.workflows WHERE state->>'status' NOT IN ('completed','stopped')
                UNION ALL SELECT 1 FROM ato_cluster.workflow_commands WHERE state IN ('pending','executing','unknown') LIMIT 1""").fetchone()
            require(not busy, "BUSY")
            # Never discard historical node bindings. New nodes may be added; old homes remain pinned.
            for nid, previous in old["policy"]["nodes"].items():
                require(nid in config.nodes and set(previous["repositories"]) <= set(config.nodes[nid]["repositories"]),
                        "BINDING_CHANGED")
                # Adding aliases to an already pinned node needs a future binding migration, not silent repinning.
                pinned = con.execute("SELECT binding FROM ato_cluster.nodes WHERE node_id=%s", (nid,)).fetchone()
                require(not pinned["binding"] or set(previous["repositories"]) == set(config.nodes[nid]["repositories"]),
                        "BINDING_CHANGED")
            for nid, node in config.nodes.items():
                con.execute("""INSERT INTO ato_cluster.nodes(node_id,capacity,repositories) VALUES(%s,%s,%s::jsonb)
                    ON CONFLICT(node_id) DO UPDATE SET capacity=excluded.capacity,repositories=excluded.repositories,
                    heartbeat=NULL""", (nid, node["capacity"], packed(node["repositories"])))
            con.execute("UPDATE ato_cluster.meta SET policy_sha256=%s,policy=%s::jsonb WHERE singleton",
                        (config.policy_sha256, packed(policy_document(config.policy))))
        return {"cluster_id": self.cluster_id, "policy_sha256": config.policy_sha256, "configured": True}

    def ready(self):
        with self.tx():
            return {"cluster_id": self.cluster_id, "schema_version": SCHEMA_VERSION, "database": "ready"}

    def require_admission(self, con):
        row = con.execute("SELECT draining FROM ato_cluster.meta WHERE singleton FOR SHARE").fetchone()
        require(row and not row["draining"], "RUNTIME_DRAINING")

    def admission_open(self):
        with self.tx() as con:
            return not con.execute("SELECT draining FROM ato_cluster.meta WHERE singleton").fetchone()["draining"]

    def set_drain(self, principal, args):
        request = {"mode": args["mode"]}
        operation, key = "runtime_drain", args["request_id"]
        with self.tx() as con:
            self._request_lock(con, principal, operation, key)
            replay = self.request(principal, operation, key, request, con)
            if replay is not None:
                return replay
            draining = args["mode"] == "drain"
            con.execute("""UPDATE ato_cluster.meta SET draining=%s,maintenance_changed_at=clock_timestamp()
                        WHERE singleton AND draining<>%s""", (draining, draining))
            result = {"draining": draining}
            self.record_request(con, principal, operation, key, request, result)
            return result

    def record_runtime(self, instance, report):
        with self.tx() as con:
            con.execute("""INSERT INTO ato_cluster.runtime_instances(instance_id,report,observed_at)
                VALUES(%s,%s::jsonb,clock_timestamp()) ON CONFLICT(instance_id) DO UPDATE SET
                report=excluded.report,observed_at=excluded.observed_at""", (instance, packed(report)))

    def runtime_report(self):
        with self.tx() as con:
            meta = con.execute("SELECT draining,maintenance_changed_at,version FROM ato_cluster.meta WHERE singleton").fetchone()
            tasks = con.execute("""SELECT count(*) FILTER (WHERE reserved) AS reserved,
                count(*) FILTER (WHERE status IN ('queued','dispatch_unknown','reconciling','stop_requested')) AS unsettled,
                count(*) FILTER (WHERE status='waiting_input') AS waiting_human,
                count(*) FILTER (WHERE snapshot->'execution'->>'state'='unknown') AS unknown,
                count(*) FILTER (WHERE snapshot->'execution'->>'state'='active') AS active
                FROM ato_cluster.tasks""").fetchone()
            workflows = con.execute("""SELECT count(*) FILTER (WHERE state->>'status' NOT IN ('completed','stopped','blocked','waiting_input')
                    OR stop_requested AND state->>'status'<>'stopped') AS unsettled,
                count(*) FILTER (WHERE state->>'status' IN ('waiting_input','awaiting_acceptance')) AS waiting_human
                FROM ato_cluster.workflows""").fetchone()
            slots = con.execute("SELECT count(*) AS n FROM ato_cluster.workflow_slots").fetchone()["n"]
            commands = con.execute("""SELECT
                (SELECT count(*) FROM ato_cluster.commands WHERE state IN ('pending','dispatch_unknown'))+
                (SELECT count(*) FROM ato_cluster.workflow_commands WHERE state IN ('pending','executing','unknown'))
                AS n""").fetchone()["n"]
            instances = con.execute("""SELECT instance_id,report,observed_at FROM ato_cluster.runtime_instances
                WHERE observed_at > clock_timestamp()-interval '90 seconds' ORDER BY observed_at DESC LIMIT 50""").fetchall()
            nodes = con.execute("""SELECT node_id,instance_id,heartbeat,
                  CASE WHEN heartbeat>clock_timestamp()-interval '90 seconds' THEN capabilities->'runtime' END AS runtime,
                  CASE WHEN heartbeat>clock_timestamp()-interval '90 seconds' THEN capabilities->'codex_app_server' END AS codex_app_server
                  FROM ato_cluster.nodes ORDER BY node_id LIMIT 50""").fetchall()
        return {"maintenance": dict(meta), "node_protocol": PROTOCOL_VERSION,
                "software": runtime_control.declaration("reporting_code", SCHEMA_VERSION),
                "tasks": dict(tasks), "workflows": dict(workflows), "workflow_slots": slots, "unsettled_commands": commands,
                "scheduler_observations": [dict(row) for row in instances],
                "node_observations": [{**dict(row), "handover": (
                    "compatible" if runtime_control.compatible(row["runtime"], SCHEMA_VERSION)
                    else "incompatible" if row["runtime"] else "unknown")} for row in nodes],
                "quiescent": not any([*tasks.values(), *workflows.values(), slots, commands])}

    def heartbeat(self, config, instance_id, capabilities):
        binding = {k: {"root": r.root, "key": r.key} for k, r in config.repositories.items()}
        with self.tx() as con:
            row = con.execute("SELECT * FROM ato_cluster.nodes WHERE node_id=%s FOR UPDATE", (config.node_id,)).fetchone()
            require(row and row["capacity"] == config.capacity and set(row["repositories"]) == set(binding), "BINDING_CHANGED")
            policy = con.execute("SELECT policy FROM ato_cluster.meta WHERE singleton").fetchone()["policy"]
            require(policy["nodes"][config.node_id]["token_sha256"] == config.token_hashes["controller"].hex(), "FORBIDDEN")
            require(row["binding"] is None or row["binding"] == binding, "BINDING_CHANGED")
            # A second process with a different durable ATO_HOME must not impersonate this node.
            require(row["instance_id"] is None or row["instance_id"] == instance_id, "BINDING_CHANGED")
            con.execute("""UPDATE ato_cluster.nodes SET binding=%s::jsonb,instance_id=%s,
                         heartbeat=clock_timestamp(),capabilities=%s::jsonb WHERE node_id=%s""",
                        (packed(binding), instance_id, packed(capabilities), config.node_id))

    def nodes(self):
        with self.tx() as con:
            return con.execute("""SELECT node_id,capacity,capabilities,heartbeat,
                heartbeat > clock_timestamp()-interval '90 seconds' AS ready,
                ((SELECT count(*) FROM ato_cluster.tasks t WHERE t.node_id=n.node_id AND reserved)
                 +(SELECT count(*) FROM ato_cluster.workflow_slots s WHERE s.node_id=n.node_id)) AS reserved
                FROM ato_cluster.nodes n ORDER BY node_id""").fetchall()

    def node_health(self, node_id):
        with self.tx() as con:
            return con.execute("""SELECT node_id,heartbeat,heartbeat > clock_timestamp()-interval '90 seconds' AS ready,
                                  capabilities->'runtime'->>'execution_policy' AS execution_policy
                                  FROM ato_cluster.nodes WHERE node_id=%s""", (node_id,)).fetchone() or {}

    def get(self, task_id, con=None, *, lock=False):
        if con is None:
            with self.tx() as tx:
                return self.get(task_id, tx)
        row = self.lookup(task_id, con, lock=lock)
        require(row is not None, "NOT_FOUND")
        return row

    def lookup(self, task_id, con=None, *, lock=False):
        if con is None:
            with self.tx() as tx:
                return self.lookup(task_id, tx, lock=lock)
        return con.execute("SELECT * FROM ato_cluster.tasks WHERE task_id=%s" + (" FOR UPDATE" if lock else ""),
                           (task_id,)).fetchone()

    def tasks(self, *, cursor="", limit=100):
        with self.tx() as con:
            return con.execute("SELECT * FROM ato_cluster.tasks WHERE task_id>%s ORDER BY task_id LIMIT %s",
                               (cursor, limit)).fetchall()

    def request(self, principal, operation, key, arguments, con=None):
        if con is None:
            with self.tx() as tx:
                return self.request(principal, operation, key, arguments, tx)
        row = con.execute("""SELECT * FROM ato_cluster.requests WHERE cluster_id=%s AND principal=%s
                             AND operation=%s AND request_id=%s""", (self.cluster_id, principal, operation, key)).fetchone()
        if row:
            require(row["digest"] == digest(arguments), "IDEMPOTENCY_CONFLICT")
            return row["receipt"]
        return None

    def record_request(self, con, principal, operation, key, arguments, receipt):
        con.execute("""INSERT INTO ato_cluster.requests(cluster_id,principal,operation,request_id,digest,receipt)
                     VALUES(%s,%s,%s,%s,%s,%s::jsonb)""",
                    (self.cluster_id, principal, operation, key, digest(arguments), packed(receipt)))

    def material(self, task_id, con=None):
        if con is None:
            with self.tx() as tx:
                return self.material(task_id, tx)
        return [r["record"] for r in con.execute("""SELECT record FROM ato_cluster.task_inputs
                WHERE task_id=%s ORDER BY revision""", (task_id,)).fetchall()]

    def material_revision(self, con, task_id):
        return con.execute("""SELECT coalesce(max(revision),0) AS revision FROM ato_cluster.task_inputs
                              WHERE task_id=%s""", (task_id,)).fetchone()["revision"]

    def add_material(self, principal, args, origin, *, protected_env=()):
        task_material.validate_material(args, protected_env=protected_env)
        operation, key, task_id = "input_add", args["request_id"], args["task_id"]
        arguments = {k: v for k, v in args.items() if k != "request_id"}
        with self.tx() as con:
            self._request_lock(con, principal, operation, key)
            existing = self.request(principal, operation, key, arguments, con)
            if existing is not None:
                return existing
            task = self.get(task_id, con, lock=True)

            def admit():
                require(task["status"] != "completed", "INPUT_TASK_COMPLETED", task_id)
                require(not task["input_publish_run"], "BUSY", task_id)

            receipt, created = task_material.append(self.material(task_id, con), task_id, args,
                                                     actor=principal, origin=origin, admit=admit)
            if created:
                con.execute("INSERT INTO ato_cluster.task_inputs VALUES(%s,%s,%s::jsonb)",
                            (task_id, receipt["revision"], packed(receipt)))
            self.record_request(con, principal, operation, key, arguments, receipt)
            return receipt

    def _request_lock(self, con, principal, operation, key):
        # A collision only serializes unrelated keys; uniqueness remains the full tuple.
        lock = int(digest([self.cluster_id, principal, operation, key])[:15], 16)
        con.execute("SELECT pg_advisory_xact_lock(%s)", (lock,))

    def _capacity(self, con, node_id):
        node = con.execute("""SELECT *, heartbeat > clock_timestamp()-interval '90 seconds' AS ready
                             FROM ato_cluster.nodes WHERE node_id=%s FOR UPDATE""", (node_id,)).fetchone()
        require(node and node["ready"], "NODE_UNAVAILABLE")
        count = con.execute("""SELECT (SELECT count(*) FROM ato_cluster.tasks WHERE node_id=%s AND reserved)
            +(SELECT count(*) FROM ato_cluster.workflow_slots WHERE node_id=%s) AS n""", (node_id,node_id)).fetchone()["n"]
        require(count < node["capacity"], "NODE_CAPACITY")
        return node

    def admit(self, principal, operation, key, arguments, *, frozen=None):
        with self.tx() as con:
            self._request_lock(con, principal, operation, key)
            replay = self.request(principal, operation, key, arguments, con)
            if replay is not None:
                return replay
            if operation in {"submit", "resume"}:
                self.require_admission(con)
            command_id = new_id("command")
            if operation == "submit":
                require(not con.execute("SELECT 1 FROM ato_cluster.workflows WHERE owner=%s AND request_key=%s",
                                        (principal, key)).fetchone(), "IDEMPOTENCY_CONFLICT")
                node = self._capacity(con, arguments["node"])
                require(frozen and frozen["document"]["repo"] == node["binding"][arguments["repo"]]["root"]
                        and frozen["document"]["repo_key"] == node["binding"][arguments["repo"]]["key"], "BINDING_CHANGED")
                task_id, local_id = new_id("task"), new_id("task")
                from ato.cluster.workflow_store import PgWorkflowStore
                self._request_lock(con, "", "task_identity", task_id)
                parents = PgWorkflowStore(self)
                require(parents.member(task_id, con) is None and parents.lookup(task_id, con) is None,
                        "TASK_ID_COLLISION")
                con.execute("""INSERT INTO ato_cluster.tasks(task_id,node_id,repo,base_commit,spec_sha256,raw_spec,frozen,local_task_id)
                    VALUES(%s,%s,%s,%s,%s,%s::jsonb,%s::jsonb,%s)""",
                    (task_id, arguments["node"], arguments["repo"], frozen["document"]["base_ref"], frozen["spec_sha256"],
                     packed(arguments["spec"]), packed(frozen), local_id))
                version, payload = 1, {}
            else:
                task_id = arguments["task_id"]
                # Lock node before task when reserving a new capacity slot.
                if operation == "resume":
                    previous = self.get(task_id, con)
                    node = self._capacity(con, previous["node_id"])
                    require(((node["capabilities"] or {}).get("runtime") or {}).get("execution_policy")
                            == EXECUTION_POLICY["execution_policy"], "RUNTIME_HANDOVER_INCOMPATIBLE")
                task = self.get(task_id, con, lock=True)
                version = task["control_version"]
                payload = {k: v for k, v in arguments.items() if k != "task_id"}
                if operation == "resume":
                    pending = con.execute("SELECT 1 FROM ato_cluster.commands WHERE task_id=%s AND state IN ('pending','dispatch_unknown')",
                                          (task_id,)).fetchone()
                    snap = task["snapshot"] or {}
                    require(not task["reserved"] and not pending and task["status"] in {"stopped", "blocked", "waiting_input"}
                            and snap.get("execution", {}).get("state") == "idle", "NOT_RESUMABLE")
                    require(not snap.get("pending"), "NOT_RESUMABLE")
                    version += 1
                    con.execute("""UPDATE ato_cluster.tasks SET desired='run',control_version=%s,reserved=true,
                                 status='queued',error=NULL,updated_at=clock_timestamp() WHERE task_id=%s""", (version, task_id))
                elif operation == "stop":
                    version += 1
                    con.execute("""UPDATE ato_cluster.tasks SET desired='stop',control_version=%s,
                                 status='stop_requested',updated_at=clock_timestamp() WHERE task_id=%s""", (version, task_id))
                    con.execute("""UPDATE ato_cluster.commands SET state='superseded' WHERE task_id=%s
                                 AND kind IN ('submit','resume','stop') AND state IN ('pending','dispatch_unknown')""", (task_id,))
            cmd_digest = digest({"task_id": task_id, "kind": operation, "version": version, "payload": payload})
            con.execute("""INSERT INTO ato_cluster.commands(command_id,task_id,kind,principal,version,payload,digest)
                         VALUES(%s,%s,%s,%s,%s,%s::jsonb,%s)""",
                        (command_id, task_id, operation, principal, version, packed(payload), cmd_digest))
            bound = self.get(task_id, con)
            receipt = {"task_id": task_id, "command_id": command_id, "operation": operation,
                       "role": "standalone", "backend": "cluster", "parent_task_id": None,
                       "execution_node_id": bound["node_id"],
                       "dispatch": "pending", "cluster_id": self.cluster_id, "node_id": bound["node_id"],
                       "local_task_id": bound["local_task_id"], "base_commit": bound["base_commit"],
                       "execution_id": command_id if operation in {"submit", "resume"} else None,
                       "spec_sha256": bound["spec_sha256"], "effective": {**bound["frozen"]["preview"], **EXECUTION_POLICY,
                           **({"timeout_seconds": arguments["timeout_seconds"], "timeout_source": "resume_override"}
                              if operation == "resume" and "timeout_seconds" in arguments else {})}}
            self.record_request(con, principal, operation, key, arguments, receipt)
            return receipt

    def claim(self, owner_id, lease_seconds):
        with self.tx() as con:
            row = con.execute("""SELECT t.* FROM ato_cluster.tasks t
                WHERE (lease_until IS NULL OR lease_until<=clock_timestamp())
                  AND (reserved OR EXISTS (SELECT 1 FROM ato_cluster.commands c WHERE c.task_id=t.task_id
                       AND c.state IN ('pending','dispatch_unknown')))
                ORDER BY (EXISTS (SELECT 1 FROM ato_cluster.commands c WHERE c.task_id=t.task_id
                    AND c.kind='stop' AND c.state IN ('pending','dispatch_unknown'))
                    AND (t.error IS NULL OR t.updated_at<clock_timestamp()-interval '2 seconds')) DESC,
                    updated_at,task_id FOR UPDATE SKIP LOCKED LIMIT 1""").fetchone()
            if not row:
                return None
            return con.execute("""UPDATE ato_cluster.tasks SET owner_id=%s,epoch=epoch+1,
                lease_until=clock_timestamp()+%s*interval '1 second' WHERE task_id=%s RETURNING *""",
                               (owner_id, lease_seconds, row["task_id"])).fetchone()

    def renew(self, task_id, owner, epoch, seconds):
        with self.tx() as con:
            row = con.execute("""UPDATE ato_cluster.tasks SET lease_until=clock_timestamp()+%s*interval '1 second'
                WHERE task_id=%s AND owner_id=%s AND epoch=%s AND lease_until>clock_timestamp() RETURNING task_id""",
                              (seconds, task_id, owner, epoch)).fetchone()
            require(row, "LEASE_LOST")

    def release(self, task_id, owner, epoch):
        with self.tx() as con:
            con.execute("""UPDATE ato_cluster.tasks SET lease_until=NULL,updated_at=clock_timestamp()
                         WHERE task_id=%s AND owner_id=%s AND epoch=%s""", (task_id, owner, epoch))

    def fence(self, con, task_id, owner, epoch, *, node_id=None):
        task = self.get(task_id, con, lock=True)
        valid = con.execute("""SELECT 1 FROM ato_cluster.tasks WHERE task_id=%s AND owner_id=%s
            AND epoch=%s AND lease_until>clock_timestamp()""", (task_id, owner, epoch)).fetchone()
        require(valid and (node_id is None or task["node_id"] == node_id), "LEASE_LOST")
        return task

    def command(self, con, command_id, task_id):
        row = con.execute("SELECT * FROM ato_cluster.commands WHERE command_id=%s AND task_id=%s FOR UPDATE",
                          (command_id, task_id)).fetchone()
        require(row, "NOT_FOUND")
        return row

    def pending(self, task_id):
        with self.tx() as con:
            return con.execute("""SELECT * FROM ato_cluster.commands WHERE task_id=%s
                AND state IN ('pending','dispatch_unknown') ORDER BY (kind='stop') DESC,seq LIMIT 1""", (task_id,)).fetchone()

    def command_history(self, task_id, *, cursor=0, limit=20):
        with self.tx() as con:
            return con.execute("""SELECT command_id,seq,kind,version,state,result FROM ato_cluster.commands
                               WHERE task_id=%s AND seq>%s ORDER BY seq LIMIT %s""", (task_id, cursor, limit)).fetchall()

    def unknown(self, task_id, command_id, owner, epoch, error):
        with self.tx() as con:
            self.fence(con, task_id, owner, epoch)
            changed = con.execute("""UPDATE ato_cluster.commands SET state='dispatch_unknown'
                WHERE command_id=%s AND task_id=%s AND state IN ('pending','dispatch_unknown')""",
                                  (command_id, task_id)).rowcount
            if changed:
                con.execute("""UPDATE ato_cluster.tasks SET status=CASE WHEN desired='stop' THEN 'stop_requested'
                             ELSE 'dispatch_unknown' END,error=%s WHERE task_id=%s""", (error, task_id))

    def reject(self, task_id, command_id, owner, epoch, error):
        from ato.spec import result_envelope
        with self.tx() as con:
            task = self.fence(con, task_id, owner, epoch)
            changed = con.execute("""UPDATE ato_cluster.commands SET state='failed',result=%s::jsonb
                WHERE command_id=%s AND task_id=%s AND state IN ('pending','dispatch_unknown')""",
                (packed(result_envelope(error=TaskError(error))), command_id, task_id)).rowcount
            if changed:
                snapshot = task["snapshot"] or {}
                if snapshot:
                    self.observe(con, task, snapshot)
                con.execute("UPDATE ato_cluster.tasks SET error=%s WHERE task_id=%s", (error, task_id))

    def unreachable(self, task_id, owner, epoch, error):
        with self.tx() as con:
            self.fence(con, task_id, owner, epoch)
            con.execute("""UPDATE ato_cluster.tasks SET status=CASE WHEN desired='stop' THEN 'stop_requested'
                         ELSE 'reconciling' END,error=%s WHERE task_id=%s""", (error, task_id))

    def observe(self, con, task, snapshot):
        execution = snapshot.get("execution", {})
        idle = execution.get("state") == "idle" and execution.get("verified") is True
        pending = con.execute("""SELECT state FROM ato_cluster.commands WHERE task_id=%s
            AND kind IN ('submit','resume','stop') AND state IN ('pending','dispatch_unknown')""", (task["task_id"],)).fetchone()
        latest = self.material_revision(con, task["task_id"])
        covered = (snapshot.get("input") or {}).get("covered_revision") or 0
        if idle and snapshot.get("status") == "completed" and latest > covered:
            stopped = task["desired"] == "stop" and execution.get("stop_requested")
            snapshot = {**snapshot, "node_reported_status": "completed",
                        "status": "stopped" if stopped else "blocked",
                        "reason": "STOPPED" if stopped else task_material.PENDING,
                        "input": task_status.input_view(snapshot.get("input"), latest),
                        "next_step": task_material.resume_hint(task["task_id"])}
            snapshot["explanation"] = task_status.explain(snapshot, source="cluster_authority",
                                                          current_execution=False)
        sealed = task.get("input_publish_run")
        clear_seal = bool(sealed and idle and execution.get("run_id") == sealed
                          and snapshot.get("reason") != host_git.PENDING)
        # Capacity cannot be reclaimed merely because a heartbeat/RPC expired.
        git_pending = task["desired"] == "run" and snapshot.get("reason") == host_git.PENDING
        release = idle and not pending and not git_pending and (not sealed or clear_seal)
        status = "reconciling" if git_pending or (sealed and not clear_seal) else snapshot.get("status", "reconciling")
        if execution.get("state") == "unknown":
            status = "reconciling"
        if pending and task["desired"] == "run":
            status = "dispatch_unknown" if pending["state"] == "dispatch_unknown" else "queued"
        if task["desired"] == "stop" and (not idle or not snapshot.get("execution", {}).get("stop_requested")):
            status = "stop_requested"
        con.execute("""UPDATE ato_cluster.tasks SET snapshot=%s::jsonb,observed_at=clock_timestamp(),
            status=%s,reserved=CASE WHEN %s THEN false ELSE reserved END,error=NULL,
            input_publish_run=CASE WHEN %s THEN NULL ELSE input_publish_run END,
            updated_at=clock_timestamp() WHERE task_id=%s""", (packed(snapshot), status, release, clear_seal, task["task_id"]))
