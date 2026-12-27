import { useCallback, useEffect, useRef, useState } from 'react';
import { Button } from '@/components/ui/button';
import { Sheet, SheetContent, SheetTitle } from '@/components/ui/sheet';
import type { WorkbenchData } from '@/data/board-data';
import type { Target } from '@/model/board-model';
import { executionStatus } from '@/model/execution-labels';
import { eventOwner, historyViews, type ChangeEvent, type HistoryView } from '@/data/goals-brief-data';
import { deliveryReminderGuidance } from '@/model/standalone-delivery';
import { localizedLabel, type MessageKey } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import { GoalView, historyLabels } from './goal-view';
import { ProjectionStatus, useProjection } from './projection-read';

const sections = {
   brief: 'workBrief', goal: 'workGoal', changes: 'workChanges', history: 'workHistory',
} as const;
type Section = keyof typeof sections;
type SelectTask = (task: Target, event?: string) => void;

const actionLabels = {
   input: 'goalInputNeeded', acceptance: 'phaseAwaitingAcceptance', blocked: 'statusBlocked', inspect: 'goalNeedsInspection',
} as const satisfies Record<string, MessageKey>;

const activityLabels = {
   quiet: 'goalQuiet', unknown: 'goalActivityUnknown',
} as const satisfies Record<string, MessageKey>;

const historyViewLabels = {
   history: 'workHistory', archived: 'goalArchived', 'pending-acceptance': 'phaseAwaitingAcceptance',
} as const satisfies Record<HistoryView, MessageKey>;

const eventLabels = {
   task_created: 'goalTaskCreated', parent_admitted: 'goalTaskCreated', member_checkpoint: 'goalMemberCheckpoint',
   parent_checkpoint: 'goalWorkflowCheckpoint', acceptance_recorded: 'goalAcceptanceRecorded',
   question_opened: 'goalQuestionOpened', question_answered: 'goalQuestionAnswered',
   run_settled: 'goalRunSettled', checks_finished: 'goalChecksFinished', recheck_completed: 'goalChecksFinished',
   worker_started: 'goalWorkerStarted', worker_finished: 'goalWorkerFinished',
   notification_sent: 'goalNotificationSent', notification_disposed: 'goalNotificationDisposed',
   execution_stage_changed: 'goalStageChanged', review_result_recorded: 'goalReviewRecorded',
   unclassified_event: 'goalUnclassifiedEvent',
} as const satisfies Record<string, MessageKey>;

function BriefView({ data, select }: { data: WorkbenchData; select: SelectTask }) {
   const { t } = useLocale();
   const [expand, setExpand] = useState(false);
   const read = useCallback((signal: AbortSignal) => data.readBrief(expand, signal), [data, expand]);
   const { value: brief, error } = useProjection(read);
   return <>
      {brief ? <>
         {brief.considered != null && <p role="status" className="text-xs text-muted-foreground">
            {t(brief.partial ? 'briefPartial' : 'briefCounts', { count: brief.considered })}
            {(brief.omitted ?? 0) > 0 && ' · ' + t('briefOmitted', { count: brief.omitted })}
            {(brief.unknown ?? 0) > 0 && ' · ' + t('briefUnknown', { count: brief.unknown })}
         </p>}
         {brief.tasks.length ? <ul className="divide-y rounded-md border">
            {brief.tasks.map(row => {
               const root = { root_task_id: row.task_id, task_id: row.task_id };
               const attention = row.action_task_id ? { ...root, task_id: row.action_task_id } : root;
               const event = row.event_id && eventOwner(row.event_id) === row.task_id ? row.event_id : undefined;
               return <li key={row.task_id} className="space-y-1 px-3 py-2">
                  <Button size="xs" variant="link" className="h-auto !px-0 text-left whitespace-normal"
                     onClick={() => select(root)}>{row.task_id}</Button>
                  {row.objective && <p className="whitespace-pre-wrap">{row.objective}</p>}
                  <p className="text-xs text-muted-foreground">
                     {executionStatus(row.state || 'unknown', t)}
                     {row.activity && Object.hasOwn(activityLabels, row.activity) && ' · ' + localizedLabel(activityLabels, row.activity, t)}
                     {row.stage && ' · ' + row.stage}
                     {row.attempt != null && ' · ' + t('goalAttempt', { count: row.attempt })}
                  </p>
                  {row.action && <p className="text-xs">
                     {localizedLabel(actionLabels, row.action, t)}
                     {row.blocker && ' · ' + row.blocker}
                  </p>}
                  {!!row.delivery_reminders?.length && <ul className="space-y-0.5 text-xs text-muted-foreground">
                     {row.delivery_reminders.map((reminder, idx) => {
                        const view = deliveryReminderGuidance(reminder);
                        return <li key={`${reminder.target_ref}-${idx}`}>
                           {reminder.target_ref} · {t(view.stateKey)} · {t(view.guidanceKey)}
                        </li>;
                     })}
                  </ul>}
                  {(row.action_task_id || event) && <div className="flex flex-wrap gap-2 pt-1">
                     {row.action_task_id && <Button size="xs" variant="outline" onClick={() => select(attention)}>
                        {t('goalAttentionTask')}
                     </Button>}
                     {event && <Button size="xs" variant="outline" onClick={() => select(root, event)}>
                        {t('goalLatestChange')}
                     </Button>}
                  </div>}
               </li>;
            })}
         </ul> : <p role="status" className="text-muted-foreground">{t('briefEmpty')}</p>}
      </> : <ProjectionStatus error={error} />}
      {(expand || (brief?.omitted ?? 0) > 0) && <Button size="xs" variant="outline" onClick={() => setExpand(!expand)}>
         {t(expand ? 'briefCollapse' : 'briefExpand')}
      </Button>}
   </>;
}

function PageControls({ previous, next }: { previous?: () => void; next?: () => void }) {
   const { t } = useLocale();
   if (!previous && !next) return null;
   return <nav aria-label={t('taskPagination')} className="flex flex-wrap gap-2">
      <Button size="xs" variant="outline" disabled={!previous} onClick={previous}>{t('previousPage')}</Button>
      <Button size="xs" variant="outline" disabled={!next} onClick={next}>{t('nextPage')}</Button>
   </nav>;
}

function History({ data, select }: { data: WorkbenchData; select: SelectTask }) {
   const { t, formatTime } = useLocale();
   const [view, setView] = useState<HistoryView>('history');
   const [trail, setTrail] = useState<string[]>([]);
   const cursor = trail.at(-1);
   const read = useCallback((signal: AbortSignal) => data.readHistory(view, cursor, signal), [data, view, cursor]);
   const { value: history, error } = useProjection(read);
   const next = history?.next_cursor;
   const rows = history?.tasks.filter(row => view === 'pending-acceptance' ? row.pending_acceptance === true
      : view === 'archived' ? row.history?.archived === true : row.history);
   return <>
      <label className="flex flex-wrap items-center gap-2 text-xs">
         {t('goalHistoryView')}
         <select className="max-w-full rounded-md border bg-background px-2 py-1" value={view} onChange={(event) => {
            setView(event.target.value as HistoryView);
            setTrail([]);
         }}>
            {historyViews.map(key => <option key={key} value={key}>{t(historyViewLabels[key])}</option>)}
         </select>
      </label>
      {!history ? <ProjectionStatus error={error} /> : rows?.length ? <ul className="divide-y rounded-md border">
         {rows.map(row => {
            const target = { root_task_id: row.parent_task_id || row.task_id, task_id: row.task_id };
            const replacement = row.history?.intent?.replacement_task_id;
            return <li key={row.task_id} className="space-y-1 px-3 py-2">
               <Button size="xs" variant="link" className="h-auto !px-0 text-left whitespace-normal"
                  onClick={() => select(target)}>{row.task_id}</Button>
               <p className="text-xs text-muted-foreground">
                  {executionStatus(row.status || 'unknown', t)}
                  {row.history?.archived && ' · ' + t(row.history.inherited_archive ? 'goalInheritedArchive' : 'goalArchived')}
                  {row.pending_acceptance && row.status !== 'awaiting_acceptance' && ' · ' + t('phaseAwaitingAcceptance')}
               </p>
               {[row.history?.intent, row.history?.visibility, row.history?.retirement].map((receipt, index) => receipt &&
                  <p key={index} className="text-xs">
                     {localizedLabel(historyLabels, receipt.action, t)}
                     {receipt.recorded_at && ' · ' + formatTime(receipt.recorded_at)}
                  </p>)}
               {replacement && <Button size="xs" variant="outline" className="h-auto text-left whitespace-normal"
                  onClick={() => select({ root_task_id: replacement, task_id: replacement })}>
                  {t('goalReplacement', { task: replacement })}
               </Button>}
            </li>;
         })}
      </ul> : <p role="status" className="text-muted-foreground">{t('historyEmpty')}</p>}
      <PageControls previous={trail.length ? () => setTrail(trail.slice(0, -1)) : undefined}
         next={next && !trail.includes(next) ? () => setTrail([...trail, next]) : undefined} />
   </>;
}

function ChangeSummary({ event }: { event: ChangeEvent }) {
   const { t, formatTime } = useLocale();
   return <>
      <p className="font-medium">{localizedLabel(eventLabels, event.kind, t)}
         {event.state && ' · ' + executionStatus(event.state, t)}
      </p>
      <p className="text-xs text-muted-foreground">{event.task_id}{event.at && ' · ' + formatTime(event.at)}</p>
   </>;
}

function EventEvidence({ data, task, eventID, replay }: {
   data: WorkbenchData; task: string; eventID: string; replay: () => void;
}) {
   const { t } = useLocale();
   const read = useCallback((signal: AbortSignal) => data.readChangeEvent(task, eventID, signal), [data, task, eventID]);
   const { value: event, error } = useProjection(read);
   const result = event?.facts?.passed ?? event?.facts?.checks_passed;
   const generation = event?.facts?.generation;
   const attempt = event?.facts?.attempt ?? event?.facts?.launch_attempt;
   return <>
      {event ? <section aria-label={t('goalEventEvidence')} className="space-y-1 rounded-md border p-3">
         <ChangeSummary event={event} />
         <p>{t('goalEventReference', { event: event.event_id })}</p>
         {event.run_id && <p>{t('summaryRun', { run: event.run_id })}</p>}
         {typeof result === 'boolean' && <p>{t('goalCheckResult', { result: t(result ? 'passed' : 'failed') })}</p>}
         {typeof generation === 'number' && <p>{t('generationSummary', { generation })}</p>}
         {typeof attempt === 'number' && <p>{t('goalAttempt', { count: attempt })}</p>}
      </section> : <ProjectionStatus error={error} />}
      <Button size="xs" variant="outline" onClick={replay}>{t('goalReplay')}</Button>
   </>;
}

function ChangesView({ data, task, eventID, setEvent }: {
   data: WorkbenchData; task: string; eventID?: string; setEvent: (event?: string) => void;
}) {
   const { t } = useLocale();
   const [trail, setTrail] = useState<string[]>([]);
   const since = trail.at(-1) ?? '0';
   const read = useCallback((signal: AbortSignal) => eventID ? Promise.resolve(undefined) : data.readChanges(task, since, signal),
      [data, task, since, eventID]);
   const { value: changes, error } = useProjection(read);
   if (eventID) return <EventEvidence data={data} task={task} eventID={eventID} replay={() => setEvent()} />;
   if (!changes) return <ProjectionStatus error={error} />;
   if (changes.resync_required || changes.gap) return <>
      <p role="status">{t(changes.gap?.reason === 'history_unavailable' ? 'changesUnavailable' : 'changesGap')}</p>
      {trail.length > 0 && <Button size="xs" variant="outline" onClick={() => setTrail([])}>{t('goalReplayFromStart')}</Button>}
   </>;
   const next = changes.has_more && changes.next_cursor;
   return <>
      {changes.events.length ? <ol className="divide-y rounded-md border">
         {changes.events.map(event => <li key={event.event_id} className="space-y-1 px-3 py-2">
            <ChangeSummary event={event} />
            <Button size="xs" variant="link" className="!px-0" onClick={() => setEvent(event.event_id)}>{t('goalEventEvidence')}</Button>
         </li>)}
      </ol> : <p role="status" className="text-muted-foreground">{t('changesEmpty')}</p>}
      <PageControls previous={trail.length ? () => setTrail(trail.slice(0, -1)) : undefined}
         next={next ? () => setTrail([...trail, next]) : undefined} />
   </>;
}

export function GoalsBrief({ data, initialTask, refreshVersion, refresh, close, restoreFocus, openTask }: {
   data: WorkbenchData;
   initialTask?: Target;
   refreshVersion: number;
   refresh: () => void;
   close: () => void;
   restoreFocus: () => void;
   openTask: (task: Target) => void;
}) {
   const { t } = useLocale();
   const heading = useRef<HTMLHeadingElement>(null);
   const [section, setSection] = useState<Section>(initialTask ? 'goal' : 'brief');
   const [task, setTask] = useState(initialTask);
   const [event, setEvent] = useState<string>();

   const focusContent = () => heading.current?.focus();
   useEffect(() => {
      window.addEventListener('online', refresh);
      return () => window.removeEventListener('online', refresh);
   }, [refresh]);

   function select(target: Target, eventID?: string) {
      setTask(target);
      setEvent(eventID);
      setSection(eventID ? 'changes' : 'goal');
      focusContent();
   }

   return <Sheet open onOpenChange={open => { if (!open) close(); }}>
      <SheetContent id="goals-brief" aria-describedby={undefined} className="w-full gap-0 sm:max-w-xl"
         onOpenAutoFocus={e => { e.preventDefault(); focusContent(); }}
         onCloseAutoFocus={e => { e.preventDefault(); restoreFocus(); }}>
         <header className="space-y-3 border-b p-4 pr-12">
            <SheetTitle>{t('goalsBrief')}</SheetTitle>
            <div className="flex flex-wrap gap-2">
               {(Object.entries(sections) as [Section, MessageKey][]).map(([key, label]) =>
                  <Button key={key} size="xs" aria-pressed={section === key} variant={section === key ? 'secondary' : 'ghost'}
                     disabled={!task && (key === 'goal' || key === 'changes')}
                     onClick={() => { setSection(key); if (key === 'changes') setEvent(undefined); }}>
                     {t(label)}
                  </Button>)}
               <Button size="xs" variant="outline" onClick={refresh}>{t('refresh')}</Button>
            </div>
         </header>
         <div className="min-h-0 flex-1 space-y-4 overflow-y-auto p-4 text-sm [overflow-wrap:anywhere]">
            <h2 ref={heading} tabIndex={-1} className="text-base font-semibold">{t(sections[section])}</h2>
            {task && section === 'goal' && task.task_id !== initialTask?.task_id &&
               <Button size="xs" variant="outline" onClick={() => openTask(task)}>{t('openTaskDetails')}</Button>}
            <div key={JSON.stringify([task?.root_task_id, task?.task_id, refreshVersion])} className="space-y-4">
               {section === 'brief' && <BriefView data={data} select={select} />}
               {section === 'goal' && task && <GoalView data={data} target={task} select={select} />}
               {section === 'changes' && task && <ChangesView data={data} task={task.task_id} eventID={event}
                  setEvent={eventID => { setEvent(eventID); focusContent(); }} />}
               {section === 'history' && <History data={data} select={select} />}
            </div>
         </div>
      </SheetContent>
   </Sheet>;
}
