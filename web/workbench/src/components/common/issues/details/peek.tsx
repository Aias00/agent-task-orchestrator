import { ArrowUpRight } from 'lucide-react';
import type { Card } from '@/board-model';
import { Button } from '@/components/ui/button';
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from '@/components/ui/sheet';
import { CardProperties, CopyLink } from './issue-details';

export function Peek({ card, href, close, restoreFocus }: {
   card: Card;
   href: string;
   close: () => void;
   restoreFocus: (event: Event) => void;
}) {
   return (
      <Sheet open onOpenChange={(open) => { if (!open) close(); }}>
         <SheetContent className="workbench-peek w-full sm:max-w-md overflow-auto" onCloseAutoFocus={restoreFocus}>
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
                  <CopyLink href={href} />
               </div>
               {card.next_step && <p className="text-sm">{card.next_step}</p>}
               <CardProperties card={card} />
            </div>
         </SheetContent>
      </Sheet>
   );
}
