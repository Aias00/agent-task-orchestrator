import { errorNotice, type Notice } from './locale';
import { useEffect, useState } from 'react';
import type { WorkbenchData } from './board-data';
import type { Target, TemporalSort } from './board-model';
import { readTask, type TaskDetail } from './task-data';

interface State {
   key?: string;
   detail?: TaskDetail;
   error?: Notice;
}

export function useTask(data: WorkbenchData | undefined, target: Target | undefined, refreshVersion: number, preview: boolean, sequence?: number, sort?: TemporalSort) {
   const key = target && JSON.stringify([target.root_task_id, target.task_id, target.run_id, target.occurrence_id, refreshVersion, sort]);
   const [state, setState] = useState<State>({});
   useEffect(() => {
      if (!data || !target) return;
      const abort = new AbortController();
      readTask(data, target, abort.signal, preview, sort).then((detail) => {
         if (!abort.signal.aborted) setState({ key, detail });
      }, (error) => {
         if (!abort.signal.aborted) setState({
            key, error: errorNotice(error, 'taskLoadFailed'),
         });
      });
      return () => abort.abort();
   }, [data, key, preview, sequence]);

   return state.key === key ? { ...state, loading: false } : { loading: Boolean(data && target) };
}
