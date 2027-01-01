import { useEffect, useState } from 'react';
import { isAccessDenied, type WorkbenchData } from '@/data/board-data';
import type { MessageKey } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import {
   diagnosticSources as sources,
   diagnosticStates as states,
   evaluateDiagnosticFact,
   evidenceInt,
   evidenceLabel,
   evidenceTime,
   workerVersion,
   type DiagnosticFact,
   type NodeInventory,
   type WorkerDiagnostic,
} from '@/model/worker-evidence';

const protocols: Record<string, MessageKey> = {
   'codex/batch': 'codexBatch', 'codex/app_server': 'codexAppServer', 'claude/batch': 'claudeBatch',
   'cursor/batch': 'cursorBatch', 'pi/batch': 'piBatch', 'dsh/headless_ndjson': 'dshHeadless',
};
const reasons: Record<string, MessageKey> = {
   identity_and_protocol_match: 'selectionMatch', preflight_not_checked: 'workerNotChecked', executable_unavailable: 'selectionMissing',
   access_denied: 'workerEvidenceDenied', standalone_component: 'selectionComponent', identity_mismatch: 'selectionIdentity',
   protocol_mismatch: 'selectionProtocol', probe_failed: 'selectionProbeFailed', probe_timeout: 'selectionProbeTimeout',
   probe_stopped: 'selectionProbeStopped', cleanup_blocked: 'selectionCleanup', probe_budget: 'selectionBudget',
   configuration_missing: 'selectionConfigMissing', configuration_invalid: 'selectionConfigInvalid',
};
const receiptKinds: Record<string, MessageKey> = {
   worker: 'workerProtocolEvidence', cli_login: 'workerLogin', model: 'workerModel', quota: 'workerQuota',
};
const modes: Record<string, MessageKey> = { 'read-only': 'readOnly', 'workspace-write': 'workerWorkspaceWrite' };

function factState(fact?: DiagnosticFact, stale = false): MessageKey {
   return evaluateDiagnosticFact(fact, { stale }).stateKey;
}

function Fact({ name, fact, stale }: { name: MessageKey; fact?: DiagnosticFact; stale: boolean }) {
   const { t, formatTime } = useLocale();
   const { stateKey: state, nextStepKey: step } = evaluateDiagnosticFact(fact, { stale });
   const source = evidenceLabel(sources, fact?.source);
   const at = evidenceTime(fact?.observed_at);
   const expiry = evidenceTime(fact?.expires_at);
   return <div className="space-y-0.5">
      <dt className="font-medium">{t(name)}</dt>
      <dd>{t(state)}{source && ' · ' + t(source)}{at && ' · ' + formatTime(at)}</dd>
      {expiry && <dd className="text-muted-foreground">{t('workerEvidenceExpiry', { at: formatTime(expiry) })}</dd>}
      {step && <dd>{t(step)}</dd>}
   </div>;
}

function WorkerRow({ row, name, stale }: { row: WorkerDiagnostic; name: MessageKey; stale: boolean }) {
   const { t } = useLocale();
   const selected = workerVersion(row.selected_version);
   const measured = workerVersion(row.measured_version);
   const versionSource = evidenceLabel(sources, row.selected_version_source);
   const reason = evidenceLabel(reasons, row.selection_reason);
   const versions = [
      ['workerMeasuredVersion', measured], ['workerRequiredVersion', workerVersion(row.required_version)],
      ['workerMinimumVersion', workerVersion(row.minimum_version)], ['workerNodeVersion', workerVersion(row.measured_node_version)],
      ['workerMinimumNode', workerVersion(row.minimum_node_version)],
   ] as const;
   return <details className="border-t pt-2">
      <summary className="cursor-pointer font-medium focus-visible:outline-2 focus-visible:outline-ring">
         {t(name)} · {t(evidenceLabel(states, row.selection) ?? 'unknown')}{selected && ' · ' + selected}
         {factState(row.preflight, stale) === 'workerExpired' && ' · ' + t('workerExpired')}
      </summary>
      <div className="space-y-2 pt-2">
         <p>{[row.declared === true && t('workerDeclared'), row.pinned === true && t('workerPin'),
            reason && t(reason)].filter(Boolean).join(' · ')}</p>
         <dl className="grid gap-2 sm:grid-cols-2">
            <div><dt className="font-medium">{t('workerSelectedVersion')}</dt>
               <dd>{selected ?? t('unknown')}{selected && versionSource && ' · ' + t(versionSource)}</dd></div>
            {versions.map(([key, value]) => value && <div key={key}><dt className="font-medium">{t(key)}</dt><dd>{value}</dd></div>)}
            <Fact name="workerInstallation" fact={row.installation} stale={stale} />
            <Fact name="sourcePreflight" fact={row.preflight} stale={stale} />
            <Fact name="workerLogin" fact={row.cli_login} stale={stale} />
            <Fact name="workerModel" fact={row.model} stale={stale} />
            <Fact name="workerQuota" fact={row.quota} stale={stale} />
            {row.sandbox?.slice(0, 2).map(({ mode, fact }, index) => {
               const key = evidenceLabel(modes, mode);
               return key && <Fact key={index} name={key} fact={fact} stale={stale} />;
            })}
         </dl>
         {!!row.candidates?.length && <>
            <h4 className="font-medium">{t('workerCandidates')}</h4>
            <ol className="list-inside list-decimal space-y-1">
               {row.candidates.slice(0, 16).map((candidate, index) => {
                  const source = evidenceLabel(sources, candidate.source);
                  return source && <li key={index}>{[t(source), t(evidenceLabel(states, candidate.state) ?? 'unknown'),
                     workerVersion(candidate.layout_version), t(evidenceLabel(reasons, candidate.reason) ?? 'unknown')].filter(Boolean).join(' · ')}</li>;
               })}
            </ol>
         </>}
         {row.candidates_truncated === true && <p>{t('workerCandidateLimit')}</p>}
      </div>
   </details>;
}

export function WorkerEnvironment({ data, node, repo, source: explicitSource, cluster = true, refreshVersion, snapshotSequence, taskRun, placement }: {
   data: WorkbenchData; node: string; repo: string; source?: string; cluster?: boolean; refreshVersion: number; snapshotSequence?: number; taskRun?: { task: string; run: string };
   placement?: NodeInventory;
}) {
   const { t, formatTime } = useLocale();
   const [open, setOpen] = useState(false);
   const [response, setResponse] = useState<{
      data: WorkbenchData; request: string; inventory?: NodeInventory; error?: MessageKey;
   }>();
   const selected = node.trim();
   // Recheck visibility before showing another node's evidence. The board
   // snapshot can stay the same while the operator's node grants change.
   const source = explicitSource || (selected.includes(':') ? selected.split(':', 1)[0] : undefined);
   const request = JSON.stringify([selected, source, refreshVersion, snapshotSequence, taskRun?.task, taskRun?.run]);
   const needsInventory = cluster && Boolean(selected) && !placement;
   useEffect(() => {
      if (!needsInventory) return;
      const controller = new AbortController();
      const timer = setTimeout(() => {
         void data.readWorkerNodes(controller.signal, source).then((inventory) => {
            if (!controller.signal.aborted) setResponse({ data, request, inventory });
         }, (error) => {
            if (!controller.signal.aborted) setResponse({ data, request,
               error: isAccessDenied(error) ? 'workerEvidenceDenied' : 'workerEnvironmentMissing' });
         });
      }, 200);
      return () => {
         clearTimeout(timer);
         controller.abort();
      };
   }, [data, needsInventory, request, source]);
   const current = placement ? { inventory: placement, error: undefined }
      : response?.data === data && response.request === request ? response : undefined;
   const qualifiedSelected = source && !selected.includes(':') ? `${source}:${selected}` : selected;
   const record = current?.inventory?.nodes?.find(({ node_id, node_ref }) =>
      (node_ref ?? node_id) === selected || (node_ref ?? node_id) === qualifiedSelected || node_id === selected);
   const stale = record?.current === false;
   const heartbeat = evidenceTime(record?.heartbeat_at);
   const incomplete = Boolean(taskRun && record && (record.current == null || !heartbeat));
   const diagnostics = incomplete ? undefined : record?.worker_diagnostics;
   const at = heartbeat ?? evidenceTime(record?.observed_at);
   const repoAccess = diagnostics?.repositories?.slice(0, 64).find(({ alias }) => alias === repo.trim())?.access;
   const receipts = diagnostics?.run_receipts?.filter(row => !taskRun || row.task_id === taskRun.task && row.run_id === taskRun.run);
   const rows = diagnostics?.workers?.slice(0, 6) ?? [];
   const note = !cluster ? 'workerLocalInventoryMissing' : !selected ? 'workerChooseNode'
      : !open ? undefined : !current ? 'workerEvidenceLoading' : current.error ?? (!diagnostics ? 'workerEnvironmentMissing' : undefined);
   const summary = [t('workerEnvironment'), record && t(stale ? 'workerNodeStale' : incomplete ? 'unknown' : record.ready === true ? 'workerNodeReady'
      : record.ready === false ? 'workerNodeNotReady' : 'unknown'), at && formatTime(at)].filter(Boolean).join(' · ');

   return <details open={open} onToggle={(event) => setOpen(event.currentTarget.open)} className="min-w-0 rounded border p-2 text-xs [overflow-wrap:anywhere]">
      <summary className="cursor-pointer font-medium focus-visible:outline-2 focus-visible:outline-ring">{summary}</summary>
      <div className="space-y-2 pt-2">
         {record && <p>{t(heartbeat ? 'workerNodeSnapshot' : 'workerNodeObservation')}{at && ' · ' + formatTime(at)}</p>}
         {note && <p role="status">{t(note)}</p>}
         {diagnostics && <>
            <dl className="grid gap-2 sm:grid-cols-2">
               {(repo.trim() || taskRun) && <Fact name="workerRepoAccess" fact={repoAccess} stale={stale} />}
               <Fact name="workerStorageAccess" fact={diagnostics.worktree_storage} stale={stale} />
            </dl>
            {rows.map((row, index) => {
               const name = evidenceLabel(protocols, row.provider + '/' + row.protocol);
               return name && <WorkerRow key={index} name={name} row={row} stale={stale} />;
            })}
            {!!receipts?.length && <details className="border-t pt-2">
               <summary className="cursor-pointer font-medium focus-visible:outline-2 focus-visible:outline-ring">{t('workerRecentReceipts')}</summary>
               <ul className="divide-y">
                  {receipts.slice(0, 64).map((receipt, index) => {
                     const protocol = evidenceLabel(protocols, receipt.provider + '/' + receipt.protocol);
                     const kind = evidenceLabel(receiptKinds, receipt.kind);
                     const event = evidenceInt(receipt.event_id);
                     if (!protocol || !kind || !event || !/^run-[a-f0-9]{32}$/.test(receipt.run_id ?? '')) return null;
                     const version = workerVersion(receipt.measured_version);
                     return <li key={index} className="py-2">
                        <p>{t(protocol)} · {receipt.run_id} · Trace #{event}{version && ' · ' + version}</p>
                        <dl><Fact name={kind} fact={receipt.fact} stale={stale || record?.ready === false} /></dl>
                     </li>;
                  })}
               </ul>
            </details>}
         </>}
      </div>
   </details>;
}
