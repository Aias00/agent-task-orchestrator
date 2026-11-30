"""Cross-device vertical fixtures. Authenticated protocol + real isolated PostgreSQL/Git.

Not executed during implementation. No real providers, user homes, remote hosts or live DSNs.
"""
from concurrent.futures import ThreadPoolExecutor
from copy import deepcopy
import base64
import os
from pathlib import Path
import threading
import unittest
from unittest.mock import patch

from fixtures import ClusterFixture
from test_workflows import contract
from ato import executor, worktree, config
from ato.executor import execute_run as synthetic_execute_run
from ato.adapters.base import WorkerResult
from ato.cluster import SCHEMA_VERSION
from ato.cluster.service import ClusterService
from ato.cluster.workflow_backend import ClusterEngine
from ato.cluster.workflow_store import PgWorkflowStore, placement
from ato.cluster.workflow_products import Bundles, CHUNK
from ato.cluster.store import digest
from ato.spec import TaskError, canonical_json, sha256_bytes
from ato.workflows import runner
from ato.workflows.spec import FINAL


class CrossDeviceTests(ClusterFixture, unittest.TestCase):
    def setUp(self):
        super().setUp()
        self.pg = PgWorkflowStore(self.store,owner='synthetic-workflow-controller')
        self.engine = ClusterEngine(self.pg,self.transport)
        self.launches = []
        def launch(backend,wf,name,run):
            self.launches.append((wf['id'],name,run['id']))
        self.enterContext(patch('ato.workflows.backend.LocalBackend.launch',new=launch))
        self.enterContext(patch('ato.executor.get_worker_runner',side_effect=AssertionError('No provider')))
        self.enterContext(patch('ato.reviewer.get_reviewer_runner',side_effect=AssertionError('No provider')))

    def workflow_spec(self, *, diamond=False, manual=False):
        entries = [('a',[],'node-a'),('b',[],'node-b'),('join',['a','b'],'node-a')]
        if diamond:
            entries = [('a',[],'node-a'),('b',['a'],'node-b'),('c',['a'],'node-a'),('join',['b','c'],'node-b')]
        return dict(schema_version=1,repo='repo',base_ref=self.base,max_parallel=2,
                    integration_node_id='node-a',final_node_id='node-b',worker_contract=contract('parent',manual=manual),
                    children=[dict(child_key=n,depends_on=deps,execution_node_id=site,worker_contract=contract(n)) for n,deps,site in entries])

    def submit_workflow(self, raw=None, key='workflow-fixture'):
        result = self.call('submit',dict(repo='repo',spec=raw or self.workflow_spec(),request_id=key))
        self.assertTrue(result['ok'],result)
        return result['data']['task_id']

    def finish(self, identity, name, effect=None, reviewer=None):
        wf = self.pg.get(identity)
        n = wf['state']['nodes'][name]
        site = placement(wf,name)
        calls=[]
        def worker(request):
            calls.append(name)
            if effect:
                return effect(request)
            (request.worktree/(name+'.txt')).write_text(name)
            return WorkerResult('completed','Synthetic fixture')
        with patch.dict(os.environ,self.node_env[site]), patch('ato.executor.execute_run',new=synthetic_execute_run):
            runner.run(self.nodes[site].local,identity,name,n['run_id'],worker_runner=worker,reviewer_runner=reviewer)
        return calls

    def drain(self, identity):
        for _ in range(20):
            state = self.engine.tick(identity)
            for name,n in state['nodes'].items():
                if n['state']=='launching':
                    self.finish(identity,name)
            if state['status'] in {'completed','waiting_input'}:
                return state
        self.fail('Synthetic DAG did not settle: '+repr(self.pg.get(identity)['state']))

    def test_two_nodes_admitted_together_and_global_limit(self):
        identity=self.submit_workflow()
        state=self.engine.tick(identity)
        self.assertEqual([state['nodes'][n]['state'] for n in ('a','b')],['launching','launching'])
        self.assertEqual(state['nodes']['join']['state'],'pending')
        self.assertEqual(sum(n['reserved'] for n in self.store.nodes()),2)
        tasks=[self.nodes[site].local.get_task(state['nodes'][name]['task_id']) for name,site in [('a','node-a'),('b','node-b')]]
        self.assertNotEqual(tasks[0]['worktree_path'],tasks[1]['worktree_path'])
        self.assertEqual({t['base_commit'] for t in tasks},{self.base})

    def test_join_transfers_exact_contents_and_final_has_no_worker(self):
        identity=self.submit_workflow()
        state=self.drain(identity)
        self.assertEqual(state['status'],'completed')
        wf=self.pg.get(identity)
        join=wf['state']['nodes']['join']
        task=self.nodes['node-a'].local.get_task(join['task_id'])
        self.assertTrue((Path(task['worktree_path'])/'b.txt').is_file())
        final=self.nodes['node-b'].local.get_task(wf['state']['nodes'][FINAL]['task_id'])
        self.assertEqual(final['base_commit'],self.base)
        self.assertEqual(wf['state']['nodes'][FINAL]['artifact']['tree'],wf['state']['nodes'][FINAL]['manifest']['input_tree'])
        self.assertFalse((Path(final['worktree_path'])/(FINAL+'.txt')).exists())
        for name in ('a','b','join'):
            self.assertTrue((Path(final['worktree_path'])/(name+'.txt')).is_file())
        self.assertEqual(worktree.git_text(self.repo_a,'rev-parse','HEAD'),self.base)
        self.assertEqual(worktree.git_text(self.repo_b,'rev-parse','HEAD'),self.base)

    def test_trace_pages_use_frozen_child_and_final_node_placement(self):
        identity = self.submit_workflow()
        self.drain(identity)
        parent = self.pg.get(identity)
        for name in ("a", FINAL):
            with self.subTest(name=name):
                task_id = parent["state"]["nodes"][name]["task_id"]
                site = placement(parent, name)
                store = self.nodes[site].local
                lower = store.list_events(task_id)[-1]["id"]
                for index in range(3):
                    store.append_event(task_id, "fixture", {"index": index})
                rows = store.list_events(task_id, cursor=lower)
                expected = {"task_id": task_id, "parent_task_id": identity, "child_key": name,
                            "events": rows[:2], "next_cursor": rows[1]["id"]}
                addresses = [{"task_id": task_id}, {"task_id": identity, "child_task_id": task_id}]
                if name == FINAL:
                    addresses.append({"task_id": identity})
                for address in addresses:
                    for op, section in (("trace", {}), ("evidence", {"section": "trace"})):
                        result = self.call(op, {**address, **section, "cursor": lower, "limit": 2}, origin="mcp")
                        self.assertTrue(result["ok"], result)
                        self.assertEqual(result["data"], expected)
                wrong = "node-b" if site == "node-a" else "node-a"
                with self.assertRaises(TaskError) as denied:
                    self.transport.call(wrong, "workflow_evidence", {"workflow_id": identity, "name": name,
                        "payload": {"operation": "trace", "arguments": {"cursor": lower, "limit": 2}}})
                self.assertEqual(denied.exception.code, "NOT_FOUND")
                denied = self.call("trace", {"task_id": task_id, "cursor": lower},
                                   principal=self.cfg.principals["reader"])
                self.assertEqual(denied["error"]["code"], "NOT_FOUND")

    def test_diamond_keeps_common_ancestor_identity_across_clones(self):
        identity=self.submit_workflow(self.workflow_spec(diamond=True))
        state=self.drain(identity)
        self.assertEqual(state['status'],'completed')
        nodes=self.pg.get(identity)['state']['nodes']
        a=nodes['a']['artifact']['commit']
        for name in ('b','c','join',FINAL):
            repo=self.repo_a if placement(self.pg.get(identity),name)=='node-a' else self.repo_b
            self.assertEqual(worktree.git_run(repo,'merge-base','--is-ancestor',a,nodes[name]['artifact']['commit'],allowed=(0,1))[1],0)

    def test_missing_placement_and_symbolic_base_never_fall_back(self):
        for mutation in ('node','base','timeout','authorization'):
            raw=self.workflow_spec()
            if mutation=='node': del raw['children'][0]['execution_node_id']
            if mutation=='base': raw['base_ref']='HEAD'
            if mutation=='timeout': raw['worker_contract']['timeout_seconds'] = -1
            if mutation=='authorization': raw['children'][0]['worker_contract']['authorization']='extra powers'
            result=self.call('submit',dict(repo='repo',spec=raw,request_id=mutation))
            self.assertFalse(result['ok'],mutation)
        self.assertFalse(self.pg.list())
        self.assertFalse(self.launches)

    def test_owner_repo_and_node_grants_are_not_interchangeable(self):
        identity=self.submit_workflow()
        reader=self.cfg.principals['reader']
        for principal in (reader,self.human):
            result=self.call('status',{'task_id':identity},principal=principal)
            self.assertFalse(result['ok'])
        raw=self.workflow_spec(); raw['children'][0]['execution_node_id']='unconfigured'
        self.assertFalse(self.call('validate',{'repo':'repo','spec':raw})['ok'])
        self.assertFalse(self.call('validate',{'repo':'/tmp/repo','spec':self.workflow_spec()})['ok'])

    def test_submit_idempotency_survives_node_outage(self):
        identity=self.submit_workflow()
        self.transport.fail_before='workflow_validate'
        other=ClusterService(self.cfg,client=self.transport)
        result=self.call('submit',dict(repo='repo',spec=self.workflow_spec(),request_id='workflow-fixture'),service=other)
        self.assertEqual(result['data']['task_id'],identity)
        raw=self.workflow_spec(); raw['max_parallel']=1
        self.assertEqual(self.call('submit',dict(repo='repo',spec=raw,request_id='workflow-fixture'))['error']['code'],'IDEMPOTENCY_CONFLICT')

    def test_node_capacity_counts_single_tasks_and_workflow_unknowns(self):
        self.submit(key='single-1',node='node-a')
        self.submit(key='single-2',node='node-a')
        identity=self.submit_workflow()
        state=self.engine.tick(identity)
        self.assertEqual(state['nodes']['a']['state'],'pending')
        self.assertEqual(state['nodes']['b']['state'],'launching')
        self.assertEqual(next(n for n in self.store.nodes() if n['node_id']=='node-a')['reserved'],2)

    def test_cluster_cli_validates_submits_and_reads_parent_through_authority(self):
        import json
        from test_execution_and_cli import run_cli

        spec_path = self.root / "parent.json"
        spec_path.write_text(json.dumps(self.workflow_spec()))
        config_flags = ["--config", str(self.config_path)]
        spec_flags = ["--repo", "repo", "--spec", str(spec_path)]
        with patch("ato.cluster.service.NodeClient", return_value=self.transport):
            code, validation = run_cli(["cluster", "validate", *config_flags, *spec_flags], store=None)
            self.assertEqual(code, 0, validation)
            code, submission = run_cli(["cluster", "submit", *config_flags, *spec_flags,
                                        "--request-id", "cli-parent"], store=None)
            self.assertEqual(code, 0, submission)
            parent_id = submission["data"]["task_id"]
            code, result = run_cli(["cluster", "status", *config_flags, "--task-id", parent_id], store=None)
        self.assertEqual(code, 0, result)
        self.assertEqual(result["data"]["final_acceptance"]["execution_node_id"], "node-b")
        self.assertEqual(self.launches, [])

    def test_mixed_listing_and_node_evidence_use_the_shared_task_ids(self):
        parent_id = self.submit_workflow()
        single_id = self.submit(key="ordinary", node="node-b")["task_id"]
        nodes = self.pg.get(parent_id)["state"]["nodes"]
        expected = {parent_id, single_id, *(node["task_id"] for node in nodes.values())}
        seen, cursor = [], None
        for _ in range(len(expected) + 1):
            options = {"limit": 1, **({"cursor": cursor} if cursor else {})}
            page = self.call("list", options)["data"]
            seen.extend(task["task_id"] for task in page["tasks"])
            cursor = page["next_cursor"]
            if cursor is None:
                break
        self.assertEqual(seen, sorted(expected))
        filtered = self.call("list", {"parent_task_id": parent_id, "node": "node-b"})["data"]["tasks"]
        self.assertEqual({task["task_id"] for task in filtered}, {nodes["b"]["task_id"], nodes[FINAL]["task_id"]})
        self.assertFalse(self.call("list", {"parent_task_id": parent_id}, principal=self.human)["ok"])
        self.engine.tick(parent_id)
        self.finish(parent_id, "b")
        self.engine.tick(parent_id)
        evidence = self.call("diff", {"task_id": nodes["b"]["task_id"]})
        self.assertTrue(evidence["ok"], evidence)
        self.assertIn("b.txt", evidence["data"]["summary"]["files_added"])
        self.assertEqual(evidence["data"]["parent_task_id"], parent_id)
        self.assertEqual(self.call("stop", {"task_id": nodes["b"]["task_id"], "request_id": "no"})["error"],
                         {"task_id": parent_id, "code": "PARENT_TASK_CONTROL",
                          "message": str(TaskError("PARENT_TASK_CONTROL"))})

    def test_two_controllers_have_one_owner_and_old_fence_is_rejected(self):
        identity=self.submit_workflow()
        gate=threading.Barrier(2)
        contender_done=threading.Event()
        def race(owner):
            pg=PgWorkflowStore(self.store,owner=owner)
            gate.wait()
            try:
                with pg.lease(identity):
                    control=pg.control(identity)
                    # Hold the winner until the other contender has observed BUSY.
                    self.assertTrue(contender_done.wait(timeout=10))
                    return control
            except TaskError as exc:
                self.assertEqual(exc.code,'BUSY')
                contender_done.set()
        with ThreadPoolExecutor(max_workers=2) as pool:
            controls=list(pool.map(race,['one','two']))
        self.assertEqual(sum(c is not None for c in controls),1)
        old=next(c for c in controls if c)
        with self.pg.lease(identity):
            with self.assertRaises(TaskError) as exc:
                self.transport.call('node-a','workflow_integrate',{**old,'name':'a','payload':{}})
            self.assertEqual(exc.exception.code,'LEASE_LOST')
        self.assertFalse(self.launches)

    def test_lost_launch_reply_reconciles_same_run_and_provider_one_shot(self):
        identity=self.submit_workflow()
        self.transport.fail_after='workflow_submit'
        self.engine.tick(identity)
        wf=self.pg.get(identity)
        tasks=[self.nodes[site].local.get_task(wf['state']['nodes'][n]['task_id']) for n,site in [('a','node-a'),('b','node-b')]]
        self.transport.fail_after=None
        self.engine.tick(identity)
        self.assertEqual(self.finish(identity,'a'),['a'])
        self.assertEqual(self.finish(identity,'a'),[])
        for task,site in zip(tasks,['node-a','node-b']):
            self.assertEqual(len(self.nodes[site].local.list_runs(task['id'])),1)

    def test_unknown_integration_retries_the_same_admission_before_provider_dispatch(self):
        identity = self.submit_workflow()
        self.transport.fail_after = "workflow_integrate"
        state = self.engine.tick(identity)
        child = state["nodes"]["a"]
        self.assertEqual(child["state"], "unknown")
        self.assertIsNone(child["run_id"])
        self.assertEqual(self.launches, [])
        self.assertEqual(sum(n["reserved"] for n in self.store.nodes()), 2)
        self.transport.fail_after = None
        recovered = self.engine.tick(identity)["nodes"]["a"]
        self.assertEqual(recovered["task_id"], child["task_id"])
        self.assertEqual(recovered["state"], "launching")
        self.assertIsNotNone(recovered["run_id"])
        self.assertEqual([entry[1] for entry in self.launches].count("a"), 1)

    def test_uncertain_marker_preserves_slot_and_blocks_join(self):
        identity=self.submit_workflow()
        self.engine.tick(identity)
        n=self.pg.get(identity)['state']['nodes']['a']
        with patch.dict(os.environ,self.node_env['node-a']):
            directory=config.ensure_private_dir(config.runtime_dir()/n['task_id']/n['run_id'])
            (directory/'workflow-started').write_text('unknown prior start')
        state=self.engine.tick(identity)
        self.assertEqual(state['nodes']['a']['state'],'unknown')
        self.assertEqual(state['nodes']['join']['state'],'pending')
        self.assertEqual(sum(n['reserved'] for n in self.store.nodes()),2)
        with self.assertRaises(TaskError): self.engine.resume(identity)

    def test_stop_persists_even_when_remote_is_unreachable(self):
        identity=self.submit_workflow()
        self.engine.tick(identity)
        self.transport.fail_before='workflow_stop'
        state=self.engine.stop(identity)
        self.assertTrue(self.pg.get(identity)['stop_requested'])
        self.assertEqual(state['status'],'stopping')
        self.assertEqual(sum(n['reserved'] for n in self.store.nodes()),2)
        self.transport.fail_before=None
        self.engine.tick(identity)
        self.assertEqual(self.pg.get(identity)['state']['status'],'stopped')

    def test_stop_epoch_fences_previously_admitted_prepare(self):
        identity=self.submit_workflow()
        with self.pg.lease(identity):
            control=self.pg.control(identity)
            self.pg.stop(identity)
            with self.assertRaises(TaskError) as exc:
                self.transport.call('node-a','workflow_integrate',{**control,'name':'a','payload':{}})
            self.assertEqual(exc.exception.code,'STALE_REQUEST')
        self.assertFalse(self.launches)

    def test_generation_invalidates_descendants_and_keeps_history(self):
        identity=self.submit_workflow(self.workflow_spec(diamond=True))
        self.drain(identity)
        old=self.pg.get(identity)['state']['nodes']
        self.engine.resume(identity,node_id='a')
        fresh=self.pg.get(identity)['state']['nodes']
        for name in fresh:
            self.assertEqual(fresh[name]['task_id'],old[name]['task_id'])
            self.assertEqual(fresh[name]['generation'],1)
            self.assertIsNone(fresh[name]['artifact'])
            self.assertIsNone(fresh[name].get('acceptance'))
            self.assertEqual(fresh[name]['history'][0]['run_id'],old[name]['run_id'])
        state=self.drain(identity)
        self.assertEqual(state['status'],'completed')
        self.assertNotEqual(state['nodes'][FINAL]['run_id'],old[FINAL]['run_id'])

    def test_manual_final_needs_human_and_exact_run_input(self):
        identity=self.submit_workflow(self.workflow_spec(manual=True))
        self.assertEqual(self.drain(identity)['status'],'waiting_input')
        n=self.pg.get(identity)['state']['nodes'][FINAL]
        args=dict(task_id=identity,product_id=n['artifact']['product_id'],run_id=n['run_id'],
                  generation=n['generation'],input_sha256=digest(n['manifest']),evidence='actual fixture inspection',request_id='accept')
        self.assertEqual(self.call('accept',args)['error']['code'],'FORBIDDEN')
        # The fixture human lacks node-b: no cross-node authorization inferred from node-a.
        self.assertEqual(self.call('accept',args,principal=self.human)['error']['code'],'NOT_FOUND')
        self.engine.accept(identity,node_id=FINAL,product_id=n['artifact']['product_id'],evidence='synthetic human', actor='fixture-human', run_id=n['run_id'],
                           generation=n['generation'], input_sha256=digest(n['manifest']))
        self.assertEqual(self.engine.tick(identity)['status'],'completed')

    def test_completed_string_without_check_receipts_is_not_a_product(self):
        identity=self.submit_workflow()
        self.engine.tick(identity)
        n=self.pg.get(identity)['state']['nodes']['a']
        st=self.nodes['node-a'].local
        st.update_run(n['run_id'],phase='settled',outcome='completed')
        st.update_task(n['task_id'],status='completed',reason=None)
        state=self.engine.tick(identity)
        self.assertNotEqual(state['nodes']['a']['state'],'passed')
        self.assertIsNone(state['nodes']['a']['artifact'])
        self.assertEqual(state['nodes']['join']['state'],'pending')

    def test_export_chunk_damage_and_wrong_destination_are_rejected(self):
        identity=self.submit_workflow(self.workflow_spec(diamond=True))
        self.engine.tick(identity); self.finish(identity,'a'); self.engine.tick(identity)
        wf=self.pg.get(identity)
        a=wf['state']['nodes']['a']['artifact']
        bundle=a['bundle']
        with self.pg.lease(identity):
            control=self.pg.control(identity)
            part=self.transport.call('node-a','workflow_bundle_read',{'workflow_id':identity,'name':'b',
                'payload':{'source':'a','bundle_id':bundle['bundle_id'],'offset':0}})
            payload={'source':'a',**{k:part[k] for k in ('bundle_id','offset','data','sha256')}}
            payload['sha256']='0'*64
            with self.assertRaises(TaskError):
                self.transport.call('node-b','workflow_bundle_receive',{**control,'name':'b','payload':payload})
            with self.assertRaises(TaskError):
                self.transport.call('node-b','workflow_bundle_read',{'workflow_id':identity,'name':'a',
                    'payload':{'source':'b','bundle_id':bundle['bundle_id'],'offset':0}})

    def test_quarantine_rejects_tree_mismatch_and_incomplete_content(self):
        identity=self.submit_workflow()
        self.engine.tick(identity); self.finish(identity,'a'); self.engine.tick(identity)
        bundle=self.pg.get(identity)['state']['nodes']['a']['artifact']['bundle']
        source=Bundles(self.nodes['node-a'].journal.directory/'workflow-bundles')
        target=Bundles(self.root/'quarantine-test')
        manifest=deepcopy(bundle['manifest']); manifest['tree']='0'*len(manifest['tree'])
        identity_bad=sha256_bytes(canonical_json(manifest))
        data=source.path(bundle['bundle_id'],'.bundle').read_bytes()
        for offset in range(0,len(data),CHUNK):
            part=data[offset:offset+CHUNK]
            target.receive(identity_bad,manifest,offset,base64.b64encode(part).decode(),sha256_bytes(part))
        with self.assertRaises((TaskError,ValueError)):
            target.publish(str(self.repo_b),identity_bad,manifest)
        self.assertEqual(worktree.git_run(self.repo_b,'show-ref','--verify','--quiet','refs/ato/workflow-imports/'+identity_bad,allowed=(0,1))[1],1)
        target.path(identity_bad,'.partial').write_bytes(data[:10])
        with self.assertRaises(TaskError): target.publish(str(self.repo_b),identity_bad,manifest)

    def test_control_intents_are_shared_and_replayed_without_double_generation(self):
        identity=self.submit_workflow()
        self.drain(identity)
        args={'task_id':self.pg.get(identity)['state']['nodes']['a']['task_id'],'request_id':'reset-one'}
        a=self.call('resume',args)['data']
        b=self.call('resume',args)['data']
        self.assertEqual(a,b)
        self.scheduler.workflows.tick()
        self.assertEqual(self.pg.get(identity)['state']['nodes']['a']['generation'],1)
        self.scheduler.workflows.tick()
        self.scheduler.workflows.tick()
        self.assertEqual(self.pg.get(identity)['state']['nodes']['a']['generation'],1)

    def test_crashed_control_reconciles_frozen_intent_without_new_generation(self):
        identity=self.submit_workflow()
        result=self.call('resume',{'task_id':identity,'request_id':'control-crash'})
        command=result['data']['command_id']
        with self.store.tx() as con:
            con.execute("UPDATE ato_cluster.workflow_commands SET state='executing' WHERE id=%s",(command,))
        self.scheduler.workflows.tick()
        self.assertEqual(self.pg.commands(identity)[0]['state'],'failed')
        self.assertEqual(self.pg.get(identity)['state']['nodes']['a']['generation'],0)

    def test_local_mirror_cannot_be_scheduled_as_local_workflow(self):
        identity=self.submit_workflow(); self.engine.tick(identity)
        from ato.workflows.store import WorkflowStore
        for site in ('node-a','node-b'):
            mirror=WorkflowStore(self.nodes[site].local.db_file)
            self.assertTrue(mirror.get(identity)['state']['cluster_mirror'])
            rows = {row['id']: row for row in mirror.list_active()}
            self.assertNotIn(identity, rows)
            for child in mirror.get(identity)['state']['nodes'].values():
                self.assertEqual(mirror.member(child['task_id'])['id'], identity)
            with self.assertRaises(TaskError):
                with mirror.lease(identity): pass

    def test_resume_plan_cannot_overwrite_concurrent_stop(self):
        identity = self.submit_workflow()
        self.drain(identity)
        before = self.pg.get(identity)
        original = self.engine._plan_resume

        def stop_after_plan(*args, **kwargs):
            original(*args, **kwargs)
            self.pg.stop(identity)

        with patch.object(self.engine, '_plan_resume', side_effect=stop_after_plan):
            with self.assertRaises(TaskError) as caught:
                self.engine.resume(identity, node_id='a')
        self.assertEqual(caught.exception.code, 'BUSY')
        after = self.pg.get(identity)
        self.assertTrue(after['stop_requested'])
        self.assertEqual(after['control_epoch'], before['control_epoch'] + 1)
        self.assertEqual(after['state'], before['state'])

    def test_conflict_is_retained_and_resolve_checks_ancestry(self):
        identity=self.submit_workflow()
        self.engine.tick(identity)
        def change(value):
            def worker(req):
                (req.worktree/'app.py').write_text(value)
                return WorkerResult('completed','synthetic conflict')
            return worker
        self.finish(identity,'a',change('a\n')); self.finish(identity,'b',change('b\n'))
        state=self.engine.tick(identity)
        self.assertEqual(state['nodes']['join']['state'],'integration_conflict')
        manifest=self.pg.get(identity)['state']['nodes']['join']['manifest']
        wt=manifest['integration']['worktree_path']
        self.assertTrue(worktree.git_text(wt,'rev-parse','MERGE_HEAD'))
        (Path(wt)/'app.py').write_text('resolved\n')
        worktree.git_run(wt,'add','app.py')
        worktree.git_run(wt,'-c','commit.gpgsign=false','commit','-m','synthetic resolution',env={**worktree.GIT_ENV,**worktree.RETENTION_IDENTITY})
        commit=worktree.git_text(wt,'rev-parse','HEAD')
        result=self.call('resolve',dict(task_id=state['nodes']['join']['task_id'],commit=commit,request_id='resolved'))
        self.assertTrue(result['ok'],result)
        self.scheduler.workflows.tick()
        self.assertEqual(self.pg.commands(identity)[0]['state'],'acknowledged')
        self.assertEqual(self.drain(identity)['status'],'completed')

    def test_old_generation_bundle_is_not_an_authorized_dependency(self):
        identity=self.submit_workflow(self.workflow_spec(diamond=True))
        self.drain(identity)
        bundle=self.pg.get(identity)['state']['nodes']['a']['artifact']['bundle']
        self.engine.resume(identity,node_id='a')
        with self.assertRaises(TaskError):
            self.transport.call('node-a','workflow_bundle_read',{'workflow_id':identity,'name':'b',
                'payload':{'source':'a','bundle_id':bundle['bundle_id'],'offset':0}})

    def test_final_check_mutation_invalidates_parent_acceptance(self):
        raw=self.workflow_spec()
        import sys
        raw['worker_contract']['acceptance'][0]['checks']=[[sys.executable,'-c',"from pathlib import Path; Path('changed-by-check').write_text('bad')"]]
        identity=self.submit_workflow(raw)
        for _ in range(8):
            state=self.engine.tick(identity)
            for name,node in state['nodes'].items():
                if node['state']=='launching': self.finish(identity,name)
        state=self.pg.get(identity)['state']
        self.assertNotEqual(state['status'],'completed')
        self.assertNotEqual(state['nodes'][FINAL]['state'],'passed')
        self.assertIsNone(state.get('product'))

    def test_pending_acceptance_becomes_stale_after_stop(self):
        identity=self.submit_workflow(self.workflow_spec(manual=True))
        self.drain(identity)
        n=self.pg.get(identity)['state']['nodes'][FINAL]
        # Enqueue with internal store to exercise scheduler's separate actor and epoch checks.
        args=dict(task_id=identity,product_id=n['artifact']['product_id'],run_id=n['run_id'],
                  generation=n['generation'],input_sha256=digest(n['manifest']),evidence='old observation')
        self.pg.enqueue('human', 'accept', 'stale-accept', args, identity,
                        {**{k: v for k, v in args.items() if k != 'task_id'}, 'node_id': FINAL})
        self.pg.stop(identity)
        self.scheduler.workflows.tick()
        self.assertNotEqual(self.pg.commands(identity)[0]['state'],'acknowledged')
        self.assertIsNone(self.pg.get(identity)['state']['nodes'][FINAL].get('acceptance'))

    def test_child_material_reaches_only_its_pinned_node_and_receipt_survives_reconnect(self):
        identity = self.submit_workflow()
        b = self.pg.get(identity)["state"]["nodes"]["b"]["task_id"]
        addition = {"task_id": b, "request_id": "pinned-input", "text": "Synthetic material only for b"}
        self.assertTrue(self.call("input_add", addition)["ok"])
        self.engine.tick(identity)
        prompts = {}
        def worker(name):
            def complete(request):
                prompts[name] = request.prompt
                (request.worktree / (name + ".txt")).write_text(name)
                return WorkerResult("completed", "Synthetic result")
            return complete
        self.finish(identity, "a", worker("a"))
        self.finish(identity, "b", worker("b"))
        self.engine.tick(identity)
        self.assertIn("Synthetic material only for b", prompts["b"])
        self.assertNotIn("Synthetic material only for b", prompts["a"])
        params = {"task_id": identity, "consumer": "durable", "limit": 1}
        delivered = self.call("receipts", params)["data"]
        self.assertTrue(delivered["has_more"])
        event = delivered["receipts"][0]
        ack = {k: v for k, v in params.items() if k != "limit"}
        ack.update(request_id="receipt-batch", cursor=event["cursor"], receipt_id=event["receipt_id"])
        self.assertTrue(self.call("receipt_ack", ack)["ok"])
        reconnect = ClusterService(self.cfg, store=self.store, client=self.transport)
        next_page = self.call("receipts", params, service=reconnect)["data"]
        self.assertEqual(next_page["acknowledged_cursor"], event["cursor"])
        self.assertNotEqual(next_page["receipts"][0]["receipt_id"], event["receipt_id"])

    def test_explicit_migration_preserves_old_single_tasks(self):
        # Disposable fixture only: emulate an idle v1 database then explicitly migrate.
        with self.store.tx() as con:
            con.execute('DROP TABLE ato_cluster.workflow_tasks,ato_cluster.workflow_commands,ato_cluster.workflow_slots,ato_cluster.workflows')
            con.execute('UPDATE ato_cluster.meta SET version=1')
        with self.assertRaises(TaskError): self.store.ready()
        self.assertEqual(self.store.migrate()['schema_version'],SCHEMA_VERSION)
        self.assertTrue(self.store.ready())
        self.assertTrue(self.submit(key='after-migration'))

    def test_v2_migration_retains_retired_parent_history_without_scheduling(self):
        import json
        from ato.spec import new_id

        legacy_id = "workflow-" + "0" * 32
        legacy_child = new_id("task")
        state = {"status": "running", "nodes": {"old": {"task_id": legacy_child}}}
        with self.store.tx() as con:
            con.execute("DROP TABLE ato_cluster.workflow_tasks")
            con.execute("""INSERT INTO ato_cluster.workflows(id,owner,request_key,request_digest,spec,spec_digest,
                state,created_at,updated_at) VALUES(%s,%s,%s,%s,'{}',%s,%s::jsonb,0,0)""",
                (legacy_id, self.bot.name, "old", "old-digest", digest({}), json.dumps(state)))
            con.execute("UPDATE ato_cluster.meta SET version=2")
        with self.assertRaises(TaskError) as busy:
            self.store.migrate()
        self.assertEqual(busy.exception.code, "BUSY")
        with self.store.tx(check=False) as con:
            state["status"] = "stopped"
            con.execute("UPDATE ato_cluster.workflows SET state=%s::jsonb WHERE id=%s",
                        (json.dumps(state), legacy_id))
        self.assertEqual(self.store.migrate()["schema_version"], SCHEMA_VERSION)
        self.assertEqual(self.call("status", {"task_id": legacy_child})["error"]["code"], "LEGACY_TASK_STATE")
        self.assertFalse(self.scheduler.workflows.tick())
        with self.store.tx() as con:
            row = con.execute("SELECT id,state FROM ato_cluster.workflows WHERE id=%s", (legacy_id,)).fetchone()
        self.assertEqual(row, {"id": legacy_id, "state": state})
        self.assertEqual(self.launches, [])

    def test_final_review_sees_complete_product_without_deadline(self):
        from test_joint_review import panel, result
        raw=self.workflow_spec(); raw['reviewer']=panel()
        identity=self.submit_workflow(raw)
        seen=[]
        def review(req):
            seen.append(req)
            self.assertIn('a.txt',req.prompt)
            self.assertIn('b.txt',req.prompt)
            return result()
        for _ in range(12):
            state=self.engine.tick(identity)
            for name,node in state['nodes'].items():
                if node['state']=='launching': self.finish(identity,name,reviewer=review)
            if state['status']=='completed': break
        self.assertEqual(self.engine.status(identity)['status'],'completed')
        self.assertEqual(len(seen),2)
        self.assertEqual({r.timeout_seconds for r in seen}, {None})
        self.assertTrue(all(str(self.root/'node-b') in str(r.worktree) for r in seen))

    def test_final_reviewer_mutation_tripwire_rejects_approval(self):
        from test_joint_review import panel, result
        raw=self.workflow_spec(); raw['reviewer']=panel()
        identity=self.submit_workflow(raw)
        def review(req):
            (req.worktree/'reviewer-mutation').write_text('forbidden')
            return result()
        for _ in range(10):
            state=self.engine.tick(identity)
            for name,node in state['nodes'].items():
                if node['state']=='launching': self.finish(identity,name,reviewer=review)
        self.assertNotEqual(self.engine.status(identity)['status'],'completed')
        self.assertEqual(self.pg.get(identity)['state']['nodes'][FINAL]['error'],'MUTATION_VIOLATION')

    def test_public_human_acceptance_rejects_wrong_run_then_completes(self):
        import json
        from ato.cluster.config import ClusterConfig
        self.raw['principals']['human']['grants']['node-b']=['repo']
        self.config_path.write_text(json.dumps(self.raw))
        cfg=ClusterConfig.load(self.config_path)
        self.store.configure(cfg,self.cfg.policy_sha256)
        self.store.policy_sha256=cfg.policy_sha256
        self.cfg=cfg
        self.human=cfg.principals['human']
        self.service=ClusterService(cfg,store=self.store,client=self.transport)
        for node in self.nodes.values(): node.heartbeat()
        identity=self.submit_workflow(self.workflow_spec(manual=True))
        self.drain(identity)
        n=self.pg.get(identity)['state']['nodes'][FINAL]
        args=dict(task_id=identity,product_id=n['artifact']['product_id'],run_id='run-'+'0'*32,
                  generation=n['generation'],input_sha256=digest(n['manifest']),evidence='actual synthetic human observation',request_id='wrong-run')
        self.assertTrue(self.call('accept',args,principal=self.human)['ok'])
        self.scheduler.workflows.tick()
        self.assertEqual(self.pg.commands(identity)[0]['state'],'failed')
        self.assertNotEqual(self.pg.get(identity)['state']['status'],'completed')
        args.update(run_id=n['run_id'],request_id='right-run')
        self.assertTrue(self.call('accept',args,principal=self.human)['ok'])
        self.scheduler.workflows.cursor=""
        self.scheduler.workflows.tick()
        self.assertEqual(self.pg.get(identity)['state']['status'],'completed')
        self.assertEqual(self.pg.get(identity)['state']['nodes'][FINAL]['acceptance']['actor'],'human')

    def test_human_can_answer_stopped_workflow_without_implicit_resume(self):
        raw=self.workflow_spec()
        raw['final_node_id']='node-a'
        for child in raw['children']: child['execution_node_id']='node-a'
        identity=self.submit_workflow(raw)
        self.engine.tick(identity)
        self.finish(identity,'a',lambda req: WorkerResult('needs_input','Choose a fixture option','Need real human answer','Choose one'))
        self.engine.tick(identity)
        self.engine.stop(identity)
        n=self.pg.get(identity)['state']['nodes']['a']
        questions=self.nodes['node-a'].local.list_questions(n['task_id'],state='open')
        self.assertTrue(questions)
        a=dict(task_id=n['task_id'],question_id=questions[0]['id'],answer='User selected option one',request_id='human-answer')
        self.assertEqual(self.call('answer',a)['error']['code'],'FORBIDDEN')
        self.assertTrue(self.call('answer',a,principal=self.human)['ok'])
        self.scheduler.workflows.tick()
        self.assertEqual(self.nodes['node-a'].local.get_question(questions[0]['id'])['state'],'answered')
        self.assertTrue(self.pg.get(identity)['stop_requested'])
        self.assertEqual(self.pg.commands(identity)[0]['state'],'acknowledged')

    def test_distinct_workflows_compete_for_same_node_slots_transactionally(self):
        identities=[self.submit_workflow(key='parallel-'+str(i)) for i in range(3)]
        barrier=threading.Barrier(3)
        def reserve(identity):
            pg=PgWorkflowStore(self.store)
            with pg.lease(identity):
                wf=pg.get(identity)
                wf['state']['nodes']['a']['state']='reserved'
                barrier.wait(timeout=10)
                try:
                    pg.save(wf)
                    return True
                except TaskError as exc:
                    self.assertEqual(exc.code,'NODE_CAPACITY')
                    return False
        with ThreadPoolExecutor(max_workers=3) as pool:
            successes=list(pool.map(reserve,identities))
        self.assertEqual(sum(successes),2)
        self.assertEqual(next(n for n in self.store.nodes() if n['node_id']=='node-a')['reserved'],2)
        self.assertFalse(self.launches)

    def test_valid_chunk_hash_cannot_hide_full_bundle_corruption(self):
        identity=self.submit_workflow()
        self.engine.tick(identity); self.finish(identity,'a'); self.engine.tick(identity)
        bundle=self.pg.get(identity)['state']['nodes']['a']['artifact']['bundle']
        source=Bundles(self.nodes['node-a'].journal.directory/'workflow-bundles')
        data=bytearray(source.path(bundle['bundle_id'],'.bundle').read_bytes())
        self.assertTrue(data)
        data[-1]^=1
        target=Bundles(self.root/'full-hash-negative')
        for offset in range(0,len(data),CHUNK):
            part=bytes(data[offset:offset+CHUNK])
            target.receive(bundle['bundle_id'],bundle['manifest'],offset,base64.b64encode(part).decode(),sha256_bytes(part))
        with self.assertRaises(TaskError):
            target.publish(str(self.repo_b),bundle['bundle_id'],bundle['manifest'])
