import { useRef, useState } from 'react';
import { Filter as FilterIcon, FilterX } from 'lucide-react';
import { useLocale } from '@/i18n/locale-provider';
import { responsibleLabel } from '@/data/board-data';
import { activeFilterCount } from '@/model/board-routes';
import { Button } from '@/components/ui/button';
import { isTemporalSort, phases, type BoardPage, type BoardSort, type Filters } from '@/model/board-model';
import type { DisplayCollection } from '@/model/display-preferences';
import { DisplayOptions, LayoutShortcuts, SortOptions } from './display-options';
import { Filter } from './filter';

export default function HeaderOptions({ filters, options, onFilter, onSort, onResetSort, sort, collection, displayContent, insightsControl, utility }: {
   filters: Filters;
   options?: BoardPage['filters'];
   onFilter: (filters: Filters) => void;
   sort: BoardSort;
   onSort: (sort: BoardSort) => void;
   onResetSort: () => void;
   collection: DisplayCollection;
   displayContent?: React.ReactNode;
   insightsControl?: React.ReactNode;
   utility?: React.ReactNode;
}) {
   const { t } = useLocale();
   const projectFilter = useRef<HTMLButtonElement>(null);
   const [mobileFiltersOpen, setMobileFiltersOpen] = useState(false);
   const count = activeFilterCount(filters);

   function clearFilters() {
      // Leaving a project can switch to a different stored sort preference.
      onFilter({ assigned_to_me: filters.assigned_to_me, sort: collection === 'project' ? sort : filters.sort });
      projectFilter.current?.focus();
   }

   return (
      <div className="flex w-full flex-wrap items-center justify-between gap-2 min-h-10 border-b px-3 py-1.5 sm:px-6">
         <div className="flex items-center gap-1.5 sm:hidden">
            <Button type="button" size="xs" variant={mobileFiltersOpen || count > 0 ? 'secondary' : 'outline'}
               aria-expanded={mobileFiltersOpen} onClick={() => setMobileFiltersOpen((open) => !open)}>
               <FilterIcon aria-hidden="true" className="size-3.5" />{t('toggleFilters')}{count > 0 ? ` (${count})` : ''}
            </Button>
            {count > 0 && <Button type="button" size="xs" variant="ghost" className="text-xs" onClick={clearFilters}>
               <FilterX aria-hidden="true" className="size-3.5" />{t('clearFilters', { count })}
            </Button>}
         </div>
         <div className={`${mobileFiltersOpen ? 'flex w-full' : 'hidden'} flex-wrap gap-1.5 sm:flex sm:w-auto`}>
            <Filter ref={projectFilter} label={t('allProjects')} value={filters.project_id} options={options?.projects ?? []}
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
            {count > 0 && <Button type="button" size="xs" variant="ghost" className="hidden text-xs sm:inline-flex" onClick={clearFilters}>
               <FilterX aria-hidden="true" className="size-3.5" />{t('clearFilters', { count })}
            </Button>}
         </div>
         <div className="flex min-w-0 flex-wrap items-center gap-1.5">
            {utility}
            <SortOptions sort={sort} onSort={onSort} />
            <LayoutShortcuts collection={collection} />
            {insightsControl}
            <DisplayOptions collection={collection} sort={sort} onSort={onSort} phaseFiltered={Boolean(filters.display_phase)} onResetSort={onResetSort}>{displayContent}</DisplayOptions>
         </div>
         {sort !== 'authority' && <p id="task-sort-scope" className="basis-full text-xs text-muted-foreground">
            {t(isTemporalSort(sort) ? 'taskSortScope' : 'sortCurrentPage')}
         </p>}
      </div>
   );
}
