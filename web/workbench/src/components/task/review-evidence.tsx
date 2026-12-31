import { useCallback, useRef, useState } from 'react';
import { useLocale } from '@/i18n/locale-provider';
import { useProjection, ProjectionStatus } from '@/components/board/projection-read';
import { Button } from '@/components/ui/button';
import { BoardRequestError, type WorkbenchData } from '@/data/board-data';
import { useReviewRound, Assessments } from './review-round';
import { type TaskDetail } from '@/data/task-data';
import { readCheckedItems, readFindings, readReviewComparison, reviewQuery, type Finding, type ReviewSummary } from '@/data/review-data';
import type { Notice } from '@/i18n/locale';
import type { Card } from '@/model/board-model';

interface Props {
   data: WorkbenchData;
   detail: TaskDetail;
}

interface ReadProps extends Props {
   onDenied: (error: unknown) => void;
}

function FrozenObjective({ data, card, onDenied }: { data: WorkbenchData; card: Card; onDenied: (error: unknown) => void }) {
   const { t } = useLocale();
   const read = useCallback(async (signal: AbortSignal) =>
      (await data.readInstructions(card, signal))?.objective || null, [data, card]);
   const { value, error } = useProjection(read, onDenied);
   if (value === undefined) return <ProjectionStatus error={error} />;
   return value && <p className="whitespace-pre-wrap"><strong>{t('reviewFrozenObjective')}</strong> · {value}</p>;
}

function LocalObjective({ data, detail: { card }, onDenied }: ReadProps) {
   const { t } = useLocale();
   const read = useCallback(async (signal: AbortSignal) => {
      try {
         return await data.readGoal(card.task_id, signal);
      } catch (error) {
         // Older boards or unattached tasks may return 404 for goal reads. The fallback has its own authorized task read.
         if (error instanceof BoardRequestError && error.status === 404) return null;
         throw error;
      }
   }, [data, card.task_id]);
   const { value, error } = useProjection(read, onDenied);
   if (value === undefined && !error) return <ProjectionStatus />;
   if (value?.anchor_task_id && !value.issues?.length && value.objective) {
      return <p className="whitespace-pre-wrap"><strong>{t('goalOriginal')}</strong> · {value.anchor_task_id}<br />{value.objective}</p>;
   }
   return <>
      <p role="status">{t(error || !value ? 'reviewGoalUnavailable' : value.issues?.length ? 'goalLineageUnavailable' : 'goalNoOriginal')}</p>
      <FrozenObjective data={data} card={card} onDenied={onDenied} />
   </>;
}

function Objective(props: ReadProps) {
   if (props.detail.card.task_source) {
      return <FrozenObjective data={props.data} card={props.detail.card} onDenied={props.onDenied} />;
   }
   return <LocalObjective {...props} />;
}

interface ComparedRound {
   previous: ReviewSummary;
   priorBlockers?: number;
}

function Comparison({ data, detail, record, previous, priorBlockers, blockers, advisory, onDenied }: ReadProps & ComparedRound & {
   record: ReviewSummary; blockers: (string | undefined)[]; advisory: number;
}) {
   const { t } = useLocale();
   const check = detail.checks;
   const read = useCallback(async (signal: AbortSignal) => {
      if (previous.group_id && previous.complete !== true || check?.product_id !== record.product_id || !check?.result?.receipt_ids?.length) return null;
      return await readReviewComparison(data, detail.card, record, previous, check.result.receipt_ids, signal) ?? null;
   }, [data, detail.card, check, record, previous]);
   const { value, error } = useProjection(read, onDenied);
   if (value === undefined && !error) return <ProjectionStatus />;
   const reported = [...value?.new_blockers ?? [], ...value?.possible_repeat_blockers ?? []].sort();
   const titles = [...blockers].sort();
   if (!value || priorBlockers == null || value.resolved_blockers + (value.possible_repeat_blockers?.length ?? 0) > priorBlockers ||
      value.blocking_findings !== blockers.length || value.advisory_findings !== advisory ||
      reported.length !== titles.length || reported.some((title, i) => title !== titles[i])) {
      return <p>{t('reviewCompareUnknown')}</p>;
   }
   return <div className="space-y-1 border-t pt-2">
      <p>{t('reviewNew')} · {value.new_blockers?.join(' · ') || t('none')}</p>
      <p>{t('reviewRepeated')} · {value.possible_repeat_blockers?.join(' · ') || t('none')}</p>
      <p>{t('reviewNotSeen', { count: value.resolved_blockers })}</p>
   </div>;
}

interface FindingsProps extends ReadProps {
   record: ReviewSummary;
   compare?: ComparedRound;
}

function Findings({ member, section, ...props }: FindingsProps & { member?: string; section: string }) {
   const { data, detail, record, onDenied } = props;
   const read = useCallback((signal: AbortSignal) => readFindings(data, detail.card, record, member, section, signal),
      [data, detail.card, record, member, section]);
   const { value, error } = useProjection(read, onDenied);
   return value ? <><Assessments assessments={value.assessments} /><FindingReader {...props} rows={value.rows} /></> : <ProjectionStatus error={error} />;
}

function isAdvisory(row: Finding) {
   return ['major', 'minor', 'nit'].includes(row.severity ?? '');
}

function FindingReader({ data, detail, record, compare, onDenied, rows }: FindingsProps & { rows: Finding[] }) {
   const { t } = useLocale();
   const [index, select] = useState(0);
   const blockers = rows.filter(row => row.severity === 'blocker');
   const advisory = rows.filter(isAdvisory).length;
   const row = rows[index];
   return <>
      <p>{t('reviewCounts', { blockers: blockers.length, advisory })}{blockers.length + advisory < rows.length && ' · ' + t('reviewUnclassified', { count: rows.length - blockers.length - advisory })}</p>
      {row && <>
         <div className="flex flex-wrap items-center gap-2">
            <Button size="xs" variant="outline" type="button" disabled={!index} onClick={() => select(index - 1)}>{t('reviewPrevious')}</Button>
            <span role="status">{t('reviewPosition', { index: index + 1, total: rows.length })}</span>
            <Button size="xs" variant="outline" type="button" disabled={index + 1 === rows.length} onClick={() => select(index + 1)}>{t('reviewNext')}</Button>
         </div>
         <div className="space-y-2 whitespace-pre-wrap">
            <h4 className="font-medium">{row.title || t('unknown')}</h4>
            <p>{t(row.severity === 'blocker' ? 'reviewBlocker' : isAdvisory(row) ? 'reviewAdvisory' : 'unknown')}
               {row.severity && ' · ' + row.severity} · {row.file || t('unknown')} · {row.lines || t('unknown')}</p>
            <dl className="space-y-1">
               <dt className="font-medium">{t('reviewRawEvidence')}</dt><dd>{row.evidence || t('unknown')}</dd>
               <dt className="font-medium">{t('reviewRequiredFix')}</dt><dd>{row.required_fix || t('unknown')}</dd>
            </dl>
            {row.id && <p>finding_id {row.id}</p>}
            {row.sources?.map(source => <p key={JSON.stringify([source.member_id, source.finding_id])}>
               member_id {source.member_id} · finding_id {source.finding_id}
            </p>)}
         </div>
      </>}
      {compare && <Comparison data={data} detail={detail} record={record} {...compare}
         blockers={blockers.map(row => row.title)} advisory={advisory} onDenied={onDenied} />}
   </>;
}

function CheckedItems({ data, detail, record, onDenied, member, revised }: FindingsProps & { member?: string; revised: boolean }) {
   const { t } = useLocale();
   const [open, setOpen] = useState(false);
   const read = useCallback(async (signal: AbortSignal) =>
      open ? readCheckedItems(data, detail.card, record, member, revised, signal) : null,
   [open, data, detail.card, record, member, revised]);
   const { value, error } = useProjection(read, onDenied);
   return <details onToggle={event => setOpen(event.currentTarget.open)}>
      <summary className="cursor-pointer font-medium">{t('reviewCheckedItems')}</summary>
      {open && (value ? value.length ? <ul className="list-inside list-disc">{value.map((item, i) => <li key={i}>{item.member && 'member_id ' + item.member + ' · '}{item.text}</li>)}</ul>
         : <p>{t('reviewCheckedEmpty')}</p> : <ProjectionStatus error={error} />)}
   </details>;
}

function Round({ data, detail, record, title, compare, aggregate, onDenied }: ReadProps & {
   record: ReviewSummary; title: 'reviewCurrentRound' | 'reviewHistoricalRound' | 'reviewPastReceipt' | 'reviewUnconfirmedReceipt';
   compare?: ComparedRound; aggregate?: { value?: Finding[] | null; error?: Notice };
}) {
   const { t } = useLocale();
   const [source, select] = useState('');
   const [section, member] = source.split('/');
   const incomplete = !!record.group_id && record.complete !== true;
   const label = t(title, { round: record.round });
   return <section aria-label={label} className="min-w-0 space-y-2 rounded border p-3">
      <h3 className="font-medium">{label}</h3>
      {title === 'reviewHistoricalRound' && <p>{t('product')} · {record.product_id}</p>}
      <a className="underline" href={data.taskReadHref(detail.card, '/reviews', reviewQuery(record, member, section || (incomplete ? 'members' : 'findings')))}>
         {record.group_id ? 'group_id ' + record.group_id : 'review_id ' + record.review_id}{member && ' · member_id ' + member}
      </a>
      {incomplete && <p>{t('reviewIncomplete')}</p>}
      {!!record.group_id && <label className="block">{t('reviewSource')}
         <select className="mt-1 block w-full rounded border bg-background p-1" value={source} onChange={event => select(event.target.value)}>
            <option value="">{t(incomplete ? 'reviewChooseMember' : 'reviewAggregate')}</option>
            {record.members?.filter(m => ['completed', 'error'].includes(m.state)).flatMap(m => [
               <option key={m.member_id} value={'findings/' + m.member_id}>{m.member_id} · {t('reviewOriginalFindings')}</option>,
               m.response_state === 'completed' && <option key={'revised/' + m.member_id} value={'revised_findings/' + m.member_id}>{m.member_id} · {t('reviewRevisedFindings')}</option>,
            ])}
         </select>
      </label>}
      {(!incomplete || member) && <CheckedItems key={'items-' + source} data={data} detail={detail} record={record}
         onDenied={onDenied} member={member} revised={section === 'revised_findings'} />}
      {(!incomplete || member) && (aggregate && !member
         ? aggregate.value ? <FindingReader data={data} detail={detail} record={record} rows={aggregate.value} onDenied={onDenied} />
            : <ProjectionStatus error={aggregate.error} />
         : <Findings key={source} data={data} detail={detail} record={record} section={section || 'findings'}
            member={member} compare={member ? undefined : compare} onDenied={onDenied} />)}
   </section>;
}

function Records({ data, detail, onDenied }: ReadProps) {
   const { t } = useLocale();
   const { value, error } = useReviewRound(true);
   const [compare, setCompare] = useState(false);
   const previous = value?.previous;
   const readPrevious = useCallback(async (signal: AbortSignal) => {
      if (!compare || value?.position !== 'current' || !previous || previous.group_id && !previous.complete) return null;
      return readFindings(data, detail.card, previous, undefined, 'findings', signal);
   }, [compare, value, previous, data, detail.card]);
   const aggregate = useProjection(readPrevious, onDenied);
   const priorRows = aggregate.value?.rows;
   const priorBlockers = priorRows?.every(row => row.severity === 'blocker' || isAdvisory(row))
      ? priorRows.filter(row => row.severity === 'blocker').length : undefined;
   if (!value) return <ProjectionStatus error={error} />;
   const { record: current, position } = value;
   if (position !== 'current') return <Round data={data} detail={detail} record={current}
      title={position === 'historical' ? 'reviewPastReceipt' : 'reviewUnconfirmedReceipt'} onDenied={onDenied} />;
   const check = detail.checks;
   const host = check?.product_id === current.product_id && typeof check?.result?.passed === 'boolean' ? check : undefined;
   const passed = host?.result?.passed === true;
   return <>
      {current.verdict === 'request_changes' && (!current.group_id || current.complete === true)
         ? <p>{t(passed ? 'reviewAfterChecks' : 'reviewRequested')}</p>
         : <p>{t('reviewVerdict')} · {current.verdict || t('unknown')}</p>}
      <p>{host ? t(passed ? 'checksPassed' : 'checksFailed') + ' · ' + host.check_id : t('reviewChecksUnknown')}</p>
      {previous ? <Button type="button" variant="outline" size="xs" aria-expanded={compare} onClick={() => setCompare(!compare)}>
         {t('reviewCompare')}
      </Button> : <p className="text-muted-foreground">{t('reviewNoPrevious')}</p>}
      <div className={'grid gap-2 ' + (compare ? 'sm:grid-cols-2' : '')}>
         <Round data={data} detail={detail} record={current} title="reviewCurrentRound" compare={compare && previous ? { previous, priorBlockers } : undefined} onDenied={onDenied} />
         {compare && previous && <Round data={data} detail={detail} record={previous} title="reviewHistoricalRound" aggregate={{ value: priorRows, error: aggregate.error }} onDenied={onDenied} />}
      </div>
   </>;
}

export function ReviewEvidence({ data, detail, onDenied, denied }: ReadProps & { denied: boolean }) {
   const { t } = useLocale();
   const [open, setOpen] = useState(denied);
   const disclosure = useRef<HTMLDetailsElement>(null);
   const budget = detail.reviewBudgetOccurrence;
   const selected = detail.reviewSelection;
   if (!selected) return null;
   return <details id="task-review-evidence" ref={disclosure} open={open} className="min-w-0 rounded border p-3 text-sm [overflow-wrap:anywhere]" onToggle={e => setOpen(e.currentTarget.open)}>
      <summary className="cursor-pointer font-medium">{t('reviewDetails')}</summary>
      {open && denied && <p role="status">{t('workerEvidenceDenied')}</p>}
      {open && !denied && <div className="mt-3 space-y-3">
         <Objective data={data} detail={detail} onDenied={onDenied} />
         <p>{t('product')} · {selected.product || t('unknown')}</p>
         {selected.commit && <p>{t('commitSummary', { commit: selected.commit })}</p>}
         {selected.summary?.receipt_id && <p>{t('receiptSummary', { receipt: selected.summary.receipt_id })}</p>}
         {selected.summary ? <Records data={data} detail={detail} onDenied={onDenied} /> :
            <p role="status">{t(selected.historical ? 'reviewHistoricalOnly' : 'reviewBindingMissing')}</p>}
         {(budget || detail.card.reason === 'REVIEW_CHANGES_REQUESTED' || detail.card.raw_reason === 'REVIEW_CHANGES_REQUESTED') &&
            <p className="text-muted-foreground">{t(budget ? 'reviewBudgetEffect' : 'reviewReworkEffect')}</p>}
         {budget && <Button size="xs" variant="outline" type="button" onClick={() => {
            if (!disclosure.current) return;
            disclosure.current.open = false;
            disclosure.current.querySelector('summary')?.focus();
         }}>{t('reviewDeferBudget')}</Button>}
      </div>}
   </details>;
}
