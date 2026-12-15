package epubpos

// ToCFI converts a KOReader XPointer to the exact EPUB CFI of the same place,
// or ErrUnresolved.
func (b *Book) ToCFI(xpointer string) (string, error) {
	return "", ErrUnresolved
}

// SpineStartCFI returns the CFI of the start of the spine item the XPointer's
// DocFragment[n] names, for an XPointer that does not resolve exactly.
func (b *Book) SpineStartCFI(xpointer string) (string, error) {
	return "", ErrUnresolved
}
