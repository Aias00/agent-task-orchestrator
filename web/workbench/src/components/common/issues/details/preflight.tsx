import { useEffect, useRef, useState } from 'react';
import { BoardRequestError, type WorkbenchData } from '@/board-data';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover';
import type { PlannedHandoff, ValidationPreview } from '@/insights-data';

export function PlannedHandoffs({ rows, outputs = [] }: { rows: PlannedHandoff[]; outputs?: string[] }) {
   return <>
      {outputs.length > 0 && <p className="text-xs break-words">声明交付 {outputs.join('、')}</p>}
      {rows.length > 0 && <ul className="divide-y">
         {rows.map((row) => <li key={JSON.stringify([row.provider_child_key, row.consumer_child_key, row.deliverable])}
            className="py-1.5 text-xs break-words">
            <span>{row.provider_child_key} → {row.consumer_child_key}{row.deliverable && ' · ' + row.deliverable}</span>
            {row.status === 'unassigned' && <span className="text-amber-700 dark:text-amber-300"> · 无人承接，核对交付声明或消费引用</span>}
            {row.status === 'coarse' && <span> · 仅声明依赖边</span>}
            {row.available_when === 'provider_passed' && <span> · 上游通过后可用</span>}
         </li>)}
      </ul>}
   </>;
}

function PreviewForm({ data }: { data: WorkbenchData }) {
   const [spec, setSpec] = useState('');
   const [repo, setRepo] = useState('');
   const [node, setNode] = useState('');
   const [busy, setBusy] = useState(false);
   const [result, setResult] = useState<ValidationPreview>();
   const [message, setMessage] = useState('');
   const pending = useRef<AbortController>(null);
   useEffect(() => () => pending.current?.abort(), []);

   async function validate() {
      if (pending.current) return;
      setResult(undefined);
      setMessage('');
      let parsed: unknown;
      try {
         parsed = JSON.parse(spec);
         if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) throw new Error('object required');
      } catch {
         setMessage('请输入 JSON 任务规格对象。');
         return;
      }
      const controller = new AbortController();
      pending.current = controller;
      setBusy(true);
      try {
         const preview = await data.validateSpec(parsed, repo.trim(), node.trim(), controller.signal);
         if (!controller.signal.aborted) setResult(preview);
      } catch (error) {
         if (!controller.signal.aborted) setMessage(error instanceof BoardRequestError && error.code
            ? (error.serverMessage ?? error.message) + ' · ' + error.code : error instanceof Error ? error.message : '预检请求失败');
      } finally {
         if (!controller.signal.aborted) {
            pending.current = null;
            setBusy(false);
         }
      }
   }

   return <form className="space-y-2" onSubmit={(event) => { event.preventDefault(); void validate(); }}>
      <label className="block text-xs">仓库别名
         <Input value={repo} disabled={busy} onChange={(event) => { setRepo(event.target.value); setResult(undefined); }} />
      </label>
      <label className="block text-xs">执行节点（集群）
         <Input value={node} disabled={busy} onChange={(event) => { setNode(event.target.value); setResult(undefined); }} />
      </label>
      <label className="block text-xs">任务规格 JSON
         <textarea className="mt-1 w-full rounded border bg-background p-2 font-mono" rows={5} required value={spec}
            disabled={busy} onChange={(event) => { setSpec(event.target.value); setResult(undefined); }} />
      </label>
      <Button type="submit" variant="outline" size="xs" disabled={busy}>{busy ? '正在预检…' : '校验并预览'}</Button>
      {message && <p role="status" className="text-xs">{message}</p>}
      {result && <section className="space-y-2 text-xs">
         <h3 className="font-medium">{result.valid ? '规格校验通过' : '规格校验未通过'}</h3>
         {result.dependency_graph && <>
            <ul>{result.dependency_graph.nodes.map((row) => <li className="break-words" key={row.child_key}>
               {row.child_key}{row.execution_node_id && ' · ' + row.execution_node_id}
               {row.deliverables.length > 0 && ' · 交付 ' + row.deliverables.join('、')}
            </li>)}</ul>
            <PlannedHandoffs rows={result.dependency_graph.handoffs} />
         </>}
      </section>}
   </form>;
}

export function Preflight({ data }: { data: WorkbenchData }) {
   return <Popover>
      <PopoverTrigger asChild><Button size="xs" variant="outline">派发预检</Button></PopoverTrigger>
      <PopoverContent align="end" className="max-h-[75vh] w-[min(26rem,92vw)] overflow-auto">
         <PreviewForm data={data} />
      </PopoverContent>
   </Popover>;
}
