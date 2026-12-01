"""PostgreSQL workflow authority. Local journals are execution caches, never locks."""
from contextlib import contextmanager
from contextvars import ContextVar
import time

from ato.cluster.store import digest, packed
from ato.spec import require, require_id, new_id
from ato.workflows.spec import FINAL
from ato.workflows import collaboration
from ato.workflows.store import stable_task_id
from ato.task_identity import current_parent, new_parent_id, require_parent

DDL = """
CREATE TABLE IF NOT EXISTS ato_cluster.workflows (
 id text PRIMARY KEY, owner text NOT NULL, request_key text NOT NULL,
 request_digest text NOT NULL, spec jsonb NOT NULL, spec_digest text NOT NULL,
 state jsonb NOT NULL, stop_requested boolean NOT NULL DEFAULT false,
 control_epoch bigint NOT NULL DEFAULT 0, lease_owner text, fence bigint NOT NULL DEFAULT 0,
 lease_until timestamptz, created_at double precision NOT NULL, updated_at double precision NOT NULL,
 UNIQUE(owner,request_key)
);
CREATE TABLE IF NOT EXISTS ato_cluster.workflow_tasks (
 task_id text PRIMARY KEY, workflow_id text NOT NULL REFERENCES ato_cluster.workflows,
 name text NOT NULL, UNIQUE(workflow_id,name)
);
CREATE TABLE IF NOT EXISTS ato_cluster.workflow_slots (
 workflow_id text NOT NULL REFERENCES ato_cluster.workflows, name text NOT NULL,
 node_id text NOT NULL REFERENCES ato_cluster.nodes, PRIMARY KEY(workflow_id,name,node_id)
);
CREATE INDEX IF NOT EXISTS workflow_slots_node ON ato_cluster.workflow_slots(node_id);
CREATE TABLE IF NOT EXISTS ato_cluster.workflow_commands (
 id text PRIMARY KEY, workflow_id text NOT NULL REFERENCES ato_cluster.workflows,
 seq bigint GENERATED ALWAYS AS IDENTITY, operation text NOT NULL, principal text NOT NULL,
 arguments jsonb NOT NULL, state text NOT NULL DEFAULT 'pending', result jsonb
);
"""
ACTIVE = {'reserved', 'preparing', 'launching', 'running', 'unknown', 'resuming', 'invalidating', 'resetting'}


def placement(workflow, name, *, integration=False):
    if name == FINAL:
        return workflow['spec']['integration_node_id' if integration else 'final_node_id']
    return next(n['node_id'] for n in workflow['spec']['nodes'] if n['id'] == name)


class PgWorkflowStore:
    def __init__(self, authority, *, owner=None, seconds=120):
        self.authority = authority
        self.owner = owner or new_id('controller')
        self.seconds = seconds
        self.context = ContextVar('workflow_fence', default=None)

    def get(self, identity, con=None, *, lock=False):
        require_id(identity, 'task')
        if con is None:
            with self.authority.tx() as tx:
                return self.get(identity, tx)
        row = self.lookup(identity, con, lock=lock)
        require(row, 'NOT_FOUND')
        return row

    def lookup(self, identity, con=None, *, lock=False):
        require_id(identity, 'task')
        if con is None:
            with self.authority.tx() as tx:
                return self.lookup(identity, tx, lock=lock)
        row = con.execute('SELECT * FROM ato_cluster.workflows WHERE id=%s' + (' FOR UPDATE' if lock else ''),
                          (identity,)).fetchone()
        if row:
            require_parent(row, 'cluster')
            require(row['state'].get('cluster_id') == self.authority.cluster_id, 'BINDING_CHANGED')
            require(digest(row['spec']) == row['spec_digest'], 'STATE_CORRUPT')
        return row

    def list(self, *, limit=100, offset=0):
        with self.authority.tx() as con:
            return con.execute("SELECT * FROM ato_cluster.workflows WHERE id LIKE 'task-%%' ORDER BY created_at,id LIMIT %s OFFSET %s", (limit, offset)).fetchall()

    def find(self, owner, key, request_digest):
        with self.authority.tx() as con:
            row = con.execute('SELECT * FROM ato_cluster.workflows WHERE owner=%s AND request_key=%s', (owner,key)).fetchone()
            if row:
                require(current_parent(row), 'LEGACY_TASK_STATE')
                require(row['request_digest'] == request_digest, 'IDEMPOTENCY_CONFLICT')
                return self.get(row['id'], con)
            return None

    def create(self, doc, *, owner, key, request_digest, origin):
        with self.authority.tx() as con:
            self.authority._request_lock(con, owner, 'submit', key)
            old = con.execute('SELECT * FROM ato_cluster.workflows WHERE owner=%s AND request_key=%s', (owner,key)).fetchone()
            if old:
                require(current_parent(old), 'LEGACY_TASK_STATE')
                require(old['request_digest'] == request_digest, 'IDEMPOTENCY_CONFLICT')
                return self.get(old['id'], con)
            require(not con.execute('''SELECT 1 FROM ato_cluster.requests
                WHERE cluster_id=%s AND principal=%s AND operation='submit' AND request_id=%s''',
                (self.authority.cluster_id, owner, key)).fetchone(), 'IDEMPOTENCY_CONFLICT')
            self.authority.require_admission(con)
            identity = new_parent_id()
            nodes = {n: dict(task_id=stable_task_id(identity,n), state='pending', run_id=None,
                            manifest=None, artifact=None, error=None, generation=0, history=[])
                     for n in [*doc['order'], FINAL]}
            state = dict(status='queued', reason=None, nodes=nodes, origin=origin, notification=None,
                         backend='cluster', format_version=1, cluster_id=self.authority.cluster_id)
            ids = sorted([identity,
                          *(n['task_id'] for n in nodes.values())])
            require(len(set(ids)) == len(ids), 'TASK_ID_COLLISION')
            for task_id in ids:
                self.authority._request_lock(con, '', 'task_identity', task_id)
                require(not self.authority.lookup(task_id, con) and not self.member(task_id, con)
                        and not self.lookup(task_id, con),
                        'TASK_ID_COLLISION')
            now = time.time()
            con.execute('''INSERT INTO ato_cluster.workflows(id,owner,request_key,request_digest,spec,spec_digest,state,created_at,updated_at)
                VALUES(%s,%s,%s,%s,%s::jsonb,%s,%s::jsonb,%s,%s)''',
                (identity,owner,key,request_digest,packed(doc),digest(doc),packed(state),now,now))
            for name, node in nodes.items():
                con.execute("INSERT INTO ato_cluster.workflow_tasks VALUES(%s,%s,%s)",
                            (node['task_id'], identity, name))
            return self.get(identity, con)

    @contextmanager
    def lease(self, identity, *, blocking=False):
        require_id(identity, "task")
        current = self.context.get()
        if current and current['workflow_id'] == identity:
            yield
            return
        with self.authority.tx() as con:
            row = con.execute('''UPDATE ato_cluster.workflows SET lease_owner=%s,fence=fence+1,
                lease_until=clock_timestamp()+%s*interval '1 second'
                WHERE id=%s AND (lease_until IS NULL OR lease_until<=clock_timestamp()) RETURNING fence''',
                (self.owner,self.seconds,identity)).fetchone()
            require(row, 'BUSY')
        with self._holding(identity, row['fence']):
            yield

    @contextmanager
    def claim(self, cursor=""):
        with self.authority.tx() as con:
            row = con.execute("""WITH candidate AS (
                SELECT w.id FROM ato_cluster.workflows w
                WHERE w.id>%s AND w.id LIKE 'task-%%' AND NOT (w.state ? 'graph_revisions')
                  AND (w.lease_until IS NULL OR w.lease_until<=clock_timestamp())
                  AND (w.state->>'status' NOT IN ('completed','stopped','blocked','waiting_input')
                       OR (w.stop_requested AND w.state->>'status' != 'stopped')
                       OR EXISTS (SELECT 1 FROM ato_cluster.workflow_commands c
                                  WHERE c.workflow_id=w.id AND c.state IN ('pending','executing','unknown')))
                ORDER BY w.id LIMIT 1 FOR UPDATE SKIP LOCKED
            ) UPDATE ato_cluster.workflows w SET lease_owner=%s,fence=w.fence+1,
                lease_until=clock_timestamp()+%s*interval '1 second'
                FROM candidate WHERE w.id=candidate.id RETURNING w.id,w.fence""",
                (cursor, self.owner, self.seconds)).fetchone()
        if row is None:
            yield None
            return
        with self._holding(row['id'], row['fence']):
            yield row

    @contextmanager
    def _holding(self, identity, fence):
        control = dict(workflow_id=identity, owner_id=self.owner, fence=fence)
        token = self.context.set(control)
        try:
            yield
        finally:
            self.context.reset(token)
            with self.authority.tx() as con:
                con.execute('''UPDATE ato_cluster.workflows SET lease_until=NULL WHERE id=%s AND lease_owner=%s AND fence=%s''',
                            (identity,self.owner,fence))

    def fence(self, con, control, *, stop_ok=True):
        require(type(control.get('fence')) is int and control['fence']>0
                and isinstance(control.get('owner_id'),str) and 1<=len(control['owner_id'])<=128,'USAGE')
        require('control_epoch' not in control or (type(control['control_epoch']) is int and control['control_epoch']>=0),'USAGE')
        row = self.get(control['workflow_id'], con, lock=True)
        require(con.execute('''SELECT 1 FROM ato_cluster.workflows WHERE id=%s AND lease_owner=%s AND fence=%s
            AND lease_until>clock_timestamp()''', (row['id'],control['owner_id'],control['fence'])).fetchone(), 'LEASE_LOST')
        if 'control_epoch' in control:
            require(row['control_epoch'] == control['control_epoch'], 'STALE_REQUEST')
        require(stop_ok or not row['stop_requested'], 'STOPPED')
        return row

    def control(self, identity):
        value = self.context.get()
        require(value and value['workflow_id'] == identity, 'LEASE_LOST')
        with self.authority.tx() as con:
            row = self.fence(con, value)
            con.execute("UPDATE ato_cluster.workflows SET lease_until=clock_timestamp()+%s*interval '1 second' WHERE id=%s",
                        (self.seconds,identity))
        return {**value, 'control_epoch': row['control_epoch']}

    def is_stop_requested(self, identity):
        return bool(self.get(identity)['stop_requested'])

    def save(self, workflow, *, expected_epoch=None, clear_stop=False, require_running=False):
        control = self.context.get()
        require(control and control['workflow_id'] == workflow['id'], 'LEASE_LOST')
        desired = {(n, placement(workflow,n)) for n,s in workflow['state']['nodes'].items() if s['state'] in ACTIVE}
        if any(n == FINAL for n,_ in desired):
            desired.add((FINAL,placement(workflow,FINAL,integration=True)))
        with self.authority.tx() as con:
            # Same node-before-workflow ordering as single-task admissions; lock all targets deterministically.
            targets = sorted(set(workflow['spec']['bindings']))
            rows = con.execute('''SELECT *,heartbeat>clock_timestamp()-interval '90 seconds' AS ready
                FROM ato_cluster.nodes WHERE node_id=ANY(%s) ORDER BY node_id FOR UPDATE''', (targets,)).fetchall()
            current = self.fence(con, control)
            require(expected_epoch is None or current['control_epoch'] == expected_epoch, 'BUSY')
            require(not require_running or not current['stop_requested'], 'STOPPED')
            require(not clear_stop or expected_epoch is not None, 'USAGE')
            old = {(r['name'],r['node_id']) for r in con.execute('SELECT * FROM ato_cluster.workflow_slots WHERE workflow_id=%s', (workflow['id'],)).fetchall()}
            # Invalidating settled products does not create new executing processes.
            # Preserve existing unknown/active slots until cleanup, but do not reserve
            # one slot for every already-idle descendant of a rebuilt subtree.
            desired = {slot for slot in desired if slot in old or (
                workflow['state']['nodes'][slot[0]]['state'] not in {'invalidating','resetting'}
                and not (workflow['state']['nodes'][slot[0]]['state']=='unknown'
                         and workflow['state']['nodes'][slot[0]].get('artifact')))}
            # Losing contact with an already verified, settled product does not
            # invent a new process reservation. Existing uncertain slots are retained.
            for row in rows:
                additional = len([s for s in desired-old if s[1] == row['node_id']])
                if additional:
                    require(row['ready'], 'NODE_UNAVAILABLE')
                    used = con.execute('''SELECT (SELECT count(*) FROM ato_cluster.tasks WHERE node_id=%s AND reserved)
                        +(SELECT count(*) FROM ato_cluster.workflow_slots WHERE node_id=%s) AS n''', (row['node_id'],row['node_id'])).fetchone()['n']
                    require(used + additional <= row['capacity'], 'NODE_CAPACITY')
            for name,nid in desired-old:
                con.execute('INSERT INTO ato_cluster.workflow_slots VALUES(%s,%s,%s)', (workflow['id'],name,nid))
            for name,nid in old-desired:
                con.execute('DELETE FROM ato_cluster.workflow_slots WHERE workflow_id=%s AND name=%s AND node_id=%s', (workflow['id'],name,nid))
            collaboration.capture(workflow)
            con.execute('UPDATE ato_cluster.workflows SET state=%s::jsonb,updated_at=%s WHERE id=%s',
                        (packed(workflow['state']),time.time(),workflow['id']))
            if clear_stop:
                con.execute('UPDATE ato_cluster.workflows SET stop_requested=false,control_epoch=control_epoch+1 WHERE id=%s',
                            (workflow['id'],))

    def collaborate(self, parent_id, name, operation, args, *, actor, origin):
        key = args["request_id"]
        request = {k: v for k, v in args.items() if k != "request_id"}
        with self.authority.tx() as con:
            self.authority._request_lock(con, actor, operation, key)
            existing = self.authority.request(actor, operation, key, request, con)
        if existing is not None:
            return existing
        with self.lease(parent_id):
            with self.authority.tx() as con:
                self.authority._request_lock(con, actor, operation, key)
                existing = self.authority.request(actor, operation, key, request, con)
                if existing is not None:
                    return existing
                parent = self.fence(con, self.context.get())
                result, changed = collaboration.mutate(parent, name, operation, args, actor=actor, origin=origin)
                if changed:
                    collaboration.capture(parent)
                    con.execute("UPDATE ato_cluster.workflows SET state=%s::jsonb,updated_at=%s WHERE id=%s",
                                (packed(parent["state"]), time.time(), parent_id))
                self.authority.record_request(con, actor, operation, key, request, result)
                return result

    def stop(self, identity, value=True, *, expected_epoch=None):
        with self.authority.tx() as con:
            row = self.get(identity, con, lock=True)
            require(expected_epoch is None or row['control_epoch'] == expected_epoch, 'BUSY')
            con.execute('UPDATE ato_cluster.workflows SET stop_requested=%s,control_epoch=control_epoch+1,updated_at=%s WHERE id=%s', (value,time.time(),identity))

    def member(self, task_id, con=None):
        if con is None:
            with self.authority.tx() as tx:
                return self.member(task_id, tx)
        member = con.execute("SELECT workflow_id,name FROM ato_cluster.workflow_tasks WHERE task_id=%s",
                             (task_id,)).fetchone()
        if member:
            parent = self.get(member["workflow_id"], con)
            require(parent["state"]["nodes"].get(member["name"], {}).get("task_id") == task_id, "STATE_CORRUPT")
            return parent
        old = con.execute("""SELECT 1 FROM ato_cluster.workflows w, jsonb_each(w.state->'nodes') n
            WHERE w.id LIKE 'workflow-%%' AND n.value->>'task_id'=%s LIMIT 1""", (task_id,)).fetchone()
        require(not old, "LEGACY_TASK_STATE")
        return None

    def resolve(self, task_id):
        with self.authority.tx() as con:
            task = self.authority.lookup(task_id, con)
            parent = self.lookup(task_id, con)
            member = self.member(task_id, con)
            require(sum(row is not None for row in (task, parent, member)) <= 1, "TASK_ID_COLLISION")
            return task, parent or member

    def identities(self, *, cursor, limit):
        with self.authority.tx() as con:
            return con.execute("""SELECT task_id FROM (
                SELECT task_id FROM ato_cluster.tasks
                UNION
                SELECT id AS task_id FROM ato_cluster.workflows WHERE id LIKE 'task-%%'
                UNION
                SELECT task_id FROM ato_cluster.workflow_tasks
            ) ids WHERE task_id > %s ORDER BY task_id LIMIT %s""", (cursor, limit)).fetchall()

    def enqueue(self, principal, operation, key, request, parent_id, arguments):
        with self.authority.tx() as con:
            self.authority._request_lock(con,principal,operation,key)
            replay = self.authority.request(principal,operation,key,request,con)
            if replay is not None:
                return replay
            if operation == 'resume':
                self.authority.require_admission(con)
            row = self.get(parent_id, con, lock=True)
            if operation == 'stop':
                con.execute('UPDATE ato_cluster.workflows SET stop_requested=true,control_epoch=control_epoch+1 WHERE id=%s', (row['id'],))
                con.execute("UPDATE ato_cluster.workflow_commands SET state='superseded' WHERE workflow_id=%s AND state IN ('pending','executing','unknown') AND operation='resume'", (row['id'],))
            frozen_arguments = dict(arguments, _control_epoch=row['control_epoch'])
            if 'node_id' in arguments:
                node = row['state']['nodes'].get(arguments['node_id'])
                require(node, 'NOT_FOUND')
                frozen_arguments['_generation'] = node['generation']
                if operation in {'answer', 'resolve', 'resume', 'recover'}:
                    frozen_arguments['_run_id'] = node['run_id']
                    frozen_arguments['_input_sha256'] = digest(node['manifest'])
            identity = new_id('command')
            con.execute('''INSERT INTO ato_cluster.workflow_commands(id,workflow_id,operation,principal,arguments)
                VALUES(%s,%s,%s,%s,%s::jsonb)''', (identity,row['id'],operation,principal,packed(frozen_arguments)))
            receipt = dict(task_id=request['task_id'], parent_task_id=row['id'], command_id=identity,
                           dispatch='pending', operation=operation)
            con.execute('INSERT INTO ato_cluster.requests VALUES(%s,%s,%s,%s,%s,%s::jsonb)',
                        (self.authority.cluster_id,principal,operation,key,digest(request),packed(receipt)))
            return receipt

    def commands(self, identity, cursor=0, limit=20):
        with self.authority.tx() as con:
            return con.execute('''SELECT id,seq,operation,principal,state,result FROM ato_cluster.workflow_commands
                WHERE workflow_id=%s AND seq>%s ORDER BY seq LIMIT %s''',(identity,cursor,limit)).fetchall()
