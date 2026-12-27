import { phases, type DisplayPhase } from './board-model.ts';

export const insightsPanelID = 'board-insights';

interface Bucket {
   display_phase: string;
   responsible: string;
   count: number;
}

export interface BoardInsights {
   matching: Bucket[];
   standalone: Bucket[];
   inbox: Bucket[];
}

const responsibleSeries = [
   ['execution_host', '#357bd4'],
   ['parent_scheduler', '#8b5cd1'],
   ['operator', '#d46a2d'],
   ['controller', '#388f7f'],
   ['human', '#d3a323'],
   ['worker', '#5d63dd'],
   ['reviewer', '#bc549b'],
   ['node', '#2c97b1'],
   ['upstream_member', '#5c973a'],
   ['none', '#778496'],
   ['unknown', '#8c6960'],
] as const;

type Series = (typeof responsibleSeries)[number][0];
type ChartPhase = DisplayPhase | 'other';

export function normalizeInsights(value: unknown): BoardInsights | undefined {
   if (!value || typeof value !== 'object') return;
   const { matching, standalone, inbox } = value as Partial<BoardInsights>;
   function valid(buckets: unknown): buckets is Bucket[] {
      if (!Array.isArray(buckets)) return false;
      let total = 0;
      return buckets.every((bucket) => bucket && typeof bucket.display_phase === 'string' &&
         typeof bucket.responsible === 'string' && Number.isSafeInteger(bucket.count) && bucket.count > 0 &&
         Number.isSafeInteger(total += bucket.count));
   }
   if (valid(matching) && valid(standalone) && valid(inbox)) return { matching, standalone, inbox };
}

export function insightsBreakdown(buckets: Bucket[]) {
   const groups = new Map<ChartPhase, { total: number; counts: Map<Series, number> }>();
   const present = new Set<Series>();
   let total = 0;
   for (const bucket of buckets) {
      const phase = phases.find(([id]) => id === bucket.display_phase)?.[0] ?? 'other';
      const responsible = responsibleSeries.find(([id]) => id === bucket.responsible)?.[0] ?? 'unknown';
      const group = groups.get(phase) ?? { total: 0, counts: new Map() };
      group.counts.set(responsible, (group.counts.get(responsible) ?? 0) + bucket.count);
      group.total += bucket.count;
      groups.set(phase, group);
      present.add(responsible);
      total += bucket.count;
   }
   const rows = [...phases.map(([id]) => id), 'other' as const].flatMap((phase) => {
      const group = groups.get(phase);
      return group ? [{ phase, ...group }] : [];
   });
   const series = responsibleSeries.filter(([id]) => present.has(id));
   return { rows, series, total };
}
