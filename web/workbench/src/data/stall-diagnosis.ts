import type { WorkbenchData } from './board-data.ts';
import type { TaskDetail } from './task-data.ts';
import { WorkbenchError } from '../i18n/locale.ts';

interface Binding {
   task_id: string; child_task_id?: string; generation?: number; run_id?: string;
   revision?: number; graph_revision?: string; parent_graph?: boolean;
   attempt?: number; dispatch_id?: number; product_id?: string; product_status?: string;
   input_revision?: number; base?: string; input_sha256?: string;
}

export interface EvidenceRef extends Binding {
   source: string; event_id?: number; round?: number; group_id?: number; source_instance?: string;
}

interface Participant { id?: string; ref: EvidenceRef }
export interface Blocker { file: string; category: string; title: string }
interface Gap { scope: string; reason: string; critical?: boolean; criterion_id?: string; ref?: EvidenceRef }
interface Revalidation {
   first_error: string; last_error: string; failures: number; next?: string; max_attempts?: number;
   first_step?: string; last_step?: string;
}
export interface GraphState {
   binding: Binding; state: string; reason?: string; retained_product_id?: string;
   revalidation_state?: Revalidation; last_revalidation?: Revalidation;
   affected_dependents?: string[]; waiting_for?: { TaskID: string; State: string; Reason: string }[];
   missing_evidence?: Gap[];
}
interface Budget {
   review_applicable?: boolean; review_rework_rounds?: number; max_review_rounds?: number; review_rounds_left?: number;
   verification_failures?: number; max_attempts?: number; verification_failures_left?: number;
   execution_failures?: number; max_execution_failures?: number; execution_failures_left?: number;
}
export interface Diagnosis extends GraphState {
   missing_evidence: Gap[];
   goal: string; category: string; historical: boolean; event_watermark: number; stage_id?: string;
   summary_reasons: string[]; uncertainty?: string; attribution: string; constraints: string[];
   recommended_action: string; alternative_actions: string[]; pending_decision?: string;
   pending_question?: { request_id: string; kind: string; ref: EvidenceRef };
   repeated_kind?: string; no_progress_streak?: number; retry: { max_no_progress?: number };
   remaining_budget: Budget;
   fingerprint_budget?: { criterion_id: string; normalized_fingerprint: string; auto_reworks_left: number | null;
      auto_reworks: number; environment_rechecks: number }[];
   verification_only?: boolean; policy?: string; failure_event_id?: number;
   diagnostic?: { code: string; returncode: number };
   verification?: { action: string; reason: string; repair_authorized: boolean; guardrail_event_id?: number;
      run_id: string; event_id: number; issues?: { criterion_id: string; normalized_fingerprint: string; code: string }[] };
   failed_checks?: { criterion_id: string; command: string; command_index: number; returncode: number | null; ref: EvidenceRef }[];
   attempt_deltas: { ref: EvidenceRef; review_ref?: EvidenceRef; diff_complete: boolean; changed_files: string[] | null;
      same_tree: boolean | null; review_complete: boolean; open?: Blocker[]; added?: Blocker[]; resolved?: Blocker[];
      touched_blockers?: Blocker[]; before_tree?: string; after_tree?: string }[];
   review_history?: { ref: EvidenceRef; producer: EvidenceRef; complete: boolean; blockers?: Blocker[] }[];
   open_blockers?: Blocker[]; author_worker?: Participant; review_participants?: Participant[];
   evidence_refs?: EvidenceRef[]; members?: GraphState[];
}

interface StallResponse {
   task_id: string; parent_task_id?: string; stall_diagnosis: Diagnosis;
   exportable: boolean; takeover_brief?: Diagnosis; takeover_text?: string;
}

// The authority supplies both exports. Object order may change in the HTTP envelope.
function ordered(value: unknown): unknown {
   if (Array.isArray(value)) return value.map(ordered);
   if (!value || typeof value !== 'object') return value;
   return Object.fromEntries(Object.entries(value).sort(([a], [b]) => a.localeCompare(b)).map(([key, v]) => [key, ordered(v)]));
}

function authorizedText(result: StallResponse) {
   const d = result.stall_diagnosis;
   if (result.exportable !== true || !result.takeover_brief || typeof result.takeover_text !== 'string' ||
       !Number.isSafeInteger(d.binding.revision) ||
       d.missing_evidence.some(g => g.critical || g.scope === 'binding' || g.scope === 'snapshot')) return;
   try {
      const shown = JSON.stringify(ordered(d));
      if (JSON.stringify(ordered(result.takeover_brief)) === shown &&
          JSON.stringify(ordered(JSON.parse(result.takeover_text))) === shown) return result.takeover_text;
   } catch {
      // A malformed brief cannot authorize a clipboard write.
   }
}

export async function readStallDiagnosis(data: WorkbenchData, detail: TaskDetail, signal: AbortSignal) {
   const { card, selectedRun } = detail;
   const child = card.task_id === card.root_task_id ? undefined : card.task_id;
   const result = await data.readTaskData<StallResponse>(card, '/evidence', {
      section: 'stall_diagnosis', ...(selectedRun && { run_id: selectedRun }),
   }, signal);
   const d = result.stall_diagnosis;
   const b = d?.binding;
   if (!b || result.parent_task_id !== (child && card.root_task_id) || b.task_id !== card.root_task_id ||
       b.child_task_id !== child || b.run_id !== selectedRun || !!b.parent_graph !== (card.kind === 'parent') ||
       (child && b.generation == null) || (!d.historical && card.product_id && b.product_id && b.product_id !== card.product_id) ||
       (card.generation != null && b.generation !== card.generation) ||
       d.historical !== Boolean(selectedRun && selectedRun !== card.run_id)) {
      throw new WorkbenchError('runBindingChanged');
   }
   if (!d.category || !d.recommended_action || !d.remaining_budget || !Array.isArray(d.attempt_deltas) ||
       !Array.isArray(d.missing_evidence) || !Array.isArray(d.constraints) ||
       d.members?.some(m => !b.parent_graph || m.binding?.task_id !== b.task_id || !m.binding?.child_task_id)) {
      throw new WorkbenchError('evidenceUnavailable');
   }
   return { diagnosis: d, text: authorizedText(result) };
}
