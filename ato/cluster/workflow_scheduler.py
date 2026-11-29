"""Durable workflow controls plus fenced DAG reconciliation; no controller-side workers."""
from ato.spec import NODE_OBSERVATION_ERRORS, TaskError, require
from ato.cluster.store import packed, digest
from ato.cluster.workflow_store import PgWorkflowStore
from ato.cluster.workflow_backend import ClusterEngine


class WorkflowScheduler:
    def __init__(self, authority, client, owner, seconds):
        self.store = PgWorkflowStore(authority,owner=owner,seconds=max(120,seconds))
        self.engine = ClusterEngine(self.store,client)
        self.cursor = ""

    def command(self, identity):
        control = self.store.control(identity)
        with self.store.authority.tx() as con:
            self.store.fence(con,control)
            # Adopt unfinished controls by their frozen epoch/generation preconditions.
            cmd = con.execute("""SELECT * FROM ato_cluster.workflow_commands WHERE workflow_id=%s AND state IN ('pending','executing','unknown')
                ORDER BY (operation='recover') DESC,(operation='stop') DESC,seq LIMIT 1 FOR UPDATE""",(identity,)).fetchone()
            if not cmd:
                return
            con.execute("UPDATE ato_cluster.workflow_commands SET state='executing' WHERE id=%s",(cmd['id'],))
        a,op = cmd['arguments'],cmd['operation']
        recovering = cmd['state'] != 'pending'
        propagating = False
        try:
            # Revalidate actor grants/scopes at execution time, not only at enqueue time.
            wf = self.store.get(identity)
            with self.store.authority.tx() as con:
                policy = con.execute('SELECT policy FROM ato_cluster.meta WHERE singleton').fetchone()['policy']
            actor = policy['principals'].get(cmd['principal'],{})
            scope = 'human' if op in {'answer','accept','recover'} else 'control'
            require(scope in actor.get('scopes',[]) and (cmd['principal']==wf['owner'] or scope=='human')
                    and all(wf['spec']['repo_alias'] in actor.get('grants',{}).get(n,[]) for n in wf['spec']['bindings']),'FORBIDDEN')
            resumed = recovering and op=='resume' and not wf['stop_requested'] and wf['control_epoch']==a['_control_epoch']+1
            reset_saved = (recovering and op=='resume' and 'node_id' in a
                           and wf['state']['nodes'][a['node_id']]['generation']==a['_generation']+1)
            if op != 'stop' and not resumed:
                require(a['_control_epoch']==wf['control_epoch'],'STALE_REQUEST')
                if 'node_id' in a and not reset_saved:
                    require(a['_generation']==wf['state']['nodes'][a['node_id']]['generation'],'STALE_REQUEST')
            if op=='stop':
                if wf['stop_requested']:
                    propagating = True
                    error = self.engine._propagate_stop(wf)
                    if error:
                        raise error
                    require(wf['state']['status'] == 'stopped', 'REQUEST_UNRESOLVED')
            elif op=='resume':
                if 'node_id' in a and not (reset_saved or resumed):
                    node = wf['state']['nodes'][a['node_id']]
                    require(a['_run_id'] == node['run_id'] and a['_input_sha256'] == digest(node['manifest']),
                            'STALE_REQUEST')
                if reset_saved and not resumed:
                    # Reset state/generations committed before a crash at STOP-clear.
                    self.store.stop(identity,False,expected_epoch=a['_control_epoch'])
                elif not resumed:
                    self.engine.resume(identity,node_id=a.get('node_id'),return_status=False)
            elif op=='accept':
                node = wf['state']['nodes'][a['node_id']]
                require(a['generation']==node['generation'] and a['run_id']==node['run_id']
                        and a['input_sha256']==digest(node['manifest']),'PRODUCT_CHANGED')
                self.engine.accept(identity, node_id=a['node_id'], product_id=a['product_id'],
                    evidence=a['evidence'], actor=cmd['principal'], run_id=a['run_id'],
                    generation=a['generation'], input_sha256=a['input_sha256'], return_status=False)
            elif op=='resolve':
                node=wf['state']['nodes'][a['node_id']]
                resolved=(node.get('manifest') or {}).get('resolution',{}).get('commit')==a['commit']
                if not (recovering and resolved and node['state']!='integration_conflict'):
                    require(a['_run_id'] == node['run_id'] and a['_input_sha256'] == digest(node['manifest']),
                            'PRODUCT_CHANGED')
                    self.engine.resolve_command(wf,a,cmd['id'])
            elif op in {'answer', 'recover'}:
                self.engine.backend.rpc(wf,a['node_id'],'workflow_'+op,{'command_id':cmd['id']})
            result,state = {'ok':True},'acknowledged'
        except TaskError as exc:
            result = {'ok':False,'error':exc.code}
            state = 'unknown' if propagating or exc.code in NODE_OBSERVATION_ERRORS | {
                'BUSY','LEASE_LOST','CLUSTER_UNAVAILABLE','REQUEST_UNRESOLVED'} else 'failed'
        control = self.store.control(identity)
        with self.store.authority.tx() as con:
            self.store.fence(con,control)
            con.execute("UPDATE ato_cluster.workflow_commands SET state=%s,result=%s::jsonb WHERE id=%s AND state='executing'",(state,packed(result),cmd['id']))

        return op

    def tick(self):
        try:
            with self.store.claim(self.cursor) as row:
                if row is None:
                    self.cursor = ""
                    return False
                self.cursor = row['id']
                if self.command(row['id']) != 'stop':
                    self.engine.tick(row['id'], return_status=False)
        except TaskError as exc:
            if exc.code not in NODE_OBSERVATION_ERRORS | {'BUSY','LEASE_LOST','CLUSTER_UNAVAILABLE','NODE_CAPACITY'}:
                raise
            return False
        return True
