import { useLocale } from '@/i18n/locale-provider';
import type { MessageKey } from '@/i18n/locale';
import { activityToken, evidenceInt, evidenceLabel, evidenceTime, type WorkerActivityFact, type WorkerActivityObservation } from '@/model/worker-evidence';

const activityStates: Record<string, MessageKey> = {
   active: 'workerActive', live_quiet: 'workerQuiet', waiting_tool: 'workerWaitingTool', waiting_human: 'workerWaitingHuman',
   blocked: 'workerBlocked', exited: 'workerExited',
};
const bases: Record<string, MessageKey> = {
   provider_item: 'workerProviderItem', worker_output: 'workerOutputEvidence', worker_process: 'workerProcessEvidence',
   run_settlement: 'workerRunSettlement', process_exit: 'workerProcessExit', worker_finished: 'workerFinishEvidence',
   insufficient_evidence: 'workerActivityMissing', activity_gap: 'workerStreamGap', tool_end_unobserved: 'workerToolEndUnknown',
};
const coverage: Record<string, MessageKey> = {
   partial: 'workerCoveragePartial', open: 'workerCoverageOpen', complete: 'workerCoverageComplete',
   unavailable: 'workerActivityMissing',
};
const reasons: Record<string, MessageKey> = {
   provider_tool: 'workerWaitingTool', task_question: 'workerWaitingHuman', task_blocked: 'workerBlocked',
   worker_reported_blocker: 'workerReportedBlocker', provider_auth_required: 'workerAuthRequired',
   provider_quota: 'workerQuotaLimited', capability_unavailable: 'workerCapabilityUnavailable', execution_unverified: 'workerExecutionUnverified',
};
const steps: Record<string, MessageKey> = {
   observe: 'workerKeepObserving', inspect_trace: 'workerInspectTrace', answer_task_question: 'workerAnswerQuestion',
   inspect_status: 'workerInspectStatus', inspect_worker_blocker: 'workerInspectBlocker', inspect_provider_access: 'verifyWorkerLogin',
   inspect_provider_quota: 'checkWorkerQuota', inspect_worker_environment: 'inspectWorkerEvidence',
};
const tools: Record<string, MessageKey> = {
   command: 'workerCommandTool', mcp: 'workerMcpTool', dynamic: 'workerDynamicTool', file_change: 'workerFileTool',
   web_search: 'workerSearchTool', native_agent: 'workerNativeAgent',
};
const phases: Record<string, MessageKey> = {
   stream_started: 'workerStreamStarted', stream_ended: 'workerStreamEnded', gap: 'workerStreamGap',
   started: 'workerToolStarted', waiting: 'workerToolWaiting', completed: 'workerToolCompleted',
   failed: 'workerFailed', unknown: 'unknown',
};
const transports: Record<string, MessageKey> = {
   batch: 'codexBatch', app_server: 'codexAppServer',
};

export function WorkerEvent({ fact, event, at, references = true }: {
   fact?: WorkerActivityFact; event: number; at?: number | string; references?: boolean;
}) {
   const { t, formatTime } = useLocale();
   if (!fact || !evidenceInt(event) || !evidenceInt(fact.attempt) || !evidenceInt(fact.dispatch_id) || fact.dispatch_id >= event) return null;
   const transport = evidenceLabel(transports, fact.transport);
   const phase = evidenceLabel(phases, fact.phase);
   if (!transport || !phase) return null;
   const tool = evidenceLabel(tools, fact.tool);
   const timestamp = evidenceTime(at);
   const children = fact.tool === 'native_agent' && Array.isArray(fact.native_children)
      ? [...new Set(fact.native_children.slice(0, 8).filter(activityToken))] : [];
   return <span className="block [overflow-wrap:anywhere]">
      {t(transport)} · {t('workerAttempt', { attempt: fact.attempt })} · {tool && t(tool) + ' · '}{t(phase)}
      {references && <>
         {' · '}{t('workerDispatch', { event: fact.dispatch_id })} · Trace #{event}
         {timestamp && ' · ' + formatTime(timestamp)}
      </>}
      {tool && activityToken(fact.call) && <span className="block">{t('workerCallRef', { ref: fact.call })}</span>}
      {children.length > 0 && <span className="block">{t('workerChildRefs', { refs: children.join(', ') })}</span>}
   </span>;
}

export function WorkerActivitySummary({ observation }: { observation?: WorkerActivityObservation }) {
   const { t, formatTime } = useLocale();
   const state = observation?.worker_activity;
   const at = evidenceTime(observation?.sampled_at);
   const ready = state && at;
   const reason = ready ? evidenceLabel(reasons, state.reason ?? state.waiting_for) : undefined;
   const recent = state?.recent?.fact?.attempt === state?.attempt ? state?.recent : undefined;
   const waiting = state?.state === 'waiting_tool' && state.waiting?.fact?.attempt === state.attempt ? state.waiting : undefined;
   const latestTool = evidenceLabel(tools, (waiting ?? recent)?.fact?.tool);
   const basis = evidenceLabel(bases, state?.basis);
   const next = evidenceLabel(steps, state?.next_step);
   return <details className="mt-6 min-w-0 rounded border bg-container/40 p-3 text-sm">
      <summary className="cursor-pointer font-medium focus-visible:outline-2 focus-visible:outline-ring">
         {t('workerActivityEvidence')} · {ready ? t(evidenceLabel(activityStates, state.state) ?? 'unknown') : t('unknown')}
         {ready && observation.current === false && ' · ' + t('lastSample')}
         {ready && latestTool && ' · ' + t(latestTool)}
         {ready && ' · ' + formatTime(at)}
      </summary>
      <div className="space-y-2 pt-2 text-xs">
         {ready ? <>
            <p>Watchdog · {t('workerSampleTime', { at: formatTime(at) })}</p>
            <p>{[basis && t(basis), t(evidenceLabel(coverage, state.coverage) ?? 'unknown')].filter(Boolean).join(' · ')}</p>
            {state.state === 'live_quiet' && <p>{t('quietProcessOnly')}</p>}
            {reason && <p>{t('workerWaitReason', { reason: t(reason) })}</p>}
            {next && <p>{t('workerNextStep', { step: t(next) })}</p>}
            {state.coverage === 'open' && typeof state.pending_tools === 'number' &&
               Number.isInteger(state.pending_tools) && state.pending_tools >= 0 && state.pending_tools < 128 &&
               <p>{t('workerPendingTools', { count: state.pending_tools })}</p>}
            {waiting && <div><p className="font-medium">{t('workerWaitingCall')}</p>
               <WorkerEvent fact={waiting.fact} event={waiting.event_id} at={waiting.at} /></div>}
            {recent && recent.event_id !== waiting?.event_id && <div><p className="font-medium">{t('workerRecentCall')}</p>
               <WorkerEvent fact={recent.fact} event={recent.event_id} at={recent.at} /></div>}
         </> : <p>{t('workerActivityMissing')}</p>}
      </div>
   </details>;
}
