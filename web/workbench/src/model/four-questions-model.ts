import { responsibleLabel } from '../data/board-data.ts';
import { executionNextStep } from './execution-labels.ts';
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
   const upstream = checkpoint?.edges?.depends_on;
   const downstream = checkpoint?.edges?.depended_by;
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
   // The board can report a technically verified candidate before registration.
   const product = !historical && (checkpoint?.member.product_id || registeredReceipt?.product_id ||
      (card.display_phase === 'passed' && card.product_id));
   const waitingRegistration = !historical && !product &&
      (checkpoint?.member.registration_gap === registrationGap || card.display_phase === 'awaiting_parent_receipt' ||
       (checkpoint && checkpoint.member.status !== 'passed' && terminal?.outcome === 'completed'));
   const terminalEvidence = terminal && { source: timeline?.source, at: terminal.settled_at };
   const nextStep = !historical && card.next_step && executionNextStep(card.next_step, t);

   let waiting: Answer = {
      question: 'questionWaitingOn',
      values: [{ text: active && nextStep ? nextStep : historical ? t('unknown') :
         card.raw_status && endedStates.includes(card.raw_status) ? t('none') : t('unknown') }],
      ...(!historical && (card.next_step ? guidance : statusEvidence)),
   };
   if (waitingRegistration) {
      waiting = { ...waiting, values: [{ text: t('waitingParentRegistration') }],
         ...(checkpoint?.member.registration_gap === registrationGap ? checkpoint.evidence :
            card.display_phase === 'awaiting_parent_receipt' ? boardEvidence : terminalEvidence) };
   } else if (active && !detail.guidanceEvidence && plannedWait.length && !upstreamWait.some((edge) => edge.gap === registrationGap)) {
      waiting = { ...waiting, values: plannedWait, ...boardEvidence };
   } else if (active && upstreamWait.length) {
      waiting = { ...waiting, ...checkpoint?.evidence, values: upstreamWait.map((edge) => ({
         text: edge.gap === registrationGap ? t('upstreamWaitingParentRegistration', { upstream: edge.child_key }) :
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
            [{ text: t(checkpoint?.edges ? 'none' : 'unknown') }], ...(checkpoint?.edges && checkpoint.evidence) },
      { question: 'questionDelivered', values: [
         { text: delivered },
         ...(product && checkpoint?.member.commit ? [{ text: t('commitSummary', { commit: checkpoint.member.commit }) }] : []),
         ...(product && card.run_id ? [{ text: t('summaryRun', { run: card.run_id }) }] : []),
      ], ...deliveryEvidence },
   ];
}
