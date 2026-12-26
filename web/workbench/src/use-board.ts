import { errorNotice, type Notice } from './locale';
import { useEffect, useState } from 'react';
import { BoardRequestError, canKeepPreviousPage, isAccessDenied, preferBoardPage, type BoardQuery, type WorkbenchData } from './board-data';
import { isTemporalSort, type BoardPage, type Filters } from './board-model';
import { filterParams } from './board-routes';

interface BoardState {
   key: string;
   page?: BoardPage;
   loading: boolean;
   error?: Notice;
   accessDenied?: boolean;
   stale?: boolean;
}

export function useBoard(data: WorkbenchData | undefined, filters: Filters, query: BoardQuery, refreshVersion: number, viewVersion = 0) {
   const key = JSON.stringify([filterParams(filters).toString(), query, viewVersion]);
   const [current, setCurrent] = useState<BoardState>({ key, loading: Boolean(data) });
   // Preserve the validator when the operator refreshes the same authorized query.
   const [cache] = useState<{ key?: string; page?: BoardPage; etag?: string }>(() => ({}));

   useEffect(() => {
      if (!data) return;
      const controller = new AbortController();
      let timer: ReturnType<typeof setTimeout>;
      if (cache.key !== key) {
         cache.key = key;
         cache.page = undefined;
         cache.etag = undefined;
      }

      async function refresh() {
         let stopPolling = false;
         try {
            const result = await data!.readBoard(filters, query, cache.etag, controller.signal);
            if (controller.signal.aborted) return;
            if ('page' in result && preferBoardPage(cache.page, result.page)) {
               cache.page = result.page;
               cache.etag = result.etag;
            }
            setCurrent({ key, page: cache.page, loading: false });
         } catch (caught) {
            if (controller.signal.aborted) return;
            const denied = isAccessDenied(caught);
            stopPolling = denied;
            if (!canKeepPreviousPage(caught)) {
               cache.page = undefined;
               cache.etag = undefined;
            }
            setCurrent({
               key, page: cache.page, loading: false, accessDenied: denied,
               stale: isTemporalSort(filters.sort) && Boolean(query.cursor || query.memberCursor) &&
                  caught instanceof BoardRequestError && caught.status === 409,
               error: errorNotice(caught, 'boardLoadFailed'),
            });
         } finally {
            if (!controller.signal.aborted && !stopPolling && (typeof document === 'undefined' || document.visibilityState !== 'hidden')) {
               timer = setTimeout(refresh, 15_000);
            }
         }
      }

      const onVisibilityChange = () => {
         if (controller.signal.aborted) return;
         clearTimeout(timer);
         if (document.visibilityState !== 'hidden') void refresh();
      };
      if (typeof document !== 'undefined') {
         document.addEventListener('visibilitychange', onVisibilityChange);
      }

      void refresh();
      return () => {
         controller.abort();
         clearTimeout(timer);
         if (typeof document !== 'undefined') {
            document.removeEventListener('visibilitychange', onVisibilityChange);
         }
      };
   }, [data, key, refreshVersion, cache]); // The key contains every query argument.

   return current.key === key ? current : { key, loading: Boolean(data) };
}
