import { useState } from 'react';
import { ArrowUpRight, Link2 } from 'lucide-react';
import type { Card, RunEvidence, Target, TaskDetail } from '@/board-model';
import { Button } from '@/components/ui/button';
import { PhaseBadge } from '../issue-grid';

export function CardProperties({ card }: { card: Card }) {
   const fields = [
      ['任务', card.task_id], ['根任务', card.root_task_id], ['原始状态', card.raw_status],
      ['运行', card.run_id], ['代次', card.generation], ['产物', card.product_id],
      ['责任方', card.responsible], ['节点', card.node], ['原因码', card.reason_code],
      ['进入阶段', card.phase_since ?? '未知'], ['最近观测', card.last_observed_at ?? '未知'],
   ];

   return (
      <dl className="grid grid-cols-[auto_1fr] gap-x-3 gap-y-2 text-xs">
         <dt className="text-muted-foreground">执行阶段</dt>
         <dd><PhaseBadge phase={card.display_phase} /></dd>
         {fields.map(([label, value]) => value != null && (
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

function Evidence({ run }: { run: RunEvidence }) {
   const sections = [
      { title: '宿主检查', notes: run.checks }, { title: '回执', notes: run.receipts },
      { title: '错误', notes: run.errors }, { title: '脱敏日志片段', notes: run.logs },
      { title: '运行时间线', notes: run.trace },
   ];
   return (
      <div className="space-y-3 text-sm">
         <div className="text-xs text-muted-foreground">
            {[run.status, run.started_at, run.product_id].filter(Boolean).join(' · ')}
         </div>
         <p>Token {run.tokens ?? '未知'}</p>
         {sections.map(({ title, notes }) => (
            <section key={title}>
               <h3 className="font-medium">{title}</h3>
               {notes?.length ? <pre className="whitespace-pre-wrap break-words rounded border p-2 text-xs">{notes.join('\n')}</pre>
                  : <p className="text-xs text-muted-foreground">暂无可用数据</p>}
            </section>
         ))}
      </div>
   );
}

export default function IssueDetails({ detail, target, linkFor }: {
   detail: TaskDetail;
   target: Target;
   linkFor: (target: Target) => string;
}) {
   const { card, dependencies, runs } = detail;
   const runId = target.run_id || card.run_id || runs?.[0]?.id;
   const run = runs?.find(({ id }) => id === runId);
   return (
      <div className="w-full min-h-full flex flex-col lg:flex-row">
         <div className="flex-1 min-w-0">
            <article className="max-w-3xl mx-auto px-4 py-6 sm:px-8 sm:py-10">
               <h2 className="text-3xl font-semibold leading-tight text-balance break-words">{card.title}</h2>
               {detail.description && <p className="mt-4 whitespace-pre-wrap break-words">{detail.description}</p>}
               {card.next_step && <p className="mt-4 text-sm text-muted-foreground">{card.next_step}</p>}
               <section className="mt-8 border-t pt-3">
                  <h2 className="text-sm font-medium mb-2">依赖与交接</h2>
                  {dependencies?.length ? (
                     <ul className="divide-y divide-border">
                        {dependencies.map((edge) => (
                           <li key={JSON.stringify([edge.task_id, edge.expected, edge.criterion_id])} className="py-2 text-sm">
                              <a className="inline-flex items-center gap-1 underline underline-offset-2"
                                 href={linkFor({ root_task_id: card.root_task_id, task_id: edge.task_id })}>
                                 {edge.title || edge.task_id}<ArrowUpRight className="size-3.5" />
                              </a>
                              <p className="text-muted-foreground">计划输入 {edge.expected ?? '未声明产物'} {edge.criterion_id}</p>
                              <p className="text-muted-foreground">实际交接 {edge.product_id ?? '暂无产物'} {edge.receipt}</p>
                              {edge.waiting && <p className="text-amber-600 dark:text-amber-400">等待前置交付</p>}
                           </li>
                        ))}
                     </ul>
                  ) : <p className="text-xs text-muted-foreground">暂无依赖交接记录</p>}
               </section>
               <section className="mt-8 border-t pt-3">
                  <h2 className="text-sm font-medium mb-2">运行证据</h2>
                  {!!runs?.length && (
                     <nav aria-label="选择运行" className="mb-3 flex flex-wrap gap-1.5">
                        {runs.map(({ id }) => (
                           <Button key={id} asChild size="xs" variant={id === runId ? 'secondary' : 'outline'}>
                              <a href={linkFor({ ...target, run_id: id })} aria-current={id === runId ? 'page' : undefined}>{id}</a>
                           </Button>
                        ))}
                     </nav>
                  )}
                  {run ? <Evidence run={run} /> : <p className="text-xs text-muted-foreground">暂无所选运行的证据</p>}
               </section>
            </article>
         </div>
         <aside aria-label="任务属性" className="lg:w-80 shrink-0 border-t lg:border-l lg:border-t-0 bg-container px-5 py-6">
            <div className="mb-4"><CopyLink key={runId} href={linkFor({ ...target, run_id: runId })} /></div>
            <CardProperties card={card} />
         </aside>
      </div>
   );
}
