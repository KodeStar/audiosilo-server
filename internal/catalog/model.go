// Package catalog stores and queries the audiobook index: libraries, per-user
// access grants and books (with files and chapters). It keeps the FTS5 search
// table in sync on every book upsert/delete. The index is derived from a
// filesystem scan and can be rebuilt at any time.
package catalog

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kodestar/audiosilo-server/internal/media"
	"github.com/kodestar/audiosilo-server/internal/metadata"
	"github.com/kodestar/audiosilo-server/internal/store"
)

// ViewHybrid is the default library view (filesystem browse + indexed metadata).
const ViewHybrid = "hybrid"

// Library is a configured root of books or podcast shows. For books, its shape (single-file books,
// folder-per-book, multi-file parts) is auto-detected per folder by the scanner;
// there is no library-wide layout setting. Folders the detector gets wrong can be
// corrected with a per-folder override (see folder_overrides.go).
type Library struct {
	Kind        string `json:"kind"`
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Root        string `json:"root"`
	DefaultView string `json:"default_view"`
	// SortOrder is the library's display order (lower first). It also breaks ties
	// when de-duplicating identical copies of a book across libraries.
	SortOrder int `json:"sort_order"`
	// ScanSchedule ("" = none) and IgnorePatterns are admin settings (see
	// library.ParseSchedule and library.ParseIgnore), kept off the player wire; the
	// admin library list carries them.
	ScanSchedule   string   `json:"-"`
	IgnorePatterns []string `json:"-"`
	// MetadataSource is where its books' title, author, series and position come
	// from first (MetadataFromTags or MetadataFromPath); an admin setting too.
	MetadataSource string `json:"-"`
	// ReadalongFromNarration lets the Bridge make a read-along for a book with
	// no ebook of its own, from its narration (Bridge Phase 3d; a books library
	// only, off by default); an admin setting, off the player wire too.
	ReadalongFromNarration bool `json:"-"`
}

// A library's MetadataSource: the files' tags first (the default), or the folder
// layout first (metadata.FromPathLayout). The other fills what the first leaves
// empty.
const (
	MetadataFromTags = "tags"
	MetadataFromPath = "path"
)

// ErrInvalidMetadataSource marks a library metadata source other than
// MetadataFromTags or MetadataFromPath.
var ErrInvalidMetadataSource = errors.New(`metadata_source must be "tags" or "path"`)

// checkMetadataSource defaults an unset metadata source to MetadataFromTags and
// refuses one that is neither.
func checkMetadataSource(l *Library) error {
	switch l.MetadataSource {
	case "":
		l.MetadataSource = MetadataFromTags
	case MetadataFromTags, MetadataFromPath:
	default:
		return ErrInvalidMetadataSource
	}
	return nil
}

// Book is an indexed audiobook (single file or a folder of files).
type Book struct {
	Episode     *PodcastEpisodeInfo `json:"episode,omitempty"`
	ID          int64               `json:"id"`
	LibraryID   int64               `json:"library_id"`
	RelPath     string              `json:"rel_path"`
	IsFolder    bool                `json:"is_folder"`
	Title       string              `json:"title"`
	Author      string              `json:"author"`
	Series      string              `json:"series"`
	SeriesKey   string              `json:"-"` // stored main series key for placement on community rails
	SeriesIndex float64             `json:"series_index"`
	// SeriesIndexEnd is the end of a main series position that is a range (an
	// omnibus of books 1-3: SeriesIndex 1, SeriesIndexEnd 3); 0, and omitted,
	// when it isn't one, so a client that knows only SeriesIndex reads the start.
	SeriesIndexEnd float64 `json:"series_index_end,omitempty"`
	// SeriesUnnumbered: an admin cleared the book's number in Series
	// (unnumberedExpr), so nothing reads one from its title either
	// (meta.BookPosition); omitted otherwise, for a number never set too.
	SeriesUnnumbered bool `json:"series_unnumbered,omitempty"`
	// SeriesList is every series the book is in, its main one (Series) first,
	// with its position in each - present only for a book in more than one (see
	// FieldMoreSeries); a client otherwise reads Series/SeriesIndex.
	SeriesList  []SeriesRef `json:"series_list,omitempty"`
	Narrator    string      `json:"narrator"`
	Duration    float64     `json:"duration"`
	ASIN        string      `json:"asin,omitempty"`
	ISBN        string      `json:"isbn,omitempty"`
	CoverPath   string      `json:"-"`
	Format      string      `json:"format"`
	Codec       string      `json:"codec,omitempty"` // audio codec (ffprobe); "" when unknown
	Size        int64       `json:"size"`
	MTime       int64       `json:"-"`
	AddedAt     string      `json:"added_at,omitempty"` // RFC3339; filesystem birth time (scanner)
	ContentHash string      `json:"-"`
	// Published (YYYY[-MM[-DD]]) and Description come only from an Audiobookshelf
	// metadata.json, an edit or a community match today (never a tag: a tag's date
	// is Released). Published rides on every player book; Description can
	// be long, so only GetBook (the single-book read behind the item endpoint)
	// loads it, leaving list, search and recent pages small.
	Published   string `json:"published,omitempty"`
	Description string `json:"description,omitempty"`
	// Subtitle, Publisher and Language come from an Audiobookshelf metadata.json,
	// an edit or a community match. Abridged likewise: nil (omitted) when nothing
	// says, so a client never reads "unknown" as "unabridged". Genres come from
	// the genre tag too (metadata.SplitGenres), Tags only from the ABS file or an
	// edit (see labels.go); both ride on every player book, list pages included,
	// so a client can filter a library it has loaded by them.
	Subtitle  string   `json:"subtitle,omitempty"`
	Publisher string   `json:"publisher,omitempty"`
	Language  string   `json:"language,omitempty"`
	Abridged  *bool    `json:"abridged,omitempty"`
	Genres    []string `json:"genres,omitempty"`
	Tags      []string `json:"tags,omitempty"`
	// TagASIN, TagISBN and TagLanguage are what the file's tags say (books.tag_*,
	// migration 0067): HINTS a community match sends (matchrun.QueryFor, after an
	// Audiobookshelf hint), never the book's identifiers, so a tagged book is not
	// matched by them. Scanned, never edited, never on the wire; only GetBook and
	// a match run's list of books read them.
	TagASIN     string `json:"-"`
	TagISBN     string `json:"-"`
	TagLanguage string `json:"-"`
	// HintASIN and HintISBN are the identifiers an Audiobookshelf import gave
	// the book (book_hints, migration 0074): HINTS a community match sends ahead
	// of the tags' (matchrun.QueryFor), never the book's identifiers, never on
	// the wire. Only GetBook and a match run's list of books read them.
	HintASIN string `json:"-"`
	HintISBN string `json:"-"`
	// Matched is whether the book is matched (an ASIN, an ISBN or a recorded
	// community match: matchedExpr). Only ImportBooks reads it.
	Matched bool `json:"-"`
	// MatchWorkID and MatchRecordingID are the book's recorded community match
	// (book_matches, migration 0069), "" for none: only a match run's list of
	// books reads them (a refresh looks an identifier-less book up by its work).
	MatchWorkID      string `json:"-"`
	MatchRecordingID string `json:"-"`
	// WorkID is the community work the book is a recording of (workIDExpr: its
	// recorded match, else the work its ASIN or ISBN resolved to), set on every
	// read of a book; "", and omitted, when unknown. Books sharing it are other
	// recordings of one work (OtherRecordings, server#241).
	WorkID string `json:"work_id,omitempty"`
	// Released is the date the file's tags give (metadata.ReleaseDate), usually
	// the recording's: scanned, never edited, and only the admin list's
	// release-date sort reads it (where a book has no Published).
	Released string `json:"-"`
	// HasCover reports cover art (a sibling image or embedded art); nil until a
	// scan has checked. Set by the scanner; read by the admin catalog.
	HasCover *bool `json:"-"`
	// ArtVersion is the scan's reading of the book's cover art file
	// (FileArtVersion: its sidecar image, else its first audio file), which
	// UpsertBook records as its cover art identity; "" when the file couldn't be
	// read. Index-only, never on the wire.
	ArtVersion string `json:"-"`
	// CoverVersion is a short opaque token that changes when the cover art does
	// (a client appends it to cover URLs as a cache-buster): the hash of
	// books.cover_art (CoverVersion), set whenever the book is indexed (the art
	// file's own version, ArtVersion) and when a custom cover is set or removed,
	// and moved to the art's own version by a thumbnail of it. CoverColor is the cover's palette for the player's themed
	// screens, read from a thumbnail of the art (RecordCoverColors); absent until
	// one has been made for this version.
	CoverColor   *CoverColor `json:"cover_color,omitempty"`
	CoverVersion string      `json:"cover_version,omitempty"`
	// Generated is set (and true) when the book has characters, recaps or a
	// description the Bridge generated (.audiosilo/ attachments, read from
	// books.attachments_sig: GeneratedParts.Any()), so a player asks /meta only
	// for a book with an ASIN/ISBN or this; omitted otherwise.
	Generated bool `json:"generated,omitempty"`
	// GeneratedParts is which of those parts its signature names (sigParts), so
	// /meta reads only parts the book has; on the wire as generated_parts, a
	// list of "characters", "recaps" and "description" beside the bool (which
	// older players read), omitted with none (server#218).
	GeneratedParts metadata.AttachmentParts `json:"generated_parts,omitzero"`
	// ScanError is what went wrong reading the book's files when it was last indexed
	// (a code; "" = nothing), in which file (library-relative) and the tool's
	// message. SuspectParts is how many separate books its parts look like (0 = one;
	// nil = not checked). SplitParent is the folder holding it when it is one disc of
	// a book split across disc folders ("" = not; see books.split_parent). Set by the
	// scanner; read by the Health page.
	ScanError       string `json:"-"`
	ScanErrorFile   string `json:"-"`
	ScanErrorDetail string `json:"-"`
	SuspectParts    *int   `json:"-"`
	SplitParent     string `json:"-"`
	// ABS is the Audiobookshelf metadata.json in a folder book's folder: its
	// signature from the scan's walk, then what it says from enrich. Set by the
	// scanner for folder books only; UpsertBook records it (books.abs_*).
	ABS ABSReading `json:"-"`
	// Attachments are the book's .audiosilo/ files (catalog/attachments.go): their
	// signature from the scan's walk, then what they say from enrich. Set by the
	// scanner; UpsertBook records them (books.attachments_*, book_attachments).
	Attachments AttachmentsReading `json:"-"`
	// Ebook is the book's ebook (books.ebook_path, Bridge Phase 3b), set on every
	// read of a book; nil, and omitted, when it has none. EbookFile is the scan's
	// reading of it (the walk's candidate, then checked: library.checkEbook);
	// UpsertBook records it, or keeps what is stored when it is Unread.
	Ebook     *Ebook       `json:"ebook,omitempty"`
	EbookFile EbookReading `json:"-"`
	// ReadCutShort: the scan's read of one of the book's files was cut short or
	// refused (metadata.Metadata.TagsUnread: a share that stopped answering), or
	// ran out of time for its length (an ffprobe time-out, or ProbeTimedOut with
	// none: library.readCutShort), or one is no regular file (a FIFO), or a look
	// at a file beside the audio (a cover, an ebook, a metadata.json, an
	// attachment) was given up on (library.givenUp), so what the book holds is
	// unknown, not empty.
	// UpsertBook then rewrites nothing of a book indexed before but its read
	// problem (recordReadProblem); a new one is written with what the scan has
	// (the path's names).
	ReadCutShort bool `json:"-"`
	// LengthOnly narrows ReadCutShort: every file's tags were read and only a
	// length ran out of time or a file is no regular file (BookFile.LengthUnread),
	// no read cut short or refused. A share that stopped answering comes back, but a length can run
	// out of time on every scan (a damaged part), and the stored book kept each
	// time would hold a file list of the day it first did. So such a book is
	// kept only while its files are the stored ones (sameFiles): with a part
	// added, gone, renamed or changed UpsertBook writes it whole, the part's
	// problem with it, and clears ReadCutShort to say so. A book it keeps is
	// given today's length revision (durationRev), as a read for the
	// revision would keep it again (server#452).
	LengthOnly bool `json:"-"`
	// LengthsRead narrows ReadCutShort the other way: only tags went unread
	// (the in-process read cut short) and every file's length was read all the
	// same (ffprobe answered: metadata.Metadata.LengthRead), so the length,
	// codec and chapters are known though the names are not. UpsertBook keeps
	// the stored names and cover flag. While the paths match, recordLengths
	// writes the length revision, lengths and file signatures. The recorded
	// problem brings the next scan back to the file whose tags timed out.
	LengthsRead bool `json:"-"`
	// ReadRoot is the library folder the book was read under, for a read that
	// may outlast a change to it (an on-demand index, which goes on past its
	// request): UpsertBook writes nothing (ErrRootChanged) once the library's
	// root is no longer it, as the book's path names a file under the old
	// folder. "" for no check (a scan's batch writes).
	ReadRoot string `json:"-"`
	// LengthUncounted: one of the book's files is a VBR MP3 with no Xing or
	// VBRI header whose frames the scan could not count for now (a read error,
	// a deadline beside other reads: metadata.Metadata.LengthUncounted, never
	// a count out of its own time read alone, CountOutOfTime), its length
	// ffprobe's estimate. UpsertBook then writes books.duration_rev 0, no
	// revision, so the next scan reads the book again (SRV-16).
	LengthUncounted bool `json:"-"`
	// ProbeUnsure records a completed index without ffprobe that found no duration or codec.
	ProbeUnsure bool `json:"-"`
	// FoundAdded is when each of the book's audio files first appeared on disk
	// as the scan's discovery read it (its lstat: the birth time where that
	// carries one, else the mtime; Unix seconds), in Files' order, or the
	// book's own file's for a single-file book. Set by the scanner only, so the
	// added_at it stamps needs no second lstat a file (library.stampAddedAt).
	FoundAdded []int64 `json:"-"`
	// CoverSeen: the scan's discovery walk listed an image the book's sidecar
	// cover rule would take (library.coversOfWalk). A book stored with no
	// sidecar cover is then read again though its audio is unchanged, so a
	// cover put beside it is found. Set by the scanner only.
	CoverSeen bool `json:"-"`
	// Readalong is the state of the book's read-along map (Bridge Phase 3c,
	// readalong.go), set by the api on GET /libraries/{id}/item only (never a
	// list row); nil, and omitted, with no ebook or no valid map.
	Readalong *Readalong `json:"readalong,omitempty"`
	// OtherRecordings are the caller's other recordings of the book's community
	// work (OtherRecordings, server#241), list shape, set by the api on GET
	// /libraries/{id}/item only, with metadata on; nil, and omitted, for none.
	OtherRecordings []Book             `json:"other_recordings,omitempty"`
	Files           []BookFile         `json:"files,omitempty"`
	Chapters        []metadata.Chapter `json:"chapters,omitempty"`
	// ChaptersSource is "community" when Chapters are a community chapter list
	// fitted onto the audio, "generated" when they are the chapters the Bridge
	// found in the narration (its chapters.json), "edited" when they are an
	// admin's own list made in the console (chapter_edits), rather than the
	// files' own (books.chapters_source); for a podcast episode, where the
	// Bridge found its chapters (ChaptersFromID3Chap and the others,
	// PodcastChapterSource); omitted otherwise. Set by GetBook (single-book
	// reads).
	ChaptersSource string `json:"chapters_source,omitempty"`

	// DirectPlayable, when set, reports whether the audio plays natively in
	// browsers as the server serves it (so the client knows when to request
	// ?transcode=1): PlaysInBrowsers, its format, codec and every file's
	// container, or PlaysRemuxed while the server remuxes MP3 in Matroska.
	// Computed by the API for single-book responses; nil/omitted in list views.
	DirectPlayable *bool `json:"direct_playable,omitempty"`

	// DedupKey groups copies of the same logical book (across libraries, and later
	// across servers) so a client can collapse duplicates. It is a display-grouping
	// HINT, not an identity - never key durable state on it. Set on de-duplicated
	// list responses (search / recent).
	DedupKey string `json:"dedup_key,omitempty"`
	// MultiFile reports whether the book has more than one audio file (a multipart
	// book). Used to rank copies when de-duplicating (a single file beats a
	// multipart copy). Set on de-duplicated list responses; nil/omitted elsewhere.
	MultiFile *bool `json:"multi_file,omitempty"`
	// OtherLocations are the same book's other (non-winning) copies in a
	// de-duplicated list, so a client can show "also on X" and let the user switch.
	OtherLocations []BookLocation `json:"other_locations,omitempty"`
}

// CoverColor is a cover's palette (media.Palette): Bg its dominant colour; Accent
// a vibrant one that reads against Bg and OnAccent white or black for text on it,
// both "" when the cover has none.
type CoverColor = media.Palette

// BookLocation points at one copy of a book in a particular library - used to
// list the non-winning copies behind a de-duplicated search/recent result.
type BookLocation struct {
	LibraryID   int64  `json:"library_id"`
	LibraryName string `json:"library_name"`
	Path        string `json:"path"`
	Format      string `json:"format,omitempty"`
	Size        int64  `json:"size,omitempty"`
	MultiFile   bool   `json:"multi_file,omitempty"`
}

// BookFile is one audio file belonging to a multi-file book.
type BookFile struct {
	RelPath  string  `json:"rel_path"`
	Seq      int     `json:"seq"`
	Duration float64 `json:"duration"`
	Format   string  `json:"format"`
	// Codec is this part's audio codec (ffprobe); admin-console only, since the
	// player reads the book-level codec.
	Codec string `json:"-"`
	Size  int64  `json:"size"`
	// LengthUnread: the scan's read of this file ran out of time for its length,
	// or it is no regular file (Book.LengthOnly), so its size isn't held against
	// the stored one's: it may be the file that changed, its new length not known
	// yet.
	LengthUnread bool `json:"-"`
}

// Catalog provides indexed reads/writes over the store.
type catalogDB interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	WithTx(context.Context, string, func(*sql.Tx) error) error
	// ExecUserState and WithUserStateTx write only user state (the tables
	// store's userStateTables lists): on a store.DB they leave the content
	// caches warm.
	ExecUserState(context.Context, string, ...any) (sql.Result, error)
	WithUserStateTx(context.Context, string, func(*sql.Tx) error) error
	// ExecDurable is ExecContext committed durably (store.DB.WithDurableTx): for
	// a write that takes access away (a share's grant, rule or the share itself).
	ExecDurable(context.Context, string, string, ...any) (sql.Result, error)
	// WithDurableTx is WithTx committed durably, for a transaction that takes
	// access away.
	WithDurableTx(context.Context, string, func(*sql.Tx) error) error
	// WithReadTx runs its reads on one snapshot (store.DB.WithReadTx).
	WithReadTx(context.Context, func(*sql.Tx) error) error
	Ping(context.Context) error
}

type Catalog struct {
	db  catalogDB
	now func() time.Time
	// podcastChanged hears that a podcast episode's index row was written
	// (SetPodcastChanged): atomic, as the startup scan indexes before the
	// Bridge is wired.
	podcastChanged atomic.Pointer[func(int64, string)]
	// podcastNotice hears a podcast show's news for the admin's notifications
	// (SetPodcastNotice): atomic for the same reason.
	podcastNotice atomic.Pointer[PodcastListener]
	// onChange hears that a book's index row was written (OnBookChange): the
	// listeners, replaced whole (copy-on-write) by each registration.
	onChange          atomic.Pointer[[]func()]
	onChangeMu        sync.Mutex
	podcastStreamsMu  sync.Mutex
	podcastStreams    map[Ref]int
	podcastScheduleMu sync.Mutex
	podcastVisit      Ref
	// libs is GetLibrary's rows while no content is written.
	libs store.GenMap[int64, Library]
	// dups is duplicateSets' groups while no content is written and no
	// listener starts or drops a book (duplicatecache.go).
	dups store.GenMap[dupKey, dupFound]
	// exportPaged, tests only, runs after each page ExportLibraryBooks reads.
	exportPaged func()
	// chunkKeyPaths, tests only, is KeyPaths' transaction size when not 0
	// (keyPathsChunk, the package's, otherwise).
	chunkKeyPaths int
	// spellLooked, tests only, runs as each of Spelling's looks at the disk
	// begins (ownEntry).
	spellLooked func()
	// listed is the folder listings Spelling's look at the disk reads
	// (ownEntry), kept a few seconds, and the API's stream and /fs too
	// (DirNames): one cache of names for every spelling check.
	listed *metadata.DirNames
	// rekeyMemos is each library's scan-end re-key memo (RekeyLibrary).
	rekeyMemosMu sync.Mutex
	rekeyMemos   map[int64]rekeyMemo
	// audibleUndone is, by account, the titles whose "Not this book" was
	// undone since the account's last complete poll (audibleUndo): a poll in
	// flight may have read them as rejected.
	audibleUndoneMu sync.Mutex
	audibleUndone   map[string]map[string]bool
	// memoRekeyFrom, tests only, is rekeyMemoFrom when not 0.
	memoRekeyFrom int
	// rekeyLooked, tests only, runs as rekeyOne looks at a path.
	rekeyLooked func(p string)
}

// OnBookChange adds f to the listeners that hear, after the fact and without
// blocking, that a book was indexed or edited (UpsertBook, EditBook, EditBooks,
// BackfillASIN, ClearCommunityMatches, a library's new metadata source
// re-resolving its books in ResolveSources), its custom cover set or removed, or
// its art file replaced in place (SetArtVersions):
// what a background check of the books may want to look at again. f must return
// at once; nil is ignored. Safe to call while the catalog is in use.
func (c *Catalog) OnBookChange(f func()) {
	if f == nil {
		return
	}
	c.onChangeMu.Lock()
	defer c.onChangeMu.Unlock()
	var fs []func()
	if old := c.onChange.Load(); old != nil {
		fs = append(fs, *old...)
	}
	fs = append(fs, f)
	c.onChange.Store(&fs)
}

// SetPodcastChanged sets the one listener told, after each podcast show's
// index commits, about each episode path it wrote (the Bridge wakes media
// requests waiting on it); nil clears it. Safe while the catalog is in use.
func (c *Catalog) SetPodcastChanged(f func(lib int64, path string)) {
	if f == nil {
		c.podcastChanged.Store(nil)
		return
	}
	c.podcastChanged.Store(&f)
}

// PodcastListener hears a podcast show's news for the admin's notifications
// (notify.PodcastEvent and notify.Service.Deliver): new episodes
// (IndexPodcastShow) and a feed failing or back (FoldPodcastJob).
type PodcastListener struct {
	// Event is the feed event a notice is recorded as: its kind ("" records
	// none), data and dedup key (an event of that kind and key already in the
	// feed records nothing again). It runs inside the write's transaction, so
	// it only builds values.
	Event func(PodcastNotice) (kind string, data map[string]any, dedup string)
	// Deliver sends a recorded event on (the destinations), once the write's
	// transaction has committed.
	Deliver func(context.Context, ServerEvent)
}

// SetPodcastNotice sets the one listener of a podcast show's news; nil clears
// it. The event is recorded in the same transaction as the write that found the
// news (a failing feed's failing_announced with it, so a crash between the two
// can neither lose the notice nor tell "back" for one never sent), then
// delivered on the writer's goroutine after the commit. Safe while the
// catalog is in use.
func (c *Catalog) SetPodcastNotice(l *PodcastListener) {
	c.podcastNotice.Store(l)
}

// recordPodcastNotice records n (nil for none) as the listener's event in tx,
// and returns the event to deliver once tx commits (nil for none: no
// listener, no event, or one already recorded under its dedup key).
func (c *Catalog) recordPodcastNotice(ctx context.Context, tx *sql.Tx, n *PodcastNotice) (*ServerEvent, error) {
	l := c.podcastNotice.Load()
	if n == nil || l == nil {
		return nil, nil
	}
	kind, data, dedup := l.Event(*n)
	if kind == "" {
		return nil, nil
	}
	s := c.onSnapshot(tx)
	if dedup != "" {
		if seen, err := s.ServerEventSeen(ctx, kind, dedup); err != nil || seen {
			return nil, err
		}
	}
	ev, err := s.RecordServerEvent(ctx, kind, data, dedup)
	if err != nil {
		return nil, err
	}
	return &ev, nil
}

// deliverPodcastNotice hands a recorded event to the listener, if any.
func (c *Catalog) deliverPodcastNotice(ctx context.Context, ev *ServerEvent) {
	if l := c.podcastNotice.Load(); ev != nil && l != nil {
		l.Deliver(ctx, *ev)
	}
}

// changed tells the OnBookChange listeners.
func (c *Catalog) changed() {
	if fs := c.onChange.Load(); fs != nil {
		for _, f := range *fs {
			f()
		}
	}
}

// generations is a database whose reads may be cached (store.DB): both its
// generations, so an answer keyed on the listener one is never cached over a
// database that has only the content one.
type generations interface {
	ContentGeneration() uint64
	ListenerGeneration() uint64
}

// ContentGeneration is the database's content generation
// (store.DB.ContentGeneration) and whether there is one: a catalog over
// something else (a transaction's snapshot, a test double) has none, and
// nothing may be cached on it.
func (c *Catalog) ContentGeneration() (uint64, bool) {
	g, ok := c.db.(generations)
	if !ok {
		return 0, false
	}
	return g.ContentGeneration(), true
}

// ListenerGeneration is the database's listener generation
// (store.DB.ListenerGeneration: who listens to which book), 0 when there is
// none (ContentGeneration then says nothing may be cached). An answer that
// reads which progress rows exist keys on both.
func (c *Catalog) ListenerGeneration() uint64 {
	if g, ok := c.db.(generations); ok {
		return g.ListenerGeneration()
	}
	return 0
}

// New returns a Catalog. now may be nil to use time.Now.
func New(db *store.DB, now func() time.Time) *Catalog {
	if now == nil {
		now = time.Now
	}
	c := &Catalog{db: db, now: now, listed: metadata.NewDirNames(metadata.ReadDirNamesBounded)}
	c.dups.Max = maxDuplicateCaches
	return c
}

// DirNames is the folder listings the spelling checks read, each kept a few
// seconds (metadata.DirNames): Spelling's look at the disk and the API's check
// of a path the stream or /fs opens share it.
func (c *Catalog) DirNames() *metadata.DirNames { return c.listed }

// Ping verifies the underlying database is reachable for reads (backs GET /healthz).
func (c *Catalog) Ping(ctx context.Context) error { return c.db.Ping(ctx) }

// ts is the server's current time as an RFC3339Nano string. Nanosecond precision
// (rather than whole-second RFC3339) keeps two server-stamped writes in the same
// wall-clock second distinguishable for last-write-wins reconciliation; parsers
// using the plain RFC3339 layout still accept the fractional form.
func (c *Catalog) ts() string { return c.now().UTC().Format(time.RFC3339Nano) }
