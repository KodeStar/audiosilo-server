package matchrun

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/meta"
)

var martian = meta.MatchCandidate{
	WorkID: "the-martian", Title: "The Martian", Authors: []meta.MetaPersonRef{{Name: "Andy Weir"}},
	FirstPublished: "2011-09-27", Description: "Stranded.", CoverURL: "https://c/work.jpg",
	WebURL: "https://meta/work?id=the-martian",
	Series: []meta.MatchSeries{{Name: "Mars", Position: "1"}},
	Recordings: []meta.MatchRecording{{
		ID: "bray", RuntimeMin: 634, Narrators: []meta.MetaPersonRef{{Name: "R. C. Bray"}},
		ASINs:    []string{"B0UK000001", "B0US000001"},
		ASINRefs: []meta.ASINRef{{Region: "uk", ASIN: "B0UK000001"}, {Region: "us", ASIN: "B0US000001"}}, ASINRegion: "uk",
		ISBNs: []string{"978-0553418026"}, CoverURL: "https://c/rec.jpg", ReleaseDate: "2013-03-22",
	}},
}

func TestPropose(t *testing.T) {
	p := Propose(&martian, &martian.Recordings[0])
	want := map[string]string{
		"title": "The Martian", "author": "Andy Weir", "narrator": "R. C. Bray", "series": "Mars",
		"series_index": "1", "published": "2011", "description": "Stranded.", "asin": "B0UK000001",
		"isbn": "9780553418026",
	}
	if !maps.Equal(p.Values, want) {
		t.Fatalf("values = %v, want %v", p.Values, want)
	}
	if p.ASINRegion != "uk" || p.CoverURL != "https://c/rec.jpg" || p.RecordingID != "bray" || p.WorkID != "the-martian" ||
		p.Narrators != "R. C. Bray" || p.RuntimeMin != 634 {
		t.Fatalf("proposal = %+v", p)
	}

	// No recording: the work's own values, its cover, the year from the work.
	p = Propose(&martian, nil)
	if p.Values["asin"] != "" || p.Values["narrator"] != "" || p.ASINRegion != "" || p.CoverURL != "https://c/work.jpg" ||
		p.Values["published"] != "2011" {
		t.Fatalf("no recording = %+v", p)
	}

	// A value an override would refuse is left out; the year falls back to the
	// recording's release.
	odd := martian
	odd.FirstPublished = ""
	odd.Series = []meta.MatchSeries{{Name: "Mars", Position: "one"}}
	p = Propose(&odd, &odd.Recordings[0])
	if _, ok := p.Values["series_index"]; ok || p.Values["published"] != "2013" {
		t.Fatalf("odd = %v", p.Values)
	}
}

// TestProposeEditionFields: the work's subtitle and language and the recording's
// publisher are offered; abridged only when the recording is marked so (the
// community's false is also "not recorded"). Fill fills them on a book without
// them, overwrite replaces a file's, and an admin's own stays either way.
func TestProposeEditionFields(t *testing.T) {
	t.Parallel()
	c := martian
	c.Subtitle, c.Language = "A Novel", "en"
	c.Recordings = slices.Clone(martian.Recordings)
	c.Recordings[0].Publisher = "Podium Publishing"
	p := Propose(&c, &c.Recordings[0])
	for field, want := range map[string]string{"subtitle": "A Novel", "language": "en", "publisher": "Podium Publishing"} {
		if p.Values[field] != want {
			t.Errorf("%s = %q, want %q", field, p.Values[field], want)
		}
	}
	if _, ok := p.Values["abridged"]; ok {
		t.Errorf("an unmarked recording offered abridged: %v", p.Values)
	}
	c.Recordings[0].Abridged = true
	if p = Propose(&c, &c.Recordings[0]); p.Values["abridged"] != "true" {
		t.Errorf("abridged = %q, want true", p.Values["abridged"])
	}
	if p := Propose(&c, nil); p.Values["publisher"] != "" || p.Values["subtitle"] != "A Novel" {
		t.Errorf("no recording: %v, want the work's subtitle and no publisher", p.Values)
	}

	st := state(map[string]string{"title": "The Martian", "language": "English", "publisher": "Mine"}, []string{"publisher"}, false)
	set, _ := planSet(ScopeFill, st, p)
	if set["subtitle"] != "A Novel" || set["abridged"] != "true" || set["language"] != "" || set["publisher"] != "" {
		t.Errorf("fill = %v, want the subtitle and abridged only", set)
	}
	set, _ = planSet(ScopeOverwrite, st, p)
	if set["language"] != "en" || set["publisher"] != "" {
		t.Errorf("overwrite = %v, want the language replaced and the admin's publisher kept", set)
	}
}

// TestProposeSeriesForTheRecording: the series proposed are the chosen
// recording's (an edition named for it first, as the community service's
// candidate lists them per recording); with no recording, the work's own.
func TestProposeSeriesForTheRecording(t *testing.T) {
	t.Parallel()
	hp := meta.MatchSeries{ID: "harry-potter", Name: "Harry Potter", Position: "2"}
	cast := meta.MatchSeries{ID: "hp-full-cast", Name: "Harry Potter (Full-Cast Editions)", Position: "2"}
	c := meta.MatchCandidate{
		WorkID: "chamber", Title: "Harry Potter and the Chamber of Secrets", Series: []meta.MatchSeries{hp},
		Recordings: []meta.MatchRecording{{ID: "dale", Series: []meta.MatchSeries{hp}}, {ID: "cast", Series: []meta.MatchSeries{cast, hp}}},
	}
	for _, tc := range []struct {
		rec              *meta.MatchRecording
		series, moreJSON string
	}{
		{&c.Recordings[0], "Harry Potter", ""},
		{nil, "Harry Potter", ""},
		{&c.Recordings[1], "Harry Potter (Full-Cast Editions)", `[{"name":"Harry Potter","position":2}]`},
	} {
		p := Propose(&c, tc.rec)
		if p.Values["series"] != tc.series || p.Values["series_index"] != "2" || p.Values["more_series"] != tc.moreJSON {
			t.Errorf("recording %v: values = %v, want series %q more %q", tc.rec, p.Values, tc.series, tc.moreJSON)
		}
	}
}

// planSet is Plan's fields to set and its cover, for the tests that write no
// revert.
func planSet(scope string, st *catalog.MatchState, p catalog.MatchProposal) (map[string]string, bool) {
	w := Plan(scope, st, p)
	return w.Set, w.Cover
}

// state is a book as Plan sees it: field -> value (source tag), with overrides.
func state(values map[string]string, edited []string, coverMissing bool) *catalog.MatchState {
	st := &catalog.MatchState{Fields: map[string]catalog.FieldValue{}, CoverMissing: coverMissing}
	for _, f := range catalog.OverrideFields {
		fv := catalog.FieldValue{Value: values[f]}
		if fv.Value != "" {
			fv.Source = catalog.SourceTag
		}
		if slices.Contains(edited, f) {
			fv.Source, fv.Locked = catalog.SourceEdited, true
		}
		st.Fields[f] = fv
	}
	return st
}

func keys(m map[string]string) []string {
	out := slices.Collect(maps.Keys(m))
	slices.Sort(out)
	return out
}

func TestPlan(t *testing.T) {
	p := Propose(&martian, &martian.Recordings[0])
	// A typical unmatched book: a title and an author from the tags (the title
	// with fluff), a narrator the admin typed themselves, nothing else.
	book := map[string]string{"title": "The Martian (Unabridged)", "author": "Andy Weir", "narrator": "Bray"}
	st := state(book, []string{"narrator"}, true)

	for _, tc := range []struct {
		scope string
		want  []string
		cover bool
	}{
		{ScopeIDs, []string{"asin", "isbn"}, false},
		// Fill tidies the cluttered tag title (tidyTitle).
		{ScopeFill, []string{"asin", "description", "isbn", "published", "series", "series_index", "title"}, true},
		// Overwrite replaces the tag title too, never the admin's narrator.
		{ScopeOverwrite, []string{"asin", "description", "isbn", "published", "series", "series_index", "title"}, true},
	} {
		set, cover := planSet(tc.scope, st, p)
		if got := keys(set); !slices.Equal(got, tc.want) || cover != tc.cover {
			t.Errorf("%s: set %v cover %v, want %v %v", tc.scope, got, cover, tc.want, tc.cover)
		}
	}

	// A book with a cover keeps it; a value the book already has isn't "set".
	st = state(map[string]string{"title": "The Martian", "series": "Mars"}, nil, false)
	set, cover := planSet(ScopeFill, st, p)
	if cover || set["title"] != "" || set["series"] != "" || set["series_index"] != "1" {
		t.Fatalf("fill over a cover = %v %v", set, cover)
	}

	// A position never lands beside another series: the book's own "Red Planet"
	// (kept by fill) has no place for Mars's "1".
	st = state(map[string]string{"title": "The Martian", "series": "Red Planet"}, nil, false)
	set, _ = planSet(ScopeFill, st, p)
	if _, ok := set["series_index"]; ok {
		t.Fatalf("fill put Mars #1 beside Red Planet: %v", set)
	}
	// ...but overwrite, which replaces the series too, sets both.
	set, _ = planSet(ScopeOverwrite, st, p)
	if set["series"] != "Mars" || set["series_index"] != "1" {
		t.Fatalf("overwrite = %v", set)
	}
	// An admin-edited series stays, and so the position stays off it.
	st = state(map[string]string{"title": "The Martian", "series": "Red Planet"}, []string{"series"}, false)
	set, _ = planSet(ScopeOverwrite, st, p)
	if _, ok := set["series_index"]; ok || set["series"] != "" {
		t.Fatalf("overwrite beside an edited series = %v", set)
	}

	// No cover on offer, no cover taken.
	bare := p
	bare.CoverURL = ""
	if _, cover := planSet(ScopeFill, state(nil, nil, true), bare); cover {
		t.Fatal("took a cover there is none of")
	}
}

func TestPlanRepick(t *testing.T) {
	p := catalog.MatchProposal{Values: map[string]string{"asin": "B0UK000001"}}
	community := &catalog.MatchState{Fields: map[string]catalog.FieldValue{
		"asin": {Value: "B0US000001", Source: catalog.SourceCommunity, Locked: true},
	}}
	if got := PlanRepick(community, p); got["asin"] != "B0UK000001" {
		t.Fatalf("repick = %v", got)
	}
	for name, fv := range map[string]catalog.FieldValue{
		"admin's own":    {Value: "B0US000001", Source: catalog.SourceEdited, Locked: true},
		"from the tags":  {Value: "B0US000001", Source: catalog.SourceTag},
		"enrichment":     {Value: "B0US000001", Source: catalog.SourceCommunity},
		"already chosen": {Value: "B0UK000001", Source: catalog.SourceCommunity, Locked: true},
	} {
		st := &catalog.MatchState{Fields: map[string]catalog.FieldValue{"asin": fv}}
		if got := PlanRepick(st, p); len(got) != 0 {
			t.Errorf("%s: repick = %v, want nothing", name, got)
		}
	}

	// The run looked B0US000001 up: applied while the book still has it, but a
	// hand match since (another record, still a community override) keeps its
	// own ASIN (R-34).
	found := p
	found.FoundBy = "asin:B0US000001"
	if got := PlanRepick(community, found); got["asin"] != "B0UK000001" {
		t.Errorf("repick of the ASIN it looked up = %v", got)
	}
	handMatched := &catalog.MatchState{Fields: map[string]catalog.FieldValue{
		"asin": {Value: "B0US000999", Source: catalog.SourceCommunity, Locked: true},
	}}
	if got := PlanRepick(handMatched, found); len(got) != 0 {
		t.Errorf("repick over a hand match = %v, want nothing", got)
	}
	// An item recorded before FoundBy is judged by the source alone, as before.
	if got := PlanRepick(handMatched, p); got["asin"] != "B0UK000001" {
		t.Errorf("repick of an older item = %v", got)
	}
}

func TestClassify(t *testing.T) {
	ids := catalog.MatchProposal{Values: map[string]string{"asin": "B0UK000001"}}
	withRuntime := func(minutes int) catalog.MatchProposal {
		return catalog.MatchProposal{Values: ids.Values, RuntimeMin: minutes}
	}
	cands := func(scores ...int) []meta.MatchCandidate {
		out := make([]meta.MatchCandidate, len(scores))
		for i, s := range scores {
			out[i].Score = s
		}
		return out
	}
	for name, tc := range map[string]struct {
		cands []meta.MatchCandidate
		p     catalog.MatchProposal
		want  string
	}{
		"confident":         {cands(91), ids, catalog.OutcomeAuto},
		"confident, a lead": {cands(95, 85), ids, catalog.OutcomeAuto},
		"too close":         {cands(95, 86), ids, catalog.OutcomeReview},
		"too low":           {cands(89), ids, catalog.OutcomeReview},
		"no identifier":     {cands(100), catalog.MatchProposal{Values: map[string]string{"title": "x"}}, catalog.OutcomeReview},
		"nothing":           {nil, ids, catalog.OutcomeNone},
		// The unabridged The Burning (7h 13m) against a work holding only its
		// dramatization (357 min, 18% short), as metaserve scored it (#129).
		"another edition's length": {cands(90), withRuntime(357), catalog.OutcomeReview},
		"a length within 10%":      {cands(90), withRuntime(400), catalog.OutcomeAuto},
		"a recording of no length": {cands(90), withRuntime(0), catalog.OutcomeAuto},
	} {
		if got, _, _ := Classify(tc.cands, tc.p, 7*3600+13*60, false); got != tc.want {
			t.Errorf("%s: %s, want %s", name, got, tc.want)
		}
	}
	if _, score, runnerUp := Classify(cands(95, 85), ids, 0, false); score != 95 || runnerUp != 85 {
		t.Fatalf("scores = %d %d", score, runnerUp)
	}
	// Below ReviewFloor metaserve's best candidate is no match, its scores kept.
	scored := func(scores ...int) []meta.MatchCandidate {
		out := cands(scores...)
		for i := range out {
			out[i].Reasons = &meta.MatchReasons{}
		}
		return out
	}
	if got, score, runnerUp := Classify(scored(59, 40), ids, 0, false); got != catalog.OutcomeNone || score != 59 || runnerUp != 40 {
		t.Fatalf("a weak match: %s %d %d", got, score, runnerUp)
	}
	if got, _, _ := Classify(scored(ReviewFloor), ids, 0, false); got != catalog.OutcomeReview {
		t.Fatalf("a match at the floor: %s, want review", got)
	}
	// An older metaserve's search scores on its own scale: the floor says nothing.
	if got, _, _ := Classify(cands(59, 40), ids, 0, false); got != catalog.OutcomeReview {
		t.Fatalf("a fallback's 59: %s, want review", got)
	}
	// A book of unknown length isn't held back by the recording's.
	if got, _, _ := Classify(cands(90), withRuntime(357), 0, false); got != catalog.OutcomeAuto {
		t.Fatalf("an unknown length: %s", got)
	}
	// 10-20% off is the book's edition when its narrator reads the recording; more
	// is another edition, whoever reads it.
	for name, tc := range map[string]struct {
		minutes  int
		narrated bool
		want     string
	}{
		"allowed: 15% off, the narrator's":      {368, true, catalog.OutcomeAuto},
		"denied: 15% off, no narrator vouching": {368, false, catalog.OutcomeReview},
		"denied: 25% off, the narrator's":       {325, true, catalog.OutcomeReview},
	} {
		if got, _, _ := Classify(cands(95), withRuntime(tc.minutes), 7*3600+13*60, tc.narrated); got != tc.want {
			t.Errorf("%s: %s, want %s", name, got, tc.want)
		}
	}
}

// TestPlanSeries: a work in several series (Guards! Guards! is Discworld #8 and
// City Watch #1). The book keeps one main series and gets the others as
// more_series; its position is the community's in the series it keeps.
func TestPlanSeries(t *testing.T) {
	const watch = "Discworld: Ankh-Morpork City Watch"
	guards := meta.MatchCandidate{
		WorkID: "guards-guards", Title: "Guards! Guards!",
		Series: []meta.MatchSeries{{Name: "Discworld", Position: "8"}, {Name: watch, Position: "1"}, {Name: "Omnibus", Position: "1-3"}},
	}
	p := Propose(&guards, nil)
	if got := p.Values["more_series"]; got != `[{"name":"`+watch+`","position":1},{"name":"Omnibus","position":1,"position_end":3}]` {
		t.Fatalf("proposed more_series = %s", got)
	}

	// No series yet: the work's main one, and the rest beside it.
	set, _ := planSet(ScopeFill, state(map[string]string{"title": "Guards! Guards!"}, nil, false), p)
	if set["series"] != "Discworld" || set["series_index"] != "8" ||
		set["more_series"] != `[{"name":"`+watch+`","position":1},{"name":"Omnibus","position":1,"position_end":3}]` {
		t.Fatalf("fill on no series = %v", set)
	}

	// Filed under City Watch by its folder: fill keeps that, numbers it as City
	// Watch numbers it (not Discworld's 8), and adds Discworld beside it.
	st := state(map[string]string{"title": "Guards! Guards!", "series": watch}, nil, false)
	set, _ = planSet(ScopeFill, st, p)
	if _, ok := set["series"]; ok || set["series_index"] != "1" ||
		set["more_series"] != `[{"name":"Discworld","position":8},{"name":"Omnibus","position":1,"position_end":3}]` {
		t.Fatalf("fill on City Watch = %v", set)
	}

	// Overwrite keeps it too (the work is in City Watch, as the match dialog
	// offers it), numbered there.
	st = state(map[string]string{"title": "Guards! Guards!", "series": watch, "series_index": "8"}, nil, false)
	if set, _ := planSet(ScopeOverwrite, st, p); set["series"] != "" || set["series_index"] != "1" ||
		set["more_series"] != `[{"name":"Discworld","position":8},{"name":"Omnibus","position":1,"position_end":3}]` {
		t.Fatalf("overwrite on City Watch = %v", set)
	}

	// A work listed twice in one series (an omnibus counted again) takes its
	// first position there, and the series isn't listed again beside it.
	twice := Propose(&meta.MatchCandidate{WorkID: "gg", Title: "Guards! Guards!",
		Series: []meta.MatchSeries{{Name: "Discworld", Position: "8"}, {Name: "Discworld", Position: "8.5"}}}, nil)
	st = state(map[string]string{"title": "Guards! Guards!", "series": "Discworld"}, nil, false)
	if set, _ := planSet(ScopeFill, st, twice); set["series_index"] != "8" || set["more_series"] != "" {
		t.Fatalf("fill from a work listed twice = %v", set)
	}

	// The admin's own City Watch stays under overwrite, and its position becomes
	// City Watch's, though the tags' 8 happens to be Discworld's.
	st = state(map[string]string{"title": "Guards! Guards!", "series": watch, "series_index": "8"}, []string{"series"}, false)
	if set, _ := planSet(ScopeOverwrite, st, p); set["series_index"] != "1" || set["series"] != "" {
		t.Fatalf("overwrite beside an edited City Watch = %v", set)
	}

	// Filed under a series the community doesn't list ("Watch" for City Watch,
	// say): most likely the main one spelled otherwise, so only the work's other
	// series go beside it.
	st = state(map[string]string{"title": "Guards! Guards!", "series": "Pratchett Discworld"}, nil, false)
	if set, _ := planSet(ScopeFill, st, p); set["more_series"] != `[{"name":"`+watch+`","position":1},{"name":"Omnibus","position":1,"position_end":3}]` {
		t.Fatalf("fill beside an unlisted series = %v", set)
	}

	// The admin's own list stays, under any scope.
	st = state(map[string]string{"title": "Guards! Guards!", "more_series": `[{"name":"Mine","position":2}]`}, []string{"more_series"}, false)
	if set, _ := planSet(ScopeOverwrite, st, p); set["more_series"] != "" {
		t.Fatalf("overwrite replaced the admin's list: %v", set)
	}
	// A list the book already has isn't "set".
	st = state(map[string]string{"title": "Guards! Guards!", "series": "Discworld", "series_index": "8",
		"more_series": `[{"name":"` + watch + `","position":1},{"name":"Omnibus","position":1,"position_end":3}]`}, nil, false)
	if set, _ := planSet(ScopeOverwrite, st, p); len(set) != 0 {
		t.Fatalf("overwrite on a book that has it all = %v", set)
	}
}

// polluted is a book an earlier match filed under every series of its work: a
// full-cast edition as its main series and a narrator's edition beside it, all
// written by the community (scanned: the path's "Harry Potter").
func polluted(edited ...string) *catalog.MatchState {
	st := state(nil, nil, false)
	set := func(field, value, scanned string) {
		fv := catalog.FieldValue{Value: value, Source: catalog.SourceCommunity, Scanned: scanned, Locked: true}
		if slices.Contains(edited, field) {
			fv.Source = catalog.SourceEdited
		}
		st.Fields[field] = fv
	}
	set("series", "Harry Potter (Full-Cast Editions)", "Harry Potter")
	set("series_index", "2", "")
	set("more_series", `[{"name":"Harry Potter (Narrated by Stephen Fry)","position":2}]`, "")
	return st
}

// TestPlanOverwriteReplacesTheSeries: overwrite REPLACES a book's series with the
// community's current ones (here: Harry Potter alone, the editions left out by
// the series rules), reverting a series value the community wrote that it no
// longer offers; fill and ids change nothing a book has. An admin's own series
// stay under every scope.
func TestPlanOverwriteReplacesTheSeries(t *testing.T) {
	t.Parallel()
	p := catalog.MatchProposal{Values: map[string]string{"series": "Harry Potter", "series_index": "2"}}

	w := Plan(ScopeOverwrite, polluted(), p)
	if !maps.Equal(w.Set, map[string]string{"series": "Harry Potter"}) || !slices.Equal(w.Revert, []string{"more_series"}) {
		t.Fatalf("overwrite = set %v revert %v, want Harry Potter set and the edition reverted", w.Set, w.Revert)
	}
	for _, scope := range []string{ScopeFill, ScopeIDs} {
		if w := Plan(scope, polluted(), p); !w.Empty() {
			t.Errorf("%s = %+v, want nothing (the book has series)", scope, w)
		}
	}
	// The admin's own main series stays; the community's other series still go.
	w = Plan(ScopeOverwrite, polluted("series"), p)
	if _, ok := w.Set["series"]; ok || !slices.Equal(w.Revert, []string{"more_series"}) {
		t.Fatalf("edited series = set %v revert %v", w.Set, w.Revert)
	}
	// The admin's own other series stay too.
	if w := Plan(ScopeOverwrite, polluted("more_series"), p); slices.Contains(w.Revert, "more_series") {
		t.Fatalf("edited more_series reverted: %v", w.Revert)
	}

	// The community lists no series for the book any more: every series value it
	// wrote goes, back to the files' ("Harry Potter" from the path).
	w = Plan(ScopeOverwrite, polluted(), catalog.MatchProposal{Values: map[string]string{}})
	if len(w.Set) != 0 || !slices.Equal(w.Revert, []string{"series", "series_index", "more_series"}) {
		t.Fatalf("no community series = set %v revert %v", w.Set, w.Revert)
	}
	// A series from the files is never reverted (there is no override to drop).
	if w := Plan(ScopeOverwrite, state(map[string]string{"series": "Discworld"}, nil, false), catalog.MatchProposal{Values: map[string]string{}}); !w.Empty() {
		t.Fatalf("tag series = %+v, want nothing", w)
	}
}

// TestPlanOverwriteRevertsOnlyWhatItCan: a position the community no longer
// gives goes back to the files' only beside the series the files number (never
// the tags' Red Planet #3 beside Mars), and a list of other series the community
// offers that can't be stored takes none away.
func TestPlanOverwriteRevertsOnlyWhatItCan(t *testing.T) {
	t.Parallel()
	community := func(scannedSeries string) *catalog.MatchState {
		st := state(nil, nil, false)
		st.Fields["series"] = catalog.FieldValue{Value: "Mars (Full-Cast Editions)", Source: catalog.SourceCommunity, Scanned: scannedSeries, Locked: true}
		st.Fields["series_index"] = catalog.FieldValue{Value: "1", Source: catalog.SourceCommunity, Scanned: "3", Locked: true}
		return st
	}
	unnumbered := catalog.MatchProposal{Values: map[string]string{"series": "Mars"}}
	w := Plan(ScopeOverwrite, community("Red Planet"), unnumbered)
	if w.Set["series"] != "Mars" || slices.Contains(w.Revert, "series_index") {
		t.Fatalf("beside another series = set %v revert %v, want Mars set and the position kept", w.Set, w.Revert)
	}
	if w := Plan(ScopeOverwrite, community("Mars"), unnumbered); !slices.Contains(w.Revert, "series_index") {
		t.Fatalf("beside the files' series = revert %v, want the files' position back", w.Revert)
	}

	st := state(map[string]string{"series": "Main"}, nil, false)
	st.Fields["more_series"] = catalog.FieldValue{Value: `[{"name":"Old","position":1}]`, Source: catalog.SourceCommunity, Locked: true}
	tooLong := catalog.MatchProposal{Values: map[string]string{"series": "Main",
		"more_series": `[{"name":"` + strings.Repeat("x", 5000) + `","position":1}]`}}
	if w := Plan(ScopeOverwrite, st, tooLong); slices.Contains(w.Revert, "more_series") {
		t.Fatalf("a list that can't be stored = revert %v, want the book's kept", w.Revert)
	}
}

func TestLengthFits(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		runtimeMin int
		seconds    float64
		narrated   bool
		want       bool
	}{
		{634, 634 * 60, false, true},
		{600, 634 * 60, false, true},  // 5% short
		{357, 433 * 60, false, false}, // the dramatization against the unabridged book
		{0, 634 * 60, false, true},    // the recording states no runtime
		{634, 0, false, true},         // the book's length is unknown
		{540, 634 * 60, false, false}, // 15% short, no narrator vouching
		{540, 634 * 60, true, true},   // 15% short, the book's narrator reads it
		{730, 634 * 60, true, true},   // 15% long, the book's narrator reads it
		{508, 634 * 60, true, true},   // 19.9% short, inside the edge
		{475, 634 * 60, true, false},  // 25% short: the narrator's other edition
		{357, 433 * 60, true, true},   // 17.6% short, read by the book's narrator
	} {
		if got := lengthFits(catalog.MatchProposal{RuntimeMin: tc.runtimeMin}, tc.seconds, tc.narrated); got != tc.want {
			t.Errorf("lengthFits(%d min, %v s, narrated %v) = %v, want %v", tc.runtimeMin, tc.seconds, tc.narrated, got, tc.want)
		}
	}
}

// TestNarratorReads: the book's narrator vouches for the proposed recording only
// when metaserve found the narrator in full and that recording's credit names them;
// a surname, no agreement, another of the work's recordings or no recording at all
// vouch for nothing.
func TestNarratorReads(t *testing.T) {
	t.Parallel()
	work := func(narrator string) *meta.MatchCandidate {
		return &meta.MatchCandidate{Reasons: &meta.MatchReasons{Narrator: narrator}, Recordings: []meta.MatchRecording{
			{ID: "wheaton", RuntimeMin: 540, Narrators: []meta.MetaPersonRef{{Name: "Wil Wheaton"}}},
			{ID: "bray", RuntimeMin: 540, Narrators: []meta.MetaPersonRef{{Name: "R. C. Bray"}}},
			{ID: "cast", RuntimeMin: 540, Narrators: []meta.MetaPersonRef{{Name: "Full Cast"}, {Name: "Various"}, {Name: "Wil Wheaton"}}},
		}}
	}
	plain := func(c *meta.MatchCandidate) *meta.MatchCandidate { c.PlainBook = true; return c }
	proposing := func(id string) catalog.MatchProposal { return catalog.MatchProposal{RecordingID: id, RuntimeMin: 540} }
	wheaton := []string{"Wil Wheaton"}
	for name, tc := range map[string]struct {
		c         *meta.MatchCandidate
		p         catalog.MatchProposal
		narrators []string
		want      bool
	}{
		"allowed: in full, on the proposed recording":     {work("full"), proposing("wheaton"), wheaton, true},
		"allowed: a middle initial the credit leaves out": {work("full"), proposing("wheaton"), []string{"Wil G. Wheaton"}, true},
		"denied: in full, on another of the recordings":   {work("full"), proposing("bray"), wheaton, false},
		"denied: a surname":                               {work("surname"), proposing("wheaton"), []string{"Wheaton"}, false},
		"denied: no agreement":                            {work("none"), proposing("wheaton"), []string{"Ann Reader"}, false},
		"denied: no narrator judged":                      {work(""), proposing("wheaton"), wheaton, false},
		"denied: no reasons":                              {&meta.MatchCandidate{Recordings: work("full").Recordings}, proposing("wheaton"), wheaton, false},
		"denied: no recording proposed":                   {work("full"), catalog.MatchProposal{}, wheaton, false},
		"denied: a recording the work doesn't hold":       {work("full"), proposing("gone"), wheaton, false},
		"denied: a full cast's credit":                    {work("full"), proposing("cast"), []string{"Full Cast"}, false},
		"denied: a credit for nobody in particular":       {work("full"), proposing("cast"), []string{"Various"}, false},
		"allowed: a reader beside a full cast":            {work("full"), proposing("cast"), []string{"Full Cast", "Wil Wheaton"}, true},
		"denied: a plain book's reader in a full cast":    {plain(work("full")), proposing("cast"), wheaton, false},
		"allowed: a plain book's reader on his own":       {plain(work("full")), proposing("wheaton"), wheaton, true},
		"allowed: a book crediting the cast, its reader":  {plain(work("full")), proposing("cast"), []string{"Full Cast", "Wil Wheaton"}, true},
	} {
		if got := narratorReads(tc.c, tc.p, tc.narrators); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// TestPlanSeriesRange: a community position that is a range (an omnibus, "1-3")
// is written as the range, the main series' position or another series' entry,
// and the review shows it with its end.
func TestPlanSeriesRange(t *testing.T) {
	omnibus := meta.MatchCandidate{
		WorkID: "saga-1-3", Title: "Saga: Books 1-3",
		Series: []meta.MatchSeries{{Name: "Saga", Position: "1-3"}, {Name: "Box Sets", Position: "2 - 4"}, {Name: "Huge", Position: "1-500"}},
	}
	p := Propose(&omnibus, nil)
	if p.Values["series_index"] != "1-3" ||
		p.Values["more_series"] != `[{"name":"Box Sets","position":2,"position_end":4},{"name":"Huge","position":0}]` {
		t.Fatalf("proposed = %v", p.Values)
	}
	st := state(map[string]string{"title": "Saga Omnibus"}, nil, false)
	w := Plan(ScopeFill, st, p)
	if w.Set["series"] != "Saga" || w.Set["series_index"] != "1-3" {
		t.Fatalf("fill = %v", w.Set)
	}
	ch := changeOf(st, w)
	if ch.Series == nil || ch.Series.To[0] != (catalog.SeriesRef{Name: "Saga", Position: 1, PositionEnd: 3}) {
		t.Fatalf("review = %+v", ch.Series)
	}
	// Filed under Box Sets already: its position there is the range 2-4.
	st = state(map[string]string{"title": "Saga Omnibus", "series": "Box Sets"}, nil, false)
	if set, _ := planSet(ScopeFill, st, p); set["series_index"] != "2-4" ||
		set["more_series"] != `[{"name":"Saga","position":1,"position_end":3},{"name":"Huge","position":0}]` {
		t.Fatalf("fill under Box Sets = %v", set)
	}
}

// TestClassifyIdentifierHit: the ASIN or ISBN the query sent finding a work
// makes it the book whatever the runner-up scores (Dune found by its ASIN beside
// a 95 for another Dune), still within the length gate and with an identifier
// to attach; a runner-up found by the identifier too would be a duplicate in the
// community data, held for review.
func TestClassifyIdentifierHit(t *testing.T) {
	t.Parallel()
	ids := catalog.MatchProposal{Values: map[string]string{"asin": "B0UK000001"}}
	hit := func(score int, by string) meta.MatchCandidate {
		return meta.MatchCandidate{Score: score, Reasons: &meta.MatchReasons{Identifier: by}}
	}
	plain := func(score int) meta.MatchCandidate {
		return meta.MatchCandidate{Score: score, Reasons: &meta.MatchReasons{}}
	}
	judged := func(score int, title *float64, series string) meta.MatchCandidate {
		return meta.MatchCandidate{Score: score, Reasons: &meta.MatchReasons{Identifier: "asin", Title: title, Series: series}}
	}
	for name, tc := range map[string]struct {
		cands []meta.MatchCandidate
		p     catalog.MatchProposal
		want  string
	}{
		"an identifier hit, a close runner-up":  {[]meta.MatchCandidate{hit(100, "asin"), plain(95)}, ids, catalog.OutcomeAuto},
		"an identifier hit alone":               {[]meta.MatchCandidate{hit(100, "isbn")}, ids, catalog.OutcomeAuto},
		"two identifier hits":                   {[]meta.MatchCandidate{hit(100, "asin"), hit(100, "asin")}, ids, catalog.OutcomeReview},
		"an identifier hit of another length":   {[]meta.MatchCandidate{hit(100, "asin"), plain(95)}, catalog.MatchProposal{Values: ids.Values, RuntimeMin: 300}, catalog.OutcomeReview},
		"an identifier hit with nothing to set": {[]meta.MatchCandidate{hit(100, "asin")}, catalog.MatchProposal{Values: map[string]string{}}, catalog.OutcomeReview},
		"no identifier, a close runner-up":      {[]meta.MatchCandidate{plain(100), plain(95)}, ids, catalog.OutcomeReview},
		"a hit behind a best with no reasons":   {[]meta.MatchCandidate{{Score: 100}, hit(100, "asin")}, ids, catalog.OutcomeReview},
		"a hit, a runner-up with no reasons":    {[]meta.MatchCandidate{hit(100, "asin"), {Score: 95}}, ids, catalog.OutcomeAuto},
		// server#306: a tag ASIN naming another book. Chamber of Secrets carrying
		// Philosopher's Stone's ASIN: metaserve's title 0.62, the series at another
		// position.
		"another volume's ASIN":                {[]meta.MatchCandidate{judged(100, new(0.62), "conflict")}, ids, catalog.OutcomeReview},
		"a title that disagrees":               {[]meta.MatchCandidate{judged(100, new(0.3), "position")}, ids, catalog.OutcomeReview},
		"a title just under the bar":           {[]meta.MatchCandidate{judged(100, new(IdentifierTitleAgree-0.01), "")}, ids, catalog.OutcomeReview},
		"a title at the bar":                   {[]meta.MatchCandidate{judged(100, new(IdentifierTitleAgree), "")}, ids, catalog.OutcomeAuto},
		"no title judged":                      {[]meta.MatchCandidate{judged(100, nil, "position")}, ids, catalog.OutcomeAuto},
		"no title judged, no series sent":      {[]meta.MatchCandidate{judged(100, nil, "")}, ids, catalog.OutcomeAuto},
		"the same title, numbered another way": {[]meta.MatchCandidate{judged(100, new(1.0), "conflict")}, ids, catalog.OutcomeAuto},
		"a conflict, a title not the same":     {[]meta.MatchCandidate{judged(100, new(0.8), "conflict")}, ids, catalog.OutcomeReview},
		"a conflict, no title judged":          {[]meta.MatchCandidate{judged(100, nil, "conflict")}, ids, catalog.OutcomeReview},
		"a weak title, no identifier hit":      {[]meta.MatchCandidate{{Score: 95, Reasons: &meta.MatchReasons{Title: new(0.3)}}}, ids, catalog.OutcomeAuto},
	} {
		if got, _, _ := Classify(tc.cands, tc.p, 600*60, false); got != tc.want {
			t.Errorf("%s: %s, want %s", name, got, tc.want)
		}
	}
}

// TestTidyTitle: fill replaces a title only when the files add nothing but
// clutter to the community's; a real extra word, a number no position states, an
// edited title or a title the community one isn't in stays.
func TestTidyTitle(t *testing.T) {
	t.Parallel()
	prop := func(title, subtitle, series, index string, more ...catalog.SeriesRef) catalog.MatchProposal {
		v := map[string]string{"title": title, "subtitle": subtitle, "series": series, "series_index": index}
		if len(more) > 0 {
			v["more_series"] = catalog.EncodeMoreSeries(more)
		}
		return catalog.MatchProposal{Values: v}
	}
	for _, tc := range []struct {
		file string
		p    catalog.MatchProposal
		want string
	}{
		{"Book of the Dead", prop("Dead", "", "", ""), ""},
		{"The Epic Fantasy", prop("Fantasy", "", "", ""), ""},
		{"Forge Master: A LitRPG Adventure (The Tower Series, Book 1) (Unabridged)", prop("Forge Master", "", "The Tower", "1"), "Forge Master"},
		{"Dead of the Book", prop("Dead", "", "", ""), ""},
		{"Book of the Dead: An Epic Fantasy", prop("Dead", "", "", ""), ""},
		{"Dune: An Epic Fantasy", prop("Dune", "", "", ""), "Dune"},
		{"20 - Hilldiggers", prop("Hilldiggers", "", "Polity", "2"), "Hilldiggers"},
		{"20 Hilldiggers", prop("Hilldiggers", "", "Polity", "2"), ""},
		{"20 - Hilldiggers Part Two", prop("Hilldiggers", "", "Polity", "2"), ""},
		{"The Verity: Part One: Part One", prop("The Verity: Part One", "", "The Verity", "1"), "The Verity: Part One"},
		{"The Verity: Part One: Part Two", prop("The Verity: Part One", "", "The Verity", "2"), ""},
		{"The Verity: Part One: Part One", prop("The Verity", "", "The Verity", "1"), ""},
		{"Mystic Knight: Emergence: (The Mystic Knight Book 1)", prop("Emergence", "", "The Mystic Knight", "1"), "Emergence"},
		{"Primal Hunter 3: Book III: LitRPG/Epic Progression (Unabridged)", prop("Primal Hunter 3", "", "The Primal Hunter", "3"), "Primal Hunter 3"},
		{"The Way of Kings: Book One of the Stormlight Archive", prop("The Way of Kings", "", "The Stormlight Archive", "1"), "The Way of Kings"},
		{"Sharpe's Eagle - Sharpe, Book 8", prop("Sharpe's Eagle", "", "Richard Sharpe", "", catalog.SeriesAt("Sharpe", "8")), "Sharpe's Eagle"},
		{"A Parade of Horribles - Dungeon Crawler Carl, Book 8", prop("A Parade of Horribles", "Dungeon Crawler Carl, Book 8", "", ""), "A Parade of Horribles"},
		{"the martian", prop("The Martian", "", "", ""), "The Martian"},
		{"THE MARTIAN", prop("The Martian", "", "", ""), "The Martian"},
		{"Dune (Unabridged), Vol. 1st", prop("Dune", "", "", "1"), "Dune"},
		// A position with a decimal point, and a range: each of its numbers is stated.
		{"Secret History - Mistborn, Book 3.5", prop("Secret History", "", "Mistborn", "3.5"), "Secret History"},
		{"The Bands of Mourning Vol 1-3", prop("The Bands of Mourning", "", "Mistborn", "1-3"), "The Bands of Mourning"},
		// The series as the catalogue dresses it: a trailing Series, an ordering note.
		{"Emergence: Dragon Heart, Book 1", prop("Emergence", "", "Dragon Heart Series", "1"), "Emergence"},
		{"Memory: Vorkosigan Saga, Book 11", prop("Memory", "", "Vorkosigan Saga (Chronological)", "11"), "Memory"},
		// Named twice, without its article; a series inside another comes out whole.
		{"Sharpe: Sharpe's Eagle (Sharpe Book 8)", prop("Sharpe's Eagle", "", "The Sharpe", "8"), "Sharpe's Eagle"},
		{"Emergence: The Mystic Knight Saga, Book 1", prop("Emergence", "", "Mystic Knight", "1", catalog.SeriesAt("The Mystic Knight Saga", "1")), "Emergence"},
		{"Dune: Deluxe Edition", prop("Dune", "", "", ""), ""},
		// A number no position states: another volume, or the book's own title.
		{"Dune (Unabridged), Vol. 1st", prop("Dune", "", "", ""), ""},
		{"Primal Hunter 3", prop("Primal Hunter", "", "The Primal Hunter", "1"), ""},
		{"Divergent, Book 2", prop("Divergent", "", "Divergent", "1"), ""},
		{"The Stand, Volume 2", prop("The Stand", "", "", ""), ""},
		{"Fahrenheit 451", prop("Fahrenheit", "", "", ""), ""},
		{"Blade Runner 2049", prop("Blade Runner", "", "", ""), ""},
		{"Malcolm X", prop("Malcolm", "", "", ""), ""},
		{"I, Robot", prop("Robot", "", "", ""), ""},
		{"Alien³", prop("Alien", "", "", ""), ""},
		// A real word left over: another book, another edition, a split of the
		// book, a subtitle the community doesn't have.
		{"Dune Messiah", prop("Dune", "", "Dune", ""), ""},
		{"The Martian (Dramatized Adaptation)", prop("The Martian", "", "", ""), ""},
		{"Dune (Abridged)", prop("Dune", "", "", ""), ""},
		{"The Way of Kings, Part 1", prop("The Way of Kings", "", "The Stormlight Archive", "1"), ""},
		{"Emergence: A Tale of Knights", prop("Emergence", "", "The Mystic Knight", ""), ""},
		{"Dune Mix", prop("Dune", "", "", ""), ""},
		// The community title isn't in it, or it is the title already, or only its
		// style differs.
		{"Harry Potter 1", prop("Harry Potter and the Philosopher's Stone", "", "Harry Potter", "1"), ""},
		{"Emergence", prop("Emergence", "", "", ""), ""},
		{"Emergence (Unabridged)", prop("", "", "", ""), ""},
		{"Blood and Gold", prop("Blood And Gold", "", "", ""), ""},
		{"Dune™", prop("Dune", "", "", ""), ""},
		// Marks spell a word: these two are not the same word.
		{"कोमा", prop("काम", "", "", ""), ""},
	} {
		st := state(map[string]string{"title": tc.file}, nil, false)
		if got := tidyTitle(st, tc.p); got != tc.want {
			t.Errorf("%q under %v: %q, want %q", tc.file, tc.p.Values, got, tc.want)
		}
	}
	// A book's own series counts as clutter too, set or scanned, its position with
	// it, in its main series or another.
	const fool = "Golden Fool - Tawny Man 2"
	st := state(map[string]string{"title": fool, "series": "Tawny Man", "series_index": "2"}, nil, false)
	if got := tidyTitle(st, prop("Golden Fool", "", "", "")); got != "Golden Fool" {
		t.Errorf("the book's own series: %q", got)
	}
	st = state(map[string]string{"title": fool, "series": "Elderlings", "series_index": "15"}, nil, false)
	st.Fields[catalog.FieldSeries] = catalog.FieldValue{Value: "Elderlings", Scanned: "Tawny Man"}
	st.Fields[catalog.FieldSeriesIndex] = catalog.FieldValue{Value: "15", Scanned: "2"}
	if got := tidyTitle(st, prop("Golden Fool", "", "", "")); got != "Golden Fool" {
		t.Errorf("the book's scanned series: %q", got)
	}
	st = state(map[string]string{"title": fool, "more_series": catalog.EncodeMoreSeries([]catalog.SeriesRef{catalog.SeriesAt("Tawny Man", "2")})}, nil, false)
	if got := tidyTitle(st, prop("Golden Fool", "", "", "")); got != "Golden Fool" {
		t.Errorf("the book's own other series: %q", got)
	}
	st = state(map[string]string{"title": fool, "series": "Tawny Man"}, nil, false)
	if got := tidyTitle(st, prop("Golden Fool", "", "", "")); got != "" {
		t.Errorf("its series, no position stating the 2: %q", got)
	}
}

// TestPlanTidiesOnlyUnderFill: the tidy is fill's; ids writes no title, an
// admin's edited title is never touched under any scope, and overwrite
// replaces the title as it always did.
func TestPlanTidiesOnlyUnderFill(t *testing.T) {
	t.Parallel()
	p := catalog.MatchProposal{Values: map[string]string{"title": "Emergence", "series": "The Mystic Knight", "series_index": "1", "asin": "B0EM000001"}}
	cluttered := map[string]string{"title": "Emergence (The Mystic Knight Book 1)"}
	if set, _ := planSet(ScopeFill, state(cluttered, nil, false), p); set["title"] != "Emergence" {
		t.Errorf("fill: %v", set)
	}
	if set, _ := planSet(ScopeIDs, state(cluttered, nil, false), p); set["title"] != "" {
		t.Errorf("ids tidied the title: %v", set)
	}
	for _, scope := range Scopes {
		if set, _ := planSet(scope, state(cluttered, []string{"title"}, false), p); set["title"] != "" {
			t.Errorf("%s replaced an edited title: %v", scope, set)
		}
	}
	extra := map[string]string{"title": "Emergence: The Knight's Vigil"}
	if set, _ := planSet(ScopeFill, state(extra, nil, false), p); set["title"] != "" {
		t.Errorf("fill replaced a title with real extra words: %v", set)
	}
	if set, _ := planSet(ScopeOverwrite, state(extra, nil, false), p); set["title"] != "Emergence" {
		t.Errorf("overwrite: %v", set)
	}
}

// TestQueryForLanguage: a query sends the book's own language, else its tags',
// and never the marketplace's: a book that says none sends none in any region.
func TestQueryForLanguage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ lang, tag, region, want string }{
		// A book with no language sends none, whatever the region.
		{"", "", "de", ""}, {"", "", "uk", ""}, {"", "", "jp", ""}, {" ", "", "jp", ""}, {"", "", "", ""},
		{"", "", "zz", ""},
		// The book's own language, in any region.
		{"fr", "", "uk", "fr"}, {"en-GB", "", "de", "en"},
		// The tags' language comes after the book's own.
		{"", "German", "uk", "german"}, {"it", "German", "uk", "it"},
		// A placeholder says nothing, and falls back to nothing.
		{"", "N/A", "uk", ""}, {"", "XXX", "de", ""}, {"", "mis", "de", ""}, {"", "und", "uk", ""},
		{"XXX", "German", "uk", "german"},
	} {
		if got := QueryFor(&catalog.Book{Title: "X", Language: tc.lang, TagLanguage: tc.tag}, tc.region, "").Language; got != tc.want {
			t.Errorf("language %q, tag %q on %q: %q, want %q", tc.lang, tc.tag, tc.region, got, tc.want)
		}
	}
	if got := QueryFor(&catalog.Book{Narrator: "Kate Reading & Michael Kramer"}, "", "").Narrators; !slices.Equal(got, []string{"Kate Reading", "Michael Kramer"}) {
		t.Errorf("narrators = %q", got)
	}
}

// TestQueryForLibraryLanguage: a book saying no language sends its library's; one
// saying its own (or its tags') keeps that, in a library of any language.
func TestQueryForLibraryLanguage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ lang, tag, library, want string }{
		{"", "", "de", "de"}, {"", "und", "de", "de"}, {"", "", "", ""},
		{"", "English", "de", "english"}, {"fr", "", "de", "fr"},
	} {
		if got := QueryFor(&catalog.Book{Language: tc.lang, TagLanguage: tc.tag}, "us", tc.library).Language; got != tc.want {
			t.Errorf("language %q, tag %q in a %q library: %q, want %q", tc.lang, tc.tag, tc.library, got, tc.want)
		}
	}
	if got := QueryFor(&catalog.Book{Genres: []string{"Radio Drama"}}, "", "").Genres; !slices.Equal(got, []string{"Radio Drama"}) {
		t.Errorf("genres = %q", got)
	}
}

// TestLibraryLanguage: a library takes the language nearly all of its books that say
// one agree on, its spellings read as one; too few books saying one, or two languages
// side by side, take none.
func TestLibraryLanguage(t *testing.T) {
	t.Parallel()
	n := func(lang, tag string, books int) catalog.LanguageCount {
		return catalog.LanguageCount{Language: lang, TagLanguage: tag, Books: books}
	}
	for _, tc := range []struct {
		name   string
		counts []catalog.LanguageCount
		want   string
	}{
		// The benchmark's shape: 1,188 "english", 374 "English", 31 "eng", 78 "und",
		// the rest untagged.
		{"the benchmark", []catalog.LanguageCount{n("", "english", 1188), n("", "English", 374), n("", "eng", 31), n("", "und", 78), n("", "", 2373)}, "en"},
		{"a German library", []catalog.LanguageCount{n("", "Deutsch", 30), n("", "ger", 25), n("de", "", 10), n("", "", 400)}, "de"},
		{"the book's own beats its tags", []catalog.LanguageCount{n("fr", "English", 25), n("", "", 5)}, "fr"},
		{"an Arabic library, metaserve's spellings", []catalog.LanguageCount{n("", "Arabic", 12), n("", "ara", 10)}, "ar"},
		{"untagged books say nothing", []catalog.LanguageCount{n("", "en", 20), n("", "", 5000)}, "en"},
		{"one in ten another language", []catalog.LanguageCount{n("", "en", 90), n("", "de", 10)}, "en"},
		{"denied: a fifth another language", []catalog.LanguageCount{n("", "en", 80), n("", "de", 20)}, ""},
		{"denied: too few say one", []catalog.LanguageCount{n("", "en", 19), n("", "", 3)}, ""},
		{"denied: placeholders say nothing", []catalog.LanguageCount{n("", "und", 100), n("xxx", "", 100)}, ""},
		{"a French library, accented or not", []catalog.LanguageCount{n("", "Français", 15), n("", "francais", 10)}, "fr"},
		{"Norwegian's two written standards are one", []catalog.LanguageCount{n("", "nb", 15), n("no", "", 10)}, "no"},
		{"denied: half in a language metaserve does not know", []catalog.LanguageCount{n("", "en", 50), n("", "kor", 50)}, ""},
		{"multilingual says nothing", []catalog.LanguageCount{n("", "English", 85), n("", "Multilingual", 15)}, "en"},
		{"denied: none", nil, ""},
	} {
		if got := LibraryLanguage(tc.counts); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestQueryForTagHints: a book with no ASIN or ISBN of its own sends hints as
// the book's identifiers (metaserve looks them up), an Audiobookshelf import's
// ahead of its tags' (a tag's ASIN, which metaserve would ask first, never
// beside an import's ISBN); one with either of its own sends only its own, never
// a hint beside it.
func TestQueryForTagHints(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		book               catalog.Book
		wantASIN, wantISBN string
	}{
		{"hints alone", catalog.Book{TagASIN: "B0TAG00001", TagISBN: "9780000000005"}, "B0TAG00001", "9780000000005"},
		{"its own ASIN", catalog.Book{ASIN: "B0OWN00001", TagASIN: "B0TAG00001", TagISBN: "9780000000005"}, "B0OWN00001", ""},
		{"its own ISBN", catalog.Book{ISBN: "9780000000006", TagASIN: "B0TAG00001"}, "", "9780000000006"},
		{"nothing", catalog.Book{}, "", ""},
		// An Audiobookshelf hint comes before a tag's: the tag's ISBN is asked
		// only after the import's ASIN, and its ASIN (asked first) never beside
		// the import's ISBN.
		{"an ABS hint over a tag's", catalog.Book{HintASIN: "B0ABS00001", TagASIN: "B0TAG00001", TagISBN: "9780000000005"},
			"B0ABS00001", "9780000000005"},
		{"an ABS ISBN, no tag ASIN beside it", catalog.Book{HintISBN: "9780000000007", TagASIN: "B0TAG00001", TagISBN: "9780000000005"},
			"", "9780000000007"},
		{"both ABS identifiers", catalog.Book{HintASIN: "B0ABS00001", HintISBN: "9780000000007", TagASIN: "B0TAG00001", TagISBN: "9780000000005"},
			"B0ABS00001", "9780000000007"},
		{"its own over an ABS hint", catalog.Book{ASIN: "B0OWN00001", HintASIN: "B0ABS00001", HintISBN: "9780000000007"},
			"B0OWN00001", ""},
	} {
		q := QueryFor(&tc.book, "", "")
		// Only a tag's or an import's identifier is a hint, never the book's own.
		wantHint := tc.name == "hints alone" || strings.HasPrefix(tc.name, "an ABS") || tc.name == "both ABS identifiers"
		if q.BookIdentifierHint != wantHint {
			t.Errorf("%s: BookIdentifierHint = %v, want %v", tc.name, q.BookIdentifierHint, wantHint)
		}
		if q.BookASIN != tc.wantASIN || q.BookISBN != tc.wantISBN {
			t.Errorf("%s: BookASIN %q BookISBN %q, want %q %q", tc.name, q.BookASIN, q.BookISBN, tc.wantASIN, tc.wantISBN)
		}
	}
}

func TestPreviewUsesOverwritePlan(t *testing.T) {
	for _, st := range []*catalog.MatchState{
		state(nil, nil, true),
		state(map[string]string{"series": "My series"}, []string{"series"}, false),
		state(map[string]string{"series": "City Watch"}, nil, true),
	} {
		c := martian
		c.Series = []meta.MatchSeries{{Name: "Discworld", Position: "8"}, {Name: "City Watch", Position: "1-3"}}
		rec := &c.Recordings[0]
		got := Preview(st, &c, rec)
		want := Plan(ScopeOverwrite, st, Propose(&c, rec))
		if !maps.Equal(want.Set, got.Set) || !slices.Equal(want.Revert, got.Revert) || got.Cover != want.Cover || got.Match != (want.Anchor != nil) {
			t.Fatalf("preview = %+v, plan = %+v", got, want)
		}
		switch st.Fields[catalog.FieldSeries].Value {
		case "":
			// Declining the offered series leaves the book none: Discworld is
			// not listed among its other series either.
			if got.Values["series_index"] != "8" || got.AlternateSeries.Values["series_index"] != "" ||
				got.AlternateSeries.Values["more_series"] != `[{"name":"City Watch","position":1,"position_end":3}]` {
				t.Fatalf("series-less book = %+v", got)
			}
		case "My series":
			if got.Values["series_index"] != "" || got.AlternateSeries.Values["series_index"] != "8" {
				t.Fatalf("edited main series = %+v", got)
			}
		case "City Watch":
			if got.Values["series"] != "City Watch" || got.Values["series_index"] != "1-3" {
				t.Fatalf("own main series = %+v", got)
			}
		}
	}
}

// TestPlanClearedSeries: a book whose series an admin cleared (an empty edit)
// keeps none, and the series offered as its main one isn't filed among its
// other series instead; the work's other series still are.
func TestPlanClearedSeries(t *testing.T) {
	c := martian
	c.Series = []meta.MatchSeries{{Name: "Discworld", Position: "8"}, {Name: "City Watch", Position: "1"}}
	p := Propose(&c, nil)
	st := state(nil, []string{"series"}, false)
	for _, scope := range []string{ScopeFill, ScopeOverwrite} {
		w := Plan(scope, st, p)
		if _, ok := w.Set["series"]; ok || w.Set["series_index"] != "" ||
			w.Set["more_series"] != `[{"name":"City Watch","position":1}]` {
			t.Fatalf("%s over a cleared series = %v", scope, w.Set)
		}
	}
	// Ticking the series in the dialog takes it with its position.
	if alt := Preview(st, &c, nil).AlternateSeries; alt == nil || alt.Set["series_index"] != "8" ||
		alt.Set["more_series"] != `[{"name":"City Watch","position":1}]` {
		t.Fatalf("alternate = %+v", alt)
	}
}

// TestPreviewKeptSeries: unticking the series a match would set keeps the
// book's own series together: no position of the offered series beside it, the
// offered series not added beside a series the community doesn't list (most
// likely it, spelled the book's own way), and a respelling of the book's own
// series keeping its position.
func TestPreviewKeptSeries(t *testing.T) {
	c := martian
	c.Series = []meta.MatchSeries{{Name: "Discworld", Position: "8"}, {Name: "City Watch", Position: "1"}}
	for _, tc := range []struct {
		own, index string
	}{
		{own: "Red Planet"},
		{own: "discworld", index: "8"},
	} {
		st := state(map[string]string{"series": tc.own}, nil, false)
		got := Preview(st, &c, nil)
		if got.Set["series"] != "Discworld" || got.Set["series_index"] != "8" {
			t.Fatalf("%s: default = %+v", tc.own, got.Set)
		}
		alt := got.AlternateSeries
		watch := `[{"name":"City Watch","position":1}]`
		if alt == nil || alt.Values["series_index"] != tc.index || alt.Set["series_index"] != tc.index ||
			alt.Values["more_series"] != watch || alt.Set["more_series"] != watch {
			t.Fatalf("%s: alternate = %+v", tc.own, alt)
		}
	}
}

// TestPreviewMatchAlone: with nothing ticked, the dialog records a new match by
// itself only for a book with no ASIN or ISBN of its own; never the match it
// already has.
func TestPreviewMatchAlone(t *testing.T) {
	rec := &martian.Recordings[0]
	for _, tc := range []struct {
		name   string
		st     *catalog.MatchState
		anchor catalog.MatchAnchor
		want   bool
	}{
		{name: "no identifiers", st: state(nil, nil, false), want: true},
		{name: "own ASIN", st: state(map[string]string{"asin": "B0OTHER001"}, nil, false)},
		{name: "own ISBN", st: state(map[string]string{"isbn": "9780000000002"}, nil, false)},
		{name: "recorded match", st: state(nil, nil, false), anchor: catalog.MatchAnchor{WorkID: martian.WorkID, RecordingID: rec.ID}},
		{name: "another recording", st: state(nil, nil, false), anchor: catalog.MatchAnchor{WorkID: martian.WorkID, RecordingID: "other"}, want: true},
	} {
		tc.st.Anchor = tc.anchor
		if got := Preview(tc.st, &martian, rec); got.MatchAlone != tc.want || (got.MatchAlone && !got.Match) {
			t.Errorf("%s: match_alone = %v (match %v), want %v", tc.name, got.MatchAlone, got.Match, tc.want)
		}
	}
}

func TestPreviewRecordsOffered(t *testing.T) {
	rec := &martian.Recordings[0]
	st := state(nil, nil, false)
	st.Anchor = catalog.MatchAnchor{WorkID: martian.WorkID, RecordingID: rec.ID}
	if !Preview(st, &martian, rec).RecordsOffered {
		t.Fatal("newly offered identifiers cannot be accepted")
	}
	st.Anchor.OfferedASIN, st.Anchor.OfferedISBN = "B0UK000001", "9780553418026"
	if Preview(st, &martian, rec).RecordsOffered {
		t.Fatal("already offered identifiers are offered again")
	}
	st.Anchor.OfferedASIN = ""
	st.Fields[catalog.FieldASIN] = catalog.FieldValue{Value: "B0UK000001", Source: catalog.SourceTag}
	if Preview(st, &martian, rec).RecordsOffered {
		t.Fatal("the book's own ASIN is offered again")
	}
	onlyASIN := *rec
	onlyASIN.ISBNs = nil
	st.Fields[catalog.FieldASIN] = catalog.FieldValue{}
	st.Anchor.OfferedASIN = "B0UK000001"
	if Preview(st, &martian, &onlyASIN).RecordsOffered {
		t.Fatal("missing ISBN made an unchanged ASIN available to accept")
	}
	st.Anchor.OfferedASIN = "B0OUTDATED"
	if !Preview(st, &martian, &onlyASIN).RecordsOffered {
		t.Fatal("a changed ASIN must be available to accept even without an ISBN")
	}
}

// TestJudgeRecordingFollowsHint: a run proposes the dialog's default recording. An
// identifier hint naming an off-length recording gives way to the one that fits; the
// book's own identifier (an unknown_asin run's) keeps the recording it names.
func TestJudgeRecordingFollowsHint(t *testing.T) {
	t.Parallel()
	c := martian
	c.RecordingID = "abridged"
	c.Reasons = &meta.MatchReasons{Identifier: "asin"}
	c.Recordings = []meta.MatchRecording{{ID: "abridged", RuntimeMin: 300}, {ID: "unabridged", RuntimeMin: 634}}
	seconds := 634.0 * 60
	for _, tc := range []struct {
		book catalog.Book
		want string
	}{
		{catalog.Book{TagASIN: "B0TAG00001", Duration: seconds}, "unabridged"},
		{catalog.Book{ASIN: "B0OWN00001", Duration: seconds}, "abridged"},
	} {
		q := QueryFor(&tc.book, "us", "")
		cands := []meta.MatchCandidate{c}
		if got := judge(cands, q, seconds, "us").proposal.RecordingID; got != tc.want {
			t.Errorf("hint %v: proposed %q, want %q", q.BookIdentifierHint, got, tc.want)
		}
		if got := meta.ProposedRecording(&cands[0], QueryFor(&tc.book, "us", "")); got == nil || got.ID != tc.want {
			t.Errorf("hint %v: dialog default %v, want %q", q.BookIdentifierHint, got, tc.want)
		}
	}
}

func TestPreviewPreservesCataloguedAlternateTitle(t *testing.T) {
	c := meta.MatchCandidate{WorkID: "potter", Title: "Harry Potter and the Philosopher's Stone", AlternateTitles: []string{"Harry Potter and the Sorcerer's Stone"}}
	for _, tc := range []struct {
		title     string
		wantWrite bool
	}{
		{"Harry Potter and the Sorcerer’s Stone (Full-Cast Edition)", false},
		{"Harry Potter and the Sorcerer's Stone", false},
		{"Harry Potter and the Sorcerer's Stone: The Sequel", true},
		{"A completely different book", true},
	} {
		st := state(map[string]string{"title": tc.title}, nil, false)
		got := Preview(st, &c, nil)
		_, wrote := got.Set[catalog.FieldTitle]
		if wrote != tc.wantWrite {
			t.Errorf("%q: title write = %v, want %v", tc.title, wrote, tc.wantWrite)
		}
		if got.Values[catalog.FieldTitle] != c.Title {
			t.Errorf("canonical title not offered for %q", tc.title)
		}
		if !tc.wantWrite {
			fill := Plan(ScopeFill, st, Propose(&c, nil))
			if _, wrote := fill.Set[catalog.FieldTitle]; wrote {
				t.Errorf("fill changed alternate title %q", tc.title)
			}
		}
	}
}
