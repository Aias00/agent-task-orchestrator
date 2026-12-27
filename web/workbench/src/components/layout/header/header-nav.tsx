import { LanguageSelector } from '@/components/layout/language-selector';
import { AtoLogo } from '@/components/layout/ato-logo';
import { useLocale } from '@/i18n/locale-provider';
import { useEffect, useRef, useState } from 'react';
import { Github, SearchIcon } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { SidebarTrigger } from '@/components/ui/sidebar';

export default function HeaderNav({ title, search, onSearch, showSearch, detail, searchSignal, children }: {
   title: string;
   search: string;
   onSearch: (value: string) => void;
   showSearch: boolean;
   detail: boolean;
   searchSignal?: number;
   children: React.ReactNode;
}) {
   const { t } = useLocale();
   const [draft, setDraft] = useState(search);
   const [searchOpen, setSearchOpen] = useState(false);
   const searchInput = useRef<HTMLInputElement>(null);
   const searchTrigger = useRef<HTMLButtonElement>(null);
   useEffect(() => setDraft(search), [search]);
   useEffect(() => { if (searchOpen) searchInput.current?.focus(); }, [searchOpen]);
   useEffect(() => {
      if (!searchSignal || !showSearch) return;
      setSearchOpen(true);
      requestAnimationFrame(() => searchInput.current?.focus());
   }, [searchSignal, showSearch]);

   function clearSearch() {
      setDraft('');
      setSearchOpen(true);
      if (search) onSearch('');
   }

   return (
      <div className="flex h-10 w-full items-center justify-between gap-2 border-b px-2 py-1.5 sm:px-6">
         <div className="flex min-w-0 items-center gap-1.5 sm:gap-3">
            <SidebarTrigger aria-label={t('toggleSidebar')} />
            <span className="flex shrink-0 items-center gap-1 text-xs font-semibold md:hidden">
               <AtoLogo className="size-5" /> ATO
            </span>
            {!detail ? <h1 className="truncate text-sm font-semibold">{title}</h1>
               : <span className="truncate text-sm font-semibold">{title}</span>}
         </div>
         <div className="flex min-w-0 items-center gap-1 sm:gap-2">
            {showSearch && (searchOpen || search ? (
               <form role="search" className="relative flex w-64 min-w-0 items-center justify-center"
                  onBlur={(event) => {
                     if (!draft.trim() && !event.currentTarget.contains(event.relatedTarget)) setSearchOpen(false);
                  }}
                  onSubmit={(event) => {
                     event.preventDefault();
                     onSearch(draft.trim());
                     if (!draft.trim()) setSearchOpen(false);
                  }}>
                  <SearchIcon aria-hidden="true" className="absolute top-1/2 left-2 size-4 -translate-y-1/2 text-muted-foreground" />
                  <Input ref={searchInput} type="search" aria-label={t('searchTasks')} value={draft}
                     title={t('searchSyntax')} placeholder={t('searchPlaceholder')}
                     onChange={(event) => {
                        const value = event.target.value;
                        if (value) setDraft(value);
                        else clearSearch();
                     }}
                     onKeyDown={(event) => {
                        if (event.key !== 'Escape') return;
                        if (draft || search) {
                           clearSearch();
                        } else {
                           setSearchOpen(false);
                           requestAnimationFrame(() => searchTrigger.current?.focus());
                        }
                     }}
                     className="h-7 pl-8 text-sm" />
               </form>
            ) : (
               <Button ref={searchTrigger} variant="ghost" size="icon" className="size-8"
                  aria-label={t('search')} onClick={() => setSearchOpen(true)}>
                  <SearchIcon aria-hidden="true" className="size-4" />
               </Button>
            ))}
            {children}
            <Button asChild variant="ghost" size="icon" className="size-8 shrink-0">
               <a href="https://github.com/Aias00/agent-task-orchestrator" target="_blank" rel="noopener noreferrer" aria-label={t('githubRepository')} title={t('githubRepository')}>
                  <Github aria-hidden="true" className="size-4" />
               </a>
            </Button>
            <LanguageSelector />
         </div>
      </div>
   );
}
