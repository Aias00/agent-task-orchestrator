import { errorNotice, type Notice } from '../i18n/locale';
import { useEffect, useState } from 'react';
import { boardAccessAffected, invalidateBoardAccess, isAccessDenied, watchBoardAccess, type WorkbenchData } from '../data/board-data';
import type { Target, TemporalSort } from '../model/board-model';
import { readTask, type TaskDetail } from '../data/task-data';

interface State {
   key?: string;
   actionKey?: string;
   request?: string;
   data?: WorkbenchData;
   detail?: TaskDetail;
   parent?: boolean;
   error?: Notice;
}

export function useTask(data: WorkbenchData | undefined, target: Target | undefined, refreshVersion: number, preview: boolean, sequence?: number, sort?: TemporalSort) {
   const key = target && JSON.stringify([target.task_source, target.root_task_id, target.task_id, target.run_id, target.generation, target.occurrence_id]);
   const [revision, setRevision] = useState(0);
   const request = JSON.stringify([key, refreshVersion, preview, sequence, sort, revision]);
   const [state, setState] = useState<State>({});
   useEffect(() => {
      if (!data || !target) {
         setState({});
         return;
      }
      const abort = new AbortController();
      let timer: ReturnType<typeof setTimeout>;
      // The collection is paused while the detail is open. Revalidate the
      // selected root and its evidence directly, even without activity support.
      function scheduleRefresh() {
         if (preview || abort.signal.aborted || typeof document === 'undefined' || document.hidden) return;
         timer = setTimeout(() => setRevision(value => value + 1), 15_000);
      }
      function onVisibility() {
         clearTimeout(timer);
         if (!document.hidden && !abort.signal.aborted) setRevision(value => value + 1);
      }
      if (!preview && typeof document !== 'undefined') document.addEventListener('visibilitychange', onVisibility);
      const unsubscribe = watchBoardAccess(data, (error, owner) => {
         if (!boardAccessAffected(data, target.task_source, owner)) return;
         abort.abort();
         clearTimeout(timer);
         setState({ key, request, data, error: errorNotice(error, 'taskLoadFailed') });
      });
      async function read() {
         if (!preview && data?.readCapabilities && (data.sessionBound || target?.task_source)) {
            try {
               await data.readCapabilities(abort.signal);
            } catch (error) {
               if (isAccessDenied(error) && error.status !== 404) {
                  if (!abort.signal.aborted) invalidateBoardAccess(data, error, 'all');
                  throw error;
               }
            }
         }
         abort.signal.throwIfAborted();
         return readTask(data!, target!, abort.signal, preview, sort);
      }
      read().then((detail) => {
         if (!abort.signal.aborted) setState({
            key, request, data,
            parent: detail.card.kind === 'parent',
            actionKey: JSON.stringify([key, detail.card.run_id, detail.card.generation]),
            detail,
         });
      }, (error) => {
         if (abort.signal.aborted) return;
         if (isAccessDenied(error)) {
            invalidateBoardAccess(data, error, target.task_source);
            return;
         }
         setState((previous) => ({
            key, request, data, error: errorNotice(error, 'taskLoadFailed'),
            actionKey: previous.key === key && previous.data === data ? previous.actionKey : undefined,
            parent: previous.key === key && previous.data === data && previous.parent,
            detail: previous.key === key && previous.data === data && !target.task_source && !previous.parent &&
               !previous.detail?.guidanceEvidence ? previous.detail : undefined,
         }));
      }).finally(scheduleRefresh);
      return () => {
         clearTimeout(timer);
         if (!preview && typeof document !== 'undefined') document.removeEventListener('visibilitychange', onVisibility);
         unsubscribe();
         abort.abort();
      };
   }, [data, request]);

   const sameTarget = state.key === key && state.data === data;
   const current = sameTarget && state.request === request;
   return {
      // Keep the transaction mounted while hiding stale review guidance.
      // Access denial clears the identity. A transient read failure does not.
      actionKey: sameTarget ? state.actionKey : undefined,
      parent: sameTarget && state.parent,
      detail: sameTarget && (current || !state.detail?.guidanceEvidence) ? state.detail : undefined,
      error: current ? state.error : undefined,
      loading: Boolean(data && target && !current),
   };
}
