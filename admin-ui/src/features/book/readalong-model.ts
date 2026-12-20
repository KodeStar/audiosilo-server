import type {
  AdminBook,
  AdminBookEbook,
  AdminLibrary,
  BridgeJob,
  ReadalongEstimate,
  ServerInfo,
} from '@/api/types';
import { isOpen } from '@/features/bridge/bridge-model';
import {
  coverageDown,
  FEATURE_READALONG,
  FEATURE_READALONG_NARRATION,
  generateResult,
  isServerCancelled,
  KIND_DETECT,
  KIND_GENERATE,
  newestBlocker,
} from '@/features/bridge/generate-model';

// The book page's Read-along card (Bridge Phase 3c): the book's read-along map
// (Book.readalong: where each sentence of its ebook is spoken in its audio),
// and making it with the Bridge's readalong.align job, per book only. Pure: no
// React, no i18n instance; callers pass the keys these return to t().

/**
 * The oldest Bridge release that makes read-alongs: the console names it to
 * an admin whose Bridge is older (online, without the readalong family).
 */
export const READALONG_BRIDGE_VERSION = '0.5.0';

/**
 * Where the Bridge stands for making a read-along: `ready` (online, offering
 * the readalong family: it aligns with speech recognition, no agent and no
 * community metadata), `too_old` (online, an older release without it),
 * `offline` (paired, its heartbeat late), `none` (no Bridge paired) or
 * `unknown` (none online, and whether one is paired not known: the server or
 * the Bridge status not loaded yet, or failed), which claims neither.
 * `paired` is the Bridge status's (GET /admin/bridge), read only while no
 * Bridge is online.
 */
export type ReadalongBridge = 'ready' | 'too_old' | 'offline' | 'none' | 'unknown';

export function readalongBridge(
  server: ServerInfo | undefined,
  paired: boolean | undefined,
): ReadalongBridge {
  if (!server) return 'unknown';
  if (server.capabilities.bridge) {
    if (!server.bridge) return 'offline';
    return server.bridge.features.includes(FEATURE_READALONG) ? 'ready' : 'too_old';
  }
  if (server.capabilities.bridge === false && paired === undefined) return 'unknown';
  return paired ? 'offline' : 'none';
}

/** Whether ebook is the EPUB the Bridge made from the book's narration (catalog.Ebook.Narration). */
export function isNarrationEbook(
  ebook: Pick<AdminBookEbook, 'source'> | null | undefined,
): boolean {
  return ebook?.source === 'transcript';
}

/**
 * Whether a read-along for this book would be made from its narration, as the
 * server decides it (api.narrationReadalong): no real ebook (none, or the one
 * a read-along made from the narration), the library's switch on, and the
 * online Bridge able to. False while any of them isn't known.
 */
export function narrationReadalong(
  server: ServerInfo | undefined,
  library: Pick<AdminLibrary, 'kind' | 'readalong_from_narration'> | undefined,
  book: Pick<AdminBook, 'ebook'>,
): boolean {
  return (
    (!book.ebook || isNarrationEbook(book.ebook)) &&
    library?.kind === 'books' &&
    library.readalong_from_narration === true &&
    server?.bridge?.features.includes(FEATURE_READALONG_NARRATION) === true
  );
}

/**
 * Whether the page should follow the book's read-along jobs: a server that
 * knows the Bridge (on or off), for a book with an ebook (the job needs one)
 * or one whose read-along would be made from its narration.
 */
export function readalongJobsKnown(
  server: ServerInfo | undefined,
  book: Pick<AdminBook, 'ebook'>,
  fromNarration = false,
): boolean {
  return server?.capabilities.bridge !== undefined && (Boolean(book.ebook) || fromNarration);
}

/** The kinds whose open job refuses a new read-along job (the server's generate_open, detect_open). */
const READALONG_BLOCKER_KINDS: readonly string[] = [KIND_GENERATE, KIND_DETECT];

/**
 * Whether a job keeps a read-along job from being queued for its book: a
 * generate or chapter detection job open in any state, parked too (a read-along
 * cancels neither: they run over the same audio), unless it is being cancelled.
 */
export function blocksReadalong(j: Pick<BridgeJob, 'kind' | 'state' | 'cancel_requested'>) {
  return READALONG_BLOCKER_KINDS.includes(j.kind) && isOpen(j.state) && !j.cancel_requested;
}

/** The book's newest job that keeps a read-along from being queued now, if any. */
export function readalongBlocker(jobs: readonly BridgeJob[] | undefined): BridgeJob | undefined {
  return newestBlocker(jobs, READALONG_BLOCKER_KINDS, blocksReadalong);
}

/** What the book has: a map that is ready, one made for another ebook or audio, or none. */
export type ReadalongMapState = 'ready' | 'stale' | 'none';

/** What the Read-along card shows. */
export interface ReadalongView {
  map: ReadalongMapState;
  /**
   * A ready map's share of the ebook's text lined up, rounded down to a whole
   * percent (0.996 reads 99%, never 100%), as a fraction.
   */
  coverage?: number;
  /** When a ready map was made. */
  generatedAt?: string;
  /** A stale map's sentence key (book.readalong.stale.<reason>). */
  staleKey?: string;
  /** The offer: Make, or Make again over a map the book has; none while it can't be queued. */
  action?: 'make' | 'remake';
  /** The open generate or detect job it waits for (its status shows instead of the offer). */
  blocker?: BridgeJob;
  /**
   * No offer because of the Bridge (ADMIN-03, S265-DIALOG): what the card says
   * instead, with a link to Settings > Bridge. Only where it helps: a stale map
   * or a failed job (it needs making again), or a Bridge too old to make one;
   * never while it isn't known whether one is paired.
   */
  bridgeNote?: Exclude<ReadalongBridge, 'ready' | 'unknown'>;
}

/** The stale reasons with a sentence of their own (the rest read as the generic one). */
const STALE_REASONS = ['ebook_changed', 'audio_changed'];

/**
 * The Read-along card for a book: its map (Book.readalong), and the offer,
 * only while a Bridge that makes read-alongs is online (`available`), the book
 * has an ebook or its read-along would be made from its narration
 * (`fromNarration`, narrationReadalong), its read-along job isn't open (its
 * status shows; a parked one waits for someone on the Bridge), and no generate
 * or detect job holds it.
 */
export function readalongView(
  book: Pick<AdminBook, 'ebook' | 'readalong'>,
  job: Pick<BridgeJob, 'state'> | undefined,
  jobs: readonly BridgeJob[] | undefined,
  bridge: ReadalongBridge,
  fromNarration = false,
): ReadalongView {
  const r = book.readalong;
  const view: ReadalongView = { map: r?.state ?? 'none' };
  if (r?.state === 'ready') {
    if (r.coverage !== undefined) view.coverage = coverageDown(r.coverage);
    if (r.generated_at) view.generatedAt = r.generated_at;
  } else if (r?.state === 'stale') {
    view.staleKey = `book.readalong.stale.${STALE_REASONS.includes(r.reason ?? '') ? r.reason : 'other'}`;
  }
  const blocker = readalongBlocker(jobs);
  if (blocker) view.blocker = blocker;
  // A narration EPUB alone isn't an ebook to line up: only made again from
  // the narration (the server refuses it otherwise, 409 no_ebook).
  const ownEbook = !!book.ebook && !isNarrationEbook(book.ebook);
  if ((!ownEbook && !fromNarration) || blocker || (job && isOpen(job.state))) return view;
  if (bridge === 'ready') {
    view.action = r ? 'remake' : 'make';
  } else if (
    bridge !== 'unknown' &&
    (bridge === 'too_old' || r?.state === 'stale' || job?.state === 'failed')
  ) {
    view.bridgeNote = bridge;
  }
  return view;
}

/**
 * Whether the card shows the book's last read-along job under the map: an
 * open, parked or failed one, and a cancelled one the server gave a reason
 * for. A done job shows only when it says more than the map: not over a ready
 * map it made (the map's line already says how much lined up), unless it
 * reused a transcript, and never over a stale one (that map is out of date).
 */
export function readalongJobShown(
  map: ReadalongMapState,
  job: Pick<BridgeJob, 'state' | 'error_code' | 'result'> | undefined,
): boolean {
  if (!job) return false;
  if (job.state === 'cancelled') return isServerCancelled(job);
  if (job.state !== 'done') return true;
  if (map === 'stale') return false;
  return map !== 'ready' || generateResult(job.result)?.transcribed === false;
}

/**
 * Whether the card shows at all: the book has an ebook (or its read-along
 * would be made from its narration), and a map, an offer or a job to show.
 */
export function readalongCardShown(
  book: Pick<AdminBook, 'ebook' | 'readalong'>,
  view: ReadalongView,
  job: Pick<BridgeJob, 'state'> | undefined,
  fromNarration = false,
): boolean {
  if (!book.ebook && !fromNarration) return false;
  return (
    view.map !== 'none' ||
    view.action !== undefined ||
    view.blocker !== undefined ||
    view.bridgeNote !== undefined ||
    !!job
  );
}

/** What the confirmation says and allows, from the read-along estimate. */
export interface ReadalongDialogView {
  /** The Bridge can't write to the book's library: the server refuses the job. */
  notWritable: boolean;
  /**
   * The job can be queued: the library is writable, the book has an ebook of
   * its own or the read-along is made from its narration (`from_narration`), and the
   * Bridge isn't one too old to make it (the server would refuse the kind).
   * An offline Bridge doesn't stop it: the job waits for it.
   */
  canConfirm: boolean;
  /**
   * The transcription line: `kept` (the Bridge still keeps the transcript,
   * until `keptUntil`), `transcribes` (it doesn't: up to the whole audio),
   * `again` (nor, for a book that has a read-along or an ebook written from its
   * narration, so it was transcribed before), or `unknown` (a Bridge that
   * doesn't report: up to it, less if it kept one).
   */
  transcript: 'kept' | 'transcribes' | 'again' | 'unknown';
  keptUntil?: string;
}

export function readalongDialogView(
  e: Pick<ReadalongEstimate, 'writable' | 'ebook' | 'from_narration' | 'transcripts' | 'readalong'>,
  bridge: ReadalongBridge,
): ReadalongDialogView {
  const narrated = isNarrationEbook(e.ebook);
  const view: ReadalongDialogView = {
    notWritable: !e.writable,
    canConfirm:
      e.writable &&
      ((e.ebook !== null && !narrated) || e.from_narration === true) &&
      bridge !== 'too_old',
    transcript: !e.transcripts
      ? 'unknown'
      : e.transcripts.held
        ? 'kept'
        : e.readalong || narrated
          ? 'again'
          : 'transcribes',
  };
  if (e.transcripts?.held && e.transcripts.until) view.keptUntil = e.transcripts.until;
  return view;
}
