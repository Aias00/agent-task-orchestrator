import { CircleDot, MoveRight } from 'lucide-react';
import { hostCheckProgress, phaseInfo, type Card } from '@/board-model';
import { responsibleLabel } from '@/board-data';
import { useDisplay } from '@/display-store';
import { cn } from '@/lib/utils';

interface IssueGridProps {
   card: Card;
   onPeek: (card: Card, trigger: HTMLButtonElement) => void;
   list?: boolean;
}

export function PhaseBadge({ phase, detail }: { phase: string; detail?: string }) {
   const [, label, tone] = phaseInfo(phase);
   return (
      <span className="inline-flex items-center gap-1.5 shrink-0 text-xs text-muted-foreground">
         <CircleDot aria-hidden="true" className={cn('size-3.5', tone)} />
         {detail ?? label}
      </span>
   );
}

export function IssueGrid({ card, onPeek, list }: IssueGridProps) {
   const title = card.kind === 'final' ? '最终验收 · ' + card.title : card.title;
   const properties = useDisplay((state) => state.properties);
   const fields = [
      properties.includes('project') && card.project_id,
      properties.includes('node') && card.node,
      properties.includes('responsible') && card.responsible && responsibleLabel(card.responsible),
   ].filter(Boolean);
   const waiting = card.waiting_for?.map((edge) => edge.upstream_key || edge.upstream_task_id).filter(Boolean).join('、');
   return (
      <button type="button" aria-haspopup="dialog" aria-label={'预览 ' + title}
         onClick={(event) => onPeek(card, event.currentTarget)}
         className={cn(
            'w-full min-w-0 text-left outline-none focus-visible:ring-2 focus-visible:ring-indigo-500 hover:bg-sidebar/70',
            list ? 'border-b px-4 py-2 flex items-center gap-3' : 'p-3 bg-background rounded-md shadow-xs border border-border/70',
         )}>
         <span className={cn('flex items-center gap-2 justify-between', list ? 'shrink-0' : 'mb-2')}>
            {properties.includes('id') && <span className="max-w-36 truncate text-xs text-muted-foreground font-medium">{card.task_id}</span>}
            <PhaseBadge phase={card.display_phase} detail={hostCheckProgress(card)?.phase} />
         </span>
         <span className={cn('min-w-0 text-sm font-semibold', list ? 'flex-1 truncate' : 'block line-clamp-2')}>{title}</span>
         {fields.length > 0 && <span className={cn('truncate text-xs text-muted-foreground', list ? 'hidden md:inline' : 'mt-2 block')}>
            {fields.join(' · ')}
         </span>}
         {waiting && <span className="block truncate text-xs text-muted-foreground">等待 {waiting}</span>}
         {card.next_step && !list && (
            <span className="mt-2 flex gap-1.5 items-start text-xs text-muted-foreground">
               <MoveRight aria-hidden="true" className="size-3.5 shrink-0" />
               <span className="line-clamp-2">{card.next_step}</span>
            </span>
         )}
      </button>
   );
}
