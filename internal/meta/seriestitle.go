package meta

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/kodestar/audiosilo-server/pkg/match"
)

// What a book's title says of its series: the number of its "Book <n>", and
// what is left of it without the series' name. The player reads titles by the
// same rules (audiosilo-frontend src/lib/series-title.ts), with the same test
// vectors in the same order (series-title.test.ts; TestTitlePosition here,
// upcoming's TestTitleMatch): change the two together.
//
// The scan has its own, stored rule, for a title that begins with the series'
// name (metadata.PositionInTitle): a book it numbers has an index by now.

// BookPosition is a book's effective position in a series (0 for none): its own
// index there, which always wins, else the "Book <n>" its title states
// (TitlePosition). Only an index places a book in more than one series (several:
// its title doesn't say which of them counts it), or one whose number an admin
// cleared (cleared: catalog.Book.SeriesUnnumbered). Upcoming's holding
// (upcoming.OwnedBook), the books PlaceLocal places (api.localRails), /next's
// local step and the series list's positions (api.titlePlace) all go by it, so
// they agree on which volumes are owned.
func BookPosition(index float64, title, series string, several, cleared bool) float64 {
	if index > 0 {
		return index
	}
	if several || cleared {
		return 0
	}
	return float64(TitlePosition(title, series))
}

// TitledWork is a series work whose whole title is a book's own (equal
// match.SeriesKeys, the "Book <n>" in them): its id and position there.
type TitledWork struct{ ID, Position string }

// TitledWorks is the works of one or more series by whole title.
type TitledWorks map[string][]TitledWork

// Add files a work under its title; one with no id is none a book can be.
func (t TitledWorks) Add(id, title, position string) {
	if id != "" {
		k := match.SeriesKey(title)
		t[k] = append(t[k], TitledWork{ID: id, Position: position})
	}
}

// Of is the works whose whole title is title, for WholeTitleWork.
func (t TitledWorks) Of(title string) []TitledWork { return t[match.SeriesKey(title)] }

// WholeTitleWork is which of named, the works of a book's whole title, is the
// book, n the place that title states: the only one, wherever it sits ("The Lion
// Mistress: Book 3" is number 7 of The Eburosi Chronicles, the 3 its trilogy's),
// of several the one at n, else "" (the title doesn't say which).
func WholeTitleWork(named []TitledWork, n float64) string {
	if len(named) == 0 {
		return ""
	}
	if !slices.ContainsFunc(named, func(w TitledWork) bool { return w.ID != named[0].ID }) {
		return named[0].ID
	}
	for _, w := range named {
		if start, end, ok := ParseSpan(w.Position); ok && SamePosition(start, n) && SamePosition(end, n) {
			return w.ID
		}
	}
	return ""
}

// numberWords are the numbers a title spells out, from one.
var numberWords = []string{"one", "two", "three", "four", "five", "six", "seven", "eight", "nine", "ten",
	"eleven", "twelve", "thirteen", "fourteen", "fifteen", "sixteen", "seventeen", "eighteen", "nineteen", "twenty"}

// NumberWord is the number w spells in lower-case English, one to twenty; 0 for
// anything else.
func NumberWord(w string) int { return slices.Index(numberWords, w) + 1 }

// Character classes both repos' patterns are built from. titleSpace is
// unicode.IsSpace spelled out: RE2's \s is ASCII only and JavaScript's isn't.
// separators is the inside of a class: what sets a title's parts apart (a
// hyphen too, but only before a space, so it is written out where it counts).
const (
	wordChar   = `[\p{L}\p{M}\p{N}]`
	notWord    = `[^\p{L}\p{M}\p{N}]`
	titleSpace = `[\t-\r\x{85}\p{Z}]`
	separators = `,:;|(\[{–—`
)

var (
	spelled = `(` + strings.Join(numberWords, "|") + `)`
	// bookNumber is a trailing "Book <n>" ("(Book 8)", ", Book #8.", "Book
	// Eight"), "Book" a word of its own: "Notebook 2" carries none, nor does
	// "Cafe\u0301book 2" (a mark is part of its word).
	bookNumber = regexp.MustCompile(`(?i)(?:^|` + notWord + `)book(?:` + notWord + `*([0-9]+)|` + notWord + `+` + spelled + `)` + notWord + `*$`)
	// placeNumber is the "Book <n>" a position is read from: bookNumber's, but
	// set off by what comes before it (the first group: the title's start, a
	// separator, or only space), of three digits at most, and with nothing but
	// brackets and separators after it ("Book 1 &" is none).
	placeNumber = regexp.MustCompile(`(?i)(^|[` + separators + `]` + titleSpace + `*|-` + titleSpace + `+|` + titleSpace + `+)` +
		`book(?:` + titleSpace + `*#?` + titleSpace + `*([0-9]{1,3})|` + titleSpace + `+` + spelled + `)` +
		`(?:` + titleSpace + `|[)\]}.` + separators + `-])*$`)
	// titlePart ends one part of a title and starts another.
	titlePart = regexp.MustCompile(`[` + separators + `]|-` + titleSpace)
	// partStart ends what comes before a title's part: a name after it is that
	// part's, "Dune" in "Prelude to Dune" isn't.
	partStart = regexp.MustCompile(`(?:[)\]}` + separators + `]|-` + titleSpace + `)` + titleSpace + `*$`)
	// otherPart is words after the series' name beginning a title that may be
	// another series': a bracket left open before the "Book <n>" ("Star Wars:
	// Dark Force Rising (The Thrawn Trilogy, Book 2)"), closed ones inside it
	// aside, one level deep ("(Drenai [publication order], Book 1)"), or a second
	// part. A comma starts none: a book's own title may hold one.
	otherPart = regexp.MustCompile(`(?s)[(\[{](?:[^()\[\]{}]|[(\[{][^()\[\]{}]*[)\]}])*$|` + wordChar + `.*(?:[:;|–—]|-` + titleSpace + `).*` + wordChar)
	// otherCount is a second count in a title (a split release's "1 of 5" and a
	// later run's "Era 2" too), or a word for several volumes in one: the title's
	// "Book <n>" then isn't plainly the place of one volume.
	otherCount = regexp.MustCompile(`(?i)(?:^|` + notWord + `)(?:(?:arcs?|books?|cycles?|eras?|parts?|seasons?|series|vols?|volumes?)` + notWord + `*(?:[0-9]+|` + spelled + `)|[0-9]+` + titleSpace + `+of` + titleSpace + `+[0-9]+|omnibus|box(?:ed)?` + notWord + `*set)(?:` + notWord + `|$)`)
)

// isWordRune reports whether r is part of a word. A mark counts, so a
// decomposed accent (NFD, as macOS folder names) never breaks its word.
func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsMark(r) || unicode.IsNumber(r)
}

// isUnspaced reports whether r is of a script written without spaces between
// words, where a name may end before any letter.
func isUnspaced(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar)
}

// SeriesPrefixes is the keys a title may spell series named names with: each
// name's key, and the same with a leading "the" (added when the name has none,
// dropped when it has one), longest first.
func SeriesPrefixes(names ...string) []string {
	var out []string
	for _, n := range names {
		k := match.SeriesKey(n)
		if k == "" {
			continue
		}
		out = append(out, k)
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

// seriesPrefix is where the longest series name (one of prefixes) that begins
// title as whole words ends, 0 for none: "Wingspan" never begins with "Wing",
// but "三体死神永生" does with "三体" (isUnspaced).
func seriesPrefix(title string, prefixes []string) int {
	key := match.SeriesKey(title)
	if !slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(key, p) }) {
		return 0
	}
	end, prev, unspaced := 0, false, false // the previous rune a word's; of an unspaced script
	for i, r := range title {
		word, next := isWordRune(r), isUnspaced(r)
		if prev && (!word || unspaced || next) && slices.Contains(prefixes, match.SeriesKey(title[:i])) {
			end = i
		}
		prev, unspaced = word, next
	}
	if prev && slices.Contains(prefixes, key) {
		end = len(title)
	}
	return end
}

// seriesSuffix is where the longest series name (one of prefixes) that ends
// title as whole words, after at least one other word, starts; 0 for none:
// "Diary of a Wimpy Kid" in "Hard Luck - Diary of a Wimpy Kid," or "The
// Meltdown: Diary of a Wimpy Kid", whatever joins them (" - ", ": ", ", ", a
// space). A name inside a word ("Wing" in "Redwing") or mid-title is never one.
func seriesSuffix(title string, prefixes []string) int {
	key := match.SeriesKey(title)
	if !slices.ContainsFunc(prefixes, func(p string) bool { return len(key) > len(p) && strings.HasSuffix(key, p) }) {
		return 0 // the usual title: no key per word of it
	}
	seen, prev := false, false // a word seen before; the previous rune a word's
	for i, r := range title {
		word := isWordRune(r)
		if word && seen && !prev && slices.Contains(prefixes, match.SeriesKey(title[i:])) {
			return i
		}
		seen = seen || word
		prev = word
	}
	return 0
}

// findBook is re's submatches in title, re ending it ("Hard Luck (Book 8)") or
// ending what comes before the series name that does ("Hard Luck (Book 8) -
// Diary of a Wimpy Kid"); nil for none.
func findBook(re *regexp.Regexp, title string, prefixes []string) []int {
	if m := re.FindStringSubmatchIndex(title); m != nil {
		return m
	}
	if i := seriesSuffix(title, prefixes); i > 0 {
		return re.FindStringSubmatchIndex(title[:i])
	}
	return nil
}

// bookCount is the number in findBook's match m of title: its last two groups,
// the digits or else the spelled number; 0 when neither reads as a number
// above 0 (or it is past what the player's numbers hold exactly).
func bookCount(title string, m []int) int64 {
	n := m[len(m)-4:]
	if n[0] < 0 {
		return int64(NumberWord(strings.ToLower(title[n[2]:n[3]])))
	}
	count, err := strconv.ParseInt(title[n[0]:n[1]], 10, 64) // an int may be 32 bits
	if err != nil || count > 1<<53-1 {
		return 0
	}
	return count
}

// TitlePosition is the place in the series named series that title states as
// "Book <n>" (digits, or "one" to "twenty"), 0 for none: "Diary of a Wimpy Kid,
// Book 8", "Hard Luck (Book Eight)", "Hard Luck (Book 8) - Diary of a Wimpy
// Kid". A wrong place hides a release the listener lacks, so an unclear title
// gives none:
//
//   - the "Book <n>" ends the title, or only the series' name follows it, and it
//     is a whole number alone ("Book 2.5", "Book 1 & 2", "Books 1-3" are none);
//   - it is set off by a separator or by the series' name before it: "The
//     Jungle Book 2" is a title, "Diary of a Wimpy Kid Book 8" a place;
//   - a title of several parts names the series in the whole of its last part
//     before it, or first with the book's own title alone between them, else the
//     number may be another series' ("The Way of Kings (The Stormlight Archive,
//     Book 1)" in the series "Cosmere", "The Scions of Shannara: The Heritage of
//     Shannara, Book 1" in "Shannara", otherPart's in "Star Wars");
//   - no other count, box set or omnibus comes before it (otherCount), but in
//     the series' own name ("Mistborn: Era 2").
func TitlePosition(title, series string) int {
	prefixes := SeriesPrefixes(series)
	m := findBook(placeNumber, title, prefixes)
	if m == nil {
		return 0
	}
	head := title[:m[0]]
	if !strings.ContainsFunc(head, isWordRune) {
		return int(bookCount(title, m))
	}
	// rest is head without the series' name, beginning it or the whole of its
	// last part; named is whether that part is the name.
	begins, unclear := seriesPrefix(head, prefixes), titlePart
	if begins > 0 {
		unclear = otherPart
	}
	rest := head[begins:]
	named := !strings.ContainsFunc(rest, isWordRune)
	if at := seriesSuffix(head, prefixes); at > 0 && at >= begins && partStart.MatchString(head[:at]) {
		rest, named = head[begins:at], true
	}
	spaced := strings.TrimSpace(title[m[2]:m[3]]) == ""
	if otherCount.MatchString(rest) || (!named && (spaced || unclear.MatchString(rest))) {
		return 0
	}
	return int(bookCount(title, m))
}

// SeriesTitle is a title as it names one book of a series: its key
// (match.SeriesKey: letters and digits, lower case), its "Book <n>"'s number (0
// for none, bookNumber: wider than TitlePosition, as here it only ever rules a
// book out), and its rest: the key without a series name beginning it as whole
// words, that "Book <n>", and a series name ending what is left when something
// stays: "Hard Luck - Diary of a Wimpy Kid, Book 8" and "Hard Luck (Book 8) -
// Diary of a Wimpy Kid" leave "hardluck". The prefix goes first, so a series
// whose name ends in "Book" keeps its own word: "Jungle Book 2" in "The Jungle
// Book" leaves "2", as "The Jungle Book 2" does. Numbered is a title that is the
// series' name and its "Book <n>" alone ("The Primal Hunter: Book Two"): no
// rest, but a volume plainly named.
type SeriesTitle struct {
	Key, Rest string
	Book      int64
	Numbered  bool
}

// ReadSeriesTitle reads title with the series' names as SeriesPrefixes gives
// them.
func ReadSeriesTitle(title string, prefixes []string) SeriesTitle {
	t := SeriesTitle{Key: match.SeriesKey(title)}
	start, end := seriesPrefix(title, prefixes), len(title)
	head, number := title, "" // the title before its "Book <n>"; that
	if m := findBook(bookNumber, title, prefixes); m != nil {
		if n := bookCount(title, m); n > 0 {
			t.Book, number = n, match.SeriesKey(title[m[0]:m[1]])
			head = title[:m[0]]
			if m[0] >= start { // else the "Book" is the series name's own
				end = m[0]
			}
		}
	}
	if i := seriesSuffix(head, prefixes); i > start && match.SeriesKey(title[start:i]) != "" {
		end = i
	}
	t.Rest = match.SeriesKey(title[start:end])
	t.Numbered = t.Rest == "" && t.Book > 0 && t.Key != number
	return t
}
