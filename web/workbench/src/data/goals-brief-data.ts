import type { RemoteDeliveryReminder } from '../model/standalone-delivery.ts';

export interface Brief {
   tasks: BriefTask[];
   considered?: number;
   omitted?: number;
   unknown?: number;
   partial?: boolean;
}

interface BriefTask {
   task_id: string;
   state: string;
   activity?: string;
   objective?: string;
   action?: string;
   action_task_id?: string;
   goal_task_id?: string;
   blocker?: string;
   stage?: string;
   attempt?: number;
   run_id?: string;
   event_id?: string;
   delivery_reminders?: RemoteDeliveryReminder[];
}

interface GoalAlignmentItem {
   criterion_id: string;
   kind: string;
   description?: string;
   state: string;
   latest_receipt_id?: string;
   candidate_children?: string[];
   guidance: string;
}

interface GoalUnmappedItem {
   source: string;
   task_id: string;
   id: string;
   description?: string;
   review_id?: string;
   guidance: string;
}

export interface Goal {
   task_id: string;
   anchor_task_id?: string;
   objective?: string;
   tasks?: GoalTask[] | null;
   edges?: { from_task_id: string; to_task_id: string; kind: string }[] | null;
   criteria?: GoalCriterion[] | null;
   alignment?: {
      original_gaps?: GoalAlignmentItem[];
      unmapped_items?: GoalUnmappedItem[];
   };
   issues?: string[] | null;
}

interface GoalTask {
   task_id: string;
   status: string;
   run_id?: string;
   generation?: number;
   archived?: boolean;
   next?: { operation: string };
   decisions?: { kind: string; run_id?: string; event_id?: number; history_receipt_id?: number }[];
}

export interface GoalCriterion {
   id: string;
   kind: string;
   description?: string;
   state: string;
   evidence?: GoalEvidence[] | null;
}

interface GoalEvidence {
   task_id: string;
   criterion_id: string;
   state: string;
   reason?: string;
   source?: string;
   run_id?: string;
   product_id?: string;
   receipt_id?: string;
   generation?: number;
   contribution?: boolean;
}

export const historyViews = ['history', 'archived', 'pending-acceptance'] as const;
export type HistoryView = (typeof historyViews)[number];

export interface HistoryPage {
   tasks: HistoryTask[];
   next_cursor?: string | null;
}

interface HistoryTask {
   task_id: string;
   status: string;
   parent_task_id?: string | null;
   pending_acceptance?: boolean;
   history?: {
      archived?: boolean;
      inherited_archive?: boolean;
      intent?: HistoryReceipt;
      visibility?: HistoryReceipt;
      retirement?: HistoryReceipt;
   };
}

interface HistoryReceipt {
   action: string;
   replacement_task_id?: string;
   recorded_at?: string;
}

export interface Changes {
   task_id: string;
   events: ChangeEvent[];
   next_cursor?: string;
   has_more?: boolean;
   gap?: { reason?: string };
   resync_required?: boolean;
}

export interface ChangeEvent {
   task_id: string;
   event_id: string;
   kind: string;
   state?: string;
   at?: string;
   run_id?: string;
   facts?: Record<string, unknown>;
}

export function eventOwner(event: string) {
   return /^(?:sqlite|dag):(task-[0-9a-f]{32}):[1-9][0-9]*$/.exec(event)?.[1];
}
