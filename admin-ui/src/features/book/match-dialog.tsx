import { useCallback, useRef, useState } from 'react';
import { Radio } from '@base-ui/react/radio';
import { RadioGroup } from '@base-ui/react/radio-group';
import { useQueryClient } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import {
  ArrowRight,
  Check,
  ChevronLeft,
  ExternalLink,
  LoaderCircle,
  RotateCw,
  Search,
  Sparkles,
} from 'lucide-react';
import { ApiError, api, type MatchBy } from '@/api/client';
import {
  cachedCommunityCover,
  invalidateBookCover,
  keys,
  settleBookEdit,
  useAdminBook,
  useBookCount,
  useCommunityCover,
  useMatchCandidates,
  useMatchProposal,
} from '@/api/hooks';
import type { AdminBookDetail, MatchCandidate, MatchRecording, OverrideField } from '@/api/types';
import { BookCover, CoverArt } from '@/components/book-cover';
import { ProvenanceMarker } from '@/components/provenance';
import { QueryError } from '@/components/query-error';
import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Checkbox } from '@/components/ui/checkbox';
import {
  Dialog,
  DialogBody,
  DialogClose,
  DialogContent,
  DialogFooter,
} from '@/components/ui/dialog';
import { NativeSelect } from '@/components/ui/native-select';
import { errorMessage, toastError } from '@/lib/errors';
import { formatDuration, formatNumber } from '@/lib/format';
import { toast } from '@/lib/toast';
import { cn } from '@/lib/utils';
import { addBookUrl } from '@/lib/meta-site';
import { regionTag } from '@/lib/regions';
import { AddItLink, NotInDatabase } from './add-to-community';
import { shownValue } from './book-model';
import {
  acceptRequest,
  candidateAuthors,
  communityCover,
  compareRows,
  defaultRecording,
  lengthComparison,
  onlyWeak,
  parseMatchQuery,
  scoreTone,
  seriesSplitFrom,
  type CompareRow,
  type LengthCompare,
} from './match-model';

const clip = (s: string, n: number) => (s.length > n ? `${s.slice(0, n - 3)}...` : s);

/**
 * Match with community metadata (STYLEGUIDE.md "Match with community"): find
 * the work (by the book's own facts, words, or an ASIN / ISBN), then compare
 * field by field and accept the ticked ones. The admin's own edits start
 * unticked, and so does the community cover for a book with art of its own.
 * The book's recorded match starts picked, and a book with no ASIN or ISBN can be
 * matched to a work with nothing else taken (its recorded match is what matches it).
 * Covers are fetched by the server (the console's CSP loads no other host's
 * images). Each opening starts afresh, at the search.
 *
 * It reads the book itself, only while open (on the book page that's the page's
 * own query, already loaded); opened elsewhere (the bulk match's review) it waits
 * for it, or says why it didn't load. `onMatched` hears that something was
 * written to the book.
 */
export function MatchDialog({
  open,
  onOpenChange,
  libraryId,
  path,
  onMatched,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  libraryId: number;
  path: string;
  onMatched?: () => void;
}) {
  const { t } = useTranslation();
  const [step, setStep] = useState<Step>('search');
  // Back to the search on opening (the step names the dialog, so it lives out here).
  const [wasOpen, setWasOpen] = useState(open);
  if (open !== wasOpen) {
    setWasOpen(open);
    if (open) setStep('search');
  }
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        size="lg"
        tone="community"
        icon={Sparkles}
        title={step === 'search' ? t('book.match.title') : t('book.match.compareTitle')}
        description={
          step === 'search' ? t('book.match.description') : t('book.match.compareDescription')
        }
      >
        {open ? (
          <MatchLoader
            libraryId={libraryId}
            path={path}
            step={step}
            onStep={setStep}
            onDone={() => {
              onMatched?.();
              onOpenChange(false);
            }}
          />
        ) : null}
      </DialogContent>
    </Dialog>
  );
}

/** The book the dialog matches, loaded (or why it didn't), then the dialog's body. */
function MatchLoader({
  libraryId,
  path,
  ...body
}: {
  libraryId: number;
  path: string;
  step: Step;
  onStep: (step: Step) => void;
  onDone: () => void;
}) {
  const { t } = useTranslation();
  const book = useAdminBook(libraryId, path);
  if (book.data) return <MatchBody detail={book.data} {...body} />;
  if (book.isError) {
    return (
      <DialogBody>
        <QueryError
          title={t('book.error')}
          error={book.error}
          onRetry={() => void book.refetch()}
        />
      </DialogBody>
    );
  }
  return (
    <DialogBody className="flex flex-col gap-2" role="status" aria-label={t('common.loading')}>
      {[0, 1, 2].map((i) => (
        <div key={i} className="skel h-16 rounded-[12px]" />
      ))}
    </DialogBody>
  );
}

type Step = 'search' | 'compare';

function MatchBody({
  detail,
  step,
  onStep: setStep,
  onDone,
}: {
  detail: AdminBookDetail;
  step: Step;
  onStep: (step: Step) => void;
  /** Closes the dialog once something was written to the book. */
  onDone: () => void;
}) {
  const { t } = useTranslation();
  const b = detail.book;
  const [query, setQuery] = useState(detail.match_query);
  const [by, setBy] = useState<MatchBy>({});
  const [pickId, setPickId] = useState<string>();
  const [recId, setRecId] = useState<string>();
  const search = useMatchCandidates(b.library_id, b.path, by, true);
  const candidates = search.data ?? [];
  // The book's recorded match: its work starts picked when the search finds it,
  // else the candidate the server added for it (`recorded`: under the work it
  // was merged into when its id was retired).
  const current = detail.community_match;
  const picked =
    candidates.find((c) => c.work_id === (pickId ?? current?.work_id)) ??
    (pickId === undefined ? candidates.find((c) => c.recorded) : undefined) ??
    candidates[0];
  // Keep the opening pick visible, even when the server appended it last.
  const scrolled = useRef(false);
  const scrollToInitialPick = useCallback((row: HTMLElement | null) => {
    if (row && !scrolled.current) {
      row.scrollIntoView({ block: 'nearest', behavior: 'instant' });
      scrolled.current = true;
    }
  }, []);
  // The recording chosen here, else the recorded one while its work still lists it,
  // else the likeliest.
  const recordingOf = (c: MatchCandidate, id = recId) => {
    const recs = c.recordings ?? [];
    const recorded = c.work_id === current?.work_id ? current.recording_id : undefined;
    return (
      recs.find((r) => r.id === id) ?? recs.find((r) => r.id === recorded) ?? defaultRecording(c)
    );
  };
  const rec = picked ? recordingOf(picked) : undefined;
  return step === 'search' ? (
    <>
      <DialogBody className="flex flex-col gap-3.5">
        <form
          role="search"
          className="flex flex-wrap items-center gap-2"
          onSubmit={(e) => {
            e.preventDefault();
            setBy(parseMatchQuery(query));
            setPickId(undefined);
            setRecId(undefined);
          }}
        >
          <label className="flex h-[38px] min-w-0 flex-1 basis-64 items-center gap-2 rounded-md border border-input bg-card px-3 focus-within:border-ring focus-within:shadow-[0_0_0_3px_color-mix(in_oklab,var(--ring)_20%,transparent)]">
            <Search className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
            <input
              value={query}
              onChange={(e) => setQuery(e.target.value)}
              aria-label={t('book.match.searchLabel')}
              className="h-full min-w-0 flex-1 bg-transparent text-sm outline-none"
            />
            <span className="hidden text-[12px] whitespace-nowrap text-subtle-foreground md:inline">
              {t('book.match.idHint')}
            </span>
          </label>
          <Button type="submit" variant="outline">
            {t('book.match.search')}
          </Button>
        </form>
        <Candidates
          search={search}
          candidates={candidates}
          picked={picked}
          pickedRef={pickId === undefined && !search.isFetching ? scrollToInitialPick : undefined}
          bookSeconds={b.duration}
          addUrl={addBookUrl({
            // A submitted search names the book; else the book's own identifiers.
            ...(by.asin || by.isbn || by.q
              ? { asin: by.asin, isbn: by.isbn, query: by.q }
              : { asin: b.asin, isbn: b.isbn }),
            title: b.title,
            author: b.author,
          })}
          bookTitle={b.title || b.path}
          recordingOf={recordingOf}
          onPick={(id) => {
            setPickId(id);
            setRecId(undefined);
          }}
        />
      </DialogBody>
      <DialogFooter>
        <DialogClose render={<Button type="button" variant="ghost" />}>
          {t('common.cancel')}
        </DialogClose>
        <Button onClick={() => setStep('compare')} disabled={!picked}>
          {t('book.match.compareFields')}
          <ArrowRight aria-hidden="true" />
        </Button>
      </DialogFooter>
    </>
  ) : picked ? (
    <MatchCompare
      key={JSON.stringify([picked.work_id, rec?.id])}
      detail={detail}
      picked={picked}
      by={by}
      rec={rec}
      onRecording={setRecId}
      onBack={() => setStep('search')}
      onDone={onDone}
    />
  ) : null;
}

function MatchCompare({
  by,
  detail,
  picked,
  rec,
  onRecording,
  onBack,
  onDone,
}: {
  detail: AdminBookDetail;
  picked: MatchCandidate;
  by: MatchBy;
  rec?: MatchRecording;
  onRecording: (id: string) => void;
  onBack: () => void;
  onDone: () => void;
}) {
  const { t, i18n } = useTranslation();
  const lang = i18n.resolvedLanguage ?? 'en';
  const qc = useQueryClient();
  const b = detail.book;
  const query = useMatchProposal(b.library_id, b.path, by, picked.work_id, rec?.id);
  const proposal = query.data;
  const [choices, setChoices] = useState<Partial<Record<OverrideField, boolean>>>({});
  const [coverChoice, setCoverChoice] = useState<boolean>();
  const [busy, setBusy] = useState(false);
  // An Accept refused because the book changed since this proposal was made
  // (409 book_changed: another tab, another admin, a run). Shown until the next.
  const [changed, setChanged] = useState(false);
  // A plan for the book as it is now (asked again after a refusal, or when the
  // window is focused again after an edit in another tab) starts the ticks from
  // that plan: one ticked before may be over that edit now (server#607). The
  // first plan read sets none (another edition remounts this, keyed above).
  const [ticksBasis, setTicksBasis] = useState(proposal?.basis);
  if (proposal?.basis && proposal.basis !== ticksBasis) {
    setTicksBasis(proposal.basis);
    if (ticksBasis) {
      setChoices({});
      setCoverChoice(undefined);
    }
  }
  // The cover is outside the basis: a plan that sees another cover (one uploaded
  // in another tab) starts a ticked cover from that plan too (server#706). An
  // untick stands: taking no cover is never over the new one, and a version
  // that moved with no new cover (a rescan of a book with none) must not tick
  // the cover again behind the admin's back.
  const [coverSeen, setCoverSeen] = useState(proposal?.cover_version);
  if (proposal?.cover_version !== undefined && proposal.cover_version !== coverSeen) {
    setCoverSeen(proposal.cover_version);
    if (coverSeen !== undefined && coverChoice !== false) setCoverChoice(undefined);
  }
  // A series rename that would take the book away from the rest of its series
  // starts unticked (server#669): the count says whether others are there.
  // The series row is the same whichever way it's ticked (the tick only picks
  // between the plans' more_series and series_index).
  const planSeries = proposal
    ? compareRows(detail.fields, proposal).find((r) => r.field === 'series')
    : undefined;
  const splitFrom = seriesSplitFrom(planSeries);
  const seriesCount = useBookCount(
    { library_id: b.library_id, series: splitFrom ?? '' },
    splitFrom !== undefined,
  );
  // A count still loading (or the last proposal's, shown while this one's loads).
  const checkingSplit =
    splitFrom !== undefined && (seriesCount.isPending || seriesCount.isPlaceholderData);
  // The count includes this book. One that failed can't say the book is alone:
  // the rename starts unticked all the same, saying it couldn't check.
  const countFailed =
    splitFrom !== undefined && seriesCount.isError && seriesCount.data === undefined;
  const siblings = splitFrom !== undefined ? Math.max(0, (seriesCount.data ?? 1) - 1) : 0;
  const take = {
    ...choices,
    series: choices.series ?? (siblings > 0 || countFailed ? false : undefined),
  };
  const rows = proposal ? compareRows(detail.fields, proposal, take.series) : [];
  const ticks = new Set(
    rows.filter((r) => r.offered && (take[r.field] ?? r.planned)).map((r) => r.field),
  );
  const seriesNote =
    splitFrom && (siblings > 0 || countFailed) ? (
      <span className="mt-1 block text-[12px] font-normal text-warning">
        {countFailed
          ? t('book.match.seriesSplitUnknown', { current: splitFrom, next: planSeries?.theirs })
          : t('book.match.seriesSplit', {
              count: siblings,
              n: formatNumber(siblings, lang),
              current: splitFrom,
              next: planSeries?.theirs,
            })}
      </span>
    ) : undefined;
  const coverUrl = proposal?.cover_url ?? communityCover(picked, rec);
  const coverTick =
    coverChoice ?? (proposal?.cover === true && cachedCommunityCover(qc, coverUrl) !== null);
  const taking = ticks.size + Number(coverTick);
  const recordAlone = proposal?.match_alone || proposal?.records_offered;

  // A refusal of the proposal as stale wrote nothing: ask for the book and the
  // proposal again (its new basis starts the ticks afresh), saying why. Accept
  // waits for both: the new plan beside the book as this tab last read it would
  // offer a field against the value it had before the change.
  const changedSince = (err: unknown) => {
    if (!(err instanceof ApiError && err.code === 'book_changed')) return false;
    setChanged(true);
    void Promise.allSettled([
      qc.invalidateQueries({ queryKey: keys.book(b.library_id, b.path), exact: true }),
      query.refetch(),
    ]).then(() => setBusy(false));
    return true;
  };

  const accept = async () => {
    if (!proposal) return;
    setBusy(true);
    setChanged(false);
    // The work and recording go with the ticked fields (acceptRequest's match),
    // before the cover. With no field ticked the cover goes first, then the match
    // alone when the plan records a new match or a changed offered identifier.
    // A refresh keeps an unticked offered identifier out (server#330). A cover that
    // fails still leaves nothing changed. Another work beside the book's own
    // ASIN or ISBN leaves the recorded match as it is.
    const edit = () =>
      api
        .editBook(b.library_id, b.path, acceptRequest(rows, ticks, proposal))
        .then((next) => settleBookEdit(qc, next));
    try {
      if (ticks.size) await edit();
    } catch (err) {
      if (changedSince(err)) return;
      setBusy(false);
      toastError(t('book.match.acceptFailed'), err);
      return;
    }
    const failed = (err: unknown) => err ?? new Error('failed');
    // The cover goes in only over the cover this proposal saw (409 book_changed
    // when another tab put one in since).
    const coverErr: unknown = coverTick
      ? await api
          .setCommunityCover(b.library_id, b.path, coverUrl, proposal.cover_version)
          .then(() => undefined, failed)
      : undefined;
    if (coverErr) {
      // With nothing taken, a cover changed since is the stale proposal's refusal.
      if (!ticks.size && changedSince(coverErr)) return;
      toastError(
        t(ticks.size ? 'book.match.coverFailedFieldsTaken' : 'book.match.coverFailed'),
        coverErr,
        { too_large: 'book.cover.tooLarge' },
      );
      // With nothing taken, stay, so the admin can try again or untick it.
      if (ticks.size) onDone();
      else setBusy(false);
      return;
    }
    const matchErr: unknown =
      !ticks.size && recordAlone ? await edit().then(() => undefined, failed) : undefined;
    // The cover's reads wait for the match: a read of the book racing it could land
    // after it, and show the book unmatched.
    if (coverTick) invalidateBookCover(qc, b);
    if (matchErr) {
      // With a cover taken, that is a change: closed below with the reason.
      if (!coverTick && changedSince(matchErr)) return;
      toastError(
        t(coverTick ? 'book.match.matchFailedCoverTaken' : 'book.match.matchFailed'),
        matchErr,
      );
      // A cover taken is a change, so close; with nothing taken, stay.
      if (coverTick) onDone();
      else setBusy(false);
      return;
    }
    const tookEdits = rows.some((r) => ticks.has(r.field) && r.offered && r.source === 'edited');
    toast.add(
      taking
        ? {
            title: t('book.match.accepted', { count: taking }),
            description: tookEdits
              ? t('book.match.acceptedTitle', { title: picked.title })
              : t('book.match.acceptedBody'),
            type: 'success',
          }
        : { title: t('book.match.matchRecorded', { title: picked.title }), type: 'success' },
    );
    onDone();
  };

  return (
    <>
      <DialogBody className="flex flex-col gap-4">
        <CompareHeader
          candidate={picked}
          coverUrl={coverUrl}
          recording={rec}
          bookSeconds={b.duration}
          onRecording={onRecording}
        />
        {changed ? (
          <p role="alert" className="text-[13px] text-warning">
            {t('book.match.changedSince')}
          </p>
        ) : null}
        {query.isError ? (
          <QueryError
            title={t('book.match.compareError')}
            error={query.error}
            onRetry={() => void query.refetch()}
          />
        ) : !proposal ? (
          <div role="status" aria-label={t('common.loading')} className="skel h-40 rounded-lg" />
        ) : (
          <CompareTable
            rows={rows}
            ticks={ticks}
            notes={{ series: seriesNote }}
            onToggle={(field, on) => setChoices((was) => ({ ...was, [field]: on }))}
            cover={
              <CoverRow
                detail={detail}
                coverUrl={coverUrl}
                candidate={picked}
                on={coverTick}
                onToggle={setCoverChoice}
              />
            }
          />
        )}
      </DialogBody>
      <DialogFooter>
        <Button variant="ghost" className="mr-auto" onClick={onBack}>
          <ChevronLeft aria-hidden="true" />
          {t('book.match.back')}
        </Button>
        <DialogClose render={<Button type="button" variant="ghost" />}>
          {t('common.cancel')}
        </DialogClose>
        <Button
          onClick={() => void accept()}
          disabled={
            busy ||
            !proposal ||
            query.isFetching ||
            query.isError ||
            checkingSplit ||
            (taking === 0 && !recordAlone)
          }
        >
          {busy ? <LoaderCircle className="animate-spin" aria-hidden="true" /> : null}
          {taking ? t('book.match.accept', { count: taking }) : t('book.match.acceptMatch')}
        </Button>
      </DialogFooter>
    </>
  );
}

function recordingLine(
  rec: MatchRecording | undefined,
  t: (key: string, opts?: Record<string, unknown>) => string,
  lang: string,
): string {
  if (!rec) return '';
  const narrators = (rec.narrators ?? []).map((n) => n.name).join(', ');
  return [
    narrators ? t('book.match.readBy', { narrators }) : '',
    rec.runtime_min ? formatDuration(rec.runtime_min * 60, lang) : '',
    rec.publisher ?? '',
    rec.abridged ? t('book.match.abridged') : '',
  ]
    .filter(Boolean)
    .join(' · ');
}

/** A recording's length against the files, in words: matches, close, or how much longer or shorter. */
function lengthLabel(
  t: (key: string, opts?: Record<string, unknown>) => string,
  lang: string,
  length: NonNullable<LengthCompare>,
): string {
  if (length.kind === 'match') return t('book.match.lengthMatches');
  const key = length.kind === 'close' ? 'book.match.lengthClose' : `book.match.${length.kind}`;
  return t(key, { length: formatDuration(length.seconds, lang) });
}

function Candidates({
  search,
  candidates,
  picked,
  pickedRef,
  bookSeconds,
  addUrl,
  bookTitle,
  recordingOf,
  onPick,
}: {
  search: ReturnType<typeof useMatchCandidates>;
  candidates: MatchCandidate[];
  picked: MatchCandidate | undefined;
  pickedRef?: (row: HTMLElement | null) => void;
  bookSeconds: number;
  /** Add it on the community site, for when nothing matches (server#370), or nothing well (server#392). */
  addUrl: string;
  bookTitle: string;
  recordingOf: (c: MatchCandidate) => MatchRecording | undefined;
  onPick: (workId: string) => void;
}) {
  const { t, i18n } = useTranslation();
  const lang = i18n.resolvedLanguage ?? 'en';
  if (search.isPending) {
    return (
      <div className="flex flex-col gap-2" role="status" aria-label={t('book.match.searching')}>
        {[0, 1, 2].map((i) => (
          <div key={i} className="skel h-[84px] rounded-[12px]" />
        ))}
      </div>
    );
  }
  if (search.isError) {
    const err = search.error;
    // Turned off is for Server settings, not a retry; a 502 is metaserve itself down.
    const off = err instanceof ApiError && err.code === 'metadata_off';
    const message =
      err instanceof ApiError && err.status === 502
        ? t('book.match.unreachable')
        : errorMessage(err, t);
    return (
      <div
        role="alert"
        className="flex flex-wrap items-center justify-between gap-3 rounded-[12px] border px-4 py-3.5"
      >
        <p className="text-muted-foreground">{message}</p>
        {off ? null : (
          <Button variant="outline" size="sm" onClick={() => void search.refetch()}>
            <RotateCw aria-hidden="true" />
            {t('common.tryAgain')}
          </Button>
        )}
      </div>
    );
  }
  if (!candidates.length) {
    return (
      <div className="flex flex-col gap-3 rounded-[12px] border border-dashed px-4 py-5">
        <p className="text-center text-muted-foreground">{t('book.match.none')}</p>
        <NotInDatabase href={addUrl} title={bookTitle} className="text-center" />
      </div>
    );
  }
  return (
    <>
      <RadioGroup
        value={picked?.work_id ?? null}
        onValueChange={(v) => onPick(v as string)}
        aria-label={t('book.match.candidates')}
        className="flex flex-col gap-2"
      >
        {candidates.map((c) => {
          const rec = recordingOf(c);
          const length = lengthComparison(rec?.runtime_min, bookSeconds);
          const authors = candidateAuthors(c);
          return (
            <Radio.Root
              key={c.work_id}
              ref={c === picked ? pickedRef : undefined}
              value={c.work_id}
              className="group flex w-full cursor-pointer items-center gap-3 rounded-[12px] border bg-card px-3.5 py-3 text-left transition-colors duration-(--dur-1) outline-none hover:border-border-strong data-checked:border-brand data-checked:bg-[color-mix(in_oklab,var(--brand)_6%,var(--card))]"
            >
              <span className="grid size-[18px] shrink-0 place-items-center rounded-full border-[1.5px] border-border-strong group-data-checked:border-brand">
                <Radio.Indicator className="size-2.5 rounded-full bg-brand" />
              </span>
              <span className="w-14 shrink-0">
                <CommunityCover url={communityCover(c, rec)} title={c.title} author={authors} />
              </span>
              <span className="flex min-w-0 flex-1 flex-col gap-0.5">
                <b className="font-semibold [overflow-wrap:anywhere]">
                  {c.title}
                  {c.subtitle ? (
                    <span className="font-medium text-muted-foreground"> · {c.subtitle}</span>
                  ) : null}
                </b>
                <span className="text-[12.5px] text-muted-foreground">
                  {[authors, recordingLine(rec, t, lang)].filter(Boolean).join(' · ')}
                </span>
                {rec?.asins?.[0] || rec?.isbns?.[0] ? (
                  <span className="font-mono text-[12px] text-subtle-foreground">
                    {rec.asins?.[0] || rec.isbns?.[0]}
                    {rec.asins?.[0] && rec.asin_region ? ` · ${regionTag(rec.asin_region)}` : ''}
                  </span>
                ) : null}
              </span>
              <span className="flex shrink-0 flex-col items-end gap-1 text-right">
                {c.recorded ? (
                  // Named, not matched: the book's recorded match, which the
                  // search missed (server#331), says so instead of a score.
                  <Badge variant="secondary">{t('book.match.recorded')}</Badge>
                ) : (
                  <Badge variant={scoreTone(c.score)}>
                    {t('book.match.score', { score: Math.round(c.score) })}
                  </Badge>
                )}
                {length ? (
                  <span className="text-[11.5px] text-subtle-foreground">
                    {lengthLabel(t, lang, length)}
                  </span>
                ) : null}
              </span>
            </Radio.Root>
          );
        })}
      </RadioGroup>
      {onlyWeak(candidates) ? (
        <p className="text-[13px] text-muted-foreground">
          {t('book.match.weakOnly')} <AddItLink href={addUrl} title={bookTitle} />
        </p>
      ) : null}
    </>
  );
}

/** A community cover the server fetched (useCommunityCover), or the procedural cover. */
function CommunityCover({ url, title, author }: { url: string; title: string; author: string }) {
  const cover = useCommunityCover(url);
  return (
    <CoverArt src={cover.data} pending={!!url && cover.isPending} title={title} author={author} />
  );
}

/**
 * One row of the compare table: a checkbox when the community offers a value
 * (else a check), the field, then what the server has and what the community has.
 * Below sm the row stacks (server#668): the tick and the field on a line, then
 * each value under a small label, so the community's stays on a phone's screen.
 */
function CompareRowShell({
  label,
  offered,
  on,
  onToggle,
  dim,
  mine,
  theirs,
  theirsClassName,
}: {
  label: string;
  offered: boolean;
  on: boolean;
  onToggle: (on: boolean) => void;
  /** The community agrees: the row recedes. */
  dim?: boolean;
  mine: React.ReactNode;
  theirs: React.ReactNode;
  theirsClassName?: string;
}) {
  const { t } = useTranslation();
  // The stacked form's label above each value (the table's column headers from sm up).
  const stackedLabel = (text: string) => (
    <span className="mb-0.5 block text-[11.5px] text-muted-foreground sm:hidden">{text}</span>
  );
  return (
    <tr
      className={cn(
        'align-top max-sm:grid max-sm:grid-cols-[auto_minmax(0,1fr)] max-sm:py-1',
        dim && 'opacity-55',
        on && 'bg-[color-mix(in_oklab,var(--brand)_7%,transparent)]',
      )}
    >
      <td className="px-3 py-2.5 max-sm:pr-0">
        {offered ? (
          <Checkbox
            checked={on}
            onCheckedChange={onToggle}
            aria-label={t('book.match.acceptField', { field: label })}
          />
        ) : (
          <Check className="size-[15px] text-subtle-foreground" aria-hidden="true" />
        )}
      </td>
      <th scope="row" className="px-2 py-2.5 text-left font-semibold whitespace-nowrap">
        {label}
      </th>
      <td className="px-2 py-2.5 max-sm:col-start-2 max-sm:py-1">
        {stackedLabel(t('book.match.yours'))}
        {mine}
      </td>
      <td className={cn('px-3 py-2.5 max-sm:col-start-2 max-sm:px-2 max-sm:py-1', theirsClassName)}>
        {stackedLabel(t('book.match.theirs'))}
        {theirs}
      </td>
    </tr>
  );
}

/** The compare table's cover row: the book's art beside the community's, ticked to take it. */
function CoverRow({
  detail,
  coverUrl,
  candidate,
  on,
  onToggle,
}: {
  detail: AdminBookDetail;
  coverUrl: string;
  candidate: MatchCandidate;
  on: boolean;
  onToggle: (on: boolean) => void;
}) {
  const { t } = useTranslation();
  const b = detail.book;
  return (
    <CompareRowShell
      label={t('book.match.cover')}
      offered={!!coverUrl}
      on={on}
      onToggle={onToggle}
      mine={
        b.has_cover ? (
          <span className={cn('block w-14', on && 'opacity-55')}>
            <BookCover
              libraryId={b.library_id}
              path={b.path}
              title={b.title}
              author={b.author}
              size={160}
              version={b.cover_version}
            />
          </span>
        ) : (
          <i className="text-subtle-foreground">{t('book.match.empty')}</i>
        )
      }
      theirs={
        coverUrl ? (
          <span className="block w-14">
            <CommunityCover
              url={coverUrl}
              title={candidate.title}
              author={candidateAuthors(candidate)}
            />
          </span>
        ) : (
          <i className="text-subtle-foreground">{t('book.match.notProvided')}</i>
        )
      }
    />
  );
}

function CompareHeader({
  candidate: c,
  coverUrl,
  recording,
  bookSeconds,
  onRecording,
}: {
  candidate: MatchCandidate;
  coverUrl: string;
  recording: MatchRecording | undefined;
  bookSeconds: number;
  onRecording: (id: string) => void;
}) {
  const { t, i18n } = useTranslation();
  const lang = i18n.resolvedLanguage ?? 'en';
  const authors = candidateAuthors(c);
  const recs = c.recordings ?? [];
  const length = lengthComparison(recording?.runtime_min, bookSeconds);
  return (
    <div className="flex flex-wrap items-center gap-3.5">
      <span className="w-[52px] shrink-0">
        <CommunityCover url={coverUrl} title={c.title} author={authors} />
      </span>
      <div className="flex min-w-0 flex-1 basis-60 flex-col gap-1">
        <b className="font-semibold [overflow-wrap:anywhere]">{c.title}</b>
        {recs.length > 1 || (recs.length === 1 && !recording) ? (
          <label className="flex flex-wrap items-center gap-2 text-[12.5px] text-muted-foreground">
            {t('book.match.edition')}
            <NativeSelect
              className="max-w-full flex-1 basis-56"
              value={recording?.id ?? ''}
              onChange={(e) => onRecording(e.target.value)}
            >
              {!recording ? <option value="">{t('book.match.pickEdition')}</option> : null}
              {recs.map((r) => (
                <option key={r.id} value={r.id}>
                  {recordingLine(r, t, lang) || r.id}
                </option>
              ))}
            </NativeSelect>
          </label>
        ) : (
          <span className="text-[12.5px] text-muted-foreground">
            {recordingLine(recording, t, lang)}
          </span>
        )}
        {c.dramatization_only && !recording ? (
          <span className="text-[12.5px] text-warning [overflow-wrap:anywhere]">
            {t('book.match.dramatizationOnly')}
          </span>
        ) : null}
        {length ? (
          <span className="text-[12px] text-subtle-foreground">{lengthLabel(t, lang, length)}</span>
        ) : null}
      </div>
      {c.web_url ? (
        <a
          href={c.web_url}
          target="_blank"
          rel="noreferrer"
          className="inline-flex items-center gap-1 text-[12.5px] font-semibold text-brand-ink hover:underline"
        >
          {t('book.match.open')}
          <ExternalLink className="size-3.5" aria-hidden="true" />
        </a>
      ) : null}
    </div>
  );
}

function CompareTable({
  rows,
  ticks,
  notes,
  onToggle,
  cover,
}: {
  rows: CompareRow[];
  ticks: Set<OverrideField>;
  /** A line under a field's community value (a series rename that splits a series). */
  notes?: Partial<Record<OverrideField, React.ReactNode>>;
  onToggle: (field: OverrideField, on: boolean) => void;
  /** The cover row, first. */
  cover: React.ReactNode;
}) {
  const { t } = useTranslation();
  return (
    <div className="overflow-x-auto rounded-[12px] border">
      {/* Below sm the rows stack (CompareRowShell): no header, no minimum width. */}
      <table className="w-full text-[13px] max-sm:block sm:min-w-[520px]">
        <thead className="text-[12px] text-muted-foreground max-sm:hidden">
          <tr className="border-b text-left">
            <th className="w-10 px-3 py-2.5">
              <span className="sr-only">{t('book.match.take')}</span>
            </th>
            <th className="px-2 py-2.5 font-medium">{t('book.match.field')}</th>
            <th className="px-2 py-2.5 font-medium">{t('book.match.yours')}</th>
            <th className="px-3 py-2.5 font-medium">{t('book.match.theirs')}</th>
          </tr>
        </thead>
        <tbody className="divide-y max-sm:block">
          {cover}
          {rows.map((r) => {
            const on = ticks.has(r.field);
            return (
              <CompareRowShell
                key={r.field}
                label={t(`book.field.${r.field}`)}
                offered={r.offered}
                on={on}
                onToggle={(v) => onToggle(r.field, v)}
                dim={r.same}
                theirsClassName={cn('[overflow-wrap:anywhere]', on && 'font-[550] text-foreground')}
                mine={
                  <div className="flex flex-col items-start gap-1">
                    <span
                      className={cn(
                        '[overflow-wrap:anywhere]',
                        on && 'text-muted-foreground line-through',
                        r.field === 'description' && 'text-muted-foreground',
                      )}
                    >
                      {r.mine ? (
                        clip(shownValue(t, r.field, r.mine), 120)
                      ) : (
                        <i className="text-subtle-foreground">{t('book.match.empty')}</i>
                      )}
                    </span>
                    <ProvenanceMarker source={r.source} />
                  </div>
                }
                theirs={
                  r.revert ? (
                    <span>
                      {t('book.revert.label')} ·{' '}
                      {r.theirs ? shownValue(t, r.field, r.theirs) : t('book.match.empty')}
                    </span>
                  ) : r.same ? (
                    <span className="text-subtle-foreground">{t('book.match.same')}</span>
                  ) : r.theirs ? (
                    <>
                      {clip(shownValue(t, r.field, r.theirs), 150)}
                      {notes?.[r.field]}
                    </>
                  ) : (
                    <i className="text-subtle-foreground">{t('book.match.notProvided')}</i>
                  )
                }
              />
            );
          })}
        </tbody>
      </table>
    </div>
  );
}
