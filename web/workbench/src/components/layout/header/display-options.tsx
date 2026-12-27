import { ArrowUpDown, ArrowUpNarrowWide, LayoutGrid, LayoutList, SlidersHorizontal } from 'lucide-react';
import { useLocale } from '@/i18n/locale-provider';
import { isBoardSort, temporalSorts, type BoardSort } from '@/model/board-model';
import { localCardProperties, type BrowserDisplay, type DisplayCollection } from '@/model/display-preferences';
import { changeDisplay, resetDisplay, useDisplay } from '@/model/display-store';
import { cardProperties } from '@/data/insights-data';
import { Button } from '@/components/ui/button';
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover';
import { Tabs, TabsList, TabsTrigger } from '@/components/ui/tabs';

const layouts = [['list', LayoutList], ['board', LayoutGrid]] as const;
const selectStyle = 'h-7 min-w-0 max-w-3/5 rounded-md border bg-background px-1.5 text-xs';

export function LayoutShortcuts({ collection }: { collection: DisplayCollection }) {
   const { t } = useLocale();
   const { layout } = useDisplay(collection);
   return <Tabs value={layout} onValueChange={(value) => changeDisplay(collection, { layout: value === 'list' ? 'list' : 'board' })}>
      <TabsList className="h-7 p-0.5" aria-label={t('layout')}>
         {layouts.map(([id, Icon]) => <TabsTrigger key={id} value={id} className="text-xs">
            <Icon aria-hidden="true" className="size-3.5" />{t(id)}
         </TabsTrigger>)}
      </TabsList>
   </Tabs>;
}

export function SortOptions({ sort, onSort, label }: { sort: BoardSort; onSort: (sort: BoardSort) => void; label?: string }) {
   const { t } = useLocale();
   return <label className="flex min-w-0 items-center gap-1.5 text-xs">
      <ArrowUpNarrowWide aria-hidden="true" className="size-3.5 shrink-0" />{t('sortTasks')}
      <select className="h-7 min-w-0 rounded-md border bg-background px-1.5 text-xs" value={sort}
         aria-label={label ?? t('sortTasks')} aria-describedby={sort !== 'authority' ? 'task-sort-scope' : undefined}
         onChange={(event) => {
            if (isBoardSort(event.target.value)) onSort(event.target.value);
         }}>
         <option value="authority">{t('serverOrder')}</option>
         <optgroup label={t('sortAcrossPages')}>
            {temporalSorts.map(([value, label]) => <option key={value} value={value}>{t(label)}</option>)}
         </optgroup>
         <optgroup label={t('sortCurrentPage')}>
            <option value="title">{t('taskTitle')}</option>
            <option value="recent">{t('lastObserved')}</option>
            <option value="project">{t('project')}</option>
            <option value="responsible">{t('responsible')}</option>
         </optgroup>
      </select>
   </label>;
}

function toggle<T>(values: T[], value: T) {
   return values.includes(value) ? values.filter((item) => item !== value) : [...values, value];
}

export function DisplayOptions({ collection, phaseFiltered, sort, onSort, onResetSort, children }: {
   collection: DisplayCollection; phaseFiltered: boolean; sort: BoardSort; onSort: (sort: BoardSort) => void; onResetSort: () => void; children?: React.ReactNode;
}) {
   const { t } = useLocale();
   const { layout, group_by, hide_passed, show_children, properties, local_properties } = useDisplay(collection);
   const update = (patch: Partial<BrowserDisplay>) => changeDisplay(collection, patch);
   const showChildrenControl = collection === 'board' || collection === 'project';

   return <Popover>
      <PopoverTrigger asChild>
         <Button variant="secondary" size="xs">
            <SlidersHorizontal aria-hidden="true" className="size-3.5" />{t('display')}
         </Button>
      </PopoverTrigger>
      <PopoverContent align="end" aria-label={t('display')}
         className="w-80 max-w-[var(--radix-popover-content-available-width)] max-h-[var(--radix-popover-content-available-height)] overflow-y-auto p-0 text-xs">
         <div className="p-3">
            <div role="group" aria-label={t('layout')} className="grid grid-cols-2 gap-1 rounded-md bg-accent/50 p-1">
               {layouts.map(([id, Icon]) => <Button key={id} size="xs" variant="ghost" aria-pressed={layout === id}
                  className="h-8 aria-pressed:bg-background aria-pressed:shadow-sm" onClick={() => update({ layout: id })}>
                  <Icon aria-hidden="true" className="size-3.5" />{t(id)}
               </Button>)}
            </div>
         </div>
         <div className="space-y-2.5 px-3 pb-3">
            <SortOptions sort={sort} onSort={onSort} label={t('displaySortOrder')} />
            <label className="flex items-center justify-between gap-2">
               <span className="flex items-center gap-1.5 text-muted-foreground"><ArrowUpDown aria-hidden="true" className="size-3.5" />{t('groupBy')}</span>
               <select aria-label={t('groupBy')} className={selectStyle} value={group_by}
                  onChange={(event) => update({ group_by: event.target.value as BrowserDisplay['group_by'] })}>
                  <option value="none">{t(layout === 'board' ? 'continuousBoard' : 'noGrouping')}</option>
                  <option value="parent">{t('groupByParent')}</option>
                  <option value="project">{t('groupByProject')}</option>
                  <option value="responsible">{t('groupByResponsible')}</option>
               </select>
            </label>
            {(group_by === 'project' || group_by === 'responsible') &&
               <p className="text-muted-foreground">{t('browserGrouping')}</p>}
         </div>
         {collection !== 'inbox' && <fieldset className="min-w-0 border-t px-3 pb-3">
            <legend className="px-1">{t('visibility')}</legend>
            <div className="space-y-2 pt-1">
               <label className="flex items-center justify-between gap-2 text-muted-foreground">
                  {t('collapsePassed')}
                  <input type="checkbox" className="accent-primary" checked={hide_passed}
                     disabled={phaseFiltered} onChange={(event) => update({ hide_passed: event.target.checked })} />
               </label>
               {phaseFiltered && <p className="text-muted-foreground">{t('phaseFilterVisibility')}</p>}
               {showChildrenControl && <label className="flex items-center justify-between gap-2 text-muted-foreground">
                  <span>{t('showSubtasks')} <span className="text-[10px]">· {t('thisBrowser')}</span></span>
                  <input type="checkbox" aria-label={t('showSubtasks')} className="accent-primary" checked={show_children}
                     onChange={(event) => update({ show_children: event.target.checked })} />
               </label>}
            </div>
         </fieldset>}
         <fieldset className="min-w-0 border-t px-3 pb-3">
            <legend className="px-1">{t('cardProperties')}</legend>
            <div className="flex flex-wrap gap-1.5 pt-1">
               {cardProperties.map(([id, label]) => <PropertyChip key={id} active={properties.includes(id)}
                  onClick={() => update({ properties: toggle(properties, id) })}>{t(label)}</PropertyChip>)}
            </div>
            <p className="mb-1 mt-2 text-muted-foreground">{t('thisBrowser')}</p>
            <div className="flex flex-wrap gap-1.5">
               {localCardProperties.map(([id, label]) => <PropertyChip key={id} active={local_properties.includes(id)}
                  onClick={() => update({ local_properties: toggle(local_properties, id) })}>{t(label)}</PropertyChip>)}
            </div>
         </fieldset>
         <div className="border-t px-3 py-2">
            <Button size="xs" variant="ghost" onClick={() => { resetDisplay(collection); onResetSort(); }}>{t('resetDisplay')}</Button>
         </div>
         {children && <div className="px-3 pb-3">{children}</div>}
      </PopoverContent>
   </Popover>;
}

function PropertyChip({ active, onClick, children }: { active: boolean; onClick: () => void; children: string }) {
   return <Button size="xs" variant={active ? 'secondary' : 'outline'} aria-pressed={active}
      className="h-6 px-2 font-normal" onClick={onClick}>{children}</Button>;
}
