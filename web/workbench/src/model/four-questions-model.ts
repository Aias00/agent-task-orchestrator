import { responsibleLabel } from '../data/board-data.ts';
import { executionNextStep, handoffWait } from './execution-labels.ts';
import type { MessageKey, Translate } from '../i18n/locale.ts';
import type { TaskDetail } from '../data/task-data.ts';

interface Answer {
   question: MessageKey;
   values: { text: string; taskId?: string }[];
   source?: string;
   at?: string | number | null;
}

const registrationGap = 'waiting_parent_checkpoint_registration';
const endedStates = ['passed', 'completed', 'failed', 'stopped', 'cancelled'];

export function fourQuestions(detail: TaskDetail, t: Translate): Answer[] {
   const { card, checkpoint, statusEvidence, registeredReceipt, timeline, selectedRun } = detail;
   const historical = Boolean(selectedRun && selectedRun !== card.run_id);
   const boardEvidence = { source: 'execution_board', at: card.last_observed_at };
   const guidance = detail.guidanceEvidence ?? boardEvidence;
   const active = !historical && !endedStates.includes(card.raw_status ?? '');
   const current = historical ? undefined : checkpoint;
   const upstream = current?.edges?.depends_on;
   const downstream = current?.edges?.depended_by;
   const upstreamWait = upstream?.filter((edge) => !edge.satisfied) ?? [];
   const downstreamWait = downstream?.filter((edge) => edge.task_id && !edge.satisfied &&
      !endedStates.includes(edge.status)) ?? [];
   const plannedWait = (card.waiting_for ?? []).map((edge) => ({
      text: edge.upstream_task_id ? edge.upstream_key || edge.upstream_task_id : t('unknown'),
      taskId: edge.upstream_task_id,
   }));
   const responsible = !historical && [card.responsible && responsibleLabel(card.responsible, t), card.node]
      .filter(Boolean).join(' · ');
   const terminal = timeline?.run_id === selectedRun ? timeline?.lifecycle?.terminal : undefined;
   const wait = current?.member.handoff?.wait || (current?.member.reason === 'INPUT_PENDING' ? 'input_pending' : undefined);
   // The board can report a technically verified candidate before registration.
   const product = !historical && (checkpoint?.member.product_id || registeredReceipt?.product_id ||
      (card.display_phase === 'passed' && card.product_id));
   const waitingRegistration = !historical && !product &&
      (checkpoint?.member.registration_gap === registrationGap || card.display_phase === 'awaiting_parent_receipt' ||
       (checkpoint && ['running', 'completed', 'settled'].includes(checkpoint.member.status) && terminal?.outcome === 'completed'));
   const terminalEvidence = terminal && { source: timeline?.source, at: terminal.settled_at };
   const nextStep = !historical && card.next_step && executionNextStep(card.next_step, t);

   let waiting: Answer = {
      question: 'questionWaitingOn',
      values: [{ text: active && nextStep ? nextStep : historical || detail.bindingUnavailable ? t('unknown') :
         card.raw_status && endedStates.includes(card.raw_status) ? t('none') : t('unknown') }],
      ...(!historical && (card.next_step ? guidance : statusEvidence)),
   };
   const observation = detail.workerObservation;
   const worker = observation?.worker_activity;
   const accessEvidence = detail.accessBlock?.evidence;
   const workerAuth = worker?.state === 'blocked' && worker.reason === 'provider_auth_required' && observation?.current !== false;
   if (!historical && (detail.accessBlock || workerAuth)) {
      waiting = { question: 'questionWaitingOn', values: [{ text: t(accessEvidence || workerAuth ? 'providerAccessWait' : 'accessWitnessMissing') }],
         ...(accessEvidence ? { source: [accessEvidence.source, accessEvidence.witness, 'Trace #' + accessEvidence.event_id].join(' · '), at: accessEvidence.at }
            : workerAuth ? { source: 'Watchdog', at: observation?.sampled_at } : statusEvidence) };
   } else if (wait === 'input_pending' || wait === 'stopped') {
      waiting = { ...waiting, values: [{ text: handoffWait(wait, t) }], ...current?.evidence };
   } else if (detail.verifyAttempt !== undefined && !historical) {
      const result = detail.checks?.result;
      const outcome = result ? t(result.passed ? 'passed' : 'failed') : detail.checks?.state === 'running' ? t('phaseRunning') : t('unknown');
      waiting = { ...waiting, values: [{ text: t('attemptCheckState', { attempt: detail.verifyAttempt ?? t('unknown'), state: outcome }) },
         { text: result ? nextStep || t('inspectCheckReceipt') : t('awaitAttemptReceipt') }],
         source: detail.checkSource ?? 'status / verify', at: undefined };
   } else if (wait && wait !== 'dependencies' && wait !== 'scheduler') {
      waiting = { ...waiting, values: [{ text: handoffWait(wait, t) }], ...current?.evidence };
   } else if (waitingRegistration) {
      waiting = { ...waiting, values: [{ text: t('waitingParentRegistration') }],
         ...(checkpoint?.member.registration_gap === registrationGap ? checkpoint.evidence :
            card.display_phase === 'awaiting_parent_receipt' ? boardEvidence : terminalEvidence) };
   } else if (active && !detail.guidanceEvidence && plannedWait.length &&
      !upstreamWait.some((edge) => edge.gap === registrationGap || edge.gap === 'input_pending')) {
      waiting = { ...waiting, values: plannedWait, ...boardEvidence };
   } else if (active && upstreamWait.length) {
      waiting = { ...waiting, ...checkpoint?.evidence, values: upstreamWait.map((edge) => ({
         text: edge.gap === registrationGap ? t('upstreamWaitingParentRegistration', { upstream: edge.child_key }) :
            edge.gap === 'input_pending' && edge.task_id ? (edge.child_key || edge.task_id) + ' · ' + t('handoffInputGap') :
            edge.task_id ? edge.child_key || edge.task_id : t('unknown'),
         taskId: edge.task_id,
      })) };
   }

   const delivered = product ? t('summaryProduct', { product }) :
      nextStep ? t('summaryCandidate', { step: nextStep }) : t('unknown');
   const deliveryEvidence = product
      ? checkpoint?.member.product_id ? checkpoint.evidence
         : registeredReceipt ? { source: 'parent_checkpoint', at: registeredReceipt.at } : boardEvidence
      : !historical && nextStep ? guidance : undefined;
   return [
      { question: 'questionHandling', values: [{ text: responsible || t('unknown') }],
         ...(!historical && (card.last_observed_at ? guidance : statusEvidence)) },
      waiting,
      { question: 'questionWaitingOnThis',
         values: downstreamWait.length ? downstreamWait.map((edge) => ({ text: edge.child_key || edge.task_id || t('unknown'), taskId: edge.task_id })) :
            [{ text: t(current?.edges ? 'none' : 'unknown') }], ...(current?.edges && current.evidence) },
      { question: 'questionDelivered', values: [
         { text: delivered },
         ...(product && checkpoint?.member.commit ? [{ text: t('commitSummary', { commit: checkpoint.member.commit }) }] : []),
         ...(product && card.run_id ? [{ text: t('summaryRun', { run: card.run_id }) }] : []),
      ], ...deliveryEvidence },
   ];
}
