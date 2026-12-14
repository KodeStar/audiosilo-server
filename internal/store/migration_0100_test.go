package store

import (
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
	row := `SELECT code_id || ':' || device_hash || ':' || session_id || ':' || coalesce(retry_until, '-') FROM invite_exchanges ORDER BY code_id, device_hash`
	if got := lines(t, db, row); !slices.Equal(got, []string{"1:dev:12:later", "1:other:13:-", "2:dev:14:-"}) {
		t.Fatalf("records %v", got)
	}
	if _, err := db.ExecContext(t.Context(), `DELETE FROM auth_codes WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	if got := lines(t, db, row); !slices.Equal(got, []string{"1:dev:12:later", "1:other:13:-"}) {
		t.Fatalf("records after the code's delete %v", got)
	}
}
