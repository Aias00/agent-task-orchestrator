import { useEffect, useRef, useState } from 'react';
import type { MouseEvent } from 'react';
import { flushSync } from 'react-dom';
import type { Translate } from '@/locale';

export * from './github-logic';

export function newIdempotencyKey(): string {
   if (typeof crypto !== 'undefined' && 'randomUUID' in crypto) return crypto.randomUUID();
   return `${Date.now()}-${Math.random().toString(36).slice(2)}`;
}

export function relativeTime(iso: string, t: Translate): string {
   if (!iso) return '';
   const time = new Date(iso).getTime();
   if (Number.isNaN(time)) return '';
   const minutes = Math.floor(Math.max(0, Date.now() - time) / 60000);
   if (minutes < 1) return t('ghJustNow');
   if (minutes < 60) return t('ghMinutesAgo', { count: minutes });
   const hours = Math.floor(minutes / 60);
   if (hours < 24) return t('ghHoursAgo', { count: hours });
   const days = Math.floor(hours / 24);
   if (days < 30) return t('ghDaysAgo', { count: days });
   if (days < 365) return t('ghMonthsAgo', { count: Math.floor(days / 30) });
   return t('ghYearsAgo', { count: Math.floor(days / 365) });
}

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

export function useAnimatedNumber(target: number, duration = 280): number {
   const [display, setDisplay] = useState(target);
   const previous = useRef(target);

   useEffect(() => {
      const from = previous.current;
      previous.current = target;
      if (from === target || typeof window === 'undefined' || prefersReducedMotion()) {
         setDisplay(target);
         return;
      }
      let frame = 0;
      const start = performance.now();
      const tick = (now: number) => {
         const progress = Math.min(1, (now - start) / duration);
         const eased = 1 - Math.pow(1 - progress, 3);
         setDisplay(Math.round(from + (target - from) * eased));
         if (progress < 1) frame = requestAnimationFrame(tick);
      };
      frame = requestAnimationFrame(tick);
      return () => cancelAnimationFrame(frame);
   }, [target, duration]);

   return display;
}

export function trackCardSpotlight(event: MouseEvent<HTMLElement>): void {
   const rect = event.currentTarget.getBoundingClientRect();
   event.currentTarget.style.setProperty('--cx', `${event.clientX - rect.left}px`);
   event.currentTarget.style.setProperty('--cy', `${event.clientY - rect.top}px`);
}
