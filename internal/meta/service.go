package meta

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kodestar/audiosilo-server/internal/media"
	"github.com/kodestar/audiosilo-server/internal/netguard"
	"github.com/kodestar/audiosilo-server/pkg/match"
)

// maxSeriesRails caps how many series a work's enrichment fetches. A work is
// rarely in more than one or two series; the cap bounds the fan-out to metaserve
// per lookup regardless of odd data. It bounds ATTEMPTS, not successes, so
// hostile upstream data (a work carrying dozens of series refs) with a failing
// series endpoint can never issue more than this many series requests.
//
// It counts ordering FAMILIES, not series: a primary series and its variant
// reading orders collapse into one rail (see seriesRails), so a work in
// "Narnia" and "Narnia (Chronological)" spends one slot, not two.
const maxSeriesRails = 3

// maxForeignRails is how many main views whose record turns out foreign (another
// language than the work, or a translation: foreignSeries) may hand their slot
// to the next family, so a work listed in its translation's series first still
// gets maxSeriesRails rails. It widens the attempt bound to at most
// maxSeriesRails + maxForeignRails series requests for the main views.
const maxForeignRails = 2

// maxOrderingAlternates caps how many OTHER reading orders of one family are
// fetched as alternates of its rail. Like maxSeriesRails it bounds attempts, so
// one enrichment issues at most maxSeriesRails * (1 + maxOrderingAlternates)
// series GETs however large a family upstream claims to be. The measured
// families hold two or three orderings, so two alternates cover every one.
const maxOrderingAlternates = 2

// composeTimeout bounds one full compose fan-out (lookup + work + up to
// maxSeriesRails rails, each one series call plus up to maxOrderingAlternates;
// every main view is fetched before any alternate, so the optional views never
// starve a rail of the budget).
// Each call already has the client's 5s timeout, but sequentially those could
// sum past the API's 30s request budget; this keeps the whole composition
// comfortably under it. In a bulk run the Retry-After waits are not counted
// (withBudget). When THIS deadline
// fires while the caller is still live, the parent ctx.Err() stays nil, so the
// failure IS cached as a transport error for errorTTL - exactly the protective
// behavior we want against a degraded-but-alive upstream (it is not re-hammered
// on every cold book).
const composeTimeout = 15 * time.Second

// maxConcurrentWorkFetches bounds how many uncached work-id lookups may be in
// flight upstream at once (cache hits never touch it). Unlike an enrichment -
// keyed by a book this server actually holds - a work id is picked freely by any
// signed-in caller, so each distinct id is one outbound GET to the SHARED
// community metadata service. This is the amplification bound: a burst of
// distinct ids queues here rather than fanning straight out to metaserve. Not
// configurable; it is a courtesy limit on a shared third party, matching the
// api package's transcodeSem precedent. A bulk run takes no slot (workSlot).
const maxConcurrentWorkFetches = 4

// maxConcurrentLookups bounds how many uncached identifier lookups the admin
// console's Series cards (WorkIDs) may have in flight upstream at once, across
// every console request (cache hits never touch it, and a book a player has
// enriched is answered from its enrichment). A Series page asks about every
// matched book of a few dozen cards at once, so without a shared bound one
// screen of cards would fan out to the community service in parallel. Like
// maxConcurrentWorkFetches, a courtesy limit on a shared third party; a lookup is
// one small GET, so a queue here drains quickly. A player's Enrich never waits
// here: its lookup is one per opened book (as before WorkIDs existed), and a
// console batch must not be able to time a player's /meta out.
const maxConcurrentLookups = 4

// MetaPersonRef is the {id,name} shape for an author or narrator.
type MetaPersonRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// MetaPosition is a spoiler position. Chapter is the logical work chapter (the
// work's own, edition-independent timeline; MetaWork.PositionScale says how long it
// is), or in a /meta answer about a book split finer than that, that book's chapter
// (OnRecording); 0 = front matter / prior-book, on either.
type MetaPosition struct {
	Chapter int `json:"chapter"`
}

// MetaCharacter is one community-authored, spoiler-tagged character entry
// (the CC BY-SA layer). Reveal is where it is first disclosed in the work.
type MetaCharacter struct {
	ID          string       `json:"id"`
	Name        string       `json:"name"`
	Aliases     []string     `json:"aliases,omitempty"`
	Role        string       `json:"role,omitempty"`
	Reveal      MetaPosition `json:"reveal"`
	Description string       `json:"description,omitempty"`
}

// MetaRecap is one position-keyed "story so far" recap. Through is the position
// it is safe to show at (the listener has finished that chapter).
type MetaRecap struct {
	Through MetaPosition `json:"through"`
	Scope   string       `json:"scope,omitempty"`
	Text    string       `json:"text"`
}

// MetaRecapSummary is the per-work whole-book refresher: a one-paragraph "in
// short" catch-up and a plain statement of how the book ends. It is the
// catch-up payload for a PREVIOUS book in a series - Ending is a full spoiler
// for that work by construction, so a client must only reveal it deliberately.
// Omitted entirely when the work has no summary sidecar.
type MetaRecapSummary struct {
	InShort string `json:"in_short,omitempty"`
	Ending  string `json:"ending,omitempty"`
}

// MetaCommunityDescription is the community-written, spoiler-free description of
// a work (the CC BY-SA layer). It is kept apart from MetaWork.Description - the
// CC0 core's publisher-style blurb - because the two carry different licenses
// and a client must be able to credit this one. License is upstream's license
// code (e.g. "CC-BY-SA-4.0"); Text is never empty.
type MetaCommunityDescription struct {
	Text    string `json:"text"`
	License string `json:"license,omitempty"`
}

// The credit line every CC BY-SA layer carries (see MetaAttribution). Declared
// once, here, so the legal text a client renders is the server's, never
// reassembled per client; a license bump edits these lines and nothing else.
// The URL matches metaserve's own ccBySAURL.
const (
	attributionContributors = "AudioSilo Meta community contributors"
	attributionLicense      = "CC BY-SA 4.0"
	attributionLicenseURL   = "https://creativecommons.org/licenses/by-sa/4.0/"
)

// MetaAttribution is the credit the CC BY-SA layer (characters, recaps,
// recap_summary, community_description) requires wherever it is shown. The
// server writes it so every client renders the same legal text; SourceURL is
// the work's page on the metadata site (the envelope's web_url).
type MetaAttribution struct {
	Credit     string `json:"credit"`
	License    string `json:"license"`
	LicenseURL string `json:"license_url"`
	SourceURL  string `json:"source_url"`
}

// MetaWork is the abstract book in an enrichment envelope. It is also the
// standalone payload of Service.Work (a work-id-addressed lookup for a sibling
// book in a series).
type MetaWork struct {
	ID             string            `json:"id"`
	Title          string            `json:"title"`
	Subtitle       string            `json:"subtitle,omitempty"`
	Authors        []MetaPersonRef   `json:"authors"`
	Language       string            `json:"language"`
	FirstPublished string            `json:"first_published,omitempty"`
	Description    string            `json:"description,omitempty"`
	Characters     []MetaCharacter   `json:"characters,omitempty"`
	Recaps         []MetaRecap       `json:"recaps,omitempty"`
	RecapSummary   *MetaRecapSummary `json:"recap_summary,omitempty"`
	// CommunityDescription is the CC BY-SA description, separate from
	// Description (see MetaCommunityDescription).
	CommunityDescription *MetaCommunityDescription `json:"community_description,omitempty"`
	// PositionScale is the scale the Characters' and Recaps' positions are numbered
	// on, when the work states one and they still are: a /meta answer about a book
	// split finer than it has them translated onto that book (OnRecording) and omits
	// it. A part Generated names is numbered on the book whatever this says.
	PositionScale *MetaPositionScale `json:"position_scale,omitempty"`
	// Attribution is present iff the work carries any CC BY-SA content (see
	// carriesCommunityContent), so a client shows the credit exactly when it
	// shows content that needs it.
	Attribution *MetaAttribution `json:"attribution,omitempty"`
	// Generated names the parts that came from this server's generated files, not
	// the community (Answer); set per request on a copy, never on a work the cache
	// holds, and omitted when nothing did.
	Generated *MetaGenerated `json:"generated,omitempty"`
	// GeneratedDescription is the book's description generated on this server,
	// laid in by Answer only when the work has no CommunityDescription (see
	// MetaGeneratedDescription); never on a work the cache holds.
	GeneratedDescription *MetaGeneratedDescription `json:"generated_description,omitempty"`
}

// MetaRecording is the specific narration/production matched by the lookup.
type MetaRecording struct {
	ID          string          `json:"id"`
	Narrators   []MetaPersonRef `json:"narrators"`
	Abridged    bool            `json:"abridged,omitempty"`
	RuntimeMin  int             `json:"runtime_min,omitempty"`
	ReleaseDate string          `json:"release_date,omitempty"`
	Publisher   string          `json:"publisher,omitempty"`
	CoverURL    string          `json:"cover_url,omitempty"`
	// ChapterCount is the recording's chapter count; omitted when 0/unknown.
	ChapterCount int `json:"chapter_count,omitempty"`
	// Librivox is set only on a LibriVox recording (see librivoxOf). Additive
	// (LibriVox L5).
	Librivox *MetaLibrivox `json:"librivox,omitempty"`
}

// MetaLibrivox is where a LibriVox recording is published: its project id, its
// catalogue page and the zip of its files. URL and ZipURL are metaserve's own
// links, each kept only when it is an absolute http(s) URL; neither is ever
// built from the id (LibriVox's pages are slug-based).
type MetaLibrivox struct {
	ID     int    `json:"id"`
	URL    string `json:"url,omitempty"`
	ZipURL string `json:"zip_url,omitempty"`
}

// MetaSeriesWork is one entry of a series rail. It carries its own web_url so the
// client never constructs metadata site URLs itself.
type MetaSeriesWork struct {
	ID       string          `json:"id"`
	Title    string          `json:"title"`
	Position string          `json:"position"`
	Authors  []MetaPersonRef `json:"authors"`
	CoverURL string          `json:"cover_url,omitempty"`
	WebURL   string          `json:"web_url"`
	// ReleaseDate is the work's first release (the earliest across its
	// recordings and marketplaces), at the precision the community states it
	// (YYYY, YYYY-MM or YYYY-MM-DD); omitted when unknown. Additive (Track U).
	ReleaseDate string `json:"release_date,omitempty"`
	// Local is the book the CALLER can open that is this work (PlaceLocal). It
	// is set per request on a copy of the rails, never on an envelope the cache
	// holds.
	Local *MetaLocal `json:"local,omitempty"`
	// LocalOthers are the caller's other recordings of this work (another
	// narrator, an abridgement; server#241), one per recording, the pick's
	// runners-up in order: Local stays the one to open. They are only
	// ever this work's, so no book is on two entries (PlaceLocal). Set per
	// request like Local; omitted when there are none.
	LocalOthers []MetaLocal `json:"local_others,omitempty"`
}

// MetaSeries is a full ordered series rail, including the current work.
//
// One rail is one ordering FAMILY: a primary series plus the variant reading
// orders (chronological, recommended) that name it. The top-level
// ID/Name/Position/Works are always the family's MAIN view - the primary when
// the work sits in it, else the variant that holds it - so a shipped player that
// predates orderings reads exactly one rail per family in the primary order and
// cannot be spoiled by a second rail listing the same books in another order.
// Ordering, OrderingOf and Orderings are additive: a client keys the family as
// `ordering_of || id` and offers Orderings as alternate views of the same rail.
type MetaSeries struct {
	ID       string           `json:"id"`
	Name     string           `json:"name"`
	Position string           `json:"position"` // the current work's position in this series
	Works    []MetaSeriesWork `json:"works"`
	// Ordering is the reading order the main view states
	// (publication/chronological/recommended), omitted when unstated.
	Ordering string `json:"ordering,omitempty"`
	// OrderingOf is set only when the main view is itself a VARIANT (a work
	// placed by no other order of its family): the primary series' id.
	OrderingOf string `json:"ordering_of,omitempty"`
	// Orderings are the family's OTHER reading orders, in metaserve's family
	// order (primary first, then variants by id), the main view excluded.
	Orderings []MetaSeriesOrdering `json:"orderings,omitempty"`
}

// MetaSeriesOrdering is one alternate reading order of a rail's family. Position
// is the current work's position in THIS order, and is empty when the order does
// not place the work at all (a chronological list can omit a book the
// publication order holds, and vice versa). Works are built exactly as a rail's.
type MetaSeriesOrdering struct {
	ID         string           `json:"id"`
	Name       string           `json:"name"`
	Ordering   string           `json:"ordering,omitempty"`
	OrderingOf string           `json:"ordering_of,omitempty"`
	Position   string           `json:"position,omitempty"`
	Works      []MetaSeriesWork `json:"works"`
}

// Enrichment is the composed envelope returned on a match. Matched is always true
// here; the api handler emits {"matched": false} for the no-match / no-ids cases.
type Enrichment struct {
	Matched   bool           `json:"matched"`
	Work      *MetaWork      `json:"work,omitempty"`
	Recording *MetaRecording `json:"recording,omitempty"`
	Series    []MetaSeries   `json:"series,omitempty"`
	WebURL    string         `json:"web_url"`
	// Previous is the works before this one in its series, nearest first
	// (GET /libraries/{id}/meta?include=previous; see Service.Previous). It is
	// set per request on a copy, never on an envelope the cache holds.
	Previous []*MetaWork `json:"previous,omitempty"`
}

// OfWork reports whether e is an envelope of community work id (false for a
// nil envelope or one of no work): a book's known work (Book.WorkID) is the
// one rule its envelope is checked by.
func (e *Enrichment) OfWork(id string) bool {
	return e != nil && e.Work != nil && e.Work.ID == id
}

// Service composes book enrichments from the metadata API, with a bounded TTL
// cache in front so a repeated lookup (and a down upstream) is cheap. A nil
// *Service means the feature is off; callers must guard on that.
type Service struct {
	client *client
	// report POSTs the unknown-ASIN report (report.go) to the remote service:
	// its own client, never put behind the local copy by SetMirror.
	report  *http.Client
	baseURL string // metaserve base URL (no trailing slash) for building web_url
	cache   *cache
	// store is the persistent second level behind cache (see Store); nil keeps
	// the cache in memory only.
	store Store
	// composeBudget bounds one full compose fan-out. Defaults to composeTimeout;
	// a field only so tests can shrink it.
	composeBudget  time.Duration
	previousBudget time.Duration
	// workSem bounds concurrent uncached work-id fetches upstream (see
	// maxConcurrentWorkFetches).
	workSem chan struct{}
	// lookupSem bounds WorkIDs' concurrent uncached identifier lookups (see
	// maxConcurrentLookups).
	lookupSem chan struct{}
	// flights are WorkIDs' lookups in flight, by "l:" key, so concurrent misses
	// of one identifier share one upstream GET (see sharedLookup).
	flightMu sync.Mutex
	flights  map[string]*lookupFlight
	// seriesFlights are the series records being read for their facts, by series id,
	// each closed when its read ends (see seriesFacts). Guarded by flightMu.
	seriesFlights map[string]chan struct{}
	// previousFlights are Previous's lookups running on past their /meta, by
	// work id, at most maxPreviousFlights (see previousLookup), on base: the
	// server's lifetime (SetBaseContext), so a stop ends them. Both guarded by
	// flightMu.
	previousFlights map[string]*previousFlight
	base            context.Context
	// health caches Ping's answer.
	health healthCache
	// covers fetches community cover images (FetchCover), at most
	// maxConcurrentCoverFetches at once (coverSem).
	covers   *media.ArtFetcher
	coverSem chan struct{}
	// portraits fetches portrait images (FetchPortrait): PortraitHost only, its
	// redirects included. It shares coverSem.
	portraits *media.ArtFetcher
	now       func() time.Time
	// matchUnsupportedUntil (unix nanoseconds) is when works/match is next
	// tried after metaserve answered it as an unknown route (Candidates).
	matchUnsupportedUntil atomic.Int64
	// asinFound is told each ASIN a lookup found (SetASINFound); nil for none.
	asinFound func(ctx context.Context, asin string)
}

// SetASINFound has the Service tell found each ASIN an identifier lookup finds
// a work for (Service.lookup: a player's /meta, the upcoming job's work ids, the
// chapter check; Candidates: the match dialog and a match run), so the
// unknown-ASIN report learns at once that the community added one (server#392)
// rather than at its monthly recheck. found runs inside
// the lookup and must be quick; ctx is the lookup's, which may have ended as
// its answer came in. Call it once, right after NewService and before
// the Service is used.
func (s *Service) SetASINFound(found func(ctx context.Context, asin string)) { s.asinFound = found }

// NewService builds a Service for the given metaserve base URL. now may be nil
// (defaults to time.Now); it is injectable so tests can drive cache TTLs.
func NewService(baseURL string, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	base := strings.TrimRight(baseURL, "/")
	return &Service{
		client:          newClient(base),
		report:          newReportClient(),
		baseURL:         base,
		cache:           newCache(now),
		composeBudget:   composeTimeout,
		previousBudget:  previousTimeout,
		workSem:         make(chan struct{}, maxConcurrentWorkFetches),
		lookupSem:       make(chan struct{}, maxConcurrentLookups),
		flights:         map[string]*lookupFlight{},
		seriesFlights:   map[string]chan struct{}{},
		previousFlights: map[string]*previousFlight{},
		base:            context.Background(),
		covers:          media.NewArtFetcher(coverTransport(netguard.PublicAddrPort), coverTimeout, ""),
		coverSem:        make(chan struct{}, maxConcurrentCoverFetches),
		portraits:       newPortraitFetcher(),
		now:             now,
	}
}

// SetBaseContext sets the server's lifetime: the previous works' lookups that
// run on past their /meta (Previous) end with it. Call before the Service
// answers requests.
func (s *Service) SetBaseContext(ctx context.Context) {
	s.flightMu.Lock()
	defer s.flightMu.Unlock()
	s.base = ctx
}

// Enrich resolves a book's asin (preferred) or isbn to a composed enrichment.
// It returns ErrNotFound when there is no match, and a non-nil, non-ErrNotFound
// error when the upstream is unreachable. Results (including "not found" and
// transport errors) are cached so a hot path or a down upstream is not re-hit.
// The identifiers are normalized (match.NormalizeASIN, match.NormalizeISBN)
// first, so the spellings of one identifier share one cache entry and one
// upstream lookup.
//
// With a Store (SetStore) the cache has a persistent second level: answers
// survive a restart, and a positive one is served past its TTL when the
// upstream is down (see Store for exactly what is kept).
//
// The returned *Enrichment is shared with the cache and other callers - treat
// it as immutable; never modify it (or anything it points to) after the call.
func (s *Service) Enrich(ctx context.Context, asin, isbn string) (*Enrichment, error) {
	asin, isbn = match.NormalizeASIN(asin), match.NormalizeISBN(isbn)
	key := cacheKey(asin, isbn)
	if key == "" {
		return nil, ErrNotFound
	}
	return s.enrich(ctx, key, func(cctx context.Context) (*Enrichment, bool, error) {
		return s.compose(cctx, asin, isbn)
	})
}

// EnrichMatch composes the enrichment of a book's recorded community match
// (catalog book_matches): workID and the recording it names, recordingID ("" for
// none, which picks as a lookup without one would; one the work doesn't list is
// answered with no recording, pickRecording). The work comes from
// works/{id} (workDetail; mirror mode answers it from the local copy like every
// other request), and recordingID is treated as a lookup-named recording: it is
// the admin's match, not a guess. Like compose's own work read it takes no
// workSem slot: the id comes from a book this server holds, not from a caller,
// and a queue of caller-chosen reads (GET /meta/work, the match dialog) must not
// be able to spend a player's compose budget and leave a cached failure behind.
//
// It is cached and returned exactly as Enrich's answer (the shared enrich), in
// its own key space (matchKey), so it never collides with an identifier's. A
// work unknown upstream is ErrNotFound, a cached "no match".
func (s *Service) EnrichMatch(ctx context.Context, workID, recordingID string) (*Enrichment, error) {
	workID, recordingID = strings.TrimSpace(workID), strings.TrimSpace(recordingID)
	if workID == "" {
		return nil, ErrNotFound
	}
	return s.enrich(ctx, matchKey(workID, recordingID), func(cctx context.Context) (*Enrichment, bool, error) {
		detail, err := s.workDetail(cctx, workID)
		if err != nil {
			return nil, false, err
		}
		env, complete := s.composeWork(cctx, detail, recordingID, true)
		return env, complete, nil
	})
}

// matchKey mints EnrichMatch's cache key: the work and recording ids, each
// path-escaped so the "/" between them can't be part of either.
func matchKey(workID, recordingID string) string {
	return nsMatch.key(url.PathEscape(workID) + "/" + url.PathEscape(recordingID))
}

// enrich is Enrich's and EnrichMatch's resolution of one key: memory, then the
// persistent store, then compose under the fan-out deadline, caching each
// outcome as Enrich documents.
func (s *Service) enrich(ctx context.Context, key string, compose func(context.Context) (*Enrichment, bool, error)) (*Enrichment, error) {
	// A hit resolves to the memoised outcome directly: err is nil for a positive
	// result, ErrNotFound for a cached "no match", or the cached transport error.
	if result, hit, err := cacheGet[Enrichment](s.cache, key); hit {
		return result, err
	}
	// Then the persistent store: a fresh row answers as memory would have (and
	// warms it for the rest of its TTL); a stale positive row is held back as the
	// fallback should the upstream fail below.
	stored, expires, at, fresh := readStored[Enrichment](ctx, s, key)
	if fresh {
		cachePutUntil(s.cache, key, stored, expires, at)
		if stored == nil {
			return nil, ErrNotFound
		}
		return stored, nil
	}

	// Run the whole fan-out under its own deadline (see composeTimeout): a
	// slow-but-alive upstream must not eat the API's whole request budget, and
	// hitting THIS deadline (parent still live) is cached like any upstream
	// failure below, so a degraded upstream is not re-hammered per cold book.
	cctx, cancel := withBudget(ctx, s.composeBudget)
	defer cancel()
	result, complete, err := compose(cctx)
	switch {
	case errors.Is(err, ErrNotFound):
		if keepStored(s, key, stored, at, err) {
			return stored, nil
		}
		s.cache.putMiss(key, notFoundTTL)
		saveStored[Enrichment](ctx, s, key, nil, notFoundTTL)
		return nil, ErrNotFound
	case err != nil:
		// Only cache failures the UPSTREAM caused. When the caller's own context
		// is done (the client aborted the request or its deadline passed -
		// routine: the player cancels in-flight fetches on navigation), caching
		// the resulting error would poison this book's enrichment with 502s for
		// the whole error TTL while upstream is perfectly healthy. The PARENT
		// ctx.Err() cleanly discriminates the two: it is nil for a genuine
		// upstream failure, including the client's per-call 5s timeout or the
		// compose deadline firing under a live caller.
		if ctx.Err() == nil {
			// An upstream failure with a persisted positive answer, however
			// stale, serves that answer: it is held in memory for errorTTL
			// (exactly as the error would have been), so the upstream is asked
			// again soon, and the row itself is left as it was. An error is
			// never persisted.
			if stored != nil {
				cacheHoldStale(s.cache, key, stored, at)
				return stored, nil
			}
			s.cache.putError(key, err)
		}
		return nil, err
	case !complete:
		// A usable envelope, but at least one series rail failed transiently.
		// Caching it for the full positive TTL would hide "more in this series"
		// for a day on a blip, so hold it only briefly (errorTTL) and retry
		// soon - in the store too, so a restart retries it as soon. And if the
		// caller's context is done, the missing rails were caused by the
		// CALLER's cancellation mid-fan-out - cache nothing at all, same
		// reasoning as the error branch above.
		if ctx.Err() == nil {
			cachePut(s.cache, key, result, errorTTL)
			// Not over a stored complete answer, though: that one, stale but
			// with every rail it had, stays the outage fallback (a row that
			// lives two minutes adds nothing to a restart). An older
			// incomplete row is no such fallback, so the newer answer
			// replaces it, rails and date.
			if stored == nil || storedIncomplete(expires, at) {
				saveStored(ctx, s, key, result, errorTTL)
			}
		}
		return result, nil
	default:
		cachePut(s.cache, key, result, positiveTTL)
		saveStored(ctx, s, key, result, positiveTTL)
		return result, nil
	}
}

// cacheKey mints the cache key for an enrichment lookup: the asin key space when
// an asin is present (asin is preferred for the lookup), else the isbn one, else
// "" (nothing to look up).
func cacheKey(asin, isbn string) string {
	switch {
	case asin != "":
		return nsASIN.key(asin)
	case isbn != "":
		return nsISBN.key(isbn)
	default:
		return ""
	}
}

// lookup asks the upstream about one identifier (normalized; the asin preferred)
// for its work and the recording it matched. It neither reads nor writes the
// cache. On a nil error the work is non-nil with an id; a lookup without one is
// ErrNotFound.
func (s *Service) lookup(ctx context.Context, asin, isbn string) (*upstreamLookup, error) {
	l, err := s.client.lookup(ctx, asin, isbn)
	switch {
	case err != nil:
		return nil, err
	case l.Work == nil || l.Work.ID == "":
		return nil, ErrNotFound
	}
	// The lookup asks by the ASIN alone when there is one (client.lookup).
	s.foundASIN(ctx, asin)
	return l, nil
}

// foundASIN tells SetASINFound's func that a request asking by asin found a
// work: a lookup, or the match's works/match or search answering by the ASIN
// (Candidates: the unknown-ASIN run's book found by its own ASIN, server#448).
// Nothing for "" or without a func.
func (s *Service) foundASIN(ctx context.Context, asin string) {
	if asin != "" && s.asinFound != nil {
		s.asinFound(ctx, asin)
	}
}

// compose runs the uncached lookup -> work -> series fan-out. complete is false
// when the envelope is usable but a series rail fetch failed (the caller caches
// such a partial result only briefly). Its lookup is always a fresh upstream GET,
// never bounded by lookupSem and never recorded in the "l:" key space: the
// enrichment Enrich caches carries the work id already (WorkIDs reads it there),
// so a second copy would only shrink the room the lookup quota leaves to the
// console's own lookups.
func (s *Service) compose(ctx context.Context, asin, isbn string) (*Enrichment, bool, error) {
	lookup, err := s.lookup(ctx, asin, isbn)
	if err != nil {
		return nil, false, err
	}
	detail, err := s.client.work(ctx, lookup.Work.ID)
	if err != nil {
		// A work id handed back by lookup that then 404s is an upstream
		// inconsistency, not a clean "no match"; treat it as an error.
		if errors.Is(err, ErrNotFound) {
			return nil, false, errors.New("meta: lookup returned an unknown work id")
		}
		return nil, false, err
	}
	env, complete := s.composeWork(ctx, detail, lookup.RecordingID, false)
	return env, complete, nil
}

// composeWork builds the envelope of detail as recording recordingID (the one a
// lookup named, or a recorded match's; "" for none) with its series rails.
// matched says recordingID is a recorded match's (pickRecording's matched).
// complete is false when a rail fetch failed.
func (s *Service) composeWork(ctx context.Context, detail *upstreamWorkDetail, recordingID string, matched bool) (*Enrichment, bool) {
	rec := pickRecording(detail.Recordings, recordingID, matched)
	// The rails' editions go by the recording the book is known to be: the one
	// named (or the work's only one), never pickRecording's guess of the first,
	// which could hand every book of the work one recording's edition.
	recID := ""
	if rec != nil && (rec.ID == recordingID || len(detail.Recordings) == 1) {
		recID = rec.ID
	}
	rails, complete := s.seriesRails(ctx, detail, recID)
	return &Enrichment{
		Matched:   true,
		Work:      s.toWork(detail),
		Recording: rec,
		Series:    rails,
		WebURL:    s.workURL(detail.ID),
	}, complete
}

// Work fetches a single work document by its metadata-site work id. It is the
// "catch me up on the previous book" path: the series rails in an Enrichment
// carry sibling work ids but no characters/recaps, so a client resolves one of
// those ids here to get the full expressive layer (characters, position-keyed
// recaps and the whole-book recap_summary) for that other book.
//
// It returns ErrNotFound when the work id is unknown upstream, and a non-nil,
// non-ErrNotFound error when the upstream is unreachable. Results (including
// "not found" and transport errors) are cached under a "w:" key space with the
// same TTL policy as Enrich, so a hot rail or a down upstream is not re-hit.
// Unlike Enrich this is a single upstream GET, already bounded by the client's
// per-request timeout, so it needs no extra fan-out deadline - but because the
// id is caller-chosen (not derived from a book this server holds) the uncached
// fetches are additionally bounded by maxConcurrentWorkFetches, and the work key
// space has its own cache quota (maxWorkEntries) so a flood of ids cannot evict
// the enrichment cache. A Store keeps the positive works only, for the same
// reason.
//
// The returned *MetaWork is shared with the cache and other callers - treat it
// as immutable; never modify it (or anything it points to) after the call.
func (s *Service) Work(ctx context.Context, id string) (*MetaWork, error) {
	id = strings.TrimSpace(id)
	// The handler already 400s a blank id; this is the service-level backstop, so
	// a future caller can't turn one into a bare works/ GET upstream.
	if id == "" {
		return nil, ErrNotFound
	}
	key := nsWork.key(id)
	// Same resolution as Enrich: a hit carries nil, ErrNotFound or the cached
	// transport error.
	if work, hit, err := cacheGet[MetaWork](s.cache, key); hit {
		return work, err
	}
	// Then the persistent store, as in Enrich. A work is stored only once it was
	// found, so a "no match" row is a stored work's later 404 (below).
	stored, expires, at, fresh := readStored[MetaWork](ctx, s, key)
	if fresh {
		cachePutUntil(s.cache, key, stored, expires, at)
		if stored == nil {
			return nil, ErrNotFound
		}
		return stored, nil
	}

	detail, err := s.fetchWork(ctx, id)
	switch {
	case errors.Is(err, ErrNotFound):
		// Held in memory only: the id is the caller's choice, so a persisted
		// miss would let any signed-in user grow the table (see Store). Except
		// over a stored answer for the id, which it replaces (no new row): left
		// alone, that row would bring the work upstream no longer has back as
		// the fallback of every later outage. When the local copy answered it
		// (mirror mode) the stored answer is kept and served instead (keepStored).
		if keepStored(s, key, stored, at, err) {
			return stored, nil
		}
		s.cache.putMiss(key, notFoundTTL)
		if stored != nil {
			saveStored[MetaWork](ctx, s, key, nil, notFoundTTL)
		}
		return nil, ErrNotFound
	case err != nil:
		// Same discrimination as Enrich: only cache failures the UPSTREAM
		// caused. A failure from the CALLER's own cancelled context (players
		// abort in-flight fetches on navigation) must not poison this work with
		// 502s for the whole error TTL while upstream is healthy. And as in
		// Enrich, a persisted positive work outlives the outage.
		if ctx.Err() == nil {
			if stored != nil {
				cacheHoldStale(s.cache, key, stored, at)
				return stored, nil
			}
			s.cache.putError(key, err)
		}
		return nil, err
	}
	work := s.toWork(detail)
	cachePut(s.cache, key, work, positiveTTL)
	saveStored(ctx, s, key, work, positiveTTL)
	return work, nil
}

// keepStored is the mirror-mode rule for a "no match" (err) over a stored
// positive answer: when the local copy answered it (errLocalNotFound) the answer
// is served (stale), held in memory for errorTTL so the copy is asked again soon,
// and its row is left as it was; it reports whether it applied. The remote
// service's "no match" is authoritative and replaces the row (the callers' own
// branch), in remote mode and in mirror mode alike: without a ready copy, or for
// a request the copy failed (a 5xx, a timeout) and the remote service answered.
// A local copy's is not: one that lags, or a release that dropped a record by
// mistake, must not erase what the cache knew and blank a companion that worked,
// so the stored answer outlives it as it outlives an outage.
func keepStored[T any](s *Service, key string, stored *T, at time.Time, err error) bool {
	if stored == nil || !errors.Is(err, errLocalNotFound) {
		return false
	}
	cacheHoldStale(s.cache, key, stored, at)
	return true
}

// workSlot takes a workSem slot for one uncached read, or gives up with ctx (its
// error then); release gives it back. A bulk run (a Pacer in ctx) takes none: its
// workers and Pacer bound what it asks, and its reads sit out the service's Retry-After
// (outside its compose budget: withBudget), which must not hold up a listener's read or
// the match dialog queued here.
func (s *Service) workSlot(ctx context.Context) (release func(), err error) {
	if pacerOf(ctx) != nil {
		return func() {}, nil
	}
	select {
	case s.workSem <- struct{}{}:
		return func() { <-s.workSem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// fetchWork is one uncached works/{id} GET (workDetail), bounded by workSlot
// (only uncached fetches queue there, and a caller that goes away while queued
// never issues its GET at all).
func (s *Service) fetchWork(ctx context.Context, id string) (*upstreamWorkDetail, error) {
	release, err := s.workSlot(ctx)
	if err != nil {
		return nil, err
	}
	// Deferred so a panic can never leak a slot.
	defer release()
	return s.workDetail(ctx, id)
}

// workDetail is one works/{id} GET for an id that was not read off a lookup
// (a caller's, through fetchWork, or a recorded match's, EnrichMatch).
// ErrNotFound for an unknown id - and for a wrong-shaped 200, see below.
func (s *Service) workDetail(ctx context.Context, id string) (*upstreamWorkDetail, error) {
	detail, err := s.client.work(ctx, id)
	if err != nil {
		return nil, err
	}
	// A 200 that decodes to a zero-valued work is NOT a work. getJSON decodes
	// leniently, so any wrong-shaped 200 (upstream serving a different route for
	// this id - metaserve has a literal `works/latest` collection route that
	// outranks `works/{id}` in Go's ServeMux and returns `{"works":[...]}` - or a
	// proxy/error page with a JSON content type) lands here as an empty detail
	// with a nil error. Without this guard it would be cached POSITIVE for 24h and
	// served as a 200 carrying a blank work, breaking the client contract that any
	// failure reads as "unavailable" (it would render an empty card instead). Treat
	// it as the not-found it effectively is, mirroring lookup's guard against a
	// lookup without a work.
	if detail == nil || detail.ID == "" {
		return nil, ErrNotFound
	}
	return detail, nil
}

// toWork maps an upstream work document to the outward MetaWork shape. Shared
// by the enrichment composition and the work-id lookup so both expose exactly
// the same fields. A method only because the attribution's source_url is the
// work's page on this service's metadata site.
func (s *Service) toWork(detail *upstreamWorkDetail) *MetaWork {
	w := &MetaWork{
		ID:                   detail.ID,
		Title:                detail.Title,
		Subtitle:             detail.Subtitle,
		Authors:              toPersonRefs(detail.Authors),
		Language:             detail.Language,
		FirstPublished:       detail.FirstPublished,
		Description:          detail.Description,
		Characters:           toCharacters(detail.Characters),
		Recaps:               toRecaps(detail.Recaps),
		RecapSummary:         toRecapSummary(detail.RecapSummary),
		CommunityDescription: toCommunityDescription(detail.CommunityDescription),
		PositionScale:        toPositionScale(detail.PositionScale),
	}
	if carriesCommunityContent(w) {
		w.Attribution = s.attribution(w.ID)
	}
	return w
}

// attribution builds the CC BY-SA credit for one work.
func (s *Service) attribution(workID string) *MetaAttribution {
	return &MetaAttribution{
		Credit:     attributionContributors,
		License:    attributionLicense,
		LicenseURL: attributionLicenseURL,
		SourceURL:  s.workURL(workID),
	}
}

// carriesCommunityContent reports whether w holds any of the CC BY-SA layer -
// the content its Attribution credits. HideSpoilers re-asks after gating, so a
// work whose every community entry was held back drops the credit too. It only
// ever sees community content: Answer lays generated content in after it.
func carriesCommunityContent(w *MetaWork) bool {
	return len(w.Characters) > 0 || len(w.Recaps) > 0 || w.RecapSummary != nil || w.CommunityDescription != nil
}

// pickRecording returns the recording matching recordingID, falling back to the
// first recording when there is no id, or when the work doesn't list it and it
// is a lookup's (an upstream inconsistency). A recorded match's (matched) the
// work doesn't list is none (nil), never another of the work's: a recording the
// community has since moved to another work, or one an edit paired with a work
// it isn't of (server#375), must not lend the book another recording's
// narrators, cover or chapter count. Returns nil when the work has no
// recordings.
func pickRecording(recs []upstreamRecording, recordingID string, matched bool) *MetaRecording {
	if len(recs) == 0 {
		return nil
	}
	chosen := &recs[0]
	if recordingID != "" {
		if i := recordingIndex(recs, recordingID); i >= 0 {
			chosen = &recs[i]
		} else if matched {
			return nil
		}
	}
	return &MetaRecording{
		ID:           chosen.ID,
		Narrators:    toPersonRefs(chosen.Narrators),
		Abridged:     chosen.Abridged,
		RuntimeMin:   chosen.RuntimeMin,
		ReleaseDate:  chosen.ReleaseDate,
		Publisher:    chosen.Publisher,
		CoverURL:     chosen.CoverURL,
		ChapterCount: chosen.ChapterCount,
		Librivox:     librivoxOf(chosen),
	}
}

// recordingIndex is the index of recording id among a work's recordings, -1
// when the work doesn't list it (pickRecording, MatchChapters).
func recordingIndex(recs []upstreamRecording, id string) int {
	return slices.IndexFunc(recs, func(r upstreamRecording) bool { return r.ID == id })
}

// librivoxOf is a recording's LibriVox block: nil unless it names a LibriVox
// project, with each link dropped unless it is an absolute http(s) URL on
// LibriVox's or the Internet Archive's own hosts (librivoxURL), so a client can
// open it as it stands, under the label it gives it.
func librivoxOf(rec *upstreamRecording) *MetaLibrivox {
	if rec.LibrivoxID <= 0 {
		return nil
	}
	return &MetaLibrivox{
		ID:     rec.LibrivoxID,
		URL:    librivoxURL(rec.Links.Librivox),
		ZipURL: librivoxURL(rec.Links.Zip),
	}
}

// librivoxHosts are the hosts a LibriVox link may name, each or a subdomain of
// it: the project's pages, and the archive its recordings are on (a zip is on a
// numbered *.archive.org node).
var librivoxHosts = []string{"librivox.org", "archive.org"}

// librivoxURL is absoluteHTTPURL's answer when its host is one of librivoxHosts
// or a subdomain of one, else "" (fe#291: a link labelled LibriVox goes there).
// The host must be a plain one (plainHost): this reads it as url.Parse does, and
// a client that opens the link may read anything else another way.
func librivoxURL(raw string) string {
	out, u := absoluteHTTP(raw)
	if u == nil {
		return ""
	}
	host := strings.TrimSuffix(u.Hostname(), ".")
	if !plainHost(host) {
		return ""
	}
	host = strings.ToLower(host)
	for _, h := range librivoxHosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return out
		}
	}
	return ""
}

// plainHost reports whether host is made of ASCII letters, digits, hyphens and
// dots alone. Anything else is no host name an allow-list can trust: a letter
// that only lower-cases to an ASCII one ("\u0130" to "i") is another domain to
// a browser, and a full-width "/", "?", "#" or "@" ends the host early for a
// client that folds it to its ASCII form.
func plainHost(host string) bool {
	for i := range len(host) {
		c := host[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '.' {
			return false
		}
	}
	return host != ""
}

// absoluteHTTPURL returns raw when it is an absolute http or https URL with a
// host (httpURL) and no user name or password in it, its scheme lower-cased
// ("HTTPS://" is "https://"), else "": a link a client opens as it stands.
func absoluteHTTPURL(raw string) string {
	out, _ := absoluteHTTP(raw)
	return out
}

// absoluteHTTP is absoluteHTTPURL's answer and the URL it parsed (nil with "").
func absoluteHTTP(raw string) (string, *url.URL) {
	u := httpURL(raw)
	if u == nil || u.User != nil {
		return "", nil
	}
	// url.Parse lower-cases the scheme it reads off raw's start; the rest of
	// raw is kept as written.
	return u.Scheme + raw[len(u.Scheme):], u
}

// httpURL is raw parsed when it is an absolute http or https URL with a host,
// else nil (a relative path, javascript:, data: and the like).
func httpURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil
	}
	return u
}

// seriesRails builds one rail per ordering FAMILY the work belongs to (capped
// at maxSeriesRails families). A family is keyed by a ref's ordering_of, or by
// its own id when that is empty, so a pre-v7 metaserve - which sends no
// ordering fields - makes every series its own family and every rail exactly
// what it was before orderings existed. The one exception is a work listed at
// two positions of ONE series (series_works does not forbid it): that used to
// be two rails of the same series and is now one, at the first position. The family's MAIN view is chosen by
// familyMains: the primary whenever the work is in it, else the variant that
// holds it (a variant-only work keeps its variant, the only order that places
// it).
//
// The families are the series a book that is recording recordingID can be in
// (railMains: an edition only for its own recordings, and then first), so the
// cap spends itself on those: a Discworld novel listed in "Discworld (abridged)"
// and "Discworld: For Kids (abridged)" too keeps its "Discworld: Tiffany Aching"
// rail. A main view whose record says it is foreign (foreignSeries: another
// language than the work, or a translation of another of its series) is left
// out once fetched, and spends no rail: the next family takes its turn, at most
// maxForeignRails times. Whether a translation is foreign is decided with every
// record read, so the original's language counts wherever it is listed.
//
// A per-series fetch failure is non-fatal: a failed main view skips the rail,
// and a failed alternate ships the rail without that alternate, so the rest of
// the enrichment (progressive enhancement) still returns - but either is
// reported via complete=false so the caller caches the partial envelope only
// briefly instead of hiding a rail or an order for the whole positive TTL.
func (s *Service) seriesRails(ctx context.Context, detail *upstreamWorkDetail, recordingID string) (rails []MetaSeries, complete bool) {
	// The work's own position in each series it belongs to, by series id. An
	// alternate's position is read from here: the work detail is the one place
	// that states where THIS work sits, and a series the work is absent from
	// has no entry, which is exactly the empty position the envelope promises.
	positions := make(map[string]string, len(detail.Series))
	for _, ref := range detail.Series {
		if _, seen := positions[ref.ID]; !seen {
			positions[ref.ID] = ref.Position
		}
	}

	// Bound ATTEMPTS up front, not successes: with a failing series endpoint and
	// odd/hostile data (dozens of series refs on one work), a success-counted
	// loop would issue one 5s-timeout GET per ref (a foreign main view widens the
	// bound, at most maxForeignRails times). The cap counts families, so grouping
	// happens first.
	known := s.cachedFacts(detail)
	mains := railMains(familyMains(detail.Series), detail, recordingID, known)
	complete = true
	// Every MAIN view is fetched before any alternate. The fan-out is sequential
	// under one composeTimeout budget, so interleaving rail 1's alternates ahead
	// of rail 2's main would let a slow-but-alive upstream spend the budget on
	// optional views and drop whole rails - the thing a shipped player renders.
	// Alternates go last; a deadline that fires among them costs only alternates.
	type mainView struct {
		ref upstreamSeriesRef
		sd  *upstreamSeriesDetail
	}
	var read []mainView
	attempts := maxSeriesRails
	for i, ref := range mains {
		if i == attempts {
			break
		}
		sd, err := s.client.series(ctx, ref.ID)
		if err != nil || sd == nil {
			complete = false
			continue
		}
		known[ref.ID] = factsOf(sd)
		cachePut(s.cache, nsSeries.key(ref.ID), known[ref.ID], positiveTTL)
		if foreignSeries(known, ref.ID, detail) && attempts < maxSeriesRails+maxForeignRails {
			attempts++ // a foreign series spends no rail
		}
		read = append(read, mainView{ref, sd})
	}
	var out []MetaSeries
	families := make([][]upstreamSeriesOrdering, 0, len(read))
	for _, m := range read {
		if len(out) == maxSeriesRails {
			break
		}
		ref, sd := m.ref, m.sd
		if foreignSeries(known, ref.ID, detail) {
			continue
		}
		out = append(out, MetaSeries{
			ID:       ref.ID,
			Name:     ref.Name,
			Position: ref.Position,
			Works:    s.railWorks(sd),
			Ordering: sd.Ordering,
			// The ref's ordering_of, not the detail's: it is what grouped this
			// family, so a client's `ordering_of || id` key agrees with the
			// server's collapse.
			OrderingOf: ref.OrderingOf,
		})
		families = append(families, sd.Orderings)
	}
	for i := range out {
		alts, ok := s.orderingAlternates(ctx, out[i].ID, families[i], positions)
		if !ok {
			complete = false
		}
		out[i].Orderings = alts
	}
	return out, complete
}

// familyMains returns the MAIN ref of each ordering family in refs, families
// in order of first appearance. Within a family the main view is the first ref
// whose ordering_of is empty - the primary - else the family's first ref (a
// variant-only work keeps its variant). The rule reads ordering_of rather than
// trusting metaserve to list memberships primary-first: a variant leading the
// rail would hand a shipped player the chronological order's earlier books as
// "previous" (the reading-order spoiler), and nothing here could see it happen.
// The Bridge's readingSeries (internal/metaops) chooses by the same rule.
func familyMains(refs []upstreamSeriesRef) []upstreamSeriesRef {
	index := make(map[string]int, len(refs)) // family key -> slot in mains
	var mains []upstreamSeriesRef
	for _, ref := range refs {
		key := ref.OrderingOf
		if key == "" {
			key = ref.ID
		}
		i, seen := index[key]
		if !seen {
			index[key] = len(mains)
			mains = append(mains, ref)
			continue
		}
		if ref.OrderingOf == "" && mains[i].OrderingOf != "" {
			mains[i] = ref
		}
	}
	return mains
}

// orderingAlternates fetches the family's other reading orders - every member
// of the main view's `orderings` except the main view itself, in metaserve's
// family order, bounded to maxOrderingAlternates attempts. The family is read
// from the main view's detail rather than from the work's own refs because a
// work need not sit in every order of its family, and an order that omits it is
// still a view the reader may want. ok is false when an alternate's fetch
// failed; that alternate is left out and the others still ship.
func (s *Service) orderingAlternates(ctx context.Context, mainID string, family []upstreamSeriesOrdering, positions map[string]string) (alts []MetaSeriesOrdering, ok bool) {
	ok = true
	attempts := 0
	// A member listed twice is one view: fetching it again would spend an
	// attempt on a duplicate alternate (and ship it twice).
	seen := map[string]bool{mainID: true}
	for _, member := range family {
		if member.ID == "" || seen[member.ID] {
			continue
		}
		if attempts == maxOrderingAlternates {
			break
		}
		seen[member.ID] = true
		attempts++
		sd, err := s.client.series(ctx, member.ID)
		if err != nil || sd == nil {
			ok = false
			continue
		}
		alts = append(alts, MetaSeriesOrdering{
			ID:       member.ID,
			Name:     member.Name,
			Ordering: member.Ordering,
			// The family listing states no ordering_of; the alternate's own
			// detail does, and it is set on every variant (empty on the primary).
			OrderingOf: sd.OrderingOf,
			Position:   positions[member.ID],
			Works:      s.railWorks(sd),
		})
	}
	return alts, ok
}

// railWorks builds the ordered work entries of one series view, each carrying
// its own web_url. Shared by a rail's main view and its alternates so both
// expose exactly the same MetaSeriesWork shape.
func (s *Service) railWorks(sd *upstreamSeriesDetail) []MetaSeriesWork {
	works := make([]MetaSeriesWork, 0, len(sd.Works))
	for _, entry := range sd.Works {
		if entry.Work == nil {
			continue
		}
		works = append(works, MetaSeriesWork{
			ID:          entry.Work.ID,
			Title:       entry.Work.Title,
			Position:    entry.Position,
			Authors:     toPersonRefs(entry.Work.Authors),
			CoverURL:    deref(entry.Work.CoverURL),
			WebURL:      s.workURL(entry.Work.ID),
			ReleaseDate: entry.Work.ReleaseDate,
		})
	}
	return works
}

// workURL builds the metadata site URL for a work id.
func (s *Service) workURL(id string) string {
	return s.baseURL + "/work?id=" + url.QueryEscape(id)
}

func toPersonRefs(in []upstreamPersonRef) []MetaPersonRef {
	out := make([]MetaPersonRef, 0, len(in))
	for _, p := range in {
		out = append(out, MetaPersonRef(p))
	}
	return out
}

// toCharacters maps the upstream character sidecar to the outward envelope,
// preserving upstream order. Returns nil (omitted) when there are none.
func toCharacters(in []upstreamCharacter) []MetaCharacter {
	if len(in) == 0 {
		return nil
	}
	out := make([]MetaCharacter, 0, len(in))
	for _, c := range in {
		out = append(out, MetaCharacter{
			ID:          c.ID,
			Name:        c.Name,
			Aliases:     c.Aliases,
			Role:        c.Role,
			Reveal:      MetaPosition(c.Reveal),
			Description: c.Description,
		})
	}
	return out
}

// toRecaps maps the upstream recap sidecar to the outward envelope, preserving
// upstream (position) order. Returns nil (omitted) when there are none.
func toRecaps(in []upstreamRecap) []MetaRecap {
	if len(in) == 0 {
		return nil
	}
	out := make([]MetaRecap, 0, len(in))
	for _, r := range in {
		out = append(out, MetaRecap{
			Through: MetaPosition(r.Through),
			Scope:   r.Scope,
			Text:    r.Text,
		})
	}
	return out
}

// toRecapSummary maps the upstream whole-book summary to the outward envelope.
// Returns nil (omitted) when upstream has none, or when it is present but
// entirely empty - an all-blank object would render as an empty catch-up card.
func toRecapSummary(in *upstreamRecapSummary) *MetaRecapSummary {
	if in == nil || (in.InShort == "" && in.Ending == "") {
		return nil
	}
	return &MetaRecapSummary{InShort: in.InShort, Ending: in.Ending}
}

// toCommunityDescription maps the upstream CC BY-SA description. Returns nil
// (omitted) when upstream has none, or - defensively, since metaserve never
// sends one - when its text is blank, which would render as an empty block
// under a license credit.
func toCommunityDescription(in *upstreamCommunityDescription) *MetaCommunityDescription {
	if in == nil || strings.TrimSpace(in.Text) == "" {
		return nil
	}
	return &MetaCommunityDescription{Text: in.Text, License: in.License}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
