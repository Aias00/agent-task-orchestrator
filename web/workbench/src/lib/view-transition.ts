import { flushSync } from 'react-dom';

export function prefersReducedMotion(): boolean {
   return typeof window !== 'undefined' && window.matchMedia('(prefers-reduced-motion: reduce)').matches;
}

type ActiveViewTransition = {
   ready?: Promise<void>;
   updateCallbackDone?: Promise<void>;
   finished: Promise<void>;
   skipTransition?: () => void;
};

type ViewTransitionDocument = Document & {
   startViewTransition?: (update: () => void) => ActiveViewTransition;
};

let activeTransition: ActiveViewTransition | null = null;
let activeTransitionClass = '';

export function runViewTransition(className: string, update: () => void, origin?: { x: number; y: number }): void {
   if (typeof document === 'undefined' || prefersReducedMotion()) {
      update();
      return;
   }
   const doc = document as ViewTransitionDocument;
   if (typeof doc.startViewTransition !== 'function') {
      update();
      return;
   }
   const root = document.documentElement;
   if (activeTransition) {
      try {
         activeTransition.skipTransition?.();
      } catch {
         // Ignore already-finished transitions.
      }
      if (activeTransitionClass) root.classList.remove(activeTransitionClass);
      activeTransition = null;
      activeTransitionClass = '';
   }
   if (origin) {
      const endRadius = Math.hypot(
         Math.max(origin.x, window.innerWidth - origin.x),
         Math.max(origin.y, window.innerHeight - origin.y),
      );
      root.style.setProperty('--vt-x', `${origin.x}px`);
      root.style.setProperty('--vt-y', `${origin.y}px`);
      root.style.setProperty('--vt-r', `${endRadius}px`);
   }
   root.classList.add(className);
   activeTransitionClass = className;
   try {
      const transition = doc.startViewTransition(() => {
         flushSync(update);
      });
      activeTransition = transition;
      transition.ready?.catch(() => {});
      transition.updateCallbackDone?.catch(() => {});
      void transition.finished.catch(() => {}).finally(() => {
         if (activeTransition === transition) {
            activeTransition = null;
            activeTransitionClass = '';
         }
         root.classList.remove(className);
      });
   } catch {
      activeTransition = null;
      activeTransitionClass = '';
      root.classList.remove(className);
      update();
   }
}
