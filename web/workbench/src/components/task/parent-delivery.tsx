import { useEffect, useState } from 'react';
import { boardAccessAffected, invalidateBoardAccess, watchBoardAccess, type WorkbenchData } from '@/data/board-data';
import type { CheckpointMember, TaskDetail } from '@/data/task-data';
import { localizedLabel } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import { deliveryStatuses, type Target } from '@/model/board-model';
import { criterionKinds, executionStatus, handoffWait } from '@/model/execution-labels';
import { readParentDelivery } from '@/model/parent-delivery';
import { DeliveryReports } from './standalone-delivery';
import { TargetedRepair } from './targeted-repair';

const matches = { matched: 'handoffMatched', changed: 'handoffChanged', unknown: 'unknown' } as const;
type Delivery = Awaited<ReturnType<typeof readParentDelivery>>;

export function HandoffEvidence({ member, progress }: {
   member: CheckpointMember; progress?: TaskDetail['inputProgress'];
}) {
   const { t, formatTime } = useLocale();
   const h = member.handoff;
   if (!h) return null;
   const input = h.inputs;
   const current = input && progress?.stored_revision === input.stored_revision ? progress : undefined;
   const r = h.registration;
   return <div className="space-y-1.5 text-xs [overflow-wrap:anywhere]">
      {h.wait && <p className="font-medium">{handoffWait(h.wait, t)}</p>}
      {h.stage && <p>{h.stage} · {t('handoffProcess')} · {h.child_process === 'running' ? t('phaseRunning') : t('unknown')} · {formatTime(h.observed_at)}</p>}
      {input && input.stored_revision > 0 && <p>{[
         [t('inputStored'), input.stored_revision], [t('inputSelected'), input.selected_revision ?? current?.selected_revision],
         [t('inputPrepared'), input.prepared_revision ?? current?.prepared_revision], [t('inputCovered'), input.covered_revision],
      ].map(([label, revision]) => label + ' ' + (revision ?? t('unknown'))).join(' · ')}</p>}
      {h.base_commit && <p>{t('handoffIntegration')} · <code>{h.base_commit}</code></p>}
      {h.pin_state && <p>{t('handoffPins')} · {localizedLabel(matches, h.pin_state, t)}</p>}
      {!!h.pins?.length && <ol className="list-inside list-decimal space-y-1">
         {h.pins.map(pin => <li key={pin.task_id}>{pin.child_key} · {localizedLabel(matches, pin.state, t)}
            {pin.state === 'matched' && <details className="ml-4">
               <summary className="cursor-pointer">{pin.commit}</summary>
               <p>{pin.task_id} · {pin.run_id} · {t('handoffGeneration', { generation: pin.generation })}</p>
               <p>{pin.product_id}</p><p>tree · {pin.tree}</p>
            </details>}
         </li>)}
      </ol>}
      {r && <details>
         <summary className="cursor-pointer">{t('handoffManifest')} · {localizedLabel(matches, r.manifest_state, t)}</summary>
         <p>{t('registeredProduct', { receipt: r.receipt_id })} · {formatTime(r.at)}</p>
         <p>manifest_sha256 · {h.manifest_sha256 || t('unknown')}</p>
         <p>receipt.input_sha256 · {r.input_sha256 || t('unknown')}</p>
         {r.input_revision != null && <p>{t('inputProductRevision')} · {r.input_revision}</p>}
         {r.input_material_sha256 && <p>receipt.input_material_sha256 · {r.input_material_sha256}</p>}
      </details>}
      {h.checks?.map(check => <details key={check.criterion_id}>
         <summary className="cursor-pointer">{check.criterion_id} · {executionStatus(check.status, t)}
            {check.material_state && ' · ' + t('handoffMaterial') + ' · ' + localizedLabel(matches, check.material_state, t)}
         </summary>
         <p>{t('topologyCheckAttempt', { attempt: check.attempt })} · #{check.event_id} · {check.product_id}</p>
         <p>{t('receiptSummary', { receipt: check.receipt_id })}</p>
         <p>{t('handoffCheckBase')} · {check.base_commit}</p>
         {check.input_revision != null && <p>{t('inputProductRevision')} · {check.input_revision}</p>}
         {check.input_sha256 && <p>checks.input_sha256 · {check.input_sha256}</p>}
         {check.product_input_sha256 && <p>product.task_input.sha256 · {check.product_input_sha256}</p>}
      </details>)}
   </div>;
}

function RepairPreview({ delivery }: { delivery: Delivery }) {
   const { t, formatList } = useLocale();
   const { repair, members } = delivery;
   if (!repair) return null;
   const label = localizedLabel({
      integration_conflict: 'statusIntegrationConflict', review_changes_requested: 'reviewRequested',
      verification_environment: 'repairEnvironment', checks_failed: 'checksFailed',
   }, repair.kind, t);
   function names(items: { task_id: string }[] = []) {
      return formatList(items.flatMap(item => members.get(item.task_id)?.child_key ?? []));
   }
   return <section className="space-y-2 rounded border p-3">
      <h4 className="font-medium">{t('repairPreview')} · {label}</h4>
      {repair.failures?.map(failure => <div className="space-y-1.5" key={failure.criterion_id}>
         <p>{failure.criterion_id} · {failure.receipt_id}</p>
         {!failure.candidates?.length && <p>{t(failure.mapping === 'final_only' ? 'planFinalOnly' : 'repairUnmapped')}</p>}
         {failure.candidates?.map(candidate => {
            const key = members.get(candidate.member.task_id)?.child_key;
            if (!key) return null;
            const downstream = names(candidate.downstream), retained = names(candidate.retained);
            return <div key={candidate.member.task_id}>
               <p>{t('repairIfRebuilt', { member: key })}{downstream && ' · ' + t('repairDownstream', { names: downstream })}</p>
               {retained && <p>{t('repairRetained', { names: retained })}</p>}
            </div>;
         })}
      </div>)}
      {repair.truncated && <p>{t('repairTruncated')}</p>}
      {repair.reverify_final_after_rebuild && <p>{t('repairReverify')}</p>}
   </section>;
}

interface ParentDeliveryProps {
   data: WorkbenchData; detail: TaskDetail; target: Target; linkFor: (target: Target) => string;
}

function DeliveryEvidence({ delivery, data, target, linkFor }: ParentDeliveryProps & { delivery: Delivery }) {
   const { t, formatTime } = useLocale();
   const { overview, members, final, requirements, reports, notices, acceptance } = delivery;
   const capacity = overview.graph_capacity;
   const recordedPass = overview.status === 'completed' && final?.status === 'passed';
   const memberLink = (member: CheckpointMember) => member.task_id && <a className="underline underline-offset-2"
      href={linkFor({ ...target, task_id: member.task_id, run_id: member.run_id })}>{member.child_key || member.task_id}</a>;
   return <div className="divide-y text-sm [overflow-wrap:anywhere]">
      <div className="space-y-2 py-3">
         <p>{t('parentCheckpointSource')} · {executionStatus(overview.status || 'unknown', t)} · {formatTime(overview.updated_at)}
            {overview.control_epoch != null && ' · ' + t('parentControlEpoch', { epoch: overview.control_epoch })}</p>
         {capacity && <p>{t('handoffCapacity', { used: capacity.occupied, limit: capacity.max_parallel })}</p>}
         {[...members.values()].map(member => <details key={member.task_id}>
            <summary className="cursor-pointer">{member.child_key} · {executionStatus(member.status, t)}
               {member.handoff?.wait && ' · ' + handoffWait(member.handoff.wait, t)}</summary>
            <div className="my-2 space-y-1 border-l pl-3">
               {memberLink(member)}
               <HandoffEvidence member={member} />
            </div>
         </details>)}
      </div>
      <section className="space-y-2 py-3">
         <h4 className="font-medium">{t('finalAcceptance')} · {final ? executionStatus(final.status, t) : t('unknown')}</h4>
         {final && <p>{memberLink(final)} · {final.run_id || t('unknown')} · {t('handoffGeneration', { generation: final.generation })}</p>}
         {final?.product_id && <p className="text-xs">{final.product_id}</p>}
         <p>{t(delivery.aligned ? 'parentVersionMatched' : 'parentVersionUnknown')}</p>
         {acceptance?.review_configured && <p>{t('parentReview')} · {acceptance.review?.state || t('unknown')} · {formatTime(acceptance.review?.at)}</p>}
         {final && <HandoffEvidence member={final} />}
         <ul className="space-y-2">
            {requirements.map(row => <li key={row.id}>
               <p>{row.id} · {row.description}</p>
               <p className="text-xs">{localizedLabel(criterionKinds, row.kind ?? 'unknown', t)} · {row.final_evidence ?
                  executionStatus(row.final_evidence.status, t) + ' · ' + row.final_evidence.receipt_id :
                  t(row.kind === 'manual' ? 'criterionNoDecision' : 'criterionNoExecution')}</p>
               {row.final_evidence && !row.verified && overview.status === 'completed' &&
                  <p className="text-xs text-amber-700 dark:text-amber-300">{t('parentReceiptUnverified')}</p>}
               {row.contributions.map(c => <p className="text-xs text-muted-foreground" key={JSON.stringify([c.task_id, c.criterion_id])}>
                  {c.child_key} / {c.criterion_id} · {executionStatus(c.status, t)}
               </p>)}
            </li>)}
         </ul>
         <p className="font-medium">{t(delivery.evidenceComplete ? 'parentAcceptanceMatched' :
            recordedPass ? 'parentAcceptanceIncomplete' : 'parentAcceptancePending')}</p>
         <RepairPreview delivery={delivery} />
      </section>
      <section className="space-y-2 py-3">
         <h4 className="font-medium">{t('parentTarget')}</h4>
         <p>{t('parentTargetScope')}</p>
         <p className="text-xs text-muted-foreground">{t('deliveryExternalScope')}</p>
         <DeliveryReports reports={reports} data={data} target={target} />
      </section>
      <section className="space-y-2 py-3">
         <h4 className="font-medium">{t('parentWriteback')}</h4>
         {reports?.filter(report => report.error).map(report =>
            <p key={report.source + report.ref}>{t('parentReportedError')} · {report.ref} · {formatTime(report.at)} · {report.error}</p>)}
         <p>{t('parentWritebackScope')}</p>
      </section>
      <section className="space-y-2 py-3">
         <h4 className="font-medium">{t('parentNotice')}</h4>
         {notices?.length ? notices.map(n => <p key={n.id}>{localizedLabel(deliveryStatuses, n.state, t)} · {formatTime(n.updated_at)} · {n.id}</p>) :
            <p>{t('noticeUnknown')}</p>}
         <p className="text-xs text-muted-foreground">{t('parentNoticeScope')}</p>
      </section>
   </div>;
}

export function ParentDelivery(props: ParentDeliveryProps & { expanded: boolean; refresh: () => void }) {
   const { target, detail, data, expanded } = props;
   const { t } = useLocale();
   const [open, setOpen] = useState(false);
   const [result, setResult] = useState<{ detail: TaskDetail; delivery?: Delivery }>();
   const active = expanded || open;
   useEffect(() => {
      if (!active) return;
      const controller = new AbortController();
      const unsubscribe = watchBoardAccess(data, (_, owner) => {
         if (!boardAccessAffected(data, target.task_source, owner)) return;
         controller.abort();
         setResult(undefined);
      });
      void readParentDelivery(data, target, detail.card, controller.signal).then(delivery => {
         if (!controller.signal.aborted) setResult({ detail, delivery });
      }, error => {
         if (controller.signal.aborted) return;
         setResult({ detail });
         invalidateBoardAccess(data, error, target.task_source);
      });
      return () => { unsubscribe(); controller.abort(); };
   }, [data, target, detail, active]);
   const value = result?.delivery;
   return <section className="mt-6" aria-labelledby="parent-delivery-title">
      <h3 id="parent-delivery-title" className="font-medium">
         {expanded ? t('parentDelivery') : <button type="button" className="underline" aria-expanded={active}
            onClick={() => { setResult(undefined); setOpen(!open); }}>{t('parentDelivery')}</button>}
      </h3>
      {active && (result?.detail !== detail ? <p role="status">{t('loadingHandoff')}</p> : result.delivery ?
         <DeliveryEvidence {...props} delivery={result.delivery} /> : <p role="status">{t('parentReadUnavailable')}</p>)}
      {active && value?.link && value.repair && <TargetedRepair
         key={JSON.stringify([value.link.issue_id, value.overview.control_epoch, value.repair.run_id, value.repair.generation])}
         current={result?.detail === detail} data={data} delivery={value} link={value.link} target={target}
         refresh={() => { setResult(undefined); props.refresh(); }} />}
   </section>;
}
