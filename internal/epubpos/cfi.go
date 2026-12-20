package epubpos

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// cfi is a parsed CFI collapsed to one point: its spine item (0-based), its
// steps from the item's document element, and the offset of its last step
// (-1 when absent).
type cfi struct {
	spineIdx int
	steps    []int
	offset   int
}

// splitCFI is s's package path (before the "!") and its content path, a range
// collapsed to its start (the parent path and the start's).
func splitCFI(s string) (pkg, content string, err error) {
	if err := checkLength(s); err != nil {
		return "", "", err
	}
	inner, ok := strings.CutPrefix(s, "epubcfi(")
	if inner, ok2 := strings.CutSuffix(inner, ")"); ok && ok2 {
		switch parts := splitTop(inner, ','); len(parts) {
		case 1:
			s = inner
		case 3:
			s = parts[0] + parts[1]
		default:
			return "", "", fmt.Errorf("%w: a bad range in %q", ErrUnresolved, s)
		}
		if halves := splitTop(s, '!'); len(halves) == 2 {
			return halves[0], halves[1], nil
		}
	}
	return "", "", fmt.Errorf("%w: not an epubcfi(.../N!...) of one indirection: %q", ErrUnresolved, s)
}

// splitTop splits s at each sep outside a [...] assertion (where ^ escapes the
// next character).
func splitTop(s string, sep byte) []string {
	var out []string
	start, inBrackets := 0, false
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '^':
			i++
		case c == '[':
			inBrackets = true
		case c == ']':
			inBrackets = false
		case c == sep && !inBrackets:
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}

// parsePath reads a CFI path: /N steps, each with an optional [assertion]
// (skipped), the last with an optional :offset (its assertion, a side bias,
// and a temporal or spatial offset after it skipped too). Steps are positive.
func parsePath(p string) (steps []int, offset int, err error) {
	bad := func(why string) ([]int, int, error) {
		return nil, 0, fmt.Errorf("%w: %s in CFI path %q", ErrUnresolved, why, p)
	}
	offset = -1
	for i := 0; i < len(p); {
		var n int
		switch p[i] {
		case '/':
			if offset >= 0 {
				return bad("a step after the offset")
			}
			if n, i, err = number(p, i+1); err != nil || n < 1 {
				return bad("a bad step")
			}
			if len(steps) == maxSteps {
				return nil, 0, fmt.Errorf("%w: over %d steps", ErrTooLarge, maxSteps)
			}
			steps = append(steps, n)
		case ':':
			if offset >= 0 || len(steps) == 0 {
				return bad("a misplaced offset")
			}
			if offset, i, err = number(p, i+1); err != nil {
				return bad("a bad offset")
			}
			if i, err = skipAssertion(p, i); err != nil {
				return bad("an unterminated assertion")
			}
			if i < len(p) && (p[i] == '~' || p[i] == '@') {
				i = len(p) // a temporal or spatial offset: no place in text
			}
			if i != len(p) {
				return bad("text after the offset")
			}
			continue
		default:
			return bad("an unexpected character")
		}
		if i, err = skipAssertion(p, i); err != nil {
			return bad("an unterminated assertion")
		}
	}
	return steps, offset, nil
}

// number is the decimal number at p[i:] and the index after it.
func number(p string, i int) (int, int, error) {
	j := i
	for j < len(p) && p[j] >= '0' && p[j] <= '9' {
		j++
	}
	n, err := strconv.Atoi(p[i:j])
	return n, j, err
}

// skipAssertion is the index after a [...] assertion at p[i:] (i when there is
// none there).
func skipAssertion(p string, i int) (int, error) {
	if i >= len(p) || p[i] != '[' {
		return i, nil
	}
	for j := i + 1; j < len(p); j++ {
		switch p[j] {
		case '^':
			j++
		case ']':
			return j + 1, nil
		}
	}
	return 0, fmt.Errorf("%w: an unterminated assertion", ErrUnresolved)
}

// spineOf is the spine item (0-based) a CFI's package path names: the spine's
// own step, then the itemref's. ErrUnresolved for one outside the spine.
func (b *Book) spineOf(pkg string) (int, error) {
	steps, off, err := parsePath(pkg)
	if err != nil {
		return 0, err
	}
	if off >= 0 || len(steps) != 2 || steps[0] != b.spineStep || steps[1]%2 != 0 {
		return 0, fmt.Errorf("%w: a package path %q that names no itemref", ErrUnresolved, pkg)
	}
	idx := steps[1]/2 - 1
	if idx >= len(b.spine) {
		return 0, fmt.Errorf("%w: spine item %d of %d", ErrUnresolved, idx+1, len(b.spine))
	}
	return idx, nil
}

// cfiSpine is the spine item (0-based) the CFI s names, whatever its content
// path holds.
func (b *Book) cfiSpine(s string) (int, error) {
	pkg, _, err := splitCFI(s)
	if err != nil {
		return 0, err
	}
	return b.spineOf(pkg)
}

// CFIBefore reports whether CFI a is a place before CFI b in the same spine
// item, by the CFIs alone (no book opened): the order of their steps, then of
// their offsets, an element before what it holds. False for two spine items,
// and for a CFI that can't be read.
func CFIBefore(a, b string) bool {
	itemA, stepsA, offA, errA := cfiPaths(a)
	itemB, stepsB, offB, errB := cfiPaths(b)
	if errA != nil || errB != nil || !slices.Equal(itemA, itemB) {
		return false
	}
	if c := slices.Compare(stepsA, stepsB); c != 0 {
		return c < 0
	}
	return max(offA, 0) < max(offB, 0)
}

// cfiPaths is the CFI s's package steps, its content steps and its offset (-1
// for none), read without a book.
func cfiPaths(s string) (item, steps []int, offset int, err error) {
	pkg, content, err := splitCFI(s)
	if err != nil {
		return nil, nil, 0, err
	}
	if item, _, err = parsePath(pkg); err != nil {
		return nil, nil, 0, err
	}
	steps, offset, err = parsePath(content)
	return item, steps, offset, err
}

// parseCFI reads the CFI s, collapsed to one point.
func (b *Book) parseCFI(s string) (*cfi, error) {
	pkg, content, err := splitCFI(s)
	if err != nil {
		return nil, err
	}
	c := &cfi{}
	if c.spineIdx, err = b.spineOf(pkg); err != nil {
		return nil, err
	}
	if c.steps, c.offset, err = parsePath(content); err != nil {
		return nil, err
	}
	if len(c.steps) == 0 {
		return nil, fmt.Errorf("%w: no content steps in %q", ErrUnresolved, s)
	}
	return c, nil
}

// maxAssertion bounds the itemref id cfiOf writes as an assertion: a longer
// one is left out (an assertion only confirms the step), so a CFI written
// stays within maxPosition, which a reading place's save requires.
const maxAssertion = 256

// cfiEscape is s with each character an EPUB CFI escapes (^ [ ] ( ) , ; =)
// after a circumflex, so an id holding one reads back as one assertion.
func cfiEscape(s string) string {
	if !strings.ContainsAny(s, "^[](),;=") {
		return s
	}
	var sb strings.Builder
	for _, r := range s {
		if strings.ContainsRune("^[](),;=", r) {
			sb.WriteByte('^')
		}
		sb.WriteRune(r)
	}
	return sb.String()
}

// cfiOf writes the CFI of pt in spine item spineIdx, as foliate-js does: the
// itemref's id asserted when it has one (escaped; left out past
// maxAssertion), no other assertion.
func (b *Book) cfiOf(spineIdx int, pt point) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "epubcfi(/%d/%d", b.spineStep, 2*(spineIdx+1))
	if id := b.spineIDs[spineIdx]; id != "" && len(id) <= maxAssertion {
		sb.WriteString("[" + cfiEscape(id) + "]")
	}
	sb.WriteString("!")
	target, rawOff := pt.n, 0
	if target.elem {
		if kids := creChildren(target); pt.offset > 0 && pt.offset < len(kids) {
			target = kids[pt.offset] // an element point inside: its child's start
		}
	} else {
		_, rawAt := collapse(target.text)
		rawOff = utf16Len([]rune(target.text)[:rawAt[pt.offset]])
	}
	steps, base := cfiSteps(target)
	for _, s := range steps {
		fmt.Fprintf(&sb, "/%d", s)
	}
	if !target.elem {
		fmt.Fprintf(&sb, ":%d", base+rawOff)
	}
	sb.WriteString(")")
	return sb.String()
}

// cfiSteps is the CFI path from the document element down to n (an element or
// a text node in its chunk), and, for a text node, the UTF-16 length of the
// text nodes before it in its chunk (the base its offset adds to).
func cfiSteps(n *node) (steps []int, chunkBase int) {
	for p := n; p.parent != nil && p.parent.name != "#document"; p = p.parent {
		elemCount, idx, base, prevText := 0, 0, 0, false
		for _, c := range p.parent.children {
			if c.elem {
				elemCount++
				prevText = false
				if c == p {
					idx = 2 * elemCount
					break
				}
				continue
			}
			if !prevText {
				base = 0
			}
			if c == p {
				idx = 2*elemCount + 1
				if p == n {
					chunkBase = base
				}
				break
			}
			base += utf16Len([]rune(c.text))
			prevText = true
		}
		steps = append(steps, idx)
	}
	for i, j := 0, len(steps)-1; i < j; i, j = i+1, j-1 {
		steps[i], steps[j] = steps[j], steps[i]
	}
	return steps, chunkBase
}

// ToCFI converts a KOReader XPointer to the exact EPUB CFI of the same place,
// or ErrUnresolved.
func (b *Book) ToCFI(xpointer string) (string, error) {
	xp, err := parseXPointer(xpointer)
	if err != nil {
		return "", err
	}
	spineIdx, pt, err := b.resolve(xp)
	if err != nil {
		return "", err
	}
	return b.cfiOf(spineIdx, pt), nil
}

// SpineStartCFI returns the CFI of the start of the spine item the XPointer's
// DocFragment[n] names, for an XPointer that does not resolve exactly.
// ErrUnresolved for an XPointer outside the spine or not one at all.
func (b *Book) SpineStartCFI(xpointer string) (string, error) {
	frag, err := fragOf(xpointer)
	if err != nil {
		return "", err
	}
	body, err := b.body(frag - 1)
	if err != nil {
		return "", err
	}
	return b.cfiOf(frag-1, point{firstElement(body), 0}), nil
}
