import type { TFunction } from 'i18next';
import { matchRunActive } from '@/api/hooks';
import type {
  MatchChange,
  MatchOutcome,
  MatchRun,
  MatchRunItem,
  MatchRunList,
  MatchRunMode,
  MatchScope,
} from '@/api/types';
import { runtimeOff } from '@/features/book/match-model';
import { formatHourMinute, formatNumber } from '@/lib/format';
import { rangeOf } from '@/features/library/books/use-selection';

// Bulk matching on Health > Not matched (STYLEGUIDE.md "Health triage"): what the
// card shows, which books an apply takes, and how a
// marketplace is named. Kept out of the components so the rules are testable.

/** What the card shows: a way to start, a run working, or one waiting for review. */
export type BulkPhase = 'idle' | 'matching' | 'ready' | 'applying';

/** How a run that failed or was stopped ended (Health's last run line and
 * Settings' automatic run line), or undefined for any other status. */
export function stoppedRunText(run: MatchRun, t: TFunction, lang: string): string | undefined {
  switch (run.status) {
    case 'failed':
      return t(`health.bulkMatch.last.failed.${run.error || 'internal'}`);
    case 'cancelled':
    case 'interrupted':
      return run.auto
        ? t('health.bulkMatch.autoStopped', { formatted: formatNumber(run.counts.applied, lang) })
        : t(`health.bulkMatch.last.${run.status}`);
    default:
      return undefined;
  }
}

/** Only confident and review items can be applied, skipped or failed. When an
 * admin stops an apply, some of the run's recorded review items are already done. */
export function heldForReview(run: MatchRun): number {
  if (run.status !== 'ready') return 0;
  const c = run.counts;
  const confidentDone = c.auto - c.pending;
  const reviewDone = Math.max(0, c.applied + c.skipped + c.failed - confidentDone);
  return Math.max(0, c.review - reviewDone);
}

export function bulkPhase(run: MatchRun | undefined): BulkPhase {
  switch (run?.status) {
    case 'matching':
    case 'applying':
      return run.status;
    // A ready run with nothing left to apply is as good as done.
    case 'ready':
      return run.counts.pending + heldForReview(run) > 0 ? 'ready' : 'idle';
    default:
      return 'idle';
  }
}

/** The server lists runs newest first. Keep unfinished reviews ahead of run history. */
export function cardRun(runs: readonly MatchRun[]): MatchRun | undefined {
  return runs.find(matchRunActive) ?? runs.find((run) => bulkPhase(run) === 'ready') ?? runs[0];
}

export function matchingNewBooks(status: MatchRunList['auto_match']): boolean {
  return status?.state === 'waiting' || status?.state === 'working';
}

/** The automatic run Health's card picks when it shows one, so Settings' line counts the same run. */
export function autoCardRun(runs: readonly MatchRun[]): MatchRun | undefined {
  return cardRun(runs.filter((run) => run.auto));
}

/** While a failed run holds matching on add back: why, and when it starts again
 * (Health's card and Settings' row). Undefined while nothing holds. */
export function autoRetryText(
  status: MatchRunList['auto_match'],
  t: TFunction,
  lang: string,
): string | undefined {
  const time = formatHourMinute(status?.retry_at ?? '', lang);
  if (!time) return undefined;
  return status?.retry_reason === 'metadata_unavailable'
    ? t('health.bulkMatch.autoRetry', { time })
    : t('health.bulkMatch.autoRetryOther', { time });
}

/**
 * Whether the card offers the review of a run with nothing left to apply, to see
 * the books it didn't find and their best scores (server#307): a run that
 * matched and found books it couldn't match, weak matches among them.
 */
export function seesNotFound(run: MatchRun | undefined): boolean {
  return (
    !!run &&
    bulkPhase(run) === 'idle' &&
    (run.status === 'ready' || run.status === 'applied') &&
    run.counts.none > 0
  );
}

/**
 * The tab the review opens on: a run seen for what it didn't find (seesNotFound)
 * opens on those, whatever else it holds (an applied run keeps the confident
 * books left out and the ones never put in); else the confident books while any
 * wait (a repick's are all confident), else the ones to review.
 */
export function firstReviewTab(run: MatchRun): MatchOutcome {
  if (seesNotFound(run)) return 'none';
  return run.counts.pending || run.mode === 'repick' ? 'auto' : 'review';
}

/**
 * Whether the review can apply anything: only a ready run takes an apply
 * (catalog.BeginApply), so an applied one seen for what it didn't find is to
 * read, with no picks and no Apply.
 */
export function canApply(run: MatchRun): boolean {
  return run.status === 'ready';
}

/** The details a match run holds a review item for (matchrun's Detail* constants). */
const HOLD_REASONS = [
  'identifier_disagrees',
  'identifier_elsewhere',
  'dramatization_only',
  'length_differs',
] as const;

/** One of them: what the review has wording for (the row's HOLD_TEXT). */
export type HoldReason = (typeof HOLD_REASONS)[number];

/**
 * Every reason a review item is held for: the run records them all (server#352),
 * `holds` when there is more than one, else its detail alone.
 */
export function holdReasons(item: Pick<MatchRunItem, 'detail' | 'holds'>): HoldReason[] {
  const all = item.holds ?? (item.detail ? [item.detail] : []);
  return all.filter((d): d is HoldReason => (HOLD_REASONS as readonly string[]).includes(d));
}

/** A held recording's plain length band, the server's meta.PlausibleRuntimeOff. */
const LENGTH_TOLERANCE = 0.1;

/**
 * The book's length now and its proposed recording's, in seconds, for an item
 * held for its length (among its reasons or alone). Undefined when either is
 * unknown, or the item isn't held for it.
 */
export function heldLengths(
  item: Pick<MatchRunItem, 'detail' | 'holds' | 'proposal' | 'book'>,
): { book: number; recording: number } | undefined {
  const book = item.book.duration ?? 0;
  const off = runtimeOff(item.proposal.runtime_min, book);
  // Older items lack the run's tolerance: the plain band then.
  if (off === undefined || off <= (item.proposal.length_tolerance ?? LENGTH_TOLERANCE))
    return undefined;
  return holdReasons(item).includes('length_differs')
    ? { book, recording: (item.proposal.runtime_min ?? 0) * 60 }
    : undefined;
}

/**
 * The books a run answered: the ones it checked, less those the community
 * service never answered for (error items), so a run stopped early says how
 * many it really checked (server#352).
 */
export function answeredCount(run: MatchRun): number {
  return Math.max(0, run.done - run.counts.error);
}

/**
 * The run was stopped early by the community service's outage (server#306): it
 * is ready, or applied since, with the answers it got, and the books it never
 * reached are for the next run.
 */
export function stoppedEarly(run: MatchRun): boolean {
  return (
    (run.status === 'ready' || run.status === 'applied') && run.error === 'metadata_unavailable'
  );
}

/** What the run is counting: the books matched, or (applying) the matches applied. */
export function runProgress(run: MatchRun): { done: number; total: number } {
  return run.status === 'applying'
    ? { done: run.apply_done, total: run.apply_total }
    : { done: run.done, total: run.total };
}

/** How far the run has got, 0..1 (undefined while it has nothing to count). */
export function runFraction(run: MatchRun): number | undefined {
  const { done, total } = runProgress(run);
  return total > 0 ? done / total : undefined;
}

/**
 * The admin's picks in the review: confident books left out, and books that
 * needed review put in.
 */
export interface Picks {
  exclude: ReadonlySet<number>;
  include: ReadonlySet<number>;
}

export const NO_PICKS: Picks = { exclude: new Set(), include: new Set() };

export const withId = (set: ReadonlySet<number>, id: number) => new Set(set).add(id);
export const withoutId = (set: ReadonlySet<number>, id: number) => {
  const next = new Set(set);
  next.delete(id);
  return next;
};

/** Whether an apply takes the item: confident unless left out, a review one only if put in. */
export function isChosen(
  item: MatchRunItem,
  picks: Picks,
  mode: MatchRunMode = 'match',
  scope: MatchScope = 'fill',
): boolean {
  if (!isPickable(item, mode, scope)) return false;
  return item.outcome === 'auto' ? !picks.exclude.has(item.id) : picks.include.has(item.id);
}

/**
 * Whether the item has a checkbox at all: a candidate, not applied yet, its book
 * still there and not matched since the run (an apply leaves that one alone).
 */
export function isPickable(
  item: MatchRunItem,
  mode: MatchRunMode = 'match',
  scope: MatchScope = 'fill',
): boolean {
  const change = item.changes[scope];
  return (
    (item.outcome === 'auto' || item.outcome === 'review') &&
    !item.applied &&
    !item.gone &&
    !item.matched_since &&
    // A refresh may heal its recorded match without changing fields or art.
    // Match and repick may still attach or change an identifier.
    (mode !== 'refresh' ||
      Boolean(change && (change.match || change.cover || change.fields.length)))
  );
}

/** Flips one item's pick. */
export function togglePick(picks: Picks, item: MatchRunItem): Picks {
  const flip = (set: ReadonlySet<number>) =>
    set.has(item.id) ? withoutId(set, item.id) : withId(set, item.id);
  return item.outcome === 'auto'
    ? { ...picks, exclude: flip(picks.exclude) }
    : { ...picks, include: flip(picks.include) };
}

/**
 * A Shift-click on `item`: every pickable item from the last one clicked
 * (`anchor`, an item id) to this one, in `shown` (the tab's list as shown),
 * takes the state this one takes; the ones in between with no checkbox, or
 * matched by hand from the review (`byHand`, ids: leaveOut took them out and
 * their rows may still show a checkbox until the list reads again), are
 * skipped. Just this one flips when the anchor isn't in the list (none yet,
 * or clicked on another tab).
 */
export function togglePickRange(
  picks: Picks,
  shown: readonly MatchRunItem[],
  anchor: number | undefined,
  item: MatchRunItem,
  byHand: ReadonlySet<number> = new Set(),
  mode: MatchRunMode = 'match',
  scope: MatchScope = 'fill',
): Picks {
  const chosen = !isChosen(item, picks, mode, scope);
  const exclude = new Set(picks.exclude);
  const include = new Set(picks.include);
  for (const it of rangeOf(shown, anchor, item, (x) => x.id)) {
    if (!isPickable(it, mode, scope) || (it !== item && byHand.has(it.id))) continue;
    // A confident one is in unless left out; a review one is out unless put in.
    const [ids, on] = it.outcome === 'auto' ? [exclude, !chosen] : [include, chosen];
    if (on) ids.add(it.id);
    else ids.delete(it.id);
  }
  return { ...picks, exclude, include };
}

/**
 * Leaves an item out of the apply, as a book matched by hand from the review is
 * (the server leaves it alone anyway: this keeps the apply's count true). One
 * already applied is no pick at all.
 */
export function leaveOut(picks: Picks, item: MatchRunItem): Picks {
  if (item.applied) return picks;
  return item.outcome === 'auto'
    ? { ...picks, exclude: withId(picks.exclude, item.id) }
    : { ...picks, include: withoutId(picks.include, item.id) };
}

/** Drops unavailable picks under this scope. The server filters recorded refresh
 * no-ops, so even a large refresh sends only explicit exclusions and missing books. */
export function picksForScope(
  picks: Picks,
  items: readonly MatchRunItem[],
  mode: MatchRunMode,
  scope: MatchScope,
): Picks {
  const exclude = new Set(picks.exclude);
  const include = new Set(picks.include);
  for (const item of items) {
    if (item.applied || isPickable(item, mode, scope)) continue;
    include.delete(item.id);
    if (item.outcome !== 'auto') continue;
    // Pickable but for having nothing to write: a refresh no-op.
    const noop = mode === 'refresh' && !item.gone && !item.matched_since;
    if (!noop) exclude.add(item.id);
  }
  return { exclude, include };
}

/** Keep this margin aligned with internal/matchrun.AutoLead (Classify). */
const AUTO_LEAD = 10;

export function hasCloseScore(item: MatchRunItem): boolean {
  return (
    item.outcome === 'review' &&
    item.runner_up > 0 &&
    item.score - item.runner_up < AUTO_LEAD &&
    holdReasons(item).length === 0
  );
}

/** The apply request for the picks. */
export function applyRequest(scope: MatchScope, picks: Picks) {
  return { scope, exclude: [...picks.exclude], include: [...picks.include] };
}

/** One thing a review row says a scope changes: the cover, a field, or the community match. */
export type ChangePart = { kind: 'cover' } | { kind: 'field'; field: string } | { kind: 'match' };

/**
 * What a review row lists a change as: the cover, then the fields, then the
 * community match when it is what matches the book (a store listing with no ASIN
 * or ISBN, or a refresh healing a merged work). Beside an ASIN or ISBN it is
 * implied, so it isn't listed.
 */
export function changeParts(change: MatchChange | undefined): ChangePart[] {
  if (!change) return [];
  const parts: ChangePart[] = [
    ...(change.cover ? [{ kind: 'cover' } as const] : []),
    ...change.fields.map((field) => ({ kind: 'field', field }) as const),
  ];
  if (change.match && !change.fields.some((f) => f === 'asin' || f === 'isbn')) {
    parts.push({ kind: 'match' });
  }
  return parts;
}
