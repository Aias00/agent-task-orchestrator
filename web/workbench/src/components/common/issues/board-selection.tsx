import { useLocale } from '@/locale-provider';
import { useRef, useState, type PointerEvent, type ReactNode } from 'react';

interface SelectionBox {
   bounds: DOMRect;
   cards: Set<string>;
}

export function BoardSelection({ children }: { children: (selected: ReadonlySet<string>) => ReactNode }) {
   const { t } = useLocale();
   const gesture = useRef<{ id: number; x: number; y: number }>(null);
   const [box, setBox] = useState<SelectionBox>();
   const [selected, setSelected] = useState<Set<string>>(() => new Set());

   function begin(event: PointerEvent<HTMLDivElement>) {
      if (gesture.current || event.button !== 0 || event.pointerType === 'touch' ||
          (event.target as Element).closest('button, a')) return;
      const board = event.currentTarget;
      gesture.current = { id: event.pointerId, x: event.clientX, y: event.clientY };
      board.focus({ preventScroll: true });
      board.setPointerCapture(event.pointerId);
      event.preventDefault();
   }

   function measure(event: PointerEvent<HTMLDivElement>): SelectionBox | undefined {
      const start = gesture.current;
      const board = event.currentTarget;
      if (!start || start.id !== event.pointerId || Math.hypot(event.clientX - start.x, event.clientY - start.y) < 4) return;
      const viewport = board.getBoundingClientRect();
      const x = Math.max(viewport.left, Math.min(event.clientX, viewport.left + board.clientWidth));
      const y = Math.max(viewport.top, Math.min(event.clientY, viewport.top + board.clientHeight));
      const bounds = new DOMRect(Math.min(start.x, x), Math.min(start.y, y), Math.abs(x - start.x), Math.abs(y - start.y));
      const cards = new Set<string>();
      for (const card of board.querySelectorAll<HTMLButtonElement>('[data-board-card]')) {
         const rect = card.getBoundingClientRect();
         const stack = card.closest('[data-board-card-stack]')!.getBoundingClientRect();
         if (Math.max(rect.left, stack.left, bounds.left) < Math.min(rect.right, stack.right, bounds.right) &&
             Math.max(rect.top, stack.top, bounds.top) < Math.min(rect.bottom, stack.bottom, bounds.bottom)) {
            cards.add(card.dataset.boardCard!);
         }
      }
      return { bounds, cards };
   }

   function cancel() {
      gesture.current = null;
      setBox(undefined);
   }

   return (
      <div className="min-h-0 flex-1 overflow-x-auto" role="region" aria-label={t('phaseBoard')} tabIndex={0}
         onPointerDown={begin}
         onPointerMove={(event) => {
            if (gesture.current?.id === event.pointerId) setBox(measure(event));
         }}
         onPointerUp={(event) => {
            if (gesture.current?.id !== event.pointerId) return;
            setSelected(measure(event)?.cards ?? new Set());
            cancel();
         }}
         onLostPointerCapture={cancel}
         onKeyDown={(event) => {
            if (event.key !== 'Escape') return;
            const pointer = gesture.current?.id;
            if (pointer != null && event.currentTarget.hasPointerCapture(pointer)) {
               event.currentTarget.releasePointerCapture(pointer);
            }
            cancel();
            setSelected(new Set());
         }}>
         {children(box?.cards ?? selected)}
         {box && <div aria-hidden="true" className="pointer-events-none fixed z-20 border border-indigo-500 bg-indigo-500/15 dark:border-indigo-400"
            style={{ left: box.bounds.x, top: box.bounds.y, width: box.bounds.width, height: box.bounds.height }} />}
      </div>
   );
}
