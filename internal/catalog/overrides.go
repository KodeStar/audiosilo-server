package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kodestar/audiosilo-server/internal/metadata"
	"github.com/kodestar/audiosilo-server/pkg/match"
)

// Metadata overrides: an admin's edits to a book, stored path-keyed in
// book_overrides / chapter_overrides (no FK to the rebuildable index) and layered
// onto the books row. A books row always holds the EFFECTIVE values - what the scan
// found (the `scanned` column, then an Audiobookshelf metadata.json's values:
// abs_file), then any enrichment (asin/isbn), then any overrides -
// so every reader (players, search, export) sees edited values with no join.
// refreshEffective is the one place that layering happens; UpsertBook runs it in the
// same transaction as the scan's write, which is what makes an override a lock: a
// rescan rewrites the scanned values and immediately re-applies the edit.

// Overridable book fields (the wire names the console uses).
const (
	FieldTitle       = "title"
	FieldSubtitle    = "subtitle"
	FieldAuthor      = "author"
	FieldNarrator    = "narrator"
	FieldSeries      = "series"
	FieldSeriesIndex = "series_index"
	FieldPublished   = "published"
	FieldPublisher   = "publisher"
	FieldLanguage    = "language"
	// FieldAbridged is "true", "false", or "" when unknown (books.abridged NULL).
	FieldAbridged    = "abridged"
	FieldDescription = "description"
	FieldASIN        = "asin"
	FieldISBN        = "isbn"
)

// OverrideFields lists every overridable field, in display order.
var OverrideFields = []string{
	FieldTitle, FieldSubtitle, FieldAuthor, FieldNarrator, FieldSeries, FieldSeriesIndex, FieldMoreSeries,
	FieldPublished, FieldPublisher, FieldLanguage, FieldAbridged, FieldGenres, FieldTags,
	FieldDescription, FieldASIN, FieldISBN,
}

// Where a field's value came from. A scanned value is SourcePath when it is what
// the path yields (metadata.DeriveFromPath, or in a library that prefers its
// folders metadata.FromPathLayout; for the title also metadata.PathTitle) and
// SourceTag otherwise; an override is
// SourceEdited (typed by an admin) or SourceCommunity (accepted from a
// community-metadata match); an ASIN/ISBN attached by enrichment reads as
// SourceCommunity too (it was matched to an external record). A value an
// Audiobookshelf metadata.json in the book's folder gives is SourceABS (see
// overABS). "" means no value.
const (
	SourceTag       = "tag"
	SourcePath      = "path"
	SourceABS       = "abs"
	SourceEdited    = "edited"
	SourceCommunity = "community"
)

// ErrInvalidOverride marks an edit the catalog refuses (unknown field, a value that
// fails its field's rules, a chapter the book doesn't have). The transport layer
// maps it to 400; errors.As on *OverrideError gives the field and reason.
var ErrInvalidOverride = errors.New("invalid override")

// OverrideError is an ErrInvalidOverride naming the offending field.
type OverrideError struct {
	Field  string
	Reason string
}

func (e *OverrideError) Error() string { return e.Field + ": " + e.Reason }

// Is makes errors.Is(err, ErrInvalidOverride) true.
func (e *OverrideError) Is(target error) bool { return target == ErrInvalidOverride }

func invalid(field, reason string) error { return &OverrideError{Field: field, Reason: reason} }

// Value bounds. Generous: they exist so a single PATCH can't store megabytes, not
// to second-guess real titles.
const (
	maxShortField   = 500
	maxLanguage     = 64
	maxDescription  = 20000
	maxChapterTitle = 500
)

// normalizeOverride validates value for field and returns its stored form; a
// value that shows nothing (blankIfInvisible) is empty.
func normalizeOverride(field, value string) (string, error) {
	v := blankIfInvisible(strings.TrimSpace(value))
	switch field {
	case FieldTitle, FieldAuthor, FieldNarrator, FieldSeries:
		if err := checkText(field, v, maxShortField); err != nil {
			return "", err
		}
		if field == FieldTitle && v == "" {
			return "", invalid(field, "a book needs a title")
		}
		return v, nil
	case FieldSubtitle, FieldPublisher:
		return v, checkText(field, v, maxShortField)
	case FieldLanguage:
		return v, checkText(field, v, maxLanguage)
	case FieldAbridged:
		switch v = strings.ToLower(v); v {
		case "", "true", "false":
			return v, nil
		}
		return "", invalid(field, `must be "true", "false" or empty`)
	case FieldGenres, FieldTags:
		return normalizeLabels(field, v)
	case FieldDescription:
		// A description keeps its line breaks (normalized to \n); any other
		// control character is refused.
		v = strings.ReplaceAll(v, "\r", "")
		if utf8.RuneCountInString(v) > maxDescription {
			return "", invalid(field, "too long")
		}
		if strings.IndexFunc(v, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }) >= 0 {
			return "", invalid(field, "contains control characters")
		}
		return v, nil
	case FieldSeriesIndex:
		if v == "" {
			return "", nil
		}
		if start, end, ok := metadata.ParseSeriesRange(v); ok {
			return FormatSeriesRange(start, end), nil // an omnibus: "1-3"
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || !metadata.ValidSeriesPosition(f) {
			return "", invalid(field, "must be a number from 0 to 100000, or a range like 1-3")
		}
		return FormatSeriesPosition(f), nil
	case FieldMoreSeries:
		return normalizeMoreSeries(v)
	case FieldPublished:
		if v == "" {
			return "", nil
		}
		if !metadata.ValidDate(v) {
			return "", invalid(field, "must be YYYY, YYYY-MM or YYYY-MM-DD")
		}
		return v, nil
	case FieldASIN:
		v = strings.ToUpper(v)
		if v != "" && !match.ValidASIN(v) {
			return "", invalid(field, "must be 10 letters or digits")
		}
		return v, nil
	case FieldISBN:
		v = strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(v))
		if v != "" && !match.ValidISBN(v) {
			return "", invalid(field, "must be an ISBN-10 or ISBN-13")
		}
		return v, nil
	default:
		return "", invalid(field, "not an editable field")
	}
}

// blankIfInvisible is v, or "" when v shows nothing (only invisible characters:
// U+200B, U+FEFF, U+3164, ...), so a title made of them is no title (server#349).
// A visible value is kept whole, an emoji's trailing variation selector and an
// inner joiner included.
func blankIfInvisible(v string) string {
	if strings.TrimFunc(v, invisible) == "" {
		return ""
	}
	return v
}

func checkText(field, v string, limit int) error {
	if utf8.RuneCountInString(v) > limit {
		return invalid(field, "too long")
	}
	if strings.IndexFunc(v, unicode.IsControl) >= 0 {
		return invalid(field, "contains control characters")
	}
	return nil
}

// bookFields is the overridable slice of a book, keyed by field name, with every
// value in its wire form (series_index included) so one map serves every field.
// A series index is rendered by FormatSeriesRange ("" for none, and for a
// non-finite value a tag can carry, which is no position either; "1-3" for a
// range).
type bookFields map[string]string

// fieldsOf reads a book's overridable fields. A label list (genres, tags) is
// cleaned as a file's is (CleanLabels): this is what a scan records.
func fieldsOf(b *Book) bookFields {
	return bookFields{
		FieldTitle: b.Title, FieldSubtitle: b.Subtitle, FieldAuthor: b.Author, FieldNarrator: b.Narrator,
		FieldSeries: b.Series, FieldSeriesIndex: FormatSeriesRange(b.SeriesIndex, b.SeriesIndexEnd),
		FieldPublished: b.Published, FieldPublisher: b.Publisher, FieldLanguage: b.Language,
		FieldAbridged: formatAbridged(b.Abridged), FieldGenres: EncodeLabels(CleanLabels(b.Genres)),
		FieldTags: EncodeLabels(CleanLabels(b.Tags)), FieldDescription: b.Description,
		FieldASIN: b.ASIN, FieldISBN: b.ISBN,
	}
}

// formatAbridged is an abridged flag in its field form: "true", "false", or ""
// when unknown (nil).
func formatAbridged(b *bool) string {
	switch {
	case b == nil:
		return ""
	case *b:
		return "true"
	}
	return "false"
}

// AbridgedClaim is a source's abridged flag (an Audiobookshelf metadata.json's,
// a community recording's) as the abridged field value it gives: "true", or ""
// (says nothing) for false. Both write false for every book nobody marked, so
// their false is also "not said", and taking it would claim a book unabridged.
func AbridgedClaim(abridged bool) string {
	if abridged {
		return "true"
	}
	return ""
}

// abridgedColumn is an abridged field value as books.abridged stores it: 1, 0,
// or NULL when unknown.
func abridgedColumn(v string) any {
	switch v {
	case "true":
		return 1
	case "false":
		return 0
	}
	return nil
}

// ParseSeriesIndex reads a stored series_index value as the position a client
// knows: the number, or a range's start ("1-3" is 1); 0 for none.
func ParseSeriesIndex(s string) float64 {
	start, _ := ParseSeriesPosition(s)
	return start
}

// ParseSeriesPosition reads a stored series_index value: its start (0 for none)
// and, for a range ("1-3", metadata.ParseSeriesPosition), its end (else 0).
func ParseSeriesPosition(s string) (start, end float64) {
	start, end, _ = metadata.ParseSeriesPosition(s)
	return start, end
}

// scannedStampKey is the `scanned` key holding the indexed_at of the upsert that
// wrote the snapshot (no field is named like it). A snapshot whose stamp is not the
// row's indexed_at was not written with the row's values: the row was indexed by a
// server that predates the column (an older release run against this database),
// which writes the scanned values to the row itself and leaves `scanned` blank or
// stale. loadLayers then takes the snapshot from the row, as migration 0016 did.
const scannedStampKey = "@indexed_at"

// probeUnsureKey belongs to a full scan without ffprobe that found no duration
// or codec. Backfills that edit individual snapshot fields preserve it.
const probeUnsureKey = "@probe_unsure"

// scannedRevKey is the `scanned` key holding the revision of the scan's reading
// of the names (the path baseline, metadata.DeriveFromPath, and the tags over it:
// library's readNames) the snapshot was read with, scannedRev today. A snapshot
// without it predates revision 1, when a lone folder above the book was read as
// its series rather than its author (see pathCheckExpr); one of revision 1
// predates revision 2, when an album tag naming only the book's series became
// its title (metadata.TitleNotSeries); one of revision 2 predates revision 3,
// when a leaf named "Author; Series; Book NN[; Title]" came to state the
// series and position the tags leave out (metadata.DeriveFromPath); one of
// revision 3 may predate revision 4, the tag reading of 2.4.0 and 2.5.0 (a
// series tag carrying its position, "Discworld, book #40": SplitSeriesTag; a
// title in any script not generic: IsGenericTitle; the MP4 narrator item and
// a narrator tag over composer), which a snapshot stamped from an older
// revision never had; one of revision 4 predates revision 5, when a book of
// several files stopped taking its first file's title tag over the album that
// tag extends (metadata.PartsTitle, server#272). Revision 6 reads the folder
// title for unconfirmed multi-file titles and the names a leaf states, including
// the leaf above a disc folder (server#272, server#325). The next scan reads such a
// book again where a newer revision may read it otherwise
// (Signature.NamesCheck) and stamps the rest (StampScannedRev). A new revision
// adds the one before it to revOlderOwn's list, so its snapshots are stamped
// too.
const (
	scannedRevKey = "@rev"
	scannedRev    = "6"
	// The revisions that brought a reading in, so a snapshot of one needs no read
	// for it (Signature.NamesCheck): TitleNotSeries, the tag reading, multi-file
	// titles, and the latest folder and leaf rules.
	revTitleNotSeries = 2
	revTagReading     = 4
	revPartsTitle     = 5
	revFolderNames    = 6
)

// revNumber is a snapshot's revision as a number: 0 before revision 1 (none),
// and for one it can't read.
func revNumber(rev string) int {
	n, err := strconv.Atoi(rev)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// scannedJSON encodes what the scan found for b (its fields before anything is
// layered on top) for the `scanned` column (encodeScanned), read with today's path
// baseline.
func scannedJSON(b *Book, indexedAt string) (string, error) {
	vals := fieldsOf(b)
	vals[scannedRevKey] = scannedRev
	if b.ProbeUnsure {
		vals[probeUnsureKey] = "1"
	}
	return encodeScanned(vals, indexedAt)
}

// encodeScanned is a `scanned` value: field -> value, blanks left out, plus the
// stamp of the upsert it records (scannedStampKey).
func encodeScanned(fields bookFields, stamp string) (string, error) {
	vals := maps.Clone(fields)
	maps.DeleteFunc(vals, func(_, v string) bool { return v == "" })
	vals[scannedStampKey] = stamp
	raw, err := json.Marshal(vals)
	return string(raw), err
}

// errScannedUnreadable is parseScanned's error for a `scanned` value that
// doesn't decode: the book's snapshot is damaged, not the database.
var errScannedUnreadable = errors.New("catalog: the book's scanned fields don't decode")

// parseScanned decodes a `scanned` value into its fields, its stamp and its path
// baseline's revision (scannedRevKey, "" before revision 1).
func parseScanned(raw string) (fields bookFields, stamp, rev string, err error) {
	out := bookFields{}
	if raw == "" {
		return out, "", "", nil
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, "", "", fmt.Errorf("%w: %w", errScannedUnreadable, err)
	}
	stamp, rev = out[scannedStampKey], out[scannedRevKey]
	delete(out, scannedStampKey)
	delete(out, scannedRevKey)
	// Rows backfilled by migration 0016 cast series_index with SQL ("2.0", "0.0");
	// normalize so a revert writes the same form a scan would.
	if si, ok := out[FieldSeriesIndex]; ok {
		out[FieldSeriesIndex] = FormatSeriesRange(ParseSeriesPosition(si))
	}
	return out, stamp, rev, nil
}

// FieldValue is one overridable field as the console shows it: the effective
// value, where it came from, what the scan found (the revert target), and who
// last edited it.
type FieldValue struct {
	Value   string `json:"value"`
	Source  string `json:"source"`
	Scanned string `json:"scanned"`
	// ScannedSource is where Scanned came from (SourceTag, SourcePath or
	// SourceABS), omitted when the scan found nothing: the revert's hint names
	// the layer the value goes back to, as Source did before an edit hid it.
	// SourcePath is told by equality, as Source is (scannedFields).
	ScannedSource string `json:"scanned_source,omitempty"`
	Locked        bool   `json:"locked"`
	EditedBy      string `json:"edited_by,omitempty"`
	EditedAt      string `json:"edited_at,omitempty"`
	// Enrichment is the Bridge's enrichment of the field (an ASIN or ISBN its
	// Audible backfill stored) while an override hides it, omitted otherwise:
	// what the field falls back to, over Scanned, once that override goes (an
	// Unlink taking back a community one leaves the book matched by it,
	// server#350).
	Enrichment string `json:"enrichment,omitempty"`
}

// chapterOverrideMatch pairs a chapter_overrides row `co` with the chapters row
// `chapters` it renames: the same file (relative to the book, so a moved book keeps
// its renames) and the same start to the millisecond, never the same position, so a
// chapter list that shifts can't move a rename onto another chapter.
const chapterOverrideMatch = `co.file = (CASE WHEN chapters.file_path = co.path THEN ''
		ELSE substr(chapters.file_path, length(co.path) + 2) END)
	AND co.start_ms = CAST(ROUND(chapters.start * 1000) AS INTEGER)`

// chapterIdentity is what a chapter override is keyed on: the chapter at index idx
// of the book at bookPath, by its book-relative file and start. ok is false when the
// book has no such chapter.
func chapterIdentity(ctx context.Context, tx *sql.Tx, bookID int64, bookPath string, idx int) (file string, startMS int64, ok bool, err error) {
	err = tx.QueryRowContext(ctx,
		`SELECT file_path, CAST(ROUND(start * 1000) AS INTEGER) FROM chapters WHERE book_id = ? AND idx = ?`,
		bookID, idx).Scan(&file, &startMS)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, nil
	}
	if err != nil {
		return "", 0, false, err
	}
	if file == bookPath {
		return "", startMS, true, nil
	}
	return strings.TrimPrefix(file, bookPath+"/"), startMS, true, nil
}

// storedOverride is one book_overrides row.
type storedOverride struct {
	Value     string
	Source    string
	UpdatedBy string // username; "" when the editor's account is gone
	UpdatedAt string
}

type rowQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// querier is what both *store.DB and *sql.Tx offer for reads.
type querier interface {
	rowQuerier
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// keysetPage ends a keyset page read with LIMIT limit+1: the first limit
// items, and the key the next page reads past (the zero key when this is the
// last).
func keysetPage[T any, K any](items []T, limit int, key func(T) K) ([]T, K) {
	if len(items) <= limit {
		var none K
		return items, none
	}
	items = items[:limit]
	return items, key(items[len(items)-1])
}

// queryRows runs query and scans every row into a T with scan. Never nil on
// success, so an empty result marshals as [].
func queryRows[T any](ctx context.Context, q rowQuerier, scan func(*sql.Rows, *T) error, query string, args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		var v T
		if err := scan(rows, &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// bookIDByPath resolves a book's internal id from its identity. ErrNotFound when
// nothing is indexed at the path.
func bookIDByPath(ctx context.Context, q querier, libraryID int64, relPath string) (int64, error) {
	var id int64
	err := q.QueryRowContext(ctx,
		`SELECT id FROM books WHERE library_id = ? AND rel_path = ?`, libraryID, relPath).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return id, err
}

// nullableID is a user id for an updated_by column: NULL when there is no user (a
// system write), so the FK's SET NULL and "no editor" read the same.
func nullableID(id int64) any {
	if id > 0 {
		return id
	}
	return nil
}

// bookLayers is everything that decides a book's metadata: what the scan found,
// the enrichment attached to its path and its overrides.
type bookLayers struct {
	libID    int64
	path     string
	isFolder bool
	// preferPath is the library's MetadataFromPath: the folder layout's values
	// come before the scanned ones (see resolve).
	preferPath bool
	scanned    bookFields
	enrichment bookFields // asin/isbn only, blanks left out
	abs        bookFields // what an ABS metadata.json says (absFields), blanks left out
	overrides  map[string]storedOverride
	indexedAt  string // the row's
	// pathRev is the revision of the path baseline scanned was read with
	// (scannedRevKey): "" before revision 1, as for a snapshot read off the row.
	pathRev string
	// fromRow is set when the stored snapshot wasn't this row's (see
	// scannedStampKey), so scanned was read off the row; it holds the row's
	// indexed_at, for refreshEffective to stamp the snapshot it then records.
	fromRow string
}

func loadLayers(ctx context.Context, q querier, bookID int64) (*bookLayers, error) {
	l := &bookLayers{enrichment: bookFields{}}
	var raw, indexedAt, source, absRaw string
	var row Book
	// +?: a join's parameter, so SQLite doesn't re-parse it each run (see SQLite
	// in CONVENTIONS.md).
	if err := q.QueryRowContext(ctx,
		`SELECT b.library_id, b.rel_path, b.is_folder, b.scanned, b.indexed_at,
		        b.title, b.author, b.narrator, b.series, b.series_index, b.series_index_end, l.metadata_source,
		        b.abs_file
		   FROM books b JOIN libraries l ON l.id = b.library_id WHERE b.id = +?`, bookID).
		Scan(&l.libID, &l.path, &l.isFolder, &raw, &indexedAt,
			&row.Title, &row.Author, &row.Narrator, &row.Series, &row.SeriesIndex, &row.SeriesIndexEnd, &source,
			&absRaw); err != nil {
		return nil, err
	}
	l.preferPath = source == MetadataFromPath
	l.abs = parseABSFile(absRaw)
	scanned, stamp, rev, err := parseScanned(raw)
	if err != nil {
		return nil, err
	}
	if raw == "" || stamp != indexedAt {
		// Written by a server that predates the snapshot: the row holds what that
		// scan found (it applies no overrides; asin/isbn only ever come from
		// enrichment, so they stay out, as in migration 0016).
		scanned = fieldsOf(&row)
		maps.DeleteFunc(scanned, func(_, v string) bool { return v == "" })
		l.fromRow, rev = indexedAt, ""
	}
	l.pathRev = rev
	l.scanned, l.indexedAt = scanned, indexedAt
	var asin, isbn string
	err = q.QueryRowContext(ctx,
		`SELECT asin, isbn FROM book_enrichment WHERE library_id = ? AND path = ?`, l.libID, l.path).
		Scan(&asin, &isbn)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	for field, v := range map[string]string{FieldASIN: asin, FieldISBN: isbn} {
		if v != "" {
			l.enrichment[field] = v
		}
	}
	if l.overrides, err = queryOverrides(ctx, q, l.libID, l.path); err != nil {
		return nil, err
	}
	return l, nil
}

// resolve layers the fields - what the scan found (the folder layout first in a
// library that prefers it, then an ABS metadata.json; see scannedFields), then
// enrichment, then the overrides -
// each with where its value came from. It is the single statement of that
// precedence: refreshEffective writes its values to the books row and the book page
// shows it as provenance, so the two can never disagree.
func (l *bookLayers) resolve() map[string]FieldValue {
	scanned, baseline, layout, abs := l.scannedFields()
	out := make(map[string]FieldValue, len(OverrideFields))
	for _, field := range OverrideFields {
		fv := FieldValue{Value: scanned[field], Scanned: scanned[field]}
		switch fv.Value {
		case "":
		case abs[field]:
			fv.Source = SourceABS
		case baseline[field], layout[field]:
			fv.Source = SourcePath
		default:
			fv.Source = SourceTag
		}
		fv.ScannedSource = fv.Source
		if v, ok := l.enrichment[field]; ok {
			fv.Value, fv.Source = v, SourceCommunity
		}
		if o, ok := l.overrides[field]; ok {
			fv.Enrichment = l.enrichment[field]
			fv.Value, fv.Source, fv.Locked, fv.EditedBy, fv.EditedAt = o.Value, o.Source, true, o.UpdatedBy, o.UpdatedAt
		}
		out[field] = fv
	}
	return out
}

// scannedFields is what the scan says for each field, with the path readings a
// value is told apart by (one equal to any is SourcePath, else a tag's; layout
// is nil outside a library that prefers its folders). The stored snapshot is the
// tags over the scan's path baseline (metadata.DeriveFromPath). A library that
// prefers its folders reads the path with the layout instead
// (metadata.FromPathLayout): its value goes over a tag's wherever it says anything,
// and replaces the baseline's own reading even with nothing ("Frank Herbert/Dune/CD1"
// names no series, where the baseline takes the book's folder for one); the title
// always keeps a value. The position goes with the series: the layout's
// own, else the scanned one only while the series it numbers stays (the same
// series, by any case), so a tag's position stays beside the tag's series even
// when it equals the leaf's number ("Brandon Sanderson/01 - The Way of Kings"
// tagged The Stormlight Archive #1), and goes with a series the layout replaced
// or dropped. An Audiobookshelf metadata.json's values then go over all of it
// (overABS).
//
// The baseline also reads the title the way metadata.TitleNotSeries may take it
// in place of an album that only names the series (metadata.PathTitle can read
// the parent of a disc as the title, where DeriveFromPath reads the disc): a
// scanned title equal to that one is the baseline's.
//
// A series with no position takes the one its title gives
// (titlePosition), so the untagged copies of a numbered series still sit in it
// by number. abs is the ABS file's layer (l.abs) the values are told apart by:
// with that position too when the title is the file's.
func (l *bookLayers) scannedFields() (scanned, baseline, layout, abs bookFields) {
	scanned, baseline, layout = l.readScanned()
	scanned = l.overABS(scanned)
	if t := scanned[FieldTitle]; t != "" && t != baseline[FieldTitle] && t == metadata.PathTitle(l.path, l.isFolder) {
		baseline = maps.Clone(baseline)
		baseline[FieldTitle] = t
	}
	scanned, baseline, abs = titlePosition(scanned, baseline, layout, l.abs)
	return scanned, baseline, layout, abs
}

// titlePosition is scanned with the position its title gives
// (metadata.PositionInTitle: "He Who Fights with Monsters 4: A LitRPG Adventure"
// is #4 of He Who Fights With Monsters) when it has a series and no position,
// and the layer the title came from with it too, so the position reads as the
// title's source: abs when the title is the ABS file's (server#213), baseline
// when it is the path's, else a tag's. All unchanged otherwise.
func titlePosition(scanned, baseline, layout, abs bookFields) (bookFields, bookFields, bookFields) {
	if scanned[FieldSeries] == "" || ParseSeriesIndex(scanned[FieldSeriesIndex]) != 0 {
		return scanned, baseline, abs
	}
	p, ok := metadata.PositionInTitle(scanned[FieldTitle], scanned[FieldSeries])
	if !ok {
		return scanned, baseline, abs
	}
	scanned = maps.Clone(scanned)
	scanned[FieldSeriesIndex] = FormatSeriesPosition(p)
	switch t := scanned[FieldTitle]; {
	case abs[FieldTitle] != "" && t == abs[FieldTitle]:
		abs = maps.Clone(abs)
		abs[FieldSeriesIndex] = scanned[FieldSeriesIndex]
	case t == baseline[FieldTitle] || (layout != nil && t == layout[FieldTitle]):
		baseline = maps.Clone(baseline)
		baseline[FieldSeriesIndex] = scanned[FieldSeriesIndex]
	}
	return scanned, baseline, abs
}

// readScanned is scannedFields before the title's position.
func (l *bookLayers) readScanned() (scanned, baseline, layout bookFields) {
	baseline = l.pathBaseline()
	if !l.preferPath {
		return l.scanned, baseline, nil
	}
	layout = pathFields(metadata.FromPathLayout(l.path, l.isFolder))
	raw := metadata.ReadPathLayout(l.path, l.isFolder)
	if _, leaf := metadata.LeafSeries(raw.Title); !leaf && raw.Title != "" &&
		strings.EqualFold(strings.TrimSpace(l.scanned[FieldTitle]), raw.Title) {
		// The tag title IS the folder's name, number and all ("13 Reasons Why"):
		// the number is part of the title, not a volume the layout can split off,
		// and its spelling is the tag's. A leaf named "Author; Series; Book NN[;
		// Title]" is no such title: the layout reads its parts.
		layout[FieldTitle], layout[FieldSeriesIndex] = l.scanned[FieldTitle], raw.Position
	}
	scanned = maps.Clone(l.scanned)
	for _, field := range []string{FieldTitle, FieldAuthor, FieldSeries} {
		if v := layout[field]; v != "" || (field != FieldTitle && l.scanned[field] == baseline[field]) {
			scanned[field] = v
		}
	}
	if v := layout[FieldSeriesIndex]; v != "" {
		scanned[FieldSeriesIndex] = v
	} else if scanned[FieldSeries] == "" || !strings.EqualFold(scanned[FieldSeries], l.scanned[FieldSeries]) {
		scanned[FieldSeriesIndex] = ""
	}
	return scanned, baseline, layout
}

// pathBaseline is the scan's path baseline (metadata.DeriveFromPath) as the
// snapshot was read with it: before revision 1 (pathRev) a lone folder above the
// book was its series, not its author. So a snapshot the next scan hasn't put
// right yet (SetPathReading) still tells the path's values from a tag's, and a
// library that prefers its folders still drops that folder as a series.
func (l *bookLayers) pathBaseline() bookFields {
	b := pathFields(metadata.DeriveFromPath(l.path, l.isFolder))
	if l.pathRev == "" && strings.Count(l.path, "/") == 1 {
		b[FieldSeries], b[FieldAuthor] = b[FieldAuthor], ""
	}
	return b
}

// pathFields is the fields a path reading gives, in their stored form.
func pathFields(m *metadata.Metadata) bookFields {
	return bookFields{
		FieldTitle: m.Title, FieldAuthor: m.Author, FieldSeries: m.Series,
		FieldSeriesIndex: FormatSeriesRange(m.SeriesIndex, m.SeriesIndexEnd),
	}
}

// refreshEffective rebuilds a book's effective metadata (bookLayers.resolve) into
// its books row (with its series keys: series_key, book_more_series; and its
// labels: book_labels), its chapters (their source: applyChapterSource; then their
// titles), then refreshes its FTS row. UpsertBook, the ASIN backfill
// (setEnrichmentTx) and every edit call it, so the books row can never disagree
// with what the durable tables say.
func refreshEffective(ctx context.Context, tx *sql.Tx, bookID int64) error {
	return refreshBook(ctx, tx, bookID, nil)
}

// refreshBook applies the effective metadata and chapter source. A scan supplies
// its new file chapters in memory so only the selected list is written.
func refreshBook(ctx context.Context, tx *sql.Tx, bookID int64, scan *Book) error {
	l, err := loadLayers(ctx, tx, bookID)
	if err != nil {
		return err
	}
	if l.fromRow != "" {
		// Record the snapshot read off the row (recordScanned keeps the chapter
		// titles, which the reset below would otherwise blank). It was read with
		// the older baseline, so it gets no scannedRevKey.
		if err := recordScanned(ctx, tx, bookID, l, l.scanned); err != nil {
			return err
		}
	}
	fields := l.resolve()
	v := func(field string) string { return fields[field].Value }
	start, end := ParseSeriesPosition(v(FieldSeriesIndex))
	if _, err := tx.ExecContext(ctx,
		`UPDATE books SET title = ?, subtitle = ?, author = ?, narrator = ?, series = ?, series_key = ?, series_index = ?,
		     series_index_end = ?, more_series = ?, published = ?, publisher = ?, language = ?, abridged = ?,
		     genres = ?, tags = ?, description = ?, asin = ?, isbn = ?
		 WHERE id = ?`,
		v(FieldTitle), v(FieldSubtitle), v(FieldAuthor), v(FieldNarrator), v(FieldSeries), seriesKey(v(FieldSeries)), start,
		end, cmp.Or(v(FieldMoreSeries), "[]"), v(FieldPublished), v(FieldPublisher), v(FieldLanguage), abridgedColumn(v(FieldAbridged)),
		v(FieldGenres), v(FieldTags), v(FieldDescription), v(FieldASIN), v(FieldISBN), bookID); err != nil {
		return err
	}
	if err := keyOtherSeries(ctx, tx, bookID, l.libID, v(FieldSeries), v(FieldMoreSeries)); err != nil {
		return err
	}
	if err := writeLabels(ctx, tx, bookID, l.libID, v); err != nil {
		return err
	}

	if err := applyChapterSource(ctx, tx, bookID, l.libID, l.path, scan); err != nil {
		return err
	}
	// A rename applies to a chapter at the same file and start, unless an
	// edited list supplies its own titles. Write only titles that changed.
	if _, err := tx.ExecContext(ctx,
		`UPDATE chapters AS target SET title = COALESCE(co.title, chapters.scanned_title)
		   FROM chapters LEFT JOIN chapter_overrides co
		     ON co.library_id = +?1 AND co.path = +?2 AND `+chapterOverrideMatch+`
		    AND (SELECT chapters_source FROM books WHERE id = ?3) <> '`+ChaptersFromEdited+`'
		  WHERE chapters.book_id = ?3 AND target.id = chapters.id
		    AND target.title <> COALESCE(co.title, chapters.scanned_title)`,
		l.libID, l.path, bookID); err != nil {
		return err
	}

	// Refresh FTS: delete-then-insert keyed by rowid = book id, from the effective
	// values just written. The series column holds every series the book is in,
	// so a search finds it by any (the series= filter goes by key instead), and
	// the genres and tags columns a label a line, so a search finds a book by its
	// labels too (the genre= and tag= filters go by book_labels). Every column is
	// in ftsText's form, a Chinese or Japanese character a token (searchColumns).
	return writeFTSRow(ctx, tx, bookID, searchColumns(v(FieldTitle), v(FieldAuthor), v(FieldSeries), v(FieldMoreSeries),
		v(FieldNarrator), v(FieldGenres), v(FieldTags)))
}

// recordScanned writes snap as book id's scanned snapshot, stamped with the
// row's indexed_at (l, its loaded layers), for refreshEffective to resolve
// next. When l's snapshot was read off an older server's row (l.fromRow), that
// server wrote the book's chapters too, with titles as scanned and no
// scanned_title: their titles are kept as the scanned ones, since a snapshot
// recorded here is the row's own and is never read off the row again.
func recordScanned(ctx context.Context, tx *sql.Tx, id int64, l *bookLayers, snap bookFields) error {
	if l.fromRow != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE chapters SET scanned_title = title WHERE book_id = ?`, id); err != nil {
			return err
		}
	}
	raw, err := encodeScanned(snap, l.indexedAt)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE books SET scanned = ? WHERE id = ?`, raw, id)
	return err
}

func queryOverrides(ctx context.Context, q rowQuerier, libID int64, path string) (map[string]storedOverride, error) {
	type row struct {
		field string
		storedOverride
	}
	rows, err := queryRows(ctx, q, func(r *sql.Rows, o *row) error {
		return r.Scan(&o.field, &o.Value, &o.Source, &o.UpdatedBy, &o.UpdatedAt)
	}, `SELECT o.field, o.value, o.source, COALESCE(u.username, ''), o.updated_at
	      FROM book_overrides o LEFT JOIN users u ON u.id = o.updated_by
	     WHERE o.library_id = +? AND o.path = +?`, libID, path) // +?: see SQLite in CONVENTIONS.md
	if err != nil {
		return nil, err
	}
	out := make(map[string]storedOverride, len(rows))
	for _, r := range rows {
		out[r.field] = r.storedOverride
	}
	return out, nil
}

// BookEdit is one change to a book's metadata: fields to override, fields to
// revert to what the scan found, and the same for chapter titles (by index).
// Source says where the set values came from (SourceEdited or SourceCommunity).
type BookEdit struct {
	Set    map[string]string
	Revert []string
	// Add and Remove change a label list (genres, tags) rather than set it: each
	// book's own effective list gains the labels Add names that it lacks and
	// loses those Remove names (any case), written as an override of the field
	// when that changes it (labelSets). A field is never both set or reverted and
	// added to or removed from.
	Add           map[string][]string
	Remove        map[string][]string
	ChapterSet    map[int]string
	ChapterRevert []int
	// ChapterSource picks where the chapters come from: ChaptersFromFiles,
	// ChaptersFromCommunity, or ChapterSourceAuto to leave it to the default;
	// "" changes nothing.
	ChapterSource string
	// Match records the book's community match (book_matches, migration 0069)
	// with the edit, in its transaction: the work it is, matched or not by an
	// ASIN or ISBN. Setting one takes Source community. An empty WorkID unlinks
	// the book: its community values, cover and recorded match go, as
	// ClearCommunityMatches does for a library (an admin's own edits stay),
	// before the rest of the edit applies. nil changes nothing. One book at a
	// time (EditBooks refuses it).
	Match *MatchAnchor
	// MatchIf, beside a Match naming a work, writes it only while the book's
	// recorded match is still this one (its work, recording and offered
	// identifiers), checked in the edit's transaction; else nothing of the edit
	// is written and EditBook returns ErrMatchedSince. A zero MatchIf is an
	// unmatched book, as a match run takes one (matchedExpr): none recorded and
	// no ASIN or ISBN either, so one set by hand meanwhile (an edit, a rescan,
	// the Audible backfill) stays too. A run's bookkeeping of a match it read (a
	// refresh's heal or new identifier, a repick's ASIN, a match item's new
	// match), so a match made by hand meanwhile stays, and so do its values: an
	// ASIN taken from the old match would outrank it (server#354). A MatchIf
	// naming a match rewrites only its work, recording and offered identifiers:
	// how, the run, the editor and the time stay the match's own (MatchAnchor),
	// a hand re-accept of the same match made meanwhile included (server#355).
	MatchIf *MatchAnchor
	// MatchIfASIN, beside a zero MatchIf, is the ASIN the book was read with
	// when it is matched by it alone (an unknown_asin run's book: its own ASIN
	// the community doesn't know): the edit writes only while the book still
	// has this ASIN, with an ISBN or none (/meta never asks by an ISBN beside
	// an ASIN), and, as for any zero MatchIf, no recorded match, while the
	// unknown-ASIN report still holds that ASIN as unknown (once the community
	// knows it, it names the book's record, which a match
	// found by the title must not outrank or replace), and, when it sets the
	// ASIN, while that ASIN is no admin's own edit (one typed in since, the
	// same value), else ErrMatchedSince. "" keeps the zero MatchIf's rule.
	MatchIfASIN string
	// MatchIfArrival permits a first match on a new book that still has these
	// identifiers of its own. A rescan or hand match wins.
	MatchIfArrival *ArrivalIdentifiers
	// IfBasis, when set, writes the edit only while the book's MatchState.Basis
	// is still this one, checked in the edit's transaction; else nothing is
	// written and EditBook returns ErrBookChanged. The match dialog's Accept
	// sends its proposal's, so a proposal made before another edit never writes
	// over it (server#607). "" writes as before (a console open across an
	// upgrade sends none).
	IfBasis string
	// KeepEdited leaves a field an admin edited after the match run read the
	// book as it is: a run never plans over an admin's edit (matchrun's plan
	// and tidyTitle), so one there now was made since (a revert of a
	// community title included).
	KeepEdited bool
	Source     string
	UserID     int64
}

// normalizeSource is where an edit or a custom cover came from, as stored:
// SourceEdited (also for "") or SourceCommunity.
func normalizeSource(source string) (string, error) {
	switch source {
	case "", SourceEdited:
		return SourceEdited, nil
	case SourceCommunity:
		return source, nil
	}
	return "", invalid("source", `must be "edited" or "community"`)
}

// normalize validates the edit and returns it with stored-form values.
func (e BookEdit) normalize() (BookEdit, error) {
	src, err := normalizeSource(e.Source)
	if err != nil {
		return e, err
	}
	e.Source = src
	set := make(map[string]string, len(e.Set))
	for field, v := range e.Set {
		nv, err := normalizeOverride(field, v)
		if err != nil {
			return e, err
		}
		set[field] = nv
	}
	for _, field := range e.Revert {
		if !slices.Contains(OverrideFields, field) {
			return e, invalid(field, "not an editable field")
		}
		if _, both := set[field]; both {
			return e, invalid(field, "cannot be set and reverted at once")
		}
	}
	chSet := make(map[int]string, len(e.ChapterSet))
	for idx, title := range e.ChapterSet {
		t := blankIfInvisible(strings.TrimSpace(title))
		if t == "" {
			return e, invalid("chapters", "a chapter title cannot be empty (revert it instead)")
		}
		if err := checkText("chapters", t, maxChapterTitle); err != nil {
			return e, err
		}
		chSet[idx] = t
	}
	for _, idx := range e.ChapterRevert {
		if _, both := chSet[idx]; both {
			return e, invalid("chapters", "a chapter cannot be renamed and reverted at once")
		}
	}
	switch e.ChapterSource {
	case "", ChapterSourceAuto, ChaptersFromFiles, ChaptersFromCommunity:
	default:
		return e, invalid("chapter_source", `must be "auto", "files" or "community"`)
	}
	add, remove, err := normalizeLabelEdits(e)
	if err != nil {
		return e, err
	}
	anchor, err := normalizeAnchor(e.Match, e.Source)
	if err != nil {
		return e, err
	}
	e.Set, e.ChapterSet, e.Add, e.Remove, e.Match = set, chSet, add, remove, anchor
	return e, nil
}

// EditBook applies an edit to one indexed book: overrides are written (or deleted,
// for a revert) and the books row, its chapters and its FTS row are rebuilt, all in
// one transaction. ErrNotFound when no book is indexed at the path.
// An Unlink returns ErrMatchRunBusy while a match run that covers the book's
// library (or every library) is applying; an edit whose MatchIf no longer holds
// returns ErrMatchedSince, and one whose IfBasis no longer holds ErrBookChanged,
// having written nothing.
func (c *Catalog) EditBook(ctx context.Context, libraryID int64, path string, edit BookEdit) error {
	edit, err := edit.normalize()
	if err != nil {
		return err
	}
	err = c.db.WithTx(ctx, "EditBook", func(tx *sql.Tx) error {
		return c.editTx(ctx, tx, Ref{LibraryID: libraryID, Path: path}, edit, c.ts())
	})
	if err == nil {
		c.changed()
	}
	return err
}

// EditBooks applies the same field edit to many books in one transaction: every
// book is edited or none is. Chapter edits are refused (chapter indexes are per
// book). ErrNotFound (wrapped with the path) when any of the books isn't indexed;
// an edit one of the books refuses (a series swap that can't be made) is an
// invalid override naming that book's path, so the admin can find it.
func (c *Catalog) EditBooks(ctx context.Context, refs []Ref, edit BookEdit) error {
	if len(edit.ChapterSet) > 0 || len(edit.ChapterRevert) > 0 {
		return invalid("chapters", "chapter titles can only be edited one book at a time")
	}
	if edit.Match != nil {
		return invalid("match", "a community match is recorded one book at a time")
	}
	edit, err := edit.normalize()
	if err != nil {
		return err
	}
	err = c.db.WithTx(ctx, "EditBooks", func(tx *sql.Tx) error {
		return c.editRefsTx(ctx, tx, refs, edit)
	})
	if err == nil {
		c.changed()
	}
	return err
}

// editRefsTx writes one normalized edit to every book in refs inside tx. A
// refused book's error names its path.
func (c *Catalog) editRefsTx(ctx context.Context, tx *sql.Tx, refs []Ref, edit BookEdit) error {
	now := c.ts()
	for _, ref := range refs {
		if err := c.editRefTx(ctx, tx, ref, edit, now); err != nil {
			return err
		}
	}
	return nil
}

// editRefTx is editTx for one of many books: an edit the book refuses names
// its path.
func (c *Catalog) editRefTx(ctx context.Context, tx *sql.Tx, ref Ref, edit BookEdit, now string) error {
	err := c.editTx(ctx, tx, ref, edit, now)
	if oe, ok := errors.AsType[*OverrideError](err); ok {
		return invalid(oe.Field, oe.Reason+" ("+CleanRelPath(ref.Path)+")")
	}
	return err
}

// editTx writes one book's share of a normalized edit and rebuilds its row.
func (c *Catalog) editTx(ctx context.Context, tx *sql.Tx, ref Ref, edit BookEdit, now string) error {
	path := CleanRelPath(ref.Path)
	bookID, err := bookIDByPath(ctx, tx, ref.LibraryID, path)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return fmt.Errorf("%w: %s", ErrNotFound, path)
		}
		return err
	}
	if edit.IfBasis != "" {
		st, err := bookMatchState(ctx, tx, ref.LibraryID, path)
		if err != nil {
			return err
		}
		if st.Basis() != edit.IfBasis {
			return ErrBookChanged
		}
	}
	editor := nullableID(edit.UserID)
	at := Ref{LibraryID: ref.LibraryID, Path: path}
	switch {
	case edit.Match == nil:
	case edit.Match.WorkID == "":
		// Refused only while a run that covers this library (or every library)
		// is applying: one that only matches records items, and every apply
		// checks each against the book as it is then (an unlinked book's
		// refresh item no longer has what it was found by, a match item's
		// cover_pending writes nothing, a cover is written only to the book it
		// was planned for: SetCoverIf). Checked under the same writer
		// transaction as the clear, so BeginApply cannot start writing the book
		// between the two (one that commits first is seen; one after reads the
		// unlinked book). Applying stays busy through its last cover write,
		// including after a stop request.
		var busy bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM match_runs WHERE status = ? AND (library_id IS NULL OR library_id = ?))`,
			MatchApplying, ref.LibraryID).Scan(&busy); err != nil {
			return err
		}
		if busy {
			return ErrMatchRunBusy
		}
		// An unlink takes back everything the community match wrote, not just
		// the record of it: left behind, its values would match the book to
		// the same work again on the next run. First, so the rest of the edit
		// (a series swap, labels) reads the unlinked book and still applies.
		// Its rebuild is the edit's own when the rest only writes fields
		// (rebuilt once, at the end: server#331); one that reads the books row
		// first (a series swap, labels, chapters) reads it rebuilt.
		pick := oneBook(at)
		pick.noRebuild = (len(edit.Set) > 0 || len(edit.Revert) > 0) && !touches(edit, FieldSeries) &&
			len(edit.Add) == 0 && len(edit.Remove) == 0 && !edit.editsChapters()
		cleared, _, err := clearCommunity(ctx, tx, pick)
		if err != nil {
			return err
		}
		if cleared > 0 {
			// The runs that applied its match no longer show it standing. By
			// run, outcome and applied first, which idx_match_run_items_counts
			// covers (the applied items of the runs covering its library),
			// then the book.
			if _, err := tx.ExecContext(ctx,
				`UPDATE match_run_items SET detail = ?
				  WHERE run_id IN (SELECT id FROM match_runs WHERE library_id IS NULL OR library_id = ?)
				    AND outcome IN (?, ?) AND applied = ? AND library_id = ? AND path = ?`,
				ItemDetailUnlinked, ref.LibraryID, OutcomeAuto, OutcomeReview, ItemApplied, ref.LibraryID, path); err != nil {
				return err
			}
		}
	default:
		if edit.MatchIfArrival != nil {
			var ids ArrivalIdentifiers
			if err := tx.QueryRowContext(ctx, `SELECT asin, isbn FROM books WHERE id = ?`, bookID).
				Scan(&ids.ASIN, &ids.ISBN); err != nil {
				return err
			}
			if ids != *edit.MatchIfArrival {
				return ErrMatchedSince
			}
		} else if edit.MatchIf != nil && edit.MatchIf.WorkID == "" {
			// Read as unmatched: the anchor write below refuses a match recorded
			// since, this an ASIN or ISBN the book gained since, which the
			// edit's own would replace (for MatchIfASIN, another ASIN, or that
			// ASIN known to the community since).
			q, args := `SELECT `+matchedExpr+` FROM books b WHERE b.id = ?`, []any{bookID}
			if edit.MatchIfASIN != "" {
				// An edit replacing that ASIN also needs it to be no admin's
				// own: a plan never sets an edited field, so one now was set
				// since it read the book (the same value, typed in by hand).
				adminASIN := ""
				if _, ok := edit.Set[FieldASIN]; ok {
					adminASIN = ` AND NOT EXISTS(SELECT 1 FROM book_overrides o WHERE o.library_id = b.library_id
					    AND o.path = b.rel_path AND o.field = '` + FieldASIN + `' AND o.source = '` + SourceEdited + `')`
				}
				q = `SELECT NOT (` + normASINSQL("b.asin") + ` = ? AND ` + asinHeldUnknownExpr + adminASIN + `)
				     FROM books b WHERE b.id = ?`
				args = []any{match.NormalizeASIN(edit.MatchIfASIN), bookID}
			}
			var matched bool
			if err := tx.QueryRowContext(ctx, q, args...).Scan(&matched); err != nil {
				return err
			}
			if matched {
				return ErrMatchedSince
			}
		}
		if err := writeAnchor(ctx, tx, at, bookID, edit.Match, edit.MatchIf, edit, editor, now); err != nil {
			return err
		}
	}
	if edit.Source == SourceEdited && slices.Contains(edit.Revert, FieldTitle) {
		l, err := loadLayers(ctx, tx, bookID)
		if err != nil {
			return err
		}
		// Reverting the community title chooses the value underneath it.
		// Store that choice like any admin edit so a later fill respects it;
		// one an admin couldn't type in (none, too long) is a plain revert.
		if l.overrides[FieldTitle].Source == SourceCommunity {
			if under, err := normalizeOverride(FieldTitle, l.unedited(FieldTitle)[FieldTitle].Value); err == nil {
				set := make(map[string]string, len(edit.Set)+1)
				maps.Copy(set, edit.Set)
				set[FieldTitle] = under
				edit.Set = set
				edit.Revert = slices.DeleteFunc(slices.Clone(edit.Revert), func(field string) bool { return field == FieldTitle })
			}
		}
	}
	set, revert := edit.Set, edit.Revert
	swapSet, swapRevert, err := seriesSwap(ctx, tx, bookID, edit)
	if err != nil {
		return err
	}
	labelSet, labelRevert, err := labelSets(ctx, tx, bookID, edit)
	if err != nil {
		return err
	}
	// This book's own copies: EditBooks shares the edit across books. The swap
	// and the label changes write only fields the edit leaves alone, each either
	// set or reverted, so no field is both.
	if len(swapSet) > 0 || len(labelSet) > 0 {
		set = maps.Clone(edit.Set)
		maps.Copy(set, swapSet)
		maps.Copy(set, labelSet)
	}
	if len(swapRevert) > 0 || len(labelRevert) > 0 {
		revert = slices.Concat(edit.Revert, swapRevert, labelRevert)
	}
	if edit.KeepEdited {
		if set, err = leaveEdited(ctx, tx, ref.LibraryID, path, set); err != nil {
			return err
		}
	}
	if len(set) == 0 && len(revert) == 0 && !edit.editsChapters() {
		if edit.Match != nil && edit.Match.WorkID != "" {
			// An anchor alone: the match is part of the book's community
			// chapter basis, so a check it leaves stale goes out of the
			// book's chapters now (an unlink's book is clearCommunity's).
			return refreshEffective(ctx, tx, bookID)
		}
		return nil // nothing else for this book (a bulk add of a tag it already has): its row stays as it is
	}
	for field, v := range set {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO book_overrides(library_id, path, field, value, source, updated_by, updated_at)
			 VALUES(?,?,?,?,?,?,?)
			 ON CONFLICT(library_id, path, field) DO UPDATE SET
			     value = excluded.value, source = excluded.source,
			     updated_by = excluded.updated_by, updated_at = excluded.updated_at`,
			ref.LibraryID, path, field, v, edit.Source, editor, now); err != nil {
			return err
		}
	}
	// A community edit reverts only community values (a match clearing a series it
	// wrote earlier), never an admin's own edit made since it looked.
	del := `DELETE FROM book_overrides WHERE library_id = ? AND path = ? AND field = ?`
	if edit.Source == SourceCommunity {
		del += ` AND source = '` + SourceCommunity + `'`
	}
	for _, field := range revert {
		if _, err := tx.ExecContext(ctx, del, ref.LibraryID, path, field); err != nil {
			return err
		}
	}
	if edit.ChapterSource != "" {
		if err := c.setChapterChoice(ctx, tx, Ref{LibraryID: ref.LibraryID, Path: path}, edit.ChapterSource, editor, now); err != nil {
			return err
		}
	}
	if len(edit.ChapterSet) > 0 || len(edit.ChapterRevert) > 0 {
		// A rename of an edited list's chapter would never show (the renames
		// are dormant while an edit applies): its titles are the edit's.
		var source string
		if err := tx.QueryRowContext(ctx, `SELECT chapters_source FROM books WHERE id = ?`, bookID).Scan(&source); err != nil {
			return err
		}
		if source == ChaptersFromEdited {
			return invalid("chapters", "the chapters are an edited list: change a title in the chapter editor")
		}
	}
	for idx, title := range edit.ChapterSet {
		file, startMS, ok, err := chapterIdentity(ctx, tx, bookID, path, idx)
		if err != nil {
			return err
		}
		if !ok {
			return invalid("chapters", fmt.Sprintf("the book has no chapter %d", idx))
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO chapter_overrides(library_id, path, file, start_ms, title, updated_by, updated_at)
			 VALUES(?,?,?,?,?,?,?)
			 ON CONFLICT(library_id, path, file, start_ms) DO UPDATE SET
			     title = excluded.title, updated_by = excluded.updated_by, updated_at = excluded.updated_at`,
			ref.LibraryID, path, file, startMS, title, editor, now); err != nil {
			return err
		}
	}
	for _, idx := range edit.ChapterRevert {
		file, startMS, ok, err := chapterIdentity(ctx, tx, bookID, path, idx)
		if err != nil {
			return err
		}
		if !ok {
			continue // nothing at that index to revert
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM chapter_overrides WHERE library_id = ? AND path = ? AND file = ? AND start_ms = ?`,
			ref.LibraryID, path, file, startMS); err != nil {
			return err
		}
	}
	return refreshEffective(ctx, tx, bookID)
}

// seriesFields are the fields a match run lays out together (matchrun's
// planSeries): the main series, its position and the other series.
var seriesFields = []string{FieldSeries, FieldSeriesIndex, FieldMoreSeries}

// leaveEdited is a match run's set (BookEdit.KeepEdited) less the fields an
// admin edited since the run read the book: a run never plans over an edit, so
// an edited field in set is one made since. One of the series fields takes the
// others out too, so the run's position or other series never go beside the
// admin's series.
func leaveEdited(ctx context.Context, tx *sql.Tx, libraryID int64, path string, set map[string]string) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT field FROM book_overrides WHERE library_id = ? AND path = ? AND source = ?`,
		libraryID, path, SourceEdited)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	edited := map[string]bool{}
	for rows.Next() {
		var field string
		if err := rows.Scan(&field); err != nil {
			return nil, err
		}
		if _, ok := set[field]; ok {
			edited[field] = true
		}
	}
	if err := rows.Err(); err != nil || len(edited) == 0 {
		return set, err
	}
	series := slices.ContainsFunc(seriesFields, func(f string) bool { return edited[f] })
	set = maps.Clone(set)
	maps.DeleteFunc(set, func(field, _ string) bool { return edited[field] || (series && slices.Contains(seriesFields, field)) })
	return set, nil
}

// seriesSwap is what an admin edit making one of a book's other series its main
// one (by its exact name) writes besides, so the old main series isn't lost and
// the new one isn't listed twice: the old main series takes the entry's place in
// more_series, at its position, and series_index becomes the entry's position
// unless the edit names series_index. The new main series is the one the edit
// sets, or, for an edit reverting series, the one the revert leaves (newMainSeries),
// so reverting a swap swaps back. The writes are ordinary overrides of the edit,
// so provenance, revert and undo treat them like any other; but a derived value
// equal to what its field resolves to without an override (the scan's or the
// folder layout's value; for series_index, only when the new main series is the
// series that value numbers, or there is no position either way) is a revert of
// that field, not an edit, so swapping back to a path-derived series #5 leaves
// series_index read off the path again (unlocked, source path) rather than an
// edited 5, while making a listed Other #5 the main series of a book the path
// numbers Sherlock Holmes #5 still edits it.
// set and revert never share a field and never name one the edit sets or reverts
// itself. An edit naming more_series swaps nothing, and neither does a community
// edit: the match plan (matchrun.planSeries) lays out series itself. Both nil
// when there is nothing to swap; an invalid(FieldSeries) error when the old main
// series can't be listed (a name too long for an entry, a position out of range),
// so the edit is refused rather than losing it.
func seriesSwap(ctx context.Context, tx *sql.Tx, bookID int64, edit BookEdit) (set map[string]string, revert []string, err error) {
	if edit.Source == SourceCommunity || touches(edit, FieldMoreSeries) || !touches(edit, FieldSeries) {
		return nil, nil, nil
	}
	var main SeriesRef
	var stored string
	if err := tx.QueryRowContext(ctx, `SELECT series, series_index, series_index_end, more_series FROM books WHERE id = ?`, bookID).
		Scan(&main.Name, &main.Position, &main.PositionEnd, &stored); err != nil {
		return nil, nil, err
	}
	old := main.Name
	list := ParseMoreSeries(stored)
	if len(list) == 0 {
		return nil, nil, nil // nothing listed to swap in: no need to resolve the layers
	}
	var layers *bookLayers // loaded once, and only when needed
	load := func() (*bookLayers, error) {
		var err error
		if layers == nil {
			layers, err = loadLayers(ctx, tx, bookID)
		}
		return layers, err
	}
	name, err := newMainSeries(edit, load)
	if err != nil {
		return nil, nil, err
	}
	// The listed series the new main one is, in any spelling (seriesKey).
	at := slices.IndexFunc(list, func(s SeriesRef) bool { return match.SameSeries(s.Name, name) })
	if name == "" || match.SameSeries(name, old) || at < 0 {
		return nil, nil, nil
	}
	swapped := make([]SeriesRef, 0, len(list))
	for i, s := range list {
		switch {
		case i == at && old != "":
			swapped = append(swapped, main)
		case i == at, match.SameSeries(s.Name, old):
		default:
			swapped = append(swapped, s)
		}
	}
	more, err := normalizeOverride(FieldMoreSeries, EncodeMoreSeries(swapped))
	if err != nil {
		reason := err.Error()
		if oe, ok := errors.AsType[*OverrideError](err); ok {
			reason = oe.Reason
		}
		return nil, nil, invalid(FieldSeries, "the current series can't move to the other series: "+reason)
	}
	derived := map[string]string{FieldMoreSeries: more}
	if !touches(edit, FieldSeriesIndex) {
		derived[FieldSeriesIndex] = FormatSeriesRange(list[at].Position, list[at].PositionEnd)
	}
	l, err := load()
	if err != nil {
		return nil, nil, err
	}
	unedited := l.unedited(FieldSeries, FieldMoreSeries, FieldSeriesIndex)
	set = map[string]string{}
	for field, v := range derived {
		same := sameFieldValue(field, v, unedited[field].Value)
		if field == FieldSeriesIndex {
			// The unedited position numbers the unedited series: it is the
			// file's own for the new main series only when that is the same
			// series (in any spelling), not another series that happens to
			// share the number. No position either way is none to write: a
			// blank edit says an admin cleared the number (unnumberedExpr).
			same = same && (v == "" || match.SameSeries(name, unedited[FieldSeries].Value))
		}
		if same {
			revert = append(revert, field)
		} else {
			set[field] = v
		}
	}
	slices.Sort(revert) // map order: keep the writes deterministic
	return set, revert, nil
}

// sameFieldValue reports whether a and b, two values of field, say the same: a
// series position (a range's start and end) or an other series list compared as
// read (so "" and an empty list, or "5" and "5.0", agree), anything else exactly.
func sameFieldValue(field, a, b string) bool {
	switch field {
	case FieldSeriesIndex:
		as, ae := ParseSeriesPosition(a)
		bs, be := ParseSeriesPosition(b)
		return as == bs && ae == be
	case FieldMoreSeries:
		return slices.Equal(ParseMoreSeries(a), ParseMoreSeries(b))
	}
	return a == b
}

// newMainSeries is the main series edit leaves the book with when it sets or
// reverts series ("" when it does neither): the value it sets, or the series the
// book's layers (load) resolve to without its series override (what the scan or
// the folder layout found).
func newMainSeries(edit BookEdit, load func() (*bookLayers, error)) (string, error) {
	if name, ok := edit.Set[FieldSeries]; ok {
		return name, nil
	}
	if !slices.Contains(edit.Revert, FieldSeries) {
		return "", nil
	}
	l, err := load()
	if err != nil {
		return "", err
	}
	return l.unedited(FieldSeries)[FieldSeries].Value, nil
}

// unedited is what l resolves to with the overrides of fields left out: each
// such field's value as the scan, the folder layout or the enrichment has it.
// l itself is not changed. resolve reads each field's override on its own, so
// leaving several out at once gives each the value it has without its own.
func (l *bookLayers) unedited(fields ...string) map[string]FieldValue {
	c := *l
	c.overrides = maps.Clone(l.overrides)
	for _, f := range fields {
		delete(c.overrides, f)
	}
	return c.resolve()
}

// edited is l once edit's own field writes are in, as editTx makes them: each
// value it sets an override of its source, each field it reverts without its
// override, a community edit taking back only a community value. Not what the
// edit derives besides (a series swap, a label change: other fields). l itself
// is not changed.
func (l *bookLayers) edited(edit BookEdit) *bookLayers {
	c := *l
	c.overrides = make(map[string]storedOverride, len(l.overrides)+len(edit.Set))
	maps.Copy(c.overrides, l.overrides)
	for field, v := range edit.Set {
		c.overrides[field] = storedOverride{Value: v, Source: edit.Source}
	}
	for _, field := range edit.Revert {
		if edit.Source != SourceCommunity || c.overrides[field].Source == SourceCommunity {
			delete(c.overrides, field)
		}
	}
	return &c
}

// editsChapters reports whether the edit changes the book's chapters (their
// source, or an admin's chapter edit set or reverted).
func (e BookEdit) editsChapters() bool {
	return e.ChapterSource != "" || len(e.ChapterSet) > 0 || len(e.ChapterRevert) > 0
}

// touches reports whether an edit sets or reverts field.
func touches(edit BookEdit, field string) bool {
	_, set := edit.Set[field]
	return set || slices.Contains(edit.Revert, field)
}

// titlePositionsKey is the server_state row saying PlaceByTitles has run.
const titlePositionsKey = "title_positions"

// PlaceByTitles re-resolves, once per database, the books whose title gives them
// a position in their series (titlePosition) while their row has none: books
// indexed before that rule, which a scan leaves alone while their files don't
// change (a book indexed since gets it from its own resolve). The rule reads the
// scanned title and series, which a match or an edit may have replaced on the
// row, so each book with a series, no position and a digit in its row's, its
// snapshot's or its path's title is resolved (read only) to see whether it now
// has one. It returns how many it placed; 0 once it has run (server_state
// titlePositionsKey).
func (c *Catalog) PlaceByTitles(ctx context.Context) (int, error) {
	if done, err := getServerState[bool](ctx, c.db, titlePositionsKey); err != nil || done {
		return 0, err
	}
	type row struct {
		id                    int64
		title, path, snapshot string
	}
	rows, err := queryRows(ctx, c.db, func(r *sql.Rows, b *row) error { return r.Scan(&b.id, &b.title, &b.path, &b.snapshot) },
		`SELECT id, title, rel_path, scanned FROM books WHERE series <> '' AND series_index = 0`)
	if err != nil {
		return 0, err
	}
	const digits = "0123456789"
	var ids []int64
	for _, b := range rows {
		scanned, _, _, _ := parseScanned(b.snapshot) // unreadable: the row's title and path still count
		if !strings.ContainsAny(b.title, digits) && !strings.ContainsAny(b.path, digits) &&
			!strings.ContainsAny(scanned[FieldTitle], digits) {
			continue
		}
		l, err := loadLayers(ctx, c.db, b.id)
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, errScannedUnreadable) {
			// Removed by a scan meanwhile, or its stored scan doesn't decode (the
			// next scan reads it again): not placed now.
			continue
		} else if err != nil {
			return 0, err
		}
		if ParseSeriesIndex(l.resolve()[FieldSeriesIndex].Value) > 0 {
			ids = append(ids, b.id)
		}
	}
	placed := 0
	for len(ids) > 0 {
		batch := ids[:min(len(ids), 250)]
		ids = ids[len(batch):]
		if err := c.db.WithTx(ctx, "PlaceByTitles", func(tx *sql.Tx) error {
			for _, id := range batch {
				// A book a scan removed meanwhile has nothing to resolve; one whose
				// stored scan doesn't decode is skipped and recorded
				// (refreshOrSkip).
				// A failure to record the skip is the batch's, as any other.
				skipped, err := refreshOrSkip(ctx, tx, id)
				if errors.Is(err, sql.ErrNoRows) {
					continue
				} else if err != nil {
					return err
				} else if skipped {
					continue
				}
				var idx float64
				if err := tx.QueryRowContext(ctx, `SELECT series_index FROM books WHERE id = ?`, id).Scan(&idx); err != nil {
					return err
				}
				if idx > 0 {
					placed++
				}
			}
			return nil
		}); err != nil {
			return 0, err
		}
	}
	return placed, putServerState(ctx, c.db, titlePositionsKey, true, c.stamp())
}
