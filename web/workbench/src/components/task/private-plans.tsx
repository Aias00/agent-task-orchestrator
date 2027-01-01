import { useEffect, useRef, useState } from 'react';
import { isAccessDenied, type WorkbenchData } from '@/data/board-data';
import { PlanConflict, type PlanDraft, type PlanPage, type SavedPlan } from '@/data/plan-drafts';
import { errorNotice, notice, type Notice } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';

export interface PreflightDraft {
   spec: string;
   repo: string;
   node: string;
   title?: string;
   saved?: SavedPlan;
   conflict?: PlanConflict;
   validationConflict?: boolean;
   compare?: SavedPlan;
   request?: { body: string; key: string };
}

export function PrivatePlans({ project, read, write, data, draft, validated, busy, setBusy, usePlan, refresh }: {
   project?: string; read?: boolean; write?: boolean; data: WorkbenchData; draft: PreflightDraft;
   validated?: { spec: object; repo: string; node: string };
   busy: boolean; setBusy: (busy: boolean) => void; usePlan: (saved: SavedPlan, keep: boolean) => void; refresh: () => void;
}) {
   const { t, formatNotice, formatList } = useLocale();
   const [page, setPage] = useState<PlanPage>();
   const [title, setTitle] = useState(draft.title ?? '');
   const [selected, setSelected] = useState(draft.saved);
   const [conflict, setConflict] = useState(draft.conflict);
   const [message, setMessage] = useState<Notice>();
   const [candidate, setCandidate] = useState<SavedPlan>();
   const pending = useRef<AbortController>(null);
   useEffect(() => () => pending.current?.abort(), []);

   if (!read && !write) return null;
   if (!project) return <p className="text-xs text-muted-foreground">{t('planSelectProject')}</p>;

   function choose(plan: SavedPlan, keep: boolean) {
      if (busy || plan.published_issue || plan.project_id !== project) return;
      if (!keep) {
         setTitle(plan.title);
         draft.title = plan.title;
      }
      draft.saved = plan;
      draft.conflict = undefined;
      draft.request = undefined;
      setSelected(plan);
      setConflict(undefined);
      setCandidate(undefined);
      setMessage(undefined);
      usePlan(plan, keep);
   }

   async function run(action: (signal: AbortSignal) => Promise<void>) {
      if (pending.current || busy) return;
      const controller = new AbortController();
      pending.current = controller;
      setBusy(true);
      setMessage(undefined);
      setCandidate(undefined);
      try {
         await action(controller.signal);
      } catch (error) {
         if (controller.signal.aborted) return;
         if (error instanceof PlanConflict) {
            draft.conflict = error;
            setConflict(error);
            setPage(undefined);
         } else {
            if (isAccessDenied(error)) {
               setPage(undefined);
               setConflict(undefined);
               draft.conflict = undefined;
               refresh();
            }
            setMessage(errorNotice(error, 'planRequestFailed'));
         }
      } finally {
         if (!controller.signal.aborted) {
            pending.current = null;
            setBusy(false);
         }
      }
   }

   function load(cursor?: string) {
      if (read && project) void run(async signal => {
         const result = await data.readPlans(project, signal, cursor);
         if (!signal.aborted) setPage(result);
      });
   }

   function save() {
      if (!write || !project || !validated || conflict || selected && selected.project_id !== project) return;
      const plan: PlanDraft = { ...(selected ?? { project_id: project, objective: '' }), title,
         spec: validated.spec, repo: validated.repo || undefined, node: validated.node || undefined };
      void run(async signal => {
         const body = JSON.stringify(plan);
         if (draft.request?.body !== body) draft.request = { body, key: crypto.randomUUID() };
         const saved = await data.savePlan(plan, draft.request.key, signal);
         if (signal.aborted) return;
         draft.saved = saved;
         draft.request = undefined;
         setSelected(saved);
         setPage(undefined);
         setMessage(notice('savedRevision', { revision: String(saved.revision) }));
      });
   }

   const label = (plan: SavedPlan) => t('planRevision', { name: plan.title || plan.id, revision: String(plan.revision) });
   const current = conflict?.current ?? candidate;
   return <section className="space-y-2 rounded border p-2 text-xs break-words">
      <h3 className="font-medium">{t('privatePlan')} · {project}</h3>
      {selected && <p>{label(selected)}</p>}
      {write && <>
         <Input aria-label={t('planTitle')} placeholder={t('planTitle')} disabled={busy} value={title}
            onChange={event => { setTitle(event.target.value); draft.title = event.target.value; setMessage(undefined); }} />
         <p className="text-muted-foreground">{t('planNoDispatch')}</p>
      </>}
      <div className="flex flex-wrap gap-1">
         {write && <Button type="button" size="xs" onClick={save} disabled={busy || !validated || !!conflict || !!candidate}>
            {t(selected ? 'planUpdate' : 'planSave')}</Button>}
         {read && <Button type="button" size="xs" variant="outline" disabled={busy || !!conflict}
            onClick={() => load()}>{t('planBrowse')}</Button>}
      </div>
      {page && <div className="max-h-36 space-y-1 overflow-auto">
         {!page.items?.length && <p>{t('planNoneOnPage')}</p>}
         {page.items?.map(plan => <Button type="button" size="xs" variant="ghost" className="w-full justify-start"
            key={plan.id} disabled={busy} onClick={() => setCandidate(plan)}><span className="truncate">{label(plan)}</span></Button>)}
         {page.has_more && <Button type="button" size="xs" variant="outline" disabled={busy}
            onClick={() => load(page.next_cursor)}>{t('nextViewsPage')}</Button>}
      </div>}
      {current && <div className="space-y-1 rounded border p-2">
         {conflict && <p role="alert">{t('planConflict')} {formatList(conflict.fields)}</p>}
         <p>{label(current)} · {[current.repo, current.node].filter(Boolean).join(' · ')}</p>
         <pre className="max-h-44 overflow-auto whitespace-pre-wrap break-all">{JSON.stringify(current.spec, null, 2)}</pre>
         {current.published_issue ? <p>{t('planPublished')}</p> : <div className="flex flex-wrap gap-1">
            <Button type="button" size="xs" variant="outline" disabled={busy}
               onClick={() => choose(current, false)}>{t('planReplaceEditor')}</Button>
            {conflict && <Button type="button" size="xs" variant="outline" disabled={busy}
               onClick={() => choose(current, true)}>{t('planKeepEdits')}</Button>}
         </div>}
         {!conflict && <Button type="button" size="xs" variant="ghost" disabled={busy}
            onClick={() => setCandidate(undefined)}>{t('close')}</Button>}
      </div>}
      {message && <p role="status">{formatNotice(message)}</p>}
   </section>;
}
