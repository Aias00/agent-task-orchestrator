import { errorNotice, notice, type Notice } from '@/locale';
import { useLocale } from '@/locale-provider';
import { type FormEvent, useCallback, useEffect, useRef, useState } from 'react';
import { BoardRequestError, isAccessDenied, isIssueConflict, type QuestionRef, type WorkbenchData } from '@/board-data';
import type { Target } from '@/board-model';
import type { CurrentQuestion, TaskDetail } from '@/task-data';
import { Button } from '@/components/ui/button';

interface ActionProps {
   target: Target;
   data: WorkbenchData;
   refresh: () => void;
   onDenied: (error: unknown) => void;
}

function requestKey() {
   return 'workbench-' + Array.from(crypto.getRandomValues(new Uint8Array(16)), (byte) => byte.toString(16).padStart(2, '0')).join('');
}

function Answer({ question, current, retain, target, data, refresh, onDenied }: ActionProps & {
   question: QuestionRef;
   current?: CurrentQuestion;
   retain: (ref: QuestionRef) => void;
}) {
   const { t, formatNotice } = useLocale();
   const resumeBinding = useRef(current?.resumeBinding);
   const [text, setText] = useState(current?.kind === 'review_budget' ? '+1' : '');
   const [state, setState] = useState<'prepared' | 'recorded' | 'uncertain' | 'conflict'>();
   const [error, setError] = useState<Notice>();
   const [busy, setBusy] = useState(false);
   const [receipt, setReceipt] = useState<'checking' | 'missing' | 'unavailable' | { id: string }>();
   const attempt = useRef<{ key: string; text: string }>(null);
   const operation = useRef<AbortController>(null);
   useEffect(() => () => operation.current?.abort(), []);

   const recorded = useCallback(async (key: string, signal: AbortSignal) => {
      let message: Notice | undefined;
      if (resumeBinding.current) {
         try {
            await data.resume(target, key + '-resume', signal, resumeBinding.current);
            message = notice('resumeSubmitted');
         } catch (caught) {
            // A definite refusal to resume does not undo the recorded decision.
            // Retry an uncertain delivery with the same request key.
            if (!(caught instanceof BoardRequestError) || caught.status >= 500 ||
               ['REQUEST_UNRESOLVED', 'EXECUTION_UNKNOWN'].includes(caught.code ?? '')) throw caught;
            message = notice('reviewResumeDeclined');
         }
      }
      if (signal.aborted) return;
      attempt.current = null;
      setState('recorded');
      setError(message);
      setText('');
      refresh();
   }, [data, target, refresh]);

   const handleError = useCallback((caught: unknown) => {
      if (caught instanceof BoardRequestError && [401, 403].includes(caught.status)) onDenied(caught);
      else if (isIssueConflict(caught) || caught instanceof BoardRequestError && caught.status === 404) {
         attempt.current = null;
         setState('conflict');
         setReceipt('checking');
         refresh();
      } else if (caught instanceof BoardRequestError && caught.status === 400) {
         attempt.current = null;
         setState(undefined);
         setError(notice('invalidAnswer'));
      } else setState('uncertain');
   }, [onDenied, refresh]);

   useEffect(() => {
      if (state !== 'conflict' || receipt !== 'checking') return;
      const controller = new AbortController();
      void data.readDecision(target, question, controller.signal).then((existing) => {
         if (!controller.signal.aborted) setReceipt({ id: existing.receipt_id });
      }, (caught) => {
         if (controller.signal.aborted) return;
         if (caught instanceof BoardRequestError && caught.status === 401) onDenied(caught);
         setReceipt(caught instanceof BoardRequestError && caught.status === 404 ? 'missing' : 'unavailable');
      });
      return () => controller.abort();
   }, [state, receipt, data, target, question, onDenied]);

   useEffect(() => {
      if (busy || state !== 'prepared' && state !== 'uncertain') return;
      const controller = new AbortController();
      let timer: ReturnType<typeof setTimeout>;
      async function read() {
         try {
            await data.readDecision(target, question, controller.signal);
         } catch (caught) {
            if (controller.signal.aborted || operation.current) return;
            if (caught instanceof BoardRequestError && [401, 403].includes(caught.status)) {
               onDenied(caught);
               return;
            }
            if (isIssueConflict(caught)) {
               handleError(caught);
               return;
            }
            // An admitted command may take time to reach its execution node.
            timer = setTimeout(read, 3000);
            return;
         }
         const sent = attempt.current;
         if (!sent || controller.signal.aborted || operation.current) return;
         try {
            // Prove that the recorded decision agrees with this delivery. An
            // answer from another entry point can race this one.
            const receipt = await data.answer(target, question, sent.text, sent.key, controller.signal);
            if (controller.signal.aborted || attempt.current !== sent) return;
            if (receipt) await recorded(sent.key, controller.signal);
            else timer = setTimeout(read, 3000);
         } catch (caught) {
            if (controller.signal.aborted || attempt.current !== sent) return;
            handleError(caught);
            if (attempt.current) timer = setTimeout(read, 3000);
         }
      }
      void read();
      return () => { controller.abort(); clearTimeout(timer); };
   }, [busy, state, data, target, question, recorded, handleError, onDenied]);

   const conflict = state === 'conflict';
   const canConfirm = Boolean(current && (!conflict || receipt === 'missing'));
   const valid = current?.kind === 'review_budget' ? /^\+([1-9]|[1-4][0-9]|50)$/.test(text)
      : Boolean(text.trim() && new TextEncoder().encode(text).length <= 8192);
   async function submit(event: FormEvent) {
      event.preventDefault();
      if (busy || operation.current || state === 'recorded' || (!attempt.current && (!canConfirm || !valid))) return;
      const sent = attempt.current ?? { key: requestKey(), text };
      attempt.current = sent;
      retain(question);
      const controller = new AbortController();
      operation.current = controller;
      setBusy(true);
      setError(undefined);
      try {
         const result = await data.answer(target, question, sent.text, sent.key, controller.signal);
         if (controller.signal.aborted) return;
         if (result) await recorded(sent.key, controller.signal);
         else {
            setState('prepared');
            refresh();
         }
      } catch (caught) {
         if (!controller.signal.aborted) handleError(caught);
      } finally {
         operation.current = null;
         if (!controller.signal.aborted) setBusy(false);
      }
   }

   if (!current && !state && !busy && !error) return null;
   return <form className="my-2 space-y-2 rounded-lg border border-border/60 bg-container p-3.5" onSubmit={submit}>
      {conflict && <p role="alert" className="rounded border border-amber-500/50 p-2 text-sm">{t('reviewConflict')}</p>}
      {conflict && typeof receipt === 'object' && <p role="status" className="text-sm">{t('answerConflictReceipt', { receipt: receipt.id })}</p>}
      {conflict && receipt === 'checking' && <p role="status" className="text-sm">{t('checkingQuestionReceipt')}</p>}
      {conflict && receipt === 'unavailable' && <Button type="button" size="xs" variant="outline" onClick={() => {
         setReceipt('checking');
         refresh();
      }}>{t('retryReceiptLookup')}</Button>}
      {conflict && !current && <p className="text-sm">{t('answerDraftUnavailable')}</p>}
      {current && (!state || conflict) && <p className="whitespace-pre-wrap break-words text-sm">{current.text}</p>}
      {(current && !state || conflict) && <>
         <textarea aria-label={t('answer')} value={text} onChange={(event) => {
            if (!text && event.target.value) retain(question);
            setText(event.target.value);
         }} required readOnly={!current || typeof receipt === 'object'}
            disabled={busy} maxLength={8192} className="w-full rounded border bg-background p-2 text-sm" />
         {current && <Button size="xs" disabled={busy || !canConfirm || !valid}>{t(conflict ? 'confirmAgain' : resumeBinding.current ? 'continueReview' : 'submitAnswer')}</Button>}
      </>}
      {(state === 'prepared' || state === 'uncertain') && <Button size="xs" variant="outline" disabled={busy}>{t('retryRequest')}</Button>}
      {state && state !== 'conflict' && <p role="status" className="text-sm">
         {state === 'prepared' ? t('answerSubmitted') : state === 'recorded' ? t('answerRecorded') : t('answerUncertain')}
      </p>}
      {error && <p role="status" className="text-sm">{formatNotice(error)}</p>}
   </form>;
}

function Resume({ target, data, detail, refresh, onDenied }: ActionProps & { detail?: TaskDetail }) {
   const { t, formatNotice } = useLocale();
   const [attempt, setAttempt] = useState<{ key: string; run?: string | null; status?: string }>();
   const [state, setState] = useState<'prepared' | 'applied' | 'uncertain'>();
   const [busy, setBusy] = useState(false);
   const [error, setError] = useState<Notice>();
   const [conflict, setConflict] = useState(false);
   const operation = useRef<AbortController>(null);
   useEffect(() => () => operation.current?.abort(), []);

   const card = detail?.card;
   const eligible = card?.allowed_actions?.includes('resume') &&
      ['blocked', 'stopped', 'waiting_input'].includes(card.raw_status ?? '') &&
      !['awaiting_acceptance', 'reconciling', 'stopping'].includes(card.display_phase) &&
      (!target.run_id || target.run_id === card.run_id);
   const changed = Boolean(attempt && card && (card.run_id !== attempt.run || card.raw_status !== attempt.status));
   useEffect(() => {
      if (!state || changed) return;
      const timer = setInterval(refresh, 5000);
      return () => clearInterval(timer);
   }, [state, changed, refresh]);

   async function resume() {
      if (busy || (!eligible && !attempt)) return;
      const sent = attempt && !changed ? attempt : { key: requestKey(), run: card?.run_id, status: card?.raw_status };
      setAttempt(sent);
      const controller = new AbortController();
      operation.current = controller;
      setBusy(true);
      setError(undefined);
      try {
         const receipt = await data.resume(target, sent.key, controller.signal);
         if (!controller.signal.aborted) {
            setConflict(false);
            setState(receipt.State);
         }
      } catch (caught) {
         if (controller.signal.aborted) return;
         if (isAccessDenied(caught)) onDenied(caught);
         else if (isIssueConflict(caught)) {
            setAttempt(undefined);
            setState(undefined);
            setConflict(true);
         }
         else if (caught instanceof BoardRequestError && caught.code && caught.status < 500 &&
             !['REQUEST_UNRESOLVED', 'EXECUTION_UNKNOWN'].includes(caught.code)) {
            setAttempt(undefined);
            setState(undefined);
            setError(caught.code === 'NOT_RESUMABLE' ? notice('notResumable') : errorNotice(caught, 'requestFailed'));
         } else setState('uncertain');
      } finally {
         if (!controller.signal.aborted) {
            setBusy(false);
            refresh();
         }
      }
   }

   if (!eligible && !state && !error && !busy && !conflict) return null;
   return <div className="space-y-2">
      {conflict && <p role="alert" className="rounded border border-amber-500/50 p-2 text-sm">{t('reviewConflict')}</p>}
      {eligible && (!state || changed) && <Button size="xs" variant="outline" disabled={busy} onClick={resume}>{t(conflict ? 'confirmResumeAgain' : 'resume')}</Button>}
      {state === 'uncertain' && !changed && <Button size="xs" variant="outline" disabled={busy} onClick={resume}>{t('retryResume')}</Button>}
      {state && !changed && <p role="status" className="text-sm">
         {state === 'uncertain' ? t('resumeUncertain') : t('resumeSubmitted')}
      </p>}
      {error && <p role="status" className="text-sm">{formatNotice(error)}</p>}
   </div>;
}

function QuestionLinkStatus({ target, occurrenceId, data }: Pick<ActionProps, 'target' | 'data'> & { occurrenceId: string }) {
   const { t } = useLocale();
   const [message, setMessage] = useState<'checkingQuestionReceipt' | 'questionRecorded' | 'linkedQuestionUnavailable'>('checkingQuestionReceipt');
   useEffect(() => {
      const controller = new AbortController();
      data.readDecision(target, { occurrenceId }, controller.signal).then(() => {
         if (!controller.signal.aborted) setMessage('questionRecorded');
      }, () => {
         if (!controller.signal.aborted) setMessage('linkedQuestionUnavailable');
      });
      return () => controller.abort();
   }, [data, target, occurrenceId]);
   return <p role="status" className="text-sm">{t(message)}</p>;
}

export function TaskActions({ detail, actions, ...props }: ActionProps & { detail?: TaskDetail; actions: boolean }) {
   const { t } = useLocale();
   const [retained, setRetained] = useState<QuestionRef[]>([]);
   const questions = detail?.questions ?? [];
   const selected = props.target.occurrence_id;
   const known = new Map(retained.map((ref) => [ref.occurrenceId, ref]));
   for (const question of questions) if (!known.has(question.occurrenceId)) known.set(question.occurrenceId, question);
   const reveal = selected && questions.some((q) => q.occurrenceId === selected);
   const focus = useRef<HTMLDivElement>(null);
   useEffect(() => {
      if (reveal) focus.current?.focus();
   }, [reveal, selected]);
   const oldLink = detail && selected && !known.has(selected);
   const [stopState, setStopState] = useState<'busy' | 'done' | 'error'>();
   const stopKey = useRef('');
   const card = detail?.card;
   const currentRun = card && (!props.target.run_id || props.target.run_id === card.run_id);
   const canStop = actions && currentRun && card.task_id === card.root_task_id && card.allowed_actions?.includes('stop') &&
      !['passed', 'stopping', 'stopped'].includes(card.display_phase);
   const canAddInput = actions && currentRun && card.allowed_actions?.includes('input_add') &&
      !['passed', 'stopping', 'stopped'].includes(card.display_phase);
   async function stop() {
      if (!canStop || stopState === 'busy') return;
      stopKey.current ||= requestKey();
      setStopState('busy');
      try {
         await props.data.stop(props.target, stopKey.current, new AbortController().signal);
         setStopState('done');
         props.refresh();
      } catch (error) {
         if (isAccessDenied(error)) props.onDenied(error);
         setStopState('error');
      }
   }
   return <section className="space-y-4 has-[>*]:mt-6">
      {!actions && <p className="text-xs text-muted-foreground">{t('boardReadOnly')}</p>}
      <div className="flex flex-wrap items-start gap-2 empty:hidden">
         {canStop && <Button size="xs" variant="outline" disabled={stopState === 'busy' || stopState === 'done'} onClick={stop}>
            {t(questions.some((q) => q.kind === 'review_budget') ? 'stopRework' : 'stopTask')}
         </Button>}
         {actions && <Resume {...props} detail={detail} />}
         {canAddInput && <Button size="xs" variant="outline" onClick={() => document.getElementById('input-' + props.target.task_id)?.focus()}>
            {t('supplementalInput')}
         </Button>}
      </div>
      {stopState === 'done' && <p role="status">{t('stopRequested')}</p>}
      {stopState === 'error' && <p role="alert">{t('requestFailed')}</p>}
      {!!known.size && <h3 className="text-sm font-medium">{t('questionsAndAnswers')}</h3>}
      {oldLink && <QuestionLinkStatus data={props.data} target={props.target} occurrenceId={selected} />}
      {[...known.values()].map((question) => {
         const current = questions.find((q) => q.occurrenceId === question.occurrenceId);
         const focused = selected === question.occurrenceId;
         return <div key={question.occurrenceId} ref={focused ? focus : undefined} tabIndex={focused ? -1 : undefined}
            className={focused ? 'rounded border p-3' : undefined}>
            {actions ? <Answer {...props} question={question} current={current}
               retain={(ref) => setRetained((prior) => prior.some((q) => q.occurrenceId === ref.occurrenceId)
                  ? prior : [...prior, { id: ref.id, occurrenceId: ref.occurrenceId }])} />
               : <p className="whitespace-pre-wrap break-words text-sm">{current?.text}</p>}
         </div>;
      })}
   </section>;
}
