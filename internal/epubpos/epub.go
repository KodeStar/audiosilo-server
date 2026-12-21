// Package epubpos converts a reading place between KOReader's XPointers and
// the EPUB CFIs the AudioSilo reader (foliate-js) stores, and computes
// KOReader's partial-MD5 document id. It is pure: it reads an EPUB through an
// io.ReaderAt and imports no internal package.
//
// The two forms name the same place in two views of a spine item's XHTML:
//
//   - KOReader (crengine, "normalized" XPointers, DOM 20200223 on):
//     /body/DocFragment[n]/body/<step>/...[.offset]. DocFragment[n] is spine
//     item n (1-based); name[i] is the i-th element of that name among its
//     siblings, [1] omitted when the name is unique (newer crengine always
//     writes it, so both forms are read and the short one written); text()[i]
//     the i-th text node, where a comment splits a text node and a
//     whitespace-only text node that is a block's first child is dropped
//     (creChildren); a text offset counts crengine's text, each run of XML
//     whitespace one character (collapse); an element offset is an index into
//     its children (".0" its start).
//   - foliate-js (epubcfi.js): epubcfi(/6/<2(i+1)>[itemref id]!/<steps>[:offset]),
//     even steps the element children, odd steps the text between them (text
//     nodes a comment split are one chunk), offsets in UTF-16 units of the raw
//     text. An [id] assertion and a side bias are read past, and a range
//     collapses to its start.
//
// A place that does not resolve in the book is ErrUnresolved: never guessed.
package epubpos

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"strings"
	"sync"
)

var (
	// ErrUnresolved is returned when a position does not resolve in the book
	// (a missing element, a malformed XPointer or CFI, an out-of-range offset).
	ErrUnresolved = errors.New("epubpos: position does not resolve in the book")
	// ErrTooLarge is returned when an EPUB, a spine item or a position exceeds
	// the package's caps.
	ErrTooLarge = errors.New("epubpos: book or position too large")
)

// The caps: what one conversion may read and walk.
const (
	// maxItem bounds one zip entry read (a spine item, the OPF, the container).
	maxItem = 16 << 20
	// maxBookText bounds what XPointerAt reads over the whole spine.
	maxBookText = 64 << 20
	// maxSpine bounds the spine's length.
	maxSpine = 10000
)

// Book is an opened EPUB: its spine and OPF, with the spine items parsed
// lazily. It reads through the io.ReaderAt Open was given, which must stay
// open while the Book is used. A Book is safe for concurrent use.
type Book struct {
	files     map[string]*zip.File
	spine     []string // each itemref's zip path
	spineIDs  []string // each itemref's id attribute ("" when it has none)
	spineStep int      // the CFI step of <spine> in <package> (6 in practice)

	mu      sync.Mutex
	lastIdx int // the spine item last parsed (-1 none), held in lastDoc
	lastDoc *node
}

// Open reads the EPUB's container and OPF from r (size bytes).
// ErrUnresolved when it isn't an EPUB with a spine, ErrTooLarge past the caps.
func Open(r io.ReaderAt, size int64) (*Book, error) {
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnresolved, err)
	}
	b := &Book{files: make(map[string]*zip.File, len(zr.File)), lastIdx: -1}
	for _, f := range zr.File {
		b.files[f.Name] = f
	}
	cont, err := b.parse("META-INF/container.xml", maxItem)
	if err != nil {
		return nil, err
	}
	opfPath := ""
	walk(cont, func(n *node) bool {
		if n.name == "rootfile" && n.attr("full-path") != "" {
			opfPath = n.attr("full-path")
			return false
		}
		return true
	})
	if opfPath == "" {
		return nil, fmt.Errorf("%w: no rootfile", ErrUnresolved)
	}
	pkg, err := b.parse(opfPath, maxItem)
	if err != nil {
		return nil, err
	}
	manifest := map[string]string{}
	var spineEl *node
	for i, c := range elems(pkg) {
		switch c.name {
		case "manifest":
			for _, it := range elems(c) {
				manifest[it.attr("id")] = it.attr("href")
			}
		case "spine":
			spineEl, b.spineStep = c, 2*(i+1)
		}
	}
	if spineEl == nil {
		return nil, fmt.Errorf("%w: no spine", ErrUnresolved)
	}
	base := path.Dir(opfPath)
	// Every element child of <spine> is an itemref, and counts as a CFI step.
	for _, ir := range elems(spineEl) {
		if len(b.spine) == maxSpine {
			return nil, fmt.Errorf("%w: a spine of over %d items", ErrTooLarge, maxSpine)
		}
		href := manifest[ir.attr("idref")]
		if i := strings.IndexByte(href, '#'); i >= 0 {
			href = href[:i]
		}
		if u, err := url.PathUnescape(href); err == nil {
			href = u
		}
		b.spine = append(b.spine, path.Join(base, href))
		b.spineIDs = append(b.spineIDs, ir.attr("id"))
	}
	if len(b.spine) == 0 {
		return nil, fmt.Errorf("%w: an empty spine", ErrUnresolved)
	}
	return b, nil
}

// walk visits n and its descendant elements depth first while visit says go
// on, reporting whether it ran to the end.
func walk(n *node, visit func(*node) bool) bool {
	if !visit(n) {
		return false
	}
	for _, c := range n.children {
		if c.elem && !walk(c, visit) {
			return false
		}
	}
	return true
}

// read is the zip entry name's bytes, at most limit (ErrTooLarge past it).
func (b *Book) read(name string, limit int64) ([]byte, error) {
	f, ok := b.files[name]
	if !ok {
		return nil, fmt.Errorf("%w: no %s in the book", ErrUnresolved, name)
	}
	if f.UncompressedSize64 > uint64(limit) {
		return nil, fmt.Errorf("%w: %s is over %d bytes", ErrTooLarge, name, limit)
	}
	rc, err := f.Open()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnresolved, err)
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnresolved, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w: %s is over %d bytes", ErrTooLarge, name, limit)
	}
	return data, nil
}

// parse is the zip entry name parsed (parseXML), read through limit.
func (b *Book) parse(name string, limit int64) (*node, error) {
	data, err := b.read(name, limit)
	if err != nil {
		return nil, err
	}
	return parseXML(data)
}

// doc is spine item i's document element, parsed once for a run of calls on
// the same item. ErrUnresolved for an index outside the spine.
func (b *Book) doc(i int) (*node, error) {
	if i < 0 || i >= len(b.spine) {
		return nil, fmt.Errorf("%w: spine item %d of %d", ErrUnresolved, i+1, len(b.spine))
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.lastIdx == i {
		return b.lastDoc, nil
	}
	root, err := b.parse(b.spine[i], maxItem)
	if err != nil {
		return nil, err
	}
	b.lastIdx, b.lastDoc = i, root
	return root, nil
}

// body is spine item i's <body> element.
func (b *Book) body(i int) (*node, error) {
	root, err := b.doc(i)
	if err != nil {
		return nil, err
	}
	body := child(root, "body")
	if body == nil {
		return nil, fmt.Errorf("%w: spine item %d has no body", ErrUnresolved, i+1)
	}
	return body, nil
}
