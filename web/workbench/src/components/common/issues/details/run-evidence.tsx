import { useLayoutEffect, useRef, useState } from 'react';
import { responsibleLabel, type WorkbenchData } from '@/board-data';
import type { Target } from '@/board-model';
import { readTimeline, readUsage, type TaskDetail, type Timeline, type TraceEvent } from '@/task-data';
import { Button } from '@/components/ui/button';
import { money } from '@/insights-data';
import { EffectiveUsage } from './usage-details';

import { ActivityFeed, timeLabel } from './activity-feed';
import { ContentBlocks } from './content-blocks';

export function CheckEvidence({ detail }: { detail: TaskDetail }) {
   const { card, checks, selectedRun, registeredReceipt } = detail;
   const current = selectedRun && selectedRun === card.run_id;
   return (
      <section className="space-y-2">
         <h3 className="font-medium">宿主检查与登记</h3>
         {checks ? <ul className="space-y-1 text-xs break-all">
            <li>{checks.result ? (checks.result.passed ? '检查通过' : '检查失败') : checks.state} · {checks.check_id}</li>
            <li>{[checks.source_instance, checks.product_id, checks.generation == null ? undefined : '代次 ' + checks.generation].filter(Boolean).join(' · ')}</li>
            {checks.result && <li>Trace #{checks.result.event_id} · {checks.result.receipt_ids?.join('、')}</li>}
         </ul> : <p className="text-xs text-muted-foreground">检查回执不可用</p>}
         {current && card.checks_passed_at && <p className="text-xs">检查通过时间 {timeLabel(card.checks_passed_at)}</p>}
         {registeredReceipt ? <p className="text-xs break-all">
            父任务登记回执 {registeredReceipt.receipt_id} · {timeLabel(registeredReceipt.at)} · {registeredReceipt.product_id} · 代次 {registeredReceipt.generation ?? '未知'}
         </p> : current && card.root_task_id !== card.task_id && card.display_phase === 'passed' && (
            <p className="text-xs">父任务已登记通过 · 进入阶段 {timeLabel(card.phase_since)} · 回执引用不可用</p>
         )}
         {current && card.display_phase === 'awaiting_parent_receipt' &&
            <p className="text-xs">等待父任务登记</p>}
      </section>
   );
}

export function RunEvidence({ run, detail, data, target, linkFor, onDenied }: {
   run: string;
   detail: TaskDetail;
   data: WorkbenchData;
   target: Target;
   linkFor: (target: Target) => string;
   onDenied: (error: unknown) => void;
}) {
   const [trace, setTrace] = useState<{ page: Timeline; events: TraceEvent[] }>();
   const [runPages, setRunPages] = useState<{ rows: TaskDetail['runs']; cursor: TaskDetail['nextUsageCursor'] }>();
   const [pagedUsage, setPagedUsage] = useState<Pick<TaskDetail, 'usage' | 'priceEstimate'>>();
   const [pending, setPending] = useState(false);
   const [message, setMessage] = useState('');
   const request = useRef<AbortController>(null);
   useLayoutEffect(() => () => request.current?.abort(), []);

   const timeline = trace?.page ?? detail.timeline;
   const events = trace?.events ?? detail.timeline?.events ?? [];
   const usage = detail.usage ?? pagedUsage?.usage;
   const priceEstimate = detail.usage ? detail.priceEstimate : pagedUsage?.priceEstimate;
   const runs = [...new Map([...detail.runs, ...(runPages?.rows ?? [])].map((row) => [row.run_id, row])).values()];
   const usageCursor = runPages ? runPages.cursor : detail.nextUsageCursor;

   async function load(kind: 'timeline' | 'usage') {
      if (request.current) return;
      const controller = new AbortController();
      request.current = controller;
      setPending(true);
      setMessage('');
      try {
         if (kind === 'usage') {
            const page = await readUsage(data, target, controller.signal, usageCursor ?? undefined);
            if (controller.signal.aborted) return;
            const rows = page.runs ?? [];
            setRunPages({ rows: [...(runPages?.rows ?? []), ...rows], cursor: page.next_cursor });
            const selected = rows.find((row) => row.run_id === run);
            if (selected) setPagedUsage({ usage: selected, priceEstimate: page.price_estimates?.[run] });
         } else {
            const cursor = timeline?.resync_required ? undefined : timeline?.next_cursor || timeline?.checkpoint_cursor || undefined;
            const page = await readTimeline(data, target, run, controller.signal, cursor);
            if (controller.signal.aborted) return;
            const prior = !cursor || page.resync_required ? [] : events;
            const next = [...prior, ...page.events ?? []];
            setTrace({ page, events: [...new Map(next.map((event) => [event.evidence_ref.source_instance + ':' + event.id, event])).values()] });
         }
      } catch (error) {
         if (!controller.signal.aborted) {
            onDenied(error);
            setMessage(error instanceof Error ? error.message : '证据暂不可用');
         }
      } finally {
         if (!controller.signal.aborted) {
            request.current = null;
            setPending(false);
         }
      }
   }

   const history = runs.find((row) => row.run_id === run);
   const current = detail.card.run_id === run;
   const errors = [...new Set([history?.error_code, usage?.failure, detail.checks?.result?.failure,
      current ? detail.card.reason || detail.card.raw_reason : undefined].filter(Boolean))];
   const checkLog = detail.checks?.result;
   const logLines = checkLog ? [
      'Trace #' + checkLog.event_id + ' · ' + (checkLog.passed ? '检查通过' : '检查失败'),
      checkLog.failure,
      ...(checkLog.diagnostics ?? []).map((row) =>
         row.criterion_id + ' · #' + row.command_index + ' · ' + row.code + ' · exit ' + row.returncode),
   ].filter(Boolean) : [];
   const fields = [
      ['输入', usage?.input_tokens], ['输出', usage?.output_tokens], ['总量', usage?.total_tokens],
      ['缓存读', usage?.cache_read_tokens], ['缓存写', usage?.cache_write_tokens], ['推理', usage?.reasoning_tokens],
   ];

   return (
      <div className="space-y-5">
         <nav aria-label="选择运行" className="flex flex-wrap gap-1.5">
            {runs.map(({ run_id }) => (
               <Button key={run_id} asChild size="xs" variant={run_id === run ? 'secondary' : 'outline'}>
                  <a href={linkFor({ ...target, run_id })} aria-current={run_id === run ? 'page' : undefined}>{run_id}</a>
               </Button>
            ))}
            {usageCursor != null && <Button size="xs" variant="outline" disabled={pending} onClick={() => void load('usage')}>更多运行</Button>}
         </nav>
         {(history?.state || history?.outcome) && <p className="text-xs">运行状态 {history.outcome || history.state}</p>}
         <CheckEvidence detail={detail} />
         <ActivityFeed timeline={timeline} events={events}>
            <Button size="xs" variant="outline" disabled={pending} onClick={() => void load('timeline')}>
               {timeline?.resync_required ? '重新读取 Trace' : timeline?.next_cursor ? '加载更多事件' : '更新 Trace'}
            </Button>
         </ActivityFeed>
         <section className="space-y-2">
            <h3 className="font-medium">Token 用量</h3>
            {(usage?.provider || usage?.model) && <p className="text-xs">{[usage.provider, usage.model].filter(Boolean).join(' · ')}</p>}
            <dl className="grid grid-cols-2 gap-x-6 gap-y-1 text-xs sm:grid-cols-3">
               {fields.map(([label, value]) => <div key={label} className="flex gap-2"><dt>{label}</dt><dd>{value ?? '未知'}</dd></div>)}
            </dl>
            <p className="text-xs">原生费用 {money(usage?.native_cost, usage?.currency)}</p>
            <p className="text-xs">按价目估算 {money(priceEstimate?.amount, priceEstimate?.currency)}
               {priceEstimate && ' · 价目版本 ' + priceEstimate.price_version}</p>
            <EffectiveUsage data={data} target={target} onDenied={onDenied} />
         </section>
         <section className="space-y-2">
            <h3 className="font-medium">错误与受限日志</h3>
            <p className="text-xs">{errors.length ? errors.join(' · ') : '暂无错误码'}</p>
            {detail.verification && <div className="space-y-1 break-words">
               <h4 className="text-xs font-medium">验证失败归因</h4>
               <p className="text-xs">{responsibleLabel(detail.verification.responsible)} · {detail.verification.reason} · {detail.verification.action}</p>
               <p className="text-xs">产物 {detail.verification.product_id} · 尝试 {detail.verification.attempt} · 输入修订 {detail.verification.input_revision} · 事件 #{detail.verification.event_id}</p>
               <ul className="divide-y rounded border text-xs">
                  {detail.verification.issues?.map((issue) => <li key={issue.criterion_id + ':' + issue.normalized_fingerprint} className="space-y-1 p-2">
                     <p>{issue.criterion_id} · {verificationLabel(issue.attribution)} · {responsibleLabel(issue.responsible)} · {issue.code}</p>
                     <p>依据 {issue.basis} · 自动返工 {issue.auto_reworks} · 环境复检 {issue.environment_rechecks}</p>
                     {issue.receipt_id && <p>回执 {issue.receipt_id}</p>}
                  </li>)}
               </ul>
            </div>}
            {logLines.length > 0 && <ContentBlocks blocks={[{ type: 'code', code: logLines.join('\n').slice(0, 2048) }]} />}
            <p className="text-xs text-muted-foreground">进程输出不可用</p>
         </section>
         {message && <p role="status" className="text-xs">{message}</p>}
      </div>
   );
}

function verificationLabel(attribution: string) {
   switch (attribution) {
      case 'implementation': return '实现问题';
      case 'host_environment': return '宿主环境问题';
      case 'unknown': return '归因未知';
      default: return attribution;
   }
}
