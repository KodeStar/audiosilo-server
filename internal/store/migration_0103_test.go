package store

import (
	"slices"
	"testing"
)

// TestMigration0103Kosync: kosync_places takes rows on a populated database;
// revoking a reader token deletes its rows (the trigger) and revoking any other
// kind deletes nothing; deleting a token or a library cascades.
func TestMigration0103Kosync(t *testing.T) {
	t.Parallel()
	dsn, exec, closeRaw := openBefore(t, "0103")
	exec(`INSERT INTO users(id, username, password_hash, created_at, updated_at) VALUES(1,'ann','','t','t')`)
	exec(`INSERT INTO libraries(id, name, root, created_at) VALUES(1,'Books','/books','t'), (2,'Other','/other','t')`)
	exec(`INSERT INTO tokens(id, user_id, token_hash, kind, created_at) VALUES
	  (1,1,'h1','session','t'), (2,1,'h2','reader','t'), (3,1,'h3','reader','t'), (4,1,'h4','api','t')`)
	closeRaw()
	db, err := Open(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec2 := func(q string) {
		t.Helper()
		if _, err := db.writer.ExecContext(t.Context(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// Rows for every token, the session included: the trigger keys on the kind
	// of the token revoked, not on what the rows hold.
	exec2(`INSERT INTO kosync_places(token_id, library_id, rel_path, document, device, device_id, progress, percentage, updated_at) VALUES
	  (1,1,'a','d','k','x','/body',0.5,'t'), (2,1,'a','d','k','x','/body',0.5,'t'), (2,2,'b','d','k','x','/body',0.5,'t'),
	  (3,1,'a','d','k','x','/body',0.5,'t'), (4,1,'a','d','k','x','/body',0.5,'t')`)
	rows := func() []string {
		return lines(t, db, `SELECT token_id || ':' || library_id || ':' || rel_path || ':' || wrote_version || ':' || seen_version
		  FROM kosync_places ORDER BY token_id, library_id`)
	}
	if got := rows(); !slices.Equal(got, []string{"1:1:a:0:0", "2:1:a:0:0", "2:2:b:0:0", "3:1:a:0:0", "4:1:a:0:0"}) {
		t.Fatalf("rows %v", got)
	}
	// Denied: revoking a session or an API key leaves every row.
	exec2(`UPDATE tokens SET revoked = 1 WHERE id IN (1, 4)`)
	if got := rows(); len(got) != 5 {
		t.Fatalf("a session's or API key's revoke took rows: %v", got)
	}
	// Allowed: revoking reader token 2 takes its rows, and only its.
	exec2(`UPDATE tokens SET revoked = 1 WHERE id = 2`)
	if got := rows(); !slices.Equal(got, []string{"1:1:a:0:0", "3:1:a:0:0", "4:1:a:0:0"}) {
		t.Fatalf("after the revoke %v", got)
	}
	exec2(`DELETE FROM libraries WHERE id = 1`)
	if got := rows(); len(got) != 0 {
		t.Fatalf("after the library went %v", got)
	}
	exec2(`INSERT INTO kosync_places(token_id, library_id, rel_path, document, device, device_id, progress, percentage, updated_at)
	  VALUES (3,2,'c','d','k','x','/body',0.5,'t')`)
	exec2(`DELETE FROM tokens WHERE id = 3`)
	if got := rows(); len(got) != 0 {
		t.Fatalf("after the token went %v", got)
	}
	// The live reader tokens' index exists for the cap and the list.
	if got := lines(t, db, `SELECT name FROM sqlite_master WHERE type = 'index' AND name = 'idx_tokens_reader_user'`); len(got) != 1 {
		t.Fatalf("index %v", got)
	}
}
