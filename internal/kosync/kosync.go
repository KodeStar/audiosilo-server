// Package kosync moves a KOReader device's reading place in and out of the
// reading_progress row the AudioSilo reader keeps (v2.8.0 B1, server#234): a
// push converts KOReader's XPointer to an EPUB CFI and saves it through Sync
// v2's conflict rule (catalog.SaveKosyncPush), a pull answers the row as an
// XPointer KOReader can land on. The listening progress is never read or
// written. The api's handlers_kosync.go is its transport; the positions are
// internal/epubpos's, the document ids catalog's (BooksByEbookHash).
package kosync

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/epubpos"
	"github.com/kodestar/audiosilo-server/internal/library"
	"github.com/kodestar/audiosilo-server/internal/metadata"
)

// Positions converts places in one opened ebook (an *epubpos.Book).
type Positions interface {
	ToCFI(xpointer string) (string, error)
	SpineStartCFI(xpointer string) (string, error)
	ToXPointer(cfi string) (string, error)
	SpineStartXPointer(cfi string) (string, error)
	XPointerAt(fraction float64) (string, error)
}

// Ebook is a book's ebook opened for conversions: Positions converts places in
// it, and Document is the KOReader document id of the very file opened
// (epubpos.PartialMD5), so a place is never taken for one in another copy.
type Ebook struct {
	Positions
	Document string
}

// Opener opens book's effective ebook (a real one or the narration EPUB, as
// ctx's gate sees it) for conversions; done releases it.
type Opener func(ctx context.Context, lib catalog.Library, book *catalog.Book) (ebook *Ebook, done func(), err error)

// OpenEbook is the Opener the server uses: the ebook opened as the reader's
// route opens it (library.OpenBookEbookBounded), read by epubpos, the open and
// each of its reads a metadata.Bounded call (ctx, at most timeout each): on a
// share that stopped answering, a conversion is given up on rather than held.
func OpenEbook(timeout time.Duration) Opener {
	return func(ctx context.Context, lib catalog.Library, book *catalog.Book) (*Ebook, func(), error) {
		f, info, err := library.OpenBookEbookBounded(ctx, lib, book, timeout)
		if err != nil {
			return nil, nil, err
		}
		r := boundedReads{ctx: ctx, path: filepath.Join(lib.Root, filepath.FromSlash(book.Ebook.Path)), wait: timeout, f: f}
		document, err := epubpos.PartialMD5(r, info.Size())
		if err != nil {
			_ = f.Close()
			return nil, nil, err
		}
		b, err := epubpos.Open(r, info.Size())
		if err != nil {
			_ = f.Close()
			return nil, nil, err
		}
		return &Ebook{Positions: b, Document: document}, func() { _ = f.Close() }, nil
	}
}

// boundedReads is an opened ebook whose every read is a metadata.Bounded call
// on its path's mount (ctx, at most wait). A read given up on reads into a
// buffer of its own, so one returning late writes nothing epubpos holds.
type boundedReads struct {
	ctx  context.Context
	path string
	wait time.Duration
	f    *os.File
}

func (r boundedReads) ReadAt(p []byte, off int64) (int, error) {
	buf := make([]byte, len(p))
	n, err := metadata.Bounded(r.ctx, r.path, r.wait, func() (int, error) { return r.f.ReadAt(buf, off) }, nil)
	copy(p, buf[:n]) // n is 0 for a read given up on
	return n, err
}

// Config is what a Service reads.
type Config struct {
	Catalog *catalog.Catalog
	// Open opens a book's ebook for conversions.
	Open Opener
}

// Service answers the kosync routes' pushes and pulls.
type Service struct {
	cat  *catalog.Catalog
	open Opener
}

// New returns a Service over cfg.
func New(cfg Config) *Service {
	return &Service{cat: cfg.Catalog, open: cfg.Open}
}

// Reader is who a request acts for: the token's owner as the catalog scopes
// them (a kid's own grants, a household member's rule), the reader token and
// its label.
type Reader struct {
	Caller    catalog.Caller
	TokenID   int64
	TokenName string
}

// Push is KOReader's PUT /syncs/progress body, checked by the transport.
type Push struct {
	Document   string
	Progress   string
	Percentage float64
	Device     string
	DeviceID   string
}

// Place is a pull's answer: KOReader's GET /syncs/progress body.
type Place struct {
	Document   string  `json:"document"`
	Progress   string  `json:"progress"`
	Percentage float64 `json:"percentage"`
	Device     string  `json:"device"`
	DeviceID   string  `json:"device_id"`
	Timestamp  int64   `json:"timestamp"`
}

// DefaultDevice is a pulled place's device name when its row names none.
const DefaultDevice = "AudioSilo"

// book is the book a document id names for who, opened from the index: nil
// when no book in who's scope has it (the document is unknown to them). who's
// scopes are read first, whether or not any book has the id, so a document in
// a library outside them costs what one no book has does.
func (s *Service) book(ctx context.Context, who Reader, document string) (*catalog.Library, *catalog.Book, error) {
	scopes, err := s.cat.CallerScopes(ctx, who.Caller)
	if err != nil {
		return nil, nil, err
	}
	matches, err := s.cat.BooksByEbookHash(ctx, document)
	if err != nil || len(matches) == 0 {
		return nil, nil, err
	}
	m, err := s.cat.PickKosyncBook(ctx, who.Caller.ID, scopes, matches)
	if err != nil || m == nil {
		return nil, nil, err
	}
	lib, err := s.cat.GetLibrary(ctx, m.LibraryID)
	if errors.Is(err, catalog.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	b, err := s.cat.GetBookByPath(ctx, m.LibraryID, m.BookPath)
	if errors.Is(err, catalog.ErrNotFound) || (err == nil && b.Ebook == nil) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return lib, b, nil
}

// ebook opens book's ebook for conversions, or nil (with a no-op done) when it
// can't be read: a place then converts to nothing, never an error.
func (s *Service) ebook(ctx context.Context, lib *catalog.Library, b *catalog.Book) (*Ebook, func()) {
	eb, done, err := s.open(ctx, *lib, b)
	if err != nil || eb == nil {
		return nil, func() {}
	}
	return eb, done
}

// Push stores KOReader's push for who and reports whether the place was
// stored. An unknown document, or one outside who's scope, stores nothing. The
// XPointer converts to its exact CFI, else the start of its spine item, else to
// nothing (reading_progress untouched); the token's row keeps the push when it
// was stored (catalog.SaveKosyncPush). A push from a superseded copy (its document is
// not the file the book has now) converts the same way, its place in the
// chapter not to be relied on, so it is saved as such (KosyncPush.Superseded).
func (s *Service) Push(ctx context.Context, who Reader, in Push) (bool, error) {
	lib, b, err := s.book(ctx, who, in.Document)
	if err != nil || b == nil {
		return false, err
	}
	cfi, superseded := "", false
	if eb, done := s.ebook(ctx, lib, b); eb != nil {
		cfi = firstOf(in.Progress, eb.ToCFI, eb.SpineStartCFI)
		superseded = eb.Document != in.Document
		done()
	}
	return s.cat.SaveKosyncPush(ctx, who.Caller.ID, catalog.KosyncPush{TokenID: who.TokenID,
		Ref: catalog.Ref{LibraryID: lib.ID, Path: b.RelPath}, Document: in.Document, Device: in.Device,
		DeviceID: in.DeviceID, Progress: in.Progress, Percentage: in.Percentage, CFI: cfi, Superseded: superseded,
		DeviceName: who.TokenName})
}

// Pull answers who's place in the book document names, or nil (KOReader's "no
// progress": an unknown or out-of-scope document, no place, nothing that
// converts). A place KOReader itself pushed is echoed with its own XPointer and
// device; any other converts from its CFI exactly, else to its spine item's
// start, else to the text at its fraction of the book: never a CFI, an empty or
// an unresolved string (KOReader would jump to the book's start). The token's
// seen version is then the place's (its next push's base). KOReader takes a
// place no later than its own last page turn for an old one (by default it
// doesn't go there), so the time answered is the row's, or just after the
// token's last kept push in this copy when that is later (afterPush), a push
// of the same copy refused since included.
//
// A superseded document (KOReader opened a copy of the ebook made again since)
// is only ever given its own copy's words, a push echoed. Anything converted
// is a position in the file the book has now, which that copy may not hold
// (KOReader then opens it at its start and pushes that, server#748), and
// nothing says which chapters the old copy had, so not the chapter's start
// either: nil, and that copy has seen nothing, not even what it was answered
// before the remake (forgetSeen).
func (s *Service) Pull(ctx context.Context, who Reader, document string) (*Place, error) {
	lib, b, err := s.book(ctx, who, document)
	if err != nil || b == nil {
		return nil, err
	}
	ref := catalog.Ref{LibraryID: lib.ID, Path: b.RelPath}
	r, err := s.cat.GetReadingProgress(ctx, who.Caller.ID, ref)
	if err != nil || r == nil {
		return nil, err
	}
	place := &Place{Document: document, Percentage: r.Progression, Device: r.DeviceName, DeviceID: r.DeviceID,
		Timestamp: unixOf(r.UpdatedAt)}
	if dev, ok := strings.CutPrefix(r.DeviceID, catalog.KoreaderDevicePrefix); ok {
		// KOReader tells its own push by its device id: send it bare.
		place.DeviceID = dev
		echo, err := s.cat.KosyncEcho(ctx, who.Caller.ID, ref, dev, r.Version, document)
		if err != nil {
			return nil, err
		}
		if echo != nil && echo.Progress != "" {
			place.Progress, place.Percentage, place.Device = echo.Progress, echo.Percentage, echo.Device
		}
	}
	if place.Progress == "" {
		eb, done := s.ebook(ctx, lib, b)
		if eb == nil {
			return nil, nil
		}
		if eb.Document == document {
			place.Progress = firstOf(r.CFI, eb.ToXPointer, eb.SpineStartXPointer)
			if place.Progress == "" {
				if x, err := eb.XPointerAt(r.Progression); err == nil {
					place.Progress = x
				}
			}
		}
		done()
		if eb.Document != document {
			return nil, s.forgetSeen(ctx, who, ref, document, r.Version)
		}
		if place.Progress == "" {
			return nil, nil
		}
	}
	if place.Device == "" {
		place.Device = DefaultDevice
	}
	row, err := s.cat.GetKosyncPlace(ctx, who.TokenID, ref)
	if err != nil {
		return nil, err
	}
	place.Timestamp = max(place.Timestamp, afterPush(row, r.Version, document))
	if err := s.markSeen(ctx, who, ref, document, r.Version, row); err != nil {
		return nil, err
	}
	return place, nil
}

// afterPush is a Unix time just after the kept push the token's row (nil for
// none) holds for document, when the place at version replaced it, else 0. The
// place was then saved after that push, though its updated_at, the saving
// device's own time, may say before (a slow clock: ResolvePlace applies a save
// that saw the row whatever its time). A push refused since leaves the row's
// kept push (catalog.SaveKosyncPush): KOReader re-pushes its page as it goes to
// sleep, and the place must still be newer than that page when it wakes. A page
// turned after the kept push stays later than this time, as it would be than
// the place's own time with a right clock.
func afterPush(row *catalog.KosyncPlace, version int64, document string) int64 {
	if row == nil || row.Document != document || row.WroteVersion == 0 || row.WroteVersion >= version {
		return 0
	}
	return unixOf(row.UpdatedAt) + 1
}

// markSeen records the version a pull answered as the one the token's copy
// (document) has seen, writing only when its row (nil for none) says otherwise.
func (s *Service) markSeen(ctx context.Context, who Reader, ref catalog.Ref, document string, version int64,
	row *catalog.KosyncPlace) error {
	if row != nil && row.SeenVersion == version && row.Document == document {
		return nil
	}
	return s.cat.MarkKosyncSeen(ctx, who.Caller.ID, who.TokenID, ref, document, version)
}

// forgetSeen drops the version the token's superseded copy (document) had seen,
// when its row says one: a pull that answers nothing leaves KOReader where its
// own sidecar puts it, page 1 with none (another device on the token, a sidecar
// wiped), and its next push, on a place it was answered before the remake, would
// take that page for a move back on purpose. On no base the further place stays.
// version is the place's as the pull read it: a push stored since (the ebook is
// opened in between) is the copy's own place, not forgotten.
func (s *Service) forgetSeen(ctx context.Context, who Reader, ref catalog.Ref, document string, version int64) error {
	row, err := s.cat.GetKosyncPlace(ctx, who.TokenID, ref)
	if err != nil || row == nil || row.Document != document || row.SeenVersion == 0 {
		return err
	}
	return s.cat.ForgetKosyncSeen(ctx, who.TokenID, ref, document, version)
}

// firstOf is the first of convs' answers for in that converts to something.
func firstOf(in string, convs ...func(string) (string, error)) string {
	if in == "" {
		return ""
	}
	for _, conv := range convs {
		if out, err := conv(in); err == nil && out != "" {
			return out
		}
	}
	return ""
}

// unixOf is an RFC3339 stamp in Unix seconds (0 when it doesn't parse).
func unixOf(stamp string) int64 {
	t, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		return 0
	}
	return t.Unix()
}
