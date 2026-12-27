CREATE TABLE IF NOT EXISTS notification_routes (
 id text PRIMARY KEY, owner text NOT NULL, root_id text NOT NULL, task_id text NOT NULL,
 channel text NOT NULL CHECK (channel IN ('codex','feishu','workbench_inbox')),
 target text NOT NULL, events text NOT NULL, revoked boolean NOT NULL
);
CREATE INDEX IF NOT EXISTS board_route_owner_keyset ON notification_routes(owner,channel,revoked,id);
CREATE UNIQUE INDEX IF NOT EXISTS board_route_destination
 ON notification_routes(owner,task_id,channel,target) WHERE revoked=false;
CREATE TABLE IF NOT EXISTS notification_outbox (
 id text PRIMARY KEY, route_id text NOT NULL REFERENCES notification_routes(id),
 event text NOT NULL, state text NOT NULL CHECK (state IN ('pending','uncertain','sent','cancelled')),
 attempt text NOT NULL, receipt text NOT NULL,
 CHECK ((state IN ('pending','cancelled') AND attempt='' AND receipt='') OR
        (state='uncertain' AND attempt<>'' AND receipt='') OR
        (state='sent' AND attempt<>'' AND receipt<>''))
);
CREATE INDEX IF NOT EXISTS board_delivery_route_state_id ON notification_outbox(route_id,state,id);
