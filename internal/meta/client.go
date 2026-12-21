// Package meta resolves a book's asin/isbn against the community metadata API
// (metaserve, meta.audiosilo.app) and composes a server-side enrichment envelope
// for the player. The lookup is server-side by design: one cached seam, and a
// self-hosted admin can disable all outbound calls with a single config key
// (internal/config.MetadataConfig). This package holds the business logic; the
// api package stays transport-only.
package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// ErrNotFound is returned when the upstream lookup has no match for the given
// asin/isbn (a 404 from metaserve's /lookup). The api handler maps it to a
// 200 {"matched": false} response.
var ErrNotFound = errors.New("meta: not found")

// errLocalNotFound is a 404 the local copy answered (mirror mode, the
// fallbackTransport's localAnswerHeader): ErrNotFound to every caller
// (errors.Is), and to keepStored the copy's own "no match", which never replaces
// a stored answer the way the remote service's does.
var errLocalNotFound = fmt.Errorf("%w (the local copy)", ErrNotFound)

// clientTimeout bounds a single upstream HTTP request. Kept short so a slow or
// unreachable metadata service degrades to a fast 502 rather than tying up the
// per-request timeout budget.
const clientTimeout = 5 * time.Second

// maxIdleConnsPerHost is how many connections to the service stay open between
// requests, enough for a bulk run's workers: over HTTP/1.1 the default of two would
// close most of them after each answer (HTTP/2 multiplexes one, so it never comes up).
const maxIdleConnsPerHost = 16

// maxDrain bounds what is read of an answer past what was wanted, so its connection
// can be reused. Anything longer costs a new connection rather than a wait.
const maxDrain = 64 << 10

// client is a thin read-only HTTP client for the metaserve JSON API. It GETs and
// decodes the small set of endpoints the enrichment composition needs.
type client struct {
	baseURL string // no trailing slash; API is served under <baseURL>/api/v1
	http    *http.Client
	// sleep waits d or until ctx is done (its error then); a test records the
	// waits instead.
	sleep func(ctx context.Context, d time.Duration) error
}

// newClient builds a client for the given metaserve base URL. baseURL is
// expected already trimmed of a trailing slash (NewService does the trim). Its
// connections are its own: on http.DefaultTransport, anything in the process
// calling CloseIdleConnections (every httptest.Server's Close) can fail a request whose answer has just arrived, which
// net/http doesn't retry and a lookup would report as an outage.
func newClient(baseURL string) *client {
	return &client{
		baseURL: baseURL,
		http:    &http.Client{Timeout: clientTimeout, Transport: pacedTransport{base: ownTransport(http.DefaultTransport)}},
		sleep:   sleepCtx,
	}
}

// ownTransport is base's settings (proxy, TLS, timeouts) on connections of their
// own, keeping maxIdleConnsPerHost of them. A base that isn't a plain
// *http.Transport, a round tripper the program embedding the server put in
// http.DefaultTransport, has nothing to copy and stays what the client sends
// through.
func ownTransport(base http.RoundTripper) http.RoundTripper {
	if t, ok := base.(*http.Transport); ok {
		t = t.Clone()
		t.MaxIdleConnsPerHost = maxIdleConnsPerHost
		return t
	}
	return base
}

// A 429 (metaserve's per-client rate limit, audiosilo-meta#2749) is waited out
// and asked again, rateLimitRetries times at most, each wait its Retry-After
// capped at maxRetryAfter (defaultRetryAfter when it gives none), so a burst a
// bulk match makes slows down instead of failing books (server#247). A wait the
// caller's deadline would cut short isn't started; a bulk run's budget has no
// deadline and stops its clock for the wait (withBudget, server#447). A bulk run
// (a Pacer in the context) waits out a 503 the same way: metaserve answers one
// past a match's budget, and books failing in a row stop a run. Anyone else's 503 is the outage it reports at
// once: an admin or a listener is waiting on the answer.
const (
	rateLimitRetries  = 3
	maxRetryAfter     = 10 * time.Second
	defaultRetryAfter = time.Second
)

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// getJSON fetches path (relative to the API root) and decodes the JSON body into
// out. A 404 becomes ErrNotFound (errLocalNotFound when the local copy answered
// it); a 429, and for a bulk run a 503, is waited out and retried
// (rateLimitRetries); any other non-2xx (or transport failure, or a 429 or 503 still
// there after the retries) is a plain error the caller treats as an upstream outage.
func (c *client) getJSON(ctx context.Context, path string, out any) error {
	for attempt := 0; ; attempt++ {
		wait, err := c.getJSONOnce(ctx, path, out)
		if wait == 0 || attempt == rateLimitRetries {
			return err
		}
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) < wait {
			return err
		}
		if p := pacerOf(ctx); p != nil {
			p.noteWait(err, wait)
		}
		// In a bulk run the wait is the run's, not the book's (withBudget).
		release := holdBudgets(ctx)
		slept := c.sleep(ctx, wait)
		release()
		if slept != nil {
			return err
		}
	}
}

// retryAfter is how long a 429 or 503 asks to wait (Retry-After in seconds or as a
// date), within (0, maxRetryAfter].
func retryAfter(h string, now time.Time) time.Duration {
	d := defaultRetryAfter
	if secs, err := strconv.Atoi(h); err == nil && secs >= 0 {
		// Capped before it is multiplied, which a huge value would overflow.
		d = time.Duration(min(secs, int(maxRetryAfter/time.Second))) * time.Second
	} else if at, err := http.ParseTime(h); err == nil {
		d = at.Sub(now)
	}
	return min(max(d, 100*time.Millisecond), maxRetryAfter)
}

// getJSONOnce is one request of getJSON; wait is how long an answer it waits out asks
// to wait before asking again (0 for any other answer). Whatever the answer, its body
// is read to the end, up to maxDrain, as a connection is only reused from there (the
// JSON decoder stops at the value's end, an error's body isn't read at all).
func (c *client) getJSONOnce(ctx context.Context, path string, out any) (wait time.Duration, _ error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrain))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode == http.StatusServiceUnavailable && pacerOf(ctx) != nil) {
		return retryAfter(resp.Header.Get("Retry-After"), time.Now()), &statusError{code: resp.StatusCode, path: path}
	}
	return 0, decodeAnswer(resp, path, out)
}

// decodeAnswer is getJSON's reading of an answer it doesn't wait out.
func decodeAnswer(resp *http.Response, path string, out any) error {
	if resp.StatusCode == http.StatusNotFound {
		if resp.Header.Get(localAnswerHeader) != "" {
			return errLocalNotFound
		}
		return ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &statusError{code: resp.StatusCode, path: path}
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("meta: decode %s: %w", path, err)
	}
	return nil
}

// statusError is an upstream answer outside 2xx other than a 404.
type statusError struct {
	code int
	path string
}

func (e *statusError) Error() string {
	if e.code == http.StatusTooManyRequests {
		return fmt.Sprintf("meta: rate limited (status 429) for %s", e.path)
	}
	return fmt.Sprintf("meta: upstream status %d for %s", e.code, e.path)
}

// lookup resolves an asin (preferred) or isbn to a work id + recording id via
// GET /api/v1/lookup. Returns ErrNotFound when there is no match.
func (c *client) lookup(ctx context.Context, asin, isbn string) (*upstreamLookup, error) {
	q := url.Values{}
	switch {
	case asin != "":
		q.Set("asin", asin)
	case isbn != "":
		q.Set("isbn", isbn)
	default:
		return nil, ErrNotFound
	}
	return c.lookupQuery(ctx, q)
}

// lookupLibrivox resolves a LibriVox project id to the work and the recording
// that IS that project via GET /api/v1/lookup?librivox_id= (asked alone: beside
// an asin or isbn metaserve looks those up instead). Returns ErrNotFound when
// there is no such project (and for an id that isn't one).
func (c *client) lookupLibrivox(ctx context.Context, id int) (*upstreamLookup, error) {
	if id <= 0 {
		return nil, ErrNotFound
	}
	q := url.Values{}
	q.Set("librivox_id", strconv.Itoa(id))
	return c.lookupQuery(ctx, q)
}

// lookupQuery is one GET /api/v1/lookup with the query q.
func (c *client) lookupQuery(ctx context.Context, q url.Values) (*upstreamLookup, error) {
	var out upstreamLookup
	if err := c.getJSON(ctx, "/api/v1/lookup?"+q.Encode(), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// work fetches the full work document via GET /api/v1/works/{id}.
func (c *client) work(ctx context.Context, id string) (*upstreamWorkDetail, error) {
	var out upstreamWorkDetail
	if err := c.getJSON(ctx, "/api/v1/works/"+url.PathEscape(id), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// searchFilter narrows a work search: Source to the works with a recording from
// that source ("librivox"), Lang to a language tag ("en", "pt-br"); "" for
// none. metaserve answers an unknown source or a malformed tag with a 400, so
// the caller checks both first.
type searchFilter struct {
	Source string
	Lang   string
}

// searchWorks runs a ranked full-text work search via GET /api/v1/works/search,
// narrowed by f.
func (c *client) searchWorks(ctx context.Context, q string, limit int, f searchFilter) (*upstreamSearch, error) {
	v := url.Values{}
	v.Set("q", q)
	v.Set("limit", strconv.Itoa(limit))
	if f.Source != "" {
		v.Set("source", f.Source)
	}
	if f.Lang != "" {
		v.Set("lang", f.Lang)
	}
	var out upstreamSearch
	if err := c.getJSON(ctx, "/api/v1/works/search?"+v.Encode(), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// errNoMatchResults is a works/match 200 that is not a match answer: no
// "results" member at all. A metaserve cannot send one, so it is something else
// answering for it, and the caller falls back as it does for a 404.
var errNoMatchResults = errors.New("meta: works/match answered without results")

// matchWorks runs metaserve's structured match via GET /api/v1/works/match. An
// older metaserve has no such route and answers 404 (ErrNotFound, through
// works/{id} reading "match" as an id); see routeMissing.
func (c *client) matchWorks(ctx context.Context, v url.Values) ([]upstreamMatchResult, error) {
	var out struct {
		// Raw, so a body WITHOUT the member (nil) is told apart from an empty
		// answer, "[]" or "null" alike.
		Results json.RawMessage `json:"results"`
	}
	if err := c.getJSON(ctx, "/api/v1/works/match?"+v.Encode(), &out); err != nil {
		return nil, err
	}
	if out.Results == nil {
		return nil, errNoMatchResults
	}
	var results []upstreamMatchResult
	if err := json.Unmarshal(out.Results, &results); err != nil {
		return nil, fmt.Errorf("meta: decode works/match results: %w", err)
	}
	return results, nil
}

// series fetches an ordered series rail via GET /api/v1/series/{id}.
func (c *client) series(ctx context.Context, id string) (*upstreamSeriesDetail, error) {
	var out upstreamSeriesDetail
	if err := c.getJSON(ctx, "/api/v1/series/"+url.PathEscape(id), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// recordingChapters fetches a recording's chapter list via GET
// /api/v1/works/{id}/recordings/{rid}/chapters. metaserve answers an unknown work
// or recording with an empty list, and an older metaserve without the route with
// a 404 (ErrNotFound).
func (c *client) recordingChapters(ctx context.Context, workID, recordingID string) ([]Chapter, error) {
	var out struct {
		Chapters []Chapter `json:"chapters"`
	}
	if err := c.getJSON(ctx, "/api/v1/works/"+url.PathEscape(workID)+"/recordings/"+url.PathEscape(recordingID)+"/chapters", &out); err != nil {
		return nil, err
	}
	return out.Chapters, nil
}

// ---- upstream shapes (mirror metaserve's internal/serve JSON exactly) --------

type upstreamPersonRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// upstreamSeriesRef is one of a work's series memberships. OrderingOf is set
// (artifact schema_version 7) only when the series is a VARIANT reading order -
// a chronological or recommended listing - of another series, and names that
// primary. A pre-v7 metaserve never sends it, which is what keeps the rail
// grouping in seriesRails exactly today's behaviour against an older upstream.
type upstreamSeriesRef struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Position   string `json:"position"`
	OrderingOf string `json:"ordering_of,omitempty"`
}

type upstreamWorkCard struct {
	ID       string              `json:"id"`
	Title    string              `json:"title"`
	Authors  []upstreamPersonRef `json:"authors"`
	CoverURL *string             `json:"cover_url"`
	// ReleaseDate is the earliest release date across the work's recordings
	// (YYYY, YYYY-MM or YYYY-MM-DD, the precision stated), omitted when none
	// states one; AddedAt when the catalogue learned of the work.
	ReleaseDate string  `json:"release_date,omitempty"`
	AddedAt     *string `json:"added_at"`
}

type upstreamLookup struct {
	Work        *upstreamWorkCard `json:"work"`
	RecordingID string            `json:"recording_id"`
}

type upstreamRecording struct {
	ID          string              `json:"id"`
	Narrators   []upstreamPersonRef `json:"narrators"`
	Abridged    bool                `json:"abridged"`
	RuntimeMin  int                 `json:"runtime_min"`
	ReleaseDate string              `json:"release_date"`
	Publisher   string              `json:"publisher"`
	CoverURL    string              `json:"cover_url"`
	// ChapterCount is the recording's chapter count, 0 when upstream does not
	// know it.
	ChapterCount int            `json:"chapter_count"`
	ASIN         []upstreamASIN `json:"asin"`
	ISBN         []string       `json:"isbn"`
	// LibrivoxID is the LibriVox project id this recording IS, omitted (0) on
	// every other recording, and Links where it is published (pkg/query
	// RecordingDetail). Links is omitted when a recording states none, but is
	// not LibriVox's alone (a store recording's carries its product page), so
	// only LibrivoxID says a recording is a LibriVox one.
	LibrivoxID int                    `json:"librivox_id"`
	Links      upstreamRecordingLinks `json:"links"`
}

// upstreamRecordingLinks is the part of a recording's links the server reads:
// the LibriVox catalogue page and the zip of its files (model.RecordingLinks).
type upstreamRecordingLinks struct {
	Librivox string `json:"librivox"`
	Zip      string `json:"zip"`
}

// upstreamASIN is one of a recording's ASINs; Audible ASINs are per marketplace.
type upstreamASIN struct {
	Region string `json:"region"`
	ASIN   string `json:"asin"`
}

// upstreamSearch is GET works/search: ranked work hits, each a work card (the
// match reads only the id and cover and fetches the full document by id; the
// LibriVox search lists the card).
type upstreamSearch struct {
	Results []struct {
		ID          string              `json:"id"`
		Title       string              `json:"title"`
		Authors     []upstreamPersonRef `json:"authors"`
		Language    string              `json:"language"`
		ReleaseDate string              `json:"release_date"`
		CoverURL    *string             `json:"cover_url"`
	} `json:"results"`
}

// upstreamMatchResult is one GET works/match result, best first: a work card
// (only the id and cover are needed; the full document is fetched by id) with
// its score, reasons and the recording an identifier named. Work and SeriesFacts
// answer expand=work,lean, on the best result by Candidates' order alone (not always
// the first): GET works/{id} without the sidecars (an older metaserve, which does not
// read lean, sends the whole document), and factsOf's input by series id. A series
// with no entry is unknown; no Work (an older metaserve, its budget spent, a best
// under expand_min) means the details are to be fetched or the best dropped.
type upstreamMatchResult struct {
	ID          string                  `json:"id"`
	CoverURL    *string                 `json:"cover_url"`
	Score       int                     `json:"score"`
	RecordingID string                  `json:"recording_id"`
	Reasons     *MatchReasons           `json:"reasons"`
	Work        *upstreamWorkDetail     `json:"work"`
	SeriesFacts map[string]*seriesFacts `json:"series_facts"`
}

type upstreamPosition struct {
	Chapter int `json:"chapter"`
}

type upstreamCharacter struct {
	ID          string           `json:"id"`
	Name        string           `json:"name"`
	Aliases     []string         `json:"aliases"`
	Role        string           `json:"role"`
	Reveal      upstreamPosition `json:"reveal"`
	Description string           `json:"description"`
}

type upstreamRecap struct {
	Through upstreamPosition `json:"through"`
	Scope   string           `json:"scope"`
	Text    string           `json:"text"`
}

// upstreamRecapSummary is metaserve's per-work whole-book refresher: a short
// "in short" paragraph plus a plain statement of how the book ends. Both fields
// are optional upstream, and the object itself is omitted for works that have no
// summary sidecar (so a nil pointer is the normal case).
type upstreamRecapSummary struct {
	InShort string `json:"in_short"`
	Ending  string `json:"ending"`
}

// upstreamCommunityDescription is metaserve's CC BY-SA, spoiler-free work
// description (the works-community layer), named apart from the CC0 core
// `description` because the two carry different licenses. The object is omitted
// for a work without one, and its text is never empty when it is present.
type upstreamCommunityDescription struct {
	Text    string `json:"text"`
	License string `json:"license"`
}

// upstreamPositionScale is the scale a work's characters and recaps are numbered on;
// nil for a work that states none, and on a metaserve or a pkg/query that predates it.
type upstreamPositionScale struct {
	Length  int    `json:"length"`
	Unit    string `json:"unit"`
	Partial bool   `json:"partial"`
}

type upstreamWorkDetail struct {
	ID              string                `json:"id"`
	Title           string                `json:"title"`
	AlternateTitles []string              `json:"alternate_titles"`
	Subtitle        string                `json:"subtitle"`
	Authors         []upstreamPersonRef   `json:"authors"`
	Language        string                `json:"language"`
	FirstPublished  string                `json:"first_published"`
	Description     string                `json:"description"`
	Series          []upstreamSeriesRef   `json:"series"`
	Recordings      []upstreamRecording   `json:"recordings"`
	Characters      []upstreamCharacter   `json:"characters"`
	Recaps          []upstreamRecap       `json:"recaps"`
	RecapSummary    *upstreamRecapSummary `json:"recap_summary"`
	// CommunityDescription is the CC BY-SA description (see
	// upstreamCommunityDescription); nil for most works.
	CommunityDescription *upstreamCommunityDescription `json:"community_description"`
	PositionScale        *upstreamPositionScale        `json:"position_scale"`
}

type upstreamSeriesEntry struct {
	Position string            `json:"position"`
	Work     *upstreamWorkCard `json:"work"`
}

// upstreamSeriesOrdering is one member of an ordering FAMILY (a primary series
// plus every variant whose ordering_of names it). Ordering is the reading order
// that series states (publication / chronological / recommended), omitted when
// unstated.
type upstreamSeriesOrdering struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Ordering string `json:"ordering,omitempty"`
}

// upstreamSeriesTranslation is one end of a series' translation link.
type upstreamSeriesTranslation struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Language string `json:"language,omitempty"`
}

// upstreamSeriesDetail is GET series/{id}. Ordering, OrderingOf and Orderings
// arrive with artifact schema_version 7 and are absent before it. Orderings is
// the whole family - primary first, then the variants by id - served
// identically on every member, and omitted when the series has no variant.
type upstreamSeriesDetail struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Language is the series' DERIVED language (its members' plurality), absent
	// on a tie and before schema_version 7; TranslationOf the series it
	// translates. Both feed the series rules (seriesrules.go).
	Language      string                      `json:"language,omitempty"`
	TranslationOf []upstreamSeriesTranslation `json:"translation_of,omitempty"`
	Ordering      string                      `json:"ordering,omitempty"`
	OrderingOf    string                      `json:"ordering_of,omitempty"`
	Authors       []upstreamPersonRef         `json:"authors"`
	Works         []upstreamSeriesEntry       `json:"works"`
	Orderings     []upstreamSeriesOrdering    `json:"orderings,omitempty"`
}
