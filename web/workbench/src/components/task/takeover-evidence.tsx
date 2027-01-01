import { useState } from 'react';
import type { QuestionRef, WorkbenchData } from '@/data/board-data';
import { currentRunTrace, runEnvironmentRef, type ContextAttempt, type TaskDetail } from '@/data/task-data';
import type { MessageKey } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import { evaluateCardActions } from '@/model/board-model';
import { evidenceLabel, evidenceTime, positiveInt } from '@/model/worker-evidence';
import { QuestionDecision } from './task-actions';
import { WorkerEnvironment } from './worker-environment';
import { StallDiagnosis } from './stall-diagnosis';

export interface TakeoverSession {
   ready: boolean;
   cluster: boolean;
   control: boolean;
   answer: boolean;
   revision: number;
   onEvidenceDenied: (error: unknown) => void;
   contextSignal?: AbortSignal;
   snapshotSequence?: number;
   original?: string;
   occurrence?: string;
   showInputs: () => void;
}

function DecisionLookup({ detail, data, question }: { detail: TaskDetail; data: WorkbenchData; question: QuestionRef }) {
   const { t } = useLocale();
   const [open, setOpen] = useState(false);
   return <details onToggle={e => setOpen(e.currentTarget.open)}>
      <summary className="cursor-pointer font-medium">{t('takeoverQuestion')} · {question.id || question.occurrenceId}</summary>
      {open && <QuestionDecision data={data} target={detail.card} occurrenceId={question.occurrenceId}
         question={question} blocked={detail.card.raw_status === 'blocked'} />}
   </details>;
}

const commandStates: Record<string, MessageKey> = {
   pending: 'pending', dispatch_unknown: 'workerExecutionUnverified', acknowledged: 'takeoverCommandAck',
   failed: 'failed', superseded: 'takeoverCommandSuperseded',
};

export function TakeoverEvidence({ detail, data, row, session }: {
   detail: TaskDetail; data: WorkbenchData; row?: ContextAttempt; session: TakeoverSession;
}) {
   const { t, formatTime, formatList } = useLocale();
   const { card, selectedRun: run, uncertainty, recoveryEvent, inputProgress: inputs } = detail;
   if (run && run !== card.run_id) return null;
   const node = card.node ?? '';
   const owner = card.task_source;
   const nodeRef = node && owner && !node.includes(':') && owner !== data.localTaskSource() ? owner + ':' + node : node;
   const trace = currentRunTrace(detail);
   const bound = trace?.source_instance && !trace.gap && !trace.resync_required ? trace : undefined;
   const traceHref = (event: number) => run ? data.taskReadHref(card, '/trace', {
      trace_version: '1', run_id: run, event_id: String(event), ...(bound?.source_instance && { source_instance: bound.source_instance }),
   }) : undefined;
   const witness = bound?.events?.find(e => e.kind === 'worker_protocol_activity' && e.id === e.evidence_ref.event_id &&
      e.worker_activity && row && e.worker_activity.attempt === row.attempt && e.worker_activity.dispatch_id === row.dispatch_event_id &&
      e.id > row.dispatch_event_id && ['app_server', 'batch'].includes(e.worker_activity.transport) &&
      ['stream_started', 'stream_ended', 'started', 'waiting', 'completed', 'failed'].includes(e.worker_activity.phase));
   const environment = runEnvironmentRef(detail);
   const event = positiveInt(uncertainty?.event_id) ? uncertainty.event_id : recoveryEvent;
   const reason = card.raw_reason || card.reason;
   const executionUnknown = uncertainty?.execution === 'unknown' || reason === 'EXECUTION_UNKNOWN' ||
      reason === 'DISPATCH_UNKNOWN' || ['execution_unknown', 'dispatch_unknown'].includes(card.raw_status ?? '') || row?.dispatch_reason === 'EXECUTION_UNKNOWN';
   const inputUnknown = reason === 'INPUT_DELIVERY_UNKNOWN' || uncertainty?.code === 'INPUT_DELIVERY_UNKNOWN' ||
      inputs?.native_delivery_state === 'delivery_unknown';
   const allowed = evaluateCardActions(card, card, session.control);
   const actions: string[] = [];
   if (allowed.can_add_input) actions.push(t('appendInput'));
   if (allowed.can_resume) actions.push(t('resume'));
   if (allowed.can_stop) actions.push(t('stopTask'));
   if (session.answer && detail.questions?.length) {
      actions.push(t(session.control && detail.questions.some(q => q.resumeBinding) ? 'continueReview' : 'submitAnswer'));
   }
   const acknowledged = inputs?.native_ack_revision;
   const covered = inputs?.covered_revision;
   const questions = (detail.questions ?? []).filter(q => !session.occurrence || session.occurrence === q.occurrenceId);
   const instance = detail.executionResult?.node_instance;
   const command = detail.launchCommand;
   const noCoverage = positiveInt(acknowledged) && (covered == null || covered < acknowledged);
   return <div className="space-y-3 border-b pb-3">
      <p>{[card.task_id, card.node, run || t('takeoverRunMissing'), card.generation != null && t('generationSummary', { generation: card.generation }),
         card.product_id].filter(Boolean).join(' · ')}</p>
      <p>{t('takeoverNodeInstance', { instance: instance ?? t('unknown') })}</p>
      {!session.contextSignal?.aborted && <StallDiagnosis data={data} detail={detail} session={session} />}
      <p>{t('takeoverSource', { source: [trace?.source, trace?.source_instance].filter(Boolean).join(' · ') || t('unknown'),
         time: formatTime(evidenceTime(trace?.observed_at)) })}</p>
      {trace?.gap && <p>{t('timelineGap', { reason: trace.gap.reason, observed: formatTime(trace.gap.last_observed_at) })}</p>}
      {command && <p>{t('takeoverCommand', { kind: t(command.Kind === 'submit' ? 'takeoverSubmit' : command.Kind === 'resume' ? 'resume' : 'takeoverRecheck'), id: command.ID,
         state: t(evidenceLabel(commandStates, command.State) ?? 'unknown'), time: formatTime(evidenceTime(command.CreatedAt)) })}</p>}
      {executionUnknown && <p>{t(run ? 'takeoverExecutionUnknown' : 'takeoverLaunchUnknown')}</p>}
      {inputUnknown && <p>{t('takeoverInputUnknown')}</p>}
      {(executionUnknown || inputUnknown) && <p className="flex flex-wrap gap-2">
         {run && positiveInt(event) && <a className="underline" href={traceHref(event)}>{t('takeoverOriginalEvent', { event })}</a>}
         {session.original && <a className="underline" href={session.original}>{t('viewOriginalTask')}</a>}
      </p>}
      {witness ? <p>{t('takeoverWitness', { attempt: witness.worker_activity!.attempt })}{' · '}
         <a className="underline" href={traceHref(witness.id)}>Trace #{witness.id}</a>{' · '}{formatTime(witness.created_at)}</p>
         : <p>{t('takeoverWitnessMissing')}</p>}
      {run && environment && <a className="underline" href={data.taskReadHref(card, '/evidence', {
         section: environment.section, run_id: run, source_instance: environment.source_instance,
      })}>{t('takeoverRunEnvironment')}</a>}
      <WorkerEnvironment data={data} repo={detail.repository ?? ''} node={nodeRef} source={card.task_source} cluster={session.cluster || Boolean(nodeRef)}
         refreshVersion={session.revision} snapshotSequence={session.snapshotSequence} taskRun={{ task: card.task_id, run: run ?? '' }} />
      <p>{t('takeoverOperations', { actions: actions.length ? formatList(actions) :
         t(session.control || session.answer ? 'takeoverInspect' : 'boardReadOnly') })}</p>
      {inputs && <p>{t('takeoverRevisions', {
         stored: inputs.stored_revision ?? t('unknown'), selected: inputs.selected_revision ?? t('unknown'),
         prepared: inputs.prepared_revision ?? t('unknown'), offered: inputs.native_offered_revision ?? t('unknown'), ack: acknowledged ?? t('unknown'),
      })}</p>}
      {inputs?.delivery_mode === 'batch_next_run' && <p>{t('inputLaterRun')}</p>}
      {inputs?.delivery_mode === 'native' && <p>{t('inputNativeMode')}</p>}
      {!inputs && run && <p>{t('inputReceiptUnavailable')}</p>}
      {noCoverage && <p>{t('takeoverAcknowledged', { revision: acknowledged })}</p>}
      {positiveInt(inputs?.stored_revision) && run && <button type="button" className="underline" onClick={session.showInputs}>{t('takeoverInputTrail')}</button>}
      {questions.map(q => <DecisionLookup key={q.occurrenceId} detail={detail} data={data} question={q} />)}
      {!questions.length && session.occurrence && <DecisionLookup key={session.occurrence} detail={detail} data={data}
         question={{ id: '', occurrenceId: session.occurrence, runId: run, generation: card.generation ?? null }} />}
      {detail.acceptanceOccurrence && <p>{t(detail.productDecision ? 'takeoverProductRecorded' : 'takeoverProductPending',
         { product: detail.acceptanceOccurrence.product_id })} · {detail.acceptanceOccurrence.occurrence_id}
         {detail.productDecision && ' · ' + t('decisionEvidence', {
            receipt: detail.productDecision.receipt, time: formatTime(detail.productDecision.at),
         })}</p>}
   </div>;
}
