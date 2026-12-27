import { executionStatus } from '@/model/execution-labels';
import { useLocale } from '@/i18n/locale-provider';
import { CircleDot, ClipboardCheck, Play, Send } from 'lucide-react';
import type { Timeline, TraceEvent } from '@/data/task-data';
import { WorkerEvent } from './worker-activity';

function EventRow({ event }: { event: TraceEvent }) {
   const { formatTime } = useLocale();
   const Icon = event.kind === 'worker_dispatch_open' ? Send
      : event.kind === 'worker_started' ? Play
      : event.kind.startsWith('check') ? ClipboardCheck : CircleDot;
   const date = new Date(event.created_at * 1000);
   return (
      <li className="flex items-start gap-2.5 py-1.5 text-sm text-muted-foreground">
         <span className="flex size-5 shrink-0 items-center justify-center rounded-full bg-accent">
            <Icon aria-hidden="true" className="size-3.5" />
         </span>
         <span className="min-w-0 break-words">
            {event.evidence_ref.source_instance && <span className="font-medium text-foreground/90">{event.evidence_ref.source_instance} </span>}
            {event.kind} · Trace #{event.evidence_ref.event_id}
            <span className="ml-1.5 inline-block text-xs">· <time dateTime={Number.isNaN(date.getTime()) ? undefined : date.toISOString()}>{formatTime(event.created_at)}</time></span>
            {event.kind === 'worker_protocol_activity' && event.id === event.evidence_ref.event_id &&
               <WorkerEvent fact={event.worker_activity} event={event.id} references={false} />}
         </span>
      </li>
   );
}

export function ActivityFeed({ timeline, events, children }: {
   timeline?: Timeline; events: TraceEvent[]; children?: React.ReactNode;
}) {
   const { t, formatTime, formatList } = useLocale();
   const lifecycle = timeline?.lifecycle;
   return (
      <section className="mt-10">
         <div className="mb-2 flex flex-wrap items-center justify-between gap-2">
            <h2 className="text-base font-semibold">{t('timelineTitle')}</h2>
            {children}
         </div>
         {timeline?.source && <p className="break-words text-xs text-muted-foreground">{t('sourceSummary', { source: [timeline.source, timeline.source_instance].filter(Boolean).join(' · ') })}</p>}
         {timeline?.gap && <p role="status" className="text-xs">{t('timelineGap', { reason: timeline.gap.reason, observed: formatTime(timeline.gap.last_observed_at) })}</p>}
         {lifecycle && <p className="text-xs text-muted-foreground">
            {t('lifecycleSummary', {
               dispatch: lifecycle.dispatch ? String(lifecycle.dispatch.event_id) : t('unknown'),
               started: lifecycle.started ? String(lifecycle.started.event_id) : t('unknown'),
               terminal: lifecycle.terminal && ' · ' + executionStatus(lifecycle.terminal.outcome, t)
                  + ' · ' + formatTime(lifecycle.terminal.settled_at),
            })}
         </p>}
         {!!lifecycle?.gaps?.length && <p className="text-xs">{t('unobservedSummary', { gaps: formatList(lifecycle.gaps) })}</p>}
         {events.length ? <ol className="mt-2 flex flex-col">
            {events.map((event) => <EventRow key={event.evidence_ref.source_instance + ':' + event.id}
               event={event} />)}
         </ol> : <p className="mt-2 text-xs text-muted-foreground">{t('noRunEvents')}</p>}
      </section>
   );
}
