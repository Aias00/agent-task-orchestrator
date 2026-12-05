import type { View } from './board-routes.ts';
import { cardProperties, defaultDisplay, type DisplayPreferences } from './insights-data.ts';

export const displayStorageKey = 'ato.workbench.display.v1';
export const displayCollections = ['board', 'project', 'standalone', 'inbox'] as const;
export type DisplayCollection = (typeof displayCollections)[number];

export const localCardProperties = [
   ['run_id', 'cardRunID'], ['last_observed_at', 'lastObserved'],
] as const;

export interface BrowserDisplay extends Omit<DisplayPreferences, 'group_by' | 'sort'> {
   sort: DisplayPreferences['sort'] | 'project' | 'responsible';
   group_by: DisplayPreferences['group_by'] | 'project' | 'responsible';
   show_children: boolean;
   local_properties: (typeof localCardProperties)[number][0][];
}

export function displayCollection(view: View, project?: string): DisplayCollection {
   if (view === 'inbox' || view === 'standalone') return view;
   return project ? 'project' : 'board';
}

export function defaultBrowserDisplay(collection: DisplayCollection): BrowserDisplay {
   return {
      ...defaultDisplay,
      layout: collection === 'inbox' ? 'list' : defaultDisplay.layout,
      show_children: true,
      local_properties: [],
   };
}

type StoredDisplays = Partial<Record<DisplayCollection, BrowserDisplay>>;
type DisplayStorage = Pick<Storage, 'getItem' | 'setItem'>;

function record(value: unknown): Record<string, unknown> {
   return value && typeof value === 'object' && !Array.isArray(value) ? value as Record<string, unknown> : {};
}

function properties<T extends string>(value: unknown, allowed: readonly T[], fallback: T[] = []) {
   return Array.isArray(value) ? allowed.filter((key) => value.includes(key)) : fallback;
}

function normalizeDisplay(value: unknown, collection: DisplayCollection): BrowserDisplay {
   const defaults = defaultBrowserDisplay(collection);
   const { layout, hide_passed, group_by, sort, show_children, ...rest } = record(value);
   return {
      layout: layout === 'list' || layout === 'board' ? layout : defaults.layout,
      hide_passed: typeof hide_passed === 'boolean' ? hide_passed : defaults.hide_passed,
      group_by: group_by === 'parent' || group_by === 'project' || group_by === 'responsible' ? group_by : defaults.group_by,
      sort: sort === 'title' || sort === 'recent' || sort === 'project' || sort === 'responsible' ? sort : defaults.sort,
      show_children: typeof show_children === 'boolean' ? show_children : defaults.show_children,
      properties: properties(rest.properties, cardProperties.map(([id]) => id), defaults.properties),
      local_properties: properties(rest.local_properties, localCardProperties.map(([id]) => id)),
   };
}

export function readDisplays(storage: DisplayStorage | undefined): StoredDisplays {
   try {
      const raw = storage?.getItem(displayStorageKey);
      const stored = raw ? record(JSON.parse(raw)) : {};
      const displays: StoredDisplays = {};
      for (const collection of displayCollections) {
         if (Object.hasOwn(stored, collection)) displays[collection] = normalizeDisplay(stored[collection], collection);
      }
      return displays;
   } catch {
      return {};
   }
}

export function writeDisplays(storage: DisplayStorage | undefined, displays: StoredDisplays) {
   try {
      storage?.setItem(displayStorageKey, JSON.stringify(displays));
   } catch {
      // Display remains usable for the current page with storage disabled or full.
   }
}

export function namedDisplay({ layout, hide_passed, group_by, sort, properties }: BrowserDisplay): DisplayPreferences | undefined {
   if (group_by === 'project' || group_by === 'responsible' || sort === 'project' || sort === 'responsible') return;
   return { layout, hide_passed, group_by, sort, properties };
}
