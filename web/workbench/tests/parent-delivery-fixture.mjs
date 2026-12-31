// Both endpoints describe the same checkpoint. Keep their objects independent
// so tests can simulate a replacement between reads.
export function completedParent(overview, criteria = [['page-budget', 'command']]) {
   Object.assign(overview, { status: 'completed', control_epoch: 3, graph_capacity: { occupied: 0, max_parallel: 2 } });
   function handoff(key) {
      return {
         pin_state: 'matched', tree: 'tree-' + key, manifest_sha256: 'manifest-' + key,
         inputs: { stored_revision: 0, covered_revision: 0, pending: false },
         registration: { receipt_id: 'registered-' + key, manifest_state: 'matched', input_sha256: 'manifest-' + key,
            input_revision: 0, input_material_sha256: 'empty-input' },
      };
   }
   const children = overview.children.map(m => Object.assign(m, {
      status: 'passed', run_id: 'run-' + m.child_key, product_id: 'product-' + m.child_key, commit: 'git-' + m.child_key,
      handoff: handoff(m.child_key),
   }));
   const version = { generation: 2, state: 'passed', run_id: 'run-final', product_id: 'product-final',
      commit: 'integrated-git', base_commit: 'integrated-git', tree: 'integrated-tree', input_tree: 'integrated-tree' };
   const final = { task_id: 'member-final', child_key: '__final__', status: 'passed' };
   const checks = [], requirements = [];
   overview.requirement_coverage = criteria.map(([id, kind]) => {
      const command = kind === 'command', source = command ? 'host_check' : 'human_acceptance';
      const receipt_id = command ? 'proof-' + id : 'decision-final';
      if (command) checks.push({ criterion_id: id, status: 'passed', receipt_id, event_id: 42, attempt: 1,
         input_revision: 0, input_sha256: 'empty-input', product_input_sha256: 'empty-input',
         base_commit: 'initial-base', product_id: version.product_id, material_state: 'matched' });
      requirements.push({ id, description: id, kind, state: 'passed', final: {
         task_id: final.task_id, criterion: id, state: 'passed', source, version: { ...version }, event_id: command ? 42 : undefined,
      } });
      return { id, description: id, kind, status: 'passed', contributions: [],
         final_evidence: { task_id: final.task_id, run_id: version.run_id, generation: version.generation,
            criterion_id: id, source, status: 'passed', receipt_id } };
   });
   overview.final_acceptance = { ...final, ...version, handoff: { ...handoff('final'), base_commit: version.base_commit,
      tree: version.tree, input_tree: version.tree, checks,
      pins: children.map(({ task_id, child_key, run_id, generation, product_id, commit, handoff }) =>
         ({ task_id, child_key, run_id, generation, product_id, commit, state: 'matched', tree: handoff.tree })) } };
   return { task_id: overview.task_id, role: 'parent', status: 'completed', control_epoch: 3,
      acceptance_detail: { final, version, requirements } };
}

export function rejectedParent(overview) {
   const status = completedParent(overview);
   const [member] = overview.children;
   const final = overview.final_acceptance;
   overview.status = status.status = final.status = 'blocked';
   delete final.product_id;
   delete status.acceptance_detail;
   const [criterion] = overview.requirement_coverage;
   final.handoff.checks[0].status = criterion.status = criterion.final_evidence.status = 'failed';
   const failure = { criterion_id: criterion.id, receipt_id: criterion.final_evidence.receipt_id,
      mapping: 'child_mapped', candidates: [{ member }] };
   overview.final_repair = { kind: 'checks_failed', final, generation: final.generation, run_id: final.run_id, failures: [failure] };
   const target = { task_id: overview.task_id, child_task_id: member.task_id };
   const facts = { target, child_key: member.child_key, state: member.status, generation: member.generation,
      product_id: member.product_id, run_id: member.run_id, graph_revision: 2, epoch: overview.control_epoch, stopped: false };
   function row(m) {
      return { task_id: m.task_id, child: m.child_key, state: m.status, generation: m.generation, run_id: m.run_id,
         input_sha256: m.handoff.manifest_sha256, stored_input_revision: 0, covered_input_revision: 0 };
   }
   function product(m) {
      return { ...row(m), product_id: m.product_id, commit: m.commit, approved: m === member };
   }
   const withdrawn = [member], retained = [];
   for (const other of overview.children.slice(1)) {
      const deps = overview.dependency_index?.[other.task_id]?.depends_on ?? [];
      if (deps.some(d => d.task_id === member.task_id)) {
         other.handoff.pins = final.handoff.pins.filter(pin => pin.task_id === member.task_id);
         withdrawn.push(other);
      } else retained.push(other);
   }
   const affected = [...withdrawn, final];
   const preview = { child: member.child_key, graph_revision: 3, impact_sha256: 'a'.repeat(64),
      invalidated: affected.map(m => m.child_key), affected: affected.map(row),
      withdrawn: withdrawn.map(product), retained: retained.map(product) };
   const link = { issue_id: 'issue-' + '4'.repeat(32), revision: 3, pending: false, owner: true };
   return { status, facts, preview, link };
}
