package catalog

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// The books whose transcripts the paired Bridge still holds (Bridge Phase 3d,
// migration 0101): a read-along from the narration reuses a kept transcript
// rather than transcribing the book again, which only the Bridge can know, so
// it reports the list (PUT /bridge/transcripts, a full replace) and the
// read-along estimate reads it. A hint, never the truth: the job's own check
// at its start is. Path-keyed, no FK to the index; a user-state write
// (store's userStateTables), so a report never empties the list caches.

// BridgeTranscript is one book whose transcript the Bridge holds, until when
// (UTC).
type BridgeTranscript struct {
	LibraryID int64
	Path      string
	Until     time.Time
}

// PutBridgeTranscripts replaces the whole list with rows, in one transaction.
// A row naming a library this server doesn't have is left out (the Bridge's
// view may lag a library's removal).
func (c *Catalog) PutBridgeTranscripts(ctx context.Context, rows []BridgeTranscript) error {
	return c.db.WithUserStateTx(ctx, "PutBridgeTranscripts", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM bridge_transcripts`); err != nil {
			return err
		}
		for _, r := range rows {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO bridge_transcripts(library_id, rel_path, until)
				 SELECT ?1, ?2, ?3 WHERE EXISTS(SELECT 1 FROM libraries WHERE id = ?1)
				 ON CONFLICT(library_id, rel_path) DO UPDATE SET until = MAX(until, excluded.until)`,
				r.LibraryID, r.Path, r.Until.UTC().Format(time.RFC3339)); err != nil {
				return err
			}
		}
		return nil
	})
}

// BridgeTranscriptUntil is when the Bridge last said it stops holding the
// transcript of the book at bookPath, ok false when it named no such book.
func (c *Catalog) BridgeTranscriptUntil(ctx context.Context, libraryID int64, bookPath string) (until time.Time, ok bool, err error) {
	var raw string
	err = c.db.QueryRowContext(ctx, `SELECT until FROM bridge_transcripts WHERE library_id = ? AND rel_path = ?`,
		libraryID, bookPath).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	until, err = time.Parse(time.RFC3339, raw)
	return until, err == nil, err
}
