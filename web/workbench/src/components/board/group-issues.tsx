import { useLocale } from '@/i18n/locale-provider';
import { CircleAlert, CircleCheck, CircleDashed, CircleDot, CircleGauge } from 'lucide-react';
import { boardColumns, type Card, type LaneSummary } from '@/model/board-model';
import { IssueGrid, type CardDisplay, type IssueProps } from './issue-grid';

type Column = (typeof boardColumns)[number][0];

const columnStyle = {
   waiting: [CircleDashed, 'text-sky-600 dark:text-sky-400', 'bg-sky-500/8'],
   running: [CircleDot, 'text-indigo-600 dark:text-indigo-400', 'bg-indigo-500/8'],
   checking: [CircleGauge, 'text-violet-600 dark:text-violet-400', 'bg-violet-500/8'],
   attention: [CircleAlert, 'text-amber-600 dark:text-amber-400', 'bg-amber-500/8'],
   ended: [CircleCheck, 'text-emerald-600 dark:text-emerald-400', 'bg-emerald-500/8'],
} as const;

export function GroupHeader({ column, name, count, children }: {
   column: Column; name: string; count: number; children?: React.ReactNode;
}) {
   const { t, formatNumber } = useLocale();
   const [Icon, tone, tint] = columnStyle[column];
   return (
      <header className="h-[50px] w-full shrink-0 overflow-hidden rounded-t-md bg-container">
         <div className={'flex h-full w-full items-center justify-between gap-2 px-3 ' + tint}>
            <h2 className="flex items-center gap-2 text-sm font-medium">
               <Icon aria-hidden="true" className={'size-4 ' + tone} />
               {name}<span title={t('pageCardCount')} className="tabular-nums text-muted-foreground">{formatNumber(count)}</span>
            </h2>
            {children}
         </div>
      </header>
   );
}

export type ActionLink = (card: Card) => { href: string; label: string } | undefined;

export function IssueGridList({ issues, onPeek, actionLink, parentSummaries, selected, display }: {
   issues: Card[];
   onPeek: IssueProps['onPeek'];
   actionLink: ActionLink;
   parentSummaries?: ReadonlyMap<string, LaneSummary>;
   selected?: ReadonlySet<string>;
   display: CardDisplay;
}) {
   return (
      <div data-board-card-stack={selected ? '' : undefined} className="relative h-full min-h-0 flex-1 space-y-2 overflow-y-auto bg-zinc-50/50 p-2 dark:bg-zinc-900/50">
         {issues.map((card) => {
            const action = actionLink(card);
            return <div key={card.task_ref ?? card.task_id}>
               <IssueGrid card={card} onPeek={onPeek} display={display} summary={parentSummaries?.get(card.task_ref ?? card.task_id)} selected={selected?.has(card.task_ref ?? card.task_id)} />
               {action && <a href={action.href} className="inline-block px-2 py-1 text-xs underline underline-offset-2">{action.label}</a>}
            </div>;
         })}
      </div>
   );
}

export function GroupIssues({ column, name, issues, count = issues.length, control, children, ...props }: Parameters<typeof IssueGridList>[0] & {
   column: Column; name: string; count?: number; control?: React.ReactNode; children?: React.ReactNode;
}) {
   return (
      <section aria-label={name} className="flex h-full w-64 shrink-0 flex-col overflow-hidden rounded-md">
         <GroupHeader column={column} name={name} count={count}>{children}</GroupHeader>
         {control}
         <IssueGridList issues={issues} {...props} />
      </section>
   );
}
