import { create } from 'zustand';
import { defaultDisplay, type DisplayPreferences } from './insights-data';

interface Display extends DisplayPreferences {
   setPreferences: (value: Partial<DisplayPreferences>) => void;
   setLayout: (layout: Display['layout']) => void;
   setHidePassed: (hidePassed: boolean) => void;
   collapsed: ReadonlySet<string>;
   toggleLane: (id: string) => void;
}

export const useDisplay = create<Display>((set) => ({
   ...defaultDisplay,
   setPreferences: (value) => set(value),
   setLayout: (layout) => set({ layout }),
   setHidePassed: (hide_passed) => set({ hide_passed }),
   collapsed: new Set(),
   toggleLane: (id) => set(({ collapsed }) => {
      const next = new Set(collapsed);
      if (!next.delete(id)) next.add(id);
      return { collapsed: next };
   }),
}));
