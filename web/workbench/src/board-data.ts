import type { BoardPage, Filters, Target, TaskDetail } from './board-model.ts';
import { filterParams } from './board-routes.ts';

export type BoardResult = { page: BoardPage; etag?: string } | { notModified: true };

export interface WorkbenchData {
   readBoard(filters: Filters, cursor: string | undefined, etag: string | undefined, signal: AbortSignal): Promise<BoardResult>;
   readTask?(target: Target, signal: AbortSignal): Promise<TaskDetail>;
}

export class BoardRequestError extends Error {
   readonly status: number;

   constructor(status: number) {
      super(status === 401 || status === 403 ? '请登录或核对执行工作台权限。' : '暂时无法读取执行工作台。');
      this.name = 'BoardRequestError';
      this.status = status;
   }
}

export function canKeepPreviousPage(error: unknown) {
   return !(error instanceof BoardRequestError && [401, 403, 404].includes(error.status));
}

export function createHTTPData(apiBase: string, request: typeof fetch = fetch): WorkbenchData {
   return {
      async readBoard(filters, cursor, etag, signal) {
         const params = filterParams(filters);
         if (cursor) params.set('cursor', cursor);
         const query = params.toString();
         const headers = new Headers({ Accept: 'application/json' });
         if (etag) headers.set('If-None-Match', etag);

         const result = await request(apiBase + 'execution-board' + (query ? '?' + query : ''), {
            method: 'GET', credentials: 'same-origin', cache: 'no-store', headers, signal,
         });
         if (result.status === 304 && etag) return { notModified: true };
         if (!result.ok) throw new BoardRequestError(result.status);
         const page: BoardPage = await result.json();
         if (!page || !Array.isArray(page.groups) ||
            page.groups.some((lane) => !lane || !Array.isArray(lane.cards))) {
            throw new Error('执行看板接口返回了无法读取的数据。');
         }
         return { page, etag: result.headers.get('ETag') ?? undefined };
      },
   };
}
