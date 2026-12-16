package auth

import (
	"context"
	"crypto/md5" //nolint:gosec // KOReader's wire credential is md5hex(secret); it is hashed again (SHA-256) before it is stored
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
)

// KindReader is a user-minted e-reader token for KOReader sync and the OPDS
// catalog: valid only on /kosync/* and /opds*, stored as
// sha256(md5hex(secret)) because KOReader's sync sends md5hex(secret) as its
// credential (the OPDS route takes the secret itself as the HTTP Basic
// password and hashes it the same way, so one token serves both).
//
// The token is narrow by construction (v2.8.0 B1, server#234; B2, server#233):
//
//   - its routes only: only the kosync routes (api.requireReaderAuth) and the
//     OPDS routes (api.requireOPDSAuth) list KindReader, and they list no
//     other kind, so a session, API key, cast, feed or Bridge token is a 401
//     there and a reader token a 401 everywhere else;
//   - the wire credential is md5hex(secret), replayable, so the row stores its
//     SHA-256 (hashSecret of the md5), never the md5 itself;
//   - an API key's lifecycle: up to MaxReaderTokens live per person, labelled,
//     touched (last_seen, for the person's list), never a device (the device
//     lists and their revokes leave it out), revoked by its owner or, for a
//     household member's, their household owner (MemberReaderTokens,
//     RevokeMemberReaderToken, server#702), the admin's
//     End API keys (EndKeys), and, made on another person's device (madeOn),
//     with the sign-ins made there (endSessions, leaveOwners, the device
//     revoke's alsoMembers). A kid may hold one (owner answer Q1): the switch to
//     a kid keeps it (clearKidCredentials), and it reaches only the kid's books;
//     a disabled account's is refused by lookupToken like every token;
//   - its kosync_places rows (the sync cache, migration 0103) go with it: a
//     trigger deletes them when the token is revoked, the FK cascade when the
//     row is deleted.
const KindReader = "reader"

// MaxReaderTokens is how many live reader tokens one person may hold.
const MaxReaderTokens = 10

// maxReaderUserBytes caps the x-auth-user KOReader sends, which is required
// and otherwise ignored: the token alone names the account, so a username
// typed differently never locks anyone out (owner answer Q2).
const maxReaderUserBytes = 200

// ErrReaderLimit is IssueReaderToken refusing a person's (MaxReaderTokens+1)th
// live reader token.
var ErrReaderLimit = errors.New("too many e-reader tokens")

// readerAlphabet is lowercase Crockford base32 (no i, l, o, u): the secret is
// typed twice on an e-ink keyboard, and KOReader hashes exactly what was typed,
// so the server can normalise nothing.
const readerAlphabet = "0123456789abcdefghjkmnpqrstvwxyz"

// readerSecretLen is the secret's length: 20 characters of 5 bits, 100 bits.
const readerSecretLen = 20

// generateReaderToken returns a new reader secret and its storage hash
// (readerKeyHash of its wire key).
func generateReaderToken() (secret, hash string, err error) {
	buf := make([]byte, readerSecretLen)
	if _, err = rand.Read(buf); err != nil {
		return "", "", err
	}
	out := make([]byte, readerSecretLen)
	for i, b := range buf {
		out[i] = readerAlphabet[b&31] // 256 is a multiple of 32: uniform
	}
	secret = string(out)
	return secret, hashSecret(ReaderKey(secret)), nil
}

// ReaderKey is the credential KOReader sends for secret (x-auth-key, and the
// OPDS Basic password once hashed): md5hex(secret), lower-case.
func ReaderKey(secret string) string {
	sum := md5.Sum([]byte(secret)) //nolint:gosec // KOReader's credential format, not a stored hash
	return hex.EncodeToString(sum[:])
}

// ValidReaderSecret reports whether secret has the form a minted one has:
// readerSecretLen characters of readerAlphabet. The OPDS catalog checks its
// Basic password so before hashing it (ReaderKey, always 32 hex), so a
// password no token can have is refused before any lookup, as a key not of
// validReaderKey's form is.
func ValidReaderSecret(secret string) bool {
	if len(secret) != readerSecretLen {
		return false
	}
	for i := range len(secret) {
		if strings.IndexByte(readerAlphabet, secret[i]) < 0 {
			return false
		}
	}
	return true
}

// validReaderKey reports whether key has the form ReaderKey gives: 32
// lower-case hex characters. Anything else is refused before any lookup.
func validReaderKey(key string) bool {
	if len(key) != 32 {
		return false
	}
	for i := range len(key) {
		c := key[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ReaderToken describes a live reader token for display (never its secret or
// hash). LastSeen is nil until it has authenticated a request.
type ReaderToken struct {
	ID        int64   `json:"id"`
	Name      string  `json:"name"`
	CreatedAt string  `json:"created_at"`
	LastSeen  *string `json:"last_seen"`
}

// readerTokenOf is an owner-held key's row (keyMetaColumns: the name is
// device_name, an API key's label) as a ReaderToken.
func readerTokenOf(t APIToken) ReaderToken {
	return ReaderToken{ID: t.ID, Name: t.Label, CreatedAt: t.CreatedAt, LastSeen: t.LastSeen}
}

func scanReaderToken(row interface{ Scan(...any) error }) (ReaderToken, error) {
	t, err := scanAPIToken(row)
	return readerTokenOf(t), err
}

// IssueReaderToken mints a reader token named name for userID from session
// (the token the request authenticated with) and returns the secret (shown
// once) with the row's metadata. Inside one durable transaction it reads the
// session (madeOn: ErrInvalidToken once it is signed out, another person's or
// its account disabled; the device it was made on is recorded, so a member's
// token made on their owner's device ends with the sign-in made there) and
// refuses a person's (MaxReaderTokens+1)th live token (ErrReaderLimit). A kid
// may mint one (owner answer Q1); a demo account is refused by the route.
func (s *Service) IssueReaderToken(ctx context.Context, userID, session int64, name string) (string, ReaderToken, error) {
	secret, hash, err := generateReaderToken()
	if err != nil {
		return "", ReaderToken{}, err
	}
	var meta ReaderToken
	err = s.db.WithDurableTx(ctx, "IssueReaderToken", func(tx *sql.Tx) error {
		on, err := madeOn(ctx, tx, userID, session)
		if err != nil {
			return err
		}
		live, err := countReaderTokens(ctx, tx, userID)
		if err != nil {
			return err
		}
		if live >= MaxReaderTokens {
			return ErrReaderLimit
		}
		res, err := s.insertTokenOn(ctx, tx, userID, hash, KindReader, name, nil, nil, "", on, s.ts())
		if err != nil {
			return err
		}
		id, _ := res.LastInsertId()
		meta, err = scanReaderToken(tx.QueryRowContext(ctx, `SELECT `+keyMetaColumns+` FROM tokens WHERE id = ?`, id))
		return err
	})
	if err != nil {
		return "", ReaderToken{}, err
	}
	return secret, meta, nil
}

// ListReaderTokens returns userID's live reader tokens, newest first, as
// metadata only.
func (s *Service) ListReaderTokens(ctx context.Context, userID int64) ([]ReaderToken, error) {
	return listReaderTokens(ctx, s.db, userID)
}

// listReaderTokens is ListReaderTokens over q (the store or a transaction).
func listReaderTokens(ctx context.Context, q querier, userID int64) ([]ReaderToken, error) {
	keys, err := listKeys(ctx, q, userID, KindReader)
	if err != nil {
		return nil, err
	}
	out := make([]ReaderToken, len(keys))
	for i, k := range keys {
		out[i] = readerTokenOf(k)
	}
	return out, nil
}

// CountReaderTokens is how many live reader tokens userID holds.
func (s *Service) CountReaderTokens(ctx context.Context, userID int64) (int, error) {
	return countReaderTokens(ctx, s.db, userID)
}

func countReaderTokens(ctx context.Context, q rowQuerier, userID int64) (int, error) {
	var n int
	err := q.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM tokens WHERE user_id = ? AND kind = '`+KindReader+`' AND revoked = 0`, userID).Scan(&n)
	return n, err
}

// RevokeReaderToken revokes userID's live reader token id (its kosync_places
// rows go with it: migration 0103's trigger). Any other id (another person's,
// another kind, one already revoked) is ErrNotFound and untouched.
func (s *Service) RevokeReaderToken(ctx context.Context, userID, id int64) error {
	return s.revokeKey(ctx, "RevokeReaderToken", userID, id, KindReader)
}

// ResolveReaderKey authenticates a kosync or OPDS request: username is
// KOReader's x-auth-user or the Basic username (required, at most 200 bytes,
// otherwise not checked) and key its x-auth-key or ReaderKey of the Basic
// password, which must be 32 lower-case hex characters (else ErrInvalidToken
// before any lookup). The key is looked up as a reader token only
// (hashSecret(key), the stored sha256(md5hex(secret))), with every token's
// checks (revoked, a disabled account) and the touch (last_seen, the address).
func (s *Service) ResolveReaderKey(ctx context.Context, username, key string, p Presence) (*User, Credential, error) {
	if username == "" || len(username) > maxReaderUserBytes || !validReaderKey(key) {
		return nil, Credential{}, ErrInvalidToken
	}
	return s.resolve(ctx, key, p, nil, []string{KindReader})
}
