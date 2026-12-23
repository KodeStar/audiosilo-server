package meta

import (
	"context"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/kodestar/audiosilo-meta/pkg/model"

	"github.com/kodestar/audiosilo-server/internal/media"
	"github.com/kodestar/audiosilo-server/internal/netguard"
	"github.com/kodestar/audiosilo-server/internal/textclean"
)

// The community facts the person portraits job (internal/metapeople) reads: a
// work's people (its authors and the narrators of its recordings) and a person's
// fanart.tv portraits and description. Neither is cached here: the job keeps what
// it read in its own tables and asks again weekly. In mirror mode they go through
// the same client, so the local copy answers them (fallbackTransport), as every
// other question; an artifact older than schema 15 states no portraits, and an
// audiosilo-meta whose people/{id} leaves the description out states none.
//
// The portraits themselves are fanart.tv's images, which the server fetches
// (FetchPortrait) so a listener's device never contacts a third party. That
// fetch asks only a URL of one shape (model.ParsePortraitURL), and is held to
// https on one host, its redirects included (a redirect may name another path
// on that host, never another host, port or scheme): unlike a community cover,
// whose host is whatever the candidate names, a portrait comes from
// assets.fanart.tv or not at all.

// PortraitHost is the one host a portrait is fetched from
// (model.PortraitURLPattern's).
const PortraitHost = "assets.fanart.tv"

// WorkPeople is a work's people: its authors and the narrators of every one of
// its recordings, each listed once.
type WorkPeople struct {
	Authors   []MetaPersonRef `json:"authors"`
	Narrators []MetaPersonRef `json:"narrators"`
}

// WorkPeople is the people of work id (works/{id}, uncached, bounded like every
// uncached work fetch; a Pacer in ctx paces it instead). ErrNotFound for an
// unknown work.
func (s *Service) WorkPeople(ctx context.Context, id string) (*WorkPeople, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ErrNotFound
	}
	detail, err := s.fetchWork(ctx, id)
	if err != nil {
		return nil, err
	}
	var narrators []upstreamPersonRef
	for _, rec := range detail.Recordings {
		narrators = append(narrators, rec.Narrators...)
	}
	return &WorkPeople{Authors: personRefs(detail.Authors), Narrators: personRefs(narrators)}, nil
}

// personRefs is in's refs that name a person (an id and a name), each id once.
func personRefs(in []upstreamPersonRef) []MetaPersonRef {
	out := make([]MetaPersonRef, 0, len(in))
	seen := map[string]bool{}
	for _, p := range in {
		if p.ID == "" || strings.TrimSpace(p.Name) == "" || seen[p.ID] {
			continue
		}
		seen[p.ID] = true
		out = append(out, MetaPersonRef(p))
	}
	return out
}

// upstreamPerson is the part of people/{id} the portraits job reads.
type upstreamPerson struct {
	ID          string                 `json:"id"`
	Description string                 `json:"description"`
	Portraits   *model.PersonPortraits `json:"portraits"`
}

// PersonFacts is what the catalogue says of a person that the job keeps: their
// portraits and their description, plain text, either of them possibly empty.
type PersonFacts struct {
	Portraits   model.PersonPortraits
	Description string
}

// maxPersonDescription bounds a person's description, in characters: well past
// the catalogue's own limit, so only a runaway text is ever cut.
const maxPersonDescription = 1000

// personDescription is v as the server keeps it: text it did not write, so
// cleaned onto one line (textclean.Line: the catalogue's are one paragraph) and at
// most maxPersonDescription characters.
func personDescription(v string) string {
	v = textclean.Line(v, maxPersonDescription*utf8.UTFMax)
	if r := []rune(v); len(r) > maxPersonDescription {
		v = strings.TrimSpace(string(r[:maxPersonDescription]))
	}
	return v
}

// Person is person id's facts (people/{id}?limit=1: the record with one credit
// of each list, which nothing here reads): each portrait URL kept only when it is
// a portrait of its own style (PortraitVersion), none for a person the catalogue
// lists none for, or an artifact older than schema 15; the description cleaned and
// bounded (personDescription). ErrNotFound for an unknown person. A Pacer in ctx
// paces it.
func (s *Service) Person(ctx context.Context, id string) (PersonFacts, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return PersonFacts{}, ErrNotFound
	}
	var p upstreamPerson
	if err := s.client.getJSON(ctx, "/api/v1/people/"+url.PathEscape(id)+"?limit=1", &p); err != nil {
		return PersonFacts{}, err
	}
	if p.ID == "" { // a wrong-shaped 200, as workDetail's
		return PersonFacts{}, ErrNotFound
	}
	out := PersonFacts{Description: personDescription(p.Description)}
	for style, u := range p.Portraits.All() {
		if _, ok := PortraitVersion(u, style); ok {
			out.Portraits.Set(style, u)
		}
	}
	return out, nil
}

// PortraitVersion is the content version (the 8-hex ?v=) of rawURL when it is a
// portrait of style (model.ParsePortraitURL: https, host exactly PortraitHost,
// path /people/<style>/<slug>.webp); ok is false for anything else.
func PortraitVersion(rawURL, style string) (version string, ok bool) {
	urlStyle, _, ok := model.ParsePortraitURL(rawURL)
	if !ok || urlStyle != style {
		return "", false
	}
	_, version, _ = strings.Cut(rawURL, "?v=")
	return version, true
}

// newPortraitFetcher is the portrait fetcher: public addresses only (checked at
// dial time), and https on PortraitHost alone, redirects included, within a
// community cover's time budget (coverTimeout).
func newPortraitFetcher() *media.ArtFetcher {
	return media.NewHostArtFetcher(coverTransport(netguard.PublicAddrPort), coverTimeout, "", PortraitHost)
}

// FetchPortrait GETs a portrait image of at most limit bytes: ErrCoverURL for
// a URL that isn't one of style (PortraitVersion), before anything is asked, and
// for a redirect off PortraitHost (or to http), which ends the fetch;
// media.ErrImageTooLarge past the limit; any other error a fetch that failed (an
// address that isn't public, a timeout, a non-200 answer, ctx ending while it
// waited for a fetch slot). It shares the community covers' fetch slots
// (coverSem).
func (s *Service) FetchPortrait(ctx context.Context, rawURL, style string, limit int64) ([]byte, error) {
	if _, ok := PortraitVersion(rawURL, style); !ok {
		return nil, ErrCoverURL
	}
	return s.fetchArt(ctx, s.portraits, rawURL, limit, PortraitHost+" "+style+" portrait")
}
