package api

import (
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/auth"
	"github.com/kodestar/audiosilo-server/internal/catalog"
)

// The OPDS catalog (v2.8.0 B2, server#233), security-critical: an e-reader
// token as HTTP Basic is the only credential its routes take, and a feed shows
// only what the token's owner reaches with an ebook, by their own scope.

// opdsDo sends method path with HTTP Basic user:pass (none when both are
// empty) and the extra headers.
func opdsDo(t *testing.T, e *testEnv, method, path, user, pass string, headers map[string]string) (*http.Response, string) {
	t.Helper()
	h := map[string]string{"Accept": "application/opds+json, application/atom+xml;profile=opds-catalog, */*"}
	if user != "" || pass != "" {
		h["Authorization"] = "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
	}
	for k, v := range headers {
		h[k] = v
	}
	return e.doHeaders(t, method, path, "", "", h)
}

// testFeed is an Atom feed as a reader app reads it.
type testFeed struct {
	Title   string      `xml:"title"`
	Links   []testLink  `xml:"link"`
	Entries []testEntry `xml:"entry"`
}

type testLink struct {
	Rel    string `xml:"rel,attr"`
	Href   string `xml:"href,attr"`
	Type   string `xml:"type,attr"`
	Length int64  `xml:"length,attr"`
}

type testEntry struct {
	Title    string         `xml:"title"`
	ID       string         `xml:"id"`
	Updated  string         `xml:"updated"`
	Authors  []string       `xml:"author>name"`
	Language string         `xml:"http://purl.org/dc/terms/ language"`
	Issued   string         `xml:"http://purl.org/dc/terms/ issued"`
	Category []testCategory `xml:"category"`
	Summary  string         `xml:"summary"`
	Content  string         `xml:"content"`
	Links    []testLink     `xml:"link"`
}

type testCategory struct {
	Scheme string `xml:"scheme,attr"`
	Term   string `xml:"term,attr"`
	Label  string `xml:"label,attr"`
}

// link is the href of the first link with rel ("" for none).
func linkOf(links []testLink, rel string) string {
	for _, l := range links {
		if l.Rel == rel {
			return l.Href
		}
	}
	return ""
}

// getFeed is GET path as user:pass, wanting 200 and a strict, well-formed
// Atom feed starting with '<'.
func getFeed(t *testing.T, e *testEnv, path, pass string) testFeed {
	t.Helper()
	resp, body := opdsDo(t, e, "GET", path, "reader", pass, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d %s", path, resp.StatusCode, body)
	}
	if !strings.HasPrefix(body, "<") {
		t.Fatalf("GET %s: the body starts with %q", path, body[:min(len(body), 10)])
	}
	var f testFeed
	dec := xml.NewDecoder(strings.NewReader(body))
	dec.Strict = true
	if err := dec.Decode(&f); err != nil {
		t.Fatalf("GET %s: not well-formed: %v\n%s", path, err, body)
	}
	return f
}

// titles is the feed's entry titles.
func (f testFeed) titles() []string {
	var out []string
	for _, e := range f.Entries {
		out = append(out, e.Title)
	}
	return out
}

// opdsEnv is the member env with Frankenstein (pg84.epub) as the ebook of
// Cradle and Mistborn, none in Cradle 2, each in its series (Cradle #1 and
// #2, Mistborn #1), and bob's e-reader token (bob is granted the library).
type opdsEnv struct {
	*memberEnv
	bobSecret string
}

func newOPDSEnv(t *testing.T) *opdsEnv {
	t.Helper()
	m := newMemberEnv(t)
	lib, err := m.cat.GetLibrary(context.Background(), m.lib)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []string{cradleBook, mistbornBook} {
		writeMap(t, lib.Root, b+"/pg84.epub", epubposFixture(t, "pg84.epub"))
	}
	scanFixture(t, m.testEnv, lib)
	for path, series := range map[string][2]string{cradleBook: {"Cradle", "1"}, cradleTwo: {"Cradle", "2"}, mistbornBook: {"Mistborn", "1"}} {
		if err := m.cat.EditBook(context.Background(), m.lib, path, catalog.BookEdit{Set: map[string]string{
			catalog.FieldSeries: series[0], catalog.FieldSeriesIndex: series[1]}}); err != nil {
			t.Fatal(err)
		}
	}
	_, secret := mintReader(t, m.testEnv, m.bobTok, "Kobo")
	return &opdsEnv{memberEnv: m, bobSecret: secret}
}

// bookQuery is ?library=&path= for path in lib.
func bookQuery(lib int64, path string) string {
	return url.Values{"library": {strconv.FormatInt(lib, 10)}, "path": {path}}.Encode()
}

// wantOPDS401 fails unless resp is the OPDS 401: the Basic challenge, marked
// as the server's own, a text body.
func wantOPDS401(t *testing.T, name string, resp *http.Response) {
	t.Helper()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("%s = %d, want 401", name, resp.StatusCode)
		return
	}
	if got := resp.Header.Get("WWW-Authenticate"); got != `Basic realm="AudioSilo", charset="UTF-8"` {
		t.Errorf("%s: WWW-Authenticate %q", name, got)
	}
	if resp.Header.Get(headerUnauthorized) == "" {
		t.Errorf("%s: 401 without %s", name, headerUnauthorized)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
		t.Errorf("%s: Content-Type %q", name, resp.Header.Get("Content-Type"))
	}
}

// TestOPDSAuth: an e-reader token's secret as the Basic password (any
// username) is the only credential the OPDS routes take. Missing and wrong
// passwords, no username, the token's key, every other kind of token (as the
// password, a Bearer header or ?token=), a revoked token and a disabled
// account's are the 401 with the challenge; the reader token is still a 401
// on the API, and the capability and the paths are advertised.
func TestOPDSAuth(t *testing.T) {
	t.Parallel()
	b, root := newBridgeEnvCopy(t)
	ctx := context.Background()
	writeMap(t, root, cradleBook+"/pg84.epub", epubposFixture(t, "pg84.epub"))
	scanFixture(t, b.testEnv, b.lib)
	ann, annTok := newUserWithSession(t, b.testEnv, "ann", false)
	if err := b.cat.GrantWholeLibrary(ctx, ann, b.lib.ID); err != nil {
		t.Fatal(err)
	}
	readerID, secret := mintReader(t, b.testEnv, annTok, "Kobo")
	_, apiKey := b.mintAPIKey(t, annTok, "dash")
	cast, _ := b.auth.IssueToken(ctx, ann, auth.KindCast, "cast", 0)
	feed, _, err := b.auth.IssueFeedToken(ctx, ann, b.credentialID(t, annTok))
	if err != nil {
		t.Fatal(err)
	}
	ebook := "/opds/ebook?" + bookQuery(b.lib.ID, cradleBook)
	routes := []string{"/opds", "/opds/", "/opds/new", "/opds/all", "/opds/authors", "/opds/authors/books?name=Will+Wight",
		"/opds/series", "/opds/series/books?name=x", "/opds/search?q=unsouled", "/opds/search.xml", ebook,
		"/opds/cover?" + bookQuery(b.lib.ID, cradleBook)}

	// Allowed: the secret under any username, on every route (the cover is a
	// 200 or the fixture's 404, never a refusal).
	for _, user := range []string{"ann", "someone else"} {
		for _, p := range routes {
			resp, body := opdsDo(t, b.testEnv, "GET", p, user, secret, nil)
			if resp.StatusCode != http.StatusOK && !(strings.HasPrefix(p, "/opds/cover") && resp.StatusCode == http.StatusNotFound) {
				t.Errorf("GET %s as %q = %d %s", p, user, resp.StatusCode, body)
			}
		}
	}
	resp, _ := opdsDo(t, b.testEnv, "GET", "/opds/all", "ann", secret, nil)
	if ct := resp.Header.Get("Content-Type"); ct != "application/atom+xml;profile=opds-catalog;kind=acquisition;charset=utf-8" {
		t.Errorf("all: Content-Type %q", ct)
	}
	if cc, vary := resp.Header.Get("Cache-Control"), resp.Header.Values("Vary"); cc != "private, no-cache" || !slices.Contains(vary, "Authorization") {
		t.Errorf("all: Cache-Control %q, Vary %q", cc, vary)
	}
	if resp, _ := opdsDo(t, b.testEnv, "HEAD", "/opds/all", "ann", secret, nil); resp.StatusCode != http.StatusOK {
		t.Errorf("HEAD all = %d", resp.StatusCode)
	}

	// Denied: anything else, on each route.
	for _, d := range []struct{ name, user, pass string }{
		{"no credentials", "", ""},
		{"no password", "ann", ""},
		{"no username", "", secret},
		{"the secret in upper case", "ann", strings.ToUpper(secret)},
		{"a wrong secret", "ann", "0123456789abcdefghjk"},
		{"the token's key", "ann", auth.ReaderKey(secret)},
		{"a session", "ann", annTok},
		{"an API key", "ann", apiKey},
		{"a cast token", "ann", cast},
		{"a feed token", "ann", feed},
		{"a Bridge token", "ann", b.bridgeTok},
	} {
		for _, p := range routes {
			resp, _ := opdsDo(t, b.testEnv, "GET", p, d.user, d.pass, nil)
			wantOPDS401(t, d.name+" on "+p, resp)
		}
	}
	// Bearer, ?token= and a cookie are never read there.
	for name, tok := range map[string]string{"session": annTok, "API key": apiKey, "cast": cast, "feed": feed,
		"bridge": b.bridgeTok, "reader secret": secret, "reader key": auth.ReaderKey(secret)} {
		for _, p := range []string{"/opds/all", ebook} {
			resp, _ := b.do(t, "GET", p, tok, "")
			wantOPDS401(t, name+" as a Bearer token on "+p, resp)
			sep := "?"
			if strings.Contains(p, "?") {
				sep = "&"
			}
			resp, _ = b.do(t, "GET", p+sep+"token="+url.QueryEscape(tok), "", "")
			wantOPDS401(t, name+" as ?token= on "+p, resp)
			resp, _ = b.doHeaders(t, "GET", p, "", "", map[string]string{"Cookie": "token=" + tok})
			wantOPDS401(t, name+" as a cookie on "+p, resp)
		}
	}
	// The reader token is no credential on the API, as Basic or Bearer.
	for _, p := range []string{"/api/v1/me", fmt.Sprintf("/api/v1/libraries/%d/books", b.lib.ID), bookURL(b.lib.ID, "ebook", cradleBook)} {
		if resp, _ := opdsDo(t, b.testEnv, "GET", p, "ann", secret, nil); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("GET %s with the reader token as Basic = %d, want 401", p, resp.StatusCode)
		}
		for _, tok := range []string{secret, auth.ReaderKey(secret)} {
			if got := b.status(t, "GET", p, tok, ""); got != http.StatusUnauthorized {
				t.Errorf("GET %s with the reader token as Bearer = %d, want 401", p, got)
			}
		}
	}

	// A disabled account's token is refused; enabled again, it works.
	disabled, enabled := true, false
	if err := b.auth.UpdateUser(ctx, ann, auth.UserChanges{Disabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	resp, _ = opdsDo(t, b.testEnv, "GET", "/opds", "ann", secret, nil)
	wantOPDS401(t, "a disabled account", resp)
	if err := b.auth.UpdateUser(ctx, ann, auth.UserChanges{Disabled: &enabled}); err != nil {
		t.Fatal(err)
	}
	if resp, _ := opdsDo(t, b.testEnv, "GET", "/opds", "ann", secret, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("enabled again = %d", resp.StatusCode)
	}
	// A revoked token is refused.
	if got := b.status(t, "DELETE", fmt.Sprintf("/api/v1/me/reader-tokens/%d", readerID), annTok, ""); got != http.StatusNoContent {
		t.Fatalf("revoke = %d", got)
	}
	resp, _ = opdsDo(t, b.testEnv, "GET", "/opds", "ann", secret, nil)
	wantOPDS401(t, "a revoked token", resp)

	// The capability, and the catalog's path beside sync's.
	_, body := b.do(t, "GET", "/api/v1/server", "", "")
	var info struct {
		Capabilities map[string]any `json:"capabilities"`
	}
	decodeInto(t, body, &info)
	if info.Capabilities["opds"] != true {
		t.Errorf("capabilities.opds = %v", info.Capabilities["opds"])
	}
	if l, _ := readerTokenList(t, b.testEnv, annTok); l.OPDSPath != "/opds" || l.KosyncPath != "/kosync" {
		t.Errorf("reader tokens = %+v", l)
	}
	resp, body = b.do(t, "POST", "/api/v1/me/reader-tokens", annTok, `{"name":"Kindle"}`)
	var minted readerTokenMinted
	decodeInto(t, body, &minted)
	if resp.StatusCode != http.StatusCreated || minted.OPDSPath != "/opds" {
		t.Errorf("mint = %d %s", resp.StatusCode, body)
	}
}

// TestOPDSFeeds: the root's four entries (one per library only with two
// holding ebooks), the lists, their entries (only books with an ebook), the
// links between them, search and its description, and ?library= scoping (one
// out of reach is 404).
func TestOPDSFeeds(t *testing.T) {
	t.Parallel()
	o := newOPDSEnv(t)
	pass := o.bobSecret

	root := getFeed(t, o.testEnv, "/opds", pass)
	if !slices.Equal(root.titles(), []string{"Recently added", "All ebooks", "Authors", "Series"}) {
		t.Fatalf("root = %q", root.titles())
	}
	if linkOf(root.Links, "self") != "/opds" || linkOf(root.Links, "start") != "/opds" || linkOf(root.Links, "search") != "/opds/search.xml" {
		t.Errorf("root links = %+v", root.Links)
	}
	for _, want := range []string{"/opds/new", "/opds/all", "/opds/authors", "/opds/series"} {
		if !slices.ContainsFunc(root.Entries, func(e testEntry) bool { return linkOf(e.Links, "subsection") == want }) {
			t.Errorf("root has no entry for %s", want)
		}
	}

	all := getFeed(t, o.testEnv, "/opds/all", pass)
	if !slices.Equal(all.titles(), []string{"The Final Empire", "Unsouled"}) {
		t.Fatalf("all = %q (Cradle 2 has no ebook)", all.titles())
	}
	if linkOf(all.Links, "up") != "/opds" || linkOf(all.Links, "first") != "/opds/all" || linkOf(all.Links, "next") != "" {
		t.Errorf("all links = %+v", all.Links)
	}
	unsouled := all.Entries[1]
	acq := slices.IndexFunc(unsouled.Links, func(l testLink) bool { return l.Rel == "http://opds-spec.org/acquisition" })
	if acq < 0 || unsouled.Links[acq].Href != "/opds/ebook?"+bookQuery(o.lib, cradleBook) ||
		unsouled.Links[acq].Type != "application/epub+zip" || unsouled.Links[acq].Length != int64(len(epubposFixture(t, "pg84.epub"))) {
		t.Errorf("acquisition = %+v", unsouled.Links)
	}
	if unsouled.ID != "urn:audiosilo:book:"+strconv.FormatInt(o.lib, 10)+":Will%20Wight%2FCradle" ||
		!slices.Equal(unsouled.Authors, []string{"Will Wight"}) || unsouled.Updated == "" {
		t.Errorf("entry = %+v", unsouled)
	}
	if len(unsouled.Category) != 1 || unsouled.Category[0].Scheme != "https://audiosilo.app/opds/series" ||
		unsouled.Category[0].Term != "Cradle" || unsouled.Category[0].Label != "Cradle #1" {
		t.Errorf("series category = %+v", unsouled.Category)
	}
	if got := getFeed(t, o.testEnv, "/opds/new", pass).titles(); len(got) != 2 {
		t.Errorf("new = %q", got)
	}

	authors := getFeed(t, o.testEnv, "/opds/authors", pass)
	if !slices.Equal(authors.titles(), []string{"Brandon Sanderson", "Will Wight"}) || authors.Entries[1].Content != "1 ebook" {
		t.Fatalf("authors = %+v", authors.Entries)
	}
	href := linkOf(authors.Entries[1].Links, "subsection")
	if href != "/opds/authors/books?name=Will+Wight" {
		t.Fatalf("author link = %q", href)
	}
	if got := getFeed(t, o.testEnv, href, pass); !slices.Equal(got.titles(), []string{"Unsouled"}) || linkOf(got.Links, "up") != "/opds/authors" {
		t.Errorf("Will Wight's = %q %+v", got.titles(), got.Links)
	}
	series := getFeed(t, o.testEnv, "/opds/series", pass)
	if !slices.Equal(series.titles(), []string{"Cradle", "Mistborn"}) || series.Entries[0].Content != "1 ebook" {
		t.Fatalf("series = %+v (Cradle 2 has no ebook)", series.Entries)
	}
	if got := getFeed(t, o.testEnv, linkOf(series.Entries[0].Links, "subsection"), pass); !slices.Equal(got.titles(), []string{"Unsouled"}) {
		t.Errorf("Cradle's = %q", got.titles())
	}
	for _, p := range []string{"/opds/authors/books", "/opds/series/books"} {
		if resp, _ := opdsDo(t, o.testEnv, "GET", p, "bob", pass, nil); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s with no name = %d", p, resp.StatusCode)
		}
	}

	// Search: by title and by author; none for a book with no ebook.
	for q, want := range map[string][]string{"unsouled": {"Unsouled"}, "sanderson": {"The Final Empire"}, "wight": {"Unsouled"}, "zzz": nil,
		"": nil, "%21%21": nil} {
		if got := getFeed(t, o.testEnv, "/opds/search?q="+q, pass).titles(); !slices.Equal(got, want) {
			t.Errorf("search %q = %q, want %q", q, got, want)
		}
	}
	resp, body := opdsDo(t, o.testEnv, "GET", "/opds/search.xml", "bob", pass, nil)
	var desc struct {
		URL struct {
			Type     string `xml:"type,attr"`
			Template string `xml:"template,attr"`
		} `xml:"Url"`
	}
	if err := xml.Unmarshal([]byte(body), &desc); err != nil || resp.StatusCode != http.StatusOK ||
		!strings.HasPrefix(resp.Header.Get("Content-Type"), "application/opensearchdescription+xml") ||
		desc.URL.Template != "/opds/search?q={searchTerms}" {
		t.Errorf("search.xml = %d %v %s", resp.StatusCode, err, body)
	}

	// One library with ebooks: no library entries. A second makes them, each
	// the same four scoped to it.
	ctx := context.Background()
	other := copyFixtures(t, mistbornPart)
	writeMap(t, other, mistbornBook+"/pg84.epub", epubposFixture(t, "pg84.epub"))
	lib2, err := o.cat.CreateLibrary(ctx, catalog.Library{Name: "Second", Root: other})
	if err != nil {
		t.Fatal(err)
	}
	scanFixture(t, o.testEnv, lib2)
	if err := o.cat.GrantWholeLibrary(ctx, o.bob, lib2.ID); err != nil {
		t.Fatal(err)
	}
	root = getFeed(t, o.testEnv, "/opds", pass)
	id2 := strconv.FormatInt(lib2.ID, 10)
	if got := root.titles(); !slices.Equal(got, []string{"Recently added", "All ebooks", "Authors", "Series", "Copy", "Second"}) {
		t.Fatalf("root with two libraries = %q", got)
	}
	if href := linkOf(root.Entries[5].Links, "subsection"); href != "/opds?library="+id2 || root.Entries[5].Content != "1 ebook" {
		t.Fatalf("Second's entry = %+v", root.Entries[5])
	}
	scoped := getFeed(t, o.testEnv, "/opds?library="+id2, pass)
	if len(scoped.Entries) != 4 || linkOf(scoped.Entries[1].Links, "subsection") != "/opds/all?library="+id2 ||
		linkOf(scoped.Links, "up") != "/opds" || linkOf(scoped.Links, "search") != "/opds/search.xml?library="+id2 {
		t.Fatalf("Second's root = %+v %+v", scoped.Entries, scoped.Links)
	}
	if got := getFeed(t, o.testEnv, "/opds/all?library="+id2, pass); len(got.Entries) != 1 ||
		!strings.HasPrefix(got.Entries[0].ID, "urn:audiosilo:book:"+id2+":") {
		t.Errorf("Second's all = %+v", got.Entries)
	}
	if got := getFeed(t, o.testEnv, "/opds/all", pass).titles(); len(got) != 3 {
		t.Errorf("all over both = %q", got)
	}
	// Denied: a library out of reach (adam isn't granted Second), not a
	// number, unknown.
	_, adamSecret := mintReader(t, o.testEnv, o.adamTok, "Kobo")
	for _, p := range []string{"/opds?library=" + id2, "/opds/all?library=" + id2, "/opds/authors?library=" + id2,
		"/opds/all?library=x", "/opds/all?library=999"} {
		if resp, _ := opdsDo(t, o.testEnv, "GET", p, "adam", adamSecret, nil); resp.StatusCode != http.StatusNotFound {
			t.Errorf("adam %s = %d, want 404", p, resp.StatusCode)
		}
	}
	if got := getFeed(t, o.testEnv, "/opds", adamSecret).titles(); len(got) != 4 {
		t.Errorf("adam's root (one library) = %q", got)
	}
}

// TestOPDSEbook: the acquisition serves the book's EPUB as the player's ebook
// route does (Range, HEAD), saved as "<Title> - <Author>.epub"; a book with no
// ebook, a part path, a folder, an unknown book or library is 404.
func TestOPDSEbook(t *testing.T) {
	t.Parallel()
	o := newOPDSEnv(t)
	want := epubposFixture(t, "pg84.epub")
	p := "/opds/ebook?" + bookQuery(o.lib, cradleBook)
	resp, body := opdsDo(t, o.testEnv, "GET", p, "bob", o.bobSecret, nil)
	if resp.StatusCode != http.StatusOK || body != string(want) {
		t.Fatalf("ebook = %d, %d bytes", resp.StatusCode, len(body))
	}
	if ct, cd := resp.Header.Get("Content-Type"), resp.Header.Get("Content-Disposition"); ct != "application/epub+zip" ||
		cd != `attachment; filename="Unsouled - Will Wight.epub"` {
		t.Errorf("headers: %q %q", ct, cd)
	}
	resp, body = opdsDo(t, o.testEnv, "GET", p, "bob", o.bobSecret, map[string]string{"Range": "bytes=0-9"})
	if resp.StatusCode != http.StatusPartialContent || body != string(want[:10]) {
		t.Errorf("Range = %d %q", resp.StatusCode, body)
	}
	if resp, body := opdsDo(t, o.testEnv, "HEAD", p, "bob", o.bobSecret, nil); resp.StatusCode != http.StatusOK || body != "" ||
		resp.ContentLength != int64(len(want)) {
		t.Errorf("HEAD = %d %d", resp.StatusCode, resp.ContentLength)
	}
	for _, q := range []string{bookQuery(o.lib, cradleTwo), bookQuery(o.lib, cradlePart), bookQuery(o.lib, "Will Wight"),
		bookQuery(o.lib, cradleBook+"/pg84.epub"), bookQuery(o.lib, "Nobody"), bookQuery(o.lib, ""),
		bookQuery(o.other, cradleBook), bookQuery(999, cradleBook), "path=" + url.QueryEscape(cradleBook)} {
		for _, route := range []string{"/opds/ebook?", "/opds/cover?"} {
			if resp, _ := opdsDo(t, o.testEnv, "GET", route+q, "bob", o.bobSecret, nil); resp.StatusCode != http.StatusNotFound {
				t.Errorf("%s%s = %d, want 404", route, q, resp.StatusCode)
			}
		}
	}
}

// The ebook's and the cover's bytes outlive the request timeout, but their
// lookup doesn't (boundLookup): one that runs past the bound is the 503 of any
// timed-out lookup, as the catalog's plain text, on the cover (KOReader loads
// one a book) as on the ebook, never a wait with no end.
//
// The bound has run out before the lookup starts, as a lookup blocked past it
// would find it. The requests are served in process from this goroutine, so
// none reads the bound while it is set.
func TestOPDSLookupBounded(t *testing.T) {
	t.Parallel()
	o := newOPDSEnv(t)
	serve := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		r.SetBasicAuth("bob", o.bobSecret)
		w := httptest.NewRecorder()
		o.srv.Config.Handler.ServeHTTP(w, r)
		return w
	}
	q := bookQuery(o.lib, cradleBook)
	if w := serve("/opds/ebook?" + q); w.Code != http.StatusOK {
		t.Fatalf("ebook within the bound = %d %s", w.Code, w.Body)
	}
	o.api.timeoutDur = time.Nanosecond
	for _, p := range []string{"/opds/cover?" + q, "/opds/cover?size=320&" + q, "/opds/ebook?" + q} {
		w := serve(p)
		if w.Code != http.StatusServiceUnavailable || w.Body.String() != "request timed out\n" ||
			!strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
			t.Errorf("%s past the bound = %d %q (%s), want the plain 503", p, w.Code, w.Body, w.Header().Get("Content-Type"))
		}
	}
}

// TestOPDSScope: a kid's token reaches only the kid's books (feeds, counts,
// the author and series lists, search, the ebook and the cover), a grown-up
// member's their rule's, as their sessions do.
func TestOPDSScope(t *testing.T) {
	t.Parallel()
	o := newOPDSEnv(t)
	mistborn := o.collection(t, o.adamTok, "Mistborn", mistbornBook)
	_, kidTok := o.kid(t, o.adamTok, "Evie", mistborn)
	_, kidSecret := mintReader(t, o.testEnv, kidTok, "Evie's Kobo")
	cradle := o.collection(t, o.adamTok, "Cradle", cradleBook)
	ellis, ellisTok := o.grownup(t, o.adamTok, "Ellis", "collections")
	if s := o.status(t, "PATCH", memberURL(ellis.ID, ""), o.adamTok, fmt.Sprintf(`{"collection_ids":[%d]}`, cradle)); s != http.StatusOK {
		t.Fatalf("share = %d", s)
	}
	_, ellisSecret := mintReader(t, o.testEnv, ellisTok, "Ellis's Kobo")

	for _, c := range []struct {
		name, secret      string
		in, out           string // the book reached, the one not
		title, author     string
		outTitle, outName string
	}{
		{"the kid", kidSecret, mistbornBook, cradleBook, "The Final Empire", "Brandon Sanderson", "unsouled", "Will Wight"},
		{"the grown-up", ellisSecret, cradleBook, mistbornBook, "Unsouled", "Will Wight", "final", "Brandon Sanderson"},
	} {
		for _, p := range []string{"/opds/all", "/opds/new", "/opds/search?q=" + strings.Fields(c.title)[0]} {
			if got := getFeed(t, o.testEnv, p, c.secret).titles(); !slices.Equal(got, []string{c.title}) {
				t.Errorf("%s: %s = %q", c.name, p, got)
			}
		}
		if got := getFeed(t, o.testEnv, "/opds/search?q="+c.outTitle, c.secret).titles(); got != nil {
			t.Errorf("%s: search outside = %q", c.name, got)
		}
		authors := getFeed(t, o.testEnv, "/opds/authors", c.secret)
		if !slices.Equal(authors.titles(), []string{c.author}) || authors.Entries[0].Content != "1 ebook" {
			t.Errorf("%s: authors = %+v", c.name, authors.Entries)
		}
		if got := getFeed(t, o.testEnv, "/opds/authors/books?name="+url.QueryEscape(c.outName), c.secret).titles(); got != nil {
			t.Errorf("%s: an author outside = %q", c.name, got)
		}
		if got := getFeed(t, o.testEnv, "/opds/series", c.secret).titles(); len(got) != 1 {
			t.Errorf("%s: series = %q", c.name, got)
		}
		if resp, _ := opdsDo(t, o.testEnv, "GET", "/opds/ebook?"+bookQuery(o.lib, c.in), "x", c.secret, nil); resp.StatusCode != http.StatusOK {
			t.Errorf("%s: ebook inside = %d", c.name, resp.StatusCode)
		}
		for _, route := range []string{"/opds/ebook?", "/opds/cover?", "/opds/cover?size=320&"} {
			if resp, _ := opdsDo(t, o.testEnv, "GET", route+bookQuery(o.lib, c.out), "x", c.secret, nil); resp.StatusCode != http.StatusNotFound {
				t.Errorf("%s: %s outside = %d, want 404", c.name, route, resp.StatusCode)
			}
		}
		if got := getFeed(t, o.testEnv, "/opds", c.secret).titles(); len(got) != 4 {
			t.Errorf("%s: root = %q", c.name, got)
		}
	}
	// The owner losing the library takes it from the kid's catalog at once.
	if err := o.cat.RevokeShare(context.Background(), o.adam, o.adamShare); err != nil {
		t.Fatal(err)
	}
	if got := getFeed(t, o.testEnv, "/opds/all", kidSecret).titles(); got != nil {
		t.Errorf("the kid after the owner lost the library = %q", got)
	}
	if resp, _ := opdsDo(t, o.testEnv, "GET", "/opds/all?library="+strconv.FormatInt(o.lib, 10), "x", kidSecret, nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("the kid's ?library= after = %d", resp.StatusCode)
	}
}

// TestOPDSNarration: a book whose only ebook is the one made from its
// narration is listed (whatever client the request says it is), labelled, its
// title unchanged, and its EPUB served.
func TestOPDSNarration(t *testing.T) {
	t.Parallel()
	n := newNarrationEnv(t)
	_, secret := mintReader(t, n.testEnv, n.samTok, "Kobo")
	resp, body := opdsDo(t, n.testEnv, "GET", "/opds/all", "sam", secret, map[string]string{auth.ClientHeader: clientOld})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("all = %d %s", resp.StatusCode, body)
	}
	var f testFeed
	if err := xml.Unmarshal([]byte(body), &f); err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(f.Entries, func(e testEntry) bool { return strings.HasSuffix(e.ID, url.PathEscape(cradleBook)) })
	if i < 0 {
		t.Fatalf("the narration book isn't listed: %q", f.titles())
	}
	e := f.Entries[i]
	if e.Title != "Unsouled" || !strings.HasPrefix(e.Summary, "Written from the narration.") ||
		!slices.ContainsFunc(e.Category, func(c testCategory) bool {
			return c.Term == "from-the-narration" && c.Label == "From the narration"
		}) {
		t.Errorf("entry = %+v", e)
	}
	if slices.ContainsFunc(f.Entries, func(e testEntry) bool { return strings.HasSuffix(e.ID, url.PathEscape(mistbornBook)) }) {
		t.Error("Mistborn, with no ebook, is listed")
	}
	resp, body = opdsDo(t, n.testEnv, "GET", "/opds/ebook?"+bookQuery(n.lib.ID, cradleBook), "sam", secret, nil)
	if resp.StatusCode != http.StatusOK || body != string(n.epub) {
		t.Errorf("narration ebook = %d, %d bytes", resp.StatusCode, len(body))
	}
}

// opdsLibEnv is a library named name holding books, and a user's e-reader
// token granted it.
func opdsLibEnv(t *testing.T, name string, books ...catalog.Book) (*testEnv, string) {
	t.Helper()
	e := newTestEnv(t)
	ctx := context.Background()
	lib, err := e.cat.CreateLibrary(ctx, catalog.Library{Name: name, Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for i := range books {
		books[i].LibraryID = lib.ID
		if _, err := e.cat.UpsertBook(ctx, &books[i]); err != nil {
			t.Fatal(err)
		}
	}
	user, tok := newUserWithSession(t, e, "pat", false)
	if err := e.cat.GrantWholeLibrary(ctx, user, lib.ID); err != nil {
		t.Fatal(err)
	}
	_, secret := mintReader(t, e, tok, "Kobo")
	return e, secret
}

// opdsBulk is a library of n books with an ebook (and one without), each by
// its own author, and a user's e-reader token granted it.
func opdsBulk(t *testing.T, n int) (*testEnv, string) {
	t.Helper()
	books := make([]catalog.Book, n+1)
	for i := range books {
		rel := fmt.Sprintf("Book %03d", i)
		books[i] = catalog.Book{RelPath: rel, IsFolder: true, Title: rel, Author: fmt.Sprintf("Author %03d", i)}
		if i < n {
			books[i].EbookFile = catalog.EbookReading{Path: rel + "/b.epub", Sig: "1:1:b.epub", Size: 1}
		}
	}
	return opdsLibEnv(t, "Bulk", books...)
}

// TestOPDSPaging: 50 entries a page with first, previous (past the first) and
// next (until the last) links, the books and the authors alike; a bad page is
// 400.
func TestOPDSPaging(t *testing.T) {
	t.Parallel()
	e, secret := opdsBulk(t, 120)
	for _, list := range []string{"/opds/all", "/opds/authors"} {
		var seen []string
		next := list
		for page := 1; next != ""; page++ {
			f := getFeed(t, e, next, secret)
			wantPrev := ""
			switch {
			case page == 2:
				wantPrev = list
			case page > 2:
				wantPrev = fmt.Sprintf("%s?page=%d", list, page-1)
			}
			if linkOf(f.Links, "first") != list || linkOf(f.Links, "previous") != wantPrev || linkOf(f.Links, "self") != next {
				t.Errorf("%s page %d links = %+v", list, page, f.Links)
			}
			if size := []int{50, 50, 20}[min(page, 3)-1]; len(f.Entries) != size {
				t.Errorf("%s page %d has %d entries, want %d", list, page, len(f.Entries), size)
			}
			seen = append(seen, f.titles()...)
			next = linkOf(f.Links, "next")
			if next != "" && next != fmt.Sprintf("%s?page=%d", list, page+1) {
				t.Fatalf("%s page %d next = %q", list, page, next)
			}
			if page > 3 {
				t.Fatalf("%s: past the last page", list)
			}
		}
		if len(seen) != 120 || !slices.IsSorted(seen) || slices.Contains(seen, "Book 120") || slices.Contains(seen, "Author 120") {
			t.Errorf("%s: %d entries", list, len(seen))
		}
	}
	if got := getFeed(t, e, "/opds/all?page=4", secret); len(got.Entries) != 0 || linkOf(got.Links, "next") != "" {
		t.Errorf("past the end = %+v", got)
	}
	for _, p := range []string{"0", "-1", "x", "1.5", "10001"} {
		if resp, _ := opdsDo(t, e, "GET", "/opds/all?page="+p, "x", secret, nil); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("page %q = %d, want 400", p, resp.StatusCode)
		}
	}
}

// TestOPDSHostileXML: titles, names, series and descriptions with markup,
// entities, quotes, control characters, broken UTF-8 and right-to-left text
// make well-formed feeds whose text reads back as written, the control
// characters gone; the download's name has no path separator and a
// non-ASCII one rides as filename*.
func TestOPDSHostileXML(t *testing.T) {
	t.Parallel()
	title := `<b>Tom & "Jerry"</b> ]]> ` + "\u202e\u0639\u0631\u0628\u064a\x01\x1b end"
	e, secret := opdsLibEnv(t, "L <&>", catalog.Book{RelPath: "A & <B>", IsFolder: true,
		Title: title, Author: "O'Brien & <Sons>\x00", Series: "S <1> & \"2\"", SeriesIndex: 3, Language: "en\x7f",
		Description: "Line one\x02\n<p>two</p> & \xff", Published: "1999-05",
		EbookFile: catalog.EbookReading{Path: "A & <B>/b.epub", Sig: "1:1:b.epub", Size: 1}})
	for _, p := range []string{"/opds/all", "/opds/new", "/opds/authors", "/opds/series", "/opds/search?q=jerry",
		"/opds/series/books?name=" + url.QueryEscape("S <1> & \"2\""), "/opds/authors/books?name=" + url.QueryEscape("O'Brien & <Sons>\x00"),
		"/opds/series/books?name=" + url.QueryEscape("'\x00"),
		"/opds/search.xml", "/opds/search?q=" + url.QueryEscape("<&>\x01")} {
		resp, body := opdsDo(t, e, "GET", p, "x", secret, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s = %d %s", p, resp.StatusCode, body)
		}
		dec := xml.NewDecoder(strings.NewReader(body))
		dec.Strict = true
		for {
			if _, err := dec.Token(); err != nil {
				if !errors.Is(err, io.EOF) {
					t.Errorf("%s: not well-formed: %v\n%s", p, err, body)
				}
				break
			}
		}
		if strings.ContainsAny(body, "\x00\x01\x02\x1b\x7f") {
			t.Errorf("%s: a control character survived", p)
		}
	}
	f := getFeed(t, e, "/opds/all", secret)
	if len(f.Entries) != 1 {
		t.Fatalf("all = %+v", f.Entries)
	}
	got := f.Entries[0]
	if got.Title != `<b>Tom & "Jerry"</b> ]]> `+"\u202e\u0639\u0631\u0628\u064a   end" ||
		!slices.Equal(got.Authors, []string{"O'Brien", "<Sons>"}) || got.Language != "en" || got.Issued != "1999" ||
		got.Summary != "Line one \n<p>two</p> & �" || len(got.Category) != 1 || got.Category[0].Label != `S <1> & "2" #3` {
		t.Errorf("entry = %+v", got)
	}

	// The download's name.
	h := http.Header{}
	setOPDSAttachment(h, &catalog.Book{Title: `AC/DC: \Live\`, Author: "Bón Scott"})
	if cd := h.Get("Content-Disposition"); !strings.Contains(cd, `filename="AC-DC: -Live- - B_n Scott.epub"`) ||
		!strings.Contains(cd, "filename*=UTF-8''AC-DC%3A%20-Live-%20-%20B%C3%B3n%20Scott.epub") {
		t.Errorf("Content-Disposition = %q", cd)
	}
	h = http.Header{}
	setOPDSAttachment(h, &catalog.Book{Title: "   ", Author: ""})
	if cd := h.Get("Content-Disposition"); cd != `attachment; filename="ebook.epub"` {
		t.Errorf("no title: %q", cd)
	}
}
