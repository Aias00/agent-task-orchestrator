import { messages } from './messages.ts';

export const locales = ['en', 'zh-CN'] as const;
export type Locale = typeof locales[number];
export const localeStorageKey = 'ato.workbench.locale';

export function isLocale(value: unknown): value is Locale {
   return value === 'en' || value === 'zh-CN';
}

export function chooseLocale(saved: string | null | undefined, languages: readonly string[]): Locale {
   if (isLocale(saved)) return saved;
   for (const language of languages) {
      const primary = language.toLowerCase().split('-')[0];
      if (primary === 'zh') return 'zh-CN';
      if (primary === 'en') return 'en';
   }
   return 'en';
}

export type MessageKey = keyof typeof messages;
type Values = Record<string, string | number | null | undefined | false>;

export function translator(locale: Locale) {
   const index = locale === 'en' ? 0 : 1;
   const numbers = new Intl.NumberFormat(locale);
   // Keep substitutions opaque. Their contents may include braces or match a UI label.
   return (key: MessageKey, values?: Values): string => messages[key][index].replaceAll(/\{(\w+)\}/g, (_, name: string) => {
      const value = values?.[name];
      if (typeof value === 'number') return numbers.format(value);
      return value || '';
   });
}

export type Translate = ReturnType<typeof translator>;

export function localizedLabel(labels: Partial<Record<string, MessageKey>>, value: string, t: Translate) {
   const key = Object.hasOwn(labels, value) ? labels[value] : undefined;
   return key ? t(key) : value;
}

export function listLabel(values: readonly string[], locale: Locale) {
   return values.join(locale === 'zh-CN' ? '、' : ', ');
}

export function timeLabel(value: number | string | null | undefined, locale: Locale, t: Translate) {
   if (value == null) return t('unknown');
   const date = new Date(typeof value === 'number' ? value * 1000 : value);
   return Number.isNaN(date.getTime()) ? t('unknown') : date.toLocaleString(locale);
}

export interface Notice {
   key: MessageKey;
   values?: Values;
}

export function notice(key: MessageKey, values?: Values): Notice {
   return { key, values };
}

export class WorkbenchError extends Error {
   readonly messageKey: MessageKey;

   constructor(messageKey: MessageKey) {
      super(messages[messageKey][0]);
      this.messageKey = messageKey;
   }
}

export function errorNotice(error: unknown, fallback: MessageKey): Notice {
   return notice(error instanceof WorkbenchError ? error.messageKey : fallback);
}
