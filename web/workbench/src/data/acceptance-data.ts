import type { Card } from '../model/board-model.ts';
import { positiveInt } from '../model/worker-evidence.ts';
import type { ReviewSelection, ReviewSummary } from './review-data.ts';

interface Source {
   kind: string;
   state: string;
   task_id?: string;
   input_id?: string;
   revision?: number;
   covered_by_check?: boolean;
   run_id?: string;
   event_id?: number;
   spec_sha256?: string;
}

export interface CriterionRow {
   criterion_id: string;
   kind: string;
   description?: string;
   state: string;
   reason?: string;
   eligibility?: string;
   provenance?: Source[];
   evidence?: { source: string; receipt_id?: string; product_id?: string; run_id?: string; base_commit?: string; attempt?: number; event_id?: number };
}

export interface AcceptanceEvidence {
   criteria?: CriterionRow[];
   review: ReviewSelection;
   earlierReviews: ReviewSummary[];
   reviewerConfigured?: boolean;
   released: boolean;
   worktree?: string;
}

export interface ProcessEvidence {
   declared?: { agent?: string };
   version: number;
   run_id: string;
   cleanup: string;
   process_groups?: { source: string; disposition: string; process_identity_ref: number; evidence_event_id: number }[];
}

export function witnessedRelease(environment: ProcessEvidence | undefined, run: string) {
   const groups = environment?.process_groups;
   return environment?.version === 1 && environment.run_id === run && environment.cleanup === 'released' &&
      Array.isArray(groups) && groups.length > 0 && groups.every(g => g && positiveInt(g.process_identity_ref) &&
         positiveInt(g.evidence_event_id) && g.evidence_event_id > g.process_identity_ref &&
         ['executor_cleanup', 'stop_cleanup'].includes(g.source) && ['exited', 'absent'].includes(g.disposition));
}

export function criterionResult(row: CriterionRow | undefined, card: Card, verifyAttempt?: number | null, base?: string) {
   const proof = row?.evidence;
   if (!row || !proof) return 'unverified';
   if ((proof.product_id && proof.product_id !== card.product_id) || (proof.run_id && proof.run_id !== card.run_id) ||
       (base && proof.base_commit && proof.base_commit !== base)) return 'historical';
   if (row.eligibility === 'not_applicable') return 'inapplicable';
   const member = card.kind === 'child' || card.kind === 'final';
   if (row.kind === 'manual' && row.reason === 'human_decision' && row.state === 'passed' &&
       (!row.eligibility || row.eligibility === 'reference_only') && proof.source === 'human_acceptance' &&
       proof.product_id && proof.run_id && proof.base_commit &&
       (member ? card.generation != null : !!proof.receipt_id)) return 'accepted';
   if (row.reason || row.eligibility || !proof.receipt_id || !proof.product_id || !proof.run_id || !proof.base_commit ||
       ((card.kind === 'final' || card.kind === 'child') && card.generation == null) ||
       !(row.kind === 'manual' && proof.source === 'human_acceptance' || row.kind === 'command' && proof.source === 'host_check') ||
       (row.kind === 'command' && verifyAttempt !== undefined && (verifyAttempt === null || proof.attempt !== verifyAttempt))) return 'unverified';
   return row.state === 'passed' || row.state === 'failed' ? row.state : 'unverified';
}
