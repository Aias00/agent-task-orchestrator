import { memo, useCallback, useMemo, useState } from 'react';
import type { FocusEvent, MouseEvent } from 'react';
import { Flame } from 'lucide-react';
import type { GitHubHeatmapDay } from '@/data/board-data';
import type { Translate } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import {
   buildHeatmapGrid,
   formatMonthShort,
   heatCountForDimension,
   heatLevel,
   type HeatDimension,
} from './github-helpers';

type HeatmapCell = ReturnType<typeof buildHeatmapGrid>['cells'][number];

const DIMENSIONS: readonly { key: HeatDimension; label: 'ghAllActivity' | 'ghCommits' | 'ghPrIssue' }[] = [
   { key: 'all', label: 'ghAllActivity' },
   { key: 'commits', label: 'ghCommits' },
   { key: 'prIssue', label: 'ghPrIssue' },
];

const HEAT_VARS: readonly string[] = [
   'var(--gh-heat-0)',
   'var(--gh-heat-1)',
   'var(--gh-heat-2)',
   'var(--gh-heat-3)',
   'var(--gh-heat-4)',
];

interface TooltipState {
   date: string;
   total: number;
   commits: number;
   prs: number;
   issues: number;
   x: number;
   y: number;
   below: boolean;
}

const HEATMAP_TOOLTIP_ID = 'gh-heatmap-tooltip';

const HeatmapCells = memo(function HeatmapCells({
   cells,
   dimension,
   selectedDate,
   t,
   formatNumber,
   onSelectDate,
   onHover,
   onFocus,
   onLeave,
}: {
   cells: readonly HeatmapCell[];
   dimension: HeatDimension;
   selectedDate: string;
   t: Translate;
   formatNumber: (value: number) => string;
   onSelectDate: (date: string) => void;
   onHover: (event: MouseEvent<HTMLButtonElement>, cellDate: string, day?: GitHubHeatmapDay) => void;
   onFocus: (event: FocusEvent<HTMLButtonElement>, cellDate: string, day?: GitHubHeatmapDay) => void;
   onLeave: () => void;
}) {
   return (
      <div className="grid flex-1 gap-[3px]"
         style={{ gridAutoFlow: 'column', gridTemplateRows: 'repeat(7, minmax(0, 1fr))', gridAutoColumns: 'minmax(0, 1fr)' }}>
         {cells.map((cell) => {
            if (!cell.inYear) {
               return <span key={cell.date} aria-hidden="true" className="aspect-square w-full rounded-[3px] opacity-0" />;
            }
            const count = heatCountForDimension(cell.day, dimension);
            const level = heatLevel(count);
            const isSelected = cell.date === selectedDate;
            return (
               <button key={cell.date} type="button"
                  aria-label={t('ghHeatAria', { date: cell.date, count: formatNumber(count) })}
                  aria-pressed={isSelected}
                  onClick={() => onSelectDate(cell.date)}
                  onMouseEnter={(event) => onHover(event, cell.date, cell.day)}
                  onMouseLeave={onLeave}
                  onFocus={(event) => onFocus(event, cell.date, cell.day)}
                  onBlur={onLeave}
                  className={`relative aspect-square w-full rounded-[3px] transition-[transform,box-shadow] duration-150 focus-visible:z-20 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring hover:z-10 hover:scale-125 ${
                     isSelected ? 'z-10 ring-2 ring-foreground ring-offset-1 ring-offset-background' : ''
                  }`}
                  style={{ backgroundColor: HEAT_VARS[level] }} />
            );
         })}
      </div>
   );
});

export function GitHubHeatmap({
   year,
   selectedDate,
   heatmap,
   dimension,
   loading,
   onDimensionChange,
   onSelectDate,
}: {
   year: number;
   selectedDate: string;
   heatmap: readonly GitHubHeatmapDay[];
   dimension: HeatDimension;
   loading: boolean;
   onDimensionChange: (dimension: HeatDimension) => void;
   onSelectDate: (date: string) => void;
}) {
   const { t, locale, formatNumber } = useLocale();
   const [tip, setTip] = useState<TooltipState | null>(null);

   const layout = useMemo(() => buildHeatmapGrid(year, heatmap), [year, heatmap]);

   const stats = useMemo(() => {
      let total = 0;
      let activeDays = 0;
      for (const day of heatmap) {
         const count = heatCountForDimension(day, dimension);
         total += count;
         if (count > 0) activeDays += 1;
      }
      return { total, activeDays };
   }, [heatmap, dimension]);

   const weekdays = useMemo(() => {
      const fmt = new Intl.DateTimeFormat(locale, { weekday: 'short' });
      // Monday = 2024-01-01, Wednesday = 2024-01-03, Friday = 2024-01-05
      return {
         mon: fmt.format(new Date(2024, 0, 1)),
         wed: fmt.format(new Date(2024, 0, 3)),
         fri: fmt.format(new Date(2024, 0, 5)),
      };
   }, [locale]);

   const openTip = useCallback((target: HTMLElement, cellDate: string, day?: GitHubHeatmapDay) => {
      const rect = target.getBoundingClientRect();
      const x = Math.min(Math.max(rect.left + rect.width / 2, 132), window.innerWidth - 132);
      const below = rect.top < 88;
      setTip({
         date: cellDate,
         total: heatCountForDimension(day, dimension),
         commits: day?.commits ?? 0,
         prs: day?.prs ?? 0,
         issues: day?.issues ?? 0,
         x,
         y: below ? rect.bottom + 8 : rect.top - 8,
         below,
      });
   }, [dimension]);

   const handleHover = useCallback((event: MouseEvent<HTMLButtonElement>, cellDate: string, day?: GitHubHeatmapDay) => {
      openTip(event.currentTarget, cellDate, day);
   }, [openTip]);

   const handleFocus = useCallback((event: FocusEvent<HTMLButtonElement>, cellDate: string, day?: GitHubHeatmapDay) => {
      openTip(event.currentTarget, cellDate, day);
   }, [openTip]);

   const handleLeave = useCallback(() => setTip(null), []);

   return (
      <section className="gh-spotlight-card rounded-2xl p-4 sm:p-5">
         <div className="relative z-10 mb-4 flex flex-wrap items-center justify-between gap-3">
            <div className="flex flex-wrap items-center gap-2">
               <span className="inline-flex size-7 items-center justify-center rounded-lg bg-primary/8 text-primary">
                  <Flame aria-hidden="true" className="size-4" />
               </span>
               <div>
                  <h2 className="text-sm font-semibold tracking-tight text-foreground">
                     {t('githubActivity', { year: String(year) })}
                  </h2>
                  <p className="text-xs text-muted-foreground tabular-nums">
                     {t('ghYearLabel')} <strong className="font-semibold text-foreground">{formatNumber(stats.total)}</strong> {t('ghTimesUnit')}
                     <span aria-hidden="true" className="mx-1.5 opacity-40">·</span>
                     {t('ghActiveLabel')} <strong className="font-semibold text-foreground">{formatNumber(stats.activeDays)}</strong> {t('ghDaysUnit')}
                  </p>
               </div>
            </div>

            <div role="group" aria-label={t('githubDimensionFilter')}
               className="inline-flex items-center gap-0.5 rounded-full border border-border/80 bg-muted/60 p-0.5">
               {DIMENSIONS.map((item) => {
                  const active = dimension === item.key;
                  return (
                     <button key={item.key} type="button" aria-pressed={active}
                        onClick={() => onDimensionChange(item.key)}
                        className={`rounded-full px-2.5 py-1 text-xs font-medium transition-[background-color,color,box-shadow] duration-150 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring ${
                           active
                              ? 'bg-background text-foreground shadow-xs'
                              : 'text-muted-foreground hover:text-foreground'
                        }`}>
                        {t(item.label)}
                     </button>
                  );
               })}
            </div>
         </div>

         {loading && heatmap.length === 0 ? (
            <div className="space-y-2 py-2" aria-busy="true">
               <div className="h-[118px] w-full animate-pulse rounded-xl bg-muted/70" />
            </div>
         ) : (
            <>
               <div role="region" tabIndex={0} aria-label={t('githubHeatmapRegion', { year: String(year) })}
                  aria-describedby={tip ? HEATMAP_TOOLTIP_ID : undefined}
                  className="relative z-10 overflow-x-auto pb-1.5 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring rounded-lg">
                  <div className="min-w-[700px]">
                     {/* Month header aligned with exact week columns */}
                     <div className="mb-1.5 flex items-center gap-2">
                        <span aria-hidden="true" className="w-7 shrink-0" />
                        <div className="grid flex-1 gap-[3px]" style={{ gridTemplateColumns: `repeat(${layout.weeks}, minmax(0, 1fr))` }}>
                           {layout.monthCols.map((entry) => (
                              <span key={entry.month} style={{ gridColumn: entry.col + 1, gridRow: 1 }}
                                 className="justify-self-start whitespace-nowrap text-[11px] leading-none text-muted-foreground">
                                 {formatMonthShort(year, entry.month, locale)}
                              </span>
                           ))}
                        </div>
                     </div>

                     {/* Weekday axis + 7xN grid */}
                     <div className="flex items-stretch gap-2">
                        <div aria-hidden="true"
                           className="grid w-7 shrink-0 grid-rows-7 gap-[3px] pr-0.5 text-right text-[10px] leading-none text-muted-foreground">
                           <span className="flex items-center justify-end">{weekdays.mon}</span>
                           <span />
                           <span className="flex items-center justify-end">{weekdays.wed}</span>
                           <span />
                           <span className="flex items-center justify-end">{weekdays.fri}</span>
                           <span />
                           <span />
                        </div>

                        <HeatmapCells cells={layout.cells} dimension={dimension} selectedDate={selectedDate}
                           t={t} formatNumber={formatNumber} onSelectDate={onSelectDate}
                           onHover={handleHover} onFocus={handleFocus} onLeave={handleLeave} />
                     </div>
                  </div>
               </div>

               {/* Bottom legend & interaction hint */}
               <div className="relative z-10 mt-3 flex flex-wrap items-center justify-between gap-2 text-[11px] text-muted-foreground">
                  <span>{t('githubHeatmapHint')}</span>
                  <div className="flex items-center gap-1.5" aria-label={t('githubHeatLegend')}>
                     <span>{t('githubHeatLess')}</span>
                     {HEAT_VARS.map((color, index) => (
                        <span key={index} aria-hidden="true" className="size-3 rounded-[3px] border border-border/40"
                           style={{ backgroundColor: color }} />
                     ))}
                     <span>{t('githubHeatMore')}</span>
                  </div>
               </div>
            </>
         )}

         {tip && (
            <div id={HEATMAP_TOOLTIP_ID} role="tooltip"
               className="pointer-events-none fixed z-50 rounded-xl border border-border/80 bg-popover/95 px-3 py-2 text-xs text-popover-foreground shadow-lg backdrop-blur-md"
               style={{ left: tip.x, top: tip.y, transform: tip.below ? 'translate(-50%, 0)' : 'translate(-50%, -100%)' }}>
               <div className="font-semibold tabular-nums">{tip.date} · {t('ghDayTotal', { count: formatNumber(tip.total) })}</div>
               <div className="mt-1 flex items-center gap-2 text-[11px] text-muted-foreground tabular-nums">
                  <span>{t('ghCommits')} {formatNumber(tip.commits)}</span>
                  <span aria-hidden="true">·</span>
                  <span>PR {formatNumber(tip.prs)}</span>
                  <span aria-hidden="true">·</span>
                  <span>Issue {formatNumber(tip.issues)}</span>
               </div>
            </div>
         )}
      </section>
   );
}
