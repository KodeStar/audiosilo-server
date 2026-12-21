package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"time"

	"github.com/kodestar/audiosilo-meta/pkg/model"

	"github.com/kodestar/audiosilo-server/internal/meta"
)

// Person portraits (capability person_portraits, Preview): the fanart.tv
// illustrations the community catalogue lists for the people in the caller's
// books, which the player draws over an author's or narrator's monogram. Which
// name is which person, and the portrait URLs, are internal/metapeople's (a
// background job); these routes only read what it stored. Only the server ever
// fetches an image: the player is handed a person id and a content version per
// style, never a fanart.tv URL, and asks GET /meta/portrait for the thumbnail.

// personPortraits is one entry of GET /people/portraits: one per name and role.
type personPortraits struct {
	// Name is the name as the caller's books spell it (one of a credit's names,
	// names.Split), with Role the key a player looks a person up by.
	Name string `json:"name"`
	// Role is the credit the name was matched in, "author" (an Author credit)
	// or "narrator" (a Narrator credit): a name has a portrait only in the role
	// it was matched in, and a name in both credits has an entry for each it
	// links in, so a narrator's face never shows on an author of the same name.
	Role     string `json:"role"`
	PersonID string `json:"person_id"`
	// Portraits is each style's content version (the portrait URL's 8-hex v),
	// a style with none omitted: the player's &v= on GET /meta/portrait, so a
	// replaced image is a new URL.
	Portraits portraitVersions `json:"portraits"`
}

// portraitVersions is a person's portrait content versions by style.
type portraitVersions struct {
	Flat     string `json:"flat,omitempty"`
	Painted  string `json:"painted,omitempty"`
	Engraved string `json:"engraved,omitempty"`
}

// versionsOf is p's content versions, each URL held to its style
// (meta.PortraitVersion); ok is false when none is left.
func versionsOf(p model.PersonPortraits) (v portraitVersions, ok bool) {
	for style, u := range p.All() {
		version, valid := meta.PortraitVersion(u, style)
		if !valid {
			continue
		}
		switch style {
		case model.PortraitFlat:
			v.Flat = version
		case model.PortraitPainted:
			v.Painted = version
		case model.PortraitEngraved:
			v.Engraved = version
		default: // a style this answer has no field for yet: not a portrait to list
			continue
		}
		ok = true
	}
	return v, ok
}

// peopleETagEpoch tells this process's GET /people/portraits ETags from an
// earlier one's: the content generation they carry starts again at 0 at every
// start, so without it a player's ETag from before a restart could name a
// different answer after it and be answered 304.
var peopleETagEpoch = strconv.FormatInt(time.Now().UnixNano(), 36)

// peopleETag is GET /people/portraits' ETag at content generation gen for the
// caller's list cache key: this process's, and the gzip answer's its own ("-gz",
// as readalongETag's), so a cache never pairs one coding's ETag with the
// other's bytes. The three are hashed rather than spelled out, so the ETag
// doesn't hand every signed-in caller the server-wide count of content writes.
func peopleETag(gen uint64, key [32]byte, gzip bool) string {
	sum := sha256.Sum256([]byte(peopleETagEpoch + "-" + strconv.FormatUint(gen, 10) + "-" + hex.EncodeToString(key[:])))
	etag := `"people-` + hex.EncodeToString(sum[:12])
	if gzip {
		etag += "-gz"
	}
	return etag + `"`
}

// handlePersonPortraits serves GET /people/portraits: {"people": [{name, role,
// person_id, portraits: {flat?, painted?, engraved?}}]}, the names in the Author
// and Narrator credits of the books the caller can see that link, in that
// credit's role, to a community person with a portrait, by name and then role
// (catalog.ScopedPersonPortraits). An ETag of
// the content generation (this process's) and the caller's scopes makes a repeat
// a 304 until a link, a portrait or a book changes (peopleETag). 404 while
// metadata is off (the capability is false then).
func (a *API) handlePersonPortraits(w http.ResponseWriter, r *http.Request) {
	if !a.metadataOn() {
		writeError(w, http.StatusNotFound, "metadata lookup not enabled")
		return
	}
	gen, cacheable := a.cat.ContentGeneration() // before any read (listcache.go)
	scopes, ok := a.callerScopes(w, r, "could not load portraits")
	if !ok {
		return
	}
	write := func(v any) { writeJSON(w, http.StatusOK, v) }
	if cacheable {
		key := listCacheKey(r, scopes) // the ETag's and the list cache's, hashed once
		cond := conditional{etag: peopleETag(gen, key, gzipAccepted(r)), cacheControl: "private, no-cache"}
		if cond.notModified(w, r) {
			return
		}
		cond.setHeaders(w)
		if write = a.cachedListAt(w, r, gen, key); write == nil {
			return
		}
	}
	rows, err := a.cat.ScopedPersonPortraits(r.Context(), scopes)
	if err != nil {
		w.Header().Del("ETag") // a failure is no answer to revalidate
		a.writeCatalogError(w, err, "person portraits failed", "could not load portraits")
		return
	}
	out := make([]personPortraits, 0, len(rows))
	for _, row := range rows {
		if v, ok := versionsOf(row.PersonPortraits); ok {
			out = append(out, personPortraits{Name: row.Name, Role: row.Role, PersonID: row.PersonID, Portraits: v})
		}
	}
	write(map[string]any{"people": out})
}

// handleMetaPortrait serves GET /meta/portrait?person=&style=&size=96|160|320|640[&v=]:
// a JPEG thumbnail of a linked person's portrait in style, fetched by the server
// so the player's CSP (images from the server only) holds and a listener's device
// never contacts fanart.tv. v is the player's cache key (GET /people/portraits'
// version) and is not read here.
//
// It is not an image proxy: it serves only a URL the job stored for that person
// and style (catalog.PersonPortraitURL), and only while that URL is a portrait
// of the style on meta.PortraitHost (meta.PortraitVersion); anything else is a
// 404 before any fetch, and the fetch itself stays on that host, its redirects
// included (meta.Service.FetchPortrait). The fetch, its failure memory and the
// thumbnail cache are the community covers' (serveRemoteThumbnail).
//
// Responses: 404 while metadata is off; 400 without person, with an implausible
// one, or with a size outside thumbSizes (an unset size is defaultThumbSize); 404
// `no such portrait` for an unknown style or a person with no stored portrait in
// it; 502 cover_unavailable when the image can't be fetched (or failed less than
// communityRetryAfter ago); 404 `no cover` when it is no usable image; else 200
// image/jpeg with the ETag "portrait-<size>-<rev>-<v>" (a match is a 304 without
// a fetch) and Cache-Control private, max-age=86400.
func (a *API) handleMetaPortrait(w http.ResponseWriter, r *http.Request) {
	if !a.metadataOn() {
		writeError(w, http.StatusNotFound, "metadata lookup not enabled")
		return
	}
	q := r.URL.Query()
	person, style := q.Get("person"), q.Get("style")
	switch {
	case person == "":
		writeError(w, http.StatusBadRequest, "person is required")
		return
	case !validWorkID(person): // the same hygiene: a bounded id with no control characters
		writeError(w, http.StatusBadRequest, "invalid person")
		return
	}
	size, ok := optThumbSize(w, q)
	if !ok {
		return
	}
	rawURL := ""
	if model.ValidPortraitStyle(style) {
		var err error
		if rawURL, err = a.cat.PersonPortraitURL(r.Context(), person, style); err != nil {
			a.writeCatalogError(w, err, "load portrait failed", "could not load the portrait", "person", person)
			return
		}
	}
	version, ok := meta.PortraitVersion(rawURL, style)
	if !ok {
		writeError(w, http.StatusNotFound, "no such portrait")
		return
	}
	cond := conditional{etag: thumbETag("portrait", size, version), cacheControl: coverCache}
	fetch := func(ctx context.Context, u string, limit int64) ([]byte, error) {
		return a.fetchPortrait(ctx, u, style, limit)
	}
	a.serveRemoteThumbnail(w, r, cond, rawURL, func(ctx context.Context) ([]byte, error) {
		return a.remoteThumbnail(ctx, "p", rawURL, size, false, fetch)
	})
}
