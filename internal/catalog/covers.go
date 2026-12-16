package catalog

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// MaxCoverBytes caps a custom cover upload. A cover is shown at most a few hundred
// pixels wide; 5 MiB is generous for that and keeps a row from bloating the DB.
const MaxCoverBytes = 5 << 20

// Why a cover upload is refused.
var (
	ErrUnsupportedImage = errors.New("a cover must be a JPEG, PNG or WebP image")
	ErrCoverTooLarge    = errors.New("the cover image is too large")
)

// ErrCoverSuperseded marks a conditional cover write (SetCoverIf) whose book is no
// longer the one the cover was planned for: it has a cover now (an upload, or art
// a scan found), or another community match, ASIN or ISBN (a match accepted by
// hand, an Unlink made while the cover was fetched); for SetCoverIfVersion, a
// cover other than the one the caller saw. Nothing is written.
var ErrCoverSuperseded = errors.New("the book changed since its cover was planned")

// CoverExpect is the book a match run planned a community cover for: its
// recorded community match (work and recording, "" for none) and its ASIN and
// ISBN once the apply's edit is in (in stored form, CleanOverride; "" for none).
type CoverExpect struct {
	WorkID, RecordingID, ASIN, ISBN string
}

// coverTypes are the image types a custom cover may be. The type is sniffed from
// the bytes, never taken from the uploader, because it is served back as the
// cover's Content-Type (so no SVG, no HTML).
var coverTypes = map[string]bool{"image/jpeg": true, "image/png": true, "image/webp": true}

// SetCover stores a custom cover for an indexed book, replacing any earlier one,
// and moves the book's cover art (and so its cover_version) to it at once, so a
// client sees the change on its next book fetch rather than when a cached cover
// expires. source says where the image came from: SourceEdited (an upload, also
// for "") or SourceCommunity (a community match's, which ClearCommunityMatches
// removes).
// ErrNotFound when no book is indexed at the path; ErrUnsupportedImage or
// ErrCoverTooLarge when the image is refused.
func (c *Catalog) SetCover(ctx context.Context, libraryID int64, path string, data []byte, userID int64, source string) error {
	return c.SetCoverIf(ctx, libraryID, path, data, userID, source, nil)
}

// SetCoverIf is SetCover, written only while the book is still as expect says
// (nil = always, SetCover): it has no cover (no custom cover and no art of its
// own, as the apply's plan found it), its recorded community match is expect's
// and its ASIN and ISBN are (CoverExpected). Checked in the write's own
// transaction, so nothing that changes the book can land between the check and
// the write; ErrCoverSuperseded, writing nothing, when it isn't. A bulk match
// run's apply (matchrun.CoverSaver) writes its cover this way: the fetch can take
// a while, and must never put a community cover over an admin's upload or art
// found meanwhile, or onto a book matched again or unlinked meanwhile.
func (c *Catalog) SetCoverIf(ctx context.Context, libraryID int64, path string, data []byte, userID int64, source string, expect *CoverExpect) error {
	return c.setCover(ctx, libraryID, path, data, userID, source, func(tx *sql.Tx, path string) error {
		if expect != nil {
			return coverExpected(ctx, tx, libraryID, path, *expect)
		}
		_, err := bookIDByPath(ctx, tx, libraryID, path)
		return err
	})
}

// SetCoverIfVersion is SetCover, written only while the book's cover is still
// the one at version (its Book.CoverVersion, which a book with no cover has
// too): checked in the write's own transaction, ErrCoverSuperseded, writing
// nothing, when it isn't.
// The match dialog's cover tick writes this way with the version its proposal
// saw (MatchState.CoverVersion), so an admin taking a community cover over
// whatever the book has never replaces one uploaded, or found by a scan, since.
func (c *Catalog) SetCoverIfVersion(ctx context.Context, libraryID int64, path string, data []byte, userID int64, source, version string) error {
	return c.setCover(ctx, libraryID, path, data, userID, source, func(tx *sql.Tx, path string) error {
		var art string
		err := tx.QueryRowContext(ctx, `SELECT cover_art FROM books WHERE library_id = ? AND rel_path = ?`,
			libraryID, path).Scan(&art)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrNotFound
		case err != nil:
			return err
		case CoverVersion(art) != version:
			return ErrCoverSuperseded
		}
		return nil
	})
}

// setCover is SetCover's write once check (given the write's transaction and
// the clean path) has passed: ErrNotFound for no book indexed at the path is
// check's to return.
func (c *Catalog) setCover(ctx context.Context, libraryID int64, path string, data []byte, userID int64, source string,
	check func(tx *sql.Tx, path string) error) error {
	source, err := normalizeSource(source)
	if err != nil {
		return err
	}
	if len(data) > MaxCoverBytes {
		return ErrCoverTooLarge
	}
	mime := http.DetectContentType(data)
	if !coverTypes[mime] {
		return ErrUnsupportedImage
	}
	path = CleanRelPath(path)
	if err := c.db.WithTx(ctx, "SetCover", func(tx *sql.Tx) error {
		if err := check(tx, path); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO book_covers(library_id, path, mime, data, updated_by, updated_at, source) VALUES(?,?,?,?,?,?,?)
			 ON CONFLICT(library_id, path) DO UPDATE SET
			     mime = excluded.mime, data = excluded.data, updated_by = excluded.updated_by,
			     updated_at = excluded.updated_at, source = excluded.source`,
			libraryID, path, mime, data, nullableID(userID), c.ts(), source); err != nil {
			return err
		}
		return refreshCoverArt(ctx, tx, libraryID, path)
	}); err != nil {
		return err
	}
	c.changed()
	return nil
}

// CoverExpected reports whether the book at path is still as expect says
// (SetCoverIf's condition) without writing: nil when it is, ErrCoverSuperseded
// when it isn't, ErrNotFound when no book is indexed there. A match run's cover
// saver asks it before fetching, so a book that changed costs no fetch.
func (c *Catalog) CoverExpected(ctx context.Context, libraryID int64, path string, expect CoverExpect) error {
	return coverExpected(ctx, c.db, libraryID, CleanRelPath(path), expect)
}

// coverExpected is CoverExpected through q (the write's transaction for
// SetCoverIf), path clean. Any cover the book has now (hasCoverExpr: a custom
// one, or art a scan found since) supersedes it, as the plan never puts a cover
// over one (matchrun.Plan). The ASIN and ISBN are the books row's, which
// refreshEffective keeps equal to the resolved values BookMatchState reads, in
// stored form.
func coverExpected(ctx context.Context, q querier, libraryID int64, path string, want CoverExpect) error {
	var (
		hasCover                    bool
		work, recording, asin, isbn string
	)
	err := q.QueryRowContext(ctx,
		`SELECT `+hasCoverExpr+`, COALESCE(bm.work_id, ''), COALESCE(bm.recording_id, ''), b.asin, b.isbn
		   FROM books b`+bookMatchJoin+`
		  WHERE b.library_id = ? AND b.rel_path = ?`,
		libraryID, path).Scan(&hasCover, &work, &recording, &asin, &isbn)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if hasCover || work != want.WorkID || recording != want.RecordingID ||
		CleanOverride(FieldASIN, asin) != want.ASIN || CleanOverride(FieldISBN, isbn) != want.ISBN {
		return ErrCoverSuperseded
	}
	return nil
}

// coverArtSQL is a books row's cover art identity: "c" and its custom cover's
// updated_at (CustomArtVersion) when it has one, else the art file's own version
// (FileArtVersion: its kind, size and mtime, what a thumbnail of it is cached
// under), which the scan reads when it indexes the book and a thumbnail records
// (RecordCoverColors). A refresh that has no reading of the file (a custom cover
// set, removed or moved, a join) keeps the identity the row holds, unless it is
// a custom cover's: a file version, or an "f" form, whose " c..." suffix a later
// refresh must not drop (back to the identity the row had before the custom
// cover, for what may since be other art). A row with neither (the custom cover
// just removed, a row indexed without a reading of the file) takes "f" and the
// index's mtime, size and sidecar path, plus the custom cover's identity it
// replaces, so the form never repeats an identity the row had for other art.
// Migration 0023 backfilled the "f" form alone.
const coverArtSQL = `COALESCE(
	(SELECT 'c' || cv.updated_at FROM book_covers cv
	  WHERE cv.library_id = books.library_id AND cv.path = books.rel_path),
	NULLIF(?1, ''),
	CASE WHEN ?2 AND books.cover_art <> '' AND books.cover_art NOT GLOB 'c*' THEN books.cover_art END,
	'f' || books.mtime || ' ' || books.size || ' ' || books.cover_path ||
	  CASE WHEN books.cover_art GLOB 'c*' THEN ' ' || books.cover_art ELSE '' END)`

// refreshCoverArt recomputes books.cover_art for the book at path (if one is
// indexed there), after anything coverArtSQL reads has changed but not the art
// file: an identity the row holds stays, unless it is a custom cover's.
func refreshCoverArt(ctx context.Context, tx *sql.Tx, libraryID int64, path string) error {
	return writeCoverArt(ctx, tx, libraryID, path, "", true)
}

// writeCoverArt sets books.cover_art for the book at path by coverArtSQL, with
// scanned the scan's reading of its art file ("" for none) and keep whether the
// identity the row holds (any but a custom cover's) stands in for a missing
// reading. Art that is the
// same as before keeps its identity, so its colour (tagged with its
// cover_version) still holds.
func writeCoverArt(ctx context.Context, tx *sql.Tx, libraryID int64, path, scanned string, keep bool) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE books SET cover_art = `+coverArtSQL+` WHERE library_id = ?3 AND rel_path = ?4`,
		scanned, keep, libraryID, path)
	return err
}

// Art file kinds (FileArtVersion): a sidecar image beside the audio, or the art
// embedded in the book's first audio file.
const (
	ArtSidecar  = "s"
	ArtEmbedded = "e"
)

// FileArtVersion is the version of cover art read from a file of kind
// (ArtSidecar, ArtEmbedded) with the given size and modification time: what a
// thumbnail of it is cached under and the book's cover art identity once it is
// read, so a file replaced in place gets a new one. The scan and the cover
// handler both name file art by it.
func FileArtVersion(kind string, size int64, mtime time.Time) string {
	return kind + strconv.FormatInt(size, 10) + "-" + strconv.FormatInt(mtime.UnixNano(), 10)
}

// CustomCover is an uploaded cover image. Data is nil from CoverInfo.
type CustomCover struct {
	Data      []byte
	MIME      string
	UpdatedAt string // RFC3339Nano
}

// A custom cover is durable path-keyed state, so it outlives its book being pruned
// (and returns with it), but it is served only while a book is indexed at the path:
// a vanished book has no cover, custom or not.
const coverIndexedJoin = ` FROM book_covers cv
	JOIN books b ON b.library_id = cv.library_id AND b.rel_path = cv.path
	WHERE cv.library_id = ? AND cv.path = ?`

// CoverInfo returns a book path's custom cover without its image bytes, so a
// conditional request can be answered without reading the blob. ErrNotFound when
// the path has none, or no book is indexed there.
func (c *Catalog) CoverInfo(ctx context.Context, libraryID int64, path string) (*CustomCover, error) {
	var cv CustomCover
	err := c.db.QueryRowContext(ctx, `SELECT cv.mime, cv.updated_at`+coverIndexedJoin,
		libraryID, CleanRelPath(path)).Scan(&cv.MIME, &cv.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &cv, nil
}

// Cover returns a book path's custom cover with its image, or ErrNotFound (as
// CoverInfo).
func (c *Catalog) Cover(ctx context.Context, libraryID int64, path string) (*CustomCover, error) {
	var cv CustomCover
	err := c.db.QueryRowContext(ctx, `SELECT cv.data, cv.mime, cv.updated_at`+coverIndexedJoin,
		libraryID, CleanRelPath(path)).Scan(&cv.Data, &cv.MIME, &cv.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &cv, nil
}

// DeleteCover removes a book path's custom cover (back to its own art, under a
// cover_version the row never had: coverArtSQL; the art's own version comes
// back once a scan or a thumbnail reads the file). Removing a cover that isn't
// there is not an error.
func (c *Catalog) DeleteCover(ctx context.Context, libraryID int64, path string) error {
	path = CleanRelPath(path)
	removed := false
	if err := c.db.WithTx(ctx, "DeleteCover", func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`DELETE FROM book_covers WHERE library_id = ? AND path = ?`, libraryID, path)
		if err != nil {
			return err
		}
		// Only a removed custom cover changes the art: with none to remove, the
		// book keeps its identity (and its colour), which may already be its
		// image's own version from a thumbnail rather than the index form.
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		removed = true
		return refreshCoverArt(ctx, tx, libraryID, path)
	}); err != nil {
		return err
	}
	if removed {
		c.changed()
	}
	return nil
}

// CoverSource is where an indexed book's cover is read from, without reading it:
// its custom cover's stamp, else its sidecar image, else the art embedded in its
// first audio file (the order GET /libraries/{id}/cover serves them in). Paths
// are library-relative.
type CoverSource struct {
	CustomAt  string // updated_at of the custom cover; "" = none
	CoverPath string // the sidecar image the scanner recorded; "" = none
	AudioPath string // the audio file whose embedded art is the fallback
	// Art is the book's cover art identity (books.cover_art), what a colour read
	// from a thumbnail is recorded against (CoverColorRecord); Colored is whether
	// the book holds a colour for that identity already (a thumbnail also checks
	// the identity is still its art's version).
	Art     string
	Colored bool
}

// ArtFiles is the book's own art (no custom cover) as a CoverSource: its sidecar
// image and the audio file embedded art is read from.
func (b *Book) ArtFiles() CoverSource {
	audio := b.RelPath
	if b.IsFolder && len(b.Files) > 0 {
		audio = b.Files[0].RelPath
	}
	return CoverSource{CoverPath: b.CoverPath, AudioPath: audio}
}

const coverSourceCols = `COALESCE(cv.updated_at, ''), b.cover_path,
       CASE WHEN b.is_folder THEN COALESCE(
         (SELECT bf.rel_path FROM book_files bf WHERE bf.book_id = b.id ORDER BY bf.seq LIMIT 1),
         b.rel_path) ELSE b.rel_path END, b.cover_art`

const coverSourceJoin = ` LEFT JOIN book_covers cv ON cv.library_id = b.library_id AND cv.path = b.rel_path `

// CoverSources resolves the cover source of each book indexed at one of paths in
// a library, in one query (a page of cover thumbnails). A path with no indexed
// book is absent from the map. Paths match exactly, as stored.
func (c *Catalog) CoverSources(ctx context.Context, libraryID int64, paths []string) (map[string]CoverSource, error) {
	out := make(map[string]CoverSource, len(paths))
	if len(paths) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(paths)+1)
	args = append(args, libraryID)
	for _, p := range paths {
		args = append(args, p)
	}
	rows, err := c.db.QueryContext(ctx, `
		SELECT b.rel_path, `+coverSourceCols+`, b.cover_color
		  FROM books b`+coverSourceJoin+`
		 WHERE b.library_id = ? AND b.rel_path IN (`+placeholders(len(paths))+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var path, color string
		var src CoverSource
		if err := rows.Scan(&path, &src.CustomAt, &src.CoverPath, &src.AudioPath, &src.Art, &color); err != nil {
			return nil, err
		}
		cc, _ := storedCoverColor(src.Art, color)
		src.Colored = cc != nil
		out[path] = src
	}
	return out, rows.Err()
}

// CustomArtVersion is the art version of a custom cover stored at stamp (its
// updated_at): what thumbnails of it are cached under, and its cover art identity
// (coverArtSQL). File art is versioned by the reader of the file (its size and
// mtime).
func CustomArtVersion(stamp string) string { return "c" + stamp }

// CoverVersion is the opaque cover_version token for a cover art identity or art
// version: a short hash, so the wire carries no stamp, size or path detail. ""
// for "".
func CoverVersion(art string) string {
	if art == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(art))
	return hex.EncodeToString(sum[:])[:10]
}

// CoverColorRecord is a colour read from a thumbnail of a book's cover: Art is
// the book's cover art identity (CoverSource.Art) when its source was read, and
// Version the version of the art the thumbnail was made of (CustomArtVersion, or
// its file's size and mtime), which becomes the book's identity with the colour.
type CoverColorRecord struct {
	LibraryID int64
	Path      string
	Art       string
	Version   string
	Color     CoverColor
}

// RecordCoverColors stores thumbnails' colours on their books, in one
// transaction, moving each book's cover art identity to the version of the art
// read (so its cover_version moves with an image replaced in place). Each is
// compare-and-set on the identity it was read under: a book whose art has moved
// on since (a custom cover set or removed, a re-index) keeps what it has, so a
// slow thumbnail of old art never lands on new art. A zero Color records that
// the art has no colour to read (no art, or none that decodes), so the background
// pass doesn't read it again until it changes.
func (c *Catalog) RecordCoverColors(ctx context.Context, recs []CoverColorRecord) error {
	if len(recs) == 0 {
		return nil
	}
	return c.db.WithTx(ctx, "RecordCoverColors", func(tx *sql.Tx) error {
		for _, r := range recs {
			art := cmp.Or(r.Version, r.Art)
			// Setting cover_color_art here, not leaving it to 0094's trigger for
			// older writers, keeps the trigger's WHEN false: no nested UPDATE.
			if _, err := tx.ExecContext(ctx,
				`UPDATE books SET cover_art = ?1, cover_color = ?2, cover_color_art = NULLIF(?1, '')
				  WHERE library_id = ?3 AND rel_path = ?4 AND cover_art = ?5`,
				art, encodeCoverColor(CoverVersion(art), r.Color), r.LibraryID, r.Path, r.Art); err != nil {
				return err
			}
		}
		return nil
	})
}

// BackfillCoverColorArt verifies the version tags written before migration
// 0094. A tag alone is a completed read too. The marker and the verified art
// identities commit together so an interrupted start can retry.
func (c *Catalog) BackfillCoverColorArt(ctx context.Context) error {
	const marker = "backfill_cover_color_art_0094"
	if pending, err := getServerState[bool](ctx, c.db, marker); err != nil || !pending {
		return err
	}
	return c.db.WithTx(ctx, "BackfillCoverColorArt", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE books SET cover_color_art = cover_art
			WHERE cover_color_art IS NULL AND cover_color <> '' AND cover_color_current(cover_art, cover_color)`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM server_state WHERE key = ?`, marker)
		return err
	})
}

// CoverColorDue is a book that may have cover art but holds no colour for it
// (CoverColorsDue), with where its cover comes from.
type CoverColorDue struct {
	Ref
	Source CoverSource
	id     int64
}

// The partial index skips current readings. A stale pre-0094 tag has no
// recoverable raw identity. If that art returns before the next read, its tag
// still counts, using the same check as a book page.
const coverColorsDueSQL = `SELECT b.id, b.library_id, b.rel_path, ` + coverSourceCols + `
    FROM books b` + coverSourceJoin + `
    WHERE b.cover_color_art IS NOT b.cover_art AND b.id > ? AND ` + inBookLibrary + `
      AND (COALESCE(b.has_cover, 1) = 1 OR cv.path IS NOT NULL)
      AND (b.cover_color_art IS NOT NULL OR b.cover_color = '' OR NOT cover_color_current(b.cover_art, b.cover_color))
    ORDER BY b.id LIMIT ?`

// CoverColorsDue lists up to limit books after afterID that may have art and
// have no reading for it. next is the id to continue after, or zero at the end.
func (c *Catalog) CoverColorsDue(ctx context.Context, afterID int64, limit int) ([]CoverColorDue, int64, error) {
	due, err := queryRows(ctx, c.db, func(rows *sql.Rows, d *CoverColorDue) error {
		return rows.Scan(&d.id, &d.LibraryID, &d.Path, &d.Source.CustomAt, &d.Source.CoverPath, &d.Source.AudioPath, &d.Source.Art)
	}, coverColorsDueSQL, afterID, limit+1)
	if err != nil {
		return nil, 0, err
	}
	due, next := keysetPage(due, limit, func(d CoverColorDue) int64 { return d.id })
	return due, next, nil
}

// encodeCoverColor is a colour as books.cover_color stores it, tagged with the
// cover_version it was read for: "version bg" or "version bg accent on_accent"
// (space-separated), or "version" alone for art read and found to have no colour
// (a zero cc: no art, or none that decodes).
func encodeCoverColor(version string, cc CoverColor) string {
	s := version
	if cc.Bg != "" {
		s += " " + cc.Bg
	}
	if cc.Accent != "" {
		s += " " + cc.Accent + " " + cc.OnAccent
	}
	return s
}

// storedCoverColor reads a book's stored colour (books.cover_color, as
// encodeCoverColor writes it) for its cover art identity (books.cover_art): ok
// when one was read for that art, with the colour, or nil when the art has none;
// not ok when nothing was read for it (a colour read for other art doesn't count).
func storedCoverColor(art, color string) (cc *CoverColor, ok bool) {
	version := CoverVersion(art)
	parts := strings.Fields(color)
	if version == "" || len(parts) == 0 || parts[0] != version {
		return nil, false
	}
	if len(parts) == 1 {
		return nil, true
	}
	cc = &CoverColor{Bg: parts[1]}
	if len(parts) == 4 {
		cc.Accent, cc.OnAccent = parts[2], parts[3]
	}
	return cc, true
}
