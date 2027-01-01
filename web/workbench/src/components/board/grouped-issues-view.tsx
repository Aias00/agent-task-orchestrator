import { executionStatus } from '@/model/execution-labels';
import type { Notice } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import { useMemo, useState } from 'react';
import { ChevronDown, ChevronRight } from 'lucide-react';
import { responsibleLabel } from '@/data/board-data';
import { boardColumn, boardColumns, phaseInfo, sameTask, type Card, type Filters, type Gap, type Lane, type Option } from '@/model/board-model';
import { Button } from '@/components/ui/button';
import type { BrowserDisplay } from '@/model/display-preferences';
import { displayPage, endedColumn } from '@/model/display-model';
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
            <Chevron aria-hidden="true" /> {lane.task_source && <span className="text-muted-foreground">{lane.task_source} ·</span>} {lane.title}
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

export function GroupedIssuesView({ groups, projects, display, selectedPhase, inbox, onPeek, onMembers, memberPage, showGaps, actionLink, expandPassedTasks, pageLoaded, filters, inboxCoverageGap, sourceUnavailable, openAcceptance, selectionResetKey }: {
   showGaps: ShowGaps;
   groups: Lane[];
   projects: Option[];
   display: BrowserDisplay;
   actionLink: ActionLink;
   selectedPhase?: string;
   inbox: boolean;
   pageLoaded: boolean;
   filters: Filters;
   inboxCoverageGap: boolean;
   sourceUnavailable: boolean;
   openAcceptance?: () => void;
   expandPassedTasks: () => void;
   onPeek: IssueProps['onPeek'];
   onMembers: (lane: Lane, next?: string) => void;
   memberPage?: { source?: string; root: string; loading: boolean; error?: Notice };
   selectionResetKey?: string;
}) {
   const { t, locale, formatNotice } = useLocale();
   const [collapsed, setCollapsed] = useState<ReadonlySet<string>>(() => new Set());
   const [endedExpanded, setEndedExpanded] = useState(false);
   const { group_by, layout } = display;
   const board = layout === 'board';
   const flat = group_by === 'none';
   const { cards: shown, sections, ordered, showMembers, parentSummaries, collapsedCount } = useMemo(
      () => displayPage(groups, display, inbox, selectedPhase, locale),
      [groups, display, inbox, selectedPhase, locale]
   );
   const columns = useMemo(() => boardColumns.map(([column, name]) => ({
      column, name: t(name), issues: shown.filter((card) => boardColumn(card) === column),
   })), [shown, t]);
   const endedCards = useMemo(() => (flat ? shown : sections.flatMap(({ lane, cards }) =>
      !inbox && lane?.kind === 'parent' && collapsed.has(lane.root_task_ref ?? lane.root_task_id) ? [] : cards))
      .filter((card) => boardColumn(card) === 'ended'), [flat, shown, sections, inbox, collapsed]);
   const ended = useMemo(() => endedColumn(endedCards, endedExpanded), [endedCards, endedExpanded]);
   const visibleEnded = useMemo(() => new Set(ended.visible.map(card => card.task_ref ?? card.task_id)), [ended.visible]);
   const endedToggle = ended.overflow > 0 && <Button type="button" size="xs" variant="ghost"
      aria-expanded={endedExpanded} onClick={() => setEndedExpanded((expanded) => !expanded)}>
      {t(endedExpanded ? 'collapseEnded' : 'expandEnded', { count: ended.overflow })}
   </Button>;
   const { passed, stopped } = useMemo(() => {
      let p = 0, s = 0;
      for (const card of shown) {
         if (card.display_phase === 'passed') p += 1;
         else if (card.display_phase === 'stopped') s += 1;
      }
      return { passed: p, stopped: s };
   }, [shown]);
   const outsideColumns = (cards: Card[]) => cards.filter((card) =>
      card.display_phase === 'notifying' || inbox && boardColumn(card) === null);
   const outsideShown = useMemo(() => shown.filter((card) =>
      card.display_phase === 'notifying' || inbox && boardColumn(card) === null), [shown, inbox]);
   const memberPages = showMembers ? ordered.filter((lane) => lane.next_member_cursor || memberPage?.root === lane.root_task_id && memberPage.source === lane.task_source) : [];
   const sectionLanes = new Set(sections.flatMap(({ lane }) => lane ? [lane.root_task_ref ?? lane.root_task_id] : []));
   const endedCounts = (passed > 0 || stopped > 0) &&
      <span className="shrink-0 text-xs text-muted-foreground">{t('endedCounts', { passed, stopped })}</span>;
   const cardAction = (card: Card) => inbox ? undefined : actionLink(card);
   const emptyState = pageLoaded && !shown.length && !collapsedCount && (
      <div className="space-y-2 px-4 py-5 text-sm text-muted-foreground">
         <p role="status">{inbox && t('inboxCoverage') + ' '}{t(inbox ? 'noAnswerableQuestions' : 'noTasks')}</p>
         {inbox && <p className="break-words text-xs">{[
            filters.project_id && t('project') + ' · ' + filters.project_id,
            filters.display_phase && t('executionPhase') + ' · ' + t(phaseInfo(filters.display_phase)[1]),
            filters.responsible && t('responsible') + ' · ' + responsibleLabel(filters.responsible, t),
            filters.node && t('node') + ' · ' + filters.node,
            filters.search && t('search') + ' · ' + filters.search,
         ].filter(Boolean).join(' / ')}</p>}
         {inbox && inboxCoverageGap && <p>{t(sourceUnavailable ? 'inboxSourceOffline' : 'inboxSourcesMissing')}</p>}
         {inbox && openAcceptance && <Button size="xs" variant="outline" onClick={openAcceptance}>{t('inspectAcceptance')}</Button>}
      </div>
   );

   function renderLines(cards: Card[]) {
      return cards.map((card) => {
         const action = cardAction(card);
         return <div key={card.task_ref ?? card.task_id} className="flex items-center">
            <IssueLine card={card} onPeek={onPeek} display={display} />
            {action && <a href={action.href} className="max-w-2/5 break-words px-2 text-xs underline underline-offset-2">{action.label}</a>}
         </div>;
      });
   }

   function laneLabel(lane: Lane) {
      return inbox && !lane.cards.some((card) => sameTask(card, lane.root))
         ? t('parentTaskGroup', { id: lane.root_task_id }) : lane.title;
   }

   function renderMemberNavigation(lane: Lane, showTitle = true) {
      const member = memberPage?.root === lane.root_task_id && memberPage.source === lane.task_source ? memberPage : undefined;
      const title = laneLabel(lane);
      return (
         <nav aria-label={t('memberPagination', { title })} className="flex flex-wrap items-center gap-2 px-3 py-2">
            {showTitle && <span className="text-xs">{title}</span>}
            {member && <Button size="xs" variant="outline" onClick={() => onMembers(lane)}>{t('previousMembers')}</Button>}
            {lane.next_member_cursor && <Button size="xs" variant="outline" disabled={member?.loading}
               onClick={() => onMembers(lane, lane.next_member_cursor!)}>{t('nextMembers')}</Button>}
            {member?.error && <p role="status" className="text-xs">{formatNotice(member.error)}</p>}
         </nav>
      );
   }

   const expandPassed = collapsedCount > 0 && (
      <div className="border-b px-3 py-1.5">
         <Button size="xs" variant="ghost" onClick={expandPassedTasks}>
            {t('expandPassed', { count: collapsedCount })}
         </Button>
      </div>
   );

   if (board && flat) {
      const visibleIds = new Set(columns.flatMap(({ column, issues }) =>
         (column === 'ended' ? ended.visible : issues).map((card) => card.task_ref ?? card.task_id)));
      return (
         <div className="flex min-h-0 flex-1 flex-col">
            {expandPassed}
            {emptyState}
            {outsideShown.length > 0 && <div className="max-h-24 shrink-0 overflow-y-auto">{renderLines(outsideShown)}</div>}
            <BoardSelection visibleIds={visibleIds} resetKey={selectionResetKey}>{(selected) => (
               <div className="flex h-full min-w-max gap-3 px-2 py-2">
                  {columns.map(({ column, name, issues }) => (
                     <GroupIssues key={column} column={column} name={name} count={issues.length}
                        issues={column === 'ended' ? ended.visible : issues} control={column === 'ended' && endedToggle}
                        onPeek={onPeek} actionLink={cardAction} display={display} parentSummaries={parentSummaries} selected={selected}>
                        {column === 'ended' && endedCounts}
                     </GroupIssues>
                  ))}
               </div>
            )}</BoardSelection>
            {memberPages.length > 0 && <div className="max-h-24 shrink-0 overflow-y-auto border-t">
               {memberPages.map((lane) => <div key={lane.root_task_ref ?? lane.root_task_id}>{renderMemberNavigation(lane)}</div>)}
            </div>}
         </div>
      );
   }

   function sectionName(key: string | null, lane?: Lane) {
      if (lane) return laneLabel(lane);
      if (key === null) return undefined;
      if (group_by === 'project') return key ? projects.find(({ id }) => id === key)?.label ?? key : t('noProject');
      return key ? responsibleLabel(key, t) : t('unknown');
   }

   function toggleLane(id: string) {
      setCollapsed((current) => {
         const next = new Set(current);
         if (!next.delete(id)) next.add(id);
         return next;
      });
   }

   return (
      <div className="min-h-0 flex-1 overflow-auto" role="region"
         aria-label={t(!board ? 'taskList' : group_by === 'parent' ? 'parentBoard' : 'phaseBoard')} tabIndex={0}>
         <div className={board ? 'min-w-max' : 'w-full'}>
            {expandPassed}
            {board && (
               <div className="sticky top-0 z-10 flex gap-3 bg-container px-2 pt-2">
                  {columns.map(({ column, name, issues }) => <div className="w-64 shrink-0" key={column}>
                     <GroupHeader column={column} name={name} count={issues.length}>
                        {column === 'ended' && endedCounts}
                     </GroupHeader>
                     {column === 'ended' && endedToggle}
                  </div>)}
               </div>
            )}
            {emptyState}
            {sections.map(({ key, lane, cards }) => {
               const name = key !== null ? sectionName(key, lane) : undefined;
               const parent = lane?.kind === 'parent' && !inbox ? lane : undefined;
               const closed = parent && collapsed.has(parent.root_task_ref ?? parent.root_task_id);
               return (
                  <section key={lane?.root_task_ref ?? lane?.root_task_id ?? key ?? 'flat'} aria-label={name}>
                     {parent ? <LaneHeader showGaps={showGaps} lane={parent} collapsed={Boolean(closed)}
                        toggle={() => toggleLane(parent.root_task_ref ?? parent.root_task_id)} onPeek={onPeek} /> : name &&
                        <h3 className="border-b bg-container px-3 py-2 text-xs font-medium">{name}</h3>}
                     {!closed && (board ? <>
                        {renderLines(outsideColumns(cards))}
                        {cards.some(boardColumn) && <div className="flex gap-3 px-2">
                           {boardColumns.map(([column]) => <div className="w-64 shrink-0" key={column}>
                              <IssueGridList issues={cards.filter((card) => boardColumn(card) === column &&
                                 (column !== 'ended' || visibleEnded.has(card.task_ref ?? card.task_id)))}
                                 onPeek={onPeek} actionLink={cardAction} display={display} parentSummaries={parentSummaries} />
                           </div>)}
                        </div>}
                     </> : renderLines(cards))}
                     {!closed && lane && memberPages.includes(lane) && renderMemberNavigation(lane, false)}
                  </section>
               );
            })}
            {memberPages.filter(lane => !sectionLanes.has(lane.root_task_ref ?? lane.root_task_id)).map((lane) => (
               <div key={lane.root_task_ref ?? lane.root_task_id}>{renderMemberNavigation(lane)}</div>
            ))}
         </div>
      </div>
   );
}
