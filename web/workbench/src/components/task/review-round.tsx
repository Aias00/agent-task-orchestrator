import { createContext, useCallback, useContext, useEffect, useState, type ReactNode } from 'react';
import { useProjection } from '@/components/board/projection-read';
import { BoardRequestError, type WorkbenchData } from '@/data/board-data';
import { readReviewRounds, type ReviewSummary } from '@/data/review-data';
import { readTaskStatus, type TaskDetail } from '@/data/task-data';
import { WorkbenchError, type Notice } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';

type Rounds = Awaited<ReturnType<typeof readReviewRounds>>;
const Context = createContext<{
   subscribe: () => () => void;
   value?: Rounds | null;
   error?: Notice;
} | null>(null);

export function ReviewRoundProvider({ detail, data, denied, onDenied, children }: {
   detail?: TaskDetail; data?: WorkbenchData; denied: boolean; onDenied: (error: unknown) => void; children: ReactNode;
}) {
   const [readers, setReaders] = useState(0);
   const subscribe = useCallback(() => {
      setReaders(count => count + 1);
      return () => setReaders(count => count - 1);
   }, []);
   const active = readers > 0 && !denied;
   const read = useCallback(async (signal: AbortSignal) => {
      const summary = detail?.reviewSelection?.summary;
      if (!active || !summary || !data) return null;
      try {
         return await readReviewRounds(data, detail.card, summary, signal);
      } catch (error) {
         if (!(error instanceof BoardRequestError) || error.status !== 403) throw error;
         const { status, run } = await readTaskStatus(data, detail.card, signal);
         if (run !== detail.card.run_id || status.generation !== detail.card.generation ||
             status.product?.product_id !== detail.card.product_id) throw error;
         throw new WorkbenchError('reviewBodyLimit');
      }
   }, [active, data, detail]);
   const rounds = useProjection(read, onDenied);
   const recheck = useCallback(async (signal: AbortSignal) =>
      rounds.value?.recheckRun && data && detail ? (await readTaskStatus(data, detail.card, signal)).run : null,
   [rounds.value, data, detail]);
   const status = useProjection(recheck, onDenied);
   const value = status.value && rounds.value?.recheckRun && status.value !== rounds.value.record.run_id
      ? { ...rounds.value, position: 'historical' as const } : rounds.value;
   return <Context.Provider value={{ subscribe, value, error: rounds.error }}>{children}</Context.Provider>;
}

export function useReviewRound(open: boolean) {
   const context = useContext(Context);
   const subscribe = context?.subscribe;
   useEffect(() => open && subscribe ? subscribe() : undefined, [open, subscribe]);
   return { value: context?.value, error: context?.error };
}

export function Assessments({ assessments }: { assessments?: ReviewSummary['assessments'] }) {
   const { t } = useLocale();
   return <>
      {([['requirements', 'criterionRequirements'], ['code_quality', 'criterionQuality']] as const).map(([field, label]) => {
         const assessment = assessments?.[field];
         return typeof assessment?.summary === 'string' && <p key={field}>{t(label)} · {assessment.conclusion} · {assessment.summary}</p>;
      })}
      {Array.isArray(assessments?.missing_evidence) && assessments.missing_evidence.map((gap, i) =>
         typeof gap === 'string' && <p key={i}>{t('criterionMissingMaterial')} · {gap}</p>)}
   </>;
}
