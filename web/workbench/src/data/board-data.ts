import type { Repair, RepairFacts, RepairWrite } from './targeted-repair.ts';
import { checkPlanConflict, checkSavedPlan, projectPlans, type PlanDraft, type PlanPage, type SavedPlan } from './plan-drafts.ts';
import type { ActivityPage } from './live-activity.ts';
import { localizedLabel, WorkbenchError, type MessageKey, type Translate } from '../i18n/locale.ts';
import { type BoardPage, type Card, type Filters, type Gap, type SubmissionNotice, type Target } from '../model/board-model.ts';
import { filterParams } from '../model/board-routes.ts';
import { normalizeInsights } from '../model/board-insights.ts';
import type { EffectiveUsagePage, FrozenInstructions, InputPage, SavedView, ValidationPreview, ViewPage } from './insights-data.ts';
import type { InputReceiptSurface, NodeInventory } from '../model/worker-evidence.ts';
import { eventOwner, type Brief, type ChangeEvent, type Changes, type Goal, type HistoryPage, type HistoryView } from './goals-brief-data.ts';

type BoardResult = { page: BoardPage; etag?: string } | { notModified: true };

export interface GitHubRepo {
   repo: string; full_name: string; owner: string; name: string; default_branch: string;
   color_tag: string; enabled: boolean; last_synced_at: string; open_prs: number; open_issues: number;
}
export interface GitHubBinding { repo: string; full_name: string }
export interface GitHubEvidence {
   evidence_version: number; head_sha: string; evidence_complete: boolean; evidence_incomplete_reason: string; evidence_synced_at: string;
   review_status: string; check_status: string; review_decision: string; rollup_state: string;
   stale_pending_rereview: boolean; changes_requested: boolean; history_complete: boolean; history_incomplete_reason: string;
}
export interface PRReview {
   review_id: string; author: string; state: string; commit_sha: string; submitted_at: string;
   is_dismissed: boolean; effective: boolean; stale: boolean; conflicting_state?: string; sample_head_sha: string;
}
export interface PRCheck {
   kind: string; check_id: string; source_id: string; workflow_id: string; run_id: string; run_attempt: number | null; is_latest: boolean | null;
   commit_sha: string; name: string; status: string; conclusion: string; result: string; conflicting_state?: string;
   started_at: string; completed_at: string; execution_evidence: string; evidence_ref: string; details_url: string;
}
export interface PRDetail extends GitHubEvidence {
   internal_partial?: boolean;
   repo_full_name: string; number: number; reviews: PRReview[]; previous_reviews: PRReview[]; checks: PRCheck[]; history: PRCheck[];
   internal: {
      task_id: string; state: string; blocker?: string; run_id?: string; publication_run_id?: string; review_run_id?: string; product_id?: string; review_round?: number; verdict?: string;
      commit?: string; comparison: string; accepted: boolean; host_checks: { criterion: string; state: string }[];
   }[];
}
export interface GitHubItem {
   evidence?: GitHubEvidence;
   id: string; repo_full_name: string; item_type: string; number: number; title: string; state: string;
   is_draft: boolean; author: string; labels: string[]; url: string; created_at: string; updated_at: string;
}
export interface GitHubProjectItem {
   id: string; project_id: string; project_title: string; repo_full_name: string; content_type: string;
   content_number: number; title: string; status_name: string; priority: string; iteration: string;
   url: string; updated_at: string;
}
export interface GitHubActivity {
   id: string; repo_full_name: string; activity_type: string; occurred_at: string; activity_date: string;
   title: string; summary: string; ref_id: string; url: string;
}
export interface GitHubHeatmapDay { date: string; count: number; commits: number; prs: number; issues: number }
export interface GitHubSyncState { scope: string; last_synced_at: string; status: string; error_message?: string }
export interface GitHubBoard {
   year: number; date: string; repos: GitHubRepo[]; available_repos: GitHubBinding[]; items: GitHubItem[];
   projects: GitHubProjectItem[]; heatmap: GitHubHeatmapDay[];
   daily: { date: string; activities: GitHubActivity[] }; sync_state: GitHubSyncState[];
}
interface GitHubSyncResult {
   repos: { repo: string; full_name: string; status: string; error_message?: string; items: number; activities: number }[];
   projects: number; warnings?: string[];
}

export interface BoardCapabilities {
   default_node?: string;
   task_sources?: string[];
   can_act: boolean;
   can_submit: boolean;
   can_control: boolean;
   can_answer: boolean;
   can_read_drafts?: boolean;
   can_save_drafts?: boolean;
   can_propose_repair?: boolean;
   can_confirm_repair?: boolean;
}

export interface BoardQuery {
   source?: string;
   cursor?: string;
   root?: string;
   memberCursor?: string;
   standaloneOnly?: boolean;
}

interface WireGroup {
   task_source?: string;
   project_id: string | null;
   root: Card;
   root_matched?: boolean;
   summary: BoardPage['groups'][number]['summary'];
   members: Card[];
   final_acceptance: Card | null;
   next_member_cursor: string | null;
   missing_sources: Gap[] | null;
}

interface WirePage extends Omit<BoardPage, 'groups' | 'filters' | 'insights'> {
   groups: WireGroup[];
   insights?: unknown;
   filters: {
      projects: string[] | null;
      display_phases: string[] | null;
      responsible: string[] | null;
      nodes: string[] | null;
   };
}

export class BoardRequestError extends WorkbenchError {
   readonly status: number;
   readonly code?: string;
   readonly serverMessage?: string;
   readonly binding?: WriteBinding;

   constructor(status: number, code?: string, serverMessage?: string, binding?: WriteBinding) {
      super(status === 401 || status === 403 ? 'signInRequired'
         : status === 404 ? 'taskInaccessible'
         : isUnresolvedCode(code) ? 'requestUncertain'
         : status === 409 && (!code || issueConflictCodes.has(code)) ? 'requestConflict' : 'requestFailed');
      this.name = 'BoardRequestError';
      this.status = status;
      this.code = code;
      this.serverMessage = serverMessage;
      this.binding = binding;
   }
}

interface WriteBinding {
   task_source?: string;
   request_id?: string;
   node_ref?: string;
}

export function isAccessDenied(error: unknown): error is BoardRequestError {
   return error instanceof BoardRequestError && [401, 403, 404].includes(error.status);
}

// The aggregate, member continuations and details have independent polling
// clocks but share the same session. Retire their validators and in-flight
// requests synchronously, before a delayed success or 304 can publish.
// Null names the native authority when the registry has no local alias.
type Revoke = (error: BoardRequestError, source?: string | null) => void;
const readers = new WeakMap<WorkbenchData, Set<Revoke>>();

export function boardAccessAffected(data: WorkbenchData, source: string | undefined, owner?: string | null) {
   const local = data.localTaskSource?.() ?? null;
   return owner === undefined || source === 'all' || (source ?? local) === (owner ?? local);
}

export function watchBoardAccess(data: WorkbenchData, revoke: Revoke) {
   let active = readers.get(data);
   if (!active) readers.set(data, active = new Set());
   active.add(revoke);
   return () => { active.delete(revoke); };
}

export function invalidateBoardAccess(data: WorkbenchData, error: unknown, source?: string) {
   if (!isAccessDenied(error)) return;
   const owner = error.status === 401 || source === 'all' ? undefined : source ?? null;
   for (const revoke of readers.get(data) ?? []) revoke(error, owner);
}

const issueConflictCodes = new Set([
   'CONFLICT', 'ISSUE_CONFLICT', 'STALE_REQUEST', 'DECISION_CONFLICT', 'PRODUCT_CHANGED',
   'IDEMPOTENCY_CONFLICT', 'BINDING_CHANGED', 'STOPPED', 'BUSY',
]);

function isUnresolvedCode(code?: string) {
   return code === 'REQUEST_UNRESOLVED' || code === 'EXECUTION_UNKNOWN' || code === 'NODE_TIMEOUT';
}

export function isUncertainWrite(error: unknown) {
   return !(error instanceof BoardRequestError) || error.status >= 500 || isUnresolvedCode(error.code);
}

export function isIssueConflict(error: unknown) {
   return error instanceof BoardRequestError && (error.code ? issueConflictCodes.has(error.code) : error.status === 409);
}

export function canKeepPreviousPage(error: unknown) {
   return !(error instanceof BoardRequestError && [400, 401, 403, 404, 409].includes(error.status));
}

interface Envelope {
   schema_version: number;
   ok: boolean;
   data: unknown;
}

async function unwrap<T>(response: Response, plan?: PlanDraft): Promise<T> {
   if (!response.ok) {
      const body = await response.json().catch(() => undefined);
      const message = body?.error?.message;
      const data = body?.data;
      if (plan && body?.error?.code === 'STALE_REQUEST') checkPlanConflict(plan, data);
      const binding = isUnresolvedCode(body?.error?.code) && typeof data?.task_source === 'string' && typeof data?.request_id === 'string'
         ? { task_source: data.task_source, request_id: data.request_id, node_ref: typeof data.node_ref === 'string' ? data.node_ref : undefined }
         : undefined;
      throw new BoardRequestError(response.status, body?.error?.code, typeof message === 'string' ? message.slice(0, 320) : undefined, binding);
   }
   const envelope: Envelope = await response.json();
   if (envelope?.schema_version !== 1 || envelope.ok !== true || !envelope.data || typeof envelope.data !== 'object') {
      throw new WorkbenchError('invalidResponse');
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

export interface DecisionReceipt {
   recorded_at?: number;
   version: number;
   receipt_id: string;
   state: 'recorded';
   occurrence: Occurrence;
}

interface ControlReceipt {
   Task: { ID: string };
   State: 'applied' | 'prepared';
   Detail?: { decision?: DecisionReceipt; answer_recorded_by_request?: boolean };
}

export interface QuestionRef {
   id: string;
   occurrenceId: string;
   runId?: string | null;
   generation?: number | null;
}

type DecisionLookup = Omit<QuestionRef, 'id'> & { id?: string };

function checkReceipt(receipt: DecisionReceipt, target: Target, question: DecisionLookup) {
   if (receipt.version !== 1 || receipt.state !== 'recorded' || !receipt.receipt_id ||
       receipt.occurrence?.kind !== 'answer' || receipt.occurrence.task_id !== target.task_id ||
       receipt.occurrence.occurrence_id !== question.occurrenceId || !receipt.occurrence.question_id ||
       question.id && receipt.occurrence.question_id !== question.id ||
       question.runId !== undefined && (receipt.occurrence.run_id ?? null) !== question.runId ||
       question.generation !== undefined && (receipt.occurrence.generation ?? null) !== question.generation) {
      throw new WorkbenchError('wrongDecision');
   }
   return receipt;
}

const labels: Partial<Record<string, MessageKey>> = {
   none: 'none', execution_host: 'executionHost', parent_scheduler: 'parentScheduler', operator: 'operator',
   controller: 'controller', human: 'human', worker: 'worker', reviewer: 'reviewer', node: 'node', upstream_member: 'upstreamTask',
};

export function responsibleLabel(id: string, t: Translate) {
   return localizedLabel(labels, id, t);
}

export function normalizeBoard(wire: WirePage): BoardPage {
   if (!Array.isArray(wire.groups) || !wire.filters || !Number.isSafeInteger(wire.snapshot_sequence) ||
      !Number.isSafeInteger(wire.assigned_count) ||
      wire.groups.some((group) => !group?.root?.task_id || !group.summary || !Array.isArray(group.members))) {
      throw new WorkbenchError('invalidBoard');
   }
   const options = (ids: string[] | null) => (ids ?? []).map((id) => ({ id, label: id }));
   return {
      ...(wire.sources && {
         sources: wire.sources, source_errors: wire.source_errors, node_sources: wire.node_sources,
         partial: wire.partial, view_digest: wire.view_digest,
      }),
      snapshot_sequence: wire.snapshot_sequence,
      assigned_count: wire.assigned_count,
      next_cursor: wire.next_cursor,
      missing_sources: wire.missing_sources ?? [],
      insights: normalizeInsights(wire.insights),
      filters: {
         projects: options(wire.filters.projects),
         phases: options(wire.filters.display_phases),
         responsible: options(wire.filters.responsible),
         nodes: options(wire.filters.nodes).map(option => {
            const owners = wire.node_sources?.[option.id];
            return owners?.length ? { ...option, label: owners.join(', ') + ' · ' + option.id } : option;
         }),
      },
      groups: wire.groups.map((group) => {
         const card = (source: Card) => {
            const id = group.root.task_source;
            if (group.task_source && group.task_source !== id || source.task_source && source.task_source !== id ||
                source.task_ref && source.task_ref !== id + ':' + source.task_id ||
                source.root_task_ref && source.root_task_ref !== id + ':' + group.root.task_id) throw new WorkbenchError('wrongTask');
            return {
               ...source, ...(id && { task_source: id, task_ref: id + ':' + source.task_id }),
               title: source.title || source.child_key || source.task_id,
               project_id: group.project_id,
            };
         };
         const root = card(group.root);
         const parent = root.kind === 'parent';
         const members = group.final_acceptance ? [...group.members, group.final_acceptance] : group.members;
         return {
            ...(root.task_source && { task_source: root.task_source, root_task_ref: root.task_ref }),
            root_task_id: root.task_id, title: root.title, root, kind: parent ? 'parent' : 'standalone',
            root_matched: group.root_matched ?? true,
            cards: parent ? members.map(card) : [root],
            summary: group.summary, next_member_cursor: group.next_member_cursor,
            missing_sources: group.missing_sources,
         };
      }),
   };
}

// A digest identifies a view, not its position in the refresh order.
// The hook admits only the latest request before comparing view sequences.
export function preferBoardPage(previous: BoardPage | undefined, incoming: BoardPage) {
   return !previous || previous.view_digest !== incoming.view_digest || incoming.snapshot_sequence >= previous.snapshot_sequence;
}

type TaskReadPath = '' | '/reviews' | '/trace' | '/evidence' | '/inbox' | '/inputs' | '/delivery-facts';

// A server-rendered page owns permission refresh and sign-in recovery.
// Static mounts handle access errors in the individual views.
export function createHTTPData(apiBase: string, transport: typeof fetch = fetch, page?: { onUnauthorized(): void }) {
   const lifetime = new AbortController();
   async function request(url: string, init: RequestInit & { headers: Headers; signal: AbortSignal }) {
      if (!page) return transport(url, init);
      if (lifetime.signal.aborted) throw new BoardRequestError(401);
      const signal = AbortSignal.any([init.signal, lifetime.signal]);
      const result = await transport(url, { ...init, signal });
      signal.throwIfAborted();
      if (result.status === 401) {
         lifetime.abort();
         page.onUnauthorized();
         throw new BoardRequestError(401);
      }
      return result;
   }
   // Keep the authority on every detail request, including independent
   // activity refreshes and child links. Native IDs remain receipt bindings.
   let localSource: string | undefined;
   let remoteSources: string[] = [];
   let canAnswer: boolean | undefined;
   let repairAccess = { propose: false, confirm: false };
   let capabilityRequest = 0;
   let appliedCapabilities = 0;
   const capabilityListeners = new Set<(caps: BoardCapabilities) => void>();
   let decisionAccess = new AbortController();
   function publishCapabilities(caps: BoardCapabilities, version: number, signal: AbortSignal) {
      if (signal.aborted || version < appliedCapabilities) return;
      appliedCapabilities = version;
      if (caps.can_answer) {
         if (decisionAccess.signal.aborted) decisionAccess = new AbortController();
      } else {
         decisionAccess.abort();
      }
      // Drop the aggregate and any active detail as soon as an authority
      // leaves this login. Its last board response can still be in flight.
      for (const owner of [localSource, ...remoteSources]) {
         if (owner && !caps.task_sources?.includes(owner)) {
            invalidateBoardAccess(client, new BoardRequestError(403, 'FORBIDDEN'), owner);
         }
      }
      localSource = caps.task_sources?.[0];
      remoteSources = caps.task_sources?.slice(1).filter(Boolean) ?? [];
      canAnswer = caps.can_answer;
      repairAccess = { propose: caps.can_propose_repair === true, confirm: caps.can_confirm_repair === true };
      for (const listener of capabilityListeners) listener(caps);
   }
   function decisionSignal(signal: AbortSignal) {
      if (lifetime.signal.aborted) throw new BoardRequestError(401);
      if (decisionAccess.signal.aborted) throw new BoardRequestError(403);
      return AbortSignal.any([signal, decisionAccess.signal]);
   }
   function readSelectors(target: Target, query: Record<string, string> = {}) {
      const params = new URLSearchParams({ ...query, ...childSelector(target) });
      if (target.task_source) params.set('source', target.task_source);
      return params;
   }
   const taskPath = (target: Target) => 'tasks/' + encodeURIComponent(target.root_task_id);
   const childSelector = (target: Target): Record<string, string> =>
      target.task_id !== target.root_task_id ? { child_task_id: target.task_id } : {};

   function get(path: string, params: URLSearchParams, headers: Headers, signal: AbortSignal) {
      const query = params.toString();
      return request(apiBase + path + (query ? '?' + query : ''), {
         method: 'GET', credentials: 'same-origin', cache: 'no-store', redirect: 'error', headers, signal,
      });
   }

   async function post<T>(path: string, body: object, signal: AbortSignal, key?: string, plan?: PlanDraft) {
      const headers = new Headers({ Accept: 'application/json', 'Content-Type': 'application/json' });
      if (key) headers.set('Idempotency-Key', key);
      return unwrap<T>(await request(apiBase + path, {
         method: 'POST', credentials: 'same-origin', cache: 'no-store', redirect: 'error', signal,
         headers, body: JSON.stringify(body),
      }), plan);
   }

   function requireNative(target: Target) {
      if (target.task_source && target.task_source !== localSource) throw new WorkbenchError('wrongTask');
   }

   function repairPath(root: Target, issue: string, confirm = false) {
      requireNative(root);
      if (!repairAccess.propose || confirm && !repairAccess.confirm || root.run_id ||
          root.task_id !== root.root_task_id || !/^issue-[0-9a-f]{32}$/.test(issue)) throw new BoardRequestError(403);
      return 'board/issues/' + issue + '/workflow';
   }

   function verifyAuthority(value: { task_source?: string }, target: Target) {
      if (value.task_source !== target.task_source) throw new WorkbenchError('wrongTask');
   }

   function controlTarget(target: Target): Target {
      return { ...target, task_source: target.task_source ?? (remoteSources.length ? localSource : undefined) };
   }

   async function control(target: Target, path: string, body: object, key: string, signal: AbortSignal) {
      const receipt = await post<ControlReceipt & WriteBinding>(taskPath(target) + path,
         { ...childSelector(target), ...body, ...(target.task_source && { source: target.task_source }) }, signal, key);
      const remoteStop = path === '/stop' && target.task_source && target.task_source !== localSource;
      if (receipt.task_source && receipt.task_source !== target.task_source ||
          remoteStop && (receipt.task_source !== target.task_source || receipt.request_id !== key) ||
          receipt.Task?.ID !== target.task_id || !['prepared', 'applied'].includes(receipt.State)) {
         throw new WorkbenchError('invalidControlResult');
      }
      return receipt;
   }

   async function readTaskData<T extends { task_id?: string; task_source?: string }>(
      target: Target, path: TaskReadPath,
      query: Record<string, string>, signal: AbortSignal,
   ): Promise<T> {
      if (path === '/inbox') signal = decisionSignal(signal);
      const params = readSelectors(target, query);
      const response = await get(taskPath(target) + path, params, new Headers({ Accept: 'application/json' }), signal);
      const data = await unwrap<T>(response);
      signal.throwIfAborted();
      verifyAuthority(data, target);
      if (data.task_id !== target.task_id && !(path === '/inbox' && data.task_id === target.root_task_id)) throw new WorkbenchError('wrongTask');
      return data;
   }

   const viewPath = (project: string) => 'projects/' + encodeURIComponent(project) + '/views';
   const taskProjectionPath = (task: string, section: string) => 'tasks/' + encodeURIComponent(task) + '/' + section;

   async function readProjection<T>(path: string, query: Record<string, string>, signal: AbortSignal) {
      return unwrap<T>(await get(path, new URLSearchParams(query), new Headers({ Accept: 'application/json' }), signal));
   }

   const client = {
      serverRendered: Boolean(page),
      localTaskSource: () => localSource,
      watchCapabilities(listener: (caps: BoardCapabilities) => void) {
         capabilityListeners.add(listener);
         return () => { capabilityListeners.delete(listener); };
      },
      async readBrief(expand: boolean, signal: AbortSignal) {
         const brief = await readProjection<Brief>('brief', expand ? { expand: 'true' } : {}, signal);
         if (!Array.isArray(brief.tasks)) throw new WorkbenchError('projectionUnavailable');
         return brief;
      },
      async readGoal(task: string, signal: AbortSignal) {
         const goal = await readProjection<Goal>(taskProjectionPath(task, 'goal'), {}, signal);
         if (goal.task_id !== task) throw new WorkbenchError('wrongTask');
         return goal;
      },
      async readHistory(view: HistoryView, cursor: string | undefined, signal: AbortSignal) {
         const result = await readProjection<HistoryPage>('tasks', { history_view: view, limit: '20', ...(cursor && { cursor }) }, signal);
         if (!Array.isArray(result.tasks)) throw new WorkbenchError('projectionUnavailable');
         return result;
      },
      async readChanges(task: string, since: string, signal: AbortSignal) {
         const page = await readProjection<Changes>(taskProjectionPath(task, 'changes'), { since, limit: '20' }, signal);
         if (page.task_id !== task) throw new WorkbenchError('wrongTask');
         if (!Array.isArray(page.events)) throw new WorkbenchError('projectionUnavailable');
         if (page.events.some((event) => !matchesChangeOwner(event, task)) ||
             page.has_more && (!page.next_cursor || eventOwner(page.next_cursor) !== task || page.next_cursor === since)) {
            throw new WorkbenchError('wrongTask');
         }
         return page;
      },
      async readChangeEvent(task: string, eventID: string, signal: AbortSignal) {
         if (eventOwner(eventID) !== task) throw new WorkbenchError('wrongTask');
         const event = await readProjection<ChangeEvent>(taskProjectionPath(task, 'events/' + eventID), {}, signal);
         if (event.event_id !== eventID || !matchesChangeOwner(event, task)) {
            throw new WorkbenchError('wrongTask');
         }
         return event;
      },
      canReadQuestions(target: Target) {
         return canAnswer ?? !target.task_source;
      },
      async resolveTaskLink(target: Target, signal: AbortSignal) {
         if (!target.task_source) return undefined;
         const params = new URLSearchParams({
            source: target.task_source, root_task_id: target.root_task_id, task_id: target.task_id,
         });
         try {
            const ids = await unwrap<Partial<Pick<Target, 'root_task_id' | 'task_id'>>>(
               await get('board/task-link', params, new Headers({ Accept: 'application/json' }), signal));
            if (ids.root_task_id === undefined && ids.task_id === undefined) return undefined;
            if (typeof ids.root_task_id !== 'string' || typeof ids.task_id !== 'string' ||
                !/^task-[0-9a-f]{32}$/.test(ids.root_task_id) || !/^task-[0-9a-f]{32}$/.test(ids.task_id)) {
               throw new WorkbenchError('wrongTask');
            }
            return { root_task_id: ids.root_task_id, task_id: ids.task_id };
         } catch (error) {
            if (error instanceof BoardRequestError && error.status === 404 && !error.code) return undefined;
            throw error;
         }
      },
      async readCapabilities(signal: AbortSignal) {
         const version = ++capabilityRequest;
         try {
            const caps = await unwrap<BoardCapabilities>(await get('board/capabilities', new URLSearchParams(), new Headers({ Accept: 'application/json' }), signal));
            if (typeof caps.can_answer === 'boolean') publishCapabilities(caps, version, signal);
            return caps;
         } catch (error) {
            if (isAccessDenied(error) && error.status !== 404) {
               publishCapabilities({ can_act: false, can_control: false, can_answer: false, can_submit: false }, version, signal);
            }
            throw error;
         }
      },
      async readBoard(filters: Filters, query: BoardQuery, etag: string | undefined, signal: AbortSignal): Promise<BoardResult> {
         const params = filterParams(filters);
         const authority = query.source ?? filters.board_source;
         if (authority) params.set('source', authority);
         if (query.cursor) params.set('cursor', query.cursor);
         if (query.root) params.set('root_task_id', query.root);
         if (query.memberCursor) params.set('member_cursor', query.memberCursor);
         if (query.standaloneOnly) params.set('standalone_only', 'true');
         const headers = new Headers({ Accept: 'application/json' });
         if (etag) headers.set('If-None-Match', etag);
         const result = await get('execution-board', params, headers, signal);
         if (result.status === 304 && etag) return { notModified: true };
         const page = normalizeBoard(await unwrap<WirePage>(result));
         // An older native reader may return a full page for a targeted
         // read. Select only the requested root before projecting its members.
         if (query.root && page.groups.length) {
            page.groups = page.groups.filter(lane => lane.root_task_id === query.root);
            if (!page.groups.length) throw new WorkbenchError('wrongTask');
         }
         if (page.groups.some(lane => (authority === 'all' ? !lane.task_source : lane.task_source !== authority) ||
            lane.cards.some(card => card.task_source !== lane.task_source || card.root_task_id !== lane.root_task_id))) {
            throw new WorkbenchError('wrongTask');
         }
         return { page, etag: result.headers.get('ETag') ?? undefined };
      },
      readTaskData,
      async readInputReceipts(target: Target, signal: AbortSignal, cursor?: number) {
         const params = readSelectors(target, { details: 'true' });
         if (cursor != null) params.set('cursor', String(cursor));
         const result = await unwrap<InputReceiptSurface & { task_source?: string }>(await get(taskPath(target) + '/surface', params, new Headers({ Accept: 'application/json' }), signal));
         verifyAuthority(result, target);
         if (result.task?.task_id !== target.task_id) throw new WorkbenchError('wrongTask');
         return result;
      },
      async readWorkerNodes(signal: AbortSignal, source?: string) {
         return unwrap<NodeInventory>(await get('nodes', new URLSearchParams(source ? { source } : {}), new Headers({ Accept: 'application/json' }), signal));
      },
      activityStream(target: Target) {
         const query = readSelectors(target).toString();
         return apiBase + taskPath(target) + '/activity/stream' + (query ? '?' + query : '');
      },
      async readActivity(target: Target, after: string, signal: AbortSignal) {
         const params = readSelectors(target);
         if (after) params.set('after_cursor', after);
         const result = await unwrap<ActivityPage>(await get(taskPath(target) + '/activity', params, new Headers({ Accept: 'application/json' }), signal));
         verifyAuthority(result, target);
         if (target.task_source && result.task_id !== target.task_id) throw new WorkbenchError('wrongTask');
         return result;
      },
      taskReadHref(target: Target, path: TaskReadPath, query: Record<string, string> = {}) {
         const params = readSelectors(target, query).toString();
         return apiBase + taskPath(target) + path + (params ? '?' + params : '');
      },
      async readViews(project: string, signal: AbortSignal, cursor?: string) {
         const params = new URLSearchParams(cursor ? { cursor } : {});
         const page = await unwrap<ViewPage>(await get(viewPath(project), params, new Headers({ Accept: 'application/json' }), signal));
         if (page.items?.some((view) => view.project_id !== project)) throw new WorkbenchError('wrongProjectViews');
         return page;
      },
      async saveView(view: SavedView, key: string, signal: AbortSignal) {
         const saved = await post<SavedView>(viewPath(view.project_id), { view }, signal, key);
         if (saved.project_id !== view.project_id || !saved.id || view.id && saved.id !== view.id ||
             !Number.isSafeInteger(saved.revision) || saved.revision !== (view.revision ?? 0) + 1) {
            throw new WorkbenchError('wrongViewRevision');
         }
         return saved;
      },
      repairAccess: () => repairAccess,
      async readRepairFacts(root: Target, issue: string, child: string, signal: AbortSignal) {
         return post<RepairFacts>(repairPath(root, issue) + '/evidence',
            { target: { task_id: root.task_id, child_task_id: child } }, signal);
      },
      async readRepair(root: Target, issue: string, signal: AbortSignal) {
         const flow = await readProjection<{ repair?: Repair }>(repairPath(root, issue), {}, signal);
         return flow.repair;
      },
      async writeRepair(root: Target, issue: string, value: RepairWrite, key: string, signal: AbortSignal) {
         const path = repairPath(root, issue, value.action === 'apply_repair');
         const flow = await post<{ repair?: Repair }>(path, value, signal, key);
         return flow.repair;
      },
      async readPlans(project: string, signal: AbortSignal, cursor?: string) {
         const params = new URLSearchParams(cursor ? { cursor } : {});
         const page = await unwrap<PlanPage>(await get('board/me/drafts', params, new Headers({ Accept: 'application/json' }), signal));
         return projectPlans(page, project, cursor);
      },
      async savePlan(draft: PlanDraft, key: string, signal: AbortSignal) {
         const saved = await post<SavedPlan>('board/me/drafts', { draft }, signal, key, draft);
         return checkSavedPlan(draft, saved);
      },
      validateSpec(spec: object, repo: string, node: string, signal: AbortSignal) {
         return post<ValidationPreview>('validate', { spec, ...(repo && { repo }), ...(node && { node }) }, signal);
      },
      async readInstructions(target: Target, signal: AbortSignal) {
         type Spec = { worker_contract?: FrozenInstructions };
         const result = await readTaskData<{ task_id: string; spec?: Spec; document?: { spec?: Spec } }>(
            target, '/evidence', { section: 'spec' }, signal);
         return (result.spec ?? result.document?.spec)?.worker_contract;
      },
      readInputs(target: Target, signal: AbortSignal, cursor?: number) {
         return readTaskData<InputPage>(target, '/inputs', { limit: '20', ...(cursor != null && { cursor: String(cursor) }) }, signal);
      },
      async addInput(target: Target, body: { text?: string; withdraw_input_id?: string; supersedes_input_id?: string }, key: string, signal: AbortSignal) {
         requireNative(target);
         const record = await post<{ TaskID: string; ID: string; Revision: number }>(
            taskPath(target) + '/inputs', { ...childSelector(target), ...body }, signal, key);
         if (record.TaskID !== target.task_id || !record.ID || !Number.isSafeInteger(record.Revision) || record.Revision < 1) {
            throw new WorkbenchError('wrongInputRevision');
         }
         return record;
      },
      readEffectiveUsage(target: Target, signal: AbortSignal, cursor?: number) {
         return readTaskData<EffectiveUsagePage>(target, '/evidence',
            { section: 'usage', limit: '20', ...(cursor != null && { cursor: String(cursor) }) }, signal);
      },
      async answer(target: Target, question: QuestionRef, answer: string, key: string, signal: AbortSignal) {
         signal = decisionSignal(signal);
         const receipt = await control(controlTarget(target), '/questions/' + encodeURIComponent(question.id) + '/answer',
            { answer, occurrence_id: question.occurrenceId }, key, signal);
         signal.throwIfAborted();
         if (receipt.State === 'prepared') return undefined;
         if (!receipt.Detail?.decision) throw new WorkbenchError('missingDecision');
         return {
            decision: checkReceipt(receipt.Detail.decision, target, question),
            recordedByRequest: receipt.Detail.answer_recorded_by_request === true,
         };
      },
      async readDecision(target: Target, question: DecisionLookup, signal: AbortSignal) {
         signal = decisionSignal(signal);
         const response = await get(taskPath(target) + '/decisions/' + encodeURIComponent(question.occurrenceId),
            readSelectors(target), new Headers({ Accept: 'application/json' }), signal);
         const receipt = await unwrap<DecisionReceipt & { task_source?: string }>(response);
         signal.throwIfAborted();
         verifyAuthority(receipt, target);
         return checkReceipt(receipt, target, question);
      },
      repositories(signal: AbortSignal) {
         return get('repositories', new URLSearchParams(), new Headers({ Accept: 'application/json' }), signal)
            .then(response => unwrap<{ repositories: { alias: string }[] }>(response));
      },
      pinCreationNode(node: string) {
         if (node.includes(':')) return node;
         if (remoteSources.length !== 1) throw new WorkbenchError('wrongTask');
         return remoteSources[0] + ':' + node;
      },
      async createTask(spec: { repo: string }, node: string, key: string, signal: AbortSignal) {
         const receipt = await post<{ task_id: string } & WriteBinding & SubmissionNotice>('board/tasks', { repo: spec.repo, spec, ...(node && { node }) }, signal, key);
         const source = node.includes(':') ? node.split(':', 1)[0] : undefined;
         if (!receipt.task_id || receipt.task_source !== source ||
             source && (receipt.node_ref !== node || receipt.request_id !== key)) {
            throw new WorkbenchError('invalidControlResult');
         }
         return receipt;
      },
      controlTarget,
      stop(target: Target, key: string, signal: AbortSignal) {
         return control(target, '/stop', {}, key, signal);
      },
      resume(target: Target, key: string, signal: AbortSignal, binding?: { run_id: string; generation: number | null; control_epoch: number | null }) {
         return control(controlTarget(target), '/resume', binding ? { expected_binding: { ...binding, only_if_blocked: true } } : {}, key,
            binding ? decisionSignal(signal) : signal);
      },
      async readGitHubBoard(year: number, date: string, repo: string, signal: AbortSignal) {
         const params = new URLSearchParams({ year: String(year), date });
         if (repo) params.set('repo', repo);
         return unwrap<GitHubBoard>(await get('github/board', params, new Headers({ Accept: 'application/json' }), signal));
      },
      async readPREvidence(repo: string, number: number, signal: AbortSignal) {
         const params = new URLSearchParams({ repo, number: String(number) });
         return unwrap<PRDetail>(await get('github/pr-evidence', params, new Headers({ Accept: 'application/json' }), signal));
      },
      refreshPREvidence(repo: string, number: number, key: string, signal: AbortSignal) {
         return post<PRDetail>('github/pr-evidence', { repo, number, refresh: true }, signal, key);
      },
      githubSync(repo: string, key: string, signal: AbortSignal) {
         return post<GitHubSyncResult>('github/sync', repo ? { repo } : {}, signal, key);
      },
      githubAddRepo(repo: string, colorTag: string, key: string, signal: AbortSignal) {
         return post<GitHubRepo>('github/repositories', colorTag ? { repo, color_tag: colorTag } : { repo }, signal, key);
      },
      githubUpdateRepo(repo: string, update: { enabled?: boolean; color_tag?: string }, key: string, signal: AbortSignal) {
         return post<GitHubRepo>('github/repositories/' + encodeURIComponent(repo) + '/update', update, signal, key);
      },
      async githubRemoveRepo(repo: string, key: string, signal: AbortSignal) {
         await post<Record<string, never>>('github/repositories/' + encodeURIComponent(repo) + '/remove', {}, signal, key);
      },
   };
   return client;
}

function matchesChangeOwner(event: ChangeEvent, task: string) {
   return eventOwner(event.event_id) === task && (event.event_id.startsWith('dag:') || event.task_id === task);
}

export type WorkbenchData = ReturnType<typeof createHTTPData>;
