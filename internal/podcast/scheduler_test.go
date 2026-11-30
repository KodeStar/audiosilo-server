package podcast

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/bridge"
	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/modules"
	"github.com/kodestar/audiosilo-server/internal/podcast/feed"
	"github.com/kodestar/audiosilo-server/internal/store/storetest"
)

func TestSchedulerDueAndWritableBackoff(t *testing.T) {
	ctx := context.Background()
	db := storetest.Open(t)
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	cat := catalog.New(db, func() time.Time { return now })
	queue := bridge.New(db, func() time.Time { return now })
	if _, err := db.ExecContext(ctx, `INSERT INTO users(id,username,password_hash,role,created_at,updated_at) VALUES(1,'admin','','admin','t','t'); INSERT INTO tokens(id,user_id,token_hash,kind,created_at) VALUES(1,1,'hash','bridge','t'); INSERT INTO bridge_status(id,paired_at,paired_by) VALUES(1,'t',1)`); err != nil {
		t.Fatal(err)
	}
	lib, err := cat.CreateLibrary(ctx, catalog.Library{Name: "Podcasts", Root: t.TempDir(), Kind: catalog.KindPodcasts})
	if err != nil {
		t.Fatal(err)
	}
	f, err := feed.ReadFile("testdata", "testdata/feed-v1.json", "Example Show", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cat.IndexPodcastShow(ctx, lib.ID, "Example Show", "s", "", "", f, nil, false, false); err != nil {
		t.Fatal(err)
	}
	deps := modules.Deps{Log: slog.Default(), Catalog: cat, Bridge: queue}
	if err := cat.FollowPodcast(ctx, 1, lib.ID, "Example Show", f.ShowID); err != nil {
		t.Fatal(err)
	}
	// Offline means no scheduled work, even though the feed is due.
	if err := SchedulerTick(ctx, deps); err != nil {
		t.Fatal(err)
	}
	var internet *bool
	beat := func(writable bool) {
		t.Helper()
		if err := queue.SaveHeartbeat(ctx, 1, bridge.Status{InternetReachable: internet, Version: "0.9.0", Kinds: []string{bridge.KindPodcastPoll}, Libraries: []bridge.LibraryStatus{{LibraryID: lib.ID, MountPath: "/podcasts", Mapped: true, Writable: writable}}}); err != nil {
			t.Fatal(err)
		}
	}
	beat(false)
	if err := SchedulerTick(ctx, deps); err != nil {
		t.Fatal(err)
	}
	show, err := cat.PodcastShow(ctx, lib.ID, "Example Show", 1)
	if err != nil || show.Status.Error == nil || show.Status.Error.Code != "library_not_writable" || show.Status.NextCheck == nil || *show.Status.NextCheck != "2026-10-20T12:30:00Z" {
		t.Fatalf("writable retry %+v %v", show, err)
	}
	beat(true)
	if err := SchedulerTick(ctx, deps); err != nil {
		t.Fatal(err)
	}
	jobs, _, err := queue.List(ctx, bridge.Filter{Kind: bridge.KindPodcastPoll})
	if err != nil || len(jobs) != 0 {
		t.Fatalf("not yet due %+v %v", jobs, err)
	}
	now = now.Add(30 * time.Minute)
	internet = new(false)
	beat(true)
	if err := SchedulerTick(ctx, deps); err != nil {
		t.Fatal(err)
	}
	if jobs, _, err := queue.List(ctx, bridge.Filter{Kind: bridge.KindPodcastPoll}); err != nil || len(jobs) != 0 {
		t.Fatalf("feed scheduled during internet outage: %+v, %v", jobs, err)
	}
	internet = new(true)
	beat(true)
	if err := SchedulerTick(ctx, deps); err != nil {
		t.Fatal(err)
	}
	jobs, _, err = queue.List(ctx, bridge.Filter{Kind: bridge.KindPodcastPoll})
	if err != nil || len(jobs) != 1 || jobs[0].Priority != -10 || jobs[0].RequestedBy != nil {
		t.Fatalf("scheduled %+v %v", jobs, err)
	}
	// Marked as the scheduler's, which only its failures count toward the
	// failing-feed notice (server#403).
	var p bridge.PollParams
	if err := json.Unmarshal(jobs[0].Params, &p); err != nil || !p.Scheduled || p.ShowID != f.ShowID {
		t.Fatalf("scheduled params %s %v", jobs[0].Params, err)
	}
	if err := SchedulerTick(ctx, deps); err != nil {
		t.Fatal(err)
	}
	claim, err := queue.ClaimFor(ctx, 1, nil, 0)
	if err != nil || claim == nil {
		t.Fatalf("claim %+v %v", claim, err)
	}
	done := bridge.StateDone
	_, err = queue.UpdateHeld(ctx, claim.ID, bridge.Update{Attempt: claim.Attempts, State: &done, Result: json.RawMessage(`{"status":200,"etag":"v1","next_poll_seconds":1}`)})
	if err != nil {
		t.Fatal(err)
	}
	// Ended after a tick's sweep but not folded yet: still the show's poll in
	// hand, so the same tick queues no second one for it.
	if due, err := cat.DuePodcastPolls(ctx, 10); err != nil || len(due) != 0 {
		t.Fatalf("an unfolded poll left the show due %+v %v", due, err)
	}
	// The sweep folds the outcome and the following tick cannot requeue it.
	if err := SchedulerTick(ctx, deps); err != nil {
		t.Fatal(err)
	}
	show, err = cat.PodcastShow(ctx, lib.ID, "Example Show", 1)
	if err != nil || show.Status.NextCheck == nil || *show.Status.NextCheck != "2026-10-20T12:45:00Z" {
		t.Fatalf("fold clamp %+v %v", show, err)
	}
	if err := cat.UnfollowPodcast(ctx, 1, lib.ID, "Example Show", nil); err != nil {
		t.Fatal(err)
	}
	if err := SchedulerTick(ctx, deps); err != nil {
		t.Fatal(err)
	}
	show, _ = cat.PodcastShow(ctx, lib.ID, "Example Show", 1)
	if show.Following {
		t.Fatal("recovery sweep followed again")
	}
}

// One show whose poll can't be queued must not hold back the shows due after
// it (it comes first again on every tick).
func TestSchedulerPassesOverAFailingShow(t *testing.T) {
	ctx := context.Background()
	db := storetest.Open(t)
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	cat := catalog.New(db, func() time.Time { return now })
	queue := bridge.New(db, func() time.Time { return now })
	if _, err := db.ExecContext(ctx, `INSERT INTO users(id,username,password_hash,role,created_at,updated_at) VALUES(1,'admin','','admin','t','t'); INSERT INTO tokens(id,user_id,token_hash,kind,created_at) VALUES(1,1,'hash','bridge','t'); INSERT INTO bridge_status(id,paired_at,paired_by) VALUES(1,'t',1)`); err != nil {
		t.Fatal(err)
	}
	lib, err := cat.CreateLibrary(ctx, catalog.Library{Name: "Podcasts", Root: t.TempDir(), Kind: catalog.KindPodcasts})
	if err != nil {
		t.Fatal(err)
	}
	for _, show := range []string{"A Show", "B Show"} {
		// The fixture's episodes name another show, so these index none.
		f, err := feed.ReadFile("testdata", "testdata/feed-v1.json", show, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cat.IndexPodcastShow(ctx, lib.ID, show, "s", "", "", f, nil, false, false); err != nil {
			t.Fatal(err)
		}
		if err := cat.FollowPodcast(ctx, 1, lib.ID, show, f.ShowID); err != nil {
			t.Fatal(err)
		}
	}
	// "A Show" is due first and holds a validator no poll may carry.
	if _, err := db.ExecContext(ctx, `INSERT INTO podcast_feed_state(library_id,show_path,show_id,etag,next_poll_at) VALUES(?1,'A Show','a1b2c3d4e5f60718',?2,'2026-10-20T11:00:00Z'),(?1,'B Show','a1b2c3d4e5f60718','','2026-10-20T11:30:00Z')`, lib.ID, strings.Repeat("x", 600)); err != nil {
		t.Fatal(err)
	}
	if err := queue.SaveHeartbeat(ctx, 1, bridge.Status{Version: "0.9.0", Kinds: []string{bridge.KindPodcastPoll}, Libraries: []bridge.LibraryStatus{{LibraryID: lib.ID, MountPath: "/podcasts", Mapped: true, Writable: true}}}); err != nil {
		t.Fatal(err)
	}
	deps := modules.Deps{Log: slog.Default(), Catalog: cat, Bridge: queue}
	if err := SchedulerTick(ctx, deps); err == nil || !strings.Contains(err.Error(), `"A Show"`) {
		t.Fatalf("refused poll not reported: %v", err)
	}
	jobs, _, err := queue.List(ctx, bridge.Filter{Kind: bridge.KindPodcastPoll})
	if err != nil || len(jobs) != 1 || jobs[0].Path == nil || *jobs[0].Path != "B Show" {
		t.Fatalf("polls %+v %v", jobs, err)
	}
}

// While the Bridge reports its internet down, one canary poll, the first
// bridge.FirstCanaryAfter into the outage and then at most every
// bridge.CanaryEvery, checks the feed checked longest ago: one the network
// fails is charged nothing, one that reaches its feed lifts the pause. A
// Bridge that doesn't report its internet never sees one.
func TestSchedulerCanaryDuringAnInternetOutage(t *testing.T) {
	ctx := context.Background()
	db := storetest.Open(t)
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	cat := catalog.New(db, func() time.Time { return now })
	queue := bridge.New(db, func() time.Time { return now })
	if _, err := db.ExecContext(ctx, `INSERT INTO users(id,username,password_hash,role,created_at,updated_at) VALUES(1,'admin','','admin','t','t'); INSERT INTO tokens(id,user_id,token_hash,kind,created_at) VALUES(1,1,'hash','bridge','t'); INSERT INTO bridge_status(id,paired_at,paired_by) VALUES(1,'t',1)`); err != nil {
		t.Fatal(err)
	}
	lib, err := cat.CreateLibrary(ctx, catalog.Library{Name: "Podcasts", Root: t.TempDir(), Kind: catalog.KindPodcasts})
	if err != nil {
		t.Fatal(err)
	}
	var showID string
	for _, show := range []string{"A Show", "B Show", "C Show"} {
		f, err := feed.ReadFile("testdata", "testdata/feed-v1.json", show, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cat.IndexPodcastShow(ctx, lib.ID, show, "s", "", "", f, nil, false, false); err != nil {
			t.Fatal(err)
		}
		if err := cat.FollowPodcast(ctx, 1, lib.ID, show, f.ShowID); err != nil {
			t.Fatal(err)
		}
		showID = f.ShowID
	}
	// A show never checked, in a library the Bridge doesn't map: no canary
	// can check it, and it would otherwise come first for good.
	other, err := cat.CreateLibrary(ctx, catalog.Library{Name: "Elsewhere", Root: t.TempDir(), Kind: catalog.KindPodcasts})
	if err != nil {
		t.Fatal(err)
	}
	f, err := feed.ReadFile("testdata", "testdata/feed-v1.json", "Z Show", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cat.IndexPodcastShow(ctx, other.ID, "Z Show", "s", "", "", f, nil, false, false); err != nil {
		t.Fatal(err)
	}
	if err := cat.FollowPodcast(ctx, 1, other.ID, "Z Show", f.ShowID); err != nil {
		t.Fatal(err)
	}
	// None is due; "C Show" was checked longest ago but has ended, so "B
	// Show" is the oldest a canary may check.
	if _, err := db.ExecContext(ctx, `INSERT INTO podcast_feed_state(library_id,show_path,show_id,last_checked_at,next_poll_at,error_code) VALUES
		(?1,'A Show',?2,'2026-10-20T10:00:00Z','2026-10-22T00:00:00Z',''),(?1,'B Show',?2,'2026-10-20T09:00:00Z','2026-10-22T00:00:00Z',''),
		(?1,'C Show',?2,'2026-10-20T08:00:00Z',NULL,'gone')`, lib.ID, showID); err != nil {
		t.Fatal(err)
	}
	deps := modules.Deps{Log: slog.Default(), Catalog: cat, Bridge: queue}
	var internet *bool
	tick := func(after time.Duration) []bridge.Job {
		t.Helper()
		now = now.Add(after)
		if err := queue.SaveHeartbeat(ctx, 1, bridge.Status{InternetReachable: internet, Version: "0.9.0", Kinds: []string{bridge.KindPodcastPoll}, Libraries: []bridge.LibraryStatus{{LibraryID: lib.ID, MountPath: "/podcasts", Mapped: true, Writable: true}}}); err != nil {
			t.Fatal(err)
		}
		if err := SchedulerTick(ctx, deps); err != nil {
			t.Fatal(err)
		}
		jobs, _, err := queue.List(ctx, bridge.Filter{Kind: bridge.KindPodcastPoll})
		if err != nil {
			t.Fatal(err)
		}
		return jobs
	}
	canary := func(j bridge.Job, show string, want bool) {
		t.Helper()
		var p bridge.PollParams
		if err := json.Unmarshal(j.Params, &p); err != nil || j.Path == nil || *j.Path != show || !p.Scheduled || p.Canary != want {
			t.Fatalf("poll %v %s, %v; want %q canary %t", j.Path, j.Params, err, show, want)
		}
	}
	finish := func(state, result string) {
		t.Helper()
		claim, err := queue.ClaimFor(ctx, 1, nil, 0)
		if err != nil || claim == nil {
			t.Fatalf("claim %+v %v", claim, err)
		}
		if _, err := queue.UpdateHeld(ctx, claim.ID, bridge.Update{Attempt: claim.Attempts, State: &state, Result: json.RawMessage(result)}); err != nil {
			t.Fatal(err)
		}
	}
	// An older Bridge: no field, no canary, however long.
	if jobs := tick(time.Hour); len(jobs) != 0 {
		t.Fatalf("polls without the field: %+v", jobs)
	}
	internet = new(false)
	if jobs := tick(0); len(jobs) != 0 {
		t.Fatalf("polls as the outage began: %+v", jobs)
	}
	if jobs := tick(bridge.FirstCanaryAfter - time.Minute); len(jobs) != 0 {
		t.Fatalf("canary before %v: %+v", bridge.FirstCanaryAfter, jobs)
	}
	jobs := tick(time.Minute)
	if len(jobs) != 1 {
		t.Fatalf("canary after %v: %+v", bridge.FirstCanaryAfter, jobs)
	}
	canary(jobs[0], "B Show", true)
	// One at a time, however long it takes.
	if jobs := tick(bridge.CanaryEvery); len(jobs) != 1 {
		t.Fatalf("second canary while one is open: %+v", jobs)
	}
	finish(bridge.StateFailed, `{"code":"dns"}`)
	if jobs := tick(time.Minute); len(jobs) != 1 {
		t.Fatalf("canary within %v of the last: %+v", bridge.CanaryEvery, jobs)
	}
	var failures, feedFailures, network int
	var code string
	if err := db.QueryRowContext(ctx, `SELECT failures,feed_failures,feed_network_failures,error_code FROM podcast_feed_state WHERE library_id=? AND show_path='B Show'`, lib.ID).Scan(&failures, &feedFailures, &network, &code); err != nil || failures+feedFailures+network != 0 || code != "dns" {
		t.Fatalf("canary's network failure charged: %d %d %d %q %v", failures, feedFailures, network, code, err)
	}
	// Its check moved "B Show" behind "A Show", which the next canary takes.
	jobs = tick(bridge.CanaryEvery)
	if len(jobs) != 2 {
		t.Fatalf("next canary: %+v", jobs)
	}
	canary(jobs[0], "A Show", true)
	finish(bridge.StateDone, `{"status":200,"etag":"v2","next_poll_seconds":3600}`)
	// The pause lifts though the Bridge still says `false`: due polls resume.
	if _, err := db.ExecContext(ctx, `UPDATE podcast_feed_state SET next_poll_at='2026-10-20T00:00:00Z' WHERE library_id=? AND show_path='B Show'`, lib.ID); err != nil {
		t.Fatal(err)
	}
	jobs = tick(time.Minute)
	if len(jobs) != 3 {
		t.Fatalf("polls after the canary lifted the outage: %+v", jobs)
	}
	canary(jobs[0], "B Show", false)
	// Its network failure, the Bridge still saying `false`, ends the lift: a
	// due feed waits for the new outage's canary. The failure is the fold's
	// to judge (the canary reached "A Show" since "B Show"'s last check), so
	// a dead feed is charged one step and backed off, never left due to end
	// every later lift (server#640).
	finish(bridge.StateFailed, `{"code":"dns"}`)
	if _, err := db.ExecContext(ctx, `UPDATE podcast_feed_state SET next_poll_at='2026-10-20T00:00:00Z' WHERE library_id=? AND show_path='A Show'`, lib.ID); err != nil {
		t.Fatal(err)
	}
	if jobs := tick(time.Minute); len(jobs) != 3 {
		t.Fatalf("polls after a network failure ended the lift: %+v", jobs)
	}
	var due string
	if err := db.QueryRowContext(ctx, `SELECT failures,feed_failures,feed_network_failures,next_poll_at FROM podcast_feed_state WHERE library_id=? AND show_path='B Show'`, lib.ID).Scan(&failures, &feedFailures, &network, &due); err != nil ||
		failures != 1 || feedFailures != 1 || network != 1 || due <= now.Format(time.RFC3339) {
		t.Fatalf("the failure that ended the lift: %d %d %d due %s, %v; want charged one step and backed off", failures, feedFailures, network, due, err)
	}
	// A feed whose last check the network failed waits behind one that
	// answered, though checked longest ago (a dead feed backed off a day):
	// a canary on it would keep the outage and let its notice out.
	if _, err := db.ExecContext(ctx, `UPDATE podcast_feed_state SET last_checked_at='2026-10-19T00:00:00Z' WHERE library_id=? AND show_path='B Show'`, lib.ID); err != nil {
		t.Fatal(err)
	}
	jobs = tick(bridge.FirstCanaryAfter)
	if len(jobs) != 4 {
		t.Fatalf("the new outage's canary: %+v", jobs)
	}
	canary(jobs[0], "A Show", true)
}
