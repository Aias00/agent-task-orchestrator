import type { CheckpointMember } from './task-data.ts';
import type { ParentEvidence } from '../model/parent-delivery.ts';
import { WorkbenchError } from '../i18n/locale.ts';

export interface RepairLink {
   issue_id: string; revision: number; pending: boolean; owner?: boolean; can_cancel?: boolean;
}
interface RepairTarget { task_id: string; child_task_id: string }
export interface RepairFacts {
   target: RepairTarget; state: string; child_key: string; generation: number; run_id: string; product_id: string;
   graph_revision: number; epoch: number; stopped: boolean;
}
export interface Failure {
   final_run_id: string; final_generation: number; parent_criterion?: string; receipt_id?: string;
   review_id?: string; group_id?: string; finding_id?: string;
}
export interface RepairRequest {
   target: RepairTarget; expected_graph_revision: number; expected_epoch: number; generation: number;
   run_id: string; product_id: string; final: Failure; reason?: string; impact_sha256?: string;
   repair_child?: string; review?: unknown; criterion?: string;
}
interface Member {
   child: string; task_id: string; generation: number; run_id?: string; input_sha256?: string;
}
interface Product extends Member { product_id: string; commit: string; approved?: boolean }
interface Preview {
   graph_revision: number; child: string; impact_sha256: string; invalidated: string[];
   affected: (Member & { state: string; stored_input_revision: number; covered_input_revision?: number })[];
   withdrawn: Product[]; retained: Product[]; blocked?: unknown[]; repair_task_id?: string;
   input_id?: string; input_revision?: number;
}
export interface Repair {
   request_id: string; actor: string; request: RepairRequest; preview: Preview;
   apply_key?: string; cancelled?: boolean; receipt?: Preview;
}
export interface RepairWrite {
   action: 'propose_repair' | 'apply_repair' | 'cancel_repair'; reason: string; expected_revision: number;
   repair?: RepairRequest; impact_sha256?: string;
}
export interface RepairContext {
   overview: { task_id: string; control_epoch?: number; stop_requested?: boolean; status?: string };
   final?: CheckpointMember | null; members: Map<string, CheckpointMember>; repair?: ParentEvidence['final_repair'];
}
const index = (n: number | undefined) => Number.isSafeInteger(n) && n! >= 0;
export function repairSources({ repair, final, overview }: RepairContext): Failure[] {
   if (!repair?.run_id || !index(repair.generation) || overview.status !== 'blocked' || overview.stop_requested ||
       !final?.task_id || final.status !== 'blocked' || final.task_id !== repair.final?.task_id ||
       final.run_id !== repair.run_id || final.generation !== repair.generation) return [];
   const base = { final_run_id: repair.run_id, final_generation: repair.generation };
   if (repair.kind === 'checks_failed') return (repair.failures ?? []).flatMap(f => f.receipt_id && f.criterion_id
      ? [{ ...base, parent_criterion: f.criterion_id, receipt_id: f.receipt_id }] : []);
   if (repair.kind !== 'review_changes_requested' || repair.review_evidence_state !== 'current') return [];
   const { review_id, group_id } = repair;
   if (review_id && index(review_id) && !group_id) return [{ ...base, review_id: String(review_id) }];
   if (group_id && index(group_id) && !review_id) return [{ ...base, group_id: String(group_id) }];
   return [];
}

export function makeRepairRequest(ctx: RepairContext, child: string, failure: Failure, facts: RepairFacts): RepairRequest {
   const member = ctx.members.get(child);
   if (!member?.child_key || !index(member.generation) || member.status !== 'passed' || !member.product_id ||
       !member.run_id || member.task_id !== child ||
       facts.target?.task_id !== ctx.overview.task_id || facts.target?.child_task_id !== child ||
       facts.child_key !== member.child_key || facts.state !== 'passed' || facts.stopped !== false ||
       !index(facts.graph_revision) || !index(facts.epoch) || facts.epoch !== ctx.overview.control_epoch ||
       facts.generation !== member.generation || facts.run_id !== member.run_id || facts.product_id !== member.product_id ||
       !currentFailure(ctx, failure)) throw new WorkbenchError('repairOutdated');
   return { target: facts.target, generation: facts.generation, run_id: facts.run_id, product_id: facts.product_id,
      expected_graph_revision: facts.graph_revision, expected_epoch: facts.epoch, final: failure };
}

function currentFailure(ctx: RepairContext, failure?: Failure) {
   return !!failure && (!failure.finding_id || !failure.receipt_id && /^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$/.test(failure.finding_id)) &&
      repairSources(ctx).some(source =>
      source.final_run_id === failure.final_run_id && source.final_generation === failure.final_generation &&
      source.parent_criterion === failure.parent_criterion && source.receipt_id === failure.receipt_id &&
      source.review_id === failure.review_id && source.group_id === failure.group_id);
}

// An approval is possible only for the full visible graph, including the
// rejected final run, which usually has no registered product yet.
export function matchesRepair(ctx: RepairContext, proposal?: Repair): proposal is Repair {
   const req = proposal?.request, p = proposal?.preview;
   if (!proposal || !req || !p || proposal.cancelled || proposal.receipt || !proposal.request_id || !proposal.actor ||
       req.repair_child || req.review || p.repair_task_id || typeof req.reason !== 'string' || !req.reason.trim() || req.target?.task_id !== ctx.overview.task_id ||
       !currentFailure(ctx, req.final) || req.expected_epoch !== ctx.overview.control_epoch || !index(req.expected_epoch) ||
       !index(req.expected_graph_revision) || p.graph_revision !== req.expected_graph_revision + 1 ||
       !/^[a-f0-9]{64}$/.test(p.impact_sha256) || req.impact_sha256 !== p.impact_sha256 ||
       !Array.isArray(p.invalidated) || !Array.isArray(p.affected) || !Array.isArray(p.retained) || !Array.isArray(p.withdrawn) ||
       p.blocked !== undefined && (!Array.isArray(p.blocked) || p.blocked.length > 0) ||
       p.invalidated.length !== p.affected.length || !ctx.final?.task_id) return false;
   const selected = ctx.members.get(req.target.child_task_id);
   if (!selected || selected.child_key !== p.child || !selected.run_id || selected.status !== 'passed' ||
       selected.generation !== req.generation || selected.run_id !== req.run_id || !selected.product_id ||
       selected.product_id !== req.product_id) return false;
   if (p.affected.some(m => !m?.task_id)) return false;
   const affected = new Set(p.affected.map(m => m.task_id));
   if (affected.size !== p.affected.length || !affected.has(ctx.final.task_id) || !affected.has(req.target.child_task_id)) return false;
   const members = new Map(ctx.members).set(ctx.final.task_id, ctx.final);
   function same(m: Member) {
      const live = members.get(m.task_id);
      return live && live.task_id === m.task_id && m.child && live.child_key === m.child && index(m.generation) &&
         live.generation === m.generation && m.run_id && live.run_id === m.run_id &&
         !!live.handoff?.manifest_sha256 && live.handoff.manifest_sha256 === m.input_sha256;
   }
   if (!p.affected.every((m, i) => {
      const live = members.get(m.task_id), inputs = live?.handoff?.inputs;
      return same(m) && m.state === live?.status && m.child === p.invalidated[i] && index(m.stored_input_revision) &&
         (!inputs || inputs.stored_revision === m.stored_input_revision &&
            (inputs.covered_revision ?? undefined) === m.covered_input_revision);
   })) return false;
   const products = new Set<string>();
   for (const product of [...p.withdrawn, ...p.retained]) {
      const m = members.get(product?.task_id);
      if (!m || !same(product) || !m.product_id || m.product_id !== product.product_id || !m.commit ||
          m.commit !== product.commit || products.has(product.task_id)) return false;
      products.add(product.task_id);
   }
   return p.withdrawn.every(m => affected.has(m.task_id)) && p.retained.every(m => !affected.has(m.task_id) &&
      !members.get(m.task_id)?.handoff?.pins?.some(pin => affected.has(pin.task_id))) &&
      [...ctx.members.keys()].every(id => products.has(id));
}
