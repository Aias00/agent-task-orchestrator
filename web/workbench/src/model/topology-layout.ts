import type { Topology } from './execution-topology.ts';

export const nodeWidth = 162;
export const nodeHeight = 98;
const gapX = 18;
const gapY = 60;
const margin = 14;

interface Slot {
   width: number;
   x: number;
   y: number;
   parents: Slot[];
}

// Rank by longest dependency path. Give a long edge its own slot in each
// intervening rank, so even an edge to final acceptance cannot cross a card.
export function layoutTopology(graph: Topology) {
   const ranks = new Map(graph.nodes.map(node => [node.id, 0]));
   const pending = new Map(graph.nodes.map(node => [node.id, 0]));
   const outgoing = new Map(graph.nodes.map(node => [node.id, [] as string[]]));
   for (const { from, to } of graph.edges) {
      pending.set(to, pending.get(to)! + 1);
      outgoing.get(from)!.push(to);
   }
   const queue = graph.nodes.filter(node => !pending.get(node.id)).map(node => node.id);
   for (const id of queue) {
      for (const next of outgoing.get(id)!) {
         ranks.set(next, Math.max(ranks.get(next)!, ranks.get(id)! + 1));
         pending.set(next, pending.get(next)! - 1);
         if (!pending.get(next)) queue.push(next);
      }
   }
   if (queue.length !== graph.nodes.length) throw Error('Cyclic checkpoint dependencies');

   const layers: Slot[][] = [];
   function slot(rank: number, width: number): Slot {
      const item = { width, x: 0, y: margin + rank * (nodeHeight + gapY), parents: [] };
      (layers[rank] ??= []).push(item);
      return item;
   }
   const positions = new Map(graph.nodes.map(node => [node.id, slot(ranks.get(node.id)!, nodeWidth)]));
   const routes = graph.edges.map(edge => {
      const stops = [positions.get(edge.from)!];
      for (let r = ranks.get(edge.from)! + 1; r < ranks.get(edge.to)!; r++) stops.push(slot(r, 8));
      stops.push(positions.get(edge.to)!);
      for (let i = 1; i < stops.length; i++) stops[i].parents.push(stops[i - 1]);
      return { edge, stops };
   });
   const widths = layers.map(layer => layer.reduce((w, s) => w + s.width + gapX, -gapX));
   const width = Math.max(...widths) + margin * 2;
   const center = (item: Slot) => item.x + item.width / 2;
   const order = (item: Slot) => item.parents.reduce((v, s) => v + center(s), 0) / (item.parents.length || 1);
   layers.forEach((layer, index) => {
      let x = (width - widths[index]) / 2;
      layer.sort((a, b) => order(a) - order(b)).forEach(item => {
         item.x = x;
         x += item.width + gapX;
      });
   });
   // Fan out the destination ports so each incoming arrow remains visible.
   const paths = routes.map(({ edge, stops }) => {
      let prev = stops[0], x = center(prev), y = prev.y + nodeHeight;
      let d = 'M ' + x + ' ' + y;
      for (const next of stops.slice(1)) {
         const port = (next.parents.indexOf(prev) + 1) / (next.parents.length + 1);
         const nx = next.x + next.width * port;
         const mid = (next.y + y) / 2;
         d += ` C ${x} ${mid}, ${nx} ${mid}, ${nx} ${next.y}`;
         x = nx;
         y = next.y + nodeHeight;
         if (next !== stops.at(-1)) d += ` L ${x} ${y}`;
         prev = next;
      }
      return { edge, d };
   });
   return { positions, paths, width, height: layers.length * (nodeHeight + gapY) - gapY + 2 * margin };
}
