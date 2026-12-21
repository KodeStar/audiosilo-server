package meta

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/kodestar/audiosilo-meta/pkg/model"

	"github.com/kodestar/audiosilo-server/internal/media"
	"github.com/kodestar/audiosilo-server/internal/netguard"
)

// The community facts the person portraits job (internal/metapeople) reads: a
// work's people (its authors and the narrators of its recordings) and a person's
// fanart.tv portraits. Neither is cached here: the job keeps what it read in its
// own tables and asks again weekly. In mirror mode they go through the same
// client, so the local copy answers them (fallbackTransport), as every other
// question; an artifact older than schema 15 states no portraits.
//
// The portraits themselves are fanart.tv's images, which the server fetches
// (FetchPortrait) so a listener's device never contacts a third party. That
// fetch is held to one host and one URL shape (model.ParsePortraitURL), its
// redirects included: unlike a community cover, whose host is whatever the
// candidate names, a portrait comes from assets.fanart.tv or not at all.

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
	out := &WorkPeople{Authors: personRefs(detail.Authors), Narrators: []MetaPersonRef{}}
	seen := map[string]bool{}
	for _, rec := range detail.Recordings {
		for _, n := range personRefs(rec.Narrators) {
			if !seen[n.ID] {
				seen[n.ID] = true
				out.Narrators = append(out.Narrators, n)
			}
		}
	}
	return out, nil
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
	ID        string                 `json:"id"`
	Portraits *model.PersonPortraits `json:"portraits"`
}

// Person is person id's portraits (people/{id}?limit=1: the record with one
// credit of each list, which nothing here reads), each URL kept only when it is
// a portrait of its own style (PortraitVersion); none for a person the catalogue
// lists none for, or an artifact older than schema 15. ErrNotFound for an unknown
// person. A Pacer in ctx paces it.
func (s *Service) Person(ctx context.Context, id string) (model.PersonPortraits, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return model.PersonPortraits{}, ErrNotFound
	}
	var p upstreamPerson
	if err := s.client.getJSON(ctx, "/api/v1/people/"+url.PathEscape(id)+"?limit=1", &p); err != nil {
		return model.PersonPortraits{}, err
	}
	if p.ID == "" { // a wrong-shaped 200, as workDetail's
		return model.PersonPortraits{}, ErrNotFound
	}
	var out model.PersonPortraits
	for style, u := range p.Portraits.All() {
		if _, ok := PortraitVersion(u, style); ok {
			out.Set(style, u)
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

// portraitTimeout bounds one portrait fetch, redirects included.
const portraitTimeout = 15 * time.Second

// newPortraitFetcher is the portrait fetcher: public addresses only (checked at
// dial time), and https on PortraitHost alone, redirects included.
func newPortraitFetcher() *media.ArtFetcher {
	return media.NewHostArtFetcher(coverTransport(netguard.PublicAddrPort), portraitTimeout, "", PortraitHost)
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
	select {
	case s.coverSem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-s.coverSem }()
	data, err := s.portraits.Fetch(ctx, rawURL, limit)
	if errors.Is(err, media.ErrArtURL) {
		return nil, ErrCoverURL
	}
	var status media.ArtStatusError
	if errors.As(err, &status) {
		return nil, &statusError{code: int(status), path: PortraitHost + " " + style + " portrait"}
	}
	return data, err
}
