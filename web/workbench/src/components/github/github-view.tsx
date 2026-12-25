import { useCallback, useEffect, useMemo, useState } from 'react';
import type { MouseEvent } from 'react';
import {
   Activity, AlertCircle, CalendarDays, CheckCircle2, CircleDot, ExternalLink, GitMerge, GitPullRequest,
   GitPullRequestClosed, GitPullRequestDraft, Layers, Plus, RefreshCw, Trash2, X,
} from 'lucide-react';
import { useLocale } from '@/locale-provider';
import { errorNotice, type Notice, type Translate } from '@/locale';
import type {
   GitHubActivity, GitHubBoard, GitHubHeatmapDay, GitHubItem, GitHubProjectItem, GitHubRepo, WorkbenchData,
} from '@/board-data';

type Dimension = 'all' | 'commits' | 'prIssue';
type LowerTab = 'daily' | 'tasks' | 'repos';
type TaskSubTab = 'projects' | 'pr' | 'issue';

interface Tip {
   text: string;
   x: number;
   y: number;
   below: boolean;
}

interface DailyGroup {
   repoFullName: string;
   activities: GitHubActivity[];
   total: number;
   firstTime: string;
   lastTime: string;
}

const DIMENSIONS: readonly { key: Dimension; label: 'ghAllActivity' | 'ghCommits' | 'ghPrIssue' }[] = [
   { key: 'all', label: 'ghAllActivity' },
   { key: 'commits', label: 'ghCommits' },
   { key: 'prIssue', label: 'ghPrIssue' },
];

const LOWER_TABS: readonly { key: LowerTab; label: 'ghTabDaily' | 'ghTabTasks' | 'githubRepositories' }[] = [
   { key: 'daily', label: 'ghTabDaily' },
   { key: 'tasks', label: 'ghTabTasks' },
   { key: 'repos', label: 'githubRepositories' },
];

const TASK_TABS: readonly { key: TaskSubTab; label: 'ghSubProjects' | 'ghSubPr' | 'ghSubIssue' }[] = [
   { key: 'projects', label: 'ghSubProjects' },
   { key: 'pr', label: 'ghSubPr' },
   { key: 'issue', label: 'ghSubIssue' },
];

const HEAT_COLORS = ['#EBEDF0', '#E6F4EA', '#A8DAB5', '#5BB974', '#2E7D32'];
const HEAT_COLORS_DARK = ['#21262D', '#0E4429', '#006D32', '#26A641', '#39D353'];
const DEFAULT_REPO_COLOR = '#5BB974';
const NAMED_COLORS: Record<string, string> = {
   blue: '#3B82F6', green: '#5BB974', red: '#DC2626', purple: '#7E22CE', yellow: '#B45309',
   orange: '#EA580C', pink: '#DB2777', gray: '#6B7280', grey: '#6B7280', teal: '#0D9488', indigo: '#4338CA',
};

function useDarkTheme() {
   const [dark, setDark] = useState(() => typeof document !== 'undefined' && document.documentElement.classList.contains('dark'));
   useEffect(() => {
      const root = document.documentElement;
      const sync = () => setDark(root.classList.contains('dark'));
      sync();
      const observer = new MutationObserver(sync);
      observer.observe(root, { attributes: true, attributeFilter: ['class'] });
      return () => observer.disconnect();
   }, []);
   return dark;
}

function isoDate(value: Date) {
   const month = String(value.getMonth() + 1).padStart(2, '0');
   const day = String(value.getDate()).padStart(2, '0');
   return `${value.getFullYear()}-${month}-${day}`;
}

function newKey() {
   if (typeof crypto !== 'undefined' && 'randomUUID' in crypto) return crypto.randomUUID();
   return `${Date.now()}-${Math.random().toString(36).slice(2)}`;
}

function safeUrl(value: string): string | undefined {
   return /^https?:\/\//i.test(value) ? value : undefined;
}

function repoColor(tag: string) {
   const value = tag.trim();
   if (/^#[0-9a-fA-F]{3,8}$/.test(value)) return value;
   return NAMED_COLORS[value.toLowerCase()] ?? DEFAULT_REPO_COLOR;
}

function formatClock(iso: string) {
   const date = new Date(iso);
   if (Number.isNaN(date.getTime())) return '';
   return `${String(date.getHours()).padStart(2, '0')}:${String(date.getMinutes()).padStart(2, '0')}`;
}

function formatDateTime(iso: string) {
   const date = new Date(iso);
   if (Number.isNaN(date.getTime())) return iso;
   return `${date.getMonth() + 1}-${String(date.getDate()).padStart(2, '0')} ${formatClock(iso)}`;
}

function weekdayLabel(dateStr: string, locale: string) {
   const [year, month, day] = dateStr.split('-').map(Number);
   if (!year || !month || !day) return '';
   try {
      return new Intl.DateTimeFormat(locale, { weekday: 'short' }).format(new Date(year, month - 1, day));
   } catch {
      return '';
   }
}

function monthLabel(year: number, month: number, locale: string) {
   try {
      return new Intl.DateTimeFormat(locale, { month: 'short' }).format(new Date(year, month - 1, 1));
   } catch {
      return String(month);
   }
}

function relativeTime(iso: string, t: Translate) {
   if (!iso) return '';
   const time = new Date(iso).getTime();
   if (Number.isNaN(time)) return '';
   const minutes = Math.floor(Math.max(0, Date.now() - time) / 60000);
   if (minutes < 1) return t('ghJustNow');
   if (minutes < 60) return t('ghMinutesAgo', { count: minutes });
   const hours = Math.floor(minutes / 60);
   if (hours < 24) return t('ghHoursAgo', { count: hours });
   const days = Math.floor(hours / 24);
   if (days < 30) return t('ghDaysAgo', { count: days });
   if (days < 365) return t('ghMonthsAgo', { count: Math.floor(days / 30) });
   return t('ghYearsAgo', { count: Math.floor(days / 365) });
}

function levelForCount(count: number) {
   if (count <= 0) return 0;
   if (count === 1) return 1;
   if (count <= 3) return 2;
   if (count <= 6) return 3;
   return 4;
}

function heatCount(day: GitHubHeatmapDay | undefined, dimension: Dimension) {
   if (!day) return 0;
   if (dimension === 'commits') return day.commits;
   if (dimension === 'prIssue') return day.prs + day.issues;
   return day.count;
}

function activityMatches(activity: GitHubActivity, dimension: Dimension) {
   if (dimension === 'commits') return activity.activity_type === 'commit';
   if (dimension === 'prIssue') return activity.activity_type !== 'commit';
   return true;
}

function activityMeta(type: string): { label: string; className: string } {
   switch (type) {
      case 'commit':
         return { label: 'Commit', className: 'bg-[#E6F4EA] dark:bg-[#12351F] text-[#2E7D32] dark:text-[#56D364]' };
      case 'pr':
      case 'pr_opened':
      case 'pr_merged':
         return { label: 'PR', className: 'bg-[#EEF2FF] dark:bg-[#1A2D4D] text-[#4338CA] dark:text-[#79C0FF]' };
      case 'issue':
      case 'issue_opened':
      case 'issue_closed':
         return { label: 'Issue', className: 'bg-[#FEF3C7] dark:bg-[#3E2B12] text-[#B45309] dark:text-[#F2CC60]' };
      default:
         return { label: type, className: 'bg-gray-100 dark:bg-[#2A2C31] text-gray-600 dark:text-[#B1BAC4]' };
   }
}

function itemStateLabel(item: GitHubItem, t: Translate) {
   if (item.item_type === 'pr' && item.is_draft) return t('ghStateDraft');
   switch (item.state) {
      case 'OPEN':
         return t('ghStateOpen');
      case 'MERGED':
         return t('ghStateMerged');
      case 'CLOSED':
         return t('ghStateClosed');
      default:
         return item.state || t('ghStateOpen');
   }
}

function itemStateClass(item: GitHubItem) {
   if (item.item_type === 'pr' && item.is_draft) return 'bg-gray-100 dark:bg-[#2A2C31] text-gray-600 dark:text-[#B1BAC4]';
   switch (item.state) {
      case 'OPEN':
         return 'bg-[#E6F4EA] dark:bg-[#12351F] text-[#2E7D32] dark:text-[#56D364]';
      case 'MERGED':
         return 'bg-[#F3E8FF] dark:bg-[#2B1F4A] text-[#7E22CE] dark:text-[#D2A8FF]';
      case 'CLOSED':
         return 'bg-[#FEE2E2] dark:bg-[#3B1D1D] text-[#B91C1C] dark:text-[#F85149]';
      default:
         return 'bg-gray-100 dark:bg-[#2A2C31] text-gray-600 dark:text-[#B1BAC4]';
   }
}

function StateIcon({ item }: { item: GitHubItem }) {
   if (item.item_type === 'issue') {
      return item.state === 'CLOSED'
         ? <CheckCircle2 className="h-4 w-4 shrink-0 text-[#7E22CE] dark:text-[#D2A8FF]" />
         : <CircleDot className="h-4 w-4 shrink-0 text-[#2E7D32] dark:text-[#56D364]" />;
   }
   if (item.is_draft) return <GitPullRequestDraft className="h-4 w-4 shrink-0 text-gray-400 dark:text-[#8B949E]" />;
   if (item.state === 'MERGED') return <GitMerge className="h-4 w-4 shrink-0 text-[#7E22CE] dark:text-[#D2A8FF]" />;
   if (item.state === 'CLOSED') return <GitPullRequestClosed className="h-4 w-4 shrink-0 text-[#DC2626] dark:text-[#F85149]" />;
   return <GitPullRequest className="h-4 w-4 shrink-0 text-[#2E7D32] dark:text-[#56D364]" />;
}

function TrackedRow({ item, t, onOpen }: { item: GitHubItem; t: Translate; onOpen: (url: string) => void }) {
   const href = safeUrl(item.url);
   return (
      <button type="button" disabled={!href} onClick={() => href && onOpen(href)}
         className="group flex w-full items-start gap-3 px-4 py-3 text-left transition-colors hover:bg-gray-50 dark:hover:bg-white/5 disabled:cursor-default disabled:hover:bg-transparent">
         <span className="pt-0.5"><StateIcon item={item} /></span>
         <div className="min-w-0 flex-1">
            <div className="flex items-center gap-1.5">
               <span className="shrink-0 font-mono text-xs text-gray-400 dark:text-[#8B949E]">#{item.number}</span>
               <span className="truncate text-sm font-medium text-[#111827] dark:text-[#F3F4F6]">{item.title}</span>
            </div>
            <div className="mt-1.5 flex flex-wrap items-center gap-1.5 text-[11px] text-gray-400 dark:text-[#8B949E]">
               <span className="truncate">{item.repo_full_name}</span>
               <span className="text-gray-300 dark:text-[#3A3D44]">·</span>
               <span className={`rounded-md px-1.5 py-0.5 font-medium leading-none ${itemStateClass(item)}`}>
                  {itemStateLabel(item, t)}
               </span>
               {item.labels.slice(0, 3).map((label) => (
                  <span key={label} className="rounded-md bg-[#F3E8FF] dark:bg-[#2B1F4A] px-1.5 py-0.5 font-medium leading-none text-[#7E22CE] dark:text-[#D2A8FF]">{label}</span>
               ))}
               {item.author && <><span className="text-gray-300 dark:text-[#3A3D44]">·</span><span>{item.author}</span></>}
            </div>
         </div>
         <div className="flex shrink-0 items-center gap-2 text-[11px] text-gray-400 dark:text-[#8B949E]">
            <span className="tabular-nums">{relativeTime(item.updated_at, t)}</span>
            <ExternalLink className="h-3.5 w-3.5 text-gray-300 dark:text-[#3A3D44] opacity-0 transition-opacity group-hover:opacity-100" />
         </div>
      </button>
   );
}

function FallbackItem({ item, t, onOpen }: { item: GitHubItem; t: Translate; onOpen: (url: string) => void }) {
   const href = safeUrl(item.url);
   return (
      <button type="button" disabled={!href} onClick={() => href && onOpen(href)}
         className="w-full rounded-lg border border-[#E5E7EB] dark:border-[#2A2C31] bg-white dark:bg-[#18191C] p-2.5 text-left transition-colors hover:border-[#D1D5DB] dark:hover:border-[#484F58] disabled:cursor-default">
         <div className="flex items-center gap-1 text-[11px] text-gray-400 dark:text-[#8B949E]">
            <span className="truncate">{item.repo_full_name}</span>
            <span className="font-mono">#{item.number}</span>
         </div>
         <div className="mt-1 line-clamp-2 text-[13px] leading-snug text-[#111827] dark:text-[#F3F4F6]">{item.title}</div>
         <div className="mt-1.5 flex items-center justify-between gap-2 text-[11px] text-gray-400 dark:text-[#8B949E]">
            <span className={`rounded-md px-1.5 py-0.5 font-medium leading-none ${itemStateClass(item)}`}>{itemStateLabel(item, t)}</span>
            <span className="shrink-0 tabular-nums">{relativeTime(item.updated_at, t)}</span>
         </div>
      </button>
   );
}

function ProjectBoard({ items, t, onOpen }: { items: GitHubProjectItem[]; t: Translate; onOpen: (url: string) => void }) {
   const projects = useMemo(() => {
      const map = new Map<string, { title: string; columns: Map<string, GitHubProjectItem[]> }>();
      for (const item of items) {
         const key = item.project_id || item.project_title;
         let project = map.get(key);
         if (!project) {
            project = { title: item.project_title || t('ghUnnamedProject'), columns: new Map() };
            map.set(key, project);
         }
         const status = item.status_name || t('ghUngrouped');
         const list = project.columns.get(status) ?? [];
         list.push(item);
         project.columns.set(status, list);
      }
      return [...map.values()];
   }, [items, t]);

   return (
      <div className="space-y-5">
         {projects.map((project) => (
            <div key={project.title}>
               <div className="mb-2 flex items-center gap-2">
                  <Layers className="h-3.5 w-3.5 text-gray-400 dark:text-[#8B949E]" />
                  <span className="text-sm font-semibold text-[#111827] dark:text-[#F3F4F6]">{project.title}</span>
               </div>
               <div className="flex gap-3 overflow-x-auto pb-1">
                  {[...project.columns.entries()].map(([status, cards]) => (
                     <div key={status} className="flex w-[240px] shrink-0 flex-col rounded-xl border border-[#E5E7EB] dark:border-[#2A2C31] bg-[#F9FAFB] dark:bg-[#1E2024] p-2.5">
                        <div className="mb-2 flex items-center justify-between">
                           <span className="text-xs font-semibold text-gray-600 dark:text-[#B1BAC4]">{status}</span>
                           <span className="rounded-full border border-[#E5E7EB] dark:border-[#2A2C31] bg-white dark:bg-[#18191C] px-1.5 py-0.5 text-[11px] tabular-nums text-gray-500 dark:text-[#9CA3AF]">{cards.length}</span>
                        </div>
                        <div className="space-y-2">
                           {cards.map((card) => {
                              const href = safeUrl(card.url);
                              const isPr = card.content_type === 'PullRequest' || card.content_type === 'PULL_REQUEST';
                              return (
                                 <button key={card.id} type="button" disabled={!href} onClick={() => href && onOpen(href)}
                                    className="w-full rounded-lg border border-[#E5E7EB] dark:border-[#2A2C31] bg-white dark:bg-[#18191C] p-2.5 text-left transition-colors hover:border-[#D1D5DB] dark:hover:border-[#484F58] disabled:cursor-default">
                                    <div className="flex items-center gap-1 text-[11px] text-gray-400 dark:text-[#8B949E]">
                                       {isPr ? <GitPullRequest className="h-3 w-3" /> : <CircleDot className="h-3 w-3" />}
                                       <span className="truncate">{card.repo_full_name || t('ghUnassignedRepo')}</span>
                                       {card.content_number > 0 && <span className="font-mono">#{card.content_number}</span>}
                                    </div>
                                    <div className="mt-1 line-clamp-2 text-[13px] leading-snug text-[#111827] dark:text-[#F3F4F6]">{card.title}</div>
                                    <div className="mt-1.5 flex flex-wrap items-center gap-1.5 text-[11px] text-gray-400 dark:text-[#8B949E]">
                                       {card.priority && <span className="rounded bg-[#FEF3C7] dark:bg-[#3E2B12] px-1.5 py-0.5 leading-none text-[#B45309] dark:text-[#F2CC60]">{card.priority}</span>}
                                       {card.iteration && <span className="rounded bg-[#EEF2FF] dark:bg-[#1A2D4D] px-1.5 py-0.5 leading-none text-[#4338CA] dark:text-[#79C0FF]">{card.iteration}</span>}
                                       <span className="ml-auto tabular-nums">{relativeTime(card.updated_at, t)}</span>
                                    </div>
                                 </button>
                              );
                           })}
                        </div>
                     </div>
                  ))}
               </div>
            </div>
         ))}
      </div>
   );
}

function RepoGroupCard({ group, color, t, onOpen }: { group: DailyGroup; color: string; t: Translate; onOpen: (url: string) => void }) {
   const range = group.firstTime === group.lastTime ? group.firstTime : `${group.firstTime} ~ ${group.lastTime}`;
   return (
      <div className="overflow-hidden rounded-xl border border-[#E5E7EB] dark:border-[#2A2C31] bg-white dark:bg-[#18191C]">
         <div className="flex items-center justify-between gap-3 border-b border-[#E5E7EB] dark:border-[#2A2C31] bg-[#F9FAFB] dark:bg-[#1E2024] px-4 py-2.5">
            <div className="flex min-w-0 items-center gap-2">
               <span className="h-2 w-2 shrink-0 rounded-full" style={{ backgroundColor: color }} />
               <span className="truncate text-[13px] font-medium text-[#111827] dark:text-[#F3F4F6]">{group.repoFullName}</span>
            </div>
            <div className="flex shrink-0 items-center gap-2 text-[11px] text-gray-400 dark:text-[#8B949E]">
               <span className="rounded-md border border-[#E5E7EB] dark:border-[#2A2C31] bg-white dark:bg-[#18191C] px-1.5 py-0.5 font-medium text-gray-600 dark:text-[#B1BAC4]">
                  {t('ghTimesCount', { count: group.total })}
               </span>
               <span className="tabular-nums">{range}</span>
            </div>
         </div>
         <div className="divide-y divide-[#F1F3F5] dark:divide-[#24262A]">
            {group.activities.map((activity) => {
               const meta = activityMeta(activity.activity_type);
               const href = safeUrl(activity.url);
               return (
                  <button key={activity.id} type="button" disabled={!href} onClick={() => href && onOpen(href)}
                     className="group flex w-full items-start gap-3 px-4 py-2.5 text-left transition-colors hover:bg-gray-50 dark:hover:bg-white/5 disabled:cursor-default disabled:hover:bg-transparent">
                     <span className="w-10 shrink-0 pt-0.5 text-xs tabular-nums text-gray-400 dark:text-[#8B949E]">{formatClock(activity.occurred_at)}</span>
                     <span className={`shrink-0 rounded-md px-1.5 py-0.5 text-[11px] font-medium leading-none ${meta.className}`}>{meta.label}</span>
                     <span className="min-w-0 flex-1">
                        <span className="flex items-center gap-1.5">
                           <span className="truncate text-sm text-[#111827] dark:text-[#F3F4F6]">{activity.title || activity.summary || activity.id}</span>
                           {href && <ExternalLink className="h-3 w-3 shrink-0 text-gray-300 dark:text-[#3A3D44] opacity-0 transition-opacity group-hover:opacity-100" />}
                        </span>
                        {activity.summary && activity.summary !== activity.title && (
                           <span className="mt-0.5 block truncate text-xs text-gray-400 dark:text-[#8B949E]">{activity.summary}</span>
                        )}
                     </span>
                  </button>
               );
            })}
         </div>
      </div>
   );
}

export function GitHubView({ data, refreshVersion, actions }: { data?: WorkbenchData; refreshVersion: number; actions: boolean }) {
   const { t, locale, formatNotice, formatNumber } = useLocale();
   const dark = useDarkTheme();
   const heatColors = dark ? HEAT_COLORS_DARK : HEAT_COLORS;
   const canWrite = actions;
   const today = useMemo(() => new Date(), []);
   const todayStr = isoDate(today);
   const currentYear = today.getFullYear();
   const years = useMemo(() => [currentYear, currentYear - 1], [currentYear]);
   const [year, setYear] = useState(currentYear);
   const [date, setDate] = useState(todayStr);
   const [repo, setRepo] = useState('');
   const [dimension, setDimension] = useState<Dimension>('all');
   const [lowerTab, setLowerTab] = useState<LowerTab>('daily');
   const [taskTab, setTaskTab] = useState<TaskSubTab>('projects');
   const [board, setBoard] = useState<GitHubBoard>();
   const [loading, setLoading] = useState(false);
   const [error, setError] = useState<Notice>();
   const [busy, setBusy] = useState('');
   const [colorDrafts, setColorDrafts] = useState<Record<string, string>>({});
   const [toast, setToast] = useState<{ kind: 'success' | 'error'; text: string }>();
   const [tip, setTip] = useState<Tip | null>(null);
   const [version, setVersion] = useState(0);

   useEffect(() => {
      if (!data) return;
      const controller = new AbortController();
      setLoading(true);
      setError(undefined);
      data.readGitHubBoard(year, date, repo, controller.signal)
         .then((next) => {
            if (controller.signal.aborted) return;
            setBoard(next);
            setLoading(false);
         })
         .catch((caught) => {
            if (controller.signal.aborted) return;
            setError(errorNotice(caught, 'githubLoadFailed'));
            setLoading(false);
         });
      return () => controller.abort();
   }, [data, year, date, repo, refreshVersion, version]);

   useEffect(() => {
      if (!toast) return;
      const timer = setTimeout(() => setToast(undefined), 4500);
      return () => clearTimeout(timer);
   }, [toast]);

   const reload = useCallback(() => setVersion((value) => value + 1), []);

   const openExternal = useCallback((url: string) => {
      const href = safeUrl(url);
      if (href) window.open(href, '_blank', 'noopener,noreferrer');
   }, []);

   const run = useCallback(async (key: string, action: () => Promise<void>) => {
      if (busy) return;
      setBusy(key);
      try {
         await action();
         reload();
      } catch (caught) {
         setToast({ kind: 'error', text: formatNotice(errorNotice(caught, 'githubActionFailed')) });
      } finally {
         setBusy('');
      }
   }, [busy, formatNotice, reload]);

   const sync = useCallback((target: string) => {
      if (!data) return;
      void run(`sync:${target}`, async () => {
         const result = await data.githubSync(target, newKey(), new AbortController().signal);
         const failed = result.repos.find((entry) => entry.status !== 'success');
         if (failed) {
            setToast({ kind: 'error', text: t('githubSyncFailed', { message: failed.error_message || failed.full_name }) });
            return;
         }
         const total = result.repos.reduce((sum, entry) => sum + entry.items, 0);
         setToast({ kind: 'success', text: t('githubSynced', { repos: formatNumber(result.repos.length), items: formatNumber(total) }) });
      });
   }, [data, formatNumber, run, t]);

   const track = useCallback((alias: string, colorTag: string) => {
      if (!data) return;
      void run(`add:${alias}`, async () => {
         await data.githubAddRepo(alias, colorTag, newKey(), new AbortController().signal);
      });
   }, [data, run]);

   const saveColor = useCallback((entry: GitHubRepo, colorTag: string) => {
      if (!data) return;
      void run(`update:${entry.repo}`, async () => {
         await data.githubUpdateRepo(entry.repo, { color_tag: colorTag }, newKey(), new AbortController().signal);
      });
   }, [data, run]);

   const toggle = useCallback((entry: GitHubRepo) => {
      if (!data) return;
      void run(`update:${entry.repo}`, async () => {
         await data.githubUpdateRepo(entry.repo, { enabled: !entry.enabled }, newKey(), new AbortController().signal);
      });
   }, [data, run]);

   const remove = useCallback((entry: GitHubRepo) => {
      if (!data) return;
      void run(`remove:${entry.repo}`, async () => {
         await data.githubRemoveRepo(entry.repo, newKey(), new AbortController().signal);
      });
   }, [data, run]);

   const heatLayout = useMemo(() => {
      const jan1 = new Date(year, 0, 1);
      const startOffset = (jan1.getDay() + 6) % 7;
      const start = new Date(year, 0, 1 - startOffset);
      const dec31 = new Date(year, 11, 31);
      const endOffset = (dec31.getDay() + 6) % 7;
      const end = new Date(year, 11, 31 + (6 - endOffset));
      const totalDays = Math.round((end.getTime() - start.getTime()) / 86400000) + 1;
      const weeks = Math.round(totalDays / 7);
      const byDate = new Map((board?.heatmap ?? []).map((day) => [day.date, day]));
      const cells: { date: string; inYear: boolean; day?: GitHubHeatmapDay }[] = [];
      for (let i = 0; i < totalDays; i++) {
         const d = new Date(start.getFullYear(), start.getMonth(), start.getDate() + i);
         const cellDate = isoDate(d);
         const inYear = d.getFullYear() === year;
         cells.push({ date: cellDate, inYear, day: inYear ? byDate.get(cellDate) : undefined });
      }
      const monthCols: { month: number; col: number }[] = [];
      for (let month = 0; month < 12; month++) {
         const first = new Date(year, month, 1);
         const diff = Math.round((first.getTime() - start.getTime()) / 86400000);
         monthCols.push({ month: month + 1, col: Math.floor(diff / 7) });
      }
      return { cells, weeks, monthCols };
   }, [board, year]);

   const heatStats = useMemo(() => {
      let total = 0;
      let activeDays = 0;
      for (const day of board?.heatmap ?? []) {
         const count = heatCount(day, dimension);
         total += count;
         if (count > 0) activeDays += 1;
      }
      return { total, activeDays };
   }, [board, dimension]);

   const dailyGroups = useMemo(() => {
      const map = new Map<string, GitHubActivity[]>();
      for (const activity of (board?.daily.activities ?? []).filter((entry) => activityMatches(entry, dimension))) {
         const list = map.get(activity.repo_full_name) ?? [];
         list.push(activity);
         map.set(activity.repo_full_name, list);
      }
      const groups: DailyGroup[] = [];
      for (const [repoFullName, list] of map.entries()) {
         const sorted = [...list].sort((left, right) => left.occurred_at.localeCompare(right.occurred_at));
         groups.push({
            repoFullName, activities: sorted, total: sorted.length,
            firstTime: formatClock(sorted[0].occurred_at), lastTime: formatClock(sorted[sorted.length - 1].occurred_at),
         });
      }
      return groups;
   }, [board, dimension]);
   const dailyTotal = dailyGroups.reduce((sum, group) => sum + group.total, 0);

   const repoColorMap = useMemo(() => {
      const map: Record<string, string> = {};
      for (const entry of board?.repos ?? []) map[entry.full_name.toLowerCase()] = repoColor(entry.color_tag);
      return map;
   }, [board]);

   const prItems = useMemo(() => (board?.items ?? []).filter((item) => item.item_type === 'pr')
      .sort((left, right) => right.updated_at.localeCompare(left.updated_at)), [board]);
   const issueItems = useMemo(() => (board?.items ?? []).filter((item) => item.item_type === 'issue')
      .sort((left, right) => right.updated_at.localeCompare(left.updated_at)), [board]);

   const selectedRepo = board?.repos.find((entry) => entry.repo === repo);
   const title = selectedRepo ? selectedRepo.full_name : (repo || t('githubAllRepos'));
   const enabledCount = (board?.repos ?? []).filter((entry) => entry.enabled).length;
   const subtitle = selectedRepo ? t('ghViewSubtitleRepo') : t('ghViewSubtitleAll', { count: formatNumber(enabledCount) });
   const latestSynced = (board?.repos ?? []).map((entry) => entry.last_synced_at).filter(Boolean).sort().at(-1) ?? '';
   const syncErrors = (board?.sync_state ?? []).filter((entry) => entry.status === 'error');

   function showTip(event: MouseEvent<HTMLButtonElement>, cellDate: string, count: number) {
      const rect = event.currentTarget.getBoundingClientRect();
      const x = Math.min(Math.max(rect.left + rect.width / 2, 120), window.innerWidth - 120);
      const below = rect.top < 72;
      setTip({ text: t('ghHeatTip', { date: cellDate, count }), x, y: below ? rect.bottom + 8 : rect.top - 8, below });
   }

   function renderTaskList(items: GitHubItem[], emptyKey: 'ghNoPr' | 'ghNoIssue') {
      if (loading && items.length === 0) {
         return <div className="py-10 text-center text-sm text-gray-400 dark:text-[#8B949E]">{t('ghLoadingTasks')}</div>;
      }
      if (items.length === 0) {
         return <div className="py-10 text-center text-sm text-gray-400 dark:text-[#8B949E]">{t(emptyKey)}</div>;
      }
      return (
         <div className="divide-y divide-[#F1F3F5] dark:divide-[#24262A] overflow-hidden rounded-xl border border-[#E5E7EB] dark:border-[#2A2C31] bg-white dark:bg-[#18191C]">
            {items.map((item) => (
               <TrackedRow key={`${item.repo_full_name}:${item.id}`} item={item} t={t} onOpen={openExternal} />
            ))}
         </div>
      );
   }

   function renderProjects() {
      const projects = board?.projects ?? [];
      if (loading && projects.length === 0 && prItems.length === 0 && issueItems.length === 0) {
         return <div className="py-10 text-center text-sm text-gray-400 dark:text-[#8B949E]">{t('ghLoadingTasks')}</div>;
      }
      if (projects.length > 0) {
         return <ProjectBoard items={projects} t={t} onOpen={openExternal} />;
      }
      const columns: { title: 'ghOpenPR' | 'ghMergedPR' | 'ghOpenIssue' | 'ghClosedPR'; items: GitHubItem[] }[] = [
         { title: 'ghOpenPR', items: prItems.filter((item) => item.state === 'OPEN') },
         { title: 'ghMergedPR', items: prItems.filter((item) => item.state === 'MERGED') },
         { title: 'ghOpenIssue', items: issueItems.filter((item) => item.state === 'OPEN') },
         { title: 'ghClosedPR', items: [...prItems.filter((item) => item.state === 'CLOSED'), ...issueItems.filter((item) => item.state === 'CLOSED')] },
      ];
      const hasAny = columns.some((column) => column.items.length > 0);
      return (
         <div className="space-y-3">
            <div className="flex flex-wrap items-center gap-2 rounded-xl border border-[#E5E7EB] dark:border-[#2A2C31] bg-[#F9FAFB] dark:bg-[#1E2024] px-3.5 py-2.5 text-xs text-gray-500 dark:text-[#9CA3AF]">
               <AlertCircle className="h-3.5 w-3.5 shrink-0 text-[#B45309] dark:text-[#F2CC60]" />
               <span>{t('ghProjectFallback')}</span>
            </div>
            {hasAny ? (
               <div className="grid grid-cols-1 gap-3 md:grid-cols-2 xl:grid-cols-4">
                  {columns.map((column) => (
                     <div key={column.title} className="flex min-h-[130px] flex-col rounded-xl border border-[#E5E7EB] dark:border-[#2A2C31] bg-[#F9FAFB] dark:bg-[#1E2024] p-3">
                        <div className="mb-2 flex items-center justify-between">
                           <span className="text-xs font-semibold text-gray-600 dark:text-[#B1BAC4]">{t(column.title)}</span>
                           <span className="rounded-full border border-[#E5E7EB] dark:border-[#2A2C31] bg-white dark:bg-[#18191C] px-1.5 py-0.5 text-[11px] tabular-nums text-gray-500 dark:text-[#9CA3AF]">{column.items.length}</span>
                        </div>
                        <div className="space-y-2">
                           {column.items.map((item) => (
                              <FallbackItem key={`${item.repo_full_name}:${item.id}`} item={item} t={t} onOpen={openExternal} />
                           ))}
                           {column.items.length === 0 && <div className="py-4 text-center text-[11px] text-gray-400 dark:text-[#8B949E]">{t('ghNone')}</div>}
                        </div>
                     </div>
                  ))}
               </div>
            ) : (
               <div className="py-10 text-center">
                  <div className="text-sm text-gray-500 dark:text-[#9CA3AF]">{t('ghNoTasks')}</div>
                  <div className="mt-1 text-xs text-gray-400 dark:text-[#8B949E]">{t('ghNoTasksHint')}</div>
               </div>
            )}
         </div>
      );
   }

   return (
      <div className="h-full overflow-y-auto bg-[#F9FAFB] dark:bg-[#111113] text-[#111827] dark:text-[#F3F4F6]"
         style={{ fontFamily: '-apple-system, BlinkMacSystemFont, "Segoe UI", "PingFang SC", "Microsoft YaHei", "Helvetica Neue", Arial, sans-serif' }}>
         <div className="mx-auto max-w-[1240px] space-y-5 px-7 py-6">
            <header className="flex flex-wrap items-end justify-between gap-3">
               <div className="min-w-0">
                  <h1 className="truncate text-[20px] font-semibold leading-tight text-[#111827] dark:text-[#F3F4F6]">{title}</h1>
                  <p className="mt-1 text-xs text-gray-400 dark:text-[#8B949E]">{subtitle}</p>
               </div>
               <div className="flex flex-wrap items-center gap-2 text-xs text-gray-500 dark:text-[#9CA3AF]">
                  {latestSynced && (
                     <span className="flex items-center gap-1.5 tabular-nums">
                        <span className="h-1.5 w-1.5 rounded-full bg-[#5BB974]" />
                        {t('ghUpdatedAt', { time: formatDateTime(latestSynced) })}
                     </span>
                  )}
                  <select value={repo} onChange={(event) => setRepo(event.target.value)} aria-label={t('githubAllRepos')}
                     className="rounded-lg border border-[#E5E7EB] dark:border-[#2A2C31] bg-white dark:bg-[#18191C] px-2.5 py-1.5 text-sm text-[#111827] dark:text-[#F3F4F6] outline-none transition-colors focus:border-[#9CA3AF] dark:focus:border-[#6B7280]">
                     <option value="">{t('githubAllRepos')}</option>
                     {(board?.repos ?? []).map((entry) => (
                        <option key={entry.repo} value={entry.repo}>{entry.full_name}</option>
                     ))}
                  </select>
                  <button type="button" onClick={() => sync(repo)} disabled={!canWrite || Boolean(busy)}
                     className="flex items-center gap-1.5 rounded-xl bg-[#111827] dark:bg-[#E5E7EB] px-3.5 py-2 text-[13px] font-medium text-white dark:text-[#111113] transition-opacity hover:opacity-90 disabled:cursor-not-allowed disabled:opacity-40">
                     <RefreshCw className={`h-3.5 w-3.5 ${busy === `sync:${repo}` ? 'animate-spin' : ''}`} />
                     {t(busy === `sync:${repo}` ? 'githubSyncing' : 'githubSyncNow')}
                  </button>
               </div>
            </header>

            {!data && (
               <div className="rounded-2xl border border-[#E5E7EB] dark:border-[#2A2C31] bg-white dark:bg-[#18191C] p-5 text-sm text-gray-400 dark:text-[#8B949E]">{t('githubNotConfigured')}</div>
            )}
            {error && (
               <div className="flex items-center gap-2 rounded-2xl border border-[#FECACA] dark:border-[#5B2226] bg-[#FEF2F2] dark:bg-[#2D1618] px-4 py-3 text-sm text-[#B91C1C] dark:text-[#F85149]">
                  <AlertCircle className="h-4 w-4 shrink-0" />
                  <span className="min-w-0">{formatNotice(error)}</span>
               </div>
            )}
            {loading && !board && data && (
               <div className="flex items-center justify-center rounded-2xl border border-[#E5E7EB] dark:border-[#2A2C31] bg-white dark:bg-[#18191C] py-16 text-sm text-gray-400 dark:text-[#8B949E]">
                  <Activity className="mr-2 h-4 w-4 animate-pulse" />{t('ghLoading')}
               </div>
            )}

            {data && (
               <section className="rounded-2xl border border-[#E5E7EB] dark:border-[#2A2C31] bg-white dark:bg-[#18191C] p-5">
                  <div className="mb-4 flex flex-wrap items-center justify-between gap-3">
                     <div className="flex items-center gap-4">
                        {DIMENSIONS.map((item) => (
                           <button key={item.key} type="button" onClick={() => setDimension(item.key)}
                              className={`text-[15px] leading-none transition-colors ${
                                 dimension === item.key ? 'font-semibold text-[#111827] dark:text-[#F3F4F6]' : 'font-medium text-[#9CA3AF] dark:text-[#8B949E] hover:text-gray-600 dark:hover:text-[#E5E7EB]'
                              }`}>
                              {t(item.label)}
                           </button>
                        ))}
                     </div>
                     <div className="flex items-center gap-3">
                        <div className="flex items-center gap-2 text-xs text-gray-500 dark:text-[#9CA3AF]">
                           <span>
                              {t('ghYearLabel')} <span className="font-semibold text-[#111827] dark:text-[#F3F4F6] tabular-nums">{formatNumber(heatStats.total)}</span> {t('ghTimesUnit')}
                           </span>
                           <span className="text-gray-300 dark:text-[#3A3D44]">·</span>
                           <span>
                              {t('ghActiveLabel')} <span className="font-semibold text-[#111827] dark:text-[#F3F4F6] tabular-nums">{formatNumber(heatStats.activeDays)}</span> {t('ghDaysUnit')}
                           </span>
                        </div>
                        <select value={year} onChange={(event) => setYear(Number(event.target.value))} aria-label={t('githubYear')}
                           className="rounded-lg border border-[#E5E7EB] dark:border-[#2A2C31] bg-white dark:bg-[#18191C] px-2.5 py-1.5 text-sm text-[#111827] dark:text-[#F3F4F6] outline-none transition-colors focus:border-[#9CA3AF] dark:focus:border-[#6B7280]">
                           {years.map((value) => <option key={value} value={value}>{value}</option>)}
                        </select>
                     </div>
                  </div>

                  {loading && !board ? (
                     <div className="flex h-[140px] items-center justify-center text-sm text-gray-400 dark:text-[#8B949E]">{t('ghHeatLoading')}</div>
                  ) : (
                     <>
                        <div className="grid gap-[4px]"
                           style={{ gridAutoFlow: 'column', gridTemplateRows: 'repeat(7, auto)', gridAutoColumns: 'minmax(0, 1fr)' }}>
                           {heatLayout.cells.map((cell) => {
                              if (!cell.inYear) {
                                 return <div key={cell.date} className="aspect-square w-full rounded-[3px] opacity-0" />;
                              }
                              const count = heatCount(cell.day, dimension);
                              const level = levelForCount(count);
                              const locked = cell.date === date;
                              return (
                                 <button key={cell.date} type="button"
                                    aria-label={t('ghHeatAria', { date: cell.date, count })}
                                    onClick={() => setDate(cell.date)}
                                    onMouseEnter={(event) => showTip(event, cell.date, count)}
                                    onMouseLeave={() => setTip(null)}
                                    className={`relative aspect-square w-full rounded-[3px] transition-transform duration-100 hover:z-10 hover:scale-125 focus:outline-none ${
                                       locked ? 'z-10 outline outline-2 outline-offset-1 outline-[#111827] dark:outline-[#E5E7EB]' : ''
                                    }`}
                                    style={{ backgroundColor: heatColors[level] }} />
                              );
                           })}
                        </div>
                        <div className="mt-1.5 grid gap-[4px]" style={{ gridTemplateColumns: `repeat(${heatLayout.weeks}, minmax(0, 1fr))` }}>
                           {heatLayout.monthCols.map((entry) => (
                              <span key={entry.month} style={{ gridColumn: entry.col + 1, gridRow: 1 }}
                                 className="justify-self-start whitespace-nowrap text-[11px] leading-none text-gray-400 dark:text-[#8B949E]">
                                 {monthLabel(year, entry.month, locale)}
                              </span>
                           ))}
                        </div>
                     </>
                  )}
               </section>
            )}

            {data && (
               <section className="rounded-2xl border border-[#E5E7EB] dark:border-[#2A2C31] bg-white dark:bg-[#18191C] p-5">
                  <div className="mb-4 flex items-center gap-5 border-b border-[#F1F3F5] dark:border-[#24262A]">
                     {LOWER_TABS.map((item) => (
                        <button key={item.key} type="button" onClick={() => setLowerTab(item.key)}
                           className={`-mb-px border-b-2 pb-2.5 text-[15px] leading-none transition-colors ${
                              lowerTab === item.key ? 'border-[#111827] dark:border-[#E5E7EB] font-semibold text-[#111827] dark:text-[#F3F4F6]' : 'border-transparent font-medium text-[#9CA3AF] dark:text-[#8B949E] hover:text-gray-600 dark:hover:text-[#E5E7EB]'
                           }`}>
                           {t(item.label)}
                        </button>
                     ))}
                  </div>

                  {lowerTab === 'daily' && (
                     <div>
                        {dailyGroups.length === 0 ? (
                           <div className="py-10 text-center">
                              <div className="text-sm text-gray-500 dark:text-[#9CA3AF]">{t('ghNoRecords')}</div>
                              <div className="mt-1.5 text-xs text-gray-400 dark:text-[#8B949E]">{t('ghNoActivityHint')}</div>
                           </div>
                        ) : (
                           <>
                              <div className="mb-3 flex items-center justify-between gap-3">
                                 <div className="flex items-center gap-2">
                                    <CalendarDays className="h-4 w-4 text-gray-400 dark:text-[#8B949E]" />
                                    <span className="text-sm font-semibold text-[#111827] dark:text-[#F3F4F6] tabular-nums">{date}</span>
                                    <span className="text-xs text-gray-400 dark:text-[#8B949E]">{weekdayLabel(date, locale)}</span>
                                    <span className="text-xs text-gray-400 dark:text-[#8B949E]">· {t('ghDayTotal', { count: formatNumber(dailyTotal) })}</span>
                                 </div>
                                 {date !== todayStr && (
                                    <button type="button" onClick={() => setDate(todayStr)}
                                       className="flex items-center gap-1 rounded-lg border border-[#E5E7EB] dark:border-[#2A2C31] bg-white dark:bg-[#18191C] px-2.5 py-1.5 text-xs text-gray-600 dark:text-[#B1BAC4] transition-colors hover:bg-gray-50 dark:hover:bg-white/5">
                                       <X className="h-3 w-3" />{t('ghBackToToday')}
                                    </button>
                                 )}
                              </div>
                              <div className="space-y-3">
                                 {dailyGroups.map((group) => (
                                    <RepoGroupCard key={group.repoFullName} group={group}
                                       color={repoColorMap[group.repoFullName.toLowerCase()] ?? DEFAULT_REPO_COLOR}
                                       t={t} onOpen={openExternal} />
                                 ))}
                              </div>
                           </>
                        )}
                     </div>
                  )}

                  {lowerTab === 'tasks' && (
                     <div>
                        <div className="mb-4 flex w-fit items-center gap-1 rounded-xl bg-[#F3F4F6] dark:bg-[#1E2024] p-1">
                           {TASK_TABS.map((item) => (
                              <button key={item.key} type="button" onClick={() => setTaskTab(item.key)}
                                 className={`rounded-lg px-3 py-1.5 text-[13px] transition-colors ${
                                    taskTab === item.key ? 'bg-white dark:bg-[#2A2C31] font-medium text-[#111827] dark:text-[#F3F4F6]' : 'text-gray-500 dark:text-[#9CA3AF] hover:text-gray-700 dark:hover:text-[#E5E7EB]'
                                 }`}>
                                 {t(item.label)}
                              </button>
                           ))}
                        </div>
                        {taskTab === 'projects' && renderProjects()}
                        {taskTab === 'pr' && renderTaskList(prItems, 'ghNoPr')}
                        {taskTab === 'issue' && renderTaskList(issueItems, 'ghNoIssue')}
                     </div>
                  )}

                  {lowerTab === 'repos' && (
                     <div className="space-y-5">
                        {syncErrors.length > 0 && (
                           <div className="flex items-start gap-2 rounded-xl border border-[#FECACA] dark:border-[#5B2226] bg-[#FEF2F2] dark:bg-[#2D1618] px-3.5 py-2.5 text-xs text-[#B91C1C] dark:text-[#F85149]">
                              <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                              <div className="min-w-0 space-y-0.5">
                                 {syncErrors.map((entry) => (<div key={entry.scope} className="break-words">{entry.scope}: {entry.error_message}</div>))}
                              </div>
                           </div>
                        )}
                        {board?.repos.length === 0
                           ? <div className="py-8 text-center text-sm text-gray-400 dark:text-[#8B949E]">{t('githubNoRepos')}</div>
                           : (
                              <div className="border-b border-[#F1F3F5] dark:border-[#24262A]">
                                 {(board?.repos ?? []).map((entry) => {
                                    const draft = colorDrafts[entry.repo] ?? entry.color_tag;
                                    return (
                                       <div key={entry.repo} className="flex flex-wrap items-center justify-between gap-3 border-b border-[#F1F3F5] dark:border-[#24262A] py-3 last:border-b-0">
                                          <div className="flex min-w-0 items-center gap-2.5">
                                             <span className={`h-2 w-2 shrink-0 rounded-full ${entry.enabled ? '' : 'opacity-30'}`}
                                                style={{ backgroundColor: repoColor(entry.color_tag) }} />
                                             <div className="min-w-0">
                                                <div className={`truncate text-[13px] font-medium ${entry.enabled ? 'text-[#111827] dark:text-[#F3F4F6]' : 'text-gray-400 dark:text-[#8B949E]'}`}>
                                                   {entry.full_name}<span className="ml-1 font-normal text-gray-400 dark:text-[#8B949E]">({entry.repo})</span>
                                                </div>
                                                <div className="mt-0.5 text-[11px] text-gray-400 dark:text-[#8B949E] tabular-nums">
                                                   {t('githubOpenCounts', { prs: formatNumber(entry.open_prs), issues: formatNumber(entry.open_issues) })}
                                                   {' · '}{entry.last_synced_at ? t('githubLastSynced', { time: formatDateTime(entry.last_synced_at) }) : t('githubNeverSynced')}
                                                   {' · '}{t(entry.enabled ? 'githubEnabled' : 'githubDisabled')}
                                                </div>
                                             </div>
                                          </div>
                                          <div className="flex shrink-0 flex-wrap items-center gap-2">
                                             <input value={draft} maxLength={32} disabled={!canWrite}
                                                placeholder={t('githubColorTag')} aria-label={t('githubColorTag')}
                                                onChange={(event) => setColorDrafts({ ...colorDrafts, [entry.repo]: event.target.value })}
                                                className="w-28 rounded-xl border border-[#E5E7EB] dark:border-[#2A2C31] bg-white dark:bg-[#18191C] px-2.5 py-1.5 text-xs text-[#111827] dark:text-[#F3F4F6] outline-none transition-colors placeholder:text-gray-400 dark:placeholder:text-[#6B7280] focus:border-[#9CA3AF] dark:focus:border-[#6B7280] disabled:opacity-40" />
                                             <button type="button" disabled={!canWrite || Boolean(busy) || draft === entry.color_tag}
                                                onClick={() => saveColor(entry, draft.trim())}
                                                className="rounded-xl bg-[#111827] dark:bg-[#E5E7EB] px-2.5 py-1.5 text-xs font-medium text-white dark:text-[#111113] transition-opacity hover:opacity-90 disabled:cursor-not-allowed disabled:opacity-30">
                                                {t('githubSave')}
                                             </button>
                                             <button type="button" disabled={!canWrite || Boolean(busy)} onClick={() => sync(entry.repo)}
                                                className="flex items-center gap-1 rounded-lg border border-[#E5E7EB] dark:border-[#2A2C31] bg-white dark:bg-[#18191C] px-2.5 py-1.5 text-xs text-gray-600 dark:text-[#B1BAC4] transition-colors hover:bg-gray-50 dark:hover:bg-white/5 disabled:opacity-40">
                                                <RefreshCw className={`h-3 w-3 ${busy === `sync:${entry.repo}` ? 'animate-spin' : ''}`} />
                                                {t(busy === `sync:${entry.repo}` ? 'githubSyncing' : 'githubSync')}
                                             </button>
                                             <button type="button" role="switch" aria-checked={entry.enabled}
                                                aria-label={t(entry.enabled ? 'githubDisable' : 'githubEnable')}
                                                disabled={!canWrite || Boolean(busy)} onClick={() => toggle(entry)}
                                                className={`relative h-5 w-9 rounded-full transition-colors ${entry.enabled ? 'bg-[#111827] dark:bg-[#E5E7EB]' : 'bg-gray-300 dark:bg-[#30363D]'} disabled:opacity-40`}>
                                                <span className={`absolute left-0.5 top-0.5 h-4 w-4 rounded-full bg-white dark:bg-[#18191C] transition-transform ${entry.enabled ? 'translate-x-4' : ''}`} />
                                             </button>
                                             <button type="button" disabled={!canWrite || Boolean(busy)} onClick={() => remove(entry)}
                                                aria-label={t('githubRemove')} title={t('githubRemove')}
                                                className="flex h-8 w-8 items-center justify-center rounded-lg text-gray-400 dark:text-[#8B949E] transition-colors hover:bg-[#FEF2F2] dark:hover:bg-[#3B1D1D] hover:text-[#DC2626] dark:hover:text-[#F85149] disabled:opacity-40">
                                                <Trash2 className="h-3.5 w-3.5" />
                                             </button>
                                          </div>
                                       </div>
                                    );
                                 })}
                              </div>
                           )}
                        {(board?.available_repos ?? []).length > 0 && (
                           <div>
                              <div className="mb-2 text-sm font-semibold text-[#111827] dark:text-[#F3F4F6]">{t('githubAvailableRepos')}</div>
                              <div className="border-b border-[#F1F3F5] dark:border-[#24262A]">
                                 {(board?.available_repos ?? []).map((binding) => (
                                    <div key={binding.repo} className="flex flex-wrap items-center justify-between gap-3 border-b border-[#F1F3F5] dark:border-[#24262A] py-3 last:border-b-0">
                                       <div className="min-w-0">
                                          <div className="truncate text-[13px] font-medium text-[#111827] dark:text-[#F3F4F6]">{binding.full_name}</div>
                                          <div className="mt-0.5 text-[11px] text-gray-400 dark:text-[#8B949E]">{binding.repo}</div>
                                       </div>
                                       <div className="flex shrink-0 items-center gap-2">
                                          <input value={colorDrafts[binding.repo] ?? ''} maxLength={32} disabled={!canWrite}
                                             placeholder={t('githubColorTag')} aria-label={t('githubColorTag')}
                                             onChange={(event) => setColorDrafts({ ...colorDrafts, [binding.repo]: event.target.value })}
                                             className="w-28 rounded-xl border border-[#E5E7EB] dark:border-[#2A2C31] bg-white dark:bg-[#18191C] px-2.5 py-1.5 text-xs text-[#111827] dark:text-[#F3F4F6] outline-none transition-colors placeholder:text-gray-400 dark:placeholder:text-[#6B7280] focus:border-[#9CA3AF] dark:focus:border-[#6B7280] disabled:opacity-40" />
                                          <button type="button" disabled={!canWrite || Boolean(busy)}
                                             onClick={() => track(binding.repo, (colorDrafts[binding.repo] ?? '').trim())}
                                             className="flex shrink-0 items-center gap-1.5 rounded-xl bg-[#111827] dark:bg-[#E5E7EB] px-3.5 py-2 text-[13px] font-medium text-white dark:text-[#111113] transition-opacity hover:opacity-90 disabled:cursor-not-allowed disabled:opacity-40">
                                             <Plus className="h-3.5 w-3.5" />{t('githubTrack')}
                                          </button>
                                       </div>
                                    </div>
                                 ))}
                              </div>
                           </div>
                        )}
                     </div>
                  )}
               </section>
            )}
         </div>

         {tip && (
            <div className="pointer-events-none fixed z-50 whitespace-nowrap rounded-lg bg-[#111827] dark:bg-[#30363D] px-2.5 py-1.5 text-xs text-white dark:text-[#F0F6FC] shadow-sm dark:border dark:border-[#484F58]"
               style={{ left: tip.x, top: tip.y, transform: tip.below ? 'translate(-50%, 0)' : 'translate(-50%, -100%)' }}>
               {tip.text}
            </div>
         )}
         {toast && (
            <div className="fixed bottom-5 right-5 z-[60] flex max-w-[440px] items-center gap-2 rounded-xl border border-[#E5E7EB] dark:border-[#2A2C31] bg-white dark:bg-[#18191C] px-4 py-2.5 text-[13px] text-[#111827] dark:text-[#F3F4F6] shadow-[0_4px_16px_rgba(0,0,0,0.06)]">
               {toast.kind === 'success'
                  ? <CheckCircle2 className="h-4 w-4 shrink-0 text-[#2E7D32] dark:text-[#56D364]" />
                  : <AlertCircle className="h-4 w-4 shrink-0 text-[#DC2626] dark:text-[#F85149]" />}
               <span className="min-w-0 break-words">{toast.text}</span>
            </div>
         )}
      </div>
   );
}
