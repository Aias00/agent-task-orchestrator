import { lazy, Suspense, useState } from 'react';
import { GitFork } from 'lucide-react';
import type { Target } from '@/model/board-model';
import type { WorkbenchData } from '@/data/board-data';
import type { TaskDetail } from '@/data/task-data';
import { useLocale } from '@/i18n/locale-provider';
import { ErrorBoundary } from '../error-boundary';
import { Button } from '@/components/ui/button';

const ExecutionTopology = lazy(() => import('./execution-topology').catch(() => ({ default: TopologyUnavailable })));

function TopologyUnavailable() {
   const { t } = useLocale();
   return <p role="status">{t('topologyUnavailable')}</p>;
}

export function TopologyEntry({ data, detail, target, linkFor }: {
   data: WorkbenchData; detail?: TaskDetail; target: Target; linkFor: (target: Target) => string;
}) {
   const { t } = useLocale();
   const [open, setOpen] = useState(false);
   return <div className="mb-4 space-y-2">
      <Button type="button" size="sm" variant="outline" aria-expanded={open} onClick={() => setOpen(!open)}>
         <GitFork aria-hidden="true" />{t('executionTopology')}
      </Button>
      {open && <ErrorBoundary fallback={<TopologyUnavailable />}><Suspense fallback={<p role="status">{t('loadingView')}</p>}>
         <ExecutionTopology data={data} detail={detail} root={target} linkFor={linkFor} />
      </Suspense></ErrorBoundary>}
   </div>;
}
