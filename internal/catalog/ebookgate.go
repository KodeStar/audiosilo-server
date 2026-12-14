package catalog

import "context"

// The old-client gate of a book's EPUB made from its narration (Bridge Phase
// 3d, decision 5): a player released before it (auth.SeesNarrationEbooks) would
// offer Read on a book it can't tell is a transcript, so its requests see such
// a book as one with no ebook. The api decides once per request
// (WithNarrationEbooks, from the credential) and the catalog applies it where a
// book's ebook is read (bookDest, BookEbookAt), so every route answers as for a
// book with no ebook with no code of its own. A context that says nothing (the
// scanner, a background job) sees it.

type narrationEbooksKey struct{}

// WithNarrationEbooks returns ctx saying whether its caller sees narration
// EPUBs.
func WithNarrationEbooks(ctx context.Context, sees bool) context.Context {
	return context.WithValue(ctx, narrationEbooksKey{}, sees)
}

// NarrationEbooksVisible reports whether ctx's caller sees narration EPUBs:
// true unless WithNarrationEbooks said otherwise.
func NarrationEbooksVisible(ctx context.Context) bool {
	sees, ok := ctx.Value(narrationEbooksKey{}).(bool)
	return !ok || sees
}
