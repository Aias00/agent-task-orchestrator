import { useEffect, useRef, useState } from 'react';
import { prefersReducedMotion, runViewTransition } from '@/lib/view-transition';
import type { Translate } from '@/i18n/locale';

export * from './github-logic';
export { prefersReducedMotion, runViewTransition };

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
