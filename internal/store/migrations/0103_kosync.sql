-- KOReader sync (v2.8.0 B1, server#234): the kosync routes' memory of each
-- e-reader token's place in a book, a sync cache beside reading_progress (the
-- place itself, through catalog.ResolvePlace), not durable state: a lost row
-- only means the token's next push has no base (Sync v2's diverged rule, the
-- further place kept: the safe side). One row per token and book (the BOOK's
-- path, as reading_progress keys it), not carried by a move or a re-key.
--
--   document       the KOReader partial MD5 the row was last pushed or pulled for
--   device         KOReader's device name, device_id its id (raw; the
--                  reading_progress row carries it as "koreader:" + device_id)
--   progress       the XPointer KOReader pushed, verbatim, so a pull echoes
--                  KOReader's own string (no drift loop); percentage beside it
--   wrote_version  the reading_progress version this token's last push stored
--                  (0 when that push was not kept)
--   seen_version   the version the token last saw: what it pulled, or wrote
--
-- A token's rows go with it: the FK cascade when the row is deleted, and the
-- trigger below when it is revoked (its owner, End API keys, a sign-out pass
-- reaching one made on another person's device), since a token row is kept.
CREATE TABLE kosync_places (
    token_id      INTEGER NOT NULL REFERENCES tokens(id) ON DELETE CASCADE,
    library_id    INTEGER NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    rel_path      TEXT    NOT NULL,
    document      TEXT    NOT NULL,
    device        TEXT    NOT NULL,
    device_id     TEXT    NOT NULL,
    progress      TEXT    NOT NULL,
    percentage    REAL    NOT NULL,
    wrote_version INTEGER NOT NULL DEFAULT 0,
    seen_version  INTEGER NOT NULL DEFAULT 0,
    updated_at    TEXT    NOT NULL,
    PRIMARY KEY (token_id, library_id, rel_path)
);

-- A person's live reader tokens: the mint's cap count and their list.
CREATE INDEX idx_tokens_reader_user ON tokens(user_id) WHERE kind = 'reader' AND revoked = 0;

CREATE TRIGGER kosync_places_token_revoked AFTER UPDATE OF revoked ON tokens
WHEN NEW.revoked <> 0 AND NEW.kind = 'reader'
BEGIN
    DELETE FROM kosync_places WHERE token_id = NEW.id;
END;
