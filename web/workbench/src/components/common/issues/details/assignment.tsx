import { useEffect, useRef, useState } from 'react';
import { BoardRequestError, responsibleLabel, type WorkbenchData } from '@/board-data';
import { phaseInfo, type Card, type Lane, type Target } from '@/board-model';
import { Button } from '@/components/ui/button';
import type { FrozenInstructions, InputPage, InputProgress } from '@/insights-data';
import { useBoard } from '@/use-board';
import { PlannedHandoffs } from './preflight';
import { timeLabel } from './activity-feed';
import { PhaseBadge } from '../issue-grid';

type Reject = (error: unknown) => void;

function Instructions({ data, target, onDenied }: { data: WorkbenchData; target: Target; onDenied: Reject }) {
   const [worker, setWorker] = useState<FrozenInstructions>();
   const [message, setMessage] = useState('');
   useEffect(() => {
      const controller = new AbortController();
      void data.readInstructions(target, controller.signal).then((value) => {
         if (controller.signal.aborted) return;
         setWorker(value);
         if (!value) setMessage('冻结指令不可用。');
      }).catch((error: unknown) => {
         if (controller.signal.aborted) return;
         if (error instanceof BoardRequestError && error.status === 401) onDenied(error);
         setMessage(error instanceof Error ? error.message : '冻结指令不可用。');
      });
      return () => controller.abort();
   }, [data, target.root_task_id, target.task_id, onDenied]);
   return <section className="space-y-1.5">
      <h3 className="font-medium">冻结指令</h3>
      {message && <p role="status" className="text-xs">{message}</p>}
      {worker && <>
         <p className="text-xs text-muted-foreground">{[worker.agent?.kind, worker.agent?.model, worker.validation_scope].filter(Boolean).join(' · ')}</p>
         <p className="whitespace-pre-wrap break-words text-sm">{worker.objective}</p>
         {worker.scope && <p className="whitespace-pre-wrap break-words text-xs">范围 {worker.scope}</p>}
         {worker.authorization && <p className="whitespace-pre-wrap break-words text-xs">授权 {worker.authorization}</p>}
         {!!worker.acceptance?.length && <ul aria-label="冻结验收条件" className="list-inside list-disc text-xs">
            {worker.acceptance.map((row) => <li key={row.id}>{row.id} {row.description}</li>)}
         </ul>}
      </>}
   </section>;
}

function InputRevisions({ data, target, progress, selectedRevision, writable, refresh, onDenied }: {
   data: WorkbenchData; target: Target; progress?: InputProgress; selectedRevision?: number;
   writable: boolean; refresh: () => void; onDenied: Reject;
}) {
   const [page, setPage] = useState<InputPage>();
   const [trail, setTrail] = useState<number[]>([]);
   const [text, setText] = useState('');
   const [amend, setAmend] = useState<{ id: string; kind: 'replace' | 'withdraw' }>();
   const [busy, setBusy] = useState(false);
   const [message, setMessage] = useState('');
   const lifetime = useRef<AbortController>(null);
   const request = useRef<{ body: string; key: string }>(null);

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
         setMessage(error instanceof Error ? error.message : '输入修订不可用。');
      }).finally(() => {
         if (!controller.signal.aborted) setBusy(false);
      });
      return () => controller.abort();
   }, [data, target.root_task_id, target.task_id, trail, onDenied]);

   async function submit() {
      const signal = lifetime.current?.signal;
      if (!signal || busy || !writable || amend?.kind !== 'withdraw' && !text.trim()) return;
      if (amend?.kind === 'withdraw' && !window.confirm('撤回输入 ' + amend.id + '？')) return;
      const body = amend?.kind === 'withdraw' ? { withdraw_input_id: amend.id }
         : { text, ...(amend && { supersedes_input_id: amend.id }) };
      const encoded = JSON.stringify(body);
      if (request.current?.body !== encoded) request.current = { body: encoded, key: crypto.randomUUID() };
      setBusy(true);
      setMessage('');
      try {
         const record = await data.addInput(target, body, request.current.key, signal);
         if (signal.aborted) return;
         request.current = null;
         setText('');
         setAmend(undefined);
         setMessage('已存储输入修订 ' + record.Revision);
         // Read the current target again even if the run has not adopted the revision.
         const updated = await data.readInputs(target, signal, trail.at(-1));
         if (!signal.aborted) setPage(updated);
      } catch (error) {
         if (signal.aborted) return;
         if (page && request.current === null) {
            setMessage((prior) => prior + '，列表刷新失败。');
         } else {
            setMessage(error instanceof Error ? error.message : '提交输入失败。');
         }
         if (error instanceof BoardRequestError && error.status === 401) onDenied(error);
      } finally {
         if (!signal.aborted) setBusy(false);
      }
   }

   const revisions = [
      ['已存储', page?.stored_revision ?? progress?.stored_revision], ['运行选用', selectedRevision ?? progress?.selected_revision],
      ['已准备', progress?.prepared_revision], ['已投递', progress?.native_offered_revision],
      ['已确认', progress?.native_ack_revision], ['已采用', progress?.consumed_revision], ['已覆盖', progress?.covered_revision],
   ] as const;
   const amended = new Set(page?.inputs.flatMap((row) => [row.withdraw_input_id, row.supersedes_input_id]));
   return <section className="space-y-2">
      <div className="flex items-center gap-2">
         <h3 className="font-medium">输入修订</h3>
         <Button size="xs" variant="ghost" disabled={busy} onClick={refresh}>刷新任务状态</Button>
      </div>
      <dl className="flex flex-wrap gap-3 text-xs">
         {revisions.map(([label, revision]) => <div key={label}><dt className="inline text-muted-foreground">{label} </dt><dd className="inline">{revision ?? '未知'}</dd></div>)}
      </dl>
      {page && (page.inputs.length ? <ol className="divide-y rounded border">
         {page.inputs.map((row) => <li key={row.id} className="space-y-1 p-2 text-xs">
            <p>修订 {row.revision} · {row.actor} · {row.origin} · {timeLabel(row.timestamp)}</p>
            {row.supersedes_input_id && <p className="break-all">替换 {row.supersedes_input_id}</p>}
            {row.withdraw_input_id && <p className="break-all">撤回 {row.withdraw_input_id}</p>}
            {row.text && <p className="whitespace-pre-wrap break-words">{row.text}</p>}
            {writable && !row.withdraw_input_id && !amended.has(row.id) && <div className="flex gap-2">
               <Button size="xs" variant="ghost" disabled={busy} onClick={() => { setAmend({ id: row.id, kind: 'replace' }); setText(row.text ?? ''); }}>替换修订</Button>
               <Button size="xs" variant="ghost" disabled={busy} onClick={() => { setAmend({ id: row.id, kind: 'withdraw' }); setText(''); }}>撤回修订</Button>
            </div>}
         </li>)}
      </ol> : <p className="text-xs text-muted-foreground">暂无输入修订</p>)}
      {(trail.length > 0 || page?.next_cursor != null) && <nav className="flex gap-2" aria-label="输入分页">
         <Button size="xs" variant="outline" disabled={busy || !trail.length} onClick={() => setTrail(trail.slice(0, -1))}>上一页</Button>
         <Button size="xs" variant="outline" disabled={busy || page?.next_cursor == null}
            onClick={() => { if (page?.next_cursor != null) setTrail([...trail, page.next_cursor]); }}>下一页</Button>
      </nav>}
      {writable && page && <form className="space-y-2" onSubmit={(event) => { event.preventDefault(); void submit(); }}>
         {amend && <p className="break-all text-xs">{amend.kind === 'withdraw' ? '撤回 ' : '替换 '}{amend.id}</p>}
         {amend?.kind !== 'withdraw' && <textarea aria-label="补充任务输入" placeholder="补充任务输入" className="w-full rounded border bg-background p-2 text-sm"
            rows={3} maxLength={8192} value={text} disabled={busy} onChange={(event) => setText(event.target.value)} />}
         <div className="flex gap-2">
            <Button size="xs" variant="outline" type="submit" disabled={busy || amend?.kind !== 'withdraw' && !text.trim()}>
               {amend?.kind === 'withdraw' ? '提交撤回' : amend?.kind === 'replace' ? '保存替换修订' : '追加输入'}
            </Button>
            {amend && <Button size="xs" variant="ghost" type="button" disabled={busy} onClick={() => { setAmend(undefined); setText(''); }}>取消修订</Button>}
         </div>
      </form>}
      {message && <p role="status" className="text-xs">{message}</p>}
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
         writable={writable} refresh={refresh} onDenied={onDenied} />
   </div>;
}

export function ParentAssignments({ lane, data, linkFor, actions, refresh, onDenied }: {
   lane: Lane; data: WorkbenchData; linkFor: (target: Target) => string; actions: boolean; refresh: () => void; onDenied: Reject;
}) {
   const [trail, setTrail] = useState<string[]>([]);
   const [expanded, setExpanded] = useState('');
   const continuation = useBoard(trail.length ? data : undefined, {}, { root: lane.root_task_id, memberCursor: trail.at(-1) }, 0);
   useEffect(() => {
      if (continuation.accessDenied) onDenied(new BoardRequestError(403));
   }, [continuation.accessDenied, continuation.error, onDenied]);
   const page = trail.length ? continuation.page?.groups[0] : lane;
   const { summary } = lane;
   return <section className="space-y-2">
      <h3 className="mb-1 text-sm font-medium">父任务分工 <span className="text-muted-foreground">{summary.passed}/{summary.child_count}</span></h3>
      <p className="text-xs">计划子任务 {summary.child_count} · 并发上限 {summary.max_parallel} · 运行 {summary.execution_count} · Worker 启动观测 {summary.worker_starts ?? '未知'}</p>
      <p className="text-xs">活跃 {summary.active_workers ?? '未知'} · 已观测成员 {summary.observed_members}</p>
      {summary.waiting_on && <p className="break-all text-xs">
         等待 {[summary.waiting_on.task_id, phaseInfo(summary.waiting_on.display_phase)[1],
            responsibleLabel(summary.waiting_on.responsible), summary.waiting_on.reason].filter(Boolean).join(' · ')}
      </p>}
      <ul className="flex flex-col border-t border-border/50">
         {page?.cards.map((card) => <li key={card.task_id} className="min-w-0 space-y-2 border-b border-border/50 pb-2">
            <a href={linkFor(card)} className="flex min-h-10 min-w-0 flex-wrap items-center gap-x-2.5 gap-y-1 px-1 py-1 text-sm hover:bg-sidebar/50">
               <PhaseBadge phase={card.display_phase} />
               <span className="shrink-0 text-xs font-medium text-muted-foreground">{card.kind === 'final' ? '最终验收' : card.child_key}</span>
               <span className="min-w-0 break-words font-medium">{card.title}</span>
               {card.node && <span className="ml-auto break-all text-xs text-muted-foreground">{card.node}</span>}
            </a>
            {card.reason && <p className="break-words text-xs">{card.reason}</p>}
            <p className="text-xs">Worker 启动观测 {card.worker_starts ?? '未知'}</p>
            <PlannedHandoffs rows={card.planned_handoffs ?? []} outputs={card.deliverables} />
            <Button size="xs" variant="outline" aria-expanded={expanded === card.task_id}
               onClick={() => setExpanded(expanded === card.task_id ? '' : card.task_id)}>冻结指令与输入修订</Button>
            {expanded === card.task_id && <Assignment key={card.task_id} card={card} data={data} actions={actions} refresh={refresh}
               onDenied={onDenied} />}
         </li>)}
      </ul>
      {continuation.error && <p role="status" className="text-xs">{continuation.error}</p>}
      {(trail.length > 0 || page?.next_member_cursor) && <nav className="flex gap-2" aria-label="分工分页">
         <Button size="xs" variant="outline" disabled={!trail.length} onClick={() => {
            setExpanded(''); setTrail(trail.slice(0, -1));
         }}>上一批成员</Button>
         <Button size="xs" variant="outline" disabled={continuation.loading || !page?.next_member_cursor} onClick={() => {
            if (page?.next_member_cursor) { setExpanded(''); setTrail([...trail, page.next_member_cursor]); }
         }}>下一批成员</Button>
      </nav>}
   </section>;
}
