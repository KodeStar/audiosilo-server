package api

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"testing"

	"github.com/kodestar/audiosilo-meta/pkg/model"

	"github.com/kodestar/audiosilo-server/internal/bridge"
	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/metadata"
)

// The Bridge estimate's golden (server#638): GET /admin/bridge/estimate, a
// console route the player's admin-only Generate reads too, so the player's
// parity test pins its BridgeEstimate against it.

// newWireEstimateEnv: a paired Bridge with figures, mapping the library
// writable, and a numbered series Saga around Saga/4: Saga/1 with the
// community's recaps, Saga/1.5 with none (an earlier book still to generate),
// Saga/2 with generated recaps, Saga/3 with a generate job queued, Saga/3.5
// busy with a chapter detection, Saga/4 (a folder holding an ebook) with a
// hand-placed summary-only recaps.json, and Saga/5 after it. It returns the
// estimate's URL for Saga/4.
func newWireEstimateEnv(t *testing.T) (*bridgeEnv, string) {
	t.Helper()
	return newWireEstimateEnvOn(t, 0)
}

// newWireEstimateEnvOn is newWireEstimateEnv over a metadata service whose
// lookups answer lookupCode (0: as usual).
func newWireEstimateEnvOn(t *testing.T, lookupCode int) (*bridgeEnv, string) {
	t.Helper()
	ctx := context.Background()
	b := newBridgeEnvOn(t, newMetaEnv(t, true, lookupCode))
	root := t.TempDir()
	writeMap(t, root, "Saga/4/Book.epub", testEpub(t, false))
	if _, err := b.db.ExecContext(ctx, `UPDATE libraries SET root = ? WHERE id = ?`, root, b.lib.ID); err != nil {
		t.Fatal(err)
	}
	for _, bk := range []catalog.Book{
		{RelPath: "Saga/1", SeriesIndex: 1, ASIN: "B00FLIJJSY"},
		{RelPath: "Saga/1.5", SeriesIndex: 1.5},
		{RelPath: "Saga/2", SeriesIndex: 2},
		{RelPath: "Saga/3", SeriesIndex: 3},
		{RelPath: "Saga/3.5", SeriesIndex: 3.5},
		{RelPath: "Saga/4", SeriesIndex: 4, IsFolder: true},
		{RelPath: "Saga/5", SeriesIndex: 5},
	} {
		bk.LibraryID, bk.Title, bk.Series, bk.Duration, bk.AddedAt = b.lib.ID, "Book "+bk.RelPath, "Saga", 3600, "2020-01-01"
		if bk.RelPath == "Saga/4" && lookupCode != 0 {
			bk.ASIN = "B0DOWN0004" // asked about, and the lookup fails: community_unknown
		}
		if _, err := b.cat.UpsertBook(ctx, &bk); err != nil {
			t.Fatal(err)
		}
	}
	sig := metadata.AttachmentRecaps + ":1:1"
	if err := b.cat.SetAttachments(ctx, b.lib.ID, map[string]catalog.AttachmentsReading{
		"Saga/2": {Sig: sig, Files: metadata.AttachmentFiles{Recaps: &model.Recaps{Recaps: []model.Recap{{Text: "So far."}}}}},
		"Saga/4": {Sig: sig, Files: metadata.AttachmentFiles{Recaps: &model.Recaps{InShort: "Short."}}},
	}); err != nil {
		t.Fatal(err)
	}
	b.beatDetect(t, true)
	if resp, body := b.queueDetect(t, b.adminTok, "Saga/3.5", ""); resp.StatusCode != http.StatusCreated {
		t.Fatalf("queue a detect for Saga/3.5: %d %s", resp.StatusCode, body)
	}
	b.beatWith(t, true, true, sidecarsEstimates)
	if resp, body := b.queueSidecars(t, b.lib.ID, "Saga/3", `{}`); resp.StatusCode != http.StatusCreated {
		t.Fatalf("queue Saga/3: %d %s", resp.StatusCode, body)
	}
	return b, fmt.Sprintf("/api/v1/admin/bridge/estimate?library_id=%d&path=%s&kind=%s", b.lib.ID, url.QueryEscape("Saga/4"), bridge.KindSidecars)
}

// newWireEstimateOutageEnv is newWireEstimateEnv with the community's lookups
// failing and Saga/4 given an identifier to ask about: has.community_unknown,
// and Saga/1 and Saga/4 unknown.
func newWireEstimateOutageEnv(t *testing.T) (*bridgeEnv, string) {
	t.Helper()
	return newWireEstimateEnvOn(t, http.StatusServiceUnavailable)
}

// wireEstimateBody answers the estimate as the console asks for it, beating
// first: the Bridge is online only within bridge.OnlineWindow of a heartbeat,
// and the env was built before every case ran.
func wireEstimateBody(b *bridgeEnv, u string) func(*testing.T) string {
	return func(t *testing.T) string {
		t.Helper()
		b.beatWith(t, true, true, sidecarsEstimates)
		return wireOK(t, b.testEnv, "GET", u, b.adminTok, "")
	}
}

// The env is what its golden says: the book's ebook is the source, the one
// missing book before it is earlier, and the busy one isn't.
func TestWireEstimateEnv(t *testing.T) {
	t.Parallel()
	b, u := newWireEstimateEnv(t)
	var est bridgeEstimate
	decodeInto(t, wireEstimateBody(b, u)(t), &est)
	if est.Source != bridge.SourceEbook || est.Series.block == nil || len(est.Earlier) != 1 || est.Earlier[0].Path != "Saga/1.5" {
		t.Fatalf("estimate = %+v", est)
	}
	if got := seriesStates(est); !slices.Contains(got, "Saga/3.5=busy") {
		t.Fatalf("series = %v, want Saga/3.5 busy", got)
	}
}
