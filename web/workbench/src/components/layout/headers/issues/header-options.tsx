import { useLocale } from '@/locale-provider';
import { LayoutGrid, LayoutList, SlidersHorizontal } from 'lucide-react';
import { responsibleLabel } from '@/board-data';
import { phases, type BoardPage, type Filters } from '@/board-model';
import { Button } from '@/components/ui/button';
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover';
import { Tabs, TabsList, TabsTrigger } from '@/components/ui/tabs';
import { useDisplay } from '@/display-store';
import { cardProperties } from '@/insights-data';
import { Filter } from './filter';

export default function HeaderOptions({ filters, options, onFilter, showLayout, displayContent, utility }: {
   filters: Filters;
   options?: BoardPage['filters'];
   onFilter: (filters: Filters) => void;
   showLayout: boolean;
   displayContent?: React.ReactNode;
   utility?: React.ReactNode;
}) {
   const { t } = useLocale();
   const { layout, setLayout, hide_passed, setHidePassed, group_by, sort, properties, setPreferences } = useDisplay();

   return (
      <div className="flex w-full flex-wrap items-center justify-between gap-2 min-h-10 border-b px-3 py-1.5 sm:px-6">
         <div className="flex flex-wrap gap-1.5">
            <Filter label={t('allProjects')} value={filters.project_id} options={options?.projects ?? []}
               onChange={(project_id) => onFilter({ ...filters, project_id })} />
            <Filter label={t('allPhases')} value={filters.display_phase} options={options?.phases ?? []}
               formatLabel={(id, label) => {
                  const phase = phases.find(([phase]) => phase === id);
                  return phase ? t(phase[1]) : label;
               }}
               onChange={(display_phase) => onFilter({ ...filters, display_phase })} />
            {(!!options?.responsible?.length || filters.responsible) &&
               <Filter label={t('allResponsible')} value={filters.responsible} options={options?.responsible ?? []}
                  formatLabel={(id) => responsibleLabel(id, t)}
                  onChange={(responsible) => onFilter({ ...filters, responsible })} />}
            {(!!options?.nodes?.length || filters.node) &&
               <Filter label={t('allNodes')} value={filters.node} options={options?.nodes ?? []}
                  onChange={(node) => onFilter({ ...filters, node })} />}
         </div>
         {(showLayout || displayContent || utility) && <div className="flex items-center gap-1.5">
            {utility}
            {showLayout && <Tabs value={layout} onValueChange={(value) => setLayout(value === 'list' ? 'list' : 'board')}>
               <TabsList className="h-7 p-0.5" aria-label={t('layout')}>
                  <TabsTrigger value="list" className="text-xs">
                     <LayoutList className="size-3.5" />{t('list')}
                  </TabsTrigger>
                  <TabsTrigger value="board" className="text-xs">
                     <LayoutGrid className="size-3.5" />{t('board')}
                  </TabsTrigger>
               </TabsList>
            </Tabs>}
            {(showLayout || displayContent) &&
            <Popover>
               <PopoverTrigger asChild>
                  <Button variant="ghost" size="xs">
                     <SlidersHorizontal className="size-3.5" />{t('display')}
                  </Button>
               </PopoverTrigger>
               <PopoverContent align="end" className="w-72 space-y-3 p-3">
                  {showLayout && <div className="space-y-2 text-xs">
                     <label className="flex items-center gap-2">
                        <input type="checkbox" checked={hide_passed} onChange={(event) => setHidePassed(event.target.checked)} />
                        {t('collapsePassed')}
                     </label>
                     <label className="flex items-center justify-between gap-2">{t('groupBy')}
                        <select aria-label={t('groupBy')} className="rounded border bg-background px-1 py-0.5" value={group_by}
                           onChange={(event) => setPreferences({ group_by: event.target.value === 'none' ? 'none' : 'parent' })}>
                           <option value="none">{layout === 'board' ? t('continuousBoard') : t('noGrouping')}</option><option value="parent">{t('groupByParent')}</option>
                        </select>
                     </label>
                     <label className="flex items-center justify-between gap-2">{t('sortCurrentPage')}
                        <select className="rounded border bg-background px-1 py-0.5" value={sort}
                           onChange={(event) => setPreferences({ sort: event.target.value as typeof sort })}>
                           <option value="authority">{t('serverOrder')}</option><option value="title">{t('taskTitle')}</option><option value="recent">{t('lastObserved')}</option>
                        </select>
                     </label>
                     <fieldset className="flex flex-wrap gap-2">
                        <legend className="mb-1">{t('cardProperties')}</legend>
                        {cardProperties.map(([property, label]) => <label key={property} className="flex items-center gap-1">
                           <input type="checkbox" checked={properties.includes(property)} onChange={(event) => setPreferences({
                              properties: event.target.checked ? [...properties, property] : properties.filter((item) => item !== property),
                           })} />
                           {t(label)}
                        </label>)}
                     </fieldset>
                  </div>}
                  {displayContent}
               </PopoverContent>
            </Popover>}
         </div>}
      </div>
   );
}
