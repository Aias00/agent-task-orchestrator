import { errorNotice, type Notice } from '../i18n/locale';
import { useEffect, useState } from 'react';
import { BoardRequestError, boardAccessAffected, canKeepPreviousPage, invalidateBoardAccess, isAccessDenied, preferBoardPage, watchBoardAccess, type BoardQuery, type WorkbenchData } from '../data/board-data';
import { isTemporalSort, type BoardPage, type Filters } from '../model/board-model';
import { filterParams } from '../model/board-routes';

interface BoardState {
   key: string;
   data?: WorkbenchData;
   page?: BoardPage;
   loading: boolean;
   error?: Notice;
   accessDenied?: boolean;
   accessOwner?: string | null;
   stale?: boolean;
}

export function useBoard(data: WorkbenchData | undefined, filters: Filters, query: BoardQuery, refreshVersion: number, viewVersion = 0, paused = false) {
   const key = JSON.stringify([filterParams(filters).toString(), query.source ?? filters.board_source, query, viewVersion]);
   const [current, setCurrent] = useState<BoardState>({ key, data, loading: Boolean(data) });
   // Preserve the validator when the operator refreshes the same authorized query.
   const [cache] = useState<{ data?: WorkbenchData; key?: string; page?: BoardPage; etag?: string; refreshVersion?: number }>(() => ({}));

   useEffect(() => {
      if (!data) {
         cache.data = undefined;
         cache.key = undefined;
         cache.page = undefined;
         cache.etag = undefined;
         setCurrent({ key, loading: false });
         return;
      }
      const controller = new AbortController();
      // Visibility events can overlap the initial read or a scheduled poll.
      // Superseded requests cannot publish, evict, or schedule another read.
      let generation = 0;
      let timer: ReturnType<typeof setTimeout>;
      const keyChanged = cache.key !== key || cache.data !== data;
      const explicitRefresh = cache.refreshVersion !== undefined && cache.refreshVersion !== refreshVersion;
      if (keyChanged) {
         cache.data = data;
         cache.key = key;
         cache.page = undefined;
         cache.etag = undefined;
      }
      cache.refreshVersion = refreshVersion;
      const source = query.source ?? filters.board_source;
      const unsubscribe = watchBoardAccess(data, (error, owner) => {
         if (!boardAccessAffected(data, source, owner)) return;
         controller.abort();
         clearTimeout(timer);
         cache.page = undefined;
         cache.etag = undefined;
         setCurrent({ key, data, loading: false, accessDenied: true, accessOwner: owner, error: errorNotice(error, 'boardLoadFailed') });
      });

      async function refresh() {
         const request = ++generation;
         try {
            const result = await data!.readBoard(filters, query, cache.etag, controller.signal);
            if (controller.signal.aborted || request !== generation) return;
            if ('page' in result && preferBoardPage(cache.page, result.page)) {
               cache.page = result.page;
               cache.etag = result.etag;
            }
            setCurrent({ key, data, page: cache.page, loading: false });
         } catch (caught) {
            if (controller.signal.aborted || request !== generation) return;
            const denied = isAccessDenied(caught);
            if (denied) {
               invalidateBoardAccess(data!, caught, source);
               return;
            }
            // The aggregate may have lost a grant even on a timeout. A
            // successful partial page contains only freshly authorized groups.
            if (query.source || filters.board_source || cache.page?.sources || !canKeepPreviousPage(caught)) {
               cache.page = undefined;
               cache.etag = undefined;
            }
            setCurrent({
               key, data, page: cache.page, loading: false,
               stale: (Boolean(query.source) || isTemporalSort(filters.sort)) && Boolean(query.cursor || query.memberCursor) &&
                  caught instanceof BoardRequestError && caught.status === 409,
               error: errorNotice(caught, 'boardLoadFailed'),
            });
         } finally {
            if (!controller.signal.aborted && request === generation && !paused && (typeof document === 'undefined' || document.visibilityState !== 'hidden')) {
               timer = setTimeout(refresh, 15_000);
            }
         }
      }

      const onVisibilityChange = () => {
         if (controller.signal.aborted || paused) return;
         clearTimeout(timer);
         if (document.visibilityState !== 'hidden') void refresh();
      };
      if (typeof document !== 'undefined' && !paused) {
         document.addEventListener('visibilitychange', onVisibilityChange);
      }

      if (!paused || !cache.page || explicitRefresh) void refresh();
      return () => {
         unsubscribe();
         controller.abort();
         clearTimeout(timer);
         if (typeof document !== 'undefined' && !paused) {
            document.removeEventListener('visibilitychange', onVisibilityChange);
         }
      };
   }, [data, key, refreshVersion, cache, paused]); // The key contains every query argument.

   return data && current.data === data && current.key === key && cache.key === key ? current : { key, loading: Boolean(data) };
}
