import { RefreshCw } from 'lucide-react';
import { Button } from '@/components/ui/button';
import type { BoardPage, Filters } from '@/board-model';
import HeaderNav from './header-nav';
import HeaderOptions from './header-options';

export default function Header({ title, filters, options, onFilter, onRefresh, showLayout, displayContent, utility, children }: {
   title: string;
   filters: Filters;
   options?: BoardPage['filters'];
   onFilter: (filters: Filters) => void;
   onRefresh: () => void;
   showLayout: boolean;
   displayContent?: React.ReactNode;
   utility?: React.ReactNode;
   children?: React.ReactNode;
}) {
   return (
      <header className="w-full flex flex-col items-center shrink-0">
         <div className="flex items-center w-full">
            <HeaderNav title={title} search={filters.search ?? ''} onSearch={(search) => onFilter({ ...filters, search })} />
            <Button size="xs" variant="ghost" className="mr-3 shrink-0" onClick={onRefresh}>
               <RefreshCw aria-hidden="true" className="size-3.5" />刷新
            </Button>
         </div>
         {children ?? <HeaderOptions filters={filters} options={options} onFilter={onFilter} showLayout={showLayout}
            displayContent={displayContent} utility={utility} />}
      </header>
   );
}
