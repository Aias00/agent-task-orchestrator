import { ArrowUpRight } from 'lucide-react';
import type { TaskDetail } from '@/task-data';
import type { Card, Target } from '@/board-model';
import { Button } from '@/components/ui/button';
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from '@/components/ui/sheet';
import { CheckEvidence } from './run-evidence';
import { CardProperties } from './issue-properties-panel';
import { CopyLink, DetailNotices, Handoffs } from './issue-details';

export function Peek({ card, href, detail, error, loading, linkFor, close, restoreFocus }: {
   card: Card;
   href: string;
   detail?: TaskDetail;
   error?: string;
   loading: boolean;
   linkFor: (target: Target) => string;
   close: () => void;
   restoreFocus: (event: Event) => void;
}) {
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
               <div className="flex gap-2 flex-wrap">
                  <Button size="xs" variant="secondary" asChild><a href={href}>完整详情</a></Button>
                  <CopyLink key={href} href={href} />
               </div>
               {card.next_step && <p className="text-sm">{card.next_step}</p>}
               <CardProperties card={card} parentHref={linkFor({ root_task_id: card.root_task_id, task_id: card.root_task_id })} />
               {loading && <p role="status" className="text-xs">正在读取交接证据…</p>}
               {error && <p role="status" className="text-xs">{error}</p>}
               {detail && <>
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
