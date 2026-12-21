// Package matchrun matches many books against the community metadata at once
// (Health > Not matched > Find matches). A run first only looks: it matches each
// book the way the console's match dialog does (meta.Service.Candidates), sorts it
// confident / needs review / no match, and records what the best candidate offers.
// Nothing changes until the admin applies the run, choosing how much it may write
// (a Scope). Applying writes community overrides (catalog.EditBook, source
// community) and, where a book has no cover, the community cover, so every change
// is a reversible override, exactly as accepting a match by hand is; the match
// itself is recorded with them (catalog.MatchAnchor, which the book page's Unlink
// removes).
//
// A repick run looks again at books whose ASIN a community match set, for the same
// recording's ASIN in the preferred Audible marketplace (config metadata.region),
// which the community data may have gained since. A refresh run looks the books
// that already have an ASIN or ISBN up by it, falling back to the book's recorded
// community match when the community doesn't know it, and a book matched with
// neither by that match, to fill in the details the match didn't bring; it never
// changes a book's own identifier (one with neither may take its recording's).
package matchrun

import (
	"cmp"
	"context"
	"regexp"
	"slices"
	"strings"

	"github.com/kodestar/audiosilo-meta/pkg/model"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/meta"
	"github.com/kodestar/audiosilo-server/internal/names"
	"github.com/kodestar/audiosilo-server/pkg/match"
)

// What a match must have to be applied unasked: a score of at least AutoScore,
// AutoLead ahead of the next candidate (two works that both fit are a choice for
// the admin), an ASIN or ISBN to attach, and, when both lengths are known, a
// recording within meta.PlausibleRuntimeOff of the book's length, or within
// meta.NarratedRuntimeOff when the book's narrator reads it (lengthFits; the
// closest recording of a work can still be another edition: the unabridged book
// of a work that holds only its dramatization).
// An identifier hit (the ASIN or ISBN the query sent named the work: in a run a
// hint, an Audiobookshelf import's or a tag's, or an unknown_asin run's book's own
// ASIN, which the community has learned since the report) needs no lead:
// it is the book. A runner-up that is one too would be two works holding one
// identifier, the admin's choice; metaserve names one work per request today, so
// that is a guard, not a case a run meets. An identifier hit is the book only while
// the book's own title and series agree with it (identifierAgrees, server#306): a
// hint can name another book, Chamber of Secrets' tags carrying Philosopher's Stone's ASIN.
//
// A match with no ASIN or ISBN to attach (a store listing the community holds
// without one: LibraForge E6) is applied unasked on firmer ground instead
// (anchorFits): the same score and plain lead, the author in full and the series
// at the book's position (metaserve's reasons), and a recording whose length is
// known on both sides and within AnchorRuntimeOff of the book's. The book is then
// matched by its recorded community work (catalog.MatchAnchor), as an identifier
// would match it.
const (
	AutoScore = 90
	AutoLead  = 10
	// AnchorRuntimeOff is how far (relative) an identifier-less match's recording
	// may be off the book's length to be applied unasked: tighter than
	// meta.PlausibleRuntimeOff, as nothing else names the edition.
	AnchorRuntimeOff = 0.02
	// IdentifierTitleAgree is the title similarity (metaserve's reasons.title, 0-1)
	// an identifier hit needs to be applied unasked: below it the identifier most
	// likely names another book (Chamber of Secrets carrying Philosopher's Stone's
	// ASIN scores 0.62). Calibrated on the LibraForge benchmark: the highest value
	// that holds no more than 0.2% of its right automatic matches for review (7 of
	// 3,806, books whose title the files barely state: "Book 3", a subtitle alone).
	IdentifierTitleAgree = 0.65
	// IdentifierTitleSame is the title similarity an identifier hit at another
	// series position (reasons.series "conflict") needs: the same title, so the
	// position is the series numbered another way (The Witcher's novels counted
	// with or without its two story collections, a chronological order), not the
	// next volume's ASIN. A conflict with no title judged (metaserve leaves out a
	// title that is only the series' name and number, "Magus Reborn 3") is held.
	IdentifierTitleSame = 0.9
)

// ReviewFloor is the metaserve score a match run's best candidate needs to be
// held for review: below it the community most likely doesn't have the book (a
// weak fit is almost always another book), so the item records no match, detail
// DetailWeakMatch. An older metaserve's fallback search scores on another scale
// (scoreCandidate), where the floor says nothing: such a candidate stays for
// review. The match dialog has no floor: it lists up to meta's
// maxMatchCandidates (6) whatever their scores.
const ReviewFloor = 60

// How much applying a run may write.
const (
	// ScopeIDs attaches the ASIN/ISBN and records the community match
	// (catalog.MatchAnchor) only: the book is matched, and the player's community
	// enrichment finds it by the identifier; everything the files say stays.
	ScopeIDs = "ids"
	// ScopeFill also fills every field the book has empty, and its cover when it
	// has none; nothing it has is replaced, except a cluttered title it tidies
	// (tidyTitle).
	ScopeFill = "fill"
	// ScopeOverwrite takes every community value that differs, as accepting the
	// match dialog with its default ticks does. An admin's own edit stays either way.
	ScopeOverwrite = "overwrite"
)

// Scopes lists the scopes, narrowest first.
var Scopes = []string{ScopeIDs, ScopeFill, ScopeOverwrite}

// ValidScope reports whether s is one of Scopes.
func ValidScope(s string) bool { return slices.Contains(Scopes, s) }

// ScopesFor is the scopes an apply of a run in mode may name: every scope for a
// match; fill and overwrite for a refresh (a refresh is for the details: what ids
// alone would write, the identifier a store listing's recording gained and a
// merged work's new record, fill writes too); none for a repick, which writes its
// ASIN whatever the scope says.
func ScopesFor(mode string) []string {
	switch mode {
	case catalog.MatchModeRepick:
		return nil
	case catalog.MatchModeRefresh:
		return []string{ScopeFill, ScopeOverwrite}
	}
	return Scopes
}

// QueryFor is the match query for book b on a server preferring region: its own
// facts, as both the match dialog and a bulk run send them. A book with no ASIN
// or ISBN of its own sends hints instead: an Audiobookshelf import's
// (Book.HintASIN, HintISBN), else its tags' (TagASIN, TagISBN). metaserve asks
// the ASIN first and the ISBN only when it doesn't know that one, so a tag's
// ISBN goes beside an import's ASIN (asked second), but a tag's ASIN never
// beside an import's ISBN: it would be asked first, the tag ahead of the
// import. metaserve looks them up like the book's own, and an identifier hit
// whose length fits is confident while the book's title and series agree with it
// (Classify, identifierAgrees), but the book is matched only by what an apply
// writes.
// Its language is the book's, else its tags' (meta.NormalizeLanguage), else its
// library's (libraryLanguage, LibraryLanguage's answer: "" for none): never the
// region's, as a marketplace doesn't say what language a library is in.
// Its narrators are its narrator credit's names, its genres the book's.
func QueryFor(b *catalog.Book, region, libraryLanguage string) meta.MatchQuery {
	asin, isbn := b.ASIN, b.ISBN
	if asin == "" && isbn == "" {
		if b.HintISBN != "" {
			asin, isbn = b.HintASIN, b.HintISBN
		} else {
			asin, isbn = cmp.Or(b.HintASIN, b.TagASIN), b.TagISBN
		}
	}
	return meta.MatchQuery{
		Title: b.Title, Series: b.Series, SeriesIndex: b.SeriesIndex, SeriesIndexEnd: b.SeriesIndexEnd,
		Author: b.Author, Duration: b.Duration,
		Path: b.RelPath, IsFolder: b.IsFolder, BookASIN: asin, BookISBN: isbn, Region: region,
		BookIdentifierHint: b.ASIN == "" && b.ISBN == "" && (asin != "" || isbn != ""),
		Language:           cmp.Or(bookLanguage(b.Language, b.TagLanguage), libraryLanguage),
		Narrators:          names.Split(b.Narrator), Genres: b.Genres,
	}
}

// bookLanguage is the language a book says it is in: its own, else its tags'.
func bookLanguage(language, tagLanguage string) string {
	return cmp.Or(meta.NormalizeLanguage(language), meta.NormalizeLanguage(tagLanguage))
}

// What a library's books must say for a match to take their language as an untagged
// book's (LibraryLanguage). A wrong guess scores the book's own work as another
// language's, the very edition mix-up the language is sent to prevent, so the library
// must all but speak one: LanguageMinShare of the books that say a language, and
// LanguageMinBooks of them at least, as a handful says nothing of a library.
// The benchmark library is the shape this is for: 1,593 of 4,044 books tagged, every
// one English. A library of two languages, 80/20, takes none: a fifth of its
// untagged books would be sent the wrong one.
const (
	LanguageMinBooks = 20
	LanguageMinShare = 0.9
)

// LibraryLanguage is the language a library's books (counts, catalog.LanguageCounts)
// all but agree on (LanguageMinShare of those saying one, at least LanguageMinBooks of
// them), else "": what a book saying none is matched in (QueryFor). A book's own
// language, else its tags' (bookLanguage), is what it says, its spellings read as one
// language (languageCode: "English", "eng" and "en" are "en", the code sent).
func LibraryLanguage(counts []catalog.LanguageCount) string {
	by, said := map[string]int{}, 0
	for _, n := range counts {
		if l := languageCode(bookLanguage(n.Language, n.TagLanguage)); l != "" {
			by[l] += n.Books
			said += n.Books
		}
	}
	if said < LanguageMinBooks {
		return ""
	}
	for l, n := range by {
		if float64(n) >= LanguageMinShare*float64(said) {
			return l
		}
	}
	return ""
}

// LibraryLanguageOf reads the language of library libraryID (LibraryLanguage over
// catalog.LanguageCounts) for book b, "" without a read when b says its own
// (bookLanguage), as QueryFor sends a library's only for a book saying none. b nil
// always reads.
func LibraryLanguageOf(ctx context.Context, cat *catalog.Catalog, libraryID int64, b *catalog.Book) (string, error) {
	if b != nil && bookLanguage(b.Language, b.TagLanguage) != "" {
		return "", nil
	}
	counts, err := cat.LanguageCounts(ctx, libraryID)
	if err != nil {
		return "", err
	}
	return LibraryLanguage(counts), nil
}

// languageCode is a language as bookLanguage reads it ("english", "eng", "de"), as
// metaserve reads it (model.ReadLanguage: "English", "eng" and "en" are "en"), ""
// for a spelling that says no language ("multilingual"; und, mul, zxx and mis never
// get here, meta.NormalizeLanguage reads them as none). A language metaserve does
// not know stays as it is: sent, it reads as unknown there, but its books still
// count against LibraryLanguage's share, so a library half in it takes no language.
func languageCode(l string) string {
	if code := model.ReadLanguage(l); code != "" || noLanguage[l] {
		return code
	}
	return l
}

// noLanguage is the spellings model.ReadLanguage's table reads as no language.
var noLanguage = func() map[string]bool {
	out := map[string]bool{}
	for spelling, code := range model.LanguageSpellings() {
		if code == "" {
			out[spelling] = true
		}
	}
	return out
}()

var yearRE = regexp.MustCompile(`^\d{4}`)

// Propose is what candidate c offers a book as recording rec (nil = none): the
// match dialog's community values (Preview), each in stored form, a value an
// override would refuse left out. The ASIN is the
// recording's best for this server (meta.MatchRecording.ASINs is ordered by the
// preferred marketplace), named with its marketplace. The series are the ones a
// book that is rec is in (meta.MatchRecording.Series): an edition named for that
// recording first, never an edition of another recording. The subtitle and
// language are the work's, the publisher the recording's, and abridged the
// recording's claim (catalog.AbridgedClaim). The community's genres are not
// offered (a match candidate carries none).
func Propose(c *meta.MatchCandidate, rec *meta.MatchRecording) catalog.MatchProposal {
	p := catalog.MatchProposal{
		WorkID: c.WorkID, Title: c.Title, AlternateTitles: c.AlternateTitles, Authors: joinNames(c.Authors), WebURL: c.WebURL,
		CoverURL: c.CoverURL, Values: map[string]string{},
	}
	published := c.FirstPublished
	raw := map[string]string{
		catalog.FieldTitle: c.Title, catalog.FieldSubtitle: c.Subtitle, catalog.FieldAuthor: p.Authors,
		catalog.FieldLanguage: c.Language, catalog.FieldDescription: c.Description,
	}
	series := c.Series
	if rec != nil && rec.Series != nil {
		series = rec.Series
	}
	raw[catalog.FieldSeries], raw[catalog.FieldSeriesIndex], raw[catalog.FieldMoreSeries] =
		catalog.SeriesFields(series, func(s meta.MatchSeries) (string, string) { return s.Name, s.Position })
	if rec != nil {
		p.RecordingID, p.Narrators, p.RuntimeMin = rec.ID, joinNames(rec.Narrators), rec.RuntimeMin
		raw[catalog.FieldNarrator], raw[catalog.FieldPublisher] = p.Narrators, rec.Publisher
		raw[catalog.FieldAbridged] = catalog.AbridgedClaim(rec.Abridged)
		if published == "" {
			published = rec.ReleaseDate
		}
		if len(rec.ASINs) > 0 {
			raw[catalog.FieldASIN], p.ASINRegion = rec.ASINs[0], rec.ASINRegion
		}
		if len(rec.ISBNs) > 0 {
			raw[catalog.FieldISBN] = rec.ISBNs[0]
		}
		if rec.CoverURL != "" {
			p.CoverURL = rec.CoverURL // the recording's cover, else the work's
		}
	}
	raw[catalog.FieldPublished] = yearRE.FindString(published)
	for field, v := range raw {
		if v = catalog.CleanOverride(field, v); v != "" {
			p.Values[field] = v
		}
	}
	if p.Values[catalog.FieldASIN] == "" {
		p.ASINRegion = ""
	}
	return p
}

func joinNames(people []meta.MetaPersonRef) string {
	out := make([]string, 0, len(people))
	for _, p := range people {
		out = append(out, p.Name)
	}
	return strings.Join(out, ", ")
}

// Writes is what applying a match writes to a book: the fields to Set (as
// community overrides), the community overrides to Revert (a series the community
// wrote earlier and no longer lists for the book), whether to take the community
// Cover, and the community match to record (Anchor, nil for none: its work,
// recording and offered identifiers; how and the run are the apply's).
type Writes struct {
	Set    map[string]string
	Revert []string
	Cover  bool
	Anchor *catalog.MatchAnchor
}

// Empty reports whether w writes nothing.
func (w Writes) Empty() bool {
	return len(w.Set) == 0 && len(w.Revert) == 0 && !w.Cover && w.Anchor == nil
}

// after is field's value on a book in state st once w is applied: the value it
// sets, else what the files say for one it reverts, else the value it has.
func (w Writes) after(st *catalog.MatchState, field string) string {
	if v, ok := w.Set[field]; ok {
		return v
	}
	if slices.Contains(w.Revert, field) {
		return st.Fields[field].Scanned
	}
	return st.Fields[field].Value
}

// Plan is what applying proposal p to a book in state st writes under scope. It is
// the one statement of the scopes, so what the review shows and what an apply
// writes can't disagree. Fill fills empty fields, and replaces a title only to
// tidy it (tidyTitle). Never: a value the book already has, an admin's own edit,
// a series position for a series the book won't have, or a cover over any the
// book has. Every scope records p's work and recording as the book's community
// match when that is not the one it has. An on-add refresh records a first
// match this way. An admin refresh can heal an existing match (planRefresh).
func Plan(scope string, st *catalog.MatchState, p catalog.MatchProposal) Writes {
	w, _ := planBook(scope, st, p)
	return w
}

func planBook(scope string, st *catalog.MatchState, p catalog.MatchProposal) (Writes, seriesOffer) {
	w := Writes{Set: map[string]string{}}
	keepTitle := isAlternateTitle(st.Fields[catalog.FieldTitle].Value, p.AlternateTitles)
	for _, field := range catalog.OverrideFields {
		switch field {
		case catalog.FieldTitle:
			if !keepTitle {
				plan(scope, field, p.Values[field], st.Fields[field], w.Set)
			}
		case catalog.FieldSeries, catalog.FieldSeriesIndex, catalog.FieldMoreSeries:
			// planSeries: which of the work's series is offered as the main one
			// depends on the book's own.
		default:
			plan(scope, field, p.Values[field], st.Fields[field], w.Set)
		}
	}
	series := planSeries(scope, st, p, &w)
	// Fill also tidies a title the files clutter (tidyTitle): the community's
	// title is the book's, less the series and "Book 2 (Unabridged)".
	if scope == ScopeFill && !keepTitle {
		if t := tidyTitle(st, p); t != "" {
			w.Set[catalog.FieldTitle] = t
		}
	}
	w.Cover = scope != ScopeIDs && st.CoverMissing && p.CoverURL != ""
	if p.WorkID != "" && (p.WorkID != st.Anchor.WorkID || p.RecordingID != st.Anchor.RecordingID) {
		// The identifiers p offers go with the match, written or not, so a
		// refresh never fills one back that the admin reverted (planRefresh).
		w.Anchor = &catalog.MatchAnchor{WorkID: p.WorkID, RecordingID: p.RecordingID,
			OfferedASIN: p.Values[catalog.FieldASIN], OfferedISBN: p.Values[catalog.FieldISBN]}
	}
	return w, series
}

// Keep an explicitly catalogued alternate title, including common format labels.
// A mere prefix is not enough: it could be a different book or sequel.
func isAlternateTitle(title string, alternates []string) bool {
	if len(alternates) == 0 {
		return false
	}
	words := titleWords(title)
	for _, alt := range alternates {
		base := titleWords(alt)
		if len(base) == 0 || len(base) > len(words) || !slices.Equal(words[:len(base)], base) {
			continue
		}
		switch strings.Join(words[len(base):], " ") {
		case "", "full cast edition", "full cast edition dolby atmos", "unabridged":
			return true
		}
	}
	return false
}

// plan puts the community's value for field (theirs) in set when the scope takes
// it over the book's (mine): every scope fills a missing identifier, fill fills
// any missing field, overwrite replaces too. Never an admin's own edit, nor a
// value the book already has.
func plan(scope, field, theirs string, mine catalog.FieldValue, set map[string]string) {
	if theirs == "" || mine.Source == catalog.SourceEdited || catalog.CleanOverride(field, mine.Value) == theirs {
		return
	}
	empty := strings.TrimSpace(mine.Value) == ""
	identifier := field == catalog.FieldASIN || field == catalog.FieldISBN
	if scope == ScopeOverwrite || (empty && (scope == ScopeFill || identifier)) {
		set[field] = theirs
	}
}

type seriesOffer struct {
	work                 []catalog.SeriesRef
	name, position, more string
}

// planSeries plans the series, the position and the other series. The community
// lists the series a book of the work is in (its main one first, then p.Values'
// more_series: meta.SeriesFor's rules) and offers one as the book's main series:
// the book's own when the work is in it, else the work's first. Even overwrite
// keeps a book filed under another of the work's series. The book keeps one
// main series - its own, or the one being set - so its position is the
// community's position in THAT series (its first listing; none when the
// community doesn't list it), and the work's other series become its
// more_series. A main series the community doesn't list
// at all is most likely the work's main series spelled the book's own way
// ("Stormlight Archive" for "The Stormlight Archive"), so that one isn't added
// beside it as another.
//
// Overwrite REPLACES the book's series with the community's, it never adds to
// them: a series value the community itself wrote earlier (source community)
// that the community no longer offers - a series it deleted or merged, an
// edition or a translation the series rules now leave out - is reverted, back to
// what the files say. Only the series fields: a community title or narrator the
// candidate lacks says nothing (a recording not picked), while a series it lacks
// is the series rules' answer. An admin's own series stay under every scope.
func planSeries(scope string, st *catalog.MatchState, p catalog.MatchProposal, w *Writes) seriesOffer {
	set := w.Set
	var work []catalog.SeriesRef
	if name := p.Values[catalog.FieldSeries]; name != "" {
		work = append(work, catalog.SeriesAt(name, p.Values[catalog.FieldSeriesIndex]))
	}
	work = append(work, catalog.ParseMoreSeries(p.Values[catalog.FieldMoreSeries])...)
	own := st.Fields[catalog.FieldSeries].Value
	offer := seriesOffer{work: work}
	if len(work) > 0 {
		offered := max(slices.IndexFunc(work, func(s catalog.SeriesRef) bool { return match.SameSeries(s.Name, own) }), 0)
		offer.name = work[offered].Name
		plan(scope, catalog.FieldSeries, offer.name, st.Fields[catalog.FieldSeries], set)
	} else {
		revertStale(scope, st, w, catalog.FieldSeries)
	}
	offer.position, offer.more = planSeriesDetails(scope, st, work, w.after(st, catalog.FieldSeries), w)
	return offer
}

func revertStale(scope string, st *catalog.MatchState, w *Writes, field string) {
	if mine := st.Fields[field]; scope == ScopeOverwrite && mine.Source == catalog.SourceCommunity && mine.Value != "" {
		w.Revert = append(w.Revert, field)
	}
}

// planSeriesDetails resolves the position and other memberships beside the main
// series the book will actually keep. A book left with no main series (its own an
// admin's empty edit, or the match dialog declining the one offered: Preview)
// doesn't get the series offered as its main one (the work's first, planSeries)
// as another series either.
func planSeriesDetails(scope string, st *catalog.MatchState, work []catalog.SeriesRef, main string, w *Writes) (string, string) {
	mainPos, found := "", false
	unlisted := len(work) > 0 && main != "" && !slices.ContainsFunc(work, func(s catalog.SeriesRef) bool { return match.SameSeries(s.Name, main) })
	declined := ""
	if main == "" && len(work) > 0 {
		declined = work[0].Name
	}
	others := []catalog.SeriesRef{}
	for i, s := range work {
		if !match.SameSeries(s.Name, main) {
			if !(unlisted && i == 0) && !match.SameSeries(s.Name, declined) {
				others = append(others, s)
			}
		} else if !found {
			// A work listed twice in its main series keeps its first position.
			mainPos, found = catalog.FormatSeriesRange(s.Position, s.PositionEnd), true
		}
	}
	plan(scope, catalog.FieldSeriesIndex, mainPos, st.Fields[catalog.FieldSeriesIndex], w.Set)
	// A main series the community doesn't list keeps its position: the book's own
	// spelling of the work's main series, numbered as the community numbers it.
	// The files' position comes back only beside the series it numbers (or when
	// the files have none): never the tags' #3 of one series beside another.
	if files := st.Fields[catalog.FieldSeriesIndex].Scanned; mainPos == "" && !unlisted &&
		(files == "" || match.SameSeries(st.Fields[catalog.FieldSeries].Scanned, main)) {
		revertStale(scope, st, w, catalog.FieldSeriesIndex)
	}
	// In stored form (each name once, within the bounds), as the book's own value
	// is compared and as an apply would store it.
	more := catalog.CleanOverride(catalog.FieldMoreSeries, catalog.EncodeMoreSeries(others))
	plan(scope, catalog.FieldMoreSeries, more, st.Fields[catalog.FieldMoreSeries], w.Set)
	// Only a community that lists no other series takes them away: a list it
	// offers that can't be stored (too many, a name too long) is no answer.
	if len(others) == 0 {
		revertStale(scope, st, w, catalog.FieldMoreSeries)
	}
	return mainPos, more
}

// planFor is what applying item it (its proposal) to a book in state st writes for a
// run in mode: a repick's ASIN (whatever the scope; a book with a recorded match
// records it as the match's offered one), else Plan's, for a refresh
// only while the book still has the identifier or recorded match it was found by
// (stillFoundBy), or the record an apply a stop cut short already healed it to
// (healedTo; planRefresh), a fallback to the recorded match only while the
// identifiers whose lookups missed are as they were and none is an admin edit
// (splitFallback: one gained or changed since may name another record), and for
// a match (or an unknown_asin run's) only while the book is still as the run took it
// (matchedSince, asinKnownSince). An item a stop cut short
// (DetailCoverPending) doesn't record its match again: that went in with its
// fields, so a book without one now was unlinked since, and an unlink takes back
// the fields and cover too (BookEdit.Match), so such an item writes nothing.
func planFor(mode, scope string, st *catalog.MatchState, it *catalog.MatchRunItem) Writes {
	p := it.Proposal
	switch mode {
	case catalog.MatchModeRepick:
		w := Writes{Set: PlanRepick(st, p)}
		if asin, ok := w.Set[catalog.FieldASIN]; ok && st.Anchor.WorkID != "" {
			// The book's match records the new ASIN as offered, so a revert of it
			// stays reverted: a refresh never fills it back (planRefresh).
			a := st.Anchor
			a.OfferedASIN = asin
			w.Anchor = &a
		}
		return w
	case catalog.MatchModeRefresh:
		if p.Arrival != nil {
			if it.Detail == DetailCoverPending {
				// The first apply recorded this match before its cover stopped.
				sameIDs := st.ArrivalIdentifiers == *p.Arrival
				sameMatch := st.Anchor.WorkID == p.WorkID && st.Anchor.RecordingID == p.RecordingID
				return Writes{Cover: sameIDs && sameMatch && st.CoverMissing && p.CoverURL != ""}
			}
			if st.Anchor.WorkID != "" || st.ArrivalIdentifiers != *p.Arrival {
				return Writes{}
			}
			return Plan(scope, st, p)
		}
		foundBy, missed := splitFallback(p.FoundBy)
		if missed != "" && (hasEditedIdentifier(st) || missed != fallbackIdentifiers(st.Fields[catalog.FieldASIN].Value, st.Fields[catalog.FieldISBN].Value)) {
			return Writes{}
		}
		if !stillFoundBy(st, foundBy) && !healedTo(st, p) {
			return Writes{}
		}
		return planRefresh(scope, st, p)
	case catalog.MatchModeMatch, catalog.MatchModeUnknownASIN:
		if matchedSince(mode, st, it) || asinKnownSince(mode, st, it) {
			return Writes{}
		}
		if it.Detail == DetailCoverPending {
			if p.WorkID != "" && st.Anchor.WorkID == "" {
				// Unlinked since: the unlink took back the fields this apply
				// wrote, and its cover, with the match; none of it goes back.
				return Writes{}
			}
			w := Plan(scope, st, p)
			w.Anchor = nil
			return w
		}
	}
	return Plan(scope, st, p)
}

// planRefresh is Plan for a refresh's proposal p (refreshBook): the details, an
// identifier only for a book with neither (the proposal of a book found by its
// recorded match with neither keeps the recording's ASIN/ISBN: one it gained
// since; a book that has an ASIN or ISBN now, one it gained after the lookup,
// keeps its own), and the recorded match only healed, never added: a book
// matched by its own ASIN or ISBN with no recorded work keeps none (the refresh
// names no match, it reads one), while one whose work was merged or retired
// since takes the record the lookup followed it to.
//
// An identifier the recorded match offered (MatchAnchor.OfferedASIN/ISBN) is
// never filled: the book has neither, so the admin unticked it when the match
// was made, or reverted it since (server#330). One the recording gained since
// (another value) fills, and the match then records it as offered, so a revert
// of that one stays too. A match recorded before 0070 offered none, so it fills
// as before. A heal, or a match recording a new identifier, records for each
// identifier the proposal's when it names one, else keeps the match's.
func planRefresh(scope string, st *catalog.MatchState, p catalog.MatchProposal) Writes {
	w := Plan(scope, st, p)
	if st.Fields[catalog.FieldASIN].Value != "" || st.Fields[catalog.FieldISBN].Value != "" {
		delete(w.Set, catalog.FieldASIN)
		delete(w.Set, catalog.FieldISBN)
	}
	if st.Anchor.WorkID == "" {
		w.Anchor = nil
		return w
	}
	for field, was := range map[string]string{catalog.FieldASIN: st.Anchor.OfferedASIN, catalog.FieldISBN: st.Anchor.OfferedISBN} {
		if was != "" && w.Set[field] == was {
			delete(w.Set, field)
		}
	}
	_, asin := w.Set[catalog.FieldASIN]
	_, isbn := w.Set[catalog.FieldISBN]
	if w.Anchor == nil && (asin || isbn) {
		// A new identifier for the book: the match records it as offered.
		w.Anchor = &catalog.MatchAnchor{WorkID: st.Anchor.WorkID, RecordingID: st.Anchor.RecordingID}
	}
	if w.Anchor != nil {
		// Each identifier the proposal names, else the one the match offered, so
		// a proposal naming only one never forgets the other's rejection.
		w.Anchor.OfferedASIN = cmp.Or(p.Values[catalog.FieldASIN], st.Anchor.OfferedASIN)
		w.Anchor.OfferedISBN = cmp.Or(p.Values[catalog.FieldISBN], st.Anchor.OfferedISBN)
	}
	return w
}

// newMatches reports whether a run in mode matches books that have no
// community match yet, to record one: a match run's (unmatched books) and an
// unknown_asin run's (books matched by an ASIN the community doesn't know).
func newMatches(mode string) bool {
	return mode == catalog.MatchModeMatch || mode == catalog.MatchModeUnknownASIN
}

// matchedSince reports whether a book a run in mode (newMatches) took is matched
// now. A match run took only unmatched books (UnmatchedBooks): one with an ASIN
// or ISBN, or a recorded community match (catalog.MatchAnchor), now has been
// matched since: by hand (from the review or the book page), by another admin or
// the Bridge's Audible backfill, or by a rescan reading one from an
// Audiobookshelf metadata.json. An unknown_asin run took books with an ASIN of
// their own the community didn't know (UnknownASINBooks, found by it: the item's
// FoundBy), with an ISBN or none (/meta never asks by an ISBN beside an ASIN):
// one with a recorded match or another ASIN now has been. The
// run's match never writes over it, whatever the scope. An item whose own apply a
// stop cut short after its fields went in (DetailCoverPending) holds the run's
// identifier and match: it is matched since only by a recorded match that isn't
// the run's (matched again by hand, to another record).
func matchedSince(mode string, st *catalog.MatchState, it *catalog.MatchRunItem) bool {
	if it.Detail == DetailCoverPending {
		p := it.Proposal
		return st.Anchor.WorkID != "" && (st.Anchor.WorkID != p.WorkID || st.Anchor.RecordingID != p.RecordingID)
	}
	if mode == catalog.MatchModeUnknownASIN {
		return st.Anchor.WorkID != "" || !stillFoundBy(st, it.Proposal.FoundBy)
	}
	return st.Fields[catalog.FieldASIN].Value != "" || st.Fields[catalog.FieldISBN].Value != "" || st.Anchor.WorkID != ""
}

// asinKnownSince reports whether the ASIN an unknown_asin run took a book with
// is one the community knows now: the unknown-ASIN report no longer holds it as
// unknown (catalog.MatchState.ASINUnknown; a lookup found it since, the
// report's own recheck or anyone's /meta). The ASIN then names the book's
// record by itself, so the run's match, found by the title while nothing knew
// the ASIN, never goes in beside it (a recorded work outranks the ASIN in
// /meta) and never replaces it, whatever the scope. Not for an item its own
// apply was cut short on (DetailCoverPending): its match is recorded, so the
// book has left the report's list by that.
func asinKnownSince(mode string, st *catalog.MatchState, it *catalog.MatchRunItem) bool {
	return mode == catalog.MatchModeUnknownASIN && it.Detail != DetailCoverPending && !st.ASINUnknown
}

// stillFoundBy reports whether the book still has the identifier a refresh or
// a repick found its record by (Proposal.FoundBy), or for a "work:" FoundBy
// (workFoundBy) still has that recorded community match, its work and recording:
// a book matched again since (by hand, to another record or another recording of
// the work) is not overwritten with the old one's details. A fallback's FoundBy
// comes without its missed identifiers (splitFallback; planFor checks them).
func stillFoundBy(st *catalog.MatchState, foundBy string) bool {
	kind, id, ok := strings.Cut(foundBy, ":")
	if !ok {
		return false
	}
	if kind == "work" {
		return st.Anchor.WorkID != "" && foundBy == workFoundBy(st.Anchor.WorkID, st.Anchor.RecordingID)
	}
	field := map[string]string{"asin": catalog.FieldASIN, "isbn": catalog.FieldISBN}[kind]
	return field != "" && catalog.CleanOverride(field, st.Fields[field].Value) == id
}

// workFoundBy is the FoundBy of a refresh that looked a book up by its recorded
// community match: "work:<work id>", then "/<recording id>" when the match names
// one (community ids are slugs, which hold no "/"); a fallback after identifier
// misses appends ";" and the identifiers (fallbackIdentifiers).
func workFoundBy(workID, recordingID string) string {
	if recordingID == "" {
		return "work:" + workID
	}
	return "work:" + workID + "/" + recordingID
}

// identifierFoundBy is the FoundBy of a lookup by one identifier (FieldASIN or
// FieldISBN): "asin:<cleaned ASIN>", the form stillFoundBy reads back.
func identifierFoundBy(field, value string) string {
	return field + ":" + catalog.CleanOverride(field, value)
}

// fallbackIdentifiers records both identifiers, including an absent one, whose
// misses allowed a refresh to fall back to its recorded work. The suffix on
// FoundBy survives review, apply and a restart without a separate state model.
func fallbackIdentifiers(asin, isbn string) string {
	return identifierFoundBy(catalog.FieldASIN, asin) + ";" + identifierFoundBy(catalog.FieldISBN, isbn)
}

// hasEditedIdentifier reports whether a book's ASIN or ISBN is an admin edit.
// An empty override clears an identifier rather than supplying one.
func hasEditedIdentifier(st *catalog.MatchState) bool {
	for _, field := range []string{catalog.FieldASIN, catalog.FieldISBN} {
		if f := st.Fields[field]; f.Value != "" && f.Source == catalog.SourceEdited {
			return true
		}
	}
	return false
}

// splitFallback splits a refresh's FoundBy into its lookup and, for a fallback
// to the recorded match, the identifiers whose lookups missed (fallbackIdentifiers;
// "" for none). They come last and hold only letters and digits, so the last
// ";asin:" starts them, whatever the ids of a match recorded by hand hold.
func splitFallback(foundBy string) (lookup, missed string) {
	if strings.HasPrefix(foundBy, "work:") {
		if i := strings.LastIndex(foundBy, ";asin:"); i >= 0 {
			return foundBy[:i], foundBy[i+1:]
		}
	}
	return foundBy, ""
}

// healedTo reports whether a refresh found by the book's recorded match already
// moved that match to p's record (a merged work's heal went in, and a stop cut
// the rest of the apply, its cover, short), so the item applies again.
func healedTo(st *catalog.MatchState, p catalog.MatchProposal) bool {
	return strings.HasPrefix(p.FoundBy, "work:") && p.WorkID != "" &&
		st.Anchor.WorkID == p.WorkID && st.Anchor.RecordingID == p.RecordingID
}

// PlanRepick is what applying a repick item writes: its ASIN, while the book's
// ASIN is still the community override the run found (an admin who since edited
// it, or reverted it to the tags, keeps theirs), and still the ASIN the run
// looked up (p.FoundBy): a book matched again since by hand, to another record,
// is a community override too, and keeps that match. An item recorded before
// FoundBy was (none) is judged by the source alone.
func PlanRepick(st *catalog.MatchState, p catalog.MatchProposal) map[string]string {
	cur := st.Fields[catalog.FieldASIN]
	asin := p.Values[catalog.FieldASIN]
	if asin == "" || !cur.Locked || cur.Source != catalog.SourceCommunity || cur.Value == asin {
		return map[string]string{}
	}
	if p.FoundBy != "" && !stillFoundBy(st, p.FoundBy) {
		return map[string]string{}
	}
	return map[string]string{catalog.FieldASIN: asin}
}

// lengthFits reports whether a proposal's recording may be the book's edition by
// length: within meta.PlausibleRuntimeOff of the book's seconds, within
// meta.NarratedRuntimeOff when the book's narrator reads it (narrated,
// narratorReads), or either length unknown. Nothing is applied unasked otherwise
// (Classify, a refresh).
func lengthFits(p catalog.MatchProposal, seconds float64, narrated bool) bool {
	off, known := meta.RuntimeOff(p.RuntimeMin, seconds)
	return !known || off <= lengthTolerance(narrated)
}

func lengthTolerance(narrated bool) float64 {
	if narrated {
		return meta.NarratedRuntimeOff
	}
	return meta.PlausibleRuntimeOff
}

// narratorReads reports whether the book's narrators read p's recording, one of
// c's: metaserve found one of them in full on a recording of the work (reasons
// narrator "full"), and the proposed recording's credit names them
// (readsRecording), so it is that recording the narrator vouches for, not
// another of the work's.
func narratorReads(c *meta.MatchCandidate, p catalog.MatchProposal, narrators []string) bool {
	return c.Reasons != nil && c.Reasons.Narrator == "full" && readsRecording(c, p, narrators)
}

// readsRecording reports whether p's recording, one of c's, credits one of the
// book's narrators who is a reader (meta.PersonNarrator: a "Full Cast" or
// "Various" credit agrees with any recording carrying it, so it vouches for none),
// and is not a dramatization of a plain book (meta.DramatizesPlainBook: the reader
// among its cast vouches for another production).
func readsRecording(c *meta.MatchCandidate, p catalog.MatchProposal, narrators []string) bool {
	if p.RecordingID == "" {
		return false
	}
	i := slices.IndexFunc(c.Recordings, func(r meta.MatchRecording) bool { return r.ID == p.RecordingID })
	if i < 0 || meta.DramatizesPlainBook(c, &c.Recordings[i], narrators) {
		return false
	}
	return meta.ReadBy(&c.Recordings[i], narrators)
}

// anchorFits reports whether an identifier-less proposal p of candidate c is firm
// enough to apply unasked (Classify, LibraForge E6): metaserve found the author in
// full and the series at the book's position, and p's recording is within
// AnchorRuntimeOff of the book's seconds, both lengths known. No narrator widens it.
// An identifier hit (scored 100 whatever its title) must agree with the book too
// (identifierAgrees), as on the first rule.
func anchorFits(c *meta.MatchCandidate, p catalog.MatchProposal, seconds float64) bool {
	if c.Reasons == nil || c.Reasons.Author != "full" || c.Reasons.Series != "position" || !identifierAgrees(c) {
		return false
	}
	off, known := meta.RuntimeOff(p.RuntimeMin, seconds)
	return known && off <= AnchorRuntimeOff
}

// identifierAgrees reports whether the book's own title and series agree with c,
// when an identifier hit, enough to apply it unasked (IdentifierTitleAgree,
// IdentifierTitleSame); a candidate that is no identifier hit always does. No
// title judged and no series conflict agrees: the identifier is all the query had
// to go on.
func identifierAgrees(c *meta.MatchCandidate) bool {
	if !c.IdentifierHit() {
		return true
	}
	r := c.Reasons
	if r.Series == "conflict" && (r.Title == nil || *r.Title < IdentifierTitleSame) {
		return false
	}
	return r.Title == nil || *r.Title >= IdentifierTitleAgree
}

// Classify sorts a book's candidates (best first) into an outcome: confident
// (OutcomeAuto), worth a look (OutcomeReview) or none (no candidate, or none
// scoring ReviewFloor on metaserve's scale, which only a candidate with Reasons
// is), with the best score and the next one's. p is the
// proposal of the best, seconds the book's length (0 = unknown) and narrated
// whether the book's narrator reads p's recording (narratorReads). A proposal
// with an ASIN or ISBN is confident by the const block's first rule (an
// identifier hit only while the book agrees with it: identifierAgrees); one with
// neither by its second (anchorFits), on a plain lead.
func Classify(cands []meta.MatchCandidate, p catalog.MatchProposal, seconds float64, narrated bool) (outcome string, score, runnerUp int) {
	if len(cands) == 0 {
		return catalog.OutcomeNone, 0, 0
	}
	score = cands[0].Score
	if len(cands) > 1 {
		runnerUp = cands[1].Score
	}
	identified := p.Values[catalog.FieldASIN] != "" || p.Values[catalog.FieldISBN] != ""
	lead := score-runnerUp >= AutoLead
	if cands[0].IdentifierHit() {
		lead = (len(cands) == 1 || !cands[1].IdentifierHit()) && identifierAgrees(&cands[0])
	}
	switch {
	case score >= AutoScore && lead && identified && lengthFits(p, seconds, narrated):
		return catalog.OutcomeAuto, score, runnerUp
	case !identified && score >= AutoScore && score-runnerUp >= AutoLead && anchorFits(&cands[0], p, seconds):
		return catalog.OutcomeAuto, score, runnerUp
	case score < ReviewFloor && cands[0].Reasons != nil:
		return catalog.OutcomeNone, score, runnerUp
	}
	return catalog.OutcomeReview, score, runnerUp
}
