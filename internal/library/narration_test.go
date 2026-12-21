package library

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/metadata"
	"github.com/kodestar/audiosilo-server/internal/store/storetest"
)

// Bridge Phase 3d: the EPUB the Bridge made from a book's narration
// (.audiosilo/readalong.epub) is found among its attachments, by stem for a
// single-file book; a real ebook wins.

// TestScannerReadsNarrationEbook: a scan finds a folder book's and a
// single-file book's narration EPUB and makes it the book's ebook (source
// transcript); an unreadable one, one through a link and one in an ignored
// .audiosilo folder are none; a real ebook beside the audio wins, and once it
// is gone the narration EPUB is the ebook again; a podcasts library never
// reads one.
func TestScannerReadsNarrationEbook(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := storetest.Open(t)
	cat := catalog.New(db, time.Now)
	scanner := NewScanner(cat, "", slog.Default())
	root := t.TempDir()
	for _, p := range []string{"A/Book/audio.m4b", "Loose.m4b", "B/Book/audio.m4b", "C/Book/audio.m4b", "D/Book/audio.m4b"} {
		copyFixtureM4B(t, filepath.Join(root, filepath.FromSlash(p)))
	}
	epub := epubBytes(t, minimalEpub...)
	writeFile(t, root, "A/Book/.audiosilo/readalong.epub", epub)
	writeFile(t, root, ".audiosilo/Loose.readalong.epub", epub)
	writeFile(t, root, "B/Book/.audiosilo/readalong.epub", []byte("not a zip"))
	writeFile(t, root, "Elsewhere/readalong.epub", epub)
	if err := os.MkdirAll(filepath.Join(root, "C", "Book", ".audiosilo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "Elsewhere", "readalong.epub"), filepath.Join(root, "C", "Book", ".audiosilo", "readalong.epub")); err != nil {
		t.Skip("no symlinks here:", err)
	}
	writeFile(t, root, "D/Book/.audiosilo/readalong.epub", epub)
	lib, err := cat.CreateLibrary(ctx, catalog.Library{Name: "L", Root: root, IgnorePatterns: []string{"D/Book/.audiosilo/"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(ctx, *lib); err != nil {
		t.Fatal(err)
	}
	ebookOf := func(rel string) *catalog.Ebook {
		t.Helper()
		b, err := cat.GetBookByPath(ctx, lib.ID, rel)
		if err != nil {
			t.Fatal(err)
		}
		return b.Ebook
	}
	for rel, want := range map[string]string{"A/Book": "A/Book/.audiosilo/readalong.epub", "Loose.m4b": ".audiosilo/Loose.readalong.epub"} {
		if e := ebookOf(rel); e == nil || *e != (catalog.Ebook{Path: want, Size: int64(len(epub)), Source: catalog.EbookFromTranscript}) {
			t.Errorf("%s: ebook = %+v, want %s from the narration", rel, e, want)
		}
	}
	for _, rel := range []string{"B/Book", "C/Book", "D/Book"} {
		if e := ebookOf(rel); e != nil {
			t.Errorf("%s: ebook = %+v, want none", rel, e)
		}
	}
	// Opened by its book, never by its stored path through the hidden folder.
	book, _ := cat.GetBookByPath(ctx, lib.ID, "A/Book")
	f, _, err := OpenBookEbook(*lib, book)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(f)
	_ = f.Close()
	if string(got) != string(epub) {
		t.Errorf("opened %d bytes, want the EPUB", len(got))
	}

	// A real ebook wins; gone again, the narration EPUB is back.
	real := epubBytes(t, append([]string{"extra.xhtml"}, minimalEpub...)...)
	writeFile(t, root, "A/Book/Real.epub", real)
	if _, err := scanner.Scan(ctx, *lib); err != nil {
		t.Fatal(err)
	}
	if e := ebookOf("A/Book"); e == nil || *e != (catalog.Ebook{Path: "A/Book/Real.epub", Size: int64(len(real))}) {
		t.Errorf("with a real ebook: %+v", e)
	}
	if err := os.Remove(filepath.Join(root, "A", "Book", "Real.epub")); err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(ctx, *lib); err != nil {
		t.Fatal(err)
	}
	if e := ebookOf("A/Book"); e == nil || !e.Narration() {
		t.Errorf("the real ebook gone: %+v, want the narration EPUB", e)
	}
	// The EPUB gone: none.
	if err := os.Remove(filepath.Join(root, "A", "Book", ".audiosilo", "readalong.epub")); err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(ctx, *lib); err != nil {
		t.Fatal(err)
	}
	if e := ebookOf("A/Book"); e != nil {
		t.Errorf("the EPUB gone: %+v", e)
	}
}

// TestNarrationEbookHidden: a context that says its caller doesn't see
// narration EPUBs (an older player) reads none; a real ebook stays visible.
func TestNarrationEbookHidden(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := storetest.Open(t)
	cat := catalog.New(db, time.Now)
	scanner := NewScanner(cat, "", slog.Default())
	root := t.TempDir()
	copyFixtureM4B(t, filepath.Join(root, "A", "Book", "audio.m4b"))
	copyFixtureM4B(t, filepath.Join(root, "R", "Book", "audio.m4b"))
	epub := epubBytes(t, minimalEpub...)
	writeFile(t, root, "A/Book/.audiosilo/readalong.epub", epub)
	writeFile(t, root, "R/Book/Real.epub", epub)
	lib, _ := cat.CreateLibrary(ctx, catalog.Library{Name: "L", Root: root})
	if _, err := scanner.Scan(ctx, *lib); err != nil {
		t.Fatal(err)
	}
	old := catalog.WithNarrationEbooks(ctx, false)
	if b, _ := cat.GetBookByPath(old, lib.ID, "A/Book"); b.Ebook != nil {
		t.Errorf("hidden: %+v", b.Ebook)
	}
	if _, has, err := cat.BookEbookAt(old, lib.ID, "A/Book"); has || err != nil {
		t.Errorf("hidden BookEbookAt = %v, %v", has, err)
	}
	if _, has, _ := cat.BookEbookAt(ctx, lib.ID, "A/Book"); !has {
		t.Error("visible BookEbookAt: none")
	}
	if b, _ := cat.GetBookByPath(old, lib.ID, "R/Book"); b.Ebook == nil || b.Ebook.Narration() {
		t.Errorf("a real ebook, hidden context: %+v", b.Ebook)
	}
}

// TestNarrationEbookDigest: a book with a read-along map of its narration EPUB
// has that EPUB hashed (the effective ebook) and the map reads ready.
func TestNarrationEbookDigest(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := storetest.Open(t)
	cat := catalog.New(db, time.Now)
	scanner := NewScanner(cat, "", slog.Default())
	root := t.TempDir()
	copyFixtureM4B(t, filepath.Join(root, "A", "Book", "audio.m4b"))
	epub := epubBytes(t, minimalEpub...)
	writeFile(t, root, "A/Book/.audiosilo/readalong.epub", epub)
	writeAt(t, root, "A/Book/.audiosilo/readalong.json", testReadalong(digestOf(epub)), time.Now().Add(-time.Hour))
	lib, _ := cat.CreateLibrary(ctx, catalog.Library{Name: "L", Root: root})
	if _, err := scanner.Scan(ctx, *lib); err != nil {
		t.Fatal(err)
	}
	b, _ := cat.GetBookByPath(ctx, lib.ID, "A/Book")
	idx, err := cat.BookReadalongAt(ctx, lib.ID, "A/Book")
	if err != nil || idx.EbookSHA256 != digestOf(epub) {
		t.Fatalf("digest = %q, %v; want the narration EPUB's", idx.EbookSHA256, err)
	}
	if due, _ := cat.ReadalongEbooksDue(ctx, lib.ID, ""); len(due) != 0 {
		t.Errorf("due after the hash = %+v", due)
	}
	// A link swapped in for it: no digest, never through the link.
	at := filepath.Join(root, "A", "Book", ".audiosilo", "readalong.epub")
	writeFile(t, root, "Elsewhere.epub", epub)
	if err := os.Remove(at); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "Elsewhere.epub"), at); err != nil {
		t.Skip("no symlinks here:", err)
	}
	if _, err := scanner.EbookDigestNow(ctx, *lib, catalog.ReadalongIndexed{}, b, time.Minute); !errors.Is(err, ErrNoEbook) {
		t.Errorf("a link: %v, want ErrNoEbook", err)
	}
}

// TestNarrationEbookSignatureKept: a book without readalong.epub keeps the
// attachments signature it had before the name was known, and one with it
// lists it last.
func TestNarrationEbookSignatureKept(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	at := time.Unix(1700000000, 0)
	writeAt(t, root, "x/characters.json", testCharacters, at)
	writeAt(t, root, "x/readalong.json", "{}", at)
	files := attachmentFiles{}
	for _, name := range []string{"characters.json", "readalong.json"} {
		info, err := os.Lstat(filepath.Join(root, "x", name))
		if err != nil {
			t.Fatal(err)
		}
		files[name] = info
	}
	before := attachmentsSig(files, "")
	if want := metadata.AttachmentSignature("characters.json", files["characters.json"]) + "," +
		metadata.AttachmentSignature("readalong.json", files["readalong.json"]); before != want {
		t.Fatalf("sig = %q, want %q", before, want)
	}
	writeAt(t, root, "x/readalong.epub", "zip", at)
	info, _ := os.Lstat(filepath.Join(root, "x", "readalong.epub"))
	files["readalong.epub"] = info
	if got := attachmentsSig(files, ""); got != before+","+metadata.AttachmentSignature("readalong.epub", info) {
		t.Errorf("with the EPUB: %q", got)
	}
	if !knownAttachment("Book.readalong.epub") || knownAttachment("readalong.epub.part") {
		t.Error("knownAttachment")
	}
}
