import type { CheckpointMember, DependencyEdge, ParentOverview } from '../data/task-data.ts';
import type { PlannedHandoff } from '../data/insights-data.ts';
import type { Card, Target } from './board-model.ts';

export interface TopologyNode {
   id: string;
   name: string;
   kind: 'child' | 'final';
   member?: CheckpointMember;
   card?: Card;
   incomplete: boolean;
}

export interface TopologyEdge {
   from: string;
   to: string;
   kind: 'dependency' | 'integration';
   satisfied?: boolean;
   gap?: string;
   deliverables?: string[];
   registered?: boolean;
}

export function registeredProduct(member?: CheckpointMember) {
   return member?.run_id && Number.isSafeInteger(member.generation) ? member.product_id : undefined;
}

// The owning graph is keyed by source and parent. Retire version markers when
// the checkpoint removes or replaces a binding.
export function evidenceKey(node: TopologyNode) {
   return JSON.stringify([node.id, node.member?.run_id, node.member?.generation, node.member?.product_id]);
}

export function memberPhase(member?: CheckpointMember) {
   if (!member || member.status === 'passed' && !registeredProduct(member)) return 'unknown';
   return member.display_phase || (member.category === 'waiting_dependencies' ? 'waiting_dependency' : member.status);
}

// Board cards can enrich a visible checkpoint member, but cannot grant membership.
function matchesCard(card: Card, member: CheckpointMember, root: Target, kind: TopologyNode['kind']) {
   return card.task_id === member.task_id && card.root_task_id === root.task_id &&
      card.task_source === root.task_source && card.kind === kind && !card.missing_sources?.length &&
      (card.run_id || undefined) === (member.run_id || undefined) && Number.isSafeInteger(member.generation) && card.generation === member.generation &&
      (card.product_id || undefined) === (member.product_id || undefined) && card.raw_status === member.status &&
      (!card.child_key || !member.child_key || card.child_key === member.child_key);
}

export function buildTopology(overview: ParentOverview, root: Target, cards: Card[]) {
   if (root.task_id !== root.root_task_id || root.task_id !== overview.task_id ||
      root.task_source !== overview.task_source || !Array.isArray(overview.children)) throw Error('Invalid parent overview');
   const nodes = new Map<string, TopologyNode>();
   const board = new Map(cards.map(card => [card.task_id, card]));
   function add(member: CheckpointMember, kind: TopologyNode['kind']) {
      const id = member.task_id;
      if (!id || id === root.task_id || nodes.has(id) || typeof member.status !== 'string') throw Error('Invalid checkpoint member');
      if (member.task_source != null && member.task_source !== root.task_source ||
         member.parent_task_id != null && member.parent_task_id !== root.task_id) throw Error('Wrong member authority');
      const card = board.get(id);
      nodes.set(id, { id, kind, name: member.child_key || id, member, incomplete: false,
         card: card && matchesCard(card, member, root, kind) ? card : undefined });
   }
   for (const member of overview.children) {
      if (member.task_id !== overview.final_acceptance?.task_id && member.child_key !== '__final__') add(member, 'child');
   }
   const children = [...nodes.values()];
   const edges = new Map<string, TopologyEdge>();
   const conflicts = new Set<string>();
   function dependency(owner: TopologyNode, peer: DependencyEdge, incoming: boolean) {
      const other = peer.task_id && nodes.get(peer.task_id);
      if (!other || other === owner) {
         owner.incomplete = true;
         return;
      }
      const from = incoming ? other.id : owner.id;
      const to = incoming ? owner.id : other.id;
      const key = JSON.stringify([from, to]);
      const previous = edges.get(key);
      if (conflicts.has(key) || (peer.child_key && peer.child_key !== other.member?.child_key) ||
         (peer.task_source != null && peer.task_source !== root.task_source) ||
         (peer.generation != null && peer.generation !== other.member?.generation) ||
         (peer.run_id && peer.run_id !== other.member?.run_id) ||
         (peer.product_id && peer.product_id !== registeredProduct(other.member)) ||
         (peer.status && peer.status !== other.member?.status) ||
         (previous?.satisfied != null && peer.satisfied != null && previous.satisfied !== peer.satisfied)) {
         conflicts.add(key);
         edges.delete(key);
         owner.incomplete = other.incomplete = true;
         return;
      }
      if (!previous || incoming) edges.set(key, { from, to, kind: 'dependency',
         satisfied: peer.satisfied, gap: peer.gap, deliverables: peer.deliverables });
   }
   for (const owner of children) {
      const index = overview.dependency_index;
      const entry = index && Object.hasOwn(index, owner.id) ? index[owner.id] : owner.member!;
      owner.incomplete ||= entry === owner.member && !entry.depends_on && !entry.depended_by;
      for (const edge of entry.depends_on ?? []) dependency(owner, edge, true);
      for (const edge of entry.depended_by ?? []) dependency(owner, edge, false);
   }
   const final = overview.final_acceptance;
   // The unbound integration stage describes the plan and has no task link.
   const finalID = final?.task_id || '__integration_plan__';
   if (final) add(final, 'final');
   else {
      if (nodes.has(finalID)) throw Error('Ambiguous integration stage');
      nodes.set(finalID, { id: finalID, kind: 'final', name: '__final__', incomplete: false });
   }
   const links: TopologyEdge[] = [...edges.values(), ...children.map(node => ({
      from: node.id, to: finalID, kind: 'integration' as const, registered: !!registeredProduct(node.member), deliverables: node.card?.deliverables,
   }))];
   const plans: { from: string; to: string; handoff: PlannedHandoff }[] = [];
   const byKey = new Map(children.map(node => [node.member?.child_key, node]));
   for (const consumer of children) {
      for (const handoff of consumer.card?.planned_handoffs ?? []) {
         const provider = byKey.get(handoff.provider_child_key);
         if (provider && handoff.consumer_child_key === consumer.member?.child_key) {
            plans.push({ from: provider.id, to: consumer.id, handoff });
         }
      }
   }
   return { nodes: [...nodes.values()], edges: links, children, plans };
}

export type Topology = ReturnType<typeof buildTopology>;
