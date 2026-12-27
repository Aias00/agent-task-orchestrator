import { createRoot } from 'react-dom/client';
import { createHTTPData } from './data/board-data';
import { mountPaths } from './model/board-routes';
import { Workbench } from './workbench';
import { LocaleProvider, useLocale } from './i18n/locale-provider';
import { WorkbenchError } from './i18n/locale';
import { ErrorBoundary } from './components/error-boundary';
import favicon from '../ato-favicon.png';
import '@fontsource-variable/geist/wght.css';
import './theme.css';

const { origin } = window.location;
const meta = (name: string) => document.querySelector<HTMLMetaElement>('meta[name="' + name + '"]')?.content;
function MountError({ error }: { error: unknown }) {
   const { t } = useLocale();
   return <p role="alert" className="p-4 text-sm">{t(error instanceof WorkbenchError ? error.messageKey : 'invalidMountPath')}</p>;
}

function Board() {
   try {
      const { base, api } = mountPaths(origin, import.meta.url, meta('ato-board-base'), meta('ato-api-base'));
      const actions = meta('ato-board-actions') === 'true';
      const controlMeta = meta('ato-board-control');
      const answerMeta = meta('ato-board-answer');
      return <Workbench base={base} actions={actions}
         canControl={controlMeta ? controlMeta === 'true' : actions}
         canAnswer={answerMeta ? answerMeta === 'true' : actions}
         readViews={meta('ato-board-read-views') === 'true'} saveViews={meta('ato-board-save-views') === 'true'}
         submit={meta('ato-board-submit') === 'true'} cluster={meta('ato-board-cluster') === 'true'} validate={meta('ato-board-validate') === 'true'}
         data={api ? createHTTPData(api) : undefined} />;
   } catch (error) {
      return <MountError error={error} />;
   }
}

createRoot(document.getElementById('root')!).render(<ErrorBoundary>
   <link rel="icon" type="image/png" sizes="32x32" href={favicon} />
   <LocaleProvider><Board /></LocaleProvider>
</ErrorBoundary>);
