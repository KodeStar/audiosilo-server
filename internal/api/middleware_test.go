package api

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/config"
)

func TestBearerToken(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		authHeader string
		query      string
		allowQuery bool
		want       string
	}{
		{"bearer header", "Bearer abc", "", false, "abc"},
		{"bearer trims surrounding space", "Bearer   abc  ", "", false, "abc"},
		// The query fallback is honoured only when explicitly allowed (media GETs)...
		{"query allowed for media elements", "", "tok123", true, "tok123"},
		// ...and ignored otherwise, so a session token can't ride the query string
		// on non-media routes (where it could leak into access logs / Referer).
		{"query ignored on non-media routes", "", "tok123", false, ""},
		{"header wins over allowed query", "Bearer abc", "tok123", true, "abc"},
		{"non-bearer header ignored", "Basic xyz", "", true, ""},
		{"empty", "", "", true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/x", nil)
			if tc.authHeader != "" {
				r.Header.Set("Authorization", tc.authHeader)
			}
			if tc.query != "" {
				q := r.URL.Query()
				q.Set("token", tc.query)
				r.URL.RawQuery = q.Encode()
			}
			if got := bearerToken(r, tc.allowQuery); got != tc.want {
				t.Fatalf("bearerToken = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPeerIP(t *testing.T) {
	t.Parallel()
	if got := peerIP("1.2.3.4:5678"); got != "1.2.3.4" {
		t.Fatalf("peerIP host:port = %q, want 1.2.3.4", got)
	}
	// No port: SplitHostPort fails and the raw value is returned.
	if got := peerIP("1.2.3.4"); got != "1.2.3.4" {
		t.Fatalf("peerIP bare = %q, want 1.2.3.4", got)
	}
}

func TestIsTrusted(t *testing.T) {
	t.Parallel()
	_, n, _ := net.ParseCIDR("10.0.0.0/8")
	nets := []*net.IPNet{n}
	if !isTrusted("10.1.2.3", nets) {
		t.Fatal("10.1.2.3 should be trusted by 10.0.0.0/8")
	}
	if isTrusted("192.168.1.1", nets) {
		t.Fatal("192.168.1.1 should not be trusted")
	}
	if isTrusted("not-an-ip", nets) {
		t.Fatal("an unparseable address must never be trusted")
	}
}

func TestSecureHeaders(t *testing.T) {
	t.Parallel()
	a := apiWithConfig(&config.Config{TLS: config.TLSConfig{Mode: config.TLSOff}})
	h := a.secureHeaders(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	want := map[string]string{
		"X-Content-Type-Options":       "nosniff",
		"X-Frame-Options":              "DENY",
		"Referrer-Policy":              "no-referrer",
		"Cross-Origin-Resource-Policy": "same-site",
	}
	for k, v := range want {
		if got := rec.Header().Get(k); got != v {
			t.Fatalf("header %s = %q, want %q", k, got, v)
		}
	}
	// With TLS off (reverse proxy owns TLS), we don't assert HSTS.
	if got := rec.Header().Get("Strict-Transport-Security"); got != "" {
		t.Fatalf("unexpected HSTS with TLS off: %q", got)
	}
}

// HSTS is emitted only with a real public cert (autocert), never selfsigned -
// pinning HSTS behind a self-signed cert would lock users out (review finding S6).
func TestSecureHeadersHSTS(t *testing.T) {
	t.Parallel()
	serve := func(mode config.TLSMode) string {
		a := apiWithConfig(&config.Config{TLS: config.TLSConfig{Mode: mode}})
		rec := httptest.NewRecorder()
		a.secureHeaders(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})).
			ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		return rec.Header().Get("Strict-Transport-Security")
	}
	if serve(config.TLSAutocert) == "" {
		t.Fatal("expected HSTS with autocert TLS")
	}
	if got := serve(config.TLSSelfSigned); got != "" {
		t.Fatalf("selfsigned must not set HSTS, got %q", got)
	}
}

func TestCORSAllowList(t *testing.T) {
	t.Parallel()
	a := apiWithConfig(&config.Config{CORSOrigins: []string{"https://app.example.com"}})
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	h := a.cors(next)

	// An allow-listed origin is echoed back.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Origin", "https://app.example.com")
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
		t.Fatalf("allowed origin ACAO = %q", got)
	}
	// PATCH is allowed (settings, book edits): a cross-origin client's preflight passes.
	if got := rec.Header().Get("Access-Control-Allow-Methods"); !strings.Contains(got, "PATCH") {
		t.Fatalf("Allow-Methods = %q, want PATCH in it", got)
	}

	// An actual (non-preflight) response lets the page read Retry-After and
	// the OPML export's counts.
	wantCORSList(t, rec.Header(), "Access-Control-Expose-Headers", corsExposeNames)

	// A preflight that asks for Range (the stream route) passes, and the
	// grant keeps the three older headers.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodOptions, "/", nil)
	req.Header.Set("Origin", "https://app.example.com")
	req.Header.Set("Access-Control-Request-Method", http.MethodGet)
	req.Header.Set("Access-Control-Request-Headers", "authorization, range")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("allowed preflight = %d, want 204", rec.Code)
	}
	wantCORSList(t, rec.Header(), "Access-Control-Allow-Headers", []string{"Authorization", "Content-Type", "X-AudioSilo-Client", "X-AudioSilo-Accepts", "Range"})
	wantCORSList(t, rec.Header(), "Access-Control-Expose-Headers", corsExposeNames)

	// A non-listed origin gets no CORS grant.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Origin", "https://evil.example.com")
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("disallowed origin should get no ACAO, got %q", got)
	}

	// Preflight is answered with 204.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodOptions, "/", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("OPTIONS = %d, want 204", rec.Code)
	}
}

func TestCORSWildcard(t *testing.T) {
	t.Parallel()
	a := apiWithConfig(&config.Config{CORSOrigins: []string{"*"}})
	h := a.cors(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Origin", "https://anything.example")
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://anything.example" {
		t.Fatalf("wildcard ACAO = %q", got)
	}
	wantCORSList(t, rec.Header(), "Access-Control-Expose-Headers", corsExposeNames)
	wantCORSList(t, rec.Header(), "Access-Control-Allow-Headers", []string{"Range"})
}

// opmlCountNames are the OPML export's count headers and corsExposeNames
// every response header a cross-origin page must be able to read, spelled
// out so a renamed constant fails the test.
var (
	opmlCountNames  = []string{"X-OPML-Exported", "X-OPML-Omitted-Private", "X-OPML-Omitted-Unavailable"}
	corsExposeNames = append([]string{"Retry-After", "X-AudioSilo-Transcode-Sent", "X-AudioSilo-Unauthorized"}, opmlCountNames...)
)

// wantCORSList fails unless the comma-separated header lists every name
// (case-insensitively, as browsers compare them).
func wantCORSList(t *testing.T, h http.Header, header string, names []string) {
	t.Helper()
	got := map[string]bool{}
	for _, v := range strings.Split(h.Get(header), ",") {
		got[strings.ToLower(strings.TrimSpace(v))] = true
	}
	for _, n := range names {
		if !got[strings.ToLower(n)] {
			t.Fatalf("%s = %q, want %s in it", header, h.Get(header), n)
		}
	}
}

// noCORSHeaders fails if the response carries any Access-Control-* header.
func noCORSHeaders(t *testing.T, what string, h http.Header) {
	t.Helper()
	for k, v := range h {
		if strings.HasPrefix(strings.ToLower(k), "access-control-") {
			t.Fatalf("%s: %s = %q, want no CORS headers", what, k, v)
		}
	}
}

// A browser origin the server doesn't grant, a request with no Origin, and a
// server with no cors_origins all get no CORS headers at all: not the expose
// list, not the Range grant.
func TestCORSDeniedNoExposeHeaders(t *testing.T) {
	t.Parallel()
	listed := apiWithConfig(&config.Config{CORSOrigins: []string{"https://app.example.com"}})
	unset := apiWithConfig(&config.Config{})
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	cases := []struct {
		name   string
		a      *API
		origin string
	}{
		{"other origin", listed, "https://evil.example.com"},
		{"no origin", listed, ""},
		{"cors_origins unset", unset, "https://app.example.com"},
	}
	for _, c := range cases {
		for _, method := range []string{http.MethodGet, http.MethodOptions} {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(method, "/", nil)
			if c.origin != "" {
				req.Header.Set("Origin", c.origin)
			}
			if method == http.MethodOptions {
				req.Header.Set("Access-Control-Request-Method", http.MethodGet)
				req.Header.Set("Access-Control-Request-Headers", "range")
			}
			c.a.cors(next).ServeHTTP(rec, req)
			noCORSHeaders(t, c.name+" "+method, rec.Header())
		}
	}
}

// realIP must honour X-Forwarded-For only when the direct peer is a configured
// trusted proxy, and take the right-most (closest-proxy, spoof-resistant) value.
// This guards the rate limiter against IP spoofing (review finding S8).
func TestRealIPTrust(t *testing.T) {
	t.Parallel()
	a := apiWithConfig(&config.Config{TrustedProxies: []string{"10.0.0.0/8"}})
	var captured string
	h := a.realIP(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		captured = clientIP(r)
	}))

	// Peer is a trusted proxy: trust the right-most XFF entry.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.1.2.3:40000"
	req.Header.Set("X-Forwarded-For", "1.1.1.1, 2.2.2.2")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if captured != "2.2.2.2" {
		t.Fatalf("trusted XFF: clientIP = %q, want 2.2.2.2", captured)
	}

	// Peer is NOT trusted: ignore XFF, use the peer address.
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "203.0.113.9:40000"
	req.Header.Set("X-Forwarded-For", "1.1.1.1")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if captured != "203.0.113.9" {
		t.Fatalf("untrusted XFF must be ignored: clientIP = %q, want 203.0.113.9", captured)
	}
}

// apiWithConfig is a bare API (no services) running with c, for middleware tests.
func apiWithConfig(c *config.Config) *API {
	a := &API{boot: c}
	a.live.Store(newLiveConfig(c, c))
	return a
}

// CONNECT-18: with cors_origins set, every answer varies on Origin (granted,
// denied, none, a preflight), so a cached answer made without the grant is
// never reused for a granted origin's request; with none set, nothing varies
// and nothing is granted.
// Through the whole chain: a timed handler's own Vary (spa's Accept-Encoding,
// compress's on a JSON answer) adds to cors's Origin instead of replacing it.
func TestCORSVaryOriginThroughTheChain(t *testing.T) {
	t.Parallel()
	on := newTestEnvWith(t, func(c *config.Config) { c.CORSOrigins = []string{"https://app.example.com"} })
	off := newTestEnvWith(t, nil)
	for _, c := range []struct {
		name, path string
		e          *testEnv
		want       []string
	}{
		{"static", "/assets/connect.js", on, []string{"Origin", "Accept-Encoding"}},
		{"api", "/api/v1/server", on, []string{"Origin", "Accept-Encoding"}}, // a JSON answer (compress.go)
		{"static, cors unset", "/assets/connect.js", off, []string{"Accept-Encoding"}},
		{"api, cors unset", "/api/v1/server", off, []string{"Accept-Encoding"}},
	} {
		resp, _ := c.e.doHeaders(t, "GET", c.path, "", "", map[string]string{"Origin": "https://app.example.com", "Accept-Encoding": "gzip"})
		if got := resp.Header.Values("Vary"); !slices.Equal(got, c.want) {
			t.Fatalf("%s: Vary = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestCORSVaryOrigin(t *testing.T) {
	t.Parallel()
	listed := apiWithConfig(&config.Config{CORSOrigins: []string{"https://app.example.com"}})
	wildcard := apiWithConfig(&config.Config{CORSOrigins: []string{"*"}})
	unset := apiWithConfig(&config.Config{})
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	for _, c := range []struct {
		name          string
		a             *API
		origin        string
		vary, granted bool
	}{
		{"granted", listed, "https://app.example.com", true, true},
		{"denied", listed, "https://evil.example.com", true, false},
		{"no origin", listed, "", true, false},
		{"wildcard no origin", wildcard, "", true, false},
		{"unset", unset, "https://app.example.com", false, false},
		{"unset no origin", unset, "", false, false},
	} {
		for _, method := range []string{http.MethodGet, http.MethodOptions} {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(method, "/", nil)
			if c.origin != "" {
				req.Header.Set("Origin", c.origin)
			}
			c.a.cors(next).ServeHTTP(rec, req)
			vary := rec.Header().Values("Vary")
			if c.vary && (len(vary) != 1 || vary[0] != "Origin") || !c.vary && len(vary) != 0 {
				t.Fatalf("%s %s: Vary = %q", c.name, method, vary)
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin") != ""; got != c.granted {
				t.Fatalf("%s %s: granted = %t", c.name, method, got)
			}
		}
	}
}

// TestFlightWaitEndsBeforeTheRequestTimeout: a request's waits on another
// read of its book (a.flightWaitEnd, a.lookCtx) end flightWaitMargin ahead of
// its own deadline, however much of its time its looks took before it waits,
// so its 503 share_not_answering with Retry-After is written, not the
// timeout's bare 503, which has neither; a context detached from the request
// (rescanAt's) ends them that far ahead of a.timeoutDur from now; and a whole
// request's wait outlasts a look's own time (fileWait), so a read that moves
// on slowly is still waited on.
func TestFlightWaitEndsBeforeTheRequestTimeout(t *testing.T) {
	t.Parallel()
	a := &API{timeoutDur: requestTimeout}
	near := time.Now().Add(12 * time.Second) // a request whose looks took 18 s of its 30
	ctx, cancel := context.WithDeadline(t.Context(), near)
	defer cancel()
	if end := a.flightWaitEnd(ctx); !end.Equal(near.Add(-flightWaitMargin)) {
		t.Errorf("waits under a deadline %v away end %v before it, want %v", time.Until(near).Round(time.Second), near.Sub(end), flightWaitMargin)
	}
	before := time.Now()
	end := a.flightWaitEnd(t.Context())
	if want := before.Add(requestTimeout - flightWaitMargin); end.Before(want) || end.After(time.Now().Add(requestTimeout-flightWaitMargin)) {
		t.Errorf("waits on a detached context end %v from now, want %v", end.Sub(before), requestTimeout-flightWaitMargin)
	}
	if requestTimeout-flightWaitMargin <= fileWaitTimeout {
		t.Errorf("a whole request's wait %v is not past a look's time %v", requestTimeout-flightWaitMargin, fileWaitTimeout)
	}
}
