import { errorNotice, notice, type Notice } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import { useEffect, useRef, useState } from 'react';
import type { WorkbenchData } from '@/data/board-data';
import type { Filters } from '@/model/board-model';
import type { View } from '@/model/board-routes';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { namedDisplay, type BrowserDisplay } from '@/model/display-preferences';
import { openSavedView, saveView, type SavedView, type ViewPage } from '@/data/insights-data';

export function SavedViews({ data, project, view, filters, display, canSave, onOpen }: {
   data: WorkbenchData; project: string; view: View; filters: Filters; canSave: boolean;
   display: BrowserDisplay;
   onOpen: (view: ReturnType<typeof openSavedView>) => void;
}) {
   const { t, formatNotice } = useLocale();
   const [page, setPage] = useState<ViewPage>();
   const [selected, setSelected] = useState<SavedView>();
   const [name, setName] = useState('');
   const [message, setMessage] = useState<Notice>();
   const [busy, setBusy] = useState(false);
   const lifetime = useRef<AbortController>(null);
   const request = useRef<{ body: string; key: string }>(null);
   const sharedDisplay = namedDisplay(display);

   useEffect(() => {
      const controller = new AbortController();
      lifetime.current = controller;
      void load(controller.signal);
      return () => controller.abort();
   }, [project, data]);

   async function load(signal: AbortSignal, cursor?: string) {
      setBusy(true);
      setMessage(undefined);
      try {
         const result = await data.readViews(project, signal, cursor);
         if (!signal.aborted) setPage(result);
         return !signal.aborted;
      } catch (error) {
         if (!signal.aborted) {
            setPage(undefined);
            setSelected(undefined);
            setMessage(errorNotice(error, 'viewsLoadFailed'));
         }
         return false;
      } finally {
         if (!signal.aborted) setBusy(false);
      }
   }

   async function save(existing?: SavedView) {
      const signal = lifetime.current?.signal;
      if (!signal || busy || !name.trim() || !sharedDisplay) return;
      const draft = saveView(project, name.trim(), view, filters, sharedDisplay, existing);
      const body = JSON.stringify(draft);
      if (request.current?.body !== body) request.current = { body, key: crypto.randomUUID() };
      setBusy(true);
      setMessage(undefined);
      try {
         const saved = await data.saveView(draft, request.current.key, signal);
         if (signal.aborted) return;
         request.current = null;
         setSelected(saved);
         const loaded = await load(signal);
         if (!signal.aborted) setMessage(notice(loaded ? 'savedRevision' : 'savedRevisionRefreshFailed', { revision: String(saved.revision) }));
      } catch (error) {
         if (!signal.aborted) {
            setMessage(errorNotice(error, 'saveViewFailed'));
            setBusy(false);
         }
      }
   }

   return <section className="space-y-2 border-t pt-2">
      <h3 className="text-xs font-medium">{t('personalSavedViews')}</h3>
      <ul className="max-h-36 overflow-auto">
         {page?.items?.map((saved) => <li key={saved.id}>
            <Button className="w-full justify-start" variant={selected?.id === saved.id ? 'secondary' : 'ghost'} size="xs"
               disabled={busy} onClick={() => { setSelected(saved); setName(saved.name); onOpen(openSavedView(saved)); }}>
               <span className="truncate">{saved.name}</span>
            </Button>
         </li>)}
      </ul>
      {page && !page.items?.length && <p className="text-xs text-muted-foreground">{t('noSavedViews')}</p>}
      {page?.has_more && page.next_cursor && <Button size="xs" variant="outline" disabled={busy} onClick={() => {
         if (lifetime.current) void load(lifetime.current.signal, page.next_cursor);
      }}>{t('nextViewsPage')}</Button>}
      <Button size="xs" variant="ghost" disabled={busy} onClick={() => {
         if (lifetime.current) void load(lifetime.current.signal);
      }}>{t('refreshViews')}</Button>
      {canSave && page && <form className="space-y-2" onSubmit={(event) => { event.preventDefault(); void save(); }}>
         {!sharedDisplay && <p className="text-xs text-muted-foreground">{t('savedViewGrouping')}</p>}
         {sharedDisplay && (!display.show_children || display.local_properties.length > 0) &&
            <p className="text-xs text-muted-foreground">{t('savedViewBrowserProperties')}</p>}
         <Input aria-label={t('viewName')} placeholder={t('viewName')} value={name} maxLength={256} onChange={(event) => setName(event.target.value)} />
         <div className="flex gap-2">
            <Button size="xs" variant="outline" type="submit" disabled={busy || !name.trim() || !sharedDisplay}>{t('saveViewAs')}</Button>
            {selected && <Button size="xs" variant="outline" type="button" disabled={busy || !name.trim() || !sharedDisplay}
               onClick={() => void save(selected)}>{t('updateSelectedView')}</Button>}
         </div>
      </form>}
      {message && <p role="status" className="text-xs">{formatNotice(message)}</p>}
   </section>;
}
