package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/config"
	"github.com/kodestar/audiosilo-server/internal/matchrun"
	"github.com/kodestar/audiosilo-server/internal/testwait"
)

// matchRunMetaserve answers works/match by the book's title: "Martian" is a
// confident match (UK and US ASINs), anything else nothing; lookup knows the US
// ASIN only.
func matchRunMetaserve(t *testing.T) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/lookup", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("asin") != "B0US000001" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"work":{"id":"the-martian","title":"The Martian","authors":[{"id":"andy-weir","name":"Andy Weir"}]},"recording_id":"bray"}`))
	})
	mux.HandleFunc("GET /api/v1/works/match", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(strings.Join(r.URL.Query()["title"], " "), "Martian") {
			_, _ = w.Write([]byte(`{"results":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"results":[{"kind":"work","id":"the-martian","score":96,"reasons":{"title":1}}]}`))
	})
	mux.HandleFunc("GET /api/v1/works/{id}", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"the-martian","title":"The Martian","authors":[{"id":"andy-weir","name":"Andy Weir"}],
			"description":"Stranded.","series":[],"recordings":[{"id":"bray","narrators":[{"id":"rcb","name":"R. C. Bray"}],
			"runtime_min":634,"asin":[{"region":"uk","asin":"B0UK000001"},{"region":"us","asin":"B0US000001"}],"isbn":[]}]}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

func newMatchRunEnv(t *testing.T, region string) (*testEnv, string, string, int64) {
	t.Helper()
	base := matchRunMetaserve(t)
	e := newTestEnvWith(t, func(c *config.Config) {
		c.Metadata.Enabled, c.Metadata.BaseURL, c.Metadata.Region = true, base, region
	})
	adminTok, memberTok, _ := adminAndMember(t, e)
	ctx := context.Background()
	lib, err := e.cat.CreateLibrary(ctx, catalog.Library{Name: "Main", Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []catalog.Book{
		{RelPath: "Andy Weir/The Martian", Title: "The Martian"},
		{RelPath: "Someone/Obscure", Title: "Obscure"},
	} {
		b.LibraryID, b.IsFolder, b.Author, b.Duration, b.AddedAt = lib.ID, true, "Andy Weir", 634*60, "2020-01-01"
		if _, err := e.cat.UpsertBook(ctx, &b); err != nil {
			t.Fatal(err)
		}
	}
	return e, adminTok, memberTok, lib.ID
}

func decodeRun(t *testing.T, body string) catalog.MatchRun {
	t.Helper()
	var run catalog.MatchRun
	if err := json.Unmarshal([]byte(body), &run); err != nil {
		t.Fatalf("decode run %q: %v", body, err)
	}
	return run
}

func TestMatchRunsAPI(t *testing.T) {
	t.Parallel()
	e, adminTok, _, libID := newMatchRunEnv(t, "uk")

	resp, body := e.do(t, "POST", "/api/v1/admin/match-runs", adminTok, `{"library_id":`+strconv.FormatInt(libID, 10)+`}`)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start = %d %s", resp.StatusCode, body)
	}
	run := decodeRun(t, body)
	if run.Total != 2 || run.Mode != catalog.MatchModeMatch || run.Region != "uk" || run.LibraryName != "Main" {
		t.Fatalf("started = %+v", run)
	}
	e.api.matchRuns.Wait()

	runURL := "/api/v1/admin/match-runs/" + strconv.FormatInt(run.ID, 10)
	_, body = e.do(t, "GET", runURL, adminTok, "")
	if run = decodeRun(t, body); run.Status != catalog.MatchReady || run.Counts.Auto != 1 || run.Counts.None != 1 {
		t.Fatalf("run = %s", body)
	}
	_, body = e.do(t, "GET", "/api/v1/admin/match-runs", adminTok, "")
	if !strings.Contains(body, `"region":"uk"`) || !strings.Contains(body, `"id":`+strconv.FormatInt(run.ID, 10)) {
		t.Fatalf("list = %s", body)
	}

	resp, body = e.do(t, "GET", runURL+"/items?outcome=auto", adminTok, "")
	var page struct {
		Items []struct {
			ID       int64  `json:"id"`
			Path     string `json:"path"`
			Proposal struct {
				Values     map[string]string `json:"values"`
				ASINRegion string            `json:"asin_region"`
			} `json:"proposal"`
			Changes map[string]struct{ Fields []string } `json:"changes"`
		} `json:"items"`
		NextAfter int64 `json:"next_after"`
	}
	if err := json.Unmarshal([]byte(body), &page); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("items = %d %s", resp.StatusCode, body)
	}
	if len(page.Items) != 1 || page.Items[0].Path != "Andy Weir/The Martian" || page.Items[0].Proposal.Values["asin"] != "B0UK000001" ||
		page.Items[0].Proposal.ASINRegion != "uk" || len(page.Items[0].Changes["fill"].Fields) == 0 || page.NextAfter != 0 {
		t.Fatalf("items = %s", body)
	}
	for _, bad := range []string{"?outcome=maybe", "?after=x"} {
		if resp, _ := e.do(t, "GET", runURL+"/items"+bad, adminTok, ""); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("items%s = %d, want 400", bad, resp.StatusCode)
		}
	}

	if resp, _ := e.do(t, "POST", runURL+"/apply", adminTok, `{"scope":"everything"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad scope = %d, want 400", resp.StatusCode)
	}
	if resp, body = e.do(t, "POST", runURL+"/apply", adminTok, `{"scope":"fill"}`); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("apply = %d %s", resp.StatusCode, body)
	}
	e.api.matchRuns.Wait()
	book, err := e.cat.GetBookByPath(context.Background(), libID, "Andy Weir/The Martian")
	if err != nil || book.ASIN != "B0UK000001" || book.Narrator != "R. C. Bray" || book.Title != "The Martian" {
		t.Fatalf("book after apply = %+v %v", book, err)
	}
	// Applied is final; the apply was audited.
	if resp, body := e.do(t, "POST", runURL+"/apply", adminTok, `{"scope":"fill"}`); resp.StatusCode != http.StatusConflict ||
		!strings.Contains(body, codeMatchRunNotReady) {
		t.Fatalf("second apply = %d %s", resp.StatusCode, body)
	}
	if _, body := e.do(t, "GET", "/api/v1/admin/audit", adminTok, ""); !strings.Contains(body, "book.match_apply") ||
		!strings.Contains(body, "book.match_run") {
		t.Fatalf("audit = %s", body)
	}
	// Not working: nothing to cancel.
	if resp, body := e.do(t, "POST", runURL+"/cancel", adminTok, ""); resp.StatusCode != http.StatusConflict ||
		!strings.Contains(body, codeMatchRunNotRunning) {
		t.Fatalf("cancel = %d %s", resp.StatusCode, body)
	}
	if resp, _ := e.do(t, "GET", "/api/v1/admin/match-runs/999", adminTok, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown run = %d, want 404", resp.StatusCode)
	}
}

// TestMatchRunsRefresh: a refresh run takes the books with an identifier, finds
// them by it and fills their details; it keeps the identifier, and refuses the ids
// scope (it would write nothing).
func TestMatchRunsRefresh(t *testing.T) {
	t.Parallel()
	e, adminTok, _, libID := newMatchRunEnv(t, "uk")
	ctx := context.Background()
	if err := e.cat.BackfillASIN(ctx, libID, "Someone/Obscure", "B0US000001"); err != nil {
		t.Fatal(err)
	}
	resp, body := e.do(t, "POST", "/api/v1/admin/match-runs", adminTok, `{"mode":"refresh"}`)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start = %d %s", resp.StatusCode, body)
	}
	run := decodeRun(t, body)
	if run.Total != 1 || run.Mode != catalog.MatchModeRefresh {
		t.Fatalf("started = %+v", run)
	}
	if _, body := e.do(t, "GET", "/api/v1/admin/audit", adminTok, ""); !strings.Contains(body, "book.match_refresh") {
		t.Errorf("audit = %s, want the refresh logged as one", body)
	}
	e.api.matchRuns.Wait()
	runURL := "/api/v1/admin/match-runs/" + strconv.FormatInt(run.ID, 10)
	if _, body = e.do(t, "GET", runURL, adminTok, ""); decodeRun(t, body).Counts.Auto != 1 {
		t.Fatalf("run = %s", body)
	}
	if resp, body := e.do(t, "POST", runURL+"/apply", adminTok, `{"scope":"ids"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("ids scope = %d %s, want 400", resp.StatusCode, body)
	}
	if resp, body = e.do(t, "POST", runURL+"/apply", adminTok, `{"scope":"fill"}`); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("apply = %d %s", resp.StatusCode, body)
	}
	e.api.matchRuns.Wait()
	book, err := e.cat.GetBookByPath(ctx, libID, "Someone/Obscure")
	if err != nil || book.ASIN != "B0US000001" || book.Narrator != "R. C. Bray" || book.Title != "Obscure" {
		t.Fatalf("book after refresh = %+v %v, want the narrator filled, its title and ASIN kept", book, err)
	}
}

// TestMatchRunsUnknownASIN: an unknown_asin run (Health's card) takes only the
// books whose own ASIN the community doesn't know, and is audited as its own
// action (server#392). While the unknown-ASIN report is off it is refused (409
// report_off) and no run is recorded: what an earlier report left would read as
// every such book. The other modes don't need the report.
func TestMatchRunsUnknownASIN(t *testing.T) {
	t.Parallel()
	e, adminTok, memberTok, libID := newMatchRunEnv(t, "uk")
	ctx := context.Background()
	if err := e.cat.BackfillASIN(ctx, libID, "Someone/Obscure", "B0NOPE0001"); err != nil {
		t.Fatal(err)
	}
	if err := e.cat.SaveASINChecks(ctx, []catalog.ASINCheck{{ASIN: "B0NOPE0001", Unknown: true}}, "2026-11-01T00:00:00.000Z"); err != nil {
		t.Fatal(err)
	}
	// Denied: the report is off (the default).
	resp, body := e.do(t, "POST", "/api/v1/admin/match-runs", adminTok, `{"mode":"unknown_asin"}`)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(body, `"code":"report_off"`) {
		t.Fatalf("start with the report off = %d %s, want 409 report_off", resp.StatusCode, body)
	}
	if runs, err := e.cat.ListMatchRuns(ctx); err != nil || len(runs) != 0 {
		t.Fatalf("runs after a refused start = %+v (%v), want none", runs, err)
	}
	if r, b := e.do(t, "PATCH", "/api/v1/admin/settings", adminTok, `{"metadata":{"report_unknown":true}}`); r.StatusCode != http.StatusOK {
		t.Fatalf("turn the report on = %d %s", r.StatusCode, b)
	}
	// Denied still to a member, whatever the report says.
	if r, b := e.do(t, "POST", "/api/v1/admin/match-runs", memberTok, `{"mode":"unknown_asin"}`); r.StatusCode != http.StatusForbidden {
		t.Fatalf("member start = %d %s, want 403", r.StatusCode, b)
	}
	// Allowed: the report is on.
	resp, body = e.do(t, "POST", "/api/v1/admin/match-runs", adminTok, `{"mode":"unknown_asin"}`)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start = %d %s", resp.StatusCode, body)
	}
	run := decodeRun(t, body)
	if run.Total != 1 || run.Mode != catalog.MatchModeUnknownASIN {
		t.Fatalf("started = %+v", run)
	}
	e.api.matchRuns.Wait()
	// The Not found review links to Add a book using the current identifier.
	items := "/api/v1/admin/match-runs/" + strconv.FormatInt(run.ID, 10) + "/items?outcome=none"
	resp, body = e.do(t, "GET", items, adminTok, "")
	var page struct {
		Items []matchrun.ItemView `json:"items"`
	}
	if err := json.Unmarshal([]byte(body), &page); err != nil || resp.StatusCode != http.StatusOK ||
		len(page.Items) != 1 || page.Items[0].Book.ASIN != "B0NOPE0001" {
		t.Fatalf("items = %d %s, want the book's unknown ASIN", resp.StatusCode, body)
	}
	if _, body := e.do(t, "GET", "/api/v1/admin/audit", adminTok, ""); !strings.Contains(body, "book.match_unknown_asin") {
		t.Errorf("audit = %s, want the run logged as one", body)
	}
}

// An apply that excludes every automatic item (an older console's Done in an
// empty refresh) finishes the run and changes no book.
func TestMatchRunsFinishEmptyRefresh(t *testing.T) {
	t.Parallel()
	e, tok, _, libID := newMatchRunEnv(t, "uk")
	ctx := context.Background()
	const path = "Someone/Obscure"
	if err := e.cat.BackfillASIN(ctx, libID, path, "B0US000001"); err != nil {
		t.Fatal(err)
	}
	resp, body := e.do(t, "POST", "/api/v1/admin/match-runs", tok, `{"mode":"refresh"}`)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start = %d %s", resp.StatusCode, body)
	}
	run := decodeRun(t, body)
	e.api.matchRuns.Wait()
	items, _, err := e.cat.ListMatchRunItems(ctx, run.ID, catalog.OutcomeAuto, 0, 50)
	if err != nil || len(items) != 1 {
		t.Fatalf("items = %+v %v", items, err)
	}
	runURL := "/api/v1/admin/match-runs/" + strconv.FormatInt(run.ID, 10)
	resp, body = e.do(t, "POST", runURL+"/apply", tok, `{"scope":"fill","exclude":[`+strconv.FormatInt(items[0].ID, 10)+`]}`)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("finish = %d %s", resp.StatusCode, body)
	}
	e.api.matchRuns.Wait()
	_, body = e.do(t, "GET", runURL, tok, "")
	if got := decodeRun(t, body); got.Status != catalog.MatchApplied || got.ApplyTotal != 0 || got.Counts.Applied != 0 {
		t.Fatalf("finished run = %+v", got)
	}
	book, err := e.cat.GetBookByPath(ctx, libID, path)
	if err != nil || book.ASIN != "B0US000001" || book.Title != "Obscure" || book.Narrator != "" {
		t.Fatalf("excluded book changed = %+v %v", book, err)
	}
}

// An apply's exclusion list can exceed the manual-pick limit (an older console
// excluded every unchanged refresh book; the server now leaves those out itself:
// TestRefreshApplyLeavesOutUnchanged), within the 1 MiB body.
func TestMatchRunLargeExclusions(t *testing.T) {
	t.Parallel()
	e, tok, _, libID := newMatchRunEnv(t, "uk")
	if err := e.cat.BackfillASIN(context.Background(), libID, "Someone/Obscure", "B0US000001"); err != nil {
		t.Fatal(err)
	}
	resp, body := e.do(t, "POST", "/api/v1/admin/match-runs", tok, `{"mode":"refresh"}`)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start = %d %s", resp.StatusCode, body)
	}
	run := decodeRun(t, body)
	e.api.matchRuns.Wait()
	applyURL := "/api/v1/admin/match-runs/" + strconv.FormatInt(run.ID, 10) + "/apply"
	ids := make([]int64, maxMatchPicks+1)
	for i := range ids {
		ids[i] = int64(i + 1000000) // Other items are ignored, as for smaller lists.
	}
	raw, err := json.Marshal(map[string]any{"scope": "fill", "include": ids})
	if err != nil {
		t.Fatal(err)
	}
	if resp, body := e.do(t, "POST", applyURL, tok, string(raw)); resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, codeTooLarge) {
		t.Fatalf("too many manual picks = %d %s", resp.StatusCode, body)
	}
	if resp, body := e.do(t, "POST", applyURL, tok, strings.Repeat(" ", 1<<20)+`{"scope":"fill"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("oversize body = %d %s", resp.StatusCode, body)
	}
	raw, err = json.Marshal(map[string]any{"scope": "fill", "exclude": ids})
	if err != nil {
		t.Fatal(err)
	}
	resp, body = e.do(t, "POST", applyURL, tok, string(raw))
	if resp.StatusCode != http.StatusAccepted || decodeRun(t, body).ApplyTotal != 1 {
		t.Fatalf("large exclusion list = %d %s", resp.StatusCode, body)
	}
	e.api.matchRuns.Wait()
	book, err := e.cat.GetBookByPath(context.Background(), libID, "Someone/Obscure")
	if err != nil || book.Narrator != "R. C. Bray" {
		t.Fatalf("book after refresh = %+v %v", book, err)
	}
}

func TestMatchRunsStartRefusals(t *testing.T) {
	t.Parallel()
	e, adminTok, _, _ := newMatchRunEnv(t, "")
	for body, want := range map[string]int{
		`{"mode":"guess"}`:    http.StatusBadRequest,
		`{"library_id":999}`:  http.StatusNotFound,
		`{"library_id":-1}`:   http.StatusBadRequest,
		`{"mode":"repick"}`:   http.StatusBadRequest, // no preferred marketplace
		`{"unknown_field":1}`: http.StatusBadRequest,
	} {
		resp, got := e.do(t, "POST", "/api/v1/admin/match-runs", adminTok, body)
		if resp.StatusCode != want {
			t.Errorf("%s = %d %s, want %d", body, resp.StatusCode, got, want)
		}
		if body == `{"mode":"repick"}` && !strings.Contains(got, codeNoRegion) {
			t.Errorf("repick without a region = %s, want %s", got, codeNoRegion)
		}
	}
	// Every field is optional, the body too: a match over every library.
	if resp, got := e.do(t, "POST", "/api/v1/admin/match-runs", adminTok, ""); resp.StatusCode != http.StatusAccepted {
		t.Errorf("no body = %d %s, want 202", resp.StatusCode, got)
	}
	e.api.matchRuns.Wait()
}

// TestMatchRunsAdminOnly: every route refuses a member (403), and all of them
// 404 metadata_off while community metadata is off.
func TestMatchRunsAdminOnly(t *testing.T) {
	t.Parallel()
	routes := []struct{ method, path, body string }{
		{"GET", "/api/v1/admin/match-runs", ""},
		{"POST", "/api/v1/admin/match-runs", `{}`},
		{"GET", "/api/v1/admin/match-runs/1", ""},
		{"GET", "/api/v1/admin/match-runs/1/items", ""},
		{"GET", "/api/v1/admin/books/match-proposal", ""},
		{"POST", "/api/v1/admin/match-runs/1/preview", `{"scope":"ids"}`},
		{"POST", "/api/v1/admin/match-runs/1/apply", `{"scope":"ids"}`},
		{"POST", "/api/v1/admin/match-runs/1/cancel", ""},
	}
	e, adminTok, memberTok, _ := newMatchRunEnv(t, "uk")
	for _, r := range routes {
		if resp, _ := e.do(t, r.method, r.path, memberTok, r.body); resp.StatusCode != http.StatusForbidden {
			t.Errorf("member %s %s = %d, want 403", r.method, r.path, resp.StatusCode)
		}
		if resp, _ := e.do(t, r.method, r.path, "", r.body); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("anonymous %s %s = %d, want 401", r.method, r.path, resp.StatusCode)
		}
	}
	if resp, body := e.do(t, "PATCH", "/api/v1/admin/settings", adminTok, `{"metadata":{"enabled":false}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("turn metadata off = %d %s", resp.StatusCode, body)
	}
	for _, r := range routes {
		if resp, body := e.do(t, r.method, r.path, adminTok, r.body); resp.StatusCode != http.StatusNotFound ||
			!strings.Contains(body, codeMetadataOff) {
			t.Errorf("metadata off %s %s = %d %s", r.method, r.path, resp.StatusCode, body)
		}
	}
}

// TestMetadataRegionSetting: the preferred marketplace is a live console setting,
// stored as the community data names it, refused when it isn't one, and it orders
// the match dialog's ASINs.
func TestMetadataRegionSetting(t *testing.T) {
	t.Parallel()
	e, adminTok, _, libID := newMatchRunEnv(t, "")
	if resp, body := e.do(t, "PATCH", "/api/v1/admin/settings", adminTok, `{"metadata":{"region":"xx"}}`); resp.StatusCode != http.StatusBadRequest ||
		!strings.Contains(body, `"field":"metadata.region"`) {
		t.Fatalf("bad region = %d %s", resp.StatusCode, body)
	}
	matchURL := "/api/v1/admin/libraries/" + strconv.FormatInt(libID, 10) + "/book/match?path=" + escape("Andy Weir/The Martian")
	_, body := e.do(t, "GET", matchURL, adminTok, "")
	if !strings.Contains(body, `"asins":["B0US000001","B0UK000001"]`) || !strings.Contains(body, `"asin_region":"us"`) {
		t.Fatalf("no preference: US first = %s", body)
	}
	if resp, body := e.do(t, "PATCH", "/api/v1/admin/settings", adminTok, `{"metadata":{"region":"UK"}}`); resp.StatusCode != http.StatusOK ||
		!strings.Contains(body, `"region":"uk"`) {
		t.Fatalf("set region = %d %s", resp.StatusCode, body)
	}
	_, body = e.do(t, "GET", matchURL, adminTok, "")
	if !strings.Contains(body, `"asins":["B0UK000001","B0US000001"]`) || !strings.Contains(body, `"asin_region":"uk"`) ||
		!strings.Contains(body, `"default_recording_id":"bray"`) ||
		!strings.Contains(body, `"asin_refs":[{"region":"uk","asin":"B0UK000001"},{"region":"us","asin":"B0US000001"}]`) {
		t.Fatalf("uk preferred = %s", body)
	}
}

// TestClearCommunityMatchesAPI: DELETE /admin/community-matches undoes an applied
// run's matches (the book is unmatched again, the run gone) and is audited; it
// works with community metadata off; a bad or unknown library is refused; and it is
// admin-only.
func TestClearCommunityMatchesAPI(t *testing.T) {
	t.Parallel()
	e, adminTok, memberTok, libID := newMatchRunEnv(t, "uk")
	lib := strconv.FormatInt(libID, 10)
	resp, body := e.do(t, "POST", "/api/v1/admin/match-runs", adminTok, `{"library_id":`+lib+`}`)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start = %d %s", resp.StatusCode, body)
	}
	run := decodeRun(t, body)
	e.api.matchRuns.Wait()
	if resp, body := e.do(t, "POST", "/api/v1/admin/match-runs/"+strconv.FormatInt(run.ID, 10)+"/apply", adminTok,
		`{"scope":"fill"}`); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("apply = %d %s", resp.StatusCode, body)
	}
	e.api.matchRuns.Wait()

	clearURL := "/api/v1/admin/community-matches"
	for _, tok := range []string{memberTok, ""} {
		want := http.StatusForbidden
		if tok == "" {
			want = http.StatusUnauthorized
		}
		if resp, _ := e.do(t, "DELETE", clearURL, tok, ""); resp.StatusCode != want {
			t.Errorf("clear as %q = %d, want %d", tok, resp.StatusCode, want)
		}
	}
	for q, want := range map[string]int{"?library_id=x": http.StatusBadRequest, "?library_id=-1": http.StatusBadRequest,
		"?library_id=999": http.StatusNotFound} {
		if resp, _ := e.do(t, "DELETE", clearURL+q, adminTok, ""); resp.StatusCode != want {
			t.Errorf("clear%s = %d, want %d", q, resp.StatusCode, want)
		}
	}
	if book, _ := e.cat.GetBookByPath(context.Background(), libID, "Andy Weir/The Martian"); book.ASIN == "" {
		t.Fatal("a refused clear changed the book")
	}

	// Metadata off: the clear sends nothing out, so it still works.
	if resp, body := e.do(t, "PATCH", "/api/v1/admin/settings", adminTok, `{"metadata":{"enabled":false}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("turn metadata off = %d %s", resp.StatusCode, body)
	}
	resp, body = e.do(t, "DELETE", clearURL+"?library_id="+lib, adminTok, "")
	var cleared catalog.ClearedMatches
	if err := json.Unmarshal([]byte(body), &cleared); err != nil || resp.StatusCode != http.StatusOK ||
		cleared != (catalog.ClearedMatches{Books: 1, Covers: 0, Runs: 1}) {
		t.Fatalf("clear = %d %s", resp.StatusCode, body)
	}
	book, err := e.cat.GetBookByPath(context.Background(), libID, "Andy Weir/The Martian")
	if err != nil || book.ASIN != "" || book.Narrator != "" {
		t.Fatalf("book after clear = %+v %v, want the community values gone", book, err)
	}
	if runs, err := e.cat.ListMatchRuns(context.Background()); err != nil || len(runs) != 0 {
		t.Fatalf("runs after clear = %d %v", len(runs), err)
	}
	if _, body := e.do(t, "GET", "/api/v1/admin/audit", adminTok, ""); !strings.Contains(body, "book.match_clear") {
		t.Fatalf("audit = %s", body)
	}
}

// TestClearCommunityMatchesNoService: with no metadata service configured there
// are no runs, but a clear still works (community values outlive the service).
func TestClearCommunityMatchesNoService(t *testing.T) {
	t.Parallel()
	e := newTestEnvWith(t, func(c *config.Config) { c.Metadata.BaseURL = "" })
	adminTok, _, _ := adminAndMember(t, e)
	if e.api.meta != nil {
		t.Fatal("the test env has a metadata service")
	}
	if resp, body := e.do(t, "DELETE", "/api/v1/admin/community-matches", adminTok, ""); resp.StatusCode != http.StatusOK ||
		!strings.Contains(body, `"books":0`) {
		t.Fatalf("clear = %d %s", resp.StatusCode, body)
	}
}

// oneBookMatchEnv is a server whose community service answers works/match with
// worksMatch, an admin's token, and one library holding one book, "A/Book".
func oneBookMatchEnv(t *testing.T, worksMatch http.HandlerFunc) (*testEnv, string, int64) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/works/match", worksMatch)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	e := newTestEnvWith(t, func(c *config.Config) {
		c.Metadata.Enabled, c.Metadata.BaseURL = true, srv.URL
	})
	admin, _, _ := adminAndMember(t, e)
	ctx := context.Background()
	lib, err := e.cat.CreateLibrary(ctx, catalog.Library{Name: "Main", Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	b := catalog.Book{LibraryID: lib.ID, RelPath: "A/Book", Title: "Book", Author: "A", IsFolder: true, AddedAt: "2020-01-01"}
	if _, err := e.cat.UpsertBook(ctx, &b); err != nil {
		t.Fatal(err)
	}
	return e, admin, lib.ID
}

// A run the community service asked to wait (a 429's Retry-After) says until
// when, on the run and in the list, so the console can tell held progress from a
// stuck run (server#307); a run that isn't waiting carries no such field.
func TestMatchRunSaysItIsWaiting(t *testing.T) {
	t.Parallel()
	e, adminTok, _ := oneBookMatchEnv(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	resp, body := e.do(t, "POST", "/api/v1/admin/match-runs", adminTok, "")
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start = %d %s", resp.StatusCode, body)
	}
	run := decodeRun(t, body)
	if run.WaitingUntil != "" {
		t.Fatalf("a run just started is waiting until %q", run.WaitingUntil)
	}
	runURL := "/api/v1/admin/match-runs/" + strconv.FormatInt(run.ID, 10)
	t.Cleanup(func() {
		e.do(t, "POST", runURL+"/cancel", adminTok, "")
		e.api.matchRuns.Wait()
	})
	deadline := time.Now().Add(10 * time.Second)
	for run.WaitingUntil == "" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		_, body = e.do(t, "GET", runURL, adminTok, "")
		run = decodeRun(t, body)
	}
	until, err := time.Parse(time.RFC3339, run.WaitingUntil)
	if err != nil || !until.After(time.Now()) {
		t.Fatalf("waiting_until = %q, want a time ahead", run.WaitingUntil)
	}
	_, body = e.do(t, "GET", "/api/v1/admin/match-runs", adminTok, "")
	var list struct{ Runs []catalog.MatchRun }
	if err := json.Unmarshal([]byte(body), &list); err != nil || len(list.Runs) != 1 || list.Runs[0].WaitingUntil != run.WaitingUntil {
		t.Fatalf("list = %s, want the run waiting", body)
	}
}

func TestMatchProposalAPI(t *testing.T) {
	t.Parallel()
	e, admin, member, lib := newMatchRunEnv(t, "uk")
	// Indexed in NFC, asked for in NFD: the path's spelling is the index's.
	nfc := catalog.Book{LibraryID: lib, RelPath: "Émile/The Martian", Title: "The Martian", IsFolder: true,
		Author: "Andy Weir", Duration: 634 * 60, AddedAt: "2020-01-01"}
	if _, err := e.cat.UpsertBook(context.Background(), &nfc); err != nil {
		t.Fatal(err)
	}
	route := "/api/v1/admin/books/match-proposal?"
	base := route + "library_id=" + strconv.FormatInt(lib, 10) + "&work_id=the-martian"
	book := base + "&path=Andy%20Weir%2FThe%20Martian"
	for _, tc := range []struct {
		url, token string
		status     int
		code       string
	}{
		{book, member, 403, ""},
		{book, "", 401, ""},
		{route + "work_id=the-martian&path=Andy%20Weir%2FThe%20Martian", admin, 400, ""},
		{strings.Replace(book, "work_id=the-martian", "work_id=", 1), admin, 400, ""},
		{strings.Replace(book, "work_id=the-martian", "work_id=%01", 1), admin, 400, ""},
		{book + "&recording_id=%01", admin, 400, ""},
		{strings.Replace(book, "library_id="+strconv.FormatInt(lib, 10), "library_id=9999", 1), admin, 404, ""},
		{base + "&path=gone", admin, 404, "book_not_found"},
		{base + "&path=" + url.QueryEscape("Émile/The Martian"), admin, 200, ""},
		{strings.Replace(book, "work_id=the-martian", "work_id=missing", 1), admin, 404, "not_found"},
		{book + "&recording_id=gone", admin, 404, "not_found"},
		{book, admin, 200, ""},
		{base + "&path=Someone%2FObscure", admin, 200, ""},
		{book + "&recording_id=bray", admin, 200, ""},
	} {
		resp, body := e.do(t, "GET", tc.url, tc.token, "")
		if resp.StatusCode != tc.status {
			t.Fatalf("GET %s = %d %s, want %d", tc.url, resp.StatusCode, body, tc.status)
		}
		if tc.code != "" && !strings.Contains(body, `"code":"`+tc.code+`"`) {
			t.Fatalf("GET %s = %s, want code %s", tc.url, body, tc.code)
		}
		if tc.status == 200 {
			var p matchrun.BookProposal
			if err := json.Unmarshal([]byte(body), &p); err != nil {
				t.Fatal(err)
			}
			withRecording := strings.Contains(tc.url, "bray")
			if p.WorkID != "the-martian" || p.Values["title"] != "The Martian" || p.Set["description"] != "Stranded." ||
				!p.Match || !p.MatchAlone || (p.Set["asin"] == "B0UK000001") != withRecording || (p.RecordingID == "bray") != withRecording {
				t.Fatalf("unexpected proposal: %s", body)
			}
		}
	}
}

// TestMatchAcceptRefusedWhenTheBookChanged: the proposal carries the book's
// basis, and an Accept sending it back is refused (409 book_changed, nothing
// written) once the book was edited since, as another tab would; one sending
// the current basis, or none (a console open across an upgrade), is applied
// (server#607).
func TestMatchAcceptRefusedWhenTheBookChanged(t *testing.T) {
	t.Parallel()
	e, admin, _, lib := newMatchRunEnv(t, "uk")
	ctx := context.Background()
	const path = "Andy Weir/The Martian"
	bookURL := "/api/v1/admin/libraries/" + strconv.FormatInt(lib, 10) + "/book?path=" + url.QueryEscape(path)
	proposal := func() string {
		t.Helper()
		resp, body := e.do(t, "GET", "/api/v1/admin/books/match-proposal?library_id="+strconv.FormatInt(lib, 10)+
			"&work_id=the-martian&path="+url.QueryEscape(path), admin, "")
		var p matchrun.BookProposal
		if err := json.Unmarshal([]byte(body), &p); err != nil || resp.StatusCode != http.StatusOK || p.Basis == "" {
			t.Fatalf("proposal = %d %s, want one with a basis", resp.StatusCode, body)
		}
		return p.Basis
	}
	accept := func(basis string) (*http.Response, string) {
		t.Helper()
		return e.do(t, "PATCH", bookURL, admin, fmt.Sprintf(
			`{"set":{"description":"Stranded."},"source":"community","match":{"work_id":"the-martian","basis":%q}}`, basis))
	}
	state := func() *catalog.MatchState {
		t.Helper()
		st, err := e.cat.BookMatchState(ctx, lib, path)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}

	stale := proposal()
	if resp, body := e.do(t, "PATCH", bookURL, admin, `{"set":{"narrator":"Other Tab"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("other tab's edit = %d %s", resp.StatusCode, body)
	}
	resp, body := accept(stale)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(body, `"code":"book_changed"`) {
		t.Fatalf("accept with a stale basis = %d %s, want 409 book_changed", resp.StatusCode, body)
	}
	if st := state(); st.Fields[catalog.FieldNarrator].Value != "Other Tab" ||
		st.Fields[catalog.FieldDescription].Value == "Stranded." || st.Anchor.WorkID != "" {
		t.Fatalf("a refused accept changed the book: %+v", st)
	}

	if resp, body := accept(proposal()); resp.StatusCode != http.StatusOK {
		t.Fatalf("accept with the current basis = %d %s", resp.StatusCode, body)
	}
	if st := state(); st.Fields[catalog.FieldDescription].Value != "Stranded." || st.Anchor.WorkID != "the-martian" ||
		st.Fields[catalog.FieldNarrator].Value != "Other Tab" {
		t.Fatalf("after the accept: %+v", st)
	}

	// No basis: written as before, whatever changed since.
	if resp, body := e.do(t, "PATCH", bookURL, admin, `{"set":{"narrator":"Since"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("edit = %d %s", resp.StatusCode, body)
	}
	if resp, body := e.do(t, "PATCH", bookURL, admin,
		`{"set":{"publisher":"Old Console"},"source":"community","match":{"work_id":"the-martian"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("accept with no basis = %d %s", resp.StatusCode, body)
	}
	if st := state(); st.Fields[catalog.FieldPublisher].Value != "Old Console" {
		t.Fatalf("accept with no basis: %+v", st)
	}
}

// TestMatchRunPreviewRefusedWhileARunWorks: a review's count refuses, as its
// apply does, while another run is working (409 match_run_busy), and counts once
// that run is done (server#607).
func TestMatchRunPreviewRefusedWhileARunWorks(t *testing.T) {
	t.Parallel()
	entered, release := make(chan struct{}, 1), make(chan struct{})
	e, admin, lib := oneBookMatchEnv(t, func(w http.ResponseWriter, _ *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		_, _ = w.Write([]byte(`{"results":[]}`))
	})
	ctx := context.Background()
	ready, err := e.cat.StartMatchRun(ctx, catalog.MatchRun{Mode: catalog.MatchModeMatch, LibraryID: &lib, Total: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.cat.RecordMatchItem(ctx, ready, &catalog.MatchRunItem{LibraryID: lib, Path: "A/Book", Outcome: catalog.OutcomeAuto}); err != nil {
		t.Fatal(err)
	}
	if err := e.cat.FinishMatching(ctx, ready, catalog.MatchReady, ""); err != nil {
		t.Fatal(err)
	}
	preview := "/api/v1/admin/match-runs/" + strconv.FormatInt(ready, 10) + "/preview"

	if resp, body := e.do(t, "POST", "/api/v1/admin/match-runs", admin, ""); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start = %d %s", resp.StatusCode, body)
	}
	<-entered
	resp, body := e.do(t, "POST", preview, admin, `{"scope":"fill"}`)
	close(release)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(body, `"code":"match_run_busy"`) {
		t.Fatalf("preview while a run works = %d %s, want 409 match_run_busy", resp.StatusCode, body)
	}
	e.api.matchRuns.Wait()
	if resp, body := e.do(t, "POST", preview, admin, `{"scope":"fill"}`); resp.StatusCode != http.StatusOK ||
		!strings.Contains(body, `"apply_count":1`) {
		t.Fatalf("preview after the run = %d %s, want 200 counting the item", resp.StatusCode, body)
	}
}

func TestMatchRunPreviewCountsApplySelection(t *testing.T) {
	t.Parallel()
	e, admin, member, lib := newMatchRunEnv(t, "uk")
	ctx := context.Background()
	id, err := e.cat.StartMatchRun(ctx, catalog.MatchRun{Mode: catalog.MatchModeRefresh, Total: 5})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range []catalog.MatchRunItem{
		{Path: "excluded", Outcome: catalog.OutcomeAuto},
		{Path: "unchanged", Outcome: catalog.OutcomeAuto, Unchanged: []string{"fill"}},
		{Path: "confident", Outcome: catalog.OutcomeAuto},
		{Path: "chosen", Outcome: catalog.OutcomeReview},
		{Path: "ignored", Outcome: catalog.OutcomeReview},
	} {
		it.LibraryID = lib
		if err := e.cat.RecordMatchItem(ctx, id, &it); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.cat.FinishMatching(ctx, id, catalog.MatchReady, ""); err != nil {
		t.Fatal(err)
	}
	items, _, err := e.cat.ListMatchRunItems(ctx, id, "", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{}
	for _, it := range items {
		ids[it.Path] = it.ID
	}
	picks := fmt.Sprintf(`{"scope":"fill","include":[%d,%d,999],"exclude":[%d]}`, ids["chosen"], ids["chosen"], ids["excluded"])
	base := "/api/v1/admin/match-runs/" + strconv.FormatInt(id, 10)
	if resp, _ := e.do(t, "POST", base+"/preview", member, picks); resp.StatusCode != 403 {
		t.Fatalf("member = %d", resp.StatusCode)
	}
	resp, body := e.do(t, "POST", base+"/preview", admin, picks)
	var preview struct {
		ApplyCount int    `json:"apply_count"`
		Status     string `json:"status"`
	}
	if err := json.Unmarshal([]byte(body), &preview); err != nil || resp.StatusCode != 200 || preview.ApplyCount != 2 || preview.Status != catalog.MatchReady {
		t.Fatalf("preview = %d %s", resp.StatusCode, body)
	}
	// A run a stopped server left marked applying, nothing behind it: an apply
	// settles it ready and goes ahead, so its preview counts it the same.
	if err := e.cat.BeginApply(ctx, id, "fill", 2); err != nil {
		t.Fatal(err)
	}
	resp, body = e.do(t, "POST", base+"/preview", admin, picks)
	if err := json.Unmarshal([]byte(body), &preview); err != nil || resp.StatusCode != 200 || preview.ApplyCount != 2 || preview.Status != catalog.MatchReady {
		t.Fatalf("preview of a stuck applying run = %d %s", resp.StatusCode, body)
	}
	resp, body = e.do(t, "POST", base+"/apply", admin, picks)
	if resp.StatusCode != 202 || decodeRun(t, body).ApplyTotal != preview.ApplyCount {
		t.Fatalf("apply = %d %s", resp.StatusCode, body)
	}
	e.api.matchRuns.Wait()
}

// runAutoMatch starts the same scheduler as the launcher and joins its in-flight
// work before the test database closes.
func runAutoMatch(t *testing.T, a *API) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := a.StartAutoMatch(ctx)
	t.Cleanup(func() { cancel(); <-done })
}

func awaitAutoRun(t *testing.T, e *testEnv, mode string) catalog.MatchRun {
	t.Helper()
	var found catalog.MatchRun
	testwait.Eventually(t, "automatic "+mode, 90*time.Second, func() bool {
		runs, err := e.cat.ListMatchRuns(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, run := range runs {
			if run.Auto && run.Mode == mode && (run.Status == catalog.MatchReady || run.Status == catalog.MatchApplied) {
				st, err := e.api.autoMatch.Status(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				found = run
				return st.State == "idle"
			}
		}
		return false
	})
	return found
}

func TestAutoMatchOnAdd(t *testing.T) {
	t.Parallel()
	e, admin, _, lib := newMatchRunEnv(t, "uk")
	ctx := t.Context()
	setting := func(on bool) {
		t.Helper()
		resp, body := e.do(t, "PATCH", "/api/v1/admin/settings", admin, fmt.Sprintf(`{"metadata":{"auto_match":%t}}`, on))
		var settings struct{ Metadata map[string]any }
		decodeInto(t, body, &settings)
		if resp.StatusCode != http.StatusOK || settings.Metadata["auto_match"] != on {
			t.Fatalf("settings = %d %s", resp.StatusCode, body)
		}
	}
	setting(true) // the two books already here stay out of the batch
	runAutoMatch(t, e.api)
	add := func(path, title string) {
		t.Helper()
		_, err := e.cat.UpsertBook(ctx, &catalog.Book{LibraryID: lib, RelPath: path, IsFolder: true, Title: title, Author: "Tag Author", Duration: 634 * 60, AddedAt: "2026-01-01"})
		if err != nil {
			t.Fatal(err)
		}
	}
	add("New/Martian", "The Martian (tags)")
	add("New/Obscure", "Obscure")
	add("Edited/Martian", "Martian")
	if err := e.cat.EditBook(ctx, lib, "Edited/Martian", catalog.BookEdit{Set: map[string]string{"author": "My credit"}}); err != nil {
		t.Fatal(err)
	}
	list := func(state string, pending int) {
		t.Helper()
		resp, body := e.do(t, "GET", "/api/v1/admin/match-runs", admin, "")
		var envelope struct {
			Runs      []catalog.MatchRun
			AutoMatch struct {
				On      bool
				State   string
				Pending int
			} `json:"auto_match"`
		}
		decodeInto(t, body, &envelope)
		if resp.StatusCode != http.StatusOK || envelope.AutoMatch.State != state || envelope.AutoMatch.Pending != pending || envelope.AutoMatch.On != e.api.config().Metadata.AutoMatch {
			t.Fatalf("list = %d %s", resp.StatusCode, body)
		}
		if state == "idle" && (len(envelope.Runs) != 1 || !envelope.Runs[0].Auto) {
			t.Fatalf("runs = %s", body)
		}
	}
	list("waiting", 3)
	run := awaitAutoRun(t, e, catalog.MatchModeMatch)
	if run.Status != catalog.MatchApplied || run.Total != 3 || run.Counts.Applied != 2 || run.Counts.None != 1 || run.StartedBy != nil {
		t.Fatalf("automatic run %+v", run)
	}
	st, err := e.cat.BookMatchState(ctx, lib, "New/Martian")
	if err != nil || st.Anchor.How != catalog.MatchHowAuto || st.Title != "The Martian" || st.Fields["title"].Source != catalog.SourceCommunity || st.Fields["narrator"].Value != "R. C. Bray" {
		t.Fatalf("applied %+v %v", st, err)
	}
	var systemSet bool
	if err := e.db.QueryRowContext(ctx, `SELECT set_by IS NULL FROM book_matches WHERE library_id=? AND path=?`, lib, "New/Martian").Scan(&systemSet); err != nil || !systemSet {
		t.Fatalf("system set_by %t %v", systemSet, err)
	}
	if st, err = e.cat.BookMatchState(ctx, lib, "Edited/Martian"); err != nil || st.Author != "My credit" || st.Fields["narrator"].Source != catalog.SourceCommunity {
		t.Fatalf("locked %+v %v", st, err)
	}
	for _, path := range []string{"New/Obscure", "Andy Weir/The Martian"} {
		if m, err := e.cat.BookMatchAt(ctx, lib, path); err != nil || m != nil {
			t.Fatalf("unexpected match at %s: %+v %v", path, m, err)
		}
	}
	list("idle", 0)
	events, _, err := e.cat.ListAudit(ctx, catalog.AuditFilter{Area: "book"})
	if err != nil || len(events) != 1 || events[0].Action != "book.match_auto" || events[0].Via != catalog.ViaSystem || events[0].ActorID != nil {
		t.Fatalf("audit %+v %v", events, err)
	}
	want := map[string]any{"run": float64(run.ID), "mode": "match", "books": float64(3), "applied": float64(2), "held": float64(0)}
	if !maps.Equal(events[0].Details, want) {
		t.Fatalf("audit details %+v", events[0].Details)
	}
	setting(false)
	add("While off", "The Martian")
	list("idle", 0)
	setting(true)
	list("idle", 0)
}

func TestIdentifiedArrivalOnBookPage(t *testing.T) {
	t.Parallel()
	e, admin, _, lib := newMatchRunEnv(t, "uk")
	resp, body := e.do(t, "PATCH", "/api/v1/admin/settings", admin, `{"metadata":{"auto_match":true}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enable automatic matching: %d %s", resp.StatusCode, body)
	}
	for _, b := range []catalog.Book{
		{RelPath: "Known ASIN", Title: "File title", ASIN: "B0US000001"},
		{RelPath: "Unknown ASIN", Title: "The Martian by title", ASIN: "B0UNKNOWN1"},
	} {
		b.LibraryID, b.IsFolder, b.Duration = lib, true, 634*60
		if _, err := e.cat.UpsertBook(t.Context(), &b); err != nil {
			t.Fatal(err)
		}
	}
	runAutoMatch(t, e.api)
	run := awaitAutoRun(t, e, catalog.MatchModeRefresh)
	if run.Total != 2 || run.Counts.Applied != 1 || run.Counts.None != 1 {
		t.Fatalf("identifier refresh %+v", run)
	}
	for _, path := range []string{"Known ASIN", "Unknown ASIN"} {
		resp, body := e.do(t, "GET", bookEditURL(lib, path), admin, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("book page: %d %s", resp.StatusCode, body)
		}
		var detail catalog.AdminBookDetail
		decodeInto(t, body, &detail)
		m := detail.CommunityMatch
		if path == "Known ASIN" {
			if m == nil || m.How != catalog.MatchHowAuto || m.MatchedAt == "" || m.RecordingID != "bray" ||
				detail.Book.Title != "The Martian" || detail.Book.ASIN != "B0US000001" || detail.Fields["narrator"].Value != "R. C. Bray" {
				t.Fatalf("refreshed book: %s", body)
			}
		} else if m != nil || detail.Book.Title != "The Martian by title" || detail.Book.ASIN != "B0UNKNOWN1" {
			t.Fatalf("unknown identifier fell back to a title match: %s", body)
		}
	}
}

// The run history still answers when the automatic matching status can't be
// read: the console treats auto_match as optional, not the whole list.
func TestMatchRunsListWithoutAutoStatus(t *testing.T) {
	t.Parallel()
	e, admin, _, _ := newMatchRunEnv(t, "uk")
	// The status reads its state from server_state, the history does not.
	if _, err := e.db.ExecContext(t.Context(), `DROP TABLE server_state`); err != nil {
		t.Fatal(err)
	}
	resp, body := e.do(t, "GET", "/api/v1/admin/match-runs", admin, "")
	var list map[string]json.RawMessage
	decodeInto(t, body, &list)
	if resp.StatusCode != http.StatusOK || list["runs"] == nil || list["auto_match"] != nil {
		t.Fatalf("list = %d %s", resp.StatusCode, body)
	}
}

// While an outage holds automatic runs back, the list says until when and
// why, for the console's line; nothing while none holds.
func TestMatchRunsListShowsAutoBackoff(t *testing.T) {
	t.Parallel()
	e, admin, _, _ := newMatchRunEnv(t, "uk")
	type status struct {
		RetryAt     *time.Time `json:"retry_at"`
		RetryReason string     `json:"retry_reason"`
	}
	read := func() status {
		t.Helper()
		resp, body := e.do(t, "GET", "/api/v1/admin/match-runs", admin, "")
		var list struct {
			AutoMatch *status `json:"auto_match"`
		}
		decodeInto(t, body, &list)
		if resp.StatusCode != http.StatusOK || list.AutoMatch == nil {
			t.Fatalf("list = %d %s", resp.StatusCode, body)
		}
		return *list.AutoMatch
	}
	if st := read(); st.RetryAt != nil || st.RetryReason != "" {
		t.Fatalf("no hold: %+v", st)
	}
	at := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	if err := e.cat.UpdateAutoMatch(t.Context(), func(s *catalog.AutoMatchState) {
		s.RetryAfter, s.RetryReason = at, "metadata_unavailable"
	}); err != nil {
		t.Fatal(err)
	}
	if st := read(); st.RetryAt == nil || !st.RetryAt.Equal(at) || st.RetryReason != "metadata_unavailable" {
		t.Fatalf("hold: %+v", st)
	}
}

// TestMatchCoverRefusedWhenTheCoverChanged: the proposal carries the book's
// cover version, and the dialog's community cover sending it back is refused
// (409 book_changed, nothing fetched or written) once another tab uploaded a
// cover since; one sending the current version is kept over that cover, and
// one sending none (a console open across an upgrade) is kept as before
// (server#706).
func TestMatchCoverRefusedWhenTheCoverChanged(t *testing.T) {
	t.Parallel()
	e, admin, _, lib := newMatchRunEnv(t, "uk")
	host, community := coverHost(t)
	e.api.fetchCover = loopbackFetch
	ctx := context.Background()
	const path = "Andy Weir/The Martian"
	coverURL := "/api/v1/admin/libraries/" + strconv.FormatInt(lib, 10) + "/cover/community?path=" + url.QueryEscape(path)
	proposal := func() string {
		t.Helper()
		resp, body := e.do(t, "GET", "/api/v1/admin/books/match-proposal?library_id="+strconv.FormatInt(lib, 10)+
			"&work_id=the-martian&path="+url.QueryEscape(path), admin, "")
		var p matchrun.BookProposal
		if err := json.Unmarshal([]byte(body), &p); err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(body, `"cover_version":`) {
			t.Fatalf("proposal = %d %s, want one with a cover_version", resp.StatusCode, body)
		}
		return p.CoverVersion
	}
	take := func(version *string) (*http.Response, string) {
		t.Helper()
		req := map[string]any{"url": host.URL + "/small.jpg"}
		if version != nil {
			req["cover_version"] = *version
		}
		return e.do(t, "PUT", coverURL, admin, mustJSON(t, req))
	}
	stored := func() []byte {
		t.Helper()
		cv, err := e.cat.Cover(ctx, lib, path)
		if err != nil {
			t.Fatal(err)
		}
		return cv.Data
	}

	stale := proposal()
	uploaded := testImage(t, 64, 64, false)
	if err := e.cat.SetCover(ctx, lib, path, uploaded, e.adminID, catalog.SourceEdited); err != nil {
		t.Fatal(err)
	}
	resp, body := take(&stale)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(body, `"code":"book_changed"`) {
		t.Fatalf("cover with a stale version = %d %s, want 409 book_changed", resp.StatusCode, body)
	}
	if !bytes.Equal(stored(), uploaded) {
		t.Fatal("a refused community cover replaced the upload")
	}

	current := proposal()
	if current == stale {
		t.Fatalf("the upload left the proposal's cover_version at %q", stale)
	}
	if resp, body := take(&current); resp.StatusCode != http.StatusOK {
		t.Fatalf("cover with the current version = %d %s", resp.StatusCode, body)
	}
	if !bytes.Equal(stored(), community) {
		t.Fatal("the community cover was not kept over the upload")
	}

	// No version: kept as before, whatever changed since.
	if err := e.cat.SetCover(ctx, lib, path, uploaded, e.adminID, catalog.SourceEdited); err != nil {
		t.Fatal(err)
	}
	if resp, body := take(nil); resp.StatusCode != http.StatusOK || !bytes.Equal(stored(), community) {
		t.Fatalf("cover with no version = %d %s, want it kept", resp.StatusCode, body)
	}
}
