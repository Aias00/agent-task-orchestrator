import type { GitHubActivity, GitHubHeatmapDay, GitHubItem, GitHubProjectItem } from '../../board-data.ts';

export type HeatDimension = 'all' | 'commits' | 'prIssue';
export type GitHubTab = 'overview' | 'items' | 'repositories';
export type ItemTypeFilter = 'all' | 'pr' | 'issue';
export type ItemStateFilter = 'all' | 'OPEN' | 'MERGED' | 'CLOSED';

export interface ColorPreset {
   id: string;
   hex: string;
}

export const COLOR_PRESETS: readonly ColorPreset[] = [
   { id: 'blue', hex: '#3B82F6' },
   { id: 'emerald', hex: '#10B981' },
   { id: 'indigo', hex: '#6366F1' },
   { id: 'purple', hex: '#8B5CF6' },
   { id: 'teal', hex: '#14B8A6' },
   { id: 'amber', hex: '#F59E0B' },
   { id: 'rose', hex: '#F43F5E' },
   { id: 'slate', hex: '#64748B' },
];

const NAMED_COLORS: Record<string, string> = {
   blue: '#3B82F6',
   green: '#10B981',
   emerald: '#10B981',
   red: '#EF4444',
   rose: '#F43F5E',
   purple: '#8B5CF6',
   violet: '#8B5CF6',
   yellow: '#EAB308',
   amber: '#F59E0B',
   orange: '#F97316',
   pink: '#EC4899',
   gray: '#64748B',
   grey: '#64748B',
   slate: '#64748B',
   teal: '#14B8A6',
   cyan: '#06B6D4',
   indigo: '#6366F1',
};

export const DEFAULT_REPO_COLOR = '#10B981';

export function resolveRepoColor(tag: string): string {
   const value = tag.trim();
   if (/^#[0-9a-fA-F]{3,8}$/.test(value)) return value;
   return NAMED_COLORS[value.toLowerCase()] ?? DEFAULT_REPO_COLOR;
}

export function isoDate(value: Date): string {
   const month = String(value.getMonth() + 1).padStart(2, '0');
   const day = String(value.getDate()).padStart(2, '0');
   return `${value.getFullYear()}-${month}-${day}`;
}

export function safeExternalUrl(value: string): string | undefined {
   return /^https?:\/\//i.test(value) ? value : undefined;
}

export function heatLevel(count: number): 0 | 1 | 2 | 3 | 4 {
   if (count <= 0) return 0;
   if (count === 1) return 1;
   if (count <= 3) return 2;
   if (count <= 6) return 3;
   return 4;
}

export function heatCountForDimension(day: GitHubHeatmapDay | undefined, dimension: HeatDimension): number {
   if (!day) return 0;
   if (dimension === 'commits') return day.commits;
   if (dimension === 'prIssue') return day.prs + day.issues;
   return day.count;
}

export function activityMatchesDimension(activity: GitHubActivity, dimension: HeatDimension): boolean {
   if (dimension === 'commits') return activity.activity_type === 'commit';
   if (dimension === 'prIssue') return activity.activity_type !== 'commit';
   return true;
}

export interface HeatCell {
   date: string;
   inYear: boolean;
   day?: GitHubHeatmapDay;
}

export interface HeatMonthColumn {
   month: number;
   col: number;
}

export interface HeatGridLayout {
   cells: HeatCell[];
   weeks: number;
   monthCols: HeatMonthColumn[];
}

export function buildHeatmapGrid(year: number, heatmap: readonly GitHubHeatmapDay[]): HeatGridLayout {
   const safeYear = Number.isFinite(year) ? Math.min(2100, Math.max(2008, Math.trunc(year))) : 2026;
   const jan1 = new Date(Date.UTC(safeYear, 0, 1));
   const startOffset = (jan1.getUTCDay() + 6) % 7;
   const start = new Date(Date.UTC(safeYear, 0, 1 - startOffset));
   const dec31 = new Date(Date.UTC(safeYear, 11, 31));
   const endOffset = (dec31.getUTCDay() + 6) % 7;
   const end = new Date(Date.UTC(safeYear, 11, 31 + (6 - endOffset)));
   const totalDays = Math.round((end.getTime() - start.getTime()) / 86400000) + 1;
   const weeks = Math.round(totalDays / 7);
   const byDate = new Map(heatmap.map((day) => [day.date, day]));
   const cells: HeatCell[] = [];
   for (let i = 0; i < totalDays; i++) {
      const current = new Date(start.getTime() + i * 86400000);
      const cellDate = current.toISOString().slice(0, 10);
      const inYear = current.getUTCFullYear() === safeYear;
      cells.push({ date: cellDate, inYear, day: inYear ? byDate.get(cellDate) : undefined });
   }
   const monthCols: HeatMonthColumn[] = [];
   for (let month = 0; month < 12; month++) {
      const first = new Date(Date.UTC(safeYear, month, 1));
      const diff = Math.round((first.getTime() - start.getTime()) / 86400000);
      monthCols.push({ month: month + 1, col: Math.floor(diff / 7) });
   }
   return { cells, weeks, monthCols };
}

export function filterTrackedItems(
   items: readonly GitHubItem[],
   query: string,
   typeFilter: ItemTypeFilter,
   stateFilter: ItemStateFilter,
): GitHubItem[] {
   const needle = query.trim().toLowerCase();
   return items.filter((item) => {
      if (typeFilter !== 'all' && item.item_type !== typeFilter) return false;
      if (stateFilter !== 'all' && item.state !== stateFilter) return false;
      if (!needle) return true;
      const haystack = [
         `#${item.number}`,
         String(item.number),
         item.title,
         item.author,
         item.repo_full_name,
         ...(item.labels ?? []),
      ].join(' ').toLowerCase();
      return haystack.includes(needle);
   });
}

export interface ProjectStatusGroup {
   status: string;
   cards: GitHubProjectItem[];
}

export interface GroupedProject {
   id: string;
   title: string;
   groups: ProjectStatusGroup[];
}

export function groupProjectItems(
   items: readonly GitHubProjectItem[],
   unnamedLabel: string,
   ungroupedLabel: string,
): GroupedProject[] {
   const map = new Map<string, { id: string; title: string; columns: Map<string, GitHubProjectItem[]> }>();
   for (const item of items) {
      const key = item.project_id || item.project_title || unnamedLabel;
      let project = map.get(key);
      if (!project) {
         project = { id: key, title: item.project_title || unnamedLabel, columns: new Map() };
         map.set(key, project);
      }
      const status = item.status_name || ungroupedLabel;
      const list = project.columns.get(status) ?? [];
      list.push(item);
      project.columns.set(status, list);
   }
   return [...map.values()].map((project) => ({
      id: project.id,
      title: project.title,
      groups: [...project.columns.entries()].map(([status, cards]) => ({ status, cards })),
   }));
}

export function formatClock(iso: string): string {
   const date = new Date(iso);
   if (Number.isNaN(date.getTime())) return '';
   return `${String(date.getHours()).padStart(2, '0')}:${String(date.getMinutes()).padStart(2, '0')}`;
}

export function formatShortDateTime(iso: string): string {
   const date = new Date(iso);
   if (Number.isNaN(date.getTime())) return iso;
   return `${date.getMonth() + 1}-${String(date.getDate()).padStart(2, '0')} ${formatClock(iso)}`;
}

export function formatWeekday(dateStr: string, locale: string): string {
   const [y, m, d] = dateStr.split('-').map(Number);
   if (!y || !m || !d) return '';
   try {
      return new Intl.DateTimeFormat(locale, { weekday: 'short' }).format(new Date(y, m - 1, d));
   } catch {
      return '';
   }
}

export function formatMonthShort(year: number, month: number, locale: string): string {
   try {
      return new Intl.DateTimeFormat(locale, { month: 'short' }).format(new Date(year, month - 1, 1));
   } catch {
      return String(month);
   }
}
