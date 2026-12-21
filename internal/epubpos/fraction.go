package epubpos

import (
	"errors"
	"fmt"
	"math"
)

// maxBookNodes bounds the nodes XPointerAt parses over the whole spine, as
// maxBookText bounds its bytes: each item's own cap (maxNodes) would still let
// a spine of such items cost several times that.
const maxBookNodes = 4 << 20

// XPointerAt returns the XPointer of the text at fraction (0..1, clamped) of
// the book's text, the last fallback for a place with no resolvable position:
// KOReader ignores a bare percentage and opens the book at its start, so the
// fraction is made a real place. It counts crengine's collapsed text over the
// spine (a spine item that doesn't parse counts none), so it is approximate:
// KOReader's own percentage is by rendered pages. ErrTooLarge past the caps
// (maxBookText and maxBookNodes over the whole spine), ErrUnresolved for a
// book with no text.
func (b *Book) XPointerAt(fraction float64) (string, error) {
	if math.IsNaN(fraction) {
		return "", fmt.Errorf("%w: not a fraction", ErrUnresolved)
	}
	fraction = min(max(fraction, 0), 1)
	// One pass over the spine for its length, each item read then dropped, then
	// the one item holding the place parsed again.
	lens := make([]int, len(b.spine))
	total, budget, nodes := 0, int64(maxBookText), maxBookNodes
	for i, name := range b.spine {
		data, err := b.read(name, min(maxItem, budget))
		if errors.Is(err, ErrTooLarge) {
			return "", err
		}
		if err != nil {
			continue
		}
		budget -= int64(len(data))
		root, used, err := parseXMLWithin(data, min(maxNodes, nodes))
		nodes -= used
		if errors.Is(err, ErrTooLarge) {
			return "", err
		}
		if err != nil {
			continue
		}
		if body := child(root, "body"); body != nil {
			textRuns(body, func(_ *node, l int) bool { lens[i] += l; return true })
			total += lens[i]
		}
	}
	if total == 0 {
		return "", fmt.Errorf("%w: a book with no text", ErrUnresolved)
	}
	// The place is the text run holding character want, or the end of the
	// book's last run (fraction 1).
	want := int(fraction * float64(total))
	for i, l := range lens {
		if want >= l && hasTextAfter(lens, i) {
			want -= l
			continue
		}
		body, err := b.body(i)
		if err != nil {
			return "", err
		}
		var at, last *node
		lastLen := 0
		textRuns(body, func(n *node, l int) bool {
			if want < l {
				at = n
				return false
			}
			want -= l
			last, lastLen = n, l
			return true
		})
		switch {
		case at != nil:
			return xpointerOf(i, body, at, want)
		case last != nil:
			return xpointerOf(i, body, last, lastLen)
		}
		break // the item read differently the second time
	}
	return "", fmt.Errorf("%w: no text at %v", ErrUnresolved, fraction)
}

// hasTextAfter reports whether a spine item after i has text.
func hasTextAfter(lens []int, i int) bool {
	for _, l := range lens[i+1:] {
		if l > 0 {
			return true
		}
	}
	return false
}

// textRuns visits, in document order, each text node under n that crengine
// keeps and that isn't whitespace only, with its collapsed length, while
// visit says go on; it reports whether it ran to the end.
func textRuns(n *node, visit func(n *node, l int) bool) bool {
	for _, c := range creChildren(n) {
		if c.elem {
			if !textRuns(c, visit) {
				return false
			}
			continue
		}
		if emptySpace(c.text) {
			continue
		}
		cre, _ := collapse(c.text)
		if !visit(c, len(cre)) {
			return false
		}
	}
	return true
}
