package meta

import (
	"slices"
	"testing"
)

// The player's seriesTitlePosition table (src/lib/series-title.test.ts), line for line:
// title, series, position.
func TestTitlePosition(t *testing.T) {
	t.Parallel()
	const wimpy = "Diary of a Wimpy Kid"
	for _, tc := range []struct {
		title, series string
		want          int
	}{
		// Set off by a separator, or after the series' name.
		{"Diary of a Wimpy Kid, Book 8", wimpy, 8},
		{"Diary of a Wimpy Kid Book 8", wimpy, 8},
		{"The Diary of a Wimpy Kid: Book #8.", wimpy, 8},
		{"Hard Luck (Book 8)", wimpy, 8},
		{"Hard Luck [Book 08]", wimpy, 8},
		{"Hard Luck - Book 8", wimpy, 8},
		{"Hard Luck \u2013 Book 8", wimpy, 8},
		{"Hard Luck,\u00a0Book\u00a08", wimpy, 8},
		{"Book 8", wimpy, 8},
		{"Diary of a Wimpy Kid! Book 8", wimpy, 8},
		{"Diary of a Wimpy Kid: Diary of a Wimpy Kid Book 1", wimpy, 1},
		{"Diary of a Wimpy Kid: Hard Luck (Book 8)", wimpy, 8},
		{"Hard Luck - Diary of a Wimpy Kid, Book 8", wimpy, 8},
		{"The Meltdown: Diary of a Wimpy Kid Book 13", wimpy, 13},
		{"Azarinth Healer: A LitRPG Adventure (Book 5)", "Azarinth Healer", 5},
		// Before the series name that ends the title.
		{"Hard Luck (Book 8) - Diary of a Wimpy Kid", wimpy, 8},
		{"Hard Luck, Book 8 - The Diary of a Wimpy Kid", wimpy, 8},
		{"Hard Luck (Book 8) [Diary of a Wimpy Kid]", wimpy, 8},
		{"Hard Luck (Book 8) - Extras", wimpy, 0},
		{"The Jungle Book 2 - Disney Classics", "Disney Classics", 0},
		// Spelled out, one to twenty.
		{"Diary of a Wimpy Kid, Book One", wimpy, 1},
		{"Diary of a Wimpy Kid: BOOK SIXTEEN", wimpy, 16},
		{"Hard Luck (Book Twenty)", wimpy, 20},
		{"Hard Luck (Book Twenty-One)", wimpy, 0},
		{"Hard Luck (Book Twenty One)", wimpy, 0},
		{"Hard Luck (Bookone)", wimpy, 0},
		{"Hard Luck (Book Eighth)", wimpy, 0},
		{"Hard Luck (Book VIII)", wimpy, 0},
		// A title that only holds the words.
		{"The Jungle Book 2", "Disney Classics", 0},
		{"The Jungle Book 2", "The Jungle Book", 0},
		{"The Jungle Book, Book 2", "The Jungle Book", 2},
		{"Sketchbook 2", "Sketches", 0},
		{"E-Book 2", "Sketches", 0},
		{"Read This Book One", "Sketches", 0},
		{"Book One of the Fallen", "Sketches", 0},
		{"Never Read Book 2 First", "Sketches", 0},
		{"Hard Luck, Book 8: The Return", wimpy, 0},
		// Several volumes, parts of one, or no whole number.
		{"Diary of a Wimpy Kid, Books 1-3", wimpy, 0},
		{"Diary of a Wimpy Kid, Book 1-3", wimpy, 0},
		{"Diary of a Wimpy Kid, Book 1 & 2", wimpy, 0},
		{"Diary of a Wimpy Kid, Book One and Two", wimpy, 0},
		{"Diary of a Wimpy Kid, Book 1, Book 2", wimpy, 0},
		{"Diary of a Wimpy Kid, Books One & Two, Book 3", wimpy, 0},
		{"Diary of a Wimpy Kid Omnibus, Book 2", wimpy, 0},
		{"Diary of a Wimpy Kid Boxed Set, Book 2", wimpy, 0},
		{"Diary of a Wimpy Kid, Volume 2, Book 1", wimpy, 0},
		{"Words of Radiance (1 of 5) [Dramatized Adaptation]: The Stormlight Archive, Book 2", "The Stormlight Archive", 0},
		{"Mistborn Era 2, Book 1", "Mistborn", 0},
		{"Mistborn Era 2, Book 1", "Mistborn: Era 2", 1},
		{"Shadows of Self: Mistborn Era 2, Book 2", "Mistborn: Era 2", 2},
		{"Books 1-3 - Diary of a Wimpy Kid", wimpy, 0},
		{"Book 1 & 2 - Diary of a Wimpy Kid", wimpy, 0},
		{"Diary of a Wimpy Kid, Book 2.5", wimpy, 0},
		{"Diary of a Wimpy Kid, Book .5", wimpy, 0},
		{"Hard Luck (Book 2.5) - Diary of a Wimpy Kid", wimpy, 0},
		{"Diary of a Wimpy Kid, Book 0", wimpy, 0},
		{"Diary of a Wimpy Kid, Book 1984", wimpy, 0},
		// The number may be another series'.
		{"The Way of Kings (The Stormlight Archive, Book 1)", "Cosmere", 0},
		{"The Way of Kings: The Stormlight Archive, Book 1", "Cosmere", 0},
		{"The Way of Kings (The Stormlight Archive, Book 1)", "The Stormlight Archive", 1},
		{"Star Wars: Dark Force Rising (The Thrawn Trilogy, Book 2)", "Star Wars", 0},
		{"Star Wars (The Thrawn Trilogy, Book 2)", "Star Wars", 0},
		{"Star Wars - Dark Force Rising - The Thrawn Trilogy, Book 2", "Star Wars", 0},
		{"Star Wars: Dark Force Rising (Star Wars, Book 2)", "Star Wars", 2},
		{"The Chronicles of Narnia: The Lion, the Witch and the Wardrobe (Book 2)", "The Chronicles of Narnia", 2},
		{"The Scions of Shannara: The Heritage of Shannara, Book 1", "Shannara", 0},
		{"Dune: House Atreides (Prelude to Dune, Book 1)", "Dune", 0},
		{"Prelude to Dune Book 1", "Dune", 0},
		// Its name may hold brackets of its own, the book's series' too.
		{"Drenai [chronological order]: Legend (Drenai [publication order], Book 1)", "Drenai [chronological order]", 0},
		{"Gauntlet Wars (Star Force Universe (Jyr), Book 87)", "Gauntlet Wars", 0},
		{"Drenai [publication order]: Legend (Drenai [publication order], Book 1)", "Drenai [publication order]", 1},
		{"Drenai: Legend [Unabridged] (Book 1)", "Drenai", 1},
		// Decomposed accents (NFD, as macOS folder names).
		{"Cafe\u0301book 2", "Café", 0},
		{"Cafe\u0301 Book 2", "Café", 2},
		{"Café, Book 2", "Cafe\u0301", 2},
		{"Le Cafe\u0301 (Book 2) - Se\u0301rie", "Série", 2},
		{"Wingspan Book 2", "Wing", 0},
		{"", wimpy, 0},
	} {
		if got := TitlePosition(tc.title, tc.series); got != tc.want {
			t.Errorf("TitlePosition(%q, %q) = %d, want %d", tc.title, tc.series, got, tc.want)
		}
	}
}

func TestBookPosition(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		index   float64
		title   string
		several bool
		cleared bool // the player's series_unnumbered
		want    float64
	}{
		{0, "Saga, Book 5", false, false, 5},
		{2.5, "Saga, Book 5", false, false, 2.5}, // its own index always wins
		{2, "Saga, Book 5", true, false, 2},
		{0, "Saga, Book 5", true, false, 0}, // of which of its series?
		{0, "Saga", false, false, 0},
		{0, "Saga, Book 5", false, true, 0}, // an admin cleared its number
		{2, "Saga, Book 5", false, true, 2},
		{0, "Saga, Book 5", true, true, 0},
	} {
		if got := BookPosition(tc.index, tc.title, "Saga", tc.several || tc.cleared); got != tc.want {
			t.Errorf("BookPosition(%v, %q, several %v, cleared %v) = %v, want %v", tc.index, tc.title, tc.several, tc.cleared, got, tc.want)
		}
	}
}

// The player's seriesTitlePrefixes gives the same ("the" is a word before any
// white space, as Unicode has it).
func TestSeriesPrefixes(t *testing.T) {
	t.Parallel()
	for name, want := range map[string][]string{
		"The Expanse":      {"theexpanse", "expanse"},
		"Expanse":          {"theexpanse", "expanse"},
		"The\tExpanse":     {"theexpanse", "expanse"},
		"The\u00a0Expanse": {"theexpanse", "expanse"},
		"The\u0085Expanse": {"theexpanse", "expanse"},
		"The\ufeffExpanse": {"thetheexpanse", "theexpanse"},
		"The":              {"thethe", "the"},
		"The !!":           {"the"},
		"!!":               nil,
	} {
		if got := SeriesPrefixes(name); !slices.Equal(got, want) {
			t.Errorf("SeriesPrefixes(%q) = %q, want %q", name, got, want)
		}
	}
}
