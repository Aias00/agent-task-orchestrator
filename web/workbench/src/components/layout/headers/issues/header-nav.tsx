import { useEffect, useRef, useState } from 'react';
import { SearchIcon } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { SidebarTrigger } from '@/components/ui/sidebar';

export default function HeaderNav({ title, search, onSearch, showSearch, children }: {
   title: string;
   search: string;
   onSearch: (value: string) => void;
   showSearch: boolean;
   children: React.ReactNode;
}) {
   const [draft, setDraft] = useState(search);
   const [searchOpen, setSearchOpen] = useState(false);
   const searchInput = useRef<HTMLInputElement>(null);
   const searchTrigger = useRef<HTMLButtonElement>(null);
   useEffect(() => setDraft(search), [search]);
   useEffect(() => { if (searchOpen) searchInput.current?.focus(); }, [searchOpen]);

   return (
      <div className="flex h-10 w-full items-center justify-between gap-2 border-b px-3 py-1.5 sm:px-6">
         <div className="flex min-w-0 items-center gap-3">
            <SidebarTrigger aria-label="切换工作空间侧栏" />
            {showSearch ? <h1 className="truncate text-sm font-semibold">{title}</h1>
               : <span className="truncate text-sm font-semibold">{title}</span>}
         </div>
         <div className="flex min-w-0 items-center gap-2">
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
                  <Input ref={searchInput} type="search" aria-label="搜索任务" value={draft}
                     title="支持 task:、run:、product:、error: 限定搜索" placeholder="任务、运行、产物或错误码"
                     onChange={(event) => setDraft(event.target.value)}
                     onKeyDown={(event) => {
                        if (event.key !== 'Escape') return;
                        if (draft || search) {
                           setDraft('');
                           onSearch('');
                           setSearchOpen(true);
                        } else {
                           setSearchOpen(false);
                           requestAnimationFrame(() => searchTrigger.current?.focus());
                        }
                     }}
                     className="h-7 pl-8 text-sm" />
               </form>
            ) : (
               <Button ref={searchTrigger} variant="ghost" size="icon" className="size-8"
                  aria-label="搜索" onClick={() => setSearchOpen(true)}>
                  <SearchIcon aria-hidden="true" className="size-4" />
               </Button>
            ))}
            {children}
         </div>
      </div>
   );
}
