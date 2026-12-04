package automatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/bridge"
	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/matchrun"
	"github.com/kodestar/audiosilo-server/internal/meta"
	"github.com/kodestar/audiosilo-server/internal/metadata"
	"github.com/kodestar/audiosilo-server/internal/store/storetest"
	"github.com/kodestar/audiosilo-server/internal/testwait"
)

type matcher struct {
	answer func(meta.MatchQuery) []meta.MatchCandidate
	asked  atomic.Int64
	block  chan struct{}
	fail   atomic.Bool
	mu     sync.Mutex
	failN  map[string]int // title -> how many more of its lookups fail
	titles map[string]int // title -> lookups
}

// failTitle makes the next n lookups of title fail.
func (m *matcher) failTitle(title string, n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failN == nil {
		m.failN = map[string]int{}
	}
	m.failN[title] = n
}

func (m *matcher) askedFor(title string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.titles[title]
}

func (m *matcher) Candidates(ctx context.Context, q meta.MatchQuery) ([]meta.MatchCandidate, error) {
	m.asked.Add(1)
	m.mu.Lock()
	if m.titles == nil {
		m.titles = map[string]int{}
	}
	m.titles[q.Title]++
	failing := m.failN[q.Title] > 0
	if failing {
		m.failN[q.Title]--
	}
	m.mu.Unlock()
	if failing {
		return nil, errors.New("timeout")
	}
	if m.block != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-m.block:
		}
	}
	if m.fail.Load() {
		return nil, errors.New("offline")
	}
	if m.answer != nil {
		return m.answer(q), nil
	}
	return nil, nil
}

type fixture struct {
	cat                *catalog.Catalog
	lib                int64
	m                  matcher
	on, metadata, busy atomic.Bool
	scanChecks         atomic.Int64
	loaded             chan struct{}
	runs               *matchrun.Runner
}

func setup(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{cat: catalog.New(storetest.Open(t), time.Now)}
	lib, err := f.cat.CreateLibrary(t.Context(), catalog.Library{Name: "Books", Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	f.lib = lib.ID
	f.on.Store(true)
	f.metadata.Store(true)
	f.runs = matchrun.New(f.cat, &f.m, nil, f.metadata.Load, slog.Default())
	return f
}

func (f *fixture) runner() *Runner {
	r := New(f.cat, f.runs, Options{On: f.on.Load, Metadata: f.metadata.Load, ScansBusy: func() bool { f.scanChecks.Add(1); return f.busy.Load() }, Region: func() string { return "" }, Loaded: func() <-chan struct{} { return f.loaded }, Log: slog.Default()})
	r.quiet, r.short, r.poll, r.busyRetry = 25*time.Millisecond, 5*time.Millisecond, 5*time.Millisecond, 10*time.Millisecond
	return r
}

func (f *fixture) add(t *testing.T, path string) int64 {
	t.Helper()
	id, err := f.cat.UpsertBook(t.Context(), &catalog.Book{LibraryID: f.lib, RelPath: path, Title: path, IsFolder: true, AddedAt: "2026-12-01"})
	if err != nil {
		t.Fatal(err)
	}
	return id
}
func (f *fixture) state(t *testing.T) catalog.AutoMatchState {
	t.Helper()
	s, err := f.cat.AutoMatchState(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return s
}
func (f *fixture) cursor(t *testing.T) int64 {
	t.Helper()
	s := f.state(t)
	if s.AfterID == nil {
		t.Fatal("missing cursor")
	}
	return *s.AfterID
}
func prime(t *testing.T, f *fixture, on bool) {
	t.Helper()
	if err := Prime(t.Context(), f.cat, on); err != nil {
		t.Fatal(err)
	}
}
func runLoop(t *testing.T, r *Runner) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
}

func TestPrime(t *testing.T) {
	t.Parallel()
	f := setup(t)
	prime(t, f, true)
	if n := f.cursor(t); n != 0 {
		t.Fatalf("fresh cursor %d", n)
	}
	first := f.add(t, "First")
	prime(t, f, true)
	if n := f.cursor(t); n != 0 {
		t.Fatalf("restart skipped %d", n)
	}
	prime(t, f, false)
	if f.state(t).AfterID != nil {
		t.Fatal("switch off kept cursor")
	}
	prime(t, f, true)
	if n := f.cursor(t); n != first {
		t.Fatalf("switch on cursor %d, want %d", n, first)
	}
}

func TestWaitForBooksAndScanner(t *testing.T) {
	t.Parallel()
	f := setup(t)
	prime(t, f, true)
	r := f.runner()
	ctx := t.Context()
	if wait, err := r.batch(ctx, false); err != nil || wait != 0 {
		t.Fatalf("empty: %v %v", wait, err)
	}
	if runs, err := f.cat.ListMatchRuns(ctx); err != nil || len(runs) != 0 {
		t.Fatalf("empty run %+v %v", runs, err)
	}
	f.loaded = make(chan struct{})
	f.busy.Store(true)
	id := f.add(t, "First")
	runLoop(t, r)
	r.Kick()
	// Before the copy is loaded, even the scan gate hasn't been consulted.
	if f.scanChecks.Load() != 0 {
		t.Fatal("passed the mirror gate")
	}
	close(f.loaded)
	testwait.Eventually(t, "scan gate", 5*time.Second, func() bool { return f.scanChecks.Load() > 0 })
	if f.m.asked.Load() != 0 {
		t.Fatal("matched during scan")
	}
	lastKick := time.Now()
	r.Kick()
	// Let the quiet interval start while the scan still owns the gate.
	f.busy.Store(false)
	testwait.Eventually(t, "new book cursor", 5*time.Second, func() bool { return f.cursor(t) == id })
	if time.Since(lastKick) < r.quiet || f.m.asked.Load() != 1 {
		t.Fatal("missed quiet interval or matched twice")
	}
	r.Kick()
	if _, err := r.batch(ctx, false); err != nil {
		t.Fatal(err)
	}
	if f.m.asked.Load() != 1 {
		t.Fatal("retried a none item")
	}
}

func TestMetadataAndSwitchOff(t *testing.T) {
	t.Parallel()
	f := setup(t)
	r := f.runner()
	prime(t, f, true)
	id := f.add(t, "Added offline")
	f.metadata.Store(false)
	if _, err := r.batch(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if f.cursor(t) != 0 || f.m.asked.Load() != 0 {
		t.Fatal("processed a book with metadata off")
	}
	f.metadata.Store(true)
	if _, err := r.batch(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if f.cursor(t) != id || f.m.asked.Load() != 1 {
		t.Fatal("missed the waiting book")
	}
	f.on.Store(false)
	if err := r.SwitchedOff(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.add(t, "Added while off")
	if _, err := r.batch(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if f.state(t).AfterID != nil || f.m.asked.Load() != 1 {
		t.Fatal("processed a book while off")
	}
}

func TestStoppedAndInterrupted(t *testing.T) {
	for _, admin := range []bool{true, false} {
		t.Run(map[bool]string{true: "admin stop", false: "shutdown"}[admin], func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			prime(t, f, true)
			r := f.runner()
			id := f.add(t, "First")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f.m.block = make(chan struct{})
			done := make(chan error, 1)
			go func() { _, err := r.batch(ctx, false); done <- err }()
			testwait.Eventually(t, "lookup", 5*time.Second, func() bool { return f.m.asked.Load() > 0 })
			runs, err := f.cat.ListMatchRuns(t.Context())
			if err != nil || len(runs) != 1 || !runs[0].Auto {
				t.Fatalf("active %+v %v", runs, err)
			}
			if admin {
				if _, err := f.runs.Cancel(t.Context(), runs[0].ID); err != nil {
					t.Fatal(err)
				}
			} else {
				cancel()
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if admin {
				if n := f.cursor(t); n != id {
					t.Fatalf("stop cursor %d", n)
				}
				return
			}
			if n := f.cursor(t); n != 0 {
				t.Fatalf("shutdown cursor %d", n)
			}
			if err := f.cat.InterruptMatchRuns(t.Context()); err != nil {
				t.Fatal(err)
			}
			run, err := f.cat.GetMatchRun(t.Context(), runs[0].ID)
			if err != nil || run.Status != catalog.MatchInterrupted {
				t.Fatalf("restart %+v %v", run, err)
			}
			close(f.m.block)
			if _, err := f.runner().batch(t.Context(), false); err != nil || f.cursor(t) != id {
				t.Fatalf("missed restart work: %v", err)
			}
		})
	}
}

func TestBackoffSurvivesRestart(t *testing.T) {
	t.Parallel()
	f := setup(t)
	prime(t, f, true)
	for i := range 20 {
		f.add(t, fmt.Sprintf("Book %d", i))
	}
	f.m.fail.Store(true)
	wait, err := f.runner().batch(t.Context(), false)
	if err != nil || wait != time.Hour || f.cursor(t) != 0 {
		t.Fatalf("backoff %v %v", wait, err)
	}
	asked := f.m.asked.Load()
	wait, err = f.runner().batch(t.Context(), false)
	if err != nil || wait < 59*time.Minute || f.m.asked.Load() != asked {
		t.Fatalf("restart backoff %v %v", wait, err)
	}
	// Backing off is no batch about to start: the console keeps its manual run.
	// The console says when the hold ends, and why.
	s, err := f.runner().Status(t.Context())
	if err != nil || s.State != "idle" || s.Pending != 20 || s.RetryReason != matchrun.ErrCodeUnavailable ||
		!s.RetryAt.Equal(f.state(t).RetryAfter) || time.Until(s.RetryAt) < 59*time.Minute {
		t.Fatalf("status while backing off %+v %v", s, err)
	}
	// A hold that has run out is no longer reported.
	if err := f.cat.UpdateAutoMatch(t.Context(), func(s *catalog.AutoMatchState) { s.RetryAfter = time.Now().Add(-time.Minute) }); err != nil {
		t.Fatal(err)
	}
	if s, err := f.runner().Status(t.Context()); err != nil || !s.RetryAt.IsZero() || s.RetryReason != "" || s.State != "waiting" {
		t.Fatalf("status after the hold %+v %v", s, err)
	}
	// The hour Run waits after a batch that erred (in memory only) is a hold too.
	r := f.runner()
	r.erredUntil.Store(time.Now().Add(time.Hour).UnixNano())
	if s, err := r.Status(t.Context()); err != nil || s.State != "idle" || s.RetryReason != matchrun.ErrCodeInternal ||
		time.Until(s.RetryAt) < 59*time.Minute {
		t.Fatalf("status after a batch that erred %+v %v", s, err)
	}
}

func TestMirrorWaitIsBounded(t *testing.T) {
	t.Parallel()
	f := setup(t)
	prime(t, f, true)
	f.loaded = make(chan struct{}) // a local copy that never loads
	id := f.add(t, "Book")
	r := f.runner()
	r.readyWait = 10 * time.Millisecond
	runLoop(t, r)
	testwait.Eventually(t, "batch without the copy", 5*time.Second, func() bool { return f.cursor(t) == id })
}

func TestBusyRunnerRetried(t *testing.T) {
	t.Parallel()
	f := setup(t)
	prime(t, f, true)
	id := f.add(t, "Book")
	f.m.block = make(chan struct{})
	manual, err := f.runs.Start(t.Context(), t.Context(), matchrun.StartOptions{Mode: catalog.MatchModeMatch})
	if err != nil {
		t.Fatal(err)
	}
	r := f.runner()
	if _, err := r.batch(t.Context(), false); !errors.Is(err, matchrun.ErrBusy) {
		t.Fatalf("busy %v", err)
	}
	runLoop(t, r)
	testwait.Eventually(t, "automatic scan check", 5*time.Second, func() bool { return f.scanChecks.Load() > 1 })
	if _, err := f.runs.Cancel(t.Context(), manual.ID); err != nil {
		t.Fatal(err)
	}
	close(f.m.block)
	testwait.Eventually(t, "automatic retry", 5*time.Second, func() bool { return f.cursor(t) == id })
}

func TestRefreshQueueSurvivesRestart(t *testing.T) {
	t.Parallel()
	f := setup(t)
	prime(t, f, true)
	f.add(t, "New")
	f.add(t, "Fetched")
	job := bridge.Job{ID: 42, Kind: bridge.KindLibrivoxFetch, State: bridge.StateDone, LibraryID: &f.lib,
		Params: json.RawMessage(fmt.Sprintf(`{"library_id":%d,"work_id":"the-raven","recording_id":"reader","librivox_id":397}`, f.lib)),
		Result: json.RawMessage(fmt.Sprintf(`{"library_id":%d,"path":"Fetched","librivox_id":397,"files":1,"bytes":100,"adopted":false}`, f.lib))}
	if err := f.cat.FoldLibrivoxFetch(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	prime(t, f, false)
	f.on.Store(false)
	if n := len(f.state(t).Refresh); n != 1 {
		t.Fatalf("lost queue: %d", n)
	}
	runLoop(t, f.runner())
	testwait.Eventually(t, "durable refresh", 5*time.Second, func() bool { return len(f.state(t).Refresh) == 0 })
	runs, err := f.cat.ListMatchRuns(t.Context())
	if err != nil || len(runs) != 1 || runs[0].Mode != catalog.MatchModeRefresh || runs[0].Total != 1 {
		t.Fatalf("refresh %+v %v", runs, err)
	}
}

func TestSingleBookOutageRetries(t *testing.T) {
	t.Parallel()
	f := setup(t)
	prime(t, f, true)
	f.add(t, "Only book")
	f.m.fail.Store(true)
	wait, err := f.runner().batch(t.Context(), false)
	if err != nil || wait != time.Hour || f.cursor(t) != 0 {
		t.Fatalf("one-book outage: wait %v, err %v", wait, err)
	}
}

func TestIdentifierRemovedAfterBatch(t *testing.T) {
	t.Parallel()
	f := setup(t)
	prime(t, f, true)
	id := f.add(t, "Identified")
	if err := f.cat.EditBook(t.Context(), f.lib, "Identified", catalog.BookEdit{Set: map[string]string{"asin": "B0OTHER001"}}); err != nil {
		t.Fatal(err)
	}
	r := f.runner()
	if _, err := r.batch(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if f.m.asked.Load() != 1 || f.cursor(t) != id {
		t.Fatal("missing identifier lookup or checkpoint")
	}
	if err := f.cat.EditBook(t.Context(), f.lib, "Identified", catalog.BookEdit{Revert: []string{"asin"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.batch(t.Context(), false); err != nil || f.m.asked.Load() != 1 {
		t.Fatalf("an old book was matched: %v", err)
	}
}

func TestIdentifiedArrivals(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := t.Context()
	const asin = "B0KNOWN001"
	const isbn = "9780553418026"
	add := func(path, own, tag, absISBN string, duration float64) int64 {
		t.Helper()
		b := catalog.Book{LibraryID: f.lib, RelPath: path, IsFolder: true, Title: "From file", Author: "Tag author",
			Narrator: "Tag narrator", Duration: duration, ASIN: own, TagASIN: tag}
		if absISBN != "" {
			b.ABS = catalog.ABSReading{Sig: "10:1", File: &metadata.ABSFile{ISBN: absISBN}}
		}
		id, err := f.cat.UpsertBook(ctx, &b)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	r := f.runner()
	batch := func(r *Runner) {
		t.Helper()
		if wait, err := r.batch(ctx, false); err != nil || wait != 0 {
			t.Fatalf("batch: %v, %v", wait, err)
		}
	}
	f.on.Store(false)
	add("Before marker", asin, "", "", 600)
	batch(r)
	if f.m.asked.Load() != 0 {
		t.Fatal("looked up a book while off")
	}
	prime(t, f, true)
	f.on.Store(true)
	add("Own", asin, "", "", 600)
	add("ABS", "", "B0OTHER001", isbn, 600)
	add("Unknown", "B0UNKNOWN1", "", "", 600)
	add("Length differs", asin, "", "", 6000)
	// A file tag's ASIN is only a hint: the match run asks it beside the title.
	add("Tag only", "", asin, "", 600)
	last := f.add(t, "Unidentified")
	if err := f.cat.EditBook(ctx, f.lib, "ABS", catalog.BookEdit{Set: map[string]string{"author": "My author", "narrator": "Tag narrator"}}); err != nil {
		t.Fatal(err)
	}
	f.m.answer = func(q meta.MatchQuery) []meta.MatchCandidate {
		switch {
		case q.Title == "Unidentified":
			return nil
		case q.Title == "From file" && q.BookASIN == asin && q.ASIN == "":
			return nil
		case q.Title != "" || q.Path != "" || q.BookASIN != "" || q.BookISBN != "" || q.WorkID != "":
			t.Errorf("expected identifier-only lookup: %+v", q)
		case q.ASIN == "B0UNKNOWN1":
			return nil
		case q.ASIN == asin || q.ISBN == isbn && q.ASIN == "":
			return []meta.MatchCandidate{{WorkID: "known", Title: "Community title", Authors: []meta.MetaPersonRef{{Name: "Community author"}}, RecordingID: "reader",
				Recordings: []meta.MatchRecording{{ID: "reader", RuntimeMin: 10, Narrators: []meta.MetaPersonRef{{Name: "Community narrator"}}, ASINs: []string{"B0OTHER002"}}}}}
		default:
			t.Errorf("unexpected identifier lookup: %+v", q)
		}
		return nil
	}
	batch(r)
	// A restart between the two run modes must retain just the identified arrivals.
	r = f.runner()
	if s, err := r.Status(ctx); err != nil || s.Pending != 4 || s.State != "waiting" {
		t.Fatalf("pending refresh %+v, %v", s, err)
	}
	batch(r)
	batch(r)
	if f.m.asked.Load() != 6 || f.cursor(t) != last {
		t.Fatalf("lookups %d, cursor %d, want 6 and %d", f.m.asked.Load(), f.cursor(t), last)
	}
	runs, err := f.cat.ListMatchRuns(ctx)
	if err != nil || len(runs) != 2 || !runs[0].Auto || runs[0].Mode != catalog.MatchModeRefresh ||
		runs[0].Counts.Applied != 2 || runs[0].Counts.Review != 1 || runs[0].Counts.None != 1 {
		t.Fatalf("runs %+v, %v", runs, err)
	}
	for _, path := range []string{"Own", "ABS", "Unknown", "Length differs", "Before marker", "Tag only"} {
		st, err := f.cat.BookMatchState(ctx, f.lib, path)
		if err != nil {
			t.Fatal(err)
		}
		if path == "Own" || path == "ABS" {
			m, err := f.cat.BookMatchAt(ctx, f.lib, path)
			if err != nil || m == nil || m.How != catalog.MatchHowAuto || m.MatchedAt == "" || m.WorkID != "known" || m.RecordingID != "reader" ||
				st.Title != "Community title" || st.Fields["title"].Source != catalog.SourceCommunity {
				t.Fatalf("%s: match %+v state %+v, %v", path, m, st, err)
			}
			if path == "Own" && (st.Fields["asin"].Value != asin || st.Fields["narrator"].Value != "Community narrator" || st.Author != "Community author") {
				t.Fatalf("own ASIN refresh %+v", st.Fields)
			}
			if path == "ABS" && (st.Fields["isbn"].Source != catalog.SourceABS || st.Fields["asin"].Value != "" || st.Author != "My author" || st.Fields["narrator"].Source != catalog.SourceEdited || st.Fields["narrator"].Value != "Tag narrator") {
				t.Fatalf("ABS refresh %+v", st.Fields)
			}
		} else if st.Title != "From file" || st.Author != "Tag author" || st.Fields["narrator"].Value != "Tag narrator" || st.Anchor.WorkID != "" {
			t.Fatalf("%s changed: %+v", path, st)
		}
	}
}

func TestSwitchOffDuringIdentifierRefresh(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := t.Context()
	prime(t, f, true)
	id, err := f.cat.UpsertBook(ctx, &catalog.Book{LibraryID: f.lib, RelPath: "Tagged", Title: "From tags", ISBN: "9780553418026"})
	if err != nil {
		t.Fatal(err)
	}
	f.m.answer = func(meta.MatchQuery) []meta.MatchCandidate {
		return []meta.MatchCandidate{{WorkID: "known", Title: "Community title"}}
	}
	f.m.block = make(chan struct{})
	r := f.runner()
	done := make(chan error, 1)
	go func() { _, err := r.batch(ctx, false); done <- err }()
	testwait.Eventually(t, "identifier lookup", 5*time.Second, func() bool { return f.m.asked.Load() > 0 })
	f.on.Store(false)
	if err := r.SwitchedOff(ctx); err != nil {
		t.Fatal(err)
	}
	// Switching on again before the lookup returns starts a new window.
	prime(t, f, true)
	f.on.Store(true)
	close(f.m.block)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := r.batch(ctx, false); err != nil {
		t.Fatal(err)
	}
	st, err := f.cat.BookMatchState(ctx, f.lib, "Tagged")
	if err != nil || st.Title != "From tags" || st.Anchor.WorkID != "" || f.cursor(t) != id || f.m.asked.Load() != 1 {
		t.Fatalf("after switch: state %+v, lookups %d, err %v", st, f.m.asked.Load(), err)
	}
}

func TestSwitchOffDropsPendingIdentifierRefresh(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := t.Context()
	prime(t, f, true)
	f.add(t, "Unidentified")
	if _, err := f.cat.UpsertBook(ctx, &catalog.Book{LibraryID: f.lib, RelPath: "Identified", ASIN: "B0KNOWN001"}); err != nil {
		t.Fatal(err)
	}
	r := f.runner()
	if _, err := r.batch(ctx, false); err != nil || len(f.state(t).Identified) != 1 {
		t.Fatalf("missing pending refresh: %v", err)
	}
	f.on.Store(false)
	if err := r.SwitchedOff(ctx); err != nil {
		t.Fatal(err)
	}
	prime(t, f, true)
	f.on.Store(true)
	if _, err := r.batch(ctx, false); err != nil || len(f.state(t).Identified) != 0 || f.m.asked.Load() != 1 {
		t.Fatalf("old refresh after re-enabling: %v, lookups %d", err, f.m.asked.Load())
	}
}

func failedTries(s catalog.AutoMatchState) map[int64]int {
	out := map[int64]int{}
	for _, f := range s.Failed {
		out[f.ID] = f.Tries
	}
	return out
}

// A book whose lookup failed without an outage is passed by the cursor but
// asked again by later runs, retryLimit times at most, a lone one too (which
// reads as an outage), across restarts.
func TestFailedLookupRetried(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := t.Context()
	prime(t, f, true)
	f.add(t, "Good")
	bad := f.add(t, "Bad")
	flaky := f.add(t, "Flaky")
	last := f.add(t, "Good 2")
	f.m.failTitle("Bad", 100)
	f.m.failTitle("Flaky", 1)
	batch := func() time.Duration {
		t.Helper()
		r := f.runner() // a restart each time: the list is durable
		r.retryDelay = 0
		wait, err := r.batch(ctx, false)
		if err != nil {
			t.Fatal(err)
		}
		return wait
	}
	if wait := batch(); wait != 0 || f.cursor(t) != last {
		t.Fatalf("first batch: wait %v, cursor %d", wait, f.cursor(t))
	}
	if got := failedTries(f.state(t)); len(got) != 2 || got[bad] != 1 || got[flaky] != 1 {
		t.Fatalf("failed after first batch %+v", got)
	}
	if s, err := f.runner().Status(ctx); err != nil || s.State != "idle" || s.Pending != 0 {
		t.Fatalf("status %+v %v", s, err)
	}
	// Flaky answers this time and leaves the list; Bad fails again.
	batch()
	if got := failedTries(f.state(t)); len(got) != 1 || got[bad] != 2 || f.m.askedFor("Flaky") != 2 {
		t.Fatalf("second batch %+v, Flaky asked %d", got, f.m.askedFor("Flaky"))
	}
	// Bad alone reads as an outage, yet only uses a try: no new book is
	// held back for the hour.
	for tries := 3; tries <= retryLimit+1; tries++ {
		if wait := batch(); wait != 0 || !f.state(t).RetryAfter.IsZero() {
			t.Fatalf("lone retry wait %v, retry after %v", wait, f.state(t).RetryAfter)
		}
		if got := failedTries(f.state(t)); tries <= retryLimit && got[bad] != tries || tries > retryLimit && len(got) != 0 {
			t.Fatalf("try %d: %+v", tries, got)
		}
	}
	batch()
	if n := f.m.askedFor("Bad"); n != retryLimit+1 {
		t.Fatalf("Bad asked %d times, want %d", n, retryLimit+1)
	}
	if f.cursor(t) != last {
		t.Fatalf("cursor moved to %d", f.cursor(t))
	}
}

// The runner wakes itself for a failed lookup once it is due, with no book change.
func TestFailedLookupWakes(t *testing.T) {
	t.Parallel()
	f := setup(t)
	prime(t, f, true)
	f.add(t, "Good")
	f.add(t, "Bad")
	f.m.failTitle("Bad", 1)
	r := f.runner()
	r.retryDelay = 20 * time.Millisecond
	runLoop(t, r)
	testwait.Eventually(t, "retried lookup", 5*time.Second, func() bool { return f.m.askedFor("Bad") == 2 })
	testwait.Eventually(t, "list emptied", 5*time.Second, func() bool { return len(f.state(t).Failed) == 0 })
	if f.m.askedFor("Good") != 1 {
		t.Fatalf("Good asked %d times", f.m.askedFor("Good"))
	}
}

// After an admin's Stop nothing starts, the identified half's refresh neither,
// until the next book change.
func TestStopHoldsUntilBookChange(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := t.Context()
	prime(t, f, true)
	f.add(t, "Unidentified")
	if _, err := f.cat.UpsertBook(ctx, &catalog.Book{LibraryID: f.lib, RelPath: "Identified", Title: "Identified", ASIN: "B0KNOWN001"}); err != nil {
		t.Fatal(err)
	}
	f.m.block = make(chan struct{})
	r := f.runner()
	runLoop(t, r)
	testwait.Eventually(t, "lookup", 5*time.Second, func() bool { return f.m.asked.Load() > 0 })
	runs, err := f.cat.ListMatchRuns(ctx)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs %+v %v", runs, err)
	}
	if _, err := f.runs.Cancel(ctx, runs[0].ID); err != nil {
		t.Fatal(err)
	}
	close(f.m.block)
	testwait.Eventually(t, "stop checkpoint", 5*time.Second, func() bool { return len(f.state(t).Identified) == 1 })
	// Many short and quiet settles long: nothing started.
	time.Sleep(20 * r.quiet)
	if runs, err := f.cat.ListMatchRuns(ctx); err != nil || len(runs) != 1 {
		t.Fatalf("a run started after Stop: %+v %v", runs, err)
	}
	if s, err := r.Status(ctx); err != nil || s.State != "idle" {
		t.Fatalf("status after Stop %+v %v", s, err)
	}
	r.Kick()
	testwait.Eventually(t, "refresh after a book change", 5*time.Second, func() bool {
		runs, err := f.cat.ListMatchRuns(ctx)
		return err == nil && len(runs) == 2 && runs[0].Mode == catalog.MatchModeRefresh
	})
}

// An outage over a batch with new books uses no retried book's try: only a
// batch of retried books alone counts its failures.
func TestOutageWithNewBooksKeepsTries(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := t.Context()
	prime(t, f, true)
	f.add(t, "Good")
	bad := f.add(t, "Bad")
	f.m.failTitle("Bad", 1)
	r := f.runner()
	r.retryDelay = 0
	if _, err := r.batch(ctx, false); err != nil {
		t.Fatal(err)
	}
	cursor := f.cursor(t)
	f.add(t, "New")
	f.m.fail.Store(true)
	if wait, err := r.batch(ctx, false); err != nil || wait != time.Hour {
		t.Fatalf("outage: wait %v, %v", wait, err)
	}
	if got := failedTries(f.state(t)); len(got) != 1 || got[bad] != 1 || f.cursor(t) != cursor {
		t.Fatalf("after an outage with a new book %+v, cursor %d", got, f.cursor(t))
	}
}

// The identified half of a mixed batch whose refresh always fails uses its
// tries as a retried book does, then is left to Health: it neither backs every
// new book off for the hour nor comes back for good.
func TestIdentifiedRefreshFailureBounded(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := t.Context()
	prime(t, f, true)
	f.add(t, "Plain")
	bad, err := f.cat.UpsertBook(ctx, &catalog.Book{LibraryID: f.lib, RelPath: "Bad", Title: "Bad", ASIN: "B0BROKEN01", IsFolder: true})
	if err != nil {
		t.Fatal(err)
	}
	f.m.failTitle("", 100) // the identifier lookups carry no title
	batch := func() time.Duration {
		t.Helper()
		r := f.runner()
		r.retryDelay = 0
		wait, err := r.batch(ctx, false)
		if err != nil {
			t.Fatal(err)
		}
		return wait
	}
	if batch(); len(f.state(t).Identified) != 1 {
		t.Fatalf("mixed batch %+v", f.state(t))
	}
	for tries := 1; tries <= retryLimit+1; tries++ {
		if wait := batch(); wait != 0 || !f.state(t).RetryAfter.IsZero() || len(f.state(t).Identified) != 0 {
			t.Fatalf("try %d: wait %v, state %+v", tries, wait, f.state(t))
		}
		if got := failedTries(f.state(t)); tries <= retryLimit && got[bad] != tries || tries > retryLimit && len(got) != 0 {
			t.Fatalf("try %d: %+v", tries, got)
		}
	}
	asked := f.m.askedFor("")
	batch()
	if f.m.askedFor("") != asked {
		t.Fatal("asked again after the last try")
	}
}

// Several retried books failing together is an outage: they use a try and the
// batch backs off the hour, so the books the run never reached wait too.
func TestRetriedOutageBacksOff(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx := t.Context()
	prime(t, f, true)
	f.add(t, "Good")
	a := f.add(t, "A")
	b := f.add(t, "B")
	f.m.failTitle("A", 1)
	f.m.failTitle("B", 1)
	r := f.runner()
	r.retryDelay = 0
	if _, err := r.batch(ctx, false); err != nil {
		t.Fatal(err)
	}
	f.m.fail.Store(true)
	if wait, err := r.batch(ctx, false); err != nil || wait != time.Hour || f.state(t).RetryAfter.IsZero() {
		t.Fatalf("retried outage: wait %v, %v", wait, err)
	}
	if got := failedTries(f.state(t)); len(got) != 2 || got[a] != 2 || got[b] != 2 {
		t.Fatalf("tries %+v", got)
	}
}
