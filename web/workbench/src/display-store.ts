import { create } from 'zustand';
import { defaultBrowserDisplay, readDisplays, writeDisplays, type BrowserDisplay, type DisplayCollection } from './display-preferences.ts';

function browserStorage() {
   try {
      return typeof window === 'undefined' ? undefined : window.localStorage;
   } catch {
      return undefined;
   }
}

type DisplayState = ReturnType<typeof readDisplays>;
const useDisplayStore = create<DisplayState>(() => readDisplays(browserStorage()));
useDisplayStore.subscribe((displays) => writeDisplays(browserStorage(), displays));

export function changeDisplay(collection: DisplayCollection, patch: Partial<BrowserDisplay>) {
   useDisplayStore.setState((state) => ({
      [collection]: { ...(state[collection] ?? defaultBrowserDisplay(collection)), ...patch },
   }));
}

export function resetDisplay(collection: DisplayCollection) {
   useDisplayStore.setState((state) => {
      const next = { ...state };
      delete next[collection];
      return next;
   }, true);
}

export function useDisplay(collection: DisplayCollection) {
   return useDisplayStore((state) => state[collection]) ?? defaultBrowserDisplay(collection);
}
