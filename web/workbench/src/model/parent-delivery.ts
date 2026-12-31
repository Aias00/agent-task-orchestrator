import type { WorkbenchData } from '../data/board-data.ts';
import type { CheckpointMember, ParentOverview } from '../data/task-data.ts';
import type { Card, Target } from './board-model.ts';
import { buildTopology } from './execution-topology.ts';
import { readDeliveryFacts } from './standalone-delivery.ts';

type Match = 'matched' | 'changed' | 'unknown';
type Identity = { task_id: string; child_key?: string; status: string };
interface HandoffPin {
   task_id: string; child_key: string; state: Match; generation?: number; run_id?: string;
   product_id?: string; commit?: string; tree?: string;
}
export interface MemberHandoff {
   wait?: string; stage?: string; child_process?: string; observed_at?: string;
   base_commit?: string; input_tree?: string; tree?: string; manifest_sha256?: string;
   pin_state?: Match; pins?: HandoffPin[];
   inputs?: {
      stored_revision: number; selected_revision: number | null; prepared_revision: number | null;
      covered_revision: number | null; pending: boolean;
   };
   registration?: {
      receipt_id: string; at?: number; input_sha256?: string; manifest_state: Match;
      input_revision?: number; input_material_sha256?: string;
   };
   checks?: {
      criterion_id: string; status: string; receipt_id: string; event_id: number; attempt: number;
      product_id: string; base_commit: string; input_revision?: number; input_sha256?: string;
      product_input_sha256?: string; material_state?: Match;
   }[];
}

interface RequirementEvidence {
   task_id: string; child_key?: string; criterion_id: string; status: string; source?: string;
   receipt_id?: string; generation?: number; run_id?: string;
}
export interface ParentEvidence {
   graph_capacity?: { occupied: number; max_parallel: number };
   stop_requested?: boolean;
   requirement_coverage?: {
      id: string; kind: string; description: string; status: string;
      contributions: RequirementEvidence[]; final_evidence?: RequirementEvidence;
   }[];
   final_repair?: {
      kind: string; final: Identity; generation: number; run_id?: string; truncated?: boolean;
      reverify_final_after_rebuild?: boolean; review_evidence_state?: string; review_id?: number; group_id?: number;
      failures?: { criterion_id: string; receipt_id: string; mapping: string;
         candidates?: { member: Identity; downstream?: Identity[]; retained?: Identity[] }[];
      }[];
   };
}

interface AcceptanceVersion {
   run_id?: string; generation: number; state: string; product_id?: string;
   commit?: string; tree?: string; base_commit?: string; input_tree?: string;
}
interface AcceptanceRequirement {
   id: string; kind: string; description: string; state: string;
   final?: { task_id: string; criterion: string; state: string; version?: AcceptanceVersion; source?: string; event_id?: number };
}
interface ParentStatus {
   task_id: string; task_source?: string; control_epoch?: number; status: string; role: string; stop_requested?: boolean;
   acceptance_detail?: {
      final: Identity;
      version: AcceptanceVersion;
      requirements?: AcceptanceRequirement[];
      review_configured?: boolean; review?: { state: string; at?: string };
   };
   parent_exception_delivery?: {
      kind: string; state: string; id: string; control_epoch: number; child_task_id?: string; updated_at?: number;
   }[];
}

function matchesPin(pin: HandoffPin, member?: CheckpointMember) {
   return !!member && pin.state === 'matched' && member.status === 'passed' && member.child_key === pin.child_key &&
      !!pin.product_id && !!pin.run_id && !!pin.commit && !!pin.tree && Number.isSafeInteger(pin.generation) &&
      pin.run_id === member.run_id && pin.generation === member.generation && pin.product_id === member.product_id &&
      pin.commit === member.commit && pin.tree === member.handoff?.tree;
}

function currentPins(member: CheckpointMember, members: Map<string, CheckpointMember>) {
   const pins = member.handoff?.pins ?? [];
   return member.handoff?.pin_state === 'matched' && new Set(pins.map(pin => pin.task_id)).size === pins.length &&
      pins.every(pin => pin.task_id !== member.task_id && matchesPin(pin, members.get(pin.task_id)));
}

function matchesMaterial(check: NonNullable<MemberHandoff['checks']>[number], h?: MemberHandoff) {
   const r = h?.registration;
   return !!r && check.material_state === 'matched' && check.input_revision === r.input_revision &&
      !!check.input_sha256 && check.input_sha256 === check.product_input_sha256 && check.input_sha256 === r.input_material_sha256;
}

function registered(member: CheckpointMember) {
   const h = member.handoff, r = h?.registration, input = h?.inputs;
   // An unmapped member may have no checks here. A visible conflicting
   // check still invalidates the cross-check, even if the final checks pass.
   const checks = h?.checks ?? [];
   return h?.pin_state === 'matched' && r?.manifest_state === 'matched' && !!r.receipt_id &&
      !!h.manifest_sha256 && r.input_sha256 === h.manifest_sha256 && !!r.input_material_sha256 &&
      input?.pending === false && Number.isSafeInteger(input.stored_revision) && input.stored_revision >= 0 &&
      input.stored_revision === input.covered_revision && input.stored_revision === r.input_revision &&
      new Set(checks.map(c => c.criterion_id)).size === checks.length &&
      new Set(checks.map(c => c.receipt_id)).size === checks.length &&
      checks.every(c => !!c.receipt_id && c.status === 'passed' && c.product_id === member.product_id && matchesMaterial(c, h));
}

function matchesVersion(a: AcceptanceVersion | undefined, b: AcceptanceVersion) {
   return !!a && a.run_id === b.run_id && a.generation === b.generation && a.state === b.state &&
      a.product_id === b.product_id && a.commit === b.commit && a.tree === b.tree &&
      a.input_tree === b.input_tree && a.base_commit === b.base_commit;
}

function currentContributions(items: RequirementEvidence[], members: Map<string, CheckpointMember>) {
   return items.flatMap(item => {
      const member = members.get(item.task_id);
      if (!member || !member.child_key || member.child_key !== item.child_key) return [];
      if (item.run_id && item.run_id === member.run_id && item.generation === member.generation && item.receipt_id) return [item];
      return [{ task_id: item.task_id, child_key: item.child_key, criterion_id: item.criterion_id, status: 'pending' }];
   });
}

export function parentEvidence(overview: ParentOverview, status: ParentStatus, root: Target) {
   const graph = buildTopology(overview, root, []);
   if (status.task_id !== root.task_id || status.task_source !== root.task_source || status.role !== 'parent' ||
      overview.source !== 'parent_checkpoint' || overview.status !== status.status ||
      overview.control_epoch !== status.control_epoch || Boolean(overview.stop_requested) !== Boolean(status.stop_requested)) {
      throw Error('Parent checkpoint changed');
   }
   const members = new Map(graph.children.map(n => [n.id, n.member!]));
   const final = overview.final_acceptance;
   const handoff = final?.handoff;
   const acceptance = status.acceptance_detail;
   const version = acceptance?.version;
   const bound = Number.isSafeInteger(overview.control_epoch) && !!final?.task_id && final.child_key === '__final__' &&
      final.task_id === acceptance?.final?.task_id && acceptance.final.child_key === final.child_key &&
      final.status === acceptance.final.status && final.status === version?.state &&
      !!final.run_id && final.run_id === version?.run_id && Number.isSafeInteger(final.generation) &&
      final.generation === version.generation && !!final.product_id && final.product_id === version.product_id;
   const children = [...members.values()];
   const aligned = bound && !!handoff?.base_commit &&
      version.commit === handoff.base_commit && final.commit === version.commit && version.base_commit === handoff.base_commit &&
      !!handoff.input_tree && handoff.input_tree === version.input_tree && handoff.input_tree === handoff.tree && handoff.tree === version.tree &&
      members.size > 0 && overview.children?.length === members.size && handoff.pins?.length === members.size &&
      new Set(children.map(member => member.child_key)).size === members.size && currentPins(final, members) &&
      children.every(member => !!member.child_key && currentPins(member, members));
   // Each frozen criterion must have its own current proof. One host event
   // can cover several commands, and one human decision several manual items.
   const frozen = acceptance?.requirements ?? [];
   const coverage = overview.requirement_coverage ?? [];
   const byID = new Map(coverage.map(row => [row.id, row]));
   const expected = new Map(frozen.map(row => [row.id, row]));
   const checks = handoff?.checks ?? [];
   const completeSet = frozen.length > 0 && expected.size === frozen.length && byID.size === coverage.length &&
      expected.size === byID.size && checks.length === frozen.filter(r => r.kind === 'command').length;
   const requirements = [...new Set([...expected.keys(), ...byID.keys()])].map(id => {
      const row = byID.get(id), item = expected.get(id);
      const proof = row?.final_evidence, detail = item?.final;
      const check = checks.find(c => c.criterion_id === id && c.receipt_id === proof?.receipt_id &&
         c.status === proof.status && !!c.product_id && (!final?.product_id || c.product_id === final.product_id) &&
         Number.isSafeInteger(c.event_id) && c.event_id > 0 && Number.isSafeInteger(c.attempt) && c.attempt > 0 && !!c.base_commit);
      const current = !!id && !!proof?.receipt_id && !!final?.run_id && proof.task_id === final.task_id && proof.criterion_id === id &&
         proof.run_id === final.run_id && proof.generation === final.generation && proof.status === row?.status &&
         (row.kind === 'command' ? proof.source === 'host_check' && !!check : row.kind === 'manual' && proof.source === 'human_acceptance');
      const verified = current && bound && !!detail && item.kind === row.kind && item.state === proof.status &&
         detail.task_id === final.task_id && detail.criterion === id && detail.state === proof.status &&
         detail.source === proof.source && matchesVersion(detail.version, version) &&
         (item.kind === 'manual' || !!check && detail.event_id === check.event_id && matchesMaterial(check, handoff));
      return { id, kind: item?.kind ?? row?.kind, description: item?.description ?? row?.description,
         final_evidence: current ? proof : undefined, verified, contributions: currentContributions(row?.contributions ?? [], members) };
   });
   const evidenceComplete = aligned && !overview.stop_requested && overview.status === 'completed' && final.status === 'passed' &&
      registered(final) && children.every(registered) &&
      new Set([...children, final].map(m => m.handoff?.registration?.receipt_id)).size === members.size + 1 &&
      (!acceptance.review_configured || acceptance.review?.state === 'approve') &&
      completeSet && requirements.every(row => row.verified && row.final_evidence?.status === 'passed');
   const suggestion = overview.final_repair;
   const currentRepair = suggestion && !overview.stop_requested && overview.status === 'blocked' && final?.task_id &&
      suggestion.final.task_id === final.task_id && suggestion.final.status === final.status && suggestion.run_id === final.run_id &&
      suggestion.generation === final.generation ? { ...suggestion, failures: suggestion.failures?.filter(failure =>
         requirements.some(row => row.id === failure.criterion_id && row.kind === 'command' &&
            row.final_evidence?.status === 'failed' && row.final_evidence.receipt_id === failure.receipt_id)) } : undefined;
   const repair = currentRepair?.kind === 'checks_failed' && !currentRepair.failures?.length ? undefined : currentRepair;
   const notices = status.parent_exception_delivery?.filter(n => n.kind === 'parent_task_completion' && !n.child_task_id &&
      typeof n.id === 'string' && Number.isSafeInteger(n.control_epoch) && n.control_epoch === overview.control_epoch);
   return { overview, final, members, acceptance: bound ? acceptance : undefined, aligned, evidenceComplete, requirements, repair, notices };
}

// Read the project reports separately. They have no authority to confirm the
// current remote head or the state of an external webhook.
export async function readParentDelivery(data: WorkbenchData, root: Target, card: Card, signal: AbortSignal) {
   if (root.run_id || root.task_id !== root.root_task_id || root.task_id !== card.task_id ||
      root.task_source !== card.task_source || card.kind !== 'parent') throw Error('Invalid parent target');
   const [overview, status, facts] = await Promise.all([
      data.readTaskData<ParentOverview>(root, '', { overview: 'true' }, signal),
      data.readTaskData<ParentStatus>(root, '', {}, signal),
      readDeliveryFacts(data, root, signal),
   ]);
   signal.throwIfAborted();
   if (card.raw_status && card.raw_status !== overview.status ||
      card.control_epoch != null && overview.control_epoch !== card.control_epoch) throw Error('Stale board');
   return { ...parentEvidence(overview, status, root), reports: facts?.reports, link: facts?.repair_link };
}
