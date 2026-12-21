package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/media"
	"github.com/kodestar/audiosilo-server/internal/meta"
	"github.com/kodestar/audiosilo-server/internal/ttlset"
)

// Community covers in the match dialog: a candidate's cover_url is an image on its
// own host, which the console can't load (its CSP takes images only from the
// server), so the server fetches it (meta.Service.FetchCover, bounded there): as
// thumbnails to show (POST /admin/meta/covers), and whole to keep as the book's
// custom cover when the admin takes it (PUT /admin/libraries/{id}/cover/community).
// The player gets the same thumbnails through GET /libraries/{id}/meta/cover
// (handleMetaCover), for the covers a book's /meta envelope hands out.
// The fetches never hold coverReads, which is for the library's own art: only the
// decode is shared (decodeThumbnail). A thumbnail's fetch holds communityReads
// instead, from the fetch to the end of its decode, so however many dialogs ask,
// only that many community images are ever held in memory waiting for a decode.

const (
	// maxCommunityCoverReads bounds the community covers being fetched or
	// waiting to be decoded for thumbnails, across requests.
	maxCommunityCoverReads = 4
	// maxCommunityCovers caps one POST /admin/meta/covers: the dialog's
	// candidates and the recordings of the one being compared.
	maxCommunityCovers = 12
	// maxCommunityCoverBytes bounds a community cover read whole, to thumbnail
	// or to keep.
	maxCommunityCoverBytes = 16 << 20
	// communityCoversBudget bounds one batch: what hasn't arrived by then is
	// answered as "" rather than holding the rest back.
	communityCoversBudget = 20 * time.Second
	// storedCoverSide is the longest side a community cover larger than an
	// upload may be (catalog.MaxCoverBytes) is re-encoded within to be kept.
	storedCoverSide = 1600
)

// handleCommunityCovers serves POST /admin/meta/covers {"urls":[...],"size"}:
// JPEG thumbnails of community cover images as data: URLs, in request order; ""
// for one that couldn't be fetched or decoded. Metadata off -> 404 metadata_off,
// as every outbound call stops with it.
func (a *API) handleCommunityCovers(w http.ResponseWriter, r *http.Request) {
	if a.metadataOff(w) {
		return
	}
	var req struct {
		URLs boundedList[string] `json:"urls"`
		Size int                 `json:"size"`
	}
	err := decodeJSON(r, &req, 0)
	if !thumbBatch(w, err, "urls", len(req.URLs), maxCommunityCovers, &req.Size) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), communityCoversBudget)
	defer cancel()
	out := make([]string, len(req.URLs))
	var wg sync.WaitGroup
	for i, u := range req.URLs {
		wg.Go(func() {
			jpg, err := a.communityThumbnail(ctx, u, req.Size, true)
			switch {
			case err != nil:
				if ctx.Err() == nil { // not the batch budget or the client giving up
					a.log.Debug("fetch community cover failed", "err", err, "url", u)
				}
			case jpg != nil:
				out[i] = jpegDataURL(jpg)
			}
		})
	}
	wg.Wait()
	writeJSON(w, http.StatusOK, map[string]any{"covers": out})
}

// communityThumbnail is a community cover's thumbnail at size through the shared
// cache (keyed by the URL): nil with no error when there is none (a URL that isn't
// one, an image too large to read, one that can't be decoded; cached as none), an
// error when the fetch failed. A failed fetch is not cached, but it is remembered
// for communityRetryAfter: unless retryFailed (the admin's dialog, which always
// tries again), an ask before then is errCoverFailedRecently with no fetch, so a
// broken or hung cover host isn't asked again on every player render while it
// holds a communityReads slot each time. The asks for the same thumbnail at once
// share one fetch (communityFlights).
func (a *API) communityThumbnail(ctx context.Context, rawURL string, size int, retryFailed bool) ([]byte, error) {
	return a.remoteThumbnail(ctx, "r", rawURL, size, retryFailed, a.fetchCover)
}

// remoteThumbnail is communityThumbnail with the image fetched by fetch, its
// thumbnails cached under kind (a key space of their own: a person's portrait,
// "p", is fetched by its own allowlisted fetcher, and never shares a cached
// thumbnail with a URL some other route fetched).
func (a *API) remoteThumbnail(ctx context.Context, kind, rawURL string, size int, retryFailed bool,
	fetch func(ctx context.Context, url string, limit int64) ([]byte, error)) ([]byte, error) {
	key := kind + "\x00" + rawURL + "\x00" + strconv.Itoa(size)
	return a.community.do(ctx, key, rawURL, retryFailed, a.thumbs.Get, func() ([]byte, error) {
		return a.fetchCommunityThumbnail(ctx, key, rawURL, size, fetch)
	})
}

// fetchCommunityThumbnail fetches (fetch) and decodes one community image for
// remoteThumbnail, holding a communityReads slot, and caches what isn't a
// failed fetch.
func (a *API) fetchCommunityThumbnail(ctx context.Context, key, rawURL string, size int,
	fetch func(ctx context.Context, url string, limit int64) ([]byte, error)) ([]byte, error) {
	if jpg, ok := a.thumbs.Get(key); ok { // cached by a fetch that just finished
		return jpg, nil
	}
	select {
	case a.communityReads <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-a.communityReads }()
	raw, err := fetch(ctx, rawURL, maxCommunityCoverBytes)
	var jpg []byte
	switch {
	case errors.Is(err, meta.ErrCoverURL) || errors.Is(err, media.ErrImageTooLarge):
	case err != nil:
		return nil, err
	default:
		if jpg, err = a.decodeThumbnail(ctx, media.ThumbnailJPEG, raw, size, "url", rawURL); err != nil {
			return nil, err
		}
	}
	a.thumbs.Put(key, jpg)
	return jpg, nil
}

const (
	// communityRetryAfter is how long a community cover whose fetch failed is
	// answered as failed without being fetched again.
	communityRetryAfter = time.Minute
	// maxCommunityFailures bounds the failed cover URLs remembered at once
	// (ttlset: the expired ones go first, else an arbitrary one).
	maxCommunityFailures = 512
)

// errCoverFailedRecently is a community cover whose fetch failed less than
// communityRetryAfter ago: not fetched again yet.
var errCoverFailedRecently = errors.New("community cover failed recently; not fetched again yet")

// errCoverFillPanicked is what the asks waiting on a thumbnail get when making
// it panicked (communityFlights.lead).
var errCoverFillPanicked = errors.New("making the cover thumbnail panicked")

// communityFlights is communityThumbnail's bookkeeping: the fetches in flight, by
// thumbnail key, that later asks for the same one wait on rather than fetch again,
// and the URLs whose fetch failed recently. The zero value is ready to use.
type communityFlights struct {
	mu     sync.Mutex
	calls  map[string]*communityCall
	failed *ttlset.Set[string] // URLs not fetched again yet (communityRetryAfter)
	now    func() time.Time    // time.Now unless a test sets it
}

// communityCall is one thumbnail fetch in flight; its fields are set before done
// is closed and only read after.
type communityCall struct {
	done chan struct{}
	jpg  []byte
	err  error
	// abandoned: the leading request ended before the fetch did, so err is that
	// request's, not the cover's (a waiter fetches again; nothing is remembered).
	abandoned bool
	waiters   int // how many asks wait on it (for tests)
}

func (f *communityFlights) clock() time.Time {
	if f.now != nil {
		return f.now()
	}
	return time.Now()
}

// join is the call in flight for key, or a new one this ask leads (lead), or
// errCoverFailedRecently when rawURL failed less than communityRetryAfter ago and
// the ask doesn't retryFailed.
func (f *communityFlights) join(key, rawURL string, retryFailed bool) (c *communityCall, lead bool, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !retryFailed && f.failed.Left(rawURL, f.clock()) > 0 {
		return nil, false, errCoverFailedRecently
	}
	if c = f.calls[key]; c != nil {
		c.waiters++
		return c, false, nil
	}
	if f.calls == nil {
		f.calls = map[string]*communityCall{}
	}
	c = &communityCall{done: make(chan struct{})}
	f.calls[key] = c
	return c, true, nil
}

// finish ends the leader's call c for key, remembering rawURL as failed when the
// fetch itself failed (not when its request gave up first; never for an empty
// rawURL, the library's own covers: API.libraryThumbs), and releases the
// waiters.
func (f *communityFlights) finish(key, rawURL string, c *communityCall, abandoned bool) {
	f.mu.Lock()
	c.abandoned = abandoned
	if c.err != nil && !abandoned && rawURL != "" {
		f.rememberFailure(rawURL)
	}
	delete(f.calls, key)
	f.mu.Unlock()
	close(c.done)
}

// do is the thumbnail cached under key (cached), else fill's, the asks for key
// at once sharing one fill: the first leads it, the others wait on it, and one
// whose leader's request ended first asks again under its own. rawURL and
// retryFailed are join's.
func (f *communityFlights) do(ctx context.Context, key, rawURL string, retryFailed bool,
	cached func(string) ([]byte, bool), fill func() ([]byte, error)) ([]byte, error) {
	for {
		if jpg, ok := cached(key); ok {
			return jpg, nil
		}
		c, lead, err := f.join(key, rawURL, retryFailed)
		if err != nil {
			return nil, err
		}
		if lead {
			return f.lead(ctx, key, rawURL, c, fill)
		}
		select {
		case <-c.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if c.err == nil || !c.abandoned {
			return c.jpg, c.err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// The request that led gave up before its fill did: ask again under ours.
	}
}

// lead is fill's thumbnail, run as c's leader for key. The call is finished
// however fill ends: one left in flight by a panic that something above
// recovers (net/http, on a request's own goroutine) would hold every later ask
// for key until its own request ended. Its waiters get errCoverFillPanicked. An
// image decoder's panic doesn't come this far (media.DecodePanicError).
func (f *communityFlights) lead(ctx context.Context, key, rawURL string, c *communityCall, fill func() ([]byte, error)) ([]byte, error) {
	c.err = errCoverFillPanicked // until fill returns
	defer func() { f.finish(key, rawURL, c, ctx.Err() != nil) }()
	c.jpg, c.err = fill()
	return c.jpg, c.err
}

// rememberFailure records rawURL as failed until communityRetryAfter from now;
// f.mu is held.
func (f *communityFlights) rememberFailure(rawURL string) {
	if f.failed == nil {
		f.failed = ttlset.New[string](communityRetryAfter, maxCommunityFailures)
	}
	f.failed.Add(rawURL, f.clock())
}

// handleAdminSetCommunityCover serves PUT /admin/libraries/{id}/cover/community?path=
// {"url", "cover_version"?}: a community cover (a match candidate's cover_url),
// fetched by the server and kept as the book's custom cover exactly as an upload
// is (saveCustomCover), once keepableCover has checked it. cover_version
// (optional) is the book's cover as the match proposal saw it
// (matchrun.BookProposal.CoverVersion, opaque): the cover is kept only while
// the book's is still that one, else 409 book_changed, nothing fetched or
// written (server#706); without it (a console tab open across an upgrade) it is
// kept as before. Metadata off -> 404 metadata_off; no book -> 404
// book_not_found; a URL that isn't absolute http(s) -> 400; the image can't be
// fetched -> 502 cover_unavailable; too large -> 413 too_large; not an image ->
// 415 unsupported_image.
func (a *API) handleAdminSetCommunityCover(w http.ResponseWriter, r *http.Request) {
	if a.metadataOff(w) {
		return
	}
	lib, p, status, msg := a.authorizedPath(r)
	if status != 0 {
		writeError(w, status, msg)
		return
	}
	var req struct {
		URL          string  `json:"url"`
		CoverVersion *string `json:"cover_version"`
	}
	if err := decodeJSON(r, &req, 0); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	ctx := r.Context()
	// The book first: no fetch for a path that holds none, or whose cover
	// changed since the proposal (checked again with the write).
	book, err := a.cat.GetBookByPath(ctx, lib.ID, p)
	if err == nil && req.CoverVersion != nil && book.CoverVersion != *req.CoverVersion {
		err = catalog.ErrCoverSuperseded
	}
	if err != nil {
		a.writeBookError(w, err, "load book for cover failed", "could not save the cover", "library", lib.ID, "path", p)
		return
	}
	data, err := a.communityCover(ctx, req.URL)
	switch {
	case errors.Is(err, meta.ErrCoverURL):
		writeError(w, http.StatusBadRequest, "url must be an absolute http(s) URL")
		return
	case err != nil && !errors.Is(err, catalog.ErrCoverTooLarge) && !errors.Is(err, catalog.ErrUnsupportedImage):
		if ctx.Err() == nil {
			a.log.Warn("fetch community cover failed", "err", err, "url", req.URL)
		}
		writeErrorCode(w, http.StatusBadGateway, codeCoverUnavailable, "could not fetch the cover")
		return
	}
	a.saveCustomCover(w, r, lib, p, data, err, catalog.SourceCommunity, req.CoverVersion)
}

// communityCover fetches a community cover as it may be kept (keepableCover):
// meta.ErrCoverURL for a URL that isn't one, catalog.ErrCoverTooLarge /
// ErrUnsupportedImage for an image that can't be kept, else the fetch's failure.
func (a *API) communityCover(ctx context.Context, rawURL string) ([]byte, error) {
	data, err := a.fetchCover(ctx, rawURL, maxCommunityCoverBytes)
	switch {
	case errors.Is(err, media.ErrImageTooLarge):
		return nil, catalog.ErrCoverTooLarge
	case err != nil:
		return nil, err
	}
	return a.keepableCover(ctx, data, rawURL)
}

// saveMatchCover keeps a community cover as a book's custom cover for a bulk match
// run (matchrun.CoverSaver): the match dialog's cover tick without the request,
// written only while the book is still as expect says (catalog.SetCoverIf). The
// book first: no fetch for one that changed since the apply planned the cover.
func (a *API) saveMatchCover(ctx context.Context, libraryID int64, path, rawURL string, userID int64, expect catalog.CoverExpect) error {
	if err := a.cat.CoverExpected(ctx, libraryID, path, expect); err != nil {
		return err
	}
	data, err := a.communityCover(ctx, rawURL)
	if err != nil {
		return err
	}
	return a.cat.SetCoverIf(ctx, libraryID, path, data, userID, catalog.SourceCommunity, &expect)
}

// keepableCover is a fetched community cover as it may be kept: refused
// (catalog.ErrUnsupportedImage) when its header isn't an image's, too large
// (catalog.ErrCoverTooLarge) past media.MaxThumbnailSourcePixels, which a player
// showing it whole would have to decode (a small file can claim huge dimensions),
// re-encoded within storedCoverSide when it is larger than an upload may be
// (catalog.MaxCoverBytes), else as fetched. The re-encode is always one
// (media.StoredCoverJPEG): a JPEG already within storedCoverSide that a viewer
// draws from more than its pixels (CMYK, an orientation, a colour profile) would
// otherwise come back as the same too-large bytes.
func (a *API) keepableCover(ctx context.Context, data []byte, rawURL string) ([]byte, error) {
	cfg, _, err := media.DecodeImageConfig(data)
	if err != nil {
		a.logUndecodable("community cover header failed", err, "url", rawURL)
	}
	switch {
	case err != nil || cfg.Width <= 0 || cfg.Height <= 0:
		return nil, catalog.ErrUnsupportedImage
	case int64(cfg.Width)*int64(cfg.Height) > media.MaxThumbnailSourcePixels:
		return nil, catalog.ErrCoverTooLarge
	case len(data) <= catalog.MaxCoverBytes:
		return data, nil
	}
	jpg, err := a.decodeThumbnail(ctx, media.StoredCoverJPEG, data, storedCoverSide, "url", rawURL)
	if err == nil && (jpg == nil || len(jpg) > catalog.MaxCoverBytes) {
		// Still too large with its colour profile (a large one, or four CMYK
		// planes), or its profile could not be kept (one that inflates past what
		// a JPEG carries): kept without it rather than refused.
		jpg, err = a.decodeThumbnail(ctx, media.ThumbnailJPEG, data, storedCoverSide, "url", rawURL)
	}
	if err == nil && jpg == nil {
		err = catalog.ErrUnsupportedImage
	}
	return jpg, err
}

// handleMetaCover serves GET /libraries/{id}/meta/cover?path=&url=&size= (the
// `meta_covers` capability): a JPEG thumbnail of a community cover the book's
// /meta envelope hands out (a rail entry's or the recording's cover_url), so the
// player shows community covers from its own server. The web player's CSP takes
// images only from the server, and a listener's device never contacts a third
// party for them.
//
// It is not a general image proxy: url must be a cover the caller's own envelope
// for that book carries (meta.Enrichment.HandsOutCover over the cached envelope),
// and the book is scope-checked exactly like /meta. Only a thumbnail is served,
// re-encoded as JPEG, so the upstream's bytes and content type never reach the
// client. The fetch keeps FetchCover's guards (http(s), public addresses only,
// redirects re-checked, size and time bounds) and the thumbnail cache.
//
// Responses: 404 while metadata is off; 400 without url or with a size outside
// thumbSizes (an unset size is defaultThumbSize); 403/404 as /meta for the path;
// 404 `no such cover` when the book is unmatched or its envelope hands out no such
// URL; 502 when the envelope can't be had; 502 cover_unavailable when the image
// can't be fetched (or failed less than communityRetryAfter ago); 404 `no cover` when it isn't a usable image (not an image, too
// large); else 200 image/jpeg, ETag by size and URL (a match is a 304 without a
// fetch).
func (a *API) handleMetaCover(w http.ResponseWriter, r *http.Request) {
	if !a.metadataOn() {
		writeError(w, http.StatusNotFound, "metadata lookup not enabled")
		return
	}
	q := r.URL.Query()
	rawURL := q.Get("url")
	if rawURL == "" {
		writeError(w, http.StatusBadRequest, "url is required")
		return
	}
	size, ok := optThumbSize(w, q)
	if !ok {
		return
	}
	// The envelope /meta sent for this book, from the same lookup and cache: what
	// it hands out is all this route may fetch.
	_, _, _, env, lookupErr, ok := a.bookEnvelope(w, r)
	if !ok {
		return
	}
	if lookupErr != nil {
		writeLookupFailed(w)
		return
	}
	if !env.HandsOutCover(rawURL) { // nil (an unmatched book) hands out nothing
		writeError(w, http.StatusNotFound, "no such cover")
		return
	}
	a.serveCommunityCover(w, r, rawURL, size, coverCache)
}

// serveCommunityCover answers r with the community cover at rawURL as a size
// thumbnail, once the route has checked the caller may have it (/meta/cover,
// /me/upcoming/cover): a match of the ETag is a 304 without a fetch; else 502
// cover_unavailable when the image can't be fetched (or failed less than
// communityRetryAfter ago), 404 `no cover` when it is no usable image, or 200
// image/jpeg.
func (a *API) serveCommunityCover(w http.ResponseWriter, r *http.Request, rawURL string, size int, cacheControl string) {
	cond := conditional{etag: thumbETag("community", size, catalog.CoverVersion(rawURL)), cacheControl: cacheControl}
	a.serveRemoteThumbnail(w, r, cond, rawURL, func(ctx context.Context) ([]byte, error) {
		return a.communityThumbnail(ctx, rawURL, size, false)
	})
}

// serveRemoteThumbnail answers r with thumb's thumbnail of the image at rawURL
// under cond, as serveCommunityCover says (a person's portrait too).
func (a *API) serveRemoteThumbnail(w http.ResponseWriter, r *http.Request, cond conditional, rawURL string,
	thumb func(context.Context) ([]byte, error)) {
	if cond.notModified(w, r) {
		return
	}
	jpg, err := thumb(r.Context())
	switch {
	case err != nil:
		// Logged once per failure: the asks that follow within communityRetryAfter
		// are errCoverFailedRecently, and a request that gave up is no failure.
		if r.Context().Err() == nil && !errors.Is(err, errCoverFailedRecently) {
			a.log.Info("fetch community cover failed", "err", err, "url", rawURL)
		}
		writeErrorCode(w, http.StatusBadGateway, codeCoverUnavailable, "could not fetch the cover")
	case jpg == nil:
		writeError(w, http.StatusNotFound, "no cover")
	default:
		cond.serve(w, r, "image/jpeg", jpg)
	}
}
