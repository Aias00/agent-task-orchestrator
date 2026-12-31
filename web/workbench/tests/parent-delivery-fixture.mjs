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
