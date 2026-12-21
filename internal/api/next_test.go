package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/auth"
	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/config"
)

// sagaMetaserve serves a four-book community series "Saga" (works one..four
// at positions 1..4). B0ONE..B0FOUR look up to their work, B0DOWN is an
// upstream outage and anything else is unmatched.
func sagaMetaserve(t *testing.T) *httptest.Server {
	t.Helper()
	return sagaMetaserveThree(t, "Three")
}

// sagaMetaserveThree is sagaMetaserve with book 3 titled three.
func sagaMetaserveThree(t *testing.T, three string) *httptest.Server {
	t.Helper()
	return sagaMetaserveBy(t, three, "")
}

// sagaMetaserveBy is sagaMetaserveThree with book 3 by an author, "" for none.
func sagaMetaserveBy(t *testing.T, three, by string) *httptest.Server {
	t.Helper()
	authors := "[]"
	if by != "" {
		authors = `[{"id":"by","name":"` + by + `"}]`
	}
	works := map[string]string{"B0ONE": "one", "B0TWO": "two", "B0THREE": "three", "B0FOUR": "four"}
	positions := map[string]string{"one": "1", "two": "2", "three": "3", "four": "4"}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/lookup", func(w http.ResponseWriter, r *http.Request) {
		asin := r.URL.Query().Get("asin")
		id, ok := works[asin]
		switch {
		case asin == "B0DOWN":
			w.WriteHeader(http.StatusInternalServerError)
		case !ok:
			w.WriteHeader(http.StatusNotFound)
		default:
			_, _ = w.Write([]byte(`{"work":{"id":"` + id + `","title":"` + id + `","authors":[]},"recording_id":""}`))
		}
	})
	mux.HandleFunc("GET /api/v1/works/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		pos, ok := positions[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"id":"` + id + `","title":"` + id + `","authors":[],"language":"en","series":[{"id":"saga","name":"Saga","position":"` + pos + `"}],"recordings":[]}`))
	})
	mux.HandleFunc("GET /api/v1/series/{id}", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"saga","name":"Saga","authors":[],"works":[` +
			`{"position":"1","work":{"id":"one","title":"One","authors":[]}},` +
			`{"position":"2","work":{"id":"two","title":"Two","authors":[]}},` +
			`{"position":"3","work":{"id":"three","title":"` + three + `","authors":` + authors + `}},` +
			`{"position":"4","work":{"id":"four","title":"Four","authors":[]}}]}`))
	})
	mock := httptest.NewServer(mux)
	t.Cleanup(mock.Close)
	return mock
}

// sagaEnv is a library holding Saga books, a member granted only "Saga/1" and
// "Saga/2", and an admin. Saga/3 is filed under a differently spelled series;
// Private/4 lies outside the member's grant.
type sagaEnv struct {
	*testEnv
	lib                 *catalog.Library
	adminTok, memberTok string
	memberID            int64
}

func (e *sagaEnv) url(endpoint, path string) string {
	return "/api/v1/libraries/" + strconv.FormatInt(e.lib.ID, 10) + "/" + endpoint + "?path=" + escape(path)
}

func newSagaEnv(t *testing.T, metadataOn bool, books ...*catalog.Book) *sagaEnv {
	t.Helper()
	return newLibraryEnv(t, sagaMetaserve(t), metadataOn, books...)
}

// addBooks indexes books in library lib, each titled by its path.
func addBooks(t *testing.T, e *testEnv, lib int64, books ...*catalog.Book) {
	t.Helper()
	for _, b := range books {
		b.LibraryID, b.Title, b.Format, b.AddedAt = lib, b.RelPath, "m4b", "2024-01-01T00:00:00Z"
		if _, err := e.cat.UpsertBook(context.Background(), b); err != nil {
			t.Fatal(err)
		}
	}
}

// newLibraryEnv is newSagaEnv's library, member and admin over the metadata
// site mock.
func newLibraryEnv(t *testing.T, mock *httptest.Server, metadataOn bool, books ...*catalog.Book) *sagaEnv {
	t.Helper()
	e := newTestEnvWith(t, func(c *config.Config) {
		c.Metadata.Enabled = metadataOn
		c.Metadata.BaseURL = mock.URL
	})
	ctx := context.Background()
	lib, err := e.cat.CreateLibrary(ctx, catalog.Library{Name: "Main", Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	addBooks(t, e, lib.ID, books...)
	adminTok, memberTok, memberID := adminAndMember(t, e)
	share, _ := e.cat.CreateShare(ctx, catalog.Share{Name: "Saga start"})
	if err := e.cat.AddSharePaths(ctx, share.ID, []catalog.PathRule{{LibraryID: lib.ID, Path: "Saga/1"}, {LibraryID: lib.ID, Path: "Saga/2"}}); err != nil {
		t.Fatal(err)
	}
	if err := e.cat.GrantShare(ctx, memberID, share.ID); err != nil {
		t.Fatal(err)
	}
	return &sagaEnv{testEnv: e, lib: lib, adminTok: adminTok, memberTok: memberTok, memberID: memberID}
}

// sagaBooks is the default Saga library.
func sagaBooks() []*catalog.Book {
	return []*catalog.Book{
		{RelPath: "Saga/1", Series: "Saga", SeriesIndex: 1, ASIN: "B0ONE"},
		{RelPath: "Saga/2", Series: "Saga", SeriesIndex: 2, ASIN: "B0TWO"},
		{RelPath: "Saga/3", Series: " Sága! ", SeriesIndex: 3},
		{RelPath: "Private/4", Series: "Saga", SeriesIndex: 4, ASIN: "B0FOUR"},
	}
}

// railLocals is the main rail's local path per work id ("" = not owned).
func railLocals(t *testing.T, e *sagaEnv, path, token string) map[string]string {
	t.Helper()
	entries, _ := railEntries(t, e, path, token)
	out := make(map[string]string, len(entries))
	for id, en := range entries {
		out[id] = en.local
	}
	return out
}

// TestMetaLocalPerCaller is the allowed+denied pair for `local`, and the cache
// rule: two callers with different grants get different locals from the SAME
// cached envelope, and the cached envelope itself is never annotated.
func TestMetaLocalPerCaller(t *testing.T) {
	t.Parallel()
	e := newSagaEnv(t, true, sagaBooks()...)

	// Leave the indexed key intact and give the display name a different
	// spelling that would fold to another key if the handler recomputed it.
	if _, err := e.db.ExecContext(t.Context(), `UPDATE books SET series = 'display only' WHERE rel_path = 'Saga/3'`); err != nil {
		t.Fatal(err)
	}

	// Allowed: the admin owns every entry; Saga/3 is found under its folded
	// series name, by its index.
	want := map[string]string{"one": "Saga/1", "two": "Saga/2", "three": "Saga/3", "four": "Private/4"}
	if got := railLocals(t, e, "Saga/2", e.adminTok); !reflect.DeepEqual(got, want) {
		t.Fatalf("admin locals = %v, want %v", got, want)
	}
	// Denied: the member's request is a cache hit on the same envelope, but
	// the books outside their grant are never placed.
	want = map[string]string{"one": "Saga/1", "two": "Saga/2", "three": "", "four": ""}
	if got := railLocals(t, e, "Saga/2", e.memberTok); !reflect.DeepEqual(got, want) {
		t.Fatalf("member locals = %v, want %v", got, want)
	}
	// The admin again: the member's request left nothing behind.
	if got := railLocals(t, e, "Saga/2", e.adminTok); got["four"] != "Private/4" {
		t.Fatalf("admin locals after the member = %v", got)
	}
	// The cached envelope carries no local at all.
	env, err := e.api.meta.Enrich(context.Background(), "B0TWO", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, rail := range env.Series {
		for _, w := range rail.Works {
			if w.Local != nil {
				t.Fatalf("cached envelope annotated: %+v", w)
			}
		}
	}
}

// TestMetaLocalPlacementFailure: `local` is an extra. When the caller's books
// can't be placed (here a share with more path rules than one SQLite expression
// holds), the envelope still goes out, without `local`, rather than failing a
// lookup that succeeded - a client that never reads `local` included.
func TestMetaLocalPlacementFailure(t *testing.T) {
	t.Parallel()
	e := newSagaEnv(t, true, sagaBooks()...)
	ctx := context.Background()
	u, err := e.auth.CreateUser(ctx, "wide", "wide-password", auth.RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	share, err := e.cat.CreateShare(ctx, catalog.Share{Name: "Wide"})
	if err != nil {
		t.Fatal(err)
	}
	rules := []catalog.PathRule{{LibraryID: e.lib.ID, Path: "Saga/2"}}
	for i := range 1100 {
		rules = append(rules, catalog.PathRule{LibraryID: e.lib.ID, Path: "Pad/" + strconv.Itoa(i)})
	}
	if err := e.cat.AddSharePaths(ctx, share.ID, rules); err != nil {
		t.Fatal(err)
	}
	if err := e.cat.GrantShare(ctx, u.ID, share.ID); err != nil {
		t.Fatal(err)
	}
	scopes, err := e.cat.UserScopes(ctx, u.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.cat.SeriesBooks(ctx, scopes, []string{"Saga"}); err == nil {
		t.Skip("placing books no longer fails for a share this wide; this test needs another trigger")
	}
	tok, err := e.auth.IssueToken(ctx, u.ID, auth.KindSession, "t", 0)
	if err != nil {
		t.Fatal(err)
	}
	got := railLocals(t, e, "Saga/2", tok) // fails the test unless 200 with rails
	if want := map[string]string{"one": "", "two": "", "three": "", "four": ""}; !reflect.DeepEqual(got, want) {
		t.Fatalf("locals = %v, want the rails without any", got)
	}
}

// TestMetaLocalCachedWorkID: a book whose enrichment the cache already holds is
// placed by its work id, beating a book numbered like the entry.
func TestMetaLocalCachedWorkID(t *testing.T) {
	t.Parallel()
	e := newSagaEnv(t, true, append(sagaBooks(),
		&catalog.Book{RelPath: "Extras/Three", Series: "Saga", ASIN: "B0THREE"})...) // unnumbered locally

	if got := railLocals(t, e, "Saga/2", e.adminTok); got["three"] != "Saga/3" {
		t.Fatalf("before its enrichment: three = %q, want Saga/3 by index", got["three"])
	}
	// Opening Extras/Three's panel caches its work id.
	railLocals(t, e, "Extras/Three", e.adminTok)
	if got := railLocals(t, e, "Saga/2", e.adminTok); got["three"] != "Extras/Three" {
		t.Fatalf("after its enrichment: three = %q, want Extras/Three by work id", got["three"])
	}
}

// TestMetaLocalByTitlePosition: a book with no number in its one series is
// placed at its title's "Book <n>" (server#679), in /meta and as /next's book,
// only for a caller who can open it. Its own number always wins, and a book in
// several series is placed by none.
func TestMetaLocalByTitlePosition(t *testing.T) {
	t.Parallel()
	e := newSagaEnv(t, true,
		&catalog.Book{RelPath: "Saga/2", Series: "Saga", SeriesIndex: 2, ASIN: "B0TWO"},
		&catalog.Book{RelPath: "Saga, Book Three", Series: "Saga"}, // titled by its path
		&catalog.Book{RelPath: "Saga, Book 4", Series: "Saga", SeriesIndex: 9},
		&catalog.Book{RelPath: "Dawn (Book 1)", Series: "Saga"},
	)
	setMoreSeries(t, e, "Dawn (Book 1)", `[{"name":"Another","position":0}]`)

	want := map[string]string{"one": "", "two": "Saga/2", "three": "Saga, Book Three", "four": ""}
	if got := railLocals(t, e, "Saga/2", e.adminTok); !reflect.DeepEqual(got, want) {
		t.Fatalf("admin locals = %v, want %v", got, want)
	}
	if n := getNext(t, e.testEnv, e.url("next", "Saga/2"), e.adminTok); n.Source != nextCommunity || n.nextPath() != "Saga, Book Three" {
		t.Fatalf("admin next = %s", n.raw)
	}
	// Denied: outside the member's grant it is neither placed nor next.
	if got := railLocals(t, e, "Saga/2", e.memberTok); got["three"] != "" {
		t.Fatalf("member locals = %v, want three unplaced", got)
	}
	if n := getNext(t, e.testEnv, e.url("next", "Saga/2"), e.memberTok); n.Next != nil || strings.Contains(n.raw, "Book Three") {
		t.Fatalf("member next = %s", n.raw)
	}

	// Its number cleared by an admin, it is placed by none, and /item says so;
	// reverted, its title counts again.
	for _, step := range []struct {
		edit        catalog.BookEdit
		three, next string
		cleared     bool
	}{
		{catalog.BookEdit{Set: map[string]string{catalog.FieldSeriesIndex: ""}}, "", "Saga, Book 4", true}, // the next number, 9
		{catalog.BookEdit{Revert: []string{catalog.FieldSeriesIndex}}, "Saga, Book Three", "Saga, Book Three", false},
	} {
		if err := e.cat.EditBook(t.Context(), e.lib.ID, "Saga, Book Three", step.edit); err != nil {
			t.Fatal(err)
		}
		if got := railLocals(t, e, "Saga/2", e.adminTok); got["three"] != step.three {
			t.Fatalf("%+v: locals = %v, want three %q", step.edit, got, step.three)
		}
		if n := getNext(t, e.testEnv, e.url("next", "Saga/2"), e.adminTok); n.nextPath() != step.next {
			t.Fatalf("%+v: next = %s", step.edit, n.raw)
		}
		if _, body := e.do(t, "GET", e.url("item", "Saga, Book Three"), e.adminTok, ""); strings.Contains(body, `"series_unnumbered":true`) != step.cleared {
			t.Fatalf("%+v: item = %s", step.edit, body)
		}
	}
}

// TestMetaLocalLooseSeriesName: books in the requested book's local series are on
// the rail that series is give or take an article (meta.SeriesAliases), by their
// numbers and one matched in the console to a work the rail doesn't list among
// them, only for a caller who can open them. A book in a series of the rail's own
// name too is at its number there, and "Saga Chronicles" is another series.
func TestMetaLocalLooseSeriesName(t *testing.T) {
	t.Parallel()
	e := newSagaEnv(t, true,
		&catalog.Book{RelPath: "Saga/2", Series: "The Saga", SeriesIndex: 2, ASIN: "B0TWO"},
		&catalog.Book{RelPath: "Dawn (Book 3)", Series: "The Saga"},
		&catalog.Book{RelPath: "Edition/4", Series: "The Saga", SeriesIndex: 4},
		&catalog.Book{RelPath: "Chronicles/1", Series: "Saga Chronicles", SeriesIndex: 1},
	)
	if err := e.cat.EditBook(t.Context(), e.lib.ID, "Edition/4", catalog.BookEdit{
		Match: &catalog.MatchAnchor{WorkID: "elsewhere"}, Source: catalog.SourceCommunity}); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"one": "", "two": "Saga/2", "three": "Dawn (Book 3)", "four": "Edition/4"}
	if got := railLocals(t, e, "Saga/2", e.adminTok); !reflect.DeepEqual(got, want) {
		t.Fatalf("admin locals = %v, want %v", got, want)
	}
	if n := getNext(t, e.testEnv, e.url("next", "Saga/2"), e.adminTok); n.Source != nextCommunity || n.nextPath() != "Dawn (Book 3)" {
		t.Fatalf("admin next = %s", n.raw)
	}
	// Denied: outside the member's grant none of them is placed.
	want = map[string]string{"one": "", "two": "Saga/2", "three": "", "four": ""}
	if got := railLocals(t, e, "Saga/2", e.memberTok); !reflect.DeepEqual(got, want) {
		t.Fatalf("member locals = %v, want %v", got, want)
	}

	addBooks(t, e.testEnv, e.lib.ID, &catalog.Book{RelPath: "Both", Series: "The Saga", SeriesIndex: 1})
	if got := railLocals(t, e, "Saga/2", e.adminTok); got["one"] != "Both" {
		t.Fatalf("locals = %v, want one at Both", got)
	}
	setMoreSeries(t, e, "Both", `[{"name":"Saga","position":3}]`)
	if got := railLocals(t, e, "Saga/2", e.adminTok); got["one"] != "" || got["three"] != "Both" {
		t.Fatalf("locals = %v, want Both at three alone", got)
	}
}

// TestMetaLocalOtherLibrary: another library's book in a series of the rail's
// name, exact or looser, is on it by its number or its title's only when it shares
// an author with the requested book or with that entry's work, so neither the
// series page nor /next offers a stranger's book 3; its known work places it
// whoever wrote it, and the requested book's own library needs no author. Never
// for a caller who can't open it.
func TestMetaLocalOtherLibrary(t *testing.T) {
	t.Parallel()
	for _, series := range []string{"Saga", "The Saga"} {
		t.Run(series, func(t *testing.T) {
			t.Parallel()
			e := newLibraryEnv(t, sagaMetaserveBy(t, "Three", "Cy Coauthor"), true,
				&catalog.Book{RelPath: "Saga/2", Series: series, SeriesIndex: 2, ASIN: "B0TWO", Author: "Ann Author"})
			other, err := e.cat.CreateLibrary(t.Context(), catalog.Library{Name: "Other", Root: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			check := func(name, want string) {
				t.Helper()
				three := want
				if want != "" {
					three = inLibrary(other.ID, want)
				}
				if got := railLocals(t, e, "Saga/2", e.adminTok); got["three"] != three || got["four"] != "" {
					t.Errorf("%s: locals = %v, want three %q", name, got, three)
				}
				if n := getNext(t, e.testEnv, e.url("next", "Saga/2"), e.adminTok); n.nextPath() != want {
					t.Errorf("%s: next = %s", name, n.raw)
				}
				// Denied: the other library is outside the member's grant.
				if n := getNext(t, e.testEnv, e.url("next", "Saga/2"), e.memberTok); n.Next != nil || strings.Contains(n.raw, "Other") {
					t.Errorf("%s: member next = %s", name, n.raw)
				}
			}
			numbered := catalog.Book{RelPath: "Other/3", Series: series, SeriesIndex: 3}
			titled := catalog.Book{RelPath: "Other, Book 3", Series: series}
			for _, tc := range []struct {
				author string
				placed bool
			}{
				{"Someone Else", false},
				{"", false},
				{"Author, Ann", true},
				{"Ánn Author", true},
				{"Cy Coauthor", true},
			} {
				for _, b := range []catalog.Book{numbered, titled} {
					want := ""
					if tc.placed {
						want = b.RelPath
					}
					b.Author = tc.author
					addBooks(t, e.testEnv, other.ID, &b)
					check(b.RelPath+" by "+tc.author, want)
					if err := e.cat.DeleteBookAt(t.Context(), other.ID, b.RelPath); err != nil {
						t.Fatal(err)
					}
				}
			}
			// Cy wrote entry 3, not 4.
			addBooks(t, e.testEnv, other.ID, &catalog.Book{RelPath: "Other/4", Series: series, SeriesIndex: 4, Author: "Cy Coauthor"})
			check("Cy's number 4", "")
			numbered.ASIN, numbered.Author = "B0THREE", "Someone Else"
			addBooks(t, e.testEnv, other.ID, &numbered)
			anchorMatch(t, e.testEnv, other.ID, "Other/3", "three", "")
			check("a known work", "Other/3")
			// A book of the requested one's own library is in its series whoever wrote it.
			addBooks(t, e.testEnv, e.lib.ID, &catalog.Book{RelPath: "Saga/4", Series: series, SeriesIndex: 4, Author: "Someone Else"})
			if got := railLocals(t, e, "Saga/2", e.adminTok); got["four"] != "Saga/4" {
				t.Errorf("same library: locals = %v, want four at Saga/4", got)
			}
		})
	}
}

// TestNextByTitleNumber: the local step reads titles' numbers (server#733), from
// and to a book with none of its own, only for a caller who can open it, and never
// a number an admin cleared.
func TestNextByTitleNumber(t *testing.T) {
	t.Parallel()
	e := newSagaEnv(t, false,
		&catalog.Book{RelPath: "Saga/1", Series: "Saga", SeriesIndex: 3},
		&catalog.Book{RelPath: "Dawn (Book 5)", Series: "Saga"}, // 4 isn't owned
		&catalog.Book{RelPath: "Saga/2/Six", Series: "Saga", SeriesIndex: 6},
		&catalog.Book{RelPath: "Saga/2/Dusk, Book Seven", Series: "Saga"},
	)
	next := func(path, tok, source, want string) {
		t.Helper()
		n := getNext(t, e.testEnv, e.url("next", path), tok)
		if n.Source != source || n.nextPath() != want || (want != "" && (n.Book == nil || n.Book.RelPath != want)) {
			t.Errorf("after %s = %s, want %s %q", path, n.raw, source, want)
		}
	}
	next("Saga/1", e.adminTok, nextSeries, "Dawn (Book 5)")
	next("Dawn (Book 5)", e.adminTok, nextSeries, "Saga/2/Six")
	next("Saga/2/Six", e.adminTok, nextSeries, "Saga/2/Dusk, Book Seven")
	next("Saga/2/Dusk, Book Seven", e.adminTok, nextSeries, "")
	// Denied: book 5 is outside the member's grant.
	next("Saga/1", e.memberTok, nextSeries, "Saga/2/Six")
	if resp, body := e.do(t, "GET", e.url("next", "Dawn (Book 5)"), e.memberTok, ""); resp.StatusCode == http.StatusOK {
		t.Errorf("member, from book 5 = %s", body)
	}

	if err := e.cat.EditBook(t.Context(), e.lib.ID, "Dawn (Book 5)", catalog.BookEdit{
		Set: map[string]string{catalog.FieldSeriesIndex: ""}}); err != nil {
		t.Fatal(err)
	}
	next("Saga/1", e.adminTok, nextSeries, "Saga/2/Six")
	if n := getNext(t, e.testEnv, e.url("next", "Dawn (Book 5)"), e.adminTok); n.Source == nextSeries {
		t.Errorf("from a cleared number = %s", n.raw)
	}
}

// TestNextByTitleWhereRailSays: a book whose whole title the rail files at another
// number is there for the local step too, from it and to it: "Dawn: Book 1" is 3.
func TestNextByTitleWhereRailSays(t *testing.T) {
	t.Parallel()
	e := newLibraryEnv(t, sagaMetaserveThree(t, "Dawn: Book 1"), true,
		&catalog.Book{RelPath: "Saga/1", Series: "Saga", ASIN: "B0ONE"},
		&catalog.Book{RelPath: "Saga/2.5", Series: "Saga", SeriesIndex: 2.5},
		&catalog.Book{RelPath: "Dawn (Book 1)", Series: "Saga", ASIN: "B0THREE"},
		&catalog.Book{RelPath: "Saga/5", Series: "Saga", SeriesIndex: 5},
	)
	// 4, the rail's next, isn't owned: the local step goes on from 3, not from 1.
	if n := getNext(t, e.testEnv, e.url("next", "Dawn (Book 1)"), e.adminTok); n.Source != nextSeries || n.nextPath() != "Saga/5" || n.Work == nil || n.Work.ID != "four" {
		t.Fatalf("from book 3 = %s", n.raw)
	}
	if err := e.cat.EditBook(t.Context(), e.lib.ID, "Saga/1", catalog.BookEdit{Set: map[string]string{catalog.FieldSeriesIndex: "0.5"}}); err != nil {
		t.Fatal(err)
	}
	if n := getNext(t, e.testEnv, e.url("next", "Saga/1"), e.adminTok); n.Source != nextSeries || n.nextPath() != "Saga/2.5" {
		t.Fatalf("to book 3 = %s, want 2.5 first", n.raw)
	}
	// The book just finished is its own work, whatever its title.
	addBooks(t, e.testEnv, e.lib.ID, &catalog.Book{RelPath: "Dusk (Book 1)", Series: "Saga", ASIN: "B0THREE"})
	if n := getNext(t, e.testEnv, e.url("next", "Dusk (Book 1)"), e.adminTok); n.Source != nextSeries || n.nextPath() != "Saga/5" {
		t.Fatalf("from a copy of book 3 titled otherwise = %s", n.raw)
	}
}

// TestNextByTitleCachedWork: a book the catalog knows no work of is placed by the
// cache's, as on /meta: "Dusk (Book 1)" is the rail's 3 by its ASIN.
func TestNextByTitleCachedWork(t *testing.T) {
	t.Parallel()
	e := newSagaEnv(t, true,
		&catalog.Book{RelPath: "Saga/1", Series: "Saga", SeriesIndex: 0.5, ASIN: "B0ONE"},
		&catalog.Book{RelPath: "Saga/2.5", Series: "Saga", SeriesIndex: 2.5},
		&catalog.Book{RelPath: "Dusk (Book 1)", Series: "Saga", ASIN: "B0THREE"},
	)
	if got := railLocals(t, e, "Dusk (Book 1)", e.adminTok); got["three"] != "Dusk (Book 1)" { // caches its work
		t.Fatalf("locals = %v", got)
	}
	if n := getNext(t, e.testEnv, e.url("next", "Saga/1"), e.adminTok); n.Source != nextSeries || n.nextPath() != "Saga/2.5" {
		t.Fatalf("after 0.5 = %s, want 2.5", n.raw)
	}
}

// TestNextByTitleNeverACopy: a second copy of the book just finished, which the
// rail files after that book's own number, is where that book is: the end of the
// series, not the same book again.
func TestNextByTitleNeverACopy(t *testing.T) {
	t.Parallel()
	e := newLibraryEnv(t, sagaMetaserveThree(t, "Dawn: Book 1"), true,
		&catalog.Book{RelPath: "Saga/1", Series: "Saga", SeriesIndex: 1, ASIN: "B0THREE"},
		&catalog.Book{RelPath: "Dawn (Book 1)", Series: "Saga"},
	)
	if n := getNext(t, e.testEnv, e.url("next", "Saga/1"), e.adminTok); n.Source != nextSeries || n.Next != nil {
		t.Fatalf("after book 3 numbered 1 = %s, want the series' end", n.raw)
	}

	// Nor with community metadata off, one of the same title.
	off := newSagaEnv(t, false,
		&catalog.Book{RelPath: "Dawn (Book 5)", Series: "Saga", SeriesIndex: 1},
		&catalog.Book{RelPath: "Dawn, Book 5", Series: "Saga"},
	)
	if n := getNext(t, off.testEnv, off.url("next", "Dawn (Book 5)"), off.adminTok); n.Source != nextSeries || n.Next != nil {
		t.Fatalf("after a book 5 numbered 1 = %s, want the series' end", n.raw)
	}
}

// TestNextByTitleAtItsCopysNumber: a title never moves a book whose other copy in
// the caller's scope has a number of its own: "Lion (Book 3)" is 7 with the copy
// numbered 7, by its title or its work, from it and to it.
func TestNextByTitleAtItsCopysNumber(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, copy string // the numbered copy's path, so its title
		matched    bool
	}{
		{"by title", "Saga/2/Lion, Book 3", false},
		{"by work", "Saga/2/Seven", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const titled = "Saga/2/Lion (Book 3)"
			e := newSagaEnv(t, tc.matched,
				&catalog.Book{RelPath: "Saga/1", Series: "Saga", SeriesIndex: 2},
				&catalog.Book{RelPath: "Saga/2/Five", Series: "Saga", SeriesIndex: 5},
				&catalog.Book{RelPath: tc.copy, Series: "Saga", SeriesIndex: 7},
				&catalog.Book{RelPath: titled, Series: "Saga"},
			)
			if tc.matched {
				anchorMatch(t, e.testEnv, e.lib.ID, tc.copy, "lion", "")
				anchorMatch(t, e.testEnv, e.lib.ID, titled, "lion", "")
			}
			next := func(path, tok, want string) {
				t.Helper()
				if n := getNext(t, e.testEnv, e.url("next", path), tok); n.Source != nextSeries || n.nextPath() != want {
					t.Errorf("after %s = %s, want %q", path, n.raw, want)
				}
			}
			next("Saga/1", e.adminTok, "Saga/2/Five")
			next("Saga/2/Five", e.adminTok, tc.copy)
			next(titled, e.adminTok, "")
			next(tc.copy, e.adminTok, "")
			// A copy outside the caller's grant places nothing.
			share, err := e.cat.CreateShare(t.Context(), catalog.Share{Name: "Less"})
			if err != nil {
				t.Fatal(err)
			}
			var rules []catalog.PathRule
			for _, p := range []string{"Saga/1", "Saga/2/Five", titled} {
				rules = append(rules, catalog.PathRule{LibraryID: e.lib.ID, Path: p})
			}
			if err := e.cat.AddSharePaths(t.Context(), share.ID, rules); err != nil {
				t.Fatal(err)
			}
			u, err := e.auth.CreateUser(t.Context(), "less", "less-password", auth.RoleUser)
			if err != nil {
				t.Fatal(err)
			}
			if err := e.cat.GrantShare(t.Context(), u.ID, share.ID); err != nil {
				t.Fatal(err)
			}
			tok, err := e.auth.IssueToken(t.Context(), u.ID, auth.KindSession, "t", 0)
			if err != nil {
				t.Fatal(err)
			}
			next("Saga/1", tok, titled)
		})
	}
}

// TestNextByTitleFromAnUnmatchedBook: a book with no envelope reads where the
// community files the others from the series the upcoming job stored, so it and a
// book filed before it never follow each other: "Dawn: Book 5" is 3.
func TestNextByTitleFromAnUnmatchedBook(t *testing.T) {
	t.Parallel()
	const dawn = "Dawn: Book 5"
	e := newLibraryEnv(t, sagaMetaserveThree(t, dawn), true,
		&catalog.Book{RelPath: "Saga/4", Series: "Saga", SeriesIndex: 4},
		&catalog.Book{RelPath: "Dawn (Book 5)", Series: "Saga", ASIN: "B0THREE"},
		&catalog.Book{RelPath: "Other/4", Series: "Other", SeriesIndex: 4},
		&catalog.Book{RelPath: "Other, Book 5", Series: "Other"}, // no community series
	)
	(&upcomingEnv{testEnv: e.testEnv}).series(t, e.lib.ID, "Saga", "saga", []catalog.MetaSeriesMember{{WorkID: "three", Position: "3", Title: dawn}}, nil)
	if n := getNext(t, e.testEnv, e.url("next", "Dawn (Book 5)"), e.adminTok); n.nextPath() != "Saga/4" {
		t.Fatalf("after Dawn = %s, want Saga/4", n.raw)
	}
	if n := getNext(t, e.testEnv, e.url("next", "Saga/4"), e.adminTok); n.Source != nextSeries || n.Next != nil {
		t.Fatalf("after Saga/4 = %s, want the series' end", n.raw)
	}
	if n := getNext(t, e.testEnv, e.url("next", "Other/4"), e.adminTok); n.Source != nextSeries || n.nextPath() != "Other, Book 5" {
		t.Fatalf("after Other/4 = %s, want its title's 5", n.raw)
	}
}

// TestSeriesPositionsByTitle: GET /libraries/{id}/series counts the numbers titles
// give among positions, as the series page places them, for a client that asks for
// memberships, of the books in the caller's grant; never a cleared one.
func TestSeriesPositionsByTitle(t *testing.T) {
	t.Parallel()
	e := newSagaEnv(t, false,
		&catalog.Book{RelPath: "Saga/1", Series: "Saga", SeriesIndex: 1},
		&catalog.Book{RelPath: "Saga/2, Book 2", Series: "Saga"}, // outside the grant: another folder
		&catalog.Book{RelPath: "Saga/2/Dusk, Book 3", Series: "Saga"},
	)
	positions := func(tok, query string) string {
		t.Helper()
		resp, body := e.do(t, "GET", "/api/v1/libraries/"+strconv.FormatInt(e.lib.ID, 10)+"/series"+query, tok, "")
		var out struct {
			Series []struct {
				Positions json.RawMessage `json:"positions"`
			} `json:"series"`
		}
		if err := json.Unmarshal([]byte(body), &out); err != nil || resp.StatusCode != http.StatusOK || len(out.Series) != 1 {
			t.Fatalf("series = %d %s", resp.StatusCode, body)
		}
		return string(out.Series[0].Positions)
	}
	check := func(tok, query, want string) {
		t.Helper()
		if got := positions(tok, query); got != want {
			t.Errorf("positions%s = %s, want %s", query, got, want)
		}
	}
	check(e.adminTok, "?memberships=1", "[1,2,3]")
	check(e.memberTok, "?memberships=1", "[1,3]")
	check(e.adminTok, "", "[1]")
	if err := e.cat.EditBook(t.Context(), e.lib.ID, "Saga/2, Book 2", catalog.BookEdit{
		Set: map[string]string{catalog.FieldSeriesIndex: ""}}); err != nil {
		t.Fatal(err)
	}
	check(e.adminTok, "?memberships=1", "[1,3]")
}

// TestMetaLocalWholeTitle: a book whose whole title is a rail entry's, number
// included, is at that entry and not at its title's number, in /meta and /next,
// only for a caller who can open it.
func TestMetaLocalWholeTitle(t *testing.T) {
	t.Parallel()
	e := newLibraryEnv(t, sagaMetaserveThree(t, "Dawn: Book 4"), true,
		&catalog.Book{RelPath: "Saga/2", Series: "Saga", SeriesIndex: 2, ASIN: "B0TWO"},
		&catalog.Book{RelPath: "Dawn (Book 4)", Series: "Saga"},
	)
	want := map[string]string{"one": "", "two": "Saga/2", "three": "Dawn (Book 4)", "four": ""}
	if got := railLocals(t, e, "Saga/2", e.adminTok); !reflect.DeepEqual(got, want) {
		t.Fatalf("admin locals = %v, want %v", got, want)
	}
	if n := getNext(t, e.testEnv, e.url("next", "Saga/2"), e.adminTok); n.Source != nextCommunity || n.nextPath() != "Dawn (Book 4)" {
		t.Fatalf("admin next = %s", n.raw)
	}
	if got := railLocals(t, e, "Saga/2", e.memberTok); got["three"] != "" {
		t.Fatalf("member locals = %v, want three unplaced", got)
	}

	// Its number cleared by an admin, its whole title still says which it is, as
	// upcoming holds it.
	if err := e.cat.EditBook(t.Context(), e.lib.ID, "Dawn (Book 4)", catalog.BookEdit{
		Set: map[string]string{catalog.FieldSeriesIndex: ""}}); err != nil {
		t.Fatal(err)
	}
	if got := railLocals(t, e, "Saga/2", e.adminTok); !reflect.DeepEqual(got, want) {
		t.Fatalf("cleared locals = %v, want %v", got, want)
	}
}

// TestMetaLocalTitleAfterIndex: a book at a rail entry by its own number keeps
// it, in /meta and /next, beside one first by path that only its title puts there.
func TestMetaLocalTitleAfterIndex(t *testing.T) {
	t.Parallel()
	e := newSagaEnv(t, true,
		&catalog.Book{RelPath: "Saga/2", Series: "Saga", SeriesIndex: 2, ASIN: "B0TWO"},
		&catalog.Book{RelPath: "Another, Book 3", Series: "Saga"},
		&catalog.Book{RelPath: "Saga/3", Series: "Saga", SeriesIndex: 3},
	)
	if got := railLocals(t, e, "Saga/2", e.adminTok); got["three"] != "Saga/3" {
		t.Fatalf("locals = %v, want three at Saga/3", got)
	}
	if n := getNext(t, e.testEnv, e.url("next", "Saga/2"), e.adminTok); n.nextPath() != "Saga/3" {
		t.Fatalf("next = %s", n.raw)
	}
}

// nextBody is GET /next's answer as a client reads it.
type nextBody struct {
	Source string `json:"source"`
	Next   *struct {
		LibraryID int64  `json:"library_id"`
		Path      string `json:"path"`
	} `json:"next"`
	Book *struct {
		RelPath string `json:"rel_path"`
	} `json:"book"`
	Work *struct {
		ID    string          `json:"id"`
		Local json.RawMessage `json:"local"`
	} `json:"work"`
	raw string
}

func getNext(t *testing.T, e *testEnv, url, token string) nextBody {
	t.Helper()
	resp, body := e.do(t, "GET", url, token, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d %s", url, resp.StatusCode, body)
	}
	var n nextBody
	if err := json.Unmarshal([]byte(body), &n); err != nil {
		t.Fatalf("decode: %v: %s", err, body)
	}
	n.raw = body
	return n
}

// nextPath is the next book's path ("" = none).
func (n nextBody) nextPath() string {
	if n.Next == nil {
		return ""
	}
	return n.Next.Path
}

func TestNextCommunity(t *testing.T) {
	t.Parallel()
	e := newSagaEnv(t, true, sagaBooks()...)

	// Owned: next + book + work (with its local). The book is the list shape.
	n := getNext(t, e.testEnv, e.url("next", "Saga/2"), e.adminTok)
	if n.Source != nextCommunity || n.nextPath() != "Saga/3" || n.Next.LibraryID != e.lib.ID ||
		n.Book == nil || n.Book.RelPath != "Saga/3" || n.Work == nil || n.Work.ID != "three" || n.Work.Local == nil {
		t.Fatalf("owned = %s", n.raw)
	}
	for _, field := range []string{`"files"`, `"chapters"`, `"description"`} {
		if strings.Contains(n.raw, field) {
			t.Fatalf("book is not the list shape (%s): %s", field, n.raw)
		}
	}

	// Not placed (denied: Saga/3 is outside the member's grant): placing proves
	// nothing either way, so the local steps answer - here the end of the
	// member's numbered Saga (Saga/1 is the only other) - with the community's
	// next work beside it, without `local`. Nothing outside the grant leaks.
	n = getNext(t, e.testEnv, e.url("next", "Saga/2"), e.memberTok)
	if n.Source != nextSeries || n.Next != nil || n.Book != nil || n.Work == nil || n.Work.ID != "three" || n.Work.Local != nil {
		t.Fatalf("not placed = %s", n.raw)
	}
	if strings.Contains(n.raw, "Saga/3") || strings.Contains(n.raw, "Private/4") {
		t.Fatalf("a book outside the grant leaked: %s", n.raw)
	}
}

// TestNextCommunityUnplaced: a next rail entry the caller's books can't be
// placed on (untagged, or tagged under a series named unlike the rail) does not
// stop the lookup: the series or folder step answers, with the community's next
// work attached without `local`.
func TestNextCommunityUnplaced(t *testing.T) {
	t.Parallel()
	e := newSagaEnv(t, true,
		&catalog.Book{RelPath: "Loose/1", ASIN: "B0ONE", IsFolder: true}, // untagged
		&catalog.Book{RelPath: "Loose/2", IsFolder: true},
		&catalog.Book{RelPath: "Chron/1", Series: "Saga Chronicles", SeriesIndex: 1, ASIN: "B0ONE"},
		&catalog.Book{RelPath: "Chron/2", Series: "Saga Chronicles", SeriesIndex: 2},
	)
	mkdirs(t, e.lib.Root, "Loose/1", "Loose/2", "Chron/1", "Chron/2")

	for from, want := range map[string]struct{ source, next string }{
		"Loose/1": {nextFolder, "Loose/2"},
		"Chron/1": {nextSeries, "Chron/2"},
	} {
		n := getNext(t, e.testEnv, e.url("next", from), e.adminTok)
		if n.Source != want.source || n.nextPath() != want.next || n.Book == nil || n.Book.RelPath != want.next ||
			n.Work == nil || n.Work.ID != "two" || n.Work.Local != nil {
			t.Fatalf("%s = %s, want %s %s with work two unplaced", from, n.raw, want.source, want.next)
		}
	}
}

// TestNextCommunityLast: the current work last on the rail does not end the
// series either - the rail can lag the library - so the local steps answer,
// with no community work.
func TestNextCommunityLast(t *testing.T) {
	t.Parallel()
	e := newSagaEnv(t, true, append(sagaBooks(),
		&catalog.Book{RelPath: "Saga/5", Series: "Saga", SeriesIndex: 5},
		&catalog.Book{RelPath: "Late/4", ASIN: "B0FOUR", IsFolder: true}, // untagged
		&catalog.Book{RelPath: "Late/5", IsFolder: true},
	)...)
	mkdirs(t, e.lib.Root, "Late/4", "Late/5")

	for from, want := range map[string]struct{ source, next string }{
		"Private/4": {nextSeries, "Saga/5"},
		"Late/4":    {nextFolder, "Late/5"},
	} {
		n := getNext(t, e.testEnv, e.url("next", from), e.adminTok)
		if n.Source != want.source || n.nextPath() != want.next || n.Work != nil {
			t.Fatalf("%s = %s, want %s %s without work", from, n.raw, want.source, want.next)
		}
	}
	// Nothing locally either: none, still without work.
	e = newSagaEnv(t, true, &catalog.Book{RelPath: "Only/4", ASIN: "B0FOUR", IsFolder: true})
	mkdirs(t, e.lib.Root, "Only/4")
	if n := getNext(t, e.testEnv, e.url("next", "Only/4"), e.adminTok); n.Source != nextNone || n.Next != nil || n.Work != nil {
		t.Fatalf("last with nothing local = %s", n.raw)
	}
}

func TestNextCommunityFallsThrough(t *testing.T) {
	t.Parallel()
	e := newSagaEnv(t, true,
		&catalog.Book{RelPath: "Down/1", Series: "Down", SeriesIndex: 1, ASIN: "B0DOWN"},
		&catalog.Book{RelPath: "Down/2", Series: "Down", SeriesIndex: 2},
		&catalog.Book{RelPath: "None/1", Series: "None", SeriesIndex: 1, ASIN: "B0NOMATCH"},
		&catalog.Book{RelPath: "None/2", Series: "None", SeriesIndex: 2},
	)
	// An upstream outage and an unmatched book both fall through to the local
	// series.
	for from, want := range map[string]string{"Down/1": "Down/2", "None/1": "None/2"} {
		if n := getNext(t, e.testEnv, e.url("next", from), e.adminTok); n.Source != nextSeries || n.nextPath() != want {
			t.Fatalf("%s = %s, want series %s", from, n.raw, want)
		}
	}
}

func TestNextSeries(t *testing.T) {
	t.Parallel()
	e := newSagaEnv(t, false,
		&catalog.Book{RelPath: "Saga/1", Series: "Saga", SeriesIndex: 1, ASIN: "B0ONE"},
		&catalog.Book{RelPath: "Other/1.5", Series: "Saga", SeriesIndex: 1.5},
		&catalog.Book{RelPath: "Saga/2", Series: "Saga", SeriesIndex: 2},
	)
	// Metadata off: the local series decides. Allowed: the admin's next is the
	// smallest later index.
	n := getNext(t, e.testEnv, e.url("next", "Saga/1"), e.adminTok)
	if n.Source != nextSeries || n.nextPath() != "Other/1.5" || n.Book == nil || n.Book.RelPath != "Other/1.5" || n.Work != nil {
		t.Fatalf("admin = %s", n.raw)
	}
	// Denied: Other/1.5 is outside the member's grant, so it is skipped.
	if n := getNext(t, e.testEnv, e.url("next", "Saga/1"), e.memberTok); n.nextPath() != "Saga/2" || strings.Contains(n.raw, "Other/") {
		t.Fatalf("member = %s", n.raw)
	}
	// The end of the series.
	if n := getNext(t, e.testEnv, e.url("next", "Saga/2"), e.adminTok); n.Source != nextSeries || n.Next != nil {
		t.Fatalf("end = %s", n.raw)
	}
}

// mkdirs creates folders (each holding an audio file) under root.
func mkdirs(t *testing.T, root string, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, d, "part.mp3"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNextFolder(t *testing.T) {
	t.Parallel()
	e := newSagaEnv(t, false,
		&catalog.Book{RelPath: "Saga/1", IsFolder: true},
		&catalog.Book{RelPath: "Saga/10", IsFolder: true},
		&catalog.Book{RelPath: "Loose/Part A", IsFolder: true},
		&catalog.Book{RelPath: "Alone/Only", IsFolder: true},
	)
	mkdirs(t, e.lib.Root, "Saga/1", "Saga/10", "Loose/Part A", "Alone/Only")
	// Saga/Extras holds no audio: a bare folder, never a book.
	if err := os.MkdirAll(filepath.Join(e.lib.Root, "Saga", "Extras"), 0o755); err != nil {
		t.Fatal(err)
	}

	// The next indexed book, in natural order; the bare Extras folder is not one
	// (the folder holds other indexed books, so a bare folder is not a book).
	n := getNext(t, e.testEnv, e.url("next", "Saga/1"), e.adminTok)
	if n.Source != nextFolder || n.nextPath() != "Saga/10" || n.Book == nil || n.Book.RelPath != "Saga/10" {
		t.Fatalf("indexed = %s", n.raw)
	}
	// Nothing else in the folder indexed and no audio after it: the current book
	// is indexed, so a bare folder after it is not offered (it may be a series or
	// author folder, which would strand the player).
	n = getNext(t, e.testEnv, e.url("next", "Loose/Part A"), e.adminTok)
	if n.Source != nextNone || n.Next != nil || n.Book != nil {
		t.Fatalf("unindexed = %s", n.raw)
	}
	// Alone in its folder: none.
	if n := getNext(t, e.testEnv, e.url("next", "Alone/Only"), e.adminTok); n.Source != nextNone || n.Next != nil || n.Book != nil {
		t.Fatalf("alone = %s", n.raw)
	}

	// A folder with audio no scan has reached yet (pending) is the next book,
	// before a later indexed one, with no book yet: the player opens it, which
	// indexes it (server#211).
	mkdirs(t, e.lib.Root, "Saga/2", "Loose/Part B")
	n = getNext(t, e.testEnv, e.url("next", "Saga/1"), e.adminTok)
	if n.Source != nextFolder || n.nextPath() != "Saga/2" || n.Book != nil {
		t.Fatalf("pending = %s", n.raw)
	}
	if n := getNext(t, e.testEnv, e.url("next", "Loose/Part A"), e.adminTok); n.nextPath() != "Loose/Part B" || n.Book != nil {
		t.Fatalf("pending after the only indexed book = %s", n.raw)
	}
	// Allowed: the member is granted Saga/1 and Saga/2, so the pending Saga/2 is
	// theirs to play next...
	if n := getNext(t, e.testEnv, e.url("next", "Saga/1"), e.memberTok); n.nextPath() != "Saga/2" || strings.Contains(n.raw, "Saga/10") {
		t.Fatalf("member = %s", n.raw)
	}
	// ...and once it is indexed, it comes with its book.
	if _, err := e.cat.UpsertBook(context.Background(), &catalog.Book{LibraryID: e.lib.ID, RelPath: "Saga/2", IsFolder: true,
		Title: "Saga/2", Format: "m4b", AddedAt: "2024-01-01T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	if n := getNext(t, e.testEnv, e.url("next", "Saga/1"), e.memberTok); n.nextPath() != "Saga/2" || n.Book == nil || strings.Contains(n.raw, "Saga/10") {
		t.Fatalf("member after Saga/2 is indexed = %s", n.raw)
	}
	// Denied: a pending folder outside the member's grant is never offered.
	mkdirs(t, e.lib.Root, "Saga/3")
	if n := getNext(t, e.testEnv, e.url("next", "Saga/2"), e.memberTok); n.Source != nextNone || strings.Contains(n.raw, "Saga/3") {
		t.Fatalf("member past their grant = %s", n.raw)
	}
}

// TestNextUnscannedNumberedSeries (server#254): a numbered series no scan has
// reached is walked book by book. Each book opened is indexed in turn, so the
// series knows only those, and at its end a pending folder after the book is
// the next one; once nothing pending follows, the series end stands, and an
// indexed book outside the series never takes its place. Denied: a pending
// folder outside the member's grant is never offered.
func TestNextUnscannedNumberedSeries(t *testing.T) {
	t.Parallel()
	e := newSagaEnv(t, false, &catalog.Book{RelPath: "Saga/1", IsFolder: true, Series: "Saga", SeriesIndex: 1})
	mkdirs(t, e.lib.Root, "Saga/1", "Saga/2", "Saga/3")
	index := func(rel string, pos float64) {
		t.Helper()
		if _, err := e.cat.UpsertBook(context.Background(), &catalog.Book{LibraryID: e.lib.ID, RelPath: rel, IsFolder: true,
			Series: "Saga", SeriesIndex: pos, Title: rel, Format: "m4b", AddedAt: "2024-01-01T00:00:00Z"}); err != nil {
			t.Fatal(err)
		}
	}
	walk := []struct {
		from, want string
		pos        float64
	}{{"Saga/1", "Saga/2", 2}, {"Saga/2", "Saga/3", 3}}
	for _, w := range walk {
		n := getNext(t, e.testEnv, e.url("next", w.from), e.adminTok)
		if n.nextPath() != w.want || n.Book != nil {
			t.Fatalf("after %s = %s, want the pending %s", w.from, n.raw, w.want)
		}
		index(w.want, w.pos) // the player opens it, which indexes it
	}
	// Denied: Saga/3 is outside the member's grant (Saga/1 and Saga/2).
	if n := getNext(t, e.testEnv, e.url("next", "Saga/2"), e.memberTok); n.Source != nextSeries || n.Next != nil || strings.Contains(n.raw, "Saga/3") {
		t.Fatalf("member at their grant's end = %s", n.raw)
	}
	// The end: nothing pending follows, and an indexed book outside the series
	// after it does not replace the series' answer.
	if _, err := e.cat.UpsertBook(context.Background(), &catalog.Book{LibraryID: e.lib.ID, RelPath: "Saga/4 Notes", IsFolder: true,
		Title: "Notes", Format: "m4b", AddedAt: "2024-01-01T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	mkdirs(t, e.lib.Root, "Saga/4 Notes")
	if n := getNext(t, e.testEnv, e.url("next", "Saga/3"), e.adminTok); n.Source != nextSeries || n.Next != nil {
		t.Fatalf("the series end = %s", n.raw)
	}
}

// At the end of a complete series, the pending folder that sorts next is
// offered only from the series' own folder: among an author's other books, or
// beside an indexed book outside the series, a new folder is not the series'
// next, and the series' end answers (server#254).
func TestNextSeriesEndPendingOnlyInTheSeriesFolder(t *testing.T) {
	t.Parallel()
	in := func(rel, series string, pos float64) *catalog.Book {
		return &catalog.Book{RelPath: rel, IsFolder: true, Title: rel, Series: series, SeriesIndex: pos, Format: "m4b", AddedAt: "2024-01-01T00:00:00Z"}
	}
	e := newSagaEnv(t, false,
		in("Arc/1", "Arc", 1), in("Arc/2", "Arc", 2), // the series folder
		in("Author/Arc 1", "The Arc", 1), in("Author/Arc 2", "The Arc", 2), in("Author/Standalone", "", 0),
		in("Mixed/1", "Mixed", 1), in("Mixed/2", "Mixed", 2), in("Mixed/0 Notes", "", 0))
	mkdirs(t, e.lib.Root, "Arc/1", "Arc/2", "Arc/3",
		"Author/Arc 1", "Author/Arc 2", "Author/Standalone", "Author/New Book",
		"Mixed/1", "Mixed/2", "Mixed/0 Notes", "Mixed/3")
	// Allowed: the series' folder holds only its books, so the pending one is next.
	if n := getNext(t, e.testEnv, e.url("next", "Arc/2"), e.adminTok); n.Source != nextFolder || n.nextPath() != "Arc/3" || n.Book != nil {
		t.Fatalf("series folder = %s, want the pending Arc/3", n.raw)
	}
	// Denied: an author's folder with another indexed book is no series folder.
	if n := getNext(t, e.testEnv, e.url("next", "Author/Arc 2"), e.adminTok); n.Source != nextSeries || n.Next != nil || strings.Contains(n.raw, "New Book") {
		t.Fatalf("author folder = %s, want the series end", n.raw)
	}
	// Denied: an indexed book outside the series sits beside them.
	if n := getNext(t, e.testEnv, e.url("next", "Mixed/2"), e.adminTok); n.Source != nextSeries || n.Next != nil {
		t.Fatalf("mixed folder = %s, want the series end", n.raw)
	}
}

// The pending folder after a book is found past a batch of folders that are no
// books (markPendingNext reads them a batch at a time, in name order, and stops
// at the batch holding one), and the first of two pending ones answers.
func TestNextFolderPendingPastABatch(t *testing.T) {
	t.Parallel()
	e := newSagaEnv(t, false, &catalog.Book{RelPath: "Many/01 Current", IsFolder: true})
	mkdirs(t, e.lib.Root, "Many/01 Current", "Many/24 Later", "Many/22 Next")
	for i := 2; i <= 21; i++ {
		if err := os.MkdirAll(filepath.Join(e.lib.Root, "Many", fmt.Sprintf("%02d Extras", i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	n := getNext(t, e.testEnv, e.url("next", "Many/01 Current"), e.adminTok)
	if n.Source != nextFolder || n.nextPath() != "Many/22 Next" || n.Book != nil {
		t.Fatalf("pending past a batch of bare folders = %s", n.raw)
	}
}

func TestNextErrors(t *testing.T) {
	t.Parallel()
	e := newSagaEnv(t, false, sagaBooks()...)
	for name, tc := range map[string]struct {
		url, token string
		want       int
	}{
		"bad library id":    {"/api/v1/libraries/abc/next?path=x", e.adminTok, http.StatusBadRequest},
		"missing path":      {"/api/v1/libraries/" + strconv.FormatInt(e.lib.ID, 10) + "/next", e.adminTok, http.StatusBadRequest},
		"outside the grant": {e.url("next", "Private/4"), e.memberTok, http.StatusForbidden},
		"unknown library":   {"/api/v1/libraries/999/next?path=x", e.adminTok, http.StatusNotFound},
		"no book there":     {e.url("next", "Nowhere/Book"), e.adminTok, http.StatusNotFound},
		"no library access": {"/api/v1/libraries/999/next?path=x", e.memberTok, http.StatusForbidden},
		"not signed in":     {e.url("next", "Saga/1"), "", http.StatusUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			if resp, body := e.do(t, "GET", tc.url, tc.token, ""); resp.StatusCode != tc.want {
				t.Fatalf("= %d %s, want %d", resp.StatusCode, body, tc.want)
			}
		})
	}
}

func TestNextBookCapability(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	if _, si := e.do(t, "GET", "/api/v1/server", "", ""); !strings.Contains(si, `"next_book":true`) {
		t.Fatalf("/server missing next_book: %s", si)
	}
}

// setMoreSeries gives the book at path its other series (a more_series list).
func setMoreSeries(t *testing.T, e *sagaEnv, path, list string) {
	t.Helper()
	if err := e.cat.EditBook(context.Background(), e.lib.ID, path, catalog.BookEdit{Set: map[string]string{catalog.FieldMoreSeries: list}}); err != nil {
		t.Fatal(err)
	}
}

// TestNextSeriesMemberships: the local step follows every series a book is in
// (catalog.NextInSeries, whose policy catalog's tests cover): when the main
// series has ended a series the book lists answers, and the grant narrows it
// (allowed and denied).
func TestNextSeriesMemberships(t *testing.T) {
	t.Parallel()
	e := newSagaEnv(t, false,
		&catalog.Book{RelPath: "Saga/1", Series: "Discworld", SeriesIndex: 8},         // City Watch 1 (list)
		&catalog.Book{RelPath: "Saga/2/Feet of Clay", Series: "Ankh", SeriesIndex: 1}, // City Watch 3 (list)
		&catalog.Book{RelPath: "Private/Men at Arms", Series: "City Watch", SeriesIndex: 2},
	)
	setMoreSeries(t, e, "Saga/1", `[{"name":"City Watch","position":1}]`)
	setMoreSeries(t, e, "Saga/2/Feet of Clay", `[{"name":"City Watch","position":3}]`)

	// Allowed: Discworld holds nothing after #8, so City Watch answers: Men at
	// Arms, #2 by its main series.
	n := getNext(t, e.testEnv, e.url("next", "Saga/1"), e.adminTok)
	if n.Source != nextSeries || n.nextPath() != "Private/Men at Arms" || n.Book == nil || n.Book.RelPath != "Private/Men at Arms" {
		t.Fatalf("admin = %s", n.raw)
	}
	// Denied: Men at Arms is outside the member's grant; Feet of Clay, City Watch
	// #3 through its list, is theirs.
	n = getNext(t, e.testEnv, e.url("next", "Saga/1"), e.memberTok)
	if n.Source != nextSeries || n.nextPath() != "Saga/2/Feet of Clay" || strings.Contains(n.raw, "Men at Arms") {
		t.Fatalf("member = %s", n.raw)
	}
}

// twoRailMetaserve serves a work "cur" (B0CUR) in two community series, Alpha
// and Beta (listed in that order), at #1 in each; a2 and b2 are #2 of each.
func twoRailMetaserve(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/lookup", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("asin") != "B0CUR" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"work":{"id":"cur","title":"Cur","authors":[]},"recording_id":""}`))
	})
	mux.HandleFunc("GET /api/v1/works/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") != "cur" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"id":"cur","title":"Cur","authors":[],"language":"en","series":[` +
			`{"id":"alpha","name":"Alpha","position":"1"},{"id":"beta","name":"Beta","position":"1"}],"recordings":[]}`))
	})
	mux.HandleFunc("GET /api/v1/series/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		name := map[string]string{"alpha": "Alpha", "beta": "Beta"}[id]
		if name == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"id":"` + id + `","name":"` + name + `","authors":[],"works":[` +
			`{"position":"1","work":{"id":"cur","title":"Cur","authors":[]}},` +
			`{"position":"2","work":{"id":"` + id[:1] + `2","title":"Two","authors":[]}}]}`))
	})
	mock := httptest.NewServer(mux)
	t.Cleanup(mock.Close)
	return mock
}

// narniaMetaserve serves The Silver Chair ("sc", B0SC) on two community rails:
// Narnia (chronological, where it is #6 and last) and Narnia (Publication),
// where it is #4 and The Horse and His Boy (#5), The Magician's Nephew (#6) and
// The Last Battle (#7) follow; the first two are earlier chronologically.
func narniaMetaserve(t *testing.T) *httptest.Server {
	t.Helper()
	entries := func(works ...string) string {
		var parts []string
		for i, w := range works {
			if w != "" {
				parts = append(parts, `{"position":"`+strconv.Itoa(i+1)+`","work":{"id":"`+w+`","title":"`+w+`","authors":[]}}`)
			}
		}
		return strings.Join(parts, ",")
	}
	rails := map[string]string{
		"chrono": `{"id":"chrono","name":"Narnia","authors":[],"works":[` + entries("mn", "lww", "hhb", "pc", "vdt", "sc") + `]}`,
		"pub":    `{"id":"pub","name":"Narnia (Publication)","authors":[],"works":[` + entries("lww", "pc", "vdt", "sc", "hhb", "mn", "lb") + `]}`,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/lookup", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("asin") != "B0SC" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"work":{"id":"sc","title":"The Silver Chair","authors":[]},"recording_id":""}`))
	})
	mux.HandleFunc("GET /api/v1/works/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") != "sc" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"id":"sc","title":"The Silver Chair","authors":[],"language":"en","series":[` +
			`{"id":"chrono","name":"Narnia","position":"6"},{"id":"pub","name":"Narnia (Publication)","position":"4"}],"recordings":[]}`))
	})
	mux.HandleFunc("GET /api/v1/series/{id}", func(w http.ResponseWriter, r *http.Request) {
		body, ok := rails[r.PathValue("id")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(body))
	})
	mock := httptest.NewServer(mux)
	t.Cleanup(mock.Close)
	return mock
}

// TestNextCommunityPassesOverStepsBack: the chronological rail has ended, so the
// publication rail decides, with its first later entry that doesn't loop back
// chronologically: The Last Battle, passing over The Horse and His Boy, which the
// caller owns and which is placed. The answer is the entry NextRail chose, read
// off the placed rails, not that rail's plain next entry (the owned The Horse and
// His Boy); without The Last Battle owned it rides along unplaced beside the
// local step, which passes over the same steps back and ends numbered.
func TestNextCommunityPassesOverStepsBack(t *testing.T) {
	t.Parallel()
	for name, ownLast := range map[string]bool{"owned: community": true, "unowned: the local series ends": false} {
		t.Run(name, func(t *testing.T) {
			books := []*catalog.Book{
				{RelPath: "Narnia/6 The Silver Chair", Series: "Narnia", SeriesIndex: 6, ASIN: "B0SC", IsFolder: true},
				{RelPath: "Narnia/3 The Horse and His Boy", Series: "Narnia", SeriesIndex: 3},
			}
			if ownLast {
				books = append(books, &catalog.Book{RelPath: "Narnia/7 The Last Battle", Series: "Narnia (Publication)", SeriesIndex: 7})
			}
			e := newLibraryEnv(t, narniaMetaserve(t), true, books...)
			mkdirs(t, e.lib.Root, "Narnia/6 The Silver Chair")
			setMoreSeries(t, e, "Narnia/6 The Silver Chair", `[{"name":"Narnia (Publication)","position":4}]`)
			setMoreSeries(t, e, "Narnia/3 The Horse and His Boy", `[{"name":"Narnia (Publication)","position":5}]`)
			n := getNext(t, e.testEnv, e.url("next", "Narnia/6 The Silver Chair"), e.adminTok)
			if n.Work == nil || n.Work.ID != "lb" {
				t.Fatalf("work = %s, want lb", n.raw)
			}
			if ownLast {
				if n.Source != nextCommunity || n.nextPath() != "Narnia/7 The Last Battle" || n.Work.Local == nil ||
					n.Book == nil || n.Book.RelPath != "Narnia/7 The Last Battle" {
					t.Fatalf("= %s, want community The Last Battle", n.raw)
				}
				return
			}
			if n.Source != nextSeries || n.Next != nil || n.Work.Local != nil {
				t.Fatalf("= %s, want the series ended with lb unplaced", n.raw)
			}
		})
	}
}

// TestNextCommunityRails: the rails of a book in several community series are
// taken in the book's own order (meta.NextRail, whose policy meta's tests cover;
// here a rail named like a listed series comes before the envelope's first), and
// the first with a next entry decides: its entry answers when it is the caller's
// book, and when it isn't, a later rail's placed entry doesn't jump the series -
// the local steps answer (the main series continuing locally, Discworld #8 to
// #10 with #9 unowned) with that entry beside them, without `local`.
func TestNextCommunityRails(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		series, more string   // the current book's main series (at #1) and list
		owned        []string // the #2 books held: "Alpha", "Beta"
		third        bool     // a local Beta #3, on no rail
		source, next string
		work         string
	}{
		"a listed series' rail first":   {"Gamma", `[{"name":"Beta","position":1}]`, []string{"Alpha", "Beta"}, false, nextCommunity, "B/2", "b2"},
		"the first placed rail decides": {"Alpha", "", []string{"Alpha", "Beta"}, false, nextCommunity, "A/2", "a2"},
		// Beta decides with b2, unowned: Alpha's placed a2 doesn't answer; the
		// main series continues locally at #3.
		"unplaced: the local series continues": {"Beta", "", []string{"Alpha"}, true, nextSeries, "B/3", "b2"},
		"none placed: the first's work":        {"Beta", `[{"name":"Alpha","position":1}]`, nil, false, nextNone, "", "b2"},
	} {
		t.Run(name, func(t *testing.T) {
			books := []*catalog.Book{{RelPath: "X/cur", Series: tc.series, SeriesIndex: 1, ASIN: "B0CUR", IsFolder: true}}
			owned := map[string]string{} // series -> the path of its #2
			for _, s := range tc.owned {
				owned[s] = s[:1] + "/2"
				books = append(books, &catalog.Book{RelPath: owned[s], Series: s + " Shelf", SeriesIndex: 2})
			}
			if tc.third {
				books = append(books, &catalog.Book{RelPath: "B/3", Series: tc.series, SeriesIndex: 3})
			}
			e := newLibraryEnv(t, twoRailMetaserve(t), true, books...)
			mkdirs(t, e.lib.Root, "X/cur")
			if tc.more != "" {
				setMoreSeries(t, e, "X/cur", tc.more)
			}
			// The #2 books are in the rails' series through their lists, so the
			// rails place them there.
			for s, path := range owned {
				setMoreSeries(t, e, path, `[{"name":"`+s+`","position":2}]`)
			}
			n := getNext(t, e.testEnv, e.url("next", "X/cur"), e.adminTok)
			if n.Source != tc.source || n.nextPath() != tc.next || n.Work == nil || n.Work.ID != tc.work {
				t.Fatalf("= %s, want %s %q with work %s", n.raw, tc.source, tc.next, tc.work)
			}
			if (tc.source == nextCommunity) != (n.Work.Local != nil) || (tc.next != "" && (n.Book == nil || n.Book.RelPath != tc.next)) {
				t.Fatalf("local/book do not match next: %s", n.raw)
			}
		})
	}
}

// Favouriting a book no scan has reached yet (a pending folder) indexes it, as
// opening it would, so it shows on Favourites at once; a folder that is no
// book is still a favourite, and nothing is indexed for it (server#211).
func TestFavouriteIndexesPendingBook(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	root := t.TempDir()
	copyFixture(t, root, cradlePart, "Author/New/01.m4b")
	if err := os.MkdirAll(filepath.Join(root, "Author", "Empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	lib, err := e.cat.CreateLibrary(ctx, catalog.Library{Name: "Fresh", Root: root})
	if err != nil {
		t.Fatal(err)
	}
	tok := adminSession(t, e)
	for _, p := range []string{"Author/New", "Author/Empty"} {
		if resp, body := e.do(t, "POST", bookURL(lib.ID, "favourites", p), tok, ""); resp.StatusCode != http.StatusCreated {
			t.Fatalf("favourite %s = %d %s", p, resp.StatusCode, body)
		}
	}
	if b, err := e.cat.GetBookByPath(ctx, lib.ID, "Author/New"); err != nil || b.RelPath != "Author/New" {
		t.Fatalf("favourited pending book not indexed: %v %v", b, err)
	}
	if _, err := e.cat.GetBookByPath(ctx, lib.ID, "Author/Empty"); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("a folder that is no book: %v, want none indexed", err)
	}
	_, body := e.do(t, "GET", "/api/v1/me/favourites", tok, "")
	if !strings.Contains(body, "Author/New") || !strings.Contains(body, "Author/Empty") {
		t.Fatalf("favourites = %s", body)
	}
}

// Favouriting a disc folder of a joined book no scan has reached indexes the
// book only for a caller whose grant covers the book: an admin's does; a
// listener granted only that disc (a share made before the join) still saves
// the favourite, and nothing above their grant is read.
func TestFavouriteIndexesOnlyWithinScope(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	adminTok, memberTok, memberID := adminAndMember(t, e)
	root := t.TempDir()
	copyFixture(t, root, cradlePart, "A/Book/CD1/01.m4b")
	copyFixture(t, root, cradlePart, "A/Book/CD2/01.m4b")
	lib, err := e.cat.CreateLibrary(ctx, catalog.Library{Name: "Main", Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.cat.SetFolderOverride(ctx, lib.ID, "A/Book", catalog.OverrideBook); err != nil {
		t.Fatal(err)
	}
	share, _ := e.cat.CreateShare(ctx, catalog.Share{Name: "Disc one"})
	if err := e.cat.AddSharePath(ctx, share.ID, catalog.PathRule{LibraryID: lib.ID, Path: "A/Book/CD1"}); err != nil {
		t.Fatal(err)
	}
	if err := e.cat.GrantShare(ctx, memberID, share.ID); err != nil {
		t.Fatal(err)
	}

	// Denied: the member's favourite is saved, the book above it never read.
	if resp, body := e.do(t, "POST", bookURL(lib.ID, "favourites", "A/Book/CD1"), memberTok, ""); resp.StatusCode != http.StatusCreated {
		t.Fatalf("member favourite = %d %s", resp.StatusCode, body)
	}
	if _, err := e.cat.GetBookByPath(ctx, lib.ID, "A/Book"); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("a listener's favourite indexed the book above their grant: %v", err)
	}
	if _, body := e.do(t, "GET", "/api/v1/me/favourites", memberTok, ""); !strings.Contains(body, "A/Book/CD1") {
		t.Fatalf("member favourites = %s", body)
	}

	// Allowed: the admin's favourite of the same disc reads the joined book.
	if resp, body := e.do(t, "POST", bookURL(lib.ID, "favourites", "A/Book/CD1"), adminTok, ""); resp.StatusCode != http.StatusCreated {
		t.Fatalf("admin favourite = %d %s", resp.StatusCode, body)
	}
	if b, err := e.cat.GetBookByPath(ctx, lib.ID, "A/Book"); err != nil || b.RelPath != "A/Book" {
		t.Fatalf("admin favourite of a disc didn't index its book: %v %v", b, err)
	}
}

// A favourite's on-demand read runs detached from the request: the POST answers
// once favouriteWait has passed, and the read still goes on and is saved, never
// cut off with the request.
func TestFavouriteIndexOutlastsTheRequest(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	root := t.TempDir()
	copyFixture(t, root, cradlePart, "Author/New/01.m4b")
	lib, err := e.cat.CreateLibrary(ctx, catalog.Library{Name: "Fresh", Root: root})
	if err != nil {
		t.Fatal(err)
	}
	e.api.favouriteWait = 20 * time.Millisecond
	release, finished := make(chan struct{}), make(chan error, 1)
	index := e.api.indexPath
	e.api.indexPath = func(ctx context.Context, lib catalog.Library, rel string, allow func(string) bool, background bool) (*catalog.Book, error) {
		if !background {
			t.Error("favourite read did not use its background worker")
		}
		<-release // a slow share
		b, err := index(ctx, lib, rel, allow, background)
		finished <- err
		return b, err
	}
	tok := adminSession(t, e)
	if resp, body := e.do(t, "POST", bookURL(lib.ID, "favourites", "Author/New"), tok, ""); resp.StatusCode != http.StatusCreated {
		t.Fatalf("favourite = %d %s", resp.StatusCode, body)
	}
	close(release)
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("the read after the request ended: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the read never finished")
	}
	if b, err := e.cat.GetBookByPath(ctx, lib.ID, "Author/New"); err != nil || b.RelPath != "Author/New" {
		t.Fatalf("favourited pending book not saved after the request: %v %v", b, err)
	}
}

// TestWorkRuleFollowsRecordedMatch (server#412, server#375): /meta and /next
// answer about a book's recorded community match when it names another work
// than the book's ASIN, or when the book has no identifier (a console-matched
// LibriVox download), and an outage on the ASIN serves the match's answer.
func TestWorkRuleFollowsRecordedMatch(t *testing.T) {
	t.Parallel()
	e := newSagaEnv(t, true,
		// Matched by hand to work one, with no identifier: the Yearsley Alice
		// (server#412's live repro).
		&catalog.Book{RelPath: "Saga/1 Yearsley", Series: "Saga", SeriesIndex: 1, Narrator: "Yearsley"},
		// Two recordings of work two: Klett's sorts first.
		&catalog.Book{RelPath: "Saga/2 Klett", Series: "Saga", SeriesIndex: 2, Narrator: "Klett", ASIN: "B0TWO"},
		&catalog.Book{RelPath: "Saga/2 Yearsley", Series: "Saga", SeriesIndex: 2, Narrator: "Yearsley"},
		// Its ASIN is work one's, its recorded match work three.
		&catalog.Book{RelPath: "Rematched", ASIN: "B0ONE"},
		// Its ASIN's lookup fails; its recorded match is work one.
		&catalog.Book{RelPath: "Outage", ASIN: "B0DOWN"},
	)
	anchorMatch(t, e.testEnv, e.lib.ID, "Saga/1 Yearsley", "one", "")
	anchorMatch(t, e.testEnv, e.lib.ID, "Saga/2 Yearsley", "two", "")
	anchorMatch(t, e.testEnv, e.lib.ID, "Rematched", "three", "")
	anchorMatch(t, e.testEnv, e.lib.ID, "Outage", "one", "")
	metaWork := func(path string) string {
		t.Helper()
		resp, body := e.do(t, "GET", e.url("meta", path), e.adminTok, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("meta %s = %d %s", path, resp.StatusCode, body)
		}
		var env struct {
			Work *struct {
				ID string `json:"id"`
			} `json:"work"`
		}
		if err := json.Unmarshal([]byte(body), &env); err != nil || env.Work == nil {
			t.Fatalf("meta %s = %s", path, body)
		}
		return env.Work.ID
	}

	// The no-identifier book: its match's rail, and the next work read by its
	// narrator, not the series numbering's first copy.
	n := getNext(t, e.testEnv, e.url("next", "Saga/1 Yearsley"), e.adminTok)
	if n.Source != nextCommunity || n.nextPath() != "Saga/2 Yearsley" || n.Work == nil || n.Work.ID != "two" {
		t.Fatalf("next after the matched Alice = %s, want Yearsley's work two", n.raw)
	}
	// A rematched book: /meta and /next follow the match (work three), not
	// the ASIN's work one.
	if got := metaWork("Rematched"); got != "three" {
		t.Fatalf("meta of a rematched book = %q, want the recorded work three", got)
	}
	if n := getNext(t, e.testEnv, e.url("next", "Rematched"), e.adminTok); n.Work == nil || n.Work.ID != "four" {
		t.Fatalf("next after a rematched book = %s, want work four", n.raw)
	}
	// The ASIN's lookup failing: the recorded match answers, 200 not 502.
	if got := metaWork("Outage"); got != "one" {
		t.Fatalf("meta during an outage = %q, want the recorded work one", got)
	}
	// A book whose recorded match agrees with its ASIN keeps the ASIN's
	// answer (and its recording); one with no match keeps its ASIN's.
	anchorMatch(t, e.testEnv, e.lib.ID, "Saga/2 Klett", "two", "")
	if got := metaWork("Saga/2 Klett"); got != "two" {
		t.Fatalf("meta of an agreeing match = %q", got)
	}
}
