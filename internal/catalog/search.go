package catalog

import (
	"context"
	"strings"
	"unicode"
)

// Search runs a full-text query over the catalog (title/author/series/narrator,
// and the genres and tags since migration 0049) restricted to the caller's access scopes (per-library share path rules). It
// uses FTS5 so it stays fast at thousands of books; results are ranked by FTS
// relevance.
func (c *Catalog) Search(ctx context.Context, query string, scopes []Scope, limit int) ([]Book, error) {
	match := buildMatchQuery(query)
	if match == "" || len(scopes) == 0 {
		return nil, nil
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}

	// scopesFilterSQL, not an arm per scope here: past about a thousand scopes
	// those arms pass SQLite's expression depth and the statement is refused.
	filter, fargs := scopesFilterSQL("b.library_id", "b.rel_path", scopes)
	// Over-fetch ranked rows so de-dup can still return up to `limit` distinct books.
	args := append(append([]any{match}, fargs...), dedupFetch(limit))

	q := `SELECT ` + prefixCols("b.") + dedupCols + `
		FROM books_fts f
		JOIN books b ON b.id = f.rowid` + dedupJoins + `
		WHERE l.kind='books' AND books_fts MATCH ? AND ` + filter + `
		ORDER BY rank LIMIT ?`
	rows, err := c.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cands []candidate
	for rows.Next() {
		cand, err := scanCandidate(ctx, rows, len(cands))
		if err != nil {
			return nil, err
		}
		cands = append(cands, cand)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return dedupBooks(cands, limit), nil
}

// prefixCols is a Book's columns for a books table named or aliased p ("b."):
// bookBaseCols, each prefixed, then the work id (workIDExpr) as work_id and the
// cleared number (unnumberedExpr) as series_unnumbered.
func prefixCols(p string) string {
	cols := strings.Split(bookBaseCols, ",")
	for i, c := range cols {
		cols[i] = p + strings.TrimSpace(c)
	}
	t := strings.TrimSuffix(p, ".")
	return strings.Join(cols, ", ") + ", " + workIDExpr(t) + " AS work_id, " + unnumberedExpr(t) + " AS series_unnumbered"
}

// buildMatchQuery turns free user input into a safe FTS5 prefix query. Each
// token becomes a prefix match ("foo*") and tokens are ANDed, which gives
// type-ahead behavior without exposing FTS5 operator syntax to the user.
//
// Tokens are split on anything that is not a letter or digit in ANY script, so
// non-Latin titles (Cyrillic, CJK, accented Latin) search correctly - the FTS5
// unicode61 tokenizer indexed them, and splitting on ASCII-only ranges would
// discard every non-ASCII rune and return no results. A token only ever contains
// letters/digits, so it can never carry an embedded quote or FTS operator, which
// keeps the quoted-prefix construction injection-safe.
//
// A token with Chinese or Japanese characters, which the index holds a
// character a token (ftsText), becomes a phrase of them, its last a prefix:
// 吾輩 is "吾 輩"*, so it still finds 吾輩は猫である, and 猫 finds it too.
func buildMatchQuery(input string) string {
	fields := strings.FieldsFunc(input, func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsDigit(r))
	})
	var terms []string
	for _, f := range fields {
		if len(f) == 0 {
			continue
		}
		terms = append(terms, `"`+ftsText(f)+`"*`)
	}
	return strings.Join(terms, " AND ")
}
