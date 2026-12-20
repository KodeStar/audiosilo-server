package library

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/text/unicode/norm"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/metadata"
)

// BookEbook finds the ebook that sits beside a book's audio, the one the
// Bridge's sidecars.generate reads in place of the audio ("auto" source), by the
// Bridge's own rule (its generate.epubBeside), so the estimate quotes the run the
// Bridge will make:
//   - a folder book (its folder is relPath): the one regular .epub directly in
//     it (never a link, never hidden; the extension in any case). Several is
//     none: the Bridge won't pick one and reads the audio instead.
//   - a single-file book: "<stem>.epub" beside it (the audio file's name
//     without its extension: "Book.m4b" and "Book.epub"), since that folder may
//     hold other books: what the disk opens by that name, as the Bridge's
//     os.Stat of it does (exactly that name on a case-sensitive disk, any case
//     of it on a case-insensitive one); a link to a file inside the library
//     counts, as the Bridge follows one.
//
// The one it finds must also be readable (metadata.ReadableEpub), as the Bridge falls
// back to the audio for an epub it can't read (not a zip, a corrupt one, or one
// naming no META-INF/container.xml).
//
// It returns the epub's library-relative path, or "" when there is none (through
// ContentJoin, so never outside root or in a hidden folder). ok is false, with
// "", when the folder or the epub can't be looked at right now: that says nothing
// of whether there is one, so the caller keeps what the index holds. The looks
// and the check are metadata.Bounded calls under ctx, given up on after timeout
// in all (a share that stopped answering).
//
// The scan records the same rule (books.ebook_path, what the reader opens) from
// the folder listings its walk already reads (ebookCandidate over the walk's
// .epub entries, then checkEbook), widened for the reader in one way: a
// single-file book's "<stem>.epub" also counts spelled in another Unicode form
// (server#228), which the Bridge's os.Stat of the name doesn't find on a disk
// that tells the forms apart. So BookEbook looks the name up as spelled, never
// through that listing (ebookOnDisk), and the estimate never quotes an ebook run
// for a book the Bridge would read from its audio.
func BookEbook(ctx context.Context, root, relPath string, folder bool, timeout time.Duration) (ebook string, ok bool) {
	deadline := time.Now().Add(timeout)
	dir := sidecarDir(relPath, folder)
	found, err := metadata.LookBounded(ctx, filepath.Join(root, filepath.FromSlash(dir)), timeout, func() (catalog.EbookReading, error) {
		if folder {
			return ebookListed(root, relPath, folder), nil
		}
		return ebookNamed(root, dir, ebookName(relPath)), nil
	})
	if err != nil {
		return "", false
	}
	r, ok := checkEbook(ctx, root, found, metadata.WaitLeft(deadline), nil)
	return r.Path, ok
}

// ebookOnDisk is the scan's rule (ebookCandidate) over what is on disk now,
// before the readability check, for a book no walk found (an on-demand index): a
// folder book's folder listed for ebookCandidate, a single-file book's
// "<stem>.epub" looked up by that name (ebookNamed: one Lstat, not a listing of
// a folder other books share, unless a name that has another Unicode form isn't
// there by that spelling: ebookCandidate over the folder's epubs then finds it
// in that form). Unread when it can't be looked at right now (the folder won't
// list), so what is stored for it stays.
func ebookOnDisk(root, relPath string, folder bool) catalog.EbookReading {
	dir := sidecarDir(relPath, folder)
	if !folder {
		name := ebookName(relPath)
		r := ebookNamed(root, dir, name)
		if r.Sig != "" || r.Unread || !catalog.HasOtherSpelling(name) {
			return r
		}
		// Not there by that name, and a name with accents may be spelled in
		// another Unicode form on disk (an NFD copy from macOS beside NFC audio
		// on a disk that tells them apart): look through the folder's epubs.
		return ebookListed(root, relPath, folder)
	}
	return ebookListed(root, relPath, folder)
}

// ebookListed is ebookCandidate over the .epub entries of the folder holding the
// book's ebook, listed now: none when the folder is gone, Unread when it won't
// list right now.
func ebookListed(root, relPath string, folder bool) catalog.EbookReading {
	full, err := ContentJoin(root, sidecarDir(relPath, folder))
	if metadata.GaveUp(err) {
		return catalog.EbookReading{Unread: true} // the join's look a share failed
	}
	if err != nil {
		return catalog.EbookReading{}
	}
	entries, err := os.ReadDir(full)
	switch {
	case metadata.NotExist(err):
		return catalog.EbookReading{}
	case err != nil:
		return catalog.EbookReading{Unread: true}
	}
	var epubs []fs.DirEntry
	for _, e := range entries {
		if isEpubEntry(e) {
			epubs = append(epubs, e)
		}
	}
	return ebookCandidate(root, relPath, folder, epubs)
}

// ebookName is the name of a single-file book's ebook: its audio file's stem
// with ".epub" ("A/Book.m4b" -> "Book.epub").
func ebookName(relPath string) string { return stemOf(relPath) + ".epub" }

// ebookNameKey is the key a listed name matches a single-file book's ebookName
// by: its NFC form, lower-cased, so the walk hands over entries named in another
// case or Unicode form of it (ebookCandidate decides which counts).
func ebookNameKey(name string) string { return strings.ToLower(norm.NFC.String(name)) }

// isEpubEntry reports whether a directory entry is one BookEbook's rule looks at:
// not a folder, not hidden, named .epub in any case. Links are kept (a
// single-file book's may be one); ebookCandidate decides.
func isEpubEntry(de fs.DirEntry) bool {
	return !de.IsDir() && !isHidden(de.Name()) && strings.EqualFold(path.Ext(de.Name()), ".epub")
}

// ebookCandidate is BookEbook's rule before the readability check, over epubs,
// the .epub entries (isEpubEntry) of the folder holding the book's ebook
// (sidecarDir): its library-relative path and signature, the zero reading for
// none.
//   - a folder book: the one regular file (a link is never one); several is none.
//   - a single-file book: "<stem>.epub" (ebookName), whatever it is (a link
//     counts when it leads to a regular file inside the library: checkEbook):
//     the entry of exactly that name, else the one named in another Unicode
//     form of it (NFC/NFD), else, when one is named in another case of it (in
//     either form), what the disk opens by that name (ebookNamed: a
//     case-insensitive disk's "Book.EPUB", as the Bridge's os.Stat finds it;
//     nothing on a case-sensitive one), recorded under that name, as an
//     on-demand look (ebookOnDisk) records it. Only entries named in some case
//     and form of it matter, so the walk hands over just those (ebookNameKey).
func ebookCandidate(root, relPath string, folder bool, epubs []fs.DirEntry) catalog.EbookReading {
	dir := sidecarDir(relPath, folder)
	if !folder {
		name := ebookName(relPath)
		for _, e := range epubs {
			if e.Name() == name {
				return ebookEntry(root, path.Join(dir, name), e)
			}
		}
		// The same name in another Unicode form (NFD "Cafe\u0301.epub" beside
		// NFC "Café.m4b"): that entry, recorded under its own name.
		nfc := norm.NFC.String(name)
		for _, e := range epubs {
			if norm.NFC.String(e.Name()) == nfc {
				return ebookEntry(root, path.Join(dir, e.Name()), e)
			}
		}
		for _, e := range epubs {
			if strings.EqualFold(norm.NFC.String(e.Name()), nfc) {
				return ebookNamed(root, dir, name)
			}
		}
		return catalog.EbookReading{}
	}
	var one fs.DirEntry
	for _, e := range epubs {
		if !e.Type().IsRegular() {
			continue
		}
		if one != nil {
			return catalog.EbookReading{} // several: the Bridge reads the audio
		}
		one = e
	}
	if one == nil {
		return catalog.EbookReading{}
	}
	return ebookEntry(root, path.Join(dir, one.Name()), one)
}

// ebookNamed is the candidate the disk opens by name in the library-relative
// folder dir (os.Lstat: the entry itself, a link not followed), as the Bridge
// finds a single-file book's "<stem>.epub", recorded under that name: none when
// nothing is there, Unread when it can't be looked up right now.
func ebookNamed(root, dir, name string) catalog.EbookReading {
	full, err := ContentJoin(root, dir)
	if metadata.GaveUp(err) {
		return catalog.EbookReading{Unread: true} // the join's look a share failed
	}
	if err != nil {
		return catalog.EbookReading{}
	}
	info, err := os.Lstat(filepath.Join(full, name))
	switch {
	case metadata.NotExist(err):
		return catalog.EbookReading{}
	case err != nil:
		return catalog.EbookReading{Unread: true}
	case info.IsDir():
		return catalog.EbookReading{}
	}
	return ebookFound(root, path.Join(dir, name), info)
}

// ebookEntry is ebookFound for a listed entry: Sig "" when its info can't be read
// now (gone since it was listed), so the next look tries again (checkEbook).
func ebookEntry(root, rel string, entry fs.DirEntry) catalog.EbookReading {
	info, err := entry.Info()
	if err != nil {
		return catalog.EbookReading{Path: rel}
	}
	return ebookFound(root, rel, info)
}

// ebookFound is the candidate at library-relative rel, info its entry's own
// (not followed): its signature (catalog.EbookSig) is the file's for a regular
// file (no further read), the target's for a link inside the library, else the
// link's own.
func ebookFound(root, rel string, info fs.FileInfo) catalog.EbookReading {
	if !info.Mode().IsRegular() {
		if full, err := ContentJoin(root, rel); err == nil {
			if target, err := metadata.StatBelow(root, full); err == nil {
				info = target
			}
		}
	}
	return catalog.EbookReading{Path: rel, Sig: catalog.EbookSig(path.Base(rel), info), Size: info.Size()}
}

// checkEbook finishes a candidate (r: its path and signature; Path "" for none)
// into what is recorded: Path kept only when it is a readable epub (a regular
// file inside the library, metadata.ReadableEpub). One that isn't (unreadable, a link out
// of the library or to nothing, anything but a regular file) is recorded by its
// signature alone, so a scan that finds its book unchanged doesn't open it again
// until it changes. ok is false when it couldn't be read right now (Unread, gone
// since it was listed, it won't open, a read fails on a flaky mount): the caller
// keeps what is stored, so the next scan looks again. Its open and reads are one
// metadata.Bounded call under ctx, given up on after timeout (a share that
// stopped answering; noted in gaveUp).
func checkEbook(ctx context.Context, root string, r catalog.EbookReading, timeout time.Duration, gaveUp *givenUp) (_ catalog.EbookReading, ok bool) {
	switch {
	case r.Unread:
		gaveUp.note(r.Path, r.GaveUp) // the walk's look at it (ebooksOfWalk)
		return catalog.EbookReading{}, false
	case r.Path == "":
		return catalog.EbookReading{}, true // none
	case r.Sig == "":
		return catalog.EbookReading{}, false // gone since it was listed
	}
	got, err := metadata.Bounded(ctx, filepath.Join(root, filepath.FromSlash(r.Path)), timeout, func() (catalog.EbookReading, error) {
		f, info, err := OpenEbook(root, r.Path, false)
		switch {
		case errors.Is(err, ErrNoEbook):
			return catalog.EbookReading{Sig: r.Sig}, nil
		case err != nil:
			return catalog.EbookReading{}, err
		}
		defer func() { _ = f.Close() }()
		readable, err := metadata.ReadableEpub(f, info.Size())
		if err != nil {
			return catalog.EbookReading{}, err
		}
		got := r
		if !readable {
			got.Path = ""
		}
		return got, nil
	}, nil)
	if err != nil {
		gaveUp.note(r.Path, err)
		return catalog.EbookReading{}, false
	}
	return got, true
}

// ErrNoEbook is OpenEbook's answer for a name that holds no ebook to open: one
// leading out of the library or through a hidden folder, a link where none may
// be or one leading nowhere, anything but a regular file (a folder, a FIFO), or
// a file swapped for another while it was opened.
var ErrNoEbook = errors.New("library: no regular file inside the library there")

// OpenEbook opens the ebook at library-relative rel for reading, with its info:
// a regular file inside the library, checked as one before it is opened (a
// FIFO's open would wait for a writer) and, once open, still the very file rel
// leads to inside the library (os.SameFile), so a link swapped in or pointed
// elsewhere meanwhile is never followed out. noLink refuses a link at rel itself
// (a folder book's ebook is never one); otherwise a link counts while it leads to
// a regular file inside the library. ErrNoEbook when no such file is there,
// fs.ErrNotExist when nothing is; any other error is one reading it right now (a
// permission, a flaky mount).
func OpenEbook(root, rel string, noLink bool) (*os.File, fs.FileInfo, error) {
	return openEbook(root, rel, noLink, func(full string) (*os.File, error) { return metadata.OpenBelow(root, full) })
}

// OpenBookEbook opens the ebook of book (book.Ebook non-nil) for reading, with
// its info: a real ebook by OpenEbook's rules (a folder book's never a link), an
// EPUB made from the narration (book.Ebook.Narration) where the Bridge writes it
// (attachmentFile: the book's real .audiosilo folder, not ignored), a regular
// file never through a link, once open still the file the look found
// (metadata.OpenAttachmentFile). ContentJoin refuses a hidden folder, so the
// narration EPUB is found by its book, never by its stored path. ErrNoEbook when
// no such file is there, fs.ErrNotExist when nothing is; any other error is one
// reading it right now.
func OpenBookEbook(lib catalog.Library, book *catalog.Book) (*os.File, fs.FileInfo, error) {
	if !book.Ebook.Narration() {
		return OpenEbook(lib.Root, book.Ebook.Path, book.IsFolder)
	}
	file, err := attachmentFile(lib, book.RelPath, book.IsFolder, metadata.AttachmentNarrationEbook, ErrNoEbook)
	if err != nil {
		return nil, nil, err
	}
	return metadata.OpenAttachmentFile(lib.Root, file, ErrNoEbook)
}

// OpenBookEbookBounded is OpenBookEbook as one metadata.Bounded call (ctx, at
// most timeout, counted on the ebook's mount): its looks and open, on a share
// that stopped answering, are given up on (metadata.GaveUp) rather than holding
// the caller, a file opened after that closed.
func OpenBookEbookBounded(ctx context.Context, lib catalog.Library, book *catalog.Book, timeout time.Duration) (*os.File, fs.FileInfo, error) {
	type opened struct {
		f    *os.File
		info fs.FileInfo
	}
	o, err := metadata.Bounded(ctx, absOf(lib, book.Ebook.Path), timeout, func() (opened, error) {
		f, info, err := OpenBookEbook(lib, book)
		return opened{f, info}, err
	}, func(o opened) { _ = o.f.Close() })
	return o.f, o.info, err
}

// statBookEbook is the info of book's ebook as OpenBookEbook would open it, not
// opened: a real ebook's by lookEbook, a narration EPUB's never through a link.
func statBookEbook(lib catalog.Library, book *catalog.Book) (fs.FileInfo, error) {
	if !book.Ebook.Narration() {
		_, info, err := lookEbook(lib.Root, book.Ebook.Path, book.IsFolder)
		return info, err
	}
	return statAttachment(lib, book.RelPath, book.IsFolder, metadata.AttachmentNarrationEbook, ErrNoEbook)
}

// statBookEbookBounded is statBookEbook as one metadata.Bounded call (ctx, at most
// timeout, counted on the ebook's mount).
func statBookEbookBounded(ctx context.Context, lib catalog.Library, book *catalog.Book, timeout time.Duration) (fs.FileInfo, error) {
	return metadata.Bounded(ctx, absOf(lib, book.Ebook.Path), timeout, func() (fs.FileInfo, error) { return statBookEbook(lib, book) }, nil)
}

// openEbook is OpenEbook opening the file it found with open (a test's swaps the
// file as it is opened).
func openEbook(root, rel string, noLink bool, open func(full string) (*os.File, error)) (*os.File, fs.FileInfo, error) {
	full, _, err := lookEbook(root, rel, noLink)
	if err != nil {
		return nil, nil, err
	}
	f, err := open(full)
	if err != nil {
		return nil, nil, err
	}
	opened, err := f.Stat()
	if err == nil {
		// Looked at again now it is open, the name must still lead, inside the
		// library, to this very file: nothing was swapped in meanwhile.
		var again fs.FileInfo
		if _, again, err = lookEbook(root, rel, noLink); err == nil && !os.SameFile(again, opened) {
			err = fmt.Errorf("%w: it changed as it was opened", ErrNoEbook)
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, opened, nil
}

// lookEbook is the regular file rel names inside the library by OpenEbook's
// rules: its joined path and its info (a link's target's, unless noLink).
func lookEbook(root, rel string, noLink bool) (string, fs.FileInfo, error) {
	full, err := ContentJoin(root, rel)
	if metadata.GaveUp(err) {
		return "", nil, err // the join's look a share failed: not known, never no ebook
	}
	if err != nil {
		return "", nil, fmt.Errorf("%w: %w", ErrNoEbook, err)
	}
	stat := os.Stat
	if noLink {
		stat = os.Lstat
	}
	info, err := stat(full)
	switch {
	case err == nil && info.Mode().IsRegular():
		return full, info, nil
	case err == nil:
		return "", nil, ErrNoEbook
	case errors.Is(err, syscall.ENOTDIR), errors.Is(err, syscall.ELOOP):
		return "", nil, fmt.Errorf("%w: %w", ErrNoEbook, err)
	case !noLink && errors.Is(err, fs.ErrNotExist):
		if _, lerr := os.Lstat(full); lerr == nil {
			return "", nil, fmt.Errorf("%w: a link leading nowhere", ErrNoEbook)
		}
	}
	return "", nil, err
}

// RefreshEbook records the ebook of book (its index row, book.Ebook non-nil)
// again when the file at its path has changed since the index read it (another
// signature: an EPUB replaced in place), so ebook.size follows the file without
// waiting for a scan (BRIDGE-16): one stat while it hasn't. The new file goes
// through the scan's rule (checkEbook) and, a readable epub, is recorded
// compare-and-set on the row as read here (SetEbooks with Was), book.Ebook set
// to it. One that isn't a readable epub now (a copy still being written over the
// old, as likely as a file that never will be) isn't recorded: a recorded none
// is never read again here, so Read would wait for the next scan, while the next
// request reads the file again. Meanwhile book.Ebook is the EPUB made from the
// narration when the book has one the caller sees (narrationEbookNow), else the
// stored ebook, never none (server#698): a player drops a download's read-along
// with an answer that has no ebook. A file gone is left for the next scan; a
// failure to record is logged. An EPUB made from the narration is left alone:
// the attachments' readers record it (the Bridge's rescan, the scan). The looks
// and the check are metadata.Bounded calls given wait, the
// caller's (a request's, well under its own time: the scan's probe time is a
// whole request's, and a book on a share that stopped answering would then
// answer nothing, where what is stored is right there).
//
// replaced says book.Ebook is the stored ebook while another file is at its
// path that isn't a readable epub, or can't be read, right now: no read-along
// map is of that file, so the caller answers one as stale without hashing it.
func (s *Scanner) RefreshEbook(ctx context.Context, lib catalog.Library, book *catalog.Book, wait time.Duration) (replaced bool) {
	if book.Ebook == nil || book.Ebook.Narration() {
		return false // none, or one the attachments' readers own (RefreshAttachments, the scan)
	}
	rel := book.Ebook.Path
	info, err := statBookEbookBounded(ctx, lib, book, wait)
	if err != nil {
		return false
	}
	sig := catalog.EbookSig(path.Base(rel), info)
	was, err := s.cat.EbookStateAt(ctx, lib.ID, book.RelPath)
	if err != nil || was.Sig == sig {
		return false
	}
	r, ok := checkEbook(ctx, lib.Root, catalog.EbookReading{Path: rel, Sig: sig, Size: info.Size()}, wait, nil)
	if !ok {
		return true
	}
	if r.Path == "" { // no readable epub now: the row left as it is
		narration := s.narrationEbookNow(ctx, lib, book, wait)
		if narration == nil {
			return true
		}
		book.Ebook = narration
		return false
	}
	r.Was = &was
	if err := s.cat.SetEbooks(ctx, lib.ID, map[string]catalog.EbookReading{book.RelPath: r}); err != nil {
		s.log.Warn("record changed ebook failed", "library", lib.Name, "path", book.RelPath, "err", err)
		return false
	}
	book.Ebook = r.Ebook()
	return false
}

// narrationEbookNow is the EPUB made from book's narration that the index holds
// beside its real ebook (catalog.NarrationEbookAt: nil for none, or one ctx's
// caller doesn't see), while that file is there to open (one look, given wait).
func (s *Scanner) narrationEbookNow(ctx context.Context, lib catalog.Library, book *catalog.Book, wait time.Duration) *catalog.Ebook {
	e, err := s.cat.NarrationEbookAt(ctx, lib.ID, book.RelPath)
	if err != nil {
		s.log.Warn("read the book's narration ebook failed", "library", lib.Name, "path", book.RelPath, "err", err)
		return nil
	}
	if e == nil {
		return nil
	}
	b := &catalog.Book{RelPath: book.RelPath, IsFolder: book.IsFolder, Ebook: e}
	if _, err := statBookEbookBounded(ctx, lib, b, wait); err != nil {
		return nil
	}
	return e
}
