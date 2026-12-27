import { useEffect, useRef, useState } from 'react';
import { FolderPlus } from 'lucide-react';
import { isAccessDenied, type WorkbenchData } from '@/data/board-data';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { Sheet, SheetContent, SheetHeader, SheetTitle, SheetTrigger } from '@/components/ui/sheet';
import { useLocale } from '@/i18n/locale-provider';

export function AddLocalRepository({ data, aliases, onSelect }: {
   data: WorkbenchData; aliases: string[]; onSelect: (aliases: string[], selected: string) => void;
}) {
   const { t } = useLocale();
   const [open, setOpen] = useState(false);
   const [alias, setAlias] = useState('');
   const [notice, setNotice] = useState('');
   const [busy, setBusy] = useState(false);
   const request = useRef<AbortController | null>(null);
   useEffect(() => () => request.current?.abort(), []);

   function changeOpen(value: boolean) {
      request.current?.abort();
      setOpen(value);
      setBusy(false);
      setAlias('');
      setNotice('');
   }

   // Only interpolate a valid ATO alias into shell text. Paths stay on the host.
   const valid = /^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$/.test(alias);
   const existing = aliases.includes(alias);
   const command = `ato repository add --config "$ATO_CONFIG" --alias ${alias} --repo . --confirm`;

   async function refresh() {
      const controller = new AbortController();
      request.current = controller;
      setBusy(true);
      setNotice('');
      try {
         const page = await data.repositories(controller.signal);
         if (controller.signal.aborted) return;
         const next = page.repositories.map(item => item.alias);
         if (next.includes(alias)) {
            onSelect(next, alias);
            changeOpen(false);
         } else {
            setNotice(t('repoNotVisible'));
         }
      } catch (error) {
         if (!controller.signal.aborted) setNotice(t(isAccessDenied(error) ? 'signInRequired' : 'requestFailed'));
      } finally {
         if (!controller.signal.aborted) setBusy(false);
      }
   }

   return <Sheet open={open} onOpenChange={changeOpen}>
      <SheetTrigger asChild>
         <Button type="button" size="xs" variant="outline"><FolderPlus aria-hidden="true" />{t('addLocalRepo')}</Button>
      </SheetTrigger>
      <SheetContent aria-describedby={undefined} className="w-full overflow-y-auto sm:max-w-md">
         <SheetHeader className="border-b"><SheetTitle>{t('addLocalRepo')}</SheetTitle></SheetHeader>
         <div className="space-y-4 px-4 pb-4 text-sm">
            <p>{t('localRepoAccess')}</p>
            <label className="block space-y-1">{t('repoAlias')}
               <Input autoComplete="off" value={alias} disabled={busy} placeholder="my-project" aria-invalid={!!alias && !valid}
                  onChange={event => { setAlias(event.target.value); setNotice(''); }} />
               <span className="text-xs text-muted-foreground">{t('repoAliasRule')}</span>
            </label>
            {existing ? <p role="status">{t('repoAlreadyListed')}</p> :
               <ol className="list-decimal space-y-3 pl-5 marker:font-medium">
                  <li>{t('localRepoRun')}
                     {valid && <div className="mt-2 space-y-2 rounded-md bg-muted p-3">
                        <code className="block select-all [overflow-wrap:anywhere] text-xs leading-5">{command}</code>
                        <Button type="button" variant="outline" size="xs" onClick={async () => {
                           try {
                              await navigator.clipboard.writeText(command);
                              setNotice(t('repoCommandCopied'));
                           } catch {
                              setNotice(t('repoCopyManually'));
                           }
                        }}>{t('copyRepoCommand')}</Button>
                     </div>}
                  </li>
                  <li>{t('localRepoGrant')}</li>
               </ol>}
            <div className="flex flex-wrap gap-2">
               <Button type="button" size="sm" disabled={!valid || busy} onClick={refresh}>
                  {t(busy ? 'projectionLoading' : 'refreshAndSelect')}
               </Button>
               <Button type="button" size="sm" variant="ghost" onClick={() => changeOpen(false)}>{t('backToDraft')}</Button>
            </div>
            <p role="status">{notice}</p>
         </div>
      </SheetContent>
   </Sheet>;
}
