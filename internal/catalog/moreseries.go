package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode"

	unorm "golang.org/x/text/unicode/norm"

	"github.com/kodestar/audiosilo-server/internal/metadata"
	"github.com/kodestar/audiosilo-server/pkg/match"
)

// A book's main series is the series / series_index pair every client knows. A
// book can belong to more (Guards! Guards! is Discworld #8 and Discworld: City
// Watch #1): those are the more_series field, a list of the other series with the
// book's position in each, which only an edit or a community match supplies (tags
// name one series). It is an override field like any other - provenance, revert,
// undo and clearing community values work on it unchanged - whose value is the
// list as canonical JSON ("" for none). An admin edit that makes one of the other
// series the main one swaps the two (seriesSwap, overrides.go): the old main
// series takes its place in the list.

// FieldMoreSeries is the overridable list of the other series a book belongs to.
const FieldMoreSeries = "more_series"

// SeriesRef is one series a book belongs to, with its position in it (0 = none,
// as for series_index) and, when that position is a range (an omnibus of books
// 1-3), its end (PositionEnd; 0, and omitted, when it isn't one).
type SeriesRef struct {
	Name        string  `json:"name"`
	Position    float64 `json:"position"`
	PositionEnd float64 `json:"position_end,omitempty"`
}

// SeriesAt is the series named name at a stored series_index value (index: "2",
// "1-3" for a range, "" for none; ParseSeriesPosition).
func SeriesAt(name, index string) SeriesRef {
	start, end := ParseSeriesPosition(index)
	return SeriesRef{Name: name, Position: start, PositionEnd: end}
}

// SeriesFields splits an ordered membership list into the three override inputs.
// A secondary membership keeps its name even when its position can't be stored.
func SeriesFields[S any](series []S, membership func(S) (name, position string)) (main, index, others string) {
	if len(series) == 0 {
		return "", "", ""
	}
	main, index = membership(series[0])
	more := make([]SeriesRef, 0, len(series)-1)
	for _, s := range series[1:] {
		name, position := membership(s)
		more = append(more, SeriesAt(name, CleanOverride(FieldSeriesIndex, position)))
	}
	return main, index, EncodeMoreSeries(more)
}

// last is the last position s holds in its series: a range's end, else its
// position. The next book in the series comes after it.
func (s SeriesRef) last() float64 { return max(s.Position, s.PositionEnd) }

// maxMoreSeries bounds the list: real books sit in a handful of series.
const maxMoreSeries = 20

// normalizeMoreSeries validates a more_series value (a JSON list of {name,
// position[, position_end]}) and returns its canonical form: names trimmed and
// checked like the series field, blank names dropped, each series once (the
// first spelling, seriesKey), positions from 0 to 100000, a range's end
// (position_end) as the series_index field takes one (metadata.ValidSeriesRange).
// "" for an empty list.
func normalizeMoreSeries(v string) (string, error) {
	if v == "" {
		return "", nil
	}
	var in []SeriesRef
	if err := json.Unmarshal([]byte(v), &in); err != nil {
		return "", invalid(FieldMoreSeries, "must be a list of {name, position, position_end} with numeric positions")
	}
	out := make([]SeriesRef, 0, len(in))
	seen := map[string]bool{}
	for _, s := range in {
		s.Name = blankIfInvisible(strings.TrimSpace(s.Name)) // one that shows nothing is no series (server#349)
		if err := checkText(FieldMoreSeries, s.Name, maxShortField); err != nil {
			return "", err
		}
		if s.Name == "" || seen[seriesKey(s.Name)] {
			continue
		}
		seen[seriesKey(s.Name)] = true
		if !metadata.ValidSeriesPosition(s.Position) {
			return "", invalid(FieldMoreSeries, "a position must be a number from 0 to 100000")
		}
		if s.PositionEnd != 0 && !metadata.ValidSeriesRange(s.Position, s.PositionEnd) {
			return "", invalid(FieldMoreSeries, "a range must end above its start and span at most 100")
		}
		out = append(out, s)
	}
	if len(out) > maxMoreSeries {
		return "", invalid(FieldMoreSeries, "too many series")
	}
	return EncodeMoreSeries(out), nil
}

// EncodeMoreSeries is the canonical more_series value for refs ("" for none;
// encodeCanonical).
func EncodeMoreSeries(refs []SeriesRef) string { return encodeCanonical(refs) }

// ParseMoreSeries reads a stored more_series value (canonical JSON; "" or "[]"
// for none). A value it can't read names no series.
func ParseMoreSeries(v string) []SeriesRef { return parseCanonical[SeriesRef](v) }

// encodeCanonical is the canonical value of a list field (more_series, a label
// list; "" for none): its JSON without HTML escaping, so "Tom & Jerry" is
// written as the console's JSON.stringify writes it and the two compare equal.
func encodeCanonical[T any](list []T) string {
	if len(list) == 0 {
		return ""
	}
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(list) // a slice of strings or plain structs always encodes
	return strings.TrimSuffix(b.String(), "\n")
}

// parseCanonical reads a stored list field (encodeCanonical's form; "" or "[]"
// for none). A value it can't read is an empty list.
func parseCanonical[T any](v string) []T {
	if v == "" || v == "[]" {
		return nil // most books: no parse
	}
	var out []T
	_ = json.Unmarshal([]byte(v), &out)
	return out
}

// AllSeries is every series the book is in, its main one first: SeriesList, which
// the scan sets for a book in more than one, else its main series alone.
func (b *Book) AllSeries() []SeriesRef {
	if b.SeriesList != nil {
		return b.SeriesList
	}
	return SeriesList(b.mainSeries(), "")
}

// SeriesNames is the names of every series the book is in, its main one first.
func (b *Book) SeriesNames() []string {
	var names []string
	for _, s := range b.AllSeries() {
		names = append(names, s.Name)
	}
	return names
}

// mainSeries is the book's main series with its position (Name "" for none).
func (b *Book) mainSeries() SeriesRef {
	return SeriesRef{Name: b.Series, Position: b.SeriesIndex, PositionEnd: b.SeriesIndexEnd}
}

// SeriesList is every series a book belongs to: the main one (Name "" for none)
// first, then the others (more, a stored more_series value), each series once
// (seriesKey: the first spelling).
func SeriesList(main SeriesRef, more string) []SeriesRef {
	out := []SeriesRef{}
	if main.Name != "" {
		out = append(out, main)
	}
	for _, s := range ParseMoreSeries(more) {
		// A series once, however the list spells it again.
		if !slices.ContainsFunc(out, func(o SeriesRef) bool { return match.SameSeries(o.Name, s.Name) }) {
			out = append(out, s)
		}
	}
	return out
}

// One series, however its books spell it: series group, filter and order by
// seriesKey, so books tagged "He Who Fights With Monsters", "He Who Fights with
// Monsters" and "He Who Fights WIth Monsters" are one series. Spellings that
// differ by more than case, accents, punctuation or spacing stay apart: no
// article or "Series" is dropped and nothing is fuzzy, so two series never merge
// by being alike.

// seriesKey is the key a series is one series by: match.SeriesKey (the
// community rails' key, so a series and the rail named like it agree), or, for a
// name with no letter or number, the name itself (so "?!" is a series of its own,
// not one with every other such name).
func seriesKey(name string) string { return seriesKeys.get(name) }

var seriesKeys = &memo[string]{f: func(name string) string { return cmp.Or(match.SeriesKey(name), name) }}

// otherSeries is the series a book is in besides its main one (SeriesList less
// the main series): what book_more_series holds for it.
func otherSeries(series, more string) []SeriesRef {
	all := SeriesList(SeriesRef{Name: series}, more)
	if series != "" {
		all = all[1:]
	}
	return all
}

// keyOtherSeries writes book_more_series for a book: its other series by key,
// with its position in each. A series filter, ordering or next-book query finds
// a book in a series through its list by that table's index, whatever the
// spelling (refreshEffective writes books.series_key beside it).
func keyOtherSeries(ctx context.Context, tx *sql.Tx, bookID, libID int64, series, more string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM book_more_series WHERE book_id = ?`, bookID); err != nil {
		return err
	}
	return insertOtherSeries(ctx, tx, bookID, libID, series, more)
}

// insertOtherSeries adds a book's other series to book_more_series.
func insertOtherSeries(ctx context.Context, tx *sql.Tx, bookID, libID int64, series, more string) error {
	for _, s := range otherSeries(series, more) {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO book_more_series(book_id, library_id, series_key, position, position_end) VALUES(?, ?, ?, ?, ?)`,
			bookID, libID, seriesKey(s.Name), s.Position, s.PositionEnd); err != nil {
			return err
		}
	}
	return nil
}

// seriesFilter is the WHERE condition, and its args, for a filter on the series
// named name (any spelling: its seriesKey) on the books row whose columns carry
// prefix: the books whose main series it is (idx_books_series_key), and with
// memberships also those whose list names it (book_more_series), each found by
// its index in every library (the caller's library term narrows them).
func seriesFilter(prefix, name string, memberships bool) (string, []any) {
	key := seriesKey(name)
	main := `SELECT s.id FROM books s WHERE s.library_id IN (SELECT id FROM libraries) AND s.series_key = ?`
	if !memberships {
		return prefix + "id IN (" + main + ")", []any{key}
	}
	return prefix + "id IN (" + main + ` UNION ALL SELECT m.book_id FROM book_more_series m WHERE m.series_key = ?)`,
		[]any{key, key}
}

// anyOf is ss as query arguments.
func anyOf[T any](ss []T) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// SharesSeries reports whether a and b are in a series together (any spelling,
// match.SameSeries), through their main series or the more_series loaded with
// them (AllSeries).
func SharesSeries(a, b *Book) bool {
	theirs := b.AllSeries()
	for _, s := range a.AllSeries() {
		for _, t := range theirs {
			if s.Name != "" && t.Name != "" && match.SameSeries(s.Name, t.Name) {
				return true
			}
		}
	}
	return false
}

// positionIn is a book's position in the named series (0 when none, or when it
// isn't in it), the series matched by seriesKey: its first entry that is it.
func positionIn(list []SeriesRef, name string) float64 {
	for _, s := range list {
		if match.SameSeries(s.Name, name) {
			return s.Position
		}
	}
	return 0
}

// seriesOrderKeys is the series sort for a list filtered to the series name:
// by the book's position in that series (unnumbered last), then title. The key is
// a quoted literal in the expression, since a sort key binds no arguments (the
// only key built from a request value). The SQL takes a book's main series when
// it is that series, else its book_more_series row for it, as positionIn does for
// the cursor.
func seriesOrderKeys(name string) []sortKey {
	key := sqlQuote(seriesKey(name))
	pos := "(CASE WHEN b.series_key = " + key + " THEN b.series_index ELSE COALESCE((SELECT m.position " +
		"FROM book_more_series m WHERE m.book_id = b.id AND m.series_key = " + key + "), 0) END)"
	val := func(b AdminBook) float64 { return positionIn(b.SeriesList, name) }
	return []sortKey{
		lastWhen(pos+" = 0", func(b AdminBook) bool { return val(b) == 0 }),
		{expr: pos, num: true, val: func(b AdminBook) any { return val(b) }},
		keyTitle,
	}
}

// sqlQuote is s as an SQL string literal. A string holding a NUL, which ends
// SQL text early (an "unrecognized token" error: a series name of none but a
// NUL keys to itself), is its bytes as a blob cast to text, the same value.
func sqlQuote(s string) string {
	if strings.IndexByte(s, 0) >= 0 {
		return "CAST(X'" + hex.EncodeToString([]byte(s)) + "' AS TEXT)"
	}
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// ftsSeries is the full-text index's series text: every series name, a line each.
func ftsSeries(series, more string) string {
	names := []string{}
	for _, s := range SeriesList(SeriesRef{Name: series}, more) {
		names = append(names, s.Name)
	}
	return strings.Join(names, "\n")
}

// seriesKeysKey is the server_state row holding the seriesKeysVersion the stored
// keys were computed with.
const seriesKeysKey = "series_keys"

// seriesKeysVersion names what a stored key was computed with: the key's rules
// (the leading number: bump it whenever seriesKey or match.SeriesKey changes what
// a name keys to) and the Unicode tables behind them (Go's letters and numbers,
// x/text's NFKD), so a toolchain or dependency upgrade that reads a name another
// way keys every book again instead of leaving filters on stale keys.
var seriesKeysVersion = "1/" + unicode.Version + "/" + unorm.Version

// KeySeries keys the books whose stored keys are missing or out of date: once per
// database for the books indexed before series keys were stored (migration 0041
// added books.series_key and book_more_series empty), and again whenever
// seriesKeysVersion changes. Every book's main series key and other series are
// written as refreshEffective writes them. It first puts every stored more_series
// list through normalizeMoreSeries, since a list written before a series became
// one by its key can name one series twice, in two spellings, and rebuilds those
// books whole. One transaction, before the server answers (the series filters
// read only the keys), about a second per 50,000 books. It returns how many books
// it keyed; 0 while the stored keys are current (server_state seriesKeysKey).
func (c *Catalog) KeySeries(ctx context.Context) (int, error) {
	if v, err := getServerState[string](ctx, c.db, seriesKeysKey); err != nil || v == seriesKeysVersion {
		return 0, err
	}
	keyed := 0
	err := c.db.WithTx(ctx, "KeySeries", func(tx *sql.Tx) error {
		type list struct {
			lib         int64
			path, value string
		}
		lists, err := queryRows(ctx, tx, func(r *sql.Rows, l *list) error { return r.Scan(&l.lib, &l.path, &l.value) },
			`SELECT library_id, path, value FROM book_overrides WHERE field = ?`, FieldMoreSeries)
		if err != nil {
			return err
		}
		var relisted []int64
		for _, l := range lists {
			v, err := normalizeMoreSeries(l.value)
			if err != nil || v == l.value {
				continue // a list it can't read stays as stored (it names no series)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE book_overrides SET value = ? WHERE library_id = ? AND path = ? AND field = ?`,
				v, l.lib, l.path, FieldMoreSeries); err != nil {
				return err
			}
			switch id, err := bookIDByPath(ctx, tx, l.lib, l.path); {
			case err == nil:
				relisted = append(relisted, id)
			case !errors.Is(err, ErrNotFound): // an edit kept for a book not indexed now
				return err
			}
		}
		type book struct {
			id, lib           int64
			series, key, more string
		}
		books, err := queryRows(ctx, tx, func(r *sql.Rows, b *book) error {
			return r.Scan(&b.id, &b.lib, &b.series, &b.key, &b.more)
		}, `SELECT id, library_id, series, series_key, more_series FROM books`)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM book_more_series`); err != nil {
			return err
		}
		setKey, err := tx.PrepareContext(ctx, `UPDATE books SET series_key = ? WHERE id = ?`)
		if err != nil {
			return err
		}
		defer setKey.Close()
		for _, b := range books {
			if k := seriesKey(b.series); k != b.key { // a re-key leaves current keys alone
				if _, err := setKey.ExecContext(ctx, k, b.id); err != nil {
					return err
				}
			}
			if err := insertOtherSeries(ctx, tx, b.id, b.lib, b.series, b.more); err != nil {
				return err
			}
		}
		for _, id := range relisted {
			// A book whose stored scan doesn't decode is skipped and recorded,
			// never the whole re-key failed with it (refreshOrSkip).
			if _, err := refreshOrSkip(ctx, tx, id); err != nil {
				return err
			}
		}
		keyed = len(books)
		return putServerState(ctx, tx, seriesKeysKey, seriesKeysVersion, c.stamp())
	})
	return keyed, err
}
