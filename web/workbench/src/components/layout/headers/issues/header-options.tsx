import { useLocale } from '@/locale-provider';
import { responsibleLabel } from '@/board-data';
import { phases, type BoardPage, type Filters } from '@/board-model';
import type { DisplayCollection } from '@/display-preferences';
import { DisplayOptions, LayoutShortcuts } from './display-options';
import { Filter } from './filter';

export default function HeaderOptions({ filters, options, onFilter, collection, displayContent, insightsControl, utility }: {
   filters: Filters;
   options?: BoardPage['filters'];
   onFilter: (filters: Filters) => void;
   collection: DisplayCollection;
   displayContent?: React.ReactNode;
   insightsControl?: React.ReactNode;
   utility?: React.ReactNode;
}) {
   const { t } = useLocale();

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
         <div className="flex items-center gap-1.5">
            {utility}
            <LayoutShortcuts collection={collection} />
            {insightsControl}
            <DisplayOptions collection={collection} phaseFiltered={Boolean(filters.display_phase)}>{displayContent}</DisplayOptions>
         </div>
      </div>
   );
}
