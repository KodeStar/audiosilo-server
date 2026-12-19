package upcoming

import (
	"context"
	"slices"
	"testing"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/meta"
)

// Two credits share a person, not words that happen to make up a name.
func TestCreditPeople(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"J.K. Rowling", "J. K. Rowling", true},
		{"J.K. Rowling", "Rowling, JK", true},
		{"Kinney, Jeff", "Jeff Kinney", true},
		{"Jeff Kinney", "Jeff Kinney & Some One", true},
		{"Matt Dinniman & One Translator", "Matt Dinniman and Another Translator", true},
		{"Arthur Clarke", "Arthur C. Clarke", true},
		{"Homer", "Homer & Emily Wilson", true},
		{"Neil Gaiman", "Terry Pratchett/Neil Gaiman", true},
		{"Bob Kinney", "Jeff Smith, Bob Kinney, Homer", true},
		{"Gabriel García Márquez", "Gabriel Garci\u0301a Ma\u0301rquez", true},
		{"Vonnegut, Kurt, Jr.", "Kurt Vonnegut", true},

		{"Jeff Kinney", "Jeff Smith & Bob Kinney", false},
		{"Jeff Kinney", "Smith, Jeff; Kinney, Bob", false},
		{"Jeff Kinney", "Jeff Smith, Bob Kinney", false},
		{"Jeff Kinney", "Jeff Smith/Bob Kinney", false},
		{"Jeff Kinney", "Jeff Smith, Bob Kinney, Homer", false},
		{"Kurt Vonnegut, Jr., One", "Martin King, Jr., Two", false},
		{"Kinney", "Jeff Kinney", false},
		{"Jeff Kinney", "", false},
		{"...", "...", false},
		{"Jeff Kinney", "Jeff Smith, Bob Kinney, Jr.", false},
		// A placeholder is itself as a whole credit, nobody beside a name.
		{"Various Authors", "Various authors", true},
		{"N/A", "n/a", true},
		{"N/A", "A. N. Other", false},
		{"Various Authors", "Various Authors & Jeff Kinney", false},
		{"Jeff Kinney & Unknown Author", "Bob Smith; Unknown Author", false},
	} {
		if got, back := sharePerson(creditPeople(tc.a), creditPeople(tc.b)), sharePerson(creditPeople(tc.b), creditPeople(tc.a)); got != tc.want || back != tc.want {
			t.Errorf("%q and %q share a person = %v, %v the other way; want %v", tc.a, tc.b, got, back, tc.want)
		}
	}
}

// A local series with a community series of its own holds by the one its name
// is in another library too (server#725). Library A's "Diary of a Wimpy Kid" is
// the community's "other" by its book 1; B's is "wimpy", of which it lacks 8.
// A's unmatched copy of 8 holds it by its title, or by its position while A's own
// series has nothing there.
func TestListHeldElsewhereBesideAnOwnSeries(t *testing.T) {
	t.Parallel()
	const name = "Diary of a Wimpy Kid"
	for _, tc := range []struct {
		what, title string
		pos         float64
		author      string
		other       []meta.SeriesMember // A's own series beyond its book 1
		known       float64             // where A files a known work of B's series (its 7), 0 for none
		nine        float64             // where B files its 9, 0 for 9
		match       string              // the work A's book is matched to in the console
		want        []string            // listed to a caller seeing both
	}{
		{what: "by position", title: "Untitled audiobook", pos: 8},
		{what: "by title", title: "Hard Luck"},
		{what: "by the title's number", title: "Untitled (Book 8)"},
		{what: "by title, its own series having another 8", title: "Hard Luck (Book 8)",
			other: []meta.SeriesMember{{WorkID: "o8", Position: "8", Title: "Another Eighth", ReleaseDate: "2013"}}},
		{what: "by position, filed as B files it", title: "Untitled audiobook", pos: 8, known: 7},

		{what: "its own series has another 8", title: "Untitled audiobook", pos: 8, want: []string{"w8"},
			other: []meta.SeriesMember{{WorkID: "o8", Position: "8", Title: "Another Eighth", ReleaseDate: "2013"}}},
		{what: "its own series lists its match elsewhere", pos: 8, match: "o8", want: []string{"w8"},
			other: []meta.SeriesMember{{WorkID: "o8", Position: "2", Title: "Another", ReleaseDate: "2013"}}},
		{what: "another author", title: "Hard Luck", author: "Someone Else", want: []string{"w8"}},
		{what: "A counts otherwise", title: "Untitled audiobook", pos: 8, known: 6, want: []string{"w8"}},
		{what: "B counts otherwise", title: "Hard Luck", nine: 10, want: []string{"w8"}},
		// Its own series puts w8 at 2, a gap there, so it is A's to find too.
		{what: "its own items list the work", title: "Untitled audiobook", pos: 8, want: []string{"w8"},
			other: []meta.SeriesMember{{WorkID: "w8", Position: "2", Title: "Second", ReleaseDate: "2013"}}},
	} {
		t.Run(tc.what, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.wimpy("2013")
			own := &meta.SeriesRecord{ID: "other", Name: name, Members: append([]meta.SeriesMember{
				{WorkID: "o1", Position: "1", Title: "First", ReleaseDate: "2010"}}, tc.other...)}
			f.md.series["other"] = own
			f.md.workRefs["o1"] = []meta.SeriesRef{{ID: "other", Name: name}}
			a, b := f.lib, f.library(t, "B")
			f.book(t, a, name, 1, "O1", "o1")
			if tc.author == "" {
				tc.author = "A"
			}
			if tc.match != "" {
				f.matchOnly(t, a, "Wimpy/8", name, tc.pos, tc.match)
			} else {
				f.plainBy(t, a, "Wimpy/8", tc.title, name, tc.pos, tc.author)
			}
			if tc.known > 0 {
				// The community service no longer says which series it is in, so A's is
				// "other" alone, as when a series' first books decide it.
				f.book(t, a, name, tc.known, "K7", "w7")
				f.md.workRefs["w7"] = nil
			}
			f.book(t, b, name, 7, "A7", "w7")
			if tc.nine == 0 {
				tc.nine = 9
			}
			f.book(t, b, name, tc.nine, "A9", "w9")
			if err := f.run(t); err != nil {
				t.Fatal(err)
			}
			inA, inB := catalog.Scope{LibraryID: a.ID, AllowAll: true}, catalog.Scope{LibraryID: b.ID, AllowAll: true}
			if got := f.listed(t, inB); !slices.Equal(got, []string{"w8"}) {
				t.Fatalf("seeing B alone: listed %v, want w8", got)
			}
			got := slices.DeleteFunc(f.listed(t, inA, inB), func(w string) bool { return w[0] == 'o' })
			if !slices.Equal(got, tc.want) {
				t.Fatalf("seeing both libraries: listed %v, want %v", got, tc.want)
			}
		})
	}
}

// A borrowed series of several authors places a book only on its own author's
// works: one author's book 3 is not the 3 another wrote, though both write in
// "Star Wars" and another library holds books by each.
func TestHeldElsewhereMixedAuthors(t *testing.T) {
	t.Parallel()
	const name = "Star Wars"
	people := func(names ...string) (out []meta.MetaPersonRef) {
		for _, n := range names {
			out = append(out, meta.MetaPersonRef{ID: n, Name: n})
		}
		return out
	}
	f := newFixture(t)
	f.md.series["sw"] = &meta.SeriesRecord{ID: "sw", Name: name, Members: []meta.SeriesMember{
		{WorkID: "s1", Position: "1", Title: "Heir to the Empire", Authors: people("Timothy Zahn"), ReleaseDate: "1991"},
		{WorkID: "s2", Position: "2", Title: "Rogue Squadron", Authors: people("Michael A. Stackpole"), ReleaseDate: "1996"},
		{WorkID: "s3", Position: "3", Title: "The Last Command", Authors: people("Timothy Zahn"), ReleaseDate: "1993"},
		{WorkID: "s4", Position: "4", Title: "Wedge's Gamble", Authors: people("Michael A. Stackpole"), ReleaseDate: "1996"},
		{WorkID: "s5", Position: "5", Title: "Shared", Authors: people("Tim Zahn", "Someone New"), ReleaseDate: "1997"},
		{WorkID: "s6", Position: "6", Title: "Sixth", Authors: people("Timothy Zahn"), ReleaseDate: "1998"},
		{WorkID: "s7", Position: "7", Title: "Tales", Authors: people("Various"), ReleaseDate: "1998"},
	}}
	for _, w := range []string{"s1", "s2"} {
		f.md.workRefs[w] = []meta.SeriesRef{{ID: "sw", Name: name}}
	}
	a, b := f.lib, f.library(t, "B")
	f.bookBy(t, b, name, 1, "B1", "s1", "Zahn, Timothy")
	f.bookBy(t, b, name, 2, "B2", "s2", "Michael Stackpole")
	f.bookBy(t, b, name, 6, "B6", "s6", "T. Z., Pseudonym; Various")
	f.bookBy(t, b, name, 1, "B1 again", "s1", "Unknown")
	f.plainBy(t, b, "denning9", "Untitled audiobook", name, 9, "Troy Denning") // no work of the series
	for _, bk := range []struct {
		path, author string
		pos          float64
	}{
		{"zahn3", "Timothy Zahn", 3},              // his: held
		{"new5", "Someone New & A Translator", 5}, // one of its authors', of whom B has none: held
		{"stackpole3", "Michael A. Stackpole", 3}, // Zahn's 3
		{"stackpole4", "M. Stackpole; Michael Stackpole", 4},
		{"nobody4", "Someone Else", 4},             // no author of the series
		{"zahnish3", "Timothy Smith & Al Zahn", 3}, // words of a name, no person of the series
		{"pseudonym3", "T. Z., Pseudonym", 3},      // a name only B's books credit, for Zahn: his works
		{"pseudonym4", "T. Z., Pseudonym", 4},      // Stackpole's 4
		{"unknown3", "Unknown", 3},                 // Zahn's 3, whatever B's tag on his 1 says
		{"various7", "Various", 7},                 // credited so by the community too: held
		{"denning3", "Troy Denning", 3},            // an author of B's, of no work the series lists
	} {
		f.plainBy(t, a, bk.path, "Untitled audiobook", name, bk.pos, bk.author)
	}
	// Matched to a work the series doesn't list, by no author of it.
	f.matchOnly(t, a, "matched3", name, 3, "unlisted")
	holds := func(want ...string) {
		t.Helper()
		if err := f.run(t); err != nil {
			t.Fatal(err)
		}
		held, err := f.cat.UpcomingHeldAll(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, h := range held {
			got = append(got, h.Path+"="+h.WorkID)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("held = %v, want %v", got, want)
		}
	}
	holds("new5=s5", "pseudonym3=s3", "stackpole4=s4", "various7=s7", "zahn3=s3")
	// A known work A files elsewhere than the series does, whoever wrote it: A
	// counts otherwise, so no position says which work a book is.
	f.book(t, a, name, 7, "K4", "s4")
	holds()
}
