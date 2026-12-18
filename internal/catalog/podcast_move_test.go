package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path"
	"slices"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/bridge"
	"github.com/kodestar/audiosilo-server/internal/podcast/feed"
)

// showAt is the fixture feed (show a1b2c3d4e5f60718) as the folder show holds
// it: its episode paths under show, as the Bridge writes them on taking in a
// folder renamed by hand.
func showAt(t testing.TB, show, id string) *feed.File {
	t.Helper()
	f, err := feed.ReadFile("../podcast/testdata", "../podcast/testdata/feed-v1.json", "Example Show", nil)
	if err != nil {
		t.Fatal(err)
	}
	if id != "" {
		f.ShowID = id
	}
	for i := range f.Episodes {
		f.Episodes[i].Path = show + "/" + path.Base(f.Episodes[i].Path)
	}
	return f
}

func indexShowAt(t testing.TB, c *Catalog, ctx context.Context, lib int64, show, id string) *feed.File {
	t.Helper()
	f := showAt(t, show, id)
	if _, err := c.IndexPodcastShow(ctx, lib, show, show, "", "", f, nil, true, false); err != nil {
		t.Fatal(err)
	}
	return f
}

// renameFixture is a show indexed at "Example Show" with two followers, a
// policy, feed state from a poll, an episode's fetch backoff, a listener's
// place in an episode and a heart on the show folder; then the same show
// indexed at "Renamed" (the folder renamed by hand, as a rescan finds it).
type renameFixture struct {
	c          *Catalog
	ctx        context.Context
	lib        int64
	ann, bob   int64
	id, ep     string
	oldEpisode string
}

func newRenameFixture(t *testing.T) renameFixture {
	t.Helper()
	c, ctx := newTestCatalog(t)
	lib, err := c.CreateLibrary(ctx, Library{Name: "Pods", Root: t.TempDir(), Kind: KindPodcasts})
	if err != nil {
		t.Fatal(err)
	}
	fx := renameFixture{c: c, ctx: ctx, lib: lib.ID, ann: seedUserNamed(t, c, ctx, "ann"), bob: seedUserNamed(t, c, ctx, "bob")}
	f := indexShowAt(t, c, ctx, lib.ID, "Example Show", "")
	fx.id, fx.ep = f.ShowID, path.Base(f.Episodes[0].Path)
	fx.oldEpisode = "Example Show/" + fx.ep
	for _, u := range []int64{fx.ann, fx.bob} {
		if err := c.FollowPodcast(ctx, u, lib.ID, "Example Show", fx.id); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.SetPodcastPolicy(ctx, lib.ID, "Example Show", fx.id, &Policy{Mode: "archive", Keep: 3, Days: 7}); err != nil {
		t.Fatal(err)
	}
	show := "Example Show"
	poll := bridge.Job{ID: 1, Kind: bridge.KindPodcastPoll, LibraryID: &lib.ID, Path: &show, State: bridge.StateDone,
		Params: json.RawMessage(`{"show_id":"` + fx.id + `"}`), Result: json.RawMessage(`{"show_path":"Example Show","show_id":"` + fx.id + `","status":200,"etag":"old-etag","next_poll_seconds":3600}`)}
	if err := c.FoldPodcastJob(ctx, poll); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO podcast_fetch_state(library_id,rel_path,show_id,failures,error_code) VALUES(?,?,?,2,'timeout')`, lib.ID, fx.oldEpisode, fx.id); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SaveProgress(ctx, fx.ann, Progress{Ref: Ref{LibraryID: lib.ID, Path: fx.oldEpisode}, Position: 42, Duration: 1720, UpdatedAt: "2026-11-01T10:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	if err := c.AddFavourite(ctx, fx.bob, Ref{LibraryID: lib.ID, Path: "Example Show"}); err != nil {
		t.Fatal(err)
	}
	indexShowAt(t, c, ctx, lib.ID, "Renamed", "")
	return fx
}

func (fx renameFixture) checkMoved(t *testing.T) {
	t.Helper()
	c, ctx := fx.c, fx.ctx
	if _, err := c.PodcastShow(ctx, fx.lib, "Example Show", fx.ann); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the old folder is still listed: %v", err)
	}
	for _, u := range []int64{fx.ann, fx.bob} {
		got, err := c.PodcastShow(ctx, fx.lib, "Renamed", u)
		if err != nil || !got.Following || got.Retention.Mode != "archive" || got.Status.NextCheck == nil {
			t.Fatalf("renamed show for %d: %+v %v", u, got, err)
		}
	}
	st, err := c.PodcastState(ctx, fx.lib, "Renamed")
	if err != nil || st.ETag != "old-etag" {
		t.Fatalf("feed state %+v %v", st, err)
	}
	var left int
	if err := c.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM podcast_follows WHERE show_path='Example Show')+(SELECT COUNT(*) FROM podcast_feed_state WHERE show_path='Example Show')+(SELECT COUNT(*) FROM podcast_policies WHERE show_path='Example Show')+(SELECT COUNT(*) FROM podcast_fetch_state WHERE rel_path LIKE 'Example Show/%')`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("rows left at the old folder: %d %v", left, err)
	}
	var failures int
	if err := c.db.QueryRowContext(ctx, `SELECT failures FROM podcast_fetch_state WHERE library_id=? AND rel_path=? AND show_id=?`, fx.lib, "Renamed/"+fx.ep, fx.id).Scan(&failures); err != nil || failures != 2 {
		t.Fatalf("fetch backoff %d %v", failures, err)
	}
	p, err := c.GetProgress(ctx, fx.ann, Ref{LibraryID: fx.lib, Path: "Renamed/" + fx.ep})
	if err != nil || p == nil || p.Position != 42 {
		t.Fatalf("episode progress %+v %v", p, err)
	}
	favs, err := c.ListAllFavourites(ctx, fx.bob, []Scope{{LibraryID: fx.lib, AllowAll: true}})
	if err != nil || len(favs) != 1 || favs[0].Path != "Renamed" {
		t.Fatalf("show heart %+v %v", favs, err)
	}
	due, err := c.DuePodcastPolls(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range due {
		if r.Path == "Example Show" {
			t.Fatalf("the old folder is still polled: %+v", due)
		}
	}
}

func TestMovePodcastShowsCarriesARenamedFolder(t *testing.T) {
	fx := newRenameFixture(t)
	found, err := fx.c.PodcastIdentityPaths(fx.ctx, fx.lib, "Renamed")
	want := []PodcastIdentityPath{{"Example Show", true}, {"Renamed", true}}
	if err != nil || len(found) != 1 || len(found[fx.id]) != 2 || found[fx.id][0] != want[0] || found[fx.id][1] != want[1] {
		t.Fatalf("identity paths %+v %v", found, err)
	}
	n, err := fx.c.MovePodcastShows(fx.ctx, fx.lib, []PodcastMove{{ShowID: fx.id, From: []string{"Example Show"}, To: "Renamed"}}, false)
	if err != nil || n != 1 {
		t.Fatalf("move %d %v", n, err)
	}
	fx.checkMoved(t)
	if found, err := fx.c.PodcastIdentityPaths(fx.ctx, fx.lib, ""); err != nil || len(found) != 0 {
		t.Fatalf("after the move %+v %v", found, err)
	}
	// Again: nothing left to move, nothing changes.
	if n, err := fx.c.MovePodcastShows(fx.ctx, fx.lib, []PodcastMove{{ShowID: fx.id, From: []string{"Example Show"}, To: "Renamed"}}, false); err != nil || n != 1 {
		t.Fatalf("repeat %d %v", n, err)
	}
	fx.checkMoved(t)
}

// A follow already made at the new folder (following the feed again) and the
// carried one are one follow, with the earlier date.
func TestMovePodcastShowsMergesWithTheNewFolder(t *testing.T) {
	fx := newRenameFixture(t)
	var since string
	if err := fx.c.db.QueryRowContext(fx.ctx, `SELECT created_at FROM podcast_follows WHERE user_id=?`, fx.ann).Scan(&since); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.c.db.ExecContext(fx.ctx, `INSERT INTO podcast_follows(user_id,library_id,show_path,show_id,created_at) VALUES(?,?,'Renamed',?,'2099-01-01T00:00:00Z')`, fx.ann, fx.lib, fx.id); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.c.MovePodcastShows(fx.ctx, fx.lib, []PodcastMove{{ShowID: fx.id, From: []string{"Example Show"}, To: "Renamed"}}, false); err != nil {
		t.Fatal(err)
	}
	fx.checkMoved(t)
	var n int
	var at string
	if err := fx.c.db.QueryRowContext(fx.ctx, `SELECT COUNT(*),MIN(created_at) FROM podcast_follows WHERE user_id=?`, fx.ann).Scan(&n, &at); err != nil || n != 1 || at != since {
		t.Fatalf("follows %d %s %v; want one since %s", n, at, err, since)
	}
}

// A place the listener made at the new folder while the move waited (the
// folder already listed the episode, with no place) and the one they had at the
// old folder never saw each other: the further one is kept, a finished one over
// any, whichever was saved last, and a tie keeps the new folder's. Denied: a
// play from the start at the new folder, though the newer save, replaces
// neither the place the listener had got to nor a finish.
func TestMovePodcastShowsKeepsTheFurtherPlace(t *testing.T) {
	const later = "2026-11-01T12:00:00Z" // after the old folder's save
	for _, tc := range []struct {
		name string
		old  *Progress // the old folder's, when not the fixture's (42 s)
		made Progress  // the new folder's
		want Progress  // the place kept: position, finished and device
	}{
		{"a fresh start is behind", nil,
			Progress{Position: 5, DeviceID: "tablet", UpdatedAt: later},
			Progress{Position: 42, DeviceID: "phone"}},
		{"further on at the new folder", nil,
			Progress{Position: 900, DeviceID: "tablet", UpdatedAt: later},
			Progress{Position: 900, DeviceID: "tablet"}},
		{"the same place", nil,
			Progress{Position: 42, DeviceID: "tablet", UpdatedAt: later},
			Progress{Position: 42, DeviceID: "tablet"}},
		{"a fresh start after a finish", &Progress{Position: 1720, Finished: true, DeviceID: "phone", UpdatedAt: "2026-11-01T11:00:00Z"},
			Progress{Position: 5, DeviceID: "tablet", UpdatedAt: later},
			Progress{Position: 1720, Finished: true, DeviceID: "phone"}},
		{"marked played at the new folder", nil,
			Progress{Position: 0, Finished: true, DeviceID: "tablet", UpdatedAt: later},
			Progress{Position: 0, Finished: true, DeviceID: "tablet"}},
		{"an older place at the new folder, further on", nil,
			Progress{Position: 900, DeviceID: "tablet", UpdatedAt: "2026-10-01T10:00:00Z"},
			Progress{Position: 900, DeviceID: "tablet"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newRenameFixture(t)
			save := func(at string, p Progress) {
				t.Helper()
				p.Ref, p.Duration = Ref{LibraryID: fx.lib, Path: at}, 1720
				if _, err := fx.c.SaveProgress(fx.ctx, fx.ann, p); err != nil {
					t.Fatal(err)
				}
			}
			old := Progress{Position: 42, DeviceID: "phone", UpdatedAt: "2026-11-01T10:30:00Z"}
			if tc.old != nil {
				old = *tc.old
			}
			save(fx.oldEpisode, old)
			save("Renamed/"+fx.ep, tc.made)
			if n, err := fx.c.MovePodcastShows(fx.ctx, fx.lib, []PodcastMove{{ShowID: fx.id, From: []string{"Example Show"}, To: "Renamed"}}, false); err != nil || n != 1 {
				t.Fatalf("move %d %v", n, err)
			}
			got, err := fx.c.GetProgress(fx.ctx, fx.ann, Ref{LibraryID: fx.lib, Path: "Renamed/" + fx.ep})
			if err != nil || got == nil {
				t.Fatalf("the merged place: %+v %v", got, err)
			}
			if got.Position != tc.want.Position || got.Finished != tc.want.Finished || got.DeviceID != tc.want.DeviceID {
				t.Fatalf("kept %v finished=%v by %s; want %v finished=%v by %s",
					got.Position, got.Finished, got.DeviceID, tc.want.Position, tc.want.Finished, tc.want.DeviceID)
			}
			// Not older than either save it replaces: a save a device still
			// holds of the place not kept is no newer than the row.
			newest := max(old.UpdatedAt, tc.made.UpdatedAt)
			if !sameInstant(t, got.UpdatedAt, newest) {
				t.Fatalf("stamped %s; want the newer save's %s", got.UpdatedAt, newest)
			}
			if left, err := fx.c.GetProgress(fx.ctx, fx.ann, Ref{LibraryID: fx.lib, Path: fx.oldEpisode}); err != nil || left != nil {
				t.Fatalf("a place left at the old folder: %+v %v", left, err)
			}
		})
	}
}

// sameInstant reports whether two RFC3339 stamps are one time.
func sameInstant(t *testing.T, a, b string) bool {
	t.Helper()
	at, err := time.Parse(time.RFC3339, a)
	if err != nil {
		t.Fatal(err)
	}
	bt, err := time.Parse(time.RFC3339, b)
	if err != nil {
		t.Fatal(err)
	}
	return at.Equal(bt)
}

// Denied: a move to a folder whose row is another show's (it changed since the
// caller looked) moves nothing.
func TestMovePodcastShowsRefusesAFolderHoldingAnotherShow(t *testing.T) {
	fx := newRenameFixture(t)
	indexShowAt(t, fx.c, fx.ctx, fx.lib, "Renamed", "0123456789abcdef")
	n, err := fx.c.MovePodcastShows(fx.ctx, fx.lib, []PodcastMove{{ShowID: fx.id, From: []string{"Example Show"}, To: "Renamed"}}, false)
	if err != nil || n != 0 {
		t.Fatalf("move %d %v", n, err)
	}
	got, err := fx.c.PodcastShow(fx.ctx, fx.lib, "Example Show", fx.ann)
	if err != nil || !got.Following || got.Retention.Mode != "archive" {
		t.Fatalf("the old folder lost its state: %+v %v", got, err)
	}
	if p, err := fx.c.GetProgress(fx.ctx, fx.ann, Ref{LibraryID: fx.lib, Path: fx.oldEpisode}); err != nil || p == nil {
		t.Fatalf("progress moved: %v", err)
	}
}

// Denied: the heart on a folder an unrelated show now holds under the old name
// in its own right (the name reused, that show followed there) is keyed by
// path alone and stays that show's; the moving show's own rows, which name its
// identity, still move.
func TestMovePodcastShowsLeavesAnotherShowsFolderHeart(t *testing.T) {
	fx := newRenameFixture(t)
	other := "0123456789abcdef"
	indexShowAt(t, fx.c, fx.ctx, fx.lib, "Example Show", other)
	cat := seedUserNamed(t, fx.c, fx.ctx, "cat")
	if err := fx.c.FollowPodcast(fx.ctx, cat, fx.lib, "Example Show", other); err != nil {
		t.Fatal(err)
	}
	if err := fx.c.AddFavourite(fx.ctx, cat, Ref{LibraryID: fx.lib, Path: "Example Show"}); err != nil {
		t.Fatal(err)
	}
	n, err := fx.c.MovePodcastShows(fx.ctx, fx.lib, []PodcastMove{{ShowID: fx.id, From: []string{"Example Show"}, To: "Renamed"}}, false)
	if err != nil || n != 1 {
		t.Fatalf("move %d %v", n, err)
	}
	favs, err := fx.c.ListAllFavourites(fx.ctx, cat, []Scope{{LibraryID: fx.lib, AllowAll: true}})
	if err != nil || len(favs) != 1 || favs[0].Path != "Example Show" {
		t.Fatalf("the other show's heart %+v %v", favs, err)
	}
	got, err := fx.c.PodcastShow(fx.ctx, fx.lib, "Renamed", fx.ann)
	if err != nil || !got.Following || got.Retention.Mode != "archive" {
		t.Fatalf("renamed show %+v %v", got, err)
	}
	kept, err := fx.c.PodcastShow(fx.ctx, fx.lib, "Example Show", cat)
	if err != nil || !kept.Following || kept.ShowID != other {
		t.Fatalf("the other show %+v %v", kept, err)
	}
}

// Two folders whose names were swapped by hand trade their shows' state in one
// call, a listener following both keeping both.
func TestMovePodcastShowsSwapsTwoFolders(t *testing.T) {
	c, ctx := newTestCatalog(t)
	lib, err := c.CreateLibrary(ctx, Library{Name: "Pods", Root: t.TempDir(), Kind: KindPodcasts})
	if err != nil {
		t.Fatal(err)
	}
	ann := seedUser(t, c, ctx)
	x, y := "a1b2c3d4e5f60718", "0123456789abcdef"
	indexShowAt(t, c, ctx, lib.ID, "A", x)
	indexShowAt(t, c, ctx, lib.ID, "B", y)
	for _, s := range []struct{ show, id, mode string }{{"A", x, "archive"}, {"B", y, "on_demand"}} {
		if err := c.FollowPodcast(ctx, ann, lib.ID, s.show, s.id); err != nil {
			t.Fatal(err)
		}
		if err := c.SetPodcastPolicy(ctx, lib.ID, s.show, s.id, &Policy{Mode: s.mode, Keep: 3, Days: 7}); err != nil {
			t.Fatal(err)
		}
	}
	// A heart on the show at "A": it goes with the show, as the other one is
	// in "A" only by the rename (its own follow and policy still at "B").
	if err := c.AddFavourite(ctx, ann, Ref{LibraryID: lib.ID, Path: "A"}); err != nil {
		t.Fatal(err)
	}
	indexShowAt(t, c, ctx, lib.ID, "A", y)
	indexShowAt(t, c, ctx, lib.ID, "B", x)
	// With unread too: each folder's other show moves off it in the call.
	n, err := c.MovePodcastShows(ctx, lib.ID, []PodcastMove{{ShowID: x, From: []string{"A"}, To: "B"}, {ShowID: y, From: []string{"B"}, To: "A"}}, true)
	if err != nil || n != 2 {
		t.Fatalf("swap %d %v", n, err)
	}
	if favs, err := c.ListAllFavourites(ctx, ann, []Scope{{LibraryID: lib.ID, AllowAll: true}}); err != nil || len(favs) != 1 || favs[0].Path != "B" {
		t.Fatalf("show heart %+v %v", favs, err)
	}
	for _, s := range []struct{ show, mode string }{{"A", "on_demand"}, {"B", "archive"}} {
		got, err := c.PodcastShow(ctx, lib.ID, s.show, ann)
		if err != nil || !got.Following || got.Retention.Mode != s.mode {
			t.Fatalf("%s: %+v %v", s.show, got, err)
		}
	}
}

// The poll fold: an outcome naming the folder the show was renamed to lands
// there once the old folder no longer holds the show; a copy still holding it
// keeps its own outcome.
func TestPodcastPollFoldFollowsARenamedFolder(t *testing.T) {
	fx := newRenameFixture(t)
	show := "Example Show"
	poll := bridge.Job{ID: 10, Kind: bridge.KindPodcastPoll, LibraryID: &fx.lib, Path: &show, State: bridge.StateDone,
		Params: json.RawMessage(`{"show_id":"` + fx.id + `","etag":"old-etag"}`), Result: json.RawMessage(`{"show_path":"Renamed","show_id":"` + fx.id + `","status":200,"etag":"new-etag","next_poll_seconds":3600}`)}
	// Both folders indexed (a copy, as far as the index knows): the queued one
	// keeps the outcome.
	if err := fx.c.FoldPodcastJob(fx.ctx, poll); err != nil {
		t.Fatal(err)
	}
	if st, _ := fx.c.PodcastState(fx.ctx, fx.lib, "Example Show"); st.ETag != "new-etag" {
		t.Fatalf("copy's state %+v", st)
	}
	if st, _ := fx.c.PodcastState(fx.ctx, fx.lib, "Renamed"); st.ETag != "" {
		t.Fatalf("holder's state changed by the copy's poll %+v", st)
	}
	if _, err := fx.c.MovePodcastShows(fx.ctx, fx.lib, []PodcastMove{{ShowID: fx.id, From: []string{"Example Show"}, To: "Renamed"}}, false); err != nil {
		t.Fatal(err)
	}
	poll.ID = 11
	poll.Result = json.RawMessage(`{"show_path":"Renamed","show_id":"` + fx.id + `","status":200,"etag":"newer-etag","next_poll_seconds":3600}`)
	if err := fx.c.FoldPodcastJob(fx.ctx, poll); err != nil {
		t.Fatal(err)
	}
	if st, _ := fx.c.PodcastState(fx.ctx, fx.lib, "Renamed"); st.ETag != "newer-etag" {
		t.Fatalf("renamed state %+v", st)
	}
	// Denied: an outcome naming a folder that holds another show folds nowhere.
	indexShowAt(t, fx.c, fx.ctx, fx.lib, "Other", "0123456789abcdef")
	poll.ID = 12
	poll.Result = json.RawMessage(`{"show_path":"Other","show_id":"` + fx.id + `","status":200,"etag":"wrong","next_poll_seconds":3600}`)
	if err := fx.c.FoldPodcastJob(fx.ctx, poll); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"Renamed", "Other"} {
		if st, _ := fx.c.PodcastState(fx.ctx, fx.lib, p); st.ETag == "wrong" {
			t.Fatalf("%s took another show's outcome", p)
		}
	}
}

// The fetch fold: a fetch queued at the old folder that the Bridge answered
// done where the folder is now (its outcome's path; a failure carries no path)
// lands on that episode once the show moved, clearing the backoff the move
// carried there.
func TestPodcastFetchFoldFollowsARenamedFolder(t *testing.T) {
	fx := newRenameFixture(t)
	if _, err := fx.c.MovePodcastShows(fx.ctx, fx.lib, []PodcastMove{{ShowID: fx.id, From: []string{"Example Show"}, To: "Renamed"}}, false); err != nil {
		t.Fatal(err)
	}
	f := showAt(t, "Renamed", "")
	old := fx.oldEpisode
	fetch := bridge.Job{ID: 20, Kind: bridge.KindPodcastFetch, LibraryID: &fx.lib, Path: &old, State: bridge.StateDone,
		Params: json.RawMessage(`{"show_id":"` + fx.id + `","episode_id":"` + f.Episodes[0].ID + `"}`),
		Result: json.RawMessage(`{"path":"Renamed/` + fx.ep + `","show_id":"` + fx.id + `","episode_id":"` + f.Episodes[0].ID + `","reused":true}`)}
	if err := fx.c.FoldPodcastJob(fx.ctx, fetch); err != nil {
		t.Fatal(err)
	}
	var failures int
	var last int64
	var code string
	var next sql.NullString
	if err := fx.c.db.QueryRowContext(fx.ctx, `SELECT failures,last_job_id,error_code,next_attempt_at FROM podcast_fetch_state WHERE library_id=? AND rel_path=? AND show_id=?`, fx.lib, "Renamed/"+fx.ep, fx.id).Scan(&failures, &last, &code, &next); err != nil || failures != 0 || last != 20 || code != "" || next.Valid {
		t.Fatalf("fetch state %d %d %q %v %v", failures, last, code, next, err)
	}
	var left int
	if err := fx.c.db.QueryRowContext(fx.ctx, `SELECT COUNT(*) FROM podcast_fetch_state WHERE rel_path=?`, fx.oldEpisode).Scan(&left); err != nil || left != 0 {
		t.Fatalf("fetch state at the old folder: %d %v", left, err)
	}
}

// A listener following at two old folders (a copy removed, then the show
// renamed) keeps one follow with the earlier date, not the date of the path
// that sorts first.
func TestMovePodcastShowsKeepsTheEarliestFollow(t *testing.T) {
	fx := newRenameFixture(t)
	if _, err := fx.c.db.ExecContext(fx.ctx, `UPDATE podcast_follows SET created_at='2026-01-01T00:00:00Z' WHERE user_id=?`, fx.ann); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.c.db.ExecContext(fx.ctx, `INSERT INTO podcast_follows(user_id,library_id,show_path,show_id,created_at) VALUES(?,?,'A copy',?,'2026-09-01T00:00:00Z')`, fx.ann, fx.lib, fx.id); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.c.MovePodcastShows(fx.ctx, fx.lib, []PodcastMove{{ShowID: fx.id, From: []string{"A copy", "Example Show"}, To: "Renamed"}}, false); err != nil {
		t.Fatal(err)
	}
	fx.checkMoved(t)
	var n int
	var at string
	if err := fx.c.db.QueryRowContext(fx.ctx, `SELECT COUNT(*),MIN(created_at) FROM podcast_follows WHERE user_id=?`, fx.ann).Scan(&n, &at); err != nil || n != 1 || at != "2026-01-01T00:00:00Z" {
		t.Fatalf("follows %d %s %v", n, at, err)
	}
}

// A fetch of a show folder renamed by hand, before any scan has moved the show:
// the Bridge finds the episode in the new folder and answers done with its path
// there. The queued episode is still absent, so clearing its backoff had the
// scheduler queue it again at once, a burst of fetches the Bridge answered
// with the same reuse (57 in a second in the live run). The done fold leaves
// it cooling down, its failures as they were.
func TestPodcastFetchDoneInAnotherFolderDoesNotRequeue(t *testing.T) {
	fx := newRenameFixture(t)
	show := PodcastWorkShow{Ref: Ref{LibraryID: fx.lib, Path: "Example Show"}, ShowID: fx.id, Policy: Policy{Mode: "archive"}}
	f := showAt(t, "Example Show", "")
	var episode string
	for _, e := range f.Episodes {
		if e.Path == fx.oldEpisode {
			episode = e.ID
		}
	}
	queued := func() bool {
		t.Helper()
		got, err := fx.c.PodcastFetchCandidates(fx.ctx, show)
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(got, func(c PodcastFetchCandidate) bool { return c.Path == fx.oldEpisode })
	}
	if !queued() {
		t.Fatal("the absent episode is not a fetch candidate before the fold")
	}
	old := fx.oldEpisode
	for id := int64(20); id < 23; id++ {
		done := bridge.Job{ID: id, Kind: bridge.KindPodcastFetch, LibraryID: &fx.lib, Path: &old, State: bridge.StateDone,
			Params: json.RawMessage(`{"show_id":"` + fx.id + `","episode_id":"` + episode + `"}`),
			Result: json.RawMessage(`{"path":"Renamed/` + fx.ep + `","show_id":"` + fx.id + `","episode_id":"` + episode + `","reused":true}`)}
		if err := fx.c.FoldPodcastJob(fx.ctx, done); err != nil {
			t.Fatal(err)
		}
		if queued() {
			t.Fatalf("job %d: the old folder's episode is queued again at once", id)
		}
	}
	var failures int
	var code string
	if err := fx.c.db.QueryRowContext(fx.ctx, `SELECT failures,error_code FROM podcast_fetch_state WHERE library_id=? AND rel_path=? AND show_id=?`, fx.lib, fx.oldEpisode, fx.id).Scan(&failures, &code); err != nil || failures != 2 || code != "timeout" {
		t.Fatalf("fetch state %d %q %v", failures, code, err)
	}
}

// With unread (the caller could not read every folder the root lists), a move
// to a folder carrying another identity's follow, feed state or policy waits:
// the folder not read may be where that show is now, and its own move still to
// come. Without unread it applies (that show is gone: its follow at the folder
// is replaced). A place there holds nothing, another show's (it stays on its
// file) or the moving show's own.
func TestMovePodcastShowsWithUnreadHoldsAMoveOverAnotherShowsState(t *testing.T) {
	other := "0123456789abcdef"
	const otherPlace = "Renamed/2025-01-01-other.mp3"
	for _, tc := range []struct {
		name string
		seed func(fx renameFixture) error
		held bool
	}{
		{"follow", func(fx renameFixture) error {
			return fx.c.FollowPodcast(fx.ctx, fx.ann, fx.lib, "Renamed", other)
		}, true},
		{"feed state", func(fx renameFixture) error {
			_, err := fx.c.db.ExecContext(fx.ctx, `INSERT INTO podcast_feed_state(library_id,show_path,show_id,etag) VALUES(?,'Renamed',?,'other')`, fx.lib, other)
			return err
		}, true},
		{"policy", func(fx renameFixture) error {
			_, err := fx.c.db.ExecContext(fx.ctx, `INSERT INTO podcast_policies(library_id,show_path,show_id,mode,keep,days,updated_at) VALUES(?,'Renamed',?,'on_demand',3,7,'2026-01-01T00:00:00Z')`, fx.lib, other)
			return err
		}, true},
		{"place", func(fx renameFixture) error {
			_, err := fx.c.SaveProgress(fx.ctx, fx.bob, Progress{Ref: Ref{LibraryID: fx.lib, Path: otherPlace}, Position: 9, Duration: 100, UpdatedAt: "2026-11-01T10:00:00Z"})
			return err
		}, false},
		{"own place", func(fx renameFixture) error {
			_, err := fx.c.SaveProgress(fx.ctx, fx.bob, Progress{Ref: Ref{LibraryID: fx.lib, Path: "Renamed/" + fx.ep}, Position: 9, Duration: 1720, UpdatedAt: "2026-11-01T10:00:00Z"})
			return err
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newRenameFixture(t)
			if err := tc.seed(fx); err != nil {
				t.Fatal(err)
			}
			move := []PodcastMove{{ShowID: fx.id, From: []string{"Example Show"}, To: "Renamed"}}
			want := 1
			if tc.held {
				want = 0
			}
			if n, err := fx.c.MovePodcastShows(fx.ctx, fx.lib, move, true); err != nil || n != want {
				t.Fatalf("unread move %d %v; want %d", n, err, want)
			}
			if !tc.held {
				if tc.name == "place" {
					fx.checkMoved(t)
					if p, err := fx.c.GetProgress(fx.ctx, fx.bob, Ref{LibraryID: fx.lib, Path: otherPlace}); err != nil || p == nil || p.Position != 9 {
						t.Fatalf("the other show's place %+v %v", p, err)
					}
				}
				return
			}
			if got, err := fx.c.PodcastShow(fx.ctx, fx.lib, "Example Show", fx.ann); err != nil || !got.Following {
				t.Fatalf("the held show's state moved: %+v %v", got, err)
			}
			if n, err := fx.c.MovePodcastShows(fx.ctx, fx.lib, move, false); err != nil || n != 1 {
				t.Fatalf("move %d %v", n, err)
			}
		})
	}
}

// Denied: a move to a folder carrying a follow of another identity indexed
// elsewhere, whose own move is not in the call (skipped: a copy, a path that
// can't be told), waits, so the listener's follow of that show stays. In one
// call with that show's own move off the folder, both apply.
func TestMovePodcastShowsHoldsAMoveOverAnIndexedShowsFollow(t *testing.T) {
	fx := newRenameFixture(t)
	other := "0123456789abcdef"
	// Its own episode files, as two shows have.
	f := showAt(t, "Third", other)
	for i := range f.Episodes {
		f.Episodes[i].Path = "Third/other-" + path.Base(f.Episodes[i].Path)
	}
	if _, err := fx.c.IndexPodcastShow(fx.ctx, fx.lib, "Third", "Third", "", "", f, nil, true, false); err != nil {
		t.Fatal(err)
	}
	cat := seedUserNamed(t, fx.c, fx.ctx, "cat")
	if err := fx.c.FollowPodcast(fx.ctx, cat, fx.lib, "Renamed", other); err != nil {
		t.Fatal(err)
	}
	move := PodcastMove{ShowID: fx.id, From: []string{"Example Show"}, To: "Renamed"}
	if n, err := fx.c.MovePodcastShows(fx.ctx, fx.lib, []PodcastMove{move}, false); err != nil || n != 0 {
		t.Fatalf("move %d %v", n, err)
	}
	var kept string
	if err := fx.c.db.QueryRowContext(fx.ctx, `SELECT show_id FROM podcast_follows WHERE user_id=? AND show_path='Renamed'`, cat).Scan(&kept); err != nil || kept != other {
		t.Fatalf("the other show's follow %q %v", kept, err)
	}
	n, err := fx.c.MovePodcastShows(fx.ctx, fx.lib, []PodcastMove{move, {ShowID: other, From: []string{"Renamed"}, To: "Third"}}, false)
	if err != nil || n != 2 {
		t.Fatalf("both moves %d %v", n, err)
	}
	fx.checkMoved(t)
	if got, err := fx.c.PodcastShow(fx.ctx, fx.lib, "Third", cat); err != nil || !got.Following {
		t.Fatalf("the other show at its folder %+v %v", got, err)
	}
}

// Denied: a move to a folder carrying the feed state or policy (no follow) of
// another identity indexed elsewhere, whose own move is not in the call,
// waits too: else the heart on that folder, keyed by path alone, would go to
// the moving show (podcastFolderStateOf), not with the other show when it
// moves. In one call with that show's own move both apply, the heart going
// with the other show.
func TestMovePodcastShowsHoldsAMoveOverAnIndexedShowsFeedState(t *testing.T) {
	fx := newRenameFixture(t)
	other := "0123456789abcdef"
	f := showAt(t, "Third", other)
	for i := range f.Episodes {
		f.Episodes[i].Path = "Third/other-" + path.Base(f.Episodes[i].Path)
	}
	if _, err := fx.c.IndexPodcastShow(fx.ctx, fx.lib, "Third", "Third", "", "", f, nil, true, false); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.c.db.ExecContext(fx.ctx, `INSERT INTO podcast_feed_state(library_id,show_path,show_id,etag) VALUES(?,'Renamed',?,'other')`, fx.lib, other); err != nil {
		t.Fatal(err)
	}
	cat := seedUserNamed(t, fx.c, fx.ctx, "cat")
	if err := fx.c.AddFavourite(fx.ctx, cat, Ref{LibraryID: fx.lib, Path: "Renamed"}); err != nil {
		t.Fatal(err)
	}
	move := PodcastMove{ShowID: fx.id, From: []string{"Example Show"}, To: "Renamed"}
	if n, err := fx.c.MovePodcastShows(fx.ctx, fx.lib, []PodcastMove{move}, false); err != nil || n != 0 {
		t.Fatalf("move %d %v", n, err)
	}
	n, err := fx.c.MovePodcastShows(fx.ctx, fx.lib, []PodcastMove{move, {ShowID: other, From: []string{"Renamed"}, To: "Third"}}, false)
	if err != nil || n != 2 {
		t.Fatalf("both moves %d %v", n, err)
	}
	fx.checkMoved(t)
	if favs, err := fx.c.ListAllFavourites(fx.ctx, cat, []Scope{{LibraryID: fx.lib, AllowAll: true}}); err != nil || len(favs) != 1 || favs[0].Path != "Third" {
		t.Fatalf("the other show's heart %+v %v", favs, err)
	}
	if st, err := fx.c.PodcastState(fx.ctx, fx.lib, "Third"); err != nil || st.ETag != "other" {
		t.Fatalf("the other show's feed state %+v %v", st, err)
	}
}

// PodcastPathKnown answers for an index row, a follow, feed state or a policy
// at the path, and for nothing else (another library's, an unknown name).
func TestPodcastPathKnown(t *testing.T) {
	fx := newRenameFixture(t)
	c, ctx := fx.c, fx.ctx
	other, err := c.CreateLibrary(ctx, Library{Name: "Other pods", Root: t.TempDir(), Kind: KindPodcasts})
	if err != nil {
		t.Fatal(err)
	}
	known := func(lib int64, show string) bool {
		t.Helper()
		got, err := c.PodcastPathKnown(ctx, lib, show)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if !known(fx.lib, "Renamed") || known(fx.lib, "lost+found") || known(other.ID, "Example Show") {
		t.Fatal("rows")
	}
	// Each kind of state alone at a path of its own, the row pruned.
	if err := c.PrunePodcastShows(ctx, fx.lib, []string{"Example Show"}); err != nil {
		t.Fatal(err)
	}
	for table, to := range map[string]string{"podcast_follows": "Followed", "podcast_feed_state": "Polled", "podcast_policies": "Kept"} {
		if _, err := c.db.ExecContext(ctx, `UPDATE `+table+` SET show_path=? WHERE library_id=? AND show_path=?`, to, fx.lib, "Example Show"); err != nil {
			t.Fatal(err)
		}
		if !known(fx.lib, to) {
			t.Errorf("state in %s not known", table)
		}
	}
	if known(fx.lib, "Example Show") {
		t.Fatal("known with nothing left")
	}
}

// PodcastMovesOverOthers answers for a move whose new folder carries the follow
// of another identity indexed nowhere, and not for one carrying only its own
// show's state, nothing, or another identity indexed elsewhere (which holds
// the move whatever the caller could read).
func TestPodcastMovesOverOthers(t *testing.T) {
	fx := newRenameFixture(t)
	c, ctx := fx.c, fx.ctx
	over := func(m PodcastMove) bool {
		t.Helper()
		got, err := c.PodcastMovesOverOthers(ctx, fx.lib, []PodcastMove{m})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	// Its own follows at the new folder (a merge) and a fresh folder hold no other.
	if over(PodcastMove{ShowID: fx.id, From: []string{"Renamed"}, To: "Example Show"}) ||
		over(PodcastMove{ShowID: fx.id, From: []string{"Example Show"}, To: "Renamed"}) {
		t.Fatal("over its own state")
	}
	if over(PodcastMove{ShowID: "fedcba9876543210", From: []string{"Elsewhere"}, To: "Example Show"}) {
		t.Fatal("an identity indexed elsewhere counted")
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO podcast_follows(user_id,library_id,show_path,show_id,created_at) VALUES(?,?,'Renamed','fedcba9876543210','2026-11-01T10:00:00Z')`, fx.ann, fx.lib); err != nil {
		t.Fatal(err)
	}
	if !over(PodcastMove{ShowID: fx.id, From: []string{"Example Show"}, To: "Renamed"}) {
		t.Fatal("another show's follow not seen")
	}
}

// PodcastShowIDs names each indexed folder with its row's identity.
func TestPodcastShowIDs(t *testing.T) {
	fx := newRenameFixture(t)
	ids, err := fx.c.PodcastShowIDs(fx.ctx, fx.lib)
	if err != nil || len(ids) != 2 || ids["Example Show"] != fx.id || ids["Renamed"] != fx.id {
		t.Fatalf("ids %v %v", ids, err)
	}
}

// A check's count of new episodes (status.new_episodes) is the last
// successful check's: 0 for a 304, null for a result with none (the fixture's
// poll) or a count below 0, kept by a failed check, carried by a show's move,
// null after a subscribe whatever it reports.
func TestPodcastCheckNewEpisodes(t *testing.T) {
	fx := newRenameFixture(t)
	show := "Example Show"
	id := int64(20)
	fold := func(state, result string) {
		t.Helper()
		id++
		j := followerPoll(fx.lib, id, state, "", nil)
		j.Result = json.RawMessage(`{"show_path":"Example Show","show_id":"` + fx.id + `",` + result + `}`)
		if err := fx.c.FoldPodcastJob(fx.ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	want := func(at string, n *int) PodcastStatus {
		t.Helper()
		got, err := fx.c.PodcastShow(fx.ctx, fx.lib, at, fx.ann)
		if err != nil {
			t.Fatal(err)
		}
		if (got.Status.NewEpisodes == nil) != (n == nil) || n != nil && *got.Status.NewEpisodes != *n {
			t.Fatalf("%s: new_episodes %v, want %v", at, got.Status.NewEpisodes, n)
		}
		return got.Status
	}
	two, zero := 2, 0
	want(show, nil)
	fold(bridge.StateDone, `"status":200,"etag":"e","next_poll_seconds":3600,"new_episodes":2`)
	want(show, &two)
	// Denied: a failure says nothing of the feed's episodes, so the count stays.
	fold(bridge.StateFailed, `"code":"timeout","message":"Timed out."`)
	if st := want(show, &two); st.Error == nil || st.Error.Code != "timeout" {
		t.Fatalf("the failure was not folded: %+v", st)
	}
	fold(bridge.StateDone, `"status":304,"etag":"e","next_poll_seconds":3600,"new_episodes":5`)
	want(show, &zero)
	fold(bridge.StateDone, `"status":200,"etag":"e","next_poll_seconds":3600,"new_episodes":-1`)
	want(show, nil)
	fold(bridge.StateDone, `"status":200,"etag":"e","next_poll_seconds":3600,"new_episodes":2`)
	if _, err := fx.c.MovePodcastShows(fx.ctx, fx.lib, []PodcastMove{{ShowID: fx.id, From: []string{show}, To: "Renamed"}}, false); err != nil {
		t.Fatal(err)
	}
	want("Renamed", &two)
	// A subscribe (a lost secret's repair) is no check of the followed feed:
	// null, whatever its result says.
	id++
	renamed := "Renamed"
	sub := bridge.Job{ID: id, Kind: bridge.KindPodcastSubscribe, LibraryID: &fx.lib, Path: &renamed, State: bridge.StateDone,
		Params: json.RawMessage(`{"show_id":"` + fx.id + `","show_path":"Renamed"}`),
		Result: json.RawMessage(`{"show_path":"Renamed","show_id":"` + fx.id + `","status":200,"etag":"e","next_poll_seconds":3600,"new_episodes":7}`)}
	if err := fx.c.FoldPodcastJob(fx.ctx, sub); err != nil {
		t.Fatal(err)
	}
	if st := want(renamed, nil); st.LastSuccess == nil {
		t.Fatalf("the subscribe was not folded: %+v", st)
	}
}
