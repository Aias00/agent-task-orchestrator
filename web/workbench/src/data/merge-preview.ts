import type { WorkbenchData } from './board-data.ts';
import type { Card } from '../model/board-model.ts';

export interface Comparison {
   left: string; right: string; status?: string; read_scope_unknown: boolean;
   omitted_overlaps?: number;
   overlaps: { path: string; kind: string; coarse_directory_overlap?: boolean }[];
}

interface Files {
   paths_complete: boolean;
   shared_files?: string[] | null;
   conflict_files?: string[] | null;
   auto_mergeable_files?: string[] | null;
}

interface Step extends Files {
   status: string; base_oid?: string; left_oid?: string; right_oid: string; tree_oid?: string; temporary_commit_oid?: string;
}

interface Candidate {
   source: string; task_id?: string; child?: string; commit_oid: string; tree_oid?: string; product_id?: string; generation: number;
}

export interface Preview extends Files {
   status: string; resolution_oid?: string; mode: string; complete: boolean; stale: boolean; cached: boolean; previewed_at: string;
   base_oid: string; repository: string; preview_fingerprint: string; policy_sha256: string; algorithm_version: string;
   integration_id?: string; steps?: Step[]; candidates?: Candidate[];
}

function requireEvidence(ok: unknown): asserts ok {
   if (!ok) throw Error('Inconsistent merge preview');
}

function paths(value?: string[] | null): Set<string> {
   requireEvidence(Array.isArray(value) && value.every(path => typeof path === 'string' && path.length > 0 && !path.includes('\0')));
   const result = new Set(value);
   requireEvidence(value.length === result.size);
   return result;
}

function samePaths(left: Set<string>, right: Set<string>) {
   return left.size === right.size && [...left].every(path => right.has(path));
}

function checkFiles(files: Files, conflict: boolean) {
   const shared = paths(files.shared_files);
   const conflicts = paths(files.conflict_files);
   requireEvidence(typeof files.paths_complete === 'boolean');
   if (!conflict) requireEvidence(files.paths_complete && conflicts.size === 0);
   if (files.paths_complete) {
      requireEvidence(!conflict || conflicts.size > 0);
      const automatic = paths(files.auto_mergeable_files);
      requireEvidence(samePaths(new Set([...shared].filter(path => !conflicts.has(path))), automatic));
   } else requireEvidence(files.auto_mergeable_files === null);
   return { shared, conflicts };
}

function validateReport(report: Preview, args: Record<string, string>) {
   const { steps, candidates } = report;
   const pair = report.mode === 'pair';
   const digest = (value: string) => typeof value === 'string' && /^[a-f0-9]{64}$/.test(value);
   requireEvidence(report.mode === args.preview_mode && (pair || report.mode === 'ordered_dependencies') &&
      report.cached === (args.preview_cache === 'only') && report.stale === false && typeof report.complete === 'boolean' &&
      typeof report.paths_complete === 'boolean' && digest(report.preview_fingerprint) && digest(report.policy_sha256) &&
      digest(report.repository) && report.algorithm_version === 'merge-tree-ort-v2' &&
      typeof report.previewed_at === 'string' && Number.isFinite(Date.parse(report.previewed_at)) &&
      typeof report.base_oid === 'string' && /^[a-f0-9]{40}([a-f0-9]{24})?$/.test(report.base_oid) &&
      Array.isArray(steps) && Array.isArray(candidates) && candidates.length > 0);
   const oid = (value?: string) => typeof value === 'string' && value.length === report.base_oid.length && /^[a-f0-9]+$/.test(value);
   if (pair) {
      requireEvidence(steps.length === 1 && candidates.length === 2 && report.resolution_oid === undefined && report.integration_id === undefined &&
         (!args.base_oid || report.base_oid === args.base_oid));
   } else {
      requireEvidence(steps.length === candidates.length && /^task-[a-f0-9]{32}$/.test(report.integration_id ?? '') &&
         (report.resolution_oid === undefined || oid(report.resolution_oid)));
   }
   for (const [i, c] of candidates.entries()) {
      requireEvidence(oid(c.commit_oid) && Number.isSafeInteger(c.generation) && c.generation >= 0);
      if (c.source === 'product') {
         requireEvidence(/^task-[a-f0-9]{32}$/.test(c.task_id ?? '') && /^product-[a-f0-9]{64}$/.test(c.product_id ?? '') &&
            typeof c.child === 'string' && c.child.length > 0 && oid(c.tree_oid));
      } else {
         requireEvidence(pair && c.source === 'explicit' && c.generation === 0 && c.task_id === undefined && c.product_id === undefined &&
            c.child === undefined && c.tree_oid === undefined);
      }
      if (pair) requireEvidence((i === 0 ? args.left : args.right) === (c.task_id ?? c.commit_oid));
   }

   let head = pair ? candidates[0].commit_oid : report.resolution_oid ?? report.base_oid;
   let status = 'clean', completePaths = true, stopped = false;
   const shared = new Set<string>(), conflicts = new Set<string>();
   for (const [i, step] of steps.entries()) {
      requireEvidence(step.right_oid === candidates[pair ? 1 : i].commit_oid && typeof step.paths_complete === 'boolean');
      if (pair) requireEvidence(step.base_oid === report.base_oid && step.temporary_commit_oid === undefined);
      if (stopped || step.status === 'not_previewed') {
         requireEvidence((stopped || i === 0 && report.status === 'unavailable') && step.status === 'not_previewed' &&
            step.left_oid === undefined && step.base_oid === undefined && emptyStep(step));
         stopped = true;
         continue;
      }
      requireEvidence(step.left_oid === head);
      if (step.status === 'covered') {
         requireEvidence(!pair && step.base_oid === undefined && emptyStep(step));
         continue;
      }
      if (step.status === 'unavailable') {
         requireEvidence(report.status === 'unavailable' && emptyStep(step) && (step.base_oid === undefined || oid(step.base_oid)));
         stopped = true;
         continue;
      }
      requireEvidence(oid(step.base_oid));
      const files = checkFiles(step, step.status === 'conflict');
      completePaths &&= step.paths_complete;
      for (const path of files.shared) shared.add(path);
      for (const path of files.conflicts) conflicts.add(path);
      if (step.status === 'conflict') {
         requireEvidence(step.tree_oid === undefined && step.temporary_commit_oid === undefined);
         status = 'conflict';
         stopped = true;
         continue;
      }
      const automatic = files.shared.size > 0;
      requireEvidence(step.status === (automatic ? 'auto_mergeable' : 'clean') && oid(step.tree_oid));
      if (automatic) status = step.status;
      if (!pair) {
         requireEvidence(oid(step.temporary_commit_oid));
         head = step.temporary_commit_oid!;
      }
   }
   if (report.status === 'unavailable') {
      requireEvidence(!report.complete && !report.paths_complete && report.auto_mergeable_files == null);
      return;
   }
   requireEvidence(report.status === status && report.paths_complete === completePaths &&
      report.complete === (steps.at(-1)?.status !== 'not_previewed'));
   const files = checkFiles(report, status === 'conflict');
   requireEvidence(samePaths(shared, files.shared) && samePaths(conflicts, files.conflicts));
}

function emptyStep(step: Step) {
   return !step.paths_complete && step.tree_oid === undefined && step.temporary_commit_oid === undefined &&
      step.shared_files == null && step.conflict_files == null && step.auto_mergeable_files == null;
}

interface Response {
   task_id: string; parent_task_id?: string;
   merge_preview?: Preview; members?: Record<string, string>; scope_comparisons?: Comparison[];
}

export async function readMergePreview(data: WorkbenchData, card: Card, args: Record<string, string>, signal: AbortSignal): Promise<Response> {
   const result = await data.readTaskData<Response>(card, '/evidence', { section: 'merge_preview', ...args }, signal);
   const child = card.root_task_id !== card.task_id;
   if (result.task_id !== card.task_id || result.parent_task_id !== (child ? card.root_task_id : undefined)) throw Error();
   if (args.preview_mode === 'scope') {
      if (!result.members || result.merge_preview || (result.scope_comparisons != null && !Array.isArray(result.scope_comparisons))) throw Error();
      return result;
   }
   const report = result.merge_preview;
   if (!report || report.stale !== false || (report.status === 'unavailable' && !report.steps)) {
      return { task_id: card.task_id, merge_preview: { stale: report?.stale === true, status: 'unavailable' } as Preview };
   }
   validateReport(report, args);
   return result;
}
