import { WorkbenchError } from '../i18n/locale.ts';

export interface PlanDraft {
   project_id: string;
   id?: string;
   revision?: number;
   title: string;
   objective: string;
   source?: string;
   repo?: string;
   node?: string;
   spec?: object;
   messages?: { id: string; text: string }[];
   template_id?: string;
   template_version?: number;
   published_issue?: string;
}

export type SavedPlan = PlanDraft & { id: string; revision: number };
export interface PlanPage {
   items: SavedPlan[] | null;
   has_more: boolean;
   next_cursor?: string;
}

function validRevision(draft: SavedPlan) {
   return typeof draft?.id === 'string' && !!draft.id && typeof draft.project_id === 'string' &&
      Number.isSafeInteger(draft.revision) && draft.revision > 0 &&
      typeof draft.title === 'string' && typeof draft.objective === 'string' &&
      (draft.repo === undefined || typeof draft.repo === 'string') && (draft.node === undefined || typeof draft.node === 'string') &&
      (draft.spec === undefined || !!draft.spec && typeof draft.spec === 'object' && !Array.isArray(draft.spec));
}

export function projectPlans(page: PlanPage, project: string, cursor?: string): PlanPage {
   if (!project || !Array.isArray(page.items ?? []) || page.has_more && (!page.next_cursor || page.next_cursor === cursor)) {
      throw new WorkbenchError('invalidResponse');
   }
   return { ...page, items: (page.items ?? []).filter(draft => {
      if (!validRevision(draft)) throw new WorkbenchError('invalidResponse');
      return draft.project_id === project && !draft.published_issue;
   }) };
}

export class PlanConflict extends WorkbenchError {
   readonly current: SavedPlan;
   readonly fields: string[];
   constructor(current: SavedPlan, fields: string[]) {
      super('requestConflict');
      this.current = current;
      this.fields = fields;
   }
}

export function checkPlanConflict(sent: PlanDraft, data?: { current?: SavedPlan; changed_fields?: string[] }) {
   const current = data?.current;
   if (!current || !validRevision(current) || current.project_id !== sent.project_id || current.id !== sent.id ||
       current.revision <= (sent.revision ?? 0)) return;
   const fields = Array.isArray(data.changed_fields) ? data.changed_fields.filter(field =>
      ['title', 'objective', 'source', 'repo', 'node', 'spec', 'messages', 'published_issue'].includes(field)) : [];
   throw new PlanConflict(current, fields);
}

function canonical(value: unknown): string {
   return JSON.stringify(value, (_, item) => item && typeof item === 'object' && !Array.isArray(item)
      ? Object.fromEntries(Object.keys(item).sort().map(key => [key, item[key]])) : item);
}

export function checkSavedPlan(sent: PlanDraft, saved: SavedPlan) {
   if (!validRevision(saved) || saved.published_issue || saved.project_id !== sent.project_id ||
      sent.id && saved.id !== sent.id || saved.revision !== (sent.revision ?? 0) + 1 ||
      (saved.repo ?? '') !== (sent.repo ?? '') || (saved.node ?? '') !== (sent.node ?? '') ||
      canonical(saved.spec) !== canonical(sent.spec)) throw new WorkbenchError('wrongPlanRevision');
   return saved;
}
