package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/kodestar/audiosilo-server/internal/bridge"
)

// Durable user state (progress, bookmarks, notes, history) is keyed by the
// filesystem path - (user_id, library_id, rel_path) - not the rebuildable
// book id, so it survives DB rebuilds, re-tagging, and being recorded before a
// scan reaches the file. rel_path is the *book* path (the folder for a
// chapters_in_folder book, the file otherwise); positions are on the whole-book
// timeline.

// Ref identifies content by library + path.
type Ref struct {
	LibraryID int64  `json:"library_id"`
	Path      string `json:"path"`
}

// Progress is a user's playback position for a book.
//
// StartedAt and FinishedAt (RFC3339 UTC, "" = unknown/none, then absent from the
// JSON) are server-kept: SaveProgress stamps them and ignores a client's, and
// Sync v2's events set them at their corrected times (SyncListening: a listen's
// start when none is kept, a finish's date, which an unfinish clears); past that, only an
// edit (EditProgress) sets them, and a move or join carries them. UserProgress
// shadows both with its own nullable fields for the admin console's wire shape.
type Progress struct {
	Ref
	Position      float64 `json:"position"`
	Duration      float64 `json:"duration"`
	Finished      bool    `json:"finished"`
	PlaybackSpeed float64 `json:"playback_speed"`
	Version       int64   `json:"version"`
	DeviceID      string  `json:"device_id"`
	UpdatedAt     string  `json:"updated_at"`
	StartedAt     string  `json:"started_at,omitempty"`
	FinishedAt    string  `json:"finished_at,omitempty"`
	// DeviceName is the name of the device that saved the row as the server
	// knows it (the saving token's, never a request body's; "" unknown).
	DeviceName string `json:"device_name,omitempty"`
	// OtherPlace is the place a diverged listening event did not keep (Sync v2,
	// SyncListening), kept on the row until a device that saw it carries on, an
	// edit, or a move clears it; nil for none. Both fields are additive: an old
	// player ignores them, and a PUT that echoes them back is not refused (the
	// server sets both itself).
	OtherPlace *ListeningOtherPlace `json:"other_place,omitempty"`
	// LastSpan is the listen span that last placed the row (ListeningLastSpan);
	// nil once another writer moved the row on (a finish or unfinish, a PUT, an
	// edit, an import, a move) and for an Audible account's place (an offered
	// place recorded on the row keeps it). Additive: the watches read it
	// (fe#421), every other client ignores it. Never stored from a body.
	LastSpan *ListeningLastSpan `json:"last_span,omitempty"`
	// CoverVersion is the book's Book.CoverVersion, set on ListProgress' rows
	// (GET /me/progress) only, so a Continue listening cover is cache-busted as
	// a Book's is; "" (omitted) on a row whose path is no indexed book and on
	// every other read. Never stored: a body's is ignored (scanProgress clears it).
	CoverVersion string `json:"cover_version,omitempty"`
}

// ListeningOtherPlace is the listening twin of reading's OtherPlace: a place in
// a book (whole-book seconds) that a diverged event did not keep, offered as
// "On {device} you were at ...". Persisted on the progress row (other_* columns).
type ListeningOtherPlace struct {
	Position   float64 `json:"position"`
	DeviceID   string  `json:"device_id"`
	DeviceName string  `json:"device_name"`
	UpdatedAt  string  `json:"updated_at"`
}

// ListeningLastSpan is the listen span that last placed a progress row, as its
// device sent it (progress.last_span_*, 0098): EndedAt is the span's ended_at
// on that device's own clock (fixed-width UTC milliseconds, never corrected by
// the batch's clock shift), ToPos its to_pos in whole-book seconds on that
// device's timeline (before the file remap, so a row whose position differs
// was moved onto the book's current file order).
type ListeningLastSpan struct {
	EndedAt string  `json:"ended_at"`
	ToPos   float64 `json:"to_pos"`
}

// clearOtherPlace is the SET list that drops a row's offered place
// (other_place, Sync v2).
const clearOtherPlace = `other_position=NULL, other_device_id=NULL, other_device_name=NULL, other_at=NULL,
	other_version=NULL`

// progressColumns are the columns of a Progress, in scanProgress's order.
const progressColumns = `library_id, rel_path, position, duration, finished, playback_speed, version, device_id,
	updated_at, COALESCE(started_at, ''), COALESCE(finished_at, ''), device_name,
	other_position, other_device_id, other_device_name, other_at,
	CASE WHEN last_span_version = version THEN last_span_end END, last_span_pos`

func scanProgress(row interface{ Scan(...any) error }, p *Progress) error {
	var (
		otherPos, spanPos                     sql.NullFloat64
		otherDev, otherName, otherAt, spanEnd sql.NullString
	)
	if err := row.Scan(&p.LibraryID, &p.Path, &p.Position, &p.Duration, &p.Finished, &p.PlaybackSpeed,
		&p.Version, &p.DeviceID, &p.UpdatedAt, &p.StartedAt, &p.FinishedAt, &p.DeviceName,
		&otherPos, &otherDev, &otherName, &otherAt, &spanEnd, &spanPos); err != nil {
		return err
	}
	p.OtherPlace, p.LastSpan, p.CoverVersion = nil, nil, ""
	if otherPos.Valid {
		p.OtherPlace = &ListeningOtherPlace{Position: otherPos.Float64, DeviceID: otherDev.String,
			DeviceName: otherName.String, UpdatedAt: otherAt.String}
	}
	if spanEnd.Valid && spanPos.Valid {
		p.LastSpan = &ListeningLastSpan{EndedAt: spanEnd.String, ToPos: spanPos.Float64}
	}
	return nil
}

// Bookmark is a saved position with an optional note and label (a machine key
// the player maps to its own text, "" for none; see checkBookmark). ClientID is
// the player's own id for it ("" for none; see AddBookmark).
type Bookmark struct {
	ID int64 `json:"id"`
	Ref
	Position  float64 `json:"position"`
	Note      string  `json:"note"`
	Label     string  `json:"label"`
	CreatedAt string  `json:"created_at"`
	ClientID  string  `json:"client_id,omitempty"`
}

// bookmarkColumns are the columns of a Bookmark, in scanBookmark's order.
const bookmarkColumns = `id, library_id, rel_path, position, note, label, created_at, COALESCE(client_id, '')`

func scanBookmark(row interface{ Scan(...any) error }, b *Bookmark) error {
	return row.Scan(&b.ID, &b.LibraryID, &b.Path, &b.Position, &b.Note, &b.Label, &b.CreatedAt, &b.ClientID)
}

// Note is free-form text attached to a book (optionally a position).
type Note struct {
	ID int64 `json:"id"`
	Ref
	Position  float64 `json:"position"`
	Body      string  `json:"body"`
	CreatedAt string  `json:"created_at"`
	UpdatedAt string  `json:"updated_at"`
}

// noteColumns are the columns of a Note, in scanNote's order.
const noteColumns = `id, library_id, rel_path, position, body, created_at, updated_at`

func scanNote(row interface{ Scan(...any) error }, n *Note) error {
	return row.Scan(&n.ID, &n.LibraryID, &n.Path, &n.Position, &n.Body, &n.CreatedAt, &n.UpdatedAt)
}

// GetProgress returns a user's progress for a book path, or nil if none.
func (c *Catalog) GetProgress(ctx context.Context, userID int64, ref Ref) (*Progress, error) {
	return getProgress(ctx, c.db, userID, ref)
}

// getProgress is GetProgress read through q (the reader pool, or a transaction).
func getProgress(ctx context.Context, q querier, userID int64, ref Ref) (*Progress, error) {
	var p Progress
	err := scanProgress(q.QueryRowContext(ctx,
		`SELECT `+progressColumns+` FROM progress WHERE user_id = ? AND library_id = ? AND rel_path = ?`,
		userID, ref.LibraryID, ref.Path), &p)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// SaveProgress writes progress using last-write-wins reconciliation: an update
// is applied only if its (updated_at, version) is newer than what is stored.
// It returns the effective stored progress. This is the same merge the realtime
// sync layer will reuse, so REST and WebSocket writes converge. The start and
// finish dates are the server's (see the stamps below): in's are ignored (never
// bound; the write's RETURNING sets the echo's, a stale save echoes the stored row).
// The comparison and the write are one writer transaction, so a write that lands
// between them (another device's save, an EditProgress) can't be overwritten by
// an older save that read the row before it. SaveProgress is SaveProgressFrom
// with no token known.
func (c *Catalog) SaveProgress(ctx context.Context, userID int64, in Progress) (*Progress, error) {
	return c.SaveProgressFrom(ctx, userID, 0, in)
}

// SaveProgressFrom is SaveProgress for a save made by token tokenID (the legacy
// PUT .../progress): in.DeviceName is that token's name, stored on an applied
// row (the caller sets it; a body's is never trusted), and in.OtherPlace is
// ignored. Sync v2 (Track W1) records the save as a "put" listening event in
// the same transaction (id put-<16 hex>, base not sent, at its updated_at,
// status applied or not_applied "older"), sets finish_changed_at when finished
// changes and clears no offered place: otherwise unchanged, so a shipped player
// behaves exactly as before (last-write-wins, finished included).
func (c *Catalog) SaveProgressFrom(ctx context.Context, userID, tokenID int64, in Progress) (*Progress, error) {
	// Distrust an unparseable or far-future client timestamp (see
	// plausibleUpdatedAt) and substitute server time. Either is stored as
	// fixed-width UTC milliseconds (formatSessionTime), as every other progress
	// write stamps it, so a text compare of updated_at (the Activity funnel's
	// period bounds, a move's merge) orders a save sent with an offset or
	// another precision rightly (server#224).
	now := c.now()
	saved, err := time.Parse(time.RFC3339, in.UpdatedAt)
	if err != nil || !plausibleUpdatedAt(saved, now) {
		saved = now
	}
	in.UpdatedAt = formatSessionTime(saved)
	if in.PlaybackSpeed <= 0 {
		in.PlaybackSpeed = 1.0
	}
	in.OtherPlace = nil
	// started_at is stamped by the first save and kept; finished_at is stamped
	// when finished turns on and cleared when it turns off (a restart). Both take
	// the save's own time (already checked by plausibleUpdatedAt), so a finish
	// replayed from an offline queue is dated when it happened, normalized to
	// RFC3339 UTC to the second (fixed width, so they compare as strings).
	stamp := saved.UTC().Format(time.RFC3339)
	at := finishChangeAt(saved, now) // the event's time, and finish_changed_at's
	var out *Progress
	err = c.db.WithUserStateTx(ctx, "SaveProgress", func(tx *sql.Tx) error {
		existing, err := getProgress(ctx, tx, userID, in.Ref)
		if err != nil {
			return err
		}
		ev := putEvent(userID, in, tokenID, at, formatSessionTime(now))
		if existing != nil && !IsNewer(in, *existing) {
			out = existing // incoming update is stale; keep stored value
			ev.status, ev.reason = statusNotApplied, reasonOlder
			return insertEvent(ctx, tx, ev)
		}
		if existing != nil {
			// Always past the row's: a version names one write, so a device whose
			// base is the row's version has seen the row (ResolvePlace). Kept as
			// sent, a PUT's own version could be the one it replaced.
			in.Version = max(in.Version, existing.Version+1)
		} else {
			// A row deleted here before (an import's undo) took its versions
			// with it: the new row starts above them, as a sync's does, so a
			// base a device holds from before names no version of this row.
			first, err := firstProgressVersion(ctx, tx, userID, in.Ref)
			if err != nil {
				return err
			}
			in.Version = max(in.Version, first)
		}
		// RETURNING reads the dates the row ended up with (a kept start, a kept or
		// new finish) and the offered place it keeps, so the echo carries the stored ones.
		if err := scanProgress(tx.QueryRowContext(ctx,
			`INSERT INTO progress(user_id, library_id, rel_path, position, duration, finished,
			     playback_speed, version, device_id, updated_at, started_at, finished_at, device_name,
			     finish_changed_at)
			 VALUES(?1,?2,?3,?4,?5,?6,?7,?8,?9,?10,?11,CASE WHEN ?6 THEN ?11 END,?12,`+finishChangedValue+`)
			 ON CONFLICT(user_id, library_id, rel_path) DO UPDATE SET
			     position=excluded.position, duration=excluded.duration,
			     finished=excluded.finished, playback_speed=excluded.playback_speed,
			     version=excluded.version, device_id=excluded.device_id,
			     updated_at=excluded.updated_at, device_name=excluded.device_name,
			     finished_at=CASE WHEN NOT excluded.finished THEN NULL
			                      WHEN progress.finished THEN progress.finished_at
			                      ELSE ?11 END,
			     `+finishChangedSet+`, `+endSpanChain+`
			 RETURNING `+progressColumns,
			userID, in.LibraryID, in.Path, in.Position, in.Duration, in.Finished,
			in.PlaybackSpeed, in.Version, in.DeviceID, in.UpdatedAt, stamp, in.DeviceName, at), &in); err != nil {
			return err
		}
		out = &in
		ev.status = statusApplied
		return insertEvent(ctx, tx, ev)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// finishChangedValue and finishChangedSet are the one statement of the rule
// every progress upsert that writes finished follows (Sync v2: a finish or
// unfinish event older than the change is then "older" and can't undo it):
// SaveProgressFrom and an import's progressUpsert, each binding the finished
// value as ?6 and the change's time as ?13 (the sync's own finish writes stamp
// it directly, and EditProgress on any explicit finished, server#363).
// finishChangedValue is finish_changed_at in the VALUES: the time when the row
// is inserted finished, else NULL; finishChangedSet its ON CONFLICT assignment:
// the time when the write flips finished, else the row's own.
const (
	finishChangedValue = `CASE WHEN ?6 THEN ?13 END`
	finishChangedSet   = `finish_changed_at=CASE WHEN progress.finished <> excluded.finished THEN ?13
	                                         ELSE progress.finish_changed_at END`
)

// endSpanChain is the ON CONFLICT assignment of every progress write that is
// not a sync span's (a PUT, an edit, an import, a move): the row no longer
// holds a device's last applied span, so its device's next sync span compares
// with updated_at again (span_at, 0062; see chainOf). The version the write
// raises would end it too; cleared, nothing of it is left on the row. It also
// drops the row's last listen span (last_span_*, 0098: Progress.LastSpan, its place is no
// span's any more) and ends a Stay's hold (endStayHold).
const endSpanChain = `span_at=NULL, span_version=NULL, ` + clearLastSpan + `, ` + endStayHold

// clearLastSpan drops the row's last listen span (Progress.LastSpan).
const clearLastSpan = `last_span_end=NULL, last_span_pos=NULL, last_span_version=NULL`

// endStayHold ends a Stay's hold on the row (stay_version, 0080): another
// writer replaced its place.
const endStayHold = `stay_version=NULL`

// explicitWriteSet is endSpanChain for every explicit progress write that is
// not listening: a PATCH (own or admin), an import's apply or undo, a move or
// join (and, written inline, a sync finish or unfinish); never a PUT, an old
// app's listening. The row's edit_version is the version it writes (each also
// inserts edit_version as its version, for a row it creates; a move or join
// creating one inserts its version + 1, carryProgress), so a Stay made on a
// base below it is a plain jump (0080, staysWin).
const explicitWriteSet = endSpanChain + `, edit_version=excluded.version`

// finishChangeStamp is the time a write that changes a row's finished state
// records as finish_changed_at: the write's own updated_at as finishChangeAt
// dates it, or now when updated_at doesn't parse.
func finishChangeStamp(updatedAt string, now time.Time) string {
	t, err := time.Parse(time.RFC3339, updatedAt)
	if err != nil {
		t = now
	}
	return finishChangeAt(t, now)
}

// finishChangeAt is finish_changed_at (and a PUT's event time) for a write
// saved at saved: saved, never ahead of the server's clock now
// (plausibleUpdatedAt allows a little skew: a finish dated ahead would make a
// Sync v2 unfinish sent just after it "older"). Fixed-width UTC milliseconds.
func finishChangeAt(saved, now time.Time) string {
	if saved.After(now) {
		saved = now
	}
	return formatSessionTime(saved)
}

// plausibleUpdatedAt reports whether a client-supplied updated_at can be
// trusted for last-write-wins (the caller has parsed it): it must not be implausibly ahead of
// the server clock (a small skew is allowed so genuine cross-device ordering
// still works). Without this check a client with a broken clock (or a garbage
// value) sending a far-future timestamp would win every future comparison and
// permanently wedge the book's progress at that write; the caller substitutes
// server time (now) instead.
func plausibleUpdatedAt(t, now time.Time) bool {
	return !t.After(now.Add(maxClockAhead))
}

// maxClockAhead is how far ahead of the server's clock a client's updated_at is
// still believed (plausibleUpdatedAt), so how far ahead a stored one may be.
const maxClockAhead = 5 * time.Minute

// IsNewer reports whether candidate should replace current under last-write-wins
// (newer updated_at wins; version breaks ties for same-timestamp updates).
func IsNewer(candidate, current Progress) bool {
	return newerStamp(candidate.UpdatedAt, candidate.Version, current.UpdatedAt, current.Version)
}

// newerStamp is last-write-wins' order of two saves, each by its updated_at
// (RFC3339) and version: the later time wins, the version breaks a tie (or
// decides when either time doesn't parse). IsNewer and ResolvePlace share it.
func newerStamp(candidateAt string, candidateVersion int64, currentAt string, currentVersion int64) bool {
	ct, err1 := time.Parse(time.RFC3339, candidateAt)
	pt, err2 := time.Parse(time.RFC3339, currentAt)
	if err1 == nil && err2 == nil && !ct.Equal(pt) {
		return ct.After(pt)
	}
	return candidateVersion > currentVersion
}

// ListProgress returns a user's progress rows scoped to paths they can still
// access (for offline sync seeding), each with its book's cover version (the
// indexed book at the row's path; none for any other). scopes is the caller's
// effective access (see UserScopes); an empty slice yields no rows.
func (c *Catalog) ListProgress(ctx context.Context, userID int64, scopes []Scope) ([]Progress, error) {
	filter, fargs := scopesFilterSQL("library_id", "rel_path", scopes)
	args := append([]any{userID}, fargs...)
	rows, err := c.db.QueryContext(ctx,
		`SELECT COALESCE((SELECT b.cover_art FROM books b
		                   WHERE b.library_id = progress.library_id AND b.rel_path = progress.rel_path), ''),
		        `+progressColumns+` FROM progress WHERE user_id = ? AND `+filter, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Progress{} // a new user's list is [], never null
	for rows.Next() {
		var (
			p   Progress
			art string
		)
		if err := scanProgress(prefixScan{rows: rows, pre: []any{&art}}, &p); err != nil {
			return nil, err
		}
		p.CoverVersion = CoverVersion(art)
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListeningRow is one user's progress on one book, enriched with book metadata
// (title/author) for the admin stats view. Title/author may be empty if the
// scan has not reached the path yet (durable state is path-keyed, not FK'd).
type ListeningRow struct {
	UserID    int64   `json:"user_id"`
	Username  string  `json:"username"`
	LibraryID int64   `json:"library_id"`
	Path      string  `json:"path"`
	Title     string  `json:"title"`
	Author    string  `json:"author"`
	Position  float64 `json:"position"`
	Duration  float64 `json:"duration"`
	Finished  bool    `json:"finished"`
	UpdatedAt string  `json:"updated_at"`
	// CoverVersion is the book's Book.CoverVersion (the cover's cache buster);
	// omitted when the path is no indexed book (any more).
	CoverVersion string `json:"cover_version,omitempty"`
}

// ListeningOverview returns every user's playback progress joined to book
// metadata, newest first. Admin-scoped (no path filtering); intended for the
// stats dashboard. Books are LEFT-joined on the path identity so progress shows
// even before/without an index entry.
func (c *Catalog) ListeningOverview(ctx context.Context, limit int) ([]ListeningRow, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := c.db.QueryContext(ctx,
		`SELECT p.user_id, u.username, p.library_id, p.rel_path,
		        COALESCE(b.title, ''), COALESCE(b.author, ''),
		        p.position, p.duration, p.finished, p.updated_at, COALESCE(b.cover_art, '')
		   FROM progress p
		   JOIN users u ON u.id = p.user_id
		   LEFT JOIN books b ON b.library_id = p.library_id AND b.rel_path = p.rel_path
		  ORDER BY p.updated_at DESC
		  LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ListeningRow{} // an empty list, never null: a fresh server has no listening yet
	for rows.Next() {
		var (
			r        ListeningRow
			coverArt string
		)
		if err := rows.Scan(&r.UserID, &r.Username, &r.LibraryID, &r.Path,
			&r.Title, &r.Author, &r.Position, &r.Duration, &r.Finished, &r.UpdatedAt, &coverArt); err != nil {
			return nil, err
		}
		r.CoverVersion = CoverVersion(coverArt)
		out = append(out, r)
	}
	return out, rows.Err()
}

// MoveDurableState migrates a user-state from an old path to a new one within a
// library, used by the scanner when it detects a file move. It is a no-op if
// nothing references the old path (or the two paths are the same). A listener who
// already has progress at the new path (a stale row of an earlier book there) keeps
// the newer save of the two (mergeNewest, not the furthest: a removed book's stale
// finish must not mark the moved book finished), and a favourite lands once, so
// such a collision no longer fails the move.
func (c *Catalog) MoveDurableState(ctx context.Context, libraryID int64, oldPath, newPath string) error {
	if oldPath == newPath {
		return nil
	}
	// Two transactions, each all or nothing: the book's own state first, then the
	// per-user state. They are separate so that a failure carrying the per-user
	// state can't also strand the admin's edits and cover at a path the scan is
	// about to prune.
	if err := c.db.WithTx(ctx, "MoveDurableState", func(tx *sql.Tx) error {
		return moveBookState(ctx, tx, libraryID, oldPath, newPath, c.now())
	}); err != nil {
		return err
	}
	return c.db.WithTx(ctx, "MoveDurableState", func(tx *sql.Tx) error {
		left, err := audibleRowsAt(ctx, tx, libraryID, oldPath, newPath)
		if err != nil {
			return err
		}
		// A move is a join of one part at offset 0 that ends the book, except that
		// a collision takes the newer save rather than the furthest and a carried
		// Audible place stays the account's (moveCarry).
		if err := carryListeningState(ctx, tx, libraryID, JoinPart{Path: oldPath, Last: true}, newPath, 0, moveCarry); err != nil {
			return fmt.Errorf("move listening state: %w", err)
		}
		if err := moveAudibleTitles(ctx, tx, libraryID, oldPath, newPath); err != nil {
			return err
		}
		return keepLeftOffers(ctx, tx, libraryID, newPath, left)
	})
}

// moveAudibleTitles moves the Audible titles matched to the book at from
// (migration 0063), and those left contested over it (0065), to into. It runs
// in the per-user transaction AFTER the progress has moved (server#303): the
// re-match trigger (0066, 0071) offers the account's person's row at into to
// Audible, so it is already the carried place (merged with a row an earlier
// book left at into by the carry's rule, mergeNewest or mergeFurthest), never
// that left-behind row as it stood before the carry, and a carry that fails
// leaves the titles where they were (the next poll matches them afresh). A
// left-behind row a move's carry did not change (its person never played the
// moved book, or the row was the newer and won the merge) is another book's
// place: its offer is taken back (keepLeftOffers, server#359). A moved title
// keeps its book, so it keeps a backup's refusal (fold_refusal_reason, 0093),
// which the 0093 trigger clears on any change of the match: put back after.
func moveAudibleTitles(ctx context.Context, tx *sql.Tx, libraryID int64, from, into string) error {
	type refusal struct{ account, asin, reason, at string }
	kept, err := queryRows(ctx, tx, func(rows *sql.Rows, r *refusal) error {
		return rows.Scan(&r.account, &r.asin, &r.reason, &r.at)
	}, `SELECT account, asin, fold_refusal_reason, fold_refused_at FROM audible_titles
	     WHERE match_library_id = ? AND match_path = ? AND fold_refused_at IS NOT NULL`, libraryID, from)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE audible_titles SET match_path = ? WHERE match_library_id = ? AND match_path = ?`,
		into, libraryID, from); err != nil {
		return err
	}
	for _, r := range kept {
		if _, err := tx.ExecContext(ctx,
			`UPDATE audible_titles SET fold_refusal_reason = ?, fold_refused_at = ? WHERE account = ? AND asin = ?`,
			r.reason, r.at, r.account, r.asin); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE audible_titles SET contest_path = ? WHERE contest_library_id = ? AND contest_path = ?`,
		into, libraryID, from)
	return err
}

// leftRow is a progress row at a move's destination, before the carry, of a
// person with an Audible title matched to the book that moves there: its
// place.
type leftRow struct {
	user      int64
	position  float64
	finished  bool
	updatedAt string
}

// audibleRowsAt reads, inside tx, the rows already at into (left there by an
// earlier book) of the people whose Audible titles are matched to the book at
// from, before their places are carried onto into.
func audibleRowsAt(ctx context.Context, tx *sql.Tx, libraryID int64, from, into string) ([]leftRow, error) {
	return queryRows(ctx, tx, func(rows *sql.Rows, r *leftRow) error {
		return rows.Scan(&r.user, &r.position, &r.finished, &r.updatedAt)
	}, `SELECT p.user_id, p.position, p.finished, p.updated_at FROM progress p
	     WHERE p.library_id = ? AND p.rel_path = ?
	       AND p.user_id IN (SELECT a.user_id FROM audible_titles t JOIN audible_accounts a ON a.account = t.account
	                          WHERE t.match_library_id = ? AND t.match_path = ?)`, libraryID, into, libraryID, from)
}

// unofferedSeq is the offer position (change_seq) of a row no feed reads
// until its next write: below every cursor, a feed's first page included
// (AudibleProgress reads from change_seq 0), and never a counter value (0066).
const unofferedSeq = -1

// keepLeftOffers takes back, inside tx after a move's moveAudibleTitles, the
// offer of each row left at into (audibleRowsAt) that the carry did not change
// (the same place, finish state and time): the person never played the moved
// book, or the left row was the newer save and won the merge. Its place is
// another book's (mergeNewest's rule; a join's row at its folder is the joined
// book's own, so a join takes no offer back), which the re-match trigger (0066, 0071)
// would have offered to Audible under the moved book's titles (server#359). Put
// back where it was, it would still be read by a feed whose cursor is not past
// it (a row written after the feed's last one, as a book just listened to is,
// or a feed starting afresh), so it goes below every cursor (unofferedSeq).
// The row's next write offers it as any write does.
func keepLeftOffers(ctx context.Context, tx *sql.Tx, libraryID int64, into string, left []leftRow) error {
	for _, r := range left {
		if _, err := tx.ExecContext(ctx,
			`UPDATE progress SET change_seq = ?
			  WHERE user_id = ? AND library_id = ? AND rel_path = ? AND position = ? AND finished = ? AND updated_at = ?`,
			unofferedSeq, r.user, libraryID, into, r.position, r.finished, r.updatedAt); err != nil {
			return err
		}
	}
	return nil
}

// carryListeningState hands every listener's state on one path (part.Path) to
// another (into), inside tx: a move (MoveDurableState) or one part of a join
// (JoinDurableState). Positions land on into's timeline (JoinPart.at; unchanged
// for a move); total is into's length (0 = unknown: each row takes where its
// part ends on into's timeline, JoinPart.end).
// Progress where the listener already has some on into merges by rule: a move
// takes the newer save (moveCarry), a join the furthest (joinCarry), a show
// folder renamed by hand the further place (showMoveCarry); a
// favourite lands once; an up-next entry or collection item already on into
// stays (with its position) and the carried one goes; a rating already on into
// is replaced only by a newer one (updated_at; a tie keeps into's), and so is a
// reader's place in the ebook (reading_progress).
//
// This is the one list of per-user path-keyed tables: add a table -> add a line
// (and, if it can be keyed on a folder, see carryFavourites; and a line in
// rekeyTables, the re-key's log of what it moves).
// The statements are spelled out rather than built as `"UPDATE "+table+...` on
// purpose: that concatenation trips gosec G202 (the project lints at a green
// baseline), and only the values are bound parameters here anyway.
func carryListeningState(ctx context.Context, tx *sql.Tx, libraryID int64, part JoinPart, into string, total float64,
	rule carryRule) error {
	return carryState(ctx, tx, libraryID, part, into, total, rule, carryAll, nil)
}

// carrySet is which of carryListeningState's tables a carry hands over: a move
// and a join carry them all; the re-key (RekeyPathState) only those its reason
// allows.
type carrySet uint8

const (
	// carryTimeline: the rows whose numbers are places on the path's timeline
	// (progress, bookmarks, notes, history, sessions, Sync v2's events) and the
	// rows that follow them (daily roll-ups, an import's prior progress).
	carryTimeline carrySet = 1 << iota
	// carryBookLevel: the rows about the book as a whole, read at the book that
	// holds a path (BookPathAt): list entries, ratings, the ebook reader's place.
	carryBookLevel
	// carryFavs: favourites, kept on a track as a track row's heart (server#210).
	carryFavs

	carryAll = carryTimeline | carryBookLevel | carryFavs
)

// carryState is carryListeningState for the tables in set only, leaving the
// rows of the listeners in keep where they are (the re-key's: a listener who
// can't reach into keeps their own; nil for a move or a join, which carry
// every listener's).
func carryState(ctx context.Context, tx *sql.Tx, libraryID int64, part JoinPart, into string, total float64,
	rule carryRule, set carrySet, keep []int64) error {
	if part.Path == into {
		return nil // nothing to carry (and the delete-after-copy below would lose it)
	}
	keep, kept, err := idList(keep)
	if err != nil {
		return err
	}
	if set&carryTimeline != 0 {
		if err := carryProgress(ctx, tx, libraryID, part, into, total, rule, keep, kept); err != nil {
			return err
		}
		if err := carryStmts(ctx, tx, libraryID, part, into, total, kept, timelineCarries); err != nil {
			return err
		}
	}
	if set&carryBookLevel != 0 {
		if err := carryStmts(ctx, tx, libraryID, part, into, total, kept, bookLevelCarries); err != nil {
			return err
		}
	}
	if set&carryFavs != 0 {
		return carryStmts(ctx, tx, libraryID, part, into, total, kept, favouriteCarries)
	}
	return nil
}

// carryKept and carryKeptItems end a carry statement's WHERE: a row of a
// listener in ?8 (a JSON array of ids, idList's; "[]" for none) stays; a
// collection item is its collection owner's.
const (
	carryKept      = ` AND user_id NOT IN (SELECT value FROM json_each(?8))`
	carryKeptItems = ` AND collection_id NOT IN (
	    SELECT c.id FROM collections c JOIN json_each(?8) k ON k.value = c.user_id)`
)

// carryStmts runs one group of carryState's statements, each bound to the same
// numbered parameters: ?1 into, ?2 the part's offset, ?3 total, ?4 the library,
// ?5 the part's path, ?6 whether it ends the book, ?7 its length, ?8 the
// listeners whose rows stay (carryKept).
func carryStmts(ctx context.Context, tx *sql.Tx, libraryID int64, part JoinPart, into string, total float64,
	kept string, stmts []string) error {
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(ctx, stmt, into, part.Offset, total, libraryID, part.Path, part.Last,
			part.Duration, kept); err != nil {
			return err
		}
	}
	return nil
}

// timelineCarries are carryTimeline's statements bar progress (carryProgress).
var timelineCarries = []string{
	`UPDATE bookmarks SET rel_path = ?1, position = position + ?2 WHERE library_id = ?4 AND rel_path = ?5` + carryKept,
	`UPDATE notes SET rel_path = ?1, position = position + ?2 WHERE library_id = ?4 AND rel_path = ?5` + carryKept,
	`UPDATE listening_history SET rel_path = ?1, from_pos = from_pos + ?2, to_pos = to_pos + ?2
		  WHERE library_id = ?4 AND rel_path = ?5` + carryKept,
	// A session that finished a part finished the joined book only when the
	// part ends it (JoinPart.Last). Its length is the joined book's, or with that
	// unknown where its part ends (JoinPart.end; SET reads the old end_pos).
	`UPDATE listening_sessions SET rel_path = ?1, start_pos = start_pos + ?2, end_pos = end_pos + ?2,
		        duration = CASE WHEN ?3 > 0 THEN MAX(duration, ?3)
		                        WHEN ?7 > 0 THEN ?2 + MAX(?7, end_pos)
		                        WHEN ?2 > 0 THEN ?2 + MAX(duration, end_pos)
		                        ELSE duration END,
		        finished = finished AND ?6
		  WHERE library_id = ?4 AND rel_path = ?5` + carryKept,
	`UPDATE listening_daily SET rel_path = ?1 WHERE library_id = ?4 AND rel_path = ?5` + carryKept,
	// Sync v2's event log (0061): its places land on into's timeline.
	`UPDATE listening_events SET rel_path = ?1, from_pos = from_pos + ?2, to_pos = to_pos + ?2
		  WHERE library_id = ?4 AND rel_path = ?5` + carryKept,
	// What an import changed on the path (catalog/imports.go), so an undo still
	// finds the row; an import that also changed into keeps that entry.
	`UPDATE OR IGNORE import_progress_prior SET rel_path = ?1 WHERE library_id = ?4 AND rel_path = ?5` + carryKept,
	`DELETE FROM import_progress_prior WHERE library_id = ?4 AND rel_path = ?5` + carryKept,
}

// bookLevelCarries are carryBookLevel's statements.
var bookLevelCarries = []string{
	// Lists (orderedList): a list already holding into keeps that entry.
	`UPDATE OR IGNORE up_next SET rel_path = ?1 WHERE library_id = ?4 AND rel_path = ?5` + carryKept,
	`DELETE FROM up_next WHERE library_id = ?4 AND rel_path = ?5` + carryKept,
	`UPDATE OR IGNORE collection_items SET rel_path = ?1 WHERE library_id = ?4 AND rel_path = ?5` + carryKeptItems,
	`DELETE FROM collection_items WHERE library_id = ?4 AND rel_path = ?5` + carryKeptItems,
	// Ratings: the newer updated_at wins, whole (as a move's progress,
	// mergeNewest); a tie keeps into's.
	`INSERT INTO ratings(user_id, library_id, rel_path, rating, note, created_at, updated_at)
		 SELECT user_id, library_id, ?1, rating, note, created_at, updated_at
		   FROM ratings WHERE library_id = ?4 AND rel_path = ?5` + carryKept + `
		 ON CONFLICT(user_id, library_id, rel_path) DO UPDATE SET
		     rating = excluded.rating, note = excluded.note,
		     created_at = excluded.created_at, updated_at = excluded.updated_at
		   WHERE excluded.updated_at > ratings.updated_at`,
	`DELETE FROM ratings WHERE library_id = ?4 AND rel_path = ?5` + carryKept,
	// A reader's place in the ebook: the newer updated_at wins, whole, as a
	// rating does (a tie keeps into's), under a version above both, so a save
	// that saw either row diverges from the carried one.
	`INSERT INTO reading_progress(user_id, library_id, rel_path, cfi, progression, version,
		     device_id, device_name, updated_at)
		 SELECT user_id, library_id, ?1, cfi, progression, version, device_id, device_name, updated_at
		   FROM reading_progress WHERE library_id = ?4 AND rel_path = ?5` + carryKept + `
		 ON CONFLICT(user_id, library_id, rel_path) DO UPDATE SET
		     cfi = CASE WHEN excluded.updated_at > reading_progress.updated_at THEN excluded.cfi ELSE reading_progress.cfi END,
		     progression = CASE WHEN excluded.updated_at > reading_progress.updated_at
		                        THEN excluded.progression ELSE reading_progress.progression END,
		     device_id = CASE WHEN excluded.updated_at > reading_progress.updated_at
		                      THEN excluded.device_id ELSE reading_progress.device_id END,
		     device_name = CASE WHEN excluded.updated_at > reading_progress.updated_at
		                        THEN excluded.device_name ELSE reading_progress.device_name END,
		     updated_at = MAX(excluded.updated_at, reading_progress.updated_at),
		     version = MAX(excluded.version, reading_progress.version) + 1`,
	`DELETE FROM reading_progress WHERE library_id = ?4 AND rel_path = ?5` + carryKept,
}

// carryFavourites hands every listener's favourite on one path to another, inside
// tx, landing once where a listener already favourited it. It is the one table of
// carryListeningState that can also be keyed on a navigation folder, so a folder
// rename carries it too (MoveFolderFavourites).
func carryFavourites(ctx context.Context, tx *sql.Tx, libraryID int64, from, into string) error {
	return carryStmts(ctx, tx, libraryID, JoinPart{Path: from}, into, 0, "[]", favouriteCarries)
}

// favouriteCarries are carryFavs' statements (carryStmts' parameters).
var favouriteCarries = []string{
	`INSERT OR IGNORE INTO favourites(user_id, library_id, rel_path, created_at)
	 SELECT user_id, library_id, ?1, created_at FROM favourites WHERE library_id = ?4 AND rel_path = ?5` + carryKept,
	`DELETE FROM favourites WHERE library_id = ?4 AND rel_path = ?5` + carryKept,
}

// listenerProgress is one listener's progress row on a path, with its device
// name (in the Progress, so it follows the merge's winner) and the time of its
// last finish-state change.
type listenerProgress struct {
	user int64
	UserProgress
	finishChangedAt sql.NullString
}

// progressOn reads every listener's progress on one path.
func progressOn(ctx context.Context, tx *sql.Tx, libraryID int64, relPath string) ([]listenerProgress, error) {
	return queryRows(ctx, tx, func(rows *sql.Rows, r *listenerProgress) error {
		var (
			err        error
			deviceName string
		)
		r.UserProgress, err = scanUserProgress(rows, &r.user, &deviceName, &r.finishChangedAt)
		r.DeviceName = deviceName
		return err
	}, `SELECT `+userProgressColumns+`, p.user_id, p.device_name, p.finish_changed_at FROM progress p
	      LEFT JOIN books b ON b.library_id = p.library_id AND b.rel_path = p.rel_path
	     WHERE p.library_id = ? AND p.rel_path = ?`, libraryID, relPath)
}

// newerFinishChange is the later of two finish_changed_at values (NULL none).
func newerFinishChange(a, b sql.NullString) sql.NullString {
	if !a.Valid || (b.Valid && parseSessionTime(b.String).After(parseSessionTime(a.String))) {
		return b
	}
	return a
}

// carryProgress moves every listener's progress on part.Path to into, placed on
// into's timeline (JoinPart.at), merged with any they already have there
// (rule), but the progress of a listener in keep (kept: the same, as
// carryKept binds it).
func carryProgress(ctx context.Context, tx *sql.Tx, libraryID int64, part JoinPart, into string, total float64,
	rule carryRule, keep []int64, kept string) error {
	from, err := progressOn(ctx, tx, libraryID, part.Path)
	if err != nil {
		return err
	}
	from = slices.DeleteFunc(from, func(r listenerProgress) bool { return slices.Contains(keep, r.user) })
	if len(from) == 0 {
		return nil
	}
	have, err := progressOn(ctx, tx, libraryID, into)
	if err != nil {
		return err
	}
	existing := make(map[int64]listenerProgress, len(have))
	for _, r := range have {
		existing[r.user] = r
	}
	for _, r := range from {
		p := r.UserProgress
		finishChanged := r.finishChangedAt
		p.Position, p.Finished = part.at(p.Position, p.Finished)
		if total <= 0 {
			p.Duration = part.end(p.Position, p.Duration)
		}
		if !p.Finished {
			p.FinishedAt = nil
		}
		// The carry is an explicit write (edit_version): a Stay on a base of
		// either row is then a plain jump (staysWin). A merge writes a version
		// above both; a row carried alone keeps its version (an import's undo
		// still finds it as the import wrote it, sameProgress) and records the
		// write one above it, so a Stay on that version is one too (server#415).
		editVersion := p.Version + 1
		if cur, ok := existing[r.user]; ok {
			p = rule.merge(cur.UserProgress, p)
			finishChanged = newerFinishChange(cur.finishChangedAt, finishChanged)
			editVersion = p.Version
		}
		if total > 0 {
			p.Duration = total
		}
		if p.Finished && p.FinishedAt == nil {
			at := p.UpdatedAt // a finish never dated: the save that holds it
			if t, err := time.Parse(time.RFC3339, at); err == nil {
				at = t.UTC().Format(time.RFC3339)
			}
			p.FinishedAt = &at
		}
		// The device name follows the merge's winner and the newer finish-state
		// change is kept; an offered place (other_place) and a device's span chain
		// (span_at, 0062) are dropped: they were on the old path's timeline. The
		// guard (migration 0085) takes an Audible account's device off the row;
		// a move names it again when the place is unchanged (carryRule).
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO progress(user_id, library_id, rel_path, position, duration, finished,
			     playback_speed, version, device_id, updated_at, started_at, finished_at, device_name,
			     finish_changed_at, edit_version)
			 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			 ON CONFLICT(user_id, library_id, rel_path) DO UPDATE SET
			     position=excluded.position, duration=excluded.duration, finished=excluded.finished,
			     playback_speed=excluded.playback_speed, version=excluded.version,
			     device_id=excluded.device_id, updated_at=excluded.updated_at,
			     started_at=excluded.started_at, finished_at=excluded.finished_at,
			     device_name=excluded.device_name, finish_changed_at=excluded.finish_changed_at,
			     `+explicitWriteSet+`, `+clearOtherPlace,
			r.user, libraryID, into, p.Position, p.Duration, p.Finished, p.PlaybackSpeed, p.Version,
			p.DeviceID, p.UpdatedAt, p.StartedAt, p.FinishedAt, p.DeviceName, finishChanged, editVersion); err != nil {
			return err
		}
		if rule.keepsAudible && carriedAudiblePlace(r.UserProgress, p) {
			if err := nameAudibleDevice(ctx, tx, r.user, Ref{LibraryID: libraryID, Path: into},
				p.DeviceID, p.DeviceName); err != nil {
				return err
			}
		}
	}
	return carryStmts(ctx, tx, libraryID, part, into, total, kept,
		[]string{`DELETE FROM progress WHERE library_id = ?4 AND rel_path = ?5` + carryKept})
}

// carriedAudiblePlace reports whether a move wrote a row (written) holding the
// place an Audible account's sync left on the row it carried (from): the carried
// row won and its place is unchanged. The rename of a book's folder or a rescan's
// carry gives the account's place no new value, so the row stays the account's:
// offered back, the Bridge could push it over a rewind made in the Audible app
// since. A join never asks (carryRule.keepsAudible).
func carriedAudiblePlace(from, written UserProgress) bool {
	return IsAudibleDevice(from.DeviceID) && written.DeviceID == from.DeviceID &&
		written.Position == from.Position && written.Finished == from.Finished
}

// carryRule is how a carry treats one listener's progress: moveCarry for a move,
// joinCarry for a join, showMoveCarry for a show folder renamed by hand.
type carryRule struct {
	// merge is the row already on a path (have) merged with the row carried onto
	// it (carried).
	merge func(have, carried UserProgress) UserProgress
	// keepsAudible names an Audible account's device again on a carried row
	// holding its place unchanged (carriedAudiblePlace). Only a move does: a
	// joined part's place is on a longer book, even the first part's at offset 0,
	// and the joined book's Audible title (moveAudibleTitles) never gave it, so
	// the feed offers it and the Bridge decides.
	keepsAudible bool
}

var (
	moveCarry = carryRule{merge: mergeNewest, keepsAudible: true}
	joinCarry = carryRule{merge: mergeFurthest}
	// showMoveCarry is a show folder renamed by hand (MovePodcastShows).
	showMoveCarry = carryRule{merge: mergeUnseen, keepsAudible: true}
)

// mergeNewest is a move's merge: the newer save wins whole (IsNewer: updated_at,
// then version), under a version above both. A row already at a book's new path is
// another book's, left behind when it was removed; its position, or its finish,
// says nothing about the moved book, so it can't win by being further on.
func mergeNewest(have, carried UserProgress) UserProgress {
	out := have
	if IsNewer(carried.Progress, have.Progress) {
		out = carried
	}
	out.Version = max(have.Version, carried.Version) + 1
	return out
}

// mergeFurthest is a join's merge (the rows are parts of one book, on its
// timeline): the furthest position wins (finished over not, at the same place),
// with its speed, device and finish date; the result takes the newer save
// (IsNewer), the earlier start, and a version above both, so it is not older than
// either save it replaces.
func mergeFurthest(a, b UserProgress) UserProgress {
	if b.Position > a.Position || (b.Position == a.Position && b.Finished && !a.Finished) {
		return mergedOver(b, a)
	}
	return mergedOver(a, b)
}

// mergeUnseen is a show folder move's merge (showMoveCarry). The two rows are
// one episode's: the old folder's, and the one a listener made at the new folder
// while it already listed the episode and the move still waited (a feed.json
// read in a folder renamed by hand, feed.rerooter). Neither was made with the
// other seen, so they merge as Sync v2 resolves a save made without seeing the
// stored row (ResolvePlace on base 0): the further place is kept, whole, and a
// tie keeps the new folder's. The newer save does not win as in a move
// (mergeNewest): a play from the start at the new folder, where the episode
// showed no place, would replace the place the listener had got to. A finished
// row is the furthest there is, whatever its position (a finish applies whatever
// place it saw, syncRun.finish), so an episode marked played on either side
// stays played. Listening sync's backstop (resume_behind) has nothing left to
// add: it guards a last-write-wins save, and none of these is one. The result
// is stamped as mergeFurthest's (mergedOver), so a save a device still holds of
// the row not kept is not newer than it: that device's next span then diverges
// from the row or is a resume behind it.
func mergeUnseen(have, carried UserProgress) UserProgress {
	if have.Finished != carried.Finished {
		if carried.Finished {
			return mergedOver(carried, have)
		}
		return mergedOver(have, carried)
	}
	var unseen int64 // base 0: the row was not seen
	place := func(p UserProgress) Place {
		return Place{Progression: p.Position, DeviceID: p.DeviceID, UpdatedAt: p.UpdatedAt, Version: p.Version}
	}
	stored := place(have)
	if ResolvePlace(&stored, place(carried), &unseen) == PlaceApplyDiverged {
		return mergedOver(carried, have)
	}
	return mergedOver(have, carried)
}

// mergedOver is kept as it replaces both itself and other: with the newer
// save's time (IsNewer), the earlier start and a version above both, so it is
// not older than either save.
func mergedOver(kept, other UserProgress) UserProgress {
	out := kept
	if IsNewer(other.Progress, out.Progress) {
		out.UpdatedAt = other.UpdatedAt
	}
	out.Version = max(kept.Version, other.Version) + 1
	if other.StartedAt != nil && (out.StartedAt == nil || *other.StartedAt < *out.StartedAt) {
		out.StartedAt = other.StartedAt
	}
	return out
}

// moveBookState carries the book's own path-keyed state (enrichment, match
// hints, ignored issues, its ebook's KOReader ids, an admin's metadata and
// chapter edits, a custom cover, its recorded community match) from oldPath to
// newPath. Its Audible titles move with the per-user
// state instead (moveAudibleTitles).
func moveBookState(ctx context.Context, tx *sql.Tx, libraryID int64, oldPath, newPath string, now time.Time) error {
	if err := movePodcastState(ctx, tx, libraryID, oldPath, newPath); err != nil {
		return err
	}
	// book_enrichment is keyed on the book path too, so a move must carry the
	// attached ASIN/ISBN to the new path or the moved book silently loses it.
	if _, err := tx.ExecContext(ctx,
		`UPDATE OR REPLACE book_enrichment SET path = ? WHERE library_id = ? AND path = ?`,
		newPath, libraryID, oldPath); err != nil {
		return err
	}
	// So do its match hints (an Audiobookshelf import's identifiers).
	if _, err := tx.ExecContext(ctx,
		`UPDATE OR REPLACE book_hints SET path = ? WHERE library_id = ? AND path = ?`,
		newPath, libraryID, oldPath); err != nil {
		return err
	}
	// So does its community chapter check (the same audio, so the same fit).
	if _, err := tx.ExecContext(ctx,
		`UPDATE OR REPLACE community_chapters SET path = ? WHERE library_id = ? AND path = ?`,
		newPath, libraryID, oldPath); err != nil {
		return err
	}
	// So do the Health issues an admin ignored for it.
	if _, err := tx.ExecContext(ctx,
		`UPDATE OR REPLACE issue_ignores SET path = ? WHERE library_id = ? AND path = ?`,
		newPath, libraryID, oldPath); err != nil {
		return err
	}
	if err := moveDuplicateDecisions(ctx, tx, libraryID, oldPath, newPath); err != nil {
		return err
	}
	// So do its Bridge jobs (migration 0047).
	if err := bridge.MoveJobs(ctx, tx, libraryID, oldPath, newPath, now); err != nil {
		return err
	}
	// And its ebook's KOReader ids (0102), old ones too: a device's copy of the
	// file still names this book.
	if err := moveEbookHashes(ctx, tx, libraryID, oldPath, newPath); err != nil {
		return err
	}
	// An admin's edits (its chapter choice and edited chapters too), custom cover
	// and recorded community match (book_matches, the work the community values
	// were taken from) belong to the book and follow it as ONE set.
	// When the moved book has any of them, whatever the new path already carries in
	// those tables (stale rows from an earlier book there) is dropped first, in every
	// table, so nothing stale can merge into the moved book's set. A moved book with
	// none keeps the path's own rows, as any book appearing at that path would.
	var hasEdits bool
	if err := tx.QueryRowContext(ctx, `SELECT
		    EXISTS(SELECT 1 FROM book_overrides WHERE library_id = ?1 AND path = ?2)
		 OR EXISTS(SELECT 1 FROM chapter_overrides WHERE library_id = ?1 AND path = ?2)
		 OR EXISTS(SELECT 1 FROM chapter_choices WHERE library_id = ?1 AND path = ?2)
		 OR EXISTS(SELECT 1 FROM chapter_edits WHERE library_id = ?1 AND path = ?2)
		 OR EXISTS(SELECT 1 FROM book_covers WHERE library_id = ?1 AND path = ?2)
		 OR EXISTS(SELECT 1 FROM book_matches WHERE library_id = ?1 AND path = ?2)`,
		libraryID, oldPath).Scan(&hasEdits); err != nil {
		return err
	}
	if !hasEdits {
		return nil
	}
	for _, stmt := range []string{
		`DELETE FROM book_overrides WHERE library_id = ? AND path = ?`,
		`DELETE FROM chapter_overrides WHERE library_id = ? AND path = ?`,
		`DELETE FROM chapter_choices WHERE library_id = ? AND path = ?`,
		`DELETE FROM chapter_edits WHERE library_id = ? AND path = ?`,
		`DELETE FROM book_covers WHERE library_id = ? AND path = ?`,
		`DELETE FROM book_matches WHERE library_id = ? AND path = ?`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, libraryID, newPath); err != nil {
			return err
		}
	}
	for _, stmt := range []string{
		`UPDATE book_overrides SET path = ? WHERE library_id = ? AND path = ?`,
		`UPDATE chapter_overrides SET path = ? WHERE library_id = ? AND path = ?`,
		`UPDATE chapter_choices SET path = ? WHERE library_id = ? AND path = ?`,
		`UPDATE chapter_edits SET path = ? WHERE library_id = ? AND path = ?`,
		`UPDATE book_covers SET path = ? WHERE library_id = ? AND path = ?`,
		`UPDATE book_matches SET path = ? WHERE library_id = ? AND path = ?`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, newPath, libraryID, oldPath); err != nil {
			return err
		}
	}
	// The custom cover moved: each path's book now has other art.
	if err := refreshCoverArt(ctx, tx, libraryID, oldPath); err != nil {
		return err
	}
	return refreshCoverArt(ctx, tx, libraryID, newPath)
}

// AddBookmark stores a bookmark and returns it with its ID, and true. With a
// ClientID (capability bookmark_client_id) the add is idempotent: when the user
// already holds a bookmark with that id on the same book, it is returned as
// stored, with false, and nothing is saved (a replay whose first answer was
// lost); on another book it is ErrClientIDConflict. A deleted bookmark's id is
// free again. ErrInvalidClientID for an id that isn't a UUID, ErrInvalidPosition,
// ErrBookmarkNoteTooLong or ErrInvalidLabel for a bookmark checkBookmark refuses.
func (c *Catalog) AddBookmark(ctx context.Context, userID int64, b Bookmark) (*Bookmark, bool, error) {
	if err := checkBookmark(&b.Position, &b.Note, &b.Label); err != nil {
		return nil, false, err
	}
	if b.ClientID != "" && !clientIDPattern.MatchString(b.ClientID) {
		return nil, false, ErrInvalidClientID
	}
	b.CreatedAt = c.stamp() // fixed width: the all-books list orders by it as text
	created := true
	// One writer transaction, so a concurrent delete of the held row can't fall
	// between the insert that met it and the read of it.
	err := c.db.WithUserStateTx(ctx, "AddBookmark", func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx,
			`INSERT INTO bookmarks(user_id, library_id, rel_path, position, note, label, created_at, client_id)
			 VALUES(?,?,?,?,?,?,?,NULLIF(?, ''))
			 ON CONFLICT(user_id, client_id) WHERE client_id IS NOT NULL DO NOTHING
			 RETURNING id`,
			userID, b.LibraryID, b.Path, b.Position, b.Note, b.Label, b.CreatedAt, b.ClientID).Scan(&b.ID)
		if !errors.Is(err, sql.ErrNoRows) {
			return err // nil: a fresh save
		}
		created = false
		var held Bookmark
		if err := scanBookmark(tx.QueryRowContext(ctx, `SELECT `+bookmarkColumns+` FROM bookmarks
			WHERE user_id = ? AND client_id = ?`, userID, b.ClientID), &held); err != nil {
			return err
		}
		if held.Ref != b.Ref {
			return ErrClientIDConflict
		}
		b = held
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return &b, created, nil
}

// ListBookmarks returns a user's bookmarks for a book path ordered by position
// ([] when none).
func (c *Catalog) ListBookmarks(ctx context.Context, userID int64, ref Ref) ([]Bookmark, error) {
	return queryRows(ctx, c.db, func(rows *sql.Rows, b *Bookmark) error { return scanBookmark(rows, b) },
		`SELECT `+bookmarkColumns+` FROM bookmarks
		  WHERE user_id = ? AND library_id = ? AND rel_path = ? ORDER BY position`,
		userID, ref.LibraryID, ref.Path)
}

// DeleteBookmark removes a user's bookmark by ID.
func (c *Catalog) DeleteBookmark(ctx context.Context, userID, id int64) error {
	_, err := c.db.ExecUserState(ctx,
		`DELETE FROM bookmarks WHERE id = ? AND user_id = ?`, id, userID)
	return err
}

// AddNote stores a note and returns it with its ID. ErrNoteBodyTooLong or
// ErrInvalidPosition for a note checkNote refuses.
func (c *Catalog) AddNote(ctx context.Context, userID int64, n Note) (*Note, error) {
	if err := checkNote(&n.Body, &n.Position); err != nil {
		return nil, err
	}
	n.CreatedAt = c.stamp() // fixed width: the all-books list orders by it as text
	n.UpdatedAt = n.CreatedAt
	res, err := c.db.ExecUserState(ctx,
		`INSERT INTO notes(user_id, library_id, rel_path, position, body, created_at, updated_at)
		 VALUES(?,?,?,?,?,?,?)`, userID, n.LibraryID, n.Path, n.Position, n.Body, n.CreatedAt, n.UpdatedAt)
	if err != nil {
		return nil, err
	}
	n.ID, _ = res.LastInsertId()
	return &n, nil
}

// ListNotes returns a user's notes for a book path ordered by position ([] when
// none).
func (c *Catalog) ListNotes(ctx context.Context, userID int64, ref Ref) ([]Note, error) {
	return queryRows(ctx, c.db, func(rows *sql.Rows, n *Note) error { return scanNote(rows, n) },
		`SELECT `+noteColumns+` FROM notes
		  WHERE user_id = ? AND library_id = ? AND rel_path = ? ORDER BY position`,
		userID, ref.LibraryID, ref.Path)
}

// DeleteNote removes a user's note by ID.
func (c *Catalog) DeleteNote(ctx context.Context, userID, id int64) error {
	_, err := c.db.ExecUserState(ctx, `DELETE FROM notes WHERE id = ? AND user_id = ?`, id, userID)
	return err
}

// AddHistory records a listening-history span. The client's start and end are
// stored in the fixed-width UTC millisecond form (c.stamp), since the all-books
// history orders by ended_at as text (historySpan; never refused: shipped players
// send what they send).
func (c *Catalog) AddHistory(ctx context.Context, userID int64, ref Ref, from, to float64, startedAt, endedAt string) error {
	startedAt, endedAt = c.historySpan(startedAt, endedAt)
	_, err := c.db.ExecUserState(ctx,
		`INSERT INTO listening_history(user_id, library_id, rel_path, from_pos, to_pos, started_at, ended_at)
		 VALUES(?,?,?,?,?,?,?)`, userID, ref.LibraryID, ref.Path, from, to, startedAt, endedAt)
	return err
}

// historySpan is AddHistory's normalisation of a client's span times: RFC3339
// (any fraction, any offset) to c.stamp's form. When only one side parses, the
// other takes it (a zero-length span there), so the span never starts after it
// ends; when neither does, both are the server's time now.
func (c *Catalog) historySpan(startedAt, endedAt string) (string, string) {
	start, startErr := time.Parse(time.RFC3339Nano, startedAt)
	end, endErr := time.Parse(time.RFC3339Nano, endedAt)
	switch {
	case startErr == nil && endErr == nil:
		return formatSessionTime(start), formatSessionTime(end)
	case startErr == nil:
		return formatSessionTime(start), formatSessionTime(start)
	case endErr == nil:
		return formatSessionTime(end), formatSessionTime(end)
	}
	now := c.stamp()
	return now, now
}

// History is a recorded listening span.
type History struct {
	ID int64 `json:"id"`
	Ref
	From      float64 `json:"from_pos"`
	To        float64 `json:"to_pos"`
	StartedAt string  `json:"started_at"`
	EndedAt   string  `json:"ended_at"`
}

// clampPageLimit is a list's page size: limit, at most 500; 100 when it is
// absent (0) or negative.
func clampPageLimit(limit int) int {
	if limit <= 0 {
		return 100
	}
	return min(limit, 500)
}

// historyColumns are the columns of a History, in scanHistory's order.
const historyColumns = `id, library_id, rel_path, from_pos, to_pos, started_at, ended_at`

func scanHistory(row interface{ Scan(...any) error }, h *History) error {
	return row.Scan(&h.ID, &h.LibraryID, &h.Path, &h.From, &h.To, &h.StartedAt, &h.EndedAt)
}

// ListHistory returns a user's listening history for a book path, newest first
// ([] when none).
func (c *Catalog) ListHistory(ctx context.Context, userID int64, ref Ref, limit int) ([]History, error) {
	return queryRows(ctx, c.db, func(rows *sql.Rows, h *History) error { return scanHistory(rows, h) },
		`SELECT `+historyColumns+` FROM listening_history
		  WHERE user_id = ? AND library_id = ? AND rel_path = ? ORDER BY ended_at DESC, id DESC LIMIT ?`,
		userID, ref.LibraryID, ref.Path, clampPageLimit(limit))
}
