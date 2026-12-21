import { ASIN, ISBN } from '@/lib/book-identifiers';
import {
  FITTED_STATUSES,
  OVERRIDE_FIELDS,
  isLabelField,
  type AdminBookDetail,
  type AdminChapter,
  type AdminFile,
  type BookEditRequest,
  type BridgeJob,
  type BookRef,
  type CommunityChaptersDetail,
  type FieldSource,
  type FieldValue,
  type FolderMode,
  type OverrideField,
  type PairToken,
} from '@/api/types';
import { detectChosenNote, detectRowJob } from '@/features/health/issues-model';
import { hasIdentifier } from '@/features/library/series/series-model';
import { formatSeriesPosition } from '@/lib/format';
import { checkLabels, labelsText } from '@/lib/labels';
import type { Phrase } from '@/lib/phrase';
import { sameSeries } from '@/lib/series-key';
import {
  CONTROL,
  CONTROL_IN_TEXT,
  MAX_SERIES_INDEX,
  MAX_SHORT,
  NUMBER,
  parseSeriesRange,
} from './field-rules';
import {
  moreSeriesRefs,
  moreSeriesText,
  parseMoreSeries,
  positionText,
  seriesRef,
} from './more-series';

// The book page's logic, kept out of the components so it is unit-tested: field
// validation (the server's normalizeOverride rules, so a value is refused here
// with a message under the field before a save is tried), the unsaved edits and
// their diff, and the chapter ribbon's segment math.

/** Unsaved edits: what the admin typed per field, before normalizing. */
export type Drafts = Partial<Record<OverrideField, string>>;

/** A field's value as the server would store it, or the i18n key of why it can't. */
export interface FieldCheck {
  value: string;
  error?: string;
}

const MAX_DESCRIPTION = 20000;
const MAX_LANGUAGE = 64;
const PUBLISHED = /^\d{4}(-\d{2}(-\d{2})?)?$/;

/** A string's length in characters (code points), as the server counts it (utf8.RuneCountInString). */
export const runes = (s: string) => [...s].length;

/** Whether a YYYY[-MM[-DD]] string names a real date. */
function realDate(v: string): boolean {
  const [y, m = 1, d = 1] = v.split('-').map(Number);
  if (m < 1 || m > 12) return false;
  const date = new Date(0);
  date.setUTCFullYear(y, m - 1, d);
  return date.getUTCMonth() === m - 1 && date.getUTCDate() === d;
}

/** Mirrors catalog.normalizeOverride: trims, normalizes, and refuses what the server would. */
export function checkField(field: OverrideField, raw: string): FieldCheck {
  let v = raw.trim();
  switch (field) {
    case 'title':
    case 'subtitle':
    case 'author':
    case 'narrator':
    case 'series':
    case 'publisher':
      if (runes(v) > MAX_SHORT) return { value: v, error: 'book.invalid.tooLong' };
      if (CONTROL.test(v)) return { value: v, error: 'book.invalid.control' };
      if (field === 'title' && !v) return { value: v, error: 'book.invalid.title' };
      return { value: v };
    case 'language':
      if (runes(v) > MAX_LANGUAGE || CONTROL.test(v)) {
        return { value: v, error: 'book.invalid.language' };
      }
      return { value: v };
    case 'abridged':
      v = v.toLowerCase();
      if (v && v !== 'true' && v !== 'false') return { value: v, error: 'book.invalid.abridged' };
      return { value: v };
    case 'genres':
    case 'tags':
      return checkLabels(v);
    case 'description':
      v = v.replaceAll('\r', '');
      if (runes(v) > MAX_DESCRIPTION) return { value: v, error: 'book.invalid.tooLong' };
      if (CONTROL_IN_TEXT.test(v)) return { value: v, error: 'book.invalid.control' };
      return { value: v };
    case 'series_index': {
      if (!v) return { value: '' };
      // A range, an omnibus of books 1-3: stored as "1-3".
      const range = parseSeriesRange(v);
      if (range) return { value: formatSeriesPosition(range.start, range.end) };
      const n = Number(v);
      if (!NUMBER.test(v) || n < 0 || n > MAX_SERIES_INDEX) {
        return { value: v, error: 'book.invalid.seriesIndex' };
      }
      // formatSeriesPosition: 0 is no position.
      return { value: n === 0 ? '' : String(n) };
    }
    case 'more_series':
      return parseMoreSeries(v);
    case 'published':
      if (!v) return { value: '' };
      if (!PUBLISHED.test(v) || !realDate(v)) return { value: v, error: 'book.invalid.published' };
      return { value: v };
    case 'asin':
      v = v.toUpperCase();
      if (v && !ASIN.test(v)) return { value: v, error: 'book.invalid.asin' };
      return { value: v };
    case 'isbn':
      v = v.toUpperCase().replace(/[- ]/g, '');
      if (v && !ISBN.test(v)) return { value: v, error: 'book.invalid.isbn' };
      return { value: v };
  }
}

/**
 * A stored value as it is shown and edited: more_series as its line, a label
 * list as its labels apart by commas, the rest as they are (abridged's words:
 * shownValue).
 */
export function displayValue(field: OverrideField, value: string): string {
  if (field === 'more_series') return moreSeriesText(value);
  if (isLabelField(field)) return labelsText(value);
  return value;
}

/** A stored value in words: displayValue, with abridged's "true"/"false" said. */
export function shownValue(
  t: (key: string) => string,
  field: OverrideField,
  value: string,
): string {
  if (field === 'abridged') return value ? t(`book.abridged.${value}`) : '';
  return displayValue(field, value);
}

/**
 * The drafts after a field is committed: leaving the value as it was shown, or
 * typing the saved value back (as the server would store it), drops the draft,
 * so the save bar counts real changes.
 */
export function commitDraft(
  drafts: Drafts,
  field: OverrideField,
  raw: string,
  current: string,
): Drafts {
  const next = { ...drafts };
  const check = checkField(field, raw);
  const unchanged =
    raw === current ||
    raw === displayValue(field, current) ||
    (!check.error && check.value === current);
  if (unchanged) delete next[field];
  else next[field] = raw;
  return next;
}

/**
 * The drafts after a field is committed against the saved fields: commitDraft,
 * and for the series the swap the server would make (commitSeriesDraft).
 */
export function commitField(
  drafts: Drafts,
  field: OverrideField,
  raw: string,
  fields: Record<OverrideField, FieldValue>,
): Drafts {
  return field === 'series'
    ? commitSeriesDraft(drafts, raw, fields)
    : commitDraft(drafts, field, raw, fields[field].value);
}

/** The other series and position a series swap writes, in stored form. */
export interface SeriesSwap {
  more_series: string;
  series_index: string;
}

/**
 * What making `name` the main series does to the saved other series, as the
 * server's catalog.seriesSwap does it: when name is one of them (in any
 * spelling, sameSeries) and not the saved main series, the list with its entry replaced by the
 * old main series at its saved position (left out when there was none; an entry
 * already naming it gives way), and name's position there as the series_index.
 * undefined when there is nothing to swap (or the old main can't be listed).
 */
export function seriesSwap(
  fields: Record<OverrideField, FieldValue>,
  name: string,
): SeriesSwap | undefined {
  const old = fields.series.value;
  const list = moreSeriesRefs(fields.more_series.value);
  const at = list.findIndex((s) => sameSeries(s.name, name));
  if (!name || sameSeries(name, old) || at < 0) return undefined;
  const oldMain = old ? [seriesRef(old, fields.series_index.value)] : [];
  const swapped = list.flatMap((s, i) => (i === at ? oldMain : sameSeries(s.name, old) ? [] : [s]));
  const more = parseMoreSeries(JSON.stringify(swapped));
  if (more.error) return undefined;
  return {
    more_series: more.value,
    series_index: checkField('series_index', positionText(list[at])).value,
  };
}

/**
 * The series committed, with the swap the server would make drafted beside it
 * (seriesSwap), so the fields and the save dialog show it before saving and the
 * save sends it: the other series and the position follow the series, unless the
 * admin drafted the other series themselves (as the server swaps nothing for an
 * edit that sets them). A swap an earlier commit drafted is taken back first, so
 * committing the old name back leaves no drafts; a position the admin typed stays.
 */
function commitSeriesDraft(
  drafts: Drafts,
  raw: string,
  fields: Record<OverrideField, FieldValue>,
): Drafts {
  const swapFor = (d: Drafts) => {
    if (d.series === undefined) return undefined;
    const series = checkField('series', d.series);
    return series.error ? undefined : seriesSwap(fields, series.value);
  };
  const drafted = (field: 'more_series' | 'series_index', value: string | undefined) =>
    drafts[field] !== undefined && checkField(field, drafts[field]).value === value;
  const before = swapFor(drafts);
  let next = commitDraft(drafts, 'series', raw, fields.series.value);
  if (drafted('more_series', before?.more_series)) delete next.more_series;
  if (drafted('series_index', before?.series_index)) delete next.series_index;
  if (next.more_series !== undefined) return next; // the admin's own list
  const swap = swapFor(next);
  if (!swap) return next;
  next = commitDraft(
    next,
    'more_series',
    moreSeriesDraft(swap.more_series),
    fields.more_series.value,
  );
  if (next.series_index === undefined) {
    next = commitDraft(next, 'series_index', swap.series_index, fields.series_index.value);
  }
  return next;
}

/** A stored other-series list as a draft: its line, or the list itself when the line can't say it. */
function moreSeriesDraft(stored: string): string {
  const line = moreSeriesText(stored);
  return parseMoreSeries(line).value === stored ? line : stored;
}

/** The fields whose draft the server would refuse, with the message key for each. */
export function draftErrors(drafts: Drafts): Partial<Record<OverrideField, string>> {
  const out: Partial<Record<OverrideField, string>> = {};
  for (const f of OVERRIDE_FIELDS) {
    const raw = drafts[f];
    if (raw === undefined) continue;
    const { error } = checkField(f, raw);
    if (error) out[f] = error;
  }
  return out;
}

/** One line of the save dialog's diff. */
export interface DiffRow {
  field: OverrideField;
  before: string;
  after: string;
  source: FieldSource;
}

/** The unsaved edits as a diff against the saved values, in display order. */
export function diffRows(drafts: Drafts, fields: Record<OverrideField, FieldValue>): DiffRow[] {
  return OVERRIDE_FIELDS.filter((f) => drafts[f] !== undefined).map((f) => ({
    field: f,
    before: fields[f].value,
    after: checkField(f, drafts[f]!).value,
    source: fields[f].source,
  }));
}

/**
 * The PATCH that saves the drafts against the saved fields (an emptied optional
 * field sets ""). A series the server would swap in (seriesSwap), sent without
 * the other series, also sends them as saved: the admin took back the swap
 * commitField drafted (typed the list back), so the server's swap
 * (catalog.seriesSwap, which an edit naming more_series skips) mustn't make it
 * behind the dialog's back. A swap that can't be made (the old main series can't
 * be listed) sends nothing extra, so the server refuses it rather than the
 * saved list dropping the old main series.
 */
export function saveRequest(
  drafts: Drafts,
  fields: Record<OverrideField, FieldValue>,
): BookEditRequest {
  const set: Partial<Record<OverrideField, string>> = {};
  for (const f of OVERRIDE_FIELDS) {
    const raw = drafts[f];
    if (raw !== undefined) set[f] = checkField(f, raw).value;
  }
  if (set.series !== undefined && set.more_series === undefined && seriesSwap(fields, set.series)) {
    set.more_series = fields.more_series.value;
  }
  return { set };
}

/**
 * The PATCH that undoes a change saved at once (a revert, "No number"): the value
 * the field had, from the source it had, or a revert of one that wasn't locked.
 * before and after are the fields either side of the change. A series revert
 * that left a series the book listed swapped them on the server (seriesSwap),
 * so its undo sends the other series and position as they were too: an edit
 * naming more_series swaps nothing, so the three come back exactly. A position
 * nobody had edited is reverted, not set: a blank edit says an admin cleared it.
 */
export function undoRequest(
  field: OverrideField,
  before: Record<OverrideField, FieldValue>,
  after: Record<OverrideField, FieldValue>,
): BookEditRequest {
  if (!before[field].locked) return { revert: [field] };
  const set: Partial<Record<OverrideField, string>> = { [field]: before[field].value };
  const request: BookEditRequest = {
    set,
    source: before[field].source === 'community' ? 'community' : 'edited',
  };
  if (field === 'series' && after.more_series.value !== before.more_series.value) {
    set.more_series = before.more_series.value;
    if (before.series_index.locked) set.series_index = before.series_index.value;
    else request.revert = ['series_index'];
  }
  return request;
}

/**
 * Whether a field that undoing a change would write (request: undoRequest) is no
 * longer as the change left it (after): edited again since, here or by another
 * admin, so the undo would take that edit back instead.
 */
export function changedSince(
  request: BookEditRequest,
  after: Record<OverrideField, FieldValue>,
  now: Record<OverrideField, FieldValue>,
): boolean {
  const fields = [...Object.keys(request.set ?? {}), ...(request.revert ?? [])] as OverrideField[];
  return fields.some(
    (f) =>
      now[f].value !== after[f].value ||
      now[f].source !== after[f].source ||
      now[f].locked !== after[f].locked,
  );
}

// ---- files and chapters ----

/** A file's name as shown under its book: the part after the book's folder. */
export function fileName(filePath: string, bookPath: string): string {
  if (filePath.startsWith(`${bookPath}/`)) return filePath.slice(bookPath.length + 1);
  return filePath.slice(filePath.lastIndexOf('/') + 1);
}

/** Files in play order. */
export const sortFiles = (files: AdminFile[]) => [...files].sort((a, b) => a.seq - b.seq);

/** The chart colour of the n-th file (five, then they repeat). */
export const fileColor = (n: number) => `var(--chart-${(n % 5) + 1})`;

export interface RibbonSegment {
  index: number;
  /** flex-grow: the chapter's length. */
  flex: number;
  /** Position of the chapter's file in play order. */
  file: number;
  /** --ch: the file's colour, alternate chapters lighter. */
  color: string;
}

/** One ribbon segment per chapter, sized by length and coloured by file. */
export function ribbonSegments(chapters: AdminChapter[], files: AdminFile[]): RibbonSegment[] {
  const order = new Map(sortFiles(files).map((f, i) => [f.path, i]));
  return chapters.map((c, i) => {
    const file = order.get(c.file_path) ?? 0;
    return {
      index: c.index,
      flex: Math.max(c.end - c.start, 0.001),
      file,
      color: `color-mix(in oklab, ${fileColor(file)} ${i % 2 ? 62 : 86}%, var(--card))`,
    };
  });
}

/** The strip under the ribbon for a multi-file book: each file by its length. */
export function fileStrip(files: AdminFile[], bookPath: string) {
  return sortFiles(files).map((f, i) => ({
    path: f.path,
    name: fileName(f.path, bookPath),
    flex: Math.max(f.duration, 0.001),
    color: fileColor(i),
  }));
}

/**
 * How long a book with fewer than two chapters runs before Health lists it under
 * books without chapters: catalog/issues.go's longWithoutChapters, two hours.
 */
const LONG_WITHOUT_CHAPTERS = 2 * 3600;

/** Chapters worth a plain warning: none, or one that runs over two hours. */
export function chapterProblem(
  chapters: AdminChapter[],
  duration: number,
): 'none' | 'single' | undefined {
  if (chapters.length === 0) return 'none';
  if (chapters.length === 1 && duration > LONG_WITHOUT_CHAPTERS) return 'single';
  return undefined;
}

/**
 * The Chapters card's chapter detection (BRIDGE-08), as the read-along card
 * shows its job: the book's newest `chapters.detect` job while it is queued,
 * working or parked, or how it ended (failed, or done: none were found, or
 * they don't stand) while the book still lacks chapters, so an old failure
 * says nothing once chapters came another way, and Detect chapters,
 * offered as Health offers it for the same book (`canDetect`: an online Bridge
 * that detects chapters, a book library): a book over two hours with fewer than
 * two chapters, no chapter source chosen and no chapters edited (the server
 * refuses those: chapters_chosen, chapters_edited), and no detection holding
 * it back (one open and not being cancelled: detectRowJob).
 * Undefined when there is neither a job to show nor an offer.
 */
export function detectCard(
  detail: Pick<AdminBookDetail, 'book' | 'chapters' | 'chapter_source' | 'chapter_choice'>,
  job: BridgeJob | undefined,
  canDetect: boolean,
): { job?: BridgeJob; offer: boolean } | undefined {
  const lacking =
    detail.book.duration > LONG_WITHOUT_CHAPTERS && (detail.chapters ?? []).length < 2;
  // Health's row rules (detectRowJob, detectChosenNote), with an ended job
  // shown only while the book still lacks chapters (Health lists only those).
  const row = detectRowJob(job);
  const shown = row && (row.open || lacking) ? row.job : undefined;
  const chosen = detectChosenNote('detect', {
    chapters_source: detail.chapter_source,
    chapter_choice: detail.chapter_choice || undefined,
  });
  const offer = canDetect && lacking && !row?.holds && !chosen;
  return shown || offer ? { job: shown, offer } : undefined;
}

// ---- community chapters ----

/** What the Chapters card says about the community's chapters, and the one thing it offers. */
export interface CommunityState {
  /** The status line. */
  line: Phrase;
  /** The edit its button makes (a chapter_source), if any, and the button's label key. */
  action?: { source: NonNullable<BookEditRequest['chapter_source']>; label: string };
  /** The chapters the community titles differently (a titles status). */
  titles: NonNullable<CommunityChaptersDetail['title_diffs']>;
  /** Notes under the line: chapters this copy lacks, starts that may be off, a merge hint. */
  notes: Phrase[];
}

/**
 * Whether the community chapter check can look a book up: by its ASIN or ISBN
 * (meta.RecordingChapters). A book matched to a store listing has neither, matched
 * as it is (`book.matched`), so it has nothing to check.
 */
export function canCheckChapters(d: Pick<AdminBookDetail, 'book'>): boolean {
  return hasIdentifier(d.book);
}

/**
 * The community chapters of a book page, in words (null when there is nothing to
 * say: a book with no ASIN or ISBN is never checked). Durations are formatted by
 * the caller's `duration`.
 */
export function communityState(
  d: AdminBookDetail,
  duration: (seconds: number) => string,
): CommunityState | null {
  const cc = d.community_chapters;
  if (!cc) {
    return canCheckChapters(d)
      ? { line: { key: 'book.community.unchecked' }, titles: [], notes: [] }
      : null;
  }
  const det = cc.detail;
  const count = det?.community_chapters ?? 0;
  const local = det?.local_chapters ?? 0;
  const out: CommunityState = {
    line: { key: `book.community.why.${cc.status}` },
    titles: [],
    notes: [],
  };
  const using = d.chapter_source === 'community';
  if (cc.stale) {
    out.line = { key: 'book.community.stale' };
    return out;
  }
  if (using) {
    const key =
      cc.status === 'fill'
        ? 'book.community.usingFill'
        : cc.status === 'refine'
          ? 'book.community.usingRefine'
          : 'book.community.using';
    out.line = { key, values: { count, local } };
    out.action = { source: 'files', label: 'book.community.useFiles' };
  } else {
    switch (cc.status) {
      case 'fill':
        // Only the admin's choice keeps a fill out: back to automatic uses it.
        out.line = { key: 'book.community.offFill', values: { count } };
        out.action = { source: 'auto', label: 'book.community.use' };
        break;
      case 'refine':
        out.line = { key: 'book.community.refine', values: { count, local } };
        out.action = { source: 'community', label: 'book.community.useDetailed' };
        break;
      case 'restructure':
        out.line = { key: 'book.community.restructure', values: { count, local } };
        out.action = { source: 'community', label: 'book.community.use' };
        break;
      case 'titles': {
        // Only the differences still standing: a title the admin took is done.
        const now = new Map(d.chapters.map((c) => [c.index, c.title]));
        out.titles = (det?.title_diffs ?? []).filter((t) => now.get(t.index) !== t.community);
        out.line = out.titles.length
          ? { key: 'book.community.titles', values: { count: out.titles.length } }
          : { key: 'book.community.same' };
        break;
      }
      case 'same':
        out.line = { key: 'book.community.same' };
        break;
      case 'length_mismatch':
        out.line.values = {
          local: duration(det?.local_duration ?? 0),
          community: duration(det?.community_duration ?? 0),
        };
        break;
      case 'crosses_files':
        out.line.values = {
          title: det?.straddle?.title ?? '',
          from: fileName(det?.straddle?.from ?? '', d.book.path),
          to: fileName(det?.straddle?.to ?? '', d.book.path),
        };
        out.notes.push({ key: 'book.community.mergeHint' });
        break;
    }
  }
  // An edited list stands over the community's: nothing to switch to or take.
  if (d.chapter_source === 'edited') {
    out.action = undefined;
    out.titles = [];
    if (out.line.key === 'book.community.titles') out.line = { key: 'book.community.same' };
    out.notes.push({ key: 'book.community.edited' });
  }
  if (d.community_check_failed) out.notes.unshift({ key: 'book.community.lastFailed' });
  if (FITTED_STATUSES.includes(cc.status)) {
    if (det?.omitted?.length) {
      out.notes.push({ key: 'book.community.omitted', values: { titles: det.omitted.join(', ') } });
    }
    if (using && det?.approximate) {
      out.notes.push({ key: 'book.community.approximate', values: { count: det.approximate } });
    }
  }
  return out;
}

/**
 * The Chapters card's own chapter-source control, beside the community's (which
 * covers its own list): back to the file's chapters over the ones found in the
 * narration (`files`), or back to automatic over a chosen source the book isn't
 * using the community's for (`auto`: found chapters a files choice keeps out
 * stand in again, and a choice no longer holds Detect chapters back), with a
 * note saying what the choice does now. None while the community's part offers
 * a source of its own, so the card never shows two, and none over an edited list.
 */
export function chapterSourceAction(
  d: Pick<AdminBookDetail, 'chapter_source' | 'chapter_choice' | 'generated_chapters_fit'>,
  community: Pick<CommunityState, 'action'> | null,
): { source: 'files' | 'auto'; label: string; note?: string } | undefined {
  if (d.chapter_source === 'generated') {
    return { source: 'files', label: 'book.community.useFiles' };
  }
  // An edited list stands over any choice: its own line offers Revert.
  if (d.chapter_source === 'edited') return undefined;
  if (!d.chapter_choice || d.chapter_source === 'community' || community?.action) return undefined;
  return {
    source: 'auto',
    label: 'book.chapters.useAuto',
    note:
      d.chapter_choice === 'files' && d.generated_chapters_fit
        ? 'book.chapters.chosen.hidesFound'
        : `book.chapters.chosen.${d.chapter_choice}`,
  };
}

// ---- the rest of the page ----

/** The i18n key for a folder's detection. */
export function detectionKey(override: FolderMode | ''): string {
  return override === 'book'
    ? 'book.disk.pinnedBook'
    : override === 'collection'
      ? 'book.disk.pinnedSplit'
      : 'book.disk.automatic';
}

export const COVER_TYPES = ['image/jpeg', 'image/png', 'image/webp'];
/** catalog.SetCover's ceiling. */
export const MAX_COVER_BYTES = 5 * 1024 * 1024;

/** Why an image can't be a cover (an i18n key), or undefined when it can. */
export function coverFileProblem(file: { size: number; type: string }): string | undefined {
  if (!COVER_TYPES.includes(file.type)) return 'book.cover.unsupported';
  if (file.size > MAX_COVER_BYTES) return 'book.cover.tooLarge';
  return undefined;
}

/** "M4B · AAC · 4 files": a book's format, codec and (for several) file count. */
export function audioLine(
  b: { format: string; codec: string; file_count: number },
  t: (key: string, values: { count: number }) => string,
): string {
  return [
    b.format.toUpperCase(),
    b.codec.toUpperCase(),
    b.file_count > 1 ? t('book.hero.files', { count: b.file_count }) : '',
  ]
    .filter(Boolean)
    .join(' · ');
}

/**
 * Where a web player tab opened from the console goes ("Listen in player", the
 * setup flow's web player): the player's connect page on this origin (never the
 * pairing's web_url, whose base may be the public_url, another origin), which
 * exchanges the token, or skips it when that browser is already signed in as
 * `userId` (sid + uid name the connection), and opens `book` when given.
 */
export function playerConnectUrl(pairing: PairToken, userId: number, book?: BookRef): string {
  const q = new URLSearchParams({
    token: pairing.pairing_token,
    sid: pairing.server_id,
    uid: String(userId),
  });
  if (book) {
    q.set('book', String(book.library_id));
    q.set('path', book.path);
  }
  return `/web/connect?${q.toString()}`;
}
