package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/kodestar/audiosilo-server/internal/auth"
	"github.com/kodestar/audiosilo-server/internal/media"
)

// pairingTTL bounds how long an UNLINKED pairing token is valid (/auth/pair,
// demo sessions, a household member's own device from POST
// /me/household/members/{id}/pair). Tokens minted by redeeming a code get their
// lifetime from internal/auth instead: invite-derived ones inherit the invite's
// own expiry - so the QR built from one stays scannable for as long as the
// invite is redeemable - and recovery-derived ones carry a short TTL of their
// own.
const pairingTTL = 10 * time.Minute

// minPairingTTL is the shortest life POST /auth/pair gives a token asked for a
// shorter one (ttl_seconds): enough to open a tab and exchange it.
const minPairingTTL = 30 * time.Second

// pairTTL is the life of a token POST /auth/pair mints: pairingTTL, or the
// ttl_seconds asked for, clamped to [minPairingTTL, pairingTTL] (a caller can
// shorten a token's life, never lengthen it).
func pairTTL(seconds *int) time.Duration {
	switch {
	case seconds == nil || *seconds >= int(pairingTTL/time.Second):
		return pairingTTL
	case *seconds <= int(minPairingTTL/time.Second):
		return minPairingTTL
	}
	return time.Duration(*seconds) * time.Second
}

// handleServerInfo reports server identity and capabilities. Public so a client
// can discover the server before authenticating; a future federation/directory
// layer can build on it.
func (a *API) handleServerInfo(w http.ResponseWriter, r *http.Request) {
	bridgeOn := a.bridgeOnline(r.Context())
	caps := a.coreCapabilities(bridgeOn)
	// Each managed module's flag: on AND its Bridge requirement met (modules.go).
	for _, m := range a.modules {
		caps[m.ID] = a.moduleActive(m, bridgeOn)
	}
	info := map[string]any{
		"name":         a.config().DisplayName(),
		"server_id":    a.config().ServerID, // stable per-install identity; clients key per-server state on it
		"version":      Version,
		"api":          "v1",
		"capabilities": caps,
		"auth":         a.authMethods(caps["oidc"]),
		// The rendition kinds GET /stream?rendition= serves (Track W2), [] while
		// capabilities.renditions is false.
		"renditions": a.renditionKinds(),
		// The gated content kinds a client may list in X-AudioSilo-Accepts
		// (auth.ContentKinds, server#736).
		"accepts": auth.ContentKinds,
		"demo": map[string]bool{
			"enabled": a.config().Demo.Enabled, // clients show a "Try the demo" affordance
		},
	}
	// The online Bridge's version and features (its job families, plus
	// contribute), only while capabilities.bridge is true, and only to a
	// signed-in caller (any role, not a demo account): the clients that read it
	// (the player's admin-only generate action, the console) ask with their
	// token, and an anonymous caller learns no more than the flags.
	if bridgeOn != nil && a.signedIn(r) {
		info["bridge"] = bridgeOn
	}
	writeJSON(w, http.StatusOK, info)
}

// authMethods is GET /server's auth block: the sign-in methods, "oidc" and the
// provider's button name (auth.oidc.name) only while single sign-on can run
// (oidcOn, the capability's value).
func (a *API) authMethods(oidcOn bool) map[string]any {
	out := map[string]any{"methods": []string{"auth_code", "password"}}
	if oidcOn {
		out["methods"] = []string{"auth_code", "password", "oidc"}
		out["oidc"] = map[string]string{"name": a.oidc.name}
	}
	return out
}

// renditionKinds are the rendition kinds this server serves now: none while
// renditions are off.
func (a *API) renditionKinds() []string {
	if !a.renditionsOn() {
		return []string{}
	}
	return []string{media.RenditionWatch}
}

// signedIn reports whether r carries a session or an API key the server
// accepts (Authorization header only) of an account that isn't a demo one
// (anyone can get one of those while the demo is on), for a public route that
// says more to a signed-in caller. A missing or refused token is simply
// anonymous, never a 401, and the check records nothing (auth.Peek), so the
// public route never waits on the writer.
func (a *API) signedIn(r *http.Request) bool {
	tok := bearerToken(r, false)
	if tok == "" {
		return false
	}
	u, err := a.auth.Peek(r.Context(), tok, sessionOrAPI...)
	return err == nil && !u.IsDemo
}

// coreCapabilities are GET /server's capability flags other than the managed
// modules' (a module may not take one of these names: modules.Validate).
// bridgeOn is the online Bridge, or nil.
func (a *API) coreCapabilities(bridgeOn *bridgeInfo) map[string]bool {
	return map[string]bool{
		"admin_ui":                true,                 // baked-in admin console at /admin
		"web_player":              a.playerSource != "", // web player served at /web (when web_dir is populated)
		"transcode":               a.ffmpeg != "",       // on-the-fly MP3 transcoding via ffmpeg
		"upload":                  false,                // Phase B
		"websocket":               false,                // Phase C
		"api_keys":                true,                 // user-minted personal access tokens (POST /auth/tokens)
		"export":                  true,                 // admin library export (GET /admin/libraries/{id}/export)
		"metadata":                a.metadataOn(),       // community metadata lookup (GET /libraries/{id}/meta); runtime-toggleable
		"meta_bundle":             a.metadataOn(),       // /libraries/{id}/meta?include=previous&spoilers=hide
		"meta_covers":             a.metadataOn(),       // community covers from this server (GET /libraries/{id}/meta/cover)
		"other_recordings":        a.metadataOn(),       // other recordings of a work together: Book.work_id, /item other_recordings, /meta local_others
		"person_portraits":        a.metadataOn(),       // community people's portraits: GET /people/portraits, GET /meta/portrait (?token= works)
		"person_descriptions":     a.metadataOn(),       // community people's descriptions, with their portraits, by name and role: GET /people/profile
		"browse_people":           true,                 // player browse lists (GET /libraries/{id}/authors|narrators|series, /books?narrator=)
		"series_memberships":      true,                 // books in several series: memberships=1 on /books?series= and /series, Book.series_list
		"series_books":            true,                 // the first page of several series' books in one request (GET /libraries/{id}/series/books)
		"cover_sizes":             true,                 // cover thumbnails (GET /libraries/{id}/cover?size=96|160|320|640)
		"next_book":               true,                 // what to play after a book (GET /libraries/{id}/next)
		"podcast_fetch":           true,                 // on-demand podcast fetch/status (GET/POST /libraries/{id}/podcasts/fetch; 503 fetch on /stream)
		"podcast_discovery":       a.discoveryOn(),      // podcast directory search (/podcasts/discovery/*): discovery enabled at start AND the podcasts module on
		"podcast_opml":            true,                 // OPML subscription transfer (POST /podcasts/opml/import needs the module, GET /podcasts/opml/export does not)
		"podcast_request_dismiss": true,                 // DELETE /podcasts/requests/{id}: a listener removes their failed or cancelled follow request (works with the module off); also POST /podcasts/follow's optional title, which the player sends only when this is true (an older server refuses the field)
		"queue":                   true,                 // the up-next queue (/me/queue)
		"collections":             true,                 // collections, shareable read-only (/me/collections, /me/share-targets)
		"user_stats":              true,                 // the caller's own listening stats and yearly goal (GET /me/stats, /me/listening, /me/goal)
		"ratings":                 true,                 // own star ratings (GET/PUT/DELETE /libraries/{id}/rating, GET /me/ratings)
		"progress_edit":           true,                 // PATCH /libraries/{id}/progress; started_at/finished_at on progress
		"my_devices":              true,                 // own devices (GET /me/devices, DELETE /me/devices/{id})
		"annotations":             true,                 // bookmark labels, PATCH /bookmarks|notes/{id}, GET /me/bookmarks|notes, paged /me/history with books
		"bookmark_client_id":      true,                 // an idempotent bookmark POST: client_id (a UUID) on the body and the row, a replay answering 200
		"addresses":               true,                 // home/away addresses on pairing, exchange and login; GET /addresses
		"household":               true,                 // listening in the house (GET/PUT /me/household, GET /household/listening)
		"cast":                    true,                 // cast tokens for a receiver (POST /cast/token; ?token= on a book's cover/stream)
		"household_members":       true,                 // household members (/me/household/members; user.managed_by/member_kind; also_members)
		"bridge":                  bridgeOn != nil,      // a Bridge is paired and online (its heartbeat < 2 min old); its block rides beside capabilities
		"ebooks":                  true,                 // the reader: Book.ebook, GET /libraries/{id}/ebook, GET/PUT /libraries/{id}/reading-progress
		"readalong":               true,                 // read-along: Book.readalong on /item, GET /libraries/{id}/readalong
		"upcoming":                a.upcomingOn(),       // upcoming releases in the caller's series (GET /me/upcoming): metadata on AND upcoming.enabled
		"upcoming_calendar":       a.upcomingOn(),       // the calendar feed (GET/POST/DELETE /me/upcoming/calendar, GET /me/upcoming/releases.ics), with upcoming
		"upcoming_covers":         a.upcomingOn(),       // the Upcoming covers (GET /me/upcoming/cover?work=&size=), with upcoming
		"listening_sync":          true,                 // Sync v2: POST /me/listening/sync (events, other_place on progress)
		"listening_stay":          true,                 // a sync listen's start "stay" (a Stay on another device's offer wins: 0080)
		"renditions":              a.renditionsOn(),     // watch renditions: GET /stream?rendition=, POST/GET /libraries/{id}/renditions; the kinds in the top-level "renditions"
		"oidc":                    a.oidcOn(),           // Sign in with OpenID Connect: GET /auth/oidc/start; the button's name in auth.oidc
		"unauthorized_mark":       true,                 // every 401 the server writes carries X-AudioSilo-Unauthorized (headerUnauthorized), so a 401 without it came from a proxy
		"kosync":                  true,                 // KOReader sync at /kosync with an e-reader token (GET/POST/DELETE /me/reader-tokens)
		"opds":                    true,                 // the OPDS 1.2 catalog at /opds, an e-reader token as HTTP Basic
	}
}

// healthTimeout bounds the /healthz database probe so it returns promptly even
// when the writer is stalled (the reader pool answers it).
const healthTimeout = 2 * time.Second

// healthReuse is how long one /healthz probe answers every request: the route
// is not rate limited (healthPatterns), so a flood of them costs the database
// one probe a second.
const healthReuse = time.Second

// healthPatterns are the probe's routes. rateLimit leaves them out: a
// container's healthcheck asks from the loopback address, which an untrusted
// reverse proxy on the same host shares with everyone it forwards, so a busy
// proxy would empty that address's bucket and the healthcheck would read 429
// (server#217).
var healthPatterns = []string{"GET /healthz", "GET /api/v1/healthz"}

// healthProbe is the last /healthz database probe, when it ran, and the one
// under way (nil when none). ping, when set (tests), stands in for the
// database's.
type healthProbe struct {
	mu     sync.Mutex
	at     time.Time
	err    error
	flight *healthFlight
	ping   func(context.Context) error
}

// healthFlight is one database probe under way: done closes once err is set.
type healthFlight struct {
	done chan struct{}
	err  error
}

// handleHealth reports whether the database is reachable for reads. Public and
// unauthenticated so it can back a container/orchestrator healthcheck (a wedged
// backend then restarts itself). It probes the reader pool under a short,
// independent deadline, so it stays green while reads serve and only fails when
// the database is genuinely unreachable.
func (a *API) handleHealth(w http.ResponseWriter, r *http.Request) {
	if err := a.probeHealth(r.Context()); err != nil {
		writeError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// probeHealth pings the database, or answers with the last ping when it is
// under healthReuse old. One ping at a time: callers meanwhile wait for its
// answer, each only as long as its own request lasts (server#552: a caller that
// goes away returns its context's error at once). The ping runs on its own,
// detached from every asking request under healthTimeout, so a caller that goes
// away neither cuts it short nor leaves a failure for the others.
func (a *API) probeHealth(ctx context.Context) error {
	p := &a.health
	p.mu.Lock()
	if time.Since(p.at) < healthReuse {
		err := p.err
		p.mu.Unlock()
		return err
	}
	f := p.flight
	if f == nil {
		f = &healthFlight{done: make(chan struct{})}
		p.flight = f
		ping := p.ping
		if ping == nil {
			ping = a.cat.Ping
		}
		go func() {
			pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), healthTimeout)
			defer cancel()
			f.err = ping(pctx)
			p.mu.Lock()
			p.err, p.at, p.flight = f.err, time.Now(), nil
			p.mu.Unlock()
			close(f.done)
		}()
	}
	p.mu.Unlock()
	select {
	case <-f.done:
		return f.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// handleRedeem validates an auth code and returns a pairing token plus a QR
// payload, WITHOUT consuming a use - the use is claimed when a device actually
// exchanges (handleExchange), so opening an invite link costs nothing. This
// backs the "enter your auth code" connect screen.
func (a *API) handleRedeem(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if !allowAttempt(w, a.redeemLimiter, ip) {
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := decodeJSON(r, &req, 0); err != nil || req.Code == "" {
		writeError(w, http.StatusBadRequest, "code is required")
		return
	}
	rc, err := a.auth.ResolveAuthCode(r.Context(), req.Code)
	if err != nil {
		// A refused code is charged; a database that failed to answer (the
		// code's read, its account's, an open replay's) is a 500, uncharged, as
		// at exchange. Only a real code is read past the first, so it takes a
		// database failure, not a guess, for a 500 to follow one.
		if !errors.Is(err, auth.ErrInvalidCode) {
			writeError(w, http.StatusInternalServerError, "could not check the auth code")
			return
		}
		a.redeemLimiter.Fail(ip)
		writeInviteError(w, err, "invalid or expired auth code")
		return
	}
	a.redeemLimiter.Reset(ip)

	token, err := a.auth.IssuePairingToken(r.Context(), rc)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not issue pairing token")
		return
	}
	payload, err := a.buildPairing(r, token)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not build pairing payload")
		return
	}
	payload.CodeExpiresAt = rc.ExpiresAt
	payload.UsesRemaining = rc.UsesRemaining()
	payload.Admin = rc.User.Role == auth.RoleAdmin
	writeJSON(w, http.StatusOK, payload)
}

// writeInviteError answers a refused code or pairing token: a 401 naming an
// invite that is used up or expired, or one this device already used (its
// retry spent: exchange only), else the plain fallback message.
func writeInviteError(w http.ResponseWriter, err error, fallback string) {
	switch {
	case errors.Is(err, auth.ErrInviteUsedByDevice):
		writeErrorCode(w, http.StatusUnauthorized, codeInviteUsedByDevice, "this device already used the invite - sign in or ask for a new invite")
	case errors.Is(err, auth.ErrCodeExhausted):
		writeErrorCode(w, http.StatusUnauthorized, codeInviteUsed, "invite already used on all its devices - ask for a new invite")
	case errors.Is(err, auth.ErrCodeExpired):
		writeErrorCode(w, http.StatusUnauthorized, codeInviteExpired, "invite has expired - ask for a new invite")
	default:
		writeError(w, http.StatusUnauthorized, fallback)
	}
}

// handleExchange turns a pairing token (scanned from a QR) into a durable,
// device-named session token. This is where an invite use is claimed: a token
// linked to an auth code stays valid afterwards - governed by the code's
// remaining uses and expiry - so one QR can pair several devices; an unlinked
// token (/auth/pair, demo) is single-use and revoked here. Exchange shares the
// redeem limiter since it is now the claim point. The claim (or the revoke)
// and the session are one transaction (auth.ConsumePairing): a failure to
// write the session burns no use and answers 500, uncharged (only a token
// the lookup found valid reaches that write; a guess is charged unless the
// database fails to answer its lookup, a 500 that tells it nothing). An
// invite's device that sent device_id and lost the answer may send a token of
// the same invite (the one it used, or one redeemed again) and device_id once
// more within a minute, before it presents the bearer: the original session's
// bearer is rotated, no use claimed, no sign-in reported again. An older
// server refuses device_id with 400 "pairing_token is required", spending
// nothing, and the player resends without it.
func (a *API) handleExchange(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if !allowAttempt(w, a.redeemLimiter, ip) {
		return
	}
	var req struct {
		PairingToken string `json:"pairing_token"`
		DeviceName   string `json:"device_name"`
		DeviceID     string `json:"device_id"`
	}
	if err := decodeJSON(r, &req, 0); err != nil || req.PairingToken == "" {
		writeError(w, http.StatusBadRequest, "pairing_token is required")
		return
	}
	session, err := a.auth.ConsumePairing(r.Context(), req.PairingToken, req.DeviceName, req.DeviceID)
	switch {
	case auth.Refused(err):
		a.redeemLimiter.Fail(ip)
		writeInviteError(w, err, "invalid or expired pairing token")
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, "could not issue session")
		return
	}
	a.redeemLimiter.Reset(ip)
	if !session.Replayed {
		a.reportSignIn(r, session.User, req.DeviceName, session.CodeKind == auth.CodeInvite)
	}
	writeJSON(w, http.StatusOK, a.sessionEnvelope(r, session.Token, session.User))
}

// sessionEnvelope is the answer to a sign-in (exchange, login, demo): the session
// token, the account (meUser), the server's stable id (so the client keys its
// per-server state at pairing time) and, when any is known, its home/away
// addresses.
func (a *API) sessionEnvelope(r *http.Request, token string, user *auth.User) map[string]any {
	out := map[string]any{"token": token, "user": toMeUser(user), "server_id": a.config().ServerID}
	if ad := a.pairingAddresses(r); ad != nil {
		out["addresses"] = ad
	}
	return out
}

// handleAddresses reports the server's home and away addresses as seen from this
// request, so an already-paired device learns an address configured since it
// paired. Any signed-in user, demo included; {} when neither is known.
func (a *API) handleAddresses(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.addresses(r))
}

// handleLogin authenticates username/password and issues a session token.
func (a *API) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if !allowAttempt(w, a.loginLimiter, ip) {
		return
	}
	var req struct {
		Username   string `json:"username"`
		Password   string `json:"password"`
		DeviceName string `json:"device_name"`
		// DeviceID is an optional random id the client keeps for itself (the admin
		// console sends one), so signing in again from the same browser isn't
		// announced as a new device. Older clients send none.
		DeviceID string `json:"device_id"`
	}
	if err := decodeJSON(r, &req, 0); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	u, err := a.auth.Authenticate(r.Context(), req.Username, req.Password)
	if err != nil {
		a.loginLimiter.Fail(ip)
		writeError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	a.loginLimiter.Reset(ip)
	session, knownBrowser, err := a.auth.IssueSession(r.Context(), u, req.DeviceName, req.DeviceID)
	if errors.Is(err, auth.ErrInvalidCreds) {
		// The password changed (or the account was disabled) while this sign-in
		// checked the old one: the change ended the sessions there were, and this
		// one never starts (server#281).
		writeError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not issue session")
		return
	}
	full, err := a.auth.GetUser(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not load account")
		return
	}
	if !knownBrowser {
		a.reportSignIn(r, full, req.DeviceName, false)
	}
	// An admin's password sign-in ends the start's "not signed in yet" hint
	// (auth/firstrun.go); a failure to note it only leaves the hint up.
	if full.Role == auth.RoleAdmin {
		if err := a.auth.NoteAdminSignIn(r.Context()); err != nil {
			a.log.Warn("noting the admin's first sign-in failed", "err", err)
		}
	}
	writeJSON(w, http.StatusOK, a.sessionEnvelope(r, session, full))
}

// handlePair issues a fresh pairing QR for the already-authenticated user, e.g.
// to add another device from an existing session. The token is deliberately
// UNLINKED (no parent auth code): single-use and at most 10 minutes, since the
// user is present and can mint another with a tap. An optional JSON body
// {ttl_seconds} asks for a shorter life (pairTTL; never a longer one); no body
// is the full 10 minutes, and a malformed one is 400. A session signed out
// since the middleware checked it mints nothing (401, writeSessionEnded).
func (a *API) handlePair(w http.ResponseWriter, r *http.Request) {
	if denyAPIKey(w, r) {
		return
	}
	// An optional body: {ttl_seconds} shortens the token's life, for a token
	// that only rides a URL into a tab (the console's Listen in player).
	var body struct {
		TTLSeconds *int `json:"ttl_seconds"`
	}
	if err := decodeJSONOptional(r, &body, 0); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	u := userFrom(r.Context())
	token, err := a.auth.IssueOwnPairingToken(r.Context(), u.ID, credentialFrom(r.Context()).ID, pairTTL(body.TTLSeconds))
	if writeKidRefusal(w, err) || writeSessionEnded(w, err) {
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not issue pairing token")
		return
	}
	payload, err := a.buildPairing(r, token)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not build pairing payload")
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

// handleLogout revokes the caller's current session token.
func (a *API) handleLogout(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := a.auth.SignOut(ctx, userFrom(ctx).ID, credentialFrom(ctx).ID); err != nil {
		writeError(w, http.StatusInternalServerError, "could not revoke token")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// meUser is an account as the player sees its own (/me and the session
// envelopes): auth.User's wire plus, for a household member only, the name the
// owner typed (display_name), so the member's own device greets them by it. A
// former member's stored name stays off it (the admin's adminUser carries it).
type meUser struct {
	*auth.User
	MemberName string `json:"display_name,omitempty"`
}

func toMeUser(u *auth.User) meUser {
	v := meUser{User: u}
	if u.IsMember() {
		v.MemberName = u.DisplayName
	}
	return v
}

// handleMe returns the authenticated user, reloaded so the derived
// has_password/has_recovery/last_seen_at fields are present.
func (a *API) handleMe(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	full, err := a.auth.GetUser(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not load account")
		return
	}
	writeJSON(w, http.StatusOK, toMeUser(full))
}

// handleSetPassword lets the signed-in user set or change their own password -
// the conventional way back in after a sign-out. The primary case is a
// password-less player setting their first one (no current password to present),
// so no challenge is required then; but changing an existing password requires
// the current one, so a stolen session token can't plant a persistent credential.
// Clearing a password is admin-only (PATCH /admin/users); self-service rejects an
// empty password so a user can't lock themselves out. Refused for demo accounts.
// Changing an existing password ends the user's other sessions (their cast tokens
// with them), keeping the caller's, and their open pairing codes and recovery
// code, and their household members' sign-ins, API keys and calendar links
// made on their other devices; their own API keys, calendar feed token and
// Bridge tokens stay (auth.endSessions). Answers 200 {"signed_out": n}, how
// many of the caller's own other sessions it ended (server#285: 0 for a first
// password; never the members' sign-ins it ended, nor anything of another
// person's), so the player names it without reading the devices list; a
// server before v2.7.0 answered 204 with no body.
// A wrong current password is 401 current_password_incorrect. An admin's change
// ends the start's first-run hint, and the first-run admin's the printed
// password and auth code (auth.UpdateUser's notePasswordSet).
func (a *API) handleSetPassword(w http.ResponseWriter, r *http.Request) {
	if denyAPIKey(w, r) {
		return
	}
	full := a.gateSelfService(w, r)
	if full == nil {
		return
	}
	var req struct {
		Password        string `json:"password"`
		CurrentPassword string `json:"current_password"`
	}
	if err := decodeJSON(r, &req, 0); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if req.Password == "" {
		writeError(w, http.StatusBadRequest, "password is required")
		return
	}
	if full.HasPassword {
		if err := a.auth.CheckPassword(r.Context(), full.ID, req.CurrentPassword); err != nil {
			// The code tells a client this 401 apart from a session that ended
			// (the console then keeps its session and asks again).
			writeErrorCode(w, http.StatusUnauthorized, codeCurrentPasswordIncorrect, "current password is incorrect")
			return
		}
	}
	n, err := a.auth.ChangePassword(r.Context(), full.ID, req.Password, credentialFrom(r.Context()).ID)
	if err != nil {
		// notKid refused a kid before this; a request that passed it just
		// before the owner's switch to kid committed is refused in the write
		// (ErrKidNoPassword, the admin PATCH's 400) and answers as notKid does.
		if errors.Is(err, auth.ErrKidNoPassword) {
			writeErrorCode(w, http.StatusForbidden, codeKidAccount, "not available for a kid's account")
			return
		}
		a.writeUserError(w, err, "could not update password")
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"signed_out": n})
}

// handleGenerateRecovery mints (or replaces) the signed-in user's durable
// recovery code and returns it once. Saved by the user, it lets them re-pair on
// any device via the connect screen without an admin - the recovery path for
// password-less accounts. Reuses the redeem flow (it is just an auth code).
// Rate-limited and refused for demo accounts so a throwaway session can't mint a
// durable login; a session signed out since the middleware checked it mints
// nothing (401, writeSessionEnded).
func (a *API) handleGenerateRecovery(w http.ResponseWriter, r *http.Request) {
	if denyAPIKey(w, r) {
		return
	}
	full := a.gateSelfService(w, r)
	if full == nil {
		return
	}
	code, err := a.auth.GenerateRecoveryCode(r.Context(), full.ID, credentialFrom(r.Context()).ID)
	if writeKidRefusal(w, err) || writeSessionEnded(w, err) {
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not generate recovery code")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"recovery_code": code})
}

// handleDeleteRecovery removes the signed-in user's recovery code.
func (a *API) handleDeleteRecovery(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	if err := a.auth.ClearRecoveryCode(r.Context(), u.ID); err != nil {
		writeError(w, http.StatusInternalServerError, "could not clear recovery code")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// maxAPIKeyLabelLen caps the user-facing label of a personal API key.
const maxAPIKeyLabelLen = 100

// denyAPIKey refuses a request that authenticated with a personal API key
// (auth.KindAPI) on a route that would mint a FRESH durable credential - another
// API key, a recovery code, a pairing token, or a first password. It writes 403
// and returns true when the caller is an api key, so the handler must return;
// a session (or any non-api credential) passes through.
//
// Containment invariant: revoking a leaked API key must cut off everything it
// could reach, so a key can never spawn a credential that survives its own
// revocation (mirrors GitHub's "a token cannot create tokens"). A key still acts
// as its owner everywhere else, including listing/revoking keys and clearing a
// recovery code - those only reduce access, never extend it.
func denyAPIKey(w http.ResponseWriter, r *http.Request) bool {
	if credentialFrom(r.Context()).Kind == auth.KindAPI {
		writeError(w, http.StatusForbidden, "not available when authenticating with an API key")
		return true
	}
	return false
}

// writeSessionEnded answers 401, as the auth middleware does, for a credential
// mint that auth refused inside its own write because the request's session was
// signed out after the middleware checked it (auth.ErrInvalidToken from
// auth.madeOn, every mint a session asks for: a password change, sign-out or
// Sign out everywhere committed in between), and reports whether it did.
func writeSessionEnded(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, auth.ErrInvalidToken) {
		return false
	}
	writeError(w, http.StatusUnauthorized, "invalid or expired token")
	return true
}

// gateSelfService applies the guards shared by the self-service account
// endpoints: the per-IP account rate limit and the demo-account refusal. On
// success it returns the caller's freshly loaded account; otherwise it has
// already written the 429/403/500 response and returns nil, so the handler must
// return. Shared by handleSetPassword, handleGenerateRecovery and the API-key
// mutations so the rate-limit + demo-refusal guard lives in one place. Reads
// (listing the keys) take nonDemoAccount alone: opening the Account page must
// not spend the address's mutation budget, which a household behind one NAT
// shares.
func (a *API) gateSelfService(w http.ResponseWriter, r *http.Request) *auth.User {
	if !a.acquireAccountBudget(w, r) {
		return nil
	}
	return a.nonDemoAccount(w, r)
}

// acquireAccountBudget spends one of the address's self-service mutations
// (accountLimiter). When the budget is spent it answers 429 with Retry-After
// (the seconds until the lockout ends) and reports false.
func (a *API) acquireAccountBudget(w http.ResponseWriter, r *http.Request) bool {
	ip := clientIP(r)
	if a.accountLimiter.Acquire(ip) {
		return true
	}
	tooManyAttempts(w, a.accountLimiter.LockedFor(ip))
	return false
}

// nonDemoAccount loads the caller's full account, refusing a demo account (403
// "not available for demo accounts": a public demo must not change its account,
// list the server's usernames or share with them). On a refusal or a failure it
// has written the response and returns nil.
func (a *API) nonDemoAccount(w http.ResponseWriter, r *http.Request) *auth.User {
	u := userFrom(r.Context())
	full, err := a.auth.GetUser(r.Context(), u.ID)
	if err != nil {
		a.log.Warn("load account failed", "user", u.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "could not load account")
		return nil
	}
	if full.IsDemo {
		writeErrorCode(w, http.StatusForbidden, codeDemoAccount, "not available for demo accounts")
		return nil
	}
	return full
}

// handleCreateAPIToken mints a personal API key ("API key") for the signed-in
// user and returns the plaintext secret exactly once, alongside the stored key's
// metadata. The key acts as its owner on any bearer-authenticated route (an
// admin's key passes requireAdmin) and never expires - revocation is its
// lifecycle. Rate-limited and refused for demo accounts, like recovery/password.
func (a *API) handleCreateAPIToken(w http.ResponseWriter, r *http.Request) {
	if denyAPIKey(w, r) {
		return
	}
	full := a.gateSelfService(w, r)
	if full == nil {
		return
	}
	var req struct {
		Label string `json:"label"`
	}
	if err := decodeJSON(r, &req, 0); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	label := strings.TrimSpace(req.Label)
	if label == "" {
		writeError(w, http.StatusBadRequest, "label is required")
		return
	}
	if utf8.RuneCountInString(label) > maxAPIKeyLabelLen {
		writeError(w, http.StatusBadRequest, "label is too long")
		return
	}
	secret, meta, err := a.auth.IssueAPIToken(r.Context(), full.ID, credentialFrom(r.Context()).ID, label)
	if writeKidRefusal(w, err) || writeSessionEnded(w, err) {
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not create API key")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": secret, "api_key": meta})
}

// handleListAPITokens returns the signed-in user's live API keys (metadata
// only - never a secret or hash), newest first.
func (a *API) handleListAPITokens(w http.ResponseWriter, r *http.Request) {
	full := a.nonDemoAccount(w, r)
	if full == nil {
		return
	}
	keys, err := a.auth.ListAPITokens(r.Context(), full.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list API keys")
		return
	}
	if keys == nil {
		keys = []auth.APIToken{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"api_keys": keys})
}

// handleRevokeAPIToken revokes one of the signed-in user's API keys by id. It is
// owner-scoped and api-kind-only: a missing id, another user's key, or a non-api
// token id all yield 404 (the key can never be another user's, and a session/
// pairing token can't be revoked through this path).
func (a *API) handleRevokeAPIToken(w http.ResponseWriter, r *http.Request) {
	full := a.gateSelfService(w, r)
	if full == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid API key id")
		return
	}
	if err := a.auth.RevokeTokenByID(r.Context(), full.ID, id); err != nil {
		if errors.Is(err, auth.ErrNotFound) {
			writeError(w, http.StatusNotFound, "API key not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "could not revoke API key")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// reportSignIn tells the notifications about a new session (not a demo
// account's: those come and go by the dozen; nor a password sign-in from a browser
// the person signed in from before, see auth.IssueSession). The app is what the request's
// X-AudioSilo-Client header says, if anything.
func (a *API) reportSignIn(r *http.Request, u *auth.User, device string, viaInvite bool) {
	if u.IsDemo {
		return
	}
	app := ""
	if c, ok := auth.ParseClient(r.Header.Get(auth.ClientHeader)); ok {
		app = strings.TrimSpace(c.App + " " + c.Version)
	}
	a.rt.Notify.SignedIn(r.Context(), u.Username, device, app, viaInvite)
}
