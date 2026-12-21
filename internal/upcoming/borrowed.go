package upcoming

import (
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/kodestar/audiosilo-meta/pkg/model"
	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/meta"
	"github.com/kodestar/audiosilo-server/internal/names"
	"golang.org/x/text/unicode/norm"
)

// What a local series' books hold on the community series its name is in the
// other libraries (server#678, server#725). A series key is the name alone, so
// each rule here leans the same way: on any doubt that a book is a work there,
// it holds nothing, and the work stays listed.

// sharedSeries is a community series a library's local series resolved to,
// with the author credits of that local series' books by the work each is
// (a book of no known work says nothing of who wrote the series), and what those
// books show of how it numbers them (numbering).
type sharedSeries struct {
	Series
	authors map[string][]string
	counts  evidence
}

// sharedWith is the community series of the same series key in the other
// libraries (shared) that a local series' books (owned) may hold by beyond its
// own, each by the works of their authors there (borrowedSeries.by). One another
// library's books are filed otherwise on (evidence) is not among them, so one of
// two series of that name counting from another start places none; one that those
// books don't show numbering them alike, or that owned's don't (or, where it
// numbers none of owned's, that has a work at another place than own does),
// places books by title alone (Series.unproven); so does every one while a
// series of own's could not be read (unread), which may have a work at any place.
func sharedWith(own []Series, unread bool, owned []OwnedBook, shared []sharedSeries) []borrowedSeries {
	var out []borrowedSeries
	for _, sh := range shared {
		// own's series are placed already, and here would take the title of a
		// work both they and a borrowed one list (titledWorks gives one work).
		if sh.counts.otherwise || slices.ContainsFunc(own, func(s Series) bool { return s.ID == sh.ID }) {
			continue
		}
		b := borrowedSeries{Series: sh.Series, members: make([][]person, len(sh.Members)), credits: make([][]person, len(sh.Members))}
		at := workSpans(sh.Members)
		counts := numbering(at, owned)
		b.unproven = unread || !sh.counts.alike() || !counts.alike() || (!counts.numbers &&
			slices.ContainsFunc(own, func(s Series) bool { return countsApart(workSpans(s.Members), at) }))
		for i, m := range sh.Members {
			for _, a := range m.Authors {
				b.members[i] = append(b.members[i], creditPeople(a.Name)...)
			}
			for _, a := range sh.authors[m.WorkID] {
				if !model.IsGenericCredit(a) { // a tag's "Various" says nothing of who the work is by
					b.credits[i] = append(b.credits[i], creditPeople(a)...)
				}
			}
		}
		out = append(out, b)
	}
	return out
}

// countsApart reports whether two series, their works at a and b, have a work
// at different places.
func countsApart(a, b map[string]span) bool {
	for w, sp := range a {
		if other, ok := b[w]; ok && w != "" && !samePos(sp.start, other.start) {
			return true
		}
	}
	return false
}

// borrowedSeries is a community series a local series is placed on for its
// name alone (sharedWith), with the people each member is by: as the community
// credits it, and as the other libraries' books of that work do.
type borrowedSeries struct {
	Series
	members, credits [][]person // by member
}

// by is the series as a book by people may be placed on it: their own works
// there, so a mixed-author series ("Star Wars") never takes one author's book 3
// for another's. People the community credits with none of them, but another
// library's books of one do (a name it spells otherwise), are whoever it
// credits that work to, and have those people's works (every one it credits to
// nobody, when that one is). It has no members when neither does: the name is
// all the two have in common.
func (b borrowedSeries) by(people []person) Series {
	s := b.Series
	s.Members = nil
	for i, m := range b.Members {
		if sharePerson(people, b.members[i]) {
			s.Members = append(s.Members, m)
		}
	}
	if len(s.Members) > 0 {
		return s
	}
	var credited []person
	uncredited := false
	for i := range b.Members {
		if sharePerson(people, b.credits[i]) {
			credited = append(credited, b.members[i]...)
			uncredited = uncredited || len(b.members[i]) == 0
		}
	}
	for i, m := range b.Members {
		if sharePerson(credited, b.members[i]) || (uncredited && len(b.members[i]) == 0) {
			s.Members = append(s.Members, m)
		}
	}
	return s
}

// heldElsewhere is held, what a local series' books (owned) hold on its own
// community series (own, with the items made of them), with what they hold on
// borrowed, those its name is in other libraries (server#678). They hold there
// as Classify says, with these limits (server#725):
//
//   - a book holds only works by an author of its own (borrowedSeries.by);
//   - a book its own series place (one lists its work, or has a work of its
//     title or at its place) is that volume, so on a borrowed one it holds at
//     most the work its title names, none by its position. titledWorks reads no
//     title of a book filed at a number, so such a book holds nothing there. A
//     range over its place ("7-9" for a book 8) is not a work at it;
//   - nor does a book hold by its position when a borrowed series lists its
//     work, whoever that is by, or two of them place it at different works
//     (placedApart);
//   - no book holds a work the items list.
func heldElsewhere(own []Series, items []catalog.UpcomingItem, held [][]string, borrowed []borrowedSeries,
	owned []OwnedBook, now time.Time, window int) [][]string {
	known := map[string]bool{} // the works any of those series lists, whoever they are by
	var taken []span           // where own has a work
	for _, s := range own {
		for _, m := range s.Members {
			known[m.WorkID] = true
		}
		for w, sp := range workSpans(s.Members) {
			if w != "" {
				taken = append(taken, sp)
			}
		}
	}
	for _, b := range borrowed {
		for _, m := range b.Members {
			known[m.WorkID] = true
		}
	}
	owned = slices.Clone(owned)
	for i := range owned {
		b := &owned[i]
		place, placed := b.place()
		b.settled = len(held[i]) > 0 || (b.WorkID != "" && known[b.WorkID]) ||
			(placed && slices.ContainsFunc(taken, place.holds))
	}
	listed := map[string]bool{}
	for _, it := range items {
		listed[it.WorkID] = true
	}
	// One author's books at a time, on that author's works, as if the others were
	// not there (what every book shows of the numbering is in sharedWith's unproven).
	for _, author := range distinct(owned, func(b OwnedBook) string { return b.Author }) {
		people := creditPeople(author)
		var series []Series
		for _, b := range borrowed {
			if s := b.by(people); len(s.Members) > 0 {
				series = append(series, s)
			}
		}
		if len(series) == 0 {
			continue
		}
		books := slices.Clone(owned)
		for i, b := range owned {
			if b.Author == author {
				books[i].settled = b.settled || placedApart(series, b)
			} else {
				books[i] = OwnedBook{}
			}
		}
		_, more := Classify(series, books, now, window)
		for i, works := range more {
			if owned[i].Author != author {
				continue
			}
			for _, w := range works {
				if !listed[w] {
					held[i] = appendNew(held[i], w)
				}
			}
		}
	}
	return held
}

// placedApart reports whether two of series that place books by position have
// works at b's place and none in common: b is one volume, so its number doesn't
// say which.
func placedApart(series []Series, b OwnedBook) bool {
	place, ok := b.place()
	if !ok {
		return false
	}
	var before []map[string]bool // each earlier series' works there
	for _, s := range series {
		if s.unproven {
			continue
		}
		here := map[string]bool{}
		for w, sp := range workSpans(s.Members) {
			if place.holds(sp) {
				here[w] = true
			}
		}
		if len(here) == 0 {
			continue
		}
		for _, works := range before {
			if !shareKey(works, here) {
				return true
			}
		}
		before = append(before, here)
	}
	return false
}

func shareKey(a, b map[string]bool) bool {
	for k := range a {
		if b[k] {
			return true
		}
	}
	return false
}

// person is one name of an author credit: its key (names.PersonKey) and its
// words (meta.Words).
type person struct {
	key   string
	words map[string]bool
}

// creditPeople is the people an author credit names (names.Split, and a "/"
// between two, as older tags join several). A credit Split leaves whole though
// it lists several (one of them a single word: "Jeff Smith, Bob Kinney, Homer") is
// its names of two words or more, but one name with a suffix ("Vonnegut, Kurt,
// Jr.") is that name. A placeholder ("Various Authors", "Unknown", "N/A":
// model.IsGenericCredit) beside a name is nobody; as the whole credit it is
// itself alone, for the works the community credits so ("PAW Patrol", to
// "unknown"). The credit is read composed (NFC), so a name an accent decomposes
// (a path-derived author on macOS) is still itself.
func creditPeople(credit string) []person {
	if model.IsGenericCredit(credit) { // before any split: "N/A" is no two names
		return []person{{key: names.PersonKey(credit)}}
	}
	var out []person
	add := func(name string, words int) { // of at least so many words
		if p := newPerson(name); len(p.words) >= words && !model.IsGenericCredit(name) {
			out = append(out, p)
		}
	}
	for part := range strings.SplitSeq(norm.NFC.String(credit), "/") {
		for _, name := range names.Split(part) {
			one := names.WithoutSuffix(name)
			_, _, reversed := names.Reversed(one)
			switch {
			case strings.Count(name, ",") < 2:
				add(name, 0)
			case reversed:
				add(one, 0)
			default:
				for piece := range strings.SplitSeq(name, ",") {
					add(piece, 2)
				}
			}
		}
	}
	return out
}

func newPerson(name string) person {
	return person{key: names.PersonKey(name), words: meta.Words(name)}
}

// SharedAuthor reports whether two author credits name a person in common, accents
// aside ("Jo Nesbø" / "Jo Nesbo"): two libraries, or a library and the community,
// often spell one name both ways. Nor does the order of a whole credit's words
// count: a surname two people share is written once, so "Alric & Jennifer Twice"
// names other people back to front ("Twice, Alric & Jennifer").
func SharedAuthor(a, b string) bool {
	a, b = unaccented(a), unaccented(b)
	words := meta.Words(a)
	return sharePerson(creditPeople(a), creditPeople(b)) || (len(words) > 1 && maps.Equal(words, meta.Words(b)))
}

// plainLetters are the Latin letters with a stroke, which no normal form takes
// apart, as names are spelled without it.
var plainLetters = strings.NewReplacer("ø", "o", "Ø", "O", "ł", "l", "Ł", "L", "đ", "d", "Đ", "D")

// unaccented is s without its combining accents (U+0300 to U+036F: Latin, Greek
// and Cyrillic ones; another script's marks are letters of its own).
func unaccented(s string) string {
	return plainLetters.Replace(norm.NFC.String(strings.Map(func(r rune) rune {
		if r >= 0x300 && r <= 0x36f {
			return -1
		}
		return r
	}, norm.NFD.String(s))))
}

// sharePerson reports whether a person of a is one of b.
func sharePerson(a, b []person) bool {
	return slices.ContainsFunc(a, func(p person) bool { return slices.ContainsFunc(b, p.same) })
}

// same reports whether two names are one person: they fold alike
// ("J.R.R. Tolkien" / "Tolkien, JRR"), or every word of one, a name of two words
// or more, is in the other ("Arthur Clarke" / "Arthur C. Clarke").
func (p person) same(q person) bool {
	if p.key != "" && p.key == q.key {
		return true
	}
	within := func(x, y map[string]bool) bool {
		for w := range x {
			if !y[w] {
				return false
			}
		}
		return len(x) > 1
	}
	return within(p.words, q.words) || within(q.words, p.words)
}
