package meta

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// server#608: "Kirill Klevanski/Dragon Heart/Dragon Heart 1-3" (tags title and
// artist only) was proposed as "Dragon Heart - Book 1: Stone Will": at volume 1's
// length (61,260 s) a confident automatic match at 91, metaserve reading volume 1
// out of the span and crediting the series position with the runtime exact; at
// the pack's length (3,019 min) the dialog's preselected pick at 43. A book that
// states a pack of volumes leaves out a single volume of its series.
const (
	stoneWillWork = `{"id":"dragon-heart-book-1-stone-will","title":"Dragon Heart - Book 1: Stone Will","language":"en",
		"authors":[{"id":"kirill-klevanski","name":"Kirill Klevanski"}],
		"series":[{"id":"dragon-heart-series","name":"Dragon Heart Series","position":"1"}],
		"recordings":[{"id":"stone-will-2021","narrators":[{"id":"jl","name":"Jonathan Lowe"}],"runtime_min":1021,"asin":[{"region":"us","asin":"B0STONEWIL"}]}]}`
	matabarWork = `{"id":"matabar-3","title":"Matabar 3","language":"en",
		"authors":[{"id":"kirill-klevanski","name":"Kirill Klevanski"}],
		"series":[{"id":"matabar","name":"Matabar","position":"3"}],
		"recordings":[{"id":"matabar-3-2024","narrators":[{"id":"jl","name":"Jonathan Lowe"}],"runtime_min":1300,"asin":[{"region":"us","asin":"B0MATABAR3"}]}]}`
	// The live answers: at volume 1's length, and at the pack's.
	stoneWillAtVolume = `{"kind":"work","id":"dragon-heart-book-1-stone-will","score":91,
		"reasons":{"title":0.5,"author":"full","series":"position","runtime":0}}`
	stoneWillAtPack = `{"kind":"work","id":"dragon-heart-book-1-stone-will","score":43,
		"reasons":{"title":0.5,"author":"full","series":"conflict","runtime":0.662}}`
	matabarResult = `{"kind":"work","id":"matabar-3","score":34,
		"reasons":{"title":0.33,"author":"full","series":"none","runtime":0.361}}`
)

var packQuery = MatchQuery{Title: "Dragon Heart 1-3", Series: "Dragon Heart", Author: "Kirill Klevanski", Duration: 61260,
	Path: "Kirill Klevanski/Dragon Heart/Dragon Heart 1-3", IsFolder: true}

func packMeta(results ...string) *bestMeta {
	return &bestMeta{
		body:  matchBody(results...),
		works: map[string]string{"dragon-heart-book-1-stone-will": stoneWillWork, "matabar-3": matabarWork},
	}
}

// packRun is q as a match run asks it.
func packRun(q MatchQuery) MatchQuery {
	q.BestOnly, q.Limit, q.NoDetailsBelow = true, 2, 30
	return q
}

func TestCandidatesLeaveOutAVolumeOfAPackTheBookIs(t *testing.T) {
	t.Parallel()
	atPack := packQuery
	atPack.Duration = 3019 * 60
	for name, tc := range map[string]struct {
		q    MatchQuery
		best string
	}{
		"volume 1's length": {packQuery, stoneWillAtVolume},
		"the pack's length": {atPack, stoneWillAtPack},
	} {
		for kind, q := range map[string]MatchQuery{"dialog": tc.q, "run": packRun(tc.q)} {
			m := packMeta(tc.best, matabarResult)
			cands, err := m.service(t).Candidates(context.Background(), q)
			if err != nil {
				t.Fatal(err)
			}
			// The run's best (and the dialog's preselected first) is the next work,
			// read in full; under the run's floor it finds nothing.
			if len(cands) != 1 || cands[0].WorkID != "matabar-3" || cands[0].Title == "" {
				t.Errorf("%s, %s: candidates = %v, want volume 1 left out", name, kind, workIDs(cands))
			}
			if kind == "run" {
				if got := m.got.Get("limit"); got != "8" {
					t.Errorf("%s: works/match asked for %s, want 8: the run's 2 and the volumes the rule may leave out", name, got)
				}
			}
		}
	}
}

// The book's folder, or its series position, says it is a pack just as well; and
// a run's runner-up still stands behind a volume left out.
func TestCandidatesReadAPackFromTheFolderAndThePosition(t *testing.T) {
	t.Parallel()
	for name, q := range map[string]MatchQuery{
		// Tags that name the series alone, the folder the pack.
		"folder": {Title: "Dragon Heart", Author: "Kirill Klevanski", Duration: 61260,
			Path: "Kirill Klevanski/Dragon Heart/Dragon Heart 1-3", IsFolder: true},
		// A box set by name.
		"box set": {Title: "Dragon Heart: The Complete Collection", Author: "Kirill Klevanski", Duration: 61260,
			Path: "Kirill Klevanski/Dragon Heart: The Complete Collection", IsFolder: true},
		// The series tag's range (books 1-3).
		"range position": {Title: "Dragon Heart", Series: "Dragon Heart", SeriesIndex: 1, SeriesIndexEnd: 3,
			Author: "Kirill Klevanski", Duration: 61260, Path: "Kirill Klevanski/Dragon Heart", IsFolder: true},
	} {
		const other = `{"kind":"work","id":"dragon-heart-other","score":30,"reasons":{"title":0.2,"author":"full","series":"none"}}`
		m := packMeta(stoneWillAtVolume, matabarResult, other)
		cands, err := m.service(t).Candidates(context.Background(), packRun(q))
		if err != nil {
			t.Fatal(err)
		}
		if ids := workIDs(cands); len(ids) != 2 || ids[0] != "matabar-3" || ids[1] != "dragon-heart-other" {
			t.Errorf("%s: candidates = %v, want volume 1 left out and the next two", name, ids)
		}
	}
}

// Each fact the rule stands on, taken away, keeps the volume: it is left out only
// when the book's own facts state a pack and the candidate is a single volume of
// its series.
func TestCandidatesKeepAVolumeThePackRuleDoesNotCover(t *testing.T) {
	t.Parallel()
	asPack := func(title, position string) string {
		w := strings.Replace(stoneWillWork, `"title":"Dragon Heart - Book 1: Stone Will"`, `"title":"`+title+`"`, 1)
		return strings.Replace(w, `"position":"1"`, `"position":"`+position+`"`, 1)
	}
	for name, tc := range map[string]struct {
		q    func(*MatchQuery)
		body string
		work string // the volume's record, when not stoneWillWork
	}{
		// server#608's negative: a book that is volume 1 still matches it.
		"the book is volume 1": {q: func(q *MatchQuery) {
			q.Title, q.Path = "Dragon Heart 1", "Kirill Klevanski/Dragon Heart/Dragon Heart 1"
		}},
		// The admin's own search.
		"typed text": {q: func(q *MatchQuery) { q.Text = "Dragon Heart Stone Will" }},
		// The book's own identifier found it.
		"an identifier hit": {body: matchBody(`{"kind":"work","id":"dragon-heart-book-1-stone-will","score":100,
			"reasons":{"identifier":"asin","title":0.5,"author":"full","series":"position","runtime":0}}`, matabarResult)},
		// Not tied to the book's series.
		"no series": {body: matchBody(`{"kind":"work","id":"dragon-heart-book-1-stone-will","score":91,
			"reasons":{"title":0.5,"author":"full","series":"none","runtime":0}}`, matabarResult)},
		// The same pack, by its title, its position, or a box set's name.
		"the same span in its title":    {work: asPack("Dragon Heart: Books 1-3", "1")},
		"the same span as its position": {work: asPack("Dragon Heart Trilogy", "1-3")},
		"a box set":                     {work: asPack("Dragon Heart: The Complete Collection", "1")},
		// Its title states the span, its position another (a prequel novella in).
		"the same span in its title, another as its position": {work: asPack("Dragon Heart: Books 1-3 and the Prequel Novella", "0.5-3")},
	} {
		q := packQuery
		if tc.q != nil {
			tc.q(&q)
		}
		for kind, q := range map[string]MatchQuery{"dialog": q, "run": packRun(q)} {
			m := packMeta(stoneWillAtVolume, matabarResult)
			if tc.body != "" {
				m.body = tc.body
			}
			if tc.work != "" {
				m.works["dragon-heart-book-1-stone-will"] = tc.work
			}
			cands, err := m.service(t).Candidates(context.Background(), q)
			if err != nil {
				t.Fatal(err)
			}
			if len(cands) != 2 || cands[0].WorkID != "dragon-heart-book-1-stone-will" {
				t.Errorf("%s, %s: candidates = %v, want the volume kept first", name, kind, workIDs(cands))
			}
		}
	}
}

// Another span is no more the book than a single volume is.
func TestCandidatesLeaveOutAnotherPackOfTheSeries(t *testing.T) {
	t.Parallel()
	for _, position := range []string{"4-6", "1"} {
		m := packMeta(stoneWillAtVolume, matabarResult)
		m.works["dragon-heart-book-1-stone-will"] = strings.Replace(
			strings.Replace(stoneWillWork, `"Dragon Heart - Book 1: Stone Will"`, `"Dragon Heart: Books 4-6"`, 1),
			`"position":"1"`, fmt.Sprintf(`"position":%q`, position), 1)
		cands, err := m.service(t).Candidates(context.Background(), packQuery)
		if err != nil {
			t.Fatal(err)
		}
		if ids := workIDs(cands); len(ids) != 1 || ids[0] != "matabar-3" {
			t.Errorf("position %s: candidates = %v, want books 4-6 left out of a 1-3 pack", position, ids)
		}
	}
}

// Several volumes of the series may rank above the pack: a run still finds the
// pack, and the work behind it still stands as its runner-up, never none (which
// Classify reads as a lead of the pack's whole score).
func TestCandidatesRunKeepsARunnerUpBehindSeveralVolumesLeftOut(t *testing.T) {
	t.Parallel()
	volume := func(id, title, position string) string {
		w := strings.Replace(stoneWillWork, `"id":"dragon-heart-book-1-stone-will"`, `"id":"`+id+`"`, 1)
		w = strings.Replace(w, `"title":"Dragon Heart - Book 1: Stone Will"`, `"title":"`+title+`"`, 1)
		return strings.Replace(w, `"position":"1"`, `"position":"`+position+`"`, 1)
	}
	m := packMeta(stoneWillAtVolume,
		`{"kind":"work","id":"dh-2","score":89,"reasons":{"title":0.5,"author":"full","series":"conflict","runtime":0}}`,
		`{"kind":"work","id":"dh-pack","score":88,"reasons":{"title":1,"author":"full","series":"position","runtime":0}}`,
		`{"kind":"work","id":"dh-other-pack","score":85,"reasons":{"title":0.9,"author":"full","series":"position","runtime":0}}`)
	m.works["dh-2"] = volume("dh-2", "Dragon Heart - Book 2: Black Steel", "2")
	m.works["dh-pack"] = volume("dh-pack", "Dragon Heart: Books 1-3", "1-3")
	cands, err := m.service(t).Candidates(context.Background(), packRun(packQuery))
	if err != nil {
		t.Fatal(err)
	}
	if ids := workIDs(cands); len(ids) != 2 || ids[0] != "dh-pack" || ids[1] != "dh-other-pack" {
		t.Errorf("candidates = %v, want the pack with the work behind it as its runner-up", ids)
	}
}

// A work tied by the series' name alone that holds no single position in it may
// be the pack under a title PackOf does not read ("The Dragon Heart Trilogy"): kept.
func TestCandidatesKeepANameOnlyWorkWithNoPosition(t *testing.T) {
	t.Parallel()
	nameOnly := `{"kind":"work","id":"dragon-heart-book-1-stone-will","score":80,
		"reasons":{"title":0.6,"author":"full","series":"name","runtime":0}}`
	for position, kept := range map[string]bool{"": true, "1": false} {
		m := packMeta(nameOnly, matabarResult)
		w := strings.Replace(stoneWillWork, `"title":"Dragon Heart - Book 1: Stone Will"`, `"title":"The Dragon Heart Trilogy"`, 1)
		m.works["dragon-heart-book-1-stone-will"] = strings.Replace(w, `"position":"1"`, fmt.Sprintf(`"position":%q`, position), 1)
		q := packQuery
		q.Title, q.Path = "Dragon Heart: The Complete Collection", "Kirill Klevanski/Dragon Heart: The Complete Collection"
		cands, err := m.service(t).Candidates(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		ids := workIDs(cands)
		if got := len(ids) > 0 && ids[0] == "dragon-heart-book-1-stone-will"; got != kept {
			t.Errorf("position %q: candidates = %v, want kept %v", position, ids, kept)
		}
	}
}
