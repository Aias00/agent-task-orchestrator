import { ChevronDown, ChevronRight } from 'lucide-react';
import { responsibleLabel } from '@/board-data';
import { gapText, phaseInfo, visibleColumns, type Card, type Lane } from '@/board-model';
import { Button } from '@/components/ui/button';
import { useDisplay } from '@/display-store';
import { IssueGrid, PhaseBadge } from './issue-grid';

function LaneHeader({ lane, collapsed, toggle, onPeek }: {
   lane: Lane; collapsed: boolean; toggle: () => void; onPeek: (card: Card, trigger: HTMLButtonElement) => void;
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
         <span>已通过 {summary.passed}/{summary.child_count}</span>
         <span>命中 {summary.matched_count}/{summary.total_count}</span>
         <span>并发上限 {summary.max_parallel}</span>
         <span>观测活跃 {summary.active_workers ?? '未知'} · 覆盖 {summary.observed_members}/{summary.total_count}</span>
         <span>累计运行 {summary.execution_count}</span>
         {wait && <span>等待 {[wait.task_id, phaseInfo(wait.display_phase)[1], responsibleLabel(wait.responsible), wait.reason].filter(Boolean).join(' · ')}</span>}
         {!!lane.missing_sources?.length && <span title={lane.missing_sources.map(gapText).join('\n')}>观测缺口 {lane.missing_sources.length}</span>}
         <Button aria-haspopup="dialog" size="xs" variant="ghost" onClick={(event) => onPeek(root, event.currentTarget)}>预览父任务</Button>
      </div>
   );
}

export function Board({ groups, selectedPhase, inbox, onPeek, onMembers, memberPage }: {
   groups: Lane[];
   selectedPhase?: string;
   inbox: boolean;
   onPeek: (card: Card, trigger: HTMLButtonElement) => void;
   onMembers: (root: string, next?: string) => void;
   memberPage?: { root: string; loading: boolean; error?: string };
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
            const member = memberPage?.root === lane.root_task_id ? memberPage : undefined;
            const cards = lane.cards.filter((card) => !collapsePassed || card.display_phase !== 'passed');
            return (
               <section key={lane.root_task_id} aria-label={lane.title}>
                  {lane.kind === 'parent' && <LaneHeader lane={lane} collapsed={closed}
                     toggle={() => toggleLane(lane.root_task_id)} onPeek={onPeek} />}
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
                  {!closed && (lane.next_member_cursor || member) && <div className="flex gap-2 items-center px-4 py-2">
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
