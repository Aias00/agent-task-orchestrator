import type { Target } from '@/model/board-model';
import { fourQuestions } from '@/model/four-questions-model';
import { useLocale } from '@/i18n/locale-provider';
import type { TaskDetail } from '@/data/task-data';

export function FourQuestions({ detail, linkFor }: { detail: TaskDetail; linkFor: (target: Target) => string }) {
   const { t, formatTime } = useLocale();
   return <section aria-label={t('taskSummary')} className="mt-4 rounded-lg border bg-container p-3">
      <dl className="grid gap-3 text-sm sm:grid-cols-2">
         {fourQuestions(detail, t).map(({ question, values, source, at }) => (
            <div key={question} className="min-w-0 break-words">
               <dt className="font-medium">{t(question)}</dt>
               {values.map(({ text, taskId }, index) => <dd key={taskId ?? index} className="text-muted-foreground">
                  {taskId ? <a className="underline underline-offset-2" href={linkFor({
                     task_source: detail.card.task_source, root_task_id: detail.card.root_task_id, task_id: taskId,
                  })}>{text}</a> : text}
               </dd>)}
               {(source || at != null) && <dd className="mt-0.5 text-xs text-muted-foreground">
                  {[source && (source === 'parent_checkpoint' ? t('parentCheckpointSource') :
                     source === 'execution_board' ? t('executionBoardSource') : source),
                  at != null && formatTime(at)].filter(Boolean).join(' · ')}
               </dd>}
            </div>
         ))}
      </dl>
   </section>;
}
