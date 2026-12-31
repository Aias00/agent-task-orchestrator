import { useLayoutEffect, useRef, useState } from 'react';
import { BoardRequestError, isAccessDenied } from '@/data/board-data';
import type { GitHubEvidence, GitHubItem, PRCheck, PRDetail, PRReview, WorkbenchData } from '@/data/board-data';
import { Button } from '@/components/ui/button';
import { useLocale } from '@/i18n/locale-provider';
import { newIdempotencyKey, safeExternalUrl } from './github-helpers';

function Summary({ evidence: e }: { evidence?: GitHubEvidence }) {
   const { t } = useLocale();
   const complete = e?.evidence_complete && e.head_sha && !e.evidence_incomplete_reason;
   const status = (value: string) => {
      switch (value) {
         case 'approved_current': return t('githubApprovedCurrent');
         case 'mixed_disagreement': return t('githubDisagreement');
         case 'stale_pending_rereview': return t('githubStale');
         case 'changes_requested': return t('githubBlocked');
         case 'no_checks': return t('githubNoChecks');
         default: return value;
      }
   };
   return (
      <span className="inline-flex flex-wrap gap-x-2 gap-y-1">
         <code title={e?.head_sha}>{e?.head_sha?.slice(0, 9) || '—'}</code>
         <span>{complete ? status(e.review_status) : 'unknown_incomplete'}</span>
         <span>CI · {complete ? status(e.check_status) : 'unknown_incomplete'}</span>
         {e?.changes_requested && (!complete || e.review_status !== 'changes_requested') && <strong className="text-destructive">{t('githubBlocked')}</strong>}
         {e?.stale_pending_rereview && (!complete || e.review_status !== 'stale_pending_rereview') && <strong>{t('githubStale')}</strong>}
         {!complete && <strong>{t('githubIncomplete')} · {e?.evidence_incomplete_reason || 'not_synced'}</strong>}
      </span>
   );
}

function Reviews({ rows }: { rows: PRReview[] }) {
   const { t } = useLocale();
   return rows.map((r) => (
      <p key={r.review_id}>
         {r.author || '?'} · {r.state} {r.conflicting_state} · <code>{r.commit_sha || '?'}</code> · {r.submitted_at}
         {r.is_dismissed && r.state !== 'DISMISSED' && ' · DISMISSED'}
         {r.sample_head_sha && <span> · {t('githubSampleHead')} <code>{r.sample_head_sha}</code></span>}
         {r.effective && ' · ' + t('githubEffective')}
         {r.stale && ' · ' + t('githubStale')}
      </p>
   ));
}

function Checks({ rows }: { rows: PRCheck[] }) {
   const { t } = useLocale();
   const cancellation = new Map([
      ['cancelled_not_run', t('githubCancelledNotRun')],
      ['cancelled_executed', t('githubCancelledExecuted')],
      ['cancelled_unknown', t('githubCancelledUnknown')],
   ]);
   return rows.map((c) => {
      const href = safeExternalUrl(c.details_url);
      const label = c.name || c.check_id;
      return (
         <div key={c.commit_sha + ':' + c.kind + ':' + c.check_id + ':' + c.run_attempt} className="border-l-2 border-border pl-2">
            {href ? <a className="underline" href={href} target="_blank" rel="noopener noreferrer">{label}</a> : label}
            {' · '}{c.status} {c.conclusion} {c.conflicting_state} · <b>{cancellation.get(c.result) || c.result}</b>
            <p>{[c.source_id, c.workflow_id, c.run_id, c.check_id, c.commit_sha].filter(Boolean).join(' · ')}</p>
            <p>{t('githubAttempt')} {c.run_attempt ?? '?'} · {c.is_latest == null ? '?' : t(c.is_latest ? 'githubLatest' : 'githubOlder')}</p>
            <p>{[c.started_at, c.completed_at, c.execution_evidence, c.evidence_ref].filter(Boolean).join(' · ')}</p>
         </div>
      );
   });
}

function comparisonLabel(task: PRDetail['internal'][number], head: string) {
   if (!task.accepted || !task.product_id || !task.commit || !head) return 'githubIncomparable';
   switch (task.comparison) {
      case 'aligned': return 'githubAligned';
      case 'diverged': return 'githubDiverged';
      default: return 'githubIncomparable';
   }
}

function Sources({ detail: d }: { detail: PRDetail }) {
   const { t } = useLocale();
   return (
      <div className="mt-2 grid gap-4 [overflow-wrap:anywhere] lg:grid-cols-2">
         <section className="min-w-0 space-y-2">
            <h4 className="font-semibold">GitHub · {d.evidence_synced_at || '—'}</h4>
            <code>{d.head_sha || '?'}</code>
            <p>reviewDecision · {d.review_decision || '?'} · CI · {d.rollup_state || '?'}</p>
            <h5 className="font-semibold">{t('githubReviews')}</h5>
            <Reviews rows={d.reviews ?? []} />
            {!!d.previous_reviews?.length && <>
               <h5>{t('githubPrevious')}</h5>
               <Reviews rows={d.previous_reviews} />
            </>}
            <h5 className="font-semibold">CI</h5>
            <Checks rows={d.checks ?? []} />
            <h5 className="font-semibold">{t('githubObserved')}</h5>
            {!d.history_complete && <p>{t('githubIncomplete')} · {d.history_incomplete_reason || '?'}</p>}
            <Checks rows={d.history ?? []} />
         </section>
         <section className="min-w-0 space-y-2">
            <h4 className="font-semibold">{t('githubInternal')}</h4>
            {d.internal_partial && <p>{t('githubIncomplete')}</p>}
            {!d.internal?.length && <p>{t('githubUnavailable')}</p>}
            {d.internal?.map((row) => (
               <div key={row.task_id} className="space-y-1 border-l-2 border-border pl-2">
                  <p>{row.task_id} · {row.state}{row.blocker && ' · ' + row.blocker} · {row.accepted ? t('githubAccepted') : t('githubUnconfirmed')}</p>
                  <p>{row.run_id || '—'}</p>
                  {row.publication_run_id && <p>Git · {row.publication_run_id}</p>}
                  {row.review_run_id && row.review_run_id !== row.run_id && <p>Reviewer · {row.review_run_id}</p>}
                  <p>{row.product_id || '—'}</p>
                  <p>Reviewer · {row.review_round ?? '—'} · {row.verdict || '—'}</p>
                  <p>{t('githubHost')}</p>
                  {row.host_checks?.length ? row.host_checks.map((check, i) => (
                     <p key={i}>{check.criterion} · {check.state}</p>
                  )) : '—'}
                  <p><code>{row.commit || '—'}</code></p>
                  <strong>{t(comparisonLabel(row, d.head_sha))}</strong>
               </div>
            ))}
         </section>
      </div>
   );
}

export interface EvidenceAccess {
   access: AbortSignal;
   onDenied: (error: BoardRequestError, write: boolean) => void;
   samples: Map<string, GitHubEvidence | null>;
   onRefresh: () => void;
}

export function EvidencePanel({ repo, item, data, canWrite, onRefresh, access, onDenied, samples }: EvidenceAccess & {
   repo?: string; item: GitHubItem; data?: WorkbenchData; canWrite: boolean;
}) {
   const { t } = useLocale();
   const [open, setOpen] = useState(false);
   const [detail, setDetail] = useState<PRDetail>();
   const [pending, setPending] = useState(false);
   const [failed, setFailed] = useState(false);
   const current = useRef<AbortController | null>(null);
   const key = JSON.stringify([repo, item.repo_full_name, item.number]);
   const lastSample = samples.has(key) ? samples.get(key) : item.evidence;
   const writable = canWrite && item.state === 'OPEN';

   // A fresh board may represent a new binding or a rebuilt cache even if
   // the numeric evidence version did not advance. Re-read expanded rows.
   useLayoutEffect(() => {
      setDetail(undefined);
      setFailed(false);
      setPending(false);
      if (open) void load(false);
      return () => current.current?.abort();
   }, [item, data, access, open]);

   async function load(refresh: boolean) {
      if (!repo || !data || access.aborted || (refresh && !writable)) return;
      const controller = new AbortController();
      current.current = controller;
      const abort = () => controller.abort();
      access.addEventListener('abort', abort, { once: true });
      setPending(true);
      setFailed(false);
      setDetail(undefined);
      try {
         const next = refresh
            ? await data.refreshPREvidence(repo, item.number, newIdempotencyKey(), controller.signal)
            : await data.readPREvidence(repo, item.number, controller.signal);
         if (controller.signal.aborted || access.aborted) return;
         if (next.repo_full_name !== item.repo_full_name || next.number !== item.number) throw new Error();
         // Keep a newer summary when a filter unmounts this row. Never keep
         // internal task associations outside the authorized expanded panel.
         const { internal: _, ...summary } = next;
         samples.set(key, summary);
         setDetail(next);
      } catch (error) {
         if (controller.signal.aborted || access.aborted) return;
         if (error instanceof BoardRequestError && isAccessDenied(error)) {
            onDenied(error, refresh);
            return;
         }
         setFailed(true);
      } finally {
         access.removeEventListener('abort', abort);
         if (!controller.signal.aborted) {
            current.current = null;
            setPending(false);
         } else if (refresh && !access.aborted) {
            // The server can finish publication after the browser aborts.
            samples.set(key, null);
            onRefresh();
         }
      }
   }

   return (
      <div className="mt-1 text-xs">
         <button type="button" aria-expanded={open} className="flex flex-wrap gap-2 text-left text-muted-foreground hover:text-foreground"
            onClick={() => setOpen(!open)}>
            <span className="font-semibold underline">{t('githubEvidence')}</span>
            <Summary evidence={detail ?? lastSample ?? undefined} />
         </button>
         {open && (
            <div className="mt-2 rounded-lg border bg-background p-3" aria-busy={pending}>
               {writable && data && repo && (
                  <Button variant="outline" type="button" size="xs" disabled={pending} onClick={() => void load(true)}>
                     {t('githubRefreshPR')}
                  </Button>
               )}
               {pending && <span role="status">{t('githubSyncing')}</span>}
               {(failed || !repo || !data) && <p role="alert">{t('githubUnavailable')}</p>}
               {detail && <Sources detail={detail} />}
            </div>
         )}
      </div>
   );
}
