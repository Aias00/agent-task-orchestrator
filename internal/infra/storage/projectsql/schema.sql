CREATE TABLE collab_meta (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    version INTEGER NOT NULL,
    mode TEXT NOT NULL CHECK (mode IN ('active', 'draining', 'disabled')),
    authority TEXT NOT NULL,
    control_id TEXT NOT NULL,
    position BIGINT NOT NULL DEFAULT 0
);
CREATE TABLE collab_principals (
    id TEXT PRIMARY KEY,
    kind TEXT NOT NULL CHECK (kind IN ('human', 'service')),
    active INTEGER NOT NULL CHECK (active IN (0, 1))
);
CREATE TABLE collab_identities (
    issuer TEXT NOT NULL,
    subject TEXT NOT NULL,
    principal TEXT NOT NULL REFERENCES collab_principals(id),
    active INTEGER NOT NULL CHECK (active IN (0, 1)),
    PRIMARY KEY (issuer, subject)
);
CREATE TABLE collab_workspaces (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    owner TEXT NOT NULL REFERENCES collab_principals(id)
);
CREATE TABLE collab_projects (
    id TEXT PRIMARY KEY,
    workspace TEXT NOT NULL REFERENCES collab_workspaces(id),
    name TEXT NOT NULL,
    repositories TEXT NOT NULL
);
CREATE INDEX collab_projects_workspace ON collab_projects(workspace, id);
CREATE TABLE collab_members (
    project TEXT NOT NULL REFERENCES collab_projects(id),
    principal TEXT NOT NULL REFERENCES collab_principals(id),
    role TEXT NOT NULL CHECK (role IN ('admin', 'member', 'guest')),
    active INTEGER NOT NULL CHECK (active IN (0, 1)),
    PRIMARY KEY (project, principal)
);
CREATE INDEX collab_members_principal ON collab_members(principal, project);
CREATE TABLE collab_issues (
    id TEXT PRIMARY KEY,
    project TEXT NOT NULL REFERENCES collab_projects(id),
    position BIGINT NOT NULL UNIQUE,
    revision BIGINT NOT NULL CHECK (revision > 0),
    title TEXT NOT NULL,
    objective TEXT NOT NULL,
    stage TEXT NOT NULL,
    assignee TEXT NOT NULL,
    document TEXT NOT NULL
);
CREATE INDEX collab_issues_project ON collab_issues(project, position);
CREATE TABLE collab_issue_shares (
    issue TEXT NOT NULL REFERENCES collab_issues(id),
    principal TEXT NOT NULL REFERENCES collab_principals(id),
    active INTEGER NOT NULL CHECK (active IN (0, 1)),
    PRIMARY KEY (issue, principal)
);
CREATE TABLE collab_events (
    issue TEXT NOT NULL REFERENCES collab_issues(id),
    position BIGINT NOT NULL,
    revision BIGINT NOT NULL,
    document TEXT NOT NULL,
    PRIMARY KEY (issue, position)
);
CREATE INDEX collab_events_revision ON collab_events(issue, revision);
CREATE TABLE collab_task_links (
    issue TEXT NOT NULL REFERENCES collab_issues(id),
    authority TEXT NOT NULL,
    control_id TEXT NOT NULL,
    root TEXT NOT NULL,
    purpose TEXT NOT NULL,
    is_primary INTEGER NOT NULL CHECK (is_primary IN (0, 1)),
    shared INTEGER NOT NULL CHECK (shared IN (0, 1) AND (shared = 0 OR is_primary = 1)),
    request_key TEXT NOT NULL,
    owner TEXT NOT NULL,
    actor TEXT NOT NULL REFERENCES collab_principals(id),
    PRIMARY KEY (issue, authority, control_id, root)
);
CREATE UNIQUE INDEX collab_one_primary ON collab_task_links(authority, control_id, root) WHERE is_primary = 1;
CREATE TABLE collab_requests (
    principal TEXT NOT NULL REFERENCES collab_principals(id),
    request_key TEXT NOT NULL,
    digest TEXT NOT NULL,
    receipt TEXT NOT NULL,
    PRIMARY KEY (principal, request_key)
);
CREATE TABLE collab_dispatch (
    id TEXT PRIMARY KEY,
    issue TEXT NOT NULL REFERENCES collab_issues(id),
    actor TEXT NOT NULL REFERENCES collab_principals(id),
    request_key TEXT NOT NULL,
    position BIGINT NOT NULL UNIQUE,
    state TEXT NOT NULL CHECK (state IN ('pending', 'in_flight', 'unknown', 'accepted', 'denied', 'link_blocked')),
    attempt BIGINT NOT NULL DEFAULT 0,
    issued INTEGER NOT NULL DEFAULT 0 CHECK (issued IN (0, 1)),
    repository_binding TEXT NOT NULL DEFAULT '',
    lease_until BIGINT NOT NULL DEFAULT 0,
    body TEXT NOT NULL,
    root TEXT NOT NULL DEFAULT '',
    failure TEXT NOT NULL DEFAULT '',
    UNIQUE (actor, request_key)
);
CREATE INDEX collab_dispatch_ready ON collab_dispatch(state, lease_until, position);
