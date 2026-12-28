import { useEffect, useState } from 'react';
import { BoardRequestError, type WorkbenchData } from '@/data/board-data';
import type { Card } from '@/model/board-model';
import { Button } from '@/components/ui/button';
import { WorkbenchError, type MessageKey } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import { readContextManifest, type ContextAttempt, type ContextManifest } from '@/data/task-data';
import { evidenceLabel } from '@/model/worker-evidence';

const groups = [
   ['contract_and_inputs', 'contextContractInputs'],
   ['current_stage', 'contextStage'],
   ['historical_handoff', 'contextHistory'],
] as const;

const materials: Record<string, MessageKey> = {
   worker_contract: 'contextContract', input_snapshot: 'contextSnapshot', input_offer: 'contextOffer',
   controller_profile: 'contextProfile', dependency_manifest: 'contextDependencies', answered_questions: 'contextAnswers',
   host_check_receipt: 'contextReceipt', prior_feedback: 'contextFeedback', worker_handoff: 'contextHandoff',
   handoff_delta: 'contextDelta',
};
const reasons: Record<string, MessageKey> = {
   not_applicable: 'notApplicable', context_budget_exceeded: 'contextOverBudget',
};
const dispatchStates: Record<string, MessageKey> = {
   open: 'workerDispatchOpen', applied: 'workerDispatchApplied', not_issued: 'workerDispatchNotIssued',
   rejected: 'workerDispatchRejected', unknown: 'unknown',
};
const dispatchReasons: Record<string, MessageKey> = {
   AUTH_BLOCKED: 'workerAuthRequired', PROVIDER_QUOTA_EXHAUSTED: 'workerQuotaLimited',
   EXECUTION_UNKNOWN: 'workerExecutionUnverified', INPUT_DELIVERY_UNKNOWN: 'workerInputDeliveryUnknown',
   UNSUPPORTED_CAPABILITY: 'workerCapabilityUnavailable', CODEX_APP_UNSUPPORTED: 'workerCapabilityUnavailable',
   EXECUTABLE_UNAVAILABLE: 'selectionMissing', SANDBOX_UNAVAILABLE: 'workerSandboxUnavailable',
   PROVIDER_EXECUTABLE_MISMATCH: 'selectionIdentity', PROVIDER_PROBE_FAILED: 'selectionProbeFailed',
   PROVIDER_PROBE_TIMEOUT: 'selectionProbeTimeout', LAUNCH_FAILED: 'workerLaunchFailed',
};

function measured(n?: number): n is number {
   return n != null && Number.isSafeInteger(n) && n >= 0;
}

function AttemptMaterials({ row, limit, traceHref }: { row: ContextAttempt; limit: number; traceHref: string }) {
   const { t, formatNumber, formatList } = useLocale();
   const label = (kind: string) => t(evidenceLabel(materials, kind) ?? 'unknown');
   const bytes = (n?: number) => measured(n) ? formatNumber(n) + ' B' : t('unknown');
   const state = row.dispatch_state == null || row.dispatch_state === '' ? undefined : evidenceLabel(dispatchStates, row.dispatch_state) ?? 'unknown';
   const reason = row.dispatch_reason == null || row.dispatch_reason === '' ? undefined : evidenceLabel(dispatchReasons, row.dispatch_reason) ?? 'unknown';
   const header = <>
      <p className="font-medium">{t('contextRevision', { revision: measured(row.selected_input_revision) ? row.selected_input_revision : t('unknown') })}
         {' · '}<a className="underline underline-offset-2" href={traceHref}>
            {t('workerDispatchTrace', { event: String(row.dispatch_event_id) })}
         </a>
      </p>
      {state && <p>{t('workerDispatchState', { state: t(state) })}</p>}
      {reason && <p>{t('workerDispatchReason', { reason: t(reason) })}</p>}
   </>;
   if (groups.every(([key]) => !row.groups[key].length)) return <>
      <div className="space-y-1">{header}</div>
      <p>{t('evidenceUnavailable')}</p>
   </>;
   const diff = row.diff;
   // Included and omitted items already appear in added and removed.
   const replaced = diff?.changed?.filter(item => item?.change === 'replaced').map(item => item.kind);
   return <>
      <div className="space-y-1">
         {header}
         <p>{t('contextBytes', { size: bytes(row.known_bytes), limit: bytes(limit) })}</p>
         {!!row.missing_bytes_items?.length && <p className="text-muted-foreground">
            {t('contextUnmeasured', { items: formatList(row.missing_bytes_items.map(label)) })}
         </p>}
      </div>
      {diff && <div className="space-y-1 rounded bg-muted/50 p-2">
         <h4 className="font-medium">{t('contextCompared', { attempt: diff.compared_to_attempt })}</h4>
         {!!diff.added?.length && <p>{t('contextAdded', { items: formatList(diff.added.map(label)) })}</p>}
         {!!diff.removed?.length && <p>{t('contextRemoved', { items: formatList(diff.removed.map(label)) })}</p>}
         {!!replaced?.length && <p>{t('contextReplaced', { items: formatList(replaced.map(label)) })}</p>}
      </div>}
      {groups.map(([key, title]) => {
         const items = row.groups[key];
         if (!items.length) return null;
         return <div key={key}>
            <h4 className="font-medium">{t(title)}</h4>
            <ul className="divide-y">
               {items.map((item, index) => <li key={index} className="flex flex-wrap items-baseline justify-between gap-x-3 gap-y-1 py-1.5">
                  <span>{label(item.kind)} <span className="text-muted-foreground">· {t(item.required ? 'contextRequired' : 'contextOptional')}</span></span>
                  {item.included ? <span className="tabular-nums">{t('contextIncluded')} · {bytes(item.bytes)}</span>
                     : <span className="text-amber-700 dark:text-amber-400">{t('contextOmitted')} · {t(evidenceLabel(reasons, item.reason) ?? 'unknown')}</span>}
               </li>)}
            </ul>
         </div>;
      })}
   </>;
}

function Manifest({ page, error, data, card }: { page?: ContextManifest; error?: MessageKey; data: WorkbenchData; card: Card }) {
   const { t, formatNumber } = useLocale();
   const [selected, select] = useState<number>();
   if (!page) return <p role="status">{t(error ?? 'workerEvidenceLoading')}</p>;
   const rows = page.attempts ?? [];
   const active = rows.find(row => row.dispatch_event_id === selected) ?? rows.at(-1);
   const rejected = page.rejections ?? [];
   if (!active && !rejected.length) return <p>{t('contextEmpty')}</p>;
   return <>
      {rejected.map(row => <p key={row.event_id} className="rounded border border-amber-500/50 p-2 text-amber-800 dark:text-amber-300">
         {t('contextRejected', { attempt: row.attempt, size: formatNumber(row.bytes) + ' B', limit: formatNumber(row.limit_bytes) + ' B' })}
         {' · '}{row.code} · Trace #{row.event_id}
      </p>)}
      {active && <>
         <div className="flex flex-wrap gap-1.5">
            {rows.map(row => <Button key={row.dispatch_event_id} size="xs" type="button"
               variant={active === row ? 'secondary' : 'outline'} aria-pressed={active === row}
               onClick={() => select(row.dispatch_event_id)}>
               {t('workerAttempt', { attempt: row.attempt })}
            </Button>)}
         </div>
         <AttemptMaterials row={active} limit={page.limit_bytes} traceHref={data.taskReadHref(card, '/trace', {
            trace_version: '1', run_id: card.run_id!, event_id: String(active.dispatch_event_id),
         })} />
         <p className="text-muted-foreground">{t('contextScope')}</p>
      </>}
   </>;
}

export function WorkerContext({ data, card }: { data: WorkbenchData; card: Card }) {
   const { t } = useLocale();
   const [open, setOpen] = useState(false);
   const [result, setResult] = useState<{ card: Card; page?: ContextManifest; error?: MessageKey }>();
   useEffect(() => {
      if (!open) return;
      const controller = new AbortController();
      readContextManifest(data, card, controller.signal).then(page => {
         if (!controller.signal.aborted) setResult({ card, page });
      }, error => {
         if (controller.signal.aborted) return;
         const denied = error instanceof BoardRequestError && (error.status === 401 || error.status === 403);
         setResult({ card, error: denied ? 'workerEvidenceDenied'
            : error instanceof WorkbenchError && error.messageKey === 'runBindingChanged' ? 'runBindingChanged' : 'evidenceUnavailable' });
      });
      return () => controller.abort();
   }, [open, data, card]);
   const current = result?.card === card ? result : undefined;
   return <details className="min-w-0 rounded border bg-container/40 p-3 [overflow-wrap:anywhere]"
      onToggle={event => {
         setOpen(event.currentTarget.open);
         if (!event.currentTarget.open) setResult(undefined);
      }}>
      <summary className="cursor-pointer font-medium focus-visible:outline-2 focus-visible:outline-ring">{t('workerContext')}</summary>
      <div className="space-y-3 pt-3 text-xs">
         {open && <Manifest page={current?.page} error={current?.error} data={data} card={card} />}
      </div>
   </details>;
}
