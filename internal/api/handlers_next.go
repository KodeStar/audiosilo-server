package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/library"
	"github.com/kodestar/audiosilo-server/internal/meta"
)

// The sources of a next book, most to least informed.
const (
	nextCommunity = "community"
	nextSeries    = "series"
	nextFolder    = "folder"
	nextNone      = "none"
)

// nextBook is GET /libraries/{id}/next's answer: what to play after a book.
// Source names the step that produced Next (or decided there is none). Next is
// set only for a book the caller can open; Book is its indexed metadata in the
// list shape (no files, chapters or description). Work is the community work
// that comes next (the entry that decides, meta.NextRail): with
// `local` beside a community Next, or without it beside a series/folder/none
// answer when the caller's copy could not be placed.
type nextBook struct {
	Source string               `json:"source"`
	Next   *catalog.Ref         `json:"next,omitempty"`
	Book   *catalog.Book        `json:"book,omitempty"`
	Work   *meta.MetaSeriesWork `json:"work,omitempty"`
}

// handleNext answers what to play after the book at ?path= (the `next_book`
// capability), so every player follows a series the same way. Scope and path
// resolution are item's (authorizedScope + bookForPath, the same 400/403/404);
// resolveNext decides for a book, episodeNext for a podcast episode.
func (a *API) handleNext(w http.ResponseWriter, r *http.Request) {
	lib, rel, scope, status, msg := a.authorizedScope(r)
	if status != 0 {
		writeError(w, status, msg)
		return
	}
	book, ok := a.bookAt(w, r, lib, scope, rel, "no book at that path", "could not load book")
	if !ok {
		return
	}
	resolve := a.resolveNext
	if lib.Kind == catalog.KindPodcasts {
		resolve = a.episodeNext
	}
	next, err := resolve(r.Context(), lib, scope, book)
	if err != nil {
		a.writeCatalogError(w, err, "resolve next book failed", "could not find the next book", "library", lib.ID, "path", rel)
		return
	}
	writeJSON(w, http.StatusOK, next)
}

// resolveNext is the next book after book for the caller (scope is theirs in
// lib). A community series answers when it places the next entry on one of the
// caller's books (communityNext). Failing to place proves nothing - the books
// may be untagged, or tagged under a series named unlike the rail, and the rail
// can lag the library - so otherwise the local series numbering of every series
// the book is in (seriesNext), then the book's folder (folderNext), then none
// answer, carrying the community's unplaced next work, if it named one, as Work.
// A series that ends at the book gives way to a pending folder after it in the
// series' own folder (server#254): in a numbered series no scan has reached,
// the series knows only the books opened so far, and the next one is still a
// folder. Whatever Next names is in the caller's scope.
func (a *API) resolveNext(ctx context.Context, lib *catalog.Library, scope catalog.Scope, book *catalog.Book) (*nextBook, error) {
	env := a.nextEnvelope(ctx, lib.ID, book)
	work, placed := a.communityNext(ctx, lib.ID, book, env)
	if work != nil && work.Local != nil {
		ref := catalog.Ref(*work.Local)
		return &nextBook{Source: nextCommunity, Next: &ref, Book: placed, Work: work}, nil
	}
	next, err := a.seriesNext(ctx, lib.ID, scope, book, titlePlace(book, env))
	switch {
	case err != nil:
	case next == nil:
		next, err = a.folderNext(ctx, lib, scope, book, false)
	case next.Next == nil: // the end of the series
		// Looking for a pending folder is extra: failing to, the series' answer
		// stands (as /meta degrades), rather than failing the request.
		pending, ferr := a.folderNext(ctx, lib, scope, book, true)
		switch {
		case ferr != nil:
			if ctx.Err() == nil {
				a.log.Warn("next book: pending folder after a series end not read", "err", ferr,
					"library", lib.ID, "path", book.RelPath)
			}
		case pending != nil:
			next = pending
		}
	}
	if err != nil {
		return nil, err
	}
	if next == nil {
		next = &nextBook{Source: nextNone}
	}
	next.Work = work
	return next, nil
}

// nextEnvelope is book's community envelope, for the rails its work is on: nil
// for none, with metadata off, the book unmatched (by its identifiers and its
// recorded match: bookEnrichment, /meta's work) or without rails, or the upstream
// failing.
func (a *API) nextEnvelope(ctx context.Context, libraryID int64, book *catalog.Book) *meta.Enrichment {
	if !a.metadataOn() {
		return nil
	}
	// /meta's work rule: a book matched only in the console (no ASIN or ISBN,
	// or another work than theirs) follows its recorded match.
	env, err, matchErr := a.bookEnrichment(ctx, book)
	if err != nil || matchErr != nil {
		if matchErr != nil || !errors.Is(err, meta.ErrNotFound) {
			a.log.Warn("meta lookup for next book failed", "err", errors.Join(err, matchErr), "library", libraryID, "path", book.RelPath)
		}
		return nil
	}
	if env.Work == nil || len(env.Series) == 0 {
		return nil
	}
	return env
}

// communityNext is the entry that decides what follows the current work
// (meta.NextRail: in the book's own series order, the first rail with an entry
// after the current work that doesn't step back, that rail's first such entry),
// placed for the caller as the /meta envelope places it (localRails). The
// deciding rail is read off env, the book's shared envelope (nextEnvelope), so
// localRails runs only when there is one. work.Local is set when its entry is
// one of the caller's books, and placed is then that book's indexed metadata
// (when found); a later rail's placed entry never answers instead. work is nil
// when there is no community answer: no envelope, or no rail deciding. When the
// entry can't be placed, work is it without `local`, as /meta degrades. Of the
// caller's several recordings of the next work, `local` is the pick (meta's
// pickRank: book's narrator first), so Next follows the same reader.
func (a *API) communityNext(ctx context.Context, libraryID int64, book *catalog.Book, env *meta.Enrichment) (work *meta.MetaSeriesWork, placed *catalog.Book) {
	if env == nil {
		return nil, nil
	}
	at, entry := meta.NextRail(env.Series, env.Work.ID, book.SeriesNames())
	if at < 0 {
		return nil, nil
	}
	rails, books, err := a.localRails(ctx, book, env)
	if err != nil {
		if ctx.Err() == nil {
			a.log.Warn("place owned books for next book failed", "err", err, "library", libraryID, "path", book.RelPath)
		}
		w := env.Series[at].Works[entry]
		return &w, nil
	}
	// The deciding entry by its indexes: placing keeps every rail and entry where
	// it was, and the placed rail's plain next entry could be a different one (one
	// NextRail passed over as stepping back).
	w := rails[at].Works[entry]
	if w.Local != nil {
		for i := range books {
			if books[i].LibraryID == w.Local.LibraryID && books[i].RelPath == w.Local.Path {
				return &w, &books[i]
			}
		}
	}
	return &w, nil
}

// titlePlace is where a book with no number of its own is in its one series by
// its title's "Book <n>" (meta.BookPosition, never for a number an admin
// cleared), for the local numbering of the series requested is in
// (catalog.TitlePlace). A rail of that series on env, requested's envelope (nil
// for none), that places the book elsewhere wins, as on /meta
// (meta.RailPlaces): after "The Lion Mistress: Book 3", number 7, comes 8 and
// not 4.
func titlePlace(requested *catalog.Book, env *meta.Enrichment) catalog.TitlePlace {
	rails := map[string]meta.RailPlaces{} // by series name, read once asked
	return func(b *catalog.Book) (start, end float64) {
		n, series := titleNumber(b)
		if n == 0 || env == nil {
			return n, 0
		}
		places, ok := rails[series]
		if !ok {
			places = meta.PlacesIn(env.Series, series)
			rails[series] = places
		}
		work := b.WorkID
		if b == requested {
			work = env.Work.ID
		}
		return places.Place(work, b.Title, n)
	}
}

// titleNumber is the number b's title gives it in its one series, series, while
// it has none of its own and no admin cleared it (meta.BookPosition); else 0.
func titleNumber(b *catalog.Book) (n float64, series string) {
	all := b.AllSeries()
	if len(all) == 0 || all[0].Position > 0 {
		return 0, ""
	}
	return meta.BookPosition(0, b.Title, all[0].Name, len(all) > 1, b.SeriesUnnumbered), all[0].Name
}

// seriesNext reads the next book off the local numbering of every series the
// book is in (catalog.NextInSeries), a book with no number there at its title's
// (place). Numbered books but none later is the end of the series ({source:
// series}); nil (fall through) when the book is not numbered in a series, or
// nothing else in its series is.
func (a *API) seriesNext(ctx context.Context, libraryID int64, scope catalog.Scope, book *catalog.Book, place catalog.TitlePlace) (*nextBook, error) {
	next, numbered, err := a.cat.NextInSeries(ctx, libraryID, book, scope, place)
	switch {
	case err != nil:
		return nil, err
	case next != nil:
		return &nextBook{Source: nextSeries, Next: &catalog.Ref{LibraryID: libraryID, Path: next.RelPath}, Book: next}, nil
	case numbered:
		return &nextBook{Source: nextSeries}, nil
	}
	return nil, nil
}

// folderNext reads the next book off the book's folder (library.NextInFolder).
// nil (fall through) when nothing follows, or, with pendingOnly (after the
// series ended), when what follows is not a pending folder (one with audio no
// scan has indexed yet) in the series' own folder (seriesFolder): a new book
// that merely sorts next among an author's other books is not the series' next.
func (a *API) folderNext(ctx context.Context, lib *catalog.Library, scope catalog.Scope, book *catalog.Book, pendingOnly bool) (*nextBook, error) {
	e, b, folder, err := library.NextInFolder(ctx, a.cat, lib, scope, book.RelPath, a.fileWait, a.log)
	if e == nil || err != nil || (pendingOnly && (b != nil || !e.PendingBook || !seriesFolder(book, folder))) {
		return nil, err
	}
	return &nextBook{Source: nextFolder, Next: &catalog.Ref{LibraryID: lib.ID, Path: e.Path}, Book: b}, nil
}

// seriesFolder reports whether the book's folder is its series' folder: the
// folder's indexed books (folder, by path) include another of the book's series
// and none outside it (catalog.SharesSeries).
func seriesFolder(book *catalog.Book, folder map[string]catalog.Book) bool {
	others := 0
	for p, b := range folder {
		if p == book.RelPath {
			continue
		}
		if !catalog.SharesSeries(book, &b) {
			return false
		}
		others++
	}
	return others > 0
}

// episodeNext is what follows a podcast episode: the next episode of its show
// in the episode order, oldest first (catalog.NextPodcastEpisode), as a folder
// answer, since the show is the episode's folder; none at the show's end. A
// show has no series, community work or folder of books to follow, and its
// episodes' file names (the Bridge's) say nothing about their order.
func (a *API) episodeNext(ctx context.Context, lib *catalog.Library, scope catalog.Scope, book *catalog.Book) (*nextBook, error) {
	next, err := a.cat.NextPodcastEpisode(ctx, lib.ID, book.RelPath, scope)
	if err != nil || next == nil {
		return &nextBook{Source: nextNone}, err
	}
	return &nextBook{Source: nextFolder, Next: &catalog.Ref{LibraryID: lib.ID, Path: next.RelPath}, Book: next}, nil
}
