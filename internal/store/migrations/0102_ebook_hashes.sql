-- KOReader sync (B1): the document id KOReader keys a place on is a partial MD5
-- of the EPUB file it opened (its "binary" method, epubpos.PartialMD5). The
-- scan's post-pass hashes each book's ebook (the real one, else the EPUB the
-- Bridge made from its narration) and records it here, keyed by the BOOK's
-- path: a device holding an older copy of the file still finds the book, so a
-- replaced ebook keeps its old rows (the newest 8 a book, catalog
-- RecordEbookHash). sig is the signature (catalog.EbookSig) of the file hashed,
-- so the row whose sig is the book's ebook's now is current; source is 'ebook'
-- or 'transcript' (a narration EPUB's). Derived from the files: no FK to books
-- (it survives a rebuild), cascaded with the library, a book's rows moved with
-- the book, an orphan's pruned after 90 days. No backfill: every ebook is due,
-- so the start-up scans hash them (12 KiB read a file).
CREATE TABLE ebook_hashes (
    library_id INTEGER NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    rel_path   TEXT    NOT NULL,
    md5        TEXT    NOT NULL,
    sig        TEXT    NOT NULL,
    source     TEXT    NOT NULL,
    first_seen TEXT    NOT NULL,
    last_seen  TEXT    NOT NULL,
    PRIMARY KEY (library_id, rel_path, md5)
);
CREATE INDEX ebook_hashes_md5 ON ebook_hashes(md5);
