import { CircleDot, ClipboardCheck, Play, Send } from 'lucide-react';
import type { Timeline, TraceEvent } from '@/task-data';

export function timeLabel(value?: number | string | null) {
   if (value == null) return '未知';
   const date = new Date(typeof value === 'number' ? value * 1000 : value);
   return Number.isNaN(date.getTime()) ? '未知' : date.toLocaleString();
}

function EventRow({ event }: { event: TraceEvent }) {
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
            <span className="ml-1.5 inline-block text-xs">· <time dateTime={Number.isNaN(date.getTime()) ? undefined : date.toISOString()}>{timeLabel(event.created_at)}</time></span>
         </span>
      </li>
   );
}

export function ActivityFeed({ timeline, events, children }: {
   timeline?: Timeline; events: TraceEvent[]; children?: React.ReactNode;
}) {
   const lifecycle = timeline?.lifecycle;
   return (
      <section className="mt-10">
         <div className="mb-2 flex flex-wrap items-center justify-between gap-2">
            <h2 className="text-base font-semibold">运行时间线与 Trace</h2>
            {children}
         </div>
         {timeline?.source && <p className="break-words text-xs text-muted-foreground">来源 {[timeline.source, timeline.source_instance].filter(Boolean).join(' · ')}</p>}
         {timeline?.gap && <p role="status" className="text-xs">观测缺口 {timeline.gap.reason} · {timeLabel(timeline.gap.last_observed_at)}</p>}
         {lifecycle && <p className="text-xs text-muted-foreground">
            派发 #{lifecycle.dispatch?.event_id ?? '未知'} · 启动 #{lifecycle.started?.event_id ?? '未知'}
            {lifecycle.terminal && ' · ' + lifecycle.terminal.outcome + ' · ' + timeLabel(lifecycle.terminal.settled_at)}
         </p>}
         {!!lifecycle?.gaps?.length && <p className="text-xs">未观测 {lifecycle.gaps.join('、')}</p>}
         {events.length ? <ol className="mt-2 flex flex-col">
            {events.map((event) => <EventRow key={event.evidence_ref.source_instance + ':' + event.id}
               event={event} />)}
         </ol> : <p className="mt-2 text-xs text-muted-foreground">暂无运行事件</p>}
      </section>
   );
}
