package store

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"testing"
	"time"
)

// User-state writes (server#258). Listening writes all the time: a progress
// save and its session every few seconds per listener, a token's last-seen
// touch, history, bookmarks, the Bridge's heartbeat and its jobs' progress.
// None of them changes what the content caches answer (the player's lists, the
// admin's book pages and Health, the library and token caches), bar a touched
// token's own row in the token cache, which the touch drops itself
// (auth.Service.resolve), so they go through ExecUserState or WithUserStateTx,
// which leave the content generation (ContentGeneration) where it was, and
// those caches warm.
//
// The classification is checked, not trusted: while a user-state write runs,
// SQLite's pre-update hook sees every row it changes (its triggers' and
// foreign-key actions' too), and the write moves the content generation like
// any other when one of them is outside its table's rule in userStateTables.
// So a misfiled write can only empty the caches, never leave a stale answer in
// them. A change to a table the list doesn't name at all is a misfiling:
// logged, and a panic in a test binary, so a test exercising the path fails.

// tableRule is what a user-state write may change in one table and stay user
// state.
type tableRule struct {
	// rows: inserting and deleting rows is user state. Without it only an
	// UPDATE is, and a new or removed row moves the content generation.
	rows bool
	// listeners: a new or removed row (rows must be set) moves the listener
	// generation (DB.ListenerGeneration), what the Health summary also keys on.
	listeners bool
	// free, when not nil, are the only columns an UPDATE may change (by value)
	// and stay user state; nil is any column.
	free []string
	// watched are the column indexes outside free, in the table's order
	// (userStateRules fills it from the schema); nil when free is.
	watched []int
}

// userStateTables are the tables a user-state write may change, each with its
// rule. User state here is what no content cache reads, not the data model's
// durable per-user state: the community metadata cache (meta_cache, derived)
// and the console's bell (server_events) are listed, favourites and goals are
// not. No content cache reads what a rule lets through, bar the token cache,
// whose touch drops the row it changed, and the Health summary and its
// duplicates, which read which progress rows exist and key on the listener
// generation too; a new cache that would needs a key of its own, or that table
// out of the list (CONVENTIONS.md, Content generation).
var userStateTables = map[string]tableRule{
	// A progress row's fields are no list's. A new or removed row changes who
	// listens to each copy, which the Health summary and its duplicates read
	// (catalog.duplicateSets ranks copies by it), so it moves the listener
	// generation they key on as well (server#263), not the content one every
	// list keys on: a listener starting a book no longer empties the lists. A
	// re-keyed row (an UPDATE of user_id, library_id or rel_path) is content,
	// so the key is watched, and only the key (TestUserStateProgressWatchesItsKey:
	// a new column belongs here, or every sync span empties the caches).
	"progress": {rows: true, listeners: true, free: []string{"position", "duration", "finished", "playback_speed", "version", "device_id",
		"updated_at", "started_at", "finished_at", "device_name", "finish_changed_at", "other_position",
		"other_device_id", "other_device_name", "other_at", "other_version", "span_at", "span_version",
		"change_seq", "stay_version", "edit_version", "last_span_end", "last_span_pos", "last_span_version"}},
	// The one-row counter progress.change_seq is drawn from (migration 0066):
	// bumped by the progress and audible_titles triggers, read by no cache.
	"progress_change_counter": {free: []string{"seq"}},
	// Sync v2's event log (catalog.SyncListening, migration 0061): read only by
	// the sync itself, never by a content cache.
	"listening_events":   {rows: true},
	"listening_sessions": {rows: true},
	"listening_history":  {rows: true},
	"bookmarks":          {rows: true},
	"notes":              {rows: true},
	"ratings":            {rows: true},
	"up_next":            {rows: true},
	"reading_progress":   {rows: true},
	"server_events":      {rows: true},
	"meta_cache":         {rows: true},

	// KOReader's document ids (catalog.RecordEbookHash, migration 0102):
	// read only by KOReader sync, never by a content cache.
	"ebook_hashes": {rows: true},

	// The notification outbox (migration 0089): what each destination is still
	// owed, read only by internal/notify.
	"notify_outbox": {rows: true},

	// Upcoming releases (internal/upcoming, migration 0059): derived from the
	// books and the community metadata, read only by GET /me/upcoming and the
	// job itself, never by a content cache. The daily run rewrites them
	// (upcoming_announced is its memory of the works it announced).
	//
	// upcoming_owned is the exception: a book's work_id (catalog.workIDExpr,
	// server#241) rides on every list book while its id_key is the book's
	// identifiers' key, so a new or removed row, or a changed work_id or id_key,
	// is content; a run that only looks a book up again (checked_at) is not.
	"upcoming_owned":     {free: []string{"checked_at"}},
	"upcoming_series":    {rows: true},
	"meta_series":        {rows: true},
	"upcoming_items":     {rows: true},
	"upcoming_announced": {rows: true},
	// The works a book holds by title or position (migration 0104): read only
	// by catalog.UpcomingOwnedWorks, for GET /me/upcoming and the job.
	"upcoming_held": {rows: true},
	// The daily report of unknown Audible ASINs (internal/coverage, migration
	// 0068): the job's own memory of what it looked up and sent. The Health
	// summary's unknown_asin kind (catalog.IssueUnknownASIN, in the list cache)
	// reads which ASINs are unknown, so a row added or removed, or its answer
	// (unknown) changed, moves the generation; a lookup that only renews when it
	// was checked or sent does not (server#370).
	"unknown_asin_reports": {free: []string{"checked_at", "sent_at"}},
	// Audible (Bridge Phase 4a, migration 0063): a poll's titles
	// (catalog.PutAudibleTitles) and an account's poll times, read only by the
	// console's Audible routes and the scheduler, never by a content cache. An
	// account mapped, re-mapped or removed (its other columns, its rows) moves
	// the generation; its first complete poll sets policy_since (Phase 4b), and
	// its sync's times (Phase 4c: sync_queued_at, last_sync_at, refused_at, set by
	// the scheduler and an ended audible.sync every 15 minutes, and
	// refusal_ended_at, 0071, set by a complete poll) are free too.
	"audible_titles": {rows: true},
	"audible_accounts": {free: []string{"last_poll_at", "last_queued_at", "policy_since", "sync_queued_at",
		"last_sync_at", "refused_at", "refusal_ended_at"}},
	// A token's touch (auth.Service.resolve, KeepCastToken): the token cache
	// holds the row, and drops the touched one itself. expires_at is a cast
	// token's sliding expiry (auth castExpiry, server#446), only ever moved
	// later by a touch; the cache never holds a cast token, and a session's
	// expiry no touch changes. Any other change (a revoke, a new token) moves
	// the generation.
	"tokens": {free: []string{"last_seen", "last_ip", "client_app", "client_version", "client_platform", "client_accepts",
		"client_accepts_build", "expires_at"}},
	// A Bridge's heartbeat (bridge.SaveHeartbeat): when it was heard and what
	// it sent, which changes on every beat while an ASR worker is attached
	// (workers[].last_seen). No content cache reads the row: GET /server's
	// bridge block has its own cache (bridge.Service.LastHeartbeat). A pairing
	// or an unpair (its other columns) moves the generation.
	"bridge_status": {free: []string{"heartbeat_at", "status"}},
	// A job report (bridge.UpdateHeld) that renews the lease or reports
	// progress (its message and park included). No content cache reads a job;
	// a new state, result or error, or a job added or removed, moves the
	// generation.
	"bridge_jobs": {free: []string{"lease_until", "updated_at", "progress"}},
	// A match run recording a book (catalog.RecordMatchItem): its item and the
	// run's count, read only by the console's match-run routes (uncached), never
	// by a content cache, so a run doesn't empty the list caches a book at a time
	// (server#307). A run started, finished, applied or deleted (its other
	// columns, its rows) moves the generation.
	"match_runs":      {free: []string{"done"}},
	"match_run_items": {rows: true},
	// The books whose transcripts the Bridge holds (PUT /bridge/transcripts,
	// migration 0101): a hint read only by the read-along estimate, never by a
	// content cache, so a report after every Bridge job empties no list.
	"bridge_transcripts": {rows: true},
	// KOReader sync's places (migration 0103, catalog/kosync.go): a sync cache
	// read only by the kosync routes, written beside reading_progress on a push
	// and on a pull that saw a newer place, never by a content cache.
	"kosync_places": {rows: true},
	// Person portraits (internal/metapeople, migrations 0107, 0108). A work's people
	// are the job's own memory of what it read, read by no content cache. A
	// person's portraits and description are GET /people/portraits' and
	// /people/profile's (in the list cache), so a person added or removed, or a
	// URL or description changed, moves the generation; a weekly read that finds
	// the same ones (fetched_at) does not. A name's link is theirs too: a name
	// linked, unlinked or re-linked moves it, but its book count (books), which no
	// answer reads, does not.
	"meta_work_people":      {rows: true},
	"meta_person_portraits": {free: []string{"fetched_at"}},
	"person_links":          {free: []string{"books"}},
}

// userStateRules is userStateTables with each column rule's watched columns,
// read from db's schema (PRAGMA table_info: the column order the pre-update
// hook's values come in): every column the rule doesn't free. A schema a newer
// server changed (Open still starts on one: a rollback) only ever makes more
// writes content: a column rule's table that is gone is left out (a write to it
// would be a misfiling), and a column it frees that is gone frees nothing.
// TestUserStateRulesMatchTheSchema holds the rules to this server's schema.
func userStateRules(ctx context.Context, db *sql.DB) (map[string]tableRule, error) {
	out := make(map[string]tableRule, len(userStateTables))
	for table, rule := range userStateTables {
		if rule.free != nil {
			cols, err := tableColumns(ctx, db, table)
			if err != nil {
				return nil, fmt.Errorf("user-state rule for %s: %w", table, err)
			}
			if len(cols) == 0 {
				continue
			}
			for i, c := range cols {
				if !slices.Contains(rule.free, c) {
					rule.watched = append(rule.watched, i)
				}
			}
		}
		out[table] = rule
	}
	return out, nil
}

// tableColumns lists table's columns in their order, none for a table that
// doesn't exist.
func tableColumns(ctx context.Context, db *sql.DB, table string) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info(?) ORDER BY cid`, table)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var cols []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		cols = append(cols, c)
	}
	return cols, rows.Err()
}

// ExecUserState is ExecContext for a statement that writes only user state
// (userStateTables): it moves the content generation only when the statement
// changed something outside its table's rule.
func (db *DB) ExecUserState(ctx context.Context, query string, args ...any) (sql.Result, error) {
	var res sql.Result
	err := db.userStateWrite(ctx, "", time.Now(), func(conn *sql.Conn) error {
		var err error
		res, err = conn.ExecContext(ctx, query, args...)
		return err
	})
	return res, err
}

// WithUserStateTx is WithTx for a transaction that writes only user state
// (userStateTables): it moves the content generation only when it changed
// something outside a table's rule (a rolled-back one too: the check is on the
// changes it made, not on what committed). name labels it in the
// slow-transaction log.
func (db *DB) WithUserStateTx(ctx context.Context, name string, fn func(*sql.Tx) error) error {
	start := time.Now()
	return db.userStateWrite(ctx, name, start, func(conn *sql.Conn) error {
		return db.withTx(ctx, name, start, conn, false, fn)
	})
}

// userStateWrite runs write on the writer's one connection with the pre-update
// hook watching it, and moves the content generation afterwards when the hook
// saw a change outside the rules, or could not be set. name and start, when
// name is set, log a wait for the writer that timed out, as WithTx logs it.
func (db *DB) userStateWrite(ctx context.Context, name string, start time.Time, write func(*sql.Conn) error) error {
	conn, err := db.writer.Conn(ctx)
	if err != nil {
		if name != "" {
			db.logSlow(name, start, err)
		}
		return err
	}
	defer func() { _ = conn.Close() }()
	w := &userStateWatch{rules: db.userState}
	// Deferred before the unset, so it runs after it: once the statement or the
	// transaction finished.
	defer func() {
		if w.content {
			db.content.Add(1)
		}
		if w.listeners {
			db.listeners.Add(1)
		}
		if w.misfiled != "" {
			db.misfiled(w.misfiled)
		}
	}()
	if w.set(conn) {
		defer w.unset(conn)
	} else {
		w.content = true // unwatched: a write like any other
	}
	return write(conn)
}

// misfiled reports a user-state write that changed table, which no rule names:
// to onMisfiled (tests), else a panic in a test binary (the write has finished
// and moved the content generation), else a warning.
func (db *DB) misfiled(table string) {
	if db.onMisfiled != nil {
		db.onMisfiled(table)
		return
	}
	if testing.Testing() {
		panic(fmt.Sprintf("store: a user-state write changed %s, which userStateTables does not list", table))
	}
	db.log.Warn("a user-state write changed a table outside its list; the content caches were emptied", "table", table)
}

// userStateWatch is one user-state write's pre-update hook and what it saw.
// The hook runs on the goroutine running the write, which holds the writer's
// only connection, so nothing else reads or writes it meanwhile.
type userStateWatch struct {
	rules map[string]tableRule
	// content: a change outside the rules (the content generation moves).
	content bool
	// listeners: a row added or removed in a table whose rule counts them
	// (tableRule.listeners: the listener generation moves).
	listeners bool
	// misfiled is a table the rules don't name that the write changed.
	misfiled string
}

// set installs w's hook on conn, false when it couldn't be.
func (w *userStateWatch) set(conn *sql.Conn) bool {
	set := false
	_ = conn.Raw(func(dc any) error {
		set = activeEngine().setPreUpdateHook(dc, w.change)
		return nil
	})
	return set
}

// unset removes w's hook from conn (a connection closed meanwhile dropped it).
func (w *userStateWatch) unset(conn *sql.Conn) {
	_ = conn.Raw(func(dc any) error {
		activeEngine().setPreUpdateHook(dc, nil)
		return nil
	})
}

// change is the pre-update hook: one row about to be inserted, updated or
// deleted.
func (w *userStateWatch) change(d *preUpdate) {
	rule, ok := w.rules[d.table]
	if rule.listeners && d.op != opUpdate {
		w.listeners = true
	}
	switch {
	case !ok:
		w.content = true
		if w.misfiled == "" {
			w.misfiled = d.table
		}
	case w.content: // decided: only a misfiling is still worth seeing
	case d.op != opUpdate:
		w.content = !rule.rows
	case d.oldRowID != d.newRowID:
		w.content = true
	case rule.watched != nil:
		w.content = watchedChanged(d, rule.watched)
	}
}

// watchedChanged reports whether an UPDATE changes any of the watched columns'
// values (or the values can't be read), reading the row only up to the last
// watched column (watched is in the table's order, never empty), so a freed
// column after every watched one (bridge_status.status, a mapping for each of
// the server's libraries a heartbeat) is never copied.
func watchedChanged(d *preUpdate, watched []int) bool {
	n := min(d.count(), watched[len(watched)-1]+1)
	// Old and New store each value in the slice they are handed (they assign
	// through &dest[i]), so the slices themselves end up holding the row.
	before, after := make([]any, n), make([]any, n)
	if d.old(before...) != nil || d.new(after...) != nil {
		return true
	}
	for _, i := range watched {
		if i >= n || !sameValue(before[i], after[i]) {
			return true
		}
	}
	return false
}

// sameValue reports whether two column values (nil, int64, float64, string,
// []byte) are the same. Only two []byte would panic on ==; any other pair of
// different types is simply unequal.
func sameValue(a, b any) bool {
	if ab, ok := a.([]byte); ok {
		bb, ok := b.([]byte)
		return ok && bytes.Equal(ab, bb)
	}
	return a == b
}
