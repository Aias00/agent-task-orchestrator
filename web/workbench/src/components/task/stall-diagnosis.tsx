import { useLayoutEffect, useRef, useState } from 'react';
import { MergePreview } from './merge-preview';
import { Button } from '@/components/ui/button';
import { BoardRequestError, isAccessDenied, type WorkbenchData } from '@/data/board-data';
import { readStallDiagnosis, type Diagnosis, type EvidenceRef, type GraphState, type Blocker } from '@/data/stall-diagnosis';
import type { TaskDetail } from '@/data/task-data';
import type { TakeoverSession } from './takeover-evidence';
import { localizedLabel, WorkbenchError, type MessageKey } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';

const labels: Record<string, MessageKey> = {
   not_stalled: 'stallNotStalled',
   unknown: 'stallUndetermined',
   reconcile_first: 'stallReconcileFirst',
   environment: 'stallEnvironment',
   review_loop: 'stallReviewLoop',
   execution_loop: 'stallExecutionLoop',
   check_loop: 'stallCheckLoop',
   guardrail_loop: 'stallGuardrailLoop',
   guardrail_failure: 'stallGuardrailFailure',
   check_failure: 'stallCheckFailure',
   budget_exhausted: 'stallBudgetExhausted',
   dependency_wait: 'stallDependencyWait',
   none: 'stallNone',
   reconcile_state: 'stallReconcileState',
   wait_environment_and_recheck: 'stallWaitEnvironmentAndRecheck',
   inspect_retained_evidence: 'stallInspectRetainedEvidence',
   decide_review_budget: 'stallDecideReviewBudget',
   same_worker_fresh_session: 'stallSameWorkerFreshSession',
   consider_worker_takeover: 'stallConsiderWorkerTakeover',
   revisit_design_or_scope: 'stallRevisitDesignOrScope',
   review_budget_exhausted: 'stallReviewBudgetExhausted',
   execution_budget_exhausted: 'stallExecutionBudgetExhausted',
   verification_budget_exhausted: 'stallVerificationBudgetExhausted',
   repeated_limit_reached: 'stallRepeatedLimitReached',
   pending_question: 'stallPendingQuestion',
   verification_only: 'stallVerificationOnly',
   automatic_rework_unavailable: 'stallAutomaticReworkUnavailable',
   fingerprint_rework_consumed: 'stallFingerprintReworkConsumed',
   host_recheck: 'stallHostRecheck',
   reconciliation_required: 'stallReconciliationRequired',
   dependency_hold: 'stallDependencyHold',
   product_revalidation: 'stallProductRevalidation',
   awaiting_acceptance: 'stallAwaitingAcceptance',
   input_pending: 'stallInputPending',
   stop_requested: 'stallStopRequested',
   product_changed: 'stallProductChanged',
};

function source(ref?: Partial<EvidenceRef>) {
   if (!ref) return '';
   return [ref.source, ref.source_instance, ref.child_task_id || ref.task_id, ref.generation != null && 'g' + ref.generation, ref.run_id,
      ref.attempt && '#' + ref.attempt, ref.dispatch_id && 'dispatch ' + ref.dispatch_id, ref.product_id,
      ref.group_id && 'group ' + ref.group_id, ref.round && 'round ' + ref.round, ref.event_id && 'event ' + ref.event_id,
   ].filter(Boolean).join(' · ');
}

function Blockers({ title, items }: { title: MessageKey; items?: Blocker[] }) {
   const { t } = useLocale();
   if (!items?.length) return null;
   return <div><p className="font-medium">{t(title)}</p>
      <ul className="list-disc pl-4">{items.map((b, i) => <li key={i}>{[b.file, b.category, b.title].filter(Boolean).join(' · ')}</li>)}</ul>
   </div>;
}

function GraphEvidence({ row }: { row: GraphState }) {
   const { t, formatTime } = useLocale();
   const check = row.revalidation_state ?? row.last_revalidation;
   return <>
      {row.retained_product_id && <p>{t('product')} · {row.retained_product_id}</p>}
      {check && <p>{t(row.revalidation_state ? 'stallRecheck' : 'stallLast')} · {check.first_step} {check.first_error} → {check.last_step} {check.last_error}
         {' · '}{check.failures}/{check.max_attempts ?? t('unknown')}{row.revalidation_state && check.next && ' · ' + formatTime(check.next)}</p>}
      {row.revalidation_state && <p>{t('stallSeparate')}</p>}
      {row.waiting_for?.map((dep, i) => <p key={i}>{t('stallUpstream')} · {dep.TaskID} · {dep.State} · {dep.Reason}</p>)}
      {!!row.affected_dependents?.length && <p>{t('stallDownstream')} · {row.affected_dependents.join(', ')}</p>}
      {!!row.missing_evidence?.length && <div className="border-l-2 border-amber-500 pl-2">
         <h4 className="font-medium">{t('stallGaps')}</h4>
         <p>{t('stallIncompleteChain')}</p>
         {row.missing_evidence.map((g, i) => <p key={i}>{[g.scope, g.criterion_id, g.reason, source(g.ref)].filter(Boolean).join(' · ')}</p>)}
      </div>}
   </>;
}

function Limits({ diagnosis: d }: { diagnosis: Diagnosis }) {
   const { t } = useLocale();
   const b = d.remaining_budget;
   const v = d.verification;
   const unknown = t('unknown');
   const balance = (used?: number, limit?: number, left?: number | null) =>
      t('stallAvailable', { used: used ?? unknown, limit: limit ?? unknown, left: left ?? unknown });
   return <>
      {!d.binding.parent_graph && <div>
         <h4 className="font-medium">{t('stallBudget')}</h4>
         <p>{t('stallExecution')} · {balance(b.execution_failures, b.max_execution_failures, b.execution_failures_left)}</p>
         <p>{t('stallVerification')} · {balance(b.verification_failures, b.max_attempts, b.verification_failures_left)}</p>
         <p>{t('stallReview')} · {b.review_applicable === false ? t('notApplicable') :
            balance(b.review_rework_rounds, b.max_review_rounds, b.review_rounds_left)}</p>
         <p>{t('stallStreak')} · {d.repeated_kind} {d.no_progress_streak ?? unknown}/{d.retry?.max_no_progress ?? unknown}</p>
      </div>}
      {(v || d.verification_only || !!d.failed_checks?.length || d.diagnostic || !!d.failure_event_id) && <div>
         <h4 className="font-medium">{t('stallCheck')}</h4>
         {d.verification_only && <p>{t('stallVerificationOnly')}</p>}
         {d.diagnostic && <p>{d.diagnostic.code} · {t('exitStatus', { code: d.diagnostic.returncode })}</p>}
         {!!d.failure_event_id && <p>{d.policy} · #{d.failure_event_id}</p>}
         {v && <p>{v.action} · {v.reason} · {t(v.repair_authorized === true ? 'stallAuthorized' : 'stallDenied')} · {v.run_id} #{v.event_id}</p>}
         {v?.issues?.map((issue, i) => <p key={i}>{issue.criterion_id} · {issue.code} · {issue.normalized_fingerprint}</p>)}
         {d.failed_checks?.map((check, i) => <p key={i}>{check.criterion_id} #{check.command_index} · {check.command} · {
            check.returncode == null ? unknown : t('exitStatus', { code: check.returncode })} · {source(check.ref)}</p>)}
      </div>}
      {d.fingerprint_budget?.map((f, i) => <p key={i}>{f.criterion_id} · {f.normalized_fingerprint}<br />
         {t('stallRework', { left: f.auto_reworks_left ?? unknown, used: f.auto_reworks, checks: f.environment_rechecks })}</p>)}
   </>;
}

function History({ diagnosis: d }: { diagnosis: Diagnosis }) {
   const { t } = useLocale();
   const applicable = d.remaining_budget.review_applicable !== false;
   const last = d.attempt_deltas.at(-1);
   const verdict = d.review_history?.at(-1);
   const confirmed = (last ? last.review_complete : verdict?.complete) &&
      !d.missing_evidence.some(g => g.scope === 'review' && g.reason === 'unbound_verdict');
   return <>
      {applicable && (d.open_blockers?.length
         ? <Blockers items={d.open_blockers} title={confirmed ? 'stallOpen' : 'stallLastKnown'} />
         : <p className="font-medium">{t(confirmed ? 'stallClear' : 'stallUnconfirmed')}</p>)}
      {!!d.attempt_deltas.length && <div className="space-y-2">
         <h4 className="font-medium">{t('stallRounds')}</h4>
         {d.attempt_deltas.map((a, i) => <div key={i} className="border-l-2 pl-2">
            <p className="font-medium">{t('workerAttempt', { attempt: a.ref.attempt })} · {a.ref.run_id} · {a.ref.product_id}</p>
            <p>{!a.diff_complete || !a.changed_files ? t('stallUnknownDiff') :
               a.changed_files.length ? a.changed_files.join(', ') : t('stallNoDiff')}</p>
            {a.before_tree && a.after_tree && <details>
               <summary className="cursor-pointer">{t('stallTrees')}</summary>
               <p>{a.before_tree} → {a.after_tree}</p>
            </details>}
            {a.review_ref && <p>{source(a.review_ref)}</p>}
            {applicable && !a.review_complete && <p>{t('stallIncomplete')}</p>}
            <Blockers items={a.touched_blockers} title="stallTouched" />
            <Blockers items={a.added} title="stallAdded" />
            <Blockers items={a.resolved} title="stallResolved" />
            <Blockers items={a.open} title="stallRoundOpen" />
         </div>)}
      </div>}
      {d.review_history?.map((review, i) => <div key={i}>
         <p>{t('review')} · {source(review.ref)}</p>
         {review.producer?.run_id && <p>{t('stallOriginal')} · {source(review.producer)}</p>}
         {!review.complete && <p>{t('stallIncomplete')}</p>}
         <Blockers items={review.blockers} title="stallRoundOpen" />
      </div>)}
      <div className="space-y-1 border-t pt-2">
         <p>{t('stallAuthor')} · {d.author_worker?.id || t('stallIdentity')} {source(d.author_worker?.ref)}</p>
         <h4 className="font-medium">{t('stallRecuse')}</h4>
         {!d.reviewers_to_recuse?.length && <p>{t('stallIdentity')}</p>}
         {d.reviewers_to_recuse?.map((person, i) => <p key={i}>{person.id || t('stallIdentity')} · {source(person.ref)}</p>)}
         <p>{t('stallNotice')}</p>
      </div>
   </>;
}

function Report({ diagnosis: d }: { diagnosis: Diagnosis }) {
   const { t, formatList } = useLocale();
   const b = d.binding;
   const label = (code: string) => localizedLabel(labels, code, t);
   const reasons = d.summary_reasons?.filter(code => code !== d.category) ?? [];
   return <>
      {d.historical && <strong>{t('stallHistory')}</strong>}
      <div>
         <h4 className="font-medium">{t('stallWhy')} · {label(d.category)}</h4>
         <p>{[d.state, d.stage_id, d.reason, d.uncertainty, ...reasons.map(label)].filter(Boolean).join(' · ')}</p>
         <p>{t(d.attribution === 'host_environment' ? 'stallHost' : d.attribution === 'implementation' ? 'stallCode' : 'stallUnknown')}</p>
      </div>
      <GraphEvidence row={d} />
      <p>{t('stallLimits')} · {d.constraints?.length ? formatList(d.constraints.map(label)) : t(d.constraints ? 'none' : 'unknown')}</p>
      <Limits diagnosis={d} />
      {!d.historical && <div>
         <h4 className="font-medium">{t('stallNext')} · {label(d.recommended_action)}</h4>
         {!!d.alternative_actions?.length && <p>{t('stallOther')} · {formatList(d.alternative_actions.map(label))}</p>}
         {d.pending_decision && <p>{d.pending_decision}</p>}
         {d.pending_question && <p>{t('stallPending')} · {d.pending_question.kind} · {d.pending_question.request_id} · {source(d.pending_question.ref)}</p>}
      </div>}
      <div className="space-y-1">
         {d.goal && <p>{d.goal}</p>}
         <p>{t('stallSnapshot')} · {source(b)} · r{b.revision ?? t('unknown')} · {t('stallWatermark')} {d.event_watermark}</p>
         {b.graph_revision && <p>{b.graph_revision}</p>}
         {b.base && <p>{b.base}</p>}
         {b.input_revision != null && <p>{t('stallInput')} {b.input_revision} · {b.input_sha256}</p>}
         {b.product_status && <p>{t('product')} · {b.product_status}</p>}
      </div>
      {d.members && <div className="space-y-2">
         <h4 className="font-medium">{t('stallMember')}</h4>
         {d.members.map(member => <div key={member.binding.child_task_id} className="border-l-2 pl-2">
            <p>{source(member.binding)} · {member.state} {member.reason}</p>
            <GraphEvidence row={member} />
         </div>)}
      </div>}
      {!b.parent_graph && <History diagnosis={d} />}
      {!!d.evidence_refs?.length && <details>
         <summary className="cursor-pointer">{t('stallRefs')} ({d.evidence_refs.length})</summary>
         {d.evidence_refs.map((ref, i) => <p key={i}>{source(ref)}</p>)}
      </details>}
   </>;
}

type Snapshot = Awaited<ReturnType<typeof readStallDiagnosis>>;

interface ReaderProps { data: WorkbenchData; detail: TaskDetail; session: TakeoverSession }

function DiagnosisReader({ data, detail, session }: ReaderProps) {
   const { t } = useLocale();
   const request = useRef<AbortController | null>(null);
   const [snapshot, setSnapshot] = useState<Snapshot>();
   const [message, setMessage] = useState<MessageKey>();
   const [busy, setBusy] = useState(false);

   async function read(previous?: Snapshot) {
      request.current?.abort();
      const controller = new AbortController();
      request.current = controller;
      const signal = session.contextSignal ? AbortSignal.any([controller.signal, session.contextSignal]) : controller.signal;
      if (signal.aborted) return;
      setBusy(true);
      setMessage(undefined);
      if (!previous) setSnapshot(undefined);
      try {
         let next: Snapshot;
         try {
            next = await readStallDiagnosis(data, detail, signal);
         } catch (error) {
            // The authority discarded a mixed read. Reopen once, without carrying over copy intent.
            if (signal.aborted || !(error instanceof BoardRequestError) || error.code !== 'BINDING_CHANGED') throw error;
            setSnapshot(undefined);
            previous = undefined;
            setMessage('stallChanged');
            next = await readStallDiagnosis(data, detail, signal);
         }
         if (signal.aborted) return;
         setSnapshot(next);
         if (!previous || !next.text) return;
         if (previous.text !== next.text) {
            setMessage('stallChanged');
            return;
         }
         try {
            await navigator.clipboard.writeText(next.text);
            if (!signal.aborted) setMessage('stallCopied');
         } catch {
            if (!signal.aborted) setMessage('stallFailed');
         }
      } catch (error) {
         if (signal.aborted) return;
         setSnapshot(undefined);
         const changed = error instanceof BoardRequestError && error.code === 'BINDING_CHANGED' ||
            error instanceof WorkbenchError && error.messageKey === 'runBindingChanged';
         if (isAccessDenied(error)) session.onEvidenceDenied(error);
         else setMessage(changed ? 'runBindingChanged' : 'evidenceUnavailable');
      } finally {
         if (!signal.aborted) setBusy(false);
      }
   }

   useLayoutEffect(() => {
      void read();
      return () => request.current?.abort();
   }, [data, detail.card, detail.selectedRun, session.contextSignal]);

   return <div className="space-y-3 pt-3 text-xs">
      {snapshot && <Report diagnosis={snapshot.diagnosis} />}
      <div className="flex flex-wrap items-center gap-3">
         {snapshot?.text && <Button type="button" size="xs" variant="outline" disabled={busy}
            onClick={() => void read(snapshot)}>{t('stallCopy')}</Button>}
         {snapshot && !snapshot.text && <p>{t('stallLocked')}</p>}
         <button type="button" className="underline" disabled={busy} onClick={() => void read()}>{t('refresh')}</button>
         <span role="status">{busy ? t('workerEvidenceLoading') : message && t(message)}</span>
      </div>
   </div>;
}

export function StallDiagnosis({ data, detail, session }: ReaderProps) {
   const { t } = useLocale();
   const [open, setOpen] = useState(false);
   const { card, selectedRun } = detail;
   const binding = [card.root_task_id, card.task_id, card.generation, card.run_id, selectedRun, card.product_id, card.node, session.revision];
   return <>
      {!selectedRun || selectedRun === card.run_id ? <MergePreview key={JSON.stringify(binding)} data={data} card={card} signal={session.contextSignal} onDenied={session.onEvidenceDenied} /> : null}
      <details className="min-w-0 rounded border bg-container/40 p-3 [overflow-wrap:anywhere]"
      onToggle={event => setOpen(event.currentTarget.open)}>
      <summary className="cursor-pointer text-sm font-medium">{t('stallTitle')}</summary>
      {open && (card.kind === 'parent' && selectedRun
         ? <p role="status">{t('stallParentRun')}</p>
         : <DiagnosisReader key={JSON.stringify(binding)} data={data} detail={detail} session={session} />)}
   </details></>;
}
