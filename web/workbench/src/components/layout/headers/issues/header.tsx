import { useLocale } from '@/locale-provider';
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
   const { t } = useLocale();
   return (
      <header className="w-full flex flex-col items-center shrink-0">
         <HeaderNav title={title} search={filters.search ?? ''} onSearch={(search) => onFilter({ ...filters, search })} showSearch={!children}>
            <Button size="xs" variant="ghost" className="shrink-0" aria-label={t('refresh')} title={t('refresh')} onClick={onRefresh}>
               <RefreshCw aria-hidden="true" className="size-3.5" /><span className="hidden sm:inline">{t('refresh')}</span>
            </Button>
         </HeaderNav>
         {children ?? <HeaderOptions filters={filters} options={options} onFilter={onFilter} showLayout={showLayout}
            displayContent={displayContent} utility={utility} />}
      </header>
   );
}
