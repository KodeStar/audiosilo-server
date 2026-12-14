package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kodestar/audiosilo-server/internal/auth"
	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/config"
	"github.com/kodestar/audiosilo-server/internal/quota"
	"github.com/kodestar/audiosilo-server/internal/testwait"
)

// routeLimitEnv is a test env whose token buckets are frozen in time, so a test
// counts exactly the burst with no refill, plus a way to send a request from a
// chosen address. Every 429 it sees must carry Retry-After (checked at cleanup),
// so each refusal path the tests below reach is covered.
type routeLimitEnv struct {
	*testEnv
	h   http.Handler
	now func() time.Time

	mu        sync.Mutex
	noRetryAt []string // "METHOD path" of each 429 sent without Retry-After
}

func newRouteLimitEnv(t *testing.T) *routeLimitEnv {
	t.Helper()
	e := newTestEnv(t)
	now := time.Now()
	clock := func() time.Time { return now }
	e.api.initRateLimits(clock)
	re := &routeLimitEnv{testEnv: e, h: e.api.Handler(), now: clock}
	t.Cleanup(func() {
		re.mu.Lock()
		defer re.mu.Unlock()
		if len(re.noRetryAt) > 0 {
			t.Errorf("429 without Retry-After: %v", re.noRetryAt)
		}
	})
	return re
}

// serve sends a request from ip (with a bearer token when tok is set) and
// returns the status.
func (e *routeLimitEnv) serve(ip, method, path, tok, body string) int {
	return e.record(ip, method, path, tok, body).Code
}

// record is serve returning the whole response.
func (e *routeLimitEnv) record(ip, method, path, tok, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = ip + ":1234"
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if rec.Code == http.StatusTooManyRequests && rec.Header().Get("Retry-After") == "" {
		e.mu.Lock()
		e.noRetryAt = append(e.noRetryAt, method+" "+path)
		e.mu.Unlock()
	}
	return rec
}

func (e *routeLimitEnv) get(ip, path, tok string) int { return e.serve(ip, "GET", path, tok, "") }

func (e *routeLimitEnv) post(ip, path, body string) int { return e.serve(ip, "POST", path, "", body) }

func (e *routeLimitEnv) session(t *testing.T) string {
	t.Helper()
	tok, err := e.auth.IssueToken(context.Background(), e.adminID, auth.KindSession, "t", 0)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// mediaURL is a media GET authenticated the way a browser <img>/<audio> does it.
func mediaURL(libID int64, kind, path, tok string) string {
	return "/api/v1/libraries/" + strconv.FormatInt(libID, 10) + "/" + kind +
		"?path=" + escape(path) + "&token=" + escape(tok)
}

// The general limit leaves out the static files the web package serves: a cold
// console page loads more chunks than the burst, and none of them may be refused
// or use up the budget its API calls need. Everything else is still limited.
func TestRateLimitSkipsStaticFiles(t *testing.T) {
	t.Parallel()
	e := newRouteLimitEnv(t)
	const ip = "192.0.2.9"
	for i := range 250 {
		for _, path := range []string{"/admin/assets/chunk.js", "/"} {
			if code := e.get(ip, path, ""); code == http.StatusTooManyRequests {
				t.Fatalf("static request %d (%s) was rate limited", i, path)
			}
		}
	}
	if code := e.get(ip, "/api/v1/server", ""); code == http.StatusTooManyRequests {
		t.Fatal("static requests used up the API's budget")
	}
	// Anything not a static file is limited, outside /api/ too (the setup page
	// reads the database; an unknown path is the catch-all's 404), but /healthz
	// (TestRateLimitSkipsHealthz). Each from its own address, so each path has to
	// spend the burst itself.
	for i, path := range []string{"/api/v1/server", "/setup", "/wp-login.php"} {
		ip := "198.51.100." + strconv.Itoa(i+1)
		limited := false
		for range 250 {
			if e.get(ip, path, "") == http.StatusTooManyRequests {
				limited = true
				break
			}
		}
		if !limited {
			t.Fatalf("%s is no longer rate limited", path)
		}
	}
}

// A cover grid is one request per cover: a burst well past the general budget,
// from one address with a valid token, is never refused, and spends none of the
// general budget the same address's API calls need.
func TestRateLimitMediaBurstAllowed(t *testing.T) {
	t.Parallel()
	e := newRouteLimitEnv(t)
	libID, _ := seedCovers(t, e.testEnv)
	tok := e.session(t)
	const ip = "192.0.2.10"
	for i := range 300 {
		if code := e.get(ip, mediaURL(libID, "cover", "Sidecar", tok), ""); code != http.StatusOK {
			t.Fatalf("cover %d = %d, want 200", i, code)
		}
	}
	for i := range 5 {
		if code := e.get(ip, mediaURL(libID, "stream", "Sidecar/book.m4b", tok), ""); code == http.StatusTooManyRequests {
			t.Fatalf("stream %d was rate limited", i)
		}
	}
	// The address's whole general budget is left: a call that spends from it
	// (no token, so it is limited by address) succeeds burst times.
	for i := range 200 {
		if code := e.get(ip, "/api/v1/server", ""); code != http.StatusOK {
			t.Fatalf("API call %d after the media burst = %d, want 200", i, code)
		}
	}
}

// Media without a valid token is bounded like the general API: every failure
// spends from the address's general bucket, and once it is empty the address's
// media is refused before any token lookup, valid token or not. Another address
// is unaffected.
func TestRateLimitUnauthenticatedMediaBounded(t *testing.T) {
	t.Parallel()
	e := newRouteLimitEnv(t)
	libID, _ := seedCovers(t, e.testEnv)
	tok := e.session(t)

	for _, tc := range []struct{ name, ip, token string }{
		{"bad token", "192.0.2.20", "not-a-token"},
		{"no token", "192.0.2.21", ""},
	} {
		path := mediaURL(libID, "cover", "Sidecar", tc.token)
		for i := range 200 {
			if code := e.get(tc.ip, path, ""); code != http.StatusUnauthorized {
				t.Fatalf("%s: request %d = %d, want 401", tc.name, i, code)
			}
		}
		if code := e.get(tc.ip, path, ""); code != http.StatusTooManyRequests {
			t.Fatalf("%s: request past the burst = %d, want 429", tc.name, code)
		}
		if code := e.get(tc.ip, mediaURL(libID, "cover", "Sidecar", tok), ""); code != http.StatusTooManyRequests {
			t.Fatalf("%s: valid media from the throttled address = %d, want 429", tc.name, code)
		}
		if code := e.get(tc.ip, "/api/v1/server", ""); code != http.StatusTooManyRequests {
			t.Fatalf("%s: API from the throttled address = %d, want 429", tc.name, code)
		}
	}
	if code := e.get("192.0.2.22", mediaURL(libID, "cover", "Sidecar", tok), ""); code != http.StatusOK {
		t.Fatalf("media from another address = %d, want 200", code)
	}
}

// A ?path= over the cap is refused before any credential check (capPathQuery),
// on an authenticated route and on media alike, and pays into the address's
// bucket as a failed authentication does: past the burst the address is
// refused (429), never answered for free.
func TestRateLimitOverLongPathBounded(t *testing.T) {
	t.Parallel()
	e := newRouteLimitEnv(t)
	over := strings.Repeat("a", catalog.MaxPathBytes+1)
	for i, path := range []string{
		"/api/v1/libraries/1/item?path=" + escape(over),
		mediaURL(1, "stream", over, ""),
		"/api/v1/bridge/libraries/1/book?path=" + escape(over),
	} {
		ip := "192.0.2." + strconv.Itoa(40+i)
		for n := range 200 {
			if code := e.get(ip, path, ""); code != http.StatusBadRequest {
				t.Fatalf("%.40s: request %d = %d, want 400", path, n, code)
			}
		}
		if code := e.get(ip, path, ""); code != http.StatusTooManyRequests {
			t.Fatalf("%.40s: request past the burst = %d, want 429", path, code)
		}
	}
}

// Authenticated media has a bucket per credential: one token past it is refused,
// while another token from the same address keeps its own.
func TestRateLimitMediaPerCredential(t *testing.T) {
	t.Parallel()
	e := newRouteLimitEnv(t)
	e.api.mediaLimiter = quota.PerSecond(config.DefaultMediaRateLimit.Rate, 3, e.now)
	libID, _ := seedCovers(t, e.testEnv)
	first, second := e.session(t), e.session(t)
	const ip = "192.0.2.30"

	for i := range 3 {
		if code := e.get(ip, mediaURL(libID, "cover", "Sidecar", first), ""); code != http.StatusOK {
			t.Fatalf("cover %d = %d, want 200", i, code)
		}
	}
	if code := e.get(ip, mediaURL(libID, "cover", "Sidecar", first), ""); code != http.StatusTooManyRequests {
		t.Fatalf("cover past the credential's burst = %d, want 429", code)
	}
	if code := e.get(ip, mediaURL(libID, "cover", "Sidecar", second), ""); code != http.StatusOK {
		t.Fatalf("another credential from the same address = %d, want 200", code)
	}
}

// A request its credential's media bucket refuses has already cost a token
// lookup, so it pays into the address's general bucket: a client hammering past
// its media budget soon has its address refused before any lookup, while another
// address is unaffected.
func TestRateLimitMediaPastBudgetBounded(t *testing.T) {
	t.Parallel()
	e := newRouteLimitEnv(t)
	e.api.mediaLimiter = quota.PerSecond(config.DefaultMediaRateLimit.Rate, 3, e.now)
	libID, _ := seedCovers(t, e.testEnv)
	tok := e.session(t)
	const ip = "192.0.2.35"
	cover := mediaURL(libID, "cover", "Sidecar", tok)

	for i := range 3 {
		if code := e.get(ip, cover, ""); code != http.StatusOK {
			t.Fatalf("cover %d = %d, want 200", i, code)
		}
	}
	for i := range 200 {
		if code := e.get(ip, cover, ""); code != http.StatusTooManyRequests {
			t.Fatalf("cover %d past the credential's burst = %d, want 429", i, code)
		}
	}
	if code := e.get(ip, "/api/v1/me", tok); code != http.StatusTooManyRequests {
		t.Fatalf("API from an address that went past its media budget = %d, want 429", code)
	}
	if code := e.get("192.0.2.36", "/api/v1/me", tok); code != http.StatusOK {
		t.Fatalf("API from another address = %d, want 200", code)
	}
}

// A request nobody has authenticated has the general burst of 200 per address,
// then is refused; another address has its own bucket.
func TestRateLimitGeneralBurst(t *testing.T) {
	t.Parallel()
	e := newRouteLimitEnv(t)
	const ip = "192.0.2.40"
	for i := range 200 {
		if code := e.get(ip, "/api/v1/server", ""); code != http.StatusOK {
			t.Fatalf("API call %d = %d, want 200", i, code)
		}
	}
	for range 10 {
		if code := e.get(ip, "/api/v1/server", ""); code != http.StatusTooManyRequests {
			t.Fatalf("API call past the burst = %d, want 429", code)
		}
	}
	if code := e.get("192.0.2.41", "/api/v1/server", ""); code != http.StatusOK {
		t.Fatalf("API call from another address = %d, want 200", code)
	}
}

// Replay a conservative per-show mix from the 1,000-show backlog, one show
// every 50 ms: 1,240 requests a second, six times the busiest second logged.
// The endpoint handlers are stubs so claims never wait and rescans never touch
// disk. Every call must authenticate and reach its handler.
func TestRateLimitBridgePodcastBacklog(t *testing.T) {
	t.Parallel()
	e := newRouteLimitEnv(t)
	now := time.Now()
	e.api.bridgeLimiter = quota.PerSecond(bridgeRate, bridgeBurst, func() time.Time { return now })
	token := pairTestBridge(t, e.testEnv)
	mix := []struct {
		method, path string
		perShow      int
	}{
		{"PUT", "/api/v1/bridge/status", 1},
		{"GET", bridgeClaimPath, 10},
		{"PATCH", "/api/v1/bridge/jobs/1", 40}, // progress, lease confirmations and finishes
		{"POST", "/api/v1/bridge/rescan", 5},   // index the show's feed.json
		{"GET", "/api/v1/bridge/libraries/1/podcasts/retention", 1},
		{"POST", "/api/v1/bridge/libraries/1/podcasts/retention/check", 4},
		{"GET", "/api/v1/bridge/libraries/1/marker", 1},
	}
	mux := http.NewServeMux()
	for _, route := range mix {
		mux.Handle(route.method+" "+route.path, e.api.requireBridge(func(w http.ResponseWriter, r *http.Request) {
			if cred := credentialFrom(r.Context()); cred.Kind != auth.KindBridge {
				t.Fatalf("handler received credential of kind %q", cred.Kind)
			}
			w.WriteHeader(http.StatusNoContent)
		}))
	}
	e.h = e.api.rateLimit(mux, mux)
	for show := range 1000 {
		now = now.Add(50 * time.Millisecond)
		for _, route := range mix {
			for range route.perShow {
				if code := e.serve("192.0.2.50", route.method, route.path, token, ""); code != http.StatusNoContent {
					t.Fatalf("show %d: %s %s = %d, want 204", show+1, route.method, route.path, code)
				}
			}
		}
	}
}

func TestRateLimitBridgeRoutesOwnBucket(t *testing.T) {
	t.Parallel()
	e := newRouteLimitEnv(t)
	e.api.ipLimiter = quota.PerSecond(config.DefaultAddressRateLimit.Rate, 2, e.now)
	e.api.bridgeLimiter = quota.PerSecond(bridgeRate, 2, e.now)
	const players, other = "192.0.2.50", "192.0.2.51"
	const users = "/api/v1/bridge/users"
	tok := pairTestBridge(t, e.testEnv)
	for range 2 {
		if code := e.get(players, "/api/v1/server", ""); code != http.StatusOK {
			t.Fatalf("API call within the burst = %d, want 200", code)
		}
	}
	if code := e.get(players, "/api/v1/server", ""); code != http.StatusTooManyRequests {
		t.Fatalf("API call past the burst = %d, want 429", code)
	}
	for i := range 2 {
		if code := e.get(players, users, tok); code != http.StatusOK {
			t.Fatalf("Bridge call %d with the players' bucket spent = %d, want 200", i, code)
		}
	}
	if code := e.get(other, users, tok); code != http.StatusTooManyRequests {
		t.Fatalf("spent token from another address = %d, want 429", code)
	}
	for range 2 {
		if code := e.get(other, "/api/v1/server", ""); code != http.StatusOK {
			t.Fatalf("API call with the Bridge's bucket spent = %d, want 200", code)
		}
	}

	// Exchanging a new pairing code replaces the token. The new credential
	// starts with its full burst on the very same (still throttled) address.
	next := pairTestBridge(t, e.testEnv)
	for range 2 {
		if code := e.get(players, users, next); code != http.StatusOK {
			t.Fatalf("replacement Bridge token = %d, want 200", code)
		}
	}
	if code := e.get(players, users, next); code != http.StatusTooManyRequests {
		t.Fatalf("replacement token past its burst = %d, want 429", code)
	}
	if code := e.get("192.0.2.52", users, tok); code != http.StatusUnauthorized {
		t.Fatalf("replaced token = %d, want 401", code)
	}
}

func TestRateLimitBridgeRefusedTokenPaysTheAddress(t *testing.T) {
	t.Parallel()
	e := newRouteLimitEnv(t)
	const ip, other = "192.0.2.60", "192.0.2.61"
	const users = "/api/v1/bridge/users"
	tok := pairTestBridge(t, e.testEnv)
	session := e.session(t)
	badTokens := []string{"", session, "wrong"}
	for i := range 200 {
		bad := badTokens[i%len(badTokens)]
		if code := e.get(ip, users, bad); code != http.StatusUnauthorized {
			t.Fatalf("refused Bridge token %d = %d, want 401", i, code)
		}
	}
	for _, bad := range []string{"", "another-wrong-token", session} {
		if code := e.get(ip, users, bad); code != http.StatusTooManyRequests {
			t.Fatalf("invalid credential from the spent address = %d, want 429", code)
		}
	}
	if code := e.get(ip, "/api/v1/server", ""); code != http.StatusTooManyRequests {
		t.Fatalf("API call after refused Bridge tokens = %d, want 429", code)
	}
	if code := e.serve(ip, "POST", "/api/v1/bridge/pair", tok, "{}"); code != http.StatusTooManyRequests {
		t.Fatalf("pairing from the spent address = %d, want 429", code)
	}
	if code := e.get(ip, users, tok); code != http.StatusOK {
		t.Fatalf("first call from paired Bridge behind the spent address = %d, want 200", code)
	}
	if code := e.get(other, users, tok); code != http.StatusOK {
		t.Fatalf("paired request from a fresh address = %d, want 200", code)
	}
	for range 200 {
		if code := e.get(other, users, "wrong"); code != http.StatusUnauthorized {
			t.Fatalf("refused token within the fresh address's burst = %d, want 401", code)
		}
	}
	if code := e.get(other, users, "wrong"); code != http.StatusTooManyRequests {
		t.Fatalf("refused token past the fresh address's burst = %d, want 429", code)
	}
}

// A token the check couldn't finish (here the snapshot's read on a cancelled
// request, which leaves the snapshot cold, so rateLimit lets every guess
// through) is a 503 that still spends from the address: past its burst the
// address is refused, never answered for free.
func TestRateLimitBridgeUncheckedTokenPaysTheAddress(t *testing.T) {
	t.Parallel()
	e := newRouteLimitEnv(t)
	e.api.ipLimiter = quota.PerSecond(config.DefaultAddressRateLimit.Rate, 3, e.now)
	const users = "/api/v1/bridge/users"
	mux := http.NewServeMux()
	mux.Handle("GET "+users, e.api.requireBridge(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("an unchecked token reached the handler")
	}))
	e.h = e.api.rateLimit(mux, mux)
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	send := func() int {
		req := httptest.NewRequestWithContext(gone, http.MethodGet, users, nil)
		req.RemoteAddr = "192.0.2.70:1234"
		req.Header.Set("Authorization", "Bearer a-guess")
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, req)
		return rec.Code
	}
	for i := range 3 {
		if code := send(); code != http.StatusServiceUnavailable {
			t.Fatalf("unchecked token %d = %d, want 503", i, code)
		}
	}
	if code := send(); code != http.StatusTooManyRequests {
		t.Fatalf("unchecked token past the address's burst = %d, want 429", code)
	}
}

// The healthcheck asks from the loopback address, which an untrusted reverse
// proxy on the same host shares with everyone it forwards (server#217): with
// that address's bucket empty, every other public route is refused while
// /healthz (both forms, HEAD included) still answers, and spends nothing.
func TestRateLimitSkipsHealthz(t *testing.T) {
	t.Parallel()
	e := newRouteLimitEnv(t)
	const ip = "127.0.0.1"
	e.api.ipLimiter = quota.PerSecond(config.DefaultAddressRateLimit.Rate, 2, e.now)
	for range 2 {
		if code := e.get(ip, "/api/v1/server", ""); code != http.StatusOK {
			t.Fatalf("API call within the burst = %d, want 200", code)
		}
	}
	if code := e.get(ip, "/api/v1/server", ""); code != http.StatusTooManyRequests {
		t.Fatalf("API call with the address's bucket empty = %d, want 429", code)
	}
	for range 20 {
		for _, path := range []string{"/healthz", "/api/v1/healthz"} {
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				if code := e.serve(ip, method, path, "", ""); code != http.StatusOK {
					t.Fatalf("%s %s with the address's bucket empty = %d, want 200", method, path, code)
				}
			}
		}
	}
	if !e.api.ipLimiter.Ready("192.0.2.42") {
		t.Fatal("a fresh address is not ready")
	}
	for range 40 {
		_ = e.get("192.0.2.42", "/healthz", "")
	}
	if code := e.get("192.0.2.42", "/api/v1/server", ""); code != http.StatusOK {
		t.Fatalf("API call after 40 /healthz = %d, want 200: /healthz spent the bucket", code)
	}
}

// One /healthz probe answers every request within healthReuse of it, and the
// next one after that asks the database again: a database gone since reads 503.
func TestHealthProbeReused(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	if err := e.api.probeHealth(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.api.health.mu.Lock()
	first := e.api.health.at
	e.api.health.mu.Unlock()
	if err := e.api.probeHealth(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.api.health.mu.Lock()
	again := e.api.health.at
	e.api.health.at = time.Now().Add(-healthReuse) // past reuse: the next asks again
	e.api.health.mu.Unlock()
	if !again.Equal(first) {
		t.Fatal("a probe within healthReuse asked the database again")
	}
	if err := e.db.Close(); err != nil {
		t.Fatal(err)
	}
	resp, body := e.do(t, http.MethodGet, "/healthz", "", "")
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("/healthz with the database closed = %d %s, want 503", resp.StatusCode, body)
	}
}

// A /healthz caller waiting on another request's database probe leaves as soon
// as its own request ends (server#552), while the shared probe finishes and
// answers the callers still waiting; only one probe runs for them all.
func TestHealthProbeWaiterLeavesOnItsOwnContext(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	release := make(chan struct{})
	started := make(chan struct{}, 4)
	var pings int
	e.api.health.mu.Lock()
	e.api.health.ping = func(ctx context.Context) error {
		pings++ // under the flight: one at a time
		started <- struct{}{}
		<-release
		return nil
	}
	e.api.health.mu.Unlock()
	first := make(chan error, 1)
	go func() { first <- e.api.probeHealth(context.Background()) }()
	<-started
	gone, cancel := context.WithCancel(context.Background())
	left := make(chan error, 1)
	go func() { left <- e.api.probeHealth(gone) }()
	cancel()
	select {
	case err := <-left:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a caller that went away = %v, want its context's error", err)
		}
	case <-time.After(testwait.Scaled(5 * time.Second)):
		t.Fatal("a caller that went away still waits on the shared probe")
	}
	waiting := make(chan error, 1)
	go func() { waiting <- e.api.probeHealth(context.Background()) }()
	close(release)
	for _, ch := range []chan error{first, waiting} {
		if err := <-ch; err != nil {
			t.Fatalf("a caller of the shared probe = %v, want ok", err)
		}
	}
	e.api.health.mu.Lock()
	defer e.api.health.mu.Unlock()
	if pings != 1 || e.api.health.flight != nil {
		t.Fatalf("pings = %d, flight %v; want one probe, finished", pings, e.api.health.flight)
	}
}

// An authenticated request spends from its credential's bucket, not its
// address's (server#246): one address sending far more than the address burst
// with valid tokens (a household behind NAT, a grid loading a whole library) is
// never refused, two tokens from it have a bucket each, and the address's own
// budget is untouched.
func TestRateLimitAuthenticatedPerToken(t *testing.T) {
	t.Parallel()
	e := newRouteLimitEnv(t)
	first, second := e.session(t), e.session(t)
	const ip = "192.0.2.42"
	for i := range 1000 {
		tok := first
		if i%2 == 1 {
			tok = second
		}
		if code := e.get(ip, "/api/v1/me", tok); code != http.StatusOK {
			t.Fatalf("authenticated call %d = %d, want 200", i, code)
		}
	}
	for i := range 200 {
		if code := e.get(ip, "/api/v1/server", ""); code != http.StatusOK {
			t.Fatalf("unauthenticated call %d after the authenticated ones = %d, want 200", i, code)
		}
	}
	// An API key is a credential like a session.
	_, key := e.mintAPIKey(t, first, "script")
	for i := range 300 {
		if code := e.get("192.0.2.43", "/api/v1/me", key); code != http.StatusOK {
			t.Fatalf("API key call %d = %d, want 200", i, code)
		}
	}
}

// A demo account's session (anyone can mint one with POST /demo/session) spends
// from its address's bucket, as every request did before server#246: the 201st
// call from one address is refused, a fresh demo session there is no way round
// it, and the same demo session from another address is served.
func TestRateLimitDemoSessionByAddress(t *testing.T) {
	t.Parallel()
	e := newRouteLimitEnv(t)
	demo := func() string {
		_, tok := newUserWithSession(t, e.testEnv, "demo_"+strconv.FormatInt(time.Now().UnixNano(), 36), true)
		return tok
	}
	const ip = "192.0.2.60"
	first := demo()
	for i := range 200 {
		if code := e.get(ip, "/api/v1/me", first); code != http.StatusOK {
			t.Fatalf("demo call %d = %d, want 200", i, code)
		}
	}
	if code := e.get(ip, "/api/v1/me", first); code != http.StatusTooManyRequests {
		t.Fatalf("demo call past the address's burst = %d, want 429", code)
	}
	if code := e.get(ip, "/api/v1/me", demo()); code != http.StatusTooManyRequests {
		t.Fatalf("a new demo session from the spent address = %d, want 429", code)
	}
	if code := e.get(ip, "/api/v1/server", ""); code != http.StatusTooManyRequests {
		t.Fatalf("an unauthenticated call from the spent address = %d, want 429", code)
	}
	if code := e.get("192.0.2.61", "/api/v1/me", first); code != http.StatusOK {
		t.Fatalf("the demo session from another address = %d, want 200", code)
	}
}

// A demo account's media spends from its address's bucket too, like its API
// requests: a second demo session from the same address is no new media budget
// (denied, with the address's Retry-After), while another address is served and a
// normal user's media still spends from a bucket per credential, never from its
// address's (allowed).
func TestRateLimitDemoMediaByAddress(t *testing.T) {
	t.Parallel()
	e := newRouteLimitEnv(t)
	e.api.ipLimiter = quota.PerSecond(0.25, 4, e.now) // 4 s to the next token
	libID, _ := seedCovers(t, e.testEnv)
	cover := func(ip, tok string) (int, string) {
		rec := e.record(ip, "GET", mediaURL(libID, "cover", "Sidecar", tok), "", "")
		return rec.Code, rec.Header().Get("Retry-After")
	}

	const ip = "192.0.2.62"
	_, first := newUserWithSession(t, e.testEnv, "demo_media_a", true)
	_, second := newUserWithSession(t, e.testEnv, "demo_media_b", true)
	for i := range 4 {
		if code, _ := cover(ip, first); code == http.StatusTooManyRequests {
			t.Fatalf("demo cover %d within the address's burst = 429", i)
		}
	}
	if code, ra := cover(ip, first); code != http.StatusTooManyRequests || ra != "4" {
		t.Fatalf("demo cover past the address's burst = %d, Retry-After %q; want 429, 4", code, ra)
	}
	if code, ra := cover(ip, second); code != http.StatusTooManyRequests || ra != "4" {
		t.Fatalf("a second demo session's cover from the spent address = %d, Retry-After %q; want 429, 4", code, ra)
	}
	if code, _ := cover("192.0.2.63", second); code == http.StatusTooManyRequests {
		t.Fatal("the demo session's cover from another address = 429")
	}

	// A normal user's sessions spend from their media buckets, not the address's
	// four: well past that burst, neither is refused.
	const userIP = "192.0.2.64"
	a, b := e.session(t), e.session(t)
	for i := range 10 {
		for _, tok := range []string{a, b} {
			if code, _ := cover(userIP, tok); code != http.StatusOK {
				t.Fatalf("user cover %d = %d, want 200", i, code)
			}
		}
	}
}

// A demo request its address's bucket refuses after it passed Ready (a burst of
// requests looked up together) still pays into that bucket, as a credential
// bucket's refusal does: its token lookup was already done.
func TestAllowCredentialDemoRefusalPays(t *testing.T) {
	t.Parallel()
	e := newRouteLimitEnv(t)
	e.api.ipLimiter = quota.PerSecond(1, 1, e.now)
	ctx := withCredential(context.Background(), &auth.User{IsDemo: true}, auth.Credential{ID: 1})
	const ip = "192.0.2.65"
	e.api.ipLimiter.Charge(ip) // the bucket is spent: the next token is 1 s away
	if wait, ok := e.api.allowCredential(ctx, e.api.mediaLimiter, ip); ok || wait != 2*time.Second {
		t.Fatalf("refused demo request = %v, %v; want refused with a 2 s wait (the refusal paid)", wait, ok)
	}
}

// The routes that limit themselves (the authenticated API, media) refuse an
// address whose general bucket is empty in rateLimit already, before the timeout
// layer behind it runs; another address goes through.
func TestRateLimitRefusesSpentAddressFirst(t *testing.T) {
	t.Parallel()
	e := newRouteLimitEnv(t)
	tok := e.session(t)
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux := http.NewServeMux()
	mux.Handle("GET /api/v1/me", e.api.requireAuth(ok))
	mux.Handle("GET /api/v1/libraries/{id}/cover", e.api.requireBookMediaAuth(ok))
	reached := 0
	h := e.api.rateLimit(mux, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached++
		mux.ServeHTTP(w, r)
	}))
	send := func(ip, path string) int {
		req := httptest.NewRequest("GET", path, nil)
		req.RemoteAddr = ip + ":1234"
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	const spent = "192.0.2.70"
	for range 200 {
		e.api.ipLimiter.Allow(spent)
	}
	for _, path := range []string{"/api/v1/me", "/api/v1/libraries/1/cover?path=x"} {
		if code := send(spent, path); code != http.StatusTooManyRequests || reached != 0 {
			t.Fatalf("%s from a spent address = %d, %d passed on; want 429 before passing it on", path, code, reached)
		}
		if code := send("192.0.2.71", path); code != http.StatusNoContent || reached != 1 {
			t.Fatalf("%s from another address = %d, %d passed on; want 204, passed on", path, code, reached)
		}
		reached = 0
	}
}

// A credential past its own budget is refused while another from the same
// address carries on; each refusal has cost a lookup, so it pays into the
// address's bucket, and a client hammering on soon has its address refused
// before any lookup (another address unaffected).
func TestRateLimitTokenBudget(t *testing.T) {
	t.Parallel()
	e := newRouteLimitEnv(t)
	e.api.tokenLimiter = quota.PerSecond(config.DefaultTokenRateLimit.Rate, 5, e.now)
	first, second := e.session(t), e.session(t)
	const ip = "192.0.2.44"
	for i := range 5 {
		if code := e.get(ip, "/api/v1/me", first); code != http.StatusOK {
			t.Fatalf("call %d = %d, want 200", i, code)
		}
	}
	if code := e.get(ip, "/api/v1/me", first); code != http.StatusTooManyRequests {
		t.Fatalf("call past the credential's burst = %d, want 429", code)
	}
	if code := e.get(ip, "/api/v1/me", second); code != http.StatusOK {
		t.Fatalf("another credential from the same address = %d, want 200", code)
	}
	for i := range 200 {
		if code := e.get(ip, "/api/v1/me", first); code != http.StatusTooManyRequests {
			t.Fatalf("call %d past the credential's burst = %d, want 429", i, code)
		}
	}
	if code := e.get(ip, "/api/v1/me", second); code != http.StatusTooManyRequests {
		t.Fatalf("another credential from an address that went past its budget = %d, want 429", code)
	}
	if code := e.get(ip, "/api/v1/server", ""); code != http.StatusTooManyRequests {
		t.Fatalf("unauthenticated call from that address = %d, want 429", code)
	}
	if code := e.get("192.0.2.45", "/api/v1/me", second); code != http.StatusOK {
		t.Fatalf("from another address = %d, want 200", code)
	}
}

// A credential's 429 carries Retry-After: the longer of its own bucket's wait and
// its address's, which the refusal charged and which the next request meets
// first. Both refusal paths say it: the credential's bucket (the wait for its
// next token, or the address's when the charge left that one longer) and the
// address's bucket checked before the lookup.
func TestRateLimitPerCredentialRetryAfter(t *testing.T) {
	t.Parallel()
	e := newRouteLimitEnv(t)
	e.api.tokenLimiter = quota.PerSecond(0.25, 2, e.now) // 4 s to the next token
	tok := e.session(t)
	retryAfter := func(ip string) (int, string) {
		rec := e.record(ip, "GET", "/api/v1/me", tok, "")
		return rec.Code, rec.Header().Get("Retry-After")
	}

	// The address has plenty left: the credential's wait is the answer.
	const roomy = "192.0.2.46"
	for i := range 2 {
		if code := e.get(roomy, "/api/v1/me", tok); code != http.StatusOK {
			t.Fatalf("call %d = %d, want 200", i, code)
		}
	}
	if code, ra := retryAfter(roomy); code != http.StatusTooManyRequests || ra != "4" {
		t.Fatalf("past the credential's burst = %d, Retry-After %q; want 429, 4", code, ra)
	}

	// The address's bucket is the last token: the refusal's charge empties it,
	// and its 10 s refill outlasts the credential's 4 s.
	e.api.ipLimiter = quota.PerSecond(0.1, 1, e.now)
	const tight = "192.0.2.47"
	if code, ra := retryAfter(tight); code != http.StatusTooManyRequests || ra != "10" {
		t.Fatalf("credential refused, address spent by the charge = %d, Retry-After %q; want 429, 10", code, ra)
	}
	// The next request meets the spent address before any lookup.
	if code, ra := retryAfter(tight); code != http.StatusTooManyRequests || ra != "10" {
		t.Fatalf("from the spent address = %d, Retry-After %q; want 429, 10", code, ra)
	}
}

// A token is proved before it is a bucket of its own: a missing or refused one
// pays into its address's bucket, so guessing tokens is bounded by the general
// limit, and once the address is spent even a valid token from it is refused
// before the lookup. Another address is unaffected.
func TestRateLimitBadTokensChargeAddress(t *testing.T) {
	t.Parallel()
	e := newRouteLimitEnv(t)
	tok := e.session(t)
	for _, tc := range []struct{ name, ip, token string }{
		{"bad token", "192.0.2.46", "not-a-token"},
		{"no token", "192.0.2.47", ""},
	} {
		for i := range 200 {
			if code := e.get(tc.ip, "/api/v1/me", tc.token); code != http.StatusUnauthorized {
				t.Fatalf("%s: request %d = %d, want 401", tc.name, i, code)
			}
		}
		if code := e.get(tc.ip, "/api/v1/me", tc.token); code != http.StatusTooManyRequests {
			t.Fatalf("%s: request past the burst = %d, want 429", tc.name, code)
		}
		if code := e.get(tc.ip, "/api/v1/me", tok); code != http.StatusTooManyRequests {
			t.Fatalf("%s: a valid token from the throttled address = %d, want 429", tc.name, code)
		}
		if code := e.get(tc.ip, "/api/v1/admin/libraries", tok); code != http.StatusTooManyRequests {
			t.Fatalf("%s: an admin route from the throttled address = %d, want 429", tc.name, code)
		}
	}
	if code := e.get("192.0.2.48", "/api/v1/me", tok); code != http.StatusOK {
		t.Fatalf("a valid token from another address = %d, want 200", code)
	}
}

// The sign-in, pairing and account routes stay limited by address with a valid
// token on them, and spend none of the token's budget; a public route stays
// limited by address whatever header it carries. A token can't buy more sign-in
// attempts, pairing codes or API keys than its address has.
func TestRateLimitAuthRoutesByAddress(t *testing.T) {
	t.Parallel()
	e := newRouteLimitEnv(t)
	tok := e.session(t)
	// Room for the three checks from another address only: one request on these
	// routes spent from the token's budget would leave one of them refused.
	e.api.tokenLimiter = quota.PerSecond(config.DefaultTokenRateLimit.Rate, 3, e.now)
	for _, tc := range []struct{ name, ip, method, path, body string }{
		{"list keys", "192.0.2.60", "GET", "/api/v1/auth/tokens", ""},
		{"pair", "192.0.2.61", "POST", "/api/v1/auth/pair", "{}"},
		{"public with a token", "192.0.2.63", "GET", "/api/v1/server", ""},
	} {
		// Exactly the address's burst, each charged once (not again per token).
		for i := range 201 {
			code := e.serve(tc.ip, tc.method, tc.path, tok, tc.body)
			if limited := code == http.StatusTooManyRequests; limited != (i == 200) {
				t.Fatalf("%s: request %d with a valid token = %d; want 429 from the 201st only", tc.name, i+1, code)
			}
		}
		if code := e.get(tc.ip, "/api/v1/server", ""); code != http.StatusTooManyRequests {
			t.Fatalf("%s: the address's budget was not spent (%d)", tc.name, code)
		}
		// The token's own budget is whole: from another address it still works.
		if code := e.get("198.51.100.60", "/api/v1/me", tok); code != http.StatusOK {
			t.Fatalf("%s: the token from another address = %d, want 200", tc.name, code)
		}
	}
	// Sign-in is refused, token or not, once its address has spent its budget.
	const ip = "192.0.2.62"
	for range 200 {
		e.get(ip, "/api/v1/server", "")
	}
	if code := e.serve(ip, "POST", "/api/v1/auth/login", tok, `{"username":"admin","password":"admin-password"}`); code != http.StatusTooManyRequests {
		t.Fatalf("sign-in with a token from a spent address = %d, want 429", code)
	}
}

// Sign-in's brute-force lockout holds with a valid token on every attempt: ten
// wrong passwords lock the address out, the right one included.
func TestRateLimitLoginLockoutWithToken(t *testing.T) {
	t.Parallel()
	e := newRouteLimitEnv(t)
	tok := e.session(t)
	const ip = "192.0.2.64"
	for i := range 10 {
		code := e.serve(ip, "POST", "/api/v1/auth/login", tok, `{"username":"admin","password":"wrong-password"}`)
		if code == http.StatusOK || code == http.StatusTooManyRequests {
			t.Fatalf("failure %d = %d, want a refusal short of the lockout", i+1, code)
		}
	}
	if code := e.serve(ip, "POST", "/api/v1/auth/login", tok, `{"username":"admin","password":"admin-password"}`); code != http.StatusTooManyRequests {
		t.Fatalf("right password from a locked-out address, with a token = %d, want 429", code)
	}
}

// The brute-force lockouts are unchanged by the route classes: ten failed
// sign-ins or redemptions lock an address out (the right secret included), and
// another address is unaffected.
func TestRateLimitAuthLockoutsUnchanged(t *testing.T) {
	t.Parallel()
	e := newRouteLimitEnv(t)
	e.api.loginLimiter.now, e.api.redeemLimiter.now = e.now, e.now
	for _, tc := range []struct{ name, ip, other, path, bad, good string }{
		{"login", "192.0.2.50", "192.0.2.51", "/api/v1/auth/login",
			`{"username":"admin","password":"wrong-password"}`,
			`{"username":"admin","password":"admin-password"}`},
		{"redeem", "192.0.2.52", "192.0.2.53", "/api/v1/auth/redeem",
			`{"code":"not-a-code"}`, `{"code":"` + e.authCode + `"}`},
	} {
		if code := e.post(tc.ip, tc.path, tc.good); code != http.StatusOK {
			t.Fatalf("%s: right secret = %d, want 200", tc.name, code)
		}
		for i := range 10 {
			if code := e.post(tc.ip, tc.path, tc.bad); code == http.StatusTooManyRequests || code == http.StatusOK {
				t.Fatalf("%s: failure %d = %d, want a refusal short of the lockout", tc.name, i+1, code)
			}
		}
		rec := e.record(tc.ip, "POST", tc.path, "", tc.good)
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "900" {
			t.Fatalf("%s: right secret from a locked-out address = %d, Retry-After %q, want 429 and 900", tc.name, rec.Code, rec.Header().Get("Retry-After"))
		}
		if tc.name == "redeem" {
			pair := e.record(tc.ip, "POST", "/api/v1/bridge/pair", "", `{"code":"WRONG-WRONG"}`)
			if pair.Code != http.StatusTooManyRequests || pair.Header().Get("Retry-After") != "900" {
				t.Fatalf("Bridge pairing after ten wrong codes = %d %v", pair.Code, pair.Header())
			}
		}
		if code := e.post(tc.other, tc.path, tc.good); code != http.StatusOK {
			t.Fatalf("%s: right secret from another address = %d, want 200", tc.name, code)
		}
	}
}

// Check the production buckets with a stopped clock. Each admits exactly its
// burst, then exactly one second of refill, independently for each key.
func TestAPIRateBudgets(t *testing.T) {
	t.Parallel()
	api := &API{boot: config.Default(t.TempDir())}
	now := time.Unix(100, 0)
	api.initRateLimits(func() time.Time { return now })
	for _, tc := range []struct {
		name        string
		limiter     *quota.Limiter
		rate, burst int
	}{
		{"address", api.ipLimiter, 50, 200},
		{"authenticated", api.tokenLimiter, 50000, 100000},
		{"media", api.mediaLimiter, 200, 2000},
		{"bridge", api.bridgeLimiter, 2000, 20000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, allowance := range []int{tc.burst, tc.rate} {
				for i := range allowance {
					if !tc.limiter.Allow("first") {
						t.Fatalf("refused token %d of %d", i+1, allowance)
					}
				}
				if tc.limiter.Allow("first") {
					t.Fatalf("admitted more than %d", allowance)
				}
				now = now.Add(time.Second)
			}
			if !tc.limiter.Allow("second") {
				t.Fatal("another key was refused")
			}
		})
	}
}

// OPML uses minute-based quotas. Check the retry in seconds and the instant
// each production budget admits another transfer.
func TestOPMLRateBudgets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transfers := newOPMLTransfers()
		for _, tc := range []struct {
			name           string
			limiter        *quota.Limiter
			burst, seconds int
		}{
			{"import", transfers.imports, 1, 30}, {"export", transfers.exports, 2, 10},
		} {
			for i := range tc.burst {
				if !tc.limiter.Take("user").OK {
					t.Fatalf("%s refused token %d", tc.name, i+1)
				}
			}
			if d := tc.limiter.Take("user"); d.OK || d.Full || d.RetryAfter != tc.seconds {
				t.Fatalf("%s at limit: %+v", tc.name, d)
			}
			time.Sleep(time.Duration(tc.seconds) * time.Second)
			if !tc.limiter.Take("user").OK || tc.limiter.Take("user").OK {
				t.Fatalf("%s expected one refill", tc.name)
			}
		}
	})
}
