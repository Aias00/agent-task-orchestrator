import { useLocale } from '@/i18n/locale-provider';
import { RefreshCw } from 'lucide-react';
import { Button } from '@/components/ui/button';
import type { BoardPage, BoardSort, Filters } from '@/model/board-model';
import type { DisplayCollection } from '@/model/display-preferences';
import HeaderNav from './header-nav';
import HeaderOptions from './header-options';

export default function Header({ title, filters, options, onFilter, onSort, onResetSort, sort, onRefresh, refreshing, searchSignal, collection, displayContent, insightsControl, briefControl, utility, children }: {
   title: string;
   filters: Filters;
   options?: BoardPage['filters'];
   onFilter: (filters: Filters) => void;
   sort: BoardSort;
   onSort: (sort: BoardSort) => void;
   onResetSort: () => void;
   onRefresh: () => void;
   refreshing?: boolean;
   searchSignal?: number;
   collection?: DisplayCollection;
   displayContent?: React.ReactNode;
   insightsControl?: React.ReactNode;
   briefControl?: React.ReactNode;
   utility?: React.ReactNode;
   children?: React.ReactNode;
}) {
   const { t } = useLocale();
   return (
      <header className="w-full flex flex-col items-center shrink-0">
         <HeaderNav title={title} search={filters.search ?? ''} onSearch={(search) => onFilter({ ...filters, search })}
            detail={Boolean(children)} showSearch={!children && Boolean(collection)} searchSignal={searchSignal}>
            {briefControl}
            <Button size="xs" variant="ghost" className="shrink-0" aria-label={t('refresh')} title={t('refresh')} onClick={onRefresh}>
               <RefreshCw aria-hidden="true" className={`size-3.5 ${refreshing ? 'animate-spin' : ''}`} /><span className="hidden sm:inline">{t('refresh')}</span>
            </Button>
         </HeaderNav>
         {children ?? (collection ? <HeaderOptions filters={filters} options={options} onFilter={onFilter} collection={collection}
            sort={sort} onSort={onSort} onResetSort={onResetSort} displayContent={displayContent} insightsControl={insightsControl} utility={utility} /> :
            utility && <div className="w-full border-b px-3 py-1.5 sm:px-6">{utility}</div>)}
      </header>
   );
}
