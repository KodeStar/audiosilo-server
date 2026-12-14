package store

import (
	"path/filepath"
	"slices"
	"testing"
)

// 0100 keys invite exchanges on the invite code: a device's two records (two
// pairing tokens of one code, the server#621 bug) keep the newest session, a
// record through a revoked pairing token (a rotation not yet swept) is not
// carried over, and deleting the code drops its records.
func TestMigration0100InviteExchangesByCode(t *testing.T) {
	t.Parallel()
	dsn, exec, closeRaw := openBefore(t, "0100")
	exec(`INSERT INTO users(id, username, password_hash, created_at, updated_at) VALUES(1, 'ann', '', 't', 't')`)
	exec(`INSERT INTO auth_codes(id, code_hash, user_id, kind, created_at) VALUES(1, 'c1', 1, 'invite', 't'), (2, 'c2', 1, 'invite', 't')`)
	exec(`INSERT INTO tokens(id, user_id, token_hash, kind, created_at, auth_code_id) VALUES
 (1, 1, 'p1', 'pairing', 't', 1), (2, 1, 'p2', 'pairing', 't', 1), (3, 1, 'p3', 'pairing', 't', 2),
 (11, 1, 's1', 'session', 't', NULL), (12, 1, 's2', 'session', 't', NULL), (13, 1, 's3', 'session', 't', NULL),
 (14, 1, 's4', 'session', 't', NULL), (15, 1, 's5', 'session', 't', NULL), (16, 1, 's6', 'session', 't', NULL)`)
	exec(`INSERT INTO tokens(id, user_id, token_hash, kind, created_at, auth_code_id, revoked) VALUES (4, 1, 'p4', 'pairing', 't', 1, 1)`)
	exec(`INSERT INTO invite_exchanges(pairing_id, device_hash, session_id, retry_until) VALUES
 (1, 'dev', 11, NULL), (2, 'dev', 12, 'later'), (2, 'other', 13, NULL), (3, 'dev', 14, NULL),
 (4, 'dev', 15, NULL), (4, 'rotated', 16, NULL)`)
	closeRaw()
	db, err := Open(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	row := `SELECT code_id || ':' || device_hash || ':' || session_id || ':' || coalesce(retry_until, '-') || ':' || coalesce(pairing_id, '-') FROM invite_exchanges ORDER BY code_id, device_hash`
	if got := lines(t, db, row); !slices.Equal(got, []string{"1:dev:12:later:2", "1:other:13:-:2", "2:dev:14:-:3"}) {
		t.Fatalf("records %v", got)
	}
	if _, err := db.ExecContext(t.Context(), `DELETE FROM auth_codes WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	if got := lines(t, db, row); !slices.Equal(got, []string{"1:dev:12:later:2", "1:other:13:-:2"}) {
		t.Fatalf("records after the code's delete %v", got)
	}
}

// A server rolled back past 0100 (v2.7.x) still pairs through invites: its
// exchange insert names the pairing token and no code (the trigger keys the row
// on the token's code, replacing that device's earlier record), its replay and
// its prune read pairing_id, and the daily retention deleting a pairing token
// keeps the record with its pairing_id cleared. The statements are v2.7.1's.
func TestMigration0100RolledBackServerSQL(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db, err := Open(ctx, filepath.Join(t.TempDir(), "rollback.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO users(id, username, password_hash, created_at, updated_at) VALUES(1, 'ann', '', 't', 't')`)
	exec(`INSERT INTO auth_codes(id, code_hash, user_id, kind, created_at) VALUES(1, 'c1', 1, 'invite', 't')`)
	exec(`INSERT INTO tokens(id, user_id, token_hash, kind, created_at, auth_code_id) VALUES
 (1, 1, 'p1', 'pairing', 't', 1), (2, 1, 'p2', 'pairing', 't', 1),
 (11, 1, 's1', 'session', 't', NULL), (12, 1, 's2', 'session', 't', NULL)`)
	// v2.7.1 ConsumePairing's record of an exchange, twice for one device.
	insert := `INSERT INTO invite_exchanges(pairing_id, device_hash, session_id, retry_until) VALUES(?, ?, ?, ?)`
	exec(insert, 1, "dev", 11, "later")
	exec(insert, 2, "dev", 12, "later")
	row := `SELECT code_id || ':' || device_hash || ':' || session_id || ':' || coalesce(pairing_id, '-') FROM invite_exchanges`
	if got := lines(t, db, row); !slices.Equal(got, []string{"1:dev:12:2"}) {
		t.Fatalf("records after the old insert %v", got)
	}
	// v2.7.1 replayInvite's read and its spend of the retry.
	var session int64
	if err := db.QueryRowContext(ctx,
		`SELECT s.id FROM invite_exchanges e JOIN tokens s ON s.id = e.session_id JOIN auth_codes c ON c.id = ?3
		  WHERE e.pairing_id = ?1 AND e.device_hash = ?2 AND s.user_id = ?4 AND s.kind = ?5`,
		2, "dev", 1, 1, "session").Scan(&session); err != nil || session != 12 {
		t.Fatalf("old replay read: %d, %v", session, err)
	}
	exec(`UPDATE invite_exchanges SET retry_until = NULL WHERE session_id = ?`, 12)
	// v2.7.1 PruneSingleUseTokens's exchange clause, then a pairing token's delete.
	exec(`DELETE FROM tokens WHERE kind = 'pairing' AND id = 1 AND NOT EXISTS (
	        SELECT 1 FROM invite_exchanges e WHERE e.pairing_id = tokens.id AND e.retry_until >= ?1)`, "now")
	exec(`DELETE FROM tokens WHERE id = 2`)
	if got := lines(t, db, row); !slices.Equal(got, []string{"1:dev:12:-"}) {
		t.Fatalf("records after the pairing token's delete %v", got)
	}
}
