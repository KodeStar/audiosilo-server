package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/bridge"
	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/library"
	"github.com/kodestar/audiosilo-server/internal/oidc"
	"github.com/kodestar/audiosilo-server/internal/podcast/feed"
	"github.com/kodestar/audiosilo-server/internal/store/storetest"
	"github.com/kodestar/audiosilo-server/internal/testwait"
)

func TestClean(t *testing.T) {
	ok := []struct{ kind, url, secret string }{
		{TargetWebhook, "https://hooks.example.com/audiosilo?key=1", "s3cret"},
		{TargetWebhook, "http://192.168.1.5:8123/api/webhook/abc", ""},
		{TargetNtfy, "https://ntfy.sh/hearthside-books", ""},
		{TargetNtfy, "https://push.example.com/ntfy/books_1/", "tk_abc"},
		{TargetDiscord, "https://discord.com/api/webhooks/123456/AbC-dEf_9", ""},
		{TargetDiscord, "https://discordapp.com/api/v10/webhooks/1/x", ""},
	}
	for _, c := range ok {
		kind, name, u, secret, events := c.kind, "  Home  ", c.url, c.secret, []string{KindBookAdded, KindBookAdded}
		if err := Clean(&kind, &name, &u, &secret, &events); err != nil {
			t.Errorf("Clean(%s %s) = %v", c.kind, c.url, err)
			continue
		}
		if name != "Home" || len(events) != 1 {
			t.Errorf("not normalized: %q %v", name, events)
		}
	}
	bad := []struct{ kind, name, url, secret, field string }{
		{"email", "x", "https://a.example", "", "kind"},
		{TargetWebhook, "", "https://a.example", "", "name"},
		{TargetWebhook, strings.Repeat("n", 65), "https://a.example", "", "name"},
		{TargetWebhook, "a\nb", "https://a.example", "", "name"},
		{TargetWebhook, "x", "ftp://a.example/x", "", "url"},
		{TargetWebhook, "x", "/relative", "", "url"},
		{TargetWebhook, "x", "https://a.example/#frag", "", "url"},
		{TargetWebhook, "x", "https://a.example/\x00", "", "url"},
		{TargetWebhook, "x", "https://a.example", strings.Repeat("s", 257), "secret"},
		{TargetWebhook, "x", "https://a.example", "a\nb", "secret"},
		{TargetNtfy, "x", "https://ntfy.sh/", "", "url"},
		{TargetNtfy, "x", "https://ntfy.sh/bad topic!", "", "url"},
		{TargetNtfy, "x", "https://ntfy.sh/t?x=1", "", "url"},
		{TargetDiscord, "x", "https://evil.example/api/webhooks/1/x", "", "url"},
		{TargetDiscord, "x", "http://discord.com/api/webhooks/1/x", "", "url"},
		{TargetDiscord, "x", "https://discord.com/channels/1/2", "", "url"},
		{TargetDiscord, "x", "https://discord.com/api/webhooks/1/x", "secret", "secret"},
	}
	for _, c := range bad {
		kind, name, u, secret, events := c.kind, c.name, c.url, c.secret, []string{}
		err := Clean(&kind, &name, &u, &secret, &events)
		fe, isField := err.(*FieldError)
		if !isField || fe.Field != c.field {
			t.Errorf("Clean(%q %q %q) = %v, want a %s error", c.kind, c.name, c.url, err, c.field)
		}
	}
	kind, name, u, secret, events := TargetWebhook, "x", "https://a.example", "", []string{"nope"}
	if err := Clean(&kind, &name, &u, &secret, &events); err == nil {
		t.Error("unknown event accepted")
	}
}

func TestRedact(t *testing.T) {
	for in, want := range map[string]string{
		"https://discord.com/api/webhooks/123456/AbCdEfGhIj": "https://discord.com/api/webhooks/123456/AbCd…",
		"https://ntfy.sh/hearthside-books":                   "https://ntfy.sh/hear…",
		"https://user:pw@hooks.example.com/in?token=abc":     "https://hooks.example.com/…?…",
		"http://10.0.0.2:8123/x":                             "http://10.0.0.2:8123/…",
		"https://ntfy.sh/abcd":                               "https://ntfy.sh/…",
		"https://hooks.example.com":                          "https://hooks.example.com",
	} {
		if got := Redact(in); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
		if strings.Contains(Redact(in), "pw") || strings.Contains(Redact(in), "token=abc") {
			t.Errorf("Redact(%q) leaks a credential", in)
		}
	}
}

// received is what a fake destination saw.
type received struct {
	path    string
	headers http.Header
	body    map[string]any
	raw     []byte
}

type fakeDest struct {
	srv  *httptest.Server
	mu   sync.Mutex
	got  []received
	code int
}

func newFakeDest(t *testing.T) *fakeDest {
	f := &fakeDest{code: http.StatusNoContent}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.got = append(f.got, received{path: r.URL.Path, headers: r.Header.Clone(), body: body, raw: raw})
		code := f.code
		f.mu.Unlock()
		w.WriteHeader(code)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeDest) wait(t *testing.T, n int) []received {
	t.Helper()
	testwait.Eventually(t, fmt.Sprintf("%d deliveries", n), 5*time.Second, func() bool { return f.count() >= n })
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]received(nil), f.got...)
}

func (f *fakeDest) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.got)
}

// newTestService is a service over cat, not yet running. It records events in
// the background: a test reads the feed after Flush.
func newTestService(cat *catalog.Catalog) *Service {
	return New(cat, "1.2.3", func() Server { return Server{Name: "Hearthside", PublicURL: "https://books.example.com"} },
		slog.New(slog.DiscardHandler))
}

func newService(t *testing.T) (*Service, *catalog.Catalog, context.Context) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cat := catalog.New(storetest.Open(t), time.Now)
	s := newTestService(cat)
	t.Cleanup(s.Close) // the events still queued are recorded before the database closes
	s.delays = []time.Duration{time.Millisecond, time.Millisecond}
	s.Run(ctx)
	return s, cat, ctx
}

func addTarget(t *testing.T, cat *catalog.Catalog, kind, u, secret string, events ...string) *catalog.NotifyTarget {
	t.Helper()
	tg, err := cat.CreateNotifyTarget(context.Background(), catalog.NotifyTarget{
		Kind: kind, Name: kind, URL: u, Secret: secret, Enabled: true, Events: events,
	})
	if err != nil {
		t.Fatal(err)
	}
	return tg
}

func TestWebhookDelivery(t *testing.T) {
	s, cat, ctx := newService(t)
	dest := newFakeDest(t)
	addTarget(t, cat, TargetWebhook, dest.srv.URL+"/hook?key=k", "shh", KindNewDevice)
	unsubscribed := newFakeDest(t)
	addTarget(t, cat, TargetWebhook, unsubscribed.srv.URL, "", KindBookAdded)
	off := newFakeDest(t)
	tg := addTarget(t, cat, TargetWebhook, off.srv.URL, "", KindNewDevice)
	tg.Enabled = false
	if _, err := cat.SaveNotifyTarget(ctx, *tg); err != nil {
		t.Fatal(err)
	}

	s.SignedIn(ctx, "sam", "Sam's iPhone", "AudioSilo/1.4 (ios)", false)
	got := dest.wait(t, 1)[0]
	if got.path != "/hook" || got.headers.Get("X-AudioSilo-Event") != KindNewDevice ||
		got.headers.Get("User-Agent") != "AudioSilo/1.2.3" {
		t.Fatalf("request = %s %v", got.path, got.headers)
	}
	ts := got.headers.Get("X-AudioSilo-Timestamp")
	if want := "sha256=" + Sign("shh", ts, got.raw); got.headers.Get("X-AudioSilo-Signature") != want {
		t.Fatal("signature doesn't verify")
	}
	if strings.Contains(string(got.raw), "shh") || strings.Contains(string(got.raw), "key=k") {
		t.Fatal("the body carries a secret")
	}
	if got.body["event"] != KindNewDevice || got.body["title"] != "New sign-in: sam" ||
		got.body["link"] != "https://books.example.com/admin/people/devices" {
		t.Fatalf("body = %v", got.body)
	}
	if data := got.body["data"].(map[string]any); data["device"] != "Sam's iPhone" {
		t.Fatalf("data = %v", data)
	}
	waitQuiet(t, s) // every send the event made has ended
	if unsubscribed.count() != 0 || off.count() != 0 {
		t.Fatal("sent to an unsubscribed or disabled destination")
	}
	// The outcome is recorded on the destination.
	waitRecorded(t, cat, 1)
	// The event is in the feed either way.
	s.Flush()
	events, _, err := cat.ListServerEvents(ctx, 0, 10, "")
	if err != nil || len(events) != 1 || events[0].Kind != KindNewDevice {
		t.Fatalf("feed = %+v, %v", events, err)
	}
}

func waitRecorded(t *testing.T, cat *catalog.Catalog, id int64) *catalog.NotifyTarget {
	t.Helper()
	var tg *catalog.NotifyTarget
	testwait.Eventually(t, "the delivery to be recorded", 5*time.Second, func() bool {
		got, err := cat.GetNotifyTarget(context.Background(), id)
		tg = got
		return err == nil && got.LastAt != nil
	})
	return tg
}

func TestNtfyAndDiscordBodies(t *testing.T) {
	s, cat, ctx := newService(t)
	dest := newFakeDest(t)
	addTarget(t, cat, TargetNtfy, dest.srv.URL+"/push/hearthside", "tk_1", KindBookAdded)
	// Discord's hosts can't be faked, so its body is built directly.
	s.ScanFinished(ctx, library.RunReport{
		Library: catalog.Library{ID: 1, Name: "Fiction"}, Status: catalog.RunOK,
		Counts: catalog.ScanCounts{Added: 7}, AddedTitles: []string{"Dune", "@everyone Emma"},
	})
	got := dest.wait(t, 1)[0]
	if got.path != "/push" || got.headers.Get("Authorization") != "Bearer tk_1" {
		t.Fatalf("ntfy request = %s %v", got.path, got.headers)
	}
	if got.body["topic"] != "hearthside" || got.body["title"] != "7 new books in Fiction" ||
		got.body["message"] != "Dune\n@everyone Emma\nand 5 more" || got.body["click"] != "https://books.example.com/admin/library" {
		t.Fatalf("ntfy body = %v", got.body)
	}

	s.Flush()
	events, _, _ := cat.ListServerEvents(ctx, 0, 1, "")
	m := compose(events[0], s.server())
	b, _ := json.Marshal(discordBody(m, s.server()))
	var d map[string]any
	_ = json.Unmarshal(b, &d)
	if am := d["allowed_mentions"].(map[string]any); len(am["parse"].([]any)) != 0 {
		t.Fatal("Discord mentions not switched off")
	}
	embed := d["embeds"].([]any)[0].(map[string]any)
	if embed["title"] != "7 new books in Fiction" || embed["url"] != "https://books.example.com/admin/library" {
		t.Fatalf("embed = %v", embed)
	}
}

func TestNoRedirectsAndFailureReasons(t *testing.T) {
	s, cat, ctx := newService(t)
	elsewhere := newFakeDest(t)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.srv.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	tg := addTarget(t, cat, TargetWebhook, redirect.URL, "", KindScanFailed)
	failing := newFakeDest(t)
	failing.code = http.StatusInternalServerError
	tf := addTarget(t, cat, TargetWebhook, failing.srv.URL+"/secret-path", "", KindScanFailed)

	s.ScanFinished(ctx, library.RunReport{Library: catalog.Library{ID: 1, Name: "Fiction"}, Status: catalog.RunFailed, Detail: "boom"})
	got := waitRecorded(t, cat, tg.ID)
	if *got.LastOK || got.LastError != "http_307" {
		t.Fatalf("redirect recorded as %+v", got)
	}
	if len(elsewhere.got) != 0 {
		t.Fatal("followed a redirect")
	}
	// A 5xx is retried (three attempts), then recorded with the status only.
	failing.wait(t, 3)
	got = waitRecorded(t, cat, tf.ID)
	if *got.LastOK || got.LastError != "http_500" || strings.Contains(got.LastError, "secret") {
		t.Fatalf("failure recorded as %+v", got)
	}

	// Nothing listening: "unreachable", never the address.
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL + "/token-xyz"
	dead.Close()
	td := addTarget(t, cat, TargetWebhook, deadURL, "", KindScanFailed)
	if reason := s.Test(ctx, *td); reason != "unreachable" {
		t.Fatalf("reason = %q", reason)
	}
	// And a test that arrives records success.
	ok := newFakeDest(t)
	to := addTarget(t, cat, TargetWebhook, ok.srv.URL, "", KindScanFailed)
	if reason := s.Test(ctx, *to); reason != "" {
		t.Fatalf("test failed: %q", reason)
	}
	if got := ok.wait(t, 1)[0]; got.body["event"] != "test" || got.body["title"] != "Test from Hearthside" {
		t.Fatalf("test body = %v", got.body)
	}
}

func TestDedupAndOfflineOnce(t *testing.T) {
	s, cat, ctx := newService(t)
	s.UpdateFound(ctx, "v2.0.0", "Two", "https://github.com/KodeStar/audiosilo-server/releases/v2.0.0")
	s.UpdateFound(ctx, "v2.0.0", "Two", "https://github.com/KodeStar/audiosilo-server/releases/v2.0.0")
	s.UpdateFound(ctx, "v2.0.1", "Two.1", "https://github.com/KodeStar/audiosilo-server/releases/v2.0.1")
	s.Flush()
	if events, _, _ := cat.ListServerEvents(ctx, 0, 10, ""); len(events) != 2 {
		t.Fatalf("update events = %d, want one per version", len(events))
	}

	lib, err := cat.CreateLibrary(ctx, catalog.Library{Name: "Lectures", Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	const detail = "The server runs as user 1000:1000 and the folder belongs to 1026:100."
	finish := func(status string) {
		id, err := cat.StartScanRun(ctx, lib.ID, "schedule", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := cat.FinishScanRun(ctx, id, status, catalog.ScanCounts{}, nil); err != nil {
			t.Fatal(err)
		}
		s.ScanFinished(ctx, library.RunReport{Library: *lib, RunID: id, Status: status, Detail: detail})
	}
	count := func() int {
		s.Flush()
		events, _, _ := cat.ListServerEvents(ctx, 0, 50, "")
		n := 0
		for _, e := range events {
			if e.Kind == KindLibraryUnavailable {
				if e.Data["detail"] != detail || !strings.Contains(compose(e, Server{}).Text, detail) {
					t.Fatalf("offline detail missing: %+v", e)
				}
				n++
			}
		}
		return n
	}
	lower := catalog.ServerEvent{Kind: KindLibraryUnavailable, Data: map[string]any{"library": "Lectures", "detail": "the server can't read /books"}}
	if got := compose(lower, Server{}).Text; !strings.HasSuffix(got, " The server can't read /books") {
		t.Fatalf("offline detail not its own sentence: %q", got)
	}
	finish(catalog.RunOK)
	finish(catalog.RunUnavailable)
	finish(catalog.RunUnavailable)
	finish(catalog.RunCancelled)   // doesn't count as being back
	finish(catalog.RunInterrupted) // nor does a scan a restart cut short
	finish(catalog.RunUnavailable)
	if n := count(); n != 1 {
		t.Fatalf("offline announced %d times while it stayed offline", n)
	}
	finish(catalog.RunOK)
	finish(catalog.RunUnavailable)
	if n := count(); n != 2 {
		t.Fatalf("offline again after coming back announced %d times in all, want 2", n)
	}
}

// TestConcurrentEmitsDedupOnce (server#408): emits of one kind and dedup key
// at the same moment (two callbacks for one waiting sign-in) announce it
// once; another key is still announced. Queued (one goroutine records them)
// and once closed, where each records on its caller's goroutine, at once
// (dedupMu).
func TestConcurrentEmitsDedupOnce(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(fmt.Sprintf("closed=%v", closed), func(t *testing.T) {
			s, cat, ctx := newService(t)
			if closed {
				s.Close()
			}
			const n = 16
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := range n {
				wg.Go(func() {
					<-start
					key := "pending:1"
					if i == 0 {
						key = "pending:2"
					}
					s.Emit(ctx, Event{Kind: KindOIDCPending, Data: map[string]any{"provider": "Keycloak"}, Dedup: key})
				})
			}
			close(start)
			wg.Wait()
			s.Flush()
			events, _, err := cat.ListServerEvents(ctx, 0, 50, KindOIDCPending)
			if err != nil {
				t.Fatal(err)
			}
			if len(events) != 2 {
				t.Fatalf("%d events for two keys emitted %d times at once, want 2", len(events), n)
			}
		})
	}
}

func TestNilServiceIsSafe(t *testing.T) {
	var s *Service
	s.Run(context.Background())
	s.Emit(context.Background(), Event{Kind: KindBookAdded})
	s.SignedIn(context.Background(), "a", "b", "c", true)
	s.UpdateFound(context.Background(), "v1", "", "")
	s.BackupFailed(context.Background(), "scheduled", "failed", "")
	s.ScanFinished(context.Background(), library.RunReport{Status: catalog.RunFailed})
	s.BridgeJobEnded(context.Background(), BridgeJob{State: "done"})
}

// A Bridge job's end names the book; a park carries its code (a failure never
// does: its progress may still name the park it was in), and the error (the
// Bridge's own text) stays in the bell.
func TestBridgeJobEnded(t *testing.T) {
	t.Parallel()
	s, cat, ctx := newService(t)
	dest := newFakeDest(t)
	addTarget(t, cat, TargetWebhook, dest.srv.URL, "", KindBridgeJobFinished, KindBridgeJobFailed)
	s.BridgeJobEnded(ctx, BridgeJob{ID: 7, Kind: "sidecars.generate", State: "done", Library: "Fiction", LibraryID: 1,
		Path: "Brandon Sanderson/The Way of Kings", Title: "The Way of Kings"})
	s.BridgeJobEnded(ctx, BridgeJob{ID: 8, Kind: "sidecars.generate", State: "needs_attention", Library: "Fiction", LibraryID: 1,
		Path: "Author/Untitled", Code: "book_not_writable", Error: "mkdir /mnt/user/books/Author/Untitled/.audiosilo: permission denied"})
	s.BridgeJobEnded(ctx, BridgeJob{ID: 9, Kind: "bridge.verify", State: "failed", Library: "Fiction", LibraryID: 1})
	got := dest.wait(t, 3)
	titles := map[string]string{}
	for _, g := range got {
		titles[g.body["title"].(string)] = g.body["event"].(string)
		if strings.Contains(string(g.raw), "/mnt/user") {
			t.Fatalf("the Bridge's error left the server: %s", g.raw)
		}
	}
	for title, kind := range map[string]string{
		"Characters and recaps ready: The Way of Kings": KindBridgeJobFinished,
		"A Bridge job needs attention: Author/Untitled": KindBridgeJobFailed,
		"Bridge check failed: Fiction":                  KindBridgeJobFailed,
	} {
		if titles[title] != kind {
			t.Errorf("no %s titled %q in %v", kind, title, titles)
		}
	}
	s.Flush()
	events, _, _ := cat.ListServerEvents(ctx, 0, 10, KindBridgeJobFailed)
	var parked catalog.ServerEvent
	for _, ev := range events {
		if ev.Data["state"] == "needs_attention" {
			parked = ev
		}
	}
	if parked.Data["code"] != "book_not_writable" || !strings.Contains(parked.Data["detail"].(string), "permission denied") ||
		parked.Data["path"] != "Author/Untitled" {
		t.Fatalf("parked event = %+v", parked.Data)
	}
	if m := compose(parked, s.server()); m.Text != "The Bridge can't write into the book's folder." ||
		m.Link != "https://books.example.com/admin/server?topic=bridge" {
		t.Fatalf("parked message = %+v", m)
	}

	// A failure whose progress still names an earlier park: no code, so no
	// reason it doesn't have.
	s.BridgeJobEnded(ctx, BridgeJob{ID: 10, Kind: "sidecars.generate", State: "failed", Library: "Fiction", LibraryID: 1,
		Path: "Author/Stale", Code: "budget_exceeded", Error: "gave up"})
	dest.wait(t, 4)
	s.Flush()
	events, _, _ = cat.ListServerEvents(ctx, 0, 10, KindBridgeJobFailed)
	for _, ev := range events {
		if ev.Data["path"] != "Author/Stale" {
			continue
		}
		if _, has := ev.Data["code"]; has {
			t.Fatalf("failed event carries a park code: %+v", ev.Data)
		}
		if m := compose(ev, s.server()); m.Text != "See the job in Settings > Bridge." {
			t.Fatalf("failed message = %+v", m)
		}
		return
	}
	t.Fatal("no event for the failed job")
}

// Each announced park reads as a sentence of its own: a spent budget fits the
// book's and the month's alike (one in config.yaml or the environment takes a
// restart, the monthly one resets); a book with no community record says it
// needs one; an unknown code (an older server hearing a newer Bridge's park)
// points at the page.
func TestBridgeParkReasons(t *testing.T) {
	t.Parallel()
	for code, want := range map[string]string{
		"budget_exceeded": "The job reached a spending limit set on the Bridge. Raise it there (one set in its config.yaml or environment needs a restart), or wait for the monthly limit to reset; the job then carries on by itself.",
		"core_needed":     "The book needs a community record before it can be contributed.",
		"something_new":   "See the job in Settings > Bridge.",
	} {
		if got := bridgeParkReason(code); got != want {
			t.Errorf("bridgeParkReason(%q) = %q, want %q", code, got, want)
		}
	}
}

// The agent, GitHub and share parks read in the bell as the console words them
// (bridge.park.<code> in admin-ui's en.json): the two stay the same.
func TestBridgeParkReasonsMatchConsole(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../admin-ui/src/i18n/locales/en.json")
	if err != nil {
		t.Fatal(err)
	}
	var en map[string]string
	if err := json.Unmarshal(raw, &en); err != nil {
		t.Fatal(err)
	}
	for _, code := range []string{"agent_credential_refused", "contrib_unavailable", "share_unconfirmed"} {
		if got, want := bridgeParkReason(code), en["bridge.park."+code]; want == "" || got != want {
			t.Errorf("bridgeParkReason(%q) = %q, the console's %q", code, got, want)
		}
	}
}

func TestSignedInDeviceIsOneLine(t *testing.T) {
	s, cat, ctx := newService(t)
	s.SignedIn(ctx, "sam", "Phone\n@everyone\x00"+strings.Repeat("x", 200), "", true)
	s.Flush()
	events, _, _ := cat.ListServerEvents(ctx, 0, 10, "")
	if len(events) != 2 || events[0].Kind != KindInviteRedeemed || events[1].Kind != KindNewDevice {
		t.Fatalf("events = %+v", events)
	}
	d := events[1].Data["device"].(string)
	if strings.ContainsAny(d, "\n\x00") || len([]rune(d)) > 100 {
		t.Fatalf("device = %q", d)
	}
}

// A destination that keeps failing waits for its retry off the workers, so the
// others' deliveries go out meanwhile.
func TestRetriesDontHoldTheWorkers(t *testing.T) {
	s, cat, ctx := newService(t)
	s.delays = []time.Duration{time.Hour} // the retry won't come during the test
	for range workers + 1 {
		failing := newFakeDest(t)
		failing.code = http.StatusServiceUnavailable
		addTarget(t, cat, TargetWebhook, failing.srv.URL, "", KindScanFailed)
	}
	good := newFakeDest(t)
	addTarget(t, cat, TargetWebhook, good.srv.URL, "", KindScanFailed)
	s.ScanFinished(ctx, library.RunReport{Library: catalog.Library{ID: 1, Name: "Fiction"}, Status: catalog.RunFailed})
	good.wait(t, 1)
}

// A failed scan's detail (the OS's own words, maybe a folder on the server) shows
// in the bell but is never sent to a destination.
func TestScanFailureDetailStaysHome(t *testing.T) {
	s, cat, ctx := newService(t)
	dest := newFakeDest(t)
	addTarget(t, cat, TargetWebhook, dest.srv.URL, "", KindScanFailed)
	s.ScanFinished(ctx, library.RunReport{Library: catalog.Library{ID: 1, Name: "Fiction"}, Status: catalog.RunFailed,
		Detail: "open /mnt/private/fiction: permission denied"})
	got := dest.wait(t, 1)[0]
	if strings.Contains(string(got.raw), "/mnt/private") {
		t.Fatalf("the detail left the server: %s", got.raw)
	}
	s.Flush()
	events, _, _ := cat.ListServerEvents(ctx, 0, 1, "")
	if events[0].Data["detail"] != "open /mnt/private/fiction: permission denied" {
		t.Fatalf("the feed lost the detail: %v", events[0].Data)
	}
}

// A retry goes where the destination is set to send now: to its new address after
// a change, and nowhere once it is switched off.
func TestRetryFollowsTheDestination(t *testing.T) {
	s, cat, ctx := newService(t)
	s.delays = []time.Duration{300 * time.Millisecond}
	old := newFakeDest(t)
	old.code = http.StatusServiceUnavailable
	moved := addTarget(t, cat, TargetWebhook, old.srv.URL, "", KindScanFailed)
	off := newFakeDest(t)
	off.code = http.StatusServiceUnavailable
	disabled := addTarget(t, cat, TargetWebhook, off.srv.URL, "", KindScanFailed)

	s.ScanFinished(ctx, library.RunReport{Library: catalog.Library{ID: 1, Name: "Fiction"}, Status: catalog.RunFailed})
	old.wait(t, 1)
	off.wait(t, 1)
	next := newFakeDest(t)
	moved.URL = next.srv.URL
	if _, err := cat.SaveNotifyTarget(ctx, *moved); err != nil {
		t.Fatal(err)
	}
	disabled.Enabled = false
	if _, err := cat.SaveNotifyTarget(ctx, *disabled); err != nil {
		t.Fatal(err)
	}
	next.wait(t, 1)
	waitQuiet(t, s) // the switched-off one's retry has ended too
	old.mu.Lock()
	off.mu.Lock()
	defer old.mu.Unlock()
	defer off.mu.Unlock()
	if len(old.got) != 1 || len(off.got) != 1 {
		t.Fatalf("retried to the old address %d times, to a switched-off one %d times", len(old.got)-1, len(off.got)-1)
	}
}

func TestSameOrigin(t *testing.T) {
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"https://a.example/x", "https://A.example/y", true},
		{"https://a.example/x", "https://a.example:443/x", true},
		{"http://a.example/x", "http://a.example:80/x", true},
		{"https://a.example/x", "http://a.example/x", false},
		{"https://a.example/x", "https://a.example:8443/x", false},
		{"https://a.example/x", "https://b.example/x", false},
	} {
		if got := SameOrigin(c.a, c.b); got != c.same {
			t.Errorf("SameOrigin(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

// A description-only job (sidecars.describe) is worded as the description,
// finished or failed; a park still reads its code's sentence.
func TestBridgeDescribeJobWording(t *testing.T) {
	t.Parallel()
	s, _, _ := newService(t)
	event := func(kind, state string) catalog.ServerEvent {
		return catalog.ServerEvent{Kind: kind, Data: map[string]any{"job_kind": "sidecars.describe", "state": state,
			"title": "The Way of Kings", "code": "budget_exceeded"}}
	}
	if m := compose(event(KindBridgeJobFinished, "done"), s.server()); m.Title != "Description ready: The Way of Kings" ||
		m.Text != "Listeners see it in the player's About when the book has no other description." {
		t.Errorf("finished = %+v", m)
	}
	if m := compose(event(KindBridgeJobFailed, "failed"), s.server()); m.Title != "Description failed: The Way of Kings" {
		t.Errorf("failed = %+v", m)
	}
	if m := compose(event(KindBridgeJobFailed, "needs_attention"), s.server()); m.Title != "A Bridge job needs attention: The Way of Kings" ||
		!strings.Contains(m.Text, "spending limit") {
		t.Errorf("parked = %+v", m)
	}
}

// The community jobs (sidecars.contribute, meta.correct) are worded as what
// went to the community, finished or failed, and a contribute job that filed
// nothing never as shared.
func TestBridgeCommunityJobWording(t *testing.T) {
	t.Parallel()
	s, _, _ := newService(t)
	for kind, want := range map[string]struct{ done, text, failed string }{
		"sidecars.contribute": {"Shared with the community: Mistborn", "went to the community for review", "Sharing with the community failed: Mistborn"},
		"meta.correct":        {"Corrections sent: Mistborn", "corrections went to the community for review", "Corrections failed: Mistborn"},
	} {
		event := func(ev, state string) catalog.ServerEvent {
			return catalog.ServerEvent{Kind: ev, Data: map[string]any{"job_kind": kind, "state": state, "title": "Mistborn"}}
		}
		if m := compose(event(KindBridgeJobFinished, "done"), s.server()); m.Title != want.done || !strings.Contains(m.Text, want.text) {
			t.Errorf("%s finished = %+v", kind, m)
		}
		if m := compose(event(KindBridgeJobFailed, "failed"), s.server()); m.Title != want.failed {
			t.Errorf("%s failed = %+v", kind, m)
		}
	}
	// A contribute job that filed nothing (the community had it all) says so.
	ev := catalog.ServerEvent{Kind: KindBridgeJobFinished, Data: map[string]any{"job_kind": "sidecars.contribute",
		"state": "done", "title": "Mistborn", "shared_nothing": true}}
	if m := compose(ev, s.server()); m.Title != "Already in the community: Mistborn" ||
		!strings.Contains(m.Text, "nothing was sent") || strings.Contains(m.Text, "for review") {
		t.Errorf("shared nothing = %+v", m)
	}
}

// A chapter detection job (chapters.detect) is worded as the chapters: found,
// or failed; a park because no chapters were heard says what to do instead. A
// finished one promises listeners the chapters only when they are the book's
// now (chapters_source generated); else, or when that isn't known, it says
// they were saved but the book uses other chapters, and under an admin's edit
// (saved while the job ran) that reverting it brings them in.
func TestBridgeDetectJobWording(t *testing.T) {
	t.Parallel()
	s, _, _ := newService(t)
	event := func(kind, state string) catalog.ServerEvent {
		return catalog.ServerEvent{Kind: kind, Data: map[string]any{"job_kind": "chapters.detect", "state": state,
			"title": "The Black Gate", "code": "chapters_not_detected", "chapters_source": "generated"}}
	}
	if m := compose(event(KindBridgeJobFinished, "done"), s.server()); m.Title != "Chapters found: The Black Gate" ||
		m.Text != "Listeners see them in the player now." {
		t.Errorf("finished = %+v", m)
	}
	for _, src := range []string{"files", "community", ""} {
		ev := event(KindBridgeJobFinished, "done")
		ev.Data["chapters_source"] = src
		if m := compose(ev, s.server()); m.Title != "Chapters found: The Black Gate" ||
			strings.Contains(m.Text, "Listeners see") || !strings.Contains(m.Text, "uses other chapters") {
			t.Errorf("finished on %q chapters = %+v", src, m)
		}
	}
	edited := event(KindBridgeJobFinished, "done")
	edited.Data["chapters_source"] = catalog.ChaptersFromEdited
	if m := compose(edited, s.server()); m.Title != "Chapters found: The Black Gate" ||
		!strings.Contains(m.Text, "edited on this server. Revert the edit") || strings.Contains(m.Text, "chapter source") {
		t.Errorf("finished on edited chapters = %+v", m)
	}
	if m := compose(event(KindBridgeJobFailed, "failed"), s.server()); m.Title != "Chapters failed: The Black Gate" {
		t.Errorf("failed = %+v", m)
	}
	if m := compose(event(KindBridgeJobFailed, "needs_attention"), s.server()); m.Title != "A Bridge job needs attention: The Black Gate" ||
		!strings.Contains(m.Text, "couldn't find the chapters in the narration") {
		t.Errorf("parked = %+v", m)
	}
}

// A read-along job (readalong.align) is worded as the read-along: ready with
// how much of the ebook lined up (rounded down, never claiming more), or
// failed; its event carries the coverage only once done.
func TestBridgeReadalongJobWording(t *testing.T) {
	t.Parallel()
	s, cat, ctx := newService(t)
	cov := 0.996
	s.BridgeJobEnded(ctx, BridgeJob{ID: 1, Kind: "readalong.align", State: "done", Library: "Fiction", LibraryID: 1,
		Path: "Nordon/Loyalists", Title: "Loyalists", Coverage: &cov})
	s.BridgeJobEnded(ctx, BridgeJob{ID: 2, Kind: "readalong.align", State: "failed", Library: "Fiction", LibraryID: 1,
		Path: "Nordon/Loyalists", Title: "Loyalists", Coverage: &cov, Error: "the ebook and the narration don't match: 31% lined up"})
	s.Flush()
	done, _, _ := cat.ListServerEvents(ctx, 0, 10, KindBridgeJobFinished)
	if len(done) != 1 || done[0].Data["coverage"] != 0.996 {
		t.Fatalf("finished events = %+v", done)
	}
	if m := compose(done[0], s.server()); m.Title != "Read-along made: Loyalists (99% lined up)" ||
		m.Text != "It is saved with the book. Open the book in a compatible AudioSilo player to follow the text with the narration." {
		t.Errorf("finished = %+v", m)
	}
	s.Flush()
	failed, _, _ := cat.ListServerEvents(ctx, 0, 10, KindBridgeJobFailed)
	if len(failed) != 1 || failed[0].Data["coverage"] != nil {
		t.Fatalf("failed events = %+v", failed)
	}
	if m := compose(failed[0], s.server()); m.Title != "Read-along failed: Loyalists" {
		t.Errorf("failed = %+v", m)
	}
	// Exactly a whole percentage stays that percentage; no coverage, no figure.
	ev := catalog.ServerEvent{Kind: KindBridgeJobFinished, Data: map[string]any{"job_kind": "readalong.align",
		"state": "done", "title": "Alice", "coverage": 0.29}}
	if m := compose(ev, s.server()); m.Title != "Read-along made: Alice (29% lined up)" {
		t.Errorf("29%% = %q", m.Title)
	}
	delete(ev.Data, "coverage")
	if m := compose(ev, s.server()); m.Title != "Read-along made: Alice" {
		t.Errorf("no coverage = %q", m.Title)
	}
}

// A finished LibriVox fetch claims its recording only when its book is
// matched to it (server#379): the event carries librivox_match, and a book the
// fold couldn't match, or one adopted with an admin's match, says so instead.
// A fetch that placed no book is named by the work it was adding.
func TestBridgeLibrivoxJobWording(t *testing.T) {
	t.Parallel()
	s, cat, ctx := newService(t)
	for i, match := range []string{catalog.LibrivoxMatched, catalog.LibrivoxKept, catalog.LibrivoxUnmatched, ""} {
		s.BridgeJobEnded(ctx, BridgeJob{ID: int64(i + 1), Kind: bridge.KindLibrivoxFetch, State: bridge.StateDone,
			Library: "Classics", LibraryID: 1, Path: "Brooke/Johnny Crow's Garden", Title: "Johnny Crow's Garden",
			LibrivoxMatch: match})
	}
	s.BridgeJobEnded(ctx, BridgeJob{ID: 9, Kind: bridge.KindLibrivoxFetch, State: bridge.StateFailed,
		Library: "Classics", LibraryID: 1, Title: "Johnny Crow's Garden", LibrivoxMatch: catalog.LibrivoxUnmatched})
	s.Flush()
	done, _, err := cat.ListServerEvents(ctx, 0, 10, KindBridgeJobFinished)
	if err != nil || len(done) != 4 {
		t.Fatalf("finished events = %+v, %v", done, err)
	}
	want := map[any]string{
		catalog.LibrivoxMatched: "It is in the library now, matched to its LibriVox recording.",
		catalog.LibrivoxKept:    "It is in the library now. It was there already and keeps the match it had.",
		catalog.LibrivoxUnmatched: "It is in the library now, but it couldn't be matched to its LibriVox recording. " +
			"Add it again from Library > LibriVox to match it.",
		nil: "It is in the library now.",
	}
	for _, ev := range done {
		m := compose(ev, s.server())
		if m.Title != "Added from LibriVox: Johnny Crow's Garden" || m.Text != want[ev.Data["librivox_match"]] {
			t.Errorf("%v: %+v", ev.Data["librivox_match"], m)
		}
		// Only the unmatched one is a warning (the bell's tone for it).
		if warn := ev.Data["librivox_match"] == catalog.LibrivoxUnmatched; (m.Color == colorWarn) != warn || slices.Contains(m.Tags, "warning") != warn {
			t.Errorf("%v: color %v tags %v, want a warning %v", ev.Data["librivox_match"], m.Color, m.Tags, warn)
		}
	}
	s.Flush()
	failed, _, _ := cat.ListServerEvents(ctx, 0, 10, KindBridgeJobFailed)
	if len(failed) != 1 || failed[0].Data["librivox_match"] != nil {
		t.Fatalf("failed events = %+v", failed)
	}
	if m := compose(failed[0], s.server()); m.Title != "Adding from LibriVox failed: Johnny Crow's Garden" {
		t.Errorf("failed = %+v", m)
	}
}

func TestBooksReleased(t *testing.T) {
	t.Parallel()
	s, cat, ctx := newService(t)
	if !slices.Contains(Kinds, KindBookReleased) {
		t.Fatal("book_released must be a kind a destination can subscribe to")
	}
	titles := []string{"Leviathan Falls (The Expanse #9)", "Memory's Legion (The Expanse #9.5)"}
	s.BooksReleased(ctx, 7, titles, "released:abc")
	s.BooksReleased(ctx, 7, titles, "released:abc") // the same run's releases: said once
	s.BooksReleased(ctx, 0, nil, "released:none")   // nothing new: no event
	s.Flush()
	events, _, err := cat.ListServerEvents(ctx, 0, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Kind != KindBookReleased {
		t.Fatalf("events = %+v", events)
	}
	m := compose(events[0], s.server())
	if m.Title != "7 new releases in your series" ||
		m.Text != "Leviathan Falls (The Expanse #9)\nMemory's Legion (The Expanse #9.5)\nand 5 more" ||
		m.Link != "https://books.example.com/admin/library/series" {
		t.Fatalf("message = %+v", m)
	}
	one := events[0]
	one.Data = map[string]any{"count": float64(1), "titles": []any{"Leviathan Falls (The Expanse #9)"}}
	if m := compose(one, s.server()); m.Title != "1 new release in your series" || m.Text != "Leviathan Falls (The Expanse #9)" {
		t.Fatalf("one release = %+v", m)
	}
}

// A failed backup's message names the folder's owner problem when the folder
// refused the server (the detail backup.Result carries, kept in the event), and
// stays generic for an event without one (server#368).
func TestBackupFailedNamesTheOwnerProblem(t *testing.T) {
	t.Parallel()
	s, cat, ctx := newService(t)
	detail := "the server can't write to /backups: permission denied. The server runs as user 1000:1000 and the folder belongs to 1026:100. Set PUID=1026 and PGID=100 (the folder's owner) on the container, or give user 1000:1000 read and write access to the folder."
	s.BackupFailed(ctx, "scheduled", "permission_denied", detail)
	s.BackupFailed(ctx, "manual", "disk_full", "")
	// No Flush: BackupFailed returns once its event is recorded (the console
	// reads the feed as soon as it sees the backup's run end).
	events, _, err := cat.ListServerEvents(ctx, 0, 10, "")
	if err != nil || len(events) != 2 {
		t.Fatalf("events = %v, %v", events, err)
	}
	byErr := map[string]catalog.ServerEvent{}
	for _, ev := range events {
		byErr[ev.Data["error"].(string)] = ev
	}
	if _, ok := byErr["disk_full"].Data["detail"]; ok {
		t.Fatal("an empty detail was stored")
	}
	m := compose(byErr["permission_denied"], s.server())
	if want := "The server can't write to /backups: permission denied. The server runs as user 1000:1000"; !strings.HasPrefix(m.Text, want) {
		t.Fatalf("text = %q, want it to start %q", m.Text, want)
	}
	old := catalog.ServerEvent{Kind: KindBackupFailed, Data: map[string]any{"error": "permission_denied"}}
	if m := compose(old, s.server()); !strings.Contains(m.Text, "Server > Logs names the folder") {
		t.Fatalf("text without a detail = %q", m.Text)
	}
}

// Each podcast kind is worded with the show's name and, for a failing feed,
// its code as a sentence (an HTTP status as such, an unknown code generically).
func TestPodcastNoticeWording(t *testing.T) {
	s, cat, ctx := newService(t)
	srv := s.server()
	n := catalog.PodcastNotice{Library: "Pods", LibraryID: 4, ShowPath: "Example Show", ShowID: "a1b2c3d4e5f60718", Show: "Example\nShow"}
	emit := func(n catalog.PodcastNotice) message {
		t.Helper()
		kind, data, dedup := PodcastEvent(n)
		s.Emit(ctx, Event{Kind: kind, Data: data, Dedup: dedup})
		s.Flush()
		events, _, err := cat.ListServerEvents(ctx, 0, 1, "")
		if err != nil || len(events) == 0 {
			t.Fatalf("no event: %v", err)
		}
		return compose(events[0], srv)
	}
	if m := emit(catalog.PodcastNotice{Kind: catalog.PodcastBridgeOffline}); m.Title != "The Bridge cannot reach the internet" || m.Text != "Podcast feeds are not being checked." || !strings.Contains(m.Link, "topic=bridge") {
		t.Fatalf("Bridge outage: %+v", m)
	}
	news := n
	news.Kind, news.Titles, news.EpisodeIDs = catalog.PodcastEpisodesNew, []string{"Five", "Four"}, []string{"g", "f", "e", "d", "c", "b", "a"}
	m := emit(news)
	if m.Title != "7 new episodes of Example Show" || m.Text != "Five\nFour\nand 5 more" ||
		m.Link != "https://books.example.com/admin/library/libraries" || m.Color != colorInfo {
		t.Fatalf("episodes = %+v", m)
	}
	news.Titles, news.EpisodeIDs = []string{"Six"}, []string{"h"}
	if m := emit(news); m.Title != "1 new episode of Example Show" || m.Text != "Six" {
		t.Fatalf("one episode = %+v", m)
	}
	for _, c := range []struct {
		code     string
		failures int
		text     string
	}{
		{"timeout", 3, "The feed didn't answer in time. 3 checks in a row failed."},
		{"http_503", 4, "The feed answered HTTP 503. 4 checks in a row failed."},
		{"http_310", 3, "The feed's address redirects too many times. 3 checks in a row failed."},
		{"redirect_loop", 3, "The feed's address redirects too many times. 3 checks in a row failed."},
		{"gone", 1, "The feed's address says it is gone, so the Bridge stopped checking it. Follow the show again by its new address."},
		{"feed_secret_missing", 0, "The Bridge no longer has this private feed's address. Follow the show again by its address to restore it."},
		{"http_5xx", 3, "The Bridge couldn't check the feed. 3 checks in a row failed."},
		{"Bad Code: https://x.example/", 3, "The Bridge couldn't check the feed. 3 checks in a row failed."},
		// A code it doesn't word goes out as "failed": a lowercase token could
		// be anything the Bridge put there.
		{"privatehost_token42", 3, "The Bridge couldn't check the feed. 3 checks in a row failed."},
	} {
		failing := n
		failing.Kind, failing.Code, failing.Failures = catalog.PodcastFeedFailing, c.code, c.failures
		m := emit(failing)
		if m.Title != "A podcast feed is failing: Example Show" || m.Text != c.text || m.Priority != 4 || m.Color != colorWarn {
			t.Fatalf("failing %s = %+v", c.code, m)
		}
	}
	s.Flush()
	events, _, _ := cat.ListServerEvents(ctx, 0, 1, KindPodcastFeedFailing)
	if len(events) != 1 || events[0].Data["code"] != "failed" {
		t.Fatalf("an unknown code is carried as %+v", events)
	}
	back := n
	back.Kind = catalog.PodcastFeedRecovered
	if m := emit(back); m.Title != "A podcast feed is back: Example Show" || m.Link != "https://books.example.com/admin/library/libraries" {
		t.Fatalf("recovered = %+v", m)
	}
	// A private show goes unnamed, its episodes untitled.
	private := news
	private.Private, private.Titles, private.EpisodeIDs = true, []string{"Secret Episode"}, []string{"p", "q"}
	if m := emit(private); m.Title != "A private podcast has 2 new episodes" || m.Text != "" {
		t.Fatalf("private episodes = %+v", m)
	}
	private.EpisodeIDs = []string{"r"}
	if m := emit(private); m.Title != "A private podcast has 1 new episode" || m.Text != "" {
		t.Fatalf("private episode = %+v", m)
	}
	private.Kind, private.Code, private.Failures = catalog.PodcastFeedFailing, "http_500", 3
	if m := emit(private); m.Title != "A private podcast feed is failing" || m.Text != "The feed answered HTTP 500. 3 checks in a row failed." {
		t.Fatalf("private failing = %+v", m)
	}
	private.Kind = catalog.PodcastFeedRecovered
	if m := emit(private); m.Title != "A private podcast feed is back" {
		t.Fatalf("private recovered = %+v", m)
	}
	// A feed without a title is named by its folder, as one plain line too.
	back.Show = ""
	if m := emit(back); m.Title != "A podcast feed is back: Example Show" {
		t.Fatalf("untitled = %+v", m)
	}
	back.ShowPath = "Example\tShow"
	if m := emit(back); m.Title != "A podcast feed is back: Example Show" {
		t.Fatalf("untitled, a folder with a control character = %+v", m)
	}
}

// The same new episodes are known by one dedup key whatever their order (the
// scheduled scan and the Bridge's rescan), other new episodes of the show by
// another; a feed failing or back has none (the catalog's run tells each once).
func TestPodcastEpisodesDedup(t *testing.T) {
	n := catalog.PodcastNotice{Kind: catalog.PodcastEpisodesNew, LibraryID: 1, ShowID: "a1b2c3d4e5f60718", Show: "S", Titles: []string{"B", "A"}, EpisodeIDs: []string{"b", "a"}}
	_, _, first := PodcastEvent(n)
	n.EpisodeIDs = []string{"a", "b"}
	_, _, same := PodcastEvent(n)
	n.EpisodeIDs = []string{"c"}
	_, _, other := PodcastEvent(n)
	if first == "" || same != first || other == first {
		t.Fatalf("dedup keys %q, %q, %q: want the same set once, another set apart", first, same, other)
	}
	n.Kind = catalog.PodcastFeedFailing
	if kind, _, dedup := PodcastEvent(n); kind != KindPodcastFeedFailing || dedup != "" {
		t.Fatalf("failing: %q, dedup %q", kind, dedup)
	}
	if kind, _, _ := PodcastEvent(catalog.PodcastNotice{Kind: "other"}); kind != "" {
		t.Fatalf("an unknown notice is recorded as %q", kind)
	}
}

// A podcast library's scan adds episodes, which are told per show: it raises
// no book_added.
func TestPodcastScanRaisesNoBookAdded(t *testing.T) {
	s, cat, ctx := newService(t)
	for _, kind := range []string{catalog.KindPodcasts, catalog.KindBooks} {
		s.ScanFinished(ctx, library.RunReport{
			Library: catalog.Library{ID: 1, Name: kind, Kind: kind}, Status: catalog.RunOK,
			Counts: catalog.ScanCounts{Added: 3}, AddedTitles: []string{"Ep"},
		})
	}
	s.Flush()
	events, _, _ := cat.ListServerEvents(ctx, 0, 10, KindBookAdded)
	if len(events) != 1 || events[0].Data["library"] != catalog.KindBooks {
		t.Fatalf("book_added = %+v, want the books library's only", events)
	}
}

// LEAK: a private show's feed address is in the database and inside the
// Bridge's error text, and neither its address, host nor any part of the
// error reaches a webhook, ntfy or Discord body, or the bell's data; nor do
// its title, its folder or its episodes' titles (a private show is hidden from
// admins who don't follow it).
func TestPodcastNoticesNeverLeakTheFeed(t *testing.T) {
	s, cat, ctx := newService(t)
	cat.SetPodcastNotice(s.PodcastListener())
	hook, push := newFakeDest(t), newFakeDest(t)
	kinds := []string{KindPodcastEpisodesNew, KindPodcastFeedFailing, KindPodcastFeedRecovered}
	addTarget(t, cat, TargetWebhook, hook.srv.URL, "sig", kinds...)
	addTarget(t, cat, TargetNtfy, push.srv.URL+"/pods", "", kinds...)

	lib, err := cat.CreateLibrary(ctx, catalog.Library{Name: "Pods", Root: t.TempDir(), Kind: catalog.KindPodcasts})
	if err != nil {
		t.Fatal(err)
	}
	const secretURL = "https://member:hunter2@private.feeds.example.net/rss/sekrit-token-42.xml?auth=TOKEN42"
	secrets := []string{"hunter2", "private.feeds.example.net", "sekrit-token-42", "TOKEN42", "member:", "rss/",
		"Example Show", "Example%20Show", "Episode Four", "show_path"}
	f, err := feed.ReadFile("../podcast/testdata", "../podcast/testdata/feed-v1.json", "Example Show", nil)
	if err != nil {
		t.Fatal(err)
	}
	f.Private, f.FeedURL, f.FeedHost = true, secretURL, "private.feeds.example.net"
	if _, err := cat.IndexPodcastShow(ctx, lib.ID, "Example Show", "s1", "", "", f, nil, false, false); err != nil {
		t.Fatal(err)
	}
	show := "Example Show"
	poll := func(id int64, state, code string) {
		t.Helper()
		j := bridge.Job{ID: id, Kind: bridge.KindPodcastPoll, LibraryID: &lib.ID, Path: &show, State: state,
			Params: json.RawMessage(`{"show_id":"a1b2c3d4e5f60718","scheduled":true}`), Result: json.RawMessage(`{"status":200,"next_poll_seconds":900}`),
			Error: "GET " + secretURL + " failed"}
		if state == bridge.StateFailed {
			raw, _ := json.Marshal(map[string]string{"code": code, "message": "fetching " + secretURL + ": connection refused"})
			j.Result = raw
		}
		if err := cat.FoldPodcastJob(ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	for id := range int64(catalog.NetworkFailingAfter) {
		poll(id+1, bridge.StateFailed, "network")
	}
	poll(100, bridge.StateDone, "")
	grown := *f
	grown.Episodes = append([]feed.Episode{{ID: "1111111111111111", GUID: "x", Path: "Example Show/2026-10-26-1111111111.mp3",
		Title: "Episode Four", Published: "2026-10-26T21:00:00Z", FirstSeen: time.Now().UTC().Format(time.RFC3339), EpisodeType: "full",
		Enclosure: feed.Enclosure{URL: secretURL + "&ep=4"}}}, f.Episodes...)
	if _, err := cat.IndexPodcastShow(ctx, lib.ID, "Example Show", "s2", "", "", &grown, nil, false, false); err != nil {
		t.Fatal(err)
	}

	s.Flush()
	events, _, err := cat.ListServerEvents(ctx, 0, 10, "")
	if err != nil || len(events) != 3 {
		t.Fatalf("events = %+v, %v; want failing, recovered, new episodes", events, err)
	}
	var bodies []string
	for _, r := range append(hook.wait(t, 3), push.wait(t, 3)...) {
		bodies = append(bodies, string(r.raw))
	}
	for _, ev := range events {
		data, _ := json.Marshal(ev.Data)
		discord, _ := json.Marshal(discordBody(compose(ev, s.server()), s.server()))
		bodies = append(bodies, string(data), string(discord))
	}
	for _, b := range bodies {
		for _, secret := range secrets {
			if strings.Contains(b, secret) {
				t.Fatalf("%q leaked into %s", secret, b)
			}
		}
	}
	// What is sent says a private podcast and the code.
	for _, want := range [][]string{
		{`"code":"network"`, `"private":true`, "A private podcast feed is failing"},
		{`"private":true`, "A private podcast feed is back"},
		{`"private":true`, `"count":1`, "A private podcast has 1 new episode"},
	} {
		if !slices.ContainsFunc(bodies, func(b string) bool {
			return !slices.ContainsFunc(want, func(w string) bool { return !strings.Contains(b, w) })
		}) {
			t.Fatalf("no webhook body says %q: %v", want, bodies)
		}
	}
}

// server#235: a single sign-on waiting for an admin is told once per waiting
// row, named by the person's name or username and the reason's code, never
// their email (a name or username holding an "@" is left out) or anything the
// method isn't given; a dismissed row recorded again is a new row and told
// again. Every destination and the bell get the same facts.
func TestOIDCPending(t *testing.T) {
	s, cat, ctx := newService(t)
	if !slices.Contains(Kinds, KindOIDCPending) {
		t.Fatal("oidc_pending must be a kind a destination can subscribe to")
	}
	hook := newFakeDest(t)
	addTarget(t, cat, TargetWebhook, hook.srv.URL, "", KindOIDCPending)

	s.OIDCPending(ctx, 7, "10.0.0.1", "Keycloak", "Bob Smith", "bob", "unverified_email")
	s.OIDCPending(ctx, 7, "10.0.0.1", "Keycloak", "Bob Smith", "bob", "unverified_email") // the same row again: said once
	s.OIDCPending(ctx, 9, "10.0.0.1", "Keycloak", "", "carol@example.org", "made_up")     // an email as the username
	s.OIDCPending(ctx, 0, "10.0.0.1", "Keycloak", "Dan", "dan", "no_match")               // no row: nothing
	s.Flush()
	events, _, err := cat.ListServerEvents(ctx, 0, 10, KindOIDCPending)
	if err != nil || len(events) != 2 {
		t.Fatalf("events = %+v, %v; want one per row", events, err)
	}
	bob, carol := events[1], events[0]
	if len(bob.Data) != 3 || bob.Data["provider"] != "Keycloak" || bob.Data["person"] != "Bob Smith" ||
		bob.Data["reason"] != "unverified_email" {
		t.Fatalf("bob's data = %v", bob.Data)
	}
	if len(carol.Data) != 1 || carol.Data["provider"] != "Keycloak" {
		t.Fatalf("carol's data = %v; want the provider only (no email, no unknown code)", carol.Data)
	}
	m := compose(bob, s.server())
	if m.Title != "Bob Smith is waiting to sign in with Keycloak" ||
		m.Text != "Their email matches an account, but the provider hasn't verified it. Link it to an account, make one, or dismiss it in People." ||
		m.Link != "https://books.example.com/admin/people" {
		t.Fatalf("bob's message = %+v", m)
	}
	if m := compose(carol, s.server()); m.Title != "Someone is waiting to sign in with Keycloak" ||
		!strings.HasPrefix(m.Text, "No account took the sign-in.") {
		t.Fatalf("carol's message = %+v", m)
	}
	var bodies []string
	for _, r := range hook.wait(t, 2) {
		bodies = append(bodies, string(r.raw))
	}
	for _, ev := range events {
		discord, _ := json.Marshal(discordBody(compose(ev, s.server()), s.server()))
		bodies = append(bodies, string(discord))
	}
	for _, b := range bodies {
		if strings.Contains(b, "@") || strings.Contains(b, "carol") {
			t.Fatalf("a body names the email: %s", b)
		}
	}
	// Every reason a sign-in can wait for is worded here too.
	for _, reason := range oidc.PendingReasons {
		if oidcPendingText[reason] == "" {
			t.Fatalf("reason %s has no words", reason)
		}
	}
	// An "@" past the 100 kept is seen all the same: the name is left out
	// whole, not cut to the address's local part.
	s.OIDCPending(ctx, 11, "10.0.0.1", "Keycloak", strings.Repeat("x", 99)+"carolsmith@example.org", "", "no_match")
	s.Flush()
	events, _, err = cat.ListServerEvents(ctx, 0, 1, KindOIDCPending)
	if err != nil || len(events) != 1 || events[0].Data["person"] != nil {
		t.Fatalf("a long name with an address: %+v, %v", events, err)
	}
}

// TestOIDCPendingCapped: a provider anyone can sign up at raises at most
// oidcPendingPerHour waiting-sign-in notifications an hour from one address
// (server#408): the rest from it are not announced then (denied), while a
// person waiting from another address still is (allowed: one noisy source
// doesn't use up everyone's hour), up to oidcPendingCeiling in all (denied
// past it). A row already told isn't counted again; past the hour a row left
// out is told at the person's next attempt (allowed).
func TestOIDCPendingCapped(t *testing.T) {
	s, cat, ctx := newService(t)
	now := time.Now()
	s.now = func() time.Time { return now }
	count := func() int {
		t.Helper()
		s.Flush()
		events, _, err := cat.ListServerEvents(ctx, 0, 100, KindOIDCPending)
		if err != nil {
			t.Fatal(err)
		}
		return len(events)
	}
	const noisy, home = "203.0.113.9", "198.51.100.7"
	id := int64(0)
	next := func() int64 { id++; return id }
	for range oidcPendingPerHour + 3 {
		s.OIDCPending(ctx, next(), noisy, "Keycloak", "Throwaway", "", "no_match")
	}
	leftOut := id
	if n := count(); n != oidcPendingPerHour {
		t.Fatalf("%d told from one address within the hour, want %d", n, oidcPendingPerHour)
	}
	// Another address in the same hour: told, the noisy one's cap isn't its.
	s.OIDCPending(ctx, next(), home, "Keycloak", "Bob Smith", "", "no_match")
	if n := count(); n != oidcPendingPerHour+1 {
		t.Fatalf("%d told, want the person from another address told too", n)
	}
	// Many addresses: no more than the ceiling in all.
	for i := range oidcPendingCeiling {
		s.OIDCPending(ctx, next(), "192.0.2."+strconv.Itoa(i), "Keycloak", "Throwaway", "", "no_match")
	}
	if n := count(); n != oidcPendingCeiling {
		t.Fatalf("%d told from every address within the hour, want the ceiling %d", n, oidcPendingCeiling)
	}
	// A row already told, again: not told twice, and it takes no place.
	now = now.Add(time.Hour + time.Second)
	for range oidcPendingPerHour {
		s.OIDCPending(ctx, 1, noisy, "Keycloak", "Throwaway", "", "no_match")
	}
	// One left out within the cap is told at the person's next attempt.
	s.OIDCPending(ctx, leftOut, noisy, "Keycloak", "Throwaway", "", "no_match")
	if n := count(); n != oidcPendingCeiling+1 {
		t.Fatalf("%d told after the hour, want the one left out told now (%d)", n, oidcPendingCeiling+1)
	}
}

// An Audible backup is worded as one (bridge#47), named by the title it backed
// up, rather than as a "Bridge job".
func TestBridgeAudibleImportWording(t *testing.T) {
	t.Parallel()
	s, cat, ctx := newService(t)
	s.BridgeJobEnded(ctx, BridgeJob{ID: 1, Kind: bridge.KindAudibleImport, State: bridge.StateDone,
		Library: "Fiction", LibraryID: 1, Path: "Weir/Project Hail Mary", Title: "Project Hail Mary"})
	s.BridgeJobEnded(ctx, BridgeJob{ID: 2, Kind: bridge.KindAudibleImport, State: bridge.StateFailed,
		Library: "Fiction", LibraryID: 1, Title: "Artemis", Error: "disk full"})
	s.Flush()
	done, _, err := cat.ListServerEvents(ctx, 0, 10, KindBridgeJobFinished)
	if err != nil || len(done) != 1 {
		t.Fatalf("finished events = %+v, %v", done, err)
	}
	if m := compose(done[0], s.server()); m.Title != "Backed up from Audible: Project Hail Mary" || m.Text != "It is in the library now." {
		t.Errorf("finished = %+v", m)
	}
	s.Flush()
	failed, _, err := cat.ListServerEvents(ctx, 0, 10, KindBridgeJobFailed)
	if err != nil || len(failed) != 1 {
		t.Fatalf("failed events = %+v, %v", failed, err)
	}
	if m := compose(failed[0], s.server()); !strings.HasPrefix(m.Title, "Audible backup failed: Artemis") {
		t.Errorf("failed = %+v", m)
	}
}
