package store

import (
	"slices"
	"testing"
)

// TestMigration0106TokenAccepts: the columns come up empty on a database that
// already holds tokens, their app and the rest of each row kept, so every device
// signed in before it lists nothing until it says so.
func TestMigration0106TokenAccepts(t *testing.T) {
	t.Parallel()
	dsn, exec, closeRaw := openBefore(t, "0106")
	exec(`INSERT INTO users(id, username, password_hash, role, created_at, updated_at) VALUES(1,'sam','x','user','t','t')`)
	exec(`INSERT INTO tokens(id, user_id, token_hash, kind, device_name, created_at, client_app, client_version, client_platform)
	  VALUES(1,1,'h1','session','phone','t','AudioSilo','2.7.1','ios'), (2,1,'h2','api','script','t','','','')`)
	closeRaw()
	db, err := Open(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	got := lines(t, db, `SELECT id || ':' || token_hash || ':' || client_app || ':' || client_version || ':[' || client_accepts || client_accepts_build || ']'
	  FROM tokens ORDER BY id`)
	if want := []string{"1:h1:AudioSilo:2.7.1:[]", "2:h2:::[]"}; !slices.Equal(got, want) {
		t.Fatalf("tokens after the migration = %v, want %v", got, want)
	}
}
