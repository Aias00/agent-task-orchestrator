import { executionStatus } from '@/execution-labels';
import { errorNotice, type Notice, type Translate } from '@/locale';
import { useLocale } from '@/locale-provider';
import { useLayoutEffect, useRef, useState } from 'react';
import { responsibleLabel, type WorkbenchData } from '@/board-data';
import type { Target } from '@/board-model';
import { readTimeline, readUsage, type TaskDetail, type Timeline, type TraceEvent } from '@/task-data';
import { Button } from '@/components/ui/button';
import { money } from '@/insights-data';
import { EffectiveUsage } from './usage-details';

import { ActivityFeed } from './activity-feed';
import { ContentBlocks } from './content-blocks';

export function CheckEvidence({ detail }: { detail: TaskDetail }) {
   const { t, formatTime, formatList } = useLocale();
   const { card, checks, selectedRun, registeredReceipt } = detail;
   const current = selectedRun && selectedRun === card.run_id;
   return (
      <section className="space-y-2">
         <h3 className="font-medium">{t('hostChecksAndRegistration')}</h3>
         {checks ? <ul className="space-y-1 text-xs break-all">
            <li>{checks.result ? (checks.result.passed ? t('checksPassed') : t('checksFailed')) : executionStatus(checks.state, t)} · {checks.check_id}</li>
            <li>{[
               checks.source_instance, checks.product_id,
               checks.generation == null ? undefined : t('generationSummary', { generation: String(checks.generation) }),
            ].filter(Boolean).join(' · ')}</li>
            {checks.result && <li>Trace #{checks.result.event_id} · {formatList(checks.result.receipt_ids ?? [])}</li>}
         </ul> : <p className="text-xs text-muted-foreground">{t('checkReceiptUnavailable')}</p>}
         {current && card.checks_passed_at && <p className="text-xs">{t('checksPassedTime', { time: formatTime(card.checks_passed_at) })}</p>}
         {registeredReceipt ? <p className="text-xs break-all">
            {t('parentReceipt', {
               receipt: registeredReceipt.receipt_id, time: formatTime(registeredReceipt.at), product: registeredReceipt.product_id,
               generation: registeredReceipt.generation == null ? t('unknown') : String(registeredReceipt.generation),
            })}
         </p> : current && card.root_task_id !== card.task_id && card.display_phase === 'passed' && (
            <p className="text-xs">{t('parentReceiptUnavailable', { time: formatTime(card.phase_since) })}</p>
         )}
         {current && card.display_phase === 'awaiting_parent_receipt' &&
            <p className="text-xs">{t('awaitingParentRegistration')}</p>}
      </section>
   );
}

export function RunEvidence({ run, detail, data, target, linkFor, onDenied }: {
   run: string;
   detail: TaskDetail;
   data: WorkbenchData;
   target: Target;
   linkFor: (target: Target) => string;
   onDenied: (error: unknown) => void;
}) {
   const { t, formatNotice, formatNumber } = useLocale();
   const [trace, setTrace] = useState<{ page: Timeline; events: TraceEvent[] }>();
   const [runPages, setRunPages] = useState<{ rows: TaskDetail['runs']; cursor: TaskDetail['nextUsageCursor'] }>();
   const [pagedUsage, setPagedUsage] = useState<Pick<TaskDetail, 'usage' | 'priceEstimate'>>();
   const [pending, setPending] = useState(false);
   const [message, setMessage] = useState<Notice>();
   const request = useRef<AbortController>(null);
   useLayoutEffect(() => () => request.current?.abort(), []);

   const timeline = trace?.page ?? detail.timeline;
   const events = trace?.events ?? detail.timeline?.events ?? [];
   const usage = detail.usage ?? pagedUsage?.usage;
   const priceEstimate = detail.usage ? detail.priceEstimate : pagedUsage?.priceEstimate;
   const runs = [...new Map([...detail.runs, ...(runPages?.rows ?? [])].map((row) => [row.run_id, row])).values()];
   const usageCursor = runPages ? runPages.cursor : detail.nextUsageCursor;

   async function load(kind: 'timeline' | 'usage') {
      if (request.current) return;
      const controller = new AbortController();
      request.current = controller;
      setPending(true);
      setMessage(undefined);
      try {
         if (kind === 'usage') {
            const page = await readUsage(data, target, controller.signal, usageCursor ?? undefined);
            if (controller.signal.aborted) return;
            const rows = page.runs ?? [];
            setRunPages({ rows: [...(runPages?.rows ?? []), ...rows], cursor: page.next_cursor });
            const selected = rows.find((row) => row.run_id === run);
            if (selected) setPagedUsage({ usage: selected, priceEstimate: page.price_estimates?.[run] });
         } else {
            const cursor = timeline?.resync_required ? undefined : timeline?.next_cursor || timeline?.checkpoint_cursor || undefined;
            const page = await readTimeline(data, target, run, controller.signal, cursor);
            if (controller.signal.aborted) return;
            const prior = !cursor || page.resync_required ? [] : events;
            const next = [...prior, ...page.events ?? []];
            setTrace({ page, events: [...new Map(next.map((event) => [event.evidence_ref.source_instance + ':' + event.id, event])).values()] });
         }
      } catch (error) {
         if (!controller.signal.aborted) {
            onDenied(error);
            setMessage(errorNotice(error, 'evidenceUnavailable'));
         }
      } finally {
         if (!controller.signal.aborted) {
            request.current = null;
            setPending(false);
         }
      }
   }

   const history = runs.find((row) => row.run_id === run);
   const status = history?.outcome || history?.state;
   const current = detail.card.run_id === run;
   const errors = [...new Set([history?.error_code, usage?.failure, detail.checks?.result?.failure,
      current ? detail.card.reason || detail.card.raw_reason : undefined].filter(Boolean))];
   const checkLog = detail.checks?.result;
   const logLines = checkLog ? [
      'Trace #' + checkLog.event_id + ' · ' + (checkLog.passed ? t('checksPassed') : t('checksFailed')),
      checkLog.failure,
      ...(checkLog.diagnostics ?? []).map((row) =>
         row.criterion_id + ' · #' + row.command_index + ' · ' + row.code + ' · ' + t('exitStatus', { code: String(row.returncode) })),
   ].filter(Boolean) : [];
   const fields = [
      [t('input'), usage?.input_tokens], [t('output'), usage?.output_tokens], [t('total'), usage?.total_tokens],
      [t('cacheRead'), usage?.cache_read_tokens], [t('cacheWrite'), usage?.cache_write_tokens], [t('reasoning'), usage?.reasoning_tokens],
   ] as const;

   return (
      <div className="space-y-5">
         <nav aria-label={t('selectRun')} className="flex flex-wrap gap-1.5">
            {runs.map(({ run_id }) => (
               <Button key={run_id} asChild size="xs" variant={run_id === run ? 'secondary' : 'outline'}>
                  <a href={linkFor({ ...target, run_id })} aria-current={run_id === run ? 'page' : undefined}>{run_id}</a>
               </Button>
            ))}
            {usageCursor != null && <Button size="xs" variant="outline" disabled={pending} onClick={() => void load('usage')}>{t('moreRuns')}</Button>}
         </nav>
         {status && <p className="text-xs">{t('runStatus', { status: executionStatus(status, t) })}</p>}
         <CheckEvidence detail={detail} />
         <ActivityFeed timeline={timeline} events={events}>
            <Button size="xs" variant="outline" disabled={pending} onClick={() => void load('timeline')}>
               {timeline?.resync_required ? t('reloadTrace') : timeline?.next_cursor ? t('moreEvents') : t('refreshTrace')}
            </Button>
         </ActivityFeed>
         <section className="space-y-2">
            <h3 className="font-medium">{t('tokenUsage')}</h3>
            {(usage?.provider || usage?.model) && <p className="text-xs">{[usage.provider, usage.model].filter(Boolean).join(' · ')}</p>}
            <dl className="grid grid-cols-2 gap-x-6 gap-y-1 text-xs sm:grid-cols-3">
               {fields.map(([label, value]) => <div key={label} className="flex gap-2"><dt>{label}</dt><dd>{value == null ? t('unknown') : formatNumber(value)}</dd></div>)}
            </dl>
            <p className="text-xs">{t('nativeCost', { cost: money(t, formatNumber, usage?.native_cost, usage?.currency) })}</p>
            <p className="text-xs">{t('estimatedPrice', {
               cost: money(t, formatNumber, priceEstimate?.amount, priceEstimate?.currency),
               version: priceEstimate && ' · ' + t('priceVersion', { version: priceEstimate.price_version }),
            })}</p>
            <EffectiveUsage data={data} target={target} onDenied={onDenied} />
         </section>
         <section className="space-y-2">
            <h3 className="font-medium">{t('restrictedLogs')}</h3>
            <p className="text-xs">{errors.length ? errors.join(' · ') : t('noErrorCodes')}</p>
            {detail.verification && <div className="space-y-1 break-words">
               <h4 className="text-xs font-medium">{t('verificationAttribution')}</h4>
               <p className="text-xs">{responsibleLabel(detail.verification.responsible, t)} · {detail.verification.reason} · {detail.verification.action}</p>
               <p className="text-xs">{t('verificationSummary', {
                  product: detail.verification.product_id, attempt: detail.verification.attempt,
                  revision: String(detail.verification.input_revision), event: String(detail.verification.event_id),
               })}</p>
               <ul className="divide-y rounded border text-xs">
                  {detail.verification.issues?.map((issue) => <li key={issue.criterion_id + ':' + issue.normalized_fingerprint} className="space-y-1 p-2">
                     <p>{issue.criterion_id} · {verificationLabel(issue.attribution, t)} · {responsibleLabel(issue.responsible, t)} · {issue.code}</p>
                     <p>{t('verificationIssue', { basis: issue.basis, reworks: issue.auto_reworks, rechecks: issue.environment_rechecks })}</p>
                     {issue.receipt_id && <p>{t('receiptSummary', { receipt: issue.receipt_id })}</p>}
                  </li>)}
               </ul>
            </div>}
            {logLines.length > 0 && <ContentBlocks blocks={[{ type: 'code', code: logLines.join('\n').slice(0, 2048) }]} />}
            <p className="text-xs text-muted-foreground">{t('processOutputUnavailable')}</p>
         </section>
         {message && <p role="status" className="text-xs">{formatNotice(message)}</p>}
      </div>
   );
}

function verificationLabel(attribution: string, t: Translate) {
   switch (attribution) {
      case 'implementation': return t('implementationIssue');
      case 'host_environment': return t('hostEnvironmentIssue');
      case 'unknown': return t('unknownAttribution');
      default: return attribution;
   }
}
