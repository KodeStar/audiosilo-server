// Package metapeople is person portraits' background job: it works out which
// community person each name in the books' Author and Narrator credits is, and
// keeps the fanart.tv portraits the community catalogue lists for those people,
// for GET /people/portraits and GET /meta/portrait. Everything it stores is
// derived (catalog/personportraits.go) and rebuilt by the next run.
//
// A run, daily and after book changes (a scan, a match applied) at most hourly:
//  1. each work the books are (catalog.workIDExpr: a recorded match, else the
//     upcoming job's resolution) has its people read: its authors and the
//     narrators of its recordings (meta.Service.WorkPeople), kept a week;
//  2. each book's credits are split (names.Split) and each name matched, by
//     names.MatchKey alone (exact equality, no fuzzy match), to its work's
//     authors (an Author credit) or narrators (a Narrator credit);
//  3. a name links to a person only when every match, across every book, is
//     the same person: a name two people answer to links to neither, since a
//     wrong face is worse than a monogram (person_links);
//  4. each linked person's portraits are read (people/{id}?limit=1), again
//     weekly (meta_person_portraits).
//
// Writes that change a link or a portrait move the content generation, so the
// player's list (and its ETag) follows; a run that finds what it already held
// leaves the caches warm. The community metadata is asked through a Pacer, so a
// run never bursts at the remote service (in mirror mode the local copy answers
// and the pacer takes no slot). Metadata off makes no call at all.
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

	"github.com/kodestar/audiosilo-meta/pkg/model"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/meta"
	"github.com/kodestar/audiosilo-server/internal/names"
	"github.com/kodestar/audiosilo-server/internal/pool"
)

// Metadata is what the job asks the community metadata service (*meta.Service).
type Metadata interface {
	WorkPeople(ctx context.Context, id string) (*meta.WorkPeople, error)
	Person(ctx context.Context, id string) (model.PersonPortraits, error)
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
	// refreshAge: a work's people and a person's portraits are read again after it.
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
	log *slog.Logger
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
	r := &Runner{cat: cat, md: md, opt: opt, log: opt.Log}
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
		r.log.Info("person portraits: the local copy of the metadata is not ready; running anyway", "waited", readyWait)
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
		r.log.Warn("person portraits: run failed", "err", err)
	}
	return true
}

// RunOnce is one run, whatever the schedule.
func (r *Runner) RunOnce(ctx context.Context) error {
	ctx = meta.WithPacer(ctx, meta.NewPacer(perSecond, r.log))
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
		r.log.Info("person portraits: names linked", "names", len(links))
	}
	if err := r.portraits(ctx, links); err != nil {
		return err
	}
	_, err = r.cat.PruneUnlinkedPortraits(ctx)
	return err
}

// workPeople is the people of each work credits name: the stored read while it
// is under refreshAge, else a new one (kept), else on a failed read the stored
// one however old. A work the catalogue doesn't have has none. The stored people
// of a work no book is any more are dropped.
func (r *Runner) workPeople(ctx context.Context, credits []catalog.PersonCredit) (map[string]*meta.WorkPeople, error) {
	stored, err := r.cat.WorkPeople(ctx)
	if err != nil {
		return nil, err
	}
	works := map[string]bool{}
	for _, c := range credits {
		works[c.WorkID] = true
	}
	out := map[string]*meta.WorkPeople{}
	streak := 0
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
			if streak++; streak >= maxFailStreak {
				return nil, errOutage
			}
			r.log.Debug("person portraits: read a work's people failed", "work", id, "err", err)
			continue
		}
		streak = 0
		out[id] = p
		if err := r.cat.PutWorkPeople(ctx, id, encodePeople(p), r.opt.Now()); err != nil {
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

// portraits reads the portraits of each linked person not read within
// refreshAge. A person the catalogue doesn't have keeps an empty row (for its
// clock); a failed read keeps what was stored.
func (r *Runner) portraits(ctx context.Context, links map[string]catalog.PersonLink) error {
	fetched, err := r.cat.PortraitsFetched(ctx)
	if err != nil {
		return err
	}
	ids := map[string]bool{}
	for _, l := range links {
		ids[l.PersonID] = true
	}
	streak := 0
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		if at, ok := fetched[id]; ok && r.opt.Now().Sub(at) < refreshAge {
			continue
		}
		p, err := r.md.Person(ctx, id)
		switch {
		case errors.Is(err, meta.ErrNotFound):
			p = model.PersonPortraits{}
		case err != nil:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if streak++; streak >= maxFailStreak {
				return errOutage
			}
			r.log.Debug("person portraits: read a person failed", "person", id, "err", err)
			continue
		}
		streak = 0
		if err := r.cat.PutPersonPortraits(ctx, id, p, r.opt.Now()); err != nil {
			return err
		}
	}
	return nil
}

// Link matches the names in credits to the people of their works (people, by
// work id) and returns each name that links to exactly one person, by
// names.MatchKey: an Author credit's names to the work's authors, a Narrator
// credit's to its narrators, only exact key equality counting. A name matched to
// two people anywhere (two people of one work, or one in one work and another in
// the next) links to neither. Books counts each book once per name, however many
// of its credits name it.
func Link(credits []catalog.PersonCredit, people map[string]*meta.WorkPeople) map[string]catalog.PersonLink {
	ids := map[string]map[string]bool{} // name key -> the people it matched
	books := map[string]int{}
	for _, c := range credits {
		p := people[c.WorkID]
		if p == nil {
			continue
		}
		matched := map[string]bool{} // this credit pair's keys, so a book counts once
		match := func(credit string, refs []meta.MetaPersonRef) {
			if credit == "" || len(refs) == 0 {
				return
			}
			byKey := map[string][]string{}
			for _, ref := range refs {
				if k := names.MatchKey(ref.Name); k != "" && !slices.Contains(byKey[k], ref.ID) {
					byKey[k] = append(byKey[k], ref.ID)
				}
			}
			for _, name := range names.Split(credit) {
				k := names.MatchKey(name)
				if k == "" || len(byKey[k]) == 0 {
					continue
				}
				if ids[k] == nil {
					ids[k] = map[string]bool{}
				}
				for _, id := range byKey[k] {
					ids[k][id] = true
				}
				matched[k] = true
			}
		}
		match(c.Author, p.Authors)
		match(c.Narrator, p.Narrators)
		for k := range matched {
			books[k] += c.Books
		}
	}
	out := map[string]catalog.PersonLink{}
	for k, set := range ids {
		if len(set) == 1 {
			for id := range set {
				out[k] = catalog.PersonLink{PersonID: id, Books: books[k]}
			}
		}
	}
	return out
}
