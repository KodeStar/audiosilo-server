package catalog

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/bridge"
)

func planned(f *audibleFixture, path string) *AudiblePlan {
	return &AudiblePlan{LibraryID: f.lib.ID, Path: path, File: path[strings.LastIndex(path, "/")+1:],
		Kind: AudiblePlanSeriesExisting, Siblings: 7, State: AudiblePlanJoins}
}

func (f *audibleFixture) title(t *testing.T, asin string) *AudibleTitle {
	t.Helper()
	tt, err := f.c.AudibleTitle(f.ctx, "acct0001", asin)
	if err != nil {
		t.Fatal(err)
	}
	return tt
}

// A title's planned destination is the poll's: stored, replaced by the next
// poll, dropped by a poll that plans none, never stored beside a match (the
// poll's or a backup's), and shown only while the account is mapped to the
// plan's library (a contest likewise).
func TestAudiblePlanned(t *testing.T) {
	t.Parallel()
	f := newAudibleFixture(t, "manual")
	ti := avail("B000000001", "Rivers")
	ti.Planned = planned(f, "Ben Aaronovitch/Rivers of London/2 - Moon over Soho/Moon over Soho.m4b")
	f.poll(t, "p1", ti)
	if got := f.title(t, "B000000001").Planned; got == nil || !reflect.DeepEqual(got, ti.Planned) {
		t.Fatalf("planned = %+v, want %+v", got, ti.Planned)
	}
	// Replaced by the next poll's plan.
	ti.Planned = &AudiblePlan{LibraryID: f.lib.ID, Path: "A/Moon.m4b", File: "Moon.m4b", Kind: AudiblePlanStandalone,
		State: AudiblePlanExists, Conflict: "file", Template: "{Author}/{Title}"}
	f.poll(t, "p2", ti)
	if got := f.title(t, "B000000001").Planned; got == nil || !reflect.DeepEqual(got, ti.Planned) {
		t.Fatalf("replaced = %+v, want %+v", got, ti.Planned)
	}
	// The series folders elsewhere are kept with it (bridge#67), and go with
	// the next poll's plan that names none.
	ti.Planned = planned(f, "Real Name/Rivers of London/RL02 - Moon over Soho/Moon over Soho.m4b")
	ti.Planned.Kind, ti.Planned.Siblings, ti.Planned.State = AudiblePlanSeriesNew, 0, AudiblePlanNew
	ti.Planned.SeriesElsewhere = []string{"Ben Aaronovitch/Rivers of London", "Pen Name/Rivers of London"}
	f.poll(t, "p2b", ti)
	if got := f.title(t, "B000000001").Planned; !reflect.DeepEqual(got, ti.Planned) {
		t.Fatalf("with series elsewhere = %+v, want %+v", got, ti.Planned)
	}
	ti.Planned = planned(f, "Real Name/Rivers of London/RL02 - Moon over Soho/Moon over Soho.m4b")
	f.poll(t, "p2c", ti)
	if got := f.title(t, "B000000001").Planned; got == nil || got.SeriesElsewhere != nil {
		t.Fatalf("a plan naming none kept %+v", got)
	}
	// A poll that plans none drops it.
	ti.Planned = nil
	f.poll(t, "p3", ti)
	if got := f.title(t, "B000000001").Planned; got != nil {
		t.Fatalf("a poll without a plan kept %+v", got)
	}
	// A plan beside a match is never stored.
	if _, err := f.c.UpsertBook(f.ctx, &Book{LibraryID: f.lib.ID, RelPath: "A/Moon", Title: "Moon"}); err != nil {
		t.Fatal(err)
	}
	ti.Planned = planned(f, "A/Moon/Moon.m4b")
	ti.Match = &AudibleMatch{LibraryID: f.lib.ID, Path: "A/Moon", How: "fuzzy"}
	f.poll(t, "p4", ti)
	var raw string
	if err := f.c.db.QueryRowContext(f.ctx, `SELECT planned FROM audible_titles WHERE asin = 'B000000001'`).Scan(&raw); err != nil || raw != "" {
		t.Fatalf("stored beside a match: %q, %v", raw, err)
	}

	// A backup's match clears what the poll said of it unmatched.
	other := avail("B000000002", "")
	other.Planned, other.ContestedPath, other.Reason = planned(f, "A/Other/Other.m4b"), "A/Moon", AudibleReasonContested
	f.poll(t, "p5", other)
	if tt := f.title(t, "B000000002"); tt.Planned == nil || tt.Contested == nil {
		t.Fatalf("before the backup = %+v", tt)
	}
	if err := f.setImport("acct0001", "B000000002", 9); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.UpsertBook(f.ctx, &Book{LibraryID: f.lib.ID, RelPath: "A/Other", IsFolder: true, Title: "Other",
		Files: []BookFile{{RelPath: "A/Other/Other.m4b"}}}); err != nil {
		t.Fatal(err)
	}
	lib := f.lib.ID
	params, _ := json.Marshal(bridge.AudibleImportParams{Account: "acct0001", ASIN: "B000000002", LibraryID: lib})
	if err := f.c.FoldAudibleImport(f.ctx, bridge.Job{ID: 9, Kind: bridge.KindAudibleImport, State: bridge.StateDone,
		LibraryID: &lib, Params: params, Result: json.RawMessage(fmt.Sprintf(
			`{"library_id":%d,"path":"A/Other","files":[{"path":"A/Other/Other.m4b","size":1}],"bytes":1}`, lib))}); err != nil {
		t.Fatal(err)
	}
	if err := f.c.db.QueryRowContext(f.ctx, `SELECT planned || contest_path FROM audible_titles WHERE asin = 'B000000002'`).Scan(&raw); err != nil || raw != "" {
		t.Fatalf("the fold kept %q, %v", raw, err)
	}

	// Shown only while the account is mapped to the plan's (and the
	// contest's) library: a contest is never read against another library.
	third := avail("B000000003", "")
	third.Planned = planned(f, "B/Third/Third.m4b")
	third.ContestedPath = "B/Third"
	f.poll(t, "p6", third)
	lib2, err := f.c.CreateLibrary(f.ctx, Library{Name: "Two", Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.PutAudibleAccount(f.ctx, "acct0001", AudibleAccountInput{Label: "x", Marketplace: "us",
		UserID: f.user, LibraryID: lib2.ID, Policy: "manual", Sync: true}); err != nil {
		t.Fatal(err)
	}
	if tt := f.title(t, "B000000003"); tt.Planned != nil || tt.Contested != nil {
		t.Fatalf("mapped elsewhere = planned %+v, contested %+v", tt.Planned, tt.Contested)
	}
	if err := f.c.DeleteLibrary(f.ctx, lib2.ID); err != nil {
		t.Fatal(err)
	}
	if tt := f.title(t, "B000000003"); tt.Planned != nil || tt.Contested != nil {
		t.Fatalf("paused = planned %+v, contested %+v", tt.Planned, tt.Contested)
	}
}

func TestRejectedMatchKeepsBackupPlan(t *testing.T) {
	t.Parallel()
	f := newAudibleFixture(t, "manual")
	ti := avail("B000000001", "Wrong edition")
	book := AudibleMatch{LibraryID: f.lib.ID, Path: "Existing edition", How: "fuzzy"}
	ti.Match = &book
	f.poll(t, "p1", ti)
	if _, err := f.c.PatchAudibleTitle(f.ctx, "acct0001", ti.ASIN, AudibleTitlePatch{Rejected: new(true)}); err != nil {
		t.Fatal(err)
	}
	ti.Match, ti.Planned = nil, planned(f, "Own edition/Book.m4b")
	other := contested("B000000002", "")
	other.ContestedPath = book.Path
	f.poll(t, "p2", ti, other)
	if got := f.title(t, ti.ASIN); !got.Rejected || got.Match == nil || *got.Match != book ||
		!reflect.DeepEqual(got.Planned, ti.Planned) || !got.CanBackup {
		t.Fatalf("after the poll: %+v", got)
	}
	if got := f.title(t, other.ASIN); got.Contested == nil || len(got.Contested.With) != 0 {
		t.Fatalf("rejected title still in contest: %+v", got.Contested)
	}
	got, err := f.c.PatchAudibleTitle(f.ctx, "acct0001", ti.ASIN, AudibleTitlePatch{Rejected: new(false)})
	if err != nil || got.Rejected || got.Match == nil || *got.Match != book || got.Planned != nil || got.CanBackup {
		t.Fatalf("after Undo: %+v, %v", got, err)
	}
}

// A backup's match marked "Not this book" is no kept import match: a poll
// that names none stores the title's plan, and the match stays for Undo.
func TestRejectedImportMatchKeepsBackupPlan(t *testing.T) {
	t.Parallel()
	f := newAudibleFixture(t, "manual")
	if _, err := f.c.UpsertBook(f.ctx, &Book{LibraryID: f.lib.ID, RelPath: "Author/Book", Title: "Book"}); err != nil {
		t.Fatal(err)
	}
	ti := avail("B000000001", "")
	book := AudibleMatch{LibraryID: f.lib.ID, Path: "Author/Book", How: "asin"}
	ti.Match = &book
	f.poll(t, "p1", ti)
	if _, err := f.c.db.ExecContext(f.ctx, `UPDATE audible_titles SET match_how = ? WHERE asin = ?`,
		AudibleMatchImport, ti.ASIN); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.PatchAudibleTitle(f.ctx, "acct0001", ti.ASIN, AudibleTitlePatch{Rejected: new(true)}); err != nil {
		t.Fatal(err)
	}
	ti.Match, ti.Planned = nil, planned(f, "Own edition/Book.m4b")
	f.poll(t, "p2", ti)
	book.How = AudibleMatchImport
	if got := f.title(t, ti.ASIN); !got.Rejected || got.Match == nil || *got.Match != book ||
		!reflect.DeepEqual(got.Planned, ti.Planned) {
		t.Fatalf("after the poll: %+v", got)
	}
}

// An Undo that lands while a poll runs: the poll read the title as rejected
// and reports no match, so the match Undo accepted stays (no plan, and no
// policy backup of a book already here) until the account's next complete
// poll, which reads the decisions after the Undo.
func TestRejectedMatchUndoDuringPoll(t *testing.T) {
	t.Parallel()
	f := newAudibleFixture(t, "all")
	f.tick(time.Hour)
	f.poll(t, "p1") // the account's first complete poll: policy_since
	f.tick(time.Hour)
	ti := avail("B000000001", "")
	book := AudibleMatch{LibraryID: f.lib.ID, Path: "Existing edition", How: "fuzzy"}
	ti.Match = &book
	f.poll(t, "p2", ti, avail("B000000002", ""))
	if _, err := f.c.PatchAudibleTitle(f.ctx, "acct0001", ti.ASIN, AudibleTitlePatch{Rejected: new(true)}); err != nil {
		t.Fatal(err)
	}
	// The poll reads the decisions (rejected), then the Undo lands, then the
	// poll's titles: the first call before the Undo, the title in the second.
	other := avail("B000000002", "")
	if err := f.c.PutAudibleTitles(f.ctx, "acct0001", "p3", false, []AudibleTitleInput{other}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.PatchAudibleTitle(f.ctx, "acct0001", ti.ASIN, AudibleTitlePatch{Rejected: new(false)}); err != nil {
		t.Fatal(err)
	}
	ti.Match, ti.Planned = nil, planned(f, "Own edition/Book.m4b")
	if err := f.c.PutAudibleTitles(f.ctx, "acct0001", "p3", true, []AudibleTitleInput{ti}); err != nil {
		t.Fatal(err)
	}
	if got := f.title(t, ti.ASIN); got.Rejected || got.Match == nil || *got.Match != book || got.Planned != nil {
		t.Fatalf("after the poll Undo raced: %+v", got)
	}
	if got := f.title(t, other.ASIN); got.State != AudibleAvailable {
		t.Fatalf("the poll's first call's title went %q", got.State)
	}
	if got := f.policyImports(t); slices.Contains(got, ti.ASIN) {
		t.Fatalf("policy queues %v: the title is on this server", got)
	}
	// The next complete poll is the verdict again.
	f.poll(t, "p4", ti, other)
	if got := f.title(t, ti.ASIN); got.Match != nil || got.Planned == nil {
		t.Fatalf("a later poll matching nothing: %+v", got)
	}
}

// An Undo of a title not marked "Not this book" pins nothing: a poll that
// matches nothing is the verdict.
func TestUndoOfUnrejectedTitleKeepsNoMatch(t *testing.T) {
	t.Parallel()
	f := newAudibleFixture(t, "manual")
	ti := avail("B000000001", "")
	ti.Match = &AudibleMatch{LibraryID: f.lib.ID, Path: "Existing edition", How: "fuzzy"}
	f.poll(t, "p1", ti)
	if _, err := f.c.PatchAudibleTitle(f.ctx, "acct0001", ti.ASIN, AudibleTitlePatch{Rejected: new(false)}); err != nil {
		t.Fatal(err)
	}
	ti.Match = nil
	f.poll(t, "p2", ti)
	if got := f.title(t, ti.ASIN); got.Match != nil {
		t.Fatalf("kept %+v", got.Match)
	}
}

// An older Bridge still claims a rejected title and can leave it contested:
// Undo accepts the kept match, so the contest goes with it.
func TestRejectedMatchUndoDropsContest(t *testing.T) {
	t.Parallel()
	f := newAudibleFixture(t, "manual")
	ti := avail("B000000001", "")
	book := AudibleMatch{LibraryID: f.lib.ID, Path: "Existing edition", How: "fuzzy"}
	ti.Match = &book
	f.poll(t, "p1", ti)
	if _, err := f.c.PatchAudibleTitle(f.ctx, "acct0001", ti.ASIN, AudibleTitlePatch{Rejected: new(true)}); err != nil {
		t.Fatal(err)
	}
	ti.Match, ti.Reason, ti.ContestedPath = nil, AudibleReasonContested, "Other book"
	f.poll(t, "p2", ti)
	if got := f.title(t, ti.ASIN); got.Contested == nil || got.Match == nil || *got.Match != book {
		t.Fatalf("rejected and contested: %+v", got)
	}
	got, err := f.c.PatchAudibleTitle(f.ctx, "acct0001", ti.ASIN, AudibleTitlePatch{Rejected: new(false)})
	if err != nil || got.Match == nil || *got.Match != book || got.Contested != nil || got.Reason != "" {
		t.Fatalf("after Undo: %+v, %v", got, err)
	}
}

// A planned destination and a contested book are checked strictly: a
// Bridge's mistake fails the call, never stores half a plan.
func TestAudiblePlannedChecked(t *testing.T) {
	t.Parallel()
	f := newAudibleFixture(t, "manual")
	good := func() *AudiblePlan { return planned(f, "A/S/1 - B/B.m4b") }
	for _, tc := range []struct {
		name    string
		edit    func(p *AudiblePlan)
		contest string
		ok      bool
	}{
		{"good", func(*AudiblePlan) {}, "", true},
		{"exists", func(p *AudiblePlan) { p.State, p.Conflict = AudiblePlanExists, "book" }, "", true},
		{"failed, no path", func(p *AudiblePlan) {
			p.State, p.Path, p.File, p.Kind, p.Conflict = AudiblePlanError, "", "", "", "unknown variable {Nope}"
		}, "", true},
		{"template at the bound", func(p *AudiblePlan) { p.Template = strings.Repeat("a", bridge.MaxAudibleTemplate) }, "", true},
		{"contested", func(*AudiblePlan) {}, "A/S/1 - B", true},
		{"contested root book", func(*AudiblePlan) {}, ".", true},
		{"series elsewhere at the cap", func(p *AudiblePlan) {
			p.SeriesElsewhere = []string{"A/S", "B/S", "C/S", "D/S", "E/Saga/S"}
		}, "", true},
		{"series elsewhere on a failed plan", func(p *AudiblePlan) {
			p.State, p.Path, p.File, p.Kind, p.Conflict = AudiblePlanError, "", "", "", "no author"
			p.SeriesElsewhere = []string{"A/S"}
		}, "", true},
		{"no library", func(p *AudiblePlan) { p.LibraryID = 0 }, "", false},
		{"unknown kind", func(p *AudiblePlan) { p.Kind = "elsewhere" }, "", false},
		{"no kind", func(p *AudiblePlan) { p.Kind = "" }, "", false},
		{"unknown state", func(p *AudiblePlan) { p.State = "maybe" }, "", false},
		{"no path", func(p *AudiblePlan) { p.Path = "" }, "", false},
		{"dot-dot path", func(p *AudiblePlan) { p.Path = "A/../../etc/B.m4b" }, "", false},
		{"absolute path", func(p *AudiblePlan) { p.Path = "/A/B.m4b" }, "", false},
		{"file with a folder", func(p *AudiblePlan) { p.File = "S/B.m4b" }, "", false},
		{"dot-dot file", func(p *AudiblePlan) { p.File = ".." }, "", false},
		{"negative siblings", func(p *AudiblePlan) { p.Siblings = -1 }, "", false},
		{"too many siblings", func(p *AudiblePlan) { p.Siblings = maxAudibleSiblings + 1 }, "", false},
		{"long template", func(p *AudiblePlan) { p.Template = strings.Repeat("a", bridge.MaxAudibleTemplate+1) }, "", false},
		{"unknown conflict", func(p *AudiblePlan) { p.State, p.Conflict = AudiblePlanExists, "something" }, "", false},
		{"series elsewhere past the cap", func(p *AudiblePlan) {
			p.SeriesElsewhere = []string{"A/S", "B/S", "C/S", "D/S", "E/S", "F/S"}
		}, "", false},
		{"empty series elsewhere", func(p *AudiblePlan) { p.SeriesElsewhere = []string{""} }, "", false},
		{"dot-dot series elsewhere", func(p *AudiblePlan) { p.SeriesElsewhere = []string{"A/S", "A/../../S"} }, "", false},
		{"absolute series elsewhere", func(p *AudiblePlan) { p.SeriesElsewhere = []string{"/A/S"} }, "", false},
		{"unclean series elsewhere", func(p *AudiblePlan) { p.SeriesElsewhere = []string{"A//S/"} }, "", false},
		{"long series elsewhere", func(p *AudiblePlan) {
			p.SeriesElsewhere = []string{strings.Repeat("a/", MaxPathBytes/2) + "S"}
		}, "", false},
		{"dot-dot contest", func(*AudiblePlan) {}, "A/../B", false},
		{"absolute contest", func(*AudiblePlan) {}, "/A/B", false},
	} {
		ti := avail("B000000001", "")
		ti.Planned, ti.ContestedPath = good(), tc.contest
		tc.edit(ti.Planned)
		err := f.c.PutAudibleTitles(f.ctx, "acct0001", "p1", false, []AudibleTitleInput{ti})
		if (err == nil) != tc.ok || (err != nil && !errors.Is(err, ErrAudibleInvalid)) {
			t.Errorf("%s: err = %v, want ok %v", tc.name, err, tc.ok)
		}
	}
	// A path past MaxPathBytes is Audible's long text through a template, not
	// a Bridge's mistake: stored as a plan that failed, never a refused poll.
	ti := avail("B000000001", "")
	ti.Planned = good()
	ti.Planned.Path = strings.Repeat("a/", MaxPathBytes/2) + "B.m4b"
	if err := f.c.PutAudibleTitles(f.ctx, "acct0001", "p1", false, []AudibleTitleInput{ti}); err != nil {
		t.Fatalf("long path: %v", err)
	}
	if p := f.title(t, "B000000001").Planned; p == nil || p.State != AudiblePlanError || p.Path != "" || p.File != "" ||
		!strings.Contains(p.Conflict, "longer than the server allows") {
		t.Fatalf("long path stored as %+v", p)
	}
}

// A contested title names its book (in the account's library) and the
// account's other titles on it: matched to it, or contested over it too; not
// another account's, nor itself. The book's move carries the contest.
func TestAudibleContestedWith(t *testing.T) {
	t.Parallel()
	f := newAudibleFixture(t, "manual")
	if _, err := f.c.PutAudibleAccount(f.ctx, "acct0002", AudibleAccountInput{Label: "y", Marketplace: "us",
		UserID: f.user, LibraryID: f.lib.ID, Policy: "manual", Sync: true}); err != nil {
		t.Fatal(err)
	}
	const book = "Ben Aaronovitch/PG02 - Moon over Soho"
	if _, err := f.c.UpsertBook(f.ctx, &Book{LibraryID: f.lib.ID, RelPath: book, Title: "Moon over Soho"}); err != nil {
		t.Fatal(err)
	}
	a := contested("B000000001", "")
	a.Title, a.ContestedPath = "Rivers of London", book
	b := contested("B000000002", "")
	b.Title, b.ContestedPath = "Moon over Soho", book
	m := avail("B000000003", "")
	m.Title, m.Match = "Another Edition", &AudibleMatch{LibraryID: f.lib.ID, Path: book, How: "fuzzy"}
	lone := contested("B000000004", "")
	lone.ContestedPath = "Elsewhere/Book"
	f.poll(t, "p1", a, b, m, lone)
	if err := f.c.PutAudibleTitles(f.ctx, "acct0002", "q1", true, []AudibleTitleInput{b}); err != nil {
		t.Fatal(err)
	}
	with := func(c *AudibleContest) []string {
		out := []string{}
		for _, w := range c.With {
			out = append(out, w.ASIN+" "+w.Title)
		}
		return out
	}
	page, err := f.c.AudibleTitles(f.ctx, AudibleTitleFilter{Account: "acct0001"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]*AudibleTitle{}
	for i := range page.Titles {
		got[page.Titles[i].ASIN] = &page.Titles[i]
	}
	if c := got["B000000001"].Contested; c == nil || c.LibraryID != f.lib.ID || c.Path != book ||
		!slices.Equal(with(c), []string{"B000000003 Another Edition", "B000000002 Moon over Soho"}) {
		t.Fatalf("contested = %+v", c)
	}
	if c := got["B000000002"].Contested; c == nil || !slices.Equal(with(c), []string{"B000000003 Another Edition", "B000000001 Rivers of London"}) {
		t.Fatalf("its partner's = %+v", c)
	}
	if c := got["B000000004"].Contested; c == nil || len(c.With) != 0 || c.With == nil {
		t.Fatalf("a contest with no other title here = %+v", c)
	}
	if got["B000000003"].Contested != nil || got["B000000003"].ContestedPath != "" {
		t.Fatalf("the matched title = %+v", got["B000000003"])
	}
	// One title reads the same (the console's PATCH answer).
	if c := f.title(t, "B000000001").Contested; c == nil || len(c.With) != 2 {
		t.Fatalf("one title = %+v", c)
	}
	// The book moves: the contest follows it.
	if err := f.c.MoveDurableState(f.ctx, f.lib.ID, book, "Ben Aaronovitch/Rivers/2 - Moon over Soho"); err != nil {
		t.Fatal(err)
	}
	if c := f.title(t, "B000000002").Contested; c == nil || c.Path != "Ben Aaronovitch/Rivers/2 - Moon over Soho" ||
		len(c.With) != 2 {
		t.Fatalf("after the move = %+v", c)
	}
	// The library goes: so does every contest over its books.
	if err := f.c.DeleteLibrary(f.ctx, f.lib.ID); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := f.c.db.QueryRowContext(f.ctx, `SELECT COUNT(*) FROM audible_titles
		WHERE contest_library_id IS NOT NULL OR contest_path <> ''`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("contests left after the library's delete = %d, %v", left, err)
	}
}

// A title gone from the account loses its plan, its own contest and a request
// waiting for its release, and is no other title's contender (the poll that
// contested it didn't have it); a contest the poll
// made in another library (the account mapped elsewhere while it ran) is
// never stored against the account's.
func TestAudibleContestGoneAndRemapped(t *testing.T) {
	t.Parallel()
	f := newAudibleFixture(t, "manual")
	const book = "A/Book"
	if _, err := f.c.UpsertBook(f.ctx, &Book{LibraryID: f.lib.ID, RelPath: book, Title: "Book"}); err != nil {
		t.Fatal(err)
	}
	a := contested("B000000001", "")
	a.ContestedPath, a.Planned = book, planned(f, "A/One/One.m4b")
	m := avail("B000000002", "")
	m.Match = &AudibleMatch{LibraryID: f.lib.ID, Path: book, How: "fuzzy"}
	g := contested("B000000003", "")
	g.ContestedPath, g.Planned = book, planned(f, "A/Gone/Gone.m4b")
	pre := AudibleTitleInput{ASIN: "B000000004", Title: "Soon", State: AudiblePreorder, Reason: "Not released yet (pre-order)"}
	f.poll(t, "p1", a, m, g, pre)
	if c := f.title(t, "B000000001").Contested; c == nil || len(c.With) != 2 {
		t.Fatalf("before = %+v", c)
	}
	if _, pending, err := f.c.RequestAudibleBackup(f.ctx, "acct0001", "B000000004"); err != nil || !pending {
		t.Fatalf("the preorder's request = %t, %v", pending, err)
	}
	// The next complete poll reports a alone: m, g and the preorder are gone.
	f.poll(t, "p2", a)
	if c := f.title(t, "B000000001").Contested; c == nil || len(c.With) != 0 {
		t.Fatalf("with gone titles = %+v", c)
	}
	if x := f.title(t, "B000000003"); x.Planned != nil || x.Contested != nil {
		t.Fatalf("a gone title kept its plan %+v or contest %+v", x.Planned, x.Contested)
	}
	// Nor the preorder's "Not released yet": it is gone, not coming.
	if x := f.title(t, "B000000004"); x.Reason != "" {
		t.Fatalf("a gone title kept its reason %q", x.Reason)
	}
	var stale int
	if err := f.c.db.QueryRowContext(f.ctx, `SELECT COUNT(*) FROM audible_titles WHERE state = 'gone'
		AND (import_pending = 1 OR contest_library_id IS NOT NULL OR contest_path <> '')`).Scan(&stale); err != nil || stale != 0 {
		t.Fatalf("gone titles keeping a request or contest = %d, %v", stale, err)
	}
	// A title that went gone keeping its request or reason (before a gone
	// title dropped them) loses them at the next complete poll.
	if _, err := f.c.db.ExecContext(f.ctx, `UPDATE audible_titles SET import_pending = 1, reason = 'Not released yet (pre-order)'
		WHERE asin = 'B000000004'`); err != nil {
		t.Fatal(err)
	}
	f.poll(t, "p2b", a)
	if err := f.c.db.QueryRowContext(f.ctx, `SELECT COUNT(*) FROM audible_titles WHERE state = 'gone'
		AND (import_pending = 1 OR reason <> '')`).Scan(&stale); err != nil || stale != 0 {
		t.Fatalf("gone titles keeping an older request or reason = %d, %v", stale, err)
	}
	// Bought again: no request left over to back it up.
	f.poll(t, "p3", a, AudibleTitleInput{ASIN: "B000000004", Title: "Soon", State: AudibleAvailable})
	if x := f.title(t, "B000000004"); x.Import != nil || !x.CanBackup {
		t.Fatalf("bought again = import %+v, can back up %t", x.Import, x.CanBackup)
	}
	// A poll that listed another library: its contest isn't this library's.
	a.Planned.LibraryID = f.lib.ID + 100
	f.poll(t, "p4", a)
	var lib any
	var path string
	if err := f.c.db.QueryRowContext(f.ctx, `SELECT contest_library_id, contest_path FROM audible_titles
		WHERE asin = 'B000000001'`).Scan(&lib, &path); err != nil || lib != nil || path != "" {
		t.Fatalf("a remapped poll's contest = %v %q, %v", lib, path, err)
	}
}
