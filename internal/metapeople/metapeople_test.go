package metapeople

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-meta/pkg/model"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/meta"
	"github.com/kodestar/audiosilo-server/internal/names"
	"github.com/kodestar/audiosilo-server/internal/store"
	"github.com/kodestar/audiosilo-server/internal/store/storetest"
	"github.com/kodestar/audiosilo-server/internal/testwait"
)

func ref(id, name string) meta.MetaPersonRef { return meta.MetaPersonRef{ID: id, Name: name} }

func flat(slug, v string) string {
	return "https://assets.fanart.tv/people/flat/" + slug + ".webp?v=" + v
}

// portrayed is a person with one portrait, a flat one of slug at version v.
func portrayed(slug, v string) meta.PersonFacts {
	return meta.PersonFacts{Portraits: model.PersonPortraits{Flat: flat(slug, v)}}
}

func TestLinkMatchesExactNamesByRole(t *testing.T) {
	t.Parallel()
	people := map[string]*meta.WorkPeople{
		"hail-mary": {Authors: []meta.MetaPersonRef{ref("andy-weir", "Andy Weir")},
			Narrators: []meta.MetaPersonRef{ref("ray-porter", "Ray Porter")}},
		"one":   {Authors: []meta.MetaPersonRef{ref("john-smith", "John Smith")}},
		"two":   {Authors: []meta.MetaPersonRef{ref("john-smith-2", "John Smith")}},
		"twins": {Authors: []meta.MetaPersonRef{ref("ann-lee", "Ann Lee"), ref("ann-lee-2", "Ann Lee")}},
		"zoe":   {Authors: []meta.MetaPersonRef{ref("zoe-doe", "Zoe Doe")}, Narrators: []meta.MetaPersonRef{ref("zoe-doe", "Zoe Doe")}},
	}
	credits := []catalog.PersonCredit{
		{WorkID: "hail-mary", Author: "Andy Weir", Narrator: "Ray Porter", Books: 2},
		// An author credit doesn't match a narrator, nor a narrator credit an author.
		{WorkID: "hail-mary", Author: "Ray Porter", Narrator: "Andy Weir", Books: 1},
		// One name, two people in two works: neither.
		{WorkID: "one", Author: "John Smith", Books: 1},
		{WorkID: "two", Author: "John Smith", Books: 1},
		// Two people of one name in one work: neither.
		{WorkID: "twins", Author: "Ann Lee", Books: 1},
		// Accents and case, and a book naming the person twice counted once.
		{WorkID: "zoe", Author: "ZOË DOE", Narrator: "Zoë Doe", Books: 1},
		// A co-credit splits; a near miss (initials) doesn't match.
		{WorkID: "hail-mary", Author: "Andy Weir & A. Weir", Narrator: "R. Porter", Books: 1},
		// A work the job has no people for.
		{WorkID: "unknown", Author: "Andy Weir", Books: 5},
		// A narrator two people answer to has no narrator link, and that leaves
		// the name's author link alone.
		{WorkID: "read-one", Author: "Andy Weir", Narrator: "Ann Lee", Books: 1},
	}
	people["read-one"] = &meta.WorkPeople{Authors: []meta.MetaPersonRef{ref("andy-weir", "Andy Weir")},
		Narrators: []meta.MetaPersonRef{ref("ann-lee-3", "Ann Lee"), ref("ann-lee-4", "Ann Lee")}}
	key := func(name, role string) catalog.LinkKey {
		return catalog.LinkKey{Name: names.MatchKey(name), Role: role}
	}
	got := Link(credits, people)
	// Each name links only in the role it was matched in: Ray Porter as a
	// narrator, never as an author, and Zoe Doe in both, each counted apart.
	want := map[catalog.LinkKey]catalog.PersonLink{
		key("Andy Weir", catalog.RoleAuthor):    {PersonID: "andy-weir", Books: 4},
		key("Ray Porter", catalog.RoleNarrator): {PersonID: "ray-porter", Books: 2},
		key("Zoe Doe", catalog.RoleAuthor):      {PersonID: "zoe-doe", Books: 1},
		key("Zoe Doe", catalog.RoleNarrator):    {PersonID: "zoe-doe", Books: 1},
	}
	if len(got) != len(want) {
		t.Fatalf("Link = %v, want %v", got, want)
	}
	for k, l := range want {
		if got[k] != l {
			t.Errorf("Link[%v] = %+v, want %+v", k, got[k], l)
		}
	}
}

// fakeMeta answers WorkPeople and Person from its maps, counting the asks; a
// key in fail fails.
type fakeMeta struct {
	mu      sync.Mutex
	works   map[string]*meta.WorkPeople
	persons map[string]meta.PersonFacts
	fail    map[string]bool
	asked   map[string]int
}

func (f *fakeMeta) count(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.asked == nil {
		f.asked = map[string]int{}
	}
	f.asked[id]++
}

func (f *fakeMeta) total() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.asked {
		n += c
	}
	return n
}

func (f *fakeMeta) WorkPeople(_ context.Context, id string) (*meta.WorkPeople, error) {
	f.count("w:" + id)
	if f.fail[id] {
		return nil, errors.New("down")
	}
	if p, ok := f.works[id]; ok {
		return p, nil
	}
	return nil, meta.ErrNotFound
}

func (f *fakeMeta) Person(_ context.Context, id string) (meta.PersonFacts, error) {
	f.count("p:" + id)
	if f.fail[id] {
		return meta.PersonFacts{}, errors.New("down")
	}
	if p, ok := f.persons[id]; ok {
		return p, nil
	}
	return meta.PersonFacts{}, meta.ErrNotFound
}

type env struct {
	db  *store.DB
	cat *catalog.Catalog
	md  *fakeMeta
	r   *Runner
	now time.Time
}

// newEnv is a library with "Project Hail Mary" (matched to hail-mary, Andy Weir
// read by Ray Porter) and "Gone" (matched to a work the catalogue doesn't have),
// a fake catalogue where Andy Weir has a flat portrait and Ray Porter none (as
// on a schema 14 artifact), and a Runner on a clock the test moves.
func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	db := storetest.Open(t)
	e := &env{db: db, cat: catalog.New(db, time.Now), now: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	lib, err := e.cat.CreateLibrary(ctx, catalog.Library{Name: "Main", Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []struct{ path, author, narrator, work string }{
		{"Andy Weir/Project Hail Mary", "Andy Weir", "Ray Porter", "hail-mary"},
		{"Someone/Gone", "Someone", "", "gone"},
	} {
		if _, err := e.cat.UpsertBook(ctx, &catalog.Book{LibraryID: lib.ID, RelPath: b.path, Title: b.path,
			Author: b.author, Narrator: b.narrator, AddedAt: "2020-01-01"}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO book_matches(library_id, path, work_id, how, set_at) VALUES(?,?,?,'accepted','t')`,
			lib.ID, b.path, b.work); err != nil {
			t.Fatal(err)
		}
	}
	e.md = &fakeMeta{
		works: map[string]*meta.WorkPeople{"hail-mary": {Authors: []meta.MetaPersonRef{ref("andy-weir", "Andy Weir")},
			Narrators: []meta.MetaPersonRef{ref("ray-porter", "Ray Porter")}}},
		persons: map[string]meta.PersonFacts{"andy-weir": portrayed("andy-weir", "0123abcd"), "ray-porter": {}},
	}
	e.r = New(e.cat, e.md, Options{Now: func() time.Time { return e.now }, Log: slog.New(slog.DiscardHandler)})
	return e
}

// scopes is every library whole.
func (e *env) scopes(t *testing.T) []catalog.Scope {
	t.Helper()
	libs, err := e.cat.ListLibraries(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var scopes []catalog.Scope
	for _, l := range libs {
		scopes = append(scopes, catalog.Scope{LibraryID: l.ID, AllowAll: true})
	}
	return scopes
}

// listed is the names every scope sees with a portrait, by "name/role".
func (e *env) listed(t *testing.T) map[string]catalog.NamedPortraits {
	t.Helper()
	rows, err := e.cat.ScopedPersonPortraits(context.Background(), e.scopes(t))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]catalog.NamedPortraits{}
	for _, r := range rows {
		out[r.Name+"/"+r.Role] = r
	}
	return out
}

func TestRunLinksAndKeepsPortraits(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	if err := e.r.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	links, _ := e.cat.PersonLinks(ctx)
	if links[catalog.LinkKey{Name: names.MatchKey("Andy Weir"), Role: catalog.RoleAuthor}].PersonID != "andy-weir" ||
		links[catalog.LinkKey{Name: names.MatchKey("Ray Porter"), Role: catalog.RoleNarrator}].PersonID != "ray-porter" || len(links) != 2 {
		t.Fatalf("links = %v", links)
	}
	got := e.listed(t)
	if len(got) != 1 || got["Andy Weir/author"].Flat != flat("andy-weir", "0123abcd") {
		t.Fatalf("listed = %+v, want Andy Weir alone (Ray Porter has no portrait)", got)
	}
	if e.md.total() != 4 { // two works, two people
		t.Fatalf("asked %v, want each work and person once", e.md.asked)
	}

	// Within the week nothing is asked again, and nothing written moves the
	// content generation.
	gen, _ := e.cat.ContentGeneration()
	e.now = e.now.Add(6 * 24 * time.Hour)
	if err := e.r.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if e.md.total() != 4 {
		t.Fatalf("asked again within the week: %v", e.md.asked)
	}
	if g, _ := e.cat.ContentGeneration(); g != gen {
		t.Fatal("an unchanged run moved the content generation")
	}

	// Past the week each is read again; the same answers still move nothing.
	e.now = e.now.Add(2 * 24 * time.Hour)
	if err := e.r.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if e.md.total() != 8 {
		t.Fatalf("asked %v, want each again past the week", e.md.asked)
	}
	if g, _ := e.cat.ContentGeneration(); g != gen {
		t.Fatal("a refresh that found the same answers moved the content generation")
	}

	// A new portrait moves it, and is listed.
	e.md.persons["ray-porter"] = portrayed("ray-porter", "89abcdef")
	e.now = e.now.Add(8 * 24 * time.Hour)
	if err := e.r.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if g, _ := e.cat.ContentGeneration(); g == gen {
		t.Fatal("a new portrait left the content generation")
	}
	if got := e.listed(t); got["Ray Porter/narrator"].Flat == "" {
		t.Fatalf("listed = %+v, want Ray Porter's new portrait", got)
	}
}

// A person's description is kept with their portraits: a new or changed one moves
// the content generation, the same one read again doesn't, and a person with only a
// description outlives the run's prune without joining the portraits' list.
func TestRunKeepsDescriptions(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	e.md.persons["ray-porter"] = meta.PersonFacts{Description: "An American narrator."}
	run := func(wantDescription string, wantMoved bool) { // "": no profile at all
		t.Helper()
		gen, _ := e.cat.ContentGeneration()
		if err := e.r.RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
		if g, _ := e.cat.ContentGeneration(); (g != gen) != wantMoved {
			t.Fatalf("the run moved the content generation: %v, want %v", g != gen, wantMoved)
		}
		p, err := e.cat.ScopedPersonProfile(ctx, e.scopes(t), "Ray Porter", catalog.RoleNarrator)
		if p.Description != wantDescription || (wantDescription == "" && !errors.Is(err, catalog.ErrNotFound)) ||
			(wantDescription != "" && (err != nil || p.PersonID != "ray-porter")) {
			t.Fatalf("profile = %+v, %v; want ray-porter, %q", p, err, wantDescription)
		}
		if got := e.listed(t); len(got) != 1 || got["Andy Weir/author"].Flat == "" {
			t.Fatalf("listed = %+v, want Andy Weir's portrait alone", got)
		}
		e.now = e.now.Add(refreshAge)
	}
	run("An American narrator.", true)
	run("An American narrator.", false)
	e.md.persons["ray-porter"] = meta.PersonFacts{Description: "An American narrator and actor."}
	run("An American narrator and actor.", true)
	e.md.fail = map[string]bool{"ray-porter": true} // a failed read keeps it
	run("An American narrator and actor.", false)
	e.md.fail, e.md.persons["ray-porter"] = nil, meta.PersonFacts{}
	run("", true)
}

// A first run's new people are written together: the content generation moves
// once for the links and once for the portraits, however many people there are,
// not once a person.
func TestRunWritesPortraitsTogether(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	libs, err := e.cat.ListLibraries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	work := e.md.works["hail-mary"]
	for i := range 5 {
		id, name := fmt.Sprintf("reader-%d", i), fmt.Sprintf("Reader %c", 'A'+i)
		work.Narrators = append(work.Narrators, ref(id, name))
		e.md.persons[id] = portrayed(id, "0123abcd")
		path := "Andy Weir/" + name
		if _, err := e.cat.UpsertBook(ctx, &catalog.Book{LibraryID: libs[0].ID, RelPath: path, Title: name,
			Author: "Andy Weir", Narrator: name, AddedAt: "2020-01-01"}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.db.ExecContext(ctx, `INSERT INTO book_matches(library_id, path, work_id, how, set_at) VALUES(?,?,?,'accepted','t')`,
			libs[0].ID, path, "hail-mary"); err != nil {
			t.Fatal(err)
		}
	}
	gen, _ := e.cat.ContentGeneration()
	if err := e.r.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.listed(t); len(got) != 6 {
		t.Fatalf("listed %d names, want Andy Weir and the five readers: %+v", len(got), got)
	}
	if g, _ := e.cat.ContentGeneration(); g-gen != 2 {
		t.Fatalf("the run moved the content generation %d times, want 2 (the links, then the portraits)", g-gen)
	}
}

// A name is listed only in the role it was linked in: an author credited with a
// narrator's name, on a book with no community work, never shows the narrator's
// face.
func TestRunListsANameOnlyInItsRole(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	e.md.persons["ray-porter"] = portrayed("ray-porter", "89abcdef")
	libs, err := e.cat.ListLibraries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Another Ray Porter, an author, and an Andy Weir who narrates, on books
	// with no work.
	for _, b := range []struct{ path, author, narrator string }{
		{"Ray Porter/Memoir", "Ray Porter", ""},
		{"Other/Read", "Other", "Andy Weir"},
	} {
		if _, err := e.cat.UpsertBook(ctx, &catalog.Book{LibraryID: libs[0].ID, RelPath: b.path, Title: b.path,
			Author: b.author, Narrator: b.narrator, AddedAt: "2020-01-01"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.r.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got := e.listed(t)
	if len(got) != 2 || got["Andy Weir/author"].PersonID != "andy-weir" || got["Ray Porter/narrator"].PersonID != "ray-porter" {
		t.Fatalf("listed = %+v, want Andy Weir as an author and Ray Porter as a narrator alone", got)
	}
}

// A failed read keeps what was stored; a person no name links to any more loses
// its portraits.
func TestRunKeepsStoredOnFailureAndPrunes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	if err := e.r.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	e.now = e.now.Add(8 * 24 * time.Hour)
	e.md.fail = map[string]bool{"hail-mary": true, "andy-weir": true}
	if err := e.r.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.listed(t); got["Andy Weir/author"].Flat == "" {
		t.Fatalf("a failed refresh lost the stored portrait: %+v", got)
	}

	// The work no longer names Andy Weir: his link and portraits go.
	e.md.fail = nil
	e.md.works["hail-mary"] = &meta.WorkPeople{Authors: []meta.MetaPersonRef{ref("someone-else", "Someone Else")},
		Narrators: []meta.MetaPersonRef{ref("ray-porter", "Ray Porter")}}
	e.now = e.now.Add(8 * 24 * time.Hour)
	if err := e.r.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.listed(t); len(got) != 0 {
		t.Fatalf("listed = %+v, want none", got)
	}
	fetched, _ := e.cat.PeopleFetched(ctx)
	if _, ok := fetched["andy-weir"]; ok {
		t.Fatal("an unlinked person's portraits were kept")
	}
}

// A run fails once the reads keep failing, keeping what it had.
func TestRunStopsOnAnOutage(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	libs, err := e.cat.ListLibraries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	e.md.fail = map[string]bool{}
	for i := range maxFailStreak + 2 {
		id := fmt.Sprintf("zz-%02d", i) // after the env's two works
		e.md.fail[id] = true
		if _, err := e.cat.UpsertBook(ctx, &catalog.Book{LibraryID: libs[0].ID, RelPath: id, Title: id, Author: "x", AddedAt: "2020-01-01"}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.db.ExecContext(ctx, `INSERT INTO book_matches(library_id, path, work_id, how, set_at) VALUES(?,?,?,'accepted','t')`,
			libs[0].ID, id, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.r.RunOnce(ctx); !errors.Is(err, errOutage) {
		t.Fatalf("RunOnce = %v, want errOutage", err)
	}
	if n := e.md.total(); n != 2+maxFailStreak {
		t.Fatalf("asked %d times, want the env's two works and then %d failures", n, maxFailStreak)
	}
}

func TestDue(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	r := e.r
	if !r.due() {
		t.Fatal("the first run isn't due")
	}
	if r.due() {
		t.Fatal("a run straight after another is due")
	}
	r.Kick()
	e.now = e.now.Add(30 * time.Minute)
	if r.due() {
		t.Fatal("a kick within the hour made a run due")
	}
	e.now = e.now.Add(31 * time.Minute)
	if !r.due() {
		t.Fatal("a kick's run isn't due after the hour")
	}
	e.now = e.now.Add(2 * time.Hour)
	if r.due() {
		t.Fatal("a run is due without a kick within the day")
	}
	e.now = e.now.Add(interval)
	if !r.due() {
		t.Fatal("the daily run isn't due")
	}
}

// blockingMeta switches metadata off at its first ask and waits for the run to
// end, as a slow remote service would.
type blockingMeta struct {
	fakeMeta
	on *atomic.Bool
}

func (b *blockingMeta) WorkPeople(ctx context.Context, id string) (*meta.WorkPeople, error) {
	b.count("w:" + id)
	b.on.Store(false)
	<-ctx.Done()
	return nil, ctx.Err()
}

// Metadata switched off during a run ends it: no more asks, and a run is due
// again once it is back on.
func TestRunStopsWhenMetadataGoesOff(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var on atomic.Bool
	on.Store(true)
	md := &blockingMeta{on: &on}
	r := New(e.cat, md, Options{On: on.Load, Now: func() time.Time { return e.now },
		Log: slog.New(slog.DiscardHandler)})
	done := make(chan bool)
	go func() { done <- r.pass(context.Background()) }()
	select {
	case failed := <-done:
		if !failed {
			t.Fatal("a run cut short reported success")
		}
	case <-time.After(testwait.Scaled(10 * time.Second)):
		t.Fatal("the run went on after metadata was switched off")
	}
	if n := md.total(); n != 1 {
		t.Fatalf("asked %d times, want the run to stop at its first", n)
	}
	e.now = e.now.Add(minGap)
	if !r.due() {
		t.Fatal("a run cut short isn't due again")
	}
}

// cancellingMeta ends the run (its ctx) at the ask for work cancelAt, as
// metadata switched off or the server stopping mid-run does.
type cancellingMeta struct {
	*fakeMeta
	cancelAt string
	cancel   context.CancelFunc
}

func (c *cancellingMeta) WorkPeople(ctx context.Context, id string) (*meta.WorkPeople, error) {
	if id == c.cancelAt {
		c.cancel()
		return nil, ctx.Err()
	}
	return c.fakeMeta.WorkPeople(ctx, id)
}

// A run cut short keeps what it read before it was: the reads its last batch
// held are written on a ctx the run's end doesn't cancel.
func TestRunCutShortKeepsWhatItRead(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	md := &cancellingMeta{fakeMeta: e.md, cancelAt: "hail-mary", cancel: cancel} // after "gone"
	r := New(e.cat, md, Options{Now: func() time.Time { return e.now }, Log: slog.New(slog.DiscardHandler)})
	if err := r.RunOnce(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("RunOnce = %v, want the run cancelled", err)
	}
	stored, err := e.cat.WorkPeople(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := stored["gone"]; !ok {
		t.Fatalf("stored = %v, want the work read before the run was cut short", stored)
	}
}
