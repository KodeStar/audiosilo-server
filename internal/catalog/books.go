package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kodestar/audiosilo-server/internal/metadata"
)

// UpsertBook inserts or updates a book keyed by (library_id, rel_path) with the
// values the scan found, replaces its files and chapters, then layers enrichment and
// metadata overrides on top and refreshes the FTS row (refreshEffective) - all in one
// transaction, so an edited field is never visible with its scanned value. It
// returns the book ID.
func (c *Catalog) UpsertBook(ctx context.Context, b *Book) (int64, error) {
	var id int64
	err := c.db.WithTx(ctx, "UpsertBook", func(tx *sql.Tx) error {
		var err error
		id, err = c.upsertBook(ctx, tx, b)
		return err
	})
	if err != nil {
		return 0, err
	}
	c.changed()
	return id, nil
}

// upsertSavepoint is the savepoint each book of an UpsertBooks transaction is
// written under, so one that fails is rolled back alone.
const upsertSavepoint = "upsert_book"

// The bounds of one UpsertBooks transaction, owned here alone (server#269):
// it takes at most UpsertBatch books, and another only while it has held the
// writer for less than upsertHold, so a batch of slow writes holds back every
// other write (a listener's progress) no longer than that, plus a book. A
// transaction's begin and commit cost a scan about as much as a book's own
// writes (0.6 of 1.5 ms a book on a synthetic library, 1.3 of 3.9 ms on a
// real one: SCAN-SPIKE.md); shared by 64 books they cost a few percent of
// that, and more books a transaction gain little while holding the writer
// longer. A scan hands over a batch once it holds UpsertBatch books.
const (
	UpsertBatch = 64
	upsertHold  = 250 * time.Millisecond
)

// UpsertBooks is UpsertBook for several books, in their order, sharing
// transactions (within UpsertBatch and upsertHold): a scan writes most of its
// books this way, and a transaction's begin and commit cost about as much as
// a book's own writes. Each book is still written on its own (under a
// savepoint): one that fails is rolled back alone, the others written, and
// its error is at its index in the result (nil: written). A transaction that
// fails as a whole (its commit, say) has its books written again one at a
// time (UpsertBook).
func (c *Catalog) UpsertBooks(ctx context.Context, books []*Book) []error {
	return c.upsertBooks(ctx, books, UpsertBatch, upsertHold)
}

// upsertBooks is UpsertBooks with its bounds: at most most books a
// transaction (at least one, so every transaction moves on), and another only
// while it has run for less than hold (0: no bound).
func (c *Catalog) upsertBooks(ctx context.Context, books []*Book, most int, hold time.Duration) []error {
	most = max(most, 1)
	errs := make([]error, len(books))
	for start := 0; start < len(books); {
		end := start // past the last book the transaction began
		err := c.db.WithTx(ctx, "UpsertBooks", func(tx *sql.Tx) error {
			began := time.Now() // once it holds the writer: the wait for it is not its run
			for i := start; i < len(books) && i < start+most && (i == start || hold <= 0 || time.Since(began) < hold); i++ {
				end = i + 1
				if _, err := tx.ExecContext(ctx, `SAVEPOINT `+upsertSavepoint); err != nil {
					return err
				}
				errs[i] = nil
				if _, err := c.upsertBook(ctx, tx, books[i]); err != nil {
					errs[i] = err
					if _, err := tx.ExecContext(ctx, `ROLLBACK TO `+upsertSavepoint); err != nil {
						return err // the transaction itself is gone (SQLite rolled it back)
					}
				}
				if _, err := tx.ExecContext(ctx, `RELEASE `+upsertSavepoint); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			// Nothing of it was written: each of its books again, on its own.
			end = max(end, start+1)
			for i := start; i < end; i++ {
				_, errs[i] = c.UpsertBook(ctx, books[i])
			}
		} else if slices.Contains(errs[start:end], nil) {
			c.changed()
		}
		start = end
	}
	return errs
}

// ErrRootChanged is UpsertBook's error for a book read under a library folder
// (Book.ReadRoot) the library no longer has (an admin moved it, or the
// library is gone): nothing is written (server#453).
var ErrRootChanged = errors.New("catalog: the library's folder changed while the book was read")

// upsertBook is UpsertBook's writes, in tx.
func (c *Catalog) upsertBook(ctx context.Context, tx *sql.Tx, b *Book) (int64, error) {
	if b.ReadRoot != "" {
		// In the write's own transaction, so a root changed by an admin's edit
		// that commits first is seen.
		var root string
		err := tx.QueryRowContext(ctx, `SELECT root FROM libraries WHERE id = ?`, b.LibraryID).Scan(&root)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && root != b.ReadRoot) {
			return 0, ErrRootChanged
		}
		if err != nil {
			return 0, err
		}
	}
	// A read cut short (Book.ReadCutShort) rewrites nothing of a book indexed
	// before: only its read problem is recorded, so the next scan reads it again.
	// One that is only a length out of time (Book.LengthOnly) keeps the book
	// just while its files are the stored ones: the time-out can repeat on every
	// scan, and the book would be held at a file list that is no longer on disk.
	if b.ReadCutShort && b.LengthOnly {
		same, err := sameFiles(ctx, tx, b)
		if err != nil {
			return 0, err
		}
		if !same {
			b.ReadCutShort = false // written whole, below
		}
	}
	if b.ReadCutShort {
		if id, ok, err := recordReadProblem(ctx, tx, b); err != nil || ok {
			if err == nil && b.LengthsRead {
				err = recordLengths(ctx, tx, id, b)
			} else if err == nil && b.LengthOnly && !b.LengthUncounted {
				// Its other files read whole by today's revision, the book kept
				// for a part that will read the same next time (a FIFO, a part
				// that runs out of time): a read for the revision would only
				// keep it again, so the revision is recorded (server#452), not
				// left stale for every scan to read the book again.
				err = stampDurationRev(ctx, tx, id)
			}
			return id, err
		}
	}
	// The snapshot carries this upsert's indexed_at, which is how loadLayers tells
	// it from one an older server left stale (see scannedStampKey).
	indexedAt := c.ts()
	scanned, err := scannedJSON(b, indexedAt)
	if err != nil {
		return 0, err
	}
	// The scan's own chapters, kept as found (books.scanned_chapters): what a
	// community chapter check fits against, and what the chapters go back to.
	scannedChapters, err := scannedChaptersJSON(b.Chapters)
	if err != nil {
		return 0, err
	}
	absSig, absReadAt, absFile, err := absColumns(b, indexedAt)
	if err != nil {
		return 0, err
	}
	// Attachments that couldn't be read right now (AttachmentsReading.Unread) keep
	// the stored reading: no indexed_at for them (unchecked, so the next scan reads
	// them again), the stored signature kept over this one, the stored files left.
	var attachmentsReadAt any = indexedAt
	if b.Attachments.Unread {
		attachmentsReadAt = nil
	}
	// A folder book's file order key, recorded with this upsert's indexed_at
	// (fileOrderExpr).
	var fileOrderAt any
	if b.IsFolder {
		fileOrderAt = indexedAt
	}
	// has_cover holds whenever there is a sibling cover; the scanner reports
	// embedded art. Unknown (nil) stays NULL until a scan checks.
	hasCover := b.HasCover
	if b.CoverPath != "" {
		yes := true
		hasCover = &yes
	}
	var id int64
	if err := tx.QueryRowContext(ctx,
		`INSERT INTO books(library_id, rel_path, is_folder, title, author, series,
		     series_index, narrator, duration, asin, isbn, cover_path, format, codec, size,
		     mtime, content_hash, indexed_at, added_at, published, description, has_cover, scanned,
		     scan_error, scan_error_file, scan_error_detail, suspect_parts, split_parent,
		     released, released_checked, genres_checked, tag_asin, tag_isbn, tag_language, hints_checked,
		     scanned_chapters, chapters_hash,
		     abs_sig, abs_indexed_at, abs_file, attachments_sig, attachments_indexed_at,
		     file_order, file_order_indexed_at, ebook_path, ebook_sig, ebook_size, duration_rev, duration_rev_indexed_at, path_key)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,1,1,?,?,?,1,?,?,?,?,?,?,?,?,?,?,?,?,CASE WHEN ? THEN 0 ELSE `+durationRev+` END,?,?)
		 ON CONFLICT(library_id, rel_path) DO UPDATE SET
		     is_folder=excluded.is_folder, title=excluded.title, author=excluded.author,
		     series=excluded.series, series_index=excluded.series_index,
		     narrator=excluded.narrator, duration=excluded.duration, asin=excluded.asin,
		     isbn=excluded.isbn, cover_path=excluded.cover_path, format=excluded.format,
		     codec=excluded.codec, size=excluded.size, mtime=excluded.mtime,
		     content_hash=excluded.content_hash, indexed_at=excluded.indexed_at,
		     published=excluded.published, description=excluded.description,
		     has_cover=excluded.has_cover, scanned=excluded.scanned,
		     scan_error=excluded.scan_error, scan_error_file=excluded.scan_error_file,
		     scan_error_detail=excluded.scan_error_detail,
		     suspect_parts=excluded.suspect_parts, split_parent=excluded.split_parent,
		     released=excluded.released, released_checked=1, genres_checked=1,
		     tag_asin=excluded.tag_asin, tag_isbn=excluded.tag_isbn, tag_language=excluded.tag_language,
		     hints_checked=1,
		     scanned_chapters=excluded.scanned_chapters, chapters_hash=excluded.chapters_hash,
		     -- An ABS file that could not be read right now (ABSReading.Unread)
		     -- keeps the stored reading, unchecked.
		     abs_sig=CASE WHEN ? THEN books.abs_sig ELSE excluded.abs_sig END,
		     abs_indexed_at=excluded.abs_indexed_at,
		     abs_file=CASE WHEN ? THEN books.abs_file ELSE excluded.abs_file END,
		     attachments_sig=CASE WHEN excluded.attachments_indexed_at IS NULL THEN books.attachments_sig
		                          ELSE excluded.attachments_sig END,
		     attachments_indexed_at=excluded.attachments_indexed_at,
		     file_order=excluded.file_order, file_order_indexed_at=excluded.file_order_indexed_at,
		     -- An ebook that could not be read right now (EbookReading.Unread)
		     -- keeps the stored reading.
		     ebook_path=CASE WHEN ? THEN books.ebook_path ELSE excluded.ebook_path END,
		     ebook_sig=CASE WHEN ? THEN books.ebook_sig ELSE excluded.ebook_sig END,
		     ebook_size=CASE WHEN ? THEN books.ebook_size ELSE excluded.ebook_size END,
		     duration_rev=excluded.duration_rev, duration_rev_indexed_at=excluded.duration_rev_indexed_at,
		     -- rel_path never changes here: this only keys a row an older server
		     -- inserted after a rollback (KeyPaths).
		     path_key=excluded.path_key
		     -- added_at intentionally not updated: it records first-seen, so a
		     -- re-index of an existing book keeps its original added date.
		 RETURNING id`,
		b.LibraryID, b.RelPath, b.IsFolder, b.Title, b.Author, b.Series,
		b.SeriesIndex, b.Narrator, b.Duration, b.ASIN, b.ISBN, b.CoverPath,
		b.Format, b.Codec, b.Size, b.MTime, b.ContentHash, indexedAt, b.AddedAt,
		b.Published, b.Description, hasCover, scanned,
		b.ScanError, b.ScanErrorFile, b.ScanErrorDetail, b.SuspectParts, b.SplitParent,
		b.Released, b.TagASIN, b.TagISBN, b.TagLanguage, scannedChapters, chaptersHash(scannedChapters),
		absSig, absReadAt, absFile, b.Attachments.Sig, attachmentsReadAt, storedFileOrder(b), fileOrderAt,
		b.EbookFile.Path, b.EbookFile.Sig, b.EbookFile.ebookSize(), b.LengthUncounted, indexedAt, pathKey(b.RelPath), b.ABS.Unread, b.ABS.Unread, b.EbookFile.Unread,
		b.EbookFile.Unread, b.EbookFile.Unread).Scan(&id); err != nil {
		return 0, err
	}
	b.ID = id
	if !b.Attachments.Unread {
		if _, err := writeAttachments(ctx, tx, id, b.Attachments.Files, indexedAt); err != nil {
			return 0, err
		}
	}
	// The art's identity from the scan's reading of the art file: the same art
	// keeps its identity and colour through a re-index, and art replaced in place
	// gets a new one.
	if err := writeCoverArt(ctx, tx, b.LibraryID, b.RelPath, b.ArtVersion, false); err != nil {
		return 0, err
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM book_files WHERE book_id = ?`, id); err != nil {
		return 0, err
	}
	for _, f := range b.Files {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO book_files(book_id, rel_path, seq, duration, format, codec, size)
			 VALUES(?,?,?,?,?,?,?)`, id, f.RelPath, f.Seq, f.Duration, f.Format, f.Codec, f.Size); err != nil {
			return 0, err
		}
	}

	return id, refreshBook(ctx, tx, id, b)
}

// ProblemUnreadable is the read problem (books.scan_error) of a file that
// couldn't be read: the scanner's, and ResolveSources' for a book whose stored
// scan doesn't decode (recordScannedUnreadable). A scan reads the file it names
// again, and the whole book once that file reads.
const ProblemUnreadable = "unreadable"

// NoteUnreadablePath records an explicit re-read that failed before its book
// could be resolved. Only update an existing book at that path in the same
// library root. Keep a more specific problem from an earlier read.
func (c *Catalog) NoteUnreadablePath(ctx context.Context, lib Library, relPath, detail string) error {
	res, err := c.db.ExecContext(ctx, `UPDATE books SET scan_error = ?, scan_error_file = rel_path, scan_error_detail = ?
      WHERE library_id = ? AND rel_path = ? AND scan_error = ''
        AND EXISTS (SELECT 1 FROM libraries WHERE id = books.library_id AND root = ?)`,
		ProblemUnreadable, detail, lib.ID, relPath, lib.Root)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if n > 0 {
		c.changed()
	}
	return err
}

// recordReadProblem records b's read problem (ScanError, ScanErrorFile,
// ScanErrorDetail) on the stored row at b's path and nothing else: every field
// a scan wrote (names, duration, codec, chapters, cover flag, mtime and size,
// indexed_at) stays as the last full read left it, and since the stored mtime
// and size are the old ones, the next scan reads the book again (but for one
// whose lengths recordLengths takes, with this reading's mtime and size: the
// problem recorded brings the next scan back to its file). ok is false when
// the book has no row yet (a new book is written whole).
func recordReadProblem(ctx context.Context, tx *sql.Tx, b *Book) (id int64, ok bool, err error) {
	err = tx.QueryRowContext(ctx,
		`UPDATE books SET scan_error = ?, scan_error_file = ?, scan_error_detail = ?
		  WHERE library_id = ? AND rel_path = ? RETURNING id`,
		b.ScanError, b.ScanErrorFile, b.ScanErrorDetail, b.LibraryID, b.RelPath).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	b.ID = id
	return id, true, nil
}

// scannedChaptersJSON is a scan's own chapters as books.scanned_chapters holds
// them: a JSON list, [] for none.
func scannedChaptersJSON(chs []metadata.Chapter) (string, error) {
	if chs == nil {
		chs = []metadata.Chapter{}
	}
	raw, err := json.Marshal(chs)
	return string(raw), err
}

// recordLengths writes b's lengths over the stored row id that
// recordReadProblem kept (Book.LengthsRead): its duration, codec and chapters
// (the scan's own, books.scanned_chapters, with what stands over them put back
// by refreshEffective, as UpsertBook does) and each file's duration and codec,
// along with the sizes and mtime of that reading. The recorded read problem
// brings the scanner back for the tags. Only while the files match by
// path, in order: a list that differs is the next scan's, which reads the
// book whole once its tags answer, and b.LengthsRead is cleared to say nothing
// was written.
func recordLengths(ctx context.Context, tx *sql.Tx, id int64, b *Book) error {
	stored, err := queryRows(ctx, tx, func(r *sql.Rows, p *string) error { return r.Scan(p) },
		`SELECT rel_path FROM book_files WHERE book_id = ? ORDER BY seq, id`, id)
	if err != nil {
		return err
	}
	paths := make([]string, len(b.Files))
	for i, f := range b.Files {
		paths[i] = f.RelPath
	}
	if !slices.Equal(stored, paths) {
		b.LengthsRead = false
		return nil
	}
	raw, err := scannedChaptersJSON(b.Chapters)
	if err != nil {
		return err
	}
	// The lengths are today's revision's (LengthsRead: none left uncounted).
	if _, err := tx.ExecContext(ctx,
		`UPDATE books SET duration = ?, codec = ?, scanned_chapters = ?, chapters_hash = ?,
		        mtime = ?, size = ?,
		        `+setDurationRev+`
		  WHERE id = ?`, b.Duration, b.Codec, raw, chaptersHash(raw), b.MTime, b.Size, id); err != nil {
		return err
	}
	for _, f := range b.Files {
		if _, err := tx.ExecContext(ctx, `UPDATE book_files SET duration = ?, codec = ?, size = ? WHERE book_id = ? AND rel_path = ?`,
			f.Duration, f.Codec, f.Size, id, f.RelPath); err != nil {
			return err
		}
	}
	return refreshBook(ctx, tx, id, b)
}

// setDurationRev is the SET clause recording today's revision of the lengths'
// reading (durationRev) on a row, with its own indexed_at.
const setDurationRev = `duration_rev = ` + durationRev + `, duration_rev_indexed_at = indexed_at`

// stampDurationRev records setDurationRev on the row id, its lengths as stored.
func stampDurationRev(ctx context.Context, tx *sql.Tx, id int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE books SET `+setDurationRev+` WHERE id = ?`, id)
	return err
}

// sameFiles reports whether b's files are those of the stored row at its path:
// the same paths in the same order, each of the same size but for the ones
// whose length this read ran out of time for (BookFile.LengthUnread). A
// single-file book has none either way; a book with no row yet differs unless
// it is one.
func sameFiles(ctx context.Context, tx *sql.Tx, b *Book) (bool, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT f.rel_path, f.size FROM book_files f JOIN books k ON k.id = f.book_id
		  WHERE k.library_id = ? AND k.rel_path = ? ORDER BY f.seq, f.id`, b.LibraryID, b.RelPath)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	n, same := 0, true
	for ; rows.Next(); n++ {
		var relPath string
		var size int64
		if err := rows.Scan(&relPath, &size); err != nil {
			return false, err
		}
		if n >= len(b.Files) || b.Files[n].RelPath != relPath || (!b.Files[n].LengthUnread && b.Files[n].Size != size) {
			same = false
		}
	}
	return same && n == len(b.Files), rows.Err()
}

// BooksByPaths returns the books in a library whose rel_path is in paths, keyed
// by rel_path. It is used to annotate filesystem-view entries with their
// book id and metadata (the hybrid view), so a user who browses to a file or
// book folder can act on it directly. Files and book folders both match here.
// Any number of paths may be asked for (a whole folder, for GET /next): they are
// read in chunks that stay well under SQLite's bound-parameter limit.
func (c *Catalog) BooksByPaths(ctx context.Context, libraryID int64, paths []string) (map[string]Book, error) {
	out := map[string]Book{}
	const chunk = 500
	for start := 0; start < len(paths); start += chunk {
		part := paths[start:min(start+chunk, len(paths))]
		args := make([]any, 0, len(part)+1)
		args = append(args, libraryID)
		for _, p := range part {
			args = append(args, p)
		}
		if err := c.booksByPaths(ctx, out, `SELECT `+bookCols+` FROM books WHERE library_id = ? AND rel_path IN (`+
			placeholders(len(part))+`)`, args); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// booksByPaths runs one BooksByPaths query into out.
func (c *Catalog) booksByPaths(ctx context.Context, out map[string]Book, q string, args []any) error {
	rows, err := c.db.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		b, err := scanBook(ctx, rows)
		if err != nil {
			return err
		}
		out[b.RelPath] = *b
	}
	return rows.Err()
}

// BookIdentifiers is what BooksByRefs reads of the book at one Ref: its path
// (cleaned, CleanRelPath) and its identifiers. The zero value, RelPath "", means
// no book is indexed there.
type BookIdentifiers struct {
	RelPath string
	ASIN    string
	ISBN    string
}

// BooksByRefs returns the identifiers of the book at each ref, aligned to refs:
// a ref naming no indexed book, or no library, is the zero value. One query per
// library, selecting only the columns the answer holds.
func (c *Catalog) BooksByRefs(ctx context.Context, refs []Ref) ([]BookIdentifiers, error) {
	paths, byLib := GroupRefs(refs)
	found := make(map[Ref]BookIdentifiers, len(refs))
	for libID, ps := range byLib {
		if err := c.identifiersIn(ctx, libID, ps, found); err != nil {
			return nil, err
		}
	}
	out := make([]BookIdentifiers, len(refs))
	for i, r := range refs {
		out[i] = found[Ref{LibraryID: r.LibraryID, Path: paths[i]}]
	}
	return out, nil
}

// identifiersIn adds the identifiers of the books at paths in one library to
// found, keyed by ref.
func (c *Catalog) identifiersIn(ctx context.Context, libraryID int64, paths []string, found map[Ref]BookIdentifiers) error {
	args := make([]any, 0, len(paths)+1)
	args = append(args, libraryID)
	for _, p := range paths {
		args = append(args, p)
	}
	rows, err := c.db.QueryContext(ctx, `SELECT rel_path, asin, isbn FROM books
		 WHERE library_id = ? AND rel_path IN (`+placeholders(len(paths))+`)`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var b BookIdentifiers
		if err := rows.Scan(&b.RelPath, &b.ASIN, &b.ISBN); err != nil {
			return err
		}
		found[Ref{LibraryID: libraryID, Path: b.RelPath}] = b
	}
	return rows.Err()
}

// GroupRefs cleans each ref's path (CleanRelPath), returning the cleaned paths in
// ref order and the same paths grouped by library, for one query per library.
func GroupRefs(refs []Ref) (paths []string, byLib map[int64][]string) {
	paths = make([]string, len(refs))
	byLib = map[int64][]string{}
	for i, r := range refs {
		paths[i] = CleanRelPath(r.Path)
		byLib[r.LibraryID] = append(byLib[r.LibraryID], paths[i])
	}
	return paths, byLib
}

// Signature captures the on-disk fingerprint used to skip unchanged books, plus
// the stored Duration/Codec so the scanner can re-probe entries that predate a
// metadata column (e.g. codec) and never had it backfilled.
type Signature struct {
	MTime       int64
	Size        int64
	Duration    float64
	Codec       string
	ContentHash string
	CoverPath   string
	// CoverArt is books.cover_art as stored, so a scan that finds the audio
	// unchanged still records a sidecar image replaced in place (SetArtVersions).
	CoverArt string
	HasCover *bool // nil = never checked (indexed before migration 0016)
	IsFolder bool
	// SuspectUnchecked: a folder book whose parts haven't been checked for holding
	// several books (indexed before migration 0017; see books.suspect_parts).
	SuspectUnchecked bool
	// ReleasedUnchecked: a book whose tags haven't been read for a release date
	// (indexed before migration 0037; see books.released_checked), which the next
	// scan reads (SetReleased).
	ReleasedUnchecked bool
	// GenresUnchecked: a book whose genre tag hasn't been read (indexed before
	// migration 0049; see books.genres_checked), which the next scan reads
	// (SetGenres).
	GenresUnchecked bool
	// HintsUnchecked: a book whose ASIN, ISBN and language tags haven't been read
	// (indexed before migration 0067; see books.hints_checked), which the next
	// scan reads (SetTagHints).
	HintsUnchecked bool
	// PathCheck: what a book's snapshot needs from the next scan now that the path
	// baseline reads a lone folder as the author (pathCheckExpr; SetPathReading).
	PathCheck PathCheck
	// NamesCheck: a book read before today's revision of the scan's reading
	// (scannedRev) that the newer revisions may read otherwise, so the next scan
	// reads its tags once to know (SetPathReading), with no re-index: before
	// revision 2 (a title that is only the album naming the book's series gives
	// way to its own: metadata.TitleNotSeries), one whose title may be such a
	// title (metadata.MaybeSeriesTitle); before revision 3 (a leaf named
	// "Author; Series; Book NN[; Title]" states the series and position the tags
	// leave out: metadata.DeriveFromPath), one whose leaf is so named
	// (metadata.PathLeafSeries); before revision 4, one the tag reading may read
	// otherwise (tagReadingMayDiffer); before revision 5 (a book of several
	// files no longer takes its first file's title tag: metadata.PartsTitle),
	// one of several files. Before revision 6, a structured leaf or a disc under
	// one, or a multi-file book with a different path title.
	NamesCheck bool
	// DurationStale: a book holding an MP3 whose lengths were read before
	// today's revision (durationRev: books.duration_rev), or since by an
	// older server (durationStaleExpr), which the next scan
	// indexes once more though its files are unchanged, so a VBR MP3 with no
	// Xing or VBRI header has its frames counted (SRV-16).
	DurationStale bool
	ProbeUnsure   bool // this snapshot recorded an inconclusive read without ffprobe
	// TagReadFailed: a scan's backfill read of the book's primary file for its
	// names or tag hints found ffprobe rejecting the file, where the index had
	// not, or found the last file of a book whose title turns on it
	// (metadata.PartNamed) unopenable, and the book has not been indexed since (books.tag_read_failed_at,
	// 0091), so its files are the bytes that read failed on: the next scan does
	// not read it again for them (server#318). An index of the book (its files
	// changed, a Re-read) clears it.
	TagReadFailed bool
	// RevStamp: a book whose snapshot is its own and of revision 1 to 5 (so
	// PathOK) that needs no read (not NamesCheck), which the next scan stamps
	// with today's revision (StampScannedRev), so it is never tested again.
	RevStamp bool
	// ScanError, ScanErrorFile and ScanErrorDetail are the read problem the
	// last indexing recorded (books.scan_error), so a scan can look at that file
	// again, and tell a read cut short from a lasting problem.
	ScanError, ScanErrorFile, ScanErrorDetail string
	// SplitParent is books.split_parent as stored, so a scan records a change to it
	// (a disc folder's sibling added or gone) without re-indexing the book.
	SplitParent string
	// ABSSig is the signature of the Audiobookshelf metadata.json last read for a
	// folder book ("" for none), and ABSUnchecked says it needs reading anyway
	// (absUncheckedExpr), so a scan re-reads a new, changed or gone file without
	// re-indexing the book (SetABSFiles).
	ABSSig       string
	ABSUnchecked bool
	// AttachmentsSig is the signature of the .audiosilo/ attachments last read
	// for a book ("" for none), and AttachmentsUnchecked says they need reading
	// anyway (attachmentsUncheckedExpr), so a scan re-reads new, changed or gone
	// files without re-indexing the book (SetAttachments).
	AttachmentsSig       string
	AttachmentsUnchecked bool
	// FileOrder is FileOrderKey of a folder book's files as stored (0 for a
	// single-file book), so a scan re-indexes a book whose files it now orders
	// differently (#160: natural order, where books indexed before it had byte
	// order) though no file changed. It is books.file_order (0055) where it holds
	// (fileOrderExpr), else, for a folder book indexed before it or since by an
	// older server (FileOrderUnset), read from its book_files.
	FileOrder uint64
	// FileOrderUnset: a folder book whose key isn't recorded, which a scan that
	// leaves the book be records (SetFileOrders).
	FileOrderUnset bool
	// EbookSig is books.ebook_sig as stored, so a scan records a new, changed or
	// gone ebook beside unchanged audio without re-indexing the book (SetEbooks).
	EbookSig string
	// IndexedAt is books.indexed_at as stored: with EbookSig, the row a scan's
	// ebook reading is recorded over (EbookState), so one an index of the book
	// recorded since stays.
	IndexedAt string
}

// durationRev is the revision of the scan's reading of a book's lengths, as
// SQL: every index writes it (books.duration_rev, 0082), with its indexed_at
// (duration_rev_indexed_at). 1 counts the frames of a VBR MP3 with no Xing or
// VBRI header (metadata's probe, SRV-16), where earlier servers stored a
// bitrate's estimate; 2 (server#452) counts the frames of one whose sampled
// frames share its MPEG version's lowest bitrate (a VBR encoder's silence)
// with another bitrate in its first 2 MiB, or that the denser sampling finds
// varying, of one whose Xing header
// gives no frame count, and of one whose sample rate changes, each frame at
// its own rate. An index that left one uncounted (Book.LengthUncounted)
// writes 0, no revision. A book read before it is DurationStale
// (durationStaleExpr) and indexed once more. Bumping it is the one change a
// new length reading needs (and a migration starting the books it reads the
// same at it, as 0082 and 0091 do, so the check never looks for their parts).
const durationRev = "2"

// durationStaleExpr is Signature.DurationStale: a book whose lengths were
// read before durationRev, or by another index than the row's own (an older
// server run against this database re-indexed it, storing its estimate and
// leaving the revision: duration_rev_indexed_at, as fileOrderExpr), and that
// holds an MP3 (its own format, or a part's), the only files the revisions
// read otherwise. A CASE, so the parts are looked at only for a row of an older
// revision (AND evaluates both sides).
const durationStaleExpr = `CASE WHEN duration_rev < ` + durationRev + ` OR duration_rev_indexed_at IS NOT indexed_at
	THEN format = 'mp3' OR EXISTS (
	SELECT 1 FROM book_files f WHERE f.book_id = books.id AND f.format = 'mp3') ELSE 0 END`

// fileOrderExpr is books.file_order where it holds: recorded with the row's own
// index (file_order_indexed_at, as abs_indexed_at is for abs_file), else NULL.
// An older server run against this database (a rollback) re-indexes a row
// without it: it writes book_files in its own order (byte order, before #160)
// and leaves the key of the order before.
const fileOrderExpr = `CASE WHEN file_order_indexed_at IS indexed_at THEN file_order END`

// storedFileOrder is books.file_order for b: its files' FileOrderKey bit-cast to
// SQLite's signed integer, NULL for a single-file book.
func storedFileOrder(b *Book) any {
	if !b.IsFolder {
		return nil
	}
	return int64(FileOrderKey(b.Files))
}

// FileOrderKey is a short key of a folder book's files in their order (the
// FNV-64a of their paths, one per line); 0 for none.
func FileOrderKey(files []BookFile) uint64 {
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.RelPath
	}
	return fileOrderKey(strings.Join(paths, "\n"))
}

// fileOrderKey is FileOrderKey of the paths joined by newlines, as Signatures
// reads them.
func fileOrderKey(joined string) uint64 {
	if joined == "" {
		return 0
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(joined))
	return h.Sum64()
}

// Signatures returns the stored mtime/size for every book in a library, keyed
// by rel_path. The scanner uses it to skip re-extracting unchanged books.
func (c *Catalog) Signatures(ctx context.Context, libraryID int64) (map[string]Signature, error) {
	return c.bookSignatures(ctx, libraryID, "")
}

// SignatureAt reloads the signature of one book indexed on demand during a scan.
func (c *Catalog) SignatureAt(ctx context.Context, libraryID int64, path string) (Signature, error) {
	rows, err := c.bookSignatures(ctx, libraryID, path)
	return rows[path], err
}

func (c *Catalog) bookSignatures(ctx context.Context, libraryID int64, path string) (map[string]Signature, error) {
	where := "library_id = ?"
	args := []any{libraryID}
	if path != "" {
		where += " AND rel_path = ?"
		args = append(args, path)
	}
	rows, err := c.db.QueryContext(ctx,
		`SELECT rel_path, mtime, size, duration, codec, content_hash, cover_path, cover_art, has_cover,
		        is_folder, suspect_parts IS NULL, scan_error, scan_error_file, scan_error_detail, split_parent,
		        released_checked = 0, genres_checked = 0, hints_checked = 0, `+pathCheckExpr+`, abs_sig, `+absUncheckedExpr+`,
		        attachments_sig, `+attachmentsUncheckedExpr+`, `+fileOrderExpr+`, format,
		        CASE WHEN is_folder AND `+fileOrderExpr+` IS NULL THEN
		             (SELECT group_concat(f.rel_path, char(10) ORDER BY f.seq)
		                FROM book_files f WHERE f.book_id = books.id) END, ebook_sig, indexed_at,
		        `+snapshotNamesExpr+`, `+durationStaleExpr+`, IFNULL(tag_read_failed_at = indexed_at, 0),
		        CASE WHEN (duration <= 0 OR codec = '') AND json_valid(scanned) THEN
		          json_extract(scanned, '$."`+probeUnsureKey+`"') IS '1' AND json_extract(scanned, '$."`+scannedStampKey+`"') IS indexed_at ELSE 0 END
		   FROM books WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Signature{}
	for rows.Next() {
		var rel string
		var sig Signature
		var stored sql.NullInt64
		var files, rev sql.NullString
		var format, title, series, narrator string
		var revOlder, severalFiles bool
		if err := rows.Scan(&rel, &sig.MTime, &sig.Size, &sig.Duration, &sig.Codec, &sig.ContentHash,
			&sig.CoverPath, &sig.CoverArt, &sig.HasCover, &sig.IsFolder, &sig.SuspectUnchecked,
			&sig.ScanError, &sig.ScanErrorFile, &sig.ScanErrorDetail, &sig.SplitParent, &sig.ReleasedUnchecked, &sig.GenresUnchecked,
			&sig.HintsUnchecked, &sig.PathCheck, &sig.ABSSig, &sig.ABSUnchecked, &sig.AttachmentsSig, &sig.AttachmentsUnchecked,
			&stored, &format, &files, &sig.EbookSig, &sig.IndexedAt, &rev, &title, &series, &narrator, &revOlder, &severalFiles,
			&sig.DurationStale, &sig.TagReadFailed, &sig.ProbeUnsure); err != nil {
			return nil, err
		}
		if rev.String != scannedRev {
			sig.NamesCheck = namesCheck(revNumber(rev.String), rel, sig.IsFolder, severalFiles, format, title, series, narrator)
			sig.RevStamp = !sig.NamesCheck && revOlder
		}
		switch {
		case !sig.IsFolder:
		case stored.Valid:
			sig.FileOrder = uint64(stored.Int64)
		default:
			sig.FileOrder, sig.FileOrderUnset = fileOrderKey(files.String), true
		}
		out[rel] = sig
	}
	return out, rows.Err()
}

// SetFileOrders records, by path, the file order key (FileOrderKey) of folder
// books a scan found unchanged whose key wasn't recorded (indexed before
// migration 0055, or since by an older server: fileOrderExpr), with the row's
// indexed_at, in one transaction. A key recorded meanwhile (the book indexed on
// demand since the scan read it) is left as it is.
func (c *Catalog) SetFileOrders(ctx context.Context, libraryID int64, keys map[string]uint64) error {
	if len(keys) == 0 {
		return nil
	}
	return c.db.WithTx(ctx, "SetFileOrders", func(tx *sql.Tx) error {
		for relPath, key := range keys {
			if _, err := tx.ExecContext(ctx,
				`UPDATE books SET file_order = ?, file_order_indexed_at = indexed_at
				  WHERE library_id = ? AND rel_path = ? AND is_folder AND `+fileOrderExpr+` IS NULL`,
				int64(key), libraryID, relPath); err != nil {
				return err
			}
		}
		return nil
	})
}

// SetHasCover records whether books have cover art, by path, in one transaction
// (the scanner's backfill for rows indexed before the column existed). A sibling
// cover image still counts, whatever the flag says.
func (c *Catalog) SetHasCover(ctx context.Context, libraryID int64, flags map[string]bool) error {
	if len(flags) == 0 {
		return nil
	}
	return c.db.WithTx(ctx, "SetHasCover", func(tx *sql.Tx) error {
		for relPath, has := range flags {
			if _, err := tx.ExecContext(ctx,
				`UPDATE books SET has_cover = (? OR cover_path <> '') WHERE library_id = ? AND rel_path = ?`,
				has, libraryID, relPath); err != nil {
				return err
			}
		}
		return nil
	})
}

// ArtChange is a scan's reading of a book's cover art file (FileArtVersion)
// that differs from the identity the book held when the scan read it (Was).
type ArtChange struct{ Was, Now string }

// SetArtVersions records, by path, the art file versions a scan read for books
// it found otherwise unchanged (a sidecar image replaced in place), in one
// transaction. Each is compare-and-set on the identity the scan saw, so a custom
// cover set or a re-index since keeps what it wrote; a colour read for the old
// art no longer holds (it is tagged with the old cover_version), so a book it
// moves is a change the listeners hear (OnBookChange: the colour pass reads the
// new art's).
func (c *Catalog) SetArtVersions(ctx context.Context, libraryID int64, arts map[string]ArtChange) error {
	if len(arts) == 0 {
		return nil
	}
	moved := false
	if err := c.db.WithTx(ctx, "SetArtVersions", func(tx *sql.Tx) error {
		moved = false
		for relPath, a := range arts {
			res, err := tx.ExecContext(ctx,
				`UPDATE books SET cover_art = ? WHERE library_id = ? AND rel_path = ? AND cover_art = ?`,
				a.Now, libraryID, relPath, a.Was)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err == nil && n > 0 {
				moved = true
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if moved {
		c.changed()
	}
	return nil
}

// SetSuspectParts records, by path, how many separate books a folder book's parts
// look like (the scanner's check of rows indexed before the column existed), in one
// transaction.
func (c *Catalog) SetSuspectParts(ctx context.Context, libraryID int64, parts map[string]int) error {
	if len(parts) == 0 {
		return nil
	}
	return c.db.WithTx(ctx, "SetSuspectParts", func(tx *sql.Tx) error {
		for relPath, n := range parts {
			if _, err := tx.ExecContext(ctx,
				`UPDATE books SET suspect_parts = ? WHERE library_id = ? AND rel_path = ?`,
				n, libraryID, relPath); err != nil {
				return err
			}
		}
		return nil
	})
}

// SetSplitParent records, by path, which books are discs of a book split across
// disc folders (the folder holding them; "" = not one), for books a scan left
// unchanged, in one transaction.
func (c *Catalog) SetSplitParent(ctx context.Context, libraryID int64, parents map[string]string) error {
	if len(parents) == 0 {
		return nil
	}
	return c.db.WithTx(ctx, "SetSplitParent", func(tx *sql.Tx) error {
		for relPath, parent := range parents {
			if _, err := tx.ExecContext(ctx,
				`UPDATE books SET split_parent = ? WHERE library_id = ? AND rel_path = ?`,
				parent, libraryID, relPath); err != nil {
				return err
			}
		}
		return nil
	})
}

// SetReleased records, by path, the release date a read of each book's primary
// file found (the scanner's backfill for rows indexed before migration 0037),
// marking it checked, in one transaction.
func (c *Catalog) SetReleased(ctx context.Context, libraryID int64, dates map[string]string) error {
	if len(dates) == 0 {
		return nil
	}
	return c.db.WithTx(ctx, "SetReleased", func(tx *sql.Tx) error {
		for relPath, date := range dates {
			if _, err := tx.ExecContext(ctx,
				`UPDATE books SET released = ?, released_checked = 1 WHERE library_id = ? AND rel_path = ?`,
				date, libraryID, relPath); err != nil {
				return err
			}
		}
		return nil
	})
}

// TagHints is what a book's file tags say of its identifiers and language
// (Book.TagASIN, TagISBN, TagLanguage).
type TagHints struct{ ASIN, ISBN, Language string }

// SetTagHints records, by path, the hints a read of each book's primary file
// found (the scanner's backfill for rows indexed before migration 0067),
// marking them checked, a batch to a transaction.
func (c *Catalog) SetTagHints(ctx context.Context, libraryID int64, hints map[string]TagHints) error {
	return c.eachPathBatch(ctx, "SetTagHints", libraryID, slices.Collect(maps.Keys(hints)), func(tx *sql.Tx, relPath string) (bool, error) {
		h := hints[relPath]
		_, err := tx.ExecContext(ctx,
			`UPDATE books SET tag_asin = ?, tag_isbn = ?, tag_language = ?, hints_checked = 1
			  WHERE library_id = ? AND rel_path = ?`,
			h.ASIN, h.ISBN, h.Language, libraryID, relPath)
		return false, err
	})
}

// SplitFolders reports which of folders (library-relative) hold a book split across
// disc folders whose discs are indexed as books of their own: a split_parent of
// some book. The admin console offers "Always one book", which joins them, on
// those (and on a folder already joined).
func (c *Catalog) SplitFolders(ctx context.Context, libraryID int64, folders []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(folders) == 0 {
		return out, nil
	}
	args := []any{libraryID}
	for _, f := range folders {
		args = append(args, f)
	}
	rows, err := c.db.QueryContext(ctx, `SELECT DISTINCT split_parent FROM books
		WHERE library_id = ? AND split_parent <> '' AND split_parent IN (`+
		strings.Repeat("?,", len(folders)-1)+`?)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out[p] = true
	}
	return out, rows.Err()
}

// FoldersHoldingBooks reports which of folders (library-relative) hold an
// indexed book at or below them: the book's path is the folder's or under it.
// The folder listing reads no folder that does from disk to tell whether it
// would be a book (library.MarkPendingBooks): in an indexed library an author's
// or a series' folder costs no disk read. Each folder is two seeks of the
// (library_id, rel_path) index, its own path and its descendants' range ('/'
// then '0' bound them, so LIKE wildcards in a name are plain characters), as two
// EXISTS: joined by an OR in one, SQLite (no ANALYZE statistics here) seeks on
// library_id alone and reads the library's books for every folder. The folders
// are bound as they are, not as JSON, which would turn a name that isn't valid
// UTF-8 into another (see pathsJSONFilterSQL). They are read foldersChunk a
// query, so any number of them (the re-key's every candidate's) stays under
// SQLite's limit on bound variables.
func (c *Catalog) FoldersHoldingBooks(ctx context.Context, libraryID int64, folders []string) (map[string]bool, error) {
	out := map[string]bool{}
	for start := 0; start < len(folders); start += foldersChunk {
		part := folders[start:min(start+foldersChunk, len(folders))]
		args := make([]any, 0, len(part)+2)
		for _, f := range part {
			args = append(args, f)
		}
		args = append(args, libraryID, libraryID)
		found, err := queryRows(ctx, c.db, func(r *sql.Rows, p *string) error { return r.Scan(p) },
			`WITH f(path) AS (VALUES `+strings.Repeat("(?),", len(part)-1)+`(?))
			SELECT DISTINCT path FROM f
			 WHERE EXISTS (SELECT 1 FROM books b WHERE b.library_id = ? AND b.rel_path = f.path)
			    OR EXISTS (SELECT 1 FROM books b WHERE b.library_id = ?
			                 AND b.rel_path > f.path || '/' AND b.rel_path < f.path || '0')`, args...)
		if err != nil {
			return nil, err
		}
		for _, p := range found {
			out[p] = true
		}
	}
	return out, nil
}

// foldersChunk is how many folders one of FoldersHoldingBooks' queries binds.
const foldersChunk = 500

// DeleteBooksNotIn removes books in a library whose rel_path is not in keep and
// returns their paths. Used by the scanner to prune vanished files (the paths go
// in the scan's log). The removal is one transaction: all of the books go, with
// their search rows, or none do.
func (c *Catalog) DeleteBooksNotIn(ctx context.Context, libraryID int64, keep map[string]bool) ([]string, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT id, rel_path FROM books WHERE library_id = ?`, libraryID)
	if err != nil {
		return nil, err
	}
	var stale []int64
	var paths []string
	for rows.Next() {
		var id int64
		var rel string
		if err := rows.Scan(&id, &rel); err != nil {
			rows.Close()
			return nil, err
		}
		if !keep[rel] {
			stale = append(stale, id)
			paths = append(paths, rel)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(stale) == 0 {
		return nil, nil
	}
	if err := c.db.WithTx(ctx, "DeleteBooksNotIn", func(tx *sql.Tx) error {
		for _, id := range stale {
			if err := deleteBook(ctx, tx, id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return paths, nil
}

// MoveCandidates lists the indexed books in the library whose fingerprint is one of
// hashes, for a book about to be indexed at relPath that may be one of them moved
// on disk since the last scan (the scanner's on-demand move detection). It is
// empty when a book is indexed at relPath already: that book is no new one.
func (c *Catalog) MoveCandidates(ctx context.Context, libraryID int64, relPath string, hashes []string) ([]string, error) {
	hashes = slices.DeleteFunc(slices.Clone(hashes), func(h string) bool { return h == "" })
	if len(hashes) == 0 {
		return nil, nil
	}
	args := append([]any{libraryID, relPath}, anyOf(hashes)...)
	rows, err := c.db.QueryContext(ctx, `SELECT rel_path FROM books
		WHERE library_id = ? AND (rel_path = ? OR content_hash IN (`+placeholders(len(hashes))+`))
		ORDER BY rel_path`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		if p == relPath {
			return nil, nil
		}
		paths = append(paths, p)
	}
	return paths, rows.Err()
}

// DeleteBookAt removes the indexed book at relPath, if any: a book the scanner
// knows has gone (one the Bridge moved, whose state went with it). Like the
// prune it leaves the path-keyed state alone.
func (c *Catalog) DeleteBookAt(ctx context.Context, libraryID int64, relPath string) error {
	return c.db.WithTx(ctx, "DeleteBookAt", func(tx *sql.Tx) error {
		id, err := bookIDByPath(ctx, tx, libraryID, relPath)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		return deleteBook(ctx, tx, id)
	})
}

// deleteBook removes book id and its search row inside tx; its files, chapters
// and other index rows go with it by their foreign keys.
func deleteBook(ctx context.Context, tx *sql.Tx, id int64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM books WHERE id = ?`, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM books_fts WHERE rowid = ?`, id)
	return err
}

// bookBaseCols are the books table's own columns a Book reads; bookCols and
// prefixCols add what is worked out beside them: its community work id and
// whether its number was cleared.
const bookBaseCols = `id, library_id, rel_path, is_folder, title, author, series, series_key,
	series_index, series_index_end, more_series, narrator, duration, asin, isbn, cover_path, format, codec, size, mtime,
	added_at, content_hash, published, has_cover, cover_art, cover_color, attachments_sig,
	subtitle, publisher, language, abridged, genres, tags, ebook_path, ebook_size, narration_ebook_path, narration_ebook_size`

// bookCols is a Book's columns selected FROM books (unaliased), work_id and
// series_unnumbered last.
var bookCols = prefixCols("books.")

// derivedBookCols is bookCols read off a derived table (a subquery in FROM)
// that selected prefixCols: the work id is already its work_id column, and the
// cleared number its series_unnumbered.
const derivedBookCols = bookBaseCols + `, work_id, series_unnumbered`

// unnumberedExpr is the SQL of whether an admin cleared book t's number in its
// main series (Book.SeriesUnnumbered): a blank series_index of source edited,
// never a community match's blank, nor a number simply not known. One
// primary-key read, of a book in a series with no number alone (the CASE).
func unnumberedExpr(t string) string {
	return `CASE WHEN ` + t + `.series <> '' AND ` + t + `.series_index = 0
		THEN EXISTS(SELECT 1 FROM book_overrides un WHERE un.library_id = ` + t + `.library_id AND un.path = ` + t + `.rel_path
		   AND un.field = '` + FieldSeriesIndex + `' AND un.value = '' AND un.source = '` + SourceEdited + `') ELSE 0 END`
}

// workIDExpr is the SQL of a book's community work id, the key its other
// recordings share (server#241): its recorded match (book_matches: the
// console's match or a match run's), else the work the upcoming releases job
// resolved from its ASIN or ISBN (a non-empty upcoming_owned.work_id) while the
// identifiers it was resolved by (id_key) are still the book's (idKeyExpr), so
// a retag, an ASIN edit or another book at the path holds no stale work until
// the job resolves it again; else empty. t names the books table in the query
// (its alias). Two primary-key reads a row; OtherRecordings finds a work's
// books from the other side, by the work id indexes (idx_book_matches_work,
// idx_upcoming_owned_work).
func workIDExpr(t string) string {
	return `COALESCE(` + matchWorkIDExpr(t) + `, ` + ownedExpr(t, "work_id") + `, '')`
}

// ownedExpr is the SQL of col of book t's upcoming_owned row while it holds a
// work its identifiers still name (workIDExpr's second answer), NULL for none:
// its work_id, or when it was checked (catalog.WorkSources).
func ownedExpr(t, col string) string {
	return `(SELECT wo.` + col + ` FROM upcoming_owned wo WHERE wo.library_id = ` + t + `.library_id AND wo.path = ` + t + `.rel_path
		   AND wo.work_id <> '' AND wo.id_key = ` + idKeyExpr(t) + `)`
}

// matchWorkIDExpr is the SQL of book t's recorded match's work id
// (book_matches), NULL for none: workIDExpr's first answer, which wins over
// whatever its identifiers resolve to.
func matchWorkIDExpr(t string) string {
	return `(SELECT wm.work_id FROM book_matches wm WHERE wm.library_id = ` + t + `.library_id AND wm.path = ` + t + `.rel_path AND wm.work_id <> '')`
}

// sqlSpace is the white space normASINSQL and normISBNSQL trim: every rune
// strings.TrimSpace trims (unicode.IsSpace: ASCII's six, NEL, NBSP and the
// Unicode spaces), so a key never differs from meta.IDKey's by white space.
const sqlSpace = `' ' || char(9, 10, 11, 12, 13, 133, 160, 5760, 8192, 8193, 8194, 8195, 8196,
	8197, 8198, 8199, 8200, 8201, 8202, 8232, 8233, 8239, 8287, 12288)`

// normASINSQL is the SQL of match.NormalizeASIN over col (upper-casing ASCII
// only: a stored ASIN is ten ASCII letters and digits, match.ValidASIN).
func normASINSQL(col string) string { return `UPPER(TRIM(` + col + `, ` + sqlSpace + `))` }

// normISBNSQL is the SQL of match.NormalizeISBN over col (upper-casing ASCII
// only, as normASINSQL).
func normISBNSQL(col string) string {
	return `UPPER(REPLACE(REPLACE(TRIM(` + col + `, ` + sqlSpace + `), '-', ''), ' ', ''))`
}

// idKeyExpr is the SQL of meta.IDKey over the book t's identifiers: the key the
// upcoming releases job stores a resolution under (upcoming_owned.id_key), "a:"
// and the normalized ASIN, else "i:" and the normalized ISBN, else NULL (equal
// to no stored key).
func idKeyExpr(t string) string {
	return `COALESCE('a:' || NULLIF(` + normASINSQL(t+`.asin`) + `, ''), 'i:' || NULLIF(` + normISBNSQL(t+`.isbn`) + `, ''))`
}

// bookDest returns the scan destinations for bookCols, in order, so every query
// selecting bookCols (plain, prefixed or derived) scans it the same way; finish,
// called after the scan, derives the cover fields, the series list, the labels
// and the ebook from the columns behind them (effectiveEbook: a narration EPUB
// only for a caller ctx says sees one).
func bookDest(ctx context.Context, b *Book) (dest []any, finish func()) {
	var more, art, color, attachments, genres, tags, ebookPath, narrationPath string
	var ebookSize, narrationSize int64
	return []any{&b.ID, &b.LibraryID, &b.RelPath, &b.IsFolder, &b.Title, &b.Author,
			&b.Series, &b.SeriesKey, &b.SeriesIndex, &b.SeriesIndexEnd, &more, &b.Narrator, &b.Duration, &b.ASIN, &b.ISBN,
			&b.CoverPath, &b.Format, &b.Codec, &b.Size, &b.MTime, &b.AddedAt, &b.ContentHash,
			&b.Published, &b.HasCover, &art, &color, &attachments,
			&b.Subtitle, &b.Publisher, &b.Language, &b.Abridged, &genres, &tags, &ebookPath, &ebookSize,
			&narrationPath, &narrationSize, &b.WorkID, &b.SeriesUnnumbered},
		func() {
			b.Ebook = effectiveEbook(ebookPath, ebookSize, narrationPath, narrationSize, NarrationEbooksVisible(ctx))
			b.Genres, b.Tags = ParseLabels(genres), ParseLabels(tags)
			b.CoverVersion = CoverVersion(art)
			b.GeneratedParts = sigParts(attachments)
			b.Generated = b.GeneratedParts.Any()
			b.CoverColor, _ = storedCoverColor(art, color)
			if more != "[]" && more != "" { // most books have no list: no parse
				// In a series beyond its main one: the whole list. A list that only
				// repeats the main series (or can't be read) adds none.
				if l := SeriesList(b.mainSeries(), more); len(l) > 1 || (len(l) == 1 && b.Series == "") {
					b.SeriesList = l
				}
			}
		}
}

func scanBook(ctx context.Context, row interface{ Scan(...any) error }) (*Book, error) {
	var b Book
	if err := scanBookInto(ctx, row, &b); err != nil {
		return nil, err
	}
	return &b, nil
}

// bookRows is queryRows' callback for books read for ctx's caller: it scans one
// row of bookCols into b.
func bookRows(ctx context.Context) func(r *sql.Rows, b *Book) error {
	return func(r *sql.Rows, b *Book) error { return scanBookInto(ctx, r, b) }
}

func scanBookInto(ctx context.Context, row interface{ Scan(...any) error }, b *Book) error {
	dest, finish := bookDest(ctx, b)
	if err := row.Scan(dest...); err != nil {
		return err
	}
	finish()
	return nil
}

// GetBookByPath returns a book by its library + relative path, including files
// and chapters. Used by the resolve endpoint to map a browsed path to a book.
func (c *Catalog) GetBookByPath(ctx context.Context, libraryID int64, relPath string) (*Book, error) {
	id, err := bookIDByPath(ctx, c.db, libraryID, relPath)
	if err != nil {
		return nil, err
	}
	return c.GetBook(ctx, id)
}

// GetBookHolding returns the indexed folder book holding relPath below its own
// path: a folder book above relPath one of whose files is relPath or lies under it
// (a part of a folder book; a disc folder of a joined book, or a file in one). The
// innermost such book wins; ErrNotFound when there is none. It answers a path a
// client still holds after a join (a disc folder's) from the index, where
// GetBookByPath, by the book's own path, finds nothing.
func (c *Catalog) GetBookHolding(ctx context.Context, libraryID int64, relPath string) (*Book, error) {
	id, _, err := c.bookHolding(ctx, libraryID, relPath, false)
	if err != nil {
		return nil, err
	}
	return c.GetBook(ctx, id)
}

// holdingFolders is how many folders of a path one of bookHolding's reads
// looks up; a deeper path's next ones are read only while books lie below.
const holdingFolders = 8

// bookHolding is GetBookHolding's lookup: the id and path of the innermost
// indexed folder book holding relPath, ErrNotFound when none does. With
// fileOnly, relPath must be one of the book's files: a folder inside it (a disc
// folder of a joined book) is not held. Its folders are read from the
// library's root down, holdingFolders a read, the next ones only while an
// indexed book lies below the last (none further down can be one otherwise):
// one read for any path as deep as the index, never the square of a deep
// path's length.
func (c *Catalog) bookHolding(ctx context.Context, libraryID int64, relPath string, fileOnly bool) (int64, string, error) {
	held := `f.rel_path = ?`
	heldArgs := []any{relPath}
	if !fileOnly {
		below, belowArgs := belowPathSQL("f.rel_path", relPath)
		held = `(f.rel_path = ? OR ` + below + `)`
		heldArgs = append(heldArgs, belowArgs...)
	}
	var (
		id   int64
		book string
	)
	for end := strings.IndexByte(relPath, '/'); end > 0; {
		var folders []any
		for len(folders) < holdingFolders && end > 0 {
			folders = append(folders, relPath[:end])
			if next := strings.IndexByte(relPath[end+1:], '/'); next >= 0 {
				end += 1 + next
			} else {
				end = -1
			}
		}
		// below: whether a book lies below this read's last folder, asked
		// only when relPath has folders after it.
		below := `0`
		var args []any
		if end > 0 {
			sub, subArgs := belowPathSQL("rel_path", folders[len(folders)-1].(string))
			below = `EXISTS (SELECT 1 FROM books WHERE library_id = ? AND ` + sub + `)`
			args = append(append(args, libraryID), subArgs...)
		}
		args = append(append(append(args, libraryID), folders...), heldArgs...)
		var (
			hid   sql.NullInt64
			hbook sql.NullString
			more  bool
		)
		err := c.db.QueryRowContext(ctx,
			`SELECT h.id, h.rel_path, `+below+` FROM (SELECT 1) LEFT JOIN (
			   SELECT b.id, b.rel_path FROM books b
			    WHERE b.library_id = ? AND b.is_folder = 1 AND b.rel_path IN (`+placeholders(len(folders))+`)
			      AND EXISTS (SELECT 1 FROM book_files f WHERE f.book_id = b.id AND `+held+`)
			    ORDER BY length(b.rel_path) DESC LIMIT 1) h`, args...).Scan(&hid, &hbook, &more)
		if err != nil {
			return 0, "", err
		}
		if hid.Valid {
			id, book = hid.Int64, hbook.String
		}
		if !more {
			break
		}
	}
	if id == 0 {
		return 0, "", ErrNotFound
	}
	return id, book, nil
}

// keyedFolders is the folders above k (a path in NFC, Spelling's key) a book
// holding it can be at, innermost first: every one for a path at most
// holdingFolders deep, else walked down from the library's root up to the
// first that no indexed book lies below in any spelling (by rel_path or by
// path_key, the partial index), one read a level, so as many reads as the
// index is deep, whatever k's length.
func (c *Catalog) keyedFolders(ctx context.Context, libraryID int64, k string) ([]string, error) {
	if strings.Count(k, "/") <= holdingFolders {
		return ancestors(k), nil
	}
	// path_key != '' names the partial index's own condition, so it is used.
	// ?2 and ?3 are belowRange's bounds.
	const below = `SELECT EXISTS (SELECT 1 FROM books WHERE library_id = ?1 AND rel_path >= ?2 AND rel_path < ?3)
	                   OR EXISTS (SELECT 1 FROM books WHERE library_id = ?1 AND path_key >= ?2 AND path_key < ?3
	                                AND path_key != '')`
	var out []string
	for end := strings.IndexByte(k, '/'); end > 0; {
		d := k[:end]
		out = append(out, d)
		var more bool
		lo, hi := belowRange(d)
		if err := c.db.QueryRowContext(ctx, below, libraryID, lo, hi).Scan(&more); err != nil {
			return nil, err
		}
		next := strings.IndexByte(k[end+1:], '/')
		if !more || next < 0 {
			break
		}
		end += 1 + next
	}
	slices.Reverse(out)
	return out, nil
}

// BookPathAt is the path of the indexed book relPath addresses: the book at it,
// else the innermost folder book holding it (GetBookHolding's rule), read from
// the index alone (no on-demand read); ErrNotFound when no book does. Unlike a
// path prefix, it tells a book's own files from those of a book nested in its
// folder ("Series/Book 2/01.m4b" is Book 2's, not Series's), which is how a cast
// token is kept to its one book (api.castOwnBook).
func (c *Catalog) BookPathAt(ctx context.Context, libraryID int64, relPath string) (string, error) {
	return c.bookPathAt(ctx, libraryID, relPath, false)
}

// BookPathOfFile is BookPathAt for a book's own path or one of its files only:
// the book at relPath, else the innermost folder book one of whose files relPath
// is; ErrNotFound for anything else, a folder inside a book (a disc folder of a
// joined book) among them.
func (c *Catalog) BookPathOfFile(ctx context.Context, libraryID int64, relPath string) (string, error) {
	return c.bookPathAt(ctx, libraryID, relPath, true)
}

func (c *Catalog) bookPathAt(ctx context.Context, libraryID int64, relPath string, fileOnly bool) (string, error) {
	_, err := bookIDByPath(ctx, c.db, libraryID, relPath)
	if err == nil {
		return relPath, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return "", err
	}
	_, book, err := c.bookHolding(ctx, libraryID, relPath, fileOnly)
	return book, err
}

// GetBook returns a book by ID including its files, chapters, description and
// match hints, its tags' and its Audiobookshelf hint (which only this
// single-book read loads).
func (c *Catalog) GetBook(ctx context.Context, id int64) (*Book, error) {
	var b Book
	dest, finish := bookDest(ctx, &b)
	err := c.db.QueryRowContext(ctx,
		`SELECT `+bookCols+`, description, chapters_source, tag_asin, tag_isbn, tag_language,
		        COALESCE((SELECT h.asin FROM book_hints h `+bookHintWhere+`), ''),
		        COALESCE((SELECT h.isbn FROM book_hints h `+bookHintWhere+`), '')
		   FROM books WHERE id = ?`, id).
		Scan(append(dest, &b.Description, &b.ChaptersSource, &b.TagASIN, &b.TagISBN, &b.TagLanguage,
			&b.HintASIN, &b.HintISBN)...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	finish()
	if err := c.loadPodcastEpisode(ctx, &b); err != nil {
		return nil, err
	}
	if err := c.loadFiles(ctx, &b); err != nil {
		return nil, err
	}
	if err := c.loadChapters(ctx, &b); err != nil {
		return nil, err
	}
	return &b, nil
}

func (c *Catalog) loadFiles(ctx context.Context, b *Book) error {
	if b.Episode != nil {
		if b.Episode.Downloaded {
			b.Files = append(b.Files, BookFile{RelPath: b.RelPath, Duration: b.Duration, Format: b.Format, Codec: b.Codec, Size: b.Size})
		}
		return nil
	}
	rows, err := c.db.QueryContext(ctx,
		`SELECT rel_path, seq, duration, format, codec, size FROM book_files WHERE book_id = ? ORDER BY seq`, b.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var f BookFile
		if err := rows.Scan(&f.RelPath, &f.Seq, &f.Duration, &f.Format, &f.Codec, &f.Size); err != nil {
			return err
		}
		b.Files = append(b.Files, f)
	}
	return rows.Err()
}

func (c *Catalog) loadChapters(ctx context.Context, b *Book) error {
	rows, err := c.db.QueryContext(ctx,
		`SELECT idx, title, file_index, file_path, start, "end", book_offset
		   FROM chapters WHERE book_id = ? ORDER BY idx`, b.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ch metadata.Chapter
		if err := rows.Scan(&ch.Index, &ch.Title, &ch.FileIndex, &ch.FilePath, &ch.Start, &ch.End, &ch.BookOffset); err != nil {
			return err
		}
		b.Chapters = append(b.Chapters, ch)
	}
	return rows.Err()
}

// ListOptions controls book listing.
type ListOptions struct {
	LibraryID int64
	Author    string // optional: the whole credit, or exactly one person it names (creditFilter)
	Series    string // optional: the main series, or with Memberships one more_series names, in any spelling (seriesFilter)
	// Memberships widens Series to every series a book is in (seriesFilter); a
	// client that places books by series_index alone leaves it off.
	Memberships bool
	Narrator    string // optional, as Author
	// Genre and Tag are optional: the books with that genre / tag, in any case
	// (labelFilters).
	Genre  string
	Tag    string
	Sort   string // "author" (default) | "title" | "recent"
	Limit  int
	Cursor string // opaque keyset cursor from a previous page
	Scope  *Scope // optional access scope; nil = unrestricted (admin/internal)
}

// Page is a page of books plus the cursor for the next page ("" when exhausted).
type Page struct {
	Books      []Book `json:"books"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// sortColumn is the textual column used by a sort's keyset. "recent" orders by
// added_at (filesystem-derived, set by the scanner) so the order is stable across
// re-indexes; id breaks ties.
func sortColumn(sort string) (col string, asc bool) {
	switch sort {
	case "title":
		return "title", true
	case "recent":
		return "added_at", false
	default:
		return "author", true
	}
}

// CountBooksByLibrary returns the number of indexed books per library id. Used
// by the admin stats view; cheap (a single grouped count over the index).
func (c *Catalog) CountBooksByLibrary(ctx context.Context) (map[int64]int, error) {
	rows, err := c.db.QueryContext(ctx,
		`SELECT library_id, COUNT(*) FROM books GROUP BY library_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int{}
	for rows.Next() {
		var libID int64
		var n int
		if err := rows.Scan(&libID, &n); err != nil {
			return nil, err
		}
		out[libID] = n
	}
	return out, rows.Err()
}

// ListBooks returns a page of books using keyset pagination so paging stays
// O(1) regardless of how deep into a large library the caller is.
func (c *Catalog) ListBooks(ctx context.Context, opt ListOptions) (*Page, error) {
	col, asc := sortColumn(opt.Sort)
	if opt.Limit <= 0 || opt.Limit > 200 {
		opt.Limit = 50
	}

	where := []string{"library_id = ?"}
	args := []any{opt.LibraryID}
	if hasFTSPhrase(opt.Author) || hasFTSPhrase(opt.Narrator) || opt.Series != "" || opt.Genre != "" || opt.Tag != "" {
		// The full-text candidates, the series' own index or the labels' drive
		// these filters, not the library index (as in BookFilter.where).
		where[0] = "+library_id = ?"
	}
	if opt.Author != "" {
		cond, a := creditFilter("", "author", opt.Author)
		where, args = append(where, cond), append(args, a...)
	}
	if opt.Series != "" {
		cond, a := seriesFilter("", opt.Series, opt.Memberships)
		where, args = append(where, cond), append(args, a...)
	}
	if opt.Narrator != "" {
		cond, a := creditFilter("", "narrator", opt.Narrator)
		where, args = append(where, cond), append(args, a...)
	}
	labelConds, labelArgs := labelFilters("", opt.LibraryID, opt.Genre, opt.Tag, "")
	where, args = append(where, labelConds...), append(args, labelArgs...)
	// Restrict to the caller's access scope (share path rules), if provided.
	if opt.Scope != nil {
		frag, fargs := pathFilterSQL("rel_path", *opt.Scope)
		where = append(where, frag)
		args = append(args, fargs...)
	}

	cmp, order := ">", "ASC"
	if !asc {
		cmp, order = "<", "DESC"
	}
	if opt.Cursor != "" {
		cval, cid, err := decodeCursor(opt.Cursor)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidCursor, err)
		}
		// sortColumn always yields a non-empty column, so paginate on the
		// (col, id) row-value keyset - index-friendly and stable across ties.
		where = append(where, fmt.Sprintf("(%s, id) %s (?, ?)", col, cmp))
		args = append(args, cval, cid)
	}

	orderBy := col + " " + order + ", id " + order
	query := fmt.Sprintf(`SELECT %s FROM books WHERE %s ORDER BY %s LIMIT ?`,
		bookCols, strings.Join(where, " AND "), orderBy)
	args = append(args, opt.Limit+1) // fetch one extra to detect a next page

	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	page := &Page{}
	for rows.Next() {
		b, err := scanBook(ctx, rows)
		if err != nil {
			return nil, err
		}
		page.Books = append(page.Books, *b)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(page.Books) > opt.Limit {
		page.Books = page.Books[:opt.Limit]
		last := page.Books[len(page.Books)-1]
		page.NextCursor = encodeCursor(sortValue(&last, col), last.ID)
	}
	return page, nil
}

// SeriesPage is one series' first page of books, as ListSeriesBooks returns it:
// the series name plus the Page itself (books, next_cursor), flattened into one
// JSON object.
type SeriesPage struct {
	Name string `json:"name"`
	Page
}

// ListSeriesBooks returns the first page of each named series' books, in the
// order given: for every name exactly the page ListBooks returns for Series =
// name with Memberships (the default author sort, limit clamped the same way),
// so each NextCursor continues on /books?series=<name>&memberships=1 with the
// same limit. Books is an empty list, never nil, for a series with no books in
// scope. An empty name is skipped (an empty Series filters nothing: it would be
// the whole library). One indexed query per name; the caller bounds the names.
func (c *Catalog) ListSeriesBooks(ctx context.Context, libraryID int64, names []string, limit int, scope *Scope) ([]SeriesPage, error) {
	out := make([]SeriesPage, 0, len(names))
	lib, err := c.GetLibrary(ctx, libraryID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if lib != nil && lib.Kind == KindPodcasts {
		for _, name := range names {
			if name != "" {
				out = append(out, SeriesPage{Name: name, Page: Page{Books: []Book{}}})
			}
		}
		return out, nil
	}
	for _, name := range names {
		if name == "" {
			continue
		}
		page, err := c.ListBooks(ctx, ListOptions{
			LibraryID:   libraryID,
			Series:      name,
			Memberships: true,
			Limit:       limit,
			Scope:       scope,
		})
		if err != nil {
			return nil, err
		}
		if page.Books == nil {
			page.Books = []Book{}
		}
		out = append(out, SeriesPage{Name: name, Page: *page})
	}
	return out, nil
}

// RecentBooks returns the most recently added books across the caller's accessible
// libraries (newest first), each restricted to that library's share path rules.
// A single cross-library query - unlike per-library ListBooks - so a client can
// render one merged "recently added" list without fanning out and concatenating.
func (c *Catalog) RecentBooks(ctx context.Context, scopes []Scope, limit int) ([]Book, error) {
	if len(scopes) == 0 {
		return nil, nil
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q, args := recentBooksQuery(scopes, limit)
	rows, err := c.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cands []candidate
	for rows.Next() {
		cand, err := scanCandidate(ctx, rows, len(cands))
		if err != nil {
			return nil, err
		}
		cands = append(cands, cand)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return dedupBooks(cands, limit), nil
}

// recentBooksQuery is RecentBooks' query: newest added first, over-fetched for
// de-dup. One scope walks idx_books_lib_added backwards and stops at the limit.
// Several, ORed in one WHERE, are planned (without statistics) as a MULTI-INDEX
// OR that reads every book in scope, each with its book_files count, into a
// sort, and INDEXED BY idx_books_added walks every newer book outside them too
// (another library's, a podcasts library's episodes, a listener's unshared
// ones). So each scope is an arm limited on its own, the arms are merged and
// limited, and only the rows kept are read whole. A scope, alone or an arm,
// walks the index, except a scope of exactly one path rule: it seeks the path
// and sorts what it holds (recentOrder's "+" hint), since a walk reads the
// whole library when the path holds few or only old books; alone it is still
// an arm, so the sort holds ids, not every row under the path read whole (each
// with its book_files count). Two or more paths SQLite already plans as
// a read of the library, which the walk never exceeds. The kind check is once
// per arm, so a podcasts library's arm reads nothing. Past maxRecentArms scopes
// (a server with more libraries than SQLite takes arms) they go in one ORed
// WHERE after all: the slower plan, never a query SQLite refuses.
func recentBooksQuery(scopes []Scope, limit int) (string, []any) {
	fetch := dedupFetch(limit)
	if (len(scopes) == 1 && !seeksPath(scopes[0])) || len(scopes) > maxRecentArms {
		filter, args := scopesFilterSQL("b.library_id", "b.rel_path", scopes)
		return `SELECT ` + prefixCols("b.") + dedupCols + `
		FROM books b` + dedupJoins + `
		WHERE l.kind = 'books' AND ` + filter + `
		ORDER BY b.added_at DESC, b.id DESC LIMIT ?`, append(args, fetch)
	}
	arms := make([]string, len(scopes))
	var args []any
	for i, s := range scopes {
		filter, fargs := scopesFilterSQL("b.library_id", "b.rel_path", []Scope{s})
		order := recentOrder(s)
		arms[i] = `SELECT * FROM (SELECT b.id, b.added_at FROM books b
			WHERE EXISTS (SELECT 1 FROM libraries WHERE id = ? AND kind = 'books') AND ` + filter + `
			ORDER BY ` + order + ` LIMIT ?)`
		args = append(append(append(args, s.LibraryID), fargs...), fetch)
	}
	// Ordered by r's columns, the merged arms' order needs no sort of its own.
	return `SELECT ` + prefixCols("b.") + dedupCols + `
		FROM (` + strings.Join(arms, " UNION ") + ` ORDER BY added_at DESC, id DESC LIMIT ?) r
		JOIN books b ON b.id = r.id` + dedupJoins + `
		ORDER BY r.added_at DESC, r.id DESC`, append(args, fetch)
}

// maxRecentArms is the most arms recentBooksQuery's UNION may hold: SQLite's
// SQLITE_MAX_COMPOUND_SELECT, 500 by default in both engines.
const maxRecentArms = 500

// recentOrder is the ORDER BY of a recent-shelf arm for scope s
// (recentBooksQuery; one scope of one path rule is an arm even alone): newest
// first along idx_books_lib_added, except for a scope of exactly one path rule,
// whose "+" hint keeps the index order out so the read seeks the path and sorts
// what it holds (S260-RECENT).
func recentOrder(s Scope) string {
	if seeksPath(s) {
		return "+b.added_at DESC, +b.id DESC" // no index order: seek, then sort
	}
	return "b.added_at DESC, b.id DESC"
}

// seeksPath reports whether a recent-shelf read of scope s seeks its path
// rather than walking idx_books_lib_added: a scope of exactly one path rule.
func seeksPath(s Scope) bool { return !s.AllowAll && len(s.Paths) == 1 }

func sortValue(b *Book, col string) string {
	switch col {
	case "title":
		return b.Title
	case "author":
		return b.Author
	case "added_at":
		return b.AddedAt
	default:
		return ""
	}
}

func encodeCursor(val string, id int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte(val + "\x00" + strconv.FormatInt(id, 10)))
}

func decodeCursor(s string) (string, int64, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return "", 0, err
	}
	// Split at the LAST NUL, encodeCursor's exact inverse: the id never holds
	// one, so a sort value that does still round-trips.
	i := bytes.LastIndexByte(raw, 0)
	if i < 0 {
		return "", 0, errors.New("malformed cursor")
	}
	id, err := strconv.ParseInt(string(raw[i+1:]), 10, 64)
	if err != nil {
		return "", 0, err
	}
	return string(raw[:i]), id, nil
}
