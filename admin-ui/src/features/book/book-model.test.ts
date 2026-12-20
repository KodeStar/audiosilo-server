import type { AdminBookDetail, AdminChapter, AdminFile } from '@/api/types';
import { bridgeJob } from '@/test/fixtures';
import { bookDetail } from '@/test/library-fixtures';
import {
  chapterProblem,
  detectCard,
  checkField,
  commitDraft,
  coverFileProblem,
  detectionKey,
  diffRows,
  draftErrors,
  fileName,
  fileStrip,
  playerConnectUrl,
  ribbonSegments,
  saveRequest,
  shownValue,
  undoRequest,
  displayValue,
} from './book-model';

describe('checkField', () => {
  it('checks the subtitle, publisher, language and abridged as the server does', () => {
    expect(checkField('subtitle', '  A Novel ')).toEqual({ value: 'A Novel' });
    expect(checkField('publisher', 'x'.repeat(501)).error).toBe('book.invalid.tooLong');
    expect(checkField('language', ' en-GB ')).toEqual({ value: 'en-GB' });
    expect(checkField('language', 'x'.repeat(65)).error).toBe('book.invalid.language');
    expect(checkField('abridged', 'TRUE')).toEqual({ value: 'true' });
    expect(checkField('abridged', '')).toEqual({ value: '' });
    expect(checkField('abridged', 'yes').error).toBe('book.invalid.abridged');
  });

  it('keeps a label list canonical, shown as its labels', () => {
    expect(checkField('tags', '["Owned","owned"," To  Read "]')).toEqual({
      value: '["Owned","To Read"]',
    });
    expect(checkField('genres', '["' + 'x'.repeat(65) + '"]').error).toBe(
      'book.invalid.labelTooLong',
    );
    expect(displayValue('genres', '["Fantasy","Epic"]')).toBe('Fantasy, Epic');
    const t = (k: string) => `<${k}>`;
    expect(shownValue(t, 'abridged', 'false')).toBe('<book.abridged.false>');
    expect(shownValue(t, 'abridged', '')).toBe('');
    expect(shownValue(t, 'tags', '["Owned"]')).toBe('Owned');
  });

  it('trims, and refuses an empty title', () => {
    expect(checkField('title', '  Dune  ')).toEqual({ value: 'Dune' });
    expect(checkField('title', '   ').error).toBe('book.invalid.title');
    expect(checkField('author', '')).toEqual({ value: '' });
  });

  it('refuses control characters, except line breaks and tabs in a description', () => {
    expect(checkField('series', 'a\nb').error).toBe('book.invalid.control');
    expect(checkField('description', 'one\r\ntwo\tthree')).toEqual({ value: 'one\ntwo\tthree' });
    expect(checkField('description', 'bell\u0007').error).toBe('book.invalid.control');
  });

  it('caps lengths in characters, not bytes', () => {
    expect(checkField('title', 'é'.repeat(500)).error).toBeUndefined();
    expect(checkField('title', 'é'.repeat(501)).error).toBe('book.invalid.tooLong');
    expect(checkField('description', 'x'.repeat(20001)).error).toBe('book.invalid.tooLong');
  });

  it('takes a series number from 0 to 100000, 0 meaning none', () => {
    expect(checkField('series_index', '2.50')).toEqual({ value: '2.5' });
    expect(checkField('series_index', '0')).toEqual({ value: '' });
    expect(checkField('series_index', '')).toEqual({ value: '' });
    for (const bad of ['-1', '100001', 'one', '0x10', '1,5']) {
      expect(checkField('series_index', bad).error).toBe('book.invalid.seriesIndex');
    }
  });

  it('takes a range of series numbers (an omnibus), stored as "1-3"', () => {
    for (const [raw, want] of [
      ['1-3', '1-3'],
      [' 1 - 3 ', '1-3'],
      ['1\u20133', '1-3'],
      ['2.50-4.0', '2.5-4'],
      ['1-101', '1-101'],
    ]) {
      expect(checkField('series_index', raw)).toEqual({ value: want });
    }
    for (const bad of ['3-1', '3-3', '0-2', '1-102', '99999-100001', '1-3-5', '1\u20143']) {
      expect(checkField('series_index', bad).error).toBe('book.invalid.seriesIndex');
    }
  });

  it('takes real YYYY, YYYY-MM and YYYY-MM-DD dates', () => {
    for (const ok of ['2010', '2010-08', '2012-02-29', '0001']) {
      expect(checkField('published', ok).error).toBeUndefined();
    }
    for (const bad of ['10', '2010-13', '2011-02-29', '2010/08', 'August 2010']) {
      expect(checkField('published', bad).error).toBe('book.invalid.published');
    }
  });

  it('normalizes ASINs and ISBNs the way the server stores them', () => {
    expect(checkField('asin', 'b003p2wo5e')).toEqual({ value: 'B003P2WO5E' });
    expect(checkField('asin', 'B003').error).toBe('book.invalid.asin');
    expect(checkField('isbn', '978-0-7653-2635-5')).toEqual({ value: '9780765326355' });
    expect(checkField('isbn', '076532635x')).toEqual({ value: '076532635X' });
    expect(checkField('isbn', '12345').error).toBe('book.invalid.isbn');
  });
});

describe('drafts', () => {
  it('drops a draft that comes back to the saved value, as the server would store it', () => {
    let d = commitDraft({}, 'title', 'Dune', 'The Way of Kings');
    expect(d).toEqual({ title: 'Dune' });
    d = commitDraft(d, 'title', ' The Way of Kings ', 'The Way of Kings');
    expect(d).toEqual({});
    expect(commitDraft({}, 'asin', 'b003p2wo5e', 'B003P2WO5E')).toEqual({});
  });

  it('keeps an invalid draft so its message shows', () => {
    const d = commitDraft({}, 'published', 'soon', '2010');
    expect(draftErrors(d)).toEqual({ published: 'book.invalid.published' });
  });

  it('diffs against the saved values and saves normalized values (empty clears)', () => {
    const detail = bookDetail();
    const drafts = { series_index: '2.0', narrator: '', asin: 'b0000000aa' };
    expect(diffRows(drafts, detail.fields)).toEqual([
      { field: 'narrator', before: 'Michael Kramer & Kate Reading', after: '', source: 'tag' },
      { field: 'series_index', before: '1', after: '2', source: 'path' },
      { field: 'asin', before: 'B003P2WO5E', after: 'B0000000AA', source: 'community' },
    ]);
    expect(saveRequest(drafts, detail.fields)).toEqual({
      set: { narrator: '', series_index: '2', asin: 'B0000000AA' },
    });
  });

  it('undoes a revert with the value and source the field had', () => {
    const f = bookDetail().fields;
    const title = { value: 'Dune', source: 'community' as const, scanned: 'x', locked: true };
    const before = { ...f, title };
    expect(undoRequest('title', before, f)).toEqual({
      set: { title: 'Dune' },
      source: 'community',
    });
    expect(undoRequest('title', { ...f, title: { ...title, source: 'edited' } }, f).source).toBe(
      'edited',
    );
  });

  it("undoes No number with a revert, or the community's blank it wrote over", () => {
    const f = bookDetail().fields;
    const blank = { value: '', source: '' as const, scanned: '', locked: false };
    const after = {
      ...f,
      series_index: { ...blank, source: 'edited' as const, locked: true },
    };
    expect(undoRequest('series_index', { ...f, series_index: blank }, after)).toEqual({
      revert: ['series_index'],
    });
    const community = { ...blank, source: 'community' as const, scanned: '5', locked: true };
    expect(undoRequest('series_index', { ...f, series_index: community }, after)).toEqual({
      set: { series_index: '' },
      source: 'community',
    });
  });
});

const chapter = (index: number, file: string, start: number, end: number): AdminChapter => ({
  index,
  title: `Chapter ${index + 1}`,
  scanned_title: `Chapter ${index + 1}`,
  edited: false,
  file_path: file,
  start,
  end,
  book_offset: start,
});
const file = (path: string, seq: number, duration: number): AdminFile => ({
  path,
  seq,
  duration,
  format: 'mp3',
  codec: 'mp3',
  size: 1,
  bitrate: 0,
  direct_playable: true,
});

describe('chapter ribbon', () => {
  const files = [file('Book/02.mp3', 2, 600), file('Book/01.mp3', 1, 300)];
  const chapters = [
    chapter(0, 'Book/01.mp3', 0, 300),
    chapter(1, 'Book/02.mp3', 0, 200),
    chapter(2, 'Book/02.mp3', 200, 600),
  ];

  it('sizes segments by length and colours them by file in play order, alternating', () => {
    const segs = ribbonSegments(chapters, files);
    expect(segs.map((s) => [s.flex, s.file])).toEqual([
      [300, 0],
      [200, 1],
      [400, 1],
    ]);
    expect(segs[0].color).toBe('color-mix(in oklab, var(--chart-1) 86%, var(--card))');
    expect(segs[1].color).toBe('color-mix(in oklab, var(--chart-2) 62%, var(--card))');
  });

  it('strips files in play order, named under the book folder', () => {
    expect(fileStrip(files, 'Book').map((f) => [f.name, f.flex, f.color])).toEqual([
      ['01.mp3', 300, 'var(--chart-1)'],
      ['02.mp3', 600, 'var(--chart-2)'],
    ]);
    expect(fileName('Book.m4b', 'Book.m4b')).toBe('Book.m4b');
  });

  it('says when chapters are missing or one chapter is the whole long book', () => {
    expect(chapterProblem([], 100)).toBe('none');
    expect(chapterProblem([chapters[0]], 3 * 3600)).toBe('single');
    expect(chapterProblem([chapters[0]], 3600)).toBeUndefined();
    expect(chapterProblem(chapters, 3 * 3600)).toBeUndefined();
  });
});

describe('detectCard (BRIDGE-08)', () => {
  const long = (over: Partial<AdminBookDetail> = {}) => {
    const d = bookDetail(over);
    return { ...d, book: { ...d.book, duration: 3 * 3600 }, chapters: d.chapters.slice(0, 1) };
  };

  it('offers Detect chapters as Health does: long, under two chapters, nothing chosen or edited', () => {
    expect(detectCard(long(), undefined, true)).toEqual({ job: undefined, offer: true });
    // No Bridge offering detection, a short book, or chapters enough: nothing.
    expect(detectCard(long(), undefined, false)).toBeUndefined();
    const short = long();
    expect(
      detectCard({ ...short, book: { ...short.book, duration: 3600 } }, undefined, true),
    ).toBeUndefined();
    expect(detectCard(bookDetail({ book: { ...long().book } }), undefined, true)).toBeUndefined();
    expect(detectCard(long({ chapter_choice: 'files' }), undefined, true)).toBeUndefined();
    expect(detectCard(long({ chapter_source: 'edited' }), undefined, true)).toBeUndefined();
  });

  it("shows the job while it's open, holding the offer back, and how it ended while chapters are still missing", () => {
    const queued = bridgeJob();
    expect(detectCard(long(), queued, true)).toEqual({ job: queued, offer: false });
    const parked = bridgeJob({ state: 'needs_attention' });
    expect(detectCard(long(), parked, false)).toEqual({ job: parked, offer: false });
    const failed = bridgeJob({ state: 'failed', error: 'no audio' });
    expect(detectCard(long(), failed, true)).toEqual({ job: failed, offer: true });
    const done = bridgeJob({ state: 'done' });
    expect(detectCard(long(), done, true)).toEqual({ job: done, offer: true });
    // One being cancelled still shows, and holds nothing back: the server ends
    // it for a new request.
    const stopping = bridgeJob({ state: 'running', cancel_requested: true });
    expect(detectCard(long(), stopping, true)).toEqual({ job: stopping, offer: true });
    // Done or failed with the chapters in place: nothing to say. Cancelled: only the offer.
    expect(detectCard(bookDetail({ book: { ...long().book } }), done, true)).toBeUndefined();
    expect(detectCard(bookDetail({ book: { ...long().book } }), failed, true)).toBeUndefined();
    expect(detectCard(long(), bridgeJob({ state: 'cancelled' }), true)).toEqual({
      job: undefined,
      offer: true,
    });
  });
});

describe('the rest of the page', () => {
  it('names folder detection', () => {
    expect(detectionKey('')).toBe('book.disk.automatic');
    expect(detectionKey('book')).toBe('book.disk.pinnedBook');
    expect(detectionKey('collection')).toBe('book.disk.pinnedSplit');
  });

  it('checks a cover before it is uploaded', () => {
    expect(coverFileProblem({ type: 'image/png', size: 1000 })).toBeUndefined();
    expect(coverFileProblem({ type: 'image/gif', size: 1000 })).toBe('book.cover.unsupported');
    expect(coverFileProblem({ type: 'image/jpeg', size: 6 * 1024 * 1024 })).toBe(
      'book.cover.tooLarge',
    );
  });
});

describe('playerConnectUrl', () => {
  it("opens the book in this origin's web player, as this admin", () => {
    const url = playerConnectUrl({ pairing_token: 'tok+/=', server_id: 'srv-1' }, 1, {
      library_id: 2,
      path: 'Brandon Sanderson/Mistborn & Co/01 #1?',
    });
    const parsed = new URL(url, 'http://admin.test');
    expect(parsed.origin + parsed.pathname).toBe('http://admin.test/web/connect');
    expect(Object.fromEntries(parsed.searchParams)).toEqual({
      token: 'tok+/=',
      sid: 'srv-1',
      uid: '1',
      book: '2',
      path: 'Brandon Sanderson/Mistborn & Co/01 #1?',
    });
  });
});
