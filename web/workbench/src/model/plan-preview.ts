import type { ValidationPreview } from '../data/insights-data.ts';

function compareRows(before: Map<string, string>, after: Map<string, string>) {
   return {
      added: [...after.keys()].filter(key => !before.has(key)),
      removed: [...before.keys()].filter(key => !after.has(key)),
      changed: [...after.keys()].filter(key => before.has(key) && before.get(key) !== after.get(key)),
   };
}

function members(preview: ValidationPreview) {
   const inputs = new Map<string, string[]>();
   for (const row of preview.dependency_graph!.handoffs) {
      const rows = inputs.get(row.consumer_child_key) ?? [];
      rows.push(JSON.stringify([row.provider_child_key, row.deliverable, row.status, row.relation, row.available_when]));
      inputs.set(row.consumer_child_key, rows);
   }
   return new Map(preview.dependency_graph!.nodes.map(row => [row.child_key, JSON.stringify([
      row.spec_sha256, row.execution_node_id, [...row.depends_on].sort(), [...row.deliverables].sort(),
      inputs.get(row.child_key)?.sort(),
   ])]));
}

function criteria(preview: ValidationPreview, compareChecks: boolean) {
   const commands = new Map(compareChecks ? preview.acceptance?.map(c => [c.id, [c.checks, c.requires_loopback, c.precheck]]) : []);
   return new Map(preview.evidence_plan?.map(row => [row.criterion_id, JSON.stringify([
      row.kind, row.description, row.status, commands.get(row.criterion_id),
      row.contributions.map(item => JSON.stringify([item.child_key, item.criterion_id, item.kind])).sort(),
   ])]));
}

// Only compare normalized planning data. Diagnostics, intervention destinations
// and their observation times can change even when the plan is identical.
export function comparePlans(previous: ValidationPreview | undefined, next: ValidationPreview) {
   if (!previous?.valid || !next.valid || !previous.dependency_graph || !next.dependency_graph ||
      previous.backend !== next.backend || previous.repo !== next.repo ||
      previous.preflight?.target?.repository !== next.preflight?.target?.repository ||
      previous.preflight?.target?.node_id !== next.preflight?.target?.node_id ||
      previous.preflight?.target?.service_identity !== next.preflight?.target?.service_identity) return;
   const compareChecks = !!previous.acceptance && !!next.acceptance;
   return {
      members: compareRows(members(previous), members(next)),
      criteria: previous.evidence_plan && next.evidence_plan ?
         compareRows(criteria(previous, compareChecks), criteria(next, compareChecks)) : undefined,
      baseline: previous.base_commit !== next.base_commit,
      parallel: previous.max_parallel !== next.max_parallel,
      spec: previous.spec_sha256 !== next.spec_sha256,
   };
}
