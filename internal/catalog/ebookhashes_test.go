package catalog

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/metadata"
	"github.com/kodestar/audiosilo-server/internal/store/storetest"
)

const (
	md5A = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	md5B = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	md5C = "cccccccccccccccccccccccccccccccc"
	md5D = "dddddddddddddddddddddddddddddddd"
	md5E = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
)

// testClock is a settable clock for a catalog.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (k *testClock) now() time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.t
}

func (k *testClock) add(d time.Duration) {
	k.mu.Lock()
	k.t = k.t.Add(d)
	k.mu.Unlock()
}

// hashBooks is a catalog on clock with a library of four books: Real (a real
// ebook), Narr (a narration EPUB only), Both (a real ebook and a narration
// EPUB: the real one wins) and None.
func hashBooks(t *testing.T, clock *testClock) (*Catalog, context.Context, *Library) {
	t.Helper()
	c, ctx := New(storetest.Open(t), clock.now), context.Background()
	lib, err := c.CreateLibrary(ctx, Library{Name: "L", Root: "/tmp/l"})
	if err != nil {
		t.Fatal(err)
	}
	narration := AttachmentsReading{Sig: "readalong.epub:9:1", Files: metadata.AttachmentFiles{
		NarrationEbook: &metadata.NarrationEbook{Path: "x/.audiosilo/readalong.epub", Size: 9, ModTime: time.Unix(1, 0)}}}
	for _, b := range []Book{
		{RelPath: "Real", EbookFile: EbookReading{Path: "Real/r.epub", Sig: "10:1:r.epub", Size: 10}},
		{RelPath: "Narr", Attachments: narration},
		{RelPath: "Both", EbookFile: EbookReading{Path: "Both/b.epub", Sig: "20:1:b.epub", Size: 20}, Attachments: narration},
		{RelPath: "None"},
	} {
		b.LibraryID, b.Title, b.IsFolder = lib.ID, b.RelPath, true
		if _, err := c.UpsertBook(ctx, &b); err != nil {
			t.Fatal(err)
		}
	}
	return c, ctx, lib
}

// dueEbooks is the KOReader due list of the library as path=ebook path(source).
func dueEbooks(t *testing.T, c *Catalog, ctx context.Context, libID int64, bookPath string) []string {
	t.Helper()
	due, err := c.KosyncEbooksDue(ctx, libID, bookPath)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, d := range due {
		out = append(out, d.BookPath+"="+d.Ebook.Path+"("+d.Ebook.Source+")")
	}
	slices.Sort(out)
	return out
}

// matches is BooksByEbookHash's answer as path:current lines.
func matches(t *testing.T, c *Catalog, ctx context.Context, md5 string) []string {
	t.Helper()
	got, err := c.BooksByEbookHash(ctx, md5)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range got {
		cur := "old"
		if m.Current {
			cur = "current"
		}
		out = append(out, m.BookPath+":"+cur)
	}
	return out
}

// TestKosyncEbooksDue: every book with an ebook is due until its file's id is
// recorded (the real ebook where it has one, else the narration EPUB), and
// due again once its ebook changes; a book with none never is.
func TestKosyncEbooksDue(t *testing.T) {
	t.Parallel()
	clock := &testClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	c, ctx, lib := hashBooks(t, clock)
	want := []string{"Both=Both/b.epub()", "Narr=x/.audiosilo/readalong.epub(transcript)", "Real=Real/r.epub()"}
	if got := dueEbooks(t, c, ctx, lib.ID, ""); !slices.Equal(got, want) {
		t.Fatalf("due = %v, want %v", got, want)
	}
	if got := dueEbooks(t, c, ctx, lib.ID, "Real"); !slices.Equal(got, want[2:]) {
		t.Errorf("due for Real = %v", got)
	}
	if got := dueEbooks(t, c, ctx, lib.ID, "None"); len(got) != 0 {
		t.Errorf("due for None = %v", got)
	}
	// An id of another file (a sig the row doesn't have) leaves it due.
	if err := c.RecordEbookHash(ctx, lib.ID, "Real", Ebook{Path: "Real/r.epub"}, md5C, "11:1:r.epub"); err != nil {
		t.Fatal(err)
	}
	if got := dueEbooks(t, c, ctx, lib.ID, "Real"); len(got) != 1 {
		t.Errorf("due after another file's id = %v", got)
	}
	if err := c.RecordEbookHash(ctx, lib.ID, "Real", Ebook{Path: "Real/r.epub"}, md5A, "10:1:r.epub"); err != nil {
		t.Fatal(err)
	}
	if got := dueEbooks(t, c, ctx, lib.ID, "Real"); len(got) != 0 {
		t.Errorf("due after its id = %v", got)
	}
	// The ebook changes: due again.
	if err := c.SetEbooks(ctx, lib.ID, map[string]EbookReading{"Real": {Path: "Real/r.epub", Sig: "12:2:r.epub", Size: 12}}); err != nil {
		t.Fatal(err)
	}
	if got := dueEbooks(t, c, ctx, lib.ID, "Real"); len(got) != 1 {
		t.Errorf("due after the ebook changed = %v", got)
	}
}

// TestEbookHashesKeepOld: a replaced ebook's id still finds the book, as not
// current; the new one is current; a book keeps its newest 8 ids.
func TestEbookHashesKeepOld(t *testing.T) {
	t.Parallel()
	clock := &testClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	c, ctx, lib := hashBooks(t, clock)
	real := Ebook{Path: "Real/r.epub"}
	if err := c.RecordEbookHash(ctx, lib.ID, "Real", real, md5A, "10:1:r.epub"); err != nil {
		t.Fatal(err)
	}
	if got := matches(t, c, ctx, md5A); !slices.Equal(got, []string{"Real:current"}) {
		t.Fatalf("matches = %v", got)
	}
	clock.add(time.Hour)
	if err := c.SetEbooks(ctx, lib.ID, map[string]EbookReading{"Real": {Path: "Real/r.epub", Sig: "12:2:r.epub", Size: 12}}); err != nil {
		t.Fatal(err)
	}
	if err := c.RecordEbookHash(ctx, lib.ID, "Real", real, md5B, "12:2:r.epub"); err != nil {
		t.Fatal(err)
	}
	if got := matches(t, c, ctx, md5A); !slices.Equal(got, []string{"Real:old"}) {
		t.Errorf("the old id = %v, want the book, not current", got)
	}
	if got := matches(t, c, ctx, md5B); !slices.Equal(got, []string{"Real:current"}) {
		t.Errorf("the new id = %v", got)
	}
	// The same file put back (same bytes, a new signature): its id is current again.
	if err := c.SetEbooks(ctx, lib.ID, map[string]EbookReading{"Real": {Path: "Real/r.epub", Sig: "10:3:r.epub", Size: 10}}); err != nil {
		t.Fatal(err)
	}
	if err := c.RecordEbookHash(ctx, lib.ID, "Real", real, md5A, "10:3:r.epub"); err != nil {
		t.Fatal(err)
	}
	if got := matches(t, c, ctx, md5A); !slices.Equal(got, []string{"Real:current"}) {
		t.Errorf("the id put back = %v", got)
	}
	// The same file in two books: the current one first, then the newest.
	if err := c.RecordEbookHash(ctx, lib.ID, "Both", Ebook{Path: "Both/b.epub"}, md5B, "20:1:b.epub"); err != nil {
		t.Fatal(err)
	}
	if got := matches(t, c, ctx, md5B); !slices.Equal(got, []string{"Both:current", "Real:old"}) {
		t.Errorf("two books = %v", got)
	}
	// Ten ids: the newest 8 stay.
	var ids []string
	for i := range 10 {
		clock.add(time.Minute)
		id := string(rune('0'+i)) + md5A[1:]
		ids = append(ids, id)
		if err := c.RecordEbookHash(ctx, lib.ID, "Narr", Ebook{Path: "x", Source: EbookFromTranscript}, id, "s"); err != nil {
			t.Fatal(err)
		}
	}
	for i, id := range ids {
		if got := len(matches(t, c, ctx, id)); (got == 1) != (i >= 2) {
			t.Errorf("id %d of 10: %d matches, want kept = %v", i, got, i >= 2)
		}
	}
	// Nothing is recorded for a path no book is at.
	if err := c.RecordEbookHash(ctx, lib.ID, "Gone", real, md5C, "1:1:g.epub"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ebook_hashes WHERE rel_path = 'Gone'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("rows for no book = %d, %v", n, err)
	}
}

// TestEbookHashesNarrationGate: a narration EPUB's id is recorded as such and
// matches only for a caller who sees narration EPUBs (a KOReader reader token
// does; a player before 2.8.0 doesn't); a real ebook's id matches everyone. An
// old id matches only while the book's ebook is of its source: the narration
// EPUB's once a real ebook replaced it, or the real ebook's once only the
// narration EPUB is left, matches nothing.
func TestEbookHashesNarrationGate(t *testing.T) {
	t.Parallel()
	clock := &testClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	c, ctx, lib := hashBooks(t, clock)
	narr := Ebook{Path: "x/.audiosilo/readalong.epub", Source: EbookFromTranscript}
	if err := c.RecordEbookHash(ctx, lib.ID, "Narr", narr, md5A, "9:1000000000:readalong.epub"); err != nil {
		t.Fatal(err)
	}
	if err := c.RecordEbookHash(ctx, lib.ID, "Both", narr, md5B, "9:1000000000:readalong.epub"); err != nil {
		t.Fatal(err)
	}
	if err := c.RecordEbookHash(ctx, lib.ID, "Both", Ebook{Path: "Both/b.epub"}, md5C, "20:1:b.epub"); err != nil {
		t.Fatal(err)
	}
	var source string
	if err := c.db.QueryRowContext(ctx, `SELECT source FROM ebook_hashes WHERE md5 = ?`, md5A).Scan(&source); err != nil || source != "transcript" {
		t.Errorf("source = %q, %v; want transcript", source, err)
	}
	if got := matches(t, c, ctx, md5A); !slices.Equal(got, []string{"Narr:current"}) {
		t.Errorf("seen: %v", got)
	}
	if got := matches(t, c, ctx, md5B); len(got) != 0 {
		t.Errorf("a narration id where a real ebook won: %v, want none", got)
	}
	// An old id of the book's ebook's source still matches: a narration EPUB
	// remade, a real ebook replaced.
	if err := c.RecordEbookHash(ctx, lib.ID, "Narr", narr, md5D, "8:1:readalong.epub"); err != nil {
		t.Fatal(err)
	}
	if err := c.RecordEbookHash(ctx, lib.ID, "Both", Ebook{Path: "Both/b.epub"}, md5E, "19:1:b.epub"); err != nil {
		t.Fatal(err)
	}
	if got := matches(t, c, ctx, md5D); !slices.Equal(got, []string{"Narr:old"}) {
		t.Errorf("an old narration id of a narration-only book: %v", got)
	}
	if got := matches(t, c, ctx, md5E); !slices.Equal(got, []string{"Both:old"}) {
		t.Errorf("an old real ebook id of a book with a real ebook: %v", got)
	}
	old := WithNarrationEbooks(ctx, false)
	for _, id := range []string{md5A, md5B} {
		if got := matches(t, c, old, id); len(got) != 0 {
			t.Errorf("hidden caller, narration id %s: %v", id, got)
		}
	}
	if got := matches(t, c, old, md5C); !slices.Equal(got, []string{"Both:current"}) {
		t.Errorf("hidden caller, a real ebook's id: %v", got)
	}
	// The real ebook removed: the narration EPUB is the book's again, its id
	// current, and the real ebook's ids match nothing.
	if err := c.SetEbooks(ctx, lib.ID, map[string]EbookReading{"Both": {}}); err != nil {
		t.Fatal(err)
	}
	if got := matches(t, c, ctx, md5B); !slices.Equal(got, []string{"Both:current"}) {
		t.Errorf("the narration id once the real ebook went: %v", got)
	}
	for _, id := range []string{md5C, md5E} {
		if got := matches(t, c, ctx, id); len(got) != 0 {
			t.Errorf("a real ebook id %s once only the narration EPUB is left: %v, want none", id, got)
		}
	}
	// A book whose ebook is gone is no match, its rows kept.
	if err := c.SetAttachments(ctx, lib.ID, map[string]AttachmentsReading{"Both": {Sig: "none"}}); err != nil {
		t.Fatal(err)
	}
	if got := matches(t, c, ctx, md5C); len(got) != 0 {
		t.Errorf("a book with no ebook now: %v", got)
	}
}

// TestEbookHashesKeptAfterLongStay: a full scan's prune sees a present book's
// ids, so a book indexed long after its ids were hashed and then gone keeps
// them all (an old one too) for 90 days from the last prune that saw it.
func TestEbookHashesKeptAfterLongStay(t *testing.T) {
	t.Parallel()
	clock := &testClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	c, ctx, lib := hashBooks(t, clock)
	real := Ebook{Path: "Real/r.epub"}
	for id, sig := range map[string]string{md5A: "1:1:old.epub", md5B: "10:1:r.epub"} {
		if err := c.RecordEbookHash(ctx, lib.ID, "Real", real, id, sig); err != nil {
			t.Fatal(err)
		}
	}
	clock.add(200 * 24 * time.Hour)
	if n, err := c.PruneEbookHashes(ctx, lib.ID); err != nil || n != 0 {
		t.Fatalf("pruned a book that is there: %d, %v", n, err)
	}
	if err := c.DeleteBookAt(ctx, lib.ID, "Real"); err != nil {
		t.Fatal(err)
	}
	rows := func() int {
		t.Helper()
		var n int
		if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ebook_hashes WHERE rel_path = 'Real'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	clock.add(24 * time.Hour)
	if n, err := c.PruneEbookHashes(ctx, lib.ID); err != nil || n != 0 || rows() != 2 {
		t.Errorf("a day after the book went, hashed 200 days before: pruned %d (%v), %d left; want both kept", n, err, rows())
	}
	clock.add(90 * 24 * time.Hour)
	if n, err := c.PruneEbookHashes(ctx, lib.ID); err != nil || n != 2 || rows() != 0 {
		t.Errorf("91 days after: pruned %d (%v), %d left; want both gone", n, err, rows())
	}
}

// TestEbookHashesMoveAndPrune: a move carries a book's ids (old ones too) and
// drops what an earlier book left at the new path; a book gone keeps its ids
// for 90 days; a library deleted takes them; recording one is user state.
func TestEbookHashesMoveAndPrune(t *testing.T) {
	t.Parallel()
	clock := &testClock{t: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	c, ctx, lib := hashBooks(t, clock)
	real := Ebook{Path: "Real/r.epub"}
	before, _ := c.ContentGeneration()
	for id, sig := range map[string]string{md5A: "1:1:old.epub", md5B: "10:1:r.epub"} {
		if err := c.RecordEbookHash(ctx, lib.ID, "Real", real, id, sig); err != nil {
			t.Fatal(err)
		}
	}
	if after, _ := c.ContentGeneration(); after != before {
		t.Errorf("recording ids moved the content generation %d -> %d", before, after)
	}
	moved := Book{LibraryID: lib.ID, RelPath: "Moved", Title: "Moved", IsFolder: true,
		EbookFile: EbookReading{Path: "Moved/r.epub", Sig: "10:1:r.epub", Size: 10}}
	if _, err := c.UpsertBook(ctx, &moved); err != nil {
		t.Fatal(err)
	}
	if err := c.RecordEbookHash(ctx, lib.ID, "Moved", real, md5C, "stale"); err != nil {
		t.Fatal(err)
	}
	if err := c.MoveDurableState(ctx, lib.ID, "Real", "Moved"); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteBookAt(ctx, lib.ID, "Real"); err != nil {
		t.Fatal(err)
	}
	if got := matches(t, c, ctx, md5B); !slices.Equal(got, []string{"Moved:current"}) {
		t.Errorf("after the move, its id = %v", got)
	}
	if got := matches(t, c, ctx, md5A); !slices.Equal(got, []string{"Moved:old"}) {
		t.Errorf("after the move, its old id = %v", got)
	}
	if got := matches(t, c, ctx, md5C); len(got) != 0 {
		t.Errorf("the earlier book's id at the new path = %v, want dropped", got)
	}
	if got := dueEbooks(t, c, ctx, lib.ID, "Moved"); len(got) != 0 {
		t.Errorf("the moved book is due: %v", got)
	}

	// A book gone: kept for 90 days, then pruned; a book there is never pruned.
	if err := c.DeleteBookAt(ctx, lib.ID, "Moved"); err != nil {
		t.Fatal(err)
	}
	if err := c.RecordEbookHash(ctx, lib.ID, "Both", Ebook{Path: "Both/b.epub"}, md5C, "20:1:b.epub"); err != nil {
		t.Fatal(err)
	}
	clock.add(89 * 24 * time.Hour)
	if n, err := c.PruneEbookHashes(ctx, lib.ID); err != nil || n != 0 {
		t.Errorf("pruned at 89 days: %d, %v", n, err)
	}
	clock.add(2 * 24 * time.Hour)
	if n, err := c.PruneEbookHashes(ctx, lib.ID); err != nil || n != 2 {
		t.Errorf("pruned at 91 days: %d, %v; want the gone book's 2", n, err)
	}
	if got := matches(t, c, ctx, md5C); !slices.Equal(got, []string{"Both:current"}) {
		t.Errorf("a book still there: %v", got)
	}
	if err := c.DeleteLibrary(ctx, lib.ID); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ebook_hashes`).Scan(&n); err != nil || n != 0 {
		t.Errorf("rows after the library went: %d, %v", n, err)
	}
}
