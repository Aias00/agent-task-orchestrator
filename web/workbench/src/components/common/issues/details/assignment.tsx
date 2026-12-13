import { errorNotice, notice, type Notice } from '@/locale';
import { useLocale } from '@/locale-provider';
import { useEffect, useRef, useState } from 'react';
import { BoardRequestError, isAccessDenied, isIssueConflict, isUncertainWrite, responsibleLabel, type WorkbenchData } from '@/board-data';
import { phaseInfo, type Card, type Lane, type Target, type TemporalSort } from '@/board-model';
import { Button } from '@/components/ui/button';
import type { FrozenInstructions, InputPage, InputProgress } from '@/insights-data';
import { useBoard } from '@/use-board';
import { PlannedHandoffs } from './preflight';
import { PhaseBadge } from '../issue-grid';

type Reject = (error: unknown) => void;

function Instructions({ data, target, onDenied }: { data: WorkbenchData; target: Target; onDenied: Reject }) {
   const { t, formatNotice } = useLocale();
   const [worker, setWorker] = useState<FrozenInstructions>();
   const [message, setMessage] = useState<Notice>();
   useEffect(() => {
      const controller = new AbortController();
      void data.readInstructions(target, controller.signal).then((value) => {
         if (controller.signal.aborted) return;
         setWorker(value);
         if (!value) setMessage(notice('instructionsUnavailable'));
      }).catch((error: unknown) => {
         if (controller.signal.aborted) return;
         if (error instanceof BoardRequestError && error.status === 401) onDenied(error);
         setMessage(errorNotice(error, 'instructionsUnavailable'));
      });
      return () => controller.abort();
   }, [data, target.root_task_id, target.task_id, onDenied]);
   return <section className="space-y-1.5">
      <h3 className="font-medium">{t('frozenInstructions')}</h3>
      {message && <p role="status" className="text-xs">{formatNotice(message)}</p>}
      {worker && <>
         <p className="text-xs text-muted-foreground">{[worker.agent?.kind, worker.agent?.model, worker.validation_scope].filter(Boolean).join(' · ')}</p>
         <p className="whitespace-pre-wrap break-words text-sm">{worker.objective}</p>
         {worker.scope && <p className="whitespace-pre-wrap break-words text-xs">{t('scopeSummary', { scope: worker.scope })}</p>}
         {worker.authorization && <p className="whitespace-pre-wrap break-words text-xs">{t('authorizationSummary', { authorization: worker.authorization })}</p>}
         {!!worker.acceptance?.length && <ul aria-label={t('frozenCriteria')} className="list-inside list-disc text-xs">
            {worker.acceptance.map((row) => <li key={row.id}>{row.id} {row.description}</li>)}
         </ul>}
      </>}
   </section>;
}

function InputRevisions({ data, target, progress, selectedRevision, writable, retryCompleted, refresh, onDenied }: {
   data: WorkbenchData; target: Target; progress?: InputProgress; selectedRevision?: number;
   writable: boolean; retryCompleted: boolean; refresh: () => void; onDenied: Reject;
}) {
   const { t, formatNotice, formatTime } = useLocale();
   const [page, setPage] = useState<InputPage>();
   const [trail, setTrail] = useState<number[]>([]);
   const [text, setText] = useState('');
   const [amend, setAmend] = useState<{ id: string; kind: 'replace' | 'withdraw' }>();
   const [busy, setBusy] = useState(false);
   const [message, setMessage] = useState<Notice>();
   const lifetime = useRef<AbortController>(null);
   const requests = useRef(new Map<string, string>());
   const [conflict, setConflict] = useState(false);
   const [rejectedBody, setRejectedBody] = useState<string>();

   useEffect(() => {
      const controller = new AbortController();
      lifetime.current = controller;
      setPage(undefined);
      setBusy(true);
      void data.readInputs(target, controller.signal, trail.at(-1)).then((result) => {
         if (!controller.signal.aborted) setPage(result);
      }).catch((error: unknown) => {
         if (controller.signal.aborted) return;
         if (error instanceof BoardRequestError && error.status === 401) onDenied(error);
         setMessage(errorNotice(error, 'inputRevisionsUnavailable'));
      }).finally(() => {
         if (!controller.signal.aborted) setBusy(false);
      });
      return () => controller.abort();
   }, [data, target.root_task_id, target.task_id, trail, onDenied]);

   const amended = new Set(page?.inputs.flatMap((row) => [row.withdraw_input_id, row.supersedes_input_id]));
   const body = amend?.kind === 'withdraw' ? { withdraw_input_id: amend.id }
      : { text, ...(amend && { supersedes_input_id: amend.id }) };
   const encoded = JSON.stringify(body);
   const retry = requests.current.get(encoded);
   const canSubmit = retry ? writable || retryCompleted
      : writable && encoded !== rejectedBody && page && (!amend || !amended.has(amend.id)) &&
         (amend?.kind === 'withdraw' || text.trim());
   async function submit() {
      const signal = lifetime.current?.signal;
      if (!signal || busy || !canSubmit) return;
      if (!retry && amend?.kind === 'withdraw' && !window.confirm(t('confirmWithdraw', { id: amend.id }))) return;
      const key = retry ?? crypto.randomUUID();
      requests.current.set(encoded, key);
      setBusy(true);
      setMessage(undefined);
      let revision: number | undefined;
      try {
         const record = await data.addInput(target, body, key, signal);
         if (signal.aborted) return;
         requests.current.delete(encoded);
         setConflict(false);
         setText('');
         setAmend(undefined);
         revision = record.Revision;
         setMessage(notice('storedRevision', { revision: String(revision) }));
         // Read the current target again even if the run has not adopted the revision.
         const updated = await data.readInputs(target, signal, trail.at(-1));
         if (!signal.aborted) setPage(updated);
      } catch (error) {
         if (signal.aborted) return;
         if (revision != null) {
            setMessage(notice('storedRevisionRefreshFailed', { revision: String(revision) }));
         } else if (isUncertainWrite(error)) {
            setConflict(false);
            setMessage(notice('inputSubmissionUncertain'));
         } else if (isIssueConflict(error)) {
            requests.current.delete(encoded);
            setConflict(true);
            setTrail([]);
         } else {
            requests.current.delete(encoded);
            setConflict(false);
            setRejectedBody(encoded);
            setMessage(error instanceof BoardRequestError && error.code
               ? notice('inputSubmissionRejected', { code: error.code }) : errorNotice(error, 'submitInputFailed'));
         }
         if (isAccessDenied(error)) onDenied(error);
      } finally {
         if (!signal.aborted) setBusy(false);
      }
   }

   const revisions = [
      [t('inputStored'), page?.stored_revision ?? progress?.stored_revision], [t('inputSelected'), selectedRevision ?? progress?.selected_revision],
      [t('inputPrepared'), progress?.prepared_revision], [t('inputOffered'), progress?.native_offered_revision],
      [t('inputAcknowledged'), progress?.native_ack_revision], [t('inputConsumed'), progress?.consumed_revision], [t('inputCovered'), progress?.covered_revision],
   ] as const;
   return <section className="space-y-2">
      <div className="flex items-center gap-2">
         <h3 className="font-medium">{t('inputRevisions')}</h3>
         <Button size="xs" variant="ghost" disabled={busy} onClick={conflict ? () => setTrail([]) : refresh}>{t('refreshTask')}</Button>
      </div>
      <dl className="flex flex-wrap gap-3 text-xs">
         {revisions.map(([label, revision]) => <div key={label}><dt className="inline text-muted-foreground">{label} </dt><dd className="inline">{revision ?? t('unknown')}</dd></div>)}
      </dl>
      {page && (page.inputs.length ? <ol className="divide-y rounded border">
         {page.inputs.map((row) => <li key={row.id} className="space-y-1 p-2 text-xs">
            <p>{t('inputRevisionSummary', { revision: String(row.revision), actor: row.actor, origin: row.origin, time: formatTime(row.timestamp) })}</p>
            {row.supersedes_input_id && <p className="break-all">{t('replacesInput', { input: row.supersedes_input_id })}</p>}
            {row.withdraw_input_id && <p className="break-all">{t('withdrawsInput', { input: row.withdraw_input_id })}</p>}
            {row.text && <p className="whitespace-pre-wrap break-words">{row.text}</p>}
            {writable && !row.withdraw_input_id && !amended.has(row.id) && <div className="flex gap-2">
               <Button size="xs" variant="ghost" disabled={busy} onClick={() => { setAmend({ id: row.id, kind: 'replace' }); setText(row.text ?? ''); }}>{t('replaceRevision')}</Button>
               <Button size="xs" variant="ghost" disabled={busy} onClick={() => { setAmend({ id: row.id, kind: 'withdraw' }); setText(''); }}>{t('withdrawRevision')}</Button>
            </div>}
         </li>)}
      </ol> : <p className="text-xs text-muted-foreground">{t('noInputRevisions')}</p>)}
      {(trail.length > 0 || page?.next_cursor != null) && <nav className="flex gap-2" aria-label={t('inputPagination')}>
         <Button size="xs" variant="outline" disabled={busy || !trail.length} onClick={() => setTrail(trail.slice(0, -1))}>{t('previousPage')}</Button>
         <Button size="xs" variant="outline" disabled={busy || page?.next_cursor == null}
            onClick={() => { if (page?.next_cursor != null) setTrail([...trail, page.next_cursor]); }}>{t('nextPage')}</Button>
      </nav>}
      {conflict && <p role="alert" className="rounded border border-amber-500/50 p-2 text-sm">{t('reviewConflict')}</p>}
      {(writable && (page || retry || conflict) || retryCompleted && retry) && <form className="space-y-2" onSubmit={(event) => { event.preventDefault(); void submit(); }}>
         {amend && <p className="break-all text-xs">{t(amend.kind === 'withdraw' ? 'withdrawInput' : 'replaceInput', { id: amend.id })}</p>}
         {amend?.kind !== 'withdraw' && <textarea id={'input-' + target.task_id} aria-label={t('supplementalInput')} placeholder={t('supplementalInput')} className="w-full rounded border bg-background p-2 text-sm"
            rows={3} maxLength={8192} value={text} disabled={busy} readOnly={!writable} onChange={(event) => setText(event.target.value)} />}
         <div className="flex gap-2">
            <Button size="xs" variant="outline" type="submit" disabled={busy || !canSubmit}>
               {t(retry ? 'retryRequest' : conflict ? 'confirmAgain' : amend?.kind === 'withdraw' ? 'submitWithdrawal' : amend?.kind === 'replace' ? 'saveReplacement' : 'appendInput')}
            </Button>
            {writable && amend && <Button size="xs" variant="ghost" type="button" disabled={busy} onClick={() => { setAmend(undefined); setText(''); }}>{t('cancelRevision')}</Button>}
         </div>
      </form>}
      {message && <p role="status" className="text-xs">{formatNotice(message)}</p>}
   </section>;
}

export function Assignment({ card, data, progress, selectedRevision, actions, refresh, onDenied }: {
   card: Card; data: WorkbenchData; progress?: InputProgress; selectedRevision?: number; actions: boolean; refresh: () => void; onDenied: Reject;
}) {
   const writable = actions && card.allowed_actions?.includes('input_add') === true &&
      !['stopped', 'stopping', 'passed'].includes(card.display_phase);
   return <div className="space-y-4">
      <Instructions data={data} target={card} onDenied={onDenied} />
      <InputRevisions data={data} target={card} progress={progress} selectedRevision={selectedRevision}
         writable={writable} retryCompleted={actions && card.raw_status === 'completed'} refresh={refresh} onDenied={onDenied} />
   </div>;
}

export function ParentAssignments({ lane, data, linkFor, actions, refresh, onDenied, sort, refreshVersion }: {
   lane: Lane; data: WorkbenchData; linkFor: (target: Target) => string; actions: boolean; refresh: () => void; onDenied: Reject;
   sort?: TemporalSort; refreshVersion: number;
}) {
   const { t, formatNotice, formatNumber } = useLocale();
   const [trail, setTrail] = useState<string[]>([]);
   const [expanded, setExpanded] = useState('');
   const continuation = useBoard(trail.length ? data : undefined, sort ? { sort } : {},
      { root: lane.root_task_id, memberCursor: trail.at(-1) }, refreshVersion);
   useEffect(() => {
      if (continuation.accessDenied) onDenied(new BoardRequestError(403));
   }, [continuation.accessDenied, continuation.error, onDenied]);
   const page = trail.length ? continuation.page?.groups[0] : lane;
   const { summary } = lane;
   return <section className="space-y-2">
      <h3 className="mb-1 text-sm font-medium">{t('parentAssignments')} <span className="text-muted-foreground">{formatNumber(summary.passed)}/{formatNumber(summary.child_count)}</span></h3>
      <p className="text-xs">{t('assignmentSummary', { children: summary.child_count, limit: summary.max_parallel, runs: summary.execution_count, starts: summary.worker_starts ?? t('unknown') })}</p>
      <p className="text-xs">{t('activeMembers', { active: summary.active_workers ?? t('unknown'), members: summary.observed_members })}</p>
      {summary.waiting_on && <p className="break-all text-xs">
         {t('waitingFor', { target: [summary.waiting_on.task_id, t(phaseInfo(summary.waiting_on.display_phase)[1]),
            responsibleLabel(summary.waiting_on.responsible, t), summary.waiting_on.reason].filter(Boolean).join(' · ') })}
      </p>}
      <ul className="flex flex-col border-t border-border/50">
         {page?.cards.map((card) => <li key={card.task_id} className="min-w-0 space-y-2 border-b border-border/50 pb-2">
            <a href={linkFor(card)} className="flex min-h-10 min-w-0 flex-wrap items-center gap-x-2.5 gap-y-1 px-1 py-1 text-sm hover:bg-sidebar/50">
               <PhaseBadge phase={card.display_phase} />
               <span className="shrink-0 text-xs font-medium text-muted-foreground">{card.kind === 'final' ? t('finalAcceptance') : card.child_key}</span>
               <span className="min-w-0 break-words font-medium">{card.title}</span>
               {card.node && <span className="ml-auto break-all text-xs text-muted-foreground">{card.node}</span>}
            </a>
            {card.reason && <p className="break-words text-xs">{card.reason}</p>}
            <p className="text-xs">{t('workerStarts', { starts: card.worker_starts ?? t('unknown') })}</p>
            <PlannedHandoffs rows={card.planned_handoffs ?? []} outputs={card.deliverables} />
            <Button size="xs" variant="outline" aria-expanded={expanded === card.task_id}
               onClick={() => setExpanded(expanded === card.task_id ? '' : card.task_id)}>{t('instructionsAndInputs')}</Button>
            {expanded === card.task_id && <Assignment key={card.task_id} card={card} data={data} actions={actions} refresh={refresh}
               onDenied={onDenied} />}
         </li>)}
      </ul>
      {continuation.error && <p role="status" className="text-xs">{formatNotice(continuation.error)}</p>}
      {(trail.length > 0 || page?.next_member_cursor) && <nav className="flex gap-2" aria-label={t('assignmentPagination')}>
         <Button size="xs" variant="outline" disabled={!trail.length} onClick={() => {
            setExpanded(''); setTrail(trail.slice(0, -1));
         }}>{t('previousMembers')}</Button>
         <Button size="xs" variant="outline" disabled={continuation.loading || !page?.next_member_cursor} onClick={() => {
            if (page?.next_member_cursor) { setExpanded(''); setTrail([...trail, page.next_member_cursor]); }
         }}>{t('nextMembers')}</Button>
      </nav>}
   </section>;
}
