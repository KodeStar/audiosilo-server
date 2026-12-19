package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"log/slog"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/auth"
	"github.com/kodestar/audiosilo-server/internal/bridge"
	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/notify"
	"github.com/kodestar/audiosilo-server/internal/podcast/feed"
)

const privateFeed = "https://feeds.example.com/private?auth=SECRET123"

func podcastEnv(t *testing.T, private bool) (*bridgeEnv, int64, *feed.File) {
	t.Helper()
	return podcastEnvAt(t, private, "Example Show")
}

// podcastEnvAt is podcastEnv with the fixture show in the folder named show,
// its episode paths under it.
func podcastEnvAt(t *testing.T, private bool, show string) (*bridgeEnv, int64, *feed.File) {
	t.Helper()
	b := newBridgeEnv(t)
	ctx := context.Background()
	root := t.TempDir()
	dir := filepath.Join(root, show)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	f, err := feed.ReadFile("../podcast/testdata", "../podcast/testdata/feed-v1.json", "Example Show", nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range f.Episodes {
		f.Episodes[i].Path = show + "/" + path.Base(f.Episodes[i].Path)
	}
	f.Private = private
	if private {
		f.FeedURL = ""
		f.FeedURLSHA256 = feed.FeedURLHash(privateFeed)
		f.Show.Link = ""
	}
	raw := []byte(mustJSON(t, f))
	if err := os.WriteFile(filepath.Join(dir, "feed.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	b.lib, err = b.cat.CreateLibrary(ctx, catalog.Library{Name: "Podcasts", Root: root, Kind: catalog.KindPodcasts})
	if err != nil {
		t.Fatal(err)
	}
	scanFixture(t, b.testEnv, b.lib)
	uid, tok := newUserWithSession(t, b.testEnv, "alice", false)
	b.userTok = tok
	if err := b.cat.GrantWholeLibrary(ctx, uid, b.lib.ID); err != nil {
		t.Fatal(err)
	}
	b.beat(t, bridge.KindPodcastSubscribe, bridge.KindPodcastPoll)
	podcastsModule(t, b, true)
	return b, uid, f
}

// podcastsModule turns the podcasts module on or off as the admin.
func podcastsModule(t *testing.T, b *bridgeEnv, on bool) {
	t.Helper()
	resp, body := b.do(t, "PATCH", "/api/v1/admin/settings", b.adminTok, fmt.Sprintf(`{"modules":{"podcasts":%t}}`, on))
	if resp.StatusCode != 200 {
		t.Fatalf("podcasts module %t: %d %s", on, resp.StatusCode, body)
	}
}

func podcastHeaders() map[string]string {
	return map[string]string{auth.ClientHeader: "AudioSilo/dev (web)"}
}
func podcastRoute(id int64, suffix string) string {
	return fmt.Sprintf("/api/v1/libraries/%d/%s", id, suffix)
}

// GET /libraries lists a podcasts library only while the podcasts module is
// on (server#179): turned off, neither a new client nor an old one (never
// shown one) lists it, an admin's included; turned back on, a new client lists
// it again. A books library is listed either way.
func TestPodcastLibraryHiddenWhileModuleOff(t *testing.T) {
	b, uid, _ := podcastEnv(t, false)
	ctx := context.Background()
	libs, err := b.cat.ListLibraries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	books := libs[slices.IndexFunc(libs, func(l catalog.Library) bool { return l.Kind == catalog.KindBooks })]
	if err := b.cat.GrantWholeLibrary(ctx, uid, books.ID); err != nil {
		t.Fatal(err)
	}
	listed := func(tok, client string) (podcasts, booksListed bool) {
		t.Helper()
		resp, body := b.doHeaders(t, "GET", "/api/v1/libraries", tok, "", map[string]string{auth.ClientHeader: client})
		if resp.StatusCode != 200 {
			t.Fatalf("libraries: %d %s", resp.StatusCode, body)
		}
		var list struct{ Libraries []catalog.Library }
		decodeInto(t, body, &list)
		for _, l := range list.Libraries {
			podcasts = podcasts || l.ID == b.lib.ID
			booksListed = booksListed || l.ID == books.ID
		}
		return podcasts, booksListed
	}
	const newClient, oldClient = "AudioSilo/2.7.0 (web)", "AudioSilo/2.1.0 (web)"
	for name, tok := range map[string]string{"listener": b.userTok, "admin": b.adminTok} {
		if p, bk := listed(tok, newClient); !p || !bk {
			t.Fatalf("%s, module on: podcasts %t books %t, want both", name, p, bk)
		}
	}
	podcastsModule(t, b, false)
	for name, tok := range map[string]string{"listener": b.userTok, "admin": b.adminTok} {
		for _, client := range []string{newClient, oldClient} {
			if p, bk := listed(tok, client); p || !bk {
				t.Errorf("%s (%s), module off: podcasts %t books %t, want books only", name, client, p, bk)
			}
		}
	}
	podcastsModule(t, b, true)
	if p, _ := listed(b.userTok, newClient); !p {
		t.Fatal("module back on: the podcasts library is still hidden")
	}
	if p, _ := listed(b.userTok, oldClient); p {
		t.Fatal("an old client lists a podcasts library")
	}
}

func TestPodcastClientGateMatrix(t *testing.T) {
	b, uid, f := podcastEnv(t, false)
	ctx := context.Background()
	episode := f.Episodes[0].Path
	for _, id := range []int64{uid, b.adminID} {
		if _, err := b.cat.SaveProgress(ctx, id, catalog.Progress{Ref: catalog.Ref{LibraryID: b.lib.ID, Path: episode}, Position: 30, Duration: 1720}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, header, kind string
		admin, allowed     bool
		accepts            *string // the X-AudioSilo-Accepts header, nil for none
	}{
		{"dev", "AudioSilo/dev (web)", auth.KindSession, false, true, nil},
		{"console", "AudioSilo Admin (web)", auth.KindSession, true, true, nil},
		{"released", "AudioSilo/2.2.0 (ios)", auth.KindSession, false, true, nil},
		{"released admin", "AudioSilo/2.2.0 (web)", auth.KindSession, true, true, nil},
		{"newer", "AudioSilo/2.3.0 (android)", auth.KindSession, false, true, nil},
		{"just below", "AudioSilo/2.1.9 (ios)", auth.KindSession, false, false, nil},
		{"old", "AudioSilo/2.1.0 (web)", auth.KindSession, false, false, nil},
		{"old admin", "AudioSilo/2.1.0 (web)", auth.KindSession, true, false, nil},
		{"missing", "", auth.KindSession, false, false, nil},
		{"api key", "", auth.KindAPI, false, false, nil},
		{"manager", "AudioSilo Manager/dev (desktop)", auth.KindSession, true, false, nil},
		// A client's own list (server#736), whatever app sends it.
		{"another app", "Earmark/1.0.0 (ios)", auth.KindSession, false, false, nil},
		{"another app, podcasts", "Earmark/1.0.0 (ios)", auth.KindSession, false, true, new("podcasts")},
		{"another app, both kinds", "Earmark/1.0.0 (ios)", auth.KindSession, false, true, new("narration-ebooks, Podcasts")},
		{"another app, the other kind", "Earmark/1.0.0 (ios)", auth.KindSession, false, false, new("narration-ebooks")},
		{"another app, unknown kinds", "Earmark/1.0.0 (ios)", auth.KindSession, true, false, new("podcasts-v2, *")},
		{"another app, an endless list", "Earmark/1.0.0 (ios)", auth.KindSession, false, false, new("podcasts" + strings.Repeat(",x", 100))},
		{"another app, an empty list", "Earmark/1.0.0 (ios)", auth.KindSession, false, false, new("")},
		{"a list alone", "", auth.KindSession, false, true, new("podcasts")},
		{"api key, podcasts", "", auth.KindAPI, false, true, new("podcasts")},
		{"an old player, podcasts", "AudioSilo/2.1.0 (web)", auth.KindSession, false, true, new("podcasts")},
		{"a current player, an empty list", "AudioSilo/2.8.0 (web)", auth.KindSession, false, true, new("")},
		{"a watch", "audiosilo-watch/2.8.0 (watchos)", auth.KindSession, false, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := uid
			if tc.admin {
				id = b.adminID
			}
			tok, err := b.auth.IssueToken(ctx, id, tc.kind, tc.name, 0)
			if err != nil {
				t.Fatal(err)
			}
			headers := map[string]string{}
			if tc.header != "" {
				headers[auth.ClientHeader] = tc.header
			}
			if tc.accepts != nil {
				headers[auth.AcceptsHeader] = *tc.accepts
			}
			resp, body := b.doHeaders(t, "GET", "/api/v1/libraries", tok, "", headers)
			if resp.StatusCode != 200 {
				t.Fatal(body)
			}
			var list struct{ Libraries []catalog.Library }
			decodeInto(t, body, &list)
			visible := false
			for _, l := range list.Libraries {
				if l.ID == b.lib.ID {
					visible = true
					if l.Kind != "podcasts" {
						t.Fatal(body)
					}
				}
			}
			if visible != tc.allowed {
				t.Fatalf("libraries %s", body)
			}
			for _, route := range []string{"fs", "books", "item?path=" + url.QueryEscape(episode), "stream?path=" + url.QueryEscape(episode), "progress?path=" + url.QueryEscape(episode)} {
				resp, body = b.doHeaders(t, "GET", podcastRoute(b.lib.ID, route), tok, "", headers)
				if tc.allowed {
					want := 200
					if strings.HasPrefix(route, "stream") {
						want = 503
						if !strings.Contains(body, "podcast_fetch_unavailable") {
							t.Fatal(body)
						}
					}
					if resp.StatusCode != want {
						t.Fatalf("%s %d %s", route, resp.StatusCode, body)
					}
				} else if resp.StatusCode != 403 {
					t.Fatalf("cached %s %d %s", route, resp.StatusCode, body)
				}
			}
			_, body = b.doHeaders(t, "GET", "/api/v1/me/progress", tok, "", headers)
			if strings.Contains(body, episode) != tc.allowed {
				t.Fatalf("me/progress %s", body)
			}
			// Headerless media inherits this token's stored app and list.
			resp, body = b.do(t, "GET", podcastRoute(b.lib.ID, "stream?path="+url.QueryEscape(episode)+"&token="+url.QueryEscape(tok)), "", "")
			want := 403
			if tc.allowed {
				want = 503
			}
			if resp.StatusCode != want || tc.allowed && !strings.Contains(body, "podcast_fetch_unavailable") {
				t.Fatalf("media inherited %d %s", resp.StatusCode, body)
			}
		})
	}
}

func TestPodcastPrivateShowScopes(t *testing.T) {
	b, uid, f := podcastEnv(t, true)
	ctx := context.Background()
	headers := podcastHeaders()
	episode := f.Episodes[1].Path
	f.Episodes[1].Fetch.Bytes = 5
	raw := []byte(mustJSON(t, f))
	if err := os.WriteFile(filepath.Join(b.lib.Root, "Example Show", "feed.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.lib.Root, filepath.FromSlash(episode)), []byte("audio"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.api.scanner.IndexPodcastPath(ctx, *b.lib, "Example Show"); err != nil {
		t.Fatal(err)
	}
	for _, tok := range []string{b.userTok, b.adminTok} {
		for _, route := range []string{"item?path=" + url.QueryEscape(episode), "stream?path=" + url.QueryEscape(episode)} {
			resp, body := b.doHeaders(t, "GET", podcastRoute(b.lib.ID, route), tok, "", headers)
			if resp.StatusCode != 403 {
				t.Fatalf("non-follower %s %d %s", route, resp.StatusCode, body)
			}
		}
	}
	body := fmt.Sprintf(`{"library_id":%d,"feed_url":%q}`, b.lib.ID, privateFeed)
	resp, out := b.doHeaders(t, "POST", "/api/v1/podcasts/follow", b.userTok, body, headers)
	if resp.StatusCode != 200 || strings.Contains(out, "SECRET123") || !strings.Contains(out, `"feed_url":null`) {
		t.Fatalf("proof %d %s", resp.StatusCode, out)
	}
	for _, route := range []string{"fs", "fs?path=Example+Show", "books", "item?path=" + url.QueryEscape(episode), "stream?path=" + url.QueryEscape(episode), "podcasts", "podcasts/episodes?show=Example+Show"} {
		resp, out = b.doHeaders(t, "GET", podcastRoute(b.lib.ID, route), b.userTok, "", headers)
		if resp.StatusCode != 200 {
			t.Fatalf("follower %s %d %s", route, resp.StatusCode, out)
		}
	}
	// Reciprocal household listening still hides a private show from an admin
	// using the player until that admin follows it.
	for _, id := range []int64{uid, b.adminID} {
		if err := b.cat.SetHouseholdSharing(ctx, id, true); err != nil {
			t.Fatal(err)
		}
	}
	// The listening is real: a session on the episode, recorded after sharing
	// went on (SaveProgress alone records none, server#231), so the show is
	// absent for the private-show rule, not for want of listening.
	for _, pos := range []float64{10, 20} {
		if _, err := b.cat.SaveProgress(ctx, uid, catalog.Progress{Ref: catalog.Ref{LibraryID: b.lib.ID, Path: episode}, Position: pos, Duration: 1512}); err != nil {
			t.Fatal(err)
		}
		if err := b.cat.RecordHeartbeat(ctx, catalog.Heartbeat{UserID: uid, Ref: catalog.Ref{LibraryID: b.lib.ID, Path: episode},
			Position: pos, Duration: 1512, At: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	resp, out = b.doHeaders(t, "GET", "/api/v1/household/listening", b.adminTok, "", headers)
	if resp.StatusCode != 200 || strings.Contains(out, "Example Show") {
		t.Fatalf("private household %d %s", resp.StatusCode, out)
	}
	// Allowed: once the admin follows the show, the same listening shows.
	var showID string
	if err := b.db.QueryRowContext(ctx, `SELECT show_id FROM podcast_shows WHERE library_id=? AND show_path='Example Show'`, b.lib.ID).Scan(&showID); err != nil {
		t.Fatal(err)
	}
	if err := b.cat.FollowPodcast(ctx, b.adminID, b.lib.ID, "Example Show", showID); err != nil {
		t.Fatal(err)
	}
	resp, out = b.doHeaders(t, "GET", "/api/v1/household/listening", b.adminTok, "", headers)
	if resp.StatusCode != 200 || !strings.Contains(out, "Example Show") {
		t.Fatalf("followed household %d %s", resp.StatusCode, out)
	}
	if err := b.cat.UnfollowPodcast(ctx, b.adminID, b.lib.ID, "Example Show", nil); err != nil {
		t.Fatal(err)
	}

	// A grant inside a private show is discarded until this caller follows it.
	other, otherTok := newUserWithSession(t, b.testEnv, "other", false)
	share, err := b.cat.CreateShare(ctx, catalog.Share{Name: "Episode"})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.cat.AddSharePath(ctx, share.ID, catalog.PathRule{LibraryID: b.lib.ID, Path: episode}); err != nil {
		t.Fatal(err)
	}
	if err := b.cat.GrantShare(ctx, other, share.ID); err != nil {
		t.Fatal(err)
	}
	resp, out = b.doHeaders(t, "GET", podcastRoute(b.lib.ID, "item?path="+url.QueryEscape(episode)), otherTok, "", headers)
	if resp.StatusCode != 403 {
		t.Fatalf("private nested grant %d %s", resp.StatusCode, out)
	}
	_, out = b.doHeaders(t, "GET", "/api/v1/search?q=Episode", b.userTok, "", headers)
	if strings.Contains(out, "Example Show") {
		t.Fatal(out)
	}
	resp, out = b.doHeaders(t, "DELETE", fmt.Sprintf("/api/v1/podcasts/follow?library_id=%d&path=Example+Show", b.lib.ID), b.userTok, "", headers)
	if resp.StatusCode != 204 {
		t.Fatalf("unfollow %d %s", resp.StatusCode, out)
	}
	s, err := b.cat.CallerScope(ctx, catalog.Caller{ID: uid, Podcasts: true}, b.lib.ID)
	if err != nil || s.AllowAll || len(s.Paths) != 0 {
		t.Fatalf("unfollow scope %+v %v", s, err)
	}
}
func TestPodcastURLSecrecyAndRestart(t *testing.T) {
	b, _, _ := podcastEnv(t, false)
	headers := podcastHeaders()
	var logs bytes.Buffer
	b.api.log = slog.New(slog.NewTextHandler(&logs, nil))
	follow := func(secret string) bridge.Job {
		t.Helper()
		resp, out := b.doHeaders(t, "POST", "/api/v1/podcasts/follow", b.userTok, fmt.Sprintf(`{"library_id":%d,"feed_url":%q}`, b.lib.ID, secret), headers)
		if resp.StatusCode != 202 || strings.Contains(out, "SECRET123") {
			t.Fatalf("follow %d %s", resp.StatusCode, out)
		}
		var response struct{ Request struct{ ID int64 } }
		decodeInto(t, out, &response)
		j, err := b.api.bridge.Job(context.Background(), response.Request.ID)
		if err != nil {
			t.Fatal(err)
		}
		return *j
	}
	j := follow(privateFeed)
	for _, route := range []string{fmt.Sprintf("/api/v1/admin/bridge/jobs/%d", j.ID), "/api/v1/admin/bridge/jobs", "/api/v1/me/podcasts"} {
		_, out := b.doHeaders(t, "GET", route, b.adminTok, "", headers)
		if strings.Contains(out, "SECRET123") {
			t.Fatal(out)
		}
	}
	var stored string
	if err := b.db.QueryRowContext(context.Background(), `SELECT params FROM bridge_jobs WHERE id=?`, j.ID).Scan(&stored); err != nil || strings.Contains(stored, "SECRET123") {
		t.Fatalf("stored %s %v", stored, err)
	}
	resp, out := b.do(t, "GET", "/api/v1/bridge/jobs/next?kind=podcast.subscribe", b.bridgeTok, "")
	if resp.StatusCode != 200 || !strings.Contains(out, "SECRET123") {
		t.Fatalf("claim credential %d %s", resp.StatusCode, out)
	}
	var claim bridge.Job
	decodeInto(t, out, &claim)
	payload := fmt.Sprintf(`{"attempt":%d,"state":"failed","error":%q,"result":{"code":"http_401","message":%q},"progress":{"message":%q}}`, claim.Attempts, "failed "+privateFeed, "failed "+privateFeed, "fetching "+privateFeed)
	resp, out = b.do(t, "PATCH", fmt.Sprintf("/api/v1/bridge/jobs/%d", j.ID), b.bridgeTok, payload)
	if resp.StatusCode != 200 || strings.Contains(out, "SECRET123") {
		t.Fatalf("patch %d %s", resp.StatusCode, out)
	}
	for _, route := range []string{fmt.Sprintf("/api/v1/admin/bridge/jobs/%d", j.ID), "/api/v1/admin/bridge/jobs", "/api/v1/me/podcasts"} {
		_, out = b.doHeaders(t, "GET", route, b.userTok, "", headers)
		if strings.Contains(out, "SECRET123") {
			t.Fatal(out)
		}
	}
	if err := b.db.QueryRowContext(context.Background(), `SELECT params||progress||result||error FROM bridge_jobs WHERE id=?`, j.ID).Scan(&stored); err != nil || strings.Contains(stored, "SECRET123") {
		t.Fatalf("stored error %s %v", stored, err)
	}
	j = follow(privateFeed + "&retry=1")
	b.api.SetBridge(bridge.New(b.db, time.Now))
	got, err := b.api.bridge.Job(context.Background(), j.ID)
	if err != nil || got.State != "failed" || !strings.Contains(string(got.Result), "request_expired") {
		t.Fatalf("restart %+v %v", got, err)
	}
	if strings.Contains(logs.String(), "SECRET123") {
		t.Fatal(logs.String())
	}
}
func TestPodcastFollowErrorsAndCoreReads(t *testing.T) {
	b, uid, _ := podcastEnv(t, false)
	h := podcastHeaders()
	post := func(body string, status int, code string) {
		t.Helper()
		resp, out := b.doHeaders(t, "POST", "/api/v1/podcasts/follow", b.userTok, body, h)
		if resp.StatusCode != status || code != "" && !strings.Contains(out, `"code":"`+code+`"`) {
			t.Fatalf("follow %s %d %s", body, resp.StatusCode, out)
		}
	}
	for _, body := range []string{`{}`, fmt.Sprintf(`{"library_id":%d,"path":"Example Show","feed_url":"https://x/"}`, b.lib.ID), fmt.Sprintf(`{"library_id":%d,"feed_url":"https://x/","unknown":true}`, b.lib.ID)} {
		post(body, 400, "invalid_request")
	}
	post(fmt.Sprintf(`{"library_id":%d,"feed_url":"ftp://x/y"}`, b.lib.ID), 400, "invalid_feed_url")
	// A host past 253 characters (feed.MaxHostLen, what the queue's params
	// take) is invalid too, never a 500.
	post(fmt.Sprintf(`{"library_id":%d,"feed_url":"https://%s.example/feed.xml"}`, b.lib.ID, strings.Repeat("a", 250)), 400, "invalid_feed_url")
	post(fmt.Sprintf(`{"library_id":%d,"path":"Missing"}`, b.lib.ID), 404, "show_not_found")
	post(fmt.Sprintf(`{"library_id":%d,"path":"Example Show"}`, b.lib.ID), 200, "")
	post(fmt.Sprintf(`{"library_id":%d,"feed_url":"https://feeds.example.com/show.xml"}`, b.lib.ID), 200, "")
	resp, out := b.doHeaders(t, "POST", "/api/v1/podcasts/check", b.userTok, fmt.Sprintf(`{"library_id":%d,"path":"Example Show"}`, b.lib.ID), h)
	if resp.StatusCode != 202 {
		t.Fatalf("check %d %s", resp.StatusCode, out)
	}
	// A Check now is no scheduled poll: its failures never count toward the
	// failing-feed notice (server#403).
	var params string
	if err := b.db.QueryRowContext(context.Background(), `SELECT params FROM bridge_jobs WHERE kind='podcast.poll' AND rel_path='Example Show'`).Scan(&params); err != nil || strings.Contains(params, "scheduled") {
		t.Fatalf("Check now params %s %v", params, err)
	}
	if err := b.cat.UnfollowPodcast(context.Background(), uid, b.lib.ID, "Example Show", nil); err != nil {
		t.Fatal(err)
	}
	// Turning the module off still permits indexed reads.
	podcastsModule(t, b, false)
	post(fmt.Sprintf(`{"library_id":%d,"path":"Example Show"}`, b.lib.ID), 404, "module_off")
	resp, out = b.doHeaders(t, "GET", podcastRoute(b.lib.ID, "podcasts"), b.userTok, "", h)
	if resp.StatusCode != 200 {
		t.Fatalf("core read %d %s", resp.StatusCode, out)
	}
	for _, kind := range []string{bridge.KindPodcastSubscribe, bridge.KindPodcastPoll} {
		resp, out = b.do(t, "POST", "/api/v1/admin/bridge/jobs", b.adminTok, fmt.Sprintf(`{"kind":%q,"library_id":%d}`, kind, b.lib.ID))
		if resp.StatusCode != 400 {
			t.Fatalf("internal kind %d %s", resp.StatusCode, out)
		}
	}
}

func TestPodcastActionDeniedMatrix(t *testing.T) {
	b, uid, _ := podcastEnv(t, false)
	h := podcastHeaders()
	ctx := context.Background()
	request := fmt.Sprintf(`{"library_id":%d,"feed_url":"https://example.org/new"}`, b.lib.ID)
	check := func(tok, body string, status int, code string) {
		t.Helper()
		resp, out := b.doHeaders(t, "POST", "/api/v1/podcasts/follow", tok, body, h)
		if resp.StatusCode != status || !strings.Contains(out, `"code":"`+code+`"`) {
			t.Fatalf("%s %d %s", code, resp.StatusCode, out)
		}
	}
	_, demoTok := newUserWithSession(t, b.testEnv, "demo-pod", true)
	kid, kidTok := newUserWithSession(t, b.testEnv, "kid-pod", false)
	if _, err := b.db.ExecContext(ctx, `UPDATE users SET managed_by=?,member_kind='kid',member_access='all' WHERE id=?`, b.adminID, kid); err != nil {
		t.Fatal(err)
	}
	check(demoTok, request, 403, "demo_account")
	check(kidTok, request, 403, "kid_account")
	_, outsider := newUserWithSession(t, b.testEnv, "outside-pod", false)
	check(outsider, request, 403, "no_library_access")
	// A subtree grant allows following a visible show by path, but not URLs.
	other, partial := newUserWithSession(t, b.testEnv, "partial-pod", false)
	share, err := b.cat.CreateShare(ctx, catalog.Share{Name: "One show"})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.cat.AddSharePath(ctx, share.ID, catalog.PathRule{LibraryID: b.lib.ID, Path: "Example Show"}); err != nil {
		t.Fatal(err)
	}
	if err := b.cat.GrantShare(ctx, other, share.ID); err != nil {
		t.Fatal(err)
	}
	check(partial, request, 403, "no_library_access")
	books, err := b.cat.CreateLibrary(ctx, catalog.Library{Name: "Other Books", Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.cat.GrantWholeLibrary(ctx, uid, books.ID); err != nil {
		t.Fatal(err)
	}
	check(b.userTok, fmt.Sprintf(`{"library_id":%d,"feed_url":"https://example.org/"}`, books.ID), 409, "not_podcast_library")
	b.beat(t, bridge.KindVerify)
	check(b.userTok, request, 409, "bridge_unavailable")
	b.beat(t, bridge.KindPodcastSubscribe, bridge.KindPodcastPoll)
	// An online Bridge that cannot write gives the separate actionable code.
	if _, out := b.do(t, "PUT", "/api/v1/bridge/status", b.bridgeTok, fmt.Sprintf(`{"version":"0.9.0","kinds":["podcast.subscribe","podcast.poll"],"libraries":[{"library_id":%d,"mount_path":"/pods","mapped":true,"writable":false}]}`, b.lib.ID)); out == "" {
		t.Fatal("no heartbeat answer")
	}
	check(b.userTok, request, 409, "library_not_writable")
	b.beat(t, bridge.KindPodcastSubscribe, bridge.KindPodcastPoll)
	for i := range 5 {
		resp, out := b.doHeaders(t, "POST", "/api/v1/podcasts/follow", b.userTok, fmt.Sprintf(`{"library_id":%d,"feed_url":"https://example.org/new%d"}`, b.lib.ID, i), h)
		if resp.StatusCode != 202 {
			t.Fatalf("queue %d %s", resp.StatusCode, out)
		}
	}
	check(b.userTok, request, 429, "too_many_requests")
	// Every 429 says when to try again.
	if resp, _ := b.doHeaders(t, "POST", "/api/v1/podcasts/follow", b.userTok, request, h); resp.Header.Get("Retry-After") != "30" {
		t.Fatalf("follow cap Retry-After = %q, want 30", resp.Header.Get("Retry-After"))
	}
}
func TestPodcastCapabilityMarkerAndRescan(t *testing.T) {
	b, _, f := podcastEnv(t, false)
	h := podcastHeaders()
	caps := serverCapabilities(t, b.testEnv)
	if !caps["podcasts"] {
		t.Fatal("podcasts flag false")
	}
	podcastsModule(t, b, false)
	caps = serverCapabilities(t, b.testEnv)
	if enabled, present := caps["podcasts"]; !present || enabled {
		t.Fatalf("off capability %+v", caps)
	}
	var art bytes.Buffer
	if err := png.Encode(&art, image.NewRGBA(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.lib.Root, "Example Show", "cover.png"), art.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.api.scanner.IndexPodcastPath(context.Background(), *b.lib, "Example Show"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"Example Show", f.Episodes[0].Path} {
		for _, size := range []string{"", "&size=160"} {
			resp, out := b.doHeaders(t, "GET", podcastRoute(b.lib.ID, "cover?path="+url.QueryEscape(path)+size), b.userTok, "", h)
			if resp.StatusCode != 200 {
				t.Fatalf("podcast cover %d %s", resp.StatusCode, out)
			}
		}
	}

	dir := filepath.Join(b.lib.Root, ".audiosilo")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "library.json"), []byte(fmt.Sprintf(`{"version":1,"library_id":%d,"nonce":"0123456789abcdef0123456789abcdef"}`, b.lib.ID)), 0600); err != nil {
		t.Fatal(err)
	}
	marker := fmt.Sprintf("/api/v1/bridge/libraries/%d/marker", b.lib.ID)
	resp, out := b.do(t, "GET", marker, b.bridgeTok, "")
	if resp.StatusCode != 200 || !strings.Contains(out, "0123456789abcdef") {
		t.Fatalf("marker %d %s", resp.StatusCode, out)
	}
	resp, _ = b.do(t, "GET", marker, b.userTok, "")
	if resp.StatusCode != 401 {
		t.Fatalf("marker auth %d", resp.StatusCode)
	}
	if err := os.WriteFile(filepath.Join(dir, "library.json"), []byte(`{"version":1,"library_id":999,"nonce":"0123456789abcdef0123456789abcdef"}`), 0600); err != nil {
		t.Fatal(err)
	}
	resp, out = b.do(t, "GET", marker, b.bridgeTok, "")
	if resp.StatusCode != 404 || !strings.Contains(out, "no_marker") {
		t.Fatalf("marker denied %d %s", resp.StatusCode, out)
	}
	for _, path := range []string{"Example Show", f.Episodes[0].Path} {
		resp, out = b.do(t, "POST", "/api/v1/bridge/rescan", b.bridgeTok, fmt.Sprintf(`{"library_id":%d,"path":%q}`, b.lib.ID, path))
		if resp.StatusCode != 200 || !strings.Contains(out, `"episodes":3`) {
			t.Fatalf("rescan %d %s", resp.StatusCode, out)
		}
	}
	for _, extra := range []string{`,"mode":"attachments"`, `,"from":"Other"`, `,"from":""`} {
		resp, out = b.do(t, "POST", "/api/v1/bridge/rescan", b.bridgeTok, fmt.Sprintf(`{"library_id":%d,"path":"Example Show"%s}`, b.lib.ID, extra))
		if resp.StatusCode != 400 {
			t.Fatalf("rescan denied %d %s", resp.StatusCode, out)
		}
	}
	resp, out = b.do(t, "GET", fmt.Sprintf("/api/v1/bridge/libraries/%d/book", b.lib.ID), b.bridgeTok, "")
	if resp.StatusCode != 404 || !strings.Contains(out, "no_book") {
		t.Fatalf("sample gate %d %s", resp.StatusCode, out)
	}
	resp, out = b.doHeaders(t, "GET", podcastRoute(b.lib.ID, "chapters?path="+url.QueryEscape(f.Episodes[0].Path)), b.userTok, "", h)
	if resp.StatusCode != 200 || !strings.Contains(out, `"chapters":[]`) {
		t.Fatalf("chapters %d %s", resp.StatusCode, out)
	}
}

func TestPodcastCheckRequiresFollowAndThrottles(t *testing.T) {
	b, uid, f := podcastEnv(t, false)
	h := podcastHeaders()
	body := fmt.Sprintf(`{"library_id":%d,"path":"Example Show"}`, b.lib.ID)
	resp, out := b.doHeaders(t, "POST", "/api/v1/podcasts/check", b.userTok, body, h)
	if resp.StatusCode != 404 || !strings.Contains(out, "show_not_found") {
		t.Fatalf("not following %d %s", resp.StatusCode, out)
	}
	if err := b.cat.FollowPodcast(context.Background(), uid, b.lib.ID, "Example Show", f.ShowID); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.ExecContext(context.Background(), `INSERT INTO podcast_feed_state(library_id,show_path,show_id,last_checked_at) VALUES(?,'Example Show','a1b2c3d4e5f60718',?)`, b.lib.ID, time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	resp, out = b.doHeaders(t, "POST", "/api/v1/podcasts/check", b.userTok, body, h)
	if resp.StatusCode != 429 || !strings.Contains(out, "checked_recently") {
		t.Fatalf("recent %d %s", resp.StatusCode, out)
	}
	// Retry-After: what is left of the minute, in whole seconds.
	if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err != nil || secs < 1 || secs > 60 {
		t.Fatalf("checked_recently Retry-After = %q, want 1-60", resp.Header.Get("Retry-After"))
	}
}

// A Check now while the show's poll is asked to stop does not join it (it ends
// without checking): the poll ends cancelled and a new one is queued.
func TestPodcastCheckOverAStoppingPoll(t *testing.T) {
	b, uid, f := podcastEnv(t, false)
	ctx := context.Background()
	if err := b.cat.FollowPodcast(ctx, uid, b.lib.ID, "Example Show", f.ShowID); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"library_id":%d,"path":"Example Show"}`, b.lib.ID)
	check := func() int64 {
		t.Helper()
		resp, out := b.doHeaders(t, "POST", "/api/v1/podcasts/check", b.userTok, body, podcastHeaders())
		if resp.StatusCode != 202 {
			t.Fatalf("check = %d %s", resp.StatusCode, out)
		}
		var got struct {
			Request struct {
				ID int64 `json:"id"`
			} `json:"request"`
		}
		decodeInto(t, out, &got)
		return got.Request.ID
	}
	first := check()
	held := b.claim(t, bridge.KindPodcastPoll)
	if held.ID != first {
		t.Fatalf("claimed %d, want the queued poll %d", held.ID, first)
	}
	if again := check(); again != first {
		t.Fatalf("a check over a running poll = %d, want it joined (%d)", again, first)
	}
	if _, err := b.api.bridge.Cancel(ctx, first); err != nil {
		t.Fatal(err)
	}
	next := check()
	if next == first {
		t.Fatalf("a check over a stopping poll joined it (%d)", first)
	}
	if old, err := b.api.bridge.Job(ctx, first); err != nil || old.State != bridge.StateCancelled {
		t.Fatalf("the stopping poll = %+v, %v; want it ended cancelled", old, err)
	}
	if open, err := b.api.bridge.OpenJob(ctx, bridge.KindPodcastPoll, b.lib.ID, "Example Show"); err != nil || open == nil || open.ID != next || open.CancelRequested {
		t.Fatalf("open poll = %+v, %v; want the new one %d", open, err, next)
	}
}

// TestPodcastCheckDuringResubscribe: a Check now whose show is given a new
// identity (a re-subscribe) between the handler's reads and the queue's check is
// asked for again with the identity the show has now, and queued (server#219).
// It is 409 identity_changed only when that identity is replaced too, and the
// second look is a whole one: a caller who doesn't follow the new identity has
// no show to check.
func TestPodcastCheckDuringResubscribe(t *testing.T) {
	for _, tc := range []struct {
		name     string
		replaces int  // how many of the state reads the identity is replaced after
		follows  bool // the follow moves to each new identity
		status   int
		code     string
	}{
		{"replaced once", 1, true, 202, ""},
		{"replaced again", 2, true, 409, "identity_changed"},
		{"new identity not followed", 1, false, 404, "show_not_found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, uid, f := podcastEnv(t, false)
			ctx := context.Background()
			if err := b.cat.FollowPodcast(ctx, uid, b.lib.ID, "Example Show", f.ShowID); err != nil {
				t.Fatal(err)
			}
			reads := 0
			b.api.podcastState = func(ctx context.Context, lib int64, show string) (catalog.PodcastFeedState, error) {
				st, err := b.cat.PodcastState(ctx, lib, show)
				if reads++; err != nil || reads > tc.replaces {
					return st, err
				}
				next := fmt.Sprintf("%016x", reads)
				if _, err := b.db.ExecContext(ctx, `UPDATE podcast_shows SET show_id=? WHERE library_id=? AND show_path=?`, next, lib, show); err != nil {
					return st, err
				}
				if tc.follows {
					err = b.cat.FollowPodcast(ctx, uid, lib, show, next)
				}
				return st, err
			}
			body := fmt.Sprintf(`{"library_id":%d,"path":"Example Show"}`, b.lib.ID)
			resp, out := b.doHeaders(t, "POST", "/api/v1/podcasts/check", b.userTok, body, podcastHeaders())
			if resp.StatusCode != tc.status || tc.code != "" && !strings.Contains(out, `"code":"`+tc.code+`"`) {
				t.Fatalf("check = %d %s, want %d %s", resp.StatusCode, out, tc.status, tc.code)
			}
			job, err := b.api.bridge.OpenJob(ctx, bridge.KindPodcastPoll, b.lib.ID, "Example Show")
			if err != nil {
				t.Fatal(err)
			}
			if tc.status != 202 {
				if job != nil {
					t.Fatalf("a refused check queued a poll: %+v", job)
				}
				return
			}
			var p bridge.PollParams
			if job == nil || json.Unmarshal(job.Params, &p) != nil || p.ShowID != fmt.Sprintf("%016x", 1) {
				t.Fatalf("queued poll = %+v, want one naming the show's new identity", job)
			}
		})
	}
}

func TestPodcastStatsAndCastGate(t *testing.T) {
	b, uid, f := podcastEnv(t, false)
	h := podcastHeaders()
	ctx := context.Background()
	resp, out := b.do(t, "GET", "/api/v1/admin/stats", b.adminTok, "")
	if resp.StatusCode != 200 {
		t.Fatal(out)
	}
	var stats struct {
		TotalBooks     int `json:"total_books"`
		TotalLibraries int `json:"total_libraries"`
	}
	decodeInto(t, out, &stats)
	if stats.TotalBooks != 2 || stats.TotalLibraries != 2 {
		t.Fatalf("stats %s", out)
	}
	resp, out = b.doHeaders(t, "POST", "/api/v1/cast/token", b.userTok, fmt.Sprintf(`{"library_id":%d,"path":%q}`, b.lib.ID, f.Episodes[0].Path), h)
	if resp.StatusCode != 403 || !strings.Contains(out, `"code":"not_a_book"`) {
		t.Fatalf("cast mint %d %s", resp.StatusCode, out)
	}
	_, cred, err := b.auth.ResolveRequest(ctx, b.userTok, auth.Presence{}, auth.KindSession)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := b.auth.IssueCastToken(ctx, uid, cred.ID, b.lib.ID, f.Episodes[0].Path)
	if err != nil {
		t.Fatal(err)
	}
	resp, out = b.doHeaders(t, "GET", podcastRoute(b.lib.ID, "stream?path="+url.QueryEscape(f.Episodes[0].Path)+"&token="+url.QueryEscape(token)), "", "", h)
	if resp.StatusCode != 403 {
		t.Fatalf("cast media gate %d %s", resp.StatusCode, out)
	}
}

// A path that names no show is a missing directory or cover, not a server error.
func TestPodcastMissingShowIsNotFound(t *testing.T) {
	b, _, f := podcastEnv(t, false)
	h := podcastHeaders()
	for _, route := range []string{"fs?path=Missing", "fs?path=" + url.QueryEscape(f.Episodes[0].Path), "cover?path=Missing", "cover?path=Missing&size=160"} {
		resp, out := b.doHeaders(t, "GET", podcastRoute(b.lib.ID, route), b.userTok, "", h)
		if resp.StatusCode != 404 {
			t.Fatalf("%s %d %s", route, resp.StatusCode, out)
		}
	}
}

// Restoring a private show's lost secret keeps its URL out of bridge_jobs even
// when the request leaves out "private" and the URL looks public.
func TestPodcastRestoreKeepsPrivateURLOutOfJobs(t *testing.T) {
	b, _, f := podcastEnv(t, true)
	ctx := context.Background()
	plain := "https://feeds.example.com/members/show.xml"
	if feed.IsPrivateFeedURL(plain) {
		t.Fatal("the fixture URL must look public")
	}
	f.FeedURLSHA256 = feed.FeedURLHash(plain)
	raw := []byte(mustJSON(t, f))
	if err := os.WriteFile(filepath.Join(b.lib.Root, "Example Show", "feed.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.api.scanner.IndexPodcastPath(ctx, *b.lib, "Example Show"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.ExecContext(ctx, `INSERT INTO podcast_feed_state(library_id,show_path,show_id,error_code,error,secret_missing) VALUES(?,'Example Show','a1b2c3d4e5f60718','feed_secret_missing','lost',1)`, b.lib.ID); err != nil {
		t.Fatal(err)
	}
	resp, out := b.doHeaders(t, "POST", "/api/v1/podcasts/follow", b.userTok, fmt.Sprintf(`{"library_id":%d,"feed_url":%q}`, b.lib.ID, plain), podcastHeaders())
	if resp.StatusCode != 202 || strings.Contains(out, "members") {
		t.Fatalf("restore %d %s", resp.StatusCode, out)
	}
	var stored string
	if err := b.db.QueryRowContext(ctx, `SELECT params FROM bridge_jobs WHERE kind='podcast.subscribe'`).Scan(&stored); err != nil || strings.Contains(stored, "members") || !strings.Contains(stored, `"private":true`) {
		t.Fatalf("stored %s %v", stored, err)
	}
	resp, out = b.do(t, "GET", "/api/v1/bridge/jobs/next?kind=podcast.subscribe", b.bridgeTok, "")
	if resp.StatusCode != 200 || !strings.Contains(out, plain) {
		t.Fatalf("claim %d %s", resp.StatusCode, out)
	}
}

// The console's view of a person lists the podcast libraries they reach; a
// client the old-client gate keeps podcasts from (an API-key tool) is shown none.
func TestPodcastConsoleUserDetail(t *testing.T) {
	b, uid, _ := podcastEnv(t, false)
	route := fmt.Sprintf("/api/v1/admin/users/%d", uid)
	for _, tc := range []struct {
		kind, header string
		want         bool
	}{{auth.KindSession, "AudioSilo Admin (web)", true}, {auth.KindAPI, "", false}} {
		tok, err := b.auth.IssueToken(context.Background(), b.adminID, tc.kind, tc.kind, 0)
		if err != nil {
			t.Fatal(err)
		}
		headers := map[string]string{}
		if tc.header != "" {
			headers[auth.ClientHeader] = tc.header
		}
		resp, body := b.doHeaders(t, "GET", route, tok, "", headers)
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d %s", tc.kind, resp.StatusCode, body)
		}
		var detail struct {
			Libraries []catalog.Library `json:"accessible_libraries"`
		}
		decodeInto(t, body, &detail)
		got := false
		for _, l := range detail.Libraries {
			got = got || l.ID == b.lib.ID
		}
		if got != tc.want {
			t.Fatalf("%s: %s", tc.kind, body)
		}
	}
}

// An admin's queue add in no library is a 404; a podcast library the old-client
// gate hides from the request's client is a 403, as for any path.
func TestPodcastQueueAddUnknownAndHiddenLibrary(t *testing.T) {
	b, _, f := podcastEnv(t, false)
	tok, err := b.auth.IssueToken(context.Background(), b.adminID, auth.KindAPI, "tool", 0)
	if err != nil {
		t.Fatal(err)
	}
	for lib, want := range map[int64]int{99999: 404, b.lib.ID: 403} {
		resp, out := b.do(t, "POST", "/api/v1/me/queue", tok, fmt.Sprintf(`{"library_id":%d,"path":%q}`, lib, f.Episodes[0].Path))
		if resp.StatusCode != want {
			t.Fatalf("library %d: %d %s, want %d", lib, resp.StatusCode, out, want)
		}
	}
}

// R-1: /next for an episode answers the show's next episode in the episode
// order (oldest first, whatever the file names), never a series, community
// work or file-name sibling; the show's last episode has none.
func TestNextForEpisodes(t *testing.T) {
	t.Parallel()
	b, _, f := podcastEnv(t, false)
	next := func(path string) (string, string) {
		t.Helper()
		resp, body := b.doHeaders(t, "GET", podcastRoute(b.lib.ID, "next?path="+url.QueryEscape(path)), b.userTok, "", podcastHeaders())
		if resp.StatusCode != 200 {
			t.Fatalf("%d %s", resp.StatusCode, body)
		}
		var got struct {
			Source string
			Next   *catalog.Ref
		}
		decodeInto(t, body, &got)
		if got.Next == nil {
			return got.Source, ""
		}
		return got.Source, got.Next.Path
	}
	// feed-v1: 2026-10-19, 2026-10-12, then an undated episode (listed first).
	undated, older, newer := f.Episodes[2].Path, f.Episodes[1].Path, f.Episodes[0].Path
	if src, p := next(undated); src != "folder" || p != older {
		t.Fatalf("after the undated episode: %s %q", src, p)
	}
	if src, p := next(older); src != "folder" || p != newer {
		t.Fatalf("after the older episode: %s %q", src, p)
	}
	if src, p := next(newer); src != "none" || p != "" {
		t.Fatalf("after the last episode: %s %q", src, p)
	}
	// An old player's /next is hidden like the rest of the library.
	resp, _ := b.doHeaders(t, "GET", podcastRoute(b.lib.ID, "next?path="+url.QueryEscape(older)), b.userTok, "", map[string]string{auth.ClientHeader: "AudioSilo/2.1.0 (ios)"})
	if resp.StatusCode == 200 {
		t.Fatal("a hidden podcast library answered /next")
	}
}

// A show folder renamed by hand, taken in by the Bridge: its rescan of the new
// folder moves the show there, so the player lists one show, still followed,
// and Check now asks for it at the new folder (SRV-PODCAST-RENAME). The old
// folder's path answers as any gone show does.
func TestPodcastRenamedFolderKeepsItsFollow(t *testing.T) {
	b, uid, f := podcastEnv(t, false)
	h := podcastHeaders()
	ctx := context.Background()
	if err := b.cat.FollowPodcast(ctx, uid, b.lib.ID, "Example Show", f.ShowID); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(b.lib.Root, "Example Show"), filepath.Join(b.lib.Root, "Renamed")); err != nil {
		t.Fatal(err)
	}
	for i := range f.Episodes {
		f.Episodes[i].Path = "Renamed/" + strings.TrimPrefix(f.Episodes[i].Path, "Example Show/")
	}
	if err := os.WriteFile(filepath.Join(b.lib.Root, "Renamed", "feed.json"), []byte(mustJSON(t, f)), 0600); err != nil {
		t.Fatal(err)
	}
	resp, out := b.do(t, "POST", "/api/v1/bridge/rescan", b.bridgeTok, fmt.Sprintf(`{"library_id":%d,"path":"Renamed"}`, b.lib.ID))
	if resp.StatusCode != 200 {
		t.Fatalf("rescan %d %s", resp.StatusCode, out)
	}
	resp, out = b.doHeaders(t, "GET", podcastRoute(b.lib.ID, "podcasts"), b.userTok, "", h)
	if resp.StatusCode != 200 || strings.Count(out, `"path":`) != 1 || !strings.Contains(out, `"path":"Renamed"`) || !strings.Contains(out, `"following":true`) {
		t.Fatalf("shows %d %s", resp.StatusCode, out)
	}
	check := func(show string, status int, code string) {
		t.Helper()
		resp, out := b.doHeaders(t, "POST", "/api/v1/podcasts/check", b.userTok, fmt.Sprintf(`{"library_id":%d,"path":%q}`, b.lib.ID, show), h)
		if resp.StatusCode != status || !strings.Contains(out, code) {
			t.Fatalf("check %s: %d %s", show, resp.StatusCode, out)
		}
	}
	check("Renamed", 202, `"state":"queued"`)
	check("Example Show", 404, "show_not_found")
}

// A show folder in its NFD spelling (renamed by hand on a Mac, server#495) is
// found by its NFC spelling on every route that names a show by path, as a
// book's path is (server#210): an older client or a saved link still names it
// so. Each answers at the index's spelling, and a page's cursor carries on.
func TestPodcastShowRoutesMeetTheOtherSpelling(t *testing.T) {
	nfc, nfd := "Café Show", "Café Show"
	b, uid, f := podcastEnvAt(t, false, nfd)
	h := podcastHeaders()
	ctx := context.Background()
	q := url.QueryEscape(nfc)

	resp, out := b.doHeaders(t, "POST", "/api/v1/podcasts/follow", b.userTok, fmt.Sprintf(`{"library_id":%d,"path":%q}`, b.lib.ID, nfc), h)
	if resp.StatusCode != 200 || !strings.Contains(out, `"path":"`+nfd+`"`) {
		t.Fatalf("follow %d %s", resp.StatusCode, out)
	}
	resp, out = b.doHeaders(t, "GET", podcastRoute(b.lib.ID, "podcasts/episodes?limit=1&show="+q), b.userTok, "", h)
	var page struct {
		Episodes   []struct{ Path string } `json:"episodes"`
		NextCursor *string                 `json:"next_cursor"`
	}
	if resp.StatusCode != 200 || json.Unmarshal([]byte(out), &page) != nil || len(page.Episodes) != 1 ||
		!strings.HasPrefix(page.Episodes[0].Path, nfd+"/") || page.NextCursor == nil {
		t.Fatalf("episodes %d %s", resp.StatusCode, out)
	}
	resp, out = b.doHeaders(t, "GET", podcastRoute(b.lib.ID, "podcasts/episodes?limit=1&show="+q+"&cursor="+url.QueryEscape(*page.NextCursor)), b.userTok, "", h)
	if resp.StatusCode != 200 || strings.Contains(out, page.Episodes[0].Path) {
		t.Fatalf("next page %d %s", resp.StatusCode, out)
	}
	// An older client's /fs listing of the show, at the index's spelling.
	resp, out = b.doHeaders(t, "GET", podcastRoute(b.lib.ID, "fs?path="+q), b.userTok, "", h)
	var listing struct {
		Path    string            `json:"path"`
		Entries []json.RawMessage `json:"entries"`
	}
	if resp.StatusCode != 200 || json.Unmarshal([]byte(out), &listing) != nil || listing.Path != nfd || len(listing.Entries) != len(f.Episodes) {
		t.Fatalf("fs %d %s", resp.StatusCode, out)
	}
	resp, out = b.doHeaders(t, "POST", "/api/v1/podcasts/check", b.userTok, fmt.Sprintf(`{"library_id":%d,"path":%q}`, b.lib.ID, nfc), h)
	if resp.StatusCode != 202 {
		t.Fatalf("check %d %s", resp.StatusCode, out)
	}
	resp, out = b.do(t, "GET", fmt.Sprintf("/api/v1/admin/libraries/%d/podcasts/retention?path=%s", b.lib.ID, q), b.adminTok, "")
	if resp.StatusCode != 200 {
		t.Fatalf("console retention %d %s", resp.StatusCode, out)
	}
	resp, out = b.do(t, "GET", fmt.Sprintf("/api/v1/bridge/libraries/%d/podcasts/retention?path=%s&show_id=%s", b.lib.ID, q, f.ShowID), b.bridgeTok, "")
	if resp.StatusCode != 200 {
		t.Fatalf("Bridge retention %d %s", resp.StatusCode, out)
	}
	// A policy set and cleared by the other spelling is the show's own row.
	b.beat(t, bridge.KindPodcastSubscribe, bridge.KindPodcastPoll, bridge.KindPodcastRetain)
	policies := func(when string, want ...string) {
		t.Helper()
		var at []string
		rows, err := b.db.QueryContext(ctx, `SELECT show_path FROM podcast_policies WHERE library_id=?`, b.lib.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err != nil {
				t.Fatal(err)
			}
			at = append(at, p)
		}
		if err := rows.Err(); err != nil || !slices.Equal(at, want) {
			t.Fatalf("policies %s: %+q %v, want %+q", when, at, err, want)
		}
	}
	retention := fmt.Sprintf("/api/v1/admin/libraries/%d/podcasts/retention?path=%s", b.lib.ID, q)
	resp, out = b.do(t, "PUT", retention, b.adminTok, `{"mode":"keep","keep":5,"days":7}`)
	if resp.StatusCode != 200 {
		t.Fatalf("set retention %d %s", resp.StatusCode, out)
	}
	policies("set", nfd)
	resp, out = b.do(t, "DELETE", retention, b.adminTok, "")
	if resp.StatusCode != 204 {
		t.Fatalf("clear retention %d %s", resp.StatusCode, out)
	}
	policies("cleared")
	// A follow of the caller's kept at the path as given (no show row there)
	// goes with the unfollow too, as it did before the other spelling was read.
	if err := b.cat.FollowPodcast(ctx, uid, b.lib.ID, nfc, f.ShowID); err != nil {
		t.Fatal(err)
	}
	resp, out = b.doHeaders(t, "DELETE", fmt.Sprintf("/api/v1/podcasts/follow?library_id=%d&path=%s", b.lib.ID, q), b.userTok, "", h)
	if resp.StatusCode != 204 {
		t.Fatalf("unfollow %d %s", resp.StatusCode, out)
	}
	var follows int
	if err := b.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM podcast_follows WHERE user_id=?`, uid).Scan(&follows); err != nil || follows != 0 {
		t.Fatalf("follows after unfollow: %d %v", follows, err)
	}

	// A show with no episode rows is no folder holding books, so its cover is
	// found by the show's spelling alone.
	zoeNFC, zoeNFD := "Zoë Show", "Zoë Show"
	dir := filepath.Join(b.lib.Root, zoeNFD)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	empty := *f
	empty.ShowID, empty.Episodes = "0123456789abcdef", nil
	if err := os.WriteFile(filepath.Join(dir, "feed.json"), []byte(mustJSON(t, empty)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cover.png"), bandedPNG(t, 8, 8), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.api.scanner.IndexPodcastPath(ctx, *b.lib, zoeNFD); err != nil {
		t.Fatal(err)
	}
	covers := func(when string) {
		t.Helper()
		for _, size := range []string{"", "&size=160"} {
			resp, out := b.doHeaders(t, "GET", podcastRoute(b.lib.ID, "cover?path="+url.QueryEscape(zoeNFC)+size), b.userTok, "", h)
			if resp.StatusCode != 200 {
				t.Fatalf("cover %s %q %d %s", when, size, resp.StatusCode, out)
			}
		}
	}
	covers("whole library")
	// A private show the caller doesn't follow narrows their scope to the
	// shows they see, each by its path: the cover is still found by the
	// other spelling, before that scope is checked on it.
	hiddenDir := filepath.Join(b.lib.Root, "Hidden Show")
	if err := os.Mkdir(hiddenDir, 0700); err != nil {
		t.Fatal(err)
	}
	hidden := empty
	hidden.ShowID, hidden.Private, hidden.FeedURL, hidden.Show.Link = "fedcba9876543210", true, "", ""
	hidden.FeedURLSHA256 = feed.FeedURLHash("https://feeds.example.com/hidden?auth=OTHER")
	if err := os.WriteFile(filepath.Join(hiddenDir, "feed.json"), []byte(mustJSON(t, hidden)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.api.scanner.IndexPodcastPath(ctx, *b.lib, "Hidden Show"); err != nil {
		t.Fatal(err)
	}
	s, err := b.cat.CallerScope(ctx, catalog.Caller{ID: uid, Podcasts: true}, b.lib.ID)
	if err != nil || s.AllowAll || !slices.Contains(s.Paths, zoeNFD) || slices.Contains(s.Paths, "Hidden Show") {
		t.Fatalf("narrowed scope %+v %v", s, err)
	}
	covers("shows seen")
}

// Denied: a private show in its NFD spelling that the caller does not follow
// is not reached by its NFC spelling either (the caller's scope refuses the
// one spelling there is, so the other names no show): episodes, follow by
// path and check answer 404 show_not_found, and an unfollow touches nothing.
// Allowed once the caller follows it by its URL.
func TestPodcastPrivateShowNotReachedByTheOtherSpelling(t *testing.T) {
	nfc, nfd := "Café Show", "Café Show"
	b, uid, _ := podcastEnvAt(t, true, nfd)
	h := podcastHeaders()
	ctx := context.Background()
	q := url.QueryEscape(nfc)
	for _, show := range []string{nfc, nfd} {
		resp, out := b.doHeaders(t, "GET", podcastRoute(b.lib.ID, "podcasts/episodes?show="+url.QueryEscape(show)), b.userTok, "", h)
		wantCode(t, "episodes "+show, resp, out, 404, "show_not_found")
		resp, out = b.doHeaders(t, "POST", "/api/v1/podcasts/follow", b.userTok, fmt.Sprintf(`{"library_id":%d,"path":%q}`, b.lib.ID, show), h)
		wantCode(t, "follow "+show, resp, out, 404, "show_not_found")
		resp, out = b.doHeaders(t, "POST", "/api/v1/podcasts/check", b.userTok, fmt.Sprintf(`{"library_id":%d,"path":%q}`, b.lib.ID, show), h)
		wantCode(t, "check "+show, resp, out, 404, "show_not_found")
		resp, out = b.doHeaders(t, "GET", podcastRoute(b.lib.ID, "fs?path="+url.QueryEscape(show)), b.userTok, "", h)
		if resp.StatusCode != 404 || !strings.Contains(out, "directory not found") {
			t.Fatalf("fs %+q %d %s", show, resp.StatusCode, out)
		}
		// Its cover answers as a path with no show does.
		resp, out = b.doHeaders(t, "GET", podcastRoute(b.lib.ID, "cover?path="+url.QueryEscape(show)), b.userTok, "", h)
		none, noneOut := b.doHeaders(t, "GET", podcastRoute(b.lib.ID, "cover?path="+url.QueryEscape("Zo\u00eb Nothing")), b.userTok, "", h)
		if resp.StatusCode != none.StatusCode || out != noneOut || resp.StatusCode/100 != 4 {
			t.Fatalf("cover %+q %d %s, no show there %d %s", show, resp.StatusCode, out, none.StatusCode, noneOut)
		}
	}
	// Another listener follows it; this caller's unfollow by the other
	// spelling is theirs alone.
	other, _ := newUserWithSession(t, b.testEnv, "other", false)
	var showID string
	if err := b.db.QueryRowContext(ctx, `SELECT show_id FROM podcast_shows WHERE library_id=?`, b.lib.ID).Scan(&showID); err != nil {
		t.Fatal(err)
	}
	if err := b.cat.FollowPodcast(ctx, other, b.lib.ID, nfd, showID); err != nil {
		t.Fatal(err)
	}
	resp, out := b.doHeaders(t, "DELETE", fmt.Sprintf("/api/v1/podcasts/follow?library_id=%d&path=%s", b.lib.ID, q), b.userTok, "", h)
	if resp.StatusCode != 204 {
		t.Fatalf("unfollow %d %s", resp.StatusCode, out)
	}
	// It answers as a show that was never there does.
	none, noneOut := b.doHeaders(t, "DELETE", fmt.Sprintf("/api/v1/podcasts/follow?library_id=%d&path=%s", b.lib.ID, url.QueryEscape("Zo\u00eb Nothing")), b.userTok, "", h)
	if none.StatusCode != resp.StatusCode || noneOut != out {
		t.Fatalf("unfollow %d %s, no show there %d %s", resp.StatusCode, out, none.StatusCode, noneOut)
	}
	follows := func(user int64) int {
		t.Helper()
		var n int
		if err := b.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM podcast_follows WHERE user_id=?`, user).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := follows(other); n != 1 {
		t.Fatalf("other's follow: %d", n)
	}

	// Allowed: a follow by its URL proves access, and the NFC spelling then
	// reaches the show.
	resp, out = b.doHeaders(t, "POST", "/api/v1/podcasts/follow", b.userTok, fmt.Sprintf(`{"library_id":%d,"feed_url":%q}`, b.lib.ID, privateFeed), h)
	if resp.StatusCode != 200 {
		t.Fatalf("follow by URL %d %s", resp.StatusCode, out)
	}
	resp, out = b.doHeaders(t, "GET", podcastRoute(b.lib.ID, "podcasts/episodes?show="+q), b.userTok, "", h)
	if resp.StatusCode != 200 || !strings.Contains(out, `"path":"`+nfd+"/") {
		t.Fatalf("followed episodes %d %s", resp.StatusCode, out)
	}
	resp, out = b.doHeaders(t, "GET", podcastRoute(b.lib.ID, "fs?path="+q), b.userTok, "", h)
	if resp.StatusCode != 200 || !strings.Contains(out, `"path":"`+nfd+`"`) {
		t.Fatalf("followed fs %d %s", resp.StatusCode, out)
	}
	resp, out = b.doHeaders(t, "POST", "/api/v1/podcasts/check", b.userTok, fmt.Sprintf(`{"library_id":%d,"path":%q}`, b.lib.ID, nfc), h)
	if resp.StatusCode != 202 {
		t.Fatalf("followed check %d %s", resp.StatusCode, out)
	}

	// The show's identity is replaced (a re-subscribe at the folder): the
	// caller's follow no longer admits them, and stays until they unfollow,
	// which the other spelling still does (their own follow is read for it).
	if _, err := b.db.ExecContext(ctx, `UPDATE podcast_shows SET show_id=? WHERE library_id=? AND show_path=?`, "0000111122223333", b.lib.ID, nfd); err != nil {
		t.Fatal(err)
	}
	resp, out = b.doHeaders(t, "GET", podcastRoute(b.lib.ID, "podcasts/episodes?show="+q), b.userTok, "", h)
	wantCode(t, "episodes once replaced", resp, out, 404, "show_not_found")
	if n := follows(uid); n != 1 {
		t.Fatalf("follow kept past access: %d", n)
	}
	resp, out = b.doHeaders(t, "DELETE", fmt.Sprintf("/api/v1/podcasts/follow?library_id=%d&path=%s", b.lib.ID, q), b.userTok, "", h)
	if resp.StatusCode != 204 {
		t.Fatalf("unfollow once replaced %d %s", resp.StatusCode, out)
	}
	if n := follows(uid); n != 0 {
		t.Fatalf("follow after unfollow by the other spelling: %d", n)
	}
	if n := follows(other); n != 1 {
		t.Fatalf("other's follow after: %d", n)
	}
}

// A show indexed at the path as given is that show on every route, its cover
// included, whatever reads as it beside it: here one with no episode rows and
// no cover, its folder not listed (a share that didn't answer the look),
// beside a show with episodes and a cover in the other spelling.
func TestPodcastShowAtThePathGivenIsNotTheOneBesideIt(t *testing.T) {
	nfc, nfd := "Caf\u00e9 Show", "Cafe\u0301 Show"
	b, _, f := podcastEnvAt(t, false, nfd)
	h := podcastHeaders()
	ctx := context.Background()
	if err := os.WriteFile(filepath.Join(b.lib.Root, nfd, "cover.png"), bandedPNG(t, 8, 8), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.api.scanner.IndexPodcastPath(ctx, *b.lib, nfd); err != nil {
		t.Fatal(err)
	}
	cover := func(show string) (int, string) {
		t.Helper()
		resp, out := b.doHeaders(t, "GET", podcastRoute(b.lib.ID, "cover?path="+url.QueryEscape(show)), b.userTok, "", h)
		return resp.StatusCode, out
	}
	// Alone, the show with episodes is found by either spelling.
	for _, show := range []string{nfd, nfc} {
		if status, out := cover(show); status != 200 {
			t.Fatalf("cover %+q %d %s", show, status, out)
		}
	}
	empty := *f
	empty.ShowID, empty.Episodes = "0123456789abcdef", nil
	if _, err := b.cat.IndexPodcastShow(ctx, b.lib.ID, nfc, "sig", "", "", &empty, nil, true, false); err != nil {
		t.Fatal(err)
	}
	if status, out := cover(nfd); status != 200 {
		t.Fatalf("cover %+q %d %s", nfd, status, out)
	}
	if status, out := cover(nfc); status != 404 || !strings.Contains(out, "no cover") {
		t.Fatalf("cover of the show at the path given %d %s", status, out)
	}
	resp, out := b.doHeaders(t, "GET", podcastRoute(b.lib.ID, "fs?path="+url.QueryEscape(nfc)), b.userTok, "", h)
	if resp.StatusCode != 200 || !strings.Contains(out, `"path":"`+nfc+`"`) || !strings.Contains(out, `"entries":[]`) {
		t.Fatalf("fs of the show at the path given %d %s", resp.StatusCode, out)
	}
}

// An outage is one bell event across repeated beats and folds. The ordinary
// failing-feed subscription gets it even for a private show, without its name.
func TestBridgeHeartbeatPodcastInternetOutage(t *testing.T) {
	b, uid, f := podcastEnv(t, true)
	ctx := context.Background()
	b.cat.SetPodcastNotice(b.notify.PodcastListener())
	target, err := b.cat.CreateNotifyTarget(ctx, catalog.NotifyTarget{Kind: notify.TargetWebhook, Name: "podcasts", Enabled: true,
		URL: "https://example.invalid/podcasts", Events: []string{notify.KindPodcastFeedFailing}})
	if err != nil {
		t.Fatal(err)
	}
	beat := func(extra string) {
		t.Helper()
		b.beatKinds(t, extra, bridge.KindPodcastPoll)
	}
	events := func(want int) {
		t.Helper()
		got, _, err := b.cat.ListServerEvents(ctx, 0, 10, notify.KindPodcastFeedFailing)
		if err != nil || len(got) != want {
			t.Fatalf("events = %+v, %v, want %d", got, err, want)
		}
		var deliveries int
		if err := b.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notify_outbox WHERE target_id=?`, target.ID).Scan(&deliveries); err != nil || deliveries != want {
			t.Fatalf("outbox = %d, %v, want %d", deliveries, err, want)
		}
		for _, e := range got {
			if len(e.Data) != 1 || e.Data["code"] != "bridge_internet_offline" {
				t.Fatalf("outage data = %v", e.Data)
			}
		}
	}
	failPoll := func() int64 {
		t.Helper()
		show := "Example Show"
		j, _, err := b.api.bridge.Enqueue(ctx, bridge.NewJob{Kind: bridge.KindPodcastPoll, LibraryID: &b.lib.ID, Path: &show,
			Params: json.RawMessage(fmt.Sprintf(`{"show_id":%q,"scheduled":true}`, f.ShowID))})
		if err != nil {
			t.Fatal(err)
		}
		claim := b.claim(t, bridge.KindPodcastPoll)
		if claim.ID != j.ID {
			t.Fatalf("claimed %d, want %d", claim.ID, j.ID)
		}
		b.finish(t, claim, bridge.StateFailed, `{"code":"dns"}`, "DNS lookup failed.")
		return j.ID
	}
	counts := func(want int) {
		t.Helper()
		var failures, feed, network int
		err := b.db.QueryRowContext(ctx, `SELECT failures,feed_failures,feed_network_failures FROM podcast_feed_state
			WHERE library_id=? AND show_id=?`, b.lib.ID, f.ShowID).Scan(&failures, &feed, &network)
		if err != nil || failures != want || feed != want || network != want {
			t.Fatalf("counts = %d, %d, %d, %v, want %d", failures, feed, network, err, want)
		}
	}
	const offline = `,"internet_reachable":false`
	const online = `,"internet_reachable":true`
	// aged moves the reported outage's start back past OutageNoticeAfter.
	aged := func() {
		t.Helper()
		if _, err := b.db.ExecContext(ctx, `UPDATE bridge_status SET status=json_set(status,'$.outage_since',?) WHERE id=1`,
			time.Now().Add(-bridge.OutageNoticeAfter-time.Minute).UTC().Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
	}
	beat(offline)
	aged()
	beat(offline)
	events(0) // no followed show
	if err := b.cat.FollowPodcast(ctx, uid, b.lib.ID, "Example Show", f.ShowID); err != nil {
		t.Fatal(err)
	}
	// A feed that ended is never polled, so an outage stops no check of it.
	if _, err := b.db.ExecContext(ctx, `INSERT INTO podcast_feed_state(library_id,show_path,show_id,error_code) VALUES(?,?,?,'gone')`, b.lib.ID, "Example Show", f.ShowID); err != nil {
		t.Fatal(err)
	}
	beat(offline)
	events(0)
	if _, err := b.db.ExecContext(ctx, `DELETE FROM podcast_feed_state WHERE library_id=? AND show_id=?`, b.lib.ID, f.ShowID); err != nil {
		t.Fatal(err)
	}
	beat("") // older Bridge
	failPoll()
	counts(1)
	events(0)
	if r, _ := b.do(t, "PUT", "/api/v1/bridge/status", b.bridgeTok, `{"outage_announced":true,"internet_reachable":false}`); r.StatusCode != 400 {
		t.Fatalf("Bridge set the server's announcement marker: HTTP %d", r.StatusCode)
	}
	podcastsModule(t, b, false)
	beat(offline)
	events(0)
	podcastsModule(t, b, true)
	beat(online) // recovery ends the outage
	beat(offline)
	failPoll()
	events(0) // too short to announce yet
	aged()
	beat(offline)
	failPoll()
	beat(offline)
	failPoll()
	counts(1)
	events(1)
	b.api.SetBridge(bridge.New(b.db, time.Now)) // restart, then renegotiate
	beat("")
	failPoll()
	counts(2) // a missing field always retains the old behaviour
	beat(offline)
	events(1)
	// The server restarts after the failure commits and before its fold.
	b.api.bridge.OnEnded = nil
	delayedID := failPoll()
	b.api.SetBridge(bridge.New(b.db, time.Now))
	beat(online)
	delayed, err := b.api.bridge.Job(ctx, delayedID)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.cat.FoldPodcastJob(ctx, *delayed); err != nil {
		t.Fatal(err)
	}
	counts(2)
	// The outage's check is recorded as the feed not reached, not as its
	// last answer (bridgeReachedFeeds reads the code).
	errorCode := func(want string) {
		t.Helper()
		var code string
		if err := b.db.QueryRowContext(ctx, `SELECT error_code FROM podcast_feed_state WHERE library_id=? AND show_id=?`, b.lib.ID, f.ShowID).Scan(&code); err != nil || code != want {
			t.Fatalf("error_code = %q, %v, want %q", code, err, want)
		}
	}
	errorCode("dns")
	failPoll()
	counts(3)
	events(1)
	if got, _, err := b.cat.ListServerEvents(ctx, 0, 10, notify.KindPodcastFeedRecovered); err != nil || len(got) != 0 {
		t.Fatalf("recovery announced: %+v, %v", got, err)
	}
	// A connection that drops again within the quiet window is the same outage.
	beat(offline)
	aged()
	beat(offline)
	events(1)
	// A feed that ended stays ended through an outage's failed check.
	if _, err := b.db.ExecContext(ctx, `UPDATE podcast_feed_state SET error_code='gone' WHERE library_id=? AND show_id=?`, b.lib.ID, f.ShowID); err != nil {
		t.Fatal(err)
	}
	failPoll()
	errorCode("gone")
	counts(3)
	if _, err := b.db.ExecContext(ctx, `UPDATE podcast_feed_state SET error_code='' WHERE library_id=? AND show_id=?`, b.lib.ID, f.ShowID); err != nil {
		t.Fatal(err)
	}
	beat(online)
	if _, err := b.db.ExecContext(ctx, `UPDATE server_events SET at=? WHERE kind=?`,
		time.Now().Add(-catalog.BridgeOutageQuiet-time.Hour).UTC().Format("2006-01-02T15:04:05.000Z"), notify.KindPodcastFeedFailing); err != nil {
		t.Fatal(err)
	}
	beat(offline)
	events(1)
	aged()
	beat(offline)
	events(2)
}
