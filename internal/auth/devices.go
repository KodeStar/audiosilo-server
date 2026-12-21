package auth

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"slices"
	"strings"
)

// ClientHeader is the request header a player names itself in:
// "<app>/<version> (<platform>)", e.g. "AudioSilo/1.4.2 (ios)"; the version and
// platform are optional (the admin console, which ships inside the server, sends
// "AudioSilo Admin (web)"). The server keeps
// the newest one per token, so the admin console can say which app (and which
// build) each device runs. Clients released before the header send nothing and
// show as an unknown app.
const ClientHeader = "X-AudioSilo-Client"

// ClientInfo is the parsed ClientHeader. App is empty when the token never sent
// one.
type ClientInfo struct {
	App      string `json:"app"`
	Version  string `json:"version"`
	Platform string `json:"platform"`
}

// clientPattern bounds what the header may hold: it comes from any signed-in
// client and is shown to admins, so it is a short name, a version and an optional
// platform made of plain characters, never free text.
var clientPattern = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9 ._-]{0,39}?)(?:/([A-Za-z0-9][A-Za-z0-9.+_-]{0,31}))?(?: \(([A-Za-z0-9][A-Za-z0-9 ._-]{0,23})\))?$`)

// ParseClient parses a ClientHeader value. ok is false for an empty or malformed
// value, which callers treat as "this request didn't say".
func ParseClient(v string) (ClientInfo, bool) {
	m := clientPattern.FindStringSubmatch(strings.TrimSpace(v))
	if m == nil {
		return ClientInfo{}, false
	}
	app := strings.TrimSpace(m[1])
	return ClientInfo{App: app, Version: m[2], Platform: strings.ToLower(strings.TrimSpace(m[3]))}, true
}

// build is c's app and version, whatever the platform, "" for no app: what a
// token's stored content kinds hold for (tokens.client_accepts_build). An app's
// name holds no "/" (clientPattern).
func (c ClientInfo) build() string {
	if c.App == "" {
		return ""
	}
	return c.App + "/" + c.Version
}

// Presence is what one authenticated request says about the device behind its
// token: the client address (already resolved through the trusted proxies), the
// app, when the request carried a valid ClientHeader (zero otherwise), and the
// content kinds it lists, when it carried a valid AcceptsHeader (nil otherwise).
type Presence struct {
	IP      string
	Client  ClientInfo
	Accepts *Accepts
}

// Credential is the token that authenticated a request: its id (what the admin
// console calls a device), its kind, the device name given at sign-in, and the
// app and content kinds (AcceptsHeader) it last reported. DeviceID is the device
// the request acts for: ID itself, or for a cast token (KindCast) the sender's
// token that minted it, so what a receiver streams counts toward the sender's listening session. Book is a cast
// token's book (its grant's library-relative path), "" for every other kind,
// and Editor marks a cast token minted for the console's chapter editor
// (IssueEditorToken), not a Cast receiver.
type Credential struct {
	ID         int64
	Kind       string
	DeviceID   int64
	DeviceName string
	Client     ClientInfo
	Accepts    Accepts
	Book       string
	Editor     bool
}

// Device is a signed-in token as the admin console lists it: a session (a paired
// phone, a browser) or a personal API key. Pairing tokens are not devices.
type Device struct {
	ID       int64  `json:"id"`
	UserID   int64  `json:"user_id"`
	Username string `json:"username"`
	Kind     string `json:"kind"` // session | api
	// Name is the device name the player sent at sign-in (an API key's label).
	Name string `json:"name"`
	// Client is null until the token makes a request naming its app.
	Client *ClientInfo `json:"client"`
	// Accepts is the content kinds Client last listed (AcceptsHeader), [] for
	// none, and for a stored list that another app or version sent.
	Accepts   []string `json:"accepts"`
	CreatedAt string   `json:"created_at"`
	LastSeen  *string  `json:"last_seen"`
	// LastIP is the address of the token's newest request ("" before any).
	LastIP string `json:"last_ip"`
	// Current marks the token making this request (set by the transport).
	Current bool `json:"current"`
}

// ListDevices returns the live (not revoked, not expired) session and API-key
// tokens of one user, or of everyone when userID is 0, most recently seen first.
func (s *Service) ListDevices(ctx context.Context, userID int64) ([]Device, error) {
	return s.listDevices(ctx, s.db, userID)
}

// listDevices is ListDevices read through q (a read transaction's snapshot).
func (s *Service) listDevices(ctx context.Context, q querier, userID int64) ([]Device, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT t.id, t.user_id, u.username, t.kind, t.device_name, t.client_app, t.client_version,
		        t.client_platform, t.client_accepts, t.client_accepts_build, t.created_at, t.last_seen, t.last_ip, t.expires_at
		   FROM tokens t JOIN users u ON u.id = t.user_id
		  WHERE t.kind IN (?, ?) AND t.revoked = 0 AND (?3 = 0 OR t.user_id = ?3)
		  ORDER BY COALESCE(t.last_seen, t.created_at) DESC, t.id DESC`,
		KindSession, KindAPI, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Device{}
	for rows.Next() {
		var (
			d        Device
			c        ClientInfo
			accepts  Accepts
			build    string
			lastSeen sql.NullString
			expires  sql.NullString
		)
		if err := rows.Scan(&d.ID, &d.UserID, &d.Username, &d.Kind, &d.Name, &c.App, &c.Version,
			&c.Platform, &accepts, &build, &d.CreatedAt, &lastSeen, &d.LastIP, &expires); err != nil {
			return nil, err
		}
		if s.pastExpiry(expires) {
			continue
		}
		if c.App != "" {
			d.Client = &c
		}
		if build != c.build() {
			accepts = ""
		}
		d.Accepts = accepts.Kinds()
		if lastSeen.Valid {
			d.LastSeen = &lastSeen.String
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// RevokeDevice signs one device out: it revokes a live session or API-key token
// by id, whoever owns it (the admin console's "Sign out this device"). Other
// devices of the same person stay signed in, but the browser it signed in from is
// forgotten (IssueSession). An id naming no live session or key
// (a pairing token included) returns ErrNotFound.
func (s *Service) RevokeDevice(ctx context.Context, id int64) error {
	_, err := s.revokeDevice(ctx, "RevokeDevice", id, 0, false)
	return err
}

// RevokeOwnDevice is RevokeDevice for the device's owner (the player's "My
// devices"): it signs out one of userID's own live sessions or API keys, the one
// making the request included. Another user's token, like an unknown, revoked or
// pairing one, returns ErrNotFound and is left alone, so the answer never says
// whether someone else's id exists.
func (s *Service) RevokeOwnDevice(ctx context.Context, userID, id int64) error {
	_, err := s.RevokeOwnDeviceAndMembers(ctx, userID, id, false)
	return err
}

// RevokeOwnDeviceAndMembers is RevokeOwnDevice that, with alsoMembers, also signs
// out on that device the caller's household members whose sessions, API keys
// or e-reader tokens were made on it (created_on_token_id), in the same transaction: only members
// userID manages. A member's calendar feed link made there ends with them
// (server#361, as the owner's password change ends it: endSessions). It returns
// the usernames of the members it signed out, sorted (none without
// alsoMembers; a link is no sign-in, so it adds no name), for the answer's
// count and the audit.
func (s *Service) RevokeOwnDeviceAndMembers(ctx context.Context, userID, id int64, alsoMembers bool) ([]string, error) {
	if userID <= 0 {
		return nil, ErrNotFound // 0 would mean "whoever owns it" to revokeDevice
	}
	return s.revokeDevice(ctx, "RevokeOwnDevice", id, userID, alsoMembers)
}

// revokeDevice is RevokeDevice and RevokeOwnDeviceAndMembers in a transaction
// of their own (revokeDeviceTx).
func (s *Service) revokeDevice(ctx context.Context, op string, id, owner int64, alsoMembers bool) ([]string, error) {
	var members []string
	err := s.db.WithDurableTx(ctx, op, func(tx *sql.Tx) error {
		var err error
		members, err = revokeDeviceTx(ctx, tx, id, owner, alsoMembers)
		return err
	})
	if err != nil {
		return nil, err
	}
	return members, nil
}

// revokeDeviceTx signs device id out inside tx: owner 0 revokes whoever owns the
// token, any other owner only a token of theirs (and, with alsoMembers, their
// members' tokens made on it, returning those members' usernames, sorted, and
// their members' calendar feed links made on it).
func revokeDeviceTx(ctx context.Context, tx *sql.Tx, id, owner int64, alsoMembers bool) ([]string, error) {
	res, err := tx.ExecContext(ctx,
		`UPDATE tokens SET revoked = 1
		  WHERE id = ?1 AND kind IN (?2, ?3) AND revoked = 0 AND (?4 = 0 OR user_id = ?4)`,
		id, KindSession, KindAPI, owner)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}
	// Signing a device out may be cutting off someone who had the password (an
	// admin's call, or the owner's on a device they don't recognise): forget its
	// browser, on every session of the person that carries the key, so a sign-in
	// from it is announced as a new device again.
	if _, err = tx.ExecContext(ctx,
		`UPDATE tokens SET sign_in_key = ''
		  WHERE sign_in_key <> ''
		    AND (user_id, sign_in_key) = (SELECT user_id, sign_in_key FROM tokens WHERE id = ?)`, id); err != nil {
		return nil, err
	}
	if !alsoMembers || owner == 0 {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx,
		`UPDATE tokens SET revoked = 1
		  WHERE created_on_token_id = ? AND kind IN `+madeOnKindsSQL+` AND revoked = 0
		    AND user_id IN (SELECT id FROM users WHERE managed_by = ?)
		  RETURNING (SELECT username FROM users WHERE id = tokens.user_id)`, id, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var members []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		members = append(members, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// A feed row is deleted, never revoked (feed.go).
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM tokens
		  WHERE created_on_token_id = ?1 AND kind = '`+KindFeed+`'
		    AND user_id IN (SELECT id FROM users WHERE managed_by = ?2)`, id, owner); err != nil {
		return nil, err
	}
	slices.Sort(members)
	return slices.Compact(members), nil
}

// ForgetRevokedAddresses blanks the last address of every signed-out or expired
// token, so a device's address lives only as long as its sign-in (the token row
// itself stays, as revoked tokens always have). expires_at is RFC3339 UTC like
// s.ts(), so the comparison is chronological. Run by the daily retention job.
func (s *Service) ForgetRevokedAddresses(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE tokens SET last_ip = ''
		  WHERE last_ip <> '' AND (revoked = 1 OR (expires_at IS NOT NULL AND expires_at <= ?))`, s.ts())
	return err
}

// DeviceLabel names a token for the audit log: its owner's username, the device
// name (an API key's label) and its kind. ErrNotFound when there is no such token.
func (s *Service) DeviceLabel(ctx context.Context, id int64) (username, name, kind string, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT u.username, t.device_name, t.kind FROM tokens t JOIN users u ON u.id = t.user_id WHERE t.id = ?`, id).
		Scan(&username, &name, &kind)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return username, name, kind, err
}
