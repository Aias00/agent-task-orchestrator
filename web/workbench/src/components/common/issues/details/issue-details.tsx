import { useState } from 'react';
import { ArrowUpRight, Link2 } from 'lucide-react';
import { gapText, type Target } from '@/board-model';
import type { WorkbenchData } from '@/board-data';
import type { TaskDetail } from '@/task-data';
import { RunEvidence } from './run-evidence';
import { timeLabel } from './activity-feed';
import { Button } from '@/components/ui/button';
import { ContentBlocks } from './content-blocks';
import { IssuePropertiesPanel } from './issue-properties-panel';
import { Assignment, ParentAssignments } from './assignment';
import { PlannedHandoffs } from './preflight';
import { EffectiveUsage } from './usage-details';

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

export default function IssueDetails({ detail, data, target, linkFor, onDenied, actions, refresh, originalTaskHref, status, children }: {
   detail?: TaskDetail;
   data?: WorkbenchData;
   target: Target;
   linkFor: (target: Target) => string;
   onDenied: (error: unknown) => void;
   actions: boolean;
   refresh: () => void;
   originalTaskHref?: string;
   status?: React.ReactNode;
   children?: React.ReactNode;
}) {
   const card = detail?.card;
   const selectedRun = detail?.selectedRun;

   return (
      <div className="flex h-full w-full flex-col overflow-y-auto lg:flex-row lg:overflow-hidden">
         <article aria-label="任务详情正文" className="min-w-0 lg:h-full lg:flex-1 lg:overflow-y-auto">
            <div className="mx-auto max-w-3xl px-4 py-6 sm:px-8 sm:py-10">
               {card && <h1 className="break-words text-3xl font-semibold leading-tight text-balance">{card.title}</h1>}
               {card?.next_step && <div className="mt-6">
                  <ContentBlocks blocks={[{ type: 'paragraph', text: card.next_step }]} />
               </div>}
               {originalTaskHref && <div className="mt-6 flex items-center gap-3 text-muted-foreground">
                  <Button size="xs" variant="outline" asChild>
                     <a href={originalTaskHref}><ArrowUpRight aria-hidden="true" />查看原任务页</a>
                  </Button>
               </div>}
               {status}
               {detail && <div className="mt-6"><DetailNotices detail={detail} /></div>}
               {children}
               {detail && card && data && <>
                  {detail.parentLane && <div className="mt-8">
                     <ParentAssignments lane={detail.parentLane} data={data} linkFor={linkFor}
                        actions={actions} refresh={refresh} onDenied={onDenied} />
                  </div>}
                  <div className="mt-8">
                     <Assignment card={card} data={data} progress={detail.inputProgress} selectedRevision={detail.executionHandoff?.selected_revision}
                        actions={actions && (!selectedRun || selectedRun === card.run_id)} refresh={refresh} onDenied={onDenied} />
                  </div>
                  {card.kind !== 'parent' && <>
                     <div className="mt-8"><Handoffs detail={detail} linkFor={linkFor} /></div>
                     <section aria-label="运行证据" className="mt-8 border-t border-border/60 pt-4 text-sm">
                        {selectedRun ? <RunEvidence key={selectedRun} run={selectedRun} detail={detail} data={data}
                           target={target} linkFor={linkFor} onDenied={onDenied} />
                           : <EffectiveUsage data={data} target={target} onDenied={onDenied} />}
                     </section>
                  </>}
               </>}
            </div>
         </article>
         {card && <aside aria-label="任务属性" className="shrink-0 border-t bg-container px-5 py-6 lg:h-full lg:w-80 lg:overflow-y-auto lg:border-t-0 lg:border-l">
            <IssuePropertiesPanel card={card} parentHref={linkFor({ root_task_id: card.root_task_id, task_id: card.root_task_id })}>
               <CopyLink key={selectedRun} href={linkFor({ ...target, run_id: selectedRun })} />
            </IssuePropertiesPanel>
         </aside>}
      </div>
   );
}
