import { errorNotice, WorkbenchError, type Notice } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import { useEffect, useRef, useState } from 'react';
import type { WorkbenchData } from '@/data/board-data';
import { gapReason, type Gap, type Lane, type Target } from '@/model/board-model';
import { Sheet, SheetContent, SheetHeader, SheetTitle, SheetTrigger } from '@/components/ui/sheet';

export function ObservationGaps({ gaps, lanes, data, linkFor, openTask }: {
   gaps: Gap[]; lanes: Lane[]; data: WorkbenchData;
   linkFor: (target: Target) => string; openTask: (target: Target) => void;
}) {
   const { t, formatNotice, formatTime } = useLocale();
   const [open, setOpen] = useState(false);
   const [lookup, setLookup] = useState<{ id: string; source?: string; error?: Notice }>();
   const pending = useRef<AbortController | null>(null);
   useEffect(() => () => pending.current?.abort(), []);

   function changeOpen(next: boolean) {
      pending.current?.abort();
      setLookup(undefined);
      setOpen(next);
   }

   async function locate(id: string, source?: string) {
      pending.current?.abort();
      const controller = new AbortController();
      pending.current = controller;
      setLookup({ id, source });
      try {
         const result = await data.readBoard({ search: id }, { source }, undefined, controller.signal);
         if (controller.signal.aborted) return;
         const card = 'page' in result && result.page.groups.flatMap(lane => [lane.root, ...lane.cards])
            .find(card => card.task_id === id && card.task_source === source);
         if (!card) throw new WorkbenchError('taskNotFoundOnBoard');
         changeOpen(false);
         openTask({ task_source: card.task_source, root_task_id: card.root_task_id, task_id: id });
      } catch (error) {
         if (!controller.signal.aborted) setLookup({ id, source, error: errorNotice(error, 'openTaskFailed') });
      }
   }

   return (
      <Sheet open={open} onOpenChange={changeOpen}>
         <SheetTrigger className="cursor-pointer text-xs font-medium text-amber-700 underline underline-offset-2 dark:text-amber-300">
            {t('gapCount', { count: gaps.length })}
         </SheetTrigger>
         <SheetContent className="w-full gap-0 sm:max-w-lg">
            <SheetHeader><SheetTitle>{t('gapDetailsCount', { count: gaps.length })}</SheetTitle></SheetHeader>
            <ul aria-label={t('gapDetails')} className="min-h-0 flex-1 overflow-y-auto divide-y px-4 pb-4">
               {gaps.map((gap, index) => {
                  const lane = lanes.find(item => item.task_source === gap.task_source && (item.root_task_id === gap.task_id ||
                     item.cards.some(card => card.task_id === gap.task_id) ||
                     item.missing_sources?.some(source => source.task_id === gap.task_id)));
                  const card = lane && [lane.root, ...lane.cards].find(row => row.task_id === gap.task_id);
                  const target = lane && { task_source: lane.task_source, root_task_id: lane.root_task_id, task_id: gap.task_id };
                  const note = lookup?.id === gap.task_id && lookup.source === gap.task_source ? lookup : undefined;
                  return <li key={[gap.task_source, gap.task_id, gap.code, gap.source, index].join('/')} className="space-y-1 py-3 text-sm">
                     <p className="font-medium">{gapReason(gap.code, t)}</p>
                     {card?.title && card.title !== gap.task_id && <p>{card.title}</p>}
                     <p className="break-all font-mono text-xs">{gap.task_ref ?? gap.task_id}</p>
                     <p className="text-xs text-muted-foreground">{t('gapSource', { source: gap.source, observed: formatTime(gap.observed_at) })}</p>
                     {gap.task_id && (target
                        ? <a className="underline" href={linkFor(target)} onClick={() => changeOpen(false)}>{t('viewTask')}</a>
                        : <button type="button" className="cursor-pointer underline" disabled={Boolean(note && !note.error)}
                             onClick={() => void locate(gap.task_id, gap.task_source)}>{note && !note.error ? t('locatingTask') : t('viewTask')}</button>)}
                     {note?.error && <p role="status" className="text-xs">{formatNotice(note.error)}</p>}
                  </li>;
               })}
            </ul>
         </SheetContent>
      </Sheet>
   );
}
