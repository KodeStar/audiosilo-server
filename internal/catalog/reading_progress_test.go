package catalog

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

func base(v int64) *int64 { return &v }

// ResolvePlace is Sync v2's conflict rule: a save diverges only when a row is
// stored, a base is sent that isn't the stored version, and another device wrote
// the row or the base is 0 (saw nothing, whatever the device); a diverged save
// keeps the further place. One that saw another device's row applies whatever
// its clock says (server#746); any other is last-write-wins.
func TestResolvePlace(t *testing.T) {
	t.Parallel()
	const earlier, later = "2026-10-25T10:00:00Z", "2026-10-25T11:00:00Z"
	stored := &Place{Progression: 0.5, DeviceID: "phone", UpdatedAt: earlier, Version: 3}
	for _, tc := range []struct {
		name   string
		stored *Place
		in     Place
		base   *int64
		want   PlaceOutcome
	}{
		{"nothing stored", nil, Place{Progression: 0.1, DeviceID: "web", UpdatedAt: earlier, Version: 1}, base(7), PlaceApply},
		// Saw another device's row: applied, whatever the clocks say.
		{"saw the stored row, later", stored, Place{Progression: 0.2, DeviceID: "web", UpdatedAt: later, Version: 4}, base(3), PlaceApply},
		{"saw the stored row, a slow clock, further", stored, Place{Progression: 0.9, DeviceID: "web", UpdatedAt: "2026-10-25T09:00:00Z", Version: 4}, base(3), PlaceApply},
		{"saw the stored row, a slow clock, back", stored, Place{Progression: 0.1, DeviceID: "web", UpdatedAt: "2026-10-25T09:00:00Z", Version: 4}, base(3), PlaceApply},
		// The row's own device: its one clock orders its saves, whatever the base.
		{"the row's device on its version, later", stored, Place{Progression: 0.2, DeviceID: "phone", UpdatedAt: later, Version: 4}, base(3), PlaceApply},
		{"the row's device on its version, older", stored, Place{Progression: 0.9, DeviceID: "phone", UpdatedAt: "2026-10-25T09:00:00Z", Version: 4}, base(3), PlaceStale},
		{"same device, stale base", stored, Place{Progression: 0.1, DeviceID: "phone", UpdatedAt: later, Version: 4}, base(1), PlaceApply},
		{"same device, stale base, older", stored, Place{Progression: 0.9, DeviceID: "phone", UpdatedAt: "2026-10-25T09:00:00Z", Version: 4}, base(1), PlaceStale},
		{"no base sent, older", stored, Place{Progression: 0.9, DeviceID: "web", UpdatedAt: "2026-10-25T09:00:00Z", Version: 4}, nil, PlaceStale},
		{"no base sent, back", stored, Place{Progression: 0.1, DeviceID: "web", UpdatedAt: later, Version: 4}, nil, PlaceApply},
		{"same time, the version breaks the tie", stored, Place{Progression: 0.1, DeviceID: "web", UpdatedAt: earlier, Version: 4}, base(3), PlaceApply},
		// Diverged: the further place, whatever the times say.
		{"diverged, further", stored, Place{Progression: 0.7, DeviceID: "web", UpdatedAt: "2026-10-25T09:00:00Z", Version: 4}, base(2), PlaceApplyDiverged},
		{"diverged, behind", stored, Place{Progression: 0.3, DeviceID: "web", UpdatedAt: later, Version: 4}, base(2), PlaceKeepStored},
		{"diverged, level", stored, Place{Progression: 0.5, DeviceID: "web", UpdatedAt: later, Version: 4}, base(2), PlaceKeepStored},
		{"never saw a row, behind", stored, Place{Progression: 0.3, DeviceID: "web", UpdatedAt: later, Version: 4}, base(0), PlaceKeepStored},
		{"never saw a row, further", stored, Place{Progression: 0.6, DeviceID: "web", UpdatedAt: later, Version: 4}, base(0), PlaceApplyDiverged},
		// The same device on base 0 saw nothing (its places here were cleared): diverged too.
		{"same device saw nothing, behind", stored, Place{Progression: 0.01, DeviceID: "phone", UpdatedAt: later, Version: 4}, base(0), PlaceKeepStored},
		{"same device saw nothing, further", stored, Place{Progression: 0.6, DeviceID: "phone", UpdatedAt: later, Version: 4}, base(0), PlaceApplyDiverged},
		{"same device saw the row, back", stored, Place{Progression: 0.01, DeviceID: "phone", UpdatedAt: later, Version: 4}, base(3), PlaceApply},
		{"same device, no base sent, back", stored, Place{Progression: 0.01, DeviceID: "phone", UpdatedAt: later, Version: 4}, nil, PlaceApply},
		{"nothing stored, base 0", nil, Place{Progression: 0.01, DeviceID: "phone", UpdatedAt: earlier, Version: 1}, base(0), PlaceApply},
	} {
		if got := ResolvePlace(tc.stored, tc.in, tc.base); got != tc.want {
			t.Errorf("%s: ResolvePlace = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// readingFixture is the user-state fixture with reading-progress helpers.
type readingFixture struct{ *userStateFixture }

func newReadingFixture(t *testing.T) *readingFixture {
	t.Helper()
	return &readingFixture{newUserStateFixture(t, time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC))}
}

func (f *readingFixture) save(t *testing.T, user int64, in ReadingSave) (*ReadingProgress, *OtherPlace) {
	t.Helper()
	if in.Ref == (Ref{}) {
		in.Ref = f.ref("A/Book")
	}
	if err := CheckReadingSave(in); err != nil {
		t.Fatalf("CheckReadingSave(%+v): %v", in, err)
	}
	kept, other, err := f.c.SaveReadingProgress(t.Context(), user, in)
	if err != nil {
		t.Fatal(err)
	}
	return kept, other
}

func TestSaveReadingProgress(t *testing.T) {
	t.Parallel()
	f := newReadingFixture(t)
	ctx := t.Context()
	if p, err := f.c.GetReadingProgress(ctx, f.ann, f.ref("A/Book")); err != nil || p != nil {
		t.Fatalf("nothing saved yet = %+v, %v", p, err)
	}
	// The first save is version 1; its time is stored as fixed-width UTC.
	kept, other := f.save(t, f.ann, ReadingSave{CFI: "epubcfi(/6/4!/4/2/1:0)", Progression: 0.2, DeviceID: "phone",
		DeviceName: "Ann's phone", UpdatedAt: "2026-10-25T11:00:00+01:00", BaseVersion: base(0)})
	if other != nil || kept.Version != 1 || kept.UpdatedAt != "2026-10-25T10:00:00.000Z" || kept.DeviceName != "Ann's phone" {
		t.Fatalf("first save = %+v, other %+v", kept, other)
	}
	// The same device reads on: applied, version 2.
	kept, other = f.save(t, f.ann, ReadingSave{CFI: "epubcfi(/6/8!/4/2/1:0)", Progression: 0.4, DeviceID: "phone",
		DeviceName: "Ann's phone", UpdatedAt: "2026-10-25T10:05:00Z", BaseVersion: base(1)})
	if other != nil || kept.Version != 2 || kept.Progression != 0.4 {
		t.Fatalf("same device = %+v, other %+v", kept, other)
	}
	// An older save of the same device arriving late: the stored row echoed,
	// nothing offered.
	kept, other = f.save(t, f.ann, ReadingSave{CFI: "epubcfi(/6/2!/4/2/1:0)", Progression: 0.9, DeviceID: "phone",
		UpdatedAt: "2026-10-25T10:01:00Z", BaseVersion: base(2)})
	if other != nil || kept.Version != 2 || kept.Progression != 0.4 {
		t.Fatalf("stale save = %+v, other %+v", kept, other)
	}
	// Another device that never saw version 2 and is behind: the further place
	// stays, the save is offered back.
	kept, other = f.save(t, f.ann, ReadingSave{CFI: "epubcfi(/6/6!/4/2/1:0)", Progression: 0.3, DeviceID: "web",
		DeviceName: "Firefox", UpdatedAt: "2026-10-25T10:10:00Z", BaseVersion: base(1)})
	if kept.Version != 2 || kept.Progression != 0.4 || kept.DeviceID != "phone" ||
		other == nil || other.Progression != 0.3 || other.DeviceID != "web" || other.DeviceName != "Firefox" ||
		other.CFI != "epubcfi(/6/6!/4/2/1:0)" {
		t.Fatalf("diverged behind = %+v, other %+v", kept, other)
	}
	// ... and one that is further: applied, the stored place offered back.
	kept, other = f.save(t, f.ann, ReadingSave{CFI: "epubcfi(/6/12!/4/2/1:0)", Progression: 0.6, DeviceID: "web",
		DeviceName: "Firefox", UpdatedAt: "2026-10-25T10:11:00Z", BaseVersion: base(1)})
	if kept.Version != 3 || kept.Progression != 0.6 || kept.DeviceID != "web" ||
		other == nil || other.Progression != 0.4 || other.DeviceID != "phone" || other.DeviceName != "Ann's phone" {
		t.Fatalf("diverged further = %+v, other %+v", kept, other)
	}
	// Stay on purpose: the next save carries the returned version, so it moves back.
	kept, other = f.save(t, f.ann, ReadingSave{CFI: "epubcfi(/6/4!/4/2/1:0)", Progression: 0.1, DeviceID: "phone",
		UpdatedAt: "2026-10-25T10:12:00Z", BaseVersion: base(3)})
	if other != nil || kept.Version != 4 || kept.Progression != 0.1 {
		t.Fatalf("deliberate move back = %+v, other %+v", kept, other)
	}
	if got, _ := f.c.GetReadingProgress(ctx, f.ann, f.ref("A/Book")); got == nil || *got != *kept {
		t.Fatalf("stored = %+v, want %+v", got, kept)
	}
	// A far-future time is the server's.
	kept, _ = f.save(t, f.ann, ReadingSave{CFI: "epubcfi(/6/4!/4/2/1:0)", Progression: 0.15, DeviceID: "phone",
		UpdatedAt: "2099-01-01T00:00:00Z", BaseVersion: base(4)})
	if kept.UpdatedAt != "2026-10-25T12:00:00.000Z" {
		t.Fatalf("far-future updated_at stored as %q", kept.UpdatedAt)
	}
	// Another user's place is theirs alone.
	if p, _ := f.c.GetReadingProgress(ctx, f.bob, f.ref("A/Book")); p != nil {
		t.Fatalf("bob sees ann's place: %+v", p)
	}
}

// A device id outlives the places a client kept: signed out and back in, the
// same device opens at the start and saves on base 0. That save saw nothing, so
// its own place further on stays (offered back), and once it has seen that row
// (the version the answer gave) it moves back on purpose.
func TestSaveReadingProgressSameDeviceSawNothing(t *testing.T) {
	t.Parallel()
	f := newReadingFixture(t)
	kept, _ := f.save(t, f.ann, ReadingSave{CFI: "epubcfi(/6/4!/4/2/1:0)", Progression: 0.2, DeviceID: "phone",
		UpdatedAt: "2026-10-25T10:00:00Z", BaseVersion: base(0)})
	kept, other := f.save(t, f.ann, ReadingSave{CFI: "epubcfi(/6/40!/4/2/1:0)", Progression: 0.8, DeviceID: "phone",
		UpdatedAt: "2026-10-25T10:05:00Z", BaseVersion: base(kept.Version)})
	if other != nil || kept.Version != 2 || kept.Progression != 0.8 {
		t.Fatalf("same device on its version = %+v, other %+v", kept, other)
	}
	// Places cleared, the start saved on 0 later: the further place stays.
	kept, other = f.save(t, f.ann, ReadingSave{CFI: "epubcfi(/6/2!/4/2/1:0)", Progression: 0.01, DeviceID: "phone",
		UpdatedAt: "2026-10-25T11:00:00Z", BaseVersion: base(0)})
	if kept.Version != 2 || kept.Progression != 0.8 || other == nil || other.Progression != 0.01 || other.DeviceID != "phone" {
		t.Fatalf("same device saw nothing = %+v, other %+v", kept, other)
	}
	// Stay: the next save is made on version 2 and applies.
	kept, other = f.save(t, f.ann, ReadingSave{CFI: "epubcfi(/6/2!/4/2/1:0)", Progression: 0.02, DeviceID: "phone",
		UpdatedAt: "2026-10-25T11:01:00Z", BaseVersion: base(2)})
	if other != nil || kept.Version != 3 || kept.Progression != 0.02 {
		t.Fatalf("after Stay = %+v, other %+v", kept, other)
	}
}

// server#746: the phone's clock is 10 minutes slow. Once it has seen the
// tablet's place (Stay, Jump), each save it makes is kept, back or on, though
// dated before the tablet's. What it must not let in: the phone's own older
// save landing late (two saves in flight on one base), a request sent twice, a
// save of either device that never saw the row (the further kept), and one sent
// with no base.
func TestSaveReadingProgressSlowClock(t *testing.T) {
	t.Parallel()
	f := newReadingFixture(t)
	save := func(device string, pct float64, at string, b *int64) (*ReadingProgress, *OtherPlace) {
		t.Helper()
		return f.save(t, f.ann, ReadingSave{CFI: "epubcfi(/6/4!/4/2/1:" + strconv.Itoa(int(pct*1000)) + ")",
			Progression: pct, DeviceID: device, UpdatedAt: "2026-10-25T" + at + "Z", BaseVersion: b})
	}
	want := func(what string, kept *ReadingProgress, other *OtherPlace, device string, pct float64, version int64, offered bool) {
		t.Helper()
		if kept.DeviceID != device || kept.Progression != pct || kept.Version != version || (other != nil) != offered {
			t.Fatalf("%s: %+v, other %+v; want %s at %v, version %d, offered %v", what, kept, other, device, pct, version, offered)
		}
	}
	kept, other := save("tablet", 0.5, "12:00:00", base(0))
	want("the tablet", kept, other, "tablet", 0.5, 1, false)

	// Refused: the phone never saw the tablet's place.
	kept, other = save("phone", 0.3, "11:51:00", base(0))
	want("the phone before it saw the row", kept, other, "tablet", 0.5, 1, true)

	// Allowed: Stay, then reading on.
	kept, other = save("phone", 0.31, "11:51:10", base(1))
	want("the phone after Stay", kept, other, "phone", 0.31, 2, false)
	if kept.UpdatedAt != "2026-10-25T11:51:10.000Z" {
		t.Fatalf("stored at %s, want the phone's own time (its next saves compare with it)", kept.UpdatedAt)
	}
	// Refused: the save made before that one, on the same base, landing late.
	kept, other = save("phone", 0.3, "11:51:05", base(1))
	want("the phone's older save, late", kept, other, "phone", 0.31, 2, false)
	kept, other = save("phone", 0.32, "11:52:00", base(2))
	want("the phone reading on", kept, other, "phone", 0.32, 3, false)
	// Harmless: that save stored, sent again when its answer was lost.
	kept, other = save("phone", 0.32, "11:52:00", base(2))
	if kept.DeviceID != "phone" || kept.Progression != 0.32 || other != nil {
		t.Fatalf("the save sent twice: %+v, other %+v", kept, other)
	}
	// ... and one before it, sent again: refused.
	again, other := save("phone", 0.31, "11:51:10", base(1))
	want("an older save sent twice", again, other, "phone", 0.32, kept.Version, false)
	// Refused too on the row's own version: a player sends a save made on 0 on
	// the version its later save was answered with, so the base proves nothing.
	again, other = save("phone", 0.1, "11:51:30", base(kept.Version))
	want("an older save raised to the row's version", again, other, "phone", 0.32, kept.Version, false)
	// Refused: the tablet's queued save from before it saw any of this, and one
	// with no base dated before the row.
	again, other = save("tablet", 0.2, "12:00:30", base(1))
	want("the tablet, not having seen the phone's", again, other, "phone", 0.32, kept.Version, true)
	again, other = save("tablet", 0.2, "11:50:00", nil)
	want("an older save with no base", again, other, "phone", 0.32, kept.Version, false)
}

// The other way round: the tablet's clock is 4 minutes fast (a time kept as
// sent), and the phone, on the right time, moves back from its place. One
// faster than the server believes is stored at the server's time, and the
// device's next saves still follow.
func TestSaveReadingProgressFastClock(t *testing.T) {
	t.Parallel()
	f := newReadingFixture(t) // 12:00:00
	save := func(device string, pct float64, at time.Duration, b int64) *ReadingProgress {
		t.Helper()
		kept, _ := f.save(t, f.ann, ReadingSave{CFI: "epubcfi(/6/4!/4/2/1:0)", Progression: pct, DeviceID: device,
			UpdatedAt: f.clock.Add(at).Format(time.RFC3339Nano), BaseVersion: &b})
		return kept
	}
	if p := save("tablet", 0.5, 4*time.Minute, 0); p.UpdatedAt != "2026-10-25T12:04:00.000Z" {
		t.Fatalf("setup: %+v", p)
	}
	f.clock = f.clock.Add(10 * time.Second)
	if p := save("phone", 0.4, 0, 1); p.DeviceID != "phone" || p.Progression != 0.4 || p.Version != 2 {
		t.Fatalf("the phone moving back from a place dated ahead: %+v", p)
	}
	f.clock = f.clock.Add(10 * time.Second)
	for i, pct := range []float64{0.35, 0.36} { // an hour fast
		f.clock = f.clock.Add(time.Second)
		if p := save("tablet", pct, time.Hour, int64(2+i)); p.DeviceID != "tablet" || p.Progression != pct ||
			p.UpdatedAt != formatSessionTime(f.clock) {
			t.Fatalf("the tablet an hour fast, save %d: %+v", i, p)
		}
	}
}

// How slow the phone's clock is makes no difference once it has seen the
// tablet's place: 3 minutes, or 10.
func TestSaveReadingProgressSlowBy(t *testing.T) {
	t.Parallel()
	for _, slow := range []time.Duration{3 * time.Minute, 10 * time.Minute} {
		t.Run(slow.String(), func(t *testing.T) {
			t.Parallel()
			f := newReadingFixture(t)
			save := func(device string, pct float64, at time.Duration, b int64) (*ReadingProgress, *OtherPlace) {
				t.Helper()
				return f.save(t, f.ann, ReadingSave{CFI: "epubcfi(/6/4!/4/2/1:0)", Progression: pct, DeviceID: device,
					UpdatedAt: f.clock.Add(at).Format(time.RFC3339Nano), BaseVersion: &b})
			}
			save("tablet", 0.5, 0, 0)
			f.clock = f.clock.Add(10 * time.Second)
			if kept, other := save("phone", 0.3, -slow, 0); kept.DeviceID != "tablet" || other == nil {
				t.Fatalf("before it saw the tablet's place: %+v, other %+v", kept, other)
			}
			for i, pct := range []float64{0.3, 0.31, 0.2} { // Stay, reading on, back
				f.clock = f.clock.Add(10 * time.Second)
				if kept, other := save("phone", pct, -slow, int64(1+i)); kept.DeviceID != "phone" || kept.Progression != pct || other != nil {
					t.Fatalf("save %d: %+v, other %+v", i, kept, other)
				}
			}
		})
	}
}

func TestCheckReadingSave(t *testing.T) {
	t.Parallel()
	ok := ReadingSave{CFI: "epubcfi(/6/4!/4/2/1:0)", Progression: 0.5, DeviceID: "d", UpdatedAt: "2026-10-25T10:00:00Z"}
	if err := CheckReadingSave(ok); err != nil {
		t.Fatalf("a good save: %v", err)
	}
	for name, mod := range map[string]func(*ReadingSave){
		"no cfi":       func(s *ReadingSave) { s.CFI = "" },
		"not a cfi":    func(s *ReadingSave) { s.CFI = "/6/4!/4" },
		"cfi too long": func(s *ReadingSave) { s.CFI = "epubcfi(" + strings.Repeat("1", maxCFIBytes) + ")" },
		"below 0":      func(s *ReadingSave) { s.Progression = -0.01 },
		"above 1":      func(s *ReadingSave) { s.Progression = 1.01 },
		"bad time":     func(s *ReadingSave) { s.UpdatedAt = "yesterday" },
		"no time":      func(s *ReadingSave) { s.UpdatedAt = "" },
		// Year -1 in UTC: its stored form would be no RFC3339 time, and the save
		// would win last-write-wins on its version alone.
		"before year 1":   func(s *ReadingSave) { s.UpdatedAt = "0000-01-01T00:00:00+01:00" },
		"no device":       func(s *ReadingSave) { s.DeviceID = "" },
		"device too long": func(s *ReadingSave) { s.DeviceID = strings.Repeat("d", MaxDeviceIDBytes+1) },
		// KOReader's places are the kosync routes' alone (SaveKosyncPush).
		"a KOReader device": func(s *ReadingSave) { s.DeviceID = KoreaderDevicePrefix + "kobo" },
		"negative version":  func(s *ReadingSave) { s.BaseVersion = base(-1) },
	} {
		s := ok
		mod(&s)
		if err := CheckReadingSave(s); err == nil {
			t.Errorf("%s: CheckReadingSave accepted it", name)
		}
	}
	for _, edge := range []float64{0, 1} {
		s := ok
		s.Progression = edge
		if err := CheckReadingSave(s); err != nil {
			t.Errorf("progression %v: %v", edge, err)
		}
	}
}

// A move carries every reader's place to the book's new path; a place already
// there is replaced only by a newer one, under a version above both.
func TestReadingProgressMoves(t *testing.T) {
	t.Parallel()
	f := newReadingFixture(t)
	ctx := t.Context()
	f.save(t, f.ann, ReadingSave{Ref: f.ref("old/Book"), CFI: "epubcfi(/6/4!)", Progression: 0.4, DeviceID: "phone",
		UpdatedAt: "2026-10-25T10:00:00Z"})
	f.save(t, f.bob, ReadingSave{Ref: f.ref("old/Book"), CFI: "epubcfi(/6/8!)", Progression: 0.7, DeviceID: "tab",
		UpdatedAt: "2026-10-25T09:00:00Z"})
	f.save(t, f.bob, ReadingSave{Ref: f.ref("new/Book"), CFI: "epubcfi(/6/2!)", Progression: 0.1, DeviceID: "tab",
		UpdatedAt: "2026-10-25T09:30:00Z"})
	if err := f.c.MoveDurableState(ctx, f.lib, "old/Book", "new/Book"); err != nil {
		t.Fatal(err)
	}
	if p, _ := f.c.GetReadingProgress(ctx, f.ann, f.ref("old/Book")); p != nil {
		t.Fatalf("the old path still holds ann's place: %+v", p)
	}
	if p, _ := f.c.GetReadingProgress(ctx, f.ann, f.ref("new/Book")); p == nil || p.Progression != 0.4 || p.Version != 1 {
		t.Fatalf("ann's place moved = %+v", p)
	}
	// Bob's place at the new path is newer than the carried one: it stays.
	if p, _ := f.c.GetReadingProgress(ctx, f.bob, f.ref("new/Book")); p == nil || p.Progression != 0.1 || p.Version != 2 {
		t.Fatalf("bob's place after the move = %+v, want the newer 0.1 at version 2", p)
	}
	// A carried place newer than the one there replaces it, whole.
	f.save(t, f.bob, ReadingSave{Ref: f.ref("old/Two"), CFI: "epubcfi(/6/10!)", Progression: 0.8, DeviceID: "web",
		DeviceName: "Firefox", UpdatedAt: "2026-10-25T11:00:00Z"})
	f.save(t, f.bob, ReadingSave{Ref: f.ref("new/Two"), CFI: "epubcfi(/6/2!)", Progression: 0.2, DeviceID: "tab",
		DeviceName: "Tablet", UpdatedAt: "2026-10-25T10:00:00Z"})
	if err := f.c.MoveDurableState(ctx, f.lib, "old/Two", "new/Two"); err != nil {
		t.Fatal(err)
	}
	want := ReadingProgress{Ref: f.ref("new/Two"), CFI: "epubcfi(/6/10!)", Progression: 0.8, Version: 2,
		DeviceID: "web", DeviceName: "Firefox", UpdatedAt: "2026-10-25T11:00:00.000Z"}
	if p, _ := f.c.GetReadingProgress(ctx, f.bob, f.ref("new/Two")); p == nil || *p != want {
		t.Fatalf("bob's newer carried place = %+v, want %+v", p, want)
	}
}
