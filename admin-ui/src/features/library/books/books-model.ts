import type { BookFilter, BookListParams } from '@/api/client';
import {
  LABEL_FIELDS,
  type AdminBook,
  type AdminBookSort,
  type BookEditRequest,
  type FacetCount,
  type LabelField,
  type PersonProfile,
} from '@/api/types';
import type { CreditedPerson } from '@/api/hooks';
import { refKey } from '@/lib/book-route';
import { cleanLabels, labelKey } from '@/lib/labels';
import { portraitChoices, type PortraitSet } from '@/lib/portrait-model';
import { compact } from '@/lib/utils';
import type { Length, LibrarySearch, YesNo } from '../library-search';

// Library > Books, as pure functions: the URL's search params (LibrarySearch)
// as the API's filter and page request, the active-filter chips, the shelves'
// and tiles' issue flags, and the grid geometry the virtualizer needs. The
// components stay thin.

const HOUR = 3600;
const DAY_MS = 24 * 3600 * 1000;

/** How many books one keyset page asks for (the server caps it at 200). */
export const PAGE_SIZE = 60;
/** How many books a shelf shows. */
export const SHELF_SIZE = 12;

/** Newest, longest and largest read best first; names alphabetically. */
export function defaultOrder(sort: AdminBookSort): 'asc' | 'desc' {
  return sort === 'added' || sort === 'duration' || sort === 'size' ? 'desc' : 'asc';
}

/** The length chips as duration bounds in seconds (inclusive, as the server compares). */
export const LENGTH_RANGES: Record<Length, Pick<BookFilter, 'min_duration' | 'max_duration'>> = {
  short: { max_duration: 5 * HOUR },
  medium: { min_duration: 5 * HOUR, max_duration: 15 * HOUR },
  long: { min_duration: 15 * HOUR, max_duration: 30 * HOUR },
  epic: { min_duration: 30 * HOUR },
};

/**
 * The UTC calendar date `days` before `now` (YYYY-MM-DD). added_at is stored as
 * RFC 3339 UTC and the server compares a bare date as its prefix, so the date is
 * taken in UTC too.
 */
export function daysAgo(days: number, now: number): string {
  return new Date(now - days * DAY_MS).toISOString().slice(0, 10);
}

const yes = (v: YesNo | undefined) => (v === undefined ? undefined : v === 'yes');

/** The URL's filters as the API's (shared by the list and the facet counts). */
export function bookFilter(s: LibrarySearch, now: number): BookFilter {
  return compact<BookFilter>({
    q: s.q?.trim(),
    library_id: s.library,
    author: s.author,
    series: s.series,
    narrator: s.narrator,
    genre: s.genre,
    tag: s.tag,
    format: s.format,
    codec: s.codec,
    direct_playable: s.playback === undefined ? undefined : s.playback === 'direct',
    has_cover: yes(s.cover),
    has_chapters: yes(s.chapters),
    matched: yes(s.matched),
    edited: yes(s.edited),
    ...(s.length ? LENGTH_RANGES[s.length] : {}),
    added_after: s.added ? daysAgo(Number(s.added), now) : undefined,
  });
}

/**
 * The ordering a list opens in: one series in reading order, one author's books
 * in the order they came out, else by title.
 */
export function defaultSort(s: LibrarySearch): AdminBookSort {
  return s.series ? 'series' : s.author ? 'published' : 'title';
}

/** The list's ordering: the chosen one, else the filter's default. */
export const sortOf = (s: LibrarySearch): AdminBookSort => s.sort ?? defaultSort(s);

/** One page request of the full list (the cursor is added per page). */
export function listParams(s: LibrarySearch, now: number): Omit<BookListParams, 'cursor'> {
  const sort = sortOf(s);
  return { ...bookFilter(s, now), sort, order: s.order ?? defaultOrder(sort), limit: PAGE_SIZE };
}

/** The search params a filter chip stands for, in the chips' order. */
export const FILTER_KEYS = [
  'library',
  'author',
  'series',
  'narrator',
  'genre',
  'tag',
  'format',
  'codec',
  'playback',
  'cover',
  'matched',
  'chapters',
  'edited',
  'length',
  'added',
] as const;
export type FilterKey = (typeof FILTER_KEYS)[number];

/** The exact-value filters other screens link with; they have no group in the sheet. */
const EXACT: ReadonlySet<FilterKey> = new Set(['author', 'series', 'narrator']);

/** One active filter (a chip): a key and one of its values. */
export interface ActiveFilter {
  key: FilterKey;
  value: string;
}

/** Every active filter, one per value of the repeatable ones (format, codec). */
export function activeFilters(s: LibrarySearch): ActiveFilter[] {
  const out: ActiveFilter[] = [];
  for (const key of FILTER_KEYS) {
    const v = s[key];
    if (v === undefined) continue;
    for (const value of Array.isArray(v) ? v : [String(v)]) out.push({ key, value });
  }
  return out;
}

/** How many filters the sheet has on (the badge on the Filters button). */
export function sheetFilterCount(s: LibrarySearch): number {
  return activeFilters(s).filter((f) => !EXACT.has(f.key)).length;
}

/** No search and no filter: the shelves show above the list. */
export function isBrowsing(s: LibrarySearch): boolean {
  return !s.q?.trim() && activeFilters(s).length === 0;
}

/**
 * The one person the list is filtered to, whatever else filters it: undefined
 * without an author or narrator filter, or with both (two people).
 */
export function filteredPerson(s: LibrarySearch): CreditedPerson | undefined {
  if (s.author && s.narrator) return undefined;
  if (s.author) return { name: s.author, role: 'author' };
  return s.narrator ? { name: s.narrator, role: 'narrator' } : undefined;
}

/** What the header over one person's books shows of them; at least one of the two. */
export interface PersonAbout {
  portrait?: PortraitSet;
  description?: string;
}

/**
 * What there is to show of a person, or undefined for no header. `profile` is
 * the server's answer (null: neither a portrait nor a description); while it
 * isn't known (undefined: still asked for, or failed) the portrait the Authors
 * and Narrators screens already loaded for them stands in.
 */
export function personAbout(
  profile: PersonProfile | null | undefined,
  known: PortraitSet | undefined,
): PersonAbout | undefined {
  const listed =
    profile === undefined
      ? known
      : profile?.portraits && { person_id: profile.person_id, portraits: profile.portraits };
  const portrait = listed && portraitChoices(listed).length ? listed : undefined;
  const description = profile?.description?.trim() || undefined;
  return portrait || description ? { portrait, description } : undefined;
}

/** The search params without one chip's filter. */
export function withoutFilter(s: LibrarySearch, f: ActiveFilter): LibrarySearch {
  const v = s[f.key];
  if (Array.isArray(v)) {
    const rest = v.filter((x) => x !== f.value);
    return { ...s, [f.key]: rest.length ? rest : undefined };
  }
  return { ...s, [f.key]: undefined };
}

/** The search params with every filter cleared, and the search too unless `keepQuery`. */
export function withoutFilters(s: LibrarySearch, keepQuery = false): LibrarySearch {
  const out: LibrarySearch = { ...s };
  for (const key of FILTER_KEYS) delete out[key];
  if (!keepQuery) delete out.q;
  return out;
}

/** A repeatable filter with `value` toggled; undefined once it holds nothing. */
export function toggleValue(list: string[] | undefined, value: string): string[] | undefined {
  const next = list?.includes(value) ? list.filter((x) => x !== value) : [...(list ?? []), value];
  return next.length ? next : undefined;
}

/**
 * A repeatable facet's chips: the counted values, plus any selected value the
 * counts no longer hold (so it can still be turned off), with a zero count.
 * `key` is what a value is one value by (a label's: labelKey, any case).
 */
export function facetOptions(
  counts: FacetCount[] | undefined,
  selected?: string[],
  key: (value: string) => string = (v) => v,
) {
  const list = [...(counts ?? [])];
  const listed = new Set(list.map((c) => key(c.value)));
  for (const v of selected ?? []) {
    if (!listed.has(key(v))) {
      listed.add(key(v));
      list.push({ value: v, count: 0 });
    }
  }
  return list;
}

export type BulkField = 'author' | 'narrator' | 'series';
export const BULK_FIELDS: readonly BulkField[] = ['author', 'narrator', 'series'];

/** The value all the books share for a field, or how many different values they hold. */
export function commonValue(
  books: AdminBook[],
  field: BulkField,
): { same: true; value: string } | { same: false; distinct: number } {
  const values = new Set(books.map((b) => b[field]));
  return values.size <= 1
    ? { same: true, value: books[0]?.[field] ?? '' }
    : { same: false, distinct: values.size };
}

/** The labels a bulk edit adds to each book's own lists, and takes out. */
export interface BulkLabels {
  add: Partial<Record<LabelField, string[]>>;
  remove: Partial<Record<LabelField, string[]>>;
}

/**
 * The bulk edit's `add` and `remove` (only the lists with a label in them), or
 * the i18n key of why the server would refuse them: a label it won't store, or
 * one both added and taken out.
 */
export function bulkLabelEdit(labels: BulkLabels): {
  edit: Pick<BookEditRequest, 'add' | 'remove'>;
  error?: string;
} {
  const edit: Pick<BookEditRequest, 'add' | 'remove'> = {};
  for (const field of LABEL_FIELDS) {
    const add = cleanLabels(labels.add[field] ?? []);
    if (add.error) return { edit, error: add.error };
    const remove = cleanLabels(labels.remove[field] ?? []).labels;
    if (remove.some((r) => add.labels.some((a) => labelKey(a) === labelKey(r)))) {
      return { edit, error: 'books.edit.addAndRemove' };
    }
    if (add.labels.length) edit.add = { ...edit.add, [field]: add.labels };
    if (remove.length) edit.remove = { ...edit.remove, [field]: remove };
  }
  return { edit };
}

/** The bulk edit's `set`: only the fields filled in, trimmed. */
export function bulkSet(
  values: Partial<Record<BulkField, string>>,
): Partial<Record<BulkField, string>> {
  const out: Partial<Record<BulkField, string>> = {};
  for (const f of BULK_FIELDS) {
    const v = values[f]?.trim();
    if (v) out[f] = v;
  }
  return out;
}

/** Something about a book worth an admin's attention, as a tile's flag. */
export type TileFlag = 'cover' | 'match' | 'transcode' | 'edited';

/**
 * A tile's flags, most actionable first, at most two: no cover, not matched
 * (only while community metadata is on), transcodes, edited.
 */
export function tileFlags(b: AdminBook, metadataOn: boolean): TileFlag[] {
  const flags: TileFlag[] = [];
  if (!b.has_cover) flags.push('cover');
  if (metadataOn && !b.matched) flags.push('match');
  if (!b.direct_playable) flags.push('transcode');
  if (b.edited) flags.push('edited');
  return flags.slice(0, 2);
}

/** A "Continue curating" entry: the book and the first thing it needs. */
export interface CurateItem {
  book: AdminBook;
  issue: 'cover' | 'match';
}

/**
 * The "Continue curating" shelf: books missing a cover, then unmatched ones,
 * each book once (under its first issue), at most `max`.
 */
export function curatingShelf(
  noCover: AdminBook[],
  unmatched: AdminBook[],
  max = SHELF_SIZE,
): CurateItem[] {
  const seen = new Set<string>();
  const out: CurateItem[] = [];
  const add = (books: AdminBook[], issue: CurateItem['issue']) => {
    for (const book of books) {
      const k = refKey(book);
      if (out.length >= max || seen.has(k)) continue;
      seen.add(k);
      out.push({ book, issue });
    }
  };
  add(noCover, 'cover');
  add(unmatched, 'match');
  return out;
}

/** The cover grid's geometry: matches .shelf-grid in globals.css. */
export interface GridLayout {
  columns: number;
  columnGap: number;
  rowGap: number;
  /** One row of tiles: the square cover plus the title and subtitle under it. */
  rowHeight: number;
}

const MIN_COLUMN = 158;
/** The tile text under the cover: a 10px gap, two title lines and a subtitle. */
const TILE_META = 66;
/** The width assumed before the grid has been measured (and in jsdom, which has no layout). */
const FALLBACK_WIDTH = { desktop: 1024, phone: 360 };

/** Columns and row height for a grid `width` wide (phones always get two columns). */
export function gridLayout(width: number, phone: boolean): GridLayout {
  const w = width > 0 ? width : phone ? FALLBACK_WIDTH.phone : FALLBACK_WIDTH.desktop;
  const columnGap = phone ? 14 : 22;
  const rowGap = phone ? 22 : 28;
  const columns = phone ? 2 : Math.max(1, Math.floor((w + columnGap) / (MIN_COLUMN + columnGap)));
  const column = (w - columnGap * (columns - 1)) / columns;
  return { columns, columnGap, rowGap, rowHeight: Math.round(column + TILE_META) };
}

/**
 * Whether the list should fetch its next page: the last rendered row is within
 * `ahead` rows of the end, there is a next page, and none is loading.
 */
export function shouldLoadMore(
  lastIndex: number | undefined,
  count: number,
  hasMore: boolean,
  loading: boolean,
  ahead = 2,
): boolean {
  return hasMore && !loading && lastIndex !== undefined && lastIndex >= count - 1 - ahead;
}

/** A format as a chip shows it: "m4b" reads "M4B". */
export const formatLabel = (format: string) => format.toUpperCase();
