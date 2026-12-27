import { errorNotice, type Notice } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import { useEffect, useRef, useState } from 'react';
import { BoardRequestError, type WorkbenchData } from '@/data/board-data';
import type { Target } from '@/model/board-model';
import { Button } from '@/components/ui/button';
import { money, usageCoverage, type EffectiveUsagePage } from '@/data/insights-data';

export function EffectiveUsage({ data, target, onDenied }: {
   data: WorkbenchData; target: Target; onDenied: (error: unknown) => void;
}) {
   const { t, formatNotice, formatNumber } = useLocale();
   const [page, setPage] = useState<EffectiveUsagePage>();
   const [trail, setTrail] = useState<number[]>([]);
   const [busy, setBusy] = useState(false);
   const [message, setMessage] = useState<Notice>();
   const request = useRef<AbortController>(null);
   useEffect(() => () => request.current?.abort(), []);

   async function load(next: number[]) {
      if (request.current) return;
      const controller = new AbortController();
      request.current = controller;
      setBusy(true);
      setMessage(undefined);
      try {
         const result = await data.readEffectiveUsage(target, controller.signal, next.at(-1));
         if (!controller.signal.aborted) {
            setPage(result);
            setTrail(next);
         }
      } catch (error) {
         if (!controller.signal.aborted) {
            setPage(undefined);
            setTrail([]);
            if (error instanceof BoardRequestError && error.status === 401) onDenied(error);
            setMessage(errorNotice(error, 'usageUnavailable'));
         }
      } finally {
         if (!controller.signal.aborted) {
            request.current = null;
            setBusy(false);
         }
      }
   }

   const aggregate = page?.usage;
   const coverage = aggregate && usageCoverage(aggregate);
   return <div className="space-y-2 border-t pt-2">
      <Button size="xs" variant="outline" disabled={busy} onClick={() => void load([])}>
         {page ? t('refreshUsage') : t('loadUsage')}
      </Button>
      {message && <p role="status" className="text-xs">{formatNotice(message)}</p>}
      {page && <>
         <h4 className="font-medium">{t('taskUsageAndSamples')}</h4>
         {aggregate && coverage ? <>
            <p className="text-xs">{t('attemptCoverage', {
               observed: coverage.observed, recorded: coverage.recorded, samples: aggregate.samples,
               note: coverage.historical ? ' · ' + t('historicalCoverageUnknown') : !coverage.complete ? ' · ' + t('partialCoverage') : '',
            })}</p>
            <p className="text-xs">{t('tokenTotals', {
               input: aggregate.input_tokens ?? t('unknown'), output: aggregate.output_tokens ?? t('unknown'),
               total: aggregate.total_tokens ?? t('unknown'),
            })}</p>
            <p className="text-xs">{t('usageCosts', {
               native: money(t, formatNumber, aggregate.native_cost, aggregate.currency),
               estimate: money(t, formatNumber, aggregate.estimated_cost, aggregate.estimated_currency),
            })}</p>
         </> : <p className="text-xs">{t('taskUsageUnavailable')}</p>}
         {page.samples.length ? <ul className="divide-y rounded border">
            {page.samples.map((sample) => <li key={sample.cursor} className="space-y-0.5 p-2 text-xs break-words">
               <p>{t('usageSample', {
                  run: sample.run_id ?? t('unknownRun'), attempt: sample.attempt ?? t('unknown'),
                  source: [sample.source, sample.scope, sample.mode].filter(Boolean).join(' · '),
               })}</p>
               <p>{t('sampleTokens', {
                  input: sample.input_tokens ?? t('unknown'), output: sample.output_tokens ?? t('unknown'),
                  total: sample.total_tokens ?? t('unknown'), read: sample.cache_read_tokens ?? t('unknown'),
                  write: sample.cache_write_tokens ?? t('unknown'), reasoning: sample.reasoning_tokens ?? t('unknown'),
               })}</p>
               <p>{t('usageCosts', {
                  native: money(t, formatNumber, sample.native_cost, sample.currency),
                  estimate: money(t, formatNumber, sample.estimated_cost, sample.estimated_currency),
               })}</p>
            </li>)}
         </ul> : <p className="text-xs text-muted-foreground">{t('noUsageSamples')}</p>}
         {(trail.length > 0 || page.next_cursor != null) && <nav className="flex gap-2" aria-label={t('usagePagination')}>
            <Button size="xs" variant="outline" disabled={busy || !trail.length} onClick={() => void load(trail.slice(0, -1))}>{t('previousPage')}</Button>
            <Button size="xs" variant="outline" disabled={busy || page.next_cursor == null}
               onClick={() => { if (page.next_cursor != null) void load([...trail, page.next_cursor]); }}>{t('nextPage')}</Button>
         </nav>}
      </>}
   </div>;
}
