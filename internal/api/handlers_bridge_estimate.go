package api

import (
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/kodestar/audiosilo-server/internal/bridge"
	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/library"
	"github.com/kodestar/audiosilo-server/internal/meta"
)

// The Bridge's confirmation dialog (GET /admin/bridge/estimate): what generating
// a book's characters and recaps would read and cost, what the book already has,
// and the earlier books of its series that have none, so an admin can queue
// those first.

// maxEarlier bounds the estimate's earlier books, and maxEarlierChecked how many
// of the nearest earlier books are checked against the community to find them.
const (
	maxEarlier        = 10
	maxEarlierChecked = 3 * maxEarlier
)

// bridgeEstimate is GET /admin/bridge/estimate's answer. The cost figures are
// bridge.Status.EstimateSidecars' (source, asr_hours, agent_cost_usd: null
// while the Bridge has no history to cost it from, subscription, agent_ready),
// and can_contribute is the Bridge's answer while the contributions module is
// on (false while it is off, as a contributing job would be refused then).
type bridgeEstimate struct {
	Kind      string `json:"kind"`
	LibraryID int64  `json:"library_id"`
	Path      string `json:"path"`
	bridge.SidecarsCost
	// Ebook is the .epub the run reads (library-relative; source ebook), omitted
	// for audio.
	Ebook           string  `json:"ebook,omitempty"`
	DurationSeconds float64 `json:"duration_seconds"`
	// Writable: the Bridge last reported the library mapped and writable.
	Writable bool `json:"writable"`
	// CanDescribe: the Bridge is online and runs sidecars.describe (a
	// description from the notes it kept, Phase 1c); an older Bridge doesn't.
	CanDescribe bool          `json:"can_describe"`
	Has         estimateHas   `json:"has"`
	Earlier     []earlierBook `json:"earlier"`
	// OpenJob is the book's open generate job, else the open job of another
	// kind that refuses a new one now (bridge.Service.Blocker: a queued or
	// working chapters.detect or sidecars.contribute job, never a share held
	// while the contributions module is off); its kind says which. Omitted for
	// neither.
	OpenJob *bridge.Job `json:"open_job,omitempty"`
	// ReadalongFollows: a generate job ending done would queue a read-along
	// from the narration for the book (Phase 3d, narrationReadalong): not when
	// the run reads an ebook (Ebook), as chainNarrationReadalong chains nothing
	// then, though the index hasn't recorded that ebook yet. A brief answer looks
	// for none, so there it goes by the index alone.
	ReadalongFollows bool `json:"readalong_follows"`
}

// estimateHas is what a book already has: community content (its community
// work, meta.Service.Coverages: characters, recaps, a community description)
// and generated content (its indexed .audiosilo/ attachments, every file the
// book has, one the community's part masks on /meta included; recaps only with
// a recap list, catalog.BookAttachmentParts). CommunityUnknown: the community
// couldn't be asked right now, so community is no answer (never read it as
// "none").
//
// Characters or recaps are generated here AND shown (the console's
// Regenerate, the player's from /meta's work.generated: one rule,
// CONVENTIONS.md Bridge attachments) when local has them and community
// doesn't: for those two, community is what /meta's fill rule leaves unfilled
// (meta.Coverage), so /meta lays in exactly those parts. Not the description:
// community counts a core description too, which /meta's fill doesn't.
type estimateHas struct {
	Community        hasContent `json:"community"`
	Local            hasContent `json:"local"`
	CommunityUnknown bool       `json:"community_unknown,omitempty"`
}

type hasContent struct {
	Characters  bool `json:"characters"`
	Recaps      bool `json:"recaps"`
	Description bool `json:"description"`
}

// earlierBook is an earlier book of the series with no recaps yet, with what
// generating it is expected to cost (bridge.Status.EstimateSidecars from its
// audio's length: asr_hours, agent_cost_usd null when unknown), so the dialog
// can quote the whole run it queues.
type earlierBook struct {
	LibraryID    int64    `json:"library_id"`
	Path         string   `json:"path"`
	Title        string   `json:"title"`
	SeriesIndex  string   `json:"series_index"`
	ASRHours     float64  `json:"asr_hours"`
	AgentCostUSD *float64 `json:"agent_cost_usd"`
}

// handleAdminBridgeEstimate serves GET /admin/bridge/estimate?library_id=&path=
// &kind=sidecars.generate (kind may be left out) or kind=readalong.align
// (readalongEstimate): the estimate for queueing that job on an indexed book. 400 without a library or a path, or for a kind with
// no estimate; 404 for an unknown library or book; 409 kind_unavailable when the
// paired Bridge doesn't run the kind.
//
// brief=1 is the cheap answer for a label or a batch (the book card, a whole
// series): the same shape, but no look into the book's folder for an ebook
// (source audio, ebook omitted) and no scan of the series (earlier []). Both
// carry can_describe and has.*.description, which the book card's "Write a
// description" reads.
func (a *API) handleAdminBridgeEstimate(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	kind := q.Get("kind")
	if kind == "" {
		kind = bridge.KindSidecars
	}
	if kind != bridge.KindSidecars && kind != bridge.KindReadalong {
		writeError(w, http.StatusBadRequest, "no estimate for that kind")
		return
	}
	brief := q.Get("brief") == "1"
	if pathTooLong(w, q.Get("path")) {
		return
	}
	libraryID, ok := parseOptionalID(q.Get("library_id"))
	path := catalog.CleanRelPath(q.Get("path"))
	if !ok || libraryID <= 0 || path == "" {
		writeError(w, http.StatusBadRequest, "library_id and path are required")
		return
	}
	ctx := r.Context()
	lib, book, ok := a.adminBridgeBook(w, r, libraryID, path, "bridge estimate failed")
	if !ok {
		return
	}
	h, err := a.bridge.LastHeartbeat(ctx)
	if err != nil {
		a.writeCatalogError(w, err, "bridge estimate failed", "could not read the bridge")
		return
	}
	if h == nil || !h.Offers(kind) {
		a.writeBridgeError(w, bridge.ErrKindUnavailable, "bridge estimate failed")
		return
	}
	if kind == bridge.KindReadalong {
		a.writeReadalongEstimate(w, r, lib, book, h)
		return
	}

	out := bridgeEstimate{Kind: kind, LibraryID: lib.ID, Path: book.RelPath, DurationSeconds: book.Duration,
		Writable: h.Writable(lib.ID), CanDescribe: h.Online(time.Now()) && h.Offers(bridge.KindDescribe), Earlier: []earlierBook{}}
	if !brief {
		out.Ebook = a.estimateEbook(ctx, lib, book)
	}
	out.ReadalongFollows = out.Ebook == "" && narrationReadalong(ctx, lib, book, h)
	out.SidecarsCost = h.EstimateSidecars(book.Duration, out.Ebook != "")
	out.CanContribute = out.CanContribute && a.moduleOn(bridge.ModuleContributions)

	out.Has.Community, out.Has.CommunityUnknown = a.communityContent(ctx, book)
	if out.Has.Local, err = a.localContent(ctx, book); err != nil {
		a.writeCatalogError(w, err, "bridge estimate failed", "could not read the book's attachments")
		return
	}
	if !brief {
		if out.Earlier, err = a.earlierWithoutRecaps(ctx, book, h.Status); err != nil {
			a.writeCatalogError(w, err, "bridge estimate failed", "could not list the series")
			return
		}
	}
	if out.OpenJob, err = a.openOrBlocker(ctx, kind, lib.ID, book.RelPath); err != nil {
		a.writeCatalogError(w, err, "bridge estimate failed", "could not read the jobs")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// estimateEbook is the .epub a generate run of book would read ("" for none: it
// reads the audio): what library.BookEbook finds on disk now, or, when that
// can't be looked at right now (fileWait: a share that stopped answering), the
// real ebook the index holds, never "none" for not knowing.
func (a *API) estimateEbook(ctx context.Context, lib *catalog.Library, book *catalog.Book) string {
	found, ok := library.BookEbook(ctx, lib.Root, book.RelPath, book.IsFolder, a.fileWait)
	if !ok && book.Ebook != nil && !book.Ebook.Narration() {
		return book.Ebook.Path
	}
	return found
}

// openOrBlocker is the open job of kind for the book at path, else the open
// job of another kind that would refuse one (bridge.Service.Blocker), else nil.
func (a *API) openOrBlocker(ctx context.Context, kind string, libraryID int64, path string) (*bridge.Job, error) {
	j, err := a.bridge.OpenJob(ctx, kind, libraryID, path)
	if err != nil || j != nil {
		return j, err
	}
	return a.bridge.Blocker(ctx, kind, libraryID, path)
}

// communityContent is what the book's community work carries
// (meta.Service.Coverages: its cached enrichment, else the console's bounded
// lookup, never a full Enrich per book, which a series batch would multiply),
// and whether that couldn't be had right now (unknown, logged: never to be read
// as "none"). The book is asked about by /meta's work rule (coverageBooks): its
// recorded match first, so a book matched in the console with no ASIN or ISBN
// is asked about by its match (server#375), else its identifiers'. Metadata
// off, no identifier and no work, or no match is nothing.
func (a *API) communityContent(ctx context.Context, book *catalog.Book) (has hasContent, unknown bool) {
	if !a.metadataOn() || (book.ASIN == "" && book.ISBN == "" && book.WorkID == "") {
		return hasContent{}, false
	}
	ids, err := a.coverageBooks(ctx, []*catalog.Book{book})
	if err != nil {
		if ctx.Err() == nil {
			a.log.Warn("read the book's match for the bridge estimate failed", "err", err, "library", book.LibraryID, "path", book.RelPath)
		}
		return hasContent{}, true
	}
	c := a.meta.Coverages(ctx, ids)[0]
	if !c.Known && ctx.Err() == nil {
		a.log.Warn("community lookup for the bridge estimate failed", "library", book.LibraryID, "path", book.RelPath)
	}
	return hasContent{Characters: c.Characters, Recaps: c.Recaps, Description: c.Description}, !c.Known
}

// coverageBooks is what meta.Service.Coverages asks about books by: each one's
// identifiers and its work key (Book.WorkID), marked as its recorded match's
// when it is, else dated by when the upcoming job resolved it
// (catalog.WorkSources, read only for books with a work key): a match wins over
// the identifiers' cached answer, the job's resolution only when it is the
// newer of the two (meta.CoverageBook).
func (a *API) coverageBooks(ctx context.Context, books []*catalog.Book) ([]meta.CoverageBook, error) {
	var refs []catalog.Ref
	for _, b := range books {
		if b.WorkID != "" {
			refs = append(refs, catalog.Ref{LibraryID: b.LibraryID, Path: b.RelPath})
		}
	}
	sources, err := a.cat.WorkSources(ctx, refs)
	if err != nil {
		return nil, err
	}
	out := make([]meta.CoverageBook, len(books))
	for i, b := range books {
		out[i] = meta.CoverageBook{ASIN: b.ASIN, ISBN: b.ISBN, WorkID: b.WorkID}
		if b.WorkID == "" {
			continue
		}
		src := sources[catalog.Ref{LibraryID: b.LibraryID, Path: b.RelPath}]
		if out[i].Matched = src.MatchWorkID == b.WorkID; !out[i].Matched {
			out[i].ResolvedAt, _ = catalog.ParseStamp(src.ResolvedAt)
		}
	}
	return out, nil
}

// localContent is what the book's generated attachments carry (a stored file is
// never empty: metadata.ParseCharacters, ParseRecaps and ParseDescription drop
// one; recaps only with a recap list), read without decoding them.
func (a *API) localContent(ctx context.Context, book *catalog.Book) (hasContent, error) {
	p, err := a.cat.BookAttachmentParts(ctx, book.ID)
	return hasContent{Characters: p.Characters, Recaps: p.Recaps, Description: p.Description}, err
}

// earlierWithoutRecaps is the books of the library before book in its series
// with no recaps yet, the nearest maxEarlier (a book's recaps build on the ones
// just before it), in reading order: those with no generated recaps
// (catalog.EarlierInSeries, any spelling of the series) and, metadata on, whose
// community work has none either (meta.Service.Coverages, batched a chunk at a
// time over the nearest maxEarlierChecked at most; a book it can't ask about
// right now is left out, never offered on a guess). Each carries what generating
// it is expected to cost, from the Bridge's figures in st (audio: no look into its folder).
func (a *API) earlierWithoutRecaps(ctx context.Context, book *catalog.Book, st bridge.Status) ([]earlierBook, error) {
	members, err := a.cat.EarlierInSeries(ctx, book.LibraryID, book)
	if err != nil {
		return nil, err
	}
	out := []earlierBook{} // nearest first, until reversed
	for end, checked := len(members), 0; end > 0 && len(out) < maxEarlier && checked < maxEarlierChecked; end -= maxEarlier {
		chunk := members[max(0, end-maxEarlier):end]
		checked += len(chunk)
		var cov []meta.Coverage
		if a.metadataOn() {
			books := make([]*catalog.Book, len(chunk))
			for i := range chunk {
				books[i] = &chunk[i].Book
			}
			ids, err := a.coverageBooks(ctx, books)
			if err != nil {
				return nil, err
			}
			cov = a.meta.Coverages(ctx, ids)
		}
		for i := len(chunk) - 1; i >= 0 && len(out) < maxEarlier; i-- {
			if cov != nil && (cov[i].Recaps || !cov[i].Known) {
				continue
			}
			m := chunk[i]
			c := st.EstimateSidecars(m.Duration, false)
			out = append(out, earlierBook{LibraryID: m.LibraryID, Path: m.RelPath, Title: m.Title,
				SeriesIndex: catalog.FormatSeriesRange(m.Position, m.PositionEnd),
				ASRHours:    c.ASRHours, AgentCostUSD: c.AgentCostUSD})
		}
	}
	slices.Reverse(out)
	return out, nil
}

// readalongEstimate is GET /admin/bridge/estimate?kind=readalong.align's
// answer: the most transcription the job may take (asr_hours: the book's whole
// audio at the Bridge's figure, estimates.sidecars.asr_seconds_per_audio_hour;
// less when the Bridge still has the book's transcript, and never an agent),
// whether the Bridge sent figures, whether it can write the library, the
// book's ebook (null for none: the job would be refused no_ebook), its
// read-along now (Book.readalong, null for none) and any open job that a new
// one would be (the book's open read-along job) or would wait for (an open
// generate or detect job: bridge.Service.Blocker). Phase 3d: from_narration
// says the job makes the read-along from the narration (narrationReadalong: the
// book has no real ebook, its library's switch is on and the Bridge can; ebook
// is then null or the one made from the narration, source "transcript"), and
// transcripts whether the Bridge still holds the book's transcript. It is null
// (not known) from a Bridge that makes no read-along from the narration (it
// never reports), for a caller that doesn't see narration EPUBs (from_narration
// is false for it), and when the report can't be read.
type readalongEstimate struct {
	Kind          string               `json:"kind"`
	ASRHours      float64              `json:"asr_hours"`
	Figures       bool                 `json:"figures"`
	Writable      bool                 `json:"writable"`
	Ebook         *catalog.Ebook       `json:"ebook"`
	Readalong     *catalog.Readalong   `json:"readalong"`
	OpenJob       *bridge.Job          `json:"open_job,omitempty"`
	FromNarration bool                 `json:"from_narration"`
	Transcripts   *transcriptsEstimate `json:"transcripts"`
}

// transcriptsEstimate is the read-along estimate's transcripts: held while the
// Bridge's last report (PUT /bridge/transcripts) keeps the book's transcript
// past now, until then (null when not held). A hint: the job's own check at its
// start decides.
type transcriptsEstimate struct {
	Held  bool    `json:"held"`
	Until *string `json:"until"`
}

// writeReadalongEstimate answers the read-along estimate for book (h the
// Bridge's last heartbeat, which offers the kind).
func (a *API) writeReadalongEstimate(w http.ResponseWriter, r *http.Request, lib *catalog.Library, book *catalog.Book, h *bridge.Heartbeat) {
	ctx := r.Context()
	cost := h.EstimateSidecars(book.Duration, false)
	out := readalongEstimate{Kind: bridge.KindReadalong, ASRHours: cost.ASRHours, Figures: cost.Figures,
		Writable: h.Writable(lib.ID), Ebook: book.Ebook, FromNarration: narrationReadalong(ctx, lib, book, h)}
	out.Readalong = a.readalongOfBook(ctx, lib, book)
	if h.NarrationReadalong() && catalog.NarrationEbooksVisible(ctx) {
		// A hint, like readalong: a failure to read it is logged and answers
		// null (not known), never fails the estimate.
		until, ok, err := a.cat.BridgeTranscriptUntil(ctx, lib.ID, book.RelPath)
		switch {
		case err != nil:
			a.log.Warn("read bridge transcripts failed", "library", lib.ID, "path", book.RelPath, "err", err)
		case ok && until.After(time.Now()):
			at := until.UTC().Format(time.RFC3339)
			out.Transcripts = &transcriptsEstimate{Held: true, Until: &at}
		default:
			out.Transcripts = &transcriptsEstimate{}
		}
	}
	var err error
	if out.OpenJob, err = a.openOrBlocker(ctx, bridge.KindReadalong, lib.ID, book.RelPath); err != nil {
		a.writeCatalogError(w, err, "bridge estimate failed", "could not read the jobs")
		return
	}
	writeJSON(w, http.StatusOK, out)
}
