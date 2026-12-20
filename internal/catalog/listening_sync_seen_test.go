package catalog

import (
	"testing"
	"time"
)

// server#746 in listening: a span whose base is the row's version was made
// after the row, so it applies though the row is dated later. The sync corrects
// its device's clock, but an old app's PUT keeps its own, up to 5 minutes ahead.

// aheadFixture is a row the tablet's old app wrote at 18000 with a clock 4
// minutes fast (version 1), which the phone has then seen.
func aheadFixture(t *testing.T) *syncFixture {
	t.Helper()
	f := newSyncFixture(t)
	if _, err := f.c.SaveProgress(f.ctx, f.user, Progress{Ref: f.book, Position: 18000, Duration: syncBookLen,
		PlaybackSpeed: 1, DeviceID: "tablet", UpdatedAt: f.clock.Add(4 * time.Minute).Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	if p := f.progress(t); p.Version != 1 || p.DeviceID != "tablet" {
		t.Fatalf("setup: %+v", p)
	}
	return f
}

func TestSyncSpanOnARowDatedAhead(t *testing.T) {
	t.Parallel()
	f := aheadFixture(t)
	rowAt := f.progress(t).UpdatedAt
	// Refused: spans that never saw the row (the further kept), and the backstop
	// still holds a resume far behind it, seen or not.
	wantKept(t, f.syncOne(t, "watch", f.listen("jump", 9000, 9010, 30*time.Second, base(0))))
	wantResult(t, f.syncOne(t, "phone", f.listen("resume", 100, 160, 30*time.Second, base(1))), statusNotApplied, reasonResumeBehind)
	if p := f.progress(t); p.Position != 18000 || p.Version != 1 {
		t.Fatalf("after the refused spans: %+v", p)
	}
	// Allowed: the phone moves back on purpose and listens on. The row keeps its
	// later time (an old app's PUT dated in between can't win).
	late := f.listen("moved_back", 11000, 11010, 25*time.Second, base(1))
	back := f.listen("moved_back", 12000, 12010, 20*time.Second, base(1))
	wantResult(t, f.syncOne(t, "phone", back), statusApplied, "")
	if p := f.progress(t); p.Position != 12010 || p.DeviceID != "phone" || p.Version != 2 || p.UpdatedAt != rowAt {
		t.Fatalf("after the move back: %+v, want 12010 at version 2, dated %s", p, rowAt)
	}
	// Refused: the span before it, on the same base, landing in a later POST;
	// and the same event again.
	wantResult(t, f.syncOne(t, "phone", late), statusNotApplied, reasonOlder)
	wantResult(t, f.syncOne(t, "phone", back), statusDuplicate, "")
	wantResult(t, f.syncOne(t, "phone", f.listen("continue", 12010, 12020, 10*time.Second, base(2))), statusApplied, "")
	if p := f.progress(t); p.Position != 12020 || p.Version != 3 {
		t.Fatalf("after listening on: %+v", p)
	}
	// Refused: an older span of the row's own device on the row's very version.
	wantResult(t, f.syncOne(t, "phone", f.listen("jump", 30000, 30010, 5*time.Minute, base(3))), statusNotApplied, reasonOlder)
}

// A Stay on the very version the row has wins and holds it, whatever the row's
// time (here 4 minutes ahead, past staySlack); one on a version the row has
// left still needs the slack.
func TestSyncStayOnARowDatedAhead(t *testing.T) {
	t.Parallel()
	f := aheadFixture(t)
	wantResult(t, f.syncOne(t, "phone", f.stay(12000, 0, base(1))), statusApplied, "")
	if p := f.progress(t); p.Position != 12000 || p.DeviceID != "phone" || f.stayVersion(t, f.book) != 2 {
		t.Fatalf("after the Stay: %+v stay %d", p, f.stayVersion(t, f.book))
	}
	// Held: the tablet's backlog from before it, further on.
	wantKept(t, f.syncOne(t, "tablet", f.listen("continue", 18000, 18060, 0, base(1))))

	g := aheadFixture(t)
	if _, err := g.c.SaveProgress(g.ctx, g.user, Progress{Ref: g.book, Position: 18015, Duration: syncBookLen,
		PlaybackSpeed: 1, DeviceID: "tablet", UpdatedAt: g.clock.Add(4*time.Minute + 15*time.Second).Format(time.RFC3339)}); err != nil {
		t.Fatal(err)
	}
	wantKept(t, g.syncOne(t, "phone", g.stay(12000, 0, base(1))))
	if p := g.progress(t); p.Position != 18015 || g.stayVersion(t, g.book) != 0 {
		t.Fatalf("a Stay on a version the row has left: %+v stay %d", p, g.stayVersion(t, g.book))
	}
}

// The row's own device's Stay is not taken at its base's word: one made long
// before its last span is a plain jump, older than that span, though its base is
// the row's version. One made after it wins, also on a row that kept the later
// time of another device's fast clock.
func TestSyncStayOnItsOwnRow(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	wantResult(t, f.syncOne(t, "phone", f.listen("resume", 5000, 6000, 0, base(0))), statusApplied, "")
	wantResult(t, f.syncOne(t, "phone", f.stay(1000, 30*time.Minute, base(1))), statusNotApplied, reasonOlder)
	if p := f.progress(t); p.Position != 6000 || p.Version != 1 || f.stayVersion(t, f.book) != 0 {
		t.Fatalf("after the old Stay: %+v stay %d", p, f.stayVersion(t, f.book))
	}

	g := aheadFixture(t)
	wantResult(t, g.syncOne(t, "phone", g.listen("moved_back", 12000, 12010, 20*time.Second, base(1))), statusApplied, "")
	wantResult(t, g.syncOne(t, "phone", g.stay(12010, 0, base(2))), statusApplied, "")
	if p := g.progress(t); p.Position != 12010 || g.stayVersion(t, g.book) != 3 {
		t.Fatalf("after the Stay on the row dated ahead: %+v stay %d", p, g.stayVersion(t, g.book))
	}
}

// A version names one write, or a base could name a place its device never
// saw: an app's PUT sending the version it last read (as the API says to) is
// stored above it, so the phone that had seen that version diverges from the
// PUT's place and the further one stays. A higher one sent is kept.
func TestSavePutRaisesTheVersion(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	wantResult(t, f.syncOne(t, "phone", f.listen("resume", 5000, 6000, 10*time.Minute, base(0))), statusApplied, "")
	put := func(pos float64, version int64) *Progress {
		t.Helper()
		f.clock = f.clock.Add(time.Minute)
		p, err := f.c.SaveProgress(f.ctx, f.user, Progress{Ref: f.book, Position: pos, Duration: syncBookLen,
			PlaybackSpeed: 1, DeviceID: "script", Version: version, UpdatedAt: f.clock.Format(time.RFC3339)})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if p := put(9000, 1); p.Position != 9000 || p.Version != 2 {
		t.Fatalf("a PUT on the row's version: %+v, want version 2", p)
	}
	wantKept(t, f.syncOne(t, "watch", f.listen("jump", 100, 110, 0, base(1))))
	if p := put(9100, 9); p.Version != 9 {
		t.Fatalf("a PUT sending a higher version: %+v, want 9", p)
	}
}

// A base at the row's version can be newer than its span: a player closes a
// span that a killed app or tab left open on the version acknowledged since, so
// it names a place the listener had not seen. The sync corrects the span's time,
// and a row whose own time is the server's (a sync's, an edit's) or an old app's
// (at most 5 minutes ahead) can't have been seen by a span that ended before it:
// refused as an older one, a Stay too.
func TestSyncSpanEndedBeforeTheRowItNames(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name  string
		write func(*testing.T, *syncFixture) // the tablet's place or an edit, now
		ago   time.Duration                  // how long before it the phone's spans ended
	}{
		{"a sync's", func(t *testing.T, f *syncFixture) {
			wantResult(t, f.syncOne(t, "tablet", f.listen("jump", 8000, 8010, 0, base(1))), statusApplied, "")
		}, 10 * time.Second},
		{"an edit's", func(t *testing.T, f *syncFixture) {
			pos := 8010.0
			if _, err := f.c.EditProgress(f.ctx, f.user, f.book, ProgressEdit{Position: &pos}, Scope{AllowAll: true}); err != nil {
				t.Fatal(err)
			}
		}, 10 * time.Second},
		{"an old app's PUT", func(t *testing.T, f *syncFixture) {
			if _, err := f.c.SaveProgress(f.ctx, f.user, Progress{Ref: f.book, Position: 8010, Duration: syncBookLen,
				PlaybackSpeed: 1, DeviceID: "tablet", UpdatedAt: f.clock.Format(time.RFC3339Nano)}); err != nil {
				t.Fatal(err)
			}
		}, 10 * time.Minute},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			f := newSyncFixture(t)
			wantResult(t, f.syncOne(t, "tablet", f.listen("resume", 7000, 7010, time.Hour, base(0))), statusApplied, "")
			row.write(t, f)
			for _, to := range []float64{1000, 20000} { // behind the row and ahead of it
				wantResult(t, f.syncOne(t, "phone", f.listen("jump", to-10, to, row.ago, base(2))), statusNotApplied, reasonOlder)
			}
			wantResult(t, f.syncOne(t, "phone", f.stay(1000, row.ago+staySlack, base(2))), statusNotApplied, reasonOlder)
			if p := f.progress(t); p.Position != 8010 || p.Version != 2 || f.stayVersion(t, f.book) != 0 {
				t.Fatalf("after the spans from before it: %+v stay %d", p, f.stayVersion(t, f.book))
			}
			// One that ended after the row did see it.
			wantResult(t, f.syncOne(t, "phone", f.listen("jump", 990, 1000, 0, base(2))), statusApplied, "")
		})
	}
}
