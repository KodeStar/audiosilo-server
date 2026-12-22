package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/kodestar/audiosilo-server/pkg/match"
)

// The player's series lookups: the caller's books in a community series (to
// place them on its rails) and the next book of a local series (GET
// /libraries/{id}/next).

// maxSeriesBooks bounds SeriesBooks. A series rail holds tens of works, and a
// /meta envelope at most a few rails with their orderings, so this leaves room
// for every copy of every book of a long series in several libraries while
// keeping the rows one envelope's lookup returns bounded whatever the library
// holds.
const maxSeriesBooks = 1000

// InPlacementOrder sorts books into placement preference order (library sort
// order, then path): SeriesBooks' and WorkBooks' own, so books read by both
// come in the one order a single read would give them (meta.PlaceLocal's last
// tiebreak).
func (c *Catalog) InPlacementOrder(ctx context.Context, books []Book) error {
	libs, err := c.ListLibraries(ctx) // sort_order, then name: unique
	if err != nil {
		return err
	}
	rank := make(map[int64]int, len(libs))
	for i, l := range libs {
		rank[l.ID] = i
	}
	slices.SortStableFunc(books, func(a, b Book) int {
		return cmp.Or(cmp.Compare(rank[a.LibraryID], rank[b.LibraryID]), strings.Compare(a.RelPath, b.RelPath))
	})
	return nil
}

// SeriesBooks returns the books within scopes whose series matches one of names
// by its folded key (seriesKey: case, accents, punctuation and spacing
// ignored), so a local "The Expanse" is found for a community rail named "the
// Expanse!". They come in placement preference order: library sort order, then
// path. Files and chapters are not loaded (the list shape).
//
// Index-friendly queries: the books whose main series has one of the names'
// keys within scopes (idx_books_series_key), then the books in a matching series
// only through their list (seriesMembers, book_more_series), both narrowed by the
// share's paths, so a book outside the grant is never returned.
func (c *Catalog) SeriesBooks(ctx context.Context, scopes []Scope, names []string) ([]Book, error) {
	var keys []string
	for _, n := range names {
		if match.SeriesKey(n) != "" && !slices.Contains(keys, seriesKey(n)) { // a rail named by letters or numbers
			keys = append(keys, seriesKey(n))
		}
	}
	if len(keys) == 0 || len(scopes) == 0 {
		return nil, nil
	}
	frag, fargs := scopesFilterSQL("b.library_id", "b.rel_path", scopes)
	args := slices.Concat(anyOf(keys), fargs, []any{maxSeriesBooks})
	// CROSS JOIN keeps books the outer loop, so the series' books are found by
	// idx_books_series_key (library_id, series_key) and sorted, a handful of rows.
	// As a plain JOIN, a single-library scope had SQLite walk that whole library
	// by (library_id, rel_path) to get rel_path's order for free: tens of
	// milliseconds on every /meta of a large library, for a few books.
	rows, err := c.db.QueryContext(ctx, `SELECT `+prefixCols("b.")+` FROM books b
		  CROSS JOIN libraries l ON l.id = b.library_id
		 WHERE l.kind='books' AND b.series_key IN (`+placeholders(len(keys))+`) AND `+frag+`
		 ORDER BY l.sort_order, l.name, l.id, b.rel_path LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Book
	for rows.Next() {
		b, err := scanBook(ctx, rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *b)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return c.seriesMembers(ctx, scopes, keys, out)
}

// seriesMembers adds to found (in placement order) the books within scopes in a
// series keyed by one of keys only through their list (book_more_series, by its
// key index), up to maxSeriesBooks in all, keeping the order: library sort order,
// then path.
func (c *Catalog) seriesMembers(ctx context.Context, scopes []Scope, keys []string, found []Book) ([]Book, error) {
	if len(found) >= maxSeriesBooks {
		return found, nil
	}
	have := make(map[int64]bool, len(found))
	for _, b := range found {
		have[b.ID] = true
	}
	inLibs := make([]any, 0, len(scopes))
	for _, s := range scopes {
		inLibs = append(inLibs, s.LibraryID)
	}
	frag, fargs := scopesFilterSQL("b.library_id", "b.rel_path", scopes)
	listed, err := queryRows(ctx, c.db, func(r *sql.Rows, id *int64) error { return r.Scan(id) },
		`SELECT DISTINCT m.book_id FROM book_more_series m CROSS JOIN books b ON b.id = m.book_id
		 WHERE m.series_key IN (`+placeholders(len(keys))+`) AND m.library_id IN (`+placeholders(len(inLibs))+`) AND `+frag,
		slices.Concat(anyOf(keys), inLibs, fargs)...)
	if err != nil {
		return nil, err
	}
	var ids []any
	for _, id := range listed {
		if !have[id] {
			ids = append(ids, id)
		}
	}
	mainCount := len(found)
	for len(ids) > 0 { // every match (ids come unordered), then the order and the cap
		part := ids[:min(len(ids), 500)]
		ids = ids[len(part):]
		more, err := queryRows(ctx, c.db, bookRows(ctx), `SELECT `+prefixCols("b.")+` FROM books b CROSS JOIN libraries l ON l.id = b.library_id
			 WHERE l.kind='books' AND b.id IN (`+placeholders(len(part))+`) ORDER BY l.sort_order, l.name, l.id, b.rel_path`, part...)
		if err != nil {
			return nil, err
		}
		found = append(found, more...)
	}
	if len(found) == mainCount || (mainCount == 0 && len(found) <= 500) {
		return found[:min(len(found), maxSeriesBooks)], nil // one ordered list
	}
	// Two ordered lists (or several chunks): one placement order, so a more_series
	// book in an earlier library (or at an earlier path) is still preferred.
	if err := c.InPlacementOrder(ctx, found); err != nil {
		return nil, err
	}
	return found[:min(len(found), maxSeriesBooks)], nil
}

// SeriesPosition places a book by a stored series key and its numeric position.
type SeriesPosition struct {
	Key        string
	Start, End float64
}

// RailPositions reads the numbered memberships of these already scoped books.
// The main key comes with the book. Only additional memberships need a query.
func (c *Catalog) RailPositions(ctx context.Context, books []Book) (map[int64][]SeriesPosition, error) {
	out := make(map[int64][]SeriesPosition)
	var extra []int64
	for i := range books {
		b := &books[i]
		if b.SeriesKey != "" && b.SeriesIndex > 0 {
			out[b.ID] = []SeriesPosition{{b.SeriesKey, b.SeriesIndex, b.SeriesIndexEnd}}
		}
		if len(b.SeriesList) > 0 {
			extra = append(extra, b.ID)
		}
	}
	type membership struct {
		bookID int64
		SeriesPosition
	}
	err := inChunks(extra, func(in string, args []any) error {
		rows, err := queryRows(ctx, c.db, func(r *sql.Rows, m *membership) error {
			return r.Scan(&m.bookID, &m.Key, &m.Start, &m.End)
		}, `SELECT book_id, series_key, position, position_end FROM book_more_series
		      WHERE book_id IN (`+in+`) AND position > 0`, args...)
		for _, m := range rows {
			out[m.bookID] = append(out[m.bookID], m.SeriesPosition)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// TitlePlace reads where a book with no number of its own is in its one series
// from its title: start 0 for nowhere (its title states no number, it is in
// several series, or an admin cleared its number: SeriesUnnumbered), end a
// range's, else 0. The api's, over meta.BookPosition: nothing here reads titles.
// Asked only about the titles titleSaysBook keeps; nil places no book. NextInSeries
// asks it with no rows open, so there it may read the database.
type TitlePlace func(b *Book) (start, end float64)

// titleSaysBook is the SQL of whether book t's title may state a number
// (TitlePlace): every one does as "Book <n>", so a long series' other unnumbered
// books are never read for it.
func titleSaysBook(t string) string { return t + `.title LIKE '%book%'` }

// NextInSeries returns the book after book in the series it is in within one
// library and scope, list shape: every series of book.AllSeries() it has a
// position in (its own, else its title's: place, as for the books after it),
// its main series first, then its others in list order; the first
// holding a later book that doesn't step back answers with the first such book
// (nextInOneSeries, stepsBack). A later book in one series that sits at or before
// book in a series ranked above it is no step forward - in a series numbered two
// ways (Narnia's chronological main series, its publication order listed)
// following the other numbering would loop back - so that book is passed over
// and the series' next later book is judged, in position order: after The Silver
// Chair (chronological #6, publication #4) the publication order passes over The
// Horse and His Boy (chronological #3) and answers with The Last Battle. A book
// at a range of positions (an omnibus of books 1-3) is followed by the first book
// after its end, and a book inside it is no step forward. When none answers, numbered reports whether any of them holds another numbered book
// in scope - the end of a numbered series - and false means its series give no
// order to follow at all (the book unnumbered, or alone in its series). numbered
// is true whenever next is found.
func (c *Catalog) NextInSeries(ctx context.Context, libraryID int64, book *Book, scope Scope, place TitlePlace) (next *Book, numbered bool, err error) {
	all := book.AllSeries()
	for k, s := range all { // unnumbered everywhere: no order to follow, nothing asked
		if s.Position <= 0 && place != nil { // 0 in several series, whichever it has none in
			s.Position, s.PositionEnd = place(book)
		}
		if s.Position <= 0 {
			continue
		}
		next, num, err := c.nextInOneSeries(ctx, libraryID, book.RelPath, s.Name, s.last(), scope,
			func(b *Book) bool { return stepsBack(all[:k], b) }, place)
		if err != nil {
			return nil, false, err
		}
		numbered = numbered || num
		if next != nil {
			return next, true, nil
		}
	}
	return nil, numbered, nil
}

// stepsBack reports whether candidate, a later book in one of the current book's
// series, sits at or before the current book in one of earlier (the current
// book's series ranked above that one, with its positions): a series both are
// numbered in where candidate's position (a range's start) is not above the
// current book's last (a range's end: a book inside an omnibus steps back).
func stepsBack(earlier []SeriesRef, candidate *Book) bool {
	theirs := candidate.AllSeries()
	for _, s := range earlier {
		if p := positionIn(theirs, s.Name); s.Position > 0 && p > 0 && p <= s.last() {
			return true
		}
	}
	return false
}

// nextInOneSeries returns the book after the one at relPath in the series named
// series (any spelling) within one library and scope: of the books in that
// series, the one with the smallest position in it above index that skip doesn't
// report (nil skips none), list shape; a range by its start. Ties: a single
// position before a range, so an omnibus never takes the place of the book it
// starts with, then a book's own number before one only its title states, then
// the path. A book is in the series through its main series (at its series_index)
// or through an entry of its more_series (at that entry's position), so the book
// after Guards! Guards! in City Watch is found whichever way each book names City
// Watch; one with no number in its one series is where place says. When there is
// none, numbered reports whether the series holds any other book with a position
// in scope.
func (c *Catalog) nextInOneSeries(ctx context.Context, libraryID int64, relPath string, series string, index float64, scope Scope, skip func(*Book) bool, place TitlePlace) (next *Book, numbered bool, err error) {
	first, numbered, err := c.nextNumbered(ctx, libraryID, relPath, series, index, scope, skip)
	if err != nil || place == nil {
		return first.book(), numbered, err
	}
	titled, more, err := c.nextTitled(ctx, libraryID, relPath, series, index, scope, skip, place)
	if err != nil {
		return nil, false, err
	}
	if first == nil || (titled != nil && comparePlaces(*titled, *first) < 0) {
		first = titled
	}
	return first.book(), numbered || more, nil
}

// comparePlaces orders two members of a series: by position, a single one before
// a range starting there.
func comparePlaces(a, b SeriesMember) int {
	return cmp.Or(cmp.Compare(a.Position, b.Position), cmp.Compare(a.PositionEnd, b.PositionEnd))
}

// nextNumbered is nextInOneSeries among the books with a number of their own.
// One query (laterSeriesMembers): the numbered members, those above index first,
// read in that order until one passes skip or the first at or below index, which
// proves the series numbered without a later book.
func (c *Catalog) nextNumbered(ctx context.Context, libraryID int64, relPath string, series string, index float64, scope Scope, skip func(*Book) bool) (next *SeriesMember, numbered bool, err error) {
	q, args := laterSeriesMembers(libraryID, relPath, series, index, scope)
	rows, err := c.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		m, err := scanMember(ctx, rows)
		if err != nil {
			return nil, false, err
		}
		if m.Position <= index {
			return nil, true, nil // every member above index has been read
		}
		numbered = true
		if skip == nil || !skip(&m.Book) {
			return m, true, nil
		}
	}
	return nil, numbered, rows.Err()
}

// nextTitled is nextInOneSeries among the books only their titles number
// (titledSeriesMembers, each where place says).
func (c *Catalog) nextTitled(ctx context.Context, libraryID int64, relPath string, series string, index float64, scope Scope, skip func(*Book) bool, place TitlePlace) (next *SeriesMember, numbered bool, err error) {
	q, args := titledSeriesMembers(libraryID, relPath, series, scope)
	// Read whole before any is placed: place may read the database.
	members, err := queryRows(ctx, c.db, func(r *sql.Rows, m **SeriesMember) (err error) {
		*m, err = scanMember(ctx, r)
		return err
	}, q, args...)
	if err != nil {
		return nil, false, err
	}
	for _, m := range members {
		m.Position, m.PositionEnd = place(&m.Book)
		if m.Position <= 0 {
			continue
		}
		numbered = true
		if m.Position <= index || (skip != nil && skip(&m.Book)) {
			continue
		}
		if next == nil || cmp.Or(comparePlaces(*m, *next), strings.Compare(m.RelPath, next.RelPath)) < 0 {
			next = m
		}
	}
	return next, numbered, nil
}

// laterSeriesMembers is nextNumbered's query, and its args: the numbered
// members of series (numberedSeriesMembers), those above index first, each group
// by position, then a range's end (0 for none, so a single position first), then
// path. Unbounded: SQLite sorts every member before the first
// row anyway, and nextNumbered stops reading at the first book it takes.
func laterSeriesMembers(libraryID int64, relPath string, series string, index float64, scope Scope) (string, []any) {
	q, args := numberedSeriesMembers(libraryID, relPath, series, scope)
	return `SELECT ` + derivedBookCols + `, pos, pos_end FROM (` + q + `) ORDER BY pos <= ?, pos, pos_end, rel_path`, append(args, index)
}

// numberedSeriesMembers is seriesMembersQuery over the books with a position in
// the series (above 0).
func numberedSeriesMembers(libraryID int64, relPath string, series string, scope Scope) (string, []any) {
	return seriesMembersQuery(libraryID, relPath, series, scope, `b.series_index > 0`, `m.position > 0`)
}

// NumberedInSeries returns the books with a number of their own in the series named
// series (any spelling) within one library and scope, other than the one at
// relPath, by position, then a range's end, then path.
func (c *Catalog) NumberedInSeries(ctx context.Context, libraryID int64, relPath, series string, scope Scope) ([]SeriesMember, error) {
	q, args := numberedSeriesMembers(libraryID, relPath, series, scope)
	return queryRows(ctx, c.db, func(r *sql.Rows, m *SeriesMember) error {
		read, err := scanMember(ctx, r)
		if err == nil {
			*m = *read
		}
		return err
	}, `SELECT `+derivedBookCols+`, pos, pos_end FROM (`+q+`) ORDER BY pos, pos_end, rel_path`, args...)
}

// titledSeriesMembers is seriesMembersQuery over the books a title may place: in
// the series with no position, by their main series or, with none, their list.
func titledSeriesMembers(libraryID int64, relPath string, series string, scope Scope) (string, []any) {
	return seriesMembersQuery(libraryID, relPath, series, scope, `b.series_index <= 0 AND `+titleSaysBook("b"),
		`m.position <= 0 AND b.series = '' AND `+titleSaysBook("b"))
}

// seriesMembersQuery is the query, and its args, of the books in the series
// named series (any spelling: its seriesKey) within one library and scope, other
// than relPath: bookCols, then pos, their position (a range's start), and
// pos_end, a range's end (else 0). Its two branches are each found by an index:
// the books whose main series it is by idx_books_series_key (library_id,
// series_key, ...), narrowed by main (SQL over the book b), and the books in it
// only through their list by book_more_series' key index (which never holds a
// book's main series, so a list repeating it counts once), narrowed by listed
// (over that row, m, and b).
// Both are narrowed by the scope's paths, so a book outside the grant is never a
// member.
func seriesMembersQuery(libraryID int64, relPath string, series string, scope Scope, main, listed string) (string, []any) {
	frag, fargs := pathFilterSQL("b.rel_path", scope)
	key := seriesKey(series)
	q := `SELECT ` + prefixCols("b.") + `, b.series_index AS pos, b.series_index_end AS pos_end FROM books b
		 WHERE b.library_id = ? AND b.series_key = ? AND ` + main + ` AND b.rel_path <> ? AND ` + frag + `
		UNION ALL
		SELECT ` + prefixCols("b.") + `, m.position AS pos, m.position_end AS pos_end FROM book_more_series m CROSS JOIN books b ON b.id = m.book_id
		 WHERE m.series_key = ? AND m.library_id = ? AND ` + listed + ` AND b.rel_path <> ? AND ` + frag
	return q, slices.Concat(
		[]any{libraryID, key, relPath}, fargs,
		[]any{key, libraryID, relPath}, fargs)
}

// SeriesMember is a book of a series with its place in that series (a range's
// start and end, End 0 when it isn't one). RecapList is read by SeriesAround
// alone: the book's generated recaps hold a recap list.
type SeriesMember struct {
	Book
	Position    float64
	PositionEnd float64
	RecapList   bool
}

// book is the member's book, nil for none.
func (m *SeriesMember) book() *Book {
	if m == nil {
		return nil
	}
	return &m.Book
}

// scanMember reads a row of seriesMembersQuery's columns (derivedBookCols, pos,
// pos_end).
func scanMember(ctx context.Context, rows *sql.Rows) (*SeriesMember, error) {
	var m SeriesMember
	dest, finish := bookDest(ctx, &m.Book)
	if err := rows.Scan(append(dest, &m.Position, &m.PositionEnd)...); err != nil {
		return nil, err
	}
	finish()
	return &m, nil
}

// SeriesNear is a book's numbered series around it (SeriesAround): the
// series' name as the book spells it, the book's own place in it, the nearest
// members before and after it in reading order, and whether the series holds
// more beyond either bound.
type SeriesNear struct {
	Name                  string
	Position, PositionEnd float64
	Before, After         []SeriesMember
	MoreBefore, MoreAfter bool
}

// SeriesAround returns the books of book's library within scope around book in
// its series, list shape, each with RecapList (book_attachments' recaps hold a
// recap list, recapListExpr: a summary alone isn't recaps): the nearest before
// members before it and the nearest after members after it, both in reading
// order (position, then a range's end, then path; a book at book's own place
// falls before or after it by that order). The series is book's first numbered
// one (its main series when that has a position, else the first of its others
// that does), any spelling of it, and a member is any other book numbered in
// it, through its main series or its list (numberedSeriesMembers), so a book
// outside scope is never one. Nil when book has no numbered series, and for a
// scope of another library than book's (it grants none of book's library).
// The Bridge's confirmation dialog lists these with their state.
func (c *Catalog) SeriesAround(ctx context.Context, book *Book, scope Scope, before, after int) (*SeriesNear, error) {
	if scope.LibraryID != book.LibraryID {
		return nil, nil
	}
	var series *SeriesRef
	for _, s := range book.AllSeries() {
		if s.Position > 0 {
			series = &s
			break
		}
	}
	if series == nil {
		return nil, nil
	}
	near := &SeriesNear{Name: series.Name, Position: series.Position, PositionEnd: series.PositionEnd}
	q, args := numberedSeriesMembers(book.LibraryID, book.RelPath, series.Name, scope)
	side := func(cmp, order string, n int) ([]SeriesMember, bool, error) {
		// One more than asked says whether more lie beyond.
		members, err := queryRows(ctx, c.db, func(r *sql.Rows, m *SeriesMember) error {
			dest, finish := bookDest(ctx, &m.Book)
			if err := r.Scan(append(dest, &m.Position, &m.PositionEnd, &m.RecapList)...); err != nil {
				return err
			}
			finish()
			return nil
		}, `SELECT `+derivedBookCols+`, pos, pos_end, `+recapListExpr("a.recaps")+` FROM (`+q+`) m
			   LEFT JOIN book_attachments a ON a.book_id = m.id
			 WHERE (pos, pos_end, rel_path) `+cmp+` (?, ?, ?)
			 ORDER BY pos `+order+`, pos_end `+order+`, rel_path `+order+` LIMIT ?`,
			append(slices.Clone(args), series.Position, series.PositionEnd, book.RelPath, n+1)...)
		if err != nil {
			return nil, false, err
		}
		return members[:min(len(members), n)], len(members) > n, nil
	}
	var err error
	if near.Before, near.MoreBefore, err = side("<", "DESC", before); err != nil {
		return nil, err
	}
	slices.Reverse(near.Before) // the nearest were read first
	if near.After, near.MoreAfter, err = side(">", "ASC", after); err != nil {
		return nil, err
	}
	return near, nil
}
