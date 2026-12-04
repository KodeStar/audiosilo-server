import type { TFunction } from 'i18next';
import type { MatchRun, MatchRunItem } from '@/api/types';
import { regionName, regionOptions, regionTag } from '@/lib/regions';
import {
  NO_PICKS,
  answeredCount,
  autoRetryText,
  picksForScope,
  hasCloseScore,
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
  isPickable,
  leaveOut,
  runFraction,
  seesNotFound,
  stoppedEarly,
  togglePick,
  togglePickRange,
} from './bulk-match-model';

function run(over: Partial<MatchRun> = {}, counts: Partial<MatchRun['counts']> = {}): MatchRun {
  return {
    id: 1,
    library_id: null,
    mode: 'match',
    region: 'uk',
    status: 'ready',
    started_by: 1,
    started_at: '2026-10-07T10:00:00Z',
    finished_at: '2026-10-07T10:05:00Z',
    total: 10,
    done: 10,
    scope: '',
    apply_total: 0,
    apply_done: 0,
    applied_at: null,
    ...over,
    counts: {
      auto: 4,
      pending: 4,
      review: 2,
      none: 3,
      error: 1,
      applied: 0,
      skipped: 0,
      failed: 0,
      ...counts,
    },
  };
}

function item(over: Partial<MatchRunItem> = {}): MatchRunItem {
  return {
    id: 7,
    run_id: 1,
    library_id: 1,
    path: 'A/B',
    outcome: 'auto',
    score: 95,
    runner_up: 0,
    proposal: { values: {} },
    applied: '',
    book: { title: 'B', author: 'A' },
    changes: {},
    ...over,
  };
}

describe('cardRun', () => {
  const manual = run({ id: 1 });
  const held = run({ id: 2, auto: true }, { pending: 0, review: 1 });
  const done = run({ id: 3, auto: true, status: 'applied' });
  const empty = run({ id: 4 }, { pending: 0, review: 0 });

  it.each(['matching', 'applying'] as const)(
    'puts the newest %s run ahead of a review',
    (status) => {
      const working = run({ status });
      expect(cardRun([held, working, run({ status: 'matching' })])).toBe(working);
    },
  );

  it('keeps the newest actionable review ahead of newer history', () => {
    expect(cardRun([empty, done, held, manual])).toBe(held);
    expect(cardRun([empty, done, manual])).toBe(manual);
    const pending = run({}, { pending: 1, review: 0 });
    expect(cardRun([done, pending])).toBe(pending);
  });

  it('falls back to the newest run or an empty history', () => {
    expect(cardRun([empty, done])).toBe(empty);
    expect(cardRun([])).toBeUndefined();
  });

  it('counts only unprocessed review items after a stopped apply', () => {
    const partial = run(
      { auto: true },
      { auto: 5, pending: 0, review: 4, applied: 5, skipped: 1, failed: 1 },
    );
    expect(heldForReview(partial)).toBe(2);
    expect(cardRun([partial, manual])).toBe(partial);
    const finished = { ...partial, counts: { ...partial.counts, applied: 7 } };
    expect(heldForReview(finished)).toBe(0);
    expect(cardRun([finished, manual])).toBe(manual);
    expect(heldForReview({ ...partial, status: 'applied' })).toBe(0);
  });
});

describe('bulkPhase', () => {
  it('follows the newest run', () => {
    expect(bulkPhase(undefined)).toBe('idle');
    expect(bulkPhase(run({ status: 'matching' }))).toBe('matching');
    expect(bulkPhase(run({ status: 'applying' }))).toBe('applying');
    expect(bulkPhase(run())).toBe('ready');
    for (const status of ['applied', 'cancelled', 'failed', 'interrupted'] as const) {
      expect(bulkPhase(run({ status }))).toBe('idle');
    }
  });

  it('treats a ready run with nothing left to apply as done', () => {
    expect(bulkPhase(run({}, { pending: 0, review: 0 }))).toBe('idle');
    expect(bulkPhase(run({}, { pending: 0, review: 1 }))).toBe('ready');
  });
});

describe('a run seen for what it found (server#307, server#352)', () => {
  it("offers a finished run's books it didn't find, and opens on them", () => {
    const weak = run({}, { auto: 0, pending: 0, review: 0, none: 3 });
    expect(seesNotFound(weak)).toBe(true);
    expect(firstReviewTab(weak)).toBe('none');
    expect(seesNotFound(run({ status: 'applied' }, { pending: 0, review: 0 }))).toBe(true);
    // An applied run keeps the books left out of its apply, and still opens on
    // the ones it didn't find; it takes no second apply.
    const applied = run({ status: 'applied' });
    expect(seesNotFound(applied)).toBe(true);
    expect(firstReviewTab(applied)).toBe('none');
    expect(canApply(applied)).toBe(false);
    expect(canApply(weak)).toBe(true);
    // A run still to review opens as before, and offers no second way in.
    expect(seesNotFound(run())).toBe(false);
    expect(firstReviewTab(run())).toBe('auto');
    expect(firstReviewTab(run({}, { pending: 0 }))).toBe('review');
    expect(firstReviewTab(run({ mode: 'repick' }, { pending: 0 }))).toBe('auto');
    expect(seesNotFound(run({ status: 'cancelled' }, { pending: 0, review: 0 }))).toBe(false);
    expect(seesNotFound(run({}, { pending: 0, review: 0, none: 0 }))).toBe(false);
    expect(seesNotFound(undefined)).toBe(false);
  });

  it('counts only the books the service answered', () => {
    expect(answeredCount(run({ done: 16 }, { error: 10 }))).toBe(6);
    expect(answeredCount(run({ done: 2 }, { error: 3 }))).toBe(0);
  });

  it('gives the lengths of an item held for its length, alone or beside another reason', () => {
    const held = (
      detail: string,
      runtime: number,
      duration: number,
      holds?: string[],
      tolerance?: number,
    ) =>
      heldLengths(
        item({
          outcome: 'review',
          detail,
          holds,
          proposal: { values: {}, runtime_min: runtime, length_tolerance: tolerance },
          book: { title: 'B', author: 'A', duration },
        }),
      );
    expect(held('length_differs', 660, 36000)).toBeUndefined();
    expect(held('length_differs', 720, 36000, undefined, 0.2)).toBeUndefined();
    expect(held('length_differs', 661, 36000)).toEqual({ book: 36000, recording: 39660 });
    expect(
      held('identifier_disagrees', 600, 28800, ['identifier_disagrees', 'length_differs']),
    ).toEqual({ book: 28800, recording: 36000 });
    // The run says when the length is a reason (server#352): an identifier
    // held alone shows no lengths, however far apart they read.
    expect(held('identifier_disagrees', 600, 28800)).toBeUndefined();
    expect(held('dramatization_only', 600, 28800)).toBeUndefined();
    expect(held('length_differs', 0, 28800)).toBeUndefined();
  });

  it('reads every reason an item is held for', () => {
    expect(holdReasons({ detail: 'length_differs' })).toEqual(['length_differs']);
    expect(
      holdReasons({
        detail: 'identifier_elsewhere',
        holds: ['identifier_elsewhere', 'dramatization_only'],
      }),
    ).toEqual(['identifier_elsewhere', 'dramatization_only']);
    // A stop cut its apply short at the cover: the reasons stay, a lone one too.
    expect(holdReasons({ detail: 'cover_pending', holds: ['length_differs'] })).toEqual([
      'length_differs',
    ]);
    // An apply's detail, or none, is no reason to hold it.
    expect(holdReasons({ detail: 'cover_failed' })).toEqual([]);
    expect(holdReasons({})).toEqual([]);
  });
});

it('runFraction counts matching, then applying', () => {
  expect(runFraction(run({ status: 'matching', done: 3, total: 12 }))).toBe(0.25);
  expect(runFraction(run({ status: 'applying', apply_done: 1, apply_total: 4 }))).toBe(0.25);
  expect(runFraction(run({ status: 'matching', total: 0, done: 0 }))).toBeUndefined();
});

describe('picks', () => {
  it('derives refresh choices, counts and apply exclusions from the selected scope', () => {
    const noChange = item({
      id: 1,
      changes: {
        fill: { fields: [], cover: false },
        overwrite: { fields: ['title'], cover: false },
      },
    });
    const changed = item({ id: 2, changes: { fill: { fields: [], cover: true } } });
    const review = item({ id: 3, outcome: 'review', changes: {} });
    const picks = { exclude: new Set<number>(), include: new Set([3]) };
    const fill = picksForScope(picks, [noChange, changed, review], 'refresh', 'fill');
    expect(isPickable(noChange, 'refresh', 'fill')).toBe(false);
    expect(isChosen(noChange, picks, 'refresh', 'fill')).toBe(false);
    expect(isChosen(changed, picks, 'refresh', 'fill')).toBe(true);
    // The no-op is left out by the server (server#332): counted, never sent.
    expect(applyRequest('fill', fill)).toEqual({ scope: 'fill', exclude: [], include: [] });
    expect(isPickable(noChange, 'refresh', 'overwrite')).toBe(true);
    const overwrite = picksForScope(picks, [noChange], 'refresh', 'overwrite');
    expect(overwrite.exclude.size).toBe(0);
    expect(isPickable(noChange, 'repick', 'ids')).toBe(true);
    expect(isPickable(noChange, 'match', 'ids')).toBe(true);
  });

  it('passes over no-op refresh rows in a Shift-click range', () => {
    const rows = [
      item({ id: 1 }),
      item({ id: 2, changes: { fill: { fields: ['title'], cover: false } } }),
    ];
    const next = togglePickRange(NO_PICKS, rows, 1, rows[1], new Set(), 'refresh', 'fill');
    expect([...next.exclude]).toEqual([2]);
  });

  it('keeps a refresh that only heals its recorded community match pickable and counted', () => {
    const healed = item({
      id: 1,
      changes: {
        fill: { fields: [], cover: false, match: true },
        overwrite: { fields: [], cover: false, match: true },
      },
    });
    const review = { ...healed, id: 2, outcome: 'review' as const };
    const noop = item({ id: 3, changes: { fill: { fields: [], cover: false, match: false } } });
    const picks = { exclude: new Set<number>(), include: new Set([2]) };
    for (const scope of ['fill', 'overwrite'] as const) {
      expect(isPickable(healed, 'refresh', scope)).toBe(true);
      expect(isChosen(healed, picks, 'refresh', scope)).toBe(true);
      expect(isChosen(review, picks, 'refresh', scope)).toBe(true);
      const effective = picksForScope(picks, [healed, review, noop], 'refresh', scope);
      expect(applyRequest(scope, effective)).toEqual({ scope, exclude: [], include: [2] });
    }
    const range = togglePickRange(
      NO_PICKS,
      [noop, healed],
      3,
      healed,
      new Set(),
      'refresh',
      'fill',
    );
    expect([...range.exclude]).toEqual([1]);
  });
  const confident = item({ id: 1, outcome: 'auto' });
  const doubtful = item({ id: 2, outcome: 'review' });
  const none = item({ id: 3, outcome: 'none' });

  it('ticks confident matches and leaves the rest to the admin', () => {
    expect(isChosen(confident, NO_PICKS)).toBe(true);
    expect(isChosen(doubtful, NO_PICKS)).toBe(false);
    expect(isChosen(none, NO_PICKS)).toBe(false);
    let picks = togglePick(NO_PICKS, confident);
    picks = togglePick(picks, doubtful);
    expect(isChosen(confident, picks)).toBe(false);
    expect(isChosen(doubtful, picks)).toBe(true);
    expect(applyRequest('fill', picks)).toEqual({ scope: 'fill', exclude: [1], include: [2] });
    // Toggling twice undoes it.
    expect(isChosen(confident, togglePick(picks, confident))).toBe(true);
  });

  it('never offers an applied, gone or candidate-less book', () => {
    expect(isPickable(confident)).toBe(true);
    expect(isPickable(doubtful)).toBe(true);
    expect(isPickable(none)).toBe(false);
    expect(isPickable(item({ applied: 'applied' }))).toBe(false);
    expect(isPickable(item({ gone: true }))).toBe(false);
    expect(isChosen(item({ applied: 'applied' }), NO_PICKS)).toBe(false);
  });

  it("doesn't count a loaded confident book the apply would leave alone", () => {
    const loaded = [
      item({ id: 11, outcome: 'auto' }),
      item({ id: 12, outcome: 'auto', matched_since: true }),
      item({ id: 13, outcome: 'auto', gone: true }),
      item({ id: 14, outcome: 'auto', matched_since: true, applied: 'applied' }),
      item({ id: 15, outcome: 'review', matched_since: true }),
    ];
    const picks = picksForScope(NO_PICKS, loaded, 'match', 'fill');
    expect([...picks.exclude].sort()).toEqual([12, 13]);
  });

  it('leaves refresh no-ops to the server: counted, never sent (server#332)', () => {
    const noop = (id: number, over: Partial<MatchRunItem> = {}) =>
      item({ id, outcome: 'auto', changes: { fill: { fields: [], cover: false } }, ...over });
    const changed = item({
      id: 1,
      outcome: 'auto',
      changes: { fill: { fields: ['title'], cover: false } },
    });
    const loaded = [
      changed,
      noop(2),
      noop(3),
      // The admin excluded this one: it stays excluded, counted once.
      noop(4),
      // Gone or applied: excluded as before, or no pick at all.
      noop(5, { gone: true }),
      noop(6, { applied: 'applied' }),
      // A review no-op the admin had put in comes out.
      noop(7, { outcome: 'review' }),
    ];
    const picks = { exclude: new Set([4]), include: new Set([7]) };
    const out = picksForScope(picks, loaded, 'refresh', 'fill');
    expect([...out.exclude].sort()).toEqual([4, 5]);
    expect([...out.include]).toEqual([]);
    expect(applyRequest('fill', out)).toEqual({
      scope: 'fill',
      exclude: [4, 5],
      include: [],
    });
  });

  it('keeps a huge refresh apply request small (server#332)', () => {
    const items = Array.from({ length: 120_000 }, (_, i) =>
      item({ id: i + 1, outcome: 'auto', changes: { fill: { fields: [], cover: false } } }),
    );
    const out = picksForScope(NO_PICKS, items, 'refresh', 'fill');
    const body = JSON.stringify(applyRequest('fill', out));
    expect(body.length).toBeLessThan(100);
  });

  it('leaves a book matched by hand out of the apply, and never offers one matched since', () => {
    const picks = leaveOut(leaveOut(togglePick(NO_PICKS, doubtful), doubtful), confident);
    expect(isChosen(confident, picks)).toBe(false);
    expect(isChosen(doubtful, picks)).toBe(false);
    expect(applyRequest('fill', picks)).toEqual({ scope: 'fill', exclude: [1], include: [] });
    expect(isPickable(item({ matched_since: true }))).toBe(false);
    // One already applied isn't pending, so leaving it out doesn't lower the count.
    expect(leaveOut(NO_PICKS, item({ applied: 'applied' }))).toBe(NO_PICKS);
  });
});

it('explains only review scores closer than the classification lead without a stronger reason', () => {
  expect(hasCloseScore(item({ outcome: 'review', score: 94, runner_up: 90 }))).toBe(true);
  for (const over of [
    { outcome: 'auto' as const },
    { runner_up: 84 },
    { runner_up: 0 },
    { detail: 'length_differs' },
    { detail: 'dramatization_only' },
    { detail: 'identifier_disagrees' },
    { detail: 'identifier_elsewhere' },
    { detail: 'length_differs', holds: ['length_differs', 'dramatization_only'] },
  ]) {
    expect(hasCloseScore(item({ outcome: 'review', score: 94, runner_up: 90, ...over }))).toBe(
      false,
    );
  }
});

it('reads a run the service stopped early from its status and code (server#306)', () => {
  expect(stoppedEarly(run({ error: 'metadata_unavailable' }))).toBe(true);
  expect(stoppedEarly(run({ status: 'applied', error: 'metadata_unavailable' }))).toBe(true);
  // An older server's failed run, and any other code, is not one.
  expect(stoppedEarly(run({ status: 'failed', error: 'metadata_unavailable' }))).toBe(false);
  expect(stoppedEarly(run({ status: 'failed', error: 'metadata_off' }))).toBe(false);
  expect(stoppedEarly(run())).toBe(false);
});

describe('Shift-click ranges', () => {
  // A tab's list as shown: confident ones, one applied and one gone between them.
  const shown = [
    item({ id: 1 }),
    item({ id: 2 }),
    item({ id: 3, applied: 'applied' }),
    item({ id: 4, gone: true }),
    item({ id: 5 }),
    item({ id: 6 }),
  ];
  const chosen = (picks: Parameters<typeof isChosen>[1]) =>
    shown.filter((it) => isChosen(it, picks)).map((it) => it.id);

  it('gives every pickable item from the last clicked to this one the state this one takes', () => {
    // Clicked 1 (left out), then Shift on 5: 2 and 5 are left out too, 3 and 4 skipped.
    const one = togglePick(NO_PICKS, shown[0]);
    const range = togglePickRange(one, shown, 1, shown[4]);
    expect(chosen(range)).toEqual([6]);
    expect([...range.exclude].sort()).toEqual([1, 2, 5]);
    // Clicked 6 (left out), then Shift back on 2 (out): 2 to 6 go back in.
    const back = togglePickRange(togglePick(range, shown[5]), shown, 6, shown[1]);
    expect(chosen(back)).toEqual([2, 5, 6]);
    expect([...back.exclude]).toEqual([1]);
  });

  it('puts review items in, as their own toggle does', () => {
    const review = shown.map((it) => ({ ...it, outcome: 'review' as const }));
    const range = togglePickRange(togglePick(NO_PICKS, review[5]), review, 6, review[0]);
    expect([...range.include].sort()).toEqual([1, 2, 5, 6]);
    expect(range.exclude.size).toBe(0);
  });

  it('flips just the one item without an anchor in the list', () => {
    expect(chosen(togglePickRange(NO_PICKS, shown, undefined, shown[4]))).toEqual([1, 2, 6]);
    // The anchor clicked on another tab isn't in this one.
    expect(chosen(togglePickRange(NO_PICKS, shown, 99, shown[4]))).toEqual([1, 2, 6]);
  });

  it('leaves an item already in the state alone', () => {
    // 1 already left out; Shift on 2 leaves 2 out too, and 1 stays out (a flip would put it back).
    const picks = togglePickRange(togglePick(NO_PICKS, shown[0]), shown, 1, shown[1]);
    expect([...picks.exclude].sort()).toEqual([1, 2]);
    expect(picks.include.size).toBe(0);
  });

  it('passes over a book matched by hand, which the apply leaves alone', () => {
    // Confident 2 matched by hand (left out); 1 and 6 out, then Shift on 6 from 1: back in.
    const out = togglePick(togglePick(leaveOut(NO_PICKS, shown[1]), shown[0]), shown[5]);
    const range = togglePickRange(out, shown, 1, shown[5], new Set([2]));
    expect(chosen(range)).toEqual([1, 5, 6]);
    expect([...range.exclude]).toEqual([2]);
  });
});

describe('regions', () => {
  it('names a marketplace by its country, the UK included', () => {
    expect(regionName('uk', 'en')).toBe('United Kingdom');
    expect(regionName('de', 'de')).toBe('Deutschland');
    expect(regionTag('uk')).toBe('UK');
    expect(regionTag(undefined)).toBe('');
  });

  it('lists every marketplace with its store', () => {
    const options = regionOptions('en');
    expect(options).toHaveLength(11);
    expect(options[1]).toEqual({ value: 'uk', label: 'United Kingdom (audible.co.uk)' });
  });
});

describe('changeParts', () => {
  it('lists the community match when it is what matches the book', () => {
    // A store listing under ids: no identifier to write, the match alone.
    expect(changeParts({ fields: [], cover: false, match: true })).toEqual([{ kind: 'match' }]);
    // A refresh healing a merged work, with fields.
    expect(changeParts({ fields: ['title'], cover: true, match: true })).toEqual([
      { kind: 'cover' },
      { kind: 'field', field: 'title' },
      { kind: 'match' },
    ]);
  });

  it('leaves it implied beside an ASIN or ISBN, and lists nothing for no change', () => {
    expect(changeParts({ fields: ['asin', 'isbn'], cover: false, match: true })).toEqual([
      { kind: 'field', field: 'asin' },
      { kind: 'field', field: 'isbn' },
    ]);
    expect(changeParts({ fields: [], cover: false })).toEqual([]);
    expect(changeParts(undefined)).toEqual([]);
  });
});

describe('autoRetryText', () => {
  const t = ((key: string, o: { time: string }) => `${key} ${o.time}`) as unknown as TFunction;
  const holding = {
    on: true,
    state: 'idle' as const,
    pending: 2,
    retry_at: '2026-12-04T14:20:00Z',
    retry_reason: 'metadata_unavailable' as const,
  };

  it('says why a backoff holds and when it ends', () => {
    expect(autoRetryText(holding, t, 'en')).toMatch(/^health\.bulkMatch\.autoRetry \d/);
    expect(autoRetryText({ ...holding, retry_reason: 'internal' }, t, 'en')).toMatch(
      /^health\.bulkMatch\.autoRetryOther \d/,
    );
    expect(autoRetryText({ ...holding, retry_at: undefined }, t, 'en')).toBeUndefined();
    expect(autoRetryText(undefined, t, 'en')).toBeUndefined();
  });
});
