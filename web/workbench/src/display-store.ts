import { create } from 'zustand';

interface Display {
   layout: 'list' | 'board';
   setLayout: (layout: Display['layout']) => void;
   hidePassed: boolean;
   setHidePassed: (hidePassed: boolean) => void;
   collapsed: ReadonlySet<string>;
   toggleLane: (id: string) => void;
}

export const useDisplay = create<Display>((set) => ({
   layout: 'board',
   setLayout: (layout) => set({ layout }),
   hidePassed: true,
   setHidePassed: (hidePassed) => set({ hidePassed }),
   collapsed: new Set(),
   toggleLane: (id) => set(({ collapsed }) => {
      const next = new Set(collapsed);
      if (!next.delete(id)) next.add(id);
      return { collapsed: next };
   }),
}));
