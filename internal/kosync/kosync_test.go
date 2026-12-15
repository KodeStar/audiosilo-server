package kosync

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/epubpos"
	"github.com/kodestar/audiosilo-server/internal/store"
	"github.com/kodestar/audiosilo-server/internal/store/storetest"
)

// The spike's KOReader places in Frankenstein (pg84) and their CFIs
// (.release/v2.8.0/koreader-spike/RESULTS.md), the fake converter's table:
// these tests need no EPUB (internal/epubpos's own tests hold the real
// conversions).
const (
	doc       = "ae2666c78baed5346c8084413e9ce345" // pg84's partial MD5
	otherDoc  = "15dd3107f199ca36c96cde18893e6073" // pg11's
	xParis    = "/body/DocFragment[21]/body/div/p[12]/text().650"
	cfiParis  = "epubcfi(/6/42!/4/2/26/1:650)"
	xEvils    = "/body/DocFragment[16]/body/div/p[6]/text().200"
	cfiEvils  = "epubcfi(/6/32!/4/2/14/1:200)"
	xHalf     = "/body/DocFragment[21]/body/div/p[8]/text().39" // XPointerAt(0.5)
	xSpine    = "/body/DocFragment[30]/body/div.0"              // a spine item's start
	cfiSpine  = "epubcfi(/6/60!/4/2/999/1:0)"                   // resolves only to its spine item
	cfiNowher = "epubcfi(/6/999!/4/2/1:0)"                      // outside the spine
	xForeign  = "/body/DocFragment[99]/body/p[1]/text().5"      // from another file
	xSpineOf  = "/body/DocFragment[18]/body/section/p[999]/text().0"
	cfiSpineX = "epubcfi(/6/36!/4)" // the spine start SpineStartCFI gives xSpineOf
)

// fakePositions is the spike's table as a converter.
type fakePositions struct{ fraction bool }

func (fakePositions) ToCFI(x string) (string, error) {
	switch x {
	case xParis:
		return cfiParis, nil
	case xEvils:
		return cfiEvils, nil
	}
	return "", epubpos.ErrUnresolved
}

func (fakePositions) SpineStartCFI(x string) (string, error) {
	if x == xSpineOf {
		return cfiSpineX, nil
	}
	return "", epubpos.ErrUnresolved
}

func (fakePositions) ToXPointer(cfi string) (string, error) {
	switch cfi {
	case cfiParis:
		return xParis, nil
	case cfiEvils:
		return xEvils, nil
	}
	return "", epubpos.ErrUnresolved
}

func (fakePositions) SpineStartXPointer(cfi string) (string, error) {
	if cfi == cfiSpine {
		return xSpine, nil
	}
	return "", epubpos.ErrUnresolved
}

func (f fakePositions) XPointerAt(fraction float64) (string, error) {
	if f.fraction && fraction == 0.5 {
		return xHalf, nil
	}
	return "", epubpos.ErrUnresolved
}

// env is a catalog with one library holding "A/Book" (an ebook) and "A/Plain"
// (none), ann granted the library, bob granted nothing, and a service whose
// document ids are hashes (doc and otherDoc both mean A/Book; "unknown" none).
type env struct {
	cat       *catalog.Catalog
	db        *store.DB
	svc       *Service
	lib       int64
	ann, bob  int64
	kobo      int64 // ann's reader token
	bobReader int64
	opened    int
	openErr   error
	fraction  bool
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	db := storetest.Open(t)
	e := &env{db: db, cat: catalog.New(db, time.Now), fraction: true}
	lib, err := e.cat.CreateLibrary(ctx, catalog.Library{Name: "L", Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	e.lib = lib.ID
	for _, b := range []catalog.Book{
		{LibraryID: lib.ID, RelPath: "A/Book", Title: "Frankenstein", IsFolder: true, AddedAt: "2026-01-01",
			EbookFile: catalog.EbookReading{Path: "A/Book/pg84.epub", Sig: "s", Size: 10}},
		{LibraryID: lib.ID, RelPath: "A/Plain", Title: "Plain", IsFolder: true, AddedAt: "2026-01-01"},
	} {
		if _, err := e.cat.UpsertBook(ctx, &b); err != nil {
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
	e.kobo = exec(`INSERT INTO tokens(user_id, token_hash, kind, device_name, created_at) VALUES(?, 'h1', 'reader', 'Kobo', 't')`, e.ann)
	e.bobReader = exec(`INSERT INTO tokens(user_id, token_hash, kind, device_name, created_at) VALUES(?, 'h2', 'reader', 'Boox', 't')`, e.bob)
	e.svc = New(Config{Catalog: e.cat,
		Books: func(_ context.Context, md5 string) ([]catalog.EbookHashMatch, error) {
			switch md5 {
			case doc:
				return []catalog.EbookHashMatch{{LibraryID: lib.ID, BookPath: "A/Book", Current: true, LastSeen: "2026-12-01"}}, nil
			case otherDoc:
				return []catalog.EbookHashMatch{{LibraryID: lib.ID, BookPath: "A/Book", LastSeen: "2026-11-01"}}, nil
			case "plain":
				return []catalog.EbookHashMatch{{LibraryID: lib.ID, BookPath: "A/Plain", Current: true}}, nil
			}
			return nil, nil
		},
		Open: func(_ context.Context, _ catalog.Library, b *catalog.Book) (Positions, func(), error) {
			if e.openErr != nil {
				return nil, nil, e.openErr
			}
			if b.RelPath != "A/Book" {
				return nil, nil, errors.New("not that book")
			}
			e.opened++
			return fakePositions{fraction: e.fraction}, func() {}, nil
		},
	})
	return e
}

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

func (e *env) webSave(t *testing.T, cfi string, pct float64, base int64) {
	t.Helper()
	if _, _, err := e.cat.SaveReadingProgress(t.Context(), e.ann, catalog.ReadingSave{
		Ref: catalog.Ref{LibraryID: e.lib, Path: "A/Book"}, CFI: cfi, Progression: pct, DeviceID: "audiosilo-web-reader",
		DeviceName: "Firefox", UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano), BaseVersion: &base}); err != nil {
		t.Fatal(err)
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
	// A superseded hash of the same book (KOReader's older copy) reaches it too.
	if p := e.pull(t, e.annReader(), otherDoc); p == nil || p.Progress != xEvils || p.Document != otherDoc {
		t.Fatalf("pull by an old hash = %+v", p)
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
	// The pull answers the stored place, not the foreign XPointer: the row's
	// push stored no version.
	if p := e.pull(t, e.annReader(), doc); p != nil && p.Progress == xForeign {
		t.Fatalf("pull echoed an XPointer that was never the place: %+v", p)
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
