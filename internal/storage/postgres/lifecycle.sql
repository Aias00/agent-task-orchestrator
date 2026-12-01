CREATE TABLE IF NOT EXISTS ato_cluster.lifecycle_ingress (
 seq bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 id text UNIQUE NOT NULL, transport text NOT NULL, operation text NOT NULL,
 principal text NOT NULL, authority text NOT NULL, repo text NOT NULL,
 task text NOT NULL DEFAULT '', run text NOT NULL DEFAULT '', command text NOT NULL DEFAULT '',
 logical text NOT NULL DEFAULT '', outcome text NOT NULL, reason text NOT NULL DEFAULT '',
 duplicate boolean NOT NULL DEFAULT false, started timestamptz NOT NULL DEFAULT clock_timestamp(),
 finished timestamptz
);
CREATE INDEX IF NOT EXISTS lifecycle_ingress_owner ON ato_cluster.lifecycle_ingress(principal, authority, started);
CREATE INDEX IF NOT EXISTS lifecycle_ingress_task ON ato_cluster.lifecycle_ingress(task, seq);
CREATE INDEX IF NOT EXISTS lifecycle_ingress_partition ON ato_cluster.lifecycle_ingress((principal <> ''), seq);

CREATE TABLE IF NOT EXISTS ato_cluster.lifecycle_dag (
 seq bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, parent text NOT NULL, task text NOT NULL,
 run text, command text NOT NULL DEFAULT '', kind text NOT NULL, state text NOT NULL, facts jsonb NOT NULL,
 at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX IF NOT EXISTS lifecycle_dag_parent ON ato_cluster.lifecycle_dag(parent, seq);
CREATE INDEX IF NOT EXISTS lifecycle_dag_task ON ato_cluster.lifecycle_dag(task, seq);
CREATE INDEX IF NOT EXISTS lifecycle_dag_run ON ato_cluster.lifecycle_dag(run) WHERE run IS NOT NULL;

CREATE TABLE IF NOT EXISTS ato_cluster.lifecycle_stream (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, task text NOT NULL, parent text,
 local_task text NOT NULL, source text NOT NULL, node text NOT NULL, instance text NOT NULL, generation bigint NOT NULL,
 ack bigint NOT NULL DEFAULT 0, poll_epoch bigint NOT NULL DEFAULT 0, pruned_through bigint NOT NULL DEFAULT 0, status text NOT NULL DEFAULT 'not_reported', observed_at timestamptz,
 next_poll timestamptz NOT NULL DEFAULT clock_timestamp(),
 UNIQUE(task, node, instance, local_task, source)
);
CREATE INDEX IF NOT EXISTS lifecycle_stream_due ON ato_cluster.lifecycle_stream(next_poll, id);
CREATE INDEX IF NOT EXISTS lifecycle_stream_parent ON ato_cluster.lifecycle_stream(parent, id);
CREATE TABLE IF NOT EXISTS ato_cluster.lifecycle_node_event (
 stream bigint NOT NULL REFERENCES ato_cluster.lifecycle_stream(id), cursor bigint NOT NULL,
 task text NOT NULL, run text, command text NOT NULL DEFAULT '', event jsonb NOT NULL, PRIMARY KEY(stream,cursor)
);
CREATE INDEX IF NOT EXISTS lifecycle_node_run ON ato_cluster.lifecycle_node_event(run) WHERE run IS NOT NULL;
CREATE INDEX IF NOT EXISTS lifecycle_node_command ON ato_cluster.lifecycle_node_event(task,command) WHERE command <> '';
