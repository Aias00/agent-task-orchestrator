import { errorNotice, notice, type Notice } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import { useEffect, useRef, useState, type ReactNode } from 'react';
import { BoardRequestError, isAccessDenied, isIssueConflict, isUncertainWrite, responsibleLabel, type WorkbenchData } from '@/data/board-data';
import { phaseInfo, type Card, type Lane, type Target, type TemporalSort } from '@/model/board-model';
import { Button } from '@/components/ui/button';
import type { FrozenInstructions, InputPage, InputProgress } from '@/data/insights-data';
import { useBoard } from '@/hooks/use-board';
import { PlannedHandoffs } from './preflight';
import { PhaseBadge } from '../board/issue-grid';
import { InputDeliverySummary, InputReceiptHistory } from './input-receipts';

import type { TaskDetail } from '@/data/task-data';
import { ProductAcceptance } from './product-acceptance';

type Reject = (error: unknown) => void;

function Instructions({ data, target, onDenied, detail }: { data: WorkbenchData; target: Target; onDenied: Reject; detail?: TaskDetail }) {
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
   }, [data, target.task_source, target.root_task_id, target.task_id, onDenied]);
   return <section className="space-y-1.5">
      <h3 className="font-medium">{t('frozenInstructions')}</h3>
      {message && <p role="status" className="text-xs">{formatNotice(message)}</p>}
      {worker && <>
         <p className="text-xs text-muted-foreground">{[worker.agent?.kind, worker.agent?.model, worker.validation_scope].filter(Boolean).join(' · ')}</p>
         <p className="whitespace-pre-wrap break-words text-sm">{worker.objective}</p>
         {worker.scope && <p className="whitespace-pre-wrap break-words text-xs">{t('scopeSummary', { scope: worker.scope })}</p>}
         {worker.authorization && <p className="whitespace-pre-wrap break-words text-xs">{t('authorizationSummary', { authorization: worker.authorization })}</p>}
         {!detail && !!worker.acceptance?.length && <ul aria-label={t('frozenCriteria')} className="list-inside list-disc text-xs">
            {worker.acceptance.map((row) => <li key={row.id}>{row.id} {row.description}</li>)}
         </ul>}
      </>}
      {detail && <ProductAcceptance detail={detail} worker={worker} data={data} />}
   </section>;
}

function InputRevisions({ data, target, product, progress, selectedRevision, run, generation, current = true, writable, retryCompleted, refresh, refreshVersion, snapshotSequence,
   onDenied, active = true, render = (content) => content }: {
   data: WorkbenchData; target: Target; product?: string; progress?: InputProgress; selectedRevision?: number;
   run?: string | null; generation?: number | null; current?: boolean;
   writable: boolean; retryCompleted: boolean; refresh: () => void; refreshVersion: number; snapshotSequence?: number; onDenied: Reject;
   active?: boolean; render?: (content: ReactNode) => ReactNode;
}) {
   const { t, formatNotice, formatTime } = useLocale();
   const [loaded, setLoaded] = useState<{ cursor?: number; page: InputPage }>();
   const [trail, setTrail] = useState<number[]>([]);
   const [text, setText] = useState('');
   const [amend, setAmend] = useState<{ id: string; kind: 'replace' | 'withdraw' }>();
   const [confirmWithdrawID, setConfirmWithdrawID] = useState<string>();
   const [busy, setBusy] = useState(false);
   const [reading, setReading] = useState(false);
   const [message, setMessage] = useState<Notice>();
   const [readError, setReadError] = useState<Notice>();
   // Only retain the disclosure preference while the editor is hidden for a
   // refresh. The newly authorized run fetches its own receipts from page one.
   const [openHistory, setOpenHistory] = useState<string>();
   const historyKey = JSON.stringify([target.task_source, target.root_task_id, target.task_id, run, generation]);
   const [confirmedRevision, setConfirmedRevision] = useState<number>();
   const [reread, setReread] = useState(0);
   const write = useRef<AbortController>(null);
   const requests = useRef(new Map<string, string>());
   const [conflict, setConflict] = useState(false);
   const [rejectedBody, setRejectedBody] = useState<string>();
   const cursor = trail.at(-1);
   const page = loaded?.cursor === cursor ? loaded?.page : undefined;
   useEffect(() => () => write.current?.abort(), []);

   function clearAccess() {
      write.current?.abort();
      write.current = null;
      requests.current.clear();
      setOpenHistory(undefined);
      setBusy(false);
      setLoaded(undefined);
      setTrail([]);
      setText('');
      setAmend(undefined);
      setConfirmWithdrawID(undefined);
      setConflict(false);
      setRejectedBody(undefined);
      setConfirmedRevision(undefined);
      setMessage(undefined);
   }

   useEffect(() => {
      if (!active) {
         setLoaded(undefined);
         // Keep the cursor across a transient parent reload. clearAccess retires it on denial.
         return;
      }
      const controller = new AbortController();
      setReading(true);
      void data.readInputs(target, controller.signal, cursor).then((result) => {
         if (controller.signal.aborted) return;
         setLoaded((previous) => previous && previous.cursor === cursor && previous.page.stored_revision > result.stored_revision
            ? previous : { cursor, page: result });
         setReadError(undefined);
      }).catch((error: unknown) => {
         if (controller.signal.aborted) return;
         if (isAccessDenied(error)) clearAccess();
         if (error instanceof BoardRequestError && error.status === 401) onDenied(error);
         setReadError(errorNotice(error, 'inputRevisionsUnavailable'));
      }).finally(() => {
         if (!controller.signal.aborted) setReading(false);
      });
      return () => controller.abort();
   }, [active, data, target.task_source, target.root_task_id, target.task_id, cursor, refreshVersion, snapshotSequence, reread, progress?.stored_revision, onDenied]);

   const amended = new Set(page?.inputs.flatMap((row) => [row.withdraw_input_id, row.supersedes_input_id]));
   const body = amend?.kind === 'withdraw' ? { withdraw_input_id: amend.id }
      : { text, ...(amend && { supersedes_input_id: amend.id }) };
   const encoded = JSON.stringify(body);
   const retry = requests.current.get(encoded);
   const canSubmit = retry ? writable || retryCompleted
      : writable && encoded !== rejectedBody && page && (!amend || !amended.has(amend.id)) &&
         (amend?.kind === 'withdraw' || text.trim());
   async function submit(confirmed = false) {
      if (!active || write.current || !canSubmit || reading && !retry) return;
      if (!retry && amend?.kind === 'withdraw' && !confirmed && confirmWithdrawID !== amend.id) {
         setConfirmWithdrawID(amend.id);
         return;
      }
      setConfirmWithdrawID(undefined);
      const controller = new AbortController();
      const { signal } = controller;
      write.current = controller;
      const key = retry ?? crypto.randomUUID();
      requests.current.set(encoded, key);
      setBusy(true);
      setMessage(undefined);
      try {
         const record = await data.addInput(target, body, key, signal);
         if (signal.aborted) return;
         requests.current.delete(encoded);
         setConflict(false);
         setText('');
         setAmend(undefined);
         setConfirmedRevision(record.Revision);
         setMessage(notice('storedRevision', { revision: String(record.Revision) }));
         setReread((value) => value + 1);
      } catch (error) {
         if (signal.aborted) return;
         if (isAccessDenied(error)) {
            clearAccess();
            onDenied(error);
         } else if (isUncertainWrite(error)) {
            setConflict(false);
            setMessage(notice('inputSubmissionUncertain'));
         } else if (isIssueConflict(error)) {
            requests.current.delete(encoded);
            setConflict(true);
            setTrail([]);
            setReread((value) => value + 1);
         } else {
            requests.current.delete(encoded);
            setConflict(false);
            setRejectedBody(encoded);
            setMessage(error instanceof BoardRequestError && error.code
               ? notice('inputSubmissionRejected', { code: error.code }) : errorNotice(error, 'submitInputFailed'));
         }
      } finally {
         if (write.current === controller) {
            write.current = null;
            setBusy(false);
         }
      }
   }

   const stored = Math.max(loaded?.page.stored_revision ?? -1, progress?.stored_revision ?? -1, confirmedRevision ?? -1);
   const storedButUnread = readError && message?.key === 'storedRevision' && confirmedRevision != null &&
      (loaded?.page.stored_revision ?? -1) < confirmedRevision;
   const selected = selectedRevision ?? progress?.selected_revision;
   const revisions = [
      [t('inputStored'), stored < 0 ? undefined : stored], [t('inputSelected'), selected],
      [t('inputPrepared'), progress?.prepared_revision], [t('inputOffered'), progress?.native_offered_revision],
      [t('inputAcknowledged'), progress?.native_ack_revision], [t('inputConsumed'), progress?.consumed_revision],
      [t('inputProductRevision'), progress?.covered_revision],
   ] as const;
   return render(<section className="space-y-2">
      <div className="flex items-center gap-2">
         <h3 className="font-medium">{t('inputRevisions')}</h3>
         <Button size="xs" variant="ghost" onClick={refresh}>{t('refreshTask')}</Button>
      </div>
      <dl className="flex flex-wrap gap-3 text-xs">
         {(current ? revisions : revisions.slice(0, 1)).map(([label, revision]) => <div key={label}>
            <dt className="inline text-muted-foreground">{label} </dt>
            <dd className="inline">{typeof revision === 'number' && Number.isSafeInteger(revision) && revision >= 0 ? revision : t('unknown')}</dd>
         </div>)}
      </dl>
      {stored > 0 && <p className="text-xs text-muted-foreground">{t('inputStoredMeaning')}</p>}
      {current && <InputDeliverySummary progress={progress} stored={stored} selected={selected} />}
      {run && stored > 0 && <InputReceiptHistory key={historyKey}
         open={openHistory === historyKey} onOpenChange={open => setOpenHistory(open ? historyKey : undefined)}
         data={data} target={target} product={product} run={run} generation={generation} current={current} active={active} revision={stored}
         refreshVersion={refreshVersion} snapshotSequence={snapshotSequence} />}
      {page && (page.inputs.length ? <ol className="divide-y rounded border">
         {page.inputs.map((row) => <li key={row.id} className="space-y-1 p-2 text-xs">
            <p>{t('inputRevisionSummary', { revision: String(row.revision), actor: row.actor, origin: row.origin, time: formatTime(row.timestamp) })}</p>
            {row.supersedes_input_id && <p className="break-all">{t('replacesInput', { input: row.supersedes_input_id })}</p>}
            {row.withdraw_input_id && <p className="break-all">{t('withdrawsInput', { input: row.withdraw_input_id })}</p>}
            {row.text && <p className="whitespace-pre-wrap break-words">{row.text}</p>}
            {Array.isArray(row.materials) && row.materials.map((material, i) => {
               const path = typeof material?.path === 'string' && /^[\p{L}\p{M}\p{N}_ ().-]+(?:\/[\p{L}\p{M}\p{N}_ ().-]+)*$/u.test(material.path) &&
                  !material.path.split('/').includes('..') ? material.path : undefined;
               const commit = typeof material?.commit === 'string' && /^(?:[a-f0-9]{40}|[a-f0-9]{64})$/.test(material.commit) ? material.commit : undefined;
               return <p key={i} className="break-all">{t('inputMaterialRef')} · {[path, commit].filter(Boolean).join(' · ') || t('materialRefUnavailable')}</p>;
            })}
            {writable && !row.withdraw_input_id && !amended.has(row.id) && <div className="flex gap-2">
               <Button size="xs" variant="ghost" disabled={busy} onClick={() => { setAmend({ id: row.id, kind: 'replace' }); setConfirmWithdrawID(undefined); setText(row.text ?? ''); }}>{t('replaceRevision')}</Button>
               <Button size="xs" variant="ghost" disabled={busy} onClick={() => { setAmend({ id: row.id, kind: 'withdraw' }); setConfirmWithdrawID(undefined); setText(''); }}>{t('withdrawRevision')}</Button>
            </div>}
         </li>)}
      </ol> : <p className="text-xs text-muted-foreground">{t('noInputRevisions')}</p>)}
      {(trail.length > 0 || page?.next_cursor != null) && <nav className="flex gap-2" aria-label={t('inputPagination')}>
         <Button size="xs" variant="outline" disabled={busy || reading || !trail.length} onClick={() => setTrail(trail.slice(0, -1))}>{t('previousPage')}</Button>
         <Button size="xs" variant="outline" disabled={busy || reading || page?.next_cursor == null}
            onClick={() => { if (page?.next_cursor != null) setTrail([...trail, page.next_cursor]); }}>{t('nextPage')}</Button>
      </nav>}
      {conflict && <p role="alert" className="rounded border border-amber-500/50 p-2 text-sm">{t('reviewConflict')}</p>}
      {(writable && (page || text || amend || retry || conflict) || retryCompleted && retry) && <form className="space-y-2" onSubmit={(event) => { event.preventDefault(); void submit(); }}>
         {amend && <p className="break-all text-xs">{t(amend.kind === 'withdraw' ? 'withdrawInput' : 'replaceInput', { id: amend.id })}</p>}
         {amend?.kind !== 'withdraw' && <textarea id={'input-' + target.task_id} aria-label={t('supplementalInput')} placeholder={t('supplementalInput')} className="w-full rounded border bg-background p-2 text-sm"
            rows={3} maxLength={8192} value={text} disabled={busy} readOnly={!writable} onChange={(event) => setText(event.target.value)} />}
         {confirmWithdrawID && amend?.kind === 'withdraw' && confirmWithdrawID === amend.id && (
            <div role="alert" className="flex flex-wrap items-center gap-2 rounded border border-amber-500/50 bg-amber-500/10 p-2 text-xs">
               <span className="break-all">{t('confirmWithdraw', { id: amend.id })}</span>
               <Button size="xs" variant="default" className="bg-destructive text-white hover:bg-destructive/90" type="button" disabled={busy} onClick={() => void submit(true)}>{t('submitWithdrawal')}</Button>
               <Button size="xs" variant="ghost" type="button" disabled={busy} onClick={() => setConfirmWithdrawID(undefined)}>{t('cancelRevision')}</Button>
            </div>
         )}
         <div className="flex gap-2">
            {!(confirmWithdrawID && amend?.kind === 'withdraw' && confirmWithdrawID === amend.id) && (
               <Button size="xs" variant="outline" type="submit" disabled={busy || reading && !retry || !canSubmit}>
                  {t(retry ? 'retryRequest' : conflict ? 'confirmAgain' : amend?.kind === 'withdraw' ? 'submitWithdrawal' : amend?.kind === 'replace' ? 'saveReplacement' : 'appendInput')}
               </Button>
            )}
            {writable && amend && <Button size="xs" variant="ghost" type="button" disabled={busy} onClick={() => { setAmend(undefined); setConfirmWithdrawID(undefined); setText(''); }}>{t('cancelRevision')}</Button>}
         </div>
      </form>}
      {message && !storedButUnread && <p role="status" className="text-xs">{formatNotice(message)}</p>}
      {readError && <p role="status" className="text-xs">{formatNotice(storedButUnread
         ? notice('storedRevisionRefreshFailed', { revision: String(confirmedRevision) }) : readError)}</p>}
   </section>);
}

function canAddInput(card: Card, actions: boolean) {
   return actions && card.allowed_actions?.includes('input_add') === true &&
      !['stopped', 'stopping', 'passed'].includes(card.display_phase);
}

function inputAccessRevoked(card?: Card) {
   // Missing actions provide no authorization evidence. A completed task
   // can still resolve an earlier request using its original key.
   return card?.allowed_actions?.includes('input_add') === false && card.raw_status !== 'completed';
}

export function Assignment({ target, card, data, detail, progress, selectedRevision, run, actions, controlVersion = 0, refresh, refreshVersion, snapshotSequence, onDenied }: {
   target: Target; card?: Card; detail?: TaskDetail; data: WorkbenchData; progress?: InputProgress; selectedRevision?: number; actions: boolean;
   controlVersion?: number; refresh: () => void; refreshVersion: number; onDenied: Reject;
   snapshotSequence?: number;
   run?: string;
}) {
   return <div className="space-y-4">
      {card && <Instructions key={JSON.stringify([card.task_source, card.task_id, card.node, run, card.generation, card.product_id, actions, refreshVersion])} detail={detail} data={data} target={card} onDenied={onDenied} />}
      <InputRevisions key={JSON.stringify([controlVersion, inputAccessRevoked(card)])}
         data={data} target={card ?? target} product={card?.product_id} active={Boolean(card)} render={card ? undefined : () => null}
         progress={progress} selectedRevision={selectedRevision}
         run={run} generation={card?.generation} current={!run || run === card?.run_id}
         writable={Boolean(card && canAddInput(card, actions))} retryCompleted={actions && card?.raw_status === 'completed'} refresh={refresh}
         refreshVersion={refreshVersion} snapshotSequence={snapshotSequence} onDenied={onDenied} />
   </div>;
}

export function ParentAssignments({ target, lane, summaryUnavailable, data, linkFor, actions, controlVersion = 0, refresh, onDenied, sort, refreshVersion, snapshotSequence }: {
   target: Target; lane?: Lane; summaryUnavailable?: boolean; data: WorkbenchData; linkFor: (target: Target) => string; actions: boolean; controlVersion?: number; refresh: () => void; onDenied: Reject;
   sort?: TemporalSort; refreshVersion: number; snapshotSequence?: number;
}) {
   const { t, formatNotice, formatNumber } = useLocale();
   const [trail, setTrail] = useState<string[]>([]);
   const [expanded, setExpanded] = useState<Card>();
   const [reloadMembers, setReloadMembers] = useState(false);
   const fetchMembers = reloadMembers || trail.length > 0;
   const { task_source: source, root_task_id: root } = target;
   // If the root projection fails but status still authorizes this parent,
   // recheck the expanded member independently. A search never grants writes.
   const probe = !lane && summaryUnavailable ? expanded?.task_id : undefined;
   const queryMembers = Boolean(probe || lane && fetchMembers);
   const continuation = useBoard(queryMembers ? data : undefined,
      probe ? { search: probe } : sort ? { sort } : {},
      { ...(source && { source }), ...(!probe && { root, memberCursor: trail.at(-1) }) }, refreshVersion);
   useEffect(() => {
      if (continuation.accessDenied) onDenied(new BoardRequestError(403));
   }, [continuation.accessDenied, continuation.error, onDenied]);
   useEffect(() => {
      if (probe || !continuation.stale) return;
      setReloadMembers(true);
      setTrail([]);
   }, [continuation.stale, probe]);
   const currentLane = continuation.page?.groups.find(row => row.root_task_id === root && row.task_source === source);
   const page = queryMembers ? currentLane : lane;
   const memberSnapshotSequence = queryMembers ? continuation.page?.snapshot_sequence : snapshotSequence;
   const summary = lane?.summary;
   const visible = probe ? page?.cards.filter(card => card.task_id === probe) : page?.cards;
   const members = new Map(visible?.map((card) => [card.task_id, card]));
   const expandedCard = expanded && members.get(expanded.task_id);
   useEffect(() => {
      if (expandedCard && (expandedCard.run_id !== expanded?.run_id || expandedCard.generation !== expanded?.generation ||
         expandedCard.control_epoch !== expanded?.control_epoch)) {
         setExpanded(expandedCard);
      }
   }, [expandedCard, expanded]);
   const memberIDs = Array.from(members.keys());
   // Keep the expanded editor mounted while its member page reloads. Only
   // a card from the current authorized page can render it or enable writes.
   if (expanded && !members.has(expanded.task_id)) memberIDs.push(expanded.task_id);
   function memberRow(card: Card, assignment?: ReactNode) {
      return <li key={card.task_id} className="min-w-0 space-y-2 border-b border-border/50 pb-2">
         <a href={linkFor(card)} className="flex min-h-10 min-w-0 flex-wrap items-center gap-x-2.5 gap-y-1 px-1 py-1 text-sm hover:bg-sidebar/50">
            <PhaseBadge phase={card.display_phase} />
            <span className="shrink-0 text-xs font-medium text-muted-foreground">{card.kind === 'final' ? t('finalAcceptance') : card.child_key}</span>
            <span className="min-w-0 break-words font-medium">{card.title}</span>
            {card.node && <span className="ml-auto break-all text-xs text-muted-foreground">{card.node}</span>}
         </a>
         {card.reason && <p className="break-words text-xs">{card.reason}</p>}
         <p className="text-xs">{t('workerStarts', { starts: card.worker_starts ?? t('unknown') })}</p>
         <PlannedHandoffs rows={card.planned_handoffs ?? []} outputs={card.deliverables} />
         <Button size="xs" variant="outline" aria-expanded={expanded?.task_id === card.task_id}
            onClick={() => setExpanded(expanded?.task_id === card.task_id ? undefined : card)}>{t('instructionsAndInputs')}</Button>
         {assignment}
      </li>;
   }
   return <section className="space-y-2" hidden={!lane && !probe}>
      {summary && <>
      <h3 className="mb-1 text-sm font-medium">{t('parentAssignments')} <span className="text-muted-foreground">{formatNumber(summary.passed)}/{formatNumber(summary.child_count)}</span></h3>
      <p className="text-xs">{t('assignmentSummary', { children: summary.child_count, limit: summary.max_parallel, runs: summary.execution_count, starts: summary.worker_starts ?? t('unknown') })}</p>
      <p className="text-xs">{t('activeMembers', { active: summary.active_workers ?? t('unknown'), members: summary.observed_members })}</p>
      {summary.waiting_on && <p className="break-all text-xs">
         {t('waitingFor', { target: [summary.waiting_on.task_id, t(phaseInfo(summary.waiting_on.display_phase)[1]),
            responsibleLabel(summary.waiting_on.responsible, t), summary.waiting_on.reason].filter(Boolean).join(' · ') })}
      </p>}
      </>}
      <ul className="flex flex-col border-t border-border/50">
         {memberIDs.map((id) => {
            const card = members.get(id);
            if (expanded?.task_id !== id) return card && memberRow(card);
            const binding = card ?? expanded;
            const ready = Boolean(card) && !continuation.loading && !continuation.error;
            const inputKey = JSON.stringify([binding.task_source, binding.root_task_id, id, binding.node, binding.run_id, binding.product_id, binding.generation, binding.control_epoch,
               controlVersion, inputAccessRevoked(ready ? card : undefined)]);
            return <InputRevisions key={inputKey} target={binding} product={card?.product_id} active={ready} data={data}
               run={card?.run_id} generation={card?.generation}
               writable={Boolean(!probe && card && canAddInput(card, actions))}
               retryCompleted={!probe && actions && card?.raw_status === 'completed'}
               refresh={refresh} refreshVersion={refreshVersion} snapshotSequence={memberSnapshotSequence} onDenied={onDenied}
               render={(content) => ready && card && memberRow(card, <div className="space-y-4">
                  {!probe && <Instructions data={data} target={card} onDenied={onDenied} />}
                  {content}
               </div>)} />;
         })}
      </ul>
      {continuation.error && <p role="status" className="text-xs">{formatNotice(continuation.error)}</p>}
      {lane && (trail.length > 0 || page?.next_member_cursor) && <nav className="flex gap-2" aria-label={t('assignmentPagination')}>
         <Button size="xs" variant="outline" disabled={!trail.length} onClick={() => {
            setTrail(trail.slice(0, -1));
         }}>{t('previousMembers')}</Button>
         <Button size="xs" variant="outline" disabled={continuation.loading || !page?.next_member_cursor} onClick={() => {
            if (page?.next_member_cursor) setTrail([...trail, page.next_member_cursor]);
         }}>{t('nextMembers')}</Button>
      </nav>}
   </section>;
}
