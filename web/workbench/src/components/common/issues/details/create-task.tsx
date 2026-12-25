import { useEffect, useRef, useState, type FormEvent } from 'react';
import { BoardRequestError, isAccessDenied, type WorkbenchData } from '@/board-data';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { Sheet, SheetContent, SheetHeader, SheetTitle, SheetTrigger } from '@/components/ui/sheet';
import { useLocale } from '@/locale-provider';
import { AddLocalRepository } from './add-local-repository';
import { WorkerEnvironment } from './worker-environment';

const presets = [['quickRound', 1], ['standardRounds', 2], ['deepRounds', 5]] as const;
const workers = [['codex', 'Codex'], ['claude', 'Claude'], ['cursor', 'Cursor'], ['pi', 'Pi'], ['dsh', 'DSH']] as const;

export function CreateTask({ data, cluster, onCreated, refreshVersion, snapshotSequence }: {
   data: WorkbenchData; cluster: boolean; onCreated: (id: string) => void; refreshVersion: number; snapshotSequence?: number;
}) {
   const { t } = useLocale();
   const [open, setOpen] = useState(false);
   const [repos, setRepos] = useState<string[]>();
   const [repo, setRepo] = useState('');
   const [node, setNode] = useState('');
   const [mode, setMode] = useState('single');
   const [rounds, setRounds] = useState('10');
   const [error, setError] = useState('');
   const [busy, setBusy] = useState(false);
   const pending = useRef<{ body: string; key: string }>(null);

   useEffect(() => {
      if (!open) return;
      const controller = new AbortController();
      setRepos(undefined);
      setRepo('');
      setNode('');
      setError('');
      data.repositories(controller.signal).then((page) => {
         if (!controller.signal.aborted) {
            const aliases = page.repositories.map(({ alias }) => alias);
            setRepos(aliases);
            setRepo(aliases[0] ?? '');
         }
      }, (error) => {
         if (controller.signal.aborted) return;
         setError(t(isAccessDenied(error) ? 'signInRequired' : 'requestFailed'));
      });
      return () => controller.abort();
   }, [open, data]);

   async function submit(event: FormEvent<HTMLFormElement>) {
      event.preventDefault();
      if (busy) return;
      const form = new FormData(event.currentTarget);
      const field = (name: string) => String(form.get(name) ?? '').trim();
      const objective = field('objective');
      const node = field('node');
      const reviewer = mode === 'single' ? { agent: { kind: 'codex' } } : {
         members: [{ id: 'implementation', agent: { kind: 'codex' } }, { id: 'independent', agent: { kind: 'claude' } }],
      };
      const spec = {
         schema_version: 1, repo: field('repo'), base_ref: field('base'),
         worker_contract: {
            agent: { kind: field('worker') },
            objective, scope: field('authorization'), authorization: field('authorization'),
            acceptance: [{ id: 'delivery', kind: 'manual', description: field('acceptance') }],
         },
         ...(mode !== 'none' && { reviewer: { ...reviewer, max_review_rounds: Number(rounds) } }),
      };
      const body = JSON.stringify([spec, node]);
      if (pending.current?.body !== body) pending.current = { body, key: crypto.randomUUID() };
      setBusy(true);
      setError('');
      try {
         const result = await data.createTask(spec, node, pending.current.key, new AbortController().signal);
         if (!result.task_id) throw new Error();
         pending.current = null;
         setOpen(false);
         onCreated(result.task_id);
      } catch (caught) {
         setError(caught instanceof BoardRequestError && caught.serverMessage || t('requestFailed'));
      } finally {
         setBusy(false);
      }
   }

   return <Sheet open={open} onOpenChange={(value) => { if (!busy) setOpen(value); }}>
      <SheetTrigger asChild><Button size="xs">{t('newTask')}</Button></SheetTrigger>
      <SheetContent aria-describedby={undefined} className="overflow-y-auto sm:max-w-md">
         <SheetHeader className="border-b"><SheetTitle>{t('newTask')}</SheetTitle></SheetHeader>
         <form className="px-4 pb-4" onSubmit={submit}>
            <fieldset disabled={busy} className="space-y-4 text-sm [&_label]:block">
               <label>{t('repoAlias')}
                  <select className="block h-9 w-full rounded-md border bg-background px-2" required name="repo"
                     value={repo} onChange={(event) => setRepo(event.target.value)}>
                     {repos?.map((repo) => <option key={repo}>{repo}</option>)}
                  </select>
               </label>
               {repos?.length === 0 && <p role="status">{t('noAllowedRepos')}</p>}
               {!cluster && (repos || error) && <AddLocalRepository data={data} aliases={repos ?? []} onSelect={(aliases, selected) => {
                  setRepos(aliases);
                  setRepo(selected);
                  setError('');
               }} />}
               <label>{t('baseRef')}<Input required name="base" defaultValue={cluster ? '' : 'HEAD'} placeholder={t('baseRefPlaceholder')} /></label>
               {cluster && <label>{t('clusterExecutionNode')}<Input required name="node" value={node}
                  onChange={(event) => setNode(event.target.value)} /></label>}
               <WorkerEnvironment data={data} cluster={cluster} node={node} repo={repo}
                  refreshVersion={refreshVersion} snapshotSequence={snapshotSequence} />
               <label>{t('workerProvider')}
                  <select className="block h-9 w-full rounded-md border bg-background px-2" required name="worker" defaultValue="codex" aria-label={t('workerProvider')}>
                     {workers.map(([kind, label]) => <option key={kind} value={kind}>{label}</option>)}
                  </select>
               </label>
               <p className="mt-1 text-xs text-muted-foreground">{t('workerProviderHint')}</p>
               <label>{t('taskObjective')}<textarea className="block w-full rounded-md border bg-background p-2" required name="objective" placeholder={t('taskObjectivePlaceholder')} rows={3} /></label>
               <label>{t('taskAuthorization')}<Input required name="authorization" placeholder={t('taskAuthorizationPlaceholder')} /></label>
               <label>{t('deliveryCriterion')}<Input required name="acceptance" placeholder={t('deliveryCriterionPlaceholder')} />
                  <p className="mt-1 text-xs text-muted-foreground">{t('deliveryCriterionHint')}</p>
               </label>
               <label>{t('reviewMode')}
                  <select className="block h-9 w-full rounded-md border bg-background px-2" value={mode} onChange={(event) => setMode(event.target.value)}>
                     <option value="single">Codex</option><option value="panel">Codex + Claude</option><option value="none">{t('none')}</option>
                  </select>
               </label>
               {mode !== 'none' && <div className="space-y-2">
                  <label>{t('reviewRounds')}<Input type="number" required min={1} max={50} value={rounds} onChange={(event) => setRounds(event.target.value)} /></label>
                  <div className="flex flex-wrap gap-2">{presets.map(([label, count]) =>
                     <Button key={count} size="xs" variant="outline" type="button" aria-pressed={rounds === String(count)}
                        onClick={() => setRounds(String(count))}>{t(label)}</Button>)}</div>
               </div>}
               {error && <p role="alert">{error}</p>}
               <Button disabled={!repos?.length} type="submit">{t('newTask')}</Button>
            </fieldset>
         </form>
      </SheetContent>
   </Sheet>;
}
