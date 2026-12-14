package store

import (
	"slices"
	"testing"
)

// TestMigration0101NarrationEbooks: an existing library reads the option off
// and its books no narration EPUB; bridge_transcripts takes rows for a library
// and goes with it.
func TestMigration0101NarrationEbooks(t *testing.T) {
	t.Parallel()
	dsn, exec, closeRaw := openBefore(t, "0101")
	exec(`INSERT INTO libraries(id, name, root, created_at) VALUES(1,'Books','/books','t'), (2,'Other','/other','t')`)
	exec(`INSERT INTO books(library_id, rel_path, title, format, indexed_at, ebook_path) VALUES
 (1,'a','a','m4b','t','a/A.epub'), (1,'b','b','mp3','t','')`)
	closeRaw()
	db, err := Open(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := lines(t, db, `SELECT name || ':' || readalong_from_narration FROM libraries ORDER BY id`); !slices.Equal(got, []string{"Books:0", "Other:0"}) {
		t.Fatalf("option %v", got)
	}
	got := lines(t, db, `SELECT rel_path || ':' || ebook_path || ':' || narration_ebook_path || ':' || narration_ebook_size || ':' || narration_ebook_sig
	  FROM books ORDER BY rel_path`)
	if !slices.Equal(got, []string{"a:a/A.epub::0:", "b:::0:"}) {
		t.Fatalf("books %v", got)
	}
	if _, err := db.writer.ExecContext(t.Context(), `INSERT INTO bridge_transcripts(library_id, rel_path, until) VALUES
	  (1,'b','2027-01-01T00:00:00Z'), (2,'x','2027-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.writer.ExecContext(t.Context(), `DELETE FROM libraries WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if got := lines(t, db, `SELECT library_id || ':' || rel_path FROM bridge_transcripts`); !slices.Equal(got, []string{"2:x"}) {
		t.Fatalf("transcripts after the library went: %v", got)
	}
}
