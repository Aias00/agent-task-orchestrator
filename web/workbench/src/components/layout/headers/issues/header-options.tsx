import { LayoutGrid, LayoutList, SlidersHorizontal } from 'lucide-react';
import { type BoardPage, type Filters } from '@/board-model';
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
   const { layout, setLayout, hide_passed, setHidePassed, group_by, sort, properties, setPreferences } = useDisplay();

   return (
      <div className="flex w-full flex-wrap items-center justify-between gap-2 min-h-10 border-b px-3 py-1.5 sm:px-6">
         <div className="flex flex-wrap gap-1.5">
            <Filter label="全部项目" value={filters.project_id} options={options?.projects ?? []}
               onChange={(project_id) => onFilter({ ...filters, project_id })} />
            <Filter label="全部阶段" value={filters.display_phase} options={options?.phases ?? []}
               onChange={(display_phase) => onFilter({ ...filters, display_phase })} />
            {(!!options?.responsible?.length || filters.responsible) &&
               <Filter label="全部责任方" value={filters.responsible} options={options?.responsible ?? []}
                  onChange={(responsible) => onFilter({ ...filters, responsible })} />}
            {(!!options?.nodes?.length || filters.node) &&
               <Filter label="全部节点" value={filters.node} options={options?.nodes ?? []}
                  onChange={(node) => onFilter({ ...filters, node })} />}
         </div>
         {(showLayout || displayContent || utility) && <div className="flex items-center gap-1.5">
            {utility}
            {showLayout && <Tabs value={layout} onValueChange={(value) => setLayout(value === 'list' ? 'list' : 'board')}>
               <TabsList className="h-7 p-0.5" aria-label="布局">
                  <TabsTrigger value="list" className="text-xs">
                     <LayoutList className="size-3.5" />列表
                  </TabsTrigger>
                  <TabsTrigger value="board" className="text-xs">
                     <LayoutGrid className="size-3.5" />看板
                  </TabsTrigger>
               </TabsList>
            </Tabs>}
            {(showLayout || displayContent) &&
            <Popover>
               <PopoverTrigger asChild>
                  <Button variant="ghost" size="xs">
                     <SlidersHorizontal className="size-3.5" />显示
                  </Button>
               </PopoverTrigger>
               <PopoverContent align="end" className="w-72 space-y-3 p-3">
                  {showLayout && <div className="space-y-2 text-xs">
                     <label className="flex items-center gap-2">
                        <input type="checkbox" checked={hide_passed} onChange={(event) => setHidePassed(event.target.checked)} />
                        折叠已通过项
                     </label>
                     <label className="flex items-center justify-between gap-2">分组
                        <select aria-label="分组" className="rounded border bg-background px-1 py-0.5" value={group_by}
                           onChange={(event) => setPreferences({ group_by: event.target.value === 'none' ? 'none' : 'parent' })}>
                           <option value="none">{layout === 'board' ? '连续看板' : '无分组'}</option><option value="parent">按父任务</option>
                        </select>
                     </label>
                     <label className="flex items-center justify-between gap-2">当前页排序
                        <select className="rounded border bg-background px-1 py-0.5" value={sort}
                           onChange={(event) => setPreferences({ sort: event.target.value as typeof sort })}>
                           <option value="authority">服务端顺序</option><option value="title">任务标题</option><option value="recent">最近观测</option>
                        </select>
                     </label>
                     <fieldset className="flex flex-wrap gap-2">
                        <legend className="mb-1">卡片属性</legend>
                        {cardProperties.map(([property, label]) => <label key={property} className="flex items-center gap-1">
                           <input type="checkbox" checked={properties.includes(property)} onChange={(event) => setPreferences({
                              properties: event.target.checked ? [...properties, property] : properties.filter((item) => item !== property),
                           })} />
                           {label}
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
