import { errorNotice, notice, type Notice } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import { type FormEvent, useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react';
import { BoardRequestError, isAccessDenied, isIssueConflict, isUncertainWrite, type QuestionRef, type WorkbenchData } from '@/data/board-data';
import { evaluateCardActions, type Target } from '@/model/board-model';
import type { CurrentQuestion, TaskDetail } from '@/data/task-data';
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

interface AnswerAttempt {
   target: Target;
   key: string;
   text: string;
   needsLookup: boolean;
   resume?: { key: string; grant: AbortSignal; binding: NonNullable<CurrentQuestion['resumeBinding']> };
}

function Answer({ question, current, retain, target, data, refresh, onDenied, ready, canResumeReview, controlVersion }: ActionProps & {
   question: QuestionRef;
   current?: CurrentQuestion;
   retain: (ref: QuestionRef) => void;
   ready: boolean;
   canResumeReview: boolean;
   controlVersion?: number;
}) {
   const { t, formatNotice } = useLocale();
   const [text, setText] = useState(current?.kind === 'review_budget' ? '+1' : '');
   const [state, setState] = useState<'prepared' | 'recorded' | 'uncertain' | 'conflict'>();
   const [error, setError] = useState<Notice>();
   const [busy, setBusy] = useState(false);
   const [receipt, setReceipt] = useState<'checking' | 'missing' | 'unavailable' | { id: string }>();
   const attempt = useRef<AnswerAttempt>(null);
   const operation = useRef<AbortController>(null);
   useLayoutEffect(() => () => operation.current?.abort(), []);

   // The answer and its optional follow-up have separate lifetimes. A new
   // control grant must never authorize a follow-up from a previous grant.
   const resumeGrant = useRef<AbortController>(null);
   useLayoutEffect(() => {
      const grant = new AbortController();
      resumeGrant.current = grant;
      if (!canResumeReview) grant.abort();
      return () => grant.abort();
   }, [canResumeReview, controlVersion]);

   const recorded = useCallback(async (sent: AnswerAttempt, recordedByRequest: boolean, signal: AbortSignal) => {
      if (signal.aborted) return;
      let message: Notice | undefined;
      if (sent.resume && !recordedByRequest) {
         message = notice('reviewAnswerAlreadyRecorded');
      } else if (sent.resume && sent.resume.grant.aborted) {
         message = notice('reviewResumeDeclined');
      } else if (sent.resume) {
         try {
            await data.resume(sent.target, sent.resume.key, AbortSignal.any([signal, sent.resume.grant]), sent.resume.binding);
            if (!sent.resume.grant.aborted) message = notice('resumeSubmitted');
         } catch (caught) {
            if (!sent.resume.grant.aborted) {
               // Retry uncertain delivery with the original control grant and key.
               if (isUncertainWrite(caught) || isAccessDenied(caught)) throw caught;
               message = notice('reviewResumeDeclined');
            }
         }
      }
      if (signal.aborted) return;
      attempt.current = null;
      setState('recorded');
      setError(message);
      setText('');
      refresh();
   }, [data, refresh]);

   const handleError = useCallback((caught: unknown) => {
      if (caught instanceof BoardRequestError && [401, 403].includes(caught.status)) onDenied(caught);
      else if (isIssueConflict(caught) || caught instanceof BoardRequestError && caught.status === 404) {
         if (attempt.current?.needsLookup && caught instanceof BoardRequestError && caught.code === 'STALE_REQUEST') {
            setError(notice('answerRequestStale'));
         }
         attempt.current = null;
         setState('conflict');
         setReceipt('checking');
         refresh();
      } else if (!isUncertainWrite(caught)) {
         attempt.current = null;
         setState(undefined);
         setError(caught instanceof BoardRequestError && caught.status === 400 ? notice('invalidAnswer') : errorNotice(caught, 'requestFailed'));
      } else setState('uncertain');
   }, [onDenied, refresh]);

   useEffect(() => {
      if (!ready || state !== 'conflict' || receipt !== 'checking') return;
      const controller = new AbortController();
      void data.readDecision(target, question, controller.signal).then((existing) => {
         if (!controller.signal.aborted) setReceipt({ id: existing.receipt_id });
      }, (caught) => {
         if (controller.signal.aborted) return;
         if (caught instanceof BoardRequestError && [401, 403].includes(caught.status)) onDenied(caught);
         setReceipt(caught instanceof BoardRequestError && caught.status === 404 ? 'missing' : 'unavailable');
      });
      return () => controller.abort();
   }, [ready, state, receipt, data, target, question, onDenied]);

   useEffect(() => {
      if (!ready || busy || state !== 'prepared' && state !== 'uncertain') return;
      const controller = new AbortController();
      let timer: ReturnType<typeof setTimeout>;
      async function read() {
         let receiptID: string;
         try {
            receiptID = (await data.readDecision(target, question, controller.signal)).receipt_id;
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
         operation.current = controller;
         try {
            // Prove that the recorded decision agrees with this delivery. An
            // answer from another entry point can race this one.
            const result = await data.answer(sent.target, question, sent.text, sent.key, controller.signal);
            if (controller.signal.aborted || attempt.current !== sent) return;
            if (result) await recorded(sent, result.recordedByRequest && result.decision.receipt_id === receiptID, controller.signal);
            else timer = setTimeout(read, 3000);
         } catch (caught) {
            if (controller.signal.aborted || attempt.current !== sent) return;
            handleError(caught);
            if (attempt.current) timer = setTimeout(read, 3000);
         } finally {
            if (operation.current === controller) operation.current = null;
         }
      }
      void read();
      return () => { controller.abort(); clearTimeout(timer); };
   }, [ready, busy, state, data, target, question, recorded, handleError, onDenied]);

   const conflict = state === 'conflict';
   const canConfirm = ready && Boolean(current && (!conflict || receipt === 'missing'));
   const canRetry = ready;
   const valid = current?.kind === 'review_budget' ? /^\+([1-9]|[1-4][0-9]|50)$/.test(text)
      : Boolean(text.trim() && new TextEncoder().encode(text).length <= 8192);
   async function submit(event: FormEvent) {
      event.preventDefault();
      if (busy || operation.current || state === 'recorded' || (attempt.current ? !canRetry : !canConfirm || !valid)) return;
      const sent: AnswerAttempt = attempt.current ?? {
         target: data.controlTarget?.(target) ?? target, key: requestKey(), text, needsLookup: false,
         ...(canResumeReview && current?.resumeBinding && resumeGrant.current && {
            resume: { key: requestKey(), grant: resumeGrant.current.signal, binding: current.resumeBinding },
         }),
      };
      attempt.current = sent;
      retain(question);
      const controller = new AbortController();
      operation.current = controller;
      setBusy(true);
      setError(undefined);
      try {
         let receiptID: string | undefined;
         if (sent.needsLookup) {
            try {
               receiptID = (await data.readDecision(target, question, controller.signal)).receipt_id;
            } catch (caught) {
               // A prepared command can fail before any decision is written.
               // Replay the exact submission to read that terminal result.
               if (!(caught instanceof BoardRequestError && caught.status === 404)) throw caught;
            }
         }
         if (controller.signal.aborted) return;
         const result = await data.answer(sent.target, question, sent.text, sent.key, controller.signal);
         if (controller.signal.aborted) return;
         if (result) await recorded(sent, result.recordedByRequest && (!receiptID || result.decision.receipt_id === receiptID), controller.signal);
         else {
            sent.needsLookup = true;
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
      {conflict && receipt === 'unavailable' && <Button disabled={!ready} type="button" size="xs" variant="outline" onClick={() => {
         setReceipt('checking');
         refresh();
      }}>{t('retryReceiptLookup')}</Button>}
      {conflict && !current && <p className="text-sm">{t('answerDraftUnavailable')}</p>}
      {current && (!state || conflict) && <p className="whitespace-pre-wrap break-words text-sm">{current.text}</p>}
      {(current && !state || conflict) && <>
         <textarea aria-label={t('answer')} value={text} onChange={(event) => {
            retain(question);
            setText(event.target.value);
         }} required readOnly={!current || typeof receipt === 'object'}
            disabled={busy || !ready} maxLength={8192} className="w-full rounded border bg-background p-2 text-sm" />
         {current && <Button size="xs" disabled={busy || !canConfirm || !valid}>{t(conflict ? 'confirmAgain' : current.resumeBinding && canResumeReview ? 'continueReview' : 'submitAnswer')}</Button>}
      </>}
      {(state === 'prepared' || state === 'uncertain') && <Button size="xs" variant="outline" disabled={busy || !canRetry}>{t('retryRequest')}</Button>}
      {state && state !== 'conflict' && <p role="status" className="text-sm">
         {state === 'prepared' ? t('answerSubmitted') : state === 'recorded' ? t('answerRecorded') : t('answerUncertain')}
      </p>}
      {error && <p role="status" className="text-sm">{formatNotice(error)}</p>}
   </form>;
}

function Resume({ target, data, detail, refresh, onDenied, ready }: ActionProps & { detail?: TaskDetail; ready: boolean }) {
   const { t, formatNotice } = useLocale();
   const [attempt, setAttempt] = useState<{ target: Target; key: string; run?: string | null; status?: string }>();
   const [state, setState] = useState<'prepared' | 'applied' | 'uncertain'>();
   const [busy, setBusy] = useState(false);
   const [error, setError] = useState<Notice>();
   const [conflict, setConflict] = useState(false);
   const operation = useRef<AbortController>(null);
   useLayoutEffect(() => () => operation.current?.abort(), []);

   const card = detail?.card;
   const eligible = evaluateCardActions(card, target, true).can_resume;
   const changed = Boolean(attempt && card && (card.run_id !== attempt.run || card.raw_status !== attempt.status));
   useEffect(() => {
      if (!state || changed) return;
      let ticks = 0;
      const timer = setInterval(() => {
         if (typeof document !== 'undefined' && document.visibilityState === 'hidden') return;
         ticks += 1;
         refresh();
         if (ticks >= 24) clearInterval(timer);
      }, 5000);
      return () => clearInterval(timer);
   }, [state, changed, refresh]);

   async function resume() {
      if (!ready || busy || (!eligible && !attempt)) return;
      const sent = attempt && !changed ? attempt : { target: data.controlTarget(target), key: requestKey(), run: card?.run_id, status: card?.raw_status };
      setAttempt(sent);
      const controller = new AbortController();
      operation.current = controller;
      setBusy(true);
      setError(undefined);
      try {
         const receipt = await data.resume(sent.target, sent.key, controller.signal);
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
         else if (!isUncertainWrite(caught)) {
            setAttempt(undefined);
            setState(undefined);
            setError(caught instanceof BoardRequestError && caught.code === 'NOT_RESUMABLE' ? notice('notResumable') : errorNotice(caught, 'requestFailed'));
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
      {eligible && (!state || changed) && <Button size="xs" variant="outline" disabled={busy || !ready} onClick={resume}>{t(conflict ? 'confirmResumeAgain' : 'resume')}</Button>}
      {state === 'uncertain' && !changed && eligible && <Button size="xs" variant="outline" disabled={busy || !ready} onClick={resume}>{t('retryResume')}</Button>}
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

function Stop({ detail, ready, rework, ...props }: ActionProps & { detail?: TaskDetail; ready: boolean; rework: boolean }) {
   const { t, formatNotice } = useLocale();
   const [stopState, setStopState] = useState<'busy' | 'done' | 'error'>();
   const [stopError, setStopError] = useState<Notice>();
   const pendingStop = useRef<{ target: Target; key: string }>(null);
   const stopOp = useRef<AbortController>(null);
   useLayoutEffect(() => () => stopOp.current?.abort(), []);
   const card = detail?.card;
   const currentRun = card && (!props.target.run_id || props.target.run_id === card.run_id);
   const canStop = evaluateCardActions(card, props.target, true).can_stop;
   const retryStop = currentRun && stopState === 'error' && pendingStop.current !== null;
   async function stop() {
      if (!ready || (!canStop && !retryStop) || stopOp.current || stopState === 'done') return;
      const attempt = pendingStop.current ??= { target: props.data.controlTarget(props.target), key: requestKey() };
      const controller = new AbortController();
      stopOp.current = controller;
      setStopState('busy');
      setStopError(undefined);
      try {
         await props.data.stop(attempt.target, attempt.key, controller.signal);
         if (!controller.signal.aborted) {
            pendingStop.current = null;
            setStopState('done');
            props.refresh();
         }
      } catch (error) {
         if (controller.signal.aborted) return;
         if (isAccessDenied(error)) props.onDenied(error);
         const uncertain = isUncertainWrite(error);
         if (!uncertain) pendingStop.current = null;
         setStopError(uncertain ? notice('requestUncertain') : errorNotice(error, 'requestFailed'));
         setStopState('error');
      } finally {
         stopOp.current = null;
      }
   }
   return <>
      {(canStop || retryStop) && <Button size="xs" variant="outline" disabled={!ready || stopState === 'busy' || stopState === 'done'} onClick={stop}>
         {t(retryStop ? 'retryRequest' : rework ? 'stopRework' : 'stopTask')}
      </Button>}
      {stopState === 'done' && <p role="status">{t('stopRequested')}</p>}
      {stopState === 'error' && <p role="alert">{stopError ? formatNotice(stopError) : t('requestFailed')}</p>}
   </>;
}

export function TaskActions({ detail, actions, canControl, canAnswer, answerVersion, controlVersion, ready, onJumpToInput, ...props }: ActionProps & {
   detail?: TaskDetail;
   actions: boolean;
   canControl?: boolean;
   canAnswer?: boolean;
   answerVersion?: number;
   controlVersion?: number;
   ready: boolean;
   onJumpToInput?: () => void;
}) {
   const { t } = useLocale();
   const card = detail?.card;
   const allowed = card?.allowed_actions;
   const controlAllowed = canControl ?? actions;
   const answerAllowed = (canAnswer ?? actions) && !detail?.answerRestricted;
   const currentRun = card && (!props.target.run_id || props.target.run_id === card.run_id);
   const canAddInput = evaluateCardActions(card, props.target, controlAllowed).can_add_input;
   // Missing detail during refresh pauses a transaction. A confirmed loss
   // of its specific grant retires it, even within the same control epoch.
   const stopping = card?.raw_status === 'stop_requested' || card?.display_phase === 'stopping';
   const allowStop = controlAllowed && (!allowed || allowed.includes('stop') || stopping);
   const allowResume = controlAllowed && (!allowed || allowed.includes('resume'));
   const allowReview = controlAllowed && (!allowed || card?.can_resume_after_answer || allowed.includes('resume'));
   const [drafts, setDrafts] = useState<{ version?: number; refs: QuestionRef[] }>();
   const retained = answerAllowed && drafts?.version === answerVersion ? drafts?.refs ?? [] : [];
   useLayoutEffect(() => { if (!answerAllowed) setDrafts(undefined); }, [answerAllowed]);
   const questions = answerAllowed ? detail?.questions ?? [] : [];
   const selected = props.target.occurrence_id;
   const known = new Map(retained.map((ref) => [ref.occurrenceId, ref]));
   for (const question of questions) if (!known.has(question.occurrenceId)) known.set(question.occurrenceId, question);
   const reveal = selected && questions.some((q) => q.occurrenceId === selected);
   const focus = useRef<HTMLDivElement>(null);
   useEffect(() => {
      if (reveal) focus.current?.focus();
   }, [reveal, selected]);
   const oldLink = answerAllowed && detail && selected && !known.has(selected);
   return <section className="space-y-4 has-[>*]:mt-6">
      {!controlAllowed && !answerAllowed && <p className="text-xs text-muted-foreground">{t('boardReadOnly')}</p>}
      <div className="flex flex-wrap items-start gap-2 empty:hidden">
         {allowStop && <Stop key={"stop-" + controlVersion} {...props} detail={detail} ready={ready}
            rework={questions.some((q) => q.kind === 'review_budget')} />}
         {allowResume && <Resume key={"resume-" + controlVersion} {...props} detail={detail} ready={ready} />}
         {canAddInput && <Button size="xs" variant="outline" onClick={() => {
            onJumpToInput?.();
            const id = 'input-' + props.target.task_id;
            const input = document.getElementById(id);
            if (input) input.focus();
            else requestAnimationFrame(() => document.getElementById(id)?.focus());
         }}>
            {t('supplementalInput')}
         </Button>}
      </div>
      {!!known.size && <h3 className="text-sm font-medium">{t('questionsAndAnswers')}</h3>}
      {oldLink && <QuestionLinkStatus key={answerVersion} data={props.data} target={props.target} occurrenceId={selected} />}
      {[...known.values()].map((question) => {
         const current = questions.find((q) => q.occurrenceId === question.occurrenceId);
         const canResumeReview = allowReview && (!card || !allowed || currentRun && card.raw_status === 'blocked' && (current
            ? Boolean(current.resumeBinding)
            : allowed?.includes('resume') && !card.questions?.some((ref) => ref.occurrence_id !== question.occurrenceId)));
         const focused = selected === question.occurrenceId;
         return <div key={JSON.stringify([question.occurrenceId, answerVersion])} ref={focused ? focus : undefined} tabIndex={focused ? -1 : undefined}
            className={focused ? 'rounded border p-3' : undefined}>
            <Answer {...props} question={question} current={current} ready={ready} controlVersion={controlVersion} canResumeReview={Boolean(canResumeReview)}
               retain={({ id, occurrenceId, runId, generation }) => setDrafts((prior) => {
                  const refs = prior?.version === answerVersion ? prior?.refs ?? [] : [];
                  return refs.some((q) => q.occurrenceId === occurrenceId) ? prior : {
                     version: answerVersion, refs: [...refs, { id, occurrenceId, runId, generation }],
                  };
               })} />
         </div>;
      })}
   </section>;
}
