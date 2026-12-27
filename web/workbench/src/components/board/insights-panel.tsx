import { useEffect, useMemo, useRef } from 'react';
import { CircleDot, X } from 'lucide-react';
import { responsibleLabel } from '@/data/board-data';
import { insightsBreakdown, insightsPanelID } from '@/model/board-insights';
import { phaseInfo, type BoardPage } from '@/model/board-model';
import type { View } from '@/model/board-routes';
import { Button } from '@/components/ui/button';
import { Sheet, SheetContent, SheetTitle } from '@/components/ui/sheet';
import { useLocale } from '@/i18n/locale-provider';

export { insightsPanelID };
const titleID = 'board-insights-title';

export function InsightsPanel({ view, collection, insights, phase, loading, failed, mobile, onPhase, close, restoreFocus }: {
   view: View;
   collection: string;
   insights: BoardPage['insights'];
   phase?: string;
   loading: boolean;
   failed: boolean;
   mobile: boolean;
   onPhase: (phase?: string) => void;
   close: () => void;
   restoreFocus: () => void;
}) {
   const { t, locale, formatNumber } = useLocale();
   const heading = useRef<HTMLHeadingElement>(null);
   useEffect(() => {
      if (!mobile) heading.current?.focus({ preventScroll: true });
   }, [mobile]);

   const buckets = insights?.[view === 'inbox' || view === 'standalone' ? view : 'matching'];
   const data = buckets && insightsBreakdown(buckets);
   const count = (value: number) => value === 1 ? t('insightsOneTask') : t('insightsCount', { count: formatNumber(value) });
   const phaseName = (id: string) => id === 'other' ? t('insightsOtherPhase') : t(phaseInfo(id)[1]);
   const responsible = (id: string) => id === 'unknown' ? t('unknown') : responsibleLabel(id, t);
   const focusHeading = () => heading.current?.focus({ preventScroll: true });
   const changePhase = (next?: string) => {
      focusHeading();
      onPhase(next === phase ? undefined : next);
   };

   const peak = Math.max(1, ...(data?.rows.map((row) => row.total) ?? []));
   const step = Math.ceil(peak / 4);
   const ticks = Array.from({ length: Math.ceil(peak / step) + 1 }, (_, index) => index * step);
   const top = ticks[ticks.length - 1];
   const tickLabel = useMemo(() => new Intl.NumberFormat(locale, { notation: 'compact' }), [locale]);
   const label = t('insights');
   const contents = <>
      <header className="shrink-0 border-b px-4 pt-4 pb-3">
         <div className="flex items-start justify-between gap-3">
            {mobile ? <SheetTitle ref={heading} tabIndex={-1}>{label}</SheetTitle>
               : <h2 id={titleID} ref={heading} tabIndex={-1} className="font-semibold">{label}</h2>}
            {!mobile && <Button size="xs" variant="ghost" className="size-7" aria-label={t('close')}
               title={t('close')} onClick={close}><X aria-hidden="true" className="size-4" /></Button>}
         </div>
         <p className="mt-1 break-words text-xs text-muted-foreground">{t('insightsScope', { collection })}</p>
         {phase && <Button size="xs" variant="outline" onClick={() => changePhase()} className="mt-2">
            <X aria-hidden="true" className="size-3.5" />{t('insightsClearPhase')}
         </Button>}
      </header>
      <div className="min-h-0 flex-1 overflow-y-auto">
         {data && !failed ? <>
            <p role="status" className="px-4 pt-3 text-xl font-semibold tabular-nums">{count(data.total)}</p>
            {data.rows.length === 0 ? <p className="px-4 py-3 text-sm text-muted-foreground">
               {t(view === 'inbox' ? 'insightsInboxEmpty' : 'noTasks')}
            </p> : <>
               <div role="group" aria-label={t('insightsChart')} tabIndex={0} className="overflow-x-auto px-4 pt-4 pb-2">
                  <div className="relative pl-11" style={{ minWidth: `${3.75 * data.rows.length + 2.75}rem` }}>
                     <div aria-hidden="true" className="pointer-events-none absolute inset-x-0 top-0 h-40">
                        {ticks.map((tick) => <div key={tick} className="absolute inset-x-0 flex items-center"
                           style={{ bottom: `${100 * (tick / top)}%` }}>
                           <span className="absolute left-0 w-10 text-right text-[10px] text-muted-foreground tabular-nums">
                              {tickLabel.format(tick)}
                           </span>
                           <span className="ml-11 w-full border-t border-border/70" />
                        </div>)}
                     </div>
                     <div className="relative grid gap-1" style={{ gridTemplateColumns: `repeat(${data.rows.length}, minmax(0, 1fr))` }}>
                        {data.rows.map((row) => {
                           const phaseLabel = phaseName(row.phase);
                           const active = row.phase === phase;
                           const Control = row.phase === 'other' ? 'div' : 'button';
                           return <Control key={row.phase} type={Control === 'button' ? 'button' : undefined}
                              className="flex min-w-0 flex-col items-center rounded-md px-0.5 focus-visible:ring-2 focus-visible:ring-ring aria-pressed:bg-accent [&:is(button)]:cursor-pointer [&:is(button)]:hover:bg-accent/65"
                              aria-label={t('insightsPhaseCount', { phase: phaseLabel, count: count(row.total) })}
                              aria-pressed={Control === 'button' ? active : undefined}
                              onClick={Control === 'button' ? () => changePhase(row.phase) : undefined}>
                              <span aria-hidden="true" className="flex h-40 w-full items-end justify-center">
                                 <span className="flex w-5 flex-col-reverse overflow-hidden rounded-t-sm" style={{ height: `${100 * (row.total / top)}%` }}>
                                    {data.series.map(([id, color]) => {
                                       const value = row.counts.get(id);
                                       return value && <span key={id} title={`${responsible(id)} · ${formatNumber(value)}`}
                                          style={{ backgroundColor: color, height: `${100 * (value / row.total)}%` }} />;
                                    })}
                                 </span>
                              </span>
                              <CircleDot aria-hidden="true" className={'mt-2 size-3.5 ' + phaseInfo(row.phase)[2]} />
                              <span className="mt-1 w-full break-words pb-1 text-center text-[10px] leading-tight text-muted-foreground">{phaseLabel}</span>
                           </Control>;
                        })}
                     </div>
                  </div>
               </div>
               <ul aria-label={t('responsible')} className="flex flex-wrap gap-x-3 gap-y-1 px-4 pt-1 pb-3 text-xs text-muted-foreground">
                  {data.series.map(([id, color]) => <li key={id} className="flex items-center gap-1.5">
                     <span aria-hidden="true" className="size-2 rounded-xs" style={{ backgroundColor: color }} />{responsible(id)}
                  </li>)}
               </ul>
               <div tabIndex={0} role="region" aria-label={t('insightsBreakdown')} className="overflow-x-auto border-t">
                  <table className="w-full text-xs tabular-nums" aria-label={t('insightsBreakdown')}>
                     <thead className="bg-background/60 text-muted-foreground">
                        <tr className="text-left">
                           <th scope="col" className="px-4 py-2 font-medium">{t('insightsPhase')}</th>
                           <th scope="col" className="px-2 py-2 text-right font-medium">{t('insightsTasks')}</th>
                           {data.series.map(([id, color]) => <th key={id} scope="col" className="min-w-16 px-2 py-2 text-right font-medium">
                              <span aria-hidden="true" className="mr-1 inline-block size-2 rounded-xs" style={{ backgroundColor: color }} />
                              {responsible(id)}
                           </th>)}
                        </tr>
                     </thead>
                     <tbody>
                        {data.rows.map((row) => <tr key={row.phase} data-active={row.phase === phase}
                           className="border-t data-[active=true]:bg-accent has-[button]:cursor-pointer has-[button]:hover:bg-accent/65"
                           onClick={row.phase === 'other' ? undefined : () => changePhase(row.phase)}>
                           <th scope="row" className="min-w-28 px-3 py-1 text-left font-medium">
                              {row.phase === 'other' ? phaseName(row.phase) : <button type="button" aria-pressed={row.phase === phase}
                                 aria-label={t('insightsFilterPhase', { phase: phaseName(row.phase) })}
                                 className="w-full rounded-sm px-1 py-1.5 text-left focus-visible:ring-2 focus-visible:ring-ring">
                                 {phaseName(row.phase)}
                              </button>}
                           </th>
                           <td className="px-2 py-2 text-right font-semibold">{formatNumber(row.total)}</td>
                           {data.series.map(([id]) => <td key={id} className="px-2 py-2 text-right text-muted-foreground">
                              {formatNumber(row.counts.get(id) ?? 0)}
                           </td>)}
                        </tr>)}
                     </tbody>
                  </table>
               </div>
            </>}
         </> : <p role="status" className="px-4 py-4 text-sm text-muted-foreground">
            {t(failed ? 'insightsLoadFailed' : loading ? 'insightsLoading' : 'insightsUnavailable')}
         </p>}
      </div>
   </>;

   if (mobile) return <Sheet open onOpenChange={(open) => { if (!open) close(); }}>
      <SheetContent id={insightsPanelID} aria-describedby={undefined} className="w-full max-w-md gap-0 bg-container sm:max-w-md"
         onOpenAutoFocus={(event) => { event.preventDefault(); focusHeading(); }}
         onCloseAutoFocus={(event) => { event.preventDefault(); restoreFocus(); }}>
         {contents}
      </SheetContent>
   </Sheet>;
   return <aside id={insightsPanelID} aria-labelledby={titleID} className="flex min-h-0 w-[min(27rem,48%)] shrink-0 flex-col border-l bg-container"
      onKeyDown={(event) => { if (event.key === 'Escape') { event.stopPropagation(); close(); } }}>
      {contents}
   </aside>;
}
