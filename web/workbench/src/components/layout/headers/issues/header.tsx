import type { BoardPage, Filters } from '@/board-model';
import HeaderNav from './header-nav';
import HeaderOptions from './header-options';

export default function Header({ title, filters, options, onFilter, showLayout, children }: {
   title: string;
   filters: Filters;
   options?: BoardPage['filters'];
   onFilter: (filters: Filters) => void;
   showLayout: boolean;
   children?: React.ReactNode;
}) {
   return (
      <header className="w-full flex flex-col items-center shrink-0">
         <HeaderNav title={title} search={filters.search ?? ''} onSearch={(search) => onFilter({ ...filters, search })} />
         {children ?? <HeaderOptions filters={filters} options={options} onFilter={onFilter} showLayout={showLayout} />}
      </header>
   );
}
