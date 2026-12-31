import { useCallback } from 'react';
import { Button } from '@/components/ui/button';
import type { WorkbenchData } from '@/data/board-data';
import type { Target } from '@/model/board-model';
import { useLocale } from '@/i18n/locale-provider';
import { localizedLabel, type MessageKey } from '@/i18n/locale';
import { criterionKinds, executionStatus } from '@/model/execution-labels';
import type { Goal, GoalCriterion } from '@/data/goals-brief-data';
import { ProjectionStatus, useProjection } from './projection-read';

export const historyLabels = {
   archive: 'goalArchived', restore: 'goalRestored', supersede: 'goalSuperseded',
   withdraw: 'goalWithdrawn', retire: 'goalCheckoutRetired',
} as const satisfies Record<string, MessageKey>;

const coverageLabels = {
   covered: 'goalCovered', uncovered: 'goalUncovered', failed: 'failed', conflict: 'goalConflict',
   final_pending: 'goalFinalPending', passed: 'passed', stale: 'goalStale', pending: 'pending',
} as const satisfies Record<string, MessageKey>;

const relationLabels = {
   continues: 'goalContinues', related: 'goalRelated', workflow_member: 'goalWorkflowMember',
   retry: 'goalRetry', supersedes: 'goalSuperseded',
} as const satisfies Record<string, MessageKey>;

const decisionLabels = { ...historyLabels, workflow_acceptance: 'goalAcceptanceRecorded',
   accept: 'goalAcceptanceRecorded', answer: 'goalQuestionAnswered',
} as const satisfies Record<string, MessageKey>;

const alignmentGuidance = {
   targeted_rework: 'goalGuidanceTargetedRework',
   await_final_acceptance: 'goalGuidanceAwaitFinal',
   needs_evidence: 'goalGuidanceNeedsEvidence',
   operator_scope_check: 'goalGuidanceScopeCheck',
} as const satisfies Record<string, MessageKey>;

function PlanningEvidence({ goal, select }: { goal: Goal; select: (id: string) => void }) {
   const { t } = useLocale();
   const tasks = new Map(goal.tasks?.map(task => [task.task_id, task]));
   if (goal.issues?.length || !goal.anchor_task_id || !tasks.has(goal.anchor_task_id)) return null;
   // A passed member can supply material for inspection even while the
   // original requirement is still waiting on final acceptance.
   const receipts = (goal.criteria ?? []).flatMap(criterion => {
      if (!['covered', 'passed', 'final_pending'].includes(criterion.state)) return [];
      return (criterion.evidence ?? []).flatMap(item => {
         const task = tasks.get(item.task_id);
         if (!task || task.archived || !['passed', 'completed'].includes(task.status) ||
            task.run_id !== item.run_id || task.generation !== item.generation ||
            item.state !== 'passed' || !item.run_id || !item.receipt_id) return [];
         return [{ criterion: criterion.id, item }];
      });
   });
   const unmapped = goal.alignment?.unmapped_items?.filter(item => tasks.has(item.task_id)) ?? [];
   if (!receipts.length && !unmapped.length) return null;
   return <section className="space-y-2 rounded-md border p-3 text-xs [overflow-wrap:anywhere]" aria-labelledby="planning-evidence-title">
      <h3 id="planning-evidence-title" className="font-medium">{t('planningEvidence')}</h3>
      {receipts.length > 0 && <>
         <p>{t('planningReuse')}</p>
         <ul className="space-y-1">{receipts.map(({ criterion, item }, index) => <li key={index}>
            <button type="button" className="text-left underline" onClick={() => select(item.task_id)}>
               {criterion} · {item.criterion_id} · {item.receipt_id}
            </button>
            <p className="text-muted-foreground">{[item.run_id, item.product_id, item.contribution && t('goalContribution')].filter(Boolean).join(' · ')}</p>
         </li>)}</ul>
      </>}
      {unmapped.length > 0 && <>
         <p>{t('planningScope')}</p>
         <ul>{unmapped.map((item, index) => <li key={index}>
            <button type="button" className="text-left underline" onClick={() => select(item.task_id)}>{item.id} · {item.task_id}</button>
         </li>)}</ul>
      </>}
   </section>;
}

function Criterion({ criterion }: { criterion: GoalCriterion }) {
   const { t } = useLocale();
   return <details className="rounded-md border px-3 py-2">
      <summary className="cursor-pointer">
         <span className="font-medium">{criterion.id}</span>
         <span className="ml-2 text-muted-foreground">{localizedLabel(coverageLabels, criterion.state, t)}</span>
      </summary>
      <p className="mt-2 text-xs text-muted-foreground">{localizedLabel(criterionKinds, criterion.kind, t)}</p>
      {criterion.description && <p className="mt-1 whitespace-pre-wrap">{criterion.description}</p>}
      {criterion.evidence?.length ? <ul className="mt-2 space-y-2 border-t pt-2 text-xs">
         {criterion.evidence.map((item, index) => <li key={index} className="space-y-1">
            <p className="font-medium">
               {localizedLabel(coverageLabels, item.state, t)}
               {item.contribution && ' · ' + t('goalContribution')}
            </p>
            <p>{item.task_id} · {item.criterion_id}</p>
            {item.run_id && <p>{t('summaryRun', { run: item.run_id })}</p>}
            {item.product_id && <p>{t('deliveryProductRef', { product: item.product_id })}</p>}
            {item.generation != null && <p>{t('generationSummary', { generation: item.generation })}</p>}
            {item.receipt_id && <p>{t('goalReceiptReference', { receipt: item.receipt_id })}</p>}
            {(item.source || item.reason) && <p className="text-muted-foreground">
               {[item.source, item.reason].filter(Boolean).join(' · ')}
            </p>}
         </li>)}
      </ul> : <p className="mt-2 text-muted-foreground">{t('goalNoEvidence')}</p>}
   </details>;
}

export function GoalView({ data, target, select }: {
   data: WorkbenchData; target: Target; select: (task: Target) => void;
}) {
   const { t } = useLocale();
   const read = useCallback((signal: AbortSignal) => data.readGoal(target.task_id, signal), [data, target.task_id]);
   const result = useProjection(read);
   const goal = result.value;
   if (!goal) return <ProjectionStatus error={result.error} />;

   const tasks = goal.tasks ?? [];
   const edges = goal.edges ?? [];
   const criteria = goal.criteria ?? [];
   const visible = new Set(tasks.map(row => row.task_id));
   const visibleEdges = edges.filter(edge => visible.has(edge.from_task_id) && visible.has(edge.to_task_id));

   function selectTask(id: string) {
      const memberOf = visibleEdges.find(edge => edge.kind === 'workflow_member' && edge.to_task_id === id);
      select({ root_task_id: memberOf?.from_task_id ?? id, task_id: id });
   }

   return <>
      <section aria-labelledby="goal-original-title" className="space-y-2">
         <h3 id="goal-original-title" className="font-semibold">{t('goalOriginal')}</h3>
         {goal.issues?.length ? <p role="status" className="text-muted-foreground">{t('goalLineageUnavailable')}</p>
            : goal.anchor_task_id ? <>
               <p className="text-xs text-muted-foreground">{goal.anchor_task_id}</p>
               {goal.objective && <p className="whitespace-pre-wrap">{goal.objective}</p>}
            </> : <p role="status" className="text-muted-foreground">{t('goalNoOriginal')}</p>}
      </section>
      <PlanningEvidence goal={goal} select={selectTask} />
      <section aria-labelledby="goal-criteria-title" className="space-y-2">
         <h3 id="goal-criteria-title" className="font-semibold">{t('goalOriginalCriteria')}</h3>
         {criteria.length ? criteria.map(criterion => <Criterion key={criterion.id} criterion={criterion} />)
            : <p className="text-muted-foreground">{t('goalNoCriteria')}</p>}
      </section>
      {goal.alignment && ((goal.alignment.original_gaps?.length ?? 0) > 0 || (goal.alignment.unmapped_items?.length ?? 0) > 0) && (
         <section aria-labelledby="goal-alignment-title" className="space-y-2">
            <h3 id="goal-alignment-title" className="font-semibold">{t('goalAlignmentTitle')}</h3>
            {!!goal.alignment.original_gaps?.length && <div className="space-y-1">
               <h4 className="text-xs font-medium text-muted-foreground">{t('goalOriginalGaps')}</h4>
               <ul className="divide-y rounded-md border text-xs">
                  {goal.alignment.original_gaps.map((item) => <li key={item.criterion_id} className="space-y-0.5 px-3 py-2">
                     <p className="font-medium">{item.criterion_id} · {localizedLabel(coverageLabels, item.state, t)}</p>
                     {item.description && <p>{item.description}</p>}
                     <p className="text-muted-foreground">
                        {[localizedLabel(alignmentGuidance, item.guidance, t), item.latest_receipt_id, item.candidate_children?.join(', ')].filter(Boolean).join(' · ')}
                     </p>
                  </li>)}
               </ul>
            </div>}
            {!!goal.alignment.unmapped_items?.length && <div className="space-y-1">
               <h4 className="text-xs font-medium text-muted-foreground">{t('goalUnmappedItems')}</h4>
               <ul className="divide-y rounded-md border text-xs">
                  {goal.alignment.unmapped_items.map((item, idx) => <li key={`${item.id}-${idx}`} className="space-y-0.5 px-3 py-2">
                     <p className="font-medium">{item.id} · {item.source}</p>
                     {item.description && <p>{item.description}</p>}
                     <p className="text-muted-foreground">
                        {[localizedLabel(alignmentGuidance, item.guidance, t), item.review_id].filter(Boolean).join(' · ')}
                     </p>
                  </li>)}
               </ul>
            </div>}
         </section>
      )}
      <section aria-labelledby="goal-related-title" className="space-y-2">
         <h3 id="goal-related-title" className="font-semibold">{t('goalRelatedTasks')}</h3>
         {tasks.length ? <ul className="divide-y rounded-md border">
            {tasks.map(row => <li key={row.task_id} className="space-y-1 px-3 py-2">
               {row.task_id === target.task_id ? <p className="font-medium">{t('goalSelectedTask', { task: row.task_id })}</p>
                  : <Button size="xs" variant="link" className="h-auto !px-0 text-left whitespace-normal"
                     onClick={() => selectTask(row.task_id)}>{row.task_id}</Button>}
               <p className="text-xs text-muted-foreground">
                  {executionStatus(row.status || 'unknown', t)}
                  {row.archived && ' · ' + t('goalArchived')}
                  {row.next?.operation === 'inbox' && ' · ' + t('goalInputNeeded')}
               </p>
               {!!row.decisions?.length && <ul className="space-y-1 text-xs">
                  {row.decisions.map((decision, index) => <li key={index}>
                     {localizedLabel(decisionLabels, decision.kind, t)}
                     {decision.history_receipt_id != null && ' · ' + t('goalReceiptReference', { receipt: decision.history_receipt_id })}
                     {decision.event_id != null && ' · ' + t('goalReceiptReference', { receipt: decision.event_id })}
                     {decision.run_id && ' · ' + t('summaryRun', { run: decision.run_id })}
                  </li>)}
               </ul>}
            </li>)}
         </ul> : <p className="text-muted-foreground">{t('goalNoRelated')}</p>}
         {!!visibleEdges.length && <details className="rounded-md border px-3 py-2">
            <summary className="cursor-pointer">{t('goalRelations')}</summary>
            <ul className="mt-2 space-y-1 text-xs">
               {visibleEdges.map((edge, index) => <li key={index}>
                  {edge.from_task_id} → {edge.to_task_id} · {localizedLabel(relationLabels, edge.kind, t)}
               </li>)}
            </ul>
         </details>}
      </section>
   </>;
}
