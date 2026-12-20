package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"time"
)

// A book's ebook (Bridge Phase 3b, migration 0056): the one .epub beside its
// audio that the reader opens, found by library.BookEbook's rule. It is index
// data like cover_path, derived from the files and never parsed: books.ebook_path
// is the readable file's library-relative path ('' for none) and books.ebook_sig
// the signature of the file the rule names (EbookSig, '' for none), which the scan
// compares to record a new, changed or gone ebook without re-indexing the book;
// books.ebook_size its size (0058, server#228: its own column, no longer read
// back out of the signature).
//
// A book with no readable ebook of its own may have one made from its narration
// (Bridge Phase 3d, migration 0101): the Bridge's readalong.epub among its
// attachments, recorded with them (books.narration_ebook_path, _size, _sig;
// writeAttachments). The two have their own writers and columns, and the real
// ebook wins when the book is read (effectiveEbookPath and its kin): the
// book's ebook is ebook_path while it isn't '', else the narration EPUB, with
// Source EbookFromTranscript, hidden from a player too old to tell
// (NarrationEbooksVisible).

// EbookFromTranscript is Ebook.Source for an EPUB made from the narration.
const EbookFromTranscript = "transcript"

// Ebook is a book's ebook on the wire (Book.Ebook, omitted when it has none):
// the file's library-relative path and its size in bytes when last scanned, and
// where it came from (Source: EbookFromTranscript for one made from the
// narration, omitted for a real ebook). A client reads it through GET
// /libraries/{id}/ebook?path=<the book's path>, never by this path.
type Ebook struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	Source string `json:"source,omitempty"`
}

// Narration reports whether e is an EPUB made from the narration.
func (e *Ebook) Narration() bool { return e != nil && e.Source == EbookFromTranscript }

// effectiveEbookPath is the SQL of book t's ebook's path (t its alias, "" for
// the bare table): its real ebook's while it has one, else its narration
// EPUB's (empty for neither). effectiveEbookSig is that file's signature, the one
// its stored digest (ebook_hashed_sig) is compared with.
func effectiveEbookPath(t string) string {
	return `CASE WHEN ` + t + `ebook_path != '' THEN ` + t + `ebook_path ELSE ` + t + `narration_ebook_path END`
}

func effectiveEbookSig(t string) string {
	return `CASE WHEN ` + t + `ebook_path != '' THEN ` + t + `ebook_sig ELSE ` + t + `narration_ebook_sig END`
}

// effectiveEbook is a book's wire Ebook from its stored columns: the real
// ebook (realPath, realSize) when it has one, else the narration EPUB
// (narrationPath, narrationSize) while narration says the caller sees one
// (NarrationEbooksVisible), else nil.
func effectiveEbook(realPath string, realSize int64, narrationPath string, narrationSize int64, narration bool) *Ebook {
	if e := ebookOf(realPath, realSize); e != nil || !narration || narrationPath == "" {
		return e
	}
	return &Ebook{Path: narrationPath, Size: narrationSize, Source: EbookFromTranscript}
}

// EbookReading is a book's ebook as a scan records it (books.ebook_path,
// ebook_sig): Sig the signature of the file BookEbook's rule names ("" for none),
// Path that file when it is a readable epub ("" when none or unreadable). Unread:
// it couldn't be read right now, so UpsertBook keeps what is stored (a new row
// gets none, which the next scan reads again); a walk's candidate whose look was
// given up on then has that look's error in GaveUp, Path the file it was at. Was
// is for SetEbooks.
type EbookReading struct {
	Path string
	Sig  string
	// Size is the file's size in bytes (books.ebook_size, Ebook.Size), 0 when
	// Path is "".
	Size   int64
	Unread bool
	GaveUp error
	Was    *EbookState
}

// ebookSize is books.ebook_size for r: its Size, 0 for no readable ebook.
func (r EbookReading) ebookSize() int64 {
	if r.Path == "" {
		return 0
	}
	return r.Size
}

// Ebook is the wire Ebook of r once recorded: nil for no readable ebook.
func (r EbookReading) Ebook() *Ebook { return ebookOf(r.Path, r.ebookSize()) }

// EbookStateAt is the ebook state of the indexed book at bookPath (its
// ebook_sig and indexed_at): what a reading of its ebook taken now is recorded
// over (SetEbooks with Was). ErrNotFound when no book is indexed there.
func (c *Catalog) EbookStateAt(ctx context.Context, libraryID int64, bookPath string) (EbookState, error) {
	var st EbookState
	err := c.db.QueryRowContext(ctx, `SELECT ebook_sig, indexed_at FROM books WHERE library_id = ? AND rel_path = ?`,
		libraryID, bookPath).Scan(&st.Sig, &st.IndexedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return st, ErrNotFound
	}
	return st, err
}

// NarrationEbookAt is the EPUB made from the narration of the indexed book at
// bookPath, whether or not a real ebook wins over it now (effectiveEbook); nil
// for none, or while ctx's caller doesn't see one (NarrationEbooksVisible).
// ErrNotFound when no book is indexed there.
func (c *Catalog) NarrationEbookAt(ctx context.Context, libraryID int64, bookPath string) (*Ebook, error) {
	var narration string
	var size int64
	err := c.db.QueryRowContext(ctx, `SELECT narration_ebook_path, narration_ebook_size FROM books WHERE library_id = ? AND rel_path = ?`,
		libraryID, bookPath).Scan(&narration, &size)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return effectiveEbook("", 0, narration, size, NarrationEbooksVisible(ctx)), err
}

// EbookState is a book row as a scan read it (Signature.EbookSig and IndexedAt)
// before taking an EbookReading: SetEbooks records the reading only while the row
// still holds it (compare and set), so a reading an index of the book recorded
// since (on demand: the console's Rescan book, the Bridge's IndexMoved), newer
// than the scan's walk, stays.
type EbookState struct {
	Sig       string
	IndexedAt string
}

// EbookSig is the signature of the ebook file name (its base name) with info:
// its size, its modification time and its name, so a renamed file reads as a
// change even when its size and time are kept.
func EbookSig(name string, info fs.FileInfo) string {
	return ebookSig(name, info.Size(), info.ModTime())
}

// ebookSig is EbookSig of a file of size bytes last modified at mtime.
func ebookSig(name string, size int64, mtime time.Time) string {
	return fmt.Sprintf("%d:%d:%s", size, mtime.UnixNano(), name)
}

// ebookOf is the wire Ebook of a stored row (ebook_path, ebook_size): nil when
// the book has none.
func ebookOf(path string, size int64) *Ebook {
	if path == "" {
		return nil
	}
	return &Ebook{Path: path, Size: size}
}

// SetEbooks records, by book path, the ebook a scan found for books it left
// unchanged (a new, changed or gone .epub beside unchanged audio), in one
// transaction, with no re-index. A reading with Was is recorded only while the
// row still holds that state (compare and set), else skipped: the book was
// indexed since the scan read it, recording a newer reading.
func (c *Catalog) SetEbooks(ctx context.Context, libraryID int64, readings map[string]EbookReading) error {
	if len(readings) == 0 {
		return nil
	}
	return c.db.WithTx(ctx, "SetEbooks", func(tx *sql.Tx) error {
		for relPath, r := range readings {
			q, args := `UPDATE books SET ebook_path = ?, ebook_sig = ?, ebook_size = ? WHERE library_id = ? AND rel_path = ?`,
				[]any{r.Path, r.Sig, r.ebookSize(), libraryID, relPath}
			if r.Was != nil {
				q += ` AND ebook_sig = ? AND indexed_at = ?`
				args = append(args, r.Was.Sig, r.Was.IndexedAt)
			}
			if _, err := tx.ExecContext(ctx, q, args...); err != nil {
				return err
			}
		}
		return nil
	})
}

// BookEbookAt is the path of the indexed book relPath addresses (BookPathAt's
// rule: the book at it, else the innermost folder book holding it) and whether
// that book has an ebook (a narration EPUB only while ctx's caller sees one:
// NarrationEbooksVisible), from the index alone: the reader's progress routes
// need no more than that, not the whole book. ErrNotFound when no indexed book
// is there (the caller may index it on demand).
func (c *Catalog) BookEbookAt(ctx context.Context, libraryID int64, relPath string) (bookPath string, hasEbook bool, err error) {
	if bookPath, err = c.BookPathAt(ctx, libraryID, CleanRelPath(relPath)); err != nil {
		return "", false, err
	}
	var realPath, narration string
	err = c.db.QueryRowContext(ctx, `SELECT ebook_path, narration_ebook_path FROM books WHERE library_id = ? AND rel_path = ?`,
		libraryID, bookPath).Scan(&realPath, &narration)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, ErrNotFound
	}
	return bookPath, effectiveEbook(realPath, 0, narration, 0, NarrationEbooksVisible(ctx)) != nil, err
}
