package meta

import (
	"context"
	"strings"
	"testing"
)

// server#608: "The Sign of the Four" (a 65-minute fixture, Sherlock Holmes #2,
// no language anywhere) was proposed as "Der Avalon-Ritus", the German Sherlock
// Holmes series' second volume, at 83: metaserve's series listing vouched for it
// (same series name, same position, its runtime exact), which lifts a title
// sharing nothing with the book's. A book whose title is clearly in another
// language than such a candidate's leaves it out, so the run proposes the work
// its title names.
const (
	avalonWork = `{"id":"der-avalon-ritus","title":"Der Avalon-Ritus","language":"de",
		"authors":[{"id":"arthur-conan-doyle","name":"Arthur Conan Doyle"}],
		"series":[{"id":"sherlock-holmes-2","name":"Sherlock Holmes","position":"2"}],
		"recordings":[{"id":"hans-peter-korff-2025","narrators":[{"id":"hpk","name":"Hans Peter Korff"}],"runtime_min":65,"asin":[{"region":"de","asin":"B0AVALON01"}]}]}`
	signWork = `{"id":"the-sign-of-the-four-soundcraft-audiobooks","title":"The Sign of the Four (SoundCraft Audiobooks)","language":"en",
		"authors":[{"id":"arthur-conan-doyle","name":"Arthur Conan Doyle"}],
		"series":[{"id":"sherlock-holmes","name":"Sherlock Holmes","position":"2"}],
		"recordings":[{"id":"soundcraft","narrators":[{"id":"sc","name":"Some Reader"}],"runtime_min":215,"asin":[{"region":"us","asin":"B0SIGNFOUR"}]}]}`
	avalonResult = `{"kind":"work","id":"der-avalon-ritus","score":83,
		"reasons":{"title":0.2,"author":"full","series":"position","runtime":0,"narrator":"none"}}`
	signResult = `{"kind":"work","id":"the-sign-of-the-four-soundcraft-audiobooks","score":64,
		"reasons":{"title":0.88,"author":"full","series":"position","runtime":2.308,"narrator":"none"}}`
)

var signQuery = MatchQuery{Title: "The Sign of the Four", Series: "Sherlock Holmes", SeriesIndex: 2,
	Author: "Arthur Conan Doyle", Duration: 65 * 60, Path: "Arthur Conan Doyle/Sherlock Holmes/02 - The Sign of the Four", IsFolder: true}

func signMeta() *bestMeta {
	return &bestMeta{
		body:  matchBody(avalonResult, signResult),
		works: map[string]string{"der-avalon-ritus": avalonWork, "the-sign-of-the-four-soundcraft-audiobooks": signWork},
	}
}

func workIDs(cands []MatchCandidate) []string {
	ids := make([]string, len(cands))
	for i, c := range cands {
		ids[i] = c.WorkID
	}
	return ids
}

func TestCandidatesLeaveOutAListingInAnotherLanguage(t *testing.T) {
	t.Parallel()
	best := signQuery
	best.BestOnly, best.Limit, best.NoDetailsBelow = true, 2, 60
	for name, q := range map[string]MatchQuery{"dialog": signQuery, "run": best} {
		cands, err := signMeta().service(t).Candidates(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		if len(cands) != 1 || cands[0].WorkID != "the-sign-of-the-four-soundcraft-audiobooks" || cands[0].Title == "" {
			t.Errorf("%s: candidates = %v, want the work the title names, with its details", name, workIDs(cands))
		}
	}
}

// A run asks for one hit more than it keeps while the rule may leave one out, so
// the work behind a listing left out is still there as the best's runner-up
// (its lead is read from it), and the answer stays within the run's limit.
func TestCandidatesKeepARunnerUpBehindAListingLeftOut(t *testing.T) {
	t.Parallel()
	const other = `{"kind":"work","id":"the-sign-of-four-other","score":61,
		"reasons":{"title":0.8,"author":"full","series":"position","runtime":0.3,"narrator":"none"}}`
	q := signQuery
	q.BestOnly, q.Limit, q.NoDetailsBelow = true, 2, 60
	m := signMeta()
	m.body = matchBody(avalonResult, signResult, other)
	cands, err := m.service(t).Candidates(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if got := m.got.Get("limit"); got != "3" {
		t.Errorf("works/match asked for %s, want 3: the run's 2 and one the rule may leave out", got)
	}
	if ids := workIDs(cands); len(ids) != 2 || ids[0] != "the-sign-of-the-four-soundcraft-audiobooks" || ids[1] != "the-sign-of-four-other" {
		t.Errorf("candidates = %v, want the work the title names, then its runner-up", ids)
	}

	// Nothing left out: the run's limit, as before.
	m = signMeta()
	m.body = matchBody(signResult, other, avalonResult)
	if cands, err = m.service(t).Candidates(context.Background(), q); err != nil {
		t.Fatal(err)
	}
	if len(cands) != 2 {
		t.Errorf("candidates = %v, want the run's 2", workIDs(cands))
	}
	// A title saying no language asks for the run's limit alone.
	q.Title = "Sherlock Holmes 2"
	m = signMeta()
	if _, err := m.service(t).Candidates(context.Background(), q); err != nil {
		t.Fatal(err)
	}
	if got := m.got.Get("limit"); got != "2" {
		t.Errorf("works/match asked for %s with no title language, want 2", got)
	}
}

// Each fact the rule stands on, taken away, keeps the listing: it is left out only
// when nothing else said which language the book is in and the candidate won on
// its listing alone.
func TestCandidatesKeepAListingTheRuleDoesNotCover(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		q    func(*MatchQuery)
		body string
		work string // the listed work's record, when not avalonWork
	}{
		// metaserve judges a stated language itself.
		"the book states its language": {q: func(q *MatchQuery) { q.Language = "en" }},
		// The admin's own search.
		"typed text": {q: func(q *MatchQuery) { q.Text = "Avalon" }},
		// A title in no clear language.
		"title says no language": {q: func(q *MatchQuery) { q.Title = "Sherlock Holmes 2" }},
		// The title the book carries in the candidate's own language.
		"the same language": {q: func(q *MatchQuery) { q.Title = "Das Zeichen der Vier und der" }},
		// A title the candidate's shares words with is the title agreeing.
		"its title agrees": {body: matchBody(`{"kind":"work","id":"der-avalon-ritus","score":83,
			"reasons":{"title":0.5,"author":"full","series":"position","runtime":0}}`, signResult)},
		// A language the record does not know ("mul", "und") is no other one.
		"its language unknown": {work: strings.Replace(avalonWork, `"language":"de"`, `"language":"mul"`, 1)},
		// Not the series listing's vouch.
		"no series position": {body: matchBody(`{"kind":"work","id":"der-avalon-ritus","score":83,
			"reasons":{"title":0.2,"author":"full","series":"name","runtime":0}}`, signResult)},
	} {
		q := signQuery
		if tc.q != nil {
			tc.q(&q)
		}
		m := signMeta()
		if tc.body != "" {
			m.body = tc.body
		}
		if tc.work != "" {
			m.works["der-avalon-ritus"] = tc.work
		}
		cands, err := m.service(t).Candidates(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		if len(cands) != 2 || cands[0].WorkID != "der-avalon-ritus" {
			t.Errorf("%s: candidates = %v, want the listing kept first", name, workIDs(cands))
		}
	}
}
