import { LayoutGrid, LayoutList, SlidersHorizontal } from 'lucide-react';
import { phases, type BoardPage, type Filters } from '@/board-model';
import { Button } from '@/components/ui/button';
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover';
import { Tabs, TabsList, TabsTrigger } from '@/components/ui/tabs';
import { useDisplay } from '@/display-store';
import { Filter } from './filter';

const phaseOptions = phases.map(([id, label]) => ({ id, label }));

export default function HeaderOptions({ filters, options, onFilter, showLayout }: {
   filters: Filters;
   options?: BoardPage['filters'];
   onFilter: (filters: Filters) => void;
   showLayout: boolean;
}) {
   const { layout, setLayout, hidePassed, setHidePassed } = useDisplay();

   return (
      <div className="flex w-full flex-wrap items-center justify-between gap-2 border-b px-3 py-2 sm:px-6">
         <div className="flex flex-wrap gap-1.5">
            <Filter label="全部项目" value={filters.project_id} options={options?.projects ?? []}
               onChange={(project_id) => onFilter({ ...filters, project_id })} />
            <Filter label="全部阶段" value={filters.display_phase} options={phaseOptions}
               onChange={(display_phase) => onFilter({ ...filters, display_phase })} />
            {(!!options?.responsible?.length || filters.responsible) &&
               <Filter label="全部责任方" value={filters.responsible} options={options?.responsible ?? []}
                  onChange={(responsible) => onFilter({ ...filters, responsible })} />}
            {(!!options?.nodes?.length || filters.node) &&
               <Filter label="全部节点" value={filters.node} options={options?.nodes ?? []}
                  onChange={(node) => onFilter({ ...filters, node })} />}
         </div>
         {showLayout && <div className="flex items-center gap-1.5">
            <Tabs value={layout} onValueChange={(value) => setLayout(value === 'list' ? 'list' : 'board')}>
               <TabsList className="h-7 p-0.5" aria-label="布局">
                  <TabsTrigger value="list" className="text-xs">
                     <LayoutList className="size-3.5" />列表
                  </TabsTrigger>
                  <TabsTrigger value="board" className="text-xs">
                     <LayoutGrid className="size-3.5" />看板
                  </TabsTrigger>
               </TabsList>
            </Tabs>
            <Popover>
               <PopoverTrigger asChild>
                  <Button variant="outline" size="xs">
                     <SlidersHorizontal className="size-3.5" />显示
                  </Button>
               </PopoverTrigger>
               <PopoverContent align="end" className="w-56 p-3">
                  <label className="flex items-center gap-2 text-sm">
                     <input type="checkbox" checked={hidePassed} onChange={(event) => setHidePassed(event.target.checked)} />
                     折叠已通过项
                  </label>
               </PopoverContent>
            </Popover>
         </div>}
      </div>
   );
}
