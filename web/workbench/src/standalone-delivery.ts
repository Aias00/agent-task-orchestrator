import { BoardRequestError, type WorkbenchData } from './board-data.ts';
import type { Target } from './board-model.ts';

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

export interface DispositionEvent {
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
   const [local, external] = await Promise.all([
      optionalRead(() => data.readTaskData<LocalFacts>(target, '/evidence',
         { section: 'standalone_delivery', ...(run && { run_id: run }) }, signal), signal),
      optionalRead(() => data.readTaskData<{ task_id: string; reports: Report[] }>(target, '/delivery-facts', {}, signal), signal),
   ]);
   return {
      local: local?.task_id === target.task_id && local.disposition ? {
         ...local,
         run: run && local.run?.run_id === run && Array.isArray(local.run.checks) ? local.run : undefined,
      } : undefined,
      reports: external?.task_id === target.task_id && Array.isArray(external.reports) ? external.reports : undefined,
   };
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
