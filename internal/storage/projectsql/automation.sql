CREATE TABLE collab_trigger_versions (
    project TEXT NOT NULL REFERENCES collab_projects(id),
    rule TEXT NOT NULL,
    version BIGINT NOT NULL,
    document TEXT NOT NULL,
    PRIMARY KEY(project, rule, version)
);
CREATE TABLE collab_trigger_deliveries (
    id TEXT PRIMARY KEY,
    project TEXT NOT NULL,
    rule TEXT NOT NULL,
    version BIGINT NOT NULL,
    position BIGINT NOT NULL UNIQUE,
    at_ms BIGINT NOT NULL,
    recipient TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL,
    lease_until BIGINT NOT NULL,
    document TEXT NOT NULL,
    FOREIGN KEY(project, rule, version) REFERENCES collab_trigger_versions(project, rule, version)
);
CREATE INDEX collab_trigger_recent ON collab_trigger_deliveries(project, rule, position);
CREATE INDEX collab_trigger_wakeups ON collab_trigger_deliveries(recipient, position) WHERE recipient <> '';
CREATE INDEX collab_trigger_due ON collab_trigger_deliveries(state, lease_until, position);
CREATE TABLE collab_vcs_intents (
    id TEXT PRIMARY KEY,
    issue TEXT NOT NULL REFERENCES collab_issues(id),
    effect_key TEXT NOT NULL,
    position BIGINT NOT NULL UNIQUE,
    state TEXT NOT NULL,
    lease_until BIGINT NOT NULL,
    document TEXT NOT NULL
);
CREATE UNIQUE INDEX collab_vcs_effect ON collab_vcs_intents(effect_key) WHERE effect_key <> '';
CREATE INDEX collab_vcs_issue ON collab_vcs_intents(issue, position);
