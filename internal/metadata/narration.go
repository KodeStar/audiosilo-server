package metadata

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"time"
)

// A book's EPUB made from its narration (Bridge Phase 3d): the Bridge builds it
// from the transcript of a book with no ebook of its own, in a library whose
// admin turned that on, and writes it beside the book's read-along map
// (AttachmentNarrationEbook, readalong.epub). The scan only looks at it: a
// regular file, never through a link, at most MaxNarrationEbook bytes, a zip
// whose directory lists META-INF/container.xml (ReadableEpub, the real
// ebook's check). It becomes the book's ebook only while the book has no real
// one (catalog: the real ebook wins).

// MaxNarrationEbook bounds a narration EPUB: its text is a transcript, a few
// MB for the longest book, so anything larger isn't the Bridge's.
const MaxNarrationEbook = 64 << 20

var (
	errNarrationTooLarge   = fmt.Errorf("%w: too large", ErrAttachmentInvalid)
	errNarrationNotRegular = fmt.Errorf("%w: not a regular file", ErrAttachmentInvalid)
	errNarrationNotEpub    = fmt.Errorf("%w: not a readable epub", ErrAttachmentInvalid)
)

// NarrationEbook is a readable narration EPUB as the scan found it: its size
// and modification time (the file's signature, catalog.EbookSig), and its
// library-relative path, which the scan sets (the file's place is the book's).
type NarrationEbook struct {
	Path    string
	Size    int64
	ModTime time.Time
}

// ReadNarrationEbook looks at the narration EPUB at path under root (opened
// through it, OpenAttachmentFile): a regular file of at most MaxNarrationEbook
// bytes whose zip directory lists META-INF/container.xml (only the directory is
// read, never an entry). An error wrapping ErrAttachmentInvalid is about the
// file itself; any other is one reading it right now.
func ReadNarrationEbook(root, path string) (*NarrationEbook, error) {
	f, info, err := OpenAttachmentFile(root, path, errNarrationNotRegular)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if info.Size() > MaxNarrationEbook {
		return nil, errNarrationTooLarge
	}
	readable, err := ReadableEpub(f, info.Size())
	if err != nil {
		return nil, err
	}
	if !readable {
		return nil, errNarrationNotEpub
	}
	return &NarrationEbook{Size: info.Size(), ModTime: info.ModTime()}, nil
}

// ReadableEpub is the cheap stand-in for the Bridge's check (generate.readEpub,
// audiosilo-meta's extract.ReadMetadata, which opens the zip and parses the OPF
// that META-INF/container.xml names): r (size bytes) is a zip whose directory
// lists META-INF/container.xml. Like the Bridge it judges neither DRM nor
// META-INF/encryption.xml: publishers obfuscate fonts with it in DRM-free books,
// and a really encrypted book parks ebook_unreadable on the Bridge, saying so.
// Only the zip's central directory is read, never an entry, so a large epub
// costs a few reads. A file that isn't a readable epub is (false, nil); a read
// the disk fails (an *fs.PathError, os.File's: a flaky mount) is an error, which
// the scan looks at again rather than recording.
func ReadableEpub(r io.ReaderAt, size int64) (bool, error) {
	zr, err := zip.NewReader(r, size)
	if err != nil {
		var diskErr *fs.PathError
		if errors.As(err, &diskErr) {
			return false, err
		}
		// Any other error (not a zip, a truncated or corrupt one, an insecure
		// entry name) is the archive's own, one the Bridge's zip.OpenReader
		// would refuse too.
		return false, nil
	}
	for _, e := range zr.File {
		if e.Name == "META-INF/container.xml" {
			return true, nil
		}
	}
	return false, nil
}

// OpenAttachmentFile opens the file at path under root for reading, with its
// info: a regular file (notRegular, else; a link is never followed), opened
// through root (OpenBelow) and, once open, the very file the look found
// (os.SameFile), once more when it was replaced in between (a new version
// renamed into place). The caller closes it.
func OpenAttachmentFile(root, path string, notRegular error) (*os.File, fs.FileInfo, error) {
	f, info, err := openRegularOnce(root, path, notRegular)
	if errors.Is(err, ErrReplacedWhileOpening) {
		f, info, err = openRegularOnce(root, path, notRegular)
	}
	return f, info, err
}

// openRegularOnce is one try of OpenAttachmentFile.
func openRegularOnce(root, path string, notRegular error) (*os.File, fs.FileInfo, error) {
	info, err := LstatBelow(root, path)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, notRegular
	}
	f, err := OpenBelow(root, path)
	if err != nil {
		return nil, nil, err
	}
	opened, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !os.SameFile(info, opened) {
		// Replaced between the two looks (a new version renamed into place, or a
		// link): the next try sees what is there then.
		_ = f.Close()
		return nil, nil, fmt.Errorf("%s: %w", path, ErrReplacedWhileOpening)
	}
	return f, opened, nil
}
