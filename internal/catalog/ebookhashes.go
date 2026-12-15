package catalog

import (
	"context"
	"database/sql"
	"time"
)

// KOReader's document ids (KOReader sync, migration 0102): KOReader keys a
// place on a partial MD5 of the EPUB file it opened (epubpos.PartialMD5, its
// "binary" method), so the server keeps, by the book's path, the id of each
// file that has been the book's ebook (its real one, else the EPUB the Bridge
// made from its narration). The scan's post-pass hashes a book whose ebook has
// no row for its signature now (KosyncEbooksDue, library hashKosyncEbooks);
// a replaced ebook keeps its old rows (the newest keepEbookHashes a book), so
// a device holding an older copy still finds the book; a move carries them
// (moveEbookHashes); a book gone keeps them for ebookHashOrphanAge
// (PruneEbookHashes). No content cache reads them: user-state writes.

const (
	// ebookHashSource is ebook_hashes.source for a real ebook's id (a narration
	// EPUB's is EbookFromTranscript).
	ebookHashSource = "ebook"
	// keepEbookHashes is how many ids a book keeps, the newest.
	keepEbookHashes = 8
	// ebookHashOrphanAge is how long the ids of a book no longer indexed stay.
	ebookHashOrphanAge = 90 * 24 * time.Hour
)

// EbookHashMatch is a book whose effective ebook has (or had) the KOReader
// partial MD5 asked about (ebook_hashes). Current is false for a superseded
// hash (the ebook was replaced since); LastSeen is when a scan last saw it.
type EbookHashMatch struct {
	LibraryID int64
	BookPath  string
	Current   bool
	LastSeen  string
}

// BooksByEbookHash returns the books whose ebook hashes to md5 (KOReader's
// binary document id): only books that exist and have an effective ebook
// visible under ctx's narration gate (NarrationEbooksVisible). A caller who
// doesn't see narration EPUBs is matched by a real ebook's id only. Current
// ones first, then the newest LastSeen, then by library and path.
func (c *Catalog) BooksByEbookHash(ctx context.Context, md5 string) ([]EbookHashMatch, error) {
	q := `SELECT h.library_id, h.rel_path, h.sig = ` + effectiveEbookSig("b.") + ` AS current, h.last_seen
	        FROM ebook_hashes h JOIN books b ON b.library_id = h.library_id AND b.rel_path = h.rel_path
	       WHERE h.md5 = ? AND ` + effectiveEbookPath("b.") + ` != ''`
	if !NarrationEbooksVisible(ctx) {
		q += ` AND b.ebook_path != '' AND h.source != '` + EbookFromTranscript + `'`
	}
	q += ` ORDER BY current DESC, h.last_seen DESC, h.library_id, h.rel_path`
	return queryRows(ctx, c.db, func(rows *sql.Rows, m *EbookHashMatch) error {
		return rows.Scan(&m.LibraryID, &m.BookPath, &m.Current, &m.LastSeen)
	}, q, md5)
}

// KosyncEbooksDue lists the books of a library whose ebook (effectiveEbookPath:
// the real one, else the narration EPUB) has no KOReader id recorded for the
// file it is now (no ebook_hashes row with its signature): every ebook after
// the upgrade, then a new or changed one. Narrowed to the book at bookPath
// when it isn't "". HashedSig is unused.
func (c *Catalog) KosyncEbooksDue(ctx context.Context, libraryID int64, bookPath string) ([]EbookDue, error) {
	q := `SELECT b.rel_path, b.ebook_path, b.narration_ebook_path, b.is_folder FROM books b
	       WHERE b.library_id = ? AND ` + effectiveEbookPath("b.") + ` != ''
	         AND NOT EXISTS(SELECT 1 FROM ebook_hashes h
	                         WHERE h.library_id = b.library_id AND h.rel_path = b.rel_path
	                           AND h.sig = ` + effectiveEbookSig("b.") + `)`
	args := []any{libraryID}
	if bookPath != "" {
		q += ` AND b.rel_path = ?`
		args = append(args, bookPath)
	}
	return queryRows(ctx, c.db, func(rows *sql.Rows, d *EbookDue) error {
		var realPath, narration string
		if err := rows.Scan(&d.BookPath, &realPath, &narration, &d.IsFolder); err != nil {
			return err
		}
		d.Ebook = *effectiveEbook(realPath, 0, narration, 0, true) // the WHERE keeps one
		return nil
	}, q, args...)
}

// RecordEbookHash records md5, the KOReader id of the book at bookPath's ebook
// (ebook: its real one, or one made from the narration), computed from the
// file whose signature (EbookSig) is sig: a new id is added, a known one takes
// the signature and is seen now. A book keeps its newest keepEbookHashes ids.
// Nothing is recorded for a book no longer indexed. An id of a file replaced
// while it was hashed is recorded all the same: it was the book's, and is not
// current (its signature isn't the book's now).
func (c *Catalog) RecordEbookHash(ctx context.Context, libraryID int64, bookPath string, ebook Ebook, md5, sig string) error {
	source := ebookHashSource
	if ebook.Narration() {
		source = EbookFromTranscript
	}
	return c.db.WithUserStateTx(ctx, "RecordEbookHash", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO ebook_hashes(library_id, rel_path, md5, sig, source, first_seen, last_seen)
			 SELECT ?1, ?2, ?3, ?4, ?5, ?6, ?6
			  WHERE EXISTS(SELECT 1 FROM books WHERE library_id = ?1 AND rel_path = ?2)
			 ON CONFLICT(library_id, rel_path, md5) DO UPDATE SET
			     sig = excluded.sig, source = excluded.source, last_seen = excluded.last_seen`,
			libraryID, bookPath, md5, sig, source, c.stamp()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`DELETE FROM ebook_hashes WHERE library_id = ?1 AND rel_path = ?2 AND md5 NOT IN (
			     SELECT md5 FROM ebook_hashes WHERE library_id = ?1 AND rel_path = ?2
			      ORDER BY last_seen DESC, first_seen DESC, md5 LIMIT ?3)`,
			libraryID, bookPath, keepEbookHashes)
		return err
	})
}

// PruneEbookHashes drops the KOReader ids of a library's paths where no book
// is indexed, last seen over ebookHashOrphanAge ago, and reports how many.
func (c *Catalog) PruneEbookHashes(ctx context.Context, libraryID int64) (int64, error) {
	res, err := c.db.ExecUserState(ctx,
		`DELETE FROM ebook_hashes WHERE library_id = ? AND last_seen < ?
		   AND NOT EXISTS(SELECT 1 FROM books b WHERE b.library_id = ebook_hashes.library_id
		                                          AND b.rel_path = ebook_hashes.rel_path)`,
		libraryID, formatSessionTime(c.now().Add(-ebookHashOrphanAge)))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// moveEbookHashes carries the KOReader ids of the book at oldPath to newPath,
// inside tx (moveBookState): the moved book is still the book a device's copy
// was synced with. They go as one set: when the moved book has any, those a
// path's earlier book left at newPath are dropped first.
func moveEbookHashes(ctx context.Context, tx *sql.Tx, libraryID int64, oldPath, newPath string) error {
	var has bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ebook_hashes WHERE library_id = ? AND rel_path = ?)`,
		libraryID, oldPath).Scan(&has); err != nil || !has {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM ebook_hashes WHERE library_id = ? AND rel_path = ?`,
		libraryID, newPath); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE ebook_hashes SET rel_path = ? WHERE library_id = ? AND rel_path = ?`,
		newPath, libraryID, oldPath)
	return err
}
