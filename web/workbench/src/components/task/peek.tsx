import { executionNextStep } from '@/model/execution-labels';
import type { Notice } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import { ArrowUpRight } from 'lucide-react';
import type { TaskDetail } from '@/data/task-data';
import type { Card, Target } from '@/model/board-model';
import { LanguageSelector } from '@/components/layout/language-selector';
import { Button } from '@/components/ui/button';
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from '@/components/ui/sheet';
import { CheckEvidence } from './run-evidence';
import { CardProperties } from './issue-properties-panel';
import { CopyLink, DetailNotices, Handoffs } from './issue-details';

export function Peek({ card, href, detail, error, loading, linkFor, close, restoreFocus }: {
   card: Card;
   href: string;
   detail?: TaskDetail;
   error?: Notice;
   loading: boolean;
   linkFor: (target: Target) => string;
   close: () => void;
   restoreFocus: (event: Event) => void;
}) {
   const { t, formatNotice } = useLocale();
   const current = !loading && !error ? detail?.card : undefined;
   return (
      <Sheet open onOpenChange={(open) => { if (!open) close(); }}>
         <SheetContent className="workbench-peek w-full sm:max-w-md overflow-auto text-sm" onCloseAutoFocus={restoreFocus}>
            <SheetHeader className="pr-12">
               <SheetTitle asChild>
                  <h2>
                     <a className="inline-flex items-center gap-1.5 underline-offset-2 hover:underline" href={href}>
                        {card.title}<ArrowUpRight className="size-4 shrink-0" />
                     </a>
                  </h2>
               </SheetTitle>
               <SheetDescription>{card.task_id}</SheetDescription>
            </SheetHeader>
            <div className="space-y-4 px-4 pb-4">
               <div className="flex flex-wrap items-center gap-2">
                  <Button size="xs" variant="secondary" asChild><a href={href}>{t('fullDetails')}</a></Button>
                  <CopyLink key={href} href={href} />
                  <div className="ml-auto"><LanguageSelector /></div>
               </div>
               {current?.next_step && <p className="text-sm">{executionNextStep(current.next_step, t)}</p>}
               {current && <CardProperties card={current} parentHref={linkFor({ task_source: current.task_source, root_task_id: current.root_task_id, task_id: current.root_task_id })} />}
               {loading && <p role="status" className="text-xs">{t('loadingHandoff')}</p>}
               {error && <p role="status" className="text-xs">{formatNotice(error)}</p>}
               {current && detail && <>
                  <DetailNotices detail={detail} preview />
                  {card.kind !== 'parent' && <>
                     <Handoffs detail={detail} linkFor={linkFor} />
                     {detail.selectedRun && <CheckEvidence detail={detail} />}
                  </>}
               </>}
            </div>
         </SheetContent>
      </Sheet>
   );
}
