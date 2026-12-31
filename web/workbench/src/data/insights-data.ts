import type { Translate } from '../i18n/locale.ts';
import { isTemporalSort, type BoardSort, type Card, type SubmissionNotice, type Filters, type TemporalSort } from '../model/board-model.ts';
import type { View } from '../model/board-routes.ts';
import type { PreflightSummary } from '../model/worker-evidence.ts';

export const cardProperties = [
   ['id', 'taskID'], ['project', 'project'], ['node', 'node'], ['responsible', 'responsible'],
] as const;
type Property = (typeof cardProperties)[number][0];

export interface DisplayPreferences {
   layout: 'list' | 'board';
   hide_passed: boolean;
   group_by: 'parent' | 'none';
   sort: 'authority' | 'title' | 'recent' | TemporalSort;
   properties: Property[];
}

export const defaultDisplay: DisplayPreferences = {
   layout: 'board', hide_passed: false, group_by: 'none', sort: 'authority', properties: ['id', 'project'],
};

export interface SavedView {
   id?: string;
   revision?: number;
   project_id: string;
   name: string;
   layout: string;
   // Legacy issue view fields are retained when updating.
   search?: string;
   stage?: string;
   assignee?: string;
   execution?: Partial<Omit<DisplayPreferences, 'layout'> & Omit<Filters, 'project_id' | 'sort'> & { view: View }>;
}

export interface ViewPage {
   items: SavedView[] | null;
   next_cursor?: string;
   has_more: boolean;
}

export function openSavedView(saved: SavedView) {
   const execution = saved.execution;
   const view = execution?.view === 'standalone' || execution?.view === 'inbox' ? execution.view : 'board';
   const sort = execution?.sort;
   const display: DisplayPreferences = {
      layout: saved.layout === 'list' ? 'list' : 'board',
      hide_passed: execution?.hide_passed ?? defaultDisplay.hide_passed,
      group_by: execution?.group_by ?? defaultDisplay.group_by,
      sort: sort === 'title' || sort === 'recent' || isTemporalSort(sort) ? sort : defaultDisplay.sort,
      properties: execution?.properties ?? defaultDisplay.properties,
   };
   const filters: Filters = {
      project_id: saved.project_id,
      search: execution ? execution.search : saved.search,
      display_phase: execution?.display_phase,
      responsible: execution?.responsible,
      node: execution?.node,
      assigned_to_me: view === 'inbox' || execution?.assigned_to_me || undefined,
      ...(isTemporalSort(display.sort) && { sort: display.sort }),
   };
   return { route: { view, filters }, display } as const;
}

export function saveView(project: string, name: string, view: View, filters: Filters, display: DisplayPreferences, existing?: SavedView): SavedView {
   const { layout, hide_passed, group_by, sort, properties } = display;
   const { search, display_phase, responsible, node, assigned_to_me } = filters;
   return { ...existing, project_id: project, name, layout, execution: {
      view, search, display_phase, responsible, node, assigned_to_me, hide_passed, group_by, sort, properties,
   } };
}

export function cardOrder(a: Card, b: Card, sort: BoardSort, locale = 'zh-CN') {
   const byID = () => a.task_id.localeCompare(b.task_id);
   if (sort === 'project' || sort === 'responsible') {
      const field = sort === 'project' ? 'project_id' : 'responsible';
      const left = a[field] ?? '';
      const right = b[field] ?? '';
      if (left && !right) return -1;
      if (!left && right) return 1;
      return left.localeCompare(right, locale) || a.title.localeCompare(b.title, locale) || byID();
   }
   if (sort === 'title') return a.title.localeCompare(b.title, locale) || byID();
   if (sort === 'recent') {
      const observed = (card: Card) => Date.parse(card.last_observed_at ?? '') || 0;
      return observed(b) - observed(a) || byID();
   }
   return 0;
}

export interface PlannedHandoff {
   provider_child_key: string;
   consumer_child_key: string;
   relation?: 'direct' | 'ancestor';
   deliverable: string | null;
   status: 'coarse' | 'declared' | 'unassigned';
   available_when: 'provider_passed' | null;
   hint?: string;
}

export interface ValidationPreview extends SubmissionNotice {
   scope_comparisons?: import('./merge-preview.ts').Comparison[];
   valid: boolean;
   role?: string;
   repo?: string;
   backend?: string;
   base_commit?: string;
   spec_sha256?: string;
   max_parallel?: number;
   acceptance?: { id: string; checks?: string[][]; requires_loopback?: boolean; precheck?: boolean }[];
   evidence_plan?: {
      criterion_id: string;
      kind: string;
      description: string;
      status: 'child_mapped' | 'final_only' | 'unmapped';
      contributions: { child_key: string; criterion_id: string; kind: string }[];
   }[];
   dependency_graph?: {
      nodes: { child_key: string; depends_on: string[]; deliverables: string[]; execution_node_id?: string; spec_sha256?: string }[];
      handoffs: PlannedHandoff[];
   };
   preflight?: PreflightSummary;
}

export interface FrozenInstructions {
   objective?: string;
   scope?: string;
   authorization?: string;
   agent?: { kind?: string; model?: string };
   validation_scope?: string;
   acceptance?: { id: string; kind?: string; description?: string }[];
}

interface InputRevision {
   materials?: { path?: string; commit?: string }[];
   id: string;
   revision: number;
   actor: string;
   origin: string;
   text?: string;
   timestamp: number;
   withdraw_input_id?: string;
   supersedes_input_id?: string;
}

export interface InputPage {
   task_id: string;
   stored_revision: number;
   inputs: InputRevision[];
   next_cursor?: number;
}

export interface InputProgress {
   stored_revision?: number;
   selected_revision?: number;
   prepared_revision?: number;
   native_offered_revision?: number;
   native_ack_revision?: number;
   consumed_revision?: number;
   covered_revision?: number;
   native_delivery_state?: string;
   delivery_mode?: string;
   pending?: boolean;
}

export interface VerificationDisposition {
   run_id: string;
   event_id: number;
   product_id: string;
   attempt: number;
   input_revision: number;
   responsible: string;
   reason: string;
   action: string;
   issues: {
      criterion_id: string;
      normalized_fingerprint: string;
      attribution: string;
      responsible: string;
      code: string;
      basis: string;
      receipt_id?: string;
      auto_reworks: number;
      environment_rechecks: number;
   }[];
}

export interface VerificationLedger {
   latest?: VerificationDisposition;
   history?: VerificationDisposition[];
}

export function verificationForRun(ledger: VerificationLedger | undefined, run: string | undefined) {
   if (!run) return undefined;
   if (ledger?.latest?.run_id === run) return ledger.latest;
   const history = ledger?.history ?? [];
   for (let i = history.length - 1; i >= 0; i--) {
      const entry = history[i];
      if (entry.run_id === run) return entry;
   }
}

interface UsageFields {
   input_tokens: number | null;
   output_tokens: number | null;
   total_tokens: number | null;
   reasoning_tokens: number | null;
   cache_read_tokens: number | null;
   cache_write_tokens: number | null;
   native_cost: number | null;
   currency?: string | null;
   estimated_cost?: number | null;
   estimated_currency?: string | null;
}

interface EffectiveSample extends UsageFields {
   cursor: number;
   run_id: string | null;
   attempt: number | null;
   source: string | null;
   scope: string | null;
   mode: string;
}

interface UsageSummary extends UsageFields {
   samples: number;
   observed_attempts: number;
   recorded_attempts: number;
   historical_unknown: boolean;
}

export interface EffectiveUsagePage {
   task_id: string;
   usage?: UsageSummary;
   samples: EffectiveSample[];
   next_cursor: number | null;
}

export interface PriceEstimate {
   amount: number;
   currency: string;
   price_version: string;
}

export function money(t: Translate, formatNumber: (value: number) => string, amount?: number | null, currency?: string | null) {
   return amount != null && Number.isFinite(amount) && amount >= 0 && currency && /^[A-Z]{3}$/.test(currency)
      ? formatNumber(amount) + ' ' + currency : t('unknown');
}

export function usageCoverage(summary: UsageSummary) {
   const { observed_attempts, recorded_attempts, historical_unknown } = summary;
   return { observed: observed_attempts, recorded: recorded_attempts, historical: historical_unknown,
      complete: recorded_attempts > 0 && observed_attempts === recorded_attempts && !historical_unknown };
}
