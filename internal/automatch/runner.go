// Package automatch schedules community match runs after indexing settles.
package automatch

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/matchrun"
	"github.com/kodestar/audiosilo-server/internal/pool"
)

// readyWait bounds the first batch's wait for mirror mode's local copy, as
// chaptercheck's and upcoming's: a copy that never loads must not hold every
// on-add match and LibriVox refresh back for good.
const readyWait = 10 * time.Minute

// retryLimit is how many later automatic runs ask again for a new book whose
// lookup failed without an outage; then it is left to Health's manual match.
const retryLimit = 3

type Options struct {
	On, Metadata, ScansBusy func() bool
	Region                  func() string
	Loaded                  func() <-chan struct{}
	Log                     *slog.Logger
}

type Runner struct {
	cat                            *catalog.Catalog
	runs                           *matchrun.Runner
	opt                            Options
	kick, refresh                  chan struct{}
	generation, metadataGeneration atomic.Uint64
	working                        atomic.Int64
	// stopped holds automatic runs back after an admin's Stop, until the next
	// book change (Kick, QueueRefresh) or a restart.
	stopped atomic.Bool
	// erredUntil (Unix nanoseconds) is the end of the hour Run waits after a
	// batch that erred, kept only in memory as that wait is.
	erredUntil                    atomic.Int64
	quiet, short, poll, busyRetry time.Duration
	readyWait, retryDelay         time.Duration
	wakeMu                        sync.Mutex
	wake                          *time.Timer // kicks when a failed lookup is due again
}

func New(cat *catalog.Catalog, runs *matchrun.Runner, opt Options) *Runner {
	if opt.Log == nil {
		opt.Log = slog.Default()
	}
	return &Runner{cat: cat, runs: runs, opt: opt, kick: make(chan struct{}, 1), refresh: make(chan struct{}, 1),
		quiet: time.Minute, short: 5 * time.Second, poll: 30 * time.Second, busyRetry: time.Minute, readyWait: readyWait,
		retryDelay: 10 * time.Minute}
}

// Prime defines what switching on means: start at the last book already here.
// On a restart keep the existing cursor. Switching off drops the cursor and any pending on-add refresh.
func Prime(ctx context.Context, cat *catalog.Catalog, on bool) error {
	state, err := cat.AutoMatchState(ctx)
	if err != nil || (state.AfterID != nil) == on {
		return err
	}
	var id int64
	if on {
		id, err = cat.LastBookID(ctx)
		if err != nil {
			return err
		}
	}
	return cat.UpdateAutoMatch(ctx, func(s *catalog.AutoMatchState) {
		if !on {
			s.AfterID = nil
			s.Identified = nil
			s.Failed = nil
		} else if s.AfterID == nil {
			s.AfterID = &id
		}
	})
}

func (r *Runner) SwitchedOn(ctx context.Context) error { return Prime(ctx, r.cat, true) }
func (r *Runner) SwitchedOff(ctx context.Context) error {
	if err := Prime(ctx, r.cat, false); err != nil {
		return err
	}
	r.generation.Add(1)
	return nil
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Kick reports a book change. It ends the hold an admin's Stop put on
// automatic runs, as QueueRefresh does.
func (r *Runner) Kick() {
	r.stopped.Store(false)
	signal(r.kick)
}

// QueueRefresh wakes the short settle for a pending refresh.
func (r *Runner) QueueRefresh() {
	r.stopped.Store(false)
	signal(r.refresh)
}

type Status struct {
	On      bool   `json:"on"`
	State   string `json:"state"`
	Pending int    `json:"pending"`
	// RetryAt is when automatic runs start again after a failed run held them
	// back, and RetryReason that run's error code (matchrun.ErrCode*); both
	// absent otherwise.
	RetryAt     time.Time `json:"retry_at,omitzero"`
	RetryReason string    `json:"retry_reason,omitempty"`
}

func (r *Runner) Status(ctx context.Context) (Status, error) {
	st := Status{On: r.opt.On(), State: "idle"}
	if n := r.working.Load(); n > 0 {
		st.State, st.Pending = "working", int(n)
		return st, nil
	}
	s, err := r.cat.AutoMatchState(ctx)
	if err != nil {
		return st, err
	}
	if st.On && s.AfterID != nil {
		st.Pending, err = r.cat.CountNewBooksAfter(ctx, *s.AfterID)
		st.Pending += len(s.Identified)
	}
	st.Pending += len(s.Refresh)
	if time.Until(s.RetryAfter) > 0 {
		st.RetryAt, st.RetryReason = s.RetryAfter, s.RetryReason
	} else if until := time.Unix(0, r.erredUntil.Load()); time.Until(until) > 0 {
		st.RetryAt, st.RetryReason = until.UTC(), matchrun.ErrCodeInternal
	}
	// Books backing off after an outage wait up to an hour, and those an
	// admin's Stop left wait for the next book change: idle, so the console
	// keeps offering a manual run rather than "matching" them.
	if st.Pending > 0 && st.RetryAt.IsZero() && !r.stopped.Load() {
		st.State = "waiting"
	}
	return st, err
}

func (r *Runner) MetadataChanged(on bool) {
	if !on {
		r.metadataGeneration.Add(1)
	}
	r.Kick()
	if on {
		r.QueueRefresh()
	}
}

func (r *Runner) Run(ctx context.Context) {
	// The first pass in mirror mode waits for the local copy, at most
	// readyWait, then runs anyway. Book changes during that wait are included
	// in the startup kick.
	isReady, live := pool.WaitReady(ctx, r.opt.Loaded(), r.readyWait)
	if !live {
		return
	}
	if !isReady {
		r.opt.Log.Info("automatic matching: the local copy of the metadata is not ready; running anyway", "waited", r.readyWait)
	}
	r.Kick()
	if s, err := r.cat.AutoMatchState(ctx); err == nil {
		if len(s.Refresh) > 0 || len(s.Identified) > 0 {
			r.QueueRefresh()
		}
		r.wakeFor(s.Failed)
	}

	var retry time.Duration
	var short bool
	for ctx.Err() == nil {
		delay := r.quiet
		if retry > 0 {
			timer := time.NewTimer(retry)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			delay = 0
		} else {
			select {
			case <-ctx.Done():
				return
			case <-r.kick:
				// A book change only matters while on-add matching is on. Switching
				// on primes the cursor at the last book, so a dropped kick loses none.
				// One from before an admin's Stop starts nothing.
				if !r.opt.On() || r.stopped.Load() {
					continue
				}
				short = false
			case <-r.refresh:
				if r.stopped.Load() {
					continue
				}
				short = true
				delay = r.short
			}
		}
		short = r.settle(ctx, delay, short)
		retry = 0
		if !r.opt.Metadata() || ctx.Err() != nil {
			continue
		}
		wait, err := r.batch(ctx, short)
		switch {
		case errors.Is(err, matchrun.ErrBusy):
			retry = r.busyRetry
		case err != nil && ctx.Err() == nil:
			r.opt.Log.Warn("automatic match batch failed", "err", err)
			retry = time.Hour
			r.erredUntil.Store(time.Now().Add(retry).UnixNano())
		default:
			retry = wait
		}
		// A short settle can consume ordinary kicks. New books still get their
		// own full quiet interval after the recording refresh.
		if short && r.opt.On() && retry == 0 {
			signal(r.kick)
		}
	}
}

// settle keeps listening to book changes even while the scanner is busy.
// After ten minutes of kicks only the scan gate can hold the batch back.
func (r *Runner) settle(ctx context.Context, delay time.Duration, short bool) bool {
	now := time.Now()
	latest := now.Add(10 * time.Minute)
	giveUp := now.Add(6 * time.Hour)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	// extend restarts the quiet interval for a kick (a full one, unless a refresh
	// already asked for the short one) or a refresh (the short one), until latest.
	extend := func(refresh bool) bool {
		if refresh {
			short = true
		} else if short {
			return false
		}
		if !time.Now().Before(latest) {
			return false
		}
		wait := r.quiet
		if short {
			wait = r.short
		}
		timer.Reset(min(wait, time.Until(latest)))
		return true
	}
	for {
		select {
		case <-ctx.Done():
			return short
		case <-timer.C:
			if r.opt.ScansBusy() && time.Now().Before(giveUp) {
				timer.Reset(r.poll)
				continue
			}
			// A scan's last book can wake us at the same instant as the idle poll.
			// Consume that kick before deciding the quiet interval is over.
			if time.Now().Before(latest) {
				select {
				case <-r.refresh:
					if extend(true) {
						continue
					}
				case <-r.kick:
					if extend(false) {
						continue
					}
				default:
				}
			}
			return short
		case <-r.kick:
			extend(false)
		case <-r.refresh:
			extend(true)
		}
	}
}

func (r *Runner) batch(ctx context.Context, refreshOnly bool) (time.Duration, error) {
	generation := r.generation.Load()
	metadataGeneration := r.metadataGeneration.Load()
	s, err := r.cat.AutoMatchState(ctx)
	if err != nil {
		return 0, err
	}
	if wait := time.Until(s.RetryAfter); wait > 0 {
		return wait, nil
	}
	mode := catalog.MatchModeMatch
	var books []catalog.Book
	var last int64
	var identified, gone []int64
	var retried bool
	fold := len(s.Refresh) > 0
	switch {
	case fold:
		mode = catalog.MatchModeRefresh
		books, err = r.cat.MatchedBooksAt(ctx, s.Refresh)
	case !r.opt.On() || s.AfterID == nil:
		return 0, nil
	case len(s.Identified) > 0:
		// Checkpointed with the cursor: none is a new book, so their failures
		// use tries as retried books' do.
		mode, last, retried = catalog.MatchModeRefresh, *s.AfterID, true
		books, err = r.cat.IdentifiedArrivals(ctx, s.Identified)
	case refreshOnly:
		return 0, nil
	default:
		// Books whose lookup failed before go first, with the new ones.
		books, gone, err = r.dueFailed(ctx, s.Failed)
		if err != nil {
			break
		}
		var added []catalog.Book
		added, last, err = r.cat.NewBooksAfter(ctx, *s.AfterID)
		books = append(books, added...)
		// One run has one mode. On a mixed scan, checkpoint the identified
		// books with the cursor so their refresh survives a busy slot or restart.
		unmatched := books[:0]
		for i := range books {
			if books[i].ArrivalIdentifiers() == (catalog.ArrivalIdentifiers{}) {
				unmatched = append(unmatched, books[i])
			} else {
				identified = append(identified, books[i].ID)
			}
		}
		if len(unmatched) > 0 {
			books = unmatched
		} else {
			mode, identified = catalog.MatchModeRefresh, nil
		}
		// Retried books alone (the due ones sit at or before the cursor, the new
		// ones after it, both in id order): all failing reads as an outage.
		retried = len(books) > 0 && books[len(books)-1].ID <= *s.AfterID
	}
	if err != nil {
		return 0, err
	}
	enabled := func() bool {
		return r.opt.Metadata() && r.metadataGeneration.Load() == metadataGeneration && (fold || (r.opt.On() && r.generation.Load() == generation))
	}
	sameWindow := func(state *catalog.AutoMatchState) bool {
		return !fold && generation == r.generation.Load() && state.AfterID != nil && *state.AfterID == *s.AfterID
	}
	// checkpoint passes the books the run took, keeps those whose lookup failed
	// for a later run and wakes what follows (dropped while an admin's Stop holds).
	checkpoint := func(failed []int64) error {
		now := time.Now()
		done := make([]int64, 0, len(books)+len(gone))
		done = append(done, gone...)
		for i := range books {
			done = append(done, books[i].ID)
		}
		var later []catalog.AutoMatchFailed
		err := r.cat.UpdateAutoMatch(ctx, func(state *catalog.AutoMatchState) {
			state.RetryAfter, state.RetryReason = time.Time{}, ""
			if fold {
				removeRefresh(state, s.Refresh)
			} else if sameWindow(state) {
				state.AfterID = &last
				state.Identified = identified
				state.Failed = r.retryFailed(state.Failed, done, failed, now)
			}
			later = state.Failed
		})
		if err != nil {
			return err
		}
		r.wakeFor(later)
		switch {
		case len(identified) > 0:
			signal(r.refresh)
		case fold || len(s.Identified) > 0:
			signal(r.kick)
		}
		return nil
	}
	if !enabled() {
		return 0, nil
	}
	if len(books) == 0 {
		if fold || len(s.Identified) > 0 || last > *s.AfterID || len(gone) > 0 {
			return 0, checkpoint(nil)
		}
		return 0, nil
	}
	done := make(chan matchrun.AutoResult, 1)
	run, err := r.runs.StartAuto(ctx, matchrun.AutoOptions{Mode: mode, Region: r.opt.Region(), Books: books, Scope: matchrun.ScopeOverwrite, Enabled: enabled,
		Done: func(result matchrun.AutoResult) { done <- result }})
	if err != nil {
		return 0, err
	}
	r.working.Store(int64(len(books)))
	defer r.working.Store(0)
	// The worker owns an in-flight write until it finishes, including on shutdown.
	result := <-done
	if ctx.Err() != nil || result.Disabled {
		return 0, nil
	}
	outage := result.Error == matchrun.ErrCodeUnavailable || result.Status == catalog.MatchFailed || result.Status == catalog.MatchInterrupted
	complete := result.Done == result.Total && (result.Status == catalog.MatchApplied || result.Status == catalog.MatchReady)
	// The books whose lookup failed are kept for a later run. After an outage
	// the cursor stays, and a batch with new books uses no try. A batch with no
	// new book (retried books, or the identified half of a mixed batch) uses a
	// try of each that failed, so a book that always fails is left to Health
	// after retryLimit. A lone one failing reads as an outage too, yet holds no
	// new book back; more (or a run that failed outright) back off the hour.
	var failed []int64
	if !fold && !result.Stopped && (outage && retried || !outage && complete) {
		if failed, err = r.cat.MatchRunFailedBooks(ctx, run.ID); err != nil {
			return 0, err
		}
	}
	if outage && retried {
		var delay time.Duration
		if len(failed) != 1 {
			delay = time.Hour
		}
		now := time.Now()
		var later []catalog.AutoMatchFailed
		err := r.cat.UpdateAutoMatch(ctx, func(state *catalog.AutoMatchState) {
			if sameWindow(state) {
				state.Failed = r.retryFailed(state.Failed, failed, failed, now)
				state.Identified = slices.DeleteFunc(state.Identified, func(id int64) bool { return slices.Contains(failed, id) })
			}
			if delay > 0 {
				state.RetryAfter, state.RetryReason = now.Add(delay).UTC(), retryReason(result)
			}
			later = state.Failed
		})
		if err == nil {
			r.wakeFor(later)
		}
		return delay, err
	}
	if outage {
		const delay = time.Hour
		return delay, r.cat.UpdateAutoMatch(ctx, func(state *catalog.AutoMatchState) {
			state.RetryAfter, state.RetryReason = time.Now().Add(delay).UTC(), retryReason(result)
		})
	}
	if result.Stopped {
		// The books are left for the admin, and nothing starts until the
		// next book change: no refresh of the identified half either.
		r.stopped.Store(true)
		return 0, checkpoint(nil)
	}
	if complete {
		return 0, checkpoint(failed)
	}
	return 0, nil
}

// retryReason is the error code a backoff after result reports.
func retryReason(result matchrun.AutoResult) string {
	if result.Error == "" {
		return matchrun.ErrCodeInternal
	}
	return result.Error
}

// dueFailed reads the books whose failed lookup is due again, and gone, the
// due ones no longer waiting for a match (matched, ignored or removed since).
func (r *Runner) dueFailed(ctx context.Context, list []catalog.AutoMatchFailed) ([]catalog.Book, []int64, error) {
	var due []int64
	now := time.Now()
	for _, f := range list {
		if !f.At.After(now) {
			due = append(due, f.ID)
		}
	}
	if len(due) == 0 {
		return nil, nil, nil
	}
	books, err := r.cat.FailedArrivals(ctx, due)
	if err != nil {
		return nil, nil, err
	}
	found := make(map[int64]bool, len(books))
	for i := range books {
		found[books[i].ID] = true
	}
	return books, slices.DeleteFunc(due, func(id int64) bool { return found[id] }), nil
}

// retryFailed drops the books done from the failed list and adds those whose
// lookup failed, each due later the more often it has failed, until its last
// retry (retryLimit) has failed too.
func (r *Runner) retryFailed(list []catalog.AutoMatchFailed, done, failed []int64, now time.Time) []catalog.AutoMatchFailed {
	tries := make(map[int64]int, len(list))
	for _, f := range list {
		tries[f.ID] = f.Tries
	}
	taken := make(map[int64]bool, len(done))
	for _, id := range done {
		taken[id] = true
	}
	list = slices.DeleteFunc(list, func(f catalog.AutoMatchFailed) bool { return taken[f.ID] })
	for _, id := range failed {
		n := tries[id] + 1
		if n > retryLimit {
			r.opt.Log.Info("automatic matching: lookup failed again, left for a manual match", "book", id, "tries", n)
			continue
		}
		list = append(list, catalog.AutoMatchFailed{ID: id, Tries: n, At: now.Add(time.Duration(n) * r.retryDelay).UTC()})
	}
	return list
}

// wakeFor kicks a full run when the first failed lookup is due again.
func (r *Runner) wakeFor(list []catalog.AutoMatchFailed) {
	r.wakeMu.Lock()
	defer r.wakeMu.Unlock()
	if r.wake != nil {
		r.wake.Stop()
	}
	if len(list) == 0 {
		return
	}
	next := slices.MinFunc(list, func(a, b catalog.AutoMatchFailed) int { return a.At.Compare(b.At) })
	r.wake = time.AfterFunc(time.Until(next.At), func() { signal(r.kick) })
}

func removeRefresh(state *catalog.AutoMatchState, done []catalog.AutoMatchRefresh) {
	removed := make(map[catalog.AutoMatchRefresh]bool, len(done))
	for _, q := range done {
		removed[q] = true
	}
	state.Refresh = slices.DeleteFunc(state.Refresh, func(q catalog.AutoMatchRefresh) bool { return removed[q] })
}
