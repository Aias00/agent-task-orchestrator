import { isAccessDenied, type WorkbenchData } from './board-data.ts';
import type { Target } from '../model/board-model.ts';

interface ActivityEvent {
   cursor: string;
   actor: 'worker' | 'reviewer' | 'host_check' | 'orchestrator';
   ts: string;
   summary: string;
}
export interface ActivityPage {
   summary: {
      run_id?: string;
      status: string;
      current_action: string;
      idle_seconds: number | null;
      review_trend: { round: number; verdict: string; finding_count: number }[];
   };
   events: ActivityEvent[];
   next_cursor: string;
   has_more: boolean;
}

export function trackActivity(data: WorkbenchData, target: Target, render: (page: ActivityPage) => void,
   unavailable: (denied: boolean) => void) {
   const controller = new AbortController();
   let source: EventSource | undefined;
   let timer: ReturnType<typeof setTimeout> | undefined;
   let cursor = '';
   let run: string | undefined;
   let history: ActivityEvent[] = [];
   function apply(page: ActivityPage) {
      if (!Array.isArray(page.events) || !Array.isArray(page.summary?.review_trend)) throw new Error('Invalid activity page');
      if (run !== page.summary.run_id) { history = []; cursor = ''; }
      run = page.summary.run_id;
      history = history.concat(page.events.filter(event => event.cursor > cursor)).slice(-150);
      cursor = page.next_cursor || cursor;
      render({ ...page, events: history });
      return !page.has_more && ['completed', 'failed', 'blocked', 'stopped'].includes(page.summary.status);
   }
   let consecutiveErrors = 0;
   let consecutivePages = 0;
   async function poll() {
      let delay = 1500;
      try {
         const page = await data.readActivity(target, cursor, controller.signal);
         if (controller.signal.aborted || apply(page)) return;
         consecutiveErrors = 0;
         if (page.has_more) {
            consecutivePages += 1;
            delay = consecutivePages <= 5 ? 0 : 250;
         } else {
            consecutivePages = 0;
         }
      } catch (error) {
         if (controller.signal.aborted) return;
         const denied = isAccessDenied(error);
         unavailable(denied);
         if (denied) return;
         consecutivePages = 0;
         consecutiveErrors = Math.min(consecutiveErrors + 1, 4);
         delay = Math.min(15_000, 1500 * (2 ** (consecutiveErrors - 1)));
      }
      timer = setTimeout(poll, delay);
   }
   function fallback() {
      if (!source) return;
      source.close(); source = undefined;
      void poll();
   }
   try {
      source = new EventSource(data.activityStream(target));
      source.addEventListener('activity', (event: MessageEvent<string>) => {
         if (!source || controller.signal.aborted) return;
         try { if (apply(JSON.parse(event.data))) { source.close(); source = undefined; } }
         catch { fallback(); }
      });
      source.onerror = fallback;
   } catch { void poll(); }
   return () => { controller.abort(); source?.close(); clearTimeout(timer); };
}
