import { useState } from 'react';
import { Assessments, useReviewRound } from './review-round';
import type { WorkbenchData } from '@/data/board-data';
import { criterionResult, type CriterionRow } from '@/data/acceptance-data';
import type { FrozenInstructions } from '@/data/insights-data';
import type { TaskDetail } from '@/data/task-data';
import type { MessageKey } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import { positiveInt } from '@/model/worker-evidence';

const resultLabels: Record<ReturnType<typeof criterionResult>, MessageKey> = {
   accepted: 'deliveryManualAccepted', passed: 'passed', failed: 'failed', historical: 'criterionHistorical', unverified: 'criterionUnverified', inapplicable: 'criterionInapplicable',
};

function Criterion({ id, description, kind, row, detail }: {
   id: string; description?: string; kind?: string; row?: CriterionRow; detail: TaskDetail;
}) {
   const { t } = useLocale();
   const { card, executionHandoff } = detail;
   const result = criterionResult(row, card, detail.verifyAttempt, detail.executionResult?.base);
   const proof = row?.evidence;
   const edges = detail.selectedRun === card.run_id ? detail.dependencies.filter(edge => edge.criterion_id === id) : [];
   const sources = Array.isArray(row?.provenance) ? row.provenance : [];
   return <li className="space-y-1 py-2">
      <p><strong>{description || id}</strong>{description && ' · ' + id}</p>
      <p>{t(kind === 'command' ? 'hostChecks' : kind === 'manual' ? 'criterionManual' : 'frozenCriteria')} · {t(resultLabels[result])}</p>
      {(!row || row.reason === 'no_evidence') && <p className="text-muted-foreground">{t(kind === 'command' ? 'criterionNoExecution' : 'criterionNoDecision')}</p>}
      {row?.reason && result !== 'accepted' && row.reason !== 'no_evidence' && <p>{t('criterionReason')} · {row.reason}</p>}
      {proof && <p>{[proof.source, proof.receipt_id, proof.run_id, proof.product_id,
         positiveInt(proof.event_id) && 'Trace #' + proof.event_id].filter(Boolean).join(' · ')}</p>}
      {edges.map(edge => <p key={edge.upstream_task_id || edge.upstream_key}>
         {t('criterionTransfer', { from: edge.upstream_key || edge.upstream_task_id, to: card.child_key || card.task_id,
            material: edge.expected_product || t('unknown') })} · {edge.pin?.product_id && edge.pin.run_id && edge.pin.generation != null
            ? t('transferPinned', { product: edge.pin.product_id }) : t('transferPlan')}
      </p>)}
      {sources.map((source, index) => {
         if (!source) return null;
         if (source.state === 'forbidden' || source.state === 'unavailable') return <p key={index}>{t(
            source.state === 'forbidden' ? 'criterionAccessDenied' : 'criterionAccessUnknown')}</p>;
         if (source.state === 'unknown' || source.state === 'invalid_binding') return <p key={index}>
            {t(source.state === 'unknown' ? 'criterionUnknownSource' : 'criterionInvalidSource')}</p>;
         if (source.task_id !== card.task_id) return null;
         if (source.kind === 'task_contract' && source.state === 'verified') return <p key={index}>
            {t('frozenInstructions')} · {source.spec_sha256}</p>;
         if (source.kind === 'worker_suggestion' && source.run_id === detail.selectedRun && positiveInt(source.event_id)) {
            return <p key={index}>{t('criterionSuggestion')} · Trace #{source.event_id}</p>;
         }
         if (source.kind !== 'input_revision' || !positiveInt(source.revision)) return null;
         const selected = source.state === 'verified' && executionHandoff && positiveInt(executionHandoff.dispatch_event_id) &&
            source.revision <= executionHandoff.selected_revision;
         return <div className="space-y-1" key={index}>
            <p>{t('criterionSaved', { revision: source.revision })} · {source.input_id} · {source.state}</p>
            {selected && <p>{t('criterionSelected', { event: executionHandoff.dispatch_event_id })}</p>}
            {source.covered_by_check === true && source.state === 'verified' && proof?.source === 'host_check' &&
               (result === 'passed' || result === 'failed') && <p>{t('criterionHostCoverage')}</p>}
         </div>;
      })}
      {(edges.length > 0 || sources.some(s => s?.kind === 'input_revision')) && <p className="text-muted-foreground">{t('criterionMaterialUse')}</p>}
   </li>;
}

export function ProductAcceptance({ detail, worker, data }: {
   detail: TaskDetail; worker?: FrozenInstructions; data: WorkbenchData;
}) {
   const { t } = useLocale();
   const { card, selectedRun, acceptanceEvidence: evidence } = detail;
   const frozen = worker?.acceptance;
   const rows = evidence?.criteria ?? [];
   const criteria = frozen ?? rows.map(row => ({ id: row.criterion_id, ...row }));
   const review = evidence?.review.summary;
   const [open, setOpen] = useState(false);
   const rounds = useReviewRound(open && !!review);
   const record = rounds.value?.record;
   const current = rounds.value?.position === 'current' && card.product_id && review?.product_id === card.product_id && review?.current === true &&
      (!review.group_id || review.complete === true) && !evidence?.review.historical ? record : undefined;
   const plans = selectedRun === card.run_id ? card.planned_handoffs ?? [] : [];

   const selected = selectedRun && selectedRun === card.run_id;
   return <details onToggle={e => { if (e.target === e.currentTarget) setOpen(e.currentTarget.open); }} id="product-acceptance" className="min-w-0 rounded border p-3 text-sm [overflow-wrap:anywhere]">
      <summary className="cursor-pointer font-medium">{t('productAcceptance')}</summary>
      <div className="mt-2 space-y-3 text-xs">
         <p>{[card.task_id, selectedRun, selected && card.product_id, selected && evidence?.review.commit,
            selected && card.generation != null && t('generationSummary', { generation: card.generation })].filter(Boolean).join(' · ')}</p>
         {!evidence && <p>{t(selectedRun && selectedRun !== card.run_id ? 'historicalHandoffsUnavailable' : 'criteriaUnavailable')}</p>}
         {!selectedRun && <p>{t('preDispatch')}</p>}
         {detail.unavailable.includes('handoffEvidence') && <p>{t('manifestUnavailable')}</p>}
         {plans.length > 0 && <section className="space-y-1">
            <p>{t('handoffCandidates')}</p>
            {plans.map((plan, i) => {
               const edge = detail.dependencies.find(d => d.upstream_key === plan.provider_child_key);
               const pin = edge?.pin;
               return <p key={i}>{t('criterionTransfer', { from: plan.provider_child_key, to: plan.consumer_child_key,
                  material: plan.deliverable || t('unknown') })} · {pin?.run_id && pin.product_id && pin.generation != null
                     ? t('downstreamBinding', { product: pin.product_id, run: pin.run_id, generation: pin.generation }) : t('transferPlan')}</p>;
            })}
            <p>{t('criterionMaterialUse')}</p>
         </section>}
         {criteria.length ? <ul className="divide-y" aria-label={t('frozenCriteria')}>{criteria.map(c => {
            const matches = rows.filter(row => row.criterion_id === c.id && (!c.kind || row.kind === c.kind) &&
               (!c.description || c.description === row.description));
            return <Criterion key={c.id} id={c.id} kind={c.kind} description={c.description} detail={detail}
               row={matches.length === 1 ? matches[0] : undefined} />;
         })}</ul> : <p>{t('criteriaUnavailable')}</p>}
         <section className="space-y-1">
            <h4 className="font-medium">{t('independentReview')}</h4>
            <p>{current?.verdict ? t('criterionVerdict', { verdict: current.verdict, round: current.round })
               : t(evidence?.reviewerConfigured ? 'criterionConfigured' : 'criterionReviewMissing')}</p>
            {evidence?.earlierReviews.map((r, i) => <p key={i}>{t('reviewPastReceipt', { round: r.round })} · {[r.product_id, r.run_id, r.receipt_id, r.verdict].filter(Boolean).join(' · ')}</p>)}
            {review?.receipt_id && <p>{t('receiptSummary', { receipt: review.receipt_id })}</p>}
            {review && !current && !evidence?.earlierReviews.some(r => r.group_id && r.group_id === review.group_id) && <p>
               {t(rounds.value?.position === 'historical' ? 'reviewPastReceipt' : 'reviewUnconfirmedReceipt', { round: record?.round ?? review.round ?? t('unknown') })}
               {' · '}{record?.verdict ?? review.verdict} · {record?.product_id ?? review.product_id}</p>}
            {current?.assessments ? <Assessments assessments={current.assessments} />
               : review && <p>{t('reviewBodyLimit')}</p>}
            {detail.reviewSelection && <button type="button" className="underline" onClick={() => {
               const panel = document.getElementById('task-review-evidence');
               if (panel instanceof HTMLDetailsElement) { panel.open = true; panel.querySelector('summary')?.focus(); }
            }}>{t('reviewDetails')}</button>}
         </section>
         <a className="underline" href={data.taskReadHref(card, '', {})}>{t('criterionSourceStatus')}</a>
      </div>
   </details>;
}
