-- Upcoming releases (server#678): the works a book holds by its title or its
-- position in a local series, beyond the work its own key names (a recorded
-- match, else upcoming_owned), as the job's classification placed it
-- (upcoming.Classify). GET /me/upcoming and the job's announcement read it,
-- beside the work keys, for "does the caller (or the server) hold a copy of
-- this work": so a work one library holds by title or position is no longer
-- listed missing through the same series in another library the caller sees.
--
-- DERIVED like the other upcoming tables (0059): rebuilt by every run from the
-- books and the community metadata, path-keyed with no FK to books (a reader
-- joins books, so a removed or moved book holds nothing), cascaded with its
-- library, written through the user-state path and read by no content cache.
CREATE TABLE upcoming_held (
    library_id INTEGER NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    series_key TEXT NOT NULL,
    path       TEXT NOT NULL,
    work_id    TEXT NOT NULL,
    PRIMARY KEY (library_id, series_key, path, work_id)
) WITHOUT ROWID;
CREATE INDEX idx_upcoming_held_work ON upcoming_held(work_id);
