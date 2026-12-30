import { localizedLabel, type MessageKey, type Translate } from '../i18n/locale.ts';
import type { PlannedHandoff } from '../data/insights-data.ts';
import type { BoardInsights } from './board-insights.ts';

export const phases = [
   ['waiting_dependency', 'phaseWaitingDependency', 'text-slate-500'],
   ['queued', 'phaseQueued', 'text-sky-500'],
   ['running', 'phaseRunning', 'text-indigo-500'],
   ['verifying', 'phaseVerifying', 'text-violet-500'],
   ['awaiting_parent_receipt', 'phaseAwaitingParentReceipt', 'text-violet-500'],
   ['needs_input', 'phaseNeedsInput', 'text-amber-500'],
   ['awaiting_acceptance', 'phaseAwaitingAcceptance', 'text-amber-500'],
   ['reconciling', 'phaseReconciling', 'text-orange-500'],
   ['blocked', 'phaseBlocked', 'text-red-500'],
   ['stopping', 'phaseStopping', 'text-orange-500'],
   ['stopped', 'phaseStopped', 'text-slate-500'],
   ['passed', 'phasePassed', 'text-emerald-500'],
   ['notifying', 'phaseNotifying', 'text-violet-500'],
   ['unknown', 'observationGap', 'text-slate-500'],
] as const;

export type DisplayPhase = (typeof phases)[number][0];

export const temporalSorts = [
   ['created_desc', 'createdNewest'], ['created_asc', 'createdOldest'],
   ['updated_desc', 'updatedNewest'], ['updated_asc', 'updatedOldest'],
] as const;
export type TemporalSort = (typeof temporalSorts)[number][0];
export type BoardSort = TemporalSort | 'authority' | 'title' | 'recent' | 'project' | 'responsible';

export function isTemporalSort(value: unknown): value is TemporalSort {
   return temporalSorts.some(([sort]) => sort === value);
}

export function isBoardSort(value: unknown): value is BoardSort {
   return isTemporalSort(value) || value === 'authority' || value === 'title' || value === 'recent' ||
      value === 'project' || value === 'responsible';
}

export function phaseInfo(phase: string) {
   return phases.find(([id]) => id === phase) ?? phases[phases.length - 1];
}

export interface Target {
   task_source?: string;
   task_ref?: string;
   root_task_ref?: string;
   root_task_id: string;
   task_id: string;
   run_id?: string | null;
   generation?: number | null;
   occurrence_id?: string;
}

export interface Gap {
   task_source?: string;
   task_ref?: string;
   source: string;
   code: string;
   task_id: string;
   observed_at?: string | null;
}

export interface ProductBinding {
   task_id: string;
   run_id: string | null;
   generation: number | null;
   product_id: string;
}

export interface Dependency {
   upstream_task_id?: string;
   upstream_key?: string;
   expected_product?: string;
   criterion_id?: string;
   reason?: string;
   product?: ProductBinding;
}

const hostCheckPhases: Partial<Record<string, MessageKey>> = {
   waiting_host: 'waitingHost',
   host_check_claimed: 'hostClaimed',
   host_check_running: 'hostChecking',
   importing_host_receipt: 'importingHostReceipt',
   worker_reconciliation: 'workerReconciliation',
   continuation_host_checks: 'continuationHostChecks',
   continuation_review: 'continuationReview',
   product_repair: 'productRepair',
   host_environment: 'hostEnvironment',
   check_diagnosis: 'checkDiagnosis',
   refresh_host_plan: 'refreshHostPlan',
};

const hostCheckMilestones: Partial<Record<string, MessageKey>> = {
   handoff_opened: 'handoffOpened',
   host_placement_recorded: 'hostPlacementRecorded',
   host_claim_recorded: 'hostClaimRecorded',
   host_receipt_recorded: 'hostReceiptRecorded',
   receipt_input_recorded: 'receiptInputRecorded',
   worker_continuation_prepared: 'workerContinuationPrepared',
   continuation_checks_failed: 'continuationChecksFailed',
   continuation_checks_blocked: 'continuationChecksBlocked',
};

interface HostCheckHandoff {
   phase: string;
   origin_run_id?: string;
   continuation_run_id?: string;
   assigned_node?: { node?: string; instance?: string };
   receipt_node?: { node?: string; instance?: string };
   receipt_event_id?: number;
   host_result?: string;
   last_progress?: string;
   last_progress_at?: string;
   missing?: string[];
   failed_criteria?: string[];
}

const hostCheckOutcomes: Partial<Record<string, MessageKey>> = {
   passed: 'passed', failed: 'failed', incomplete: 'incomplete',
};

export function hostCheckProgress(card: Card, t: Translate, formatList: (items: string[]) => string) {
   const handoff = card.host_check_handoff;
   if (!handoff || !card.run_id || (handoff.continuation_run_id ?? handoff.origin_run_id) !== card.run_id) return;
   const phase = Object.hasOwn(hostCheckPhases, handoff.phase) && hostCheckPhases[handoff.phase];
   if (!phase) return;
   const source = handoff.receipt_node?.node || handoff.receipt_node?.instance;
   return {
      phase: t(phase),
      assignee: handoff.assigned_node?.node || handoff.assigned_node?.instance,
      lastProgress: handoff.last_progress && localizedLabel(hostCheckMilestones, handoff.last_progress, t),
      progressAt: handoff.last_progress_at,
      hostReceipt: handoff.receipt_event_id && [
         handoff.host_result && localizedLabel(hostCheckOutcomes, handoff.host_result, t),
         source, '#' + handoff.receipt_event_id,
      ].filter(Boolean).join(' · '),
      missing: handoff.missing && formatList(handoff.missing),
      failedCriteria: handoff.failed_criteria && formatList(handoff.failed_criteria),
   };
}

export const deliveryStatuses: Partial<Record<string, MessageKey>> = {
   pending: 'noticeQueued', claimed: 'noticeQueued', sent: 'noticeSent', unknown: 'noticeUnknown',
   unsupported: 'noticeUnavailable', muted: 'noticeMuted', cancelled: 'noticeCancelled', available: 'noticeAvailable', not_queued: 'noticeNotQueued',
};
export const deliveryDestinations: Partial<Record<string, MessageKey>> = {
   origin_codex: 'noticeOriginCodex', codex: 'noticeBoundCodex', feishu: 'noticeFeishu',
   workbench: 'inbox', workbench_inbox: 'inbox', origin_dsh_inbox: 'inbox',
};
export const deliveryReasons: Partial<Record<string, MessageKey>> = {
   ORIGIN_ON_SUBMITTING_HOST: 'noticeHostOrigin', ORIGIN_SESSION_UNVERIFIED: 'noticeUnverifiedOrigin',
   ORIGIN_UNAVAILABLE: 'noticeNoOrigin', NO_ORIGIN_DESTINATION: 'noticeNoOrigin', INVALID_NOTICE_TARGET: 'noticeInvalidTarget',
   NOTIFICATIONS_DISABLED: 'noticeDisabled', REPOSITORY_MUTED: 'noticeRepositoryMuted',
   ORIGIN_PREFERRED: 'noticeOriginPreferred', NOTICE_NOT_QUEUED: 'noticeNotQueued',
   AWAITING_OBSERVER: 'noticeAwaitingObserver',
};

export interface SubmissionNotice {
   intervention_destination?: InterventionNotice['deliveries'][number];
   intervention_origin_warning?: string;
   intervention_submitter_warning?: string;
}

export interface InterventionNotice {
   task_id: string;
   run_id: string | null;
   generation: number | null;
   event: 'blocked' | 'failed' | 'stalled';
   occurrence?: string;
   observed_at?: string;
   expires_at?: string;
   reason?: string;
   next_step?: string;
   deliveries: {
      destination: string;
      state: string;
      reason?: string;
      updated_at?: string;
      route_id?: string;
   }[];
}

export interface Card extends Target {
   control_epoch?: number;
   can_resume_after_answer?: boolean;
   kind: 'standalone' | 'parent' | 'child' | 'final';
   title: string;
   child_key?: string;
   display_phase: DisplayPhase;
   raw_status?: string;
   raw_reason?: string;
   review?: string;
   project_id?: string | null;
   generation?: number | null;
   product_id?: string;
   responsible?: string;
   host_check_handoff?: HostCheckHandoff;
   intervention_notice?: InterventionNotice;
   needs_intervention?: boolean;
   node?: string | null;
   phase_since?: string | null;
   created_at?: string | null;
   updated_at?: string | null;
   last_observed_at?: string | null;
   checks_passed_at?: string | null;
   active_worker?: boolean | null;
   worker_starts?: number | null;
   activity?: string;
   next_step?: string;
   reason?: string;
   assigned_to_me?: boolean;
   allowed_actions?: string[] | null;
   questions?: { question_id: string; occurrence_id?: string }[];
   dependencies?: Dependency[];
   waiting_for?: Dependency[];
   deliverables?: string[];
   planned_handoffs?: PlannedHandoff[];
   reconciliation?: { reason?: string; affected_dependencies?: Dependency[]; product?: ProductBinding };
   missing_sources?: Gap[] | null;
}

export interface LaneSummary {
   passed: number;
   child_count: number;
   matched_count: number;
   total_count: number;
   max_parallel: number;
   active_workers: number | null;
   observed_members: number;
   execution_count: number;
   worker_starts?: number | null;
   waiting_on?: { task_id?: string; display_phase: DisplayPhase; responsible: string; reason?: string };
}

export interface Lane {
   task_source?: string;
   root_task_ref?: string;
   root_task_id: string;
   title: string;
   kind: 'parent' | 'standalone';
   root: Card;
   root_matched?: boolean;
   cards: Card[];
   summary: LaneSummary;
   next_member_cursor?: string | null;
   missing_sources?: Gap[] | null;
}

export interface Option {
   id: string;
   label: string;
}

export interface Filters {
   board_source?: string;
   project_id?: string;
   display_phase?: string;
   responsible?: string;
   node?: string;
   assigned_to_me?: boolean;
   search?: string;
   sort?: BoardSort;
}

export interface BoardPage {
   sources?: string[];
   node_sources?: Record<string, string[]>;
   source_errors?: { task_source: string; code: string }[];
   partial?: boolean;
   view_digest?: string;
   groups: Lane[];
   next_cursor: string | null;
   snapshot_sequence: number;
   assigned_count: number;
   missing_sources: Gap[];
   filters: { projects: Option[]; phases: Option[]; responsible: Option[]; nodes: Option[] };
   insights?: BoardInsights;
}

export function canAppearInInbox(card: Card) {
   return card.assigned_to_me === true && (
      (card.display_phase === 'blocked' && card.needs_intervention === true) || hasAnswerableQuestion(card));
}

export function hasAnswerableQuestion(card: Card) {
   return card.display_phase !== 'awaiting_acceptance' && card.assigned_to_me === true &&
      card.allowed_actions?.includes('answer') === true &&
      card.questions?.some((ref) => Boolean(ref.occurrence_id)) === true;
}

interface CardActionEligibility {
   can_stop: boolean;
   can_resume: boolean;
   can_add_input: boolean;
   can_answer: boolean;
   read_only_notice: boolean;
}

export function evaluateCardActions(card: Card | undefined, target: Target, boardActionsEnabled: boolean): CardActionEligibility {
   const currentRun = Boolean(card && (!target.run_id || target.run_id === card.run_id));
   const allowed = card?.allowed_actions ?? [];
   const terminal = !card || ['passed', 'stopping', 'stopped'].includes(card.display_phase);
   return {
      can_stop: Boolean(
         boardActionsEnabled && currentRun && card && card.task_id === card.root_task_id &&
         allowed.includes('stop') && !terminal,
      ),
      can_resume: Boolean(
         boardActionsEnabled && currentRun && card && allowed.includes('resume') &&
         ['blocked', 'stopped', 'waiting_input'].includes(card.raw_status ?? '') &&
         !['awaiting_acceptance', 'reconciling', 'stopping'].includes(card.display_phase),
      ),
      can_add_input: Boolean(boardActionsEnabled && currentRun && card && allowed.includes('input_add') && !terminal),
      can_answer: Boolean(boardActionsEnabled && currentRun && card && hasAnswerableQuestion(card)),
      read_only_notice: !boardActionsEnabled,
   };
}

export function currentIntervention(card: Card, notice: InterventionNotice | undefined, selectedRun?: string | null) {
   if (Array.isArray(notice?.deliveries) && notice.task_id === card.task_id && (notice.run_id ?? null) === (card.run_id ?? null) &&
       (notice.generation ?? null) === (card.generation ?? null) &&
       (selectedRun == null || selectedRun === notice.run_id)) return notice;
}

const gapReasons: Partial<Record<string, MessageKey>> = {
   question_binding_unavailable: 'questionBindingUnavailable',
   question_stale: 'questionStale',
   question_occurrence_unavailable: 'questionOccurrenceUnavailable',
   phase_unavailable: 'phaseUnavailable',
   diff_unavailable: 'diffUnavailable',
   observation_unavailable: 'observationUnavailable',
   execution_binding_unavailable: 'executionBindingUnavailable',
   observation_stale: 'observationStale',
   active_worker_unavailable: 'activeWorkerUnavailable',
   worker_exit_unsettled: 'workerExitUnsettled',
};

export function gapReason(code: string, t: Translate) {
   return localizedLabel(gapReasons, code, t);
}

export function gapText({ source, task_id, task_ref, code, observed_at }: Gap, t: Translate, formatTime: (value: string) => string) {
   return [source, task_ref ?? task_id, gapReason(code, t), observed_at && formatTime(observed_at)].filter(Boolean).join(' · ');
}

export function visibleGroups(page: BoardPage | undefined, view: string) {
   return (page?.groups ?? []).flatMap((lane) => {
      if (view === 'inbox') {
         const rootMatches = lane.root_matched !== false && canAppearInInbox(lane.root);
         const members = lane.cards.filter((card) => !sameTask(card, lane.root) && canAppearInInbox(card));
         const cards = rootMatches ? [lane.root, ...members] : members;
         // Keep the lane cursor even when this slice has no eligible cards.
         return [{ ...lane, cards }];
      }
      if (view === 'standalone' && (lane.kind !== 'standalone' || lane.root.project_id)) return [];
      return [lane];
   });
}

export const boardColumns = [
   ['waiting', 'columnWaiting'], ['running', 'phaseRunning'], ['checking', 'columnChecking'],
   ['attention', 'columnAttention'], ['ended', 'columnEnded'],
] as const;

type BoardColumn = (typeof boardColumns)[number][0];

export function boardColumn(card: Card): BoardColumn | null {
   switch (card.display_phase) {
      case 'waiting_dependency':
      case 'queued': return 'waiting';
      case 'running':
      case 'stopping': return 'running';
      case 'verifying':
      case 'awaiting_parent_receipt': return 'checking';
      case 'needs_input':
      case 'awaiting_acceptance':
      case 'blocked': return 'attention';
      case 'reconciling':
         return card.responsible === 'operator' || card.responsible === 'human' ? 'attention' : 'running';
      case 'passed':
      case 'stopped': return 'ended';
      case 'notifying':
      case 'unknown': return null;
   }
}

export function sameTask(a: Target, b: Target) {
   return a.task_source === b.task_source && a.root_task_id === b.root_task_id && a.task_id === b.task_id;
}
