package api

import (
	"net/http"
	"time"

	"github.com/kodestar/audiosilo-server/internal/catalog"
)

// The books whose transcripts the paired Bridge holds (Bridge Phase 3d): the
// read-along estimate says whether making a book's read-along from its
// narration reuses a kept transcript or transcribes it again. Transport only:
// the list is catalog.PutBridgeTranscripts'.

// maxBridgeTranscripts bounds PUT /bridge/transcripts' list, and
// maxBridgeTranscriptsBytes its body (a list of 20000 books at an ordinary
// path's length is a few MB).
const (
	maxBridgeTranscripts      = 20000
	maxBridgeTranscriptsBytes = 16 << 20
)

// bridgeTranscriptsBody is PUT /bridge/transcripts' body.
type bridgeTranscriptsBody struct {
	Books []bridgeTranscriptRow `json:"books"`
}

type bridgeTranscriptRow struct {
	LibraryID int64  `json:"library_id"`
	Path      string `json:"path"`
	Until     string `json:"until"`
}

// handleBridgeTranscripts serves PUT /bridge/transcripts {"books": [{library_id,
// path, until}]}: the whole list of books whose transcripts the Bridge holds,
// replacing the last (204). Each row names a library (> 0), a book's path (1 to
// catalog.MaxPathBytes bytes, cleaned) and an RFC 3339 time; at most
// maxBridgeTranscripts rows. Anything else is 400 and records nothing; a row
// naming a library the server doesn't have is left out.
func (a *API) handleBridgeTranscripts(w http.ResponseWriter, r *http.Request) {
	var body bridgeTranscriptsBody
	if !decodeBody(w, r, &body, maxBridgeTranscriptsBytes) {
		return
	}
	if body.Books == nil {
		writeError(w, http.StatusBadRequest, "books is required")
		return
	}
	if len(body.Books) > maxBridgeTranscripts {
		writeErrorCode(w, http.StatusBadRequest, codeTooLarge, "at most 20000 books")
		return
	}
	rows := make([]catalog.BridgeTranscript, 0, len(body.Books))
	for _, b := range body.Books {
		p := catalog.CleanRelPath(b.Path)
		until, err := time.Parse(time.RFC3339, b.Until)
		switch {
		case len(b.Path) > catalog.MaxPathBytes:
			writeError(w, http.StatusBadRequest, msgPathTooLong)
			return
		case b.LibraryID <= 0 || p == "" || err != nil:
			writeError(w, http.StatusBadRequest, "each book needs a library_id, a path and an RFC 3339 until")
			return
		}
		rows = append(rows, catalog.BridgeTranscript{LibraryID: b.LibraryID, Path: p, Until: until})
	}
	if err := a.cat.PutBridgeTranscripts(r.Context(), rows); err != nil {
		a.writeCatalogError(w, err, "record bridge transcripts failed", "could not record the transcripts")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
