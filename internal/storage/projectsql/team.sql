CREATE TABLE IF NOT EXISTS collab_team_resources (
    project TEXT NOT NULL REFERENCES collab_projects(id),
    kind TEXT NOT NULL,
    name TEXT NOT NULL,
    revision BIGINT NOT NULL,
    actor TEXT NOT NULL REFERENCES collab_principals(id),
    body TEXT NOT NULL,
    PRIMARY KEY (project, kind, name, revision)
);
CREATE TABLE IF NOT EXISTS collab_issue_workflow (
    issue TEXT PRIMARY KEY REFERENCES collab_issues(id),
    repair_pending INTEGER NOT NULL CHECK (repair_pending IN (0, 1)),
    body TEXT NOT NULL
);
