import { phaseInfo, type BoardPage, type Card, type Filters, type Gap, type Target } from './board-model.ts';
import { filterParams } from './board-routes.ts';

export type BoardResult = { page: BoardPage; etag?: string } | { notModified: true };

export interface BoardQuery {
   cursor?: string;
   root?: string;
   memberCursor?: string;
}

interface WireGroup {
   project_id: string | null;
   root: Card;
   summary: BoardPage['groups'][number]['summary'];
   members: Card[];
   final_acceptance: Card | null;
   next_member_cursor: string | null;
   missing_sources: Gap[] | null;
}

interface WirePage extends Omit<BoardPage, 'groups' | 'filters'> {
   groups: WireGroup[];
   filters: {
      projects: string[] | null;
      display_phases: string[] | null;
      responsible: string[] | null;
      nodes: string[] | null;
   };
}

export class BoardRequestError extends Error {
   readonly status: number;
   readonly code?: string;

   constructor(status: number, code?: string) {
      super(status === 401 || status === 403 ? '请登录或核对执行工作台权限。'
         : status === 404 ? '该任务或证据不可访问。'
         : status === 409 ? '任务状态已变化，或请求需要等待对账。' : '暂时无法完成工作台请求。');
      this.name = 'BoardRequestError';
      this.status = status;
      this.code = code;
   }
}

export function isAccessDenied(error: unknown) {
   return error instanceof BoardRequestError && [401, 403, 404].includes(error.status);
}

export function canKeepPreviousPage(error: unknown) {
   return !(error instanceof BoardRequestError && [400, 401, 403, 404, 409].includes(error.status));
}

interface Envelope {
   schema_version: number;
   ok: boolean;
   data: unknown;
}

async function unwrap<T>(response: Response): Promise<T> {
   if (!response.ok) {
      const body = await response.json().catch(() => undefined);
      throw new BoardRequestError(response.status, body?.error?.code);
   }
   const envelope: Envelope = await response.json();
   if (envelope?.schema_version !== 1 || envelope.ok !== true || !envelope.data || typeof envelope.data !== 'object') {
      throw new Error('接口返回了无法读取的数据。');
   }
   return envelope.data as T;
}

interface Occurrence {
   occurrence_id: string;
   kind: string;
   task_id: string;
   question_id: string;
   run_id?: string | null;
   generation?: number | null;
}

interface DecisionReceipt {
   version: number;
   receipt_id: string;
   state: 'recorded';
   occurrence: Occurrence;
}

interface ControlReceipt {
   Task: { ID: string };
   State: 'applied' | 'prepared';
   Detail?: { decision?: DecisionReceipt };
}

export interface QuestionRef {
   id: string;
   occurrenceId: string;
}

type DecisionLookup = { occurrenceId: string; id?: string };

function checkReceipt(receipt: DecisionReceipt, target: Target, question: DecisionLookup) {
   if (receipt.version !== 1 || receipt.state !== 'recorded' || !receipt.receipt_id ||
       receipt.occurrence?.kind !== 'answer' || receipt.occurrence.task_id !== target.task_id ||
       receipt.occurrence.occurrence_id !== question.occurrenceId || !receipt.occurrence.question_id ||
       question.id && receipt.occurrence.question_id !== question.id) {
      throw new Error('接口返回了其他问题的决定回执。');
   }
   return receipt;
}

const labels: Record<string, string> = {
   none: '无', execution_host: '执行宿主', parent_scheduler: '父任务调度器', operator: '操作者',
   controller: '控制端', human: '人工', worker: '执行器', node: '节点', upstream_member: '上游任务',
};

export function responsibleLabel(id: string) {
   return labels[id] ?? id;
}

export function normalizeBoard(wire: WirePage): BoardPage {
   if (!Array.isArray(wire.groups) || !wire.filters || !Number.isSafeInteger(wire.snapshot_sequence) ||
      !Number.isSafeInteger(wire.assigned_count) ||
      wire.groups.some((group) => !group?.root?.task_id || !group.summary || !Array.isArray(group.members))) {
      throw new Error('执行看板接口返回了无法读取的数据。');
   }
   const options = (ids: string[] | null, label = (id: string) => id) =>
      (ids ?? []).map((id) => ({ id, label: label(id) }));
   return {
      snapshot_sequence: wire.snapshot_sequence,
      assigned_count: wire.assigned_count,
      next_cursor: wire.next_cursor,
      missing_sources: wire.missing_sources ?? [],
      filters: {
         projects: options(wire.filters.projects),
         phases: options(wire.filters.display_phases, (id) => phaseInfo(id)[1]),
         responsible: options(wire.filters.responsible, responsibleLabel),
         nodes: options(wire.filters.nodes),
      },
      groups: wire.groups.map((group) => {
         const card = (source: Card) => ({
            ...source,
            title: source.title || source.child_key || source.task_id,
            project_id: group.project_id,
         });
         const root = card(group.root);
         const parent = root.kind === 'parent';
         const members = group.final_acceptance ? [...group.members, group.final_acceptance] : group.members;
         return {
            root_task_id: root.task_id, title: root.title, root, kind: parent ? 'parent' : 'standalone',
            cards: parent ? members.map(card) : [root],
            summary: group.summary, next_member_cursor: group.next_member_cursor,
            missing_sources: group.missing_sources,
         };
      }),
   };
}

export function preferBoardPage(previous: BoardPage | undefined, incoming: BoardPage) {
   return !previous || incoming.snapshot_sequence >= previous.snapshot_sequence;
}

export function createHTTPData(apiBase: string, request: typeof fetch = fetch) {
   const taskPath = (target: Target) => 'tasks/' + encodeURIComponent(target.root_task_id);
   const childSelector = (target: Target): Record<string, string> =>
      target.task_id !== target.root_task_id ? { child_task_id: target.task_id } : {};

   function get(path: string, params: URLSearchParams, headers: Headers, signal: AbortSignal) {
      const query = params.toString();
      return request(apiBase + path + (query ? '?' + query : ''), {
         method: 'GET', credentials: 'same-origin', cache: 'no-store', redirect: 'error', headers, signal,
      });
   }

   async function post(target: Target, path: string, body: object, key: string, signal: AbortSignal) {
      const response = await request(apiBase + taskPath(target) + path, {
         method: 'POST', credentials: 'same-origin', cache: 'no-store', redirect: 'error', signal,
         headers: new Headers({ Accept: 'application/json', 'Content-Type': 'application/json', 'Idempotency-Key': key }),
         body: JSON.stringify({ ...childSelector(target), ...body }),
      });
      const receipt = await unwrap<ControlReceipt>(response);
      if (receipt.Task?.ID !== target.task_id || !['prepared', 'applied'].includes(receipt.State)) {
         throw new Error('接口返回了其他任务或无法识别的操作结果。');
      }
      return receipt;
   }

   return {
      async readBoard(filters: Filters, query: BoardQuery, etag: string | undefined, signal: AbortSignal): Promise<BoardResult> {
         const params = filterParams(filters);
         if (query.cursor) params.set('cursor', query.cursor);
         if (query.root) params.set('root_task_id', query.root);
         if (query.memberCursor) params.set('member_cursor', query.memberCursor);
         const headers = new Headers({ Accept: 'application/json' });
         if (etag) headers.set('If-None-Match', etag);
         const result = await get('execution-board', params, headers, signal);
         if (result.status === 304 && etag) return { notModified: true };
         return { page: normalizeBoard(await unwrap<WirePage>(result)), etag: result.headers.get('ETag') ?? undefined };
      },
      async readTaskData<T extends { task_id?: string }>(
         target: Target, path: '' | '/trace' | '/evidence' | '/inbox',
         query: Record<string, string>, signal: AbortSignal,
      ): Promise<T> {
         const params = new URLSearchParams(query);
         if (target.task_id !== target.root_task_id) params.set('child_task_id', target.task_id);
         const response = await get(taskPath(target) + path,
            params, new Headers({ Accept: 'application/json' }), signal);
         const data = await unwrap<T>(response);
         if (data.task_id !== target.task_id && !(path === '/inbox' && data.task_id === target.root_task_id)) throw new Error('接口返回了其他任务的数据。');
         return data;
      },
      async answer(target: Target, question: QuestionRef, answer: string, key: string, signal: AbortSignal) {
         const receipt = await post(target, '/questions/' + encodeURIComponent(question.id) + '/answer',
            { answer, occurrence_id: question.occurrenceId }, key, signal);
         if (receipt.State === 'prepared') return undefined;
         if (!receipt.Detail?.decision) throw new Error('答复缺少决定回执。');
         return checkReceipt(receipt.Detail.decision, target, question);
      },
      async readDecision(target: Target, question: DecisionLookup, signal: AbortSignal) {
         const response = await get(taskPath(target) + '/decisions/' + encodeURIComponent(question.occurrenceId),
            new URLSearchParams(childSelector(target)), new Headers({ Accept: 'application/json' }), signal);
         return checkReceipt(await unwrap<DecisionReceipt>(response), target, question);
      },
      resume(target: Target, key: string, signal: AbortSignal) {
         return post(target, '/resume', {}, key, signal);
      },
   };
}

export type WorkbenchData = ReturnType<typeof createHTTPData>;
