package api

import (
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/kodestar/audiosilo-server/internal/auth"
)

// E-reader tokens (v2.8.0 B1, server#234): a person's own credentials for
// KOReader sync (kosyncPath) and the OPDS catalog (opdsPath, B2), made, listed and ended by them from a session
// (the player's You > Account > E-readers, B3). A household member's are also listed and ended by their
// owner (/me/household/members/{id}/reader-tokens, handlers_members.go, server#702). Transport only: auth's
// reader.go.
//
//	GET    /me/reader-tokens        {"username","kosync_path","opds_path","readers":[ReaderToken]}
//	POST   /me/reader-tokens        201 {"secret","username","kosync_path","opds_path","reader"}; body {"name"}
//	DELETE /me/reader-tokens/{id}   204; 404 for anything but the caller's live token
//
// A session only (denyAPIKey: a key never mints, lists or ends a credential
// here), a kid's too (owner answer Q1: the token reaches only the kid's books);
// a demo account is refused (403 demo_account). Paths are relative: the player
// prefixes the address it reaches the server at, as it does the calendar link.

// maxReaderNameLen caps an e-reader token's name (as an API key's label).
const maxReaderNameLen = maxAPIKeyLabelLen

// codeReaderLimit is the 409 of a mint past auth.MaxReaderTokens live tokens.
const codeReaderLimit = "reader_limit"

// readerTokens is GET /me/reader-tokens' answer.
type readerTokens struct {
	Username   string             `json:"username"`
	KosyncPath string             `json:"kosync_path"`
	OPDSPath   string             `json:"opds_path"`
	Readers    []auth.ReaderToken `json:"readers"`
}

// readerTokenMinted is POST /me/reader-tokens' answer: the secret, shown once.
type readerTokenMinted struct {
	Secret     string           `json:"secret"`
	Username   string           `json:"username"`
	KosyncPath string           `json:"kosync_path"`
	OPDSPath   string           `json:"opds_path"`
	Reader     auth.ReaderToken `json:"reader"`
}

// handleListReaderTokens lists the caller's live e-reader tokens (never a
// secret), newest first, with the username and the paths KOReader is set up
// with (sync and the catalog).
func (a *API) handleListReaderTokens(w http.ResponseWriter, r *http.Request) {
	if denyAPIKey(w, r) {
		return
	}
	full := a.nonDemoAccount(w, r)
	if full == nil {
		return
	}
	readers, err := a.auth.ListReaderTokens(r.Context(), full.ID)
	if err != nil {
		a.log.Warn("list e-reader tokens failed", "user", full.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "could not list e-reader tokens")
		return
	}
	writeJSON(w, http.StatusOK, readerTokens{Username: full.Username, KosyncPath: kosyncPath, OPDSPath: opdsPath, Readers: readers})
}

// handleCreateReaderToken makes an e-reader token named by the body's name
// (trimmed, 1 to 100 characters) from the request's session (the device it was
// made on is recorded: auth.IssueReaderToken). 400 for a bad name, 403 for an
// API key or a demo account, 409 reader_limit at auth.MaxReaderTokens live
// ones, 401 when the session was signed out since the check. The answer holds a
// secret: no-store.
func (a *API) handleCreateReaderToken(w http.ResponseWriter, r *http.Request) {
	if denyAPIKey(w, r) {
		return
	}
	full := a.gateSelfService(w, r)
	if full == nil {
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &req, 0); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	if utf8.RuneCountInString(name) > maxReaderNameLen {
		writeError(w, http.StatusBadRequest, "name is too long")
		return
	}
	secret, reader, err := a.auth.IssueReaderToken(r.Context(), full.ID, credentialFrom(r.Context()).ID, name)
	if writeSessionEnded(w, err) {
		return
	}
	if errors.Is(err, auth.ErrReaderLimit) {
		writeErrorCode(w, http.StatusConflict, codeReaderLimit, "you have the most e-reader tokens one person can have: end one first")
		return
	}
	if err != nil {
		a.log.Warn("make e-reader token failed", "user", full.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "could not make an e-reader token")
		return
	}
	writeNoStore(w, http.StatusCreated, readerTokenMinted{Secret: secret, Username: full.Username,
		KosyncPath: kosyncPath, OPDSPath: opdsPath, Reader: reader})
}

// handleRevokeReaderToken ends one of the caller's e-reader tokens by id (its
// sync places go with it). Owner- and kind-scoped: another person's, a session
// or API key's, an unknown or an ended id is 404 and untouched.
func (a *API) handleRevokeReaderToken(w http.ResponseWriter, r *http.Request) {
	if denyAPIKey(w, r) {
		return
	}
	full := a.gateSelfService(w, r)
	if full == nil {
		return
	}
	id, ok := pathID(w, r, "id", "invalid e-reader token id")
	if !ok {
		return
	}
	err := a.auth.RevokeReaderToken(r.Context(), full.ID, id)
	if errors.Is(err, auth.ErrNotFound) {
		writeError(w, http.StatusNotFound, "e-reader token not found")
		return
	}
	if err != nil {
		a.log.Warn("end e-reader token failed", "user", full.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "could not end the e-reader token")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
