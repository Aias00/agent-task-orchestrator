import { ChevronDown, ChevronRight } from 'lucide-react';
import { phaseInfo, visibleColumns, type Card, type Lane } from '@/board-model';
import { Button } from '@/components/ui/button';
import { useDisplay } from '@/display-store';
import { IssueGrid, PhaseBadge } from './issue-grid';

function LaneHeader({ lane, collapsed, toggle }: { lane: Lane; collapsed: boolean; toggle: () => void }) {
   const Chevron = collapsed ? ChevronRight : ChevronDown;
   const status = lane.parent_status === 'notifying' ? '交付通知中'
      : lane.parent_status === 'completed' ? '已完成' : lane.parent_status;

   return (
      <div className="flex flex-wrap items-center gap-2 border-b bg-muted/40 px-2 py-1.5 text-xs text-muted-foreground">
         <Button aria-expanded={!collapsed} size="xs" variant="ghost" onClick={toggle} className="text-foreground">
            <Chevron aria-hidden="true" /> {lane.title}
         </Button>
         {status && <span>{status}</span>}
         {lane.total_count != null && lane.passed_count != null && (
            <span>已通过 {lane.passed_count}/{lane.total_count}</span>
         )}
         {lane.matched_count != null && <span>命中 {lane.matched_count}</span>}
         {lane.parallel_limit != null && <span>并发上限 {lane.parallel_limit}</span>}
         {lane.active_count !== undefined && <span>观测活跃 {lane.active_count ?? '未知'}</span>}
         {!!lane.waiting_for?.length && <span>等待 {lane.waiting_for.join('、')}</span>}
         {!!lane.missing_sources?.length && <span>观测缺口 {lane.missing_sources.join('、')}</span>}
      </div>
   );
}

export function Board({ groups, selectedPhase, inbox, onPeek }: {
   groups: Lane[];
   selectedPhase?: string;
   inbox: boolean;
   onPeek: (card: Card, trigger: HTMLButtonElement) => void;
}) {
   const { layout, hidePassed, setHidePassed, collapsed, toggleLane } = useDisplay();
   const board = layout === 'board' && !inbox;
   const collapsePassed = hidePassed && !inbox && !selectedPhase;
   const columns = visibleColumns(groups, collapsePassed, selectedPhase);
   const collapsedCount = collapsePassed
      ? groups.reduce((count, lane) => count + lane.cards.filter((card) => card.display_phase === 'passed').length, 0) : 0;
   const grid = { gridTemplateColumns: 'repeat(' + columns.length + ', minmax(14rem, 1fr))' };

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
         {groups.map((lane) => {
            const closed = collapsed.has(lane.root_task_id);
            const cards = lane.cards.filter((card) => !collapsePassed || card.display_phase !== 'passed');
            return (
               <section key={lane.root_task_id} aria-label={lane.title}>
                  <LaneHeader lane={lane} collapsed={closed} toggle={() => toggleLane(lane.root_task_id)} />
                  {!closed && (board && columns.length > 0 ? (
                     <div className="grid gap-2 px-4 py-2 bg-muted/15" style={grid}>
                        {columns.map(([phase]) => (
                           <div className="flex flex-col gap-2 min-h-12" key={phase}>
                              {cards.filter((card) => phaseInfo(card.display_phase)[0] === phase).map((card) =>
                                 <IssueGrid key={card.task_id} card={card} onPeek={onPeek} />
                              )}
                           </div>
                        ))}
                     </div>
                  ) : cards.map((card) => <IssueGrid key={card.task_id} card={card} onPeek={onPeek} list />))}
               </section>
            );
         })}
      </div>
   );
}
