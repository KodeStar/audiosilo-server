package library

import (
	"context"
	"path"
	"time"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/epubpos"
	"github.com/kodestar/audiosilo-server/internal/metadata"
)

// KOReader's document ids (KOReader sync, catalog.KosyncEbooksDue): the scan's
// post-pass, an on-demand index and the Bridge's attachments rescan hash the
// ebook of each book that has no id for the file it has now. KOReader's
// partial MD5 reads at most 12 KiB of a file, so every ebook is hashed, unlike
// the read-along digest (hashReadalongEbooks), which reads the whole file.

// ebookPartialMD5 is KOReader's document id (epubpos.PartialMD5) of the ebook
// of book (book.Ebook non-nil: its real one or the one made from its
// narration), opened by OpenBookEbook's rules, and the signature
// (catalog.EbookSig) of the very file it read. The open and the reads are one
// metadata.Bounded call (ctx, at most wait; none when 0): on a share that
// stopped answering it is given up on (metadata.GaveUp), the file closed once
// they return.
func ebookPartialMD5(ctx context.Context, lib catalog.Library, book *catalog.Book, wait time.Duration) (md5, sig string, err error) {
	type hashed struct{ md5, sig string }
	h, err := metadata.Bounded(ctx, absOf(lib, book.Ebook.Path), wait, func() (hashed, error) {
		f, info, err := OpenBookEbook(lib, book)
		if err != nil {
			return hashed{}, err
		}
		defer func() { _ = f.Close() }()
		sum, err := epubpos.PartialMD5(f, info.Size())
		return hashed{sum, catalog.EbookSig(path.Base(book.Ebook.Path), info)}, err
	}, nil)
	return h.md5, h.sig, err
}

// hashKosyncEbooks records the KOReader id of the ebook of each of the
// library's books that has none for the file it has now
// (catalog.KosyncEbooksDue; only the book at bookPath when it isn't ""), and,
// over the whole library, sees the ids of the books there and drops those of
// books long gone (catalog.PruneEbookHashes). One that can't be read now is logged and left
// for the next look. It stops with ctx, and once one is given up on
// (lookTimeout each: a share that stopped answering, where the rest would
// each wait out their time too).
func (s *Scanner) hashKosyncEbooks(ctx context.Context, lib catalog.Library, bookPath string) {
	due, err := s.cat.KosyncEbooksDue(ctx, lib.ID, bookPath)
	if err != nil {
		s.log.Warn("list ebooks to hash for KOReader failed", "library", lib.Name, "err", err)
		return
	}
	for _, d := range due {
		if ctx.Err() != nil {
			return
		}
		book := &catalog.Book{RelPath: d.BookPath, IsFolder: d.IsFolder, Ebook: &d.Ebook}
		md5, sig, err := ebookPartialMD5(ctx, lib, book, s.lookTimeout(ctx))
		if err == nil {
			err = s.cat.RecordEbookHash(ctx, lib.ID, d.BookPath, d.Ebook, md5, sig)
		}
		if err != nil {
			s.log.Warn("hash ebook for KOReader failed", "library", lib.Name, "path", d.Ebook.Path, "err", err)
			if metadata.GaveUp(err) {
				return
			}
		}
	}
	if bookPath == "" {
		if n, err := s.cat.PruneEbookHashes(ctx, lib.ID); err != nil {
			s.log.Warn("prune KOReader ebook ids failed", "library", lib.Name, "err", err)
		} else if n > 0 {
			s.log.Info("pruned KOReader ebook ids of books gone", "library", lib.Name, "ids", n)
		}
	}
}
