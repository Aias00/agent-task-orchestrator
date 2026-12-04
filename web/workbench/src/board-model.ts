import type { PlannedHandoff } from './insights-data.ts';

export const phases = [
   ['waiting_dependency', '等待前置', 'text-slate-500'],
   ['queued', '排队中', 'text-sky-500'],
   ['running', '执行中', 'text-indigo-500'],
   ['verifying', '校验／审阅', 'text-violet-500'],
   ['awaiting_parent_receipt', '等待系统登记', 'text-violet-500'],
   ['needs_input', '需人工答复', 'text-amber-500'],
   ['awaiting_acceptance', '待原入口验收', 'text-amber-500'],
   ['reconciling', '产物待对账', 'text-orange-500'],
   ['blocked', '需介入／失败', 'text-red-500'],
   ['stopping', '收尾中', 'text-orange-500'],
   ['stopped', '已停止', 'text-slate-500'],
   ['passed', '已通过', 'text-emerald-500'],
   ['notifying', '交付通知中', 'text-violet-500'],
   ['unknown', '观测缺口', 'text-slate-500'],
] as const;

export type DisplayPhase = (typeof phases)[number][0];

export function phaseInfo(phase: string) {
   return phases.find(([id]) => id === phase) ?? phases[phases.length - 1];
}

export interface Target {
   root_task_id: string;
   task_id: string;
   run_id?: string | null;
   occurrence_id?: string;
}

export interface Gap {
   source: string;
   code: string;
   task_id: string;
   observed_at?: string | null;
}

export interface ProductBinding {
   task_id: string;
   run_id: string | null;
   generation: number | null;
   product_id: string;
}

export interface Dependency {
   upstream_task_id?: string;
   upstream_key?: string;
   expected_product?: string;
   criterion_id?: string;
   reason?: string;
   product?: ProductBinding;
}

export interface Card extends Target {
   kind: 'standalone' | 'parent' | 'child' | 'final';
   title: string;
   child_key?: string;
   display_phase: DisplayPhase;
   raw_status?: string;
   raw_reason?: string;
   review?: string;
   project_id?: string | null;
   generation?: number | null;
   product_id?: string;
   responsible?: string;
   node?: string | null;
   phase_since?: string | null;
   last_observed_at?: string | null;
   checks_passed_at?: string | null;
   active_worker?: boolean | null;
   worker_starts?: number | null;
   activity?: string;
   next_step?: string;
   reason?: string;
   assigned_to_me?: boolean;
   allowed_actions?: string[] | null;
   questions?: { question_id: string; occurrence_id?: string }[];
   dependencies?: Dependency[];
   waiting_for?: Dependency[];
   deliverables?: string[];
   planned_handoffs?: PlannedHandoff[];
   reconciliation?: { reason?: string; affected_dependencies?: Dependency[]; product?: ProductBinding };
   missing_sources?: Gap[] | null;
}

export interface LaneSummary {
   passed: number;
   child_count: number;
   matched_count: number;
   total_count: number;
   max_parallel: number;
   active_workers: number | null;
   observed_members: number;
   execution_count: number;
   worker_starts?: number | null;
   waiting_on?: { task_id?: string; display_phase: DisplayPhase; responsible: string; reason?: string };
}

export interface Lane {
   root_task_id: string;
   title: string;
   kind: 'parent' | 'standalone';
   root: Card;
   root_matched?: boolean;
   cards: Card[];
   summary: LaneSummary;
   next_member_cursor?: string | null;
   missing_sources?: Gap[] | null;
}

export interface Option {
   id: string;
   label: string;
}

export interface Filters {
   project_id?: string;
   display_phase?: string;
   responsible?: string;
   node?: string;
   assigned_to_me?: boolean;
   search?: string;
}

export interface BoardPage {
   groups: Lane[];
   next_cursor: string | null;
   snapshot_sequence: number;
   assigned_count: number;
   missing_sources: Gap[];
   filters: { projects: Option[]; phases: Option[]; responsible: Option[]; nodes: Option[] };
}

export function canAppearInInbox(card: Card) {
   return card.display_phase !== 'awaiting_acceptance' && card.assigned_to_me === true &&
      card.allowed_actions?.includes('answer') === true &&
      card.questions?.some((ref) => Boolean(ref.occurrence_id)) === true;
}

const gapReasons: Record<string, string> = {
   diff_unavailable: '无法读取 Git 差异',
   observation_unavailable: '缺少可核实的执行采样',
   execution_binding_unavailable: '无法将父任务登记的运行与本地执行记录关联',
   observation_stale: '最近一次执行采样已过期',
   active_worker_unavailable: '缺少执行器活动记录',
   worker_exit_unsettled: '执行器已退出，运行结果尚待登记',
};

export function gapReason(code: string) {
   return gapReasons[code] ?? code;
}

export function gapText({ source, task_id, code, observed_at }: Gap) {
   const reason = gapReason(code);
   return [source, task_id, reason, observed_at].filter(Boolean).join(' · ');
}

export function visibleGroups(page: BoardPage | undefined, view: string) {
   return (page?.groups ?? []).flatMap((lane) => {
      const cards = lane.cards.filter((card) => {
         if (view === 'inbox') return canAppearInInbox(card);
         if (view === 'standalone') return lane.kind === 'standalone' && !card.project_id;
         return true;
      });
      return cards.length || view === 'board' ? [{ ...lane, cards }] : [];
   });
}

export function visibleColumns(groups: Lane[], hidePassed: boolean, selectedPhase?: string) {
   const occupied = new Set(groups.flatMap((lane) => lane.cards.map((card) => phaseInfo(card.display_phase)[0])));
   if (selectedPhase) return phases.filter(([phase]) => phase === selectedPhase);
   return phases.filter(([phase]) => {
      if (phase === 'passed' && hidePassed) return false;
      return occupied.has(phase);
   });
}

export function sameTask(a: Target, b: Target) {
   return a.root_task_id === b.root_task_id && a.task_id === b.task_id;
}
