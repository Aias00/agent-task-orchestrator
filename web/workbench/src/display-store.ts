import { useSyncExternalStore } from 'react';
import { defaultBrowserDisplay, readDisplays, writeDisplays, type BrowserDisplay, type DisplayCollection } from './display-preferences.ts';

function browserStorage() {
   try {
      return typeof window === 'undefined' ? undefined : window.localStorage;
   } catch {
      return undefined;
   }
}

type DisplayState = ReturnType<typeof readDisplays>;
let state: DisplayState = readDisplays(browserStorage());
const listeners = new Set<() => void>();

function update(next: DisplayState) {
   state = next;
   writeDisplays(browserStorage(), state);
   for (const listener of listeners) listener();
}

function subscribe(listener: () => void) {
   listeners.add(listener);
   return () => { listeners.delete(listener); };
}

export function changeDisplay(collection: DisplayCollection, patch: Partial<BrowserDisplay>) {
   update({
      ...state,
      [collection]: { ...(state[collection] ?? defaultBrowserDisplay(collection)), ...patch },
   });
}

export function resetDisplay(collection: DisplayCollection) {
   const next = { ...state };
   delete next[collection];
   update(next);
}

export function useDisplay(collection: DisplayCollection) {
   return useSyncExternalStore(
      subscribe,
      () => state[collection],
      () => state[collection],
   ) ?? defaultBrowserDisplay(collection);
}
