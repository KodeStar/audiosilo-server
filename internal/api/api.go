// Package api wires the HTTP routes, middleware and handlers for the AudioSilo
// API. It is transport-only: business logic lives in the auth, catalog, library
// and media packages.
package api

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"path/filepath"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kodestar/audiosilo-server/internal/auth"
	"github.com/kodestar/audiosilo-server/internal/automatch"
	"github.com/kodestar/audiosilo-server/internal/bridge"
	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/chaptercheck"
	"github.com/kodestar/audiosilo-server/internal/config"
	"github.com/kodestar/audiosilo-server/internal/coverage"
	"github.com/kodestar/audiosilo-server/internal/covercolors"
	"github.com/kodestar/audiosilo-server/internal/importer"
	"github.com/kodestar/audiosilo-server/internal/kosync"
	"github.com/kodestar/audiosilo-server/internal/library"
	"github.com/kodestar/audiosilo-server/internal/matchrun"
	"github.com/kodestar/audiosilo-server/internal/media"
	"github.com/kodestar/audiosilo-server/internal/meta"
	"github.com/kodestar/audiosilo-server/internal/metadata"
	"github.com/kodestar/audiosilo-server/internal/metamirror"
	"github.com/kodestar/audiosilo-server/internal/metapeople"
	"github.com/kodestar/audiosilo-server/internal/modules"
	"github.com/kodestar/audiosilo-server/internal/podcast"
	"github.com/kodestar/audiosilo-server/internal/podcast/discovery"
	"github.com/kodestar/audiosilo-server/internal/quota"
	"github.com/kodestar/audiosilo-server/internal/upcoming"
	"github.com/kodestar/audiosilo-server/internal/web"
)

// Version is the server version reported by GET /api/v1/server (and shown in the
// admin console + web player). It is overridden at build time from the release
// git tag via -ldflags "-X .../internal/api.Version=<tag>" (see Dockerfile +
// image.yml); an un-stamped build (e.g. local `go build`/`go run`) reports "dev".
var Version = "dev"

// webDemoPath is the web player's instant-demo screen, under the /web mount. The
// site root redirects here in demo mode. It is a route in the separately-shipped
// frontend, so this is the single point of coupling - keep it in sync with the
// player's router (the Docker image pins a matching web build).
const webDemoPath = "/web/demo"

// API holds handler dependencies.
type API struct {
	prefetch      *podcast.Prefetcher
	podcastDemand *podcast.Demand
	// boot is the config the server started with; live (read through config())
	// is the one it works with now, swapped whole by a settings save
	// (handlers_settings.go). Neither is ever mutated in place.
	boot    *config.Config
	live    atomic.Pointer[liveConfig]
	auth    *auth.Service
	cat     *catalog.Catalog
	scanner *library.Scanner
	ffmpeg  string // path to ffmpeg for on-the-fly transcoding; "" disables it
	// meta resolves book asin/isbn against the community metadata API (Phase 1.5).
	// It is constructed whenever metadata.base_url is a valid absolute http(s) URL
	// (regardless of metadata.enabled), so the runtime admin toggle can flip the
	// feature on without a restart; nil only when base_url is empty/invalid, in
	// which case the feature is unavailable and cannot be enabled. The live
	// config's metadata.enabled is the on/off switch: the handler and the
	// `metadata` capability flag gate on meta != nil AND it (metadataOn).
	meta *meta.Service
	// mirror is mirror mode's local copy of the community metadata, in front of
	// meta (SetMetaMirror); nil in remote mode.
	mirror *metamirror.Mirror
	// matchRuns runs bulk community matching (Health > Not matched).
	matchRuns *matchrun.Runner
	autoMatch *automatch.Runner
	// imports runs listening imports from Audiobookshelf (handlers_import.go).
	imports *importer.Service
	// chapterChecks fits community chapter lists onto books in the background
	// (StartChapterChecks) and on request; nil with meta.
	chapterChecks *chaptercheck.Runner
	// upcoming is the upcoming releases job (Track U1), nil without a
	// metadata service (StartUpcoming).
	upcoming *upcoming.Runner
	// kickUpcoming is upcoming.Kick (nil with it): a field so a test can see
	// the kick a settings change makes.
	kickUpcoming func()
	// coverage is the daily report of unknown Audible ASINs (LibraForge C3),
	// nil without a metadata service and on a demo server (StartCoverage).
	coverage *coverage.Runner
	// portraits is the person portraits job (internal/metapeople), nil without
	// a metadata service (StartPersonPortraits).
	portraits *metapeople.Runner
	// coverColors reads books' cover colours in the background
	// (StartCoverColors), so a book has one before anyone looks at its cover.
	coverColors *covercolors.Runner
	// kosync answers KOReader's pushes and pulls (handlers_kosync.go).
	kosync *kosync.Service
	// settingsMu serializes settings saves (read, change, write config.yaml, swap).
	settingsMu sync.Mutex
	log        *slog.Logger

	// rt is what the launcher reports about the running process (SetRuntime):
	// tool paths, start time, the log ring and the update checker.
	rt           Runtime
	toolVersions toolVersions
	// playerSource is where /web is served from ("embedded", "dir", ""), fixed
	// for the life of the process like the mount itself.
	playerSource string

	// baseCtx is the server lifecycle context; work detached from a request (a
	// book's re-read, which may outlast the request timeout) derives from it so it's
	// cancelled on shutdown instead of running on. Defaults to context.Background(); the app wires
	// the real one via SetBaseContext.
	baseCtx context.Context

	// resolving is the run of catalog.ResolveSources under way (resolveSources),
	// closed when it ends; resolveAgain asks it to run once more. resolveRetry
	// is the next run of one that failed, waiting out resolveRetryAfter (doubled
	// each time, resolveRetries times at most). resolveRun is
	// catalog.ResolveSources; both are fields so tests can fail the run and
	// shorten the wait.
	resolveMu         sync.Mutex
	resolving         chan struct{}
	resolveAgain      bool
	resolveRetry      *time.Timer
	resolveRetryAfter time.Duration
	resolveRun        func(context.Context) error

	// indexPath reads a path's book on demand (bookForPath's fallback):
	// scanner.IndexPathWithin, a field so tests can count the re-reads.
	indexPath func(ctx context.Context, lib catalog.Library, rel string, allow func(string) bool, background bool) (*catalog.Book, error)

	// podcastState reads a show's feed state for its Check now
	// (catalog.PodcastState), a field so tests can replace the show's identity
	// after it is read.
	podcastState func(ctx context.Context, lib int64, show string) (catalog.PodcastFeedState, error)

	// fetchCover fetches a community cover image (meta.Service.FetchCover, which
	// connects to public addresses only), a field so tests can serve covers from
	// loopback. nil with meta; the handlers that use it check metadataOn first.
	fetchCover func(ctx context.Context, url string, limit int64) ([]byte, error)
	// fetchPortrait fetches a person's portrait image (meta.Service.FetchPortrait:
	// meta.PortraitHost alone, public addresses only), a field so tests can serve
	// portraits from loopback and count the fetches. nil with meta; GET
	// /meta/portrait checks metadataOn first.
	fetchPortrait func(ctx context.Context, url, style string, limit int64) ([]byte, error)

	// timeoutDur bounds non-streaming requests (see the timeout middleware).
	// Defaults to requestTimeout; a field so tests can shorten it.
	timeoutDur time.Duration
	// opmlImportDur bounds an OPML import (opmlImportTimeout; a field so tests
	// can shorten it).
	opmlImportDur time.Duration
	// dirs is the folder picker's lister (library.ListDirs behind a deadline and
	// a few slots), which the setup preview checks its root through too; a field
	// so tests can hand it a listing that hangs.
	dirs *library.DirLister
	// mountHints is GET /admin/setup's mount hint reader, library.MountHints;
	// a field so tests can see when it is read.
	mountHints func(exclude ...string) []string
	// listed is the listings (their names) the stream and /fs check a path's
	// spelling against (asGiven), and a book read on demand (indexOnDemand),
	// the catalog's (Catalog.DirNames, which its
	// Spelling reads too) kept a few seconds; a field so a test on a disk that
	// tells case apart can list a folder as one that ignores it would.
	listed *metadata.DirNames

	// setupToken, when non-empty, enables the first-run web setup wizard (GET/POST
	// /setup): the wizard creates the first admin + a library. It is a one-time
	// secret the caller must present (carried in the URL fragment, never logged) so
	// a remote visitor can't seize an un-set-up server. The wizard also self-closes
	// once an admin exists. Empty = wizard disabled (the headless default, which
	// bootstraps the admin via the printed first-run banner instead).
	setupToken string

	// oidc is Sign in with OpenID Connect (handlers_oidc.go), nil when
	// auth.oidc.enabled was off at start.
	oidc *oidcFlow

	loginLimiter   *limiter       // per-IP lockout for password login
	oidcLimiter    *limiter       // per-IP lockout for failed OIDC callbacks
	redeemLimiter  *limiter       // per-IP lockout for auth-code redemption
	demoLimiter    *limiter       // per-IP cap on demo account creation
	accountLimiter *limiter       // per-IP cap on self-service password/recovery mutations
	ipLimiter      *quota.Limiter // general request rate, per IP (see rateLimit)
	bridgeLimiter  *quota.Limiter // authenticated Bridge requests, per credential (see requireBridge)
	tokenLimiter   *quota.Limiter // authenticated API rate, per credential (see requireAuth)
	mediaLimiter   *quota.Limiter // authenticated media rate, per credential (see requireMediaAuth)
	// health is /healthz's database probe, shared by the requests within
	// healthReuse of it (handleHealth): the route is outside the rate limit.
	health healthProbe
	// castKeepEvery is how often a response a cast token authenticated keeps
	// the token in use while it runs (keepCastInUse): auth.CastTouchInterval
	// (also what 0 means), shorter in tests.
	castKeepEvery time.Duration
	// castKeepRuns are the cast tokens responses are keeping in use, by token
	// id (keepCastInUse), guarded by castKeepMu.
	castKeepMu   sync.Mutex
	castKeepRuns map[int64]*castKeepRun
	// unreadableJobs holds the Bridge jobs whose damaged params the console's
	// job list or detail has logged, by id, so each is logged once
	// (logUnreadableJobs), not at every poll.
	unreadableJobs sync.Map

	// transcodeSem bounds the number of concurrent ffmpeg transcodes. Each transcode
	// is a long-lived process pinning roughly a core; without a cap a single client
	// (or any demo visitor) opening many ?transcode=1 streams could exhaust CPU on a
	// small self-hosted box. A full channel returns 503 rather than forking more.
	transcodeSem chan struct{}
	// transcodeHolds are the slots held by asks with a token, by ask, so a
	// repeat ask takes its earlier one's slot over, and a token's ask past
	// maxTranscodesPerToken one of its streams' (tokenHoldToTake, never a
	// download; transcode_slots.go); transcodeSeq
	// numbers the holds in the order they were taken. Both guarded by
	// transcodeMu.
	transcodeMu    sync.Mutex
	transcodeHolds map[transcodeAsk]*transcodeHold
	transcodeSeq   uint64
	// remux is the cache of Matroska files holding MP3 copied into plain MP3
	// (server#174), served at the same stream URL while ffmpeg is configured
	// (remuxOn). nil without a data dir.
	remux *media.FileCache
	// renditions is the watch rendition cache (Track W2): a small AAC copy of
	// each audio file of a book, made on request (handlers_renditions.go),
	// offered while ffmpeg is configured (renditionsOn). nil without a data dir.
	renditions *media.FileCache
	// renditionWait is how long a rendition request waits for its encode before
	// it answers 503 rendition_pending (remuxDownloadWait; a field so tests can
	// shorten it).
	renditionWait time.Duration
	// remuxWait is how long a stream waits for a cold remux before it is
	// transcoded live instead (remuxColdWait; a field so tests can shorten it).
	remuxWait time.Duration
	// favouriteWait bounds how long POST /favourites waits for the on-demand
	// index of a book no scan has reached (favouriteIndexWait; a field so tests
	// can shorten it).
	favouriteWait time.Duration
	// remuxLongWait bounds the longer wait of a download, or a stream with every
	// transcode slot busy, for a remux still running (remuxDownloadWait; a field
	// so tests can shorten it).
	remuxLongWait time.Duration

	// thumbs caches cover thumbnails (GET cover ?size= and the admin console's
	// batch); coverReads bounds the art being read or waiting to be decoded and
	// thumbSem how many are decoded at once, both across requests (see
	// handlers_covers.go).
	thumbs     *media.ThumbCache
	coverReads chan struct{}
	thumbSem   chan struct{}
	// colorWriteWait bounds recording the colours a thumbnail read
	// (coverColorWriteTimeout; a field so tests, which read the colour back,
	// can give a loaded run's writer longer).
	colorWriteWait time.Duration
	// fileWait is how long a request waits for a look at a library file (a
	// cover's stat and read) before answering 503, or with what is stored
	// (/item's look at the book's ebook), and streamWait for a stream's open:
	// each is a metadata.Bounded call, so one on a share that stopped
	// answering never holds its handler (fileWaitTimeout, streamOpenTimeout;
	// fields so tests can shorten them).
	fileWait   time.Duration
	streamWait time.Duration
	// communityReads bounds the community covers being fetched or waiting to be
	// decoded for thumbnails, across requests (handlers_community_covers.go), as
	// coverReads does the library's own art.
	communityReads chan struct{}
	// community shares a community cover's fetch between the asks for it at
	// once, and remembers the ones that failed recently (communityThumbnail).
	community communityFlights
	// libraryThumbs shares a library cover thumbnail's read between the asks
	// for it at once (sharedThumbnail; communityFlights with no failure
	// memory: an unreadable cover is asked again at once). coverBatchWait is
	// how long the console's batch waits for its covers (coverBatchTimeout; a
	// field so tests can shorten it, or wait a loaded run's covers out).
	libraryThumbs  communityFlights
	coverBatchWait time.Duration
	// coverWork counts the batch's thumbnails being made, which may outlive
	// its answer (WaitMediaCaches waits for them).
	coverWork sync.WaitGroup
	// Book reads that may outlive a favourite or admin Re-read request.
	bookReadMu      sync.Mutex
	bookReadsClosed bool
	bookReads       sync.WaitGroup
	// readalongRead reads a book's read-along map (library.ReadReadalongMap;
	// a test counts the reads).
	readalongRead func(lib catalog.Library, bookPath string, folder bool) ([]byte, fs.FileInfo, error)

	// bridge is the Bridge's status and job queue (SetBridge, before Handler).
	bridge *bridge.Service

	// modules is the managed module registry (SetModules, before Handler) and
	// moduleRuns their background work while each is on (modules.go).
	modules    []modules.Module
	moduleRuns modules.Runner
	// audiblePollFolds are the backups a poll asked for being queued past the
	// Bridge's titles call (afterAudiblePoll); StopModules waits for them.
	// audiblePollStopped, set by StopModules before it waits, starts no more;
	// audiblePollMu guards it with each start, so none is added once the wait
	// began. audibleAfterPoll queues them: audible.Queues.AfterPoll when nil,
	// a field so tests can hold it.
	audiblePollFolds   sync.WaitGroup
	audiblePollMu      sync.Mutex
	audiblePollStopped bool
	audibleAfterPoll   func(ctx context.Context, account string) (int, error)

	// discovery is podcast directory search and its artwork proxy (Bridge Phase
	// 2c-3), nil when podcasts.discovery.enabled was off at start; opml holds
	// the OPML transfer budgets (handlers_podcast_discovery.go).
	discovery *discovery.Service
	opml      opmlTransfers
	lists     *listCache // the player's book lists, by content generation (listcache.go)

	// streams remembers recent transcoded streams per token, so the progress saves
	// that follow mark the listening session as transcoded.
	streams *catalog.StreamMarks
}

// New constructs an API. ffmpeg is the path to an ffmpeg binary used for
// on-the-fly transcoding ("" disables it).
func New(cfg *config.Config, authSvc *auth.Service, cat *catalog.Catalog, scanner *library.Scanner, ffmpeg string, log *slog.Logger) *API {
	if log == nil {
		log = slog.Default()
	}
	// Construct the metadata lookup service whenever base_url is a valid absolute
	// http(s) URL - independent of metadata.enabled - so the admin runtime toggle
	// can turn it on without a restart. nil only when base_url is empty/invalid, in
	// which case the feature is permanently unavailable until the config gains one.
	var metaSvc *meta.Service
	if cfg.Metadata.ValidBaseURL() {
		metaSvc = meta.NewService(cfg.Metadata.BaseURL, nil)
		// Its cache's persistent second level, in the server's own database. No
		// config key of its own: it is read and written only through the
		// service, which only runs while metadata.enabled is on.
		metaSvc.SetStore(metaStore{cat: cat, log: log})
		// An ASIN the unknown-ASIN report holds as unknown, found by a lookup:
		// off Health's list now, not at the report's monthly recheck.
		metaSvc.SetASINFound(clearFoundASIN(cat, log))
	}
	a := &API{
		boot:              cfg,
		auth:              authSvc,
		cat:               cat,
		scanner:           scanner,
		indexPath:         scanner.IndexPathWithin,
		podcastState:      cat.PodcastState,
		resolveRun:        cat.ResolveSources,
		resolveRetryAfter: time.Minute,
		ffmpeg:            ffmpeg,
		meta:              metaSvc,
		log:               log,
		baseCtx:           context.Background(),
		timeoutDur:        requestTimeout,
		opmlImportDur:     opmlImportTimeout,
		mountHints:        library.MountHints,
		listed:            cat.DirNames(),
		dirs:              library.NewDirLister(library.ListDirs, dirListSlots, dirListTimeout),
		loginLimiter:      newLimiter(10, 15*time.Minute),
		oidcLimiter:       newLimiter(10, 15*time.Minute),
		redeemLimiter:     newLimiter(10, 15*time.Minute),
		demoLimiter:       newLimiter(5, 15*time.Minute),  // ≤5 demo accounts per IP / 15 min
		accountLimiter:    newLimiter(10, 15*time.Minute), // ≤10 password/recovery mutations per IP / 15 min

		castKeepEvery:  auth.CastTouchInterval,
		transcodeSem:   make(chan struct{}, maxConcurrentTranscodes),
		transcodeHolds: make(map[transcodeAsk]*transcodeHold),
		remuxWait:      remuxColdWait,
		remuxLongWait:  remuxDownloadWait,
		renditionWait:  remuxDownloadWait,
		favouriteWait:  favouriteIndexWait,
		thumbs:         media.NewThumbCache(thumbCacheBytes),
		coverReads:     make(chan struct{}, maxCoverReads),
		colorWriteWait: coverColorWriteTimeout,
		fileWait:       fileWaitTimeout,
		coverBatchWait: coverBatchTimeout,
		readalongRead:  library.ReadReadalongMap,
		streamWait:     streamOpenTimeout,
		thumbSem:       make(chan struct{}, maxConcurrentThumbnails),
		communityReads: make(chan struct{}, maxCommunityCoverReads),
		streams:        catalog.NewStreamMarks(),
		opml:           newOPMLTransfers(),
		lists:          newListCache(),
	}
	a.initRateLimits(time.Now)
	if cfg.DataDir != "" {
		if rm, err := media.NewRemuxer(filepath.Join(cfg.DataDir, "cache", "remux"), log); err != nil {
			log.Warn("remux cache unavailable: Matroska is served as stored", "err", err)
		} else {
			a.remux = rm
		}
		if rc, err := media.NewRenditionCache(filepath.Join(cfg.DataDir, "cache", "renditions", media.RenditionWatch), log); err != nil {
			log.Warn("rendition cache unavailable: no watch renditions", "err", err)
		} else {
			a.renditions = rc
		}
		if a.remux != nil && a.renditions != nil {
			a.remux.ShareDiskGuard(a.renditions) // one disk (<data>/cache): one reservation
		}
	}
	a.imports = importer.New(cat, authUsers{authSvc}, time.Local, a.SessionRetention, log)
	// The runner exists without a service too, for clearing matches: its runs
	// are refused first (metadataOff).
	var matcher matchrun.Matcher
	if metaSvc != nil {
		a.fetchCover = metaSvc.FetchCover
		a.fetchPortrait = metaSvc.FetchPortrait
		matcher = metaSvc
		// Its first pass waits for a mirror's local copy (server#282), so a
		// start sends no lookups to the service while the copy loads.
		a.chapterChecks = chaptercheck.New(cat, metaSvc, ffmpeg, a.metadataOn, a.mirrorLoaded, log)
		// Every book indexed or edited (a scan, a match applied, an ASIN typed) may
		// be due a chapter check now: wake the background pass.
		cat.OnBookChange(a.chapterChecks.Kick)
		// Upcoming releases: daily, and a light pass once a burst of new or
		// edited books settles (new works, new series).
		a.upcoming = upcoming.New(cat, metaSvc, upcoming.Options{
			On: a.upcomingOn,
			// The books' work ids (step 1) whenever metadata is on: they ride on
			// the player's lists (other recordings together, server#241).
			Resolve: a.metadataOn,
			Window:  func() int { return a.config().Upcoming.Window() },
			// The live notifications, read when a run announces.
			Announce: func(ctx context.Context, releases []upcoming.Release) {
				upcoming.Announce(ctx, a.rt.Notify, releases)
			},
			// Its first run waits for a mirror's local copy, as the chapter
			// checks do (server#454).
			Loaded: a.mirrorLoaded,
			Log:    log,
		})
		a.kickUpcoming = a.upcoming.Kick
		cat.OnBookChange(a.upcoming.Kick)
		// Person portraits: daily, and after book changes (a match applied: a
		// work's people) at most hourly.
		a.portraits = metapeople.New(cat, metaSvc, metapeople.Options{On: a.metadataOn, Loaded: a.mirrorLoaded, Log: log})
		cat.OnBookChange(a.portraits.Kick)
		// The unknown-ASIN report: opt-in, daily, never on a demo server (its
		// books are the demo's, not anyone's library).
		if !cfg.Demo.Enabled {
			a.coverage = coverage.New(cat, metaSvc, coverage.Options{On: a.reportUnknownOn, Loaded: a.mirrorLoaded, Log: log})
		}
	}
	// And a cover colour (a new book, a new cover).
	a.coverColors = covercolors.New(cat, a.colorCover, log)
	cat.OnBookChange(a.coverColors.Kick)
	// KOReader sync: a book's ebook opened as the reader's route opens it, with
	// the stream's wait (read at each open: tests shorten it).
	a.kosync = kosync.New(kosync.Config{Catalog: cat, Open: func(ctx context.Context, lib catalog.Library, book *catalog.Book) (*kosync.Ebook, func(), error) {
		return kosync.OpenEbook(a.streamWait)(ctx, lib, book)
	}})
	a.matchRuns = matchrun.New(cat, matcher, a.saveMatchCover, a.metadataOn, log)
	a.autoMatch = automatch.New(cat, a.matchRuns, automatch.Options{
		On: func() bool { return a.config().Metadata.AutoMatch }, Metadata: a.metadataOn,
		Region: func() string { return a.config().Metadata.PreferredRegion() }, ScansBusy: scanner.Busy,
		Loaded: a.mirrorLoaded, Log: log,
	})
	cat.OnBookChange(a.autoMatch.Kick)
	a.live.Store(newLiveConfig(cfg, cfg))
	a.discovery = a.newDiscovery()
	a.playerSource = web.PlayerSource(cfg.WebDir)
	a.oidc = newOIDCFlow(cfg.Auth.OIDC, log)
	authSvc.SetSSOIssuer(a.oidcIssuer)
	a.rt.StartedAt = time.Now()
	return a
}

// remuxOn reports whether an .mka holding MP3 is served as its remuxed MP3:
// ffmpeg configured (read per request; tests flip it) and the cache open.
func (a *API) remuxOn() bool { return a.remux != nil && a.ffmpeg != "" }

// renditionsOn reports whether watch renditions are offered: ffmpeg
// configured (read per request; tests flip it) and the cache open.
func (a *API) renditionsOn() bool { return a.renditions != nil && a.ffmpeg != "" }

// WaitMediaCaches waits for the remuxes, warms and rendition encodes under way
// to end (the launcher defers it, so once shutdown cancels the base context
// their ffmpeg is killed and its .part removed before the process exits), and
// for the cover thumbnails a console batch answered without (bounded reads),
// so none records its colour after the database closed, and for the detached
// book reads (startBookRead: the Re-reads answered still_reading and the
// favourites' reads, ended by the base context too), these only until wait
// ends: one left then ends on its own (see library.Scanner.WaitReads).
func (a *API) WaitMediaCaches(wait context.Context) {
	a.bookReadMu.Lock()
	a.bookReadsClosed = true
	a.bookReadMu.Unlock()
	for _, c := range []*media.FileCache{a.remux, a.renditions} {
		if c != nil {
			c.Wait()
		}
	}
	a.coverWork.Wait()
	done := make(chan struct{})
	go func() { a.bookReads.Wait(); close(done) }()
	select {
	case <-done:
	case <-wait.Done():
	}
}

// startBookRead admits a detached read until shutdown starts draining them.
func (a *API) startBookRead(read func()) bool {
	a.bookReadMu.Lock()
	defer a.bookReadMu.Unlock()
	if a.bookReadsClosed {
		return false
	}
	a.bookReads.Go(read)
	return true
}

// maxConcurrentTranscodes caps simultaneous ffmpeg transcodes across all clients.
const maxConcurrentTranscodes = 4

// maxTranscodesPerToken caps the transcode slots one token holds at once, so
// one client (a demo visitor included) can't hold every slot with asks that
// differ only in ?t=: its next ask takes over one of its own streams' slots
// instead (the same file's earliest, else its oldest; never a download's),
// or is busy when the token holds only downloads.
const maxTranscodesPerToken = 2

// EnableSetup turns on the first-run setup wizard, guarded by token (a one-time
// secret carried in the /setup URL fragment). Call before Handler(). The wizard
// still refuses to run once an admin exists, so this is safe to leave enabled.
func (a *API) EnableSetup(token string) { a.setupToken = token }

// SetBaseContext sets the server lifecycle context that detached background work
// derives from, so it's cancelled on shutdown. Call before Handler().
func (a *API) SetBaseContext(ctx context.Context) {
	a.baseCtx = ctx
	if a.scanner != nil {
		// The on-demand reads that outlive their requests end with the server.
		a.scanner.SetBaseContext(ctx)
	}
	if a.prefetch != nil {
		a.prefetch.Context = ctx
	}
	if a.meta != nil {
		// The previous works' lookups a /meta leaves running end with the server.
		a.meta.SetBaseContext(ctx)
	}
	if a.discovery != nil {
		// Shutdown ends the directory and artwork fetches in flight, and
		// starts none.
		a.discovery.Bind(ctx)
	}
}

// StartSourceResolves goes on with the re-resolve of the libraries whose
// metadata source changed before a stop cut it short (resolveSources).
func (a *API) StartSourceResolves() { a.resolveSources() }

// resolveRetries is how many times in a row a failed re-resolve is run again
// (after one minute, then two, up to 32: about an hour in all) before it is left
// for the next metadata source change or start.
const resolveRetries = 6

// resolveSources runs catalog.ResolveSources on a goroutine of its own, one run
// at a time on the server's lifetime (baseCtx), and returns a channel closed once
// a run that began after this call has ended. A run that fails leaves its
// libraries due (a locked database, a full disk), so it is run again by itself,
// each time after twice as long and resolveRetries times at most: a library that
// can never be re-resolved stops there.
func (a *API) resolveSources() <-chan struct{} { return a.startResolve(0) }

// startResolve is resolveSources for a run that follows `failed` failed ones in
// a row.
func (a *API) startResolve(failed int) <-chan struct{} {
	a.resolveMu.Lock()
	defer a.resolveMu.Unlock()
	if a.resolving != nil {
		a.resolveAgain = true // the change may have come after the run read what is due
		return a.resolving
	}
	if a.resolveRetry != nil {
		a.resolveRetry.Stop() // this run is that one
		a.resolveRetry = nil
	}
	done := make(chan struct{})
	a.resolving = done
	go func() {
		for {
			err := a.resolveOnce()
			if a.baseCtx.Err() != nil {
				err = nil // stopped: what is left goes on at the next start
			}
			if err != nil {
				a.log.Warn("re-resolving books for a new metadata source failed", "err", err)
			}
			a.resolveMu.Lock()
			if a.resolveAgain {
				a.resolveAgain, failed = false, 0
				a.resolveMu.Unlock()
				continue
			}
			a.resolving = nil
			if err != nil && failed < resolveRetries {
				a.resolveRetry = time.AfterFunc(a.resolveRetryAfter<<failed, func() {
					if a.baseCtx.Err() == nil {
						a.startResolve(failed + 1)
					}
				})
			}
			a.resolveMu.Unlock()
			close(done)
			return
		}
	}()
	return done
}

// resolvePending reports whether a re-resolve is under way or, having failed,
// waits to be run again (resolveRetry): a run that ended (resolveSources'
// channel closed) with one pending left books on their old metadata source.
func (a *API) resolvePending() bool {
	a.resolveMu.Lock()
	defer a.resolveMu.Unlock()
	return a.resolving != nil || a.resolveRetry != nil
}

// resolveOnce is one run of catalog.ResolveSources. A panic in it is that run's
// failure: on this goroutine it would otherwise take the server down, and again
// at every start while the library stays due.
func (a *API) resolveOnce() (err error) {
	defer func() {
		if p := recover(); p != nil {
			a.log.Error("re-resolving books for a new metadata source panicked", "panic", p, "stack", string(debug.Stack()))
			err = fmt.Errorf("re-resolve panicked: %v", p)
		}
	}()
	return a.resolveRun(a.baseCtx)
}

// StartChapterChecks starts the background community chapter checks
// (chaptercheck.Runner.Run) for ctx's lifetime; nothing without metadata.
func (a *API) StartChapterChecks(ctx context.Context) {
	if a.chapterChecks != nil {
		go a.chapterChecks.Run(ctx)
	}
}

// StartUpcoming starts the upcoming releases job (upcoming.Runner.Run) for
// ctx's lifetime; nothing without metadata.
func (a *API) StartUpcoming(ctx context.Context) {
	if a.upcoming != nil {
		go a.upcoming.Run(ctx)
	}
}

// StartPersonPortraits starts the person portraits job (metapeople.Runner.Run)
// for ctx's lifetime; nothing without metadata. The channel closes once the job
// has ended, its last batch of reads written (flushLeft): the launcher waits for
// it before closing the catalog, so that write never meets a closed database.
func (a *API) StartPersonPortraits(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	if a.portraits == nil {
		close(done)
		return done
	}
	go func() { defer close(done); a.portraits.Run(ctx) }()
	return done
}

// StartAutoMatch runs automatic matches under the server lifetime. The launcher
// joins the scheduler before closing the catalog.
func (a *API) StartAutoMatch(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	go func() { defer close(done); a.autoMatch.Run(ctx) }()
	return done
}

// StartCoverage starts the daily unknown-ASIN report (coverage.Runner.Run) for
// ctx's lifetime; nothing without metadata or on a demo server.
func (a *API) StartCoverage(ctx context.Context) {
	if a.coverage != nil {
		go a.coverage.Run(ctx)
	}
}

// StartCoverColors starts the background cover colour pass
// (covercolors.Runner.Run) for ctx's lifetime.
func (a *API) StartCoverColors(ctx context.Context) {
	go a.coverColors.Run(ctx)
}

// Handler returns the root http.Handler with all routes and global middleware.
func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.Handle("GET /api/v1/libraries/{id}/podcasts", a.requireAuth(compressJSON(a.handlePodcastShows)))
	mux.Handle("GET /api/v1/libraries/{id}/podcasts/episodes", a.requireAuth(compressJSON(a.handlePodcastEpisodes)))
	mux.Handle("GET /api/v1/libraries/{id}/podcasts/fetch", a.requireAuth(compressJSON(a.handlePodcastFetch)))
	mux.Handle("POST /api/v1/libraries/{id}/podcasts/fetch", a.requireAuth(notDemo(http.HandlerFunc(a.handlePodcastFetch))))
	mux.Handle("GET /api/v1/me/podcasts", a.requireAuth(compressJSON(a.handleMyPodcasts)))
	// Not the module's: clearing a failed request is housekeeping, and the
	// list it clears (/me/podcasts) is core.
	mux.Handle("DELETE /api/v1/podcasts/requests/{id}", a.requireAuth(notDemo(http.HandlerFunc(a.handlePodcastRequestDismiss))))
	pr := moduleRoutes{a: a, mux: mux, id: bridge.ModulePodcasts}
	pr.User("POST /api/v1/podcasts/follow", http.HandlerFunc(a.handlePodcastFollow))
	pr.User("DELETE /api/v1/podcasts/follow", http.HandlerFunc(a.handlePodcastUnfollow))
	pr.User("POST /api/v1/podcasts/check", http.HandlerFunc(a.handlePodcastCheck))
	a.mountPodcastTransfer(mux)
	mux.Handle("GET /api/v1/admin/libraries/{id}/podcasts/retention", a.requireAdmin(notDemo(compressJSON(a.handleAdminPodcastRetention))))
	mux.Handle("PUT /api/v1/admin/libraries/{id}/podcasts/retention", a.requireAdmin(notDemo(http.HandlerFunc(a.handleAdminPodcastRetention))))
	mux.Handle("DELETE /api/v1/admin/libraries/{id}/podcasts/retention", a.requireAdmin(notDemo(http.HandlerFunc(a.handleAdminPodcastRetention))))
	mux.Handle("POST /api/v1/admin/libraries/{id}/podcasts/fetch", a.requireAdmin(notDemo(http.HandlerFunc(a.handleAdminPodcastFetch))))
	mux.Handle("GET /api/v1/bridge/libraries/{id}/podcasts/retention", a.requireBridge(a.handleBridgePodcastRetention))
	mux.Handle("POST /api/v1/bridge/libraries/{id}/podcasts/retention/check", a.requireBridge(a.handleBridgePodcastRetentionCheck))
	mux.Handle("GET /api/v1/bridge/libraries/{id}/marker", a.requireBridge(a.handleBridgeMarker))
	// Public.
	mux.Handle("GET /api/v1/server", compressJSON(a.handleServerInfo))
	// Liveness/readiness probe (public): reports DB read-reachability for a
	// container healthcheck. Both /healthz and the API-prefixed form are served
	// (healthPatterns), outside the rate limit.
	for _, p := range healthPatterns {
		mux.HandleFunc(p, a.handleHealth)
	}
	mux.HandleFunc("POST /api/v1/auth/redeem", a.handleRedeem)
	mux.HandleFunc("POST /api/v1/auth/exchange", a.handleExchange)
	mux.HandleFunc("POST /api/v1/auth/login", a.handleLogin)
	// Sign in with OpenID Connect: the browser's flow (handlers_oidc.go).
	mux.HandleFunc("GET "+oidcStartPath, a.handleOIDCStart)
	mux.HandleFunc("GET "+oidcCallbackPath, a.handleOIDCCallback)
	mux.HandleFunc("POST "+oidcFinishPath, a.handleOIDCFinish)
	mux.HandleFunc("POST /api/v1/demo/session", a.handleDemoSession)
	// The Bridge trades a pairing code for its token (handlers_bridge.go).
	mux.HandleFunc("POST /api/v1/bridge/pair", a.handleBridgeExchange)

	// First-run setup wizard (public; off unless the launcher enabled it via
	// EnableSetup, and self-disables once an admin exists: either way the page
	// redirects to /admin and POST is 409). Token-guarded on POST.
	mux.HandleFunc("GET /setup", a.handleSetupPage)
	mux.HandleFunc("POST /setup", a.handleSetup)

	// Native deep-link association files (public; 404 unless configured).
	mux.HandleFunc("GET /.well-known/apple-app-site-association", a.handleAppleAppSiteAssociation)
	mux.HandleFunc("GET /.well-known/assetlinks.json", a.handleAssetLinks)

	// Authenticated (session token).
	mux.Handle("POST /api/v1/auth/pair", a.requireAuth(notKid(http.HandlerFunc(a.handlePair))))
	mux.Handle("POST /api/v1/auth/logout", a.requireAuth(http.HandlerFunc(a.handleLogout)))
	// Self-service recovery: set your own password and/or mint a durable recovery
	// code so you can get back in after signing out without an admin.
	mux.Handle("POST /api/v1/auth/password", a.requireAuth(notKid(http.HandlerFunc(a.handleSetPassword))))
	mux.Handle("POST /api/v1/auth/recovery", a.requireAuth(notKid(http.HandlerFunc(a.handleGenerateRecovery))))
	mux.Handle("DELETE /api/v1/auth/recovery", a.requireAuth(http.HandlerFunc(a.handleDeleteRecovery)))
	// Personal API keys: user-minted, non-expiring bearer credentials for headless
	// integrations. Owner-scoped mint/list/revoke; each key acts as its owner.
	mux.Handle("POST /api/v1/auth/tokens", a.requireAuth(notKid(http.HandlerFunc(a.handleCreateAPIToken))))
	mux.Handle("GET /api/v1/auth/tokens", a.requireAuth(http.HandlerFunc(a.handleListAPITokens)))
	mux.Handle("DELETE /api/v1/auth/tokens/{id}", a.requireAuth(http.HandlerFunc(a.handleRevokeAPIToken)))
	mux.Handle("GET /api/v1/me", a.requireAuth(compressJSON(a.handleMe)))
	// The server's home and away addresses, for a device paired before one was set.
	mux.Handle("GET /api/v1/addresses", a.requireAuth(compressJSON(a.handleAddresses)))

	// Content is addressed by (library, path) via ?path= - the path is the
	// identity. The filesystem view is filtered to the caller's share scope.
	mux.Handle("GET /api/v1/libraries", a.requireAuth(compressJSON(a.handleListLibraries)))
	mux.Handle("GET /api/v1/libraries/{id}/fs", a.requireAuth(compressJSON(a.handleBrowseFS)))
	mux.Handle("GET /api/v1/libraries/{id}/books", a.requireAuth(compressJSON(a.handleListBooks)))
	mux.Handle("GET /api/v1/libraries/{id}/authors", a.requireAuth(compressJSON(a.handleBrowsePeople(catalog.PeopleAuthors, "authors"))))
	mux.Handle("GET /api/v1/libraries/{id}/narrators", a.requireAuth(compressJSON(a.handleBrowsePeople(catalog.PeopleNarrators, "narrators"))))
	mux.Handle("GET /api/v1/libraries/{id}/series", a.requireAuth(compressJSON(a.handleBrowseSeries)))
	mux.Handle("GET /api/v1/libraries/{id}/series/books", a.requireAuth(compressJSON(a.handleSeriesBooks)))
	mux.Handle("GET /api/v1/libraries/{id}/item", a.requireAuth(compressJSON(a.handleItem)))
	mux.Handle("GET /api/v1/libraries/{id}/next", a.requireAuth(compressJSON(a.handleNext)))
	mux.Handle("GET /api/v1/libraries/{id}/chapters", a.requireAuth(compressJSON(a.handleChapters)))
	mux.Handle("GET /api/v1/libraries/{id}/meta", a.requireAuth(compressJSON(a.handleMeta)))
	// Community work lookup by metadata-site work id - global, read-only data
	// (no library, nothing to scope), so plain auth. The id is a query param
	// because work-id slugs are not path-segment safe.
	mux.Handle("GET /api/v1/meta/work", a.requireAuth(compressJSON(a.handleMetaWork)))
	// Media GETs accept the session token as a ?token= query param (browser
	// <img>/<audio> can't set headers); other routes do not (see requireMediaAuth).
	// A book's own cover and stream also take a cast token (requireBookMediaAuth).
	mux.Handle("GET /api/v1/libraries/{id}/cover", a.requireBookMediaAuth(http.HandlerFunc(a.handleCover)))
	mux.Handle("GET /api/v1/libraries/{id}/stream", a.requireBookMediaAuth(http.HandlerFunc(a.handleStream)))
	// Watch renditions of a book's files (Track W2): prepare them all, or read
	// where each stands; the files themselves come from /stream?rendition=.
	mux.Handle("POST /api/v1/libraries/{id}/renditions", a.requireAuth(http.HandlerFunc(a.handlePrepareRenditions)))
	mux.Handle("GET /api/v1/libraries/{id}/renditions", a.requireAuth(compressJSON(a.handleRenditionStatus)))
	// A community cover the book's /meta envelope hands out, as a thumbnail from
	// this server (the web player's CSP takes images only from it).
	mux.Handle("GET /api/v1/libraries/{id}/meta/cover", a.requireMediaAuth(http.HandlerFunc(a.handleMetaCover)))
	// Person portraits (capability person_portraits): the names in the caller's
	// books that link to a community person with a portrait, and a portrait as a
	// thumbnail from this server (?token= works: the player draws it as an image).
	// And one of those names' profile (capability person_descriptions): the
	// person's description beside their portraits.
	mux.Handle("GET /api/v1/people/portraits", a.requireAuth(compressJSON(a.handlePersonPortraits)))
	mux.Handle("GET /api/v1/people/profile", a.requireAuth(compressJSON(a.handlePersonProfile)))
	mux.Handle("GET /api/v1/meta/portrait", a.requireMediaAuth(http.HandlerFunc(a.handleMetaPortrait)))
	// The reader (Bridge Phase 3b, capability ebooks): a book's ebook, header auth
	// only (requireAuth: never ?token=, no URL token), and the reader's place in it.
	mux.Handle("GET /api/v1/libraries/{id}/ebook", a.requireAuth(http.HandlerFunc(a.handleEbook)))
	mux.Handle("GET /api/v1/libraries/{id}/readalong", a.requireAuth(compressJSON(a.handleReadalong)))
	mux.Handle("GET /api/v1/libraries/{id}/reading-progress", a.requireAuth(compressJSON(a.handleGetReadingProgress)))
	mux.Handle("PUT /api/v1/libraries/{id}/reading-progress", a.requireAuth(http.HandlerFunc(a.handlePutReadingProgress)))
	mux.Handle("GET /api/v1/search", a.requireAuth(compressJSON(a.handleSearch)))
	mux.Handle("GET /api/v1/books/recent", a.requireAuth(compressJSON(a.handleRecentBooks)))

	// Per-user listening state, addressed by (library, path).
	mux.Handle("GET /api/v1/me/progress", a.requireAuth(compressJSON(a.handleListProgress)))
	mux.Handle("GET /api/v1/libraries/{id}/progress", a.requireAuth(compressJSON(a.handleGetProgress)))
	mux.Handle("PUT /api/v1/libraries/{id}/progress", a.requireAuth(http.HandlerFunc(a.handlePutProgress)))
	mux.Handle("POST /api/v1/me/listening/sync", a.requireAuth(http.HandlerFunc(a.handleListeningSync)))
	mux.Handle("GET /api/v1/libraries/{id}/bookmarks", a.requireAuth(compressJSON(a.handleListBookmarks)))
	mux.Handle("POST /api/v1/libraries/{id}/bookmarks", a.requireAuth(http.HandlerFunc(a.handleAddBookmark)))
	mux.Handle("DELETE /api/v1/bookmarks/{id}", a.requireAuth(http.HandlerFunc(a.handleDeleteBookmark)))
	mux.Handle("GET /api/v1/libraries/{id}/notes", a.requireAuth(compressJSON(a.handleListNotes)))
	mux.Handle("POST /api/v1/libraries/{id}/notes", a.requireAuth(http.HandlerFunc(a.handleAddNote)))
	mux.Handle("DELETE /api/v1/notes/{id}", a.requireAuth(http.HandlerFunc(a.handleDeleteNote)))
	mux.Handle("GET /api/v1/me/history", a.requireAuth(compressJSON(a.handleListAllHistory)))
	mux.Handle("GET /api/v1/libraries/{id}/history", a.requireAuth(compressJSON(a.handleListHistory)))
	mux.Handle("POST /api/v1/libraries/{id}/history", a.requireAuth(http.HandlerFunc(a.handleAddHistory)))
	mux.Handle("GET /api/v1/me/favourites", a.requireAuth(compressJSON(a.handleListFavourites)))
	mux.Handle("POST /api/v1/libraries/{id}/favourites", a.requireAuth(http.HandlerFunc(a.handleAddFavourite)))
	mux.Handle("DELETE /api/v1/libraries/{id}/favourites", a.requireAuth(http.HandlerFunc(a.handleRemoveFavourite)))

	// Phase 1b: up next + collections
	mux.Handle("GET /api/v1/me/queue", a.requireAuth(compressJSON(a.handleGetQueue)))
	mux.Handle("PUT /api/v1/me/queue", a.requireAuth(http.HandlerFunc(a.handleSetQueue)))
	mux.Handle("POST /api/v1/me/queue", a.requireAuth(http.HandlerFunc(a.handleAddToQueue)))
	mux.Handle("DELETE /api/v1/me/queue", a.requireAuth(http.HandlerFunc(a.handleRemoveFromQueue)))
	mux.Handle("GET /api/v1/me/collections", a.requireAuth(compressJSON(a.handleListCollections)))
	mux.Handle("POST /api/v1/me/collections", a.requireAuth(http.HandlerFunc(a.handleCreateCollection)))
	mux.Handle("GET /api/v1/me/collections/{id}", a.requireAuth(compressJSON(a.handleGetCollection)))
	mux.Handle("PATCH /api/v1/me/collections/{id}", a.requireAuth(http.HandlerFunc(a.handleUpdateCollection)))
	mux.Handle("DELETE /api/v1/me/collections/{id}", a.requireAuth(http.HandlerFunc(a.handleDeleteCollection)))
	mux.Handle("PUT /api/v1/me/collections/{id}/items", a.requireAuth(http.HandlerFunc(a.handleSetCollectionItems)))
	mux.Handle("POST /api/v1/me/collections/{id}/items", a.requireAuth(http.HandlerFunc(a.handleAddCollectionItem)))
	mux.Handle("DELETE /api/v1/me/collections/{id}/items", a.requireAuth(http.HandlerFunc(a.handleRemoveCollectionItem)))
	mux.Handle("PUT /api/v1/me/collections/{id}/shares", a.requireAuth(notKid(http.HandlerFunc(a.handleSetCollectionShares))))
	mux.Handle("GET /api/v1/me/share-targets", a.requireAuth(compressJSON(a.handleShareTargets)))

	// Phase 1b: your listening (capability user_stats): the caller's own stats,
	// listening per day and yearly goal.
	mux.Handle("GET /api/v1/me/stats", a.requireAuth(compressJSON(a.handleMyStats)))
	mux.Handle("GET /api/v1/me/listening", a.requireAuth(compressJSON(a.handleMyListening)))
	mux.Handle("GET /api/v1/me/goal", a.requireAuth(compressJSON(a.handleGetGoal)))
	mux.Handle("PUT /api/v1/me/goal", a.requireAuth(http.HandlerFunc(a.handlePutGoal)))
	mux.Handle("DELETE /api/v1/me/goal", a.requireAuth(http.HandlerFunc(a.handleDeleteGoal)))

	// Phase 1b: ratings, progress edits, my devices
	mux.Handle("GET /api/v1/libraries/{id}/rating", a.requireAuth(compressJSON(a.handleGetRating)))
	mux.Handle("PUT /api/v1/libraries/{id}/rating", a.requireAuth(http.HandlerFunc(a.handlePutRating)))
	mux.Handle("DELETE /api/v1/libraries/{id}/rating", a.requireAuth(http.HandlerFunc(a.handleDeleteRating)))
	mux.Handle("GET /api/v1/me/ratings", a.requireAuth(compressJSON(a.handleListRatings)))
	mux.Handle("PATCH /api/v1/libraries/{id}/progress", a.requireAuth(http.HandlerFunc(a.handleEditMyProgress)))
	// E-reader tokens (v2.8.0 B1, handlers_reader_tokens.go): a person's own,
	// for KOReader sync; a session only (denyAPIKey), a kid's too.
	mux.Handle("GET /api/v1/me/reader-tokens", a.requireAuth(http.HandlerFunc(a.handleListReaderTokens)))
	mux.Handle("POST /api/v1/me/reader-tokens", a.requireAuth(http.HandlerFunc(a.handleCreateReaderToken)))
	mux.Handle("DELETE /api/v1/me/reader-tokens/{id}", a.requireAuth(http.HandlerFunc(a.handleRevokeReaderToken)))
	// KOReader sync (handlers_kosync.go), outside /api/v1 where KOReader's
	// custom sync server points: an e-reader token only (requireReaderAuth), and
	// an e-reader token nowhere else.
	mux.Handle("GET "+kosyncPath+"/users/auth", a.requireReaderAuth(a.handleKosyncAuth))
	mux.HandleFunc("POST "+kosyncPath+"/users/create", a.handleKosyncRegister)
	mux.Handle("PUT "+kosyncPath+"/syncs/progress", a.requireReaderAuth(a.handleKosyncPush))
	mux.Handle("GET "+kosyncPath+"/syncs/progress/{document}", a.requireReaderAuth(a.handleKosyncPull))
	// The OPDS catalog (handlers_opds.go), outside /api/v1 where a reader
	// app's catalog points: an e-reader token as HTTP Basic only.
	a.mountOPDS(mux)
	mux.Handle("GET /api/v1/me/devices", a.requireAuth(compressJSON(a.handleListMyDevices)))
	mux.Handle("DELETE /api/v1/me/devices/{id}", a.requireAuth(http.HandlerFunc(a.handleRevokeMyDevice)))

	// Phase 4: annotations (bookmark labels, owner edits, the all-books lists;
	// GET /me/history above gained paging and books).
	mux.Handle("PATCH /api/v1/bookmarks/{id}", a.requireAuth(http.HandlerFunc(a.handleEditBookmark)))
	mux.Handle("PATCH /api/v1/notes/{id}", a.requireAuth(http.HandlerFunc(a.handleEditNote)))
	mux.Handle("GET /api/v1/me/bookmarks", a.requireAuth(compressJSON(a.handleListMyBookmarks)))
	mux.Handle("GET /api/v1/me/notes", a.requireAuth(compressJSON(a.handleListMyNotes)))

	// Phase 8: listening in the house (household) and casting (cast).
	// Upcoming releases (Track U1): never a kid's.
	mux.Handle("GET /api/v1/me/upcoming", a.requireAuth(notKid(compressJSON(a.handleMyUpcoming))))
	// Track U3: the calendar feed (upcoming_calendar) and the covers
	// (upcoming_covers). The feed takes ONLY a feed token (requireFeedAuth), and
	// no other route takes one.
	mux.Handle("GET /api/v1/me/upcoming/calendar", a.requireAuth(notKid(http.HandlerFunc(a.handleUpcomingCalendarStatus))))
	mux.Handle("POST /api/v1/me/upcoming/calendar", a.requireAuth(notKid(notDemo(http.HandlerFunc(a.handleMintUpcomingCalendar)))))
	mux.Handle("DELETE /api/v1/me/upcoming/calendar", a.requireAuth(notKid(http.HandlerFunc(a.handleDeleteUpcomingCalendar))))
	mux.Handle("GET /api/v1/me/upcoming/releases.ics", a.requireFeedAuth(notKid(http.HandlerFunc(a.handleUpcomingCalendarFeed))))
	mux.Handle("GET /api/v1/me/upcoming/cover", a.requireMediaAuth(notKid(http.HandlerFunc(a.handleUpcomingCover))))
	mux.Handle("GET /api/v1/me/household", a.requireAuth(compressJSON(a.handleGetHousehold)))
	mux.Handle("PUT /api/v1/me/household", a.requireAuth(notKid(http.HandlerFunc(a.handlePutHousehold))))
	mux.Handle("GET /api/v1/household/listening", a.requireAuth(compressJSON(a.handleHouseListening)))
	mux.Handle("POST /api/v1/cast/token", a.requireAuth(http.HandlerFunc(a.handleMintCastToken)))

	// Phase 8b-1: household members (household_members).
	mux.Handle("GET /api/v1/me/household/members", a.requireAuth(compressJSON(a.handleListMembers)))
	mux.Handle("POST /api/v1/me/household/members", a.requireAuth(http.HandlerFunc(a.handleCreateMember)))
	mux.Handle("PATCH /api/v1/me/household/members/{id}", a.requireAuth(http.HandlerFunc(a.handleUpdateMember)))
	mux.Handle("DELETE /api/v1/me/household/members/{id}", a.requireAuth(http.HandlerFunc(a.handleDeleteMember)))
	mux.Handle("POST /api/v1/me/household/members/{id}/session", a.requireAuth(http.HandlerFunc(a.handleMemberSession)))
	mux.Handle("POST /api/v1/me/household/members/{id}/pair", a.requireAuth(http.HandlerFunc(a.handleMemberPair)))
	mux.Handle("GET /api/v1/me/household/members/{id}/devices", a.requireAuth(compressJSON(a.handleMemberDevices)))
	mux.Handle("DELETE /api/v1/me/household/members/{id}/devices/{device_id}", a.requireAuth(http.HandlerFunc(a.handleRevokeMemberDevice)))
	// B3 (server#702): the owner's view of a member's e-reader tokens (kosync);
	// a credential read, so never compressed (as /me/reader-tokens).
	mux.Handle("GET /api/v1/me/household/members/{id}/reader-tokens", a.requireAuth(http.HandlerFunc(a.handleMemberReaderTokens)))
	mux.Handle("DELETE /api/v1/me/household/members/{id}/reader-tokens/{token_id}", a.requireAuth(http.HandlerFunc(a.handleRevokeMemberReaderToken)))

	// Admin.
	mux.Handle("GET /api/v1/admin/stats", a.requireAdmin(compressJSON(a.handleStats)))
	mux.Handle("GET /api/v1/admin/settings", a.requireAdmin(compressJSON(a.handleGetSettings)))
	mux.Handle("PATCH /api/v1/admin/settings", a.requireAdmin(http.HandlerFunc(a.handleUpdateSettings)))
	mux.Handle("POST /api/v1/admin/upcoming/check", a.requireAdmin(http.HandlerFunc(a.handleCheckUpcoming)))
	mux.Handle("GET /api/v1/admin/system", a.requireAdmin(compressJSON(a.handleSystem)))
	mux.Handle("GET /api/v1/admin/update", a.requireAdmin(compressJSON(a.handleUpdateStatus)))
	mux.Handle("POST /api/v1/admin/update/check", a.requireAdmin(http.HandlerFunc(a.handleUpdateCheck)))
	mux.Handle("GET /api/v1/admin/meta/mirror", a.requireAdmin(compressJSON(a.handleMetaMirror)))
	mux.Handle("POST /api/v1/admin/meta/mirror/check", a.requireAdmin(http.HandlerFunc(a.handleMetaMirrorCheck)))
	mux.Handle("GET /api/v1/admin/logs", a.requireAdmin(compressJSON(a.handleLogs)))
	mux.Handle("GET /api/v1/admin/audit", a.requireAdmin(compressJSON(a.handleAudit)))
	mux.Handle("GET /api/v1/admin/events", a.requireAdmin(compressJSON(a.handleServerEvents)))
	// The Overview's support card: whether it shows, and an admin's answer (server-wide).
	mux.Handle("GET /api/v1/admin/support", a.requireAdmin(compressJSON(a.handleSupport)))
	mux.Handle("POST /api/v1/admin/support", a.requireAdmin(http.HandlerFunc(a.handleSupportChoice)))
	// The console's "Set up your server" flow (handlers_admin_setup.go).
	mux.Handle("GET /api/v1/admin/setup", a.requireAdmin(compressJSON(a.handleGetSetup)))
	mux.Handle("PUT /api/v1/admin/setup", a.requireAdmin(http.HandlerFunc(a.handleUpdateSetup)))
	mux.Handle("POST /api/v1/admin/setup/preview", a.requireAdmin(http.HandlerFunc(a.handleSetupPreview)))

	// Backups: the database copied into the backups folder; a restore applies at the
	// next start. Downloads stream (see isStreamingPath).
	mux.Handle("GET /api/v1/admin/backups", a.requireAdmin(compressJSON(a.handleListBackups)))
	mux.Handle("POST /api/v1/admin/backups", a.requireAdmin(http.HandlerFunc(a.handleCreateBackup)))
	mux.Handle("GET /api/v1/admin/backups/{name}", a.requireAdmin(http.HandlerFunc(a.handleDownloadBackup)))
	mux.Handle("DELETE /api/v1/admin/backups/{name}", a.requireAdmin(http.HandlerFunc(a.handleDeleteBackup)))
	mux.Handle("POST /api/v1/admin/backups/{name}/restore", a.requireAdmin(http.HandlerFunc(a.handleRestoreBackup)))
	mux.Handle("DELETE /api/v1/admin/restore", a.requireAdmin(http.HandlerFunc(a.handleCancelRestore)))

	// Notification destinations.
	mux.Handle("GET /api/v1/admin/notifications", a.requireAdmin(compressJSON(a.handleListNotifyTargets)))
	mux.Handle("POST /api/v1/admin/notifications", a.requireAdmin(http.HandlerFunc(a.handleCreateNotifyTarget)))
	mux.Handle("PATCH /api/v1/admin/notifications/{id}", a.requireAdmin(http.HandlerFunc(a.handleUpdateNotifyTarget)))
	mux.Handle("DELETE /api/v1/admin/notifications/{id}", a.requireAdmin(http.HandlerFunc(a.handleDeleteNotifyTarget)))
	mux.Handle("POST /api/v1/admin/notifications/{id}/test", a.requireAdmin(http.HandlerFunc(a.handleTestNotifyTarget)))
	mux.Handle("GET /api/v1/admin/users", a.requireAdmin(compressJSON(a.handleListUsers)))
	mux.Handle("POST /api/v1/admin/users", a.requireAdmin(http.HandlerFunc(a.handleCreateUser)))
	mux.Handle("GET /api/v1/admin/users/{id}", a.requireAdmin(compressJSON(a.handleGetUserDetail)))
	mux.Handle("PATCH /api/v1/admin/users/{id}", a.requireAdmin(http.HandlerFunc(a.handleUpdateUser)))
	mux.Handle("DELETE /api/v1/admin/users/{id}", a.requireAdmin(http.HandlerFunc(a.handleDeleteUser)))
	mux.Handle("POST /api/v1/admin/users/{id}/authcode", a.requireAdmin(http.HandlerFunc(a.handleCreateAuthCode)))
	mux.Handle("DELETE /api/v1/admin/users/{id}/recovery", a.requireAdmin(http.HandlerFunc(a.handleAdminClearRecovery)))
	mux.Handle("POST /api/v1/admin/users/{id}/sign-out", a.requireAdmin(http.HandlerFunc(a.handleSignOutEverywhere)))
	mux.Handle("POST /api/v1/admin/users/{id}/end-keys", a.requireAdmin(http.HandlerFunc(a.handleEndKeys)))
	mux.Handle("DELETE /api/v1/admin/users/{id}/identities/{identity_id}", a.requireAdmin(http.HandlerFunc(a.handleUnlinkIdentity)))
	// Single sign-on: the provider's status and the sign-ins waiting for an admin.
	mux.Handle("GET /api/v1/admin/oidc/status", a.requireAdmin(compressJSON(a.handleOIDCStatus)))
	mux.Handle("GET /api/v1/admin/oidc/pending", a.requireAdmin(compressJSON(a.handleOIDCPending)))
	mux.Handle("POST /api/v1/admin/oidc/pending/{id}/link", a.requireAdmin(http.HandlerFunc(a.handleOIDCPendingLink)))
	mux.Handle("POST /api/v1/admin/oidc/pending/{id}/create", a.requireAdmin(http.HandlerFunc(a.handleOIDCPendingCreate)))
	mux.Handle("DELETE /api/v1/admin/oidc/pending/{id}", a.requireAdmin(http.HandlerFunc(a.handleOIDCPendingDismiss)))
	mux.Handle("GET /api/v1/admin/invites", a.requireAdmin(compressJSON(a.handleListInvites)))
	mux.Handle("POST /api/v1/admin/authcodes/{id}/rotate", a.requireAdmin(http.HandlerFunc(a.handleRotateAuthCode)))
	mux.Handle("DELETE /api/v1/admin/authcodes/{id}", a.requireAdmin(http.HandlerFunc(a.handleRevokeAuthCode)))
	mux.Handle("GET /api/v1/admin/libraries", a.requireAdmin(compressJSON(a.handleAdminListLibraries)))
	mux.Handle("GET /api/v1/admin/fs/dirs", a.requireAdmin(compressJSON(a.handleListDirs)))
	mux.Handle("POST /api/v1/admin/libraries", a.requireAdmin(http.HandlerFunc(a.handleCreateLibrary)))
	mux.Handle("PUT /api/v1/admin/libraries/order", a.requireAdmin(http.HandlerFunc(a.handleReorderLibraries)))
	mux.Handle("PATCH /api/v1/admin/libraries/{id}", a.requireAdmin(http.HandlerFunc(a.handleUpdateLibrary)))
	mux.Handle("DELETE /api/v1/admin/libraries/{id}", a.requireAdmin(http.HandlerFunc(a.handleDeleteLibrary)))
	mux.Handle("PUT /api/v1/admin/libraries/{id}/folder-override", a.requireAdmin(http.HandlerFunc(a.handleSetFolderOverride)))
	mux.Handle("DELETE /api/v1/admin/libraries/{id}/folder-override", a.requireAdmin(http.HandlerFunc(a.handleDeleteFolderOverride)))
	mux.Handle("GET /api/v1/admin/libraries/{id}/export", a.requireAdmin(compressJSON(a.handleExportLibrary)))
	mux.Handle("POST /api/v1/admin/libraries/{id}/scan", a.requireAdmin(http.HandlerFunc(a.handleScanLibrary)))
	mux.Handle("GET /api/v1/admin/libraries/{id}/scan", a.requireAdmin(compressJSON(a.handleScanStatus)))
	mux.Handle("POST /api/v1/admin/scan", a.requireAdmin(http.HandlerFunc(a.handleScanAll)))
	mux.Handle("POST /api/v1/admin/libraries/{id}/book/rescan", a.requireAdmin(http.HandlerFunc(a.handleRescanBook)))
	mux.Handle("GET /api/v1/admin/issues", a.requireAdmin(compressJSON(a.handleIssues)))
	mux.Handle("GET /api/v1/admin/issues/duplicates", a.requireAdmin(compressJSON(a.handleDuplicates)))
	mux.Handle("GET /api/v1/admin/issues/series-spellings", a.requireAdmin(compressJSON(a.handleSeriesSpellings)))
	mux.Handle("POST /api/v1/admin/issues/ignore", a.requireAdmin(http.HandlerFunc(a.handleIgnoreIssue)))
	mux.Handle("DELETE /api/v1/admin/issues/ignore", a.requireAdmin(http.HandlerFunc(a.handleUnignoreIssue)))
	mux.Handle("GET /api/v1/admin/jobs", a.requireAdmin(compressJSON(a.handleJobs)))
	mux.Handle("DELETE /api/v1/admin/jobs/{id}", a.requireAdmin(http.HandlerFunc(a.handleCancelJob)))
	mux.Handle("GET /api/v1/admin/scan-runs", a.requireAdmin(compressJSON(a.handleScanRuns)))
	mux.Handle("GET /api/v1/admin/scan-runs/{id}", a.requireAdmin(compressJSON(a.handleScanRun)))

	// Activity: listening sessions (derived from progress saves), devices (signed-in
	// tokens) and an admin's edits of someone's progress. Stats are GET
	// /admin/stats?range=.
	mux.Handle("GET /api/v1/admin/listening", a.requireAdmin(compressJSON(a.handleListeningDays)))
	mux.Handle("GET /api/v1/admin/sessions/live", a.requireAdmin(compressJSON(a.handleLiveSessions)))
	mux.Handle("GET /api/v1/admin/sessions", a.requireAdmin(compressJSON(a.handleListSessions)))
	mux.Handle("GET /api/v1/admin/devices", a.requireAdmin(compressJSON(a.handleListDevices)))
	mux.Handle("DELETE /api/v1/admin/devices/{id}", a.requireAdmin(http.HandlerFunc(a.handleRevokeDevice)))
	mux.Handle("GET /api/v1/admin/users/{id}/progress", a.requireAdmin(compressJSON(a.handleUserProgress)))
	mux.Handle("PATCH /api/v1/admin/libraries/{id}/progress", a.requireAdmin(http.HandlerFunc(a.handleEditProgress)))

	// Admin catalog: the console's Library and Book screens. Metadata edits are
	// path-keyed overrides in the database; no file on disk is ever modified.
	mux.Handle("GET /api/v1/admin/books", a.requireAdmin(compressJSON(a.handleAdminListBooks)))
	mux.Handle("GET /api/v1/admin/books/match-proposal", a.requireAdmin(compressJSON(a.handleMatchProposal)))
	mux.Handle("GET /api/v1/admin/books/facets", a.requireAdmin(compressJSON(a.handleAdminBookFacets)))
	mux.Handle("POST /api/v1/admin/books/bulk", a.requireAdmin(http.HandlerFunc(a.handleAdminBulkEdit)))
	mux.Handle("POST /api/v1/admin/books/merge", a.requireAdmin(http.HandlerFunc(a.handleAdminMergeSpellings)))
	mux.Handle("POST /api/v1/admin/books/merge/undo", a.requireAdmin(http.HandlerFunc(a.handleAdminUndoMerge)))
	mux.Handle("POST /api/v1/admin/covers", a.requireAdmin(http.HandlerFunc(a.handleAdminCovers)))
	mux.Handle("POST /api/v1/admin/meta/covers", a.requireAdmin(http.HandlerFunc(a.handleCommunityCovers)))
	mux.Handle("POST /api/v1/admin/books/works", a.requireAdmin(http.HandlerFunc(a.handleAdminBookWorks)))
	mux.Handle("GET /api/v1/admin/authors", a.requireAdmin(compressJSON(a.handleAdminPeople(catalog.PeopleAuthors, "authors"))))
	mux.Handle("GET /api/v1/admin/narrators", a.requireAdmin(compressJSON(a.handleAdminPeople(catalog.PeopleNarrators, "narrators"))))
	mux.Handle("GET /api/v1/admin/series", a.requireAdmin(compressJSON(a.handleAdminSeries)))
	mux.Handle("GET /api/v1/admin/libraries/{id}/book", a.requireAdmin(compressJSON(a.handleAdminBook)))
	mux.Handle("PATCH /api/v1/admin/libraries/{id}/book", a.requireAdmin(http.HandlerFunc(a.handleAdminEditBook)))
	mux.Handle("PUT /api/v1/admin/libraries/{id}/book/chapters", a.requireAdmin(http.HandlerFunc(a.handleAdminEditChapters)))
	mux.Handle("DELETE /api/v1/admin/libraries/{id}/book/chapters", a.requireAdmin(http.HandlerFunc(a.handleAdminRevertChapters)))
	mux.Handle("GET /api/v1/admin/libraries/{id}/book/match", a.requireAdmin(compressJSON(a.handleAdminMatch)))
	mux.Handle("POST /api/v1/admin/libraries/{id}/book/community-chapters", a.requireAdmin(http.HandlerFunc(a.handleCheckCommunityChapters)))
	// Bulk community matching: a background run over the unmatched books, reviewed
	// before it is applied (handlers_match_runs.go).
	mux.Handle("GET /api/v1/admin/match-runs", a.requireAdmin(compressJSON(a.handleListMatchRuns)))
	mux.Handle("POST /api/v1/admin/match-runs", a.requireAdmin(http.HandlerFunc(a.handleStartMatchRun)))
	mux.Handle("GET /api/v1/admin/match-runs/{id}", a.requireAdmin(compressJSON(a.handleGetMatchRun)))
	mux.Handle("GET /api/v1/admin/match-runs/{id}/items", a.requireAdmin(compressJSON(a.handleMatchRunItems)))
	mux.Handle("POST /api/v1/admin/match-runs/{id}/preview", a.requireAdmin(http.HandlerFunc(a.handlePreviewMatchRun)))
	mux.Handle("POST /api/v1/admin/match-runs/{id}/apply", a.requireAdmin(http.HandlerFunc(a.handleApplyMatchRun)))
	mux.Handle("POST /api/v1/admin/match-runs/{id}/cancel", a.requireAdmin(http.HandlerFunc(a.handleCancelMatchRun)))
	mux.Handle("DELETE /api/v1/admin/community-matches", a.requireAdmin(http.HandlerFunc(a.handleClearCommunityMatches)))
	// Listening imports from Audiobookshelf: fetched in the background, reviewed,
	// then applied (and undoable) as one transaction (handlers_import.go).
	mux.Handle("POST /api/v1/admin/imports/abs/users", a.requireAdmin(http.HandlerFunc(a.handleImportUsers)))
	mux.Handle("POST /api/v1/admin/imports/abs", a.requireAdmin(http.HandlerFunc(a.handleStartImport)))
	mux.Handle("GET /api/v1/admin/imports", a.requireAdmin(compressJSON(a.handleListImports)))
	mux.Handle("GET /api/v1/admin/imports/{id}", a.requireAdmin(compressJSON(a.handleGetImport)))
	mux.Handle("PATCH /api/v1/admin/imports/{id}", a.requireAdmin(http.HandlerFunc(a.handleUpdateImport)))
	mux.Handle("POST /api/v1/admin/imports/{id}/apply", a.requireAdmin(http.HandlerFunc(a.handleApplyImport)))
	mux.Handle("POST /api/v1/admin/imports/{id}/undo", a.requireAdmin(http.HandlerFunc(a.handleUndoImport)))
	mux.Handle("DELETE /api/v1/admin/imports/{id}", a.requireAdmin(http.HandlerFunc(a.handleDeleteImport)))
	mux.Handle("PUT /api/v1/admin/libraries/{id}/cover", a.requireAdmin(http.HandlerFunc(a.handleAdminSetCover)))
	mux.Handle("PUT /api/v1/admin/libraries/{id}/cover/community", a.requireAdmin(http.HandlerFunc(a.handleAdminSetCommunityCover)))
	mux.Handle("DELETE /api/v1/admin/libraries/{id}/cover", a.requireAdmin(http.HandlerFunc(a.handleAdminDeleteCover)))

	// The Bridge (handlers_bridge.go): the console's status, pairing and jobs.
	mux.Handle("GET /api/v1/admin/bridge", a.requireAdmin(compressJSON(a.handleAdminBridge)))
	mux.Handle("DELETE /api/v1/admin/bridge", a.requireAdmin(http.HandlerFunc(a.handleAdminBridgeUnpair)))
	mux.Handle("POST /api/v1/admin/bridge/pair", a.requireAdmin(http.HandlerFunc(a.handleAdminBridgePair)))
	mux.Handle("GET /api/v1/admin/bridge/jobs", a.requireAdmin(compressJSON(a.handleAdminBridgeJobs)))
	mux.Handle("POST /api/v1/admin/bridge/jobs", a.requireAdmin(http.HandlerFunc(a.handleAdminBridgeQueue)))
	mux.Handle("GET /api/v1/admin/bridge/jobs/{id}", a.requireAdmin(compressJSON(a.handleAdminBridgeJob)))
	mux.Handle("POST /api/v1/admin/bridge/jobs/{id}/cancel", a.requireAdmin(http.HandlerFunc(a.handleAdminBridgeCancel)))
	mux.Handle("GET /api/v1/admin/bridge/estimate", a.requireAdmin(compressJSON(a.handleAdminBridgeEstimate)))

	// Add from LibriVox (LibriVox L6, handlers_librivox.go): a LibriVox work
	// search and a work's recordings from the community metadata, and the
	// Bridge's librivox.fetch. Admin only, 404 metadata_off while it is off.
	mux.Handle("GET /api/v1/admin/librivox/search", a.requireAdmin(compressJSON(a.handleLibrivoxSearch)))
	mux.Handle("GET /api/v1/admin/librivox/work", a.requireAdmin(compressJSON(a.handleLibrivoxWork)))
	mux.Handle("POST /api/v1/admin/librivox/fetch", a.requireAdmin(http.HandlerFunc(a.handleLibrivoxFetch)))

	// The Bridge's own routes: a bridge token only, and a bridge token nowhere
	// else (requireBridge).
	mux.Handle("PUT /api/v1/bridge/status", a.requireBridge(a.handleBridgeStatus))
	mux.Handle("GET /api/v1/bridge/libraries/{id}/book", a.requireBridge(a.handleBridgeBook))
	// A HEAD claim is 405 before anything runs: Go's GET pattern would serve
	// it, leasing a job whose body is never sent (server#179).
	mux.HandleFunc("HEAD "+bridgeClaimPath, headNotAllowed)
	mux.Handle("GET "+bridgeClaimPath, a.requireBridge(a.handleBridgeClaim))
	mux.Handle("PATCH /api/v1/bridge/jobs/{id}", a.requireBridge(a.handleBridgeUpdate))
	mux.Handle("POST /api/v1/bridge/rescan", a.requireBridge(a.handleBridgeRescan))
	// The books whose transcripts the Bridge holds (Phase 3d, the read-along
	// estimate's hint; handlers_bridge_transcripts.go).
	mux.Handle("PUT /api/v1/bridge/transcripts", a.requireBridge(a.handleBridgeTranscripts))
	// Audible (Bridge Phase 4a, handlers_audible.go): the accounts the Bridge
	// signed in to, their titles, who an account may be mapped to, a library's
	// books for the matching and an ASIN backfill. Not behind the module's
	// toggle (as podcasts' Bridge routes): the Bridge's own setup page signs in
	// whether or not the console has turned the module on.
	mux.Handle("GET /api/v1/bridge/users", a.requireBridge(a.handleBridgeUsers))
	mux.Handle("PUT /api/v1/bridge/audible/accounts/{account}", a.requireBridge(a.handleBridgeAudibleAccount))
	mux.Handle("DELETE /api/v1/bridge/audible/accounts/{account}", a.requireBridge(a.handleBridgeAudibleAccountDelete))
	mux.Handle("PUT /api/v1/bridge/audible/accounts/{account}/titles", a.requireBridge(a.handleBridgeAudibleTitles))
	mux.Handle("GET /api/v1/bridge/audible/accounts/{account}/titles", a.requireBridge(a.handleBridgeAudibleTitleDecisions))
	mux.Handle("GET /api/v1/bridge/libraries/{id}/books", a.requireBridge(a.handleBridgeBooks))
	mux.Handle("PUT /api/v1/bridge/libraries/{id}/enrichment", a.requireBridge(a.handleBridgeEnrichment))
	// Position sync (Phase 4c, handlers_audible_sync.go): an account's places
	// on Audible for its person, and the person's places to push back. Acting
	// for a person, both answer 403 sync_off while the module or the account's
	// sync is off.
	mux.Handle("POST /api/v1/bridge/audible/accounts/{account}/listening", a.requireBridge(a.handleBridgeAudibleListening))
	mux.Handle("GET /api/v1/bridge/progress", a.requireBridge(a.handleBridgeProgress))
	// The console's Audible routes: admin, 404 module_off while the module is off.
	ar := moduleRoutes{a: a, mux: mux, id: bridge.ModuleAudible}
	ar.Admin("GET /api/v1/admin/audible/titles", compressJSON(a.handleAdminAudibleTitles))
	ar.Admin("POST /api/v1/admin/audible/accounts/{account}/poll", http.HandlerFunc(a.handleAdminAudiblePoll))
	// Backups (Phase 4b): "Back up", "Back up everything", "Not this book" and a
	// destination, the account's policy and template.
	ar.Admin("PATCH /api/v1/admin/audible/accounts/{account}", http.HandlerFunc(a.handleAdminAudibleAccount))
	ar.Admin("POST /api/v1/admin/audible/accounts/{account}/backup-all", http.HandlerFunc(a.handleAdminAudibleBackupAll))
	ar.Admin("PATCH /api/v1/admin/audible/titles/{account}/{asin}", http.HandlerFunc(a.handleAdminAudibleTitle))
	ar.Admin("POST /api/v1/admin/audible/titles/{account}/{asin}/backup", http.HandlerFunc(a.handleAdminAudibleBackup))
	// Listing and removing accounts are not behind the toggle: an account the
	// Bridge can no longer remove (unpaired, re-paired, a failed DELETE) must be
	// cleanable after the module is turned off (Settings > Modules lists them).
	mux.Handle("GET /api/v1/admin/audible/accounts", a.requireAdmin(compressJSON(a.handleAdminAudibleAccounts)))
	mux.Handle("DELETE /api/v1/admin/audible/accounts/{account}", a.requireAdmin(http.HandlerFunc(a.handleAdminAudibleAccountDelete)))

	// Managed modules (modules.go): Settings > Modules' list, and each module's
	// own routes, always mounted and answering 404 module_off while it is off.
	mux.Handle("GET /api/v1/admin/modules", a.requireAdmin(compressJSON(a.handleAdminModules)))
	a.mountModules(mux)

	// Filesystem-based shares: named sets of path rules, granted to users.
	mux.Handle("GET /api/v1/admin/shares", a.requireAdmin(compressJSON(a.handleListShares)))
	mux.Handle("POST /api/v1/admin/shares", a.requireAdmin(http.HandlerFunc(a.handleCreateShare)))
	mux.Handle("GET /api/v1/admin/shares/{id}", a.requireAdmin(compressJSON(a.handleGetShare)))
	mux.Handle("PATCH /api/v1/admin/shares/{id}", a.requireAdmin(http.HandlerFunc(a.handleUpdateShare)))
	mux.Handle("DELETE /api/v1/admin/shares/{id}", a.requireAdmin(http.HandlerFunc(a.handleDeleteShare)))
	mux.Handle("POST /api/v1/admin/shares/{id}/paths", a.requireAdmin(http.HandlerFunc(a.handleAddSharePath)))
	mux.Handle("DELETE /api/v1/admin/shares/{id}/paths", a.requireAdmin(http.HandlerFunc(a.handleRemoveSharePath)))
	mux.Handle("POST /api/v1/admin/share-access", a.requireAdmin(http.HandlerFunc(a.handleGrantShare)))
	mux.Handle("DELETE /api/v1/admin/share-access", a.requireAdmin(http.HandlerFunc(a.handleRevokeShare)))
	mux.Handle("POST /api/v1/admin/library-access", a.requireAdmin(http.HandlerFunc(a.handleGrantWholeLibrary)))

	// Any other /api/v1/ path answers in the API's JSON envelope (apiNoRoute),
	// not the plain-text 404 of the web package's catch-all.
	noRoute := apiNoRoute(mux)
	for _, m := range apiMethods {
		mux.Handle(m+" "+apiNoRoutePattern, noRoute)
	}

	// Baked-in web UI: the public connect page and the admin console. API routes
	// above are more specific, so ServeMux still prefers them over the "/"
	// catch-all the web package registers.
	if err := web.Register(mux, a.config().WebDir); err != nil {
		a.log.Error("failed to register web UI", "err", err)
	}

	// In demo mode, send the exact site root to the web player's demo screen so a
	// visitor to demo.audiosilo.app lands straight on the instant-demo flow - no
	// reverse-proxy rewrite required. `/{$}` matches only "/" and outranks the web
	// package's "/" catch-all, leaving /connect, /admin and the rest untouched.
	if a.config().Demo.Enabled && a.playerSource != "" {
		mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, webDemoPath, http.StatusFound)
		})
	}

	return a.middleware(mux)
}

func (a *API) middleware(mux *http.ServeMux) http.Handler {
	// Global middleware (outermost first): security headers, CORS, real-IP,
	// rate limiting by route class, the ?path= length cap (capPathQuery), then
	// a per-request timeout. timeout is innermost so it
	// bounds only the handler/DB work (not the rate-limit/CORS layers) and so a
	// stuck DB connection fails fast with 503 instead of hanging forever.
	h := a.timeout(mux)
	h = a.capPathQuery(h)
	h = a.rateLimit(mux, h)
	h = a.realIP(h)
	h = a.cors(h)
	h = a.secureHeaders(h)
	return h
}
