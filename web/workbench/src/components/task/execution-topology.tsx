import { useEffect, useLayoutEffect, useRef, useState } from 'react';
import { boardAccessAffected, invalidateBoardAccess, isAccessDenied, watchBoardAccess, type WorkbenchData } from '@/data/board-data';
import { recheckTopologyAccess } from '@/data/topology-evidence';
import type { ParentOverview, TaskDetail } from '@/data/task-data';
import { useLocale } from '@/i18n/locale-provider';
import { phaseInfo, type Target } from '@/model/board-model';
import { buildTopology, evidenceKey, memberPhase, registeredProduct, type TopologyNode } from '@/model/execution-topology';
import { layoutTopology, nodeWidth, nodeHeight } from '@/model/topology-layout';
import { localizedLabel } from '@/i18n/locale';
import { executionStatus, topologyActivityLabels, topologyProductLabels } from '@/model/execution-labels';
import { Button } from '@/components/ui/button';
import { Sheet, SheetContent, SheetTitle, SheetTrigger } from '@/components/ui/sheet';
import { PhaseBadge } from '../board/issue-grid';
import TopologyInspector from './topology-inspector';

interface TopologyProps {
   data: WorkbenchData; detail?: TaskDetail; root: Target; linkFor: (target: Target) => string;
}
function readGraph(overview: ParentOverview, root: Target, detail: TaskDetail) {
   const graph = buildTopology(overview, root, detail.parentLane?.cards ?? []);
   return { overview, graph, layout: layoutTopology(graph) };
}

interface ViewportPosition {
   zoom?: number; left: number; top: number; focus?: string;
}
function Graph({ page, selected, select, position }: {
   position: ViewportPosition;
   page: ReturnType<typeof readGraph>; selected?: TopologyNode; select: (id: string) => void;
}) {
   const { t } = useLocale();
   const { layout, graph } = page;
   const viewport = useRef<HTMLDivElement>(null);
   const pan = useRef<{ x: number; y: number; left: number; top: number }>(null);
   const [fit, setFit] = useState(1);
   const [zoom, setZoom] = useState(position.zoom);
   useLayoutEffect(() => {
      const el = viewport.current!;
      el.scrollTo(position.left, position.top);
      if (position.focus && (document.activeElement === document.body || document.activeElement?.getAttribute('role') === 'dialog')) {
         el.querySelector<HTMLElement>('[data-node="' + CSS.escape(position.focus) + '"]')?.focus({ preventScroll: true });
      }
      return () => {
         position.left = el.scrollLeft;
         position.top = el.scrollTop;
         position.focus = el.contains(document.activeElement) ? (document.activeElement as HTMLElement)?.dataset.node : undefined;
      };
   }, [position]);
   function changeZoom(value?: number) {
      position.zoom = value;
      setZoom(value);
   }
   useLayoutEffect(() => {
      const view = viewport.current!;
      const resize = () => setFit(Math.min(1, view.clientWidth / layout.width, 440 / layout.height));
      resize();
      const observer = new ResizeObserver(resize);
      observer.observe(view);
      return () => observer.disconnect();
   }, [layout]);
   const scale = zoom ?? fit;
   const related = new Set([selected?.id]);
   for (const { from, to } of graph.edges) {
      if (from === selected?.id) related.add(to);
      if (to === selected?.id) related.add(from);
   }
   const stroke = { dependency: 'var(--foreground)', integration: 'var(--muted-foreground)', registered: 'var(--color-emerald-600)' };
   const legend = [['dependency', 'topologyDependency'], ['integration', 'topologyIntegration'], ['registered', 'topologyRegistered']] as const;
   return <>
      <div className="flex flex-wrap items-center justify-between gap-2">
         <div className="flex flex-wrap gap-x-3 gap-y-1 text-xs">{legend.map(([kind, label]) =>
            <span className="inline-flex items-center gap-1" key={kind}><i className="w-4 border-t-2" style={{
               borderColor: stroke[kind], borderStyle: kind === 'integration' ? 'dashed' : 'solid' }} />{t(label)}</span>)}</div>
         <div className="flex gap-1">
            <Button type="button" variant="outline" size="xs" aria-label={t('topologyZoomOut')} onClick={() => changeZoom(Math.max(Math.min(.2, fit), scale / 1.3))}>−</Button>
            <Button type="button" variant="outline" size="xs" aria-label={t('topologyFit')} onClick={() => { changeZoom(undefined); viewport.current?.scrollTo(0, 0); }}>{t('topologyFit')}</Button>
            <Button type="button" variant="outline" size="xs" aria-label={t('topologyZoomIn')} onClick={() => changeZoom(Math.min(3, Math.max(.5, scale * 1.3)))}>+</Button>
         </div>
      </div>
      <div ref={viewport} role="region" aria-label={t('topologyViewport')} tabIndex={0}
         className="max-h-[440px] overflow-auto overscroll-contain rounded border bg-muted/30 focus-visible:outline-ring"
         onKeyDown={event => {
            if (event.target !== event.currentTarget) return;
            const moves: Record<string, number[]> = { ArrowLeft: [-64, 0], ArrowRight: [64, 0], ArrowUp: [0, -64], ArrowDown: [0, 64] };
            if (moves[event.key]) { event.preventDefault(); event.currentTarget.scrollBy(moves[event.key][0], moves[event.key][1]); }
         }}
         onPointerDown={event => {
            if (event.pointerType !== 'mouse' || event.button || (event.target as Element).closest('button')) return;
            const el = event.currentTarget;
            pan.current = { x: event.clientX, y: event.clientY, left: el.scrollLeft, top: el.scrollTop };
            el.setPointerCapture(event.pointerId);
         }}
         onPointerMove={event => {
            const start = pan.current;
            if (start) event.currentTarget.scrollTo(start.left + start.x - event.clientX, start.top + start.y - event.clientY);
         }}
         onLostPointerCapture={() => { pan.current = null; }}>
         <div className="relative mx-auto overflow-hidden" style={{ width: layout.width * scale, height: layout.height * scale }}>
            <div className="absolute left-0 top-0 origin-top-left" style={{ width: layout.width, height: layout.height, transform: 'scale(' + scale + ')' }}>
               <svg aria-hidden="true" className="absolute inset-0" width={layout.width} height={layout.height}>
                  <defs>{legend.map(([kind]) => <marker key={kind} id={'topology-' + kind} viewBox="0 0 8 8"
                     refX="8" refY="4" markerWidth="6" markerHeight="6" orient="auto"><path d="M0 0L8 4L0 8Z" fill={stroke[kind]} /></marker>)}</defs>
                  {layout.paths.map(({ edge, d }) => {
                     const kind = edge.registered ? 'registered' : edge.kind;
                     const active = selected && [edge.from, edge.to].includes(selected.id);
                     return <path key={JSON.stringify([edge.from, edge.to])} data-edge={edge.kind} data-from={edge.from} data-to={edge.to}
                        d={d} fill="none" stroke={stroke[kind]} strokeWidth={active ? 2.7 : 1.6} opacity={selected && !active ? .25 : 1}
                        strokeDasharray={kind === 'integration' ? '5 4' : undefined} markerEnd={'url(#topology-' + kind + ')'} />;
                  })}
               </svg>
               {graph.nodes.map(node => {
                  const pos = layout.positions.get(node.id)!;
                  const m = node.member;
                  const planned = node.kind === 'final' && !m?.run_id;
                  const [phase, label] = phaseInfo(memberPhase(m));
                  const status = planned ? t('topologyNoFinal') : t(label);
                  const fact = m?.reason || m?.registration_gap ||
                     (m?.run_id && node.card?.activity && localizedLabel(topologyActivityLabels, node.card.activity, t)) ||
                     (m?.product_state && localizedLabel(topologyProductLabels, m.product_state, t)) || node.card?.node;
                  return <button key={node.id} type="button" data-node={node.id} aria-pressed={selected === node}
                     className={'absolute overflow-hidden rounded-md border bg-background px-2.5 text-left shadow-sm focus-visible:outline-2 focus-visible:outline-ring ' +
                        (selected === node ? 'border-primary ring-1 ring-primary' : selected && !related.has(node.id) ? 'opacity-60' : '')}
                     style={{ left: pos.x, top: pos.y, width: nodeWidth, height: nodeHeight }} onClick={() => select(node.id)}>
                     <span className="block truncate text-[11px] text-muted-foreground">{t(node.kind === 'final' ? 'finalAcceptance' : 'worker')}</span>
                     <strong className="block truncate text-sm">{node.name}</strong>
                     <span className="block truncate"><PhaseBadge phase={planned ? 'unknown' : phase} detail={status} /></span>
                     <span className="block truncate text-[11px] text-muted-foreground">{fact || (registeredProduct(m) && t('topologyRegistered'))}</span>
                  </button>;
               })}
            </div>
         </div>
      </div>
   </>;
}

export default function ExecutionTopology({ data, detail, root, linkFor }: TopologyProps) {
   const { t } = useLocale();
   const [state, setState] = useState<{ detail: TaskDetail; page?: ReturnType<typeof readGraph> }>();
   const [position] = useState<ViewportPosition>(() => ({ left: 0, top: 0 }));
   const [versions] = useState(() => new Map<string, number>());
   const lastCheckpoint = useRef<number>(-Infinity);
   const [expanded, expand] = useState(false);
   const [selection, select] = useState<string>();
   useEffect(() => {
      if (!detail) return;
      const controller = new AbortController();
      const unsubscribe = watchBoardAccess(data, (_, owner) => {
         if (!boardAccessAffected(data, root.task_source, owner)) return;
         controller.abort();
         versions.clear();
         expand(false);
         setState(undefined);
         select(undefined);
      });
      data.readTaskData<ParentOverview>(root, '', { overview: 'true' }, controller.signal)
         .then(overview => {
            if (controller.signal.aborted) return;
            const at = typeof overview.updated_at === 'number' ? overview.updated_at * 1000 : Date.parse(overview.updated_at || '');
            if (Number.isFinite(lastCheckpoint.current) && !(at >= lastCheckpoint.current)) throw Error('Older parent checkpoint');
            const page = readGraph(overview, root, detail);
            if (Number.isFinite(at)) lastCheckpoint.current = at;
            const visible = new Set(page.graph.nodes.map(evidenceKey));
            for (const key of versions.keys()) {
               if (!visible.has(key)) versions.delete(key);
            }
            select(id => id === root.task_id || page.graph.nodes.some(node => node.id === id) ? id : undefined);
            setState({ detail, page });
         }).catch(async error => {
            if (controller.signal.aborted) return;
            select(undefined);
            if (isAccessDenied(error)) {
               if (error.status === 401) {
                  invalidateBoardAccess(data, error, root.task_source);
                  return;
               }
               try {
                  await recheckTopologyAccess(data, root, controller.signal, error);
               } catch (denial) {
                  if (!controller.signal.aborted) invalidateBoardAccess(data, denial, root.task_source);
                  return;
               }
               if (controller.signal.aborted) return;
            }
            setState({ detail });
         });
      return () => { controller.abort(); unsubscribe(); };
   }, [data, detail, root, versions]);
   const current = detail && state?.detail === detail ? state : undefined;
   const scene = current?.page
      ? <TopologyScene page={current.page} detail={current.detail} root={root} data={data} linkFor={linkFor}
           selection={selection} select={select} position={position} versions={versions} />
      : <p role="status" className="text-xs">{t(current ? 'topologyUnavailable' : 'loadingView')}</p>;
   return <Sheet open={expanded} onOpenChange={expand}>
      {(current?.page || expanded) && <SheetTrigger asChild><Button type="button" size="xs" variant="ghost">{t('topologyExpand')}</Button></SheetTrigger>}
      {expanded ? <SheetContent aria-describedby={undefined} className="w-full gap-3 overflow-y-auto p-4 sm:max-w-6xl sm:p-6">
         <SheetTitle>{t('executionTopology')}</SheetTitle>{scene}
      </SheetContent> : scene}
   </Sheet>;
}

function TopologyScene({ page, detail, root, data, linkFor, selection, select, position, versions }: TopologyProps & {
   detail: TaskDetail; page: ReturnType<typeof readGraph>; selection?: string; select: (id: string) => void;
   position: ViewportPosition; versions: Map<string, number>;
}) {
   const { t, formatTime, formatList } = useLocale();
   const { graph, overview } = page;
   const node = graph.nodes.find(n => n.id === selection);
   const parentSelected = selection === root.task_id;
   const parallel = graph.children.filter(n => n.member?.category === 'running' || n.member?.status === 'running');
   const rootStatus = overview.display_phase || overview.status || 'unknown';
   const rootPhase = phaseInfo(rootStatus);
   const rootLabel = rootPhase[0] === 'unknown' ? executionStatus(rootStatus, t) : t(rootPhase[1]);
   return <section aria-label={t('executionTopology')} className="min-w-0 space-y-3 rounded-md border p-3">
      <header className="space-y-1">
         <div className="flex flex-wrap items-baseline justify-between gap-x-2">
            <h3 className="min-w-0 break-words text-sm font-semibold"><button type="button" aria-pressed={parentSelected}
               className="rounded text-left hover:underline focus-visible:outline-ring" onClick={() => select(root.task_id)}>
               {t('topologyParent')} · {detail.card.title}
            </button></h3>
            <span className="text-xs">{t('topologyProgress', { passed: graph.children.filter(n => n.member?.status === 'passed' && registeredProduct(n.member)).length, total: graph.children.length })}</span>
         </div>
         <p className="text-xs"><span className={rootPhase[2]}>● </span>{rootLabel}{overview.reason && ' · ' + overview.reason}</p>
         <p className="text-xs text-muted-foreground"><a className="underline" href={data.taskReadHref(root, '', { overview: 'true' })}>{overview.source || t('deliveryStatusWorktree')}</a>
            {' · '}{formatTime(overview.updated_at)}</p>
      </header>
      <p className="text-xs">{t(!graph.children.length ? 'topologyEmpty' : graph.children.some(n => n.incomplete) ? 'topologyIncomplete' : 'topologyRanks')}</p>
      {parallel.length > 1 && <p className="break-words text-xs">{t('topologyConcurrent', { names: formatList(parallel.map(n => n.name)) })}</p>}
      <Graph page={page} position={position} selected={node} select={select} />
      {node ? <TopologyInspector key={node.id} versions={versions} node={node} root={root} graph={graph} data={data} linkFor={linkFor} /> :
         parentSelected ? <p className="break-words rounded border p-3 text-xs">{t('topologyOwnership', {
            names: formatList(graph.children.map(n => n.name)) || t('unknown'),
         })}</p> : <p className="text-xs text-muted-foreground">{t('topologyNoMember')}</p>}
   </section>;
}
