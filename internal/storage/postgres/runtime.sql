ALTER TABLE ato_cluster.meta ADD COLUMN IF NOT EXISTS draining boolean NOT NULL DEFAULT false;
ALTER TABLE ato_cluster.meta ADD COLUMN IF NOT EXISTS maintenance_changed_at timestamptz;
CREATE TABLE IF NOT EXISTS ato_cluster.runtime_instances (
 instance_id text PRIMARY KEY, report jsonb NOT NULL, observed_at timestamptz NOT NULL
);
