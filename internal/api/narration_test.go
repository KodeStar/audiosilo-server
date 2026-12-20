package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/auth"
	"github.com/kodestar/audiosilo-server/internal/bridge"
	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/metadata"
)

// Bridge Phase 3d-1: read-along from the narration. A book with no ebook of
// its own may hold the Bridge's EPUB made from its narration
// (.audiosilo/readalong.epub) beside a read-along map of it: the book's ebook
// with source "transcript" for a player that tells it from a real one, none
// for an older one; a real ebook always wins.

// The clients the gate is checked with.
const (
	clientNew     = "AudioSilo/2.8.0 (web)"
	clientOld     = "AudioSilo/2.7.1 (ios)"
	clientWatch   = "audiosilo-watch/2.8.0 (watchos)"
	clientConsole = "AudioSilo Admin (web)"
)

// narrationEPUB is where Cradle's EPUB made from its narration is.
const narrationEPUB = cradleBook + "/.audiosilo/" + metadata.AttachmentNarrationEbook

// narrationEnv is the Bridge env over a copy of the fixtures where Cradle, with
// no ebook of its own, holds the EPUB made from its narration and a read-along
// map of it, scanned (its library's switch off: files already there keep being
// served, owner answer Q1); Mistborn has neither; a Bridge that makes
// read-alongs from the narration; sam a listener granted the library.
type narrationEnv struct {
	*bridgeEnv
	root   string
	epub   []byte
	sam    int64
	samTok string
}

func newNarrationEnv(t *testing.T) *narrationEnv {
	t.Helper()
	b, root := newBridgeEnvCopy(t)
	setTestDurations(t, b.testEnv)
	epub := testEpub(t, false)
	writeMap(t, root, narrationEPUB, epub)
	writeMap(t, root, cradleBook+"/.audiosilo/readalong.json",
		readalongMapJSON(t, sha256Hex(epub), bookAudio(t, b.cat, b.lib.ID, cradleBook)))
	scanFixture(t, b.testEnv, b.lib)
	sam, samTok := newUserWithSession(t, b.testEnv, "sam", false)
	if err := b.cat.GrantWholeLibrary(context.Background(), sam, b.lib.ID); err != nil {
		t.Fatal(err)
	}
	n := &narrationEnv{bridgeEnv: b, root: root, epub: epub, sam: sam, samTok: samTok}
	n.beatNarration(t, true)
	return n
}

// beatNarration sends a heartbeat that runs read-along, with or without
// making it from the narration (readalong_narration).
func (b *bridgeEnv) beatNarration(t *testing.T, narration bool) {
	t.Helper()
	body := fmt.Sprintf(`{"version":"0.7.0","kinds":["bridge.verify","sidecars.generate","chapters.detect","readalong.align"],
		"libraries":[{"library_id":%d,"mount_path":"/media/books","mapped":true,"writable":true}],"estimates":%s,
		"readalong_narration":%t}`, b.lib.ID, sidecarsEstimates, narration)
	if resp, out := b.do(t, "PUT", "/api/v1/bridge/status", b.bridgeTok, body); resp.StatusCode != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", resp.StatusCode, out)
	}
}

// as sends a request as client ("" for none).
func (b *bridgeEnv) as(t *testing.T, client, method, path, tok, body string) (int, string) {
	t.Helper()
	h := map[string]string{}
	if client != "" {
		h[auth.ClientHeader] = client
	}
	resp, out := b.doHeaders(t, method, path, tok, body, h)
	return resp.StatusCode, out
}

// estimateAs is the admin's estimate of a kind job for the book at path, asked
// as client, its fields undecoded.
func (b *bridgeEnv) estimateAs(t *testing.T, client, kind, path string) map[string]json.RawMessage {
	t.Helper()
	q := fmt.Sprintf("/api/v1/admin/bridge/estimate?kind=%s&library_id=%d&path=%s", kind, b.lib.ID, url.QueryEscape(path))
	code, body := b.as(t, client, "GET", q, b.adminTok, "")
	if code != http.StatusOK {
		t.Fatalf("%s: %s estimate of %s = %d %s", client, kind, path, code, body)
	}
	var out map[string]json.RawMessage
	decodeInto(t, body, &out)
	return out
}

// setNarration turns the library's read-along from the narration on or off.
func (b *bridgeEnv) setNarration(t *testing.T, on bool) {
	t.Helper()
	if code, out := b.as(t, clientConsole, "PATCH", fmt.Sprintf("/api/v1/admin/libraries/%d", b.lib.ID), b.adminTok,
		fmt.Sprintf(`{"readalong_from_narration":%t}`, on)); code != http.StatusOK {
		t.Fatalf("switch: %d %s", code, out)
	}
}

// TestNarrationEbookGate: a 2.8.0 or dev player sees Cradle's EPUB made from
// the narration as its ebook (source "transcript") on /item, the books list and
// search, with a ready read-along, and is served the EPUB, the map and its
// reading place; a 2.7.1 player, a watch and a client that says nothing see a
// book with no ebook (none on any list, no read-along, 404 on the three
// routes). The list cache never hands one the other's answer, either way round.
func TestNarrationEbookGate(t *testing.T) {
	t.Parallel()
	n := newNarrationEnv(t)
	lib := fmt.Sprintf("/api/v1/libraries/%d", n.lib.ID)
	lists := []string{lib + "/books", "/api/v1/search?q=wight", "/api/v1/books/recent"}
	wantEbook := fmt.Sprintf(`"ebook":{"path":%q,"size":%d,"source":"transcript"}`, narrationEPUB, len(n.epub))
	allowed := func(client string) {
		t.Helper()
		code, body := n.as(t, client, "GET", bookURL(n.lib.ID, "item", cradleBook), n.samTok, "")
		if code != http.StatusOK || !strings.Contains(body, wantEbook) || !strings.Contains(body, `"readalong":{"state":"ready"`) {
			t.Errorf("%s: item = %d %s, want %s and a ready read-along", client, code, body, wantEbook)
		}
		for _, p := range lists {
			if code, body := n.as(t, client, "GET", p, n.samTok, ""); code != http.StatusOK || !strings.Contains(body, wantEbook) {
				t.Errorf("%s: %s = %d %s, want %s", client, p, code, body, wantEbook)
			}
		}
		if code, body := n.as(t, client, "GET", bookURL(n.lib.ID, "ebook", cradleBook), n.samTok, ""); code != http.StatusOK || body != string(n.epub) {
			t.Errorf("%s: ebook = %d (%d bytes), want the EPUB", client, code, len(body))
		}
		for _, route := range []string{"readalong", "reading-progress"} {
			if code, body := n.as(t, client, "GET", bookURL(n.lib.ID, route, cradleBook), n.samTok, ""); code != http.StatusOK {
				t.Errorf("%s: %s = %d %s, want 200", client, route, code, body)
			}
		}
	}
	denied := func(client string) {
		t.Helper()
		code, body := n.as(t, client, "GET", bookURL(n.lib.ID, "item", cradleBook), n.samTok, "")
		if code != http.StatusOK || strings.Contains(body, `"ebook"`) || strings.Contains(body, `"readalong"`) {
			t.Errorf("%q: item = %d %s, want no ebook and no read-along", client, code, body)
		}
		for _, p := range lists {
			if code, body := n.as(t, client, "GET", p, n.samTok, ""); code != http.StatusOK || strings.Contains(body, `"ebook"`) ||
				!strings.Contains(body, cradleBook) {
				t.Errorf("%q: %s = %d %s, want Cradle with no ebook", client, p, code, body)
			}
		}
		for _, route := range []string{"ebook", "readalong", "reading-progress"} {
			if code, body := n.as(t, client, "GET", bookURL(n.lib.ID, route, cradleBook), n.samTok, ""); code != http.StatusNotFound {
				t.Errorf("%q: %s = %d %s, want 404", client, route, code, body)
			}
		}
	}
	// Allowed first, then denied on the same queries (warm list cache), then
	// allowed again: neither answer is the other's.
	allowed(clientNew)
	allowed("AudioSilo/dev")
	for _, client := range []string{clientOld, "", clientWatch} {
		denied(client)
	}
	allowed(clientNew)
	// A save of the reading place: the 2.8.0 player's lands, the 2.7.1 one's is 404.
	put := `{"cfi":"epubcfi(/6/4!/4/2/1:0)","progression":0.1,"device_id":"phone","updated_at":"2026-12-14T10:00:00Z"}`
	if code, body := n.as(t, clientNew, "PUT", bookURL(n.lib.ID, "reading-progress", cradleBook), n.samTok, put); code != http.StatusOK {
		t.Errorf("2.8.0 save: %d %s", code, body)
	}
	if code, _ := n.as(t, clientOld, "PUT", bookURL(n.lib.ID, "reading-progress", cradleBook), n.samTok, put); code != http.StatusNotFound {
		t.Errorf("2.7.1 save: %d, want 404", code)
	}
	// The Bridge sees it whatever its client.
	code, body := n.as(t, "", "GET", fmt.Sprintf("/api/v1/bridge/libraries/%d/book?path=%s", n.lib.ID, url.QueryEscape(cradleBook)), n.bridgeTok, "")
	if code != http.StatusOK || !strings.Contains(body, wantEbook) {
		t.Errorf("bridge book = %d %s, want %s", code, body, wantEbook)
	}
}

// TestNarrationEbookDeniedFirst: the list cache keyed the other way round, a
// 2.7.1 player's list first.
func TestNarrationEbookDeniedFirst(t *testing.T) {
	t.Parallel()
	n := newNarrationEnv(t)
	p := fmt.Sprintf("/api/v1/libraries/%d/books", n.lib.ID)
	if _, body := n.as(t, clientOld, "GET", p, n.samTok, ""); strings.Contains(body, `"ebook"`) {
		t.Fatalf("2.7.1 = %s", body)
	}
	if _, body := n.as(t, clientNew, "GET", p, n.samTok, ""); !strings.Contains(body, `"source":"transcript"`) {
		t.Fatalf("2.8.0 after 2.7.1 = %s", body)
	}
}

// TestNarrationEbookNeverALink: the EPUB swapped for a link since the scan (to
// a file inside the library) is never served.
func TestNarrationEbookNeverALink(t *testing.T) {
	t.Parallel()
	n := newNarrationEnv(t)
	at := filepath.Join(n.root, filepath.FromSlash(narrationEPUB))
	other := filepath.Join(n.root, "other.epub")
	if err := os.WriteFile(other, n.epub, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(at); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, at); err != nil {
		t.Skip("no symlinks here:", err)
	}
	if code, body := n.as(t, clientNew, "GET", bookURL(n.lib.ID, "ebook", cradleBook), n.samTok, ""); code != http.StatusNotFound {
		t.Fatalf("a link at the EPUB: %d %s, want 404", code, body)
	}
}

// TestNarrationEbookRealWins: a real ebook added beside Cradle's audio is its
// ebook at the next scan (no source), its read-along then stale
// (ebook_changed); removed again, the EPUB made from the narration is back,
// its read-along ready.
func TestNarrationEbookRealWins(t *testing.T) {
	t.Parallel()
	n := newNarrationEnv(t)
	real := append(testEpub(t, false), 0) // another file: another digest
	writeMap(t, n.root, cradleBook+"/Cradle.epub", real)
	scanFixture(t, n.testEnv, n.lib)
	_, body := n.as(t, clientNew, "GET", bookURL(n.lib.ID, "item", cradleBook), n.samTok, "")
	if want := fmt.Sprintf(`"ebook":{"path":%q,"size":%d}`, cradleBook+"/Cradle.epub", len(real)); !strings.Contains(body, want) ||
		!strings.Contains(body, `"readalong":{"state":"stale","reason":"ebook_changed"}`) {
		t.Fatalf("a real ebook: %s, want %s and a stale read-along", body, want)
	}
	if code, got := n.as(t, clientNew, "GET", bookURL(n.lib.ID, "ebook", cradleBook), n.samTok, ""); code != http.StatusOK || got != string(real) {
		t.Fatalf("ebook = %d, want the real one", code)
	}
	if err := os.Remove(filepath.Join(n.root, filepath.FromSlash(cradleBook), "Cradle.epub")); err != nil {
		t.Fatal(err)
	}
	scanFixture(t, n.testEnv, n.lib)
	_, body = n.as(t, clientNew, "GET", bookURL(n.lib.ID, "item", cradleBook), n.samTok, "")
	if !strings.Contains(body, `"source":"transcript"`) || !strings.Contains(body, `"readalong":{"state":"ready"`) {
		t.Fatalf("the real ebook gone: %s, want the narration EPUB back and ready", body)
	}
}

// TestItemWhileAnEbookIsCopiedOver: while another EPUB is copied over a book's
// (a file cut short at its path), /item answers the EPUB made from the
// narration when the book has one, its read-along of that EPUB; else (no such
// EPUB, one gone from disk, or a player too old to see it) the stored ebook with
// a stale read-along. Never no ebook, and never a book with a map and no
// readalong, which tells a player to drop its download's map. The copy whole,
// the new ebook.
func TestItemWhileAnEbookIsCopiedOver(t *testing.T) {
	t.Parallel()
	n := newNarrationEnv(t)
	file := cradleBook + "/Cradle.epub"
	real := append(testEpub(t, false), 0)
	later := time.Now().Add(time.Hour)
	put := func(body []byte) {
		t.Helper()
		writeMap(t, n.root, file, body)
		later = later.Add(time.Minute)
		if err := os.Chtimes(filepath.Join(n.root, filepath.FromSlash(file)), later, later); err != nil {
			t.Fatal(err)
		}
	}
	put(real)
	scanFixture(t, n.testEnv, n.lib)
	want := func(when, client, ebook, readalong string) {
		t.Helper()
		_, body := n.as(t, client, "GET", bookURL(n.lib.ID, "item", cradleBook), n.samTok, "")
		if !strings.Contains(body, ebook) || !strings.Contains(body, readalong) {
			t.Errorf("%s, %s: item = %s\nwant %s and %s", when, client, body, ebook, readalong)
		}
	}
	// What /item offers is what /ebook and /readalong then answer.
	serves := func(when, client, route string, code int, holds string) {
		t.Helper()
		if got, body := n.as(t, client, "GET", bookURL(n.lib.ID, route, cradleBook), n.samTok, ""); got != code || !strings.Contains(body, holds) {
			t.Errorf("%s, %s: /%s = %d %.200q, want %d", when, client, route, got, body, code)
		}
	}
	stored := fmt.Sprintf(`"ebook":{"path":%q,"size":%d}`, file, len(real))
	narration := fmt.Sprintf(`"ebook":{"path":%q,"size":%d,"source":"transcript"}`, narrationEPUB, len(n.epub))
	const ready, stale = `"readalong":{"state":"ready"`, `"readalong":{"state":"stale","reason":"ebook_changed"}`
	want("before", clientNew, stored, stale)

	whole := append(testEpub(t, false), 0, 0, 0)
	put(whole[:len(whole)/2])
	want("mid-copy", clientNew, narration, ready)
	want("mid-copy", clientOld, stored, stale)
	serves("mid-copy", clientNew, "ebook", http.StatusOK, string(n.epub))
	serves("mid-copy", clientNew, "readalong", http.StatusOK, `"coverage"`)
	serves("mid-copy", clientOld, "ebook", http.StatusServiceUnavailable, codeShareNotAnswering)
	serves("mid-copy", clientOld, "readalong", http.StatusConflict, `"ebook_changed"`)
	// A map of the real ebook is not the narration EPUB's: stale beside it.
	mapFile := cradleBook + "/.audiosilo/readalong.json"
	writeMap(t, n.root, mapFile, readalongMapJSON(t, sha256Hex(real), bookAudio(t, n.cat, n.lib.ID, cradleBook)))
	if code, body := n.rescan(t, fmt.Sprintf(`{"library_id":%d,"path":%q,"mode":"attachments"}`, n.lib.ID, cradleBook)); code != http.StatusOK {
		t.Fatalf("rescan: %d %s", code, body)
	}
	want("mid-copy, the real ebook's map", clientNew, narration, stale)
	// The narration EPUB gone from disk since the index read it: never answered.
	if err := os.Remove(filepath.Join(n.root, filepath.FromSlash(narrationEPUB))); err != nil {
		t.Fatal(err)
	}
	want("mid-copy, no narration EPUB", clientNew, stored, stale)
	serves("mid-copy, no narration EPUB", clientNew, "ebook", http.StatusServiceUnavailable, codeShareNotAnswering)

	put(whole)
	serves("the copy whole", clientNew, "ebook", http.StatusOK, string(whole))
	want("the copy whole", clientNew, fmt.Sprintf(`"ebook":{"path":%q,"size":%d}`, file, len(whole)), stale)
	put(real)
	want("the mapped ebook back", clientNew, stored, ready)
	// A new file the server can't open yet (a copy that holds it, as Windows does).
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		return // needs POSIX permissions that bind (not root)
	}
	put(whole)
	if err := os.Chmod(filepath.Join(n.root, filepath.FromSlash(file)), 0); err != nil {
		t.Fatal(err)
	}
	want("a copy held closed", clientNew, stored, stale)
}

// TestNarrationEbookRescan: the Bridge's attachments rescan records the EPUB
// (narration_ebook in its answer) and a broken one is none.
func TestNarrationEbookRescan(t *testing.T) {
	t.Parallel()
	n := newNarrationEnv(t)
	writeMap(t, n.root, mistbornBook+"/.audiosilo/readalong.epub", testEpub(t, true))
	code, body := n.rescan(t, fmt.Sprintf(`{"library_id":%d,"path":%q,"mode":"attachments"}`, n.lib.ID, mistbornBook))
	if code != http.StatusOK || !strings.Contains(body, `"narration_ebook":false`) {
		t.Fatalf("a broken EPUB: %d %s", code, body)
	}
	writeMap(t, n.root, mistbornBook+"/.audiosilo/readalong.epub", n.epub)
	code, body = n.rescan(t, fmt.Sprintf(`{"library_id":%d,"path":%q,"mode":"attachments"}`, n.lib.ID, mistbornBook))
	if code != http.StatusOK || !strings.Contains(body, `"narration_ebook":true`) {
		t.Fatalf("an EPUB: %d %s", code, body)
	}
	if _, body := n.as(t, clientNew, "GET", bookURL(n.lib.ID, "item", mistbornBook), n.samTok, ""); !strings.Contains(body, `"source":"transcript"`) {
		t.Fatalf("item after the rescan: %s", body)
	}
}

// TestNarrationReadalongQueue: readalong.align on a book with no ebook is 409
// no_ebook while the library's switch is off or the Bridge lacks the feature,
// and queued once both hold; a book whose ebook is the narration one queues as
// a re-make; the Bridge's book facts carry the switch and the chapters.
func TestNarrationReadalongQueue(t *testing.T) {
	t.Parallel()
	n := newNarrationEnv(t)
	// Denied: the switch off, for a book with no ebook and for one whose only
	// ebook is the narration one (the Bridge would refuse its re-make).
	for _, p := range []string{mistbornBook, cradleBook} {
		if resp, body := n.queueReadalong(t, p, ""); resp.StatusCode != http.StatusConflict || !strings.Contains(body, `"code":"no_ebook"`) {
			t.Fatalf("switch off, %s: %d %s, want 409 no_ebook", p, resp.StatusCode, body)
		}
	}
	n.setNarration(t, true)
	// Denied: a Bridge without the feature.
	n.beatNarration(t, false)
	for _, p := range []string{mistbornBook, cradleBook} {
		if resp, body := n.queueReadalong(t, p, ""); resp.StatusCode != http.StatusConflict || !strings.Contains(body, `"code":"no_ebook"`) {
			t.Fatalf("no feature, %s: %d %s, want 409 no_ebook", p, resp.StatusCode, body)
		}
	}
	n.beatNarration(t, true)
	// Allowed: no ebook, and the narration one again.
	for _, p := range []string{mistbornBook, cradleBook} {
		if resp, body := n.queueReadalong(t, p, ""); resp.StatusCode != http.StatusCreated {
			t.Fatalf("%s: %d %s, want 201", p, resp.StatusCode, body)
		}
	}
	code, body := n.as(t, "", "GET", fmt.Sprintf("/api/v1/bridge/libraries/%d/book?path=%s", n.lib.ID, url.QueryEscape(mistbornBook)), n.bridgeTok, "")
	var facts struct {
		Book struct {
			ReadalongFromNarration bool `json:"readalong_from_narration"`
			Chapters               []struct {
				Title string  `json:"title"`
				Start float64 `json:"start"`
			} `json:"chapters"`
		} `json:"book"`
	}
	decodeInto(t, body, &facts)
	if code != http.StatusOK || !facts.Book.ReadalongFromNarration || len(facts.Book.Chapters) == 0 || facts.Book.Chapters[0].Start != 0 {
		t.Fatalf("facts = %d %s", code, body)
	}
	n.setNarration(t, false)
	if _, body := n.as(t, "", "GET", fmt.Sprintf("/api/v1/bridge/libraries/%d/book?path=%s", n.lib.ID, url.QueryEscape(mistbornBook)), n.bridgeTok, ""); !strings.Contains(body, `"readalong_from_narration":false`) {
		t.Fatalf("facts with the switch off = %s", body)
	}
}

// TestNarrationReadalongChained: a generate or detect job ending done on a
// book with no real ebook queues its read-along from the narration while the
// switch is on and the Bridge can; not for a failed job, a book with a real
// ebook, the switch off, a Bridge without the feature, or a podcasts library.
func TestNarrationReadalongChained(t *testing.T) {
	t.Parallel()
	n := newNarrationEnv(t)
	openReadalong := func(path string) *bridge.Job {
		t.Helper()
		j, err := n.api.bridge.OpenJob(context.Background(), bridge.KindReadalong, n.lib.ID, path)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	runWith := func(kind, path, state, result string) {
		t.Helper()
		var resp *http.Response
		var body string
		if kind == bridge.KindSidecars {
			resp, body = n.queueSidecars(t, n.lib.ID, path, `{}`)
		} else {
			resp, body = n.queueDetect(t, n.adminTok, path, "")
		}
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("queue %s: %d %s", kind, resp.StatusCode, body)
		}
		j := n.claim(t, kind)
		n.finish(t, j, state, result, "")
	}
	run := func(kind, path, state string) { t.Helper(); runWith(kind, path, state, `{}`) }
	// Denied: the switch off.
	run(bridge.KindSidecars, mistbornBook, bridge.StateDone)
	if j := openReadalong(mistbornBook); j != nil {
		t.Fatalf("switch off: chained %+v", j)
	}
	n.setNarration(t, true)
	// Denied: a failed job; a Bridge without the feature.
	run(bridge.KindSidecars, mistbornBook, bridge.StateFailed)
	n.beatNarration(t, false)
	run(bridge.KindSidecars, mistbornBook, bridge.StateDone)
	if j := openReadalong(mistbornBook); j != nil {
		t.Fatalf("failed or no feature: chained %+v", j)
	}
	n.beatNarration(t, true)
	// Denied: a generate run that read an ebook beside the audio the index
	// hasn't recorded yet (no transcript to reuse; the book has a real ebook).
	runWith(bridge.KindSidecars, mistbornBook, bridge.StateDone, `{"source":"ebook"}`)
	if j := openReadalong(mistbornBook); j != nil {
		t.Fatalf("an ebook run: chained %+v", j)
	}
	// Allowed: generate done, then detect done (the job already open is the one).
	run(bridge.KindSidecars, mistbornBook, bridge.StateDone)
	j := openReadalong(mistbornBook)
	if j == nil || string(j.Params) != `{}` || j.RequestedBy == nil || j.RequestedBy.ID != n.adminID {
		t.Fatalf("generate done: chained %+v", j)
	}
	if resp, body := n.do(t, "POST", fmt.Sprintf("/api/v1/admin/bridge/jobs/%d/cancel", j.ID), n.adminTok, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("cancel: %d %s", resp.StatusCode, body)
	}
	run(bridge.KindDetectChapters, cradleBook, bridge.StateDone)
	if j := openReadalong(cradleBook); j == nil {
		t.Fatal("detect done: nothing chained")
	}
	// Denied: a book with a real ebook.
	writeMap(t, n.root, mistbornBook+"/Mistborn.epub", n.epub)
	scanFixture(t, n.testEnv, n.lib)
	run(bridge.KindSidecars, mistbornBook, bridge.StateDone)
	if j := openReadalong(mistbornBook); j != nil {
		t.Fatalf("a real ebook: chained %+v", j)
	}
	// Denied: a podcasts library (its switch can't be on; a job's end there is no chain).
	shows, err := n.cat.CreateLibrary(context.Background(), catalog.Library{Name: "Shows", Root: t.TempDir(), Kind: catalog.KindPodcasts})
	if err != nil {
		t.Fatal(err)
	}
	show := "Show"
	n.api.chainNarrationReadalong(context.Background(), bridge.Job{Kind: bridge.KindSidecars, State: bridge.StateDone,
		LibraryID: &shows.ID, Path: &show})
	if j, _ := n.api.bridge.OpenJob(context.Background(), bridge.KindReadalong, shows.ID, show); j != nil {
		t.Fatalf("a podcasts library: chained %+v", j)
	}
}

// TestBridgeTranscripts: PUT /bridge/transcripts takes a Bridge token only
// (a session, an admin's session or API key are 401), bounds its list (400),
// replaces it whole, and the read-along estimate reads it: held (with until),
// expired or absent (not held), null from a Bridge without the feature.
func TestBridgeTranscripts(t *testing.T) {
	t.Parallel()
	n := newNarrationEnv(t)
	n.adminKey, _ = n.auth.IssueToken(context.Background(), n.adminID, auth.KindAPI, "cron", 0)
	put := func(tok, body string) (int, string) {
		t.Helper()
		resp, out := n.do(t, "PUT", "/api/v1/bridge/transcripts", tok, body)
		return resp.StatusCode, out
	}
	future := time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)
	past := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	list := fmt.Sprintf(`{"books":[{"library_id":%d,"path":%q,"until":%q},{"library_id":%d,"path":%q,"until":%q},{"library_id":999,"path":"Gone","until":%q}]}`,
		n.lib.ID, mistbornBook, future, n.lib.ID, cradleBook, past, future)
	// Denied: anything but the Bridge's token.
	for name, tok := range map[string]string{"admin session": n.adminTok, "admin api key": n.adminKey, "listener": n.samTok} {
		if code, out := put(tok, list); code != http.StatusUnauthorized {
			t.Errorf("%s: %d %s, want 401", name, code, out)
		}
	}
	// Denied: out of bounds, or not the format.
	long := strings.Repeat("a", catalog.MaxPathBytes+1)
	for _, body := range []string{`{}`, `{"books":[{"library_id":0,"path":"A","until":"` + future + `"}]}`,
		`{"books":[{"library_id":1,"path":"","until":"` + future + `"}]}`, `{"books":[{"library_id":1,"path":"A","until":"tomorrow"}]}`,
		`{"books":[{"library_id":1,"path":"` + long + `","until":"` + future + `"}]}`, `{"books":[],"extra":1}`} {
		if code, _ := put(n.bridgeTok, body); code != http.StatusBadRequest {
			t.Errorf("%.80s: %d, want 400", body, code)
		}
	}
	var many strings.Builder
	many.WriteString(`{"books":[`)
	for i := range maxBridgeTranscripts + 1 {
		if i > 0 {
			many.WriteString(",")
		}
		fmt.Fprintf(&many, `{"library_id":%d,"path":"B%d","until":%q}`, n.lib.ID, i, future)
	}
	many.WriteString("]}")
	if code, out := put(n.bridgeTok, many.String()); code != http.StatusBadRequest {
		t.Errorf("too many: %d %s, want 400", code, out)
	}
	// Allowed.
	if code, out := put(n.bridgeTok, list); code != http.StatusNoContent {
		t.Fatalf("put: %d %s", code, out)
	}
	estimate := func(path string) map[string]json.RawMessage {
		t.Helper()
		return n.estimateAs(t, clientConsole, bridge.KindReadalong, path)
	}
	n.setNarration(t, true)
	got := estimate(mistbornBook)
	if want := fmt.Sprintf(`{"held":true,"until":%q}`, future); string(got["transcripts"]) != want || string(got["from_narration"]) != "true" {
		t.Errorf("held: transcripts %s from_narration %s, want %s and true", got["transcripts"], got["from_narration"], want)
	}
	got = estimate(cradleBook) // expired; its ebook the narration one
	if string(got["transcripts"]) != `{"held":false,"until":null}` || string(got["from_narration"]) != "true" ||
		!strings.Contains(string(got["ebook"]), `"source":"transcript"`) {
		t.Errorf("expired: %s %s %s", got["transcripts"], got["from_narration"], got["ebook"])
	}
	// Replaced whole: Mistborn's row gone.
	if code, out := put(n.bridgeTok, `{"books":[]}`); code != http.StatusNoContent {
		t.Fatalf("empty put: %d %s", code, out)
	}
	if got := estimate(mistbornBook); string(got["transcripts"]) != `{"held":false,"until":null}` {
		t.Errorf("absent: %s", got["transcripts"])
	}
	// The switch off: not from the narration; a Bridge without the feature: null.
	n.setNarration(t, false)
	if got := estimate(mistbornBook); string(got["from_narration"]) != "false" {
		t.Errorf("switch off: from_narration %s", got["from_narration"])
	}
	n.beatNarration(t, false)
	if got := estimate(mistbornBook); string(got["transcripts"]) != "null" || string(got["from_narration"]) != "false" {
		t.Errorf("no feature: %s %s", got["transcripts"], got["from_narration"])
	}
}

// TestNarrationGenerateEstimate: the generate estimate says a read-along from
// the narration follows a done run (readalong_follows) only while it would.
func TestNarrationGenerateEstimate(t *testing.T) {
	t.Parallel()
	n := newNarrationEnv(t)
	if _, est, body := n.estimate(t, n.adminTok, n.lib.ID, mistbornBook); est.ReadalongFollows {
		t.Fatalf("switch off: %s", body)
	}
	n.setNarration(t, true)
	if _, est, body := n.estimate(t, n.adminTok, n.lib.ID, mistbornBook); !est.ReadalongFollows {
		t.Fatalf("switch on: %s", body)
	}
	// An ebook added beside the audio that no scan has recorded yet: the run
	// reads it, so no read-along from the narration follows (server#698).
	writeMap(t, n.root, mistbornBook+"/Mistborn.epub", n.epub)
	if _, est, body := n.estimate(t, n.adminTok, n.lib.ID, mistbornBook); est.ReadalongFollows || est.Source != "ebook" {
		t.Fatalf("an ebook beside the audio: %s", body)
	}
	// The brief answer looks at no folder: by the index.
	if _, est, body := n.estimateQuery(t, n.adminTok, n.lib.ID, mistbornBook, "&brief=1"); !est.ReadalongFollows {
		t.Fatalf("brief: %s", body)
	}
}

// TestNarrationEstimateGate: a caller that doesn't see narration EPUBs (a
// 2.7.1 player) sees Cradle as a book with no ebook, so it is never told, or
// let queue, a read-along from the narration the book already has: both
// estimates answer false (and no transcripts) and the queue is 409 no_ebook,
// as for a caller naming no client; the console and a 2.8.0 player are.
func TestNarrationEstimateGate(t *testing.T) {
	t.Parallel()
	n := newNarrationEnv(t)
	n.setNarration(t, true)
	readalongEst := func(client string) map[string]json.RawMessage {
		t.Helper()
		return n.estimateAs(t, client, bridge.KindReadalong, cradleBook)
	}
	generateFollows := func(client string) string {
		t.Helper()
		return string(n.estimateAs(t, client, bridge.KindSidecars, cradleBook)["readalong_follows"])
	}
	queue := func(client string) (int, string) {
		t.Helper()
		return n.as(t, client, "POST", "/api/v1/admin/bridge/jobs", n.adminTok,
			fmt.Sprintf(`{"kind":"readalong.align","library_id":%d,"path":%q}`, n.lib.ID, cradleBook))
	}
	// Denied: the 2.7.1 player, and a caller naming no client.
	for _, client := range []string{clientOld, ""} {
		if got := readalongEst(client); string(got["from_narration"]) != "false" || string(got["ebook"]) != "null" ||
			string(got["readalong"]) != "null" || string(got["transcripts"]) != "null" {
			t.Errorf("%q: from_narration %s ebook %s readalong %s transcripts %s, want false and nulls",
				client, got["from_narration"], got["ebook"], got["readalong"], got["transcripts"])
		}
		if got := generateFollows(client); got != "false" {
			t.Errorf("%q: readalong_follows %s, want false", client, got)
		}
		if code, body := queue(client); code != http.StatusConflict || !strings.Contains(body, `"code":"no_ebook"`) {
			t.Errorf("%q: queue = %d %s, want 409 no_ebook", client, code, body)
		}
	}
	// Allowed: the console's estimates.
	if got := readalongEst(clientConsole); string(got["from_narration"]) != "true" {
		t.Errorf("console: from_narration %s, want true", got["from_narration"])
	}
	if got := generateFollows(clientConsole); got != "true" {
		t.Errorf("console: readalong_follows %s, want true", got)
	}
	// Allowed: the 2.8.0 player.
	if got := readalongEst(clientNew); string(got["from_narration"]) != "true" || !strings.Contains(string(got["ebook"]), `"source":"transcript"`) ||
		string(got["transcripts"]) == "null" {
		t.Errorf("2.8.0: from_narration %s ebook %s transcripts %s, want true, the narration EPUB and a report",
			got["from_narration"], got["ebook"], got["transcripts"])
	}
	if got := generateFollows(clientNew); got != "true" {
		t.Errorf("2.8.0: readalong_follows %s, want true", got)
	}
	if code, body := queue(clientNew); code != http.StatusCreated {
		t.Errorf("2.8.0: queue = %d %s, want 201", code, body)
	}
}

// TestLibraryNarrationSwitch: PATCH /admin/libraries/{id} sets the switch (the
// admin list and the answer carry it), refuses it on a podcasts library (400
// invalid_library_kind, at create too) and is the admin's alone (403).
func TestLibraryNarrationSwitch(t *testing.T) {
	t.Parallel()
	n := newNarrationEnv(t)
	route := fmt.Sprintf("/api/v1/admin/libraries/%d", n.lib.ID)
	// Denied: a listener.
	if code, _ := n.as(t, "", "PATCH", route, n.samTok, `{"readalong_from_narration":true}`); code != http.StatusForbidden {
		t.Fatalf("listener: %d, want 403", code)
	}
	code, body := n.as(t, clientConsole, "PATCH", route, n.adminTok, `{"readalong_from_narration":true}`)
	if code != http.StatusOK || !strings.Contains(body, `"readalong_from_narration":true`) {
		t.Fatalf("admin: %d %s", code, body)
	}
	if _, body := n.as(t, clientConsole, "GET", "/api/v1/admin/libraries", n.adminTok, ""); !strings.Contains(body, `"readalong_from_narration":true`) {
		t.Fatalf("list = %s", body)
	}
	// An edit that leaves it out keeps it.
	if code, body := n.as(t, clientConsole, "PATCH", route, n.adminTok, `{"scan_schedule":""}`); code != http.StatusOK ||
		!strings.Contains(body, `"readalong_from_narration":true`) {
		t.Fatalf("another edit: %d %s", code, body)
	}
	// The player's library wire never carries it.
	if _, body := n.as(t, clientNew, "GET", "/api/v1/libraries", n.samTok, ""); strings.Contains(body, "readalong_from_narration") {
		t.Fatalf("player libraries = %s", body)
	}
	shows, err := n.cat.CreateLibrary(context.Background(), catalog.Library{Name: "Shows", Root: t.TempDir(), Kind: catalog.KindPodcasts})
	if err != nil {
		t.Fatal(err)
	}
	if code, body := n.as(t, clientConsole, "PATCH", fmt.Sprintf("/api/v1/admin/libraries/%d", shows.ID), n.adminTok,
		`{"readalong_from_narration":true}`); code != http.StatusBadRequest || !strings.Contains(body, `"code":"invalid_library_kind"`) {
		t.Fatalf("podcasts: %d %s", code, body)
	}
	if code, body := n.as(t, clientConsole, "POST", "/api/v1/admin/libraries", n.adminTok,
		fmt.Sprintf(`{"name":"More shows","root":%q,"kind":"podcasts","readalong_from_narration":true}`, t.TempDir())); code != http.StatusBadRequest ||
		!strings.Contains(body, `"code":"invalid_library_kind"`) {
		t.Fatalf("podcasts at create: %d %s", code, body)
	}
	// A books library created with it on says so, as the PATCH's answer does.
	if code, body := n.as(t, clientConsole, "POST", "/api/v1/admin/libraries", n.adminTok,
		fmt.Sprintf(`{"name":"More books","root":%q,"readalong_from_narration":true}`, t.TempDir())); code != http.StatusCreated ||
		!strings.Contains(body, `"readalong_from_narration":true`) {
		t.Fatalf("books at create: %d %s", code, body)
	}
}
