import { useLocale } from '@/i18n/locale-provider';
import { responsibleLabel } from '@/data/board-data';
import { hostCheckProgress } from '@/model/board-model';
import { CardSignals, ExtraCardProperties, issueTitle, PhaseBadge, ProjectBadge, waitingDependencySummary, type CardDisplay, type IssueProps } from './issue-grid';

export function IssueLine({ card, onPeek, display }: IssueProps & { display: CardDisplay }) {
   const { properties } = display;
   const { t, formatList } = useLocale();
   const title = issueTitle(card, t);
   const waiting = waitingDependencySummary(card, t, formatList);
   return (
      <button type="button" aria-haspopup="dialog" aria-label={t('previewCard', { title })}
         aria-description={waiting}
         onClick={(event) => onPeek(card, event.currentTarget)}
         className="flex min-h-11 w-full min-w-0 items-center justify-start gap-2 border-b border-border/50 px-3 py-1 text-left hover:bg-sidebar/50 focus-visible:outline-2 focus-visible:outline-offset-[-2px] focus-visible:outline-indigo-500 sm:px-6">
         <span className="flex max-w-2/5 min-w-0 shrink-0 items-center gap-2 sm:max-w-none">
            {properties.includes('id') && <span className="mr-0.5 hidden w-24 shrink-0 truncate text-xs font-medium text-muted-foreground sm:inline-block">{card.task_id}</span>}
            <PhaseBadge phase={card.display_phase} detail={hostCheckProgress(card, t, formatList)?.phase} />
         </span>
         <span className="ml-0.5 mr-1 min-w-0">
            <span className="block truncate text-xs font-medium sm:text-sm sm:font-semibold">
               {card.task_source && <span className="mr-1.5 text-xs font-normal text-muted-foreground">{card.task_source}{card.node && !properties.includes('node') && ' / ' + card.node} ·</span>}{title}
            </span>
            <CardSignals card={card} />
            <ExtraCardProperties card={card} display={display} />
         </span>
         {waiting && <span title={waiting} className="min-w-0 max-w-1/3 shrink-0 truncate text-xs text-muted-foreground">{waiting}</span>}
         <span className="ml-auto hidden min-w-0 items-center justify-end gap-2 sm:flex">
            {properties.includes('project') && card.project_id && <ProjectBadge project={card.project_id} />}
            {properties.includes('node') && card.node && <span className="hidden truncate text-xs text-muted-foreground lg:inline">{card.node}</span>}
            {properties.includes('responsible') && card.responsible && <span className="truncate text-xs text-muted-foreground">{responsibleLabel(card.responsible, t)}</span>}
         </span>
      </button>
   );
}
