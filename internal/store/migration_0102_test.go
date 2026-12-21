package store

import (
	"slices"
	"testing"
)

// TestMigration0102EbookHashes: a populated database gains an empty
// ebook_hashes (every ebook is due, the start-up scans hash them), which takes
// rows by the book's path, one per id, and goes with its library.
func TestMigration0102EbookHashes(t *testing.T) {
	t.Parallel()
	dsn, exec, closeRaw := openBefore(t, "0102")
	exec(`INSERT INTO libraries(id, name, root, created_at) VALUES(1,'Books','/books','t'), (2,'Other','/other','t')`)
	exec(`INSERT INTO books(library_id, rel_path, title, format, indexed_at, ebook_path, ebook_sig) VALUES
 (1,'a','a','m4b','t','a/A.epub','10:1:A.epub')`)
	closeRaw()
	db, err := Open(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := lines(t, db, `SELECT COUNT(*) FROM ebook_hashes`); !slices.Equal(got, []string{"0"}) {
		t.Fatalf("rows after the migration: %v", got)
	}
	if _, err := db.writer.ExecContext(t.Context(), `INSERT INTO ebook_hashes(library_id, rel_path, md5, sig, source, first_seen, last_seen) VALUES
	  (1,'a','aa','10:1:A.epub','ebook','t','t'), (1,'a','bb','9:1:A.epub','ebook','t','t'), (2,'x','aa','s','transcript','t','t')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.writer.ExecContext(t.Context(), `INSERT INTO ebook_hashes(library_id, rel_path, md5, sig, source, first_seen, last_seen) VALUES
	  (1,'a','aa','x','ebook','t','t')`); err == nil {
		t.Error("a second row for the same book and id was taken")
	}
	if got := lines(t, db, `SELECT rel_path FROM ebook_hashes INDEXED BY ebook_hashes_md5 WHERE md5 = 'aa' ORDER BY library_id`); !slices.Equal(got, []string{"a", "x"}) {
		t.Errorf("by id: %v", got)
	}
	if _, err := db.writer.ExecContext(t.Context(), `DELETE FROM libraries WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if got := lines(t, db, `SELECT library_id || ':' || rel_path FROM ebook_hashes`); !slices.Equal(got, []string{"2:x"}) {
		t.Fatalf("rows after the library went: %v", got)
	}
}
