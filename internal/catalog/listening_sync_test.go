package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// syncFixture is a catalog with a controllable clock, one library, one user and
// a two-file book at "Author/Book" (17 h: 01.mp3 and 02.mp3, 8.5 h each).
type syncFixture struct {
	c     *Catalog
	ctx   context.Context
	clock time.Time
	lib   int64
	user  int64
	book  Ref
}

const syncBookLen = 61200.0

func newSyncFixture(t *testing.T) *syncFixture {
	t.Helper()
	c, ctx := newTestCatalog(t)
	f := &syncFixture{c: c, ctx: ctx, clock: time.Date(2026, 10, 25, 8, 0, 0, 0, time.UTC)}
	c.now = func() time.Time { return f.clock }
	lib, err := c.CreateLibrary(ctx, Library{Name: "L", Root: "/tmp/l"})
	if err != nil {
		t.Fatal(err)
	}
	f.lib, f.user = lib.ID, seedUser(t, c, ctx)
	f.book = Ref{LibraryID: lib.ID, Path: "Author/Book"}
	f.upsertBook(t, "Author/Book/01.mp3", "Author/Book/02.mp3")
	return f
}

// upsertBook (re)indexes the fixture's book with its files in this order, of
// equal length.
func (f *syncFixture) upsertBook(t *testing.T, files ...string) {
	t.Helper()
	sized := make([]SyncFile, len(files))
	for i, p := range files {
		sized[i] = SyncFile{Path: p, Duration: syncBookLen / float64(len(files))}
	}
	f.upsertSized(t, syncBookLen, sized...)
}

// target is the book's sync target, as the handler resolves an exact book path.
func (f *syncFixture) target(t *testing.T, ref Ref) SyncTarget {
	t.Helper()
	book, err := f.c.SyncBookAt(f.ctx, ref.LibraryID, ref.Path)
	if err != nil {
		t.Fatal(err)
	}
	return SyncTarget{Key: ref, Exact: book != nil, Book: book}
}

// batch is device's batch of events, sent at the fixture's clock (no shift).
func (f *syncFixture) batch(t *testing.T, device string, events ...SyncEvent) SyncBatch {
	t.Helper()
	sent := f.clock
	b := SyncBatch{UserID: f.user, DeviceID: device, TokenID: tokenOf(device), DeviceName: device + "'s phone",
		Client: Client{App: "AudioSilo", Version: "2.6.0", Platform: "ios"}, SentAt: &sent, Events: events,
		Targets: map[Ref]SyncTarget{}}
	for _, ev := range events {
		ref := Ref{LibraryID: ev.LibraryID, Path: ev.Path}
		if _, ok := b.Targets[ref]; !ok && ev.LibraryID > 0 {
			b.Targets[ref] = f.target(t, ref)
		}
	}
	return b
}

func tokenOf(device string) int64 {
	var n int64
	for _, r := range device {
		n = n*31 + int64(r)
	}
	return n%1000 + 1
}

func (f *syncFixture) sync(t *testing.T, b SyncBatch) *SyncAnswer {
	t.Helper()
	a, err := f.c.SyncListening(f.ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Results) != len(b.Events) {
		t.Fatalf("%d results for %d events", len(a.Results), len(b.Events))
	}
	return a
}

// syncOne posts one event from device and returns its result.
func (f *syncFixture) syncOne(t *testing.T, device string, ev SyncEvent) SyncResult {
	t.Helper()
	return f.sync(t, f.batch(t, device, ev)).Results[0]
}

func (f *syncFixture) progress(t *testing.T) *Progress {
	t.Helper()
	p, err := f.c.GetProgress(f.ctx, f.user, f.book)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

var syncSeq atomic.Int64

// nextSyncID is a fresh event id (the tests run in parallel).
func nextSyncID(prefix string) string { return prefix + strconv.FormatInt(syncSeq.Add(1), 10) }

// listen is a span on the fixture's book from from to to, ending at the
// fixture's clock minus ago and lasting its played length at 1x.
func (f *syncFixture) listen(start string, from, to float64, ago time.Duration, base *int64) SyncEvent {
	ended := f.clock.Add(-ago)
	started := ended.Add(-time.Duration((to - from) * float64(time.Second)))
	if to < from {
		started = ended.Add(-15 * time.Second)
	}
	return SyncEvent{ID: nextSyncID("ev-"), Kind: EventListen, LibraryID: f.book.LibraryID, Path: f.book.Path,
		FromPos: from, ToPos: to, Duration: syncBookLen, PlaybackSpeed: 1, Start: start,
		StartedAt: started.Format(time.RFC3339Nano), EndedAt: ended.Format(time.RFC3339Nano), BaseVersion: base}
}

func (f *syncFixture) finishEvent(kind string, ago time.Duration) SyncEvent {
	return SyncEvent{ID: nextSyncID("ev-"), Kind: kind, LibraryID: f.book.LibraryID, Path: f.book.Path,
		At: f.clock.Add(-ago).Format(time.RFC3339Nano)}
}

func wantResult(t *testing.T, got SyncResult, status, reason string) {
	t.Helper()
	if got.Status != status || got.Reason != reason {
		t.Fatalf("result %+v, want %s %s", got, status, reason)
	}
}

func (f *syncFixture) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := f.c.db.QueryRowContext(f.ctx, query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Failure 1 and 6: an offline span from a stale base never moves the place back
// silently. Against a further row it is diverged, the row kept and the span's
// place offered and persisted; further than the row it is kept and the row's
// place offered. The row's own device carrying on from an older base keeps the
// offer; a device that saw it and carries on clears it. Control: moving back
// on purpose from the version seen applies.
func TestSyncDiverged(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	wantResult(t, f.syncOne(t, "phone", f.listen("resume", 17000, 17500, 70*time.Minute, base(0))), statusApplied, "")
	wantResult(t, f.syncOne(t, "phone", f.listen("continue", 17500, 18000, time.Hour, base(1))), statusApplied, "")
	// The watch had version 1, went offline and listened 4:00:00 to 4:40:00.
	res := f.syncOne(t, "watch", f.listen("resume", 14400, 16800, 30*time.Minute, base(1)))
	if res.Status != statusDiverged || res.Kept != "stored" || res.OtherPlace == nil ||
		res.OtherPlace.Position != 16800 || res.OtherPlace.DeviceID != "watch" || res.OtherPlace.DeviceName != "watch's phone" {
		t.Fatalf("stale span: %+v", res)
	}
	p := f.progress(t)
	if p.Position != 18000 || p.DeviceID != "phone" || p.Version != 2 || p.OtherPlace == nil ||
		p.OtherPlace.Position != 16800 || p.OtherPlace.DeviceID != "watch" || p.DeviceName != "phone's phone" {
		t.Fatalf("row after the stale span: %+v other %+v", p, p.OtherPlace)
	}
	// The row's own device carrying on from an older base (1, before the offer's
	// version 3) applies and keeps the offer.
	wantResult(t, f.syncOne(t, "phone", f.listen("continue", 18000, 18100, 20*time.Minute, base(1))), statusApplied, "")
	if p = f.progress(t); p.Position != 18100 || p.OtherPlace == nil {
		t.Fatalf("offer dropped: %+v", p)
	}
	// A device further on, from a stale base: kept event, the row's place offered.
	res = f.syncOne(t, "tablet", f.listen("resume", 19000, 20000, 10*time.Minute, base(1)))
	if res.Status != statusDiverged || res.Kept != "event" || res.OtherPlace == nil ||
		res.OtherPlace.DeviceID != "phone" || res.OtherPlace.Position != 18100 {
		t.Fatalf("further span: %+v", res)
	}
	p = f.progress(t)
	if p.Position != 20000 || p.DeviceID != "tablet" || p.OtherPlace == nil || p.OtherPlace.DeviceID != "phone" {
		t.Fatalf("row after the further span: %+v other %+v", p, p.OtherPlace)
	}
	// Control: the tablet, which saw this version, moves back on purpose: applies
	// and, its base at the offer's version, clears the offer.
	wantResult(t, f.syncOne(t, "tablet", f.listen("moved_back", 10000, 10100, 5*time.Minute, base(p.Version))), statusApplied, "")
	p = f.progress(t)
	if p.Position != 10100 || p.OtherPlace != nil {
		t.Fatalf("moved back: %+v other %+v", p, p.OtherPlace)
	}
}

// The row's own device carrying on from the version it acknowledged before an
// offer existed (its own write) keeps the offer, so its answer carries it; its
// next span, on the version that answer had, clears it.
func TestSyncOfferKeptByOlderBase(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	f.syncOne(t, "phone", f.listen("resume", 17000, 18000, time.Hour, base(0)))
	f.syncOne(t, "phone", f.listen("continue", 18000, 18100, 50*time.Minute, base(1)))
	f.syncOne(t, "watch", f.listen("resume", 14400, 16800, 40*time.Minute, base(1)))
	p := f.progress(t)
	if p.OtherPlace == nil || p.Version != 2 {
		t.Fatalf("setup: %+v", p)
	}
	// The phone acknowledged version 2 (its own write) before the watch's offer:
	// its next span on base 2 applies and keeps the offer, which its answer carries.
	a := f.sync(t, f.batch(t, "phone", f.listen("continue", 18100, 18200, 30*time.Minute, base(2))))
	wantResult(t, a.Results[0], statusApplied, "")
	if p = f.progress(t); p.Position != 18200 || p.OtherPlace == nil || a.Progress[0].OtherPlace == nil {
		t.Fatalf("offer cleared by the version acknowledged before it: %+v", p)
	}
	// ... and one on version 3 (the answer that carried it) clears it.
	wantResult(t, f.syncOne(t, "phone", f.listen("continue", 18200, 18300, 20*time.Minute, base(3))), statusApplied, "")
	if p = f.progress(t); p.OtherPlace != nil {
		t.Fatalf("offer kept by a base that saw it: %+v", p.OtherPlace)
	}
}

// Failure 2: a cold-start resume near zero, and its continue chain, never move a
// row further on back; a restart from the version seen applies; a finished row
// is not protected.
func TestSyncResumeBehind(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	f.syncOne(t, "phone", f.listen("resume", 200, 300, time.Hour, base(0)))
	res := f.syncOne(t, "phone", f.listen("resume", 0, 15, 30*time.Minute, base(1)))
	wantResult(t, res, statusNotApplied, reasonResumeBehind)
	if res.OtherPlace == nil || res.OtherPlace.Position != 15 {
		t.Fatalf("resume_behind carries the event's place: %+v", res)
	}
	wantResult(t, f.syncOne(t, "phone", f.listen("continue", 15, 30, 29*time.Minute, base(1))), statusNotApplied, reasonResumeBehind)
	// A cold start on another device (base 0, it had no place yet): the same, and
	// no offer is kept for it.
	wantResult(t, f.syncOne(t, "watch", f.listen("resume", 0, 15, 28*time.Minute, base(0))), statusNotApplied, reasonResumeBehind)
	wantResult(t, f.syncOne(t, "watch", f.listen("continue", 15, 30, 27*time.Minute, nil)), statusNotApplied, reasonResumeBehind)
	if p := f.progress(t); p.Position != 300 || p.OtherPlace != nil {
		t.Fatalf("moved back: %+v", p)
	}
	wantResult(t, f.syncOne(t, "phone", f.listen("restart", 0, 15, 20*time.Minute, base(1))), statusApplied, "")
	if p := f.progress(t); p.Position != 15 {
		t.Fatalf("restart: %+v", p)
	}
	// Finished: a resume near zero may move it (the restart of a finished book).
	wantResult(t, f.syncOne(t, "phone", f.finishEvent(EventFinish, 10*time.Minute)), statusApplied, "")
	p := f.progress(t)
	wantResult(t, f.syncOne(t, "phone", f.listen("resume", 0, 15, 5*time.Minute, base(p.Version))), statusApplied, "")
	if p = f.progress(t); p.Position != 15 || !p.Finished {
		t.Fatalf("resume on a finished row: %+v", p)
	}
}

// Failure 3: a late stale event of the same lineage is "older"; a replayed id
// is "duplicate", and so is an id repeated in one batch.
func TestSyncStaleAndDuplicates(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	first := f.listen("resume", 100, 200, 10*time.Minute, nil)
	wantResult(t, f.syncOne(t, "phone", first), statusApplied, "")
	wantResult(t, f.syncOne(t, "phone", f.listen("continue", 150, 180, 20*time.Minute, nil)), statusNotApplied, reasonOlder)
	wantResult(t, f.syncOne(t, "phone", first), statusDuplicate, "")
	again := f.listen("continue", 200, 215, 9*time.Minute, nil)
	a := f.sync(t, f.batch(t, "phone", again, again))
	wantResult(t, a.Results[0], statusApplied, "")
	wantResult(t, a.Results[1], statusDuplicate, "")
	if n := f.count(t, `SELECT COUNT(*) FROM listening_events WHERE event_id = ?`, again.ID); n != 1 {
		t.Fatalf("%d rows for one id", n)
	}
}

// Failure 4: a device clock 3 h behind lands at the true time by sent_at, and
// by clock_offset; a span corrected into the future is pulled back to now,
// keeping its length.
func TestSyncClockCorrection(t *testing.T) {
	t.Parallel()
	for _, viaOffset := range []bool{false, true} {
		f := newSyncFixture(t)
		skew := 3 * time.Hour
		ev := f.listen("resume", 0, 600, 0, base(0))
		// The device's clock reads 3 h behind: the span ended "now - 3 h" by it.
		ended := f.clock.Add(-skew - 10*time.Minute)
		ev.StartedAt, ev.EndedAt = ended.Add(-10*time.Minute).Format(time.RFC3339), ended.Format(time.RFC3339)
		b := f.batch(t, "watch", ev)
		if viaOffset {
			off := skew.Seconds()
			b.SentAt, b.ClockOffset = nil, &off
		} else {
			sent := f.clock.Add(-skew)
			b.SentAt = &sent
		}
		wantResult(t, f.sync(t, b).Results[0], statusApplied, "")
		wantEnd := formatSessionTime(f.clock.Add(-10 * time.Minute))
		h, err := f.c.ListHistory(f.ctx, f.user, f.book, 10)
		if err != nil || len(h) != 1 || h[0].EndedAt != wantEnd ||
			h[0].StartedAt != formatSessionTime(f.clock.Add(-20*time.Minute)) {
			t.Fatalf("offset %v: history %+v, %v, want end %s", viaOffset, h, err, wantEnd)
		}
		s, _, err := f.c.ListSessions(f.ctx, SessionFilter{})
		if err != nil || len(s) != 1 || s[0].LastAt != wantEnd || math.Abs(s[0].Listened-600) > 0.01 {
			t.Fatalf("offset %v: sessions %+v, %v", viaOffset, s, err)
		}
		if p := f.progress(t); p.UpdatedAt != wantEnd {
			t.Fatalf("offset %v: updated_at %s", viaOffset, p.UpdatedAt)
		}
	}
	// A device 1 h ahead whose sent_at is honest about its own clock, but a span
	// stamped later still: pulled back to now, 10 minutes long.
	f := newSyncFixture(t)
	ev := f.listen("resume", 0, 600, 0, base(0))
	ev.StartedAt = f.clock.Add(50 * time.Minute).Format(time.RFC3339)
	ev.EndedAt = f.clock.Add(time.Hour).Format(time.RFC3339)
	f.sync(t, f.batch(t, "watch", ev))
	h, _ := f.c.ListHistory(f.ctx, f.user, f.book, 10)
	if len(h) != 1 || h[0].EndedAt != formatSessionTime(f.clock) ||
		h[0].StartedAt != formatSessionTime(f.clock.Add(-10*time.Minute)) {
		t.Fatalf("future span: %+v", h)
	}
	// Past what a Duration holds: a sentinel sent_at (year 1, its shift saturating
	// alike on every platform) and a span dated in the year 9999 both land at now,
	// 10 minutes long, never inverted.
	for _, tc := range []struct{ sent, started, ended string }{
		{"0001-01-01T00:00:00Z", f.clock.Add(-20 * time.Minute).Format(time.RFC3339),
			f.clock.Add(-10 * time.Minute).Format(time.RFC3339)},
		{f.clock.Format(time.RFC3339), "9999-12-31T23:49:59Z", "9999-12-31T23:59:59Z"},
	} {
		g := newSyncFixture(t)
		ev := g.listen("resume", 0, 600, 0, base(0))
		ev.StartedAt, ev.EndedAt = tc.started, tc.ended
		b := g.batch(t, "watch", ev)
		sent, err := time.Parse(time.RFC3339, tc.sent)
		if err != nil {
			t.Fatal(err)
		}
		b.SentAt = &sent
		wantResult(t, g.sync(t, b).Results[0], statusApplied, "")
		h, _ := g.c.ListHistory(g.ctx, g.user, g.book, 10)
		if len(h) != 1 || h[0].EndedAt != formatSessionTime(g.clock) ||
			h[0].StartedAt != formatSessionTime(g.clock.Add(-10*time.Minute)) {
			t.Fatalf("sent %s, span %s-%s: history %+v", tc.sent, tc.started, tc.ended, h)
		}
	}
}

// Failure 5: a batch posted twice is all duplicate and counted once; a batch
// whose transaction fails stores nothing, and its retry applies once.
func TestSyncReplayAndFailedBatch(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	b := f.batch(t, "phone", f.listen("resume", 0, 600, 20*time.Minute, base(0)),
		f.listen("continue", 600, 1200, 10*time.Minute, base(0)))
	for _, r := range f.sync(t, b).Results {
		wantResult(t, r, statusApplied, "")
	}
	before, hist := f.listenedSum(t), f.count(t, `SELECT COUNT(*) FROM listening_history`)
	if math.Abs(before-1200) > 0.01 || hist != 1 {
		t.Fatalf("first post: listened %v, %d history rows", before, hist)
	}
	pBefore := f.progress(t)
	for _, r := range f.sync(t, b).Results {
		wantResult(t, r, statusDuplicate, "")
	}
	if f.listenedSum(t) != before || f.count(t, `SELECT COUNT(*) FROM listening_history`) != hist ||
		f.progress(t).Version != pBefore.Version {
		t.Fatal("a replay counted again")
	}

	// A failing transaction (history refuses its insert) stores nothing.
	if _, err := f.c.db.ExecContext(f.ctx, `CREATE TRIGGER fail_history BEFORE INSERT ON listening_history
		BEGIN SELECT RAISE(ABORT, 'boom'); END`); err != nil {
		t.Fatal(err)
	}
	failing := f.batch(t, "phone", f.listen("jump", 5000, 5600, 5*time.Minute, base(pBefore.Version)))
	if _, err := f.c.SyncListening(f.ctx, failing); err == nil {
		t.Fatal("the failing batch answered")
	}
	if n := f.count(t, `SELECT COUNT(*) FROM listening_events WHERE event_id = ?`, failing.Events[0].ID); n != 0 ||
		f.progress(t).Position != pBefore.Position {
		t.Fatalf("a failed batch stored its event (%d) or place", n)
	}
	if _, err := f.c.db.ExecContext(f.ctx, `DROP TRIGGER fail_history`); err != nil {
		t.Fatal(err)
	}
	wantResult(t, f.sync(t, failing).Results[0], statusApplied, "")
	wantResult(t, f.sync(t, failing).Results[0], statusDuplicate, "")
}

// Two first spans in one POST (both on base 0) chain rather than diverge from
// each other, and a run of continue spans makes one session and one history row.
func TestSyncInBatchChaining(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	a := f.sync(t, f.batch(t, "phone",
		f.listen("resume", 0, 15, 45*time.Second, base(0)),
		f.listen("continue", 15, 30, 30*time.Second, base(0)),
		f.listen("continue", 30, 45, 15*time.Second, base(0))))
	for _, r := range a.Results {
		wantResult(t, r, statusApplied, "")
	}
	if len(a.Progress) != 1 || a.Progress[0].Position != 45 || a.Progress[0].Version != 3 {
		t.Fatalf("answer's progress: %+v", a.Progress)
	}
	if a.ServerTime != formatSessionTime(f.clock) {
		t.Fatalf("server_time %s", a.ServerTime)
	}
	h, _ := f.c.ListHistory(f.ctx, f.user, f.book, 10)
	if len(h) != 1 || h[0].From != 0 || h[0].To != 45 {
		t.Fatalf("history: %+v", h)
	}
	s, _, _ := f.c.ListSessions(f.ctx, SessionFilter{})
	if len(s) != 1 || math.Abs(s[0].Listened-45) > 0.01 || s[0].State != SessionPlaying {
		t.Fatalf("sessions: %+v", s)
	}
	// A seek ahead inside a span is not listening (the clip).
	f.syncOne(t, "phone", f.listen("jump", 1000, 1000, 0, base(3)))
	ev := f.listen("continue", 1000, 4000, 0, base(4))
	ev.StartedAt = f.clock.Add(-15 * time.Second).Format(time.RFC3339)
	f.syncOne(t, "phone", ev)
	if s, _, _ = f.c.ListSessions(f.ctx, SessionFilter{}); math.Abs(s[0].Listened-60) > 0.01 {
		t.Fatalf("a seek ahead counted: %+v", s)
	}
}

// Failure 7: a finish holds against a later listen from a device that never saw
// it; an older unfinish is "older", a newer one clears it; a legacy PUT with
// finished false, newer, still clears it.
func TestSyncFinishOrdering(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	f.syncOne(t, "phone", f.listen("resume", 0, 1000, 3*time.Hour, base(0)))
	// The phone plays on (version 2), then the watch's offline finish from an hour
	// before arrives.
	f.syncOne(t, "phone", f.listen("continue", 1000, 2000, 2*time.Hour, base(1)))
	wantResult(t, f.syncOne(t, "watch", f.finishEvent(EventFinish, 150*time.Minute)), statusApplied, "")
	p := f.progress(t)
	if !p.Finished || p.Position != syncBookLen || p.FinishedAt == "" {
		t.Fatalf("finish: %+v", p)
	}
	// The phone, which never saw it, plays on from version 2.
	wantResult(t, f.syncOne(t, "phone", f.listen("continue", 2000, 3000, time.Hour, base(2))), statusDiverged, "")
	if p = f.progress(t); !p.Finished {
		t.Fatalf("a listen unfinished the book: %+v", p)
	}
	// A listen that applies (the row's device, the version it saw) still never
	// touches the finish.
	wantResult(t, f.syncOne(t, "watch", f.listen("moved_back", 3000, 3100, 50*time.Minute, base(p.Version))), statusApplied, "")
	if p = f.progress(t); !p.Finished || p.Position != 3100 {
		t.Fatalf("applied listen: %+v", p)
	}
	wantResult(t, f.syncOne(t, "phone", f.finishEvent(EventUnfinish, 3*time.Hour)), statusNotApplied, reasonOlder)
	wantResult(t, f.syncOne(t, "phone", f.finishEvent(EventUnfinish, 40*time.Minute)), statusApplied, "")
	if p = f.progress(t); p.Finished || p.FinishedAt != "" || p.Position != 3100 {
		t.Fatalf("unfinish: %+v", p)
	}
	wantResult(t, f.syncOne(t, "phone", f.finishEvent(EventFinish, 30*time.Minute)), statusApplied, "")
	if p = f.progress(t); !p.Finished {
		t.Fatalf("finish again: %+v", p)
	}
	// Legacy: a newer PUT with finished false still clears it (last-write-wins).
	if _, err := f.c.SaveProgress(f.ctx, f.user, Progress{Ref: f.book, Position: 10, Duration: syncBookLen,
		DeviceID: "old-app", UpdatedAt: f.clock.Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	if p = f.progress(t); p.Finished {
		t.Fatalf("a newer PUT did not unfinish: %+v", p)
	}
	// ... and an older finish event after it is "older".
	wantResult(t, f.syncOne(t, "watch", f.finishEvent(EventFinish, time.Minute)), statusNotApplied, reasonOlder)
}

// Failure 9: another edition's length is rejected and nothing is stored; a file
// place on a book whose file order changed lands in the same file (fe#188); a
// file not in the book falls back to the whole-book seconds.
func TestSyncFingerprintAndFilePlaces(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	ev := f.listen("resume", 0, 100, time.Minute, base(0))
	ev.Duration = syncBookLen + 120
	a := f.sync(t, f.batch(t, "phone", ev))
	wantResult(t, a.Results[0], statusRejected, reasonDurationMismatch)
	if n := f.count(t, `SELECT COUNT(*) FROM listening_events`); n != 0 || f.progress(t) != nil || len(a.Progress) != 0 {
		t.Fatalf("a rejected event stored (%d) or touched progress", n)
	}
	// Within 10 s is the same edition.
	ev = f.listen("resume", 0, 100, time.Minute, base(0))
	ev.Duration = syncBookLen + 9
	wantResult(t, f.syncOne(t, "phone", ev), statusApplied, "")

	// The device's download is in the old order (01, 02); the server's is now 02, 01.
	f.upsertBook(t, "Author/Book/02.mp3", "Author/Book/01.mp3")
	ev = f.listen("continue", 100, 200, 30*time.Second, base(1))
	from, to, file := 100.0, 200.0, "Author/Book/01.mp3"
	ev.FromFile, ev.FromFilePos, ev.ToFile, ev.ToFilePos = &file, &from, &file, &to
	wantResult(t, f.syncOne(t, "phone", ev), statusApplied, "")
	// The row's last span keeps the place the device sent (fe#421), so the two differ.
	if p := f.progress(t); p.Position != syncBookLen/2+200 || p.LastSpan == nil || p.LastSpan.ToPos != 200 {
		t.Fatalf("file place: %v (last span %+v), want %v", p.Position, p.LastSpan, syncBookLen/2+200)
	}
	var stored float64
	if err := f.c.db.QueryRowContext(f.ctx, `SELECT to_pos FROM listening_events WHERE event_id = ?`, ev.ID).Scan(&stored); err != nil ||
		stored != syncBookLen/2+200 {
		t.Fatalf("stored to_pos %v, %v", stored, err)
	}
	// A place past the file's end is clamped to it; a file not in the book is the sent seconds.
	p := f.progress(t)
	ev = f.listen("jump", 300, 400, 0, base(p.Version))
	gone, far := "Author/Book/99.mp3", 1e9
	ev.FromFile, ev.FromFilePos, ev.ToFile, ev.ToFilePos = &gone, &far, &file, &far
	wantResult(t, f.syncOne(t, "phone", ev), statusApplied, "")
	if p := f.progress(t); p.Position != syncBookLen {
		t.Fatalf("clamped: %v", p.Position)
	}
	if err := f.c.db.QueryRowContext(f.ctx, `SELECT from_pos FROM listening_events WHERE event_id = ?`, ev.ID).Scan(&stored); err != nil ||
		stored != 300 {
		t.Fatalf("fallback from_pos %v, %v", stored, err)
	}
}

// server#776: a download keeps the lengths its files had when it was made, and
// FFmpeg 8 reads an unchanged MP3 a little shorter, so once a book of many files
// is read again its download's length is off by that much a file. Its listens
// are the same recording's: they apply, at the file place they were made at.
// Another recording's length, and a book of few files' past 10 s, are refused.
func TestSyncFingerprintManyFiles(t *testing.T) {
	t.Parallel()
	const fileLen = 300.0
	// indexed (re)indexes the book as n files of length each, and returns its
	// files and its length, as a player reads them (its queue's audio length).
	indexed := func(t *testing.T, f *syncFixture, n int, length float64) ([]SyncFile, float64) {
		t.Helper()
		files := make([]SyncFile, n)
		total := 0.0
		for i := range files {
			files[i] = SyncFile{Path: fmt.Sprintf("Author/Book/%03d.mp3", i+1), Offset: total, Duration: length}
			total += length
		}
		f.upsertSized(t, total, files...)
		return files, total
	}
	for _, tc := range []struct {
		name    string
		files   int
		drift   float64 // how much shorter each file reads now
		off     float64 // how much longer still the device's book is
		applied bool
	}{
		{"LibriVox, read shorter", 200, 0.1, 0, true},
		{"44.1 kHz, read shorter", 400, 0.044, 0, true},
		{"read longer (an older ffprobe)", 200, -0.1, 0, true},
		{"many files, another recording", 200, 0, 26, false},
		{"many files, a shorter recording", 200, 0, -26, false},
		{"few files keep 10 s", 80, 0, 9, true},
		{"few files, past 10 s", 80, 0, 11, false},
		{"one file, past 10 s", 1, 11, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSyncFixture(t)
			// Downloaded, then listened to offline: 100 s inside the last file.
			kept, length := indexed(t, f, tc.files, fileLen)
			last := kept[len(kept)-1]
			ev := f.inFile("resume", length+tc.off, base(0), last.Path, 50, last.Offset+50, last.Path, 150, last.Offset+150)
			// The server reads the files again before the device is back online.
			now, _ := indexed(t, f, tc.files, fileLen-tc.drift)
			res := f.syncOne(t, "phone", ev)
			if !tc.applied {
				wantResult(t, res, statusRejected, reasonDurationMismatch)
				if p := f.progress(t); p != nil || f.listenedSum(t) != 0 {
					t.Fatalf("a refused listen stored: %+v", p)
				}
				return
			}
			wantResult(t, res, statusApplied, "")
			want := now[len(now)-1].Offset + 150
			if p := f.progress(t); p == nil || !near(p.Position, want) {
				t.Fatalf("place %+v, want %v", p, want)
			}
			if got := f.listenedSum(t); !near(got, 100) {
				t.Fatalf("listened %v, want 100", got)
			}
		})
	}
}

// A book of many files whose length is off by more than 10 s but within its
// files' allowance is refused where a file's name holds other audio now: with
// an intro added and every file after it renumbered, the place is a whole file
// away from the one the device sent. Either end is enough, and within 10 s the
// file place is trusted as before (an older file order, fe#188).
func TestSyncFingerprintRenumberedFiles(t *testing.T) {
	t.Parallel()
	const n, fileLen = 400, 300.0
	name := func(i int) string { return fmt.Sprintf("Author/Book/%03d.mp3", i) }
	for _, tc := range []struct {
		name     string
		intro    float64
		from, to int // the files the span starts and ends in, as downloaded
		applied  bool
	}{
		{"40 s intro", 40, 200, 200, false},
		{"40 s intro, only the end moved", 40, 1, 2, false},
		{"8 s intro", 8, 200, 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSyncFixture(t)
			files := []SyncFile{{Path: name(1), Duration: tc.intro}}
			for i := 1; i <= n; i++ {
				files = append(files, SyncFile{Path: name(i + 1), Duration: fileLen})
			}
			f.upsertSized(t, n*fileLen+tc.intro, files...)
			at := func(file int, pos float64) float64 { return float64(file-1)*fileLen + pos }
			res := f.syncOne(t, "phone", f.inFile("resume", n*fileLen, base(0),
				name(tc.from), 5, at(tc.from, 5), name(tc.to), 200, at(tc.to, 200)))
			if tc.applied {
				wantResult(t, res, statusApplied, "")
				return
			}
			wantResult(t, res, statusRejected, reasonDurationMismatch)
			if p := f.progress(t); p != nil || f.listenedSum(t) != 0 {
				t.Fatalf("a refused listen stored: %+v", p)
			}
		})
	}
}

// Past 10 s an end in a file the index holds at length 0 is judged by the place
// it was at, not by its clamp to the next file's start (server#720): the file
// did not move, however many seconds were played in it.
func TestSyncFingerprintUnsizedFile(t *testing.T) {
	t.Parallel()
	const n, unsized, fileLen, drift = 200, 100, 300.0, 0.1
	name := func(i int) string { return fmt.Sprintf("Author/Book/%03d.mp3", i) }
	// indexed (re)indexes the book with each sized file length long, and returns
	// the unsized file's start and the book's length.
	indexed := func(t *testing.T, f *syncFixture, length float64) (start, total float64) {
		t.Helper()
		files := make([]SyncFile, n)
		for i := range files {
			files[i] = SyncFile{Path: name(i + 1), Duration: length}
		}
		files[unsized-1].Duration = 0
		f.upsertSized(t, (n-1)*length, files...)
		return (unsized - 1) * length, (n - 1) * length
	}
	for _, tc := range []struct {
		name             string
		fromFile, toFile int
		from, to         float64 // the seconds in them
		listened         float64
	}{
		{"both ends", unsized, unsized, 100, 200, 100},
		{"the end", unsized - 1, unsized, 250, 200, 250 - drift},
		{"the start", unsized, unsized + 1, 200, 60, 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSyncFixture(t)
			start, length := indexed(t, f, fileLen)
			// at is a file place on the download's timeline.
			at := func(file int, pos float64) float64 {
				if file < unsized {
					return start - fileLen + pos
				}
				return start + pos // the unsized file, and the one after it, start here
			}
			ev := f.inFile("resume", length, base(0),
				name(tc.fromFile), tc.from, at(tc.fromFile, tc.from), name(tc.toFile), tc.to, at(tc.toFile, tc.to))
			ev.StartedAt = f.clock.Add(-10 * time.Minute).Format(time.RFC3339Nano)
			now, _ := indexed(t, f, fileLen-drift)
			wantResult(t, f.syncOne(t, "phone", ev), statusApplied, "")
			want := now
			if tc.toFile > unsized {
				want += tc.to
			}
			if p := f.progress(t); p == nil || !near(p.Position, want) {
				t.Fatalf("place %+v, want %v", p, want)
			}
			if got := f.listenedSum(t); !near(got, tc.listened) {
				t.Fatalf("listened %v, want %v", got, tc.listened)
			}
		})
	}
}

// upsertSized (re)indexes the fixture's book at length total with these files
// (path and length, in order), for places in a file of length 0.
func (f *syncFixture) upsertSized(t *testing.T, total float64, files ...SyncFile) {
	t.Helper()
	b := &Book{LibraryID: f.lib, RelPath: f.book.Path, IsFolder: true, Title: "The Book", Duration: total,
		Codec: "mp3", Size: 1000, AddedAt: "2026-09-20T00:00:00Z"}
	for i, file := range files {
		b.Files = append(b.Files, BookFile{RelPath: file.Path, Seq: i, Duration: file.Duration, Format: "mp3"})
	}
	if _, err := f.c.UpsertBook(f.ctx, b); err != nil {
		t.Fatal(err)
	}
}

// inFile is a listen on a book of length total whose two ends are file places
// (file, seconds in it), whole the whole-book seconds the device sent with them.
func (f *syncFixture) inFile(start string, total float64, base *int64,
	fromFile string, fromPos, fromWhole float64, toFile string, toPos, toWhole float64) SyncEvent {
	ev := f.listen(start, fromWhole, toWhole, 0, base)
	ev.Duration = total
	ev.FromFile, ev.FromFilePos, ev.ToFile, ev.ToFilePos = &fromFile, &fromPos, &toFile, &toPos
	return ev
}

// listenedSum is the seconds listened over every stored session.
func (f *syncFixture) listenedSum(t *testing.T) float64 {
	t.Helper()
	var v float64
	if err := f.c.db.QueryRowContext(f.ctx, `SELECT COALESCE(SUM(listened), 0) FROM listening_sessions`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// server#720: a place in a file the index holds at length 0 is stored at the
// next file's start (never past the book's length, never a finish), the place
// as sent kept as the row's last span and its seconds still counted as
// listening; the next file opened as a jump applies; a resume landing in it far
// behind the row is refused as resume_behind (sent as 209 s it would have
// moved the row on, past the book's end).
func TestSyncUnsizedFileBetween(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	const total = 180.0
	one, unsized, three := "Author/Book/01.mp3", "Author/Book/02.mp3", "Author/Book/03.mp3"
	f.upsertSized(t, total, SyncFile{Path: one, Duration: 60}, SyncFile{Path: unsized}, SyncFile{Path: three, Duration: 120})

	ev := f.inFile("resume", total, base(0), unsized, 100, 160, unsized, 149, 209)
	wantResult(t, f.syncOne(t, "phone", ev), statusApplied, "")
	p := f.progress(t)
	if p.Position != 60 || p.Finished || p.LastSpan == nil || p.LastSpan.ToPos != 209 {
		t.Fatalf("unsized middle file: %+v (last span %+v), want 60 unfinished, last span 209", p, p.LastSpan)
	}
	if got := f.listenedSum(t); math.Abs(got-49) > 0.5 {
		t.Fatalf("listened %v, want the 49 s played in the file", got)
	}

	// The player ends the span there and opens the next file as a jump.
	wantResult(t, f.syncOne(t, "phone", f.inFile("jump", total, base(p.Version), three, 0, 60, three, 100, 160)),
		statusApplied, "")
	if p = f.progress(t); p.Position != 160 || p.Finished {
		t.Fatalf("jump into the next file: %+v, want 160", p)
	}

	// Refused: a resume in the unsized file is 100 s behind the row, offered
	// at the next file's start.
	ev = f.inFile("resume", total, base(p.Version), unsized, 0, 60, unsized, 149, 209)
	res := f.syncOne(t, "phone", ev)
	wantResult(t, res, statusNotApplied, reasonResumeBehind)
	if res.OtherPlace == nil || res.OtherPlace.Position != 60 {
		t.Fatalf("offered place %+v, want 60", res.OtherPlace)
	}
	if p = f.progress(t); p.Position != 160 {
		t.Fatalf("a refused resume moved the row: %v", p.Position)
	}
}

// server#720: a place in an unsized first file is kept as sent, as it was
// before the clamp: at the next file's start it would be 0, a book never
// started, gone from Continue listening.
func TestSyncUnsizedFirstFile(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	const total = 120.0
	unsized, two := "Author/Book/01.mp3", "Author/Book/02.mp3"
	f.upsertSized(t, total, SyncFile{Path: unsized}, SyncFile{Path: two, Duration: 120})

	wantResult(t, f.syncOne(t, "phone", f.inFile("resume", total, base(0), unsized, 100, 100, unsized, 149, 149)),
		statusApplied, "")
	p := f.progress(t)
	if p.Position != 149 || p.Finished {
		t.Fatalf("unsized first file: %+v, want 149 unfinished", p)
	}
	if got := f.listenedSum(t); math.Abs(got-49) > 0.5 {
		t.Fatalf("listened %v, want the 49 s played in the file", got)
	}
	if in, err := f.c.InProgress(f.ctx, f.user, []Ref{f.book}); err != nil || !in[f.book] {
		t.Fatalf("in progress %+v, %v, want the book", in, err)
	}
}

// server#720: a place in an unsized last file runs to the book's length when
// the index knows a longer one than its files, and stops there unfinished.
func TestSyncUnsizedLastFile(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	const total = 100.0
	one, unsized := "Author/Book/01.mp3", "Author/Book/02.mp3"
	f.upsertSized(t, total, SyncFile{Path: one, Duration: 60}, SyncFile{Path: unsized})

	wantResult(t, f.syncOne(t, "phone", f.inFile("resume", total, base(0), unsized, 10, 70, unsized, 30, 90)),
		statusApplied, "")
	p := f.progress(t)
	if p.Position != 90 {
		t.Fatalf("inside the book's length: %v, want 90", p.Position)
	}
	wantResult(t, f.syncOne(t, "phone", f.inFile("continue", total, base(p.Version), unsized, 30, 90, unsized, 149, 209)),
		statusApplied, "")
	if p = f.progress(t); p.Position != total || p.Finished {
		t.Fatalf("past the book's length: %+v, want %v unfinished", p, total)
	}
}

// remapEnd's file places: a sized file clamps to its own end, an unsized one
// to the next file's start or the book's known length, never moving a place
// before the file's start (nor to 0 at the book's start: the place as sent);
// a file not in the book is the sent seconds.
func TestRemapEnd(t *testing.T) {
	t.Parallel()
	files := []SyncFile{{Path: "a.mp3", Duration: 60}, {Path: "z.mp3", Offset: 60}, {Path: "c.mp3", Offset: 60, Duration: 40}}
	mid, last := &SyncBook{Duration: 100, Files: files}, files[:2]
	first := &SyncBook{Duration: 60, Files: []SyncFile{{Path: "y.mp3"}, {Path: "a.mp3", Duration: 60}}}
	for _, tc := range []struct {
		name        string
		book        *SyncBook
		file        string
		pos         float64
		want        float64
		wantUnsized string
	}{
		{"no book", nil, "a.mp3", 5, 999, ""},
		{"sized", mid, "a.mp3", 30, 30, ""},
		{"sized past its end", mid, "a.mp3", 90, 60, ""},
		{"unsized in the middle", mid, "z.mp3", 149, 60, "z.mp3"},
		{"unsized at its start", mid, "z.mp3", 0, 60, "z.mp3"},
		{"unsized last, longer book", &SyncBook{Duration: 100, Files: last}, "z.mp3", 30, 90, "z.mp3"},
		{"unsized last, past the book", &SyncBook{Duration: 100, Files: last}, "z.mp3", 149, 100, "z.mp3"},
		{"unsized last, book its files' length", &SyncBook{Duration: 60, Files: last}, "z.mp3", 30, 60, "z.mp3"},
		{"unsized last, book shorter than its files", &SyncBook{Duration: 50, Files: last}, "z.mp3", 30, 60, "z.mp3"},
		{"unsized last, no book length", &SyncBook{Files: last}, "z.mp3", 30, 90, ""},
		{"unsized first, no book length", &SyncBook{Files: []SyncFile{{Path: "y.mp3"}, {Path: "z.mp3"}}}, "y.mp3", 30, 30, ""},
		{"unsized first, played into", first, "y.mp3", 30, 30, ""},
		{"unsized first, at its start", first, "y.mp3", 0, 0, ""},
		{"unsized first two, the second", &SyncBook{Duration: 60, Files: append([]SyncFile{{Path: "x.mp3"}}, first.Files...)}, "y.mp3", 30, 30, ""},
		{"not the book's file", mid, "gone.mp3", 30, 999, ""},
	} {
		got, unsized := remapEnd(tc.book, 999, &tc.file, &tc.pos)
		name := ""
		if unsized != nil {
			name = unsized.Path
		}
		if got != tc.want || name != tc.wantUnsized {
			t.Errorf("%s: %v %q, want %v %q", tc.name, got, name, tc.want, tc.wantUnsized)
		}
	}
}

// server#720: a span from a sized file into an unsized one counts the seconds
// played in both, though its end is placed at the unsized file's start.
func TestSyncIntoUnsizedFile(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	const total = 180.0
	one, unsized, three := "Author/Book/01.mp3", "Author/Book/02.mp3", "Author/Book/03.mp3"
	f.upsertSized(t, total, SyncFile{Path: one, Duration: 60}, SyncFile{Path: unsized}, SyncFile{Path: three, Duration: 120})

	// 50 s into the first file, then 30 s into the unsized one: 40 s played.
	wantResult(t, f.syncOne(t, "phone", f.inFile("resume", total, base(0), one, 50, 50, unsized, 30, 90)),
		statusApplied, "")
	if p := f.progress(t); p.Position != 60 || p.Finished {
		t.Fatalf("into the unsized file: %+v, want 60", p)
	}
	if got := f.listenedSum(t); math.Abs(got-40) > 0.5 {
		t.Fatalf("listened %v, want the 40 s played across both files", got)
	}
}

// Failure 10: an event 89 days old applies, 91 days is too old; the prune keeps
// 120 days.
func TestSyncAgeAndPrune(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	wantResult(t, f.syncOne(t, "phone", f.listen("resume", 0, 100, 89*24*time.Hour, base(0))), statusApplied, "")
	wantResult(t, f.syncOne(t, "phone", f.listen("continue", 100, 200, 91*24*time.Hour, base(0))), statusRejected, reasonTooOld)
	if _, err := f.c.SaveProgress(f.ctx, f.user, Progress{Ref: f.book, Position: 300, DeviceID: "old",
		UpdatedAt: f.clock.Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM listening_events`); n != 2 {
		t.Fatalf("%d events", n)
	}
	f.clock = f.clock.Add(31*24*time.Hour + time.Hour) // the 89-day event is now 120 d + 1 h old
	n, err := f.c.PruneListeningEvents(f.ctx, f.clock.Add(-SyncRetention))
	if err != nil || n != 1 || f.count(t, `SELECT COUNT(*) FROM listening_events WHERE kind = 'put'`) != 1 {
		t.Fatalf("prune: %d, %v", n, err)
	}
}

// Every field check is the event's "invalid" (or unknown_kind), never the
// batch's failure, and the other events still apply.
func TestSyncEventChecks(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	good := f.listen("resume", 0, 100, time.Minute, base(0))
	file, neg := "Author/Book/01.mp3", -1.0
	cases := map[string]func(*SyncEvent){
		"bad id":         func(e *SyncEvent) { e.ID = "has space" },
		"long id":        func(e *SyncEvent) { e.ID = string(make([]byte, 65)) },
		"no library":     func(e *SyncEvent) { e.LibraryID = 0 },
		"no path":        func(e *SyncEvent) { e.Path = "" },
		"negative pos":   func(e *SyncEvent) { e.FromPos = -1 },
		"bad time":       func(e *SyncEvent) { e.EndedAt = "yesterday" },
		"ends first":     func(e *SyncEvent) { e.StartedAt, e.EndedAt = e.EndedAt, e.StartedAt },
		"too long":       func(e *SyncEvent) { e.StartedAt = f.clock.Add(-25 * time.Hour).Format(time.RFC3339) },
		"bad start":      func(e *SyncEvent) { e.Start = "teleport" },
		"half file pair": func(e *SyncEvent) { e.ToFile = &file },
		"negative file":  func(e *SyncEvent) { e.ToFile, e.ToFilePos = &file, &neg },
		"fast":           func(e *SyncEvent) { e.PlaybackSpeed = 4.5 },
		"negative base":  func(e *SyncEvent) { e.BaseVersion = base(-1) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			ev := good
			ev.ID = nextSyncID("case-")
			mutate(&ev)
			a := f.sync(t, f.batch(t, "phone", ev))
			wantResult(t, a.Results[0], statusRejected, SyncInvalid)
		})
	}
	unknown := good
	unknown.Kind = "skip"
	wantResult(t, f.syncOne(t, "phone", unknown), statusRejected, reasonUnknownKind)
	finish := f.finishEvent(EventFinish, 0)
	finish.At = "soon"
	wantResult(t, f.syncOne(t, "phone", finish), statusRejected, SyncInvalid)
	// Undecodable events (DecodeSyncEvents) and an empty batch.
	evs := DecodeSyncEvents([]json.RawMessage{
		json.RawMessage(`{"id":"x1","kind":"listen","surprise":1}`),
		json.RawMessage(`{"id":"x2","from_pos":"far"}`),
		json.RawMessage(`[]`),
	})
	a := f.sync(t, f.batch(t, "phone", append(evs, good)...))
	wantResult(t, a.Results[0], statusRejected, SyncInvalid)
	wantResult(t, a.Results[1], statusRejected, SyncInvalid)
	wantResult(t, a.Results[2], statusRejected, SyncInvalid)
	wantResult(t, a.Results[3], statusApplied, "")
	if a.Results[0].ID != "x1" || a.Results[1].ID != "x2" || a.Results[2].ID != "" {
		t.Fatalf("ids: %+v", a.Results)
	}
	empty := f.sync(t, f.batch(t, "phone"))
	if empty.ServerTime == "" || len(empty.Results) != 0 || empty.Progress == nil {
		t.Fatalf("empty batch: %+v", empty)
	}
	// A listen whose to_pos is null or missing (a player's NaN goes out as null)
	// would read as 0:00: invalid. The same event with both positions decodes.
	wire := func(id string, edit func(map[string]any)) json.RawMessage {
		ev := good
		ev.ID = id
		raw, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		edit(m)
		if raw, err = json.Marshal(m); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	evs = DecodeSyncEvents([]json.RawMessage{
		wire(nextSyncID("pos-"), func(m map[string]any) { m["to_pos"] = nil }),
		wire(nextSyncID("pos-"), func(m map[string]any) { delete(m, "from_pos") }),
		wire(nextSyncID("pos-"), func(map[string]any) {}),
	})
	a = f.sync(t, f.batch(t, "phone", evs...))
	wantResult(t, a.Results[0], statusRejected, SyncInvalid)
	wantResult(t, a.Results[1], statusRejected, SyncInvalid)
	if a.Results[2].Status == statusRejected {
		t.Fatalf("a listen with both positions: %+v", a.Results[2])
	}
}

// The legacy PUT is logged as a "put" event (applied, or not applied when
// stale), stores the token's device name and finish_changed_at, and clears no
// offer; an edit clears the offer and records the finish-state change.
func TestSaveProgressRecordsPutEvent(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	now := f.clock.Format(time.RFC3339)
	out, err := f.c.SaveProgressFrom(f.ctx, f.user, 7, Progress{Ref: f.book, Position: 50, Duration: syncBookLen,
		DeviceID: "old-app", DeviceName: "Old iPhone", UpdatedAt: now, Finished: true})
	if err != nil || out.DeviceName != "Old iPhone" {
		t.Fatalf("save: %+v, %v", out, err)
	}
	var kind, status, device string
	var token int64
	if err := f.c.db.QueryRowContext(f.ctx, `SELECT kind, status, device_id, token_id FROM listening_events`).
		Scan(&kind, &status, &device, &token); err != nil || kind != "put" || status != "applied" || device != "old-app" || token != 7 {
		t.Fatalf("put event: %s %s %s %d %v", kind, status, device, token, err)
	}
	// A stale PUT echoes the row and is logged as not applied.
	if _, err := f.c.SaveProgressFrom(f.ctx, f.user, 7, Progress{Ref: f.book, Position: 10, DeviceID: "old-app",
		UpdatedAt: f.clock.Add(-time.Hour).Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM listening_events WHERE status = 'not_applied' AND reason = 'older'`); n != 1 {
		t.Fatalf("%d stale put events", n)
	}
	// The finish is a finish-state change: an older sync unfinish is "older".
	wantResult(t, f.syncOne(t, "watch", f.finishEvent(EventUnfinish, time.Minute)), statusNotApplied, reasonOlder)

	// An offer survives a PUT, and an edit clears it.
	f.clock = f.clock.Add(time.Minute)
	f.syncOne(t, "phone", f.listen("resume", 20000, 30000, 0, base(0)))
	f.syncOne(t, "watch", f.listen("resume", 0, 600, 0, base(0)))
	if p := f.progress(t); p.OtherPlace == nil {
		t.Fatalf("no offer: %+v", p)
	}
	f.clock = f.clock.Add(time.Minute)
	saved, err := f.c.SaveProgress(f.ctx, f.user, Progress{Ref: f.book, Position: 30100, DeviceID: "old-app",
		UpdatedAt: f.clock.Format(time.RFC3339)})
	if err != nil || saved.OtherPlace == nil || f.progress(t).OtherPlace == nil {
		t.Fatalf("a PUT cleared the offer: %+v, %v", saved, err)
	}
	finished := true
	if _, err := f.c.EditProgress(f.ctx, f.user, f.book, ProgressEdit{Finished: &finished}, Scope{AllowAll: true}); err != nil {
		t.Fatal(err)
	}
	p := f.progress(t)
	if p.OtherPlace != nil || !p.Finished {
		t.Fatalf("edit: %+v", p)
	}
	var changed string
	if err := f.c.db.QueryRowContext(f.ctx, `SELECT finish_changed_at FROM progress`).Scan(&changed); err != nil ||
		changed != formatSessionTime(f.clock) {
		t.Fatalf("finish_changed_at %q, %v", changed, err)
	}
}

// A move carries the events onto the new path and drops the offer, keeping the
// device name and the finish-state change; a join puts the events on the
// joined timeline.
func TestSyncStateMovesWithTheBook(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	f.syncOne(t, "phone", f.listen("resume", 20000, 30000, 10*time.Minute, base(0)))
	f.syncOne(t, "phone", f.listen("continue", 30000, 30060, 9*time.Minute, base(1)))
	f.syncOne(t, "phone", f.finishEvent(EventFinish, 7*time.Minute))
	f.syncOne(t, "watch", f.listen("resume", 0, 600, 5*time.Minute, base(1)))
	if p := f.progress(t); p.OtherPlace == nil {
		t.Fatal("no offer to drop")
	}
	if err := f.c.MoveDurableState(f.ctx, f.lib, "Author/Book", "Author/Moved"); err != nil {
		t.Fatal(err)
	}
	p, err := f.c.GetProgress(f.ctx, f.user, Ref{LibraryID: f.lib, Path: "Author/Moved"})
	if err != nil || p == nil || p.OtherPlace != nil || p.DeviceName != "phone's phone" || !p.Finished {
		t.Fatalf("moved row: %+v, %v", p, err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM listening_events WHERE rel_path = 'Author/Moved'`); n != 4 {
		t.Fatalf("%d events moved", n)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM progress WHERE finish_changed_at IS NOT NULL`); n != 1 {
		t.Fatal("finish_changed_at not carried")
	}
	// A join: the disc's events land after the earlier discs.
	disc := Ref{LibraryID: f.lib, Path: "Joined/Disc 2"}
	b := f.batch(t, "phone", SyncEvent{ID: "disc-1", Kind: EventListen, LibraryID: f.lib, Path: disc.Path,
		FromPos: 10, ToPos: 20, Start: "resume", StartedAt: f.clock.Add(-10 * time.Second).Format(time.RFC3339),
		EndedAt: f.clock.Format(time.RFC3339)})
	f.sync(t, b)
	if err := f.c.JoinDurableState(f.ctx, f.lib, "Joined", []JoinPart{{Path: disc.Path, Offset: 1000, Duration: 500, Last: true}}, 1500); err != nil {
		t.Fatal(err)
	}
	var from, to float64
	if err := f.c.db.QueryRowContext(f.ctx, `SELECT from_pos, to_pos FROM listening_events WHERE event_id = 'disc-1'
		AND rel_path = 'Joined'`).Scan(&from, &to); err != nil || from != 1010 || to != 1020 {
		t.Fatalf("joined event %v %v %v", from, to, err)
	}
}

// Only a live span (ending within livePlaying of now) is marked transcoded from
// the token's stream marks; an old span is never live.
func TestSyncTranscodedOnlyLive(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		ago  time.Duration
		want bool
	}{{0, true}, {2 * time.Hour, false}} {
		f := newSyncFixture(t)
		b := f.batch(t, "phone", f.listen("resume", 0, 30, tc.ago, nil))
		target := b.Targets[f.book]
		target.Transcoding = true
		b.Targets[f.book] = target
		f.sync(t, b)
		s, _, err := f.c.ListSessions(f.ctx, SessionFilter{})
		if err != nil || len(s) != 1 || s[0].Transcoded != tc.want || s[0].DeviceName != "phone's phone" ||
			s[0].Client == nil || s[0].Client.Version != "2.6.0" {
			t.Fatalf("%v ago: %+v, %v", tc.ago, s, err)
		}
	}
}

// The offer is cleared only by a base the device sent (never the in-batch
// chaining's), follows its device's continue chain behind the row, and is
// dropped by a finish.
func TestSyncOfferFollowsAndClears(t *testing.T) {
	t.Parallel()
	// In one batch the watch's second span chains on its first (diverged, kept),
	// but the watch never saw the phone's place the first one offered: it stays.
	f := newSyncFixture(t)
	f.syncOne(t, "phone", f.listen("resume", 3000, 3600, 2*time.Hour, base(0)))
	a := f.sync(t, f.batch(t, "watch",
		f.listen("resume", 7200, 7215, 30*time.Second, base(0)),
		f.listen("continue", 7215, 7230, 15*time.Second, base(0))))
	if a.Results[0].Status != statusDiverged || a.Results[0].Kept != "event" || a.Results[1].Status != statusApplied {
		t.Fatalf("results: %+v", a.Results)
	}
	if p := f.progress(t); p.Position != 7230 || p.OtherPlace == nil || p.OtherPlace.DeviceID != "phone" {
		t.Fatalf("a chained span cleared the offer: %+v", p)
	}

	// A jump behind the row on a device that hadn't seen it (base 0) is offered;
	// its continue chain (resume_behind) takes the offer to where it got to, and a
	// cold start elsewhere in the book leaves it.
	g := newSyncFixture(t)
	g.syncOne(t, "phone", g.listen("resume", 17000, 18000, 3*time.Hour, base(0)))
	if res := g.syncOne(t, "watch", g.listen("jump", 14400, 14415, 70*time.Minute, base(0))); res.Status != statusDiverged ||
		res.Kept != "stored" {
		t.Fatalf("jump: %+v", res)
	}
	wantResult(t, g.syncOne(t, "watch", g.listen("continue", 14415, 16800, 30*time.Minute, base(0))),
		statusNotApplied, reasonResumeBehind)
	if p := g.progress(t); p.Position != 18000 || p.OtherPlace == nil || p.OtherPlace.Position != 16800 {
		t.Fatalf("offer after the continue chain: %+v %+v", p, p.OtherPlace)
	}
	wantResult(t, g.syncOne(t, "watch", g.listen("resume", 0, 15, 20*time.Minute, base(0))),
		statusNotApplied, reasonResumeBehind)
	if p := g.progress(t); p.OtherPlace == nil || p.OtherPlace.Position != 16800 {
		t.Fatalf("a cold start moved the offer: %+v", p.OtherPlace)
	}

	// A finish drops it (the listener chose the end), as Mark finished does.
	wantResult(t, g.syncOne(t, "phone", g.finishEvent(EventFinish, 10*time.Minute)), statusApplied, "")
	if p := g.progress(t); !p.Finished || p.OtherPlace != nil {
		t.Fatalf("the finished row kept the offer: %+v %+v", p, p.OtherPlace)
	}
}

// Restarting a book another device finished: the unfinish takes the row for
// this device, so the restart span after it applies (in one batch or two)
// rather than diverging from the finishing device and leaving the place at the
// end. An unfinish of a book that isn't finished hands nothing over.
func TestSyncRestartAfterAnotherDeviceFinished(t *testing.T) {
	t.Parallel()
	for _, split := range []bool{false, true} {
		f := newSyncFixture(t)
		f.syncOne(t, "phone", f.listen("resume", 0, 1000, 3*time.Hour, base(0)))
		wantResult(t, f.syncOne(t, "watch", f.finishEvent(EventFinish, time.Hour)), statusApplied, "")
		seen := f.progress(t).Version // the phone resumes from the finished row
		unfinish := f.finishEvent(EventUnfinish, 10*time.Minute)
		restart := f.listen("restart", 0, 15, 10*time.Minute-15*time.Second, base(seen))
		var results []SyncResult
		if split {
			results = []SyncResult{f.syncOne(t, "phone", unfinish), f.syncOne(t, "phone", restart)}
		} else {
			results = f.sync(t, f.batch(t, "phone", unfinish, restart)).Results
		}
		for _, r := range results {
			wantResult(t, r, statusApplied, "")
		}
		if p := f.progress(t); p.Finished || p.Position != 15 || p.DeviceID != "phone" {
			t.Fatalf("split %v: restarted row %+v", split, p)
		}
	}
	g := newSyncFixture(t)
	g.syncOne(t, "phone", g.listen("resume", 0, 1000, time.Hour, base(0)))
	wantResult(t, g.syncOne(t, "watch", g.finishEvent(EventUnfinish, 30*time.Minute)), statusApplied, "")
	if p := g.progress(t); p.DeviceID != "phone" {
		t.Fatalf("an unfinish of an unfinished book took the row: %+v", p)
	}
	wantResult(t, g.syncOne(t, "phone", g.listen("continue", 1000, 1100, 20*time.Minute, base(1))), statusApplied, "")
}

// A batch sent again after its answer was lost: its stored first span is a
// duplicate, and the device's later base-0 spans chain on the row it wrote, as
// they did the first time, so its move back applies.
func TestSyncReplayChainsOnOwnRow(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	first := f.listen("resume", 0, 3600, 2*time.Hour, base(0))
	wantResult(t, f.syncOne(t, "tablet", first), statusApplied, "") // stored; its answer lost
	a := f.sync(t, f.batch(t, "tablet", first,
		f.listen("moved_back", 600, 615, 50*time.Minute, base(0)),
		f.listen("continue", 615, 1200, 30*time.Minute, base(0))))
	wantResult(t, a.Results[0], statusDuplicate, "")
	wantResult(t, a.Results[1], statusApplied, "")
	wantResult(t, a.Results[2], statusApplied, "")
	if p := f.progress(t); p.Position != 1200 || p.Version != 3 {
		t.Fatalf("row after the replay: %+v", p)
	}
}

// A late backlog of contiguous spans joins into one history row even when
// another device's row on the book is newer.
func TestSyncHistoryJoinsBehindNewerRow(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	f.syncOne(t, "web", f.listen("resume", 9000, 10800, 30*time.Minute, base(0))) // 07:00-07:30
	f.sync(t, f.batch(t, "phone",
		f.listen("resume", 100, 1000, 165*time.Minute, base(0)),     // 05:00-05:15
		f.listen("continue", 1000, 1900, 150*time.Minute, base(0)),  // 05:15-05:30
		f.listen("continue", 1900, 2800, 135*time.Minute, base(0)))) // 05:30-05:45
	h, err := f.c.ListHistory(f.ctx, f.user, f.book, 10)
	if err != nil || len(h) != 2 || h[1].From != 100 || h[1].To != 2800 ||
		h[1].EndedAt != formatSessionTime(f.clock.Add(-135*time.Minute)) {
		t.Fatalf("history: %+v, %v", h, err)
	}
}

// A span synced late opens a session dated when it happened without taking the
// token's live session's place; spans from before a household switch, synced
// after it, continue each other as one session.
func TestSyncSessionsOfLateSpans(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	at := func(h, m, s int) time.Time { return time.Date(2026, 10, 25, h, m, s, 0, time.UTC) }
	save := func(when time.Time, pos float64) {
		t.Helper()
		if err := f.c.RecordHeartbeat(f.ctx, Heartbeat{UserID: f.user, Ref: f.book, TokenID: tokenOf("phone"),
			DeviceName: "phone's phone", Position: pos, Duration: syncBookLen, Speed: 1, At: when}); err != nil {
			t.Fatal(err)
		}
	}
	// The phone's live saves (PUT), 07:45 to 08:00, then a span of its own from
	// 07:00 to 07:30 synced late, then its next save.
	save(at(7, 45, 0), 5000)
	save(at(7, 52, 30), 5450)
	save(at(8, 0, 0), 5900)
	f.syncOne(t, "phone", f.listen("resume", 1000, 2800, 30*time.Minute, nil))
	save(at(8, 0, 15), 5915)
	s, _, err := f.c.ListSessions(f.ctx, SessionFilter{})
	if err != nil || len(s) != 2 || s[0].LastAt != formatSessionTime(at(8, 0, 15)) ||
		math.Abs(s[0].Listened-915) > 0.01 || math.Abs(s[1].Listened-1800) > 0.01 {
		t.Fatalf("sessions: %+v, %v", s, err)
	}

	g := newSyncFixture(t)
	g.clock = at(7, 30, 0)
	if err := g.c.SetHouseholdSharing(g.ctx, g.user, true); err != nil {
		t.Fatal(err)
	}
	g.clock = at(8, 0, 0)
	g.sync(t, g.batch(t, "tablet",
		g.listen("resume", 100, 1000, 105*time.Minute, nil),    // 06:00-06:15
		g.listen("continue", 1000, 1900, 90*time.Minute, nil),  // 06:15-06:30
		g.listen("continue", 1900, 2800, 75*time.Minute, nil))) // 06:30-06:45
	if s, _, err = g.c.ListSessions(g.ctx, SessionFilter{}); err != nil || len(s) != 1 ||
		math.Abs(s[0].Listened-2700) > 0.01 {
		t.Fatalf("pre-switch spans: %+v, %v", s, err)
	}
}

// A PUT from a clock a few minutes fast (inside plausibleUpdatedAt's skew)
// dates its finish change no later than the server's now, so a Sync v2
// unfinish sent just after it applies.
func TestSavePutFinishChangeNotAhead(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	if _, err := f.c.SaveProgress(f.ctx, f.user, Progress{Ref: f.book, Position: syncBookLen, Duration: syncBookLen,
		Finished: true, DeviceID: "old-app", UpdatedAt: f.clock.Add(4 * time.Minute).Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	f.clock = f.clock.Add(time.Minute)
	wantResult(t, f.syncOne(t, "phone", f.finishEvent(EventUnfinish, 0)), statusApplied, "")
	if p := f.progress(t); p.Finished {
		t.Fatalf("still finished: %+v", p)
	}
}

// server#284: an id repeated in one batch whose first copy was rejected is
// checked on its own, so a valid later copy is applied and stored; a copy after
// one that passed is still the duplicate.
func TestSyncRepeatedIDAfterRejectedCopy(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	good := f.listen("resume", 100, 200, 10*time.Minute, nil)
	bad := good
	bad.Kind = "skip" // unknown_kind: rejected
	a := f.sync(t, f.batch(t, "phone", bad, good, good))
	wantResult(t, a.Results[0], statusRejected, reasonUnknownKind)
	wantResult(t, a.Results[1], statusApplied, "")
	wantResult(t, a.Results[2], statusDuplicate, "")
	if n := f.count(t, `SELECT COUNT(*) FROM listening_events WHERE event_id = ?`, good.ID); n != 1 {
		t.Fatalf("%d rows for the id, want the valid copy stored once", n)
	}
	if p := f.progress(t); p == nil || p.Position != 200 {
		t.Fatalf("progress = %+v, want the valid copy applied", p)
	}
	// A batch of rejected copies only: nothing stored.
	lone := f.listen("resume", 300, 400, 5*time.Minute, nil)
	worse := lone
	worse.Kind = "skip"
	a = f.sync(t, f.batch(t, "phone", worse, worse))
	wantResult(t, a.Results[0], statusRejected, reasonUnknownKind)
	wantResult(t, a.Results[1], statusRejected, reasonUnknownKind)
	if n := f.count(t, `SELECT COUNT(*) FROM listening_events WHERE event_id = ?`, lone.ID); n != 0 {
		t.Fatalf("%d rows for a rejected id", n)
	}
}

// server#284: a diverged span that ended before the row it replaces keeps the
// row's updated_at (an old app's PUT dated in between then loses), and the same
// device's later spans in the batch still chain on it rather than going stale
// against that kept time.
func TestSyncDivergedApplyKeepsRowTime(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	// The phone listened to 1:40:00, ten minutes ago.
	wantResult(t, f.syncOne(t, "phone", f.listen("resume", 5000, 6000, 10*time.Minute, base(0))), statusApplied, "")
	rowAt := f.progress(t).UpdatedAt
	// The watch, offline from before, listened further on, ending 40 and 30
	// minutes ago: the first span diverges and is kept, the second chains on it.
	a := f.sync(t, f.batch(t, "watch",
		f.listen("resume", 7000, 8000, 40*time.Minute, base(0)),
		f.listen("continue", 8000, 8600, 30*time.Minute, base(0))))
	if r := a.Results[0]; r.Status != statusDiverged || r.Kept != "event" {
		t.Fatalf("first span: %+v", r)
	}
	wantResult(t, a.Results[1], statusApplied, "")
	p := f.progress(t)
	if p.Position != 8600 || p.DeviceID != "watch" || p.UpdatedAt != rowAt {
		t.Fatalf("row = %v by %s at %s, want 8600 by the watch at the phone's %s", p.Position, p.DeviceID, p.UpdatedAt, rowAt)
	}
	// The phone's old app queued a PUT dated 20 minutes ago (after the watch's
	// span, before the row's time): last-write-wins keeps the row.
	put := Progress{Ref: f.book, Position: 5500, Duration: syncBookLen, DeviceID: "phone",
		UpdatedAt: f.clock.Add(-20 * time.Minute).Format(time.RFC3339)}
	if _, err := f.c.SaveProgress(f.ctx, f.user, put); err != nil {
		t.Fatal(err)
	}
	if p = f.progress(t); p.Position != 8600 {
		t.Fatalf("an older PUT moved the place to %v", p.Position)
	}
}

// server#284: a finish and an unfinish keep that chain: after a diverged span
// kept the row's later time, the same device's restart later in the batch (the
// listener finished, changed their mind and started again) is applied, not
// "older" against the time kept.
func TestSyncFinishKeepsSpanChain(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	wantResult(t, f.syncOne(t, "phone", f.listen("resume", 5000, 6000, 10*time.Minute, base(0))), statusApplied, "")
	a := f.sync(t, f.batch(t, "watch",
		f.listen("resume", 60000, 61200, 40*time.Minute, base(0)),
		f.finishEvent(EventFinish, 39*time.Minute+30*time.Second),
		f.finishEvent(EventUnfinish, 39*time.Minute),
		f.listen("restart", 0, 480, 30*time.Minute, base(0))))
	if r := a.Results[0]; r.Status != statusDiverged || r.Kept != "event" {
		t.Fatalf("first span: %+v", r)
	}
	wantResult(t, a.Results[1], statusApplied, "")
	wantResult(t, a.Results[2], statusApplied, "")
	wantResult(t, a.Results[3], statusApplied, "")
	if p := f.progress(t); p.Position != 480 || p.Finished {
		t.Fatalf("row = %v finished=%v, want the restart's 480, unfinished", p.Position, p.Finished)
	}
}
