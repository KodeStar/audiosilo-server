package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"path"
	"strings"

	"github.com/kodestar/audiosilo-server/internal/metadata"
)

// A book's read-along map (Bridge Phase 3c): the Bridge's .audiosilo/readalong.json,
// where each sentence of the book's ebook is spoken in its audio. The scan stores
// its checked head (book_attachments.readalong, migration 0058: never the
// sections), and hashes the ebook of a book that has one (books.ebook_sha256,
// computed for the ebook_sig in ebook_hashed_sig), so ReadalongState can tell a
// fresh map from one whose ebook or audio changed since it was made.

// The states and stale reasons of Book.readalong.
const (
	ReadalongReady     = "ready"
	ReadalongStale     = "stale"
	ReasonEbookChanged = "ebook_changed"
	ReasonAudioChanged = "audio_changed"
)

// lengthSlackPerFile is how much each file may add to how far two readings of
// one book's length are apart, for a book of many files: a read-along map's
// (sameAudio), a device's (fingerprintSlack) and a saved place's
// (fileRelative, a disc's length). One unchanged MP3 is read
// shorter since FFmpeg 8 (metadata's ffRules), whose length leaves out the LAME
// header's encoder delay and padding: about 0.044 s at 44.1 kHz, 0.05 to 0.12 s
// at 22.05 kHz, up to 0.23 s at 8 to 12 kHz (server#775, server#776).
const lengthSlackPerFile = 0.125

// lengthSlack is how far two readings of files files' length together may be
// apart: floor, or lengthSlackPerFile for each file where that is more.
func lengthSlack(floor float64, files int) float64 {
	return max(floor, lengthSlackPerFile*float64(files))
}

// How far the audio's lengths may differ from the ones a map was made with (the
// index's then) before the map is stale.
const (
	// readalongFileSlack is for one file: past what the padding explains, and
	// far under a trimmed second.
	readalongFileSlack = 0.25
	// A map's times are whole-book seconds, so each file's difference moves
	// every sentence after it: added up they may be readalongBookSlack, or
	// lengthSlackPerFile for each file where that is more: the padding
	// of many files alone passes the first (from about 25 files on at
	// 22.05 kHz, LibriVox's usual rate), and the second is the most it explains
	// from there up (below 16 kHz many files can still pass both). A highlight
	// that runs late beats no read-along until an admin makes it again.
	readalongBookSlack = 2.0
)

// Readalong is a book's read-along map on the wire (Book.readalong: GET
// /libraries/{id}/item and the console's book page only, never a list row;
// omitted when the book has no ebook or no valid map). A ready map carries
// its text coverage and when it was made; a stale one only why.
type Readalong struct {
	State       string   `json:"state"`
	Reason      string   `json:"reason,omitempty"`
	Coverage    *float64 `json:"coverage,omitempty"`
	GeneratedAt string   `json:"generated_at,omitempty"`
}

// ReadalongState is the state of a map with head for a book whose ebook's
// sha256 is ebookSHA256 and whose audio files (book-relative, BookAudioFiles)
// are files: stale (ebook_changed) when the map was made from another ebook,
// stale (audio_changed) when its audio files aren't the book's (another count,
// another set of paths, or lengths too far off: sameAudio), else ready. nil for
// no map. The caller leaves a book with no ebook out before asking (no block at
// all).
func ReadalongState(head *metadata.ReadalongHead, ebookSHA256 string, files []metadata.ReadalongFile) *Readalong {
	if head == nil {
		return nil
	}
	if !strings.EqualFold(head.Ebook.SHA256, ebookSHA256) {
		return &Readalong{State: ReadalongStale, Reason: ReasonEbookChanged}
	}
	if !sameAudio(head.Audio.Files, files) {
		return &Readalong{State: ReadalongStale, Reason: ReasonAudioChanged}
	}
	coverage := head.Coverage.Text
	return &Readalong{State: ReadalongReady, Coverage: &coverage, GeneratedAt: head.GeneratedAt}
}

// sameAudio reports whether a map's audio files are a book's: as many, the
// same paths as a set (each once), each length within readalongFileSlack
// and the differences together within the book's slack.
func sameAudio(mapped, book []metadata.ReadalongFile) bool {
	if len(mapped) != len(book) {
		return false
	}
	lengths := make(map[string]float64, len(book))
	for _, f := range book {
		lengths[f.Path] = f.Duration
	}
	if len(lengths) != len(book) {
		return false
	}
	// The per-file part is added up as the differences are, not multiplied, so
	// rounding never puts files that are each within it past it together.
	drift, perFile := 0.0, 0.0
	for _, f := range mapped {
		// Each matched path leaves the set, so a map naming one twice misses.
		d, ok := lengths[f.Path]
		off := math.Abs(d - f.Duration)
		if !ok || !(off <= readalongFileSlack) {
			return false
		}
		drift += off
		perFile += lengthSlackPerFile
		delete(lengths, f.Path)
	}
	return drift <= max(readalongBookSlack, perFile)
}

// BookAudioFiles is a book's audio files as a read-along map names them: each
// path relative to the book (a folder book's to its folder, a single-file
// book's its base name), with its indexed length. files are the book's files
// (library-relative paths); a book with none (a single-file book) is its own
// one file of length duration.
func BookAudioFiles(bookPath string, folder bool, duration float64, files []BookFile) []metadata.ReadalongFile {
	if len(files) == 0 {
		return []metadata.ReadalongFile{{Path: path.Base(bookPath), Duration: duration}}
	}
	out := make([]metadata.ReadalongFile, len(files))
	for i, f := range files {
		rel := f.RelPath
		if !folder {
			rel = path.Base(rel)
		} else if bookPath != "" && bookPath != "." {
			rel = strings.TrimPrefix(rel, bookPath+"/")
		}
		out[i] = metadata.ReadalongFile{Path: rel, Duration: f.Duration}
	}
	return out
}

// ReadalongIndexed is what the index holds about a book's read-along map: its
// checked head (nil for none or one that failed its checks), the ebook's
// stored sha256 and the signature (EbookSig) of the file it was computed for
// (HashedSig, "" for none). A request compares HashedSig with the file on disk:
// the index's ebook_sig is only as new as the last scan.
type ReadalongIndexed struct {
	Head        *metadata.ReadalongHead
	EbookSHA256 string
	HashedSig   string
	// AttachmentsSig is the book's attachments signature (attachments_sig):
	// Head was read from the map whose metadata.AttachmentSignature it lists.
	AttachmentsSig string
}

// StoredDigest is the stored digest of e's file, for an answer while that file
// can't be looked at: "" when the one stored is of another (by its signature's
// name and size: a real ebook's beside the one made from the narration).
func (x ReadalongIndexed) StoredDigest(e *Ebook) string {
	if strings.HasPrefix(x.HashedSig, fmt.Sprintf("%d:", e.Size)) && strings.HasSuffix(x.HashedSig, ":"+path.Base(e.Path)) {
		return x.EbookSHA256
	}
	return ""
}

// BookReadalongAt is the read-along map the index holds for the book at
// bookPath (its own path). ErrNotFound when no indexed book is there.
func (c *Catalog) BookReadalongAt(ctx context.Context, libraryID int64, bookPath string) (ReadalongIndexed, error) {
	var raw string
	var out ReadalongIndexed
	err := c.db.QueryRowContext(ctx,
		`SELECT COALESCE(a.readalong, ''), b.ebook_sha256, b.ebook_hashed_sig, b.attachments_sig
		   FROM books b LEFT JOIN book_attachments a ON a.book_id = b.id
		  WHERE b.library_id = ? AND b.rel_path = ?`, libraryID, bookPath).Scan(&raw, &out.EbookSHA256, &out.HashedSig, &out.AttachmentsSig)
	if errors.Is(err, sql.ErrNoRows) {
		return ReadalongIndexed{}, ErrNotFound
	}
	if err != nil {
		return ReadalongIndexed{}, err
	}
	out.Head = decodeAttachment[metadata.ReadalongHead](raw)
	return out, nil
}

// EbookDue is a book whose ebook the scan should hash: for its read-along map
// (ReadalongEbooksDue: no digest for the ebook it has now) or for KOReader
// (KosyncEbooksDue: no id for it). Ebook is its real one, else the one made
// from its narration; HashedSig the signature of the file the stored digest
// was computed for ("" for none; ReadalongEbooksDue's only).
type EbookDue struct {
	BookPath  string
	Ebook     Ebook
	IsFolder  bool
	HashedSig string
}

// ReadalongEbooksDue lists the books of a library with a stored read-along map
// and an ebook (effectiveEbookPath: the real one, else the narration EPUB)
// whose digest isn't current (never hashed, or hashed for another file or a
// file that changed since: ebook_hashed_sig != its signature), narrowed to the book at
// bookPath when it isn't "". Only these are hashed: hashing every ebook of a
// library would read it whole over a network share. octet_length reads the
// column's length from the record header, never its value.
func (c *Catalog) ReadalongEbooksDue(ctx context.Context, libraryID int64, bookPath string) ([]EbookDue, error) {
	q := `SELECT b.rel_path, b.ebook_path, b.narration_ebook_path, b.is_folder, b.ebook_hashed_sig
	        FROM book_attachments a JOIN books b ON b.id = a.book_id
	       WHERE b.library_id = ? AND octet_length(a.readalong) > 0 AND ` + effectiveEbookPath("b.") + ` != ''
	         AND b.ebook_hashed_sig != ` + effectiveEbookSig("b.")
	return c.ebooksDue(ctx, q, true, libraryID, bookPath)
}

// ebooksDue runs a due query q (selecting b.rel_path, b.ebook_path,
// b.narration_ebook_path, b.is_folder and, withSig, b.ebook_hashed_sig, with
// the library as its one argument) narrowed to the book at bookPath when it
// isn't "", each row's ebook its effective one.
func (c *Catalog) ebooksDue(ctx context.Context, q string, withSig bool, libraryID int64, bookPath string) ([]EbookDue, error) {
	args := []any{libraryID}
	if bookPath != "" {
		q += ` AND b.rel_path = ?`
		args = append(args, bookPath)
	}
	return queryRows(ctx, c.db, func(rows *sql.Rows, d *EbookDue) error {
		var realPath, narration string
		dest := []any{&d.BookPath, &realPath, &narration, &d.IsFolder}
		if withSig {
			dest = append(dest, &d.HashedSig)
		}
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		d.Ebook = *effectiveEbook(realPath, 0, narration, 0, true) // the WHERE keeps one
		return nil
	}, q, args...)
}

// SetEbookDigest records the sha256 of the book at bookPath's ebook (ebookPath),
// computed for the file whose signature (EbookSig) is sig, only while the row
// still names that ebook (effectiveEbookPath = ebookPath: a real ebook arriving
// meanwhile is another) and still holds the digest the
// caller found stale (ebook_hashed_sig = was, ReadalongIndexed.HashedSig or
// EbookDue.HashedSig as read before hashing): a slow hash of an older file
// never overwrites a digest another caller recorded meanwhile, of the newer one.
// A false result means the compare-and-set missed.
// The digest is stored with its signature, so it is current only for that
// file: for the index once a scan records the same ebook_sig (a request may
// record one for a file on disk newer than the last scan), for a request while
// the file on disk still has it.
func (c *Catalog) SetEbookDigest(ctx context.Context, libraryID int64, bookPath, ebookPath, was, sig, sha256 string) (bool, error) {
	result, err := c.db.ExecContext(ctx,
		`UPDATE books SET ebook_sha256 = ?, ebook_hashed_sig = ?
		  WHERE library_id = ? AND rel_path = ? AND `+effectiveEbookPath("")+` = ? AND ebook_hashed_sig = ?`,
		sha256, sig, libraryID, bookPath, ebookPath, was)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n != 0, err
}
