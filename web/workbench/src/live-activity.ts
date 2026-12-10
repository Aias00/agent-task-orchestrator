import { isAccessDenied, type WorkbenchData } from './board-data.ts';
import type { Target } from './board-model.ts';

export interface ActivityEvent {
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
   async function poll() {
      let delay = 1500;
      try {
         const page = await data.readActivity(target, cursor, controller.signal);
         if (controller.signal.aborted || apply(page)) return;
         if (page.has_more) delay = 0;
      } catch (error) {
         if (controller.signal.aborted) return;
         const denied = isAccessDenied(error);
         unavailable(denied);
         if (denied) return;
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
