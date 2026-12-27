CREATE TABLE IF NOT EXISTS review_responses (
  group_id INTEGER NOT NULL,
  member_id TEXT NOT NULL,
  state TEXT NOT NULL DEFAULT 'pending',
  receipt_json TEXT,
  error TEXT,
  session_id TEXT,
  started_at REAL,
  finished_at REAL,
  PRIMARY KEY(group_id, member_id),
  FOREIGN KEY(group_id, member_id) REFERENCES review_members(group_id, member_id) ON DELETE CASCADE
);
