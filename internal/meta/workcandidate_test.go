package meta

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/kodestar/audiosilo-meta/pkg/query/querytest"

	"github.com/kodestar/audiosilo-server/internal/mirrortest"
)

// TestCandidatesByWorkID: a query naming a work (a refresh of a book matched with
// no ASIN or ISBN) asks works/{id} alone, never works/match: a retired id's
// redirect is followed, so the candidate is the record it was merged into, with
// the series rules applied; the recording the book was matched to is kept while
// the work lists it, else none (DefaultRecording picks by length). An id the
// community doesn't know is no candidate, not an outage; a 5xx is one.
func TestCandidatesByWorkID(t *testing.T) {
	t.Parallel()
	var matchAsked atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/works/match", func(w http.ResponseWriter, _ *http.Request) {
		matchAsked.Add(1)
		_, _ = w.Write([]byte(`{"results":[]}`))
	})
	mux.HandleFunc("GET /api/v1/works/{id}", func(w http.ResponseWriter, r *http.Request) {
		switch r.PathValue("id") {
		case "old-slug":
			http.Redirect(w, r, "/api/v1/works/new-slug", http.StatusMovedPermanently)
		case "new-slug":
			_, _ = w.Write([]byte(`{"id":"new-slug","title":"T","authors":[{"id":"a","name":"A"}],
				"series":[{"id":"merged","name":"Merged Series","position":"3"}],
				"recordings":[{"id":"short","runtime_min":100},{"id":"long","runtime_min":600}]}`))
		case "down":
			http.Error(w, "boom", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	s := NewService(srv.URL, nil)
	ctx := context.Background()

	cands, err := s.Candidates(ctx, MatchQuery{WorkID: "old-slug", RecordingID: "short", Duration: 600 * 60, Title: "ignored"})
	if err != nil || len(cands) != 1 {
		t.Fatalf("candidates = %+v %v", cands, err)
	}
	c := cands[0]
	if c.WorkID != "new-slug" || c.Score != 100 || c.Reasons != nil || len(c.Series) != 1 || c.Series[0].Name != "Merged Series" {
		t.Fatalf("candidate = %+v, want the merged record", c)
	}
	if c.RecordingID != "short" || c.DefaultRecordingID != "short" {
		t.Fatalf("recording = %q default %q, want the recorded one kept", c.RecordingID, c.DefaultRecordingID)
	}
	// A recording the work no longer lists: none named, the length decides.
	cands, err = s.Candidates(ctx, MatchQuery{WorkID: "new-slug", RecordingID: "gone", Duration: 600 * 60})
	if err != nil || len(cands) != 1 || cands[0].RecordingID != "" || cands[0].DefaultRecordingID != "long" {
		t.Fatalf("a dropped recording = %+v %v", cands, err)
	}
	if n := matchAsked.Load(); n != 0 {
		t.Fatalf("works/match asked %d times, want never", n)
	}
	if cands, err := s.Candidates(ctx, MatchQuery{WorkID: "unknown"}); err != nil || len(cands) != 0 {
		t.Fatalf("an unknown work = %+v %v, want none and no error", cands, err)
	}
	if _, err := s.Candidates(ctx, MatchQuery{WorkID: "down"}); err == nil {
		t.Fatal("a 5xx was no error")
	}
}

// TestCandidatesByWorkIDKeepsTheRecordingItNames: the recording a book was matched
// to speaks for itself, a dramatization beside a plain reading included (a plain
// book's DefaultRecording would pass it over), while the candidate stays a plain
// book's, so the book's reader in the dramatization's cast still says nothing
// about its length (DramatizesPlainBook), as on an identifier's lookup.
func TestCandidatesByWorkIDKeepsTheRecordingItNames(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/works/dune" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"id":"dune","title":"Dune","authors":[{"id":"a","name":"Frank Herbert"}],
			"recordings":[{"id":"plain","runtime_min":600,"narrators":[{"id":"s","name":"Scott Brick"}]},
			  {"id":"cast","runtime_min":600,"narrators":[{"id":"s","name":"Scott Brick"},{"id":"fc","name":"Full Cast"}]}]}`))
	}))
	t.Cleanup(srv.Close)
	s := NewService(srv.URL, nil)
	cands, err := s.Candidates(context.Background(), MatchQuery{WorkID: "dune", RecordingID: "cast", Duration: 600 * 60})
	if err != nil || len(cands) != 1 {
		t.Fatalf("candidates = %+v %v", cands, err)
	}
	c := cands[0]
	if c.RecordingID != "cast" || c.DefaultRecordingID != "cast" || !c.PlainBook {
		t.Fatalf("candidate = %+v, want the named dramatization kept, still a plain book's", c)
	}
	if !DramatizesPlainBook(&c, &c.Recordings[1], []string{"Scott Brick"}) {
		t.Fatal("the reader in the cast vouched for the dramatization's length")
	}
	// Named nothing, the plain book's guard picks the plain reading.
	cands, err = s.Candidates(context.Background(), MatchQuery{WorkID: "dune", Duration: 600 * 60})
	if err != nil || len(cands) != 1 || cands[0].DefaultRecordingID != "plain" {
		t.Fatalf("unnamed = %+v %v, want the plain reading", cands, err)
	}
}

// TestCandidatesByWorkIDInMirrorMode: the local copy answers a work query, its
// retired slug's redirect followed as online, and an id it lacks is none; the
// remote service is never asked.
func TestCandidatesByWorkIDInMirrorMode(t *testing.T) {
	t.Parallel()
	remote, remoteHits := mirrortest.Remote(t)
	s := NewService(remote.URL, nil)
	s.SetMirror(newFakeMirror(t), nil)
	ctx := context.Background()
	cands, err := s.Candidates(ctx, MatchQuery{WorkID: querytest.RetiredWork, RecordingID: querytest.ASINRecording})
	if err != nil || len(cands) != 1 || cands[0].WorkID != querytest.RetiredWorkTarget || cands[0].RecordingID != querytest.ASINRecording {
		t.Fatalf("a retired slug in mirror mode = %+v %v, want %s", cands, err, querytest.RetiredWorkTarget)
	}
	if cands, err := s.Candidates(ctx, MatchQuery{WorkID: "no-such-work"}); err != nil || len(cands) != 0 {
		t.Fatalf("an unknown work in mirror mode = %+v %v", cands, err)
	}
	if n := remoteHits.Load(); n != 0 {
		t.Fatalf("the remote service was asked %d times", n)
	}
}

func TestCandidatesCarryAlternateTitlesFromWork(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/works/potter" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"id":"potter","title":"Harry Potter and the Philosopher's Stone","alternate_titles":["Harry Potter and the Sorcerer's Stone"],"authors":[],"series":[],"recordings":[]}`))
	}))
	t.Cleanup(srv.Close)
	s := NewService(srv.URL, nil)
	candidates, err := s.Candidates(context.Background(), MatchQuery{WorkID: "potter"})
	if err != nil || len(candidates) != 1 || len(candidates[0].AlternateTitles) != 1 || candidates[0].AlternateTitles[0] != "Harry Potter and the Sorcerer's Stone" {
		t.Fatalf("candidates = %+v, error = %v", candidates, err)
	}
}
