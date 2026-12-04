import { useState } from 'react';
import { ArrowUpRight, Link2 } from 'lucide-react';
import { gapText, hostCheckProgress, type Card, type Target } from '@/board-model';
import { responsibleLabel, type WorkbenchData } from '@/board-data';
import type { TaskDetail } from '@/task-data';
import { RunEvidence, timeLabel } from './run-evidence';
import { Button } from '@/components/ui/button';
import { PhaseBadge } from '../issue-grid';
import { Assignment, ParentAssignments } from './assignment';
import { PlannedHandoffs } from './preflight';
import { EffectiveUsage } from './usage-details';

export function CardProperties({ card }: { card: Card }) {
   const review = { not_applicable: '不适用', pending: '待完成', passed: '已通过', unknown: '未知' };
   const host = hostCheckProgress(card);
   const fields = [
      ['任务', card.task_id], ['根任务', card.root_task_id], ['原始状态', card.raw_status],
      ['运行', card.run_id], ['代次', card.generation], ['产物', card.product_id],
      ['责任方', card.responsible && responsibleLabel(card.responsible)], ['任务节点', card.node],
      ['已接单节点', host?.assignee], ['最近进展', host && [host.lastProgress, host.progressAt && timeLabel(host.progressAt)].filter(Boolean).join(' · ')],
      ['独立宿主回执', host?.hostReceipt], ['宿主待通过项', host?.failedCriteria], ['缺少证据', host?.missing],
      ['审阅', card.review && (review[card.review as keyof typeof review] ?? card.review)],
      ['阶段原因', card.reason], ['原始原因', card.raw_reason], ['活动', card.activity],
      ['执行器', card.active_worker == null ? '未知' : card.active_worker ? '活跃' : '未活跃'],
      ['进入阶段', timeLabel(card.phase_since)], ['最近观测', timeLabel(card.last_observed_at)],
   ];

   return (
      <dl className="grid grid-cols-[auto_1fr] gap-x-3 gap-y-2 text-xs">
         <dt className="text-muted-foreground">执行阶段</dt>
         <dd><PhaseBadge phase={card.display_phase} detail={host?.phase} /></dd>
         {fields.map(([label, value]) => value != null && value !== '' && (
            <div key={label} className="contents">
               <dt className="text-muted-foreground">{label}</dt>
               <dd className="break-all">{value}</dd>
            </div>
         ))}
      </dl>
   );
}

export function CopyLink({ href }: { href: string }) {
   const [manualLink, setManualLink] = useState('');
   const [copied, setCopied] = useState(false);
   return (
      <div className="flex items-center gap-2 flex-wrap">
         <Button variant="outline" size="xs" onClick={async () => {
            const absolute = new URL(href, window.location.origin).href;
            try {
               await navigator.clipboard.writeText(absolute);
               setCopied(true);
               setManualLink('');
            } catch {
               setCopied(false);
               setManualLink(absolute);
            }
         }}>
            <Link2 className="size-4" />复制链接
         </Button>
         {copied && <span role="status" className="text-xs text-muted-foreground">链接已复制</span>}
         {manualLink && (
            <input aria-label="任务链接" className="w-full rounded border px-2 py-1 text-xs"
               readOnly value={manualLink} onFocus={(event) => event.target.select()} />
         )}
      </div>
   );
}

export function Handoffs({ detail, linkFor }: { detail: TaskDetail; linkFor: (target: Target) => string }) {
   const { card, dependencies, inputDigest, selectedRun, executionHandoff, timeline } = detail;
   const dispatch = timeline?.events?.find(({ id }) => id === executionHandoff?.dispatch_event_id);
   const historical = Boolean(selectedRun && selectedRun !== card.run_id);
   return (
      <section className="space-y-2">
         <h3 className="font-medium">依赖与交接</h3>
         <PlannedHandoffs rows={card.planned_handoffs ?? []} outputs={card.deliverables} />
         {historical && <p className="text-xs text-muted-foreground">以下计划和等待状态来自当前任务快照。所选历史运行的交接产物不可用。</p>}
         {card.reconciliation?.reason && <p className="text-xs">对账原因 {card.reconciliation.reason}</p>}
         {dependencies.length ? <ul className="divide-y">
            {dependencies.map((edge) => (
               <li key={edge.upstream_task_id || edge.upstream_key} className="py-2 text-xs space-y-1 break-all">
                  {edge.upstream_task_id ? (
                     <a className="inline-flex items-center gap-1 underline underline-offset-2"
                        href={linkFor({
                           root_task_id: card.root_task_id, task_id: edge.upstream_task_id,
                           run_id: edge.pin?.run_id,
                        })}>
                        {edge.upstream_key || edge.upstream_task_id}<ArrowUpRight className="size-3.5" />
                     </a>
                  ) : edge.upstream_key}
                  <p>计划前置 {[edge.expected_product, edge.criterion_id].filter(Boolean).join(' · ')}</p>
                  {edge.product?.product_id && <p>上游已登记 {edge.product.product_id} · {edge.product.run_id} · 代次 {edge.product.generation ?? '未知'}</p>}
                  <p>{edge.pin ? '下游输入已纳入 ' + edge.pin.product_id + ' · ' + edge.pin.run_id + ' · 代次 ' + edge.pin.generation : '下游交接证据不可用'}</p>
                  {edge.pin?.commit && <p>提交 {edge.pin.commit}</p>}
                  {edge.waiting && <p className="text-amber-700 dark:text-amber-400">等待前置交付 {edge.reason}</p>}
               </li>
            ))}
         </ul> : <p className="text-xs text-muted-foreground">暂无可见的依赖交接记录</p>}
         {inputDigest && <p className="break-all text-xs">下游输入 SHA-256 {inputDigest}</p>}
         {executionHandoff?.dispatch_event_id && <p className="text-xs">
            执行交接 · 输入修订 {executionHandoff.selected_revision} · Trace #{executionHandoff.dispatch_event_id}
            {dispatch && ' · ' + timeLabel(dispatch.created_at) + ' · ' + timeline?.source}
         </p>}
      </section>
   );
}

export function DetailNotices({ detail, preview }: { detail: TaskDetail; preview?: boolean }) {
   return <>
      {!!detail.unavailable.length && <p role="status" className="text-xs">不可用 {detail.unavailable.join('、')}</p>}
      {!!detail.card.missing_sources?.length && <ul className="text-xs break-all text-muted-foreground" aria-label="观测缺口">
         {detail.card.missing_sources.map((gap, index) => <li key={index}>{gapText(gap)}</li>)}
      </ul>}
      {preview && !!detail.questions?.length && <section className="space-y-2">
         <h3 className="text-sm font-medium">当前问题</h3>
         {detail.questions.map(({ id, text }) => <p key={id} className="whitespace-pre-wrap break-words text-sm">{text}</p>)}
      </section>}
   </>;
}

export default function IssueDetails({ detail, data, target, linkFor, onDenied, actions, refresh }: {
   detail: TaskDetail;
   data: WorkbenchData;
   target: Target;
   linkFor: (target: Target) => string;
   onDenied: (error: unknown) => void;
   actions: boolean;
   refresh: () => void;
}) {
   const { card, selectedRun } = detail;
   return (
      <div className="w-full min-h-full flex flex-col lg:flex-row">
         <article className="flex-1 min-w-0 max-w-3xl mx-auto px-4 py-6 space-y-6 sm:px-8 sm:py-10">
            <h2 className="text-3xl font-semibold leading-tight text-balance break-words">{card.title}</h2>
            {card.next_step && <p className="text-sm text-muted-foreground">{card.next_step}</p>}
            <DetailNotices detail={detail} />
            {detail.parentLane && <ParentAssignments lane={detail.parentLane} data={data} linkFor={linkFor}
               actions={actions} refresh={refresh} onDenied={onDenied} />}
            <Assignment card={card} data={data} progress={detail.inputProgress} selectedRevision={detail.executionHandoff?.selected_revision}
               actions={actions && (!selectedRun || selectedRun === card.run_id)} refresh={refresh} onDenied={onDenied} />
            {card.kind !== 'parent' && <>
               <Handoffs detail={detail} linkFor={linkFor} />
               <section aria-label="运行证据" className="border-t pt-3 text-sm">
                  {selectedRun ? <RunEvidence detail={detail} data={data} target={target} linkFor={linkFor} onDenied={onDenied} />
                     : <EffectiveUsage data={data} target={target} onDenied={onDenied} />}
               </section>
            </>}
         </article>
         <aside aria-label="任务属性" className="lg:w-80 shrink-0 border-t lg:border-l lg:border-t-0 bg-container px-5 py-6">
            <div className="mb-4"><CopyLink key={selectedRun} href={linkFor({ ...target, run_id: selectedRun })} /></div>
            <h3 className="mb-2 text-xs font-medium">当前任务快照</h3>
            <CardProperties card={card} />
         </aside>
      </div>
   );
}
