package catalog

import (
	"errors"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/names"
)

// A name only a book outside the caller's access credits is refused before its link
// is looked at, exactly as a name nobody knows is, so neither the answer nor the
// time it takes tells the two apart: with the links' table gone, both still read as
// not found, and only a name the caller holds needs it.
func TestScopedPersonProfileChecksAccessFirst(t *testing.T) {
	t.Parallel()
	c, ctx := newTestCatalog(t)
	lib, err := c.CreateLibrary(ctx, Library{Name: "L", Root: t.TempDir(), Kind: KindBooks})
	if err != nil {
		t.Fatal(err)
	}
	links := map[LinkKey]PersonLink{}
	people := map[string]PersonFacts{}
	for path, author := range map[string]string{"Mine/Book": "Andy Weir", "Hidden/Book": "Secret Person"} {
		if _, err := c.UpsertBook(ctx, &Book{LibraryID: lib.ID, RelPath: path, Title: "Book", Author: author, AddedAt: "2020-01-01"}); err != nil {
			t.Fatal(err)
		}
		links[LinkKey{Name: names.MatchKey(author), Role: RoleAuthor}] = PersonLink{PersonID: author, Books: 1}
		people[author] = PersonFacts{Description: "About " + author}
	}
	if err := c.PutPeople(ctx, people, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SetPersonLinks(ctx, links); err != nil {
		t.Fatal(err)
	}
	mine := []Scope{{LibraryID: lib.ID, Paths: []string{"Mine"}}}
	if p, err := c.ScopedPersonProfile(ctx, mine, "Andy Weir", RoleAuthor); err != nil || p.Description != "About Andy Weir" {
		t.Fatalf("a name the caller holds = %+v, %v", p, err)
	}
	all := []Scope{{LibraryID: lib.ID, AllowAll: true}}
	if p, err := c.ScopedPersonProfile(ctx, all, "Secret Person", RoleAuthor); err != nil || p.Description != "About Secret Person" {
		t.Fatalf("the hidden name to a caller who holds it = %+v, %v", p, err)
	}

	if _, err := c.db.ExecContext(ctx, `DROP TABLE person_links`); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Secret Person", "Nobody Known"} {
		if _, err := c.ScopedPersonProfile(ctx, mine, name, RoleAuthor); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s, outside the caller's access = %v, want ErrNotFound without a look at the links", name, err)
		}
	}
	if _, err := c.ScopedPersonProfile(ctx, mine, "Andy Weir", RoleAuthor); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("a name the caller holds, with no links' table = %v, want the read's error", err)
	}
}
