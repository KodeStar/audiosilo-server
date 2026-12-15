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

// Opener opens book's effective ebook (a real one or the narration EPUB, as
// ctx's gate sees it) for conversions; done releases it.
type Opener func(ctx context.Context, lib catalog.Library, book *catalog.Book) (pos Positions, done func(), err error)

// OpenEbook is the Opener the server uses: the ebook opened as the reader's
// route opens it (library.OpenBookEbookBounded), read by epubpos, the open and
// each of its reads a metadata.Bounded call (ctx, at most timeout each): on a
// share that stopped answering, a conversion is given up on rather than held.
func OpenEbook(timeout time.Duration) Opener {
	return func(ctx context.Context, lib catalog.Library, book *catalog.Book) (Positions, func(), error) {
		f, info, err := library.OpenBookEbookBounded(ctx, lib, book, timeout)
		if err != nil {
			return nil, nil, err
		}
		r := boundedReads{ctx: ctx, path: filepath.Join(lib.Root, filepath.FromSlash(book.Ebook.Path)), wait: timeout, f: f}
		b, err := epubpos.Open(r, info.Size())
		if err != nil {
			_ = f.Close()
			return nil, nil, err
		}
		return b, func() { _ = f.Close() }, nil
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

// positions opens book's ebook for conversions, or nil (with a no-op done) when
// it can't be read: a place then converts to nothing, never an error.
func (s *Service) positions(ctx context.Context, lib *catalog.Library, b *catalog.Book) (Positions, func()) {
	pos, done, err := s.open(ctx, *lib, b)
	if err != nil || pos == nil {
		return nil, func() {}
	}
	return pos, done
}

// Push stores KOReader's push for who and reports whether the place was
// stored. An unknown document, or one outside who's scope, stores nothing. The
// XPointer converts to its exact CFI, else the start of its spine item, else to
// nothing (reading_progress untouched); the token's row keeps the push either
// way (catalog.SaveKosyncPush).
func (s *Service) Push(ctx context.Context, who Reader, in Push) (bool, error) {
	lib, b, err := s.book(ctx, who, in.Document)
	if err != nil || b == nil {
		return false, err
	}
	cfi := ""
	if pos, done := s.positions(ctx, lib, b); pos != nil {
		cfi = firstOf(in.Progress, pos.ToCFI, pos.SpineStartCFI)
		done()
	}
	return s.cat.SaveKosyncPush(ctx, who.Caller.ID, catalog.KosyncPush{TokenID: who.TokenID,
		Ref: catalog.Ref{LibraryID: lib.ID, Path: b.RelPath}, Document: in.Document, Device: in.Device,
		DeviceID: in.DeviceID, Progress: in.Progress, Percentage: in.Percentage, CFI: cfi, DeviceName: who.TokenName})
}

// Pull answers who's place in the book document names, or nil (KOReader's "no
// progress": an unknown or out-of-scope document, no place, nothing that
// converts). A place KOReader itself pushed is echoed with its own XPointer and
// device; any other converts from its CFI exactly, else to its spine item's
// start, else to the text at its fraction of the book: never a CFI, an empty or
// an unresolved string (KOReader would jump to the book's start). The token's
// seen version is then the place's (its next push's base).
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
		pos, done := s.positions(ctx, lib, b)
		if pos == nil {
			return nil, nil
		}
		place.Progress = firstOf(r.CFI, pos.ToXPointer, pos.SpineStartXPointer)
		if place.Progress == "" {
			if x, err := pos.XPointerAt(r.Progression); err == nil {
				place.Progress = x
			}
		}
		done()
		if place.Progress == "" {
			return nil, nil
		}
	}
	if place.Device == "" {
		place.Device = DefaultDevice
	}
	if err := s.markSeen(ctx, who, ref, document, r.Version); err != nil {
		return nil, err
	}
	return place, nil
}

// markSeen records the version a pull answered as the token's seen version,
// writing only when its row says otherwise.
func (s *Service) markSeen(ctx context.Context, who Reader, ref catalog.Ref, document string, version int64) error {
	row, err := s.cat.GetKosyncPlace(ctx, who.TokenID, ref)
	if err != nil {
		return err
	}
	if row != nil && row.SeenVersion == version {
		return nil
	}
	return s.cat.MarkKosyncSeen(ctx, who.Caller.ID, who.TokenID, ref, document, version)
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
