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
CREATE INDEX IF NOT EXISTS cluster_tasks_repo ON ato_cluster.tasks(repo, task_id);
CREATE TABLE IF NOT EXISTS ato_cluster.requests (
 cluster_id text NOT NULL, principal text NOT NULL, operation text NOT NULL, request_id text NOT NULL,
 digest text NOT NULL, receipt jsonb NOT NULL,
 PRIMARY KEY(cluster_id, principal, operation, request_id)
);
