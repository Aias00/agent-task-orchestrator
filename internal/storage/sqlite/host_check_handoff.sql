-- The ledger uses the task's existing append-only events. An upgrade adds
-- lookup/uniqueness indexes and leaves pre-handoff check history untouched.
CREATE UNIQUE INDEX IF NOT EXISTS idx_host_check_open_key
  ON events(task_id, run_id, json_extract(detail_json, '$.key'))
  WHERE kind = 'host_check_handoff_opened';

CREATE UNIQUE INDEX IF NOT EXISTS idx_host_check_claim_key
  ON events(task_id, run_id, json_extract(detail_json, '$.open_event_id'), json_extract(detail_json, '$.value.claim.key'))
  WHERE kind = 'host_check_handoff_claimed';

CREATE UNIQUE INDEX IF NOT EXISTS idx_host_check_settlement
  ON events(task_id, run_id, json_extract(detail_json, '$.open_event_id'), kind)
  WHERE kind IN ('host_check_handoff_received', 'host_check_handoff_imported', 'host_check_handoff_continued');
