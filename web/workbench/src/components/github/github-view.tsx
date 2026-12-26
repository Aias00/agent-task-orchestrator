import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import type { MouseEvent } from 'react';
import {
   Activity,
   AlertCircle,
   ChevronLeft,
   ChevronRight,
   CircleDot,
   FolderGit2,
   GitPullRequest,
   Lock,
   RefreshCw,
} from 'lucide-react';
import { isAccessDenied, type GitHubBoard, type GitHubRepo, type WorkbenchData } from '@/board-data';
import { Button } from '@/components/ui/button';
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs';
import { errorNotice, type Notice } from '@/locale';
import { useLocale } from '@/locale-provider';
import { GitHubDailyFeed } from './github-daily-feed';
import {
   formatShortDateTime,
   isoDate,
   newIdempotencyKey,
   prefersReducedMotion,
   resolveRepoColor,
   runViewTransition,
   trackCardSpotlight,
   useAnimatedNumber,
   type GitHubTab,
   type HeatDimension,
} from './github-helpers';
import { GitHubHeatmap } from './github-heatmap';
import { GitHubItemsPanel } from './github-items-panel';
import { GitHubReposPanel } from './github-repos-panel';

const TAB_ORDER: readonly GitHubTab[] = ['overview', 'items', 'repositories'];

function KpiCard({
   label,
   value,
   suffix,
   icon,
   onEnterHero,
   onLeaveHero,
}: {
   label: string;
   value: number;
   suffix?: string;
   icon: React.ReactNode;
   onEnterHero: () => void;
   onLeaveHero: () => void;
}) {
   const { formatNumber } = useLocale();
   const animated = useAnimatedNumber(value);
   return (
      <div onMouseMove={trackCardSpotlight} onMouseEnter={onEnterHero} onMouseLeave={onLeaveHero}
         className="gh-spotlight-card rounded-2xl px-4 py-3.5">
         <div className="relative z-10 flex items-center justify-between gap-2 text-xs text-muted-foreground">
            <span className="truncate font-medium">{label}</span>
            <span aria-hidden="true" className="text-muted-foreground/80">{icon}</span>
         </div>
         <div className="relative z-10 mt-1.5 flex items-baseline gap-1 font-semibold tracking-tight text-foreground tabular-nums">
            <span className="text-2xl leading-none">{formatNumber(animated)}</span>
            {suffix && <span className="text-xs font-normal text-muted-foreground">{suffix}</span>}
         </div>
      </div>
   );
}

export function GitHubView({ data, refreshVersion, actions }: { data?: WorkbenchData; refreshVersion: number; actions: boolean }) {
   const { t, locale, formatNotice, formatNumber } = useLocale();
   const today = useMemo(() => new Date(), []);
   const todayStr = isoDate(today);
   const currentYear = today.getFullYear();

   const [year, setYear] = useState(currentYear);
   const [date, setDate] = useState(todayStr);
   // An empty filter requests all repositories. Pause reads after access is denied until Retry.
   const [filter, setFilter] = useState<string | null>('');
   const repo = filter ?? '';
   const canWrite = actions && filter !== null;
   const [tab, setTab] = useState<GitHubTab>('overview');
   const [dimension, setDimension] = useState<HeatDimension>('all');
   const [board, setBoard] = useState<GitHubBoard>();
   const [repoOptions, setRepoOptions] = useState<GitHubRepo[]>([]);
   const [optionsData, setOptionsData] = useState(data);
   const [loading, setLoading] = useState(false);
   const [error, setError] = useState<Notice>();
   const [statusText, setStatusText] = useState('');
   const [busy, setBusy] = useState('');
   const [version, setVersion] = useState(0);

   const canvasRef = useRef<HTMLDivElement>(null);
   const orbRef = useRef<HTMLDivElement>(null);
   const frameRef = useRef(0);
   const mountedRef = useRef(true);
   const actionAbortRef = useRef<AbortController | null>(null);

   useEffect(() => {
      mountedRef.current = true;
      return () => {
         mountedRef.current = false;
         actionAbortRef.current?.abort();
         if (frameRef.current) cancelAnimationFrame(frameRef.current);
      };
   }, []);

   useEffect(() => {
      setStatusText('');
   }, [locale]);

   if (optionsData !== data) {
      setOptionsData(data);
      setBoard(undefined);
      setRepoOptions([]);
      setFilter('');
   }

   const clearDeniedBoard = useCallback(() => {
      setBoard(undefined);
      setRepoOptions([]);
      setFilter(null);
      setStatusText('');
      setLoading(false);
   }, []);

   useEffect(() => {
      if (!data || filter === null) return;
      const controller = new AbortController();
      setLoading(true);
      setError(undefined);
      data.readGitHubBoard(year, date, filter, controller.signal)
         .then((next) => {
            if (controller.signal.aborted) return;
            setBoard(next);
            if (!filter) setRepoOptions(next.repos ?? []);
            setLoading(false);
         })
         .catch((caught) => {
            if (controller.signal.aborted) return;
            if (isAccessDenied(caught)) clearDeniedBoard();
            setError(errorNotice(caught, 'githubLoadFailed'));
            setLoading(false);
         });
      return () => controller.abort();
   }, [data, year, date, filter, refreshVersion, version, clearDeniedBoard]);

   const reload = useCallback(() => setVersion((value) => value + 1), []);

   const run = useCallback(async (key: string, action: (signal: AbortSignal) => Promise<void>) => {
      if (busy) return;
      const controller = new AbortController();
      actionAbortRef.current = controller;
      setBusy(key);
      setError(undefined);
      try {
         await action(controller.signal);
         if (!controller.signal.aborted && mountedRef.current) reload();
      } catch (caught) {
         if (!controller.signal.aborted && mountedRef.current) {
            if (isAccessDenied(caught)) clearDeniedBoard();
            setError(errorNotice(caught, 'githubActionFailed'));
         }
      } finally {
         if (actionAbortRef.current === controller) actionAbortRef.current = null;
         if (mountedRef.current) setBusy('');
      }
   }, [busy, reload, clearDeniedBoard]);

   const sync = useCallback((target: string) => {
      if (!data) return;
      void run(`sync:${target}`, async (signal) => {
         const result = await data.githubSync(target, newIdempotencyKey(), signal);
         const entries = result?.repos ?? [];
         const failed = entries.find((entry) => entry.status !== 'success');
         if (failed) {
            setStatusText(t('githubSyncFailed', { message: failed.error_message || failed.full_name }));
            return;
         }
         const total = entries.reduce((sum, entry) => sum + (entry.items ?? 0), 0);
         setStatusText(t('githubSynced', { repos: formatNumber(entries.length), items: formatNumber(total) }));
      });
   }, [data, formatNumber, run, t]);

   const track = useCallback((alias: string, colorTag: string) => {
      if (!data) return;
      void run(`add:${alias}`, async (signal) => {
         await data.githubAddRepo(alias, colorTag, newIdempotencyKey(), signal);
         setStatusText(t('githubRepoTracked', { repo: alias }));
      });
   }, [data, run, t]);

   const saveColor = useCallback((entry: GitHubRepo, colorTag: string) => {
      if (!data) return;
      void run(`update:${entry.repo}`, async (signal) => {
         await data.githubUpdateRepo(entry.repo, { color_tag: colorTag }, newIdempotencyKey(), signal);
         setStatusText(t('githubRepoSaved', { repo: entry.repo }));
      });
   }, [data, run, t]);

   const toggle = useCallback((entry: GitHubRepo) => {
      if (!data) return;
      void run(`update:${entry.repo}`, async (signal) => {
         await data.githubUpdateRepo(entry.repo, { enabled: !entry.enabled }, newIdempotencyKey(), signal);
      });
   }, [data, run]);

   const remove = useCallback((entry: GitHubRepo) => {
      if (!data) return;
      void run(`remove:${entry.repo}`, async (signal) => {
         await data.githubRemoveRepo(entry.repo, newIdempotencyKey(), signal);
         setRepoOptions((entries) => entries.filter((option) => option.repo !== entry.repo));
         if (repo === entry.repo) setFilter('');
         setStatusText(t('githubRepoRemoved', { repo: entry.repo }));
      });
   }, [data, repo, run, t]);

   const handleTabChange = useCallback((next: string) => {
      if (next !== 'overview' && next !== 'items' && next !== 'repositories') return;
      if (next === tab) return;
      const direction = TAB_ORDER.indexOf(next) > TAB_ORDER.indexOf(tab) ? 'vt-tab-forward' : 'vt-tab-backward';
      runViewTransition(direction, () => setTab(next));
   }, [tab]);

   const handleSelectDate = useCallback((nextDate: string) => {
      setDate(nextDate);
      const parsedYear = Number(nextDate.slice(0, 4));
      if (Number.isFinite(parsedYear) && parsedYear >= 2008 && parsedYear <= 2100 && parsedYear !== year) {
         setYear(parsedYear);
      }
   }, [year]);

   const handleCanvasMove = useCallback((event: MouseEvent<HTMLDivElement>) => {
      const container = canvasRef.current;
      if (!container) return;
      const clientX = event.clientX;
      const clientY = event.clientY;
      if (frameRef.current) cancelAnimationFrame(frameRef.current);
      frameRef.current = requestAnimationFrame(() => {
         const rect = container.getBoundingClientRect();
         const x = clientX - rect.left;
         const y = clientY - rect.top;
         container.style.setProperty('--mx', `${x}px`);
         container.style.setProperty('--my', `${y}px`);
         if (orbRef.current) {
            orbRef.current.style.transform = `translate3d(${x}px, ${y}px, 0)`;
         }
      });
   }, []);

   const setOrbState = useCallback((active: boolean, expanded = false) => {
      const orb = orbRef.current;
      if (!orb || prefersReducedMotion() || window.matchMedia('(pointer: coarse)').matches) return;
      orb.dataset.active = active ? 'true' : 'false';
      orb.dataset.expanded = expanded ? 'true' : 'false';
   }, []);

   const repos = board?.repos ?? [];
   const selectedRepo = repos.find((entry) => entry.repo === repo);
   const enabledCount = repos.filter((entry) => entry.enabled).length;
   const openPRs = repos.reduce((sum, entry) => sum + entry.open_prs, 0);
   const openIssues = repos.reduce((sum, entry) => sum + entry.open_issues, 0);
   const yearTotal = (board?.heatmap ?? []).reduce((sum, day) => sum + day.count, 0);
   const latestSynced = repos.map((entry) => entry.last_synced_at).filter(Boolean).sort().at(-1) ?? '';
   const syncErrorCount = (board?.sync_state ?? []).filter((entry) => entry.status === 'error').length;

   const repoColorMap = useMemo(() => {
      const map: Record<string, string> = {};
      for (const entry of repos) map[entry.full_name.toLowerCase()] = resolveRepoColor(entry.color_tag);
      return map;
   }, [repos]);

   const items = useMemo(
      () => (board?.items ?? []).filter((item) => !selectedRepo || item.repo_full_name === selectedRepo.full_name),
      [board, selectedRepo],
   );
   const projects = useMemo(
      () => (board?.projects ?? []).filter((item) => !selectedRepo || item.repo_full_name === selectedRepo.full_name),
      [board, selectedRepo],
   );

   const heading = selectedRepo ? selectedRepo.full_name : (repo || t('githubAllRepos'));
   const subtitle = selectedRepo ? t('ghViewSubtitleRepo') : t('ghViewSubtitleAll', { count: formatNumber(enabledCount) });
   const syncingGlobal = busy === `sync:${repo}`;

   return (
      <div ref={canvasRef} onMouseMove={handleCanvasMove} onMouseLeave={() => setOrbState(false)}
         className="gh-atmosphere isolate relative h-full overflow-y-auto overflow-x-hidden">
         {/* Atmospheric volumetric mesh + interactive precision grid */}
         <div aria-hidden="true" className="gh-mesh-bg pointer-events-none absolute inset-0 z-0 opacity-90" />
         <div aria-hidden="true" className="gh-grid-base pointer-events-none absolute inset-0 z-0" />
         <div aria-hidden="true" className="gh-grid-spotlight pointer-events-none absolute inset-0 z-0" />

         {/* Optical inversion orb (DeepSeek-style lens, scoped to Hero & KPI titles) */}
         <div ref={orbRef} aria-hidden="true" data-active="false" data-expanded="false" className="gh-optical-orb" />

         <div className="relative z-10 mx-auto max-w-[1260px] space-y-5 px-4 py-5 sm:px-7 sm:py-6">
            {/* Hero header + global sync summary */}
            <header className="flex flex-wrap items-end justify-between gap-4">
               <div className="min-w-0" onMouseEnter={() => setOrbState(true, true)} onMouseLeave={() => setOrbState(false)}>
                  <h1 className="truncate text-2xl font-semibold tracking-tight text-foreground sm:text-[26px]">
                     {heading}
                  </h1>
                  <p className="mt-1 text-xs text-muted-foreground">{subtitle}</p>
               </div>

               <div className="flex flex-wrap items-center gap-2.5">
                  <div className="flex flex-col items-end text-right text-xs text-muted-foreground">
                     <span className="flex items-center gap-1.5 tabular-nums">
                        <span aria-hidden="true"
                           className={`size-2 rounded-full ${syncErrorCount > 0 ? 'bg-destructive' : latestSynced ? 'bg-emerald-500' : 'bg-muted-foreground/40'}`} />
                        {latestSynced
                           ? t('ghUpdatedAt', { time: formatShortDateTime(latestSynced) })
                           : t('githubNeverSynced')}
                     </span>
                     {!canWrite && (
                        <span className="mt-0.5 flex items-center gap-1 text-[11px] text-muted-foreground">
                           <Lock aria-hidden="true" className="size-3" />
                           {t('githubReadOnlyHint')}
                        </span>
                     )}
                  </div>

                  <Button type="button" size="sm" variant="default"
                     disabled={!data || !canWrite || Boolean(busy)}
                     title={!canWrite ? t('githubReadOnlyHint') : undefined}
                     onClick={() => sync(repo)}
                     className={`rounded-full px-4 shadow-xs ${syncingGlobal ? 'gh-sync-beam' : ''}`}>
                     <RefreshCw aria-hidden="true" className={`size-3.5 ${syncingGlobal ? 'animate-spin' : ''}`} />
                     {t(syncingGlobal ? 'githubSyncing' : 'githubSyncNow')}
                  </Button>
               </div>
            </header>

            {/* Permanent accessible live status region */}
            <div role="status" aria-live="polite" className={statusText ? 'gh-glass-panel rounded-xl px-3.5 py-2 text-xs text-foreground' : 'sr-only'}>
               {statusText}
            </div>

            {!data && (
               <div role="status" className="gh-glass-panel rounded-2xl p-5 text-sm text-muted-foreground">
                  {t('githubNotConfigured')}
               </div>
            )}

            {error && (
               <div role="alert"
                  className="flex flex-wrap items-center justify-between gap-2 rounded-2xl border border-destructive/40 bg-destructive/10 px-4 py-3 text-sm text-destructive">
                  <div className="flex min-w-0 items-center gap-2">
                     <AlertCircle aria-hidden="true" className="size-4 shrink-0" />
                     <span className="min-w-0 break-words">{formatNotice(error)}</span>
                  </div>
                  <Button type="button" size="xs" variant="outline" onClick={() => filter === null ? setFilter('') : reload()}>
                     {t('githubRetry')}
                  </Button>
               </div>
            )}

            {data && (
               <>
                  {/* 4 KPI cards strip */}
                  <div className="grid grid-cols-2 gap-3 lg:grid-cols-4">
                     <KpiCard label={t('githubKpiRepos')} value={enabledCount} suffix={`/ ${formatNumber(repos.length)}`}
                        icon={<FolderGit2 className="size-4" />}
                        onEnterHero={() => setOrbState(true, false)} onLeaveHero={() => setOrbState(false)} />
                     <KpiCard label={t('githubKpiOpenPRs')} value={openPRs}
                        icon={<GitPullRequest className="size-4" />}
                        onEnterHero={() => setOrbState(true, false)} onLeaveHero={() => setOrbState(false)} />
                     <KpiCard label={t('githubKpiOpenIssues')} value={openIssues}
                        icon={<CircleDot className="size-4" />}
                        onEnterHero={() => setOrbState(true, false)} onLeaveHero={() => setOrbState(false)} />
                     <KpiCard label={t('githubKpiYearActivity')} value={yearTotal} suffix={t('ghTimesUnit')}
                        icon={<Activity className="size-4" />}
                        onEnterHero={() => setOrbState(true, false)} onLeaveHero={() => setOrbState(false)} />
                  </div>

                  {/* Radix Tabs + Frosted Glass Filter Dock */}
                  <Tabs value={tab} onValueChange={handleTabChange} className="space-y-4">
                     <div className="gh-glass-dock flex flex-wrap items-center justify-between gap-3 rounded-2xl px-3 py-2.5 sm:px-4">
                        <TabsList className="h-8 bg-muted/70">
                           <TabsTrigger value="overview" className="text-xs sm:text-sm">{t('githubOverview')}</TabsTrigger>
                           <TabsTrigger value="items" className="text-xs sm:text-sm">{t('githubItems')}</TabsTrigger>
                           <TabsTrigger value="repositories" className="text-xs sm:text-sm">{t('githubRepositories')}</TabsTrigger>
                        </TabsList>

                        <div className="flex flex-wrap items-center gap-2">
                           <select value={repo} onChange={(event) => setFilter(event.target.value)}
                              aria-label={t('githubRepositories')}
                              className="h-8 rounded-lg border border-input bg-background/80 px-2.5 text-base text-foreground shadow-2xs transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring md:text-xs">
                              <option value="">{t('githubAllRepos')}</option>
                              {repoOptions.map((entry) => (
                                 <option key={entry.repo} value={entry.repo}>{entry.full_name}</option>
                              ))}
                           </select>

                           <div className="inline-flex h-8 items-center rounded-lg border border-input bg-background/80 shadow-2xs">
                              <button type="button" aria-label={t('githubPrevYear')} disabled={year <= 2008}
                                 onClick={() => setYear((y) => Math.max(2008, y - 1))}
                                 className="inline-flex h-full items-center px-1.5 text-muted-foreground hover:text-foreground disabled:opacity-30 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring">
                                 <ChevronLeft aria-hidden="true" className="size-3.5" />
                              </button>
                              <span className="px-1.5 font-mono text-xs font-medium text-foreground tabular-nums">{year}</span>
                              <button type="button" aria-label={t('githubNextYear')} disabled={year >= 2100}
                                 onClick={() => setYear((y) => Math.min(2100, y + 1))}
                                 className="inline-flex h-full items-center px-1.5 text-muted-foreground hover:text-foreground disabled:opacity-30 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring">
                                 <ChevronRight aria-hidden="true" className="size-3.5" />
                              </button>
                           </div>

                           <input type="date" value={date} aria-label={t('githubDate')}
                              onChange={(event) => { if (event.target.value) handleSelectDate(event.target.value); }}
                              className="h-8 rounded-lg border border-input bg-background/80 px-2.5 font-mono text-base text-foreground shadow-2xs transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring md:text-xs" />
                        </div>
                     </div>

                     <div className="gh-tab-stage">
                        <TabsContent value="overview" className="mt-0 space-y-5">
                           <GitHubHeatmap
                              year={year}
                              selectedDate={date}
                              heatmap={board?.heatmap ?? []}
                              dimension={dimension}
                              loading={loading}
                              onDimensionChange={setDimension}
                              onSelectDate={handleSelectDate}
                           />
                           <GitHubDailyFeed
                              date={date}
                              todayStr={todayStr}
                              activities={board?.daily?.activities ?? []}
                              heatmap={board?.heatmap ?? []}
                              dimension={dimension}
                              repoColorMap={repoColorMap}
                              canWrite={canWrite}
                              syncing={syncingGlobal}
                              onSelectDate={handleSelectDate}
                              onSync={() => sync(repo)}
                           />
                        </TabsContent>

                        <TabsContent value="items" className="mt-0">
                           <GitHubItemsPanel
                              items={items}
                              projects={projects}
                              repoColorMap={repoColorMap}
                              loading={loading}
                           />
                        </TabsContent>

                        <TabsContent value="repositories" className="mt-0">
                           <GitHubReposPanel
                              repos={repos}
                              availableRepos={board?.available_repos ?? []}
                              syncState={board?.sync_state ?? []}
                              canWrite={canWrite}
                              busy={busy}
                              onSyncRepo={(alias) => sync(alias)}
                              onSaveColor={saveColor}
                              onToggleRepo={toggle}
                              onRemoveRepo={remove}
                              onTrackRepo={track}
                           />
                        </TabsContent>
                     </div>
                  </Tabs>
               </>
            )}
         </div>
      </div>
   );
}
