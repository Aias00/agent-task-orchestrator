import { errorNotice, type Notice } from './i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import { lazy, Suspense, type MouseEvent, useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { ArrowLeft, BarChart3, ClipboardList, FolderKanban } from 'lucide-react';
import { canAppearInInbox, hasAnswerableQuestion, isTemporalSort, sameTask, visibleGroups, type BoardSort, type Card, type Filters, type Gap, type Lane, type Target } from './model/board-model';
import { BoardRequestError, isAccessDenied, type BoardCapabilities, type WorkbenchData } from './data/board-data';
import { insightsPanelID } from './model/board-insights';
import { readRoute, routeHref, viewTitles, type Route, type View } from './model/board-routes';
import { ObservationGaps } from './components/board/observation-gaps';
import { GroupedIssuesView } from './components/board/grouped-issues-view';
import { ReviewRoundProvider } from './components/task/review-round';
import { ReviewEvidence } from './components/task/review-evidence';
import IssueDetails, { type DetailSection } from './components/task/issue-details';
import { Peek } from './components/task/peek';
import { TaskActions } from './components/task/task-actions';
import { CreateTask } from './components/task/create-task';
import { Preflight } from './components/task/preflight';
import Header from './components/layout/header/header';
import MainLayout from './components/layout/main-layout';
import { SavedViews } from './components/layout/header/saved-views';
import { AppSidebar } from './components/layout/sidebar/app-sidebar';
import { runViewTransition } from './lib/view-transition';
import { Button } from './components/ui/button';
import { useBoard } from './hooks/use-board';
import { useTask } from './hooks/use-task';
import { displayCollection } from './model/display-preferences';
import { changeDisplay, useDisplay } from './model/display-store';
import { useIsMobile } from './hooks/use-mobile';
import type { openSavedView } from './data/insights-data';

const GitHubView = lazy(() => import('./components/github/github-view').then((m) => ({ default: m.GitHubView })));
const GoalsBrief = lazy(() => import('./components/board/goals-brief').then((m) => ({ default: m.GoalsBrief })));
const InsightsPanel = lazy(() => import('./components/board/insights-panel').then((m) => ({ default: m.InsightsPanel })));

function Status({ children }: { children: React.ReactNode }) {
   return <p role="status" className="px-4 py-5 text-sm text-muted-foreground">{children}</p>;
}

export function Workbench({ base, data, actions, canControl, canAnswer, readViews, saveViews, validate, submit, cluster }: {
   base: string; data?: WorkbenchData; actions: boolean; canControl?: boolean; canAnswer?: boolean; readViews: boolean; saveViews: boolean; validate: boolean; submit?: boolean; cluster?: boolean;
}) {
   const { t, formatNotice, formatNumber } = useLocale();
   const [route, setRoute] = useState(() => readRoute(new URL(location.href), base));
   const [cursors, setCursors] = useState<string[]>([]);
   const [selection, setSelection] = useState<Pick<Target, 'root_task_id' | 'task_id'>>();
   const [member, setMember] = useState<{ root: string; trail: string[] }>();
   const [refreshVersion, setRefreshVersion] = useState(0);
   const [viewVersion, setViewVersion] = useState(0);
   const [searchSignal, setSearchSignal] = useState(0);
   const [liveCaps, setLiveCaps] = useState<BoardCapabilities>();
   const [detailSection, setDetailSection] = useState<DetailSection>('all');
   const [deniedReview, setDeniedReview] = useState<string>();
   const [denied, setDenied] = useState<Notice>();
   const [insightsOpen, setInsightsOpen] = useState(false);
   const [briefView, setBriefView] = useState<'default' | 'acceptance' | 'changes'>();
   const briefOpen = Boolean(briefView);
   const [dark, setDark] = useState(() => {
      try {
         const saved = window.localStorage.getItem('ato-workbench-theme');
         if (saved === 'dark') return true;
         if (saved === 'light') return false;
      } catch { /* ignore unavailable storage */ }
      return window.matchMedia('(prefers-color-scheme: dark)').matches;
   });
   const peekTrigger = useRef<HTMLButtonElement>(null);
   const insightsTrigger = useRef<HTMLButtonElement>(null);
   const briefTrigger = useRef<HTMLButtonElement>(null);
   const drawer = useIsMobile(1024);
   const { view, target } = route;
   const collection = displayCollection(view, route.filters.project_id);
   const browserDisplay = useDisplay(collection);
   const display = { ...browserDisplay, sort: route.filters.sort ?? browserDisplay.sort };
   const filters = route.filters.sort || display.sort === 'authority' ? route.filters : { ...route.filters, sort: display.sort };
   const temporalSort = isTemporalSort(filters.sort) ? filters.sort : undefined;
   const browseLink = useCallback(({ view, filters }: Route) => {
      const sort = filters.sort ?? (browserDisplay.sort === 'authority' ? undefined : browserDisplay.sort);
      return routeHref(base, { view, filters: { ...filters, sort } });
   }, [base, browserDisplay.sort]);
   const browseHref = browseLink(route);
   const effectiveActions = liveCaps?.can_act ?? actions;
   const effectiveControl = liveCaps?.can_control ?? canControl ?? actions;
   const effectiveAnswer = liveCaps?.can_answer ?? canAnswer ?? actions;
   const effectiveSubmit = liveCaps?.can_submit ?? Boolean(submit);

   useEffect(() => {
      if (!data?.readCapabilities || refreshVersion === 0) return;
      const controller = new AbortController();
      void data.readCapabilities(controller.signal).then((caps) => {
         if (!controller.signal.aborted) setLiveCaps(caps);
      }, error => {
         if (!controller.signal.aborted && error instanceof BoardRequestError && [401, 403].includes(error.status)) {
            setLiveCaps({ can_act: false, can_answer: false, can_control: false, can_submit: false });
         }
      });
      return () => controller.abort();
   }, [data, refreshVersion]);

   const targetKey = target ? JSON.stringify([target.root_task_id, target.task_id]) : '';
   useEffect(() => {
      setDetailSection('all');
   }, [targetKey]);

   const boardPaused = Boolean(target) || view === 'github';
   const { page, loading, error, accessDenied, stale } = useBoard(data, filters, {
      cursor: cursors.at(-1), standaloneOnly: view === 'standalone' && Boolean(temporalSort),
   }, refreshVersion, viewVersion, boardPaused);
   const memberActive = member && page?.groups.some((lane) => lane.root_task_id === member.root);
   const continued = useBoard(memberActive ? data : undefined, filters,
      { root: member?.root, memberCursor: member?.trail.at(-1) }, refreshVersion, 0, boardPaused);
   const memberLane = continued.page?.groups.find((lane) => lane.root_task_id === member?.root);
   const activePage = page && memberActive && memberLane
      ? { ...page, groups: page.groups.map((lane) => lane.root_task_id === member.root ? memberLane : lane) } : page;
   const groups = visibleGroups(activePage, view);
   const inbox = view === 'inbox';
   const inboxTaskIDs = inbox ? new Set(groups.flatMap(({ cards }) => cards.map(({ task_id }) => task_id))) : undefined;
   const gaps = (page?.missing_sources ?? []).filter(({ task_id }) => !inboxTaskIDs || inboxTaskIDs.has(task_id));
   const gapKey = (gap: Gap) => JSON.stringify([gap.source, gap.task_id, gap.code, gap.observed_at]);
   const knownGaps = new Set(gaps.map(gapKey));
   for (const lane of groups) {
      const cards = !inbox && lane.kind === 'parent' && lane.root_matched ? [lane.root, ...lane.cards] : lane.cards;
      for (const card of cards) {
         if (card.display_phase !== 'unknown') continue;
         const missing = card.missing_sources?.length ? card.missing_sources : [{
            task_id: card.task_id, source: 'execution_phase', code: 'phase_unavailable', observed_at: card.last_observed_at,
         }];
         for (const gap of missing) {
            const key = gapKey(gap);
            if (!knownGaps.has(key)) gaps.push(gap);
            knownGaps.add(key);
         }
      }
   }
   const inboxGaps = inbox ? [
      ...activePage?.missing_sources ?? [],
      ...activePage?.groups.flatMap(lane => [...lane.missing_sources ?? [],
         ...[lane.root, ...lane.cards].flatMap(card => card.missing_sources ?? [])]) ?? [],
   ] : [];
   const selectedCard = selection && groups.flatMap((lane) => [lane.root, ...lane.cards]).find((card) => sameTask(selection, card));
   const peek = useTask(data, selectedCard, refreshVersion, true, page?.snapshot_sequence, temporalSort);
   const task = useTask(data, denied || accessDenied ? undefined : target, refreshVersion, false, page?.snapshot_sequence, temporalSort);
   const projects = page?.filters?.projects ?? [];
   const projectStats = useMemo(() => {
      const counts = new Map<string, { total: number; active: number; blocked: number }>();
      const seen = new Set<string>();
      for (const lane of page?.groups ?? []) {
         for (const card of [lane.root, ...lane.cards]) {
            if (!card.project_id || seen.has(card.task_id)) continue;
            seen.add(card.task_id);
            const stat = counts.get(card.project_id) ?? { total: 0, active: 0, blocked: 0 };
            stat.total += 1;
            if (card.display_phase === 'running' || card.display_phase === 'verifying' || card.display_phase === 'awaiting_parent_receipt' || card.display_phase === 'reconciling') stat.active += 1;
            else if (card.display_phase === 'blocked' || card.display_phase === 'needs_input') stat.blocked += 1;
            counts.set(card.project_id, stat);
         }
      }
      return counts;
   }, [page]);
   const projectTitle = projects.find(({ id }) => id === filters.project_id)?.label ?? filters.project_id;
   const title = view === 'board' && projectTitle ? projectTitle : t(viewTitles[view]);
   const heading = target ? t('taskDetails') : title;
   const insightsAvailable = !target && view !== 'projects';
   const insightsVisible = insightsAvailable && insightsOpen;
   const projectScope = projectTitle && t('insightsProject', { project: projectTitle });
   const insightsScope = projectScope && view === 'board'
      ? projectScope : [title, projectScope].filter(Boolean).join(' · ');

   function restoreInsightsFocus() {
      insightsTrigger.current?.focus({ preventScroll: true });
   }

   function closeInsights() {
      setInsightsOpen(false);
      if (!drawer) restoreInsightsFocus();
   }

   useEffect(() => {
      document.documentElement.classList.toggle('dark', dark);
      try {
         window.localStorage.setItem('ato-workbench-theme', dark ? 'dark' : 'light');
      } catch { /* ignore unavailable storage */ }
   }, [dark]);

   useEffect(() => {
      const readLocation = () => {
         const next = readRoute(new URL(location.href), base);
         setRoute(next);
         if (browseLink(next) !== browseHref) {
            setCursors([]);
            setMember(undefined);
            peekTrigger.current = null;
         }
         setSelection(undefined);
         setDenied(undefined);
         setDeniedReview(undefined);
         setBriefView(undefined);
      };
      window.addEventListener('popstate', readLocation);
      return () => window.removeEventListener('popstate', readLocation);
   }, [base, browseHref, browseLink]);

   useEffect(() => {
      if (!target) peekTrigger.current?.focus({ preventScroll: true });
   }, [target]);

   // Keep the same button and scroll container mounted during Peek and refreshes.
   function restoreFocus(event: Event) {
      event.preventDefault();
      if (peekTrigger.current?.isConnected) peekTrigger.current.focus({ preventScroll: true });
      else document.querySelector<HTMLButtonElement>('[data-sidebar="trigger"]')?.focus({ preventScroll: true });
   }

   function questionTarget(card: Card): Target {
      const refs = hasAnswerableQuestion(card) ? card.questions?.filter(ref => ref.occurrence_id) : undefined;
      return { root_task_id: card.root_task_id, task_id: card.task_id,
         ...(refs?.length === 1 && { occurrence_id: refs[0].occurrence_id }) };
   }

   function openPeek(card: Card, trigger: HTMLButtonElement) {
      peekTrigger.current = trigger;
      if (view === 'inbox') {
         navigate({ view, filters, target: questionTarget(card) }, false);
         return;
      }
      setSelection({ root_task_id: card.root_task_id, task_id: card.task_id });
   }

   function navigate(next: Route, resetPage = true) {
      const href = routeHref(base, next);
      if (href !== location.pathname + location.search) history.pushState(null, '', href);
      setRoute(next);
      if (resetPage) {
         setCursors([]);
         setMember(undefined);
         peekTrigger.current = null;
      }
      setDenied(undefined);
      setDeniedReview(undefined);
      setSelection(undefined);
      setBriefView(undefined);
   }

   function clickLink(event: MouseEvent) {
      if (event.defaultPrevented || event.button !== 0 || event.metaKey || event.ctrlKey || event.altKey || event.shiftKey) return;
      const anchor = (event.target as Element).closest('a[href]');
      if (!(anchor instanceof HTMLAnchorElement) || anchor.target || anchor.origin !== location.origin || !anchor.pathname.startsWith(base)) return;
      event.preventDefault();
      const next = readRoute(new URL(anchor.href), base);
      navigate(next, browseLink(next) !== browseHref);
   }

   function linkFor(task: Target) {
      return routeHref(base, { view, filters, target: task });
   }

   function originalTaskHref(card: Pick<Target, 'task_id'>) {
      const mount = '/workbench/board/';
      if (base.endsWith(mount)) {
         return base.slice(0, -mount.length) + '/tasks/' + encodeURIComponent(card.task_id);
      }
   }

   function actionLink(card: Card) {
      if (effectiveAnswer && canAppearInInbox(card)) return { href: linkFor(questionTarget(card)), label: t(hasAnswerableQuestion(card) ? 'answerQuestion' : 'viewTask') };
   }

   function showGaps(gaps: Gap[], lanes: Lane[]) {
      return data && <ObservationGaps gaps={gaps} lanes={lanes} data={data} linkFor={linkFor}
         openTask={task => navigate({ view, filters, target: task }, false)} />;
   }

   function onView(next: View) {
      const targetRoute: Route = { view: next, filters: { ...(next === 'inbox' && { assigned_to_me: true }), sort: temporalSort } };
      if (next === view || (view !== 'github' && next !== 'github')) {
         navigate(targetRoute);
         return;
      }
      runViewTransition('vt-stage-shift', () => navigate(targetRoute));
   }

   const toggleTheme = useCallback((event?: MouseEvent<HTMLButtonElement>) => {
      let origin: { x: number; y: number } | undefined;
      if (event) {
         if (event.clientX > 0 || event.clientY > 0) {
            origin = { x: event.clientX, y: event.clientY };
         } else {
            const rect = event.currentTarget.getBoundingClientRect();
            origin = { x: rect.left + rect.width / 2, y: rect.top + rect.height / 2 };
         }
      }
      runViewTransition('vt-theme-reveal', () => setDark((prev) => !prev), origin);
   }, []);

   function onFilter(next: Filters) {
      navigate({ view, filters: next });
   }

   function onSort(sort: BoardSort) {
      if (display.sort === sort) return;
      // Preserve the previous sort for Back when it came from browser storage.
      if (!route.filters.sort) history.replaceState(null, '', routeHref(base, { ...route, filters: { ...filters, sort: display.sort } }));
      changeDisplay(collection, { sort });
      navigate({ ...route, filters: { ...filters, sort } });
   }

   function onResetSort() {
      if (filters.sort) navigate({ ...route, filters: { ...filters, sort: undefined } });
   }

   function paginate(next: string[]) {
      setCursors(next);
      setMember(undefined);
      setSelection(undefined);
   }

   function paginateMembers(root: string, next?: string) {
      const trail = member?.root === root ? member.trail : [];
      const updated = next ? [...trail, next] : trail.slice(0, -1);
      setMember(updated.length ? { root, trail: updated } : undefined);
   }

   const onDenied = useCallback((error: unknown) => {
      if (isAccessDenied(error)) setDenied(errorNotice(error, 'signInRequired'));
   }, []);

   const detail = !denied && !accessDenied ? task.detail : undefined;
   const detailReady = Boolean(detail) && !task.loading && !task.error;
   const reviewKey = JSON.stringify([target, detail?.selectedRun, detail?.card.generation, detail?.reviewSelection,
      detail?.reviewBudgetOccurrence, detail?.questions?.map(q => q.occurrenceId), effectiveActions, effectiveAnswer, effectiveControl]);
   const onEvidenceDenied = useCallback((error: unknown) => {
      if (error instanceof BoardRequestError && error.status === 401) {
         onDenied(error);
         return;
      }
      // A hidden evidence record may mean the entire task was hidden.
      task.recheckAccess();
   }, [onDenied, task.recheckAccess]);
   const onReviewDenied = useCallback((error: unknown) => {
      if (!(error instanceof BoardRequestError && error.status === 401)) setDeniedReview(reviewKey);
      onEvidenceDenied(error);
   }, [onEvidenceDenied, reviewKey]);

   const refresh = useCallback(() => {
      setDenied(undefined);
      setDeniedReview(undefined);
      setRefreshVersion((version) => version + 1);
   }, []);

   useEffect(() => {
      const onKeyDown = (event: KeyboardEvent) => {
         if (event.defaultPrevented || event.metaKey || event.ctrlKey || event.altKey) return;
         const active = event.target as HTMLElement | null;
         if (active && (active.tagName === 'INPUT' || active.tagName === 'TEXTAREA' || active.tagName === 'SELECT' || active.isContentEditable)) return;
         if (document.querySelector('[role="dialog"]')) return;
         if (event.key === '/' && !target && view !== 'projects' && view !== 'github') {
            event.preventDefault();
            setSearchSignal((n) => n + 1);
         } else if (event.key === 'r' && !event.shiftKey) {
            event.preventDefault();
            refresh();
         } else if (event.key === 'Escape' && target) {
            event.preventDefault();
            navigate({ view, filters }, false);
         }
      };
      window.addEventListener('keydown', onKeyDown);
      return () => window.removeEventListener('keydown', onKeyDown);
   }, [target, view, filters, refresh]);

   if (view === 'github') {
      return (
         <div className="contents" onClick={clickLink}>
            <MainLayout sidebar={<AppSidebar view={view} onView={onView} dark={dark} toggleTheme={toggleTheme} inboxCount={page?.assigned_count} signOutAction={data ? base : undefined} />}
               header={<Header title={t('githubTitle')} filters={{}} onFilter={() => {}} sort={display.sort} onSort={() => {}}
                  onResetSort={() => {}} onRefresh={refresh} />}>
               <Suspense fallback={<Status>{t('loadingView')}</Status>}>
                  <GitHubView data={data} refreshVersion={refreshVersion} actions={effectiveControl} />
               </Suspense>
            </MainLayout>
         </div>
      );
   }

   const detailError = denied || task.error || error;
   const briefData = denied || accessDenied ? undefined : data;
   const displayContent = data && readViews && (filters.project_id
      ? <SavedViews key={filters.project_id} data={data} project={filters.project_id} view={view} filters={filters} display={display}
         canSave={saveViews} onOpen={({ route, display }: ReturnType<typeof openSavedView>) => {
            changeDisplay(displayCollection(route.view, route.filters.project_id), display);
            navigate({ ...route, filters: { ...route.filters, sort: display.sort } });
            setViewVersion((version) => version + 1);
         }} />
      : <p className="border-t pt-2 text-xs text-muted-foreground">{t('selectProjectForViews')}</p>);

   return (
      <div className="contents" onClick={clickLink}>
         <MainLayout sidebar={<AppSidebar view={view} onView={onView} dark={dark} toggleTheme={toggleTheme} inboxCount={page?.assigned_count} signOutAction={data ? base : undefined} />}
            header={<Header key={target ? 'detail' : 'browse'} title={heading} filters={filters} options={page?.filters} onFilter={onFilter} onRefresh={refresh}
               refreshing={loading || task.loading} searchSignal={searchSignal}
               sort={display.sort} onSort={onSort} onResetSort={onResetSort}
               collection={view === 'projects' ? undefined : collection} displayContent={displayContent}
               briefControl={briefData && <Button ref={briefTrigger} type="button" size="xs" className="shrink-0"
                  variant="ghost" title={t('goalsBrief')} aria-label={t('goalsBrief')} aria-haspopup="dialog"
                  aria-expanded={briefOpen} aria-controls={briefOpen ? 'goals-brief' : undefined} onClick={() => setBriefView('default')}>
                  <ClipboardList aria-hidden="true" className="size-4" /><span className="hidden lg:inline">{t('goalsBrief')}</span>
               </Button>}
               insightsControl={insightsAvailable && <Button ref={insightsTrigger} type="button" size="xs" className="size-7"
                  variant={insightsVisible ? 'secondary' : 'ghost'} title={t('insights')} aria-label={t('insights')}
                  aria-expanded={insightsVisible} aria-haspopup={drawer ? 'dialog' : undefined}
                  aria-controls={insightsVisible ? insightsPanelID : undefined} onClick={() => setInsightsOpen(!insightsOpen)}>
                  <BarChart3 aria-hidden="true" className="size-4" />
               </Button>}
               utility={data && (effectiveSubmit || validate && view !== 'inbox') && <>
                  {effectiveSubmit && <CreateTask data={data} cluster={!!cluster} refreshVersion={refreshVersion} snapshotSequence={page?.snapshot_sequence} onCreated={(id) => {
                     refresh();
                     navigate({ view: 'board', filters: {}, target: { root_task_id: id, task_id: id } });
                  }} />}
                  {validate && view !== 'inbox' && <Preflight data={data} refresh={refresh} cluster={!!cluster}
                     refreshVersion={refreshVersion} snapshotSequence={page?.snapshot_sequence} />}
               </>}>
               {target && <div className="w-full border-b px-3 py-2 sm:px-6">
                  <Button size="xs" variant="ghost" asChild>
                     <a href={browseHref}><ArrowLeft className="size-3.5" />{t('backToView', { view: title })}</a>
                  </Button>
               </div>}
            </Header>}>
            <div className={target ? 'hidden' : 'flex h-full min-h-0 min-w-0'}>
               <div className="flex min-h-0 min-w-0 flex-1 flex-col">
                  {!data && <Status>{t('boardNotConfigured')}</Status>}
                  {stale || memberActive && continued.stale ? <div className="flex items-center gap-2 px-4 py-2 text-sm" role="status">
                     {t('taskSortChanged')}<Button size="xs" variant="outline" onClick={() => paginate([])}>{t('restartTaskPages')}</Button>
                  </div> : error && <Status>{formatNotice(error)}{page && t('staleBoard')}</Status>}
                  {!!gaps.length && activePage && (
                     <div className="border-b px-4 py-2">{showGaps(gaps, activePage.groups)}</div>
                  )}
                  {loading && <Status>{t('loadingBoard')}</Status>}
                  {page && view === 'projects' && (
                     projects.length ? <ul className="grid min-h-0 flex-1 content-start grid-cols-1 gap-3 overflow-y-auto p-4 sm:grid-cols-2 lg:grid-cols-3">
                        {projects.map((project) => {
                           const stat = projectStats.get(project.id);
                           return <li key={project.id}>
                              <a href={routeHref(base, { view: 'board', filters: { project_id: project.id, sort: temporalSort } })}
                                 className="flex flex-col gap-2 rounded-lg border bg-card p-4 transition-colors hover:border-foreground/30 hover:bg-accent/40 focus-visible:outline-2 focus-visible:outline-ring">
                                 <span className="flex items-center gap-2 text-sm font-semibold">
                                    <FolderKanban aria-hidden="true" className="size-4 shrink-0 text-muted-foreground" />
                                    <span className="truncate">{project.label}</span>
                                 </span>
                                 <span className="flex flex-wrap gap-x-3 gap-y-1 text-xs text-muted-foreground tabular-nums">
                                    <span>{t('projectTaskCounts', { total: formatNumber(stat?.total ?? 0) })}</span>
                                    {(stat?.active ?? 0) > 0 && <span className="text-emerald-700 dark:text-emerald-400">{t('projectRunningCount', { count: formatNumber(stat!.active) })}</span>}
                                    {(stat?.blocked ?? 0) > 0 && <span className="text-amber-700 dark:text-amber-400">{t('projectBlockedCount', { count: formatNumber(stat!.blocked) })}</span>}
                                 </span>
                              </a>
                           </li>;
                        })}
                     </ul> : <Status>{t('noProjects')}</Status>
                  )}
                  {view !== 'projects' && data &&
                     <GroupedIssuesView key={collection} showGaps={showGaps} actionLink={actionLink} groups={groups}
                        display={display} projects={projects} pageLoaded={Boolean(page)}
                        filters={filters} inboxCoverageGap={Boolean(error || continued.error || stale || continued.stale || inboxGaps.length || gaps.length)}
                        sourceUnavailable={inboxGaps.some(gap => gap.code === 'source_unavailable')}
                        openAcceptance={() => setBriefView('acceptance')}
                        expandPassedTasks={() => changeDisplay(collection, { hide_passed: false })}
                        selectedPhase={filters.display_phase} inbox={inbox} onPeek={openPeek}
                        onMembers={paginateMembers} memberPage={memberActive && member ? {
                           root: member.root, loading: continued.loading, error: continued.error,
                        } : undefined} />}
                  {view !== 'projects' && (cursors.length > 0 || page?.next_cursor) && (
                     <nav aria-label={t('taskPagination')} className="flex shrink-0 gap-2 border-t px-4 py-2">
                        <Button size="xs" variant="outline" disabled={loading || !cursors.length}
                           onClick={() => paginate(cursors.slice(0, -1))}>{t('previousPage')}</Button>
                        <Button size="xs" variant="outline" disabled={loading || !page?.next_cursor}
                           onClick={() => { if (page?.next_cursor) paginate([...cursors, page.next_cursor]); }}>{t('nextPage')}</Button>
                     </nav>
                  )}
               </div>
               {insightsVisible && <Suspense fallback={null}><InsightsPanel view={view} collection={insightsScope} insights={page?.insights}
                  phase={filters.display_phase} loading={loading} failed={Boolean(error)} mobile={drawer}
                  onPhase={(display_phase) => onFilter({ ...filters, display_phase })}
                  close={closeInsights} restoreFocus={restoreInsightsFocus} /></Suspense>}
            </div>
            {target && <ReviewRoundProvider detail={detailReady ? detail : undefined} data={data} denied={deniedReview === reviewKey} onDenied={onReviewDenied}>
            <IssueDetails key={JSON.stringify(target)} detail={detail} data={data}
               target={target} linkFor={linkFor} onDenied={onDenied} onEvidenceDenied={onEvidenceDenied} actions={effectiveControl} ready={detailReady} cluster={cluster} canAnswer={effectiveAnswer} refresh={refresh}
               sort={temporalSort} refreshVersion={refreshVersion} snapshotSequence={page?.snapshot_sequence}
               openGoal={() => setBriefView('default')} openChanges={() => setBriefView('changes')}
               section={detailSection} onSection={setDetailSection}
               originalTaskHref={detail && originalTaskHref(detail.card)} status={
                  detailError ? <Status>{formatNotice(detailError)}</Status>
                     : task.loading || loading ? <Status>{t('loadingTask')}</Status>
                     : !data ? <Status>{t('boardNotConfigured')}</Status>
                     : !detail && <Status>{t('taskNotVisible')}</Status>
               }>
               {detailReady && detail?.reviewSelection && data && <ReviewEvidence data={data} detail={detail} onDenied={onReviewDenied}
                  denied={deniedReview === reviewKey} key={reviewKey} />}
               {data && !denied && !accessDenied && (!deniedReview || detail) && <TaskActions
                  key={JSON.stringify([detail?.card.node, detail?.executionResult?.node_instance, detail?.timeline?.source_instance, detail?.card.run_id, detail?.card.generation, detail?.card.product_id, detail?.unavailable.includes('questionDetailsDenied'), effectiveAnswer, effectiveControl])} detail={detail}
                  actions={effectiveActions} canControl={effectiveControl} canAnswer={effectiveAnswer}
                  ready={detailReady}
                  onJumpToInput={() => setDetailSection('overview')}
                  target={target} data={data} refresh={refresh} onDenied={onDenied} />}
            </IssueDetails></ReviewRoundProvider>}
            {selectedCard && <Peek card={selectedCard} detail={peek.detail} error={peek.error}
               loading={peek.loading} href={linkFor(selectedCard)} linkFor={linkFor} close={() => setSelection(undefined)} restoreFocus={restoreFocus} />}
            {briefOpen && briefData && <Suspense fallback={null}><GoalsBrief data={briefData} initialTask={target} entry={briefView} originalTaskHref={originalTaskHref}
               refreshVersion={refreshVersion} refresh={refresh} close={() => setBriefView(undefined)}
               restoreFocus={() => briefTrigger.current?.focus({ preventScroll: true })}
               openTask={task => navigate({ view, filters, target: task }, false)} /></Suspense>}
         </MainLayout>
      </div>
   );
}
