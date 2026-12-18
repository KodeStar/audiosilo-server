// Package catalogtest is test support for the catalog's callers: books set up
// the way the tests of several packages need them, so a change to such a book
// reaches every one of those tests together (server#526). Tests only.
package catalogtest

// no-tests: test support, exercised by the upcoming and api tests.

import (
	"context"
	"testing"

	"github.com/kodestar/audiosilo-server/internal/catalog"
)

// MatchOnly indexes b and records its console match to work: a book matched in
// the console with no ASIN or ISBN (server#375), which its match alone makes
// that work. b's title is its path and it was added on 2020-01-01 unless set;
// an identifier on b fails the test.
func MatchOnly(tb testing.TB, cat *catalog.Catalog, b catalog.Book, work string) {
	tb.Helper()
	if b.ASIN != "" || b.ISBN != "" {
		tb.Fatalf("catalogtest.MatchOnly: %s has an identifier", b.RelPath)
	}
	if b.Title == "" {
		b.Title = b.RelPath
	}
	if b.AddedAt == "" {
		b.AddedAt = "2020-01-01"
	}
	ctx := context.Background()
	if _, err := cat.UpsertBook(ctx, &b); err != nil {
		tb.Fatal(err)
	}
	if err := cat.EditBook(ctx, b.LibraryID, b.RelPath, catalog.BookEdit{
		Match: &catalog.MatchAnchor{WorkID: work}, Source: catalog.SourceCommunity,
	}); err != nil {
		tb.Fatal(err)
	}
}
