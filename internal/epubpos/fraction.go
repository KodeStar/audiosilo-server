package epubpos

// XPointerAt returns the XPointer of the text at fraction (0..1) of the
// book's text, the last fallback for a place with no resolvable position.
func (b *Book) XPointerAt(fraction float64) (string, error) {
	return "", ErrUnresolved
}
