import { useEffect, useRef, useState } from 'react';
import { Button } from '@/components/ui/button';
import { isAccessDenied, isIssueConflict, isUncertainWrite, type WorkbenchData } from '@/data/board-data';
import { makeRepairRequest, matchesRepair, repairSources, type Failure, type Repair, type RepairContext,
   type RepairLink, type RepairWrite } from '@/data/targeted-repair';
import { type MessageKey, type Translate, WorkbenchError } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import type { Target } from '@/model/board-model';
import { executionStatus } from '@/model/execution-labels';

interface Props {
   data: WorkbenchData; target: Target; link: RepairLink; delivery: RepairContext; current: boolean; refresh: () => void;
}
interface Attempt { write: RepairWrite; key: string }
const field = 'mt-1 w-full rounded border bg-background p-2';

function sourceLabel(f: Failure, t: Translate) {
   if (f.receipt_id) return f.parent_criterion + ' · ' + f.receipt_id;
   const label = f.review_id ? t('repairReview', { id: f.review_id }) : t('repairPanel', { id: f.group_id });
   return f.finding_id ? label + ' · ' + f.finding_id : label;
}

function Impact({ proposal }: { proposal: Repair }) {
   const { t } = useLocale();
   const { request, preview } = proposal;
   return <div className="space-y-2 text-xs">
      <p>{sourceLabel(request.final, t)} · {request.final.final_run_id}</p>
      <p className="whitespace-pre-wrap">{proposal.actor} · {request.reason}</p>
      <h5 className="font-medium">{t('repairRebuild')} · {t('repairRevision', { n: preview.graph_revision })}</h5>
      {preview.affected.map(m => <p key={m.task_id}>
         {m.child} · {executionStatus(m.state, t)} · {t('handoffGeneration', { generation: m.generation })} · {m.run_id || t('unknown')}
         <br />{t('repairInput', { n: m.stored_input_revision })} · {m.input_sha256 || t('unknown')}
      </p>)}
      {(['withdrawn', 'retained'] as const).map(kind => <div key={kind}>
         <h5 className="font-medium">{t(kind === 'withdrawn' ? 'repairWithdrawn' : 'repairKept')}</h5>
         {preview[kind].length ? preview[kind].map(p => <p key={p.task_id}>
            {p.child} · {p.commit} · {p.product_id}{p.approved && ' · ' + t('repairApproval')}
         </p>) : '—'}
      </div>)}
      <p>{t('repairImpact')} · {preview.impact_sha256}</p>
   </div>;
}

export function TargetedRepair(props: Props) {
   const { data, target, link, delivery } = props;
   const [access, setAccess] = useState(data.repairAccess);
   useEffect(() => data.watchCapabilities(() => setAccess(data.repairAccess())), [data]);
   if (!access?.propose || (target.task_source && target.task_source !== data.localTaskSource()) ||
       !/^issue-[0-9a-f]{32}$/.test(link.issue_id) || !Number.isSafeInteger(link.revision) || link.revision < 1 ||
       !repairSources(delivery).length) return null;
   return <RepairEditor {...props} key={String(access.confirm)} canConfirm={access.confirm && !!link.owner} />;
}

function RepairEditor({ data, target, link, delivery, current, refresh, canConfirm }: Props & { canConfirm: boolean }) {
   const { t } = useLocale();
   const [editing, setEditing] = useState(false);
   const [sourceKey, setSource] = useState('');
   const [finding, setFinding] = useState('');
   const [child, setChild] = useState('');
   const [feedback, setFeedback] = useState('');
   const [decision, setDecision] = useState('');
   const [saved, setSaved] = useState<{ proposal: Repair; revision: number; own: boolean }>();
   const [busy, setBusy] = useState(false);
   const [message, setMessage] = useState<MessageKey>();
   const [retry, setRetry] = useState<Attempt>();
   const active = useRef<AbortController | null>(null);
   useEffect(() => () => active.current?.abort(), []);
   const sources = repairSources(delivery);
   const failure = sources.find(s => JSON.stringify(s) === sourceKey) ?? (!sourceKey && sources.length === 1 ? sources[0] : undefined);
   const options = [...delivery.members.values()].filter(m => m.status === 'passed' && m.run_id && m.product_id && m.task_id);
   const preview = saved?.proposal;
   const stale = message === 'repairOutdated' || !retry && saved && (link.revision > saved.revision || !matchesRepair(delivery, preview));
   const settled = message === 'repairApplied' || message === 'repairCancelled';
   const reason = decision.trim();

   async function perform(action: RepairWrite['action'] | 'read', prior?: Attempt) {
      if (!current || active.current || stale || settled) return;
      const controller = active.current = new AbortController();
      const { signal } = controller;
      setBusy(true);
      setMessage(undefined);
      let attempt = prior;
      try {
         if (action === 'read') {
            const proposal = await data.readRepair(target, link.issue_id, signal);
            signal.throwIfAborted();
            if (!matchesRepair(delivery, proposal)) throw new WorkbenchError('repairOutdated');
            setSaved({ proposal, revision: link.revision, own: false });
            return;
         }
         if (!attempt) {
            let write: RepairWrite;
            if (action === 'propose_repair') {
               if (!child || !failure || !feedback.trim() || link.pending) return;
               const facts = await data.readRepairFacts(target, link.issue_id, child, signal);
               signal.throwIfAborted();
               const final = finding.trim() && !failure.receipt_id ? { ...failure, finding_id: finding.trim() } : failure;
               write = { action, expected_revision: link.revision, reason: feedback.trim(),
                  repair: makeRepairRequest(delivery, child, final, facts) };
            } else {
               if (!saved || !reason || !matchesRepair(delivery, preview) || preview.apply_key) return;
               write = { action, expected_revision: saved.revision, reason,
                  ...(action === 'apply_repair' && { impact_sha256: preview.preview.impact_sha256 }) };
            }
            attempt = { write, key: crypto.randomUUID() };
         }
         const result = await data.writeRepair(target, link.issue_id, attempt.write, attempt.key, signal);
         signal.throwIfAborted();
         if (action === 'propose_repair') {
            if (!matchesRepair(delivery, result) || result.request_id !== attempt.key ||
                result.request.target.child_task_id !== child || result.request.reason !== attempt.write.reason) {
               throw new WorkbenchError('repairOutdated');
            }
            setSaved({ proposal: result, revision: attempt.write.expected_revision + 1, own: true });
         } else {
            if (!result || !preview || result.request_id !== preview.request_id ||
                result.preview.impact_sha256 !== preview.preview.impact_sha256 ||
                (action === 'apply_repair' ? result.apply_key !== attempt.key || !result.receipt?.input_id ||
                  result.receipt.impact_sha256 !== preview.preview.impact_sha256 : !result.cancelled)) {
               throw new WorkbenchError('repairOutdated');
            }
            setMessage(action === 'apply_repair' ? 'repairApplied' : 'repairCancelled');
         }
         setRetry(undefined);
      } catch (error) {
         if (signal.aborted) return;
         if (error instanceof WorkbenchError && error.messageKey === 'repairOutdated' || isAccessDenied(error) || isIssueConflict(error)) {
            setMessage('repairOutdated');
            setSaved(undefined);
            setRetry(undefined);
         } else if (attempt && isUncertainWrite(error)) {
            setRetry(attempt);
            setMessage('repairUncertain');
         } else {
            setRetry(undefined);
            setMessage('requestFailed');
         }
      } finally {
         active.current = null;
         if (!signal.aborted) setBusy(false);
      }
   }

   if (!current) return null;
   return <section className="my-3 space-y-3 rounded border p-3 text-sm [overflow-wrap:anywhere]">
      <p className="text-xs text-muted-foreground">{link.issue_id}</p>
      {(message || stale) && <p role="status">{t(stale ? 'repairOutdated' : message!)}</p>}
      {(stale || settled || retry || preview?.apply_key) && <Button size="xs" variant="outline" onClick={refresh}>{t('refreshTask')}</Button>}
      {retry && !stale && <Button size="xs" disabled={busy} onClick={() => void perform(retry.write.action, retry)}>{t('retryRequest')}</Button>}
      {!stale && !settled && !retry && (saved ? <>
         <Impact proposal={saved.proposal} />
         {saved.proposal.apply_key ? <p>{t('repairPending')}</p> : <>
            {!canConfirm && <p>{t('repairWaiting')}</p>}
            {(canConfirm || link.can_cancel || saved.own) && <label className="block">{t('repairDecision')}
               <textarea className={field} disabled={busy} value={decision} onChange={e => setDecision(e.target.value)} />
            </label>}
            <div className="flex flex-wrap gap-2">
               {canConfirm && <Button size="sm" type="button" disabled={busy || !reason}
                  onClick={() => void perform('apply_repair')}>{t('repairConfirm')}</Button>}
               {(link.can_cancel || saved.own) && <Button size="sm" variant="outline" type="button" disabled={busy || !reason}
                  onClick={() => void perform('cancel_repair')}>{t('repairCancel')}</Button>}
            </div>
         </>}
      </> : link.pending ? <Button size="sm" disabled={busy} onClick={() => void perform('read')}>{t('repairLoad')}</Button> :
         !editing ? <Button size="sm" variant="outline" onClick={() => setEditing(true)}>{t('repairStart')}</Button> :
         <fieldset disabled={busy} className="min-w-0 space-y-3">
            <p>{t('repairExplain')}</p>
            <label className="block">{t('repairSource')}
               <select className={field} value={failure ? JSON.stringify(failure) : ''} onChange={e => setSource(e.target.value)}>
                  <option disabled value="">—</option>
                  {sources.map(s => <option key={JSON.stringify(s)} value={JSON.stringify(s)}>{sourceLabel(s, t)}</option>)}
               </select>
            </label>
            {failure && !failure.receipt_id && <label className="block">{t('repairFinding')}
               <input className={field} value={finding} onChange={e => setFinding(e.target.value)} />
            </label>}
            <label className="block">{t('repairMember')}
               <select className={field} value={child} onChange={e => setChild(e.target.value)}>
                  <option disabled value="">{t('repairChoose')}</option>
                  {options.map(m => <option key={m.task_id} value={m.task_id}>{m.child_key} · {m.commit}</option>)}
               </select>
            </label>
            <label className="block">{t('repairReason')}
               <textarea value={feedback} className={field} onChange={e => setFeedback(e.target.value)} />
            </label>
            <Button size="sm" type="button" disabled={!failure || !options.some(m => m.task_id === child) || !feedback.trim()}
               onClick={() => void perform('propose_repair')}>{t('repairPropose')}</Button>
         </fieldset>)}
   </section>;
}
