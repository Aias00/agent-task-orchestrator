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
   ['unknown', '观测缺口', 'text-slate-500'],
] as const;

export type DisplayPhase = (typeof phases)[number][0];

export function phaseInfo(phase: string) {
   return phases.find(([id]) => id === phase) ?? phases[phases.length - 1];
}

export interface Target {
   root_task_id: string;
   task_id: string;
   run_id?: string;
}

export interface Card extends Target {
   title: string;
   display_phase: DisplayPhase;
   raw_status?: string;
   project_id?: string;
   project_name?: string;
   generation?: number;
   product_id?: string;
   responsible?: string;
   node?: string;
   phase_since?: string | null;
   last_observed_at?: string | null;
   next_step?: string;
   reason_code?: string;
   allowed_actions?: string[];
   question?: { item_type: string; occurrence_id: string; can_answer: boolean };
}

export interface Lane {
   root_task_id: string;
   title: string;
   kind: 'parent' | 'standalone';
   cards: Card[];
   parent_status?: string;
   passed_count?: number;
   total_count?: number;
   matched_count?: number;
   parallel_limit?: number;
   active_count?: number | null;
   waiting_for?: string[];
   missing_sources?: string[];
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
   next_cursor?: string;
   snapshot_seq?: number;
   inbox_count?: number | null;
   missing_sources?: string[];
   filters?: { projects?: Option[]; responsible?: Option[]; nodes?: Option[] };
}

export interface Dependency {
   task_id: string;
   title?: string;
   expected?: string;
   criterion_id?: string;
   product_id?: string;
   receipt?: string;
   waiting?: boolean;
}

export interface RunEvidence {
   id: string;
   status?: string;
   started_at?: string;
   checks?: string[];
   receipts?: string[];
   errors?: string[];
   logs?: string[];
   tokens?: number | null;
   product_id?: string;
   trace?: string[];
}

export interface TaskDetail {
   card: Card;
   description?: string;
   dependencies?: Dependency[];
   runs?: RunEvidence[];
}

export function canAppearInInbox(card: Card) {
   return card.display_phase !== 'awaiting_acceptance' &&
      card.question?.item_type === 'question' &&
      Boolean(card.question.occurrence_id) &&
      card.question.can_answer === true;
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
