package upcoming

import (
	"cmp"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/meta"
	"github.com/kodestar/audiosilo-server/pkg/match"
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
// its own number says; a book whose work isn't known holds the entry at its own
// position (a range at that range, a single entry the range starts on), and so
// does a book matched in the console to a work the series doesn't list (an
// edition the community files apart): that volume is the admin's, never
// missing nor a release to announce, while the match still decides which work
// the book is. A matched work the series lists unnumbered is listed, so holds
// no slot. A book with neither a known work, a console match nor a position (a
// book added since the upgrade, before anything matched it) is the first
// member its title names (titleMatch, server#665: an exact title before a
// loose one), held as a known work is. A range
// (a box set) is held too when every volume inside it is, one book each. Entries
// are the console's railEntries: one per position, the first member there, and
// a range entry ("1-3", an omnibus) only on a rail that numbers none of the
// books inside it. Only whole-number positions (and such ranges) can be missing,
// as the player's localGaps counts them: a novella at 2.5 is never a gap,
// though it is a preorder or a release like any member.

// OwnedBook is one book of a local series: its community work ("" when not
// known), whether that is its recorded console match's (Matched), its
// position in the series (a range's end, 0 for none), and its title and the
// local series' name as the book spells it (the title fallback, titleMatch).
type OwnedBook struct {
	WorkID      string
	Matched     bool
	Position    float64
	PositionEnd float64
	Title       string
	Series      string
}

// Series is one community series (its name, for the title fallback) with its
// members, in series order.
type Series struct {
	ID      string
	Name    string
	Members []catalog.MetaSeriesMember
	// unproven is a series borrowed from other libraries (sharedWith) whose
	// books show nothing of how it counts (numbering): a book holds its titled
	// work on it, none by position.
	unproven bool
}

// bookNumber is a title's trailing "Book <n>" ("(Book 8)", ", Book #8.",
// "Book 8"), "Book" a word of its own: "Notebook 2" carries none.
var bookNumber = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}])book[^\p{L}\p{N}]*([0-9]+)[^\p{L}\p{N}]*$`)

// seriesPrefixes is the title-key prefixes series named names give: each
// name's key, and the same with a leading "the" (added when the name has none,
// dropped when it has one), longest first so the longest prefix is cut.
func seriesPrefixes(names ...string) []string {
	var out []string
	for _, n := range names {
		k := match.SeriesKey(n)
		if k == "" {
			continue
		}
		out = append(out, k)
		// "the" then any white space, as the player's /^\s*the\s+/iu.
		if f := strings.Fields(n); len(f) > 1 && strings.EqualFold(f[0], "the") {
			if rk := match.SeriesKey(strings.Join(f[1:], " ")); rk != "" {
				out = append(out, rk)
			}
		} else {
			out = append(out, "the"+k)
		}
	}
	slices.SortStableFunc(out, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	return out
}

// titleParts is a title as the title fallback reads it: its key
// (match.SeriesKey: letters and digits, lower case), its trailing "Book <n>"'s
// number (0 for none), and its rest: the key with a series prefix cut (the
// longest that fits), then that "Book <n>" dropped, then a series name ending
// what is left (seriesSuffix) dropped when something stays: "Hard Luck -
// Diary of a Wimpy Kid, Book 8" leaves "hardluck". The prefix goes first, so
// a series whose name ends in "Book" keeps its own word: "Jungle Book 2" in
// "The Jungle Book" leaves "2", as "The Jungle Book 2" does.
type titleParts struct {
	key, rest string
	book      int
}

func readTitle(title string, prefixes []string) titleParts {
	t := titleParts{key: match.SeriesKey(title)}
	t.rest = t.key
	for _, p := range prefixes {
		if rest, ok := strings.CutPrefix(t.rest, p); ok {
			t.rest = rest
			break
		}
	}
	head := title // the title before its "Book <n>"
	if m := bookNumber.FindStringSubmatchIndex(title); m != nil {
		if n, err := strconv.Atoi(title[m[2]:m[3]]); err == nil && n > 0 {
			t.book = n
			t.rest = strings.TrimSuffix(t.rest, match.SeriesKey(title[m[0]:]))
			head = title[:m[0]]
		}
	}
	// Scanned only when some series name could still end the rest (the
	// player's guard): the same answer as always scanning, without a key per
	// word of every title titledWorks compares.
	if slices.ContainsFunc(prefixes, func(p string) bool { return len(t.rest) > len(p) && strings.HasSuffix(t.rest, p) }) {
		if s := seriesSuffix(head, prefixes); s != "" && len(t.rest) > len(s) {
			t.rest = strings.TrimSuffix(t.rest, s)
		}
	}
	return t
}

// seriesSuffix is the key of the longest series name (one of prefixes) that
// ends head as whole words after at least one other word, "" for none: "Diary
// of a Wimpy Kid" in "Hard Luck - Diary of a Wimpy Kid," or "The Meltdown:
// Diary of a Wimpy Kid", whatever joins them (" - ", ": ", ", ", a space). A
// name inside a word ("Wing" in "Redwing") or mid-title is never one. The
// player's seriesTitleSuffix (series-model.ts) to the letter: a word starts at
// a letter, mark or number (\p{L}, \p{M}, \p{N}) after any other rune, so a
// decomposed accent ("Cafe\u0301wing") never breaks a word.
func seriesSuffix(head string, prefixes []string) string {
	seen, prev := false, false // a word seen before; the previous rune a word's
	for i, r := range head {
		word := unicode.IsLetter(r) || unicode.IsMark(r) || unicode.IsNumber(r)
		if word && seen && !prev {
			if k := match.SeriesKey(head[i:]); slices.Contains(prefixes, k) {
				return k
			}
		}
		seen = seen || word
		prev = word
	}
	return ""
}

// How a book's title names a series member (titleMatch).
const (
	titleNone  = iota
	titleLoose // the same rest, the numbers agreeing
	titleExact // the same key
)

// titleMatch is how a local book's title names a series member at position
// pos: exact when their keys are equal; loose when their rests are equal and
// not empty, and, when the book's title carries "Book <n>", the member sits at
// position n (or has none) and its own title carries no other number. So
// "Diary of a Wimpy Kid: Hard Luck (Book 8)" and "Hard Luck - Diary of a Wimpy
// Kid, Book 8" name "Hard Luck" at 8, while
// "Azarinth Healer: A LitRPG Adventure (Book 5)" never names the member at 1
// of that title. A bare number is never dropped, so "Primal Hunter 15" never
// names "Primal Hunter 16". The player's series page applies the same rule
// (audiosilo-frontend src/components/series/series-model.ts,
// sameSeriesTitle).
func titleMatch(book, member, pos string, prefixes []string) int {
	b, m := readTitle(book, prefixes), readTitle(member, prefixes)
	switch {
	case b.key == "" || m.key == "":
		return titleNone
	case b.key == m.key:
		return titleExact
	case b.rest == "" || b.rest != m.rest:
		return titleNone
	case b.book == 0:
		return titleLoose
	case m.book != 0 && m.book != b.book:
		return titleNone
	}
	if sp, ok := parseSpan(pos); ok && (!samePos(sp.start, sp.end) || !samePos(sp.start, float64(b.book))) {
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
// work, no match and no position ("" for the others and for one its title
// names nothing in), in owned's order: the first member its title names
// exactly (titleMatch) in the first series naming one, else the first it
// names loosely, so a book is one work in every series (as a work two series
// list is the first's), never a different member in each, and a series that
// lists that work holds it too.
func titledWorks(series []Series, owned []OwnedBook) []string {
	out := make([]string, len(owned))
	for i, b := range owned {
		if b.WorkID != "" || b.Matched || b.Position > 0 || b.Title == "" {
			continue
		}
		work := "" // the exact member's, else the first loose one's
	book:
		for _, s := range series {
			prefixes := seriesPrefixes(s.Name, b.Series)
			for _, m := range s.Members {
				if m.WorkID == "" {
					continue
				}
				switch titleMatch(b.Title, m.Title, m.Position, prefixes) {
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
// into the owned books) and whether its own position put it there (not a work).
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
// one of them is filed at the same position (a book filed at none says
// nothing of how the series counts). One that numbers them otherwise (a
// second community series of the local series' name counting from another
// start: Dune is 1 in Herbert's six, 7 in one of the whole universe), or that
// nothing shows to number them alike, is not where a book's position places
// it, so a book placed there by its position alone holds nothing of it in
// Classify's held, which other series and libraries then read (its items keep
// the position rule). A series numbering none of the known books has nothing
// to compare, and is taken as numbering them alike.
func numberedAlike(workSpan map[string]span, owned []OwnedBook) bool {
	numbers, agrees, otherwise := numbering(workSpan, owned)
	return !otherwise && (!numbers || agrees)
}

// numbering is the evidence numberedAlike weighs: whether the series numbers a
// book of a known work at all, whether one such book is filed at the same
// position, and whether one is filed at another.
func numbering(workSpan map[string]span, owned []OwnedBook) (numbers, agrees, otherwise bool) {
	for _, b := range owned {
		sp, ok := workSpan[b.WorkID]
		if !ok || b.WorkID == "" {
			continue
		}
		numbers = true
		if b.Position > 0 {
			if samePos(sp.start, b.Position) {
				agrees = true
			} else {
				otherwise = true
			}
		}
	}
	return numbers, agrees, otherwise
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
	// Where the owned books sit.
	var places []placed
	for i, b := range owned {
		sp, numbered := workSpan[b.WorkID]
		switch {
		case b.WorkID != "" && numbered:
			places = append(places, placed{sp, i, false})
		case b.Position > 0 && (b.WorkID == "" || (b.Matched && !listed[b.WorkID])):
			places = append(places, placed{span{b.Position, max(b.Position, b.PositionEnd)}, i, true})
		}
	}
	// An unnumbered book with no known work and no match is the work its title
	// names (titledWorks), held here as a known work is.
	for i, w := range titled {
		if sp, ok := workSpan[w]; ok && w != "" {
			places = append(places, placed{sp, i, false})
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
