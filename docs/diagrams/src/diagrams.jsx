import React from 'react';
import { Handle, Position, MarkerType } from '@xyflow/react';
import {
  Bot,
  Terminal,
  Cpu,
  GitBranch,
  Database,
  ShieldCheck,
  Inbox,
  Wrench,
  Layers,
  Server,
  CheckCircle2,
  LayoutGrid,
  Sparkles,
} from 'lucide-react';

const ICONS = {
  bot: Bot,
  terminal: Terminal,
  cpu: Cpu,
  git: GitBranch,
  db: Database,
  shield: ShieldCheck,
  inbox: Inbox,
  wrench: Wrench,
  layers: Layers,
  server: Server,
  check: CheckCircle2,
  board: LayoutGrid,
  sparkles: Sparkles,
};

const TONES = {
  blue: { border: '#93c5fd', accent: '#2563eb', soft: '#eff6ff', text: '#1d4ed8' },
  indigo: { border: '#a5b4fc', accent: '#4f46e5', soft: '#eef2ff', text: '#4338ca' },
  emerald: { border: '#6ee7b7', accent: '#059669', soft: '#ecfdf5', text: '#047857' },
  amber: { border: '#fcd34d', accent: '#d97706', soft: '#fffbeb', text: '#b45309' },
  violet: { border: '#c4b5fd', accent: '#7c3aed', soft: '#f5f3ff', text: '#6d28d9' },
  rose: { border: '#fda4af', accent: '#e11d48', soft: '#fff1f2', text: '#be123c' },
  slate: { border: '#cbd5e1', accent: '#475569', soft: '#f1f5f9', text: '#334155' },
};

function Handles() {
  return (
    <>
      <Handle type="target" position={Position.Left} id="l" />
      <Handle type="target" position={Position.Top} id="t" />
      <Handle type="target" position={Position.Right} id="rt" />
      <Handle type="target" position={Position.Bottom} id="bt" />
      <Handle type="source" position={Position.Right} id="r" />
      <Handle type="source" position={Position.Bottom} id="b" />
      <Handle type="source" position={Position.Left} id="ls" />
      <Handle type="source" position={Position.Top} id="ts" />
      <Handle type="source" position={Position.Right} id="r-top" style={{ top: '30%' }} />
      <Handle type="source" position={Position.Right} id="r-bot" style={{ top: '70%' }} />
      <Handle type="target" position={Position.Left} id="l-top" style={{ top: '30%' }} />
      <Handle type="target" position={Position.Left} id="l-bot" style={{ top: '70%' }} />
      <Handle type="source" position={Position.Bottom} id="b-left" style={{ left: '32%' }} />
      <Handle type="source" position={Position.Bottom} id="b-right" style={{ left: '68%' }} />
      <Handle type="target" position={Position.Bottom} id="bt-left" style={{ left: '32%' }} />
      <Handle type="target" position={Position.Bottom} id="bt-right" style={{ left: '68%' }} />
      <Handle type="target" position={Position.Top} id="t-left" style={{ left: '32%' }} />
      <Handle type="target" position={Position.Top} id="t-right" style={{ left: '68%' }} />
      <Handle type="source" position={Position.Top} id="ts-left" style={{ left: '32%' }} />
      <Handle type="source" position={Position.Top} id="ts-right" style={{ left: '68%' }} />
    </>
  );
}

export function MiniCardNode({ data }) {
  const t = TONES[data.tone || 'blue'];
  const Icon = ICONS[data.icon] || Cpu;
  return (
    <div className="rf-mini-card" style={{ borderColor: t.border, borderTop: `3.5px solid ${t.accent}` }}>
      <Handles />
      <div className="rf-mini-head">
        {data.step ? (
          <span className="rf-mini-step" style={{ background: t.soft, color: t.text, border: `1px solid ${t.border}` }}>
            {data.step}
          </span>
        ) : (
          <div className="rf-mini-icon" style={{ background: t.soft, color: t.accent }}>
            <Icon size={16} strokeWidth={2.2} />
          </div>
        )}
        <div className="rf-mini-title">{data.title}</div>
      </div>
      {data.sub && <div className="rf-mini-sub">{data.sub}</div>}
      {data.code && <div className="rf-mini-code">{data.code}</div>}
    </div>
  );
}

export function HeroCardNode({ data }) {
  return (
    <div className="rf-hero-card">
      <Handles />
      <div className="rf-hero-header">
        <div className="rf-hero-title">
          <div className="rf-mini-icon" style={{ background: '#eef2ff', color: '#4f46e5' }}>
            <Cpu size={17} strokeWidth={2.3} />
          </div>
          {data.title}
        </div>
        <span className="rf-hero-pill">{data.pill}</span>
      </div>
      <div className="rf-hero-rows">
        {data.rows.map((r) => (
          <div key={r.label} className="rf-hero-row">
            <span className="rf-hero-row-label">{r.label}</span>
            <span className="rf-hero-row-desc">{r.desc}</span>
          </div>
        ))}
      </div>
    </div>
  );
}

export function BannerPillNode({ data }) {
  return (
    <div className="rf-banner-pill">
      <Handles />
      <span>{data.text}</span>
    </div>
  );
}

export const nodeTypes = {
  miniCard: MiniCardNode,
  heroCard: HeroCardNode,
  bannerPill: BannerPillNode,
};

const edge = (color = '#64748b', dashed = false, type = 'smoothstep') => ({
  type,
  zIndex: 10,
  style: {
    stroke: color,
    strokeWidth: 2,
    ...(dashed ? { strokeDasharray: '6 4' } : {}),
  },
  markerEnd: {
    type: MarkerType.ArrowClosed,
    color,
    width: 15,
    height: 15,
  },
  labelStyle: {
    fill: '#1e293b',
    fontSize: 11,
    fontWeight: 600,
    fontFamily: '-apple-system, BlinkMacSystemFont, "Segoe UI", Inter, sans-serif',
  },
  labelBgStyle: {
    fill: '#ffffff',
    fillOpacity: 0.98,
    stroke: '#cbd5e1',
    strokeWidth: 1,
  },
  labelBgPadding: [8, 4],
});

export const DIAGRAMS = {
  // ONLY 5 main cards + 1 bottom boundary pill! Ultra-scannable!
  architecture: {
    width: 1320,
    height: 540,
    badge: 'Architecture',
    title: 'ATO System Architecture',
    subtitle: 'Controllers → Entrypoints → ATO Core → Isolated Execution & Durable Authority',
    nodes: [
      {
        id: 'n-ctrl',
        type: 'miniCard',
        position: { x: 32, y: 62 },
        style: { width: 255, height: 118 },
        data: {
          icon: 'bot',
          tone: 'blue',
          title: 'Controllers & Operators',
          sub: 'AI controllers, scripts, and human operators',
          code: 'Codex · DSH · AGY · Human',
        },
      },
      {
        id: 'n-entry',
        type: 'miniCard',
        position: { x: 32, y: 222 },
        style: { width: 255, height: 118 },
        data: {
          icon: 'terminal',
          tone: 'blue',
          title: 'Entrypoints & Surfaces',
          sub: 'CLI, REST / MCP server, React Workbench, Feishu',
          code: 'ato · /api/v1 · /mcp · /workbench',
        },
      },
      {
        id: 'n-core',
        type: 'heroCard',
        position: { x: 382, y: 50 },
        style: { width: 470, height: 300 },
        data: {
          title: 'ATO Core Engine',
          pill: 'Go v2.6.3+',
          rows: [
            { label: 'Freeze Contract', desc: 'Pin spec_sha256, base_commit & guardrails' },
            { label: 'Schedule & DAG', desc: 'Leases, STOP/resume & bidirectional deps' },
            { label: 'Independent Gate', desc: 'Host-fenced checks & read-only review' },
            { label: 'Observe & Receipts', desc: 'Watchdog sampling, inbox & board API' },
          ],
        },
      },
      {
        id: 'n-exec',
        type: 'miniCard',
        position: { x: 950, y: 62 },
        style: { width: 300, height: 118 },
        data: {
          icon: 'git',
          tone: 'emerald',
          title: 'Isolated Execution',
          sub: 'Git worktrees, sandboxed workers & read-only reviewers',
          code: 'codex · claude · cursor · dsh · pi',
        },
      },
      {
        id: 'n-store',
        type: 'miniCard',
        position: { x: 950, y: 222 },
        style: { width: 300, height: 118 },
        data: {
          icon: 'db',
          tone: 'amber',
          title: 'Durable State & Nodes',
          sub: 'Local SQLite WAL or Cluster PostgreSQL + HTTP nodes',
          code: 'SQLite WAL · PostgreSQL · ato node',
        },
      },
      {
        id: 'n-bound',
        type: 'bannerPill',
        position: { x: 185, y: 392 },
        style: { width: 920, height: 42 },
        data: {
          text: 'Core Boundary: Built-in VCS/trigger writes retired — external schedulers & publishers use Bearer API + deliveries',
        },
      },
    ],
    edges: [
      { id: 'a1', source: 'n-ctrl', target: 'n-entry', sourceHandle: 'b', targetHandle: 't', label: 'Submit & inspect', ...edge('#2563eb') },
      { id: 'a2', source: 'n-entry', target: 'n-core', sourceHandle: 'r', targetHandle: 'l-bot', label: 'Bearer / CLI', ...edge('#4f46e5') },
      { id: 'a3', source: 'n-ctrl', target: 'n-core', sourceHandle: 'r', targetHandle: 'l-top', label: 'Frozen spec', ...edge('#4f46e5', true) },
      { id: 'a4', source: 'n-core', target: 'n-exec', sourceHandle: 'r-top', targetHandle: 'l', label: 'Dispatch', ...edge('#059669') },
      { id: 'a5', source: 'n-core', target: 'n-store', sourceHandle: 'r-bot', targetHandle: 'l', label: 'Receipts', ...edge('#d97706') },
      { id: 'a6', source: 'n-exec', target: 'n-store', sourceHandle: 'b', targetHandle: 't', label: 'Evidence', ...edge('#64748b', true) },
    ],
  },

  // ONLY 7 compact nodes: 5 linear spine steps + 2 clean bottom loops!
  lifecycle: {
    width: 1360,
    height: 490,
    badge: 'Task Lifecycle',
    title: 'Task Execution & Independent Verification Flow',
    subtitle: 'Frozen spec → isolated worktree → sandboxed worker → host checks & read-only review → verified delivery',
    nodes: [
      {
        id: 'l1',
        type: 'miniCard',
        position: { x: 24, y: 58 },
        style: { width: 218, height: 118 },
        data: { step: '01', tone: 'blue', title: 'Freeze Spec', sub: 'Pin base_commit & checks', code: 'ato project validate' },
      },
      {
        id: 'l2',
        type: 'miniCard',
        position: { x: 296, y: 58 },
        style: { width: 218, height: 118 },
        data: { step: '02', tone: 'blue', title: 'Isolate', sub: 'Mount worktree & inputs', code: 'worktree · revision' },
      },
      {
        id: 'l3',
        type: 'miniCard',
        position: { x: 568, y: 58 },
        style: { width: 218, height: 118 },
        data: { step: '03', tone: 'indigo', title: 'Execute', sub: 'Sandboxed worker run', code: 'Seatbelt / Bubblewrap' },
      },
      {
        id: 'l4',
        type: 'miniCard',
        position: { x: 840, y: 58 },
        style: { width: 218, height: 118 },
        data: { step: '04', tone: 'emerald', title: 'Verify', sub: 'Host checks + RO review', code: 'host_check · review' },
      },
      {
        id: 'l5',
        type: 'miniCard',
        position: { x: 1112, y: 58 },
        style: { width: 222, height: 118 },
        data: { step: '05', tone: 'emerald', title: 'Deliver', sub: 'Accept, commit & cleanup', code: 'commit · cleanup' },
      },
      {
        id: 'l-qa',
        type: 'miniCard',
        position: { x: 356, y: 266 },
        style: { width: 278, height: 112 },
        data: { icon: 'inbox', tone: 'violet', title: 'Human Q&A Inbox', sub: 'Clarify blocked decisions without losing state', code: 'ato inbox → answer → resume' },
      },
      {
        id: 'l-rep',
        type: 'miniCard',
        position: { x: 742, y: 266 },
        style: { width: 312, height: 112 },
        data: { icon: 'wrench', tone: 'amber', title: 'Bounded Repair / Blocked', sub: 'Retry with receipts, or settle blocked for recheck', code: 'CHECKS_FAILED · REVIEW_CHANGES' },
      },
    ],
    edges: [
      { id: 'f1', source: 'l1', target: 'l2', sourceHandle: 'r', targetHandle: 'l', ...edge('#2563eb') },
      { id: 'f2', source: 'l2', target: 'l3', sourceHandle: 'r', targetHandle: 'l', ...edge('#2563eb') },
      { id: 'f3', source: 'l3', target: 'l4', sourceHandle: 'r', targetHandle: 'l', ...edge('#4f46e5') },
      { id: 'f4', source: 'l4', target: 'l5', sourceHandle: 'r', targetHandle: 'l', label: 'Pass', ...edge('#059669') },

      // Clean non-crossing bottom loops
      { id: 'f-qa1', source: 'l3', target: 'l-qa', sourceHandle: 'b-left', targetHandle: 't-right', label: 'needs_input', ...edge('#7c3aed', true) },
      { id: 'f-qa2', source: 'l-qa', target: 'l2', sourceHandle: 'ts-left', targetHandle: 'bt', label: 'answer + resume', ...edge('#7c3aed') },

      { id: 'f-r1', source: 'l4', target: 'l-rep', sourceHandle: 'b', targetHandle: 't-right', label: 'Fail / changes', ...edge('#d97706', true) },
      { id: 'f-r2', source: 'l-rep', target: 'l3', sourceHandle: 'ts-left', targetHandle: 'bt-right', label: 'Retry attempt', ...edge('#d97706') },
    ],
  },

  // ONLY 6 nodes + 1 top optional cluster pill: textbook diamond DAG!
  'dag-cluster': {
    width: 1340,
    height: 520,
    badge: 'Parent-Child DAG',
    title: 'Parent-Child DAG & Optional Cluster Execution',
    subtitle: 'Parallel children → parent checkpoint handoff → downstream consumer & final acceptance',
    nodes: [
      {
        id: 'd-top',
        type: 'bannerPill',
        position: { x: 245, y: 20 },
        style: { width: 850, height: 40 },
        data: {
          text: 'Optional Cluster Mode: PostgreSQL Authority + Lease Schedulers + Remote HTTP Nodes (v5–v8 DDL drain gate)',
        },
      },
      {
        id: 'd-parent',
        type: 'miniCard',
        position: { x: 24, y: 184 },
        style: { width: 225, height: 126 },
        data: { icon: 'layers', tone: 'indigo', title: 'Parent Spec', sub: 'Freezes children, depends_on & consumes', code: 'max_parallel · base_commit' },
      },
      {
        id: 'd-a',
        type: 'miniCard',
        position: { x: 332, y: 100 },
        style: { width: 235, height: 112 },
        data: { icon: 'server', tone: 'emerald', title: 'Child A (Node 1)', sub: 'Isolated worktree + host checks', code: 'product_id A' },
      },
      {
        id: 'd-b',
        type: 'miniCard',
        position: { x: 332, y: 274 },
        style: { width: 235, height: 112 },
        data: { icon: 'server', tone: 'emerald', title: 'Child B (Node 2)', sub: 'Runs in parallel + host checks', code: 'product_id B' },
      },
      {
        id: 'd-ckpt',
        type: 'miniCard',
        position: { x: 660, y: 184 },
        style: { width: 255, height: 126 },
        data: { icon: 'check', tone: 'blue', title: 'Parent Checkpoint', sub: 'Registers products & bidirectional dep index', code: 'depends_on · depended_by' },
      },
      {
        id: 'd-final',
        type: 'miniCard',
        position: { x: 1014, y: 100 },
        style: { width: 280, height: 112 },
        data: { icon: 'shield', tone: 'emerald', title: 'Downstream → __final__', sub: 'Consumes A & B, integrates & verifies', code: 'final_node_id' },
      },
      {
        id: 'd-wb',
        type: 'miniCard',
        position: { x: 1014, y: 274 },
        style: { width: 280, height: 112 },
        data: { icon: 'board', tone: 'amber', title: 'Receipts & Workbench', sub: 'Durable cursor ACK, 4-question view & board', code: 'ato receipts · /workbench' },
      },
    ],
    edges: [
      { id: 'c1', source: 'd-parent', target: 'd-a', sourceHandle: 'r-top', targetHandle: 'l', ...edge('#059669') },
      { id: 'c2', source: 'd-parent', target: 'd-b', sourceHandle: 'r-bot', targetHandle: 'l', ...edge('#059669') },
      { id: 'c3', source: 'd-a', target: 'd-ckpt', sourceHandle: 'r', targetHandle: 'l-top', label: 'Pass A', ...edge('#2563eb') },
      { id: 'c4', source: 'd-b', target: 'd-ckpt', sourceHandle: 'r', targetHandle: 'l-bot', label: 'Pass B', ...edge('#2563eb') },
      { id: 'c5', source: 'd-ckpt', target: 'd-final', sourceHandle: 'r-top', targetHandle: 'l', label: 'Unlock', ...edge('#059669') },
      { id: 'c6', source: 'd-ckpt', target: 'd-wb', sourceHandle: 'r-bot', targetHandle: 'l', label: 'Status', ...edge('#d97706', true) },
      { id: 'c7', source: 'd-final', target: 'd-wb', sourceHandle: 'b', targetHandle: 't', label: 'Receipts', ...edge('#d97706') },
    ],
  },
};
