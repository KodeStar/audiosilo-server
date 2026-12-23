package store

import (
	"slices"
	"testing"
)

// TestMigration0108PersonDescriptions: a stored person keeps their portraits,
// has no description yet and is due to be read again at once.
func TestMigration0108PersonDescriptions(t *testing.T) {
	t.Parallel()
	dsn, exec, closeRaw := openBefore(t, "0108")
	exec(`INSERT INTO meta_person_portraits(person_id, flat, painted, fetched_at)
	  VALUES('andy-weir', 'f', 'p', 1766000000000), ('ray-porter', '', '', 1766000000001)`)
	closeRaw()
	db, err := Open(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	got := lines(t, db, `SELECT person_id || ':' || flat || ':' || painted || ':' || engraved || ':[' || description || ']:' || fetched_at
	  FROM meta_person_portraits ORDER BY person_id`)
	if want := []string{"andy-weir:f:p::[]:0", "ray-porter::::[]:0"}; !slices.Equal(got, want) {
		t.Fatalf("people after the migration = %v, want %v", got, want)
	}
}
