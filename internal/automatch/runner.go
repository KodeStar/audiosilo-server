// Package automatch schedules community match runs after indexing settles.
package automatch

import (
	"context"
	"errors"
	"log/slog"
	"slices"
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
	stopped                       atomic.Bool
	quiet, short, poll, busyRetry time.Duration
	readyWait                     time.Duration
}

func New(cat *catalog.Catalog, runs *matchrun.Runner, opt Options) *Runner {
	if opt.Log == nil {
		opt.Log = slog.Default()
	}
	return &Runner{cat: cat, runs: runs, opt: opt, kick: make(chan struct{}, 1), refresh: make(chan struct{}, 1),
		quiet: time.Minute, short: 5 * time.Second, poll: 30 * time.Second, busyRetry: time.Minute, readyWait: readyWait}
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
	// Books backing off after an outage wait up to an hour, and those an
	// admin's Stop left wait for the next book change: idle, so the console
	// keeps offering a manual run rather than "matching" them.
	if st.Pending > 0 && time.Until(s.RetryAfter) <= 0 && !r.stopped.Load() {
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
	if s, err := r.cat.AutoMatchState(ctx); err == nil && (len(s.Refresh) > 0 || len(s.Identified) > 0) {
		r.QueueRefresh()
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
		default:
			retry = wait
		}
		// A short settle can consume ordinary kicks. New books still get their
		// own full quiet interval after the recording refresh.
		if short && r.opt.On() && retry == 0 && !r.stopped.Load() {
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
	var identified []int64
	fold := len(s.Refresh) > 0
	switch {
	case fold:
		mode = catalog.MatchModeRefresh
		books, err = r.cat.MatchedBooksAt(ctx, s.Refresh)
	case !r.opt.On() || s.AfterID == nil:
		return 0, nil
	case len(s.Identified) > 0:
		mode, last = catalog.MatchModeRefresh, *s.AfterID
		books, err = r.cat.IdentifiedArrivals(ctx, s.Identified)
	case refreshOnly:
		return 0, nil
	default:
		books, last, err = r.cat.NewBooksAfter(ctx, *s.AfterID)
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
	}
	if err != nil {
		return 0, err
	}
	enabled := func() bool {
		return r.opt.Metadata() && r.metadataGeneration.Load() == metadataGeneration && (fold || (r.opt.On() && r.generation.Load() == generation))
	}
	// checkpoint passes the books the run took and, unless an admin stopped
	// it, wakes what follows.
	checkpoint := func() error {
		err := r.cat.UpdateAutoMatch(ctx, func(state *catalog.AutoMatchState) {
			state.RetryAfter = time.Time{}
			if fold {
				removeRefresh(state, s.Refresh)
			} else if generation == r.generation.Load() && state.AfterID != nil && *state.AfterID == *s.AfterID {
				state.AfterID = &last
				state.Identified = identified
			}
		})
		if err != nil {
			return err
		}
		switch {
		case r.stopped.Load():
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
		if fold || len(s.Identified) > 0 || last > *s.AfterID {
			return 0, checkpoint()
		}
		return 0, nil
	}
	done := make(chan matchrun.AutoResult, 1)
	_, err = r.runs.StartAuto(ctx, matchrun.AutoOptions{Mode: mode, Region: r.opt.Region(), Books: books, Scope: matchrun.ScopeOverwrite, Enabled: enabled,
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
	if result.Error == matchrun.ErrCodeUnavailable || result.Status == catalog.MatchFailed || result.Status == catalog.MatchInterrupted {
		const delay = time.Hour
		return delay, r.cat.UpdateAutoMatch(ctx, func(state *catalog.AutoMatchState) { state.RetryAfter = time.Now().Add(delay).UTC() })
	}
	if result.Stopped {
		// The books are left for the admin, and nothing starts until the
		// next book change: no refresh of the identified half either.
		r.stopped.Store(true)
		return 0, checkpoint()
	}
	if result.Done == result.Total && (result.Status == catalog.MatchApplied || result.Status == catalog.MatchReady) {
		return 0, checkpoint()
	}
	return 0, nil
}

func removeRefresh(state *catalog.AutoMatchState, done []catalog.AutoMatchRefresh) {
	removed := make(map[catalog.AutoMatchRefresh]bool, len(done))
	for _, q := range done {
		removed[q] = true
	}
	state.Refresh = slices.DeleteFunc(state.Refresh, func(q catalog.AutoMatchRefresh) bool { return removed[q] })
}
