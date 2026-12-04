package matchrun

import (
	"context"
	"errors"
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
	run, err := e.runner.StartAuto(ctx, ctx, AutoOptions{Mode: mode, Region: "uk", Scope: ScopeOverwrite, Books: books, Enabled: on, Done: func(res AutoResult) { done <- res }})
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
	e.matcher.byWork["the-martian"] = []meta.MatchCandidate{workAnswer("the-martian", "bray")}
	_, done := e.startAuto(t, catalog.MatchModeRefresh, e.enabled.Load)
	res := <-done
	if res.Applied != 0 || e.field(t, "Fetched", "title").Value != "original tags" {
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
