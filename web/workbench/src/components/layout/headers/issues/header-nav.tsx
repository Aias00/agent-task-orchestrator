import { useEffect, useState } from 'react';
import { Search } from 'lucide-react';
import { Input } from '@/components/ui/input';
import { SidebarTrigger } from '@/components/ui/sidebar';

export default function HeaderNav({ title, search, onSearch }: {
   title: string;
   search: string;
   onSearch: (value: string) => void;
}) {
   const [draft, setDraft] = useState(search);
   useEffect(() => setDraft(search), [search]);

   return (
      <div className="w-full flex justify-between items-center gap-3 border-b py-1.5 px-3 sm:px-6 min-h-12">
         <div className="flex min-w-0 items-center gap-2">
            <SidebarTrigger aria-label="切换工作空间侧栏" />
            <h1 className="truncate text-sm font-semibold">{title}</h1>
         </div>
         <form role="search" className="relative flex min-w-0 items-center w-64"
            onSubmit={(event) => { event.preventDefault(); onSearch(draft.trim()); }}>
            <Search aria-hidden="true" className="absolute left-2 text-muted-foreground size-4" />
            <Input type="search" aria-label="搜索任务" value={draft}
               title="支持 task:、run:、product:、error: 限定搜索"
               onChange={(event) => setDraft(event.target.value)}
               onKeyDown={(event) => {
                  if (event.key === 'Escape') { setDraft(''); onSearch(''); }
               }}
               placeholder="任务、运行、产物或错误码" className="pl-8 h-8 text-sm" />
         </form>
      </div>
   );
}
