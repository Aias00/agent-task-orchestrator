import { useMemo } from 'react';
import {
   CalendarDays,
   CircleDot,
   ExternalLink,
   GitCommitHorizontal,
   GitPullRequest,
   RefreshCw,
   RotateCcw,
   Sparkles,
} from 'lucide-react';
import type { GitHubActivity, GitHubHeatmapDay } from '@/data/board-data';
import { Button } from '@/components/ui/button';
import { useLocale } from '@/i18n/locale-provider';
import {
   activityMatchesDimension,
   DEFAULT_REPO_COLOR,
   formatClock,
   formatWeekday,
   heatCountForDimension,
   safeExternalUrl,
   type HeatDimension,
} from './github-helpers';

interface DailyGroup {
   repoFullName: string;
   activities: GitHubActivity[];
   total: number;
   firstTime: string;
   lastTime: string;
}

function ActivityIcon({ type }: { type: string }) {
   switch (type) {
      case 'commit':
         return <GitCommitHorizontal aria-hidden="true" className="size-3.5 text-emerald-600 dark:text-emerald-400" />;
      case 'pr':
      case 'pr_opened':
      case 'pr_merged':
         return <GitPullRequest aria-hidden="true" className="size-3.5 text-indigo-600 dark:text-indigo-400" />;
      case 'issue':
      case 'issue_opened':
      case 'issue_closed':
         return <CircleDot aria-hidden="true" className="size-3.5 text-amber-600 dark:text-amber-400" />;
      default:
         return <Sparkles aria-hidden="true" className="size-3.5 text-muted-foreground" />;
   }
}

function activityBadge(type: string): { label: string; className: string } {
   switch (type) {
      case 'commit':
         return { label: 'Commit', className: 'bg-emerald-500/12 text-emerald-700 dark:text-emerald-300' };
      case 'pr':
      case 'pr_opened':
      case 'pr_merged':
         return { label: 'PR', className: 'bg-indigo-500/12 text-indigo-700 dark:text-indigo-300' };
      case 'issue':
      case 'issue_opened':
      case 'issue_closed':
         return { label: 'Issue', className: 'bg-amber-500/12 text-amber-700 dark:text-amber-300' };
      default:
         return { label: type, className: 'bg-secondary text-secondary-foreground' };
   }
}

export function GitHubDailyFeed({
   date,
   todayStr,
   activities,
   heatmap,
   dimension,
   repoColorMap,
   canWrite,
   syncing,
   onSelectDate,
   onSync,
}: {
   date: string;
   todayStr: string;
   activities: readonly GitHubActivity[];
   heatmap: readonly GitHubHeatmapDay[];
   dimension: HeatDimension;
   repoColorMap: Record<string, string>;
   canWrite: boolean;
   syncing: boolean;
   onSelectDate: (nextDate: string) => void;
   onSync: () => void;
}) {
   const { t, locale, formatNumber } = useLocale();

   const groups = useMemo(() => {
      const map = new Map<string, GitHubActivity[]>();
      for (const activity of activities.filter((entry) => activityMatchesDimension(entry, dimension))) {
         const list = map.get(activity.repo_full_name) ?? [];
         list.push(activity);
         map.set(activity.repo_full_name, list);
      }
      const result: DailyGroup[] = [];
      for (const [repoFullName, list] of map.entries()) {
         const sorted = [...list].sort((left, right) => (left.occurred_at ?? '').localeCompare(right.occurred_at ?? ''));
         result.push({
            repoFullName,
            activities: sorted,
            total: sorted.length,
            firstTime: formatClock(sorted[0].occurred_at),
            lastTime: formatClock(sorted[sorted.length - 1].occurred_at),
         });
      }
      return result;
   }, [activities, dimension]);

   const total = groups.reduce((sum, group) => sum + group.total, 0);

   const latestActiveDate = useMemo(() => {
      let latest = '';
      for (const day of heatmap) {
         if (heatCountForDimension(day, dimension) > 0 && day.date !== date && day.date > latest) latest = day.date;
      }
      return latest;
   }, [heatmap, date, dimension]);

   return (
      <section className="gh-glass-panel rounded-2xl p-4 sm:p-5">
         <div className="mb-4 flex flex-wrap items-center justify-between gap-2">
            <div className="flex flex-wrap items-center gap-2">
               <span className="inline-flex size-7 items-center justify-center rounded-lg bg-primary/8 text-primary">
                  <CalendarDays aria-hidden="true" className="size-4" />
               </span>
               <div className="flex flex-wrap items-baseline gap-2">
                  <h2 className="text-sm font-semibold tracking-tight text-foreground">{t('githubDaily')}</h2>
                  <span className="font-mono text-xs font-medium text-foreground tabular-nums">{date}</span>
                  <span className="text-xs text-muted-foreground">{formatWeekday(date, locale)}</span>
                  <span className="rounded-full bg-secondary px-2 py-0.5 text-[11px] font-medium text-secondary-foreground tabular-nums">
                     {t('ghDayTotal', { count: formatNumber(total) })}
                  </span>
               </div>
            </div>

            <div className="flex items-center gap-2">
               {date !== todayStr && (
                  <Button type="button" size="xs" variant="outline" onClick={() => onSelectDate(todayStr)}>
                     <RotateCcw aria-hidden="true" className="size-3.5" />
                     {t('ghBackToToday')}
                  </Button>
               )}
            </div>
         </div>

         {groups.length === 0 ? (
            <div className="rounded-xl border border-dashed border-border/80 bg-background/50 px-4 py-8 text-center">
               <p className="text-sm font-medium text-foreground">{t('ghNoRecords')}</p>
               <p className="mx-auto mt-1 max-w-md text-xs text-muted-foreground">{t('ghNoActivityHint')}</p>
               <div className="mt-4 flex flex-wrap items-center justify-center gap-2">
                  {latestActiveDate && (
                     <Button type="button" size="xs" variant="outline" onClick={() => onSelectDate(latestActiveDate)}>
                        <CalendarDays aria-hidden="true" className="size-3.5" />
                        {t('githubJumpActiveDay', { date: latestActiveDate })}
                     </Button>
                  )}
                  {canWrite && (
                     <Button type="button" size="xs" variant="secondary" disabled={syncing} onClick={onSync}>
                        <RefreshCw aria-hidden="true" className={`size-3.5 ${syncing ? 'animate-spin' : ''}`} />
                        {t(syncing ? 'githubSyncing' : 'githubSyncNow')}
                     </Button>
                  )}
               </div>
            </div>
         ) : (
            <div className="space-y-3">
               {groups.map((group, groupIndex) => {
                  const color = repoColorMap[group.repoFullName.toLowerCase()] ?? DEFAULT_REPO_COLOR;
                  const range = group.firstTime === group.lastTime ? group.firstTime : `${group.firstTime}–${group.lastTime}`;
                  return (
                     <div key={group.repoFullName}
                        style={{ animationDelay: `${Math.min(groupIndex * 24, 120)}ms` }}
                        className="gh-spotlight-card gh-row-enter rounded-xl">
                        <div className="relative z-10 flex items-center justify-between gap-3 border-b border-border/60 bg-muted/40 px-3.5 py-2">
                           <div className="flex min-w-0 items-center gap-2">
                              <span aria-hidden="true" className="size-2.5 shrink-0 rounded-full ring-2 ring-background"
                                 style={{ backgroundColor: color }} />
                              <span className="truncate text-xs font-semibold text-foreground">{group.repoFullName}</span>
                           </div>
                           <div className="flex shrink-0 items-center gap-2 text-[11px] text-muted-foreground tabular-nums">
                              <span className="rounded-md border border-border/70 bg-background/80 px-1.5 py-0.5 font-medium text-foreground">
                                 {t('ghTimesCount', { count: formatNumber(group.total) })}
                              </span>
                              {range && <span>{range}</span>}
                           </div>
                        </div>

                        <ul className="relative z-10 divide-y divide-border/50">
                           {group.activities.map((activity) => {
                              const badge = activityBadge(activity.activity_type);
                              const href = safeExternalUrl(activity.url);
                              const label = activity.title || activity.summary || activity.id;
                              return (
                                 <li key={activity.id} className="group flex items-start gap-2.5 px-3.5 py-2.5 transition-colors hover:bg-accent/40">
                                    <span className="w-10 shrink-0 pt-0.5 font-mono text-[11px] text-muted-foreground tabular-nums">
                                       {formatClock(activity.occurred_at) || '—'}
                                    </span>
                                    <span className="mt-0.5 inline-flex shrink-0 items-center gap-1 rounded-md px-1.5 py-0.5 text-[11px] font-medium leading-none">
                                       <ActivityIcon type={activity.activity_type} />
                                       <span className={`rounded px-1.5 py-0.5 ${badge.className}`}>{badge.label}</span>
                                    </span>
                                    <div className="min-w-0 flex-1">
                                       <p title={label} className="truncate text-sm font-medium text-foreground">{label}</p>
                                       {activity.summary && activity.summary !== activity.title && (
                                          <p title={activity.summary} className="mt-0.5 truncate text-xs text-muted-foreground">
                                             {activity.summary}
                                          </p>
                                       )}
                                    </div>
                                    {href && (
                                       <a href={href} target="_blank" rel="noreferrer noopener"
                                          aria-label={t('githubOpenExternal', { label })}
                                          title={t('githubOpenExternal', { label })}
                                          className="inline-flex size-7 shrink-0 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-accent hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring">
                                          <ExternalLink aria-hidden="true" className="size-3.5" />
                                       </a>
                                    )}
                                 </li>
                              );
                           })}
                        </ul>
                     </div>
                  );
               })}
            </div>
         )}
      </section>
   );
}
