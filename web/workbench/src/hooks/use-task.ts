import { errorNotice, type Notice } from '../i18n/locale';
import { useCallback, useEffect, useState } from 'react';
import { isAccessDenied, type WorkbenchData } from '../data/board-data';
import type { Target, TemporalSort } from '../model/board-model';
import { readTask, type TaskDetail } from '../data/task-data';

interface State {
   key?: string;
   request?: string;
   data?: WorkbenchData;
   detail?: TaskDetail;
   error?: Notice;
}

export function useTask(data: WorkbenchData | undefined, target: Target | undefined, refreshVersion: number, preview: boolean, sequence?: number, sort?: TemporalSort) {
   const [accessRevision, setAccessRevision] = useState(0);
   const key = target && JSON.stringify([target.root_task_id, target.task_id, target.run_id, target.occurrence_id, accessRevision]);
   const request = JSON.stringify([key, refreshVersion, preview, sequence, sort]);
   const [state, setState] = useState<State>({});
   const recheckAccess = useCallback(() => {
      setState({});
      setAccessRevision(revision => revision + 1);
   }, []);
   useEffect(() => {
      if (!data || !target) {
         setState({});
         return;
      }
      const abort = new AbortController();
      readTask(data, target, abort.signal, preview, sort).then((detail) => {
         if (!abort.signal.aborted) setState((previous) => {
            const retained = detail.parentLaneUnavailable && previous.key === key && previous.data === data
               ? previous.detail : undefined;
            return {
               key, request, data,
               detail: retained?.parentLane ? {
                  ...detail, parentLane: retained.parentLane, parentSnapshotSequence: retained.parentSnapshotSequence,
               } : detail,
            };
         });
      }, (error) => {
         if (!abort.signal.aborted) setState((previous) => ({
            key, request, data, error: errorNotice(error, 'taskLoadFailed'),
            detail: previous.key === key && previous.data === data && !isAccessDenied(error) ? previous.detail : undefined,
         }));
      });
      return () => abort.abort();
   }, [data, request]);

   const sameTarget = state.key === key && state.data === data;
   const current = sameTarget && state.request === request;
   return {
      recheckAccess,
      detail: sameTarget ? state.detail : undefined,
      error: current ? state.error : undefined,
      loading: Boolean(data && target && !current),
   };
}
