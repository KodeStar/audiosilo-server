package api

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/kodestar/audiosilo-server/internal/bridge"
	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/library"
	"github.com/kodestar/audiosilo-server/internal/meta"
)

// The Bridge's confirmation dialog (GET /admin/bridge/estimate): what generating
// a book's characters and recaps would read and cost, what the book already has,
// and its series around it with each book's state, so an admin can queue the
// earlier books first, or the whole series (server#638).

// maxEarlier bounds the estimate's earlier books, seriesAround how many of the
// series' books before the book and after it the series block lists, and
// coverageChunk how many books one community ask carries.
const (
	maxEarlier    = 10
	seriesAround  = 30
	coverageChunk = 10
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
	CanDescribe bool `json:"can_describe"`
	// CanCarryover: the Bridge builds a book's run on an earlier book's
	// community recaps when it has no notes of its own of that book
	// (bridge.FeatureCarryoverCommunity), so the dialog's sentence for a book
	// after a community-only one says it builds on it, not that it runs as a
	// series opener.
	CanCarryover bool        `json:"can_carryover"`
	Has          estimateHas `json:"has"`
	// Earlier is the nearest maxEarlier books before this one in its series
	// whose state is missing (the series block's), in reading order: what an
	// older dialog queues first. Empty under brief.
	Earlier []earlierBook `json:"earlier"`
	// Series is the book's series around it (seriesBlock), null for a book in
	// no numbered series, absent from a brief answer.
	Series estimateSeries `json:"series,omitzero"`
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
// Files is every generated file the book has, by its attachments signature
// (Book.GeneratedParts): a recaps.json holding only a whole-book summary
// counts, so the dialog warns that a run rewrites it (server#616), where local,
// the Regenerate rule's, doesn't.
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
	Files            hasContent `json:"files"`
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

// estimateSeries is the estimate's series block: absent while not set (a
// brief answer), else the block, null for none.
type estimateSeries struct {
	set   bool
	block *seriesBlock
}

func (s estimateSeries) IsZero() bool { return !s.set }

func (s estimateSeries) MarshalJSON() ([]byte, error) { return json.Marshal(s.block) }

func (s *estimateSeries) UnmarshalJSON(b []byte) error {
	s.set = true
	return json.Unmarshal(b, &s.block)
}

// seriesBlock is a book's numbered series around it (catalog.SeriesAround: the
// seriesAround books before it and after it in its library, by the series'
// name as the book spells it), the book itself among them (current), in
// reading order, with whether the series holds more beyond either end.
type seriesBlock struct {
	Name       string       `json:"name"`
	MoreBefore bool         `json:"more_before"`
	MoreAfter  bool         `json:"more_after"`
	Books      []seriesBook `json:"books"`
}

// Series states (seriesState).
const (
	seriesDone       = "done"
	seriesQueued     = "queued"
	seriesGenerating = "generating"
	seriesWaiting    = "waiting"
	seriesBusy       = "busy"
	seriesMissing    = "missing"
	seriesUnknown    = "unknown"
)

// seriesBook is a book of the series block: its place and cost (earlierBook's
// fields), its state (seriesState: done, queued, generating, waiting, busy,
// missing or unknown), where its recaps come from when done (generated or
// community), its open generate job's id in an open state, and
// whether it has a description, generated here or the community's: absent when
// that isn't known (the community wasn't asked, or couldn't be, and none is
// generated), so the dialog never offers one on a guess.
type seriesBook struct {
	earlierBook
	Current     bool   `json:"current,omitempty"`
	State       string `json:"state"`
	RecapsFrom  string `json:"recaps_from,omitempty"`
	JobID       int64  `json:"job_id,omitempty"`
	Description *bool  `json:"description,omitempty"`
	// start is its position (a range's start), never sent: earlierOf's.
	start float64
}

// seriesState is a book's state in the series block, one rule for both
// clients: its open generate job (nil for none, a job being cancelled
// included) says how far it is (queued or claimed: queued; running:
// generating; parked: waiting), else recaps generated here (a recap list) or
// the community's make it done, else an open job of another kind that refuses
// a generate job now (blocked: bridge.Service.BlockersFor, a queued or working
// chapter detection, say) makes it busy (never queued: its request would be
// refused), else a community that couldn't be asked leaves it unknown (never
// queued on a guess), else it is missing. An open generate job comes first:
// the Bridge holds a later book's run for an earlier one it hasn't finished, a
// run over recaps already there included. A done book stays done whatever else
// runs on it (a read-along made after its run, say): its recaps are built on
// all the same. Its second answer is where done's recaps come from.
func seriesState(job *bridge.Job, blocked, recapList, communityRecaps, communityUnknown bool) (state, from string) {
	if job != nil {
		switch job.State {
		case bridge.StateRunning:
			return seriesGenerating, ""
		case bridge.StateNeedsAttention:
			return seriesWaiting, ""
		default:
			return seriesQueued, ""
		}
	}
	switch {
	case recapList:
		return seriesDone, "generated"
	case communityRecaps:
		return seriesDone, "community"
	case blocked:
		return seriesBusy, ""
	case communityUnknown:
		return seriesUnknown, ""
	}
	return seriesMissing, ""
}

// handleAdminBridgeEstimate serves GET /admin/bridge/estimate?library_id=&path=
// &kind=sidecars.generate (kind may be left out) or kind=readalong.align
// (readalongEstimate): the estimate for queueing that job on an indexed book. 400 without a library or a path, or for a kind with
// no estimate; 404 for an unknown library or book; 409 kind_unavailable when the
// paired Bridge doesn't run the kind.
//
// brief=1 is the cheap answer for a label or a batch (the book card, a whole
// series): the same shape, but no look into the book's folder for an ebook
// (source audio, ebook omitted) and no scan of the series (earlier [], series
// absent). Both carry can_describe and has.*.description, which the book
// card's "Write a description" reads.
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
		Writable: h.Writable(lib.ID), CanDescribe: h.Online(time.Now()) && h.Offers(bridge.KindDescribe),
		CanCarryover: slices.Contains(h.Features(), bridge.FeatureCarryoverCommunity), Earlier: []earlierBook{}}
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
	out.Has.Files = hasContent(book.GeneratedParts)
	if out.OpenJob, err = a.openOrBlocker(ctx, kind, lib.ID, book.RelPath); err != nil {
		a.writeCatalogError(w, err, "bridge estimate failed", "could not read the jobs")
		return
	}
	if !brief {
		out.Series.set = true
		if out.Series.block, err = a.estimateSeriesOf(ctx, book, &out, h.Status); err != nil {
			a.writeCatalogError(w, err, "bridge estimate failed", "could not list the series")
			return
		}
		out.Earlier = earlierOf(out.Series.block)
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
	return coverageContent(c), !c.Known
}

// coverageContent is what a community work carries, as the estimate says it.
func coverageContent(c meta.Coverage) hasContent {
	return hasContent{Characters: c.Characters, Recaps: c.Recaps, Description: c.Description}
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

// estimateSeriesOf is the series block of book (nil for a book in no numbered
// series): the books around it in its library (catalog.SeriesAround, any
// spelling of the series), the book itself among them from what out already
// holds, each with its state (seriesState: their open generate jobs and the
// open jobs that refuse one read at once, bridge.Service.OpenJobsFor and
// BlockersFor) and what generating it is expected to cost, from the Bridge's
// figures in st (audio: no look into its folder). The
// community is asked (meta.Service.Coverages, coverageChunk books an ask, the
// asks at once) only about the books it can change something for: those with
// no open job whose recaps or description aren't generated here.
func (a *API) estimateSeriesOf(ctx context.Context, book *catalog.Book, out *bridgeEstimate, st bridge.Status) (*seriesBlock, error) {
	near, err := a.cat.SeriesAround(ctx, book, catalog.Scope{LibraryID: book.LibraryID, AllowAll: true}, seriesAround, seriesAround)
	if err != nil || near == nil {
		return nil, err
	}
	members := slices.Concat(near.Before, []catalog.SeriesMember{{Book: *book, Position: near.Position,
		PositionEnd: near.PositionEnd, RecapList: out.Has.Local.Recaps}}, near.After)
	current := len(near.Before)
	paths := make([]string, len(members))
	for i, m := range members {
		paths[i] = m.RelPath
	}
	jobs, err := a.bridge.OpenJobsFor(ctx, bridge.KindSidecars, book.LibraryID, paths)
	if err != nil {
		return nil, err
	}
	// A job being cancelled is no longer open here: its book is offered again.
	maps.DeleteFunc(jobs, func(_ string, j *bridge.Job) bool { return j.CancelRequested })
	blockers, err := a.bridge.BlockersFor(ctx, bridge.KindSidecars, book.LibraryID, paths)
	if err != nil {
		return nil, err
	}
	// known: what the community carries for the book is known (none with
	// metadata off); false while it wasn't asked or couldn't be.
	type community struct {
		has   hasContent
		known bool
	}
	comm := make([]community, len(members))
	comm[current] = community{has: out.Has.Community, known: !out.Has.CommunityUnknown}
	var ask []int
	for i, m := range members {
		switch {
		case i == current || jobs[m.RelPath] != nil:
		case !a.metadataOn():
			comm[i].known = true // nothing to ask: none
		case !m.RecapList || !m.GeneratedParts.Description:
			ask = append(ask, i)
		}
	}
	if len(ask) > 0 {
		books := make([]*catalog.Book, len(ask))
		for j, i := range ask {
			books[j] = &members[i].Book
		}
		ids, err := a.coverageBooks(ctx, books)
		if err != nil {
			// As communityContent: their matches can't be read right now, so
			// the community can't be asked about them (unknown), never a failed
			// estimate.
			if ctx.Err() == nil {
				a.log.Warn("read the series' matches for the bridge estimate failed", "err", err, "library", book.LibraryID, "path", book.RelPath)
			}
			ids = nil
		}
		// The chunks are asked at once: one after another, a community that
		// stalls would hold the estimate for a lookup budget per chunk.
		var wg sync.WaitGroup
		for lo := 0; lo < len(ids); lo += coverageChunk {
			chunk := ids[lo:min(lo+coverageChunk, len(ids))]
			wg.Go(func() {
				// Each chunk writes only its own books' entries.
				for j, c := range a.meta.Coverages(ctx, chunk) {
					comm[ask[lo+j]] = community{has: coverageContent(c), known: c.Known}
				}
			})
		}
		wg.Wait()
	}
	block := &seriesBlock{Name: near.Name, MoreBefore: near.MoreBefore, MoreAfter: near.MoreAfter,
		Books: make([]seriesBook, len(members))}
	for i, m := range members {
		cost := st.EstimateSidecars(m.Duration, false)
		if i == current {
			cost = out.SidecarsCost
		}
		b := seriesBook{earlierBook: earlierBook{LibraryID: m.LibraryID, Path: m.RelPath, Title: m.Title,
			SeriesIndex: catalog.FormatSeriesRange(m.Position, m.PositionEnd),
			ASRHours:    cost.ASRHours, AgentCostUSD: cost.AgentCostUSD}, Current: i == current, start: m.Position}
		job := jobs[m.RelPath]
		// A book not asked about has an open job (its state says so first) or
		// a recap list (done), so unknown matters only for one asked about.
		b.State, b.RecapsFrom = seriesState(job, blockers[m.RelPath] != nil, m.RecapList, comm[i].has.Recaps, !comm[i].known)
		if job != nil {
			b.JobID = job.ID
		}
		if desc := m.GeneratedParts.Description || comm[i].has.Description; desc || comm[i].known {
			b.Description = &desc
		}
		block.Books[i] = b
	}
	return block, nil
}

// earlierOf is the estimate's earlier books from its series block: the nearest
// maxEarlier missing books before the current one, in reading order, so a book
// with an open generate job or recaps (generated or the community's) is never
// offered again, nor one busy with a job that refuses a generate job, nor one
// the community couldn't be asked about. Only a book starting below the
// current one's place is earlier: the block lists a copy at its place, or a
// single book at a range's start, before it by path or end, but neither is
// generated first.
func earlierOf(block *seriesBlock) []earlierBook {
	out := []earlierBook{}
	if block == nil {
		return out
	}
	at := slices.IndexFunc(block.Books, func(b seriesBook) bool { return b.Current })
	if at < 0 {
		return out
	}
	for _, b := range block.Books[:at] {
		if b.State == seriesMissing && b.start < block.Books[at].start {
			out = append(out, b.earlierBook)
		}
	}
	return out[max(0, len(out)-maxEarlier):]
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
