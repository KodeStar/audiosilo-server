package automatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/bridge"
	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/matchrun"
	"github.com/kodestar/audiosilo-server/internal/meta"
	"github.com/kodestar/audiosilo-server/internal/store/storetest"
	"github.com/kodestar/audiosilo-server/internal/testwait"
)

type matcher struct {
	asked atomic.Int64
	block chan struct{}
	fail  atomic.Bool
}

func (m *matcher) Candidates(ctx context.Context, _ meta.MatchQuery) ([]meta.MatchCandidate, error) {
	m.asked.Add(1)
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
	if f.m.asked.Load() != 0 || f.cursor(t) != id {
		t.Fatal("identified book was processed or left new")
	}
	if err := f.cat.EditBook(t.Context(), f.lib, "Identified", catalog.BookEdit{Revert: []string{"asin"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.batch(t.Context(), false); err != nil || f.m.asked.Load() != 0 {
		t.Fatalf("an old book was matched: %v", err)
	}
}
