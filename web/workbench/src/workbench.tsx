import { errorNotice, type Notice } from './i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import { lazy, Suspense, type MouseEvent, useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { ArrowLeft, BarChart3, ClipboardList, FolderKanban } from 'lucide-react';
import { canAppearInInbox, hasAnswerableQuestion, isTemporalSort, sameTask, visibleGroups, type BoardSort, type Card, type Filters, type Gap, type Lane, type SubmissionNotice, type Target } from './model/board-model';
import { BoardRequestError, boardAccessAffected, invalidateBoardAccess, isAccessDenied, type BoardCapabilities, type WorkbenchData } from './data/board-data';
import { insightsPanelID } from './model/board-insights';
import { readRoute, resolvedTaskRoute, routeHref, viewTitles, type Route, type View } from './model/board-routes';
import { ObservationGaps } from './components/board/observation-gaps';
import { GroupedIssuesView } from './components/board/grouped-issues-view';
import { ReviewRoundProvider } from './components/task/review-round';
import IssueDetails, { type DetailSection } from './components/task/issue-details';
import { TaskActions } from './components/task/task-actions';
import { CreateTask } from './components/task/create-task';
import { Preflight, SubmissionDestination } from './components/task/preflight';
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
const ReviewEvidence = lazy(() => import('./components/task/review-evidence').then((m) => ({ default: m.ReviewEvidence })));
const Peek = lazy(() => import('./components/task/peek').then((m) => ({ default: m.Peek })));

// Keep submission routing evidence in this navigation only, out of shareable URLs.
type WorkbenchRoute = Route & { submission?: SubmissionNotice };

function Status({ children }: { children: React.ReactNode }) {
   return <p role="status" className="px-4 py-5 text-sm text-muted-foreground">{children}</p>;
}

export function Workbench({ base, data, actions, canControl, canAnswer, readViews, saveViews, validate, submit, cluster }: {
   base: string; data?: WorkbenchData; actions: boolean; canControl?: boolean; canAnswer?: boolean; readViews: boolean; saveViews: boolean; validate: boolean; submit?: boolean; cluster?: boolean;
}) {
   const { t, formatNotice, formatNumber } = useLocale();
   const [route, setRoute] = useState<WorkbenchRoute>(() => readRoute(new URL(location.href), base));
   const [cursors, setCursors] = useState<string[]>([]);
   const [selection, setSelection] = useState<Pick<Target, 'task_source' | 'root_task_id' | 'task_id'>>();
   const [member, setMember] = useState<{ root: string; source?: string; trail: string[] }>();
   const [refreshVersion, setRefreshVersion] = useState(0);
   const [viewVersion, setViewVersion] = useState(0);
   const [searchSignal, setSearchSignal] = useState(0);
   const [capabilityState, setCapabilityState] = useState<{
      data: WorkbenchData; caps: BoardCapabilities; answerVersion: number; controlVersion: number; draftVersion: number;
   }>();
   const liveCapabilities = capabilityState?.data === data ? capabilityState : undefined;
   const liveCaps = liveCapabilities?.caps;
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
   const [checkedLink, setCheckedLink] = useState<{ data: WorkbenchData; target: Target; error?: Notice }>();
   const currentLink = checkedLink?.data === data && checkedLink?.target === target ? checkedLink : undefined;
   const resolvingLink = Boolean(target?.task_source && data?.resolveTaskLink && !currentLink);
   useEffect(() => {
      const resolve = data?.resolveTaskLink;
      if (!data || !resolve || !target?.task_source) return;
      const controller = new AbortController();
      void resolve(target, controller.signal).then(ids => {
         if (controller.signal.aborted) return;
         if (ids) {
            const next = resolvedTaskRoute(route, ids);
            window.history.replaceState(window.history.state, '', routeHref(base, next));
            setRoute(next);
         } else {
            setCheckedLink({ data, target });
         }
      }).catch(error => {
         if (!controller.signal.aborted) setCheckedLink({ data, target, error: errorNotice(error, 'taskNotVisible') });
      });
      return () => controller.abort();
   }, [base, data, route, target]);
   const collection = displayCollection(view, route.filters.project_id);
   const browserDisplay = useDisplay(collection);
   const display = useMemo(() => ({ ...browserDisplay, sort: route.filters.sort ?? browserDisplay.sort }), [browserDisplay, route.filters.sort]);
   const filters = useMemo(() => route.filters.sort || display.sort === 'authority' ? route.filters : { ...route.filters, sort: display.sort }, [route.filters, display.sort]);
   const temporalSort = isTemporalSort(filters.sort) ? filters.sort : undefined;
   const browseLink = useCallback(({ view, filters }: Route) => {
      const sort = filters.sort ?? (browserDisplay.sort === 'authority' ? undefined : browserDisplay.sort);
      return routeHref(base, { view, filters: { ...filters, sort } });
   }, [base, browserDisplay.sort]);
   const browseHref = browseLink(route);
   const nativeActions = (source?: string) => !source || source === liveCaps?.task_sources?.[0];
   const sourceActions = (source?: string) => !source || Boolean(liveCaps?.task_sources?.includes(source));
   const remoteNodes = (liveCaps?.task_sources?.slice(1).filter(Boolean).length ?? 0) > 0;
   const effectiveActions = liveCaps?.can_act ?? actions;
   const effectiveControl = liveCaps?.can_control ?? canControl ?? actions;
   const effectiveAnswer = liveCaps?.can_answer ?? canAnswer ?? actions;
   const effectiveSubmit = liveCaps?.can_submit ?? Boolean(submit);

   // Older single-authority mounts supply the initial permissions in HTML.
   // A bound page or a qualified link also needs the current source registry.
   const needsRegistry = Boolean(data?.serverRendered || filters.board_source || target?.task_source);
   const sourceRemoved = Boolean(target?.task_source && !resolvingLink && liveCaps && !sourceActions(target.task_source));
   const detailChecksCapabilities = Boolean(target && !resolvingLink && !currentLink?.error && !sourceRemoved && (data?.serverRendered || target.task_source));
   useEffect(() => data?.watchCapabilities?.(caps => {
      setCapabilityState(previous => {
         const prior = previous?.data === data ? previous : undefined;
         const lostAnswerAccess = !caps.can_answer && prior?.caps.can_answer !== false;
         const lostControlAccess = caps.can_control === false && prior?.caps.can_control !== false;
         // Retire the previous editors even if React batches revocation
         // and subsequent re-authorization in the same render.
         return {
            data, caps, answerVersion: (prior?.answerVersion ?? 0) + Number(lostAnswerAccess),
            controlVersion: (prior?.controlVersion ?? 0) + Number(lostControlAccess),
            draftVersion: (prior?.draftVersion ?? 0) + Number(Boolean(
               prior?.caps.can_read_drafts && !caps.can_read_drafts || prior?.caps.can_save_drafts && !caps.can_save_drafts)),
         };
      });
   }), [data]);
   useEffect(() => {
      if (!data?.readCapabilities || detailChecksCapabilities || (!needsRegistry && refreshVersion === 0)) return;
      const controller = new AbortController();
      void data.readCapabilities(controller.signal).catch((error) => {
         if (!controller.signal.aborted && isAccessDenied(error) && error.status !== 404) {
            invalidateBoardAccess(data, error, 'all');
         }
      });
      return () => controller.abort();
   }, [data, refreshVersion, needsRegistry, detailChecksCapabilities]);

   const targetKey = target ? JSON.stringify([target.task_source, target.root_task_id, target.task_id]) : '';
   useEffect(() => {
      setDetailSection('all');
   }, [targetKey]);

   const boardPaused = Boolean(target) || view === 'github';
   const { page, loading, error, accessDenied, accessOwner, stale } = useBoard(data, filters, {
      source: filters.board_source, cursor: cursors.at(-1), standaloneOnly: view === 'standalone' && Boolean(temporalSort),
   }, refreshVersion, viewVersion, boardPaused);
   const memberActive = member && page?.groups.some((lane) => lane.task_source === member.source && lane.root_task_id === member.root);
   const continued = useBoard(memberActive ? data : undefined, filters,
      { source: member?.source, root: member?.root, memberCursor: member?.trail.at(-1) }, refreshVersion, 0, boardPaused);
   const memberLane = continued.page?.groups.find((lane) => lane.task_source === member?.source && lane.root_task_id === member?.root);
   const activePage = useMemo(() => page && memberActive && memberLane
      ? { ...page, groups: page.groups.map((lane) => lane.task_source === member.source && lane.root_task_id === member.root ? memberLane : lane) } : page,
      [page, memberActive, memberLane, member?.source, member?.root]);
   const groups = useMemo(() => visibleGroups(activePage, view), [activePage, view]);
   const inbox = view === 'inbox';
   const inboxTaskIDs = inbox ? new Set(groups.flatMap(({ cards }) => cards.map(card => card.task_ref ?? card.task_id))) : undefined;
   const gaps = (page?.missing_sources ?? []).filter(gap => !inboxTaskIDs || inboxTaskIDs.has(gap.task_ref ?? gap.task_id));
   const gapKey = (gap: Gap) => JSON.stringify([gap.task_source, gap.source, gap.task_id, gap.code, gap.observed_at]);
   const knownGaps = new Set(gaps.map(gapKey));
   for (const lane of groups) {
      const cards = !inbox && lane.kind === 'parent' && lane.root_matched ? [lane.root, ...lane.cards] : lane.cards;
      for (const card of cards) {
         if (card.display_phase !== 'unknown') continue;
         const missing = card.missing_sources?.length ? card.missing_sources : [{
            task_source: card.task_source, task_id: card.task_id, source: 'execution_phase', code: 'phase_unavailable', observed_at: card.last_observed_at,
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
   const peekSequence = selectedCard && memberLane?.cards.includes(selectedCard)
      ? continued.page?.snapshot_sequence : page?.snapshot_sequence;
   const peek = useTask(data, selectedCard, refreshVersion, true, peekSequence, temporalSort);
   const targetDenied = data && target && (resolvingLink || currentLink?.error || sourceRemoved || accessDenied && boardAccessAffected(data, target.task_source, accessOwner) ||
      page?.source_errors?.some(issue => boardAccessAffected(data, target.task_source, issue.task_source) &&
         ['AUTH_REQUIRED', 'FORBIDDEN'].includes(issue.code)));
   const task = useTask(data, denied || targetDenied ? undefined : target, refreshVersion, false, page?.snapshot_sequence, temporalSort);
   const projects = page?.filters?.projects ?? [];
   const projectStats = useMemo(() => {
      const counts = new Map<string, { total: number; active: number; blocked: number }>();
      const seen = new Set<string>();
      for (const lane of page?.groups ?? []) {
         for (const card of [lane.root, ...lane.cards]) {
            if (!card.project_id || seen.has(card.task_ref ?? card.task_id)) continue;
            seen.add(card.task_ref ?? card.task_id);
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
      return { task_source: card.task_source, root_task_id: card.root_task_id, task_id: card.task_id,
         ...(refs?.length === 1 && { occurrence_id: refs[0].occurrence_id }) };
   }

   function openPeek(card: Card, trigger: HTMLButtonElement) {
      peekTrigger.current = trigger;
      if (view === 'inbox') {
         navigate({ view, filters, target: questionTarget(card) }, false);
         return;
      }
      setSelection({ task_source: card.task_source, root_task_id: card.root_task_id, task_id: card.task_id });
   }

   const navigate = useCallback((next: WorkbenchRoute, resetPage = true) => {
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
   }, [base]);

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

   function originalTaskHref(card: Pick<Target, 'task_id' | 'task_source'>) {
      const mount = '/workbench/board/';
      if (nativeActions(card.task_source) && base.endsWith(mount)) {
         return base.slice(0, -mount.length) + '/tasks/' + encodeURIComponent(card.task_id);
      }
   }

   const parentLanes = new Map(groups.filter(lane => lane.kind === 'parent').map(lane => [lane.root, lane]));
   const mayAnswer = (card: Card) => sourceActions(card.task_source) && effectiveAnswer && hasAnswerableQuestion(card);
   function decisionLink(card: Card) {
      const occurrence_id = mayAnswer(card) && card.questions?.length === 1 ? card.questions[0].occurrence_id : undefined;
      return linkFor({ task_source: card.task_source, root_task_id: card.root_task_id, task_id: card.task_id, occurrence_id });
   }
   function actionLink(card: Card) {
      const lane = parentLanes.get(card);
      if (lane && ['blocked', 'needs_input'].includes(card.display_phase)) {
         const blocker = lane.cards.find(member => member.review === 'awaiting_review_budget' &&
            ['blocked', 'needs_input'].includes(member.display_phase) && member.responsible === 'human');
         if (blocker) {
            const waiting = lane.cards.filter(member => member.display_phase === 'waiting_dependency').length;
            const label = t('reviewBudgetBlocker', { member: blocker.child_key || blocker.title });
            return {
               href: decisionLink(blocker),
               label: waiting ? label + ' · ' + t('pendingDependencies', { count: waiting }) : label,
            };
         }
      }
      if (mayAnswer(card)) return { href: decisionLink(card), label: t('answerQuestion') };
      if (sourceActions(card.task_source) && effectiveAnswer && canAppearInInbox(card)) return { href: linkFor(questionTarget(card)), label: t(hasAnswerableQuestion(card) ? 'answerQuestion' : 'viewTask') };
   }

   function showGaps(gaps: Gap[], lanes: Lane[]) {
      return data && <ObservationGaps gaps={gaps} lanes={lanes} data={data} linkFor={linkFor}
         openTask={task => navigate({ view, filters, target: task }, false)} />;
   }

   function onView(next: View) {
      const targetRoute: Route = { view: next, filters: {
         board_source: filters.board_source, ...(next === 'inbox' && { assigned_to_me: true }), sort: temporalSort,
      } };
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

   function paginateMembers(lane: Lane, next?: string) {
      const { root_task_id: root, task_source: source } = lane;
      const trail = member?.root === root && member.source === source ? member.trail : [];
      const updated = next ? [...trail, next] : trail.slice(0, -1);
      setMember(updated.length ? { root, source, trail: updated } : undefined);
   }

   const onDenied = useCallback((error: unknown) => {
      if (data) invalidateBoardAccess(data, error, target?.task_source);
      if (isAccessDenied(error)) setDenied(errorNotice(error, 'signInRequired'));
   }, [data, target?.task_source]);

   const detail = !denied && !targetDenied ? task.detail : undefined;
   const inputReady = Boolean(detail) && !task.loading && !task.error && !detail?.bindingUnavailable;
   const detailReady = inputReady && !detail?.unavailable.includes('currentBoardSummary');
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
   }, [target, view, filters, refresh, navigate]);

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

   const detailError = denied || task.error || (!accessDenied || targetDenied ? error : undefined);
   const briefSource = target ? target.task_source : filters.board_source;
   const briefData = denied || (target ? targetDenied : accessDenied) || !nativeActions(briefSource) ? undefined : data;
   const planAccess = !accessDenied && !targetDenied && !denied && nativeActions(filters.board_source) && nativeActions(target?.task_source);
   const displayContent = data && nativeActions(filters.board_source) && readViews && (filters.project_id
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
                  {effectiveSubmit && <CreateTask data={data} cluster={!!cluster} defaultNode={liveCaps?.default_node} remoteNodes={remoteNodes} refreshVersion={refreshVersion} snapshotSequence={page?.snapshot_sequence} onCreated={({ task_id, task_source, ...submission }) => {
                     refresh();
                     navigate({ view: 'board', filters: {}, submission, target: { task_source, root_task_id: task_id, task_id } });
                  }} />}
                  {validate && view !== 'inbox' && <Preflight data={data} refresh={refresh} cluster={!!cluster} defaultNode={liveCaps?.default_node}
                     key={JSON.stringify([filters.board_source, filters.project_id, planAccess, liveCapabilities?.draftVersion ?? 0])}
                     project={filters.project_id} readPlans={planAccess && liveCaps?.can_read_drafts} savePlans={planAccess && liveCaps?.can_save_drafts}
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
                  {Boolean(liveCaps?.task_sources?.length) && <div className="flex flex-wrap items-center gap-2 border-b px-4 py-2 text-xs">
                     <label htmlFor="board-source">{t('taskSource')}</label>
                     <select id="board-source" value={filters.board_source ?? liveCaps?.task_sources?.[0] ?? ''} className="max-w-56 bg-background"
                        onChange={e => onFilter({ ...filters, board_source: e.target.value || undefined, node: undefined, project_id: undefined })}>
                        <option value="all">{t('allTaskSources')}</option>
                        {!liveCaps?.task_sources?.[0] && <option value="">{t('localDefault')}</option>}
                        {filters.board_source && filters.board_source !== 'all' && !sourceActions(filters.board_source) &&
                           <option value={filters.board_source} disabled>{filters.board_source}</option>}
                        {liveCaps?.task_sources?.filter(Boolean).map(id => <option key={id} value={id}>{id}</option>)}
                     </select>
                     {filters.board_source === 'all' && <span className="text-muted-foreground">{t('joinedReadHint')}</span>}
                  </div>}
                  {!!page?.source_errors?.length && <div role="status" className="border-b px-4 py-2 text-xs">
                     {page.source_errors.map(issue => <p key={issue.task_source}>
                        {t(['AUTH_REQUIRED', 'FORBIDDEN'].includes(issue.code) ? 'sourceDenied' : 'sourceUnavailable',
                           { source: issue.task_source })} · {issue.code}
                     </p>)}
                  </div>}
                  {!data && <Status>{t('boardNotConfigured')}</Status>}
                  {stale || memberActive && continued.stale ? <div className="flex items-center gap-2 px-4 py-2 text-sm" role="status">
                     {t('taskSortChanged')}<Button size="xs" variant="outline" onClick={() => paginate([])}>{t('restartTaskPages')}</Button>
                  </div> : error && !(target && accessDenied) && <Status>{formatNotice(error)}{page && t('staleBoard')}</Status>}
                  {!!gaps.length && activePage && (
                     <div className="border-b px-4 py-2">{showGaps(gaps, activePage.groups)}</div>
                  )}
                  {loading && <Status>{t('loadingBoard')}</Status>}
                  {page && view === 'projects' && (
                     projects.length ? <ul className="grid min-h-0 flex-1 content-start grid-cols-1 gap-3 overflow-y-auto p-4 sm:grid-cols-2 lg:grid-cols-3">
                        {projects.map((project) => {
                           const stat = projectStats.get(project.id);
                           return <li key={project.id}>
                              <a aria-label={project.label}
                                 href={routeHref(base, { view: 'board', filters: { board_source: filters.board_source, project_id: project.id, sort: temporalSort } })}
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
                        openAcceptance={briefData ? () => setBriefView('acceptance') : undefined}
                        expandPassedTasks={() => changeDisplay(collection, { hide_passed: false })}
                        selectedPhase={filters.display_phase} inbox={inbox} onPeek={openPeek}
                        selectionResetKey={JSON.stringify([view, filters, cursors.at(-1) ?? '', member?.source ?? '', member?.root ?? '', member?.trail.at(-1) ?? '', targetKey])}
                        onMembers={paginateMembers} memberPage={memberActive && member ? {
                           root: member.root, source: member.source, loading: continued.loading, error: continued.error,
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
               actionKey={!denied && !targetDenied ? task.actionKey : undefined}
               parent={task.parent}
               inputReady={inputReady} ready={detailReady} cluster={cluster} canAnswer={effectiveAnswer}
               controlVersion={liveCapabilities?.controlVersion}
               target={target} linkFor={linkFor} onDenied={onDenied} onEvidenceDenied={onEvidenceDenied} actions={nativeActions(target.task_source) && effectiveControl} refresh={refresh}
               sort={temporalSort} refreshVersion={refreshVersion} snapshotSequence={page?.snapshot_sequence}
               openGoal={briefData ? () => setBriefView('default') : undefined} openChanges={briefData ? () => setBriefView('changes') : undefined}
               section={detailSection} onSection={setDetailSection}
               originalTaskHref={detail && originalTaskHref(detail.card)} status={
                  resolvingLink ? <Status>{t('loadingTask')}</Status>
                     : currentLink?.error ? <Status>{formatNotice(currentLink.error)}</Status>
                     : sourceRemoved ? <Status>{t('sourceDenied', { source: target.task_source })}</Status>
                     : detailError ? <Status>{formatNotice(detailError)}</Status>
                     : task.loading || loading ? <Status>{t('loadingTask')}</Status>
                     : !data ? <Status>{t('boardNotConfigured')}</Status>
                     : !detail && <Status>{t('taskNotVisible')}</Status>
               }>
               {detailReady && detail?.reviewSelection && data && <Suspense fallback={null}><ReviewEvidence data={data} detail={detail} onDenied={onReviewDenied}
                  denied={deniedReview === reviewKey} key={reviewKey} /></Suspense>}
               {detail && route.submission && !detail.card.intervention_notice && <SubmissionDestination receipt={route.submission} />}
               {data && sourceActions(target.task_source) && !denied && !targetDenied && (!deniedReview || detail) && <TaskActions
                  key={task.actionKey} detail={detail} controlVersion={liveCapabilities?.controlVersion ?? 0}
                  actions={effectiveActions} canControl={effectiveControl} canAnswer={effectiveAnswer}
                  answerVersion={liveCapabilities?.answerVersion ?? 0}
                  ready={detailReady}
                  onJumpToInput={() => setDetailSection('overview')}
                  target={target} data={data} refresh={refresh} onDenied={onDenied} />}
            </IssueDetails></ReviewRoundProvider>}
            {selectedCard && <Suspense fallback={null}><Peek card={selectedCard} detail={peek.detail} error={peek.error}
               loading={peek.loading} href={linkFor(selectedCard)} linkFor={linkFor} close={() => setSelection(undefined)} restoreFocus={restoreFocus} /></Suspense>}
            {briefOpen && briefData && <Suspense fallback={null}><GoalsBrief data={briefData} initialTask={target} entry={briefView} originalTaskHref={originalTaskHref}
               refreshVersion={refreshVersion} refresh={refresh} close={() => setBriefView(undefined)}
               restoreFocus={() => briefTrigger.current?.focus({ preventScroll: true })}
               openTask={task => navigate({ view, filters, target: task }, false)} /></Suspense>}
         </MainLayout>
      </div>
   );
}
