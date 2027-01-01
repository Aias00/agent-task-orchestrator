import { useEffect, useId, useRef, useState, type FormEvent } from 'react';
import { BoardRequestError, isAccessDenied, isUncertainWrite, type WorkbenchData } from '@/data/board-data';
import type { SubmissionNotice } from '@/model/board-model';
import type { NodeInventory } from '@/model/worker-evidence';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { Sheet, SheetContent, SheetHeader, SheetTitle, SheetTrigger } from '@/components/ui/sheet';
import { useLocale } from '@/i18n/locale-provider';
import { AddLocalRepository } from './add-local-repository';
import { WorkerEnvironment } from './worker-environment';

const presets = [['quickRound', 1], ['standardRounds', 2], ['deepRounds', 5]] as const;
const workers = [['codex', 'Codex'], ['claude', 'Claude'], ['cursor', 'Cursor'], ['pi', 'Pi'], ['dsh', 'DSH']] as const;

interface Placement {
   version: string;
   local: string[];
   nodes: NonNullable<NodeInventory['nodes']>;
}

export function CreateTask({ data, cluster, defaultNode, remoteNodes, onCreated, refreshVersion, snapshotSequence }: {
   data: WorkbenchData; cluster: boolean; defaultNode?: string; remoteNodes?: boolean; onCreated: (receipt: SubmissionNotice & { task_id: string; task_source?: string }) => void; refreshVersion: number; snapshotSequence?: number;
}) {
   const { t } = useLocale();
   const placementID = useId();
   const [open, setOpen] = useState(false);
   const [inventory, setInventory] = useState<Placement>();
   const [selection, setSelection] = useState<string>();
   const [remoteRepo, setRemoteRepo] = useState('');
   const [base, setBase] = useState(cluster && !defaultNode ? '' : 'HEAD');
   const [node, setNode] = useState('');
   const [qualifiedNode, setQualifiedNode] = useState('');
   const historical = node === ':';
   const trimmedNode = (historical ? qualifiedNode : node).trim();
   const remote = historical || !cluster && !defaultNode && Boolean(trimmedNode);
   const local = !remote && !trimmedNode && (!cluster || Boolean(defaultNode));
   const version = JSON.stringify([refreshVersion, snapshotSequence, defaultNode, remoteNodes, cluster]);
   const current = inventory?.version === version ? inventory : undefined;
   const site = current?.nodes.find(row => row.node_id === (trimmedNode || defaultNode));
   const repos = local && !cluster ? current?.local : current && (site?.repositories ?? []);
   const selected = selection ?? repos?.[0] ?? '';
   const repo = remote ? remoteRepo : repos?.includes(selected) ? selected : '';
   const unavailable = Boolean(!remote && current && (trimmedNode && !site || selection && !repo));
   const qualified = Boolean(remoteNodes) && /^[^:]+:[^:]+$/.test(trimmedNode);
   const canSubmit = remote ? Boolean(repo.trim()) && (!historical || qualified) : Boolean(repo);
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
   const [pending, setPending] = useState<{ body: string; spec: { repo: string }; target: string; node: string; key: string }>();
   const changedTarget = pending && (pending.spec.repo !== repo.trim() || pending.target !== trimmedNode);
   const submitAbort = useRef<AbortController>(null);

   useEffect(() => () => submitAbort.current?.abort(), []);

   // Once shown, even an initially suggested alias belongs to the draft.
   // After revocation only an explicit choice can replace it.
   useEffect(() => {
      if (!remote && repo && selection === undefined) setSelection(repo);
   }, [remote, repo, selection]);

   // A placement and its repository choices must come from the same refresh.
   // Never substitute the aggregate list or the board's current node filter.
   useEffect(() => {
      if (!open) return;
      const controller = new AbortController();
      const { signal } = controller;
      const registrations = !cluster ? data.repositories(signal) : undefined;
      const inventory = defaultNode || cluster ? data.readWorkerNodes(signal) : undefined;
      void Promise.all([registrations, inventory]).then(([page, sites]) => {
         if (!signal.aborted) {
            setInventory({ version, local: page?.repositories.map(({ alias }) => alias) ?? [], nodes: sites?.nodes ?? [] });
         }
      }, (error) => {
         if (signal.aborted) return;
         setError(t(isAccessDenied(error) ? 'signInRequired' : 'requestFailed'));
      });
      return () => controller.abort();
   }, [open, data, version, defaultNode, cluster, t]);

   function changeNode(value: string) {
      setNode(value);
      setSelection(undefined);
      setRemoteRepo('');
      setError('');
   }

   async function submit(event: FormEvent<HTMLFormElement>) {
      event.preventDefault();
      if (busy || !canSubmit || changedTarget) return;
      const trimmedObjective = objective.trim();
      const trimmedAuth = authorization.trim();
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
         const attempt = pending?.body === body ? pending : {
            body, spec, target: trimmedNode, node: remote ? data.pinCreationNode(trimmedNode) : trimmedNode, key: crypto.randomUUID(),
         };
         if (!remote) setSelection(repo);
         setPending(attempt);
         const result = await data.createTask(attempt.spec, attempt.node, attempt.key, controller.signal);
         if (controller.signal.aborted) return;
         setPending(undefined);
         setInventory(undefined);
         changeNode('');
         setQualifiedNode('');
         setObjective('');
         setAuthorization('');
         setAcceptance('');
         setCheckCommand('');
         setModel('');
         setOpen(false);
         onCreated(result);
      } catch (caught) {
         if (controller.signal.aborted) return;
         // A policy reload can hide a committed receipt, and a busy ingress
         // can reject a retry before looking up that receipt. Keep the binding.
         setError(caught instanceof BoardRequestError && caught.serverMessage ||
            t(isUncertainWrite(caught) ? 'requestUncertain' : 'requestFailed'));
      } finally {
         if (!controller.signal.aborted) setBusy(false);
      }
   }

   return <Sheet open={open} onOpenChange={(value) => {
      if (busy) return;
      setInventory(undefined);
      setError('');
      setOpen(value);
   }}>
      <SheetTrigger asChild><Button size="xs">{t('newTask')}</Button></SheetTrigger>
      <SheetContent aria-describedby={undefined} className="overflow-y-auto sm:max-w-md">
         <SheetHeader className="border-b"><SheetTitle>{t('newTask')}</SheetTitle></SheetHeader>
         <form className="px-4 pb-4" onSubmit={submit}>
            <fieldset disabled={busy} className="space-y-4 text-sm [&_label]:block">
               {defaultNode ? <div>
                  <label htmlFor={placementID}>{t('executionNode')}</label>
                  <select id={placementID} name="node" aria-describedby={placementID + '-hint'}
                     className="block h-9 w-full rounded-md border bg-background px-2" value={node}
                     onChange={event => changeNode(event.target.value)}>
                     <option value="">{t('localDefault')} · {defaultNode}</option>
                     {node && !historical && !site && <option value={node} disabled>{t('placementUnavailable')}</option>}
                     {current?.nodes.filter(row => row.node_id !== defaultNode).map(({ node_id }) =>
                        <option key={node_id} value={node_id}>{node_id}</option>)}
                     {remoteNodes && <option value=":">{t('historicalNode')}</option>}
                  </select>
                  {historical && <label>{t('historicalNode')}<Input required name="node_ref" value={qualifiedNode}
                     placeholder="source:node" onChange={event => setQualifiedNode(event.target.value)} /></label>}
                  <p id={placementID + '-hint'} className="mt-1 text-xs text-muted-foreground">{t('nodePlacementHint')}</p>
               </div> : (cluster || remoteNodes || remote) && <label>{t('clusterExecutionNode')}<Input required={cluster} name="node" value={node}
                  placeholder={remoteNodes ? 'source:node' : undefined} onChange={(event) => changeNode(event.target.value)} /></label>}
               {remoteNodes && !cluster && !defaultNode && <p className="text-xs text-muted-foreground">{t('remotePlacementHint')}</p>}
               <label>{t('repoAlias')}
                  {remote ? <Input required name="repo" value={repo} onChange={(event) => setRemoteRepo(event.target.value)} /> : <select className="block h-9 w-full rounded-md border bg-background px-2" required name="repo"
                     value={repo} onChange={(event) => setSelection(event.target.value)}>
                     {!repo && Boolean(repos?.length) && <option value="" disabled>{t('selectRepository')}</option>}
                     {repos?.map((repo) => <option key={repo}>{repo}</option>)}
                  </select>}
               </label>
               {unavailable ? <p role="alert">{t('placementUnavailable')}</p>
                  : !remote && (local || site) && repos?.length === 0 && <p role="status">{t('noAllowedRepos')}</p>}
               {local && !cluster && (current || error) && <AddLocalRepository key={version} data={data} aliases={repos ?? []} onSelect={(aliases, selected) => {
                  setInventory({ version, local: aliases, nodes: current?.nodes ?? [] });
                  setSelection(selected);
                  setError('');
               }} />}
               <label>{t('baseRef')}<Input required name="base" value={base} onChange={(event) => setBase(event.target.value)} placeholder={t('baseRefPlaceholder')} /></label>
               <WorkerEnvironment data={data} cluster={cluster || remote || Boolean(defaultNode)} node={trimmedNode || defaultNode || ''} repo={repo}
                  placement={defaultNode && !remote ? { nodes: current?.nodes } : undefined}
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
               {changedTarget && current && <div>
                  <p role="status">{t('requestUncertain')}</p>
                  <Button type="button" variant="outline" onClick={() => { setPending(undefined); setError(''); }}>{t('newRequest')}</Button>
               </div>}
               <Button disabled={!canSubmit || changedTarget} type="submit">{t('newTask')}</Button>
            </fieldset>
         </form>
      </SheetContent>
   </Sheet>;
}
