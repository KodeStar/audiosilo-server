package catalog

import (
	"context"
	"database/sql"
	"strings"
)

// The OPDS catalog's reads (v2.8.0 B2, server#233, api/handlers_opds.go): the
// books with an ebook a person reaches, in the lists an e-reader app browses.
// Every read here is over ebookScope, the one filter of what a feed may show:
// the caller's own scopes (CallerScopes: shares, a kid's grants, a household
// member's rule), books libraries only, and a book whose effective ebook the
// caller sees (hasEbookSQL: the narration EPUB under its gate). Authors and
// series are People's and Series' aggregates over that filter, so a name with
// no reachable ebook book is never listed and every count is of reachable ones.

// Ebook list orders (EbookQuery.Order).
const (
	// EbooksNewest is newest added first (added_at, as the recent shelf).
	EbooksNewest = "new"
	// EbooksByTitle is by title, any case.
	EbooksByTitle = "title"
	// EbooksBySeries is by series, its position in it, then title (an author's
	// books: series-less ones last).
	EbooksBySeries = "series"
	// EbooksInSeries is by the position in EbookQuery.Series (a series' books).
	EbooksInSeries = "position"
	// EbooksByRank is the search's relevance (EbookQuery.Search).
	EbooksByRank = "rank"
)

// MaxEbookPage caps EbookQuery.Limit.
const MaxEbookPage = 200

// EbookQuery is a page of the books with an ebook ctx's caller reaches in
// Scopes (CallerScopes, or one of them), optionally one author's (Author: the
// whole credit or one person it names, as /books?author=), one series' (Series:
// any spelling, its more_series members too) or a search's (Search: the
// catalog search's words, Search), in Order, Offset rows in.
type EbookQuery struct {
	Scopes []Scope
	Author string
	Series string
	Search string
	Order  string
	Offset int
	Limit  int
}

// hasEbookSQL is the condition that book t (its alias with the dot, "" for the
// bare table) has an ebook ctx's caller sees: its real one, or the narration
// EPUB while the caller sees those (NarrationEbooksVisible), as effectiveEbook
// reads it.
func hasEbookSQL(ctx context.Context, t string) string {
	if NarrationEbooksVisible(ctx) {
		return effectiveEbookPath(t) + ` != ''`
	}
	return t + `ebook_path != ''`
}

// ebookScope is the WHERE fragment (over books t, "" for the bare table) of
// the books an OPDS feed may show ctx's caller: in one of scopes (no scopes is
// no book), in a books library, with an ebook the caller sees.
func ebookScope(ctx context.Context, t string, scopes []Scope) (string, []any) {
	filter, args := scopesFilterSQL(t+"library_id", t+"rel_path", scopes)
	return t + `library_id IN (SELECT id FROM libraries WHERE kind='` + KindBooks + `') AND ` +
		hasEbookSQL(ctx, t) + ` AND ` + filter, args
}

// EbookBooks returns a page of q's books, each with its description, and
// whether more follow. Paged by offset: an e-reader app pages by number
// (OPDS's first, previous and next), and the ebook filter has no index of its
// own, so every page reads the books in scope whatever its offset.
func (c *Catalog) EbookBooks(ctx context.Context, q EbookQuery) ([]Book, bool, error) {
	if len(q.Scopes) == 0 {
		return nil, false, nil
	}
	if q.Limit <= 0 || q.Limit > MaxEbookPage {
		q.Limit = MaxEbookPage
	}
	from := `books b`
	var where []string
	var args []any
	if q.Search != "" {
		// The catalog search's words (Search), over the same index.
		match := buildMatchQuery(q.Search)
		if match == "" {
			return nil, false, nil
		}
		from = `books_fts f JOIN books b ON b.id = f.rowid`
		where, args = append(where, `books_fts MATCH ?`), append(args, match)
	}
	frag, fargs := ebookScope(ctx, "b.", q.Scopes)
	where, args = append(where, frag), append(args, fargs...)
	if q.Author != "" {
		cond, a := creditFilter("b.", "author", q.Author)
		where, args = append(where, cond), append(args, a...)
	}
	if q.Series != "" {
		cond, a := seriesFilter("b.", q.Series, true)
		where, args = append(where, cond), append(args, a...)
	}
	cols := prefixCols("b.") + `, b.description`
	byPosition := q.Order == EbooksInSeries && q.Series != ""
	var order string
	switch {
	case q.Order == EbooksNewest:
		order = `b.added_at DESC, b.id DESC`
	case q.Order == EbooksBySeries:
		order = `b.series = '', b.series COLLATE NOCASE, b.series_index, b.title COLLATE NOCASE, b.id`
	case byPosition:
		// The book's position in q.Series: its main series' index, else its
		// place in book_more_series (seriesFilter's two ways in); a book with
		// none goes last. The column's arguments come before the WHERE's.
		key := seriesKey(q.Series)
		cols += `, CASE WHEN b.series_key = ? THEN b.series_index
		           ELSE COALESCE((SELECT m.position FROM book_more_series m WHERE m.book_id = b.id AND m.series_key = ?), 0) END AS pos`
		args = append([]any{key, key}, args...)
		order = `pos <= 0, pos, b.title COLLATE NOCASE, b.id`
	case q.Order == EbooksByRank && q.Search != "":
		order = `rank, b.id`
	default: // EbooksByTitle, and an order its filter is missing for
		order = `b.title COLLATE NOCASE, b.id`
	}
	query := `SELECT ` + cols + ` FROM ` + from + ` WHERE ` + strings.Join(where, " AND ") +
		` ORDER BY ` + order + ` LIMIT ? OFFSET ?`
	args = append(args, q.Limit+1, q.Offset)
	var pos float64
	books, err := queryRows(ctx, c.db, func(rows *sql.Rows, b *Book) error {
		dest, finish := bookDest(ctx, b)
		dest = append(dest, &b.Description)
		if byPosition {
			dest = append(dest, &pos) // ordered by, never read
		}
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		finish()
		return nil
	}, query, args...)
	if err != nil {
		return nil, false, err
	}
	more := len(books) > q.Limit
	if more {
		books = books[:q.Limit]
	}
	return books, more, nil
}

// EbookAuthors is People's authors over the books with an ebook ctx's caller
// reaches in scopes (ebookScope): each person with their count of those books,
// by name; a book naming nobody is in no entry.
func (c *Catalog) EbookAuthors(ctx context.Context, scopes []Scope) ([]PersonCount, error) {
	if len(scopes) == 0 {
		return []PersonCount{}, nil
	}
	frag, args := ebookScope(ctx, "", scopes)
	agg, err := c.people(ctx, PeopleAuthors, frag, args)
	if err != nil {
		return nil, err
	}
	return agg.People, nil
}

// EbookSeries is Series' aggregate, with memberships, over the books with an
// ebook ctx's caller reaches in scopes (ebookScope), by name.
func (c *Catalog) EbookSeries(ctx context.Context, scopes []Scope) ([]SeriesCount, error) {
	if len(scopes) == 0 {
		return []SeriesCount{}, nil
	}
	frag, args := ebookScope(ctx, "", scopes)
	return c.series(ctx, frag, args, true)
}

// EbookLibrary is a library holding books with an ebook the caller reaches,
// and how many.
type EbookLibrary struct {
	ID    int64
	Name  string
	Books int
}

// EbookLibraries lists the libraries in scopes holding books with an ebook
// ctx's caller reaches (ebookScope), in the libraries' order, with their
// counts.
func (c *Catalog) EbookLibraries(ctx context.Context, scopes []Scope) ([]EbookLibrary, error) {
	if len(scopes) == 0 {
		return []EbookLibrary{}, nil
	}
	frag, args := ebookScope(ctx, "b.", scopes)
	return queryRows(ctx, c.db, func(rows *sql.Rows, l *EbookLibrary) error {
		return rows.Scan(&l.ID, &l.Name, &l.Books)
	}, `SELECT l.id, l.name, n FROM (SELECT b.library_id AS id, COUNT(*) AS n FROM books b WHERE `+frag+`
	      GROUP BY b.library_id) c JOIN libraries l ON l.id = c.id ORDER BY l.sort_order, l.name`, args...)
}
