import { createContext, useContext, useLayoutEffect, useMemo, useState, type ReactNode } from 'react';
import { chooseLocale, listLabel, localeStorageKey, timeLabel, translator, type Locale, type Notice } from './locale';

function initialLocale() {
   let saved: string | null = null;
   try {
      saved = window.localStorage.getItem(localeStorageKey);
   } catch {
      // The board still works when storage is unavailable.
   }
   return chooseLocale(saved, navigator.languages.length ? navigator.languages : [navigator.language]);
}

function applyLocale(locale: Locale) {
   document.documentElement.lang = locale;
   document.title = translator(locale)('appTitle');
}

const LocaleContext = createContext<ReturnType<typeof localeContext> | null>(null);

function localeContext(locale: Locale, setLocale: (locale: Locale) => void) {
   const t = translator(locale);
   const numbers = new Intl.NumberFormat(locale, { maximumSignificantDigits: 21 });
   return {
      locale, setLocale, t,
      formatNotice: (message: Notice) => t(message.key, message.values),
      formatTime: (value?: number | string | null) => timeLabel(value, locale, t),
      formatNumber: (value: number) => numbers.format(value),
      formatList: (values: readonly string[]) => listLabel(values, locale),
   };
}

export function LocaleProvider({ children }: { children: ReactNode }) {
   const [locale, setLocale] = useState(initialLocale);
   useLayoutEffect(() => applyLocale(locale), [locale]);
   const value = useMemo(() => localeContext(locale, (next) => {
      setLocale(next);
      try {
         window.localStorage.setItem(localeStorageKey, next);
      } catch {
         // Keep using the selected locale for the current page.
      }
   }), [locale]);
   return <LocaleContext.Provider value={value}>{children}</LocaleContext.Provider>;
}

export function useLocale() {
   const value = useContext(LocaleContext);
   if (!value) throw new Error('LocaleProvider is required.');
   return value;
}
