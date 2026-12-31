import { localizedLabel, type MessageKey, type Translate } from '../i18n/locale.ts';
import { messages } from '../i18n/messages.ts';

const statuses = {
   pending: 'pending', queued: 'phaseQueued', running: 'phaseRunning', launching: 'runLaunching',
   notifying: 'phaseNotifying', completed: 'completed', failed: 'failed', stopped: 'phaseStopped', passed: 'phasePassed',
   blocked: 'statusBlocked', settled: 'runSettled', waiting_input: 'phaseNeedsInput', awaiting_acceptance: 'phaseAwaitingAcceptance',
   reserved: 'statusReserved', retry_pending: 'statusRetryPending', preparing: 'statusPreparing', resuming: 'statusResuming',
   integrating: 'statusIntegrating', integration_conflict: 'statusIntegrationConflict', reconciling: 'statusReconciling',
   invalidated: 'statusInvalidated', invalidating: 'statusInvalidating', resetting: 'statusResetting', cancelled: 'statusCancelled',
   finished: 'statusFinished',
} as const satisfies Record<string, MessageKey>;

export function executionStatus(value: string, t: Translate) {
   return localizedLabel(statuses, value, t);
}

export const criterionKinds = { command: 'goalCommandCriterion', manual: 'goalManualCriterion',
   artifact: 'goalArtifactCriterion', metric: 'goalMetricCriterion',
} as const satisfies Record<string, MessageKey>;

const handoffWaits = {
   input_pending: 'handoffInputGap', review: 'waitForReviewVerdict', dependencies: 'topologyWaitDeps',
   waiting_parent_checkpoint_registration: 'waitingParentRegistration', graph_capacity: 'handoffGraphFull',
   node_capacity: 'handoffNodeFull', node_unavailable: 'handoffNodeUnavailable',
   scheduler: 'topologyWaitScheduler', observation_unknown: 'handoffObserve', stopped: 'handoffStopRequested',
} as const satisfies Record<string, MessageKey>;

export function handoffWait(value: string, t: Translate) {
   return localizedLabel(handoffWaits, value, t);
}

// These are the fixed next_step values emitted by the Go execution board.
// Preserve any new or custom server-provided guidance until it has a translation.
const nextStepKeys = [
   'topologyMonitorStatus', 'topologyWaitDeps', 'topologyWaitScheduler', 'topologyVerifyRetained',
   'waitForStop', 'waitForInvalidation', 'reconcileProducts',
   'deliveryInProgress', 'reviewProductAtOrigin', 'automaticConflictRepair',
   'waitForRepair', 'restoreHost', 'restoreHostPeriod',
   'inspectBlocker', 'reviewQuestion', 'waitForParent',
   'waitForVerification', 'monitorRun', 'monitorParent',
   'waitForCapacity', 'waitForUpstreamInputs', 'inspectMissingObservations',
   'reconcileAndRefreshChecks', 'reconcileExpiredExecution', 'returnFrozenResults',
   'verifyLoopback', 'waitForChecker', 'importHostReceipt',
   'continueWorker', 'refreshCheckPlan', 'reconcileHostReceipt',
   'inspectContinuationChecks', 'repairCandidate', 'waitForAcceptanceResults',
   'waitForReviewVerdict', 'waitForCurrentReview', 'waitForReviewDecision', 'decideReviewBudget',
] as const satisfies readonly MessageKey[];
const nextSteps = new Map<string, MessageKey>(nextStepKeys.map((key) => [messages[key][0], key]));

export function executionNextStep(value: string, t: Translate) {
   const key = nextSteps.get(value);
   return key ? t(key) : value;
}

export const topologyActivityLabels = { quiet: 'topologyQuiet', active: 'topologyActive', exited: 'topologyExited', unknown: 'unknown' } as const;
export const topologyProductLabels = { changed: 'topologyChanged', verified: 'topologyVerified', pending_verification: 'topologyPendingVerification' } as const;
