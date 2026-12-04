package web

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/kodestar/audiosilo-server/internal/auth"
	"github.com/kodestar/audiosilo-server/internal/web/adminui"
	"github.com/kodestar/audiosilo-server/internal/web/spa"
)

// langBlockRE matches the opening of one language block in i18n-dict.js
// (`  en: {`); dictKeyRE matches a translation key inside a block.
var (
	langBlockRE = regexp.MustCompile(`(?m)^  ([a-z]{2}): \{$`)
	dictKeyRE   = regexp.MustCompile(`"([^"]+)":`)
)

// dictKeys are the translation keys one language block of i18n-dict.js defines.
func dictKeys(block string) map[string]bool {
	out := map[string]bool{}
	for _, m := range dictKeyRE.FindAllStringSubmatch(block, -1) {
		out[m[1]] = true
	}
	return out
}

// writeFile is a tiny helper that creates name (with parents) under dir.
func writeFile(t *testing.T, dir, name, body string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakePlayer lays out a minimal Expo-style export in a temp dir.
func fakePlayer(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	html := `<html><head><script type="module">console.log(1)</script>` +
		`<script src="/web/_expo/entry.js" defer></script></head><body>app</body></html>`
	writeFile(t, dir, "index.html", html)
	writeFile(t, dir, "connect/index.html", html)
	writeFile(t, dir, "_expo/entry.js", "console.log('entry')")
	return dir
}

func TestHasPlayer(t *testing.T) {
	if HasPlayer("") {
		t.Error("empty web_dir should report no player")
	}
	if HasPlayer(t.TempDir()) {
		t.Error("empty dir should report no player")
	}
	if !HasPlayer(fakePlayer(t)) {
		t.Error("dir with index.html should report a player")
	}
}

// TestHTMLCSP checks inline <script> tags are hashed (no 'unsafe-inline' needed)
// and external scripts are excluded (covered by 'self').
func TestHTMLCSP(t *testing.T) {
	html := []byte(`<script type="module">console.log(1)</script><script src="/x.js"></script>`)
	csp := htmlCSP(html)

	sum := sha256.Sum256([]byte("console.log(1)"))
	want := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	if !strings.Contains(csp, want) {
		t.Errorf("CSP missing inline-script hash %s:\n%s", want, csp)
	}
	if n := strings.Count(csp, "sha256-"); n != 1 {
		t.Errorf("want one hash (external excluded), got %d:\n%s", n, csp)
	}
	if !strings.Contains(csp, "style-src 'self' 'unsafe-inline'") {
		t.Errorf("CSP should allow inline styles:\n%s", csp)
	}
}

// TestHTMLCSPCastSender: script-src admits the Cast Web Sender's scripts on
// www.gstatic.com by path and nothing else widens. The whole policy is pinned
// exactly, so any other origin, path, scheme or directive change fails here.
func TestHTMLCSPCastSender(t *testing.T) {
	t.Parallel()
	sum := sha256.Sum256([]byte("1"))
	hash := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	want := "default-src 'self'; img-src 'self' data: blob:; media-src 'self' blob:; font-src 'self' data:; " +
		"style-src 'self' 'unsafe-inline'; script-src 'self' https://www.gstatic.com/cv/js/sender/v1/cast_sender.js " +
		"https://www.gstatic.com/cast/sdk/libs/sender/1.0/cast_framework.js https://www.gstatic.com/eureka/clank/ " + hash + "; " +
		"connect-src 'self'; base-uri 'none'; frame-ancestors 'none'"
	got := htmlCSP([]byte(`<script>1</script><script src="https://www.gstatic.com/cv/js/sender/v1/cast_sender.js?loadCastFramework=1"></script>`))
	if got != want {
		t.Fatalf("CSP =\n%s\nwant\n%s", got, want)
	}
	// Denied: never the whole gstatic origin, which serves AngularJS
	// (/fsn/angular_js-bundle1.js), a script gadget that bypasses the policy.
	for _, src := range strings.Fields(got) {
		if strings.HasPrefix(src, "https://www.gstatic.com") && strings.TrimSuffix(strings.TrimPrefix(src, "https://www.gstatic.com"), ";") == "" {
			t.Errorf("the player CSP admits the whole gstatic origin: %s", got)
		}
	}
	// Denied: the admin console's site-wide policy stays same-origin only.
	for _, bad := range []string{"https://www.gstatic.com", "https:", "*"} {
		if strings.Contains(contentSecurityPolicy, bad) {
			t.Errorf("the console CSP admits %q: %s", bad, contentSecurityPolicy)
		}
	}
}

// TestCSPAllowsPlainHTTP: a self-signed server also serves the console and the
// player over plain HTTP to the home network (tls.home_http), so no policy may
// upgrade or block http subresources: on an http page, upgrade-insecure-requests
// would send every same-origin request to https, where the port's certificate
// isn't trusted, and the page would break.
func TestCSPAllowsPlainHTTP(t *testing.T) {
	t.Parallel()
	for name, csp := range map[string]string{
		"player":  htmlCSP([]byte(`<script>1</script>`)),
		"console": contentSecurityPolicy,
	} {
		for _, bad := range []string{"upgrade-insecure-requests", "block-all-mixed-content"} {
			if strings.Contains(csp, bad) {
				t.Errorf("the %s CSP carries %s, which breaks it over plain HTTP: %s", name, bad, csp)
			}
		}
	}
}

// TestCSPWebKitSelectStyleHash: the console/connect policy admits exactly one
// style attribute, the "text-overflow:inherit" WebKit puts inside a native
// <select>'s user-agent shadow tree (#467), by its hash, and no inline style
// otherwise: no 'unsafe-inline' on style-src or style-src-attr, no other hash.
// 'unsafe-hashes' stays off scripts: script-src is 'self' alone, so no event
// handler or javascript: URL is admitted by a hash. (That the pages are served
// with this constant is pinned by the tests of the connect page, the console
// and the static assets.)
func TestCSPWebKitSelectStyleHash(t *testing.T) {
	t.Parallel()
	// The exact bytes WebKit sets: no space after the colon, no trailing semicolon.
	sum := sha256.Sum256([]byte("text-overflow:inherit"))
	if want := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"; webkitSelectStyleHash != want {
		t.Fatalf("webkitSelectStyleHash = %s, want %s (the sha256 of text-overflow:inherit)", webkitSelectStyleHash, want)
	}
	directives := map[string]string{}
	for _, dir := range strings.Split(contentSecurityPolicy, "; ") {
		name, value, _ := strings.Cut(dir, " ")
		// A browser keeps the first of a repeated directive and drops the rest.
		if _, dup := directives[name]; dup {
			t.Fatalf("the console CSP repeats %s: %s", name, contentSecurityPolicy)
		}
		directives[name] = value
	}
	for name, want := range map[string]string{
		"style-src":      "'self'",
		"style-src-attr": "'unsafe-hashes' " + webkitSelectStyleHash,
		"script-src":     "'self'",
	} {
		if got := directives[name]; got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	// Denied: no directive that would take <style> elements, <script> elements
	// or event handlers away from the two 'self' lists above.
	for _, name := range []string{"style-src-elem", "script-src-elem", "script-src-attr"} {
		if _, ok := directives[name]; ok {
			t.Errorf("the console CSP should not carry %s: %s", name, contentSecurityPolicy)
		}
	}
	if n := strings.Count(contentSecurityPolicy, "'unsafe-"); n != 1 {
		t.Errorf("the console CSP carries %d 'unsafe-*' keywords, want style-src-attr's 'unsafe-hashes' alone: %s", n, contentSecurityPolicy)
	}
}

// TestHTMLCSPImagesStaySameOrigin: the player loads community covers through the
// server (GET /libraries/{id}/meta/cover), never from their own hosts, so its
// img-src admits no other origin. Widening it would let a listener's browser
// contact third parties.
func TestHTMLCSPImagesStaySameOrigin(t *testing.T) {
	csp := htmlCSP([]byte(`<script>1</script>`))
	var imgSrc string
	for _, dir := range strings.Split(csp, "; ") {
		if strings.HasPrefix(dir, "img-src ") {
			imgSrc = dir
		}
	}
	if imgSrc != "img-src 'self' data: blob:" {
		t.Fatalf("img-src = %q, want only 'self' data: blob:", imgSrc)
	}
}

// TestHTMLCSPScriptSrcExcludesUnsafeInline is the security-load-bearing DENIED
// direction: hashing inline scripts is pointless if 'unsafe-inline' is also
// present (a single 'unsafe-inline' makes the browser ignore every hash), so the
// script-src directive must NOT carry 'unsafe-inline'. The style-src directive
// legitimately does, so this asserts on the script-src segment specifically.
func TestHTMLCSPScriptSrcExcludesUnsafeInline(t *testing.T) {
	html := []byte(`<script type="module">console.log(1)</script><script src="/x.js"></script>`)
	csp := htmlCSP(html)

	// Directives are joined with "; "; pull out the script-src one.
	var scriptSrc string
	for _, dir := range strings.Split(csp, "; ") {
		if strings.HasPrefix(dir, "script-src ") {
			scriptSrc = dir
			break
		}
	}
	if scriptSrc == "" {
		t.Fatalf("CSP has no script-src directive:\n%s", csp)
	}
	if strings.Contains(scriptSrc, "'unsafe-inline'") {
		t.Errorf("script-src must not allow 'unsafe-inline' (it nullifies the inline-script hashes): %q", scriptSrc)
	}
}

// TestI18nAssets checks the baked-in connect-page i18n is served under the strict
// same-origin CSP: the engine + dictionary load as external assets, the connect
// page references them, and it stays inline-script-free (an inline <script>
// would silently break under script-src 'self', which carries no hash for it).
func TestI18nAssets(t *testing.T) {
	mux := http.NewServeMux()
	if err := Register(mux, ""); err != nil {
		t.Fatalf("Register: %v", err)
	}
	ts := httptest.NewServer(mux)
	defer ts.Close()
	c := ts.Client()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	// The engine and dictionary are served as static assets under the strict CSP.
	for _, p := range []string{"/assets/i18n.js", "/assets/i18n-dict.js"} {
		resp, err := c.Get(ts.URL + p)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", p, resp.StatusCode)
		}
		if csp := resp.Header.Get("Content-Security-Policy"); csp != contentSecurityPolicy {
			t.Errorf("GET %s CSP = %q, want the strict same-origin policy", p, csp)
		}
		if len(body) == 0 {
			t.Errorf("GET %s served an empty body", p)
		}
	}

	// The dictionary must define every supported language.
	resp, err := c.Get(ts.URL + "/assets/i18n-dict.js")
	if err != nil {
		t.Fatalf("GET dict: %v", err)
	}
	dict, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	for _, lang := range []string{"en", "es", "fr", "de", "pt", "it"} {
		if !strings.Contains(string(dict), lang+": {") {
			t.Errorf("i18n-dict.js is missing the %q language block", lang)
		}
	}

	// Every language block must define the SAME keys: a string added to `en` only
	// silently falls back to the key name in the other five locales.
	// Split yields the text before the first block plus one piece per block, so
	// blocks[i+1] is the body of names[i].
	blocks := langBlockRE.Split(string(dict), -1)
	names := langBlockRE.FindAllStringSubmatch(string(dict), -1)
	if len(names) < 2 {
		t.Fatalf("could not split i18n-dict.js into language blocks (found %d)", len(names))
	}
	ref, base := names[0][1], dictKeys(blocks[1]) // the first block is the reference (en)
	if len(base) == 0 {
		t.Fatalf("the %q i18n language block defines no keys", ref)
	}
	for i := 1; i < len(names); i++ {
		lang, got := names[i][1], dictKeys(blocks[i+1])
		for k := range base {
			if !got[k] {
				t.Errorf("i18n-dict.js: %q is missing key %q", lang, k)
			}
		}
		for k := range got {
			if !base[k] {
				t.Errorf("i18n-dict.js: %q has key %q that %q lacks", lang, k, ref)
			}
		}
	}

	// The connect pages keep the strict CSP, load the i18n scripts, and carry no
	// inline <script> (every <script> must be external 'self').
	for _, p := range []string{"/", "/connect"} {
		resp, err := c.Get(ts.URL + p)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if csp := resp.Header.Get("Content-Security-Policy"); csp != contentSecurityPolicy {
			t.Errorf("GET %s CSP = %q, want the strict same-origin policy", p, csp)
		}
		html := string(body)
		if !strings.Contains(html, "/assets/i18n.js") || !strings.Contains(html, "/assets/i18n-dict.js") {
			t.Errorf("GET %s does not load the i18n scripts", p)
		}
		if !strings.Contains(html, "/assets/theme-init.js") {
			t.Errorf("GET %s does not load the theme script", p)
		}
		for _, m := range inlineScriptRE.FindAllStringSubmatch(html, -1) {
			if !strings.Contains(strings.ToLower(m[1]), "src=") {
				t.Errorf("GET %s has an inline <script> that breaks the strict CSP: %.40q", p, m[2])
			}
		}
	}
}

// TestSetupPageAssets: the setup wizard (served by the api package from Asset)
// loads the theme script before its stylesheet and keeps every <script> external.
func TestSetupPageAssets(t *testing.T) {
	t.Parallel()
	b, err := Asset("setup.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(b)
	theme, css := strings.Index(html, "/assets/theme-init.js"), strings.Index(html, "/assets/style.css")
	if theme < 0 || css < 0 || theme > css {
		t.Errorf("setup.html must load /assets/theme-init.js before /assets/style.css (at %d and %d)", theme, css)
	}
	for _, m := range inlineScriptRE.FindAllStringSubmatch(html, -1) {
		if !strings.Contains(strings.ToLower(m[1]), "src=") {
			t.Errorf("setup.html has an inline <script> that breaks the strict CSP: %.40q", m[2])
		}
	}
	// The browser checks the password's minimum before sending (server#271
	// ADMIN-13.1), at the server's own.
	if minAttr := fmt.Sprintf(`minlength="%d"`, auth.MinPasswordLen); !strings.Contains(html, minAttr) {
		t.Errorf("the setup page's password field must carry %s", minAttr)
	}
}

// TestAdminPWA checks the admin console is installable: the service worker is
// served from the site root (so its scope covers /admin) with a JS content type,
// the web manifest is served with the correct content type and names the app, and
// the admin page links the manifest. The strict CSP must permit both (manifest-src
// + worker-src 'self').
func TestAdminPWA(t *testing.T) {
	mux := http.NewServeMux()
	if err := Register(mux, ""); err != nil {
		t.Fatalf("Register: %v", err)
	}
	ts := httptest.NewServer(mux)
	defer ts.Close()
	c := ts.Client()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	// The service worker is served at the ROOT (not /assets/) so scope = "/".
	resp, err := c.Get(ts.URL + "/sw.js")
	if err != nil {
		t.Fatalf("GET /sw.js: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /sw.js = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Errorf("GET /sw.js Content-Type = %q, want a javascript type", ct)
	}
	if len(body) == 0 {
		t.Error("GET /sw.js served an empty body")
	}

	// The web manifest gets the explicit application/manifest+json type and names
	// the app (Go's mime table doesn't know .webmanifest, so this must be set).
	resp, err = c.Get(ts.URL + "/manifest.webmanifest")
	if err != nil {
		t.Fatalf("GET /manifest.webmanifest: %v", err)
	}
	mani, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /manifest.webmanifest = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/manifest+json" {
		t.Errorf("manifest Content-Type = %q, want application/manifest+json", ct)
	}
	if !strings.Contains(string(mani), "AudioSilo Admin") {
		t.Errorf("manifest does not name the admin app:\n%s", mani)
	}

	// The strict CSP must allow the SW + manifest to load.
	for _, want := range []string{"worker-src 'self'", "manifest-src 'self'"} {
		if !strings.Contains(contentSecurityPolicy, want) {
			t.Errorf("contentSecurityPolicy missing %q for the admin PWA:\n%s", want, contentSecurityPolicy)
		}
	}

	// The console links the manifest so the browser can offer "Install". A source
	// build without the console serves the not-built page instead (CI builds it).
	if !spa.IsFile(adminui.FS(), "index.html") {
		t.Skip("admin console not built: skipping the manifest link check")
	}
	resp, err = c.Get(ts.URL + "/admin")
	if err != nil {
		t.Fatalf("GET /admin: %v", err)
	}
	admin, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(admin), `rel="manifest"`) {
		t.Error("/admin does not link the web manifest")
	}
}

// TestPlayerServing exercises /web routing: per-route HTML, the SPA fallback for
// client-routed deep links, 404 for missing assets, and a disabled /web when
// web_dir is empty.
func TestPlayerServing(t *testing.T) {
	mux := http.NewServeMux()
	if err := Register(mux, fakePlayer(t)); err != nil {
		t.Fatalf("Register: %v", err)
	}
	ts := httptest.NewServer(mux)
	defer ts.Close()
	c := ts.Client()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	cases := []struct {
		path string
		want int
	}{
		{"/web/", http.StatusOK},
		{"/web/connect", http.StatusOK},                     // per-route HTML
		{"/web/library/1/deep/client/route", http.StatusOK}, // dynamic route → SPA fallback
		{"/web/_expo/missing.js", http.StatusNotFound},
		{"/connect", http.StatusOK}, // server connect page
		{"/", http.StatusOK},
	}
	for _, tc := range cases {
		resp, err := c.Get(ts.URL + tc.path)
		if err != nil {
			t.Fatalf("GET %s: %v", tc.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("GET %s = %d, want %d", tc.path, resp.StatusCode, tc.want)
		}
	}

	// /web is ServeMux's subtree redirect to /web/. The status is the standard
	// library's (301 before Go 1.26, 307 since), so assert the redirect and its
	// target rather than the exact code.
	resp, err := c.Get(ts.URL + "/web")
	if err != nil {
		t.Fatalf("GET /web: %v", err)
	}
	resp.Body.Close()
	if loc := resp.Header.Get("Location"); resp.StatusCode/100 != 3 || loc != "/web/" {
		t.Errorf("GET /web = %d to %q, want a redirect to /web/", resp.StatusCode, loc)
	}

	// The player index carries the scoped CSP (with a hash), not the strict one.
	resp, err = c.Get(ts.URL + "/web/")
	if err != nil {
		t.Fatalf("GET /web/: %v", err)
	}
	resp.Body.Close()
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "media-src") || !strings.Contains(csp, "sha256-") {
		t.Errorf("/web/ missing scoped CSP with hash, got %q", csp)
	}

	// With no web_dir, /web is not mounted (falls through to 404).
	mux2 := http.NewServeMux()
	if err := Register(mux2, ""); err != nil {
		t.Fatalf("Register(empty): %v", err)
	}
	ts2 := httptest.NewServer(mux2)
	defer ts2.Close()
	if resp, _ := ts2.Client().Get(ts2.URL + "/web/"); resp.StatusCode != http.StatusNotFound {
		t.Errorf("/web/ with no web_dir = %d, want 404", resp.StatusCode)
	}
}

// TestAdminConsoleMounted checks every /admin path is the admin-ui console (or
// its not-built page in a source build) under the strict CSP. The classic console
// is gone: /admin/classic is just another client route now.
func TestAdminConsoleMounted(t *testing.T) {
	mux := http.NewServeMux()
	if err := Register(mux, ""); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/admin", "/admin/", "/admin/people/user/3", "/admin/classic"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK && rec.Code != http.StatusServiceUnavailable {
			t.Errorf("GET %s = %d, want the console or its not-built page", p, rec.Code)
		}
		if strings.Contains(rec.Body.String(), `id="login-view"`) {
			t.Errorf("GET %s served the classic console", p)
		}
		if csp := rec.Header().Get("Content-Security-Policy"); csp != contentSecurityPolicy {
			t.Errorf("GET %s CSP = %q, want the strict policy", p, csp)
		}
	}
	// The classic console's script is gone with it.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/assets/admin.js", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET /assets/admin.js = %d, want 404", rec.Code)
	}
}

// serve answers one request on mux with the given headers (name, value pairs).
func serve(mux http.Handler, method, target string, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, nil)
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, r)
	return rec
}

// TestStaticCompression checks the gzip and ETag layer on the server's own pages
// and on the player: the player's per-document CSP is the same whether its index
// goes out gzipped or not, the connect page and its assets compress and
// revalidate, and an image is never compressed.
func TestStaticCompression(t *testing.T) {
	dir := fakePlayer(t)
	// Big enough that gzip pays, with the inline script the CSP hashes.
	writeFile(t, dir, "index.html", `<html><head><script type="module">console.log(1)</script></head><body>`+
		strings.Repeat("<div>app</div>", 300)+`</body></html>`)
	mux := http.NewServeMux()
	if err := Register(mux, dir); err != nil {
		t.Fatal(err)
	}

	plain := serve(mux, http.MethodGet, "/web/")
	gz := serve(mux, http.MethodGet, "/web/", "Accept-Encoding", "gzip")
	if gz.Header().Get("Content-Encoding") != "gzip" || plain.Header().Get("Content-Encoding") != "" {
		t.Fatalf("player index: gzip %q, plain %q", gz.Header().Get("Content-Encoding"), plain.Header().Get("Content-Encoding"))
	}
	csp := plain.Header().Get("Content-Security-Policy")
	if want := htmlCSP(plain.Body.Bytes()); csp != want || !strings.Contains(csp, "sha256-") {
		t.Fatalf("player CSP = %q, want %q", csp, want)
	}
	if got := gz.Header().Get("Content-Security-Policy"); got != csp {
		t.Errorf("the gzipped index's CSP = %q, want the identity one %q", got, csp)
	}
	if gz.Header().Get("Cache-Control") != "no-cache" || gz.Header().Get("Vary") != "Accept-Encoding" {
		t.Errorf("player index headers: %v", gz.Header())
	}
	nm := serve(mux, http.MethodGet, "/web/", "Accept-Encoding", "gzip", "If-None-Match", gz.Header().Get("ETag"))
	if nm.Code != http.StatusNotModified || nm.Header().Get("Content-Security-Policy") != csp {
		t.Errorf("player index revalidation = %d, CSP %q", nm.Code, nm.Header().Get("Content-Security-Policy"))
	}

	for _, p := range []string{"/", "/connect", "/assets/style.css", "/assets/connect.js", "/assets/theme-init.js", "/sw.js", "/manifest.webmanifest"} {
		rec := serve(mux, http.MethodGet, p, "Accept-Encoding", "gzip")
		if rec.Code != 200 || rec.Header().Get("Content-Encoding") != "gzip" || rec.Header().Get("Vary") != "Accept-Encoding" {
			t.Errorf("GET %s = %d, Content-Encoding %q, Vary %q", p, rec.Code, rec.Header().Get("Content-Encoding"), rec.Header().Get("Vary"))
			continue
		}
		if csp := rec.Header().Get("Content-Security-Policy"); csp != contentSecurityPolicy {
			t.Errorf("GET %s CSP = %q", p, csp)
		}
		etag := rec.Header().Get("ETag")
		if rec := serve(mux, http.MethodGet, p, "Accept-Encoding", "gzip", "If-None-Match", etag); rec.Code != http.StatusNotModified {
			t.Errorf("GET %s If-None-Match %s = %d, want 304", p, etag, rec.Code)
		}
		if rec := serve(mux, http.MethodHead, p, "Accept-Encoding", "gzip"); rec.Code != 200 || rec.Body.Len() != 0 {
			t.Errorf("HEAD %s = %d with %d body bytes", p, rec.Code, rec.Body.Len())
		}
	}
	if ct := serve(mux, http.MethodGet, "/sw.js", "Accept-Encoding", "gzip").Header().Get("Cache-Control"); ct != "no-cache" {
		t.Errorf("/sw.js Cache-Control = %q", ct)
	}

	png := serve(mux, http.MethodGet, "/assets/icon-192.png", "Accept-Encoding", "gzip")
	if png.Code != 200 || png.Header().Get("Content-Encoding") != "" || png.Header().Get("ETag") == "" ||
		png.Header().Get("Content-Type") != "image/png" || png.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("png: %d %v", png.Code, png.Header())
	}
	// A directory under /assets/ is not listed.
	if rec := serve(mux, http.MethodGet, "/assets/fonts/"); rec.Code != http.StatusNotFound {
		t.Errorf("GET /assets/fonts/ = %d, want 404", rec.Code)
	}

	// The embedded console's bundle, when built.
	if !spa.IsFile(adminui.FS(), "index.html") {
		t.Skip("admin console not built")
	}
	admin := serve(mux, http.MethodGet, "/admin/", "Accept-Encoding", "gzip")
	if admin.Header().Get("Content-Encoding") != "gzip" || admin.Header().Get("Content-Security-Policy") != contentSecurityPolicy {
		t.Errorf("/admin/: %v", admin.Header())
	}
}

// readerHTML is a reader document as the frontend emits it: one inline style,
// one inline script, a meta policy.
const readerHTML = `<!doctype html><html><head><meta http-equiv="Content-Security-Policy" content="default-src 'none'">` +
	`<style>body{margin:0}</style></head><body><div id="book"></div><script>window.reader=1</script></body></html>`

// readerPolicy is readerCSP for a document whose one inline script is body.
func readerPolicy(body string) string {
	sum := sha256.Sum256([]byte(body))
	return "default-src 'none'; script-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'; " +
		"style-src 'unsafe-inline' blob:; img-src blob: data:; font-src blob: data:; frame-src blob:; " +
		"media-src 'none'; connect-src 'none'; object-src 'none'; base-uri 'none'; form-action 'none'; " +
		"frame-ancestors 'self'"
}

// TestReaderCSP pins the reader document's policy exactly: scripts only by the
// hash of its own inline scripts (none for an external one, 'none' with no
// inline script), no requests, framed only by this origin.
func TestReaderCSP(t *testing.T) {
	t.Parallel()
	if got, want := readerCSP([]byte(readerHTML)), readerPolicy("window.reader=1"); got != want {
		t.Fatalf("readerCSP =\n%s\nwant\n%s", got, want)
	}
	// Denied: an external script is never allowed, by hash or by origin.
	got := readerCSP([]byte(`<script src="/web/x.js"></script>`))
	if !strings.Contains(got, "script-src 'none';") || strings.Count(got, "'self'") != 1 {
		t.Fatalf("an external script only: %s", got)
	}
	for _, bad := range []string{"'unsafe-eval'", "connect-src 'self'", "script-src 'self'", "frame-ancestors 'none'", "*", "https:"} {
		if strings.Contains(readerCSP([]byte(readerHTML)), bad) {
			t.Errorf("the reader policy holds %q", bad)
		}
	}
}

// TestReaderDocument: GET /web/reader.html is the player's reader.html under its
// own policy (the hash of what is served), framable by this origin only, and
// every other path that would name it (no extension, any case, a trailing
// slash) gets the same; /web/'s own policy is unchanged; without the file (an
// older web build) it is a 404, never the app shell.
func TestReaderDocument(t *testing.T) {
	t.Parallel()
	dir := fakePlayer(t)
	writeFile(t, dir, "reader.html", readerHTML)
	mux := http.NewServeMux()
	if err := Register(mux, dir); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(mux)
	defer ts.Close()
	get := func(p string) (*http.Response, string) {
		t.Helper()
		resp, err := ts.Client().Get(ts.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, string(b)
	}
	for _, p := range []string{"/web/reader.html", "/web/reader", "/web/reader/", "/web/reader.html/", "/web/READER.html", "/web/Reader"} {
		resp, body := get(p)
		if resp.StatusCode != http.StatusOK || body != readerHTML {
			t.Errorf("GET %s = %d %.40q, want the reader document", p, resp.StatusCode, body)
			continue
		}
		h := resp.Header
		if got := h.Get("Content-Security-Policy"); got != readerPolicy("window.reader=1") {
			t.Errorf("GET %s policy = %s", p, got)
		}
		if h.Get("X-Frame-Options") != "SAMEORIGIN" || h.Get("Cache-Control") != "no-cache" ||
			h.Get("X-Content-Type-Options") != "nosniff" || !strings.HasPrefix(h.Get("Content-Type"), "text/html") {
			t.Errorf("GET %s headers = %v", p, h)
		}
	}
	// Revalidation: a 304 for the same version.
	resp, _ := get("/web/reader.html")
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/web/reader.html", nil)
	req.Header.Set("If-None-Match", resp.Header.Get("ETag"))
	if r2, err := ts.Client().Do(req); err != nil || r2.StatusCode != http.StatusNotModified {
		t.Fatalf("revalidation = %v %v, want 304", r2, err)
	}
	// The player's own documents keep their policy, byte for byte.
	index, _ := os.ReadFile(filepath.Join(dir, "index.html"))
	for _, p := range []string{"/web/", "/web/connect", "/web/library/1"} {
		resp, _ := get(p)
		if got := resp.Header.Get("Content-Security-Policy"); got != htmlCSP(index) {
			t.Errorf("GET %s policy = %s, want the player's", p, got)
		}
		if resp.Header.Get("X-Frame-Options") != "" {
			t.Errorf("GET %s sets X-Frame-Options itself", p)
		}
	}
	// A path that merely starts with the name is the player's.
	if resp, _ := get("/web/readers"); resp.Header.Get("Content-Security-Policy") != htmlCSP(index) {
		t.Errorf("/web/readers is not the player's route")
	}

	// Denied: no reader.html in the export is a 404, not the app shell.
	mux2 := http.NewServeMux()
	if err := Register(mux2, fakePlayer(t)); err != nil {
		t.Fatal(err)
	}
	ts2 := httptest.NewServer(mux2)
	defer ts2.Close()
	for _, p := range []string{"/web/reader.html", "/web/reader"} {
		resp, err := ts2.Client().Get(ts2.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s with no reader.html = %d, want 404", p, resp.StatusCode)
		}
	}
}

// TestConnectPageDropsOIDCIntent (audiosilo#202): a single sign-on that ends
// on the connect page's result panel drops the web player's intent held in the
// tab (src/components/connect/oidc-intent.ts's key), so the trip's tag isn't
// left for its start URL sent again from the history.
func TestConnectPageDropsOIDCIntent(t *testing.T) {
	t.Parallel()
	if js := readFile(t, "assets/connect.js"); !strings.Contains(js, `sessionStorage.removeItem("audiosilo.oidcIntent")`) {
		t.Error("connect.js no longer drops the player's single sign-on intent on #oidc=<reason>")
	}
}

// TestConnectPageSignInLinksAreFixed: the result panel's sign-in links go only
// to the player's or the console's own path, written in the script: nothing the
// fragment carries (#oidc=<reason>&from=) becomes an href.
func TestConnectPageSignInLinksAreFixed(t *testing.T) {
	t.Parallel()
	js := readFile(t, "assets/connect.js")
	calls := regexp.MustCompile(`(?m)^\s*addSignInLink\([^,]+, ([^,]+),`).FindAllStringSubmatch(js, -1)
	if len(calls) == 0 {
		t.Fatal("connect.js adds no sign-in link")
	}
	for _, m := range calls {
		if m[1] != `"/web/connect"` && m[1] != `"/admin/"` {
			t.Errorf("a sign-in link's href is %s, want the literal /web/connect or /admin/", m[1])
		}
	}
}

// TestConnectPageNamesWhatExists: every string the connect page's script or
// markup asks the dictionary for is in it (a plural by its .one form), and every
// element the script looks up by id is in the page, so a typed code's wording
// (server#386, retext) can't name a key or an element that isn't there.
func TestConnectPageNamesWhatExists(t *testing.T) {
	t.Parallel()
	js, html := readFile(t, "assets/connect.js"), readFile(t, "assets/index.html")
	// Split yields the text before the first block, then one piece per block: en first.
	blocks := langBlockRE.Split(readFile(t, "assets/i18n-dict.js"), -1)
	if len(blocks) < 3 {
		t.Fatal("could not find the language blocks")
	}
	en := dictKeys(blocks[1])
	var keys []string
	for _, re := range []*regexp.Regexp{
		regexp.MustCompile(`asI18n\.t\("([^"]+)"`),
		regexp.MustCompile(`retext\("[^"]+", "([^"]+)"\)`),
		regexp.MustCompile(`addSignInLink\([^)]*"(connect\.[^"]+)"\)`),
	} {
		for _, m := range re.FindAllStringSubmatch(js, -1) {
			keys = append(keys, m[1])
		}
	}
	for _, m := range regexp.MustCompile(`data-i18n="([^"]+)"`).FindAllStringSubmatch(html, -1) {
		keys = append(keys, m[1])
	}
	for _, k := range []string{"connect.phoneHeadingTyped", "connect.phoneBodyTyped", "connect.reopenHintTyped"} {
		if !strings.Contains(js, `"`+k+`"`) {
			t.Errorf("connect.js no longer words a typed code with %q", k)
		}
	}
	for _, k := range keys {
		if !en[k] && !en[k+".one"] {
			t.Errorf("the connect page asks for %q, which the dictionary lacks", k)
		}
	}
	for _, m := range regexp.MustCompile(`(?:getElementById|retext)\("([^"]+)"`).FindAllStringSubmatch(js, -1) {
		if !strings.Contains(html, `id="`+m[1]+`"`) {
			t.Errorf("connect.js looks up #%s, which index.html lacks", m[1])
		}
	}
}
