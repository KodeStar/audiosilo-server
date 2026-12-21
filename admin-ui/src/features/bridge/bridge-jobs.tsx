import { useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { Link } from '@tanstack/react-router';
import { useTranslation } from 'react-i18next';
import { ChevronRight, ListChecks, X } from 'lucide-react';
import type { BridgeJob } from '@/api/types';
import { QueryError } from '@/components/query-error';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Card, CardHeader } from '@/components/ui/card';
import { NativeSelect } from '@/components/ui/native-select';
import { bookRoute } from '@/lib/book-route';
import { formatDateTime, formatNumber, formatRelative, formatTook } from '@/lib/format';
import { audibleJobReason, syncSummary, type SyncSummary } from '@/features/audible/audible-model';
import { fetchReason, librivoxProject, librivoxTitle } from '@/features/librivox/librivox-model';
import { CardEmpty } from '@/features/settings/card-empty';
import { cancelJob } from './bridge-actions';
import {
  BRIDGE_JOB_KINDS,
  BRIDGE_JOB_STATES,
  backupAsin,
  hasContent,
  isOpen,
  jobActions,
  kindName,
  listedProgress,
  podcastSubject,
  progressCount,
  progressText,
  resultSummary,
  serverScheduled,
  stateLook,
} from './bridge-model';
import { isBookKind, isServerCancelled } from './generate-model';
import { CancelledStatus, GenerateStatus } from './generate-status';
import { podcastJobReason } from './podcast-reason';
import { useBridgeJobs } from './use-bridge';

/**
 * The Bridge's jobs, newest first, a page at a time, maybe in one state and of
 * one kind: what each is about, where it stands, who asked, and Cancel for an
 * open one.
 * `hideWhenEmpty` (no Bridge paired) renders nothing until there is a job.
 * `uiUrl` (the Bridge's own page) links a parked generate job into it.
 */
export function JobsCard({
  libraryNames,
  hideWhenEmpty = false,
  uiUrl,
}: {
  libraryNames: ReadonlyMap<number, string>;
  hideWhenEmpty?: boolean;
  uiUrl?: string;
}) {
  const { t } = useTranslation();
  const [state, setState] = useState('');
  const [kind, setKind] = useState('');
  const jobs = useBridgeJobs(state, kind);
  const rows = jobs.rows;
  const filtered = state !== '' || kind !== '';
  // Unfiltered and empty (or not loaded yet): no card. A filter that matches
  // nothing keeps the card, so it can be cleared.
  if (hideWhenEmpty && !filtered && !jobs.isError && rows.length === 0) return null;

  return (
    <Card aria-labelledby="bridge-jobs-title">
      <CardHeader
        titleId="bridge-jobs-title"
        title={t('bridge.jobs.title')}
        description={t('bridge.jobs.description')}
        action={
          <div className="flex flex-wrap gap-2">
            <NativeSelect
              className="w-[190px]"
              value={kind}
              onChange={(e) => setKind(e.target.value)}
              aria-label={t('bridge.jobs.filterKind')}
            >
              <option value="">{t('bridge.jobs.allKinds')}</option>
              {BRIDGE_JOB_KINDS.map((k) => (
                <option key={k} value={k}>
                  {kindName(t, k)}
                </option>
              ))}
            </NativeSelect>
            <NativeSelect
              className="w-[190px]"
              value={state}
              onChange={(e) => setState(e.target.value)}
              aria-label={t('bridge.jobs.filter')}
            >
              <option value="">{t('bridge.jobs.allStates')}</option>
              {BRIDGE_JOB_STATES.map((s) => (
                <option key={s} value={s}>
                  {t(`bridge.state.${s}`)}
                </option>
              ))}
            </NativeSelect>
          </div>
        }
      />
      {jobs.isError ? (
        <div className="p-5">
          <QueryError
            title={t('bridge.jobs.error')}
            error={jobs.error}
            onRetry={() => void jobs.refetch()}
          />
        </div>
      ) : jobs.isPending ? (
        <div className="p-5">
          <div className="skel h-24 rounded-lg" role="status" aria-label={t('common.loading')} />
        </div>
      ) : rows.length === 0 ? (
        <CardEmpty
          icon={ListChecks}
          title={filtered ? t('bridge.jobs.noneInState') : t('bridge.jobs.none')}
          body={t('bridge.jobs.noneBody')}
        />
      ) : (
        <ul className="flex flex-col divide-y" aria-label={t('bridge.jobs.title')}>
          {rows.map((j) => (
            <JobRow key={j.id} job={j} libraryNames={libraryNames} uiUrl={uiUrl} />
          ))}
        </ul>
      )}
      {jobs.hasOlder ? (
        <div className="flex justify-center border-t px-5 py-3">
          <Button
            variant="outline"
            size="sm"
            onClick={() => void jobs.fetchOlder()}
            disabled={jobs.isFetchingOlder}
          >
            {jobs.isFetchingOlder ? t('common.loading') : t('bridge.jobs.older')}
          </Button>
        </div>
      ) : null}
    </Card>
  );
}

function JobRow({
  job,
  libraryNames,
  uiUrl,
}: {
  job: BridgeJob;
  libraryNames: ReadonlyMap<number, string>;
  uiUrl?: string;
}) {
  const { t, i18n } = useTranslation();
  const lang = i18n.resolvedLanguage ?? 'en';
  const qc = useQueryClient();
  const [open, setOpen] = useState(false);
  const [cancelling, setCancelling] = useState(false);
  const actions = jobActions(job);
  const look = stateLook(job);
  const kind = kindName(t, job.kind);
  const library =
    job.library_id === null
      ? ''
      : (libraryNames.get(job.library_id) ??
        t('bridge.jobs.libraryId', { id: formatNumber(job.library_id, lang) }));
  // A generate, describe or detect job words its progress and result its own way (GenerateStatus).
  const generate = isBookKind(job.kind);
  const progress: ReturnType<typeof listedProgress> = generate ? {} : listedProgress(job);
  const step = progressText(t, progress, lang);
  const summary = generate ? null : resultSummary(job.result);
  const sync = syncSummary(job);
  const asin = backupAsin(job);
  const show = podcastSubject(job);
  const project = librivoxProject(job);
  const projectTitle = librivoxTitle(job);
  // An Audible, LibriVox or podcast job's known failure code, worded (the Bridge's own text otherwise).
  const keyed = audibleJobReason(job) ?? fetchReason(job);
  const reason = podcastJobReason(job) ?? (keyed ? { key: keyed } : undefined);
  const details = hasContent(job.result) || hasContent(job.params) || job.params_unreadable;

  const meta = [
    job.requested_by
      ? t('bridge.jobs.by', { name: job.requested_by.username })
      : serverScheduled(job)
        ? t('bridge.jobs.byServer')
        : t('bridge.jobs.byNobody'),
    t('bridge.jobs.created', { when: formatRelative(job.created_at, lang) }),
  ];
  if (job.updated_at !== job.created_at)
    meta.push(t('bridge.jobs.updated', { when: formatRelative(job.updated_at, lang) }));
  if (job.attempts > 1)
    meta.push(t('bridge.jobs.attempt', { n: formatNumber(job.attempts, lang) }));

  const cancel = async () => {
    setCancelling(true);
    await cancelJob(qc, job);
    setCancelling(false);
  };

  return (
    <li className="flex flex-col gap-2 px-5 py-3.5">
      <div className="flex flex-wrap items-start gap-x-3 gap-y-2">
        <div className="flex min-w-0 flex-1 basis-64 flex-col gap-0.5">
          <span className="flex flex-wrap items-center gap-2">
            <b
              className={
                // A kind without a name of its own reads as its code.
                kind === job.kind ? 'font-mono text-[12.5px] font-semibold' : 'font-semibold'
              }
            >
              {kind}
            </b>
            <Badge variant={look.tone}>{t(look.key)}</Badge>
            {job.priority > 0 && isOpen(job.state) ? (
              <Badge variant="outline">{t('bridge.jobs.highPriority')}</Badge>
            ) : null}
          </span>
          {library ? (
            <span className="text-[12.5px] [overflow-wrap:anywhere]">
              {library}
              {job.path ? (
                <>
                  {' · '}
                  {generate && job.library_id !== null ? (
                    // A book's job links to its page (the job knows the path, not the title).
                    <Link
                      {...bookRoute(job.library_id, job.path)}
                      className="font-mono text-[12px] hover:underline"
                    >
                      {job.path}
                    </Link>
                  ) : (
                    <span className="font-mono text-[12px]">{job.path}</span>
                  )}
                </>
              ) : asin ? (
                <>
                  {' · '}
                  <span className="font-mono text-[12px]">{asin}</span>
                </>
              ) : show ? (
                <>
                  {' · '}
                  <span className="font-mono text-[12px]">{show}</span>
                </>
              ) : project ? (
                <>
                  {' · '}
                  {projectTitle ? (
                    <span>{projectTitle}</span>
                  ) : (
                    <span className="font-mono text-[12px]">
                      {t('librivox.recording.project', { id: project })}
                    </span>
                  )}
                </>
              ) : (
                <span className="text-muted-foreground"> · {t('bridge.jobs.wholeLibrary')}</span>
              )}
            </span>
          ) : null}
          {step || progress.total ? (
            <span className="text-[12.5px] text-muted-foreground">
              {[
                step && progress.last ? t('bridge.jobs.lastStep', { step }) : step,
                progressCount(t, progress, step, lang),
              ]
                .filter(Boolean)
                .join(' · ')}
            </span>
          ) : null}
          <span
            className="text-[12px] text-subtle-foreground"
            title={formatDateTime(job.created_at, lang, true)}
          >
            {meta.join(' · ')}
          </span>
        </div>
        <div className="flex items-center gap-1.5">
          {actions.cancel ? (
            <Button
              variant="ghost"
              size="sm"
              disabled={cancelling}
              onClick={() => void cancel()}
              aria-label={t('bridge.jobs.cancelAria', { kind, id: job.id })}
            >
              <X aria-hidden="true" />
              <span className="max-md:sr-only">{t('bridge.jobs.cancel')}</span>
            </Button>
          ) : null}
          {details ? (
            <Button variant="ghost" size="sm" aria-expanded={open} onClick={() => setOpen(!open)}>
              <ChevronRight
                className={open ? 'rotate-90 transition-transform' : 'transition-transform'}
                aria-hidden="true"
              />
              {t('bridge.jobs.details')}
            </Button>
          ) : null}
        </div>
      </div>
      {generate ? (
        <GenerateStatus job={job} uiUrl={uiUrl} />
      ) : job.state === 'cancelled' ||
        // A working job the server asked to stop: its reason, not an error.
        (job.cancel_requested && isServerCancelled(job)) ? (
        <CancelledStatus job={job} />
      ) : job.error ? (
        <p className="text-[12.5px] text-destructive [overflow-wrap:anywhere]">
          {reason ? t(reason.key, reason.values ?? {}) : job.error}
        </p>
      ) : null}
      {summary ? <ResultLine summary={summary} lang={lang} /> : null}
      {sync ? <SyncLine sync={sync} lang={lang} /> : null}
      {open ? (
        <div className="flex flex-col gap-2">
          {hasContent(job.result) ? (
            <Json label={t('bridge.jobs.result')} value={job.result} />
          ) : null}
          {hasContent(job.params) ? (
            <Json label={t('bridge.jobs.params')} value={job.params} />
          ) : null}
          {job.params_unreadable ? (
            <p className="text-[12.5px] text-muted-foreground">
              {t('bridge.jobs.paramsUnreadable')}
            </p>
          ) : null}
        </div>
      ) : null}
    </li>
  );
}

/**
 * What a place sync did (syncSummary): a sync that only waited on Audible, or
 * found the sync off, did nothing though it reads Done; otherwise the places
 * Audible had, the ones that moved here and the ones the server refused,
 * before it stopped when it failed.
 */
function SyncLine({ sync, lang }: { sync: SyncSummary; lang: string }) {
  const { t } = useTranslation();
  let line: string;
  switch (sync.kind) {
    case 'waiting':
      line = sync.until
        ? t('audible.syncResult.waitingUntil', { when: formatDateTime(sync.until, lang, true) })
        : t('audible.syncResult.waiting');
      break;
    case 'off':
      line = t('audible.syncResult.off');
      break;
    case 'counts':
      line = t(sync.partial ? 'audible.syncResult.partial' : 'audible.syncResult.counts', {
        count: sync.titles,
        titles: formatNumber(sync.titles, lang),
        heard: formatNumber(sync.heard, lang),
        applied: formatNumber(sync.applied, lang),
      });
      // The places the server refused, by why (server#670).
      if (sync.mismatched > 0)
        line += ` ${t('audible.syncResult.mismatched', { count: sync.mismatched, n: formatNumber(sync.mismatched, lang) })}`;
      if (sync.refused > 0)
        line += ` ${t('audible.syncResult.refused', { count: sync.refused, n: formatNumber(sync.refused, lang) })}`;
  }
  return <p className="text-[12.5px] text-muted-foreground [overflow-wrap:anywhere]">{line}</p>;
}

/** A result's facts in a line ("4 files checked, all match · Can write · Took 1.2 s"). */
function ResultLine({
  summary,
  lang,
}: {
  summary: NonNullable<ReturnType<typeof resultSummary>>;
  lang: string;
}) {
  const { t } = useTranslation();
  const parts: string[] = [];
  if (summary.files) {
    const { checked, ok } = summary.files;
    parts.push(
      ok === checked
        ? t('bridge.result.filesOk', { count: checked, n: formatNumber(checked, lang) })
        : t('bridge.result.filesBad', {
            count: checked,
            n: formatNumber(checked, lang),
            bad: formatNumber(checked - ok, lang),
          }),
    );
  }
  if (summary.writable !== undefined)
    parts.push(summary.writable ? t('bridge.result.writable') : t('bridge.result.readOnly'));
  if (summary.elapsedMs !== undefined)
    parts.push(t('bridge.result.took', { time: formatTook(summary.elapsedMs / 1000, lang) }));
  return (
    <p className="text-[12.5px] text-muted-foreground [overflow-wrap:anywhere]">
      {parts.join(' · ')}
      {summary.mountPath ? (
        <>
          {parts.length ? ' · ' : ''}
          <span className="font-mono text-[12px]">{summary.mountPath}</span>
        </>
      ) : null}
    </p>
  );
}

/** A raw JSON block, for any kind's result or params. */
function Json({ label, value }: { label: string; value: unknown }) {
  return (
    <div className="flex flex-col gap-1">
      <span className="text-[12px] font-semibold text-muted-foreground">{label}</span>
      <pre className="max-h-[320px] overflow-auto rounded-lg bg-muted px-3 py-2.5 font-mono text-[12px] leading-5">
        {JSON.stringify(value, null, 2)}
      </pre>
    </div>
  );
}
