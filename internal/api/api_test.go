package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/auth"
	"github.com/kodestar/audiosilo-server/internal/backup"
	"github.com/kodestar/audiosilo-server/internal/bridge"
	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/config"
	"github.com/kodestar/audiosilo-server/internal/library"
	"github.com/kodestar/audiosilo-server/internal/media"
	"github.com/kodestar/audiosilo-server/internal/modules/builtin"
	"github.com/kodestar/audiosilo-server/internal/notify"
	"github.com/kodestar/audiosilo-server/internal/store"
	"github.com/kodestar/audiosilo-server/internal/store/storetest"
	"github.com/kodestar/audiosilo-server/internal/testwait"
	"github.com/kodestar/audiosilo-server/internal/web"
)

type testEnv struct {
	srv      *httptest.Server
	api      *API
	auth     *auth.Service
	cat      *catalog.Catalog
	cfg      *config.Config
	adminID  int64
	authCode string
	backups  *backup.Service
	notify   *notify.Service
	db       *store.DB
}

// credentialID is the id of tok, a token as the auth middleware resolves it.
func (e *testEnv) credentialID(t *testing.T, tok string) int64 {
	t.Helper()
	_, cred, err := e.auth.ResolveRequest(context.Background(), tok, auth.Presence{}, auth.KindSession, auth.KindAPI)
	if err != nil {
		t.Fatal(err)
	}
	return cred.ID
}

func newTestEnv(t *testing.T) *testEnv {
	return newTestEnvWith(t, nil)
}

// distinctMillis is time.Now that never answers the same millisecond twice, so
// two catalog writes a test makes back to back always stamp different times (the
// lists' and collections' fixed-width millisecond stamps would otherwise tie on
// a fast machine, and "updated_at moved" checks would flake). It waits for the
// next real millisecond rather than inventing one: a clock that ran ahead of
// time.Now would stamp a finish after the end of the period the handlers build
// from time.Now, and /me/stats and /me/goal would then miss it.
func distinctMillis() func() time.Time {
	var mu sync.Mutex
	var last time.Time
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		now := time.Now()
		if wait := last.Add(time.Millisecond).Sub(now); wait > 0 { // a millisecond apart: their stamps differ
			time.Sleep(wait)
			now = time.Now()
		}
		last = now
		return now
	}
}

// newTestEnvWith builds a test env, optionally mutating the config before the
// handler is constructed (needed for routes registered at build time, e.g. the
// demo root redirect).
func newTestEnvWith(t *testing.T, configure func(*config.Config)) *testEnv {
	t.Helper()
	ctx := context.Background()
	// A file-backed database, as in production: reads go to the read-only reader
	// pool, so a write routed through a read method fails here instead of passing
	// on :memory: (reader == writer) and failing in production.
	db := storetest.Open(t)

	authSvc := auth.New(db, time.Now)
	cat := catalog.New(db, distinctMillis())
	admin, _ := authSvc.CreateUser(ctx, "admin", "admin-password", auth.RoleAdmin)
	code, _ := authSvc.CreateAuthCode(ctx, admin.ID, "test", 0, 0)

	cfg := config.Default(t.TempDir())
	if configure != nil {
		configure(cfg)
	}
	scanner := library.NewScanner(cat, "", slog.Default())
	a := New(cfg, authSvc, cat, scanner, "", slog.Default())
	// Tests read a thumbnail's colour (and the version it moves) back at once:
	// a loaded -race run's write can take longer than production's bound,
	// which would drop the colour, not record it late.
	a.colorWriteWait = testwait.Scaled(10 * time.Second)
	// And the covers of one batch: a loaded -race run can take longer than
	// production's 2 s to make one, which would answer it as pending
	// (server#727). The request timeout still bounds it.
	a.coverBatchWait = requestTimeout
	// Backups and notifications as the launcher wires them (deliveries need Run;
	// tests that send start it).
	backups := backup.New(db, cfg.DataDir, "", slog.Default())
	// A backup a request started (POST /admin/backups answers before it is made)
	// finishes before the data folder goes: cleanups run last-registered first,
	// so this runs after the server closes and before t.TempDir's removal
	// (server#189: one outliving its test failed mid-write, or left the folder
	// not empty to remove).
	t.Cleanup(backups.Wait)
	// A remux, warm or rendition a request started finishes before the data
	// folder goes.
	t.Cleanup(func() { a.WaitMediaCaches(context.Background()) })
	ntf := notify.New(cat, "test", a.NotifyIdentity, slog.Default())
	t.Cleanup(ntf.Close) // the events still queued are recorded before the database closes
	a.SetRuntime(Runtime{Backups: backups, Notify: ntf})
	a.SetBridge(bridge.New(db, time.Now))
	if err := a.SetModules(builtin.Modules()); err != nil { // as the launcher does
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)
	return &testEnv{srv: srv, api: a, auth: authSvc, cat: cat, cfg: cfg, adminID: admin.ID, authCode: code,
		backups: backups, notify: ntf, db: db}
}

func (e *testEnv) do(t *testing.T, method, path, token, body string) (*http.Response, string) {
	t.Helper()
	return e.doHeaders(t, method, path, token, body, nil)
}

// doHeaders is do with extra request headers. A "Host" entry sets the request's
// Host (as a device on the home network would address the server).
func (e *testEnv) doHeaders(t *testing.T, method, path, token, body string, headers map[string]string) (*http.Response, string) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, r)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		if k == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b)
}

// redeemCode POSTs /auth/redeem and returns the status, the minted pairing
// token, and the advertised uses_remaining (nil = absent/unlimited) - the wire
// plumbing shared by every redeem/exchange test.
func (e *testEnv) redeemCode(t *testing.T, code string) (int, string, *int) {
	t.Helper()
	resp, b := e.do(t, "POST", "/api/v1/auth/redeem", "", `{"code":"`+code+`"}`)
	var out struct {
		PairingToken  string `json:"pairing_token"`
		UsesRemaining *int   `json:"uses_remaining"`
	}
	json.Unmarshal([]byte(b), &out)
	return resp.StatusCode, out.PairingToken, out.UsesRemaining
}

// exchangeToken POSTs /auth/exchange and returns the status and body (the
// session envelope, or the error message on refusal).
func (e *testEnv) exchangeToken(t *testing.T, pairingToken, device string) (int, string) {
	t.Helper()
	resp, b := e.exchangeAs(t, pairingToken, device, "")
	return resp.StatusCode, b
}

// exchangeAs is exchangeToken with the device's sign-in key, answering the
// whole response.
func (e *testEnv) exchangeAs(t *testing.T, pairingToken, device, deviceID string) (*http.Response, string) {
	t.Helper()
	return e.do(t, "POST", "/api/v1/auth/exchange", "",
		`{"pairing_token":"`+pairingToken+`","device_name":"`+device+`","device_id":"`+deviceID+`"}`)
}

func TestServerInfoPublic(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	resp, body := e.do(t, "GET", "/api/v1/server", "", "")
	if resp.StatusCode != 200 || !strings.Contains(body, "AudioSilo") {
		t.Fatalf("server info: %d %s", resp.StatusCode, body)
	}
}

// TestServerIDInResponses covers that the stable per-install identity is advertised
// on /server AND handed back at pairing (exchange), so a client can key its
// per-server state the moment it pairs without a second request.
func TestServerIDInResponses(t *testing.T) {
	t.Parallel()
	e := newTestEnvWith(t, func(c *config.Config) { c.ServerID = "srv-test-id" })

	_, body := e.do(t, "GET", "/api/v1/server", "", "")
	if !strings.Contains(body, `"server_id":"srv-test-id"`) {
		t.Fatalf("/server missing server_id: %s", body)
	}

	_, ptok, _ := e.redeemCode(t, e.authCode)
	status, exBody := e.exchangeToken(t, ptok, "device")
	if status != 200 || !strings.Contains(exBody, `"server_id":"srv-test-id"`) {
		t.Fatalf("exchange missing server_id: %d %s", status, exBody)
	}
}

func TestUnauthenticatedRejected(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	if resp, _ := e.do(t, "GET", "/api/v1/libraries", "", ""); resp.StatusCode != 401 {
		t.Fatalf("expected 401, got %d", resp.StatusCode)
	}
}

// TestRedeemPayloadAppAndRole (server#367): a redeemed invite carries where to
// get the app (App Store, Google Play, the APK's release page) and says
// whether it pairs an admin, so the connect page offers the console only to
// one: an admin's invite answers admin true, a listener's leaves it out.
func TestRedeemPayloadAppAndRole(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	listener, err := e.auth.CreateUser(ctx, "listener", "", auth.RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	invite, err := e.auth.CreateInvite(ctx, listener.ID, "", 3, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	type payload struct {
		Admin *bool `json:"admin"`
		Links struct {
			Web, Admin, IOS, Android, APK string
		} `json:"links"`
	}
	redeem := func(code string) payload {
		t.Helper()
		resp, body := e.do(t, "POST", "/api/v1/auth/redeem", "", `{"code":"`+code+`"}`)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("redeem: %d %s", resp.StatusCode, body)
		}
		var p payload
		if err := json.Unmarshal([]byte(body), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	admin := redeem(e.authCode)
	if admin.Admin == nil || !*admin.Admin {
		t.Fatalf("an admin's invite: admin = %v, want true", admin.Admin)
	}
	if l := admin.Links; l.IOS != appStoreURL || l.Android != googlePlayURL || l.APK != apkReleaseURL ||
		!strings.HasSuffix(l.Web, "/web") || !strings.HasSuffix(l.Admin, "/admin") {
		t.Fatalf("links = %+v", l)
	}
	if !strings.HasPrefix(appStoreURL, "https://apps.apple.com/") || !strings.HasPrefix(googlePlayURL, "https://play.google.com/") ||
		!strings.HasSuffix(apkReleaseURL, "/releases/latest") {
		t.Fatal("the store links must be the stores' own https pages")
	}
	if got := redeem(invite.Code); got.Admin != nil {
		t.Fatalf("a listener's invite: admin = %v, want it absent", *got.Admin)
	}
}

// TestConnectPageStoreLinks: the connect page shows where to get the app
// before any redeem, with the same links the pairing payload carries, and
// keeps the console's button hidden until a redeem says the invite is an
// admin's (connect.js).
func TestConnectPageStoreLinks(t *testing.T) {
	t.Parallel()
	b, err := web.Asset("index.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(b)
	for _, u := range []string{appStoreURL, googlePlayURL, apkReleaseURL} {
		if !strings.Contains(html, `href="`+u+`"`) {
			t.Errorf("index.html does not link %s", u)
		}
	}
	if !regexp.MustCompile(`id="link-admin" class="[^"]*\bhidden\b`).MatchString(html) {
		t.Error("the console's button must start hidden")
	}
}

func TestRedeemExchangeFlow(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	resp, body := e.do(t, "POST", "/api/v1/auth/redeem", "", `{"code":"`+e.authCode+`"}`)
	if resp.StatusCode != 200 {
		t.Fatalf("redeem: %d %s", resp.StatusCode, body)
	}
	var redeem struct {
		PairingToken string `json:"pairing_token"`
		PNGDataURI   string `json:"qr_png_data_uri"`
	}
	json.Unmarshal([]byte(body), &redeem)
	if redeem.PairingToken == "" || !strings.HasPrefix(redeem.PNGDataURI, "data:image/png;base64,") {
		t.Fatalf("missing pairing token or QR: %s", body)
	}

	_, body = e.exchangeToken(t, redeem.PairingToken, "phone")
	var ex struct {
		Token string `json:"token"`
	}
	json.Unmarshal([]byte(body), &ex)
	if ex.Token == "" {
		t.Fatalf("no session token: %s", body)
	}
	// The session token authenticates /me.
	if resp, _ := e.do(t, "GET", "/api/v1/me", ex.Token, ""); resp.StatusCode != 200 {
		t.Fatalf("me: %d", resp.StatusCode)
	}
	// An invite-derived pairing token is NOT single-use: it stays valid for as
	// long as the invite has uses left (the bootstrap code is unlimited), so
	// another device can scan the same QR.
	if status, body := e.exchangeToken(t, redeem.PairingToken, "tablet"); status != 200 {
		t.Fatalf("second device on the same QR: %d %s", status, body)
	}
}

// TestPairTokenSingleUse: tokens from POST /auth/pair (add-a-device from an
// existing session) have no parent invite and stay strictly single-use
// (allowed + denied).
func TestPairTokenSingleUse(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	member, _ := e.auth.CreateUser(ctx, "member", "", auth.RoleUser)
	memberTok, _ := e.auth.IssueToken(ctx, member.ID, auth.KindSession, "t", 0)

	resp, body := e.do(t, "POST", "/api/v1/auth/pair", memberTok, "")
	if resp.StatusCode != 200 {
		t.Fatalf("pair: %d %s", resp.StatusCode, body)
	}
	var pair struct {
		PairingToken  string `json:"pairing_token"`
		UsesRemaining *int   `json:"uses_remaining"`
		CodeExpiresAt string `json:"code_expires_at"`
	}
	json.Unmarshal([]byte(body), &pair)
	if pair.PairingToken == "" {
		t.Fatalf("no pairing token: %s", body)
	}
	// The invite-budget fields describe a parent invite; /auth/pair has none.
	if pair.UsesRemaining != nil || pair.CodeExpiresAt != "" {
		t.Fatalf("pair payload should carry no invite budget: %s", body)
	}
	if status, _ := e.exchangeToken(t, pair.PairingToken, "d1"); status != 200 {
		t.Fatalf("first exchange: %d", status)
	}
	if status, _ := e.exchangeToken(t, pair.PairingToken, "d2"); status != 401 {
		t.Fatalf("expected pair token to be single-use, got %d", status)
	}
}

func TestPathTraversalRejected(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	root, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "library"))
	lib, _ := e.cat.CreateLibrary(ctx, catalog.Library{Name: "Main", Root: root})
	token, _ := e.auth.IssueToken(ctx, e.adminID, auth.KindSession, "t", 0)

	path := "/api/v1/libraries/" + strconv.FormatInt(lib.ID, 10) + "/fs?path=../../../etc"
	if resp, _ := e.do(t, "GET", path, token, ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for traversal, got %d", resp.StatusCode)
	}
}

func TestBrowseFSAnnotatesIndexedBooks(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	root, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "library"))
	lib, _ := e.cat.CreateLibrary(ctx, catalog.Library{Name: "Main", Root: root})
	// Index it so the hybrid view has book ids to attach.
	if _, err := library.NewScanner(e.cat, "", slog.Default()).Scan(ctx, *lib); err != nil {
		t.Fatal(err)
	}
	token, _ := e.auth.IssueToken(ctx, e.adminID, auth.KindSession, "t", 0)

	// A book is its folder (folder = one book), so browsing the series folder shows
	// the "Cradle" directory annotated as a book with metadata.
	_, body := e.do(t, "GET", "/api/v1/libraries/"+strconv.FormatInt(lib.ID, 10)+"/fs?path=Will%20Wight", token, "")
	var listing struct {
		Entries []struct {
			Name   string `json:"name"`
			IsDir  bool   `json:"is_dir"`
			IsBook bool   `json:"is_book"`
			Title  string `json:"title"`
			Author string `json:"author"`
		} `json:"entries"`
	}
	if err := json.Unmarshal([]byte(body), &listing); err != nil {
		t.Fatalf("decode: %v (%s)", err, body)
	}
	var cradle *struct {
		Name   string `json:"name"`
		IsDir  bool   `json:"is_dir"`
		IsBook bool   `json:"is_book"`
		Title  string `json:"title"`
		Author string `json:"author"`
	}
	for i := range listing.Entries {
		if listing.Entries[i].Name == "Cradle" {
			cradle = &listing.Entries[i]
		}
	}
	if cradle == nil {
		t.Fatalf("expected a Cradle entry (%s)", body)
	}
	if !cradle.IsDir || !cradle.IsBook || cradle.Title == "" || cradle.Author != "Will Wight" {
		t.Fatalf("Cradle folder not annotated as a book: %+v", *cradle)
	}
}

// TestItemCaseVariantPathNotIndexed (CONNECT-04): on a case-insensitive
// filesystem (macOS's, Windows' defaults) a case-variant ?path= opens the same
// folder, but the on-demand index takes only the on-disk spelling, so any user's
// variant is a 404 and adds no duplicate book (denied); the on-disk spelling
// resolves (allowed). On a case-sensitive filesystem (Linux CI) the variant is
// simply absent and the test proves nothing, so it skips there; the spelling
// check itself is library's TestDirPresentSpelling, on any filesystem.
func TestItemCaseVariantPathNotIndexed(t *testing.T) {
	t.Parallel()
	root, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "library"))
	if _, err := os.Stat(filepath.Join(root, "WILL WIGHT")); err != nil {
		t.Skip("case-sensitive filesystem: a case variant opens nothing")
	}
	e := newTestEnv(t)
	ctx := context.Background()
	lib, _ := e.cat.CreateLibrary(ctx, catalog.Library{Name: "Main", Root: root})
	if _, err := library.NewScanner(e.cat, "", slog.Default()).Scan(ctx, *lib); err != nil {
		t.Fatal(err)
	}
	user, _ := e.auth.CreateUser(ctx, "alex", "alex-password", auth.RoleUser)
	if err := e.cat.GrantWholeLibrary(ctx, user.ID, lib.ID); err != nil {
		t.Fatal(err)
	}
	token, _ := e.auth.IssueToken(ctx, user.ID, auth.KindSession, "t", 0)
	count := func() int {
		page, err := e.cat.ListBooks(ctx, catalog.ListOptions{LibraryID: lib.ID})
		if err != nil {
			t.Fatal(err)
		}
		return len(page.Books)
	}
	before := count()
	item := "/api/v1/libraries/" + strconv.FormatInt(lib.ID, 10) + "/item?path="

	for _, variant := range []string{
		"WILL WIGHT/Cradle/01 - Unsouled.m4b",
		"Will Wight/CRADLE/01 - Unsouled.m4b",
		"Will Wight/Cradle/01 - UNSOULED.m4b",
		"will wight/cradle",
	} {
		if resp, body := e.do(t, "GET", item+url.QueryEscape(variant), token, ""); resp.StatusCode != http.StatusNotFound {
			t.Fatalf("variant %q = %d %s, want 404", variant, resp.StatusCode, body)
		}
	}
	if got := count(); got != before {
		t.Fatalf("a case-variant path added a book: %d books, had %d", got, before)
	}
	if resp, body := e.do(t, "GET", item+url.QueryEscape("Will Wight/Cradle/01 - Unsouled.m4b"), token, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("on-disk spelling = %d %s, want 200", resp.StatusCode, body)
	}
}

func TestItemResolvesOnDemand(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	root, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "library"))
	lib, _ := e.cat.CreateLibrary(ctx, catalog.Library{Name: "Main", Root: root})
	token, _ := e.auth.IssueToken(ctx, e.adminID, auth.KindSession, "t", 0)

	// No scan has run. Requesting an item by path must index it on the fly.
	path := "/api/v1/libraries/" + strconv.FormatInt(lib.ID, 10) + "/item?path=" +
		url.QueryEscape("Will Wight/Cradle/01 - Unsouled.m4b")
	resp, body := e.do(t, "GET", path, token, "")
	if resp.StatusCode != 200 {
		t.Fatalf("item: %d %s", resp.StatusCode, body)
	}
	var book struct {
		Title  string `json:"title"`
		Author string `json:"author"`
	}
	json.Unmarshal([]byte(body), &book)
	if book.Title != "Unsouled" || book.Author != "Will Wight" {
		t.Fatalf("unexpected item: %+v (%s)", book, body)
	}

	// A path with no book yields 404 (not a 500).
	bad := "/api/v1/libraries/" + strconv.FormatInt(lib.ID, 10) + "/item?path=" + url.QueryEscape("Will Wight")
	if resp, _ := e.do(t, "GET", bad, token, ""); resp.StatusCode != 404 {
		t.Fatalf("expected 404 for non-book path, got %d", resp.StatusCode)
	}
}

func TestScopedShareAccess(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	root, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "library"))
	lib, _ := e.cat.CreateLibrary(ctx, catalog.Library{Name: "Main", Root: root})
	if _, err := library.NewScanner(e.cat, "", slog.Default()).Scan(ctx, *lib); err != nil {
		t.Fatal(err)
	}

	// A non-admin user granted only the "Will Wight" subtree.
	kid, _ := e.auth.CreateUser(ctx, "kid", "kid-password", auth.RoleUser)
	share, _ := e.cat.CreateShare(ctx, catalog.Share{Name: "Wight only"})
	e.cat.AddSharePath(ctx, share.ID, catalog.PathRule{LibraryID: lib.ID, Path: "Will Wight"})
	e.cat.GrantShare(ctx, kid.ID, share.ID)
	token, _ := e.auth.IssueToken(ctx, kid.ID, auth.KindSession, "t", 0)
	libPath := "/api/v1/libraries/" + strconv.FormatInt(lib.ID, 10)

	// Browsing the root shows only the granted branch.
	_, body := e.do(t, "GET", libPath+"/fs", token, "")
	if strings.Contains(body, "Brandon Sanderson") || !strings.Contains(body, "Will Wight") {
		t.Fatalf("filtered browse leaked or hid content: %s", body)
	}

	// Can play a book within the grant.
	in := libPath + "/stream?path=" + url.QueryEscape("Will Wight/Cradle/01 - Unsouled.m4b")
	if resp, _ := e.do(t, "GET", in, token, ""); resp.StatusCode != 200 {
		t.Fatalf("expected to stream a granted book, got %d", resp.StatusCode)
	}

	// Cannot touch content outside the grant.
	out := libPath + "/item?path=" + url.QueryEscape("Brandon Sanderson/Mistborn/01 - The Final Empire.m4b")
	if resp, _ := e.do(t, "GET", out, token, ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 outside the grant, got %d", resp.StatusCode)
	}

	// Progress round-trips by path for a granted book.
	prog := libPath + "/progress?path=" + url.QueryEscape("Will Wight/Cradle/01 - Unsouled.m4b")
	if resp, _ := e.do(t, "PUT", prog, token, `{"position":12.5,"duration":120}`); resp.StatusCode != 200 {
		t.Fatalf("put progress: %d", resp.StatusCode)
	}
	_, body = e.do(t, "GET", prog, token, "")
	if !strings.Contains(body, "12.5") {
		t.Fatalf("progress did not round-trip: %s", body)
	}
}

func TestFavourites(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	root, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "library"))
	lib, _ := e.cat.CreateLibrary(ctx, catalog.Library{Name: "Main", Root: root})
	if _, err := library.NewScanner(e.cat, "", slog.Default()).Scan(ctx, *lib); err != nil {
		t.Fatal(err)
	}

	// A non-admin granted only the "Will Wight" subtree.
	kid, _ := e.auth.CreateUser(ctx, "kid", "kid-password", auth.RoleUser)
	share, _ := e.cat.CreateShare(ctx, catalog.Share{Name: "Wight only"})
	e.cat.AddSharePath(ctx, share.ID, catalog.PathRule{LibraryID: lib.ID, Path: "Will Wight"})
	e.cat.GrantShare(ctx, kid.ID, share.ID)
	token, _ := e.auth.IssueToken(ctx, kid.ID, auth.KindSession, "t", 0)
	libPath := "/api/v1/libraries/" + strconv.FormatInt(lib.ID, 10)

	// Favourite a folder within the grant (allowed).
	fav := libPath + "/favourites?path=" + url.QueryEscape("Will Wight/Cradle")
	if resp, b := e.do(t, "POST", fav, token, ""); resp.StatusCode != http.StatusCreated {
		t.Fatalf("favourite a granted path: %d %s", resp.StatusCode, b)
	}
	// Idempotent: re-favouriting still succeeds.
	if resp, _ := e.do(t, "POST", fav, token, ""); resp.StatusCode != http.StatusCreated {
		t.Fatalf("re-favourite should be idempotent, got %d", resp.StatusCode)
	}

	// It comes back in the cross-library list.
	_, body := e.do(t, "GET", "/api/v1/me/favourites", token, "")
	if !strings.Contains(body, "Will Wight/Cradle") {
		t.Fatalf("favourite not listed: %s", body)
	}

	// Denied: favouriting a path outside the grant is forbidden and never stored.
	out := libPath + "/favourites?path=" + url.QueryEscape("Brandon Sanderson/Mistborn")
	if resp, _ := e.do(t, "POST", out, token, ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 favouriting outside the grant, got %d", resp.StatusCode)
	}
	if _, body := e.do(t, "GET", "/api/v1/me/favourites", token, ""); strings.Contains(body, "Brandon Sanderson") {
		t.Fatalf("forbidden favourite leaked into the list: %s", body)
	}

	// Remove round-trips by path.
	if resp, _ := e.do(t, "DELETE", fav, token, ""); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete favourite: %d", resp.StatusCode)
	}
	if _, body := e.do(t, "GET", "/api/v1/me/favourites", token, ""); strings.Contains(body, "Will Wight/Cradle") {
		t.Fatalf("favourite not removed: %s", body)
	}
}

func TestCreateAuthCodeUsesAndExpiry(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	member, _ := e.auth.CreateUser(ctx, "member", "", auth.RoleUser)
	adminTok, _ := e.auth.IssueToken(ctx, e.adminID, auth.KindSession, "t", 0)
	codePath := "/api/v1/admin/users/" + strconv.FormatInt(member.ID, 10) + "/authcode"

	mintCode := func(body string) string {
		t.Helper()
		resp, b := e.do(t, "POST", codePath, adminTok, body)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create authcode: %d %s", resp.StatusCode, b)
		}
		var out struct {
			AuthCode string `json:"auth_code"`
		}
		json.Unmarshal([]byte(b), &out)
		if out.AuthCode == "" {
			t.Fatalf("no auth_code in response: %s", b)
		}
		return out.AuthCode
	}
	// Explicit 0 = unlimited uses / no expiry must pass through (not clobbered to
	// the bounded default), so the same code redeems repeatedly and reports no
	// use budget.
	unlimited := mintCode(`{"max_uses":0,"ttl_days":0}`)
	for i := 0; i < 3; i++ {
		got, _, remaining := e.redeemCode(t, unlimited)
		if got != http.StatusOK {
			t.Fatalf("unlimited code redeem #%d = %d, want 200", i+1, got)
		}
		if remaining != nil {
			t.Fatalf("unlimited code should report no uses_remaining, got %d", *remaining)
		}
	}

	// Omitting the fields applies the bounded default (5 uses). Uses are claimed
	// at exchange, not redeem: ONE redeem's QR token pairs 5 devices, the 6th
	// exchange is refused as spent, and then the invite itself no longer redeems.
	bounded := mintCode(`{}`)
	status, tok, remaining := e.redeemCode(t, bounded)
	if status != http.StatusOK {
		t.Fatalf("bounded code redeem = %d, want 200", status)
	}
	if remaining == nil || *remaining != defaultAuthCodeMaxUses {
		t.Fatalf("uses_remaining = %v, want %d", remaining, defaultAuthCodeMaxUses)
	}
	for i := 0; i < defaultAuthCodeMaxUses; i++ {
		if got, b := e.exchangeToken(t, tok, "device"+strconv.Itoa(i)); got != http.StatusOK {
			t.Fatalf("exchange #%d = %d %s, want 200", i+1, got, b)
		}
	}
	got, b := e.exchangeToken(t, tok, "one-too-many")
	if got != http.StatusUnauthorized || !strings.Contains(b, `"code":"invite_used"`) {
		t.Fatalf("exchange past the use limit = %d %s, want 401 invite_used", got, b)
	}
	// The spent invite no longer redeems, and says it was used up (the connect
	// page's "already used"); a code that never existed says nothing more.
	if resp, b := e.do(t, "POST", "/api/v1/auth/redeem", "", `{"code":"`+bounded+`"}`); resp.StatusCode != http.StatusUnauthorized ||
		!strings.Contains(b, `"code":"invite_used"`) {
		t.Fatalf("redeem of a spent invite = %d %s, want 401 invite_used", resp.StatusCode, b)
	}
	if resp, b := e.do(t, "POST", "/api/v1/auth/redeem", "", `{"code":"NOPE-NOPE-NOPE-NOPE"}`); resp.StatusCode != http.StatusUnauthorized ||
		strings.Contains(b, `"code"`) {
		t.Fatalf("redeem of an unknown code = %d %s, want 401 with no code", resp.StatusCode, b)
	}
}

func TestInviteExchangeRetries(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	code, err := e.auth.CreateAuthCode(t.Context(), e.adminID, "invite", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	status, pair, _ := e.redeemCode(t, code)
	if status != http.StatusOK {
		t.Fatalf("redeem: %d", status)
	}
	const device = "device-random-key-0123456789"
	var bearers []string
	for i := range 2 {
		resp, b := e.exchangeAs(t, pair, "phone", device)
		var got struct {
			Token string `json:"token"`
		}
		if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(b), &got) != nil || got.Token == "" {
			t.Fatalf("exchange: %d, want a session", resp.StatusCode)
		}
		bearers = append(bearers, got.Token)
		if i > 0 {
			continue
		}
		// Within the retry's minute, another device holding the same pairing
		// token is told only that the invite is used, never that a device used
		// it, and gets no session.
		for _, other := range []string{"another-device-key-0123", ""} {
			resp, b := e.exchangeAs(t, pair, "laptop", other)
			if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get(headerUnauthorized) != codeInviteUsed ||
				strings.Contains(b, codeInviteUsedByDevice) || strings.Contains(b, `"token"`) {
				t.Fatalf("other device %q: %d, %q, %s", other, resp.StatusCode, resp.Header.Get(headerUnauthorized), b)
			}
		}
	}
	if bearers[0] == bearers[1] {
		t.Fatal("replay answered the same bearer")
	}
	if resp, _ := e.do(t, "GET", "/api/v1/me", bearers[0], ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("first bearer after replay: %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "GET", "/api/v1/me", bearers[1], ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("replayed bearer: %d", resp.StatusCode)
	}
	resp, b := e.exchangeAs(t, pair, "phone", device)
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get(headerUnauthorized) != codeInviteUsedByDevice ||
		!strings.Contains(b, `"code":"invite_used_by_this_device"`) {
		t.Fatalf("spent retry: %d, %q, %s", resp.StatusCode, resp.Header.Get(headerUnauthorized), b)
	}
}

// A lost exchange answer, then a reload: the player redeems the single-use
// invite again (200 while the replay is open, no uses left) and exchanges the
// new pairing token with the same device key, getting its session back
// (server#621). Another device gets nothing from the new token, and once the
// replay is spent the invite no longer redeems.
func TestInviteExchangeRetryAfterARedeem(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	code, err := e.auth.CreateAuthCode(t.Context(), e.adminID, "invite", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	const device = "device-random-key-0123456789"
	_, pair, _ := e.redeemCode(t, code)
	if resp, b := e.exchangeAs(t, pair, "phone", device); resp.StatusCode != http.StatusOK {
		t.Fatalf("exchange: %d %s", resp.StatusCode, b)
	}
	status, reload, remaining := e.redeemCode(t, code)
	if status != http.StatusOK || reload == "" || remaining == nil || *remaining != 0 {
		t.Fatalf("redeem after a lost answer = %d, uses_remaining %v; want 200 with none left", status, remaining)
	}
	if resp, b := e.exchangeAs(t, reload, "laptop", "another-device-key-0123"); resp.StatusCode != http.StatusUnauthorized ||
		resp.Header.Get(headerUnauthorized) != codeInviteUsed || strings.Contains(b, `"token"`) {
		t.Fatalf("other device through the new token: %d %s", resp.StatusCode, b)
	}
	resp, b := e.exchangeAs(t, reload, "phone", device)
	var got struct {
		Token string `json:"token"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(b), &got) != nil || got.Token == "" {
		t.Fatalf("replay through the new token: %d %s", resp.StatusCode, b)
	}
	if resp, _ := e.do(t, "GET", "/api/v1/me", got.Token, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("replayed bearer: %d", resp.StatusCode)
	}
	codes, err := e.auth.ListAuthCodes(t.Context(), e.adminID)
	if i := slices.IndexFunc(codes, func(c auth.AuthCode) bool { return c.Label == "invite" }); err != nil || i < 0 || codes[i].Uses != 1 {
		t.Fatalf("uses after the replay: %+v, %v", codes, err)
	}
	if resp, b := e.do(t, "POST", "/api/v1/auth/redeem", "", `{"code":"`+code+`"}`); resp.StatusCode != http.StatusUnauthorized ||
		!strings.Contains(b, `"code":"invite_used"`) {
		t.Fatalf("redeem after the replay = %d %s, want 401 invite_used", resp.StatusCode, b)
	}
}

// A redeem the database fails to answer (here the read of a used-up invite's
// open replay) is a 500 that charges nothing, not a refusal: eleven of them
// leave the address able to redeem.
func TestRedeemDatabaseFailureIsNotARefusal(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	code, err := e.auth.CreateAuthCode(t.Context(), e.adminID, "invite", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, pair, _ := e.redeemCode(t, code)
	if resp, b := e.exchangeAs(t, pair, "phone", "device-random-key-0123456789"); resp.StatusCode != http.StatusOK {
		t.Fatalf("exchange: %d %s", resp.StatusCode, b)
	}
	if _, err := e.db.ExecContext(t.Context(), `ALTER TABLE invite_exchanges RENAME TO invite_exchanges_gone`); err != nil {
		t.Fatal(err)
	}
	for i := range 11 {
		if resp, b := e.do(t, "POST", "/api/v1/auth/redeem", "", `{"code":"`+code+`"}`); resp.StatusCode != http.StatusInternalServerError ||
			resp.Header.Get(headerUnauthorized) != "" {
			t.Fatalf("redeem %d with the replay read failing = %d %s, want 500", i+1, resp.StatusCode, b)
		}
	}
	if status, _, _ := e.redeemCode(t, e.authCode); status != http.StatusOK {
		t.Fatalf("a good code after the failures = %d, want 200 (nothing charged)", status)
	}
}

// A logout admitted by the middleware must sign out that device even when
// an invite replay rotates its bearer before the handler's durable write.
func TestLogoutAcrossInviteReplay(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := t.Context()
	code, err := e.auth.CreateAuthCode(ctx, e.adminID, "invite", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, pair, _ := e.redeemCode(t, code)
	exchange := func() string {
		t.Helper()
		res, err := e.auth.ConsumePairing(ctx, pair, "phone", "device-random-key-0123456789")
		if err != nil {
			t.Fatal(err)
		}
		return res.Token
	}
	first := exchange()
	req := httptest.NewRequest("POST", "/api/v1/auth/logout", nil)
	req.Header.Set("Authorization", "Bearer "+first)
	rec := httptest.NewRecorder()
	var rotated string
	e.api.requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The replay committed after the middleware read the token and before
		// its touch (a used bearer is never rotated): clear the touch it left.
		if _, err := e.db.ExecContext(ctx, `UPDATE tokens SET last_seen = NULL WHERE id = ?`, credentialFrom(r.Context()).ID); err != nil {
			t.Fatal(err)
		}
		rotated = exchange()
		e.api.handleLogout(w, r)
	})).ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent || rotated == "" {
		t.Fatalf("logout across rotation: %d", rec.Code)
	}
	for _, token := range []string{first, rotated} {
		if resp, _ := e.do(t, "GET", "/api/v1/me", token, ""); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("signed out bearer: %d", resp.StatusCode)
		}
	}

	// An API key can still log itself out, keeping the session that minted it.
	other := e.session(t, e.adminID)
	key, _, err := e.auth.IssueAPIToken(ctx, e.adminID, e.credentialID(t, other), "dashboard")
	if err != nil {
		t.Fatal(err)
	}
	if resp, _ := e.do(t, "POST", "/api/v1/auth/logout", key, ""); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("key logout: %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "GET", "/api/v1/me", key, ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("key after logout: %d", resp.StatusCode)
	}
	if resp, _ := e.do(t, "GET", "/api/v1/me", other, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("another session after logout: %d", resp.StatusCode)
	}
}

// An exchange whose invite expired after its QR was opened says so with the
// code redeem answers (server#255), so the player can say "ask for a new
// invite"; an unknown pairing token carries no code.
func TestExchangeExpiredInvite(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	member, _ := e.auth.CreateUser(ctx, "member", "", auth.RoleUser)
	code, err := e.auth.CreateAuthCode(ctx, member.ID, "invite", 5, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	status, tok, _ := e.redeemCode(t, code)
	if status != http.StatusOK {
		t.Fatalf("redeem = %d", status)
	}
	if _, err := e.db.ExecContext(ctx, `UPDATE auth_codes SET expires_at = ? WHERE user_id = ?`,
		time.Now().Add(-time.Minute).UTC().Format(time.RFC3339), member.ID); err != nil {
		t.Fatal(err)
	}
	if got, b := e.exchangeToken(t, tok, "late"); got != http.StatusUnauthorized || !strings.Contains(b, `"code":"invite_expired"`) {
		t.Fatalf("exchange of an expired invite = %d %s, want 401 invite_expired", got, b)
	}
	if got, b := e.exchangeToken(t, "not-a-token", "d"); got != http.StatusUnauthorized || strings.Contains(b, `"code"`) {
		t.Fatalf("exchange of an unknown token = %d %s, want 401 with no code", got, b)
	}
}

// TestExchangeSessionWriteFailureSpendsNothing: the claim (or the revoke) and
// the session are one transaction, so a session that can't be written answers
// 500 and leaves the pairing token unspent and the invite's one use unclaimed;
// allowed: the same tokens exchange once the write works again.
func TestExchangeSessionWriteFailureSpendsNothing(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	member, _ := e.auth.CreateUser(ctx, "member", "", auth.RoleUser)
	code, err := e.auth.CreateAuthCode(ctx, member.ID, "invite", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, invited, _ := e.redeemCode(t, code)
	unlinked, err := e.auth.IssueToken(ctx, member.ID, auth.KindPairing, "", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.ExecContext(ctx, `CREATE TRIGGER no_sessions BEFORE INSERT ON tokens WHEN NEW.kind = 'session'
		BEGIN SELECT RAISE(ABORT, 'no sessions'); END`); err != nil {
		t.Fatal(err)
	}
	tokens := map[string]string{"invite": invited, "unlinked": unlinked}
	for name, tok := range tokens {
		if status, body := e.exchangeToken(t, tok, "d"); status != http.StatusInternalServerError {
			t.Fatalf("%s with no session written = %d %s, want 500", name, status, body)
		}
	}
	if _, err := e.db.ExecContext(ctx, `DROP TRIGGER no_sessions`); err != nil {
		t.Fatal(err)
	}
	for name, tok := range tokens {
		if status, body := e.exchangeToken(t, tok, "d"); status != http.StatusOK {
			t.Fatalf("%s once the write works = %d %s, want 200", name, status, body)
		}
	}
}

// TestMultipleRedeemsShareCap: opening the invite link more than once mints
// distinct pairing tokens that all draw on the SAME invite budget - the cap
// binds across tokens, not per token.
func TestMultipleRedeemsShareCap(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	member, _ := e.auth.CreateUser(ctx, "member", "", auth.RoleUser)
	code, err := e.auth.CreateAuthCode(ctx, member.ID, "invite", 2, 0)
	if err != nil {
		t.Fatal(err)
	}

	redeemToken := func() string {
		t.Helper()
		status, tok, _ := e.redeemCode(t, code)
		if status != http.StatusOK {
			t.Fatalf("redeem: %d", status)
		}
		return tok
	}
	exchange := func(tok string) int {
		t.Helper()
		status, _ := e.exchangeToken(t, tok, "d")
		return status
	}

	a, b := redeemToken(), redeemToken()
	if a == b {
		t.Fatal("each redeem should mint a distinct pairing token")
	}
	if got := exchange(a); got != http.StatusOK {
		t.Fatalf("exchange A = %d, want 200", got)
	}
	if got := exchange(b); got != http.StatusOK {
		t.Fatalf("exchange B = %d, want 200", got)
	}
	// Two uses spent: both tokens are dead now, whichever is presented.
	if got := exchange(a); got != http.StatusUnauthorized {
		t.Fatalf("exchange A past cap = %d, want 401", got)
	}
	if got := exchange(b); got != http.StatusUnauthorized {
		t.Fatalf("exchange B past cap = %d, want 401", got)
	}
}

// TestExchangeDisabledUserRefusedNoBurn: disabling an account kills its
// outstanding pairing QR at the exchange step without burning an invite use;
// re-enabling restores it (allowed + denied).
func TestExchangeDisabledUserRefusedNoBurn(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	member, _ := e.auth.CreateUser(ctx, "member", "", auth.RoleUser)
	code, err := e.auth.CreateAuthCode(ctx, member.ID, "invite", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	status, ptok, _ := e.redeemCode(t, code)
	if status != http.StatusOK {
		t.Fatalf("redeem: %d", status)
	}

	if err := e.auth.UpdateUser(ctx, member.ID, auth.UserChanges{Disabled: new(true)}); err != nil {
		t.Fatal(err)
	}
	if status, _ := e.exchangeToken(t, ptok, "d"); status != http.StatusUnauthorized {
		t.Fatalf("disabled exchange = %d, want 401", status)
	}
	codes, _ := e.auth.ListAuthCodes(ctx, member.ID)
	if len(codes) != 1 || codes[0].Uses != 0 {
		t.Fatalf("refused exchange must not burn a use: %+v", codes)
	}
	if err := e.auth.UpdateUser(ctx, member.ID, auth.UserChanges{Disabled: new(false)}); err != nil {
		t.Fatal(err)
	}
	if status, _ := e.exchangeToken(t, ptok, "d"); status != http.StatusOK {
		t.Fatalf("exchange after re-enable = %d, want 200", status)
	}
	if codes, _ := e.auth.ListAuthCodes(ctx, member.ID); codes[0].Uses != 1 {
		t.Fatalf("successful exchange should claim the use: %+v", codes)
	}
}

// TestUpdateUserShortPasswordRejected covers the writeUserError mapping for the
// password-length rule: a too-short password on PATCH /admin/users/{id} must be a
// 400 (validation) carrying the reason, not a generic 500.
func TestUpdateUserShortPasswordRejected(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	member, _ := e.auth.CreateUser(ctx, "member", "", auth.RoleUser)
	adminTok, _ := e.auth.IssueToken(ctx, e.adminID, auth.KindSession, "t", 0)
	path := "/api/v1/admin/users/" + strconv.FormatInt(member.ID, 10)

	resp, body := e.do(t, "PATCH", path, adminTok, `{"password":"short"}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("short password update = %d, want 400 (%s)", resp.StatusCode, body)
	}
	if !strings.Contains(body, "at least") {
		t.Fatalf("expected the password-length reason in the body, got %s", body)
	}

	// A sufficiently long password is accepted.
	if resp, body := e.do(t, "PATCH", path, adminTok, `{"password":"longenough"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("valid password update = %d, want 200 (%s)", resp.StatusCode, body)
	}
}

func TestLoginLockout(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	// Exhaust the failure budget with wrong passwords.
	var last int
	for i := 0; i < 12; i++ {
		resp, _ := e.do(t, "POST", "/api/v1/auth/login", "", `{"username":"admin","password":"wrong"}`)
		last = resp.StatusCode
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("expected lockout (429) after repeated failures, got %d", last)
	}
	// The lockout says when to try again, and holds for the right password too.
	resp, _ := e.do(t, "POST", "/api/v1/auth/login", "", `{"username":"admin","password":"admin-password"}`)
	secs, err := strconv.Atoi(resp.Header.Get("Retry-After"))
	if resp.StatusCode != http.StatusTooManyRequests || err != nil || secs < 1 || secs > 15*60 {
		t.Fatalf("locked login = %d, Retry-After %q; want 429 with 1..900 s", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	// The redeem limiter's 429 carries it too.
	for range 12 {
		resp, _ = e.do(t, "POST", "/api/v1/auth/redeem", "", `{"code":"WRONG-CODE"}`)
	}
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("locked redeem = %d, Retry-After %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
}

// A username with space around it (pasted, autocompleted) signs in to the
// account without it; the space never helps a wrong password, and a name that
// differs by more than space (case) is still unknown. An account whose stored
// name has the space keeps signing in by it.
func TestLoginTrimsUsername(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	if _, err := e.auth.CreateUser(ctx, "alex", "alex-password", auth.RoleUser); err != nil {
		t.Fatal(err)
	}
	if _, err := e.auth.CreateUser(ctx, " pad ", "pad-password", auth.RoleUser); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		user, pass string
		want       int
	}{
		{"alex ", "alex-password", http.StatusOK},
		{"  alex", "alex-password", http.StatusOK},
		{"alex ", "wrong-password", http.StatusUnauthorized},
		{"Alex", "alex-password", http.StatusUnauthorized},
		{" pad ", "pad-password", http.StatusOK},
	} {
		body, _ := json.Marshal(map[string]string{"username": tc.user, "password": tc.pass})
		if resp, b := e.do(t, "POST", "/api/v1/auth/login", "", string(body)); resp.StatusCode != tc.want {
			t.Errorf("login %q/%q = %d %s, want %d", tc.user, tc.pass, resp.StatusCode, b, tc.want)
		}
	}
}

// An /api/v1/ path no route claims answers in the JSON envelope: 404 for an
// unknown path, 405 with Allow for a known one under another method.
func TestUnknownAPIRouteIsJSON(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	resp, body := e.do(t, "GET", "/api/v1/nope", "", "")
	if resp.StatusCode != http.StatusNotFound || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") ||
		!strings.Contains(body, `"code":"not_found"`) {
		t.Fatalf("GET /api/v1/nope = %d %q %s", resp.StatusCode, resp.Header.Get("Content-Type"), body)
	}
	resp, body = e.do(t, "DELETE", "/api/v1/auth/login", "", "")
	if resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != "POST" ||
		!strings.Contains(body, `"code":"method_not_allowed"`) {
		t.Fatalf("DELETE /api/v1/auth/login = %d Allow %q %s", resp.StatusCode, resp.Header.Get("Allow"), body)
	}
	// A real route still answers.
	if resp, body := e.do(t, "GET", "/api/v1/server", "", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/server = %d %s", resp.StatusCode, body)
	}
}

// TestListProgressScopeFiltered covers review finding S4: GET /me/progress must
// not return durable state for paths the caller can no longer access (e.g. after
// a share is narrowed/revoked).
func TestListProgressScopeFiltered(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	root, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "library"))
	lib, _ := e.cat.CreateLibrary(ctx, catalog.Library{Name: "Main", Root: root})
	if _, err := library.NewScanner(e.cat, "", slog.Default()).Scan(ctx, *lib); err != nil {
		t.Fatal(err)
	}
	kid, _ := e.auth.CreateUser(ctx, "kid", "kid-password", auth.RoleUser)
	share, _ := e.cat.CreateShare(ctx, catalog.Share{Name: "All"})
	e.cat.AddSharePath(ctx, share.ID, catalog.PathRule{LibraryID: lib.ID, Path: ""}) // whole library
	e.cat.GrantShare(ctx, kid.ID, share.ID)
	token, _ := e.auth.IssueToken(ctx, kid.ID, auth.KindSession, "t", 0)
	libPath := "/api/v1/libraries/" + strconv.FormatInt(lib.ID, 10)

	wight := url.QueryEscape("Will Wight/Cradle/01 - Unsouled.m4b")
	sanderson := url.QueryEscape("Brandon Sanderson/Mistborn/01 - The Final Empire.m4b")
	for _, p := range []string{wight, sanderson} {
		if resp, _ := e.do(t, "PUT", libPath+"/progress?path="+p, token, `{"position":5,"duration":100}`); resp.StatusCode != 200 {
			t.Fatalf("put progress %s: %d", p, resp.StatusCode)
		}
	}

	// While the whole-library grant stands, both are returned.
	_, body := e.do(t, "GET", "/api/v1/me/progress", token, "")
	if !strings.Contains(body, "Will Wight") || !strings.Contains(body, "Brandon Sanderson") {
		t.Fatalf("expected both books before narrowing: %s", body)
	}

	// Narrow the grant to the Will Wight subtree; the Sanderson progress must no
	// longer be returned.
	e.cat.RemoveSharePath(ctx, share.ID, catalog.PathRule{LibraryID: lib.ID, Path: ""})
	e.cat.AddSharePath(ctx, share.ID, catalog.PathRule{LibraryID: lib.ID, Path: "Will Wight"})
	_, body = e.do(t, "GET", "/api/v1/me/progress", token, "")
	if !strings.Contains(body, "Will Wight") {
		t.Fatalf("granted book should remain: %s", body)
	}
	if strings.Contains(body, "Brandon Sanderson") {
		t.Fatalf("progress for a revoked path leaked: %s", body)
	}
}

// A user with no progress yet gets "progress":[], never null (server#220), and
// no favourites "favourites":[].
func TestListProgressEmptyIsList(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	u, _ := e.auth.CreateUser(context.Background(), "fresh", "fresh-password", auth.RoleUser)
	token, _ := e.auth.IssueToken(context.Background(), u.ID, auth.KindSession, "t", 0)
	if resp, body := e.do(t, "GET", "/api/v1/me/progress", token, ""); resp.StatusCode != http.StatusOK || body != "{\"progress\":[]}\n" {
		t.Fatalf("a new user's progress = %d %q, want {\"progress\":[]}", resp.StatusCode, body)
	}
	if resp, body := e.do(t, "GET", "/api/v1/me/favourites", token, ""); resp.StatusCode != http.StatusOK || body != "{\"favourites\":[]}\n" {
		t.Fatalf("a new user's favourites = %d %q, want {\"favourites\":[]}", resp.StatusCode, body)
	}
}

func TestStreamTranscode(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	root, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "library"))
	lib, _ := e.cat.CreateLibrary(ctx, catalog.Library{Name: "Main", Root: root})

	// A non-admin granted only the "Will Wight" subtree.
	kid, _ := e.auth.CreateUser(ctx, "kid", "kid-password", auth.RoleUser)
	share, _ := e.cat.CreateShare(ctx, catalog.Share{Name: "Wight only"})
	e.cat.AddSharePath(ctx, share.ID, catalog.PathRule{LibraryID: lib.ID, Path: "Will Wight"})
	e.cat.GrantShare(ctx, kid.ID, share.ID)
	token, _ := e.auth.IssueToken(ctx, kid.ID, auth.KindSession, "t", 0)
	libPath := "/api/v1/libraries/" + strconv.FormatInt(lib.ID, 10)

	in := libPath + "/stream?transcode=1&path=" + url.QueryEscape("Will Wight/Cradle/01 - Unsouled.m4b")
	out := libPath + "/stream?transcode=1&path=" + url.QueryEscape("Brandon Sanderson/Mistborn/01 - The Final Empire.m4b")

	// Denied: an out-of-scope path is rejected before any transcoding.
	if resp, _ := e.do(t, "GET", out, token, ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for out-of-scope transcode, got %d", resp.StatusCode)
	}

	// With ffmpeg disabled, an in-scope transcode is unavailable (503), not served.
	if resp, _ := e.do(t, "GET", in, token, ""); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when ffmpeg disabled, got %d", resp.StatusCode)
	}

	// Allowed: enable ffmpeg and the in-scope path transcodes to MP3.
	if !media.HasFFmpeg("ffmpeg") {
		t.Skip("ffmpeg not available; skipping the positive transcode assertion")
	}
	e.api.ffmpeg = "ffmpeg" // the handler reads this per-request
	resp, _ := e.do(t, "GET", in, token, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 transcoding an in-scope book, got %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "audio/mpeg" {
		t.Fatalf("transcode Content-Type = %q, want audio/mpeg", ct)
	}
}

func TestFolderOverrideEndpointRequiresAdmin(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	lib, _ := e.cat.CreateLibrary(ctx, catalog.Library{Name: "Main", Root: t.TempDir()})
	path := "/api/v1/admin/libraries/" + strconv.FormatInt(lib.ID, 10) + "/folder-override?path=Some/Folder"

	// A non-admin is rejected by requireAdmin.
	member, _ := e.auth.CreateUser(ctx, "member", "member-password", auth.RoleUser)
	memberTok, _ := e.auth.IssueToken(ctx, member.ID, auth.KindSession, "t", 0)
	if resp, _ := e.do(t, "PUT", path, memberTok, `{"mode":"book"}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin folder-override = %d, want 403", resp.StatusCode)
	}

	adminTok, _ := e.auth.IssueToken(ctx, e.adminID, auth.KindSession, "t", 0)
	if resp, body := e.do(t, "PUT", path, adminTok, `{"mode":"book"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("admin set override = %d %s, want 200", resp.StatusCode, body)
	}
	if resp, _ := e.do(t, "PUT", path, adminTok, `{"mode":"weird"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid mode = %d, want 400", resp.StatusCode)
	}
	if ovr, _ := e.cat.FolderOverrides(ctx, lib.ID); ovr["Some/Folder"] != catalog.OverrideBook {
		t.Fatalf("override not persisted: %+v", ovr)
	}
	// Denied: a hidden folder (a book's .audiosilo/) is never content, so it takes
	// no override (library.ContentJoin).
	hidden := "/api/v1/admin/libraries/" + strconv.FormatInt(lib.ID, 10) + "/folder-override?path=Some/Folder/.audiosilo"
	if resp, _ := e.do(t, "PUT", hidden, adminTok, `{"mode":"book"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("hidden folder override = %d, want 400", resp.StatusCode)
	}
	if ovr, _ := e.cat.FolderOverrides(ctx, lib.ID); len(ovr) != 1 {
		t.Fatalf("a hidden folder took an override: %+v", ovr)
	}
	if resp, _ := e.do(t, "DELETE", path, adminTok, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("admin clear override should be 200")
	}
	if ovr, _ := e.cat.FolderOverrides(ctx, lib.ID); len(ovr) != 0 {
		t.Fatalf("override not cleared: %+v", ovr)
	}
}

// TestAdminEnrichmentRetired: PUT /admin/libraries/{id}/enrichment (the
// archived desktop manager's ASIN/ISBN write) was retired in v2.7.0. An admin's
// PUT is a 404 and writes nothing; the Bridge's own route
// (PUT /bridge/libraries/{id}/enrichment, TestBridgeEnrichment) stays.
func TestAdminEnrichmentRetired(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	lib, _ := e.cat.CreateLibrary(ctx, catalog.Library{Name: "Main", Root: t.TempDir()})
	book := &catalog.Book{LibraryID: lib.ID, RelPath: "Author/Book", Title: "Book", Author: "Author", AddedAt: "2020-01-01"}
	if _, err := e.cat.UpsertBook(ctx, book); err != nil {
		t.Fatal(err)
	}
	url := "/api/v1/admin/libraries/" + strconv.FormatInt(lib.ID, 10) + "/enrichment?path=Author/Book"
	adminTok, _ := e.auth.IssueToken(ctx, e.adminID, auth.KindSession, "t", 0)
	if resp, body := e.do(t, "PUT", url, adminTok, `{"asin":"B0ABC123"}`); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("admin enrichment PUT = %d %s, want 404 (retired)", resp.StatusCode, body)
	}
	if got, err := e.cat.GetBookByPath(ctx, lib.ID, "Author/Book"); err != nil || got.ASIN != "" {
		t.Fatalf("a retired enrichment PUT wrote an ASIN: %q, %v", got.ASIN, err)
	}
}

// TestDuplicateNameReturnsConflict pins that a duplicate library/share name is a
// 409 Conflict, not the opaque 500 the blanket error->500 mapping produced - and
// that the leak-free message is returned (no raw "UNIQUE constraint failed").
func TestDuplicateNameReturnsConflict(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	adminTok, _ := e.auth.IssueToken(ctx, e.adminID, auth.KindSession, "t", 0)
	root := t.TempDir()

	// Library: first create OK, duplicate name -> 409.
	body := `{"name":"Main","root":"` + root + `"}`
	if resp, b := e.do(t, "POST", "/api/v1/admin/libraries", adminTok, body); resp.StatusCode != http.StatusCreated {
		t.Fatalf("first library = %d %s, want 201", resp.StatusCode, b)
	}
	resp, b := e.do(t, "POST", "/api/v1/admin/libraries", adminTok, body)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate library = %d %s, want 409", resp.StatusCode, b)
	}
	if strings.Contains(b, "UNIQUE") || strings.Contains(b, "constraint") {
		t.Fatalf("error body leaked SQL detail: %s", b)
	}

	// Share: duplicate create -> 409, and a rename collision -> 409 (was a 400
	// that leaked the raw constraint message).
	if resp, b := e.do(t, "POST", "/api/v1/admin/shares", adminTok, `{"name":"S1"}`); resp.StatusCode != http.StatusCreated {
		t.Fatalf("first share = %d %s, want 201", resp.StatusCode, b)
	}
	if resp, b := e.do(t, "POST", "/api/v1/admin/shares", adminTok, `{"name":"S1"}`); resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate share create = %d %s, want 409", resp.StatusCode, b)
	}
	var s2 catalog.Share
	_, b = e.do(t, "POST", "/api/v1/admin/shares", adminTok, `{"name":"S2"}`)
	json.Unmarshal([]byte(b), &s2)
	rename := "/api/v1/admin/shares/" + strconv.FormatInt(s2.ID, 10)
	if resp, b := e.do(t, "PATCH", rename, adminTok, `{"name":"S1"}`); resp.StatusCode != http.StatusConflict {
		t.Fatalf("share rename collision = %d %s, want 409", resp.StatusCode, b)
	} else if strings.Contains(b, "UNIQUE") || strings.Contains(b, "constraint") {
		t.Fatalf("rename error leaked SQL detail: %s", b)
	}
}

// TestContentPathTraversalIsNeutralized is the denied regression: a content request
// whose ?path= tries to climb out of the library root with ".." is normalized
// (clamped at the root) BEFORE it is used, so it can never resolve to a file outside
// the root. For an admin (AllowAll) the clamped path just doesn't exist → 404; the
// point is that /etc/passwd is never served and the request never 500s.
func TestContentPathTraversalIsNeutralized(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	root, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "library"))
	lib, _ := e.cat.CreateLibrary(ctx, catalog.Library{Name: "Main", Root: root})
	adminTok, _ := e.auth.IssueToken(ctx, e.adminID, auth.KindSession, "t", 0)
	libPath := "/api/v1/libraries/" + strconv.FormatInt(lib.ID, 10)
	escape := url.QueryEscape("../../../../etc/passwd")

	for _, ep := range []string{"/item", "/next", "/chapters", "/cover", "/stream"} {
		resp, body := e.do(t, "GET", libPath+ep+"?path="+escape, adminTok, "")
		if resp.StatusCode == http.StatusOK || resp.StatusCode >= 500 {
			t.Fatalf("%s with traversal path = %d %s, want a clean 4xx (not 200/5xx)", ep, resp.StatusCode, body)
		}
		if strings.Contains(body, "root:") {
			t.Fatalf("%s leaked /etc/passwd content: %s", ep, body)
		}
	}
}

// TestScopedPathTraversalDenied is the security regression for the ".." scope
// bypass: a non-admin granted only a subtree cannot use ".." to climb out of it and
// reach a sibling's content. Before normalization, relpath.Within's literal prefix
// match accepted "AuthorA/../AuthorB/..." under an "AuthorA" grant and SafeJoin then
// collapsed the "..", streaming the out-of-scope file.
func TestScopedPathTraversalDenied(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	root, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "library"))
	lib, _ := e.cat.CreateLibrary(ctx, catalog.Library{Name: "Main", Root: root})

	// Grant a member a subtree that does not include the sibling we try to reach.
	member, _ := e.auth.CreateUser(ctx, "member", "member-password", auth.RoleUser)
	share, err := e.cat.CreateShare(ctx, catalog.Share{Name: "Grant"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.cat.AddSharePath(ctx, share.ID, catalog.PathRule{LibraryID: lib.ID, Path: "AuthorA"}); err != nil {
		t.Fatal(err)
	}
	if err := e.cat.GrantShare(ctx, member.ID, share.ID); err != nil {
		t.Fatal(err)
	}
	memberTok, _ := e.auth.IssueToken(ctx, member.ID, auth.KindSession, "t", 0)
	libPath := "/api/v1/libraries/" + strconv.FormatInt(lib.ID, 10)

	// Allowed: a path inside the grant is authorized (200/404 depending on existence,
	// but never 403).
	inScope := url.QueryEscape("AuthorA/book.m4b")
	if resp, body := e.do(t, "GET", libPath+"/item?path="+inScope, memberTok, ""); resp.StatusCode == http.StatusForbidden {
		t.Fatalf("in-scope path denied: %d %s", resp.StatusCode, body)
	}

	// Denied: climbing out of the grant with ".." must be 403 on every content route.
	escape := url.QueryEscape("AuthorA/../AuthorB/secret.m4b")
	for _, ep := range []string{"/item", "/next", "/chapters", "/cover", "/stream"} {
		resp, body := e.do(t, "GET", libPath+ep+"?path="+escape, memberTok, "")
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s traversal out of scope = %d %s, want 403", ep, resp.StatusCode, body)
		}
	}
}

// meFlags fetches GET /me and returns the recovery/password capability flags the
// client uses to drive the sign-out recovery warning.
func (e *testEnv) meFlags(t *testing.T, token string) (hasPassword, hasRecovery bool) {
	t.Helper()
	resp, body := e.do(t, "GET", "/api/v1/me", token, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("me: %d %s", resp.StatusCode, body)
	}
	var u struct {
		HasPassword bool `json:"has_password"`
		HasRecovery bool `json:"has_recovery"`
	}
	json.Unmarshal([]byte(body), &u)
	return u.HasPassword, u.HasRecovery
}

// TestSelfServicePassword: a password-less player sets their own password (no
// admin, no current-password challenge) and can then password-login. The admin
// can't clear their own password through the same endpoint (denied path).
func TestSelfServicePassword(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	member, _ := e.auth.CreateUser(ctx, "member", "", auth.RoleUser) // password-less
	memberTok, _ := e.auth.IssueToken(ctx, member.ID, auth.KindSession, "t", 0)

	if hasPw, _ := e.meFlags(t, memberTok); hasPw {
		t.Fatal("password-less member should report has_password=false")
	}
	if resp, body := e.do(t, "POST", "/api/v1/auth/password", memberTok, `{"password":"longenough"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("set own password = %d %s, want 200", resp.StatusCode, body)
	}
	if hasPw, _ := e.meFlags(t, memberTok); !hasPw {
		t.Fatal("member should report has_password=true after setting one")
	}
	// The new password is now a way back in via /auth/login.
	if resp, body := e.do(t, "POST", "/api/v1/auth/login", "", `{"username":"member","password":"longenough"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("login with self-set password = %d %s, want 200", resp.StatusCode, body)
	}

	// Denied: an admin may not clear their own password (would lock the console).
	adminTok, _ := e.auth.IssueToken(ctx, e.adminID, auth.KindSession, "t", 0)
	if resp, body := e.do(t, "POST", "/api/v1/auth/password", adminTok, `{"password":""}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("admin clearing own password = %d %s, want 400", resp.StatusCode, body)
	}
}

// TestSelfServiceRecovery: a player mints a durable recovery code, it redeems
// repeatedly through the normal connect flow, and clearing it removes the flag.
func TestSelfServiceRecovery(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	member, _ := e.auth.CreateUser(ctx, "member", "", auth.RoleUser)
	memberTok, _ := e.auth.IssueToken(ctx, member.ID, auth.KindSession, "t", 0)

	resp, body := e.do(t, "POST", "/api/v1/auth/recovery", memberTok, "")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("generate recovery = %d %s, want 201", resp.StatusCode, body)
	}
	var out struct {
		RecoveryCode string `json:"recovery_code"`
	}
	json.Unmarshal([]byte(body), &out)
	if out.RecoveryCode == "" {
		t.Fatalf("no recovery_code: %s", body)
	}
	if _, hasRec := e.meFlags(t, memberTok); !hasRec {
		t.Fatal("member should report has_recovery=true")
	}
	// Durable & reusable: redeems through the public connect flow more than once.
	for i := 0; i < 2; i++ {
		if status, _, _ := e.redeemCode(t, out.RecoveryCode); status != http.StatusOK {
			t.Fatalf("recovery redeem #%d failed", i+1)
		}
	}
	if resp, _ := e.do(t, "DELETE", "/api/v1/auth/recovery", memberTok, ""); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("clear recovery should be 204")
	}
	if _, hasRec := e.meFlags(t, memberTok); hasRec {
		t.Fatal("member should report has_recovery=false after clearing")
	}
}

// TestRotateAndSupersedeInvite covers the admin "Resend" (rotate-in-place) and
// the one-active-invite-per-user supersede on mint.
func TestRotateAndSupersedeInvite(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	member, _ := e.auth.CreateUser(ctx, "member", "", auth.RoleUser)
	adminTok, _ := e.auth.IssueToken(ctx, e.adminID, auth.KindSession, "t", 0)
	mintPath := "/api/v1/admin/users/" + strconv.FormatInt(member.ID, 10) + "/authcode"

	mint := func() string {
		t.Helper()
		resp, b := e.do(t, "POST", mintPath, adminTok, `{}`)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("mint invite: %d %s", resp.StatusCode, b)
		}
		var out struct {
			AuthCode string `json:"auth_code"`
		}
		json.Unmarshal([]byte(b), &out)
		return out.AuthCode
	}

	// Minting a second invite supersedes the first pending one (no pile-up).
	mint()
	second := mint()
	codes, _ := e.auth.ListAuthCodes(ctx, member.ID)
	if len(codes) != 1 {
		t.Fatalf("expected one pending invite after a second mint, got %d", len(codes))
	}

	// Redeem the active invite first: the QR token minted from it must die when
	// the invite is rotated (Resend disconnects QRs already on screen).
	status, preRotateTok, _ := e.redeemCode(t, second)
	if status != http.StatusOK {
		t.Fatalf("redeem before rotate: %d", status)
	}

	// Rotate (Resend): old code dies, new one redeems.
	id := strconv.FormatInt(codes[0].ID, 10)
	resp, b := e.do(t, "POST", "/api/v1/admin/authcodes/"+id+"/rotate", adminTok, `{}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("rotate: %d %s", resp.StatusCode, b)
	}
	var rotated struct {
		AuthCode string `json:"auth_code"`
	}
	json.Unmarshal([]byte(b), &rotated)
	if status, _, _ := e.redeemCode(t, second); status != http.StatusUnauthorized {
		t.Fatalf("superseded/rotated old code = %d, want 401", status)
	}
	if status, _ := e.exchangeToken(t, preRotateTok, "d"); status != http.StatusUnauthorized {
		t.Fatalf("pre-rotate QR token = %d, want 401 after Resend", status)
	}
	if status, _, _ := e.redeemCode(t, rotated.AuthCode); status != http.StatusOK {
		t.Fatalf("rotated new code should redeem (200)")
	}

	// A non-admin cannot rotate.
	memberTok, _ := e.auth.IssueToken(ctx, member.ID, auth.KindSession, "t", 0)
	if resp, _ := e.do(t, "POST", "/api/v1/admin/authcodes/"+id+"/rotate", memberTok, `{}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin rotate = %d, want 403", resp.StatusCode)
	}
}

// TestAdminClearsRecovery: an admin can revoke a user's durable recovery code
// (the only lever to kill a leaked one); a non-admin cannot.
func TestAdminClearsRecovery(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	member, _ := e.auth.CreateUser(ctx, "member", "", auth.RoleUser)
	memberTok, _ := e.auth.IssueToken(ctx, member.ID, auth.KindSession, "t", 0)
	adminTok, _ := e.auth.IssueToken(ctx, e.adminID, auth.KindSession, "t", 0)

	if _, err := e.auth.GenerateRecoveryCode(ctx, member.ID, e.credentialID(t, memberTok)); err != nil {
		t.Fatal(err)
	}
	if _, hasRec := e.meFlags(t, memberTok); !hasRec {
		t.Fatal("member should report has_recovery=true")
	}
	path := "/api/v1/admin/users/" + strconv.FormatInt(member.ID, 10) + "/recovery"
	// Denied: a non-admin cannot revoke a recovery code.
	if resp, _ := e.do(t, "DELETE", path, memberTok, ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin clear recovery = %d, want 403", resp.StatusCode)
	}
	// Allowed: the admin revokes it.
	if resp, b := e.do(t, "DELETE", path, adminTok, ""); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("admin clear recovery = %d %s, want 204", resp.StatusCode, b)
	}
	if _, hasRec := e.meFlags(t, memberTok); hasRec {
		t.Fatal("recovery should be gone after admin revoke")
	}
}

// TestPasswordChangeRequiresCurrent: a password-less player sets a first password
// with no challenge, but changing an existing password requires the correct
// current one - so a session bearer alone can't silently replace a known password.
func TestPasswordChangeRequiresCurrent(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	member, _ := e.auth.CreateUser(ctx, "member", "", auth.RoleUser) // password-less
	tok, _ := e.auth.IssueToken(ctx, member.ID, auth.KindSession, "t", 0)

	if resp, b := e.do(t, "POST", "/api/v1/auth/password", tok, `{"password":"firstpass1"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("first set = %d %s, want 200", resp.StatusCode, b)
	}
	// Empty password is rejected (self-clear would risk lockout).
	if resp, _ := e.do(t, "POST", "/api/v1/auth/password", tok, `{"password":""}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty password = %d, want 400", resp.StatusCode)
	}
	// Change without / with the wrong current password is rejected.
	if resp, _ := e.do(t, "POST", "/api/v1/auth/password", tok, `{"password":"secondpass1"}`); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("change without current = %d, want 401", resp.StatusCode)
	}
	if resp, _ := e.do(t, "POST", "/api/v1/auth/password", tok, `{"password":"secondpass1","current_password":"nope"}`); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("change with wrong current = %d, want 401", resp.StatusCode)
	}
	// Correct current password lets the change through; the new password logs in.
	if resp, b := e.do(t, "POST", "/api/v1/auth/password", tok, `{"password":"secondpass1","current_password":"firstpass1"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("change with correct current = %d %s, want 200", resp.StatusCode, b)
	}
	if resp, _ := e.do(t, "POST", "/api/v1/auth/login", "", `{"username":"member","password":"secondpass1"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("login with new password = %d, want 200", resp.StatusCode)
	}
	if resp, _ := e.do(t, "POST", "/api/v1/auth/login", "", `{"username":"member","password":"firstpass1"}`); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old password still works = %d, want 401", resp.StatusCode)
	}
}

// TestShareAdminHandlers covers the share-admin transport layer (only the
// catalog layer was tested before): create with its path loop *and* the
// orphan-cleanup rollback, in-place update, validation, not-found, and the admin
// gate (denied for non-admins).
func TestShareAdminHandlers(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	root, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "library"))
	lib, _ := e.cat.CreateLibrary(ctx, catalog.Library{Name: "Main", Root: root})
	adminTok, _ := e.auth.IssueToken(ctx, e.adminID, auth.KindSession, "t", 0)

	// Create a share with an initial path rule; the response carries the rule
	// (exercises handleCreateShare's AddSharePath loop on the happy path).
	create := `{"name":"Wight","paths":[{"library_id":` + strconv.FormatInt(lib.ID, 10) + `,"path":"Will Wight"}]}`
	resp, b := e.do(t, "POST", "/api/v1/admin/shares", adminTok, create)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create share = %d %s, want 201", resp.StatusCode, b)
	}
	var created catalog.Share
	json.Unmarshal([]byte(b), &created)
	if created.ID == 0 || len(created.Paths) != 1 || created.Paths[0].Path != "Will Wight" {
		t.Fatalf("created share missing its path rule: %s", b)
	}

	// A nameless share is a 400.
	if resp, _ := e.do(t, "POST", "/api/v1/admin/shares", adminTok, `{"paths":[]}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("nameless share = %d, want 400", resp.StatusCode)
	}

	// Rollback: a rule referencing a non-existent library fails the FK insert, so
	// the just-created share row must be deleted, not left orphaned.
	bad := `{"name":"Orphan","paths":[{"library_id":999999,"path":"x"}]}`
	if resp, _ := e.do(t, "POST", "/api/v1/admin/shares", adminTok, bad); resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("share with bad path rule = %d, want 500", resp.StatusCode)
	}
	if _, list := e.do(t, "GET", "/api/v1/admin/shares", adminTok, ""); strings.Contains(list, "Orphan") {
		t.Fatalf("rolled-back share leaked into the list: %s", list)
	}

	// Update renames in place (200) and the change is visible on GET.
	idPath := "/api/v1/admin/shares/" + strconv.FormatInt(created.ID, 10)
	if resp, b := e.do(t, "PATCH", idPath, adminTok, `{"name":"Renamed"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("update share = %d %s, want 200", resp.StatusCode, b)
	}
	if _, b := e.do(t, "GET", idPath, adminTok, ""); !strings.Contains(b, "Renamed") {
		t.Fatalf("rename not reflected: %s", b)
	}

	// Updating a non-existent share is a 404.
	if resp, _ := e.do(t, "PATCH", "/api/v1/admin/shares/999999", adminTok, `{"name":"x"}`); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("update missing share = %d, want 404", resp.StatusCode)
	}

	// Denied: a non-admin can neither create nor update shares.
	member, _ := e.auth.CreateUser(ctx, "member", "member-password", auth.RoleUser)
	memberTok, _ := e.auth.IssueToken(ctx, member.ID, auth.KindSession, "t", 0)
	if resp, _ := e.do(t, "POST", "/api/v1/admin/shares", memberTok, `{"name":"x"}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin create share = %d, want 403", resp.StatusCode)
	}
	if resp, _ := e.do(t, "PATCH", idPath, memberTok, `{"name":"x"}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin update share = %d, want 403", resp.StatusCode)
	}
}

// TestDeleteUserHandler covers DELETE /admin/users/{id}: an admin can delete a
// normal user (204) and their session immediately stops resolving (the tokens
// cascade), but a non-admin is forbidden (403), an admin cannot delete itself
// (400), and an unknown id is 404.
func TestDeleteUserHandler(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	adminTok, _ := e.auth.IssueToken(ctx, e.adminID, auth.KindSession, "t", 0)

	member, _ := e.auth.CreateUser(ctx, "member", "member-password", auth.RoleUser)
	memberTok, _ := e.auth.IssueToken(ctx, member.ID, auth.KindSession, "t", 0)
	memberPath := "/api/v1/admin/users/" + strconv.FormatInt(member.ID, 10)

	// Denied: a non-admin can't delete anyone.
	if resp, _ := e.do(t, "DELETE", memberPath, memberTok, ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin delete = %d, want 403", resp.StatusCode)
	}
	// Denied: an admin can't delete its own account (disable instead).
	selfPath := "/api/v1/admin/users/" + strconv.FormatInt(e.adminID, 10)
	if resp, _ := e.do(t, "DELETE", selfPath, adminTok, ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("self-delete = %d, want 400", resp.StatusCode)
	}
	// Allowed: admin deletes the member.
	if resp, b := e.do(t, "DELETE", memberPath, adminTok, ""); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete member = %d %s, want 204", resp.StatusCode, b)
	}
	// The member is gone and their session no longer resolves (tokens cascade).
	if resp, _ := e.do(t, "GET", memberPath, adminTok, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("deleted member detail = %d, want 404", resp.StatusCode)
	}
	if resp, _ := e.do(t, "GET", "/api/v1/me", memberTok, ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("deleted user's token still works = %d, want 401", resp.StatusCode)
	}
	// Unknown id is a 404.
	if resp, _ := e.do(t, "DELETE", "/api/v1/admin/users/999999", adminTok, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("delete unknown = %d, want 404", resp.StatusCode)
	}
}

// TestSetupWizard covers the first-run /setup flow: it serves while no admin
// exists, rejects a wrong token (403) without creating anything, creates the
// admin on a valid token (201), and then self-closes (409 + the page redirects
// to /admin). A server that never enabled the wizard exposes no /setup surface:
// the page redirects to /admin, as a closed one does.
func TestSetupWizard(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := storetest.Open(t)
	authSvc := auth.New(db, time.Now)
	cat := catalog.New(db, time.Now)
	cfg := config.Default(t.TempDir())
	scanner := library.NewScanner(cat, "", slog.Default())
	a := New(cfg, authSvc, cat, scanner, "", slog.Default())
	const tok = "test-setup-token"
	a.EnableSetup(tok)
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)

	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	do := func(method, path, body string) (*http.Response, string) {
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req, _ := http.NewRequest(method, srv.URL+path, r)
		resp, err := noFollow.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, string(b)
	}

	// The wizard serves while no admin exists.
	if resp, b := do("GET", "/setup", ""); resp.StatusCode != http.StatusOK || !strings.Contains(b, "setup-form") {
		t.Fatalf("GET /setup = %d, want 200 with the setup form", resp.StatusCode)
	}

	// Denied: a wrong token (403) creates no admin.
	bad := `{"token":"nope","password":"longenough"}`
	if resp, _ := do("POST", "/setup", bad); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("setup wrong token = %d, want 403", resp.StatusCode)
	}
	if ok, _ := authSvc.AdminExists(ctx); ok {
		t.Fatal("a rejected setup attempt created an admin")
	}

	// Allowed: a valid token creates the admin.
	good := `{"token":"` + tok + `","username":"boss","password":"longenough"}`
	if resp, b := do("POST", "/setup", good); resp.StatusCode != http.StatusCreated {
		t.Fatalf("setup = %d %s, want 201", resp.StatusCode, b)
	}
	if ok, _ := authSvc.AdminExists(ctx); !ok {
		t.Fatal("setup did not create an admin")
	}

	// Self-closes once an admin exists: POST is refused and GET redirects to /admin.
	if resp, _ := do("POST", "/setup", good); resp.StatusCode != http.StatusConflict {
		t.Fatalf("setup after completion = %d, want 409", resp.StatusCode)
	}
	if resp, _ := do("GET", "/setup", ""); resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/admin" {
		t.Fatalf("GET /setup after completion = %d (Location %q), want 303 → /admin", resp.StatusCode, resp.Header.Get("Location"))
	}

	// A server that never enabled setup exposes no /setup surface: the same
	// redirect as a closed wizard (never a 404, which the console's sign-in
	// page probe would log), and POST still refuses. Its own database, with no
	// admin: the refusals must come from the wizard being off, not from an admin
	// already existing.
	db2 := storetest.Open(t)
	cat2 := catalog.New(db2, time.Now)
	a2 := New(config.Default(t.TempDir()), auth.New(db2, time.Now), cat2, library.NewScanner(cat2, "", slog.Default()), "", slog.Default())
	srv2 := httptest.NewServer(a2.Handler())
	t.Cleanup(srv2.Close)
	resp, err := noFollow.Get(srv2.URL + "/setup")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/admin" {
		t.Fatalf("GET /setup with wizard disabled = %d (Location %q), want 303 → /admin", resp.StatusCode, resp.Header.Get("Location"))
	}
	resp, err = noFollow.Post(srv2.URL+"/setup", "application/json", strings.NewReader(good))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("POST /setup with wizard disabled = %d, want 409", resp.StatusCode)
	}
	if ok, _ := auth.New(db2, time.Now).AdminExists(ctx); ok {
		t.Fatal("POST /setup with wizard disabled created an admin")
	}
}

// TestDemoCannotSelfRecover: a throwaway demo session may not mint a durable
// recovery code or set a password (either would outlive the idle reaper).
func TestDemoCannotSelfRecover(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	demo, err := e.auth.CreateDemoUser(ctx, auth.DemoUsernamePrefix+"abc")
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := e.auth.IssueToken(ctx, demo.ID, auth.KindSession, "t", 0)
	if resp, _ := e.do(t, "POST", "/api/v1/auth/recovery", tok, ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("demo recovery = %d, want 403", resp.StatusCode)
	}
	if resp, _ := e.do(t, "POST", "/api/v1/auth/password", tok, `{"password":"longenough"}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("demo set-password = %d, want 403", resp.StatusCode)
	}
}

// GET /libraries tells an admin where each library lives (root) and never a
// listener (CONNECT-12); the admin routes keep it. Demo visitors are covered in
// TestDemoSessionFlow.
func TestListLibrariesRootAdminOnly(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	ctx := context.Background()
	root := t.TempDir()
	lib, err := e.cat.CreateLibrary(ctx, catalog.Library{Name: "Main", Root: root})
	if err != nil {
		t.Fatal(err)
	}
	memberID, memberTok := newUserWithSession(t, e, "listener", false)
	if err := e.cat.GrantWholeLibrary(ctx, memberID, lib.ID); err != nil {
		t.Fatal(err)
	}
	adminTok := adminSession(t, e)
	rootJSON, _ := json.Marshal(root)
	type wire struct {
		Libraries []map[string]json.RawMessage `json:"libraries"`
	}
	list := func(path, tok string) wire {
		t.Helper()
		resp, body := e.do(t, "GET", path, tok, "")
		var w wire
		if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(body), &w) != nil || len(w.Libraries) != 1 {
			t.Fatalf("GET %s = %d %s", path, resp.StatusCode, body)
		}
		return w
	}
	// Allowed: the admin, on the player route and the admin one.
	for _, path := range []string{"/api/v1/libraries", "/api/v1/admin/libraries"} {
		if got := list(path, adminTok).Libraries[0]["root"]; string(got) != string(rootJSON) {
			t.Errorf("admin %s root = %s, want %s", path, got, rootJSON)
		}
	}
	// Denied: a listener sees the library, never its root.
	got := list("/api/v1/libraries", memberTok).Libraries[0]
	if _, ok := got["root"]; ok {
		t.Errorf("listener's library = %v, want no root", got)
	}
	if string(got["name"]) != `"Main"` || string(got["id"]) != strconv.FormatInt(lib.ID, 10) {
		t.Errorf("listener's library = %v, want the rest as before", got)
	}
}
