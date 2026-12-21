import {
  counted,
  formatBytes,
  formatClock,
  formatDate,
  formatDateTime,
  formatDay,
  formatDuration,
  formatHours,
  formatLongDate,
  formatNumber,
  formatPercent,
  formatRecent,
  formatRelative,
  formatVersion,
  hostOf,
  progressFraction,
  seriesIndexLabel,
  seriesLabel,
} from './format';

describe('format', () => {
  it('groups thousands per locale', () => {
    expect(formatNumber(3249, 'en')).toBe('3,249');
    expect(formatNumber(3249, 'de')).toBe('3.249');
  });

  it('clamps percentages', () => {
    expect(formatPercent(0.62, 'en')).toBe('62%');
    expect(formatPercent(1.4, 'en')).toBe('100%');
    expect(formatPercent(Number.NaN, 'en')).toBe('0%');
  });

  it('formats recency relative to now', () => {
    const now = Date.parse('2026-10-03T12:00:00Z');
    expect(formatRelative('2026-10-03T11:46:00Z', 'en', now)).toBe('14 min. ago');
    expect(formatRelative('2026-10-03T11:59:40Z', 'en', now)).toBe('now');
    expect(formatRelative('2026-10-02T12:00:00Z', 'en', now)).toBe('yesterday');
    expect(formatRelative('not a date', 'en', now)).toBe('');
  });

  it('says just now for a moment under a minute past, else as formatRelative', () => {
    const now = Date.parse('2026-10-03T12:00:00Z');
    const t = (key: string) => `[${key}]`;
    expect(formatRecent('2026-10-03T11:59:40Z', 'en', t, now)).toBe('[common.justNow]');
    expect(formatRecent('2026-10-03T11:46:00Z', 'en', t, now)).toBe('14 min. ago');
    expect(formatRecent('not a date', 'en', t, now)).toBe('');
  });

  it('formats a record time absolutely', () => {
    expect(formatDateTime(new Date(2026, 9, 10, 19, 52).toISOString(), 'en')).toBe(
      'Oct 10, 7:52 PM',
    );
    expect(formatDateTime(new Date(2025, 2, 4, 9, 5).toISOString(), 'en', true)).toBe(
      'Mar 4, 2025, 9:05 AM',
    );
    expect(formatDateTime('nope', 'en')).toBe('');
  });

  it('formats the long date', () => {
    expect(formatLongDate(new Date(2026, 9, 3), 'en')).toBe('Saturday, October 3');
  });

  it('computes progress safely', () => {
    expect(progressFraction(30, 60)).toBe(0.5);
    expect(progressFraction(30, 0)).toBe(0);
    expect(progressFraction(90, 60)).toBe(1);
  });

  it('formats a length to the minute, seconds under a minute', () => {
    expect(formatDuration(163800, 'en')).toBe('45h 30m');
    expect(formatDuration(7200, 'en')).toBe('2h');
    expect(formatDuration(2280, 'en')).toBe('38m');
    expect(formatDuration(4530, 'en')).toBe('1h 16m');
    expect(formatDuration(40, 'en')).toBe('40s');
    expect(formatDuration(0, 'en')).toBe('');
    expect(formatDuration(Number.NaN, 'en')).toBe('');
  });

  it('formats sizes in decimal units, one decimal under 10', () => {
    expect(formatBytes(1_310_000_000, 'en')).toBe('1.3 GB');
    expect(formatBytes(48_000_000, 'en')).toBe('48 MB');
    expect(formatBytes(245_000_000, 'en')).toBe('245 MB');
    expect(formatBytes(512, 'en')).toBe('512 bytes');
    expect(formatBytes(1, 'en')).toBe('1 byte');
    // Plain bytes agree in number in every console language (French spaces with U+202F).
    const bytes = (n: number, lang: string) => formatBytes(n, lang).replace(/\s/gu, ' ');
    expect(bytes(895, 'pt')).toBe('895 bytes');
    expect(bytes(1, 'pt')).toBe('1 byte');
    expect(bytes(895, 'fr')).toBe('895 octets');
    expect(bytes(1, 'fr')).toBe('1 octet');
    expect(bytes(895, 'de')).toBe('895 Byte');
    expect(bytes(895, 'es')).toBe('895 bytes');
    expect(bytes(895, 'it')).toBe('895 byte');
  });

  it('formats a clock position', () => {
    expect(formatClock(0)).toBe('0:00');
    expect(formatClock(125)).toBe('2:05');
    expect(formatClock(3725)).toBe('1:02:05');
    expect(formatClock(1200, true)).toBe('0:20:00');
  });

  it('counts for plural keys and labels series positions', () => {
    expect(counted(3249, 'en')).toEqual({ count: 3249, formatted: '3,249' });
    const t = (key: string, opts?: Record<string, unknown>) => `${key}:${String(opts?.index)}`;
    expect(seriesIndexLabel(2, 'en', t)).toBe('books.tile.seriesIndex:2');
    expect(seriesIndexLabel(0, 'en', t)).toBe('');
    expect(seriesLabel('Mars', 2, 'en', t)).toBe('Mars books.tile.seriesIndex:2');
    expect(seriesLabel('Mars', Number(undefined), 'en', t)).toBe('Mars');
    expect(seriesLabel(undefined, 2, 'en', t)).toBe('');
    // A range (an omnibus): "#1-3"; an end not above the start is no range.
    expect(seriesIndexLabel(1, 'en', t, 3)).toBe('books.tile.seriesIndex:1-3');
    expect(seriesLabel('Mars', 1, 'de', t, 2.5)).toBe('Mars books.tile.seriesIndex:1-2,5');
    expect(seriesIndexLabel(2, 'en', t, 2)).toBe('books.tile.seriesIndex:2');
  });

  it('formats listening in hours, one decimal under 10', () => {
    expect(formatHours(0, 'en')).toBe('0h');
    expect(formatHours(8640, 'en')).toBe('2.4h');
    // Under an hour, minutes: a short period isn't all "0h".
    expect(formatHours(1440, 'en')).toBe('24m');
    expect(formatHours(30, 'en')).toBe('30s');
    expect(formatHours(460_800, 'en')).toBe('128h');
  });

  it('reads a server day as a calendar date in any zone', () => {
    expect(formatDay('2026-10-01', 'en', { month: 'short', day: 'numeric' })).toBe('Oct 1');
    expect(formatDay('nonsense', 'en', { month: 'short' })).toBe('');
    expect(formatDate('2026-10-04T10:00:00Z', 'en')).toBe('Oct 4, 2026');
    expect(formatDate(null, 'en')).toBe('');
  });

  it('prefixes numeric versions only', () => {
    expect(formatVersion('0.9.2')).toBe('v0.9.2');
    expect(formatVersion('dev')).toBe('dev');
  });

  it('takes the host (and any port) from a URL', () => {
    expect(hostOf('https://books.example.com/connect#code=ABCD')).toBe('books.example.com');
    expect(hostOf('http://192.168.1.4:8080')).toBe('192.168.1.4:8080');
    expect(hostOf('not a url')).toBe('not a url');
  });
});
