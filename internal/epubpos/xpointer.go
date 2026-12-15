package epubpos

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The caps on a position, an XPointer's or a CFI's.
const (
	// maxPosition bounds a position's length in bytes.
	maxPosition = 2048
	// maxSteps bounds a position's steps below the spine item's body.
	maxSteps = 64
)

// xstep is one XPointer step below the body: an element name (lower case) or
// "text()", and its 1-based index among the siblings of that kind.
type xstep struct {
	name  string
	index int
}

// xpointer is a parsed XPointer: the spine item (DocFragment, 1-based), the
// steps below its body, and the offset (-1 when absent).
type xpointer struct {
	frag   int
	steps  []xstep
	offset int
}

// stepRe is one XPointer step: a name or text(), with an optional [index].
var stepRe = regexp.MustCompile(`^([A-Za-z_][\w\-:]*|text\(\))(?:\[(\d+)\])?$`)

// parseStep is one step's name (lower case) and index (1 when omitted).
func parseStep(s string) (string, int, error) {
	m := stepRe.FindStringSubmatch(s)
	if m == nil {
		return "", 0, fmt.Errorf("%w: a bad step %q", ErrUnresolved, s)
	}
	idx := 1
	if m[2] != "" {
		n, err := strconv.Atoi(m[2])
		if err != nil || n < 1 {
			return "", 0, fmt.Errorf("%w: a bad index in %q", ErrUnresolved, s)
		}
		idx = n
	}
	return strings.ToLower(m[1]), idx, nil
}

// checkLength is ErrTooLarge for a position over maxPosition bytes.
func checkLength(s string) error {
	if len(s) > maxPosition {
		return fmt.Errorf("%w: a position of %d bytes", ErrTooLarge, len(s))
	}
	return nil
}

// fragOf is the DocFragment (1-based) of the XPointer s, read from its first
// two steps only (/body/DocFragment[n], either [1] form): the spine item of an
// XPointer whose later steps may not resolve.
func fragOf(s string) (int, error) {
	if err := checkLength(s); err != nil {
		return 0, err
	}
	parts := strings.SplitN(strings.TrimPrefix(s, "/"), "/", 3)
	if !strings.HasPrefix(s, "/") || len(parts) < 2 {
		return 0, fmt.Errorf("%w: not a /body/DocFragment[n] XPointer", ErrUnresolved)
	}
	if name, idx, err := parseStep(parts[0]); err != nil || name != "body" || idx != 1 {
		return 0, fmt.Errorf("%w: not a /body/DocFragment[n] XPointer", ErrUnresolved)
	}
	frag := parts[1]
	if len(parts) == 2 { // "/body/DocFragment[n].0"
		frag, _, _ = strings.Cut(frag, ".")
	}
	name, idx, err := parseStep(frag)
	if err != nil || name != "docfragment" {
		return 0, fmt.Errorf("%w: not a /body/DocFragment[n] XPointer", ErrUnresolved)
	}
	return idx, nil
}

// parseXPointer reads an XPointer in either form (the short one, [1] omitted
// for a unique name, or the long one newer crengine writes, /body[1]/...).
func parseXPointer(s string) (*xpointer, error) {
	frag, err := fragOf(s)
	if err != nil {
		return nil, err
	}
	xp := &xpointer{frag: frag, offset: -1}
	if i := strings.LastIndexByte(s, '.'); i > strings.LastIndexByte(s, '/') {
		off, err := strconv.Atoi(s[i+1:])
		if err != nil || off < 0 || strings.ContainsAny(s[i+1:], "+-") {
			return nil, fmt.Errorf("%w: a bad offset in %q", ErrUnresolved, s)
		}
		xp.offset, s = off, s[:i]
	}
	parts := strings.Split(strings.TrimPrefix(s, "/"), "/")
	if len(parts) < 3 {
		return nil, fmt.Errorf("%w: no body below DocFragment in %q", ErrUnresolved, s)
	}
	if len(parts)-3 > maxSteps {
		return nil, fmt.Errorf("%w: over %d steps", ErrTooLarge, maxSteps)
	}
	if name, idx, err := parseStep(parts[2]); err != nil || name != "body" || idx != 1 {
		return nil, fmt.Errorf("%w: no body below DocFragment in %q", ErrUnresolved, s)
	}
	for _, p := range parts[3:] {
		name, idx, err := parseStep(p)
		if err != nil {
			return nil, err
		}
		xp.steps = append(xp.steps, xstep{name, idx})
	}
	return xp, nil
}

// point is a place in a spine item: in a text node (offset in crengine's
// collapsed text) or an element (offset an index into creChildren).
type point struct {
	n      *node
	offset int
}

// resolve finds xp's place in its spine item, by crengine's view of the
// children (creChildren). ErrUnresolved for a step not there or an offset past
// the node's end.
func (b *Book) resolve(xp *xpointer) (int, point, error) {
	spineIdx := xp.frag - 1
	cur, err := b.body(spineIdx)
	if err != nil {
		return 0, point{}, err
	}
	for _, st := range xp.steps {
		count := 0
		var found *node
		for _, c := range creChildren(cur) {
			if (st.name == "text()" && !c.elem) || (c.elem && c.name == st.name) {
				if count++; count == st.index {
					found = c
					break
				}
			}
		}
		if found == nil {
			return 0, point{}, fmt.Errorf("%w: no %s[%d] in <%s>", ErrUnresolved, st.name, st.index, cur.name)
		}
		cur = found
	}
	off := max(xp.offset, 0)
	size := len(creChildren(cur))
	if !cur.elem {
		cre, _ := collapse(cur.text)
		size = len(cre)
	}
	if off > size {
		return 0, point{}, fmt.Errorf("%w: offset %d past %d", ErrUnresolved, off, size)
	}
	return spineIdx, point{cur, off}, nil
}

// xpointerOf writes the short-form XPointer of offset off in n (a text node:
// collapsed characters; an element: its children) in spine item spineIdx,
// whose body is body. A whitespace text node crengine dropped is its parent's
// start. ErrUnresolved for a node outside the body.
func xpointerOf(spineIdx int, body, n *node, off int) (string, error) {
	if !n.elem && n.parent != nil && !slices.Contains(creChildren(n.parent), n) {
		n, off = n.parent, 0
	}
	var segs []string
	for c := n; c != body; c = c.parent {
		par := c.parent
		if par == nil {
			return "", fmt.Errorf("%w: a place outside the body", ErrUnresolved)
		}
		idx, total := 0, 0
		for _, s := range creChildren(par) {
			if (!c.elem && !s.elem) || (c.elem && s.elem && s.name == c.name) {
				total++
				if s == c {
					idx = total
				}
			}
		}
		name := c.name
		if !c.elem {
			name = "text()"
		}
		if total > 1 {
			name += "[" + strconv.Itoa(idx) + "]"
		}
		segs = append(segs, name)
	}
	slices.Reverse(segs)
	var sb strings.Builder
	fmt.Fprintf(&sb, "/body/DocFragment[%d]/body", spineIdx+1)
	for _, s := range segs {
		sb.WriteString("/" + s)
	}
	fmt.Fprintf(&sb, ".%d", off)
	return sb.String(), nil
}

// firstElement is body's first element child as crengine sees it, else body.
func firstElement(body *node) *node {
	for _, c := range creChildren(body) {
		if c.elem {
			return c
		}
	}
	return body
}

// ToXPointer converts an EPUB CFI to the exact KOReader XPointer of the same
// place, written in the short form (no "[1]" steps), or ErrUnresolved.
func (b *Book) ToXPointer(cfi string) (string, error) {
	c, err := b.parseCFI(cfi)
	if err != nil {
		return "", err
	}
	root, err := b.doc(c.spineIdx)
	if err != nil {
		return "", err
	}
	body, err := b.body(c.spineIdx)
	if err != nil {
		return "", err
	}
	cur := root
	for i, st := range c.steps {
		if st%2 == 0 {
			es := elems(cur)
			if k := st / 2; k >= 1 && k <= len(es) {
				cur = es[k-1]
				continue
			}
			return "", fmt.Errorf("%w: CFI step /%d past <%s>'s children", ErrUnresolved, st, cur.name)
		}
		if i != len(c.steps)-1 {
			return "", fmt.Errorf("%w: a text step that isn't the last", ErrUnresolved)
		}
		n, rawOff, err := chunkPoint(cur, st, max(c.offset, 0))
		if err != nil {
			return "", err
		}
		return xpointerOf(c.spineIdx, body, n, collapsedOffset(n.text, rawOff))
	}
	return xpointerOf(c.spineIdx, body, cur, 0)
}

// chunkPoint is the text node of el's odd CFI step st (the text between its
// (st-1)/2-th and next element child, one chunk however many text nodes a
// comment split it into) holding UTF-16 offset off of the chunk, and the
// offset within that node. ErrUnresolved for an empty chunk or an offset past
// its end.
func chunkPoint(el *node, st, off int) (*node, int, error) {
	before := (st - 1) / 2
	var chunk []*node
	ec := 0
	for _, c := range el.children {
		if c.elem {
			if ec++; ec > before {
				break
			}
			continue
		}
		if ec == before {
			chunk = append(chunk, c)
		}
	}
	for _, c := range chunk {
		l := utf16Len([]rune(c.text))
		if off <= l {
			return c, off, nil
		}
		off -= l
	}
	return nil, 0, fmt.Errorf("%w: CFI text step /%d has no offset %d", ErrUnresolved, st, off)
}

// collapsedOffset is the crengine offset of UTF-16 offset raw16 in raw text:
// inside a whitespace run, the run's one character.
func collapsedOffset(raw string, raw16 int) int {
	rs := []rune(raw)
	ru, acc := 0, 0
	for ru < len(rs) && acc < raw16 {
		acc += utf16Len(rs[ru : ru+1])
		ru++
	}
	_, rawAt := collapse(raw)
	co := 0
	for co < len(rawAt)-1 && rawAt[co+1] <= ru {
		co++
	}
	return co
}

// SpineStartXPointer returns the XPointer of the start of the spine item the
// CFI names (/body/DocFragment[n]/body/<first element>.0), for a CFI that
// does not resolve exactly. ErrUnresolved for a CFI outside the spine.
func (b *Book) SpineStartXPointer(cfi string) (string, error) {
	spineIdx, err := b.cfiSpine(cfi)
	if err != nil {
		return "", err
	}
	body, err := b.body(spineIdx)
	if err != nil {
		return "", err
	}
	return xpointerOf(spineIdx, body, firstElement(body), 0)
}
