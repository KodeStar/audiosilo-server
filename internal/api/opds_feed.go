package api

import (
	"bytes"
	"encoding/xml"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/names"
	"github.com/kodestar/audiosilo-server/internal/textclean"
)

// The OPDS 1.2 documents (handlers_opds.go): Atom feeds and the OpenSearch
// description, built with encoding/xml so every value is escaped, after
// textclean (control characters become spaces, broken UTF-8 U+FFFD; anything
// else XML 1.0 can't hold encoding/xml writes as U+FFFD). Hrefs are absolute
// paths, which a reader app resolves against the catalog's address.

// The feed kinds (the profile's kind=) and their Content-Types.
const (
	opdsNavigation  = "navigation"
	opdsAcquisition = "acquisition"
	// opdsSearchType is the OpenSearch description's type.
	opdsSearchType = "application/opensearchdescription+xml"
	// opdsEbookType is an acquisition link's type.
	opdsEbookType = "application/epub+zip"
	// opdsSeriesScheme names a series category.
	opdsSeriesScheme = "https://audiosilo.app/opds/series"
	// opdsNarrationTerm is the category of an EPUB made from the narration.
	opdsNarrationTerm = "from-the-narration"
	// opdsNarrationNote starts such a book's summary.
	opdsNarrationNote = "Written from the narration."
)

// Bounds of the text an entry carries.
const (
	opdsLineMax    = 1024
	opdsSummaryMax = 4096
)

// opdsFeedType is the Content-Type of a feed of kind.
func opdsFeedType(kind string) string {
	return "application/atom+xml;profile=opds-catalog;kind=" + kind
}

type atomFeed struct {
	XMLName   xml.Name    `xml:"feed"`
	Xmlns     string      `xml:"xmlns,attr"`
	XmlnsDC   string      `xml:"xmlns:dc,attr"`
	XmlnsOPDS string      `xml:"xmlns:opds,attr"`
	ID        string      `xml:"id"`
	Title     string      `xml:"title"`
	Updated   string      `xml:"updated"`
	Author    atomPerson  `xml:"author"`
	Links     []atomLink  `xml:"link"`
	Entries   []atomEntry `xml:"entry"`
}

type atomPerson struct {
	Name string `xml:"name"`
}

type atomLink struct {
	Rel    string `xml:"rel,attr"`
	Href   string `xml:"href,attr"`
	Type   string `xml:"type,attr,omitempty"`
	Title  string `xml:"title,attr,omitempty"`
	Length int64  `xml:"length,attr,omitempty"`
}

type atomText struct {
	Type string `xml:"type,attr"`
	Text string `xml:",chardata"`
}

type atomCategory struct {
	Scheme string `xml:"scheme,attr,omitempty"`
	Term   string `xml:"term,attr"`
	Label  string `xml:"label,attr,omitempty"`
}

type atomEntry struct {
	Title      string         `xml:"title"`
	ID         string         `xml:"id"`
	Updated    string         `xml:"updated"`
	Authors    []atomPerson   `xml:"author"`
	Language   string         `xml:"dc:language,omitempty"`
	Issued     string         `xml:"dc:issued,omitempty"`
	Categories []atomCategory `xml:"category"`
	Summary    *atomText      `xml:"summary"`
	Content    *atomText      `xml:"content"`
	Links      []atomLink     `xml:"link"`
}

// opdsFeed is a feed being built: its kind, self href and links.
type opdsFeed struct {
	kind  string
	feed  atomFeed
	query url.Values // the feed's own query (library, name, q), without page
}

// newOPDSFeed starts a feed of kind at path (with query, the library scope and
// the list's own parameters) titled title: its self, start, up (when up isn't
// "") and search links.
func newOPDSFeed(kind, id, title, path string, query url.Values, up string, now time.Time) *opdsFeed {
	f := &opdsFeed{kind: kind, query: query}
	f.feed = atomFeed{Xmlns: "http://www.w3.org/2005/Atom", XmlnsDC: "http://purl.org/dc/terms/",
		XmlnsOPDS: "http://opds-spec.org/2010/catalog", ID: id, Title: opdsLine(title),
		Updated: now.UTC().Format(time.RFC3339), Author: atomPerson{Name: "AudioSilo"}}
	f.link("self", opdsHref(path, query, 0), opdsFeedType(kind))
	scoped := opdsLibraryQuery(query)
	f.link("start", opdsHref(opdsPath, scoped, 0), opdsFeedType(opdsNavigation))
	if up != "" {
		f.link("up", up, opdsFeedType(opdsNavigation))
	}
	f.link("search", opdsHref(opdsPath+"/search.xml", scoped, 0), opdsSearchType)
	// The templated Atom search too: an app that reads no OpenSearch
	// description (KOReader takes either) fills {searchTerms} in itself.
	f.link("search", opdsSearchTemplate(scoped), opdsFeedType(opdsAcquisition))
	return f
}

func (f *opdsFeed) link(rel, href, typ string) {
	f.feed.Links = append(f.feed.Links, atomLink{Rel: rel, Href: href, Type: typ})
}

// paged adds the paging links of page (1-based) of path: first, previous
// (past page 1) and next (when more follow); self names the page itself.
func (f *opdsFeed) paged(path string, page int, more bool) {
	typ := opdsFeedType(f.kind)
	for i := range f.feed.Links {
		if f.feed.Links[i].Rel == "self" {
			f.feed.Links[i].Href = opdsHref(path, f.query, page)
		}
	}
	f.link("first", opdsHref(path, f.query, 1), typ)
	if page > 1 {
		f.link("previous", opdsHref(path, f.query, page-1), typ)
	}
	if more {
		f.link("next", opdsHref(path, f.query, page+1), typ)
	}
}

// nav adds a navigation entry: a subsection of kind at href.
func (f *opdsFeed) nav(id, title, content, href, kind string) {
	f.feed.Entries = append(f.feed.Entries, atomEntry{Title: opdsLine(title), ID: id, Updated: f.feed.Updated,
		Content: &atomText{Type: "text", Text: opdsLine(content)},
		Links:   []atomLink{{Rel: "subsection", Href: href, Type: opdsFeedType(kind)}}})
}

// write sends the feed: the XML declaration first (a reader app tells Atom
// from JSON by the first byte, '<'), private and revalidated, varying with
// the credential.
func (f *opdsFeed) write(w http.ResponseWriter) {
	writeOPDSXML(w, opdsFeedType(f.kind)+";charset=utf-8", f.feed)
}

// writeOPDSXML encodes v as the answer, typed typ.
func writeOPDSXML(w http.ResponseWriter, typ string, v any) {
	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	if err := xml.NewEncoder(&buf).Encode(v); err != nil {
		writePlain(w, http.StatusInternalServerError, "could not write the feed")
		return
	}
	h := w.Header()
	h.Set("Content-Type", typ)
	h.Set("Cache-Control", "private, no-cache")
	h.Add("Vary", "Authorization")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

// opdsHref is path with query and, from 2 on, page (page 1 is the bare
// list; 0 adds no page).
func opdsHref(path string, query url.Values, page int) string {
	q := url.Values{}
	for k, v := range query {
		q[k] = v
	}
	if page > 1 {
		q.Set("page", strconv.Itoa(page))
	}
	if len(q) == 0 {
		return path
	}
	return path + "?" + q.Encode()
}

// opdsLibraryQuery is query's library scope alone.
func opdsLibraryQuery(query url.Values) url.Values {
	if lib := query.Get("library"); lib != "" {
		return url.Values{"library": {lib}}
	}
	return url.Values{}
}

// opdsSearchTemplate is the search's URL template for the scope (the
// OpenSearch description's and the templated search link's): {searchTerms}
// stays literal.
func opdsSearchTemplate(scoped url.Values) string {
	href := opdsHref(opdsPath+"/search", scoped, 0)
	if len(scoped) > 0 {
		return href + "&q={searchTerms}"
	}
	return href + "?q={searchTerms}"
}

// openSearch is the OpenSearch 1.1 description of the catalog's search.
type openSearch struct {
	XMLName        xml.Name      `xml:"OpenSearchDescription"`
	Xmlns          string        `xml:"xmlns,attr"`
	ShortName      string        `xml:"ShortName"`
	Description    string        `xml:"Description"`
	InputEncoding  string        `xml:"InputEncoding"`
	OutputEncoding string        `xml:"OutputEncoding"`
	URL            openSearchURL `xml:"Url"`
}

type openSearchURL struct {
	Type     string `xml:"type,attr"`
	Template string `xml:"template,attr"`
}

// opdsLine is free text on one line, bounded (textclean.Line).
func opdsLine(s string) string { return textclean.Line(s, opdsLineMax) }

// opdsBookID is a book's entry id: its library and path, never its index id.
func opdsBookID(b *catalog.Book) string {
	return "urn:audiosilo:book:" + strconv.FormatInt(b.LibraryID, 10) + ":" + url.PathEscape(b.RelPath)
}

// opdsBookQuery is the library and path addressing b (its ebook and cover).
func opdsBookQuery(b *catalog.Book) url.Values {
	return url.Values{"library": {strconv.FormatInt(b.LibraryID, 10)}, "path": {b.RelPath}}
}

// opdsBookEntry is b as an acquisition entry: title, each author, when it
// last changed, its year and language when known, its series (with its
// position in each) and, for an EPUB made from the narration, that label,
// the summary, its cover and thumbnail, and the EPUB itself.
func opdsBookEntry(b *catalog.Book, now time.Time) atomEntry {
	title := opdsLine(b.Title)
	if title == "" {
		title = opdsLine(b.RelPath)
	}
	e := atomEntry{Title: title, ID: opdsBookID(b), Updated: opdsUpdated(b, now),
		Language: opdsLine(b.Language), Issued: opdsYear(b.Published)}
	for _, n := range names.Split(b.Author) {
		if n = opdsLine(n); n != "" {
			e.Authors = append(e.Authors, atomPerson{Name: n})
		}
	}
	for _, s := range b.AllSeries() {
		name := opdsLine(s.Name)
		if name == "" {
			continue
		}
		label := name
		if pos := catalog.FormatSeriesRange(s.Position, s.PositionEnd); pos != "" {
			label += " #" + pos
		}
		e.Categories = append(e.Categories, atomCategory{Scheme: opdsSeriesScheme, Term: name, Label: label})
	}
	summary := strings.TrimSpace(textclean.Clean(b.Description, opdsSummaryMax, true))
	if b.Ebook.Narration() {
		e.Categories = append(e.Categories, atomCategory{Term: opdsNarrationTerm, Label: "From the narration"})
		summary = strings.TrimSpace(opdsNarrationNote + " " + summary)
	}
	if summary != "" {
		e.Summary = &atomText{Type: "text", Text: summary}
	}
	q := opdsBookQuery(b)
	if opdsHasCover(b) {
		e.Links = append(e.Links, atomLink{Rel: "http://opds-spec.org/image", Href: opdsHref(opdsPath+"/cover", q, 0), Type: "image/jpeg"})
		thumb := opdsBookQuery(b)
		thumb.Set("size", strconv.Itoa(defaultThumbSize))
		e.Links = append(e.Links, atomLink{Rel: "http://opds-spec.org/image/thumbnail", Href: opdsHref(opdsPath+"/cover", thumb, 0), Type: "image/jpeg"})
	}
	acq := atomLink{Rel: "http://opds-spec.org/acquisition", Href: opdsHref(opdsPath+"/ebook", q, 0), Type: opdsEbookType}
	if b.Ebook != nil {
		acq.Length = b.Ebook.Size
	}
	e.Links = append(e.Links, acq)
	return e
}

// opdsHasCover reports whether b may have a cover: art the index knows of
// (its cover version), or a scan that hasn't said it has none.
func opdsHasCover(b *catalog.Book) bool {
	return b.CoverVersion != "" || b.HasCover == nil || *b.HasCover
}

// opdsUpdated is when b last changed: its files' newest modification, else
// when it was added, else now.
func opdsUpdated(b *catalog.Book, now time.Time) string {
	if b.MTime > 0 {
		return time.Unix(b.MTime, 0).UTC().Format(time.RFC3339)
	}
	if t, err := time.Parse(time.RFC3339, b.AddedAt); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	return now.UTC().Format(time.RFC3339)
}

// opdsYear is a published date's year (YYYY[-MM[-DD]]), "" when it has none.
func opdsYear(published string) string {
	if len(published) < 4 {
		return ""
	}
	for _, c := range published[:4] {
		if c < '0' || c > '9' {
			return ""
		}
	}
	return published[:4]
}

// opdsFileName is the name a downloaded ebook is saved as: "<Title> -
// <Author>.epub" (the title alone without an author), on one line, with no
// path separator.
func opdsFileName(b *catalog.Book) string {
	name := opdsLine(b.Title)
	if name == "" {
		name = "ebook"
	}
	if author := opdsLine(b.Author); author != "" {
		name += " - " + author
	}
	name = strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' {
			return '-'
		}
		return r
	}, textclean.Line(name, 200))
	return name + ".epub"
}
