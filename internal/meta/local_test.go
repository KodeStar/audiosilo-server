package meta

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/pkg/match"
)

// named is rail(...) with a series name.
func named(name, at string, entries ...string) MetaSeries {
	r := rail(at, entries...)
	r.Name = name
	return r
}

// mine is one of the caller's books.
func mine(lib int64, path, series string, index float64, workID string) LocalBook {
	return LocalBook{MetaLocal: MetaLocal{LibraryID: lib, Path: path}, SeriesKey: match.SeriesKey(series), SeriesIndex: index, WorkID: workID}
}

// locals reads each entry's local path ("" = none) off works.
func locals(works []MetaSeriesWork) []string {
	out := make([]string, len(works))
	for i, w := range works {
		if w.Local != nil {
			out[i] = w.Local.Path
		}
	}
	return out
}

var me = MetaLocal{LibraryID: 1, Path: "S/2"}

func TestPlaceLocalCurrentWork(t *testing.T) {
	rails := []MetaSeries{named("S", "2", "one@1", "two@2", "three@3")}
	books := []LocalBook{
		mine(1, "S/2", "S", 2, ""),
		mine(1, "S/2 copy", "S", 2, "two"), // another book of the current work
		mine(1, "S/2 index", "S", 2, ""),   // numbered like it
	}
	got := locals(PlaceLocal(rails, "two", me, books)[0].Works)
	if want := []string{"", "S/2", ""}; !reflect.DeepEqual(got, want) {
		t.Fatalf("locals = %q, want %q", got, want)
	}
}

func TestPlaceLocalRequestedNotByIndex(t *testing.T) {
	// The requested book is numbered 3 locally but is the work at 2: it holds
	// the current work's entry and nothing else.
	rails := []MetaSeries{named("S", "2", "two@2", "three@3")}
	got := locals(PlaceLocal(rails, "two", me, []LocalBook{mine(1, "S/2", "S", 3, "")})[0].Works)
	if want := []string{"S/2", ""}; !reflect.DeepEqual(got, want) {
		t.Fatalf("locals = %q, want %q", got, want)
	}
}

func TestPlaceLocalWorkIDBeatsIndex(t *testing.T) {
	rails := []MetaSeries{named("S", "1", "one@1", "two@2", "five@5")}
	books := []LocalBook{
		mine(1, "S/a", "S", 2, ""),     // numbered 2, work unknown
		mine(1, "S/b", "S", 5, "two"),  // numbered 5 locally, but known to be work "two"
		mine(1, "S/c", "S", 3, "nope"), // known to be a work not on the rail
	}
	got := locals(PlaceLocal(rails, "one", MetaLocal{LibraryID: 1, Path: "S/1"}, books)[0].Works)
	// S/b holds "two" by its work id and is NOT also placed at 5 by its index;
	// S/a loses entry 2 to it; S/c is placed nowhere.
	if want := []string{"S/1", "S/b", ""}; !reflect.DeepEqual(got, want) {
		t.Fatalf("locals = %q, want %q", got, want)
	}
}

func TestPlaceLocalIndexFallback(t *testing.T) {
	rails := []MetaSeries{named("S", "1", "one@1", "half@1.5", "two@2", "omni@1-3", "blank@")}
	books := []LocalBook{mine(1, "S/1.5", "S", 1.5, ""), mine(1, "S/2", "S", 2, ""), mine(1, "S/0", "S", 0, "")}
	got := locals(PlaceLocal(rails, "", MetaLocal{}, books)[0].Works)
	if want := []string{"", "S/1.5", "S/2", "", ""}; !reflect.DeepEqual(got, want) {
		t.Fatalf("locals = %q, want %q", got, want)
	}
}

// TestPlaceLocalRanges: a range entry ("1-3", an omnibus) holds a book at the
// same range; an entry at one number holds a book at it, else a book whose range
// starts there; a book at one number never holds a range entry.
func TestPlaceLocalRanges(t *testing.T) {
	t.Parallel()
	omni := mine(1, "S/omni", "S", 1, "")
	omni.SeriesIndexEnd = 3
	other := mine(1, "S/omni 1-4", "S", 1, "")
	other.SeriesIndexEnd = 4
	rails := []MetaSeries{named("S", "1", "one@1", "two@2", "omni@1-3", "four@4")}
	for name, tc := range map[string]struct {
		books []LocalBook
		want  []string
	}{
		"the omnibus at its range and its start": {[]LocalBook{omni, mine(1, "S/2", "S", 2, "")}, []string{"S/omni", "S/2", "S/omni", ""}},
		"a book at the start first":              {[]LocalBook{omni, mine(1, "S/1", "S", 1, "")}, []string{"S/1", "", "S/omni", ""}},
		"another range only at its start":        {[]LocalBook{other}, []string{"S/omni 1-4", "", "", ""}},
		"a single book holds no range entry":     {[]LocalBook{mine(1, "S/1", "S", 1, ""), mine(1, "S/3", "S", 3, "")}, []string{"S/1", "", "", ""}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := locals(PlaceLocal(rails, "", MetaLocal{}, tc.books)[0].Works); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("locals = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPlaceLocalOnePerEntryTieOrder(t *testing.T) {
	rails := []MetaSeries{named("S", "1", "one@1", "two@2", "three@3")}
	// In preference order as SeriesBooks returns them: library 2 sorts first.
	books := []LocalBook{
		mine(2, "A/3", "S", 3, ""),
		mine(2, "B/3", "S", 3, ""),
		mine(2, "A/2", "S", 2, ""),
		mine(1, "Z/2", "S", 2, ""),
		mine(2, "W/x", "S", 9, "three"),
		mine(1, "Y/x", "S", 9, "three"),
	}
	out := PlaceLocal(rails, "", MetaLocal{LibraryID: 1, Path: "elsewhere"}, books)[0].Works
	// Entry 2: the requested book's library (1) beats library sort order.
	// Entry 3: by work id, library 1 again. One book per entry throughout.
	if got, want := locals(out), []string{"", "Z/2", "Y/x"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("locals = %q, want %q", got, want)
	}
	if out[1].Local.LibraryID != 1 || out[2].Local.LibraryID != 1 {
		t.Fatalf("libraries = %+v %+v", out[1].Local, out[2].Local)
	}
	// Without a preferred library, input order (library sort order, then path)
	// decides.
	out = PlaceLocal(rails, "", MetaLocal{LibraryID: 7}, books)[0].Works
	if got, want := locals(out), []string{"", "A/2", "W/x"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("locals = %q, want %q", got, want)
	}
	out = PlaceLocal(rails, "", MetaLocal{LibraryID: 7}, books[:2])[0].Works
	if got, want := locals(out), []string{"", "", "A/3"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("locals = %q, want %q", got, want)
	}
}

// A book only its title numbers (LocalBook.Titled) never takes an entry from one
// whose own index is that number, though the pick would put it first; it comes
// before an omnibus starting there, as any book at the entry does.
func TestPlaceLocalTitledAfterIndexed(t *testing.T) {
	rails := []MetaSeries{named("S", "1", "one@1", "two@2", "three@3")}
	titled := func(path string, n float64) LocalBook {
		b := mine(1, path, "S", n, "")
		b.Titled, b.Started = true, true
		return b
	}
	omnibus := mine(1, "B/2-3", "S", 2, "")
	omnibus.SeriesIndexEnd = 3
	books := []LocalBook{titled("A, Book 2", 2), titled("A, Book 3", 3), omnibus, mine(1, "C/3", "S", 3, "")}
	out := PlaceLocal(rails, "one", MetaLocal{LibraryID: 1, Path: "S/1"}, books)[0].Works
	if got, want := locals(out), []string{"S/1", "A, Book 2", "C/3"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("locals = %q, want %q", got, want)
	}
}

// A book whose whole title is an entry's, number included, is at that entry
// wherever it sits, never at its title's number (The Eburosi Chronicles holds
// "The Lion Mistress: Book 3" as 7); of two entries of that title it is the one
// at the number, else its number places it. A book's own index comes first.
func TestPlaceLocalWholeTitle(t *testing.T) {
	lion := "The Lion Mistress: Book 3"
	entries := func(view MetaSeries, titles ...string) MetaSeries {
		for i := range view.Works {
			view.Works[i].Title = titles[i]
		}
		return view
	}
	eburosi := func() MetaSeries {
		return entries(named("S", "1", "one@1", "three@3", "lion@7", "extra@"), "One", "The Forever King", lion, "The Dragon Mistress, Book 2")
	}
	titled := func(path, title string, n float64) LocalBook {
		b := mine(1, path, "S", n, "")
		b.Titled, b.Title = true, title
		return b
	}
	matched := titled("L", lion, 3)
	matched.WorkID, matched.Matched = "unlisted", true
	twice := func(three, twin string) MetaSeries {
		return entries(named("S", "1", "one@1", three, "lion@7", twin), "One", "The Forever King", lion, lion)
	}
	for _, tc := range []struct {
		name  string
		rail  MetaSeries
		books []LocalBook
		want  []string
	}{
		{"at its work's entry", eburosi(), []LocalBook{titled("L", "The Lion Mistress (Book 3)", 3)}, []string{"S/1", "", "L", ""}},
		{"an unnumbered entry too", eburosi(), []LocalBook{titled("D", "The Dragon Mistress, Book 2", 2)}, []string{"S/1", "", "", "D"}},
		{"after a book numbered there", eburosi(), []LocalBook{titled("L", lion, 3), mine(1, "Seven", "S", 7, "")}, []string{"S/1", "", "Seven", ""}},
		{"before another title's number", eburosi(), []LocalBook{titled("A", "Saga, Book 7", 7), titled("L", lion, 3)}, []string{"S/1", "", "L", ""}},
		{"its own index wins", eburosi(), []LocalBook{mine(1, "L", "S", 3, "")}, []string{"S/1", "L", "", ""}},
		{"matched to another work", eburosi(), []LocalBook{matched}, []string{"S/1", "L", "", ""}},
		{"not the whole title", eburosi(), []LocalBook{titled("L", "The Lion Mistress: Book 7", 7)}, []string{"S/1", "", "L", ""}},
		{"two entries, one at the number", twice("four@4", "twin@3"), []LocalBook{titled("L", lion, 3)}, []string{"S/1", "", "", "L"}},
		{"two entries, neither there", twice("three@3", "twin@9"), []LocalBook{titled("L", lion, 3)}, []string{"S/1", "L", "", ""}},
		// A number an admin cleared (0) leaves the whole title alone.
		{"cleared, at its work's entry", eburosi(), []LocalBook{titled("L", lion, 0)}, []string{"S/1", "", "L", ""}},
		{"cleared, no entry of its title", entries(named("S", "1", "one@1", "three@3", "nought@0", "extra@"), "One", "Three", "Nought", "Extra"),
			[]LocalBook{titled("L", lion, 0)}, []string{"S/1", "", "", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := PlaceLocal([]MetaSeries{tc.rail}, "one", MetaLocal{LibraryID: 1, Path: "S/1"}, tc.books)[0].Works
			if got := locals(out); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("locals = %q, want %q", got, tc.want)
			}
		})
	}

	// An ordering that lists the work places the book there alone, though the
	// main view, which doesn't, has it at its number.
	main := named("S", "1", "one@1", "three@3")
	main.Orderings = []MetaSeriesOrdering{{Name: "S", Works: entries(named("S", "1", "three@3", "lion@7"), "The Forever King", lion).Works}}
	out := PlaceLocal([]MetaSeries{main}, "one", MetaLocal{LibraryID: 1, Path: "S/1"}, []LocalBook{titled("L", lion, 3)})[0]
	if got := locals(out.Works); !reflect.DeepEqual(got, []string{"S/1", "L"}) {
		t.Errorf("main locals = %q", got)
	}
	if got := locals(out.Orderings[0].Works); !reflect.DeepEqual(got, []string{"", "L"}) {
		t.Errorf("ordering locals = %q", got)
	}

	// One that lists a second work of that title keeps the book where the main
	// view has it, not at its number as well.
	main = entries(named("S", "1", "one@1", "lion@7"), "One", lion)
	main.Orderings = []MetaSeriesOrdering{{Name: "S", Works: twice("three@3", "twin@9").Works}}
	out = PlaceLocal([]MetaSeries{main}, "one", MetaLocal{LibraryID: 1, Path: "S/1"}, []LocalBook{titled("L", lion, 3)})[0]
	if got := locals(out.Orderings[0].Works); !reflect.DeepEqual(got, []string{"S/1", "", "L", ""}) {
		t.Errorf("ordering with two works locals = %q", got)
	}
}

// A book limited to its own author's works (LocalBook.By) is placed by its
// position, range or whole title only at one of those, and leaves any other entry
// to the next book; its known work places it whoever that is by.
func TestPlaceLocalByItsAuthor(t *testing.T) {
	rail := named("S", "1", "one@1", "two@2", "three@3", "four@4")
	rail.Works[2].Title = "Bob's: Book 2"
	for i, author := range []string{"Ann", "Ann", "Bob", "Ann"} {
		rail.Works[i].Authors = []MetaPersonRef{{Name: author}}
	}
	bobs := func(path string, n float64, with func(*LocalBook)) LocalBook {
		b := mine(2, path, "S", n, "")
		b.By = func(w MetaSeriesWork) bool { return w.Authors[0].Name == "Bob" }
		if with != nil {
			with(&b)
		}
		return b
	}
	titled := func(title string) func(*LocalBook) {
		return func(b *LocalBook) { b.Titled, b.Title = true, title }
	}
	for _, tc := range []struct {
		name  string
		books []LocalBook
		want  []string
	}{
		{"at another's number", []LocalBook{bobs("B", 2, nil)}, []string{"S/1", "", "", ""}},
		{"at his own", []LocalBook{bobs("B", 3, nil)}, []string{"S/1", "", "B", ""}},
		{"a range from another's", []LocalBook{bobs("B", 2, func(b *LocalBook) { b.SeriesIndexEnd = 3 })}, []string{"S/1", "", "", ""}},
		{"the next book holds it", []LocalBook{bobs("B", 2, nil), mine(1, "A", "S", 2, "")}, []string{"S/1", "A", "", ""}},
		{"his whole title", []LocalBook{bobs("B", 2, titled("Bob's, Book 2"))}, []string{"S/1", "", "B", ""}},
		{"his known work", []LocalBook{bobs("B", 2, func(b *LocalBook) { b.WorkID = "four" })}, []string{"S/1", "", "", "B"}},
	} {
		out := PlaceLocal([]MetaSeries{rail}, "one", MetaLocal{LibraryID: 1, Path: "S/1"}, tc.books)[0].Works
		if got := locals(out); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: locals = %q, want %q", tc.name, got, tc.want)
		}
	}
	rail.Works[2].Authors[0].Name = "Ann" // of that whole title, but hers
	out := PlaceLocal([]MetaSeries{rail}, "one", MetaLocal{LibraryID: 1, Path: "S/1"}, []LocalBook{bobs("B", 2, titled("Bob's, Book 2"))})[0].Works
	if got := locals(out); !reflect.DeepEqual(got, []string{"S/1", "", "", ""}) {
		t.Errorf("another's whole title: locals = %q", got)
	}
}

// RailPlaces is where the rail a local series is, by a looser name too, places a
// book its title numbers: at its work, else at the work of its whole title, as
// PlaceLocal does, else at its title's number; nowhere at a work with no number.
func TestRailPlaces(t *testing.T) {
	rail := named("The Eburosi Chronicles", "1", "one@1", "lion@7", "pair@8-9", "extra@")
	rail.ID = "eburosi"
	for i, title := range []string{"One", "The Lion Mistress: Book 3", "Pair", "The Dragon Mistress, Book 2"} {
		rail.Works[i].Title = title
	}
	another := named("Another", "1", "one@5")
	another.ID = "another"
	rail.Orderings = []MetaSeriesOrdering{{ID: "chrono", Name: "Eburosi Chronological", Works: named("", "", "one@4").Works}}
	rails := []MetaSeries{another, rail}
	for _, tc := range []struct {
		series, work, title string
		n, start, end       float64
	}{
		{"Eburosi Chronicles", "", "The Lion Mistress (Book 3)", 3, 7, 0},
		{"Eburosi Chronicles", "", "Saga, Book 3", 3, 3, 0},
		{"Eburosi Chronicles", "one", "Saga, Book 3", 3, 1, 0},
		{"Eburosi Chronicles", "pair", "Saga, Book 3", 3, 8, 9},
		{"Eburosi Chronicles", "unlisted", "Saga, Book 3", 3, 3, 0},
		{"Eburosi Chronicles", "unlisted", "The Lion Mistress: Book 3", 3, 3, 0}, // known to be another
		{"Eburosi Chronicles", "", "The Dragon Mistress, Book 2", 2, 0, 0},
		{"Eburosi Chronological", "one", "Saga, Book 3", 3, 4, 0},
		{"Elsewhere", "one", "The Lion Mistress: Book 3", 3, 3, 0},
	} {
		places := PlacesIn(rails, tc.series)
		if start, end := places.Place(places.Work(tc.work, tc.title, tc.n), tc.n); start != tc.start || end != tc.end {
			t.Errorf("%s: %q (%s) = %v-%v, want %v-%v", tc.series, tc.title, tc.work, start, end, tc.start, tc.end)
		}
	}
}

func TestPlaceLocalFoldedSeriesNames(t *testing.T) {
	rails := []MetaSeries{named("The Expanse", "1", "one@1", "two@2", "three@3")}
	books := []LocalBook{
		mine(1, "E/2", "the  expanse!", 2, ""),
		mine(1, "E/3", "Thé Éxpanse", 3, ""),
		mine(1, "O/1", "Expanse Origins", 1, ""), // another series numbered 1
	}
	got := locals(PlaceLocal(rails, "", MetaLocal{}, books)[0].Works)
	if want := []string{"", "E/2", "E/3"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("locals = %q, want %q", got, want)
	}
}

func TestPlaceLocalRailsByName(t *testing.T) {
	// Two rails: a book is placed by index only on the rail named like its series.
	rails := []MetaSeries{named("Discworld", "1", "a@1", "b@2"), named("Witches", "1", "c@1", "d@2")}
	out := PlaceLocal(rails, "", MetaLocal{}, []LocalBook{mine(1, "D/2", "Discworld", 2, ""), mine(1, "W/1", "Witches", 1, "")})
	if got, want := locals(out[0].Works), []string{"", "D/2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("discworld = %q, want %q", got, want)
	}
	if got, want := locals(out[1].Works), []string{"W/1", ""}; !reflect.DeepEqual(got, want) {
		t.Fatalf("witches = %q, want %q", got, want)
	}
}

func TestPlaceLocalOrderings(t *testing.T) {
	r := named("Narnia", "1", "lww@1", "pc@2", "mn@6")
	r.Orderings = []MetaSeriesOrdering{
		{ID: "chrono", Name: "Narnia (Chronological)", Position: "2", Works: []MetaSeriesWork{
			{ID: "mn", Position: "1"}, {ID: "lww", Position: "2"}, {ID: "hb", Position: "3"}, {ID: "pc", Position: "4"},
		}},
	}
	books := []LocalBook{
		mine(1, "N/6", "Narnia", 6, ""),                    // by index on the main view (mn)
		mine(1, "N/2", "Narnia", 2, ""),                    // by index on the main view (pc)
		mine(1, "C/3", "Narnia (Chronological)", 3, ""),    // by index on the chronological view only
		mine(1, "N/4", "Narnia", 4, ""),                    // numbered 4: no main entry, and not chrono-named
		mine(1, "C/x", "Narnia (Chronological)", 0, "lww"), // a copy of the current work
	}
	out := PlaceLocal([]MetaSeries{r}, "lww", MetaLocal{LibraryID: 1, Path: "N/1"}, books)
	if got, want := locals(out[0].Works), []string{"N/1", "N/2", "N/6"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("main = %q, want %q", got, want)
	}
	// The ordering follows the main view by work (mn = N/6, pc = N/2, never by
	// their chronological positions), and places by index only a book of a
	// series named like the ordering.
	if got, want := locals(out[0].Orderings[0].Works), []string{"N/6", "N/1", "C/3", "N/2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("chronological = %q, want %q", got, want)
	}
}

// A book matched in the console to a work the main view doesn't list holds
// its own position there; an ordering listing that work (a novella) places it
// by its work alone, never also where the main view placed it by its index.
func TestPlaceLocalMatchedOnOneEntry(t *testing.T) {
	t.Parallel()
	r := named("S", "1", "one@1", "two@2", "three@3")
	r.Orderings = []MetaSeriesOrdering{{ID: "chrono", Name: "S (Chronological)", Works: []MetaSeriesWork{
		{ID: "one", Position: "1"}, {ID: "novella", Position: "2"}, {ID: "two", Position: "3"}, {ID: "three", Position: "4"},
	}}}
	special := mine(1, "S/2 novella", "S", 2, "novella")
	special.Matched = true
	out := PlaceLocal([]MetaSeries{r}, "one", MetaLocal{LibraryID: 1, Path: "S/1"}, []LocalBook{special})
	if got, want := locals(out[0].Works), []string{"S/1", "S/2 novella", ""}; !reflect.DeepEqual(got, want) {
		t.Fatalf("main = %q, want %q", got, want)
	}
	if got, want := locals(out[0].Orderings[0].Works), []string{"S/1", "S/2 novella", "", ""}; !reflect.DeepEqual(got, want) {
		t.Fatalf("chronological = %q, want %q", got, want)
	}
}

func TestPlaceLocalDoesNotMutate(t *testing.T) {
	r := named("S", "1", "one@1", "two@2")
	r.Orderings = []MetaSeriesOrdering{{ID: "o", Name: "S", Works: []MetaSeriesWork{{ID: "two", Position: "1"}}}}
	rails := []MetaSeries{r}
	before, _ := json.Marshal(rails)
	books := []LocalBook{mine(2, "S/2", "S", 2, ""), mine(1, "S/1b", "S", 1, "")}
	booksBefore := append([]LocalBook(nil), books...)

	out := PlaceLocal(rails, "one", MetaLocal{LibraryID: 1, Path: "S/1"}, books)
	if after, _ := json.Marshal(rails); string(after) != string(before) {
		t.Fatalf("rails modified:\n%s\n%s", before, after)
	}
	if !reflect.DeepEqual(books, booksBefore) {
		t.Fatalf("books reordered: %+v", books)
	}
	if out[0].Works[1].Local == nil || out[0].Orderings[0].Works[0].Local == nil {
		t.Fatalf("copy not annotated: %+v", out)
	}
	if PlaceLocal(nil, "one", me, books) != nil {
		t.Fatal("no rails should stay nil")
	}
}

// TestNextEntry: the entry after the current work, by position, passing over
// the entries skip reports (the smallest position left, ties in rail order).
func TestNextEntry(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		rail    MetaSeries
		skipped string // the work ids skip reports, "|"-separated
		want    string // "" = none left
		wantOK  bool
	}{
		"next by position":     {rail("2", "c@3", "a@1", "cur@2", "d@4"), "", "c", true},
		"a novella counts":     {rail("1", "a@1", "b@2", "half@1.5"), "", "half", true},
		"unnumbered skipped":   {rail("1", "cur@1", "omni@1-3", "x@", "b@2"), "", "b", true},
		"last":                 {rail("3", "a@1", "b@2", "cur@3"), "", "", true},
		"ties keep rail order": {rail("1", "cur@1", "b@2", "b2@2"), "", "b", true},
		"own entry when blank": {rail("", "a@1", "cur@2", "c@3"), "", "c", true},
		"unreadable position":  {rail("one", "cur@one", "b@4"), "", "", false},
		// A range ("1-3", an omnibus): the current work by its end, an entry by
		// its start, a single position before a range at one start.
		"after a range's end":           {rail("1-3", "cur@1-3", "b@2", "c@4"), "", "c", true},
		"own range entry when blank":    {rail("", "b@2", "cur@1-3", "c@4"), "", "c", true},
		"a range entry is next":         {rail("0.5", "cur@0.5", "omni@1-3", "d@4"), "", "omni", true},
		"a single before a range":       {rail("1", "cur@1", "omni@2-4", "b@2"), "", "b", true},
		"an omnibus swallows no book":   {rail("2", "omni@1-3", "cur@2", "c@3"), "", "c", true},
		"a range past the bound is not": {rail("1", "cur@1", "big@2-500", "c@3"), "", "c", true},
		"current work skipped":          {rail("1", "cur@1", "cur@2", "b@3"), "", "b", true},
		"equal position skipped":        {rail("2", "a@2", "cur@2", "b@3"), "", "b", true},
		"skip passes over":              {rail("1", "cur@1", "d@4", "b@2", "c@3"), "b", "c", true},
		"skip within a tie":             {rail("1", "cur@1", "b@2", "b2@2", "c@3"), "b", "b2", true},
		"every later one skips":         {rail("1", "cur@1", "b@2", "c@3"), "b|c", "", true},
	} {
		t.Run(name, func(t *testing.T) {
			var skip func(MetaSeriesWork) bool
			if tc.skipped != "" {
				skip = func(w MetaSeriesWork) bool { return slices.Contains(strings.Split(tc.skipped, "|"), w.ID) }
			}
			i, ok := nextEntry(tc.rail, "cur", skip)
			got := ""
			if i >= 0 {
				got = tc.rail.Works[i].ID
			}
			if got != tc.want || ok != tc.wantOK {
				t.Fatalf("nextEntry = %q, %v; want %q, %v", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestSeriesNames(t *testing.T) {
	r := named("Main", "1")
	r.Orderings = []MetaSeriesOrdering{{Name: "Chronological"}}
	got := SeriesNames([]MetaSeries{r, named("Other", "2")})
	if want := []string{"Main", "Chronological", "Other"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("SeriesNames = %q, want %q", got, want)
	}
}

func TestSeriesAliases(t *testing.T) {
	t.Parallel()
	ordered := func(name string, orderings ...string) MetaSeries {
		r := named(name, "1")
		r.ID = name
		for _, o := range orderings {
			r.Orderings = append(r.Orderings, MetaSeriesOrdering{Name: o})
		}
		return r
	}
	for _, tc := range []struct {
		name  string
		rails []MetaSeries
		names []string
		want  map[string][]string
	}{
		{"an article", []MetaSeries{ordered("Saga")}, []string{"The Saga"}, map[string][]string{"thesaga": {"saga"}}},
		{"a trailing Series", []MetaSeries{ordered("The Saga")}, []string{"Saga Series"}, map[string][]string{"sagaseries": {"thesaga"}}},
		{"an equal name", []MetaSeries{ordered("the  Sága!")}, []string{"The Saga"}, map[string][]string{}},
		{"an equal name before a loose one", []MetaSeries{ordered("Saga"), ordered("The Saga")}, []string{"The Saga"}, map[string][]string{}},
		{"an equal ordering before a loose main name", []MetaSeries{ordered("Saga"), ordered("Other", "The Saga")}, []string{"The Saga"}, map[string][]string{}},
		{"a main name before an ordering", []MetaSeries{ordered("Other", "Saga Series"), ordered("Saga")}, []string{"The Saga"}, map[string][]string{"thesaga": {"saga"}}},
		{"an ordering alone", []MetaSeries{ordered("Other", "Saga")}, []string{"The Saga"}, map[string][]string{"thesaga": {"saga"}}},
		{"two rails", []MetaSeries{ordered("Saga"), ordered("Saga Series")}, []string{"The Saga"}, map[string][]string{"thesaga": {"saga", "sagaseries"}}},
		{"another series", []MetaSeries{ordered("Saga")}, []string{"Saga Chronicles", "!!", ""}, map[string][]string{}},
		{"another script", []MetaSeries{ordered("Метро 2033")}, []string{"Сталкер 2033"}, map[string][]string{}},
	} {
		if got := SeriesAliases(tc.rails, tc.names); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: SeriesAliases(%q) = %v, want %v", tc.name, tc.names, got, tc.want)
		}
	}
}

// TestWithWorkIDs: a book the cache knows is placed by its work (here a novella
// numbered like volume 2 holds no slot), the rest by series index; the books
// given are not modified.
func TestWithWorkIDs(t *testing.T) {
	svc := NewService("http://meta.invalid", nil)
	cachePut(svc.cache, nsASIN.key("B0NOVELLA"), &Enrichment{Matched: true, Work: &MetaWork{ID: "novella"}}, positiveTTL)
	env := &Enrichment{Work: &MetaWork{ID: "one"}, Series: []MetaSeries{named("S", "1", "one@1", "two@2", "novella@2.5")}}
	books := []LocalBook{
		{MetaLocal: MetaLocal{LibraryID: 1, Path: "S/novella"}, SeriesKey: "s", SeriesIndex: 2, ASIN: "B0NOVELLA"},
		{MetaLocal: MetaLocal{LibraryID: 1, Path: "S/2"}, SeriesKey: "s", SeriesIndex: 2},
	}
	place := func(svc *Service, books []LocalBook) []string {
		requested := MetaLocal{LibraryID: 1, Path: "S/1"}
		return locals(PlaceLocal(env.Series, env.Work.ID, requested, svc.WithWorkIDs(context.Background(), requested, books))[0].Works)
	}
	got := place(svc, books)
	if want := []string{"S/1", "S/2", "S/novella"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("placed = %q, want %q", got, want)
	}
	if books[0].WorkID != "" || env.Series[0].Works[0].Local != nil {
		t.Fatal("WithWorkIDs modified its input")
	}

	// After a restart the memory is empty, but the novella's enrichment is in
	// the store: it is placed by its work id still, not by its index.
	store := newMemStore()
	store.put(StoredEntry{Key: nsASIN.key("B0NOVELLA"), Version: storeVersion, Source: "http://meta.invalid",
		Payload: []byte(`{"matched":true,"work":{"id":"novella"}}`), Expires: time.Now().Add(time.Hour)})
	restarted := NewService("http://meta.invalid", nil)
	restarted.SetStore(store)
	got = place(restarted, books)
	if want := []string{"S/1", "S/2", "S/novella"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("placed after a restart = %q, want %q", got, want)
	}

	// requested is placed on env's work's entry whatever its own work id, so
	// its identifiers are never looked up: the store is not read for it.
	fresh := NewService("http://meta.invalid", nil)
	fresh.SetStore(store)
	loads := store.loads.Load()
	mine := []LocalBook{{MetaLocal: MetaLocal{LibraryID: 1, Path: "S/1"}, SeriesKey: "s", SeriesIndex: 1, ASIN: "B0REQUESTED"}}
	got = place(fresh, mine)
	if want := []string{"S/1", "", ""}; !reflect.DeepEqual(got, want) || store.loads.Load() != loads {
		t.Fatalf("requested: placed %q (want %q), store reads %d", got, want, store.loads.Load()-loads)
	}
}

func TestRailOrder(t *testing.T) {
	t.Parallel()
	watch := named("City Watch", "1")
	watch.Orderings = []MetaSeriesOrdering{{Name: "Watch (Chronological)"}}
	rails := []MetaSeries{named("Ankh-Morpork", "3"), watch, named("Discworld", "8"), named("Other", "2")}
	for name, tc := range map[string]struct {
		names []string
		want  []int
	}{
		"main series first, then the others in list order": {[]string{"discworld!", "City Watch"}, []int{2, 1, 0, 3}},
		"the list order, not the envelope's":               {[]string{"City Watch", "Discworld"}, []int{1, 2, 0, 3}},
		"an ordering's name":                               {[]string{"Watch (chronological)"}, []int{1, 0, 2, 3}},
		"no series: envelope order":                        {nil, []int{0, 1, 2, 3}},
		"no rail matches: envelope order":                  {[]string{"Unknown", "!!"}, []int{0, 1, 2, 3}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := railOrder(rails, tc.names); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("railOrder = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestNextRail: the rail that decides is the first, in the book's own order
// (railOrder), with an entry after the current work that doesn't step back, and
// the entry is that rail's first such one; an ended rail or an unreadable
// position is passed over. A step back is an entry at or before the current work
// on a rail ranked above it (both numbered), and it passes over that entry, not
// the rail: after The Silver Chair (chronological 6, publication 4) the
// publication order's next, The Horse and His Boy, is chronological 3 and The
// Magician's Nephew chronological 1, so The Last Battle decides. Nothing
// deciding is -1.
func TestNextRail(t *testing.T) {
	t.Parallel()
	rails := []MetaSeries{
		named("Alpha", "1", "cur@1", "a2@2"),
		named("Ended", "2", "x@1", "cur@2"),
		named("Beta", "1", "cur@1", "b2@2"),
		named("Odd", "one", "cur@one", "z@4"),
	}
	chrono := named("Narnia", "6", "mn@1", "lww@2", "hhb@3", "pc@4", "vdt@5", "cur@6", "lb@7")
	ended := named("Narnia", "6", "mn@1", "lww@2", "hhb@3", "pc@4", "vdt@5", "cur@6")
	publication := named("Narnia (Publication)", "4", "lww@1", "pc@2", "vdt@3", "cur@4", "hhb@5", "mn@6", "lb@7")
	loops := named("Narnia (Publication)", "4", "lww@1", "pc@2", "vdt@3", "cur@4", "hhb@5", "mn@6")
	for name, tc := range map[string]struct {
		rails []MetaSeries
		names []string
		want  int
		entry string // the deciding entry's work, when want >= 0
	}{
		"main series' rail first":  {rails, []string{"Beta"}, 2, "b2"},
		"envelope order otherwise": {rails, []string{"Gamma"}, 0, "a2"},
		"a listed series next":     {rails, []string{"Gamma", "Beta"}, 2, "b2"},
		"an ended rail passed":     {rails[1:3], []string{"Ended", "Beta"}, 1, "b2"},
		"every rail ended":         {rails[1:2], []string{"Ended"}, -1, ""},
		"no current position":      {rails[3:], nil, -1, ""},
		// The publication order's next two loop back chronologically, so they
		// are passed over and The Last Battle (on no rail above) decides.
		"steps back on a rail above: the next later entry": {[]MetaSeries{publication, ended}, []string{"Narnia", "Narnia (Publication)"}, 0, "lb"},
		// Denied: every later entry loops back.
		"denied: every later entry steps back": {[]MetaSeries{loops, ended}, []string{"Narnia", "Narnia (Publication)"}, -1, ""},
		// Allowed: the publication order ranked first has no rail above to step
		// back on, so it decides with The Horse and His Boy though the
		// chronological rail below it continues.
		"allowed: ranked first over a continuing rail": {[]MetaSeries{publication, chrono}, []string{"Narnia (Publication)", "Narnia"}, 0, "hhb"},
		// The chronological rail decides itself when it continues.
		"the main series decides": {[]MetaSeries{publication, chrono}, []string{"Narnia", "Narnia (Publication)"}, 1, "lb"},
		// A step back judged only on rails ranked above: ranked first, the
		// publication order decides with The Horse and His Boy.
		"no rail above": {[]MetaSeries{publication, ended}, []string{"Narnia (Publication)", "Narnia"}, 0, "hhb"},
		// A range: the omnibus the listener is in (1-3 on the rail above, ended
		// there) holds b2, so the next rail's b2 steps back and e decides; on a
		// rail of its own the omnibus is followed after its end.
		"steps back inside a range above": {[]MetaSeries{named("Main", "1-3", "b1@1", "cur@1-3", "b2@2"), named("Other", "1", "cur@1", "b2@2", "e@5")}, []string{"Main", "Other"}, 1, "e"},
		"after a range":                   {[]MetaSeries{named("Main", "1-3", "cur@1-3", "b2@2", "d@4")}, []string{"Main"}, 0, "d"},
		// Unnumbered on the rail above: no step back to judge.
		"unnumbered on the rail above": {[]MetaSeries{named("Beta", "1", "cur@1", "b2@2"), named("Alpha", "", "cur@", "b2@")}, []string{"Alpha", "Beta"}, 0, "b2"},
	} {
		t.Run(name, func(t *testing.T) {
			got, entry := NextRail(tc.rails, "cur", tc.names)
			gotEntry := ""
			if got >= 0 {
				gotEntry = tc.rails[got].Works[entry].ID
			} else if entry != -1 {
				t.Fatalf("NextRail entry = %d with no rail, want -1", entry)
			}
			if got != tc.want || gotEntry != tc.entry {
				t.Fatalf("NextRail = %d (%q), want %d (%q)", got, gotEntry, tc.want, tc.entry)
			}
		})
	}
}

// others reads each entry's local_others paths off works (nil = none).
func others(works []MetaSeriesWork) [][]string {
	out := make([][]string, len(works))
	for i, w := range works {
		for _, l := range w.LocalOthers {
			out[i] = append(out[i], l.Path)
		}
	}
	return out
}

// TestPlaceLocalPickTable (server#241): of several recordings of the next work
// the pick is one read by the narrator of the book just finished, then one
// started and not finished, then one in its library, then one not known to be
// abridged, then the books' own order; the rest ride as local_others in that
// order.
func TestPlaceLocalPickTable(t *testing.T) {
	rails := []MetaSeries{named("S", "1", "one@1", "two@2")}
	requested := MetaLocal{LibraryID: 1, Path: "S/1"}
	book := func(lib int64, path, narrator string, started, abridged bool) LocalBook {
		b := mine(lib, path, "S", 2, "two")
		b.Narrator, b.Started, b.Abridged = narrator, started, abridged
		return b
	}
	finished := mine(1, "S/1", "S", 1, "one")
	finished.Narrator = "R. C. Bray"
	for _, tc := range []struct {
		name  string
		books []LocalBook
		want  []string // the pick, then local_others
	}{
		{"same narrator beats started, library and abridged",
			[]LocalBook{book(1, "A", "Kemper", true, false), book(2, "B", " r.c.  BRAY ", false, true)},
			[]string{"B", "A"}},
		{"started beats library and abridged",
			[]LocalBook{book(1, "A", "Kemper", false, false), book(2, "B", "Abe", true, true)},
			[]string{"B", "A"}},
		{"same library beats abridged",
			[]LocalBook{book(2, "A", "Kemper", false, false), book(1, "B", "Abe", false, true)},
			[]string{"B", "A"}},
		{"unabridged beats the books' order",
			[]LocalBook{book(1, "A", "Kemper", false, true), book(1, "B", "Abe", false, false)},
			[]string{"B", "A"}},
		{"then the books' order (library sort order, then path)",
			[]LocalBook{book(2, "C", "Kemper", false, false), book(2, "A", "Abe", false, false), book(1, "Z", "Zed", true, false), book(1, "Y", "Yan", true, false)},
			[]string{"Z", "Y", "C", "A"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			works := PlaceLocal(rails, "one", requested, append([]LocalBook{finished}, tc.books...))[0].Works
			got := append([]string{works[1].Local.Path}, others(works)[1]...)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("pick + others = %q, want %q", got, tc.want)
			}
			// The current work's entry is the requested book, alone.
			if works[0].Local == nil || *works[0].Local != requested || works[0].LocalOthers != nil {
				t.Fatalf("current entry = %+v", works[0])
			}
		})
	}
	// Without the requested book among the books, no narrator is preferred.
	works := PlaceLocal(rails, "one", requested, []LocalBook{book(2, "A", "", false, false), book(2, "B", "R. C. Bray", false, false)})[0].Works
	if works[1].Local.Path != "A" {
		t.Fatalf("pick without a narrator = %+v", works[1].Local)
	}
}

// TestPlaceLocalOthers: local_others lists every other recording of an entry's
// work once (a book in several series is a candidate in each), on the current
// work's entry too (every book of the work but the requested one), and in an
// alternate ordering as in the main view; an entry placed by its index has none.
func TestPlaceLocalOthers(t *testing.T) {
	r := named("S", "1", "one@1", "two@2", "three@3")
	r.Orderings = []MetaSeriesOrdering{{Name: "Chronological", Works: r.Works}}
	requested := MetaLocal{LibraryID: 1, Path: "S/1"}
	books := []LocalBook{
		mine(1, "S/1", "S", 1, "one"),
		mine(1, "S/1 other", "S", 1, "one"),
		mine(1, "S/2 a", "S", 2, "two"),
		mine(1, "S/2 a", "Other series", 7, "two"), // the same book in another series
		mine(1, "S/2 b", "S", 2, "two"),
		mine(1, "S/3", "S", 3, ""),
		mine(1, "S/3 too", "S", 3, ""),
	}
	out := PlaceLocal([]MetaSeries{r}, "one", requested, books)
	for _, view := range [][]MetaSeriesWork{out[0].Works, out[0].Orderings[0].Works} {
		if got, want := locals(view), []string{"S/1", "S/2 a", "S/3"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("locals = %q, want %q", got, want)
		}
		if got, want := others(view), [][]string{{"S/1 other"}, {"S/2 b"}, nil}; !reflect.DeepEqual(got, want) {
			t.Fatalf("others = %q, want %q", got, want)
		}
	}
	// The rails passed in are never annotated.
	for _, w := range r.Works {
		if w.Local != nil || w.LocalOthers != nil {
			t.Fatalf("input rail annotated: %+v", w)
		}
	}
}

// TestPlaceLocalOwnWork: an entry only ever lists recordings of its own work.
// The entry the envelope is for holds requested beside the envelope's work's
// other books, whatever requested's recorded match: a book of the matched work
// stays on that work's entry, never on two.
func TestPlaceLocalOwnWork(t *testing.T) {
	rails := []MetaSeries{named("S", "2", "one@1", "two@2", "three@3")}
	requested := MetaLocal{LibraryID: 1, Path: "S/2"}
	books := []LocalBook{
		mine(1, "S/2", "S", 2, "three"), // matched in the console to "three"
		mine(1, "S/2 by asin", "S", 2, "two"),
		mine(1, "S/2 other", "S", 2, "two"),
		mine(1, "S/3", "S", 3, "three"),
	}
	for _, work := range []string{"three", "two", ""} {
		books[0].WorkID = work
		works := PlaceLocal(rails, "two", requested, books)[0].Works
		if got, want := locals(works), []string{"", "S/2", "S/3"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("requested's work %q: locals = %q, want %q", work, got, want)
		}
		if got, want := others(works), [][]string{nil, {"S/2 by asin", "S/2 other"}, nil}; !reflect.DeepEqual(got, want) {
			t.Fatalf("requested's work %q: others = %q, want %q", work, got, want)
		}
	}
}

// identified is one of the local_others tests' books: work's recording at path
// in library lib, in series "S" at 1, with asin and isbn.
func identified(lib int64, path, work, asin, isbn string) LocalBook {
	b := mine(lib, path, "S", 1, work)
	b.ASIN, b.ISBN = asin, isbn
	return b
}

// placeIdentified places books (identified) on the local_others tests' rail,
// "S" holding works one and two, for requested (work one): its entries.
func placeIdentified(requested MetaLocal, books ...LocalBook) []MetaSeriesWork {
	return PlaceLocal([]MetaSeries{named("S", "1", "one@1", "two@2")}, "one", requested, books)[0].Works
}

// TestPlaceLocalOthersDropCopies: local_others never holds a copy of the
// entry's book (the pick, or requested on its own entry) sharing its ASIN, or
// its ISBN when the copy has no ASIN, in normalized form, as /item's
// other_recordings leaves it out; a book with another ASIN stays.
func TestPlaceLocalOthersDropCopies(t *testing.T) {
	works := placeIdentified(MetaLocal{LibraryID: 1, Path: "S/1"},
		identified(1, "S/1", "one", "B0ONE", "978-0-00-000001-1"),
		identified(1, "S/1 copy", "one", "", "9780000000011"),
		identified(1, "S/1 other", "one", "B0OTHER", ""),
		identified(1, "S/1 zed", "one", "B0ZED", "978 0000000011"), // another ASIN: the pick's ISBN never merges it
		identified(1, "S/2 a", "two", "B0TWO", ""),
		identified(1, "S/2 a copy", "two", " b0two ", ""),
		identified(1, "S/2 b", "two", "B0TWOB", ""),
	)
	if got, want := others(works), [][]string{{"S/1 other", "S/1 zed"}, {"S/2 b"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("others = %q, want %q", got, want)
	}
	if works[1].Local == nil || works[1].Local.Path != "S/2 a" {
		t.Fatalf("pick = %+v", works[1].Local)
	}
}

// TestPlaceLocalCurrentOthersInListOrder: the entry the envelope is for tells
// a recording's copies apart in the order its books come in (/item's
// other_recordings'), not the pick's. A book with an ISBN alone is a copy only
// of a recording before it carrying that ISBN: the pick's order, which puts
// requested's narrator first, would drop it though /item lists it.
func TestPlaceLocalCurrentOthersInListOrder(t *testing.T) {
	read := func(b LocalBook, narrator string) LocalBook {
		b.Narrator = narrator
		return b
	}
	works := placeIdentified(MetaLocal{LibraryID: 1, Path: "S/1"},
		read(identified(1, "S/1", "one", "B0ONE", ""), "Bray"),
		read(identified(1, "S/1 isbn", "one", "", "9780000000011"), "Abe"),
		read(identified(1, "S/1 both", "one", "B0BOTH", "978-0-00-000001-1"), "Bray"),
		read(identified(1, "S/1 isbn again", "one", "", "9780000000011"), "Bray"),
	)
	if got, want := others(works)[0], []string{"S/1 both", "S/1 isbn"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("others = %q, want %q", got, want)
	}
}

// TestPlaceLocalOthersOneEach (server#241): local_others lists each other
// recording once. Of copies of one (a shared ASIN, else ISBN, normalized) the
// first in the pick's order is listed, the requested library's before
// another's; a book with neither identifier is never taken for a copy.
func TestPlaceLocalOthersOneEach(t *testing.T) {
	works := placeIdentified(MetaLocal{LibraryID: 1, Path: "Porter/1"},
		identified(2, "Jung/1", "one", " b0jung ", ""), // a copy, in another library
		identified(1, "Porter/1", "one", "B0PORTER", ""),
		identified(1, "Jung/1", "one", "B0JUNG", "978-0-00-000002-2"),
		identified(1, "Untagged/1", "one", "", ""),
		identified(2, "Untagged/1", "one", "", ""),
		identified(1, "S/2 a", "two", "B0TWO", ""),
		identified(1, "S/2 b", "two", "B0TWOB", "9780000000035"),
		identified(2, "S/2 b copy", "two", "", "978-0-00-000003-5"),
		identified(1, "S/2 c", "two", "B0TWOC", ""),
	)
	want := [][]string{{"Jung/1", "Untagged/1", "Untagged/1"}, {"S/2 b", "S/2 c"}}
	if got := others(works); !reflect.DeepEqual(got, want) {
		t.Fatalf("others = %q, want %q", got, want)
	}
	if l := works[0].LocalOthers[0]; l.LibraryID != 1 {
		t.Fatalf("copy kept = %+v, want the requested library's", l)
	}
}

// TestContested (server#413): the caller's progress is read only for the books
// the pick chooses between: two or more of one work, or with no work two or
// more numbered books of one series; requested never, and none at all for the
// usual envelope, one book a work.
func TestContested(t *testing.T) {
	requested := MetaLocal{LibraryID: 1, Path: "S/1"}
	one := []LocalBook{
		mine(1, "S/1", "S", 1, "one"),
		mine(1, "S/1 copy", "S", 1, "one"), // the current work's one other book: no choice
		mine(1, "S/2", "S", 2, "two"),
		mine(1, "S/2", "Other", 4, "two"), // one book in two series
		mine(1, "S/3", "S", 3, ""),
		mine(1, "S/4", "S", 4, ""), // another position of the series: no choice
	}
	if got := Contested("one", requested, one); len(got) != 0 {
		t.Fatalf("one book a work: contested %v, want none", got)
	}
	two := append(slices.Clone(one), mine(2, "S/2 b", "S", 2, "two"), mine(1, "S/3 b", " s ", 3, ""))
	want := []MetaLocal{{LibraryID: 1, Path: "S/2"}, {LibraryID: 1, Path: "S/3"}, {LibraryID: 2, Path: "S/2 b"}, {LibraryID: 1, Path: "S/3 b"}}
	if got := Contested("one", requested, two); !reflect.DeepEqual(got, want) {
		t.Fatalf("contested %v, want %v", got, want)
	}
	// A copy of requested on another work's entry is placed nowhere, so it is
	// not one of that work's choices.
	self := identified(1, "S/1", "one", "B0ONE", "")
	copied := []LocalBook{self, identified(1, "S/1 copy", "two", "B0ONE", ""), identified(1, "S/2", "two", "B0TWO", "")}
	if got := Contested("one", requested, copied); len(got) != 0 {
		t.Fatalf("copy of requested: contested %v, want none", got)
	}
}

// TestPlaceLocalCopyOfRequested (server#413): a copy of the requested book
// (its ASIN, or its ISBN with no ASIN) is placed on no entry, though its own
// work id names another: the requested book is that recording's one handle.
// Another recording of that work still holds the entry.
func TestPlaceLocalCopyOfRequested(t *testing.T) {
	requested := MetaLocal{LibraryID: 1, Path: "S/1"}
	books := []LocalBook{
		identified(1, "S/1", "one", "B0ONE", "9780000000011"),
		identified(1, "S/1 copy", "two", " b0one ", ""), // matched to "two" by its ASIN's resolution
		identified(1, "S/1 print", "two", "", "978-0-00-000001-1"),
		identified(1, "S/2", "two", "B0TWO", ""),
	}
	works := placeIdentified(requested, books...)
	if got, want := locals(works), []string{"S/1", "S/2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("locals = %q, want %q", got, want)
	}
	if got := others(works); got[1] != nil {
		t.Fatalf("entry two others = %q, want none", got[1])
	}
	// Without the real recording, the copy holds nothing either.
	works = placeIdentified(requested, books[:3]...)
	if got, want := locals(works), []string{"S/1", ""}; !reflect.DeepEqual(got, want) {
		t.Fatalf("copies only: locals = %q, want %q", got, want)
	}
}
