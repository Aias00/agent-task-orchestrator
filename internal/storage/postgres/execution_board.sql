CREATE SEQUENCE IF NOT EXISTS ato_cluster.board_revision;

CREATE TABLE IF NOT EXISTS ato_cluster.board_observation (
 task_id text NOT NULL, node_id text NOT NULL, instance_id text NOT NULL,
 run_id text NOT NULL, generation bigint,
 cursor bigint NOT NULL CHECK (cursor >= 0), source_revision bigint NOT NULL CHECK (source_revision > 0),
 observed_at timestamptz NOT NULL,
 sample jsonb NOT NULL, revision bigint NOT NULL DEFAULT nextval('ato_cluster.board_revision'),
 PRIMARY KEY(task_id,node_id,instance_id)
);
CREATE INDEX IF NOT EXISTS board_observation_revision ON ato_cluster.board_observation(revision DESC);

CREATE TABLE IF NOT EXISTS ato_cluster.board_authority_phase (
 task_id text PRIMARY KEY, state text NOT NULL, run_id text, generation bigint,
 stop boolean NOT NULL, phase_since timestamptz NOT NULL DEFAULT clock_timestamp(),
 revision bigint NOT NULL DEFAULT nextval('ato_cluster.board_revision')
);
CREATE INDEX IF NOT EXISTS board_authority_revision ON ato_cluster.board_authority_phase(revision DESC);

CREATE OR REPLACE FUNCTION ato_cluster.record_board_phase() RETURNS trigger
 LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$
BEGIN
 IF TG_TABLE_NAME='tasks' THEN
  INSERT INTO ato_cluster.board_authority_phase AS prior(task_id,state,stop,run_id)
  VALUES (NEW.task_id,NEW.status,NEW.desired='stop',NEW.snapshot->'execution'->>'run_id')
  ON CONFLICT(task_id) DO UPDATE SET state=excluded.state,stop=excluded.stop,run_id=excluded.run_id,
   phase_since=clock_timestamp(),revision=nextval('ato_cluster.board_revision')
  WHERE (prior.state,prior.stop,prior.run_id) IS DISTINCT FROM (excluded.state,excluded.stop,excluded.run_id);
 ELSIF NEW.id LIKE 'task-%' THEN
  INSERT INTO ato_cluster.board_authority_phase AS prior(task_id,state,stop,run_id,generation)
  SELECT NEW.id,NEW.state->>'status',NEW.stop_requested,NULL::text,NULL::bigint
  UNION ALL
  SELECT m.value->>'task_id',m.value->>'state',NEW.stop_requested,m.value->>'run_id',(m.value->>'generation')::bigint
   FROM jsonb_each(NEW.state->'nodes') m WHERE m.value->>'task_id' IS NOT NULL
  ON CONFLICT(task_id) DO UPDATE SET state=excluded.state,stop=excluded.stop,run_id=excluded.run_id,generation=excluded.generation,
   phase_since=clock_timestamp(),revision=nextval('ato_cluster.board_revision')
  WHERE (prior.state,prior.stop,prior.run_id,prior.generation) IS DISTINCT FROM
   (excluded.state,excluded.stop,excluded.run_id,excluded.generation);
 END IF;
 RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS board_task_phase ON ato_cluster.tasks;
CREATE TRIGGER board_task_phase AFTER INSERT OR UPDATE OF status,desired,snapshot ON ato_cluster.tasks
 FOR EACH ROW EXECUTE FUNCTION ato_cluster.record_board_phase();
DROP TRIGGER IF EXISTS board_parent_phase ON ato_cluster.workflows;
CREATE TRIGGER board_parent_phase AFTER INSERT OR UPDATE OF state,stop_requested ON ato_cluster.workflows
 FOR EACH ROW EXECUTE FUNCTION ato_cluster.record_board_phase();
