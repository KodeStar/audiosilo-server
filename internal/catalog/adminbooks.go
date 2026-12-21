package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/kodestar/audiosilo-server/internal/media"
	"github.com/kodestar/audiosilo-server/internal/metadata"
	"github.com/kodestar/audiosilo-server/internal/names"
)

// The admin catalog: the queries behind the console's Library screens. Admin-only
// and unscoped (an admin sees every library), except the People and Series
// aggregates, which the player's browse lists take too, within the caller's scope;
// addressed by (library_id, path) like everything else, with the internal book id
// only ever inside an opaque cursor.

// ProblemProbeFailed is the read problem stored when ffprobe could not read a
// file (books.scan_error); ProblemProbeTimeout is the admin wire's more specific
// scan_error_code for one that ran out of time instead.
const (
	ProblemProbeFailed  = "probe_failed"
	ProblemProbeTimeout = "probe_timeout"
)

// IsProbeTimeout reports whether a stored read problem is an ffprobe time-out:
// a probe_failed whose detail starts with metadata.ErrProbeTimeout's text.
func IsProbeTimeout(code, detail string) bool {
	return code == ProblemProbeFailed && strings.HasPrefix(detail, metadata.ErrProbeTimeout.Error())
}

// AdminBook is one row of the admin book list.
type AdminBook struct {
	id          int64
	LibraryID   int64  `json:"library_id"`
	LibraryName string `json:"library_name"`
	Path        string `json:"path"`
	IsFolder    bool   `json:"is_folder"`
	Title       string `json:"title"`
	Subtitle    string `json:"subtitle"`
	Author      string `json:"author"`
	Narrator    string `json:"narrator"`
	// Authors and Narrators are the people Author and Narrator name (creditNames;
	// see creditFilter).
	Authors     []string `json:"authors"`
	Narrators   []string `json:"narrators"`
	Series      string   `json:"series"`
	SeriesIndex float64  `json:"series_index"`
	// SeriesIndexEnd is the end of a main series position that is a range
	// (Book.SeriesIndexEnd); omitted when it isn't one.
	SeriesIndexEnd float64 `json:"series_index_end,omitempty"`
	// SeriesList is every series the book is in, the main one (Series) first,
	// with its position in each (see FieldMoreSeries).
	SeriesList []SeriesRef `json:"series_list"`
	moreSeries string
	Published  string `json:"published"`
	Publisher  string `json:"publisher"`
	Language   string `json:"language"`
	// Abridged is null when nothing says (Book.Abridged).
	Abridged *bool `json:"abridged"`
	// Genres and Tags are the book's labels (labels.go), never nil.
	Genres []string `json:"genres"`
	Tags   []string `json:"tags"`
	// Released is the tags' date (Book.Released), for the release-date sort.
	Released       string  `json:"-"`
	Duration       float64 `json:"duration"`
	Format         string  `json:"format"`
	Codec          string  `json:"codec"`
	DirectPlayable bool    `json:"direct_playable"`
	Size           int64   `json:"size"`
	AddedAt        string  `json:"added_at"`
	HasCover       bool    `json:"has_cover"`
	CustomCover    bool    `json:"custom_cover"`
	// CoverColor is the cover's colour (Book.CoverColor), for the Series shelf's
	// spines; absent until the server has read the current art's colour.
	CoverColor *CoverColor `json:"cover_color,omitempty"`
	// CoverVersion is the player's Book.CoverVersion (a short hash of
	// books.cover_art): it changes when the cover art does, so the console keeps
	// thumbnails keyed by it.
	CoverVersion string `json:"cover_version,omitempty"`
	ChapterCount int    `json:"chapter_count"`
	FileCount    int    `json:"file_count"`
	ASIN         string `json:"asin"`
	ISBN         string `json:"isbn"`
	// Matched is the matched= filter's rule (an ASIN or ISBN, or a recorded
	// community match: matchedExpr), so the console never restates it.
	Matched bool `json:"matched"`
	Edited  bool `json:"edited"`
	// EditedFields are the fields with an override (an edit or an accepted community
	// value), so a bulk change can be undone field by field: a field without one is
	// reverted to what the scan found, one with one is set back.
	EditedFields fieldList `json:"edited_fields"`
	// What the Health page says about the book: a read problem on its last indexing
	// (a code, the library-relative file and the tool's message) and how many books
	// its parts look like (see books.suspect_parts).
	ScanError       string `json:"scan_error,omitempty"`
	ScanErrorCode   string `json:"scan_error_code,omitempty"` // more specific than ScanError, when known
	ScanErrorFile   string `json:"scan_error_file,omitempty"`
	ScanErrorDetail string `json:"scan_error_detail,omitempty"`
	SuspectParts    int    `json:"suspect_parts,omitempty"`
	// ChaptersSource is where the chapters come from (ChaptersFromFiles,
	// ChaptersFromCommunity, ChaptersFromGenerated or ChaptersFromEdited) and
	// ChaptersCheck the status of the book's last community chapter check ("" =
	// none), so a list can say why a book has no community chapters.
	ChaptersSource string `json:"chapters_source"`
	ChaptersCheck  string `json:"chapters_check,omitempty"`
	// ChapterChoice is the admin's choice of chapter source (files or
	// community; omitted when automatic), so a list can say why a book's
	// chapters can't be detected: a found list stands in only with no choice.
	ChapterChoice string `json:"chapter_choice,omitempty"`
	// Ebook is the book's ebook (Book.Ebook: its real ebook, else the EPUB made
	// from its narration, source "transcript"), for the book page's Files and
	// the hero's label; omitted when it has none.
	Ebook *Ebook `json:"ebook,omitempty"`
	// Readalong is Book.readalong, set by the api on the book page's detail
	// only (never a list row); omitted with no ebook or no valid map.
	Readalong *Readalong `json:"readalong,omitempty"`
}

// fieldList scans a comma-separated SQL list (group_concat) into field names,
// empty rather than null when there are none.
type fieldList []string

func (f *fieldList) Scan(src any) error {
	*f = fieldList{}
	var s string
	switch v := src.(type) {
	case nil:
		return nil
	case string:
		s = v
	case []byte:
		s = string(v)
	default:
		return fmt.Errorf("fieldList: unexpected %T", src)
	}
	if s != "" {
		*f = strings.Split(s, ",")
	}
	return nil
}

// Per-row expressions over `books b`, shared by the select list, the filters and
// the facets so the three can never disagree about what "has a cover" means.
const (
	customCoverExpr = `EXISTS(SELECT 1 FROM book_covers cv WHERE cv.library_id = b.library_id AND cv.path = b.rel_path)`
	// has_cover covers sibling and embedded art (NULL until a scan checks); a
	// custom cover counts too.
	hasCoverExpr     = `(COALESCE(b.has_cover, 0) = 1 OR ` + customCoverExpr + `)`
	chapterCountExpr = `(SELECT COUNT(*) FROM chapters ch WHERE ch.book_id = b.id)`
	// chaptersCheckExpr is the status of the book's last community chapter check,
	// '' when it has none.
	chaptersCheckExpr = `COALESCE((SELECT cc.status FROM community_chapters cc
		WHERE cc.library_id = b.library_id AND cc.path = b.rel_path), '')`
	// chaptersSourceExpr is books.chapters_source with the scan's own named.
	chaptersSourceExpr = `CASE WHEN b.chapters_source = '' THEN '` + ChaptersFromFiles + `' ELSE b.chapters_source END`
	// chapterChoiceExpr is the book's chapter_choices source, '' for none.
	chapterChoiceExpr = `COALESCE((SELECT ch.source FROM chapter_choices ch
		WHERE ch.library_id = b.library_id AND ch.path = b.rel_path), '')`
	// A single-file book has no book_files rows; it is one file.
	fileCountExpr = `MAX(1, (SELECT COUNT(*) FROM book_files bf WHERE bf.book_id = b.id))`
	// Migration 0095 maintains matched for books with an effective ASIN or
	// ISBN or a recorded community match. Identifier-only reads use asin/isbn.
	matchedExpr = `b.matched`
	// A chapter override counts only while the book has that chapter: one whose
	// chapter a rescan dropped is dormant (it reapplies if the chapter comes back) and
	// shows nowhere on the book page, so it can't mark the book edited. An edited
	// chapter list counts while it applies, as a dormant one shows no chapter.
	editedExpr = `(EXISTS(SELECT 1 FROM book_overrides o WHERE o.library_id = b.library_id AND o.path = b.rel_path)
		OR b.chapters_source = '` + ChaptersFromEdited + `'
		OR EXISTS(SELECT 1 FROM chapter_overrides co JOIN chapters ON chapters.book_id = b.id AND ` + chapterOverrideMatch + `
		           WHERE co.library_id = b.library_id AND co.path = b.rel_path))`
	// The overridden fields, in field order (fieldList splits them).
	editedFieldsExpr = `(SELECT group_concat(field, ',') FROM (SELECT o.field FROM book_overrides o
		WHERE o.library_id = b.library_id AND o.path = b.rel_path ORDER BY o.field))`
	// "Has chapters" means real navigation: more than the one chapter every
	// single-part book gets. A second row is looked for, not every row counted
	// (a third of the cost over a library; server#245).
	hasChaptersExpr = `EXISTS(SELECT 1 FROM chapters ch WHERE ch.book_id = b.id LIMIT 1 OFFSET 1)`
)

// directPlayableExpr is media.DirectPlayable in SQL for a whole book (its Go twin
// is Book.PlaysInBrowsers): the book's format and codec, and no file of it in a
// container no browser plays, since a folder book's format is only its first
// file's (an .mka part after .mp3 ones).
var directPlayableExpr = `(` + media.DirectPlayableSQL("b.format", "b.codec") +
	` AND NOT EXISTS (SELECT 1 FROM book_files dpf WHERE dpf.book_id = b.id AND NOT ` +
	media.DirectPlayableSQL("dpf.format", "''") + `))`

// PlaysInBrowsers is media.DirectPlayable for the whole book, what /item and
// /chapters say as direct_playable (directPlayableExpr in SQL): its format and
// codec, and every file's container.
func (b *Book) PlaysInBrowsers() bool {
	if !media.DirectPlayable(b.Format, b.Codec) {
		return false
	}
	for _, f := range b.Files {
		if !media.DirectPlayable(f.Format, "") {
			return false
		}
	}
	return true
}

// PlaysRemuxed reports whether the book plays in browsers once its Matroska
// files are served as their remux to MP3 (media.NewRemuxer): its codec is MP3 and
// every file is in a container browsers play or is an .mka holding MP3. A
// folder book's codec is only its first part's, so each .mka part is judged by
// its own codec (the book's for a part indexed before per-file codecs were
// recorded): one holding AAC is served as stored, which no browser plays.
func (b *Book) PlaysRemuxed() bool {
	plays := func(format, codec string) bool {
		return media.DirectPlayable(format, "") || media.Remuxable(format, codec)
	}
	if !strings.EqualFold(b.Codec, "mp3") || !plays(b.Format, b.Codec) {
		return false
	}
	for _, f := range b.Files {
		if !media.DirectPlayable(f.Format, "") && !b.FileRemuxable(f) {
			return false
		}
	}
	return true
}

// AudioFiles is the book's audio files in play order: Files, or for a
// single-file book (a loose file at the root, a folder of one book per file),
// which has no book_files rows, the book's own file.
func (b *Book) AudioFiles() []BookFile {
	if len(b.Files) == 0 && !b.IsFolder {
		return []BookFile{{RelPath: b.RelPath, Duration: b.Duration, Format: b.Format, Codec: b.Codec, Size: b.Size}}
	}
	return b.Files
}

// FileRemuxable reports whether the book's file f is an .mka holding MP3, judged
// by its own codec or, for a part indexed before per-file codecs were recorded,
// the book's (PlaysRemuxed; the remux warm-up picks its files by it too).
func (b *Book) FileRemuxable(f BookFile) bool {
	return media.Remuxable(f.Format, cmp.Or(f.Codec, b.Codec))
}

var adminBookCols = `b.id, b.library_id, l.name, b.rel_path, b.is_folder, b.title, b.subtitle, b.author,
	b.narrator, b.series, b.series_index, b.series_index_end, b.more_series, b.published, b.released, b.duration, b.format, b.codec, ` +
	`b.size, b.added_at, ` + customCoverExpr + `, ` + chapterCountExpr + `, ` + fileCountExpr + `,
	b.asin, b.isbn, ` + matchedExpr + `, ` + editedExpr + `, ` + editedFieldsExpr + `, ` + hasCoverExpr + `, ` + directPlayableExpr + `,
	b.scan_error, b.scan_error_file, b.scan_error_detail, COALESCE(b.suspect_parts, 0), ` +
	chaptersSourceExpr + `, ` + chaptersCheckExpr + `, ` + chapterChoiceExpr + `, b.cover_art, b.cover_color,
	b.publisher, b.language, b.abridged, b.genres, b.tags, b.ebook_path, b.ebook_size, b.narration_ebook_path, b.narration_ebook_size`

// scanAdminBook reads one row of adminBookCols into b.
func scanAdminBook(rows *sql.Rows, b *AdminBook) error {
	dest, finish := adminBookDest(b)
	if err := rows.Scan(dest...); err != nil {
		return err
	}
	finish()
	return nil
}

// creditFilter is the WHERE condition, and its args, for an author= or
// narrator= filter (field) on the books row whose columns carry prefix: the
// books whose credit is value or names it as one of its people (credit_has).
// The full-text index finds the candidates (a phrase match is a superset of
// both, case and accents aside), so the filter reads only those rows rather
// than every book of the library; credit_has then keeps the exact ones. A value
// with no letter or digit has no phrase to match, yet the people lists count
// such a name in a co-credit ("Jane Doe; ???") too, so its filter must find it
// there: it reads the library's nonempty credits (only those can name it) by an
// index on the column (idx_books_author; 0094's idx_books_narrator).
func creditFilter(prefix, field, value string) (string, []any) {
	col := prefix + field
	phrase, ok := ftsPhrase(value)
	if !ok {
		return col + " > '' AND credit_has(" + col + ", ?)", []any{value}
	}
	return prefix + "id IN (SELECT rowid FROM books_fts WHERE " + field + " MATCH ?) AND credit_has(" + col + ", ?)",
		[]any{phrase, value}
}

// adminBookDest returns the scan destinations for adminBookCols, in order;
// finish, called after the scan, derives what the row carries beyond its
// columns: Authors and Narrators from Author and Narrator, SeriesList from the
// series columns and Genres and Tags from theirs (never nil, so the wire carries
// [] for none), CoverColor, when the stored colour is for the current art,
// CoverVersion from the art, and Ebook from the stored ebook columns (an admin
// sees a narration EPUB whatever its client: effectiveEbook).
func adminBookDest(b *AdminBook) (dest []any, finish func()) {
	var art, color, genres, tags, ebookPath, narrationPath string
	var ebookSize, narrationSize int64
	return []any{&b.id, &b.LibraryID, &b.LibraryName, &b.Path, &b.IsFolder, &b.Title, &b.Subtitle, &b.Author,
			&b.Narrator, &b.Series, &b.SeriesIndex, &b.SeriesIndexEnd, &b.moreSeries, &b.Published, &b.Released, &b.Duration, &b.Format, &b.Codec,
			&b.Size, &b.AddedAt, &b.CustomCover, &b.ChapterCount, &b.FileCount,
			&b.ASIN, &b.ISBN, &b.Matched, &b.Edited, &b.EditedFields, &b.HasCover, &b.DirectPlayable,
			&b.ScanError, &b.ScanErrorFile, &b.ScanErrorDetail, &b.SuspectParts, &b.ChaptersSource, &b.ChaptersCheck,
			&b.ChapterChoice, &art, &color, &b.Publisher, &b.Language, &b.Abridged, &genres, &tags, &ebookPath, &ebookSize,
			&narrationPath, &narrationSize},
		func() {
			if IsProbeTimeout(b.ScanError, b.ScanErrorDetail) {
				b.ScanErrorCode = ProblemProbeTimeout
			}
			b.Genres = append([]string{}, ParseLabels(genres)...)
			b.Tags = append([]string{}, ParseLabels(tags)...)
			b.Authors = append([]string{}, creditNames(b.Author)...)
			b.Narrators = append([]string{}, creditNames(b.Narrator)...)
			b.SeriesList = SeriesList(SeriesRef{Name: b.Series, Position: b.SeriesIndex, PositionEnd: b.SeriesIndexEnd}, b.moreSeries)
			b.CoverColor, _ = storedCoverColor(art, color)
			b.CoverVersion = CoverVersion(art)
			b.Ebook = effectiveEbook(ebookPath, ebookSize, narrationPath, narrationSize, true)
		}
}

// BookFilter narrows the admin book list (and its facet counts). Zero values
// mean "no filter"; a nil *bool is "either".
type BookFilter struct {
	LibraryID      int64
	Query          string // full-text, over title/author/series/narrator
	Author         string // the whole effective value, or exactly one person it names (creditFilter)
	Series         string // the main series, or one more_series names, in any spelling (seriesFilter)
	Narrator       string // as Author
	Genre          string // a genre the book has, in any case (labelFilters)
	Tag            string // likewise a tag
	Formats        []string
	Codecs         []string
	DirectPlayable *bool
	HasCover       *bool
	HasChapters    *bool
	Matched        *bool
	Edited         *bool
	MinDuration    float64 // seconds; 0 = none
	MaxDuration    float64
	AddedAfter     string // inclusive lower bound on added_at (RFC3339 or a YYYY-MM-DD prefix)
	AddedBefore    string // exclusive upper bound
	// Issue limits the list to one book issue kind (not duplicate; see
	// issuePredicates), leaving out the books an admin ignored for it, or, with
	// IssueIgnored, listing only those.
	Issue        string
	IssueIgnored bool
	// IssueOff makes an Issue list nothing: its kind isn't kept current now
	// (unknown_asin while the unknown-ASIN report is off), so its rows would
	// be stale.
	IssueOff bool
}

// Facet dimensions: the filters a facet count is computed without, so the console
// can show what each other choice would give.
const (
	facetLibrary        = "library"
	facetFormat         = "format"
	facetCodec          = "codec"
	facetDirectPlayable = "direct_playable"
	facetHasCover       = "has_cover"
	facetHasChapters    = "has_chapters"
	facetMatched        = "matched"
	facetEdited         = "edited"
	// The label filters' dimensions are their fields, FieldGenres and FieldTags.
)

// where builds the WHERE clause (over `books b`) for f, leaving out the facet
// dimension skip ("" applies everything).
func (f BookFilter) where(skip string) (string, []any) {
	conds := []string{inBookLibrary}
	var args []any
	add := func(cond string, a ...any) {
		conds = append(conds, cond)
		args = append(args, a...)
	}
	in := func(col string, vals []string) {
		add(col+" IN ("+placeholders(len(vals))+")", anyOf(vals)...)
	}
	flag := func(dim, expr string, v *bool) {
		if v == nil || dim == skip {
			return
		}
		if *v {
			add(expr)
		} else {
			add("NOT " + expr)
		}
	}
	if f.LibraryID != 0 && skip != facetLibrary {
		// With an author or narrator filter the full-text index finds a handful of
		// candidates, and with a series filter the series' own index does; a plain library term would have SQLite walk the
		// whole library by its library index instead (the unary + rules it out).
		// A value with no phrase to match isn't looked up there, so the library
		// index stays the way in; nor is a label the facet being counted leaves
		// out (labelFilters' skip).
		labelled := (f.Genre != "" && skip != FieldGenres) || (f.Tag != "" && skip != FieldTags)
		if hasFTSPhrase(f.Author) || hasFTSPhrase(f.Narrator) || f.Series != "" || labelled {
			add("+b.library_id = ?", f.LibraryID)
		} else {
			add("b.library_id = ?", f.LibraryID)
		}
	}
	if f.Query != "" {
		// Punctuation-only input has no terms; it filters nothing rather than all.
		if m := buildMatchQuery(f.Query); m != "" {
			add("b.id IN (SELECT rowid FROM books_fts WHERE books_fts MATCH ?)", m)
		}
	}
	if f.Author != "" {
		cond, a := creditFilter("b.", "author", f.Author)
		add(cond, a...)
	}
	if f.Series != "" {
		cond, a := seriesFilter("b.", f.Series, true)
		add(cond, a...)
	}
	if f.Narrator != "" {
		cond, a := creditFilter("b.", "narrator", f.Narrator)
		add(cond, a...)
	}
	labelLib := f.LibraryID
	if skip == facetLibrary {
		labelLib = 0 // the library facet counts every library's books
	}
	labelConds, labelArgs := labelFilters("b.", labelLib, f.Genre, f.Tag, skip)
	conds, args = append(conds, labelConds...), append(args, labelArgs...)
	if len(f.Formats) > 0 && skip != facetFormat {
		in("b.format", f.Formats)
	}
	if len(f.Codecs) > 0 && skip != facetCodec {
		in("b.codec", f.Codecs)
	}
	flag(facetDirectPlayable, directPlayableExpr, f.DirectPlayable)
	flag(facetHasCover, hasCoverExpr, f.HasCover)
	flag(facetHasChapters, hasChaptersExpr, f.HasChapters)
	flag(facetMatched, matchedExpr, f.Matched)
	flag(facetEdited, editedExpr, f.Edited)
	if f.MinDuration > 0 {
		add("b.duration >= ?", f.MinDuration)
	}
	if f.MaxDuration > 0 {
		add("b.duration <= ?", f.MaxDuration)
	}
	if f.AddedAfter != "" {
		add("b.added_at >= ?", f.AddedAfter)
	}
	if f.AddedBefore != "" {
		add("b.added_at < ?", f.AddedBefore)
	}
	if pred, ok := issuePredicates[f.Issue]; ok {
		if f.IssueOff {
			pred = "0"
		}
		add(pred)
		ignored, ignoredArgs := bookIgnoredExpr(f.Issue)
		if f.IssueIgnored {
			add(ignored, ignoredArgs...)
		} else {
			add("NOT "+ignored, ignoredArgs...)
		}
	}
	return strings.Join(conds, " AND "), args
}

// sortKey is one column of an admin list ordering.
type sortKey struct {
	expr string              // ORDER BY / keyset expression
	num  bool                // numeric (cursor values decode as numbers)
	val  func(AdminBook) any // the row's value, for the next cursor
	desc *sortKey            // stands in for this key in a descending order, if set
}

func textKey(col string, val func(AdminBook) string) sortKey {
	return sortKey{expr: col + " COLLATE NOCASE", val: func(b AdminBook) any { return val(b) }}
}

// blankLast sorts rows with an empty col after the rest, in either direction, so a
// series sort doesn't open on every book that has no series. A descending order
// flips every key, so there it keys on the opposite test ("not blank"), which
// keeps the whole ordering one direction for the keyset comparison.
func blankLast(col string, val func(AdminBook) string) sortKey {
	return lastWhen(col+" = ''", func(b AdminBook) bool { return val(b) == "" })
}

// lastWhen sorts the rows where test (SQL, isLast in Go) holds after the rest,
// in either direction (see blankLast).
func lastWhen(test string, isLast func(AdminBook) bool) sortKey {
	is := func(last bool) func(AdminBook) any {
		return func(b AdminBook) any {
			if isLast(b) == last {
				return 1
			}
			return 0
		}
	}
	desc := sortKey{expr: "(NOT (" + test + "))", num: true, val: is(false)}
	return sortKey{expr: "(" + test + ")", num: true, val: is(true), desc: &desc}
}

// directed returns the keys of an ordering for its direction: in a descending
// order a key with a stand-in is replaced by it.
func directed(keys []sortKey, desc bool) []sortKey {
	if !desc {
		return keys
	}
	out := make([]sortKey, len(keys))
	for i, k := range keys {
		if k.desc != nil {
			k = *k.desc
		}
		out[i] = k
	}
	return out
}

// orderSQL is keys as an ascending ORDER BY list (a read that orders as an
// admin list does, with no cursor).
func orderSQL(keys []sortKey) string {
	exprs := make([]string, len(keys))
	for i, k := range keys {
		exprs[i] = k.expr
	}
	return strings.Join(exprs, ", ")
}

var (
	keyTitle = textKey("b.title", func(b AdminBook) string { return b.Title })
	keyIndex = sortKey{expr: "b.series_index", num: true, val: func(b AdminBook) any { return b.SeriesIndex }}
	getSer   = func(b AdminBook) string { return b.Series }
	getAuth  = func(b AdminBook) string { return b.Author }
	getNarr  = func(b AdminBook) string { return b.Narrator }
	// getDate is a book's release date for the sort: when the work came out (an
	// edit or a community match), else the date its tags give (usually the
	// recording's) - dateExpr in SQL.
	getDate = func(b AdminBook) string { return cmp.Or(b.Published, b.Released) }
	// keySurname orders by the author's surname first (nameSortKey, registered as
	// the SQL function name_sort, so the SQL and the cursor agree).
	keySurname = sortKey{expr: "name_sort(b.author)", val: func(b AdminBook) any { return nameSortKey(b.Author) }}
)

// dateExpr is getDate in SQL.
const dateExpr = "COALESCE(NULLIF(b.published, ''), b.released)"

// ErrUnknownSort marks an admin list ordering that isn't one of adminSorts.
var ErrUnknownSort = errors.New("unknown sort")

// adminSorts are the admin list's orderings. Each ends in the book id (added by
// the query) so the keyset is total.
var adminSorts = map[string][]sortKey{
	"title":    {keyTitle},
	"author":   {blankLast("b.author", getAuth), textKey("b.author", getAuth), textKey("b.series", getSer), keyIndex, keyTitle},
	"series":   {blankLast("b.series", getSer), textKey("b.series", getSer), keyIndex, keyTitle},
	"surname":  {blankLast("b.author", getAuth), keySurname, textKey("b.author", getAuth), textKey("b.series", getSer), keyIndex, keyTitle},
	"narrator": {blankLast("b.narrator", getNarr), textKey("b.narrator", getNarr), keyTitle},
	// YYYY[-MM[-DD]] text orders by date, a bare year before that year's dates.
	"published": {blankLast(dateExpr, getDate), textKey(dateExpr, getDate), textKey("b.series", getSer), keyIndex, keyTitle},
	"added":     {{expr: "b.added_at", val: func(b AdminBook) any { return b.AddedAt }}},
	"duration":  {{expr: "b.duration", num: true, val: func(b AdminBook) any { return b.Duration }}},
	"size":      {{expr: "b.size", num: true, val: func(b AdminBook) any { return b.Size }}},
}

// AdminListOptions is one page request of the admin book list.
type AdminListOptions struct {
	Filter BookFilter
	Sort   string // title | author | surname | series | narrator | published | added | duration | size; "" = title
	Desc   bool
	Limit  int
	Cursor string
}

// AdminPage is one page of the admin book list.
type AdminPage struct {
	Books      []AdminBook `json:"books"`
	NextCursor string      `json:"next_cursor,omitempty"`
}

// adminCursor is the decoded keyset position. It names its ordering so a cursor
// can't be replayed against a different sort.
type adminCursor struct {
	Sort string            `json:"s"`
	Desc bool              `json:"d,omitempty"`
	Vals []json.RawMessage `json:"v"`
	ID   int64             `json:"id"`
}

// ListAdminBooks returns a page of books for the admin console, keyset-paginated
// over the chosen ordering (never OFFSET, so a deep page costs what the first does).
func (c *Catalog) ListAdminBooks(ctx context.Context, opt AdminListOptions) (*AdminPage, error) {
	if opt.Sort == "" {
		opt.Sort = "title"
	}
	keys, ok := adminSorts[opt.Sort]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownSort, opt.Sort)
	}
	if opt.Sort == "series" && opt.Filter.Series != "" {
		// One series' books, in their order in that series (not their main one's).
		keys = seriesOrderKeys(opt.Filter.Series)
	}
	keys = directed(keys, opt.Desc)
	if opt.Limit <= 0 || opt.Limit > 200 {
		opt.Limit = 60
	}
	where, args := opt.Filter.where("")
	dir, op := "ASC", ">"
	if opt.Desc {
		dir, op = "DESC", "<"
	}
	exprs := make([]string, 0, len(keys)+1)
	order := make([]string, 0, len(keys)+1)
	for _, k := range keys {
		exprs = append(exprs, k.expr)
		order = append(order, k.expr+" "+dir)
	}
	exprs = append(exprs, "b.id")
	order = append(order, "b.id "+dir)
	orderBy := strings.Join(order, ", ")

	if opt.Cursor != "" {
		vals, err := decodeAdminCursor(opt.Cursor, opt.Sort, opt.Desc, keys)
		if err != nil {
			return nil, err
		}
		where += " AND (" + strings.Join(exprs, ", ") + ") " + op + " (" + placeholders(len(vals)) + ")"
		args = append(args, vals...)
	}
	// Sort and page on ids alone, then compute the row's columns (several of them
	// subqueries) for that page only, not for every matching book.
	q := `SELECT ` + adminBookCols + `
		FROM (SELECT b.id FROM books b WHERE ` + where + ` ORDER BY ` + orderBy + ` LIMIT ?) page
		JOIN books b ON b.id = page.id JOIN libraries l ON l.id = b.library_id
		ORDER BY ` + orderBy
	args = append(args, opt.Limit+1)
	books, err := queryRows(ctx, c.db, scanAdminBook, q, args...)
	if err != nil {
		return nil, err
	}
	page := &AdminPage{Books: books}
	if len(page.Books) > opt.Limit {
		page.Books = page.Books[:opt.Limit]
		last := page.Books[len(page.Books)-1]
		cur := adminCursor{Sort: opt.Sort, Desc: opt.Desc, ID: last.id}
		for _, k := range keys {
			raw, err := json.Marshal(k.val(last))
			if err != nil {
				return nil, err
			}
			cur.Vals = append(cur.Vals, raw)
		}
		raw, err := json.Marshal(cur)
		if err != nil {
			return nil, err
		}
		page.NextCursor = base64.RawURLEncoding.EncodeToString(raw)
	}
	return page, nil
}

// decodeAdminCursor turns a cursor back into the keyset's bound values (one per
// sort key, then the id), refusing one minted for another ordering.
func decodeAdminCursor(s, sortName string, desc bool, keys []sortKey) ([]any, error) {
	bad := func(why string) error { return fmt.Errorf("%w: %s", ErrInvalidCursor, why) }
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, bad("not base64")
	}
	var cur adminCursor
	if err := json.Unmarshal(raw, &cur); err != nil {
		return nil, bad("malformed")
	}
	if cur.Sort != sortName || cur.Desc != desc || len(cur.Vals) != len(keys) {
		return nil, bad("minted for a different ordering")
	}
	vals := make([]any, 0, len(keys)+1)
	for i, k := range keys {
		if k.num {
			var f float64
			if err := json.Unmarshal(cur.Vals[i], &f); err != nil {
				return nil, bad("malformed value")
			}
			vals = append(vals, f)
			continue
		}
		var str string
		if err := json.Unmarshal(cur.Vals[i], &str); err != nil {
			return nil, bad("malformed value")
		}
		vals = append(vals, str)
	}
	return append(vals, cur.ID), nil
}

// placeholders returns n comma-separated SQL parameter marks.
func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

// FacetCount is one value of a facet and how many books have it.
type FacetCount struct {
	Value string `json:"value"`
	Count int    `json:"count"`
}

// LibraryCount is the library facet: books per library.
type LibraryCount struct {
	LibraryID int64 `json:"library_id"`
	Count     int   `json:"count"`
}

// BoolFacet counts the books for which a yes/no property holds and doesn't.
type BoolFacet struct {
	Yes int `json:"yes"`
	No  int `json:"no"`
}

// BookFacets is the facet panel for a filter: the total, and per dimension the
// counts with every OTHER filter applied (so each choice shows what it would give).
type BookFacets struct {
	Total          int            `json:"total"`
	Libraries      []LibraryCount `json:"libraries"`
	Formats        []FacetCount   `json:"formats"`
	Codecs         []FacetCount   `json:"codecs"`
	DirectPlayable BoolFacet      `json:"direct_playable"`
	HasCover       BoolFacet      `json:"has_cover"`
	HasChapters    BoolFacet      `json:"has_chapters"`
	Matched        BoolFacet      `json:"matched"`
	Edited         BoolFacet      `json:"edited"`
	// Genres and Tags are the most common labels (at most maxLabelFacets each,
	// and the one the list is filtered by), each named by the spelling most of
	// its books use.
	Genres []FacetCount `json:"genres"`
	Tags   []FacetCount `json:"tags"`
}

// maxLabelFacets bounds each label facet: a library can hold thousands of
// tags, and the filter panel shows the most common.
const maxLabelFacets = 100

// CountBooks is BookFacets' total alone: how many books match f, with none of
// the per-dimension counts (the Books screen's "N this week", server#225).
func (c *Catalog) CountBooks(ctx context.Context, f BookFilter) (int, error) {
	where, args := f.where("")
	var n int
	err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM books b WHERE `+where, args...).Scan(&n)
	return n, err
}

// BookFacets computes the facet counts for f.
func (c *Catalog) BookFacets(ctx context.Context, f BookFilter) (*BookFacets, error) {
	out := &BookFacets{}
	var err error
	where, args := f.where(facetLibrary)
	if out.Libraries, err = queryRows(ctx, c.db, func(rows *sql.Rows, lc *LibraryCount) error {
		return rows.Scan(&lc.LibraryID, &lc.Count)
	}, `SELECT b.library_id, COUNT(*) FROM books b WHERE `+where+` GROUP BY b.library_id ORDER BY b.library_id`, args...); err != nil {
		return nil, err
	}
	scanFacet := func(rows *sql.Rows, fc *FacetCount) error { return rows.Scan(&fc.Value, &fc.Count) }
	for _, d := range []struct {
		dim, col string
		dst      *[]FacetCount
	}{{facetFormat, "b.format", &out.Formats}, {facetCodec, "b.codec", &out.Codecs}} {
		where, args := f.where(d.dim)
		if *d.dst, err = queryRows(ctx, c.db, scanFacet,
			`SELECT `+d.col+`, COUNT(*) FROM books b WHERE `+where+` GROUP BY 1 ORDER BY 2 DESC, 1`, args...); err != nil {
			return nil, err
		}
	}
	for _, d := range []struct {
		kind, selected string
		dst            *[]FacetCount
	}{{FieldGenres, f.Genre, &out.Genres}, {FieldTags, f.Tag, &out.Tags}} {
		where, args := f.where(d.kind)
		if *d.dst, err = c.labelFacet(ctx, d.kind, d.selected, where, args); err != nil {
			return nil, err
		}
	}

	bools := []struct {
		dim, expr string
		filter    *bool
		dst       *BoolFacet
	}{
		{facetDirectPlayable, directPlayableExpr, f.DirectPlayable, &out.DirectPlayable},
		{facetHasCover, hasCoverExpr, f.HasCover, &out.HasCover},
		{facetHasChapters, hasChaptersExpr, f.HasChapters, &out.HasChapters},
		{facetMatched, matchedExpr, f.Matched, &out.Matched},
		{facetEdited, editedExpr, f.Edited, &out.Edited},
	}
	countYes := func(expr string) string { return `COALESCE(SUM(CASE WHEN ` + expr + ` THEN 1 ELSE 0 END), 0)` }
	// The total and every yes/no dimension that isn't itself filtered count the same
	// row set, so one pass does them all; a filtered one is counted without its own
	// filter.
	cols := []string{"COUNT(*)"}
	var unfiltered []*BoolFacet
	for _, d := range bools {
		if d.filter == nil {
			cols = append(cols, countYes(d.expr))
			unfiltered = append(unfiltered, d.dst)
		}
	}
	yes := make([]int, len(unfiltered))
	dest := []any{&out.Total}
	for i := range yes {
		dest = append(dest, &yes[i])
	}
	where, args = f.where("")
	if err := c.db.QueryRowContext(ctx,
		`SELECT `+strings.Join(cols, ", ")+` FROM books b WHERE `+where, args...).Scan(dest...); err != nil {
		return nil, err
	}
	for i, dst := range unfiltered {
		*dst = BoolFacet{Yes: yes[i], No: out.Total - yes[i]}
	}
	for _, d := range bools {
		if d.filter == nil {
			continue
		}
		where, args := f.where(d.dim)
		var total, n int
		if err := c.db.QueryRowContext(ctx,
			`SELECT COUNT(*), `+countYes(d.expr)+` FROM books b WHERE `+where, args...).Scan(&total, &n); err != nil {
			return nil, err
		}
		*d.dst = BoolFacet{Yes: n, No: total - n}
	}
	return out, nil
}

// labelFacet counts the books (over `books b` WHERE where) by each label of
// kind: the most common maxLabelFacets, ties alphabetical, each named by the
// spelling most of its books use (seriesName; ties alphabetical too), and the
// label the list is filtered by (selected, any case; "" for none) after them
// when it is less common, so its choice shows its own count rather than none.
func (c *Catalog) labelFacet(ctx context.Context, kind, selected, where string, args []any) ([]FacetCount, error) {
	type spelled struct {
		key, name string
		n         int
	}
	// A semi-join: the label index drives it, each book looked up once.
	rows, err := queryRows(ctx, c.db, func(r *sql.Rows, s *spelled) error { return r.Scan(&s.key, &s.name, &s.n) },
		`SELECT bl.label_key, bl.name, COUNT(*) FROM book_labels bl
		  WHERE bl.kind = ? AND bl.book_id IN (SELECT b.id FROM books b WHERE `+where+`)
		  GROUP BY bl.label_key, bl.name`, append([]any{kind}, args...)...)
	if err != nil {
		return nil, err
	}
	byKey := map[string]map[string]spelling{}
	counts := map[string]int{}
	for _, r := range rows {
		if byKey[r.key] == nil {
			byKey[r.key] = map[string]spelling{}
		}
		byKey[r.key][r.name] = spelling{books: r.n}
		counts[r.key] += r.n
	}
	out := make([]FacetCount, 0, len(byKey))
	for key, spellings := range byKey {
		out = append(out, FacetCount{Value: seriesName(spellings), Count: counts[key]})
	}
	slices.SortFunc(out, func(a, b FacetCount) int { return cmp.Or(b.Count-a.Count, compareFold(a.Value, b.Value)) })
	top := slices.Clip(out[:min(len(out), maxLabelFacets)])
	if key := labelKey(selected); key != "" {
		if i := slices.IndexFunc(out, func(fc FacetCount) bool { return labelKey(fc.Value) == key }); i >= len(top) {
			top = append(top, out[i])
		}
	}
	return top, nil
}

// PersonCount is one author or narrator and their books.
type PersonCount struct {
	Name     string  `json:"name"`
	Books    int     `json:"books"`
	Duration float64 `json:"duration"`
}

// MergeSuggestion is a set of spellings that look like one person ("Sanderson,
// Brandon" / "Brandon Sanderson", "J.R.R. Tolkien" / "J. R. R. Tolkien"). Merging
// overrides the field to Suggested on every book carrying another of the names
// (MergeSpellings, asked for by the console); the server never merges on its own.
type MergeSuggestion struct {
	Names     []string `json:"names"`
	Suggested string   `json:"suggested"`
	Books     int      `json:"books"`
	// OtherBooks is how many books a merge rewrites: those whose whole credit is
	// one of the other spellings (Books counts the suggested one's too).
	OtherBooks int `json:"other_books"`
}

// PeopleAggregate lists the distinct values of a people field with counts, plus
// the spellings that look like duplicates.
type PeopleAggregate struct {
	People      []PersonCount
	Suggestions []MergeSuggestion
	Unknown     int // books whose field names nobody (blank, or only joiners)
	// Books is the books the aggregate covers, each once (People's counts can
	// sum to more: a co-credited book counts for each name, fe#614).
	Books int
}

// The people fields an aggregate can be taken over; constant queries per field,
// with one slot for the library and scope filter (aggregateScope).
const (
	PeopleAuthors   = "author"
	PeopleNarrators = "narrator"
)

var peopleQueries = map[string]string{
	PeopleAuthors: `SELECT author, COUNT(*), COALESCE(SUM(duration), 0) FROM books
		WHERE %s GROUP BY author`,
	PeopleNarrators: `SELECT narrator, COUNT(*), COALESCE(SUM(duration), 0) FROM books
		WHERE %s GROUP BY narrator`,
}

// aggregateScope is the WHERE fragment (over `books`) limiting an aggregate to
// one library (libraryID; 0 is every library, and then no condition is written,
// so the query plan never carries an `? = 0 OR` the planner can't see past,
// server#225) and a caller's scope: nil is unrestricted (the admin console), else
// only the books of the scope's library that it grants, so a scoped player never
// counts a book outside the grant.
func aggregateScope(libraryID int64, scope *Scope) (string, []any) {
	frag, args := bookLibraryIDs, []any(nil)
	if libraryID != 0 {
		frag, args = frag+` AND library_id = ?`, append(args, libraryID)
	}
	if scope != nil {
		filter, fargs := scopesFilterSQL("library_id", "rel_path", []Scope{*scope})
		frag, args = frag+` AND `+filter, append(args, fargs...)
	}
	return frag, args
}

// People aggregates the authors or narrators (field = PeopleAuthors/PeopleNarrators)
// of one library, or all of them (libraryID 0), within scope (nil = every book).
// A credit counts for each person it names (names.Split): a "Michael Kramer, Kate
// Reading" book counts for both, and the author=/narrator= filter finds it by
// either. The merge suggestions stay over whole credits, since a merge rewrites
// the whole field of every book carrying a spelling.
func (c *Catalog) People(ctx context.Context, field string, libraryID int64, scope *Scope) (*PeopleAggregate, error) {
	frag, fargs := aggregateScope(libraryID, scope)
	out, credits, err := c.people(ctx, field, frag, fargs)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(credits, byNameFold)
	out.Suggestions = mergeSuggestions(credits)
	return out, nil
}

// people is People over the books frag (a WHERE fragment over the bare books
// table, with its fargs) selects: aggregateScope's, or the OPDS feeds'
// ebookScope. It returns the whole credits naming someone too, for People's
// merge suggestions, and leaves out.Suggestions empty.
func (c *Catalog) people(ctx context.Context, field, frag string, fargs []any) (*PeopleAggregate, []PersonCount, error) {
	q, ok := peopleQueries[field]
	if !ok {
		return nil, nil, fmt.Errorf("unknown people field %q", field)
	}
	rows, err := c.db.QueryContext(ctx, fmt.Sprintf(q, frag), fargs...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	out := &PeopleAggregate{People: []PersonCount{}, Suggestions: []MergeSuggestion{}}
	var credits []PersonCount
	for rows.Next() {
		var p PersonCount
		if err := rows.Scan(&p.Name, &p.Books, &p.Duration); err != nil {
			return nil, nil, err
		}
		out.Books += p.Books
		// A credit naming nobody (blank, or only joiners such as ",") is unknown,
		// so the people and the unknown still account for every book.
		if len(creditNames(p.Name)) == 0 {
			out.Unknown += p.Books
			continue
		}
		credits = append(credits, p)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	people := map[string]int{} // name -> index in out.People
	for _, cr := range credits {
		for _, name := range creditNames(cr.Name) {
			i, seen := people[name]
			if !seen {
				i = len(out.People)
				people[name] = i
				out.People = append(out.People, PersonCount{Name: name})
			}
			out.People[i].Books += cr.Books
			out.People[i].Duration += cr.Duration
		}
	}
	slices.SortFunc(out.People, byNameFold)
	return out, credits, nil
}

// byNameFold orders people by name, as compareFold.
func byNameFold(a, b PersonCount) int { return compareFold(a.Name, b.Name) }

// compareFold orders names case-insensitively, then exactly (so only equal
// names compare equal).
func compareFold(a, b string) int {
	return cmp.Or(strings.Compare(strings.ToLower(a), strings.ToLower(b)), strings.Compare(a, b))
}

func lessFold(a, b string) bool { return compareFold(a, b) < 0 }

// mergeSuggestions groups people whose names share a names.PersonKey. The suggested
// spelling is the one with the most books; on a tie the natural "Given Surname"
// form beats "Surname, Given", then alphabetical.
func mergeSuggestions(people []PersonCount) []MergeSuggestion {
	groups := map[string][]PersonCount{}
	var order []string
	for _, p := range people {
		k := names.PersonKey(p.Name)
		if k == "" {
			continue
		}
		if _, seen := groups[k]; !seen {
			order = append(order, k)
		}
		groups[k] = append(groups[k], p)
	}
	out := []MergeSuggestion{}
	for _, k := range order {
		g := groups[k]
		if len(g) < 2 {
			continue
		}
		best := g[0]
		s := MergeSuggestion{}
		for _, p := range g {
			s.Names = append(s.Names, p.Name)
			s.Books += p.Books
			if betterSpelling(p, best) {
				best = p
			}
		}
		s.Suggested = best.Name
		s.OtherBooks = s.Books - best.Books // the names in a group are distinct
		out = append(out, s)
	}
	return out
}

// betterSpelling reports whether p should be suggested over best (see
// mergeSuggestions).
func betterSpelling(p, best PersonCount) bool {
	if p.Books != best.Books {
		return p.Books > best.Books
	}
	_, _, pRev := names.Reversed(p.Name)
	_, _, bestRev := names.Reversed(best.Name)
	if pRev != bestRev {
		return !pRev
	}
	return lessFold(p.Name, best.Name)
}

// SeriesCount is one series and the books the server holds in it.
type SeriesCount struct {
	Name      string    `json:"name"`
	Author    string    `json:"author"` // the most common author among its books
	Books     int       `json:"books"`
	Duration  float64   `json:"duration"`
	Positions []float64 `json:"positions"` // distinct non-zero positions held (a range's each: heldPositions), ascending
	// ExtraBooks is how many of Books are in it beyond their main series (through
	// more_series); 0 without memberships.
	ExtraBooks int `json:"extra_books"`
}

// Series aggregates the series of one library (or all, libraryID 0) within scope
// (nil = every book): books, the positions held (so a client can mark gaps; a
// book at a range holds every position in it, heldPositions) and the dominant
// author. With memberships a book
// counts in every series it is in (its more_series too), at its position there;
// without, only in its main series (what a client that places books by
// series_index can show). With memberships a book that has no number of its own
// holds the position its title states (place; nil for none), as the player's
// series page places it.
//
// A series is every spelling with one seriesKey, its counts merged and named by
// seriesName; a series= filter on that name finds all its books (seriesFilter).
func (c *Catalog) Series(ctx context.Context, libraryID int64, scope *Scope, memberships bool, place TitlePlace) ([]SeriesCount, error) {
	frag, fargs := aggregateScope(libraryID, scope)
	return c.series(ctx, frag, fargs, memberships, place)
}

// series is Series over the books frag (a WHERE fragment over the bare books
// table, with its fargs) selects: aggregateScope's, or the OPDS feeds'
// ebookScope.
func (c *Catalog) series(ctx context.Context, frag string, fargs []any, memberships bool, place TitlePlace) ([]SeriesCount, error) {
	// Without memberships, only main series: the narrower query of the books
	// that have one, with no list to read.
	q := `SELECT series, author, series_index, series_index_end, '[]', duration, ` + matchedExpr + `, '' FROM books b
		  WHERE series <> '' AND ` + frag
	if memberships {
		titleCol := `''` // the title place reads: never of a book whose number an admin cleared
		if place != nil {
			titleCol = `CASE WHEN series_index <= 0 AND ` + titleSaysBook("b") + ` AND NOT (` + unnumberedExpr("b") + `) THEN title ELSE '' END`
		}
		q = `SELECT series, author, series_index, series_index_end, more_series, duration, ` + matchedExpr + `, ` + titleCol + ` FROM books b
		  WHERE (series <> '' OR more_series <> '[]') AND ` + frag
	}
	rows, err := c.db.QueryContext(ctx, q, fargs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type acc struct {
		SeriesCount
		authors   map[string]int
		pos       map[float64]bool
		spellings map[string]spelling
	}
	bySeries := map[string]*acc{}
	var titled Book // what place reads of a row, one for them all
	for rows.Next() {
		var series, author, more, title string
		var idx, idxEnd, dur float64
		var matched bool
		if err := rows.Scan(&series, &author, &idx, &idxEnd, &more, &dur, &matched, &title); err != nil {
			return nil, err
		}
		list := SeriesList(SeriesRef{Name: series, Position: idx, PositionEnd: idxEnd}, more) // each series once
		if title != "" && len(list) == 1 && list[0].Position <= 0 {
			titled.Title, titled.SeriesList = title, list
			list[0].Position, list[0].PositionEnd = place(&titled)
		}
		for i, s := range list {
			k := seriesKey(s.Name)
			a := bySeries[k]
			if a == nil {
				a = &acc{SeriesCount: SeriesCount{Positions: []float64{}}, authors: map[string]int{},
					pos: map[float64]bool{}, spellings: map[string]spelling{}}
				bySeries[k] = a
			}
			a.Books++
			a.Duration += dur
			if i > 0 || series == "" {
				a.ExtraBooks++
			}
			if author != "" {
				a.authors[author]++
			}
			for _, p := range heldPositions(s) {
				if !a.pos[p] {
					a.pos[p] = true
					a.Positions = append(a.Positions, p)
				}
			}
			sp := a.spellings[s.Name]
			sp.books++
			if matched {
				sp.matched++
			}
			a.spellings[s.Name] = sp
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]SeriesCount, 0, len(bySeries))
	for _, a := range bySeries {
		sort.Float64s(a.Positions)
		for name, n := range a.authors {
			if n > a.authors[a.Author] || (n == a.authors[a.Author] && lessFold(name, a.Author)) {
				a.Author = name
			}
		}
		a.Name = seriesName(a.spellings)
		out = append(out, a.SeriesCount)
	}
	sort.Slice(out, func(i, j int) bool { return lessFold(out[i].Name, out[j].Name) })
	return out, nil
}

// heldPositions is the positions a book at s holds in its series: none for no
// position, its position, and for a range (an omnibus of books 1-3) its start,
// every whole number after it up to its end, and its end ("2.5-4" holds 2.5, 3
// and 4), so a client marking gaps sees none inside an omnibus it holds.
func heldPositions(s SeriesRef) []float64 {
	if s.Position <= 0 {
		return nil
	}
	out := []float64{s.Position}
	if s.PositionEnd <= s.Position {
		return out
	}
	for p := math.Floor(s.Position) + 1; p < s.PositionEnd; p++ {
		out = append(out, p)
	}
	return append(out, s.PositionEnd)
}

// spelling is how many of a series' books spell it one way, and how many of
// those are matched to the community's records.
type spelling struct{ books, matched int }

// seriesName is the name a series of several spellings goes by: the one its
// matched books use most (a community match writes the community's spelling),
// else the one most of its books use; ties go to the first alphabetically.
func seriesName(spellings map[string]spelling) string {
	best, bs := "", spelling{}
	for name, s := range spellings {
		if best == "" || s.matched > bs.matched || (s.matched == bs.matched &&
			(s.books > bs.books || (s.books == bs.books && name < best))) {
			best, bs = name, s
		}
	}
	return best
}
