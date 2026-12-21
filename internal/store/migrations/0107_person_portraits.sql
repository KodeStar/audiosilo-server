-- Person portraits (internal/metapeople): the community people the names in the
-- books' Author and Narrator credits are, and the fanart.tv portraits the
-- community catalogue lists for them. GET /people/portraits reads the two first
-- tables within the caller's scope, and GET /meta/portrait serves only a URL
-- meta_person_portraits holds.
--
-- DERIVED AND REBUILDABLE, NOT USER STATE: the job rebuilds every row from the
-- books and the community metadata (a daily run, and after book changes at most
-- hourly), keyed by a name or a community id rather than a book or a user, so
-- nothing moves it with a book or purges it with a user.
--
-- person_links: a credited name (names.MatchKey: NFKD without accents, case,
-- spacing and punctuation) and the one community person every book's work names
-- it as; a name two people answer to has no row. books is how many books' credits
-- named it.
CREATE TABLE person_links (
    name_key  TEXT PRIMARY KEY,
    person_id TEXT NOT NULL,
    books     INTEGER NOT NULL
) WITHOUT ROWID;
CREATE INDEX idx_person_links_person ON person_links(person_id);

-- meta_person_portraits: a linked person's portrait URL per style ('' for a style
-- the catalogue lists none in; each URL already held to model.ParsePortraitURL and
-- its style), and when the community record was last read (unix milliseconds),
-- so it is read again weekly. A person with no portrait keeps an all-'' row for
-- that clock.
CREATE TABLE meta_person_portraits (
    person_id  TEXT PRIMARY KEY,
    flat       TEXT NOT NULL DEFAULT '',
    painted    TEXT NOT NULL DEFAULT '',
    engraved   TEXT NOT NULL DEFAULT '',
    fetched_at INTEGER NOT NULL
) WITHOUT ROWID;

-- meta_work_people: a community work's people as the job last read them, its
-- authors and the narrators of its recordings (JSON {"authors":[{id,name}],
-- "narrators":[...]}; '' for a work the catalogue no longer has), and when
-- (unix milliseconds), so a work is read again weekly rather than every run.
CREATE TABLE meta_work_people (
    work_id    TEXT PRIMARY KEY,
    people     TEXT NOT NULL,
    fetched_at INTEGER NOT NULL
) WITHOUT ROWID;
