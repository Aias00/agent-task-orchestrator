import type { MessageKey } from './locale.ts';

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

export interface WorkerActivityEvent {
   event_id: number;
   at: string;
   fact: WorkerActivityFact;
}

export interface WorkerActivityObservation {
   sampled_at?: number;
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

export interface InputReceipt {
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
