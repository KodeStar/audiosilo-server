package api

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-meta/pkg/model"
	"github.com/kodestar/audiosilo-server/internal/auth"
	"github.com/kodestar/audiosilo-server/internal/bridge"
	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/catalog/catalogtest"
	"github.com/kodestar/audiosilo-server/internal/metadata"
	"github.com/kodestar/audiosilo-server/internal/names"
	"github.com/kodestar/audiosilo-server/internal/notify"
)

// Bridge Phase 1a: the sidecars.generate kind, the book's facts for a job, the
// heartbeat's estimates, the confirmation dialog's estimate and the job
// notifications.

// sidecarsEstimates is a heartbeat's estimates block: 900 s of ASR and 1.6
// dollars of agent per audio hour, 4 dollars per ebook.
const sidecarsEstimates = `{"sidecars":{"asr_seconds_per_audio_hour":900,"agent_usd_per_audio_hour":1.6,
	"agent_usd_per_ebook":4,"samples":12,"agent_backend":"claude","agent_ready":true,"subscription":true,
	"monthly_budget_usd":100,"month_spent_usd":12.3}}`

// beatWith sends a heartbeat offering both kinds, the env's library mapped as
// given, with estimates (a JSON object, "" for none).
func (b *bridgeEnv) beatWith(t *testing.T, mapped, writable bool, estimates string) {
	t.Helper()
	body := fmt.Sprintf(`{"version":"0.2.0","kinds":["bridge.verify","sidecars.generate"],
		"libraries":[{"library_id":%d,"mount_path":"/media/books","mapped":%t,"writable":%t}]`, b.lib.ID, mapped, writable)
	if estimates != "" {
		body += `,"estimates":` + estimates
	}
	resp, out := b.do(t, "PUT", "/api/v1/bridge/status", b.bridgeTok, body+"}")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", resp.StatusCode, out)
	}
}

func (b *bridgeEnv) queueSidecars(t *testing.T, libID int64, path, params string) (*http.Response, string) {
	t.Helper()
	return b.do(t, "POST", "/api/v1/admin/bridge/jobs", b.adminTok,
		fmt.Sprintf(`{"kind":"sidecars.generate","library_id":%d,"path":%q,"params":%s}`, libID, path, params))
}

func TestBridgeSidecarsQueue(t *testing.T) {
	t.Parallel()
	b := newBridgeEnv(t)
	b.beatWith(t, true, true, "")
	_, body := b.do(t, "GET", "/api/v1/server", b.userTok, "")
	var info struct {
		Bridge *bridgeInfo `json:"bridge"`
	}
	decodeInto(t, body, &info)
	if info.Bridge == nil || !slices.Equal(info.Bridge.Features, []string{"bridge", "sidecars"}) {
		t.Fatalf("features = %s", body)
	}
	resp, body := b.queueSidecars(t, b.lib.ID, mistbornBook, `{}`)
	var job bridge.Job
	decodeInto(t, body, &job)
	if resp.StatusCode != http.StatusCreated || job.Kind != bridge.KindSidecars || string(job.Params) != `{"source":"auto","contribute":"local"}` {
		t.Fatalf("queue: %d %s", resp.StatusCode, body)
	}
	for name, c := range map[string]struct {
		body string
		want int
	}{
		"no path":       {fmt.Sprintf(`{"kind":"sidecars.generate","library_id":%d}`, b.lib.ID), http.StatusBadRequest},
		"bad params":    {fmt.Sprintf(`{"kind":"sidecars.generate","library_id":%d,"path":%q,"params":{"source":"tape"}}`, b.lib.ID, cradleBook), http.StatusBadRequest},
		"unknown param": {fmt.Sprintf(`{"kind":"sidecars.generate","library_id":%d,"path":%q,"params":{"x":1}}`, b.lib.ID, cradleBook), http.StatusBadRequest},
		"no such book":  {fmt.Sprintf(`{"kind":"sidecars.generate","library_id":%d,"path":"Nobody/Nothing"}`, b.lib.ID), http.StatusNotFound},
	} {
		if resp, out := b.do(t, "POST", "/api/v1/admin/bridge/jobs", b.adminTok, c.body); resp.StatusCode != c.want {
			t.Errorf("%s: %d %s, want %d", name, resp.StatusCode, out, c.want)
		}
	}
	// Denied: a library the Bridge can't write to.
	b.beatWith(t, true, false, "")
	resp, body = b.queueSidecars(t, b.lib.ID, cradleBook, `{}`)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(body, `"library_not_writable"`) {
		t.Fatalf("read-only library: %d %s, want 409 library_not_writable", resp.StatusCode, body)
	}
	// bridge.verify still works there.
	if resp, body := b.do(t, "POST", "/api/v1/admin/bridge/jobs", b.adminTok,
		fmt.Sprintf(`{"kind":"bridge.verify","library_id":%d,"path":%q}`, b.lib.ID, cradleBook)); resp.StatusCode != http.StatusCreated {
		t.Fatalf("verify on a read-only library: %d %s", resp.StatusCode, body)
	}
}

// Contributing (contribute "issue") is queued only for a Bridge whose estimates
// say it can (409 cannot_contribute otherwise, also when it sent none), and the
// estimate carries what the dialog needs to offer it: can_contribute, and
// figures (false while the Bridge has sent none, so agent_ready false reads as
// unknown, not "not ready"). A book that isn't indexed is 404 book_not_found
// on both routes, which the console words.
func TestBridgeSidecarsContribute(t *testing.T) {
	t.Parallel()
	b := newBridgeEnv(t)
	issue := `{"contribute":"issue"}`
	// Denied: contributing needs the contributions module (Phase 2b), checked
	// before the Bridge's answer; a local run doesn't.
	resp, body := b.queueSidecars(t, b.lib.ID, mistbornBook, issue)
	wantCode(t, "module off", resp, body, http.StatusNotFound, "module_off")
	setModule(t, b.testEnv, b.adminTok, true)
	for name, est := range map[string]string{"no estimates": "", "can't": sidecarsEstimates} {
		b.beatWith(t, true, true, est)
		resp, body := b.queueSidecars(t, b.lib.ID, mistbornBook, issue)
		if resp.StatusCode != http.StatusConflict || !strings.Contains(body, `"code":"cannot_contribute"`) {
			t.Fatalf("denied (%s): %d %s, want 409 cannot_contribute", name, resp.StatusCode, body)
		}
		_, est, body := b.estimate(t, b.adminTok, b.lib.ID, mistbornBook)
		if est.CanContribute || !strings.Contains(body, `"can_contribute":false`) || est.Figures != (name != "no estimates") {
			t.Fatalf("estimate (%s): %s", name, body)
		}
	}
	can := strings.Replace(sidecarsEstimates, `"subscription":true`, `"subscription":true,"can_contribute":true`, 1)
	b.beatWith(t, true, true, can)
	if _, est, body := b.estimate(t, b.adminTok, b.lib.ID, mistbornBook); !est.CanContribute || !est.Figures || !est.AgentReady {
		t.Fatalf("estimate (can): %s", body)
	}
	if resp, body := b.queueSidecars(t, b.lib.ID, mistbornBook, issue); resp.StatusCode != http.StatusCreated {
		t.Fatalf("allowed: %d %s", resp.StatusCode, body)
	}
	// A can_contribute of the wrong type drops the block, never the heartbeat.
	b.beatWith(t, true, true, `{"sidecars":{"can_contribute":"yes"}}`)
	if _, est, body := b.estimate(t, b.adminTok, b.lib.ID, mistbornBook); est.CanContribute || est.Figures {
		t.Fatalf("estimate (bad block): %s", body)
	}

	for name, resp := range map[string]func() (*http.Response, string){
		"queue": func() (*http.Response, string) { return b.queueSidecars(t, b.lib.ID, "Nobody/Nothing", `{}`) },
		"estimate": func() (*http.Response, string) {
			resp, _, body := b.estimate(t, b.adminTok, b.lib.ID, "Nobody/Nothing")
			return resp, body
		},
	} {
		if r, body := resp(); r.StatusCode != http.StatusNotFound || !strings.Contains(body, `"code":"book_not_found"`) {
			t.Errorf("%s of an unknown book: %d %s, want 404 book_not_found", name, r.StatusCode, body)
		}
	}
}

// The book's facts ride on GET /bridge/libraries/{id}/book only when a path was
// asked for.
func TestBridgeBookFacts(t *testing.T) {
	t.Parallel()
	b := newBridgeEnv(t)
	resp, body := b.do(t, "GET", fmt.Sprintf("/api/v1/bridge/libraries/%d/book?path=%s", b.lib.ID, url.QueryEscape(mistbornBook)), b.bridgeTok, "")
	var out struct {
		Book *bridgeBook `json:"book"`
	}
	decodeInto(t, body, &out)
	book, err := b.cat.GetBookByPath(context.Background(), b.lib.ID, mistbornBook)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || out.Book == nil || out.Book.Title != book.Title || out.Book.Duration != book.Duration ||
		!slices.Equal(out.Book.Authors, orEmpty(names.Split(book.Author))) || out.Book.Narrators == nil || out.Book.WorkID != "" {
		t.Fatalf("book facts: %d %s", resp.StatusCode, body)
	}
	resp, body = b.do(t, "GET", fmt.Sprintf("/api/v1/bridge/libraries/%d/book", b.lib.ID), b.bridgeTok, "")
	if resp.StatusCode != http.StatusOK || strings.Contains(body, `"book"`) {
		t.Fatalf("the sample carries a book block: %d %s", resp.StatusCode, body)
	}
}

// The Bridge's book read caps its path first (server#291): one byte over
// catalog.MaxPathBytes is 400 "path is too long" even on an unknown library
// (not its 404); a path at the cap gets the route's ordinary answer.
func TestBridgeBookPathCap(t *testing.T) {
	t.Parallel()
	b := newBridgeEnv(t)
	atCap := "Long/" + strings.Repeat("a", catalog.MaxPathBytes-len("Long/"))
	get := func(lib int64, p string) (*http.Response, string) {
		return b.do(t, "GET", fmt.Sprintf("/api/v1/bridge/libraries/%d/book?path=%s", lib, url.QueryEscape(p)), b.bridgeTok, "")
	}
	for _, lib := range []int64{b.lib.ID, 999999} {
		if resp, body := get(lib, atCap+"b"); resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "path is too long") {
			t.Fatalf("library %d, over the cap: %d %s, want 400", lib, resp.StatusCode, body)
		}
	}
	if resp, body := get(b.lib.ID, atCap); resp.StatusCode != http.StatusNotFound || !strings.Contains(body, `"code":"no_book"`) {
		t.Fatalf("at the cap: %d %s, want 404 no_book", resp.StatusCode, body)
	}
}

// server#359: the routes that take a path outside pathInScope and had no cap
// check it first. Denied: one byte over catalog.MaxPathBytes is 400 "path is
// too long" on the Bridge's rescan (path and from), a job's queue and estimate,
// the jobs and sessions ?path= filters and the Bridge's enrichment (not its
// invalid_request), on the fixture library and on an unknown one. Allowed: a
// path at the cap gets each route's ordinary answer (a rescan's path and from
// both at it too).
func TestBridgeRoutesPathCap(t *testing.T) {
	t.Parallel()
	b := newBridgeEnv(t)
	atCap := "Long/" + strings.Repeat("a", catalog.MaxPathBytes-len("Long/"))
	over := atCap + "b"
	type route struct {
		name, method, tok string
		url, body         func(lib int64, p string) string
		ok                int // the at-cap answer on the fixture library
	}
	q := url.QueryEscape
	routes := []route{
		{"rescan path", "POST", b.bridgeTok,
			func(int64, string) string { return "/api/v1/bridge/rescan" },
			func(lib int64, p string) string { return fmt.Sprintf(`{"library_id":%d,"path":%q}`, lib, p) },
			http.StatusNotFound},
		{"rescan from", "POST", b.bridgeTok,
			func(int64, string) string { return "/api/v1/bridge/rescan" },
			func(lib int64, p string) string {
				return fmt.Sprintf(`{"library_id":%d,"path":"Book","from":%q}`, lib, p)
			},
			http.StatusNotFound},
		{"rescan path and from", "POST", b.bridgeTok,
			func(int64, string) string { return "/api/v1/bridge/rescan" },
			func(lib int64, p string) string {
				// from as long as path: both at the cap fit the body.
				return fmt.Sprintf(`{"library_id":%d,"path":%q,"from":%q}`, lib, p, "Z"+p[1:])
			},
			http.StatusNotFound},
		{"queue", "POST", b.adminTok,
			func(int64, string) string { return "/api/v1/admin/bridge/jobs" },
			func(lib int64, p string) string {
				return fmt.Sprintf(`{"kind":%q,"library_id":%d,"path":%q}`, bridge.KindVerify, lib, p)
			},
			http.StatusNotFound},
		{"estimate", "GET", b.adminTok,
			func(lib int64, p string) string {
				return fmt.Sprintf("/api/v1/admin/bridge/estimate?library_id=%d&path=%s", lib, q(p))
			},
			func(int64, string) string { return "" }, http.StatusNotFound},
		{"jobs filter", "GET", b.adminTok,
			func(lib int64, p string) string {
				return fmt.Sprintf("/api/v1/admin/bridge/jobs?library_id=%d&path=%s", lib, q(p))
			},
			func(int64, string) string { return "" }, http.StatusOK},
		{"sessions filter", "GET", b.adminTok,
			func(lib int64, p string) string {
				return fmt.Sprintf("/api/v1/admin/sessions?library_id=%d&path=%s", lib, q(p))
			},
			func(int64, string) string { return "" }, http.StatusOK},
		{"enrichment", "PUT", b.bridgeTok,
			func(lib int64, p string) string {
				return fmt.Sprintf("/api/v1/bridge/libraries/%d/enrichment?path=%s", lib, q(p))
			},
			func(int64, string) string { return `{"asin":"B00FLIJJSY"}` }, http.StatusNotFound},
	}
	for _, rt := range routes {
		for _, lib := range []int64{b.lib.ID, 999999} {
			resp, body := b.do(t, rt.method, rt.url(lib, over), rt.tok, rt.body(lib, over))
			if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "path is too long") {
				t.Errorf("%s over the cap, library %d: %d %s, want 400 path is too long", rt.name, lib, resp.StatusCode, body)
			}
		}
		resp, body := b.do(t, rt.method, rt.url(b.lib.ID, atCap), rt.tok, rt.body(b.lib.ID, atCap))
		if resp.StatusCode != rt.ok || strings.Contains(body, "path is too long") {
			t.Errorf("%s at the cap: %d %s, want %d", rt.name, resp.StatusCode, body, rt.ok)
		}
	}
}

// The work id is the metadata cache's: none before the book is looked up (no
// upstream call from the Bridge's route), then the cached one.
func TestBridgeBookFactsWorkID(t *testing.T) {
	t.Parallel()
	b := newBridgeEnvOn(t, newMetaEnv(t, true, 0))
	ctx := context.Background()
	libID := b.lib.ID
	book := &catalog.Book{LibraryID: libID, RelPath: "Andy Weir/The Martian", Title: "The Martian", Author: "Andy Weir; Someone Else",
		Narrator: "R. C. Bray", Series: "Mars", SeriesIndex: 1, SeriesIndexEnd: 3, ASIN: "B00FLIJJSY", Duration: 38040.5, AddedAt: "2020-01-01"}
	if _, err := b.cat.UpsertBook(ctx, book); err != nil {
		t.Fatal(err)
	}
	facts := func() bridgeBook {
		t.Helper()
		resp, body := b.do(t, "GET", fmt.Sprintf("/api/v1/bridge/libraries/%d/book?path=%s", libID, url.QueryEscape(book.RelPath)), b.bridgeTok, "")
		var out struct{ Book bridgeBook }
		decodeInto(t, body, &out)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("book: %d %s", resp.StatusCode, body)
		}
		return out.Book
	}
	got := facts()
	if got.WorkID != "" || got.SeriesIndex != "1-3" || got.Series != "Mars" || got.ASIN != "B00FLIJJSY" || got.Duration != 38040.5 ||
		!slices.Equal(got.Authors, []string{"Andy Weir", "Someone Else"}) || !slices.Equal(got.Narrators, []string{"R. C. Bray"}) {
		t.Fatalf("before a lookup = %+v", got)
	}
	if resp, body := b.do(t, "GET", bookURL(libID, "meta", book.RelPath), b.adminTok, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("meta: %d %s", resp.StatusCode, body)
	}
	if got := facts(); got.WorkID != "the-martian" {
		t.Fatalf("after a lookup = %+v", got)
	}
}

// The heartbeat's estimates are bounded (an unknown key ignored) and shown on
// GET /admin/bridge.
func TestBridgeHeartbeatEstimates(t *testing.T) {
	t.Parallel()
	b := newBridgeEnv(t)
	b.beatWith(t, true, true, `{"sidecars":{"asr_seconds_per_audio_hour":900,"agent_usd_per_audio_hour":null,"later_field":1},"podcasts":{}}`)
	_, body := b.do(t, "GET", "/api/v1/admin/bridge", b.adminTok, "")
	var st adminBridge
	decodeInto(t, body, &st)
	if st.Estimates == nil || st.Estimates.Sidecars == nil || st.Estimates.Sidecars.ASRSecondsPerAudioHour != 900 ||
		st.Estimates.Sidecars.AgentUSDPerAudioHour != nil || !strings.Contains(body, `"agent_usd_per_audio_hour":null`) {
		t.Fatalf("admin bridge estimates: %s", body)
	}
	// A figure out of bounds or of the wrong type drops the block, never the
	// heartbeat (a refused heartbeat would take the Bridge offline).
	for _, bad := range []string{`{"sidecars":{"samples":-1}}`, `{"sidecars":{"asr_seconds_per_audio_hour":"fast"}}`} {
		resp, out := b.do(t, "PUT", "/api/v1/bridge/status", b.bridgeTok, `{"version":"0.2.0","kinds":["bridge.verify"],"estimates":`+bad+`}`)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("estimates %s: %d %s, want 200", bad, resp.StatusCode, out)
		}
		_, body := b.do(t, "GET", "/api/v1/admin/bridge", b.adminTok, "")
		if strings.Contains(body, `"sidecars"`) {
			t.Fatalf("estimates %s kept: %s", bad, body)
		}
	}
	// None sent: none shown.
	b.beat(t, bridge.KindVerify)
	if _, body := b.do(t, "GET", "/api/v1/admin/bridge", b.adminTok, ""); strings.Contains(body, `"estimates"`) {
		t.Fatalf("estimates without any sent: %s", body)
	}
}

func (b *bridgeEnv) estimate(t *testing.T, tok string, libID int64, path string) (*http.Response, bridgeEstimate, string) {
	t.Helper()
	return b.estimateQuery(t, tok, libID, path, "")
}

// briefEstimate is the estimate with brief=1 (the book card's, a series batch's).
func (b *bridgeEnv) briefEstimate(t *testing.T, libID int64, path string) bridgeEstimate {
	t.Helper()
	resp, est, body := b.estimateQuery(t, b.adminTok, libID, path, "&brief=1")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("brief estimate: %d %s", resp.StatusCode, body)
	}
	return est
}

func (b *bridgeEnv) estimateQuery(t *testing.T, tok string, libID int64, path, extra string) (*http.Response, bridgeEstimate, string) {
	t.Helper()
	resp, body := b.do(t, "GET", fmt.Sprintf("/api/v1/admin/bridge/estimate?library_id=%d&path=%s&kind=sidecars.generate%s", libID, url.QueryEscape(path), extra), tok, "")
	var out bridgeEstimate
	if resp.StatusCode == http.StatusOK {
		decodeInto(t, body, &out)
	}
	return resp, out, body
}

// testEpub is the smallest epub the Bridge reads, or with broken one it can't
// (no META-INF/container.xml).
func testEpub(t *testing.T, broken bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	names := []string{"mimetype", "content.opf"}
	if !broken {
		names = append(names, "META-INF/container.xml")
	}
	for _, name := range names {
		if _, err := zw.Create(name); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// An ebook beside the audio makes the run read it (no ASR, the per-ebook cost);
// the open job is part of the answer; the route is the admin's.
func TestBridgeEstimateEbookAndAccess(t *testing.T) {
	t.Parallel()
	b := newBridgeEnv(t)
	root := copyFixtures(t, "Brandon Sanderson/Mistborn/01 - The Final Empire.m4b", cradlePart)
	epub := filepath.Join(root, "Brandon Sanderson", "Mistborn", "Mistborn.epub")
	if err := os.WriteFile(epub, testEpub(t, false), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.ExecContext(context.Background(), `UPDATE libraries SET root = ? WHERE id = ?`, root, b.lib.ID); err != nil {
		t.Fatal(err)
	}
	b.beatWith(t, true, true, sidecarsEstimates)

	resp, est, body := b.estimate(t, b.adminTok, b.lib.ID, mistbornBook)
	if resp.StatusCode != http.StatusOK || est.Source != bridge.SourceEbook || est.Ebook != mistbornBook+"/Mistborn.epub" ||
		est.ASRHours != 0 || est.AgentCostUSD == nil || *est.AgentCostUSD != 4 || !est.Writable || !est.Subscription || !est.AgentReady ||
		est.Has.Community.Recaps || est.Has.Local.Recaps || est.Earlier == nil || len(est.Earlier) != 0 || est.OpenJob != nil ||
		strings.Contains(body, `"open_job"`) {
		t.Fatalf("ebook estimate: %d %s", resp.StatusCode, body)
	}
	// An epub the Bridge can't read makes the run read the audio.
	if err := os.WriteFile(epub, testEpub(t, true), 0o644); err != nil {
		t.Fatal(err)
	}
	resp, est, body = b.estimate(t, b.adminTok, b.lib.ID, mistbornBook)
	if resp.StatusCode != http.StatusOK || est.Source != bridge.SourceAudio || est.Ebook != "" {
		t.Fatalf("unreadable epub estimate: %d %s", resp.StatusCode, body)
	}
	// Audio of unknown length (an index with no duration): no estimate, never a
	// free run.
	if _, err := b.db.ExecContext(context.Background(), `UPDATE books SET duration = 0 WHERE library_id = ? AND rel_path = ?`,
		b.lib.ID, cradleBook); err != nil {
		t.Fatal(err)
	}
	resp, est, body = b.estimate(t, b.adminTok, b.lib.ID, cradleBook)
	if resp.StatusCode != http.StatusOK || est.Source != bridge.SourceAudio || est.Ebook != "" || strings.Contains(body, `"ebook"`) ||
		est.ASRHours != 0 || est.AgentCostUSD != nil || !strings.Contains(body, `"agent_cost_usd":null`) {
		t.Fatalf("audio of unknown length: %d %s", resp.StatusCode, body)
	}
	// Audio: the ASR hours and the per-hour cost from the book's duration.
	if _, err := b.db.ExecContext(context.Background(), `UPDATE books SET duration = 36000 WHERE library_id = ? AND rel_path IN (?, ?)`,
		b.lib.ID, cradleBook, mistbornBook); err != nil {
		t.Fatal(err)
	}
	resp, est, body = b.estimate(t, b.adminTok, b.lib.ID, cradleBook)
	if resp.StatusCode != http.StatusOK || est.Source != bridge.SourceAudio || est.DurationSeconds != 36000 ||
		est.ASRHours != 2.5 || est.AgentCostUSD == nil || *est.AgentCostUSD != 16 {
		t.Fatalf("audio estimate: %d %s", resp.StatusCode, body)
	}

	if resp, body := b.queueSidecars(t, b.lib.ID, mistbornBook, `{"source":"ebook"}`); resp.StatusCode != http.StatusCreated {
		t.Fatalf("queue: %d %s", resp.StatusCode, body)
	}
	if _, est, body := b.estimate(t, b.adminTok, b.lib.ID, mistbornBook); est.OpenJob == nil || est.OpenJob.Kind != bridge.KindSidecars {
		t.Fatalf("open job: %s", body)
	}
	// brief=1 never looks into the folder: the audio's figures, no ebook; the
	// open job and the Bridge's state are still there.
	if est := b.briefEstimate(t, b.lib.ID, mistbornBook); est.Source != bridge.SourceAudio || est.Ebook != "" ||
		est.AgentCostUSD == nil || *est.AgentCostUSD == 4 || // the per-hour figure, not the ebook's
		est.OpenJob == nil || !est.Writable || !est.AgentReady || est.Earlier == nil {
		t.Fatalf("brief estimate = %+v", est)
	}
	// Allowed: an admin's API key. Denied: a user (403), the bridge token (401).
	if resp, _, body := b.estimate(t, b.adminKey, b.lib.ID, mistbornBook); resp.StatusCode != http.StatusOK {
		t.Fatalf("api key: %d %s", resp.StatusCode, body)
	}
	if resp, _, _ := b.estimate(t, b.userTok, b.lib.ID, mistbornBook); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("user: %d, want 403", resp.StatusCode)
	}
	if resp, _, _ := b.estimate(t, b.bridgeTok, b.lib.ID, mistbornBook); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bridge token: %d, want 401", resp.StatusCode)
	}
	for name, c := range map[string]struct {
		query string
		want  int
	}{
		"unknown book":    {fmt.Sprintf("library_id=%d&path=Nobody", b.lib.ID), http.StatusNotFound},
		"hidden path":     {fmt.Sprintf("library_id=%d&path=%s", b.lib.ID, url.QueryEscape(mistbornBook+"/.audiosilo")), http.StatusNotFound},
		"unknown library": {fmt.Sprintf("library_id=9%d&path=x", b.lib.ID), http.StatusNotFound},
		"no path":         {fmt.Sprintf("library_id=%d", b.lib.ID), http.StatusBadRequest},
		"no library":      {"path=x", http.StatusBadRequest},
		"other kind":      {fmt.Sprintf("library_id=%d&path=%s&kind=bridge.verify", b.lib.ID, url.QueryEscape(mistbornBook)), http.StatusBadRequest},
	} {
		if resp, body := b.do(t, "GET", "/api/v1/admin/bridge/estimate?"+c.query, b.adminTok, ""); resp.StatusCode != c.want {
			t.Errorf("%s: %d %s, want %d", name, resp.StatusCode, body, c.want)
		}
	}
	// A Bridge that doesn't run the kind.
	b.beat(t, bridge.KindVerify)
	if resp, _, body := b.estimate(t, b.adminTok, b.lib.ID, mistbornBook); resp.StatusCode != http.StatusConflict || !strings.Contains(body, "kind_unavailable") {
		t.Fatalf("kind unavailable: %d %s", resp.StatusCode, body)
	}
}

// What a book already has (community from its /meta enrichment, local from its
// attachments) and the earlier books of its series without recaps, in reading
// order: a book with community recaps (cached) or generated ones is left out.
func TestBridgeEstimateHasAndEarlier(t *testing.T) {
	t.Parallel()
	b := newBridgeEnvOn(t, newMetaEnv(t, true, 0))
	ctx := context.Background()
	lib, err := b.cat.CreateLibrary(ctx, catalog.Library{Name: "Series", Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, bk := range []catalog.Book{
		{RelPath: "Mars/1", Series: "Mars", SeriesIndex: 1, ASIN: "B00FLIJJSY"}, // community recaps, once cached
		{RelPath: "Mars/0.5", Series: "mars!", SeriesIndex: 0.5, ASIN: "B0UNCACHED"},
		{RelPath: "Mars/2", Series: "Mars", SeriesIndex: 2},
		{RelPath: "Mars/3", Series: "Mars", SeriesIndex: 3, Duration: 36000},
		{RelPath: "Mars/4", Series: "Mars", SeriesIndex: 4, ASIN: "B00FLIJJSY", Duration: 36000},
		{RelPath: "Mars/5", Series: "Mars", SeriesIndex: 5},
	} {
		bk.LibraryID, bk.Title, bk.AddedAt = lib.ID, "Book "+bk.RelPath, "2020-01-01"
		if _, err := b.cat.UpsertBook(ctx, &bk); err != nil {
			t.Fatal(err)
		}
	}
	mark := &model.Characters{Characters: []model.Character{{ID: "mark", Name: "Mark"}}}
	if err := b.cat.SetAttachments(ctx, lib.ID, map[string]catalog.AttachmentsReading{
		"Mars/2": {Sig: "r", Files: metadata.AttachmentFiles{Recaps: &model.Recaps{Recaps: []model.Recap{{Text: "So far."}}}}},
		"Mars/4": {Sig: "c", Files: metadata.AttachmentFiles{Characters: mark}},
		// Characters alone are no recaps: still offered.
		"Mars/3": {Sig: "c", Files: metadata.AttachmentFiles{Characters: mark}},
	}); err != nil {
		t.Fatal(err)
	}
	b.beatWith(t, true, true, sidecarsEstimates)
	earlier := func(est bridgeEstimate) []string {
		var out []string
		for _, e := range est.Earlier {
			out = append(out, e.Path+"@"+e.SeriesIndex)
		}
		return out
	}
	// Mars/4's own lookup finds its work, which then has characters and recaps.
	resp, est, body := b.estimate(t, b.adminTok, lib.ID, "Mars/4")
	if resp.StatusCode != http.StatusOK || !est.Has.Community.Characters || !est.Has.Community.Recaps || est.Has.CommunityUnknown ||
		!est.Has.Local.Characters || est.Has.Local.Recaps || est.Writable || est.Source != bridge.SourceAudio || est.ASRHours != 2.5 ||
		est.AgentCostUSD == nil || *est.AgentCostUSD != 16 {
		t.Fatalf("estimate: %d %s", resp.StatusCode, body)
	}
	// The earlier books are asked about too (one bounded batch, whatever was
	// cached before): Mars/1 and Mars/0.5 match a work with recaps, so they are
	// left out, never looked up or not; Mars/2 has generated recaps; Mars/3 has no
	// identifier and generated characters only, so it is offered, with its cost.
	if got, want := earlier(est), []string{"Mars/3@3"}; !slices.Equal(got, want) {
		t.Fatalf("earlier = %v, want %v (%s)", got, want, body)
	}
	if e := est.Earlier[0]; e.ASRHours != 2.5 || e.AgentCostUSD == nil || *e.AgentCostUSD != 16 {
		t.Fatalf("the earlier book's cost = %+v", e)
	}
	if _, est, body := b.estimate(t, b.adminTok, lib.ID, "Mars/0.5"); len(est.Earlier) != 0 {
		t.Fatalf("the first book: %s", body)
	}
	// brief=1 skips the series: no earlier books, but the same has.
	if brief := b.briefEstimate(t, lib.ID, "Mars/4"); brief.Earlier == nil || len(brief.Earlier) != 0 || brief.Has != est.Has {
		t.Fatalf("brief = %+v, want no earlier books and has %+v", brief, est.Has)
	}
}

// A long series offers the nearest earlier books (the ones a book's recaps build
// on), still in reading order, each with what it costs.
func TestBridgeEstimateEarlierNearest(t *testing.T) {
	t.Parallel()
	b := newBridgeEnv(t)
	ctx := context.Background()
	lib, err := b.cat.CreateLibrary(ctx, catalog.Library{Name: "Long", Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 14; i++ {
		bk := catalog.Book{LibraryID: lib.ID, RelPath: fmt.Sprintf("Saga/%02d", i), Title: fmt.Sprintf("Book %d", i),
			Series: "Saga", SeriesIndex: float64(i), Duration: 3600, AddedAt: "2020-01-01"}
		if _, err := b.cat.UpsertBook(ctx, &bk); err != nil {
			t.Fatal(err)
		}
	}
	b.beatWith(t, true, true, sidecarsEstimates)
	_, est, body := b.estimate(t, b.adminTok, lib.ID, "Saga/14")
	var got []string
	for _, e := range est.Earlier {
		got = append(got, e.SeriesIndex)
		if e.ASRHours != 0.25 || e.AgentCostUSD == nil || *e.AgentCostUSD != 1.6 {
			t.Fatalf("earlier %s costs %+v (%s)", e.Path, e, body)
		}
	}
	if want := []string{"4", "5", "6", "7", "8", "9", "10", "11", "12", "13"}; !slices.Equal(got, want) {
		t.Fatalf("earlier = %v, want %v", got, want)
	}
}

// The community can't be asked (its lookup fails): the estimate says so
// (community_unknown) rather than reading it as "none", and an earlier book it
// couldn't ask about isn't offered on a guess; a book with no identifier has
// nothing to ask about.
func TestBridgeEstimateCommunityUnknown(t *testing.T) {
	t.Parallel()
	b := newBridgeEnvOn(t, newMetaEnv(t, true, http.StatusServiceUnavailable))
	ctx := context.Background()
	lib, err := b.cat.CreateLibrary(ctx, catalog.Library{Name: "Series", Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, bk := range []catalog.Book{
		{RelPath: "S/1", Series: "S", SeriesIndex: 1, ASIN: "B0DOWN0001"},
		{RelPath: "S/2", Series: "S", SeriesIndex: 2},
		{RelPath: "S/3", Series: "S", SeriesIndex: 3, ASIN: "B0DOWN0003"},
	} {
		bk.LibraryID, bk.Title, bk.AddedAt = lib.ID, bk.RelPath, "2020-01-01"
		if _, err := b.cat.UpsertBook(ctx, &bk); err != nil {
			t.Fatal(err)
		}
	}
	b.beatWith(t, true, true, sidecarsEstimates)
	if brief := b.briefEstimate(t, lib.ID, "S/3"); !brief.Has.CommunityUnknown || brief.Has.Community.Recaps {
		t.Fatalf("brief during an outage = %+v, want community unknown", brief.Has)
	}
	_, est, body := b.estimate(t, b.adminTok, lib.ID, "S/3")
	if len(est.Earlier) != 1 || est.Earlier[0].Path != "S/2" || !strings.Contains(body, `"community_unknown":true`) {
		t.Fatalf("estimate during an outage: %s", body)
	}
	// The series says which couldn't be checked; no description is known for them.
	if got, want := seriesStates(est), []string{"S/1=unknown", "S/2=missing", "S/3=unknown*"}; !slices.Equal(got, want) {
		t.Fatalf("series during an outage = %v, want %v", got, want)
	}
	if d := est.Series.block.Books[0].Description; d != nil {
		t.Fatalf("S/1's description during an outage = %v, want not known", *d)
	}
	if brief := b.briefEstimate(t, lib.ID, "S/2"); brief.Has.CommunityUnknown {
		t.Fatalf("a book with no identifier = %+v, want known", brief.Has)
	}
}

// seriesStates is the estimate's series block as "path=state" (recaps_from
// after a colon, "*" for the current book), in its order.
func seriesStates(est bridgeEstimate) []string {
	var out []string
	for _, b := range est.Series.block.Books {
		s := b.Path + "=" + b.State
		if b.RecapsFrom != "" {
			s += ":" + b.RecapsFrom
		}
		if b.Current {
			s += "*"
		}
		out = append(out, s)
	}
	return out
}

// The full estimate lists the book's series around it with each book's state
// (server#638): done from generated or community recaps, an open generate job
// queued, generating or parked (waiting), missing for none, a job being
// cancelled or one that failed included; earlier holds only the missing books
// before it, never one with an open job; a book of the series in another
// library is never listed; has.files counts a summary-only recaps.json
// (server#616), which has.local doesn't; brief carries no series, a book in no
// numbered series a null one.
func TestBridgeEstimateSeries(t *testing.T) {
	t.Parallel()
	b := newBridgeEnvOn(t, newMetaEnv(t, true, 0))
	ctx := context.Background()
	other, err := b.cat.CreateLibrary(ctx, catalog.Library{Name: "Elsewhere", Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, bk := range []catalog.Book{
		{LibraryID: b.lib.ID, RelPath: "Saga/1", SeriesIndex: 1, ASIN: "B00FLIJJSY"}, // community recaps
		{LibraryID: b.lib.ID, RelPath: "Saga/2", SeriesIndex: 2},
		{LibraryID: b.lib.ID, RelPath: "Saga/3", SeriesIndex: 3},
		{LibraryID: b.lib.ID, RelPath: "Saga/4", SeriesIndex: 4},
		{LibraryID: b.lib.ID, RelPath: "Saga/5", SeriesIndex: 5},
		{LibraryID: b.lib.ID, RelPath: "Saga/6", SeriesIndex: 6},
		{LibraryID: b.lib.ID, RelPath: "Saga/7", SeriesIndex: 7},
		{LibraryID: b.lib.ID, RelPath: "Saga/8", SeriesIndex: 8, Duration: 7200},
		{LibraryID: b.lib.ID, RelPath: "Saga/9", SeriesIndex: 9, Duration: 3600},
		{LibraryID: other.ID, RelPath: "Saga/7.5", SeriesIndex: 7.5}, // another library: never listed
		{LibraryID: b.lib.ID, RelPath: "Loose"},
	} {
		if bk.SeriesIndex > 0 {
			bk.Series = "Saga"
		}
		bk.Title, bk.AddedAt = "Book "+bk.RelPath, "2020-01-01"
		if _, err := b.cat.UpsertBook(ctx, &bk); err != nil {
			t.Fatal(err)
		}
	}
	recapsSig := metadata.AttachmentRecaps + ":1:1"
	if err := b.cat.SetAttachments(ctx, b.lib.ID, map[string]catalog.AttachmentsReading{
		"Saga/2": {Sig: recapsSig, Files: metadata.AttachmentFiles{Recaps: &model.Recaps{Recaps: []model.Recap{{Text: "So far."}}}}},
		// A hand-placed summary alone: no recap list, but a file a run rewrites.
		"Saga/8": {Sig: recapsSig, Files: metadata.AttachmentFiles{Recaps: &model.Recaps{InShort: "Short."}}},
	}); err != nil {
		t.Fatal(err)
	}
	b.beatWith(t, true, true, sidecarsEstimates)
	queue := func(path string) bridge.Job {
		t.Helper()
		resp, body := b.queueSidecars(t, b.lib.ID, path, `{}`)
		if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
			t.Fatalf("queue %s: %d %s", path, resp.StatusCode, body)
		}
		var out bridge.Job
		decodeInto(t, body, &out)
		return out
	}
	report := func(j bridge.Job, body string) {
		t.Helper()
		if resp, out := b.do(t, "PATCH", fmt.Sprintf("/api/v1/bridge/jobs/%d", j.ID), b.bridgeTok, body); resp.StatusCode != http.StatusOK {
			t.Fatalf("report %d: %d %s", j.ID, resp.StatusCode, out)
		}
	}
	// Each claimed in turn (the queue hands out the oldest first).
	queue("Saga/4")
	report(b.claim(t, bridge.KindSidecars), `{"attempt":1,"state":"running"}`)
	queue("Saga/5")
	report(b.claim(t, bridge.KindSidecars), `{"attempt":1,"state":"needs_attention","error":"waiting"}`)
	queue("Saga/6")
	stopping := b.claim(t, bridge.KindSidecars)
	if resp, body := b.do(t, "POST", fmt.Sprintf("/api/v1/admin/bridge/jobs/%d/cancel", stopping.ID), b.adminTok, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("cancel: %d %s", resp.StatusCode, body)
	}
	queue("Saga/7")
	b.finish(t, b.claim(t, bridge.KindSidecars), bridge.StateFailed, "{}", "broke")
	queued := queue("Saga/3")

	resp, est, body := b.estimate(t, b.adminTok, b.lib.ID, "Saga/8")
	if resp.StatusCode != http.StatusOK || est.Series.block == nil {
		t.Fatalf("estimate: %d %s", resp.StatusCode, body)
	}
	want := []string{"Saga/1=done:community", "Saga/2=done:generated", "Saga/3=queued", "Saga/4=generating",
		"Saga/5=waiting", "Saga/6=missing", "Saga/7=missing", "Saga/8=missing*", "Saga/9=missing"}
	if got := seriesStates(est); !slices.Equal(got, want) {
		t.Fatalf("series = %v, want %v (%s)", got, want, body)
	}
	s := est.Series.block
	if s.Name != "Saga" || s.MoreBefore || s.MoreAfter {
		t.Fatalf("series block = %+v", s)
	}
	books := map[string]seriesBook{}
	for _, sb := range s.Books {
		books[sb.Path] = sb
	}
	if sb := books["Saga/3"]; sb.JobID != queued.ID || sb.Description != nil {
		t.Fatalf("the queued book = %+v, want its job and no description known", sb)
	}
	if sb := books["Saga/6"]; sb.JobID != 0 || sb.Description == nil || *sb.Description {
		t.Fatalf("the book being cancelled = %+v, want no job and no description", sb)
	}
	if sb := books["Saga/2"]; sb.Description == nil || *sb.Description {
		// Asked about (no generated description), and the community has none for it.
		t.Fatalf("the generated book = %+v, want description false", sb)
	}
	if sb := books["Saga/9"]; sb.ASRHours != 0.25 || sb.AgentCostUSD == nil || *sb.AgentCostUSD != 1.6 || sb.SeriesIndex != "9" {
		t.Fatalf("a later book's cost = %+v", sb)
	}
	if sb := books["Saga/8"]; sb.ASRHours != est.ASRHours || sb.AgentCostUSD == nil || *sb.AgentCostUSD != *est.AgentCostUSD {
		t.Fatalf("the current book's cost = %+v, want the estimate's", sb)
	}
	if got := earlierPaths(est); !slices.Equal(got, []string{"Saga/6", "Saga/7"}) {
		t.Fatalf("earlier = %v, want the missing books before it only", got)
	}
	if !est.Has.Files.Recaps || est.Has.Local.Recaps || est.Has.Files.Characters {
		t.Fatalf("has = %+v, want files.recaps (a summary alone) without local.recaps", est.Has)
	}
	// Brief: no series at all, the same has.
	if _, _, body := b.estimateQuery(t, b.adminTok, b.lib.ID, "Saga/8", "&brief=1"); strings.Contains(body, `"series"`) {
		t.Fatalf("brief carries a series: %s", body)
	}
	// No numbered series: null.
	if _, est, body := b.estimate(t, b.adminTok, b.lib.ID, "Loose"); !est.Series.set || est.Series.block != nil ||
		!strings.Contains(body, `"series":null`) || len(est.Earlier) != 0 {
		t.Fatalf("a book in no series: %s", body)
	}
}

// earlierPaths is the estimate's earlier books' paths.
func earlierPaths(est bridgeEstimate) []string {
	out := []string{}
	for _, e := range est.Earlier {
		out = append(out, e.Path)
	}
	return out
}

// A series book with an open job that refuses a generate job (a queued
// chapter detection, contribution or read-along: bridge.Service.Blocker's rule)
// is busy, never earlier; one whose job gives way (a parked detection, which a
// generate job cancels) is missing and earlier as before; a book with generated
// recaps stays done while a read-along runs on it.
func TestBridgeEstimateSeriesBusy(t *testing.T) {
	t.Parallel()
	b := newBridgeEnv(t)
	ctx := context.Background()
	setModule(t, b.testEnv, b.adminTok, true)
	for i := 1; i <= 7; i++ {
		bk := catalog.Book{LibraryID: b.lib.ID, RelPath: fmt.Sprintf("Arc/%d", i), Series: "Arc", SeriesIndex: float64(i),
			Title: fmt.Sprintf("Arc %d", i), AddedAt: "2020-01-01"}
		if _, err := b.cat.UpsertBook(ctx, &bk); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.cat.SetAttachments(ctx, b.lib.ID, map[string]catalog.AttachmentsReading{
		"Arc/4": {Sig: metadata.AttachmentRecaps + ":1:1", Files: metadata.AttachmentFiles{Recaps: &model.Recaps{Recaps: []model.Recap{{Text: "So far."}}}}},
	}); err != nil {
		t.Fatal(err)
	}
	b.beatKinds(t, `,"setup":`+setupBlock(true)+`,"estimates":`+sidecarsEstimates, bridge.KindVerify, bridge.KindSidecars,
		bridge.KindDetectChapters, bridge.KindContribute, bridge.KindReadalong)
	enqueue := func(kind, path string) {
		t.Helper()
		if _, _, err := b.api.bridge.Enqueue(ctx, bridge.NewJob{Kind: kind, LibraryID: &b.lib.ID, Path: &path, RequestedBy: b.adminID}); err != nil {
			t.Fatalf("queue %s for %s: %v", kind, path, err)
		}
	}
	// Arc/5's detection is claimed and parked first (the queue hands out the
	// oldest), so it gives way.
	enqueue(bridge.KindDetectChapters, "Arc/5")
	parked := b.claim(t, bridge.KindDetectChapters)
	if resp, out := b.do(t, "PATCH", fmt.Sprintf("/api/v1/bridge/jobs/%d", parked.ID), b.bridgeTok,
		`{"attempt":1,"state":"needs_attention","error":"no headings heard","progress":{"park":{"code":"chapters_not_detected"}}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("park: %d %s", resp.StatusCode, out)
	}
	enqueue(bridge.KindDetectChapters, "Arc/1")
	enqueue(bridge.KindContribute, "Arc/2")
	enqueue(bridge.KindReadalong, "Arc/3")
	enqueue(bridge.KindReadalong, "Arc/4")

	resp, est, body := b.estimate(t, b.adminTok, b.lib.ID, "Arc/7")
	if resp.StatusCode != http.StatusOK || est.Series.block == nil {
		t.Fatalf("estimate: %d %s", resp.StatusCode, body)
	}
	want := []string{"Arc/1=busy", "Arc/2=busy", "Arc/3=busy", "Arc/4=done:generated", "Arc/5=missing", "Arc/6=missing", "Arc/7=missing*"}
	if got := seriesStates(est); !slices.Equal(got, want) {
		t.Fatalf("series = %v, want %v (%s)", got, want, body)
	}
	for _, sb := range est.Series.block.Books[:3] {
		if sb.JobID != 0 {
			t.Fatalf("a busy book = %+v, want no job id (its job isn't a generate job)", sb)
		}
	}
	if got := earlierPaths(est); !slices.Equal(got, []string{"Arc/5", "Arc/6"}) {
		t.Fatalf("earlier = %v, want the missing books only, never a busy one", got)
	}
}

// seriesState's order: an open generate job wins over a blocker, recaps
// (generated or the community's) over a blocker, and a blocker over a
// community that couldn't be asked.
func TestSeriesStatePrecedence(t *testing.T) {
	t.Parallel()
	queued := &bridge.Job{State: bridge.StateQueued}
	for _, c := range []struct {
		job                                          *bridge.Job
		blocked, recapList, communityRecaps, unknown bool
		want                                         string
	}{
		{job: queued, blocked: true, want: seriesQueued},
		{job: &bridge.Job{State: bridge.StateRunning}, blocked: true, want: seriesGenerating},
		{job: &bridge.Job{State: bridge.StateNeedsAttention}, blocked: true, want: seriesWaiting},
		{blocked: true, recapList: true, want: seriesDone},
		{blocked: true, communityRecaps: true, want: seriesDone},
		{blocked: true, unknown: true, want: seriesBusy},
		{blocked: true, want: seriesBusy},
		{unknown: true, want: seriesUnknown},
		{want: seriesMissing},
	} {
		if got, _ := seriesState(c.job, c.blocked, c.recapList, c.communityRecaps, c.unknown); got != c.want {
			t.Errorf("seriesState(%+v) = %s, want %s", c, got, c.want)
		}
	}
}

// The series block's bounds: the nearest books before and after, with more
// beyond flagged.
func TestBridgeEstimateSeriesBounds(t *testing.T) {
	t.Parallel()
	b := newBridgeEnv(t)
	ctx := context.Background()
	for i := 1; i <= 2*seriesAround+5; i++ {
		bk := catalog.Book{LibraryID: b.lib.ID, RelPath: fmt.Sprintf("Long/%03d", i), Title: fmt.Sprintf("Book %d", i),
			Series: "Long", SeriesIndex: float64(i), AddedAt: "2020-01-01"}
		if _, err := b.cat.UpsertBook(ctx, &bk); err != nil {
			t.Fatal(err)
		}
	}
	b.beatWith(t, true, true, sidecarsEstimates)
	_, est, body := b.estimate(t, b.adminTok, b.lib.ID, "Long/033")
	s := est.Series.block
	if s == nil || !s.MoreBefore || !s.MoreAfter || len(s.Books) != 2*seriesAround+1 ||
		s.Books[0].Path != "Long/003" || !s.Books[seriesAround].Current || s.Books[2*seriesAround].Path != "Long/063" {
		t.Fatalf("series around 33: %s", body)
	}
	if _, est, _ := b.estimate(t, b.adminTok, b.lib.ID, "Long/002"); est.Series.block.MoreBefore || !est.Series.block.MoreAfter ||
		len(est.Series.block.Books) != seriesAround+2 {
		t.Fatalf("series around 2 = %+v", est.Series.block)
	}
}

// Earlier holds only books that start below the book's own place: a copy at
// its place listed before it by path, or a single book at a range's start, is
// in the series block but never generated first (as EarlierInSeries' pos < ?
// had it), so an older client's Generate never queues it.
func TestBridgeEstimateEarlierSkipsItsPlace(t *testing.T) {
	t.Parallel()
	b := newBridgeEnv(t)
	ctx := context.Background()
	for _, bk := range []catalog.Book{
		{RelPath: "Dup/1", SeriesIndex: 1},
		{RelPath: "Dup/2 a", SeriesIndex: 2},
		{RelPath: "Dup/2 b", SeriesIndex: 2},
		{RelPath: "Dup/3", SeriesIndex: 3},
		{RelPath: "Dup/3-4", SeriesIndex: 3, SeriesIndexEnd: 4},
	} {
		bk.LibraryID, bk.Title, bk.Series, bk.AddedAt = b.lib.ID, "Book "+bk.RelPath, "Dup", "2020-01-01"
		if _, err := b.cat.UpsertBook(ctx, &bk); err != nil {
			t.Fatal(err)
		}
	}
	b.beatWith(t, true, true, sidecarsEstimates)
	for path, want := range map[string][]string{
		"Dup/2 b": {"Dup/1"},
		"Dup/3-4": {"Dup/1", "Dup/2 a", "Dup/2 b"},
	} {
		_, est, body := b.estimate(t, b.adminTok, b.lib.ID, path)
		if got := earlierPaths(est); !slices.Equal(got, want) {
			t.Fatalf("earlier for %s = %v, want %v (%s)", path, got, want, body)
		}
	}
	// Listed all the same: the copy and the range's start are before it.
	_, est, _ := b.estimate(t, b.adminTok, b.lib.ID, "Dup/3-4")
	if got, want := seriesStates(est), []string{"Dup/1=missing", "Dup/2 a=missing", "Dup/2 b=missing", "Dup/3=missing", "Dup/3-4=missing*"}; !slices.Equal(got, want) {
		t.Fatalf("series = %v, want %v", got, want)
	}
}

// Metadata off: nothing is community, nothing is looked up.
func TestBridgeEstimateMetadataOff(t *testing.T) {
	t.Parallel()
	b := newBridgeEnvOn(t, newMetaEnv(t, false, 0))
	ctx := context.Background()
	if _, err := b.cat.UpsertBook(ctx, &catalog.Book{LibraryID: b.lib.ID, RelPath: "Andy Weir/The Martian", Title: "The Martian",
		ASIN: "B00FLIJJSY", AddedAt: "2020-01-01"}); err != nil {
		t.Fatal(err)
	}
	b.beatWith(t, true, true, "")
	resp, est, body := b.estimate(t, b.adminTok, b.lib.ID, "Andy Weir/The Martian")
	if resp.StatusCode != http.StatusOK || est.Has.Community.Characters || est.Has.Community.Recaps || est.AgentCostUSD != nil || est.ASRHours != 0 {
		t.Fatalf("metadata off: %d %s", resp.StatusCode, body)
	}
}

// A job's move into done, failed or needs_attention is announced once; a
// keepalive (running -> running, parked -> parked) is not, nor is a transient
// park (the agent unavailable for a while), but one that hardens in place (a
// refused credential, whatever its retry_at) is.
func TestBridgeJobNotifications(t *testing.T) {
	t.Parallel()
	b := newBridgeEnv(t)
	b.beatWith(t, true, true, "")
	ctx := context.Background()
	resp, body := b.queueSidecars(t, b.lib.ID, mistbornBook, `{}`)
	var job bridge.Job
	decodeInto(t, body, &job)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("queue: %d %s", resp.StatusCode, body)
	}
	if resp, body := b.do(t, "GET", "/api/v1/bridge/jobs/next", b.bridgeTok, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("claim: %d %s", resp.StatusCode, body)
	}
	events := func(kind string) []catalog.ServerEvent {
		t.Helper()
		b.notify.Flush() // events are recorded in the background
		evs, _, err := b.cat.ListServerEvents(ctx, 0, 50, kind)
		if err != nil {
			t.Fatal(err)
		}
		return evs
	}
	for i, u := range []string{
		`{"attempt":1,"state":"running","progress":{"step":"asr"}}`,
		`{"attempt":1,"state":"running","progress":{"step":"asr","done":3,"total":40}}`,
		`{"attempt":1,"progress":{"step":"asr","done":4,"total":40}}`,
		`{"attempt":1,"state":"needs_attention","error":"no agent","progress":{"step":"waiting","park":{"code":"agent_unavailable","hint":"later"}}}`,
		`{"attempt":1,"state":"needs_attention","error":"credential refused","progress":{"step":"waiting","park":{"code":"agent_credential_refused","retry_at":"2026-11-01T00:00:00Z"}}}`,
		`{"attempt":1,"state":"needs_attention","progress":{"step":"waiting","park":{"code":"agent_credential_refused","retry_at":"2026-11-01T00:00:00Z"}}}`,
		`{"attempt":1,"state":"running","progress":{"step":"fact_pass"}}`,
		`{"attempt":1,"state":"done","result":{"characters":3}}`,
	} {
		if resp, body := b.do(t, "PATCH", fmt.Sprintf("/api/v1/bridge/jobs/%d", job.ID), b.bridgeTok, u); resp.StatusCode != http.StatusOK {
			t.Fatalf("update %d: %d %s", i, resp.StatusCode, body)
		}
		if i < 4 && len(events(notify.KindBridgeJobFailed))+len(events(notify.KindBridgeJobFinished)) != 0 {
			t.Fatalf("a running report or a transient park (%d) was announced", i)
		}
	}
	failed, finished := events(notify.KindBridgeJobFailed), events(notify.KindBridgeJobFinished)
	if len(failed) != 1 || len(finished) != 1 {
		t.Fatalf("announced %d failed and %d finished, want one each", len(failed), len(finished))
	}
	book, _ := b.cat.GetBookByPath(ctx, b.lib.ID, mistbornBook)
	if f := failed[0].Data; f["code"] != "agent_credential_refused" || f["state"] != "needs_attention" || f["title"] != book.Title ||
		f["path"] != mistbornBook || f["library"] != b.lib.Name || f["job_kind"] != bridge.KindSidecars || f["detail"] != "credential refused" {
		t.Fatalf("failed event = %v", f)
	}
	if f := finished[0].Data; f["state"] != "done" || f["title"] != book.Title {
		t.Fatalf("finished event = %v", f)
	}
}

// The estimate needs the admin: a user signed in with a password session is
// refused even with a library they can read (allowed/denied pair beside the
// route table's).
func TestBridgeEstimateNeedsAnAdmin(t *testing.T) {
	t.Parallel()
	b := newBridgeEnv(t)
	b.beatWith(t, true, true, "")
	uid, err := b.auth.CreateUser(context.Background(), "lee", "lee-password", auth.RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := b.auth.IssueToken(context.Background(), uid.ID, auth.KindAPI, "script", 0)
	if resp, _, _ := b.estimate(t, tok, b.lib.ID, mistbornBook); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("denied: a user's api key: %d, want 403", resp.StatusCode)
	}
	if resp, _, body := b.estimate(t, b.adminTok, b.lib.ID, mistbornBook); resp.StatusCode != http.StatusOK {
		t.Fatalf("allowed: the admin: %d %s", resp.StatusCode, body)
	}
}

// A book matched in the console with no ASIN or ISBN (server#375) is asked
// about by its match: the estimate reads its work's characters and recaps (not
// "none", which would price a generation /meta then hides), an earlier book so
// matched is not offered, and the Bridge's book facts carry its work id. A book
// with neither an identifier nor a match still has nothing.
func TestBridgeEstimateMatchOnly(t *testing.T) {
	t.Parallel()
	b := newBridgeEnvOn(t, newMetaEnv(t, true, 0))
	ctx := context.Background()
	lib, err := b.cat.CreateLibrary(ctx, catalog.Library{Name: "Series", Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []float64{1, 3} {
		catalogtest.MatchOnly(t, b.cat, catalog.Book{LibraryID: lib.ID, RelPath: fmt.Sprintf("Mars/%v", n),
			Series: "Mars", SeriesIndex: n}, "the-martian")
	}
	if _, err := b.cat.UpsertBook(ctx, &catalog.Book{LibraryID: lib.ID, RelPath: "Mars/2", Title: "Mars/2",
		Series: "Mars", SeriesIndex: 2, AddedAt: "2020-01-01"}); err != nil {
		t.Fatal(err)
	}
	b.beatWith(t, true, true, sidecarsEstimates)
	resp, est, body := b.estimate(t, b.adminTok, lib.ID, "Mars/3")
	if resp.StatusCode != http.StatusOK || !est.Has.Community.Characters || !est.Has.Community.Recaps || est.Has.CommunityUnknown {
		t.Fatalf("match-only book: %d %s", resp.StatusCode, body)
	}
	var earlier []string
	for _, e := range est.Earlier {
		earlier = append(earlier, e.Path)
	}
	if want := []string{"Mars/2"}; !slices.Equal(earlier, want) {
		t.Fatalf("earlier = %v, want %v", earlier, want)
	}
	if brief := b.briefEstimate(t, lib.ID, "Mars/2"); brief.Has.Community.Recaps || brief.Has.CommunityUnknown {
		t.Fatalf("no identifier, no match = %+v, want nothing", brief.Has)
	}
	if got := b.factsWorkID(t, lib.ID, "Mars/3"); got != "the-martian" {
		t.Fatalf("match-only book facts work_id = %q, want the-martian", got)
	}
	if got := b.factsWorkID(t, lib.ID, "Mars/2"); got != "" {
		t.Fatalf("unmatched book facts work_id = %q, want none", got)
	}
}

// A book's match that can't be read is an error the Bridge retries (500, the
// SQL never in the body), never a book with no work; the allowed case is the
// same book's facts with the store whole (TestBridgeEstimateStaleWork).
func TestBridgeBookFactsMatchReadFails(t *testing.T) {
	t.Parallel()
	b := newBridgeEnvOn(t, newMetaEnv(t, true, 0))
	ctx := context.Background()
	const path = "Mars/1"
	if _, err := b.cat.UpsertBook(ctx, &catalog.Book{LibraryID: b.lib.ID, RelPath: path, Title: path, AddedAt: "2020-01-01"}); err != nil {
		t.Fatal(err)
	}
	if err := b.cat.EditBook(ctx, b.lib.ID, path, catalog.BookEdit{
		Match: &catalog.MatchAnchor{WorkID: "the-martian"}, Source: catalog.SourceCommunity,
	}); err != nil {
		t.Fatal(err)
	}
	if got := b.factsWorkID(t, b.lib.ID, path); got != "the-martian" {
		t.Fatalf("work_id = %q, want the-martian", got)
	}
	// The book still reads (its work key's columns stand); its work's source
	// (catalog.WorkSources, upcoming_owned.checked_at) does not.
	for _, q := range []string{
		`ALTER TABLE upcoming_owned RENAME TO upcoming_owned_gone`,
		`CREATE VIEW upcoming_owned AS SELECT library_id, path, id_key, work_id FROM upcoming_owned_gone`,
	} {
		if _, err := b.db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	resp, body := b.do(t, "GET", fmt.Sprintf("/api/v1/bridge/libraries/%d/book?path=%s", b.lib.ID, url.QueryEscape(path)), b.bridgeTok, "")
	if resp.StatusCode != http.StatusInternalServerError || strings.Contains(body, "upcoming_owned") || strings.Contains(body, "work_id") {
		t.Fatalf("book facts with the match unreadable: %d %s", resp.StatusCode, body)
	}
}

// The series' matches that can't be read leave the books asked about unknown
// (never queued, never offered as earlier), as the book's own community answer
// is then, never a failed estimate.
func TestBridgeEstimateSeriesMatchReadFails(t *testing.T) {
	t.Parallel()
	b := newBridgeEnvOn(t, newMetaEnv(t, true, 0))
	ctx := context.Background()
	for _, path := range []string{"Mars/1", "Mars/2"} {
		bk := catalog.Book{LibraryID: b.lib.ID, RelPath: path, Title: path, Series: "Mars", AddedAt: "2020-01-01"}
		bk.SeriesIndex = 1
		if path == "Mars/2" {
			bk.SeriesIndex = 2
		}
		if _, err := b.cat.UpsertBook(ctx, &bk); err != nil {
			t.Fatal(err)
		}
		if err := b.cat.EditBook(ctx, b.lib.ID, path, catalog.BookEdit{
			Match: &catalog.MatchAnchor{WorkID: "the-martian"}, Source: catalog.SourceCommunity,
		}); err != nil {
			t.Fatal(err)
		}
	}
	b.beatWith(t, true, true, sidecarsEstimates)
	for _, q := range []string{
		`ALTER TABLE upcoming_owned RENAME TO upcoming_owned_gone`,
		`CREATE VIEW upcoming_owned AS SELECT library_id, path, id_key, work_id FROM upcoming_owned_gone`,
	} {
		if _, err := b.db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	resp, est, body := b.estimate(t, b.adminTok, b.lib.ID, "Mars/2")
	if resp.StatusCode != http.StatusOK || !est.Has.CommunityUnknown || len(est.Earlier) != 0 {
		t.Fatalf("estimate with the matches unreadable: %d %s", resp.StatusCode, body)
	}
	if got, want := seriesStates(est), []string{"Mars/1=unknown", "Mars/2=unknown*"}; !slices.Equal(got, want) {
		t.Fatalf("series = %v, want %v (%s)", got, want, body)
	}
}

// factsWorkID is the work id of the Bridge's book facts for the book at path.
func (b *bridgeEnv) factsWorkID(t *testing.T, libraryID int64, path string) string {
	t.Helper()
	resp, body := b.do(t, "GET", fmt.Sprintf("/api/v1/bridge/libraries/%d/book?path=%s", libraryID, url.QueryEscape(path)), b.bridgeTok, "")
	var out struct {
		Book bridgeBook `json:"book"`
	}
	decodeInto(t, body, &out)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("book facts %s: %d %s", path, resp.StatusCode, body)
	}
	return out.Book.WorkID
}

// The estimate reads a book's community content by /meta's work rule. A work
// id the upcoming job resolved from the book's identifiers, since merged away
// upstream, never answers for them: the identifiers' cached answer does (what
// /meta shows), not "none", which would price a generation /meta then hides.
// The same holds for a recorded match whose work upstream no longer has. The
// Bridge's book facts name the work by the same order: the identifiers'
// cached answer over the stale resolution, a recorded match over both.
func TestBridgeEstimateStaleWork(t *testing.T) {
	t.Parallel()
	b := newBridgeEnvOn(t, newMetaEnv(t, true, 0))
	ctx := context.Background()
	lib, err := b.cat.CreateLibrary(ctx, catalog.Library{Name: "Mars", Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	const path = "Andy Weir/The Martian"
	if _, err := b.cat.UpsertBook(ctx, &catalog.Book{LibraryID: lib.ID, RelPath: path, Title: "The Martian",
		ASIN: "B00FLIJJSY", AddedAt: "2020-01-01"}); err != nil {
		t.Fatal(err)
	}
	// /meta caches the identifiers' answer: the-martian, characters and recaps.
	if resp, body := b.do(t, "GET", fmt.Sprintf("/api/v1/libraries/%d/meta?path=%s", lib.ID, url.QueryEscape(path)), b.adminTok, ""); resp.StatusCode != http.StatusOK || !strings.Contains(body, `"mark-watney"`) {
		t.Fatalf("meta: %d %s", resp.StatusCode, body)
	}
	if err := b.cat.SaveUpcomingOwned(ctx, []catalog.UpcomingOwned{
		{Ref: catalog.Ref{LibraryID: lib.ID, Path: path}, IDKey: "a:B00FLIJJSY", WorkID: "merged-away", CheckedAt: "now"},
	}, nil); err != nil {
		t.Fatal(err)
	}
	b.beatWith(t, true, true, sidecarsEstimates)
	has := func(what string) {
		t.Helper()
		book, err := b.cat.GetBookByPath(ctx, lib.ID, path)
		if err != nil {
			t.Fatal(err)
		}
		if est := b.briefEstimate(t, lib.ID, path); !est.Has.Community.Characters || !est.Has.Community.Recaps || est.Has.CommunityUnknown {
			t.Fatalf("%s (work key %q): %+v, want the identifiers' characters and recaps", what, book.WorkID, est.Has)
		}
	}
	has("a stale resolved work")
	if got := b.factsWorkID(t, lib.ID, path); got != "the-martian" {
		t.Fatalf("book facts work_id over a stale resolution = %q, want the identifiers' the-martian", got)
	}
	// A resolution newer than the cached answer (the job's monthly recheck
	// after the lookup /meta cached) names the work for both.
	if err := b.cat.SaveUpcomingOwned(ctx, []catalog.UpcomingOwned{{Ref: catalog.Ref{LibraryID: lib.ID, Path: path},
		IDKey: "a:B00FLIJJSY", WorkID: "merged-away", CheckedAt: catalog.FormatStamp(time.Now().Add(time.Hour))}}, nil); err != nil {
		t.Fatal(err)
	}
	if got := b.factsWorkID(t, lib.ID, path); got != "merged-away" {
		t.Fatalf("book facts work_id under a newer resolution = %q, want merged-away", got)
	}
	if est := b.briefEstimate(t, lib.ID, path); est.Has.Community.Characters || est.Has.Community.Recaps {
		t.Fatalf("estimate under a newer resolution = %+v, want merged-away's (nothing)", est.Has)
	}
	if err := b.cat.EditBook(ctx, lib.ID, path, catalog.BookEdit{
		Match: &catalog.MatchAnchor{WorkID: "gone-upstream"}, Source: catalog.SourceCommunity,
	}); err != nil {
		t.Fatal(err)
	}
	has("a match gone upstream")
	if got := b.factsWorkID(t, lib.ID, path); got != "gone-upstream" {
		t.Fatalf("book facts work_id of a matched book = %q, want its match gone-upstream", got)
	}
}
