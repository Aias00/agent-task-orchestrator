import { useEffect, useState } from 'react';
import { canKeepPreviousPage, type WorkbenchData } from './board-data';
import type { BoardPage, Filters } from './board-model';
import { filterParams } from './board-routes';

interface BoardState {
   key: string;
   page?: BoardPage;
   loading: boolean;
   error?: string;
}

export function useBoard(data: WorkbenchData | undefined, filters: Filters, cursor?: string) {
   const key = filterParams(filters).toString() + '\n' + (cursor ?? '');
   const [current, setCurrent] = useState<BoardState>({ key, loading: Boolean(data) });

   useEffect(() => {
      if (!data) return;
      const signal = new AbortController();
      let timer: ReturnType<typeof setTimeout>;
      let etag: string | undefined;
      let previous: BoardPage | undefined;

      async function refresh() {
         try {
            const result = await data!.readBoard(filters, cursor, etag, signal.signal);
            if (signal.signal.aborted) return;
            if ('page' in result) {
               const oldSeq = previous?.snapshot_seq;
               const newSeq = result.page.snapshot_seq;
               if (oldSeq == null || newSeq == null || newSeq >= oldSeq) {
                  previous = result.page;
                  etag = result.etag;
               }
            }
            setCurrent({ key, page: previous, loading: false });
         } catch (caught) {
            if (signal.signal.aborted) return;
            if (!canKeepPreviousPage(caught)) {
               previous = undefined;
               etag = undefined;
            }
            setCurrent({
               key,
               page: previous,
               loading: false,
               error: caught instanceof Error ? caught.message : '暂时无法读取执行工作台。',
            });
         } finally {
            if (!signal.signal.aborted) timer = setTimeout(refresh, 15_000);
         }
      }

      void refresh();
      return () => {
         signal.abort();
         clearTimeout(timer);
      };
   }, [data, key]); // The key contains every request argument.

   return current.key === key ? current : { key, loading: Boolean(data) };
}
