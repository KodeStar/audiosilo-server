package catalog

import (
	"testing"
	"time"
)

// kosyncFixture is the reading fixture with ann's reader tokens.
type kosyncFixture struct {
	*readingFixture
	kobo, boox int64 // ann's reader tokens
	bobs       int64 // bob's
}

func newKosyncFixture(t *testing.T) *kosyncFixture {
	t.Helper()
	f := &kosyncFixture{readingFixture: newReadingFixture(t)}
	token := func(user int64, hash string) int64 {
		t.Helper()
		res, err := f.c.db.ExecContext(t.Context(),
			`INSERT INTO tokens(user_id, token_hash, kind, device_name, created_at) VALUES(?, ?, 'reader', 'Kobo', 't')`, user, hash)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	f.kobo, f.boox, f.bobs = token(f.ann, "h1"), token(f.ann, "h2"), token(f.bob, "h3")
	return f
}

// push saves a KOReader push by ann's token tok, its CFI cfi ("" for an
// XPointer that converted to nothing), and returns whether it was stored.
func (f *kosyncFixture) push(t *testing.T, tok int64, cfi string, pct float64, progress string) bool {
	t.Helper()
	f.clock = f.clock.Add(time.Minute)
	stored, err := f.c.SaveKosyncPush(t.Context(), f.ann, KosyncPush{TokenID: tok, Ref: f.ref("A/Book"),
		Document: "ae2666c78baed5346c8084413e9ce345", Device: "Kobo Clara", DeviceID: "DEV1", Progress: progress,
		Percentage: pct, CFI: cfi, DeviceName: "Kobo"})
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

func (f *kosyncFixture) place(t *testing.T, tok int64) *KosyncPlace {
	t.Helper()
	p, err := f.c.GetKosyncPlace(t.Context(), tok, f.ref("A/Book"))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (f *kosyncFixture) reading(t *testing.T) *ReadingProgress {
	t.Helper()
	p, err := f.c.GetReadingProgress(t.Context(), f.ann, f.ref("A/Book"))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// A push goes through ResolvePlace on the base its token last saw: the first
// push diverges from a reader's place (the further kept), a push after a pull
// is last-write-wins, an older push after a newer reader save keeps the reader's
// place, and the token's row keeps every kept push verbatim with the version it
// wrote, a push not kept leaving it as it was. The place carries KOReader's
// device and source.
func TestSaveKosyncPush(t *testing.T) {
	t.Parallel()
	f := newKosyncFixture(t)
	ctx := t.Context()
	// The web reader is at 0.6.
	f.save(t, f.ann, ReadingSave{CFI: "epubcfi(/6/20!/4/2/1:0)", Progression: 0.6, DeviceID: "web",
		DeviceName: "Firefox", UpdatedAt: "2026-10-25T12:00:00Z", BaseVersion: base(1)})
	// First push, behind, on no base: diverged, the reader's place stays.
	x1 := "/body/DocFragment[21]/body/div/p[12]/text().650"
	if f.push(t, f.kobo, "epubcfi(/6/42!/4/2/26/1:650)", 0.5, x1) {
		t.Fatal("a first push behind the reader's place was stored")
	}
	if r := f.reading(t); r.DeviceID != "web" || r.Version != 1 {
		t.Fatalf("after a diverged push behind: %+v", r)
	}
	if p := f.place(t, f.kobo); p != nil {
		t.Fatalf("its row = %+v, want none: a push not kept is not remembered", p)
	}
	// First push, further: diverged, KOReader's further place kept.
	x2 := "/body/DocFragment[25]/body/div/p[4]/text().64"
	if !f.push(t, f.kobo, "epubcfi(/6/50!/4/2/8/1:64)", 0.81, x2) {
		t.Fatal("a diverged push further on was not stored")
	}
	r := f.reading(t)
	if r.DeviceID != KoreaderDevicePrefix+"DEV1" || r.DeviceName != "Kobo" || r.Source != SourceKoreader || r.Version != 2 || r.CFI != "epubcfi(/6/50!/4/2/8/1:64)" {
		t.Fatalf("after a push further on: %+v", r)
	}
	if p := f.place(t, f.kobo); p.WroteVersion != 2 || p.SeenVersion != 2 || p.Progress != x2 || p.Device != "Kobo Clara" {
		t.Fatalf("its row = %+v, want the push verbatim, wrote and seen 2", p)
	}
	// The same token goes back on purpose (it saw version 2): last-write-wins.
	if !f.push(t, f.kobo, "epubcfi(/6/42!/4/2/26/1:650)", 0.5, x1) {
		t.Fatal("a push on the version the token wrote was not stored")
	}
	// The web reader moves on (version 4); the token pulls it.
	f.save(t, f.ann, ReadingSave{CFI: "epubcfi(/6/60!/4/2/1:0)", Progression: 0.9, DeviceID: "web",
		UpdatedAt: "2026-10-25T13:00:00Z", BaseVersion: base(3)})
	if err := f.c.MarkKosyncSeen(ctx, f.ann, f.kobo, f.ref("A/Book"), "ae2666c78baed5346c8084413e9ce345", 4); err != nil {
		t.Fatal(err)
	}
	// A push after the pull, behind: last-write-wins, stored.
	if !f.push(t, f.kobo, "epubcfi(/6/42!/4/2/26/1:650)", 0.5, x1) {
		t.Fatal("a push after a pull was not stored")
	}
	// The web reader saves further (version 6); the token, offline, pushes an
	// older place on the version it last saw (5): the reader's place stays,
	// and the token's row keeps its kept push (5) and the version it saw
	// (KOReader never read the newer one).
	f.save(t, f.ann, ReadingSave{CFI: "epubcfi(/6/60!/4/2/1:0)", Progression: 0.95, DeviceID: "web",
		UpdatedAt: "2026-10-25T14:00:00Z", BaseVersion: base(5)})
	if f.push(t, f.kobo, "epubcfi(/6/44!/4/2/1:0)", 0.55, "/body/DocFragment[22]/body/div.0") {
		t.Fatal("an offline push behind a newer reader save was stored")
	}
	if r := f.reading(t); r.DeviceID != "web" || r.Progression != 0.95 || r.Version != 6 {
		t.Fatalf("after the offline push: %+v", r)
	}
	kept := f.place(t, f.kobo)
	if kept.WroteVersion != 5 || kept.SeenVersion != 5 || kept.Progress != x1 || kept.Percentage != 0.5 {
		t.Fatalf("its row = %+v, want its kept push, wrote and seen 5", kept)
	}
	// An XPointer that converts to nothing leaves the place and the row alone.
	if f.push(t, f.kobo, "", 0.99, "/body/DocFragment[99]/body/p.0") {
		t.Fatal("a push with no CFI was stored")
	}
	if r := f.reading(t); r.Version != 6 {
		t.Fatalf("a push with no CFI moved the place: %+v", r)
	}
	if p := f.place(t, f.kobo); *p != *kept {
		t.Fatalf("its row = %+v, want %+v", p, kept)
	}
	// Another token of ann's has a row of its own.
	if p := f.place(t, f.boox); p != nil {
		t.Fatalf("the other token has a row: %+v", p)
	}
}

// A push after the token saw a place whose time a player's clock wrote ahead
// of the server's (within the skew a save may have) is still the newer write:
// stored, stamped after that place, never dropped as older.
func TestKosyncPushAfterClockAhead(t *testing.T) {
	t.Parallel()
	f := newKosyncFixture(t)
	ctx := t.Context()
	// The reader's clock runs 4 minutes ahead of the server's.
	ahead := f.clock.Add(4 * time.Minute).Format(time.RFC3339)
	kept, _ := f.save(t, f.ann, ReadingSave{CFI: "epubcfi(/6/20!/4/2/1:0)", Progression: 0.6, DeviceID: "web",
		UpdatedAt: ahead, BaseVersion: base(0)})
	if err := f.c.MarkKosyncSeen(ctx, f.ann, f.kobo, f.ref("A/Book"), "ae2666c78baed5346c8084413e9ce345", kept.Version); err != nil {
		t.Fatal(err)
	}
	// A minute later by the server's clock, KOReader goes back on purpose.
	if !f.push(t, f.kobo, "epubcfi(/6/8!/4/2/1:0)", 0.3, "/body/DocFragment[4]/body/p.0") {
		t.Fatal("a push after a pull lost to a player's clock running ahead")
	}
	if r := f.reading(t); r.Progression != 0.3 || r.UpdatedAt <= kept.UpdatedAt {
		t.Fatalf("after the push: %+v (the reader's place at %s)", r, kept.UpdatedAt)
	}
}

// Denied: a push or a pull's mark by a token revoked since the request's
// check, or by a token that isn't the user's, stores nothing; a revoke takes
// the token's rows.
func TestKosyncRevokedTokenStoresNothing(t *testing.T) {
	t.Parallel()
	f := newKosyncFixture(t)
	ctx := t.Context()
	if !f.push(t, f.kobo, "epubcfi(/6/4!/4/2/1:0)", 0.2, "/body/DocFragment[2]/body/p.0") {
		t.Fatal("setup push not stored")
	}
	if f.place(t, f.kobo) == nil {
		t.Fatal("setup: no row")
	}
	// bob's token pushing as ann: nothing.
	if f.push(t, f.bobs, "epubcfi(/6/8!/4/2/1:0)", 0.4, "/body/DocFragment[4]/body/p.0") {
		t.Fatal("another person's token stored a place")
	}
	if err := f.c.MarkKosyncSeen(ctx, f.ann, f.bobs, f.ref("A/Book"), "d", 1); err != nil {
		t.Fatal(err)
	}
	if p := f.place(t, f.bobs); p != nil {
		t.Fatalf("another person's token has a row: %+v", p)
	}
	if _, err := f.c.db.ExecContext(ctx, `UPDATE tokens SET revoked = 1 WHERE id = ?`, f.kobo); err != nil {
		t.Fatal(err)
	}
	if f.place(t, f.kobo) != nil {
		t.Fatal("a revoked token's row stayed")
	}
	if f.push(t, f.kobo, "epubcfi(/6/8!/4/2/1:0)", 0.4, "/body/DocFragment[4]/body/p.0") {
		t.Fatal("a revoked token stored a place")
	}
	if err := f.c.MarkKosyncSeen(ctx, f.ann, f.kobo, f.ref("A/Book"), "d", 1); err != nil {
		t.Fatal(err)
	}
	if p := f.place(t, f.kobo); p != nil {
		t.Fatalf("a revoked token has a row again: %+v", p)
	}
	if r := f.reading(t); r.Version != 1 {
		t.Fatalf("the place moved: %+v", r)
	}
}

// A pull's mark makes a row holding no push, then moves only its seen version;
// the echo finds the row whose push stored the version asked, for that device
// and document only.
func TestKosyncSeenAndEcho(t *testing.T) {
	t.Parallel()
	f := newKosyncFixture(t)
	ctx := t.Context()
	ref := f.ref("A/Book")
	if err := f.c.MarkKosyncSeen(ctx, f.ann, f.boox, ref, "doc1", 3); err != nil {
		t.Fatal(err)
	}
	if p := f.place(t, f.boox); p == nil || p.SeenVersion != 3 || p.WroteVersion != 0 || p.Progress != "" || p.Document != "doc1" {
		t.Fatalf("a pull's new row = %+v", p)
	}
	x := "/body/DocFragment[3]/body/div/p[10]/text().561"
	if !f.push(t, f.kobo, "epubcfi(/6/6!/4/2/22/1:561)", 0.1, x) {
		t.Fatal("push not stored")
	}
	echo, err := f.c.KosyncEcho(ctx, f.ann, ref, "DEV1", 1, "ae2666c78baed5346c8084413e9ce345")
	if err != nil || echo == nil || echo.Progress != x || echo.TokenID != f.kobo {
		t.Fatalf("echo = %+v %v", echo, err)
	}
	for name, q := range map[string]struct {
		user    int64
		device  string
		version int64
		doc     string
	}{
		"another device":   {f.ann, "DEV2", 1, "ae2666c78baed5346c8084413e9ce345"},
		"another version":  {f.ann, "DEV1", 2, "ae2666c78baed5346c8084413e9ce345"},
		"another document": {f.ann, "DEV1", 1, "15dd3107f199ca36c96cde18893e6073"},
		"another person":   {f.bob, "DEV1", 1, "ae2666c78baed5346c8084413e9ce345"},
		"no version":       {f.ann, "", 0, ""},
	} {
		if echo, err := f.c.KosyncEcho(ctx, q.user, ref, q.device, q.version, q.doc); err != nil || echo != nil {
			t.Errorf("%s: echo = %+v %v, want none", name, echo, err)
		}
	}
}

// A pull into another copy of the ebook makes the row that copy's: the push it
// held, the other copy's words, is dropped, so neither copy is echoed the
// other's, and the other copy's next push has no base (the further place kept).
func TestKosyncSeenInAnotherCopy(t *testing.T) {
	t.Parallel()
	f := newKosyncFixture(t)
	ctx, ref := t.Context(), f.ref("A/Book")
	const pushed, other = "ae2666c78baed5346c8084413e9ce345", "15dd3107f199ca36c96cde18893e6073"
	if !f.push(t, f.kobo, "epubcfi(/6/20!/4/2/1:0)", 0.6, "/body/DocFragment[10]/body/p.0") {
		t.Fatal("setup push not stored")
	}
	// The same copy pulling keeps its push.
	if err := f.c.MarkKosyncSeen(ctx, f.ann, f.kobo, ref, pushed, 1); err != nil {
		t.Fatal(err)
	}
	if p := f.place(t, f.kobo); p.Progress == "" || p.WroteVersion != 1 {
		t.Fatalf("after its own pull: %+v", p)
	}
	if err := f.c.MarkKosyncSeen(ctx, f.ann, f.kobo, ref, other, 1); err != nil {
		t.Fatal(err)
	}
	if p := f.place(t, f.kobo); p.Document != other || p.SeenVersion != 1 || p.WroteVersion != 0 || p.Progress != "" || p.Percentage != 0 {
		t.Fatalf("after the other copy's pull: %+v", p)
	}
	for _, doc := range []string{pushed, other} {
		if echo, err := f.c.KosyncEcho(ctx, f.ann, ref, "DEV1", 1, doc); err != nil || echo != nil {
			t.Fatalf("%s is echoed %+v %v", doc, echo, err)
		}
	}
	if f.push(t, f.kobo, "epubcfi(/6/8!/4/2/1:0)", 0.2, "/body/DocFragment[4]/body/p.0") {
		t.Fatal("a push from the copy that saw nothing moved the place back")
	}
}

// A pull answered just before the token's own push lands marks the older version
// seen after it. The place is still the pushing device's own, so it may go back
// within the chapter (last-write-wins, as ResolvePlace has it); another device's
// place since is one it never saw.
func TestKosyncOwnPlaceOnAnOlderSeenVersion(t *testing.T) {
	t.Parallel()
	f := newKosyncFixture(t)
	const doc = "ae2666c78baed5346c8084413e9ce345"
	seen := func(version int64) {
		t.Helper()
		if err := f.c.MarkKosyncSeen(t.Context(), f.ann, f.kobo, f.ref("A/Book"), doc, version); err != nil {
			t.Fatal(err)
		}
	}
	f.save(t, f.ann, ReadingSave{CFI: "epubcfi(/6/20!/4/2/1:0)", Progression: 0.6, DeviceID: "web",
		UpdatedAt: "2026-10-25T12:00:00Z", BaseVersion: base(0)})
	seen(1)
	if !f.push(t, f.kobo, "epubcfi(/6/20!/4/20/1:0)", 0.62, "x") {
		t.Fatal("setup push not stored")
	}
	seen(1)
	if !f.push(t, f.kobo, "epubcfi(/6/20!/4/10/1:0)", 0.61, "y") {
		t.Fatal("going back within the chapter from its own place was not stored")
	}
	f.save(t, f.ann, ReadingSave{CFI: "epubcfi(/6/20!/4/30/1:0)", Progression: 0.6, DeviceID: "web",
		UpdatedAt: "2026-10-25T13:00:00Z", BaseVersion: base(3)})
	if f.push(t, f.kobo, "epubcfi(/6/20!/4/12/1:0)", 0.65, "z") {
		t.Fatal("a push took back, within its chapter, a place it never saw")
	}
}

// ForgetKosyncSeen drops only what the named copy had seen up to the version a
// pull found: never a push's stored since, nor another copy's row.
func TestForgetKosyncSeen(t *testing.T) {
	t.Parallel()
	f := newKosyncFixture(t)
	const doc, other = "ae2666c78baed5346c8084413e9ce345", "15dd3107f199ca36c96cde18893e6073"
	forget := func(document string, upTo int64) {
		t.Helper()
		if err := f.c.ForgetKosyncSeen(t.Context(), f.kobo, f.ref("A/Book"), document, upTo); err != nil {
			t.Fatal(err)
		}
	}
	forget(doc, 1)
	if p := f.place(t, f.kobo); p != nil {
		t.Fatalf("a row made by forgetting: %+v", p)
	}
	for i, pct := range []float64{0.5, 0.6} {
		if !f.push(t, f.kobo, "epubcfi(/6/20!/4/2/1:0)", pct, "x") {
			t.Fatalf("setup push %d not stored", i)
		}
	}
	forget(other, 2)
	forget(doc, 1) // a pull that read version 1, before the second push
	if p := f.place(t, f.kobo); p.Document != doc || p.SeenVersion != 2 || p.WroteVersion != 2 || p.Progress != "x" {
		t.Fatalf("forgotten for another copy or an older version: %+v", p)
	}
	forget(doc, 2)
	if p := f.place(t, f.kobo); p.SeenVersion != 0 || p.WroteVersion != 2 || p.Progress != "x" {
		t.Fatalf("after forgetting: %+v, want nothing seen, the push kept", p)
	}
}

// The book a document id means: of the matches the scopes allow, the one
// with the user's newest reading place, then a current hash, then the newest
// last_seen, then the lowest library and path; none allowed is none.
func TestPickKosyncBook(t *testing.T) {
	t.Parallel()
	f := newKosyncFixture(t)
	ctx := t.Context()
	all := []Scope{{LibraryID: f.lib, AllowAll: true}}
	m := func(path string, current bool, seen string) EbookHashMatch {
		return EbookHashMatch{LibraryID: f.lib, BookPath: path, Current: current, LastSeen: seen}
	}
	pick := func(scopes []Scope, ms ...EbookHashMatch) string {
		t.Helper()
		got, err := f.c.PickKosyncBook(ctx, f.ann, scopes, ms)
		if err != nil {
			t.Fatal(err)
		}
		if got == nil {
			return ""
		}
		return got.BookPath
	}
	if got := pick(all, m("B", false, "2026-01-02"), m("A", false, "2026-01-02")); got != "A" {
		t.Errorf("a tie = %q, want the lowest path", got)
	}
	if got := pick(all, m("A", false, "2026-01-01"), m("B", false, "2026-01-02")); got != "B" {
		t.Errorf("last_seen = %q, want the newest", got)
	}
	if got := pick(all, m("A", false, "2026-01-03"), m("B", true, "2026-01-02")); got != "B" {
		t.Errorf("current = %q, want the current hash", got)
	}
	f.save(t, f.ann, ReadingSave{Ref: f.ref("C"), CFI: "epubcfi(/6/4!/4/2/1:0)", Progression: 0.1, DeviceID: "web",
		UpdatedAt: "2026-10-25T09:00:00Z"})
	f.save(t, f.ann, ReadingSave{Ref: f.ref("D"), CFI: "epubcfi(/6/4!/4/2/1:0)", Progression: 0.1, DeviceID: "web",
		UpdatedAt: "2026-10-25T10:00:00Z"})
	if got := pick(all, m("B", true, "2026-01-02"), m("C", false, "2026-01-01"), m("D", false, "2026-01-01")); got != "D" {
		t.Errorf("a place = %q, want the newest place", got)
	}
	// Bob has no place in C or D: the current hash.
	if got, _ := f.c.PickKosyncBook(ctx, f.bob, all, []EbookHashMatch{m("B", true, "2026-01-02"), m("D", false, "2026-01-01")}); got == nil || got.BookPath != "B" {
		t.Errorf("bob's pick = %+v, want B", got)
	}
	// Denied: outside the scopes.
	only := []Scope{{LibraryID: f.lib, Paths: []string{"B"}}}
	if got := pick(only, m("D", true, "2026-01-02"), m("B", false, "2026-01-01")); got != "B" {
		t.Errorf("a scoped pick = %q, want B (D is outside)", got)
	}
	if got := pick(only, m("D", true, "2026-01-02")); got != "" {
		t.Errorf("nothing in scope = %q, want none", got)
	}
	if got := pick(nil, m("B", true, "2026-01-02")); got != "" {
		t.Errorf("no scopes = %q, want none", got)
	}
}
