// Package auth manages users, opaque session tokens, redeemable auth codes and
// the QR pairing payload used by the "enter your auth code" connect flow.
package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kodestar/audiosilo-server/internal/store"
)

// Roles.
const (
	RoleAdmin = "admin"
	RoleUser  = "user"
)

// Token kinds.
const (
	KindSession = "session"
	KindPairing = "pairing"
	// KindAPI is a user-minted, non-expiring personal access token ("API key")
	// for headless integrations (dashboards, cron). It authenticates exactly like
	// a session token - anywhere requireAuth accepts a session it accepts an api
	// key, acting as its owner - but it is never valid for pairing exchange, and
	// its lifecycle is mint/list/revoke rather than sign-in/sign-out.
	KindAPI = "api"
	// KindCast is a short-lived, one-book, media-only token a player mints for a
	// Chromecast receiver (cast.go). Like a pairing token it is never a device:
	// the device lists and sign-outs leave it out.
	KindCast = "cast"
	// KindBridge is the paired Bridge's credential (bridge.go): only the Bridge's
	// own routes list it, and it works only while its admin is an admin. Never a
	// device either.
	KindBridge = "bridge"
	// KindFeed is a user's calendar feed token (feed.go): one per user, only
	// GET /me/upcoming/releases.ics lists it, never touched (a calendar's polls
	// are not the person's activity) and never a device.
	KindFeed = "feed"
	// KindOIDC is the short-lived single-use token a single sign-on's callback leaves
	// in the browser's cookie (server#235): only POST /auth/oidc/finish takes
	// it (ConsumeOIDC), so a pairing token planted in that cookie (an invite's
	// QR, a person's own /auth/pair) is refused there, and this one is refused
	// by POST /auth/exchange. Like a pairing token it is never a device.
	KindOIDC = "oidc"
)

// singleUse reports whether a token of kind is spent by its one use (an
// exchange's pairing token, a single sign-on's finish): never worth caching.
func singleUse(kind string) bool { return kind == KindPairing || kind == KindOIDC }

// singleUseKindsSQL is singleUse's kinds as a SQL list, for the writes that end
// or prune the open ones (endSessions, leaveOwners, clearKidCredentials,
// PruneSingleUseTokens).
const singleUseKindsSQL = `('` + KindPairing + `', '` + KindOIDC + `')`

// madeOnKindsSQL is the kinds that record the device they were made on (madeOn)
// and end with the sign-in made there, as a SQL list (endSessions, leaveOwners,
// the device revoke's alsoMembers). A feed token records one too but is
// deleted, never revoked (feed.go).
const madeOnKindsSQL = `('` + KindSession + `', '` + KindAPI + `', '` + KindReader + `')`

// ownerKeyKindsSQL is the durable keys a person holds and ends on their own
// (API keys, e-reader tokens), as a SQL list (EndKeys).
const ownerKeyKindsSQL = `('` + KindAPI + `', '` + KindReader + `')`

// neverTouched reports whether a token of kind is never touched by resolve: it
// is no device of its owner's, and its calls are not the owner's activity, which
// is the newest last_seen of their tokens (userColumns, the inactive accounts).
// A bridge token's heartbeat every 30 s says when the Bridge was last heard; a
// feed token's polls are a calendar app's.
func neverTouched(kind string) bool { return kind == KindBridge || kind == KindFeed }

// Auth code kinds. An invite is an admin-minted onboarding secret (bounded uses
// and lifetime); a recovery code is a durable, reusable credential the user holds
// to re-authenticate themselves after signing out or losing a device - so
// recovery never needs an admin to mint a fresh invite. Both redeem through the
// same path; only their ownership and lifetime differ.
const (
	CodeInvite   = "invite"
	CodeRecovery = "recovery"
)

// DemoUsernamePrefix marks throwaway accounts created by public demo mode. The
// demo session endpoint creates `demo_<random>` users and the background reaper
// deletes idle ones by this prefix.
const DemoUsernamePrefix = "demo_"

// Errors returned by the service.
var (
	ErrNotFound     = errors.New("not found")
	ErrInvalidCreds = errors.New("invalid credentials")
	ErrInvalidToken = errors.New("invalid or expired token")
	ErrInvalidCode  = errors.New("invalid or expired auth code")
	// ErrCodeExhausted is returned by ConsumePairing when the parent invite
	// has no uses left, so the transport can tell "the invite is spent" apart
	// from a bogus token.
	ErrCodeExhausted = errors.New("invite has no uses left")
	// ErrInviteUsedByDevice means this invite already gave this device a session
	// that still lives, through any of its pairing tokens, and no replay applies:
	// its one retry is spent, too late, its invite has expired, or the session
	// has been used (replayInvite).
	ErrInviteUsedByDevice = errors.New("invite already used by this device")
	// ErrCodeExpired is returned by ConsumePairing when the parent invite
	// expired between redeem and exchange.
	ErrCodeExpired = errors.New("invite has expired")
	// ErrLastAdmin is returned when an operation would leave no enabled admin.
	ErrLastAdmin = errors.New("cannot remove the last admin")
	// ErrAdminNeedsPassword is returned when an account would become (or remain)
	// an admin with no way to sign in to the console: no password and no linked
	// single sign-on identity (identities.go, server#235 decision 5).
	ErrAdminNeedsPassword = errors.New("admin accounts require a password")
	// ErrPasswordTooShort is returned when a non-empty password is below the
	// minimum length.
	ErrPasswordTooShort = errors.New("password must be at least 8 characters")
	// ErrUsernameTaken is returned when creating a user whose username already
	// exists, so the transport layer can map it to 409 instead of echoing the raw
	// SQLite unique-constraint string.
	ErrUsernameTaken = errors.New("username already taken")
	// ErrUsernameRequired is returned when a new account or a rename
	// (UserChanges.Username) names no username: "" or only spaces, since a
	// username is stored trimmed (sign-in trims what is typed).
	ErrUsernameRequired = errors.New("username is required")
)

// MinPasswordLen is the minimum length for a non-empty account password.
const MinPasswordLen = 8

// validatePassword enforces the minimum length for a non-empty password. An
// empty password is permitted here (it means "password-less" for non-admins, or
// "clear"); the admin-needs-a-password rule is enforced separately by callers.
func validatePassword(password string) error {
	if password != "" && len(password) < MinPasswordLen {
		return ErrPasswordTooShort
	}
	return nil
}

// User is an account record (without the password hash for callers).
type User struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
	Role     string `json:"role"`
	Disabled bool   `json:"disabled"`
	// HasPassword reports whether the account can sign in with a password. It is
	// false for password-less accounts (non-admins onboarded purely via auth-code
	// pairing); such accounts never satisfy Authenticate.
	HasPassword bool `json:"has_password"`
	// HasRecovery reports whether the user holds a durable recovery code they can
	// use to re-authenticate without an admin. Drives the "you have no way back
	// in" warning shown at sign-out.
	HasRecovery bool `json:"has_recovery"`
	// IsDemo marks a throwaway demo account. Self-service password/recovery are
	// refused for demo accounts so a public demo can't be turned into a durable
	// login that outlives the idle reaper.
	IsDemo bool `json:"is_demo"`
	// LastSeenAt is the RFC3339 time of the user's most recent authenticated API
	// activity, derived from the newest tokens.last_seen across their tokens
	// (empty if they have never made an authenticated request).
	LastSeenAt string `json:"last_seen_at,omitempty"`
	// ManagedBy is the person who added this household member (members.go),
	// null for everyone who isn't a member. MemberKind is the member's kind
	// (MemberKid or MemberGrownup), null likewise.
	ManagedBy  *UserRef `json:"managed_by"`
	MemberKind *string  `json:"member_kind"`

	// The owner's and the admin's business, off this wire: the player's /me view
	// adds a member's display name (api.meUser), the admin console its own
	// fields (api.adminUser), the members list access and name.
	MemberAccess  *string `json:"-"` // MemberAll | MemberCollections, nil for a non-member
	CanAddMembers bool    `json:"-"` // the admin's per-person switch
	DisplayName   string  `json:"-"` // the name the owner typed for a member, '' otherwise
	Email         string  `json:"-"` // the admin's (api.adminUser): an address typed in People, or a sign-in's verified one
	MembersCount  int     `json:"-"` // how many members this person has (0 on a request's user)
	// MemberRule is what a household member derives access from (catalog's
	// member rule), read with the account so a request computes a member's scopes
	// with no statement of its own; nil for anyone who isn't a member, and for a
	// member whose owner is themselves or a member (bad data derives nothing).
	MemberRule *MemberRule `json:"-"`
	// verifiedHash is the password hash Authenticate checked, set on its answer
	// only: IssueSession writes a sign-in's session only while it is still the
	// account's (server#281). Unexported, so no wire carries it.
	verifiedHash string
}

// UserRef names another account: a member's owner.
type UserRef struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
	// DisplayName is the owner's own typed name (users.display_name, '' unless
	// they were once a member): the admin console's business (api.adminUser).
	DisplayName string `json:"-"`
}

// MemberRule is a household member's derivation: whose access (Owner), how much
// of it (Access: MemberAll or MemberCollections) and whether that owner is an
// admin (an admin owner gives every library).
type MemberRule struct {
	Owner      int64
	Access     string
	OwnerAdmin bool
}

// IsMember reports whether u is a household member (someone manages it).
func (u *User) IsMember() bool { return u.ManagedBy != nil }

// SSOAllowed reports whether single sign-on may sign u in at all: never a
// household member nor a demo account (ConsumeOIDC, LinkPending, the
// console's sign_in_provider).
func (u *User) SSOAllowed() bool { return !u.IsMember() && !u.IsDemo }

// IsKid reports whether u is a kid member.
func (u *User) IsKid() bool { return u.MemberKind != nil && *u.MemberKind == MemberKid }

// Service provides authentication and account operations backed by the store.
type Service struct {
	db  *store.DB
	now func() time.Time
	// tokens is lookupToken's cache of valid tokens, exact by the store's content
	// generation and its own touches' deletes (tokencache.go).
	tokens           store.GenMap[string, cachedToken]
	bridgeCandidates bridgeCandidates
	// ssoIssuer is the issuer of the single sign-on that can run now ("" while
	// it is off or can't run; unset, none): only an identity from it is an
	// admin's way into the console (decision 5). SetSSOIssuer.
	ssoIssuer atomic.Pointer[func() string]
	// beforeSpend is nil but in tests: it runs between a single-use token's
	// read and the transaction that spends it and mints its session
	// (exchangeSession), where a test commits a sign-out.
	beforeSpend func()
	// beforeTouch is nil but in tests: it runs between a request's token check
	// and its touch (resolve), where a test commits an invite replay.
	beforeTouch func()
}

// SetSSOIssuer says which provider's identities count as an admin's way into
// the console: issuer reports the issuer of the single sign-on that can run
// now, "" while it is off or misconfigured (the API's, read per check, so a
// public_url cleared since start counts). Until it is set no identity counts.
func (s *Service) SetSSOIssuer(issuer func() string) { s.ssoIssuer.Store(&issuer) }

// activeIssuer is SetSSOIssuer's answer now ("" for none).
func (s *Service) activeIssuer() string {
	if f := s.ssoIssuer.Load(); f != nil {
		return (*f)()
	}
	return ""
}

// New returns a Service. now may be nil to use time.Now.
func New(db *store.DB, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{db: db, now: now, tokens: store.GenMap[string, cachedToken]{Max: maxCachedTokens}}
}

func (s *Service) ts() string { return s.now().UTC().Format(time.RFC3339) }

// CreateUser creates an account and returns it. A password is required for
// admins (who sign in to the console); non-admins may be created password-less
// (password == ""), in which case they onboard purely via auth-code pairing and
// can never password-login. An empty password is stored as an empty hash, never
// a hash of "".
func (s *Service) CreateUser(ctx context.Context, username, password, role string) (*User, error) {
	return s.createUser(ctx, username, password, role, "", false)
}

// CreateUserWithEmail is CreateUser with the account's email (NormalizeEmail's
// rule: ErrInvalidEmail).
func (s *Service) CreateUserWithEmail(ctx context.Context, username, password, role, email string) (*User, error) {
	email, err := NormalizeEmail(email)
	if err != nil {
		return nil, err
	}
	return s.createUser(ctx, username, password, role, email, false)
}

// CreateDemoUser creates a password-less, non-admin throwaway account flagged
// is_demo so the background reaper can sweep idle ones by flag (never by username
// prefix, which would catch real accounts an admin named "demo_*").
func (s *Service) CreateDemoUser(ctx context.Context, username string) (*User, error) {
	return s.createUser(ctx, username, "", RoleUser, "", true)
}

// cleanUsername is a username as stored: trimmed, and refused when empty.
func cleanUsername(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", ErrUsernameRequired
	}
	return name, nil
}

func (s *Service) createUser(ctx context.Context, username, password, role, email string, isDemo bool) (*User, error) {
	username, err := cleanUsername(username)
	if err != nil {
		return nil, err
	}
	if role != RoleAdmin {
		role = RoleUser
	}
	if password == "" && role == RoleAdmin {
		return nil, ErrAdminNeedsPassword
	}
	if err := validatePassword(password); err != nil {
		return nil, err
	}
	hash := ""
	if password != "" {
		var err error
		if hash, err = HashPassword(password); err != nil {
			return nil, err
		}
	}
	now := s.ts()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO users(username, password_hash, role, is_demo, email, created_at, updated_at)
		 VALUES(?,?,?,?,?,?,?)`, username, hash, role, isDemo, email, now, now)
	if err != nil {
		if store.IsUniqueViolation(err) {
			return nil, ErrUsernameTaken
		}
		return nil, err
	}
	id, _ := res.LastInsertId()
	return &User{ID: id, Username: username, Role: role, HasPassword: hash != "", IsDemo: isDemo, Email: email}, nil
}

// AdminExists reports whether at least one admin account is present.
func (s *Service) AdminExists(ctx context.Context) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM users WHERE role = ?`, RoleAdmin).Scan(&n)
	return n > 0, err
}

// Authenticate verifies a username/password and returns the user. The username
// as typed wins; with none by that name, the name without its surrounding space
// (a pasted or autocompleted "alex ") is the account. Case still counts.
func (s *Service) Authenticate(ctx context.Context, username, password string) (*User, error) {
	var (
		u    User
		hash string
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT id, username, role, disabled, password_hash FROM users WHERE username IN (?, ?)
		 ORDER BY username = ? DESC LIMIT 1`,
		username, strings.TrimSpace(username), username).Scan(&u.ID, &u.Username, &u.Role, &u.Disabled, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		// Run a dummy verify to keep timing roughly constant for unknown users.
		_, _ = VerifyPassword(password, dummyHash)
		return nil, ErrInvalidCreds
	}
	if err != nil {
		return nil, err
	}
	if hash == "" {
		// Password-less account (auth-code pairing only): no password can match.
		_, _ = VerifyPassword(password, dummyHash)
		return nil, ErrInvalidCreds
	}
	ok, err := VerifyPassword(password, hash)
	if err != nil || !ok {
		return nil, ErrInvalidCreds
	}
	if u.Disabled {
		return nil, ErrInvalidCreds
	}
	u.verifiedHash = hash
	return &u, nil
}

// dummyHash is a precomputed argon2id hash used to equalize timing for unknown
// usernames. It corresponds to a random password no one knows. Its cost
// parameters mirror the real ones (argonTime/argonMemory in hash.go) so the
// dummy verify does the same work and doesn't leak account existence by timing.
const dummyHash = "$argon2id$v=19$m=65536,t=2,p=4$YWFhYWFhYWFhYWFhYWFhYQ$3KhZ0r0u2y0xq8b9oQzWtkqj9o0a9hZ0r0u2y0xq8b8"

// IssueToken creates a token of the given kind for a user and returns the
// secret (shown once). ttl <= 0 means no expiry. Tokens minted here are
// unlinked (no parent auth code); pairing tokens derived from a redeemed code
// go through IssuePairingToken instead.
func (s *Service) IssueToken(ctx context.Context, userID int64, kind, deviceName string, ttl time.Duration) (string, error) {
	return s.issueToken(ctx, s.db, userID, kind, deviceName, ttl)
}

// IssueOwnPairingToken is IssueToken(KindPairing) for the signed-in person's own
// new device (/auth/pair), from session (the token the request authenticated
// with). Refused inside the write: for a kid (refuseKid), and with
// ErrInvalidToken once session is signed out or the account disabled (signedIn),
// so a code minted as Sign out everywhere or a password change commits is never
// one that change missed. The owner's pairing for a member's device
// (MemberPairing) and the demo's don't come here: a kid's own device is paired
// that way.
func (s *Service) IssueOwnPairingToken(ctx context.Context, userID, session int64, ttl time.Duration) (string, error) {
	var secret string
	err := s.db.WithTx(ctx, "IssueOwnPairingToken", func(tx *sql.Tx) error {
		if err := refuseKid(ctx, tx, userID); err != nil {
			return err
		}
		if err := signedIn(ctx, tx, userID, session); err != nil {
			return err
		}
		var err error
		secret, err = s.issueToken(ctx, tx, userID, KindPairing, "", ttl)
		return err
	})
	return secret, err
}

// issueToken is IssueToken through ex (the database or a transaction).
func (s *Service) issueToken(ctx context.Context, ex sqlExecer, userID int64, kind, deviceName string, ttl time.Duration) (string, error) {
	secret, _, err := s.issueTokenID(ctx, ex, userID, kind, deviceName, ttl)
	return secret, err
}

// issueTokenID is issueToken that also returns the new token's row id.
func (s *Service) issueTokenID(ctx context.Context, ex sqlExecer, userID int64, kind, deviceName string, ttl time.Duration) (string, int64, error) {
	secret, hash, err := generateToken()
	if err != nil {
		return "", 0, err
	}
	res, err := s.insertToken(ctx, ex, userID, hash, kind, deviceName, s.expiresAt(ttl), nil, "")
	if err != nil {
		return "", 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return "", 0, err
	}
	return secret, id, nil
}

// signInKeyPattern bounds a browser's sign-in key: a random id the client made
// (the admin console sends 32 random hex digits), never anything a person typed.
var signInKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)

// IssueSession issues a session for a password sign-in. u is Authenticate's
// answer: the session is written only while the password it verified is still
// the account's and the account is enabled, checked in the same writer
// transaction, so a sign-in whose verify ran before a password change committed
// gets ErrInvalidCreds rather than a session that change could not end
// (endSessions, server#281); a user Authenticate didn't answer gets it too.
// signInKey is the random id the signing-in browser keeps for itself ("" or
// malformed: it sent none, and the sign-in counts as a new device). knownBrowser
// reports whether an earlier session of the same person came from that browser,
// revoked ones included (the person's own sign-out keeps the key; an admin's
// RevokeDevice forgets it, and an admin's Sign out everywhere, a new password or
// disabling the account forgets them all: forgetBrowsers).
func (s *Service) IssueSession(ctx context.Context, u *User, deviceName, signInKey string) (secret string, knownBrowser bool, err error) {
	keyHash := ""
	if signInKeyPattern.MatchString(signInKey) {
		keyHash = hashSecret(signInKey)
		err = s.db.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM tokens WHERE user_id = ? AND sign_in_key = ? AND sign_in_key <> '')`, u.ID, keyHash).
			Scan(&knownBrowser)
		if err != nil {
			return "", false, err
		}
	}
	secret, hash, err := generateToken()
	if err != nil {
		return "", false, err
	}
	err = s.db.WithTx(ctx, "IssueSession", func(tx *sql.Tx) error {
		var current bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM users WHERE id = ? AND password_hash = ? AND password_hash <> '' AND disabled = 0)`,
			u.ID, u.verifiedHash).Scan(&current); err != nil {
			return err
		}
		if !current {
			return ErrInvalidCreds
		}
		_, err := s.insertToken(ctx, tx, u.ID, hash, KindSession, deviceName, nil, nil, keyHash)
		return err
	})
	if err != nil {
		return "", false, err
	}
	return secret, knownBrowser, nil
}

// insertToken writes one tokens row through ex (the database or a transaction)
// and returns the write Result (for callers that need the new row's id). expires
// and authCodeID are nil for "no expiry" / "unlinked"; signInKey is the hashed
// browser key of a password sign-in ("" otherwise).
func (s *Service) insertToken(ctx context.Context, ex sqlExecer, userID int64, hash, kind, deviceName string, expires, authCodeID any, signInKey string) (sql.Result, error) {
	return s.insertTokenOn(ctx, ex, userID, hash, kind, deviceName, expires, authCodeID, signInKey, nil, s.ts())
}

// madeOn is the device userID's token session was made on (its
// created_on_token_id: a household member's sign-in on their owner's device),
// for a credential minted from it to record; NULL for any other session. It is
// ErrInvalidToken unless session is userID's token, still signed in and its
// account enabled, read inside the mint's own transaction as IssueSession reads
// the password (server#444): the request's check ran before it, and a sign-out,
// Sign out everywhere, password change or disable that committed in between
// (endSessions) has already passed over the credential the mint would make,
// which would outlive the change that should have refused it. Every credential
// a session asks for is minted behind this one read (signedIn, where the
// device is not recorded).
func madeOn(ctx context.Context, tx *sql.Tx, userID, session int64) (sql.NullInt64, error) {
	var on sql.NullInt64
	err := tx.QueryRowContext(ctx,
		`SELECT t.created_on_token_id FROM tokens t JOIN users u ON u.id = t.user_id
		  WHERE t.id = ? AND t.user_id = ? AND t.revoked = 0 AND u.disabled = 0`, session, userID).Scan(&on)
	if errors.Is(err, sql.ErrNoRows) {
		return on, ErrInvalidToken
	}
	return on, err
}

// signedIn is madeOn's check alone: ErrInvalidToken unless session is userID's
// token, still signed in and its account enabled, for a mint that records no
// device (a pairing code, a member's sign-in, a recovery code, a cast token).
func signedIn(ctx context.Context, tx *sql.Tx, userID, session int64) error {
	_, err := madeOn(ctx, tx, userID, session)
	return err
}

// insertTokenOn is insertToken recording createdOn, the owner's token a household
// member's sign-in was made on (nil: none), and createdAt (s.ts(), RFC3339 UTC,
// except a feed token's millisUTC) - the single place the column list lives.
func (s *Service) insertTokenOn(ctx context.Context, ex sqlExecer, userID int64, hash, kind, deviceName string,
	expires, authCodeID any, signInKey string, createdOn any, createdAt string) (sql.Result, error) {
	return ex.ExecContext(ctx,
		`INSERT INTO tokens(user_id, token_hash, kind, device_name, created_at, expires_at, auth_code_id, sign_in_key,
		                    created_on_token_id)
		 VALUES(?,?,?,?,?,?,?,?,?)`, userID, hash, kind, deviceName, createdAt, expires, authCodeID, signInKey, createdOn)
}

// ResolveToken validates a presented token secret of exactly the given kind and
// returns its user, also bumping last_seen. Revoked/expired tokens return
// ErrInvalidToken.
func (s *Service) ResolveToken(ctx context.Context, secret, kind string) (*User, error) {
	u, _, err := s.ResolveRequest(ctx, secret, Presence{}, kind)
	return u, err
}

// touchInterval is how old a token's last_seen may be before a request writes it
// again. Without it every authenticated request was a write on the single
// writer; with it, "last seen" (the devices list, a user's last activity, the
// demo reaper) is accurate to within this.
const touchInterval = time.Minute

// ResolveRequest validates a presented secret whose kind is one of kinds and
// returns the user with the token that matched (its id, kind, device name and
// app). It bumps the token's last_seen and records what the request says about
// the device (Presence): its address, and its app and content kinds when the
// request named them, so a request without the headers (a browser's <audio>
// fetching a stream) never erases what an earlier request reported. A stored
// list holds only for the app and version that sent it (acceptsFor). It skips
// that write when the token's last_seen is under touchInterval old and the
// request reports nothing the row doesn't already hold (needsTouch).
// Middleware uses it to accept a session OR an api key on the same route while
// never accepting a pairing token there, and uses the returned kind to bar an
// api key from routes that mint a fresh durable credential (see denyAPIKey). It
// never accepts a cast token, whose check needs the path the request reads: that
// is ResolveCastRequest.
func (s *Service) ResolveRequest(ctx context.Context, secret string, p Presence, kinds ...string) (*User, Credential, error) {
	return s.resolve(ctx, secret, p, nil, kinds)
}

// Peek is ResolveRequest's answer without its write: secret's user when it is a
// valid token of one of kinds, recording nothing about the request (no
// last_seen, address or app), for a public route that only says more to a
// signed-in caller (GET /server), so it never waits on the writer. Like
// ResolveRequest, it never accepts a cast token. A session only ever peeked is
// still never presented, so an invite replay may rotate its bearer
// (replayInvite): what it answered (the caller's own Bridge block) minted
// nothing.
func (s *Service) Peek(ctx context.Context, secret string, kinds ...string) (*User, error) {
	u, _, err := s.checkToken(ctx, hashSecret(secret), nil, kinds)
	return u, err
}

// resolve is ResolveRequest and ResolveCastRequest: the token's checks
// (checkToken), then the touch.
func (s *Service) resolve(ctx context.Context, secret string, p Presence, media *bookMedia, kinds []string) (*User, Credential, error) {
	hash := hashSecret(secret)
	u, row, err := s.checkToken(ctx, hash, media, kinds)
	if err != nil {
		return nil, Credential{}, err
	}
	cred := Credential{ID: row.id, Kind: row.kind, DeviceID: row.deviceID, DeviceName: row.deviceName, Client: row.client,
		Accepts: row.acceptsFor(p.Client), Book: row.grant.path, Editor: row.grant.editor}
	if p.Client.App != "" {
		cred.Client = p.Client
	}
	if p.Accepts != nil {
		cred.Accepts = *p.Accepts
	}
	if neverTouched(row.kind) || !s.needsTouch(row, p) {
		return u, cred, nil
	}
	// The touch drops the token's own cached row, whose last_seen, address, app
	// and content kinds it changed, so the next request reads them again
	// (needsTouch); a lookup that read the row before the touch committed puts
	// nothing after the drop (lookupToken's mark). A cast token's use also moves
	// its expiry (castExpiry; "" for every other kind).
	defer s.tokens.Delete(hash)
	slideTo := ""
	if row.kind == KindCast {
		slideTo = s.castExpiry(row.grant)
	}
	if s.beforeTouch != nil {
		s.beforeTouch()
	}
	// A session never presented (last_seen NULL) is one an invite replay may
	// still rotate (replayInvite), so its first touch is what makes it
	// presented: the request is authorized only when that touch wrote the row
	// under the bearer it checked. A replay committing first leaves the touch
	// nothing to write (a 401: that bearer is gone), and a touch committing first
	// refuses the replay, so no request acts on, or mints by row id through, a
	// bearer the replay then rotates. A failed touch fails the request (the 503
	// of a token not checked). Every other touch is best effort.
	wrote, err := s.touch(ctx, row.id, hash, row.kind, p, slideTo, u)
	if row.kind == KindSession && !row.lastSeen.Valid {
		if err != nil {
			return nil, Credential{}, err
		}
		if !wrote {
			return nil, Credential{}, ErrInvalidToken
		}
	}
	return u, cred, nil
}

// touchRowSQL is a token's touch: last_seen (?1), the address when the
// request had one (?2) and the app only when the request named one (?3-?5),
// decided in SQL rather than from the value read before it, so a request
// without the header racing one with it (covers loading beside an API call)
// never writes back the stale app; the content kinds when the request listed
// any or none (?12, NULL when it didn't say), always with the build that listed
// them (?13, ClientInfo.build), so whatever app the row names by then, the list
// holds for its sender alone (acceptsFor); and a cast token's sliding expiry
// (?7, "" for none: castExpiry), which never shortens it and never revives one
// already past (?8, now as s.ts() writes it; expires_at is RFC3339 UTC, so it
// compares as text). A token signed out since its read is left as it is. The
// address is written only while the account's member kind is still the one the
// request was read under (?9, NULL for no household member) in the household it
// was read under (?11, the owner's id; NULL for none): a grown-up switched to a
// kid between a request's read and its touch has their addresses forgotten
// (clearKidCredentials), and the touch must not write back the one the
// grown-up's request came from for their owner to see (server#217); nor may a
// kid's request read before a move to another owner's household (the same
// kind, its addresses cleared too) show the new owner the address the kid had
// in the old one (server#504). The next request, read as it is now, records
// it. A bearer hash (?10, "" for any) touches
// the row only while it still holds that bearer: an invite replay may rotate a
// never-presented session's bearer between a request's read and its touch
// (resolve).
const touchRowSQL = `UPDATE tokens SET last_seen = ?1,
        last_ip = CASE WHEN ?2 <> '' AND EXISTS (SELECT 1 FROM users WHERE id = tokens.user_id
                                                  AND member_kind IS ?9 AND managed_by IS ?11)
                       THEN ?2 ELSE last_ip END,
        client_app = CASE WHEN ?3 = '' THEN client_app ELSE ?3 END,
        client_version = CASE WHEN ?3 = '' THEN client_version ELSE ?4 END,
        client_platform = CASE WHEN ?3 = '' THEN client_platform ELSE ?5 END,
        client_accepts = COALESCE(?12, client_accepts),
        client_accepts_build = CASE WHEN ?12 IS NULL THEN client_accepts_build ELSE ?13 END,
        expires_at = CASE WHEN ?7 <> '' AND expires_at > ?8 THEN MAX(expires_at, ?7) ELSE expires_at END
  WHERE id = ?6 AND revoked = 0 AND (?10 = '' OR token_hash = ?10)`

// touch writes token id's touch (touchRowSQL), of kind, as p reports the
// request and moving a cast token's expiry to slideTo ("" leaves it), the
// address only while the account's member kind and owner are still readAs's
// (the User the request was read as; nil when the touch records no address),
// and only while the row still holds the
// bearer hash ("" for any). It reports whether it wrote the row. It is
// user state: it leaves the content generation, and so every cache keyed on
// it, where it was (store.DB.ExecUserState); a caller holding the token's
// cached row drops it. A cast token's last_seen is in milliseconds (castStamp).
func (s *Service) touch(ctx context.Context, id int64, hash, kind string, p Presence, slideTo string, readAs *User) (bool, error) {
	stamp := s.ts()
	if kind == KindCast {
		stamp = s.castStamp()
	}
	// nil binds NULL: no household member, no owner.
	var memberKind *string
	var owner *int64
	if readAs != nil {
		memberKind = readAs.MemberKind
		if readAs.ManagedBy != nil {
			owner = &readAs.ManagedBy.ID
		}
	}
	res, err := s.db.ExecUserState(ctx, touchRowSQL,
		stamp, p.IP, p.Client.App, p.Client.Version, p.Client.Platform, id, slideTo, s.ts(), memberKind, hash, owner,
		p.Accepts, p.Client.build())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// checkToken is whether hash (hashSecret's) is a valid token of one of kinds, writing
// nothing: lookupToken's checks, then a cast token only when media names the
// book media the request reads and its grant covers it, and a bridge token
// (only ever listed by the Bridge's own routes) only while its admin is still
// an admin (lookupToken already refuses a disabled one).
func (s *Service) checkToken(ctx context.Context, hash string, media *bookMedia, kinds []string) (*User, tokenRow, error) {
	u, row, err := s.lookupToken(ctx, hash, kinds...)
	if err != nil {
		return nil, tokenRow{}, err
	}
	if row.kind == KindCast && (media == nil || !row.grant.covers(*media)) {
		return nil, tokenRow{}, ErrInvalidToken
	}
	if row.kind == KindBridge && u.Role != RoleAdmin {
		return nil, tokenRow{}, ErrInvalidToken
	}
	return u, row, nil
}

// needsTouch reports whether a request must write its token's row: last_seen is
// unset, unreadable, ahead of the clock or touchInterval old (a cast token's
// CastTouchInterval: the cap ranks them by it), or the request reports an
// address, an app or a list of content kinds (or its sender) the row doesn't hold.
func (s *Service) needsTouch(row tokenRow, p Presence) bool {
	if (p.IP != "" && p.IP != row.lastIP) || (p.Client.App != "" && p.Client != row.client) ||
		(p.Accepts != nil && (*p.Accepts != row.accepts || p.Client.build() != row.acceptsBuild)) || !row.lastSeen.Valid {
		return true
	}
	seen, err := time.Parse(time.RFC3339, row.lastSeen.String)
	if err != nil {
		return true
	}
	every := touchInterval
	if row.kind == KindCast {
		every = CastTouchInterval
	}
	age := s.now().Sub(seen)
	return age < 0 || age >= every
}

// tokenRow is what lookupToken reads about a valid token besides its user.
type tokenRow struct {
	id         int64
	kind       string
	codeID     sql.NullInt64 // parent auth code of a linked pairing token
	deviceName string
	client     ClientInfo
	// accepts is the content kinds last listed and acceptsBuild the build that
	// listed them (ClientInfo.build): read through acceptsFor.
	accepts      Accepts
	acceptsBuild string
	lastSeen     sql.NullString
	lastIP       string
	// deviceID is the device the token acts for: its own id, or for a cast token
	// the sender's token that minted it.
	deviceID int64
	// grant is a cast token's book (cast_grants), zero for every other kind.
	grant castGrant
}

// acceptsFor is the stored list as it holds for a request naming c (zero: none)
// and listing nothing: the list belongs to the app and version that sent it, so
// c goes by it only as that build. A request naming no app (a stream's ?token=)
// goes by the list of the app the token last named, or one that named no app
// either.
func (r tokenRow) acceptsFor(c ClientInfo) Accepts {
	if b := c.build(); r.acceptsBuild == b || b == "" && r.acceptsBuild == r.client.build() {
		return r.accepts
	}
	return ""
}

// lookupToken resolves a token hash whose kind is one of the accepted kinds to
// its (partial) user and token row, applying the shared validity checks. The
// user carries the household member fields (managed_by, member_kind, the member
// rule) and is_demo, read through ownerJoin in the same statement, so a kid's
// or a demo account's refusal and a member's scopes need no read of their own. Unknown, revoked and expired
// tokens and disabled users all return ErrInvalidToken, and so does a cast token
// without its grant or whose parent (the token that minted it) is signed out or
// expired (castGrantOf). The single definition of "is this token valid", shared
// by ResolveRequest and
// ResolveCastRequest (every authenticated request) and ConsumePairing
// (exchange). token_hash is globally unique, so the kind filter only rejects a
// real token presented where its kind is not accepted. A valid session, API key,
// bridge or feed token is answered from s.tokens until the next content write, its
// own touch or maxCachedTokenAge (tokencache.go), its expiry still checked against
// the clock each time.
func (s *Service) lookupToken(ctx context.Context, hash string, kinds ...string) (*User, tokenRow, error) {
	var (
		u       User
		row     tokenRow
		expires sql.NullString
		revoked bool
	)
	// The generation and the cache's mark are taken before the read, so a content
	// write that lands after it leaves what is cached here unused, and a touch
	// that lands after it (which drops the row it changed, leaving the
	// generation) has this read's row dropped too.
	gen, mark, read := s.db.ContentGeneration(), s.tokens.Mark(), s.now()
	if c, ok := s.tokens.Get(gen, hash); ok && slices.Contains(kinds, c.row.kind) && freshTokenRead(c.read, read) {
		if s.pastExpiry(c.expires) {
			return nil, tokenRow{}, ErrInvalidToken
		}
		u := cloneUser(c.user)
		return &u, c.row, nil
	}
	if len(kinds) == 1 && kinds[0] == KindBridge {
		if err := s.checkBridgeHash(ctx, hash); err != nil {
			return nil, tokenRow{}, err
		}
	}
	args := make([]any, 0, len(kinds)+1)
	args = append(args, hash)
	for _, k := range kinds {
		args = append(args, k)
	}
	var member memberScan
	err := s.db.QueryRowContext(ctx,
		`SELECT u.id, u.username, u.role, u.disabled, u.is_demo, t.id, t.kind, t.expires_at, t.revoked, t.auth_code_id,
		        t.device_name, t.client_app, t.client_version, t.client_platform, t.client_accepts,
		        t.client_accepts_build, t.last_seen, t.last_ip,
		        `+memberColumns+`
		   FROM tokens t JOIN users u ON u.id = t.user_id`+ownerJoin+`
		  WHERE t.token_hash = ? AND t.kind IN (`+inPlaceholders(len(kinds))+`)`, args...).
		Scan(append([]any{&u.ID, &u.Username, &u.Role, &u.Disabled, &u.IsDemo, &row.id, &row.kind, &expires, &revoked, &row.codeID,
			&row.deviceName, &row.client.App, &row.client.Version, &row.client.Platform, &row.accepts,
			&row.acceptsBuild, &row.lastSeen, &row.lastIP},
			member.dest()...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, tokenRow{}, ErrInvalidToken
	}
	if err != nil {
		return nil, tokenRow{}, err
	}
	if revoked || u.Disabled || s.pastExpiry(expires) {
		return nil, tokenRow{}, ErrInvalidToken
	}
	member.apply(&u)
	row.deviceID = row.id
	// Only a cast token has a grant and a parent to read: every other token's
	// lookup is this one two-table query, and a valid session, API key, bridge or feed
	// token's is then answered from s.tokens until the next content write or touch.
	switch {
	case row.kind == KindCast:
		if err := s.castGrantOf(ctx, &row); err != nil {
			return nil, tokenRow{}, err
		}
	case singleUse(row.kind):
	default:
		s.tokens.PutMarked(gen, mark, hash, cachedToken{user: cloneUser(u), row: row, expires: expires, read: read})
	}
	return &u, row, nil
}

// inPlaceholders returns "?,?,..." with n placeholders for a SQL IN clause. The
// 1- to 3-kind cases (every per-request auth path: requireAuth's session or API
// key, a book's media adding a cast token) return a constant string, so
// lookupToken builds no placeholder list on that hot path.
func inPlaceholders(n int) string {
	switch n {
	case 1:
		return "?"
	case 2:
		return "?,?"
	case 3:
		return "?,?,?"
	}
	if n <= 0 {
		return ""
	}
	return "?" + strings.Repeat(",?", n-1)
}

// SignOut ends the session or API key that authenticated the request. An invite
// replay can rotate a session's bearer between authentication and this write,
// but its row id stays the same. The browser's sign-in key stays remembered.
func (s *Service) SignOut(ctx context.Context, userID, tokenID int64) error {
	_, err := s.db.ExecDurable(ctx, "SignOut",
		`UPDATE tokens SET revoked = 1 WHERE id = ? AND user_id = ? AND kind IN (?, ?)`,
		tokenID, userID, KindSession, KindAPI)
	return err
}

// APIToken describes a user-minted API key for display. The plaintext secret is
// never included - only its SHA-256 hash is stored, by design - so this carries
// the key's metadata only. LastSeen is nil until the key has authenticated a
// request (rendered as JSON null).
type APIToken struct {
	ID        int64   `json:"id"`
	Label     string  `json:"label"`
	CreatedAt string  `json:"created_at"`
	LastSeen  *string `json:"last_seen"`
}

// keyMetaColumns is the column list backing APIToken (device_name is the key's
// user-facing label). Shared by IssueAPIToken's read-back and ListAPITokens so
// the shape stays in one place.
const keyMetaColumns = `id, device_name, created_at, last_seen`

func scanAPIToken(row interface{ Scan(...any) error }) (APIToken, error) {
	var (
		t        APIToken
		lastSeen sql.NullString
	)
	if err := row.Scan(&t.ID, &t.Label, &t.CreatedAt, &lastSeen); err != nil {
		return t, err
	}
	if lastSeen.Valid {
		t.LastSeen = &lastSeen.String
	}
	return t, nil
}

// IssueAPIToken mints a personal API key (kind=api, no expiry) for a user and
// returns the plaintext secret (shown once) plus the stored row's metadata for
// the create response. The secret is stored only as a hash. label is carried in
// device_name; callers trim/validate it before calling. session is the token
// the request authenticated with: the key records the device that session was
// made on (madeOn: a household member's sign-in on their owner's device), so
// the owner's password change and Sign out everywhere end a member's key made
// there as they end that sign-in (endSessions, server#361), and so do the
// device revoke's alsoMembers and leaveOwners. A kid's is refused inside the
// write (ErrKidAccount, refuseKid), and so is one from a session signed out
// since the request's check, another person's or a disabled account's
// (ErrInvalidToken, madeOn).
func (s *Service) IssueAPIToken(ctx context.Context, userID, session int64, label string) (string, APIToken, error) {
	secret, hash, err := generateToken()
	if err != nil {
		return "", APIToken{}, err
	}
	var meta APIToken
	err = s.db.WithTx(ctx, "IssueAPIToken", func(tx *sql.Tx) error {
		if err := refuseKid(ctx, tx, userID); err != nil {
			return err
		}
		on, err := madeOn(ctx, tx, userID, session)
		if err != nil {
			return err
		}
		res, err := s.insertTokenOn(ctx, tx, userID, hash, KindAPI, label, nil, nil, "", on, s.ts())
		if err != nil {
			return err
		}
		id, _ := res.LastInsertId()
		meta, err = scanAPIToken(tx.QueryRowContext(ctx, `SELECT `+keyMetaColumns+` FROM tokens WHERE id = ?`, id))
		return err
	})
	if err != nil {
		return "", APIToken{}, err
	}
	return secret, meta, nil
}

// ListAPITokens returns a user's live (non-revoked) API keys, newest first, as
// metadata only (never a secret or hash).
func (s *Service) ListAPITokens(ctx context.Context, userID int64) ([]APIToken, error) {
	return listKeys(ctx, s.db, userID, KindAPI)
}

// listKeys returns a user's live tokens of kind (an owner-held key: KindAPI,
// KindReader), newest first, as metadata only; nil for none. q is the store or
// a transaction (a member's tokens read in the snapshot that checked them).
func listKeys(ctx context.Context, q querier, userID int64, kind string) ([]APIToken, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT `+keyMetaColumns+` FROM tokens
		  WHERE user_id = ? AND kind = ? AND revoked = 0
		  ORDER BY created_at DESC, id DESC`, userID, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []APIToken
	for rows.Next() {
		t, err := scanAPIToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// RevokeTokenByID revokes a user's own API key by id. It is scoped to the owner
// and to kind=api, so it never touches another user's token nor a session/
// pairing token: an id matching no live api key of this user returns ErrNotFound
// (the transport maps it to 404). Backs DELETE /auth/tokens/{id}.
func (s *Service) RevokeTokenByID(ctx context.Context, userID, id int64) error {
	return s.revokeKey(ctx, "RevokeTokenByID", userID, id, KindAPI)
}

// revokeKey revokes userID's live token id of kind (an owner-held key); any
// other id is ErrNotFound and untouched. op names the write.
func (s *Service) revokeKey(ctx context.Context, op string, userID, id int64, kind string) error {
	return s.db.WithDurableTx(ctx, op, func(tx *sql.Tx) error {
		return revokeKeyTx(ctx, tx, userID, id, kind)
	})
}

// revokeKeyTx is revokeKey inside the caller's transaction.
func revokeKeyTx(ctx context.Context, ex sqlExecer, userID, id int64, kind string) error {
	res, err := ex.ExecContext(ctx,
		`UPDATE tokens SET revoked = 1
		  WHERE id = ? AND user_id = ? AND kind = ? AND revoked = 0`, id, userID, kind)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// sqlExecer is satisfied by both *store.DB and *sql.Tx, so the auth_codes helpers
// below can run either standalone or inside a transaction.
type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// expiresAt renders an expiry timestamp ttl from now, or nil for "no expiry"
// (ttl <= 0). The single place auth-code lifetimes are computed.
func (s *Service) expiresAt(ttl time.Duration) any {
	if ttl <= 0 {
		return nil
	}
	return s.now().Add(ttl).UTC().Format(time.RFC3339)
}

// pastExpiry reports whether an RFC3339 expiry stamp is reached - the
// read-side twin of expiresAt. NULL (no expiry) and unparsable stamps count as
// not expired. A stamp ends its credential at that second, as the SQL checks
// read it (valid while expires_at > s.ts(): touchRowSQL, spendableSQL, a code's
// claim), so a token this answers for is one the touch still slides.
func (s *Service) pastExpiry(expires sql.NullString) bool {
	if !expires.Valid {
		return false
	}
	t, err := time.Parse(time.RFC3339, expires.String)
	return err == nil && !s.now().Before(t)
}

// insertAuthCode writes one auth_codes row. Shared by invite and recovery mints
// so the column list lives in a single place.
func insertAuthCode(ctx context.Context, ex sqlExecer, hash string, userID int64, label string, maxUses int, expires any, createdAt, kind string) error {
	_, err := ex.ExecContext(ctx,
		`INSERT INTO auth_codes(code_hash, user_id, label, max_uses, expires_at, created_at, kind)
		 VALUES(?,?,?,?,?,?,?)`, hash, userID, label, maxUses, expires, createdAt, kind)
	return err
}

// CreateAuthCode generates a redeemable invite code bound to a user, without the
// supersede-on-mint hygiene - used by the first-run bootstrap, which has no prior
// invites to supersede. maxUses 0 means unlimited; ttl <= 0 means no expiry. The
// code is returned once. Admin minting goes through CreateInvite.
func (s *Service) CreateAuthCode(ctx context.Context, userID int64, label string, maxUses int, ttl time.Duration) (string, error) {
	code, hash, err := generateAuthCode()
	if err != nil {
		return "", err
	}
	if err := insertAuthCode(ctx, s.db, hash, userID, label, maxUses, s.expiresAt(ttl), s.ts(), CodeInvite); err != nil {
		return "", err
	}
	return code, nil
}

// CreateInvite mints a fresh invite for a user and, in the same transaction,
// supersedes the user's currently-active (still-redeemable) invites so there is
// exactly one active invite per user. Spent (used-up) and expired invites are
// left untouched as history. The code is returned once. A kid holds no invite
// (only their owner sets up their devices), so a kid's is ErrKidAccount, read in
// the same transaction (refuseKid); a missing user is ErrNotFound.
func (s *Service) CreateInvite(ctx context.Context, userID int64, label string, maxUses int, ttl time.Duration) (Minted, error) {
	code, hash, err := generateAuthCode()
	if err != nil {
		return Minted{}, err
	}
	expires := s.expiresAt(ttl)
	if err := s.db.WithDurableTx(ctx, "CreateInvite", func(tx *sql.Tx) error {
		if err := refuseKid(ctx, tx, userID); err != nil {
			return err
		}
		if err := supersedeActiveInvites(ctx, tx, userID, s.ts()); err != nil {
			return err
		}
		return insertAuthCode(ctx, tx, hash, userID, label, maxUses, expires, s.ts(), CodeInvite)
	}); err != nil {
		return Minted{}, err
	}
	m := Minted{Code: code, MaxUses: maxUses}
	if e, ok := expires.(string); ok {
		m.ExpiresAt = e
	}
	return m, nil
}

// Minted is an invite as minted or rotated: the code, returned this once and
// never stored in the clear, and the lifetime it was given.
type Minted struct {
	Code      string
	MaxUses   int    // 0 = unlimited
	ExpiresAt string // RFC3339 UTC; "" = never
}

// supersedeActiveInvites deletes a user's still-redeemable invites - those not
// used up and not expired - so a freshly minted invite is the only active one.
// Used-up and expired invites are kept as history. now is an RFC3339 UTC stamp,
// as is expires_at, so the lexical comparison is chronological.
func supersedeActiveInvites(ctx context.Context, ex sqlExecer, userID int64, now string) error {
	_, err := ex.ExecContext(ctx,
		`DELETE FROM auth_codes
		  WHERE user_id = ? AND kind = ?
		    AND (max_uses = 0 OR uses < max_uses)
		    AND (expires_at IS NULL OR expires_at > ?)`,
		userID, CodeInvite, now)
	return err
}

// RotateAuthCode regenerates an existing invite's secret in place: the old code
// stops working and a fresh one is returned (once), without leaving a new row
// behind. The invite's max_uses is preserved, its use counter and redeemed_at are
// reset (pending again), and its expiry is renewed for the same window it was
// originally granted (so resending a nearly-/already-expired invite yields a
// usable one). Pairing tokens linked to the code are revoked in the same
// transaction - the row survives rotation, so the delete cascade never fires -
// which disconnects any QR still on screen from the old secret, and its invite
// exchanges (the devices that used it, their replays) are dropped with its uses.
// Only invite-kind
// codes rotate (recovery codes are user-owned); a missing or non-invite id
// returns ErrNotFound. The user's other still-redeemable invites are retired,
// keeping one active invite per user. An invite whose user is a kid is
// ErrKidAccount (refuseKid, in the transaction): rotating would revive a code
// into an account that holds none. This backs the admin "Rotate".
func (s *Service) RotateAuthCode(ctx context.Context, id int64) (Minted, error) {
	code, hash, err := generateAuthCode()
	if err != nil {
		return Minted{}, err
	}
	m := Minted{Code: code}
	if err := s.db.WithDurableTx(ctx, "RotateAuthCode", func(tx *sql.Tx) error {
		var (
			createdAt string
			expires   sql.NullString
		)
		var userID int64
		err := tx.QueryRowContext(ctx,
			`SELECT created_at, expires_at, max_uses, user_id FROM auth_codes WHERE id = ? AND kind = ?`,
			id, CodeInvite).Scan(&createdAt, &expires, &m.MaxUses, &userID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := refuseKid(ctx, tx, userID); err != nil {
			return err
		}
		// Renew the expiry for the same duration the invite was originally granted,
		// measured from now - preserving the admin's chosen lifetime without storing
		// the TTL separately.
		var newExpires any
		if expires.Valid && expires.String != "" {
			if c, e1 := time.Parse(time.RFC3339, createdAt); e1 == nil {
				if x, e2 := time.Parse(time.RFC3339, expires.String); e2 == nil && x.After(c) {
					m.ExpiresAt = s.now().Add(x.Sub(c)).UTC().Format(time.RFC3339)
					newExpires = m.ExpiresAt
				}
			}
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE auth_codes
			    SET code_hash = ?, uses = 0, created_at = ?, expires_at = ?, redeemed_at = NULL
			  WHERE id = ? AND kind = ?`,
			hash, s.ts(), newExpires, id, CodeInvite); err != nil {
			return err
		}
		// A rotated invite is the user's one active invite again (rotating an
		// expired or used-up one revives it), so retire any other that is still
		// redeemable - the same rule CreateInvite keeps.
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM auth_codes
			  WHERE user_id = ? AND kind = ? AND id != ?
			    AND (max_uses = 0 OR uses < max_uses)
			    AND (expires_at IS NULL OR expires_at > ?)`,
			userID, CodeInvite, id, s.ts()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tokens SET revoked = 1 WHERE auth_code_id = ?`, id); err != nil {
			return err
		}
		// The exchanges of the old secret go with its uses: a device that paired
		// through it claims a use of the renewed invite like any other, and no
		// replay carries over (invite_exchanges is keyed on the code, which the
		// rotation keeps).
		_, err = tx.ExecContext(ctx, `DELETE FROM invite_exchanges WHERE code_id = ?`, id)
		return err
	}); err != nil {
		return Minted{}, err
	}
	return m, nil
}

// GenerateRecoveryCode mints a durable, reusable recovery code the user holds to
// re-authenticate after signing out or losing a device. It atomically replaces
// any existing recovery code for the user (so there is always at most one) and is
// returned once. Recovery codes never expire and have no use cap; they redeem
// through the same path as invites. session is the token the request
// authenticated with: one signed out since the request's check, or an account
// disabled since, is ErrInvalidToken, read inside the write (signedIn), so a
// code minted as a password change or Sign out everywhere commits is never one
// that change missed (endSessions deletes the person's recovery code, and this
// one never expires).
func (s *Service) GenerateRecoveryCode(ctx context.Context, userID, session int64) (string, error) {
	code, hash, err := generateAuthCode()
	if err != nil {
		return "", err
	}
	if err := s.db.WithDurableTx(ctx, "GenerateRecoveryCode", func(tx *sql.Tx) error {
		if err := refuseKid(ctx, tx, userID); err != nil {
			return err // a kid holds no recovery code
		}
		if err := signedIn(ctx, tx, userID, session); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM auth_codes WHERE user_id = ? AND kind = ?`, userID, CodeRecovery); err != nil {
			return err
		}
		return insertAuthCode(ctx, tx, hash, userID, CodeRecovery, 0, nil, s.ts(), CodeRecovery)
	}); err != nil {
		return "", err
	}
	return code, nil
}

// ClearRecoveryCode removes a user's recovery code, if any. Wired to both the
// user's own DELETE /auth/recovery and the admin's per-user revoke.
func (s *Service) ClearRecoveryCode(ctx context.Context, userID int64) error {
	_, err := s.db.ExecDurable(ctx, "ClearRecoveryCode",
		`DELETE FROM auth_codes WHERE user_id = ? AND kind = ?`, userID, CodeRecovery)
	return err
}

// AuthCode describes an issued auth code for admin display. The plaintext code
// is never included - only its hash is stored, by design - so this carries the
// code's metadata only (label, lifetimes and usage).
type AuthCode struct {
	ID         int64  `json:"id"`
	Label      string `json:"label"`
	MaxUses    int    `json:"max_uses"` // 0 = unlimited
	Uses       int    `json:"uses"`
	ExpiresAt  string `json:"expires_at,omitempty"`  // empty = no expiry
	RedeemedAt string `json:"redeemed_at,omitempty"` // empty = never redeemed (pending)
	CreatedAt  string `json:"created_at"`
}

// ListAuthCodes returns the invite codes issued for a user, newest first.
// Recovery codes are deliberately excluded - they are user-owned and surfaced to
// the admin only as the User.HasRecovery flag, never as an actionable invite.
func (s *Service) ListAuthCodes(ctx context.Context, userID int64) ([]AuthCode, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, label, max_uses, uses, expires_at, redeemed_at, created_at
		   FROM auth_codes WHERE user_id = ? AND kind = ?
		   ORDER BY created_at DESC, id DESC`, userID, CodeInvite)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuthCode
	for rows.Next() {
		var c AuthCode
		if err := scanAuthCode(rows, &c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Invite is an invite code with the account it pairs, for the console's list of
// every invite. Like AuthCode it never carries the code itself.
type Invite struct {
	AuthCode
	UserID   int64  `json:"user_id"`
	Username string `json:"username"`
}

// ListInvites returns every account's invite codes, newest first (recovery
// codes excluded, as in ListAuthCodes).
func (s *Service) ListInvites(ctx context.Context) ([]Invite, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT a.id, a.label, a.max_uses, a.uses, a.expires_at, a.redeemed_at, a.created_at,
		        u.id, u.username
		   FROM auth_codes a JOIN users u ON u.id = a.user_id
		  WHERE a.kind = ?
		  ORDER BY a.created_at DESC, a.id DESC`, CodeInvite)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Invite{}
	for rows.Next() {
		var inv Invite
		if err := scanAuthCode(rows, &inv.AuthCode, &inv.UserID, &inv.Username); err != nil {
			return nil, err
		}
		out = append(out, inv)
	}
	return out, rows.Err()
}

// scanAuthCode reads the auth_codes columns ListAuthCodes selects, then any
// extra columns into extra.
func scanAuthCode(rows *sql.Rows, c *AuthCode, extra ...any) error {
	var expires, redeemed sql.NullString
	dest := append([]any{&c.ID, &c.Label, &c.MaxUses, &c.Uses, &expires, &redeemed, &c.CreatedAt}, extra...)
	if err := rows.Scan(dest...); err != nil {
		return err
	}
	c.ExpiresAt = expires.String
	c.RedeemedAt = redeemed.String
	return nil
}

// RevokeAuthCode deletes an issued auth code by id, immediately invalidating it.
func (s *Service) RevokeAuthCode(ctx context.Context, id int64) error {
	_, err := s.db.ExecDurable(ctx, "RevokeAuthCode", `DELETE FROM auth_codes WHERE id = ?`, id)
	return err
}

// RedeemedCode is a validated auth code resolved WITHOUT consuming a use. The
// use is claimed when a device actually pairs (ConsumePairing), so opening
// an invite link never burns a use on its own.
type RedeemedCode struct {
	User    *User
	CodeID  int64
	Kind    string // CodeInvite | CodeRecovery
	MaxUses int    // 0 = unlimited
	Uses    int
	// ExpiresAt is the code's RFC3339 UTC expiry, "" = never.
	ExpiresAt string
}

// UsesRemaining reports how many more devices can pair via this code, or nil
// for unlimited. At least 1, except 0 for a used-up invite ResolveAuthCode (the
// only constructor) lets through while one of its exchanges can be replayed
// (replayOpen): only that device's replay comes of it. Advisory: concurrent
// exchanges may consume uses after it is computed.
func (rc *RedeemedCode) UsesRemaining() *int {
	if rc.MaxUses == 0 {
		return nil
	}
	n := rc.MaxUses - rc.Uses
	return &n
}

// codeState classifies whether an auth code can still claim a use:
// ErrCodeExpired past its expiry, ErrCodeExhausted at its use cap, nil while
// redeemable. The single Go definition of code liveness, shared by
// ResolveAuthCode and the failed-claim classification in ConsumePairing;
// the claim UPDATE's WHERE clause is its atomic SQL twin.
func (s *Service) codeState(maxUses, uses int, expires sql.NullString) error {
	if s.pastExpiry(expires) {
		return ErrCodeExpired
	}
	if maxUses > 0 && uses >= maxUses {
		return ErrCodeExhausted
	}
	return nil
}

// ResolveAuthCode validates a presented code and returns it with its bound
// user - without consuming a use. Expired, exhausted, and disabled-/deleted-user
// codes are rejected (so the caller never renders a QR that could not exchange),
// but nothing is written: no use is burned and redeemed_at is not stamped. The
// caller typically then mints a linked pairing token via IssuePairingToken. An
// invite used up while one of its exchanges can still be replayed (replayOpen)
// resolves too: the device whose answer was lost, then reloaded, needs a new
// pairing token to replay through (server#621), and any other device's claim on
// it is refused as used up. Not a kid's: a switch to kid keeps a used-up invite
// as history but revokes every open pairing token (clearKidCredentials), so no
// code mints one into a kid's account again.
func (s *Service) ResolveAuthCode(ctx context.Context, code string) (*RedeemedCode, error) {
	hash := hashSecret(normalizeCode(code))
	var (
		rc      RedeemedCode
		userID  int64
		expires sql.NullString
		// spent is the code's own state when only an open replay lets it through.
		spent error
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT id, user_id, kind, max_uses, uses, expires_at FROM auth_codes WHERE code_hash = ?`, hash).
		Scan(&rc.CodeID, &userID, &rc.Kind, &rc.MaxUses, &rc.Uses, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrInvalidCode
	}
	if err != nil {
		return nil, err
	}
	if err := s.codeState(rc.MaxUses, rc.Uses, expires); err != nil {
		open := false
		if errors.Is(err, ErrCodeExhausted) {
			var qerr error
			if open, qerr = s.replayOpen(ctx, rc.CodeID); qerr != nil {
				return nil, qerr
			}
		}
		if !open {
			// Still ErrInvalidCode, and which way it is dead (ErrCodeExpired or
			// ErrCodeExhausted), so the connect page can say "already used".
			return nil, fmt.Errorf("%w: %w", ErrInvalidCode, err)
		}
		spent = err
	}
	rc.ExpiresAt = expires.String
	u, err := s.GetUser(ctx, userID)
	if errors.Is(err, ErrNotFound) {
		return nil, ErrInvalidCode
	}
	if err != nil {
		return nil, err
	}
	if u.Disabled {
		return nil, ErrInvalidCode
	}
	if spent != nil && u.IsKid() {
		return nil, fmt.Errorf("%w: %w", ErrInvalidCode, spent)
	}
	rc.User = u
	return &rc, nil
}

// replayOpen reports whether used-up code id has an exchange replayInvite could
// still replay (inviteReplayableSQL).
func (s *Service) replayOpen(ctx context.Context, id int64) (bool, error) {
	var open bool
	err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM invite_exchanges e JOIN tokens s ON s.id = e.session_id
		  WHERE e.code_id = ?2 AND `+inviteReplayableSQL+`)`,
		s.ts(), id).Scan(&open)
	return open, err
}

// recoveryPairingTTL bounds a pairing token minted from a recovery code: the
// code itself never expires, so the token carries a short lifetime of its own
// (multi-scan within it) instead of being eternal.
const recoveryPairingTTL = 10 * time.Minute

// IssuePairingToken mints a pairing token linked to rc's code, making the QR
// built from it as redeemable as the code itself: exchange claims a use on the
// code, and the token dies with the code (cascade on delete/supersede, revoke
// on rotate). Invite-kind tokens carry no expiry of their own - the parent
// invite's expiry and use cap govern them at exchange, which is what lets
// ConsumePairing report "invite has expired" (or used up) rather than a generic
// token error, until the daily retention deletes the token with its dead invite
// (PruneSingleUseTokens): a QR scanned after that gets the generic error.
// Recovery-kind tokens get recoveryPairingTTL instead.
func (s *Service) IssuePairingToken(ctx context.Context, rc *RedeemedCode) (string, error) {
	secret, hash, err := generateToken()
	if err != nil {
		return "", err
	}
	var expires any
	if rc.Kind == CodeRecovery {
		expires = s.expiresAt(recoveryPairingTTL)
	}
	if _, err := s.insertToken(ctx, s.db, rc.User.ID, hash, KindPairing, "", expires, rc.CodeID, ""); err != nil {
		return "", err
	}
	return secret, nil
}

// PruneSingleUseTokens deletes the single-use tokens (singleUse: pairing and
// single sign-on) that can never be used again. Pairing tokens that can never
// pair again:
// spent (an unlinked token is revoked by its exchange, every one by a sign-out
// or its code's rotation), past their own expiry (minutes after the mint), or
// linked to a code that is expired or used up (a rotation that revives the code
// revokes its tokens first, so none of them could pair again either). The rows
// would otherwise pile up, one per QR shown; a code's own row, its uses and its
// expiry are untouched. A single sign-on's token (KindOIDC) goes the same way,
// spent or expired. Run by the daily retention beside PruneCastTokens. It
// reports how many it deleted. A spent invite's pairing tokens stay while one of
// its exchanges has an open replay, through the minute in which that device can
// recover its session (through the token it used, or another).
func (s *Service) PruneSingleUseTokens(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM tokens
	  WHERE kind IN `+singleUseKindsSQL+`
	    AND (revoked = 1 OR expires_at < ?1
	         OR (auth_code_id IS NOT NULL AND NOT EXISTS (
	               SELECT 1 FROM auth_codes c WHERE c.id = tokens.auth_code_id
	                  AND (c.max_uses = 0 OR c.uses < c.max_uses)
	                  AND (c.expires_at IS NULL OR c.expires_at > ?1))
	             AND NOT EXISTS (
	               SELECT 1 FROM invite_exchanges e WHERE e.code_id = tokens.auth_code_id AND e.retry_until >= ?1)))`, s.ts())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// spendableSQL is a single-use token's validity read again inside the
// transaction that spends it (exchangeSession), over tokens: token ?1 of kind
// ?2, unrevoked, unexpired at ?3 (s.ts(); expires_at is RFC3339 UTC, so it
// compares as text) and its account enabled. lookupToken read the same before
// the transaction; a Sign out everywhere, a password change (endSessions), a
// household joined (leaveOwners) or an account disabled that committed since
// is caught here.
const spendableSQL = `token_hash = ?1 AND kind = ?2 AND revoked = 0 AND (expires_at IS NULL OR expires_at > ?3)
	AND user_id IN (SELECT id FROM users WHERE disabled = 0)`

// spendToken marks the token hash of kind used inside tx, at now, while it is
// still spendable (spendableSQL), revoking it when revoke (a single-use token's
// one use; a linked pairing token stays, its code governing it). Two racing
// callers cannot both revoke it, nor one racing a sign-out spend it; the loser
// gets ErrInvalidToken.
func spendToken(ctx context.Context, tx *sql.Tx, hash, kind, now string, revoke bool) error {
	set := `last_seen = ?3`
	if revoke {
		set = `revoked = 1, ` + set
	}
	res, err := tx.ExecContext(ctx, `UPDATE tokens SET `+set+` WHERE `+spendableSQL, hash, kind, now)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrInvalidToken
	}
	return nil
}

// exchangeSession is the device's session for userID, from exchange: the one
// durable transaction that spends the single-use token presented (spendToken,
// at the transaction's now) and mints the session, or rotates the original
// session's bearer for a lost invite answer (replayInvite), with the account
// as that transaction reads it. A Sign out everywhere, a password change or a
// disabled account either committed before it, and the spend (spendableSQL)
// refuses the token, or commits after it and ends the session with the rest
// (endSessions): never a session that change missed. admit (nil: any account
// spendableSQL lets through) is asked of the account as the transaction reads
// it, a refusal ErrInvalidToken with nothing spent. Nothing is read after the
// commit, so a spent token always has its session answered.
func (s *Service) exchangeSession(ctx context.Context, op string, userID int64, admit func(*User) bool, exchange func(*sql.Tx, string) (string, error)) (*User, string, error) {
	if s.beforeSpend != nil {
		s.beforeSpend()
	}
	var (
		u       *User
		session string
	)
	err := s.db.WithDurableTx(ctx, op, func(tx *sql.Tx) error {
		var err error
		session, err = exchange(tx, s.ts())
		if err != nil {
			return err
		}
		if u, err = getUser(ctx, tx, userID); err != nil {
			return err
		}
		if admit != nil && !admit(u) {
			return ErrInvalidToken
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return u, session, nil
}

// Refused reports whether err is ConsumePairing's or ConsumeOIDC's refusal of
// the token presented (unknown, spent, expired, signed out, its invite used
// up or expired, or this device's one retry of it spent), as opposed to a
// failure to answer it (the database).
func Refused(err error) bool {
	return errors.Is(err, ErrInvalidToken) || errors.Is(err, ErrCodeExhausted) || errors.Is(err, ErrCodeExpired) || errors.Is(err, ErrInviteUsedByDevice)
}

// claimRefused says why ConsumePairing's claim on code id was refused, read in
// its transaction tx so the transport can tell the user why: the invite being
// gone means the token is orphaned (treat as invalid).
func (s *Service) claimRefused(ctx context.Context, tx *sql.Tx, id int64) error {
	var (
		maxUses, uses int
		cexp          sql.NullString
	)
	err := tx.QueryRowContext(ctx, `SELECT max_uses, uses, expires_at FROM auth_codes WHERE id = ?`, id).
		Scan(&maxUses, &uses, &cexp)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrInvalidToken
	}
	if err != nil {
		return err
	}
	if err := s.codeState(maxUses, uses, cexp); err != nil {
		return err
	}
	// Unreachable unless the SQL and Go liveness checks disagree; report the
	// claim failure as exhaustion rather than inventing a new state.
	return ErrCodeExhausted
}

// userColumns selects the user fields plus a derived last-activity timestamp
// (the newest tokens.last_seen across the account's tokens). ResolveRequest bumps
// it on authenticated requests (at most once a minute per token, a cast token's
// every CastTouchInterval and in milliseconds), so this
// reflects last use, not just sign-in, without a dedicated column. The household
// member columns follow (memberColumns, then the admin's switch, the typed name
// and how many members the person has: idx_users_managed_by). Read FROM
// userTables.
const userColumns = `u.id, u.username, u.role, u.disabled, u.password_hash, u.is_demo,
	(SELECT MAX(t.last_seen) FROM tokens t WHERE t.user_id = u.id),
	EXISTS(SELECT 1 FROM auth_codes c WHERE c.user_id = u.id AND c.kind = '` + CodeRecovery + `'),
	` + memberColumns + `,
	u.can_add_members, u.display_name, (SELECT COUNT(*) FROM users m WHERE m.managed_by = u.id), u.email`

// userTables is the account u with its owner o (ownerJoin).
const userTables = `users u` + ownerJoin

// ownerJoin joins a member's owner o to u (no row for everyone else): the
// primary key, so the request's own token lookup reads the member rule in its
// one statement.
const ownerJoin = ` LEFT JOIN users o ON o.id = u.managed_by`

// memberColumns reads u's household member columns and its owner o's (scanned by
// memberScan): the owner's id, username and typed name, the kind and access, and
// the member rule's two owner facts (an admin; a real owner: not u itself, not a
// member).
const memberColumns = `u.managed_by, o.username, o.display_name, u.member_kind, u.member_access,
	COALESCE(o.role = '` + RoleAdmin + `', 0), COALESCE(o.id <> u.id AND o.managed_by IS NULL, 0)`

// memberScan holds memberColumns as scanned.
type memberScan struct {
	owner                   sql.NullInt64
	ownerName, ownerDisplay sql.NullString
	kind, access            sql.NullString
	ownerAdmin, realOwner   bool
}

func (m *memberScan) dest() []any {
	return []any{&m.owner, &m.ownerName, &m.ownerDisplay, &m.kind, &m.access, &m.ownerAdmin, &m.realOwner}
}

// apply sets u's member fields. A member is all three columns or none
// (members.go keeps it so); a row that says otherwise reads as no member.
func (m *memberScan) apply(u *User) {
	if !m.owner.Valid || !m.kind.Valid || !m.access.Valid {
		return
	}
	u.ManagedBy = &UserRef{ID: m.owner.Int64, Username: m.ownerName.String, DisplayName: m.ownerDisplay.String}
	u.MemberKind, u.MemberAccess = &m.kind.String, &m.access.String
	if m.realOwner {
		u.MemberRule = &MemberRule{Owner: m.owner.Int64, Access: m.access.String, OwnerAdmin: m.ownerAdmin}
	}
}

func scanUser(row interface{ Scan(...any) error }) (User, error) {
	var (
		u           User
		hash        string
		lastSeen    sql.NullString
		hasRecovery bool
		member      memberScan
	)
	dest := append([]any{&u.ID, &u.Username, &u.Role, &u.Disabled, &hash, &u.IsDemo, &lastSeen, &hasRecovery},
		member.dest()...)
	if err := row.Scan(append(dest, &u.CanAddMembers, &u.DisplayName, &u.MembersCount, &u.Email)...); err != nil {
		return u, err
	}
	u.HasPassword = hash != ""
	u.LastSeenAt = lastSeen.String
	u.HasRecovery = hasRecovery
	member.apply(&u)
	return u, nil
}

// GetUser returns a user by ID.
func (s *Service) GetUser(ctx context.Context, id int64) (*User, error) {
	return getUser(ctx, s.db, id)
}

// getUser reads a user by ID through q (the reader, or a transaction):
// ErrNotFound when there is none.
func getUser(ctx context.Context, q rowQuerier, id int64) (*User, error) {
	u, err := scanUser(q.QueryRowContext(ctx,
		`SELECT `+userColumns+` FROM `+userTables+` WHERE u.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &u, err
}

// ListUsers returns all accounts ordered by username.
func (s *Service) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+userColumns+` FROM `+userTables+` ORDER BY u.username`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// CountDemoUsers returns the number of live demo accounts (is_demo = 1). Used to
// cap how many can exist at once.
func (s *Service) CountDemoUsers(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM users WHERE is_demo = 1`).Scan(&n)
	return n, err
}

// ReapIdleDemoUsers deletes demo accounts (is_demo = 1) whose most recent token
// activity (or, lacking any, their creation time) is older than cutoff. Their
// child rows (progress, bookmarks, notes, history, tokens, share grants) cascade
// via ON DELETE CASCADE. Returns the number of accounts deleted. Timestamps are
// stored as RFC3339 UTC, so the lexical comparison is chronological, but for a
// demo account's cast token (it may cast), whose created_at and last_seen are
// millisUTC (castStamp): that misorders only within the cutoff's second.
func (s *Service) ReapIdleDemoUsers(ctx context.Context, cutoff time.Time) (int64, error) {
	cut := cutoff.UTC().Format(time.RFC3339)
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM users
		  WHERE is_demo = 1
		    AND COALESCE(
		          (SELECT MAX(COALESCE(t.last_seen, t.created_at))
		             FROM tokens t WHERE t.user_id = users.id),
		          users.created_at
		        ) < ?`,
		cut)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// DeleteUser permanently removes an account. Deleting the last enabled admin is
// refused (ErrLastAdmin) so the console can never be locked out; deleting an
// unknown id is ErrNotFound. All of the user's durable state - sessions, auth
// codes, progress, bookmarks, notes, listening history and share grants - is
// removed by the schema's ON DELETE CASCADE rules (foreign_keys is ON, see
// store.Open). Files on disk are untouched (the library is the source of truth).
//
// The person's household members go with them, in the same transaction, except
// the ids in keep: those stay as ordinary accounts (their three member columns
// cleared, so they keep only their own grants). An id in keep that isn't one of
// this person's members is ErrInvalidKeepMembers and nothing changes.
func (s *Service) DeleteUser(ctx context.Context, id int64, keep []int64) (DeletedUser, error) {
	return s.deleteUser(ctx, id, keep, nil, false)
}

// DeleteUserListed is DeleteUser that deletes only the members in del (the
// console's delete dialog, server#222): every other member of the person's is
// kept as DeleteUser keeps one, so a member added after the dialog read the
// list is never deleted unseen. An id in del that isn't one of this person's
// members, or that keep names too, is ErrInvalidDeleteMembers, an id in keep
// that isn't one ErrInvalidKeepMembers, and nothing changes.
func (s *Service) DeleteUserListed(ctx context.Context, id int64, keep, del []int64) (DeletedUser, error) {
	return s.deleteUser(ctx, id, keep, del, true)
}

// deleteUser is DeleteUser and, listed, DeleteUserListed.
func (s *Service) deleteUser(ctx context.Context, id int64, keep, del []int64, listed bool) (DeletedUser, error) {
	keep = slices.Compact(slices.Sorted(slices.Values(keep)))
	var out DeletedUser
	err := s.db.WithDurableTx(ctx, "DeleteUser", func(tx *sql.Tx) error {
		// The account and the last-admin guard are read inside the write, as
		// UpdateUser's are: two admins removing each other at once can't both
		// pass the guard.
		u, err := getUser(ctx, tx, id)
		if err != nil {
			return err
		}
		if u.Role == RoleAdmin && !u.Disabled {
			if err := lastAdminGuard(ctx, tx, id); err != nil {
				return err
			}
		}
		kept := keep
		if listed {
			if kept, err = keepUnlisted(ctx, tx, id, keep, del); err != nil {
				return err
			}
		}
		list, err := json.Marshal(append([]int64{}, kept...)) // [] for none, never null
		if err != nil {
			return err
		}
		if out.MembersKept, err = s.keepMembers(ctx, tx, id, string(list)); err != nil {
			return err
		}
		if len(out.MembersKept) != len(kept) {
			return ErrInvalidKeepMembers
		}
		for _, m := range kept {
			if err := leaveOwners(ctx, tx, m, 0); err != nil {
				return err
			}
		}
		out.AudibleAccounts, err = deletedAudibleAccounts(ctx, tx, id)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM users WHERE managed_by = ?`, id)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		out.MembersDeleted = int(n)
		_, err = tx.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, id)
		return err
	})
	if err != nil {
		return DeletedUser{}, err
	}
	slices.Sort(out.MembersKept)
	return out, nil
}

// keepUnlisted is the members of owner's a listed delete keeps: every one not
// in del, read inside tx, so one added after the caller read the list stays.
// keep must name members only, del members not in keep (ErrInvalidKeepMembers,
// ErrInvalidDeleteMembers).
func keepUnlisted(ctx context.Context, tx *sql.Tx, owner int64, keep, del []int64) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM users WHERE managed_by = ? ORDER BY id`, owner)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var members []int64
	for rows.Next() {
		var m int64
		if err := rows.Scan(&m); err != nil {
			return nil, err
		}
		members = append(members, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, k := range keep {
		if !slices.Contains(members, k) {
			return nil, ErrInvalidKeepMembers
		}
	}
	for _, d := range del {
		if !slices.Contains(members, d) || slices.Contains(keep, d) {
			return nil, ErrInvalidDeleteMembers
		}
	}
	return slices.DeleteFunc(members, func(m int64) bool { return slices.Contains(del, m) }), nil
}

// keepMembers makes the ids in list (a JSON array) that are owner's members
// ordinary accounts, their three member columns cleared together (members.go),
// and returns their usernames ([] for none).
func (s *Service) keepMembers(ctx context.Context, tx *sql.Tx, owner int64, list string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `UPDATE users SET managed_by = NULL, member_kind = NULL, member_access = NULL,
	        updated_at = ?
	  WHERE managed_by = ? AND id IN (SELECT value FROM json_each(?)) RETURNING username`, s.ts(), owner, list)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	kept := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		kept = append(kept, name)
	}
	return kept, rows.Err()
}

// deletedAudibleAccounts captures the account ids before their owners' rows
// cascade. Kept members have already been detached. The job queue uses these
// ids after commit, even when the account was mapped to another library.
func deletedAudibleAccounts(ctx context.Context, tx *sql.Tx, id int64) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT account FROM audible_accounts
		WHERE user_id IN (SELECT ?1 UNION ALL SELECT id FROM users WHERE managed_by = ?1)`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var accounts []string
	for rows.Next() {
		var account string
		if err := rows.Scan(&account); err != nil {
			return nil, err
		}
		accounts = append(accounts, account)
	}
	return accounts, rows.Err()
}

// DeletedUser lists the Audible accounts that cascaded, the number of members
// deleted and the usernames of those kept ([] for none).
type DeletedUser struct {
	AudibleAccounts []string
	MembersDeleted  int
	MembersKept     []string
}

// SetPassword sets (or clears) an account's password. A non-empty password is
// hashed with argon2id; an empty password clears it (only valid for non-admins).
// A kid's is refused (ErrKidNoPassword: UpdateUser). Replacing or clearing a
// password the account had ends its sessions but keep (UserChanges.KeepToken);
// the first-run admin's notes follow in the same write (notePasswordSet).
func (s *Service) SetPassword(ctx context.Context, id int64, password string, keep int64) error {
	_, err := s.ChangePassword(ctx, id, password, keep)
	return err
}

// ChangePassword is SetPassword answering how many of the person's own sessions
// it ended (server#285, POST /auth/password's signed_out): 0 for a first
// password, which ends nothing. Their household members' sign-ins it ends too
// are not counted (endSessions' count).
func (s *Service) ChangePassword(ctx context.Context, id int64, password string, keep int64) (int64, error) {
	return s.updateUser(ctx, id, UserChanges{Password: &password, KeepToken: keep})
}

// UserChanges is a change to an account (the admin's PATCH /admin/users/{id}):
// nil leaves a field.
type UserChanges struct {
	// Username renames the account (the console's Your account step), trimmed:
	// not "" (ErrUsernameRequired), not another account's (ErrUsernameTaken), the
	// rules a new account's name follows. Sessions, codes and everything else
	// key on the account's id, so they stay.
	Username *string
	// Password sets a password, or clears it with "".
	Password *string
	// Email sets the account's email, or clears it with "" (NormalizeEmail's
	// rule: ErrInvalidEmail).
	Email *string
	// Role is RoleAdmin or anything else (RoleUser).
	Role     *string
	Disabled *bool
	// CanAddMembers is the admin's per-person switch: may they add members?
	CanAddMembers *bool
	// Household changes who manages the person: an owner makes them that
	// owner's member ("Assign to someone"), no owner makes them independent.
	Household *HouseholdChange
	// KeepToken is the id of the token making the request: a password change
	// that ends the person's sessions (UpdateUser) keeps it, so changing your
	// own password never signs you out of the device you changed it on. 0 keeps
	// none.
	KeepToken int64
}

// HouseholdChange is UserChanges.Household. Owner > 0 makes the person Owner's
// Kind member with Access (the admin's "Assign to someone"), refused for: an
// unknown owner (ErrNotFound), the same person (ErrSelfManaged), an owner who is
// a member (ErrOwnerIsMember) or a demo account (ErrOwnerIsDemo), a demo account
// as the member (ErrMemberIsDemo), an admin (ErrMemberNotAdmin), a person with
// members of their own (ErrHasMembers: no chains). The owner's cap and switch
// don't apply: the admin decides. As a kid, the person's credentials are cleared
// (clearKidCredentials); their own grants stay (the member rule is a union).
// Joining someone else's household signs them out of what another owner set up
// for them (leaveOwners: the sessions made on that owner's devices and the open
// pairing codes), and leaving one takes the open pairing codes; their own
// devices stay signed in.
// Owner 0 makes them independent (the admin's "Make independent"): the three
// member columns cleared, so they keep only their own grants; a no-op for
// someone who isn't a member.
type HouseholdChange struct {
	Owner        int64
	Kind, Access string
}

// UpdateUser applies c to account id in one transaction, checking every change
// against the account before any write, so a refused change changes nothing.
// The changes apply in this order, each checked against the account as the ones
// before it leave it: the password (an admin's can't be cleared unless a single
// sign-on identity is linked: ErrAdminNeedsPassword; a kid's, or one beside
// assigning the person as a kid, is ErrKidNoPassword, since a kid holds none,
// while clearing one is fine), the household (HouseholdChange's refusals), the
// role (not the last enabled admin's demotion: ErrLastAdmin; to admin only with
// a password or a linked identity, ErrAdminNeedsPassword, and never a member,
// ErrMemberNotAdmin), the disabled state (not the last enabled admin:
// ErrLastAdmin), the admin's can_add_members switch and the email
// (ErrInvalidEmail). An
// unknown account is ErrNotFound. A rename to "" is ErrUsernameRequired, to
// another account's name ErrUsernameTaken. The write is one UPDATE; a new password, a
// disabled account and a kid's assignment forget the person's browsers.
// Replacing or clearing a password the account had (a change or a reset, not a
// first password) also ends the person's sessions, all but c.KeepToken, with the
// open pairing codes and the recovery code a session could have made
// (endSessions): whoever knew the old one is signed out wherever they used it.
// What stays, and why, is endSessions'. A new password on the first-run admin
// replaces the printed one and ends the auth code printed beside it, and so
// does clearing it (notePasswordSet).
func (s *Service) UpdateUser(ctx context.Context, id int64, c UserChanges) error {
	_, err := s.updateUser(ctx, id, c)
	return err
}

// updateUser is UpdateUser, also returning how many of the person's own
// sessions the change ended (endSessions' count; 0 when it ended none).
func (s *Service) updateUser(ctx context.Context, id int64, c UserChanges) (int64, error) {
	if c.Username != nil {
		name, err := cleanUsername(*c.Username)
		if err != nil {
			return 0, err
		}
		c.Username = &name
	}
	var emailArg any
	if c.Email != nil {
		email, err := NormalizeEmail(*c.Email)
		if err != nil {
			return 0, err
		}
		emailArg = email
	}
	hash := ""
	if c.Password != nil {
		if err := validatePassword(*c.Password); err != nil {
			return 0, err
		}
		// Hashing (argon2id) is slow: never while holding the writer.
		if *c.Password != "" {
			var err error
			if hash, err = HashPassword(*c.Password); err != nil {
				return 0, err
			}
		}
	}
	h := c.Household
	assign := h != nil && h.Owner > 0
	if assign {
		if err := checkKind(h.Kind); err != nil {
			return 0, err
		}
		if err := checkAccess(h.Access); err != nil {
			return 0, err
		}
		if h.Owner == id {
			return 0, ErrSelfManaged
		}
	}
	role := ""
	if c.Role != nil {
		role = RoleUser
		if *c.Role == RoleAdmin {
			role = RoleAdmin
		}
	}
	// Every edit that can end a credential or take access away commits durably;
	// one that only gives (re-enabling, the may-add-members switch) is an
	// ordinary commit (server#260). It names what may skip the fsync, so a field
	// added to UserChanges later commits durably until it is listed here.
	withTx := s.db.WithDurableTx
	gives := UserChanges{CanAddMembers: c.CanAddMembers, Disabled: c.Disabled, KeepToken: c.KeepToken}
	if c == gives && (c.Disabled == nil || !*c.Disabled) {
		withTx = s.db.WithTx
	}
	var ended int64
	err := withTx(ctx, "UpdateUser", func(tx *sql.Tx) error {
		// A retried transaction counts again from nothing.
		ended = 0
		u, err := getUser(ctx, tx, id)
		if err != nil {
			return err
		}
		// A kid holds no password (decision 1): not one set on a kid, nor one
		// beside assigning the person as a kid; clearing is fine, and so is one
		// beside a change that leaves them no kid.
		kid := u.IsKid()
		if h != nil {
			kid = assign && h.Kind == MemberKid
		}
		if hash != "" && kid {
			return ErrKidNoPassword
		}
		// Check every change against the account as the changes before it
		// leave it, then write.
		hasPassword, member, curRole := u.HasPassword, u.IsMember(), u.Role
		// An admin needs a way into the console: a password, or a linked
		// single sign-on identity (decision 5). Read only when it decides.
		wayIn := func() error {
			if ok, err := s.hasSignInIdentity(ctx, tx, id); err != nil || ok {
				return err
			}
			return ErrAdminNeedsPassword
		}
		if c.Password != nil {
			if hash == "" && curRole == RoleAdmin {
				if err := wayIn(); err != nil {
					return err
				}
			}
			hasPassword = hash != ""
		}
		if h != nil {
			member = assign
		}
		if assign {
			if err := checkAssign(ctx, tx, u, h.Owner); err != nil {
				return err
			}
			if kid {
				hasPassword = false
			}
		}
		if c.Role != nil {
			if curRole == RoleAdmin && role != RoleAdmin {
				if err := lastAdminGuard(ctx, tx, id); err != nil {
					return err
				}
			}
			if role == RoleAdmin && member {
				return ErrMemberNotAdmin // decision 3: "Make independent" comes first
			}
			// Only a promotion needs the way in checked: an admin's role sent
			// again (the console's save re-sends it) changes nothing, even for a
			// password-less admin whose single sign-on is off now (a password
			// cleared beside it was checked above).
			if role == RoleAdmin && curRole != RoleAdmin && !hasPassword {
				if err := wayIn(); err != nil {
					return err
				}
			}
			curRole = role
		}
		if c.Disabled != nil && *c.Disabled && curRole == RoleAdmin {
			if err := lastAdminGuard(ctx, tx, id); err != nil {
				return err
			}
		}

		// One UPDATE: a column whose change is absent keeps its value. The
		// household is 0 (no change), 1 (assign) or 2 (make independent, which
		// alone changes nothing for someone who isn't a member, so it bumps
		// updated_at only for a member: SQLite reads the row before the SET).
		household := 0
		if assign {
			household = 1
		} else if h != nil {
			household = 2
		}
		other := c.Username != nil || c.Password != nil || assign || c.Role != nil || c.Disabled != nil || c.CanAddMembers != nil ||
			c.Email != nil
		if !other && household == 0 {
			return nil
		}
		var roleArg any
		if c.Role != nil {
			roleArg = role
		}
		var owner, kind, access any
		if assign {
			owner, kind, access = h.Owner, h.Kind, h.Access
		}
		if _, err := tx.ExecContext(ctx, `UPDATE users SET
		        password_hash   = CASE WHEN ?1 THEN ?2 ELSE password_hash END,
		        managed_by      = CASE ?3 WHEN 1 THEN ?4 WHEN 2 THEN NULL ELSE managed_by END,
		        member_kind     = CASE ?3 WHEN 1 THEN ?5 WHEN 2 THEN NULL ELSE member_kind END,
		        member_access   = CASE ?3 WHEN 1 THEN ?6 WHEN 2 THEN NULL ELSE member_access END,
		        role            = COALESCE(?7, role),
		        disabled        = COALESCE(?8, disabled),
		        can_add_members = COALESCE(?9, can_add_members),
		        username        = COALESCE(?13, username),
		        email           = COALESCE(?14, email),
		        updated_at      = CASE WHEN ?10 OR (?3 = 2 AND managed_by IS NOT NULL) THEN ?11 ELSE updated_at END
		  WHERE id = ?12`,
			c.Password != nil, hash, household, owner, kind, access, roleArg, c.Disabled, c.CanAddMembers,
			other, s.ts(), id, c.Username, emailArg); err != nil {
			if c.Username != nil && store.IsUniqueViolation(err) {
				return ErrUsernameTaken
			}
			return err
		}
		if c.Password != nil || c.Disabled != nil && *c.Disabled {
			if err := forgetBrowsers(ctx, tx, id); err != nil {
				return err
			}
		}
		if c.Password != nil && u.HasPassword {
			if ended, err = endSessions(ctx, tx, id, c.KeepToken); err != nil {
				return err
			}
		}
		if c.Password != nil {
			if err := notePasswordSet(ctx, tx, id, hash != "" && curRole == RoleAdmin, s.ts()); err != nil {
				return err
			}
		}
		// A move to another household, or out of one (leaveOwners).
		switch {
		case assign && (u.ManagedBy == nil || u.ManagedBy.ID != h.Owner):
			if err := leaveOwners(ctx, tx, id, h.Owner); err != nil {
				return err
			}
		case h != nil && !assign && u.IsMember():
			if err := leaveOwners(ctx, tx, id, 0); err != nil {
				return err
			}
		}
		if assign && kid {
			return clearKidCredentials(ctx, tx, id, s.ts())
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return ended, nil
}

// lastAdminGuard is ErrLastAdmin when no enabled admin but id exists (so
// demoting, disabling or deleting id would leave none to sign in to the
// console).
func lastAdminGuard(ctx context.Context, q rowQuerier, id int64) error {
	var others int
	if err := q.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM users WHERE role = ? AND disabled = 0 AND id != ?`, RoleAdmin, id).Scan(&others); err != nil {
		return err
	}
	if others == 0 {
		return ErrLastAdmin
	}
	return nil
}

// forgetBrowsers forgets every browser the person signed in from (IssueSession),
// so the next password sign-in from any of them is announced as a new device. A
// new password or a disabled account is what follows a stolen one: whoever had it
// must not come back unannounced from the browser they used.
func forgetBrowsers(ctx context.Context, ex sqlExecer, userID int64) error {
	_, err := ex.ExecContext(ctx,
		`UPDATE tokens SET sign_in_key = '' WHERE user_id = ? AND sign_in_key <> ''`, userID)
	return err
}

// endSessions signs the person out of every session but keep (a token id, 0
// for none) inside tx, returning how many sessions it ended. With them go the
// ways back in that a session can make without the password and the person can
// neither see nor revoke: their open pairing codes (unlinked pairing tokens,
// POST /auth/pair: one use, but one that would make a session after the end, as
// leaveOwners ends them), a single sign-on not yet finished (KindOIDC) and their
// recovery code (its linked pairing tokens cascade). Their household members go the same way where the person put them
// (server#285): a member's session made on any of the person's devices but keep
// (created_on_token_id, the record the device revoke's alsoMembers reads), with
// the API keys, e-reader tokens and the calendar feed link the member made from such a session
// (which record the same device, madeOn; server#361: the person's sign-in there
// is what let them be made), and every member's open pairing code (a pairing
// code records no device, so one a grown-up member minted on their own device
// goes too). A member's own device, paired before, stays signed in, with what
// was made on it. The person's own API keys and e-reader tokens stay (listed
// and revoked on their own), and so do their calendar feed token (theirs to
// end; the admin ends all three with EndKeys) and Bridge tokens (the Bridge's). A cast token needs no write: it is refused once its
// parent is revoked (cast.go). The write moves the content generation, so the
// token cache reads an ended token again and refuses it on the very next request.
// It returns how many of the person's own sessions it ended.
func endSessions(ctx context.Context, tx *sql.Tx, userID, keep int64) (int64, error) {
	res, err := tx.ExecContext(ctx,
		`UPDATE tokens SET revoked = 1
		  WHERE user_id = ? AND kind = ? AND revoked = 0 AND id != ?`, userID, KindSession, keep)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE tokens SET revoked = 1 WHERE user_id = ? AND kind IN `+singleUseKindsSQL+` AND auth_code_id IS NULL AND revoked = 0`,
		userID); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM auth_codes WHERE user_id = ? AND kind = ?`, userID, CodeRecovery); err != nil {
		return 0, err
	}
	const (
		members   = `user_id IN (SELECT id FROM users WHERE managed_by = ?1)`
		onDevices = `created_on_token_id IN (SELECT id FROM tokens WHERE user_id = ?1 AND id != ?2)`
	)
	if _, err := tx.ExecContext(ctx,
		`UPDATE tokens SET revoked = 1
		  WHERE revoked = 0 AND `+members+`
		    AND ((kind IN `+madeOnKindsSQL+` AND `+onDevices+`) OR (kind = '`+KindPairing+`' AND auth_code_id IS NULL))`,
		userID, keep); err != nil {
		return 0, err
	}
	// A feed row is deleted, never revoked (feed.go).
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM tokens WHERE kind = '`+KindFeed+`' AND `+members+` AND `+onDevices, userID, keep); err != nil {
		return 0, err
	}
	return n, nil
}

// SignOutEverywhere is the admin's "Sign out everywhere" for account id: it ends
// every session of theirs but keep (the admin's own, when it is their own
// account) and forgets the browsers they signed in from, so a password sign-in
// from one is announced as a new device. It returns how many sessions it ended
// (ErrNotFound for an unknown account). What it keeps is endSessions'.
func (s *Service) SignOutEverywhere(ctx context.Context, id, keep int64) (int64, error) {
	var n int64
	err := s.db.WithDurableTx(ctx, "SignOutEverywhere", func(tx *sql.Tx) error {
		if _, err := getUser(ctx, tx, id); err != nil {
			return err
		}
		var err error
		if n, err = endSessions(ctx, tx, id, keep); err != nil {
			return err
		}
		return forgetBrowsers(ctx, tx, id)
	})
	return n, err
}

// EndedKeys is what EndKeys ended: how many of the person's API keys and
// e-reader tokens, and whether they had a calendar feed link.
type EndedKeys struct {
	APIKeys      int64 `json:"api_keys"`
	ReaderTokens int64 `json:"reader_tokens"`
	CalendarLink bool  `json:"calendar_link"`
}

// EndKeys is the admin's End keys (its button names what there is) for account id (server#285; the
// e-reader tokens since v2.8.0, server#234): it revokes every live API key and
// reader token of theirs (a reader token's kosync_places go with it: 0103's
// trigger) and deletes their calendar feed token (a feed row is deleted, never
// revoked: feed.go), in one durable transaction, so none works on the very
// next request (the write moves the content generation, as endSessions' does).
// Their sessions, pairing codes, household members' credentials and Bridge
// tokens stay: signing out is SignOutEverywhere's. ErrNotFound for an unknown
// account.
func (s *Service) EndKeys(ctx context.Context, id int64) (EndedKeys, error) {
	var out EndedKeys
	err := s.db.WithDurableTx(ctx, "EndKeys", func(tx *sql.Tx) error {
		if _, err := getUser(ctx, tx, id); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx,
			`UPDATE tokens SET revoked = 1 WHERE user_id = ? AND kind IN `+ownerKeyKindsSQL+` AND revoked = 0
			  RETURNING kind`, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var kind string
			if err := rows.Scan(&kind); err != nil {
				return err
			}
			if kind == KindReader {
				out.ReaderTokens++
			} else {
				out.APIKeys++
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, deleteFeedTokensSQL, id)
		if err != nil {
			return err
		}
		feeds, err := res.RowsAffected()
		out.CalendarLink = feeds > 0
		return err
	})
	if err != nil {
		return EndedKeys{}, err
	}
	return out, nil
}

// CheckPassword verifies a plaintext password against a user's stored hash,
// returning nil on match and ErrInvalidCreds otherwise (including for a
// password-less account). Used to challenge a self-service password change.
func (s *Service) CheckPassword(ctx context.Context, id int64, password string) error {
	var hash string
	err := s.db.QueryRowContext(ctx, `SELECT password_hash FROM users WHERE id = ?`, id).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if hash == "" {
		return ErrInvalidCreds
	}
	ok, err := VerifyPassword(password, hash)
	if err != nil || !ok {
		return ErrInvalidCreds
	}
	return nil
}

// AuthCodeUser returns the account an auth code belongs to (ErrNotFound when the
// code is gone), for the audit log's "whose invite".
func (s *Service) AuthCodeUser(ctx context.Context, id int64) (*User, error) {
	var userID int64
	err := s.db.QueryRowContext(ctx, `SELECT user_id FROM auth_codes WHERE id = ?`, id).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.GetUser(ctx, userID)
}
