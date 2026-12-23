package meta

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/kodestar/audiosilo-meta/pkg/model"
	"github.com/kodestar/audiosilo-meta/pkg/query/querytest"

	"github.com/kodestar/audiosilo-server/internal/media"
	"github.com/kodestar/audiosilo-server/internal/mirrortest"
)

// andyFlat is a flat portrait of andy-weir, as the catalogue states one.
const andyFlat = "https://assets.fanart.tv/people/flat/andy-weir.webp?v=0123abcd"

// portraitArtifact is querytest's artifact at schema version schema with andy-weir
// holding andyFlat, a painted URL that is another style's image, and an engraved
// one off the host.
func portraitArtifact(t *testing.T, schema int) string {
	t.Helper()
	return mirrortest.Artifact(t,
		`INSERT INTO person_portraits(person_id, style, url) VALUES
		  ('andy-weir', 'flat', '`+andyFlat+`'),
		  ('andy-weir', 'painted', 'https://assets.fanart.tv/people/flat/andy-weir.webp?v=0123abcd'),
		  ('andy-weir', 'engraved', 'https://evil.example/people/engraved/andy-weir.webp?v=0123abcd')`,
		`UPDATE meta SET value='`+strconv.Itoa(schema)+`' WHERE key='schema_version'`)
}

// The local copy answers a work's people and a person's portraits, keeping only
// a URL that is a portrait of its own style on the portrait host; an artifact
// older than schema 15 states none.
func TestPersonPortraitsFromTheCopy(t *testing.T) {
	t.Parallel()
	remote, remoteHits := mirrortest.Remote(t)
	s := NewService(remote.URL, nil)
	s.SetMirror(newFakeMirrorAt(t, portraitArtifact(t, 15)), nil)
	ctx := context.Background()

	p, err := s.WorkPeople(ctx, querytest.ASINWork)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p.Authors, []MetaPersonRef{{ID: "andy-weir", Name: "Andy Weir"}}) ||
		!slices.Equal(p.Narrators, []MetaPersonRef{{ID: "ray-porter", Name: "Ray Porter"}}) {
		t.Fatalf("WorkPeople = %+v", p)
	}
	if _, err := s.WorkPeople(ctx, "no-such-work"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an unknown work = %v, want ErrNotFound", err)
	}

	got, err := s.Person(ctx, "andy-weir")
	if err != nil || got.Portraits != (model.PersonPortraits{Flat: andyFlat}) {
		t.Fatalf("Person = %+v, %v; want the flat URL alone", got, err)
	}
	if got, err := s.Person(ctx, "ray-porter"); err != nil || got != (PersonFacts{}) {
		t.Fatalf("a person with no portrait = %+v, %v", got, err)
	}
	if _, err := s.Person(ctx, "no-such-person"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an unknown person = %v, want ErrNotFound", err)
	}
	if n := remoteHits.Load(); n != 0 {
		t.Fatalf("the remote service was asked %d times", n)
	}

	old := NewService(remote.URL, nil)
	old.SetMirror(newFakeMirrorAt(t, portraitArtifact(t, 14)), nil)
	if got, err := old.Person(ctx, "andy-weir"); err != nil || !got.Portraits.Empty() {
		t.Fatalf("Person on a schema 14 artifact = %+v, %v; want none", got, err)
	}
}

// A person's description comes with their portraits, or alone, from the remote
// service and from the local copy alike.
func TestPersonDescription(t *testing.T) {
	t.Parallel()
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/people/andy-weir":
			fmt.Fprintf(w, `{"id":"andy-weir","name":"Andy Weir","description":"An American novelist.","portraits":{"flat":%q}}`, andyFlat)
		case "/api/v1/people/ray-porter":
			fmt.Fprint(w, `{"id":"ray-porter","name":"Ray Porter","description":" A narrator\u0000.\n "}`)
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)
	down, hits := mirrortest.Remote(t)
	copied := &fakeMirror{h: upstream}
	copied.ready.Store(true)
	mirrored := NewService(down.URL, nil)
	mirrored.SetMirror(copied, nil)
	for mode, s := range map[string]*Service{"remote": NewService(srv.URL, nil), "mirror": mirrored} {
		for id, want := range map[string]PersonFacts{
			"andy-weir":  {Portraits: model.PersonPortraits{Flat: andyFlat}, Description: "An American novelist."},
			"ray-porter": {Description: "A narrator ."},
		} {
			if got, err := s.Person(context.Background(), id); err != nil || got != want {
				t.Errorf("%s: Person(%s) = %+v, %v; want %+v", mode, id, got, err, want)
			}
		}
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("mirror mode asked the remote service %d times", n)
	}
}

func TestPersonDescriptionIsBounded(t *testing.T) {
	t.Parallel()
	for name, c := range map[string][2]string{
		"line breaks":   {"One.\r\nTwo.", "One.  Two."},
		"blank":         {" \n\t ", ""},
		"at the bound":  {strings.Repeat("é", maxPersonDescription), strings.Repeat("é", maxPersonDescription)},
		"past it":       {strings.Repeat("é", maxPersonDescription+1), strings.Repeat("é", maxPersonDescription)},
		"four bytes":    {strings.Repeat("𝕏", 2*maxPersonDescription), strings.Repeat("𝕏", maxPersonDescription)},
		"broken UTF-8":  {"a\xffb", "a\uFFFDb"},
		"C1 characters": {"a\u0085b", "a b"},
	} {
		if got := personDescription(c[0]); got != c[1] {
			t.Errorf("%s: %.40q (%d bytes), want %.40q", name, got, len(got), c[1])
		}
	}
}

func TestPortraitVersion(t *testing.T) {
	t.Parallel()
	if v, ok := PortraitVersion(andyFlat, "flat"); !ok || v != "0123abcd" {
		t.Fatalf("PortraitVersion = %q, %v", v, ok)
	}
	for _, c := range [][2]string{
		{andyFlat, "painted"}, // another style's image
		{"https://assets.fanart.tv.evil.example/people/flat/andy-weir.webp?v=0123abcd", "flat"},
		{"http://assets.fanart.tv/people/flat/andy-weir.webp?v=0123abcd", "flat"},
		{"https://assets.fanart.tv/people/flat/andy-weir.webp", "flat"},
		{"https://assets.fanart.tv/people/flat/../x.webp?v=0123abcd", "flat"},
		{"", "flat"},
	} {
		if _, ok := PortraitVersion(c[0], c[1]); ok {
			t.Errorf("PortraitVersion(%q, %q) is a portrait", c[0], c[1])
		}
	}
}

// FetchPortrait asks nothing for a URL that isn't a portrait of its style, and
// its fetcher stays on the portrait host, redirects included.
func TestFetchPortraitAllowlist(t *testing.T) {
	t.Parallel()
	var asked []string
	s := NewService("https://meta.example", nil)
	s.portraits = media.NewHostArtFetcher(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		asked = append(asked, r.URL.String())
		h := http.Header{}
		if r.URL.Path == "/people/flat/andy-weir.webp" {
			h.Set("Location", "https://evil.example/people/flat/andy-weir.webp?v=0123abcd")
			return &http.Response{StatusCode: http.StatusFound, Header: h, Body: http.NoBody, Request: r}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: h, Body: http.NoBody, Request: r}, nil
	}), coverTimeout, "", PortraitHost)
	ctx := context.Background()
	for _, c := range [][2]string{
		{"https://evil.example/people/flat/andy-weir.webp?v=0123abcd", "flat"},
		{andyFlat, "painted"},
	} {
		if _, err := s.FetchPortrait(ctx, c[0], c[1], 1<<20); !errors.Is(err, ErrCoverURL) {
			t.Errorf("FetchPortrait(%q, %q) = %v, want ErrCoverURL", c[0], c[1], err)
		}
	}
	if len(asked) != 0 {
		t.Fatalf("refused URLs were asked: %v", asked)
	}
	if _, err := s.FetchPortrait(ctx, andyFlat, "flat", 1<<20); !errors.Is(err, ErrCoverURL) {
		t.Fatalf("a redirect off the host = %v, want ErrCoverURL", err)
	}
	if len(asked) != 1 {
		t.Fatalf("asked %v, want the portrait alone (the redirect refused)", asked)
	}
	asked = nil
	ok := "https://assets.fanart.tv/people/painted/andy-weir.webp?v=0123abcd"
	if _, err := s.FetchPortrait(ctx, ok, "painted", 1<<20); err != nil || len(asked) != 1 {
		t.Fatalf("an allowed portrait = %v, asked %v", err, asked)
	}
}
