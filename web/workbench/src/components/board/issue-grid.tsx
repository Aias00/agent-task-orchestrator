import { executionNextStep } from '@/model/execution-labels';
import type { Translate } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import { ArrowRight, CircleDot } from 'lucide-react';
import { currentIntervention, hostCheckProgress, phaseInfo, type Card, type LaneSummary } from '@/model/board-model';
import { responsibleLabel } from '@/data/board-data';
import { localCardProperties, type BrowserDisplay } from '@/model/display-preferences';

export interface IssueProps {
   card: Card;
   onPeek: (card: Card, trigger: HTMLButtonElement) => void;
}

export type CardDisplay = Pick<BrowserDisplay, 'properties' | 'local_properties'>;

const timeProperties = [['created_at', 'taskCreated'], ['updated_at', 'taskUpdated']] as const;

export function ExtraCardProperties({ card, display }: { card: Card; display: CardDisplay }) {
   const { t, formatTime } = useLocale();
   return <span className="flex min-w-0 flex-wrap gap-x-3 gap-y-1 text-xs text-muted-foreground">
      {timeProperties.map(([id, label]) => {
         const formatted = formatTime(card[id]);
         return <span key={id} className="min-w-0 truncate" title={t(label) + ' · ' + formatted}>
            {t(label)} · {card[id] ? <time dateTime={card[id]}>{formatted}</time> : formatted}
         </span>;
      })}
      {localCardProperties.map(([id, label]) => {
         const value = card[id];
         if (!display.local_properties.includes(id) || !value) return null;
         const text = t(label) + ' · ' + (id === 'last_observed_at' ? formatTime(value) : value);
         return <span key={id} title={text} className="min-w-0 truncate">{text}</span>;
      })}
   </span>;
}

export function issueTitle(card: Card, t: Translate) {
   return card.kind === 'final' ? t('finalCardTitle', { title: card.title }) : card.title;
}

export function waitingDependencySummary(card: Card, t: Translate, formatList: (values: string[]) => string) {
   const reconciling = card.display_phase === 'reconciling';
   const edges = reconciling ? card.reconciliation?.affected_dependencies : card.waiting_for;
   const waiting = edges && formatList(edges.map((edge) =>
      [edge.upstream_key || edge.upstream_task_id, edge.expected_product].filter(Boolean).join(' · ')
   ).filter(Boolean));
   if (waiting) return t(reconciling ? 'affectedUpstream' : 'waitingDependencies', { dependencies: waiting });
}

export function CardSignals({ card }: { card: Card }) {
   const { t } = useLocale();
   const notice = currentIntervention(card, card.intervention_notice);
   const review = card.review === 'awaiting_review_budget' && ['blocked', 'needs_input'].includes(card.display_phase);
   const unrouted = notice?.deliveries?.some(item => item.state === 'unsupported' && item.destination === 'workbench');
   if (!review && !unrouted) return null;
   return <span className="block text-xs font-medium text-amber-800 dark:text-amber-300">
      {review && <span className="block">{t('awaitingReviewBudget')}</span>}
      {unrouted && <span className="block">{t('noticeNoOrigin')}</span>}
   </span>;
}

export function PhaseBadge({ phase, detail }: { phase: string; detail?: string }) {
   const { t } = useLocale();
   const [, label, tone] = phaseInfo(phase);
   return (
      <span className="inline-flex min-w-0 items-center gap-1.5 text-xs text-muted-foreground">
         <CircleDot aria-hidden="true" className={'size-3.5 shrink-0 ' + tone} />
         <span className="truncate">{detail ?? t(label)}</span>
      </span>
   );
}

export function ProjectBadge({ project }: { project: string }) {
   return <span className="inline-block max-w-full truncate rounded-md border border-border/60 px-1.5 py-0.5 text-xs text-muted-foreground">{project}</span>;
}

export function IssueGrid({ card, onPeek, summary, selected, display }: IssueProps & { summary?: LaneSummary; selected?: boolean; display: CardDisplay }) {
   const { t, formatList, formatNumber } = useLocale();
   const { properties } = display;
   const host = hostCheckProgress(card, t, formatList);
   const title = issueTitle(card, t);
   const waiting = waitingDependencySummary(card, t, formatList);
   const since = card.display_phase === 'awaiting_parent_receipt' && (card.checks_passed_at || card.phase_since);
   const waitMinutes = since ? Math.floor((Date.now() - Date.parse(since)) / 60000) : NaN;
   const responsible = properties.includes('responsible') && card.responsible && responsibleLabel(card.responsible, t);
   const node = properties.includes('node') && card.node;
   const project = properties.includes('project') && card.project_id;

   return (
      <button type="button" aria-haspopup="dialog" aria-label={t('previewCard', { title })}
         data-board-card={selected != null ? card.task_ref ?? card.task_id : undefined} data-selected={selected || undefined}
         aria-description={selected ? t('cardSelected') : undefined}
         onClick={(event) => onPeek(card, event.currentTarget)}
         className="block w-full overflow-hidden rounded-md border border-border/50 bg-background p-3 text-left shadow-xs transition-colors hover:border-border hover:bg-sidebar-accent/60 focus-visible:outline-2 focus-visible:outline-offset-[-2px] focus-visible:outline-indigo-500 data-[selected=true]:ring-2 data-[selected=true]:ring-indigo-500 data-[selected=true]:ring-inset dark:data-[selected=true]:ring-indigo-400">
         <span className="mb-2 flex items-center justify-between gap-2">
            {properties.includes('id') && <span className="min-w-0 flex-1 truncate text-xs font-medium text-muted-foreground">{card.task_id}</span>}
            <PhaseBadge phase={card.display_phase} detail={host?.phase} />
         </span>
         <span className="mb-3 line-clamp-2 break-words text-sm font-semibold">
            {card.task_source && <span className="mr-1.5 text-xs font-normal text-muted-foreground">{card.task_source}{card.node && !properties.includes('node') && ' / ' + card.node} ·</span>}{title}
         </span>
         {(project || summary || waiting || waitMinutes >= 0 || host?.failedCriteria || card.display_phase === 'blocked' && card.reason) && (
            <span className="mb-3 flex min-h-6 flex-wrap items-center gap-1.5 text-xs text-muted-foreground">
               {project && <ProjectBadge project={project} />}
               {summary && <span>{t('summaryPassed', { count: summary.child_count, passed: summary.passed })}</span>}
               {waiting && <span className="block w-full truncate">{waiting}</span>}
               {waitMinutes >= 0 && <span>{t(waitMinutes === 1 ? 'registrationWaitOne' : 'registrationWait', { minutes: formatNumber(waitMinutes) })}</span>}
               {host?.failedCriteria && <span className="block w-full truncate">{t('failedHostCriteriaSummary', { criteria: host.failedCriteria })}</span>}
               {card.display_phase === 'blocked' && card.reason && !host?.failedCriteria && <span className="block w-full truncate">{card.reason}</span>}
            </span>
         )}
         {(node || responsible || card.next_step) && (
            <span className="mt-auto flex flex-col gap-1.5 pt-2 text-xs text-muted-foreground">
               {card.next_step && <span className="flex items-start gap-1.5">
                  <ArrowRight aria-hidden="true" className="size-3.5 shrink-0" />
                  <span className="line-clamp-1 break-all">{executionNextStep(card.next_step, t)}</span>
               </span>}
               {(node || responsible) && <span className="flex items-center justify-between gap-2">
                  <span className="truncate">{node}</span>
                  <span className="truncate">{responsible}</span>
               </span>}
            </span>
         )}
         <CardSignals card={card} />
         <ExtraCardProperties card={card} display={display} />
      </button>
   );
}
