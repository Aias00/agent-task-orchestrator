import { errorNotice, notice, type Notice } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import { type FormEvent, useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react';
import { BoardRequestError, isAccessDenied, isIssueConflict, isUncertainWrite, type DecisionReceipt, type QuestionRef, type WorkbenchData } from '@/data/board-data';
import { evaluateCardActions, type Card, type Target } from '@/model/board-model';
import { canResumeRecordedAnswer, type CurrentQuestion, type TaskDetail } from '@/data/task-data';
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
   resume?: { key: string; card: Card; grant: AbortSignal; submitted?: boolean; binding: NonNullable<CurrentQuestion['resumeBinding']> };
}

function Answer({ question, current, retain, target, data, refresh, onDenied, ready, canResumeReview, blocked, card, controlVersion }: ActionProps & {
   question: QuestionRef;
   current?: CurrentQuestion;
   retain: (ref: QuestionRef) => void;
   ready: boolean;
   canResumeReview: boolean;
   blocked: boolean;
   card?: Card;
   controlVersion?: number;
}) {
   const { t, formatTime, formatNotice } = useLocale();
   const [decision, setDecision] = useState<DecisionReceipt>();
   const [text, setText] = useState(current?.kind === 'review_budget' ? '+1' : '');
   const [state, setState] = useState<'prepared' | 'recorded' | 'uncertain' | 'conflict'>();
   const [error, setError] = useState<Notice>();
   const [busy, setBusy] = useState(false);
   const [receipt, setReceipt] = useState<'checking' | 'missing' | 'unavailable' | { id: string }>();
   const attempt = useRef<AnswerAttempt>(null);
   const operation = useRef<AbortController>(null);
   // The answer and its optional follow-up have separate lifetimes. A new
   // control grant must never authorize a follow-up from a previous grant.
   const resumeGrant = useRef<AbortController>(null);
   const submittedControlVersion = useRef<number | undefined>(undefined);
   useLayoutEffect(() => {
      const grant = new AbortController();
      resumeGrant.current = grant;
      if (!canResumeReview) grant.abort();
      return () => grant.abort();
   }, [canResumeReview, controlVersion]);

   const nextLookup = useRef(0);
   useLayoutEffect(() => () => operation.current?.abort(), []);

   const settle = useCallback((receipt: DecisionReceipt, message?: Notice) => {
      attempt.current = null;
      setDecision(receipt);
      setState('recorded');
      setError(message);
      setText('');
      refresh();
   }, [refresh]);

   const recorded = useCallback(async (sent: AnswerAttempt, receipt: DecisionReceipt, recordedByRequest: boolean, signal: AbortSignal) => {
      const resume = sent.resume;
      if (!resume || !recordedByRequest) {
         settle(receipt, resume && notice('reviewAnswerAlreadyRecorded'));
         return;
      }
      if (resume.grant.aborted) {
         settle(receipt, notice(resume.submitted ? 'resumeUncertain' : 'reviewResumeUnverified'));
         return;
      }
      const grantSignal = AbortSignal.any([signal, resume.grant]);
      setDecision(receipt);
      let eligible = false;
      try {
         eligible = await canResumeRecordedAnswer(data, resume.card, question, grantSignal);
      } catch (caught) {
         if (signal.aborted) return;
         if (caught instanceof BoardRequestError && [401, 403].includes(caught.status)) { onDenied(caught); return; }
      }
      if (signal.aborted || attempt.current !== sent) return;
      if (!eligible || resume.grant.aborted) {
         settle(receipt, notice(resume.submitted ? 'resumeUncertain' : 'reviewResumeUnverified'));
         return;
      }
      try {
         resume.submitted = true;
         await data.resume(sent.target, resume.key, grantSignal, resume.binding);
         if (!signal.aborted) settle(receipt, notice(resume.grant.aborted ? 'reviewResumeDeclined' : 'resumeSubmitted'));
      } catch (caught) {
         if (signal.aborted) return;
         if (resume.grant.aborted) { settle(receipt, notice('reviewResumeDeclined')); return; }
         if (isUncertainWrite(caught) || isAccessDenied(caught)) throw caught;
         settle(receipt, notice('reviewResumeDeclined'));
      }
   }, [data, target, question, settle, onDenied]);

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

   // Polling belongs to the visible snapshot. Once a replay starts it belongs
   // to the original submission and survives a refresh of the same binding.
   const deliver = useCallback(async (sent: AnswerAttempt, observed?: DecisionReceipt) => {
      if (operation.current) return;
      const controller = new AbortController();
      const { signal } = controller;
      operation.current = controller;
      setBusy(true);
      setError(undefined);
      try {
         let receipt = observed;
         if (!receipt && sent.needsLookup) {
            try {
               receipt = await data.readDecision(target, question, signal);
            } catch (caught) {
               if (!(caught instanceof BoardRequestError && caught.status === 404)) throw caught;
            }
         }
         if (signal.aborted) return;
         if (receipt) setDecision(receipt);
         const result = await data.answer(sent.target, question, sent.text, sent.key, signal);
         if (signal.aborted) return;
         if (result) {
            await recorded(sent, result.decision, result.recordedByRequest &&
               (!receipt || result.decision.receipt_id === receipt.receipt_id), signal);
         } else {
            sent.needsLookup = true;
            setState('prepared');
            if (!observed) refresh();
         }
      } catch (caught) {
         if (!signal.aborted) handleError(caught);
      } finally {
         if (observed) nextLookup.current = Date.now() + 3000;
         if (operation.current === controller) operation.current = null;
         if (!signal.aborted) setBusy(false);
      }
   }, [data, target, question, recorded, refresh, handleError]);

   useEffect(() => {
      if (!ready || busy || state !== 'prepared' && state !== 'uncertain') return;
      const controller = new AbortController();
      let timer: ReturnType<typeof setTimeout>;
      async function read() {
         try {
            const receipt = await data.readDecision(target, question, controller.signal);
            const sent = attempt.current;
            if (controller.signal.aborted || operation.current || !sent) return;
            await deliver(sent, receipt);
         } catch (caught) {
            if (controller.signal.aborted || operation.current) return;
            if (caught instanceof BoardRequestError && [401, 403].includes(caught.status)) onDenied(caught);
            else if (isIssueConflict(caught)) handleError(caught);
            else timer = setTimeout(read, 3000);
         }
      }
      timer = setTimeout(read, Math.max(0, nextLookup.current - Date.now()));
      return () => { controller.abort(); clearTimeout(timer); };
   }, [ready, busy, state, data, target, question, deliver, handleError, onDenied]);

   const conflict = state === 'conflict';
   const canConfirm = ready && Boolean(current && (!conflict || receipt === 'missing'));
   const canRetry = ready;
   const valid = current?.kind === 'review_budget' ? /^\+([1-9]|[1-4][0-9]|50)$/.test(text)
      : Boolean(text.trim() && new TextEncoder().encode(text).length <= 8192);
   function submit(event: FormEvent) {
      event.preventDefault();
      if (busy || operation.current || state === 'recorded' || (attempt.current ? !canRetry : !canConfirm || !valid)) return;
      const sent: AnswerAttempt = attempt.current ?? {
         target: data.controlTarget?.(target) ?? target, key: requestKey(), text, needsLookup: false,
         ...(canResumeReview && current?.resumeBinding && card && resumeGrant.current && { resume: { key: requestKey(), card, grant: resumeGrant.current.signal, binding: current.resumeBinding } }),
      };
      // A combined action's receipt belongs to the control grant at submission.
      // Plain answers are independent of later control permission changes.
      if (!attempt.current) submittedControlVersion.current = sent.resume ? controlVersion : undefined;
      attempt.current = sent;
      retain(question);
      return deliver(sent);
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
         {decision ? t('answerRecorded') : state === 'prepared' ? t('answerSubmitted') : t('answerUncertain')}
      </p>}
      {state === 'uncertain' && decision && attempt.current?.resume?.submitted && <p role="status" className="text-sm">{t('resumeUncertain')}</p>}
      {decision && (submittedControlVersion.current == null || submittedControlVersion.current === controlVersion) && <p className="break-all text-xs">
         {t('decisionEvidence', { receipt: decision.receipt_id, time: decision.recorded_at == null ? t('unknown') : formatTime(decision.recorded_at) })}
      </p>}
      {state === 'recorded' && blocked && <p className="text-xs">{t('takeoverQuestionBlocked')}</p>}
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

export function QuestionDecision({ target, data, occurrenceId, question, blocked }: Pick<ActionProps, 'target' | 'data'> & {
   occurrenceId: string; question?: QuestionRef; blocked?: boolean;
}) {
   const { t, formatTime } = useLocale();
   const [result, setResult] = useState<{ target: Target; occurrenceId: string; decision?: DecisionReceipt; denied?: boolean }>();
   const id = question?.id;
   const runId = question ? question.runId : target.run_id || undefined;
   const generation = question?.generation;
   useEffect(() => {
      const controller = new AbortController();
      data.readDecision(target, { id, occurrenceId, runId, generation }, controller.signal).then(decision => {
         if (!controller.signal.aborted) setResult({ target, occurrenceId, decision });
      }, error => {
         if (!controller.signal.aborted) setResult({ target, occurrenceId,
            denied: error instanceof BoardRequestError && [401, 403].includes(error.status) });
      });
      return () => controller.abort();
   }, [data, target, occurrenceId, id, runId, generation]);
   const current = result?.target === target && result.occurrenceId === occurrenceId ? result : undefined;
   const decision = current?.decision;
   return <div role="status" className="break-words text-sm">
      <p>{t(!current ? 'checkingQuestionReceipt' : decision ? 'questionRecorded' : current.denied ? 'workerEvidenceDenied'
         : question ? 'takeoverDecisionMissing' : 'linkedQuestionUnavailable')}</p>
      {decision && <><p>{t('decisionEvidence', { receipt: decision.receipt_id, time: formatTime(decision.recorded_at) })}</p>
         <p>{t(blocked && question?.id ? 'takeoverQuestionBlocked' : 'takeoverQuestionHistory')}
            {' · '}{decision.occurrence.question_id} · {decision.occurrence.occurrence_id}</p></>}
   </div>;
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
   const known = new Map(retained.filter(ref => !detail?.card?.questions?.some(q =>
      q.question_id === ref.id && q.occurrence_id && q.occurrence_id !== ref.occurrenceId)).map(ref => [ref.occurrenceId, ref]));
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
      {oldLink && ready && <QuestionDecision data={props.data} target={props.target} occurrenceId={selected} />}
      {[...known.values()].filter(question => !selected || question.occurrenceId === selected).map((question) => {
         const current = questions.find((q) => q.occurrenceId === question.occurrenceId);
         const canResumeReview = allowReview && (!card || !allowed || currentRun && card.raw_status === 'blocked' && (current
            ? Boolean(current.resumeBinding)
            : allowed?.includes('resume') && !card.questions?.some((ref) => ref.occurrence_id !== question.occurrenceId)));
         const focused = selected === question.occurrenceId;
         return <div key={JSON.stringify([question.occurrenceId, answerVersion])} ref={focused ? focus : undefined} tabIndex={focused ? -1 : undefined}
            className={focused ? 'rounded border p-3' : undefined}>
            <Answer {...props} question={question} current={current} card={card} blocked={Boolean(ready && currentRun && card?.raw_status === 'blocked')} ready={ready} controlVersion={controlVersion} canResumeReview={Boolean(canResumeReview)}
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
