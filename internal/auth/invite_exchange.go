package auth

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// inviteReplayWindow is how long after an invite exchange its device may
// replay it once to recover a lost answer (replayInvite).
const inviteReplayWindow = time.Minute

// PairingSession is a successful exchange. CodeKind is the kind of code the
// token came from (CodeInvite, CodeRecovery; "" for an unlinked token or a
// replay). Replayed answers the original sign-in again, so it never needs a
// second sign-in notification.
type PairingSession struct {
	User     *User
	Token    string
	CodeKind string
	Replayed bool
}

// ConsumePairing spends an unlinked token once, or claims one use on a linked
// token's parent code. Only invite-derived exchanges with a random device key
// can recover a lost answer (see replayInvite): keyed on the invite and the
// device, so a device that redeems the code again (a reload: a new pairing
// token) gets its own session back rather than a second use (server#621). A
// linked token is never revoked here (its code's cap and expiry govern it), and
// a token signed out, or of an account disabled, since its read is refused
// before any use is claimed (spendToken).
func (s *Service) ConsumePairing(ctx context.Context, secret, deviceName, deviceID string) (PairingSession, error) {
	hash := hashSecret(secret)
	u, row, err := s.lookupToken(ctx, hash, KindPairing)
	if err != nil {
		return PairingSession{}, err
	}
	var result PairingSession
	result.User, result.Token, err = s.exchangeSession(ctx, "ConsumePairing", u.ID, nil, func(tx *sql.Tx, now string) (string, error) {
		if err := spendToken(ctx, tx, hash, KindPairing, now, !row.codeID.Valid); err != nil {
			return "", err
		}
		if !row.codeID.Valid {
			return s.issueToken(ctx, tx, u.ID, KindSession, deviceName, 0)
		}
		deviceHash := ""
		if signInKeyPattern.MatchString(deviceID) {
			deviceHash = hashSecret(deviceID)
			token, err := replayInvite(ctx, tx, u.ID, row.codeID.Int64, deviceHash, now)
			if err != nil {
				return "", err
			}
			if token != "" {
				result.Replayed = true
				return token, nil
			}
		}
		// Both stamps are RFC3339 UTC, so their lexical order is chronological.
		err := tx.QueryRowContext(ctx,
			`UPDATE auth_codes SET uses = uses + 1, redeemed_at = COALESCE(redeemed_at, ?1)
			   WHERE id = ?2 AND (max_uses = 0 OR uses < max_uses)
			     AND (expires_at IS NULL OR expires_at > ?1)
			 RETURNING kind`, now, row.codeID.Int64).Scan(&result.CodeKind)
		if errors.Is(err, sql.ErrNoRows) {
			return "", s.claimRefused(ctx, tx, row.codeID.Int64)
		}
		if err != nil {
			return "", err
		}
		token, sessionID, err := s.issueTokenID(ctx, tx, u.ID, KindSession, deviceName, 0)
		if err != nil || result.CodeKind != CodeInvite || deviceHash == "" {
			return token, err
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO invite_exchanges(code_id, device_hash, session_id, retry_until, pairing_id) VALUES(?1, ?2, ?3, ?4, ?5)
			 ON CONFLICT(code_id, device_hash) DO UPDATE SET session_id = ?3, retry_until = ?4, pairing_id = ?5`,
			row.codeID.Int64, deviceHash, sessionID, s.expiresAt(inviteReplayWindow), row.id)
		return token, err
	})
	if err != nil {
		return PairingSession{}, err
	}
	return result, nil
}

// inviteSessionLiveSQL keeps an invite exchange's session s that still lives
// at ?1 (now, RFC3339 UTC, so it compares as text): not revoked, not expired.
const inviteSessionLiveSQL = `s.revoked = 0 AND (s.expires_at IS NULL OR s.expires_at > ?1)`

// inviteReplayableSQL keeps an invite exchange e whose session s replayInvite
// may still rotate at ?1: live, never presented, inside its retry deadline.
// ResolveAuthCode's replayOpen asks the same of a used-up invite.
const inviteReplayableSQL = inviteSessionLiveSQL + ` AND s.last_seen IS NULL
	AND e.retry_until IS NOT NULL AND ?1 BETWEEN s.created_at AND e.retry_until`

// replayInvite rotates the bearer on the session this device's earlier exchange
// of the same invite made, whichever pairing token it came through. The caller
// has rechecked the pairing credential in this transaction. An empty answer
// with no error means a use is to be claimed: this device has never exchanged
// this invite, or the session it got has ended (signed out, revoked, expired),
// so it pairs again as any device would and its record is replaced. While that
// session lives, the device has its one session from the invite:
// ErrInviteUsedByDevice, unless the replay below applies.
//
// Only a bearer never presented is rotated (last_seen NULL: an authenticated
// request's touch sets it, and resolve authorizes a never-presented session's
// request only once that touch wrote the row under the bearer it checked): a
// lost answer was never used, and a session already in use is neither taken
// from its device nor left with credentials minted through the old bearer (an
// API key, a cast or pairing token). The rotation is a compare-and-set on that
// mark, so the touch and the rotation are exclusive. Peek (GET /server) writes
// nothing, so a bearer only peeked is still never presented, and two exchanges
// of one device in flight at once end the earlier answer's bearer: the later
// answer is the device's session, by design.
func replayInvite(ctx context.Context, tx *sql.Tx, userID, codeID int64, deviceHash, now string) (string, error) {
	var sessionID int64
	var canReplay, live bool
	err := tx.QueryRowContext(ctx,
		`SELECT s.id, `+inviteReplayableSQL+` AND (c.expires_at IS NULL OR c.expires_at > ?1), `+inviteSessionLiveSQL+`
		   FROM invite_exchanges e JOIN tokens s ON s.id = e.session_id JOIN auth_codes c ON c.id = e.code_id
		  WHERE e.code_id = ?2 AND e.device_hash = ?3 AND s.user_id = ?4 AND s.kind = ?5`,
		now, codeID, deviceHash, userID, KindSession).Scan(&sessionID, &canReplay, &live)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !canReplay {
		if live {
			return "", ErrInviteUsedByDevice
		}
		return "", nil
	}
	secret, hash, err := generateToken()
	if err != nil {
		return "", err
	}
	res, err := tx.ExecContext(ctx, `UPDATE tokens SET token_hash = ? WHERE id = ? AND revoked = 0 AND last_seen IS NULL`, hash, sessionID)
	if err != nil {
		return "", err
	}
	if n, err := res.RowsAffected(); err != nil {
		return "", err
	} else if n != 1 {
		return "", ErrInviteUsedByDevice
	}
	_, err = tx.ExecContext(ctx, `UPDATE invite_exchanges SET retry_until = NULL WHERE session_id = ?`, sessionID)
	return secret, err
}
