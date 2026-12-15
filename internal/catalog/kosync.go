package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"
)

// KOReader sync (v2.8.0 B1, server#234, migration 0103): a KOReader device's
// place in a book's ebook is the same reading_progress row the AudioSilo reader
// keeps, saved through ResolvePlace (saveReadingTx). Beside it, kosync_places
// remembers per reader token and book what that token last pushed (KOReader's
// own XPointer, verbatim, so a pull can echo it) and the reading_progress
// version it last saw or wrote (the push's base, so a stale offline push
// diverges and the further place is kept). The api's internal/kosync drives it;
// this file is its storage.

// KosyncPlace is one reader token's row for one book (kosync_places).
type KosyncPlace struct {
	TokenID int64
	Ref
	Document   string
	Device     string
	DeviceID   string // KOReader's own id, without KoreaderDevicePrefix
	Progress   string
	Percentage float64
	// WroteVersion is the reading_progress version the token's last push
	// stored, 0 when that push was not kept.
	WroteVersion int64
	// SeenVersion is the version the token last pulled or wrote: its next
	// push's base.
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
}

// SaveKosyncPush applies a push in one writer transaction. A push whose token
// was revoked since the request's check stores nothing. With a CFI it saves the
// place through ResolvePlace (saveReadingTx) as device "koreader:"+DeviceID,
// stamped now but after the stored place (kosyncStamp), on the base the token
// last saw (its row's SeenVersion; 0 with no row: the
// diverged rule, the further place kept); without one (an XPointer from another
// file, a DOM the converter can't follow) reading_progress is left alone. Either
// way the token's row then holds the push verbatim, WroteVersion the version
// stored if the push was kept (else 0), and SeenVersion that version when kept
// (else unchanged: KOReader never reads a push's answer, so a place it was not
// told about is not one it saw). It returns whether the place was stored.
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
		if prev != nil {
			seen = prev.SeenVersion
		}
		var wrote int64
		if in.CFI != "" {
			base := seen
			at, err := c.kosyncStamp(ctx, tx, userID, in.Ref)
			if err != nil {
				return err
			}
			kept, _, applied, err := c.saveReadingTx(ctx, tx, userID, ReadingSave{Ref: in.Ref, CFI: in.CFI,
				Progression: in.Percentage, DeviceID: KoreaderDevicePrefix + in.DeviceID, DeviceName: in.DeviceName,
				UpdatedAt: at, BaseVersion: &base})
			if err != nil {
				return err
			}
			if applied {
				wrote, seen, stored = kept.Version, kept.Version, true
			}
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
			wrote, seen, c.stamp())
		return err
	})
	return stored, err
}

// kosyncStamp is a KOReader push's updated_at, read inside tx: KOReader sends
// no time, so it is the server's clock, but always after the stored place's,
// whose time a player's clock wrote (ahead by up to plausibleUpdatedAt's
// skew). A push the conflict rule orders by time (its token saw the stored
// place, or its device wrote it) came after that place, so a player's clock
// running ahead must not make it the older one (PlaceStale: dropped unseen).
func (c *Catalog) kosyncStamp(ctx context.Context, tx *sql.Tx, userID int64, ref Ref) (string, error) {
	at := c.now()
	stored, err := getReading(ctx, tx, userID, ref)
	if err != nil || stored == nil {
		return formatSessionTime(at), err
	}
	if t, err := time.Parse(time.RFC3339, stored.UpdatedAt); err == nil && !at.After(t) {
		at = t.Add(time.Millisecond)
	}
	return formatSessionTime(at), nil
}

// MarkKosyncSeen records that reader token tokenID was answered reading_progress
// version for the book at ref (a pull): its next push's base. A new row holds
// no push (empty fields, WroteVersion 0) and document, the one pulled. A token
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
			 ON CONFLICT(token_id, library_id, rel_path) DO UPDATE SET seen_version=excluded.seen_version
			  WHERE seen_version <> excluded.seen_version`,
			tokenID, ref.LibraryID, ref.Path, document, version, c.stamp())
		return err
	})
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
