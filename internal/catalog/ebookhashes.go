package catalog

import "context"

// EbookHashMatch is a book whose effective ebook has (or had) the KOReader
// partial MD5 asked about (ebook_hashes). Current is false for a superseded
// hash (the ebook was replaced since); LastSeen is when a scan last saw it.
type EbookHashMatch struct {
	LibraryID int64
	BookPath  string
	Current   bool
	LastSeen  string
}

// BooksByEbookHash returns the books whose ebook hashes to md5 (KOReader's
// binary document id): only books that exist and have an effective ebook
// visible under ctx's narration gate (NarrationEbooksVisible).
func (c *Catalog) BooksByEbookHash(ctx context.Context, md5 string) ([]EbookHashMatch, error) {
	return nil, nil
}
