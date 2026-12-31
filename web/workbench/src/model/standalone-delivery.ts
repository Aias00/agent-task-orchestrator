import { BoardRequestError, type WorkbenchData } from '../data/board-data.ts';
import type { Target } from './board-model.ts';
import type { MessageKey } from '../i18n/locale.ts';

interface RemoteDeliveryObservation {
   state: string;
   remote_head?: string;
   observed_at?: string;
}

export interface RemoteDeliveryReminder {
   target_ref: string;
   source_commit?: string;
   execution_state: string;
   manual_acceptance: string;
   state: string;
   guidance: string;
   latest_observation?: RemoteDeliveryObservation;
   last_verified?: RemoteDeliveryObservation;
   reminder_needed: boolean;
}

export interface RemoteDeliveryReceipt {
   task_id: string; run_id: string; product_id: string; source_commit: string;
   origin_sha256: string; target_ref: string; state: string;
   latest_observation?: RemoteDeliveryObservation;
   last_verified?: RemoteDeliveryObservation;
}

export function observedGuidance(reminder: RemoteDeliveryReminder) {
   const observation = reminder.latest_observation;
   if (reminder.state === 'verified' && (!reminder.source_commit || observation?.state !== 'verified' ||
       !observation.remote_head || !observation.observed_at || !Number.isFinite(Date.parse(observation.observed_at)))) {
      return deliveryReminderGuidance({ ...reminder, state: 'proof_unavailable', guidance: 'inspect_delivery_proof' });
   }
   return deliveryReminderGuidance(reminder);
}

export function receiptReminder(receipt: RemoteDeliveryReceipt): RemoteDeliveryReminder {
   const state = receipt.latest_observation?.state ?? 'unobserved';
   const guidance: Record<string, string> = {
      verified: 'verified', unobserved: 'reconcile_target', not_contained: 'check_squash_or_rebase',
      remote_unavailable: 'check_remote_access', target_absent: 'check_target_branch',
   };
   return { ...receipt, state, guidance: guidance[state] || 'inspect_delivery_proof', manual_acceptance: '',
      execution_state: '', reminder_needed: state !== 'verified' };
}

const deliveryStateKeys: Record<string, MessageKey> = {
   unobserved: 'deliveryRemoteUnobserved',
   verified: 'deliveryRemoteVerified',
   not_contained: 'deliveryRemoteNotContained',
   target_absent: 'deliveryRemoteTargetAbsent',
   remote_unavailable: 'deliveryRemoteUnavailable',
   proof_unavailable: 'deliveryRemoteProofUnavailable',
};

const deliveryGuidanceKeys: Record<string, MessageKey> = {
   reconcile_target: 'deliveryGuideReconcile',
   verified: 'deliveryGuideVerified',
   check_squash_or_rebase: 'deliveryGuideSquashOrRebase',
   check_target_branch: 'deliveryGuideTargetBranch',
   check_remote_access: 'deliveryGuideRemoteAccess',
   inspect_delivery_proof: 'deliveryGuideInspectProof',
};

export function deliveryReminderGuidance(reminder: Pick<RemoteDeliveryReminder, 'state' | 'guidance' | 'last_verified'>): {
   stateKey: MessageKey;
   guidanceKey: MessageKey;
   showLastVerified: boolean;
} {
   return {
      stateKey: Object.hasOwn(deliveryStateKeys, reminder.state) ? deliveryStateKeys[reminder.state] : 'deliveryRemoteProofUnavailable',
      guidanceKey: Object.hasOwn(deliveryGuidanceKeys, reminder.guidance) ? deliveryGuidanceKeys[reminder.guidance] : 'deliveryGuideInspectProof',
      showLastVerified: Boolean(reminder.last_verified && reminder.state !== 'verified'),
   };
}

interface Check {
   criterion_id: string;
   state: string;
   receipt_id: string;
   source_instance?: string;
   check_row_id?: number;
   attempt?: number;
   product_id?: string;
   dispatch_event_id?: number;
   recorded_at?: number | null;
}

interface Run {
   run_id: string;
   checks: Check[];
   criteria?: { criterion_id: string; description: string }[];
   checks_passed?: boolean;
   checks_failure?: string;
   checks_event_id?: number;
   checks_at?: number;
   product_id: string | null;
   commit: string | null;
   product_source: string;
   product_event_id?: number;
   product_at?: number;
}

interface DispositionEvent {
   event_id: number;
   kind: string;
   at?: number | null;
}

interface LocalFacts {
   task_id: string;
   source_instance?: string;
   run?: Run;
   trace_source_instance?: string;
   offline?: boolean;
   observed_at?: string;
   disposition: { state: string; last_completion?: DispositionEvent; pending_intent?: DispositionEvent };
   delivery_reminders?: RemoteDeliveryReminder[];
   cleanup?: { ingress_id: string; outcome: string; reason?: string; started_at: string; finished_at?: string | null } | null;
}

interface Report {
   source: string;
   ref: string;
   actor?: string;
   at?: string;
   url?: string;
   error?: string;
   provider?: string;
   repository?: string;
   base?: string;
   commit?: string;
   state?: string;
}

export interface StandaloneDelivery {
   local?: LocalFacts;
   reports?: Report[];
}

// An unavailable optional reader (including issue-level denial) must not hide
// the task detail or retain a report from an earlier authorized read.
async function optionalRead<T>(read: () => Promise<T>, signal: AbortSignal) {
   try {
      return await read();
   } catch (error) {
      if (signal.aborted || error instanceof BoardRequestError && error.status === 401) throw error;
      return undefined;
   }
}

export async function readStandaloneDelivery(data: WorkbenchData, target: Target, run: string | undefined,
   signal: AbortSignal): Promise<StandaloneDelivery> {
   const [local, facts] = await Promise.all([
      optionalRead(() => data.readTaskData<LocalFacts>(target, '/evidence',
         { section: 'standalone_delivery', ...(run && { run_id: run }) }, signal), signal),
      readDeliveryFacts(data, target, signal),
   ]);
   return {
      local: local?.task_id === target.task_id && local.disposition ? {
         ...local,
         run: run && local.run?.run_id === run && Array.isArray(local.run.checks) ? local.run : undefined,
      } : undefined,
      reports: facts?.reports,
   };
}

export async function readDeliveryFacts(data: WorkbenchData, target: Target, signal: AbortSignal) {
   if (target.root_task_id !== target.task_id) return;
   const external = await optionalRead(() => data.readTaskData<{ task_source?: string; task_id: string; reports: Report[]; repair_link?: import('../data/targeted-repair.ts').RepairLink }>(
      target, '/delivery-facts', {}, signal), signal);
   if (external?.task_id === target.task_id && external.task_source === target.task_source && Array.isArray(external.reports)) {
      return external;
   }
}

export function deliveryReportURL(value?: string) {
   if (!value) return undefined;
   try {
      const url = new URL(value);
      if ((url.protocol === 'http:' || url.protocol === 'https:') && !url.username && !url.password) return url.href;
   } catch {
      return undefined;
   }
}
