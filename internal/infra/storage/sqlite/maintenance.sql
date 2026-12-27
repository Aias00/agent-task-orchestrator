CREATE TABLE IF NOT EXISTS runtime_maintenance(
    id INTEGER PRIMARY KEY CHECK(id=1), draining INTEGER NOT NULL,
    changed_at REAL NOT NULL, actor TEXT NOT NULL);
