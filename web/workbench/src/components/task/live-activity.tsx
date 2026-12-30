import { useEffect, useRef, useState } from 'react';
import type { WorkbenchData } from '@/data/board-data';
import { trackActivity, type ActivityPage } from '@/data/live-activity';
import { useLocale } from '@/i18n/locale-provider';
import type { Target } from '@/model/board-model';

export function LiveActivity({ data, target, onMissing }: { data: WorkbenchData; target: Target; onMissing?: () => void }) {
   const { t, formatTime } = useLocale();
   const [page, setPage] = useState<ActivityPage>();
   const [error, setError] = useState(false);
   const list = useRef<HTMLOListElement>(null);
   const follow = useRef(true);
   const { task_source, root_task_id, task_id } = target;
   useEffect(() => trackActivity(data, { task_source, root_task_id, task_id }, next => {
      setPage(next); setError(false);
   }, denied => { setError(true); if (denied) setPage(undefined); }, onMissing), [data, task_source, root_task_id, task_id, onMissing]);
   useEffect(() => { if (follow.current && list.current) list.current.scrollTop = list.current.scrollHeight; }, [page]);
   const bound = target.run_id && page?.summary.run_id !== target.run_id ? undefined : page;
   const summary = bound?.summary;
   const idle = summary?.idle_seconds;
   const live = summary && !['completed', 'blocked', 'failed', 'stopped'].includes(summary.status);
   const actors = { worker: 'worker', reviewer: 'reviewer', host_check: 'activityCheck', orchestrator: 'activityOrchestrator' } as const;
   function verdict(value: string) {
      if (value === 'approve') return t('activityApproved');
      if (value === 'request_changes') return t('activityChanges');
      return value;
   }
   return <details open className="mt-6 rounded-lg border border-border/70 bg-container/40 px-4 py-3 text-sm">
      <summary className="cursor-pointer font-medium">{t('liveActivity')}</summary>
      {error && <p role="status">{t('activityUnavailable')}</p>}
      {summary?.current_action && <p className="mt-2 break-words">{summary.current_action}</p>}
      {live && idle != null && <p className="mt-1 flex items-center gap-2 text-xs text-muted-foreground">
         <span className={idle > 60 ? 'size-2 rounded-full bg-amber-500' : 'size-2 rounded-full bg-emerald-500'} />
         {t(idle > 60 ? 'activityQuiet' : 'activityActive', { seconds: String(idle) })}
      </p>}
      {!!summary?.review_trend.length && <p className="my-2 text-xs">{t('activityReview')} · {summary.review_trend.map(r =>
         'R' + r.round + ' (' + r.finding_count + ', ' + verdict(r.verdict) + ')').join(' → ')}</p>}
      <ol ref={list} aria-label={t('activityEvents')} className="mt-2 max-h-64 overflow-y-auto divide-y text-xs"
         onScroll={e => { const n = e.currentTarget; follow.current = n.scrollHeight - n.scrollTop - n.clientHeight < 24; }}>
         {bound?.events.map(e => <li key={e.cursor} className="flex flex-wrap gap-x-2 py-1">
            <time className="tabular-nums text-muted-foreground" dateTime={e.ts}>{formatTime(e.ts)}</time>
            <span className="rounded bg-muted px-1.5 py-0.5 text-[11px] font-medium text-foreground/80">{t(actors[e.actor])}</span><span className="break-all">{e.summary}</span>
         </li>)}
      </ol>
      {!error && !bound?.events.length && <p className="text-xs text-muted-foreground">{t('activityWaiting')}</p>}
   </details>;
}
