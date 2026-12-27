package catalog

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"sort"
	"time"

	"github.com/kodestar/audiosilo-server/internal/relpath"
)

// Sync v2 (Track W1, migration 0061): players post what they listened to as
// events (POST /me/listening/sync), each with its own id, and the server derives
// progress, listening sessions and history from them. An event is stored once
// per user (a replay is "duplicate"), its times are the device's corrected by
// the batch's clock shift, and its place resolves against the stored row by
// ResolvePlace (a place made without seeing the row is "diverged": the further
// one is kept and the other is offered, other_place). The legacy PUT
// .../progress keeps last-write-wins and is logged as a "put" event
// (SaveProgressFrom). See CONVENTIONS.md, Listening sync.

// Event kinds.
const (
	EventListen   = "listen"
	EventFinish   = "finish"
	EventUnfinish = "unfinish"
	eventPut      = "put"
	// eventReset is a progress row deleted (an import's undo, logProgressReset),
	// its base_version the version the row had: a Stay made before it, or on a
	// base no higher than that version, is a plain jump (resetSince), and
	// whatever writes the row again starts above it (firstProgressVersion).
	eventReset = "reset"
)

// Event statuses (SyncResult.Status).
const (
	statusApplied    = "applied"
	statusDuplicate  = "duplicate"
	statusDiverged   = "diverged"
	statusNotApplied = "not_applied"
	statusRejected   = "rejected"
)

// Event reasons (SyncResult.Reason).
const (
	reasonOlder        = "older"
	reasonResumeBehind = "resume_behind"
	// reasonBehind: a furthest-only batch's (SyncBatch.FurthestOnly) place not
	// ahead of the stored one (or from before a restart or a held Stay), or its
	// unfinish, and another device's finish made at or before a held Stay
	// (beforeStay): never applied, never offered.
	reasonBehind = "behind"
	// SyncInvalid, SyncNoAccess and SyncNotFound are also a SyncTarget's
	// reason: the handler decides them while resolving an event's path.
	SyncInvalid            = "invalid"
	reasonUnknownKind      = "unknown_kind"
	reasonTooOld           = "too_old"
	reasonDurationMismatch = "duration_mismatch"
	SyncNoAccess           = "no_access"
	SyncNotFound           = "not_found"
	// SyncNotSynced is a target's reason for an Audible account's batch (Bridge
	// Phase 4c): the book is none of the account's synced titles (unmatched,
	// "Not this book", "Don't sync this book", or gone from the account).
	SyncNotSynced = "not_synced"
)

// Sync limits and tolerances.
const (
	// MaxSyncEvents is the most events one batch may carry.
	MaxSyncEvents = 500
	// MaxClockOffset bounds a batch's clock_offset (seconds).
	MaxClockOffset = 1e9
	// MaxPathBytes is the longest path, as sent, a sync event or any
	// path-addressed route (the API's pathInScope, pathTooLong) may name
	// (server#289, relpath.MaxBytes): a longer one is no file's, and it would
	// be stored as is on the progress, event, session, history and bookmark
	// rows.
	MaxPathBytes = relpath.MaxBytes
	// syncRejectAge: an event older than this (corrected) is rejected too_old.
	syncRejectAge = 90 * 24 * time.Hour
	// SyncRetention is how long stored events are kept (PruneListeningEvents):
	// longer than syncRejectAge, so a pruned id replayed with a clock shift up to
	// 30 days different is still too old to apply twice.
	SyncRetention = 120 * 24 * time.Hour
	// maxSpan is the longest one listen span may be.
	maxSpan = 24 * time.Hour
	// fingerprintTolerance: a device's book length further than this from the
	// indexed book's is another edition (duration_mismatch); a book of many
	// files allows more (fingerprintSlack), where its places agree too.
	fingerprintTolerance = 10.0
	// resumeBehindSlack: a resume or continue span ending this far before the
	// stored place is not applied (resume_behind).
	resumeBehindSlack = 60.0
	// otherPlaceMin: a place within this of the kept one is not offered.
	otherPlaceMin = 30.0
	// furthestSlack: a furthest-only listen must be more than this ahead of
	// the stored place to apply (an Audible place the Bridge pushed there,
	// read back, is the same place, not a move).
	furthestSlack = 1.0
	// furthestPastEndRatio and furthestPastEndSlack: a furthest-only place past
	// the book's end by more than 5% of it plus 2 minutes (the manager's
	// wrong-match guard, serverPastRuntime) is another book's place (a title
	// matched to the wrong volume or edition), rejected duration_mismatch; one
	// past the end by less is the end.
	furthestPastEndRatio = 1.05
	furthestPastEndSlack = 120.0
	// historyJoinGap and historyJoinOverlap: a span starting up to historyJoinGap
	// after a history row on the book ended (or up to historyJoinOverlap before
	// it: two batches' clock shifts differ by their latency) and within
	// historyJoinPos of where it ended extends that row. historyJoinPos is also
	// how close a resume_behind span must start to its device's offered place to
	// carry the offer on (resolveListen), and all three say whether a span
	// continues its device's chain from an earlier POST (continues).
	// historyJoinOverlap is also how far before its device's chain's end a span
	// may end and still come after it (resolveListen, fe#216).
	historyJoinGap     = 60 * time.Second
	historyJoinOverlap = 2 * time.Second
	historyJoinPos     = 5.0
	// staySlack: a Stay (start "stay") beats the other device's listening only
	// when that listening ended no more than this after the Stay's span did
	// (resolveListen, staysWin): a Stay made offline long ago is a plain jump.
	staySlack = 2 * time.Minute
	// maxFinishTransit: the most of a batch's sent_at shift a finish made
	// without seeing the row's last explicit write is dated back by
	// (finishChange): a request's time on the way, not a clock's skew. Also
	// how long after its finish a span stamped with it may land dated
	// (finishedAfter).
	maxFinishTransit = 30 * time.Second
)

var syncEventID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// listenStarts are a listen span's start kinds: how the span began. resume and
// continue never move the place back (resume_behind); the others are a
// deliberate move. stay (capability listening_stay, 0080) is the listener's
// Stay on another device's offer: a jump that wins over that device's writes
// since the offer (resolveListen).
var listenStarts = map[string]bool{"resume": true, "continue": true, "moved_back": true, "jump": true, "restart": true,
	startStay: true}

// startStay is a listen span's start when the listener answered another
// device's offer with Stay.
const startStay = "stay"

// SyncEvent is one event of a batch as the player sends it. Listen spans carry
// whole-book positions (FromPos, ToPos) and optionally the file places
// (fe#188: the audio file's rel path and seconds within it) that the server
// prefers when the file is in the book; finish and unfinish carry only At.
type SyncEvent struct {
	ID            string   `json:"id"`
	Kind          string   `json:"kind"`
	LibraryID     int64    `json:"library_id"`
	Path          string   `json:"path"`
	FromPos       float64  `json:"from_pos"`
	ToPos         float64  `json:"to_pos"`
	FromFile      *string  `json:"from_file"`
	FromFilePos   *float64 `json:"from_file_pos"`
	ToFile        *string  `json:"to_file"`
	ToFilePos     *float64 `json:"to_file_pos"`
	Duration      float64  `json:"duration"`
	PlaybackSpeed float64  `json:"playback_speed"`
	StartedAt     string   `json:"started_at"`
	EndedAt       string   `json:"ended_at"`
	Start         string   `json:"start"`
	At            string   `json:"at"`
	BaseVersion   *int64   `json:"base_version"`
	// undecodable: DecodeSyncEvents could not read the event (its result is
	// "invalid"); never on the wire.
	undecodable bool
}

// DecodeSyncEvents reads a batch's events one by one, strictly (unknown fields
// refused, and a listen's from_pos and to_pos required), so a malformed event
// is that event's "invalid" and never fails the batch. An undecodable event
// keeps the id it can be read with (if any), for its result.
func DecodeSyncEvents(raw []json.RawMessage) []SyncEvent {
	out := make([]SyncEvent, len(raw))
	for i, r := range raw {
		dec := json.NewDecoder(bytes.NewReader(r))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&out[i]); err == nil && (out[i].Kind != EventListen || sentPositions(r)) {
			continue
		}
		var id struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(r, &id)
		out[i] = SyncEvent{ID: id.ID, undecodable: true}
	}
	return out
}

// sentPositions reports whether an event sent both from_pos and to_pos as
// numbers: a null or missing one decodes as 0, which a listen would apply as
// the place 0:00.
func sentPositions(r json.RawMessage) bool {
	var pos struct {
		FromPos *float64 `json:"from_pos"`
		ToPos   *float64 `json:"to_pos"`
	}
	return json.Unmarshal(r, &pos) == nil && pos.FromPos != nil && pos.ToPos != nil
}

// SyncFile is one audio file of an indexed book on its whole-book timeline.
type SyncFile struct {
	Path     string
	Offset   float64
	Duration float64
}

// SyncBook is an indexed book as a sync reads it: its length and its files in
// their current order (a single-file book is its own one file).
type SyncBook struct {
	Path     string
	Duration float64
	Files    []SyncFile
}

// SyncBookAt reads the indexed book at path (its duration and its files'
// offsets, the cumulative book_files durations by seq as GET .../chapters
// lists them), nil when no book is indexed there.
func (c *Catalog) SyncBookAt(ctx context.Context, libraryID int64, path string) (*SyncBook, error) {
	var book Book
	err := c.db.QueryRowContext(ctx,
		`SELECT id, rel_path, is_folder, size, duration FROM books WHERE library_id = ? AND rel_path = ?`,
		libraryID, path).Scan(&book.ID, &book.RelPath, &book.IsFolder, &book.Size, &book.Duration)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	files, err := playFiles(ctx, c.db, &book)
	if err != nil {
		return nil, err
	}
	b := SyncBook{Path: path, Duration: book.Duration, Files: make([]SyncFile, len(files))}
	offset := 0.0
	for i, f := range files {
		b.Files[i] = SyncFile{Path: f.RelPath, Offset: offset, Duration: f.Duration}
		offset += f.Duration
	}
	return &b, nil
}

// SyncTarget is what the handler resolved for one (library_id, path) a batch
// names: the progress key (the book's path, the api's timelinePath rule), or the reason
// its events are rejected (SyncNoAccess, SyncNotFound, SyncInvalid).
type SyncTarget struct {
	Key    Ref
	Reason string
	// Exact: the sent path is the indexed book itself (no part or file mapping),
	// the only case whose duration is fingerprinted.
	Exact bool
	// Book is the indexed book at Key, nil when none is (the events apply
	// path-keyed with no fingerprint or file remap, as a PUT does).
	Book *SyncBook
	// Transcoding: the token streamed this book through the transcoder lately
	// (StreamMarks), for a span that is live.
	Transcoding bool
}

// SyncBatch is one POST /me/listening/sync: the device, the clock reference
// (exactly one of SentAt and ClockOffset) and the events, with every
// (library_id, path) they name resolved in Targets.
type SyncBatch struct {
	UserID     int64
	DeviceID   string
	TokenID    int64
	DeviceName string
	Client     Client
	// SentAt is the device's clock when it sent the batch; ClockOffset (seconds,
	// server minus device) is a relay's measured offset.
	SentAt      *time.Time
	ClockOffset *float64
	Events      []SyncEvent
	Targets     map[Ref]SyncTarget
	// FurthestOnly is an Audible account's batch (Bridge Phase 4c), set only by
	// the Bridge's route, never from a request body: a listen applies only
	// ahead of the stored place (furthestSlack), over any device's row and
	// whatever its time, keeping the row's playback speed (Audible sends none),
	// else it is not_applied "behind" with no offer (a finished row is at its
	// end; a place heard at or before the row's finish_changed_at is from
	// before a finish or restart here, and one heard at or before the Stay
	// that holds the row from before the listener chose it, beforeStay); a place far past the book's end (furthestPastEndRatio) is rejected
	// duration_mismatch, one just past it is the end; an unfinish is "behind"
	// too; a finish applies as any finish, unless heard at or before the Stay
	// that holds the row ("behind", beforeStay). Its spans are a place only: no
	// listening session, daily roll-up or history is recorded (owner decision
	// 2), and TokenID is 0.
	FurthestOnly bool
	// SenderDated, a furthest-only batch's alone: the ids of the events whose
	// times are the sender's own clock's (a place Audible gave no time for,
	// which the Bridge dates when it reads it: AudibleUndatedEvents). The
	// batch's clock shift moves these and no other: every other place carries
	// Audible's own time, which a Bridge's skew must not move (server#415).
	SenderDated map[string]bool
}

// SyncResult is one event's answer.
type SyncResult struct {
	ID         string               `json:"id"`
	Status     string               `json:"status"`
	Reason     string               `json:"reason,omitempty"`
	Kept       string               `json:"kept,omitempty"`
	OtherPlace *ListeningOtherPlace `json:"other_place,omitempty"`
}

// SyncAnswer is a batch's answer: the server's time, a result per event in
// request order, and the progress of every book a non-rejected event touched,
// read after the batch.
type SyncAnswer struct {
	ServerTime string       `json:"server_time"`
	Results    []SyncResult `json:"results"`
	Progress   []Progress   `json:"progress"`
}

// syncPrepared is an event that passed the checks, corrected and remapped,
// waiting for the transaction.
type syncPrepared struct {
	index          int
	ev             SyncEvent
	target         SyncTarget
	started, ended time.Time // corrected (finish/unfinish: both At)
	// sentEnd is a listen's ended_at as the device sent it, on its own clock
	// (Progress.LastSpan).
	sentEnd time.Time
	// shift is the clock shift the event's times were corrected by: the
	// batch's, or none for a furthest-only event not in SenderDated.
	shift    time.Duration
	from, to float64 // whole-book seconds after the remap
	// played is how far the span moved, for its listening (recordListening):
	// to - from, or for a span ending in an unsized file, to the seconds it
	// reached in that file (remapEnd).
	played float64
	speed  float64
}

// length is the span's book length: the device's, else the indexed book's
// (0 unknown).
func (p syncPrepared) length() float64 {
	if p.ev.Duration <= 0 && p.target.Book != nil {
		return p.target.Book.Duration
	}
	return p.ev.Duration
}

// SyncListening applies one batch in ONE writer transaction (normal
// durability, like SaveProgress): the checks first (a rejected event is never
// stored), then each event in corrected-time order (ties by request index),
// answering in request order. A failed transaction stores nothing and returns
// its error (the client retries the whole batch, which then applies once).
func (c *Catalog) SyncListening(ctx context.Context, b SyncBatch) (*SyncAnswer, error) {
	now := c.now()
	// The batch's clock shift as a Duration: sent_at's is the exact difference
	// (saturating at about 292 years, the same on every platform, where a float
	// of seconds converted back would overflow differently on amd64 and arm64);
	// clock_offset's is bounded by MaxClockOffset, so its conversion fits.
	//
	// transit: how much of sent_at's shift may be the batch's time on the way
	// (a clock_offset is measured, so it has none, and a furthest-only batch's
	// finish is a place read on Audible, not an act in flight): a finish made
	// before an edit it never saw can be dated after it by that much
	// (finishChange).
	var shiftDur, transit time.Duration
	switch {
	case b.ClockOffset != nil:
		shiftDur = time.Duration(*b.ClockOffset * float64(time.Second))
	case b.SentAt != nil:
		shiftDur = now.Sub(*b.SentAt)
		if !b.FurthestOnly {
			transit = min(max(shiftDur, 0), maxFinishTransit)
		}
	}
	results := make([]SyncResult, len(b.Events))
	seen := map[string]bool{}
	var prepared []syncPrepared
	// touched: the books every non-rejected event names, in request order (no
	// event is rejected once it is prepared: the transaction never rejects).
	var touched []Ref
	touchedSet := map[Ref]bool{}
	touch := func(ev SyncEvent) {
		if t, ok := b.Targets[Ref{LibraryID: ev.LibraryID, Path: ev.Path}]; ok && t.Reason == "" && !touchedSet[t.Key] {
			touchedSet[t.Key] = true
			touched = append(touched, t.Key)
		}
	}
	for i, ev := range b.Events {
		results[i].ID = ev.ID
		reject := func(reason string) { results[i].Status, results[i].Reason = statusRejected, reason }
		if ev.undecodable || !syncEventID.MatchString(ev.ID) {
			reject(SyncInvalid)
			continue
		}
		// An id repeated in the batch is a duplicate of its first copy that
		// passed the checks; a copy rejected is not seen, so the next is checked
		// on its own (server#284: it was answered duplicate and nothing stored).
		if seen[ev.ID] {
			results[i].Status = statusDuplicate
			touch(ev)
			continue
		}
		if ev.Kind != EventListen && ev.Kind != EventFinish && ev.Kind != EventUnfinish {
			reject(reasonUnknownKind)
			continue
		}
		p, ok := prepareSyncEvent(ev)
		if !ok {
			reject(SyncInvalid)
			continue
		}
		target, ok := b.Targets[Ref{LibraryID: ev.LibraryID, Path: ev.Path}]
		switch {
		case !ok:
			reject(SyncInvalid)
			continue
		case target.Reason != "":
			reject(target.Reason)
			continue
		}
		p.index, p.target = i, target
		// The clock: every time of the batch moves by the shift (a furthest-only
		// batch's only where the sender dated the event itself, SenderDated); a
		// corrected time past now is pulled back to now, both ends of a span
		// alike (by its own length, at most maxSpan: the distance past now can
		// saturate).
		if !b.FurthestOnly || b.SenderDated[ev.ID] {
			p.shift = shiftDur
		}
		p.started, p.ended = p.started.Add(p.shift), p.ended.Add(p.shift)
		if p.ended.After(now) {
			p.started, p.ended = now.Add(-p.ended.Sub(p.started)), now
		}
		if p.ended.Before(now.Add(-syncRejectAge)) {
			reject(reasonTooOld)
			continue
		}
		// drifted: the length is off by more than fingerprintTolerance, within the
		// slack a book of many files has (its places are checked too, below).
		slack, drifted := 0.0, false
		if book := target.Book; target.Exact && book != nil && ev.Duration > 0 && book.Duration > 0 {
			off := math.Abs(ev.Duration - book.Duration)
			slack, drifted = fingerprintSlack(book), off > fingerprintTolerance
			if off > slack {
				reject(reasonDurationMismatch)
				continue
			}
		}
		if ev.Kind == EventListen {
			var fromUnsized, toUnsized *SyncFile
			p.from, fromUnsized = remapEnd(target.Book, ev.FromPos, ev.FromFile, ev.FromFilePos)
			p.to, toUnsized = remapEnd(target.Book, ev.ToPos, ev.ToFile, ev.ToFilePos)
			// Files read a little shorter move a place by no more than the length
			// is off. One moved further is in a file whose name holds other audio
			// now (an intro added, every file after it renumbered): its place would
			// be a whole file away. An unsized file's clamp moves nothing.
			if drifted && (math.Abs(reached(p.from, fromUnsized, ev.FromFilePos)-ev.FromPos) > slack ||
				math.Abs(reached(p.to, toUnsized, ev.ToFilePos)-ev.ToPos) > slack) {
				reject(reasonDurationMismatch)
				continue
			}
			// An Audible place past the book's end: far past it, the title is
			// matched to another book; just past it, it is the end.
			if book := target.Book; b.FurthestOnly && book != nil && book.Duration > 0 && p.to > book.Duration {
				if p.to > book.Duration*furthestPastEndRatio+furthestPastEndSlack {
					reject(reasonDurationMismatch)
					continue
				}
				p.from, p.to = min(p.from, book.Duration), book.Duration
			}
			// A span ending in an unsized file: its clamped end says nothing
			// of the seconds played in that file, so its listening runs to the
			// seconds it reached there from where it began, in the same file
			// the seconds it moved in it (an unsized end has its file pointers).
			p.played = p.to - p.from
			if toUnsized != nil {
				from := p.from
				if fromUnsized == toUnsized {
					from = reached(p.from, fromUnsized, ev.FromFilePos)
				}
				p.played = reached(p.to, toUnsized, ev.ToFilePos) - from
			}
		}
		seen[ev.ID] = true
		prepared = append(prepared, p)
		touch(ev)
	}
	sort.SliceStable(prepared, func(i, j int) bool {
		if !prepared[i].ended.Equal(prepared[j].ended) {
			return prepared[i].ended.Before(prepared[j].ended)
		}
		return prepared[i].index < prepared[j].index
	})
	// A batch with nothing to apply (empty, or every event rejected or a
	// duplicate of an earlier copy) opens no writer transaction.
	var err error
	if len(prepared) > 0 {
		err = c.db.WithUserStateTx(ctx, "SyncListening", func(tx *sql.Tx) error {
			s := syncRun{c: c, tx: tx, b: b, now: now, transit: transit, written: map[Ref]int64{},
				changed: map[Ref]bool{}}
			var err error
			if s.stored, err = storedEventIDs(ctx, tx, b.UserID, prepared); err != nil {
				return err
			}
			for _, p := range prepared {
				res, err := s.apply(ctx, p)
				if err != nil {
					return err
				}
				res.ID = p.ev.ID
				results[p.index] = res
			}
			return nil
		})
	}
	if err != nil {
		return nil, err
	}
	answer := &SyncAnswer{ServerTime: formatSessionTime(now), Results: results, Progress: []Progress{}}
	for _, key := range touched {
		p, err := getProgress(ctx, c.db, b.UserID, key)
		if err != nil {
			return nil, err
		}
		if p != nil {
			answer.Progress = append(answer.Progress, *p)
		}
	}
	return answer, nil
}

// fingerprintSlack is how far a device's length of book may be from the indexed
// one: fingerprintTolerance, or lengthSlackPerFile for each file where that is
// more (over 80 files). A download keeps the lengths its files had when it was
// made, so once another ffprobe has read them again a book of many files is off
// by more than 10 s with the same audio, and everything heard offline was
// refused (server#776).
func fingerprintSlack(book *SyncBook) float64 {
	return max(fingerprintTolerance, lengthSlackPerFile*float64(len(book.Files)))
}

// prepareSyncEvent checks an event's fields (a known kind) and parses its
// times, false for an invalid one: library_id > 0 and a path of at most
// MaxPathBytes; a listen's
// positions finite and >= 0, RFC3339 times with ended >= started at most 24 h
// apart, a known start, file places both-or-neither with a seconds >= 0, a
// duration >= 0 and a speed in (0, 4] (0 = 1); a finish's or unfinish's at in
// RFC3339; a base version >= 0 when sent.
func prepareSyncEvent(ev SyncEvent) (syncPrepared, bool) {
	p := syncPrepared{ev: ev, speed: 1}
	if ev.LibraryID <= 0 || ev.Path == "" || len(ev.Path) > MaxPathBytes || (ev.BaseVersion != nil && *ev.BaseVersion < 0) {
		return p, false
	}
	if ev.Kind != EventListen {
		at, err := time.Parse(time.RFC3339, ev.At)
		if err != nil {
			return p, false
		}
		p.started, p.ended = at, at
		return p, true
	}
	finite := func(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 }
	filePair := func(file *string, pos *float64) bool {
		return (file == nil) == (pos == nil) && (pos == nil || (*file != "" && finite(*pos)))
	}
	started, err1 := time.Parse(time.RFC3339, ev.StartedAt)
	ended, err2 := time.Parse(time.RFC3339, ev.EndedAt)
	switch {
	case err1 != nil || err2 != nil || ended.Before(started) || ended.Sub(started) > maxSpan:
		return p, false
	case !finite(ev.FromPos) || !finite(ev.ToPos) || !finite(ev.Duration):
		return p, false
	case !listenStarts[ev.Start]:
		return p, false
	case !filePair(ev.FromFile, ev.FromFilePos) || !filePair(ev.ToFile, ev.ToFilePos):
		return p, false
	case math.IsNaN(ev.PlaybackSpeed) || ev.PlaybackSpeed < 0 || ev.PlaybackSpeed > 4:
		return p, false
	}
	if ev.PlaybackSpeed > 0 {
		p.speed = ev.PlaybackSpeed
	}
	p.started, p.ended, p.sentEnd = started, ended, ended
	return p, true
}

// remapEnd is one end of a span on the book's current timeline (fe#188): a
// file place whose file is one of the book's is that file's offset now plus the
// seconds in it, at most the file's end; anything else is the sent whole-book
// seconds. A file the index holds at length 0 (the probe could not size it)
// ends where it starts, at the next file's start, or for the last file at the
// book's length (server#720: such a place ran past the book's end); in a book
// of no known length (none of its files sized) there is nothing to clamp to,
// and at the book's start (the next file's start is 0) a clamp would store a
// place that reads as not started (position > 0: Continue listening, a series'
// started books), so both are the file's offset plus the seconds in it, as
// before. unsized is
// that clamped file, so the caller can still count the seconds played inside
// it (syncPrepared.played). The place is never a finish.
func remapEnd(book *SyncBook, whole float64, file *string, pos *float64) (place float64, unsized *SyncFile) {
	if book == nil || file == nil || pos == nil {
		return whole, nil
	}
	clean := CleanRelPath(*file)
	for i, f := range book.Files {
		if f.Path != clean {
			continue
		}
		if f.Duration > 0 {
			return f.Offset + math.Min(*pos, f.Duration), nil
		}
		if book.Duration <= 0 {
			return f.Offset + *pos, nil // no length to clamp to
		}
		end := f.Offset
		if i == len(book.Files)-1 {
			end = max(end, book.Duration)
		}
		if end == 0 {
			return f.Offset + *pos, nil // a place at 0 reads as not started
		}
		return math.Min(f.Offset+*pos, end), &book.Files[i]
	}
	return whole, nil
}

// reached is where a remapped end (remapEnd's place and unsized) got to: the
// place, or in an unsized file the seconds pos in it, which the clamp hides.
func reached(place float64, unsized *SyncFile, pos *float64) float64 {
	if unsized == nil {
		return place
	}
	return unsized.Offset + *pos
}

// syncRun is one batch's transaction.
type syncRun struct {
	c   *Catalog
	tx  *sql.Tx
	b   SyncBatch
	now time.Time
	// transit is the part of the batch's clock shift that may be its time on
	// the way (sent_at's shift, 0 to maxFinishTransit; none for a
	// clock_offset): finishChange.
	transit time.Duration
	// changed: the books whose finish state this batch changed (finish), so a
	// later finish of the batch compares with that change as it was dated.
	changed map[Ref]bool
	// written is the version each book's row had after this batch wrote it, or
	// the row's own version when the batch carries on from this device's earlier
	// POST (a replay of the newest link of its chain, or a span continuing that
	// chain: continues): a base-0 span resolves on it.
	written map[Ref]int64
	// stored is the batch's event ids already in the log (a replay: duplicate),
	// each with the end it was stored with (ended_at, corrected then) and its
	// status.
	stored map[string]storedEvent
}

// storedEvent is a logged event a replay names: its end (ended_at) and status.
type storedEvent struct{ ended, status string }

// endsChain reports whether a replayed event of kind (e, as logged) is the
// newest link of its device's chain ending at at: it ended there; or, a listen
// that applied inside the overlap before the chain's end (resolveListen keeps
// that end), up to historyJoinOverlap before it; or, a finish or unfinish, by
// the row's finish_changed_at (a late one keeps the chain's later end).
func (e storedEvent) endsChain(kind, at string, finishChangedAt sql.NullString) bool {
	if at == e.ended {
		return true
	}
	if kind != EventListen {
		return finishChangedAt.String == e.ended
	}
	end, last := parseSessionTime(e.ended), parseSessionTime(at)
	return e.status == statusApplied && !last.Before(end) && !last.After(end.Add(historyJoinOverlap))
}

// storedEventIDs is which of the prepared events' ids the user's log already
// holds, each with its stored ended_at and status, read in one statement (a
// batch is at most MaxSyncEvents ids).
func storedEventIDs(ctx context.Context, tx *sql.Tx, userID int64, prepared []syncPrepared) (map[string]storedEvent, error) {
	out := map[string]storedEvent{}
	if len(prepared) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(prepared)+1)
	args = append(args, userID)
	for _, p := range prepared {
		args = append(args, p.ev.ID)
	}
	type logged struct {
		id string
		storedEvent
	}
	evs, err := queryRows(ctx, tx, func(rows *sql.Rows, e *logged) error { return rows.Scan(&e.id, &e.ended, &e.status) },
		`SELECT event_id, ended_at, status FROM listening_events WHERE user_id = ? AND event_id IN (`+
			placeholders(len(prepared))+`)`, args...)
	if err != nil {
		return nil, err
	}
	for _, e := range evs {
		out[e.id] = e.storedEvent
	}
	return out, nil
}

// syncRow is the stored progress row as a sync reads it.
type syncRow struct {
	position, duration float64
	finished           bool
	version            int64
	deviceID           string
	deviceName         string
	updatedAt          string
	finishChangedAt    sql.NullString
	// The offered place's position, device and version (all null for none).
	otherPosition sql.NullFloat64
	otherDeviceID sql.NullString
	otherVersion  sql.NullInt64
	// spanAt is the end of the span the row's device last applied (or of a
	// finish or unfinish of its own after it, or the later end its chain had
	// when one was applied inside the overlap before it: resolveListen), null
	// unless recorded at the row's current version (0062): that device's chain
	// (chainOf).
	spanAt sql.NullString
	// stayVersion is the version a Stay wrote (0080), null when none holds the
	// row: the Stay's own device writing again keeps it, every other writer
	// clears it. editVersion is the version of the row's last explicit write
	// that is not listening (explicitWriteSet), null when none.
	stayVersion, editVersion sql.NullInt64
}

func (s *syncRun) row(ctx context.Context, key Ref) (*syncRow, error) {
	var r syncRow
	err := s.tx.QueryRowContext(ctx,
		`SELECT position, duration, finished, version, device_id, device_name, updated_at, finish_changed_at,
		        other_position, other_device_id, CASE WHEN other_position IS NULL THEN NULL ELSE other_version END,
		        CASE WHEN span_version = version THEN span_at END, stay_version, edit_version
		   FROM progress WHERE user_id = ? AND library_id = ? AND rel_path = ?`,
		s.b.UserID, key.LibraryID, key.Path).
		Scan(&r.position, &r.duration, &r.finished, &r.version, &r.deviceID, &r.deviceName, &r.updatedAt,
			&r.finishChangedAt, &r.otherPosition, &r.otherDeviceID, &r.otherVersion, &r.spanAt,
			&r.stayVersion, &r.editVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// apply runs one prepared event: the dedupe, then its kind's rule, then its
// row in the log.
func (s *syncRun) apply(ctx context.Context, p syncPrepared) (SyncResult, error) {
	if logged, replay := s.stored[p.ev.ID]; replay {
		// A replay (the post that stored it lost its answer, so the device sends
		// it again ahead of what it recorded since): when it is the newest link
		// of this device's chain on the row (chainOf, ending at its end or, a
		// span applied inside the overlap, within it: endsChain; no edit, PUT or
		// other writer since, and it wrote the row, not a span that diverged and
		// kept the stored place), the device's later events on base 0 chain on
		// it, as they would have in that post.
		if _, ok := s.written[p.target.Key]; !ok {
			stored, err := s.row(ctx, p.target.Key)
			if err != nil {
				return SyncResult{}, err
			}
			if at, chained := s.chainOf(stored); chained && logged.endsChain(p.ev.Kind, at, stored.finishChangedAt) {
				s.written[p.target.Key] = stored.version
			}
		}
		return SyncResult{Status: statusDuplicate}, nil
	}
	var (
		res SyncResult
		err error
	)
	if p.ev.Kind == EventListen {
		res, err = s.listen(ctx, p)
	} else {
		res, err = s.finish(ctx, p)
	}
	if err == nil && p.ev.Kind == EventFinish && !s.b.FurthestOnly {
		err = s.finishSession(ctx, p)
	}
	if err != nil {
		return res, err
	}
	return res, insertEvent(ctx, s.tx, eventRow{
		userID: s.b.UserID, id: p.ev.ID, kind: p.ev.Kind, ref: p.target.Key, deviceID: s.b.DeviceID,
		tokenID: s.b.TokenID, from: p.from, to: p.to, speed: p.speed, duration: p.ev.Duration,
		started: formatSessionTime(p.started), ended: formatSessionTime(p.ended), shift: p.shift.Seconds(),
		start: p.ev.Start, base: p.ev.BaseVersion, status: res.Status, reason: res.Reason,
		received: formatSessionTime(s.now),
	})
}

// listen resolves a span's place against the stored row, then records its
// listening (sessions, history) whatever the place did.
func (s *syncRun) listen(ctx context.Context, p syncPrepared) (SyncResult, error) {
	key := p.target.Key
	stored, err := s.row(ctx, key)
	if err != nil {
		return SyncResult{}, err
	}
	at := formatSessionTime(p.ended)
	if s.b.FurthestOnly {
		return s.furthestListen(ctx, p, stored, at)
	}
	mine := &ListeningOtherPlace{Position: p.to, DeviceID: s.b.DeviceID, DeviceName: s.b.DeviceName, UpdatedAt: at}
	finished, err := s.finishedAfter(ctx, p, stored)
	if err != nil {
		return SyncResult{}, err
	}
	res, err := s.resolveListen(ctx, p, stored, mine)
	if err != nil {
		return res, err
	}
	return res, s.recordListening(ctx, p, finished)
}

// finishedAfter reports whether this token's finish of the book, already
// applied, came just after span p ended (at most SessionGap later): the finish
// of the session the span lands in, which finishSession found no session for
// when it came first. A very short book's player may post its finish before
// its only span, in separate batches (server#359); a player now sends the span
// first, which finishSession marks. The player stamps the span's end and the
// finish together and each batch is corrected by its own sent_at shift, so the
// span may land dated after the finish by the difference in the two requests'
// time on the way (at most maxFinishTransit). Only while the finish has no
// session yet: once one of the token's sessions around it is finished, a later
// span (a backlog's earlier one, opening a session of its own) marks no other.
// Read from the row (finished, by this device, its finish_changed_at in the
// window) before the log: most spans land on a row no finish just changed.
func (s *syncRun) finishedAfter(ctx context.Context, p syncPrepared, stored *syncRow) (bool, error) {
	if stored == nil || !stored.finished || !stored.finishChangedAt.Valid || stored.deviceID != s.b.DeviceID {
		return false, nil
	}
	f := parseSessionTime(stored.finishChangedAt.String)
	if p.ended.Sub(f) > maxFinishTransit || f.Sub(p.ended) > SessionGap {
		return false, nil
	}
	own, err := s.ownFinishChange(ctx, p.target.Key, stored.finishChangedAt.String, EventFinish)
	if err != nil || !own {
		return false, err
	}
	// The finish already has its session (finishSession marked the one open
	// when it came, or an earlier span after it did here): a late span that
	// opens a session of its own beside it is not a second finished one.
	key := p.target.Key
	var marked bool
	err = s.tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM listening_sessions
		  WHERE user_id = ? AND token_id = ? AND library_id = ? AND rel_path = ? AND finished = 1
		    AND last_at >= ? AND started_at <= ?)`,
		s.b.UserID, s.b.TokenID, key.LibraryID, key.Path, formatSessionTime(f.Add(-SessionGap)),
		formatSessionTime(f.Add(maxFinishTransit))).Scan(&marked)
	return !marked, err
}

// ownFinishChange reports whether the row's last finish-state change (at, its
// finish_changed_at) was this token's own: an applied event of one of kinds
// (EventFinish, EventUnfinish) on the book that ended then.
func (s *syncRun) ownFinishChange(ctx context.Context, key Ref, at string, kinds ...string) (bool, error) {
	args := []any{key.LibraryID, key.Path, s.b.UserID, s.b.TokenID, statusApplied, at}
	for _, kind := range kinds {
		args = append(args, kind)
	}
	var own bool
	err := s.tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM listening_events
		  WHERE library_id = ? AND rel_path = ? AND user_id = ? AND token_id = ? AND status = ? AND ended_at = ?
		    AND kind IN (`+placeholders(len(kinds))+`))`, args...).Scan(&own)
	return own, err
}

// furthestListen is a furthest-only batch's listen (SyncBatch.FurthestOnly):
// behind (or at) the stored place, on a finished row, heard at or before the
// row's last finish or unfinish (finish_changed_at: a place from before a
// restart here is the old reading's, not this one's), or heard at or before
// the Stay that holds the row (beforeStay: the listener chose that place over
// the other device's, whose earlier place may come back through Audible,
// server#415), it is not applied and offers nothing; ahead it is written
// whatever device or time the row has (the player's own reconcile then moves
// or offers), the row's time never moving back, its speed and its offered
// place kept. No listening is recorded.
func (s *syncRun) furthestListen(ctx context.Context, p syncPrepared, stored *syncRow, at string) (SyncResult, error) {
	var version int64
	if stored == nil {
		var err error
		if version, err = s.firstVersion(ctx, p.target.Key); err != nil {
			return SyncResult{}, err
		}
	} else {
		beforeRestart := stored.finishChangedAt.Valid && !p.ended.After(parseSessionTime(stored.finishChangedAt.String))
		if stored.finished || beforeRestart || p.to <= stored.position+furthestSlack {
			return SyncResult{Status: statusNotApplied, Reason: reasonBehind}, nil
		}
		before, err := s.beforeStay(ctx, p, stored)
		if err != nil {
			return SyncResult{}, err
		}
		if before {
			return SyncResult{Status: statusNotApplied, Reason: reasonBehind}, nil
		}
		version = stored.version + 1
		at = laterStamp(at, stored.updatedAt)
	}
	if err := s.writePlace(ctx, p, version, keepOffer, at); err != nil {
		return SyncResult{}, err
	}
	return SyncResult{Status: statusApplied}, nil
}

// resolveListen is a span's place: ResolvePlace, with the backstop, and the
// write they decide. The backstop: a resume, or its continue-chain, never moves
// the place back by more than resumeBehindSlack (a deliberate move is
// moved_back, jump or restart), so a device that started playing before it
// had the stored place (a cold start, base 0 or none) can't pull the book back
// to where it began. A span that diverged from a place its device had seen
// (base > 0, another device wrote the row since) is not a cold start: it was
// real listening elsewhere, and ResolvePlace keeps the further place and offers
// (and persists) the span's, which the backstop would drop.
//
// A Stay (start "stay", 0080) is the listener's answer to another device's
// offer. S1: when it wins (staysWin) it applies over the row whatever the other
// device wrote since the offer, clears the offered place and holds the row
// (stay_version); otherwise it resolves as a jump. S2: while a Stay holds the
// row, another device's span on a base below it (or none) never moves the
// place: the row is kept and the span's place offered (heldByStay). A device
// that saw the Stay (base at or above stay_version) resolves as before.
func (s *syncRun) resolveListen(ctx context.Context, p syncPrepared, stored *syncRow, mine *ListeningOtherPlace) (SyncResult, error) {
	key := p.target.Key
	chainAt, chained := s.chainOf(stored)
	// A span carrying on from this device's chain of an earlier POST resolves on
	// the row's version (server#289), as a base-0 span after this batch's own
	// write does; each span is judged on its own until one does.
	if _, ok := s.written[key]; !ok && chained && continues(p, chainAt, stored.position) {
		s.written[key] = stored.version
	}
	base := p.ev.BaseVersion
	// In-batch chaining: a device's first spans on a book in one POST share base
	// 0; the later ones resolve on what the earlier wrote, not against it (and
	// a continuation in a later POST on what that POST wrote, above).
	if v, ok := s.written[key]; ok && base != nil && *base == 0 {
		base = &v
	}
	// The row's time never moves back (server#284): a span that ended before the
	// row it replaces keeps the row's updated_at, so an old app's PUT dated in
	// between can't win last-write-wins against it (and a span chaining on a
	// diverged apply of its device's, span_at, keeps its kept time too).
	rowAt := mine.UpdatedAt
	if stored != nil {
		rowAt = laterStamp(rowAt, stored.updatedAt)
	}
	wins := false
	if p.ev.Start == startStay {
		var err error
		if wins, err = s.staysWin(ctx, p, stored); err != nil {
			return SyncResult{}, err
		}
	}
	if wins {
		reset, err := s.resetSince(ctx, p)
		if err != nil {
			return SyncResult{}, err
		}
		if !reset {
			if err := s.writePlace(ctx, p, stored.version+1, holdStay, rowAt); err != nil {
				return SyncResult{}, err
			}
			return SyncResult{Status: statusApplied}, nil
		}
	}
	in := Place{Progression: p.to, DeviceID: s.b.DeviceID, UpdatedAt: mine.UpdatedAt}
	var storedPlace *Place
	if stored == nil {
		var err error
		if in.Version, err = s.firstVersion(ctx, key); err != nil {
			return SyncResult{}, err
		}
	} else {
		in.Version = stored.version + 1
		storedPlace = &Place{Progression: stored.position, DeviceID: stored.deviceID,
			UpdatedAt: stored.updatedAt, Version: stored.version}
		if chained {
			// The chain's end is this device's own last span, dated by its POST's
			// shift, which carries that request's time on the way: a later POST's
			// span (a bare move just after a pause) can land dated a little before
			// it, so one ending up to historyJoinOverlap before it still comes
			// after it, as continues reads a start (fe#216).
			storedPlace.UpdatedAt = formatSessionTime(parseSessionTime(chainAt).Add(-historyJoinOverlap))
		}
	}
	seen := base
	if stored != nil && stored.deviceID != s.b.DeviceID && base != nil && *base == stored.version {
		saw, err := s.sawRow(ctx, p, stored)
		if err != nil {
			return SyncResult{}, err
		}
		if !saw {
			seen = nil // raised past what the span saw: ordered by time, as one sent without
		}
	}
	outcome := ResolvePlace(storedPlace, in, seen)
	if (outcome == PlaceApply || outcome == PlaceApplyDiverged) && s.heldByStay(stored, base) {
		outcome = PlaceKeepStored
	}
	divergedFromSeen := (outcome == PlaceKeepStored || outcome == PlaceApplyDiverged) && base != nil && *base > 0
	if (p.ev.Start == "resume" || p.ev.Start == "continue") && stored != nil && !stored.finished &&
		p.to < stored.position-resumeBehindSlack && !divergedFromSeen {
		// A span carrying on from this device's offered place (a jump behind the
		// row, then its continue chain) takes the offer with it, so the place
		// offered is where the device got to, not where it began.
		if stored.otherPosition.Valid && stored.otherDeviceID.String == s.b.DeviceID &&
			math.Abs(p.from-stored.otherPosition.Float64) <= historyJoinPos {
			if err := s.setOther(ctx, key, mine, stored.version+1); err != nil {
				return SyncResult{}, err
			}
		}
		return SyncResult{Status: statusNotApplied, Reason: reasonResumeBehind, OtherPlace: mine}, nil
	}
	switch outcome {
	case PlaceStale:
		return SyncResult{Status: statusNotApplied, Reason: reasonOlder}, nil
	case PlaceKeepStored:
		// The stored row stays; the span's place is offered (and kept on the row,
		// unless it is the same device's or about the same place) at the row's
		// next version: the row's own device acknowledged the current one before
		// the offer existed, so a base of it must not clear an offer that device
		// never received.
		if s.b.DeviceID != stored.deviceID && math.Abs(p.to-stored.position) > otherPlaceMin {
			if err := s.setOther(ctx, key, mine, stored.version+1); err != nil {
				return SyncResult{}, err
			}
		}
		return SyncResult{Status: statusDiverged, Kept: "stored", OtherPlace: mine}, nil
	case PlaceApplyDiverged:
		lost := &ListeningOtherPlace{Position: stored.position, DeviceID: stored.deviceID,
			DeviceName: stored.deviceName, UpdatedAt: stored.updatedAt}
		if err := s.writePlace(ctx, p, in.Version, keepOffer, rowAt); err != nil {
			return SyncResult{}, err
		}
		if stored.deviceID != s.b.DeviceID && math.Abs(p.to-stored.position) > otherPlaceMin {
			if err := s.setOther(ctx, key, lost, in.Version); err != nil {
				return SyncResult{}, err
			}
		}
		return SyncResult{Status: statusDiverged, Kept: "event", OtherPlace: lost}, nil
	}
	// Applied: an offered place is cleared by a device that had seen it: its base
	// as sent (never the in-batch chaining's, which the device didn't see) at or
	// after the version it was recorded at.
	sent := p.ev.BaseVersion
	offer := keepOffer
	if stored != nil && stored.otherVersion.Valid && sent != nil && *sent >= stored.otherVersion.Int64 {
		offer = clearOffer
	}
	// The chain never moves back (as finish keeps it): a span applied inside the
	// overlap before the chain's end leaves that end, so the device's next span
	// is measured from its last real end, not 2 s further back each time.
	spanAt := formatSessionTime(p.ended)
	if chained {
		spanAt = laterStamp(spanAt, chainAt)
	}
	if err := s.writeChainedPlace(ctx, p, in.Version, offer, rowAt, spanAt); err != nil {
		return SyncResult{}, err
	}
	return SyncResult{Status: statusApplied}, nil
}

// placeOffer is what writePlace does with the row's offered place (other_*)
// and a Stay's hold (stay_version).
type placeOffer int

const (
	keepOffer  placeOffer = iota // keep the offered place
	clearOffer                   // drop it: the device had seen it
	holdStay                     // drop it and hold the row for a Stay that won (stay_version = version)
)

// writePlace stores a span's place at version: position, length (the span's,
// else the book's, else kept), speed (a furthest-only batch's keeps the
// row's), device, updatedAt and version, a start when none; never the finish
// state; offer says what happens to the offered place and a Stay's hold. The
// span's end is the newest link of the device's chain, kept on the row at
// version (span_at, span_version: chainOf) for its next span, in this POST or a
// later one. The span as the device sent it (its ended_at and to_pos) is the
// row's last span at version (last_span_*, 0098: Progress.LastSpan); a
// furthest-only batch's place leaves none (no device clock dated it: Audible's
// time, or the Bridge's, and its place may be clamped to the end). A Stay's
// hold (stay_version) is kept while the row stays this device's (the Stay's
// own device writing again) and dropped when another device's place replaces
// it, unless offer is holdStay.
func (s *syncRun) writePlace(ctx context.Context, p syncPrepared, version int64, offer placeOffer, updatedAt string) error {
	return s.writeChainedPlace(ctx, p, version, offer, updatedAt, formatSessionTime(p.ended))
}

// writeChainedPlace is writePlace with the chain's end given (spanAt): the
// span's own end, or the later end of the chain it was applied on
// (resolveListen).
func (s *syncRun) writeChainedPlace(ctx context.Context, p syncPrepared, version int64, offer placeOffer,
	updatedAt, spanAt string) error {
	key := p.target.Key
	clear, stay := offer != keepOffer, offer == holdStay
	var lastEnd, lastPos any // NULL: no last span (a furthest-only place)
	if !s.b.FurthestOnly {
		lastEnd, lastPos = formatSessionTime(p.sentEnd), p.ev.ToPos
	}
	if _, err := s.tx.ExecContext(ctx,
		`INSERT INTO progress(user_id, library_id, rel_path, position, duration, finished, playback_speed,
		     version, device_id, device_name, updated_at, started_at, span_at, span_version,
		     last_span_end, last_span_pos, last_span_version)
		 VALUES(?1,?2,?3,?4,?5,0,?6,?7,?8,?9,?10,?11,?13,?14,?17,?18,?7)
		 ON CONFLICT(user_id, library_id, rel_path) DO UPDATE SET
		     position=excluded.position,
		     duration=CASE WHEN excluded.duration > 0 THEN excluded.duration ELSE progress.duration END,
		     playback_speed=CASE WHEN ?15 THEN progress.playback_speed ELSE excluded.playback_speed END,
		     version=excluded.version, device_id=excluded.device_id,
		     device_name=excluded.device_name, updated_at=excluded.updated_at,
		     started_at=COALESCE(progress.started_at, excluded.started_at),
		     other_position=CASE WHEN ?12 THEN NULL ELSE progress.other_position END,
		     other_device_id=CASE WHEN ?12 THEN NULL ELSE progress.other_device_id END,
		     other_device_name=CASE WHEN ?12 THEN NULL ELSE progress.other_device_name END,
		     other_at=CASE WHEN ?12 THEN NULL ELSE progress.other_at END,
		     other_version=CASE WHEN ?12 THEN NULL ELSE progress.other_version END,
		     span_at=excluded.span_at, span_version=excluded.span_version,
		     last_span_end=excluded.last_span_end, last_span_pos=excluded.last_span_pos,
		     last_span_version=excluded.last_span_version,
		     stay_version=CASE WHEN ?16 THEN excluded.version
		                       WHEN progress.device_id = excluded.device_id THEN progress.stay_version END`,
		s.b.UserID, key.LibraryID, key.Path, p.to, p.length(), p.speed, version, s.b.DeviceID, s.b.DeviceName,
		updatedAt, p.started.UTC().Format(time.RFC3339), clear, spanAt, version, s.b.FurthestOnly, stay,
		lastEnd, lastPos); err != nil {
		return err
	}
	s.written[key] = version
	return s.ownAudiblePlace(ctx, key)
}

// ownAudiblePlace names a furthest-only batch's device (an Audible account's,
// "audible:<account>") on the row whose place it has just written: the guard
// (migration 0085) takes an Audible device off every row a write gives a place
// (an insert, a new position or finish), so a place another writer moved never
// stays the account's, which GET /bridge/progress would never offer to Audible.
// This statement sets only the device, so the guard leaves it. No other batch
// names one: its device is its own (/me/listening/sync refuses an Audible id).
func (s *syncRun) ownAudiblePlace(ctx context.Context, key Ref) error {
	if !s.b.FurthestOnly {
		return nil
	}
	return nameAudibleDevice(ctx, s.tx, s.b.UserID, key, s.b.DeviceID, s.b.DeviceName)
}

// nameAudibleDevice names an Audible account's device on a user's row at key,
// inside tx, after a write the guard (migration 0085) took it off: the Audible
// route's own place (ownAudiblePlace), or a move that left it as the account
// wrote it (carriedAudiblePlace). It sets only the device, so the guard leaves
// it.
func nameAudibleDevice(ctx context.Context, tx *sql.Tx, userID int64, key Ref, deviceID, deviceName string) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE progress SET device_id = ?1, device_name = ?2
		  WHERE user_id = ?3 AND library_id = ?4 AND rel_path = ?5
		    AND (device_id IS NOT ?1 OR device_name IS NOT ?2)`,
		deviceID, deviceName, userID, key.LibraryID, key.Path)
	return err
}

// staysWin reports whether a Stay span wins over the row (S1, 0080): its base
// as sent is a version this device saw (above 0, at most the row's), the row is
// not finished, no other device's Stay holds it at a version above that base,
// no explicit non-listening write (editVersion, explicitWriteSet) came after
// that base, and either the row is the very version the Stay answered, written
// by another device before the Stay ended (sawRow: nothing was written since, so
// a row dated later says only that a clock is wrong: server#746), or its time is
// no more than staySlack after the Stay's end: listening that went on longer
// after the Stay, or a Stay made offline long ago, is not beaten. On this
// device's own row its base is not taken at its word (ResolvePlace): a Stay on
// the row's version is measured from when the server had the span that wrote it
// (writtenAt), which another device's clock never dated. Otherwise the row's
// time is its updated_at, which never moves back and is never before its
// device's last span end (writePlace, finish), not that end (span_at): a place
// that ended long ago and was applied over newer listening (a late backlog
// further on, an Audible place) leaves span_at old on a row heard since, which
// an old Stay must not beat. A PUT is an old app's listening, not an edit, so
// only its time counts.
func (s *syncRun) staysWin(ctx context.Context, p syncPrepared, stored *syncRow) (bool, error) {
	sent := p.ev.BaseVersion
	switch {
	case stored == nil || sent == nil || *sent <= 0 || *sent > stored.version || stored.finished:
		return false, nil
	case s.heldByStay(stored, sent):
		return false, nil
	case stored.editVersion.Valid && stored.editVersion.Int64 > *sent:
		return false, nil
	}
	t, ok := ParseStamp(stored.updatedAt)
	if *sent == stored.version {
		if stored.deviceID != s.b.DeviceID {
			if saw, err := s.sawRow(ctx, p, stored); err != nil || saw {
				return saw, err
			}
		} else if _, chained := s.chainOf(stored); chained {
			var err error
			if t, err = s.writtenAt(ctx, p.target.Key, stored); err != nil {
				return false, err
			}
		}
	}
	return ok && !t.After(p.ended.Add(staySlack)), nil
}

// sawRow reports whether a span whose base is the version of another device's
// row can have seen that row: it ended no earlier than the row was written. A
// base alone doesn't say so: players (to 2.7.1 at least) close a span a killed
// app or tab left open on the version acknowledged since (baseAtClose), so a
// span from before the row can name it. Unlike a reading save's, a span's time
// is corrected to the server's clock, which also stamps when a row was written
// (writtenAt): the two may be off by the time of a request (historyJoinOverlap).
// A span no older than the row's own time is ordered after it either way.
func (s *syncRun) sawRow(ctx context.Context, p syncPrepared, stored *syncRow) (bool, error) {
	if t, ok := ParseStamp(stored.updatedAt); !ok || !p.ended.Before(t) {
		return true, nil
	}
	at, err := s.writtenAt(ctx, p.target.Key, stored)
	return !p.ended.Before(at.Add(-historyJoinOverlap)), err
}

// writtenAt is when the server wrote the row's place, by its own clock: the
// receipt of the newest event of the row's device that took the row (one
// applied, or a span that diverged and was kept: it ended at span_at). The row's
// own times don't say it: an old app's PUT is dated by its device, up to
// maxClockAhead ahead, and a late backlog further on, applied over newer
// listening, ended long before the server had it. A row an edit, an import or a
// move wrote (editVersion, with no span_at: those are in no log) has the time it
// was given, its updated_at; one whose event the log no longer holds, or that is
// from before the log, that time less maxClockAhead (it may be a PUT's).
func (s *syncRun) writtenAt(ctx context.Context, key Ref, stored *syncRow) (time.Time, error) {
	at, _ := ParseStamp(stored.updatedAt)
	if !stored.spanAt.Valid && stored.editVersion.Valid && stored.editVersion.Int64 >= stored.version {
		return at, nil
	}
	var received sql.NullString
	if err := s.tx.QueryRowContext(ctx,
		`SELECT MAX(received_at) FROM listening_events
		  WHERE library_id = ? AND rel_path = ? AND user_id = ? AND device_id = ? AND kind <> ?
		    AND (status = ? OR (status = ? AND ended_at = ?))`,
		key.LibraryID, key.Path, s.b.UserID, stored.deviceID, eventReset,
		statusApplied, statusDiverged, stored.spanAt).Scan(&received); err != nil {
		return time.Time{}, err
	}
	if !received.Valid {
		return at.Add(-maxClockAhead), nil
	}
	return parseSessionTime(received.String), nil
}

// beforeStay reports whether a Stay holds the row (stay_version) and the span
// (or finish) ended at or before that Stay did: a furthest-only place, or any
// finish, from before the listener chose the held place. The Stay's time is
// its own span's end, read from the log (the newest applied "stay" span of the
// row's device on the book: a held row is still its Stay's device's), never
// the row's updated_at:
// the Stay's device listening on moves that on and keeps the hold, and a place
// heard in the Audible app since the Stay is a new one (furthest wins) however
// late the Bridge brings it. The row's time is never before the Stay's, so a
// span after it needs no lookup. A Stay the log no longer holds (pruned at
// SyncRetention) is older than any place a batch may carry (syncRejectAge).
// Never the Stay's own device's finish: a device's events arrive in the order
// it made them, so its finish after its Stay was made after it, though the two
// batches' shifts (or a Stay span that ran to the book's end, stamped with its
// finish) may date it at or before the Stay.
func (s *syncRun) beforeStay(ctx context.Context, p syncPrepared, stored *syncRow) (bool, error) {
	if !stored.stayVersion.Valid || stored.deviceID == s.b.DeviceID {
		return false, nil
	}
	if t, ok := ParseStamp(stored.updatedAt); ok && p.ended.After(t) {
		return false, nil
	}
	key := p.target.Key
	var stayed sql.NullString
	if err := s.tx.QueryRowContext(ctx,
		`SELECT MAX(ended_at) FROM listening_events
		  WHERE library_id = ? AND rel_path = ? AND user_id = ? AND device_id = ?
		    AND kind = ? AND start = ? AND status = ?`,
		key.LibraryID, key.Path, s.b.UserID, stored.deviceID, EventListen, startStay, statusApplied).
		Scan(&stayed); err != nil {
		return false, err
	}
	return stayed.Valid && !p.ended.After(parseSessionTime(stayed.String)), nil
}

// resetSince reports whether Stay span p's base (sent, staysWin) may name a
// version of a row that is gone: the user's row on the book was deleted (an
// import's undo taking back a row it made: logged as a "reset" event,
// logProgressReset) at or after the span ended, or had reached the base's
// version when it was (a Stay answering an offer shown before the undo, sent
// after it on that stale base). The base then can't say what the Stay saw
// (server#415): it is a plain jump. Whatever writes the row again starts above
// the deleted row's version (firstProgressVersion), so a Stay on a version written
// since still wins. The log keeps a reset longer than any event may be dated
// (SyncRetention over syncRejectAge).
func (s *syncRun) resetSince(ctx context.Context, p syncPrepared) (bool, error) {
	version, at, ok, err := lastReset(ctx, s.tx, s.b.UserID, p.target.Key)
	if err != nil || !ok {
		return false, err
	}
	return *p.ev.BaseVersion <= version || at >= formatSessionTime(p.ended), nil
}

// lastReset reads the user's resets of the book's row in the log (eventReset):
// the highest version a deleted row had, and when the newest reset was (fixed
// width); ok is false for none.
func lastReset(ctx context.Context, q querier, userID int64, key Ref) (version int64, at string, ok bool, err error) {
	var v sql.NullInt64
	var a sql.NullString
	err = q.QueryRowContext(ctx,
		`SELECT MAX(base_version), MAX(ended_at) FROM listening_events
		  WHERE library_id = ? AND rel_path = ? AND user_id = ? AND kind = ?`,
		key.LibraryID, key.Path, userID, eventReset).Scan(&v, &a)
	return v.Int64, a.String, a.Valid, err
}

// firstProgressVersion is the lowest version a write that creates userID's
// row on key may give it: 1, or one above the highest version a deleted row on
// the book had (lastReset), so a base a device acknowledged before the reset
// never names a version of the new row (ResolvePlace, heldByStay and staysWin
// read it as seen). Every writer that creates a row starts at or above it: a
// sync (firstVersion), a PUT (SaveProgressFrom), an edit (editProgress) and an
// import (floorNewVersions).
func firstProgressVersion(ctx context.Context, q querier, userID int64, key Ref) (int64, error) {
	version, _, _, err := lastReset(ctx, q, userID, key)
	return version + 1, err
}

// firstVersion is the version a sync gives a row it creates
// (firstProgressVersion).
func (s *syncRun) firstVersion(ctx context.Context, key Ref) (int64, error) {
	return firstProgressVersion(ctx, s.tx, s.b.UserID, key)
}

// heldByStay reports whether another device's Stay holds the row against this
// span (S2, 0080): the span's base (after in-batch chaining) is below the
// Stay's version, or none was sent, so the span was made without seeing it.
func (s *syncRun) heldByStay(stored *syncRow, base *int64) bool {
	return stored != nil && stored.stayVersion.Valid && stored.deviceID != s.b.DeviceID &&
		(base == nil || *base < stored.stayVersion.Int64)
}

// chainOf is this device's span chain on the row (server#289, 0062): the end of
// the span it last applied there, or of a finish or unfinish of its own after
// it (span_at), while the row is still as that write left it (this device's, at
// span_version; every other writer ends it: endSpanChain). The device's next
// span compares with that end, not with the row's updated_at that a diverged
// apply kept later (writePlace), whether it comes in this POST or a later one,
// so a backlog split across POSTs (the player halving a batch on 413, an outbox
// longer than one batch) is compared as one POST would be; its base-0 spans
// chain only from the first that continues (continues), where one POST would
// have chained every span after its first write.
func (s *syncRun) chainOf(stored *syncRow) (string, bool) {
	if stored == nil || stored.deviceID != s.b.DeviceID || !stored.spanAt.Valid {
		return "", false
	}
	return stored.spanAt.String, true
}

// continues reports whether listen span p carries on from a chain ending at end
// on a row at position: it starts where (historyJoinPos) or when
// (historyJoinGap, historyJoinOverlap before) the chain ended. A base-0 span
// that does resolves on the row's version, as a later base-0 span of the same
// POST does; one that doesn't is still diverged from the device's own place (a
// device signed out and back in).
func continues(p syncPrepared, end string, position float64) bool {
	at := parseSessionTime(end)
	after := !p.started.Before(at.Add(-historyJoinOverlap))
	when := after && !p.started.After(at.Add(historyJoinGap))
	where := after && math.Abs(p.from-position) <= historyJoinPos
	return when || where
}

// laterStamp is the later of a span's end (fixed-width) and a stored row's
// updated_at, which a legacy PUT may have written in any RFC3339 form; the
// span's when the stored one doesn't parse.
func laterStamp(span, stored string) string {
	if t, err := time.Parse(time.RFC3339Nano, stored); err == nil && t.After(parseSessionTime(span)) {
		return stored
	}
	return span
}

// setOther keeps place on the row as its offered place, recorded at version.
func (s *syncRun) setOther(ctx context.Context, key Ref, place *ListeningOtherPlace, version int64) error {
	_, err := s.tx.ExecContext(ctx,
		`UPDATE progress SET other_position = ?, other_device_id = ?, other_device_name = ?, other_at = ?,
		     other_version = ?
		  WHERE user_id = ? AND library_id = ? AND rel_path = ?`,
		place.Position, place.DeviceID, place.DeviceName, place.UpdatedAt, version,
		s.b.UserID, key.LibraryID, key.Path)
	return err
}

// finish applies a finish or unfinish newer than the row's last finish-state
// change (else "older"): finish marks the book finished (dated at, to the
// second, unless it already was), moves the place to the end when the length
// is known and drops the offered place (the listener chose the end, as Mark
// finished does); unfinish clears the finish and keeps the place, and takes a
// finished row for this device (so the restart span that follows it resolves
// on this device's own row, not as diverged from the device that finished
// it). Both bump the version and record at as finish_changed_at; the base is
// ignored. A change that leaves the row this device's is its chain's newest
// link (span_at, chainOf), in this POST and the next, unless the chain already
// ends later or the row's time is later than the change; an unfinish of
// another device's unfinished row takes nothing, so this device's next base-0
// span still diverges from that row. An unfinish with no row has nothing to
// change (applied, nothing written). Both are explicit writes, not listening
// (explicitWriteSet): they end a Stay's hold and record their edit_version,
// except an unfinish of a row that isn't finished, which changes neither the
// place nor the finish (a device that saw the book finished, late), so it
// leaves a Stay's hold to hold that device's backlog. A finish made at or
// before the Stay that holds the row is "behind" (beforeStay), any other
// device's: the Stay is the listener's later word (server#415; an offline
// finish arriving after it ended the hold), and an Audible one is a place at
// the book's end, which the Bridge sends as both a listen and a finish. A finish is
// compared with the last finish-state change as finishChange dates it.
func (s *syncRun) finish(ctx context.Context, p syncPrepared) (SyncResult, error) {
	key := p.target.Key
	if s.b.FurthestOnly && p.ev.Kind == EventUnfinish {
		return SyncResult{Status: statusNotApplied, Reason: reasonBehind}, nil
	}
	stored, err := s.row(ctx, key)
	if err != nil {
		return SyncResult{}, err
	}
	if p.ev.Kind == EventFinish && stored != nil {
		before, err := s.beforeStay(ctx, p, stored)
		if err != nil {
			return SyncResult{}, err
		}
		if before {
			return SyncResult{Status: statusNotApplied, Reason: reasonBehind}, nil
		}
	}
	if stored != nil && stored.finishChangedAt.Valid {
		when, err := s.finishChange(ctx, p, stored)
		if err != nil {
			return SyncResult{}, err
		}
		if !when.After(parseSessionTime(stored.finishChangedAt.String)) {
			return SyncResult{Status: statusNotApplied, Reason: reasonOlder}, nil
		}
	}
	s.changed[key] = true
	at := formatSessionTime(p.ended)
	day := p.ended.UTC().Format(time.RFC3339)
	if stored == nil {
		if p.ev.Kind == EventUnfinish {
			return SyncResult{Status: statusApplied}, nil
		}
		duration := 0.0
		if p.target.Book != nil {
			duration = p.target.Book.Duration
		}
		first, err := s.firstVersion(ctx, key)
		if err != nil {
			return SyncResult{}, err
		}
		if _, err := s.tx.ExecContext(ctx,
			`INSERT INTO progress(user_id, library_id, rel_path, position, duration, finished, playback_speed,
			     version, device_id, device_name, updated_at, started_at, finished_at, finish_changed_at,
			     span_at, span_version, edit_version)
			 VALUES(?1,?2,?3,?4,?5,1,1,?6,?7,?8,?9,?10,?11,?12,?13,?6,?6)`,
			s.b.UserID, key.LibraryID, key.Path, duration, duration, first, s.b.DeviceID, s.b.DeviceName, at, day, day,
			at, at); err != nil {
			return SyncResult{}, err
		}
		s.written[key] = first
		return SyncResult{Status: statusApplied}, s.ownAudiblePlace(ctx, key)
	}
	// The row's time never moves back (a later save elsewhere stays later).
	updated := laterStamp(at, stored.updatedAt)
	version := stored.version + 1
	// takes: the row is this device's after the change (a finish takes it, an
	// unfinish a finished row, and its own stays its own). The change then moves
	// the device's chain here (span_at at the new version): its next span, in
	// this POST or a later one, compares with it, not the row's kept time (a
	// finish, an unfinish, then the restart that follows them), and a base-0 one
	// resolves on this version. Else the row stays another device's: its chain
	// ends (NULL) and this device's base-0 spans still diverge from it.
	takes := p.ev.Kind == EventFinish || stored.finished || stored.deviceID == s.b.DeviceID
	var chainAt, chainVersion any
	if takes {
		// The chain never moves back (a late batch's earlier finish keeps the
		// end of the device's later span) and never starts before the row's own
		// time (a save elsewhere since stays newer than the device's next span,
		// which compares with updated_at as it would without a chain).
		if end, chained := s.chainOf(stored); chained {
			chainAt, chainVersion = laterStamp(at, end), version
		} else if updated == at {
			chainAt, chainVersion = at, version
		}
	}
	if p.ev.Kind == EventFinish {
		duration := stored.duration
		if duration <= 0 && p.target.Book != nil {
			duration = p.target.Book.Duration
		}
		_, err = s.tx.ExecContext(ctx,
			`UPDATE progress SET finished = 1, finished_at = CASE WHEN finished THEN finished_at ELSE ?1 END,
			     position = CASE WHEN ?2 > 0 THEN ?2 ELSE position END,
			     duration = CASE WHEN ?2 > 0 THEN ?2 ELSE duration END,
			     version = ?3, device_id = ?4, device_name = ?5, updated_at = ?6, finish_changed_at = ?7,
			     span_at = ?11, span_version = ?12, `+endStayHold+`, edit_version = ?3,
			     `+clearOtherPlace+`
			  WHERE user_id = ?8 AND library_id = ?9 AND rel_path = ?10`,
			day, duration, version, s.b.DeviceID, s.b.DeviceName, updated, at,
			s.b.UserID, key.LibraryID, key.Path, chainAt, chainVersion)
	} else {
		device, name := stored.deviceID, stored.deviceName
		if stored.finished {
			device, name = s.b.DeviceID, s.b.DeviceName
		}
		_, err = s.tx.ExecContext(ctx,
			`UPDATE progress SET finished = 0, finished_at = NULL, version = ?, device_id = ?, device_name = ?,
			     updated_at = ?, finish_changed_at = ?,
			     span_at = ?, span_version = ?,
			     stay_version = CASE WHEN finished THEN NULL ELSE stay_version END,
			     edit_version = CASE WHEN finished THEN ? ELSE edit_version END
			  WHERE user_id = ? AND library_id = ? AND rel_path = ?`,
			version, device, name, updated, at, chainAt, chainVersion, version,
			s.b.UserID, key.LibraryID, key.Path)
	}
	if err != nil {
		return SyncResult{}, err
	}
	if !takes {
		return SyncResult{Status: statusApplied}, nil
	}
	s.written[key] = version
	return SyncResult{Status: statusApplied}, s.ownAudiblePlace(ctx, key)
}

// finishChange is when a finish (or unfinish) happened, as compared with the
// row's last finish-state change (finish_changed_at): its corrected time,
// except for a finish made without seeing the row's last explicit write (its
// base, as sent, below edit_version, or none) that this batch did not make
// itself, which is dated back by the batch's transit. A base at the row's own
// version saw all there is, where edit_version is above it (a row a move or
// join carried alone, carryProgress). A sent_at shift is the device's clock
// skew plus the request's time on the way, so a finish sent just before an edit
// (an Undo of it, on the book page) and landing after it was dated after the
// edit by that time, and finished the book again (server#415). The transit is
// at most maxFinishTransit, so a skewed clock moves it back no further. Nor is a
// finish dated back past this token's own finish-state change (a restart whose
// answer it has not had yet, so its base lags): the device saw that one, and on
// a clock running behind the transit would date the finish before it. An unfinish is never dated back: a restart
// just after a finish this device has no answer for yet must not become
// "older" than it.
func (s *syncRun) finishChange(ctx context.Context, p syncPrepared, stored *syncRow) (time.Time, error) {
	key := p.target.Key
	if p.ev.Kind != EventFinish || s.transit <= 0 || !stored.editVersion.Valid || s.changed[key] {
		return p.ended, nil
	}
	if base := p.ev.BaseVersion; base != nil && *base >= min(stored.editVersion.Int64, stored.version) {
		return p.ended, nil
	}
	if own, err := s.ownFinishChange(ctx, key, stored.finishChangedAt.String, EventFinish, EventUnfinish); err != nil || own {
		return p.ended, err
	}
	return p.ended.Add(-s.transit), nil
}

// recordListening counts a span's listening (every stored listen, whatever its
// place did): the token's session (marked finished when finished: the token's
// finish came just after it, finishedAfter) and the user's history, at the
// span's corrected times.
func (s *syncRun) recordListening(ctx context.Context, p syncPrepared, finished bool) error {
	listened := listenedBetween(p.ended.Sub(p.started), p.played, p.speed)
	if err := s.recordSpan(ctx, p, listened, finished); err != nil {
		return err
	}
	if listened < 1 {
		return nil
	}
	return s.recordHistory(ctx, p)
}

// recordSpan folds a span into the token's session on the book, as
// RecordHeartbeat folds a save, with the span's own times instead of the
// server's: it extends the token's newest session on the book that began by the
// span's start (latestSession) when the span starts within SessionGap of its
// last save (or later, playback having run on: continuousPlayback, within
// resumeWindow), else opens one at the span's start. Its listening is
// listenedBetween's clip of the span (a seek ahead, or a span longer than its
// wall time, is not listening). Only a span ending within livePlaying of now can
// be marked transcoded; finished marks the session finished.
func (s *syncRun) recordSpan(ctx context.Context, p syncPrepared, listened float64, finished bool) error {
	hb := Heartbeat{UserID: s.b.UserID, Ref: p.target.Key, TokenID: s.b.TokenID, DeviceName: s.b.DeviceName,
		Client: s.b.Client, Position: p.to, Duration: p.length(), Speed: p.speed, Finished: finished,
		Transcoded: p.target.Transcoding && s.now.Sub(p.ended) <= livePlaying}
	open, err := latestSession(ctx, s.tx, hb, p.started)
	if err != nil {
		return err
	}
	if open != nil {
		gap := p.started.Sub(parseSessionTime(open.lastAt))
		if gap > SessionGap && !continuousPlayback(gap, p.from-open.endPos, p.speed) {
			open = nil
		}
	}
	ended := formatSessionTime(p.ended)
	if open == nil {
		return insertSession(ctx, s.tx, hb, formatSessionTime(p.started), ended, p.from, p.to, listened)
	}
	return extendSession(ctx, s.tx, open.id, hb, ended, p.to, listened)
}

// finishSession marks the token's session on the book finished for a finish
// event (server#284), as a PUT saying finished marks the session it lands in
// (RecordHeartbeat): the session that was open when the device finished, the
// newest one begun by the finish whose last span ended at most SessionGap
// before it. Whatever the row did with the finish (applied, or older than its
// last finish-state change): the listener finished the book in that session.
// A finish with no such session (Mark finished on a book not played lately)
// opens none, so it adds no session that never listened.
func (s *syncRun) finishSession(ctx context.Context, p syncPrepared) error {
	hb := Heartbeat{UserID: s.b.UserID, Ref: p.target.Key, TokenID: s.b.TokenID}
	open, err := latestSession(ctx, s.tx, hb, p.ended)
	if err != nil || open == nil || p.ended.Sub(parseSessionTime(open.lastAt)) > SessionGap {
		return err
	}
	_, err = s.tx.ExecContext(ctx, `UPDATE listening_sessions SET finished = 1 WHERE id = ?`, open.id)
	return err
}

// recordHistory adds a span to the user's listening history: it extends a row
// on the book (one recorded here, not imported) that ended just before the
// span began (historyJoinGap, or up to historyJoinOverlap after) where it
// begins (historyJoinPos), the newest such, so a run of 15 s continue spans is
// one row, a late backlog's too when another device's row on the book is newer;
// otherwise it adds a row of its own. The lookup is a range on
// idx_history_user_path_ended (0061), history times being fixed-width text.
func (s *syncRun) recordHistory(ctx context.Context, p syncPrepared) error {
	key := p.target.Key
	ended := formatSessionTime(p.ended)
	var id int64
	err := s.tx.QueryRowContext(ctx,
		`SELECT id FROM listening_history
		  WHERE user_id = ? AND library_id = ? AND rel_path = ? AND import_id = 0
		    AND ended_at BETWEEN ? AND ? AND ABS(to_pos - ?) <= ?
		  ORDER BY ended_at DESC, id DESC LIMIT 1`,
		s.b.UserID, key.LibraryID, key.Path, formatSessionTime(p.started.Add(-historyJoinGap)),
		formatSessionTime(p.started.Add(historyJoinOverlap)), p.from, historyJoinPos).Scan(&id)
	switch {
	case err == nil:
		_, err = s.tx.ExecContext(ctx,
			`UPDATE listening_history SET to_pos = ?, ended_at = MAX(ended_at, ?) WHERE id = ?`, p.to, ended, id)
		return err
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	_, err = s.tx.ExecContext(ctx,
		`INSERT INTO listening_history(user_id, library_id, rel_path, from_pos, to_pos, started_at, ended_at)
		 VALUES(?,?,?,?,?,?,?)`, s.b.UserID, key.LibraryID, key.Path, p.from, p.to, formatSessionTime(p.started), ended)
	return err
}

// eventRow is one listening_events row: a sync event after its checks, or a
// legacy PUT's (putEvent).
type eventRow struct {
	userID                    int64
	id, kind                  string
	ref                       Ref
	deviceID                  string
	tokenID                   int64
	from, to, speed, duration float64
	started, ended            string
	shift                     float64
	start                     string
	base                      *int64
	status, reason, received  string
}

// insertEvent logs r in tx (an id already stored is left as it is).
func insertEvent(ctx context.Context, tx *sql.Tx, r eventRow) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO listening_events(user_id, event_id, library_id, rel_path, kind, device_id, token_id,
		     from_pos, to_pos, speed, duration, started_at, ended_at, clock_shift, start, base_version,
		     status, reason, received_at)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		 ON CONFLICT(user_id, event_id) DO NOTHING`,
		r.userID, r.id, r.ref.LibraryID, r.ref.Path, r.kind, r.deviceID, r.tokenID,
		r.from, r.to, r.speed, r.duration, r.started, r.ended, r.shift, r.start, r.base,
		r.status, r.reason, r.received)
	return err
}

// localEventID is the id of an event the server logs itself (no client sent
// one): prefix and 16 random hex digits.
func localEventID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

// putEvent is a legacy PUT .../progress of in by userID's token tokenID as a
// listening event (SaveProgressFrom): a zero-length span at in's place, at at
// (its updated_at, fixed width), received now; the caller sets its status.
func putEvent(userID int64, in Progress, tokenID int64, at, received string) eventRow {
	return eventRow{userID: userID, id: localEventID("put-"), kind: eventPut, ref: in.Ref,
		deviceID: in.DeviceID, tokenID: tokenID, from: in.Position, to: in.Position, speed: in.PlaybackSpeed,
		duration: in.Duration, started: at, ended: at, received: received}
}

// logProgressReset records, inside tx, that userID's progress row on ref, at
// version, was deleted at now (an import's undo of a row it made), as a
// "reset" event in the log (version as its base_version): a Stay made before
// it, or on a base up to version, no longer wins (resetSince), and whatever
// writes the row again starts above version (firstProgressVersion).
func logProgressReset(ctx context.Context, tx *sql.Tx, userID int64, ref Ref, version int64, now time.Time) error {
	at := formatSessionTime(now)
	return insertEvent(ctx, tx, eventRow{userID: userID, id: localEventID("reset-"), kind: eventReset,
		ref: ref, speed: 1, started: at, ended: at, base: &version, status: statusApplied, received: at})
}

// PruneListeningEvents deletes the stored events that ended before cutoff, a
// batch at a time, and returns how many it deleted. The launcher runs it at
// startup and daily beside PruneSessions, at now - SyncRetention.
func (c *Catalog) PruneListeningEvents(ctx context.Context, cutoff time.Time) (int, error) {
	const batch = 5000
	total := 0
	for {
		res, err := c.db.ExecContext(ctx,
			`DELETE FROM listening_events WHERE id IN
			   (SELECT id FROM listening_events WHERE ended_at < ? LIMIT ?)`, formatSessionTime(cutoff), batch)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += int(n)
		if n < batch {
			return total, nil
		}
	}
}
