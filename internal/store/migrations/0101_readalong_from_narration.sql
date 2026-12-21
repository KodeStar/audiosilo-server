-- Bridge Phase 3d-1: read-along from the narration. A books library may let its
-- Bridge make a read-along for a book with no ebook of its own: the Bridge
-- writes an EPUB built from the book's transcript beside the map
-- (.audiosilo/readalong.epub, or <stem>.readalong.epub beside a single-file
-- book). The admin's switch, off by default.
ALTER TABLE libraries ADD COLUMN readalong_from_narration INTEGER NOT NULL DEFAULT 0;

-- The narration EPUB the scan found among a book's attachments (written with
-- attachments_sig): its library-relative path ('' for none), its size and its
-- signature (catalog.EbookSig, what ebook_hashed_sig is compared with while it
-- is the book's ebook). A real ebook (ebook_path) always wins: these columns
-- are read only while ebook_path is ''. Derived from the files like the rest of
-- the attachments, so rebuildable; no backfill, as no narration EPUB exists yet
-- (a book whose signature lists one is read again by the next scan, the name
-- being new to it).
ALTER TABLE books ADD COLUMN narration_ebook_path TEXT NOT NULL DEFAULT '';
ALTER TABLE books ADD COLUMN narration_ebook_size INTEGER NOT NULL DEFAULT 0;
ALTER TABLE books ADD COLUMN narration_ebook_sig TEXT NOT NULL DEFAULT '';

-- The books whose transcripts the Bridge still holds, and until when (PUT
-- /bridge/transcripts, a full replace): a hint for the read-along estimate,
-- never the truth (the Bridge's own check at the job's start is). Path-keyed,
-- no FK to the index, cascaded with the library.
CREATE TABLE bridge_transcripts (
    library_id INTEGER NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    rel_path   TEXT    NOT NULL,
    until      TEXT    NOT NULL,
    PRIMARY KEY (library_id, rel_path)
);
