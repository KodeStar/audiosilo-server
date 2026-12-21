package library

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/epubpos"
	"github.com/kodestar/audiosilo-server/internal/metadata"
	"github.com/kodestar/audiosilo-server/internal/store/storetest"
)

// kosyncID is KOReader's document id of data.
func kosyncID(t *testing.T, data []byte) string {
	t.Helper()
	id, err := epubpos.PartialMD5(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// kosyncMatches is the books KOReader's id md5 finds, as path:current lines.
func kosyncMatches(t *testing.T, cat *catalog.Catalog, ctx context.Context, md5 string) []string {
	t.Helper()
	got, err := cat.BooksByEbookHash(ctx, md5)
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

// TestScanHashesKosyncEbooks: a scan records the KOReader id of every book's
// ebook, a narration EPUB's included (hidden from an old player's context);
// a replaced ebook's old id still finds the book; a moved book takes its ids.
func TestScanHashesKosyncEbooks(t *testing.T) {
	t.Parallel()
	cat, scanner, ctx := newScanEnv(t)
	root := t.TempDir()
	for _, b := range []string{"A/Book", "B/Book", "C/Book"} {
		copyFixtureM4B(t, filepath.Join(root, filepath.FromSlash(b), "01.m4b"))
	}
	real := epubBytes(t, minimalEpub...)
	narration := epubBytes(t, append(minimalEpub, "chapter.xhtml")...)
	writeFile(t, root, "A/Book/Book.epub", real)
	writeFile(t, root, "B/Book/.audiosilo/readalong.epub", narration)
	lib, err := cat.CreateLibrary(ctx, catalog.Library{Name: "L", Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(ctx, *lib); err != nil {
		t.Fatal(err)
	}
	realID, narrationID := kosyncID(t, real), kosyncID(t, narration)
	if got := kosyncMatches(t, cat, ctx, realID); !slices.Equal(got, []string{"A/Book:current"}) {
		t.Errorf("the real ebook's id: %v", got)
	}
	if got := kosyncMatches(t, cat, ctx, narrationID); !slices.Equal(got, []string{"B/Book:current"}) {
		t.Errorf("the narration EPUB's id: %v", got)
	}
	if got := kosyncMatches(t, cat, catalog.WithNarrationEbooks(ctx, false), narrationID); len(got) != 0 {
		t.Errorf("the narration EPUB's id for a 2.7.1 player: %v", got)
	}
	if due, _ := cat.KosyncEbooksDue(ctx, lib.ID, ""); len(due) != 0 {
		t.Errorf("due after the scan: %+v", due)
	}

	// The ebook replaced: the new id is current, the old one still finds it.
	replaced := epubBytes(t, append(minimalEpub, "more.xhtml", "andmore.xhtml")...)
	writeFile(t, root, "A/Book/Book.epub", replaced)
	if _, err := scanner.Scan(ctx, *lib); err != nil {
		t.Fatal(err)
	}
	newID := kosyncID(t, replaced)
	if got := kosyncMatches(t, cat, ctx, newID); !slices.Equal(got, []string{"A/Book:current"}) {
		t.Errorf("the replacement's id: %v", got)
	}
	if got := kosyncMatches(t, cat, ctx, realID); !slices.Equal(got, []string{"A/Book:old"}) {
		t.Errorf("the replaced file's id: %v", got)
	}

	// Moved: both ids go with the book.
	if err := os.Rename(filepath.Join(root, "A"), filepath.Join(root, "D")); err != nil {
		t.Fatal(err)
	}
	res, err := scanner.Scan(ctx, *lib)
	if err != nil || res.Moved != 1 {
		t.Fatalf("moved %+v, %v; want one move", res, err)
	}
	if got := kosyncMatches(t, cat, ctx, newID); !slices.Equal(got, []string{"D/Book:current"}) {
		t.Errorf("after the move, its id: %v", got)
	}
	if got := kosyncMatches(t, cat, ctx, realID); !slices.Equal(got, []string{"D/Book:old"}) {
		t.Errorf("after the move, its old id: %v", got)
	}
}

// TestIndexHashesKosyncEbook: an on-demand index records its book's id at
// once, and so does the Bridge's attachments rescan for a narration EPUB it
// just wrote.
func TestIndexHashesKosyncEbook(t *testing.T) {
	t.Parallel()
	cat, scanner, ctx := newScanEnv(t)
	root := t.TempDir()
	copyFixtureM4B(t, filepath.Join(root, "A", "Book", "01.m4b"))
	data := epubBytes(t, minimalEpub...)
	writeFile(t, root, "A/Book/Book.epub", data)
	lib, err := cat.CreateLibrary(ctx, catalog.Library{Name: "L", Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.IndexPath(ctx, *lib, "A/Book"); err != nil {
		t.Fatal(err)
	}
	if got := kosyncMatches(t, cat, ctx, kosyncID(t, data)); !slices.Equal(got, []string{"A/Book:current"}) {
		t.Errorf("after IndexPath: %v", got)
	}

	copyFixtureM4B(t, filepath.Join(root, "B", "Book", "01.m4b"))
	if _, err := scanner.IndexPath(ctx, *lib, "B/Book"); err != nil {
		t.Fatal(err)
	}
	narration := epubBytes(t, append(minimalEpub, "n.xhtml")...)
	writeFile(t, root, "B/Book/.audiosilo/readalong.epub", narration)
	if _, err := scanner.RefreshAttachments(ctx, *lib, "B/Book"); err != nil {
		t.Fatal(err)
	}
	if got := kosyncMatches(t, cat, ctx, kosyncID(t, narration)); !slices.Equal(got, []string{"B/Book:current"}) {
		t.Errorf("after RefreshAttachments: %v", got)
	}
}

// TestKosyncHashGivesUpOnHeldShare: an ebook whose open doesn't answer is
// given up on at the look's time and nothing is recorded; once it answers,
// the next pass records it. Not parallel: metadata.HoldOpensForTests swaps the
// mount lookup.
func TestKosyncHashGivesUpOnHeldShare(t *testing.T) {
	ctx := t.Context()
	db := storetest.Open(t)
	cat := catalog.New(db, time.Now)
	root, err := filepath.EvalSymlinks(t.TempDir()) // the root the scan walks
	if err != nil {
		t.Fatal(err)
	}
	copyFixtureM4B(t, filepath.Join(root, "A", "Book", "01.m4b"))
	writeFile(t, root, "A/Book/Book.epub", epubBytes(t, minimalEpub...))
	lib, _ := cat.CreateLibrary(ctx, catalog.Library{Name: "L", Root: root})
	s := NewScanner(cat, "", slog.Default())
	s.probeTimeout = 200 * time.Millisecond
	scanWithin(t, s, *lib, 20*time.Second)

	// A new file, recorded by the index, is due; its open hangs.
	data := epubBytes(t, append(minimalEpub, "x.xhtml")...)
	writeFile(t, root, "A/Book/Book.epub", data)
	info, err := os.Stat(filepath.Join(root, "A", "Book", "Book.epub"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cat.SetEbooks(ctx, lib.ID, map[string]catalog.EbookReading{
		"A/Book": {Path: "A/Book/Book.epub", Sig: catalog.EbookSig("Book.epub", info), Size: info.Size()}}); err != nil {
		t.Fatal(err)
	}
	release := metadata.HoldOpensForTests(filepath.Join(root, "A", "Book", "Book.epub"))
	t.Cleanup(release)
	done := make(chan struct{})
	go func() {
		s.hashKosyncEbooks(context.WithoutCancel(ctx), *lib, "")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the hash pass is held by an open that doesn't answer")
	}
	if got := kosyncMatches(t, cat, ctx, kosyncID(t, data)); len(got) != 0 {
		t.Errorf("recorded while held: %v", got)
	}
	release()
	s.hashKosyncEbooks(ctx, *lib, "")
	if got := kosyncMatches(t, cat, ctx, kosyncID(t, data)); !slices.Equal(got, []string{"A/Book:current"}) {
		t.Errorf("after it answers: %v", got)
	}
}
