package catalog

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/kodestar/audiosilo-server/internal/metadata"
)

const (
	shaA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	shaB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// testHead is a map head made from ebook shaA and files.
func testHead(files ...metadata.ReadalongFile) *metadata.ReadalongHead {
	return &metadata.ReadalongHead{Format: metadata.ReadalongFormat, Ebook: metadata.ReadalongEbook{SHA256: shaA},
		Audio:       metadata.ReadalongAudio{Files: files},
		GeneratedAt: "2026-11-02T10:11:12Z", Coverage: metadata.ReadalongCoverage{Text: 0.996, Audio: 0.987}}
}

// TestReadalongState: ready only for the ebook the map was made from and the
// same audio (count, paths as a set, each length within 0.25 s); the ebook is
// checked first.
func TestReadalongState(t *testing.T) {
	t.Parallel()
	f := func(p string, d float64) metadata.ReadalongFile { return metadata.ReadalongFile{Path: p, Duration: d} }
	head := testHead(f("01.mp3", 100), f("02.mp3", 200))
	ready := `{"state":"ready","coverage":0.996,"generated_at":"2026-11-02T10:11:12Z"}`
	audio := `{"state":"stale","reason":"audio_changed"}`
	ebook := `{"state":"stale","reason":"ebook_changed"}`
	cases := []struct {
		name  string
		sha   string
		files []metadata.ReadalongFile
		want  string
	}{
		{"same", shaA, []metadata.ReadalongFile{f("01.mp3", 100), f("02.mp3", 200)}, ready},
		{"another order", shaA, []metadata.ReadalongFile{f("02.mp3", 200), f("01.mp3", 100)}, ready},
		{"the digest in capitals", strings.ToUpper(shaA), []metadata.ReadalongFile{f("01.mp3", 100), f("02.mp3", 200)}, ready},
		{"within the slack", shaA, []metadata.ReadalongFile{f("01.mp3", 100.25), f("02.mp3", 199.75)}, ready},
		{"a second trimmed", shaA, []metadata.ReadalongFile{f("01.mp3", 99), f("02.mp3", 200)}, audio},
		{"just past the slack", shaA, []metadata.ReadalongFile{f("01.mp3", 100.251), f("02.mp3", 200)}, audio},
		{"a file gone", shaA, []metadata.ReadalongFile{f("01.mp3", 100)}, audio},
		{"a file added", shaA, []metadata.ReadalongFile{f("01.mp3", 100), f("02.mp3", 200), f("03.mp3", 1)}, audio},
		{"a file renamed", shaA, []metadata.ReadalongFile{f("01.mp3", 100), f("2.mp3", 200)}, audio},
		{"the book's files repeat", shaA, []metadata.ReadalongFile{f("01.mp3", 100), f("01.mp3", 100)}, audio},
		{"another ebook", shaB, []metadata.ReadalongFile{f("01.mp3", 100), f("02.mp3", 200)}, ebook},
		{"another ebook and audio", shaB, []metadata.ReadalongFile{f("01.mp3", 1)}, ebook},
	}
	for _, tc := range cases {
		got, _ := json.Marshal(ReadalongState(head, tc.sha, tc.files))
		if string(got) != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
	// A map listing a file twice is never the book's.
	if st := ReadalongState(testHead(f("01.mp3", 100), f("01.mp3", 100)), shaA,
		[]metadata.ReadalongFile{f("01.mp3", 100), f("02.mp3", 100)}); st.State != ReadalongStale {
		t.Errorf("a repeated map file: %+v", st)
	}
	if ReadalongState(nil, shaA, nil) != nil {
		t.Error("no map: want no state")
	}
}

// TestReadalongStateAcrossProbes (server#775): a map made on the lengths FFmpeg 7
// reads of a book's MP3s stays ready on the ones FFmpeg 8 reads of the same
// files, without the encoder's delay and padding, however many files the book
// has; a second trimmed from one of them, or differences that add up to more
// than 2 s and more than 0.05 s a file, are other audio.
func TestReadalongStateAcrossProbes(t *testing.T) {
	t.Parallel()
	book := func(lengths ...float64) []metadata.ReadalongFile {
		out := make([]metadata.ReadalongFile, len(lengths))
		for i, d := range lengths {
			out[i] = metadata.ReadalongFile{Path: fmt.Sprintf("%03d.mp3", i+1), Duration: d}
		}
		return out
	}
	same := func(n int, d float64) []metadata.ReadalongFile { return book(slices.Repeat([]float64{d}, n)...) }
	// The Call of the Wild's three files (22.05 kHz, LAME 3.98): what ffprobe
	// 7.1 reads, rounded as a map holds it, and 8.1 and 9.1.
	wild := book(1507.03, 1361.293, 2066.051)
	trimmed := same(100, 60)
	trimmed[41].Duration = 59
	cases := []struct {
		name         string
		mapped, book []metadata.ReadalongFile
		want         string
	}{
		{"FFmpeg 7's lengths, then 8's", wild, book(1506.977732, 1361.180952, 2065.966077), ReadalongReady},
		{"FFmpeg 8's lengths, then 7's", book(1506.978, 1361.181, 2065.966), book(1507.030204, 1361.293061, 2066.050612), ReadalongReady},
		{"a second trimmed as well", wild, book(1506.977732, 1360.180952, 2065.966077), ReadalongStale},
		{"100 files, 44.1 kHz padding in each", same(100, 60.044), same(100, 60), ReadalongReady},
		{"100 files, a second trimmed from one", same(100, 60), trimmed, ReadalongStale},
		{"200 files, 0.05 s in each to the last bit", same(200, 0.05), same(200, 0), ReadalongReady},
		{"100 files, past 0.05 s a file", same(100, 60.0625), same(100, 60), ReadalongStale},
		{"a few files, 2 s in all", same(8, 60.25), same(8, 60), ReadalongReady},
		{"a few files, past 2 s", same(9, 60.25), same(9, 60), ReadalongStale},
		{"differences both ways are added up", book(slices.Repeat([]float64{60.25, 59.75}, 5)...), same(10, 60), ReadalongStale},
	}
	for _, tc := range cases {
		if st := ReadalongState(testHead(tc.mapped...), shaA, tc.book); st.State != tc.want {
			t.Errorf("%s: %+v, want %s", tc.name, st, tc.want)
		}
	}
}

// TestBookAudioFiles: paths relative to the book, a single-file book its own
// one file by its base name, a book on the library root unprefixed.
func TestBookAudioFiles(t *testing.T) {
	t.Parallel()
	got := BookAudioFiles("A/Book", true, 0, []BookFile{{RelPath: "A/Book/CD1/01.mp3", Duration: 1}, {RelPath: "A/Book/02.mp3", Duration: 2}})
	if want := []metadata.ReadalongFile{{Path: "CD1/01.mp3", Duration: 1}, {Path: "02.mp3", Duration: 2}}; !equalFiles(got, want) {
		t.Errorf("folder book = %+v", got)
	}
	if got := BookAudioFiles("A/Loose.m4b", false, 42, nil); !equalFiles(got, []metadata.ReadalongFile{{Path: "Loose.m4b", Duration: 42}}) {
		t.Errorf("single-file book = %+v", got)
	}
	if got := BookAudioFiles(".", true, 0, []BookFile{{RelPath: "01.mp3", Duration: 1}}); !equalFiles(got, []metadata.ReadalongFile{{Path: "01.mp3", Duration: 1}}) {
		t.Errorf("root book = %+v", got)
	}
}

func equalFiles(a, b []metadata.ReadalongFile) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestReadalongIndex: a stored map's head reads back, a map is never generated
// content (Book.generated stays off), only books with a map and an ebook whose
// digest isn't current are due for hashing, and a digest is recorded only for
// the ebook the row still names, with the signature it was computed for.
func TestReadalongIndex(t *testing.T) {
	t.Parallel()
	c, ctx := newTestCatalog(t)
	lib, _ := c.CreateLibrary(ctx, Library{Name: "L", Root: "/tmp/l"})
	head := testHead(metadata.ReadalongFile{Path: "a.mp3", Duration: 1})
	for _, b := range []Book{
		{RelPath: "Mapped", EbookFile: EbookReading{Path: "Mapped/b.epub", Sig: "10:1:b.epub", Size: 10},
			Attachments: AttachmentsReading{Sig: "readalong.json:5:1", Files: metadata.AttachmentFiles{Readalong: head}}},
		{RelPath: "NoEbook", Attachments: AttachmentsReading{Sig: "readalong.json:5:1", Files: metadata.AttachmentFiles{Readalong: head}}},
		{RelPath: "NoMap", EbookFile: EbookReading{Path: "NoMap/b.epub", Sig: "10:1:b.epub", Size: 10}},
	} {
		b.LibraryID, b.Title, b.IsFolder = lib.ID, b.RelPath, true
		if _, err := c.UpsertBook(ctx, &b); err != nil {
			t.Fatal(err)
		}
	}
	got, err := c.BookReadalongAt(ctx, lib.ID, "Mapped")
	if err != nil || got.Head == nil || got.Head.Ebook.SHA256 != shaA || got.HashedSig != "" || got.EbookSHA256 != "" {
		t.Fatalf("indexed = %+v, %v", got, err)
	}
	if b, _ := c.GetBookByPath(ctx, lib.ID, "Mapped"); b.Generated || b.Readalong != nil {
		t.Errorf("a map: generated = %v, readalong = %+v; want neither on a read", b.Generated, b.Readalong)
	}
	if got, _ := c.BookReadalongAt(ctx, lib.ID, "NoMap"); got.Head != nil {
		t.Errorf("no map: %+v", got)
	}
	if _, err := c.BookReadalongAt(ctx, lib.ID, "Nobody"); err != ErrNotFound {
		t.Errorf("no book: %v", err)
	}
	due, err := c.ReadalongEbooksDue(ctx, lib.ID, "")
	if err != nil || len(due) != 1 || due[0] != (EbookDue{BookPath: "Mapped", Ebook: Ebook{Path: "Mapped/b.epub"}, IsFolder: true}) {
		t.Fatalf("due = %+v, %v", due, err)
	}
	if due, _ := c.ReadalongEbooksDue(ctx, lib.ID, "NoMap"); len(due) != 0 {
		t.Errorf("due for NoMap = %+v", due)
	}
	// A digest of an ebook the row no longer names is never recorded.
	if _, err := c.SetEbookDigest(ctx, lib.ID, "Mapped", "Mapped/old.epub", "", "10:1:old.epub", shaB); err != nil {
		t.Fatal(err)
	}
	if got, _ := c.BookReadalongAt(ctx, lib.ID, "Mapped"); got.HashedSig != "" || got.EbookSHA256 != "" {
		t.Errorf("a digest of another ebook: %+v", got)
	}
	// One of the file on disk newer than the last scan is kept with its own
	// signature: current for a request that finds that file, not for the index.
	if _, err := c.SetEbookDigest(ctx, lib.ID, "Mapped", "Mapped/b.epub", "", "11:1:b.epub", shaB); err != nil {
		t.Fatal(err)
	}
	if got, _ := c.BookReadalongAt(ctx, lib.ID, "Mapped"); got.HashedSig != "11:1:b.epub" || got.EbookSHA256 != shaB {
		t.Errorf("a digest of a newer file: %+v", got)
	}
	// A slow hash of the older file, started when no digest was stored (the
	// scan's due read), is not recorded over it (server#265).
	if _, err := c.SetEbookDigest(ctx, lib.ID, "Mapped", "Mapped/b.epub", "", "10:1:b.epub", shaA); err != nil {
		t.Fatal(err)
	}
	if got, _ := c.BookReadalongAt(ctx, lib.ID, "Mapped"); got.HashedSig != "11:1:b.epub" || got.EbookSHA256 != shaB {
		t.Errorf("a slow hash of the older file overwrote the newer digest: %+v", got)
	}
	// Still due for the index, with the signature its digest is of, so the
	// scan's hashing can tell the file on disk is already hashed.
	if due, _ := c.ReadalongEbooksDue(ctx, lib.ID, "Mapped"); len(due) != 1 || due[0].HashedSig != "11:1:b.epub" {
		t.Errorf("due after a newer file's digest = %+v", due)
	}
	if _, err := c.SetEbookDigest(ctx, lib.ID, "Mapped", "Mapped/b.epub", "11:1:b.epub", "10:1:b.epub", shaA); err != nil {
		t.Fatal(err)
	}
	if got, _ := c.BookReadalongAt(ctx, lib.ID, "Mapped"); got.EbookSHA256 != shaA || got.HashedSig != "10:1:b.epub" {
		t.Errorf("recorded digest: %+v", got)
	}
	if due, _ := c.ReadalongEbooksDue(ctx, lib.ID, ""); len(due) != 0 {
		t.Errorf("due after hashing = %+v", due)
	}
	// The ebook changes: the digest is no longer current, and it is due again.
	if err := c.SetEbooks(ctx, lib.ID, map[string]EbookReading{"Mapped": {Path: "Mapped/b.epub", Sig: "12:2:b.epub", Size: 12}}); err != nil {
		t.Fatal(err)
	}
	if due, _ := c.ReadalongEbooksDue(ctx, lib.ID, "Mapped"); len(due) != 1 {
		t.Errorf("due after the ebook changed = %+v", due)
	}
}
