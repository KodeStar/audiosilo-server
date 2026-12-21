import { useCallback, useEffect, useId, useMemo, useRef, useState } from 'react';
import { Link } from '@tanstack/react-router';
import {
  useQueryClient,
  type InfiniteData,
  type QueryClient,
  type QueryKey,
} from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import { ArrowRight, Check, ExternalLink, LoaderCircle, Sparkles } from 'lucide-react';
import { api } from '@/api/client';
import {
  invalidateIssues,
  keys,
  matchRunActive,
  matchRunBusy,
  useAllMatchRunItems,
  useLibraryRoots,
  useMatchRunItems,
  useMatchRunPreview,
  useMatchRuns,
} from '@/api/hooks';
import {
  MATCH_SCOPES,
  type AdminBookDetail,
  type MatchOutcome,
  type MatchRun,
  type MatchRunItem,
  type MatchRunItemPage,
  type MatchRunMode,
  type MatchScope,
  type SeriesRef,
} from '@/api/types';
import { BookCover } from '@/components/book-cover';
import { LibrarySelect } from '@/components/library-select';
import { ProgressBar } from '@/components/progress-bar';
import { QueryError } from '@/components/query-error';
import { Badge } from '@/components/ui/badge';
import { Button, buttonVariants } from '@/components/ui/button';
import { Checkbox } from '@/components/ui/checkbox';
import {
  Dialog,
  DialogBody,
  DialogClose,
  DialogContent,
  DialogFooter,
} from '@/components/ui/dialog';
import { RadioCards } from '@/components/ui/radio-cards';
import { SegmentedControl } from '@/components/ui/segmented-control';
import { AddItLink, NotInDatabase } from '@/features/book/add-to-community';
import { MatchDialog } from '@/features/book/match-dialog';
import { keepShiftClickFromSelectingText, shiftHeld } from '@/features/library/books/use-selection';
import { scoreTone } from '@/features/book/match-model';
import { moreSeriesRefs, seriesRef } from '@/features/book/more-series';
import { bookRoute } from '@/lib/book-route';
import { regionName, regionTag, storeOf } from '@/lib/regions';
import { toastError } from '@/lib/errors';
import {
  counted,
  formatDuration,
  formatList,
  formatNumber,
  formatRelative,
  seriesLabel,
} from '@/lib/format';
import { addBookUrl } from '@/lib/meta-site';
import { joinLibraryPath } from '@/lib/paths';
import { toast } from '@/lib/toast';
import { cn } from '@/lib/utils';
import {
  NO_PICKS,
  answeredCount,
  autoRetryText,
  applyRequest,
  bulkPhase,
  canApply,
  cardRun,
  changeParts,
  firstReviewTab,
  heldForReview,
  heldLengths,
  holdReasons,
  isChosen,
  hasCloseScore,
  picksForScope,
  isPickable,
  leaveOut,
  matchingNewBooks,
  runFraction,
  runProgress,
  seesNotFound,
  stoppedEarly,
  stoppedRunText,
  togglePick,
  togglePickRange,
  withId,
  withoutId,
  type HoldReason,
  type Picks,
} from './bulk-match-model';

/**
 * Health > Not matched: match every unmatched book in one pass (STYLEGUIDE.md
 * "Health triage"). For a manual run the admin reviews what it found, chooses
 * how much it may write, and applies it. A repick run switches books matched
 * earlier to the preferred marketplace's ASIN, and a refresh run looks the books
 * that already have an ASIN or ISBN up by it, and books matched to a store listing
 * by their recorded community work, to fill in their details (an identifier alone,
 * from an enrichment or an ids-only apply, brought none). Runs work on the server,
 * so the card follows the working run, then the newest open review. On Health's
 * unknown-ASIN category (`issue`), the card starts the one run that matches those
 * books by their title, never replacing an ASIN an admin set (server#392).
 */
export function BulkMatch({
  issue = 'unmatched',
  reportOn = true,
}: {
  issue?: 'unmatched' | 'unknown_asin';
  /**
   * Whether the unknown-ASIN report is on (Health lists its category only then).
   * While it is off the server refuses an unknown_asin run (409 report_off), so
   * an earlier one offers no Start over.
   */
  reportOn?: boolean;
}) {
  const unknown = issue === 'unknown_asin';
  const { t, i18n } = useTranslation();
  const lang = i18n.resolvedLanguage ?? 'en';
  const qc = useQueryClient();
  const runs = useMatchRuns();
  const run = cardRun(runs.data?.runs ?? []);
  const autoBusy = matchingNewBooks(runs.data?.auto_match);
  const autoRetry = runs.data?.auto_match?.on
    ? autoRetryText(runs.data.auto_match, t, lang)
    : undefined;
  const region = runs.data?.region ?? '';
  const phase = bulkPhase(run);
  const [libraryId, setLibraryId] = useState(0);
  const [busy, setBusy] = useState(false);
  const [reviewId, setReviewId] = useState<number>();
  // A background batch may take over the card while the admin is choosing books.
  const review = reviewId === undefined ? run : runs.data?.runs.find((r) => r.id === reviewId);
  const adminReview = run?.auto && runs.data?.runs.find((r) => !r.auto && bulkPhase(r) === 'ready');

  // Start over runs the same books again: the run's library, not the select's
  // (hidden while a run waits for review, and reset when the page reloads).
  const start = async (mode: MatchRunMode, library = libraryId) => {
    setBusy(true);
    try {
      await api.startMatchRun({ library_id: library || undefined, mode });
      await qc.invalidateQueries({ queryKey: keys.matchRuns });
    } catch (err) {
      toastError(t('health.bulkMatch.startFailed'), err);
    } finally {
      setBusy(false);
    }
  };
  const stop = async () => {
    if (!run) return;
    try {
      await api.cancelMatchRun(run.id);
    } catch (err) {
      toastError(t('health.bulkMatch.stopFailed'), err);
    }
    await qc.invalidateQueries({ queryKey: keys.matchRuns });
  };

  if (runs.isError && !runs.data) return null; // the list below still works
  return (
    <section
      aria-labelledby="bulk-match-title"
      className="mb-4 flex flex-col gap-3 rounded-xl border bg-card px-4 py-4 md:px-[18px]"
    >
      <div className="flex items-start gap-3">
        <span
          className="grid size-8 shrink-0 place-items-center rounded-[9px] bg-prov-community-soft text-prov-community"
          aria-hidden="true"
        >
          <Sparkles className="size-4" />
        </span>
        <div className="flex min-w-0 flex-col gap-0.5">
          <h3 id="bulk-match-title" className="font-semibold">
            {t('health.bulkMatch.title')}
          </h3>
          <p className="text-[13px] text-muted-foreground">
            {autoBusy
              ? t('health.bulkMatch.matchingNew')
              : phase !== 'idle'
                ? t('health.bulkMatch.bodyRunning')
                : unknown
                  ? t('health.bulkMatch.unknownBody')
                  : t('health.bulkMatch.body')}
          </p>
          {autoRetry ? (
            <p role="status" className="text-[12.5px] text-muted-foreground">
              {autoRetry}
            </p>
          ) : null}
        </div>
      </div>

      {!runs.data ? (
        <div className="skel h-9 w-48" />
      ) : phase === 'matching' || phase === 'applying' ? (
        run ? (
          <Working run={run} lang={lang} onStop={() => void stop()} />
        ) : null
      ) : phase === 'ready' && run ? (
        <div className="flex flex-wrap items-center gap-x-4 gap-y-2">
          {stoppedEarly(run) ? (
            <p role="status" className="w-full text-[12.5px] text-warning">
              {t('health.bulkMatch.stoppedEarly', {
                done: formatNumber(answeredCount(run), lang),
                total: formatNumber(run.total, lang),
              })}
            </p>
          ) : null}
          <Summary run={run} lang={lang} />
          <div className="ml-auto flex flex-wrap gap-2">
            {/* The server refuses an unknown_asin run while the report is off. */}
            {run.auto && unknown && !reportOn ? null : run.auto ? (
              <Button
                variant="ghost"
                disabled={busy || autoBusy}
                onClick={() => void start(unknown ? 'unknown_asin' : 'match', 0)}
              >
                {t(unknown ? 'health.bulkMatch.unknownStart' : 'health.bulkMatch.start')}
              </Button>
            ) : run.mode === 'unknown_asin' && !reportOn ? null : (
              <Button
                variant="ghost"
                disabled={busy}
                onClick={() => void start(run.mode, run.library_id ?? 0)}
              >
                {t('health.bulkMatch.startOver')}
              </Button>
            )}
            <Button variant="brand" onClick={() => setReviewId(run.id)}>
              {t('health.bulkMatch.review')}
              <ArrowRight aria-hidden="true" />
            </Button>
          </div>
        </div>
      ) : autoBusy ? null : (
        <>
          {run ? <LastRun run={run} lang={lang} /> : null}
          {run && seesNotFound(run) ? (
            <Button variant="link" className="self-start" onClick={() => setReviewId(run.id)}>
              {t('health.bulkMatch.seeNotFound')}
            </Button>
          ) : null}
          <div className="flex flex-wrap items-center gap-2">
            <LibrarySelect
              value={libraryId}
              onChange={setLibraryId}
              label={t('health.bulkMatch.library')}
            />
            <Button disabled={busy} onClick={() => void start(unknown ? 'unknown_asin' : 'match')}>
              {busy ? (
                <LoaderCircle className="animate-spin" aria-hidden="true" />
              ) : (
                <Sparkles aria-hidden="true" />
              )}
              {t(unknown ? 'health.bulkMatch.unknownStart' : 'health.bulkMatch.start')}
            </Button>
            {unknown ? null : (
              <>
                <Button variant="outline" disabled={busy} onClick={() => void start('refresh')}>
                  {t('health.bulkMatch.refresh')}
                </Button>
                {region ? (
                  <Button variant="outline" disabled={busy} onClick={() => void start('repick')}>
                    {t('health.bulkMatch.repick', { country: regionName(region, lang) })}
                  </Button>
                ) : null}
              </>
            )}
          </div>
          {unknown ? null : (
            <p className="text-[12.5px] text-subtle-foreground">
              {t('health.bulkMatch.refreshHint')}
            </p>
          )}
          <p className="text-[12.5px] text-subtle-foreground">
            {t('health.bulkMatch.privacy')}{' '}
            {region ? (
              t('health.bulkMatch.regionSet', { store: storeOf(region) })
            ) : (
              <>
                {t('health.bulkMatch.regionNone')}{' '}
                <Link
                  to="/server/{-$section}"
                  params={{ section: undefined }}
                  search={{ topic: 'metadata' }}
                  className="font-semibold text-brand-ink hover:underline"
                >
                  {t('health.bulkMatch.regionLink')}
                </Link>
              </>
            )}
          </p>
        </>
      )}

      {adminReview ? (
        <Button variant="link" className="self-start" onClick={() => setReviewId(adminReview.id)}>
          {t('health.bulkMatch.earlierReview')}
        </Button>
      ) : null}
      {review && (bulkPhase(review) === 'ready' || seesNotFound(review)) ? (
        <ReviewDialog
          key={review.id}
          run={review}
          open={review.id === reviewId}
          runnerBusy={matchRunActive(run)}
          onOpenChange={() => setReviewId(undefined)}
        />
      ) : null}
    </section>
  );
}

/** A run at work: how far it has got, and Stop. */
function Working({ run, lang, onStop }: { run: MatchRun; lang: string; onStop: () => void }) {
  const { t } = useTranslation();
  const applying = run.status === 'applying';
  const { done, total } = runProgress(run);
  return (
    <div className="flex flex-col gap-2">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <span className="text-[13px] font-[550]" role="status">
          {run.auto ? <span className="mr-2">{t('health.bulkMatch.onAdd')}</span> : null}
          {t(applying ? 'health.bulkMatch.applying' : 'health.bulkMatch.matching', {
            done: formatNumber(done, lang),
            total: formatNumber(total, lang),
          })}
        </span>
        <Button variant="ghost" size="sm" onClick={onStop}>
          {t('health.bulkMatch.stop')}
        </Button>
      </div>
      <ProgressBar fraction={runFraction(run)} label={t('health.bulkMatch.progress')} />
      {run.waiting_until ? (
        <p className="text-[12.5px] text-muted-foreground">{t('health.bulkMatch.waiting')}</p>
      ) : null}
    </div>
  );
}

/** What a ready run found, as counts. */
function Summary({ run, lang }: { run: MatchRun; lang: string }) {
  const { t } = useTranslation();
  if (run.mode === 'repick') {
    return (
      <span className="text-[13px] font-[550]">
        {t('health.bulkMatch.repickSummary', {
          ...counted(run.counts.pending, lang),
          country: regionName(run.region, lang),
        })}
      </span>
    );
  }
  const parts: [MatchOutcome, number][] = [
    ['auto', run.counts.pending],
    ['review', heldForReview(run)],
    ['none', run.counts.none],
    ['error', run.counts.error],
  ];
  return (
    <span className="flex flex-wrap gap-x-3 gap-y-1 text-[13px]">
      {run.auto ? (
        <>
          <b>{t('health.bulkMatch.onAdd')}</b>
          <span>
            {t('health.bulkMatch.filled', { formatted: formatNumber(run.counts.applied, lang) })}
          </span>
        </>
      ) : null}
      {parts
        .filter(([kind, n]) => n > 0 || (kind === 'auto' && !run.auto))
        .map(([kind, n]) => (
          <span key={kind} className={cn(kind === 'auto' ? 'font-[550]' : 'text-muted-foreground')}>
            {t(`health.bulkMatch.count.${kind}`, counted(n, lang))}
          </span>
        ))}
    </span>
  );
}

/** How the newest finished run ended. */
function LastRun({ run, lang }: { run: MatchRun; lang: string }) {
  const { t } = useTranslation();
  let text: string;
  switch (run.status) {
    case 'applied':
    case 'ready': {
      const { applied, skipped, failed } = run.counts;
      // A ready run shown here has nothing left to apply; one that never applied
      // anything found nothing (no candidates, or a repick with none to switch), or
      // was stopped early by the service before it answered any.
      const none = run.status === 'ready' && applied + skipped + failed === 0;
      const early = stoppedEarly(run);
      text = none
        ? t(early ? 'health.bulkMatch.last.stoppedEarly' : 'health.bulkMatch.last.nothing')
        : t('health.bulkMatch.last.applied', {
            ...counted(applied, lang),
            when: formatRelative(run.applied_at ?? run.finished_at ?? run.started_at, lang),
          });
      if (early && !none) text += ` ${t('health.bulkMatch.last.stoppedEarlyMore')}`;
      break;
    }
    default: {
      const stopped = stoppedRunText(run, t, lang);
      if (stopped === undefined) return null;
      text = stopped;
    }
  }
  return (
    <p className="text-[12.5px] text-muted-foreground">
      {run.auto ? <b className="mr-2">{t('health.bulkMatch.onAdd')}</b> : null}
      {text}
    </p>
  );
}

const OUTCOMES: MatchOutcome[] = ['auto', 'review', 'none', 'error'];

/**
 * The review: the run's books by outcome, each with the community match and what
 * the chosen scope would write; confident ones ticked, ones to review not. Apply
 * runs on the server; the card follows it.
 */
function ReviewDialog({
  run,
  open,
  runnerBusy,
  onOpenChange,
}: {
  run: MatchRun;
  open: boolean;
  runnerBusy: boolean;
  onOpenChange: (open: boolean) => void;
}) {
  const { t, i18n } = useTranslation();
  const lang = i18n.resolvedLanguage ?? 'en';
  const qc = useQueryClient();
  const repick = run.mode === 'repick';
  // An applied run (seen for what it didn't find) takes no apply: the review is
  // to read, with no scope, no checkboxes and no Apply.
  const readOnly = !canApply(run);
  // Every automatic refresh pick must be checked for changes, including pages
  // the admin has not opened. Other modes keep manual pagination.
  const readAllAuto = open && !readOnly && run.mode === 'refresh' && run.counts.pending > 0;
  const autoItems = useAllMatchRunItems(run.id, 'auto', readAllAuto);
  const autoRows = useMemo(
    () => autoItems.data?.pages.flatMap((page) => page.items ?? []) ?? [],
    [autoItems.data],
  );
  const {
    hasNextPage: autoHasMore,
    fetchStatus: autoFetchStatus,
    isError: autoError,
    fetchNextPage: readMoreAuto,
  } = autoItems;
  useEffect(() => {
    if (readAllAuto && autoHasMore && autoFetchStatus === 'idle' && !autoError) {
      void readMoreAuto({ cancelRefetch: false });
    }
  }, [readAllAuto, autoHasMore, autoFetchStatus, autoError, readMoreAuto]);
  const autoReady =
    !readAllAuto || (autoItems.isSuccess && !autoHasMore && autoFetchStatus === 'idle');
  // A refresh takes fill or overwrite only (matchrun.ScopesFor): it keeps a book's
  // own ASIN or ISBN, and either fills in a store listing's from its recording.
  const scopes = run.mode === 'refresh' ? MATCH_SCOPES.filter((s) => s !== 'ids') : MATCH_SCOPES;
  const firstTab = firstReviewTab(run);
  const [tab, setTab] = useState<MatchOutcome>(firstTab);
  const [picks, setPicks] = useState<Picks>(NO_PICKS);
  const [loaded, setLoaded] = useState<ReadonlyMap<number, MatchRunItem>>(() => new Map());
  const [scope, setScope] = useState<MatchScope>('fill');
  const [busy, setBusy] = useState(false);
  // The book being matched by hand, in a dialog over the review (which keeps its
  // tab, picks and loaded pages underneath).
  const [byHand, setByHand] = useState<MatchRunItem>();
  // The ids matched by hand whose rows wait for their list to read again: a
  // Shift-click range passes over them until it has (their rows then say what
  // the server makes of them: no checkbox once matched since, a checkbox again
  // otherwise).
  const [matchedByHand, setMatchedByHand] = useState<ReadonlySet<number>>(() => new Set());
  // Each opening starts afresh (the run may have changed since).
  const [wasOpen, setWasOpen] = useState(open);
  if (open !== wasOpen) {
    setWasOpen(open);
    if (open) {
      setTab(firstTab);
      setPicks(NO_PICKS);
      setScope('fill');
      setLoaded(new Map());
      setByHand(undefined);
      setMatchedByHand(new Set());
    }
  }
  // A book matched by hand leaves the apply, and the Health page under the review
  // reads its issues again. A match run's book the server now calls matched
  // (book.matched, the rule matchrun.matchedSince follows: an ASIN or ISBN, or a
  // recorded community match) is matched since: its row reads so at once (no
  // checkbox, so a range passes over it with nothing to wait for), without asking
  // again for every page the review has loaded. Any other (another mode, an
  // applied item, a hand accept that left the book unmatched) the server says
  // what applying would do now, and its row may show a checkbox until the list
  // has read again.
  const onMatchedByHand = (item: MatchRunItem) => {
    setPicks((p) => leaveOut(p, item));
    invalidateIssues(qc);
    const book = qc.getQueryData<AdminBookDetail>(keys.book(item.library_id, item.path))?.book;
    const itemsKey = keys.matchRunItems(run.id, item.outcome);
    if (run.mode !== 'match' || item.applied || !book?.matched) {
      setMatchedByHand((ids) => withId(ids, item.id));
      // The id stays until a read of the whole list lands (server#198): not when
      // the invalidation's promise settles, which it does at once while the read
      // waits offline.
      const since = Date.now();
      void qc.invalidateQueries({ queryKey: itemsKey });
      void whenReadAgain(qc, itemsKey, since).then(() =>
        setMatchedByHand((ids) => withoutId(ids, item.id)),
      );
      return;
    }
    const now = { title: book.title, author: book.author };
    qc.setQueryData<InfiniteData<MatchRunItemPage>>(
      itemsKey,
      (data) =>
        data && {
          ...data,
          pages: data.pages.map((page) => ({
            ...page,
            items: (page.items ?? []).map((it) =>
              it.id === item.id ? { ...it, matched_since: true, changes: {}, book: now } : it,
            ),
          })),
        },
    );
  };
  // Every item loaded so far: an apply leaves out the confident ones it would
  // leave alone (gone, matched since: excluded; a refresh's with nothing to
  // write: left out by the server, picksForScope), so the count is what the
  // apply writes.
  const onLoaded = useCallback((items: MatchRunItem[]) => {
    setLoaded((was) => {
      if (items.every((item) => was.get(item.id) === item)) return was;
      const next = new Map(was);
      for (const item of items) next.set(item.id, item);
      return next;
    });
  }, []);
  const applyScope = repick ? 'ids' : scope;
  const effectivePicks = useMemo(() => {
    const scopeItems = new Map(loaded);
    if (readAllAuto) for (const item of autoRows) scopeItems.set(item.id, item);
    return picksForScope(picks, [...scopeItems.values()], run.mode, applyScope);
  }, [loaded, readAllAuto, autoRows, picks, run.mode, applyScope]);
  const request = applyRequest(applyScope, effectivePicks);
  // Not asked while the runner is known to be working (it would refuse); asked
  // again once it is done.
  const preview = useMatchRunPreview(
    run.id,
    request,
    open && !readOnly && autoReady && !runnerBusy,
  );
  const count = preview.data?.apply_count;
  // Another run started since this one finished (refused as the apply would be):
  // said as the runner's own busy line, and asked again until it is done.
  const previewBusy = matchRunBusy(preview.error);
  // Done can close an automatic review with no held books chosen, or a refresh
  // with nothing to change. The server's preview has confirmed the empty apply.
  const finishEmpty = (run.auto || run.mode === 'refresh') && autoReady && count === 0;
  const country = regionName(run.region, lang);
  const matchHeading = {
    title: t('health.bulkMatch.reviewTitle'),
    description: t('health.bulkMatch.reviewDescription'),
  };
  const headings: Record<MatchRunMode, { title: string; description: string }> = {
    match: matchHeading,
    unknown_asin: matchHeading,
    repick: {
      title: t('health.bulkMatch.repickTitle', { country }),
      description: t('health.bulkMatch.repickDescription', { store: storeOf(run.region) }),
    },
    refresh: {
      title: t('health.bulkMatch.refreshTitle'),
      description: t('health.bulkMatch.refreshDescription'),
    },
  };
  // A mode this console doesn't know reads as a match.
  const heading = headings[run.mode] ?? headings.match;

  const apply = async () => {
    setBusy(true);
    try {
      const started = await api.applyMatchRun(run.id, request);
      // The run list only: the review's item pages are read again when it next
      // opens, not every loaded page before this one closes.
      await qc.invalidateQueries({ queryKey: keys.matchRuns, exact: true });
      toast.add({
        title: t(finishEmpty ? 'common.done' : 'health.bulkMatch.applyStarted'),
        description: finishEmpty
          ? undefined
          : t('health.bulkMatch.applyStartedBody', counted(started.apply_total, lang)),
        type: 'success',
      });
      onOpenChange(false);
    } catch (err) {
      toastError(t('health.bulkMatch.applyFailed'), err);
    } finally {
      setBusy(false);
    }
  };

  const counts: Record<MatchOutcome, number> = {
    auto: run.counts.auto,
    review: run.counts.review,
    none: run.counts.none,
    error: run.counts.error,
  };
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        size="lg"
        tone="community"
        icon={Sparkles}
        title={heading.title}
        description={readOnly ? t('health.bulkMatch.readOnlyDescription') : heading.description}
      >
        {open ? (
          <>
            <DialogBody className="flex flex-col gap-4">
              {(runnerBusy || previewBusy) && !readOnly ? (
                <p role="status" className="text-[13px] text-muted-foreground">
                  {t('errors.matchRunBusy')}
                </p>
              ) : null}
              {repick ? null : (
                <>
                  {readOnly ? null : (
                    <RadioCards
                      label={t('health.bulkMatch.scope.label')}
                      value={scope}
                      onValueChange={setScope}
                      options={scopes.map((s) => ({
                        value: s,
                        title: t(`health.bulkMatch.scope.${s}`),
                        description: t(`health.bulkMatch.scope.${s}Body`),
                      }))}
                    />
                  )}
                  <SegmentedControl
                    label={t('health.bulkMatch.outcomes')}
                    value={tab}
                    onChange={setTab}
                    className="self-start"
                    options={OUTCOMES.filter((o) => counts[o] > 0 || o === 'auto').map((o) => ({
                      value: o,
                      label: (
                        <>
                          {t(`health.bulkMatch.tab.${o}`)}
                          <span className="ml-1.5 text-subtle-foreground tabular-nums">
                            {formatNumber(counts[o], lang)}
                          </span>
                        </>
                      ),
                    }))}
                  />
                </>
              )}
              {readAllAuto && autoItems.isError ? (
                <QueryError
                  title={t('health.bulkMatch.listError')}
                  error={autoItems.error}
                  onRetry={() => void autoItems.refetch()}
                />
              ) : null}
              {preview.isError && !previewBusy ? (
                <QueryError
                  title={t('health.bulkMatch.countError')}
                  error={preview.error}
                  onRetry={() => void preview.refetch()}
                />
              ) : null}
              <ItemList
                key={tab}
                run={run}
                outcome={tab}
                scope={applyScope}
                readOnly={readOnly}
                picks={picks}
                onPick={setPicks}
                matchedByHand={matchedByHand}
                onMatchByHand={setByHand}
                onLoaded={onLoaded}
              />
            </DialogBody>
            <DialogFooter>
              {readOnly ? (
                <DialogClose render={<Button type="button" />}>{t('common.done')}</DialogClose>
              ) : (
                <>
                  <DialogClose render={<Button type="button" variant="ghost" />}>
                    {t('common.cancel')}
                  </DialogClose>
                  <Button
                    onClick={() => void apply()}
                    disabled={
                      busy ||
                      runnerBusy ||
                      !autoReady ||
                      count === undefined ||
                      preview.isFetching ||
                      preview.isError ||
                      (count === 0 && !finishEmpty)
                    }
                  >
                    {busy ? <LoaderCircle className="animate-spin" aria-hidden="true" /> : null}
                    {count === undefined
                      ? t('common.loading')
                      : finishEmpty
                        ? t('common.done')
                        : t('health.bulkMatch.apply', counted(count, lang))}
                  </Button>
                </>
              )}
            </DialogFooter>
            {byHand ? (
              <MatchDialog
                key={byHand.id}
                open
                onOpenChange={() => setByHand(undefined)}
                libraryId={byHand.library_id}
                path={byHand.path}
                onMatched={() => onMatchedByHand(byHand)}
              />
            ) : null}
          </>
        ) : null}
      </DialogContent>
    </Dialog>
  );
}

/**
 * Settles once the query at `key` holds data read after `since` from a read of
 * the whole list (not invalidated since, nothing still fetching), or once the
 * query is gone (the review closed). A read paused offline waits for the network.
 */
function whenReadAgain(qc: QueryClient, key: QueryKey, since: number): Promise<void> {
  const cache = qc.getQueryCache();
  const readAgain = () => {
    const q = cache.find({ queryKey: key, exact: true });
    if (!q) return true;
    const st = q.state;
    return st.dataUpdatedAt >= since && !st.isInvalidated && st.fetchStatus === 'idle';
  };
  return new Promise((resolve) => {
    if (readAgain()) return resolve();
    const unsubscribe = cache.subscribe(() => {
      if (!readAgain()) return;
      unsubscribe();
      resolve();
    });
  });
}

/**
 * One outcome's books, a page at a time. A click on a checkbox flips that
 * book's pick; a Shift-click gives every book from the last one clicked to
 * this one the pick this one takes (togglePickRange).
 */
function ItemList({
  run,
  outcome,
  scope,
  readOnly,
  picks,
  onPick,
  matchedByHand,
  onMatchByHand,
  onLoaded,
}: {
  run: MatchRun;
  outcome: MatchOutcome;
  scope: MatchScope;
  /** The run takes no apply (an applied one): no row has a checkbox. */
  readOnly: boolean;
  picks: Picks;
  onPick: (change: (picks: Picks) => Picks) => void;
  /** Ids matched by hand from the review, which a range leaves as they are. */
  matchedByHand: ReadonlySet<number>;
  onMatchByHand: (item: MatchRunItem) => void;
  /** Each time a page arrives: the items loaded so far (picksForScope reads them). */
  onLoaded: (items: MatchRunItem[]) => void;
}) {
  const { t } = useTranslation();
  const list = useMatchRunItems(run.id, outcome);
  const roots = useLibraryRoots();
  const data = list.data;
  const items = useMemo(() => data?.pages.flatMap((p) => p.items ?? []) ?? [], [data]);
  useEffect(() => {
    if (items.length) onLoaded(items);
  }, [items, onLoaded]);
  // The last item clicked, where a Shift-click's range starts (each tab its own list).
  const anchor = useRef<number | undefined>(undefined);
  const toggle = (item: MatchRunItem, shift: boolean) => {
    const from = anchor.current;
    anchor.current = item.id;
    onPick((p) =>
      shift
        ? togglePickRange(p, items, from, item, matchedByHand, run.mode, scope)
        : togglePick(p, item),
    );
  };
  if (list.isError) {
    return (
      <QueryError
        title={t('health.bulkMatch.listError')}
        error={list.error}
        onRetry={() => void list.refetch()}
      />
    );
  }
  if (list.isPending) {
    return (
      <div className="flex flex-col gap-2" role="status" aria-label={t('common.loading')}>
        {[0, 1, 2].map((i) => (
          <div key={i} className="skel h-16 rounded-[12px]" />
        ))}
      </div>
    );
  }
  if (!items.length) {
    return (
      <p className="rounded-[12px] border border-dashed px-4 py-6 text-center text-muted-foreground">
        {t('health.bulkMatch.empty')}
      </p>
    );
  }
  return (
    <>
      {/* Not found: what that means for the books, and how to fill the gap (server#370). */}
      {outcome === 'none' ? <NotInDatabase /> : null}
      <ul
        className="divide-y rounded-[12px] border"
        aria-label={t(`health.bulkMatch.tab.${outcome}`)}
      >
        {items.map((item) => (
          <ItemRow
            key={item.id}
            item={item}
            root={roots[item.library_id]}
            scope={scope}
            pickable={!readOnly && isPickable(item, run.mode, scope)}
            chosen={!readOnly && isChosen(item, picks, run.mode, scope)}
            onToggle={(shift) => toggle(item, shift)}
            onMatchByHand={() => onMatchByHand(item)}
          />
        ))}
      </ul>
      {list.hasNextPage ? (
        // Not while the list reads again either, nor while that read waits for the
        // network (paused, which isFetching doesn't count): a next page then would
        // cancel that read and pass for it (whenReadAgain), and the pages already
        // loaded would keep what they said before.
        <Button
          variant="outline"
          className="self-center"
          onClick={() => void list.fetchNextPage()}
          disabled={list.fetchStatus !== 'idle'}
        >
          {list.isFetchingNextPage ? t('common.loading') : t('health.more')}
        </Button>
      ) : null}
    </>
  );
}

/** What a review item says for each reason it is held for: first, then among others. */
const HOLD_TEXT: Record<HoldReason, readonly [string, string]> = {
  identifier_disagrees: [
    'health.bulkMatch.item.identifierDisagrees',
    'health.bulkMatch.item.identifierDisagrees',
  ],
  identifier_elsewhere: [
    'health.bulkMatch.item.identifierElsewhere',
    'health.bulkMatch.item.identifierElsewhere',
  ],
  dramatization_only: [
    'health.bulkMatch.item.dramatizationOnly',
    'health.bulkMatch.item.dramatizationToo',
  ],
  length_differs: ['health.bulkMatch.item.lengthDiffers', 'health.bulkMatch.item.lengthToo'],
};

/** A book, the match the run found for it, and what applying writes. */
function ItemRow({
  item,
  root,
  scope,
  pickable,
  chosen,
  onToggle,
  onMatchByHand,
}: {
  item: MatchRunItem;
  /** The library's folder: the book's whole path is the path's tooltip. */
  root: string | undefined;
  scope: MatchScope;
  /** Whether the row has a checkbox (isPickable, and a run that takes an apply). */
  pickable: boolean;
  chosen: boolean;
  onToggle: (shift: boolean) => void;
  onMatchByHand: () => void;
}) {
  const { t, i18n } = useTranslation();
  const lang = i18n.resolvedLanguage ?? 'en';
  const p = item.proposal;
  const title = item.book.title || item.path;
  const change = item.changes[scope];
  // What became of the book: applied, skipped or failed, or matched since the run
  // (an apply leaves it alone, and says so; an unknown_asin run's also says when
  // that is because the community knows its ASIN now).
  const status =
    item.detail === 'asin_known'
      ? 'asinKnown'
      : item.detail === 'unlinked'
        ? 'unlinked'
        : item.matched_since || item.detail === 'matched_since'
          ? 'matchedSince'
          : item.applied;
  const changed = changeParts(change).map((part) =>
    part.kind === 'cover'
      ? t('book.match.cover')
      : part.kind === 'match'
        ? t('health.bulkMatch.communityMatch')
        : t(`book.field.${part.field}`),
  );
  const asin = p.values.asin;
  const candidate = item.outcome === 'auto' || item.outcome === 'review';
  // Every reason the run held it for (server#352). One held for its length says
  // both, the book's as it is now: none once they read the same (the book's
  // length changed since the run, server#355).
  const held = heldLengths(item);
  const holds = candidate
    ? holdReasons(item).filter((reason) => reason !== 'length_differs' || held)
    : [];
  const lengths = held
    ? {
        book: formatDuration(held.book, lang),
        recording: formatDuration(held.recording, lang),
      }
    : undefined;
  const seriesLine = (refs: SeriesRef[]) =>
    refs
      .map((r) => seriesLabel(r.name, r.position, lang, t, r.position_end))
      .filter(Boolean)
      .join('; ');
  // What the scope does to the book's series, old -> new (a series it removes
  // shows), else the community's series.
  const seriesText = change?.series
    ? t('health.bulkMatch.seriesChange', {
        from: seriesLine(change.series.from) || t('health.bulkMatch.noSeries'),
        to: seriesLine(change.series.to) || t('health.bulkMatch.noSeries'),
      })
    : '';
  // The community's main series, then any others the work is in ("Discworld #8; City Watch #1").
  const series = seriesLine([
    seriesRef(p.values.series ?? '', p.values.series_index ?? ''),
    ...moreSeriesRefs(p.values.more_series ?? ''),
  ]);
  // The path tells two books of one title apart, read out with the row's controls
  // too. A book with no title (or one gone) already shows its path as the title.
  const pathId = useId();
  const pathLine = item.book.title ? pathId : undefined;
  const where = joinLibraryPath(root, item.path);

  return (
    <li
      className={cn(
        'flex items-start gap-3 px-3 py-3',
        chosen && 'bg-[color-mix(in_oklab,var(--brand)_7%,transparent)]',
      )}
      // A Shift-click picks a range: it mustn't select the rows' text too.
      onMouseDown={keepShiftClickFromSelectingText(true)}
    >
      <span className="grid size-5 shrink-0 place-items-center pt-0.5">
        {pickable ? (
          <Checkbox
            checked={chosen}
            onCheckedChange={(_, d) => onToggle(shiftHeld(d.event))}
            aria-label={t('health.bulkMatch.pick', { title })}
            aria-describedby={pathLine}
          />
        ) : status === 'applied' || status === 'matchedSince' || status === 'asinKnown' ? (
          <Check
            className="size-4 text-success"
            aria-label={t(`health.bulkMatch.item.${status}`)}
          />
        ) : null}
      </span>
      <span className="w-10 shrink-0">
        <BookCover
          libraryId={item.library_id}
          path={item.path}
          title={item.book.title}
          author={item.book.author}
          size={160}
          version={item.book.cover_version}
        />
      </span>
      <div className="flex min-w-0 flex-1 flex-col gap-0.5">
        <span className="truncate font-semibold" title={pathLine ? undefined : where}>
          {title}
        </span>
        {/* The path in its library, which tells two books apart; the whole one on hover. */}
        {pathLine ? (
          <span
            id={pathLine}
            className="font-mono text-[11.5px] text-subtle-foreground [overflow-wrap:anywhere]"
            title={where}
          >
            {item.path}
          </span>
        ) : null}
        {candidate ? (
          <span className="text-[12.5px] text-muted-foreground [overflow-wrap:anywhere]">
            <ArrowRight className="mr-1 inline size-3.5 align-[-2px]" aria-hidden="true" />
            {[
              p.title,
              p.authors,
              p.narrators ? t('book.match.readBy', { narrators: p.narrators }) : '',
              p.runtime_min ? formatDuration(p.runtime_min * 60, lang) : '',
            ]
              .filter(Boolean)
              .join(' · ')}
          </span>
        ) : (
          <span className="text-[12.5px] text-muted-foreground">
            {t(
              item.outcome === 'error'
                ? 'health.bulkMatch.item.error'
                : item.detail === 'identifier_unknown'
                  ? 'health.bulkMatch.item.identifierUnknown'
                  : item.detail === 'work_unknown'
                    ? 'health.bulkMatch.item.workUnknown'
                    : item.detail === 'weak_match'
                      ? 'health.bulkMatch.item.weakMatch'
                      : 'health.bulkMatch.item.none',
              { score: item.score },
            )}
          </span>
        )}
        {candidate && item.identifier_unknown ? (
          <span className="text-[12.5px] text-muted-foreground">
            {t('health.bulkMatch.item.foundByWork')}
          </span>
        ) : null}
        {holds.map((reason, i) => {
          // The first reason says it is held for review; the rest say only why.
          const [first, too] = HOLD_TEXT[reason];
          return (
            <span key={reason} className="text-[12.5px] text-warning [overflow-wrap:anywhere]">
              {t(i === 0 ? first : too, reason === 'length_differs' ? (lengths ?? {}) : {})}
            </span>
          );
        })}
        {hasCloseScore(item) ? (
          <span className="text-[12.5px] text-warning [overflow-wrap:anywhere]">
            {t('health.bulkMatch.item.closeScore')}
          </span>
        ) : null}
        {candidate && (seriesText || series) ? (
          <span className="text-[12.5px] text-muted-foreground [overflow-wrap:anywhere]">
            {seriesText || t('health.bulkMatch.inSeries', { series })}
          </span>
        ) : null}
        {asin ? (
          <span className="font-mono text-[11.5px] text-subtle-foreground">
            {asin}
            {p.asin_region ? ` · ${regionTag(p.asin_region)}` : ''}
          </span>
        ) : null}
        {item.gone ? (
          <span className="text-[12px] text-subtle-foreground">
            {t('health.bulkMatch.item.gone')}
          </span>
        ) : status ? (
          <span className="text-[12px] text-subtle-foreground">
            {t(`health.bulkMatch.item.${status}`)}
          </span>
        ) : candidate ? (
          <span className="text-[12px] text-subtle-foreground">
            {changed.length
              ? t('health.bulkMatch.changes', { fields: formatList(changed, lang) })
              : t('health.bulkMatch.nothingToChange')}
          </span>
        ) : null}
      </div>
      <div className="flex shrink-0 flex-col items-end gap-1.5">
        {candidate ? (
          <Badge variant={scoreTone(item.score)}>
            {t('book.match.score', { score: item.score })}
          </Badge>
        ) : null}
        {item.outcome === 'review' && item.runner_up ? (
          <span className="text-[11.5px] text-subtle-foreground">
            {t('health.bulkMatch.runnerUp', { score: item.runner_up })}
          </span>
        ) : null}
        {item.gone ? null : (
          <span className="flex items-center gap-0.5">
            <Button
              variant="ghost"
              size="sm"
              onClick={onMatchByHand}
              aria-label={t('health.bulkMatch.matchByHand', { title })}
              aria-describedby={pathLine}
            >
              <span className="max-md:hidden">{t('health.bulkMatch.matchByHandShort')}</span>
              <Sparkles aria-hidden="true" className="md:hidden" />
            </Button>
            {item.outcome === 'none' && !status ? (
              <AddItLink button title={title} href={addBookUrl(item.book)} />
            ) : null}
            {/* The book page in a new tab, to listen or look closer without leaving the review. */}
            <Link
              {...bookRoute(item.library_id, item.path)}
              target="_blank"
              rel="noopener noreferrer"
              className={buttonVariants({ variant: 'ghost', size: 'icon-sm' })}
              aria-label={t('health.bulkMatch.openBook', { title })}
              aria-describedby={pathLine}
            >
              <ExternalLink aria-hidden="true" />
            </Link>
          </span>
        )}
      </div>
    </li>
  );
}
