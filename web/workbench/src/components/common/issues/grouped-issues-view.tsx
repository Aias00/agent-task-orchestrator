import { executionStatus } from '@/execution-labels';
import type { Notice } from '@/locale';
import { useLocale } from '@/locale-provider';
import { ChevronDown, ChevronRight } from 'lucide-react';
import { responsibleLabel } from '@/board-data';
import { boardColumn, boardColumns, phaseInfo, type Card, type Gap, type Lane } from '@/board-model';
import { Button } from '@/components/ui/button';
import { useDisplay } from '@/display-store';
import { cardOrder } from '@/insights-data';
import { GroupHeader, GroupIssues, IssueGridList, type ActionLink } from './group-issues';
import { PhaseBadge, type IssueProps } from './issue-grid';
import { IssueLine } from './issue-line';
import { BoardSelection } from './board-selection';

type ShowGaps = (gaps: Gap[], lanes: Lane[]) => React.ReactNode;

function LaneHeader({ lane, collapsed, toggle, onPeek, showGaps }: {
   showGaps: ShowGaps; lane: Lane; collapsed: boolean; toggle: () => void; onPeek: (card: Card, trigger: HTMLButtonElement) => void;
}) {
   const { t } = useLocale();
   const Chevron = collapsed ? ChevronRight : ChevronDown;
   const { summary, root } = lane;
   const wait = summary.waiting_on;
   return (
      <div className="flex flex-wrap items-center gap-2 border-b bg-container px-3 py-1.5 text-xs text-muted-foreground">
         <Button aria-expanded={!collapsed} size="xs" variant="ghost" onClick={toggle} className="text-foreground">
            <Chevron aria-hidden="true" /> {lane.title}
         </Button>
         <PhaseBadge phase={root.display_phase} />
         <span>{root.raw_status && executionStatus(root.raw_status, t)}</span>
         <span>{t('summaryPassed', { count: summary.child_count, passed: summary.passed })}</span>
         <span>{t('summaryMatches', { matched: summary.matched_count, total: summary.total_count })}</span>
         <span>{t('summaryParallel', { limit: summary.max_parallel })}</span>
         <span>{t('summaryObserved', { active: summary.active_workers ?? t('unknown'), observed: summary.observed_members, total: Math.max(0, summary.total_count - 1) })}</span>
         <span>{t('summaryRuns', { runs: summary.execution_count, starts: summary.worker_starts ?? t('unknown') })}</span>
         {wait && <span>{t('waitingFor', { target: [wait.task_id, t(phaseInfo(wait.display_phase)[1]), responsibleLabel(wait.responsible, t), wait.reason].filter(Boolean).join(' · ') })}</span>}
         {!!lane.missing_sources?.length && showGaps(lane.missing_sources, [lane])}
         <Button aria-haspopup="dialog" size="xs" variant="ghost" onClick={(event) => onPeek(root, event.currentTarget)}>{t('previewParent')}</Button>
      </div>
   );
}

export function GroupedIssuesView({ groups, selectedPhase, inbox, onPeek, onMembers, memberPage, showGaps, actionLink }: {
   showGaps: ShowGaps;
   groups: Lane[];
   actionLink: ActionLink;
   selectedPhase?: string;
   inbox: boolean;
   onPeek: IssueProps['onPeek'];
   onMembers: (root: string, next?: string) => void;
   memberPage?: { root: string; loading: boolean; error?: Notice };
}) {
   const { t, formatNotice } = useLocale();
   const { layout, hide_passed, setHidePassed, collapsed, toggleLane, group_by, sort } = useDisplay();
   const board = layout === 'board' && !inbox;
   const collapsePassed = hide_passed && !inbox && !selectedPhase;
   const compare = (a: Card, b: Card) => cardOrder(a, b, sort);
   const visibleCards = (cards: Card[]) => cards.filter((card) => !collapsePassed || card.display_phase !== 'passed').sort(compare);
   const flat = group_by === 'none' && !inbox;
   const orderedGroups = [...groups].sort((a, b) => compare(a.root, b.root));
   const parentSummaries = new Map<string, Lane['summary']>();
   const pageCards = orderedGroups.flatMap((lane) => {
      if (!flat || lane.kind !== 'parent' || !lane.root_matched) return lane.cards;
      parentSummaries.set(lane.root.task_id, lane.summary);
      return [lane.root, ...lane.cards];
   });
   const shown = visibleCards(pageCards);
   const columns = boardColumns.map(([column, name]) => ({
      column, name: t(name), issues: shown.filter((card) => boardColumn(card) === column),
   }));
   const passed = shown.filter((card) => card.display_phase === 'passed').length;
   const stopped = shown.filter((card) => card.display_phase === 'stopped').length;
   const notifying = shown.filter((card) => card.display_phase === 'notifying');
   const memberPages = orderedGroups.filter((lane) => lane.next_member_cursor || memberPage?.root === lane.root_task_id);
   const collapsedCount = pageCards.length - shown.length;
   const endedCounts = (passed > 0 || stopped > 0) &&
      <span className="shrink-0 text-xs text-muted-foreground">{t('endedCounts', { passed, stopped })}</span>;

   function renderNotifying(cards: Card[]) {
      return cards.map((card) =>
         <div key={card.task_id} className="flex items-center gap-2 border-b px-3 py-1">
            <Button size="xs" variant="ghost" aria-haspopup="dialog" onClick={(event) => onPeek(card, event.currentTarget)}>{card.title}</Button>
            <PhaseBadge phase={card.display_phase} />
         </div>);
   }

   function renderLines(cards: Card[]) {
      return cards.map((card) => {
         const action = inbox ? undefined : actionLink(card);
         return <div key={card.task_id} className="flex items-center">
            <IssueLine card={card} onPeek={onPeek} />
            {action && <a href={action.href} className="shrink-0 px-2 text-xs underline underline-offset-2">{action.label}</a>}
         </div>;
      });
   }

   function renderMemberNavigation(lane: Lane) {
      const member = memberPage?.root === lane.root_task_id ? memberPage : undefined;
      if (!lane.next_member_cursor && !member) return null;
      return (
         <nav aria-label={t('memberPagination', { title: lane.title })} className="flex flex-wrap items-center gap-2 px-3 py-2">
            {flat && <span className="text-xs">{lane.title}</span>}
            {member && <Button size="xs" variant="outline" onClick={() => onMembers(lane.root_task_id)}>{t('previousMembers')}</Button>}
            {lane.next_member_cursor && <Button size="xs" variant="outline" disabled={member?.loading}
               onClick={() => onMembers(lane.root_task_id, lane.next_member_cursor!)}>{t('nextMembers')}</Button>}
            {member?.error && <p role="status" className="text-xs">{formatNotice(member.error)}</p>}
         </nav>
      );
   }

   const expandPassed = collapsedCount > 0 && (
      <div className="border-b px-3 py-1.5">
         <Button size="xs" variant="ghost" onClick={() => setHidePassed(false)}>
            {t('expandPassed', { count: collapsedCount })}
         </Button>
      </div>
   );

   if (board && flat) {
      return (
         <div className="flex min-h-0 flex-1 flex-col">
            {expandPassed}
            {notifying.length > 0 && <div className="max-h-24 shrink-0 overflow-y-auto">{renderNotifying(notifying)}</div>}
            <BoardSelection>{(selected) => (
               <div className="flex h-full min-w-max gap-3 px-2 py-2">
                  {columns.map(({ column, name, issues }) => (
                     <GroupIssues key={column} column={column} name={name} issues={issues}
                        onPeek={onPeek} actionLink={actionLink} parentSummaries={parentSummaries} selected={selected}>
                        {column === 'ended' && endedCounts}
                     </GroupIssues>
                  ))}
               </div>
            )}</BoardSelection>
            {memberPages.length > 0 && <div className="max-h-24 shrink-0 overflow-y-auto border-t">
               {memberPages.map((lane) => <div key={lane.root_task_id}>{renderMemberNavigation(lane)}</div>)}
            </div>}
         </div>
      );
   }

   return (
      <div className="min-h-0 flex-1 overflow-auto" role="region" aria-label={board ? t('parentBoard') : t('taskList')} tabIndex={0}>
         <div className={board ? 'min-w-max' : 'w-full'}>
            {expandPassed}
            {board && (
               <div className="sticky top-0 z-10 flex gap-3 bg-container px-2 pt-2">
                  {columns.map(({ column, name, issues }) => <div className="w-64 shrink-0" key={column}>
                     <GroupHeader column={column} name={name} count={issues.length}>
                        {column === 'ended' && endedCounts}
                     </GroupHeader>
                  </div>)}
               </div>
            )}
            {flat ? <>
               {renderLines(shown)}
               {memberPages.map((lane) => <div key={lane.root_task_id}>{renderMemberNavigation(lane)}</div>)}
            </> : orderedGroups.map((lane) => {
               const closed = !inbox && collapsed.has(lane.root_task_id);
               const cards = visibleCards(lane.cards);
               return (
                  <section key={lane.root_task_id} aria-label={lane.title}>
                     {!inbox && lane.kind === 'parent' && <LaneHeader showGaps={showGaps} lane={lane} collapsed={closed}
                        toggle={() => toggleLane(lane.root_task_id)} onPeek={onPeek} />}
                     {!closed && (board ? <>
                        {renderNotifying(cards.filter((card) => card.display_phase === 'notifying'))}
                        {cards.some(boardColumn) && <div className="flex gap-3 px-2">
                           {boardColumns.map(([column]) => <div className="w-64 shrink-0" key={column}>
                              <IssueGridList issues={cards.filter((card) => boardColumn(card) === column)}
                                 onPeek={onPeek} actionLink={actionLink} />
                           </div>)}
                        </div>}
                     </> : renderLines(cards))}
                     {!closed && renderMemberNavigation(lane)}
                  </section>
               );
            })}
         </div>
      </div>
   );
}
