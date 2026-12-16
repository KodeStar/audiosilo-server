package api

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/kodestar/audiosilo-server/internal/auth"
	"github.com/kodestar/audiosilo-server/internal/kosync"
	"github.com/kodestar/audiosilo-server/internal/podcast/feed"
)

// KOReader sync (v2.8.0 B1, capability kosync, server#234): the routes of
// KOReader's "custom sync server", answered exactly as KOReader 2026.07.1 reads
// them (the spike's observations), outside /api/v1 at kosyncPath. Transport
// only: the credential is auth's (reader.go), the place's movement kosync's.
//
//	GET  /kosync/users/auth                    200 {"authorized":"OK"}
//	POST /kosync/users/create                  402 registration is off (no token)
//	PUT  /kosync/syncs/progress                200 {"document","timestamp"}
//	GET  /kosync/syncs/progress/{document}     200 the place, or {} for none
//
// Every answer is JSON and no-store. Every 401 is {"message":"Unauthorized"}
// (KOReader shows the message and does not queue the push), marked as the
// server's own like every 401. A PUT is 200 whenever it authenticates and its
// body is valid, an unknown or out-of-scope document included (stored
// nothing): KOReader queues anything but 200 or 401 for four weeks. A GET with
// nothing to say is 200 {} (KOReader's "no progress"; a 404 shows a generic
// error).

// kosyncPath is where KOReader's custom sync server points (with or without a
// trailing slash: KOReader appends its paths without doubling one).
const kosyncPath = "/kosync"

// Limits of a push's fields (PUT /syncs/progress).
const (
	kosyncBodyMax     = 16 << 10
	kosyncProgressMax = 2048
	kosyncDeviceMax   = 200
	// kosyncDeviceIDMax keeps "koreader:" + the id within a reading place's
	// device id (catalog.MaxDeviceIDBytes).
	kosyncDeviceIDMax = 190
)

// kosyncRegistration is POST /users/create's refusal, shown on the device
// verbatim (KOReader reads the body's message on this route only for 201 and
// 402; any other status shows "Unknown server error").
const kosyncRegistration = "Registration is disabled. Make an e-reader token in AudioSilo (You > Account > E-readers)."

// requireReaderAuth authenticates KOReader's x-auth-user and x-auth-key as an
// e-reader token (auth.ResolveReaderKey: the key is 32 lower-case hex or a 401
// before any lookup; the username required, not checked), and nothing else: a
// session, API key, cast, feed or Bridge token is a 401 here, Authorization
// and ?token= are never read. It is requireAuth's sequence (the address
// refused while its bucket is empty and charged for a failure, then the
// credential's own bucket), and its 401 is KOReader's shape. Never logs the
// key. Used ONLY on the kosync routes.
func (a *API) requireReaderAuth(next http.HandlerFunc) http.Handler {
	return authHandler{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		noStore(w)
		if ctx, ok := a.limitedBy(w, r, a.tokenLimiter, func() (context.Context, string, error) { return a.authenticateReader(r) },
			a.refuseReader, nil); ok {
			next(w, r.WithContext(ctx))
		}
	})}
}

// authenticateReader is authenticate for requireReaderAuth: KOReader's headers
// only.
func (a *API) authenticateReader(r *http.Request) (context.Context, string, error) {
	return a.authenticateReaderKey(r, r.Header.Get("X-Auth-User"), r.Header.Get("X-Auth-Key"))
}

// authenticateReaderKey is authenticateReader's and authenticateOPDS's
// lookup: user and key (the MD5 KOReader sends, or the OPDS password's)
// resolved as an e-reader token (auth.ResolveReaderKey), as authenticate
// answers.
func (a *API) authenticateReaderKey(r *http.Request, user, key string) (context.Context, string, error) {
	if user == "" || key == "" {
		return nil, "missing credentials", nil
	}
	u, cred, err := a.auth.ResolveReaderKey(r.Context(), user, key, requestPresence(r))
	if err != nil {
		return nil, "invalid credentials", err
	}
	return withCredential(r.Context(), u, cred), "", nil
}

// refuseReader is refuseToken in KOReader's shape: a refused or missing
// credential is 401 {"message":"Unauthorized"}, one the server could not check
// a 503 KOReader queues and sends again.
func (a *API) refuseReader(w http.ResponseWriter, r *http.Request, _ string, err error) {
	if err == nil || errors.Is(err, auth.ErrInvalidToken) {
		writeNoStore(w, http.StatusUnauthorized, kosyncMessage("Unauthorized"))
		return
	}
	if r.Context().Err() == nil {
		a.log.Warn("e-reader token check failed", "path", r.URL.Path, "err", err)
	}
	writeNoStore(w, http.StatusServiceUnavailable, kosyncMessage("Could not check the token, try again."))
}

// kosyncMessage is KOReader's error body.
func kosyncMessage(msg string) map[string]any { return map[string]any{"message": msg} }

// readerOf is who a kosync request acts for (its token's owner, scoped as their
// session would be: a kid's own grants, a household member's rule).
func readerOf(ctx context.Context) kosync.Reader {
	cred := credentialFrom(ctx)
	return kosync.Reader{Caller: callerOf(ctx), TokenID: cred.ID, TokenName: cred.DeviceName}
}

// handleKosyncAuth answers KOReader's Login: the token is good.
func (a *API) handleKosyncAuth(w http.ResponseWriter, _ *http.Request) {
	writeNoStore(w, http.StatusOK, map[string]string{"authorized": "OK"})
}

// handleKosyncRegister answers KOReader's Register (unauthenticated): no
// account is made here, a token is made in AudioSilo. 402 with a code and
// kosyncRegistration.
func (a *API) handleKosyncRegister(w http.ResponseWriter, _ *http.Request) {
	writeNoStore(w, http.StatusPaymentRequired, map[string]any{"code": 2002, "message": kosyncRegistration})
}

// kosyncPushBody is PUT /syncs/progress's body. Unknown fields (metadata, any
// KOReader adds later) are ignored; percentage is a pointer so a missing one is
// refused.
type kosyncPushBody struct {
	Document   string   `json:"document"`
	Progress   string   `json:"progress"`
	Percentage *float64 `json:"percentage"`
	Device     string   `json:"device"`
	DeviceID   string   `json:"device_id"`
}

// checkKosyncPush is a push body's refusal ("" when valid): a 32-hex document,
// a progress of at most 2048 bytes, a percentage in [0, 1], a device id of 1 to
// 190 bytes and a device of at most 200.
func checkKosyncPush(b kosyncPushBody) string {
	switch {
	case !kosyncDocument(b.Document):
		return "document must be 32 hex characters"
	case len(b.Progress) > kosyncProgressMax:
		return "progress is too long"
	case b.Percentage == nil || math.IsNaN(*b.Percentage) || *b.Percentage < 0 || *b.Percentage > 1:
		return "percentage must be from 0 to 1"
	case b.DeviceID == "" || len(b.DeviceID) > kosyncDeviceIDMax:
		return "device_id must be 1 to 190 bytes"
	case len(b.Device) > kosyncDeviceMax:
		return "device is too long"
	}
	return ""
}

// kosyncDocument reports whether doc is a KOReader document id: 32 hex
// characters (KOReader's partial MD5), either case.
func kosyncDocument(doc string) bool { return feed.ValidHex(strings.ToLower(doc), 32) }

// handleKosyncPush stores KOReader's push (kosync.Service.Push): 200
// {"document","timestamp"} for every authenticated, valid push, whether or not
// it stored a place; 400 {"message"} for an invalid body.
func (a *API) handleKosyncPush(w http.ResponseWriter, r *http.Request) {
	var body kosyncPushBody
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, kosyncBodyMax))
	if err := dec.Decode(&body); err != nil {
		writeNoStore(w, http.StatusBadRequest, kosyncMessage("invalid request"))
		return
	}
	if msg := checkKosyncPush(body); msg != "" {
		writeNoStore(w, http.StatusBadRequest, kosyncMessage(msg))
		return
	}
	if _, err := a.kosync.Push(r.Context(), readerOf(r.Context()), kosync.Push{Document: strings.ToLower(body.Document),
		Progress: body.Progress, Percentage: *body.Percentage, Device: body.Device, DeviceID: body.DeviceID}); err != nil {
		a.writeKosyncError(w, r, "kosync push failed", err)
		return
	}
	writeNoStore(w, http.StatusOK, map[string]any{"document": body.Document, "timestamp": time.Now().Unix()})
}

// handleKosyncPull answers KOReader's pull (kosync.Service.Pull): the place, or
// 200 {} when there is none to give; 400 for a document that isn't 32 hex.
func (a *API) handleKosyncPull(w http.ResponseWriter, r *http.Request) {
	doc := r.PathValue("document")
	if !kosyncDocument(doc) {
		writeNoStore(w, http.StatusBadRequest, kosyncMessage("document must be 32 hex characters"))
		return
	}
	place, err := a.kosync.Pull(r.Context(), readerOf(r.Context()), strings.ToLower(doc))
	if err != nil {
		a.writeKosyncError(w, r, "kosync pull failed", err)
		return
	}
	if place == nil {
		writeNoStore(w, http.StatusOK, struct{}{})
		return
	}
	place.Document = doc
	writeNoStore(w, http.StatusOK, place)
}

// writeKosyncError answers a push or pull that failed (the database, the
// request's deadline): 500 {"message"}, logged unless the client left. KOReader
// queues the push and tries again.
func (a *API) writeKosyncError(w http.ResponseWriter, r *http.Request, what string, err error) {
	if !requestGaveUp(r) {
		a.log.Warn(what, "user", userFrom(r.Context()).ID, "err", err)
	}
	writeNoStore(w, http.StatusInternalServerError, kosyncMessage("Something went wrong, try again."))
}
