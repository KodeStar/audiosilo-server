package upcoming

import (
	"cmp"
	"math"
	"slices"
	"time"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/meta"
)

// What a local series lacks, worked out from the community series it is (pure:
// no I/O). The rules:
//
//   - preorder: a member whose first release is still ahead of today (at the
//     precision the date states), and the series doesn't hold;
//   - released: a member released within the window, not held;
//   - missing (owner decision 2): a member the series doesn't hold below the
//     highest volume it does (an interior gap), plus the single next volume
//     after that highest one that is out (not a preorder), when it is no
//     preorder or recent release already.
//
// Holding follows meta.PlaceLocal: a book whose community work is known holds
// that work's entry (a range: every entry inside it) and nothing else, whatever
// its own number says; a book whose work isn't known holds the entry at its
// position (its own, else its title's "Book <n>" unless an admin cleared its
// number, meta.BookPosition; a range at that range, a single entry the range
// starts on), and so does a book matched
// in the console to a work the series doesn't list (an edition the community
// files apart): that volume is the admin's, never missing nor a release to
// announce, while the match still decides which work the book is. A matched
// work the series lists unnumbered is listed, so holds no slot. A book with
// neither a known work, a console match nor a position of its own (a book added
// since the upgrade, before anything matched it) is the first member its title
// names (titledWorks, server#665: an exact title before a loose one, and only
// an exact one at another number than the title's own), held as a known work
// is, and holds its title's position only when it names none. Of this fallback
// PlaceLocal has only the exact title with a number in it, the series page all
// of it. A range (a box set) is
// held too when every volume inside it is, one book each. Entries are the
// console's railEntries: one per position, the first member there, and a range
// entry ("1-3", an omnibus) only on a rail that numbers none of the books
// inside it. Only whole-number positions (and such ranges) can be missing, as
// the player's localGaps counts them: a novella at 2.5 is never a gap, though
// it is a preorder or a release like any member.

// OwnedBook is one book of a local series: its community work ("" when not
// known), whether that is its recorded console match's (Matched), its
// own position in the series (a range's end, 0 for none), and its title and the
// local series' name as the book spells it (the title fallback, titleMatch, and
// the title's own number, place). Several is a book in more than one series,
// Unnumbered one whose number an admin cleared: no number is read from its title.
// Author is its author credit, for the series borrowed from other libraries
// alone (heldElsewhere), and settled a book its own community series place, or
// whose place among the borrowed ones is known or unclear, so none of those
// places it by its position.
type OwnedBook struct {
	WorkID      string
	Matched     bool
	Position    float64
	PositionEnd float64
	Title       string
	Series      string
	Several     bool
	Unnumbered  bool
	Author      string
	settled     bool
}

// place is the span b holds by its number: its own position, else the one its
// title states (meta.BookPosition); none when it has neither.
func (b OwnedBook) place() (span, bool) {
	n := meta.BookPosition(b.Position, b.Title, b.Series, b.Several || b.Unnumbered)
	return span{n, max(n, b.PositionEnd)}, n > 0
}

// Series is one community series (its name, for the title fallback) with its
// members, in series order.
type Series struct {
	ID      string
	Name    string
	Members []catalog.MetaSeriesMember
	// unproven is a series borrowed from other libraries that nothing shows to
	// number the books alike (sharedWith): a book holds its titled work on it,
	// none by position.
	unproven bool
}

// How a book's title names a series member (titleMatch).
const (
	titleNone  = iota
	titleLoose // the same rest, the numbers agreeing
	titleExact // the same key
)

// titleMatch is how a local book's title, read as b, names a series member at
// position pos: exact when their keys are equal; loose when their rests are
// equal and not empty (or the book's title is the series and its number alone,
// and the member's the same number), and, when the book's title carries
// "Book <n>", the member sits at position n (or has none) and its own title
// carries no other number. So
// "Diary of a Wimpy Kid: Hard Luck (Book 8)" and "Hard Luck - Diary of a Wimpy
// Kid, Book 8" name "Hard Luck" at 8, while
// "Azarinth Healer: A LitRPG Adventure (Book 5)" never names the member at 1
// of that title. A bare number is never dropped, so "Primal Hunter 15" never
// names "Primal Hunter 16". The player's series page applies the same rule
// (audiosilo-frontend src/lib/series-title.ts, sameSeriesTitle).
func titleMatch(b meta.SeriesTitle, member, pos string, prefixes []string) int {
	m := meta.ReadSeriesTitle(member, prefixes)
	switch {
	case b.Key == "" || m.Key == "":
		return titleNone
	case b.Key == m.Key:
		return titleExact
	case b.Rest != m.Rest, b.Rest == "" && (!b.Numbered || b.Book != m.Book):
		return titleNone
	case b.Book == 0:
		return titleLoose
	case m.Book != 0 && m.Book != b.Book:
		return titleNone
	}
	if sp, ok := parseSpan(pos); ok && !sp.at(float64(b.Book)) {
		return titleNone
	}
	return titleLoose
}

// span is a place in a series: a position and, for a range, its end (== start
// for a single position).
type span struct{ start, end float64 }

// samePos is the rails' position tolerance (meta.SamePosition).
var samePos = meta.SamePosition

func atOrBefore(a, b float64) bool { return a < b || samePos(a, b) }

// holds reports whether a book placed at p holds entry e.
func (p span) holds(e span) bool { return atOrBefore(p.start, e.start) && atOrBefore(e.end, p.end) }

// at reports whether s is the single position n.
func (s span) at(n float64) bool { return samePos(s.start, n) && samePos(s.end, n) }

// whole reports whether s may be a gap: a whole-number position, or a range
// starting on one.
func (s span) whole() bool { return samePos(s.start, math.Round(s.start)) && s.start > 0 }

// parseSpan reads a member's position as the rails do (meta.ParseSpan): a
// number, or a range ("1-3").
func parseSpan(pos string) (span, bool) {
	a, b, ok := meta.ParseSpan(pos)
	return span{a, b}, ok
}

// entry is one numbered slot of a series.
type entry struct {
	span
	member int // index into the series' members
}

// entries is a series' numbered slots, ascending (railEntries).
func entries(members []catalog.MetaSeriesMember) []entry {
	type parsed struct {
		s  span
		ok bool
	}
	ps := make([]parsed, len(members))
	var singles []float64
	for i, m := range members {
		s, ok := parseSpan(m.Position)
		ps[i] = parsed{s, ok}
		if ok && samePos(s.start, s.end) {
			singles = append(singles, s.start)
		}
	}
	var out []entry
	for i, p := range ps {
		if !p.ok || slices.ContainsFunc(out, func(e entry) bool { return samePos(e.start, p.s.start) }) {
			continue
		}
		if !samePos(p.s.start, p.s.end) && slices.ContainsFunc(singles, func(n float64) bool { return p.s.holds(span{n, n}) }) {
			continue
		}
		out = append(out, entry{span: p.s, member: i})
	}
	slices.SortFunc(out, func(a, b entry) int { return cmp.Compare(a.start, b.start) })
	return out
}

// Classify works out a local series' items from its community series (in the
// order they are tried: a work two of them list is the first's) and the books
// it holds, as of now with a recent-release window of window days. Each work is
// one item at most; the items come in series order.
//
// held is, per owned book (owned's order), the works it holds by its title or
// its position on these series, beyond its own WorkID (which its work key
// already names): its titled work, and every listed work whose span the book's
// place holds. A copy in one library so holds a work another library's series
// lacks (catalog.UpcomingOwnedWorks, server#678). A range held only by several
// books together is no one book's, a book placed by its position alone holds
// nothing on a series that numbers the books otherwise (numberedAlike), and no
// book holds a work the items list.
func Classify(series []Series, owned []OwnedBook, now time.Time, window int) (items []catalog.UpcomingItem, held [][]string) {
	ownedWorks := map[string]bool{}
	for _, b := range owned {
		if b.WorkID != "" {
			ownedWorks[b.WorkID] = true
		}
	}
	// A titled work is owned as a known one is (titledWorks).
	titled := titledWorks(series, owned)
	held = make([][]string, len(owned))
	for i, w := range titled {
		if w != "" {
			ownedWorks[w] = true
			held[i] = []string{w}
		}
	}
	seen := map[string]bool{}
	for _, s := range series {
		its, bookHeld := classifyOne(s, owned, ownedWorks, titled, now, window)
		for _, it := range its {
			if !seen[it.WorkID] {
				seen[it.WorkID] = true
				items = append(items, it)
			}
		}
		for i, works := range bookHeld {
			for _, w := range works {
				if !slices.Contains(held[i], w) {
					held[i] = append(held[i], w)
				}
			}
		}
	}
	// A work the items list (a work two series list is the first's) is one the
	// series lacks, so no book holds it: the place of a later series that holds
	// it never hides it from the list.
	for i := range held {
		held[i] = slices.DeleteFunc(held[i], func(w string) bool { return seen[w] })
	}
	return items, held
}

// titledWorks is the work the title fallback gives each book with no known
// work, no match and no position of its own ("" for the others and for one its
// title names nothing in), in owned's order: the first member its title names
// exactly (titleMatch) in the first series naming one, else the first it
// names loosely, so a book is one work in every series (as a work two series
// list is the first's), never a different member in each, and a series that
// lists that work holds it too. A title that states a position (place) and is a
// member's whole title, number included, is that member wherever it sits, its
// number a sub-series'; of several works of that title it is the one at the
// position, else none (meta.WholeTitleWork, over every series). Any other title
// stating one names only members there, or, when no series has one there,
// unnumbered ones: the number places the book as an index does, and a name at
// the same place only says which work it is. Nor does the title of a book whose
// number an admin cleared (Unnumbered) name a volume by the series and a number
// alone; by a name of its own, or a member's whole title, it still does.
func titledWorks(series []Series, owned []OwnedBook) []string {
	out := make([]string, len(owned))
	var titles meta.TitledWorks // every member, read only when a title states a position
	for i, b := range owned {
		if b.WorkID != "" || b.Matched || b.Position > 0 || b.Title == "" {
			continue
		}
		at, stated := b.place()
		if stated {
			if titles == nil {
				titles = meta.TitledWorks{}
				for _, s := range series {
					for _, m := range s.Members {
						titles.Add(m.WorkID, m.Title, m.Position)
					}
				}
			}
			if whole := titles.Of(b.Title); len(whole) > 0 {
				out[i] = meta.WholeTitleWork(whole, at.start)
				continue
			}
		}
		there := func(m catalog.MetaSeriesMember) bool {
			sp, ok := parseSpan(m.Position)
			return ok && sp.at(at.start)
		}
		taken := stated && slices.ContainsFunc(series, func(s Series) bool { return slices.ContainsFunc(s.Members, there) })
		work := "" // the exact member's, else the first loose one's
	book:
		for _, s := range series {
			prefixes := meta.SeriesPrefixes(s.Name, b.Series)
			title := meta.ReadSeriesTitle(b.Title, prefixes)
			title.Numbered = title.Numbered && !b.Unnumbered
			for _, m := range s.Members {
				_, numbered := parseSpan(m.Position)
				switch {
				case m.WorkID == "", taken && !there(m), stated && !taken && numbered:
					continue
				}
				switch titleMatch(title, m.Title, m.Position, prefixes) {
				case titleExact:
					work = m.WorkID
					break book
				case titleLoose:
					if work == "" {
						work = m.WorkID
					}
				}
			}
		}
		out[i] = work
	}
	return out
}

// placed is a span an owned book holds on a series, with the book (an index
// into the owned books) and whether its position put it there (not a work).
type placed struct {
	span
	book       int
	byPosition bool
}

// workSpans is each work's span on a series of members (its first numbered one).
func workSpans(members []catalog.MetaSeriesMember) map[string]span {
	out := map[string]span{}
	for _, m := range members {
		if _, ok := out[m.WorkID]; ok {
			continue
		}
		if sp, ok := parseSpan(m.Position); ok {
			out[m.WorkID] = sp
		}
	}
	return out
}

// numberedAlike reports whether a series whose works sit at workSpan numbers
// the owned books as their local series does: no book of a known work it
// numbers is filed at another position, and, when it numbers any such book,
// one of them is at the same position and no title's number differs (a book
// with neither number says nothing of how the series counts). One that numbers
// them otherwise (a second community series of the local series' name counting
// from another start: Dune is 1 in Herbert's six, 7 in one of the whole
// universe), or that nothing shows to number them alike, is not where a book's
// position places it, so a book placed there by its position alone holds
// nothing of it in Classify's held, which other series and libraries then read
// (its items keep the position rule). A series numbering none of the known
// books has nothing to compare, and is taken as numbering them alike.
func numberedAlike(workSpan map[string]span, owned []OwnedBook) bool {
	return numbering(workSpan, owned).alike()
}

// evidence is what books show of how a series numbers them: whether it numbers
// one of a known work at all, whether one such book is at the same position
// (its own, else its title's: place), and whether one is filed at another. A
// title's number that differs is no such filing: it only withdraws the proof,
// so no book is placed by position there, while a title still names its work
// (sharedWith drops a series another library's books are filed otherwise on,
// its titled holds with it).
type evidence struct{ numbers, agrees, otherwise bool }

// alike is numberedAlike's rule.
func (e evidence) alike() bool { return !e.otherwise && (!e.numbers || e.agrees) }

// or is what e and f, two libraries' books, show together.
func (e evidence) or(f evidence) evidence {
	return evidence{e.numbers || f.numbers, e.agrees || f.agrees, e.otherwise || f.otherwise}
}

// numbering is the evidence of the owned books on a series whose works sit at
// workSpan.
func numbering(workSpan map[string]span, owned []OwnedBook) evidence {
	var e evidence
	doubted := false
	for _, b := range owned {
		sp, ok := workSpan[b.WorkID]
		if !ok || b.WorkID == "" {
			continue
		}
		e.numbers = true
		at, ok := b.place()
		switch {
		case !ok:
		case samePos(sp.start, at.start):
			e.agrees = true
		case b.Position > 0:
			e.otherwise = true
		default:
			doubted = true
		}
	}
	e.agrees = e.agrees && !doubted
	return e
}

// classifyOne is Classify on one series: its items, and per owned book the
// listed works other than its own that its place holds there (Classify's held).
func classifyOne(s Series, owned []OwnedBook, ownedWorks map[string]bool, titled []string, now time.Time, window int) ([]catalog.UpcomingItem, [][]string) {
	members := s.Members
	slots := entries(members)
	workSpan := workSpans(members)
	listed := map[string]bool{} // every work the series names, numbered or not
	for _, m := range members {
		listed[m.WorkID] = true
	}
	// Where the owned books sit: each at its work, known or else the one its
	// title names (titledWorks), or at its position.
	var places []placed
	for i, b := range owned {
		work := cmp.Or(b.WorkID, titled[i])
		sp, numbered := workSpan[work]
		switch {
		case work != "" && numbered:
			places = append(places, placed{sp, i, false})
		case !b.settled && (work == "" || (b.Matched && !listed[work])):
			if at, ok := b.place(); ok {
				places = append(places, placed{at, i, true})
			}
		}
	}
	// What each book's place holds beyond its own work.
	alike := !s.unproven && numberedAlike(workSpan, owned)
	bookHeld := make([][]string, len(owned))
	for _, m := range members {
		sp, ok := workSpan[m.WorkID]
		if !ok || m.WorkID == "" {
			continue
		}
		for _, p := range places {
			if p.byPosition && !alike {
				continue
			}
			if p.holds(sp) && m.WorkID != owned[p.book].WorkID && !slices.Contains(bookHeld[p.book], m.WorkID) {
				bookHeld[p.book] = append(bookHeld[p.book], m.WorkID)
			}
		}
	}
	top := 0.0
	for _, p := range places {
		top = max(top, p.end)
	}
	holdsSpan := func(sp span) bool {
		return slices.ContainsFunc(places, func(p placed) bool { return p.holds(sp) })
	}
	isHeld := func(sp span) bool {
		if holdsSpan(sp) {
			return true
		}
		if samePos(sp.start, sp.end) {
			return false
		}
		// A range: held when each whole volume inside it is (a range spans at
		// most metadata.MaxSeriesSpan, so this stays short).
		first := math.Ceil(sp.start - 1e-6)
		if first > sp.end+1e-6 {
			return false
		}
		for n := first; atOrBefore(n, sp.end); n++ {
			if !holdsSpan(span{n, n}) {
				return false
			}
		}
		return true
	}
	isSlot := map[int]span{}
	for _, e := range slots {
		isSlot[e.member] = e.span
	}

	kinds := map[int]string{}
	done := map[string]bool{}
	for i, m := range members {
		if m.WorkID == "" || done[m.WorkID] {
			continue
		}
		done[m.WorkID] = true
		if ownedWorks[m.WorkID] {
			continue
		}
		if sp, ok := workSpan[m.WorkID]; ok && isHeld(sp) {
			continue
		}
		switch {
		case releaseIsFuture(m.ReleaseDate, now):
			kinds[i] = catalog.UpcomingPreorder
		case releasedWithin(m.ReleaseDate, now, window):
			kinds[i] = catalog.UpcomingReleased
		default:
			if sp, ok := isSlot[i]; ok && sp.whole() && sp.start < top && !samePos(sp.start, top) {
				kinds[i] = catalog.UpcomingMissing
			}
		}
	}
	// The single next volume after the highest one held that is out.
	if top > 0 {
		for _, e := range slots {
			if !e.whole() || atOrBefore(e.start, top) {
				continue
			}
			m := members[e.member]
			if ownedWorks[m.WorkID] || isHeld(e.span) || releaseIsFuture(m.ReleaseDate, now) {
				continue
			}
			if _, set := kinds[e.member]; !set {
				kinds[e.member] = catalog.UpcomingMissing
			}
			break
		}
	}

	var out []catalog.UpcomingItem
	for i, m := range members {
		kind, ok := kinds[i]
		if !ok {
			continue
		}
		out = append(out, catalog.UpcomingItem{
			WorkID:      m.WorkID,
			SeriesID:    s.ID,
			Kind:        kind,
			ReleaseDate: m.ReleaseDate,
			Position:    m.Position,
			Title:       m.Title,
			Authors:     m.Authors,
			CoverURL:    m.CoverURL,
		})
	}
	return out, bookHeld
}

// The release-date rules are metaserve's watch feed's (audiosilo-meta
// pkg/query/watchfeed.go: releaseIsFuture, parseReleaseDate and its window),
// so the server and the feed agree about which works are news.

// parseReleaseDate reads YYYY, YYYY-MM or YYYY-MM-DD as the first instant it
// names.
func parseReleaseDate(v string) (time.Time, bool) {
	var layout string
	switch len(v) {
	case 4:
		layout = "2006"
	case 7:
		layout = "2006-01"
	case 10:
		layout = time.DateOnly
	default:
		return time.Time{}, false
	}
	t, err := time.Parse(layout, v)
	return t.UTC(), err == nil
}

func dayStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// releaseIsFuture reports whether a stated release date is still ahead of now,
// compared at its own precision ("2026" against this year), strictly: a book
// out today is out. An unreadable date is never in the future.
func releaseIsFuture(v string, now time.Time) bool {
	if _, ok := parseReleaseDate(v); !ok {
		return false
	}
	today := dayStart(now).Format(time.DateOnly)
	return v > today[:len(v)]
}

// releasedWithin reports whether a stated release date is out and no older
// than window days (from the start of the day window days ago).
func releasedWithin(v string, now time.Time, window int) bool {
	t, ok := parseReleaseDate(v)
	if !ok || releaseIsFuture(v, now) {
		return false
	}
	return !t.Before(dayStart(now).AddDate(0, 0, -window))
}
