package meta

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"testing"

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
	if err != nil || got.Flat != andyFlat || got.Painted != "" || got.Engraved != "" {
		t.Fatalf("Person = %+v, %v; want the flat URL alone", got, err)
	}
	if got, err := s.Person(ctx, "ray-porter"); err != nil || !got.Empty() {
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
	if got, err := old.Person(ctx, "andy-weir"); err != nil || !got.Empty() {
		t.Fatalf("Person on a schema 14 artifact = %+v, %v; want none", got, err)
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
	}), portraitTimeout, "", PortraitHost)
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
