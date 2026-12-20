package catalog

import (
	"context"
	"database/sql"
	"errors"
	"path"

	"github.com/kodestar/audiosilo-server/internal/media"
	"github.com/kodestar/audiosilo-server/internal/metadata"
	"github.com/kodestar/audiosilo-server/internal/relpath"
)

// AdminBookDetail is everything the console's book page shows about one book.
type AdminBookDetail struct {
	Book AdminBook `json:"book"`
	// Description is long, so it rides here rather than on every list row.
	Description string                `json:"description"`
	Fields      map[string]FieldValue `json:"fields"`
	Chapters    []AdminChapter        `json:"chapters"`
	Files       []AdminFile           `json:"files"`
	Listeners   []Listener            `json:"listeners"`
	Shares      []BookShare           `json:"shares"`
	Folder      BookFolder            `json:"folder"`
	IndexedAt   string                `json:"indexed_at"`
	// ChapterSource is where Chapters come from now (ChaptersFromFiles,
	// ChaptersFromCommunity, ChaptersFromGenerated or ChaptersFromEdited);
	// ChapterChoice is the admin's choice of it (files or community, never
	// generated or edited), "" when it is left automatic.
	ChapterSource string `json:"chapter_source"`
	ChapterChoice string `json:"chapter_choice"`
	// ChapterEdit is the book's own chapter list made in the console
	// (chapter_edits), applied or dormant, omitted when it has none.
	// ChapterBasis is the files a chapter edit is made on, which a PUT of one
	// sends back (catalog.SaveChapterEdit).
	ChapterEdit  *ChapterEdit `json:"chapter_edit,omitempty"`
	ChapterBasis ChapterBasis `json:"chapter_basis"`
	// DormantRenames are the book's chapter renames (chapter_overrides) that
	// rename no chapter it has now: made for a chapter at a file and start the
	// files no longer have (re-encoded with moved marks, say). Each is kept and
	// applies again if that chapter comes back (server#224). Omitted when there
	// are none, and while an edited list applies (its titles are the edit's, so
	// every rename waits; the edit's own notice says so).
	DormantRenames []DormantRename `json:"dormant_renames,omitempty"`
	// GeneratedChaptersFit: the book has a stored chapters.json (the chapters
	// the Bridge found in the narration) that fits its files as they are now,
	// so it stands in with no choice when the community's don't apply (true
	// while it does; omitted otherwise). The book page offers "Use automatic"
	// over a files choice that keeps it out.
	GeneratedChaptersFit bool `json:"generated_chapters_fit,omitempty"`
	// CommunityChapters is the book's last community chapter check, null when it
	// has none; CommunityChecking is set (by the api) while one is running.
	CommunityChapters *CommunityChapters `json:"community_chapters"`
	CommunityChecking bool               `json:"community_checking"`
	// CommunityCheckFailed is set (by the api) when the book's last check
	// failed: community_chapters is then the one before.
	CommunityCheckFailed bool `json:"community_check_failed,omitempty"`
	// MatchQuery is what the match dialog's search box opens with, set by the api
	// (meta.SearchPrefill: the title and author, or the folders' when the tags
	// look swapped or junk).
	MatchQuery string `json:"match_query"`
	// TitlePosition is the number players read from the book's title while it has
	// none in its series and nobody cleared it, set by the api
	// (meta.BookPosition); omitted for none, and for a book that is a work of the
	// community series by its work id or whole title, which is placed as that work.
	// The book page says so, and offers to clear it (a blank series_index, Book.SeriesUnnumbered).
	TitlePosition int `json:"title_position,omitempty"`
	// SeriesUnnumbered is Book.SeriesUnnumbered, for the api to work
	// TitlePosition out by.
	SeriesUnnumbered bool `json:"-"`
	// WorkID is Book.WorkID, for the same.
	WorkID string `json:"-"`
	// GeneratedDescription is the description the Bridge generated for the book
	// (its .audiosilo/description.json, as stored), omitted when it has none.
	GeneratedDescription *GeneratedDescription `json:"generated_description,omitempty"`
	// CommunityMatch is the book's recorded community match (book_matches),
	// omitted when it has none: the work an admin accepted or a match run
	// applied, with or without an ASIN or ISBN. Its web_url is set by the api.
	CommunityMatch *BookMatch `json:"community_match,omitempty"`
}

// GeneratedDescription is a book's generated description on the console's book
// page: the text, and when it was written (bridge.json's description time;
// omitted when unknown).
type GeneratedDescription struct {
	Text        string `json:"text"`
	GeneratedAt string `json:"generated_at,omitempty"`
}

// DormantRename is a chapter rename waiting for its chapter: the file it is on
// (relative to the book, "" for a single-file book's own file), the chapter's
// start in seconds there, and the title it gives it.
type DormantRename struct {
	File  string  `json:"file"`
	Start float64 `json:"start"`
	Title string  `json:"title"`
}

// AdminChapter is a chapter with its edit state.
type AdminChapter struct {
	Index        int     `json:"index"`
	Title        string  `json:"title"`
	ScannedTitle string  `json:"scanned_title"`
	Edited       bool    `json:"edited"`
	FilePath     string  `json:"file_path"`
	Start        float64 `json:"start"`
	End          float64 `json:"end"`
	BookOffset   float64 `json:"book_offset"`
}

// AdminFile is one audio file of a book. Bitrate is derived (bits per second over
// the file's duration); 0 when the duration is unknown.
type AdminFile struct {
	Path     string  `json:"path"`
	Seq      int     `json:"seq"`
	Duration float64 `json:"duration"`
	Format   string  `json:"format"`
	Codec    string  `json:"codec"`
	Size     int64   `json:"size"`
	Bitrate  int64   `json:"bitrate"`
	// DirectPlayable is media.DirectPlayable for the file (the API adds an
	// MP3 in .mka while it remuxes them): false for one a browser can't play
	// as stored (Opus or FLAC in .mka, ALAC, AC-3), which the console's
	// chapter editor plays through ?transcode=1.
	DirectPlayable bool `json:"direct_playable"`
	// RemuxCached is set by the API on an MP3 in .mka while it remuxes them:
	// whether its remuxed copy is made (api adminRemuxes). Absent on every
	// other file.
	RemuxCached *bool `json:"remux_cached,omitempty"`
}

// Listener is one user's progress on the book.
type Listener struct {
	UserID    int64   `json:"user_id"`
	Username  string  `json:"username"`
	Position  float64 `json:"position"`
	Duration  float64 `json:"duration"`
	Finished  bool    `json:"finished"`
	UpdatedAt string  `json:"updated_at"`
	// StartedAt and FinishedAt are when the user started and finished the book
	// (null when not known), as on GET /admin/users/{id}/progress.
	StartedAt  *string `json:"started_at"`
	FinishedAt *string `json:"finished_at"`
}

// BookShare is a share that includes the book, and the rule that includes it.
type BookShare struct {
	ShareID        int64  `json:"share_id"`
	Name           string `json:"name"`
	Path           string `json:"path"` // the granting rule ("" = whole library)
	WholeLibraryID *int64 `json:"whole_library_id,omitempty"`
}

// BookFolder is the folder whose detection decides the book's shape (the book's
// own folder, or the folder a single-file book sits in) and its override, if any.
type BookFolder struct {
	Path     string `json:"path"`
	Override string `json:"override"` // OverrideBook | OverrideCollection | ""
}

// AdminBookDetail loads the book page for (library, path). ErrNotFound when no
// book is indexed there.
func (c *Catalog) AdminBookDetail(ctx context.Context, libraryID int64, relPath string) (*AdminBookDetail, error) {
	relPath = CleanRelPath(relPath)
	d := &AdminBookDetail{}
	dest, finish := adminBookDest(&d.Book)
	var attachmentsSig string
	err := c.db.QueryRowContext(ctx, `SELECT `+adminBookCols+`, b.description, b.indexed_at, b.attachments_sig, `+unnumberedExpr("b")+`, `+workIDExpr("b")+`
		FROM books b JOIN libraries l ON l.id = b.library_id
		WHERE b.library_id = ? AND b.rel_path = ?`, libraryID, relPath).
		Scan(append(dest, &d.Description, &d.IndexedAt, &attachmentsSig, &d.SeriesUnnumbered, &d.WorkID)...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	finish()
	bookID := d.Book.id

	layers, err := loadLayers(ctx, c.db, bookID)
	if err != nil {
		return nil, err
	}
	d.Fields = layers.resolve()
	d.ChapterSource, d.ChapterChoice = d.Book.ChaptersSource, d.Book.ChapterChoice
	d.GeneratedChaptersFit = d.ChapterSource == ChaptersFromGenerated
	if !d.GeneratedChaptersFit && d.ChapterChoice != "" {
		if d.GeneratedChaptersFit, err = generatedFits(ctx, c.db, bookID); err != nil {
			return nil, err
		}
	}
	if d.ChapterEdit, err = chapterEditOf(ctx, c.db, libraryID, relPath, d.ChapterSource == ChaptersFromEdited); err != nil {
		return nil, err
	}
	if d.CommunityChapters, err = c.GetCommunityChapters(ctx, libraryID, relPath); err != nil {
		return nil, err
	}
	if d.CommunityMatch, err = bookAnchor(ctx, c.db, libraryID, relPath); err != nil {
		return nil, err
	}
	// A rename shows only where it applies: never over an edited list.
	if d.Chapters, err = queryRows(ctx, c.db, func(rows *sql.Rows, ch *AdminChapter) error {
		return rows.Scan(&ch.Index, &ch.Title, &ch.ScannedTitle, &ch.Edited, &ch.FilePath,
			&ch.Start, &ch.End, &ch.BookOffset)
	}, `SELECT chapters.idx, chapters.title, chapters.scanned_title,
	           ? <> '`+ChaptersFromEdited+`' AND EXISTS(SELECT 1 FROM chapter_overrides co WHERE co.library_id = ? AND co.path = ? AND `+chapterOverrideMatch+`),
	           chapters.file_path, chapters.start, chapters."end", chapters.book_offset
	      FROM chapters WHERE chapters.book_id = ? ORDER BY chapters.idx`, d.ChapterSource, libraryID, relPath, bookID); err != nil {
		return nil, err
	}
	if d.ChapterSource != ChaptersFromEdited {
		if d.DormantRenames, err = queryRows(ctx, c.db, func(rows *sql.Rows, r *DormantRename) error {
			var startMS int64
			err := rows.Scan(&r.File, &startMS, &r.Title)
			r.Start = float64(startMS) / 1000
			return err
		}, `SELECT co.file, co.start_ms, co.title FROM chapter_overrides co
		     WHERE co.library_id = ? AND co.path = ?
		       AND NOT EXISTS(SELECT 1 FROM chapters WHERE chapters.book_id = ? AND `+chapterOverrideMatch+`)
		     ORDER BY co.file, co.start_ms`, libraryID, relPath, bookID); err != nil {
			return nil, err
		}
	}
	files := &Book{ID: bookID}
	if err := c.loadFiles(ctx, files); err != nil {
		return nil, err
	}
	d.Files = adminFiles(d.Book, files.Files)
	d.ChapterBasis = basisOf(orOwnFile(files.Files, &Book{RelPath: relPath, IsFolder: d.Book.IsFolder,
		Size: d.Book.Size, Duration: d.Book.Duration}), relPath)
	if d.Listeners, err = queryRows(ctx, c.db, func(rows *sql.Rows, l *Listener) error {
		return rows.Scan(&l.UserID, &l.Username, &l.Position, &l.Duration, &l.Finished, &l.UpdatedAt,
			&l.StartedAt, &l.FinishedAt)
	}, `SELECT p.user_id, u.username, p.position, p.duration, p.finished, p.updated_at,
	           p.started_at, p.finished_at
	      FROM progress p JOIN users u ON u.id = p.user_id
	     WHERE p.library_id = ? AND p.rel_path = ?
	     ORDER BY p.updated_at DESC`, libraryID, relPath); err != nil {
		return nil, err
	}
	if d.Shares, err = c.sharesContaining(ctx, libraryID, relPath); err != nil {
		return nil, err
	}
	d.Folder.Path = relPath
	if !d.Book.IsFolder {
		if d.Folder.Path = path.Dir(relPath); d.Folder.Path == "." {
			d.Folder.Path = ""
		}
	}
	err = c.db.QueryRowContext(ctx,
		`SELECT mode FROM folder_overrides WHERE library_id = ? AND path = ?`, libraryID, d.Folder.Path).
		Scan(&d.Folder.Override)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	// The description and its provenance only, never the characters and recaps,
	// and only for a book whose signature names one (the signature and the row
	// are written together, so one it doesn't name isn't stored).
	if sigParts(attachmentsSig).Description {
		att, err := c.BookAttachments(ctx, bookID, metadata.AttachmentParts{Description: true})
		if err != nil {
			return nil, err
		}
		if att != nil && att.Description != nil {
			d.GeneratedDescription = &GeneratedDescription{Text: att.Description.Text}
			if att.Provenance != nil {
				d.GeneratedDescription.GeneratedAt = att.Provenance.DescriptionAt
			}
		}
	}
	return d, nil
}

// adminFiles lists a book's audio files; a single-file book is its own one file.
func adminFiles(b AdminBook, files []BookFile) []AdminFile {
	if len(files) == 0 {
		files = []BookFile{{RelPath: b.Path, Duration: b.Duration, Format: b.Format, Codec: b.Codec, Size: b.Size}}
	}
	out := make([]AdminFile, 0, len(files))
	for _, f := range files {
		codec := f.Codec
		if codec == "" {
			codec = b.Codec // parts indexed before per-file codecs were recorded
		}
		af := AdminFile{Path: f.RelPath, Seq: f.Seq, Duration: f.Duration, Format: f.Format, Codec: codec, Size: f.Size,
			DirectPlayable: media.DirectPlayable(f.Format, codec)}
		if f.Duration > 0 {
			af.Bitrate = int64(float64(f.Size*8) / f.Duration)
		}
		out = append(out, af)
	}
	return out
}

// sharesContaining returns the shares whose rules include relPath, with the rule
// that does (relpath.Within, the same prefix rule Scope.Allows applies).
func (c *Catalog) sharesContaining(ctx context.Context, libraryID int64, relPath string) ([]BookShare, error) {
	rows, err := c.db.QueryContext(ctx,
		`SELECT s.id, s.name, sp.path, s.whole_library_id
		   FROM share_paths sp JOIN shares s ON s.id = sp.share_id
		  WHERE sp.library_id = ? ORDER BY s.name COLLATE NOCASE, sp.path`, libraryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BookShare{}
	for rows.Next() {
		var s BookShare
		if err := rows.Scan(&s.ShareID, &s.Name, &s.Path, &s.WholeLibraryID); err != nil {
			return nil, err
		}
		if relpath.Within(s.Path, relPath) && (len(out) == 0 || out[len(out)-1].ShareID != s.ShareID) {
			out = append(out, s)
		}
	}
	return out, rows.Err()
}
