import { isTemporalSort, type Card, type Lane } from './board-model.ts';
import type { BrowserDisplay } from './display-preferences.ts';
import { cardOrder } from '../data/insights-data.ts';

export const ENDED_COLUMN_COLLAPSE_THRESHOLD = 10;

export function endedColumn<T>(items: T[], expanded: boolean) {
   const overflow = Math.max(0, items.length - ENDED_COLUMN_COLLAPSE_THRESHOLD);
   return {
      visible: overflow && !expanded ? items.slice(0, ENDED_COLUMN_COLLAPSE_THRESHOLD) : items,
      overflow,
   };
}

interface DisplaySection {
   key: string | null;
   lane?: Lane;
   cards: Card[];
}

export function displayPage(groups: Lane[], display: BrowserDisplay, inbox: boolean, selectedPhase?: string, locale = 'zh-CN') {
   const { group_by, sort, hide_passed, show_children } = display;
   const localSort = sort !== 'authority' && !isTemporalSort(sort);
   const compare = (a: Card, b: Card) => cardOrder(a, b, sort, locale);
   const collapsePassed = hide_passed && !inbox && !selectedPhase;
   const showMembers = inbox || show_children;
   const ordered = localSort ? [...groups].sort((a, b) => compare(a.root, b.root)) : groups;
   let collapsedCount = 0;
   const parentSummaries = new Map<string, Lane['summary']>();
   const lanes = ordered.map((lane) => {
      let cards = lane.cards;
      if (!inbox && lane.kind === 'parent' && lane.root_matched !== false) {
         parentSummaries.set(lane.root.task_ref ?? lane.root.task_id, lane.summary);
         cards = [lane.root, ...cards];
      }
      cards = cards.filter((card) => {
         if (!showMembers && card.kind === 'child') return false;
         if (!collapsePassed || card.display_phase !== 'passed') return true;
         collapsedCount++;
         return false;
      });
      if (localSort) cards.sort(compare);
      return { lane, cards };
   });
   const cards = lanes.flatMap((lane) => lane.cards);
   if (localSort) cards.sort(compare);
   let sections: DisplaySection[] = [{ key: null, cards }];
   if (group_by === 'parent') {
      sections = lanes.flatMap(({ lane, cards }) => {
         if (!cards.length) return [];
         return [{ key: lane.kind === 'parent' ? lane.root_task_ref ?? lane.root_task_id : null, lane, cards }];
      });
   }
   if (group_by === 'project' || group_by === 'responsible') {
      const byKey = new Map<string, Card[]>();
      for (const card of cards) {
         const key = (group_by === 'project' ? card.project_id : card.responsible) || '';
         const section = byKey.get(key);
         if (section) section.push(card);
         else byKey.set(key, [card]);
      }
      sections = [...byKey].map(([key, cards]) => ({ key, cards }));
   }
   return { cards, sections, ordered, parentSummaries, showMembers, collapsedCount };
}
