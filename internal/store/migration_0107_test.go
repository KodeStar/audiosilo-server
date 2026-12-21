package store

import (
	"slices"
	"testing"
)

// TestMigration0107PersonPortraits: the job's three tables come up empty on a
// database that already holds books, and take its rows.
func TestMigration0107PersonPortraits(t *testing.T) {
	t.Parallel()
	dsn, exec, closeRaw := openBefore(t, "0107")
	exec(`INSERT INTO libraries(id, name, root, created_at) VALUES(1, 'Main', '/m', 't')`)
	closeRaw()
	db, err := Open(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, table := range []string{"person_links", "meta_person_portraits", "meta_work_people"} {
		if got := lines(t, db, `SELECT COUNT(*) FROM `+table); !slices.Equal(got, []string{"0"}) {
			t.Fatalf("%s after the migration = %v, want empty", table, got)
		}
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO person_links(name_key, role, person_id, books) VALUES('andyweir', 'author', 'andy-weir', 2)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO meta_person_portraits(person_id, flat, fetched_at) VALUES('andy-weir', 'u', 1)`); err != nil {
		t.Fatal(err)
	}
	got := lines(t, db, `SELECT l.name_key || ':' || p.flat || ':' || p.painted || ':' || p.engraved
	  FROM person_links l JOIN meta_person_portraits p USING (person_id)`)
	if want := []string{"andyweir:u::"}; !slices.Equal(got, want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
	// One link per name and role, and a role is an author or a narrator.
	if _, err := db.ExecContext(t.Context(), `INSERT INTO person_links(name_key, role, person_id, books) VALUES('andyweir', 'author', 'other', 1)`); err == nil {
		t.Fatal("a second author link for one name was accepted")
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO person_links(name_key, role, person_id, books) VALUES('andyweir', 'narrator', 'other', 1)`); err != nil {
		t.Fatalf("a narrator link beside the name's author link: %v", err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO person_links(name_key, role, person_id, books) VALUES('andyweir', 'editor', 'other', 1)`); err == nil {
		t.Fatal("a link in a role other than author or narrator was accepted")
	}
}
