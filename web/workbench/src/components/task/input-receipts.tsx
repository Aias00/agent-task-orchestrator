import { useEffect, useState } from 'react';
import { Button } from '@/components/ui/button';
import { isAccessDenied, type WorkbenchData } from '@/data/board-data';
import type { Target } from '@/model/board-model';
import type { InputProgress } from '@/data/insights-data';
import type { MessageKey } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import { evidenceInt, evidenceLabel, evidenceTime, positiveInt, type InputReceiptSurface } from '@/model/worker-evidence';

const stages: Record<string, MessageKey> = {
   selected: 'inputSelected', prepared: 'inputPrepared', offered: 'inputOffered',
   acknowledged: 'inputAcknowledged', native_rejected: 'inputNativeRejected',
   operator_reconciled: 'inputOperatorReconciled', provided: 'inputWorkerProvided', covered: 'inputCovered',
};
const rejection: Record<string, MessageKey> = {
   live_unsupported: 'inputLiveUnsupported', turn_not_steerable: 'inputTurnNotSteerable',
};
const delivery: Record<string, MessageKey> = {
   ...rejection, native_rejected: 'inputNativeRejected', operator_reconciled: 'inputOperatorReconciled',
   delivery_unknown: 'inputNativeUnknown', runtime_acknowledged: 'inputAcknowledged',
};
const modes: Record<string, MessageKey> = {
   batch_next_run: 'inputLaterRun', live_unsupported: 'inputLaterRun',
   native: 'inputNativeMode', verification: 'inputVerificationMode',
};
const recipients: Record<string, MessageKey> = { worker: 'worker', reviewer: 'reviewer' };

function productID(value: unknown): value is string {
   return typeof value === 'string' && /^product-[a-f0-9]{64}$/.test(value);
}

export function InputDeliverySummary({ progress, stored, selected }: {
   progress?: InputProgress; stored: number; selected?: number;
}) {
   const { t } = useLocale();
   const state = evidenceLabel(delivery, progress?.native_delivery_state);
   const mode = evidenceLabel(modes, progress?.delivery_mode);
   const offered = evidenceInt(progress?.native_offered_revision);
   const queued = mode === 'inputLaterRun' && progress?.pending === true && progress.stored_revision === stored &&
      typeof selected === 'number' && Number.isSafeInteger(selected) && selected >= 0 && stored > selected;
   return <>
      {state && offered && state !== 'inputAcknowledged' && <p className="text-xs">
         {t('inputReceiptStage', { revision: offered, stage: t(state) })}
         {state === 'inputTurnNotSteerable' || state === 'inputLiveUnsupported' ? ' · ' + t('inputNativeRejected') : null}
      </p>}
      {queued ? <p className="text-xs">{t('inputQueuedThrough', { first: selected + 1, last: stored })}</p>
         : stored > 0 && mode && <p className="text-xs text-muted-foreground">{t(mode)}</p>}
   </>;
}

export function InputReceiptHistory({ data, target, run, generation, product, current, active, refreshVersion, snapshotSequence, revision }: {
   data: WorkbenchData; target: Target; run: string; generation?: number | null; product?: string; current: boolean; active: boolean;
   refreshVersion: number; snapshotSequence?: number; revision: number;
}) {
   const { t, formatTime } = useLocale();
   const [open, setOpen] = useState(false);
   const [trail, setTrail] = useState<number[]>([]);
   const cursor = trail.at(-1);
   const request = JSON.stringify([target.root_task_id, target.task_id, run, generation, product, current, revision, refreshVersion, snapshotSequence, cursor]);
   const [result, setResult] = useState<{ data: WorkbenchData; request: string; page?: InputReceiptSurface; error?: MessageKey }>();
   useEffect(() => {
      if (!open || !active) return;
      const controller = new AbortController();
      void data.readInputReceipts(target, controller.signal, cursor).then((page) => {
         if (controller.signal.aborted) return;
         const bound = !current || page.task?.run_id === run && (page.task.generation ?? null) === (generation ?? null);
         setResult({ data, request, page: bound ? page : undefined });
      }, (error) => {
         if (!controller.signal.aborted) setResult({ data, request,
            error: isAccessDenied(error) ? 'workerEvidenceDenied' : 'inputReceiptUnavailable' });
      });
      return () => controller.abort();
   }, [data, open, active, request]);
   const loaded = result?.data === data && result.request === request ? result : undefined;
   const details = loaded?.page?.details;
   const stored = loaded?.page?.task?.inputs?.stored_revision;
   const coverage = loaded?.page?.task?.inputs?.coverage;
   const covered = coverage?.run_id === run && (!current || (coverage.generation ?? null) === (generation ?? null)) &&
      (!current || !product || coverage.product_id === product) && productID(coverage.product_id) &&
      evidenceInt(coverage.revision) && positiveInt(stored) && coverage.revision <= stored ? coverage : undefined;
   const seen = new Set<number>();
   const receipts = details?.input_receipts?.slice(0, 100).flatMap((row) => {
      const stage = evidenceLabel(stages, row.stage);
      if (row.run_id !== run || !stage || current && (row.generation ?? null) !== (generation ?? null) ||
          !evidenceInt(row.event_id) || seen.has(row.event_id) || !evidenceInt(row.revision) ||
          !positiveInt(stored) || row.revision > stored ||
          row.stage === 'covered' && (!productID(row.product_id) || current && product && product !== row.product_id)) return [];
      seen.add(row.event_id);
      return [{ ...row, stage }];
   });
   const next = details?.next_cursor;
   const canContinue = positiveInt(next) && next > (cursor ?? 0);
   return <details id={'receipts-' + target.task_id} className="min-w-0 rounded border p-2 text-xs [overflow-wrap:anywhere]"
      onToggle={(event) => {
         setOpen(event.currentTarget.open);
         if (!event.currentTarget.open) setResult(undefined);
      }}>
      <summary className="cursor-pointer font-medium focus-visible:outline-2 focus-visible:outline-ring">{t('inputReceiptHistory')}</summary>
      <div className="space-y-2 pt-2">
         <p>{t('inputReceiptRun', { run })}</p>
         {!loaded ? <p role="status">{t('workerEvidenceLoading')}</p> : loaded.error || !details
            ? <p role="status">{t(loaded.error ?? 'inputReceiptUnavailable')}</p> : <>
               {details.history_unavailable && <p role="status">{t('inputReceiptUnavailable')}</p>}
               {covered && <p>{t('inputRetainedCoverage', { revision: covered.revision, product: covered.product_id,
                  at: formatTime(evidenceTime(covered.recorded_at)) })}</p>}
               {receipts?.length ? <ul className="divide-y">
                  {receipts.map((row) => {
                     const at = evidenceTime(row.at);
                     const reason = row.stage === 'inputNativeRejected' && evidenceLabel(rejection, row.rejection);
                     const attempt = evidenceInt(row.attempt);
                     const dispatch = evidenceInt(row.dispatch_event_id);
                     const recipient = evidenceLabel(recipients, row.recipient);
                     return <li key={row.event_id} className="space-y-1 py-1.5">
                        <p>{t('inputReceiptStage', { revision: row.revision, stage: t(row.stage) })}{reason && ' · ' + t(reason)}</p>
                        <p className="text-muted-foreground">
                           {[t('workerAttempt', { attempt: attempt ?? t('unknown') }), recipient && t(recipient),
                              dispatch && dispatch < row.event_id && t('workerDispatch', { event: dispatch })].filter(Boolean).join(' · ')}
                           {' · '}<a className="underline" href={data.taskReadHref(target, '/trace', {
                              trace_version: '1', run_id: run, event_id: String(row.event_id),
                           })}>Trace #{row.event_id}</a>
                           {at && ' · ' + formatTime(at)}{row.stage === 'inputCovered' && ' · ' + row.product_id}
                        </p>
                     </li>;
                  })}
               </ul> : !details.history_unavailable && <p>{t('inputReceiptPageEmpty')}</p>}
            </>}
         {(trail.length > 0 || canContinue) && <nav aria-label={t('inputReceiptHistory')} className="flex flex-wrap gap-2">
            <Button type="button" size="xs" variant="outline" disabled={!trail.length}
               onClick={() => setTrail(trail.slice(0, -1))}>{t('previousPage')}</Button>
            <Button type="button" size="xs" variant="outline" disabled={!canContinue}
               onClick={() => { if (canContinue) setTrail([...trail, next]); }}>{t('nextPage')}</Button>
         </nav>}
      </div>
   </details>;
}
