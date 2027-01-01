import { errorNotice, localizedLabel, notice, type MessageKey, type Notice } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import { useEffect, useRef, useState } from 'react';
import { BoardRequestError, isIssueConflict, type WorkbenchData } from '@/data/board-data';
import { ScopeComparisons } from './merge-preview';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover';
import type { PlannedHandoff, ValidationPreview } from '@/data/insights-data';
import { comparePlans } from '@/model/plan-preview';
import { criterionKinds } from '@/model/execution-labels';
import {
   diagnosticSources,
   evaluateDiagnosticFact,
   evidenceInt,
   evidenceLabel,
   type DiagnosticFact,
   type PreflightAgentCheck,
   type PreflightSummary,
} from '@/model/worker-evidence';
import { deliveryDestinations, deliveryReasons, deliveryStatuses, type SubmissionNotice } from '@/model/board-model';
import { WorkerEnvironment } from './worker-environment';
import { PrivatePlans, type PreflightDraft } from './private-plans';

export function PlannedHandoffs({ rows, outputs = [] }: { rows: PlannedHandoff[]; outputs?: string[] }) {
   const { t, formatList } = useLocale();
   return <>
      {outputs.length > 0 && <p className="text-xs break-words">{t('declaredOutputs', { outputs: formatList(outputs) })}</p>}
      {rows.length > 0 && <ul className="divide-y">
         {rows.map((row) => <li key={JSON.stringify([row.provider_child_key, row.consumer_child_key, row.deliverable])}
            className="py-1.5 text-xs break-words">
            <span>{row.provider_child_key} → {row.consumer_child_key}{row.deliverable && ' · ' + row.deliverable}</span>
            {row.relation && <span> · {t(row.relation === 'ancestor' ? 'ancestorInput' : 'directDependency')}</span>}
            {row.status === 'unassigned' && <span className="text-amber-700 dark:text-amber-300"> {t('unassignedHandoff')}</span>}
            {row.status === 'coarse' && <span> {t('coarseHandoff')}</span>}
            {row.available_when === 'provider_passed' && <span> {t('availableAfterUpstream')}</span>}
         </li>)}
      </ul>}
   </>;
}

export function SubmissionDestination({ receipt, preview = false }: { receipt: SubmissionNotice; preview?: boolean }) {
   const { t } = useLocale();
   const destination = receipt.intervention_destination;
   if (!destination) return null;
   const warning = receipt.intervention_submitter_warning ?? receipt.intervention_origin_warning ?? destination.reason;
   return <p role="status" className="my-2 text-xs text-muted-foreground">
      {[
         t(preview ? 'projectedDestination' : 'submissionDestination'), localizedLabel(deliveryDestinations, destination.destination, t),
         destination.state === 'available' ? t('noticeEligible') : localizedLabel(deliveryStatuses, destination.state, t),
         warning && Object.hasOwn(deliveryReasons, warning) && localizedLabel(deliveryReasons, warning, t),
      ].filter(Boolean).join(' · ')}
      {destination.state === 'unsupported' && <span className="block">{t('workbenchFallback')}</span>}
   </p>;
}

interface PreflightProps {
   data: WorkbenchData;
   defaultNode?: string;
   refresh: () => void;
   cluster: boolean;
   refreshVersion: number;
   snapshotSequence?: number;
   project?: string;
   readPlans?: boolean;
   savePlans?: boolean;
}

function PlanPreview({ result, changes }: { result: ValidationPreview; changes?: ReturnType<typeof comparePlans> }) {
   const { t, formatList } = useLocale();
   const graph = result.dependency_graph;
   if (!graph) return null;
   const diff: string[] = [];
   if (changes) {
      for (const [label, rows] of [[t('planMembers'), changes.members], [t('planCriteria'), changes.criteria]] as const) {
         if (!rows) continue;
         for (const key of ['added', 'removed', 'changed'] as const) {
            if (rows[key].length) diff.push(t('planChanges', {
               label, action: t(({ added: 'planAdded', removed: 'planRemoved', changed: 'planChanged' } as const)[key]),
               items: formatList(rows[key]),
            }));
         }
      }
      if (changes.baseline) diff.push(t('planBaseChanged'));
      if (changes.parallel) diff.push(t('planParallelChanged'));
      if (diff.length === 0) diff.push(t(changes.spec ? 'planOtherChanges' : 'planNoChanges'));
   }
   return <div className="space-y-2 break-words">
      {changes && <div className="rounded border p-2" role="status">
         <h4 className="font-medium">{t('planComparison')}</h4>
         {diff.map(line => <p key={line}>{line}</p>)}
      </div>}
      <h4 className="font-medium">{t('planMembers')}{result.max_parallel != null && ' · ' + t('summaryParallel', { limit: result.max_parallel })}</h4>
      {result.base_commit && <p>{t('preflightBaseline')} · <code className="break-all">{result.base_commit}</code></p>}
      <ul>{graph.nodes.map(row => <li key={row.child_key} className="py-1">
         <strong>{row.child_key}</strong>{row.execution_node_id && ' · ' + row.execution_node_id}
         {' · '}{row.depends_on.length ? t('planDependsOn', { items: formatList(row.depends_on) }) : t('planRoot')}
         {row.deliverables.length > 0 && ' · ' + t('deliverableSummary', { deliverables: formatList(row.deliverables) })}
      </li>)}</ul>
      <PlannedHandoffs rows={graph.handoffs} />
      {!!result.evidence_plan?.length && <>
         <h4 className="font-medium">{t('planCriteria')}</h4>
         <p className="text-muted-foreground">{t('planFinalRequired')}</p>
         <ul>{result.evidence_plan.map(row => <li key={row.criterion_id} className="py-1">
            <strong>{row.criterion_id}</strong> · {localizedLabel(criterionKinds, row.kind, t)} · {row.description}
            <p className={row.status === 'unmapped' ? 'text-amber-700 dark:text-amber-300' : undefined}>
               {row.status === 'child_mapped' ? t('planContributions', {
                  items: formatList(row.contributions.map(item => item.child_key + ' / ' + item.criterion_id)),
               }) : t(row.status === 'final_only' ? 'planFinalOnly' : 'planUnmapped')}
            </p>
         </li>)}</ul>
      </>}
   </div>;
}

function PreviewForm({ data, refresh, cluster, defaultNode, refreshVersion, snapshotSequence, project, readPlans, savePlans, draft }: PreflightProps & { draft: PreflightDraft }) {
   const { t, formatNotice } = useLocale();
   const [spec, setSpec] = useState(draft.spec);
   const [repo, setRepo] = useState(draft.repo);
   const [node, setNode] = useState(draft.node);
   const [busy, setBusy] = useState(false);
   const [result, setResult] = useState<ValidationPreview>();
   const [validated, setValidated] = useState<{ spec: object; repo: string; node: string }>();
   const previous = useRef<ValidationPreview | undefined>(undefined);
   const [changes, setChanges] = useState<ReturnType<typeof comparePlans>>();
   const [comparisonMissing, setComparisonMissing] = useState(false);
   const [message, setMessage] = useState<{ notice: Notice; diagnostic?: string; conflict?: boolean } | undefined>(draft.validationConflict ? { notice: notice('reviewPreflightConflict'), conflict: true } : undefined);
   const pending = useRef<AbortController>(null);
   useEffect(() => () => pending.current?.abort(), []);

   async function validate() {
      if (pending.current || busy) return;
      draft.validationConflict = false;
      setResult(undefined);
      setMessage(undefined);
      let parsed: unknown;
      try {
         parsed = JSON.parse(spec);
         if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) throw new Error('object required');
      } catch {
         setMessage({ notice: notice('jsonObjectRequired') });
         return;
      }
      const controller = new AbortController();
      pending.current = controller;
      setBusy(true);
      try {
         const baseline = draft.compare;
         if (baseline?.spec && (baseline.repo ?? '') === repo.trim() && (baseline.node ?? '') === node.trim()) {
            try {
               previous.current = await data.validateSpec(baseline.spec, repo.trim(), node.trim(), controller.signal);
            } catch (error) {
               if (!(error instanceof BoardRequestError) || error.code !== 'INVALID_SPEC') throw error;
               previous.current = undefined;
            }
            if (controller.signal.aborted) return;
         }
         const preview = await data.validateSpec(parsed, repo.trim(), node.trim(), controller.signal);
         if (!controller.signal.aborted) {
            const diff = comparePlans(previous.current, preview);
            setChanges(diff);
            setComparisonMissing(!!baseline && !diff);
            if (preview.valid) previous.current = preview.dependency_graph ? preview : undefined;
            if (preview.valid) {
               draft.compare = undefined;
               setValidated({ spec: parsed, repo: repo.trim() || preview.repo || '', node: node.trim() });
            }
            setResult(preview);
         }
      } catch (error) {
         if (controller.signal.aborted) return;
         if (error instanceof BoardRequestError && [401, 403, 404].includes(error.status)) previous.current = undefined;
         const conflict = isIssueConflict(error);
         setMessage({
            conflict,
            notice: conflict ? notice('reviewPreflightConflict') : errorNotice(error, 'preflightFailed'),
            diagnostic: error instanceof BoardRequestError ? [error.serverMessage, error.code].filter(Boolean).join(' · ') : undefined,
         });
         if (conflict) {
            if (draft) draft.validationConflict = true;
            refresh();
         }
      } finally {
         if (!controller.signal.aborted) {
            pending.current = null;
            setBusy(false);
         }
      }
   }

   return <form className="space-y-2" onSubmit={(event) => { event.preventDefault(); void validate(); }}>
      <label className="block text-xs">{t('repoAlias')}
         <Input value={repo} disabled={busy} onChange={(event) => { const v = event.target.value; draft.repo = v; previous.current = undefined; setRepo(v); setResult(undefined); setMessage(undefined); }} />
      </label>
      <label className="block text-xs">{t(defaultNode ? 'executionNode' : 'clusterExecutionNode')}
         <Input value={node} disabled={busy} placeholder={defaultNode && t('localDefault') + ' · ' + defaultNode}
            onChange={(event) => { const v = event.target.value; draft.node = v; previous.current = undefined; setNode(v); setResult(undefined); setMessage(undefined); }} />
      </label>
      <WorkerEnvironment data={data} cluster={cluster || Boolean(defaultNode) || node.includes(':')} node={node || defaultNode || ''} repo={repo}
         refreshVersion={refreshVersion} snapshotSequence={snapshotSequence} />
      <label className="block text-xs">{t('taskSpecJSON')}
         <textarea className="mt-1 w-full rounded border bg-background p-2 font-mono" rows={5} required value={spec}
            disabled={busy} onChange={(event) => { const v = event.target.value; draft.spec = v; setSpec(v); setResult(undefined); setMessage(undefined); }} />
      </label>
      <Button type="submit" variant="outline" size="xs" disabled={busy}>
         {t(busy ? 'checkingSpec' : message?.conflict ? 'confirmPreflightAgain' : 'validateAndPreview')}
      </Button>
      <PrivatePlans project={project} read={readPlans} write={savePlans} data={data} draft={draft}
         validated={result?.valid ? validated : undefined} busy={busy} setBusy={setBusy} refresh={refresh} usePlan={(plan, keep) => {
            if (!keep) {
               draft.spec = plan.spec ? JSON.stringify(plan.spec, null, 2) : '';
               draft.repo = plan.repo ?? '';
               draft.node = plan.node ?? '';
               setSpec(draft.spec);
               setRepo(draft.repo);
               setNode(draft.node);
            }
            draft.compare = keep ? plan : undefined;
            previous.current = undefined;
            setResult(undefined);
            setValidated(undefined);
            setMessage(undefined);
            setChanges(undefined);
         }} />
      {message && <p role={message.conflict ? 'alert' : 'status'}
         className={message.conflict ? 'rounded border border-amber-500/50 p-2 text-xs' : 'text-xs'}>
         {[formatNotice(message.notice), message.diagnostic].filter(Boolean).join(' · ')}
      </p>}
      {result && <section className="space-y-2 text-xs">
         <h3 className="font-medium">{result.valid ? t('specValid') : t('specInvalid')}</h3>
         <SubmissionDestination receipt={result} preview />
         {comparisonMissing && <p role="status">{t('planComparisonMissing')}</p>}
         {result.valid && <PlanPreview result={result} changes={changes} />}
         {result.preflight ? <PreflightSummaryPanel summary={result.preflight} /> : <p>{t('planEnvironmentUnknown')}</p>}
         <ScopeComparisons rows={result.scope_comparisons} />
      </section>}
   </form>;
}

function PreflightFactLine({ label, fact, stale }: { label: string; fact?: DiagnosticFact; stale: boolean }) {
   const { t, formatTime } = useLocale();
   const { stateKey, nextStepKey } = evaluateDiagnosticFact(fact, { stale });
   const sourceKey = evidenceLabel(diagnosticSources, fact?.source);
   return <div>
      <dt className="font-medium">{label}</dt>
      <dd>{[t(stateKey), sourceKey && t(sourceKey), fact?.observed_at && formatTime(fact.observed_at), nextStepKey && t(nextStepKey)].filter(Boolean).join(' · ')}</dd>
   </div>;
}

function PreflightAgentGroup({ title, agents, stale }: { title: MessageKey; agents: PreflightAgentCheck[]; stale: boolean }) {
   const { t } = useLocale();
   if (agents.length === 0) return null;
   return <div className="space-y-1.5 border-t pt-2">
      <h4 className="font-medium">{t(title)}</h4>
      {agents.map((agent, index) => <div key={index} className="space-y-1 rounded border p-2">
         <p className="font-medium">{[agent.provider, agent.protocol, agent.member, agent.sandbox_mode].filter(Boolean).join(' · ')}</p>
         <dl className="grid gap-1 sm:grid-cols-2">
            <PreflightFactLine label={t('workerInstallation')} fact={agent.installation} stale={stale} />
            <PreflightFactLine label={t('sourcePreflight')} fact={agent.preflight} stale={stale} />
            <PreflightFactLine label={t('workerLogin')} fact={agent.cli_login} stale={stale} />
            <PreflightFactLine label={t('workerModel')} fact={agent.model} stale={stale} />
            <PreflightFactLine label={t('workerQuota')} fact={agent.quota} stale={stale} />
            <PreflightFactLine label={t(agent.sandbox_mode === 'workspace-write' ? 'workerWorkspaceWrite' : 'readOnly')} fact={agent.sandbox} stale={stale} />
         </dl>
         {!!agent.failure_receipts?.length && <p className="text-amber-700 dark:text-amber-300">
            {t('preflightFailureReceipts')}: {agent.failure_receipts.map((r) => [r.kind, r.run_id, evidenceInt(r.event_id) && '#' + r.event_id].filter(Boolean).join(' ')).join(', ')}
         </p>}
      </div>)}
   </div>;
}

function PreflightSummaryPanel({ summary }: { summary: PreflightSummary }) {
   const { t } = useLocale();
   const stale = summary.target?.snapshot_current === false;
   const targetLine = [summary.target?.topology, summary.target?.node_id, summary.target?.service_identity, summary.target?.repository].filter(Boolean).join(' · ');
   return <div className="space-y-2 rounded border p-2">
      {targetLine && <p><span className="font-medium">{t('preflightTarget')}:</span> {targetLine}</p>}
      {summary.repository && <dl className="grid gap-1 sm:grid-cols-2">
         <PreflightFactLine label={t('workerRepoAccess')} fact={summary.repository.access} stale={stale} />
         <PreflightFactLine label={t('preflightBaseline')} fact={summary.repository.baseline} stale={stale} />
         <PreflightFactLine label={t('workerStorageAccess')} fact={summary.repository.worktree_storage} stale={stale} />
         {summary.repository.check_tools?.map((dep) => <PreflightFactLine key={dep.tool} label={t('preflightCheckTools') + ' · ' + dep.tool} fact={dep.fact} stale={stale} />)}
      </dl>}
      {summary.workers && <PreflightAgentGroup title="preflightWorkers" agents={summary.workers} stale={stale} />}
      {summary.reviewers && <PreflightAgentGroup title="preflightReviewers" agents={summary.reviewers} stale={stale} />}
      {summary.sites?.map((site, index) => <PreflightSummaryPanel key={index} summary={site} />)}
   </div>;
}

export function Preflight(props: PreflightProps) {
   const { t } = useLocale();
   const draft = useRef<PreflightDraft>({ spec: '', repo: '', node: '' });
   return <Popover>
      <PopoverTrigger asChild><Button size="xs" variant="outline">{t('dispatchPreflight')}</Button></PopoverTrigger>
      <PopoverContent align="end" className="max-h-[75vh] w-[min(26rem,92vw)] overflow-auto">
         <PreviewForm key={JSON.stringify([props.refreshVersion, props.snapshotSequence, props.defaultNode])}
            {...props} draft={draft.current} />
      </PopoverContent>
   </Popover>;
}
