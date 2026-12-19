package upcoming

import (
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
// books don't show numbering them alike, or that owned's don't, places books by
// title alone (Series.unproven).
func sharedWith(own []Series, owned []OwnedBook, shared []sharedSeries) []borrowedSeries {
	var out []borrowedSeries
	for _, sh := range shared {
		if sh.counts.otherwise || slices.ContainsFunc(own, func(s Series) bool { return s.ID == sh.ID }) {
			continue
		}
		b := borrowedSeries{Series: sh.Series, members: make([][]person, len(sh.Members)), credits: make([][]person, len(sh.Members))}
		b.unproven = !sh.counts.alike() || !numberedAlike(workSpans(sh.Members), owned)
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
//   - a book its own series place (one lists its work, or has a work at its
//     place) is that volume, so on a borrowed one it holds at most the work its
//     title names (titledWorks), none by its position;
//   - no book holds a work the items list.
func heldElsewhere(own []Series, items []catalog.UpcomingItem, held [][]string, borrowed []borrowedSeries,
	owned []OwnedBook, now time.Time, window int) [][]string {
	owned = slices.Clone(owned)
	for _, s := range own {
		at := workSpans(s.Members)
		for i := range owned {
			b := &owned[i]
			if b.settled {
				continue
			}
			place, placed := b.place()
			b.settled = slices.ContainsFunc(s.Members, func(m catalog.MetaSeriesMember) bool {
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
			if b.Author != author && b.WorkID == "" {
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
