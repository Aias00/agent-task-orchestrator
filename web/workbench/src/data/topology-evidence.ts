import { BoardRequestError, isAccessDenied, type WorkbenchData } from './board-data.ts';
import { readTaskStatus, type HostCheck, type ManifestData, type StatusData } from './task-data.ts';
import type { Card, Target } from '../model/board-model.ts';
import { bindReview, readReviewRounds } from './review-data.ts';
import { positiveInt } from '../model/worker-evidence.ts';
import { registeredProduct, type Topology, type TopologyNode } from '../model/execution-topology.ts';

// A section can be missing on an older server or hidden independently of its
// task. Only a fresh, authority-checked status can distinguish those cases.
export async function recheckTopologyAccess(data: WorkbenchData, target: Target, signal: AbortSignal, denial: BoardRequestError) {
   try {
      return await readTaskStatus(data, target, signal);
   } catch (error) {
      signal.throwIfAborted();
      throw isAccessDenied(error) ? error : denial;
   }
}

export async function readTopologyEvidence(data: WorkbenchData, root: Target, node: TopologyNode, graph: Topology, signal: AbortSignal) {
   const member = node.member;
   if (!member?.run_id || !Number.isSafeInteger(member.generation)) return;
   const target = { task_source: root.task_source, root_task_id: root.task_id, task_id: node.id };
   const initial = await readTaskStatus(data, target, signal);
   const registered = registeredProduct(member);
   const candidate = initial.status.product?.product_id;
   const bound = ({ status, run }: typeof initial) =>
      run === member.run_id && status.generation === member.generation &&
         status.role === (node.kind === 'child' ? 'child' : 'final_acceptance') &&
         (!status.child_key || status.child_key === member.child_key) &&
         [status.active_run, status.execution].every(row => !row || row.run_id === run) &&
         (!status.product || status.product.run_id === run && (!registered || status.product.product_id === registered)) &&
         status.product?.product_id === candidate;
   if (!bound(initial)) return;
   let recheck: Promise<typeof initial> | undefined;
   const restricted = new Set<'manifest' | 'checks' | 'review'>();
   async function readSection<T>(section: 'manifest' | 'checks' | 'review', request: Promise<T>) {
      try {
         return await request;
      } catch (error) {
         signal.throwIfAborted();
         if (!isAccessDenied(error)) {
            if (error instanceof BoardRequestError || section === 'review') return;
            throw error;
         }
         if (error.status === 401) throw error;
         restricted.add(section);
         recheck = recheckTopologyAccess(data, target, signal, error);
         await recheck;
      }
   }
   const incoming = [...graph.edges, ...graph.plans].filter(edge => edge.to === node.id);
   const product = registered || candidate;
   const matchesCheck = (check?: HostCheck): check is HostCheck => Boolean(check?.check_id &&
      check.task_id === node.id && check.run_id === member.run_id && check.generation === member.generation &&
      product && check.product_id === product &&
      (!check.result || positiveInt(check.result.event_id) && typeof check.result.passed === 'boolean'));
   const run = member.run_id;
   const card: Card = { ...target, title: node.name, kind: node.kind, display_phase: 'unknown',
      generation: member.generation, run_id: run, product_id: product };
   const selectedReview = (status: StatusData) => {
      const summary = bindReview(card, run, status).summary;
      return product && summary?.product_id === product && summary.run_id === run ? summary : undefined;
   };
   const initialReview = selectedReview(initial.status);
   const [manifest, currentCheck, rounds] = await Promise.all([
      incoming.length ? readSection('manifest', data.readTaskData<ManifestData>(target, '/evidence', { section: 'manifest' }, signal)) : undefined,
      !matchesCheck(initial.status.host_check_progress?.current) ? readSection('checks', data.readTaskData<HostCheck>(target, '/evidence', { section: 'checks' }, signal)) : undefined,
      initialReview ? readSection('review', readReviewRounds(data, target, initialReview, signal)) : undefined,
   ]);
   if (rounds?.recheckRun) recheck = readTaskStatus(data, target, signal);
   const confirmed = recheck ? await recheck : initial;
   signal.throwIfAborted();
   if (!bound(confirmed)) return;
   const { status } = confirmed;
   const review = selectedReview(status);
   const position = review?.current === false ? 'historical'
      : review && initialReview && JSON.stringify(review) === JSON.stringify(initialReview) ? rounds?.position : undefined;
   const inputs = inputBindings(manifest, run, member.generation, incoming, graph);
   const checks = checkFacts(status, member.display_phase, currentCheck, matchesCheck);
   const env = status.execution_evidence && status.execution_evidence.run_id === run && status.execution_evidence.execution_environment;
   const declaredWorker = env && env.version === 1 && env.run_id === run && env.declared?.agent;
   const observation = status.watchdog?.observation;
   const worker = observation?.worker_activity;
   const attempt = status.active_run?.attempt;
   return { at: status.updated_at, stage: status.stage?.stage_id, turn: status.stage?.turn, attempt,
      elapsed: status.execution?.elapsed_seconds ?? status.stage?.elapsed_seconds,
      stageDuration: status.execution?.elapsed_seconds == null && status.stage?.elapsed_seconds != null,
      candidate: !registered && candidate, ...inputs, ...checks, node: status.execution_node_id, declaredWorker, restricted,
      worker: worker && worker.run_id === run && (!attempt || !worker.attempt || worker.attempt === attempt) ? observation : undefined,
      review, reviewPosition: position };
}

function inputBindings(manifest: ManifestData | undefined, run: string, generation: number,
   incoming: { from: string }[], graph: Topology) {
   const pins: string[] = [], ambiguous: string[] = [];
   const manifestBound = Boolean(manifest && manifest.run_id === run && manifest.generation === generation && manifest.manifest);
   const upstream = new Set(incoming.map(edge => edge.from));
   for (const peer of graph.children) {
      if (!manifestBound || !upstream.has(peer.id)) continue;
      const row = peer.member!;
      const entries = manifest?.manifest?.dependencies?.filter(pin => pin.node === row.child_key || pin.task_id === peer.id) ?? [];
      if (!entries.length) continue;
      const [pin] = entries;
      if (entries.length === 1 && registeredProduct(row) && pin.task_id === peer.id && pin.node === row.child_key &&
         pin.generation === row.generation && pin.run_id === row.run_id && pin.product_id === row.product_id &&
         (!row.commit || !pin.commit || pin.commit === row.commit)) pins.push(peer.id);
      else ambiguous.push(peer.id);
   }
   return { manifestBound, pins, ambiguous };
}

function checkFacts(status: StatusData, phase: string | undefined, independent: HostCheck | undefined,
   matches: (check?: HostCheck) => check is HostCheck) {
   const verifying = status.stage?.stage_id === 'verify' || !status.stage?.stage_id && phase === 'verifying';
   const turn = status.stage?.turn;
   const progress = status.host_check_progress;
   const settled = progress?.last_settled;
   const candidates = [progress?.current, independent, settled].filter(matches);
   const sameSettled = (row: HostCheck) => settled && row.check_id === settled.check_id && row.attempt === settled.attempt;
   const current = candidates.find(row => verifying ? positiveInt(turn) && row.attempt === turn : !sameSettled(row));
   const prior = candidates.find(row => row.result && (verifying
      ? positiveInt(row.attempt) && (!positiveInt(turn) || row.attempt < turn)
      : sameSettled(row)));
   const check = current || prior;
   const checkSource = check && (check === independent ? 'evidence / checks' : 'status / host_check_progress');
   return { check, checkSource, previous: Boolean(prior && !current), priorCheck: current && prior };
}
