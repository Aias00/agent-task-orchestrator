import type { Target } from '@/model/board-model';
import type { WorkbenchData } from '@/data/board-data';
import { localizedLabel, type MessageKey } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import { deliveryReminderGuidance, deliveryReportURL, type StandaloneDelivery } from '@/model/standalone-delivery';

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

const resultStates: Record<string, MessageKey> = { passed: 'passed', failed: 'failed' };

function EvidenceRow({ title, scope, children }: { title: string; scope?: string; children: React.ReactNode }) {
   return <div className="grid gap-1 py-3 sm:grid-cols-[11rem_minmax(0,1fr)] sm:gap-4">
      <dt className="font-medium">{title}{scope && <span className={`block break-all font-normal ${recordClass}`}>{scope}</span>}</dt>
      <dd className="min-w-0 space-y-1.5 break-words">{children}</dd>
   </div>;
}

export function StandaloneDeliveryEvidence({ delivery, target, selectedRun, data }: {
   delivery: StandaloneDelivery;
   target: Target;
   selectedRun?: string;
   data: WorkbenchData;
}) {
   const { t, formatTime } = useLocale();
   const { local, reports } = delivery;
   const run = local?.run;
   const runScope = t('deliverySelectedRun', { run: selectedRun ?? t('unknown') });
   const source = local?.source_instance || t('unknown');
   const latestChecks = new Map(run?.checks.map((check) => [check.criterion_id, check]));
   const criteria = run?.criteria?.length ? run.criteria : Array.from(latestChecks.keys(), (criterion_id) => ({ criterion_id, description: '' }));
   const passed = criteria.filter(({ criterion_id }) => latestChecks.get(criterion_id)?.state === 'passed').length;
   const disposition = local?.disposition;
   const last = disposition?.last_completion;
   const intent = disposition?.pending_intent;
   const cleanup = local?.cleanup;
   const worktreeState = disposition?.state;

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
            <p>{latestChecks.size ? t('deliveryPassedCount', { passed, total: criteria.length }) : t('deliveryChecksMissing')}
               {run?.checks_passed != null && <> · {t(run.checks_passed ? 'checksPassed' : 'checksFailed')}</>}
               {run?.checks_failure && <> · <code>{run.checks_failure}</code></>}
            </p>
            {run?.checks_event_id != null && <p className={recordClass}>{source} · {formatTime(run.checks_at)} · {eventLink(run.checks_event_id)}</p>}
            {!!criteria.length && <ul className="space-y-1">
               {criteria.map(({ criterion_id, description }) => {
                  const check = latestChecks.get(criterion_id);
                  return <li key={criterion_id}>
                     <span>{description || criterion_id}</span> · {check ? localizedLabel(resultStates, check.state, t) : t('deliveryNoReceipt')}
                     {description && <span className={`ml-1 ${recordClass}`}>({criterion_id})</span>}
                     {check && <div className={`break-all ${recordClass}`}>
                        {check.source_instance || source} · {formatTime(check.recorded_at)}
                        {check.receipt_id && <> · {t('deliveryReceipt', { ref: check.receipt_id })}</>}
                        {check.dispatch_event_id != null && <> · {eventLink(check.dispatch_event_id)}</>}
                        {' · '}{t('deliveryProductRef', { product: check.product_id || t('unknown') })}
                     </div>}
                  </li>;
               })}
            </ul>}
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
            {!!local?.delivery_reminders?.length && <div className="mb-2 space-y-2 rounded border p-2 text-xs">
               <p className="font-medium">{t('deliveryTargetBranch')}</p>
               <p className={recordClass}>{t('deliveryRemoteAncestryNote')}</p>
               <ul className="space-y-1.5">
                  {local.delivery_reminders.map((reminder, idx) => {
                     const view = deliveryReminderGuidance(reminder);
                     const manualKey: MessageKey = reminder.manual_acceptance === 'accepted'
                        ? 'deliveryManualAccepted'
                        : reminder.manual_acceptance === 'pending'
                           ? 'deliveryManualPending'
                           : reminder.manual_acceptance === 'not_required'
                              ? 'deliveryManualNotRequired'
                              : 'unknown';
                     return <li key={`${reminder.target_ref}-${idx}`} className="space-y-0.5">
                        <p className="font-medium">{reminder.target_ref} · {t(view.stateKey)}</p>
                        <p>{t(view.guidanceKey)} · {t(manualKey)}</p>
                        {reminder.latest_observation && <p className={recordClass}>
                           {t(view.stateKey)}{reminder.latest_observation.remote_head && ' · ' + reminder.latest_observation.remote_head}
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
            <p className={recordClass}>{t('deliveryExternalScope')}</p>
            {reports?.length ? <ul className="space-y-2">
               {reports.map((report) => {
                  const href = deliveryReportURL(report.url);
                  const destination = [report.provider, report.repository, [report.base, report.commit].filter(Boolean).join('@')].filter(Boolean).join(' · ');
                  return <li key={report.source + '/' + report.ref}>
                     <p>{report.actor ? t('deliveryReportedBy', { actor: report.actor }) : t('deliveryReporterUnknown')}
                        {destination && <> · <span className="break-all">{destination}</span></>}
                        {report.state && <> · {localizedLabel({ merged: 'deliveryMerged', open: 'deliveryOpen', closed: 'deliveryClosed' }, report.state, t)}</>}
                     </p>
                     {href && <p><a href={href} rel="noreferrer" className={`break-all ${linkClass}`}>{report.url}</a></p>}
                     {report.error && <p className="whitespace-pre-wrap">{report.error}</p>}
                     <p className={recordClass}>{localizedLabel(reportSources, report.source, t)} · {formatTime(report.at)} · {report.ref}</p>
                  </li>;
               })}
            </ul> : <p>{t(reports ? 'deliveryReportsMissing' : 'deliveryUnavailable')}</p>}
            {!!reports?.length && <a className={`${recordClass} ${linkClass}`} href={data.taskReadHref(target, '/delivery-facts')}>{t('deliveryReportRecords')}</a>}
         </EvidenceRow>
         <EvidenceRow title={t('deliveryWorktree')} scope={t('deliveryTaskScope')}>
            <p>{worktreeState && Object.hasOwn(worktreeStates, worktreeState) ? localizedLabel(worktreeStates, worktreeState, t) : t('deliveryUnavailable')}</p>
            {local?.offline && <p className={recordClass}>{source} · {t('deliveryLastObservation', { time: formatTime(local.observed_at) })}</p>}
            {intent && <p className={recordClass}>{source} · {formatTime(intent.at)} · {eventLink(intent.event_id)}</p>}
            {last && <p className={recordClass}>
               {localizedLabel(worktreeEvents, last.kind, t)} · {source} · {formatTime(last.at)} · {eventLink(last.event_id)}
            </p>}
            {disposition?.state && !intent && !last && !local?.observed_at && <p className={recordClass}>{source} · {t('deliveryNoOperationReceipt')}</p>}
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
