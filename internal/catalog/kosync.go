package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/kodestar/audiosilo-server/internal/epubpos"
)

// KOReader sync (v2.8.0 B1, server#234, migration 0103): a KOReader device's
// place in a book's ebook is the same reading_progress row the AudioSilo reader
// keeps, saved through ResolvePlace (saveReadingTx). Beside it, kosync_places
// remembers per reader token and book the last push of that token it kept (KOReader's
// own XPointer, verbatim, so a pull can echo it) and the reading_progress
// version it last saw or wrote (the push's base, so a stale offline push
// diverges and the further place is kept). The api's internal/kosync drives it;
// this file is its storage.

// KosyncPlace is one reader token's row for one book (kosync_places).
type KosyncPlace struct {
	TokenID int64
	Ref
	// Document is the copy of the ebook (KOReader's id of the file) the row is
	// about: the one last pulled, or pushed and kept (a push not kept leaves the
	// row as it is). Progress and both versions are that copy's alone.
	Document   string
	Device     string
	DeviceID   string // KOReader's own id, without KoreaderDevicePrefix
	Progress   string
	Percentage float64
	// WroteVersion is the reading_progress version the token's last kept push
	// stored (0 for none, or a pull in another copy since). Progress,
	// Percentage, Device and UpdatedAt are that push's.
	WroteVersion int64
	// SeenVersion is the version the token last pulled or wrote in Document:
	// that copy's next push's base (another copy's is 0, SaveKosyncPush).
	SeenVersion int64
	UpdatedAt   string
}

// kosyncColumns are a KosyncPlace's columns, in scanKosync's order.
const kosyncColumns = `token_id, library_id, rel_path, document, device, device_id, progress, percentage,
	wrote_version, seen_version, updated_at`

func scanKosync(row interface{ Scan(...any) error }) (*KosyncPlace, error) {
	var p KosyncPlace
	err := row.Scan(&p.TokenID, &p.LibraryID, &p.Path, &p.Document, &p.Device, &p.DeviceID, &p.Progress, &p.Percentage,
		&p.WroteVersion, &p.SeenVersion, &p.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// GetKosyncPlace returns reader token tokenID's row for the book at ref, or nil.
func (c *Catalog) GetKosyncPlace(ctx context.Context, tokenID int64, ref Ref) (*KosyncPlace, error) {
	return getKosync(ctx, c.db, tokenID, ref)
}

func getKosync(ctx context.Context, q querier, tokenID int64, ref Ref) (*KosyncPlace, error) {
	return scanKosync(q.QueryRowContext(ctx,
		`SELECT `+kosyncColumns+` FROM kosync_places WHERE token_id = ? AND library_id = ? AND rel_path = ?`,
		tokenID, ref.LibraryID, ref.Path))
}

// KosyncEcho returns the row of one of userID's reader tokens for the book at
// ref that holds the push which stored reading_progress version (WroteVersion)
// from KOReader device deviceID for document: the place KOReader itself sent,
// for a pull to answer with KOReader's own XPointer. nil when none does.
func (c *Catalog) KosyncEcho(ctx context.Context, userID int64, ref Ref, deviceID string, version int64, document string) (*KosyncPlace, error) {
	if version <= 0 {
		return nil, nil
	}
	return scanKosync(c.db.QueryRowContext(ctx,
		`SELECT `+kosyncColumns+` FROM kosync_places
		  WHERE token_id IN (SELECT id FROM tokens WHERE user_id = ? AND kind = 'reader' AND revoked = 0)
		    AND library_id = ? AND rel_path = ? AND device_id = ? AND wrote_version = ? AND document = ?
		  ORDER BY updated_at DESC LIMIT 1`,
		userID, ref.LibraryID, ref.Path, deviceID, version, document))
}

// KosyncPush is one KOReader push for the book at Ref, as the token TokenID
// (named DeviceName, its label) made it: what KOReader sent, and CFI, the
// place its XPointer converts to in the book's ebook ("" when it does not).
type KosyncPush struct {
	TokenID int64
	Ref
	Document   string
	Device     string
	DeviceID   string
	Progress   string
	Percentage float64
	CFI        string
	DeviceName string
	// Superseded: Document is not the file the book's ebook is now (a copy from
	// before it was made again), so CFI is sure of its chapter at most.
	Superseded bool
}

// SaveKosyncPush applies a push in one writer transaction and returns whether
// its place was stored. A push whose token was revoked since the request's
// check stores nothing.
//
// With a CFI it saves the place through ResolvePlace (saveReadingTx) as device
// "koreader:"+DeviceID, stamped now but after the stored place (kosyncStamp),
// unless it would take the place back within its chapter unseen
// (behindInChapter). Its base is the version the token last saw in this copy of
// the ebook: its row's SeenVersion, or 0 (diverged, the further place kept) with
// no row or one about another Document, a place shown in one file not having
// been seen in the other. Without a CFI (an XPointer from another file, a DOM
// the converter can't follow) reading_progress is left alone.
//
// A kept push then makes the token's row this copy's: the push verbatim, and
// WroteVersion and SeenVersion the version it stored. A push not kept leaves the
// row as it is: KOReader never reads a push's answer, so a place it was not told
// about is not one it saw (SeenVersion), and the row's kept push is still what a
// pull is dated after when a slow clock wrote the place over it (kosync's
// afterPush) and the words echoed while the place is that push. Nothing of the
// refused push is read again.
func (c *Catalog) SaveKosyncPush(ctx context.Context, userID int64, in KosyncPush) (bool, error) {
	var stored bool
	err := c.db.WithUserStateTx(ctx, "SaveKosyncPush", func(tx *sql.Tx) error {
		if live, err := readerTokenLive(ctx, tx, userID, in.TokenID); err != nil || !live {
			return err
		}
		prev, err := getKosync(ctx, tx, in.TokenID, in.Ref)
		if err != nil {
			return err
		}
		var seen int64
		if prev != nil && prev.Document == in.Document {
			seen = prev.SeenVersion
		}
		place, err := getReading(ctx, tx, userID, in.Ref)
		if err != nil {
			return err
		}
		if in.CFI != "" && !in.behindInChapter(place, seen) {
			base := seen
			kept, _, applied, err := c.saveReadingTx(ctx, tx, userID, ReadingSave{Ref: in.Ref, CFI: in.CFI,
				Progression: in.Percentage, DeviceID: KoreaderDevicePrefix + in.DeviceID, DeviceName: in.DeviceName,
				UpdatedAt: c.kosyncStamp(place), BaseVersion: &base})
			if err != nil {
				return err
			}
			if applied {
				seen, stored = kept.Version, true
			}
		}
		if !stored {
			return nil
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO kosync_places(token_id, library_id, rel_path, document, device, device_id, progress, percentage,
			     wrote_version, seen_version, updated_at)
			 VALUES(?,?,?,?,?,?,?,?,?,?,?)
			 ON CONFLICT(token_id, library_id, rel_path) DO UPDATE SET
			     document=excluded.document, device=excluded.device, device_id=excluded.device_id,
			     progress=excluded.progress, percentage=excluded.percentage, wrote_version=excluded.wrote_version,
			     seen_version=excluded.seen_version, updated_at=excluded.updated_at`,
			in.TokenID, in.LibraryID, in.Path, in.Document, in.Device, in.DeviceID, in.Progress, in.Percentage,
			seen, seen, c.stamp())
		return err
	})
	return stored, err
}

// behindInChapter reports whether the push would take the stored place back
// within its chapter without the right to: its CFI is before the stored one in
// the same spine item, and either the pushing copy never saw the stored place
// (seen, its base: 0, or not the place's version when another device wrote it,
// as ResolvePlace has it), or the copy is superseded and another device wrote
// that place (a superseded copy's CFI is often its chapter's start, server#748).
// The conflict rule can't tell: it compares percentages, KOReader's counted in
// its own pages, and the push's is that of the place KOReader is at, not of the
// CFI it converts to.
func (in KosyncPush) behindInChapter(stored *ReadingProgress, seen int64) bool {
	if stored == nil || !epubpos.CFIBefore(in.CFI, stored.CFI) {
		return false
	}
	if stored.DeviceID == KoreaderDevicePrefix+in.DeviceID {
		return seen == 0
	}
	return seen != stored.Version || in.Superseded
}

// kosyncStamp is the updated_at of a KOReader push over the stored place (nil
// for none): KOReader sends no time, so it is the server's clock, but always
// after the stored place's, whose time a player's clock wrote (ahead by up to
// plausibleUpdatedAt's skew). A push its device or token made having seen that
// place came after it, so the row's time must not say otherwise, nor the
// conflict rule, where it orders the two by time (PlaceStale: dropped unseen).
func (c *Catalog) kosyncStamp(stored *ReadingProgress) string {
	at := c.now()
	if stored != nil {
		if t, err := time.Parse(time.RFC3339, stored.UpdatedAt); err == nil && !at.After(t) {
			at = t.Add(time.Millisecond)
		}
	}
	return formatSessionTime(at)
}

// MarkKosyncSeen records that reader token tokenID was answered reading_progress
// version for the book at ref in document (a pull): that copy's next push's
// base. A new row holds no push (empty fields, WroteVersion 0), and neither
// does one that was about another document: its push is not this copy's. A token
// revoked since the request's check, and a row that already says so, are left
// alone; the caller skips the write when the row it read says so already.
func (c *Catalog) MarkKosyncSeen(ctx context.Context, userID, tokenID int64, ref Ref, document string, version int64) error {
	return c.db.WithUserStateTx(ctx, "MarkKosyncSeen", func(tx *sql.Tx) error {
		if live, err := readerTokenLive(ctx, tx, userID, tokenID); err != nil || !live {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO kosync_places(token_id, library_id, rel_path, document, device, device_id, progress, percentage,
			     wrote_version, seen_version, updated_at)
			 VALUES(?,?,?,?,'','','',0,0,?,?)
			 ON CONFLICT(token_id, library_id, rel_path) DO UPDATE SET seen_version=excluded.seen_version,
			     document=excluded.document,
			     progress=CASE WHEN document = excluded.document THEN progress ELSE '' END,
			     percentage=CASE WHEN document = excluded.document THEN percentage ELSE 0 END,
			     wrote_version=CASE WHEN document = excluded.document THEN wrote_version ELSE 0 END
			  WHERE seen_version <> excluded.seen_version OR document <> excluded.document`,
			tokenID, ref.LibraryID, ref.Path, document, version, c.stamp())
		return err
	})
}

// ForgetKosyncSeen drops the version reader token tokenID's copy document of the
// book at ref had seen, so that copy's next push has no base. Only while the row
// is still that copy's and says no version after upTo, the place's when the
// caller read it: a push stored since is a place the copy has. One statement, so
// the check holds as it writes; it makes no row.
func (c *Catalog) ForgetKosyncSeen(ctx context.Context, tokenID int64, ref Ref, document string, upTo int64) error {
	_, err := c.db.ExecUserState(ctx,
		`UPDATE kosync_places SET seen_version = 0
		  WHERE token_id = ? AND library_id = ? AND rel_path = ? AND document = ? AND seen_version BETWEEN 1 AND ?`,
		tokenID, ref.LibraryID, ref.Path, document, upTo)
	return err
}

// readerTokenLive reports whether tokenID is userID's live reader token, read
// inside a kosync write's own transaction: a revoke that committed after the
// request's check (whose trigger already deleted the token's rows) leaves the
// write nothing to do.
func readerTokenLive(ctx context.Context, tx *sql.Tx, userID, tokenID int64) (bool, error) {
	var n int
	err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM tokens WHERE id = ? AND user_id = ? AND kind = 'reader' AND revoked = 0`,
		tokenID, userID).Scan(&n)
	return n == 1, err
}

// PickKosyncBook picks the book a KOReader document id (matches, from
// BooksByEbookHash) means for userID: of the matches scopes allow
// (ScopesAllow), the one the user has a reading place in (the newest place
// first), then a current hash before a superseded one, then the newest
// last_seen, then the lowest (library, path). nil when scopes allow none: the
// document is unknown to this caller.
func (c *Catalog) PickKosyncBook(ctx context.Context, userID int64, scopes []Scope, matches []EbookHashMatch) (*EbookHashMatch, error) {
	type ranked struct {
		m     EbookHashMatch
		place string // the user's reading_progress updated_at, "" for none
	}
	var cands []ranked
	for _, m := range matches {
		if !ScopesAllow(scopes, Ref{LibraryID: m.LibraryID, Path: m.BookPath}) {
			continue
		}
		r, err := getReading(ctx, c.db, userID, Ref{LibraryID: m.LibraryID, Path: m.BookPath})
		if err != nil {
			return nil, err
		}
		var place string
		if r != nil {
			place = r.UpdatedAt
		}
		cands = append(cands, ranked{m: m, place: place})
	}
	if len(cands) == 0 {
		return nil, nil
	}
	slices.SortStableFunc(cands, func(a, b ranked) int {
		if c := cmp.Compare(b.place, a.place); c != 0 { // newest place first, none ("") last
			return c
		}
		if a.m.Current != b.m.Current {
			if a.m.Current {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(b.m.LastSeen, a.m.LastSeen); c != 0 {
			return c
		}
		if c := cmp.Compare(a.m.LibraryID, b.m.LibraryID); c != 0 {
			return c
		}
		return cmp.Compare(a.m.BookPath, b.m.BookPath)
	})
	return &cands[0].m, nil
}
