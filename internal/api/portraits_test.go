package api

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-meta/pkg/model"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/meta"
	"github.com/kodestar/audiosilo-server/internal/names"
)

// portraitURL is a portrait URL of style for slug at version v, as the catalogue
// states one.
func portraitURL(style, slug, v string) string {
	return "https://" + meta.PortraitHost + "/people/" + style + "/" + slug + ".webp?v=" + v
}

// flatOnly is a person with the flat portrait url alone.
func flatOnly(url string) catalog.PersonFacts {
	return catalog.PersonFacts{Portraits: model.PersonPortraits{Flat: url}}
}

// portraitEnv is a metadata-on env with three books in one library, "Andy
// Weir/Project Hail Mary" (Andy Weir, read by Ray Porter), "Hidden/Secret"
// (Secret Person) and "Ray Porter/Memoir" (by another Ray Porter, an author, read
// by nobody), each name linked in its role to its person with a flat portrait
// (Andy Weir's painted too, and a description; Ray Porter as a narrator alone), and a user granted
// the Andy Weir folder alone.
// fetches counts the portrait fetches (served locally as a small JPEG).
type portraitEnv struct {
	*testEnv
	lib      int64
	adminTok string
	kidTok   string
	fetches  atomic.Int32
	fetched  atomic.Value // the last URL fetched
}

func newPortraitEnv(t *testing.T, enabled bool) *portraitEnv {
	t.Helper()
	ctx := context.Background()
	e := &portraitEnv{testEnv: newMetaEnvMock(t, enabled, &mockMetaserve{})}
	lib, err := e.cat.CreateLibrary(ctx, catalog.Library{Name: "Main", Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	e.lib = lib.ID
	for _, b := range []catalog.Book{
		{RelPath: "Andy Weir/Project Hail Mary", Title: "Project Hail Mary", Author: "Andy Weir", Narrator: "Ray Porter"},
		{RelPath: "Hidden/Secret", Title: "Secret", Author: "Secret Person"},
		{RelPath: "Ray Porter/Memoir", Title: "Memoir", Author: "Ray Porter"},
	} {
		b.LibraryID, b.AddedAt = lib.ID, "2020-01-01"
		if _, err := e.cat.UpsertBook(ctx, &b); err != nil {
			t.Fatal(err)
		}
	}
	links := map[catalog.LinkKey]catalog.PersonLink{}
	people := map[string]catalog.PersonFacts{}
	for _, l := range []struct{ name, role, id string }{
		{"Andy Weir", catalog.RoleAuthor, "andy-weir"},
		{"Ray Porter", catalog.RoleNarrator, "ray-porter"},
		{"Secret Person", catalog.RoleAuthor, "secret-person"},
	} {
		links[catalog.LinkKey{Name: names.MatchKey(l.name), Role: l.role}] = catalog.PersonLink{PersonID: l.id, Books: 1}
		people[l.id] = flatOnly(portraitURL("flat", l.id, "0000000a"))
	}
	people["andy-weir"] = catalog.PersonFacts{Description: "An American novelist.",
		Portraits: model.PersonPortraits{Flat: portraitURL("flat", "andy-weir", "0000000a"),
			Painted: portraitURL("painted", "andy-weir", "0000000b")}}
	if err := e.cat.PutPeople(ctx, people, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cat.SetPersonLinks(ctx, links); err != nil {
		t.Fatal(err)
	}
	e.adminTok = adminSession(t, e.testEnv)
	kidID, kidTok := newUserWithSession(t, e.testEnv, "kid", false)
	share, err := e.cat.CreateShare(ctx, catalog.Share{Name: "Weir only"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.cat.AddSharePath(ctx, share.ID, catalog.PathRule{LibraryID: lib.ID, Path: "Andy Weir"}); err != nil {
		t.Fatal(err)
	}
	if err := e.cat.GrantShare(ctx, kidID, share.ID); err != nil {
		t.Fatal(err)
	}
	e.kidTok = kidTok

	small := testImage(t, 40, 40, false)
	e.api.fetchPortrait = func(_ context.Context, url, _ string, _ int64) ([]byte, error) {
		e.fetches.Add(1)
		e.fetched.Store(url)
		return small, nil
	}
	return e
}

func TestPersonPortraitsListsTheCallersNames(t *testing.T) {
	t.Parallel()
	e := newPortraitEnv(t, true)

	// Allowed: the admin sees every linked name, with versions, never a URL.
	resp, body := e.do(t, "GET", "/api/v1/people/portraits", e.adminTok, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("portraits = %d %s", resp.StatusCode, body)
	}
	for _, want := range []string{`"name":"Andy Weir","role":"author","person_id":"andy-weir","portraits":{"flat":"0000000a","painted":"0000000b"}`,
		`"name":"Ray Porter","role":"narrator"`, `"name":"Secret Person","role":"author"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("portraits missing %s: %s", want, body)
		}
	}
	// A name has a portrait only in the role it was linked in: the narrator's
	// face is not the author Ray Porter's.
	if n := strings.Count(body, `"name":"Ray Porter"`); n != 1 || strings.Contains(body, `"name":"Ray Porter","role":"author"`) {
		t.Fatalf("Ray Porter is listed as an author: %s", body)
	}
	if strings.Contains(body, "fanart") || strings.Contains(body, "https:") {
		t.Fatalf("a portrait URL reached the client: %s", body)
	}

	// Denied: a name only in a book outside the caller's grant isn't listed.
	_, body = e.do(t, "GET", "/api/v1/people/portraits", e.kidTok, "")
	if !strings.Contains(body, `"Andy Weir"`) || !strings.Contains(body, `"Ray Porter"`) || strings.Contains(body, "Secret") {
		t.Fatalf("a scoped caller's portraits = %s, want Andy Weir and Ray Porter alone", body)
	}
}

func TestPersonPortraitsETag(t *testing.T) {
	t.Parallel()
	e := newPortraitEnv(t, true)
	resp, _ := e.do(t, "GET", "/api/v1/people/portraits", e.adminTok, "")
	etag := resp.Header.Get("ETag")
	if !strings.HasPrefix(etag, `"people-`) {
		t.Fatalf("ETag = %q", etag)
	}
	// The server-wide content generation is hashed in, never spelled out.
	if gen, _ := e.cat.ContentGeneration(); strings.Contains(etag, "-"+strconv.FormatUint(gen, 10)+"-") {
		t.Fatalf("ETag %q spells out the content generation %d", etag, gen)
	}
	match := map[string]string{"If-None-Match": etag}
	if resp, _ := e.doHeaders(t, "GET", "/api/v1/people/portraits", e.adminTok, "", match); resp.StatusCode != http.StatusNotModified {
		t.Fatalf("a matching ETag = %d, want 304", resp.StatusCode)
	}
	// Each coding is a representation of its own, with an ETag of its own.
	gz, _ := e.doHeaders(t, "GET", "/api/v1/people/portraits", e.adminTok, "", map[string]string{"Accept-Encoding": "gzip"})
	plain, _ := e.doHeaders(t, "GET", "/api/v1/people/portraits", e.adminTok, "", map[string]string{"Accept-Encoding": "identity"})
	if g, p := gz.Header.Get("ETag"), plain.Header.Get("ETag"); g == p || !strings.HasSuffix(g, `-gz"`) {
		t.Fatalf("gzip ETag %q, identity ETag %q: want one of each", g, p)
	}
	// Another caller's scope is another answer.
	if resp, _ := e.doHeaders(t, "GET", "/api/v1/people/portraits", e.kidTok, "", match); resp.StatusCode != http.StatusOK {
		t.Fatalf("another caller with the admin's ETag = %d, want 200", resp.StatusCode)
	}
	// A changed portrait moves it.
	if err := e.cat.PutPeople(context.Background(), map[string]catalog.PersonFacts{
		"ray-porter": flatOnly(portraitURL("flat", "ray-porter", "0000000c"))}, time.Now()); err != nil {
		t.Fatal(err)
	}
	resp, body := e.doHeaders(t, "GET", "/api/v1/people/portraits", e.adminTok, "", match)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "0000000c") {
		t.Fatalf("after a portrait changed = %d %s, want the new version", resp.StatusCode, body)
	}
}

func TestPersonPortraitsMetadataOff(t *testing.T) {
	t.Parallel()
	e := newPortraitEnv(t, false)
	if resp, _ := e.do(t, "GET", "/api/v1/people/portraits", e.adminTok, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("portraits with metadata off = %d, want 404", resp.StatusCode)
	}
	if resp, _ := e.do(t, "GET", "/api/v1/meta/portrait?person=andy-weir&style=flat", e.adminTok, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("a portrait with metadata off = %d, want 404", resp.StatusCode)
	}
	if resp, _ := e.do(t, "GET", profilePath("Andy Weir", "author"), e.adminTok, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("a profile with metadata off = %d, want 404", resp.StatusCode)
	}
	_, si := e.do(t, "GET", "/api/v1/server", e.adminTok, "")
	for _, flag := range []string{"person_portraits", "person_descriptions"} {
		if !strings.Contains(si, `"`+flag+`":false`) {
			t.Fatalf("%s must be false (not absent) with metadata off: %s", flag, si)
		}
	}
	if e.fetches.Load() != 0 {
		t.Fatal("a portrait was fetched with metadata off")
	}
}

func TestMetaPortraitServesAStoredPortrait(t *testing.T) {
	t.Parallel()
	e := newPortraitEnv(t, true)
	path := "/api/v1/meta/portrait?person=andy-weir&style=painted&size=160&v=0000000b"

	// Allowed: media auth, the token in the query as an <img> sends it.
	resp, body := e.do(t, "GET", path+"&token="+e.adminTok, "", "")
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/jpeg" {
		t.Fatalf("portrait = %d %q %.80s", resp.StatusCode, resp.Header.Get("Content-Type"), body)
	}
	if got := e.fetched.Load(); got != portraitURL("painted", "andy-weir", "0000000b") {
		t.Fatalf("fetched %v, want the stored painted URL", got)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != coverCache {
		t.Fatalf("Cache-Control = %q", cc)
	}
	etag := resp.Header.Get("ETag")
	if !strings.HasPrefix(etag, `"portrait-160-`) || !strings.HasSuffix(etag, `-0000000b"`) {
		t.Fatalf("ETag = %q", etag)
	}
	// A matching ETag is a 304 without a fetch, and a second ask is cached.
	if resp, _ := e.doHeaders(t, "GET", path, e.adminTok, "", map[string]string{"If-None-Match": etag}); resp.StatusCode != http.StatusNotModified {
		t.Fatalf("a matching ETag = %d, want 304", resp.StatusCode)
	}
	if resp, _ := e.do(t, "GET", path, e.kidTok, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("second ask = %d", resp.StatusCode)
	}
	if n := e.fetches.Load(); n != 1 {
		t.Fatalf("fetched %d times, want 1", n)
	}
	if resp, _ := e.do(t, "GET", path, "", ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token = %d, want 401", resp.StatusCode)
	}
}

func TestMetaPortraitRefusesWithoutFetching(t *testing.T) {
	t.Parallel()
	e := newPortraitEnv(t, true)
	ctx := context.Background()
	// A stored row the job would never write: off the host, another style's
	// URL under flat, a URL that isn't a portrait's shape; and a person whose
	// row no name links to.
	if err := e.cat.PutPeople(ctx, map[string]catalog.PersonFacts{
		"off-host":    flatOnly("https://evil.example/people/flat/off-host.webp?v=0000000a"),
		"other-style": flatOnly(portraitURL("painted", "other-style", "0000000a")),
		"no-version":  flatOnly("https://assets.fanart.tv/people/flat/no-version.webp"),
		"unlinked":    flatOnly(portraitURL("flat", "unlinked", "0000000a")),
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	links, _ := e.cat.PersonLinks(ctx)
	for _, id := range []string{"off-host", "other-style", "no-version"} {
		links[catalog.LinkKey{Name: names.MatchKey(id), Role: catalog.RoleAuthor}] = catalog.PersonLink{PersonID: id, Books: 1}
	}
	if _, err := e.cat.SetPersonLinks(ctx, links); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		query string
		code  int
	}{
		{"person=nobody&style=flat", http.StatusNotFound},         // unlisted person
		{"person=unlinked&style=flat", http.StatusNotFound},       // a row no name links to
		{"person=andy-weir&style=photo", http.StatusNotFound},     // not a style
		{"person=ray-porter&style=engraved", http.StatusNotFound}, // no portrait in that style
		{"person=off-host&style=flat", http.StatusNotFound},       // wrong host
		{"person=other-style&style=flat", http.StatusNotFound},    // another style's image
		{"person=no-version&style=flat", http.StatusNotFound},     // not the URL shape
		{"person=andy-weir&style=flat&size=200", http.StatusBadRequest},
		{"style=flat", http.StatusBadRequest},
		{"person=andy%0Aweir&style=flat", http.StatusBadRequest},
	} {
		if resp, body := e.do(t, "GET", "/api/v1/meta/portrait?"+c.query, e.adminTok, ""); resp.StatusCode != c.code {
			t.Errorf("%s = %d %s, want %d", c.query, resp.StatusCode, body, c.code)
		}
	}
	if n := e.fetches.Load(); n != 0 {
		t.Fatalf("%d portraits were fetched for refused requests (last %v)", n, e.fetched.Load())
	}
}

// profilePath is GET /people/profile for name in role.
func profilePath(name, role string) string {
	return "/api/v1/people/profile?" + url.Values{"name": {name}, "role": {role}}.Encode()
}

func TestPersonProfile(t *testing.T) {
	t.Parallel()
	e := newPortraitEnv(t, true)
	ctx := context.Background()
	// Ray Porter with only a description, Nobody Known (a book of the admin's)
	// linked to a person with neither.
	if _, err := e.cat.UpsertBook(ctx, &catalog.Book{LibraryID: e.lib, RelPath: "Nobody/Book", Title: "Book",
		Author: "Nobody Known & Zoë Doe", AddedAt: "2020-01-01"}); err != nil {
		t.Fatal(err)
	}
	if err := e.cat.PutPeople(ctx, map[string]catalog.PersonFacts{"ray-porter": {Description: "An American narrator."},
		"nobody": {}, "zoe-doe": flatOnly(portraitURL("flat", "zoe-doe", "0000000d"))}, time.Now()); err != nil {
		t.Fatal(err)
	}
	links, err := e.cat.PersonLinks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	links[catalog.LinkKey{Name: names.MatchKey("Nobody Known"), Role: catalog.RoleAuthor}] = catalog.PersonLink{PersonID: "nobody", Books: 1}
	links[catalog.LinkKey{Name: names.MatchKey("Zoe Doe"), Role: catalog.RoleAuthor}] = catalog.PersonLink{PersonID: "zoe-doe", Books: 1}
	if _, err := e.cat.SetPersonLinks(ctx, links); err != nil {
		t.Fatal(err)
	}

	const (
		andy = `{"person_id":"andy-weir","name":"Andy Weir","role":"author","description":"An American novelist.","portraits":{"flat":"0000000a","painted":"0000000b"}}`
		ray  = `{"person_id":"ray-porter","name":"Ray Porter","role":"narrator","description":"An American narrator."}`
	)
	for _, c := range []struct {
		who, tok, name, role string
		code                 int
		want                 string // the whole body of a 200
	}{
		{"admin", e.adminTok, "Andy Weir", "author", 200, andy},
		{"admin", e.adminTok, "Ray Porter", "narrator", 200, ray},
		{"admin", e.adminTok, "Secret Person", "author", 200, `{"person_id":"secret-person","name":"Secret Person","role":"author","portraits":{"flat":"0000000a"}}`},
		// Another spelling, and one name of a co-credit, as the books spell it.
		{"admin", e.adminTok, " ANDY  weir", "author", 200, andy},
		{"admin", e.adminTok, "zoe doe", "author", 200, `{"person_id":"zoe-doe","name":"Zoë Doe","role":"author","portraits":{"flat":"0000000d"}}`},
		// Allowed within a grant, denied outside it.
		{"scoped", e.kidTok, "Andy Weir", "author", 200, andy},
		{"scoped", e.kidTok, "Ray Porter", "narrator", 200, ray},
		{"scoped", e.kidTok, "Secret Person", "author", 404, ""},
		// A role the name isn't linked in, or isn't credited in.
		{"admin", e.adminTok, "Ray Porter", "author", 404, ""},
		{"admin", e.adminTok, "Andy Weir", "narrator", 404, ""},
		{"admin", e.adminTok, "Nobody Known", "author", 404, ""}, // neither text nor portrait
		{"admin", e.adminTok, "Not Here", "author", 404, ""},
		{"admin", e.adminTok, "!?", "author", 404, ""},
		{"admin", e.adminTok, "  ", "author", 400, ""},
		{"admin", e.adminTok, "Andy Weir", "", 400, ""},
		{"admin", e.adminTok, "Andy Weir", "editor", 400, ""},
		{"nobody", "", "Andy Weir", "author", 401, ""},
	} {
		resp, body := e.do(t, "GET", profilePath(c.name, c.role), c.tok, "")
		if resp.StatusCode != c.code || (c.code == 200 && strings.TrimSpace(body) != c.want) {
			t.Errorf("%s: %q as %q = %d %s, want %d %s", c.who, c.name, c.role, resp.StatusCode, body, c.code, c.want)
		}
		if etag := resp.Header.Get("ETag"); (etag != "") != (c.code == 200) {
			t.Errorf("%s: %q as %q = %d with ETag %q", c.who, c.name, c.role, resp.StatusCode, etag)
		}
	}

	// Outside the grant and unknown to the catalogue read the same.
	_, hidden := e.do(t, "GET", profilePath("Secret Person", "author"), e.kidTok, "")
	if _, unknown := e.do(t, "GET", profilePath("Not Here", "author"), e.kidTok, ""); hidden != unknown {
		t.Fatalf("a hidden name answers %s, an unknown one %s", hidden, unknown)
	}

	// A person with only a description is no portrait to list.
	if _, body := e.do(t, "GET", "/api/v1/people/portraits", e.adminTok, ""); strings.Contains(body, "Ray Porter") ||
		strings.Contains(body, "description") || !strings.Contains(body, "Andy Weir") {
		t.Fatalf("portraits = %s, want no Ray Porter and no text", body)
	}
}

// The profile revalidates as the portraits' list does: a changed description is a
// new answer, and one caller's or name's ETag says nothing of another's.
func TestPersonProfileETag(t *testing.T) {
	t.Parallel()
	e := newPortraitEnv(t, true)
	path := profilePath("Andy Weir", "author")
	resp, _ := e.do(t, "GET", path, e.adminTok, "")
	match := map[string]string{"If-None-Match": resp.Header.Get("ETag")}
	if cc := resp.Header.Get("Cache-Control"); cc != "private, no-cache" {
		t.Fatalf("Cache-Control = %q", cc)
	}
	if resp, _ := e.doHeaders(t, "GET", path, e.adminTok, "", match); resp.StatusCode != http.StatusNotModified {
		t.Fatalf("a matching ETag = %d, want 304", resp.StatusCode)
	}
	if resp, _ := e.doHeaders(t, "GET", path, e.kidTok, "", match); resp.StatusCode != http.StatusOK {
		t.Fatalf("another caller with the admin's ETag = %d, want 200", resp.StatusCode)
	}
	if resp, _ := e.doHeaders(t, "GET", profilePath("Secret Person", "author"), e.adminTok, "", match); resp.StatusCode != http.StatusOK {
		t.Fatalf("another name with this one's ETag = %d, want 200", resp.StatusCode)
	}
	if resp, _ := e.doHeaders(t, "GET", profilePath("Not Here", "author"), e.adminTok, "", map[string]string{"If-None-Match": "*"}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("no such person with If-None-Match: * = %d, want 404", resp.StatusCode)
	}
	if err := e.cat.PutPeople(context.Background(), map[string]catalog.PersonFacts{"andy-weir": {Description: "Rewritten."}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if resp, body := e.doHeaders(t, "GET", path, e.adminTok, "", match); resp.StatusCode != http.StatusOK || !strings.Contains(body, "Rewritten.") {
		t.Fatalf("after the description changed = %d %s, want the new one", resp.StatusCode, body)
	}
}
