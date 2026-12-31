CREATE TABLE IF NOT EXISTS ato_cluster.workflows (
 id text PRIMARY KEY, owner text NOT NULL, request_key text NOT NULL,
 request_digest text NOT NULL, spec jsonb NOT NULL, spec_digest text NOT NULL,
 state jsonb NOT NULL, stop_requested boolean NOT NULL DEFAULT false,
 control_epoch bigint NOT NULL DEFAULT 0, lease_owner text, fence bigint NOT NULL DEFAULT 0,
 lease_until timestamptz, created_at double precision NOT NULL, updated_at double precision NOT NULL,
 UNIQUE(owner,request_key)
);
CREATE TABLE IF NOT EXISTS ato_cluster.workflow_tasks (
 task_id text PRIMARY KEY, workflow_id text NOT NULL REFERENCES ato_cluster.workflows,
 name text NOT NULL, UNIQUE(workflow_id,name)
);
CREATE TABLE IF NOT EXISTS ato_cluster.workflow_slots (
 workflow_id text NOT NULL REFERENCES ato_cluster.workflows, name text NOT NULL,
 node_id text NOT NULL REFERENCES ato_cluster.nodes, PRIMARY KEY(workflow_id,name,node_id)
);
CREATE INDEX IF NOT EXISTS workflow_slots_node ON ato_cluster.workflow_slots(node_id);
CREATE TABLE IF NOT EXISTS ato_cluster.workflow_commands (
 id text PRIMARY KEY, workflow_id text NOT NULL REFERENCES ato_cluster.workflows,
 seq bigint GENERATED ALWAYS AS IDENTITY, operation text NOT NULL, principal text NOT NULL,
 arguments jsonb NOT NULL, state text NOT NULL DEFAULT 'pending', result jsonb
);
CREATE INDEX IF NOT EXISTS workflow_commands_workflow_seq ON ato_cluster.workflow_commands(workflow_id, seq);
CREATE INDEX IF NOT EXISTS workflow_commands_pending ON ato_cluster.workflow_commands(workflow_id, seq)
 WHERE state IN ('pending','executing','unknown');
