"""Cluster placement and remote normalization, without controller filesystem access."""
from copy import deepcopy
from ato.spec import COMMIT_RE, EXECUTION_POLICY, ID_TOKEN, require
from ato.workflows.spec import normalize


def sites(raw):
    require(isinstance(raw,dict) and {'integration_node_id','final_node_id'} <= raw.keys(), 'INVALID_SPEC')
    require(isinstance(raw.get('base_ref'),str) and COMMIT_RE.fullmatch(raw['base_ref']), 'INVALID_SPEC')
    require(isinstance(raw.get('children'),list) and raw['children'], 'INVALID_SPEC')
    values = [raw['integration_node_id'],raw['final_node_id']]
    for n in raw['children']:
        require(isinstance(n,dict) and isinstance(n.get('execution_node_id'),str),'INVALID_SPEC')
        values.append(n['execution_node_id'])
    require(all(isinstance(n, str) and ID_TOKEN.fullmatch(n) for n in values),'INVALID_SPEC')
    return sorted(set(values))


def local_document(node, alias, raw):
    selected = sites(raw)
    require(node.config.node_id in selected,'NOT_FOUND')
    repo = node._repo(alias)
    doc = normalize(repo.root, raw, alias=alias, cluster=True)
    require(doc['base_commit'] == raw['base_ref'],'INVALID_SPEC')
    facts = node.capabilities()
    for child in raw['children']:
        if child['execution_node_id'] == node.config.node_id:
            spec = next(n['spec'] for n in doc['nodes'] if n['id']==child['child_key'])
            worker_capability(spec, facts)
            review_capability(spec, facts)
    if raw['final_node_id'] == node.config.node_id:
        review_capability(doc['parent'],facts)
    return {'document':doc,'capabilities':facts, 'binding':{'root':repo.root,'key':repo.key}}


def worker_capability(spec, facts):
    from ato.cluster.node import require_node_adapter
    contract = spec['worker_contract']
    if contract['agent'].get('transport') == 'app_server':
        native = facts.get('codex_app_server') or {}
        require(native.get('declared') is True and native.get('installed') is True, 'UNSUPPORTED_CAPABILITY')
    if contract['agent']['kind'] == 'dsh':
        from ato.adapters.dsh import DSH_VERSION, require_worker

        dsh = facts.get('dsh_worker') or {}
        versions_match = all(dsh.get(key) == DSH_VERSION for key in ('version', 'headless_version', 'base_version'))
        require(dsh.get('protocol_compatible') is True and versions_match, 'UNSUPPORTED_CAPABILITY',
                detail='The execution node has no compatible DSH headless protocol.')
        modes = (facts.get('adapter_modes') or {}).get('workers', {}).get('dsh', {})
        require_worker(contract, facts={**dsh, 'modes': modes})
        return
    permissions = contract.get('permissions') or {}
    require_node_adapter(facts, 'workers', contract['agent']['kind'], contract['sandbox'],
                         network=permissions.get('network_access', True))


def review_capability(spec, facts):
    from ato.cluster.node import require_node_adapter
    rev = spec.get('reviewer')
    for r in (rev.get('members') or [rev]) if rev else []:
        require_node_adapter(facts, 'reviewers', r['agent']['kind'], 'read-only')


def freeze(service, principal, alias, raw):
    require(raw.get('repo') == alias,'INVALID_REPO')
    selected = sites(raw)
    require(all(service.allowed(principal,n,alias) for n in selected),'NOT_FOUND')
    service.store.ready()
    replies = {n:service.client.call(n,'workflow_validate',{'repo':alias,'spec':raw}) for n in selected}
    require(all((r["capabilities"].get("runtime") or {}).get("execution_policy") == EXECUTION_POLICY["execution_policy"]
                for r in replies.values()), "RUNTIME_HANDOVER_INCOMPATIBLE")
    doc = deepcopy(replies[raw['final_node_id']]['document'])
    doc.update(repo_root=alias,repo_key=alias,repo_alias=alias,
               integration_node_id=raw['integration_node_id'],final_node_id=raw['final_node_id'],
               bindings={n:r['binding'] for n,r in replies.items()},
               capabilities={n:r['capabilities'] for n,r in replies.items()})
    for child in doc['nodes']:
        nid = next(n['execution_node_id'] for n in raw['children'] if n['child_key']==child['id'])
        child.update(node_id=nid,
                     spec=next(n['spec'] for n in replies[nid]['document']['nodes'] if n['id']==child['id']))
    return doc


def local_view(node, workflow):
    view = deepcopy(workflow)
    repo = node._repo(workflow['spec']['repo_alias'])
    require(workflow['spec']['bindings'][node.config.node_id] == {'root':repo.root,'key':repo.key},'BINDING_CHANGED')
    view['spec'].update(repo_root=repo.root,repo_key=repo.key)
    return view
