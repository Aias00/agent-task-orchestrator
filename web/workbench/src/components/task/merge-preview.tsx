import { useLayoutEffect, useRef, useState } from 'react';
import { isAccessDenied, type WorkbenchData } from '@/data/board-data';
import { readMergePreview, type Comparison, type Preview } from '@/data/merge-preview';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { localizedLabel, type MessageKey } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import type { Card } from '@/model/board-model';

const labels: Record<string, MessageKey> = {
   auto_mergeable: 'mergeAutomatic', clean: 'mergeClean', conflict: 'mergeConflicts',
   covered: 'mergeCovered', not_previewed: 'mergePending', unavailable: 'mergeMissing',
   scope_unknown: 'mergeScopeUnknown', potential_write_overlap: 'mergeWrites', read_write_overlap: 'mergeMixed', read_only_overlap: 'mergeReads',
};

export function ScopeComparisons({ rows }: { rows?: Comparison[] }) {
   const { t } = useLocale();
   if (!rows?.length) return null;
   return <div className="space-y-1 [overflow-wrap:anywhere]">
      <h4 className="font-medium">{t('mergeScopes')}</h4>
      {rows.map(row => <div key={JSON.stringify([row.left, row.right])}>
         <p>{row.left} ↔ {row.right} · {row.status && localizedLabel(labels, row.status, t)}
            {row.read_scope_unknown && ' · ' + t('mergeReadUnknown')}</p>
         {row.overlaps?.map(hit => <p key={hit.path}>{localizedLabel(labels, hit.kind, t)}
            {hit.coarse_directory_overlap && ' · ' + t('mergeDirectory')} · <code>{JSON.stringify(hit.path)}</code></p>)}
         {!!row.omitted_overlaps && <p className="font-medium">{t('mergeOmitted', { count: row.omitted_overlaps })}</p>}
      </div>)}
   </div>;
}

function Report({ report }: { report: Preview }) {
   const { t } = useLocale();
   if (report.stale || !report.steps?.length) return <p role="status">{t(report.stale ? 'mergeStale' : 'mergeMissing')}</p>;
   return <div className="space-y-2">
      <strong>{localizedLabel(labels, report.status, t)}</strong>
      {report.mode === 'pair' && <p>{t('mergePairOnly')}</p>}
      <p>{report.previewed_at} · {report.mode} · {report.base_oid}</p>
      <p>{report.preview_fingerprint}</p>
      {report.cached && <p>{t('mergeCachedResult')}</p>}
      {report.resolution_oid && <p>{t('mergeResolution')} · {report.resolution_oid}</p>}
      {report.candidates?.map((item, i) => <p key={i}>{item.child} {item.product_id} {item.commit_oid}</p>)}
      {report.steps?.map((step, i) => <div key={i} className="border-l-2 pl-2">
         <b>{localizedLabel(labels, step.status, t)}</b> · {step.right_oid}
         {step.base_oid && <p>{t('mergeBase')} · {step.base_oid}</p>}
         {step.tree_oid && <p>{step.tree_oid}</p>}
         {step.status !== 'covered' && step.status !== 'not_previewed' && step.status !== 'unavailable' && !step.paths_complete && <p>{t('mergeIncomplete')}</p>}
         {([['mergeConflicts', step.conflict_files], ['mergeAutomatic', step.auto_mergeable_files], ['mergeShared', step.shared_files]] as const)
            .map(([key, paths]) => paths?.length ? <div key={key}><p>{t(key)} ({paths.length})</p>
               {paths.map(path => <p key={path}><code>{JSON.stringify(path)}</code></p>)}</div> : null)}
      </div>)}
   </div>;
}

type Reader = Awaited<ReturnType<typeof readMergePreview>>;
export function MergePreview({ data, card, signal, onDenied }: {
   data: WorkbenchData; card: Card; signal?: AbortSignal; onDenied: (error: unknown) => void;
}) {
   const { t } = useLocale();
   const request = useRef<AbortController | null>(null);
   const [result, setResult] = useState<Reader>();
   const [busy, setBusy] = useState(false);
   const [failed, setFailed] = useState(false);
   const [pair, setPair] = useState({ left: '', right: '', base_oid: '' });
   useLayoutEffect(() => {
      const abort = () => { request.current?.abort(); setResult(undefined); setBusy(false); };
      abort();
      signal?.addEventListener('abort', abort);
      return () => { request.current?.abort(); signal?.removeEventListener('abort', abort); };
   }, [data, card, signal]);
   async function read(args: Record<string, string>) {
      if (signal?.aborted) return;
      request.current?.abort();
      const next = new AbortController();
      request.current = next;
      setBusy(true);
      setResult(undefined);
      setFailed(false);
      try {
         const reply = await readMergePreview(data, card, args, next.signal);
         if (!next.signal.aborted) setResult(reply);
      } catch (error) {
         if (next.signal.aborted) return;
         if (isAccessDenied(error)) onDenied(error);
         else setFailed(true);
      } finally {
         if (!next.signal.aborted) setBusy(false);
      }
   }
   const fields = { left: 'mergeLeft', right: 'mergeRight', base_oid: 'mergeBase' } as const;
   const ordered = { preview_mode: 'ordered_dependencies' };
   const selectors = { preview_mode: 'pair', left: pair.left, right: pair.right, ...(pair.base_oid && { base_oid: pair.base_oid }) };
   return <details className="min-w-0 rounded border p-3 text-xs [overflow-wrap:anywhere]"
      onToggle={event => { if (!event.currentTarget.open) { request.current?.abort(); setBusy(false); setResult(undefined); } }}>
      <summary className="cursor-pointer text-sm font-medium">{t('mergePreview')}</summary>
      <div className="mt-3 space-y-3">
         {card.kind !== 'standalone' && <div className="flex flex-wrap gap-2">
            <Button type="button" size="xs" disabled={busy} onClick={() => void read({ preview_mode: 'scope' })}>{t('mergeScopes')}</Button>
            <Button type="button" size="xs" disabled={busy} onClick={() => void read(ordered)}>{t('mergePlan')}</Button>
            <Button type="button" size="xs" variant="outline" disabled={busy}
               onClick={() => void read({ ...ordered, preview_cache: 'only' })}>{t('mergeCached')}</Button>
         </div>}
         <div className="space-y-2">
            {(Object.keys(fields) as (keyof typeof fields)[]).map(key => <label key={key} className="block">
               {t(fields[key])}<Input disabled={busy} value={pair[key]} onChange={e => {
                  setPair({ ...pair, [key]: e.target.value.trim() }); setResult(undefined);
               }} /></label>)}
            <div className="flex flex-wrap gap-2">
               <Button type="button" size="xs" disabled={busy || !pair.left || !pair.right} onClick={() => void read(selectors)}>{t('mergePair')}</Button>
               <Button type="button" variant="outline" size="xs" disabled={busy || !pair.left || !pair.right}
                  onClick={() => void read({ ...selectors, preview_cache: 'only' })}>{t('mergeCached')}</Button>
            </div>
         </div>
         {busy && <span role="status">{t('workerEvidenceLoading')}</span>}
         {failed && <p role="alert">{t('evidenceUnavailable')}</p>}
         {result?.members && Object.entries(result.members).map(([key, id]) => <p key={id}>{key} · {id}</p>)}
         <ScopeComparisons rows={result?.scope_comparisons} />
         {result?.merge_preview && <Report report={result.merge_preview} />}
      </div>
   </details>;
}
