package upcoming

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/meta"
)

// wimpy is a community series "Diary of a Wimpy Kid" (id "wimpy") of works w7
// (2012), w8 "Hard Luck" (dated date) and w9 (2014), every work listing it.
func (f *fixture) wimpy(date string) {
	rec := &meta.SeriesRecord{ID: "wimpy", Name: "Diary of a Wimpy Kid", Members: []meta.SeriesMember{
		{WorkID: "w7", Position: "7", Title: "The Third Wheel", ReleaseDate: "2012"},
		{WorkID: "w8", Position: "8", Title: "Hard Luck", ReleaseDate: date},
		{WorkID: "w9", Position: "9", Title: "The Long Haul", ReleaseDate: "2014"},
	}}
	for _, m := range rec.Members {
		f.md.workRefs[m.WorkID] = []meta.SeriesRef{{ID: "wimpy", Name: "Diary of a Wimpy Kid"}}
	}
	f.md.series["wimpy"] = rec
}

// plain indexes a book of series with title and position pos (0 for none),
// with no identifier and no match: one only its title or position can place.
func (f *fixture) plain(t *testing.T, lib *catalog.Library, path, title, series string, pos float64) {
	t.Helper()
	f.plainBy(t, lib, path, title, series, pos, "A")
}

// plainBy is plain with the book's author credit.
func (f *fixture) plainBy(t *testing.T, lib *catalog.Library, path, title, series string, pos float64, author string) {
	t.Helper()
	if _, err := f.cat.UpsertBook(context.Background(), &catalog.Book{LibraryID: lib.ID, RelPath: path, Title: title,
		Author: author, Series: series, SeriesIndex: pos, AddedAt: "2020-01-01"}); err != nil {
		t.Fatal(err)
	}
}

// listed is the works List gives a caller within scopes.
func (f *fixture) listed(t *testing.T, scopes ...catalog.Scope) []string {
	t.Helper()
	ans, err := List(context.Background(), f.cat, scopes, func(id string) string { return id }, 90, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, it := range ans.Items {
		out = append(out, it.Work.ID)
	}
	return out
}

// A work one library holds by title or by position alone is not missing
// through the same series in another library the caller sees (server#678):
// library A files "Hard Luck (Book 8)" with no identifier, no match (and in
// the second case only a series number), so its series resolves to nothing of
// its own; B holds 7 and 9, so lacks 8. A caller seeing both has 8; one
// seeing B alone still lacks it; one seeing A alone has no items.
func TestListHeldElsewhereByTitleOrPosition(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, title string
		pos         float64
	}{
		{"title", "Diary of a Wimpy Kid: Hard Luck (Book 8)", 0},
		{"position", "Untitled audiobook", 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.wimpy("2013")
			a := f.lib
			b := f.library(t, "B")
			f.plain(t, a, "Wimpy/8", tc.title, "Diary of a Wimpy Kid", tc.pos)
			f.book(t, b, "Diary of a Wimpy Kid", 7, "A7", "w7")
			f.book(t, b, "Diary of a Wimpy Kid", 9, "A9", "w9")
			if err := f.run(t); err != nil {
				t.Fatal(err)
			}
			inA := catalog.Scope{LibraryID: a.ID, AllowAll: true}
			inB := catalog.Scope{LibraryID: b.ID, AllowAll: true}
			// Allowed: the copy in A is in scope, so 8 is not missing.
			if got := f.listed(t, inA, inB); len(got) != 0 {
				t.Fatalf("seeing both libraries: listed %v, want none", got)
			}
			// Not held: B alone lacks 8.
			if got := f.listed(t, inB); !slices.Equal(got, []string{"w8"}) {
				t.Fatalf("seeing B alone: listed %v, want w8", got)
			}
			// A's series has no community series of its own: no items there.
			if got := f.listed(t, inA); len(got) != 0 {
				t.Fatalf("seeing A alone: listed %v, want none", got)
			}
			// A path grant in A that leaves the book out holds nothing.
			other := catalog.Scope{LibraryID: a.ID, Paths: []string{"Elsewhere"}}
			if got := f.listed(t, other, inB); !slices.Equal(got, []string{"w8"}) {
				t.Fatalf("A's book out of the grant: listed %v, want w8", got)
			}
			// The book removed holds nothing at once, and the next run forgets it.
			if err := f.cat.DeleteBookAt(context.Background(), a.ID, "Wimpy/8"); err != nil {
				t.Fatal(err)
			}
			if got := f.listed(t, inA, inB); !slices.Equal(got, []string{"w8"}) {
				t.Fatalf("after the copy went: listed %v, want w8", got)
			}
			if err := f.run(t); err != nil {
				t.Fatal(err)
			}
			if held, err := f.cat.UpcomingHeldAll(context.Background()); err != nil || len(held) != 0 {
				t.Fatalf("held after the copy went = %+v, %v; want none", held, err)
			}
		})
	}
}

// A book with no series number holds the volume its title states (server#679),
// until it is in a second series: the title doesn't say which counts it.
func TestRunnerTitlePositionHolds(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.wimpy("2013")
	f.book(t, f.lib, "Diary of a Wimpy Kid", 7, "A7", "w7")
	f.plain(t, f.lib, "Wimpy/8", "Untitled (Book Eight)", "Diary of a Wimpy Kid", 0)
	in := catalog.Scope{LibraryID: f.lib.ID, AllowAll: true}
	if err := f.run(t); err != nil {
		t.Fatal(err)
	}
	if got := f.listed(t, in); !slices.Equal(got, []string{"w9"}) {
		t.Fatalf("in one series: listed %v, want w9", got)
	}
	if err := f.cat.EditBook(context.Background(), f.lib.ID, "Wimpy/8", catalog.BookEdit{
		Set: map[string]string{catalog.FieldMoreSeries: `[{"name":"Another","position":0}]`}}); err != nil {
		t.Fatal(err)
	}
	if err := f.run(t); err != nil {
		t.Fatal(err)
	}
	if got := f.listed(t, in); !slices.Equal(got, []string{"w8"}) {
		t.Fatalf("in two series: listed %v, want w8", got)
	}
}

// A book whose number an admin cleared holds no volume by its title's, so that
// volume is missing again at the next run, until the edit is reverted.
func TestRunnerClearedNumberHoldsNothing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.wimpy("2013")
	f.book(t, f.lib, "Diary of a Wimpy Kid", 7, "A7", "w7")
	f.plain(t, f.lib, "Wimpy/8", "Untitled (Book Eight)", "Diary of a Wimpy Kid", 8)
	for _, step := range []struct {
		name string
		edit catalog.BookEdit
		want string
	}{
		{"cleared", catalog.BookEdit{Set: map[string]string{catalog.FieldSeriesIndex: ""}}, "w8"},
		{"reverted", catalog.BookEdit{Revert: []string{catalog.FieldSeriesIndex}}, "w9"},
		{"blanked by a match", catalog.BookEdit{Set: map[string]string{catalog.FieldSeriesIndex: ""}, Source: catalog.SourceCommunity}, "w9"},
	} {
		if err := f.cat.EditBook(context.Background(), f.lib.ID, "Wimpy/8", step.edit); err != nil {
			t.Fatal(err)
		}
		if err := f.run(t); err != nil {
			t.Fatal(err)
		}
		if got := f.listed(t, catalog.Scope{LibraryID: f.lib.ID, AllowAll: true}); !slices.Equal(got, []string{step.want}) {
			t.Fatalf("%s: listed %v, want %s", step.name, got, step.want)
		}
	}
}

// A title's number that differs from its known work's place (a publisher
// counting otherwise) proves nothing of the series: a copy elsewhere still holds
// the work its title names there, and none by its position.
func TestListHeldElsewhereTitleNumberedOtherwise(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		title string
		pos   float64
		want  []string
	}{
		{"Diary of a Wimpy Kid: Hard Luck", 0, nil},
		{"Untitled audiobook", 8, []string{"w8"}},
		{"Untitled (Book 8)", 0, []string{"w8"}},
	} {
		f := newFixture(t)
		f.wimpy("2013")
		a, b := f.lib, f.library(t, "B")
		f.plain(t, a, "Wimpy/8", tc.title, "Diary of a Wimpy Kid", tc.pos)
		for n, title := range map[string]string{"7": "The Third Wheel (Book 6)", "9": "The Long Haul (Book 9)"} {
			if _, err := f.cat.UpsertBook(context.Background(), &catalog.Book{LibraryID: b.ID, RelPath: "Wimpy/" + n, Title: title,
				Author: "A", Series: "Diary of a Wimpy Kid", ASIN: "A" + n, AddedAt: "2020-01-01"}); err != nil {
				t.Fatal(err)
			}
			f.md.works["A"+n] = "w" + n
		}
		if err := f.run(t); err != nil {
			t.Fatal(err)
		}
		both := []catalog.Scope{{LibraryID: a.ID, AllowAll: true}, {LibraryID: b.ID, AllowAll: true}}
		if got := f.listed(t, both...); !slices.Equal(got, tc.want) {
			t.Errorf("%q at %v: listed %v, want %v", tc.title, tc.pos, got, tc.want)
		}
	}
}

// A community series another library's books are filed in at no number
// shows nothing of how it counts: a book elsewhere still holds its titled work
// there, but none by its position alone.
func TestListHeldElsewhereUnnumbered(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, title string
		pos         float64
		want        []string
	}{
		{"title", "Diary of a Wimpy Kid: Hard Luck (Book 8)", 0, nil},
		{"position", "Untitled audiobook", 8, []string{"w8"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.wimpy("2013")
			a := f.lib
			b := f.library(t, "B")
			f.plain(t, a, "Wimpy/8", tc.title, "Diary of a Wimpy Kid", tc.pos)
			for _, n := range []int{7, 9} {
				asin := fmt.Sprintf("A%d", n)
				if _, err := f.cat.UpsertBook(context.Background(), &catalog.Book{LibraryID: b.ID,
					RelPath: fmt.Sprintf("Wimpy/%d", n), Title: fmt.Sprintf("Wimpy %d", n), Author: "A",
					Series: "Diary of a Wimpy Kid", ASIN: asin, AddedAt: "2020-01-01"}); err != nil {
					t.Fatal(err)
				}
				f.md.works[asin] = fmt.Sprintf("w%d", n)
			}
			if err := f.run(t); err != nil {
				t.Fatal(err)
			}
			if got := f.listed(t, catalog.Scope{LibraryID: b.ID, AllowAll: true}); !slices.Equal(got, []string{"w8"}) {
				t.Fatalf("seeing B alone: listed %v, want w8", got)
			}
			both := []catalog.Scope{{LibraryID: a.ID, AllowAll: true}, {LibraryID: b.ID, AllowAll: true}}
			if got := f.listed(t, both...); !slices.Equal(got, tc.want) {
				t.Fatalf("seeing both libraries: listed %v, want %v", got, tc.want)
			}
		})
	}
}

// A local series placed on another library's community series by its name
// alone holds there only by an author the two share: a same-named series by
// someone else hides no release, a credit written another way still holds.
func TestListHeldElsewhereNeedsAnAuthorInCommon(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, author, other string
		want                []string
	}{
		{"another author", "A", "Someone Else", []string{"w8"}},
		{"same author, other credit", "Kinney, Jeff", "Jeff Kinney", nil},
		{"co-written credit", "Jeff Kinney", "Jeff Kinney & Some One", nil},
		{"decomposed accent", "García Márquez, Gabriel", "Gabriel Garci\u0301a Ma\u0301rquez", nil},
		{"no author", "A", "", []string{"w8"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.wimpy("2013")
			a := f.lib
			b := f.library(t, "B")
			f.plainBy(t, a, "Wimpy/8", "Untitled audiobook", "Diary of a Wimpy Kid", 8, tc.other)
			for _, n := range []float64{7, 9} {
				f.bookBy(t, b, "Diary of a Wimpy Kid", n, fmt.Sprintf("A%v", n), fmt.Sprintf("w%v", n), tc.author)
			}
			if err := f.run(t); err != nil {
				t.Fatal(err)
			}
			both := []catalog.Scope{{LibraryID: a.ID, AllowAll: true}, {LibraryID: b.ID, AllowAll: true}}
			if got := f.listed(t, both...); !slices.Equal(got, tc.want) {
				t.Fatalf("listed %v, want %v", got, tc.want)
			}
		})
	}
}

// A release the server holds by title in another library is marked without a
// word (server#678); without that copy it is announced.
func TestRunnerTitleHeldReleaseNotAnnounced(t *testing.T) {
	t.Parallel()
	for _, copyHeld := range []bool{true, false} {
		f := newFixture(t)
		f.wimpy("2026-11-12") // a preorder on the first run
		f.book(t, f.lib, "Diary of a Wimpy Kid", 7, "A7", "w7")
		if err := f.run(t); err != nil {
			t.Fatal(err)
		}
		if copyHeld {
			f.plain(t, f.library(t, "Other"), "Wimpy/Hard Luck", "Hard Luck - Diary of a Wimpy Kid, Book 8",
				"Diary of a Wimpy Kid", 0)
		}
		f.clock = time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
		if err := f.run(t); err != nil {
			t.Fatal(err)
		}
		want := []string{"w8"}
		if copyHeld {
			want = nil
		}
		if got := f.announcedIDs(); !slices.Equal(got, want) {
			t.Fatalf("copy held %v: announced %v, want %v", copyHeld, got, want)
		}
	}
}

// A run keeps upcoming_held for a database the job filled before the table
// existed: the first run after the upgrade writes the holds of a series whose
// items come out as stored, and a later unchanged run writes nothing.
func TestRunnerHeldWrittenForUnchangedItems(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	f.wimpy("2013")
	f.book(t, f.lib, "Diary of a Wimpy Kid", 7, "A7", "w7")
	f.plain(t, f.lib, "Wimpy/8", "Diary of a Wimpy Kid: Hard Luck (Book 8)", "Diary of a Wimpy Kid", 0)
	if err := f.run(t); err != nil {
		t.Fatal(err)
	}
	// The table as an upgraded database has it: empty.
	if _, err := f.db.ExecContext(ctx, `DELETE FROM upcoming_held`); err != nil {
		t.Fatal(err)
	}
	f.clock = f.clock.Add(time.Hour)
	if err := f.r.RunOnce(ctx, false); err != nil {
		t.Fatal(err)
	}
	held, err := f.cat.UpcomingHeldAll(ctx)
	if err != nil || len(held) != 1 || held[0].Path != "Wimpy/8" || held[0].WorkID != "w8" {
		t.Fatalf("held = %+v, %v; want Wimpy/8 holding w8", held, err)
	}
}

// A book placed by its position alone holds nothing on a community series that
// numbers its local series otherwise (numberedAlike): the local "Dune" is two
// community series of that name, Herbert's six and one counting the whole
// universe (where Dune itself is 7), so its untagged book 4 is God Emperor of
// Dune, not that series' 4 (Paul of Dune), which the local Heroes of Dune
// still lacks; the same holds for another library's "Dune" placed on them.
func TestRunnerPositionHoldsNothingOnAnotherNumbering(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.md.series["dune"] = &meta.SeriesRecord{ID: "dune", Name: "Dune", Members: []meta.SeriesMember{
		{WorkID: "d1", Position: "1", Title: "Dune", ReleaseDate: "1965"},
		{WorkID: "d2", Position: "2", Title: "Dune Messiah", ReleaseDate: "1969"},
		{WorkID: "d4", Position: "4", Title: "God Emperor of Dune", ReleaseDate: "1981"},
	}}
	f.md.series["dune-all"] = &meta.SeriesRecord{ID: "dune-all", Name: "Dune", Members: []meta.SeriesMember{
		{WorkID: "paul", Position: "4", Title: "Paul of Dune", ReleaseDate: "2008"},
		{WorkID: "d1", Position: "7", Title: "Dune", ReleaseDate: "1965"},
	}}
	f.md.series["heroes"] = &meta.SeriesRecord{ID: "heroes", Name: "Heroes of Dune", Members: []meta.SeriesMember{
		{WorkID: "h1", Position: "1", Title: "Paul of Dune", ReleaseDate: "2008"},
		{WorkID: "paul", Position: "2", Title: "Paul of Dune", ReleaseDate: "2008"},
		{WorkID: "h3", Position: "3", Title: "The Winds of Dune", ReleaseDate: "2009"},
	}}
	f.md.workRefs["d1"] = []meta.SeriesRef{{ID: "dune", Name: "Dune"}, {ID: "dune-all", Name: "Dune"}}
	for _, w := range []string{"h1", "h3"} {
		f.md.workRefs[w] = []meta.SeriesRef{{ID: "heroes", Name: "Heroes of Dune"}}
	}
	f.book(t, f.lib, "Dune", 1, "D1", "d1")
	f.plain(t, f.lib, "Dune/God Emperor", "Untitled audiobook", "Dune", 4)
	f.book(t, f.lib, "Heroes of Dune", 1, "H1", "h1")
	f.book(t, f.lib, "Heroes of Dune", 3, "H3", "h3")
	other := f.library(t, "Other")
	f.plain(t, other, "Dune/4", "Untitled audiobook", "Dune", 4)
	if err := f.run(t); err != nil {
		t.Fatal(err)
	}
	held, err := f.cat.UpcomingHeldAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, h := range held {
		got = append(got, fmt.Sprintf("%d:%s:%s", h.LibraryID, h.Path, h.WorkID))
	}
	want := []string{fmt.Sprintf("%d:Dune/God Emperor:d4", f.lib.ID), fmt.Sprintf("%d:Dune/4:d4", other.ID)}
	if !slices.Equal(got, want) {
		t.Fatalf("held = %v, want %v", got, want)
	}
	both := []catalog.Scope{{LibraryID: f.lib.ID, AllowAll: true}, {LibraryID: other.ID, AllowAll: true}}
	if got := f.listed(t, both...); !slices.Contains(got, "paul") {
		t.Fatalf("listed %v, want paul (Heroes of Dune 2) still missing", got)
	}
}
