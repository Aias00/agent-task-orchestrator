import { useMemo, useState } from 'react';
import {
   AlertCircle,
   CheckCircle2,
   CircleDot,
   ExternalLink,
   GitMerge,
   GitPullRequest,
   GitPullRequestClosed,
   GitPullRequestDraft,
   Layers,
   LayoutGrid,
   List,
   Search,
   X,
} from 'lucide-react';
import { EvidencePanel, type EvidenceAccess } from './github-evidence';
import type { GitHubRepo, WorkbenchData, GitHubItem, GitHubProjectItem } from '@/data/board-data';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { useLocale } from '@/i18n/locale-provider';
import {
   DEFAULT_REPO_COLOR,
   filterTrackedItems,
   groupProjectItems,
   relativeTime,
   safeExternalUrl,
   type ItemStateFilter,
   type ItemTypeFilter,
} from './github-helpers';

const TYPE_OPTIONS: readonly { key: ItemTypeFilter; label: 'githubFilterAll' | 'githubPullRequests' | 'githubIssues' }[] = [
   { key: 'all', label: 'githubFilterAll' },
   { key: 'pr', label: 'githubPullRequests' },
   { key: 'issue', label: 'githubIssues' },
];

const STATE_OPTIONS: readonly { key: ItemStateFilter; label: 'githubFilterAll' | 'ghStateOpen' | 'ghStateMerged' | 'ghStateClosed' }[] = [
   { key: 'all', label: 'githubFilterAll' },
   { key: 'OPEN', label: 'ghStateOpen' },
   { key: 'MERGED', label: 'ghStateMerged' },
   { key: 'CLOSED', label: 'ghStateClosed' },
];

function ItemStateIcon({ item }: { item: GitHubItem }) {
   if (item.item_type === 'issue') {
      return item.state === 'CLOSED'
         ? <CheckCircle2 aria-hidden="true" className="size-4 shrink-0 text-purple-600 dark:text-purple-400" />
         : <CircleDot aria-hidden="true" className="size-4 shrink-0 text-emerald-600 dark:text-emerald-400" />;
   }
   if (item.is_draft) return <GitPullRequestDraft aria-hidden="true" className="size-4 shrink-0 text-muted-foreground" />;
   if (item.state === 'MERGED') return <GitMerge aria-hidden="true" className="size-4 shrink-0 text-purple-600 dark:text-purple-400" />;
   if (item.state === 'CLOSED') return <GitPullRequestClosed aria-hidden="true" className="size-4 shrink-0 text-rose-600 dark:text-rose-400" />;
   return <GitPullRequest aria-hidden="true" className="size-4 shrink-0 text-emerald-600 dark:text-emerald-400" />;
}

function stateBadgeClass(item: GitHubItem): string {
   if (item.item_type === 'pr' && item.is_draft) return 'bg-muted text-muted-foreground';
   switch (item.state) {
      case 'OPEN':
         return 'bg-emerald-500/12 text-emerald-700 dark:text-emerald-300';
      case 'MERGED':
         return 'bg-purple-500/12 text-purple-700 dark:text-purple-300';
      case 'CLOSED':
         return 'bg-rose-500/12 text-rose-700 dark:text-rose-300';
      default:
         return 'bg-secondary text-secondary-foreground';
   }
}

export function GitHubItemsPanel({
   repos, data, canWrite, onRefresh, access, onDenied, samples,
   items,
   projects,
   repoColorMap,
   loading,
}: {
   repos: readonly GitHubRepo[];
   data?: WorkbenchData;
   canWrite: boolean;

   items: readonly GitHubItem[];
   projects: readonly GitHubProjectItem[];
   repoColorMap: Record<string, string>;
   loading: boolean;
} & EvidenceAccess) {
   const { t, formatNumber } = useLocale();
   const [query, setQuery] = useState('');
   const [typeFilter, setTypeFilter] = useState<ItemTypeFilter>('all');
   const [stateFilter, setStateFilter] = useState<ItemStateFilter>('all');
   const [projectLayout, setProjectLayout] = useState<'board' | 'list'>('board');

   const sortedItems = useMemo(
      () => [...items].sort((left, right) => (right.updated_at ?? '').localeCompare(left.updated_at ?? '')),
      [items],
   );

   const filteredItems = useMemo(
      () => filterTrackedItems(sortedItems, query, typeFilter, stateFilter),
      [sortedItems, query, typeFilter, stateFilter],
   );

   const groupedProjects = useMemo(
      () => groupProjectItems(projects, t('ghUnnamedProject'), t('ghUngrouped')),
      [projects, t],
   );

   const hasFilters = Boolean(query.trim()) || typeFilter !== 'all' || stateFilter !== 'all';

   function stateText(item: GitHubItem) {
      if (item.item_type === 'pr' && item.is_draft) return t('ghStateDraft');
      switch (item.state) {
         case 'OPEN': return t('ghStateOpen');
         case 'MERGED': return t('ghStateMerged');
         case 'CLOSED': return t('ghStateClosed');
         default: return item.state || t('ghStateOpen');
      }
   }

   return (
      <div className="space-y-5">
         {/* Tracked PR & Issue panel */}
         <section className="gh-glass-panel rounded-2xl p-4 sm:p-5">
            <div className="mb-4 flex flex-wrap items-center justify-between gap-3">
               <div className="flex items-center gap-2">
                  <span className="inline-flex size-7 items-center justify-center rounded-lg bg-primary/8 text-primary">
                     <GitPullRequest aria-hidden="true" className="size-4" />
                  </span>
                  <h2 className="text-sm font-semibold tracking-tight text-foreground">
                     {t('githubPullRequests')} · {t('githubIssues')}
                  </h2>
                  <span className="rounded-full bg-secondary px-2 py-0.5 text-[11px] font-medium text-secondary-foreground tabular-nums">
                     {t('githubMatchCount', { matched: formatNumber(filteredItems.length), total: formatNumber(sortedItems.length) })}
                  </span>
               </div>

               {hasFilters && (
                  <Button type="button" size="xs" variant="ghost"
                     onClick={() => { setQuery(''); setTypeFilter('all'); setStateFilter('all'); }}>
                     <X aria-hidden="true" className="size-3.5" />
                     {t('githubClearFilters')}
                  </Button>
               )}
            </div>

            {/* Filter toolbar */}
            <div className="mb-4 flex flex-wrap items-center gap-2">
               <div className="relative min-w-[200px] flex-1">
                  <Search aria-hidden="true" className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground" />
                  <Input value={query} onChange={(event) => setQuery(event.target.value)}
                     placeholder={t('githubSearchPlaceholder')} aria-label={t('githubSearchPlaceholder')}
                     className="h-8 bg-background/70 pl-8 text-base md:text-xs" />
               </div>

               <div role="group" aria-label={t('githubFilterType')}
                  className="inline-flex items-center gap-0.5 rounded-lg border border-border/80 bg-muted/60 p-0.5">
                  {TYPE_OPTIONS.map((opt) => (
                     <button key={opt.key} type="button" aria-pressed={typeFilter === opt.key}
                        onClick={() => setTypeFilter(opt.key)}
                        className={`rounded-md px-2.5 py-1 text-xs font-medium transition-[background-color,color] duration-150 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring ${
                           typeFilter === opt.key ? 'bg-background text-foreground shadow-xs' : 'text-muted-foreground hover:text-foreground'
                        }`}>
                        {t(opt.label)}
                     </button>
                  ))}
               </div>

               <div role="group" aria-label={t('githubFilterState')}
                  className="inline-flex items-center gap-0.5 rounded-lg border border-border/80 bg-muted/60 p-0.5">
                  {STATE_OPTIONS.map((opt) => (
                     <button key={opt.key} type="button" aria-pressed={stateFilter === opt.key}
                        onClick={() => setStateFilter(opt.key)}
                        className={`rounded-md px-2.5 py-1 text-xs font-medium transition-[background-color,color] duration-150 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring ${
                           stateFilter === opt.key ? 'bg-background text-foreground shadow-xs' : 'text-muted-foreground hover:text-foreground'
                        }`}>
                        {t(opt.label)}
                     </button>
                  ))}
               </div>
            </div>

            {loading && sortedItems.length === 0 ? (
               <div className="space-y-2" aria-busy="true">
                  {[0, 1, 2].map((i) => <div key={i} className="h-12 animate-pulse rounded-xl bg-muted/70" />)}
               </div>
            ) : filteredItems.length === 0 ? (
               <div className="rounded-xl border border-dashed border-border/80 bg-background/50 px-4 py-8 text-center">
                  <p className="text-sm font-medium text-foreground">
                     {hasFilters ? t('githubNoFilteredItems') : t('githubNoItems')}
                  </p>
                  {hasFilters && (
                     <Button type="button" size="xs" variant="outline" className="mt-3"
                        onClick={() => { setQuery(''); setTypeFilter('all'); setStateFilter('all'); }}>
                        {t('githubClearFilters')}
                     </Button>
                  )}
               </div>
            ) : (
               <ul className="divide-y divide-border/50 overflow-hidden rounded-xl border border-border/70 bg-background/70">
                  {filteredItems.map((item) => {
                     const href = safeExternalUrl(item.url);
                     const repoDot = repoColorMap[item.repo_full_name.toLowerCase()] ?? DEFAULT_REPO_COLOR;
                     const bindings = repos.filter((r) => r.full_name === item.repo_full_name);
                     const repo = bindings.length === 1 ? bindings[0].repo : undefined;
                     const fullLabel = `#${item.number} ${item.title}`;
                     return (
                        <li key={`${item.repo_full_name}:${item.id}`}
                           className="group flex min-h-11 items-center gap-2.5 px-3.5 py-2 transition-colors hover:bg-accent/45">
                           <ItemStateIcon item={item} />
                           <span className="w-12 shrink-0 font-mono text-xs text-muted-foreground tabular-nums">#{item.number}</span>

                           <div className="min-w-0 flex-1">
                              <div className="flex items-center gap-2">
                                 <span title={fullLabel} className="truncate text-sm font-medium text-foreground">{item.title}</span>
                                 <span className={`hidden shrink-0 rounded-md px-1.5 py-0.5 text-[11px] font-medium leading-none sm:inline-block ${stateBadgeClass(item)}`}>
                                    {stateText(item)}
                                 </span>
                              </div>
                              <div className="mt-0.5 flex flex-wrap items-center gap-x-2 gap-y-1 text-[11px] text-muted-foreground">
                                 <span className="inline-flex min-w-0 items-center gap-1.5">
                                    <span aria-hidden="true" className="size-2 shrink-0 rounded-full" style={{ backgroundColor: repoDot }} />
                                    <span className="truncate">{item.repo_full_name}</span>
                                 </span>
                                 {item.author && <span className="truncate">· {item.author}</span>}
                                 {(item.labels ?? []).slice(0, 3).map((label) => (
                                    <span key={label}
                                       className="rounded-full border border-border/70 bg-secondary/70 px-1.5 py-0.5 text-[10px] font-medium leading-none text-secondary-foreground">
                                       {label}
                                    </span>
                                 ))}
                              </div>
                              {item.item_type === 'pr' && (
                                 <EvidencePanel key={JSON.stringify([repo, item.repo_full_name, item.number])}
                                    item={item} data={data} canWrite={canWrite} onRefresh={onRefresh}
                                    access={access} onDenied={onDenied} samples={samples} repo={repo} />
                              )}
                           </div>

                           <div className="flex shrink-0 items-center gap-1.5 text-[11px] text-muted-foreground">
                              <span className="hidden tabular-nums sm:inline">{relativeTime(item.updated_at, t)}</span>
                              {href && (
                                 <a href={href} target="_blank" rel="noreferrer noopener"
                                    aria-label={t('githubOpenExternal', { label: fullLabel })}
                                    title={t('githubOpenExternal', { label: fullLabel })}
                                    className="inline-flex size-7 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-accent hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring">
                                    <ExternalLink aria-hidden="true" className="size-3.5" />
                                 </a>
                              )}
                           </div>
                        </li>
                     );
                  })}
               </ul>
            )}
         </section>

         {/* Projects v2 grouped section */}
         <section className="gh-glass-panel rounded-2xl p-4 sm:p-5">
            <div className="mb-4 flex flex-wrap items-center justify-between gap-2">
               <div className="flex items-center gap-2">
                  <span className="inline-flex size-7 items-center justify-center rounded-lg bg-primary/8 text-primary">
                     <Layers aria-hidden="true" className="size-4" />
                  </span>
                  <h2 className="text-sm font-semibold tracking-tight text-foreground">{t('githubProjects')}</h2>
                  <span className="rounded-full bg-secondary px-2 py-0.5 text-[11px] font-medium text-secondary-foreground tabular-nums">
                     {formatNumber(projects.length)}
                  </span>
               </div>

               {groupedProjects.length > 0 && (
                  <div role="group" aria-label={t('githubProjectLayout')}
                     className="inline-flex items-center gap-0.5 rounded-lg border border-border/80 bg-muted/60 p-0.5">
                     <button type="button" aria-pressed={projectLayout === 'board'} onClick={() => setProjectLayout('board')}
                        aria-label={t('githubLayoutBoard')} title={t('githubLayoutBoard')}
                        className={`inline-flex items-center gap-1 rounded-md px-2 py-1 text-xs transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring ${
                           projectLayout === 'board' ? 'bg-background text-foreground shadow-xs' : 'text-muted-foreground hover:text-foreground'
                        }`}>
                        <LayoutGrid aria-hidden="true" className="size-3.5" />
                     </button>
                     <button type="button" aria-pressed={projectLayout === 'list'} onClick={() => setProjectLayout('list')}
                        aria-label={t('githubLayoutList')} title={t('githubLayoutList')}
                        className={`inline-flex items-center gap-1 rounded-md px-2 py-1 text-xs transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring ${
                           projectLayout === 'list' ? 'bg-background text-foreground shadow-xs' : 'text-muted-foreground hover:text-foreground'
                        }`}>
                        <List aria-hidden="true" className="size-3.5" />
                     </button>
                  </div>
               )}
            </div>

            {groupedProjects.length === 0 ? (
               <div className="flex items-center gap-2 rounded-xl border border-dashed border-border/80 bg-background/50 px-4 py-5 text-xs text-muted-foreground">
                  <AlertCircle aria-hidden="true" className="size-4 shrink-0 text-amber-600 dark:text-amber-400" />
                  <span>{t('githubNoProjectItems')}</span>
               </div>
            ) : (
               <div className="space-y-5">
                  {groupedProjects.map((project) => (
                     <div key={project.id} className="space-y-2.5">
                        <h3 className="text-xs font-semibold uppercase tracking-wider text-muted-foreground">{project.title}</h3>
                        {projectLayout === 'board' ? (
                           <div role="region" tabIndex={0} aria-label={project.title}
                              className="flex gap-3 overflow-x-auto pb-1.5 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring rounded-xl">
                              {project.groups.map((group) => (
                                 <div key={group.status}
                                    className="flex w-[264px] shrink-0 flex-col rounded-xl border border-border/70 bg-muted/40 p-2.5">
                                    <div className="mb-2 flex items-center justify-between gap-2 px-1">
                                       <span className="truncate text-xs font-semibold text-foreground">{group.status}</span>
                                       <span className="rounded-full border border-border/70 bg-background px-2 py-0.5 text-[11px] font-medium text-muted-foreground tabular-nums">
                                          {formatNumber(group.cards.length)}
                                       </span>
                                    </div>
                                    <div className="space-y-2">
                                       {group.cards.map((card) => {
                                          const href = safeExternalUrl(card.url);
                                          const isPr = card.content_type === 'PullRequest' || card.content_type === 'PULL_REQUEST';
                                          const cardLabel = card.title || card.id;
                                          return (
                                             <div key={card.id}
                                                className="gh-spotlight-card rounded-lg p-2.5">
                                                <div className="relative z-10 flex items-center justify-between gap-1.5 text-[11px] text-muted-foreground">
                                                   <span className="flex min-w-0 items-center gap-1">
                                                      {isPr ? <GitPullRequest aria-hidden="true" className="size-3 shrink-0" /> : <CircleDot aria-hidden="true" className="size-3 shrink-0" />}
                                                      <span className="truncate">{card.repo_full_name || t('ghUnassignedRepo')}</span>
                                                      {card.content_number > 0 && <span className="font-mono tabular-nums">#{card.content_number}</span>}
                                                   </span>
                                                   {href && (
                                                      <a href={href} target="_blank" rel="noreferrer noopener"
                                                         aria-label={t('githubOpenExternal', { label: cardLabel })}
                                                         className="inline-flex size-6 shrink-0 items-center justify-center rounded hover:bg-accent hover:text-foreground">
                                                         <ExternalLink aria-hidden="true" className="size-3" />
                                                      </a>
                                                   )}
                                                </div>
                                                <p title={cardLabel} className="relative z-10 mt-1 line-clamp-2 text-xs font-medium leading-snug text-foreground">
                                                   {cardLabel}
                                                </p>
                                                <div className="relative z-10 mt-2 flex flex-wrap items-center gap-1.5 text-[10px]">
                                                   {card.priority && (
                                                      <span className="rounded bg-amber-500/15 px-1.5 py-0.5 font-medium text-amber-700 dark:text-amber-300">
                                                         {card.priority}
                                                      </span>
                                                   )}
                                                   {card.iteration && (
                                                      <span className="rounded bg-indigo-500/15 px-1.5 py-0.5 font-medium text-indigo-700 dark:text-indigo-300">
                                                         {card.iteration}
                                                      </span>
                                                   )}
                                                   <span className="ml-auto text-muted-foreground tabular-nums">{relativeTime(card.updated_at, t)}</span>
                                                </div>
                                             </div>
                                          );
                                       })}
                                    </div>
                                 </div>
                              ))}
                           </div>
                        ) : (
                           <div className="space-y-2.5">
                              {project.groups.map((group) => (
                                 <div key={group.status} className="overflow-hidden rounded-xl border border-border/70 bg-background/70">
                                    <div className="flex items-center justify-between border-b border-border/60 bg-muted/40 px-3.5 py-1.5 text-xs font-semibold">
                                       <span>{group.status}</span>
                                       <span className="text-muted-foreground tabular-nums">{formatNumber(group.cards.length)}</span>
                                    </div>
                                    <ul className="divide-y divide-border/50">
                                       {group.cards.map((card) => {
                                          const href = safeExternalUrl(card.url);
                                          const cardLabel = card.title || card.id;
                                          return (
                                             <li key={card.id} className="flex items-center gap-2.5 px-3.5 py-2 text-xs hover:bg-accent/40">
                                                <span title={cardLabel} className="min-w-0 flex-1 truncate font-medium text-foreground">{cardLabel}</span>
                                                {card.repo_full_name && <span className="hidden truncate text-muted-foreground sm:inline">{card.repo_full_name}</span>}
                                                {card.priority && <span className="rounded bg-amber-500/15 px-1.5 py-0.5 text-[10px] font-medium text-amber-700 dark:text-amber-300">{card.priority}</span>}
                                                {card.iteration && <span className="rounded bg-indigo-500/15 px-1.5 py-0.5 text-[10px] font-medium text-indigo-700 dark:text-indigo-300">{card.iteration}</span>}
                                                {href && (
                                                   <a href={href} target="_blank" rel="noreferrer noopener"
                                                      aria-label={t('githubOpenExternal', { label: cardLabel })}
                                                      className="inline-flex size-6 items-center justify-center rounded text-muted-foreground hover:bg-accent hover:text-foreground">
                                                      <ExternalLink aria-hidden="true" className="size-3.5" />
                                                   </a>
                                                )}
                                             </li>
                                          );
                                       })}
                                    </ul>
                                 </div>
                              ))}
                           </div>
                        )}
                     </div>
                  ))}
               </div>
            )}
         </section>
      </div>
   );
}
