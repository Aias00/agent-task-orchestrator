import type { WorkbenchData } from './board-data.ts';
import type { Card, Target } from '../model/board-model.ts';
import { positiveInt } from '../model/worker-evidence.ts';
import { WorkbenchError } from '../i18n/locale.ts';

export interface ReviewSummary {
   review_id?: number;
   group_id?: number;
   receipt_id?: string;
   reviewer_kind?: string;
   current?: boolean | null;
   complete?: boolean;
   config_sha256?: string;
   run_id?: string;
   product_id?: string;
   round?: number;
   verdict?: string;
   assessments?: {
      requirements?: { conclusion: string; summary: string };
      code_quality?: { conclusion: string; summary: string };
      missing_evidence?: string[];
   };
   finding_count?: number;
   members?: { member_id: string; state: string; response_state?: string; finding_count?: number }[];
}

export interface ReviewSelection {
   product?: string;
   commit?: string;
   summary?: ReviewSummary;
   historical: boolean;
}

export function bindReview(card: Card, selected: string | undefined, status: {
   product?: { run_id?: string; product_id?: string; commit?: string };
   review?: ReviewSummary;
   review_panel?: ReviewSummary;
   execution_result?: { task_id: string; run_id: string; generation?: number; product_id: string };
}): ReviewSelection {
   if (!selected || selected !== card.run_id) return { historical: Boolean(selected) };
   const product = status.product?.run_id === selected ? status.product : undefined;
   const result = status.execution_result;
   const resultProduct = result?.task_id === card.task_id && result.run_id === selected &&
      (result.generation ?? null) === (card.generation ?? null) ? result.product_id : undefined;
   const products = [product?.product_id, card.product_id, resultProduct].filter(Boolean);
   const id = products[0];
   if (status.product && !product || products.some(value => value !== id)) {
      return { historical: true };
   }
   const panel = positiveInt(status.review_panel?.group_id) ? status.review_panel : undefined;
   const related = [panel, status.review].filter((row): row is ReviewSummary =>
      !!row && row.reviewer_kind !== 'panel' && row.run_id === selected && !!row.product_id && (!id || id === row.product_id) &&
      positiveInt(row.round));
   // A receipt can identify a readable record even when status cannot attest to its currency.
   const confirmed = related.filter(row => row.current === true);
   const candidates = confirmed.length ? confirmed : related.filter(row => row.receipt_id && id);
   const summary = candidates.length === 1 ? candidates[0] : undefined;
   const historical = !summary && [status.review, status.review_panel].some(row => row &&
      (row.current === false || row.run_id && row.run_id !== selected || id && row.product_id && row.product_id !== id));
   const past = historical && panel && (panel.current === false || panel.run_id && panel.run_id !== selected ||
      id && panel.product_id && panel.product_id !== id)
      ? { ...panel, current: false } : undefined;
   return { product: id || summary?.product_id, commit: product?.commit, summary: summary ?? past, historical };
}

export interface Finding {
   id?: string;
   severity?: string;
   file?: string;
   lines?: string;
   title?: string;
   evidence?: string;
   required_fix?: string;
   sources?: { member_id: string; finding_id: string }[];
}

interface Page<T> extends ReviewSummary {
   task_id: string;
   member_id?: string;
   section: string;
   items: T[];
   next_cursor?: number | null;
   total?: number;
   has_more?: boolean;
}

async function reviewPages<T>(data: WorkbenchData, target: Target, query: Record<string, string>,
   signal: AbortSignal, bound?: ReviewSummary) {
   const items: T[] = [];
   let assessments: ReviewSummary['assessments'];
   let cursor = 0;
   for (;;) {
      const page = await data.readTaskData<Page<T>>(target, '/reviews', { ...query, cursor: String(cursor), limit: bound ? '5' : '20' }, signal);
      if (page.section !== query.section || !Array.isArray(page.items) ||
         String(page.group_id ?? '') !== (query.group_id ?? '') || String(page.review_id ?? '') !== (query.review_id ?? '') ||
         (page.member_id ?? '') !== (query.member_id ?? '')) throw new WorkbenchError('reviewBindingMissing');
      // Group detail pages echo the durable group/member selector. Legacy detail also carries run/product metadata.
      if (bound && ((query.review_id || page.run_id != null) && page.run_id !== bound.run_id ||
         (query.review_id || page.product_id != null) && page.product_id !== bound.product_id ||
         !query.member_id && page.verdict != null && page.verdict !== bound.verdict)) throw new WorkbenchError('reviewBindingMissing');
      if (cursor === 0) assessments = page.assessments;
      items.push(...page.items);
      const next = page.next_cursor;
      if (next == null) {
         if (page.has_more || page.total != null && items.length !== page.total ||
            page.total == null && page.has_more !== false && page.next_cursor === undefined) throw new WorkbenchError('reviewPagesIncomplete');
         return { items, assessments };
      }
      if (!positiveInt(next) || next <= cursor || !page.items.length || page.has_more === false ||
         bound && next !== items.length) throw new WorkbenchError('reviewPagesIncomplete');
      cursor = next;
   }
}

export async function readReviewRounds(data: WorkbenchData, target: Target, summary: ReviewSummary, signal: AbortSignal) {
   const panel = positiveInt(summary.group_id);
   const { items: records } = await reviewPages<ReviewSummary>(data, target, { section: panel ? 'groups' : 'legacy' }, signal);
   const sequenceOf = (row: ReviewSummary) => panel ? row.config_sha256 : row.reviewer_kind;
   const idOf = (row: ReviewSummary) => panel ? row.group_id : row.review_id;
   const matches = records.filter(r => r && positiveInt(idOf(r)) && r.run_id && r.product_id && positiveInt(r.round) &&
      (!summary.run_id || r.run_id === summary.run_id) && (!summary.product_id || r.product_id === summary.product_id) &&
      (!summary.round || r.round === summary.round) && (!sequenceOf(summary) || sequenceOf(r) === sequenceOf(summary)) &&
      (panel ? r.group_id === summary.group_id && (summary.complete == null || r.complete === summary.complete) :
         !summary.review_id || r.review_id === summary.review_id) &&
      (panel && summary.current === false && summary.verdict == null || (r.verdict ?? null) === (summary.verdict ?? null)));
   if (matches.length !== 1) throw new WorkbenchError('reviewBindingMissing');
   const record = matches[0];
   const inRun = records.filter(r => r && r.run_id === record.run_id && positiveInt(r.round) && positiveInt(idOf(r)));
   // IDs are ordered within this task's legacy or group list. Round numbers
   // are only comparable within one run and reviewer sequence.
   const selectedID = idOf(record)!;
   const newerRunRecord = records.some(r => r && r.run_id && r.run_id !== record.run_id &&
      positiveInt(idOf(r)) && idOf(r)! > selectedID);
   const sequence = sequenceOf(record);
   const later = inRun.filter(r => r.round! > record.round!);
   const superseded = sequence && later.some(r => sequenceOf(r) === sequence);
   const ambiguous = later.some(r => !sequence || !sequenceOf(r));
   const position = superseded || summary.current === false ? 'historical'
      : summary.current === true && !ambiguous && !newerRunRecord ? 'current' : 'unconfirmed';
   const previous = inRun.filter(r => sequence && sequenceOf(r) === sequence && r.product_id &&
      r.round === record.round! - 1 && (panel ? r.group_id! < record.group_id! : r.review_id! < record.review_id!));
   return { record, position, recheckRun: newerRunRecord && position === 'unconfirmed', previous: previous.length === 1 ? previous[0] : undefined } as const;
}

export function reviewQuery(record: ReviewSummary, member?: string, section = 'findings'): Record<string, string> {
   return record.group_id ? { section, group_id: String(record.group_id), ...(member && { member_id: member }) }
      : { section, review_id: String(record.review_id) };
}

export async function readFindings(data: WorkbenchData, target: Target, record: ReviewSummary, member: string | undefined,
   section: string, signal: AbortSignal) {
   const { items: rows, assessments } = await reviewPages<Finding>(data, target, reviewQuery(record, member, section), signal, record);
   const expected = member ? section === 'findings' ? record.members?.find(m => m.member_id === member)?.finding_count : undefined : record.finding_count;
   if (expected != null && rows.length !== expected ||
      rows.some(r => !r || typeof r !== 'object' ||
         [r.id, r.severity, r.file, r.lines, r.title, r.evidence, r.required_fix].some(v => v != null && typeof v !== 'string') ||
         r.sources != null && (!Array.isArray(r.sources) || r.sources.some(s => !s || typeof s.member_id !== 'string' || typeof s.finding_id !== 'string')))) {
      throw new WorkbenchError('reviewPagesIncomplete');
   }
   const ids = rows.flatMap(r => r.id ? [r.id] : []);
   if (new Set(ids).size !== ids.length) throw new WorkbenchError('reviewPagesIncomplete');
   return { rows: rows.sort((a, b) => Number(b.severity === 'blocker') - Number(a.severity === 'blocker')), assessments };
}

export async function readCheckedItems(data: WorkbenchData, target: Target, record: ReviewSummary,
   member: string | undefined, revised: boolean, signal: AbortSignal) {
   const query = reviewQuery(record, member, revised ? 'revised_checked_items' : 'checked_items');
   const { items } = await reviewPages<string | { text?: string; member_id?: string }>(data, target, query, signal, record);
   return items.map(item => {
      const text = typeof item === 'string' ? item : item?.text;
      if (typeof text !== 'string' || !text.trim()) throw new WorkbenchError('reviewPagesIncomplete');
      const owner = typeof item === 'object' ? item.member_id : member;
      if (owner != null && (typeof owner !== 'string' || member && member !== owner)) throw new WorkbenchError('reviewBindingMissing');
      return { text, member: owner };
   });
}

interface ReworkRound {
   round: number; previous_round?: number; receipt_ids?: string[];
   blocking_findings: number; advisory_findings: number; resolved_blockers: number;
   possible_repeat_blockers?: string[]; new_blockers?: string[];
}

export async function readReviewComparison(data: WorkbenchData, card: Card, current: ReviewSummary,
   previous: ReviewSummary, receiptIDs: string[], signal: AbortSignal) {
   const report = await data.readTaskData<{ task_id: string; run_id?: string; generation?: number; rework?: ReworkRound[] }>(
      card, '/evidence', { section: 'run_eval' }, signal);
   if (report.run_id !== current.run_id || (report.generation ?? null) !== (card.generation ?? null)) return;
   const matches = report.rework?.filter(r => r.round === current.round && r.previous_round === previous.round &&
      r.receipt_ids?.some(id => receiptIDs.includes(id)) && r.blocking_findings + r.advisory_findings === current.finding_count &&
      Number.isSafeInteger(r.resolved_blockers) && r.resolved_blockers >= 0 &&
      [r.new_blockers, r.possible_repeat_blockers].every(v => v == null || Array.isArray(v) && v.every(s => typeof s === 'string' && s.trim())));
   return matches?.length === 1 ? matches[0] : undefined;
}
