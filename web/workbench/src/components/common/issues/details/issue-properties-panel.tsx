import { Box } from 'lucide-react';
import { responsibleLabel } from '@/board-data';
import { hostCheckProgress, type Card } from '@/board-model';
import { PhaseBadge } from '../issue-grid';
import { timeLabel } from './activity-feed';

function Section({ title, children }: { title: string; children: React.ReactNode }) {
   return (
      <section>
         <h3 className="mb-2 text-xs font-medium text-muted-foreground">{title}</h3>
         {children}
      </section>
   );
}

export function CardProperties({ card, parentHref }: { card: Card; parentHref?: string }) {
   const review = { not_applicable: '不适用', pending: '待完成', passed: '已通过', unknown: '未知' };
   const host = hostCheckProgress(card);
   const fields = [
      ['责任方', card.responsible && responsibleLabel(card.responsible)], ['任务节点', card.node],
      ['任务', card.task_id], ['原始状态', card.raw_status],
      ['运行', card.run_id], ['代次', card.generation], ['产物', card.product_id],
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
         {card.root_task_id !== card.task_id && <>
            <dt className="text-muted-foreground">根任务</dt>
            <dd className="break-all">
               {parentHref ? <a href={parentHref} className="underline underline-offset-2">{card.root_task_id}</a> : card.root_task_id}
            </dd>
         </>}
         {fields.map(([label, value]) => value != null && value !== '' && (
            <div key={label} className="contents">
               <dt className="text-muted-foreground">{label}</dt>
               <dd className="break-all">{value}</dd>
            </div>
         ))}
      </dl>
   );
}

export function IssuePropertiesPanel({ card, parentHref, children }: {
   card: Card; parentHref?: string; children?: React.ReactNode;
}) {
   return (
      <div className="flex flex-col gap-7">
         <Section title="当前任务快照">
            <CardProperties card={card} parentHref={parentHref} />
         </Section>
         {card.project_id && <Section title="项目">
            <div className="flex items-center gap-2 text-sm">
               <Box aria-hidden="true" className="size-4 shrink-0 text-muted-foreground" />
               <span className="break-all">{card.project_id}</span>
            </div>
         </Section>}
         {children}
      </div>
   );
}
