package catalog

import (
	"testing"
	"time"
)

// fe#421: a progress row carries the listen span that last placed it as its
// device sent it (Progress.LastSpan): the end on the device's own clock, never
// the batch's clock-corrected time the row is dated by, and the place on the
// device's timeline before the file remap. Every read carries it: the sync
// answer, GET progress and GET /me/progress.
func TestSyncLastSpanIsTheSpanAsSent(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	// The watch's clock reads 3 h behind, and its end has sub-millisecond digits.
	sentEnd := time.Date(2026, 10, 25, 4, 59, 30, 123456789, time.UTC)
	ev := f.listen("resume", 0, 600, 0, base(0))
	ev.StartedAt, ev.EndedAt = sentEnd.Add(-10*time.Minute).Format(time.RFC3339Nano), sentEnd.Format(time.RFC3339Nano)
	b := f.batch(t, "watch", ev)
	sent := f.clock.Add(-3 * time.Hour)
	b.SentAt = &sent
	a := f.sync(t, b)
	wantResult(t, a.Results[0], statusApplied, "")
	want := ListeningLastSpan{EndedAt: "2026-10-25T04:59:30.123Z", ToPos: 600}
	if len(a.Progress) != 1 || a.Progress[0].LastSpan == nil || *a.Progress[0].LastSpan != want {
		t.Fatalf("sync answer's row: %+v, want last span %+v", a.Progress, want)
	}
	p := f.progress(t)
	if p.LastSpan == nil || *p.LastSpan != want || p.UpdatedAt != "2026-10-25T07:59:30.123Z" {
		t.Fatalf("row: last span %+v, updated_at %s", p.LastSpan, p.UpdatedAt)
	}
	list, err := f.c.ListProgress(f.ctx, f.user, []Scope{{LibraryID: f.lib, AllowAll: true}})
	if err != nil || len(list) != 1 || list[0].LastSpan == nil || *list[0].LastSpan != want {
		t.Fatalf("GET /me/progress: %+v, %v", list, err)
	}
}

// Only a listen that moves the row is its last span: another device's span
// the row kept leaves the last one, a diverged span that was kept replaces it,
// and every other writer drops it (a finish, a PUT that keeps the version, an
// edit, a move), so the field is omitted.
func TestSyncLastSpanFollowsTheWritesThatPlaceTheRow(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t)
	first := f.listen("resume", 5000, 6000, 10*time.Minute, base(0))
	wantResult(t, f.syncOne(t, "watch", first), statusApplied, "")
	watchRow := f.progress(t)
	kept := watchRow.LastSpan
	if kept == nil || kept.ToPos != 6000 {
		t.Fatalf("first span: %+v", kept)
	}
	// The phone's cold start from behind: the watch's row stays, and its span with it.
	if r := f.syncOne(t, "phone", f.listen("resume", 100, 200, 5*time.Minute, base(0))); r.Status == statusApplied {
		t.Fatalf("a span behind the row applied: %+v", r)
	}
	if p := f.progress(t); p.Position != 6000 || p.LastSpan == nil || *p.LastSpan != *kept {
		t.Fatalf("after a kept row: position %v, last span %+v, want %+v", p.Position, p.LastSpan, kept)
	}
	// The phone moving on from the version it saw places the row: its span is the last.
	p := f.progress(t)
	wantResult(t, f.syncOne(t, "phone", f.listen("jump", 6000, 7000, 4*time.Minute, base(p.Version))), statusApplied, "")
	if p := f.progress(t); p.LastSpan == nil || p.LastSpan.ToPos != 7000 || p.DeviceID != "phone" {
		t.Fatalf("after the phone's span: %+v", p)
	}
	// The watch carrying on, further, from the version it saw: diverged from the
	// phone's row and kept as the event's, so its span is the last.
	res := f.syncOne(t, "watch", f.listen("jump", 7000, 7500, 3*time.Minute+30*time.Second, base(watchRow.Version)))
	if res.Status != statusDiverged || res.Kept != "event" {
		t.Fatalf("the watch's diverged span: %+v", res)
	}
	if p := f.progress(t); p.LastSpan == nil || p.LastSpan.ToPos != 7500 || p.DeviceID != "watch" {
		t.Fatalf("after the watch's diverged span: %+v", p)
	}

	wantResult(t, f.syncOne(t, "phone", f.finishEvent(EventFinish, 3*time.Minute)), statusApplied, "")
	if p := f.progress(t); p.LastSpan != nil {
		t.Fatalf("a finish kept the last span: %+v", p.LastSpan)
	}
	wantResult(t, f.syncOne(t, "phone", f.finishEvent(EventUnfinish, 2*time.Minute)), statusApplied, "")
	p = f.progress(t)
	wantResult(t, f.syncOne(t, "phone", f.listen("restart", 0, 300, time.Minute, base(p.Version))), statusApplied, "")
	p = f.progress(t)
	if p.LastSpan == nil || p.LastSpan.ToPos != 300 {
		t.Fatalf("after the restart: %+v", p.LastSpan)
	}
	// An old app's PUT that keeps the row's version (sent with it) still drops it.
	saved, err := f.c.SaveProgress(f.ctx, f.user, Progress{Ref: f.book, Position: 310, Duration: syncBookLen,
		Version: p.Version, DeviceID: "old-app", UpdatedAt: f.clock.Format(time.RFC3339)})
	if err != nil || saved.Version != p.Version || saved.LastSpan != nil {
		t.Fatalf("PUT echo: %+v, %v", saved, err)
	}
	if p := f.progress(t); p.LastSpan != nil {
		t.Fatalf("a PUT kept the last span: %+v", p.LastSpan)
	}
	// An edit drops one too.
	f.clock = f.clock.Add(time.Minute)
	p = f.progress(t)
	wantResult(t, f.syncOne(t, "phone", f.listen("jump", 310, 400, 0, base(p.Version))), statusApplied, "")
	if f.progress(t).LastSpan == nil {
		t.Fatal("no last span after a jump")
	}
	pos := 500.0
	if _, err := f.c.EditProgress(f.ctx, f.user, f.book, ProgressEdit{Position: &pos}, Scope{AllowAll: true}); err != nil {
		t.Fatal(err)
	}
	if p := f.progress(t); p.Position != 500 || p.LastSpan != nil {
		t.Fatalf("after an edit: position %v, last span %+v", p.Position, p.LastSpan)
	}
	// So does a move of the book (the carry), which keeps the place.
	f.clock = f.clock.Add(time.Minute)
	p = f.progress(t)
	wantResult(t, f.syncOne(t, "phone", f.listen("jump", 500, 600, 0, base(p.Version))), statusApplied, "")
	if f.progress(t).LastSpan == nil {
		t.Fatal("no last span after a jump")
	}
	moved := Ref{LibraryID: f.book.LibraryID, Path: f.book.Path + " (moved)"}
	if err := f.c.MoveDurableState(f.ctx, moved.LibraryID, f.book.Path, moved.Path); err != nil {
		t.Fatal(err)
	}
	if p, err := f.c.GetProgress(f.ctx, f.user, moved); err != nil || p == nil || p.Position != 600 || p.LastSpan != nil {
		t.Fatalf("after a move: %+v, %v", p, err)
	}
}
