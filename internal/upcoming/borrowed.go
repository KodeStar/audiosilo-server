package upcoming

import (
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/names"
	"golang.org/x/text/unicode/norm"
)

// What a local series' books hold on the community series its name is in the
// other libraries (server#678, server#725). A series key is the name alone, so
// each rule here leans the same way: on any doubt that a book is a work there,
// it holds nothing, and the work stays listed.

// sharedSeries is a community series a library's local series resolved to,
// with the author credits of that local series' books, and what those local
// series show of how it numbers their books (numbering): one numbering them
// otherwise, any numbering one at all, any filing one where it does.
type sharedSeries struct {
	Series
	authors                    []string
	otherwise, numbers, agrees bool
}

// sharedWith is the community series of the same series key in the other
// libraries that a local series' books may hold by beyond its own (own; none
// when none of them, owned, has a known work), each by the works of their
// authors there (borrowedSeries.by). One numbering a library's books otherwise
// (numberedAlike) is not among them, so one of two series of that name counting
// from another start places none; one that no library shows numbering alike (its
// books filed at no number), or that numbers these otherwise, places books by
// title alone (Series.unproven).
func sharedWith(own []Series, owned []OwnedBook, shared []sharedSeries) []borrowedSeries {
	var out []borrowedSeries
	for _, sh := range shared {
		if sh.otherwise || slices.ContainsFunc(own, func(s Series) bool { return s.ID == sh.ID }) {
			continue
		}
		b := borrowedSeries{Series: sh.Series, members: make([][]person, len(sh.Members))}
		b.unproven = (sh.numbers && !sh.agrees) || !numberedAlike(workSpans(sh.Members), owned)
		for i, m := range sh.Members {
			for _, a := range m.Authors {
				b.members[i] = append(b.members[i], creditPeople(a.Name)...)
			}
		}
		for _, a := range sh.authors {
			b.credits = append(b.credits, creditPeople(a)...)
		}
		out = append(out, b)
	}
	return out
}

// borrowedSeries is a community series a local series is placed on for its
// name alone (sharedWith), with the people its works are by: each member's as
// the community credits it, and all those the other libraries' books credit.
type borrowedSeries struct {
	Series
	members [][]person // by member
	credits []person
}

// by is the series as a book by people may be placed on it: their own works
// there, so a mixed-author series ("Star Wars") never takes one author's book 3
// for another's. People the community credits with none of them, but another
// library's books do (a name it spells otherwise), have the whole of it. ok is
// false when neither does: the name is all the two have in common.
func (b borrowedSeries) by(people []person) (s Series, ok bool) {
	theirs := func(who []person) bool {
		return slices.ContainsFunc(people, func(p person) bool { return slices.ContainsFunc(who, p.same) })
	}
	s = b.Series
	s.Members = nil
	for i, m := range b.Members {
		if theirs(b.members[i]) {
			s.Members = append(s.Members, m)
		}
	}
	if len(s.Members) == 0 && theirs(b.credits) {
		s.Members = b.Members
	}
	return s, len(s.Members) > 0
}

// heldElsewhere is what a local series' books hold on borrowed, the community
// series its name is in other libraries (server#678), beyond held, what they
// hold on its own (own, with the items made of them; held is nil when it has
// none). authors is the books' credits, in owned's order. They hold there as
// Classify says, with these limits (server#725):
//
//   - a book holds only works by an author of its own (borrowedSeries.by);
//   - a book its own series place (one lists its work, or has a work at its
//     place) is that volume, so on a borrowed one it holds the work its title
//     names, none by its position;
//   - no book holds a work the items list.
func heldElsewhere(own []Series, items []catalog.UpcomingItem, held [][]string, borrowed []borrowedSeries,
	owned []OwnedBook, authors []string, now time.Time, window int) [][]string {
	if held == nil {
		held = make([][]string, len(owned))
	}
	owned = slices.Clone(owned)
	for _, s := range own {
		at := workSpans(s.Members)
		for i := range owned {
			b := &owned[i]
			place, placed := b.place()
			b.settled = b.settled || slices.ContainsFunc(s.Members, func(m catalog.MetaSeriesMember) bool {
				sp, numbered := at[m.WorkID]
				return m.WorkID != "" && (m.WorkID == b.WorkID || (placed && numbered && place.holds(sp)))
			})
		}
	}
	listed := map[string]bool{}
	for _, it := range items {
		listed[it.WorkID] = true
	}
	// One author's books at a time, on that author's works; the other books
	// only as the known works they are.
	done := map[string]bool{}
	for _, author := range authors {
		if done[author] {
			continue
		}
		done[author] = true
		people := creditPeople(author)
		var series []Series
		for _, b := range borrowed {
			if s, ok := b.by(people); ok {
				series = append(series, s)
			}
		}
		if len(series) == 0 {
			continue
		}
		books := slices.Clone(owned)
		for i, b := range books {
			if authors[i] != author && b.WorkID == "" {
				books[i] = OwnedBook{}
			}
		}
		_, more := Classify(series, books, now, window)
		for i, works := range more {
			if authors[i] != author {
				continue
			}
			for _, w := range works {
				if !listed[w] && !slices.Contains(held[i], w) {
					held[i] = append(held[i], w)
				}
			}
		}
	}
	return held
}

// person is one name of an author credit: its key (names.PersonKey) and its
// set of lowercase words.
type person struct {
	key   string
	words map[string]bool
}

// creditPeople is the people an author credit names (names.Split, and a "/"
// between two, as older tags join several). A credit Split leaves whole though
// it lists several (one of them a single word: "Jeff Smith, Bob Kinney, Homer") is
// its names of two words or more. The credit is read composed (NFC), so a name
// an accent decomposes (a path-derived author on macOS) is still itself.
func creditPeople(credit string) []person {
	var out []person
	for part := range strings.SplitSeq(norm.NFC.String(credit), "/") {
		for _, name := range names.Split(part) {
			if strings.Count(name, ",") < 2 {
				out = append(out, newPerson(name))
				continue
			}
			for piece := range strings.SplitSeq(name, ",") {
				if p := newPerson(piece); len(p.words) > 1 {
					out = append(out, p)
				}
			}
		}
	}
	return out
}

func newPerson(name string) person {
	p := person{key: names.PersonKey(name), words: map[string]bool{}}
	for _, w := range strings.FieldsFunc(strings.ToLower(name), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		p.words[w] = true
	}
	return p
}

// same reports whether two credits' names are one person: they fold alike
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
