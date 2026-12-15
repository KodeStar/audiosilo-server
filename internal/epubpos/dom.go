package epubpos

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf16"

	"golang.org/x/text/encoding/htmlindex"
)

// A small DOM over encoding/xml, as both readers see a spine item: foliate-js
// (the browser's DOM, which the CFI counts) and crengine (KOReader, which the
// XPointer counts). Each reader's view is derived from the one tree: foliate's
// by element and text-chunk steps over every child (cfiSteps), crengine's by
// creChildren and collapse.

// maxDepth bounds element nesting in a spine item (ErrTooLarge past it).
const maxDepth = 256

// maxNodes bounds the nodes one document parses into, its elements, text
// nodes and attributes together (ErrTooLarge past it). The byte cap (maxItem)
// alone would let a few kilobytes of deflated markup (<a/> repeated to 16 MiB)
// become millions of nodes, a gigabyte to build; a real book's prose runs at
// 25 to 120 bytes a node, so a 16 MiB item of it stays well under.
const maxNodes = 1 << 20

// node is an element or a text node.
type node struct {
	elem     bool
	name     string // the local name, lower case (elements)
	attrs    map[string]string
	text     string // the raw DOM text (text nodes)
	children []*node
	parent   *node
}

// attr is n's attribute named k (its local name), "" when absent.
func (n *node) attr(k string) string { return n.attrs[k] }

// parseXML reads an XHTML (or OPF) document into a tree and returns its
// document element. It is lenient as the readers are (Strict off, HTML's
// named entities known). A comment, processing instruction or directive is
// dropped, but splits the text around it into two text nodes, as it does in a
// browser's DOM and in crengine; adjacent character data the decoder returns
// in pieces (a CDATA section) is one text node. ErrTooLarge past maxDepth or
// maxNodes.
func parseXML(b []byte) (*node, error) {
	root, _, err := parseXMLWithin(b, maxNodes)
	return root, err
}

// parseXMLWithin is parseXML holding at most limit nodes (ErrTooLarge past
// it), and how many it parsed, whatever it returns (XPointerAt's walk of the
// whole spine charges them to its own budget).
func parseXMLWithin(b []byte, limit int) (*node, int, error) {
	d := xml.NewDecoder(bytes.NewReader(b))
	d.Strict = false
	d.Entity = xml.HTMLEntity
	d.CharsetReader = charsetReader
	doc := &node{elem: true, name: "#document"}
	cur := doc
	depth, nodes := 0, 0
	tooMany := func() error { return fmt.Errorf("%w: over %d nodes", ErrTooLarge, limit) }
	// pending is the text node being read, its pieces gathered in text and set
	// once a token that isn't character data ends it: a run of pieces (CDATA
	// sections back to back) is joined once, never by repeated concatenation,
	// which a hostile item of many small sections would make quadratic.
	var (
		pending *node
		text    strings.Builder
	)
	endText := func() {
		if pending != nil {
			pending.text = text.String()
			pending = nil
			text.Reset()
		}
	}
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nodes, fmt.Errorf("%w: %w", ErrUnresolved, err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			endText()
			if depth++; depth > maxDepth {
				return nil, nodes, fmt.Errorf("%w: nesting deeper than %d", ErrTooLarge, maxDepth)
			}
			if nodes += 1 + len(t.Attr); nodes > limit {
				return nil, nodes, tooMany()
			}
			n := &node{elem: true, name: strings.ToLower(t.Name.Local), parent: cur}
			if len(t.Attr) > 0 { // most elements have none: no map for them
				n.attrs = make(map[string]string, len(t.Attr))
				for _, a := range t.Attr {
					n.attrs[a.Name.Local] = a.Value
				}
			}
			cur.children = append(cur.children, n)
			cur = n
		case xml.EndElement:
			endText()
			if cur.parent != nil {
				cur = cur.parent
				depth--
			}
		case xml.CharData:
			if cur == doc {
				continue
			}
			if pending == nil {
				if nodes++; nodes > limit {
					return nil, nodes, tooMany()
				}
				pending = &node{parent: cur}
				cur.children = append(cur.children, pending)
			}
			text.Write(t)
		case xml.Comment, xml.ProcInst, xml.Directive:
			endText()
		}
	}
	endText()
	for _, c := range doc.children {
		if c.elem {
			return c, nodes, nil
		}
	}
	return nil, nodes, fmt.Errorf("%w: no root element", ErrUnresolved)
}

// charsetReader decodes a document that declares an encoding other than
// UTF-8 (an older EPUB's ISO-8859-1, say), by its WHATWG label.
func charsetReader(label string, input io.Reader) (io.Reader, error) {
	enc, err := htmlindex.Get(label)
	if err != nil {
		return nil, err
	}
	return enc.NewDecoder().Reader(input), nil
}

// elems is n's element children.
func elems(n *node) []*node {
	var out []*node
	for _, c := range n.children {
		if c.elem {
			out = append(out, c)
		}
	}
	return out
}

// child is n's first element child named name, nil for none.
func child(n *node, name string) *node {
	for _, c := range n.children {
		if c.elem && c.name == name {
			return c
		}
	}
	return nil
}

// blockNames are the elements crengine lays out as blocks by default, whose
// leading whitespace-only text node it drops (creChildren).
var blockNames = map[string]bool{
	"html": true, "body": true, "div": true, "p": true, "section": true, "article": true,
	"aside": true, "nav": true, "header": true, "footer": true, "main": true, "blockquote": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true, "ul": true, "ol": true,
	"li": true, "dl": true, "dt": true, "dd": true, "figure": true, "figcaption": true,
	"table": true, "tr": true, "td": true, "th": true, "thead": true, "tbody": true, "tfoot": true,
	"caption": true, "hr": true, "address": true, "center": true,
}

// isWS reports whether r is XML whitespace.
func isWS(r rune) bool { return r == ' ' || r == '\t' || r == '\n' || r == '\r' }

// emptySpace reports whether s is XML whitespace only.
func emptySpace(s string) bool {
	for _, r := range s {
		if !isWS(r) {
			return false
		}
	}
	return true
}

// creChildren is n's children as crengine stores them: a whitespace-only text
// node that is the first child of a block element is dropped
// (ldomElementWriter::onText); the rest, comment-split text included, stay.
func creChildren(n *node) []*node {
	out := make([]*node, 0, len(n.children))
	for _, c := range n.children {
		if !c.elem && len(out) == 0 && blockNames[n.name] && emptySpace(c.text) {
			continue
		}
		out = append(out, c)
	}
	return out
}

// collapse is raw text as crengine counts it: each run of XML whitespace is
// one space. rawAt[i] is the raw rune index of crengine's rune i, and
// rawAt[len(cre)] is the number of raw runes.
func collapse(raw string) (cre []rune, rawAt []int) {
	rs := []rune(raw)
	// At most one each a raw rune: sized once, not grown by doubling (a text
	// node may be a whole 16 MiB item).
	cre, rawAt = make([]rune, 0, len(rs)), make([]int, 0, len(rs)+1)
	for i := 0; i < len(rs); i++ {
		cre = append(cre, rs[i])
		rawAt = append(rawAt, i)
		if isWS(rs[i]) {
			cre[len(cre)-1] = ' '
			for i+1 < len(rs) && isWS(rs[i+1]) {
				i++
			}
		}
	}
	rawAt = append(rawAt, len(rs))
	return cre, rawAt
}

// utf16Len is the length of rs in UTF-16 code units (a CFI's offsets),
// counted without encoding them (collapsedOffset asks it a rune at a time): a
// rune UTF-16 can't hold is one unit, the U+FFFD utf16.Encode writes for it.
func utf16Len(rs []rune) int {
	n := 0
	for _, r := range rs {
		n += max(utf16.RuneLen(r), 1)
	}
	return n
}
