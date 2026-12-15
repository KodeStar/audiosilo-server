package epubpos

// ToXPointer converts an EPUB CFI to the exact KOReader XPointer of the same
// place, written in the short form (no "[1]" steps), or ErrUnresolved.
func (b *Book) ToXPointer(cfi string) (string, error) {
	return "", ErrUnresolved
}

// SpineStartXPointer returns the XPointer of the start of the spine item the
// CFI names (/body/DocFragment[n]/body/<first element>.0), for a CFI that
// does not resolve exactly.
func (b *Book) SpineStartXPointer(cfi string) (string, error) {
	return "", ErrUnresolved
}
