package bridge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func podcastQueue(t *testing.T) *testQueue {
	t.Helper()
	q := newTestQueue(t)
	ctx := context.Background()
	if _, err := q.db.ExecContext(ctx, `UPDATE libraries SET kind='podcasts' WHERE id=?`, q.lib); err != nil {
		t.Fatal(err)
	}
	st := Status{Version: "0.9.0", Kinds: []string{KindPodcastSubscribe, KindPodcastPoll}, Libraries: []LibraryStatus{{LibraryID: q.lib, MountPath: "/podcasts", Mapped: true, Writable: true}}}
	if err := q.SaveHeartbeat(ctx, q.token, st); err != nil {
		t.Fatal(err)
	}
	return q
}
func TestPrivateSubscribeLifecycle(t *testing.T) {
	q := podcastQueue(t)
	ctx := context.Background()
	secret := "https://example.com/private?auth=SECRET123"
	j, created, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, secret, true, "")
	if err != nil || !created {
		t.Fatalf("enqueue %+v %t %v", j, created, err)
	}
	var raw, key string
	if err := q.db.QueryRowContext(ctx, `SELECT params,dedupe_key FROM bridge_jobs WHERE id=?`, j.ID).Scan(&raw, &key); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, "SECRET123") || !strings.HasSuffix(key, "|"+fmt.Sprint(q.admin)) {
		t.Fatalf("stored %s %s", raw, key)
	}
	again, created, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, secret, true, "")
	if err != nil || created || again.ID != j.ID {
		t.Fatalf("dedupe %+v %t %v", again, created, err)
	}
	claimed, err := q.ClaimFor(ctx, q.token, nil, 0)
	if err != nil || claimed == nil || !strings.Contains(string(claimed.Params), "SECRET123") {
		t.Fatalf("claim %+v %v", claimed, err)
	}
	ended := 0
	q.OnEnded = func(context.Context, Job) { ended++ }
	state := StateFailed
	msg := "failed to get " + secret
	out, err := q.UpdateHeld(ctx, j.ID, Update{Attempt: claimed.Attempts, State: &state, Error: &msg, Result: json.RawMessage(`{"code":"http_401","message":"failed ` + secret + `"}`), Progress: json.RawMessage(`{"message":"` + secret + `"}`)})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(out)
	if strings.Contains(string(b), "SECRET123") || ended != 1 || out.Notable(StateRunning, "") {
		t.Fatalf("ended %s count=%d", b, ended)
	}
	if len(q.privateURLs) != 0 {
		t.Fatal("secret not released")
	}
	j, _, err = q.EnqueueSubscribe(ctx, q.lib, q.admin, secret, true, "")
	if err != nil {
		t.Fatal(err)
	}
	restarted := New(q.db, func() time.Time { return *q.now })
	if err := restarted.ExpirePrivateRequests(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := restarted.Job(ctx, j.ID)
	if err != nil || got.State != StateFailed || !strings.Contains(string(got.Result), "request_expired") {
		t.Fatalf("restart %+v %v", got, err)
	}
}
func TestSubscribeBoundAndKindGuards(t *testing.T) {
	q := podcastQueue(t)
	ctx := context.Background()
	for i := range 5 {
		if _, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, fmt.Sprintf("https://example.com/%d", i), false, ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, "https://example.com/extra", false, ""); !errors.Is(err, ErrTooManyRequests) {
		t.Fatalf("bound %v", err)
	}
	if _, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, "https://example.com/0", false, ""); err != nil {
		t.Fatalf("idempotent at cap %v", err)
	}
	if _, _, err := q.Enqueue(ctx, NewJob{Kind: KindDescribe, LibraryID: &q.lib, Path: ptr("Show"), RequestedBy: q.admin}); !errors.Is(err, ErrNotBookLibrary) {
		t.Fatalf("book guard %v", err)
	}
	for _, bad := range []string{".hidden", "Show/episode.mp3", "../Show", ""} {
		if _, _, err := q.Enqueue(ctx, NewJob{Kind: KindPodcastPoll, LibraryID: &q.lib, Path: &bad, Params: json.RawMessage(`{}`)}); err == nil {
			t.Fatalf("show path accepted %q", bad)
		}
	}
	if _, err := q.db.ExecContext(ctx, `UPDATE libraries SET kind='books' WHERE id=?`, q.lib); err != nil {
		t.Fatal(err)
	}
	if _, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, "https://example.com/new", false, ""); !errors.Is(err, ErrNotPodcastLibrary) {
		t.Fatalf("podcast guard %v", err)
	}
}

// A podcast job a claim handed out carries on with the Podcasts module off:
// only a queued one is held.
func TestClaimedPodcastJobCarriesOnWithTheModuleOff(t *testing.T) {
	q := podcastQueue(t)
	ctx := context.Background()
	j, _, err := q.Enqueue(ctx, NewJob{Kind: KindPodcastPoll, LibraryID: &q.lib, Path: ptr("Show"), Params: json.RawMessage(`{}`), RequestedBy: q.admin})
	if err != nil {
		t.Fatal(err)
	}
	if claimed, err := q.ClaimFor(ctx, q.token, nil, 0); err != nil || claimed == nil || claimed.ID != j.ID {
		t.Fatalf("claim %v %v", claimed, err)
	}
	q.ModuleOn = func(string) bool { return false }
	got, err := q.UpdateHeld(ctx, j.ID, Update{Attempt: 1, State: ptr(StateRunning)})
	if err != nil || got.CancelRequested || got.Error != "" || got.State != StateRunning {
		t.Fatalf("module off: %+v, %v; want working on", got, err)
	}
	if got, err = q.UpdateHeld(ctx, j.ID, Update{Attempt: 1, State: ptr(StateDone)}); err != nil || got.State != StateDone {
		t.Fatalf("its end = %+v, %v; want done", got, err)
	}
}

func TestPodcastEndedAndPollPruning(t *testing.T) {
	q := podcastQueue(t)
	ctx := context.Background()
	n := 0
	q.OnEnded = func(context.Context, Job) { n++ }
	for i := range 5 {
		j, _, err := q.Enqueue(ctx, NewJob{Kind: KindPodcastPoll, LibraryID: &q.lib, Path: ptr("Show"), Params: json.RawMessage(`{}`), RequestedBy: q.admin})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if _, err := q.Cancel(ctx, j.ID); err != nil {
				t.Fatal(err)
			}
			continue
		}
		claimed, err := q.ClaimFor(ctx, q.token, nil, 0)
		if err != nil || claimed == nil {
			t.Fatalf("claim %v %v", claimed, err)
		}
		if i == 1 {
			q.advance(Lease + time.Second)
			if _, err := q.Cancel(ctx, j.ID); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if _, err := q.UpdateHeld(ctx, j.ID, Update{Attempt: claimed.Attempts, State: ptr(StateDone)}); err != nil {
			t.Fatal(err)
		}
	}
	if n != 5 {
		t.Fatalf("ended callbacks %d", n)
	}
	var count int
	if err := q.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM bridge_jobs WHERE kind='podcast.poll'`).Scan(&count); err != nil || count > 2 {
		t.Fatalf("poll history %d %v", count, err)
	}
	jobs, _, err := q.List(ctx, Filter{})
	if err != nil || len(jobs) != 0 {
		t.Fatalf("default listing %+v %v", jobs, err)
	}
	jobs, _, err = q.List(ctx, Filter{Kind: KindPodcastPoll})
	if err != nil || len(jobs) == 0 {
		t.Fatalf("poll listing %+v %v", jobs, err)
	}
}

func TestPrivateLeaseAfterRestartExpiresBeforeClaim(t *testing.T) {
	q := podcastQueue(t)
	ctx := context.Background()
	j, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, "https://example.com/rss?secret=SECRET123", true, "")
	if err != nil {
		t.Fatal(err)
	}
	if claim, err := q.ClaimFor(ctx, q.token, nil, 0); err != nil || claim == nil {
		t.Fatalf("initial claim %+v %v", claim, err)
	}
	restarted := New(q.db, func() time.Time { return *q.now })
	q.advance(Lease + time.Second)
	claim, err := restarted.ClaimFor(ctx, q.token, nil, 0)
	if err != nil || claim != nil {
		t.Fatalf("restarted claim %+v %v", claim, err)
	}
	got, err := restarted.Job(ctx, j.ID)
	if err != nil || got.State != StateFailed || !strings.Contains(string(got.Result), "request_expired") {
		t.Fatalf("expired %+v %v", got, err)
	}
}

// A URL in a podcast job's text is redacted whole: a quote or angle bracket in
// it doesn't end the match early and leave part of a secret behind.
func TestRedactPodcastTextWholeURL(t *testing.T) {
	for _, s := range []string{
		`failed https://host/feed?token=abc"SECRET`,
		`failed https://user:pa"SECRET@host/feed`,
		`failed https://host/members/abc<SECRET>/feed.xml`,
	} {
		if got := redactPodcastText(s); strings.Contains(got, "SECRET") {
			t.Errorf("%s -> %s", s, got)
		}
	}
}

// An open request is adopted only with the same privacy: a public request
// never rides a private job (nor the reverse), and the private URL in memory is
// never attached to a public job. Same-privacy adoption still works at the
// open cap.
func TestSubscribePrivacyConflict(t *testing.T) {
	q := podcastQueue(t)
	ctx := context.Background()
	public := "https://example.com/feed.xml"
	pub, created, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, public, false, "")
	if err != nil || !created {
		t.Fatal(err)
	}
	if _, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, public, true, ""); !errors.Is(err, ErrPrivacyConflict) {
		t.Fatalf("private onto public = %v", err)
	}
	q.secretMu.Lock()
	if q.privateURLs[pub.ID] != "" {
		t.Fatal("a private URL was attached to a public job")
	}
	q.secretMu.Unlock()
	// A member feed that looks public, followed as private.
	secret := "https://example.com/members.xml"
	priv, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, secret, true, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, secret, false, ""); !errors.Is(err, ErrPrivacyConflict) {
		t.Fatalf("public onto private = %v", err)
	}
	// Fill the open cap, then the same requests still adopt.
	for i := range 3 {
		if _, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, fmt.Sprintf("https://example.com/%d.xml", i), false, ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, "https://example.com/sixth.xml", false, ""); !errors.Is(err, ErrTooManyRequests) {
		t.Fatalf("cap = %v", err)
	}
	if j, created, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, public, false, ""); err != nil || created || j.ID != pub.ID {
		t.Fatalf("public adoption at cap = %v", err)
	}
	if j, created, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, secret, true, ""); err != nil || created || j.ID != priv.ID {
		t.Fatalf("private adoption at cap = %v", err)
	}
}

// An adopt-only subscribe returns the open request or ErrNoNewRequest, and
// queues nothing either way; with nothing open it never waits for the
// subscribe lock (server#219).
func TestSubscribeAdoptOnly(t *testing.T) {
	q := podcastQueue(t)
	ctx := context.Background()
	q.secretFlowMu.Lock()
	refused := make(chan error, 1)
	go func() {
		_, _, err := q.Subscribe(ctx, SubscribeRequest{LibraryID: q.lib, User: q.admin, FeedURL: "https://example.com/a.xml", AdoptOnly: true})
		refused <- err
	}()
	select {
	case err := <-refused:
		if !errors.Is(err, ErrNoNewRequest) {
			t.Fatalf("nothing open = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("an adopt-only subscribe with nothing open waited for the subscribe lock")
	}
	q.secretFlowMu.Unlock()
	var n int
	if err := q.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM bridge_jobs`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("queued %d %v", n, err)
	}
	j, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, "https://example.com/a.xml", false, "")
	if err != nil {
		t.Fatal(err)
	}
	got, created, err := q.Subscribe(ctx, SubscribeRequest{LibraryID: q.lib, User: q.admin, FeedURL: "https://example.com/a.xml", AdoptOnly: true})
	if err != nil || created || got.ID != j.ID {
		t.Fatalf("adopt = %v", err)
	}
}

// RecentSubscribeFailure is the person's LAST request for the feed in the
// library, only while it failed within the window and only when the failure
// was the feed's (never an expired private request, a lost lease or an
// unwritable library).
func TestRecentSubscribeFailure(t *testing.T) {
	t.Parallel()
	q := podcastQueue(t)
	ctx := context.Background()
	feedURL := "https://example.com/dead.xml"
	none := func(what, feedURL string, lib int64) {
		t.Helper()
		if got, err := q.RecentSubscribeFailure(ctx, lib, q.admin, feedURL, time.Hour); err != nil || got != nil {
			t.Fatalf("%s = %+v %v", what, got, err)
		}
	}
	none("no request", feedURL, q.lib)
	fail := func(id int64, code string) {
		t.Helper()
		claimed, err := q.ClaimFor(ctx, q.token, nil, 0)
		if err != nil || claimed == nil || claimed.ID != id {
			t.Fatalf("claim %+v %v", claimed, err)
		}
		state, msg := StateFailed, "failed"
		if _, err := q.UpdateHeld(ctx, id, Update{Attempt: claimed.Attempts, State: &state, Error: &msg, Result: json.RawMessage(`{"code":"` + code + `","message":"failed"}`)}); err != nil {
			t.Fatal(err)
		}
	}
	j, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, feedURL, false, "")
	if err != nil {
		t.Fatal(err)
	}
	none("open request", feedURL, q.lib)
	fail(j.ID, "not_a_feed")
	got, err := q.RecentSubscribeFailure(ctx, q.lib, q.admin, feedURL, time.Hour)
	if err != nil || got == nil || got.ID != j.ID {
		t.Fatalf("failed request = %+v %v", got, err)
	}
	none("another feed's failure", "https://example.com/other.xml", q.lib)
	none("another library's failure", feedURL, q.lib+1)
	q.advance(time.Hour + time.Second)
	none("a failure past the window", feedURL, q.lib)
	// A retry that is open again hides the older failure.
	again, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, feedURL, false, "")
	if err != nil || again.ID == j.ID {
		t.Fatalf("retry %+v %v", again, err)
	}
	fail(again.ID, "not_a_feed")
	if got, err := q.RecentSubscribeFailure(ctx, q.lib, q.admin, feedURL, time.Hour); err != nil || got == nil || got.ID != again.ID {
		t.Fatalf("latest failure = %+v %v", got, err)
	}
	// A failure on the Bridge's or the library's side is not the feed's.
	unwritable := "https://example.com/unwritable.xml"
	u, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, unwritable, false, "")
	if err != nil {
		t.Fatal(err)
	}
	fail(u.ID, "library_not_writable")
	none("an unwritable library", unwritable, q.lib)
	lost := "https://example.com/lost.xml"
	l, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, lost, false, "")
	if err != nil {
		t.Fatal(err)
	}
	for range MaxAttempts {
		if claimed, err := q.ClaimFor(ctx, q.token, nil, 0); err != nil || claimed == nil || claimed.ID != l.ID {
			t.Fatalf("claim %+v %v", claimed, err)
		}
		q.advance(Lease + time.Second)
	}
	none("a Bridge that stopped reporting", lost, q.lib)
	if got, err := q.Job(ctx, l.ID); err != nil || got.State != StateFailed {
		t.Fatalf("lost job %+v %v", got, err)
	}
	// An expired private request is not the feed's failure.
	secret := "https://example.com/private?auth=SECRET123"
	p, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, secret, true, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := New(q.db, func() time.Time { return *q.now }).ExpirePrivateRequests(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := q.Job(ctx, p.ID); err != nil || got.State != StateFailed {
		t.Fatalf("expired %+v %v", got, err)
	}
	none("expired private request", secret, q.lib)
	// A failure reported once the request was asked to stop is stored
	// cancelled and still counts, by its result's code.
	ends := func(feedURL, state, code string) int64 {
		t.Helper()
		j, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, feedURL, false, "")
		if err != nil {
			t.Fatal(err)
		}
		claimed, err := q.ClaimFor(ctx, q.token, nil, 0)
		if err != nil || claimed == nil || claimed.ID != j.ID {
			t.Fatalf("claim %+v %v", claimed, err)
		}
		if _, err := q.Cancel(ctx, j.ID); err != nil {
			t.Fatal(err)
		}
		got, err := q.UpdateHeld(ctx, j.ID, Update{Attempt: claimed.Attempts, State: &state, Error: ptr("ended"), Result: json.RawMessage(`{"code":"` + code + `","message":"ended"}`)})
		if err != nil || got.State != StateCancelled {
			t.Fatalf("%s after a cancel = %+v %v, want cancelled", state, got, err)
		}
		return j.ID
	}
	gone := "https://example.com/gone.xml"
	id := ends(gone, StateFailed, "gone")
	if got, err := q.RecentSubscribeFailure(ctx, q.lib, q.admin, gone, time.Hour); err != nil || got == nil || got.ID != id {
		t.Fatalf("a failure stored cancelled = %+v %v, want job %d", got, err, id)
	}
	// A request the Bridge stopped names the stop's own code: no failure.
	stopped := "https://example.com/stopped.xml"
	ends(stopped, StateCancelled, "timeout")
	none("a stopped request", stopped, q.lib)
	lostStop := "https://example.com/lost-stop.xml"
	ends(lostStop, StateFailed, "bridge_lost")
	none("a failure that may be the stop", lostStop, q.lib)
}

// An adopt-only request (an OPML row past its new-request budget) starts no
// job over a stopping one either: it is refused, and the stopping job is left
// to stop (the refusal undoes its end).
func TestSubscribeAdoptOnlyLeavesAStoppingRequest(t *testing.T) {
	t.Parallel()
	q := podcastQueue(t)
	ctx := context.Background()
	feedURL := "https://example.com/feed.xml"
	j, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, feedURL, false, "")
	if err != nil {
		t.Fatal(err)
	}
	if claimed, err := q.ClaimFor(ctx, q.token, nil, 0); err != nil || claimed == nil || claimed.ID != j.ID {
		t.Fatalf("claim %+v %v", claimed, err)
	}
	if _, err := q.Cancel(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := q.Subscribe(ctx, SubscribeRequest{LibraryID: q.lib, User: q.admin, FeedURL: feedURL, AdoptOnly: true}); !errors.Is(err, ErrNoNewRequest) {
		t.Fatalf("adopt-only over a stopping request = %v, want ErrNoNewRequest", err)
	}
	if got, err := q.Job(ctx, j.ID); err != nil || got.State != StateClaimed || !got.CancelRequested {
		t.Fatalf("the stopping request = %+v %v, want it still stopping", got, err)
	}
	again, created, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, feedURL, false, "")
	if err != nil || !created || again.ID == j.ID {
		t.Fatalf("a new request over it = %+v %v %v, want a new job", again, created, err)
	}
	if got, err := q.Job(ctx, j.ID); err != nil || got.State != StateCancelled {
		t.Fatalf("the stopped request = %+v %v, want cancelled", got, err)
	}
}

// R-13: deleting a library cascades its jobs away; PruneSecrets then drops the
// private URLs held for them and keeps every other library's.
func TestPruneSecretsAfterLibraryDelete(t *testing.T) {
	t.Parallel()
	q := podcastQueue(t)
	ctx := context.Background()
	res, err := q.db.ExecContext(ctx, `INSERT INTO libraries(name, root, kind, created_at) VALUES('Other', '/other', 'podcasts', 't')`)
	if err != nil {
		t.Fatal(err)
	}
	other, _ := res.LastInsertId()
	st := Status{Version: "0.9.0", Kinds: []string{KindPodcastSubscribe}, Libraries: []LibraryStatus{{LibraryID: q.lib, MountPath: "/podcasts", Mapped: true, Writable: true}, {LibraryID: other, MountPath: "/other", Mapped: true, Writable: true}}}
	if err := q.SaveHeartbeat(ctx, q.token, st); err != nil {
		t.Fatal(err)
	}
	gone, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, "https://example.com/a?auth=SECRET_GONE", true, "")
	if err != nil {
		t.Fatal(err)
	}
	kept, _, err := q.EnqueueSubscribe(ctx, other, q.admin, "https://example.com/b?auth=SECRET_KEPT", true, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.PruneSecrets(ctx); err != nil || len(q.privateURLs) != 2 {
		t.Fatalf("nothing deleted yet: %d %v", len(q.privateURLs), err)
	}
	if _, err := q.db.ExecContext(ctx, `DELETE FROM libraries WHERE id=?`, q.lib); err != nil {
		t.Fatal(err)
	}
	// The delete has committed: a request that ended meanwhile (its client
	// went, its deadline passed) still prunes.
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if err := q.PruneSecrets(ended); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.privateURLs[gone.ID]; ok {
		t.Fatal("a deleted library's private URL is still held")
	}
	if q.privateURLs[kept.ID] == "" {
		t.Fatal("another library's private URL was dropped")
	}
	// A URL held for a request that already ended (Subscribe adopting it as it
	// ended) is dropped too.
	if _, err := q.Cancel(ctx, kept.ID); err != nil {
		t.Fatal(err)
	}
	q.privateURLs[kept.ID] = "https://example.com/b?auth=SECRET_KEPT"
	if err := q.PruneSecrets(ctx); err != nil || len(q.privateURLs) != 0 {
		t.Fatalf("an ended request's URL: %d %v", len(q.privateURLs), err)
	}

	// A request that ends between its commit and the URL being stored (its
	// reportEnded found nothing to drop) is let go by Subscribe itself, with no
	// PruneSecrets (server#200).
	q.beforeSecretHeld = func(j *Job) {
		if _, err := q.Cancel(ctx, j.ID); err != nil {
			t.Error(err)
		}
	}
	raced, _, err := q.EnqueueSubscribe(ctx, other, q.admin, "https://example.com/c?auth=SECRET_RACED", true, "")
	q.beforeSecretHeld = nil
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := q.privateURLs[raced.ID]; ok {
		t.Fatal("the URL of a request that ended while it was being queued is still held")
	}
	// Allowed: one that stays open keeps its URL for the claim.
	open, _, err := q.EnqueueSubscribe(ctx, other, q.admin, "https://example.com/d?auth=SECRET_OPEN", true, "")
	if err != nil || q.privateURLs[open.ID] == "" {
		t.Fatalf("an open request's URL: %q %v", q.privateURLs[open.ID], err)
	}
}

// FeedFailure counts the feed's own failures only: an offline Bridge, a library
// it can't write or a lost private URL say nothing about the feed.
func TestFeedFailure(t *testing.T) {
	for _, code := range []string{"timeout", "dns", "http_500", "gone", "not_a_feed", "tls"} {
		if !FeedFailure(code) {
			t.Errorf("%s is not counted as the feed's failure", code)
		}
	}
	for _, code := range []string{"", "bridge_lost", "request_expired", "library_not_writable", "write_failed", "feed_secret_missing", "identity_changed", "not_podcast_library"} {
		if FeedFailure(code) {
			t.Errorf("%q is counted as the feed's failure", code)
		}
	}
}

// NetworkFailure is the Bridge not reaching the feed at all, each one also a
// feed failure; the feed's answer and its address are not network-class.
func TestNetworkFailure(t *testing.T) {
	for _, code := range []string{"dns", "network", "timeout", "tls"} {
		if !NetworkFailure(code) || !FeedFailure(code) {
			t.Errorf("%s is not a network-class feed failure", code)
		}
	}
	for _, code := range []string{"", "http_500", "http_503", "gone", "not_a_feed", "blocked_address", "bridge_lost", "feed_secret_missing"} {
		if NetworkFailure(code) {
			t.Errorf("%q is counted as network-class", code)
		}
	}
	if want := "('" + strings.Join(networkFailures, "', '") + "')"; NetworkFailuresSQL != want {
		t.Errorf("NetworkFailuresSQL = %s; want %s", NetworkFailuresSQL, want)
	}
}

// FeedAnswered is the Bridge having reached the feed's host: its answer, not a
// network-class failure, an address refused before any connection, or a
// failure that isn't the feed's.
func TestFeedAnswered(t *testing.T) {
	for _, code := range []string{"http_500", "http_404", "gone", "not_a_feed", "not_a_podcast", "too_large", "redirect_loop", "http_310"} {
		if !FeedAnswered(code) {
			t.Errorf("%s is not counted as an answer", code)
		}
	}
	for _, code := range []string{"", "dns", "network", "timeout", "tls", "invalid_feed_url", "blocked_address", "bridge_lost", "write_failed", "feed_secret_missing"} {
		if FeedAnswered(code) {
			t.Errorf("%q is counted as an answer", code)
		}
	}
}

// PodcastFailed counts a cancelled job only by the feed's own answer: a cancel
// can end a fetch as a timeout or, on a v0.6.0 Bridge, as network
// (BR-CANCEL-RACE), so no network-class or Bridge-side code counts then. A job
// stored failed counts whatever its code, network too.
func TestPodcastFailed(t *testing.T) {
	job := func(state, code string) Job {
		return Job{State: state, Result: json.RawMessage(`{"code":"` + code + `"}`)}
	}
	for _, code := range []string{"gone", "http_404", "http_503", "http_310", "redirect_loop", "invalid_feed_url", "blocked_address", "not_a_feed", "not_a_podcast", "too_large", "episode_not_found", "enclosure_missing", "invalid_audio", "unsupported_encoding"} {
		if !PodcastFailed(job(StateCancelled, code)) {
			t.Errorf("a cancelled job with %s is not counted", code)
		}
	}
	for _, code := range []string{"", "network", "timeout", "dns", "tls", "bridge_lost", "write_failed", "library_not_writable", "identity_changed", "feed_secret_missing", "http_99", "http_600"} {
		if PodcastFailed(job(StateCancelled, code)) {
			t.Errorf("a cancelled job with %q is counted", code)
		}
	}
	for _, code := range []string{"network", "timeout", "bridge_lost", "gone"} {
		if !PodcastFailed(job(StateFailed, code)) {
			t.Errorf("a failed job with %s is not counted", code)
		}
	}
	if PodcastFailed(job(StateDone, "gone")) {
		t.Error("a done job is counted")
	}
}

// An adopt-only subscribe that could never be queued says why (server#219):
// its params and library are checked before it looks for an open request, so
// an OPML row with a bad URL is invalid, never limited.
func TestSubscribeAdoptOnlyChecksParamsFirst(t *testing.T) {
	q := podcastQueue(t)
	ctx := context.Background()
	long := "https://" + strings.Repeat("a", 250) + ".example/feed.xml" // a host past 253 characters
	if _, _, err := q.Subscribe(ctx, SubscribeRequest{LibraryID: q.lib, User: q.admin, FeedURL: long, AdoptOnly: true}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("over-long host = %v, want ErrInvalid", err)
	}
	if _, _, err := q.Subscribe(ctx, SubscribeRequest{LibraryID: q.lib, User: q.admin, FeedURL: "https://example.com/a.xml", ShowPath: "../Show", AdoptOnly: true}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad show path = %v, want ErrInvalid", err)
	}
	// A valid row with nothing open is still only refused as limited.
	if _, _, err := q.Subscribe(ctx, SubscribeRequest{LibraryID: q.lib, User: q.admin, FeedURL: "https://example.com/a.xml", AdoptOnly: true}); !errors.Is(err, ErrNoNewRequest) {
		t.Fatalf("valid, nothing open = %v, want ErrNoNewRequest", err)
	}
	if _, err := q.db.ExecContext(ctx, `UPDATE libraries SET kind='books' WHERE id=?`, q.lib); err != nil {
		t.Fatal(err)
	}
	if _, _, err := q.Subscribe(ctx, SubscribeRequest{LibraryID: q.lib, User: q.admin, FeedURL: "https://example.com/a.xml", AdoptOnly: true}); !errors.Is(err, ErrNotPodcastLibrary) {
		t.Fatalf("book library = %v, want ErrNotPodcastLibrary", err)
	}
}

// A follow request never waits on a Bridge that left (server#179): once no
// online Bridge runs podcast.subscribe, the queued requests fail as
// request_expired when the player reads them (or the scheduler sweeps), so an
// OPML import's next wave answers unavailable. A held one is left to its
// lease; an online Bridge keeps every request, and a silence first seen less
// than OnlineWindow ago (a server just started, a clock that jumped) fails none.
func TestOfflineBridgeExpiresQueuedSubscribes(t *testing.T) {
	q := podcastQueue(t)
	ctx := context.Background()
	held, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, "https://example.com/held.xml", false, "")
	if err != nil {
		t.Fatal(err)
	}
	if c, err := q.ClaimFor(ctx, q.token, nil, 0); err != nil || c == nil || c.ID != held.ID {
		t.Fatalf("claim %+v %v", c, err)
	}
	waiting, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, "https://example.com/waiting.xml", false, "")
	if err != nil {
		t.Fatal(err)
	}
	secret, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, "https://example.com/members.xml?auth=SECRET", true, "")
	if err != nil {
		t.Fatal(err)
	}
	stateOf := func(id int64) string {
		t.Helper()
		j, err := q.Job(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return j.State
	}
	// Denied: the Bridge is online.
	if _, err := q.SubscribeRequests(ctx, q.admin); err != nil || stateOf(waiting.ID) != StateQueued {
		t.Fatalf("online Bridge: %s %v", stateOf(waiting.ID), err)
	}
	// The held request's Bridge reports within its lease (a requeued one is
	// queued again, and fails with the rest).
	extendHeld := func() {
		t.Helper()
		if _, err := q.db.ExecContext(ctx, `UPDATE bridge_jobs SET lease_until=? WHERE id=?`, at(q.now.Add(Lease)), held.ID); err != nil {
			t.Fatal(err)
		}
	}
	// Denied: a clock that jumped (or a host that slept) past the Bridge's
	// heartbeat fails nothing before its next beat.
	q.advance(time.Hour)
	extendHeld()
	if _, err := q.SubscribeRequests(ctx, q.admin); err != nil || stateOf(waiting.ID) != StateQueued {
		t.Fatalf("clock jumped: %s %v", stateOf(waiting.ID), err)
	}
	q.beatLibrary(t, true, true, KindPodcastSubscribe)
	if _, err := q.SubscribeRequests(ctx, q.admin); err != nil || stateOf(waiting.ID) != StateQueued {
		t.Fatalf("beat after the jump: %s %v", stateOf(waiting.ID), err)
	}
	// Denied: a server that just started gives the Bridge OnlineWindow to call in.
	q.advance(OnlineWindow + time.Second)
	extendHeld()
	restarted := New(q.db, func() time.Time { return *q.now })
	if _, err := restarted.SubscribeRequests(ctx, q.admin); err != nil || stateOf(waiting.ID) != StateQueued {
		t.Fatalf("just started: %s %v", stateOf(waiting.ID), err)
	}
	// Denied: the first sweep to see the heartbeat lapsed only notes it.
	if _, err := q.SubscribeRequests(ctx, q.admin); err != nil || stateOf(waiting.ID) != StateQueued {
		t.Fatalf("first seen offline: %s %v", stateOf(waiting.ID), err)
	}
	// Allowed: offline at every sighting for OnlineWindow.
	q.advance(OnlineWindow)
	extendHeld()
	q.OnEnded = func(_ context.Context, j Job) {
		if j.State != StateFailed {
			t.Errorf("ended %d as %s", j.ID, j.State)
		}
	}
	reqs, err := q.SubscribeRequests(ctx, q.admin)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{waiting.ID, secret.ID} {
		j, err := q.Job(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		o, _ := PodcastOutcomeOf(*j)
		if j.State != StateFailed || o.Code != "request_expired" || o.Message != offlineRequestMessage || FeedFailure(o.Code) {
			t.Fatalf("expired %d: %s %+v", id, j.State, o)
		}
	}
	if stateOf(held.ID) == StateFailed {
		t.Fatal("a held request was failed: its lease decides")
	}
	if q.privateURLs[secret.ID] != "" {
		t.Fatal("an expired private request kept its URL")
	}
	for _, r := range reqs {
		if r.ID == waiting.ID && r.State != StateFailed {
			t.Fatalf("the read answered the request as %s, not its end", r.State)
		}
	}
	// A Bridge that no longer runs the kind is no Bridge for it either.
	q.beatLibrary(t, true, true, KindPodcastSubscribe)
	again, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, "https://example.com/again.xml", false, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.EndedPodcasts(ctx); err != nil || stateOf(again.ID) != StateQueued {
		t.Fatalf("back online: %s %v", stateOf(again.ID), err)
	}
	q.beatLibrary(t, true, true, KindPodcastPoll)
	if _, err := q.EndedPodcasts(ctx); err != nil || stateOf(again.ID) != StateQueued {
		t.Fatalf("first seen without the kind: %s %v", stateOf(again.ID), err)
	}
	q.advance(OnlineWindow)
	q.beatLibrary(t, true, true, KindPodcastPoll)
	if _, err := q.EndedPodcasts(ctx); err != nil || stateOf(again.ID) != StateFailed {
		t.Fatalf("no subscribe kind: %s %v", stateOf(again.ID), err)
	}
}

// foldContext's floor of its own per fold stops maxFoldOverrun past the
// caller's deadline, so one settle that ends many jobs cannot hold its request
// open for minFoldBudget per job; with no caller deadline a fold has none.
func TestFoldContextBounds(t *testing.T) {
	deadlineOf := func(ctx context.Context) time.Duration {
		t.Helper()
		d, ok := ctx.Deadline()
		if !ok {
			t.Fatal("no deadline")
		}
		return time.Until(d)
	}
	near := time.Second / 2
	for _, tc := range []struct {
		name   string
		caller time.Duration // the caller's deadline, from now
		want   time.Duration // the fold's, from now
	}{
		{"caller has longer", time.Minute, time.Minute},
		{"caller spent: the floor", -time.Second, minFoldBudget},
		{"floor cut at the overrun", -(maxFoldOverrun - 2*time.Second), 2 * time.Second},
	} {
		caller, cancel := context.WithDeadline(context.Background(), time.Now().Add(tc.caller))
		fold, done := foldContext(caller)
		if got := deadlineOf(fold); got > tc.want+near || got < tc.want-near {
			t.Errorf("%s: fold has %v, want %v", tc.name, got, tc.want)
		}
		done()
		cancel()
	}
	caller, cancel := context.WithDeadline(context.Background(), time.Now().Add(-maxFoldOverrun-time.Second))
	defer cancel()
	fold, done := foldContext(caller)
	defer done()
	if fold.Err() == nil {
		t.Fatal("a fold past the overrun still had time")
	}
	fold, done = foldContext(context.Background())
	defer done()
	if _, ok := fold.Deadline(); ok {
		t.Fatal("a caller with no deadline gave its fold one")
	}
}

// Subscribe adopting an open private request while the Bridge ends it (the
// adopt race, server#179 and server#200): no private URL outlives its request,
// whichever commits first.
func TestSubscribeAdoptRacesTheEnd(t *testing.T) {
	q := podcastQueue(t)
	ctx := context.Background()
	secret := "https://example.com/rss?auth=SECRET"
	for range 20 {
		j, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, secret, true, "")
		if err != nil {
			t.Fatal(err)
		}
		claimed, err := q.ClaimFor(ctx, q.token, nil, 0)
		if err != nil || claimed == nil || claimed.ID != j.ID {
			t.Fatalf("claim %+v %v", claimed, err)
		}
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				if _, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, secret, true, ""); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Go(func() {
			if _, err := q.UpdateHeld(ctx, j.ID, Update{Attempt: claimed.Attempts, State: ptr(StateDone)}); err != nil {
				t.Error(err)
			}
		})
		wg.Wait()
		open, err := queryIDs(ctx, q.db, `SELECT id FROM bridge_jobs WHERE kind=? AND state IN `+OpenStatesSQL, KindPodcastSubscribe)
		if err != nil {
			t.Fatal(err)
		}
		q.secretMu.Lock()
		for id := range q.privateURLs {
			if !slices.Contains(open, id) {
				t.Errorf("job %d ended with its private URL held", id)
			}
		}
		q.secretMu.Unlock()
		// The next round starts with nothing open.
		for _, id := range open {
			if _, err := q.Cancel(ctx, id); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// A job's end is reported with secretFlowMu let go, once each, whatever ended
// it under that lock: a private request lost at a restart (ExpirePrivateRequests,
// or a claim's sweep of them), a lease that ran out on its last attempt seen by a
// claim, and a stopping request replaced by a new one for its feed. A fold may
// take its time (server#698), which a follow or a claim must not wait behind.
func TestEndsAreReportedOutsideTheSecretLock(t *testing.T) {
	ctx := context.Background()
	const secret = "https://example.com/private?auth=SECRET123"
	subscribe := func(t *testing.T, q *testQueue) int64 {
		t.Helper()
		j, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, secret, true, "")
		if err != nil {
			t.Fatal(err)
		}
		return j.ID
	}
	claim := func(t *testing.T, q *testQueue) *Job {
		t.Helper()
		j, err := q.ClaimFor(ctx, q.token, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	for _, c := range []struct {
		name string
		// setup leaves the jobs run is to end, and returns them.
		setup func(t *testing.T, q *testQueue) []int64
		run   func(t *testing.T, q *testQueue)
	}{
		{"expire private requests", func(t *testing.T, q *testQueue) []int64 {
			id := subscribe(t, q)
			q.privateURLs = map[int64]string{} // as after a restart
			return []int64{id}
		}, func(t *testing.T, q *testQueue) {
			if err := q.ExpirePrivateRequests(ctx); err != nil {
				t.Fatal(err)
			}
		}},
		{"a claim that only ends a lost request", func(t *testing.T, q *testQueue) []int64 {
			id := subscribe(t, q)
			q.privateURLs = map[int64]string{}
			return []int64{id}
		}, func(t *testing.T, q *testQueue) {
			if j := claim(t, q); j != nil {
				t.Fatalf("claimed %+v", j)
			}
		}},
		{"a claim past a lapsed last lease", func(t *testing.T, q *testQueue) []int64 {
			id := subscribe(t, q)
			if j := claim(t, q); j == nil || j.ID != id {
				t.Fatalf("claimed %+v", j)
			}
			if _, err := q.db.ExecContext(ctx, `UPDATE bridge_jobs SET attempts=?`, MaxAttempts); err != nil {
				t.Fatal(err)
			}
			q.advance(Lease + time.Second)
			return []int64{id}
		}, func(t *testing.T, q *testQueue) {
			if j := claim(t, q); j != nil {
				t.Fatalf("claimed %+v", j)
			}
		}},
		{"a subscribe over a stopping request", func(t *testing.T, q *testQueue) []int64 {
			id := subscribe(t, q)
			if j := claim(t, q); j == nil || j.ID != id {
				t.Fatalf("claimed %+v", j)
			}
			if _, err := q.Cancel(ctx, id); err != nil {
				t.Fatal(err)
			}
			return []int64{id}
		}, func(t *testing.T, q *testQueue) { subscribe(t, q) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			q := podcastQueue(t)
			want := c.setup(t, q)
			var ended []int64
			unlocked := func(who string, j Job) {
				if !q.secretFlowMu.TryLock() {
					t.Errorf("%s of job %d with the subscribe lock held", who, j.ID)
					return
				}
				q.secretFlowMu.Unlock()
			}
			q.OnEnded = func(_ context.Context, j Job) {
				unlocked("OnEnded", j)
				ended = append(ended, j.ID)
			}
			q.OnTransition = func(_ context.Context, j Job, _ string) { unlocked("OnTransition", j) }
			c.run(t, q)
			if !slices.Equal(ended, want) {
				t.Errorf("ended %v, want %v once", ended, want)
			}
			// Asked again, nothing is reported twice.
			if err := q.ExpirePrivateRequests(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := q.Job(ctx, want[0]); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(ended, want) {
				t.Errorf("then ended %v, want %v once", ended, want)
			}
		})
	}
}

// Each OnEnded fold has a budget of its own (server#219): one fold that spends
// the caller's deadline leaves the next one minFoldBudget, never a dead
// context.
func TestFoldsGetTheirOwnBudget(t *testing.T) {
	q := podcastQueue(t)
	ctx := context.Background()
	var jobs []*Job
	for i := range 2 {
		j, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, fmt.Sprintf("https://example.com/%d.xml", i), false, "")
		if err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, j)
	}
	for range jobs {
		if c, err := q.ClaimFor(ctx, q.token, nil, 0); err != nil || c == nil {
			t.Fatalf("claim %+v %v", c, err)
		}
	}
	// Both leases run out on their last attempt: one settle reports both.
	if _, err := q.db.ExecContext(ctx, `UPDATE bridge_jobs SET attempts=?`, MaxAttempts); err != nil {
		t.Fatal(err)
	}
	q.advance(Lease + time.Second)
	short, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	var folds []error
	q.OnEnded = func(ctx context.Context, _ Job) {
		if len(folds) == 0 {
			<-short.Done() // the first fold outlasts the caller's deadline
		}
		folds = append(folds, ctx.Err())
	}
	// The read after the settle meets the spent deadline; the folds are what
	// count here.
	if _, err := q.Job(short, jobs[0].ID); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if len(folds) != 2 || folds[1] != nil {
		t.Fatalf("folds %v: the second fold had no time left", folds)
	}
}

// A claimed podcast.subscribe whose stored params can't be read can never be
// handed out with its feed: rather than answering the claim an error (a 500)
// and waiting out its lease, it ends at its first claim with its own reason
// (subscribeParamsUnread), lets go of its private feed URL, logs one warning,
// and the claim hands out the job behind it, or none.
func TestSubscribeClaimUnreadableParamsFailed(t *testing.T) {
	q := podcastQueue(t)
	ctx := context.Background()
	logged := logTo(q)
	damaged, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, "https://example.com/private?auth=SECRET123", true, "")
	if err != nil {
		t.Fatal(err)
	}
	behind, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, "https://example.com/public.xml", false, "")
	if err != nil {
		t.Fatal(err)
	}
	q.damageParams(t, damaged.ID)
	if got, err := q.ClaimFor(ctx, q.token, nil, 0); err != nil || got == nil || got.ID != behind.ID {
		t.Fatalf("claim = %+v, %v; want the subscribe behind it", got, err)
	}
	if stored, err := q.Job(ctx, damaged.ID); err != nil || stored.State != StateFailed || stored.Attempts != 1 ||
		stored.Error != subscribeParamsUnread {
		t.Fatalf("damaged subscribe = %+v, %v; want it failed at its first claim, naming its params", stored, err)
	}
	if _, held := q.privateURLs[damaged.ID]; held {
		t.Fatal("the ended subscribe's private feed URL is still held")
	}
	if out := logged.String(); strings.Count(out, "\n") != 1 || !strings.Contains(out, "level=WARN") ||
		!strings.Contains(out, fmt.Sprintf("job=%d", damaged.ID)) || strings.Contains(out, "SECRET123") {
		t.Fatalf("logged = %q; want one warning naming the job", out)
	}

	// Nothing behind it: the claim answers no job, not an error.
	last, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, "https://example.com/other.xml", false, "")
	if err != nil {
		t.Fatal(err)
	}
	q.damageParams(t, last.ID)
	if got, err := q.ClaimFor(ctx, q.token, nil, 0); err != nil || got != nil {
		t.Fatalf("claim = %+v, %v; want none", got, err)
	}
	if stored, err := q.Job(ctx, last.ID); err != nil || stored.State != StateFailed || stored.Error != subscribeParamsUnread {
		t.Fatalf("last subscribe = %+v, %v; want it failed", stored, err)
	}
}

// A subscribe request keeps the title its follower gave, cleaned to one line,
// never for a private feed; the params check refuses a title that isn't so.
func TestSubscribeTitle(t *testing.T) {
	t.Parallel()
	q := podcastQueue(t)
	ctx := context.Background()
	j, _, err := q.Subscribe(ctx, SubscribeRequest{LibraryID: q.lib, User: q.admin, FeedURL: "https://example.com/titled.xml", Title: "  The\nShow  "})
	if err != nil {
		t.Fatal(err)
	}
	var p SubscribeParams
	if err := json.Unmarshal(j.Params, &p); err != nil || p.Title != "The Show" {
		t.Fatalf("title %q %v", p.Title, err)
	}
	// A title naming the show by its address is redacted as the feed's label.
	byURL, _, err := q.Subscribe(ctx, SubscribeRequest{LibraryID: q.lib, User: q.admin, FeedURL: "https://example.com/by-url.xml", Title: "Feed https://example.com/feeds/abc123/rss"})
	if err != nil {
		t.Fatal(err)
	}
	var byURLParams SubscribeParams
	if err := json.Unmarshal(byURL.Params, &byURLParams); err != nil || byURLParams.Title != "Feed https://example.com/..." {
		t.Fatalf("title by URL %q %v", byURLParams.Title, err)
	}
	priv, _, err := q.Subscribe(ctx, SubscribeRequest{LibraryID: q.lib, User: q.admin, FeedURL: "https://example.com/private?auth=SECRET123", Private: true, Title: "Members"})
	if err != nil || strings.Contains(string(priv.Params), "Members") {
		t.Fatalf("private %s %v", priv.Params, err)
	}
	base := `"feed_url_sha256":"` + strings.Repeat("a", 64) + `","feed_host":"example.com"`
	if _, err := subscribeParams(json.RawMessage(`{` + base + `,"private":true,"title":"x"}`)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("private title = %v", err)
	}
	// The public params Subscribe stored pass the check as they are; the same
	// params with a title that isn't cleaned to one line are refused.
	if _, err := subscribeParams(j.Params); err != nil {
		t.Fatalf("stored params = %v", err)
	}
	for _, title := range []string{" padded ", "The\nShow", strings.Repeat("x", MaxSubscribeTitleBytes+1)} {
		bad := p
		bad.Title = title
		raw, _ := json.Marshal(bad)
		if _, err := subscribeParams(raw); !errors.Is(err, ErrInvalid) {
			t.Fatalf("title %q = %v", title, err)
		}
	}
}

// DismissSubscribe removes only the caller's own request, and only once it
// failed or was cancelled and its outcome was folded (or can no longer be,
// past PollFoldWindow): never an open or done one, never another user's.
func TestDismissSubscribe(t *testing.T) {
	t.Parallel()
	q := podcastQueue(t)
	ctx := context.Background()
	other := q.admin + 1000
	if _, err := q.db.ExecContext(ctx, `INSERT INTO users(id, username, password_hash, role, created_at, updated_at) VALUES(?, 'bob', '', 'user', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`, other); err != nil {
		t.Fatal(err)
	}
	end := func(url, state string) *Job {
		t.Helper()
		j, _, err := q.EnqueueSubscribe(ctx, q.lib, q.admin, url, false, "")
		if err != nil {
			t.Fatal(err)
		}
		if state == "" {
			return j
		}
		claimed, err := q.ClaimFor(ctx, q.token, nil, 0)
		if err != nil || claimed == nil || claimed.ID != j.ID {
			t.Fatalf("claim %+v %v", claimed, err)
		}
		if _, err := q.UpdateHeld(ctx, j.ID, Update{Attempt: claimed.Attempts, State: &state, Result: json.RawMessage(`{"code":"not_a_feed","message":"no"}`)}); err != nil {
			t.Fatal(err)
		}
		return j
	}
	fold := func(id int64) {
		t.Helper()
		if _, err := q.db.ExecContext(ctx, `INSERT INTO podcast_folded(job_id,at) VALUES(?,'2026-10-15T12:00:00Z')`, id); err != nil {
			t.Fatal(err)
		}
	}
	open := end("https://example.com/open.xml", "")
	if err := q.DismissSubscribe(ctx, q.admin, open.ID); !errors.Is(err, ErrRequestNotDismissable) {
		t.Fatalf("open = %v", err)
	}
	if _, err := q.Cancel(ctx, open.ID); err != nil {
		t.Fatal(err)
	}
	failed := end("https://example.com/failed.xml", StateFailed)
	if err := q.DismissSubscribe(ctx, q.admin, failed.ID); !errors.Is(err, ErrRequestNotDismissable) {
		t.Fatalf("unfolded = %v", err)
	}
	fold(failed.ID)
	fold(open.ID)
	if j, err := q.RecentSubscribeFailure(ctx, q.lib, q.admin, "https://example.com/failed.xml", time.Hour); err != nil || j == nil || j.ID != failed.ID {
		t.Fatalf("recent failure before dismiss %+v %v", j, err)
	}
	if err := q.DismissSubscribe(ctx, other, failed.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another user's = %v", err)
	}
	for _, id := range []int64{failed.ID, open.ID} {
		if err := q.DismissSubscribe(ctx, q.admin, id); err != nil {
			t.Fatalf("dismiss %d = %v", id, err)
		}
		if err := q.DismissSubscribe(ctx, q.admin, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("again %d = %v", id, err)
		}
	}
	// A cleared failure no longer holds the feed back from an import, and the
	// console's job history keeps it.
	if j, err := q.RecentSubscribeFailure(ctx, q.lib, q.admin, "https://example.com/failed.xml", time.Hour); err != nil || j != nil {
		t.Fatalf("recent failure after dismiss %+v %v", j, err)
	}
	history, _, err := q.List(ctx, Filter{Kind: KindPodcastSubscribe, State: StateFailed})
	if err != nil || len(history) != 1 || history[0].ID != failed.ID || history[0].Error == "" && string(history[0].Result) == "{}" {
		t.Fatalf("history %+v %v", history, err)
	}
	var kept SubscribeParams
	if err := json.Unmarshal(history[0].Params, &kept); err != nil || !kept.Dismissed || kept.FeedHost != "example.com" {
		t.Fatalf("kept params %s %v", history[0].Params, err)
	}
	done := end("https://example.com/done.xml", StateDone)
	fold(done.ID)
	if err := q.DismissSubscribe(ctx, q.admin, done.ID); !errors.Is(err, ErrRequestNotDismissable) {
		t.Fatalf("done = %v", err)
	}
	// A failure whose fold never landed stays while the sweep may still fold
	// it, and may go once it ended before PollFoldWindow (the sweep no longer
	// reads it, the listener's list still shows it).
	stale := end("https://example.com/stale.xml", StateFailed)
	q.advance(PollFoldWindow - time.Minute)
	if err := q.DismissSubscribe(ctx, q.admin, stale.ID); !errors.Is(err, ErrRequestNotDismissable) {
		t.Fatalf("unfolded within the window = %v", err)
	}
	q.advance(2 * time.Minute)
	if err := q.DismissSubscribe(ctx, q.admin, stale.ID); err != nil {
		t.Fatalf("unfolded past the window = %v", err)
	}
	reqs, err := q.SubscribeRequests(ctx, q.admin)
	if err != nil || len(reqs) != 1 || reqs[0].ID != done.ID {
		t.Fatalf("left %+v %v", reqs, err)
	}
}

// A canary poll that reaches its feed lifts the outage the Bridge reports,
// through its later `false` beats, until it reports `true`; only a canary
// does, and only by reaching the feed.
func TestCanaryLiftsTheOutage(t *testing.T) {
	q := newOutageQueue(t)
	ctx := context.Background()
	offlineMarked := func(j *Job, want bool) {
		t.Helper()
		if got := failedOffline(t, j); got != want {
			t.Fatalf("poll %d params %s; want failed_offline %t", j.ID, j.Params, want)
		}
	}
	if _, _, err := q.Enqueue(ctx, NewJob{Kind: KindPodcastPoll, LibraryID: &q.lib, Path: ptr("Show"), Params: json.RawMessage(`{"canary":true}`)}); err == nil {
		t.Fatal("a canary that isn't the scheduler's was queued")
	}
	q.beat(t, new(false))
	q.paused(t, true)
	q.due(t, false) // the outage just began
	q.advance(CanaryEvery)
	q.beat(t, new(false))
	q.due(t, true)
	// Another scheduled poll's success is no canary's.
	q.endPoll(t, "Other", `{"scheduled":true}`, StateDone, `{"status":200}`)
	q.paused(t, true)
	// A canary the network failed: the pause holds, and the next waits.
	offlineMarked(q.endPoll(t, "Show", canaryParams, StateFailed, `{"code":"dns"}`), true)
	q.paused(t, true)
	q.due(t, false)
	// Nor is a failure that didn't come from the feed charged to it (a
	// resolver that answers every name with the router's address while the
	// line is down): a scheduled poll's would be, toward the failing notice.
	q.advance(CanaryEvery)
	q.beat(t, new(false))
	offlineMarked(q.endPoll(t, "Show", canaryParams, StateFailed, `{"code":"blocked_address"}`), true)
	offlineMarked(q.endPoll(t, "Other", `{"scheduled":true}`, StateFailed, `{"code":"blocked_address"}`), false)
	q.paused(t, true)
	if _, err := q.db.ExecContext(ctx, `UPDATE bridge_status SET status=json_set(status,'$.outage_announced',1)`); err != nil {
		t.Fatal(err)
	}
	// A feed's own answer proves the internet as a success does.
	q.endPoll(t, "Show", canaryParams, StateFailed, `{"code":"http_status"}`)
	q.paused(t, false)
	var marker int
	if err := q.db.QueryRowContext(ctx, `SELECT json_extract(status,'$.outage_since') IS NULL AND json_extract(status,'$.outage_announced') IS NULL FROM bridge_status`).Scan(&marker); err != nil || marker != 1 {
		t.Fatalf("outage marker kept after the lift: %d, %v", marker, err)
	}
	q.beat(t, new(false)) // the Bridge's verdict stays wrong
	q.paused(t, false)
	q.advance(CanaryEvery)
	q.beat(t, new(false))
	q.due(t, false)
	q.beat(t, new(true)) // its recovery ends the lift: the next outage pauses again
	q.beat(t, new(false))
	q.paused(t, true)
	// A canary claimed before this outage began proves nothing about it.
	show := "Show"
	j, _, err := q.Enqueue(ctx, NewJob{Kind: KindPodcastPoll, LibraryID: &q.lib, Path: &show, Params: json.RawMessage(canaryParams), Priority: PriorityScheduled})
	if err != nil {
		t.Fatal(err)
	}
	q.beat(t, new(true))
	claimed, err := q.ClaimFor(ctx, q.token, nil, 0)
	if err != nil || claimed == nil || claimed.ID != j.ID {
		t.Fatalf("claim %+v, %v; want %d", claimed, err, j.ID)
	}
	q.advance(time.Minute)
	q.beat(t, new(false))
	done := StateDone
	if _, err := q.UpdateHeld(ctx, j.ID, Update{Attempt: claimed.Attempts, State: &done, Result: json.RawMessage(`{"status":200}`)}); err != nil {
		t.Fatal(err)
	}
	q.paused(t, true)
}

// The first canary runs FirstCanaryAfter into an outage, before the notice
// (OutageNoticeAfter): one that reaches its feed lifts a wrong verdict, so no
// notice goes out; one the network fails leaves it due on time. Each later
// canary waits CanaryEvery after the last one ended.
func TestFirstCanaryBeforeTheOutageNotice(t *testing.T) {
	if FirstCanaryAfter >= OutageNoticeAfter {
		t.Fatalf("first canary %v not before the notice %v", FirstCanaryAfter, OutageNoticeAfter)
	}
	for _, tc := range []struct {
		name, state, result string
		notices             int
	}{
		{"feed reached", StateDone, `{"status":200}`, 0},
		{"network failure", StateFailed, `{"code":"dns"}`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := newOutageQueue(t)
			beat := func() { q.beat(t, new(false)) }
			due := func(want bool) { q.due(t, want) }
			beat()
			q.advance(FirstCanaryAfter - time.Minute)
			beat()
			due(false)
			q.advance(time.Minute)
			beat()
			due(true)
			q.endPoll(t, "Show", canaryParams, tc.state, tc.result)
			q.advance(OutageNoticeAfter - FirstCanaryAfter)
			beat()
			if q.notices != tc.notices {
				t.Fatalf("notices at %v = %d; want %d", OutageNoticeAfter, q.notices, tc.notices)
			}
			if tc.notices == 0 {
				due(false) // lifted: no outage, no canary
				return
			}
			// The next canary waits CanaryEvery after this one ended.
			q.advance(CanaryEvery - (OutageNoticeAfter - FirstCanaryAfter) - time.Minute)
			beat()
			due(false)
			q.advance(time.Minute)
			beat()
			due(true)
		})
	}
}

// outageQueue is a podcast queue whose Bridge reports its internet with
// beat, whose outage notices count into notices, and which ends one poll of
// a show with state and result (endPoll).
type outageQueue struct {
	*testQueue
	notices int
}

func newOutageQueue(t *testing.T) *outageQueue {
	q := &outageQueue{testQueue: podcastQueue(t)}
	q.RecordPodcastOutage = func(context.Context, *sql.Tx) (func(), error) {
		q.notices++
		return func() {}, nil
	}
	return q
}

func (q *outageQueue) beat(t *testing.T, internet *bool) {
	t.Helper()
	q.beatStatus(t, Status{InternetReachable: internet, Version: "0.9.0", Kinds: []string{KindPodcastPoll}, Libraries: []LibraryStatus{{LibraryID: q.lib, MountPath: "/podcasts", Mapped: true, Writable: true}}})
}

func (q *outageQueue) due(t *testing.T, want bool) {
	t.Helper()
	if got, err := q.CanaryDue(context.Background()); err != nil || got != want {
		t.Fatalf("canary due = %t, %v; want %t", got, err, want)
	}
}

func (q *outageQueue) paused(t *testing.T, want bool) {
	t.Helper()
	h, err := q.LastHeartbeat(context.Background())
	if err != nil || h.PausesFeeds() != want {
		t.Fatalf("heartbeat %+v, %v; want paused %t", h, err, want)
	}
}

func (q *outageQueue) endPoll(t *testing.T, show, params, state, result string) *Job {
	t.Helper()
	ctx := context.Background()
	j, _, err := q.Enqueue(ctx, NewJob{Kind: KindPodcastPoll, LibraryID: &q.lib, Path: &show, Params: json.RawMessage(params), Priority: PriorityScheduled})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := q.ClaimFor(ctx, q.token, nil, 0)
	if err != nil || claimed == nil || claimed.ID != j.ID {
		t.Fatalf("claim %+v, %v; want %d", claimed, err, j.ID)
	}
	ended, err := q.UpdateHeld(ctx, j.ID, Update{Attempt: claimed.Attempts, State: &state, Result: json.RawMessage(result)})
	if err != nil {
		t.Fatal(err)
	}
	return ended
}

func failedOffline(t *testing.T, j *Job) bool {
	t.Helper()
	var p PollParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		t.Fatalf("poll %d params %s: %v", j.ID, j.Params, err)
	}
	return p.FailedOffline
}

const canaryParams = `{"scheduled":true,"canary":true}`

// Each outage's first canary comes FirstCanaryAfter into it, however soon it
// follows an earlier outage's canary: a lift, then a new `false` within
// CanaryEvery of that canary, still gets its canary before the notice, and
// one that reaches its feed sends none (server#640).
func TestCanarySpacingIsPerOutage(t *testing.T) {
	q := newOutageQueue(t)
	q.beat(t, new(false))
	q.advance(FirstCanaryAfter)
	q.beat(t, new(false))
	q.due(t, true)
	q.endPoll(t, "Show", canaryParams, StateDone, `{"status":200}`)
	q.paused(t, false)
	q.advance(time.Minute)
	q.beat(t, new(true)) // recovered
	q.beat(t, new(false))
	q.paused(t, true) // a new outage, a minute after the last canary
	q.advance(FirstCanaryAfter - time.Minute)
	q.beat(t, new(false))
	q.due(t, false) // too early into this outage
	q.advance(time.Minute)
	q.beat(t, new(false))
	q.due(t, true) // the earlier outage's canary holds it back no more
	q.endPoll(t, "Show", canaryParams, StateDone, `{"status":200}`)
	q.advance(OutageNoticeAfter)
	q.beat(t, new(false))
	if q.notices != 0 {
		t.Fatalf("notices = %d after a lifted outage; want 0", q.notices)
	}
}

// The spacing outlives the canary's job row: two Check nows of its show
// prune it (prunePolls), and the next canary still waits CanaryEvery after
// it ended, through a beat without the field too.
func TestCanarySpacingSurvivesPruning(t *testing.T) {
	q := newOutageQueue(t)
	ctx := context.Background()
	q.beat(t, new(false))
	q.advance(FirstCanaryAfter)
	q.beat(t, new(false))
	q.due(t, true)
	if !failedOffline(t, q.endPoll(t, "Show", canaryParams, StateFailed, `{"code":"dns"}`)) {
		t.Fatal("a canary the network failed was charged to its feed")
	}
	q.due(t, false)
	q.endPoll(t, "Show", `{}`, StateFailed, `{"code":"dns"}`)
	q.endPoll(t, "Show", `{}`, StateFailed, `{"code":"dns"}`)
	var rows int
	if err := q.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM bridge_jobs WHERE json_extract(params,'$.canary') = 1`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("canary rows = %d, %v; want the canary pruned", rows, err)
	}
	q.advance(CanaryEvery - time.Minute)
	q.beat(t, nil) // no evidence: the marker is kept
	q.beat(t, new(false))
	q.due(t, false)
	q.advance(time.Minute)
	q.beat(t, new(false))
	q.due(t, true)
}

// A lift ends when a scheduled poll fails for a network reason while the
// Bridge still reports `false`: that failure is left to the fold's reach gate
// (unmarked), the next one is marked, and a new outage begins, with its
// canary and notice on their usual times. A manual
// check's failure, a failure the feed answered, or one the feed didn't
// cause, keeps the lift; with the Bridge reporting `true`, nothing pauses.
func TestNetworkFailureEndsTheLift(t *testing.T) {
	q := newOutageQueue(t)
	ctx := context.Background()
	q.beat(t, new(false))
	q.advance(FirstCanaryAfter)
	q.beat(t, new(false))
	q.endPoll(t, "Show", canaryParams, StateDone, `{"status":200}`)
	q.beat(t, new(false))
	q.paused(t, false)

	// These keep the lift.
	for _, tc := range []struct{ params, result string }{
		{`{}`, `{"code":"dns"}`},                         // a manual Check now
		{`{"scheduled":true}`, `{"code":"http_status"}`}, // the feed answered
		{`{"scheduled":true}`, `{"code":"blocked_address"}`},
	} {
		if j := q.endPoll(t, "Other", tc.params, StateFailed, tc.result); failedOffline(t, j) {
			t.Fatalf("%s %s marked offline during a lift", tc.params, tc.result)
		}
		q.beat(t, new(false))
		q.paused(t, false)
	}

	q.advance(time.Minute)
	ended := *q.now
	// The failure that ends the lift is left to the fold's judgement (a dead
	// feed, still due if marked, would end every later lift uncharged); the
	// next one, in the outage it began, is marked.
	if failedOffline(t, q.endPoll(t, "Other", `{"scheduled":true}`, StateFailed, `{"code":"timeout"}`)) {
		t.Fatal("the failure that ended the lift was marked offline")
	}
	q.paused(t, true) // at once, without waiting for a beat
	if !failedOffline(t, q.endPoll(t, "Third", `{"scheduled":true}`, StateFailed, `{"code":"timeout"}`)) {
		t.Fatal("a failure after the lift ended was charged to its feed")
	}
	var since string
	if err := q.db.QueryRowContext(ctx, `SELECT json_extract(status,'$.outage_since') FROM bridge_status WHERE json_extract(status,'$.outage_lifted') IS NULL`).Scan(&since); err != nil || since != at(ended) {
		t.Fatalf("outage since %q, %v; want %s", since, err, at(ended))
	}
	q.beat(t, new(false))
	q.paused(t, true)
	q.advance(FirstCanaryAfter - time.Minute)
	q.beat(t, new(false))
	q.due(t, false)
	q.advance(time.Minute)
	q.beat(t, new(false))
	q.due(t, true)
	q.endPoll(t, "Show", canaryParams, StateFailed, `{"code":"dns"}`)
	q.advance(OutageNoticeAfter - FirstCanaryAfter)
	q.beat(t, new(false))
	if q.notices != 1 {
		t.Fatalf("notices = %d; want 1 for the outage after the lift", q.notices)
	}

	// With the Bridge reporting `true`, a scheduled poll's network failure
	// is the feed's own, and nothing pauses.
	q.beat(t, new(true))
	if failedOffline(t, q.endPoll(t, "Other", `{"scheduled":true}`, StateFailed, `{"code":"dns"}`)) {
		t.Fatal("a failure while the Bridge reports its internet up was marked offline")
	}
	q.paused(t, false)
}

// A canary that ends without reaching endPodcastPoll (an admin's cancel here;
// a lapsed lease, an unsent claim or a move alike) still holds the next one
// back CanaryEvery: its row is this outage's.
func TestCanarySpacingAfterACancel(t *testing.T) {
	q := newOutageQueue(t)
	ctx := context.Background()
	q.beat(t, new(false))
	q.advance(FirstCanaryAfter)
	q.beat(t, new(false))
	q.due(t, true)
	show := "Show"
	j, _, err := q.Enqueue(ctx, NewJob{Kind: KindPodcastPoll, LibraryID: &q.lib, Path: &show, Params: json.RawMessage(canaryParams), Priority: PriorityScheduled})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.Cancel(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	q.due(t, false)
	q.advance(CanaryEvery - time.Minute)
	q.beat(t, new(false))
	q.due(t, false)
	q.advance(time.Minute)
	q.beat(t, new(false))
	q.due(t, true)
}

// A scheduled poll's network failure leaves the lift be while the stored
// heartbeat is too old to say the Bridge's internet is down now.
func TestStaleHeartbeatKeepsTheLift(t *testing.T) {
	q := newOutageQueue(t)
	ctx := context.Background()
	q.beat(t, new(false))
	q.advance(FirstCanaryAfter)
	q.beat(t, new(false))
	q.endPoll(t, "Show", canaryParams, StateDone, `{"status":200}`)
	q.advance(OnlineWindow)
	q.endPoll(t, "Other", `{"scheduled":true}`, StateFailed, `{"code":"timeout"}`)
	var lifted bool
	if err := q.db.QueryRowContext(ctx, `SELECT COALESCE(json_extract(status,'$.outage_lifted') = 1, 0) FROM bridge_status`).Scan(&lifted); err != nil || !lifted {
		t.Fatalf("lifted = %t, %v; want the lift kept", lifted, err)
	}
}

// A scheduled poll claimed before the canary lifted the outage, failing for a
// network reason after it, ran in the outage: it is kept with it (marked),
// and the lift holds through the Bridge's `false` beats. One claimed since the
// lift still ends it.
func TestPollClaimedBeforeTheLiftKeepsIt(t *testing.T) {
	q := newOutageQueue(t)
	ctx := context.Background()
	q.beat(t, new(false))
	q.advance(FirstCanaryAfter)
	q.beat(t, new(false))
	show := "Other"
	j, _, err := q.Enqueue(ctx, NewJob{Kind: KindPodcastPoll, LibraryID: &q.lib, Path: &show, Params: json.RawMessage(`{"scheduled":true}`), Priority: PriorityScheduled})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := q.ClaimFor(ctx, q.token, nil, 0)
	if err != nil || claimed == nil || claimed.ID != j.ID {
		t.Fatalf("claim %+v, %v; want %d", claimed, err, j.ID)
	}
	q.advance(time.Minute)
	q.beat(t, new(false))
	q.endPoll(t, "Show", canaryParams, StateDone, `{"status":200}`)
	q.advance(time.Minute)
	q.beat(t, new(false)) // the lift's time is carried through a beat
	q.paused(t, false)
	failed := StateFailed
	ended, err := q.UpdateHeld(ctx, j.ID, Update{Attempt: claimed.Attempts, State: &failed, Result: json.RawMessage(`{"code":"timeout"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if !failedOffline(t, ended) {
		t.Fatal("a poll claimed in the lifted outage was charged to its feed")
	}
	q.paused(t, false)
	if failedOffline(t, q.endPoll(t, "Third", `{"scheduled":true}`, StateFailed, `{"code":"timeout"}`)) {
		t.Fatal("the failure that ended the lift was marked offline")
	}
	q.paused(t, true)
}
