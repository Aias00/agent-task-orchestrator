import { type MouseEvent, useEffect, useRef, useState } from 'react';
import { ArrowLeft, FolderKanban } from 'lucide-react';
import { sameTask, visibleGroups, type Card, type Filters, type Target, type TaskDetail } from './board-model';
import { type WorkbenchData } from './board-data';
import { readRoute, routeHref, type Route, type View } from './board-routes';
import { Board } from './components/common/issues/board';
import IssueDetails from './components/common/issues/details/issue-details';
import { Peek } from './components/common/issues/details/peek';
import Header from './components/layout/headers/issues/header';
import MainLayout from './components/layout/main-layout';
import { AppSidebar } from './components/layout/sidebar/app-sidebar';
import { Button } from './components/ui/button';
import { useBoard } from './use-board';

const titles: Record<View, string> = {
   board: '执行任务', projects: '项目', standalone: '独立任务', inbox: '待我处理',
};

function useTask(data: WorkbenchData | undefined, target: Target | undefined): {
   detail?: TaskDetail; error?: string; loading?: boolean;
} {
   const [state, setState] = useState<{ target?: Target; detail?: TaskDetail; error?: string }>({});
   useEffect(() => {
      if (!data?.readTask || !target) return;
      const abort = new AbortController();
      data.readTask(target, abort.signal).then((detail) => {
         if (!abort.signal.aborted) setState({ target, detail });
      }, (error) => {
         if (!abort.signal.aborted) setState({ target, error: error instanceof Error ? error.message : '暂时无法读取任务详情。' });
      });
      return () => abort.abort();
   }, [data, target]);

   return state.target === target ? state : { loading: Boolean(data?.readTask && target) };
}

function Status({ children }: { children: React.ReactNode }) {
   return <p role="status" className="px-4 py-5 text-sm text-muted-foreground">{children}</p>;
}

export function Workbench({ base, data }: { base: string; data?: WorkbenchData }) {
   const [route, setRoute] = useState(() => readRoute(new URL(location.href), base));
   const [cursors, setCursors] = useState<string[]>([]);
   const [selection, setSelection] = useState<Target>();
   const [dark, setDark] = useState(() => window.matchMedia('(prefers-color-scheme: dark)').matches);
   const peekTrigger = useRef<HTMLButtonElement>(null);
   const { view, filters, target } = route;
   const { page, loading, error } = useBoard(data, filters, cursors.at(-1));
   const task = useTask(data, target);
   const groups = visibleGroups(page, view);
   const cards = page?.groups.flatMap(({ cards }) => cards) ?? [];
   const match = (key: Target) => cards.find((card) => sameTask(key, card));
   const peek = selection && match(selection);
   const card = target && match(target);
   const heading = target ? '任务详情' : titles[view];

   useEffect(() => {
      document.documentElement.classList.toggle('dark', dark);
   }, [dark]);

   useEffect(() => {
      const readLocation = () => {
         setRoute(readRoute(new URL(location.href), base));
         setCursors([]);
         setSelection(undefined);
      };
      window.addEventListener('popstate', readLocation);
      return () => window.removeEventListener('popstate', readLocation);
   }, [base]);

   // Keep the same button and scroll container mounted during Peek and refreshes.
   function restoreFocus(event: Event) {
      event.preventDefault();
      if (peekTrigger.current?.isConnected) peekTrigger.current.focus({ preventScroll: true });
      else document.querySelector<HTMLButtonElement>('[data-sidebar="trigger"]')?.focus({ preventScroll: true });
   }

   function openPeek(card: Card, trigger: HTMLButtonElement) {
      peekTrigger.current = trigger;
      setSelection(card);
   }

   function navigate(next: Route, resetPage = true) {
      const href = routeHref(base, next);
      if (href !== location.pathname + location.search) history.pushState(null, '', href);
      setRoute(next);
      if (resetPage) setCursors([]);
      setSelection(undefined);
   }

   function clickLink(event: MouseEvent) {
      if (event.defaultPrevented || event.button !== 0 || event.metaKey || event.ctrlKey || event.altKey || event.shiftKey) return;
      const anchor = (event.target as Element).closest('a[href]');
      if (!(anchor instanceof HTMLAnchorElement) || anchor.target || anchor.origin !== location.origin || !anchor.pathname.startsWith(base)) return;
      event.preventDefault();
      navigate(readRoute(new URL(anchor.href), base), false);
   }

   function linkFor(task: Target) {
      return routeHref(base, { view, filters, target: task });
   }

   function onView(next: View) {
      navigate({ view: next, filters: next === 'inbox' ? { assigned_to_me: true } : {} });
   }

   function onFilter(next: Filters) {
      navigate({ view, filters: next });
   }

   const detail = task.detail ?? (card && { card });
   const projects = page?.filters?.projects ?? [];

   return (
      <div className="contents" onClick={clickLink}>
         <MainLayout sidebar={<AppSidebar view={view} onView={onView} dark={dark} toggleTheme={() => setDark(!dark)} inboxCount={page?.inbox_count} />}
            header={<Header title={heading} filters={filters} options={page?.filters} onFilter={onFilter} showLayout={view !== 'projects' && view !== 'inbox'}>
               {target && <div className="w-full border-b px-3 py-2 sm:px-6">
                  <Button size="xs" variant="ghost" asChild>
                     <a href={routeHref(base, { view, filters })}><ArrowLeft className="size-3.5" />返回{titles[view]}</a>
                  </Button>
               </div>}
            </Header>}>
            {!data && <Status>当前页面未配置执行看板接口。</Status>}
            {error && <Status>{error}{page && ' 正在显示上次成功读取的看板。'}</Status>}
            {!!page?.missing_sources?.length && (
               <p role="status" className="border-b px-4 py-2 text-xs text-amber-700 dark:text-amber-300">观测缺口 {page.missing_sources.join('、')}</p>
            )}
            {target ? (
               <>
                  {task.error && <Status>{task.error}</Status>}
                  {detail ? <IssueDetails detail={detail} target={target} linkFor={linkFor} />
                     : (task.loading || loading) ? <Status>正在读取任务详情…</Status>
                     : data && !task.error && !error && <Status>当前可见数据中没有该任务。</Status>}
               </>
            ) : (
               <>
                  {loading && <Status>正在读取执行看板…</Status>}
                  {page && view === 'projects' && (
                     projects.length ? <ul className="divide-y divide-border">
                        {projects.map((project) => (
                           <li key={project.id}>
                              <Button variant="ghost" className="w-full justify-start rounded-none px-4" asChild>
                                 <a href={routeHref(base, { view: 'board', filters: { project_id: project.id } })}>
                                    <FolderKanban className="size-4 text-muted-foreground" />{project.label}
                                 </a>
                              </Button>
                           </li>
                        ))}
                     </ul> : <Status>暂无授权可见的项目。</Status>
                  )}
                  {page && view !== 'projects' && (
                     groups.length ? <Board groups={groups} selectedPhase={filters.display_phase} inbox={view === 'inbox'} onPeek={openPeek} />
                        : <Status>{view === 'inbox' ? '暂无当前可答复的问题。' : '暂无符合条件的任务。'}</Status>
                  )}
                  {view !== 'projects' && (cursors.length > 0 || page?.next_cursor) && (
                     <nav aria-label="任务分页" className="px-4 py-3 flex gap-2">
                        <Button size="xs" variant="outline" disabled={loading || !cursors.length}
                           onClick={() => setCursors(cursors.slice(0, -1))}>上一页</Button>
                        <Button size="xs" variant="outline" disabled={loading || !page?.next_cursor}
                           onClick={() => { if (page?.next_cursor) setCursors([...cursors, page.next_cursor]); }}>下一页</Button>
                     </nav>
                  )}
               </>
            )}
            {peek && <Peek card={peek} href={linkFor(peek)} close={() => setSelection(undefined)} restoreFocus={restoreFocus} />}
         </MainLayout>
      </div>
   );
}
