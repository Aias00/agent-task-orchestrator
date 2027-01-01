import type { MessageKey } from '../i18n/locale.ts';

export interface DiagnosticFact {
   state?: string;
   source?: string;
   observed_at?: string;
   expires_at?: string;
   next_step?: string;
}

interface WorkerCandidate {
   source?: string;
   state?: string;
   reason?: string;
   layout_version?: string;
}

export interface WorkerDiagnostic {
   provider?: string;
   protocol?: string;
   declared?: boolean;
   pinned?: boolean;
   selection?: string;
   selection_reason?: string;
   selected_version?: string;
   selected_version_source?: string;
   measured_version?: string;
   minimum_version?: string;
   required_version?: string;
   minimum_node_version?: string;
   measured_node_version?: string;
   candidates?: WorkerCandidate[];
   candidates_truncated?: boolean;
   installation?: DiagnosticFact;
   preflight?: DiagnosticFact;
   cli_login?: DiagnosticFact;
   model?: DiagnosticFact;
   quota?: DiagnosticFact;
   sandbox?: { mode?: string; fact?: DiagnosticFact }[];
}

export interface NodeInventory {
   nodes?: {
      node_id: string;
      node_ref?: string;
      repositories?: string[] | null;
      current?: boolean;
      ready?: boolean;
      heartbeat_at?: number;
      observed_at?: number;
      worker_diagnostics?: {
         workers?: WorkerDiagnostic[];
         repositories?: { alias: string; access?: DiagnosticFact }[];
         worktree_storage?: DiagnosticFact;
         run_receipts?: (Pick<WorkerDiagnostic, 'provider' | 'protocol' | 'measured_version'> & {
            kind?: string;
            fact?: DiagnosticFact;
            event_id?: number;
            task_id?: string;
            run_id?: string;
         })[];
      };
   }[];
}

export interface WorkerActivityFact {
   attempt: number;
   dispatch_id: number;
   transport: string;
   phase: string;
   tool?: string;
   call?: string;
   native_children?: string[];
}

interface WorkerActivityEvent {
   event_id: number;
   at: string;
   fact: WorkerActivityFact;
}

export interface WorkerActivityObservation {
   sampled_at?: number;
   current?: boolean;
   worker_activity?: {
      run_id: string;
      attempt?: number;
      state?: string;
      basis?: string;
      coverage?: string;
      pending_tools?: number;
      waiting_for?: string;
      reason?: string;
      next_step?: string;
      recent?: WorkerActivityEvent;
      waiting?: WorkerActivityEvent;
   };
}

interface InputReceipt {
   stage: string;
   event_id: number;
   run_id: string;
   generation?: number | null;
   revision: number;
   at?: string;
   product_id?: string;
   attempt?: number;
   dispatch_event_id?: number;
   recipient?: string;
   rejection?: string;
}

export interface InputReceiptSurface {
   task?: {
      task_id: string;
      run_id?: string | null;
      generation?: number | null;
      inputs?: {
         stored_revision?: number;
         coverage?: { product_id: string; run_id: string; generation?: number | null; revision: number; recorded_at?: string } | null;
      };
   };
   details?: {
      input_receipts?: InputReceipt[];
      next_cursor?: number;
      history_unavailable?: string;
   };
}

export function positiveInt(value: unknown): value is number {
   return typeof value === 'number' && Number.isSafeInteger(value) && value > 0;
}

export function workerVersion(value: unknown) {
   return typeof value === 'string' && value.length <= 48 &&
      /^(?:\d+\.\d+\.\d+(?:-(?:alpha|beta|rc|dev|preview|nightly)(?:[.-]\d+)*)?|\d{4}\.\d{1,2}\.\d{1,2}-[0-9a-fA-F]{6,16})$/.test(value)
      ? value : undefined;
}

export function evidenceTime(value: unknown) {
   if (typeof value === 'number' && Number.isFinite(value) && value > 0) return value;
   if (typeof value === 'string' && /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?(?:Z|[+-]\d{2}:\d{2})$/.test(value) &&
      Number.isFinite(Date.parse(value))) return value;
}

export function activityToken(value: unknown): value is string {
   return typeof value === 'string' && /^[a-f0-9]{32}$/.test(value);
}

export function evidenceInt(value: unknown): number | undefined {
   return positiveInt(value) ? value : undefined;
}

// Unknown wire codes are not display strings.
export function evidenceLabel(values: Record<string, MessageKey>, code: unknown): MessageKey | undefined {
   return typeof code === 'string' && Object.hasOwn(values, code) ? values[code] : undefined;
}

export const diagnosticStates: Record<string, MessageKey> = {
   passed: 'workerPassed', failed: 'workerFailed', unsupported: 'workerUnsupported', not_checked: 'workerNotChecked',
   expired: 'workerExpired', selected: 'workerSelected', unverified: 'workerUnverified', rejected: 'workerRejected',
   unavailable: 'workerUnavailable', eligible: 'workerEligible',
};

export const diagnosticSources: Record<string, MessageKey> = {
   discovery: 'sourceDiscovery', worker_preflight: 'sourcePreflight', sandbox_probe: 'sourceSandbox',
   configuration: 'sourceConfig', local_repository: 'workerRepoAccess', worktree_storage: 'workerStorageAccess',
   worker_failure_receipt: 'sourceFailure', worker_runtime_receipt: 'sourceRuntime',
   path: 'sourcePath', configured: 'sourceConfig', environment_override: 'sourceOverride', legacy_override: 'sourceLegacyOverride',
   managed: 'sourceManaged', user_bin: 'sourceUserBin', codex_current: 'sourceCodexCurrent', codex_releases: 'sourceCodexReleases',
   cursor_versions: 'sourceCursorVersions', claude_versions: 'sourceClaudeVersions', npm_prefix: 'sourceNpmPrefix',
   user_npm_bin: 'sourceUserNpm', layout: 'sourceLayout', cli_version: 'sourceCliVersion',
};

const diagnosticSteps: Record<string, MessageKey> = {
   inspect_evidence: 'inspectWorkerEvidence', check_installation: 'checkWorkerInstall', check_override: 'checkWorkerOverride',
   inspect_probe: 'inspectWorkerProbe', verify_cli_login: 'verifyWorkerLogin', verify_model: 'verifyWorkerModel',
   check_quota: 'checkWorkerQuota', check_sandbox: 'checkWorkerSandbox', check_repository: 'checkWorkerRepo', check_storage: 'checkWorkerStorage',
};

export function evaluateDiagnosticFact(
   fact?: DiagnosticFact,
   options: { stale?: boolean; nowMs?: number } = {},
): { stateKey: MessageKey; nextStepKey?: MessageKey } {
   const nowMs = options.nowMs ?? Date.now();
   const stale = options.stale ?? false;
   const observed = evidenceTime(fact?.observed_at);
   const expires = evidenceTime(fact?.expires_at);
   const validSource = evidenceLabel(diagnosticSources, fact?.source);
   if ((fact?.state === 'passed' || fact?.state === 'failed') && (!observed || !expires || !validSource)) {
      return { stateKey: 'unknown', nextStepKey: 'inspectWorkerEvidence' };
   }
   if (typeof expires === 'string' && Date.parse(expires) <= nowMs || stale && observed) {
      return { stateKey: 'workerExpired', nextStepKey: 'inspectWorkerEvidence' };
   }
   const stateKey = evidenceLabel(diagnosticStates, fact?.state) ?? 'unknown';
   const nextStepKey = fact?.next_step === 'none' ? undefined : evidenceLabel(diagnosticSteps, fact?.next_step);
   return { stateKey, nextStepKey };
}

interface PreflightTarget {
   topology?: string;
   node_id?: string;
   service_identity?: string;
   snapshot_current?: boolean;
   snapshot_ready?: boolean;
   repository?: string;
   base_commit?: string;
   workspace?: boolean;
}

interface PreflightReceiptRef {
   kind?: string;
   fact?: DiagnosticFact;
   task_id?: string;
   run_id?: string;
   event_id?: number;
}

export interface PreflightAgentCheck {
   role?: string;
   member?: string;
   provider?: string;
   protocol?: string;
   sandbox_mode?: string;
   selection?: string;
   selection_reason?: string;
   selected_version?: string;
   installation?: DiagnosticFact;
   preflight?: DiagnosticFact;
   sandbox?: DiagnosticFact;
   cli_login?: DiagnosticFact;
   model?: DiagnosticFact;
   quota?: DiagnosticFact;
   failure_receipts?: PreflightReceiptRef[];
}

interface PreflightToolDependency {
   tool: string;
   fact?: DiagnosticFact;
}

interface PreflightRepositoryCheck {
   access?: DiagnosticFact;
   baseline?: DiagnosticFact;
   worktree_storage?: DiagnosticFact;
   check_tools?: PreflightToolDependency[];
}

interface PreflightSiteSummary {
   target?: PreflightTarget;
   workers?: PreflightAgentCheck[];
   reviewers?: PreflightAgentCheck[];
   repository?: PreflightRepositoryCheck;
}

export interface PreflightSummary {
   target?: PreflightTarget;
   workers?: PreflightAgentCheck[];
   reviewers?: PreflightAgentCheck[];
   repository?: PreflightRepositoryCheck;
   sites?: PreflightSiteSummary[];
}
