package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"time"
)

// autoMatchKey is the server_state row holding AutoMatchState.
const autoMatchKey = "auto_match"

// AutoMatchState survives restarts. A nil cursor means matching on add was off.
// LibriVox refreshes are queued independently of that switch.
type AutoMatchState struct {
	AfterID    *int64             `json:"after_id,omitempty"`
	Identified []int64            `json:"identified,omitempty"` // new books awaiting the identifier refresh after a mixed batch
	Refresh    []AutoMatchRefresh `json:"refresh,omitempty"`
	Failed     []AutoMatchFailed  `json:"failed,omitempty"`
	RetryAfter time.Time          `json:"retry_after,omitzero"`
	// RetryReason is the failed run's error code (matchrun's) behind RetryAfter.
	RetryReason string `json:"retry_reason,omitempty"`
}

// AutoMatchFailed is a new book the cursor passed whose lookup (or apply)
// failed without an outage: a later automatic run asks for it again, from At, until it has
// failed too often (automatch's retry limit).
type AutoMatchFailed struct {
	ID    int64     `json:"id"`
	Tries int       `json:"tries"`
	At    time.Time `json:"at"`
}

// AutoMatchRefresh binds the queued path to the recording the admin chose.
type AutoMatchRefresh struct {
	Ref
	WorkID      string `json:"work_id"`
	RecordingID string `json:"recording_id"`
	JobID       int64  `json:"job_id"`
}

func (c *Catalog) AutoMatchState(ctx context.Context) (AutoMatchState, error) {
	return getServerState[AutoMatchState](ctx, c.db, autoMatchKey)
}

// UpdateAutoMatch merges a change with the current queue, cursor and retry time.
// A Bridge completion can queue another path while a batch is finishing.
func (c *Catalog) UpdateAutoMatch(ctx context.Context, change func(*AutoMatchState)) error {
	return c.db.WithTx(ctx, "UpdateAutoMatch", func(tx *sql.Tx) error {
		return c.updateAutoMatch(ctx, tx, change)
	})
}

func (c *Catalog) updateAutoMatch(ctx context.Context, tx *sql.Tx, change func(*AutoMatchState)) error {
	s, err := getServerState[AutoMatchState](ctx, tx, autoMatchKey)
	if err != nil {
		return err
	}
	change(&s)
	return putServerState(ctx, tx, autoMatchKey, s, c.stamp())
}

// queueAutoRefresh is part of the transaction accepting the recording. Replacing
// a queued fetch at the same path also replaces the identity a refresh expects.
func (c *Catalog) queueAutoRefresh(ctx context.Context, tx *sql.Tx, refresh AutoMatchRefresh) error {
	return c.updateAutoMatch(ctx, tx, func(s *AutoMatchState) {
		i := slices.IndexFunc(s.Refresh, func(q AutoMatchRefresh) bool { return q.Ref == refresh.Ref })
		if i < 0 {
			s.Refresh = append(s.Refresh, refresh)
		} else {
			s.Refresh[i] = refresh
		}
	})
}

func (c *Catalog) LastBookID(ctx context.Context) (int64, error) {
	var id int64
	err := c.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM books`).Scan(&id)
	return id, err
}

// ArrivalIdentifiers are a newly indexed book's own identifiers, an
// Audiobookshelf metadata.json's included, which an automatic refresh looks up.
// A file tag's ASIN or ISBN is only a hint (0067): such a book goes through the
// match run, where a hint is confident only while the title and series agree,
// and one the community doesn't know still leaves the title search.
type ArrivalIdentifiers struct {
	ASIN string `json:"asin,omitempty"`
	ISBN string `json:"isbn,omitempty"`
}

func (b *Book) ArrivalIdentifiers() ArrivalIdentifiers {
	return ArrivalIdentifiers{b.ASIN, b.ISBN}
}

// The two on-add runs share the same window and skip accepted or ignored books.
const newBookMatchWhere = ` WHERE ` + inBookLibrary + ` AND bm.work_id IS NULL AND NOT ` + ignoredExpr

func (c *Catalog) CountNewBooksAfter(ctx context.Context, afterID int64) (int, error) {
	var n int
	err := c.db.QueryRowContext(ctx, `SELECT count(*) FROM books b`+bookMatchJoin+newBookMatchWhere+` AND b.id > ?`, IssueUnmatched, afterID).Scan(&n)
	return n, err
}

// NewBooksAfter reads the books and the end of their snapshot together, so
// excluded rows also leave the window once the batch has been handled.
func (c *Catalog) NewBooksAfter(ctx context.Context, afterID int64) ([]Book, int64, error) {
	var books []Book
	var last int64
	err := c.db.WithReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		books, err = queryRows(ctx, tx, scanMatchSubject, `SELECT `+matchSubjectCols+` FROM books b`+matchSubjectJoin+newBookMatchWhere+` AND b.id > ? ORDER BY b.id`, IssueUnmatched, afterID)
		if err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT MAX(?, COALESCE(MAX(id),0)) FROM books`, afterID).Scan(&last)
	})
	return books, last, err
}

// IdentifiedArrivals rechecks the unprocessed half of a mixed batch. A book
// removed, ignored, matched by hand or stripped of its identifier drops out.
func (c *Catalog) IdentifiedArrivals(ctx context.Context, ids []int64) ([]Book, error) {
	return c.newBooksIn(ctx, ids, ` AND (b.asin <> '' OR b.isbn <> '')`)
}

// FailedArrivals rechecks books whose automatic lookup failed. A book removed,
// ignored or matched since drops out.
func (c *Catalog) FailedArrivals(ctx context.Context, ids []int64) ([]Book, error) {
	return c.newBooksIn(ctx, ids, "")
}

func (c *Catalog) newBooksIn(ctx context.Context, ids []int64, filter string) ([]Book, error) {
	raw, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	return queryRows(ctx, c.db, scanMatchSubject, `SELECT `+matchSubjectCols+` FROM books b`+matchSubjectJoin+newBookMatchWhere+`
		AND b.id IN (SELECT value FROM json_each(?))`+filter+` ORDER BY b.id`, IssueUnmatched, string(raw))
}

// MatchRunFailedBooks lists the books whose lookup failed in run runID, and
// those whose apply failed (an edit refused or cut short by the database): the
// on-add cursor passes both, so a later automatic run asks for them again.
func (c *Catalog) MatchRunFailedBooks(ctx context.Context, runID int64) ([]int64, error) {
	return queryRows(ctx, c.db, func(rows *sql.Rows, id *int64) error { return rows.Scan(id) },
		`SELECT b.id FROM match_run_items i JOIN books b ON b.library_id = i.library_id AND b.rel_path = i.path
		  WHERE i.run_id = ? AND (i.outcome = ? OR i.applied = ?) ORDER BY b.id`, runID, OutcomeError, ItemFailed)
}

// MatchedBooksAt reads the recorded identities at queued LibriVox paths.
// Unlinked and removed books drop out before the refresh asks the service.
func (c *Catalog) MatchedBooksAt(ctx context.Context, refs []AutoMatchRefresh) ([]Book, error) {
	raw, err := json.Marshal(refs)
	if err != nil {
		return nil, err
	}
	return queryRows(ctx, c.db, scanMatchSubject, `SELECT `+matchSubjectCols+` FROM json_each(?) q
 JOIN books b ON b.library_id = json_extract(q.value,'$.library_id') AND b.rel_path = json_extract(q.value,'$.path')`+matchSubjectJoin+`
 WHERE `+inBookLibrary+` AND bm.work_id = json_extract(q.value,'$.work_id') AND bm.recording_id = json_extract(q.value,'$.recording_id')`, string(raw))
}

// auditWorkingAutoRuns records each automatic run in the transaction that finishes
// it, including startup recovery. A later admin apply of its held items can
// also be interrupted. Keep the original system action and its original counts.
func (c *Catalog) auditWorkingAutoRuns(ctx context.Context, tx *sql.Tx, id int64, only bool) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO audit_events(at,via,action,details)
  SELECT ?, ?, 'book.match_auto', json_object(
   'run',r.id,'mode',r.mode,'books',r.total,
   'applied',(SELECT count(*) FROM match_run_items WHERE run_id=r.id AND applied='applied'),
   'held',(SELECT count(*) FROM match_run_items WHERE run_id=r.id AND outcome='review'))
  FROM match_runs r WHERE r.auto=1 AND r.status IN (?, ?) AND (r.id = ?) = ?
  AND NOT EXISTS (SELECT 1 FROM audit_events a WHERE a.at >= substr(r.started_at,1,19)
    AND a.action='book.match_auto' AND json_extract(a.details,'$.run')=r.id)`, c.stamp(), ViaSystem, MatchMatching, MatchApplying, id, only)
	return err
}
