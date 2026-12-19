// Package upcoming is upcoming releases (Track U1): a background job that reads
// the community metadata for the series the server holds and works out, per
// local series, the volumes it doesn't hold (preorders, recent releases,
// missing volumes), for GET /me/upcoming, and announces a new release to the
// admin (book_released). Everything it stores is derived (catalog/upcoming.go)
// and rebuilt by the next run.
//
// A run, once a day (and an hour after the start):
//  1. each owned book with an identifier (in a series or not: a copy filed under
//     none still holds its work) gets its community work id (the meta cache's
//     answer, else a lookup under the service's own budget), looked at again
//     monthly;
//  2. each local series (library, folded name) gets the community series it is,
//     from its books' works' series named like it (match.SeriesKey, as the
//     /meta rails place books; then give or take an article or a trailing
//     "Series"), refreshed monthly or when the series gains books or one of
//     them a new work;
//  3. metaserve's watch feed, 50 series a request, says which series have news;
//  4. series/{id} is read for a new series, one with news, or one older than a
//     week; a 404 marks it gone (dropped after a week);
//  5. each local series is classified (Classify) and its items replaced.
//
// A failure keeps what earlier runs stored (a series is replaced only by a
// read that worked), and a failed run is tried again in an hour, three times.
// Metadata off makes no call at all: a run in flight stops within a second
// (pool.WhileOn), as if cancelled. With metadata on and the job switched off, a
// run is step 1 alone (Options.Resolve): every book's work id rides on the player's
// lists (catalog.workIDExpr, other recordings together, server#241).
package upcoming

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/meta"
	"github.com/kodestar/audiosilo-server/internal/pool"
	"github.com/kodestar/audiosilo-server/pkg/match"
	"golang.org/x/text/unicode/norm"
)

// Metadata is what the job asks the community metadata service
// (*meta.Service).
type Metadata interface {
	CachedWorkID(ctx context.Context, asin, isbn string) (string, bool)
	WorkIDs(ctx context.Context, books []meta.BookIDs) []meta.WorkID
	WorkSeries(ctx context.Context, id string) ([]meta.SeriesRef, error)
	Series(ctx context.Context, id string) (*meta.SeriesRecord, error)
	WatchFeed(ctx context.Context, series []string, window int) ([]meta.FeedItem, error)
}

// Release is one new release book_released tells the admin about.
type Release struct {
	WorkID   string
	Title    string
	Series   string
	Position string
}

// Label is how the bell and the calendar name a release: "Title (Series
// #position)", the series part as far as it is known, the work id for a work
// without a title.
func (r Release) Label() string {
	t := cmp.Or(r.Title, r.WorkID)
	switch {
	case r.Series != "" && r.Position != "":
		return t + " (" + r.Series + " #" + r.Position + ")"
	case r.Series != "":
		return t + " (" + r.Series + ")"
	}
	return t
}

// Options configure a Runner.
type Options struct {
	// On reports whether the job may run now: metadata on AND upcoming.enabled.
	On func() bool
	// Resolve reports whether step 1 alone (each owned book's work id) may run
	// while On is false: metadata on. nil is never.
	Resolve func() bool
	// Window is the recent-release window in days.
	Window func() int
	// Announce tells the admin about new releases (one call per run, never
	// with none). nil announces nothing.
	Announce func(ctx context.Context, releases []Release)
	// Loaded supplies the signal that the local mirror can answer lookups. Run's first run waits for it, at
	// most readyWait, so a start sends no lookups to the service while the
	// copy loads (server#454). nil is always ready.
	Loaded func() <-chan struct{}
	Now    func() time.Time
	Log    *slog.Logger
}

// Schedule.
const (
	firstDelay = time.Hour        // after the start
	interval   = 24 * time.Hour   // between successful runs
	jitter     = time.Hour        // +- on interval
	retryDelay = time.Hour        // after a failed run
	maxRetries = 3                // failed runs retried before waiting for the next day
	offPoll    = time.Minute      // while off, how often the switch is looked at
	readyWait  = 10 * time.Minute // the first run's longest wait for Options.Loaded

	settleKicks = 30 * time.Second
	maxSettle   = 10 * time.Minute

	// resolveAge: a local series' community series are looked up again after
	// it, or when the series gains books or a book of it a new work;
	// recheckAge: a book's work (or its lack of one) is looked up again after it
	// (a merge upstream moves a book to another work), at most maxRechecks a
	// full run (the rest wait for the next).
	resolveAge  = 30 * 24 * time.Hour
	recheckAge  = 30 * 24 * time.Hour
	maxRechecks = 500
	// seriesAge: a series without news is read again after it; goneGrace: a
	// series answering 404 is dropped after it; goneRetry: how often a gone one
	// is asked again meanwhile.
	seriesAge = 7 * 24 * time.Hour
	goneGrace = 7 * 24 * time.Hour
	goneRetry = 24 * time.Hour

	// workBatch is how many uncached identifiers one WorkIDs call takes (each
	// call runs under the service's compose budget).
	workBatch = 100
	// worksPerSeries is how many of a local series' works are asked for its
	// series before giving up; fetches how many series reads run at once.
	worksPerSeries = 3
	fetches        = 2
	// staleAfter: GET /me/upcoming says "stale" with no successful run in it.
	staleAfter = 48 * time.Hour
	// announcedKeep is how long a work's announcement is remembered: longer
	// than any release window (365 days), so it is never announced twice.
	announcedKeep = 400 * 24 * time.Hour
)

// errSwitchedOff ends a run the job (or metadata) was switched off during. It
// is a cancellation: no status is recorded and no retry is due.
var errSwitchedOff = fmt.Errorf("upcoming releases switched off: %w", context.Canceled)

// Runner is the upcoming releases job.
type Runner struct {
	cat  *catalog.Catalog
	meta Metadata
	opt  Options
	log  *slog.Logger

	kick   chan struct{}
	wake   chan struct{}
	runNow chan struct{}
	// mu makes one run at a time (the schedule's, a kick's, a test's).
	mu sync.Mutex
	// reqMu guards fullRunning, set while a full run of the whole job is in
	// flight: a RequestRun then joins it instead of queuing another after it.
	reqMu       sync.Mutex
	fullRunning bool
	// settle is how long kicks must be quiet before a kick's run; offCheck
	// how often a run looks at the switch (pool.WhileOn).
	settle   time.Duration
	offCheck time.Duration
	// readyWait bounds the first run's wait for
	// Options.Loaded (waitReady); readied is set once it is over (Run's
	// goroutine alone reads and sets it).
	readyWait time.Duration
	readied   bool
	// pending is the books whose work a step-1-alone run (resolveOnly) found
	// new or changed, kept for the next full run's series step (resolveSeries),
	// which would otherwise not look at their series again until the monthly
	// refresh. Guarded by mu. Stored too (catalog.UpcomingPending), read in at
	// the first run (pendingLoaded) and written when it changes, so a restart
	// keeps it (server#447); a full run takes it only once it was read in
	// (server#522).
	pending       map[catalog.Ref]bool
	pendingLoaded bool
	// readPending, when set (tests), reads the stored pending books in place of
	// catalog.UpcomingPending.
	readPending func(context.Context) ([]catalog.Ref, error)
	// stepped, when set (tests), is called each time the schedule is about to
	// wait again: once at the start, then after each wake, kick or timer is
	// handled (its run, if any, over).
	stepped func()
}

// New returns a Runner; Run starts its schedule.
func New(cat *catalog.Catalog, md Metadata, opt Options) *Runner {
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Log == nil {
		opt.Log = slog.Default()
	}
	if opt.Window == nil {
		opt.Window = func() int { return 90 }
	}
	if opt.On == nil {
		opt.On = func() bool { return true }
	}
	return &Runner{cat: cat, meta: md, opt: opt, log: opt.Log,
		kick: make(chan struct{}, 1), wake: make(chan struct{}, 1), runNow: make(chan struct{}, 1),
		settle: settleKicks, offCheck: time.Second,
		readyWait: readyWait, pending: map[catalog.Ref]bool{}}
}

// Kick asks for a light run once the kicks settle: a scan or an edit may have
// added books (new works to resolve, new series to read). Never blocks.
func (r *Runner) Kick() {
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

// Wake makes the schedule look again at once (the job was switched on).
func (r *Runner) Wake() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// RequestRun queues a full check even after a recent success. Repeated
// requests share one pending check, run by the scheduler with its own context;
// one made while a full check runs, or still pending when one starts, is that
// check (its record is the run the console watches for).
func (r *Runner) RequestRun() {
	r.reqMu.Lock()
	defer r.reqMu.Unlock()
	if r.fullRunning {
		return
	}
	select {
	case r.runNow <- struct{}{}:
	default:
	}
}

// fullStarted marks a full run of the whole job in flight and takes any
// pending request into it; the func it returns ends the mark.
func (r *Runner) fullStarted() (ended func()) {
	r.reqMu.Lock()
	defer r.reqMu.Unlock()
	r.fullRunning = true
	select {
	case <-r.runNow:
	default:
	}
	return func() {
		r.reqMu.Lock()
		r.fullRunning = false
		r.reqMu.Unlock()
	}
}

// Run keeps the schedule until ctx ends: the first run an hour after the start
// (sooner when an earlier success is due again), then daily with jitter, a
// failed run again in an hour (three times), and a light run after kicks. The
// first run of either kind waits for the metadata to answer locally
// (waitReady).
func (r *Runner) Run(ctx context.Context) {
	next := r.firstRun(ctx)
	r.saveNext(ctx, next)
	for {
		if r.stepped != nil {
			r.stepped()
		}
		wait := time.Until(next)
		if !r.active() {
			wait = min(wait, offPoll)
		}
		t := time.NewTimer(max(wait, 0))
		trigger := scheduledRun
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-r.wake:
			t.Stop()
			if r.opt.On() {
				next = r.woken(ctx, next)
				r.saveNext(ctx, next)
			}
			continue
		case <-r.kick:
			t.Stop()
			trigger = bookChange
			if r.waitForKicks(ctx) {
				trigger = manualWithBookChange
			}
			if ctx.Err() != nil {
				return
			}
		case <-r.runNow:
			t.Stop()
			trigger = manualRun
		case <-t.C:
			if r.opt.Now().Before(next) {
				continue
			}
		}
		if !r.active() {
			if !r.opt.Now().Before(next) {
				next = r.opt.Now().Add(offPoll) // looked at again until it is on
			}
			continue
		}
		if !r.waitReady(ctx) {
			return
		}
		whole, err := r.runOnce(ctx, trigger)
		// A full run interrupted by the switch going off stays due.
		if trigger.full(whole) && !errors.Is(err, errSwitchedOff) {
			next = r.after(ctx, whole, err)
			r.saveNext(ctx, next)
		}
	}
}

// waitReady waits, before Run's first run, until the local mirror loads, at
// most readyWait; false when ctx ended first. Only the first run waits: once
// loaded, a copy answers until the server stops. Run's goroutine alone calls it.
func (r *Runner) waitReady(ctx context.Context) bool {
	if r.readied || r.opt.Loaded == nil {
		return true
	}
	isReady, live := pool.WaitReady(ctx, r.opt.Loaded(), r.readyWait)
	if !live {
		return false
	}
	if !isReady {
		r.log.Info("upcoming releases: the local copy of the metadata is not ready; running anyway", "waited", r.readyWait)
	}
	r.readied = true
	return true
}

// active reports whether a run may do anything now: the whole job (On), or
// step 1 alone (Resolve).
func (r *Runner) active() bool { return r.opt.On() || r.resolveOn() }

// resolveOn reports whether step 1 alone may run (Options.Resolve).
func (r *Runner) resolveOn() bool { return r.opt.Resolve != nil && r.opt.Resolve() }

// due reports whether no run has succeeded within the interval.
func (r *Runner) due(st catalog.UpcomingRun) bool {
	last, ok := parseStamp(st.LastSuccessAt)
	return !ok || r.opt.Now().Sub(last) >= interval
}

// woken is when the next run is once the job is switched on, the schedule
// standing at next: now when a full run is due, else no later than when one
// comes due. A step-1-alone run while the job was off (Resolve) moved the
// schedule a day on from its own time, which can be most of a day past that.
func (r *Runner) woken(ctx context.Context, next time.Time) time.Time {
	st, _ := r.cat.UpcomingRunState(ctx)
	if r.due(st) {
		return r.opt.Now()
	}
	if last, ok := parseStamp(st.LastSuccessAt); ok && last.Add(interval).Before(next) {
		return last.Add(interval)
	}
	return next
}

// firstRun is when the first run after the start is: an hour on, or the next
// daily run when a success is recent.
func (r *Runner) firstRun(ctx context.Context) time.Time {
	now := r.opt.Now()
	st, err := r.cat.UpcomingRunState(ctx)
	if err == nil {
		if last, ok := parseStamp(st.LastSuccessAt); ok {
			return maxTime(now.Add(firstDelay), last.Add(interval))
		}
	}
	return now.Add(firstDelay)
}

// after is when the run after a full one is. Only a failed run of the whole
// job (whole: as the run read the switch at its start, not as it reads now) is
// tried again soon: a step-1-alone run (Resolve) records no failures to stop
// the retries, so it waits a day like a success.
func (r *Runner) after(ctx context.Context, whole bool, err error) time.Time {
	now := r.opt.Now()
	if err != nil && !errors.Is(err, context.Canceled) && whole {
		if st, e := r.cat.UpcomingRunState(ctx); e == nil && st.Failures <= maxRetries {
			return now.Add(retryDelay)
		}
	}
	return now.Add(pool.Jittered(interval, jitter))
}

func (r *Runner) saveNext(ctx context.Context, next time.Time) {
	st, err := r.cat.UpcomingRunState(ctx)
	if err != nil {
		return
	}
	st.NextRunAt = stamp(next)
	if err := r.cat.SaveUpcomingRunState(ctx, st); err != nil && ctx.Err() == nil {
		r.log.Debug("upcoming: saving the schedule failed", "err", err)
	}
}

// waitForKicks waits for a quiet interval or maxSettle. A manual check takes
// over immediately and also covers the pending book changes.
func (r *Runner) waitForKicks(ctx context.Context) (manual bool) {
	quiet := time.NewTimer(r.settle)
	defer quiet.Stop()
	limit := time.NewTimer(maxSettle)
	defer limit.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-quiet.C:
			return false
		case <-limit.C:
			return false
		case <-r.runNow:
			return true
		case <-r.kick:
			quiet.Reset(r.settle)
		}
	}
}

// localSeries is one series of one library, with its books.
type localSeries struct {
	libraryID int64
	key       string
	name      string
	books     []catalog.UpcomingBook
}

type seriesKey struct {
	lib int64
	key string
}

// RunOnce runs the pipeline once. full is a scheduled run (the watch feed and
// the due series reads, then the run status); a light one (after kicks)
// resolves new books and series and reads only series never read, and leaves
// the status alone. The error is the run's failure (some reads failed; what
// worked is kept). A run the job is switched off before or during makes no
// further call and ends with errSwitchedOff (a cancellation: no status). With
// the job off but Resolve on, the run is step 1 alone (resolveOnly).
func (r *Runner) RunOnce(ctx context.Context, full bool) error {
	trigger := bookChange
	if full {
		trigger = scheduledRun
	}
	_, err := r.runOnce(ctx, trigger)
	return err
}

type runTrigger int

const (
	bookChange runTrigger = iota
	scheduledRun
	manualRun
	manualWithBookChange
)

// The schedule also performs full work-id resolution while Upcoming is off.
// A manual request runs only while enabled. If it interrupted a book change,
// that change still gets its ordinary light pass.
func (t runTrigger) full(on bool) bool {
	return t == scheduledRun || (on && t != bookChange)
}

// runOnce is RunOnce, also saying whether the run was of the whole job (On, read
// once at its start) rather than step 1 alone.
func (r *Runner) runOnce(ctx context.Context, trigger runTrigger) (whole bool, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.loadPending(ctx)
	whole = r.opt.On()
	on, step := r.opt.On, r.run
	if !whole {
		if trigger == manualRun || !r.resolveOn() {
			return false, errSwitchedOff
		}
		on, step = r.resolveOn, r.resolveOnly
	}
	full := trigger.full(whole)
	if full && whole {
		defer r.fullStarted()()
	}
	now := r.opt.Now()
	rctx, stop := pool.WhileOn(ctx, r.offCheck, on, errSwitchedOff)
	defer stop()
	err = step(rctx, full, now)
	if rctx.Err() != nil {
		return whole, context.Cause(rctx) // cancelled, or switched off
	}
	if full && whole {
		r.record(ctx, now, err)
	}
	if err != nil {
		r.log.Warn("upcoming releases: run failed", "err", err, "resolve_only", !whole)
	}
	return whole, err
}

// resolveOnly is a run's step 1 alone (resolveOwned), for the job switched off
// with metadata on: the books' work ids, which the player's lists carry,
// without the series, the watch feed, the items or an announcement. It records
// no run status, so switching the job on still finds a full run due. The books
// whose work it found new or changed are kept (pending) for the next full
// run's series step. r.mu is held.
func (r *Runner) resolveOnly(ctx context.Context, full bool, now time.Time) error {
	books, _, changed, _, err := r.resolveOwned(ctx, full, now)
	dirty := false
	if len(r.pending) > 0 && (books != nil || err == nil) {
		// A book no longer owned (removed, moved, its library gone) has no series
		// to look at: dropped, so the stored list can't grow with them for as long
		// as the job stays off.
		owned := make(map[catalog.Ref]bool, len(books))
		for _, b := range books {
			owned[b.Ref] = true
		}
		for ref := range r.pending {
			if !owned[ref] {
				delete(r.pending, ref)
				dirty = true
			}
		}
	}
	for ref, c := range changed {
		if c && !r.pending[ref] {
			r.pending[ref] = true
			dirty = true
		}
	}
	if dirty {
		r.savePending(ctx)
	}
	return err
}

// loadPending adds the stored pending books to r.pending, once (a read that
// failed is tried again at the next run, and until then nothing is stored over
// what it would have read). r.mu is held.
func (r *Runner) loadPending(ctx context.Context) {
	if r.pendingLoaded {
		return
	}
	read := r.cat.UpcomingPending
	if r.readPending != nil {
		read = r.readPending
	}
	refs, err := read(ctx)
	if err != nil {
		if ctx.Err() == nil {
			r.log.Warn("upcoming releases: reading the pending books failed", "err", err)
		}
		return
	}
	for _, ref := range refs {
		r.pending[ref] = true
	}
	r.pendingLoaded = true
}

// savePending stores r.pending (catalog.SaveUpcomingPending), once it was read
// in. A failed write is logged and r.pending stands, stored by its next change:
// a restart before that reads the list as it was last stored. r.mu is held.
func (r *Runner) savePending(ctx context.Context) {
	if !r.pendingLoaded {
		return
	}
	if err := r.cat.SaveUpcomingPending(context.WithoutCancel(ctx), slices.Collect(maps.Keys(r.pending))); err != nil {
		r.log.Warn("upcoming releases: saving the pending books failed", "err", err)
	}
}

// resolveOwned is step 1: the owned books, and the work each is (resolveWorks).
func (r *Runner) resolveOwned(ctx context.Context, full bool, now time.Time) (books []catalog.UpcomingBook, works map[catalog.Ref]string, changed map[catalog.Ref]bool, matched map[catalog.Ref]time.Time, err error) {
	if books, err = r.cat.UpcomingBooks(ctx); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("reading the books: %w", err)
	}
	works, changed, matched, err = r.resolveWorks(ctx, books, full, now)
	return books, works, changed, matched, err
}

// run is a run of the whole job (r.mu held).
func (r *Runner) run(ctx context.Context, full bool, now time.Time) error {
	books, works, changed, matched, err := r.resolveOwned(ctx, full, now)
	if err != nil {
		return err
	}
	// The pending books are taken only once the stored ones were read in
	// (server#522): until then a cleared set couldn't be stored, so the next
	// run would read the old one back and look at their series twice. They wait
	// for a run whose read works, this one handling only its own changes.
	consume := r.pendingLoaded
	if consume {
		maps.Copy(changed, r.pending)
	}
	locals := groupSeries(books)
	failed, err := r.resolveSeries(ctx, locals, works, changed, matched, now)
	if err != nil {
		return err
	}
	if consume && len(r.pending) > 0 {
		clear(r.pending) // their series are looked at (a failed read is the run's, as for changed)
		r.savePending(ctx)
	}
	// The resolved series and the community series, read (and their members
	// decoded) once for the rest of the run: fetchSeries keeps stored as it
	// writes it (server#279).
	rows, err := r.cat.UpcomingSeriesAll(ctx)
	if err != nil {
		return fmt.Errorf("reading the series: %w", err)
	}
	stored, err := r.cat.MetaSeriesAll(ctx)
	if err != nil {
		return fmt.Errorf("reading the community series: %w", err)
	}
	n, err := r.fetchSeries(ctx, rows, stored, full, now)
	if err != nil {
		return err
	}
	failed += n
	if err := r.classify(ctx, locals, works, rows, stored, now); err != nil {
		return err
	}
	if err := r.announce(ctx, now); err != nil {
		return err
	}
	if failed > 0 {
		return fmt.Errorf("%d community reads failed", failed)
	}
	return nil
}

// groupSeries groups the books in a series by local series, in library order.
func groupSeries(books []catalog.UpcomingBook) []*localSeries {
	var out []*localSeries
	by := map[seriesKey]*localSeries{}
	for _, b := range books {
		if b.SeriesKey == "" {
			continue // in no series: resolved, never a series of its own
		}
		k := seriesKey{b.LibraryID, b.SeriesKey}
		s := by[k]
		if s == nil {
			s = &localSeries{libraryID: b.LibraryID, key: b.SeriesKey, name: b.SeriesName}
			by[k] = s
			out = append(out, s)
		}
		s.books = append(s.books, b)
	}
	return out
}

// byLocal groups the resolved rows by local series.
func byLocal(rows []catalog.UpcomingSeries) map[seriesKey][]catalog.UpcomingSeries {
	out := map[seriesKey][]catalog.UpcomingSeries{}
	for _, row := range rows {
		k := seriesKey{row.LibraryID, row.SeriesKey}
		out[k] = append(out[k], row)
	}
	return out
}

// distinct is the non-empty keys of xs, each once, in order.
func distinct[T any](xs []T, key func(T) string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range xs {
		if k := key(x); k != "" && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out
}

// resolveWorks returns each book's community work id ("" for none or not yet
// known: its recorded match, else its identifiers'), the books whose
// identifiers' work this run found new or changed, and when the match of each
// book whose match stands in for another work than its identifiers' (or for
// none) was recorded: its series is due again while that is no earlier than
// the series' own resolution (resolveSeries). A book whose
// identifiers have no answer yet (a new book, or its identifiers changed) takes
// the cache's work id, else a lookup; a full run looks again at answers a month
// old (a work merged upstream, a match the catalogue gained), up to maxRechecks,
// by lookup alone: the cache keeps an identifier's last answer however old, so
// it would only say the same again, and a cached "no match" is never taken for
// an answer (WorkIDs asks when its own cache has none). Lookups go a batch at a
// time; one that fails is asked again next run, the book keeping its old answer
// meanwhile. A book whose identifiers went, or that left the index, is
// forgotten, so it holds no work any more.
func (r *Runner) resolveWorks(ctx context.Context, books []catalog.UpcomingBook, full bool, now time.Time) (works map[catalog.Ref]string, changed map[catalog.Ref]bool, matched map[catalog.Ref]time.Time, err error) {
	stored, err := r.cat.UpcomingOwnedAll(ctx)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("reading the resolved books: %w", err)
	}
	works, changed, matched = map[catalog.Ref]string{}, map[catalog.Ref]bool{}, map[catalog.Ref]time.Time{}
	type want struct {
		ref catalog.Ref
		key string
		ids meta.BookIDs
	}
	var asks []want
	seen := map[catalog.Ref]bool{}
	keyed := map[catalog.Ref]bool{}
	var saved []catalog.UpcomingOwned
	rechecks := 0
	for _, b := range books {
		if seen[b.Ref] {
			continue
		}
		seen[b.Ref] = true
		key := meta.IDKey(b.ASIN, b.ISBN)
		if key == "" {
			continue
		}
		keyed[b.Ref] = true
		if o, ok := stored[b.Ref]; ok && o.IDKey == key {
			works[b.Ref] = o.WorkID
			checked, _ := parseStamp(o.CheckedAt)
			if !full || now.Sub(checked) < recheckAge || rechecks >= maxRechecks {
				continue
			}
			rechecks++
		} else if id, ok := r.meta.CachedWorkID(ctx, b.ASIN, b.ISBN); ok && id != "" {
			works[b.Ref] = id
			changed[b.Ref] = id != stored[b.Ref].WorkID
			saved = append(saved, catalog.UpcomingOwned{Ref: b.Ref, IDKey: key, WorkID: id, CheckedAt: stamp(now)})
			continue
		}
		asks = append(asks, want{b.Ref, key, meta.BookIDs{ASIN: b.ASIN, ISBN: b.ISBN}})
	}
	var drop []catalog.Ref
	for ref := range stored {
		if !keyed[ref] {
			drop = append(drop, ref)
		}
	}
	for chunk := range slices.Chunk(asks, workBatch) {
		if ctx.Err() != nil {
			return nil, nil, nil, ctx.Err()
		}
		ids := make([]meta.BookIDs, len(chunk))
		for i, a := range chunk {
			ids[i] = a.ids
		}
		for i, w := range r.meta.WorkIDs(ctx, ids) {
			if w.Failed {
				continue
			}
			a := chunk[i]
			works[a.ref] = w.ID
			changed[a.ref] = w.ID != "" && w.ID != stored[a.ref].WorkID
			saved = append(saved, catalog.UpcomingOwned{Ref: a.ref, IDKey: a.key, WorkID: w.ID, CheckedAt: stamp(now)})
		}
	}
	if err := r.cat.SaveUpcomingOwned(ctx, saved, drop); err != nil {
		return nil, nil, nil, fmt.Errorf("saving the resolved books: %w", err)
	}
	// A recorded match is the book's work whatever its identifiers resolved to
	// (workIDExpr's rule), and the only one a book matched in the console with
	// no ASIN or ISBN has (server#375): its series is read by it and it holds
	// its slot. Its identifiers' answer is stored still, for when the match goes.
	// A match naming the work they answer changes nothing, so a match run over
	// a library of tagged books sets no series due.
	for _, b := range books {
		if b.MatchWorkID != "" && b.MatchWorkID != works[b.Ref] {
			works[b.Ref] = b.MatchWorkID
			matched[b.Ref], _ = parseStamp(b.MatchedAt)
		}
	}
	return works, changed, matched, nil
}

// resolveSeries finds the community series of each local series that is due
// (never resolved, a month old, holding more books than when it was, or with a
// book whose work changed: its identifiers' answer, changed, or a match
// standing in for it recorded since the series was resolved, matched), and
// forgets those the library no longer holds. It returns how many failed.
//
// The match's own time is what is compared (book_matches.set_at against
// upcoming_series.resolved_at), not a memory of the last run: a match made
// before the first run after a start, or while the job was off, is still found,
// and one the series was resolved by is not found twice. A match recorded at
// the very time of the resolution counts as since (the run may have read the
// books before it): resolved once more, never left out.
func (r *Runner) resolveSeries(ctx context.Context, locals []*localSeries, works map[catalog.Ref]string, changed map[catalog.Ref]bool, matched map[catalog.Ref]time.Time, now time.Time) (int, error) {
	rows, err := r.cat.UpcomingSeriesAll(ctx)
	if err != nil {
		return 0, fmt.Errorf("reading the series: %w", err)
	}
	have := byLocal(rows)
	memo := map[string]workSeries{} // a work's series, read once a run
	live := map[seriesKey]bool{}
	failed := 0
	for _, l := range locals {
		k := seriesKey{l.libraryID, l.key}
		live[k] = true
		if ctx.Err() != nil {
			return failed, ctx.Err()
		}
		if prior := have[k]; len(prior) > 0 {
			resolved, _ := parseStamp(prior[0].ResolvedAt)
			if now.Sub(resolved) < resolveAge && len(l.books) <= prior[0].Books &&
				!slices.ContainsFunc(l.books, func(b catalog.UpcomingBook) bool {
					at, stands := matched[b.Ref]
					return changed[b.Ref] || (stands && !at.Before(resolved))
				}) {
				continue
			}
		}
		var ids []string
		seenWork := map[string]bool{}
		for _, b := range l.books {
			if w := works[b.Ref]; w != "" && !seenWork[w] && len(seenWork) < worksPerSeries {
				seenWork[w] = true
				ids = append(ids, w)
			}
		}
		if len(ids) == 0 {
			// Nothing to ask by yet: a later run, once a book resolves. A series
			// an unlink set due (resolved_at emptied, catalog.setMatchedSeriesDue)
			// whose books now have no work, a match-only book's, is none.
			if prior := have[k]; len(prior) > 0 && prior[0].ResolvedAt == "" {
				if err := r.cat.SetUpcomingSeries(ctx, l.libraryID, l.key, l.name, len(l.books), nil, stamp(now)); err != nil {
					return failed, fmt.Errorf("saving a series: %w", err)
				}
			}
			continue
		}
		found, ok := r.seriesOf(ctx, l.name, ids, memo)
		if !ok {
			failed++
			continue
		}
		if err := r.cat.SetUpcomingSeries(ctx, l.libraryID, l.key, l.name, len(l.books), found, stamp(now)); err != nil {
			return failed, fmt.Errorf("saving a series: %w", err)
		}
	}
	var gone []catalog.UpcomingSeries
	for k, prior := range have {
		if !live[k] {
			gone = append(gone, prior[0])
		}
	}
	if err := r.cat.DropUpcomingSeries(ctx, gone); err != nil {
		return failed, fmt.Errorf("dropping series: %w", err)
	}
	return failed, nil
}

// workSeries is a work's series as meta.WorkSeries answered (refs or err).
type workSeries struct {
	refs []meta.SeriesRef
	err  error
}

// seriesOf is the community series a local series (by its spelling) is, read
// from the series of its works: those named like it, primaries first (a variant
// reading order only when no primary is); else those named like it give or take
// an article or a trailing "Series". ok is false when a work's read failed and
// none matched: what that work would have said is unknown, so the series keeps
// what it had until a later run. A work's series are read once a run (memo):
// a work several local series hold (a copy in each library) is asked once.
func (r *Runner) seriesOf(ctx context.Context, name string, workIDs []string, memo map[string]workSeries) (ids []string, ok bool) {
	var refs []meta.SeriesRef
	failed := false
	for _, w := range workIDs {
		got, seen := memo[w]
		if !seen {
			got.refs, got.err = r.meta.WorkSeries(ctx, w)
			memo[w] = got
		}
		switch {
		case got.err == nil:
			refs = append(refs, got.refs...)
		case errors.Is(got.err, meta.ErrNotFound):
		default:
			failed = true
			if ctx.Err() == nil {
				r.log.Debug("upcoming: reading a work's series failed", "work", w, "err", got.err)
			}
		}
	}
	for _, fold := range []func(string) string{
		func(n string) string { return cmp.Or(match.SeriesKey(n), n) },
		func(n string) string { return match.SeriesKey(match.NormalizeSeries(n)) },
	} {
		want := fold(name)
		var primaries, variants []string
		for _, ref := range refs {
			if want == "" || fold(ref.Name) != want {
				continue
			}
			if ref.OrderingOf == "" {
				primaries = appendNew(primaries, ref.ID)
			} else {
				variants = appendNew(variants, ref.ID)
			}
		}
		if len(primaries) > 0 {
			return primaries, true
		}
		if len(variants) > 0 {
			return variants, true
		}
	}
	return nil, !failed
}

func appendNew(s []string, v string) []string {
	if slices.Contains(s, v) {
		return s
	}
	return append(s, v)
}

// fetchSeries reads the community series that are due, by the watch feed's
// news (a full run) or because they were never read (any run), and drops the
// series no local series names any more and those gone past their grace. rows
// are the resolved series and stored the community series as read before;
// stored is kept as written (a read saved, a series dropped), so the run reads
// neither again. It returns how many reads failed.
func (r *Runner) fetchSeries(ctx context.Context, rows []catalog.UpcomingSeries, stored map[string]catalog.MetaSeriesRecord, full bool, now time.Time) (int, error) {
	ids := distinct(rows, func(row catalog.UpcomingSeries) string { return row.SeriesID })
	slices.Sort(ids)
	var news map[string]bool
	if full {
		news = r.news(ctx, ids, stored)
	}
	var due []string
	for _, id := range ids {
		rec, ok := stored[id]
		fetched, _ := parseStamp(rec.FetchedAt)
		switch {
		case !ok:
			due = append(due, id)
		case !full:
		case rec.Gone:
			if now.Sub(fetched) >= goneRetry {
				due = append(due, id)
			}
		case news[id] || now.Sub(fetched) >= seriesAge:
			due = append(due, id)
		}
	}
	var mu sync.Mutex
	failed := 0
	var saveErr error
	pool.Each(ctx, fetches, due, func() bool { return ctx.Err() == nil }, func(id *string) {
		rec, err := r.meta.Series(ctx, *id)
		var werr error
		var updated catalog.MetaSeriesRecord // what the row is once written
		switch {
		case err == nil:
			updated = toRecord(*id, rec, now)
			werr = r.cat.SaveMetaSeries(ctx, updated)
		case errors.Is(err, meta.ErrNotFound):
			// The row as MarkMetaSeriesGone leaves it: its members kept.
			mu.Lock()
			updated = stored[*id]
			mu.Unlock()
			updated.ID, updated.FetchedAt, updated.Gone = *id, stamp(now), true
			updated.GoneAt, werr = r.cat.MarkMetaSeriesGone(ctx, *id, updated.FetchedAt)
		default:
			if ctx.Err() == nil {
				r.log.Debug("upcoming: reading a series failed", "series", *id, "err", err)
			}
			mu.Lock()
			failed++
			mu.Unlock()
			return
		}
		mu.Lock()
		if werr != nil {
			saveErr = cmp.Or(saveErr, werr)
		} else {
			stored[*id] = updated
		}
		mu.Unlock()
	})
	if err := cmp.Or(ctx.Err(), saveErr); err != nil {
		return failed, err
	}
	// Forget a series no local series names, and one gone past its grace.
	var drop []string
	for id, rec := range stored {
		goneAt, _ := parseStamp(rec.GoneAt)
		if _, named := slices.BinarySearch(ids, id); !named || (rec.Gone && now.Sub(goneAt) >= goneGrace) {
			drop = append(drop, id)
			delete(stored, id)
		}
	}
	slices.Sort(drop)
	return failed, r.cat.DropMetaSeries(ctx, drop)
}

func toRecord(id string, rec *meta.SeriesRecord, now time.Time) catalog.MetaSeriesRecord {
	out := catalog.MetaSeriesRecord{ID: id, Name: rec.Name, FetchedAt: stamp(now)}
	for _, m := range rec.Members {
		var authors []catalog.MetaSeriesPerson
		for _, a := range m.Authors {
			authors = append(authors, catalog.MetaSeriesPerson(a))
		}
		out.Members = append(out.Members, catalog.MetaSeriesMember{WorkID: m.WorkID, Position: m.Position,
			Title: m.Title, Authors: authors, CoverURL: m.CoverURL, ReleaseDate: m.ReleaseDate, AddedAt: m.AddedAt})
	}
	return out
}

// news reads the watch feed for ids, a batch at a time, and returns the series
// with news: a work the feed lists that the stored series doesn't hold, or
// holds with another date (an undated item: with a date at all); a work no
// stored series of the batch holds marks the series it is named after (the
// item's title starts with the series' name), else every series of the batch.
// A batch the feed can't answer, or one that fills the feed (its oldest items
// may be cut), is split, down to a single series, which then counts as news.
func (r *Runner) news(ctx context.Context, ids []string, stored map[string]catalog.MetaSeriesRecord) map[string]bool {
	out := map[string]bool{}
	var walk func(batch []string)
	walk = func(batch []string) {
		if len(batch) == 0 || ctx.Err() != nil {
			return
		}
		items, err := r.meta.WatchFeed(ctx, batch, r.opt.Window())
		if err != nil || len(items) >= meta.MaxFeedItems {
			if len(batch) == 1 {
				out[batch[0]] = true
				return
			}
			if err != nil && !errors.Is(err, meta.ErrInvalidSlug) {
				// The feed is down (or an older metaserve without one): no
				// sense asking it again per series; every series is news.
				for _, id := range batch {
					out[id] = true
				}
				return
			}
			walk(batch[:len(batch)/2])
			walk(batch[len(batch)/2:])
			return
		}
		markNews(batch, items, stored, out)
	}
	for chunk := range slices.Chunk(ids, meta.MaxFeedSeries) {
		walk(chunk)
	}
	return out
}

// markNews marks in out the series of batch that items say have news.
func markNews(batch []string, items []meta.FeedItem, stored map[string]catalog.MetaSeriesRecord, out map[string]bool) {
	for _, it := range items {
		known := false
		for _, id := range batch {
			rec, ok := stored[id]
			if !ok {
				continue
			}
			for _, m := range rec.Members {
				if m.WorkID != it.WorkID {
					continue
				}
				known = true
				// An undated item is dated by its addition to the catalogue, so
				// only a date the stored member has is news there.
				if (it.Undated && datePrefix(m.ReleaseDate) != "") ||
					(!it.Undated && it.Date != "" && datePrefix(m.ReleaseDate) != it.Date) {
					out[id] = true
				}
			}
		}
		if known {
			continue
		}
		named := false
		for _, id := range batch {
			if rec, ok := stored[id]; ok && rec.Name != "" &&
				(strings.HasPrefix(it.Title, rec.Name+" #") || strings.HasPrefix(it.Title, rec.Name+":")) {
				out[id] = true
				named = true
			}
		}
		if !named {
			for _, id := range batch {
				out[id] = true
			}
		}
	}
}

// datePrefix is a stated release date as the feed dates it: its first day
// (YYYY-01-01 for a bare year).
func datePrefix(v string) string {
	t, ok := parseReleaseDate(v)
	if !ok {
		return ""
	}
	return t.Format(time.DateOnly)
}

// classify works out every local series' items from what is stored (rows and
// stored as fetchSeries left them). A released item is news only when a
// community series the local series was classified against before lists its
// work; any other is the baseline of a series read for the first time (out
// before the server watched it): marked, never announced. The series read are
// marked classified. A local series whose items come out as stored, every
// series of it classified before, is not written again (server#279): its
// baseline is then empty (each item is a member of a series it was classified
// against), so the write would change nothing.
//
// It also keeps upcoming_held, what each book holds by its title or position
// (Classify's held, server#678), for every local series, rewriting only those
// whose holds changed (and forgetting those of a series no longer held). A
// local series with no community series of its own read (none of its books
// has a known work) is placed, for its holds alone, on those the same series
// is in the other libraries by an author of its own (sharedWith): no items of
// its own, but its "Hard Luck (Book 8)" holds volume 8 for a caller who sees
// the series elsewhere too.
func (r *Runner) classify(ctx context.Context, locals []*localSeries, works map[catalog.Ref]string,
	rows []catalog.UpcomingSeries, stored map[string]catalog.MetaSeriesRecord, now time.Time) error {
	all, err := r.cat.UpcomingItemsAll(ctx)
	if err != nil {
		return err
	}
	previous := map[seriesKey][]catalog.UpcomingItem{}
	for _, it := range all {
		k := seriesKey{it.LibraryID, it.SeriesKey}
		previous[k] = append(previous[k], it)
	}
	heldRows, err := r.cat.UpcomingHeldAll(ctx)
	if err != nil {
		return err
	}
	prevHeld := map[seriesKey][]catalog.UpcomingHold{}
	for _, h := range heldRows {
		k := seriesKey{h.LibraryID, h.SeriesKey}
		prevHeld[k] = append(prevHeld[k], h)
	}
	by := byLocal(rows)
	type ownSeries struct {
		series       []Series
		unclassified []string
		watched      map[string]bool
		owned        []OwnedBook
	}
	own := make([]ownSeries, len(locals))
	shared := map[string][]sharedSeries{} // by series key: every library's own, once each
	for i, l := range locals {
		o := ownSeries{watched: map[string]bool{}, owned: make([]OwnedBook, len(l.books))}
		for j, b := range l.books {
			o.owned[j] = OwnedBook{WorkID: works[b.Ref], Matched: b.MatchWorkID != "", Position: b.Position,
				PositionEnd: b.PositionEnd, Title: b.Title, Series: b.SeriesName, Several: b.Several}
		}
		for _, row := range by[seriesKey{l.libraryID, l.key}] {
			rec, ok := stored[row.SeriesID]
			if !ok || len(rec.Members) == 0 {
				continue
			}
			s := Series{ID: row.SeriesID, Name: rec.Name, Members: rec.Members}
			o.series = append(o.series, s)
			j := slices.IndexFunc(shared[l.key], func(x sharedSeries) bool { return x.ID == s.ID })
			if j < 0 {
				shared[l.key] = append(shared[l.key], sharedSeries{Series: s})
				j = len(shared[l.key]) - 1
			}
			// A series this library numbers otherwise (numberedAlike) places no
			// other library's book; one no library shows numbering alike places
			// them by title alone (its books filed at no number say nothing).
			numbers, agrees, otherwise := numbering(workSpans(s.Members), o.owned)
			sh := &shared[l.key][j]
			sh.otherwise = sh.otherwise || otherwise
			sh.numbers = sh.numbers || numbers
			sh.agrees = sh.agrees || agrees
			for _, b := range l.books {
				if b.Author != "" && !slices.Contains(shared[l.key][j].authors, b.Author) {
					shared[l.key][j].authors = append(shared[l.key][j].authors, b.Author)
				}
			}
			if !row.Classified {
				o.unclassified = append(o.unclassified, row.SeriesID)
				continue
			}
			for _, m := range rec.Members {
				o.watched[m.WorkID] = true
			}
		}
		own[i] = o
	}
	window := r.opt.Window()
	var heldChanged []catalog.UpcomingSeries
	var holds []catalog.UpcomingHold
	live := map[seriesKey]bool{}
	for i, l := range locals {
		k := seriesKey{l.libraryID, l.key}
		live[k] = true
		o := own[i]
		series := o.series
		if len(series) == 0 {
			series = sharedWith(l, shared[l.key]) // its holds alone; earlier items stay
		}
		var items []catalog.UpcomingItem
		var held [][]string
		if len(series) > 0 {
			items, held = Classify(series, o.owned, now, window)
		}
		if fresh := holdsOf(l, held); !sameHolds(fresh, prevHeld[k]) {
			heldChanged = append(heldChanged, catalog.UpcomingSeries{LibraryID: l.libraryID, SeriesKey: l.key})
			holds = append(holds, fresh...)
		}
		if len(o.series) == 0 {
			continue // no community series read for it (yet): earlier items stay
		}
		if len(o.unclassified) == 0 && sameItems(items, previous[k]) {
			continue
		}
		baseline := map[string]bool{}
		for _, it := range items {
			if !o.watched[it.WorkID] {
				baseline[it.WorkID] = true
			}
		}
		// Only the series not yet classified need marking (classified_at is
		// kept from the first time).
		if err := r.cat.ReplaceUpcomingItems(ctx, l.libraryID, l.key, items, baseline, o.unclassified, stamp(now)); err != nil {
			return fmt.Errorf("saving a series' items: %w", err)
		}
	}
	for k := range prevHeld {
		if !live[k] {
			heldChanged = append(heldChanged, catalog.UpcomingSeries{LibraryID: k.lib, SeriesKey: k.key})
		}
	}
	if err := r.cat.ReplaceUpcomingHeld(ctx, heldChanged, holds); err != nil {
		return fmt.Errorf("saving what the books hold: %w", err)
	}
	return nil
}

// sharedSeries is a community series a library's local series resolved to,
// with the author credits of that local series' books, and what those local
// series show of how it numbers their books (numbering): one numbering them
// otherwise, any numbering one at all, any filing one where it does.
type sharedSeries struct {
	Series
	authors                    []string
	otherwise, numbers, agrees bool
}

// sharedWith is the community series of the same series key in the other
// libraries that local series l, which has none of its own, holds by: those
// whose books share an author with one of l's, so a series of the same name
// by someone else holds nothing of it (the name is all the key compares), and
// that number the books as those libraries do (numberedAlike), so one of two
// series of that name counting from another start places none of l's books.
// One that no library shows numbering alike (its books filed at no number)
// places l's books by title alone (Series.unproven).
func sharedWith(l *localSeries, shared []sharedSeries) []Series {
	var out []Series
	for _, sh := range shared {
		if sh.otherwise {
			continue
		}
		if slices.ContainsFunc(l.books, func(b catalog.UpcomingBook) bool {
			return slices.ContainsFunc(sh.authors, func(a string) bool { return sameAuthor(a, b.Author) })
		}) {
			s := sh.Series
			s.unproven = sh.numbers && !sh.agrees
			out = append(out, s)
		}
	}
	return out
}

// sameAuthor reports whether two author credits name a person in common: they
// fold alike ("J.R.R. Tolkien" / "JRR Tolkien"), or every word of one, a name
// of two words or more, is in the other ("Kinney, Jeff" / "Jeff Kinney", and
// a co-written credit naming either). Both are compared composed (NFC), so a
// name an accent decomposes (a path-derived author on macOS) is still itself.
func sameAuthor(a, b string) bool {
	a, b = norm.NFC.String(a), norm.NFC.String(b)
	if f := match.Fold(a); f != "" && f == match.Fold(b) {
		return true
	}
	wa, wb := creditWords(a), creditWords(b)
	within := func(x, y map[string]bool) bool {
		if len(x) < 2 {
			return false
		}
		for w := range x {
			if !y[w] {
				return false
			}
		}
		return true
	}
	return within(wa, wb) || within(wb, wa)
}

// creditWords is an author credit's set of lowercase words.
func creditWords(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		out[w] = true
	}
	return out
}

// holdsOf is a local series' holds as stored: held is Classify's, by book
// (l.books' order, one book per path), each book's works distinct.
func holdsOf(l *localSeries, held [][]string) []catalog.UpcomingHold {
	var out []catalog.UpcomingHold
	for i, works := range held {
		for _, w := range works {
			out = append(out, catalog.UpcomingHold{LibraryID: l.libraryID, SeriesKey: l.key, Path: l.books[i].Path, WorkID: w})
		}
	}
	return out
}

// sameHolds reports whether fresh (each once) are the stored holds prev.
func sameHolds(fresh, prev []catalog.UpcomingHold) bool {
	if len(fresh) != len(prev) {
		return false
	}
	set := make(map[[2]string]bool, len(prev))
	for _, h := range prev {
		set[[2]string{h.Path, h.WorkID}] = true
	}
	for _, h := range fresh {
		if !set[[2]string{h.Path, h.WorkID}] {
			return false
		}
	}
	return true
}

// sameItems reports whether items, a fresh classification, are the stored
// ones (prev) in every field ReplaceUpcomingItems writes.
func sameItems(items, prev []catalog.UpcomingItem) bool {
	if len(items) != len(prev) {
		return false
	}
	byWork := make(map[string]catalog.UpcomingItem, len(prev))
	for _, it := range prev {
		byWork[it.WorkID] = it
	}
	for _, it := range items {
		old, ok := byWork[it.WorkID]
		if !ok || it.SeriesID != old.SeriesID || it.Kind != old.Kind || it.ReleaseDate != old.ReleaseDate ||
			it.Position != old.Position || it.Title != old.Title || it.CoverURL != old.CoverURL ||
			!slices.Equal(it.Authors, old.Authors) {
			return false
		}
	}
	return true
}

// announce tells the admin about the releases no earlier run has: one call for
// all of them, each work once. A work the server holds a copy of somewhere, or
// one announced before (through another series, or before its item left and
// came back), is marked without a word.
func (r *Runner) announce(ctx context.Context, now time.Time) error {
	items, already, err := r.cat.UnannouncedReleases(ctx)
	if err != nil || len(items) == 0 {
		return err
	}
	ids := distinct(items, func(it catalog.UpcomingEntry) string { return it.WorkID })
	held, err := r.cat.UpcomingOwnedWorks(ctx, nil, true, ids)
	if err != nil {
		return err
	}
	var news []Release
	var announced []string
	done := map[string]bool{}
	for _, it := range items {
		if done[it.WorkID] || already[it.WorkID] || held[it.WorkID] {
			continue
		}
		done[it.WorkID] = true
		news = append(news, Release{WorkID: it.WorkID, Title: it.Title, Series: it.SeriesName, Position: it.Position})
		announced = append(announced, it.WorkID)
	}
	if len(news) > 0 && r.opt.Announce != nil {
		r.opt.Announce(ctx, news)
	}
	// Once announced, the mark lands even when the run is being stopped (a
	// switch-off or shutdown), or the next run would announce them again.
	return r.cat.MarkUpcomingAnnounced(context.WithoutCancel(ctx), ids, announced, stamp(now), stamp(now.Add(-announcedKeep)))
}

// record stores a full run's status.
func (r *Runner) record(ctx context.Context, at time.Time, runErr error) {
	st, err := r.cat.UpcomingRunState(ctx)
	if err != nil {
		return
	}
	st.LastRunAt = stamp(at)
	if runErr == nil {
		st.LastSuccessAt, st.LastError, st.Failures = stamp(at), "", 0
	} else {
		st.LastError, st.Failures = runErr.Error(), st.Failures+1
	}
	if rows, err := r.cat.UpcomingSeriesAll(ctx); err == nil {
		st.Series = 0
		for _, row := range rows {
			if row.SeriesID != "" {
				st.Series++
			}
		}
	}
	if n, err := r.cat.CountUpcomingItems(ctx); err == nil {
		st.Items = n
	}
	if err := r.cat.SaveUpcomingRunState(ctx, st); err != nil {
		r.log.Warn("upcoming: saving the run status failed", "err", err)
	}
}

// Status is the job's state for the console.
type Status struct {
	LastRunAt     string `json:"last_run_at,omitempty"`
	LastSuccessAt string `json:"last_success_at,omitempty"`
	LastError     string `json:"last_error,omitempty"`
	NextRunAt     string `json:"next_run_at,omitempty"`
	Series        int    `json:"series"`
	Items         int    `json:"items"`
}

// Status reads the job's last run.
func (r *Runner) Status(ctx context.Context) (Status, error) {
	st, err := r.cat.UpcomingRunState(ctx)
	if err != nil {
		return Status{}, err
	}
	return Status{LastRunAt: st.LastRunAt, LastSuccessAt: st.LastSuccessAt, LastError: st.LastError,
		NextRunAt: st.NextRunAt, Series: st.Series, Items: st.Items}, nil
}

// stamp and parseStamp are the catalog's fixed-width UTC millisecond time.
var (
	stamp      = catalog.FormatStamp
	parseStamp = catalog.ParseStamp
)

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
