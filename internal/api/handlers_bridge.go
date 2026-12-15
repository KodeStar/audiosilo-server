package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"strconv"
	"syscall"
	"time"

	"github.com/kodestar/audiosilo-server/internal/auth"
	"github.com/kodestar/audiosilo-server/internal/bridge"
	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/library"
	"github.com/kodestar/audiosilo-server/internal/metadata"
	"github.com/kodestar/audiosilo-server/internal/names"
	"github.com/kodestar/audiosilo-server/internal/notify"
	"github.com/kodestar/audiosilo-server/internal/podcast"
)

// The Bridge (BRIDGE-PLAN.md Phase 0): the optional companion that writes to the
// libraries and runs jobs. The server never connects to it. An admin makes a
// pairing code (POST /admin/bridge/pair), the Bridge trades it for a bridge
// token (POST /bridge/pair) and from then on calls in: a heartbeat (PUT
// /bridge/status), a long-poll claim (GET /bridge/jobs/next), progress (PATCH
// /bridge/jobs/{id}), a book's files for its mapping check (GET
// /bridge/libraries/{id}/book) and a targeted rescan (POST /bridge/rescan). The
// bridge token works on those routes only (requireBridge); admins queue and
// cancel jobs from the console (/admin/bridge/*).

// SetBridge gives the API the Bridge's status and job queue, has admins told
// about each job that finishes, fails or needs attention, whatever moved it
// (the Bridge's update, a lease that ran out), and holds the queued jobs of a
// managed module while it is off (bridge.Service.ModuleOn). Call before
// Handler(); the launcher always does.
func (a *API) SetBridge(b *bridge.Service) {
	a.bridge = b
	a.cat.SetPodcastChanged(b.NotifyPodcast)
	b.RecordPodcastOutage = a.cat.RecordPodcastOutage
	a.prefetch = &podcast.Prefetcher{Catalog: a.cat, Bridge: b, Context: a.baseCtx}
	a.podcastDemand = &podcast.Demand{Catalog: a.cat, Bridge: b}
	if err := b.ExpirePrivateRequests(context.Background()); err != nil {
		a.log.Warn("expire private podcast requests failed", "err", err)
	}
	b.OnTransition = func(ctx context.Context, job bridge.Job, _ string) { a.notifyBridgeJob(ctx, &job) }
	b.ClaimAudibleSync = a.audibleSyncClaim
	b.Log = a.log
	b.OnEnded = func(ctx context.Context, job bridge.Job) {
		if bridge.IsPodcast(job.Kind) {
			if err := a.cat.FoldPodcastJob(ctx, job); err != nil {
				a.log.Warn("fold podcast outcome failed", "job", job.ID, "err", err)
			}
		}
		if job.Kind == bridge.KindAudibleImport {
			// A done backup becomes its title's match, or the title records why not.
			if err := a.cat.FoldAudibleImport(ctx, job); err != nil {
				if reason := catalog.AudibleFoldRefusal(err); reason != "" {
					a.log.Warn("audible: a backup could not become its title's match", "job", job.ID, "reason", reason, "err", err)
				} else {
					a.log.Warn("audible: recording a backup failed", "job", job.ID, "err", err)
				}
			}
		}
		if job.Kind == bridge.KindLibrivoxFetch {
			// A done LibriVox fetch's book is recorded as its recording.
			if err := a.cat.FoldLibrivoxFetch(ctx, job); err != nil {
				a.log.Warn("librivox: recording a fetched book failed", "job", job.ID, "err", err)
			} else if job.State == bridge.StateDone {
				// The fold committed the refresh with the accepted recording.
				a.autoMatch.QueueRefresh()
			}
		}
		if job.Kind == bridge.KindAudibleSync || job.Kind == bridge.KindAudiblePoll {
			// The account's last sync, or Audible refusing it (a sync or a poll).
			if err := a.cat.FoldAudibleSync(ctx, job); err != nil {
				a.log.Warn("audible: recording a sync or poll failed", "job", job.ID, "kind", job.Kind, "err", err)
			}
		}
		if (job.Kind == bridge.KindSidecars || job.Kind == bridge.KindDetectChapters) && job.State == bridge.StateDone {
			a.chainNarrationReadalong(ctx, job)
		}
	}
	b.ModuleOn = a.moduleOn
}

// narrationReadalong reports whether a readalong.align job on book (in lib)
// makes its read-along from the narration (Bridge Phase 3d): the book has no
// real ebook (none, or one made from the narration), its books library's switch
// is on, and the Bridge (h, its last heartbeat) runs readalong.align from the
// narration (bridge.Status.NarrationReadalong). Never for a caller that doesn't
// see narration EPUBs (ctx, catalog.NarrationEbooksVisible: an older player):
// its book reads as one with no ebook even when it holds one made from the
// narration (and its read-along), so it would be offered, or would queue, a
// read-along the book already has.
func narrationReadalong(ctx context.Context, lib *catalog.Library, book *catalog.Book, h *bridge.Heartbeat) bool {
	return catalog.NarrationEbooksVisible(ctx) && (book.Ebook == nil || book.Ebook.Narration()) &&
		lib.Kind == catalog.KindBooks && lib.ReadalongFromNarration && h != nil && h.NarrationReadalong()
}

// chainNarrationReadalong queues a readalong.align job for the book of job, a
// generate or detect job that ended done, when its read-along is made from the
// narration (narrationReadalong; BRIDGE-PLAN.md Phase 3d decision 2: generate
// and detect write it at their end): its own job, so it has its own estimate,
// cancel, failure and notice, and the Bridge reuses the run's transcript. One
// already open is the job (Enqueue's dedupe). Queued for whoever asked for job.
// A generate run that read an ebook (its result's source "ebook": one sits
// beside the audio that the index hasn't recorded yet) chains nothing: the book
// has a real ebook, and there is no transcript to reuse. A failure is logged:
// the admin can still Make read-along.
func (a *API) chainNarrationReadalong(ctx context.Context, job bridge.Job) {
	if job.LibraryID == nil || job.Path == nil || readEbook(job) {
		return
	}
	failed := func(step string, err error) {
		a.log.Warn("chain the read-along from the narration failed", "job", job.ID, "step", step, "err", err)
	}
	lib, err := a.cat.GetLibrary(ctx, *job.LibraryID)
	if err != nil {
		if !errors.Is(err, catalog.ErrNotFound) {
			failed("library", err)
		}
		return // gone: nothing to chain
	}
	if lib.Kind != catalog.KindBooks || !lib.ReadalongFromNarration {
		return // a podcasts library, or switched off: nothing to chain
	}
	h, err := a.bridge.LastHeartbeat(ctx)
	if err != nil {
		failed("bridge", err)
		return
	}
	if h == nil || !h.NarrationReadalong() {
		return // a Bridge that can't make it: no book to look up
	}
	book, err := a.cat.GetBookByPath(ctx, lib.ID, *job.Path)
	if err != nil {
		if !errors.Is(err, catalog.ErrNotFound) {
			failed("book", err)
		}
		return // gone or moved since the job (the console offers Make read-along)
	}
	if !narrationReadalong(ctx, lib, book, h) {
		return // it has a real ebook
	}
	nj := bridge.NewJob{Kind: bridge.KindReadalong, LibraryID: &lib.ID, Path: &book.RelPath, Params: json.RawMessage(`{}`)}
	if job.RequestedBy != nil {
		nj.RequestedBy = job.RequestedBy.ID
	}
	if _, _, err := a.bridge.Enqueue(ctx, nj); err != nil {
		a.log.Warn("queue the read-along from the narration failed", "job", job.ID, "library", lib.ID, "path", book.RelPath, "err", err)
	}
}

// readEbook reports whether job, a done sidecars.generate job, read an ebook
// rather than the audio (its result's source, bridge.SourceEbook).
func readEbook(job bridge.Job) bool {
	if job.Kind != bridge.KindSidecars {
		return false
	}
	var r struct {
		Source string `json:"source"`
	}
	return json.Unmarshal(job.Result, &r) == nil && r.Source == bridge.SourceEbook
}

// bridgeKinds: the Bridge's own routes take a bridge token and nothing else, and
// no other route lists that kind, so a bridge token is refused everywhere else.
var bridgeKinds = []string{auth.KindBridge}

// bridgeRate and bridgeBurst are a paired Bridge's budget, per token. The
// busiest second of a 1,000-show podcast backlog held 199 of its 46,209 Bridge
// requests. The rate is ten times that, and the burst ten more seconds of it.
// A larger backlog lasts longer but runs no faster, so the pace sets the
// budget, not the number of shows. Both stay far under the default per-device
// token tier (rate_limit.token), so a stolen Bridge token still meets a cap
// until an unpair revokes it. Only an authenticated token gets a bucket, and a
// pairing leaves one live, so the buckets stay few.
const (
	bridgeRate  = 2_000
	bridgeBurst = 20_000
)

// bridgeHandler marks a route that requireBridge limits. The public pairing
// exchange goes through the ordinary address and redemption limits.
type bridgeHandler struct{ http.Handler }

// requireBridge spends a paired request from its token ID's bucket. A missing
// or refused bearer, or one a database fault left unchecked, spends from the
// address bucket: rateLimit spent nothing for it, so an unchecked one (a
// retryable 503, the snapshot's read failing on a cancelled request too) would
// otherwise be free. When that bucket is empty, only a candidate for the paired
// token gets a credential lookup, so a Bridge behind a busy address can still
// work.
func (a *API) requireBridge(next http.HandlerFunc) http.Handler {
	return bridgeHandler{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, failure, err := a.authenticate(r, false, bridgeKinds)
		if failure == "" {
			// Unlike spendCredential, a refusal here leaves the address alone:
			// players behind the Bridge's address don't pay for its pace.
			key := strconv.FormatInt(credentialFrom(ctx).ID, 10)
			if !a.bridgeLimiter.Allow(key) {
				rateLimited(w, a.bridgeLimiter.Wait(key))
				return
			}
			next(w, r.WithContext(ctx))
			return
		}
		if ip := clientIP(r); !a.ipLimiter.Allow(ip) {
			rateLimited(w, a.ipLimiter.Wait(ip))
			return
		}
		a.refuseToken(w, r, failure, err)
	})}
}

// bridgeInfo is the bridge block of GET /server, present only while the Bridge
// is online (its heartbeat under bridge.OnlineWindow old).
type bridgeInfo struct {
	Version  string   `json:"version"`
	Features []string `json:"features"`
}

// bridgeOnline returns the bridge block for GET /server, or nil when no Bridge is
// online (or its status can't be read, which is logged, or the API was built
// without SetBridge: GET /server is every client's first call and must answer).
func (a *API) bridgeOnline(ctx context.Context) *bridgeInfo {
	if a.bridge == nil {
		return nil
	}
	h, err := a.bridge.Online(ctx)
	if err != nil {
		a.log.Warn("bridge status read failed", "err", err)
		return nil
	}
	if h == nil {
		return nil
	}
	return &bridgeInfo{Version: h.Version, Features: h.Features()}
}

// handleBridgeExchange serves POST /bridge/pair {code}: trade a pairing code for
// the bridge token (201 {token, server_id, server_name}). Public, and limited
// like redeeming an auth code; a wrong or expired code is 401.
func (a *API) handleBridgeExchange(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if !allowAttempt(w, a.redeemLimiter, ip) {
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := decodeJSON(r, &req, 4<<10); err != nil || req.Code == "" {
		writeError(w, http.StatusBadRequest, "code is required")
		return
	}
	token, err := a.auth.ExchangeBridgeCode(r.Context(), req.Code)
	if errors.Is(err, auth.ErrInvalidCode) {
		a.redeemLimiter.Fail(ip)
		writeError(w, http.StatusUnauthorized, "invalid or expired pairing code")
		return
	}
	if err != nil {
		a.log.Warn("bridge pairing failed", "err", err)
		writeError(w, http.StatusInternalServerError, "could not pair the bridge")
		return
	}
	a.redeemLimiter.Reset(ip)
	a.bridge.Forget()
	// No admin made this request: the pairing is recorded as the server's own
	// (the audit log keeps no addresses).
	a.auditSystem(r, "bridge.paired", "", nil)
	writeJSON(w, http.StatusCreated, map[string]string{
		"token": token, "server_id": a.config().ServerID, "server_name": a.config().DisplayName(),
	})
}

// bridgeLibrary is a server library as the Bridge maps it.
type bridgeLibrary struct {
	Kind string `json:"kind"`
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Root string `json:"root"`
}

// libraryFor loads library id for a Bridge route, answering 404 (or the catalog
// error) itself when it can't.
func (a *API) libraryFor(w http.ResponseWriter, r *http.Request, id int64, op string) (*catalog.Library, bool) {
	lib, err := a.cat.GetLibrary(r.Context(), id)
	if errors.Is(err, catalog.ErrNotFound) {
		writeError(w, http.StatusNotFound, "library not found")
		return nil, false
	}
	if err != nil {
		a.writeCatalogError(w, err, op, "could not load the library")
		return nil, false
	}
	return lib, true
}

// adminBridgeBook resolves the book a Bridge admin route names: the library (404
// for an unknown one) and the indexed book at path in it (404 book_not_found,
// which the console words). It answers the error itself and reports whether
// there was none.
func (a *API) adminBridgeBook(w http.ResponseWriter, r *http.Request, libraryID int64, path, op string) (*catalog.Library, *catalog.Book, bool) {
	lib, ok := a.libraryFor(w, r, libraryID, op)
	if !ok {
		return nil, nil, false
	}
	if lib.Kind == catalog.KindPodcasts {
		writeErrorCode(w, 409, "not_book_library", "This action needs a books library.")
		return nil, nil, false
	}
	book, err := a.cat.GetBookByPath(r.Context(), lib.ID, path)
	if err != nil {
		a.writeBookError(w, err, op, "could not load the book")
		return nil, nil, false
	}
	return lib, book, true
}

// handleBridgeStatus serves PUT /bridge/status: the Bridge's heartbeat (its
// version, the job kinds it runs, its library mappings, workers and LAN page,
// its estimates and, since Phase 2b, its setup checklist). It answers with the
// server's libraries, so the Bridge maps any it hasn't yet, and accepts: the
// optional top-level blocks this server reads (bridge.HeartbeatAccepts), which
// the Bridge sends only after a reply lists them, since an older server refuses
// a heartbeat with a field it doesn't know. A heartbeat refused for its size (a
// body over bridge.MaxStatusBytes, a list over its bound) is 400 too_large, so
// the Bridge tells it apart from a block this server can't read (a plain 400).
func (a *API) handleBridgeStatus(w http.ResponseWriter, r *http.Request) {
	var st bridge.Status
	if !decodeBody(w, r, &st, bridge.MaxStatusBytes) {
		return
	}
	if err := st.Validate(); err != nil {
		if errors.Is(err, bridge.ErrTooLarge) {
			writeErrorCode(w, http.StatusBadRequest, codeTooLarge, err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// The libraries are read before the save: only the mappings of libraries
	// the server has, and the setup items' ids of them, are stored
	// (Status.KeepLibraries). A list that can't be read still saves the beat,
	// as sent (Validate bounded it), so a passing catalog fault never shows a
	// healthy Bridge offline; the reply then answers the fault.
	libs, listErr := a.cat.ListLibraries(r.Context())
	if listErr == nil {
		known := make(map[int64]bool, len(libs))
		for _, l := range libs {
			known[l.ID] = true
		}
		st.KeepLibraries(func(id int64) bool { return known[id] })
	}
	if err := a.bridge.SaveHeartbeat(r.Context(), credentialFrom(r.Context()).ID, st); err != nil {
		if errors.Is(err, bridge.ErrNotPaired) {
			writeError(w, http.StatusUnauthorized, "invalid or expired token")
			return
		}
		// The database, as for a token the server couldn't check (requireBridge):
		// 503, a passing fault the Bridge's next heartbeat tries again.
		a.log.Warn("bridge heartbeat failed", "err", err)
		writeError(w, http.StatusServiceUnavailable, "could not save the status, try again")
		return
	}
	if listErr != nil {
		a.writeCatalogError(w, listErr, "bridge heartbeat failed", "could not list libraries")
		return
	}
	out := make([]bridgeLibrary, 0, len(libs))
	for _, l := range libs {
		out = append(out, bridgeLibrary{Kind: l.Kind, ID: l.ID, Name: l.Name, Root: l.Root})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"server_time": time.Now().UTC().Format(time.RFC3339),
		"libraries":   out,
		"accepts":     bridge.HeartbeatAccepts(),
	})
}

// bridgeFile is one of a book's files as the server indexed it, with the size
// and modification time the server sees now, for the Bridge's mapping check,
// and its indexed length in seconds (ffprobe's; a single-file book's is the
// book's), which a read-along map's whole-book times are built from (Phase 3c;
// an older Bridge ignores it).
type bridgeFile struct {
	Path     string  `json:"path"`
	Size     int64   `json:"size"`
	ModTime  int64   `json:"mod_time"`
	Duration float64 `json:"duration"`
}

// handleBridgeBook serves GET /bridge/libraries/{id}/book?path=: one indexed
// book's files with their sizes and modification times (Unix seconds, read now),
// for the Bridge's mapping check and its jobs. Without a path it answers the
// library's first indexed book, the mapping check's sample. Only an indexed book
// answers (never an on-demand index); 404 code no_book when there is none.
func (a *API) handleBridgeBook(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, "id", "invalid library id")
	if !ok {
		return
	}
	raw := r.URL.Query().Get("path")
	if pathTooLong(w, raw) {
		return
	}
	lib, ok := a.libraryFor(w, r, id, "bridge book failed")
	if !ok {
		return
	}
	var (
		book  *catalog.Book
		files []bridgeFile
		err   error
	)
	p := catalog.CleanRelPath(raw)
	if p != "" {
		if book, err = a.cat.GetBookByPath(r.Context(), lib.ID, p); err == nil {
			files, _ = a.statBookFiles(r.Context(), lib, book, a.flightWaitEnd(r.Context()))
		}
	} else {
		book, files, err = a.sampleBook(r.Context(), lib)
	}
	if errors.Is(err, catalog.ErrNotFound) {
		writeErrorCode(w, http.StatusNotFound, "no_book", "no indexed book there")
		return
	}
	if err != nil {
		a.writeCatalogError(w, err, "bridge book failed", "could not load the book")
		return
	}
	out := map[string]any{"library_id": lib.ID, "path": book.RelPath, "files": files}
	if p != "" {
		// What a job about the book reads (a path was asked for: never the
		// mapping check's sample).
		facts, err := a.bridgeBookFacts(r.Context(), lib, book)
		if err != nil {
			a.writeCatalogError(w, err, "bridge book failed", "could not load the book")
			return
		}
		out["book"] = facts
	}
	writeJSON(w, http.StatusOK, out)
}

// bridgeBook is a book's facts for a Bridge job (GET /bridge/libraries/{id}/book
// with a path): the effective values, its credits split as the server reads
// them (names.Split), its series position as stored ("" for none), its
// community work id when known (bridgeBookFacts; "" otherwise), its ebook, its
// library's read-along from the narration switch and its chapters.
type bridgeBook struct {
	Title       string   `json:"title"`
	Authors     []string `json:"authors"`
	Narrators   []string `json:"narrators"`
	Series      string   `json:"series"`
	SeriesIndex string   `json:"series_index"`
	ASIN        string   `json:"asin"`
	ISBN        string   `json:"isbn"`
	Duration    float64  `json:"duration"`
	WorkID      string   `json:"work_id"`
	// Ebook is the book's ebook as the server indexed it (Book.ebook: the
	// reader's, the one a readalong.align job aligns), omitted when it has
	// none (Phase 3c; an older Bridge ignores it). One made from the narration
	// carries source "transcript" (Phase 3d).
	Ebook *catalog.Ebook `json:"ebook,omitempty"`
	// ReadalongFromNarration is the book's library's switch now (Phase 3d: a
	// readalong.align job on a book with no real ebook builds one from the
	// narration only while it is on; read at the job's start and end, so a
	// change after queueing counts). Always false for a podcasts library.
	ReadalongFromNarration bool `json:"readalong_from_narration"`
	// Chapters are the book's chapters as /item sends them, each with its
	// title and its start in whole-book seconds (metadata.Chapter.BookOffset):
	// a narration EPUB's sections (Phase 3d; an older Bridge ignores them).
	Chapters []bridgeChapter `json:"chapters"`
}

// bridgeChapter is one of bridgeBook's chapters.
type bridgeChapter struct {
	Title string  `json:"title"`
	Start float64 `json:"start"`
}

// bridgeBookFacts is book's bridgeBook. The work id is the one /meta and the
// estimate ask about (meta.Service.CachedWork over coverageBooks): its
// recorded match (so a book matched in the console with no ASIN or ISBN has
// one, server#375), else the newer of its identifiers' cached answer and the
// upcoming job's resolution of them. Never an upstream call: the Bridge asks
// this for every job, and a book nobody has looked up yet simply has none. A
// failure to read the match is the error, so the Bridge asks again rather than
// take "no work" for an answer.
func (a *API) bridgeBookFacts(ctx context.Context, lib *catalog.Library, book *catalog.Book) (bridgeBook, error) {
	out := bridgeBook{
		Title: book.Title, Authors: orEmpty(names.Split(book.Author)), Narrators: orEmpty(names.Split(book.Narrator)),
		Series: book.Series, SeriesIndex: catalog.FormatSeriesRange(book.SeriesIndex, book.SeriesIndexEnd),
		ASIN: book.ASIN, ISBN: book.ISBN, Duration: book.Duration, Ebook: book.Ebook,
		ReadalongFromNarration: lib.Kind == catalog.KindBooks && lib.ReadalongFromNarration,
		Chapters:               make([]bridgeChapter, len(book.Chapters)),
	}
	for i, ch := range book.Chapters {
		out.Chapters[i] = bridgeChapter{Title: ch.Title, Start: ch.BookOffset}
	}
	if !a.metadataOn() {
		return out, nil
	}
	ids, err := a.coverageBooks(ctx, []*catalog.Book{book})
	if err != nil {
		return bridgeBook{}, err
	}
	out.WorkID = a.meta.CachedWork(ctx, ids[0])
	return out, nil
}

// orEmpty is ss, or an empty list for none (the wire's lists are never null).
func orEmpty(ss []string) []string {
	if ss == nil {
		return []string{}
	}
	return ss
}

// bridgeStatLook is statBookFiles' stat of a file, through the library's root
// (metadata.StatBelowBounded: a name along the path swapped for a link out of
// it after the join is never followed): a test injects a share's errors
// through it.
var bridgeStatLook = metadata.StatBelowBounded

// filesState is what statBookFiles learned of a book's files on the server's
// disk.
type filesState int

const (
	// filesWhole: every file answered its stat.
	filesWhole filesState = iota
	// filesUnknown: a file's stat was given up on, failed as a share does
	// that a retry may get past (metadata.TransientFault) or for good (a
	// permission): whether it is there can't be told now, so none is
	// reported gone.
	filesUnknown
	// filesGone: a file is not there (ENOENT, or ENOTDIR: a folder above it
	// replaced), and none was unknown.
	filesGone
)

// statBookFiles is a book's files with the size and modification time the
// server sees now (the indexed size, and no modification time, when a file
// can't be read: the wire's shape whatever the disk does), and what it
// learned of them. Only a file not there (ENOENT, ENOTDIR) is gone: a share
// that stopped answering, or one that fails a stat as a share does (EIO,
// ESTALE, a permission), says nothing about whether the file is there
// (filesUnknown), so a hiccup never tells the Bridge a book went missing. The
// looks are metadata.Bounded calls; once one is given up on, or fails as a
// share that may come back does, the rest keep their indexed values unlooked
// at (each would wait out its time on the same share). Each look is given
// a.fileWait, and all of them end together at deadline (the request's wait
// cap, a.flightWaitEnd: the mapping check's sample shares one), as an asked
// book's looks do (library's resolveAsked): a share that stopped answering
// costs one look's time, one that answers every look just inside its time
// never holds the request past the cap, and a long book on a slow share that
// answers is read whole, never cut off at one look's time with its last
// files unread.
func (a *API) statBookFiles(ctx context.Context, lib *catalog.Library, book *catalog.Book, deadline time.Time) ([]bridgeFile, filesState) {
	indexed := book.Files
	if len(indexed) == 0 {
		// A single-file book (a loose file at the root, a folder of one book per
		// file) has no book_files rows: the book is its own file.
		indexed = []catalog.BookFile{{RelPath: book.RelPath, Size: book.Size, Duration: book.Duration}}
	}
	files := make([]bridgeFile, 0, len(indexed))
	state, stopped := filesWhole, false
	for _, f := range indexed {
		bf := bridgeFile{Path: f.RelPath, Size: f.Size, Duration: f.Duration}
		if !stopped { // once the share stopped answering: the indexed values
			wait := func() time.Duration { return min(a.fileWait, metadata.WaitLeft(deadline)) }
			abs, err := library.SafeJoinBounded(ctx, lib.Root, f.RelPath, wait())
			var info fs.FileInfo
			if err == nil {
				info, err = bridgeStatLook(ctx, lib.Root, abs, wait())
			}
			switch {
			case err == nil:
				bf.Size, bf.ModTime = info.Size(), info.ModTime().Unix()
			case metadata.NotExist(err) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, library.ErrOutsideRoot):
				if state == filesWhole {
					state = filesGone
				}
			default:
				state = filesUnknown
				stopped = metadata.Unanswered(ctx, err) || metadata.TransientFault(err)
			}
		}
		files = append(files, bf)
	}
	return files, state
}

// sampleBooks is how many books the mapping check's sample is chosen from.
const sampleBooks = 5

// sampleBook is the mapping check's sample: the first of the library's first
// books (by title) whose files are all on the server's disk, so one book deleted
// before a scan prunes it doesn't make the whole library look unmapped; when
// none is whole, the first whose files can't be told now (a share that stopped
// answering: never taken as gone), else the first book. The books' looks end
// together at the request's wait cap (statBookFiles).
func (a *API) sampleBook(ctx context.Context, lib *catalog.Library) (*catalog.Book, []bridgeFile, error) {
	if lib.Kind == catalog.KindPodcasts {
		return nil, nil, catalog.ErrNotFound
	}
	page, err := a.cat.ListBooks(ctx, catalog.ListOptions{LibraryID: lib.ID, Sort: "title", Limit: sampleBooks})
	if err != nil {
		return nil, nil, err
	}
	type sample struct {
		book  *catalog.Book
		files []bridgeFile
	}
	deadline := a.flightWaitEnd(ctx)
	var unknown, gone *sample
	for _, b := range page.Books {
		book, err := a.cat.GetBookByPath(ctx, lib.ID, b.RelPath)
		if errors.Is(err, catalog.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		files, state := a.statBookFiles(ctx, lib, book, deadline)
		switch {
		case state == filesWhole:
			return book, files, nil
		case state == filesUnknown && unknown == nil:
			unknown = &sample{book, files}
		case state == filesGone && gone == nil:
			gone = &sample{book, files}
		}
	}
	if first := cmp.Or(unknown, gone); first != nil {
		return first.book, first.files, nil
	}
	return nil, nil, catalog.ErrNotFound
}

// handleBridgeClaim serves GET /bridge/jobs/next?wait=<seconds>&kind=...: the
// next queued job of a kind the Bridge runs, narrowed to the kind= values when it
// sends any (the kinds it has room for now), leased to it (200 job), waiting up
// to wait (at most bridge.MaxWait) for one; share_off=1 says the Bridge honours
// a job's share_off (bridge.ClaimOptions.ShareOff), any other value none; 204
// when none came (at once when no kind is left, and when the server is
// stopping), 409 no_heartbeat before its first heartbeat, 401 once a pairing
// or an unpair revoked its token mid-wait.
func (a *API) handleBridgeClaim(w http.ResponseWriter, r *http.Request) {
	wait := time.Duration(queryInt(r, "wait", 0)) * time.Second
	// The wait ends with the server too: a paired Bridge always has a claim
	// waiting, which would otherwise hold a graceful shutdown for up to its whole
	// wait (Shutdown never cancels a request's context).
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(a.baseCtx, cancel)()
	query := r.URL.Query()
	var floor *int32
	if values, exists := query["min_priority"]; exists {
		if len(values) != 1 {
			writeErrorCode(w, 400, "invalid_request", "Invalid minimum priority.")
			return
		}
		n, err := strconv.ParseInt(values[0], 10, 32)
		if err != nil {
			writeErrorCode(w, 400, "invalid_request", "Invalid minimum priority.")
			return
		}
		v := int32(n)
		floor = &v
	}
	opt := bridge.ClaimOptions{MinPriority: floor, ShareOff: query.Get("share_off") == "1"}
	job, err := a.bridge.ClaimWith(ctx, credentialFrom(r.Context()).ID, query["kind"], wait, opt)
	switch {
	case errors.Is(err, bridge.ErrNoHeartbeat):
		writeErrorCode(w, http.StatusConflict, "no_heartbeat", "send a status first")
	case errors.Is(err, bridge.ErrNotPaired):
		writeError(w, http.StatusUnauthorized, "invalid or expired token")
	case err != nil && ctx.Err() != nil:
		// The server is stopping, the Bridge left or the deadline passed:
		// nothing was claimed.
		claimEnded(ctx, w)
	case err != nil:
		a.log.Warn("bridge claim failed", "err", err)
		writeError(w, http.StatusInternalServerError, "could not claim a job")
	case job == nil:
		claimEnded(ctx, w)
	default:
		// Claim cleanup outlives a disconnected request (ReleaseUnsentClaim
		// detaches and bounds it).
		delivered := false
		defer func() {
			if delivered {
				return
			}
			if err := a.bridge.ReleaseUnsentClaim(ctx, job); err != nil {
				a.log.Warn("bridge claim release failed", "job_id", job.ID, "err", err)
			}
		}()
		if ctx.Err() != nil {
			claimEnded(ctx, w)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		writeErr := json.NewEncoder(w).Encode(job)
		if writeErr == nil {
			if err := http.NewResponseController(w).Flush(); !errors.Is(err, http.ErrNotSupported) {
				writeErr = err
			}
		}
		// The reply's last chunk follows this return, so a Bridge that left
		// meanwhile never read the job. A flushed reply is still delivered when
		// the server starts stopping or the deadline passes after the flush:
		// releasing it then would hand the same attempt out twice.
		delivered = writeErr == nil && !errors.Is(r.Context().Err(), context.Canceled)
	}
}

// claimEnded answers a claim whose wait ended early: 503 at the request
// deadline (as the timeout middleware answered before claims bypassed its
// buffering), else 204 (the server is stopping or the Bridge left).
func claimEnded(ctx context.Context, w http.ResponseWriter) {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		writeError(w, http.StatusServiceUnavailable, "request timed out")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleBridgeUpdate serves PATCH /bridge/jobs/{id} {attempt, state?, progress?,
// result?, error?}: the Bridge's report on a job it holds, renewing its lease.
// The answer is the job as stored (a failure or a park reported once it was
// asked to stop stored as cancelled); its cancel_requested asks the Bridge to stop, and its
// share_off to keep the job's results local (bridge.Job.ShareOff).
// 409 code not_held when the claim no longer holds it (it ended, was cancelled,
// or its lease ran out and it was claimed again), with reason "cancelled" when
// it ended cancelled with no later claim (bridge.ErrCancelledWhileHeld, bridge#35).
func (a *API) handleBridgeUpdate(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, "id", "invalid job id")
	if !ok {
		return
	}
	var u bridge.Update
	if err := decodeJSON(r, &u, 128<<10); err != nil {
		writeError(w, http.StatusBadRequest, "invalid update")
		return
	}
	job, err := a.bridge.UpdateHeld(r.Context(), id, u)
	if !a.writeBridgeError(w, err, "bridge job update failed") {
		return
	}
	// error_code is the console's word for a server cancel; the Bridge's answer
	// stays as audiosilo-bridge's internal/link mirrors it (the reason in error).
	out := bridge.RedactedJob(*job)
	out.ErrorCode = ""
	writeJSON(w, http.StatusOK, out)
}

// notifyBridgeJob reports a job that just finished, failed or parked
// (notify.BridgeJobEnded), naming its book: the title as indexed now, else its
// path (a librivox.fetch result's only when the fold could take it,
// catalog.LibrivoxFetchFits). Best effort: a book or library that can't be
// read is reported by path.
func (a *API) notifyBridgeJob(ctx context.Context, job *bridge.Job) {
	ev := notify.BridgeJob{ID: job.ID, Kind: job.Kind, State: job.State, Path: job.Target(),
		Code: job.ParkCode(), Error: job.Error, SharedNothing: job.SharedNothing()}
	if c, ok := job.ReadalongCoverage(); ok {
		ev.Coverage = &c
	}
	if job.Kind == bridge.KindAudibleImport {
		// A backup names no book until it is placed: the title it backs up.
		if p, _, err := bridge.AudibleImportOf(*job); err == nil {
			if t, err := a.cat.AudibleTitle(ctx, p.Account, p.ASIN); err == nil {
				ev.Title = t.Title
			}
		}
	}
	if job.Kind == bridge.KindLibrivoxFetch {
		// A fetch names no book until it is placed: the book its result names.
		p, r, err := bridge.LibrivoxFetchOf(*job)
		// Until then (a fetch that placed no book, a done job whose result can't
		// be read) it is named by the work it was adding: the params' title.
		ev.Title = p.Title
		if err == nil {
			// A result the fold refused (another library or project, a path
			// that isn't clean or is past the cap: the Bridge's result may run
			// to 64 KiB) is no book's, so its path is neither looked up nor put
			// in the notification's text.
			if catalog.LibrivoxFetchFits(p, r) {
				ev.Path = cmp.Or(ev.Path, r.Path)
			}
			if job.State == bridge.StateDone {
				// The fold (OnEnded) ran before this, so the match is settled.
				ev.LibrivoxMatch = a.cat.LibrivoxFetchMatch(ctx, p, r)
			}
		}
	}
	if job.LibraryID != nil {
		ev.LibraryID = *job.LibraryID
		if lib, err := a.cat.GetLibrary(ctx, ev.LibraryID); err == nil {
			ev.Library = lib.Name
		}
		if ev.Path != "" {
			if book, err := a.cat.GetBookByPath(ctx, ev.LibraryID, ev.Path); err == nil {
				ev.Title = cmp.Or(book.Title, ev.Title)
				// Whether the chapters a detect job found are the ones listeners
				// get (the Bridge rescans before it reports done).
				ev.ChaptersSource = cmp.Or(book.ChaptersSource, catalog.ChaptersFromFiles)
			}
		}
	}
	a.rt.Notify.BridgeJobEnded(ctx, ev)
}

// writeBridgeError maps a bridge error (400 invalid, 404 no job, 409 not held,
// finished, a kind the Bridge doesn't run, a library it can't write to, a
// contribution it can't make, an open job of another kind that refuses it
// (generate_open, detect_open, describe_open, contribute_open, readalong_open), a detect for a book whose
// chapter source an admin chose or whose chapters an admin edited, else 500) and reports whether there was none.
func (a *API) writeBridgeError(w http.ResponseWriter, err error, op string) bool {
	switch {
	case err == nil:
		return true
	case writeLibraryKindError(w, err):
	case errors.Is(err, bridge.ErrInvalid):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, bridge.ErrNotFound):
		writeError(w, http.StatusNotFound, "job not found")
	case errors.Is(err, bridge.ErrNotHeld):
		body := map[string]string{"error": "the job is no longer held by this claim", "code": "not_held"}
		if errors.Is(err, bridge.ErrCancelledWhileHeld) {
			// Still not_held (an older Bridge drops the job as before); reason
			// tells a newer one a cancel ended it, not a lost lease.
			body["reason"] = "cancelled"
		}
		writeJSON(w, http.StatusConflict, body)
	case errors.Is(err, bridge.ErrFinished):
		writeErrorCode(w, http.StatusConflict, "finished", "the job has already finished")
	case errors.Is(err, bridge.ErrKindUnavailable):
		writeErrorCode(w, http.StatusConflict, "kind_unavailable", "the paired bridge doesn't run that kind of job")
	case errors.Is(err, bridge.ErrLibraryNotWritable):
		writeErrorCode(w, http.StatusConflict, "library_not_writable", "the bridge can't write to that library")
	case errors.Is(err, bridge.ErrCannotContribute):
		writeErrorCode(w, http.StatusConflict, "cannot_contribute", "the bridge can't contribute to the community")
	case errors.Is(err, bridge.ErrGenerateOpen):
		writeErrorCode(w, http.StatusConflict, "generate_open",
			"a generate job is still open for this book; queue this once it has finished")
	case errors.Is(err, bridge.ErrDetectOpen):
		writeErrorCode(w, http.StatusConflict, "detect_open",
			"a chapter detection job is still open for this book; queue this once it has finished")
	case errors.Is(err, bridge.ErrContributeOpen):
		writeErrorCode(w, http.StatusConflict, "contribute_open",
			"this book's characters and recaps are being shared with the community; generate them again once that has finished")
	case errors.Is(err, bridge.ErrDescribeOpen):
		writeErrorCode(w, http.StatusConflict, "describe_open",
			"a description job is still open for this book; detect its chapters once it has finished")
	case errors.Is(err, bridge.ErrReadalongOpen):
		writeErrorCode(w, http.StatusConflict, "readalong_open",
			"a read-along job is still open for this book; queue this once it has finished")
	case errors.Is(err, bridge.ErrChaptersChosen):
		writeErrorCode(w, http.StatusConflict, "chapters_chosen",
			"an admin chose this book's chapter source, so chapters found in the narration would never be used; set it back to automatic first")
	case errors.Is(err, bridge.ErrChaptersEdited):
		writeErrorCode(w, http.StatusConflict, "chapters_edited",
			"an admin edited this book's chapters, so chapters found in the narration would never be used; revert the edit first")
	default:
		a.log.Warn(op, "err", err)
		writeError(w, http.StatusInternalServerError, "could not update the job")
	}
	return false
}

// handleBridgeRescan serves POST /bridge/rescan {library_id, path, mode?, from?}:
// read one path again now, after the Bridge changed files there.
//   - mode "full" (or none): index what is at the path, a new book included
//     (re-reading the audio), and answer 200 {path} with the book's indexed path.
//     With from, the book's path before a move the Bridge made: its durable state
//     follows it as a scan's move detection would (Scanner.IndexMoved; a from that
//     isn't that book moved is ignored, and one that can't be known now, on a
//     share that stopped answering, is a 503 share_not_answering, nothing moved).
//   - mode "attachments": read only the book's .audiosilo/ attachments, never its
//     audio (Scanner.RefreshAttachments: a changed chapters.json re-resolves
//     the book's chapters), and answer 200 {path, attachments: {characters,
//     recaps, description, chapters, bridge}} with what is now indexed. from
//     is refused here.
//
// 404 code not_indexable when no book is there (for attachments: no indexed one).
func (a *API) handleBridgeRescan(w http.ResponseWriter, r *http.Request) {
	var req struct {
		LibraryID int64   `json:"library_id"`
		Path      string  `json:"path"`
		Mode      string  `json:"mode"`
		From      *string `json:"from"`
	}
	if err := decodeJSON(r, &req, pathBodyMax); err != nil || req.LibraryID <= 0 {
		writeError(w, http.StatusBadRequest, "library_id and path are required")
		return
	}
	rawFrom := ""
	if req.From != nil {
		rawFrom = *req.From
	}
	if pathTooLong(w, req.Path) || pathTooLong(w, rawFrom) {
		return
	}
	p := catalog.CleanRelPath(req.Path)
	if p == "" {
		writeError(w, http.StatusBadRequest, "library_id and path are required")
		return
	}
	from := catalog.CleanRelPath(rawFrom)
	switch {
	case req.Mode != "" && req.Mode != rescanFull && req.Mode != rescanAttachments:
		writeError(w, http.StatusBadRequest, "mode must be full or attachments")
		return
	case rawFrom != "" && from == "":
		writeError(w, http.StatusBadRequest, "invalid from")
		return
	case from != "" && req.Mode == rescanAttachments:
		writeError(w, http.StatusBadRequest, "from is only for a full rescan")
		return
	}
	lib, ok := a.libraryFor(w, r, req.LibraryID, "bridge rescan failed")
	if !ok {
		return
	}
	if lib.Kind == catalog.KindPodcasts {
		if req.Mode == rescanAttachments || req.From != nil {
			writeError(w, 400, "Podcast rescans take a show path only.")
			return
		}
		// Detached from the request like a book's rescan (rescanAt), so a long
		// show's index is still saved when the Bridge's request gives up.
		ctx, cancel := context.WithTimeout(a.baseCtx, rescanBookTimeout)
		defer cancel()
		show, n, err := a.scanner.IndexPodcastPath(ctx, *lib, p)
		if errors.Is(err, library.ErrNotIndexable) {
			writeErrorCode(w, 404, "not_indexable", "No valid feed.json.")
			return
		}
		if err != nil {
			a.writeCatalogError(w, err, "rescan podcast failed", "Could not index show.")
			return
		}
		a.bridge.WakePodcasts()
		writeJSON(w, 200, map[string]any{"path": show, "episodes": n})
		return
	}

	if req.Mode == rescanAttachments {
		got, ok := rescanAt(a, w, lib, p, func(ctx context.Context) (*library.AttachmentsRefresh, error) {
			return a.scanner.RefreshAttachments(ctx, *lib, p)
		})
		if ok {
			writeJSON(w, http.StatusOK, got)
		}
		return
	}
	book, ok := rescanAt(a, w, lib, p, func(ctx context.Context) (*catalog.Book, error) {
		return a.scanner.IndexMoved(ctx, *lib, p, from)
	})
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"path": book.RelPath})
}

// The modes of POST /bridge/rescan.
const (
	rescanFull        = "full"
	rescanAttachments = "attachments"
)

// adminBridge is GET /admin/bridge: the pairing, the last heartbeat and whether
// it is recent enough to count as online, and every server library with the
// Bridge's mapping of it (nil where it sent none).
type adminBridge struct {
	Paired   bool           `json:"paired"`
	PairedAt string         `json:"paired_at,omitempty"`
	PairedBy *auth.UserRef  `json:"paired_by"`
	Pairing  *bridgePairing `json:"pairing"`
	Online   bool           `json:"online"`
	// HeartbeatAt is the last heartbeat (RFC3339), "" before the first.
	HeartbeatAt string               `json:"heartbeat_at,omitempty"`
	Version     string               `json:"version,omitempty"`
	Kinds       []string             `json:"kinds"`
	Features    []string             `json:"features"`
	Libraries   []adminBridgeLibrary `json:"libraries"`
	Workers     []bridge.Worker      `json:"workers"`
	UIURL       string               `json:"ui_url,omitempty"`
	// Estimates are the Bridge's costing figures (omitted when it sent none).
	Estimates *bridge.Estimates `json:"estimates,omitempty"`
	// Setup is the Bridge's onboarding checklist, with its GitHub login
	// (omitted when it sent none: an older Bridge).
	Setup *bridge.Setup `json:"setup,omitempty"`
}

// bridgePairing is a pairing code waiting to be exchanged.
type bridgePairing struct {
	ExpiresAt string `json:"expires_at"`
}

type adminBridgeLibrary struct {
	bridgeLibrary
	Mapping *bridge.LibraryStatus `json:"mapping"`
}

// handleAdminBridge serves GET /admin/bridge.
func (a *API) handleAdminBridge(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, err := a.auth.GetBridgePairing(ctx)
	if err != nil {
		a.writeCatalogError(w, err, "bridge status failed", "could not read the bridge")
		return
	}
	// LastHeartbeat is nil unless the Bridge is paired (the same rule as p.Paired).
	h, err := a.bridge.LastHeartbeat(ctx)
	if err != nil {
		a.writeCatalogError(w, err, "bridge status failed", "could not read the bridge")
		return
	}
	libs, err := a.cat.ListLibraries(ctx)
	if err != nil {
		a.writeCatalogError(w, err, "bridge status failed", "could not list libraries")
		return
	}
	out := adminBridge{Paired: p.Paired, PairedAt: p.PairedAt, PairedBy: p.PairedBy,
		Kinds: []string{}, Features: []string{}, Workers: []bridge.Worker{}, Libraries: []adminBridgeLibrary{}}
	if p.CodeExpiresAt != "" {
		out.Pairing = &bridgePairing{ExpiresAt: p.CodeExpiresAt}
	}
	// The mappings by library, read once: a heartbeat holds thousands
	// (server#445), and a lookup per library (Status.Library) would scan them all.
	var mappings map[int64]*bridge.LibraryStatus
	if h != nil {
		out.Online = h.Online(time.Now())
		out.HeartbeatAt = h.At.UTC().Format(time.RFC3339)
		out.Version, out.Kinds, out.Features, out.Workers, out.UIURL = h.Version, h.Kinds, h.Features(), h.Workers, h.UIURL
		out.Estimates, out.Setup = h.Estimates, h.Setup
		mappings = make(map[int64]*bridge.LibraryStatus, len(h.Libraries))
		for i := range h.Libraries {
			mappings[h.Libraries[i].LibraryID] = &h.Libraries[i]
		}
	}
	for _, l := range libs {
		al := adminBridgeLibrary{bridgeLibrary: bridgeLibrary{Kind: l.Kind, ID: l.ID, Name: l.Name, Root: l.Root}}
		al.Mapping = mappings[l.ID]
		out.Libraries = append(out.Libraries, al)
	}
	writeJSON(w, http.StatusOK, out)
}

// handleAdminBridgePair serves POST /admin/bridge/pair: a pairing code for the
// Bridge to exchange (201 {code, expires_at, server_url}), shown once. It
// replaces a code still waiting; a paired Bridge keeps working until the new
// code is exchanged.
func (a *API) handleAdminBridgePair(w http.ResponseWriter, r *http.Request) {
	if denyAPIKey(w, r) {
		return
	}
	u := userFrom(r.Context())
	code, expires, err := a.auth.IssueBridgePairCode(r.Context(), u.ID)
	if err != nil {
		a.log.Warn("bridge pairing code failed", "err", err)
		writeError(w, http.StatusInternalServerError, "could not make a pairing code")
		return
	}
	a.audit(r, "bridge.code", "", nil)
	// The address to give the Bridge: the home address when there is one (plain
	// http on the LAN for a self-signed server, whose certificate the Bridge can't
	// verify), else the address this request used, never a trusted proxy's
	// https (directBaseURL): the Bridge usually reaches the server directly.
	serverURL := a.directBaseURL(r)
	if home := a.addresses(r).Home; home != "" {
		serverURL = home
	}
	writeJSON(w, http.StatusCreated, map[string]string{
		"code": code, "expires_at": expires, "server_url": serverURL,
	})
}

// handleAdminBridgeUnpair serves DELETE /admin/bridge: revoke the Bridge's token
// and forget it (204). Its jobs stay; queued ones wait for the next Bridge.
func (a *API) handleAdminBridgeUnpair(w http.ResponseWriter, r *http.Request) {
	if err := a.auth.UnpairBridge(r.Context()); err != nil {
		a.log.Warn("bridge unpair failed", "err", err)
		writeError(w, http.StatusInternalServerError, "could not unpair the bridge")
		return
	}
	a.bridge.Forget()
	a.audit(r, "bridge.unpair", "", nil)
	w.WriteHeader(http.StatusNoContent)
}

// handleAdminBridgeQueue serves POST /admin/bridge/jobs {kind, library_id?,
// path?, params?}: queue a job (201) or return the open one already queued for
// that kind, library and path (200). The kind must be one the server knows (400)
// and the paired Bridge runs (409 code kind_unavailable; it may be offline: the
// job waits), and a kind that writes (sidecars.generate, sidecars.describe)
// needs a library the Bridge last reported mapped and writable (409 code
// library_not_writable); a job is refused while an open job of another kind
// refuses it (bridge.Enqueue: 409 code generate_open, detect_open,
// describe_open, contribute_open or readalong_open), a chapters.detect job for
// a book whose chapter source an admin chose (409 code chapters_chosen: the
// list it finds would never be used) or whose edited chapters apply (409 code
// chapters_edited: an edit stands over every other source), and a readalong.align job for a book the
// index holds no real ebook for (none, or only the one made from the narration)
// unless its read-along is made from the narration (narrationReadalong, never
// for a caller that doesn't see narration EPUBs; 409 code no_ebook: the Bridge
// refuses a narration EPUB's re-make with the switch off). A job that files to the community
// (sidecars.contribute, meta.correct, sidecars.generate with contribute
// "issue") is 404 code module_off while the contributions module is off, and
// 409 code cannot_contribute unless the Bridge says it can; a meta.correct
// job's changes must be the book's own edits (400 code not_edited,
// checkCorrections). A path names an indexed book (404 otherwise) and the job
// is about that book's own path. A sidecars.contribute job whose params name
// no work_id takes the book's recorded community match (bridge#25).
func (a *API) handleAdminBridgeQueue(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Kind      string          `json:"kind"`
		LibraryID *int64          `json:"library_id"`
		Path      *string         `json:"path"`
		Params    json.RawMessage `json:"params"`
	}
	// The params bound is the kind's, on the params as sent (bridge.Enqueue;
	// for meta.correct bridge.CheckCorrect, as checkCorrections re-encodes them
	// first); the body holds them and a little more.
	if err := decodeJSON(r, &req, bridge.MaxParamsBytes+4<<10); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if bridge.Internal(req.Kind) {
		writeError(w, 400, "This job kind is server-internal.")
		return
	}

	// A job that needs a managed module (contributions: filing to the
	// community) is unknown while the module is off, as the module's routes are.
	if m := bridge.ModuleFor(req.Kind, req.Params); m != "" && !a.moduleOn(m) {
		writeModuleOff(w)
		return
	}
	nj := bridge.NewJob{Kind: req.Kind, LibraryID: req.LibraryID, Params: req.Params, RequestedBy: userFrom(r.Context()).ID}
	if req.Path != nil {
		if pathTooLong(w, *req.Path) {
			return
		}
		if p := catalog.CleanRelPath(*req.Path); p != "" {
			nj.Path = &p
		}
	}
	switch {
	case nj.LibraryID != nil && nj.Path != nil:
		lib, book, ok := a.adminBridgeBook(w, r, *nj.LibraryID, *nj.Path, "bridge queue failed")
		if !ok {
			return
		}
		nj.Path = &book.RelPath
		if nj.Kind == bridge.KindCorrect {
			params, ok := a.checkCorrections(w, r, book, nj.Params)
			if !ok {
				return
			}
			nj.Params = params
		}
		if nj.Kind == bridge.KindContribute {
			// Shared under the book's recorded community match when the
			// request names no work: the admin's, not the Bridge's own.
			match, err := a.cat.BookMatchAt(r.Context(), book.LibraryID, book.RelPath)
			if err != nil {
				a.writeBookError(w, err, "bridge queue failed", "could not load the book's match")
				return
			}
			if match != nil {
				nj.Params = bridge.ContributeWork(nj.Params, match.WorkID)
			}
		}
		if nj.Kind == bridge.KindReadalong && (book.Ebook == nil || book.Ebook.Narration()) {
			// None of its own (none, or only the one made from the narration):
			// made from the narration while the library's switch is on and the
			// Bridge can (Phase 3d) and the caller sees narration EPUBs, else
			// refused, as the Bridge would refuse a narration EPUB's re-make with
			// the switch off (errNarrationOff).
			h, err := a.bridge.LastHeartbeat(r.Context())
			if err != nil {
				a.writeCatalogError(w, err, "bridge queue failed", "could not read the bridge")
				return
			}
			if !narrationReadalong(r.Context(), lib, book, h) {
				writeErrorCode(w, http.StatusConflict, "no_ebook", "this book has no ebook to align with its narration")
				return
			}
		}
		if nj.Kind == bridge.KindDetectChapters {
			// Checked in the enqueue's transaction: an edit or a chapter
			// choice saved since the book was read above refuses it too.
			nj.Check = catalog.DetectRefusal(book.LibraryID, book.RelPath)
		}
	case nj.LibraryID != nil:
		if _, ok := a.libraryFor(w, r, *nj.LibraryID, "bridge queue failed"); !ok {
			return
		}
	}
	job, created, err := a.bridge.Enqueue(r.Context(), nj)
	if !a.writeBridgeError(w, err, "bridge queue failed") {
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
		a.audit(r, "bridge.job", job.Target(), map[string]any{"job": job.ID, "kind": job.Kind, "library": job.LibraryID})
	}
	writeJSON(w, status, job)
}

// codeNotEdited is a meta.correct change of a field the book doesn't hold an
// admin's edit of, or whose corrected value isn't the book's value now.
const codeNotEdited = "not_edited"

// checkCorrections checks a meta.correct job's params against the book
// (bridge.CheckCorrect first, 400 for what it refuses): each change must be a
// field an admin edited on this book with the corrected value the book's edited
// value now (catalog.MatchState.EditedValue), else 400 not_edited naming the
// field.
// It returns the params with each corrected value as the book holds it and
// source stamped as this server (audiosilo-server/<version>), whatever the
// request said; it answers the error itself and reports whether there was none.
func (a *API) checkCorrections(w http.ResponseWriter, r *http.Request, book *catalog.Book, raw json.RawMessage) (json.RawMessage, bool) {
	p, err := bridge.CheckCorrect(raw)
	if err != nil {
		a.writeBridgeError(w, err, "bridge queue failed")
		return nil, false
	}
	st, err := a.cat.BookMatchState(r.Context(), book.LibraryID, book.RelPath)
	if err != nil {
		a.writeBookError(w, err, "bridge queue failed", "could not load the book")
		return nil, false
	}
	for i := range p.Changes {
		c := &p.Changes[i]
		v, ok := st.EditedValue(c.Field, c.Corrected)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"code": codeNotEdited, "field": c.Field,
				"error": c.Field + " isn't an edit made on this server, or the book's value changed since"})
			return nil, false
		}
		c.Corrected = v
	}
	p.Source = "audiosilo-server/" + Version
	out, err := json.Marshal(p)
	if err != nil {
		a.writeBridgeError(w, err, "bridge queue failed")
		return nil, false
	}
	return out, true
}

// handleAdminBridgeJobs serves GET /admin/bridge/jobs?library_id=&path=&state=
// &kind=&before=&limit=: jobs newest first (limit <= 200, default 50), with
// next_before for the next page.
func (a *API) handleAdminBridgeJobs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := bridge.Filter{Kind: q.Get("kind"), State: q.Get("state"), Limit: queryInt(r, "limit", bridge.DefaultListLimit)}
	libraryID, ok := parseOptionalID(q.Get("library_id"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid library_id")
		return
	}
	if libraryID > 0 {
		f.LibraryID = &libraryID
	}
	if f.Before, ok = parseOptionalID(q.Get("before")); !ok {
		writeError(w, http.StatusBadRequest, "invalid before")
		return
	}
	if q.Has("path") {
		if pathTooLong(w, q.Get("path")) {
			return
		}
		p := catalog.CleanRelPath(q.Get("path"))
		f.Path = &p
	}
	jobs, next, err := a.bridge.List(r.Context(), f)
	if err != nil {
		a.log.Warn("bridge jobs failed", "err", err)
		writeError(w, http.StatusInternalServerError, "could not list jobs")
		return
	}
	a.logUnreadableJobs(jobs...)
	out := map[string]any{"jobs": jobs}
	if next > 0 {
		out["next_before"] = next
	}
	writeJSON(w, http.StatusOK, out)
}

// logUnreadableJobs warns once per job (unreadableJobs) about each of jobs, as
// RedactedJob answers them, whose stored params are not JSON: the response
// carries them as null with params_unreadable, and the log says which row.
func (a *API) logUnreadableJobs(jobs ...bridge.Job) {
	for _, j := range jobs {
		if !j.ParamsUnreadable {
			continue
		}
		if _, logged := a.unreadableJobs.LoadOrStore(j.ID, struct{}{}); !logged {
			a.log.Warn("bridge: a job's stored params are not JSON, answered as null", "job", j.ID, "kind", j.Kind)
		}
	}
}

// handleAdminBridgeJob serves GET /admin/bridge/jobs/{id}.
func (a *API) handleAdminBridgeJob(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, "id", "invalid job id")
	if !ok {
		return
	}
	job, err := a.bridge.Job(r.Context(), id)
	if !a.writeBridgeError(w, err, "bridge job failed") {
		return
	}
	out := bridge.RedactedJob(*job)
	a.logUnreadableJobs(out)
	writeJSON(w, http.StatusOK, out)
}

// handleAdminBridgeCancel serves POST /admin/bridge/jobs/{id}/cancel: cancel a
// queued or parked job at once, or ask the Bridge to stop a running one (200 the
// job; 409 code finished when it already ended).
func (a *API) handleAdminBridgeCancel(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, "id", "invalid job id")
	if !ok {
		return
	}
	job, err := a.bridge.Cancel(r.Context(), id)
	if !a.writeBridgeError(w, err, "bridge job cancel failed") {
		return
	}
	a.audit(r, "bridge.cancel", job.Target(), map[string]any{"job": job.ID, "kind": job.Kind})
	writeJSON(w, http.StatusOK, bridge.RedactedJob(*job))
}
