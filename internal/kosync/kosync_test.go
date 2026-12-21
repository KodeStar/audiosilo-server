package kosync

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/epubpos"
	"github.com/kodestar/audiosilo-server/internal/metadata"
	"github.com/kodestar/audiosilo-server/internal/store"
	"github.com/kodestar/audiosilo-server/internal/store/storetest"
)

// The spike's KOReader places in Frankenstein (pg84, internal/epubpos's
// testdata) and the CFIs they convert to (.release/v2.8.0/koreader-spike/
// RESULTS.md): the tests open the real EPUB and convert with epubpos.
const (
	doc       = "ae2666c78baed5346c8084413e9ce345" // pg84's partial MD5
	otherDoc  = "15dd3107f199ca36c96cde18893e6073" // pg11's, recorded as the book's old id
	xParis    = "/body/DocFragment[21]/body/div/p[12]/text().650"
	cfiParis  = "epubcfi(/6/42!/4/2/26/1:650)"
	xEvils    = "/body/DocFragment[16]/body/div/p[6]/text().200"
	cfiEvils  = "epubcfi(/6/32!/4/2/14/1:200)"
	xEarlier  = "/body/DocFragment[16]/body/div/p[3]/text().5"         // xEvils' chapter, before it
	xEvilsTop = "/body/DocFragment[16]/body/section/p[999]/text().148" // resolves only to xEvils' chapter's start
	xBefore   = "/body/DocFragment[8]/body/div/p[2]/text().3"          // a chapter before it
	xHalf     = "/body/DocFragment[21]/body/div/p[8]/text().39"        // XPointerAt(0.5)
	xSpine    = "/body/DocFragment[30]/body/div.0"                     // a spine item's start
	cfiSpine  = "epubcfi(/6/60!/4/2/999/1:0)"                          // resolves only to its spine item
	cfiNowher = "epubcfi(/6/999!/4/2/1:0)"                             // outside the spine
	xForeign  = "/body/DocFragment[99]/body/p[1]/text().5"             // from another file
	xSpineOf  = "/body/DocFragment[18]/body/section/p[999]/text().0"
	cfiSpineX = "epubcfi(/6/36!/4/2)" // the spine start SpineStartCFI gives xSpineOf
)

// noFraction is a converter whose last fallback (the text at a fraction) finds
// nothing, so a pull has nothing to answer.
type noFraction struct{ Positions }

func (noFraction) XPointerAt(float64) (string, error) { return "", epubpos.ErrUnresolved }

// env is a catalog with one library holding "A/Book" (pg84 as its ebook) and
// "A/Plain" (none), ann granted the library, bob granted nothing, and the
// server's service over it. A/Book's ids are doc (its ebook now) and otherDoc
// (an older copy); "plain" is recorded for A/Plain, which has no ebook to match.
type env struct {
	cat       *catalog.Catalog
	db        *store.DB
	svc       *Service
	lib       int64
	epub      string // A/Book's ebook on disk
	ann, bob  int64
	kobo      int64 // ann's reader token
	bobReader int64
	opened    int
	openErr   error
	onOpen    func() // run as the ebook is opened, when set
	fraction  bool
	ahead     time.Duration // how far the server's clock has been moved on (wait)
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	db := storetest.Open(t)
	e := &env{db: db, fraction: true}
	e.cat = catalog.New(db, e.now)
	root := t.TempDir()
	epub, err := os.ReadFile(filepath.Join("..", "epubpos", "testdata", "pg84.epub"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "A", "Book"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.epub = filepath.Join(root, "A", "Book", "pg84.epub")
	if err := os.WriteFile(e.epub, epub, 0o644); err != nil {
		t.Fatal(err)
	}
	lib, err := e.cat.CreateLibrary(ctx, catalog.Library{Name: "L", Root: root})
	if err != nil {
		t.Fatal(err)
	}
	e.lib = lib.ID
	for _, b := range []catalog.Book{
		{LibraryID: lib.ID, RelPath: "A/Book", Title: "Frankenstein", IsFolder: true, AddedAt: "2026-01-01",
			EbookFile: catalog.EbookReading{Path: "A/Book/pg84.epub", Sig: "s", Size: int64(len(epub))}},
		{LibraryID: lib.ID, RelPath: "A/Plain", Title: "Plain", IsFolder: true, AddedAt: "2026-01-01"},
	} {
		if _, err := e.cat.UpsertBook(ctx, &b); err != nil {
			t.Fatal(err)
		}
	}
	for _, h := range []struct{ book, md5, sig string }{
		{"A/Book", otherDoc, "old"}, {"A/Book", doc, "s"}, {"A/Plain", "plain", "p"},
	} {
		if err := e.cat.RecordEbookHash(ctx, lib.ID, h.book, catalog.Ebook{Path: h.book + "/x.epub"}, h.md5, h.sig); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(q string, args ...any) int64 {
		t.Helper()
		res, err := db.ExecContext(ctx, q, args...)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	user := func(name string) int64 {
		return exec(`INSERT INTO users(username, password_hash, role, created_at, updated_at) VALUES(?, '', 'user', 't', 't')`, name)
	}
	e.ann, e.bob = user("ann"), user("bob")
	if err := e.cat.GrantWholeLibrary(ctx, e.ann, lib.ID); err != nil {
		t.Fatal(err)
	}
	e.kobo = e.readerToken(t, e.ann, "h1", "Kobo")
	e.bobReader = e.readerToken(t, e.bob, "h2", "Boox")
	open := OpenEbook(5 * time.Second)
	e.svc = New(Config{Catalog: e.cat,
		Open: func(ctx context.Context, l catalog.Library, b *catalog.Book) (*Ebook, func(), error) {
			if e.openErr != nil {
				return nil, nil, e.openErr
			}
			if e.onOpen != nil {
				e.onOpen()
			}
			eb, done, err := open(ctx, l, b)
			if err != nil {
				return nil, nil, err
			}
			e.opened++
			if !e.fraction {
				eb.Positions = noFraction{eb.Positions}
			}
			return eb, done, nil
		},
	})
	return e
}

// readerToken adds an e-reader token of user's.
func (e *env) readerToken(t *testing.T, user int64, hash, name string) int64 {
	t.Helper()
	res, err := e.db.ExecContext(t.Context(),
		`INSERT INTO tokens(user_id, token_hash, kind, device_name, created_at) VALUES(?, ?, 'reader', ?, 't')`, user, hash, name)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

// now is the server's clock; wait moves it on.
func (e *env) now() time.Time { return time.Now().Add(e.ahead) }

func (e *env) wait(d time.Duration) { e.ahead += d }

func (e *env) reader(user, token int64) Reader {
	return Reader{Caller: catalog.Caller{ID: user}, TokenID: token, TokenName: "Kobo"}
}

func (e *env) annReader() Reader { return e.reader(e.ann, e.kobo) }

func (e *env) place(t *testing.T) *catalog.ReadingProgress {
	t.Helper()
	p, err := e.cat.GetReadingProgress(t.Context(), e.ann, catalog.Ref{LibraryID: e.lib, Path: "A/Book"})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// row is ann's reader token's row for the book, or nil.
func (e *env) row(t *testing.T) *catalog.KosyncPlace {
	t.Helper()
	p, err := e.cat.GetKosyncPlace(t.Context(), e.kobo, catalog.Ref{LibraryID: e.lib, Path: "A/Book"})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// remake replaces the book's ebook with the same text under another document id
// (a zip entry's time changed, in the first KiB the id samples). No scan reads
// it: the index still has the old file. It returns that id.
func (e *env) remake(t *testing.T) string {
	t.Helper()
	epub, err := os.ReadFile(e.epub)
	if err != nil {
		t.Fatal(err)
	}
	epub[10] ^= 1
	if err := os.WriteFile(e.epub, epub, 0o644); err != nil {
		t.Fatal(err)
	}
	remade, err := epubpos.PartialMD5(bytes.NewReader(epub), int64(len(epub)))
	if err != nil {
		t.Fatal(err)
	}
	return remade
}

func (e *env) webSave(t *testing.T, cfi string, pct float64, base int64) {
	t.Helper()
	if _, _, err := e.cat.SaveReadingProgress(t.Context(), e.ann, catalog.ReadingSave{
		Ref: catalog.Ref{LibraryID: e.lib, Path: "A/Book"}, CFI: cfi, Progression: pct, DeviceID: "audiosilo-web-reader",
		DeviceName: "Firefox", UpdatedAt: e.now().UTC().Format(time.RFC3339Nano), BaseVersion: &base}); err != nil {
		t.Fatal(err)
	}
}

// phoneSave saves cfiParis for ann from her phone, dated at by the phone's clock,
// on version base, and fails unless the place is then the phone's.
func (e *env) phoneSave(t *testing.T, at time.Time, pct float64, base int64) {
	t.Helper()
	kept, _, err := e.cat.SaveReadingProgress(t.Context(), e.ann, catalog.ReadingSave{
		Ref: catalog.Ref{LibraryID: e.lib, Path: "A/Book"}, CFI: cfiParis, Progression: pct, DeviceID: "phone",
		UpdatedAt: at.UTC().Format(time.RFC3339Nano), BaseVersion: &base})
	if err != nil || kept.DeviceID != "phone" || kept.Progression != pct {
		t.Fatalf("the phone's save: %+v %v", kept, err)
	}
}

func (e *env) push(t *testing.T, who Reader, document, progress string, pct float64) bool {
	t.Helper()
	stored, err := e.svc.Push(t.Context(), who, Push{Document: document, Progress: progress, Percentage: pct,
		Device: "Kobo Clara", DeviceID: "KOBO1"})
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

func (e *env) pull(t *testing.T, who Reader, document string) *Place {
	t.Helper()
	p, err := e.svc.Pull(t.Context(), who, document)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// A push converts KOReader's XPointer and stores it (its device, its token's
// name, source koreader); a pull echoes KOReader's own XPointer and device; a
// place another device saved converts from its CFI.
func TestPushPull(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if p := e.pull(t, e.annReader(), doc); p != nil {
		t.Fatalf("a pull with no place = %+v, want none", p)
	}
	if !e.push(t, e.annReader(), doc, xParis, 0.5172) {
		t.Fatal("the first push was not stored")
	}
	r := e.place(t)
	if r.CFI != cfiParis || r.Progression != 0.5172 || r.DeviceID != "koreader:KOBO1" || r.DeviceName != "Kobo" || r.Source != "koreader" {
		t.Fatalf("stored %+v", r)
	}
	// The echo: KOReader's own string and device, so it says the place is its own.
	p := e.pull(t, e.annReader(), doc)
	if p == nil || p.Progress != xParis || p.Device != "Kobo Clara" || p.DeviceID != "KOBO1" || p.Percentage != 0.5172 ||
		p.Document != doc || p.Timestamp == 0 {
		t.Fatalf("echo = %+v", p)
	}
	opened := e.opened
	// The web reader moves on: the pull converts its CFI, named by its device.
	e.webSave(t, cfiEvils, 0.4, r.Version)
	p = e.pull(t, e.annReader(), doc)
	if p == nil || p.Progress != xEvils || p.Device != "Firefox" || p.DeviceID != "audiosilo-web-reader" || p.Percentage != 0.4 {
		t.Fatalf("pull of the reader's place = %+v", p)
	}
	if e.opened != opened+1 {
		t.Fatalf("opened the ebook %d times for one conversion", e.opened-opened)
	}
}

// A place saved over KOReader's push by a device whose clock is slow
// (server#746) is answered as later than that push, not at that device's time:
// KOReader would take it for older than its own last page turn, stay where it
// is, and replace it with its next push. One dated later keeps its own time.
func TestPullTimeIsAfterTheReplacedPush(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if !e.push(t, e.annReader(), doc, xEvils, 0.4) {
		t.Fatal("setup push not stored")
	}
	pushed := unixOf(e.row(t).UpdatedAt)
	slow := e.now().Add(-10 * time.Minute)
	e.phoneSave(t, slow, 0.52, 1)
	for range 2 { // seen or not
		if p := e.pull(t, e.annReader(), doc); p == nil || p.Progress != xParis || p.Timestamp != pushed+1 {
			t.Fatalf("pull = %+v, want %s just after the push at %d", p, xParis, pushed)
		}
	}
	ahead := e.now().Add(2 * time.Minute)
	if !e.push(t, e.annReader(), doc, xEvils, 0.4) {
		t.Fatal("the push after the pull was not stored")
	}
	e.phoneSave(t, ahead, 0.53, 3)
	if p := e.pull(t, e.annReader(), doc); p == nil || p.Timestamp != ahead.Unix() {
		t.Fatalf("a place dated later: %+v, want %d", p, ahead.Unix())
	}
}

// KOReader awake on its page while the phone reads on from there: going to sleep,
// KOReader pushes that page again, which is refused, then pulls as it wakes. The
// answer must still be later than KOReader's last page turn, whatever the phone's
// clock says, or KOReader stays where it is and its next push replaces the
// phone's place, which the pull marked as seen. Having gone there, it may turn
// back on purpose.
func TestPullAfterARefusedOldPage(t *testing.T) {
	t.Parallel()
	for _, skew := range []time.Duration{0, -3 * time.Minute, -10 * time.Minute} {
		t.Run(skew.String(), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			turned := e.now().Unix() // KOReader's last page turn
			e.wait(14 * time.Second)
			if !e.push(t, e.annReader(), doc, xEvils, 0.4) {
				t.Fatal("setup push not stored")
			}
			e.wait(14 * time.Second)
			saved := e.now().Add(skew)
			e.phoneSave(t, saved, 0.52, 1)
			for range 2 { // asleep twice, the first wake offline
				e.wait(25 * time.Second)
				if e.push(t, e.annReader(), doc, xEvils, 0.4) {
					t.Fatal("KOReader's old page replaced the phone's place")
				}
			}
			e.wait(4 * time.Second)
			p := e.pull(t, e.annReader(), doc)
			if p == nil || p.Progress != xParis || p.DeviceID != "phone" {
				t.Fatalf("pull = %+v, want the phone's place %s", p, xParis)
			}
			if p.Timestamp <= turned {
				t.Fatalf("the place is dated %d, KOReader turned its page at %d: it would not go there", p.Timestamp, turned)
			}
			if skew == 0 && p.Timestamp != saved.Unix() {
				t.Fatalf("the place is dated %d, want its own time %d", p.Timestamp, saved.Unix())
			}
			if r := e.place(t); r.DeviceID != "phone" || r.Version != 2 {
				t.Fatalf("after the wake: %+v", r)
			}
			e.wait(time.Minute)
			if !e.push(t, e.annReader(), doc, xBefore, 0.2) {
				t.Fatal("turning back from the place it was shown was not stored")
			}
			if p := e.pull(t, e.annReader(), doc); p == nil || p.Progress != xBefore || p.Device != "Kobo Clara" || p.DeviceID != "KOBO1" {
				t.Fatalf("KOReader's own place = %+v", p)
			}
		})
	}
}

// A page KOReader turned to after the phone's place keeps it there, as with a
// right clock: a refused push does not move the time answered on to itself.
func TestPullTimeNotAfterARefusedPush(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if !e.push(t, e.annReader(), doc, xEvils, 0.4) {
		t.Fatal("setup push not stored")
	}
	pushed := unixOf(e.row(t).UpdatedAt)
	e.phoneSave(t, e.now().Add(-10*time.Minute), 0.52, 1)
	e.wait(time.Minute)
	if e.push(t, e.annReader(), doc, xEarlier, 0.41) {
		t.Fatal("a page behind the phone's unseen place was stored")
	}
	if p := e.pull(t, e.annReader(), doc); p == nil || p.Progress != xParis || p.Timestamp != pushed+1 {
		t.Fatalf("pull = %+v, want just after the kept push at %d, before the page turned since", p, pushed)
	}
}

// The push a place is dated after is one of the same token and the same copy:
// another reader's, another copy's, and another person's count for nothing, and a
// push they had refused leaves the first one's row as it was.
func TestPullTimeIsPerToken(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	second := e.reader(e.ann, e.readerToken(t, e.ann, "h3", "Boox"))
	bob := Reader{Caller: catalog.Caller{ID: e.bob, Admin: true}, TokenID: e.bobReader, TokenName: "Boox"}
	if !e.push(t, e.annReader(), doc, xEvils, 0.4) {
		t.Fatal("setup push not stored")
	}
	pushed, slow := unixOf(e.row(t).UpdatedAt), e.now().Add(-10*time.Minute)
	e.phoneSave(t, slow, 0.52, 1)
	e.wait(time.Minute)
	if e.push(t, second, doc, xEvils, 0.4) || e.push(t, e.annReader(), otherDoc, xEvils, 0.4) {
		t.Fatal("a push behind the phone's unseen place was stored")
	}
	if p := e.pull(t, second, doc); p == nil || p.Timestamp != slow.Unix() {
		t.Fatalf("the second token pulled %+v, want the place's own time %d", p, slow.Unix())
	}
	if !e.push(t, bob, doc, xBefore, 0.2) {
		t.Fatal("bob's own first push was not stored")
	}
	if p := e.pull(t, bob, doc); p == nil || p.Progress != xBefore || p.DeviceID != "KOBO1" {
		t.Fatalf("bob pulled %+v, want his own place", p)
	}
	if row := e.row(t); row == nil || row.Document != doc || row.WroteVersion != 1 || row.Progress != xEvils {
		t.Fatalf("the first token's row: %+v, want its kept push", row)
	}
	if p := e.pull(t, e.annReader(), doc); p == nil || p.Progress != xParis || p.Timestamp != pushed+1 {
		t.Fatalf("the first token pulled %+v, want just after its push at %d", p, pushed)
	}
}

// A kept push of the old copy does not date the place a current copy pulls.
func TestPullTimeIsPerCopy(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if !e.push(t, e.annReader(), otherDoc, xEvils, 0.4) {
		t.Fatal("setup: the old copy's push was not stored")
	}
	slow := e.now().Add(-10 * time.Minute)
	e.phoneSave(t, slow, 0.52, 1)
	if e.push(t, e.annReader(), doc, xEvils, 0.4) {
		t.Fatal("the current copy replaced a place it never saw")
	}
	if p := e.pull(t, e.annReader(), doc); p == nil || p.Timestamp != slow.Unix() {
		t.Fatalf("the current copy pulled %+v, want the place's own time %d", p, slow.Unix())
	}
}

// server#748: a copy of the ebook made again since (KOReader still holds the
// old file, so its document is superseded) is never given a position worked out
// in the file the book has now, not even the chapter's start: the old file may
// not have it, and KOReader would open at page 1. The current copy gets the
// exact place, an unknown one nothing.
func TestPullSupersededCopy(t *testing.T) {
	t.Parallel()
	for _, cfi := range []string{cfiEvils, cfiSpine, cfiNowher} { // exact, a chapter's start, a fraction
		e := newEnv(t)
		e.webSave(t, cfi, 0.5, 0)
		if p := e.pull(t, e.annReader(), otherDoc); p != nil {
			t.Fatalf("%s: a superseded copy pulled %+v, want none", cfi, p)
		}
		if row := e.row(t); row != nil {
			t.Fatalf("%s: the superseded copy is said to have seen the place: %+v", cfi, row)
		}
		if p := e.pull(t, e.annReader(), "unknown"); p != nil {
			t.Fatalf("%s: an unknown document pulled %+v", cfi, p)
		}
		if p := e.pull(t, e.annReader(), doc); p == nil {
			t.Fatalf("%s: the current copy pulled nothing", cfi)
		}
	}
	// Its own push, while it is the place, still comes back: that copy's words.
	e := newEnv(t)
	if !e.push(t, e.annReader(), otherDoc, xEvils, 0.4) {
		t.Fatal("the superseded copy's first push was not stored")
	}
	if p := e.pull(t, e.annReader(), otherDoc); p == nil || p.Progress != xEvils || p.DeviceID != "KOBO1" {
		t.Fatalf("the superseded copy's own place = %+v", p)
	}
}

// server#748: a superseded copy's push (its XPointer is often its chapter's
// start in the file the book has now) never takes back a place further on in
// that chapter, whatever its percentage, KOReader's count of its own pages.
func TestPushSupersededCopy(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.webSave(t, cfiEvils, 0.4, 0) // mid-chapter 16
	e.pull(t, e.annReader(), otherDoc)
	if e.push(t, e.annReader(), otherDoc, xEvilsTop, 0.42) {
		t.Fatal("the old copy's push was stored as the chapter's start, over a place further on in it")
	}
	if r := e.place(t); r.CFI != cfiEvils || r.Version != 1 {
		t.Fatalf("after the old copy's push in the chapter: %+v", r)
	}
	// Refused: an earlier chapter, by the conflict rule (it saw nothing).
	if e.push(t, e.annReader(), otherDoc, xBefore, 0.2) {
		t.Fatal("the old copy's push in an earlier chapter was stored")
	}
	// Allowed: it read on into a later one.
	if !e.push(t, e.annReader(), otherDoc, xSpineOf, 0.5) {
		t.Fatal("the old copy's push in a later chapter was not stored")
	}
	if r := e.place(t); r.CFI != cfiSpineX || r.DeviceID != "koreader:KOBO1" {
		t.Fatalf("after the push in a later chapter: %+v", r)
	}
	// ... and its own place it may move back.
	if !e.push(t, e.annReader(), otherDoc, xEvilsTop, 0.41) {
		t.Fatal("the old copy going back from its own place was not stored")
	}
	// ... within a chapter too: no finer place of another device's is lost.
	if !e.push(t, e.annReader(), otherDoc, xEvils, 0.43) || !e.push(t, e.annReader(), otherDoc, xEarlier, 0.42) {
		t.Fatal("the old copy going back within its own chapter was not stored")
	}
}

// What a token saw, it saw in one copy: the place pulled into the current copy
// was never shown in the old one beside it, so the old one's push diverges and
// the further place stays; the current copy's own, after its pull, goes back
// on purpose, within the chapter too, the old one's refused push in between
// taking nothing it saw. A current copy that has not pulled the place can't take
// it back within its chapter either.
func TestPushSeenPerCopy(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.webSave(t, cfiEvils, 0.4, 0)
	if e.push(t, e.annReader(), doc, xEarlier, 0.42) {
		t.Fatal("the current copy took back, within its chapter, a place it never saw")
	}
	if p := e.pull(t, e.annReader(), doc); p == nil || p.Progress != xEvils {
		t.Fatalf("setup: pull = %+v", p)
	}
	if e.push(t, e.annReader(), otherDoc, xBefore, 0.2) {
		t.Fatal("the old copy's push took the place for seen")
	}
	if r := e.place(t); r.CFI != cfiEvils {
		t.Fatalf("after the old copy's push: %+v", r)
	}
	if row := e.row(t); row == nil || row.Document != doc || row.SeenVersion != 1 {
		t.Fatalf("the current copy's row after the old one's refused push: %+v", row)
	}
	if !e.push(t, e.annReader(), doc, xEarlier, 0.38) {
		t.Fatal("the current copy going back within the chapter it saw was not stored")
	}
}

// The ebook made again under a KOReader that had pulled the place: its copy is
// superseded from then on (by the file itself, before any scan), so its pushes
// in the chapter keep the reader's finer place, while going back a chapter, on
// the place it saw, still applies. Until a pull answers it nothing: KOReader with
// no place of its own for the book (another device on the token, a wiped
// sidecar) then opens page 1 and pushes it, so the copy has seen nothing, the
// further place stays, and it goes on from there once it has read past it.
func TestPushAfterARemake(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T) *env {
		e := newEnv(t)
		e.webSave(t, cfiEvils, 0.4, 0)
		if p := e.pull(t, e.annReader(), doc); p == nil {
			t.Fatal("setup: the pull gave nothing")
		}
		e.remake(t)
		return e
	}
	e := setup(t)
	if e.push(t, e.annReader(), doc, xEvilsTop, 0.42) {
		t.Fatal("the superseded copy took the place back to the chapter's start")
	}
	if !e.push(t, e.annReader(), doc, xBefore, 0.2) {
		t.Fatal("going back a chapter from the place it saw was not stored")
	}

	e = setup(t)
	if p := e.pull(t, e.annReader(), doc); p != nil {
		t.Fatalf("a pull into the copy just superseded = %+v, want none", p)
	}
	if e.push(t, e.annReader(), doc, xBefore, 0.001) {
		t.Fatal("the first pages pushed after \"no progress\" were stored over the place")
	}
	if r := e.place(t); r.CFI != cfiEvils || r.Version != 1 {
		t.Fatalf("after the first pages: %+v", r)
	}
	if !e.push(t, e.annReader(), doc, xSpineOf, 0.5) || !e.push(t, e.annReader(), doc, xBefore, 0.2) {
		t.Fatal("reading on past the place, then back from its own, was not stored")
	}
}

// A superseded copy's pull answering nothing forgets only what it had seen when
// the pull read the place: a push of its own stored while the ebook opened is
// its place, and it may go back from there.
func TestPushDuringASupersededPull(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.webSave(t, cfiEvils, 0.4, 0)
	if p := e.pull(t, e.annReader(), doc); p == nil {
		t.Fatal("setup: the pull gave nothing")
	}
	e.remake(t)
	e.onOpen = func() {
		e.onOpen = nil // the push opens the ebook too
		if !e.push(t, e.annReader(), doc, xSpineOf, 0.5) {
			t.Error("the push during the pull was not stored")
		}
	}
	if p := e.pull(t, e.annReader(), doc); p != nil {
		t.Fatalf("the superseded copy pulled %+v, want none", p)
	}
	if row := e.row(t); row == nil || row.SeenVersion != 2 || row.WroteVersion != 2 {
		t.Fatalf("after the push during the pull: %+v, want version 2 seen", row)
	}
	if !e.push(t, e.annReader(), doc, xBefore, 0.2) {
		t.Fatal("going back from its own place was not stored")
	}
}

// The copy of the remade ebook, downloaded again by the same token, pulls the
// place the old copy had already seen: it has now seen it too, so going back
// within the chapter applies.
func TestPullInTheRemadeCopy(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.webSave(t, cfiEvils, 0.4, 0)
	if p := e.pull(t, e.annReader(), doc); p == nil {
		t.Fatal("setup: the pull gave nothing")
	}
	remade := e.remake(t)
	if err := e.cat.RecordEbookHash(t.Context(), e.lib, "A/Book", catalog.Ebook{Path: "A/Book/pg84.epub"}, remade, "s"); err != nil {
		t.Fatal(err)
	}
	if p := e.pull(t, e.annReader(), remade); p == nil || p.Progress != xEvils {
		t.Fatalf("the new copy pulled %+v", p)
	}
	if row := e.row(t); row == nil || row.Document != remade || row.SeenVersion != 1 {
		t.Fatalf("after the new copy's pull: %+v", row)
	}
	if !e.push(t, e.annReader(), remade, xEarlier, 0.38) {
		t.Fatal("the new copy going back within the chapter it saw was not stored")
	}
}

// The pull's fallbacks: the exact place, else the start of its spine item,
// else the text at its fraction, else nothing; never a CFI or an unresolved
// string.
func TestPullFallbacks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		cfi      string
		pct      float64
		fraction bool
		want     string
	}{
		{"exact", cfiEvils, 0.4, true, xEvils},
		{"its spine item's start", cfiSpine, 0.7, true, xSpine},
		{"the text at its fraction", cfiNowher, 0.5, true, xHalf},
		{"nothing", cfiNowher, 0.5, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.fraction = tc.fraction
			e.webSave(t, tc.cfi, tc.pct, 0)
			p := e.pull(t, e.annReader(), doc)
			switch {
			case tc.want == "" && p != nil:
				t.Fatalf("pull = %+v, want none", p)
			case tc.want != "" && (p == nil || p.Progress != tc.want || p.Percentage != tc.pct):
				t.Fatalf("pull = %+v, want %s", p, tc.want)
			}
		})
	}
	// An ebook that can't be opened: nothing (never the bare percentage).
	e := newEnv(t)
	e.webSave(t, cfiEvils, 0.4, 0)
	e.openErr = errors.New("share gone")
	if p := e.pull(t, e.annReader(), doc); p != nil {
		t.Fatalf("pull with the ebook unreadable = %+v, want none", p)
	}
}

// A push's XPointer that resolves only to its spine item stores that item's
// start; one from another file (KOReader's wrong-hash bug) stores nothing,
// and neither the token's row nor a later pull gives it back as the place.
func TestPushFallbacks(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if !e.push(t, e.annReader(), doc, xSpineOf, 0.3) {
		t.Fatal("a push resolving to its spine item was not stored")
	}
	if r := e.place(t); r.CFI != cfiSpineX {
		t.Fatalf("stored %+v, want the spine item's start", r)
	}
	if e.push(t, e.annReader(), doc, xForeign, 0.9) {
		t.Fatal("a push from another file was stored")
	}
	if r := e.place(t); r.CFI != cfiSpineX || r.Progression != 0.3 {
		t.Fatalf("after the foreign push %+v", r)
	}
	// The pull still echoes KOReader's own place, as its own (KOReader then stays
	// where it is), never the foreign XPointer.
	if p := e.pull(t, e.annReader(), doc); p == nil || p.Progress != xSpineOf || p.Percentage != 0.3 ||
		p.Device != "Kobo Clara" || p.DeviceID != "KOBO1" || p.Timestamp != unixOf(e.place(t).UpdatedAt) {
		t.Fatalf("after a push that was never the place, the pull = %+v", p)
	}
	// An ebook that can't be opened: the push stores nothing, still 200.
	e.openErr = errors.New("share gone")
	if e.push(t, e.annReader(), doc, xParis, 0.5) {
		t.Fatal("a push with the ebook unreadable was stored")
	}
}

// The conflict rule through the token's base: a first push diverges from the
// reader's place (the further kept), a push after a pull is last-write-wins,
// and an offline push behind a newer reader save keeps the reader's place.
func TestPushBase(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.webSave(t, cfiParis, 0.5172, 0)
	if e.push(t, e.annReader(), doc, xEvils, 0.4) {
		t.Fatal("a first push behind the reader's place was stored")
	}
	if r := e.place(t); r.CFI != cfiParis {
		t.Fatalf("after the diverged push %+v", r)
	}
	// Pulled: the token has seen the place, so going back is on purpose.
	if p := e.pull(t, e.annReader(), doc); p == nil || p.Progress != xParis {
		t.Fatalf("pull = %+v", p)
	}
	if !e.push(t, e.annReader(), doc, xEvils, 0.4) {
		t.Fatal("a push after a pull was not stored")
	}
	r := e.place(t)
	if r.CFI != cfiEvils {
		t.Fatalf("after the push %+v", r)
	}
	// The web reader saves further; KOReader (not pulled) pushes behind it.
	e.webSave(t, cfiParis, 0.6, r.Version)
	if e.push(t, e.annReader(), doc, xEvils, 0.41) {
		t.Fatal("an offline push behind a newer reader save was stored")
	}
	if r := e.place(t); r.CFI != cfiParis || r.Progression != 0.6 {
		t.Fatalf("after the offline push %+v", r)
	}
}

// Security-critical: a document outside the caller's scope is unknown to them
// (a push stores nothing, a pull says nothing), as is a book with no ebook and
// a document no book has; an admin reaches every library.
func TestScope(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.webSave(t, cfiParis, 0.5, 0) // ann's place
	bob := e.reader(e.bob, e.bobReader)
	if e.push(t, bob, doc, xParis, 0.5) {
		t.Fatal("bob's push into a library he can't reach was stored")
	}
	if p := e.pull(t, bob, doc); p != nil {
		t.Fatalf("bob's pull = %+v, want none", p)
	}
	var rows int
	if err := e.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM kosync_places WHERE token_id = ?`, e.bobReader).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("bob's rows = %d %v, want none", rows, err)
	}
	if e.push(t, e.annReader(), "unknown", xParis, 0.5) || e.pull(t, e.annReader(), "unknown") != nil {
		t.Fatal("an unknown document did something")
	}
	if e.push(t, e.annReader(), "plain", xParis, 0.5) || e.pull(t, e.annReader(), "plain") != nil {
		t.Fatal("a book with no ebook did something")
	}
	admin := Reader{Caller: catalog.Caller{ID: e.bob, Admin: true}, TokenID: e.bobReader, TokenName: "Boox"}
	if !e.push(t, admin, doc, xParis, 0.7) {
		t.Fatal("an admin's push was not stored")
	}
}

// An ebook opened before its share stopped answering: each read after the
// open gives up at the timeout rather than holding the request. Not parallel:
// metadata.HoldReadsForTests swaps the mount lookup.
func TestBoundedReads(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "book.epub")
	if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	r := boundedReads{ctx: t.Context(), path: path, wait: 100 * time.Millisecond, f: f}
	p := make([]byte, 4)
	if n, err := r.ReadAt(p, 3); err != nil || string(p[:n]) != "3456" {
		t.Fatalf("ReadAt on a share that answers = %q, %v", p[:n], err)
	}
	release := metadata.HoldReadsForTests(dir)
	defer release()
	p = []byte("xxxx")
	start := time.Now()
	n, err := r.ReadAt(p, 0)
	if !errors.Is(err, metadata.ErrNotAnswered) || n != 0 || string(p) != "xxxx" {
		t.Errorf("ReadAt on a share that stopped answering = %d, %v, %q; want 0, ErrNotAnswered, p untouched", n, err, p)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("ReadAt held %v past its timeout", d)
	}
	release()
	time.Sleep(10 * time.Millisecond) // the held read returns into its own buffer
	if string(p) != "xxxx" {
		t.Errorf("a read answering late wrote %q into the caller's buffer", p)
	}
}
