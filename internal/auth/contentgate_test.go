package auth

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// appSees is the gate for a session of app/version that listed no kinds.
func appSees(app, version string, k ContentKind) bool {
	return Credential{Kind: KindSession, Client: ClientInfo{App: app, Version: version}}.Sees(k)
}

func TestPodcastGate(t *testing.T) {
	old := PodcastPlayerMinVersion
	defer func() { PodcastPlayerMinVersion = old }()
	for _, min := range []string{"", old} {
		PodcastPlayerMinVersion = min
		for _, tc := range []struct {
			app, version string
			want         bool
		}{
			{"AudioSilo Admin", "", true}, {"AudioSilo Admin", "old", true}, {"AudioSilo", "dev", true},
			{"AudioSilo", "2.2.0", min != ""}, {"AudioSilo", "2.2.1", min != ""}, {"AudioSilo", "3.0.0", min != ""},
			{"AudioSilo", "2.2.0-rc.1", min != ""}, {"AudioSilo", "2.10.0-beta+build", min != ""},
			{"AudioSilo", "2.1.0", false}, {"AudioSilo", "2.1.99", false}, {"AudioSilo", "1.9.9", false},
			{"AudioSilo", "", false}, {"AudioSilo", "2.x.0", false}, {"AudioSilo", "-", false}, {"AudioSilo", "2.3", false}, {"AudioSilo", "+", false},
			{"AudioSilo Bridge", "dev", false}, {"AudioSilo Manager", "dev", false}, {"", "", false},
			{"AudioSilo Bridge", "2.2.0", false}, {"AudioSilo Manager", "3.0.0", false}, {"", "2.2.0", false},
		} {
			if got := appSees(tc.app, tc.version, ContentPodcasts); got != tc.want {
				t.Errorf("min=%q %s/%s=%t", min, tc.app, tc.version, got)
			}
		}
	}
}

// TestPodcastPlayerMinVersionShipped pins the shipped minimum: the first player
// with podcast views. TestPodcastGate covers the comparison at this value.
func TestPodcastPlayerMinVersionShipped(t *testing.T) {
	if PodcastPlayerMinVersion != "2.2.0" {
		t.Fatalf("PodcastPlayerMinVersion = %q, want 2.2.0", PodcastPlayerMinVersion)
	}
}

// TestNarrationEbookGate is the narration EPUB's gate (playerAtLeast at
// NarrationEbookPlayerMinVersion): allowed for the console, a dev player and a
// 2.8.0 player or later (a 2.8.0 pre-release too); denied for a 2.7.x player, a
// watch, a client that sent no header and anything else.
func TestNarrationEbookGate(t *testing.T) {
	if NarrationEbookPlayerMinVersion != "2.8.0" {
		t.Fatalf("NarrationEbookPlayerMinVersion = %q, want 2.8.0", NarrationEbookPlayerMinVersion)
	}
	for _, tc := range []struct {
		app, version string
		want         bool
	}{
		{"AudioSilo Admin", "", true}, {"AudioSilo", "dev", true}, {"AudioSilo", "2.8.0", true},
		{"AudioSilo", "2.8.0-rc.1", true}, {"AudioSilo", "2.8.1", true}, {"AudioSilo", "3.0.0", true},
		{"AudioSilo", "2.7.1", false}, {"AudioSilo", "2.7.99", false}, {"AudioSilo", "2.2.0", false},
		{"AudioSilo", "", false}, {"AudioSilo", "2.8", false},
		{"audiosilo-watch", "2.8.0", false}, {"AudioSilo Bridge", "2.8.0", false}, {"", "", false},
	} {
		if got := appSees(tc.app, tc.version, ContentNarrationEbooks); got != tc.want {
			t.Errorf("%s/%s = %t, want %t", tc.app, tc.version, got, tc.want)
		}
	}
	old := NarrationEbookPlayerMinVersion
	defer func() { NarrationEbookPlayerMinVersion = old }()
	NarrationEbookPlayerMinVersion = ""
	if appSees("AudioSilo", "9.0.0", ContentNarrationEbooks) {
		t.Error("an empty minimum: a released player sees narration EPUBs")
	}
}

// TestParseAccepts: known names in any case, order and number of header lines
// make one canonical list; unknown names are ignored; an empty header is a list
// of none, which says something; no header and a list past the bounds say nothing.
func TestParseAccepts(t *testing.T) {
	t.Parallel()
	const both = Accepts("podcasts,narration-ebooks")
	for _, tc := range []struct {
		name  string
		lines []string
		want  Accepts
		ok    bool
	}{
		{"no header", nil, "", false},
		{"empty", []string{""}, "", true},
		{"one", []string{"podcasts"}, "podcasts", true},
		{"both, any order", []string{"narration-ebooks,podcasts"}, both, true},
		{"spaces, case and repeats", []string{" Podcasts ,\tNARRATION-EBOOKS, podcasts"}, both, true},
		{"two lines", []string{"podcasts", "narration-ebooks"}, both, true},
		{"unknown ignored", []string{"videos, podcasts, *"}, "podcasts", true},
		{"only unknown", []string{"videos"}, "", true},
		{"no name in another", []string{"podcasts-v2, podcasts;q=1, all podcasts"}, "", true},
		{"other separators", []string{"podcasts narration-ebooks; podcasts"}, "", true},
		{"the most names", []string{strings.Repeat("x,", maxAcceptsNames-1) + "podcasts"}, "podcasts", true},
		{"too many names", []string{strings.Repeat("x,", maxAcceptsNames) + "podcasts"}, "", false},
		{"too many over two lines", []string{strings.Repeat(",", maxAcceptsNames-1), "podcasts"}, "", false},
		{"too long", []string{"podcasts," + strings.Repeat("x", maxAcceptsBytes)}, "", false},
	} {
		if got, ok := ParseAccepts(tc.lines); got != tc.want || ok != tc.ok {
			t.Errorf("%s: %q, %v; want %q, %v", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

// TestContentGate is the one gate (Credential.Sees) over each token kind, app
// and list. Allowed: a session or API key whose list names the kind, whatever
// its app; our own apps by version with no list. Denied: a list without the
// kind, an app with no list, a cast token whatever it is or lists, and a list on
// any token that isn't an app's sign-in.
func TestContentGate(t *testing.T) {
	t.Parallel()
	const (
		pod, narr = Accepts("podcasts"), Accepts("narration-ebooks")
		both      = pod + "," + narr
	)
	var (
		none    = ClientInfo{}
		other   = ClientInfo{App: "Earmark", Version: "1.0.0", Platform: "ios"}
		watch   = ClientInfo{App: "audiosilo-watch", Version: "2.8.0", Platform: "watchos"}
		old     = ClientInfo{App: "AudioSilo", Version: "2.1.0", Platform: "ios"}
		mid     = ClientInfo{App: "AudioSilo", Version: "2.7.1", Platform: "ios"}
		current = ClientInfo{App: "AudioSilo", Version: "2.8.0", Platform: "ios"}
		console = ClientInfo{App: "AudioSilo Admin", Platform: "web"}
	)
	for _, tc := range []struct {
		name            string
		kind            string
		client          ClientInfo
		accepts         Accepts
		podcasts, narrs bool
	}{
		{"another app, no list", KindSession, other, "", false, false},
		{"another app, podcasts", KindSession, other, pod, true, false},
		{"another app, narration ebooks", KindSession, other, narr, false, true},
		{"another app, both", KindSession, other, both, true, true},
		{"no app named, both", KindSession, none, both, true, true},
		{"no app named, no list", KindSession, none, "", false, false},
		{"an API key, podcasts", KindAPI, none, pod, true, false},
		{"an API key, no list", KindAPI, none, "", false, false},
		{"a watch, no list", KindSession, watch, "", false, false},
		{"an old player, no list", KindSession, old, "", false, false},
		{"an old player, podcasts", KindSession, old, pod, true, false},
		{"a 2.7.1 player, no list", KindSession, mid, "", true, false},
		{"a 2.7.1 player, narration ebooks", KindSession, mid, narr, true, true},
		{"a 2.8.0 player, no list", KindSession, current, "", true, true},
		{"a 2.8.0 player, podcasts", KindSession, current, pod, true, true},
		{"the console", KindSession, console, "", true, true},
		{"a cast token of a 2.8.0 player, both", KindCast, current, both, false, false},
		{"a cast token of another app, both", KindCast, other, both, false, false},
		{"the Bridge, no list", KindBridge, none, "", false, true},
		{"the Bridge, both", KindBridge, none, both, false, true},
		{"an e-reader, no list", KindReader, none, "", false, true},
		{"an e-reader, both", KindReader, other, both, false, true},
		{"a calendar feed, both", KindFeed, none, both, false, false},
		{"no token, both", "", none, both, false, false},
	} {
		c := Credential{Kind: tc.kind, Client: tc.client, Accepts: tc.accepts}
		if got := c.Sees(ContentPodcasts); got != tc.podcasts {
			t.Errorf("%s: podcasts %v, want %v", tc.name, got, tc.podcasts)
		}
		if got := c.Sees(ContentNarrationEbooks); got != tc.narrs {
			t.Errorf("%s: narration ebooks %v, want %v", tc.name, got, tc.narrs)
		}
	}
	// A kind with no player minimum: our released players need to list it too.
	c := Credential{Kind: KindSession, Client: current}
	if c.Sees("later") {
		t.Error("a released player sees a kind it neither lists nor has a minimum for")
	}
	c.Accepts = "later"
	if !c.Sees("later") {
		t.Error("a player that lists a kind doesn't see it")
	}
}

// TestResolveRequestKeepsAccepts: a request that sends a list stores it on the
// token and goes by it; one that sends none (a stream's ?token=, or one naming
// only its app) keeps and goes by the stored one; a newer list replaces it and an
// empty one clears it. An unchanged list writes nothing within a minute, and
// another of the person's tokens never gets it.
func TestResolveRequestKeepsAccepts(t *testing.T) {
	t.Parallel()
	s, ctx, now := newTestServiceWithClock(t)
	*now = now.Truncate(time.Second)
	u, _ := s.CreateUser(ctx, "sam", "", RoleUser)
	phone, _ := s.IssueToken(ctx, u.ID, KindSession, "phone", 0)
	tablet, _ := s.IssueToken(ctx, u.ID, KindSession, "tablet", 0)
	app := ClientInfo{App: "Earmark", Version: "1.0.0", Platform: "ios"}
	list := ptr[Accepts]
	check := func(step, tok string, p Presence, want Accepts) {
		t.Helper()
		_, cred, err := s.ResolveRequest(ctx, tok, p, KindSession)
		if err != nil || cred.Accepts != want {
			t.Fatalf("%s: the request goes by %q (%v), want %q", step, cred.Accepts, err, want)
		}
		var stored Accepts
		if err := s.db.QueryRowContext(ctx, `SELECT client_accepts FROM tokens WHERE token_hash = ?`, hashSecret(tok)).
			Scan(&stored); err != nil || stored != want {
			t.Fatalf("%s: stored %q (%v), want %q", step, stored, err, want)
		}
	}
	gen := s.db.ContentGeneration()
	check("no list yet", phone, Presence{Client: app}, "")
	check("a list", phone, Presence{Client: app, Accepts: list("podcasts")}, "podcasts")
	check("no headers", phone, Presence{}, "podcasts")
	check("the app alone", phone, Presence{Client: app}, "podcasts")
	check("another device", tablet, Presence{Client: app}, "")
	check("a list alone", phone, Presence{Accepts: list("podcasts,narration-ebooks")}, "podcasts,narration-ebooks")
	check("no headers after it", phone, Presence{}, "podcasts,narration-ebooks")

	seen := func() (at string) {
		t.Helper()
		if err := s.db.QueryRowContext(ctx, `SELECT last_seen FROM tokens WHERE token_hash = ?`, hashSecret(phone)).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	before := seen()
	*now = now.Add(30 * time.Second)
	check("the same list again", phone, Presence{Accepts: list("podcasts,narration-ebooks")}, "podcasts,narration-ebooks")
	if seen() != before {
		t.Fatal("an unchanged list wrote the token's row within a minute")
	}
	check("an empty list", phone, Presence{Accepts: list("")}, "")
	check("no headers after the clear", phone, Presence{}, "")
	if s.db.ContentGeneration() != gen {
		t.Fatal("a token's list moved the content generation")
	}

	// The devices list shows what each lists, [] for none.
	check("a list for the devices list", phone, Presence{Client: app, Accepts: list("podcasts")}, "podcasts")
	devices, err := s.ListDevices(ctx, u.ID)
	if err != nil || len(devices) != 2 {
		t.Fatalf("devices = %+v, %v", devices, err)
	}
	for _, d := range devices {
		want := []string{}
		if d.Name == "phone" {
			want = []string{"podcasts"}
		}
		if d.Accepts == nil || !slices.Equal(d.Accepts, want) {
			t.Errorf("%s accepts %#v, want %#v", d.Name, d.Accepts, want)
		}
	}
}

// The web player's two builds that share a browser's token after a server
// upgrade: an old tab, which can't send a list, and a new one, which does.
var (
	oldTab = Presence{Client: ClientInfo{App: "AudioSilo", Version: "2.7.1", Platform: "web"}}
	newTab = Presence{Client: ClientInfo{App: "AudioSilo", Version: "2.8.0", Platform: "web"}, Accepts: ptr(Accepts("podcasts,narration-ebooks"))}
)

// TestAcceptsBelongsToItsClient: a stored list is the app's and version's that
// sent it. Another that lists nothing goes by none, so an old tab never sees a
// narration EPUB by a new tab's list; the same build on another platform, and a
// request naming no app while the token names that build, go by it. A list sent
// with no app named is no named app's. A tab asking twice writes once.
func TestAcceptsBelongsToItsClient(t *testing.T) {
	t.Parallel()
	s, ctx, now := newTestServiceWithClock(t)
	*now = now.Truncate(time.Second)
	u, _ := s.CreateUser(ctx, "sam", "", RoleUser)
	tok, _ := mustSession(t, s, ctx, u.ID, "browser")
	lastSeen := func() (at string) {
		t.Helper()
		if err := s.db.QueryRowContext(ctx, `SELECT last_seen FROM tokens WHERE token_hash = ?`, hashSecret(tok)).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	app := func(version, platform string) Presence {
		return Presence{Client: ClientInfo{App: "Earmark", Version: version, Platform: platform}}
	}
	listed := app("1.0.0", "ios")
	listed.Accepts = newTab.Accepts
	for _, step := range []struct {
		name            string
		p               Presence
		podcasts, narrs bool
		writes          bool
	}{
		{"new tab", newTab, true, true, true},
		{"media after the new tab", Presence{}, true, true, false},
		{"old tab", oldTab, true, false, true},
		{"old tab again", oldTab, true, false, false},
		{"media after the old tab", Presence{}, true, false, false},
		{"new tab again", newTab, true, true, true},
		{"new tab twice", newTab, true, true, false},
		{"media after the new tab again", Presence{}, true, true, false},
		{"another app, no list", app("1.0.0", "ios"), false, false, true},
		{"another app's list", listed, true, true, true},
		{"the same build, no list", app("1.0.0", "ios"), true, true, false},
		{"the same build on another platform", app("1.0.0", "android"), true, true, true},
		{"another app, updated, no list", app("1.1.0", "android"), false, false, true},
		{"media after the update", Presence{}, false, false, false},
		{"the older build again, no list", app("1.0.0", "android"), true, true, true},
		{"a list naming no app", Presence{Accepts: newTab.Accepts}, true, true, true},
		{"media after it", Presence{}, true, true, false},
		{"the app beside it, no list", app("1.0.0", "android"), false, false, false},
	} {
		*now = now.Add(time.Second)
		before := lastSeen()
		_, cred, err := s.ResolveRequest(ctx, tok, step.p, KindSession)
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if p, n := cred.Sees(ContentPodcasts), cred.Sees(ContentNarrationEbooks); p != step.podcasts || n != step.narrs {
			t.Errorf("%s: podcasts %v, narration ebooks %v; want %v, %v", step.name, p, n, step.podcasts, step.narrs)
		}
		if wrote := lastSeen() != before; wrote != step.writes {
			t.Errorf("%s: wrote the token's row %v, want %v", step.name, wrote, step.writes)
		}
	}
}

// TestAcceptsRaceBetweenTabs: the new tab's list stored between the old tab's
// read of the row and its write. The old tab goes by its own build, and its write
// leaves its app with no list, not with the new tab's.
func TestAcceptsRaceBetweenTabs(t *testing.T) {
	t.Parallel()
	s, ctx, now := newTestServiceWithClock(t)
	u, _ := s.CreateUser(ctx, "sam", "", RoleUser)
	tok, _ := mustSession(t, s, ctx, u.ID, "browser")
	resolve := func(p Presence) Credential {
		t.Helper()
		_, cred, err := s.ResolveRequest(ctx, tok, p, KindSession)
		if err != nil {
			t.Fatal(err)
		}
		return cred
	}
	resolve(oldTab)
	*now = now.Add(2 * touchInterval) // the old tab's next request writes, though its app is the stored one
	s.beforeTouch = func() {
		s.beforeTouch = nil
		if !resolve(newTab).Sees(ContentNarrationEbooks) {
			t.Error("the new tab doesn't see narration ebooks")
		}
	}
	if resolve(oldTab).Sees(ContentNarrationEbooks) {
		t.Error("the old tab sees narration ebooks")
	}
	if s.beforeTouch != nil {
		t.Fatal("the old tab's request wrote nothing, so nothing raced")
	}
	if cred := resolve(Presence{}); cred.Client != oldTab.Client || cred.Accepts != "" {
		t.Errorf("stored: %+v lists %q, want the old tab's app with no list", cred.Client, cred.Accepts)
	}
}

// TestAcceptsAfterRollback: a server older than the list ran on the database for
// a while. It stored the app its own web player named and left the list it
// doesn't know, which is still the newer player's: a tab of that older player,
// open past the next upgrade, gets nothing from it.
func TestAcceptsAfterRollback(t *testing.T) {
	t.Parallel()
	s, ctx := newTestService(t)
	u, _ := s.CreateUser(ctx, "sam", "", RoleUser)
	tok, _ := mustSession(t, s, ctx, u.ID, "browser")
	if _, _, err := s.ResolveRequest(ctx, tok, newTab, KindSession); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE tokens SET client_version = ? WHERE token_hash = ?`,
		oldTab.Client.Version, hashSecret(tok)); err != nil {
		t.Fatal(err)
	}
	devices, err := s.ListDevices(ctx, u.ID)
	if err != nil || len(devices) != 1 || len(devices[0].Accepts) != 0 {
		t.Errorf("devices = %+v (%v), want the old tab's app with no list", devices, err)
	}
	for _, p := range []Presence{oldTab, {}} {
		_, cred, err := s.ResolveRequest(ctx, tok, p, KindSession)
		if err != nil {
			t.Fatal(err)
		}
		if cred.Sees(ContentNarrationEbooks) {
			t.Errorf("a request naming %+v sees narration ebooks", p.Client)
		}
	}
}

// TestAcceptsConcurrentTabs: both tabs at once on one token, each request
// decided by its own build whatever the other just stored.
func TestAcceptsConcurrentTabs(t *testing.T) {
	t.Parallel()
	s, ctx := newTestService(t)
	u, _ := s.CreateUser(ctx, "sam", "", RoleUser)
	tok, _ := mustSession(t, s, ctx, u.ID, "browser")
	var wg sync.WaitGroup
	for i := range 8 {
		p, want := oldTab, false
		if i%2 == 0 {
			p, want = newTab, true
		}
		wg.Go(func() {
			for range 25 {
				_, cred, err := s.ResolveRequest(ctx, tok, p, KindSession)
				if err != nil {
					t.Error(err)
					return
				}
				if cred.Sees(ContentNarrationEbooks) != want || !cred.Sees(ContentPodcasts) {
					t.Errorf("%s: narration ebooks %v, want %v (and podcasts)", p.Client.Version, !want, want)
				}
			}
		})
	}
	wg.Wait()
}

// TestCastTokenIgnoresAccepts: a cast token sees no gated content, whatever its
// sender listed and whether or not it is presented with a list itself.
func TestCastTokenIgnoresAccepts(t *testing.T) {
	t.Parallel()
	s, ctx := newTestService(t)
	u, _ := s.CreateUser(ctx, "sam", "", RoleUser)
	sender, senderID := mustSession(t, s, ctx, u.ID, "phone")
	both := Accepts("podcasts,narration-ebooks")
	if _, _, err := s.ResolveRequest(ctx, sender, Presence{Accepts: &both}, KindSession); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO libraries(id, name, root, created_at) VALUES(3,'Books','/books','t')`); err != nil {
		t.Fatal(err)
	}
	cast, _, err := s.IssueCastToken(ctx, u.ID, senderID, 3, "Author/Book")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []Presence{{}, {Accepts: &both}, {}} {
		_, cred, err := s.ResolveCastRequest(ctx, cast, p, 3, "Author/Book", KindCast)
		if err != nil {
			t.Fatal(err)
		}
		if cred.Sees(ContentPodcasts) || cred.Sees(ContentNarrationEbooks) {
			t.Fatalf("a cast token (%+v) sees gated content", cred)
		}
	}
}
