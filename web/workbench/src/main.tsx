import { createRoot } from 'react-dom/client';
import { createHTTPData } from './board-data';
import { mountPaths } from './board-routes';
import { Workbench } from './workbench';
import '@fontsource-variable/geist/wght.css';
import './theme.css';

const { origin } = window.location;
const meta = (name: string) => document.querySelector<HTMLMetaElement>('meta[name="' + name + '"]')?.content;
const { base, api } = mountPaths(origin, import.meta.url, meta('ato-board-base'), meta('ato-api-base'));
createRoot(document.getElementById('root')!).render(<Workbench base={base} actions={meta('ato-board-actions') === 'true'}
   data={api ? createHTTPData(api) : undefined} />);
