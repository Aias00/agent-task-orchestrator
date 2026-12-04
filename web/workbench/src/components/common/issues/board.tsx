import { ChevronDown, ChevronRight } from 'lucide-react';
import { responsibleLabel } from '@/board-data';
import { phaseInfo, visibleColumns, type Card, type Gap, type Lane } from '@/board-model';
import { Button } from '@/components/ui/button';
import { useDisplay } from '@/display-store';
import { cardOrder } from '@/insights-data';
import { IssueGrid, PhaseBadge } from './issue-grid';

type ShowGaps = (gaps: Gap[], lanes: Lane[]) => React.ReactNode;

function LaneHeader({ lane, collapsed, toggle, onPeek, showGaps }: {
   showGaps: ShowGaps; lane: Lane; collapsed: boolean; toggle: () => void; onPeek: (card: Card, trigger: HTMLButtonElement) => void;
}) {
   const Chevron = collapsed ? ChevronRight : ChevronDown;
   const { summary, root } = lane;
   const wait = summary.waiting_on;
   return (
      <div className="flex flex-wrap items-center gap-2 border-b bg-muted/40 px-2 py-1.5 text-xs text-muted-foreground">
         <Button aria-expanded={!collapsed} size="xs" variant="ghost" onClick={toggle} className="text-foreground">
            <Chevron aria-hidden="true" /> {lane.title}
         </Button>
         <PhaseBadge phase={root.display_phase} />
         <span>{root.raw_status === 'completed' ? '已完成' : root.raw_status}</span>
         <span>计划子任务 {summary.child_count} · 已通过 {summary.passed}</span>
         <span>命中 {summary.matched_count}/{summary.total_count}</span>
         <span>并发上限 {summary.max_parallel}</span>
         <span>观测活跃 {summary.active_workers ?? '未知'} · 成员覆盖 {summary.observed_members}/{Math.max(0, summary.total_count - 1)}</span>
         <span>运行 {summary.execution_count} · Worker 启动观测 {summary.worker_starts ?? '未知'}</span>
         {wait && <span>等待 {[wait.task_id, phaseInfo(wait.display_phase)[1], responsibleLabel(wait.responsible), wait.reason].filter(Boolean).join(' · ')}</span>}
         {!!lane.missing_sources?.length && showGaps(lane.missing_sources, [lane])}
         <Button aria-haspopup="dialog" size="xs" variant="ghost" onClick={(event) => onPeek(root, event.currentTarget)}>预览父任务</Button>
      </div>
   );
}

export function Board({ groups, selectedPhase, inbox, onPeek, onMembers, memberPage, showGaps }: {
   showGaps: ShowGaps; groups: Lane[];
   selectedPhase?: string;
   inbox: boolean;
   onPeek: (card: Card, trigger: HTMLButtonElement) => void;
   onMembers: (root: string, next?: string) => void;
   memberPage?: { root: string; loading: boolean; error?: string };
}) {
   const { layout, hide_passed, setHidePassed, collapsed, toggleLane, group_by, sort } = useDisplay();
   const board = layout === 'board' && !inbox;
   const collapsePassed = hide_passed && !inbox && !selectedPhase;
   const compare = (a: Card, b: Card) => cardOrder(a, b, sort);
   const visibleCards = (cards: Card[]) => cards.filter((card) => !collapsePassed || card.display_phase !== 'passed').sort(compare);
   const flat = group_by === 'none' && !inbox;
   const orderedGroups = [...groups].sort((a, b) => compare(a.root, b.root));
   const displayGroups = flat ? groups.map((lane) => lane.kind === 'parent' && lane.root_matched
      ? { ...lane, cards: [lane.root, ...lane.cards] } : lane) : groups;
   const columns = visibleColumns(displayGroups, collapsePassed, selectedPhase);
   const collapsedCount = collapsePassed
      ? displayGroups.reduce((count, lane) => count + lane.cards.filter((card) => card.display_phase === 'passed').length, 0) : 0;
   const grid = { gridTemplateColumns: 'repeat(' + columns.length + ', minmax(14rem, 1fr))' };

   function renderCards(cards: Card[]) {
      return board && columns.length > 0 ? (
         <div className="grid gap-2 px-4 py-2 bg-muted/15" style={grid}>
            {columns.map(([phase]) => <div className="flex flex-col gap-2 min-h-12" key={phase}>
               {cards.filter((card) => phaseInfo(card.display_phase)[0] === phase).map((card) =>
                  <IssueGrid key={card.task_id} card={card} onPeek={onPeek} />)}
            </div>)}
         </div>
      ) : cards.map((card) => <IssueGrid key={card.task_id} card={card} onPeek={onPeek} list />);
   }

   return (
      <div className={board ? 'min-w-max' : 'w-full'}>
         {collapsedCount > 0 && (
            <div className="border-b px-4 py-1.5">
               <Button size="xs" variant="ghost" onClick={() => setHidePassed(false)}>
                  展开已通过项 ({collapsedCount})
               </Button>
            </div>
         )}
         {board && columns.length > 0 && (
            <div className="grid gap-2 px-4 py-2 bg-container sticky top-0 z-10 border-b" style={grid}>
               {columns.map(([phase]) => <div className="px-1" key={phase}><PhaseBadge phase={phase} /></div>)}
            </div>
         )}
         {flat && renderCards(visibleCards(displayGroups.flatMap(({ cards }) => cards)))}
         {orderedGroups.map((lane) => {
            const closed = collapsed.has(lane.root_task_id);
            const member = memberPage?.root === lane.root_task_id ? memberPage : undefined;
            if (flat && !lane.next_member_cursor && !member) return null;
            return (
               <section key={lane.root_task_id} aria-label={lane.title}>
                  {!flat && lane.kind === 'parent' && <LaneHeader showGaps={showGaps} lane={lane} collapsed={closed}
                     toggle={() => toggleLane(lane.root_task_id)} onPeek={onPeek} />}
                  {!flat && !closed && renderCards(visibleCards(lane.cards))}
                  {(flat || !closed) && (lane.next_member_cursor || member) && <div className="flex gap-2 items-center px-4 py-2">
                     {flat && <span className="text-xs">{lane.title}</span>}
                     {member && <Button size="xs" variant="outline" onClick={() => onMembers(lane.root_task_id)}>上一批成员</Button>}
                     {lane.next_member_cursor && <Button size="xs" variant="outline" disabled={member?.loading}
                        onClick={() => onMembers(lane.root_task_id, lane.next_member_cursor!)}>下一批成员</Button>}
                     {member?.error && <p role="status" className="text-xs">{member.error}</p>}
                  </div>}
               </section>
            );
         })}
      </div>
   );
}
