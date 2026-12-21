package catalog

import (
	"database/sql/driver"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"github.com/kodestar/audiosilo-server/internal/bridge"
	"github.com/kodestar/audiosilo-server/internal/metadata"
	"github.com/kodestar/audiosilo-server/internal/names"
	"github.com/kodestar/audiosilo-server/internal/store"
)

// SQL functions the catalogue's queries call, registered once through the store
// so every connection has them, whichever SQLite library opens it. They order and filter results only: never use one
// in a migration, view, index or generated column, or a database could no longer
// be opened by a plain sqlite3 shell (or an older AudioSilo build).
func init() {
	// cover_color_current(art, color): whether a stored colour's version tag is
	// that of the art identity (storedCoverColor, a book page's own check), so a
	// legacy palette written before 0094 still counts (CoverColorsDue).
	store.RegisterFunction("cover_color_current", 2, func(args []driver.Value) (driver.Value, error) {
		_, current := storedCoverColor(sqlText(args[0]), sqlText(args[1]))
		return sqlBool(current), nil
	})
	// disc_before(a, b): whether disc folder a comes before b in the order the
	// scanner joins a split book's discs (metadata.DiscOrder: CD2 before CD10).
	store.RegisterFunction("disc_before", 2, func(args []driver.Value) (driver.Value, error) {
		return sqlBool(metadata.DiscOrder(sqlText(args[0]), sqlText(args[1])) < 0), nil
	})
	// name_sort(credit): the surname-first sort key of an Author/Narrator credit,
	// so a query orders by exactly what a keyset cursor holds (keySurname).
	store.RegisterFunction("name_sort", 1,
		func(args []driver.Value) (driver.Value, error) {
			return nameSortKey(sqlText(args[0])), nil
		})
	// credit_has(credit, name): whether name is the whole credit or exactly one
	// of the people it names (creditNames), so "Kate Reading" finds "Michael
	// Kramer, Kate Reading" (creditFilter). Exact: a spelling differing in case is
	// another name, which a merge fixes.
	store.RegisterFunction("credit_has", 2,
		func(args []driver.Value) (driver.Value, error) {
			credit, name := sqlText(args[0]), sqlText(args[1])
			return sqlBool(credit == name || slices.Contains(creditNames(credit), name)), nil
		})
	// audible_disc_parent(dest_path, template): the folder an Audible backup's
	// disc folder would join (audibleDiscParent), "" for none: the disc-folder
	// checks over saved destinations, templates and open backups.
	store.RegisterFunction("audible_disc_parent", 2, func(args []driver.Value) (driver.Value, error) {
		return audibleDiscParent(sqlText(args[0]), sqlText(args[1])), nil
	})
	// audible_dest_ok(dest_path): whether an Audible title's stored destination
	// still validates (bridge.CheckAudibleDestPath, "" the automatic one), which
	// "Back up everything" skips a title for (backupAllQueuedSQL).
	store.RegisterFunction("audible_dest_ok", 1,
		func(args []driver.Value) (driver.Value, error) {
			return sqlBool(bridge.CheckAudibleDestPath(sqlText(args[0])) == nil), nil
		})
}

// memo caches a function of a credit. A query calls these for every matching
// row, and a library holds far fewer distinct credits than books (an edit adds
// at most one). It lives as long as the process, so past maxMemo entries
// (credits edited or rescanned away pile up) it starts over rather than growing
// without bound.
type memo[V any] struct {
	m sync.Map
	n atomic.Int64
	f func(string) V
}

const maxMemo = 100_000

func (c *memo[V]) get(credit string) V {
	if v, ok := c.m.Load(credit); ok {
		return v.(V)
	}
	v := c.f(credit)
	if _, loaded := c.m.LoadOrStore(credit, v); !loaded && c.n.Add(1) > maxMemo {
		c.m.Clear()
		c.n.Store(0)
	}
	return v
}

var (
	sortKeys    = &memo[string]{f: names.SortKey}
	creditSplit = &memo[[]string]{f: splitOnce}
	matchKeys   = &memo[string]{f: names.MatchKey}
)

// splitOnce is names.Split with each name once: a credit naming someone twice
// ("Kate Reading & Kate Reading", a tag repeated on joining) is one book of
// theirs, not two.
func splitOnce(credit string) []string {
	var out []string
	for _, name := range names.Split(credit) {
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// nameSortKey is names.SortKey, memoized.
func nameSortKey(credit string) string { return sortKeys.get(credit) }

// creditNames is the people a credit names (splitOnce), memoized (callers must
// not modify the slice).
func creditNames(credit string) []string { return creditSplit.get(credit) }

// nameMatchKey is names.MatchKey, memoized (GET /people/portraits keys every
// name in the caller's credits on each cache miss).
func nameMatchKey(name string) string { return matchKeys.get(name) }

// sqlBool is a SQL function's boolean answer, as SQLite has none: 1 or 0.
func sqlBool(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// sqlText reads a TEXT argument (NULL as "").
func sqlText(v driver.Value) string {
	switch s := v.(type) {
	case string:
		return s
	case []byte:
		return string(s)
	}
	return ""
}

// ftsPhrase quotes value as one FTS5 phrase (a MATCH argument), in the index's
// form (ftsText: 夏目漱石 is the phrase of its four characters); ok is false
// when it has no letter or digit, so no phrase to match. A NUL, which ends an
// FTS5 string early (an "unterminated string" error), is a space.
func ftsPhrase(value string) (phrase string, ok bool) {
	if !strings.ContainsFunc(value, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
		return "", false
	}
	return `"` + ftsQuoter.Replace(ftsText(value)) + `"`, true
}

// ftsQuoter escapes a phrase's quotes and blanks its NULs (ftsPhrase).
var ftsQuoter = strings.NewReplacer(`"`, `""`, "\x00", " ")

// hasFTSPhrase reports whether a filter on value is looked up in the full-text
// index (ftsPhrase finds a phrase in it).
func hasFTSPhrase(value string) bool {
	_, ok := ftsPhrase(value)
	return ok
}
