// Package metapeople is person portraits' background job: it works out which
// community person each name in the books' Author and Narrator credits is, and
// keeps the fanart.tv portraits and the description the community catalogue has
// for those people, for GET /people/portraits, GET /people/profile and GET
// /meta/portrait. Everything it stores is derived (catalog/personportraits.go)
// and rebuilt by the next run.
//
// A run, daily and after book changes (a scan, a match applied) at most hourly:
//  1. each work the books are (catalog.workIDExpr: a recorded match, else the
//     upcoming job's resolution) has its people read: its authors and the
//     narrators of its recordings (meta.Service.WorkPeople), kept a week;
//  2. each book's credits are split (names.Split) and each name matched, by
//     names.MatchKey alone (exact equality, no fuzzy match), to its work's
//     authors (an Author credit) or narrators (a Narrator credit);
//  3. a name links to a person, in the role it was matched in, only when every
//     match in that role, across every book, is the same person: a name two
//     people answer to links to neither, and a name matched only as a narrator
//     has no author link (nor the other way round), since a wrong face is worse
//     than a monogram (person_links);
//  4. each linked person's portraits and description are read
//     (people/{id}?limit=1), again weekly (meta_person_portraits).
//
// Writes that change a link, a portrait or a description move the content
// generation, so the player's list (and its ETag) follows; a run that finds what
// it already held leaves the caches warm. The community metadata is asked
// through a Pacer, so a run never bursts at the remote service (in mirror mode
// the local copy answers and the pacer takes no slot). Metadata off makes no call
// at all.
package metapeople

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/meta"
	"github.com/kodestar/audiosilo-server/internal/names"
	"github.com/kodestar/audiosilo-server/internal/pool"
)

// Metadata is what the job asks the community metadata service (*meta.Service).
type Metadata interface {
	WorkPeople(ctx context.Context, id string) (*meta.WorkPeople, error)
	Person(ctx context.Context, id string) (meta.PersonFacts, error)
}

// Options configure a Runner.
type Options struct {
	// On reports whether the job may run now: metadata on. nil is always.
	On func() bool
	// Loaded supplies the signal that the local mirror can answer. The first run
	// waits for it, at most readyWait. nil is always ready.
	Loaded func() <-chan struct{}
	Now    func() time.Time
	Log    *slog.Logger
}

const (
	// tick is how often the schedule looks; minGap the least time between two
	// runs (a burst of book changes waits for it); interval a run's age when the
	// next is due without one.
	tick     = time.Hour
	minGap   = time.Hour
	interval = 24 * time.Hour
	// refreshAge: a work's people and a person's facts are read again after it.
	refreshAge = 7 * 24 * time.Hour
	// settleKicks / maxSettle: a kick's run waits for the kicks to stop (a scan
	// kicks once per book), at most maxSettle.
	settleKicks = 30 * time.Second
	maxSettle   = 10 * time.Minute
	readyWait   = 10 * time.Minute
	// perSecond paces the run's requests to the remote service.
	perSecond = 4
	// maxFailStreak consecutive failed reads end the run (the service is down):
	// what was read is kept, and the next run asks again.
	maxFailStreak = 10
	// flushEvery reads are written in one transaction (and the rest at the
	// read's end), so a first run over a large library is a few commits that
	// move the content generation a few times, not once a person.
	flushEvery = 250
	// flushTimeout bounds the write of what a run read once the run has ended.
	flushTimeout = 10 * time.Second
)

// errSwitchedOff ends a run metadata was switched off during.
var errSwitchedOff = fmt.Errorf("metadata switched off: %w", context.Canceled)

// errOutage ends a run whose reads kept failing.
var errOutage = errors.New("person portraits: the community metadata kept failing")

// Runner is the person portraits job.
type Runner struct {
	cat *catalog.Catalog
	md  Metadata
	opt Options
	*pool.PassRunner

	// mu guards lastRun (when the last run started) and dirty (a book changed
	// since it did).
	mu      sync.Mutex
	lastRun time.Time
	dirty   bool
}

// New returns a Runner; Run starts its schedule.
func New(cat *catalog.Catalog, md Metadata, opt Options) *Runner {
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Log == nil {
		opt.Log = slog.Default()
	}
	r := &Runner{cat: cat, md: md, opt: opt}
	r.PassRunner = pool.NewPassRunner(pool.PassOptions{Interval: tick, Quiet: settleKicks, MaxSettle: maxSettle,
		SettleOnTick: true, Enabled: opt.On, WaitReady: r.waitReady}, r.pass)
	return r
}

// Kick notes a book change (a scan, an edit, a match applied): the next run comes
// once the kicks settle, no sooner than minGap after the last. Never blocks.
func (r *Runner) Kick() {
	r.mu.Lock()
	r.dirty = true
	r.mu.Unlock()
	r.PassRunner.Kick()
}

// waitReady waits, before the first run, until the local mirror loads, at most
// readyWait; false when ctx ended first.
func (r *Runner) waitReady(ctx context.Context) bool {
	if r.opt.Loaded == nil {
		return true
	}
	isReady, live := pool.WaitReady(ctx, r.opt.Loaded(), readyWait)
	if live && !isReady {
		r.opt.Log.Info("person portraits: the local copy of the metadata is not ready; running anyway", "waited", readyWait)
	}
	return live
}

// due reports whether a run is due now, and if so marks it started.
func (r *Runner) due() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.opt.Now()
	if !r.lastRun.IsZero() {
		age := now.Sub(r.lastRun)
		if age < minGap || (!r.dirty && age < interval) {
			return false
		}
	}
	r.lastRun, r.dirty = now, false
	return true
}

// pass is the PassRunner's: one run when one is due; true when it failed, and
// then the next tick (minGap on) runs again.
func (r *Runner) pass(ctx context.Context) bool {
	if !r.due() {
		return false
	}
	run := ctx
	if r.opt.On != nil {
		// Metadata switched off ends the run within a second: no more calls.
		var stop func()
		run, stop = pool.WhileOn(ctx, time.Second, r.opt.On, errSwitchedOff)
		defer stop()
	}
	err := r.RunOnce(run)
	if err == nil {
		return false
	}
	r.mu.Lock()
	r.dirty = true
	r.mu.Unlock()
	if run.Err() == nil {
		r.opt.Log.Warn("person portraits: run failed", "err", err)
	}
	return true
}

// RunOnce is one run, whatever the schedule.
func (r *Runner) RunOnce(ctx context.Context) error {
	ctx = meta.WithPacer(ctx, meta.NewPacer(perSecond, r.opt.Log))
	credits, err := r.cat.PersonCredits(ctx)
	if err != nil {
		return err
	}
	people, err := r.workPeople(ctx, credits)
	if err != nil {
		return err
	}
	links := Link(credits, people)
	changed, err := r.cat.SetPersonLinks(ctx, links)
	if err != nil {
		return err
	}
	if changed {
		r.opt.Log.Info("person portraits: names linked", "names", len(links))
	}
	if err := r.people(ctx, links); err != nil {
		return err
	}
	return r.cat.PruneUnlinkedPeople(ctx)
}

// batch holds a read's rows until flushEvery of them are written at once by put
// (at the time of writing), and flush writes the rest.
type batch[V any] struct {
	rows map[string]V
	put  func(context.Context, map[string]V, time.Time) error
	now  func() time.Time
}

func newBatch[V any](put func(context.Context, map[string]V, time.Time) error, now func() time.Time) *batch[V] {
	return &batch[V]{rows: map[string]V{}, put: put, now: now}
}

func (b *batch[V]) add(ctx context.Context, id string, v V) error {
	b.rows[id] = v
	if len(b.rows) < flushEvery {
		return nil
	}
	return b.flush(ctx)
}

func (b *batch[V]) flush(ctx context.Context) error {
	if len(b.rows) == 0 {
		return nil
	}
	err := b.put(ctx, b.rows, b.now())
	clear(b.rows)
	return err
}

// flushLeft writes the rows a read ended with, whatever ended it: on a ctx the
// run's end doesn't cancel (metadata switched off, the server stopping), bounded
// by flushTimeout, so what was read is kept.
func (b *batch[V]) flushLeft(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flushTimeout)
	defer cancel()
	return b.flush(ctx)
}

// workPeople is the people of each work credits name: the stored read while it
// is under refreshAge, else a new one (kept), else on a failed read the stored
// one however old. A work the catalogue doesn't have has none. The stored people
// of a work no book is any more are dropped.
func (r *Runner) workPeople(ctx context.Context, credits []catalog.PersonCredit) (_ map[string]*meta.WorkPeople, err error) {
	stored, err := r.cat.WorkPeople(ctx)
	if err != nil {
		return nil, err
	}
	works := map[string]bool{}
	for _, c := range credits {
		works[c.WorkID] = true
	}
	out := map[string]*meta.WorkPeople{}
	streak := pool.NewFailureStreak(maxFailStreak)
	put := newBatch(r.cat.PutWorkPeople, r.opt.Now)
	defer func() { err = errors.Join(err, put.flushLeft(ctx)) }() // what was read is kept, a failed or cancelled run's too
	for _, id := range slices.Sorted(maps.Keys(works)) {
		s, held := stored[id]
		if held && r.opt.Now().Sub(s.FetchedAt) < refreshAge {
			out[id] = decodePeople(s.People)
			continue
		}
		p, err := r.md.WorkPeople(ctx, id)
		switch {
		case errors.Is(err, meta.ErrNotFound):
			p = nil
		case err != nil:
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if held {
				out[id] = decodePeople(s.People)
			}
			if streak.Failed(); streak.AtLimit() {
				return nil, errOutage
			}
			r.opt.Log.Debug("person portraits: read a work's people failed", "work", id, "err", err)
			continue
		}
		streak.Succeeded()
		out[id] = p
		if err := put.add(ctx, id, encodePeople(p)); err != nil {
			return nil, err
		}
	}
	var gone []string
	for id := range stored {
		if !works[id] {
			gone = append(gone, id)
		}
	}
	return out, r.cat.DeleteWorkPeople(ctx, gone)
}

// encodePeople is p as stored ("" for nil: a work the catalogue doesn't have).
func encodePeople(p *meta.WorkPeople) string {
	if p == nil {
		return ""
	}
	b, err := json.Marshal(p)
	if err != nil {
		return ""
	}
	return string(b)
}

// decodePeople is encodePeople's inverse: nil for "" or a row that won't decode.
func decodePeople(s string) *meta.WorkPeople {
	if s == "" {
		return nil
	}
	var p meta.WorkPeople
	if json.Unmarshal([]byte(s), &p) != nil {
		return nil
	}
	return &p
}

// people reads the portraits and description of each linked person not read
// within refreshAge. A person the catalogue doesn't have, or has neither for,
// keeps an empty row (for its clock); a failed read keeps what was stored.
func (r *Runner) people(ctx context.Context, links map[catalog.LinkKey]catalog.PersonLink) (err error) {
	fetched, err := r.cat.PeopleFetched(ctx)
	if err != nil {
		return err
	}
	ids := map[string]bool{}
	for _, l := range links {
		ids[l.PersonID] = true
	}
	streak := pool.NewFailureStreak(maxFailStreak)
	put := newBatch(r.cat.PutPeople, r.opt.Now)
	defer func() { err = errors.Join(err, put.flushLeft(ctx)) }() // what was read is kept, a failed or cancelled run's too
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		if at, ok := fetched[id]; ok && r.opt.Now().Sub(at) < refreshAge {
			continue
		}
		p, err := r.md.Person(ctx, id)
		switch {
		case errors.Is(err, meta.ErrNotFound):
			p = meta.PersonFacts{}
		case err != nil:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if streak.Failed(); streak.AtLimit() {
				return errOutage
			}
			r.opt.Log.Debug("person portraits: read a person failed", "person", id, "err", err)
			continue
		}
		streak.Succeeded()
		if err := put.add(ctx, id, catalog.PersonFacts(p)); err != nil {
			return err
		}
	}
	return nil
}

// Link matches the names in credits to the people of their works (people, by
// work id) and returns each name that links to exactly one person in a role, by
// names.MatchKey and role: an Author credit's names to the work's authors
// (catalog.RoleAuthor), a Narrator credit's to its narrators
// (catalog.RoleNarrator), only exact key equality counting. A name matched in a
// role to two people anywhere (two people of one work, or one in one work and
// another in the next) links to neither in that role. Books counts each book
// once per name and role, however many of its credits name it.
func Link(credits []catalog.PersonCredit, people map[string]*meta.WorkPeople) map[catalog.LinkKey]catalog.PersonLink {
	ids := map[catalog.LinkKey]map[string]bool{} // name key and role -> the people it matched
	books := map[catalog.LinkKey]int{}
	type keyedPeople struct{ authors, narrators map[string][]string } // ids by name key
	keyed := map[string]keyedPeople{}                                 // by work id
	for _, c := range credits {
		p := people[c.WorkID]
		if p == nil {
			continue
		}
		work, ok := keyed[c.WorkID]
		if !ok {
			work = keyedPeople{refsByKey(p.Authors), refsByKey(p.Narrators)}
			keyed[c.WorkID] = work
		}
		matched := map[catalog.LinkKey]bool{} // this credit pair's keys, so a book counts once
		match := func(credit, role string, byKey map[string][]string) {
			if credit == "" || len(byKey) == 0 {
				return
			}
			for _, name := range names.Split(credit) {
				nk := names.MatchKey(name)
				if nk == "" || len(byKey[nk]) == 0 {
					continue
				}
				k := catalog.LinkKey{Name: nk, Role: role}
				if ids[k] == nil {
					ids[k] = map[string]bool{}
				}
				for _, id := range byKey[nk] {
					ids[k][id] = true
				}
				matched[k] = true
			}
		}
		match(c.Author, catalog.RoleAuthor, work.authors)
		match(c.Narrator, catalog.RoleNarrator, work.narrators)
		for k := range matched {
			books[k] += c.Books
		}
	}
	out := map[catalog.LinkKey]catalog.PersonLink{}
	for k, set := range ids {
		if len(set) == 1 {
			for id := range set {
				out[k] = catalog.PersonLink{PersonID: id, Books: books[k]}
			}
		}
	}
	return out
}

// refsByKey is refs' ids by names.MatchKey (a ref with no key left out).
func refsByKey(refs []meta.MetaPersonRef) map[string][]string {
	out := map[string][]string{}
	for _, ref := range refs {
		if k := names.MatchKey(ref.Name); k != "" {
			out[k] = append(out[k], ref.ID)
		}
	}
	return out
}
