package catalog

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/kodestar/audiosilo-meta/pkg/model"

	"github.com/kodestar/audiosilo-server/internal/names"
)

// Person portraits and descriptions (internal/metapeople, migrations 0107 and
// 0108): which community person each name in the books' credits is in the role it
// is credited in (person_links), the fanart.tv portraits and the description the
// community catalogue has for those people (meta_person_portraits), and the
// people of each community work the books are, as the job last read them
// (meta_work_people). All derived: the job rebuilds them from the books and the
// community metadata. The catalog keeps the rows and answers the player's reads
// (GET /people/portraits, GET /people/profile, GET /meta/portrait); which name is
// which person is the job's business.

// PersonCredit is one distinct credit pair of the books in book libraries whose
// community work is known (workIDExpr): the work, the book's whole Author and
// Narrator credits, and how many books carry the three.
type PersonCredit struct {
	WorkID   string
	Author   string
	Narrator string
	Books    int
}

// PersonCredits lists the books' credits by work (PersonCredit), for the job's
// name matching. Grouped by column number, so workIDExpr's lookups run once a
// book; the books with no work are dropped here rather than by a WHERE that
// would run them again.
func (c *Catalog) PersonCredits(ctx context.Context) ([]PersonCredit, error) {
	out, err := queryRows(ctx, c.db, func(r *sql.Rows, p *PersonCredit) error {
		return r.Scan(&p.WorkID, &p.Author, &p.Narrator, &p.Books)
	}, `SELECT `+workIDExpr("b")+`, b.author, b.narrator, COUNT(*) FROM books b WHERE b.`+bookLibraryIDs+`
		GROUP BY 1, 2, 3`)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(out, func(p PersonCredit) bool { return p.WorkID == "" }), nil
}

// StoredWorkPeople is a work's people as the job last read them: the JSON it
// stored ("" for a work the catalogue no longer has) and when it read them.
type StoredWorkPeople struct {
	People    string
	FetchedAt time.Time
}

// WorkPeople is every stored work's people, by work id.
func (c *Catalog) WorkPeople(ctx context.Context) (map[string]StoredWorkPeople, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT work_id, people, fetched_at FROM meta_work_people`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]StoredWorkPeople{}
	for rows.Next() {
		var (
			id string
			s  StoredWorkPeople
			at int64
		)
		if err := rows.Scan(&id, &s.People, &at); err != nil {
			return nil, err
		}
		s.FetchedAt = time.UnixMilli(at)
		out[id] = s
	}
	return out, rows.Err()
}

// PutWorkPeople stores works' people (by work id: the job's JSON, "" for none),
// read at at, in one transaction. User state: no content cache reads them.
func (c *Catalog) PutWorkPeople(ctx context.Context, people map[string]string, at time.Time) error {
	return c.db.WithUserStateTx(ctx, "PutWorkPeople", func(tx *sql.Tx) error {
		for _, id := range slices.Sorted(maps.Keys(people)) {
			if _, err := tx.ExecContext(ctx, `INSERT INTO meta_work_people(work_id, people, fetched_at) VALUES(?,?,?)
				ON CONFLICT(work_id) DO UPDATE SET people = excluded.people, fetched_at = excluded.fetched_at`,
				id, people[id], at.UnixMilli()); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteWorkPeople removes the stored people of the works ids (no book is them
// any more).
func (c *Catalog) DeleteWorkPeople(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return c.db.WithUserStateTx(ctx, "DeleteWorkPeople", func(tx *sql.Tx) error {
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `DELETE FROM meta_work_people WHERE work_id = ?`, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// The roles a credited name is linked in (person_links.role): an Author
// credit's name, matched to its work's authors, or a Narrator credit's, matched
// to its narrators.
const (
	RoleAuthor   = "author"
	RoleNarrator = "narrator"
)

// LinkKey is what a link is keyed by: a credited name's names.MatchKey and the
// role it was matched in. A name links per role, so a narrator's portrait never
// shows on an author of the same name (a wrong face is worse than a monogram).
type LinkKey struct {
	Name string
	Role string
}

// PersonLink is the community person a credited name is in a role, and how many
// books' credits name it in that role.
type PersonLink struct {
	PersonID string
	Books    int
}

// PersonLinks is every name's link, by LinkKey.
func (c *Catalog) PersonLinks(ctx context.Context) (map[LinkKey]PersonLink, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT name_key, role, person_id, books FROM person_links`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[LinkKey]PersonLink{}
	for rows.Next() {
		var (
			key LinkKey
			l   PersonLink
		)
		if err := rows.Scan(&key.Name, &key.Role, &l.PersonID, &l.Books); err != nil {
			return nil, err
		}
		out[key] = l
	}
	return out, rows.Err()
}

// compareLinkKeys orders link keys by name, then role, so a write's order is
// stable.
func compareLinkKeys(a, b LinkKey) int {
	if c := strings.Compare(a.Name, b.Name); c != 0 {
		return c
	}
	return strings.Compare(a.Role, b.Role)
}

// SetPersonLinks makes the links exactly links (by LinkKey) and reports
// whether any changed. Nothing is written when none did, so an unchanged run
// leaves the content caches warm. The write goes through the user-state path
// (store's userStateTables): a name linked, unlinked or linked to another person
// moves the content generation (GET /people/portraits and /people/profile read
// them), while a change to a link's book count alone, which no answer reads, does
// not. The job is the table's one writer, so the read the difference is taken
// against is still the table's when it is written.
func (c *Catalog) SetPersonLinks(ctx context.Context, links map[LinkKey]PersonLink) (bool, error) {
	old, err := c.PersonLinks(ctx)
	if err != nil {
		return false, err
	}
	var gone []LinkKey
	for key := range old {
		if _, ok := links[key]; !ok {
			gone = append(gone, key)
		}
	}
	var put []LinkKey
	for key, l := range links {
		if o, ok := old[key]; !ok || o != l {
			put = append(put, key)
		}
	}
	if len(gone) == 0 && len(put) == 0 {
		return false, nil
	}
	slices.SortFunc(gone, compareLinkKeys)
	slices.SortFunc(put, compareLinkKeys)
	return true, c.db.WithUserStateTx(ctx, "SetPersonLinks", func(tx *sql.Tx) error {
		for _, key := range gone {
			if _, err := tx.ExecContext(ctx, `DELETE FROM person_links WHERE name_key = ? AND role = ?`, key.Name, key.Role); err != nil {
				return err
			}
		}
		for _, key := range put {
			l := links[key]
			if _, err := tx.ExecContext(ctx, `INSERT INTO person_links(name_key, role, person_id, books) VALUES(?,?,?,?)
				ON CONFLICT(name_key, role) DO UPDATE SET person_id = excluded.person_id, books = excluded.books`,
				key.Name, key.Role, l.PersonID, l.Books); err != nil {
				return err
			}
		}
		return nil
	})
}

// PersonFacts is what the job keeps of a person: their portrait URLs by style and
// their description, plain text ("" for none).
type PersonFacts struct {
	Portraits   model.PersonPortraits
	Description string
}

// PeopleFetched is when each stored person's facts were last read, by person id.
func (c *Catalog) PeopleFetched(ctx context.Context) (map[string]time.Time, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT person_id, fetched_at FROM meta_person_portraits`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var (
			id string
			at int64
		)
		if err := rows.Scan(&id, &at); err != nil {
			return nil, err
		}
		out[id] = time.UnixMilli(at)
	}
	return out, rows.Err()
}

// PutPeople stores people's facts (by person id) as read at at, in one
// transaction. Through the user-state path: a read that finds what it already
// held moves only fetched_at and leaves the content caches warm, while a new
// person, or a changed URL or description, moves the content generation (store's
// userStateTables), once for the whole transaction.
func (c *Catalog) PutPeople(ctx context.Context, people map[string]PersonFacts, at time.Time) error {
	return c.db.WithUserStateTx(ctx, "PutPeople", func(tx *sql.Tx) error {
		for _, id := range slices.Sorted(maps.Keys(people)) {
			p := people[id]
			if _, err := tx.ExecContext(ctx, `INSERT INTO meta_person_portraits(person_id, flat, painted, engraved, description, fetched_at)
				VALUES(?,?,?,?,?,?) ON CONFLICT(person_id) DO UPDATE SET flat = excluded.flat, painted = excluded.painted,
				engraved = excluded.engraved, description = excluded.description, fetched_at = excluded.fetched_at`,
				id, p.Portraits.Flat, p.Portraits.Painted, p.Portraits.Engraved, p.Description, at.UnixMilli()); err != nil {
				return err
			}
		}
		return nil
	})
}

// PruneUnlinkedPeople removes the facts of people no name links to any more (a
// removal moves the content generation, none leaves it). A linked person stays,
// whatever is stored of them.
func (c *Catalog) PruneUnlinkedPeople(ctx context.Context) error {
	_, err := c.db.ExecUserState(ctx, `DELETE FROM meta_person_portraits
		WHERE person_id NOT IN (SELECT person_id FROM person_links)`)
	return err
}

// PersonPortraitURL is the URL stored for linked person id's style, "" when
// there is none (no such person, not linked, no portrait in that style).
func (c *Catalog) PersonPortraitURL(ctx context.Context, id, style string) (string, error) {
	var p model.PersonPortraits
	err := c.db.QueryRowContext(ctx, `SELECT flat, painted, engraved FROM meta_person_portraits m
		WHERE person_id = ? AND EXISTS(SELECT 1 FROM person_links l WHERE l.person_id = m.person_id)`, id).
		Scan(&p.Flat, &p.Painted, &p.Engraved)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return p.Get(style), nil
}

// NamedPortraits is a name as the caller's books spell it, the role its credit
// gives it (RoleAuthor or RoleNarrator), the community person it links to in
// that role, and that person's stored portrait URLs.
type NamedPortraits struct {
	Name     string
	Role     string
	PersonID string
	model.PersonPortraits
}

// scopedCredits is the distinct credits (whole, not yet split into names) role
// names in the books scopes grant: the one rule for whose names a caller sees, in
// the portraits' list and in a profile alike. ErrNotFound for any other role.
func scopedCredits(ctx context.Context, tx *sql.Tx, scopes []Scope, role string) ([]string, error) {
	if role != RoleAuthor && role != RoleNarrator { // role is its credit's column below
		return nil, ErrNotFound
	}
	filter, args := scopesFilterSQL("library_id", "rel_path", scopes)
	// The > '' term (no empty credit names anyone) lets it search the column's
	// index (idx_books_author; idx_books_narrator, a partial one), which covers a
	// whole-library grant; a grant of paths reads each row's rel_path too.
	return queryRows(ctx, tx, func(r *sql.Rows, credit *string) error { return r.Scan(credit) },
		`SELECT DISTINCT `+role+` FROM books WHERE `+role+` > '' AND `+bookLibraryIDs+` AND `+filter, args...)
}

// ScopedPersonPortraits lists the names in the Author and Narrator credits of
// the books scopes grant (names.Split: each name of a co-credit) that link, in
// that credit's role, to a person with at least one portrait: each spelling once
// per role, by name and then role. A name credited only as a narrator is never
// listed as an author, however an author of that name is linked, and the other
// way round. A name in no book the caller can see is never listed. The links
// are the server's, though, worked out over every library: a visible name may
// carry a link only a book the caller can't see made.
func (c *Catalog) ScopedPersonPortraits(ctx context.Context, scopes []Scope) ([]NamedPortraits, error) {
	type linked struct {
		key LinkKey
		NamedPortraits
	}
	var out []NamedPortraits
	err := c.db.WithReadTx(ctx, func(tx *sql.Tx) error {
		links, err := queryRows(ctx, tx, func(r *sql.Rows, l *linked) error {
			return r.Scan(&l.key.Name, &l.key.Role, &l.PersonID, &l.Flat, &l.Painted, &l.Engraved)
		}, `SELECT l.name_key, l.role, l.person_id, m.flat, m.painted, m.engraved
			FROM person_links l JOIN meta_person_portraits m ON m.person_id = l.person_id
			WHERE m.flat <> '' OR m.painted <> '' OR m.engraved <> ''`)
		if err != nil || len(links) == 0 {
			return err
		}
		byKey := make(map[LinkKey]NamedPortraits, len(links))
		for _, l := range links {
			l.Role = l.key.Role
			byKey[l.key] = l.NamedPortraits
		}
		for _, role := range []string{RoleAuthor, RoleNarrator} {
			credits, err := scopedCredits(ctx, tx, scopes, role)
			if err != nil {
				return err
			}
			seen := map[string]bool{}
			for _, credit := range credits {
				for _, name := range creditNames(credit) {
					if seen[name] {
						continue
					}
					seen[name] = true
					if n, ok := byKey[LinkKey{Name: nameMatchKey(name), Role: role}]; ok {
						n.Name = name
						out = append(out, n)
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b NamedPortraits) int {
		return compareLinkKeys(LinkKey{a.Name, a.Role}, LinkKey{b.Name, b.Role})
	})
	return out, nil
}

// PersonProfile is what one name in the caller's books is in a role: the
// community person it links to, with everything stored of them.
type PersonProfile struct {
	Name     string // as the caller's books spell it
	PersonID string
	PersonFacts
}

// ScopedPersonProfile is the profile of the person name links to in role
// (RoleAuthor or RoleNarrator), name matched by names.MatchKey as the links are.
// Name is the spelling asked for when a book the caller can see credits it, else
// the first of theirs with its key. ErrNotFound when the name links to nobody in
// the role, and equally when no book scopes grant credits it in that role: a
// caller can't tell a name only a book outside their access carries from one the
// catalogue doesn't know. So too for a person with neither a portrait nor a
// description.
//
// The caller's credits are read before the link is, and the link only for a name
// they hold: looked up first, a hidden name's link would cost the credits' read
// (milliseconds in a large library) that an unknown name is spared, and so give
// it away by the time its 404 takes.
func (c *Catalog) ScopedPersonProfile(ctx context.Context, scopes []Scope, name, role string) (PersonProfile, error) {
	// Not nameMatchKey: its memo is for the library's credits, never a request's text.
	key := names.MatchKey(name)
	if key == "" {
		return PersonProfile{}, ErrNotFound
	}
	var out PersonProfile
	err := c.db.WithReadTx(ctx, func(tx *sql.Tx) error {
		credits, err := scopedCredits(ctx, tx, scopes, role)
		if err != nil {
			return err
		}
		if out.Name = creditedSpelling(credits, name, key); out.Name == "" {
			return ErrNotFound
		}
		p := &out.Portraits
		err = tx.QueryRowContext(ctx, `SELECT l.person_id, m.flat, m.painted, m.engraved, m.description
			FROM person_links l JOIN meta_person_portraits m ON m.person_id = l.person_id
			WHERE l.name_key = ? AND l.role = ?`, key, role).
			Scan(&out.PersonID, &p.Flat, &p.Painted, &p.Engraved, &out.Description)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && p.Empty() && out.Description == "") {
			return ErrNotFound
		}
		return err
	})
	if err != nil {
		return PersonProfile{}, err
	}
	return out, nil
}

// creditedSpelling is the name in credits whose nameMatchKey is key: name itself
// when one of them spells it so, else the first by order, "" when none has it.
func creditedSpelling(credits []string, name, key string) string {
	found := ""
	for _, credit := range credits {
		for _, n := range creditNames(credit) {
			if nameMatchKey(n) != key {
				continue
			}
			if n == name {
				return n
			}
			if found == "" || n < found {
				found = n
			}
		}
	}
	return found
}
