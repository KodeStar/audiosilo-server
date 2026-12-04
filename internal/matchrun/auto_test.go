package matchrun

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/meta"
	"github.com/kodestar/audiosilo-server/internal/testwait"
)

func (e *env) startAuto(t *testing.T, mode string, on func() bool) (*catalog.MatchRun, <-chan AutoResult) {
	t.Helper()
	ctx := t.Context()
	var books []catalog.Book
	var err error
	if mode == catalog.MatchModeRefresh {
		books, err = e.cat.MatchedBooks(ctx, 0)
	} else {
		books, err = e.cat.UnmatchedBooks(ctx, 0)
	}
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan AutoResult, 1)
	run, err := e.runner.StartAuto(ctx, AutoOptions{Mode: mode, Region: "uk", Scope: ScopeOverwrite, Books: books, Enabled: on, Done: func(res AutoResult) { done <- res }})
	if err != nil {
		t.Fatal(err)
	}
	return run, done
}

func TestStartAutoAppliesConfidentOnly(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	for _, name := range []string{"Locked", "Held", "Nothing", "Hand"} {
		e.book(t, name, name, "", no)
	}
	for _, name := range []string{"Locked", "Hand"} {
		e.matcher.byTitle[name] = []meta.MatchCandidate{cand("the-martian", 98, "https://c/cover.jpg")}
	}
	e.matcher.byTitle["Held"] = []meta.MatchCandidate{cand("the-martian", 78, "")}
	if err := e.cat.EditBook(ctx, e.lib, "Locked", catalog.BookEdit{Set: map[string]string{"author": "My author"}}); err != nil {
		t.Fatal(err)
	}
	e.runner.beforeEdit = func(it *catalog.MatchRunItem) {
		if it.Path == "Hand" {
			err := e.cat.EditBook(ctx, e.lib, it.Path, catalog.BookEdit{Source: catalog.SourceCommunity, Match: &catalog.MatchAnchor{WorkID: "my-book", How: catalog.MatchHowAccepted}, Set: map[string]string{"title": "My match"}})
			if err != nil {
				t.Error(err)
			}
		}
	}
	run, ch := e.startAuto(t, catalog.MatchModeMatch, e.enabled.Load)
	res := <-ch
	if res.Status != catalog.MatchReady || res.Done != 4 || res.Applied != 1 || res.Held != 1 {
		t.Fatalf("result %+v", res)
	}
	for _, it := range e.items(t, run, "") {
		switch it.Path {
		case "Hand":
			if it.Detail != "matched_since" || it.Applied != catalog.ItemSkipped || it.Book.Title != "My match" {
				t.Fatalf("hand %+v", it)
			}
		case "Locked":
			if it.Applied != catalog.ItemApplied || it.Book.Title != "The Martian" || it.Book.Author != "My author" {
				t.Fatalf("locked %+v", it)
			}
		case "Held", "Nothing":
			if it.Applied != "" || it.Book.Title != it.Path || it.Book.ASIN != "" {
				t.Fatalf("unexpected edit %+v", it)
			}
		}
	}
	held := e.items(t, run, catalog.OutcomeReview)
	if len(held) != 1 {
		t.Fatalf("held %+v", held)
	}
	if _, err := e.runner.Apply(ctx, ctx, run.ID, ApplyOptions{Scope: ScopeOverwrite, Include: []int64{held[0].ID}, UserID: e.admin}); err != nil {
		t.Fatal(err)
	}
	e.runner.Wait()
	if f := e.field(t, "Held", "title"); f.Value != "The Martian" || f.EditedBy != "admin" {
		t.Fatalf("reviewed field %+v", f)
	}
	events, _, err := e.cat.ListAudit(ctx, catalog.AuditFilter{Area: "book"})
	if err != nil || len(events) != 1 || events[0].Details["applied"] != float64(1) || events[0].Details["held"] != float64(1) {
		t.Fatalf("automatic audit after manual review: %+v %v", events, err)
	}
}

func TestStartAutoStopsWhileWaiting(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.book(t, "Book", "Book", "", nil)
	e.matcher.block = make(chan struct{})
	asked := make(chan struct{})
	e.matcher.before = func(meta.MatchQuery) { close(asked) }
	var on atomic.Bool
	on.Store(true)
	_, ch := e.startAuto(t, catalog.MatchModeMatch, on.Load)
	<-asked
	if _, err := e.runner.Start(t.Context(), t.Context(), StartOptions{Mode: catalog.MatchModeMatch}); !errors.Is(err, ErrBusy) {
		t.Fatalf("manual start %v", err)
	}
	on.Store(false)
	select {
	case res := <-ch:
		if !res.Disabled || res.Status != catalog.MatchCancelled || res.Applied != 0 {
			t.Fatalf("stopped %+v", res)
		}
	case <-time.After(testwait.Scaled(10 * time.Second)):
		t.Fatal("in-flight lookup still working")
	}
}

func TestStartAutoRefresh(t *testing.T) {
	for _, different := range []bool{false, true} {
		t.Run(map[bool]string{true: "length differs", false: "same edition"}[different], func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			ctx := context.Background()
			e.book(t, "Raven", "the_raven", "B0OTHER001", nil)
			if err := e.cat.EditBook(ctx, e.lib, "Raven", catalog.BookEdit{Source: catalog.SourceCommunity, Match: &catalog.MatchAnchor{WorkID: "the-raven", RecordingID: "bray", How: catalog.MatchHowAccepted}}); err != nil {
				t.Fatal(err)
			}
			answer := workAnswer("the-raven", "bray")
			answer.Title = "The Raven"
			answer.Authors = []meta.MetaPersonRef{{Name: "Edgar Allan Poe"}}
			answer.Recordings[0].Narrators = []meta.MetaPersonRef{{Name: "Chris Goringe"}}
			if different {
				answer.Recordings[0].RuntimeMin = 2
			}
			e.matcher.byWork["the-raven"] = []meta.MatchCandidate{answer}
			run, ch := e.startAuto(t, catalog.MatchModeRefresh, e.enabled.Load)
			res := <-ch
			st, err := e.cat.BookMatchState(ctx, e.lib, "Raven")
			if err != nil {
				t.Fatal(err)
			}
			if len(e.matcher.queries) != 1 || e.matcher.queries[0].RecordingID != "bray" || st.Anchor.How != catalog.MatchHowAccepted || st.Fields["asin"].Value != "B0OTHER001" {
				t.Fatalf("identity %+v queries %+v", st, e.matcher.queries)
			}
			if different {
				held := e.items(t, run, catalog.OutcomeReview)
				if res.Held != 1 || res.Applied != 0 || st.Title != "the_raven" || len(held) != 1 || held[0].Detail != DetailLengthDiffers {
					t.Fatalf("held %+v, result %+v", held, res)
				}
			} else if res.Status != catalog.MatchApplied || res.Applied != 1 || st.Title != "The Raven" || st.Author != "Edgar Allan Poe" || st.Fields["narrator"].Value != "Chris Goringe" {
				t.Fatalf("refresh %+v %+v", res, st)
			}
			if different {
				return
			}
			// Queued again, up to date: nothing recorded, never "the community
			// doesn't know its ASIN", which it was never asked.
			again, ch := e.startAuto(t, catalog.MatchModeRefresh, e.enabled.Load)
			<-ch
			if none := e.items(t, again, catalog.OutcomeNone); len(none) != 0 {
				t.Fatalf("up-to-date refresh recorded %+v", none)
			}
		})
	}
}

func TestAutoRefreshMissingRecording(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.book(t, "Fetched", "original tags", "", nil)
	if err := e.cat.EditBook(t.Context(), e.lib, "Fetched", catalog.BookEdit{Source: catalog.SourceCommunity, Match: &catalog.MatchAnchor{WorkID: "the-martian", RecordingID: "removed-reader", How: catalog.MatchHowAccepted}}); err != nil {
		t.Fatal(err)
	}
	e.book(t, "Identified", "tag title", "B0KNOWN001", nil)
	e.matcher.byWork["the-martian"] = []meta.MatchCandidate{workAnswer("the-martian", "bray")}
	e.matcher.byASIN["B0KNOWN001"] = []meta.MatchCandidate{workAnswer("the-martian", "removed-reader")}
	_, done := e.startAuto(t, catalog.MatchModeRefresh, e.enabled.Load)
	res := <-done
	if res.Applied != 0 || res.Done != 2 || e.field(t, "Fetched", "title").Value != "original tags" || e.field(t, "Identified", "title").Value != "tag title" {
		t.Fatalf("another reader was applied: %+v", res)
	}
}

func TestStopAutoApply(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.book(t, "First", "First", "", no)
	e.matcher.byTitle["First"] = []meta.MatchCandidate{cand("the-martian", 98, "https://c/cover.jpg")}
	saving := make(chan struct{})
	e.runner.saveCover = func(ctx context.Context, _ int64, _, _ string, _ int64, _ catalog.CoverExpect) error {
		close(saving)
		<-ctx.Done()
		return ctx.Err()
	}
	run, done := e.startAuto(t, catalog.MatchModeMatch, e.enabled.Load)
	<-saving
	if _, err := e.runner.Start(t.Context(), t.Context(), StartOptions{Mode: catalog.MatchModeMatch}); !errors.Is(err, ErrBusy) {
		t.Fatalf("manual start during apply: %v", err)
	}
	if _, err := e.runner.Cancel(t.Context(), run.ID); err != nil {
		t.Fatal(err)
	}
	result := <-done
	if !result.Stopped || result.Status != catalog.MatchReady {
		t.Fatalf("stopped apply: %+v", result)
	}
}

// The identifier and the absence of a hand match must still hold in the
// transaction that records the arrival's first automatic match.
func TestIdentifiedArrivalEditRace(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	const asin = "B0KNOWN001"
	for _, path := range []string{"New identifier", "Hand match", "Edited title"} {
		e.book(t, path, "Original title", asin, nil)
	}
	e.book(t, "Already current", "From tags", asin, nil)
	e.matcher.byASIN[asin] = []meta.MatchCandidate{{WorkID: "the-martian", Title: "From tags", Authors: []meta.MetaPersonRef{{Name: "Andy Weir"}}}}
	e.runner.beforeEdit = func(it *catalog.MatchRunItem) {
		var edit catalog.BookEdit
		switch it.Path {
		case "New identifier":
			edit.Set = map[string]string{"asin": "B0OTHER001"}
		case "Hand match":
			edit.Source = catalog.SourceCommunity
			edit.Match = &catalog.MatchAnchor{WorkID: "another-work", How: catalog.MatchHowAccepted}
		case "Edited title":
			edit.Set = map[string]string{"title": "My title"}
		default:
			return
		}
		if err := e.cat.EditBook(ctx, e.lib, it.Path, edit); err != nil {
			t.Error(err)
		}
	}
	run, done := e.startAuto(t, catalog.MatchModeRefresh, e.enabled.Load)
	if result := <-done; result.Applied != 2 || result.Done != 4 {
		t.Fatalf("result %+v", result)
	}
	for _, it := range e.items(t, run, "") {
		st, err := e.cat.BookMatchState(ctx, e.lib, it.Path)
		if err != nil {
			t.Fatal(err)
		}
		switch it.Path {
		case "New identifier":
			if st.Fields["asin"].Value != "B0OTHER001" || st.Anchor.WorkID != "" || it.Detail != "matched_since" {
				t.Fatalf("new identifier %+v, item %+v", st, it)
			}
		case "Hand match":
			if st.Anchor.How != catalog.MatchHowAccepted || st.Anchor.WorkID != "another-work" || it.Detail != "matched_since" {
				t.Fatalf("hand match %+v, item %+v", st.Anchor, it)
			}
		case "Edited title":
			if st.Title != "My title" || st.Fields["title"].Source != catalog.SourceEdited || st.Anchor.How != catalog.MatchHowAuto {
				t.Fatalf("late edit %+v", st)
			}
		case "Already current":
			if st.Anchor.How != catalog.MatchHowAuto || st.Fields["title"].Source == catalog.SourceCommunity {
				t.Fatalf("anchor-only refresh %+v", st)
			}
		}
	}
}

func TestArrivalRefreshResumesCover(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	const asin = "B0KNOWN001"
	e.book(t, "Tagged", "From tags", asin, no)
	e.matcher.byASIN[asin] = []meta.MatchCandidate{cand("the-martian", 100, "https://c/cover.jpg")}
	save := e.runner.saveCover
	saving := make(chan struct{})
	e.runner.saveCover = func(ctx context.Context, _ int64, _, _ string, _ int64, _ catalog.CoverExpect) error {
		close(saving)
		<-ctx.Done()
		return ctx.Err()
	}
	run, done := e.startAuto(t, catalog.MatchModeRefresh, e.enabled.Load)
	<-saving
	if _, err := e.runner.Cancel(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	<-done
	item := e.items(t, run, catalog.OutcomeAuto)[0]
	if item.Detail != DetailCoverPending || !item.Changes[ScopeOverwrite].Cover || item.Changes[ScopeOverwrite].Match {
		t.Fatalf("resume should only take the cover: %+v", item)
	}
	e.runner.saveCover = save
	if _, err := e.runner.Apply(ctx, ctx, run.ID, ApplyOptions{Scope: ScopeOverwrite, UserID: e.admin}); err != nil {
		t.Fatal(err)
	}
	e.runner.Wait()
	if e.covers.Load() != 1 || e.provenance(t, "Tagged").runID != run.ID {
		t.Fatal("cover or automatic match missing after resuming")
	}
}

// An automatic run a restart settled ready before its own apply (every book
// recorded, none applied) gives its books up to the next automatic run over
// them: a book is never left to apply in two runs. Its item for a book the new
// run does not take, and an admin run's, stay to apply.
func TestStartAutoRetakesReadyAutoRun(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	e.book(t, "Martian", "The Martian", "", no)
	e.book(t, "Kept", "Kept", "", no)
	e.matcher.byTitle["The Martian"] = []meta.MatchCandidate{cand("the-martian", 98, "")}
	item := func(path string) *catalog.MatchRunItem {
		return &catalog.MatchRunItem{LibraryID: e.lib, Path: path, Outcome: catalog.OutcomeAuto, Score: 98,
			Proposal: catalog.MatchProposal{WorkID: "the-martian", Values: map[string]string{"title": "The Martian"}}}
	}
	// The killed worker's run, and an admin's run left ready.
	old, err := e.cat.StartMatchRun(ctx, catalog.MatchRun{Mode: catalog.MatchModeMatch, Auto: true, Total: 2})
	if err != nil {
		t.Fatal(err)
	}
	admin, err := e.cat.StartMatchRun(ctx, catalog.MatchRun{Mode: catalog.MatchModeMatch, Total: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range []struct {
		run  int64
		path string
	}{{old, "Martian"}, {old, "Kept"}, {admin, "Martian"}} {
		if err := e.cat.RecordMatchItem(ctx, rec.run, item(rec.path)); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.cat.InterruptMatchRuns(ctx); err != nil {
		t.Fatal(err)
	}
	books, err := e.cat.UnmatchedBooks(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	books = slices.DeleteFunc(books, func(b catalog.Book) bool { return b.RelPath != "Martian" })
	done := make(chan AutoResult, 1)
	if _, err := e.runner.StartAuto(ctx, AutoOptions{Mode: catalog.MatchModeMatch, Region: "uk", Scope: ScopeOverwrite, Books: books,
		Enabled: e.enabled.Load, Done: func(res AutoResult) { done <- res }}); err != nil {
		t.Fatal(err)
	}
	if res := <-done; res.Applied != 1 {
		t.Fatalf("new run %+v", res)
	}
	run, err := e.cat.GetMatchRun(ctx, old)
	if err != nil || run.Status != catalog.MatchReady || run.Counts.Pending != 1 || run.Counts.Skipped != 1 {
		t.Fatalf("old automatic run %+v %v", run, err)
	}
	items, err := e.cat.MatchItemsToApply(ctx, old, ScopeOverwrite, nil, nil)
	if err != nil || len(items) != 1 || items[0].Path != "Kept" {
		t.Fatalf("old run still to apply %+v %v", items, err)
	}
	if run, err := e.cat.GetMatchRun(ctx, admin); err != nil || run.Counts.Pending != 1 {
		t.Fatalf("admin run %+v %v", run, err)
	}
}
