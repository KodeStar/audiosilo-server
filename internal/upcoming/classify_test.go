package upcoming

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/meta"
)

// now is the classification clock: 30 October 2026.
var now = time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)

// member builds a series member: work id "w<pos>" unless id is given.
func member(pos, date string) catalog.MetaSeriesMember {
	return catalog.MetaSeriesMember{WorkID: "w" + pos, Position: pos, Title: "Book " + pos, ReleaseDate: date}
}

// kinds is items as "work=kind", in order.
func kinds(items []catalog.UpcomingItem) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.WorkID + "=" + it.Kind
	}
	return out
}

// classified is Classify's items alone.
func classified(series []Series, owned []OwnedBook, now time.Time, window int) []catalog.UpcomingItem {
	items, _ := Classify(series, owned, now, window)
	return items
}

func check(t *testing.T, got []catalog.UpcomingItem, want ...string) {
	t.Helper()
	if g := kinds(got); !slices.Equal(g, want) {
		t.Fatalf("items = %v, want %v", g, want)
	}
}

func TestClassifyInteriorAndNext(t *testing.T) {
	t.Parallel()
	s := Series{ID: "s", Members: []catalog.MetaSeriesMember{
		member("1", "2010"), member("2", "2011"), member("3", "2012"),
		member("4", "2013"), member("5", "2014"), member("6", "2015"),
	}}
	owned := []OwnedBook{{WorkID: "w1"}, {WorkID: "w2"}, {WorkID: "w4"}}
	// 3 is an interior gap; 5 the next volume after the highest held (4); 6 is not.
	check(t, classified([]Series{s}, owned, now, 90), "w3=missing", "w5=missing")
}

func TestClassifyNextSkipsPreorders(t *testing.T) {
	t.Parallel()
	s := Series{ID: "s", Members: []catalog.MetaSeriesMember{
		member("1", "2010"), member("2", "2011"),
		member("3", "2027-02-01"), // a preorder: not the next volume out
		member("4", ""),           // undated: out, as far as anyone knows
		member("5", "2016"),
	}}
	check(t, classified([]Series{s}, []OwnedBook{{WorkID: "w1"}, {WorkID: "w2"}}, now, 90),
		"w3=preorder", "w4=missing")
}

func TestClassifyRecentReleaseIsTheNext(t *testing.T) {
	t.Parallel()
	s := Series{ID: "s", Members: []catalog.MetaSeriesMember{
		member("1", "2010"), member("2", "2011"),
		member("3", "2026-10-01"), // within 90 days: released, and it is the next volume
		member("4", "2026-12"),    // a month still ahead: a preorder
		member("5", "2028"),
	}}
	check(t, classified([]Series{s}, []OwnedBook{{WorkID: "w1"}, {WorkID: "w2"}}, now, 90),
		"w3=released", "w4=preorder", "w5=preorder")
	// With a 10-day window the release is old news: then it is the missing next.
	check(t, classified([]Series{s}, []OwnedBook{{WorkID: "w1"}, {WorkID: "w2"}}, now, 10),
		"w3=missing", "w4=preorder", "w5=preorder")
}

func TestClassifyReleaseDatePrecision(t *testing.T) {
	t.Parallel()
	s := Series{ID: "s", Members: []catalog.MetaSeriesMember{
		member("1", "2010"),
		member("2", "2026"),       // this year: out, not a preorder
		member("3", "2026-10-30"), // today: out
		member("4", "2026-10-31"), // tomorrow: a preorder
		member("5", "2026-13"),    // no such month: unreadable, never a preorder
	}}
	got := classified([]Series{s}, []OwnedBook{{WorkID: "w1"}}, now, 90)
	check(t, got, "w2=missing", "w3=released", "w4=preorder")
}

func TestClassifyRanges(t *testing.T) {
	t.Parallel()
	s := Series{ID: "s", Members: []catalog.MetaSeriesMember{
		{WorkID: "omnibus", Position: "1-3", Title: "Books 1-3", ReleaseDate: "2015"},
		member("1", "2010"), member("2", "2011"), member("3", "2012"), member("4", "2013"),
		member("5", "2014"),
	}}
	// The omnibus (by its work) holds 1, 2 and 3; the next volume is 4.
	check(t, classified([]Series{s}, []OwnedBook{{WorkID: "omnibus"}}, now, 90), "w4=missing")
	// A book with no known work at the range 1-3 holds them too.
	check(t, classified([]Series{s}, []OwnedBook{{Position: 1, PositionEnd: 3}}, now, 90), "w4=missing")
	// Owning 4 alone: 1, 2, 3 are gaps (the range entry is no slot of its own,
	// as single books lie inside it), and the omnibus is not one.
	check(t, classified([]Series{s}, []OwnedBook{{WorkID: "w4"}}, now, 90),
		"w1=missing", "w2=missing", "w3=missing", "w5=missing")
	// On a series numbering only the omnibus, the range is a slot: a gap below 4.
	only := Series{ID: "o", Members: []catalog.MetaSeriesMember{
		{WorkID: "omnibus", Position: "1-3", ReleaseDate: "2015"}, member("4", "2013"),
	}}
	check(t, classified([]Series{only}, []OwnedBook{{WorkID: "w4"}}, now, 90), "omnibus=missing")
}

// A box set of volumes the series holds one by one is held: neither a release
// nor a preorder to tell anyone about, however new.
func TestClassifyBoxSetOfHeldVolumes(t *testing.T) {
	t.Parallel()
	s := Series{ID: "s", Members: []catalog.MetaSeriesMember{
		member("1", "2010"), member("2", "2011"), member("3", "2012"), member("4", "2013"),
		{WorkID: "box", Position: "1-3", Title: "Books 1-3", ReleaseDate: "2026-10-15"},
		{WorkID: "box2", Position: "2-4", Title: "Books 2-4", ReleaseDate: "2027-01"},
	}}
	// Held by work, and by position (books whose work isn't known).
	check(t, classified([]Series{s}, []OwnedBook{{WorkID: "w1"}, {WorkID: "w2"}, {WorkID: "w3"}}, now, 90),
		"w4=missing", "box2=preorder")
	check(t, classified([]Series{s}, []OwnedBook{{Position: 1}, {Position: 2}, {Position: 3}, {Position: 4}}, now, 90))
	// One volume inside it not held: the box set is still news.
	check(t, classified([]Series{s}, []OwnedBook{{WorkID: "w1"}, {WorkID: "w3"}}, now, 90),
		"w2=missing", "w4=missing", "box=released", "box2=preorder")
}

func TestClassifyFractionalPositions(t *testing.T) {
	t.Parallel()
	s := Series{ID: "s", Members: []catalog.MetaSeriesMember{
		member("1", "2010"), member("2", "2011"), member("2.5", "2012"), member("3", "2013"),
		member("3.5", "2026-09-15"), member("4", "2014"),
	}}
	// 2 is a gap, the novella 2.5 never is; 3.5, out last month, is a release;
	// the next volume is 4, not the novella.
	check(t, classified([]Series{s}, []OwnedBook{{WorkID: "w1"}, {WorkID: "w3"}}, now, 90),
		"w2=missing", "w3.5=released", "w4=missing")
	// Owning only the novella 2.5 puts the top at 2.5: 1 and 2 are gaps, 3 the next.
	check(t, classified([]Series{s}, []OwnedBook{{WorkID: "w2.5"}}, now, 90),
		"w1=missing", "w2=missing", "w3=missing", "w3.5=released")
}

func TestClassifyOwnedByWorkOrPosition(t *testing.T) {
	t.Parallel()
	s := Series{ID: "s", Members: []catalog.MetaSeriesMember{
		member("1", "2010"), member("2", "2011"), member("3", "2012"), member("4", "2013"),
		member("5", "2014"), member("6", "2015"),
	}}
	// A book whose work is known holds that work's entry (5), not its own
	// number (2); a book with no known work holds its own number (1).
	owned := []OwnedBook{{WorkID: "w5", Position: 2}, {Position: 1}}
	check(t, classified([]Series{s}, owned, now, 90), "w2=missing", "w3=missing", "w4=missing", "w6=missing")
	// A book known to be another work (not on this series) holds nothing.
	check(t, classified([]Series{s}, []OwnedBook{{WorkID: "elsewhere", Position: 3}}, now, 90))
}

// A book matched in the console to a work the series doesn't list (an
// edition the community files apart) holds its own position: that volume is
// neither missing nor a release; the pair: one known by its identifiers to be
// such a work holds nothing, so the volume stays listed.
func TestClassifyMatchedUnlistedHoldsItsPosition(t *testing.T) {
	t.Parallel()
	s := Series{ID: "s", Members: []catalog.MetaSeriesMember{
		member("1", "2010"), member("2", "2026-10-01"), member("3", "2012"), member("4", "2013"),
	}}
	held := []OwnedBook{{WorkID: "w1", Position: 1}, {WorkID: "special", Matched: true, Position: 2}, {WorkID: "w4", Position: 4}}
	check(t, classified([]Series{s}, held, now, 90), "w3=missing")
	held[1].Matched = false
	check(t, classified([]Series{s}, held, now, 90), "w2=released", "w3=missing")
	// A match the series lists holds that work's entry, not its own number.
	listed := []OwnedBook{{WorkID: "w1", Position: 1}, {WorkID: "w3", Matched: true, Position: 2}, {WorkID: "w4", Position: 4}}
	check(t, classified([]Series{s}, listed, now, 90), "w2=released")
	// A match the series lists unnumbered (a novella) is listed too: it holds
	// no slot, so the volume at its own number stays listed.
	s.Members = append(s.Members, catalog.MetaSeriesMember{WorkID: "novella", Title: "Novella", ReleaseDate: "2011"})
	unnumbered := []OwnedBook{{WorkID: "w1", Position: 1}, {WorkID: "novella", Matched: true, Position: 2}, {WorkID: "w4", Position: 4}}
	check(t, classified([]Series{s}, unnumbered, now, 90), "w2=released", "w3=missing")
}

func TestClassifySeveralSeries(t *testing.T) {
	t.Parallel()
	a := Series{ID: "a", Members: []catalog.MetaSeriesMember{member("1", "2010"), member("2", "2011"), member("3", "2026-12-01")}}
	b := Series{ID: "b", Members: []catalog.MetaSeriesMember{
		{WorkID: "w3", Position: "1", ReleaseDate: "2026-12-01"}, {WorkID: "x2", Position: "2", ReleaseDate: "2026-11-02"},
	}}
	got := classified([]Series{a, b}, []OwnedBook{{WorkID: "w1"}}, now, 90)
	check(t, got, "w2=missing", "w3=preorder", "x2=preorder")
	if got[1].SeriesID != "a" {
		t.Fatalf("a work in two series is the first's: %+v", got[1])
	}
}

func TestClassifyNothingHeld(t *testing.T) {
	t.Parallel()
	s := Series{ID: "s", Members: []catalog.MetaSeriesMember{member("1", "2010"), member("2", "2026-11-20")}}
	// No book placed on the series: no gaps, no next, but a preorder is still one.
	check(t, classified([]Series{s}, []OwnedBook{{WorkID: "other"}}, now, 90), "w2=preorder")
}

func TestReleaseDateRules(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		date           string
		future, recent bool
		window         int
		description    string
	}{
		{"2026-10-31", true, false, 90, "tomorrow"},
		{"2026-10-30", false, true, 90, "today"},
		{"2026-08-01", false, true, 90, "within the window"},
		{"2026-08-01", false, false, 30, "before a short window"},
		{"2026-11", true, false, 90, "next month"},
		{"2026-10", false, true, 90, "this month, from its first day"},
		{"2027", true, false, 90, "next year"},
		{"2026", false, false, 90, "this year, from 1 January"},
		{"", false, false, 90, "none"},
		{"soon", false, false, 90, "unreadable"},
	} {
		if got := releaseIsFuture(tc.date, now); got != tc.future {
			t.Errorf("%s: releaseIsFuture(%q) = %v", tc.description, tc.date, got)
		}
		if got := releasedWithin(tc.date, now, tc.window); got != tc.recent {
			t.Errorf("%s: releasedWithin(%q, %d) = %v", tc.description, tc.date, tc.window, got)
		}
	}
}

// An unnumbered book with no known work and no match holds the member its
// title names (server#665): "Diary of a Wimpy Kid: Hard Luck (Book 8)" is
// "Hard Luck", so that volume is neither missing nor the next one, and the
// slot it holds raises the highest volume held.
func TestClassifyTitleHoldsUnnumberedBook(t *testing.T) {
	t.Parallel()
	s := Series{ID: "wimpy", Name: "Diary of a Wimpy Kid", Members: []catalog.MetaSeriesMember{
		{WorkID: "w7", Position: "7", Title: "The Third Wheel", ReleaseDate: "2012"},
		{WorkID: "w8", Position: "8", Title: "Hard Luck", ReleaseDate: "2013"},
		{WorkID: "w9", Position: "9", Title: "The Long Haul", ReleaseDate: "2014"},
		{WorkID: "w10", Position: "10", Title: "Old School", ReleaseDate: "2015"},
	}}
	seven := OwnedBook{WorkID: "w7"}
	hardLuck := OwnedBook{Title: "Diary of a Wimpy Kid: Hard Luck (Book 8)", Series: "Diary of a Wimpy Kid"}
	// Without a title the book holds nothing: 8 is the next volume.
	check(t, classified([]Series{s}, []OwnedBook{seven, {Series: "Diary of a Wimpy Kid"}}, now, 90), "w8=missing")
	// With it, 8 is held and 9 is the next.
	check(t, classified([]Series{s}, []OwnedBook{seven, hardLuck}, now, 90), "w9=missing")
	// Alone it holds 8, so 7 below it is a gap.
	check(t, classified([]Series{s}, []OwnedBook{hardLuck}, now, 90), "w7=missing", "w9=missing")

	// A matched book is placed by its match, never by the work its title names.
	matched := OwnedBook{WorkID: "elsewhere", Matched: true, Title: "Diary of a Wimpy Kid: Hard Luck", Series: "Diary of a Wimpy Kid"}
	check(t, classified([]Series{s}, []OwnedBook{seven, matched}, now, 90), "w8=missing")
	// Its title's number is its position there, as its own index would be: the
	// series doesn't list the match, so the volume is the admin's.
	matched.Title = hardLuck.Title
	check(t, classified([]Series{s}, []OwnedBook{seven, matched}, now, 90), "w9=missing")
	// A numbered book keeps the position rule: its number, not its title.
	numbered := hardLuck
	numbered.Position = 10
	check(t, classified([]Series{s}, []OwnedBook{seven, numbered}, now, 90), "w8=missing", "w9=missing")

	// The series name after the title (edge QA, server#665): "Hard Luck -
	// Diary of a Wimpy Kid, Book 8" holds 8 as the prefixed title does.
	suffixed := OwnedBook{Title: "Hard Luck - Diary of a Wimpy Kid, Book 8", Series: "Diary of a Wimpy Kid"}
	check(t, classified([]Series{s}, []OwnedBook{seven, suffixed}, now, 90), "w9=missing")
	// Its "Book 9" is its place, whatever else it names: 9, not "Hard Luck".
	suffixed.Title = "Hard Luck - Diary of a Wimpy Kid, Book 9"
	check(t, classified([]Series{s}, []OwnedBook{seven, suffixed}, now, 90), "w8=missing", "w10=missing")
}

// Classify's held (server#678): per book, the works its title or its place
// holds beyond its own work, which a copy in another library is then held by.
// A book with a known work holds the other members its span covers, never its
// own work again; a book that names nothing holds nothing; and a range held
// only by several books together is no one book's.
func TestClassifyHeldByTitleOrPosition(t *testing.T) {
	t.Parallel()
	s := Series{ID: "wimpy", Name: "Diary of a Wimpy Kid", Members: []catalog.MetaSeriesMember{
		{WorkID: "w7", Position: "7", Title: "The Third Wheel", ReleaseDate: "2012"},
		{WorkID: "w7b", Position: "7", Title: "The Third Wheel (Special Edition)", ReleaseDate: "2013"},
		{WorkID: "w8", Position: "8", Title: "Hard Luck", ReleaseDate: "2013"},
		{WorkID: "w9", Position: "9", Title: "The Long Haul", ReleaseDate: "2014"},
		{WorkID: "w10", Position: "10", Title: "Old School", ReleaseDate: "2015"},
		{WorkID: "box", Position: "8-10", Title: "Box Set", ReleaseDate: "2016"},
	}}
	owned := []OwnedBook{
		{WorkID: "w7", Position: 7}, // known: holds the edition beside it, not itself
		{Title: "Diary of a Wimpy Kid: Hard Luck (Book 8)", Series: "Diary of a Wimpy Kid"}, // by title
		{Position: 9}, // by position
		{WorkID: "elsewhere", Matched: true, Position: 10},        // matched to a work the series doesn't list
		{Title: "Something Else", Series: "Diary of a Wimpy Kid"}, // names nothing
	}
	items, held := Classify([]Series{s}, owned, now, 90)
	// 8, 9 and 10 held one book each, so the box set is held by them together.
	if got := kinds(items); len(got) != 0 {
		t.Fatalf("items = %v, want none", got)
	}
	want := [][]string{{"w7b"}, {"w8"}, {"w9"}, {"w10"}, nil}
	if len(held) != len(want) {
		t.Fatalf("held = %v, want %v", held, want)
	}
	for i := range want {
		if !slices.Equal(held[i], want[i]) {
			t.Fatalf("held[%d] = %v, want %v (all %v)", i, held[i], want[i], held)
		}
	}
	// A book whose range covers the box set holds it and the volumes inside.
	_, held = Classify([]Series{s}, []OwnedBook{{Position: 8, PositionEnd: 10}}, now, 90)
	if want := []string{"w8", "w9", "w10", "box"}; !slices.Equal(held[0], want) {
		t.Fatalf("range held = %v, want %v", held[0], want)
	}
}

// A book placed by its position alone holds nothing, in Classify's held, on a
// series that numbers the local books otherwise: on the Cosmere, where the
// series' Way of Kings (filed as 1) is 11, Stormlight's book 4 is not the
// Cosmere's 4. A known work still holds its span there.
func TestClassifyHeldNotByPositionOnAnotherNumbering(t *testing.T) {
	t.Parallel()
	sa := Series{ID: "sa", Name: "The Stormlight Archive", Members: []catalog.MetaSeriesMember{
		{WorkID: "w1", Position: "1", Title: "The Way of Kings", ReleaseDate: "2010"},
		{WorkID: "w4", Position: "4", Title: "Rhythm of War", ReleaseDate: "2020"},
	}}
	cosmere := Series{ID: "cosmere", Name: "Cosmere", Members: []catalog.MetaSeriesMember{
		{WorkID: "m3", Position: "4", Title: "The Hero of Ages", ReleaseDate: "2008"},
		{WorkID: "w1", Position: "11", Title: "The Way of Kings", ReleaseDate: "2010"},
		{WorkID: "w1b", Position: "11", Title: "The Way of Kings (Leatherbound)", ReleaseDate: "2011"},
	}}
	owned := []OwnedBook{{WorkID: "w1", Position: 1}, {Position: 4}}
	_, held := Classify([]Series{sa, cosmere}, owned, now, 90)
	if !slices.Equal(held[0], []string{"w1b"}) || !slices.Equal(held[1], []string{"w4"}) {
		t.Fatalf("held = %v, want [[w1b] [w4]]", held)
	}
	// With no book whose work the Cosmere numbers, nothing says it numbers them
	// otherwise: the position holds there too.
	_, held = Classify([]Series{sa, cosmere}, []OwnedBook{{Position: 4}}, now, 90)
	if !slices.Equal(held[0], []string{"w4", "m3"}) {
		t.Fatalf("held = %v, want [[w4 m3]]", held)
	}
	// A known book filed with no number says nothing of how a series that
	// numbers it counts: the Cosmere's 4 is not held by book 4's position, nor
	// the Stormlight's.
	_, held = Classify([]Series{sa, cosmere}, []OwnedBook{{WorkID: "w1"}, {Position: 4}}, now, 90)
	if !slices.Equal(held[0], []string{"w1b"}) || len(held[1]) != 0 {
		t.Fatalf("held = %v, want [[w1b] []]", held)
	}
}

// A work the items list, by the first series listing it, is held by no book,
// though a later series' numbering places a book on it: the list never hides
// what the series lacks.
func TestClassifyHeldNeverAnItem(t *testing.T) {
	t.Parallel()
	first := Series{ID: "s1", Name: "Saga", Members: []catalog.MetaSeriesMember{
		{WorkID: "a1", Position: "1", Title: "One", ReleaseDate: "2001"},
		{WorkID: "w", Position: "2", Title: "Two", ReleaseDate: "2002"},
	}}
	later := Series{ID: "s2", Name: "Saga", Members: []catalog.MetaSeriesMember{
		{WorkID: "a1", Position: "1", Title: "One", ReleaseDate: "2001"},
		{WorkID: "w", Position: "5", Title: "Two", ReleaseDate: "2002"},
	}}
	items, held := Classify([]Series{first, later}, []OwnedBook{{WorkID: "a1", Position: 1}, {Position: 5}}, now, 90)
	if got := kinds(items); !slices.Contains(got, "w=missing") {
		t.Fatalf("items = %v, want w missing", got)
	}
	if len(held[1]) != 0 {
		t.Fatalf("held = %v, want the book at 5 holding nothing the items list", held)
	}
}

// The series name is cut with or without "The", so "The Primal Hunter 16: A
// LitRPG Adventure" in the local series "Primal Hunter" holds the member of
// that title: a recent release, no longer news. A bare number is never
// dropped: "Primal Hunter 15" does not hold 16.
func TestClassifyTitleMatchesItsVolumeOnly(t *testing.T) {
	t.Parallel()
	s := Series{ID: "ph", Name: "The Primal Hunter", Members: []catalog.MetaSeriesMember{
		{WorkID: "p15", Position: "15", Title: "The Primal Hunter 15", ReleaseDate: "2025-11-01"},
		{WorkID: "p16", Position: "16", Title: "The Primal Hunter 16: A LitRPG Adventure", ReleaseDate: "2026-10-20"},
	}}
	fifteen := OwnedBook{WorkID: "p15"}
	check(t, classified([]Series{s}, []OwnedBook{fifteen}, now, 90), "p16=released")
	sixteen := OwnedBook{Title: "The Primal Hunter 16: A LitRPG Adventure", Series: "Primal Hunter"}
	check(t, classified([]Series{s}, []OwnedBook{fifteen, sixteen}, now, 90))
	// The local series spelled without "The", the title with it.
	short := OwnedBook{Title: "Primal Hunter 16 - A LitRPG Adventure", Series: "Primal Hunter"}
	check(t, classified([]Series{s}, []OwnedBook{fifteen, short}, now, 90))
	wrong := OwnedBook{Title: "Primal Hunter 15", Series: "Primal Hunter"}
	check(t, classified([]Series{s}, []OwnedBook{{WorkID: "other"}, wrong}, now, 90), "p16=released")
}

// A titled book is one work in every series: a second series listing the work
// its title names in the first holds it, though only the first's name cuts
// its title, and it never names a different member in the second.
func TestClassifyTitleOneWorkAcrossSeries(t *testing.T) {
	t.Parallel()
	sa := Series{ID: "sa", Name: "The Stormlight Archive", Members: []catalog.MetaSeriesMember{
		{WorkID: "w1", Position: "1", Title: "The Way of Kings", ReleaseDate: "2010"},
		{WorkID: "w4", Position: "4", Title: "Rhythm of War", ReleaseDate: "2020"},
	}}
	cosmere := Series{ID: "co", Name: "Cosmere", Members: []catalog.MetaSeriesMember{
		{WorkID: "w1", Position: "10", Title: "The Way of Kings", ReleaseDate: "2010"},
		{WorkID: "w4", Position: "14", Title: "Rhythm of War", ReleaseDate: "2020"},
		{WorkID: "x", Position: "15", Title: "Stormlight Archive Rhythm of War", ReleaseDate: "2021"},
		{WorkID: "y", Position: "16", Title: "Tress", ReleaseDate: "2022"},
	}}
	one := OwnedBook{WorkID: "w1"}
	four := OwnedBook{Title: "The Stormlight Archive: Rhythm of War", Series: "Stormlight"}
	// w4 is held in Cosmere too (14), so 15 is the next volume there; x, the
	// member the title also names in Cosmere, is not the book.
	check(t, classified([]Series{sa, cosmere}, []OwnedBook{one, four}, now, 90), "x=missing")
}

// A book whose title states "Book <n>" is that volume, whichever member its
// words name: "Azarinth Healer: A LitRPG Adventure (Book 5)" holds 5 and never
// member 1 of that title. It is an unnumbered member its title names only when
// no series has a member at 5; and an exact title wins over a loose one, here
// or in a later series.
func TestClassifyTitleBookNumber(t *testing.T) {
	t.Parallel()
	five := OwnedBook{Title: "Azarinth Healer: A LitRPG Adventure (Book 5)", Series: "Azarinth Healer"}
	s := Series{ID: "ah", Name: "Azarinth Healer", Members: []catalog.MetaSeriesMember{
		{WorkID: "w1", Position: "1", Title: "Azarinth Healer: A LitRPG Adventure", ReleaseDate: "2019"},
		{WorkID: "w2", Position: "2", Title: "Azarinth Healer: Book Two", ReleaseDate: "2020"},
		{WorkID: "w5", Position: "5", Title: "Azarinth Healer: Book Five", ReleaseDate: "2026-10-01"},
	}}
	check(t, classified([]Series{s}, []OwnedBook{five}, now, 90), "w1=missing", "w2=missing")

	// An unnumbered member of the title comes first; the member at 5 is the book.
	numbered := Series{ID: "ah", Name: "Azarinth Healer", Members: []catalog.MetaSeriesMember{
		{WorkID: "u", Title: "Azarinth Healer: A LitRPG Adventure", ReleaseDate: "2026-10-02"},
		{WorkID: "w4", Position: "4", Title: "Azarinth Healer: Book Four", ReleaseDate: "2022"},
		{WorkID: "w5", Position: "5", Title: "Azarinth Healer: Book Five", ReleaseDate: "2026-10-01"},
	}}
	four := OwnedBook{WorkID: "w4"}
	check(t, classified([]Series{numbered}, []OwnedBook{four, five}, now, 90), "u=released")
	// Without a member at 5, the unnumbered one is.
	numbered.Members = numbered.Members[:2]
	check(t, classified([]Series{numbered}, []OwnedBook{four, five}, now, 90))
	// A member's whole title, number included, is that member wherever it sits.
	other := Series{ID: "ah", Name: "Azarinth Healer", Members: []catalog.MetaSeriesMember{
		{WorkID: "w3", Position: "3", Title: five.Title, ReleaseDate: "2026-10-01"},
		{WorkID: "w5", Position: "5", Title: "Azarinth Healer: Book Five", ReleaseDate: "2026-10-01"},
	}}
	check(t, classified([]Series{other}, []OwnedBook{five}, now, 90), "w5=released")
	// An unnumbered member it names only loosely in an earlier series never
	// takes it from a later one's member at 5.
	unnumbered := Series{ID: "lr", Name: "LitRPG Adventures", Members: []catalog.MetaSeriesMember{
		{WorkID: "x", Title: "A LitRPG Adventure", ReleaseDate: "2026-10-03"},
	}}
	check(t, classified([]Series{unnumbered, s}, []OwnedBook{five}, now, 90), "x=released", "w1=missing", "w2=missing")

	// With no number, a loose title in the first series is the book, and loses
	// to an exact one in a later series.
	origins := OwnedBook{Title: "Azarinth Healer: Origins", Series: "Azarinth Healer"}
	loose := Series{ID: "lr", Name: "LitRPG Adventures", Members: []catalog.MetaSeriesMember{
		{WorkID: "x", Title: "Origins", ReleaseDate: "2026-10-03"},
	}}
	check(t, classified([]Series{loose, s}, []OwnedBook{origins}, now, 90), "w5=released")
	s.Members[2].Title = origins.Title
	check(t, classified([]Series{loose, s}, []OwnedBook{origins}, now, 90), "x=released", "w1=missing", "w2=missing")
	// Nor does an earlier loose member of the exact one's own series.
	both := Series{ID: "ah", Name: "Azarinth Healer", Members: []catalog.MetaSeriesMember{
		{WorkID: "u", Title: "Origins", ReleaseDate: "2026-10-02"},
		{WorkID: "w5", Position: "5", Title: origins.Title, ReleaseDate: "2026-10-01"},
	}}
	check(t, classified([]Series{both}, []OwnedBook{origins}, now, 90), "u=released")
}

// A member's whole title, "Book <n>" included, is that member whatever number
// it sits at: the number may be a sub-series'. The player's "places a book at
// the work of its whole title" (series-model.test.ts), case for case.
func TestClassifyWholeTitle(t *testing.T) {
	t.Parallel()
	lion, vampire := "The Lion Mistress: Book 3", "Vampire Bound: Book One"
	for _, tc := range []struct {
		name, title string
		index       float64
		members     []string // "position|title"
		want        string   // the position of the member held
	}{
		{"another number than its place", lion, 0, []string{"3|The Forever King", "7|" + lion}, "7"},
		{"a sub-series' number, spelled", vampire, 0, []string{"1|Blood Bound", "7|" + vampire}, "7"},
		{"the title loosely spelled", "The Lion Mistress (Book 3)", 0, []string{"3|The Forever King", "7|" + lion}, "7"},
		{"a range", "Shift: Bear Bites, Book 5", 0, []string{"1-5|Shift: Bear Bites, Book 5", "6|Claw"}, "1-5"},
		{"not the whole title", "Hard Luck (Book 9)", 0, []string{"8|Hard Luck", "9|The Long Haul"}, "9"},
		{"two works, one at the number", lion, 0, []string{"3|" + lion, "7|" + lion}, "3"},
		{"two works, the later at the number", lion, 0, []string{"2|" + lion, "3|" + lion}, "3"},
		{"two works, neither at the number", lion, 0, []string{"3|The Forever King", "7|" + lion, "9|" + lion}, "3"},
		{"its own index", lion, 3, []string{"3|The Forever King", "7|" + lion}, "3"},
	} {
		s := Series{ID: "s", Name: "The Series"}
		for _, m := range tc.members {
			pos, title, _ := strings.Cut(m, "|")
			s.Members = append(s.Members, catalog.MetaSeriesMember{WorkID: pos, Position: pos, Title: title, ReleaseDate: "2015"})
		}
		book := OwnedBook{Title: tc.title, Series: s.Name, Position: tc.index}
		if _, held := Classify([]Series{s}, []OwnedBook{book}, now, 90); !slices.Equal(held[0], []string{tc.want}) {
			t.Errorf("%s: %q holds %v, want %s", tc.name, tc.title, held[0], tc.want)
		}
	}

	// A later series' member of the whole title comes before one at the number in
	// the first; a work both list is one work, not two of that title.
	first := Series{ID: "a", Name: "The Series", Members: []catalog.MetaSeriesMember{{WorkID: "w3", Position: "3", Title: "The Forever King"}}}
	second := Series{ID: "b", Name: "The Series", Members: []catalog.MetaSeriesMember{{WorkID: "lion", Position: "7", Title: lion}}}
	third := Series{ID: "c", Name: "The Series", Members: []catalog.MetaSeriesMember{{WorkID: "lion", Position: "9", Title: lion}}}
	if _, held := Classify([]Series{first, second, third}, []OwnedBook{{Title: lion, Series: "The Series"}}, now, 90); !slices.Equal(held[0], []string{"lion"}) {
		t.Errorf("over three series: holds %v, want [lion]", held[0])
	}
}

// A book whose number an admin cleared (OwnedBook.Unnumbered) holds nothing by
// the number in its title, nor the volume a title of the series and a number
// alone names; a name of its own, or a member's whole title, still names its
// work. The player's series-model.test.ts has the same cases in the same order.
func TestClassifyClearedNumber(t *testing.T) {
	t.Parallel()
	two, lion := "The Primal Hunter: Book Two", "The Lion Mistress: Book 3"
	for _, tc := range []struct {
		name, series, title string
		members             []string // "position|title"
		want, cleared       string   // the position of the member held: as it is, and cleared
	}{
		{"by its number", "The Primal Hunter", two, []string{"2|Second Blood"}, "2", ""},
		{"the series and a number alone", "The Primal Hunter", two, []string{"2|Primal Hunter, Book 2"}, "2", ""},
		{"a name of its own", "Diary of a Wimpy Kid", "Hard Luck (Book 8)", []string{"7|The Third Wheel", "8|Hard Luck"}, "8", "8"},
		{"a member's whole title", "The Eburosi Chronicles", lion, []string{"3|The Forever King", "7|" + lion}, "7", "7"},
		{"a member's whole title, the series and a number", "The Primal Hunter", two, []string{"2|" + two}, "2", "2"},
	} {
		s := Series{ID: "s", Name: tc.series}
		for _, m := range tc.members {
			pos, title, _ := strings.Cut(m, "|")
			s.Members = append(s.Members, catalog.MetaSeriesMember{WorkID: pos, Position: pos, Title: title, ReleaseDate: "2015"})
		}
		for unnumbered, want := range map[bool]string{false: tc.want, true: tc.cleared} {
			book := OwnedBook{Title: tc.title, Series: tc.series, Unnumbered: unnumbered}
			_, held := Classify([]Series{s}, []OwnedBook{book}, now, 90)
			if got := strings.Join(held[0], " "); got != want {
				t.Errorf("%s: %q, cleared %v, holds %q, want %q", tc.name, tc.title, unnumbered, got, want)
			}
		}
	}
}

// A book with no number of its own sits at its title's "Book <n>"
// (server#679) when its title names no member; its own number always wins, and
// a title that isn't plainly a place, or a book in several series, holds
// nothing, so no release is hidden.
func TestClassifyTitlePosition(t *testing.T) {
	t.Parallel()
	s := Series{ID: "wimpy", Name: "Diary of a Wimpy Kid", Members: []catalog.MetaSeriesMember{
		{WorkID: "w7", Position: "7", Title: "The Third Wheel", ReleaseDate: "2012"},
		{WorkID: "w8", Position: "8", Title: "Hard Luck", ReleaseDate: "2013"},
		{WorkID: "w9", Position: "9", Title: "The Long Haul", ReleaseDate: "2014"},
	}}
	for _, tc := range []struct {
		book OwnedBook
		want []string
	}{
		{OwnedBook{Title: "Diary of a Wimpy Kid, Book 8"}, []string{"w9=missing"}},
		{OwnedBook{Title: "Diary of a Wimpy Kid, Book Eight"}, []string{"w9=missing"}},
		{OwnedBook{Title: "Diary of a Wimpy Kid, Book 8", Position: 9}, []string{"w8=missing"}},
		{OwnedBook{Title: "Hard Luck, Diary of a Wimpy Kid", Position: 9}, []string{"w8=missing"}},
		{OwnedBook{Title: "Diary of a Wimpy Kid, Book 8", WorkID: "unlisted"}, []string{"w8=missing"}},
		{OwnedBook{Title: "Diary of a Wimpy Kid, Book 8", Several: true}, []string{"w8=missing"}},
		{OwnedBook{Title: "Diary of a Wimpy Kid, Books 7-8"}, []string{"w8=missing"}},
		{OwnedBook{Title: "Diary of a Wimpy Kid Book 8.5"}, []string{"w8=missing"}},
	} {
		tc.book.Series = s.Name
		got := classified([]Series{s}, []OwnedBook{{WorkID: "w7", Position: 7}, tc.book}, now, 90)
		if k := kinds(got); !slices.Equal(k, tc.want) {
			t.Errorf("%+v: items = %v, want %v", tc.book, k, tc.want)
		}
	}

	// A titled book is the same work in a series that counts otherwise, and
	// nothing sits at its number there.
	all := Series{ID: "all", Name: "All", Members: []catalog.MetaSeriesMember{
		{WorkID: "a8", Position: "8", Title: "Another", ReleaseDate: "2026-10-01"},
		{WorkID: "w8", Position: "20", Title: "Hard Luck", ReleaseDate: "2013"},
	}}
	_, held := Classify([]Series{s, all}, []OwnedBook{{Title: "Hard Luck (Book 8)", Series: s.Name}}, now, 90)
	if !slices.Equal(held[0], []string{"w8"}) {
		t.Errorf("held = %v, want [w8]", held[0])
	}
}

func TestTitleMatch(t *testing.T) {
	t.Parallel()
	wimpy := meta.SeriesPrefixes("Diary of a Wimpy Kid")
	ph := meta.SeriesPrefixes("The Primal Hunter", "Primal Hunter")
	ah := meta.SeriesPrefixes("Azarinth Healer")
	jb := meta.SeriesPrefixes("Disney Classics")
	for _, tc := range []struct {
		book, member, pos string
		prefixes          []string
		want              int
	}{
		{"Diary of a Wimpy Kid: Hard Luck (Book 8)", "Hard Luck", "8", wimpy, titleLoose},
		{"Diary of a Wimpy Kid: Hard Luck (Book 8)", "Hard Luck", "", wimpy, titleLoose},
		{"Diary of a Wimpy Kid: Hard Luck (Book 8)", "Hard Luck", "7", wimpy, titleNone},
		{"Diary of a Wimpy Kid: Hard Luck (Book 8)", "Hard Luck", "7-9", wimpy, titleNone},
		{"Diary of a Wimpy Kid: Hard Luck (Book 8)", "Hard Luck (Book 9)", "", wimpy, titleNone},
		{"Diary of a Wimpy Kid: Hard Luck (Book 8)", "Hard Luck, Book #8", "", wimpy, titleLoose},
		{"Hard Luck, Book #8.", "Hard Luck", "8", wimpy, titleLoose},
		{"Hard Luck", "Hard Luck (Book 8)", "8", wimpy, titleLoose},
		{"Hard Luck (Book 8)", "Hard Luck (Book 8)", "3", wimpy, titleExact},
		{"Hard Luck", "Hard Luck", "", nil, titleExact},
		{"Diary of a Wimpy Kid Book 8", "Diary of a Wimpy Kid Book 9", "9", wimpy, titleNone}, // nothing left but the number
		{"The Diary of a Wimpy Kid: Old School", "Old School", "10", wimpy, titleLoose},
		{"Primal Hunter 15", "The Primal Hunter 16", "16", ph, titleNone},
		{"The Primal Hunter 16", "Primal Hunter 16", "16", ph, titleLoose},
		{"Azarinth Healer: A LitRPG Adventure (Book 5)", "Azarinth Healer: A LitRPG Adventure", "1", ah, titleNone},
		{"Azarinth Healer: A LitRPG Adventure (Book 5)", "Azarinth Healer: A LitRPG Adventure", "5", ah, titleLoose},
		{"Azarinth Healer: A LitRPG Adventure (Book 5)", "Azarinth Healer: Book Five", "5", ah, titleNone},
		{"The Jungle Book 2", "The Jungle Book 2", "14", jb, titleExact},
		{"The Jungle Book 2", "The Jungle Book 3", "", jb, titleNone},
		{"The Jungle Book 2", "The Jungle Book", "1", jb, titleNone},
		// A series named "... Book" keeps its "Book": the prefix is cut first.
		{"Jungle Book 2", "The Jungle Book 2", "2", meta.SeriesPrefixes("The Jungle Book"), titleLoose},
		{"Jungle Book 2", "The Jungle Book 3", "3", meta.SeriesPrefixes("The Jungle Book"), titleNone},
		{"Notebook 2", "Notebook 3", "", nil, titleNone}, // "Book" only as a word of its own
		{"", "Hard Luck", "", wimpy, titleNone},
		{"!!!", "???", "", nil, titleNone},
		// The series name may also end the title, before its "Book <n>".
		{"Hard Luck - Diary of a Wimpy Kid, Book 8", "Hard Luck", "8", wimpy, titleLoose},
		{"Hard Luck - Diary of a Wimpy Kid, Book 8", "Hard Luck", "7", wimpy, titleNone},
		{"The Meltdown: Diary of a Wimpy Kid Book 13", "Diary of a Wimpy Kid: The Meltdown (Book 13)", "13", wimpy, titleLoose},
		{"The Meltdown: Diary of a Wimpy Kid Book 13", "Diary of a Wimpy Kid: The Meltdown (Book 13)", "12", wimpy, titleNone},
		{"Hard Luck, Diary of a Wimpy Kid", "Hard Luck", "8", wimpy, titleLoose},
		{"Hard Luck Diary of a Wimpy Kid", "Hard Luck", "", wimpy, titleLoose},
		{"Hard Luck", "Hard Luck - Diary of a Wimpy Kid", "8", wimpy, titleLoose},
		{"Hard Luck - The Diary of a Wimpy Kid, Book 8", "Hard Luck", "8", wimpy, titleLoose},
		{"Last Ride - The Primal Hunter, Book 16", "Last Ride", "16", ph, titleLoose},
		{"Last Ride: Primal Hunter Book 16", "The Primal Hunter: Last Ride", "16", ph, titleLoose},
		// Neither a prefix nor a suffix: only "Book <n>" is read.
		{"Cabin Fever (Book 6)", "Cabin Fever", "6", wimpy, titleLoose},
		{"Cabin Fever", "The Long Haul", "9", wimpy, titleNone},
		// A title that is only the series name keeps its key.
		{"Diary of a Wimpy Kid", "Diary of a Wimpy Kid", "1", wimpy, titleExact},
		{"Diary of a Wimpy Kid", "Hard Luck", "8", wimpy, titleNone},
		// Mid-title or inside a word, the name stays.
		{"Hard Luck: Diary of a Wimpy Kid Extras", "Hard Luck Extras", "", wimpy, titleNone},
		{"Hard Luck: Diary of a Wimpy Kid Extras", "Hard Luck", "8", wimpy, titleNone},
		{"Redwing", "Red", "", meta.SeriesPrefixes("Wing"), titleNone},
		// A decomposed accent (NFD, as macOS folder names) is part of its word.
		{"Cafe\u0301wing", "Café", "", meta.SeriesPrefixes("Wing"), titleNone},
		{"Caféwing", "Café", "", meta.SeriesPrefixes("Wing"), titleNone},
		{"Cafe\u0301 - Wing", "Café", "", meta.SeriesPrefixes("Wing"), titleLoose},
		// The series name is cut from the front as whole words only too.
		{"Wingspan", "Span", "", meta.SeriesPrefixes("Wing"), titleNone},
		{"Wing: Span", "Span", "", meta.SeriesPrefixes("Wing"), titleLoose},
		{"Wing's Span", "S Span", "", meta.SeriesPrefixes("Wing"), titleLoose}, // an apostrophe ends a word
		{"Cafe\u0301s: Span", "S: Span", "", meta.SeriesPrefixes("Café"), titleNone},
		{"Cafe\u0301: Span", "Span", "", meta.SeriesPrefixes("Café"), titleLoose},
		// A "Book <n>" before the series name that ends the title.
		{"Hard Luck (Book 8) - Diary of a Wimpy Kid", "Hard Luck", "8", wimpy, titleLoose},
		{"Hard Luck (Book 8) - Diary of a Wimpy Kid", "Hard Luck", "7", wimpy, titleNone},
		{"Hard Luck, Book 8: The Diary of a Wimpy Kid", "Hard Luck", "8", wimpy, titleLoose},
		{"Hard Luck (Book 8) - Extras", "Hard Luck", "8", wimpy, titleNone},
		// Spelled out, one to twenty.
		{"Hard Luck (Book Eight)", "Hard Luck", "8", wimpy, titleLoose},
		{"Hard Luck (Book Eight)", "Hard Luck", "9", wimpy, titleNone},
		{"Hard Luck (Book Eight)", "Hard Luck (Book 8)", "", wimpy, titleLoose},
		{"Hard Luck (Book Twenty-One)", "Hard Luck", "21", wimpy, titleNone},
		// A mark is part of its word, so no "Book" starts after one.
		{"Cafe\u0301book 2", "Café", "", nil, titleNone},
		{"Caf\u00e9 Book 2", "Cafe\u0301", "2", nil, titleLoose},
		// The series' name and a number alone name the member of that number, a
		// number alone none.
		{"The Primal Hunter: Book Two", "Primal Hunter: Book Two", "2", ph, titleLoose},
		{"Primal Hunter, Book 2", "Book Two", "", ph, titleLoose},
		{"The Primal Hunter: Book Two", "Primal Hunter: Book Two", "3", ph, titleNone},
		{"The Primal Hunter: Book Two", "Primal Hunter: Book Three", "", ph, titleNone},
		{"The Primal Hunter: Book Two", "Primal Hunter", "2", ph, titleNone},
		{"Book Two", "Primal Hunter: Book Two", "2", ph, titleNone},
		// Scripts written without spaces: the name may end before any letter.
		{"三体死神永生", "死神永生", "3", meta.SeriesPrefixes("三体"), titleLoose},
		{"ナルト外伝", "外伝", "", meta.SeriesPrefixes("ナルト"), titleLoose},
	} {
		if got := titleMatch(meta.ReadSeriesTitle(tc.book, tc.prefixes), tc.member, tc.pos, tc.prefixes); got != tc.want {
			t.Errorf("titleMatch(%q, %q, %q) = %v, want %v", tc.book, tc.member, tc.pos, got, tc.want)
		}
	}
}
