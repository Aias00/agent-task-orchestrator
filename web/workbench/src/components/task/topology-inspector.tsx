import { useEffect, useState } from 'react';
import { boardAccessAffected, watchBoardAccess, invalidateBoardAccess, isAccessDenied, type WorkbenchData } from '@/data/board-data';
import { readTopologyEvidence } from '@/data/topology-evidence';
import { localizedLabel } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import { executionNextStep, executionStatus, topologyActivityLabels, topologyProductLabels } from '@/model/execution-labels';
import { evidenceKey, memberPhase, registeredProduct, type Topology, type TopologyNode } from '@/model/execution-topology';
import { phaseInfo, type Target } from '@/model/board-model';
import { WorkerActivitySummary } from './worker-activity';
import { PlannedHandoffs } from './preflight';
import { HandoffEvidence } from './parent-delivery';

const dependencyGaps = { waiting_parent_checkpoint_registration: 'waitingParentRegistration',
   input_pending: 'handoffInputGap',
   upstream_unknown: 'topologyIncomplete', upstream_not_passed: 'topologyUpstreamPending' } as const;

export default function TopologyInspector({ data, root, graph, node, linkFor, versions }: {
   versions: Map<string, number>;
   data: WorkbenchData; root: Target; graph: Topology; node: TopologyNode; linkFor: (target: Target) => string;
}) {
   const { t, formatTime, formatNumber, formatList } = useLocale();
   const [read, setRead] = useState<{ node: TopologyNode; evidence: Awaited<ReturnType<typeof readTopologyEvidence>> }>();
   const result = read?.node === node ? read.evidence : undefined;
   useEffect(() => {
      const controller = new AbortController();
      const unsubscribe = watchBoardAccess(data, (_, owner) => {
         if (boardAccessAffected(data, root.task_source, owner)) controller.abort();
      });
      readTopologyEvidence(data, root, node, graph, controller.signal).then(value => {
         if (controller.signal.aborted) return;
         const key = evidenceKey(node);
         const at = typeof value?.at === 'number' ? value.at * 1000 : Date.parse(value?.at || '');
         const last = versions.get(key);
         if (last !== undefined && !(at >= last)) {
            setRead({ node, evidence: undefined });
            return;
         }
         if (Number.isFinite(at)) versions.set(key, at);
         setRead({ node, evidence: value });
      }, error => {
         if (controller.signal.aborted) return;
         if (isAccessDenied(error)) invalidateBoardAccess(data, error, root.task_source);
         else setRead({ node, evidence: undefined });
      });
      return () => { controller.abort(); unsubscribe(); };
   }, [data, root, node, graph, versions]);
   const { member, card } = node;
   const unknown = t('unknown');
   const target = { task_source: root.task_source, root_task_id: root.task_id, task_id: node.id, run_id: member?.run_id };
   const check = result?.check, review = result?.review;
   const product = registeredProduct(member);
   const name = (id: string) => graph.nodes.find(n => n.id === id)?.name;
   const waiting = member?.waiting_for?.map(w => w.task_id && name(w.task_id) || unknown);
   const row = (label: string, value?: string | number | false | null) =>
      <div className="min-w-0"><dt className="text-muted-foreground">{label}</dt><dd className="break-all">{value ?? unknown}</dd></div>;
   const edges = graph.edges.filter(edge => edge.from === node.id || edge.to === node.id);
   const plans = graph.plans.filter(plan => plan.from === node.id || plan.to === node.id);
   const planned = node.kind === 'final' && !member?.run_id;
   const stage = result?.stage || memberPhase(member);
   const stageLabel = phaseInfo(stage);
   const reviewLabel = !review || result.reviewPosition === 'current' ? 'independentReview'
      : result.reviewPosition === 'historical' ? 'topologyRecordedReview' : 'topologyUnconfirmedReview';
   const stageName = stageLabel[0] !== 'unknown' || stage === 'unknown' ? t(stageLabel[1]) : executionStatus(stage, t);
   const binding = (from: string) => {
      if (!result || result.restricted.has('manifest')) return;
      if (result.pins.includes(from)) return t('transferPinned', { product: registeredProduct(graph.children.find(child => child.id === from)?.member) });
      if (result.ambiguous.includes(from)) return t('topologyBindingGap');
      return t(result.manifestBound ? 'topologyNoPin' : 'manifestUnavailable');
   };
   return <section className="space-y-3 rounded border bg-container/40 p-3 text-xs" aria-label={t('runEvidence')} aria-busy={read?.node !== node}>
      <div className="flex flex-wrap items-baseline justify-between gap-2">
         <h4 className="break-all text-sm font-semibold">{node.name}</h4>
         {member && <a className="underline" href={linkFor(target)}>{t('viewTask')} ↗</a>}
      </div>
      {member && <>
         <p className="break-words">{planned ? t('topologyNoFinal') : t(phaseInfo(memberPhase(member))[1])}{member.reason && ' · ' + member.reason}
            {member.next_step && ' · ' + executionNextStep(member.next_step, t)}</p>
         {!!waiting?.length && <p>{t('topologyWaiting', { names: formatList(waiting) })}</p>}
         <dl className="grid grid-cols-2 gap-x-4 gap-y-2 sm:grid-cols-3">
            {!planned && row(t('rawStatus'), executionStatus(member.status, t))}
            {row(t('run'), member.run_id)}{row(t('generation'), member.generation)}
            {row(t('assignedNode'), result?.node || card?.node)}
            {node.kind === 'child' && row(t('topologyWorker'), result?.declaredWorker || unknown)}
            {row(t('topologyProductState'), member.product_state && localizedLabel(topologyProductLabels, member.product_state, t))}{row(t('product'), product)}
            {result?.candidate && row(t('topologyCandidate'), result.candidate)}
            {member.recheck_at && row(t('topologyRecheck'), formatTime(member.recheck_at))}
            {row(t('executionPhase'), planned ? t('topologyNoFinal') : stageName)}
            {row(t(result?.stageDuration ? 'topologyStageTime' : 'topologySettledTime'), typeof result?.elapsed === 'number' && result.elapsed >= 0 ? formatNumber(result.elapsed) + ' s' : unknown)}
            {row(t('topologyAttempt'), result?.attempt)}
            {result?.turn != null && row(t('topologyStageTurn'), result.turn)}
            {row(t(result?.previous ? 'topologyRecordedCheck' : 'hostChecks'), check && [check.result ? t(check.result.passed ? 'checksPassed' : 'checksFailed') : executionStatus(check.state, t), check.check_id, check.result && '#' + check.result.event_id, check.attempt && t('topologyCheckAttempt', { attempt: check.attempt }), result?.checkSource].filter(Boolean).join(' · '))}
            {result?.priorCheck && row(t('topologyRecordedCheck'), [result.priorCheck.check_id,
               '#' + result.priorCheck.attempt, t(result.priorCheck.result?.passed ? 'checksPassed' : 'checksFailed')].join(' · '))}
            {row(t(reviewLabel), review ? [review.verdict || unknown, t('topologyReviewRound', { round: review.round })].join(' · ') : unknown)}
         </dl>
         {result?.restricted.has('review') && <p>{t('topologyReviewRestricted')}</p>}
         {result?.restricted.has('checks') && <p>{t('topologyChecksRestricted')}</p>}
         {result?.restricted.has('manifest') && <p>{t('topologyManifestRestricted')}</p>}
         {card && <p className="text-muted-foreground">{t('topologyBoard')} · {formatTime(card.last_observed_at || card.updated_at)}
            {member.run_id && card.activity && ' · ' + localizedLabel(topologyActivityLabels, card.activity, t)}</p>}
         {card?.deliverables?.length ? <p>{t('declaredOutputs', { outputs: formatList(card.deliverables) })}</p> : null}
         {!card && <p>{t('topologyBoardUnavailable')}</p>}
         {member.registration_gap && <p>{localizedLabel(dependencyGaps, member.registration_gap, t)}</p>}
         {!!member.handoff && !result?.restricted.has('manifest') && !result?.restricted.has('checks') &&
            <HandoffEvidence member={member} />}
         {member.run_id && <>
            <a className="underline" href={data.taskReadHref(target, '', {})}>{t('deliveryStatusWorktree')}</a>
            {result && ' · ' + formatTime(result.at)}
            {node.kind === 'child' && <WorkerActivitySummary observation={result?.worker} />}
         </>}
      </>}
      {!member && <p>{t('topologyNoFinal')}</p>}
      <h5 className="font-medium">{t('topologyRelations')}</h5>
      {node.incomplete && <p>{t('topologyIncomplete')}</p>}
      <ul className="space-y-1">
         {edges.map(edge => <li className="break-words" key={JSON.stringify([edge.from, edge.to])}>
            {name(edge.from)} → {name(edge.to)} · {edge.kind === 'integration'
               ? t(edge.registered ? 'topologyRegistered' : 'topologyIntegration')
               : t(edge.satisfied == null ? 'unknown' : edge.satisfied ? 'topologySatisfied' : 'topologyOutstanding')}
            {edge.gap && ' · ' + localizedLabel(dependencyGaps, edge.gap, t)}
            {!!edge.deliverables?.length && ' · ' + t(edge.kind === 'integration' ? 'declaredOutputs' : 'topologyRequested', { outputs: formatList(edge.deliverables) })}
            {edge.to === node.id && binding(edge.from) && ' · ' + binding(edge.from)}
         </li>)}
      </ul>
      {plans.length > 0 && <>
         <h5 className="font-medium">{t('topologyPlan')}</h5>
         <PlannedHandoffs rows={plans.map(plan => plan.handoff)} />
         {plans.filter(plan => plan.to === node.id && !edges.some(edge => edge.from === plan.from && edge.to === node.id))
            .map(plan => <p key={JSON.stringify([plan.from, plan.handoff.deliverable])}>{name(plan.from)} → {node.name} · {binding(plan.from) || unknown}</p>)}
      </>}
   </section>;
}
