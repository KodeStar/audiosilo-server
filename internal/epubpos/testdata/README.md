# epubpos test fixtures

From the KOReader sync spike (B0, 2026-12-14), each the book KOReader 2026.07.1 opened
and pushed places and document ids for:

- `pg11.epub` (Alice's Adventures in Wonderland), `pg84.epub` (Frankenstein) and
  `pg215.epub` (The Call of the Wild): Project Gutenberg EPUBs, downloaded from
  gutenberg.org and committed unmodified, each with the Project Gutenberg License it
  carries inside (the licence footer spine item). Public domain in the United States.
- `stress.epub`: a small EPUB the spike generated to exercise crengine's text rules
  (whitespace runs, comments splitting text nodes, a block's leading whitespace).
- `a.epub`: the spike's generated EPUB, the shape of a narration EPUB (Bridge Phase 3d).

The bytes matter: `PartialMD5` samples fixed offsets, so a changed file changes its id.
