"""Remote workflow backend. No task database or Git checkout on controllers."""
from ato.spec import EXECUTION_POLICY, TaskError, require
from ato.workflows import collaboration
from ato.workflows.engine import Engine
from ato.workflows.spec import FINAL
from ato.cluster.workflow_store import placement


class RemoteBackend:
    def __init__(self, store, client):
        self.store,self.client = store,client

    def rpc(self, workflow, name, operation, payload=None, *, site=None, read=False):
        if read and self.store.context.get():
            self.store.control(workflow['id'])  # Renew during long dependency reconciliation too.
        control = {'workflow_id':workflow['id']} if read else self.store.control(workflow['id'])
        site = site or placement(workflow, name)
        if operation in {"workflow_submit", "workflow_resume"}:
            health = self.store.authority.node_health(site)
            require(health.get("ready"), "NODE_UNAVAILABLE")
            require(health.get("execution_policy") == EXECUTION_POLICY["execution_policy"],
                    "RUNTIME_HANDOVER_INCOMPATIBLE")
        return self.client.call(site, operation, {**control, "name": name, "payload": payload or {}})

    def transfer(self, workflow, name, source, bundle, source_site, target):
        if source_site == target:
            return
        binding = {'source': source, 'bundle_id': bundle['bundle_id']}
        try:
            status = self.rpc(workflow, name, 'workflow_bundle_status', binding, site=target, read=True)
        except TaskError as exc:
            # Older nodes lack the status RPC and still support full transfer.
            if exc.code != 'USAGE':
                raise
        else:
            if status['published']:
                return {'bundle_id': bundle['bundle_id'], 'commit': bundle['manifest']['commit'],
                        'tree': bundle['manifest']['tree']}
        offset = 0
        while True:
            # Reads are authorized against current shared dependency state, never caller manifests.
            part = self.rpc(workflow,name,'workflow_bundle_read',
                {'source':source,'bundle_id':bundle['bundle_id'],'offset':offset},site=source_site,read=True)
            require(part['bundle_id']==bundle['bundle_id'] and part['offset']==offset,'INVALID_EVIDENCE')
            self.rpc(workflow,name,'workflow_bundle_receive',
                {'source':source, **{k:part[k] for k in ('bundle_id','offset','data','sha256')}},site=target)
            if part['next_offset'] is None:
                break
            require(type(part['next_offset']) is int and offset < part['next_offset'] <= bundle['manifest']['bytes'],'INVALID_EVIDENCE')
            offset = part['next_offset']
        return self.rpc(workflow, name, 'workflow_bundle_publish', binding, site=target)

    def integrate(self, workflow, name, manifest):
        site = placement(workflow,name,integration=True)
        for dep in manifest['dependencies']:
            self.transfer(workflow,name,dep['node'],dep['bundle'],placement(workflow,dep['node']),site)
        response = self.rpc(workflow,name,'workflow_integrate',site=site)
        manifest.clear()
        manifest.update(response['manifest'])
        if response['conflict']:
            raise TaskError('DECISION_CONFLICT')
        return manifest['base_commit']

    def submit(self, workflow, name):
        if name == FINAL:
            self.transfer(workflow,name,'__integration__',workflow['state']['nodes'][name]['manifest']['integrated_bundle'],
                          placement(workflow,name,integration=True),placement(workflow,name))
        return self.rpc(workflow,name,'workflow_submit')['run_id']

    def resume(self, workflow, name):
        return self.rpc(workflow,name,'workflow_resume')['run_id']

    def sync_live(self, workflow, name):
        node = workflow["state"]["nodes"][name]
        if (name == FINAL or workflow["stop_requested"] or node["state"] not in {"launching", "running"}
                or not node.get("run_id") or not collaboration.records(workflow, name)):
            return
        spec = next(item["spec"] for item in workflow["spec"]["nodes"] if item["id"] == name)
        if spec["worker_contract"]["agent"].get("transport") == "app_server":
            self.rpc(workflow, name, "workflow_sync_input",
                     {"run_id": node["run_id"], "generation": node["generation"]})

    def query(self, workflow, name):
        return self.rpc(workflow,name,'workflow_query',read=True)

    def member(self, task_id):
        wf = self.store.member(task_id)
        require(wf,'NOT_FOUND')
        return wf,next(n for n,s in wf['state']['nodes'].items() if s['task_id']==task_id)

    def artifact(self, task_id):
        wf,name = self.member(task_id)
        return self.rpc(wf,name,'workflow_artifact')

    def stop(self, task_id):
        wf,name = self.member(task_id)
        self.rpc(wf,name,'workflow_stop')

    def evidence(self, task_id):
        wf,name = self.member(task_id)
        return self.rpc(wf,name,'workflow_evidence',{'operation':'execution','arguments':{}},read=True)


class ClusterEngine(Engine):
    def __init__(self, store, client):
        super().__init__(None,store=store,backend=RemoteBackend(store,client))

    def integrate(self, workflow, name, manifest):
        return self.backend.integrate(workflow,name,manifest)

    def input_tree(self, workflow, name):
        return workflow['state']['nodes'][name]['manifest']['input_tree']

    def _open_questions(self, task_id):
        workflow, name = self.backend.member(task_id)
        if self.backend.query(workflow, name)['state'] in {'absent', 'prepared'}:
            return []
        return self.backend.evidence(task_id)['pending']

    def stop(self, identity):
        self.store.stop(identity)
        try:
            with self.store.lease(identity):
                self._propagate_stop(self.store.get(identity))
        except TaskError as exc:
            if exc.code != 'BUSY':
                raise
            # A different controller owns effects; the durable STOP fences its next
            # admission and its scheduler will propagate cleanup under that lease.
        return self.status(identity)

    def resume(self, identity, *, node_id=None, return_status=True):
        # Reuse the local state planner, but commit against PostgreSQL authority.
        # Never enter the SQLite control journal on a remote controller.
        with self.store.lease(identity):
            workflow = self.store.get(identity)
            self._plan_resume(workflow, [], node_id=node_id)
            self.store.save(workflow, expected_epoch=workflow['control_epoch'], clear_stop=True)
        return self.status(identity) if return_status else None

    def accept(self, identity, *, return_status=True, **arguments):
        with self.store.lease(identity):
            workflow = self.store.get(identity)
            self._plan_accept(workflow, [], **arguments)
            self.store.save(workflow, expected_epoch=workflow['control_epoch'], require_running=True)
        return self.status(identity) if return_status else None

    def resolve_command(self, workflow, args, command_id):
        name = args['node_id']
        node = workflow['state']['nodes'].get(name)
        require(node and node['state']=='integration_conflict','NOT_RESUMABLE')
        node['manifest']['resolution'] = self.backend.rpc(workflow,name,'workflow_resolve',{'command_id':command_id},
                                                         site=placement(workflow,name,integration=True))
        node.update(state='pending',error=None)
        self.store.save(workflow)
        return {'resolved':True}
