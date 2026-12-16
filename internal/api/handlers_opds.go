package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/kodestar/audiosilo-server/internal/auth"
	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/media"
)

// The OPDS 1.2 catalog (v2.8.0 B2, capability opds, server#233): the books
// with an ebook a person reaches, browsed and downloaded by an e-reader app
// (KOReader first), outside /api/v1 at opdsPath. Transport only: the lists are
// catalog's (opds.go), the ebook and the cover are served by the player's own
// code (serveEbook, serveBookCover), and the documents are built in
// opds_feed.go.
//
//	GET /opds[?library=]               navigation: Recently added, All ebooks, Authors, Series (+ one per library)
//	GET /opds/new                      acquisition, newest first
//	GET /opds/all                      acquisition, by title
//	GET /opds/authors                  navigation, each author with a count
//	GET /opds/authors/books?name=      acquisition, by series then title
//	GET /opds/series                   navigation, each series with a count
//	GET /opds/series/books?name=       acquisition, in series order
//	GET /opds/search.xml               the OpenSearch description
//	GET /opds/search?q=                acquisition, the catalog search's
//	GET /opds/ebook?library=&path=     the EPUB, as an attachment
//	GET /opds/cover?library=&path=[&size=]  the cover, or a thumbnail
//
// Every list takes ?library= (one the caller can't reach is 404) and ?page=
// (opdsPageSize entries a page, first/previous/next links). The credential is
// an e-reader token as HTTP Basic, and nothing else (requireOPDSAuth). What a
// feed shows is the token owner's own scope, as their session's: a kid's
// grants, a household member's rule; a book outside it, or with no ebook, is
// in no feed or count and 404 on the ebook and cover routes.

// opdsPath is where an e-reader app's catalog points.
const opdsPath = "/opds"

// opdsPageSize is how many entries a list's page holds.
const opdsPageSize = 50

// opdsMaxPage bounds ?page= (opdsPageSize times it is past any library's
// ebooks).
const opdsMaxPage = 10000

// opdsChallenge is the 401's WWW-Authenticate: a reader app asks for (or
// says it needs) a username and password only on it.
const opdsChallenge = `Basic realm="AudioSilo", charset="UTF-8"`

// mountOPDS registers the OPDS routes: an e-reader token only, the cover on
// the media rate limit (a list loads one a book), the rest on the API's.
func (a *API) mountOPDS(mux *http.ServeMux) {
	for path, h := range map[string]http.HandlerFunc{
		opdsPath:                    a.handleOPDSRoot,
		opdsPath + "/{$}":           a.handleOPDSRoot,
		opdsPath + "/new":           a.handleOPDSNew,
		opdsPath + "/all":           a.handleOPDSAll,
		opdsPath + "/authors":       a.handleOPDSAuthors,
		opdsPath + "/authors/books": a.handleOPDSAuthorBooks,
		opdsPath + "/series":        a.handleOPDSSeries,
		opdsPath + "/series/books":  a.handleOPDSSeriesBooks,
		opdsPath + "/search.xml":    a.handleOPDSSearchDescription,
		opdsPath + "/search":        a.handleOPDSSearch,
		opdsPath + "/ebook":         a.handleOPDSEbook,
	} {
		mux.Handle("GET "+path, a.requireOPDSAuth(h, false))
	}
	mux.Handle("GET "+opdsPath+"/cover", a.requireOPDSAuth(a.handleOPDSCover, true))
}

// requireOPDSAuth authenticates an OPDS request's HTTP Basic credentials as
// an e-reader token (the password its secret as minted, the username required
// and not checked, as kosync's: authenticateReaderKey), and nothing else: a
// session, API key, cast, feed or Bridge token is a 401 here, as Basic or as
// a Bearer header, and ?token= and cookies are never read. It is
// requireReaderAuth's sequence (limitedBy) on the API's per-credential bucket,
// or for media (the covers) the media bucket, marked for rateLimit as the
// routes it limits like. Never logs the password.
func (a *API) requireOPDSAuth(next http.HandlerFunc, media bool) http.Handler {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l := a.tokenLimiter
		if media {
			l = a.mediaLimiter
		}
		if ctx, ok := a.limitedBy(w, r, l, func() (context.Context, string, error) { return a.authenticateOPDS(r) },
			a.refuseOPDS, nil); ok {
			next(w, r.WithContext(ctx))
		}
	})
	if media {
		return mediaHandler{h}
	}
	return authHandler{h}
}

// authenticateOPDS is authenticate for requireOPDSAuth: Basic only, the
// password's MD5 (auth.ReaderKey: what KOReader's sync sends for the same
// secret) looked up as an e-reader token. A password no token can have
// (auth.ValidReaderSecret) is refused before any lookup, as kosync refuses a
// key of the wrong form.
func (a *API) authenticateOPDS(r *http.Request) (context.Context, string, error) {
	user, pass, ok := r.BasicAuth()
	if !ok || pass == "" {
		return nil, "missing credentials", nil
	}
	if !auth.ValidReaderSecret(pass) {
		return nil, "invalid credentials", nil
	}
	return a.authenticateReaderKey(r, user, auth.ReaderKey(pass))
}

// refuseOPDS is refuseToken for a reader app: a refused or missing credential
// is a 401 with the Basic challenge and a short text, marked as the server's
// own; one the server could not check is a 503.
func (a *API) refuseOPDS(w http.ResponseWriter, r *http.Request, _ string, err error) {
	noStore(w)
	if err == nil || errors.Is(err, auth.ErrInvalidToken) {
		w.Header().Set("WWW-Authenticate", opdsChallenge)
		writePlain(w, http.StatusUnauthorized, "Sign in with an e-reader token made in AudioSilo (You > Account > E-readers).")
		return
	}
	if r.Context().Err() == nil {
		a.log.Warn("e-reader token check failed", "path", r.URL.Path, "err", err)
	}
	writePlain(w, http.StatusServiceUnavailable, "Could not check the token, try again.")
}

// opdsScope is what an OPDS list reads: the caller's scopes (every books
// library they reach, or the one ?library= names).
type opdsScope struct {
	scopes []catalog.Scope
	lib    int64 // the library ?library= names, 0 for none
}

// opdsScopeOf is the request's opdsScope: the token owner's scopes in books
// libraries (CallerScopes, as their session's lists), narrowed to ?library=.
// A library they can't reach, a podcasts library or an id that isn't one is
// 404; on a failure it writes the answer and returns false.
func (a *API) opdsScopeOf(w http.ResponseWriter, r *http.Request) (opdsScope, bool) {
	who := callerOf(r.Context())
	who.Podcasts = false // never a podcasts library: no ebooks there
	scopes, err := a.cat.CallerScopes(r.Context(), who)
	if err != nil {
		a.opdsFailed(w, r, "scopes", err)
		return opdsScope{}, false
	}
	raw := r.URL.Query().Get("library")
	if raw == "" {
		return opdsScope{scopes: scopes}, true
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	s, ok := scopeIn(scopes, id)
	if err != nil || !ok {
		writePlain(w, http.StatusNotFound, "library not found")
		return opdsScope{}, false
	}
	return opdsScope{scopes: []catalog.Scope{s}, lib: id}, true
}

// opdsPageOf is ?page= (1-based, 1 when absent); 400 for anything else.
func opdsPageOf(w http.ResponseWriter, r *http.Request) (int, bool) {
	raw := r.URL.Query().Get("page")
	if raw == "" {
		return 1, true
	}
	page, err := strconv.Atoi(raw)
	if err != nil || page < 1 || page > opdsMaxPage {
		writePlain(w, http.StatusBadRequest, "invalid page")
		return 0, false
	}
	return page, true
}

// opdsFailed answers a catalog read that failed: 500 (opdsTimedOut's 503 past
// boundLookup's bound), logged unless the client left.
func (a *API) opdsFailed(w http.ResponseWriter, r *http.Request, what string, err error) {
	if !requestGaveUp(r) {
		a.log.Warn("opds "+what+" failed", "user", userFrom(r.Context()).ID, "err", err)
	}
	if !opdsTimedOut(w, r) {
		writePlain(w, http.StatusInternalServerError, "could not load the catalog")
	}
}

// opdsTimedOut answers a lookup past boundLookup's bound (the ebook and cover;
// on a feed the timeout middleware answers its own 503) with the 503 of any
// timed-out lookup, as plain text, and reports whether it did.
func opdsTimedOut(w http.ResponseWriter, r *http.Request) bool {
	if !errors.Is(r.Context().Err(), context.DeadlineExceeded) {
		return false
	}
	writePlain(w, http.StatusServiceUnavailable, "request timed out")
	return true
}

// opdsCount is n ebooks in words.
func opdsCount(n int) string {
	if n == 1 {
		return "1 ebook"
	}
	return fmt.Sprintf("%d ebooks", n)
}

// id is a feed or entry id under the scope (a library's own ids are its).
func (s opdsScope) id(name string) string {
	if s.lib != 0 {
		return "urn:audiosilo:opds:library:" + strconv.FormatInt(s.lib, 10) + ":" + name
	}
	return "urn:audiosilo:opds:" + name
}

// query is the scope's query: {library} when scoped to one, else empty.
func (s opdsScope) query() url.Values {
	if s.lib == 0 {
		return url.Values{}
	}
	return url.Values{"library": {strconv.FormatInt(s.lib, 10)}}
}

// with is the scope's query plus key=value.
func (s opdsScope) with(key, value string) url.Values {
	q := s.query()
	q.Set(key, value)
	return q
}

// handleOPDSRoot is the catalog's start: Recently added, All ebooks, Authors
// and Series, then, when the caller reaches books with an ebook in more than
// one library (and asked for none), one entry per library, each the same four
// scoped to it.
func (a *API) handleOPDSRoot(w http.ResponseWriter, r *http.Request) {
	s, ok := a.opdsScopeOf(w, r)
	if !ok {
		return
	}
	title, up := "AudioSilo", ""
	var libs []catalog.EbookLibrary
	if s.lib != 0 {
		lib, err := a.cat.GetLibrary(r.Context(), s.lib)
		if errors.Is(err, catalog.ErrNotFound) { // removed since its scope was read
			writePlain(w, http.StatusNotFound, "library not found")
			return
		}
		if err != nil {
			a.opdsFailed(w, r, "library", err)
			return
		}
		title, up = "AudioSilo: "+lib.Name, opdsPath
	} else if len(s.scopes) > 1 { // a scope per library: a single one lists none
		var err error
		if libs, err = a.cat.EbookLibraries(r.Context(), s.scopes); err != nil {
			a.opdsFailed(w, r, "libraries", err)
			return
		}
	}
	query := s.query()
	f := newOPDSFeed(opdsNavigation, s.id("root"), title, opdsPath, query, up, time.Now())
	f.nav(s.id("new"), "Recently added", "The newest ebooks", opdsHref(opdsPath+"/new", query, 0), opdsAcquisition)
	f.nav(s.id("all"), "All ebooks", "Every ebook, by title", opdsHref(opdsPath+"/all", query, 0), opdsAcquisition)
	f.nav(s.id("authors"), "Authors", "Ebooks by author", opdsHref(opdsPath+"/authors", query, 0), opdsNavigation)
	f.nav(s.id("series"), "Series", "Ebooks by series", opdsHref(opdsPath+"/series", query, 0), opdsNavigation)
	if len(libs) > 1 {
		for _, l := range libs {
			id := strconv.FormatInt(l.ID, 10)
			f.nav("urn:audiosilo:opds:library:"+id, l.Name, opdsCount(l.Books),
				opdsHref(opdsPath, url.Values{"library": {id}}, 0), opdsNavigation)
		}
	}
	f.write(w)
}

// opdsBooks answers an acquisition list: page of q's books (the scope's,
// opdsPageSize a page) as entries of a feed at path titled title, its own
// parameters in own (the scope's library added), up its parent.
func (a *API) opdsBooks(w http.ResponseWriter, r *http.Request, s opdsScope, path, id, title string, own url.Values, up string, q catalog.EbookQuery) {
	page, ok := opdsPageOf(w, r)
	if !ok {
		return
	}
	q.Scopes, q.Offset, q.Limit = s.scopes, (page-1)*opdsPageSize, opdsPageSize
	books, more, err := a.cat.EbookBooks(r.Context(), q)
	if err != nil {
		a.opdsFailed(w, r, "books", err)
		return
	}
	query := s.query()
	for k, v := range own {
		query[k] = v
	}
	now := time.Now()
	f := newOPDSFeed(opdsAcquisition, id, title, path, query, up, now)
	f.paged(path, page, more)
	for i := range books {
		f.feed.Entries = append(f.feed.Entries, opdsBookEntry(&books[i], now))
	}
	f.write(w)
}

// handleOPDSNew lists the ebooks newest first.
func (a *API) handleOPDSNew(w http.ResponseWriter, r *http.Request) {
	if s, ok := a.opdsScopeOf(w, r); ok {
		a.opdsBooks(w, r, s, opdsPath+"/new", s.id("new"), "Recently added", nil, opdsHref(opdsPath, s.query(), 0),
			catalog.EbookQuery{Order: catalog.EbooksNewest})
	}
}

// handleOPDSAll lists every ebook by title.
func (a *API) handleOPDSAll(w http.ResponseWriter, r *http.Request) {
	if s, ok := a.opdsScopeOf(w, r); ok {
		a.opdsBooks(w, r, s, opdsPath+"/all", s.id("all"), "All ebooks", nil, opdsHref(opdsPath, s.query(), 0),
			catalog.EbookQuery{Order: catalog.EbooksByTitle})
	}
}

// opdsName is ?name= (an author's or a series'), 400 when absent or over
// catalog.MaxPathBytes.
func opdsName(w http.ResponseWriter, r *http.Request) (string, bool) {
	name := r.URL.Query().Get("name")
	switch {
	case name == "":
		writePlain(w, http.StatusBadRequest, "name is required")
	case len(name) > catalog.MaxPathBytes:
		writePlain(w, http.StatusBadRequest, "the name is too long")
	default:
		return name, true
	}
	return "", false
}

// handleOPDSAuthorBooks lists one author's ebooks (the whole credit, or one
// person it names), by series then title.
func (a *API) handleOPDSAuthorBooks(w http.ResponseWriter, r *http.Request) {
	s, ok := a.opdsScopeOf(w, r)
	if !ok {
		return
	}
	name, ok := opdsName(w, r)
	if !ok {
		return
	}
	a.opdsBooks(w, r, s, opdsPath+"/authors/books", s.id("author:"+url.PathEscape(name)), name, url.Values{"name": {name}},
		opdsHref(opdsPath+"/authors", s.query(), 0), catalog.EbookQuery{Author: name, Order: catalog.EbooksBySeries})
}

// handleOPDSSeriesBooks lists one series' ebooks (any spelling, its other
// members too) in series order.
func (a *API) handleOPDSSeriesBooks(w http.ResponseWriter, r *http.Request) {
	s, ok := a.opdsScopeOf(w, r)
	if !ok {
		return
	}
	name, ok := opdsName(w, r)
	if !ok {
		return
	}
	a.opdsBooks(w, r, s, opdsPath+"/series/books", s.id("series:"+url.PathEscape(name)), name, url.Values{"name": {name}},
		opdsHref(opdsPath+"/series", s.query(), 0), catalog.EbookQuery{Series: name, Order: catalog.EbooksInSeries})
}

// handleOPDSSearch lists the ebooks the catalog search finds for ?q=, by
// relevance (none for no words).
func (a *API) handleOPDSSearch(w http.ResponseWriter, r *http.Request) {
	s, ok := a.opdsScopeOf(w, r)
	if !ok {
		return
	}
	q := r.URL.Query().Get("q")
	if len(q) > catalog.MaxPathBytes {
		writePlain(w, http.StatusBadRequest, "the search is too long")
		return
	}
	a.opdsBooks(w, r, s, opdsPath+"/search", s.id("search"), "Search: "+q, url.Values{"q": {q}},
		opdsHref(opdsPath, s.query(), 0), catalog.EbookQuery{Search: q, Order: catalog.EbooksByRank})
}

// opdsNames answers the navigation list of names at opdsPath/kind (authors,
// series): page of them (opdsPageOf's, read before the names), each with its
// count, linking to its books at opdsPath/kind/books.
func (a *API) opdsNames(w http.ResponseWriter, s opdsScope, kind, title string, page int, names []string, counts []int) {
	path := opdsPath + "/" + kind
	start := min((page-1)*opdsPageSize, len(names))
	end := min(start+opdsPageSize, len(names))
	f := newOPDSFeed(opdsNavigation, s.id(kind), title, path, s.query(), opdsHref(opdsPath, s.query(), 0), time.Now())
	f.paged(path, page, end < len(names))
	for i := start; i < end; i++ {
		f.nav(s.id(kind+":"+url.PathEscape(names[i])), names[i], opdsCount(counts[i]),
			opdsHref(path+"/books", s.with("name", names[i]), 0), opdsAcquisition)
	}
	f.write(w)
}

// handleOPDSAuthors lists the authors of the ebooks in scope, by name, each
// with how many of them they wrote.
func (a *API) handleOPDSAuthors(w http.ResponseWriter, r *http.Request) {
	s, ok := a.opdsScopeOf(w, r)
	if !ok {
		return
	}
	page, ok := opdsPageOf(w, r)
	if !ok {
		return
	}
	people, err := a.cat.EbookAuthors(r.Context(), s.scopes)
	if err != nil {
		a.opdsFailed(w, r, "authors", err)
		return
	}
	names, counts := make([]string, len(people)), make([]int, len(people))
	for i, p := range people {
		names[i], counts[i] = p.Name, p.Books
	}
	a.opdsNames(w, s, "authors", "Authors", page, names, counts)
}

// handleOPDSSeries lists the series of the ebooks in scope, by name, each
// with how many of them it holds.
func (a *API) handleOPDSSeries(w http.ResponseWriter, r *http.Request) {
	s, ok := a.opdsScopeOf(w, r)
	if !ok {
		return
	}
	page, ok := opdsPageOf(w, r)
	if !ok {
		return
	}
	series, err := a.cat.EbookSeries(r.Context(), s.scopes)
	if err != nil {
		a.opdsFailed(w, r, "series", err)
		return
	}
	names, counts := make([]string, len(series)), make([]int, len(series))
	for i, c := range series {
		names[i], counts[i] = c.Name, c.Books
	}
	a.opdsNames(w, s, "series", "Series", page, names, counts)
}

// handleOPDSSearchDescription is the OpenSearch description of the search
// (scoped like the feed that linked it).
func (a *API) handleOPDSSearchDescription(w http.ResponseWriter, r *http.Request) {
	s, ok := a.opdsScopeOf(w, r)
	if !ok {
		return
	}
	writeOPDSXML(w, opdsSearchType+";charset=utf-8", openSearch{Xmlns: "http://a9.com/-/spec/opensearch/1.1/",
		ShortName: "AudioSilo", Description: "Search the ebooks", InputEncoding: "UTF-8", OutputEncoding: "UTF-8",
		URL: openSearchURL{Type: opdsFeedType(opdsAcquisition), Template: opdsSearchTemplate(s.query())}})
}

// opdsBookAt resolves ?library= and ?path= for the ebook and cover routes, as
// serveEbook's resolve: the path must be exactly a book with an ebook the
// caller sees, in their scope, in a books library (an entry's own links);
// anything else is 404 (an unreachable library or book is no different from
// none), a path over the cap 400.
func (a *API) opdsBookAt(w http.ResponseWriter, r *http.Request) (*catalog.Library, string, catalog.Scope, bool) {
	q := r.URL.Query()
	id, err := strconv.ParseInt(q.Get("library"), 10, 64)
	if err != nil {
		writePlain(w, http.StatusNotFound, "not found")
		return nil, "", catalog.Scope{}, false
	}
	lib, rel, scope, status, msg := a.scopedPath(r, id, q.Get("path"))
	switch {
	case status == http.StatusBadRequest && msg == msgPathTooLong:
		writePlain(w, status, msg)
		return nil, "", scope, false
	case status == http.StatusBadRequest || status == http.StatusForbidden || status == http.StatusNotFound:
		writePlain(w, http.StatusNotFound, "not found")
		return nil, "", scope, false
	case status != 0:
		if !opdsTimedOut(w, r) {
			writePlain(w, status, msg)
		}
		return nil, "", scope, false
	case lib.Kind != catalog.KindBooks:
		writePlain(w, http.StatusNotFound, "not found")
		return nil, "", scope, false
	}
	bookPath, has, err := a.cat.BookEbookAt(r.Context(), lib.ID, rel)
	switch {
	case errors.Is(err, catalog.ErrNotFound) || err == nil && (bookPath != rel || !has || !scope.Allows(bookPath)):
		writePlain(w, http.StatusNotFound, "not found")
	case err != nil:
		a.opdsFailed(w, r, "book", err)
	default:
		return lib, rel, scope, true
	}
	return nil, "", scope, false
}

// handleOPDSEbook is an entry's acquisition: the book's EPUB as serveEbook
// serves the player's (Range, validators, the bounded open), saved as
// "<Title> - <Author>.epub".
func (a *API) handleOPDSEbook(w http.ResponseWriter, r *http.Request) {
	a.serveEbook(w, r, a.opdsBookAt, setOPDSAttachment)
}

// setOPDSAttachment makes the ebook's answer a download saved as
// opdsFileName (media.SetAttachment: filename* for a name past ASCII).
func setOPDSAttachment(h http.Header, b *catalog.Book) { media.SetAttachment(h, opdsFileName(b)) }

// handleOPDSCover is an entry's image or thumbnail (?size=, one of
// thumbSizes): the book's cover as the player's cover route serves it,
// opdsBookAt's lookup bounded (boundLookup); serveBookCover's own reads of the
// book it found, and its bytes, run on r as the player's cover route's do.
func (a *API) handleOPDSCover(w http.ResponseWriter, r *http.Request) {
	lr, cancel := a.boundLookup(r)
	lib, rel, scope, ok := a.opdsBookAt(w, lr)
	cancel()
	if ok {
		a.serveBookCover(w, r, lib, rel, scope)
	}
}
