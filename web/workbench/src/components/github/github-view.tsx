import { useCallback, useEffect, useMemo, useState } from 'react';
import { RefreshCw } from 'lucide-react';
import { useLocale } from '@/locale-provider';
import { errorNotice, type Notice } from '@/locale';
import type { GitHubBoard, GitHubRepo, WorkbenchData } from '@/board-data';
import { Button } from '@/components/ui/button';

type Tab = 'overview' | 'items' | 'repositories';

const TABS: readonly (readonly [Tab, 'githubOverview' | 'githubItems' | 'githubRepositories'])[] = [
   ['overview', 'githubOverview'],
   ['items', 'githubItems'],
   ['repositories', 'githubRepositories'],
];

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

function heatClass(count: number) {
   if (count <= 0) return 'bg-muted';
   if (count === 1) return 'bg-primary/20';
   if (count <= 3) return 'bg-primary/40';
   if (count <= 6) return 'bg-primary/60';
   return 'bg-primary/85';
}

function GitHubLink({ url }: { url: string }) {
   const href = safeUrl(url);
   if (!href) return null;
   return <a className="text-xs underline" href={href} target="_blank" rel="noreferrer noopener">GitHub</a>;
}

export function GitHubView({ data, refreshVersion, actions }: { data?: WorkbenchData; refreshVersion: number; actions: boolean }) {
   const { t, formatNotice, formatTime, formatNumber } = useLocale();
   const canWrite = actions;
   const today = useMemo(() => new Date(), []);
   const [year, setYear] = useState(today.getFullYear());
   const [date, setDate] = useState(() => isoDate(today));
   const [repo, setRepo] = useState('');
   const [tab, setTab] = useState<Tab>('overview');
   const [board, setBoard] = useState<GitHubBoard>();
   const [colorDrafts, setColorDrafts] = useState<Record<string, string>>({});
   const [loading, setLoading] = useState(false);
   const [error, setError] = useState<Notice>();
   const [notice, setNotice] = useState<string>();
   const [busy, setBusy] = useState('');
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

   const reload = useCallback(() => setVersion((value) => value + 1), []);

   const run = useCallback(async (key: string, action: () => Promise<void>) => {
      if (busy) return;
      setBusy(key);
      setNotice(undefined);
      try {
         await action();
         reload();
      } catch (caught) {
         setError(errorNotice(caught, 'githubActionFailed'));
      } finally {
         setBusy('');
      }
   }, [busy, reload]);

   const sync = useCallback((target: string) => {
      if (!data) return;
      void run(`sync:${target}`, async () => {
         const result = await data.githubSync(target, newKey(), new AbortController().signal);
         const failed = result.repos.find((entry) => entry.status !== 'success');
         if (failed) {
            setNotice(t('githubSyncFailed', { message: failed.error_message || failed.full_name }));
            return;
         }
         const total = result.repos.reduce((sum, entry) => sum + entry.items, 0);
         setNotice(t('githubSynced', { repos: formatNumber(result.repos.length), items: formatNumber(total) }));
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

   const heat = useMemo(() => {
      if (!Number.isFinite(year) || year < 2008 || year > 2100) return [];
      const counts = new Map((board?.heatmap ?? []).map((day) => [day.date, day]));
      const days: { date: string; count: number }[] = [];
      const cursor = new Date(Date.UTC(year, 0, 1));
      while (cursor.getUTCFullYear() === year) {
         const iso = cursor.toISOString().slice(0, 10);
         days.push({ date: iso, count: counts.get(iso)?.count ?? 0 });
         cursor.setUTCDate(cursor.getUTCDate() + 1);
      }
      return days;
   }, [board, year]);

   const selected = board?.repos.find((entry) => entry.repo === repo);
   const items = (board?.items ?? []).filter((item) => !selected || item.repo_full_name === selected.full_name);
   const projects = (board?.projects ?? []).filter((item) => !selected || item.repo_full_name === selected.full_name);
   const daily = board?.daily.activities ?? [];

   return (
      <div className="flex h-full min-h-0 flex-col">
         <div className="flex flex-wrap items-center gap-2 border-b px-3 py-2 sm:px-6">
            {TABS.map(([id, key]) => (
               <Button key={id} size="xs" variant={tab === id ? 'secondary' : 'ghost'} onClick={() => setTab(id)}>
                  {t(key)}
               </Button>
            ))}
            <span className="flex-1" />
            <select value={repo} onChange={(event) => setRepo(event.target.value)} aria-label={t('githubRepositories')}
               className="h-7 rounded border border-input bg-transparent px-2 text-xs">
               <option value="">{t('githubAllRepos')}</option>
               {(board?.repos ?? []).map((entry) => (
                  <option key={entry.repo} value={entry.repo}>{entry.full_name}</option>
               ))}
            </select>
            <input type="number" min={2008} max={2100} value={year} aria-label={t('githubYear')}
               onChange={(event) => {
                  const next = Number(event.target.value);
                  if (Number.isFinite(next)) setYear(Math.min(2100, Math.max(2008, Math.trunc(next))));
               }} className="h-7 w-20 rounded border border-input bg-transparent px-2 text-xs" />
            <input type="date" value={date} aria-label={t('githubDate')}
               onChange={(event) => { if (event.target.value) setDate(event.target.value); }}
               className="h-7 rounded border border-input bg-transparent px-2 text-xs" />
         </div>
         <div className="min-h-0 flex-1 overflow-y-auto p-3 sm:p-6">
            {!data && <p role="status" className="text-sm text-muted-foreground">{t('boardNotConfigured')}</p>}
            {error && <p role="alert" className="mb-3 text-sm text-destructive">{formatNotice(error)}</p>}
            {notice && <p role="status" className="mb-3 text-sm text-muted-foreground">{notice}</p>}
            {loading && !board && <p role="status" className="text-sm text-muted-foreground">{t('projectionLoading')}</p>}
            {board && tab === 'overview' && (
               <div className="space-y-6">
                  <section>
                     <h2 className="mb-2 text-sm font-medium">{t('githubActivity', { year: formatNumber(year) })}</h2>
                     <div className="overflow-x-auto pb-2">
                        <div className="grid grid-flow-col grid-rows-7 gap-1"
                           role="img" aria-label={t('githubActivity', { year: formatNumber(year) })}>
                           {heat.map((day) => (
                              <span key={day.date} title={`${day.date}: ${day.count}`}
                                 className={`size-3 rounded-sm ${heatClass(day.count)}`} />
                           ))}
                        </div>
                     </div>
                  </section>
                  <section>
                     <h2 className="mb-2 text-sm font-medium">{t('githubDaily')} · {date}</h2>
                     {daily.length === 0
                        ? <p className="text-sm text-muted-foreground">{t('githubNoActivity')}</p>
                        : <ul className="divide-y divide-border rounded-md border border-border">
                           {daily.map((activity) => (
                              <li key={activity.id} className="flex items-start gap-2 px-3 py-2 text-sm">
                                 <span className="rounded bg-secondary px-1.5 py-0.5 text-xs text-secondary-foreground">{activity.activity_type}</span>
                                 <div className="min-w-0 flex-1">
                                    <p className="truncate font-medium">{activity.title}</p>
                                    <p className="truncate text-xs text-muted-foreground">
                                       {activity.repo_full_name}{activity.summary ? ` · ${activity.summary}` : ''}
                                    </p>
                                 </div>
                                 <GitHubLink url={activity.url} />
                              </li>
                           ))}
                        </ul>}
                  </section>
               </div>
            )}
            {board && tab === 'items' && (
               <div className="space-y-6">
                  <section>
                     <h2 className="mb-2 text-sm font-medium">{t('githubPullRequests')} · {t('githubIssues')}</h2>
                     {items.length === 0
                        ? <p className="text-sm text-muted-foreground">{t('githubNoItems')}</p>
                        : <ul className="divide-y divide-border rounded-md border border-border">
                           {items.map((item) => (
                              <li key={`${item.repo_full_name}:${item.id}`} className="flex items-start gap-2 px-3 py-2 text-sm">
                                 <span className="rounded bg-secondary px-1.5 py-0.5 text-xs text-secondary-foreground">
                                    {item.item_type} · {item.state}{item.is_draft ? ' · draft' : ''}
                                 </span>
                                 <div className="min-w-0 flex-1">
                                    <p className="truncate font-medium">#{item.number} {item.title}</p>
                                    <p className="truncate text-xs text-muted-foreground">
                                       {item.repo_full_name} · {item.author || '—'}{item.labels.length ? ` · ${item.labels.join(', ')}` : ''}{item.updated_at ? ` · ${formatTime(item.updated_at)}` : ''}
                                    </p>
                                 </div>
                                 <GitHubLink url={item.url} />
                              </li>
                           ))}
                        </ul>}
                  </section>
                  <section>
                     <h2 className="mb-2 text-sm font-medium">{t('githubProjects')}</h2>
                     {projects.length === 0
                        ? <p className="text-sm text-muted-foreground">{t('githubNoProjectItems')}</p>
                        : <ul className="divide-y divide-border rounded-md border border-border">
                           {projects.map((project) => (
                              <li key={project.id} className="flex items-start gap-2 px-3 py-2 text-sm">
                                 <span className="rounded bg-secondary px-1.5 py-0.5 text-xs text-secondary-foreground">{project.status_name || project.content_type}</span>
                                 <div className="min-w-0 flex-1">
                                    <p className="truncate font-medium">{project.title || project.id}</p>
                                    <p className="truncate text-xs text-muted-foreground">
                                       {project.project_title}{project.repo_full_name ? ` · ${project.repo_full_name}` : ''}{project.priority ? ` · ${project.priority}` : ''}{project.iteration ? ` · ${project.iteration}` : ''}
                                    </p>
                                 </div>
                                 <GitHubLink url={project.url} />
                              </li>
                           ))}
                        </ul>}
                  </section>
               </div>
            )}
            {board && tab === 'repositories' && (
               <div className="space-y-6">
                  <div className="flex items-center gap-2">
                     <Button size="xs" variant="outline" disabled={!canWrite || Boolean(busy)} onClick={() => sync(repo)}>
                        <RefreshCw aria-hidden="true" className="size-3.5" />
                        {t(busy === `sync:${repo}` ? 'githubSyncing' : 'githubSyncNow')}
                     </Button>
                  </div>
                  {board.sync_state.some((entry) => entry.status === 'error') && (
                     <ul className="text-xs text-destructive">
                        {board.sync_state.filter((entry) => entry.status === 'error').map((entry) => (
                           <li key={entry.scope}>{entry.scope}: {entry.error_message}</li>
                        ))}
                     </ul>
                  )}
                  {board.repos.length === 0
                     ? <p className="text-sm text-muted-foreground">{t('githubNoRepos')}</p>
                     : <ul className="divide-y divide-border rounded-md border border-border">
                        {board.repos.map((entry) => (
                           <li key={entry.repo} className="flex flex-wrap items-center gap-2 px-3 py-2 text-sm">
                              <div className="min-w-0 flex-1">
                                 <p className="truncate font-medium">{entry.full_name}
                                    <span className="text-xs text-muted-foreground"> ({entry.repo})</span></p>
                                 <p className="text-xs text-muted-foreground">
                                    {t('githubOpenCounts', { prs: formatNumber(entry.open_prs), issues: formatNumber(entry.open_issues) })}
                                    {' · '}{entry.last_synced_at ? t('githubLastSynced', { time: formatTime(entry.last_synced_at) }) : t('githubNeverSynced')}
                                    {' · '}{t(entry.enabled ? 'githubEnabled' : 'githubDisabled')}
                                    {entry.color_tag ? ` · ${entry.color_tag}` : ''}
                                 </p>
                              </div>
                              <input value={colorDrafts[entry.repo] ?? entry.color_tag} maxLength={32} disabled={!canWrite}
                                 placeholder={t('githubColorTag')} aria-label={t('githubColorTag')}
                                 onChange={(event) => setColorDrafts({ ...colorDrafts, [entry.repo]: event.target.value })}
                                 className="h-7 w-24 rounded border border-input bg-transparent px-2 text-xs" />
                              <Button size="xs" variant="outline"
                                 disabled={!canWrite || Boolean(busy) || (colorDrafts[entry.repo] ?? entry.color_tag) === entry.color_tag}
                                 onClick={() => saveColor(entry, (colorDrafts[entry.repo] ?? entry.color_tag).trim())}>
                                 {t('githubSave')}
                              </Button>
                              <Button size="xs" variant="outline" disabled={!canWrite || Boolean(busy)} onClick={() => sync(entry.repo)}>
                                 {t('githubSync')}
                              </Button>
                              <Button size="xs" variant="ghost" disabled={!canWrite || Boolean(busy)} onClick={() => toggle(entry)}>
                                 {t(entry.enabled ? 'githubDisable' : 'githubEnable')}
                              </Button>
                              <Button size="xs" variant="ghost" disabled={!canWrite || Boolean(busy)} onClick={() => remove(entry)}>
                                 {t('githubRemove')}
                              </Button>
                           </li>
                        ))}
                     </ul>}
                  {(board.available_repos ?? []).length > 0 && (
                     <section>
                        <h2 className="mb-2 text-sm font-medium">{t('githubAvailableRepos')}</h2>
                        <ul className="divide-y divide-border rounded-md border border-border">
                           {board.available_repos.map((binding) => (
                              <li key={binding.repo} className="flex items-center gap-2 px-3 py-2 text-sm">
                                 <div className="min-w-0 flex-1">
                                    <p className="truncate font-medium">{binding.full_name}</p>
                                    <p className="text-xs text-muted-foreground">{binding.repo}</p>
                                 </div>
                                 <input value={colorDrafts[binding.repo] ?? ''} maxLength={32} disabled={!canWrite}
                                    placeholder={t('githubColorTag')} aria-label={t('githubColorTag')}
                                    onChange={(event) => setColorDrafts({ ...colorDrafts, [binding.repo]: event.target.value })}
                                    className="h-7 w-24 rounded border border-input bg-transparent px-2 text-xs" />
                                 <Button size="xs" variant="outline" disabled={!canWrite || Boolean(busy)}
                                    onClick={() => track(binding.repo, (colorDrafts[binding.repo] ?? '').trim())}>
                                    {t('githubTrack')}
                                 </Button>
                              </li>
                           ))}
                        </ul>
                     </section>
                  )}
               </div>
            )}
         </div>
      </div>
   );
}
