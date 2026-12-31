import type { TaskDetail } from '@/data/task-data';
import { criterionResult } from '@/data/acceptance-data';
import type { Target } from '@/model/board-model';
import type { WorkbenchData } from '@/data/board-data';
import { localizedLabel, type MessageKey } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import { observedGuidance, receiptReminder, deliveryReportURL, type StandaloneDelivery } from '@/model/standalone-delivery';

const linkClass = 'underline underline-offset-2';
const recordClass = 'text-xs text-muted-foreground';

const worktreeStates: Record<string, MessageKey> = {
   archived: 'deliveryArchived',
   archiving: 'deliveryArchiving',
   restoring: 'deliveryRestoring',
   present: 'deliveryPresent',
   removed: 'deliveryRemoved',
};

const worktreeEvents: Record<string, MessageKey> = {
   worktree_archived: 'deliveryArchived',
   worktree_archive_intent: 'deliveryArchiving',
   worktree_restored: 'deliveryRestored',
   worktree_restore_intent: 'deliveryRestoring',
   worktree_removed: 'deliveryRemoved',
};

const productSources: Record<string, MessageKey> = {
   run_product_binding: 'deliveryRunBinding',
   task_product: 'deliveryProductRecord',
   host_git_finalization: 'deliveryHostFinalization',
};

const reportSources: Record<string, MessageKey> = {
   'issue.delivery_recorded': 'deliveryIssueRecord',
   historical_vcs: 'deliveryVCSRecord',
   historical_settlement: 'deliverySettlementRecord',
};

function EvidenceRow({ title, scope, children }: { title: string; scope?: string; children: React.ReactNode }) {
   return <div className="grid gap-1 py-3 sm:grid-cols-[11rem_minmax(0,1fr)] sm:gap-4">
      <dt className="font-medium">{title}{scope && <span className={`block break-all font-normal ${recordClass}`}>{scope}</span>}</dt>
      <dd className="min-w-0 space-y-1.5 break-words">{children}</dd>
   </div>;
}

export function StandaloneDeliveryEvidence({ detail, delivery, target, selectedRun, selectedProduct, selectedCommit, data }: {
   detail: TaskDetail; delivery: StandaloneDelivery;
   target: Target;
   selectedRun?: string;
   selectedProduct?: string;
   selectedCommit?: string;
   data: WorkbenchData;
}) {
   const { t, formatTime } = useLocale();
   const { local, reports } = delivery;
   const candidate = local?.run;
   const run = candidate && (!selectedProduct || selectedProduct === candidate.product_id) &&
      (!selectedCommit || !candidate.commit || selectedCommit === candidate.commit) ? candidate : undefined;
   const runScope = t('deliverySelectedRun', { run: selectedRun ?? t('unknown') });
   const source = local?.source_instance || t('unknown');
   const criteria = detail.acceptanceEvidence?.criteria?.filter(c => c.kind === 'command') ?? [];
   const outcomes = criteria.map(row => criterionResult(row, detail.card, detail.verifyAttempt, detail.executionResult?.base));
   const passed = outcomes.filter(state => state === 'passed').length;
   const applicable = new Set(criteria.flatMap((c, i) => outcomes[i] === 'passed' || outcomes[i] === 'failed' ? c.evidence?.receipt_id || [] : []));
   const history = run?.checks.filter(c => !run.product_id || c.product_id !== run.product_id || !criteria.some((row, i) =>
      row.criterion_id === c.criterion_id && row.evidence?.receipt_id === c.receipt_id && applicable.has(c.receipt_id) && outcomes[i] === c.state)) ?? [];
   const scoped = detail.remoteDelivery ?? [];
   const reminders = local?.delivery_reminders ?? [];
   const recorded = scoped.map(receipt => ({ receipt, reminder: receiptReminder(receipt) }));
   const sameObservation = (a: typeof reminders[number], b: typeof a) => a.target_ref === b.target_ref &&
      a.source_commit === b.source_commit && a.state === b.state && a.latest_observation?.observed_at === b.latest_observation?.observed_at &&
      a.latest_observation?.remote_head === b.latest_observation?.remote_head;
   const targets = [
      ...recorded.map(({ receipt, reminder }) => {
         const matches = reminders.filter(r => sameObservation(r, reminder));
         // Manual acceptance is a separate task dimension supplied by the reminder projection.
         if (matches.length === 1) reminder.manual_acceptance = matches[0].manual_acceptance;
         return { receipt, reminder };
      }),
      ...reminders.filter(r => !recorded.some(s => sameObservation(r, s.reminder)))
         .map(reminder => ({ receipt: undefined, reminder })),
   ];
   const disposition = local?.disposition;
   const last = disposition?.last_completion;
   const intent = disposition?.pending_intent;
   const cleanup = local?.cleanup;
   const worktreeState = disposition?.state ?? detail.acceptanceEvidence?.worktree;

   function eventLink(event: number) {
      const instance = local?.trace_source_instance;
      const href = data.taskReadHref(target, '/trace', {
         trace_version: '1', event_id: String(event),
         ...(instance && /^[a-f0-9]{64}$/.test(instance) && { source_instance: instance }),
      });
      return <a href={href} className={linkClass}>{t('deliveryEvent', { event: String(event) })}</a>;
   }

   return <section className="mt-8 rounded-md border px-4 py-3 text-sm" aria-labelledby="standalone-delivery-title">
      <h2 className="font-semibold" id="standalone-delivery-title">{t('deliveryEvidenceTitle')}</h2>
      <dl className="mt-1 divide-y divide-border">
         <EvidenceRow title={t('deliveryAcceptance')} scope={runScope}>
            <p>{applicable.size ? t('deliveryPassedCount', { passed, total: criteria.length }) : t('deliveryChecksMissing')}</p>
            {criteria.map((row, i) => {
               const check = run?.checks.find(c => c.criterion_id === row.criterion_id && c.receipt_id === row.evidence?.receipt_id && !history.includes(c));
               return <div key={row.criterion_id}><p>{row.description || row.criterion_id} · {
                  t(outcomes[i] === 'passed' ? 'passed' : outcomes[i] === 'failed' ? 'failed' : 'criterionUnverified')}
                  {row.reason && ' · ' + row.reason}{row.evidence?.receipt_id && ' · ' + row.evidence.receipt_id}</p>
                  {check && <p className={recordClass}>{check.source_instance || source} · {formatTime(check.recorded_at)}
                     {check.dispatch_event_id != null && <> · {eventLink(check.dispatch_event_id)}</>}
                     {' · '}{t('deliveryProductRef', { product: check.product_id })}</p>}
               </div>;
            })}
            {history.length > 0 && <div className={recordClass}>
               <p>{t('deliveryHistoryChecks')}</p>
               {history.map((c, i) => <p key={i}>{[c.criterion_id, c.state, c.receipt_id, c.product_id].filter(Boolean).join(' · ')}</p>)}
            </div>}
            {run?.checks_passed != null && !history.length && <p className={recordClass}>
               {t('deliveryBatch')} · {t(run.checks_passed ? 'checksPassed' : 'checksFailed')}
               {!run.checks.length && ' · ' + t('criterionUnverified')}
               {run.checks_failure && ' · ' + run.checks_failure}
               {run.checks_event_id != null && <> · {source} · {formatTime(run.checks_at)} · {eventLink(run.checks_event_id)}</>}
            </p>}
         </EvidenceRow>
         <EvidenceRow title={t('deliveryTaskCommit')} scope={runScope}>
            <p>{run?.commit ? <code className="break-all">{run.commit}</code> : t(run ? 'deliveryCommitMissing' : 'deliveryUnavailable')}</p>
            {run?.product_id && <p className={`break-all ${recordClass}`}>{t('deliveryProductRef', { product: run.product_id })}</p>}
            {run?.product_source && (run.product_id || run.product_event_id != null) && <p className={recordClass}>
               {localizedLabel(productSources, run.product_source, t)} · {source} · {formatTime(run.product_at)}
               {run.product_event_id != null && <> · {eventLink(run.product_event_id)}</>}
            </p>}
         </EvidenceRow>
         <EvidenceRow title={t('deliveryExternal')} scope={t('deliveryTaskScope')}>
            {targets.length > 0 && <div className="mb-2 space-y-2 rounded border p-2 text-xs">
               <p className="font-medium">{t('deliveryTargetBranch')}</p>
               <p className={recordClass}>{t('deliveryRemoteAncestryNote')}</p>
               <ul className="space-y-1.5">
                  {targets.map(({ receipt, reminder }, idx) => {
                     if (reminder.source_commit && (run?.commit || selectedCommit) && reminder.source_commit !== (selectedCommit ?? run?.commit)) {
                        return <li key={idx}>{reminder.target_ref} · {t('deliveryOtherCommit')}
                           {' · '}{t('criterionHistorical')} · {reminder.source_commit}
                           {reminder.latest_observation?.observed_at && ' · ' + formatTime(reminder.latest_observation.observed_at)}</li>;
                     }
                     const bound = !!receipt?.origin_sha256 && !!selectedProduct && receipt.product_id === selectedProduct &&
                        receipt.run_id === selectedRun && !!reminder.source_commit && reminder.source_commit === (selectedCommit ?? run?.commit);
                     const view = observedGuidance(reminder.state === 'verified' && !bound
                        ? { ...reminder, state: 'proof_unavailable', guidance: 'inspect_delivery_proof' } : reminder);
                     const manualKey: MessageKey = reminder.manual_acceptance === 'accepted'
                        ? 'deliveryManualAccepted'
                        : reminder.manual_acceptance === 'pending'
                           ? 'deliveryManualPending'
                           : reminder.manual_acceptance === 'not_required'
                              ? 'deliveryManualNotRequired'
                              : 'unknown';
                     return <li key={`${reminder.target_ref}-${idx}`} className="space-y-0.5">
                        <p className="font-medium">{reminder.target_ref} · {t(view.stateKey)}</p>
                        <p>{[receipt?.run_id, receipt?.product_id, receipt?.origin_sha256, reminder.source_commit].filter(Boolean).join(' · ')}</p>
                        <p>{t(view.guidanceKey)}{reminder.manual_acceptance && ' · ' + t(manualKey)}</p>
                        {!bound && <p>{t('deliveryScopeMissing')}</p>}
                        {reminder.latest_observation && <p className={recordClass}>
                           {t(!bound && observedGuidance(reminder).stateKey === 'deliveryRemoteVerified'
                              ? 'deliveryContainmentAtObservation' : view.stateKey)}{reminder.latest_observation.remote_head && ' · ' + reminder.latest_observation.remote_head}
                           {reminder.latest_observation.observed_at && ' · ' + formatTime(reminder.latest_observation.observed_at)}
                        </p>}
                        {view.showLastVerified && reminder.last_verified && <p className={recordClass}>
                           {t('deliveryLastVerified')}{reminder.last_verified.remote_head && ' · ' + reminder.last_verified.remote_head}
                           {reminder.last_verified.observed_at && ' · ' + formatTime(reminder.last_verified.observed_at)}
                        </p>}
                     </li>;
                  })}
               </ul>
            </div>}
            {!targets.length && <p>{t(Array.isArray(local?.delivery_reminders) && !local.offline ? 'deliveryTargetUndeclared' : 'deliveryTargetUnknown')}</p>}
            <p className={recordClass}>{t('deliveryExternalScope')}</p>
            <DeliveryReports reports={reports} data={data} target={target} />
         </EvidenceRow>
         <EvidenceRow title={t('deliveryWorktree')} scope={t('deliveryTaskScope')}>
            <p>{worktreeState && Object.hasOwn(worktreeStates, worktreeState) ? localizedLabel(worktreeStates, worktreeState, t) : t('deliveryUnavailable')}</p>
            {local?.offline && <p className={recordClass}>{source} · {t('deliveryLastObservation', { time: formatTime(local.observed_at) })}</p>}
            {intent && <p className={recordClass}>{source} · {formatTime(intent.at)} · {eventLink(intent.event_id)}</p>}
            {last && <p className={recordClass}>
               {localizedLabel(worktreeEvents, last.kind, t)} · {source} · {formatTime(last.at)} · {eventLink(last.event_id)}
            </p>}
            {!disposition?.state && worktreeState && <p>{t('deliveryStatusWorktree')}</p>}
            {worktreeState && !intent && !last && <p className={recordClass}>{source} · {t('deliveryNoOperationReceipt')}</p>}
            {cleanup ? <p className={recordClass}>
               {t('deliveryCleanupReceipt', { ref: cleanup.ingress_id })} · {localizedLabel({
                  accepted: 'deliveryCleanupAccepted', rejected: 'deliveryCleanupRejected',
                  failed: 'failed', pending: 'deliveryCleanupPending',
               }, cleanup.outcome, t)}
               {cleanup.reason && <> · <code>{cleanup.reason}</code></>}
               {' · '}{formatTime(cleanup.finished_at ?? cleanup.started_at)}
            </p> : <p className={recordClass}>{t(local?.cleanup === null ? 'deliveryCleanupMissing' : 'deliveryCleanupUnavailable')}</p>}
         </EvidenceRow>
      </dl>
   </section>;
}

export function DeliveryReports({ reports, data, target }: {
   reports: StandaloneDelivery['reports']; data: WorkbenchData; target: Target;
}) {
   const { t, formatTime } = useLocale();
   return <>
      {!!reports?.length && <p className={recordClass}>{t('deliveryPRScope')}</p>}
      {reports?.length ? <ul className="space-y-2">
         {reports.map((report) => {
            const href = deliveryReportURL(report.url);
            const destination = [report.provider, report.repository, [report.base, report.commit].filter(Boolean).join('@')].filter(Boolean).join(' · ');
            return <li key={report.source + '/' + report.ref}>
               <p>{report.actor ? t('deliveryReportedBy', { actor: report.actor }) : t('deliveryReporterUnknown')}
                  {destination && <> · <span className="break-all">{destination}</span></>}
                  {report.state && <> · {localizedLabel({ merged: 'deliveryMerged', open: 'deliveryOpen', closed: 'deliveryClosed' }, report.state, t)}</>}
               </p>
               {report.source === 'historical_vcs' && <p>{t('deliveryPRHead')}</p>}
               {report.source === 'historical_vcs' && report.state === 'merged' && report.commit &&
                  <p>{t('deliveryMergeCommit')} · {report.commit}</p>}
               {href && <p><a href={href} rel="noreferrer" className={`break-all ${linkClass}`}>{report.url}</a></p>}
               {report.error && <p className="whitespace-pre-wrap">{report.error}</p>}
               <p className={recordClass}>{localizedLabel(reportSources, report.source, t)} · {formatTime(report.at)} · {report.ref}</p>
            </li>;
         })}
      </ul> : <p>{t(reports ? 'deliveryReportsMissing' : 'deliveryUnavailable')}</p>}
      {!!reports?.length && <a className={`${recordClass} ${linkClass}`} href={data.taskReadHref(target, '/delivery-facts')}>{t('deliveryReportRecords')}</a>}
   </>;
}
