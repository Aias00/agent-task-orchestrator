import { useEffect, useRef, useState } from 'react';
import { BoardRequestError, type WorkbenchData } from '@/board-data';
import type { Target } from '@/board-model';
import { Button } from '@/components/ui/button';
import { money, usageCoverage, type EffectiveUsagePage } from '@/insights-data';

export function EffectiveUsage({ data, target, onDenied }: {
   data: WorkbenchData; target: Target; onDenied: (error: unknown) => void;
}) {
   const [page, setPage] = useState<EffectiveUsagePage>();
   const [trail, setTrail] = useState<number[]>([]);
   const [busy, setBusy] = useState(false);
   const [message, setMessage] = useState('');
   const request = useRef<AbortController>(null);
   useEffect(() => () => request.current?.abort(), []);

   async function load(next: number[]) {
      if (request.current) return;
      const controller = new AbortController();
      request.current = controller;
      setBusy(true);
      setMessage('');
      try {
         const result = await data.readEffectiveUsage(target, controller.signal, next.at(-1));
         if (!controller.signal.aborted) {
            setPage(result);
            setTrail(next);
         }
      } catch (error) {
         if (!controller.signal.aborted) {
            setPage(undefined);
            setTrail([]);
            if (error instanceof BoardRequestError && error.status === 401) onDenied(error);
            setMessage(error instanceof Error ? error.message : '用量证据不可用。');
         }
      } finally {
         if (!controller.signal.aborted) {
            request.current = null;
            setBusy(false);
         }
      }
   }

   const aggregate = page?.usage;
   const coverage = aggregate && usageCoverage(aggregate);
   return <div className="space-y-2 border-t pt-2">
      <Button size="xs" variant="outline" disabled={busy} onClick={() => void load([])}>
         {page ? '刷新任务用量明细' : '读取任务用量明细'}
      </Button>
      {message && <p role="status" className="text-xs">{message}</p>}
      {page && <>
         <h4 className="font-medium">任务累计与有效样本</h4>
         {aggregate && coverage ? <>
            <p className="text-xs">尝试覆盖 {coverage.observed}/{coverage.recorded} · 有效样本 {aggregate.samples}
               {coverage.historical ? ' · 历史覆盖未知' : !coverage.complete ? ' · 覆盖不全' : ''}</p>
            <p className="text-xs">输入 {aggregate.input_tokens ?? '未知'} · 输出 {aggregate.output_tokens ?? '未知'} · 总量 {aggregate.total_tokens ?? '未知'}</p>
            <p className="text-xs">原生费用 {money(aggregate.native_cost, aggregate.currency)} · 采集估算 {money(aggregate.estimated_cost, aggregate.estimated_currency)}</p>
         </> : <p className="text-xs">任务汇总不可用</p>}
         {page.samples.length ? <ul className="divide-y rounded border">
            {page.samples.map((sample) => <li key={sample.cursor} className="space-y-0.5 p-2 text-xs break-words">
               <p>{sample.run_id ?? '未知运行'} · 尝试 {sample.attempt ?? '未知'} · {[sample.source, sample.scope, sample.mode].filter(Boolean).join(' · ')}</p>
               <p>输入 {sample.input_tokens ?? '未知'} · 输出 {sample.output_tokens ?? '未知'} · 总量 {sample.total_tokens ?? '未知'}
                  {' · 缓存读 '}{sample.cache_read_tokens ?? '未知'} · 缓存写 {sample.cache_write_tokens ?? '未知'} · 推理 {sample.reasoning_tokens ?? '未知'}</p>
               <p>原生费用 {money(sample.native_cost, sample.currency)} · 采集估算 {money(sample.estimated_cost, sample.estimated_currency)}</p>
            </li>)}
         </ul> : <p className="text-xs text-muted-foreground">暂无有效样本</p>}
         {(trail.length > 0 || page.next_cursor != null) && <nav className="flex gap-2" aria-label="用量分页">
            <Button size="xs" variant="outline" disabled={busy || !trail.length} onClick={() => void load(trail.slice(0, -1))}>上一页</Button>
            <Button size="xs" variant="outline" disabled={busy || page.next_cursor == null}
               onClick={() => { if (page.next_cursor != null) void load([...trail, page.next_cursor]); }}>下一页</Button>
         </nav>}
      </>}
   </div>;
}
