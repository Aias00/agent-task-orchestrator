import { WorkbenchError, type MessageKey } from '../i18n/locale.ts';
import { isBoardSort, isTemporalSort, type Filters, type Target } from './board-model.ts';

export type View = 'board' | 'projects' | 'standalone' | 'inbox' | 'github';

export const viewTitles = {
   board: 'executionTasks', projects: 'projects', standalone: 'standaloneTasks', inbox: 'inbox', github: 'githubTitle',
} as const satisfies Record<View, MessageKey>;
export interface Route {
   view: View;
   filters: Filters;
   target?: Target;
}

const filterKeys = ['project_id', 'display_phase', 'responsible', 'node', 'search'] as const;

export function activeFilterCount(filters: Filters) {
   return filterKeys.filter(key => filters[key]?.trim()).length + (filters.board_source ? 1 : 0);
}

function directory(path: string) {
   return path.endsWith('/') ? path : path + '/';
}

function pathPrefix(path: string, origin: string) {
   if (!path.startsWith('/') || path.startsWith('//')) {
      throw new WorkbenchError('absoluteMountPath');
   }
   const url = new URL(path, origin);
   if (url.origin !== origin || url.search || url.hash) throw new WorkbenchError('invalidMountPath');
   return directory(url.pathname);
}

export function mountPaths(origin: string, assetURL: string, boardMeta = '', apiMeta = '') {
   const base = pathPrefix(boardMeta || new URL('../', assetURL).pathname, origin);
   const api = apiMeta || base.replace(/\/workbench\/board\/$/, '/workbench/api/v1/');
   return { base, api: apiMeta || api !== base ? pathPrefix(api, origin) : undefined };
}

export function readRoute(url: URL, base: string): Route {
   const rel = url.pathname.startsWith(base) ? url.pathname.slice(base.length) : '';
   const [section, root, child, extra] = rel.split('/');
   const filters: Filters = {};
   for (const key of filterKeys) {
      const value = url.searchParams.get(key);
      if (value) filters[key] = value;
   }
   const detail = section === 'tasks' || url.searchParams.has('task_id');
   const boardSource = url.searchParams.get(detail ? 'board_source' : 'source');
   if (boardSource) filters.board_source = boardSource;
   const sort = url.searchParams.get('sort');
   if (isBoardSort(sort)) filters.sort = sort;
   const current = section === 'tasks' ? url.searchParams.get('from') : section;
   const occurrence = url.searchParams.get('occurrence_id');
   const run = url.searchParams.get('run') || url.searchParams.get('run_id');
   const source = url.searchParams.get('source');
   const authority = source ? { task_source: source } : {};
   const task = url.searchParams.get('task_id');
   if ((url.pathname === base || url.pathname === base.slice(0, -1)) && task) {
      return {
         view: occurrence ? 'inbox' : 'board', filters: occurrence ? { ...filters, assigned_to_me: true } : filters,
         target: {
            ...authority, root_task_id: url.searchParams.get('root_task_id') || task, task_id: task,
            ...(run ? { run_id: run } : {}),
            ...(occurrence ? { occurrence_id: occurrence } : {}),
         },
      };
   }
   const view = current === 'projects' || current === 'standalone' || current === 'inbox' || current === 'github' ? current : 'board';
   if (view === 'inbox' || url.searchParams.get('assigned_to_me') === 'true') filters.assigned_to_me = true;
   if (section === 'tasks' && root && !extra) {
      try {
         const root_task_id = decodeURIComponent(root);
         const target = {
            ...authority, root_task_id, task_id: child ? decodeURIComponent(child) : root_task_id, run_id: run || undefined,
            ...(occurrence ? { occurrence_id: occurrence } : {}),
         };
         return { view, filters, target };
      } catch {
         return { view, filters };
      }
   }
   return { view, filters };
}

export function resolvedTaskRoute<T extends Route>(route: T, ids: Pick<Target, 'root_task_id' | 'task_id'>): T {
   if (!route.target) return route;
   const { task_source: _source, ...selection } = route.target;
   return { ...route, target: { ...selection, ...ids } };
}

export function filterParams(filters: Filters) {
   const params = new URLSearchParams();
   for (const key of filterKeys) {
      const value = filters[key]?.trim();
      if (value) params.set(key, value);
   }
   if (filters.assigned_to_me) params.set('assigned_to_me', 'true');
   if (isTemporalSort(filters.sort)) params.set('sort', filters.sort);
   return params;
}

export function routeHref(base: string, { view, filters, target }: Route) {
   const params = filterParams(filters);
   if (filters.board_source) params.set(target ? 'board_source' : 'source', filters.board_source);
   if (filters.sort) params.set('sort', filters.sort);
   let path = base + (view === 'board' ? '' : view);
   if (target) {
      path = base + 'tasks/' + encodeURIComponent(target.root_task_id);
      if (target.task_id !== target.root_task_id) path += '/' + encodeURIComponent(target.task_id);
      if (target.task_source) params.set('source', target.task_source);
      if (target.run_id) params.set('run', target.run_id);
      if (target.occurrence_id) params.set('occurrence_id', target.occurrence_id);
      if (view !== 'board') params.set('from', view);
   }
   const query = params.toString();
   return query ? path + '?' + query : path;
}
