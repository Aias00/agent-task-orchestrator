import { messages } from '../i18n/messages.ts';
import { WorkbenchError, type MessageKey } from '../i18n/locale.ts';
import { BoardRequestError, type QuestionRef, type WorkbenchData } from './board-data.ts';
import { currentIntervention, evaluateCardActions, hasAnswerableQuestion, sameTask, type Card, type Dependency, type InterventionNotice, type Lane, type ProductBinding, type Target, type TemporalSort } from '../model/board-model.ts';
import { verificationForRun, type InputProgress, type PriceEstimate, type VerificationDisposition, type VerificationLedger } from './insights-data.ts';

import { readStandaloneDelivery, type RemoteDeliveryReceipt, type StandaloneDelivery } from '../model/standalone-delivery.ts';
import type { MemberHandoff, ParentEvidence } from '../model/parent-delivery.ts';
import { positiveInt, type WorkerActivityFact, type WorkerActivityObservation } from '../model/worker-evidence.ts';
import { bindReview, type ReviewSummary, type ReviewSelection } from './review-data.ts';

import { witnessedRelease, type AcceptanceEvidence, type CriterionRow, type ProcessEvidence } from './acceptance-data.ts';

interface RunRef {
   run_id: string;
   state?: string;
   outcome?: string | null;
   error_code?: string | null;
   created_at?: number | string;
}

interface RunUsage extends RunRef {
   failure?: string;
   provider?: string;
   model?: string;
   input_tokens: number | null;
   output_tokens: number | null;
   total_tokens: number | null;
   reasoning_tokens: number | null;
   cache_read_tokens: number | null;
   cache_write_tokens: number | null;
   native_cost: number | null;
   currency?: string;
}

interface ExecutionHandoff {
   status: string;
   selected_revision: number;
   dispatch_event_id?: number;
}

export interface ExecutionResult {
 node_instance?: string; task_id: string; run_id: string; attempt: number; generation?: number; product_id: string;
 base: string; summary?: string; files?: string[]; files_known: boolean; omitted: number;
 checks?: string[]; risks?: string[]; checks_omitted?: number; risks_omitted?: number;
}

interface AuthenticationEvidence {
   source: string;
   witness: string;
   event_id: number;
   at?: number;
}

interface ProductOccurrence {
   occurrence_id: string;
   kind: string;
   task_id: string;
   product_id: string;
   run_id: string;
   generation?: number | null;
}

interface LaunchCommand {
   ID: string;
   TaskID: string;
   Kind: string;
   State: string;
   Sequence: number;
   CreatedAt?: string;
}

export interface StatusData {
   commands?: LaunchCommand[];
   repo?: string;
   recovery?: { run_id: string; worker_event_id?: number };
   execution_uncertainty?: { run_id?: string; event_id?: number; execution?: string; code?: string };
   acceptance_occurrence?: ProductOccurrence;
   acceptance?: { disposition?: string; run_id?: string; product_id?: string; decision?: {
      version: number; state: string; receipt_id: string; recorded_at?: number; occurrence?: ProductOccurrence;
   } };
   authentication_evidence?: AuthenticationEvidence;
   criterion_evidence?: CriterionRow[];
   reviewer_configured?: boolean;
   worktree_state?: string;
   remote_delivery?: RemoteDeliveryReceipt[];
   review?: ReviewSummary;
   review_panel?: ReviewSummary;
   product?: { product_id?: string; run_id?: string; commit?: string };
   control_epoch?: number;
   stop_requested?: boolean;
   execution_result?: ExecutionResult;
   task_source?: string;
   task_id: string;
   parent_task_id?: string | null;
   role: string;
   status: string;
   reason?: string;
   child_key?: string;
   execution_node_id?: string;
   explanation?: { next_action?: string | null; responsible?: string; phase?: string; reason_code?: string; review?: string; evidence?: ObservationEvidence };
   review_state?: string;
   pending_current?: boolean;
   pending_restricted?: boolean;
   pending?: InboxData['requests'] | null;
   next_step?: string;
   generation?: number;
   run_id?: string;
   active_run?: RunRef & { attempt?: number };
   execution?: { run_id: string | null; elapsed_seconds?: number | null };
   updated_at?: number | string;
   run_history?: RunRef[];
   execution_evidence?: { run_id: string; handoff?: ExecutionHandoff; execution_environment?: ProcessEvidence };
   input?: InputProgress;
   stage?: { stage_id?: string; turn?: number; elapsed_seconds?: number | null };
   host_check_progress?: { current?: HostCheck; last_settled?: HostCheck };
   watchdog?: { observation?: WorkerActivityObservation };
   verification_ledger?: VerificationLedger;
   intervention_notice?: InterventionNotice;
}

interface ObservationEvidence {
   run_id?: string | null;
   source?: string;
   at?: number | string | null;
}

export interface DependencyEdge {
   task_source?: string;
   generation?: number;
   run_id?: string;
   product_id?: string;
   task_id?: string;
   child_key: string;
   status: string;
   satisfied: boolean;
   gap?: string;
   deliverables?: string[];
}

interface MemberDependencies {
   depends_on?: DependencyEdge[];
   depended_by?: DependencyEdge[];
}

export interface CheckpointMember extends MemberDependencies {
   handoff?: MemberHandoff;
   task_source?: string;
   parent_task_id?: string;
   task_id?: string;
   status: string;
   generation: number;
   run_id?: string;
   product_id?: string;
   commit?: string;
   registration_gap?: string;
   child_key?: string;
   category?: string;
   display_phase?: string;
   reason?: string;
   next_step?: string;
   waiting_for?: { task_id?: string; child_key?: string; status: string }[];
   recheck_at?: string;
   product_state?: string;
}

export interface ParentOverview extends ParentEvidence {
   control_epoch?: number;
   status?: string;
   display_phase?: string;
   reason?: string;
   task_source?: string;
   task_id: string;
   source?: string;
   updated_at?: number | string | null;
   children?: CheckpointMember[];
   final_acceptance?: CheckpointMember | null;
   dependency_index?: Record<string, MemberDependencies>;
}

interface DependencyPin extends ProductBinding {
   node: string;
   commit?: string;
}

export interface Handoff extends Dependency {
   pin?: DependencyPin;
   waiting?: boolean;
}

interface RegisteredReceipt extends ProductBinding {
   receipt_id: string;
   at?: number | null;
}

export interface ManifestData {
   task_id: string;
   generation?: number;
   run_id?: string;
   input_sha256?: string;
   registered_receipt?: RegisteredReceipt;
   manifest?: { dependencies?: DependencyPin[] } | null;
}

export interface HostCheck {
   task_id: string;
   check_id?: string;
   attempt?: number;
   run_id?: string;
   generation?: number | null;
   product_id?: string;
   source_instance?: string;
   state: string;
   result?: {
      event_id: number;
      passed: boolean;
      failure?: string;
      failed_criteria?: string[];
      receipt_ids?: string[];
      diagnostics?: { criterion_id: string; command_index: number; code: string; returncode: number }[];
   };
}

interface EventRef {
   task_id: string;
   run_id: string;
   event_id: number;
   source_instance: string;
}

export interface TraceEvent {
   id: number;
   kind: string;
   run_id: string;
   created_at: number;
   evidence_ref: EventRef;
   worker_activity?: WorkerActivityFact;
}

export interface Timeline {
   task_id: string;
   run_id: string;
   trace_version: number;
   generation?: number;
   source?: string;
   source_instance?: string;
   observed_at?: number;
   execution_environment_ref?: { task_id: string; run_id: string; source_instance: string; section: string };
   events?: TraceEvent[] | null;
   next_cursor?: string | null;
   checkpoint_cursor?: string | null;
   gap?: { reason: string; last_observed_at?: number } | null;
   resync_required?: boolean;
   lifecycle?: {
      dispatch?: EventRef | null;
      started?: EventRef | null;
      terminal?: { outcome: string; settled_at: number } | null;
      gaps?: string[] | null;
   };
}

interface UsagePage {
   task_id: string;
   runs?: RunUsage[] | null;
   next_cursor?: number | null;
   price_estimates?: Record<string, PriceEstimate>;
}

interface InboxData {
   task_id: string;
   next_cursor?: number | null;
   requests?: {
      request_id: string; task_id: string; task_source?: string; question: string; kind?: string; reason?: string;
      occurrence?: { occurrence_id: string; kind: string; task_id: string; question_id: string; run_id?: string; generation?: number };
   }[];
}

export interface CurrentQuestion {
   kind?: string;
   resumeBinding?: { run_id: string; generation: number | null; control_epoch: number | null };
   id: string;
   occurrenceId: string;
   runId: string | null;
   generation: number | null;
   text: string;
}

export interface TaskDetail {
   // The read can still explain a wait without binding any action or receipt.
   bindingUnavailable?: true;
   repository?: string;
   launchCommand?: LaunchCommand;
   uncertainty?: StatusData['execution_uncertainty'];
   recoveryEvent?: number;
   acceptanceEvidence?: AcceptanceEvidence;
   acceptanceOccurrence?: ProductOccurrence;
   productDecision?: { receipt: string; at?: number };

   reviewSelection?: ReviewSelection;
   reviewBudgetOccurrence?: string;
   answerRestricted?: boolean;
   executionResult?: ExecutionResult;
   card: Card;
   selectedRun?: string;
   runs: RunRef[];
   usage?: RunUsage;
   priceEstimate?: PriceEstimate;
   nextUsageCursor?: number | null;
   dependencies: Handoff[];
   inputDigest?: string;
   executionHandoff?: ExecutionHandoff;
   checks?: HostCheck;
   // null means the verify stage is known but its attempt was not reported.
   verifyAttempt?: number | null;
   checkSource?: string;
   priorCheck?: HostCheck;
   accessBlock?: { evidence?: AuthenticationEvidence };
   registeredReceipt?: RegisteredReceipt;
   timeline?: Timeline;
   questions?: CurrentQuestion[];
   inputProgress?: InputProgress;
   workerObservation?: WorkerActivityObservation;
   verification?: VerificationDisposition;
   delivery?: StandaloneDelivery;
   remoteDelivery?: RemoteDeliveryReceipt[];
   parentLane?: Lane;
   parentSnapshotSequence?: number;
   checkpoint?: { member: CheckpointMember; edges?: MemberDependencies; evidence: ObservationEvidence;
      controlEpoch?: number; stopRequested?: boolean };
   statusEvidence?: ObservationEvidence;
   guidanceEvidence?: ObservationEvidence;
   unavailable: MessageKey[];
}

async function optional<T>(promise: Promise<T>, field: MessageKey, unavailable: MessageKey[], forbidden?: 'throw' | MessageKey) {
   try {
      return await promise;
   } catch (error) {
      if (!(error instanceof BoardRequestError) || error.status === 401 || forbidden === 'throw' && error.status === 403) throw error;
      unavailable.push(error.status === 403 && forbidden && forbidden !== 'throw' ? forbidden : field);
   }
}

async function readCheckpoint(data: WorkbenchData, card: Card, signal: AbortSignal): Promise<TaskDetail['checkpoint']> {
   const root = { task_source: card.task_source, root_task_id: card.root_task_id, task_id: card.root_task_id };
   let overview: ParentOverview;
   try {
      overview = await data.readTaskData<ParentOverview>(root, '', { overview: 'true' }, signal);
   } catch (error) {
      // Reading a member does not grant access to its parent overview.
      if (!(error instanceof BoardRequestError) || error.status === 401) throw error;
      return;
   }
   if (overview.task_id !== root.task_id || overview.task_source !== root.task_source) return;
   const member = card.kind === 'final' ? overview.final_acceptance :
      overview.children?.find(({ task_id }) => task_id === card.task_id);
   if (member?.task_id !== card.task_id || member.generation !== card.generation ||
       member.parent_task_id && member.parent_task_id !== root.task_id ||
       member.task_source && member.task_source !== root.task_source ||
       card.product_id && member.product_id && member.product_id !== card.product_id ||
       (member.run_id ?? null) !== (card.run_id ?? null)) return;
   const indexed = overview.dependency_index && Object.hasOwn(overview.dependency_index, card.task_id);
   const edges = indexed ? overview.dependency_index?.[card.task_id] :
      member.depends_on || member.depended_by ? member : undefined;
   return { member, edges, evidence: { source: overview.source, at: overview.updated_at },
      controlEpoch: overview.control_epoch, stopRequested: overview.stop_requested };
}

export async function readTimeline(data: WorkbenchData, target: Target, run: string, signal: AbortSignal, cursor?: string) {
   const query: Record<string, string> = { trace_version: '1', run_id: run, limit: '20' };
   if (cursor) query.page_cursor = cursor;
   const page = await data.readTaskData<Timeline>(target, '/trace', query, signal);
   if (page.trace_version !== 1 || page.run_id !== run || page.events?.some((event) =>
      event.run_id !== run || event.evidence_ref.run_id !== run || event.evidence_ref.task_id !== target.task_id ||
      event.evidence_ref.source_instance !== page.source_instance)) {
      throw new WorkbenchError('wrongTraceRun');
   }
   return page;
}

export function currentRunTrace(detail: TaskDetail) {
   const { timeline, card, selectedRun } = detail;
   if (!selectedRun || selectedRun !== card.run_id || timeline?.run_id !== selectedRun ||
       timeline.task_id !== card.task_id || (timeline.generation ?? null) !== (card.generation ?? null) ||
       card.node && timeline.source !== card.node) return;
   return timeline;
}

export function runEnvironmentRef(detail: TaskDetail) {
   const trace = currentRunTrace(detail);
   const env = trace?.execution_environment_ref;
   if (trace?.source_instance && !trace.gap && !trace.resync_required && env?.section === 'execution' &&
       env.run_id === detail.selectedRun && env.task_id === detail.card.task_id && env.source_instance === trace.source_instance) return env;
}

interface ContextItem {
   kind: string;
   required: boolean;
   included: boolean;
   reason?: string;
   bytes?: number;
}

export interface ContextAttempt {
   attempt: number;
   dispatch_event_id: number;
   dispatch_state?: string;
   dispatch_reason?: string | null;
   selected_input_revision: number;
   known_bytes: number;
   missing_bytes_items?: string[];
   groups: {
      contract_and_inputs: ContextItem[];
      current_stage: ContextItem[];
      historical_handoff: ContextItem[];
   };
   diff?: {
      compared_to_attempt: number;
      added?: string[];
      removed?: string[];
      changed?: { kind: string; change: string }[];
   };
}

export interface ContextManifest {
   task_id: string;
   run_id?: string;
   generation?: number;
   limit_bytes: number;
   attempts: ContextAttempt[] | null;
   rejections?: { event_id: number; attempt: number; code: string; bytes: number; limit_bytes: number }[];
}

function validAttempt(row: ContextAttempt) {
   if (!row) return false;
   const { diff, groups } = row;
   const items = [groups?.contract_and_inputs, groups?.current_stage, groups?.historical_handoff];
   return positiveInt(row.attempt) && positiveInt(row.dispatch_event_id) &&
      items.every(list => Array.isArray(list) && list.every(item =>
         typeof item?.included === 'boolean' && typeof item.required === 'boolean')) &&
      (!diff || positiveInt(diff.compared_to_attempt)) &&
      [row.missing_bytes_items, diff?.added, diff?.removed, diff?.changed].every(list => list == null || Array.isArray(list));
}

export async function readContextManifest(data: WorkbenchData, card: Card, signal: AbortSignal) {
   // This section has no run selector. A new dispatch can race the detail read.
   const page = await data.readTaskData<ContextManifest>(card, '/evidence', { section: 'context' }, signal);
   if (!matchesCurrent(card, page.run_id, page.generation)) throw new WorkbenchError('runBindingChanged');
   // A rejected prompt can have no dispatch, in which case attempts is null.
   const { attempts, rejections = [] } = page;
   const validAttempts = attempts === null || Array.isArray(attempts) && attempts.every(validAttempt);
   const validRejections = Array.isArray(rejections) && rejections.every(row =>
      row?.code === 'WORKER_CONTEXT_TOO_LARGE' && positiveInt(row.attempt) && positiveInt(row.event_id) &&
      positiveInt(row.bytes) && positiveInt(row.limit_bytes) && row.bytes > row.limit_bytes);
   if (!validAttempts || !validRejections) throw new WorkbenchError('invalidResponse');
   return page;
}

export function readUsage(data: WorkbenchData, target: Target, signal: AbortSignal, cursor?: number) {
   return data.readTaskData<UsagePage>(target, '/evidence', {
      section: 'run_usage', limit: '20', ...(cursor != null ? { cursor: String(cursor) } : {}),
   }, signal);
}

async function readSelectedUsage(data: WorkbenchData, target: Target, run: string, signal: AbortSignal) {
   const page = await data.readTaskData<UsagePage>(target, '/evidence', { section: 'run_usage', run_id: run }, signal);
   if (page.runs?.some((row) => row.run_id !== run)) throw new WorkbenchError('wrongUsageRun');
   return page;
}

function handoffs(planned: Dependency[], waiting: Dependency[], pins: DependencyPin[]): Handoff[] {
   const edges = new Map<string, Handoff>();
   const key = (edge: Dependency) => edge.upstream_task_id || edge.upstream_key;
   for (const edge of planned) {
      const id = key(edge);
      if (id) edges.set(id, edge);
   }
   for (const edge of waiting) {
      const id = key(edge);
      if (id) edges.set(id, { ...edges.get(id), ...edge, waiting: true });
   }
   for (const pin of pins) {
      const edge = edges.get(pin.task_id);
      if (edge && (!edge.upstream_key || edge.upstream_key === pin.node)) edges.set(pin.task_id, { ...edge, pin });
   }
   return [...edges.values()];
}

function matchesCurrent(card: Card, run?: string | null, generation?: number | null) {
   return Boolean(run) && run === card.run_id && (generation ?? null) === (card.generation ?? null);
}

async function readQuestions(data: WorkbenchData, target: Target, card: Card, signal: AbortSignal) {
   const pending = new Map(card.questions?.filter((ref) => ref.occurrence_id)
      .map((ref) => [ref.question_id, ref.occurrence_id!]));
   const questions: CurrentQuestion[] = [];
   let cursor = 0;
   while (pending.size) {
      const page = await data.readTaskData<InboxData>(target, '/inbox', { limit: '100', cursor: String(cursor) }, signal);
      for (const row of page.requests ?? []) {
         const o = row.occurrence;
         if (o?.kind === 'answer' && row.task_id === target.task_id && o.task_id === target.task_id &&
             o.question_id === row.request_id && (o.run_id ?? null) === (card.run_id ?? null) &&
             (o.generation ?? null) === (card.generation ?? null) && pending.get(row.request_id) === o.occurrence_id) {
            pending.delete(row.request_id);
            const resumeBinding = row.kind === 'review_budget' && o.run_id && card.can_resume_after_answer
               ? { run_id: o.run_id, generation: o.generation ?? null, control_epoch: card.control_epoch ?? null } : undefined;
            questions.push({ id: row.request_id, text: row.question, occurrenceId: o.occurrence_id,
               runId: o.run_id ?? null, generation: o.generation ?? null,
               ...(row.kind && { kind: row.kind }), ...(resumeBinding && { resumeBinding }) });
         }
      }
      if (page.next_cursor == null) break;
      if (!Number.isSafeInteger(page.next_cursor) || page.next_cursor <= cursor) throw new WorkbenchError('invalidQuestionCursor');
      cursor = page.next_cursor;
   }
   return questions;
}

export async function readTaskStatus(data: WorkbenchData, target: Target, signal: AbortSignal, history = false) {
   const status = await data.readTaskData<StatusData>(target, '', history ? { check_history: 'true' } : {}, signal);
   if (status.task_id !== target.task_id || status.task_source !== target.task_source || (status.parent_task_id || status.task_id) !== target.root_task_id) throw new WorkbenchError('wrongRoot');
   // Only the review reader redacts assessment bodies. Status contributes identifiers and verdicts.
   if (status.review) delete status.review.assessments;
   if (status.review_panel) delete status.review_panel.assessments;
   const run = status.run_id || status.active_run?.run_id || status.execution?.run_id || undefined;
   return { status, run };
}

function readTargetBoard(data: WorkbenchData, target: Target, signal: AbortSignal, sort?: TemporalSort) {
   return data.readBoard({ ...(sort && { sort }), ...(target.task_id !== target.root_task_id && { search: target.task_id }) },
      { ...(target.task_source && { source: target.task_source }), root: target.root_task_id }, undefined, signal).then(result => {
      const board = 'page' in result ? result.page : undefined;
      const lane = board?.groups.find(entry => entry.task_source === target.task_source && entry.root_task_id === target.root_task_id);
      if (board?.groups.length && !lane) throw new WorkbenchError('wrongTask');
      const projected = lane && [lane.root, ...lane.cards].find(card => sameTask(card, target));
      return { board, lane, projected };
   });
}

// A decision identifies an answer occurrence. Its receipt alone cannot authorize
// a second command against the product or question now present on another device.
export async function canResumeRecordedAnswer(data: WorkbenchData, original: Card, question: QuestionRef, signal: AbortSignal) {
   const [caps, { projected: card }, { status, run }] = await Promise.all([
      data.readCapabilities(signal), readTargetBoard(data, original, signal), readTaskStatus(data, original, signal),
   ]);
   if (caps.can_control !== true || caps.can_answer !== true || !card || !question.runId || run !== question.runId || card.run_id !== run ||
       (status.generation ?? null) !== question.generation || (card.generation ?? null) !== question.generation ||
       (card.control_epoch ?? null) !== (original.control_epoch ?? null) || card.raw_status !== 'blocked' || status.status !== 'blocked') return false;

   const statusProduct = status.product?.run_id === run ? status.product.product_id : undefined;
   if ((card.node || status.execution_node_id) !== original.node || (status.execution_node_id && status.execution_node_id !== original.node) ||
       (card.product_id || statusProduct || '') !== (original.product_id || '') || (statusProduct && original.product_id !== statusProduct)) return false;

   const questions = card.questions ?? [];
   if (questions.some(q => q.question_id !== question.id || q.occurrence_id !== question.occurrenceId) ||
       status.pending?.some(q => q.request_id !== question.id || q.occurrence?.occurrence_id !== question.occurrenceId)) return false;
   if (questions.length) return hasAnswerableQuestion(card) && card.can_resume_after_answer === true;
   return evaluateCardActions(card, original, true).can_resume;
}

// Controller cards can lag the node within the same run. Status owns the
// current decision, while the board alone grants actions on its occurrences.
function reconcileReview(card: Card, status: StatusData, currentRun?: string) {
   const explanation = status.explanation;
   const review = status.review_state ?? explanation?.review;
   const pending = status.pending;
   const budget = pending?.some(row => row.kind === 'review_budget');
   const reason = explanation?.reason_code ?? status.reason;
   const wasWaiting = card.review === 'awaiting_review_budget';
   if (!wasWaiting && card.review !== 'reviewing' && !budget && review !== 'awaiting_review_budget' &&
      review !== 'reviewing' && reason !== 'REVIEW_CHANGES_REQUESTED' && card.reason !== 'REVIEW_CHANGES_REQUESTED' &&
      card.responsible !== 'reviewer') return false;

   const bound = Boolean(currentRun && explanation?.evidence?.source !== 'cluster_snapshot' &&
      [status.active_run, status.execution, explanation?.evidence].every(
      value => !value || !('run_id' in value) || value.run_id === currentRun));
   const current = bound && status.pending_current !== false && Array.isArray(pending);
   // A read-only projection can confirm the state without exposing an occurrence.
   const restricted = bound && status.pending_current === true && status.pending_restricted === true &&
      pending == null && explanation?.evidence?.run_id === currentRun;
   const live = current ? pending.filter(row => {
      const o = row.occurrence;
      return row.task_id === card.task_id && (!row.task_source || row.task_source === card.task_source) &&
         o?.kind === 'answer' && o.task_id === row.task_id && o.question_id === row.request_id &&
         o.occurrence_id && matchesCurrent(card, o.run_id, o.generation);
   }) : [];
   const waiting = ['blocked', 'waiting_input'].includes(status.status) &&
      (restricted ? review === 'awaiting_review_budget' && reason === 'REVIEW_CHANGES_REQUESTED' :
         live.some(row => row.kind === 'review_budget' && (row.reason === 'REVIEW_CHANGES_REQUESTED' ||
            // Older local status responses identify budget decisions by kind and occurrence only.
            !card.task_source && !row.reason && !review && status.pending_current == null &&
            (!reason || reason === 'REVIEW_CHANGES_REQUESTED'))) &&
         (review === 'awaiting_review_budget' || !review));
   const reviewing = bound && status.status === 'running' && review === 'reviewing' && status.pending_current !== false;
   const unknown = !reviewing && !waiting && (!bound || review === 'awaiting_review_budget' || budget ||
      status.pending_current === false || !current && !restricted && (wasWaiting || status.status === 'waiting_input'));
   const blocked = status.status === 'blocked';

   card.review = waiting ? 'awaiting_review_budget' : reviewing ? 'reviewing' : undefined;
   if (waiting) card.display_phase = blocked ? 'blocked' : 'needs_input';
   else if (reviewing) card.display_phase = 'verifying';
   else if (unknown || wasWaiting || card.responsible === 'reviewer') card.display_phase = blocked ? 'blocked' : 'unknown';
   if (waiting) card.responsible = 'human';
   else if (reviewing) card.responsible = 'reviewer';
   else card.responsible = unknown ? undefined : explanation?.responsible;
   card.raw_reason = status.reason ?? undefined;
   card.reason = waiting ? 'REVIEW_CHANGES_REQUESTED' : unknown ? undefined : reason;
   const next = explanation?.next_action;
   // Status can supply only a machine action. Never reuse the previous
   // card's grant instructions after a decision has closed.
   card.next_step = unknown ? undefined : restricted && waiting ? messages.waitForReviewDecision[0] : status.next_step ||
      (reviewing ? messages.waitForCurrentReview[0] :
         next === 'inspect_evidence' ? messages.inspectBlocker[0] :
         waiting && next === 'inspect_inbox' ? messages.reviewQuestion[0] : undefined);
   const at = explanation?.evidence?.at;
   const observed = typeof at === 'number' ? new Date(at * 1000) : undefined;
   card.last_observed_at = typeof at === 'string' ? at :
      observed && Number.isFinite(observed.getTime()) ? observed.toISOString() : undefined;
   card.active_worker = undefined;
   card.activity = undefined;
   card.phase_since = undefined;
   card.questions = card.questions?.filter(ref => live.some(row => row.request_id === ref.question_id &&
      row.occurrence?.occurrence_id === ref.occurrence_id && (row.kind !== 'review_budget' || waiting)));
   return true;
}

function changedProjection(card: Card, status: StatusData) {
   return status.control_epoch != null && status.control_epoch !== card.control_epoch ||
      status.stop_requested === true && card.display_phase !== 'stopping' ||
      Boolean(card.raw_status && status.status && card.raw_status !== status.status);
}

function unboundDetail(card: Card, status: StatusData, run?: string, selectedRun?: string): TaskDetail {
   return {
      bindingUnavailable: true,
      card: {
         task_source: card.task_source, root_task_id: card.root_task_id, task_id: card.task_id, title: card.title, kind: card.kind,
         created_at: card.created_at, updated_at: card.updated_at, control_epoch: status.control_epoch ?? card.control_epoch,
         display_phase: 'unknown', raw_status: status.status, generation: status.generation, run_id: run,
         allowed_actions: [], can_resume_after_answer: false,
      },
      answerRestricted: status.pending_restricted, selectedRun: selectedRun || run,
      runs: [], dependencies: [], unavailable: ['runBindingChanged'],
   };
}

// A settled host and a still-running parent checkpoint describe different
// steps. Confirm this one transition against the parent before showing it.
// Keep the normal binding fence around receipts, decisions and actions.
async function confirmRegistrationWait(data: WorkbenchData, projected: Card, status: StatusData, run: string | undefined, signal: AbortSignal) {
   const input = status.input;
   if (projected.display_phase !== 'awaiting_parent_receipt' || projected.raw_status !== 'running' ||
       !projected.checks_passed_at || !projected.product_id ||
       // A worker sample is independent of the durable host and parent reads.
       projected.missing_sources?.some(gap => gap.task_id !== projected.task_id ||
          gap.task_source !== projected.task_source || !['observation_unavailable', 'observation_stale'].includes(gap.code)) ||
       !Number.isSafeInteger(projected.control_epoch) || !Number.isSafeInteger(projected.generation) ||
       status.control_epoch != null && status.control_epoch !== projected.control_epoch ||
       status.status !== 'completed' || status.stop_requested || status.reason || input?.pending ||
       input?.covered_revision != null && input.stored_revision != null && input.covered_revision !== input.stored_revision ||
       !run || status.product?.run_id !== run || status.product.product_id !== projected.product_id ||
       !(projected.kind === 'child' && status.role === 'child' || projected.kind === 'final' && status.role === 'final_acceptance')) return;
   const checkpoint = await readCheckpoint(data, projected, signal);
   if (checkpoint?.evidence.source !== 'parent_checkpoint' || checkpoint.stopRequested !== false ||
       checkpoint.controlEpoch !== projected.control_epoch || checkpoint.member.status !== projected.raw_status ||
       checkpoint.member.product_id || checkpoint.member.reason === 'INPUT_PENDING' || checkpoint.member.handoff?.registration ||
       checkpoint.member.handoff?.wait !== 'waiting_parent_checkpoint_registration') return;
   return checkpoint;
}

export async function readTask(data: WorkbenchData, target: Target, signal: AbortSignal, preview = false, sort?: TemporalSort): Promise<TaskDetail> {
   if (target.task_source === 'all') throw new WorkbenchError('wrongTask');
   const unavailable: MessageKey[] = [];
   const requestedRun = target.run_id || undefined;
   let boardReadFailed = false;
   const { board, lane, projected } = await optional(readTargetBoard(data, target, signal, sort).catch((error: unknown) => {
      boardReadFailed = error instanceof BoardRequestError && (error.status >= 500 || error.status === 429);
      throw error;
   }), 'currentBoardSummary', unavailable, 'throw') ?? {};
   if (projected?.kind === 'parent') {
      const status = projected.display_phase === 'blocked' && await data.readTaskData<StatusData>(target, '', {}, signal);
      if (status && (status.task_id !== projected.task_id || status.task_source !== projected.task_source)) {
         throw new WorkbenchError('wrongTask');
      }
      if (status && changedProjection(projected, status)) return unboundDetail(projected, status);
      const card = { ...projected, intervention_notice: status ? currentIntervention(projected, status.intervention_notice) : undefined };
      return { card, selectedRun: requestedRun, answerRestricted: status && status.pending_restricted, runs: [], dependencies: [], unavailable,
         ...(!preview && lane && { parentLane: lane, parentSnapshotSequence: board?.snapshot_sequence }) };
   }
   const { status, run: statusRun } = await readTaskStatus(data, target, signal, Boolean(target.run_id));
   const run = statusRun || projected?.run_id || undefined;
   const card: Card = {
      ...projected,
      control_epoch: projected?.control_epoch ?? status.control_epoch,
      task_source: target.task_source, root_task_id: target.root_task_id, task_id: target.task_id,
      title: projected?.title || status.child_key || target.task_id,
      kind: status.role === 'final_acceptance' ? 'final' : status.role === 'child' || status.role === 'parent' ? status.role : 'standalone',
      display_phase: projected?.display_phase ?? 'unknown',
      raw_status: status.status, reason: projected?.reason || status.reason,
      responsible: projected?.responsible || status.explanation?.responsible,
      next_step: projected?.next_step || status.next_step,
      node: projected?.node || status.execution_node_id, generation: status.generation, run_id: run,
   };
   if (card.kind === 'parent' && !preview && boardReadFailed) {
      card.intervention_notice = currentIntervention(card, status.intervention_notice);
      return { card, selectedRun: requestedRun, answerRestricted: status.pending_restricted, runs: [], dependencies: [], unavailable };
   }
   // Peek uses the run shown on the board, which may differ from the authority
   // or from a newer task-scoped projection.
   const previewRunChanged = preview && ((target.run_id ?? null) !== (run ?? null) ||
      target.generation !== undefined && target.generation !== (status.generation ?? null));
   const statusProduct = statusRun && status.product?.run_id === statusRun ? status.product.product_id : undefined;
   const projectionChanged = projected && (Boolean(projected.node && status.execution_node_id && projected.node !== status.execution_node_id) ||
      Boolean(projected.product_id && statusProduct && projected.product_id !== statusProduct) ||
      (projected.run_id ?? null) !== (run ?? null) ||
      (projected.generation ?? null) !== (status.generation ?? null));
   if (previewRunChanged || projectionChanged || projected && changedProjection(projected, status)) {
      const fallback = unboundDetail(card, status, run, target.run_id || undefined);
      if (!preview && !projectionChanged && projected && (!target.run_id || target.run_id === statusRun)) {
         const checkpoint = await confirmRegistrationWait(data, projected, status, statusRun, signal);
         if (checkpoint) {
            fallback.checkpoint = checkpoint;
            fallback.statusEvidence = checkpoint.evidence;
            fallback.card.display_phase = 'awaiting_parent_receipt';
            fallback.card.missing_sources = projected.missing_sources;
            fallback.card.responsible = 'parent_scheduler';
            fallback.unavailable = [];
            return fallback;
         }
      }
      // A current status can explain a review transition independently.
      // Keep the earlier authority's grants and receipts off this projection.
      if (!previewRunChanged && !projectionChanged && reconcileReview(fallback.card, status, statusRun)) {
         fallback.guidanceEvidence = status.explanation?.evidence ?? {};
      }
      return fallback;
   }

   card.product_id ||= statusProduct;
   const statusGuidance = reconcileReview(card, status, statusRun);
   // An empty pending list can mean the question closed normally. Only an
   // explicit restriction retires the transaction and its decision receipt.
   const answerRestricted = status.pending_restricted === true || data.canReadQuestions?.(target) === false ||
      Boolean(projected?.questions?.length && projected.allowed_actions?.includes('answer') === false);
   if (statusGuidance && !card.questions?.length || answerRestricted) {
      card.questions = undefined;
      card.allowed_actions = card.allowed_actions?.filter(action => action !== 'answer');
      card.can_resume_after_answer = false;
      card.assigned_to_me = Boolean(card.needs_intervention);
   }
   const selectedRun = card.kind === 'parent' ? requestedRun : requestedRun || run || status.run_history?.[0]?.run_id;
   card.intervention_notice = currentIntervention(card, status.intervention_notice, target.run_id);
   const member = card.kind === 'child' || card.kind === 'final';
   const inspectManifest = member && (!selectedRun || selectedRun === run);
   const inspectRun = !preview && card.kind !== 'parent' && Boolean(selectedRun);
   const selectedCurrent = Boolean(selectedRun && selectedRun === run);
   const inspectQuestions = (!target.run_id || selectedCurrent) && hasAnswerableQuestion(card);
   const [manifest, usage, check, timeline, questions, checkpoint, delivery] = await Promise.all([
      inspectManifest ? optional(data.readTaskData<ManifestData>(target, '/evidence', { section: 'manifest' }, signal), 'handoffEvidence', unavailable) : undefined,
      inspectRun ? optional(readUsage(data, target, signal), 'tokenUsage', unavailable) : undefined,
      selectedCurrent ? optional(data.readTaskData<HostCheck>(target, '/evidence', { section: 'checks' }, signal), 'hostChecks', unavailable) : undefined,
      inspectRun && selectedRun ? optional(readTimeline(data, target, selectedRun, signal), 'trace', unavailable) : undefined,
      inspectQuestions ? optional(readQuestions(data, target, card, signal), 'questionDetails', unavailable, 'questionDetailsDenied') : undefined,
      member && !preview ? readCheckpoint(data, card, signal) : undefined,
      !preview && card.kind === 'standalone' && card.root_task_id === card.task_id
         ? readStandaloneDelivery(data, target, selectedRun, signal) : undefined,
   ]);
   const pins = (manifest && manifest.task_id === card.task_id && matchesCurrent(card, manifest.run_id, manifest.generation)) ? manifest : undefined;
   const receipt = pins?.registered_receipt;
   const registeredReceipt = receipt?.task_id === card.task_id && receipt.product_id &&
      (!card.product_id || receipt.product_id === card.product_id) &&
      matchesCurrent(card, receipt.run_id, receipt.generation) ? receipt : undefined;
   const verifying = selectedCurrent && statusRun === selectedRun &&
      (status.stage?.stage_id === 'verify' || !status.stage?.stage_id && card.review !== 'reviewing' && card.display_phase === 'verifying');
   const verifyAttempt = verifying ? positiveInt(status.stage?.turn) ? status.stage.turn : null : undefined;
   const checkProduct = card.product_id || statusProduct;
   const boundCheck = (row?: HostCheck): row is HostCheck => Boolean(selectedCurrent && row?.check_id &&
      row.task_id === card.task_id && matchesCurrent(card, row.run_id, row.generation) &&
      (!checkProduct || checkProduct === row.product_id) &&
      (!row.result || typeof row.result.passed === 'boolean' && positiveInt(row.result.event_id)));
   const progress = status.host_check_progress;
   const candidates = [check, progress?.current, progress?.last_settled].filter(boundCheck);
   const checks = candidates.find(row => !verifying || verifyAttempt != null && row.attempt === verifyAttempt);
   const checkSource = checks === undefined ? undefined : checks === check ? 'evidence / checks' : 'status / host_check_progress';
   const priorCheck = candidates.find(row => verifying && row.result && positiveInt(row.attempt) &&
      (verifyAttempt == null || row.attempt < verifyAttempt));
   const auth = status.authentication_evidence;
   const accessBlock = selectedCurrent && selectedRun === statusRun && status.status === 'blocked' && status.reason === 'AUTH_BLOCKED'
      ? { evidence: auth && ['review_failed', 'worker_finished'].includes(auth.source) && positiveInt(auth.event_id) &&
           ['stderr', 'stdout_diagnostic', 'terminal_error'].includes(auth.witness) ? auth : undefined } : undefined;
   const worker = status.watchdog?.observation?.worker_activity;
   const selectedUsage = usage && selectedRun && !usage.runs?.some((row) => row.run_id === selectedRun)
      ? await optional(readSelectedUsage(data, target, selectedRun, signal), 'selectedRunUsage', unavailable) : usage;
   const runs = new Map<string, RunRef>();
   for (const row of [status.active_run, ...(status.run_history ?? []), ...(usage?.runs ?? []), ...(selectedUsage?.runs ?? [])]) {
      if (row?.run_id) runs.set(row.run_id, { ...runs.get(row.run_id), ...row });
   }
   if (run && !runs.has(run)) runs.set(run, { run_id: run });
   if (selectedRun && !runs.has(selectedRun)) runs.set(selectedRun, { run_id: selectedRun });

   // Status exposes open questions to inspectors independently of inbox/answer permissions.
   const budget = selectedCurrent && Array.isArray(status.pending) && status.pending.find(row => {
      const o = row?.occurrence;
      return row?.kind === 'review_budget' && row.task_id === card.task_id && row.request_id &&
         o?.kind === 'answer' && o.task_id === card.task_id && o.question_id === row.request_id &&
         typeof o.occurrence_id === 'string' && o.occurrence_id.length > 0 && matchesCurrent(card, o.run_id, o.generation) &&
         status.pending_current !== false && !status.pending_restricted && (!row.task_source || row.task_source === card.task_source) &&
         !projected?.questions?.some(ref => ref.question_id === row.request_id && ref.occurrence_id && ref.occurrence_id !== o.occurrence_id);
   });
   const reviewBudgetOccurrence = (budget && budget.occurrence?.occurrence_id) ||
      questions?.find(q => q.kind === 'review_budget')?.occurrenceId;

   const boundProduct = (o?: ProductOccurrence) => selectedCurrent && o?.kind === 'accept' &&
      o.task_id === card.task_id && Boolean(o.occurrence_id && o.product_id) && o.product_id === card.product_id &&
      matchesCurrent(card, o.run_id, o.generation);
   const occurrence = boundProduct(status.acceptance_occurrence) ? status.acceptance_occurrence : undefined;
   const acceptance = status.acceptance;
   const decision = acceptance?.decision;
   const productDecision = acceptance?.disposition === 'accepted' && acceptance.run_id === run &&
      acceptance.product_id === card.product_id && decision?.version === 1 && decision.state === 'recorded' &&
      decision.receipt_id && occurrence && decision.occurrence?.occurrence_id === occurrence.occurrence_id &&
      boundProduct(decision.occurrence) ? { receipt: decision.receipt_id, at: decision.recorded_at } : undefined;
   // Command history belongs to the cluster task. It has no attempt binding.
   const launchCommand = Array.isArray(status.commands) ? status.commands.filter(c =>
      c?.TaskID === card.task_id && typeof c.ID === 'string' && c.ID && positiveInt(c.Sequence) && ['submit', 'resume', 'recheck'].includes(c.Kind))
      .sort((a, b) => b.Sequence - a.Sequence)[0] : undefined;
   const review = bindReview(card, selectedRun, status);
   const acceptanceEvidence = !preview && selectedRun === statusRun && (selectedCurrent || !run) ? {
      criteria: Array.isArray(status.criterion_evidence) ? status.criterion_evidence.filter(row =>
         row && typeof row.criterion_id === 'string' && typeof row.kind === 'string') : undefined,
      review,
      earlierReviews: [status.review, status.review_panel].filter((r): r is ReviewSummary =>
         !!r?.product_id && !!r.run_id && positiveInt(r.round) &&
         (card.product_id && r.product_id !== card.product_id || r.run_id !== selectedRun || r.current === false)),
      reviewerConfigured: status.reviewer_configured,
      released: !!selectedRun && status.execution_evidence?.run_id === selectedRun &&
         witnessedRelease(status.execution_evidence.execution_environment, selectedRun),
      worktree: status.worktree_state,
   } : undefined;
   return {
      remoteDelivery: Array.isArray(status.remote_delivery) ? status.remote_delivery.filter(r => r?.task_id === card.task_id && r.target_ref) : undefined,
      acceptanceEvidence, launchCommand, repository: status.repo, acceptanceOccurrence: occurrence, productDecision,
      uncertainty: selectedCurrent && status.execution_uncertainty?.run_id === selectedRun ? status.execution_uncertainty : undefined,
      recoveryEvent: selectedCurrent && status.recovery?.run_id === selectedRun ? status.recovery?.worker_event_id : undefined,
      card, answerRestricted, selectedRun, runs: [...runs.values()], usage: selectedUsage?.runs?.find((row) => row.run_id === selectedRun),
      priceEstimate: selectedRun ? selectedUsage?.price_estimates?.[selectedRun] : undefined,
      nextUsageCursor: usage?.next_cursor, timeline, checks, verifyAttempt, checkSource, priorCheck, accessBlock, registeredReceipt, questions, checkpoint, delivery,
      reviewBudgetOccurrence,
      reviewSelection: !preview && (status.reason === 'REVIEW_CHANGES_REQUESTED' || card.reason === 'REVIEW_CHANGES_REQUESTED' ||
         card.raw_reason === 'REVIEW_CHANGES_REQUESTED' || reviewBudgetOccurrence || acceptanceEvidence?.review.summary)
         ? review : undefined,
      statusEvidence: status.explanation?.evidence, unavailable,
      ...(statusGuidance && { guidanceEvidence: status.explanation?.evidence ?? {} }),
      executionResult: selectedCurrent && status.execution_result?.task_id === target.task_id &&
         status.execution_result.run_id === selectedRun &&
         (!card.product_id || status.execution_result.product_id === card.product_id) &&
         (status.execution_result.generation ?? null) === (card.generation ?? null)
         ? status.execution_result : undefined,
      dependencies: handoffs(card.dependencies ?? [], [...card.waiting_for ?? [], ...card.reconciliation?.affected_dependencies ?? []],
         pins?.manifest?.dependencies ?? []),
      inputDigest: pins?.input_sha256,
      executionHandoff: selectedCurrent && status.execution_evidence?.run_id === selectedRun
         ? status.execution_evidence?.handoff : undefined,
      inputProgress: status.input,
      workerObservation: selectedCurrent && worker && worker.run_id === selectedRun &&
         (!verifyAttempt || !worker.attempt || worker.attempt === verifyAttempt)
         ? status.watchdog?.observation : undefined,
      verification: verificationForRun(status.verification_ledger, selectedRun),
   };
}
