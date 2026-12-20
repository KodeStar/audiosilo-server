package api

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/meta"
	"github.com/kodestar/audiosilo-server/internal/metadata"
	"github.com/kodestar/audiosilo-server/internal/upcoming"
	"github.com/kodestar/audiosilo-server/pkg/match"
)

// handleMeta resolves a book's community work (its recorded match when that
// names another work than its asin/isbn, else the identifiers' work: see
// bookEnrichment) against the community metadata API and returns a composed
// enrichment envelope. Transport-only: scope + path resolution
// reuse authorizedPath/bookForPath (exactly like item), the composition and cache
// live in internal/meta.
//
// Responses:
//   - metadata disabled: 404 (clients gate on the `metadata` capability, so they
//     never request this).
//   - neither the book's asin/isbn nor its recorded match (if any) matches: 200 {"matched": false}.
//   - upstream unreachable/error: 502, unless the book has generated content
//     (below), which is this server's own: then it answers as unmatched with it.
//     A book with a recorded match answers the match's stored envelope instead
//     when it has one (bookEnrichment).
//   - match: 200 {"matched": true, ...} (see internal/meta.Enrichment).
//
// Every rail entry the caller owns carries `local`, the book to open for it,
// and `local_others`, their other recordings of its work (localRails), resolved
// for this caller on a copy of the rails.
//
// The characters, recaps and description the Bridge generated for the book (its
// .audiosilo/ attachments, catalog.BookAttachments) fill what the community work
// lacks (work.generated names them; the description rides in
// work.generated_description, never community_description), and a book with no
// match but generated content answers {"matched": false, "work": {...}}:
// meta.Answer, per request, after the cache and `local`, never cached.
//
// A work's community positions are numbered on its own scale (position_scale); on a
// book split finer than that, they are answered translated onto this book's chapters
// (meta.OnRecording), per request and never cached, so every client's gate
// and spoilers=hide below compare like with like. The cache is keyed by identifier
// (or by the recorded match), and two books sharing an ASIN can differ in their
// chapters.
//
// Optional query params (the `meta_bundle` capability), each applied to a
// per-request copy of the matched envelope; unknown values are ignored, so a
// newer client degrades to the full envelope rather than a 400:
//   - include=previous: adds `previous`, the works before this one in its
//     series, nearest first (meta.Service.Previous; a failed one is left out).
//   - spoilers=hide: gates the current work by the CALLER's saved progress on
//     this book (meta.HideSpoilers; no progress = not started), and drops each
//     previous work's ending. Generated content is gated the same way.
func (a *API) handleMeta(w http.ResponseWriter, r *http.Request) {
	if !a.metadataOn() {
		writeError(w, http.StatusNotFound, "metadata lookup not enabled")
		return
	}
	lib, path, book, env, lookupErr, ok := a.bookEnvelope(w, r)
	if !ok {
		return
	}
	gen := a.generatedFor(r.Context(), book, env)
	if env == nil && gen == nil {
		// Nothing to answer with but the lookup's outcome: no progress to read.
		if lookupErr != nil {
			writeLookupFailed(w)
			return
		}
		writeJSON(w, http.StatusOK, meta.Unmatched{})
		return
	}

	// The caller's place in the book is read first: a failure here fails the
	// request (hiding was asked for, so the full envelope is not a fallback)
	// before any previous work is fetched upstream.
	q := r.URL.Query()
	var hide *meta.Place
	if q.Get("spoilers") == "hide" {
		chapter, finished, err := a.listeningChapter(r.Context(), lib.ID, book)
		if err != nil {
			a.writeCatalogError(w, err, "load progress for meta failed", "could not load progress", "library", lib.ID, "path", path)
			return
		}
		hide = &meta.Place{Chapter: chapter, Finished: finished}
	}

	// env is shared with the meta cache and every other caller: it is never
	// modified. Every per-request change below goes onto out, a shallow copy, and
	// a change to anything nested in it (the work, the rails) replaces that part
	// with its own copy first, never writes through to env.
	var out *meta.Enrichment
	if env != nil {
		cp := *env
		out = &cp
		out.Work = meta.OnRecording(env.Work, book.Chapters, book.Duration)
		// `local` is an extra like `previous`: when the caller's books can't be
		// placed, the envelope goes out without it (the shared rails, unannotated)
		// rather than failing a lookup that succeeded - and that a client which never
		// reads `local` asked for.
		if rails, _, err := a.localRails(r.Context(), book, env); err != nil {
			if r.Context().Err() == nil {
				a.log.Warn("place owned books for meta failed", "err", err, "library", lib.ID, "path", path)
			}
		} else {
			out.Series = rails
		}
		if queryHas(q["include"], "previous") {
			out.Previous = a.meta.Previous(r.Context(), env)
		}
	}
	writeJSON(w, http.StatusOK, meta.Answer(out, book.Title, gen, hide))
}

// generatedFor is the book's generated content for /meta: the parts env's
// community work leaves for it to fill (meta.Enrichment.Fillable) that the
// book's row names (Book.GeneratedParts), nil for none. It is an extra like
// `local`: a failure to read it is logged and the answer goes out without it.
// A book whose row names none of those parts isn't looked up.
func (a *API) generatedFor(ctx context.Context, book *catalog.Book, env *meta.Enrichment) *meta.Generated {
	fill, have := env.Fillable(), book.GeneratedParts
	want := metadata.AttachmentParts{
		Characters:  fill.Characters && have.Characters,
		Recaps:      fill.Recaps && have.Recaps,
		Description: fill.Description && have.Description,
	}
	if !want.Any() {
		return nil
	}
	// Only the parts the community work lacks and the book has: a work with
	// characters and recaps of its own reads just the description.
	att, err := a.cat.BookAttachments(ctx, book.ID, want)
	if err != nil {
		if ctx.Err() == nil {
			a.log.Warn("load generated content for meta failed", "err", err, "library", book.LibraryID, "path", book.RelPath)
		}
		return nil
	}
	if att == nil || !att.Generated() {
		return nil
	}
	g := &meta.Generated{Characters: att.Characters, Recaps: att.Recaps, Description: att.Description}
	if att.Provenance != nil {
		g.GeneratedAt, g.DescriptionAt = att.Provenance.GeneratedAt, att.Provenance.DescriptionAt
	}
	return g
}

// bookEnvelope is the shared start of the routes over a book's /meta envelope
// (handleMeta, handleMetaCover): the ?path= in the caller's scope, the book at it,
// and its envelope from the shared cache (bookEnrichment). env is nil when
// nothing matches, and lookupErr set (logged) when a lookup failed: the caller
// answers that (a 502, unless it has something of its own to serve). ok is false
// when it wrote the error (403/404 for the path, 500 when the match can't be
// read).
func (a *API) bookEnvelope(w http.ResponseWriter, r *http.Request) (lib *catalog.Library, path string, book *catalog.Book,
	env *meta.Enrichment, lookupErr error, ok bool) {
	lib, path, scope, status, msg := a.authorizedScope(r)
	if status != 0 {
		writeError(w, status, msg)
		return nil, "", nil, nil, nil, false
	}
	if book, ok = a.bookAt(w, r, lib, scope, path, "no book at that path", "could not load book"); !ok {
		return nil, "", nil, nil, nil, false
	}
	env, err, matchErr := a.bookEnrichment(r.Context(), book)
	switch {
	case matchErr != nil:
		a.writeCatalogError(w, matchErr, "load community match for meta failed", "could not load book", "library", lib.ID, "path", path)
		return nil, "", nil, nil, nil, false
	case errors.Is(err, meta.ErrNotFound):
		return lib, path, book, nil, nil, true
	case err != nil:
		if r.Context().Err() == nil {
			a.log.Warn("meta lookup failed", "err", err, "library", lib.ID, "path", path)
		}
		return lib, path, book, nil, err, true
	}
	return lib, path, book, env, nil, true
}

// metaComposeShare is what bookEnrichment's composes may spend together
// (meta.WithSharedBudget): the identifiers' one keeps its own budget, the
// recorded match's has what is left, so the two never take the whole of the
// API's request budget (requestTimeout) between them (server#447).
const metaComposeShare = 20 * time.Second

// bookEnrichment is the community envelope of book, the one work rule of /meta
// and /next (server#412), which /item's other_recordings shares (Book.WorkID,
// catalog.workIDExpr): the book's recorded match (book_matches, the console's or
// a match run's: meta.Service.EnrichMatch) when it names another work than the
// book's ASIN or ISBN resolves to, or when those resolve to nothing (a LibriVox
// download rarely carries either) or fail (an outage: the match's stored answer
// still serves, server#375); else the identifiers' answer (meta.Service.Enrich,
// which names the recording they are). A recorded work upstream can't answer
// leaves the identifiers' answer standing. A match of the identifiers' own
// work still names the recording (the admin's choice among the work's,
// server#375): the match's envelope when it names another recording than the
// identifiers do and the work lists it, else the identifiers' (a match naming
// no recording, or a stale one, leaves the recording the book's own
// identifiers name). err is the lookup's outcome (meta.ErrNotFound when
// nothing matches); matchErr a failure to read the recorded match. The match
// is read for any book with a known work (Book.WorkID, the recorded work
// first). When the cache already knows the identifiers' work to be another,
// the match is composed first and the identifiers only when it fails, so their
// answer is not composed only to be set aside (server#447). A book's community
// chapters go by the same rule (chaptercheck's chapters), so they and this
// answer describe one recording: a change here is a change there.
func (a *API) bookEnrichment(ctx context.Context, book *catalog.Book) (env *meta.Enrichment, err, matchErr error) {
	ctx = meta.WithSharedBudget(ctx, metaComposeShare)
	// matchFirst: the cache already knows the identifiers' work to be another.
	matchFirst := false
	if book.WorkID != "" {
		id, ok := a.meta.CachedWorkID(ctx, book.ASIN, book.ISBN)
		matchFirst = ok && id != book.WorkID
	}
	if !matchFirst {
		env, err = a.meta.Enrich(ctx, book.ASIN, book.ISBN)
		if book.WorkID == "" {
			return env, err, nil
		}
	}
	m, matchErr := a.cat.BookMatchAt(ctx, book.LibraryID, book.RelPath)
	if matchErr != nil {
		return env, err, matchErr
	}
	if err == nil && env.OfWork(book.WorkID) {
		// The identifiers name the book's work: their answer, unless the
		// match names another of that work's recordings.
		if m != nil && m.RecordingID != "" && env.OfWork(m.WorkID) && (env.Recording == nil || env.Recording.ID != m.RecordingID) {
			// Only as that recording: a stale match answers with none
			// (pickRecording's matched), and the identifiers' stands.
			if menv, merr := a.meta.EnrichMatch(ctx, m.WorkID, m.RecordingID); merr == nil &&
				menv.Recording != nil && menv.Recording.ID == m.RecordingID {
				return menv, nil, nil
			}
		}
		return env, nil, nil
	}
	var merr error
	if m != nil {
		var menv *meta.Enrichment
		if menv, merr = a.meta.EnrichMatch(ctx, m.WorkID, m.RecordingID); merr == nil {
			return menv, nil, nil
		}
	}
	if matchFirst {
		env, err = a.meta.Enrich(ctx, book.ASIN, book.ISBN)
	}
	if merr != nil && errors.Is(err, meta.ErrNotFound) {
		// The recorded match failed and the identifiers match nothing: its
		// failure.
		return nil, merr, nil
	}
	// No recorded match (the work id is the upcoming job's, from these same
	// identifiers), or one that failed: the identifiers' answer, or their
	// failure (an outage on both is theirs).
	return env, err, nil
}

// writeLookupFailed answers a community lookup that failed (bookEnvelope's
// lookupErr).
func writeLookupFailed(w http.ResponseWriter) {
	writeError(w, http.StatusBadGateway, "metadata service unavailable")
}

// localRails is env's rails placed for the caller (meta.PlaceLocal), and the
// books it placed them from: the caller's books in every library they reach in
// a series named like a rail, their main one or another (catalog.SeriesBooks
// over their UserScopes), or in requested's own series where that is a rail's
// give or take an article or "Series" (meta.SeriesAliases), and every book whose
// work key is a rail's work (catalog.WorkBooks: a recording filed in no series,
// or under another name, as /item finds it, server#412), both in library order.
// The current work's other recordings, when requested's own work key is that
// work, are /item's other_recordings (catalog.OtherRecordings), so both name one
// copy of each recording, the same one (server#413). A book whose work the catalog
// doesn't know takes the cache's (meta.Service.WithWorkIDs); one matched in
// the console holds its own position on a rail that doesn't list its work, as
// in upcoming (catalog.MatchWorkIDs, meta.LocalBook.Matched). A book in another
// library than requested's is placed by its position or title only when the two
// share an author, or at a work by the book's own author (upcoming.SharedAuthor,
// as Upcoming borrows between libraries): two series may have only the name in
// common, and one ("Star Wars") may have many authors. A book with no author
// shares none. One with no number of its own sits at its title's "Book <n>"
// (meta.BookPosition), or at the entry of that whole title (meta.WholeTitleWork),
// the only one for a book whose number an admin cleared (Book.SeriesUnnumbered).
// Of a work's several recordings the pick (Local) is by meta's rule, which reads
// requested's narrator and, only where the pick has a choice (meta.Contested),
// the caller's progress (catalog.InProgress); the rest ride as LocalOthers.
// requested is the book env is for. env is shared and never modified.
func (a *API) localRails(ctx context.Context, requested *catalog.Book, env *meta.Enrichment) ([]meta.MetaSeries, []catalog.Book, error) {
	if len(env.Series) == 0 {
		return env.Series, nil, nil
	}
	scopes, err := a.cat.CallerScopes(ctx, callerOf(ctx))
	if err != nil {
		return nil, nil, err
	}
	aliases := meta.SeriesAliases(env.Series, requested.SeriesNames())
	names := slices.AppendSeq(meta.SeriesNames(env.Series), maps.Keys(aliases)) // a key folds to itself
	books, err := a.cat.SeriesBooks(ctx, scopes, names)
	if err != nil {
		return nil, nil, err
	}
	me := meta.MetaLocal{LibraryID: requested.LibraryID, Path: requested.RelPath}
	current := ""
	if env.Work != nil {
		current = env.Work.ID
	}
	works := meta.RailWorks(env.Series)
	var others []catalog.Book
	if current != "" && requested.WorkID == current {
		if others, err = a.cat.OtherRecordings(ctx, scopes, requested); err != nil {
			return nil, nil, err
		}
		books = slices.DeleteFunc(books, func(b catalog.Book) bool {
			return b.WorkID == current && !(b.LibraryID == me.LibraryID && b.RelPath == me.Path)
		})
		works = slices.DeleteFunc(works, func(w string) bool { return w == current })
	}
	more, err := a.cat.WorkBooks(ctx, scopes, works)
	if err != nil {
		return nil, nil, err
	}
	have := make(map[catalog.Ref]bool, len(books))
	for _, b := range books {
		have[catalog.Ref{LibraryID: b.LibraryID, Path: b.RelPath}] = true
	}
	series := len(books)
	for _, b := range more {
		if !have[catalog.Ref{LibraryID: b.LibraryID, Path: b.RelPath}] {
			books = append(books, b)
		}
	}
	if len(books) > series {
		// The work books among the series' in library order, the pick's last
		// tiebreak.
		if err := a.cat.InPlacementOrder(ctx, books); err != nil {
			return nil, nil, err
		}
	}
	books = append(books, others...)
	positions, err := a.cat.RailPositions(ctx, books)
	if err != nil {
		return nil, nil, err
	}
	// A book numbered in no series is where its title's "Book <n>" says
	// (meta.BookPosition), as upcoming holds it: for a number an admin cleared
	// (position 0), only the entry of that whole title.
	titled := map[int64]bool{}
	for i := range books {
		b := &books[i]
		all := b.AllSeries()
		if len(positions[b.ID]) > 0 || len(all) == 0 {
			continue
		}
		if n := meta.BookPosition(all[0].Position, b.Title, all[0].Name, len(all) > 1, false); n > 0 {
			if b.SeriesUnnumbered {
				n = 0
			}
			positions[b.ID] = []catalog.SeriesPosition{{Key: cmp.Or(b.SeriesKey, match.SeriesKey(all[0].Name)), Start: n}}
			titled[b.ID] = true
		}
	}
	// A book matched in the console holds its own position on a rail that
	// doesn't list its work (meta.LocalBook.Matched), so which books are
	// matched is read for those with a work and a position.
	var numbered []catalog.Ref
	for i := range books {
		if books[i].WorkID != "" && len(positions[books[i].ID]) > 0 {
			numbered = append(numbered, catalog.Ref{LibraryID: books[i].LibraryID, Path: books[i].RelPath})
		}
	}
	matches, err := a.cat.MatchWorkIDs(ctx, numbered)
	if err != nil {
		return nil, nil, err
	}
	// A book in several series is a candidate in each, at its position there
	// (railKeys), and one in none a candidate by its work alone. requested is one
	// too, outside every series when none named it, so the pick knows its
	// narrator; its own work id is never read (it is placed on env's work's entry).
	cands := make([]meta.LocalBook, 0, len(books)+1)
	cand := func(b *catalog.Book) meta.LocalBook {
		ref := catalog.Ref{LibraryID: b.LibraryID, Path: b.RelPath}
		return meta.LocalBook{MetaLocal: meta.MetaLocal(ref),
			Title: b.Title, ASIN: b.ASIN, ISBN: b.ISBN, WorkID: b.WorkID, Narrator: b.Narrator,
			Matched:  b.WorkID != "" && matches[ref] == b.WorkID,
			Abridged: b.Abridged != nil && *b.Abridged}
	}
	cands = append(cands, cand(requested))
	shares := map[string]bool{} // by author credit: an author in common with requested
	sharesAuthor := func(credit string) bool {
		ok, seen := shares[credit]
		if !seen {
			ok = upcoming.SharedAuthor(credit, requested.Author)
			shares[credit] = ok
		}
		return ok
	}
	for i := range books {
		all := positions[books[i].ID]
		if len(all) == 0 {
			cands = append(cands, cand(&books[i]))
		}
		// Another library's series may be another one of that name: without an
		// author in common, its books are only their own author's works there.
		var by func(meta.MetaSeriesWork) bool
		if len(all) > 0 && books[i].LibraryID != requested.LibraryID && !sharesAuthor(books[i].Author) {
			by = func(w meta.MetaSeriesWork) bool {
				return slices.ContainsFunc(w.Authors, func(p meta.MetaPersonRef) bool {
					return upcoming.SharedAuthor(books[i].Author, p.Name)
				})
			}
		}
		for _, s := range all {
			for _, key := range railKeys(aliases, s.Key, all) {
				c := cand(&books[i])
				c.SeriesKey, c.SeriesIndex, c.SeriesIndexEnd, c.Titled, c.By = key, s.Start, s.End, titled[books[i].ID], by
				cands = append(cands, c)
			}
		}
	}
	cands = a.meta.WithWorkIDs(ctx, me, cands)
	if contested := meta.Contested(current, me, cands); len(contested) > 0 {
		refs := make([]catalog.Ref, len(contested))
		for i, l := range contested {
			refs[i] = catalog.Ref(l)
		}
		// The started books only break ties between recordings: failing to read
		// them, the pick goes on without them rather than losing every placement.
		started, err := a.cat.InProgress(ctx, userFrom(ctx).ID, refs)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, err
			}
			a.log.Warn("read started books for the pick failed", "err", err, "library", requested.LibraryID, "path", requested.RelPath)
		}
		for i := range cands {
			cands[i].Started = started[catalog.Ref(cands[i].MetaLocal)]
		}
	}
	return meta.PlaceLocal(env.Series, current, me, cands), books, nil
}

// railKeys is the series keys a book's number in the series key places it under
// (meta.LocalBook.SeriesKey): key itself, or the rails that series is by a looser
// name (aliases: meta.SeriesAliases), bar one the book is numbered in by its own
// name too. numbered is every place the book has.
func railKeys(aliases map[string][]string, key string, numbered []catalog.SeriesPosition) []string {
	rails, ok := aliases[key]
	if !ok {
		return []string{key}
	}
	return slices.DeleteFunc(slices.Clone(rails), func(rail string) bool {
		return slices.ContainsFunc(numbered, func(p catalog.SeriesPosition) bool { return p.Key == rail })
	})
}

// listeningChapter is where the caller is in book, for spoilers=hide: the
// chapter number holding their saved position (meta.ListeningChapter over the book's
// chapter offsets) and whether they finished it. Read from the CALLER's own
// progress only; no saved progress is chapter 0, not finished.
func (a *API) listeningChapter(ctx context.Context, libraryID int64, book *catalog.Book) (chapter int, finished bool, err error) {
	p, err := a.cat.GetProgress(ctx, userFrom(ctx).ID, catalog.Ref{LibraryID: libraryID, Path: book.RelPath})
	if err != nil || p == nil {
		return 0, false, err
	}
	return meta.ListeningChapter(book.Chapters, p.Position), p.Finished, nil
}

// queryHas reports whether a list-valued query param (repeated, or
// comma-separated: include=previous,other) names want.
func queryHas(values []string, want string) bool {
	for _, v := range values {
		for part := range strings.SplitSeq(v, ",") {
			if strings.TrimSpace(part) == want {
				return true
			}
		}
	}
	return false
}

// handleMetaWork returns one community work document by its metadata-site work
// id - the "catch me up on the previous book" lookup, since the series rails in
// the /libraries/{id}/meta envelope carry sibling work ids but not their
// characters/recaps.
//
// It is deliberately NOT library-scoped: the community metadata is global,
// read-only, already-public data keyed by a work id that carries no information
// about this server's content, so there is no path to authorize (a work id is
// not addressable to a book). Plain auth (any signed-in user, including demo
// and share-scoped accounts, matching the scope-independent parts of the /meta
// route) is the right gate. The id rides in a QUERY param because work ids are
// slugs that may contain characters awkward in a path segment; internal/meta
// URL-escapes it before calling upstream.
//
// Responses:
//   - metadata disabled: 404 (clients gate on the `metadata` capability).
//   - missing/blank id: 400.
//   - malformed id (too long / control characters): 400.
//   - unknown work id upstream: 404.
//   - upstream unreachable/error: 502.
//   - match: 200 {"work": {...}} (see internal/meta.MetaWork).
func (a *API) handleMetaWork(w http.ResponseWriter, r *http.Request) {
	if !a.metadataOn() {
		writeError(w, http.StatusNotFound, "metadata lookup not enabled")
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "id is required")
		return
	}
	if !validWorkID(id) {
		writeError(w, http.StatusBadRequest, "invalid id")
		return
	}

	work, err := a.meta.Work(r.Context(), id)
	switch {
	case errors.Is(err, meta.ErrNotFound):
		writeError(w, http.StatusNotFound, "no such work")
	case err != nil:
		// Safe to log the id verbatim: validWorkID has already bounded its length
		// and rejected control characters/newlines.
		a.log.Warn("meta work lookup failed", "err", err, "work", id)
		writeError(w, http.StatusBadGateway, "metadata service unavailable")
	default:
		writeJSON(w, http.StatusOK, struct {
			Work *meta.MetaWork `json:"work"`
		}{work})
	}
}

// maxWorkIDLen bounds an accepted work id. Real metadata-site work slugs are
// tens of bytes ("the-martian"); 200 leaves generous headroom while keeping the
// value small enough to be a safe cache key and log field.
const maxWorkIDLen = 200

// validWorkID reports whether a work id is plausible enough to spend a cache
// entry and an outbound upstream GET on. This is transport-level input hygiene,
// not a slug grammar (the id space belongs to the metadata site, so the server
// must stay permissive about its contents): it only rejects the two shapes that
// have a cost here regardless of what upstream would say - an oversized id (Go
// accepts a ~1MB request line, and the id becomes a cache key and a log field)
// and one carrying control characters or newlines (log injection). Everything
// else is passed through and answered by upstream, with a 404 for an unknown id.
func validWorkID(id string) bool {
	if len(id) > maxWorkIDLen {
		return false
	}
	for _, r := range id {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// metaStore adapts the catalog's meta_cache rows to meta.Store, so neither
// package imports the other. The store is best effort (a failed read is a miss,
// a failed write is dropped), so this is where its failures are logged. A read
// or write cut short by its own deadline or a cancelled request is routine, not
// a fault, and is not logged.
type metaStore struct {
	cat *catalog.Catalog
	log *slog.Logger
}

func (m metaStore) Load(ctx context.Context, key string) (meta.StoredEntry, bool) {
	e, err := m.cat.GetMetaCache(ctx, key)
	if err != nil {
		if ctx.Err() == nil {
			m.log.Warn("reading the meta cache failed", "err", err)
		}
		return meta.StoredEntry{}, false
	}
	if e == nil {
		return meta.StoredEntry{}, false
	}
	return meta.StoredEntry(*e), true
}

func (m metaStore) Save(ctx context.Context, e meta.StoredEntry) {
	if err := m.cat.PutMetaCache(ctx, catalog.MetaCacheEntry(e)); err != nil && ctx.Err() == nil {
		m.log.Warn("writing the meta cache failed", "err", err)
	}
}
