"""Public cluster workflow facade and durable control commands."""
from copy import deepcopy
from ato.spec import TaskError, require, canonical_json
from ato.server.spec_schema import ALIAS, schema, text, integer
from ato.workflows.interfaces import operations, summary, NODE, WF, KEY
from ato.cluster.store import digest
from ato.cluster.workflow_store import PgWorkflowStore
from ato.cluster.workflow_backend import ClusterEngine
from ato.cluster.workflow_spec import freeze


def manifests():
    result = operations()
    for op in ('workflow_validate','workflow_submit'):
        scope,shape,_ = result[op]
        spec = shape['properties']['spec']
        spec['properties'].update(integration_node_id=deepcopy(ALIAS), final_node_id=deepcopy(ALIAS))
        spec['required'] += ['integration_node_id','final_node_id']
        spec['properties']['base_ref'] = text(64,pattern='^(?:[0-9a-f]{40}|[0-9a-f]{64})$')
        child = spec['properties']['nodes']['items']
        child['properties'].pop('backend')
        child['properties']['node_id'] = deepcopy(ALIAS)
        child['required'].append('node_id')
        result[op] = (scope,shape,'Freeze a cross-device DAG on explicit configured nodes, fixed base and explicit worker/reviewer timeouts; never local fallback.')
    result['workflow_accept'][1]['properties'].update(
        run_id=text(36,pattern='^run-[0-9a-f]{32}$'), generation=integer(0,16),
        input_sha256=text(64,pattern='^[0-9a-f]{64}$'))
    result['workflow_accept'][1]['required'] += ['run_id','generation','input_sha256']
    result['workflow_answer'] = ('human',schema({'workflow_id':WF,'node_id':NODE,'request_id':KEY,
        'question_id':text(80,pattern='^request-[0-9a-f]{32}$'),'answer':text(8192)},
        ('workflow_id','node_id','request_id','question_id','answer')),'Answer an exact child question; separate human authority required.')
    result['workflow_status'][1]['properties'].update(command_cursor=integer(0,2**63-1),command_limit=integer(1,100))
    return result


def authorized(service, principal, wf):
    require(wf['owner']==principal.name or 'human' in principal.scopes,'NOT_FOUND')
    require(all(service.allowed(principal,n,wf['spec']['repo_alias']) for n in wf['spec']['bindings']),'NOT_FOUND')


def call(service, principal, operation, args, origin):
    store = PgWorkflowStore(service.store)
    engine = ClusterEngine(store,service.client)
    wf = store.get(args['workflow_id']) if 'workflow_id' in args else None
    if wf:
        authorized(service,principal,wf)
    if operation in {'workflow_submit','workflow_validate'}:
        from ato.adapters.base import has_secret, secret_values
        require(not has_secret(args['spec'],secret_values()),'INVALID_SPEC')
        request_digest = digest({'repo':args['repo'],'spec':args['spec']})
        old = store.find(principal.name,args['request_id'],request_digest) if operation=='workflow_submit' else None
        if old:
            authorized(service,principal,old)
            return {'workflow_id':old['id'],'dispatch':'pending','spec_sha256':old['spec_digest']}
        doc = freeze(service,principal,args['repo'],args['spec'])
        require(len(canonical_json(doc))<=4*1024*1024,'BODY_TOO_LARGE')
        if operation=='workflow_validate':
            return {'valid':True,'spec_sha256':digest(doc),'order':doc['order'],'bindings':doc['bindings'],
                    'capabilities':doc['capabilities'],'backend':'cluster'}
        row = store.create(doc,owner=principal.name,key=args['request_id'],request_digest=request_digest,origin=(origin,None))
        return {'workflow_id':row['id'],'dispatch':'pending','spec_sha256':row['spec_digest']}
    if operation=='workflow_list':
        cursor,limit = args.get('cursor',0),args.get('limit',20)
        rows = store.list(limit=limit,offset=cursor)
        result=[]
        for row in rows:
            try:
                authorized(service,principal,row)
            except TaskError:
                continue
            if 'repo' not in args or args['repo']==row['spec']['repo_alias']:
                result.append({'workflow_id':row['id'],'repo':row['spec']['repo_alias'],
                               'status':engine.view(row)['status'],'updated_at':row['updated_at']})
        return {'workflows':result,'next_cursor':cursor+len(rows) if len(rows)==limit else None}
    if operation=='workflow_status':
        commands = store.commands(wf['id'],args.get('command_cursor',0),args.get('command_limit',20))
        return {**summary(engine.status(wf['id'])),'commands':commands,'owner':wf['owner'],
                'control_epoch':wf['control_epoch'],
                'lease':{'owner_id':wf['lease_owner'],'fence':wf['fence'],'expires_at':wf['lease_until']},
                'next_command_cursor':commands[-1]['seq'] if len(commands)==args.get('command_limit',20) else None}
    if operation=='workflow_evidence':
        n = wf['state']['nodes'].get(args['node_id'])
        require(n,'NOT_FOUND')
        section = args.get('section','manifest')
        if section in {'manifest','history','spec'}:
            from ato.workflows.interfaces import evidence
            result = evidence(engine,wf,args)
            if section == 'manifest':
                from ato.cluster.workflow_store import placement
                result.update(input_sha256=digest(n['manifest']),execution_node_id=placement(wf,args['node_id']),
                              integration_node_id=placement(wf,args['node_id'],integration=True))
                integration=(n.get('manifest') or {}).get('integration')
                if integration:
                    result['integration_worktree_relative_to_ato_home']='v2/worktrees/'+integration['id']
            return result
        return engine.backend.rpc(wf,args['node_id'],'workflow_evidence',
            {k:v for k,v in args.items() if k not in {'workflow_id','node_id'}},read=True)
    return store.enqueue(principal.name,operation,args['request_id'],{k:v for k,v in args.items() if k!='request_id'})
