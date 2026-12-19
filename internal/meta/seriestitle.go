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
// same rules (audiosilo-frontend src/components/series/series-model.ts), with
// the same test vectors in the same order (TestTitlePosition here, upcoming's
// TestTitleMatch): change the two together.
//
// The scan has its own, stored rule, for a title that begins with the series'
// name (metadata.PositionInTitle): a book it numbers has an index by now.

// BookPosition is a book's effective position in a series (0 for none): its own
// index there, which always wins, else the "Book <n>" its title states
// (TitlePosition). several is a book in more than one series: its title doesn't
// say which of them counts it, so only an index places it. Upcoming's holding
// (upcoming.OwnedBook) and the books PlaceLocal places (api.localRails) both
// go by it, so the two screens agree on which volumes are owned.
func BookPosition(index float64, title, series string, several bool) float64 {
	if index > 0 {
		return index
	}
	if several {
		return 0
	}
	return float64(TitlePosition(title, series))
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
	// otherCount is a second count in a title, or a word for several volumes in
	// one: the title's "Book <n>" then isn't plainly the place of one volume.
	otherCount = regexp.MustCompile(`(?i)(?:^|` + notWord + `)(?:(?:books?|vols?|volumes?|parts?)` + notWord + `*(?:[0-9]+|` + spelled + `)|omnibus|box(?:ed)?` + notWord + `*set)(?:` + notWord + `|$)`)
)

// isWordRune reports whether r is part of a word. A mark counts, so a
// decomposed accent (NFD, as macOS folder names) never breaks its word.
func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsMark(r) || unicode.IsNumber(r)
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
// title as whole words ends, 0 for none: "Wingspan" never begins with "Wing".
func seriesPrefix(title string, prefixes []string) int {
	key := match.SeriesKey(title)
	if !slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(key, p) }) {
		return 0
	}
	end, prev := 0, false
	for i, r := range title {
		word := isWordRune(r)
		if prev && !word && slices.Contains(prefixes, match.SeriesKey(title[:i])) {
			end = i
		}
		prev = word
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
//   - a title of several parts names the series first or last before it, else
//     the number may be another series' ("The Way of Kings (The Stormlight
//     Archive, Book 1)" in the series "Cosmere");
//   - no other count, box set or omnibus comes before it (otherCount).
func TitlePosition(title, series string) int {
	prefixes := SeriesPrefixes(series)
	m := findBook(placeNumber, title, prefixes)
	if m == nil {
		return 0
	}
	head := title[:m[0]]
	if otherCount.MatchString(head) {
		return 0
	}
	if strings.ContainsFunc(head, isWordRune) {
		begins := seriesPrefix(head, prefixes)
		ends := seriesSuffix(head, prefixes) > 0 || slices.Contains(prefixes, match.SeriesKey(head))
		spaced := strings.TrimSpace(title[m[2]:m[3]]) == ""
		if !ends && (spaced || (begins == 0 && titlePart.MatchString(head))) {
			return 0
		}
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
// Book" leaves "2", as "The Jungle Book 2" does.
type SeriesTitle struct {
	Key, Rest string
	Book      int64
}

// ReadSeriesTitle reads title with the series' names as SeriesPrefixes gives
// them.
func ReadSeriesTitle(title string, prefixes []string) SeriesTitle {
	t := SeriesTitle{Key: match.SeriesKey(title)}
	start, end := seriesPrefix(title, prefixes), len(title)
	head := title // the title before its "Book <n>"
	if m := findBook(bookNumber, title, prefixes); m != nil {
		if n := bookCount(title, m); n > 0 {
			t.Book = n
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
	return t
}
