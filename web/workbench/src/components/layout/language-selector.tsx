import { ChevronDown } from 'lucide-react';
import { isLocale, locales } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';

export function LanguageSelector() {
   const { locale, setLocale, t } = useLocale();
   return (
      <label className="relative inline-flex shrink-0">
         <span className="sr-only">{t('language')}</span>
         <select className="h-8 cursor-pointer appearance-none rounded-md border bg-background py-0 pl-2 pr-6 text-xs focus-visible:outline-2 focus-visible:outline-ring"
            value={locale} onChange={(event) => { if (isLocale(event.target.value)) setLocale(event.target.value); }}>
            {locales.map((language) => <option key={language} lang={language} value={language}>
               {language === 'en' ? 'English' : '简体中文'}
            </option>)}
         </select>
         <ChevronDown aria-hidden="true" className="pointer-events-none absolute top-2.5 right-1.5 size-3" />
      </label>
   );
}
