import { useLocale } from '@/i18n/locale-provider';
import { useCallback, useEffect, useState } from 'react';
import { ArrowUpRight, Link2 } from 'lucide-react';
import { gapText, type Target, type TemporalSort } from '@/model/board-model';
import { boardAccessAffected, invalidateBoardAccess, watchBoardAccess, type WorkbenchData } from '@/data/board-data';
import type { TaskDetail } from '@/data/task-data';
import { LiveActivity } from './live-activity';
import { ExecutionResultPanel } from './execution-result';
import { RunEvidence } from './run-evidence';
import { StandaloneDeliveryEvidence } from './standalone-delivery';
import { Button } from '@/components/ui/button';
import { FourQuestions } from './four-questions';
import { IssuePropertiesPanel } from './issue-properties-panel';
import { Assignment, ParentAssignments } from './assignment';
import { PlannedHandoffs } from './preflight';
import { EffectiveUsage } from './usage-details';
import { WorkerActivitySummary } from './worker-activity';

export function CopyLink({ href }: { href: string }) {
   const { t } = useLocale();
   const [manualLink, setManualLink] = useState('');
   const [copied, setCopied] = useState(false);
   useEffect(() => {
      if (!copied) return;
      const timer = setTimeout(() => setCopied(false), 2500);
      return () => clearTimeout(timer);
   }, [copied]);
   return (
      <div className="flex items-center gap-2 flex-wrap">
         <Button variant="outline" size="xs" onClick={async () => {
            const absolute = new URL(href, window.location.origin).href;
            try {
               await navigator.clipboard.writeText(absolute);
               setCopied(true);
               setManualLink('');
            } catch {
               setCopied(false);
               setManualLink(absolute);
            }
         }}>
            <Link2 className="size-4" />{t('copyLink')}
         </Button>
         {copied && <span role="status" className="text-xs text-muted-foreground">{t('linkCopied')}</span>}
         {manualLink && (
            <input aria-label={t('taskLink')} className="w-full rounded border px-2 py-1 text-xs"
               readOnly value={manualLink} onFocus={(event) => event.target.select()} />
         )}
      </div>
   );
}

export function Handoffs({ detail, linkFor }: { detail: TaskDetail; linkFor: (target: Target) => string }) {
   const { t, formatTime } = useLocale();
   const { card, dependencies, inputDigest, selectedRun, executionHandoff, timeline } = detail;
   const dispatch = timeline?.events?.find(({ id }) => id === executionHandoff?.dispatch_event_id);
   const historical = Boolean(selectedRun && selectedRun !== card.run_id);
   return (
      <section className="space-y-2">
         <h3 className="font-medium">{t('dependenciesAndHandoffs')}</h3>
         <PlannedHandoffs rows={card.planned_handoffs ?? []} outputs={card.deliverables} />
         {historical && <p className="text-xs text-muted-foreground">{t('historicalHandoffsUnavailable')}</p>}
         {card.reconciliation?.reason && <p className="text-xs">{t('reconciliationReason', { reason: card.reconciliation.reason })}</p>}
         {dependencies.length ? <ul className="divide-y">
            {dependencies.map((edge) => (
               <li key={edge.upstream_task_id || edge.upstream_key} className="py-2 text-xs space-y-1 break-all">
                  {edge.upstream_task_id ? (
                     <a className="inline-flex items-center gap-1 underline underline-offset-2"
                        href={linkFor({
                           task_source: card.task_source, root_task_id: card.root_task_id, task_id: edge.upstream_task_id,
                           run_id: edge.pin?.run_id,
                        })}>
                        {edge.upstream_key || edge.upstream_task_id}<ArrowUpRight className="size-3.5" />
                     </a>
                  ) : edge.upstream_key}
                  <p>{t('plannedUpstream', { dependency: [edge.expected_product, edge.criterion_id].filter(Boolean).join(' · ') })}</p>
                  {edge.product?.product_id && <p>{t('upstreamRegistered', {
                     product: edge.product.product_id, run: edge.product.run_id,
                     generation: edge.product.generation == null ? t('unknown') : String(edge.product.generation),
                  })}</p>}
                  <p>{edge.pin ? t('downstreamBinding', {
                     product: edge.pin.product_id, run: edge.pin.run_id, generation: String(edge.pin.generation),
                  }) : t('downstreamEvidenceUnavailable')}</p>
                  {edge.pin?.commit && <p>{t('commitSummary', { commit: edge.pin.commit })}</p>}
                  {edge.waiting && <p className="text-amber-700 dark:text-amber-400">{t('waitingUpstream', { reason: edge.reason })}</p>}
               </li>
            ))}
         </ul> : <p className="text-xs text-muted-foreground">{t('noHandoffs')}</p>}
         {inputDigest && <p className="break-all text-xs">{t('inputDigest', { digest: inputDigest })}</p>}
         {executionHandoff?.dispatch_event_id && <p className="text-xs">
            {t('dispatchSummary', {
               revision: String(executionHandoff.selected_revision), event: String(executionHandoff.dispatch_event_id),
               source: dispatch && ' · ' + formatTime(dispatch.created_at) + ' · ' + timeline?.source,
            })}
         </p>}
      </section>
   );
}

export function DetailNotices({ detail, preview }: { detail: TaskDetail; preview?: boolean }) {
   const { t, formatTime, formatList } = useLocale();
   return <>
      {!!detail.unavailable.length && <p role="status" className="text-xs">{t('unavailableSummary', { sections: formatList(detail.unavailable.map((key) => t(key))) })}</p>}
      {!!detail.card.missing_sources?.length && <ul className="text-xs break-all text-muted-foreground" aria-label={t('observationGap')}>
         {detail.card.missing_sources.map((gap, index) => <li key={index}>{gapText(gap, t, formatTime)}</li>)}
      </ul>}
      {preview && !!detail.questions?.length && <section className="space-y-2">
         <h3 className="text-sm font-medium">{t('currentQuestions')}</h3>
         {detail.questions.map(({ id, text }) => <p key={id} className="whitespace-pre-wrap break-words text-sm">{text}</p>)}
      </section>}
   </>;
}

export type DetailSection = 'all' | 'overview' | 'activity' | 'evidence' | 'delivery';

export default function IssueDetails({ detail, data, target, actionKey, parent, inputReady = true, controlVersion = 0, linkFor, onDenied, actions, refresh, sort, refreshVersion, snapshotSequence, originalTaskHref, section = 'all', onSection, status, children }: {
   detail?: TaskDetail;
   actionKey?: string;
   parent?: boolean;
   inputReady?: boolean;
   controlVersion?: number;
   data?: WorkbenchData;
   target: Target;
   linkFor: (target: Target) => string;
   onDenied: (error: unknown) => void;
   actions: boolean;
   refresh: () => void;
   sort?: TemporalSort;
   refreshVersion: number;
   snapshotSequence?: number;
   originalTaskHref?: string;
   section?: DetailSection;
   onSection?: (section: DetailSection) => void;
   status?: React.ReactNode;
   children?: React.ReactNode;
}) {
   const { t } = useLocale();
   // IssueDetails is keyed by the route target and survives a revoked read.
   // Restore only a newly authorized task. Avoid an endless 404/remount loop
   // on servers that provide status without an activity endpoint.
   const [activityFallback, setActivityFallback] = useState<'checking' | 'missing'>();
   const onMissing = useCallback(() => setActivityFallback('checking'), []);
   useEffect(() => {
      if (!data || activityFallback !== 'checking') return;
      const controller = new AbortController();
      const unsubscribe = watchBoardAccess(data, (_, owner) => {
         if (!boardAccessAffected(data, target.task_source, owner)) return;
         controller.abort();
         setActivityFallback(undefined);
      });
      void data.readTaskData(target, '', {}, controller.signal).then(() => {
         if (controller.signal.aborted) return;
         setActivityFallback('missing');
         refresh();
      }, error => {
         if (controller.signal.aborted) return;
         // A denied status does not prove the activity API is absent. A
         // later authorized refresh must be able to reconnect to the stream.
         setActivityFallback(undefined);
         invalidateBoardAccess(data, error, target.task_source);
      });
      return () => { unsubscribe(); controller.abort(); };
   }, [data, activityFallback, target, refresh]);
   const card = detail?.card;
   const inputCard = inputReady && !detail?.unavailable?.includes('currentBoardSummary') ? card : undefined;
   const selectedRun = detail?.selectedRun;
   const show = (tab: 'overview' | 'activity' | 'evidence' | 'delivery') => section === 'all' || section === tab;
   const sectionTabs = [
      ['all', 'detailTabAll'],
      ['overview', 'detailTabOverview'],
      ['activity', 'detailTabActivity'],
      ['evidence', 'detailTabEvidence'],
      ['delivery', 'detailTabDelivery'],
   ] as const;

   return (
      <div className="flex h-full w-full flex-col overflow-y-auto lg:flex-row lg:overflow-hidden">
         <article aria-label={t('taskDetailBody')} className="min-w-0 lg:h-full lg:flex-1 lg:overflow-y-auto">
            <div className="mx-auto max-w-3xl px-4 py-6 sm:px-8 sm:py-10">
               {card && <h1 className="break-words text-3xl font-semibold leading-tight text-balance">{card.title}</h1>}
               {detail && <FourQuestions detail={detail} linkFor={linkFor} />}
               {detail && onSection && (
                  <nav aria-label={t('detailSections')} className="sticky top-0 z-10 -mx-1 mt-5 flex flex-wrap gap-1 border-b border-border/70 bg-background/95 px-1 py-2 backdrop-blur-xs">
                     {sectionTabs.map(([id, label]) => (
                        <Button key={id} type="button" size="xs" variant={section === id ? 'secondary' : 'ghost'}
                           aria-pressed={section === id} onClick={() => onSection(id)}>
                           {t(label)}
                        </Button>
                     ))}
                  </nav>
               )}
               {originalTaskHref && <div className="mt-4 flex items-center gap-3 text-muted-foreground">
                  <Button size="xs" variant="outline" asChild>
                     <a href={originalTaskHref}><ArrowUpRight aria-hidden="true" />{t('viewOriginalTask')}</a>
                  </Button>
               </div>}
               {status}
               {children}
               {detail && <div className={show('overview') ? 'mt-6' : 'hidden'}><DetailNotices detail={detail} /></div>}
               {data && (detail?.parentLane || parent && actionKey) && <div className={show('overview') ? 'mt-8' : 'hidden'}>
                  <ParentAssignments key={JSON.stringify([actionKey, sort])} target={target}
                     lane={inputReady ? detail?.parentLane : undefined} data={data} linkFor={linkFor}
                     summaryUnavailable={inputReady && detail?.unavailable?.includes('currentBoardSummary')}
                     actions={actions} controlVersion={controlVersion} refresh={refresh} onDenied={onDenied} sort={sort} refreshVersion={refreshVersion}
                     snapshotSequence={detail?.parentSnapshotSequence} />
               </div>}
               {detail && card && data && <>
                  {detail.delivery && <div className={show('delivery') ? undefined : 'hidden'}><StandaloneDeliveryEvidence delivery={detail.delivery} selectedRun={selectedRun} target={target} data={data} /></div>}
                  {card.kind !== 'parent' && (!selectedRun || selectedRun === card.run_id) &&
                     <div className={show('activity') ? undefined : 'hidden'}>{activityFallback ? <p role="status">{t('activityUnavailable')}</p> :
                        <LiveActivity key={JSON.stringify([target.task_source, target.root_task_id, target.task_id, card.run_id])} data={data} target={target} onMissing={onMissing} />}</div>}
                  {card.kind !== 'parent' && selectedRun && <div className={show('activity') ? undefined : 'hidden'}><WorkerActivitySummary observation={detail.workerObservation} /></div>}
               </>}
               {data && (card || actionKey) && <div className={show('overview') ? 'mt-8' : 'hidden'}>
                  <Assignment key={actionKey} target={target} card={inputCard} data={data} progress={detail?.inputProgress}
                     selectedRevision={detail?.executionHandoff?.selected_revision} run={selectedRun}
                     actions={actions && (!selectedRun || selectedRun === inputCard?.run_id)} controlVersion={controlVersion} refresh={refresh}
                     refreshVersion={refreshVersion} snapshotSequence={snapshotSequence} onDenied={onDenied} />
               </div>}
               {detail && card && data && <>
                  {card.kind !== 'parent' && <>
                     <div className={show('overview') ? undefined : 'hidden'}><ExecutionResultPanel result={detail.executionResult} running={detail.runs.find((r) => r.run_id === selectedRun)?.state === 'running'} /></div>
                     <div className={show('delivery') ? 'mt-8' : 'hidden'}><Handoffs detail={detail} linkFor={linkFor} /></div>
                     <section aria-label={t('runEvidence')} className={show('evidence') ? 'mt-8 border-t border-border/60 pt-4 text-sm' : 'hidden'}>
                        {selectedRun ? <RunEvidence key={selectedRun} run={selectedRun} detail={detail} data={data}
                           target={target} linkFor={linkFor} onDenied={onDenied} />
                           : <EffectiveUsage data={data} target={target} onDenied={onDenied} />}
                     </section>
                  </>}
               </>}
            </div>
         </article>
         {card && <aside aria-label={t('taskProperties')} className="shrink-0 border-t bg-container px-5 py-6 lg:h-full lg:w-80 lg:overflow-y-auto lg:border-t-0 lg:border-l">
            <IssuePropertiesPanel card={card} parentHref={linkFor({ task_source: card.task_source, root_task_id: card.root_task_id, task_id: card.root_task_id })}>
               <CopyLink key={selectedRun} href={linkFor({ ...target, run_id: selectedRun })} />
            </IssuePropertiesPanel>
         </aside>}
      </div>
   );
}
