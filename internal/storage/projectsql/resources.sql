CREATE TABLE IF NOT EXISTS collab_resources (
    id TEXT PRIMARY KEY,
    project TEXT NOT NULL REFERENCES collab_projects(id),
    position BIGINT NOT NULL UNIQUE,
    revoked INTEGER NOT NULL DEFAULT 0 CHECK (revoked IN (0,1)),
    summary TEXT NOT NULL,
    entries TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS collab_resources_project ON collab_resources(project, position);
