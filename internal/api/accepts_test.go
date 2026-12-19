package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/kodestar/audiosilo-server/internal/auth"
)

// X-AudioSilo-Accepts (server#736): an app other than our own says which gated
// content it can show. The podcasts side of the gate is
// TestPodcastClientGateMatrix; the rule itself auth's TestContentGate.

// clientOther is an app that is not one of ours.
const clientOther = "Earmark/1.0.0 (ios)"

// acceptsHeaders is clientOther listing accepts.
func acceptsHeaders(accepts string) map[string]string {
	return map[string]string{auth.ClientHeader: clientOther, auth.AcceptsHeader: accepts}
}

// TestServerAccepts: GET /server names the kinds a client may list, to anyone
// (an app asks before it has a token).
func TestServerAccepts(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	resp, body := e.do(t, "GET", "/api/v1/server", "", "")
	var info struct {
		Accepts []string `json:"accepts"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(body), &info) != nil ||
		!slices.Equal(info.Accepts, []string{"podcasts", "narration-ebooks"}) {
		t.Fatalf("server = %d %s", resp.StatusCode, body)
	}
}

// TestAcceptsNarrationEbooks: another app sees Cradle's EPUB made from the
// narration once it lists the kind, then on requests that say nothing (the
// token's stored list), until it lists something else; an old web player tab on
// the token gets nothing from a new one's list; another session of the same
// person gets nothing from it, and the list cache never hands one the
// other's answer.
func TestAcceptsNarrationEbooks(t *testing.T) {
	t.Parallel()
	n := newNarrationEnv(t)
	plain := n.session(t, n.sam)
	books := fmt.Sprintf("/api/v1/libraries/%d/books", n.lib.ID)
	sees := func(step, tok string, headers map[string]string, want bool) {
		t.Helper()
		for _, p := range []string{books, bookURL(n.lib.ID, "item", cradleBook)} {
			resp, body := n.doHeaders(t, "GET", p, tok, "", headers)
			if resp.StatusCode != http.StatusOK || !strings.Contains(body, cradleBook) ||
				strings.Contains(body, `"source":"transcript"`) != want {
				t.Errorf("%s: %s = %d %s, want the narration EPUB %v", step, p, resp.StatusCode, body, want)
			}
		}
		for _, route := range []string{"ebook", "readalong", "reading-progress"} {
			status := http.StatusNotFound
			if want {
				status = http.StatusOK
			}
			if resp, body := n.doHeaders(t, "GET", bookURL(n.lib.ID, route, cradleBook), tok, "", headers); resp.StatusCode != status {
				t.Errorf("%s: %s = %d %s, want %d", step, route, resp.StatusCode, body, status)
			}
		}
	}
	app := map[string]string{auth.ClientHeader: clientOther}
	sees("no list", n.samTok, app, false)
	sees("the other kind", n.samTok, acceptsHeaders("podcasts"), false)
	sees("the kind", n.samTok, acceptsHeaders("narration-ebooks"), true)
	sees("no headers, the stored list", n.samTok, nil, true)
	sees("the app alone, the stored list", n.samTok, app, true)
	sees("another session, the app alone", plain, app, false)
	sees("the kind again", n.samTok, acceptsHeaders("podcasts,narration-ebooks"), true)
	sees("an empty list", n.samTok, acceptsHeaders(""), false)
	sees("no headers, the cleared list", n.samTok, nil, false)

	// An old tab of the web player beside an updated one, on one token: each goes
	// by its own build, and a media request by the last one's.
	oldTab := map[string]string{auth.ClientHeader: "AudioSilo/2.7.1 (web)"}
	newTab := map[string]string{auth.ClientHeader: clientNew, auth.AcceptsHeader: "podcasts,narration-ebooks"}
	for range 2 {
		sees("the new tab", n.samTok, newTab, true)
		sees("no headers after the new tab", n.samTok, nil, true)
		sees("the old tab", n.samTok, oldTab, false)
		sees("no headers after the old tab", n.samTok, nil, false)
	}
	sees("a list naming no app", n.samTok, map[string]string{auth.AcceptsHeader: "narration-ebooks"}, true)
	sees("the old tab after it", n.samTok, oldTab, false)

	// The console's devices list shows what an app lists.
	if resp, _ := n.doHeaders(t, "GET", "/api/v1/me", plain, "", acceptsHeaders("narration-ebooks")); resp.StatusCode != http.StatusOK {
		t.Fatal("me")
	}
	_, body := n.do(t, "GET", "/api/v1/admin/devices", n.adminTok, "")
	if strings.Count(body, `"accepts":["narration-ebooks"]`) != 1 || !strings.Contains(body, `"accepts":[]`) {
		t.Errorf("devices = %s, want one that lists narration-ebooks", body)
	}
}

// TestAcceptsIsNoGrant: a list opens the client gate only. Another person's
// podcasts library stays out of reach of an app that lists podcasts. Allowed: the
// same app, as someone the library is shared with, reads it and syncs a listen.
func TestAcceptsIsNoGrant(t *testing.T) {
	b, _, f := podcastEnv(t, false)
	episode := f.Episodes[0].Path
	headers := acceptsHeaders("podcasts,narration-ebooks")
	item := podcastRoute(b.lib.ID, "item?path="+url.QueryEscape(episode))
	listen := func(id string) string {
		return syncBody("phone", listenJSON(id, b.lib.ID, episode, 0, 60, ""))
	}

	if resp, body := b.doHeaders(t, "GET", item, b.userTok, "", headers); resp.StatusCode != http.StatusOK {
		t.Fatalf("shared: item = %d %s", resp.StatusCode, body)
	}
	resp, body := b.doHeaders(t, "POST", syncURL, b.userTok, listen("1b671a64-40d5-491e-99b0-da01ff1f3341"), headers)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"status":"applied"`) {
		t.Fatalf("shared: sync = %d %s", resp.StatusCode, body)
	}

	_, stranger := newUserWithSession(t, b.testEnv, "stranger", false)
	if resp, body := b.doHeaders(t, "GET", "/api/v1/libraries", stranger, "", headers); resp.StatusCode != http.StatusOK ||
		strings.Contains(body, `"Podcasts"`) {
		t.Errorf("not shared: libraries = %d %s", resp.StatusCode, body)
	}
	if resp, body := b.doHeaders(t, "GET", item, stranger, "", headers); resp.StatusCode != http.StatusForbidden {
		t.Errorf("not shared: item = %d %s, want 403", resp.StatusCode, body)
	}
	if resp, body := b.doHeaders(t, "POST", syncURL, stranger, listen("1b671a64-40d5-491e-99b0-da01ff1f3342"), headers); strings.Contains(body, `"status":"applied"`) {
		t.Errorf("not shared: sync = %d %s, want it refused", resp.StatusCode, body)
	}
}
