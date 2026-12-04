package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"time"
)

// AutoMatchState survives restarts. A nil cursor means matching on add was off.
// LibriVox refreshes are queued independently of that switch.
type AutoMatchState struct {
	AfterID    *int64             `json:"after_id,omitempty"`
	Refresh    []AutoMatchRefresh `json:"refresh,omitempty"`
	RetryAfter time.Time          `json:"retry_after,omitzero"`
}

// AutoMatchRefresh binds the queued path to the recording the admin chose.
type AutoMatchRefresh struct {
	Ref
	WorkID      string `json:"work_id"`
	RecordingID string `json:"recording_id"`
	JobID       int64  `json:"job_id"`
}

func (c *Catalog) AutoMatchState(ctx context.Context) (AutoMatchState, error) {
	return getServerState[AutoMatchState](ctx, c.db, "auto_match")
}

// UpdateAutoMatch merges a change with the current queue, cursor and retry time.
// A Bridge completion can queue another path while a batch is finishing.
func (c *Catalog) UpdateAutoMatch(ctx context.Context, change func(*AutoMatchState)) error {
	return c.db.WithTx(ctx, "UpdateAutoMatch", func(tx *sql.Tx) error {
		return c.updateAutoMatch(ctx, tx, change)
	})
}

func (c *Catalog) updateAutoMatch(ctx context.Context, tx *sql.Tx, change func(*AutoMatchState)) error {
	s, err := getServerState[AutoMatchState](ctx, tx, "auto_match")
	if err != nil {
		return err
	}
	change(&s)
	return putServerState(ctx, tx, "auto_match", s, c.stamp())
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

// newBookMatchWhere defines the on-add selection policy. Health excludes
// effective identifiers and accepted matches. A file's own ASIN/ISBN is
// stored as a hint, so leave those books to the admin as well.
func newBookMatchWhere() string {
	return issueBookWhere(IssueUnmatched) + ` AND b.id > ?3 AND b.tag_asin = '' AND b.tag_isbn = ''`
}

func (c *Catalog) CountUnmatchedAfter(ctx context.Context, afterID int64) (int, error) {
	var n int
	err := c.db.QueryRowContext(ctx, `SELECT count(*) FROM books b`+newBookMatchWhere(), 0, IssueUnmatched, afterID).Scan(&n)
	return n, err
}

// UnmatchedBooksAfter returns the candidates and the highest id listed. When
// only excluded rows arrived, return the end of that snapshot so a later
// Unlink or identifier edit cannot make those rows newly added books.
func (c *Catalog) UnmatchedBooksAfter(ctx context.Context, afterID int64) ([]Book, int64, error) {
	var books []Book
	last := afterID
	err := c.db.WithReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		books, err = queryRows(ctx, tx, scanMatchSubject, `SELECT `+matchSubjectCols+` FROM books b`+matchSubjectJoin+newBookMatchWhere()+` ORDER BY b.id`, 0, IssueUnmatched, afterID)
		if err != nil {
			return err
		}
		if len(books) > 0 {
			last = books[len(books)-1].ID
			return nil
		}
		return tx.QueryRowContext(ctx, `SELECT MAX(?, COALESCE(MAX(id),0)) FROM books`, afterID).Scan(&last)
	})
	return books, last, err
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
