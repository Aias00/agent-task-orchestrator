CREATE TABLE IF NOT EXISTS collab_workbench (
    kind TEXT NOT NULL,
    scope TEXT NOT NULL,
    id TEXT NOT NULL,
    revision BIGINT NOT NULL CHECK (revision > 0),
    document TEXT NOT NULL,
    PRIMARY KEY (kind, scope, id, revision)
);
