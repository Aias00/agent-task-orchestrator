import { localizedLabel, type MessageKey } from '@/i18n/locale';
import { useLocale } from '@/i18n/locale-provider';
import { Box } from 'lucide-react';
import { responsibleLabel } from '@/data/board-data';
import { hostCheckProgress, type Card } from '@/model/board-model';
import { PhaseBadge } from '../board/issue-grid';

function Section({ title, children }: { title: string; children: React.ReactNode }) {
   return (
      <section>
         <h3 className="mb-2 text-xs font-medium text-muted-foreground">{title}</h3>
         {children}
      </section>
   );
}

const reviewStatuses: Partial<Record<string, MessageKey>> = {
   not_applicable: 'notApplicable', pending: 'pending', passed: 'phasePassed', unknown: 'unknown',
};

const deliveryStatuses: Partial<Record<string, MessageKey>> = {
   pending: 'noticeQueued', claimed: 'noticeQueued', sent: 'noticeSent', unknown: 'noticeUnknown',
   unsupported: 'noticeUnavailable', muted: 'noticeMuted', cancelled: 'noticeCancelled', available: 'noticeAvailable', not_queued: 'noticeNotQueued',
};
const deliveryDestinations: Partial<Record<string, MessageKey>> = {
   origin_codex: 'noticeOriginCodex', codex: 'noticeBoundCodex', feishu: 'noticeFeishu',
   workbench: 'inbox', workbench_inbox: 'inbox',
};
const deliveryReasons: Partial<Record<string, MessageKey>> = {
   NO_ORIGIN_DESTINATION: 'noticeNoOrigin', INVALID_NOTICE_TARGET: 'noticeInvalidTarget',
   NOTIFICATIONS_DISABLED: 'noticeDisabled', REPOSITORY_MUTED: 'noticeRepositoryMuted',
   ORIGIN_PREFERRED: 'noticeOriginPreferred', NOTICE_NOT_QUEUED: 'noticeNotQueued',
   AWAITING_OBSERVER: 'noticeAwaitingObserver',
};

export function CardProperties({ card, parentHref }: { card: Card; parentHref?: string }) {
   const { t, formatTime, formatList } = useLocale();
   const host = hostCheckProgress(card, t, formatList);
   const notice = card.intervention_notice;
   const expiredNotice = notice?.expires_at && Date.parse(notice.expires_at) <= Date.now();
   const fields = [
      [t('responsible'), card.responsible && responsibleLabel(card.responsible, t)], [t('taskNode'), card.node],
      [t('task'), card.task_id], [t('rawStatus'), card.raw_status],
      [t('run'), card.run_id], [t('generation'), card.generation], [t('product'), card.product_id],
      [t('assignedNode'), host?.assignee], [t('latestProgress'), host && [host.lastProgress, host.progressAt && formatTime(host.progressAt)].filter(Boolean).join(' · ')],
      [t('independentHostReceipt'), host?.hostReceipt], [t('failedHostCriteria'), host?.failedCriteria], [t('missingEvidence'), host?.missing],
      [t('review'), card.review && localizedLabel(reviewStatuses, card.review, t)],
      [t('phaseReason'), card.reason], [t('rawReason'), card.raw_reason], [t('activity'), card.activity],
      [t('worker'), card.active_worker == null ? t('unknown') : card.active_worker ? t('active') : t('inactive')],
      [t('taskCreated'), formatTime(card.created_at)], [t('taskUpdated'), formatTime(card.updated_at)],
      [t('phaseSince'), formatTime(card.phase_since)], [t('lastObserved'), formatTime(card.last_observed_at)],
   ];

   return (
      <dl className="grid grid-cols-[auto_1fr] gap-x-3 gap-y-2 text-xs">
         <dt className="text-muted-foreground">{t('executionPhase')}</dt>
         <dd><PhaseBadge phase={card.display_phase} detail={host?.phase} /></dd>
         {card.root_task_id !== card.task_id && <>
            <dt className="text-muted-foreground">{t('rootTask')}</dt>
            <dd className="break-all">
               {parentHref ? <a href={parentHref} className="underline underline-offset-2">{card.root_task_id}</a> : card.root_task_id}
            </dd>
         </>}
         {fields.map(([label, value]) => value != null && value !== '' && (
            <div key={label} className="contents">
               <dt className="text-muted-foreground">{label}</dt>
               <dd className="break-all">{value}</dd>
            </div>
         ))}
         {notice && <>
            <dt className="text-muted-foreground">{t(notice.event === 'stalled' && !expiredNotice ? 'noticeStalled' : 'noticeIntervention')}</dt>
            <dd className="space-y-2">
               <p className="break-all">intervention_notice · {notice.event}{notice.occurrence && ' · ' + notice.occurrence}
                  {notice.reason && ' · ' + notice.reason}
                  {notice.observed_at && ' · ' + formatTime(notice.observed_at)}
                  {expiredNotice && ' · ' + t('workerExpired')}
               </p>
               {notice.deliveries.map(({ destination, state, updated_at, reason, route_id }) => (
                  <div key={route_id ?? destination} className="break-words">
                     {[
                        localizedLabel(deliveryDestinations, destination, t), localizedLabel(deliveryStatuses, state, t),
                        reason && Object.hasOwn(deliveryReasons, reason) && deliveryReasons[reason] !== deliveryStatuses[state] &&
                           localizedLabel(deliveryReasons, reason, t),
                        formatTime(updated_at),
                     ].filter(Boolean).join(' · ')}
                     {route_id && <div className="font-mono text-muted-foreground" title={route_id}>{route_id.slice(0, 12)}</div>}
                  </div>
               ))}
               <p>{t('noticeReadUnknown')}</p>
               {notice.next_step && <p>{t(notice.deliveries.some(({ state }) => state === 'muted') ? 'noticeCheckPolicy' :
                  notice.deliveries.some(({ reason }) => reason === 'AWAITING_OBSERVER') ? 'noticeCheckObserver' : 'noticeBindDestination')}</p>}
            </dd>
         </>}
      </dl>
   );
}

export function IssuePropertiesPanel({ card, parentHref, children }: {
   card: Card; parentHref?: string; children?: React.ReactNode;
}) {
   const { t } = useLocale();
   return (
      <div className="flex flex-col gap-7">
         <Section title={t('currentSnapshot')}>
            <CardProperties card={card} parentHref={parentHref} />
         </Section>
         {card.project_id && <Section title={t('project')}>
            <div className="flex items-center gap-2 text-sm">
               <Box aria-hidden="true" className="size-4 shrink-0 text-muted-foreground" />
               <span className="break-all">{card.project_id}</span>
            </div>
         </Section>}
         {children}
      </div>
   );
}
