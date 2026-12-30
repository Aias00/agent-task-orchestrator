import { useEffect, useState } from 'react';
import { BoardRequestError, isAccessDenied } from '@/data/board-data';
import { useLocale } from '@/i18n/locale-provider';
import { errorNotice, type Notice } from '@/i18n/locale';

export function useProjection<T>(read: (signal: AbortSignal) => Promise<T>, onDenied?: (error: unknown) => void) {
   const [result, setResult] = useState<{ read: typeof read; value?: T; error?: Notice }>();
   useEffect(() => {
      const request = new AbortController();
      read(request.signal).then(
         value => { if (!request.signal.aborted) setResult({ read, value }); },
         error => {
            if (request.signal.aborted) return;
            if (onDenied && isAccessDenied(error)) {
               onDenied(error);
               return;
            }
            const unavailable = error instanceof BoardRequestError &&
               (error.code === 'UNSUPPORTED_CAPABILITY' || error.status === 404 && !error.code);
            setResult({ read, error: unavailable ? { key: 'projectionUnavailable' } : errorNotice(error, 'projectionLoadFailed') });
         },
      );
      return () => request.abort();
   }, [read, onDenied]);
   return result?.read === read ? result : { value: undefined, error: undefined };
}

export function ProjectionStatus({ error }: { error?: Notice }) {
   const { t, formatNotice } = useLocale();
   return <p role="status" className="text-muted-foreground">{error ? formatNotice(error) : t('projectionLoading')}</p>;
}
