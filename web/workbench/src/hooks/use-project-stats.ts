import { useEffect, useMemo, useState } from 'react';
import type { WorkbenchData } from '../data/board-data';
import type { BoardPage, Filters, Lane } from '../model/board-model';

export interface ProjectStat {
   total: number;
   active: number;
   blocked: number;
}

const MAX_ROOT_PAGES = 20;
const MAX_MEMBER_PAGES = 20;

const ACTIVE_PHASES = new Set(['running', 'verifying', 'awaiting_parent_receipt', 'reconciling']);
const BLOCKED_PHASES = new Set(['blocked', 'needs_input']);

export function accumulateProjectStats(
   groups: readonly Lane[],
   counts: Map<string, ProjectStat>,
   seen: Set<string>,
) {
   for (const lane of groups) {
      for (const card of [lane.root, ...lane.cards]) {
         const id = card.task_ref ?? card.task_id;
         if (!card.project_id || seen.has(id)) continue;
         seen.add(id);
         const stat = counts.get(card.project_id) ?? { total: 0, active: 0, blocked: 0 };
         stat.total += 1;
         if (ACTIVE_PHASES.has(card.display_phase)) stat.active += 1;
         else if (BLOCKED_PHASES.has(card.display_phase)) stat.blocked += 1;
         counts.set(card.project_id, stat);
      }
   }
}

export function buildProjectStats(groups: readonly Lane[]): Map<string, ProjectStat> {
   const counts = new Map<string, ProjectStat>();
   accumulateProjectStats(groups, counts, new Set<string>());
   return counts;
}

function hasContinuation(page: BoardPage): boolean {
   return Boolean(page.next_cursor) || page.groups.some((lane) => Boolean(lane.next_member_cursor));
}

export function useProjectStats(
   data: WorkbenchData | undefined,
   filters: Filters,
   page: BoardPage | undefined,
   active: boolean,
): Map<string, ProjectStat> {
   const base = useMemo(() => buildProjectStats(page?.groups ?? []), [page]);
   const [aggregated, setAggregated] = useState<{ page: BoardPage; counts: Map<string, ProjectStat> }>();

   useEffect(() => {
      if (!active || !data || !page || !hasContinuation(page)) return;
      const controller = new AbortController();

      async function collect() {
         const counts = new Map<string, ProjectStat>();
         const seen = new Set<string>();
         const pendingMembers: { source?: string; root: string; cursor: string }[] = [];

         const absorb = (groups: readonly Lane[]) => {
            accumulateProjectStats(groups, counts, seen);
            for (const lane of groups) {
               if (lane.next_member_cursor) {
                  pendingMembers.push({
                     source: lane.task_source,
                     root: lane.root_task_id,
                     cursor: lane.next_member_cursor,
                  });
               }
            }
         };

         absorb(page!.groups);
         const seenCursors = new Set<string>();
         let cursor = page!.next_cursor;
         for (let step = 0; cursor && step < MAX_ROOT_PAGES && !seenCursors.has(cursor); step++) {
            seenCursors.add(cursor);
            try {
               const result = await data!.readBoard(filters, { source: filters.board_source, cursor }, undefined, controller.signal);
               if (controller.signal.aborted) return;
               if (!('page' in result)) break;
               absorb(result.page.groups);
               cursor = result.page.next_cursor;
            } catch {
               if (controller.signal.aborted) return;
               break;
            }
         }

         for (const entry of pendingMembers) {
            const seenMemberCursors = new Set<string>();
            let memberCursor: string | null = entry.cursor;
            for (let step = 0; memberCursor && step < MAX_MEMBER_PAGES && !seenMemberCursors.has(memberCursor); step++) {
               seenMemberCursors.add(memberCursor);
               try {
                  const result = await data!.readBoard(
                     filters,
                     { source: entry.source ?? filters.board_source, root: entry.root, memberCursor },
                     undefined,
                     controller.signal,
                  );
                  if (controller.signal.aborted) return;
                  if (!('page' in result)) break;
                  accumulateProjectStats(result.page.groups, counts, seen);
                  const lane = result.page.groups.find(
                     (item) => item.root_task_id === entry.root && item.task_source === entry.source,
                  );
                  memberCursor = lane?.next_member_cursor ?? null;
               } catch {
                  if (controller.signal.aborted) return;
                  break;
               }
            }
         }

         if (!controller.signal.aborted) {
            setAggregated({ page: page!, counts });
         }
      }

      void collect();
      return () => controller.abort();
   }, [active, data, filters, page]);

   return aggregated && aggregated.page === page ? aggregated.counts : base;
}
