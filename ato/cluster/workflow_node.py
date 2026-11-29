"""Node effects for shared workflows; all effect parameters derive from PostgreSQL."""
from copy import deepcopy
import json
import time

from ato import joint_review, worktree
from ato.spec import TaskError, canonical_json, require
from ato.workflows.backend import LocalBackend
from ato.workflows.products import integrate, ancestor
from ato.workflows.spec import FINAL, digest
from ato.workflows.store import WorkflowStore
from ato.cluster.workflow_store import PgWorkflowStore, placement
from ato.cluster.workflow_spec import local_view, local_document
from ato.cluster.workflow_products import Bundles


class FencedBackend(LocalBackend):
    def __init__(self, node, mirror, pg, con, control):
        super().__init__(node.local,mirror,child_env=node.config.worker_environment())
        self.node,self.pg,self.con,self.control = node,pg,con,control

    def require_pass(self, task):
        super().require_pass(task)
        reviewer=task.get('reviewer') or task['spec'].get('reviewer')
        if reviewer:
            receipt=(self.tasks.review_group(task['id']) if joint_review.is_panel(reviewer)
                     else self.tasks.latest_review(task['id']))
            require(receipt and receipt['run_id']==task['active_run_id'],'CHECKS_REQUIRED')

    def launch(self, workflow, name, run):
        current = self.pg.fence(self.con,self.control,stop_ok=False)
        require(current['state']['nodes'][name]['generation'] == workflow['state']['nodes'][name]['generation'],'STALE_REQUEST')
        super().launch(workflow,name,run)


def mirror(node, view):
    journal = WorkflowStore(node.local.db_file)
    state = {**deepcopy(view['state']), 'cluster_mirror': True}
    # This is only the node runner's local STOP/start cache, never scheduler authority.
    with journal.tx() as con:
        existing = con.execute('SELECT state_json FROM workflows WHERE id=?', (view['id'],)).fetchone()
        if existing:
            prior = json.loads(existing['state_json'])
            require(prior.get('cluster_mirror') and prior.get('cluster_id') == node.config.cluster_id
                    and prior.get('mirror_node_id') == node.config.node_id, 'TASK_ID_COLLISION')
        else:
            journal.reserve_identities(con, view['id'], [child['task_id'] for child in state['nodes'].values()])
        state.update(cluster_id=node.config.cluster_id, mirror_node_id=node.config.node_id)
        con.execute('''INSERT INTO workflows(id,owner,request_key,request_digest,spec_json,spec_digest,state_json,
            stop_requested,control_epoch,created_at,updated_at,status) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)
            ON CONFLICT(id) DO UPDATE SET spec_json=excluded.spec_json,spec_digest=excluded.spec_digest,
            state_json=excluded.state_json,stop_requested=excluded.stop_requested,control_epoch=excluded.control_epoch,
            updated_at=excluded.updated_at,status=excluded.status''',
            (view['id'],'cluster-mirror',view['id'],view['request_digest'],canonical_json(view['spec']).decode(),
             digest(view['spec']),canonical_json(state).decode(),int(view['stop_requested']),view['control_epoch'],view['created_at'],time.time(),state['status']))
        # The current local journal indexes child membership separately. Populate it
        # for mirrors as well so ordinary task controls cannot bypass the workflow.
        for child in state['nodes'].values():
            con.execute('INSERT OR IGNORE INTO workflow_tasks(task_id,workflow_id) VALUES(?,?)',
                        (child['task_id'],view['id']))
            bound = con.execute('SELECT workflow_id FROM workflow_tasks WHERE task_id=?', (child['task_id'],)).fetchone()
            require(bound['workflow_id'] == view['id'],'BINDING_CHANGED')
    return journal


def bundle_binding(workflow, name, artifact=None):
    n = workflow['state']['nodes'][name]
    return {'parent_task_id':workflow['id'],'parent_spec_sha256':workflow['spec_digest'],
            'repo':workflow['spec']['repo_alias'],'name':name,'task_id':n['task_id'],'generation':n['generation'],
            'run_id':(artifact or {}).get('run_id'), 'product_id':(artifact or {}).get('product_id'),
            'input_sha256':digest(n['manifest'])}


def expected_bundle(workflow, destination, source):
    nodes = workflow['state']['nodes']
    if source == '__integration__':
        require(destination == FINAL,'NOT_FOUND')
        manifest=nodes[FINAL]['manifest']
        bundle=manifest['integrated_bundle']
        input_node={**nodes[FINAL],'manifest':{k:v for k,v in manifest.items() if k!='integrated_bundle'}}
        bound={**workflow,'state':{'nodes':{FINAL:input_node}}}
        require(bundle['manifest']['binding']==bundle_binding(bound,FINAL)
                and bundle['manifest']['commit']==manifest['base_commit']
                and bundle['manifest']['tree']==manifest['input_tree']
                and bundle['manifest']['initial_base']==workflow['spec']['base_commit'],'INVALID_EVIDENCE')
        return bundle, placement(workflow,FINAL,integration=True)
    require(source in nodes and nodes[source]['state'] == 'passed','CHECKS_REQUIRED')
    deps = workflow['spec']['order'] if destination == FINAL else next(n['depends_on'] for n in workflow['spec']['nodes'] if n['id']==destination)
    require(source in deps,'NOT_FOUND')
    a = nodes[source]['artifact']
    require(a and a['run_id'] == nodes[source]['run_id'],'PRODUCT_CHANGED')
    manifest=a['bundle']['manifest']
    require(manifest['binding']==bundle_binding(workflow,source,a)
            and manifest['commit']==a['commit'] and manifest['tree']==a['tree']
            and manifest['initial_base']==workflow['spec']['base_commit'],'INVALID_EVIDENCE')
    return a['bundle'], placement(workflow,source)


def call(node, operation, args):
    if operation == 'workflow_validate':
        require(set(args)=={'repo','spec'},'USAGE')
        with node.authority.tx() as con:
            node._binding(con)
        return local_document(node,args['repo'],args['spec'])
    require({'workflow_id','name'} <= args.keys(),'USAGE')
    require(set(args) <= {'workflow_id','name','owner_id','fence','control_epoch','payload'},'USAGE')
    pg = PgWorkflowStore(node.authority)
    initial = pg.get(args['workflow_id'])
    name = args['name']
    require(name in initial['state']['nodes'],'NOT_FOUND')
    task_id = initial['state']['nodes'][name]['task_id']
    payload = args.get('payload',{})
    require(isinstance(payload,dict),'USAGE')
    reads = {'workflow_query','workflow_evidence','workflow_bundle_read'}
    with node.journal.lock(task_id), node.authority.tx() as con:
        policy = node._binding(con)
        wf = pg.get(initial['id'],con) if operation in reads else pg.fence(con,args)
        site = placement(wf,name,integration=operation in {'workflow_integrate','workflow_resolve'})
        if operation == 'workflow_bundle_read':
            bundle, site = expected_bundle(wf,name,payload['source'])
        elif operation in {'workflow_bundle_receive','workflow_bundle_publish'}:
            bundle, _ = expected_bundle(wf,name,payload['source'])
            site = placement(wf,name,integration=payload['source'] != '__integration__')
        require(site == node.config.node_id,'NOT_FOUND')
        if operation in {'workflow_integrate','workflow_submit','workflow_resume','workflow_bundle_receive','workflow_bundle_publish'}:
            require(con.execute('SELECT 1 FROM ato_cluster.workflow_slots WHERE workflow_id=%s AND name=%s AND node_id=%s',
                                (wf['id'],name,site)).fetchone(),'NODE_CAPACITY')
        owner = policy['principals'].get(wf['owner'],{})
        require('control' in owner.get('scopes',[]) and wf['spec']['repo_alias'] in owner.get('grants',{}).get(site,[]),'FORBIDDEN')
        if operation not in reads:
            node.journal.record_fence(task_id,args['fence'],wf['control_epoch'])
        view = local_view(node,wf)
        bundles = Bundles(node.journal.directory/'workflow-bundles')
        root = view['spec']['repo_root']
        if operation == 'workflow_bundle_read':
            require(payload['bundle_id'] == bundle['bundle_id'],'NOT_FOUND')
            return bundles.read(bundle['bundle_id'],payload.get('offset',0))
        if operation in {'workflow_bundle_receive','workflow_bundle_publish'}:
            require(not wf['stop_requested'],'STOPPED')
            require(payload['bundle_id'] == bundle['bundle_id'],'NOT_FOUND')
            if operation.endswith('receive'):
                return bundles.receive(bundle['bundle_id'],bundle['manifest'],payload['offset'],payload['data'],payload['sha256'])
            return bundles.publish(root,bundle['bundle_id'],bundle['manifest'])
        journal = WorkflowStore(node.local.db_file, readonly=True) if operation in reads else mirror(node,view)
        backend = FencedBackend(node,journal,pg,con,args)
        n = view['state']['nodes'][name]
        if operation == 'workflow_query':
            if not (n['manifest'] or {}).get('base_commit'):
                # No run may start until the input manifest is committed in shared authority.
                return {'state':'absent'}
            return backend.query(view,name)
        if operation == 'workflow_stop':
            backend.stop(task_id)
            return {'stopped':True}
        if operation == 'workflow_evidence':
            from ato.workflows.interfaces import execution_evidence
            from ato.workflows.engine import Engine
            evidence = execution_evidence(Engine(node.local, backend=backend, store=journal),
                                          view, name, payload['operation'], payload['arguments'])
            return joint_review.public(evidence, view['spec'])
        if operation == 'workflow_answer':
            command = con.execute('SELECT * FROM ato_cluster.workflow_commands WHERE id=%s AND workflow_id=%s',(payload['command_id'],wf['id'])).fetchone()
            require(command and command['state']=='executing' and command['operation']=='answer','FORBIDDEN')
            actor = policy['principals'].get(command['principal'],{})
            require('human' in actor.get('scopes',[]) and wf['spec']['repo_alias'] in actor.get('grants',{}).get(site,[]),'FORBIDDEN')
            a = command['arguments']
            require(a['node_id'] == name and a['_control_epoch'] == wf['control_epoch']
                    and a['_generation'] == n['generation'] and a['_run_id'] == n['run_id']
                    and a['_input_sha256'] == digest(n['manifest']), 'STALE_REQUEST')
            from ato.workflows.engine import Engine
            return Engine(node.local, backend=backend, store=journal).record_answer(
                view, name, a['question_id'], a['answer'])
        require(not wf['stop_requested'],'STOPPED')
        if operation in {'workflow_integrate','workflow_resolve'}:
            manifest = n['manifest']
            if operation == 'workflow_resolve':
                command = con.execute('SELECT * FROM ato_cluster.workflow_commands WHERE id=%s AND workflow_id=%s',
                                      (payload['command_id'],wf['id'])).fetchone()
                require(command and command['state']=='executing' and command['operation']=='resolve'
                        and command['arguments']['node_id']==name,'FORBIDDEN')
                commit = command['arguments']['commit']
                wt = manifest['integration']['worktree_path']
                require(worktree.is_clean(wt) and worktree.git_text(wt,'rev-parse','HEAD')==commit,'INVALID_EVIDENCE')
                require(worktree.git_run(wt,'rev-parse','--verify','--quiet','MERGE_HEAD',allowed=(0,1))[1]==1,'INVALID_EVIDENCE')
                require(all(ancestor(wt,c,commit) for c in (wf['spec']['base_commit'],manifest['conflict']['previous_head'],manifest['conflict']['commit'])),'INVALID_EVIDENCE')
                return {'commit':commit,'recorded_at':time.time()}
            require(n['state'] in {'reserved','preparing'},'STALE_REQUEST')
            # Each dependency must be published locally with the exact authorized bundle before merging.
            for dep in manifest['dependencies']:
                expected, _ = expected_bundle(wf,name,dep['node'])
                require(dep == {'node':dep['node'],**wf['state']['nodes'][dep['node']]['artifact']},'PRODUCT_CHANGED')
                require(bundles.path(expected['bundle_id'],'.published.json').exists(),'INVALID_EVIDENCE')
            try:
                integrate(view,name,manifest)
            except TaskError as exc:
                if exc.code != 'DECISION_CONFLICT':
                    raise
                return {'manifest':manifest,'conflict':True}
            manifest['input_tree'] = worktree.git_text(root,'rev-parse',manifest['base_commit']+'^{tree}')
            if name == FINAL:
                manifest.pop('integrated_bundle',None)
                manifest['integrated_bundle'] = bundles.export(root,bundle_binding(view,name),manifest['base_commit'],manifest['input_tree'],wf['spec']['base_commit'])
            return {'manifest':manifest,'conflict':False}
        if operation in {'workflow_submit','workflow_resume'}:
            require(n['state'] in {'preparing','launching','resuming'},'STALE_REQUEST')
            require(n['manifest'] and n['manifest'].get('base_commit'),'INVALID_EVIDENCE')
            if name == FINAL:
                bm=n['manifest']['integrated_bundle']['manifest']
                require(bm['commit']==n['manifest']['base_commit'] and bm['tree']==n['manifest']['input_tree'],'INVALID_EVIDENCE')
                require(bundles.path(n['manifest']['integrated_bundle']['bundle_id'],'.published.json').exists(),'INVALID_EVIDENCE')
            # Recheck shared dependencies and actual local adapter support at dispatch.
            for dep in n['manifest']['dependencies']:
                expected_bundle(wf,name,dep['node'])
                require(dep == {'node':dep['node'],**wf['state']['nodes'][dep['node']]['artifact']},'PRODUCT_CHANGED')
            from ato.cluster.node import capabilities
            from ato.cluster.workflow_spec import review_capability, worker_capability
            facts = capabilities()
            spec = view['spec']['parent'] if name == FINAL else next(x['spec'] for x in view['spec']['nodes'] if x['id']==name)
            if name != FINAL:
                worker_capability(spec, facts)
            review_capability(spec,facts)
            result = backend.resume(view,name) if operation.endswith('resume') else backend.submit(view,name)
            return {'run_id':result}
        if operation == 'workflow_artifact':
            require(backend.query(view,name)['state']=='verified','CHECKS_REQUIRED')
            artifact = backend.artifact(task_id)
            artifact['bundle'] = bundles.export(root,bundle_binding(view,name,artifact),artifact['commit'],artifact['tree'],wf['spec']['base_commit'])
            return artifact
        raise TaskError('USAGE')
