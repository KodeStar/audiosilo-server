package matchrun

import (
	"context"
	"errors"
	"time"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/pool"
)

var errAutoDisabled = errors.New("automatic matching switched off")

// AutoOptions describes one server-started run over a snapshot of new books or
// queued recordings. Done is called once, after releasing the shared runner.
type AutoOptions struct {
	Mode, Region, Scope string
	Books               []catalog.Book
	Enabled             func() bool
	Done                func(AutoResult)
}

type AutoResult struct {
	RunID, MaxID               int64
	Status, Error              string
	Total, Done, Applied, Held int
	Stopped, Disabled          bool
}

func (r *Runner) StartAuto(ctx, base context.Context, o AutoOptions) (*catalog.MatchRun, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active != 0 {
		return nil, ErrBusy
	}
	r.settleBeforeStart(ctx)
	return r.startLocked(ctx, base, StartOptions{Mode: o.Mode, Region: o.Region}, o.Books, &o)
}

func (r *Runner) runAuto(ctx context.Context, run *catalog.MatchRun, start StartOptions, o *AutoOptions, languages map[int64]string) AutoResult {
	on := func() bool { return r.enabled() && o.Enabled() }
	work, stop := pool.WhileOn(ctx, time.Second, on, errAutoDisabled)
	defer stop()
	// A selected LibriVox recording is looked up by the recorded identity.
	// refreshBook and planRefresh still protect the effective identifiers.
	start.automatic = true
	status, code := r.match(work, run.ID, start, o.Books, languages, on)
	result := AutoResult{RunID: run.ID, Total: run.Total}
	for i := range o.Books {
		result.MaxID = max(result.MaxID, o.Books[i].ID)
	}
	switch {
	case ctx.Err() != nil && !r.stoppedByAdmin():
		// Leave matching/applying for startup to interrupt.
	case !on() || errors.Is(context.Cause(work), errAutoDisabled):
		r.finishMatching(ctx, run.ID, catalog.MatchCancelled, "")
	case status == catalog.MatchReady && code == "":
		items, err := r.cat.MatchItemsToApply(work, run.ID, o.Scope, nil, nil)
		if err == nil {
			err = r.cat.BeginAutoApply(work, run.ID, o.Scope, len(items))
		}
		switch {
		case err == nil:
			r.apply(work, run, items, ApplyOptions{Scope: o.Scope}, on, r.cat.FinishAutoApply)
		case work.Err() == nil:
			r.log.Error("start automatic apply failed", "run", run.ID, "err", err)
			r.finishMatching(ctx, run.ID, catalog.MatchFailed, ErrCodeInternal)
		case r.stoppedByAdmin() || !on():
			r.finishMatching(ctx, run.ID, catalog.MatchCancelled, "")
		}
	case status != "":
		r.finishMatching(ctx, run.ID, status, code)
	}
	result.Disabled = !on() || errors.Is(context.Cause(work), errAutoDisabled)
	result.Stopped = r.stoppedByAdmin()
	ended, err := r.cat.GetMatchRun(context.WithoutCancel(ctx), run.ID)
	if err != nil {
		r.log.Error("read automatic match result failed", "run", run.ID, "err", err)
		result.Status, result.Error = catalog.MatchFailed, ErrCodeInternal
	} else {
		result.Status, result.Error = ended.Status, ended.Error
		result.Done, result.Applied, result.Held = ended.Done, ended.Counts.Applied, ended.Counts.Review
	}
	return result
}
