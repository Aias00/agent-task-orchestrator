import { executionStatus } from '@/model/execution-labels';
import { errorNotice, type Notice, type Translate } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import { useLayoutEffect, useRef, useState } from 'react';
import { responsibleLabel, type WorkbenchData } from '@/data/board-data';
import type { Target } from '@/model/board-model';
import { readTimeline, readUsage, type TaskDetail, type Timeline, type TraceEvent } from '@/data/task-data';
import { Button } from '@/components/ui/button';
import { money } from '@/data/insights-data';
import { EffectiveUsage } from './usage-details';
import type { TakeoverSession } from './takeover-evidence';
import { WorkerContext } from './worker-context';

import { ActivityFeed } from './activity-feed';
import { ContentBlocks } from './content-blocks';

export function CheckEvidence({ detail }: { detail: TaskDetail }) {
   const { t, formatTime, formatList } = useLocale();
   const { card, checks, selectedRun, registeredReceipt, verifyAttempt, priorCheck, timeline } = detail;
   const current = selectedRun && selectedRun === card.run_id;
   const priorEvent = priorCheck?.result && timeline?.events?.find(event =>
      event.kind === 'checks_finished' && event.id === priorCheck.result?.event_id &&
      event.id === event.evidence_ref.event_id && event.evidence_ref.source_instance === priorCheck.source_instance);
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
         {priorCheck?.result && <p className="break-words text-xs">
            {t(verifyAttempt === null ? 'unboundCheckReceipt' : 'priorCheckReceipt', { attempt: priorCheck.attempt, result: t(priorCheck.result.passed ? 'passed' : 'failed') })}
            {' · '}{[priorCheck.source_instance, priorCheck.check_id, 'Trace #' + priorCheck.result.event_id,
               ...(priorCheck.result.receipt_ids ?? []), formatTime(priorEvent?.created_at)].filter(Boolean).join(' · ')}
         </p>}
         {current && verifyAttempt === undefined && card.checks_passed_at && <p className="text-xs">{t('checksPassedTime', { time: formatTime(card.checks_passed_at) })}</p>}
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

function sameTraceSource(first: Timeline, next: Timeline) {
   // The backend serializes an unavailable instance as an empty string.
   const missingGapInstance = next.gap?.reason === 'source_unavailable' &&
      (next.source_instance === '' || next.source_instance == null);
   return first.task_id === next.task_id && first.run_id === next.run_id &&
      first.source === next.source && first.generation === next.generation &&
      (first.source_instance === next.source_instance || missingGapInstance);
}

function canRetainTrace(previous: Timeline, update: Timeline) {
   return !previous.gap && !previous.resync_required && !update.resync_required &&
      (!update.gap || update.gap.reason === 'source_unavailable') && sameTraceSource(previous, update);
}

function mergeEvents(previous: TraceEvent[], incoming: TraceEvent[]) {
   const events = new Map(previous.map((event) => [event.id, event]));
   for (const event of incoming) events.set(event.id, event);
   return [...events.values()].sort((a, b) => a.id - b.id);
}

interface TraceState {
   detail: TaskDetail;
   page?: Timeline;
   display?: Timeline;
   events: TraceEvent[];
   keepContinuation: boolean;
}

export function RunEvidence({ run, detail, data, target, linkFor, onDenied, session }: {
   run: string;
   detail: TaskDetail;
   session: TakeoverSession;
   data: WorkbenchData;
   target: Target;
   linkFor: (target: Target) => string;
   onDenied: (error: unknown) => void;
}) {
   const { t, formatNotice, formatNumber } = useLocale();
   const [savedTrace, setTrace] = useState<TraceState>();
   const [usagePage, setUsagePage] = useState<Pick<TaskDetail, 'usage' | 'priceEstimate'> & {
      detail: TaskDetail; rows: TaskDetail['runs']; cursor: TaskDetail['nextUsageCursor'];
   }>();
   const [pending, setPending] = useState(false);
   const [message, setMessage] = useState<Notice>();
   const request = useRef<AbortController>(null);
   const latestTrace = useRef<TraceState>(undefined);
   const priorTrace = savedTrace?.detail === detail ? savedTrace : (savedTrace ?? latestTrace.current);
   let trace = priorTrace;
   if (trace?.detail !== detail) {
      const first = detail.timeline;
      // Use the fresh snapshot for status and retain pagination across refreshes
      // while the binding still matches, including during transient outages.
      const retained = trace?.page && first && (trace.keepContinuation || first.gap?.reason === 'source_unavailable') &&
         canRetainTrace(trace.page, first) ? trace : undefined;
      trace = {
         detail, page: retained?.page ?? first, display: first,
         events: mergeEvents(retained?.events ?? [], first?.events ?? []),
         keepContinuation: Boolean(retained),
      };
   }
   latestTrace.current = trace;
   const { page: continuation, display: timeline, events } = trace;
   const runPages = usagePage?.detail === detail ? usagePage : undefined;
   const usage = detail.usage ?? runPages?.usage;
   const priceEstimate = detail.usage ? detail.priceEstimate : runPages?.priceEstimate;
   const runs = new Map(detail.runs.map((row) => [row.run_id, row]));
   for (const row of runPages?.rows ?? []) {
      if (!runs.has(row.run_id)) runs.set(row.run_id, row);
   }
   const usageCursor = runPages ? runPages.cursor : detail.nextUsageCursor;

   useLayoutEffect(() => {
      setPending(false);
      setMessage(undefined);
      return () => {
         request.current?.abort();
         request.current = null;
      };
   }, [detail]);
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
            const selected = rows.find((row) => row.run_id === run);
            setUsagePage({
               detail, rows: [...(runPages?.rows ?? []), ...rows], cursor: page.next_cursor,
               usage: selected ?? runPages?.usage,
               priceEstimate: selected ? page.price_estimates?.[run] : runPages?.priceEstimate,
            });
         } else {
            const cursor = continuation?.resync_required ? undefined
               : continuation?.next_cursor ?? continuation?.checkpoint_cursor ?? undefined;
            const page = await readTimeline(data, target, run, controller.signal, cursor);
            if (controller.signal.aborted) return;
            const continuous = cursor && continuation && canRetainTrace(continuation, page);
            if (continuous && page.gap?.reason === 'source_unavailable') {
               setTrace({ detail, page: continuation, display: page, events, keepContinuation: true });
               return;
            }
            setTrace({
               detail, page,
               display: continuous && cursor === continuation.next_cursor && timeline && !timeline.gap ? timeline : page,
               events: mergeEvents(continuous ? events : [], page.events ?? []),
               keepContinuation: true,
            });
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

   const sourceChanged = timeline?.resync_required || Boolean(detail.timeline?.source_instance && timeline?.source_instance &&
      !sameTraceSource(detail.timeline, timeline));
   const history = runs.get(run);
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
            {[...runs.values()].map(({ run_id }) => (
               <Button key={run_id} asChild size="xs" variant={run_id === run ? 'secondary' : 'outline'}>
                  <a href={linkFor({ ...target, run_id })} aria-current={run_id === run ? 'page' : undefined}>{run_id}</a>
               </Button>
            ))}
            {usageCursor != null && <Button size="xs" variant="outline" disabled={pending} onClick={() => void load('usage')}>{t('moreRuns')}</Button>}
         </nav>
         {status && <p className="text-xs">{t('runStatus', { status: executionStatus(status, t) })}</p>}
         <CheckEvidence detail={detail} />
         {current && session && (sourceChanged ? <p id="takeover-evidence" role="status">{t('runBindingChanged')}</p> : <WorkerContext key={JSON.stringify([detail.card.node, detail.card.generation,
            detail.card.product_id, detail.timeline?.source_instance, session.control, session.answer])}
            data={data} detail={{ ...detail, timeline: timeline && { ...timeline, events } }} session={session} />)}
         <ActivityFeed timeline={timeline} events={events}>
            <Button size="xs" variant="outline" disabled={pending} onClick={() => void load('timeline')}>
               {continuation?.resync_required ? t('reloadTrace') : continuation?.next_cursor ? t('moreEvents') : t('refreshTrace')}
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
