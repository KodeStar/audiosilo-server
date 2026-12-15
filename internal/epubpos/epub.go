// Package epubpos converts a reading place between KOReader's XPointers and
// the EPUB CFIs the AudioSilo reader (foliate-js) stores, and computes
// KOReader's partial-MD5 document id. It is pure: it reads an EPUB through an
// io.ReaderAt and imports no internal package.
package epubpos

import (
	"errors"
	"io"
)

var (
	// ErrUnresolved is returned when a position does not resolve in the book
	// (a missing element, a malformed XPointer or CFI, an out-of-range offset).
	ErrUnresolved = errors.New("epubpos: position does not resolve in the book")
	// ErrTooLarge is returned when an EPUB, a spine item or a position exceeds
	// the package's caps.
	ErrTooLarge = errors.New("epubpos: book or position too large")
)

// Book is an opened EPUB: its spine and OPF, with the spine items parsed
// lazily.
type Book struct{}

// Open reads the EPUB's container and OPF from r (size bytes).
func Open(r io.ReaderAt, size int64) (*Book, error) {
	return nil, ErrUnresolved
}
