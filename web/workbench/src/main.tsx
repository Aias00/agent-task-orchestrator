import { useCallback, useEffect, useState } from 'react';
import { createRoot } from 'react-dom/client';
import { createHTTPData, isAccessDenied } from './data/board-data';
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
   const [ended, setEnded] = useState(false);
   const session = meta('ato-board-session');
   const onSessionEnd = useCallback(() => setEnded(true), []);
   const { t } = useLocale();
   if (ended) return <p role="alert"><span>{t('signInRequired')}</span> <a href={location.href}>{t('refreshTask')}</a></p>;
   try {
      const { base, api } = mountPaths(origin, import.meta.url, meta('ato-board-base'), meta('ato-api-base'));
      const actions = meta('ato-board-actions') === 'true';
      const controlMeta = meta('ato-board-control');
      const answerMeta = meta('ato-board-answer');
      return <BoundWorkbench api={api} session={session} onSessionEnd={onSessionEnd} base={base} actions={actions}
         canControl={controlMeta ? controlMeta === 'true' : actions}
         canAnswer={answerMeta ? answerMeta === 'true' : actions}
         readViews={meta('ato-board-read-views') === 'true'} saveViews={meta('ato-board-save-views') === 'true'}
         submit={meta('ato-board-submit') === 'true'} cluster={meta('ato-board-cluster') === 'true'} validate={meta('ato-board-validate') === 'true'} />;
   } catch (error) {
      return <MountError error={error} />;
   }
}

function BoundWorkbench({ api, session, onSessionEnd, ...props }: React.ComponentProps<typeof Workbench> & {
   api?: string; session?: string; onSessionEnd: () => void;
}) {
   const [data] = useState(() => api ? createHTTPData(api, fetch, session, onSessionEnd) : undefined);
   useEffect(() => {
      if (!session || !data) return;
      const abort = new AbortController();
      // A login in another tab can replace the Cookie without a navigation here.
      // Ask the server to confirm this page, never trust a peer's message.
      const check = () => {
         void data.readCapabilities(abort.signal).catch(error => {
            if (!abort.signal.aborted && isAccessDenied(error) && error.status === 403) onSessionEnd();
         });
      };
      const channel = typeof BroadcastChannel !== 'undefined' ? new BroadcastChannel('ato-workbench-login') : undefined;
      channel?.addEventListener('message', check);
      channel?.postMessage('check');
      window.addEventListener('focus', check);
      window.addEventListener('pageshow', check);
      return () => {
         abort.abort();
         channel?.close();
         window.removeEventListener('focus', check);
         window.removeEventListener('pageshow', check);
      };
   }, [data, session, onSessionEnd]);
   return <Workbench {...props} data={data} />;
}

createRoot(document.getElementById('root')!).render(<ErrorBoundary>
   <link rel="icon" type="image/png" sizes="32x32" href={favicon} />
   <LocaleProvider><Board /></LocaleProvider>
</ErrorBoundary>);
