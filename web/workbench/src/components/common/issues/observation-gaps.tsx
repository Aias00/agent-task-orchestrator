import { useEffect, useRef, useState } from 'react';
import type { WorkbenchData } from '@/board-data';
import { gapReason, type Gap, type Lane, type Target } from '@/board-model';
import { Sheet, SheetContent, SheetHeader, SheetTitle, SheetTrigger } from '@/components/ui/sheet';

export function ObservationGaps({ gaps, lanes, data, linkFor, openTask }: {
   gaps: Gap[]; lanes: Lane[]; data: WorkbenchData;
   linkFor: (target: Target) => string; openTask: (target: Target) => void;
}) {
   const [open, setOpen] = useState(false);
   const [lookup, setLookup] = useState<{ id: string; error?: string }>();
   const pending = useRef<AbortController | null>(null);
   useEffect(() => () => pending.current?.abort(), []);

   function changeOpen(next: boolean) {
      pending.current?.abort();
      setLookup(undefined);
      setOpen(next);
   }

   async function locate(id: string) {
      pending.current?.abort();
      const controller = new AbortController();
      pending.current = controller;
      setLookup({ id });
      try {
         const result = await data.readBoard({ search: id }, {}, undefined, controller.signal);
         if (controller.signal.aborted) return;
         const card = 'page' in result && result.page.groups.flatMap(lane => [lane.root, ...lane.cards])
            .find(card => card.task_id === id);
         if (!card) throw new Error('当前可见看板中找不到该任务。');
         changeOpen(false);
         openTask({ root_task_id: card.root_task_id, task_id: id });
      } catch (error) {
         if (!controller.signal.aborted) setLookup({ id, error: error instanceof Error ? error.message : '暂时无法打开任务。' });
      }
   }

   return (
      <Sheet open={open} onOpenChange={changeOpen}>
         <SheetTrigger className="cursor-pointer text-xs font-medium text-amber-700 underline underline-offset-2 dark:text-amber-300">
            观测缺口 {gaps.length}
         </SheetTrigger>
         <SheetContent className="w-full gap-0 sm:max-w-lg">
            <SheetHeader><SheetTitle>观测缺口明细（{gaps.length}）</SheetTitle></SheetHeader>
            <ul aria-label="观测缺口明细" className="min-h-0 flex-1 overflow-y-auto divide-y px-4 pb-4">
               {gaps.map((gap, index) => {
                  const lane = lanes.find(item => item.root_task_id === gap.task_id ||
                     item.cards.some(card => card.task_id === gap.task_id) ||
                     item.missing_sources?.some(source => source.task_id === gap.task_id));
                  const card = lane && [lane.root, ...lane.cards].find(row => row.task_id === gap.task_id);
                  const target = lane && { root_task_id: lane.root_task_id, task_id: gap.task_id };
                  const note = lookup?.id === gap.task_id ? lookup : undefined;
                  return <li key={[gap.task_id, gap.code, gap.source, index].join('/')} className="space-y-1 py-3 text-sm">
                     <p className="font-medium">{gapReason(gap.code)}</p>
                     {card?.title && card.title !== gap.task_id && <p>{card.title}</p>}
                     <p className="break-all font-mono text-xs">{gap.task_id}</p>
                     <p className="text-xs text-muted-foreground">来源 {gap.source} · 最近观测 {gap.observed_at ? new Date(gap.observed_at).toLocaleString() : '未知'}</p>
                     {gap.task_id && (target
                        ? <a className="underline" href={linkFor(target)} onClick={() => changeOpen(false)}>查看任务</a>
                        : <button type="button" className="cursor-pointer underline" disabled={Boolean(note && !note.error)}
                             onClick={() => void locate(gap.task_id)}>{note && !note.error ? '正在定位任务…' : '查看任务'}</button>)}
                     {note?.error && <p role="status" className="text-xs">{note.error}</p>}
                  </li>;
               })}
            </ul>
         </SheetContent>
      </Sheet>
   );
}
