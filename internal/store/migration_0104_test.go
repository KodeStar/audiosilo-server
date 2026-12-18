package store

import (
	"slices"
	"testing"
)

// TestMigration0104UpcomingHeld: upcoming_held comes up on a database the
// upcoming job already filled, empty (the next run fills it) with the other
// upcoming rows kept, takes one row per book, series and work, looks up by work,
// and goes with its library.
func TestMigration0104UpcomingHeld(t *testing.T) {
	t.Parallel()
	dsn, exec, closeRaw := openBefore(t, "0104")
	exec(`INSERT INTO libraries(id, name, root, created_at) VALUES(1,'Books','/books','t'), (2,'Other','/other','t')`)
	exec(`INSERT INTO upcoming_series(library_id, series_key, series_id, resolved_at) VALUES(1,'wimpy','s1','t')`)
	exec(`INSERT INTO upcoming_items(library_id, series_key, work_id, series_id, kind, first_seen_at)
	  VALUES(1,'wimpy','w8','s1','missing','t')`)
	closeRaw()
	db, err := Open(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := lines(t, db, `SELECT library_id || ':' || work_id FROM upcoming_items`); !slices.Equal(got, []string{"1:w8"}) {
		t.Fatalf("items kept %v", got)
	}
	exec2 := func(q string) {
		t.Helper()
		if _, err := db.writer.ExecContext(t.Context(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	rows := func() []string {
		return lines(t, db, `SELECT library_id || ':' || series_key || ':' || path || ':' || work_id
		  FROM upcoming_held ORDER BY library_id, path, work_id`)
	}
	if got := rows(); len(got) != 0 {
		t.Fatalf("held before a run %v", got)
	}
	exec2(`INSERT INTO upcoming_held(library_id, series_key, path, work_id) VALUES
	  (1,'wimpy','a/hard luck','w8'), (1,'wimpy','a/hard luck','w8b'), (2,'wimpy','b/eight','w8')`)
	if _, err := db.writer.ExecContext(t.Context(),
		`INSERT INTO upcoming_held(library_id, series_key, path, work_id) VALUES (1,'wimpy','a/hard luck','w8')`); err == nil {
		t.Fatal("a second row for the same book, series and work was taken")
	}
	if got := lines(t, db, `SELECT name FROM sqlite_master WHERE type = 'index' AND name = 'idx_upcoming_held_work'`); len(got) != 1 {
		t.Fatalf("index %v", got)
	}
	exec2(`DELETE FROM libraries WHERE id = 1`)
	if got := rows(); !slices.Equal(got, []string{"2:wimpy:b/eight:w8"}) {
		t.Fatalf("after library 1 went %v", got)
	}
}
