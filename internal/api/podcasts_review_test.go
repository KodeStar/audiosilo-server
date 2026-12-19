package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/bridge"
	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/podcast/feed"
)

func TestPodcastFollowDoesNotGrantReplacementShow(t *testing.T) {
	t.Parallel()
	b, uid, f := podcastEnv(t, true)
	ctx := t.Context()
	followURL := privateFeed
	follow := func() {
		t.Helper()
		resp, body := b.doHeaders(t, "POST", "/api/v1/podcasts/follow", b.userTok,
			fmt.Sprintf(`{"library_id":%d,"feed_url":%q}`, b.lib.ID, followURL), podcastHeaders())
		if resp.StatusCode != 200 {
			t.Fatalf("follow: %d %s", resp.StatusCode, body)
		}
	}
	check := func(want bool) {
		t.Helper()
		show, err := b.cat.PodcastShow(ctx, b.lib.ID, "Example Show", uid)
		if err != nil || show.Following != want {
			t.Fatalf("following: %+v %v, want %v", show, err, want)
		}
		due, err := b.cat.DuePodcastPolls(ctx, 10)
		if err != nil || (len(due) == 1) != want {
			t.Fatalf("due polls: %+v %v, want followed=%v", due, err, want)
		}
		for _, route := range []string{podcastRoute(b.lib.ID, "podcasts"), "/api/v1/me/podcasts"} {
			resp, body := b.doHeaders(t, "GET", route, b.userTok, "", podcastHeaders())
			var list struct{ Shows []catalog.PodcastShow }
			decodeInto(t, body, &list)
			if resp.StatusCode != 200 || (len(list.Shows) == 1) != want || strings.Contains(body, `"show_id"`) {
				t.Fatalf("%s: %d %s, visible=%v", route, resp.StatusCode, body, want)
			}
		}
		for _, route := range []string{"item?path=" + url.QueryEscape(f.Episodes[0].Path), "stream?path=" + url.QueryEscape(f.Episodes[0].Path)} {
			resp, body := b.doHeaders(t, "GET", podcastRoute(b.lib.ID, route), b.userTok, "", podcastHeaders())
			code := 403
			if want {
				code = 200
				if strings.HasPrefix(route, "stream") {
					code = 503 // The allowed episode needs an available fetch worker.
				}
			}
			if resp.StatusCode != code {
				t.Fatalf("%s: %d %s, want %d", route, resp.StatusCode, body, code)
			}
		}
	}
	follow()
	check(true)
	for _, sameIdentity := range []bool{true, false} {
		if err := b.cat.PrunePodcastShows(ctx, b.lib.ID, []string{"Example Show"}); err != nil {
			t.Fatal(err)
		}
		var count int
		if err := b.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM podcast_follows WHERE user_id=? AND library_id=?`, uid, b.lib.ID).Scan(&count); err != nil || count != 1 {
			t.Fatalf("durable follow: %d %v", count, err)
		}
		if !sameIdentity {
			f.ShowID = "0123456789abcdef"
			followURL = privateFeed + "-replacement"
			f.FeedURLSHA256 = feed.FeedURLHash(followURL)
		}
		if _, err := b.cat.IndexPodcastShow(ctx, b.lib.ID, "Example Show", f.ShowID, "", "", f, nil, true, false); err != nil {
			t.Fatal(err)
		}
		check(sameIdentity)
	}
	// Knowing the replacement's URL can replace the stale follow at this path.
	follow()
	check(true)
}

func TestPodcastEmptyPrivateLibraryAccess(t *testing.T) {
	t.Parallel()
	b, _, f := podcastEnv(t, true)
	_, outsider := newUserWithSession(t, b.testEnv, "outsider", false)
	for _, tok := range []string{b.userTok, b.adminTok} {
		for _, route := range []string{podcastRoute(b.lib.ID, "podcasts"), podcastRoute(b.lib.ID, "fs"), podcastRoute(b.lib.ID, "books"), "/api/v1/me/podcasts"} {
			resp, body := b.doHeaders(t, "GET", route, tok, "", podcastHeaders())
			var list struct {
				Shows   []catalog.PodcastShow `json:"shows"`
				Entries []json.RawMessage     `json:"entries"`
				Books   []json.RawMessage     `json:"books"`
			}
			decodeInto(t, body, &list)
			if resp.StatusCode != 200 || len(list.Shows) != 0 || len(list.Entries) != 0 || len(list.Books) != 0 {
				t.Fatalf("empty library %s: %d %s", route, resp.StatusCode, body)
			}
		}
	}
	for _, tc := range []struct{ token, header string }{{outsider, "AudioSilo/dev (web)"}, {b.adminKey, "API tool"}} {
		for _, route := range []string{"podcasts", "fs"} {
			resp, body := b.doHeaders(t, "GET", podcastRoute(b.lib.ID, route), tc.token, "", map[string]string{"X-AudioSilo-Client": tc.header})
			if resp.StatusCode != 403 {
				t.Fatalf("denied library %s: %d %s", route, resp.StatusCode, body)
			}
		}
	}
	for _, route := range []string{"item?path=" + url.QueryEscape(f.Episodes[0].Path), "stream?path=" + url.QueryEscape(f.Episodes[0].Path)} {
		resp, body := b.doHeaders(t, "GET", podcastRoute(b.lib.ID, route), b.userTok, "", podcastHeaders())
		if resp.StatusCode != 403 {
			t.Fatalf("denied content %s: %d %s", route, resp.StatusCode, body)
		}
	}
}

func TestPodcastRestoreAfterLaterFailure(t *testing.T) {
	t.Parallel()
	for _, later := range []string{"library_not_writable", "timeout"} {
		t.Run(later, func(t *testing.T) {
			t.Parallel()
			b, _, _ := podcastEnv(t, true)
			ctx := t.Context()
			show := "Example Show"
			job := bridge.Job{ID: 1001, Kind: bridge.KindPodcastPoll, Params: json.RawMessage(`{"show_id":"a1b2c3d4e5f60718"}`), LibraryID: &b.lib.ID, Path: &show,
				State: bridge.StateFailed, Result: json.RawMessage(`{"code":"feed_secret_missing","message":"lost"}`)}
			if err := b.cat.FoldPodcastJob(ctx, job); err != nil {
				t.Fatal(err)
			}
			if later == "library_not_writable" {
				if err := b.cat.PodcastNotWritable(ctx, catalog.Ref{LibraryID: b.lib.ID, Path: show}); err != nil {
					t.Fatal(err)
				}
			} else {
				job.ID++
				job.Result = json.RawMessage(`{"code":"timeout","message":"later failure"}`)
				if err := b.cat.FoldPodcastJob(ctx, job); err != nil {
					t.Fatal(err)
				}
			}
			resp, body := b.doHeaders(t, "POST", "/api/v1/podcasts/follow", b.userTok,
				fmt.Sprintf(`{"library_id":%d,"feed_url":%q}`, b.lib.ID, privateFeed), podcastHeaders())
			if resp.StatusCode != 202 {
				t.Fatalf("restore after %s: %d %s", later, resp.StatusCode, body)
			}
			var response struct{ Request struct{ ID int64 } }
			decodeInto(t, body, &response)
			var stored string
			if err := b.db.QueryRowContext(ctx, `SELECT params FROM bridge_jobs WHERE id=?`, response.Request.ID).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			var params bridge.SubscribeParams
			if err := json.Unmarshal([]byte(stored), &params); err != nil || !params.Private || params.FeedURL != "" || params.ShowPath != show {
				t.Fatalf("restore params: %s %v", stored, err)
			}
		})
	}
}

// Deadline is consulted when the handler derives its bounded rescan context,
// after the request's library lookup. Cancel the request at that boundary.
type podcastRescanParent struct {
	context.Context
	cancelRequest context.CancelFunc
}

func (c podcastRescanParent) Deadline() (time.Time, bool) {
	c.cancelRequest()
	return c.Context.Deadline()
}

func TestPodcastRescanOutlivesRequest(t *testing.T) {
	t.Parallel()
	b, _, f := podcastEnv(t, false)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b.api.SetBaseContext(podcastRescanParent{Context: t.Context(), cancelRequest: cancel})
	f.Show.Title = "Updated after request cancellation"
	raw, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.lib.Root, "Example Show", "feed.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	request := func(ctx context.Context) *http.Request {
		return httptest.NewRequest("POST", "/api/v1/bridge/rescan", strings.NewReader(fmt.Sprintf(`{"library_id":%d,"path":"Example Show"}`, b.lib.ID))).WithContext(ctx)
	}
	response := httptest.NewRecorder()
	b.api.handleBridgeRescan(response, request(ctx))
	if ctx.Err() != context.Canceled || response.Code != 200 {
		t.Fatalf("detached rescan: request=%v response=%d %s", ctx.Err(), response.Code, response.Body.String())
	}
	show, err := b.cat.PodcastShow(t.Context(), b.lib.ID, "Example Show", 0)
	if err != nil || show.Title != f.Show.Title {
		t.Fatalf("rescan was not saved: %+v %v", show, err)
	}
	// The server lifecycle still bounds work detached from a request.
	base, stop := context.WithCancel(t.Context())
	stop()
	b.api.SetBaseContext(base)
	response = httptest.NewRecorder()
	b.api.handleBridgeRescan(response, request(t.Context()))
	if response.Code != 500 {
		t.Fatalf("stopped server rescan: %d %s", response.Code, response.Body.String())
	}
}

func TestPodcastRootOverlapStillRejectedByAPI(t *testing.T) {
	t.Parallel()
	b, _, _ := podcastEnv(t, false)
	books, err := b.cat.GetLibraryByName(t.Context(), "Main")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ method, route, body string }{
		{"POST", "/api/v1/admin/libraries", fmt.Sprintf(`{"name":"Clash","root":%q}`, filepath.Join(b.lib.Root, "nested"))},
		{"PATCH", fmt.Sprintf("/api/v1/admin/libraries/%d", b.lib.ID), fmt.Sprintf(`{"root":%q}`, filepath.Join(books.Root, "nested"))},
	} {
		resp, body := b.do(t, tc.method, tc.route, b.adminTok, tc.body)
		if resp.StatusCode != 409 || !strings.Contains(body, `"code":"root_overlaps"`) {
			t.Fatalf("%s %s: %d %s", tc.method, tc.route, resp.StatusCode, body)
		}
	}
}

// server#179: a podcasts library is neither made on nor moved to a folder that
// already holds audiobooks (409 folder_has_books, nothing changed). A folder of
// its own or of shows moved in is taken, a books library takes either, and an
// edit that keeps the folder is never refused for what the folder holds by now.
func TestPodcastLibraryFolderWithAudiobooksRefused(t *testing.T) {
	t.Parallel()
	b, _, _ := podcastEnv(t, false)
	folder := func(files ...string) string {
		t.Helper()
		root := t.TempDir()
		writeTree(t, root, files...)
		return root
	}
	books := folder("Author/Title/Book.m4b")
	create := func(name, kind, root string) (int, string) {
		t.Helper()
		resp, body := b.do(t, "POST", "/api/v1/admin/libraries", b.adminTok, mustJSON(t, map[string]any{"name": name, "kind": kind, "root": root}))
		return resp.StatusCode, body
	}
	patch := func(id int64, fields map[string]any) (int, string) {
		t.Helper()
		resp, body := b.do(t, "PATCH", fmt.Sprintf("/api/v1/admin/libraries/%d", id), b.adminTok, mustJSON(t, fields))
		return resp.StatusCode, body
	}
	refused := func(what string, code int, body string) {
		t.Helper()
		if code != http.StatusConflict || !strings.Contains(body, `"code":"folder_has_books"`) || strings.Contains(body, "Author") {
			t.Fatalf("%s: %d %s, want 409 folder_has_books", what, code, body)
		}
	}

	code, body := create("Pods", "podcasts", books)
	refused("create on an audiobook folder", code, body)
	if _, err := b.cat.GetLibraryByName(t.Context(), "Pods"); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("a refused create left a library: %v", err)
	}
	code, body = patch(b.lib.ID, map[string]any{"name": "Renamed", "root": books})
	refused("move to an audiobook folder", code, body)
	if lib, err := b.cat.GetLibrary(t.Context(), b.lib.ID); err != nil || lib.Name != b.lib.Name || lib.Root != b.lib.Root {
		t.Fatalf("a refused move changed the library: %+v %v", lib, err)
	}

	for name, root := range map[string]string{
		"Empty": folder(), "Missing": filepath.Join(folder(), "new"), "Moved in": folder("Show/feed.json", "Show/One.mp3"),
	} {
		if code, body := create(name, "podcasts", root); code != http.StatusCreated {
			t.Errorf("create %s: %d %s", name, code, body)
		}
	}
	if code, body := create("Books", "books", books); code != http.StatusCreated {
		t.Fatalf("a books library on the same folder: %d %s", code, body)
	}
	// Now another library's folder: the overlap is the answer, not the books in it.
	if code, body := create("Pods", "podcasts", books); code != http.StatusConflict || !strings.Contains(body, `"code":"root_overlaps"`) {
		t.Errorf("create on a books library's folder: %d %s, want 409 root_overlaps", code, body)
	}
	if code, body := patch(b.lib.ID, map[string]any{"root": books}); code != http.StatusConflict || !strings.Contains(body, `"code":"root_overlaps"`) {
		t.Errorf("move to a books library's folder: %d %s, want 409 root_overlaps", code, body)
	}
	main, err := b.cat.GetLibraryByName(t.Context(), "Main")
	if err != nil {
		t.Fatal(err)
	}
	if code, body := patch(main.ID, map[string]any{"root": folder("Book.m4b")}); code != http.StatusOK {
		t.Errorf("a books library moved to an audiobook folder: %d %s", code, body)
	}

	// An audiobook has been put in the podcasts folder since: the library stays
	// editable, its folder resent as the console does on every save.
	if err := os.WriteFile(filepath.Join(b.lib.Root, "Stray.m4b"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{b.lib.Root, b.lib.Root + string(filepath.Separator)} {
		if code, body := patch(b.lib.ID, map[string]any{"name": "Shows", "root": root}); code != http.StatusOK {
			t.Errorf("an edit keeping the folder %q: %d %s", root, code, body)
		}
	}
	if code, body := patch(b.lib.ID, map[string]any{"root": folder()}); code != http.StatusOK {
		t.Errorf("move to an empty folder: %d %s", code, body)
	}
}
