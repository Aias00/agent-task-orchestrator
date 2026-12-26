import { useState } from 'react';
import {
   AlertCircle,
   Check,
   FolderGit2,
   Plus,
   RefreshCw,
   Trash2,
} from 'lucide-react';
import type { GitHubBinding, GitHubRepo, GitHubSyncState } from '@/board-data';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { useLocale } from '@/locale-provider';
import {
   COLOR_PRESETS,
   formatShortDateTime,
   resolveRepoColor,
   trackCardSpotlight,
} from './github-helpers';

function ColorPickerInline({
   value,
   disabled,
   ariaLabel,
   onChange,
}: {
   value: string;
   disabled: boolean;
   ariaLabel: string;
   onChange: (next: string) => void;
}) {
   const { t } = useLocale();
   const preview = resolveRepoColor(value);

   return (
      <div className="flex flex-wrap items-center gap-1.5">
         <div role="group" aria-label={t('githubColorPresets')} className="flex items-center gap-1">
            {COLOR_PRESETS.map((preset) => {
               const selected = value.trim().toLowerCase() === preset.id || value.trim().toLowerCase() === preset.hex.toLowerCase();
               return (
                  <button key={preset.id} type="button" disabled={disabled}
                     aria-label={`${t('githubColorTag')}: ${preset.id}`}
                     aria-pressed={selected}
                     title={preset.id}
                     onClick={() => onChange(preset.id)}
                     className={`relative flex size-5 items-center justify-center rounded-full border border-black/15 transition-transform duration-150 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:opacity-40 dark:border-white/20 ${
                        selected ? 'scale-110 ring-2 ring-foreground ring-offset-1 ring-offset-background' : 'hover:scale-110'
                     }`}
                     style={{ backgroundColor: preset.hex }}>
                     {selected && <Check aria-hidden="true" className="size-3 text-white drop-shadow-xs" />}
                  </button>
               );
            })}
         </div>
         <div className="relative flex items-center">
            <span aria-hidden="true" className="pointer-events-none absolute left-2 size-2.5 rounded-full border border-black/15 dark:border-white/20"
               style={{ backgroundColor: preview }} />
            <Input value={value} maxLength={32} disabled={disabled}
               placeholder={t('githubColorTag')} aria-label={ariaLabel}
               onChange={(event) => onChange(event.target.value)}
               className="h-7 w-28 bg-background/80 pl-6 text-base md:text-xs" />
         </div>
      </div>
   );
}

export function GitHubReposPanel({
   repos,
   availableRepos,
   syncState,
   canWrite,
   busy,
   onSyncRepo,
   onSaveColor,
   onToggleRepo,
   onRemoveRepo,
   onTrackRepo,
}: {
   repos: readonly GitHubRepo[];
   availableRepos: readonly GitHubBinding[];
   syncState: readonly GitHubSyncState[];
   canWrite: boolean;
   busy: string;
   onSyncRepo: (alias: string) => void;
   onSaveColor: (repo: GitHubRepo, colorTag: string) => void;
   onToggleRepo: (repo: GitHubRepo) => void;
   onRemoveRepo: (repo: GitHubRepo) => void;
   onTrackRepo: (alias: string, colorTag: string) => void;
}) {
   const { t, formatNumber } = useLocale();
   const [colorDrafts, setColorDrafts] = useState<Record<string, string>>({});
   const [confirmRemove, setConfirmRemove] = useState<string | null>(null);

   const errorByScope = new Map<string, string>();
   for (const state of syncState) {
      if (state.status === 'error' && state.error_message) {
         errorByScope.set(state.scope, state.error_message);
      }
   }

   const projectError = errorByScope.get('projects');

   return (
      <div className="space-y-5">
         {projectError && (
            <div role="alert"
               className="flex items-start gap-2 rounded-xl border border-destructive/40 bg-destructive/10 px-3.5 py-2.5 text-xs text-destructive">
               <AlertCircle aria-hidden="true" className="mt-0.5 size-4 shrink-0" />
               <span className="min-w-0 break-words">projects: {projectError}</span>
            </div>
         )}

         {/* Tracked repositories */}
         <section className="gh-glass-panel rounded-2xl p-4 sm:p-5">
            <div className="mb-4 flex items-center justify-between gap-2">
               <div className="flex items-center gap-2">
                  <span className="inline-flex size-7 items-center justify-center rounded-lg bg-primary/8 text-primary">
                     <FolderGit2 aria-hidden="true" className="size-4" />
                  </span>
                  <h2 className="text-sm font-semibold tracking-tight text-foreground">{t('githubTrackedRepos')}</h2>
                  <span className="rounded-full bg-secondary px-2 py-0.5 text-[11px] font-medium text-secondary-foreground tabular-nums">
                     {formatNumber(repos.length)}
                  </span>
               </div>
            </div>

            {repos.length === 0 ? (
               <div className="rounded-xl border border-dashed border-border/80 bg-background/50 px-4 py-8 text-center">
                  <p className="text-sm font-medium text-foreground">{t('githubNoRepos')}</p>
                  <p className="mt-1 text-xs text-muted-foreground">{t('githubNoReposHint')}</p>
               </div>
            ) : (
               <div className="space-y-3">
                  {repos.map((entry) => {
                     const draft = colorDrafts[entry.repo] ?? entry.color_tag ?? '';
                     const colorHex = resolveRepoColor(draft);
                     const repoError = errorByScope.get(`repo:${entry.full_name}`);
                     const syncingThis = busy === `sync:${entry.repo}`;
                     const confirming = confirmRemove === entry.repo;

                     return (
                        <article key={entry.repo} onMouseMove={trackCardSpotlight}
                           className="gh-spotlight-card rounded-xl p-3.5">
                           <div className="relative z-10 flex flex-col gap-3 lg:flex-row lg:items-center lg:justify-between">
                              {/* Identity & status */}
                              <div className="flex min-w-0 items-start gap-3">
                                 <span aria-hidden="true"
                                    className={`mt-0.5 h-10 w-1 shrink-0 rounded-full ${entry.enabled ? '' : 'opacity-30'}`}
                                    style={{ backgroundColor: colorHex }} />
                                 <div className="min-w-0 flex-1">
                                    <div className="flex flex-wrap items-center gap-2">
                                       <span className={`truncate text-sm font-semibold ${entry.enabled ? 'text-foreground' : 'text-muted-foreground'}`}>
                                          {entry.full_name}
                                       </span>
                                       <span className="rounded-md bg-secondary px-1.5 py-0.5 font-mono text-[11px] text-secondary-foreground">
                                          {entry.repo}
                                       </span>
                                       <span className={`rounded-full px-2 py-0.5 text-[11px] font-medium ${
                                          entry.enabled
                                             ? 'bg-emerald-500/12 text-emerald-700 dark:text-emerald-300'
                                             : 'bg-muted text-muted-foreground'
                                       }`}>
                                          {t(entry.enabled ? 'githubEnabled' : 'githubDisabled')}
                                       </span>
                                    </div>
                                    <p className="mt-1 text-xs text-muted-foreground tabular-nums">
                                       {t('githubOpenCounts', { prs: formatNumber(entry.open_prs), issues: formatNumber(entry.open_issues) })}
                                       {' · '}
                                       {entry.last_synced_at
                                          ? t('githubLastSynced', { time: formatShortDateTime(entry.last_synced_at) })
                                          : t('githubNeverSynced')}
                                    </p>
                                    {repoError && (
                                       <p role="alert" className="mt-1.5 flex items-center gap-1.5 text-xs text-destructive">
                                          <AlertCircle aria-hidden="true" className="size-3.5 shrink-0" />
                                          <span className="break-words">{repoError}</span>
                                       </p>
                                    )}
                                 </div>
                              </div>

                              {/* Controls */}
                              <div className="flex flex-wrap items-center gap-2">
                                 <ColorPickerInline
                                    value={draft}
                                    disabled={!canWrite || Boolean(busy)}
                                    ariaLabel={`${entry.repo} ${t('githubColorTag')}`}
                                    onChange={(next) => setColorDrafts((prev) => ({ ...prev, [entry.repo]: next }))}
                                 />
                                 <Button type="button" size="xs" variant="secondary"
                                    disabled={!canWrite || Boolean(busy) || draft.trim() === entry.color_tag}
                                    onClick={() => onSaveColor(entry, draft.trim())}>
                                    {t('githubSave')}
                                 </Button>
                                 <Button type="button" size="xs" variant="outline"
                                    disabled={!canWrite || Boolean(busy)}
                                    onClick={() => onSyncRepo(entry.repo)}>
                                    <RefreshCw aria-hidden="true" className={`size-3.5 ${syncingThis ? 'animate-spin' : ''}`} />
                                    {t(syncingThis ? 'githubSyncing' : 'githubSync')}
                                 </Button>
                                 <button type="button" role="switch" aria-checked={entry.enabled}
                                    aria-label={`${entry.full_name}: ${t(entry.enabled ? 'githubDisable' : 'githubEnable')}`}
                                    disabled={!canWrite || Boolean(busy)}
                                    onClick={() => onToggleRepo(entry)}
                                    className={`relative h-6 w-10 shrink-0 rounded-full transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:opacity-40 ${
                                       entry.enabled ? 'bg-primary' : 'bg-muted-foreground/30'
                                    }`}>
                                    <span className={`absolute top-0.5 left-0.5 size-5 rounded-full bg-background shadow-xs transition-transform duration-150 ${
                                       entry.enabled ? 'translate-x-4' : 'translate-x-0'
                                    }`} />
                                 </button>

                                 {!confirming ? (
                                    <Button type="button" size="xs" variant="ghost"
                                       disabled={!canWrite || Boolean(busy)}
                                       aria-label={`${t('githubRemove')} ${entry.full_name}`}
                                       onClick={() => setConfirmRemove(entry.repo)}
                                       className="text-muted-foreground hover:bg-destructive/12 hover:text-destructive">
                                       <Trash2 aria-hidden="true" className="size-3.5" />
                                       <span className="sr-only sm:not-sr-only">{t('githubRemove')}</span>
                                    </Button>
                                 ) : (
                                    <div className="flex items-center gap-1.5 rounded-lg border border-destructive/40 bg-destructive/10 px-2 py-1">
                                       <Button type="button" size="xs" className="bg-destructive text-white hover:bg-destructive/90"
                                          disabled={!canWrite || Boolean(busy)}
                                          onClick={() => {
                                             setConfirmRemove(null);
                                             onRemoveRepo(entry);
                                          }}>
                                          {t('githubConfirmRemove', { repo: entry.repo })}
                                       </Button>
                                       <Button type="button" size="xs" variant="ghost"
                                          onClick={() => setConfirmRemove(null)}>
                                          {t('githubCancel')}
                                       </Button>
                                    </div>
                                 )}
                              </div>
                           </div>
                        </article>
                     );
                  })}
               </div>
            )}
         </section>

         {/* Available repositories to track */}
         <section className="gh-glass-panel rounded-2xl p-4 sm:p-5">
            <div className="mb-3 flex items-center gap-2">
               <h2 className="text-sm font-semibold tracking-tight text-foreground">{t('githubAvailableRepos')}</h2>
               <span className="rounded-full bg-secondary px-2 py-0.5 text-[11px] font-medium text-secondary-foreground tabular-nums">
                  {formatNumber(availableRepos.length)}
               </span>
            </div>

            {availableRepos.length === 0 ? (
               <p className="rounded-xl border border-dashed border-border/80 bg-background/50 px-4 py-5 text-center text-xs text-muted-foreground">
                  {t('githubAllTrackedHint')}
               </p>
            ) : (
               <div className="space-y-2.5">
                  {availableRepos.map((binding) => {
                     const draft = colorDrafts[binding.repo] ?? 'blue';
                     return (
                        <div key={binding.repo} onMouseMove={trackCardSpotlight}
                           className="gh-spotlight-card flex flex-col gap-3 rounded-xl p-3.5 lg:flex-row lg:items-center lg:justify-between">
                           <div className="relative z-10 min-w-0">
                              <p className="truncate text-sm font-semibold text-foreground">{binding.full_name}</p>
                              <p className="mt-0.5 font-mono text-xs text-muted-foreground">{binding.repo}</p>
                           </div>
                           <div className="relative z-10 flex flex-wrap items-center gap-2">
                              <ColorPickerInline
                                 value={draft}
                                 disabled={!canWrite || Boolean(busy)}
                                 ariaLabel={`${binding.repo} ${t('githubColorTag')}`}
                                 onChange={(next) => setColorDrafts((prev) => ({ ...prev, [binding.repo]: next }))}
                              />
                              <Button type="button" size="xs" variant="default"
                                 disabled={!canWrite || Boolean(busy)}
                                 onClick={() => onTrackRepo(binding.repo, draft.trim())}>
                                 <Plus aria-hidden="true" className="size-3.5" />
                                 {t('githubTrack')}
                              </Button>
                           </div>
                        </div>
                     );
                  })}
               </div>
            )}
         </section>
      </div>
   );
}
