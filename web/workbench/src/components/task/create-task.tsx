import { useEffect, useRef, useState, type FormEvent } from 'react';
import { BoardRequestError, isAccessDenied, isUncertainWrite, type WorkbenchData } from '@/data/board-data';
import type { SubmissionNotice } from '@/model/board-model';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { Sheet, SheetContent, SheetHeader, SheetTitle, SheetTrigger } from '@/components/ui/sheet';
import { useLocale } from '@/i18n/locale-provider';
import { AddLocalRepository } from './add-local-repository';
import { WorkerEnvironment } from './worker-environment';

const presets = [['quickRound', 1], ['standardRounds', 2], ['deepRounds', 5]] as const;
const workers = [['codex', 'Codex'], ['claude', 'Claude'], ['cursor', 'Cursor'], ['pi', 'Pi'], ['dsh', 'DSH']] as const;

export function CreateTask({ data, cluster, remoteNodes, onCreated, refreshVersion, snapshotSequence }: {
   data: WorkbenchData; cluster: boolean; remoteNodes?: boolean; onCreated: (receipt: SubmissionNotice & { task_id: string; task_source?: string }) => void; refreshVersion: number; snapshotSequence?: number;
}) {
   const { t } = useLocale();
   const [open, setOpen] = useState(false);
   const [repos, setRepos] = useState<string[]>();
   const [localRepo, setLocalRepo] = useState('');
   const [remoteRepo, setRemoteRepo] = useState('');
   const [base, setBase] = useState(cluster ? '' : 'HEAD');
   const [node, setNode] = useState('');
   const remote = !cluster && Boolean(node.trim());
   const repo = remote ? remoteRepo : localRepo;
   const [worker, setWorker] = useState('codex');
   const [model, setModel] = useState('');
   const [objective, setObjective] = useState('');
   const [authorization, setAuthorization] = useState('');
   const [acceptance, setAcceptance] = useState('');
   const [checkCommand, setCheckCommand] = useState('');
   const [mode, setMode] = useState('single');
   const [rounds, setRounds] = useState('10');
   const [error, setError] = useState('');
   const [busy, setBusy] = useState(false);
   const pending = useRef<{ body: string; spec: { repo: string }; node: string; key: string }>(null);
   const submitAbort = useRef<AbortController>(null);

   useEffect(() => () => submitAbort.current?.abort(), []);

   useEffect(() => {
      if (!open) return;
      const controller = new AbortController();
      setError('');
      data.repositories(controller.signal).then((page) => {
         if (!controller.signal.aborted) {
            const aliases = page.repositories.map(({ alias }) => alias);
            setRepos(aliases);
            setLocalRepo((current) => current && aliases.includes(current) ? current : (aliases[0] ?? ''));
         }
      }, (error) => {
         if (controller.signal.aborted) return;
         setError(t(isAccessDenied(error) ? 'signInRequired' : 'requestFailed'));
      });
      return () => controller.abort();
   }, [open, data, t]);

   async function submit(event: FormEvent<HTMLFormElement>) {
      event.preventDefault();
      if (busy) return;
      const trimmedObjective = objective.trim();
      const trimmedAuth = authorization.trim();
      const trimmedNode = node.trim();
      const trimmedModel = model.trim();
      const trimmedCheck = checkCommand.trim();
      const reviewer = mode === 'single' ? { agent: { kind: 'codex' } } : {
         members: [{ id: 'implementation', agent: { kind: 'codex' } }, { id: 'independent', agent: { kind: 'claude' } }],
      };
      const criteria: Record<string, unknown>[] = [{ id: 'delivery', kind: 'manual', description: acceptance.trim() }];
      if (trimmedCheck) {
         const argv = trimmedCheck.split(/\s+/).filter(Boolean);
         if (argv.length > 0) {
            criteria.push({ id: 'check', kind: 'command', description: trimmedCheck, checks: [argv] });
         }
      }
      const spec = {
         schema_version: 1, repo: repo.trim(), base_ref: base.trim(),
         worker_contract: {
            agent: { kind: worker, ...(trimmedModel ? { model: trimmedModel } : {}) },
            objective: trimmedObjective, scope: trimmedAuth, authorization: trimmedAuth,
            acceptance: criteria,
         },
         ...(mode !== 'none' && { reviewer: { ...reviewer, max_review_rounds: Number(rounds) } }),
      };
      const body = JSON.stringify([spec, trimmedNode]);
      const controller = new AbortController();
      submitAbort.current = controller;
      setBusy(true);
      setError('');
      try {
         if (pending.current?.body !== body) {
            const selectedNode = remote ? data.pinCreationNode(trimmedNode) : trimmedNode;
            pending.current = { body, spec, node: selectedNode, key: crypto.randomUUID() };
         }
         const attempt = pending.current;
         const result = await data.createTask(attempt.spec, attempt.node, attempt.key, controller.signal);
         if (controller.signal.aborted) return;
         pending.current = null;
         setObjective('');
         setAuthorization('');
         setAcceptance('');
         setCheckCommand('');
         setModel('');
         setOpen(false);
         onCreated(result);
      } catch (caught) {
         if (controller.signal.aborted) return;
         setError(caught instanceof BoardRequestError && caught.serverMessage ||
            t(pending.current?.body === body && isUncertainWrite(caught) ? 'requestUncertain' : 'requestFailed'));
      } finally {
         if (!controller.signal.aborted) setBusy(false);
      }
   }

   return <Sheet open={open} onOpenChange={(value) => { if (!busy) setOpen(value); }}>
      <SheetTrigger asChild><Button size="xs">{t('newTask')}</Button></SheetTrigger>
      <SheetContent aria-describedby={undefined} className="overflow-y-auto sm:max-w-md">
         <SheetHeader className="border-b"><SheetTitle>{t('newTask')}</SheetTitle></SheetHeader>
         <form className="px-4 pb-4" onSubmit={submit}>
            <fieldset disabled={busy} className="space-y-4 text-sm [&_label]:block">
               {(cluster || remoteNodes || remote) && <label>{t('clusterExecutionNode')}<Input required={cluster} name="node" value={node}
                  placeholder={remoteNodes ? 'source:node' : undefined} onChange={(event) => setNode(event.target.value)} /></label>}
               {remoteNodes && !cluster && <p className="text-xs text-muted-foreground">{t('remotePlacementHint')}</p>}
               <label>{t('repoAlias')}
                  {remote ? <Input required name="repo" value={repo} onChange={(event) => setRemoteRepo(event.target.value)} /> : <select className="block h-9 w-full rounded-md border bg-background px-2" required name="repo"
                     value={repo} onChange={(event) => setLocalRepo(event.target.value)}>
                     {repos?.map((repo) => <option key={repo}>{repo}</option>)}
                  </select>}
               </label>
               {!remote && repos?.length === 0 && <p role="status">{t('noAllowedRepos')}</p>}
               {!cluster && !remote && (repos || error) && <AddLocalRepository data={data} aliases={repos ?? []} onSelect={(aliases, selected) => {
                  setRepos(aliases);
                  setLocalRepo(selected);
                  setError('');
               }} />}
               <label>{t('baseRef')}<Input required name="base" value={base} onChange={(event) => setBase(event.target.value)} placeholder={t('baseRefPlaceholder')} /></label>
               <WorkerEnvironment data={data} cluster={cluster || remote} node={node} repo={repo}
                  refreshVersion={refreshVersion} snapshotSequence={snapshotSequence} />
               <label>{t('workerProvider')}
                  <select className="block h-9 w-full rounded-md border bg-background px-2" required name="worker" value={worker} onChange={(event) => setWorker(event.target.value)} aria-label={t('workerProvider')}>
                     {workers.map(([kind, label]) => <option key={kind} value={kind}>{label}</option>)}
                  </select>
               </label>
               <p className="mt-1 text-xs text-muted-foreground">{t('workerProviderHint')}</p>
               <label>{t('optionalModel')}<Input name="model" value={model} onChange={(event) => setModel(event.target.value)} placeholder={t('optionalModelPlaceholder')} /></label>
               <label>{t('taskObjective')}<textarea className="block w-full rounded-md border bg-background p-2" required name="objective" value={objective} onChange={(event) => setObjective(event.target.value)} placeholder={t('taskObjectivePlaceholder')} rows={3} /></label>
               <label>{t('taskAuthorization')}<Input required name="authorization" value={authorization} onChange={(event) => setAuthorization(event.target.value)} placeholder={t('taskAuthorizationPlaceholder')} /></label>
               <label>{t('deliveryCriterion')}<Input required name="acceptance" value={acceptance} onChange={(event) => setAcceptance(event.target.value)} placeholder={t('deliveryCriterionPlaceholder')} />
                  <p className="mt-1 text-xs text-muted-foreground">{t('deliveryCriterionHint')}</p>
               </label>
               <label>{t('optionalCommandCheck')}<Input name="check_command" value={checkCommand} onChange={(event) => setCheckCommand(event.target.value)} placeholder={t('optionalCommandCheckPlaceholder')} />
                  <p className="mt-1 text-xs text-muted-foreground">{t('optionalCommandCheckHint')}</p>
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
               <Button disabled={!remote && !repos?.length} type="submit">{t('newTask')}</Button>
            </fieldset>
         </form>
      </SheetContent>
   </Sheet>;
}
