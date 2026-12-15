package catalog

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/metadata"
	"github.com/kodestar/audiosilo-server/internal/store/storetest"
)

// opdsLibrary is a catalog with a books library of: three Discworld novels
// with ebooks (one also in "City Watch" at 1 through more_series), a book
// whose only ebook is the narration EPUB, one with no ebook at all (by an
// author and in a series nothing else has), a co-credited one, and a second
// books library with one ebook; plus a podcasts library.
func opdsLibrary(t *testing.T) (*Catalog, context.Context, *Library, *Library) {
	t.Helper()
	c, ctx := New(storetest.Open(t), time.Now), context.Background()
	lib, err := c.CreateLibrary(ctx, Library{Name: "Books", Root: "/tmp/b"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := c.CreateLibrary(ctx, Library{Name: "Other", Root: "/tmp/o"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateLibrary(ctx, Library{Name: "Pods", Root: "/tmp/p", Kind: KindPodcasts}); err != nil {
		t.Fatal(err)
	}
	ebook := func(rel string) EbookReading {
		return EbookReading{Path: rel + "/b.epub", Sig: "10:1:b.epub", Size: 10}
	}
	narration := AttachmentsReading{Sig: "readalong.epub:9:1", Files: metadata.AttachmentFiles{
		NarrationEbook: &metadata.NarrationEbook{Path: "Narr/.audiosilo/readalong.epub", Size: 9, ModTime: time.Unix(1, 0)}}}
	day := func(d int) string { return time.Date(2026, 1, d, 0, 0, 0, 0, time.UTC).Format(time.RFC3339) }
	for _, b := range []Book{
		{RelPath: "Pratchett/Guards", Title: "Guards! Guards!", Author: "Terry Pratchett", Series: "Discworld", SeriesIndex: 8,
			AddedAt: day(3), EbookFile: ebook("Pratchett/Guards")},
		{RelPath: "Pratchett/Colour", Title: "The Colour of Magic", Author: "Terry Pratchett", Series: "Discworld", SeriesIndex: 1,
			AddedAt: day(1), EbookFile: ebook("Pratchett/Colour")},
		{RelPath: "Pratchett/Mort", Title: "mort", Author: "Terry Pratchett", Series: "Discworld", SeriesIndex: 4,
			AddedAt: day(2), EbookFile: ebook("Pratchett/Mort")},
		{RelPath: "Narr", Title: "Narrated", Author: "Nora", AddedAt: day(4), Attachments: narration},
		{RelPath: "None", Title: "No Ebook", Author: "Nobody Else", Series: "Lonely", SeriesIndex: 1, AddedAt: day(5)},
		{RelPath: "Both", Title: "Good Omens", Author: "Terry Pratchett, Neil Gaiman", AddedAt: day(6), EbookFile: ebook("Both")},
	} {
		b.LibraryID, b.IsFolder = lib.ID, true
		if _, err := c.UpsertBook(ctx, &b); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.UpsertBook(ctx, &Book{LibraryID: other.ID, RelPath: "X", IsFolder: true, Title: "Elsewhere",
		Author: "Terry Pratchett", AddedAt: day(9), EbookFile: ebook("X")}); err != nil {
		t.Fatal(err)
	}
	if err := c.EditBook(ctx, lib.ID, "Pratchett/Guards", BookEdit{Set: map[string]string{
		FieldMoreSeries: `[{"name":"City Watch","position":1}]`}}); err != nil {
		t.Fatal(err)
	}
	return c, ctx, lib, other
}

// ebookTitles is EbookBooks' page as titles, and whether more follow.
func ebookTitles(t *testing.T, c *Catalog, ctx context.Context, q EbookQuery) ([]string, bool) {
	t.Helper()
	books, more, err := c.EbookBooks(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, b := range books {
		if b.Ebook == nil {
			t.Errorf("%s: listed with no ebook", b.Title)
		}
		out = append(out, b.Title)
	}
	return out, more
}

// TestEbookBooks: only books with an ebook the caller sees, in their scopes,
// in books libraries, in each order, paged by offset with "more".
func TestEbookBooks(t *testing.T) {
	t.Parallel()
	c, ctx, lib, other := opdsLibrary(t)
	all := []Scope{{LibraryID: lib.ID, AllowAll: true}, {LibraryID: other.ID, AllowAll: true}}
	for _, tc := range []struct {
		name string
		q    EbookQuery
		want []string
	}{
		{"newest", EbookQuery{Order: EbooksNewest}, []string{"Elsewhere", "Good Omens", "Narrated", "Guards! Guards!", "mort", "The Colour of Magic"}},
		{"by title, any case", EbookQuery{Order: EbooksByTitle}, []string{"Elsewhere", "Good Omens", "Guards! Guards!", "mort", "Narrated", "The Colour of Magic"}},
		{"an author, by series then title", EbookQuery{Author: "Terry Pratchett", Order: EbooksBySeries},
			[]string{"The Colour of Magic", "mort", "Guards! Guards!", "Elsewhere", "Good Omens"}},
		{"a co-author alone", EbookQuery{Author: "Neil Gaiman", Order: EbooksBySeries}, []string{"Good Omens"}},
		{"an author with a NUL", EbookQuery{Author: "Neil\x00Gaiman", Order: EbooksBySeries}, nil},
		{"a series in order", EbookQuery{Series: "discworld", Order: EbooksInSeries}, []string{"The Colour of Magic", "mort", "Guards! Guards!"}},
		{"a series through more_series", EbookQuery{Series: "City Watch", Order: EbooksInSeries}, []string{"Guards! Guards!"}},
		{"a series with no ebook", EbookQuery{Series: "Lonely", Order: EbooksInSeries}, nil},
		// A name of no letter keys to itself, quoted into the order: a NUL in it
		// must not end the SQL early.
		{"a series of a NUL", EbookQuery{Series: "'\x00", Order: EbooksInSeries}, nil},
		{"search", EbookQuery{Search: "guards", Order: EbooksByRank}, []string{"Guards! Guards!"}},
		{"search by author", EbookQuery{Search: "gaiman", Order: EbooksByRank}, []string{"Good Omens"}},
		{"search, no ebook", EbookQuery{Search: "nobody", Order: EbooksByRank}, nil},
		{"search, no words", EbookQuery{Search: "!!", Order: EbooksByRank}, nil},
		{"search, empty", EbookQuery{Search: "", Order: EbooksByRank}, nil},
	} {
		tc.q.Scopes, tc.q.Limit = all, 50
		if got, more := ebookTitles(t, c, ctx, tc.q); !slices.Equal(got, tc.want) || more {
			t.Errorf("%s = %q more %v, want %q", tc.name, got, more, tc.want)
		}
	}

	// Paged: two a page, more until the last.
	var pages [][]string
	for offset := 0; ; offset += 2 {
		got, more := ebookTitles(t, c, ctx, EbookQuery{Scopes: all, Order: EbooksByTitle, Offset: offset, Limit: 2})
		pages = append(pages, got)
		if !more {
			break
		}
	}
	if fmt.Sprint(pages) != "[[Elsewhere Good Omens] [Guards! Guards! mort] [Narrated The Colour of Magic]]" {
		t.Errorf("pages = %q", pages)
	}

	// Denied: a scope of one path, another library, no scopes, the
	// narration EPUB for a caller who doesn't see one.
	if got, _ := ebookTitles(t, c, ctx, EbookQuery{Scopes: []Scope{{LibraryID: lib.ID, Paths: []string{"Pratchett/Mort", "None"}}},
		Order: EbooksByTitle, Limit: 50}); !slices.Equal(got, []string{"mort"}) {
		t.Errorf("one path = %q, want [mort]", got)
	}
	if got, _ := ebookTitles(t, c, ctx, EbookQuery{Scopes: []Scope{{LibraryID: other.ID, AllowAll: true}}, Order: EbooksByTitle, Limit: 50}); !slices.Equal(got, []string{"Elsewhere"}) {
		t.Errorf("the other library = %q", got)
	}
	if got, _ := ebookTitles(t, c, ctx, EbookQuery{Order: EbooksByTitle, Limit: 50}); got != nil {
		t.Errorf("no scopes = %q", got)
	}
	old := WithNarrationEbooks(ctx, false)
	if got, _ := ebookTitles(t, c, old, EbookQuery{Scopes: all, Order: EbooksByTitle, Limit: 50}); slices.Contains(got, "Narrated") {
		t.Errorf("a caller who sees no narration EPUB lists it: %q", got)
	}
	books, _, err := c.EbookBooks(ctx, EbookQuery{Scopes: all, Search: "narrated", Order: EbooksByRank, Limit: 50})
	if err != nil || len(books) != 1 || !books[0].Ebook.Narration() {
		t.Fatalf("narration book = %+v %v", books, err)
	}
}

// TestEbookAggregates: authors, series and libraries count only books with an
// ebook in scope; a name with none is not listed.
func TestEbookAggregates(t *testing.T) {
	t.Parallel()
	c, ctx, lib, other := opdsLibrary(t)
	all := []Scope{{LibraryID: lib.ID, AllowAll: true}, {LibraryID: other.ID, AllowAll: true}}
	people, err := c.EbookAuthors(ctx, all)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(people) != "[{Neil Gaiman 1 0} {Nora 1 0} {Terry Pratchett 5 0}]" {
		t.Errorf("authors = %v", people)
	}
	series, err := c.EbookSeries(ctx, all)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range series {
		got = append(got, fmt.Sprintf("%s:%d", s.Name, s.Books))
	}
	if !slices.Equal(got, []string{"City Watch:1", "Discworld:3"}) {
		t.Errorf("series = %q", got)
	}
	libs, err := c.EbookLibraries(ctx, all)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(libs) != fmt.Sprintf("[{%d Books 5} {%d Other 1}]", lib.ID, other.ID) {
		t.Errorf("libraries = %v", libs)
	}

	// Denied: a scope of one book counts it alone; no scopes, nothing.
	one := []Scope{{LibraryID: lib.ID, Paths: []string{"Pratchett/Mort"}}}
	if people, _ := c.EbookAuthors(ctx, one); fmt.Sprint(people) != "[{Terry Pratchett 1 0}]" {
		t.Errorf("one book's authors = %v", people)
	}
	if series, _ := c.EbookSeries(ctx, one); len(series) != 1 || series[0].Books != 1 {
		t.Errorf("one book's series = %v", series)
	}
	if libs, _ := c.EbookLibraries(ctx, one); len(libs) != 1 || libs[0].Books != 1 {
		t.Errorf("one book's libraries = %v", libs)
	}
	for _, f := range []func() (int, error){
		func() (int, error) { p, err := c.EbookAuthors(ctx, nil); return len(p), err },
		func() (int, error) { s, err := c.EbookSeries(ctx, nil); return len(s), err },
		func() (int, error) { l, err := c.EbookLibraries(ctx, nil); return len(l), err },
	} {
		if n, err := f(); n != 0 || err != nil {
			t.Errorf("no scopes = %d %v", n, err)
		}
	}
}
