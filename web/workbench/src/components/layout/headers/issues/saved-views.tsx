import { useEffect, useRef, useState } from 'react';
import type { WorkbenchData } from '@/board-data';
import type { Filters } from '@/board-model';
import type { View } from '@/board-routes';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { useDisplay } from '@/display-store';
import { openSavedView, saveView, type SavedView, type ViewPage } from '@/insights-data';

export function SavedViews({ data, project, view, filters, canSave, onOpen }: {
   data: WorkbenchData; project: string; view: View; filters: Filters; canSave: boolean;
   onOpen: (view: ReturnType<typeof openSavedView>) => void;
}) {
   const [page, setPage] = useState<ViewPage>();
   const [selected, setSelected] = useState<SavedView>();
   const [name, setName] = useState('');
   const [message, setMessage] = useState('');
   const [busy, setBusy] = useState(false);
   const lifetime = useRef<AbortController>(null);
   const request = useRef<{ body: string; key: string }>(null);

   useEffect(() => {
      const controller = new AbortController();
      lifetime.current = controller;
      void load(controller.signal);
      return () => controller.abort();
   }, [project, data]);

   async function load(signal: AbortSignal, cursor?: string) {
      setBusy(true);
      setMessage('');
      try {
         const result = await data.readViews(project, signal, cursor);
         if (!signal.aborted) setPage(result);
         return !signal.aborted;
      } catch (error) {
         if (!signal.aborted) {
            setPage(undefined);
            setSelected(undefined);
            setMessage(error instanceof Error ? error.message : '视图读取失败');
         }
         return false;
      } finally {
         if (!signal.aborted) setBusy(false);
      }
   }

   async function save(existing?: SavedView) {
      const signal = lifetime.current?.signal;
      if (!signal || busy || !name.trim()) return;
      const draft = saveView(project, name.trim(), view, filters, useDisplay.getState(), existing);
      const body = JSON.stringify(draft);
      if (request.current?.body !== body) request.current = { body, key: crypto.randomUUID() };
      setBusy(true);
      setMessage('');
      try {
         const saved = await data.saveView(draft, request.current.key, signal);
         if (signal.aborted) return;
         request.current = null;
         setSelected(saved);
         const loaded = await load(signal);
         if (!signal.aborted) setMessage('已保存修订 ' + saved.revision + (loaded ? '' : '，列表刷新失败。'));
      } catch (error) {
         if (!signal.aborted) {
            setMessage(error instanceof Error ? error.message : '保存失败');
            setBusy(false);
         }
      }
   }

   return <section className="space-y-2 border-t pt-2">
      <h3 className="text-xs font-medium">个人保存视图</h3>
      <ul className="max-h-36 overflow-auto">
         {page?.items?.map((saved) => <li key={saved.id}>
            <Button className="w-full justify-start" variant={selected?.id === saved.id ? 'secondary' : 'ghost'} size="xs"
               disabled={busy} onClick={() => { setSelected(saved); setName(saved.name); onOpen(openSavedView(saved)); }}>
               <span className="truncate">{saved.name}</span>
            </Button>
         </li>)}
      </ul>
      {page && !page.items?.length && <p className="text-xs text-muted-foreground">当前项目暂无个人视图</p>}
      {page?.has_more && page.next_cursor && <Button size="xs" variant="outline" disabled={busy} onClick={() => {
         if (lifetime.current) void load(lifetime.current.signal, page.next_cursor);
      }}>下一页视图</Button>}
      <Button size="xs" variant="ghost" disabled={busy} onClick={() => {
         if (lifetime.current) void load(lifetime.current.signal);
      }}>刷新视图列表</Button>
      {canSave && page && <form className="space-y-2" onSubmit={(event) => { event.preventDefault(); void save(); }}>
         <Input aria-label="视图名称" placeholder="视图名称" value={name} maxLength={256} onChange={(event) => setName(event.target.value)} />
         <div className="flex gap-2">
            <Button size="xs" variant="outline" type="submit" disabled={busy || !name.trim()}>另存当前视图</Button>
            {selected && <Button size="xs" variant="outline" type="button" disabled={busy || !name.trim()}
               onClick={() => void save(selected)}>更新所选视图</Button>}
         </div>
      </form>}
      {message && <p role="status" className="text-xs">{message}</p>}
   </section>;
}
