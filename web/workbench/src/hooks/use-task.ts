import { errorNotice, type Notice } from '../i18n/locale';
import { useCallback, useEffect, useState } from 'react';
import { boardAccessAffected, invalidateBoardAccess, isAccessDenied, watchBoardAccess, type WorkbenchData } from '../data/board-data';
import type { Target, TemporalSort } from '../model/board-model';
import { readTask, type TaskDetail } from '../data/task-data';

interface State {
   key?: string;
   actionKey?: string;
   binding?: string;
   baseRequest?: string;
   request?: string;
   data?: WorkbenchData;
   detail?: TaskDetail;
   parent?: boolean;
   error?: Notice;
}

export function useTask(data: WorkbenchData | undefined, target: Target | undefined, refreshVersion: number, preview: boolean, sequence?: number, sort?: TemporalSort) {
   const key = target && JSON.stringify([target.task_source, target.root_task_id, target.task_id, target.run_id, target.generation, target.occurrence_id]);
   const [revision, setRevision] = useState(0);
   const [pollTick, setPollTick] = useState(0);
   const baseRequest = JSON.stringify([key, refreshVersion, preview, sequence, sort, revision]);
   const request = JSON.stringify([baseRequest, pollTick]);
   const [state, setState] = useState<State>({});
   const recheckAccess = useCallback(() => {
      setState({});
      setRevision(revision => revision + 1);
   }, []);
   useEffect(() => {
      if (!data || !target) {
         setState({});
         return;
      }
      const abort = new AbortController();
      let timer: ReturnType<typeof setTimeout>;
      // Focus, pageshow and sibling tabs can refresh permissions without
      // changing the selected task or the board snapshot (especially in Peek).
      let couldAnswer = data.canReadQuestions?.(target);
      let checking = false;
      const stopWatching = data.watchCapabilities?.(caps => {
         if (abort.signal.aborted || caps.can_answer === couldAnswer) return;
         couldAnswer = caps.can_answer;
         if (!couldAnswer) setState(previous => ({ ...previous, detail: undefined }));
         // A detail's own capability check already precedes its fresh read.
         if (checking) return;
         abort.abort();
         clearTimeout(timer);
         setRevision(value => value + 1);
      });
      // The collection is paused while the detail is open. Revalidate the
      // selected root and its evidence directly, even without activity support.
      function scheduleRefresh() {
         if (preview || abort.signal.aborted || typeof document === 'undefined' || document.hidden) return;
         timer = setTimeout(() => setPollTick(value => value + 1), 15_000);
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
         setState({ key, baseRequest, request, data, error: errorNotice(error, 'taskLoadFailed') });
      });
      async function read() {
         if (!preview && data?.readCapabilities && (data.serverRendered || target?.task_source)) {
            try {
               checking = true;
               await data.readCapabilities(abort.signal);
            } catch (error) {
               if (isAccessDenied(error) && error.status !== 404) {
                  if (!abort.signal.aborted) invalidateBoardAccess(data, error, 'all');
                  throw error;
               }
            } finally {
               checking = false;
            }
         }
         abort.signal.throwIfAborted();
         return readTask(data!, target!, abort.signal, preview, sort);
      }
      read().then((detail) => {
         if (abort.signal.aborted) return;
         const { card, unavailable } = detail;
         const binding = JSON.stringify([key, card.run_id, card.generation]);
         const partial = unavailable?.includes('currentBoardSummary') && card.control_epoch == null;
         setState(previous => {
            // Status can omit the epoch during a board outage. Hold the
            // transaction paused until this run's authority confirms it.
            const preserve = partial && previous.data === data && previous.binding === binding;
            return {
               key, baseRequest, request, data, binding, detail,
               parent: card.kind === 'parent',
               actionKey: unavailable?.includes('runBindingChanged') ? undefined :
                  preserve ? previous.actionKey : JSON.stringify([binding, card.control_epoch, card.node, card.product_id,
                     detail.executionResult?.node_instance, detail.timeline?.source_instance, unavailable?.includes('questionDetailsDenied')]),
            };
         });
      }, (error) => {
         if (abort.signal.aborted) return;
         if (isAccessDenied(error)) {
            invalidateBoardAccess(data, error, target.task_source);
            return;
         }
         setState((previous) => ({
            key, baseRequest, request, data, error: errorNotice(error, 'taskLoadFailed'),
            binding: previous.key === key && previous.data === data ? previous.binding : undefined,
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
         stopWatching?.();
         abort.abort();
      };
   }, [data, request]);

   const sameTarget = state.key === key && state.data === data;
   const current = sameTarget && state.baseRequest === baseRequest;
   return {
      recheckAccess,
      // Keep the transaction mounted while hiding stale review guidance.
      // Access denial clears the identity. A transient read failure does not.
      actionKey: sameTarget ? state.actionKey : undefined,
      parent: sameTarget && state.parent,
      detail: sameTarget && (current || !target?.task_source && !state.detail?.guidanceEvidence) ? state.detail : undefined,
      error: current ? state.error : undefined,
      loading: Boolean(data && target && !current),
   };
}
