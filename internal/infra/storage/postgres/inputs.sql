ALTER TABLE ato_cluster.tasks ADD COLUMN IF NOT EXISTS input_publish_run text;
CREATE TABLE IF NOT EXISTS ato_cluster.task_inputs (
 task_id text NOT NULL REFERENCES ato_cluster.tasks, revision integer NOT NULL,
 record jsonb NOT NULL, PRIMARY KEY(task_id, revision)
);
