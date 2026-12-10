import React, { useEffect } from 'react';
import { ReactFlow, Background, BackgroundVariant, ReactFlowProvider, useReactFlow } from '@xyflow/react';
import '@xyflow/react/dist/style.css';
import { DIAGRAMS, nodeTypes } from './diagrams.jsx';

function DiagramCanvas({ spec }) {
  const { fitView } = useReactFlow();

  useEffect(() => {
    const timer = setTimeout(() => {
      fitView({ padding: 0.06, duration: 0 });
      window.__RF_READY__ = true;
    }, 150);
    return () => clearTimeout(timer);
  }, [fitView, spec]);

  return (
    <ReactFlow
      nodes={spec.nodes}
      edges={spec.edges}
      nodeTypes={nodeTypes}
      fitView
      fitViewOptions={{ padding: 0.06 }}
      minZoom={0.2}
      maxZoom={2}
      nodesDraggable={false}
      nodesConnectable={false}
      elementsSelectable={false}
      panOnDrag={false}
      zoomOnScroll={false}
      proOptions={{ hideAttribution: true }}
    >
      <Background variant={BackgroundVariant.Dots} gap={22} size={1.1} color="#cbd5e1" />
    </ReactFlow>
  );
}

export default function App() {
  const params = new URLSearchParams(window.location.search);
  const key = params.get('diagram') || 'architecture';
  const spec = DIAGRAMS[key] || DIAGRAMS.architecture;

  return (
    <div className="diagram-frame">
      <header className="diagram-header">
        <div className="diagram-header-left">
          <span className="diagram-badge">{spec.badge}</span>
          <div className="diagram-title">{spec.title}</div>
        </div>
        <div className="diagram-subtitle">{spec.subtitle}</div>
      </header>
      <div className="canvas-wrap">
        <ReactFlowProvider>
          <DiagramCanvas spec={spec} />
        </ReactFlowProvider>
      </div>
    </div>
  );
}
