// Locale-aware formatting. Pass the active i18n language so numbers and times
// follow the console's language rather than the browser's.

// Intl formatters are costly to build and a grid of hundreds formats the same
// way per cell: keep one per language and options.
const formatters = new Map<string, Intl.NumberFormat>();

function numberFormat(lang: string, opts: Intl.NumberFormatOptions = {}): Intl.NumberFormat {
  const key = `${lang}|${JSON.stringify(opts)}`;
  let f = formatters.get(key);
  if (!f) formatters.set(key, (f = new Intl.NumberFormat(lang, opts)));
  return f;
}

const lists = new Map<string, Intl.ListFormat>();

function listFormat(lang: string): Intl.ListFormat {
  let f = lists.get(lang);
  if (!f) lists.set(lang, (f = new Intl.ListFormat(lang, { style: 'long', type: 'conjunction' })));
  return f;
}

const displayNames = new Map<string, Intl.DisplayNames>();

/**
 * A region or language code in words in the console's language ("GB" is
 * "United Kingdom", "de" is "German"); the code itself when Intl doesn't know it.
 */
export function displayName(type: 'region' | 'language', code: string, lang: string): string {
  try {
    const key = `${type}|${lang}`;
    let f = displayNames.get(key);
    if (!f) displayNames.set(key, (f = new Intl.DisplayNames([lang], { type })));
    return f.of(code) ?? code;
  } catch {
    return code;
  }
}

/** "Cover, Narrator, and ASIN": a list joined the language's way. */
export function formatList(items: readonly string[], lang: string): string {
  return listFormat(lang).format(items);
}

/** formatList as parts (each item, and the joiners between), to render items as elements. */
export function formatListParts(items: readonly string[], lang: string) {
  return listFormat(lang).formatToParts(items);
}

/** 3,249 / 3.249 / 3 249: thousands separators, tabular in the UI via CSS. */
export function formatNumber(n: number, lang: string): string {
  return numberFormat(lang).format(n);
}

/** A count for a plural key: `t('x.books', counted(n, lang))` reads "3,249 books". */
export function counted(n: number, lang: string): { count: number; formatted: string } {
  return { count: n, formatted: formatNumber(n, lang) };
}

/** 0.62 → "62%". Clamped to 0..1 so a stale position can't read 104%. */
export function formatPercent(fraction: number, lang: string): string {
  const f = Number.isFinite(fraction) ? Math.min(1, Math.max(0, fraction)) : 0;
  return numberFormat(lang, { style: 'percent', maximumFractionDigits: 0 }).format(f);
}

const unit = (n: number, u: 'hour' | 'minute' | 'second', lang: string, digits = 0) =>
  numberFormat(lang, {
    style: 'unit',
    unit: u,
    unitDisplay: 'narrow',
    maximumFractionDigits: digits,
  }).format(n);

/**
 * A length as "27h 18m" ("45m" under an hour, "40s" under a minute), rounded
 * to the nearest minute, in the language's units. "" when unknown (0 or less).
 */
export function formatDuration(seconds: number, lang: string): string {
  if (!Number.isFinite(seconds) || seconds <= 0) return '';
  if (seconds < 59.5) return unit(Math.max(1, Math.round(seconds)), 'second', lang);
  const total = Math.round(seconds / 60);
  const h = Math.floor(total / 60);
  const m = total % 60;
  if (!h) return unit(m, 'minute', lang);
  return m ? `${unit(h, 'hour', lang)} ${unit(m, 'minute', lang)}` : unit(h, 'hour', lang);
}

/**
 * Listening time in hours: "2.4h" (one decimal under 10), "128h", "0h" for none;
 * under an hour in minutes ("24m"), which "0.4h" says less clearly. Totals over
 * periods read better in hours than as "127h 48m".
 */
export function formatHours(seconds: number, lang: string): string {
  if (seconds > 0 && seconds < 3570) return formatDuration(seconds, lang);
  const h = Math.max(0, seconds) / 3600;
  return unit(h < 10 ? Math.round(h * 10) / 10 : Math.round(h), 'hour', lang, 1);
}

/** "0.4s", "22s", "1m 52s", "1h 3m": how long a job took, to the second. */
export function formatTook(seconds: number, lang: string): string {
  if (seconds < 9.95) return unit(Math.round(seconds * 10) / 10, 'second', lang, 1);
  const s = Math.round(seconds);
  if (s < 60) return unit(s, 'second', lang);
  const m = Math.floor(s / 60);
  if (m < 60) return `${unit(m, 'minute', lang)} ${unit(s % 60, 'second', lang)}`;
  return `${unit(Math.floor(m / 60), 'hour', lang)} ${unit(m % 60, 'minute', lang)}`;
}

/**
 * US dollars, the currency agent costs are in: "$0.42", "$12.50", "$140" (cents
 * dropped from $100 up, where they stop meaning anything in an estimate).
 */
export function formatUsd(usd: number, lang: string): string {
  const v = Number.isFinite(usd) ? Math.max(0, usd) : 0;
  const cents = v < 100 ? 2 : 0;
  return numberFormat(lang, {
    style: 'currency',
    currency: 'USD',
    minimumFractionDigits: cents,
    maximumFractionDigits: cents,
  }).format(v);
}

const BYTE_UNITS = ['byte', 'kilobyte', 'megabyte', 'gigabyte', 'terabyte'] as const;

/**
 * "1.3 GB": decimal units, one decimal under 10. Plain bytes take the long unit
 * ("895 bytes", "1 byte"): CLDR's short form is not plural-aware ("895 byte" in
 * English, "1 bytes" in Portuguese).
 */
export function formatBytes(bytes: number, lang: string): string {
  let v = Math.max(0, bytes);
  let i = 0;
  while (v >= 1000 && i < BYTE_UNITS.length - 1) {
    v /= 1000;
    i++;
  }
  return numberFormat(lang, {
    style: 'unit',
    unit: BYTE_UNITS[i],
    unitDisplay: i === 0 ? 'long' : 'short',
    maximumFractionDigits: v < 10 && i > 0 ? 1 : 0,
  }).format(v);
}

/** A position as "1:02:05" (or "2:05" under an hour unless `withHours`). */
export function formatClock(seconds: number, withHours = seconds >= 3600): string {
  const s = Math.max(0, Math.round(seconds));
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  const sec = String(s % 60).padStart(2, '0');
  return withHours || h > 0 ? `${h}:${String(m).padStart(2, '0')}:${sec}` : `${m}:${sec}`;
}

/**
 * A translate function (i18next's `t`, or a stub in tests). Its values are
 * either given or left out, never `undefined`: i18next 27's `t` takes no
 * `undefined` options, so a `(key, opts?)` type would not accept it.
 */
export type Translate = (
  ...args: [key: string] | [key: string, opts: Record<string, unknown>]
) => string;

/**
 * A series position as written: "2", or for a range (an omnibus, `end` above
 * `position`) its start and end, "1-3"; `fmt` writes each number.
 */
export function formatSeriesPosition(
  position: number,
  end = 0,
  fmt: (n: number) => string = String,
): string {
  return end > position ? `${fmt(position)}-${fmt(end)}` : fmt(position);
}

/** A position in a series as "#2", or "#1-3" for a range ("" for none, 0). */
export function seriesIndexLabel(index: number, lang: string, t: Translate, end = 0): string {
  return index > 0
    ? t('books.tile.seriesIndex', {
        index: formatSeriesPosition(index, end, (n) => formatNumber(n, lang)),
      })
    : '';
}

/** A series with the book's place in it, "Mars #2" or "Mars #1-3" ("" with no series). */
export function seriesLabel(
  series: string | undefined,
  index: number,
  lang: string,
  t: Translate,
  end = 0,
): string {
  return series ? [series, seriesIndexLabel(index, lang, t, end)].filter(Boolean).join(' ') : '';
}

const UNITS: [Intl.RelativeTimeFormatUnit, number][] = [
  ['year', 365 * 24 * 3600],
  ['month', 30 * 24 * 3600],
  ['week', 7 * 24 * 3600],
  ['day', 24 * 3600],
  ['hour', 3600],
  ['minute', 60],
];

/**
 * "14 min ago" / "yesterday" for recency. Anything under a minute reads "now".
 * `now` is injectable for tests.
 */
export function formatRelative(iso: string, lang: string, now: number = Date.now()): string {
  const then = Date.parse(iso);
  if (Number.isNaN(then)) return '';
  const secs = Math.round((then - now) / 1000);
  const rtf = new Intl.RelativeTimeFormat(lang, { numeric: 'auto', style: 'short' });
  for (const [unit, size] of UNITS) {
    if (Math.abs(secs) >= size) return rtf.format(Math.round(secs / size), unit);
  }
  return rtf.format(0, 'second');
}

/**
 * formatRelative for a moment just past that a sentence names ("Checked just
 * now", "Last report just now: ..."): under a minute ago reads `common.justNow`
 * rather than Intl's bare "now".
 */
export function formatRecent(
  iso: string,
  lang: string,
  t: (key: string) => string,
  now: number = Date.now(),
): string {
  const then = Date.parse(iso);
  if (!Number.isNaN(then) && Math.abs(now - then) < 60_000) return t('common.justNow');
  return formatRelative(iso, lang, now);
}

/**
 * A moment as a record ("Oct 10, 7:52 PM"): absolute, unlike recency. withYear
 * adds the year ("Oct 10, 2026, 7:52 PM") for a moment that may be long past.
 * timeZone is the zone to read it in (default: the browser's). "" if unparsable.
 */
export function formatDateTime(
  iso: string,
  lang: string,
  withYear = false,
  timeZone?: string,
): string {
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return '';
  return new Intl.DateTimeFormat(lang, {
    year: withYear ? 'numeric' : undefined,
    month: 'short',
    day: 'numeric',
    hour: 'numeric',
    minute: '2-digit',
    timeZone,
  }).format(t);
}

const clockFormats = new Map<string, Intl.DateTimeFormat>();

/** A time of day to the second ("10:20:19"), for log lines. "" if unparsable. */
export function formatClockTime(iso: string, lang: string): string {
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return '';
  let f = clockFormats.get(lang);
  if (!f) {
    f = new Intl.DateTimeFormat(lang, { hour: '2-digit', minute: '2-digit', second: '2-digit' });
    clockFormats.set(lang, f);
  }
  return f.format(t);
}

const hourMinuteFormats = new Map<string, Intl.DateTimeFormat>();

/** A time of day to the minute ("2:20 PM"), for a time later today. "" if unparsable. */
export function formatHourMinute(iso: string, lang: string): string {
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return '';
  let f = hourMinuteFormats.get(lang);
  if (!f) {
    f = new Intl.DateTimeFormat(lang, { hour: 'numeric', minute: '2-digit' });
    hourMinuteFormats.set(lang, f);
  }
  return f.format(t);
}

const dayFormats = new Map<string, Intl.DateTimeFormat>();

/**
 * A server day (YYYY-MM-DD, already in the server's time) as a date, read as a
 * calendar date so the browser's zone can't move it to the day before.
 */
export function formatDay(day: string, lang: string, opts: Intl.DateTimeFormatOptions): string {
  const t = Date.parse(`${day.slice(0, 10)}T00:00:00Z`);
  if (Number.isNaN(t)) return '';
  const key = `${lang}|${JSON.stringify(opts)}`;
  let f = dayFormats.get(key);
  if (!f) dayFormats.set(key, (f = new Intl.DateTimeFormat(lang, { ...opts, timeZone: 'UTC' })));
  return f.format(t);
}

/** A moment as its date ("Oct 4, 2026"), for start and finish dates. "" if unparsable or absent. */
export function formatDate(iso: string | null | undefined, lang: string): string {
  const t = iso ? Date.parse(iso) : NaN;
  if (Number.isNaN(t)) return '';
  return new Intl.DateTimeFormat(lang, { day: 'numeric', month: 'short', year: 'numeric' }).format(
    t,
  );
}

/** Today's date as the Overview eyebrow: "Saturday 3 October". */
export function formatLongDate(date: Date, lang: string): string {
  return new Intl.DateTimeFormat(lang, { weekday: 'long', day: 'numeric', month: 'long' }).format(
    date,
  );
}

/** Position as a fraction of duration, 0 when the duration is unknown. */
export function progressFraction(position: number, duration: number): number {
  return duration > 0 ? Math.min(1, Math.max(0, position / duration)) : 0;
}

/** "0.9.2" → "v0.9.2"; a non-numeric build label ("dev", "dev-1a2b") stays as is. */
export function formatVersion(version: string): string {
  return /^\d/.test(version) ? `v${version}` : version;
}

/** "https://books.example.com/connect" -> "books.example.com" (with any port); an unparseable URL as is. */
export function hostOf(url: string): string {
  try {
    return new URL(url).host;
  } catch {
    return url;
  }
}
