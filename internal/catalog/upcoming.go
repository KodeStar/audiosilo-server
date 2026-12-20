package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
)

// Upcoming releases (Track U1, migrations 0059 and 0104): the storage of the
// background job in internal/upcoming. Every table is derived (rebuildable
// from the books and the community metadata), path-keyed with no FK to books, and written
// through the user-state path: no content cache reads any of them, but for
// upcoming_owned's rows, work_id and id_key, which every list book's work id
// reads (workIDExpr, server#241), so a new or removed row, a changed work or a
// re-keyed one moves the content generation (store.userStateTables).

// UpcomingBook is one owned book in one of its series, as the job reads the
// library: its handle and title, the series (key and spelling; both "" for a
// book in no series), its position there (a range's end, 0 for none), its identifiers and
// its recorded community match's work (book_matches, "" for none), which is
// its work whatever its identifiers say (workIDExpr's rule), with when that
// match was recorded (MatchedAt: set_at, a catalog timestamp). Several is a
// book in more than one series (a row for each), Unnumbered one whose number in
// this series, its main one, an admin cleared (Book.SeriesUnnumbered).
type UpcomingBook struct {
	Ref
	Title       string
	Author      string
	SeriesKey   string
	SeriesName  string
	Position    float64
	PositionEnd float64
	Several     bool
	Unnumbered  bool
	ASIN, ISBN  string
	MatchWorkID string
	MatchedAt   string
}

// UpcomingBooks lists every book of a books library that is in a series, once
// per series it is in (its main one and each of its more_series), and once with
// no series every book in none that has an identifier (a copy of a work holds
// it wherever it is filed), in library sort order then path. Podcast libraries
// are never read.
func (c *Catalog) UpcomingBooks(ctx context.Context) ([]UpcomingBook, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT b.library_id, b.rel_path, b.title, b.author, b.series, b.series_index,
		       b.series_index_end, b.more_series, `+unnumberedExpr("b")+`, b.asin, b.isbn,
		       COALESCE(`+matchWorkIDExpr("b")+`, ''),
		       COALESCE((SELECT ma.set_at FROM book_matches ma WHERE ma.library_id = b.library_id AND ma.path = b.rel_path), '')
		  FROM books b JOIN libraries l ON l.id = b.library_id
		 WHERE l.kind = 'books' AND (b.series <> '' OR b.more_series <> '[]' OR b.asin <> '' OR b.isbn <> '')
		 ORDER BY l.sort_order, l.name, l.id, b.rel_path`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UpcomingBook
	for rows.Next() {
		var ref Ref
		var title, author, series, more, asin, isbn, matched, matchedAt string
		var idx, end float64
		var unnumbered bool
		if err := rows.Scan(&ref.LibraryID, &ref.Path, &title, &author, &series, &idx, &end, &more, &unnumbered, &asin, &isbn, &matched, &matchedAt); err != nil {
			return nil, err
		}
		n := len(out)
		for _, s := range SeriesList(SeriesRef{Name: series, Position: idx, PositionEnd: end}, more) {
			key := seriesKey(s.Name)
			if strings.TrimSpace(s.Name) == "" || key == "" {
				continue
			}
			out = append(out, UpcomingBook{Ref: ref, Title: title, Author: author, SeriesKey: key, SeriesName: s.Name,
				Position: s.Position, PositionEnd: s.PositionEnd, Unnumbered: unnumbered && s.Name == series, ASIN: asin, ISBN: isbn,
				MatchWorkID: matched, MatchedAt: matchedAt})
		}
		if rows := out[n:]; len(rows) > 1 {
			for i := range rows {
				rows[i].Several = true
			}
		}
		if len(out) == n && (asin != "" || isbn != "") {
			out = append(out, UpcomingBook{Ref: ref, Title: title, Author: author, ASIN: asin, ISBN: isbn, MatchWorkID: matched, MatchedAt: matchedAt})
		}
	}
	return out, rows.Err()
}

// UpcomingOwned is an owned book's resolved community work: IDKey is the
// identifiers it was resolved by, WorkID "" when they have no community match.
type UpcomingOwned struct {
	Ref
	IDKey     string
	WorkID    string
	CheckedAt string
}

// UpcomingOwnedAll returns every stored resolution, by book.
func (c *Catalog) UpcomingOwnedAll(ctx context.Context) (map[Ref]UpcomingOwned, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT library_id, path, id_key, work_id, checked_at FROM upcoming_owned`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[Ref]UpcomingOwned{}
	for rows.Next() {
		var o UpcomingOwned
		if err := rows.Scan(&o.LibraryID, &o.Path, &o.IDKey, &o.WorkID, &o.CheckedAt); err != nil {
			return nil, err
		}
		out[o.Ref] = o
	}
	return out, rows.Err()
}

// SaveUpcomingOwned stores resolutions (each replacing the book's) and drops
// those of drop (books gone from the index, or whose identifiers went).
func (c *Catalog) SaveUpcomingOwned(ctx context.Context, owned []UpcomingOwned, drop []Ref) error {
	if len(owned) == 0 && len(drop) == 0 {
		return nil
	}
	return c.db.WithUserStateTx(ctx, "SaveUpcomingOwned", func(tx *sql.Tx) error {
		for _, o := range owned {
			if _, err := tx.ExecContext(ctx, `INSERT INTO upcoming_owned(library_id, path, id_key, work_id, checked_at)
				VALUES(?, ?, ?, ?, ?)
				ON CONFLICT(library_id, path) DO UPDATE SET id_key = excluded.id_key,
				  work_id = excluded.work_id, checked_at = excluded.checked_at`,
				o.LibraryID, o.Path, o.IDKey, o.WorkID, o.CheckedAt); err != nil {
				return err
			}
		}
		for _, ref := range drop {
			if _, err := tx.ExecContext(ctx, `DELETE FROM upcoming_owned WHERE library_id = ? AND path = ?`,
				ref.LibraryID, ref.Path); err != nil {
				return err
			}
		}
		return nil
	})
}

// UpcomingSeries is a local series (library, folded key) resolved to one
// community series (SeriesID "" records that none was found). Name is the
// local spelling, Books the series' book count when it was resolved.
type UpcomingSeries struct {
	LibraryID  int64
	SeriesKey  string
	SeriesID   string
	Name       string
	Books      int
	ResolvedAt string
	Classified bool
}

// UpcomingSeriesAll returns every resolved local series.
func (c *Catalog) UpcomingSeriesAll(ctx context.Context) ([]UpcomingSeries, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT library_id, series_key, series_id, name, books, resolved_at,
		       classified_at IS NOT NULL
		  FROM upcoming_series ORDER BY library_id, series_key, series_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UpcomingSeries
	for rows.Next() {
		var s UpcomingSeries
		if err := rows.Scan(&s.LibraryID, &s.SeriesKey, &s.SeriesID, &s.Name, &s.Books, &s.ResolvedAt, &s.Classified); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// SetUpcomingSeries replaces a local series' community series with ids (none:
// a row recording that none was found). A series that keeps an id keeps its
// classified mark; its items for an id it no longer has are dropped.
func (c *Catalog) SetUpcomingSeries(ctx context.Context, libraryID int64, key, name string, books int, ids []string, at string) error {
	if len(ids) == 0 {
		ids = []string{""}
	}
	return c.db.WithUserStateTx(ctx, "SetUpcomingSeries", func(tx *sql.Tx) error {
		args := append([]any{libraryID, key}, anyOf(ids)...)
		in := placeholders(len(ids))
		for _, del := range []string{
			`DELETE FROM upcoming_series WHERE library_id = ? AND series_key = ? AND series_id NOT IN (` + in + `)`,
			`DELETE FROM upcoming_items WHERE library_id = ? AND series_key = ? AND series_id NOT IN (` + in + `)`,
		} {
			if _, err := tx.ExecContext(ctx, del, args...); err != nil {
				return err
			}
		}
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `INSERT INTO upcoming_series(library_id, series_key, series_id, name, books, resolved_at)
				VALUES(?, ?, ?, ?, ?, ?)
				ON CONFLICT(library_id, series_key, series_id) DO UPDATE SET name = excluded.name,
				  books = excluded.books, resolved_at = excluded.resolved_at`,
				libraryID, key, id, name, books, at); err != nil {
				return err
			}
		}
		return nil
	})
}

// setMatchedSeriesDue makes the upcoming job resolve again, at its next run,
// the local series (their stored keys: books.series_key, book_more_series) of
// each indexed book of pick with a recorded match, in tx (clearCommunity's,
// before it removes the matches; writeAnchor's, before it replaces one): their
// rows' resolved_at is emptied, which reads as never resolved. The job's due
// rule compares a match's set_at with resolved_at, and an unlink leaves no
// match to compare, nor a re-match to the work the book's identifiers resolved
// to, which the job reads as standing in for nothing. A match naming the
// work its book's identifiers resolved to (upcoming_owned) stood in for
// nothing, so its going changes no series (the job's own rule when a match is
// set): a library's Clear matches over tagged books sets none due. The
// series' items stay until that run. With except (writeAnchor's new work),
// only a match naming another work counts: a re-match to the same work
// changes nothing.
func setMatchedSeriesDue(ctx context.Context, tx *sql.Tx, pick clearPick, except string) error {
	// pick.where is clearPick's own SQL, never a caller's.
	matched := `SELECT library_id AS lib, path AS p, work_id AS w FROM book_matches WHERE ` + pick.where
	args := pick.args
	if except != "" {
		args = append(slices.Clip(args), except)
		matched += ` AND work_id <> ?` + strconv.Itoa(len(args))
	}
	_, err := tx.ExecContext(ctx, `WITH x AS (`+matched+`), m AS (
		  SELECT b.id, b.library_id, b.series_key FROM x JOIN books b ON b.library_id = x.lib AND b.rel_path = x.p
		   WHERE NOT EXISTS (SELECT 1 FROM upcoming_owned o WHERE o.library_id = x.lib AND o.path = x.p AND o.work_id = x.w))
		UPDATE upcoming_series SET resolved_at = ''
		 WHERE resolved_at <> '' AND (library_id, series_key) IN (
		       SELECT library_id, series_key FROM m WHERE series_key <> ''
		       UNION SELECT s.library_id, s.series_key FROM m JOIN book_more_series s ON s.book_id = m.id)`, args...)
	return err
}

// DropUpcomingSeries forgets local series (each [library id, key]) the
// library no longer holds, with their items and the works their books held.
func (c *Catalog) DropUpcomingSeries(ctx context.Context, gone []UpcomingSeries) error {
	if len(gone) == 0 {
		return nil
	}
	return c.db.WithUserStateTx(ctx, "DropUpcomingSeries", func(tx *sql.Tx) error {
		for _, s := range gone {
			for _, del := range []string{
				`DELETE FROM upcoming_series WHERE library_id = ? AND series_key = ?`,
				`DELETE FROM upcoming_items WHERE library_id = ? AND series_key = ?`,
				`DELETE FROM upcoming_held WHERE library_id = ? AND series_key = ?`,
			} {
				if _, err := tx.ExecContext(ctx, del, s.LibraryID, s.SeriesKey); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// MetaSeriesPerson is an author of a community series member.
type MetaSeriesPerson struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// MetaSeriesMember is one entry of a community series as series/{id} listed it.
type MetaSeriesMember struct {
	WorkID      string             `json:"work_id"`
	Position    string             `json:"position"`
	Title       string             `json:"title"`
	Authors     []MetaSeriesPerson `json:"authors"`
	CoverURL    string             `json:"cover_url,omitempty"`
	ReleaseDate string             `json:"release_date,omitempty"`
	AddedAt     string             `json:"added_at,omitempty"`
}

// MetaSeriesRecord is a community series as last fetched. Gone: the service
// answered 404 since GoneAt; its members are kept for a grace period.
type MetaSeriesRecord struct {
	ID        string
	Name      string
	Members   []MetaSeriesMember
	FetchedAt string
	Gone      bool
	GoneAt    string
}

// MetaSeriesAll returns every stored community series, by id.
func (c *Catalog) MetaSeriesAll(ctx context.Context) (map[string]MetaSeriesRecord, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT series_id, name, members, fetched_at, state = 'gone', COALESCE(gone_at, '')
		  FROM meta_series`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]MetaSeriesRecord{}
	for rows.Next() {
		var r MetaSeriesRecord
		var members string
		if err := rows.Scan(&r.ID, &r.Name, &members, &r.FetchedAt, &r.Gone, &r.GoneAt); err != nil {
			return nil, err
		}
		if json.Unmarshal([]byte(members), &r.Members) != nil {
			r.Members = nil // unreadable: refetched as a series with no members
		}
		out[r.ID] = r
	}
	return out, rows.Err()
}

// SeriesMembersOf returns the members of the community series the upcoming
// job found the local series named name, in one library, to be, as last fetched;
// nil when it found none, or has not looked.
func (c *Catalog) SeriesMembersOf(ctx context.Context, libraryID int64, name string) ([]MetaSeriesMember, error) {
	lists, err := queryRows(ctx, c.db, func(r *sql.Rows, v *string) error { return r.Scan(v) },
		`SELECT m.members FROM upcoming_series s JOIN meta_series m ON m.series_id = s.series_id
		  WHERE s.library_id = ? AND s.series_key = ? ORDER BY s.series_id`, libraryID, seriesKey(name))
	if err != nil {
		return nil, err
	}
	var out []MetaSeriesMember
	for _, l := range lists {
		var members []MetaSeriesMember
		if json.Unmarshal([]byte(l), &members) == nil { // unreadable: refetched, as MetaSeriesAll's
			out = append(out, members...)
		}
	}
	return out, nil
}

// SaveMetaSeries stores a series as fetched (ok again if it was gone).
func (c *Catalog) SaveMetaSeries(ctx context.Context, r MetaSeriesRecord) error {
	members, err := json.Marshal(r.Members)
	if err != nil {
		return err
	}
	if r.Members == nil {
		members = []byte("[]")
	}
	_, err = c.db.ExecUserState(ctx, `INSERT INTO meta_series(series_id, name, members, fetched_at, state, gone_at)
		VALUES(?, ?, ?, ?, 'ok', NULL)
		ON CONFLICT(series_id) DO UPDATE SET name = excluded.name, members = excluded.members,
		  fetched_at = excluded.fetched_at, state = 'ok', gone_at = NULL`,
		r.ID, r.Name, string(members), r.FetchedAt)
	return err
}

// MarkMetaSeriesGone records a 404 for id (kept from the first one: gone_at
// doesn't move), stored without members when it was never fetched. It returns
// the gone_at kept.
func (c *Catalog) MarkMetaSeriesGone(ctx context.Context, id, at string) (goneAt string, err error) {
	err = c.db.WithUserStateTx(ctx, "MarkMetaSeriesGone", func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `INSERT INTO meta_series(series_id, fetched_at, state, gone_at)
			VALUES(?, ?, 'gone', ?)
			ON CONFLICT(series_id) DO UPDATE SET fetched_at = excluded.fetched_at, state = 'gone',
			  gone_at = COALESCE(meta_series.gone_at, excluded.gone_at)
			RETURNING gone_at`, id, at, at).Scan(&goneAt)
	})
	return goneAt, err
}

// DropMetaSeries forgets community series, the local series resolved to them
// and their items: a series gone for its grace period, or no longer anyone's.
func (c *Catalog) DropMetaSeries(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return c.db.WithUserStateTx(ctx, "DropMetaSeries", func(tx *sql.Tx) error {
		in := placeholders(len(ids))
		for _, del := range []string{
			`DELETE FROM meta_series WHERE series_id IN (` + in + `)`,
			`DELETE FROM upcoming_series WHERE series_id IN (` + in + `)`,
			`DELETE FROM upcoming_items WHERE series_id IN (` + in + `)`,
		} {
			if _, err := tx.ExecContext(ctx, del, anyOf(ids)...); err != nil {
				return err
			}
		}
		return nil
	})
}

// The upcoming item kinds.
const (
	UpcomingPreorder = "preorder"
	UpcomingReleased = "released"
	UpcomingMissing  = "missing"
)

// UpcomingItem is one work a local series lacks, as of the last run: the work
// as its series lists it (title, authors, cover) and where it sits there.
type UpcomingItem struct {
	LibraryID   int64
	SeriesKey   string
	WorkID      string
	SeriesID    string
	Kind        string
	ReleaseDate string
	Position    string
	Title       string
	Authors     []MetaSeriesPerson
	CoverURL    string
	FirstSeenAt string
}

// UpcomingItemsAll returns every local series' items as the last run stored
// them (FirstSeenAt left out). An item whose authors don't decode has no Kind,
// so it never matches a fresh classification and is written again.
func (c *Catalog) UpcomingItemsAll(ctx context.Context) ([]UpcomingItem, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT library_id, series_key, work_id, series_id, kind,
		release_date, position, title, authors, cover_url FROM upcoming_items`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UpcomingItem
	for rows.Next() {
		var it UpcomingItem
		var authors string
		if err := rows.Scan(&it.LibraryID, &it.SeriesKey, &it.WorkID, &it.SeriesID, &it.Kind,
			&it.ReleaseDate, &it.Position, &it.Title, &authors, &it.CoverURL); err != nil {
			return nil, err
		}
		if json.Unmarshal([]byte(authors), &it.Authors) != nil {
			it.Kind = ""
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// ReplaceUpcomingItems makes items a local series' items: a work it had keeps
// its first_seen_at and announced_at, a new one is first seen at at, and the
// series' other items go. A released item of a work in baseline (one no series
// it was classified against before lists: a baseline, not news) is marked
// announced without being announced. The community series of read (those the
// items were worked out from) are marked classified.
func (c *Catalog) ReplaceUpcomingItems(ctx context.Context, libraryID int64, key string, items []UpcomingItem,
	baseline map[string]bool, read []string, at string) error {
	return c.db.WithUserStateTx(ctx, "ReplaceUpcomingItems", func(tx *sql.Tx) error {
		works := make([]string, 0, len(items))
		for _, it := range items {
			works = append(works, it.WorkID)
			var announced any
			if baseline[it.WorkID] && it.Kind == UpcomingReleased {
				announced = at
			}
			authors := []byte("[]")
			if len(it.Authors) > 0 {
				var err error
				if authors, err = json.Marshal(it.Authors); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO upcoming_items(library_id, series_key, work_id, series_id,
				  kind, release_date, position, title, authors, cover_url, first_seen_at, announced_at)
				VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT(library_id, series_key, work_id) DO UPDATE SET series_id = excluded.series_id,
				  kind = excluded.kind, release_date = excluded.release_date, position = excluded.position,
				  title = excluded.title, authors = excluded.authors, cover_url = excluded.cover_url,
				  announced_at = COALESCE(upcoming_items.announced_at, excluded.announced_at)`,
				libraryID, key, it.WorkID, it.SeriesID, it.Kind, it.ReleaseDate, it.Position, it.Title,
				string(authors), it.CoverURL, at, announced); err != nil {
				return err
			}
		}
		// The items no longer found (every item, when none is), and the series
		// read; the ids go in as JSON arrays.
		found, err := json.Marshal(works)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM upcoming_items WHERE library_id = ? AND series_key = ?
			AND work_id NOT IN (SELECT value FROM json_each(?))`, libraryID, key, string(found)); err != nil {
			return err
		}
		ids, err := json.Marshal(append([]string{}, read...))
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE upcoming_series SET classified_at = COALESCE(classified_at, ?)
			WHERE library_id = ? AND series_key = ? AND series_id IN (SELECT value FROM json_each(?))`,
			at, libraryID, key, string(ids))
		return err
	})
}

// UnannouncedReleases are the released items book_released hasn't told the
// admin about, with their community series' names, in library sort order then
// series and position. already holds the works announced before (through
// another series, or before the item left and came back): marked without a
// second announcement.
func (c *Catalog) UnannouncedReleases(ctx context.Context) (items []UpcomingEntry, already map[string]bool, err error) {
	rows, err := c.db.QueryContext(ctx, `SELECT i.library_id, i.series_key, i.work_id, i.series_id, i.kind,
		       i.release_date, i.position, i.title, i.first_seen_at, COALESCE(s.name, ''),
		       EXISTS (SELECT 1 FROM upcoming_announced a WHERE a.work_id = i.work_id)
		  FROM upcoming_items i JOIN libraries l ON l.id = i.library_id
		  LEFT JOIN meta_series s ON s.series_id = i.series_id
		 WHERE i.kind = 'released' AND i.announced_at IS NULL
		 ORDER BY l.sort_order, l.name, l.id, i.series_key, CAST(i.position AS REAL), i.position, i.work_id`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	already = map[string]bool{}
	for rows.Next() {
		var e UpcomingEntry
		var done bool
		if err := rows.Scan(&e.LibraryID, &e.SeriesKey, &e.WorkID, &e.SeriesID, &e.Kind, &e.ReleaseDate,
			&e.Position, &e.Title, &e.FirstSeenAt, &e.SeriesName, &done); err != nil {
			return nil, nil, err
		}
		if done {
			already[e.WorkID] = true
		}
		items = append(items, e)
	}
	return items, already, rows.Err()
}

// MarkUpcomingAnnounced marks every released item of the works handled dealt
// with, records those of announced (book_released named them) as announced, and
// forgets the announcements made before forgetBefore.
func (c *Catalog) MarkUpcomingAnnounced(ctx context.Context, handled, announced []string, at, forgetBefore string) error {
	// The works go in as one JSON array.
	works, err := json.Marshal(append([]string{}, handled...))
	if err != nil {
		return err
	}
	return c.db.WithUserStateTx(ctx, "MarkUpcomingAnnounced", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE upcoming_items SET announced_at = ?
			WHERE announced_at IS NULL AND kind = 'released' AND work_id IN (SELECT value FROM json_each(?))`,
			at, string(works)); err != nil {
			return err
		}
		for _, id := range announced {
			if _, err := tx.ExecContext(ctx, `INSERT INTO upcoming_announced(work_id, announced_at) VALUES(?, ?)
				ON CONFLICT(work_id) DO UPDATE SET announced_at = excluded.announced_at`, id, at); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM upcoming_announced WHERE announced_at < ?`, forgetBefore)
		return err
	})
}

// UpcomingOwnedWorks reports which of workIDs an indexed book of a books
// library holds: within scopes, or anywhere on the server with all. A book
// holds the work its work key names (workIDExpr, Book.WorkID): its recorded
// match first, so a book matched in the console with no ASIN or ISBN holds its
// work (server#375), else the work the job resolved while the book still has
// the identifiers it was resolved by (id_key), so a retag holds no stale work.
// It also holds the works the job's last classification placed it on by its
// title or position (upcoming_held, server#678), while it is indexed: a work
// one library holds so is not missing through another the caller sees.
func (c *Catalog) UpcomingOwnedWorks(ctx context.Context, scopes []Scope, all bool, workIDs []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(workIDs) == 0 || (!all && len(scopes) == 0) {
		return out, nil
	}
	for chunk := range slices.Chunk(workIDs, 500) {
		from, args := workBooksFrom(scopes, all, chunk)
		if err := c.collectWorkIDs(ctx, out, `SELECT DISTINCT `+workIDExpr("b")+from, args); err != nil {
			return nil, err
		}
		// Only the works no book's key already holds are looked up again.
		rest := slices.DeleteFunc(slices.Clone(chunk), func(w string) bool { return out[w] })
		if len(rest) == 0 {
			continue
		}
		held, args := heldBooksFrom(scopes, all, rest)
		if err := c.collectWorkIDs(ctx, out, `SELECT DISTINCT h.work_id`+held, args); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// heldBooksFrom is the FROM and WHERE (with their args) of the upcoming_held
// rows naming one of works whose book is indexed in a books library, within
// scopes unless all: workBooksFrom's counterpart for the works a book holds by
// title or position.
func heldBooksFrom(scopes []Scope, all bool, works []string) (string, []any) {
	q := ` FROM upcoming_held h INDEXED BY idx_upcoming_held_work
		  CROSS JOIN books b ON b.library_id = h.library_id AND b.rel_path = h.path
		  CROSS JOIN libraries l ON l.id = b.library_id
		 WHERE h.work_id IN (` + placeholders(len(works)) + `) AND l.kind = 'books'`
	args := anyOf(works)
	if !all {
		frag, fargs := scopesFilterSQL("b.library_id", "b.rel_path", scopes)
		q += ` AND ` + frag
		args = append(args, fargs...)
	}
	return q, args
}

// UpcomingHold is a work a book of a local series holds by its title or its
// position there, beyond the work its own key names (upcoming.Classify's
// held): one upcoming_held row.
type UpcomingHold struct {
	LibraryID int64
	SeriesKey string
	Path      string
	WorkID    string
}

// UpcomingHeldAll returns every stored hold, in library, series, path and
// work order.
func (c *Catalog) UpcomingHeldAll(ctx context.Context) ([]UpcomingHold, error) {
	return queryRows(ctx, c.db, func(r *sql.Rows, h *UpcomingHold) error {
		return r.Scan(&h.LibraryID, &h.SeriesKey, &h.Path, &h.WorkID)
	}, `SELECT library_id, series_key, path, work_id FROM upcoming_held
		 ORDER BY library_id, series_key, path, work_id`)
}

// ReplaceUpcomingHeld makes holds the holds of the local series of series
// (each [library id, key]), in one transaction: each one's earlier rows go,
// and holds (every one of them in one of those series) are written. A local
// series given with no hold is left with none.
func (c *Catalog) ReplaceUpcomingHeld(ctx context.Context, series []UpcomingSeries, holds []UpcomingHold) error {
	if len(series) == 0 {
		return nil
	}
	return c.db.WithUserStateTx(ctx, "ReplaceUpcomingHeld", func(tx *sql.Tx) error {
		for _, s := range series {
			if _, err := tx.ExecContext(ctx, `DELETE FROM upcoming_held WHERE library_id = ? AND series_key = ?`,
				s.LibraryID, s.SeriesKey); err != nil {
				return err
			}
		}
		for _, h := range holds {
			if _, err := tx.ExecContext(ctx, `INSERT INTO upcoming_held(library_id, series_key, path, work_id)
				VALUES(?, ?, ?, ?) ON CONFLICT DO NOTHING`, h.LibraryID, h.SeriesKey, h.Path, h.WorkID); err != nil {
				return err
			}
		}
		return nil
	})
}

// collectWorkIDs adds the work ids query q returns to out.
func (c *Catalog) collectWorkIDs(ctx context.Context, out map[string]bool, q string, args []any) error {
	rows, err := c.db.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		out[id] = true
	}
	return rows.Err()
}

// UpcomingEntry is an item as it is read back: the item, its local series'
// spelling and the name of the community series it came from.
type UpcomingEntry struct {
	UpcomingItem
	LocalName  string
	SeriesName string
}

// UpcomingFor lists the items of the local series the caller holds a book of
// within scopes (a series counts only through a book they can see, main series
// or more_series), in library sort order. Items whose community series was
// never fetched are left out.
func (c *Catalog) UpcomingFor(ctx context.Context, scopes []Scope) ([]UpcomingEntry, error) {
	return c.upcomingFor(ctx, scopes, "")
}

// UpcomingWork is UpcomingFor's first entry for work (ok false for none), read
// on its own: the entry a list keeping each work once keeps.
func (c *Catalog) UpcomingWork(ctx context.Context, scopes []Scope, work string) (UpcomingEntry, bool, error) {
	out, err := c.upcomingFor(ctx, scopes, work)
	if err != nil || len(out) == 0 {
		return UpcomingEntry{}, false, err
	}
	return out[0], true, nil
}

// upcomingFor is UpcomingFor's read, or with a work id ("" for every work) the
// first of that work's entries alone.
func (c *Catalog) upcomingFor(ctx context.Context, scopes []Scope, work string) ([]UpcomingEntry, error) {
	if len(scopes) == 0 {
		return nil, nil
	}
	frag, fargs := scopesFilterSQL("b.library_id", "b.rel_path", scopes)
	var only, limit string
	var args []any
	if work != "" {
		only, limit, args = "i.work_id = ? AND ", " LIMIT 1", []any{work}
	}
	args = slices.Concat(args, fargs, fargs)
	rows, err := c.db.QueryContext(ctx, `SELECT i.library_id, i.series_key, i.work_id, i.series_id, i.kind,
		       i.release_date, i.position, i.title, i.authors, i.cover_url, i.first_seen_at, s.name, ms.name
		  FROM upcoming_items i
		  JOIN libraries l ON l.id = i.library_id AND l.kind = 'books'
		  JOIN upcoming_series s ON s.library_id = i.library_id AND s.series_key = i.series_key
		   AND s.series_id = i.series_id
		  JOIN meta_series ms ON ms.series_id = i.series_id
		 WHERE `+only+`(EXISTS (SELECT 1 FROM books b WHERE b.library_id = i.library_id AND b.series_key = i.series_key
		                 AND `+frag+`)
		    OR EXISTS (SELECT 1 FROM book_more_series m JOIN books b ON b.id = m.book_id
		                WHERE m.library_id = i.library_id AND m.series_key = i.series_key AND `+frag+`))
		 ORDER BY l.sort_order, l.name, l.id, i.series_key, i.work_id`+limit, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UpcomingEntry
	for rows.Next() {
		var e UpcomingEntry
		var authors string
		if err := rows.Scan(&e.LibraryID, &e.SeriesKey, &e.WorkID, &e.SeriesID, &e.Kind, &e.ReleaseDate,
			&e.Position, &e.Title, &authors, &e.CoverURL, &e.FirstSeenAt, &e.LocalName, &e.SeriesName); err != nil {
			return nil, err
		}
		if json.Unmarshal([]byte(authors), &e.Authors) != nil {
			e.Authors = nil // unreadable: no authors rather than no item
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// upcomingRunKey is the job's run status row in server_state.
const upcomingRunKey = "upcoming"

// UpcomingRun is the upcoming job's run status (server_state 'upcoming'). Times
// are fixed-width UTC milliseconds, "" for never.
type UpcomingRun struct {
	LastRunAt     string `json:"last_run_at,omitempty"`
	LastSuccessAt string `json:"last_success_at,omitempty"`
	LastError     string `json:"last_error,omitempty"`
	// Failures counts the runs that failed since the last success.
	Failures  int    `json:"failures,omitempty"`
	NextRunAt string `json:"next_run_at,omitempty"`
	Series    int    `json:"series"`
	Items     int    `json:"items"`
}

// UpcomingRunState reads the job's run status (the zero value before its first run).
func (c *Catalog) UpcomingRunState(ctx context.Context) (UpcomingRun, error) {
	return getServerState[UpcomingRun](ctx, c.db, upcomingRunKey)
}

// SaveUpcomingRunState records the job's run status.
func (c *Catalog) SaveUpcomingRunState(ctx context.Context, r UpcomingRun) error {
	return putServerState(ctx, c.db, upcomingRunKey, r, c.stamp())
}

// CountUpcomingItems is how many items every local series holds in all.
func (c *Catalog) CountUpcomingItems(ctx context.Context) (int, error) {
	var n int
	err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM upcoming_items`).Scan(&n)
	return n, err
}
