package auth

import (
	"slices"
	"strconv"
	"strings"
)

// AcceptsHeader is the request header a client lists the gated content kinds it
// can show in (v2.8.0, server#736): comma-separated ContentKind names, e.g.
// "podcasts, narration-ebooks". Like ClientHeader's app, the newest list is kept
// on the token (tokens.client_accepts), so a header-less ?token= request for a
// stream or a cover goes by what its app last listed. It belongs to the app and
// version that sent it: a request naming another and listing nothing (an old tab
// of the web player beside an updated one, on one token) goes by an empty list
// and clears the stored one (resolve).
const AcceptsHeader = "X-AudioSilo-Accepts"

// ContentKind names one kind of content an older player would show wrongly, so
// the server hides it from a client unless it can show it (Credential.Sees). A
// later kind is a constant here and an entry in ContentKinds; with no case in
// playerMin, a released player sees it only by listing it.
type ContentKind string

const (
	// ContentPodcasts is the podcast libraries: their shows, episodes and
	// episode progress.
	ContentPodcasts ContentKind = "podcasts"
	// ContentNarrationEbooks is the EPUBs made from a book's narration
	// (Book.ebook.source "transcript") with their read-along and reading place.
	ContentNarrationEbooks ContentKind = "narration-ebooks"
)

// ContentKinds are the kinds this server knows, in the order a stored list and
// GET /server's accepts name them.
var ContentKinds = []ContentKind{ContentPodcasts, ContentNarrationEbooks}

// PodcastPlayerMinVersion is the first player with podcast views (Bridge Phase
// 2d-1); raise it only if a later player must be required. An empty value hides
// podcasts from every released player that doesn't list them.
var PodcastPlayerMinVersion = "2.2.0"

// NarrationEbookPlayerMinVersion is the first player that tells an EPUB made
// from a book's narration from a real ebook (Bridge Phase 3d, Book.ebook.source
// "transcript"); an older one would offer Read on it as a book. An empty value
// hides them from every released player that doesn't list them.
var NarrationEbookPlayerMinVersion = "2.8.0"

// playerMin is the first of our own players that shows kind k (playerAtLeast),
// "" when the version says nothing of it.
func (k ContentKind) playerMin() string {
	switch k {
	case ContentPodcasts:
		return PodcastPlayerMinVersion
	case ContentNarrationEbooks:
		return NarrationEbookPlayerMinVersion
	}
	return ""
}

// Accepts is a parsed AcceptsHeader as a token keeps it: the known kinds the
// client listed, in ContentKinds' order, joined by commas ("" for none).
type Accepts string

// The bounds of an AcceptsHeader: any client can send one.
const (
	maxAcceptsBytes = 512
	maxAcceptsNames = 32
)

// ParseAccepts parses the AcceptsHeader lines of a request: kind names in any
// case and order, unknown ones ignored, so a list may be empty (which clears the
// token's). ok is false for a request with no such header or a list past the
// bounds, which callers treat as "this request didn't say", as for a malformed
// ClientHeader.
func ParseAccepts(lines []string) (accepts Accepts, ok bool) {
	if len(lines) == 0 {
		return "", false
	}
	v := strings.Join(lines, ",")
	if len(v) > maxAcceptsBytes || strings.Count(v, ",") >= maxAcceptsNames {
		return "", false
	}
	listed := strings.Split(strings.ToLower(v), ",")
	for i, name := range listed {
		listed[i] = strings.TrimSpace(name)
	}
	var known []string
	for _, k := range ContentKinds {
		if slices.Contains(listed, string(k)) {
			known = append(known, string(k))
		}
	}
	return Accepts(strings.Join(known, ",")), true
}

// Kinds is the list's kind names, [] for none.
func (a Accepts) Kinds() []string {
	if a == "" {
		return []string{}
	}
	return strings.Split(string(a), ",")
}

// Sees is the old-client gates' one rule: whether the request c authenticated is
// shown content of kind k. Security-critical: it decides what a token reaches. An
// admin role grants no exception. The token's kind comes first: a cast token
// never sees any, and the Bridge (its jobs read the book's ebook) and an
// e-reader token (KOReader is a new client, and opening a book's ebook is all it
// does: v2.8.0 B1 decision 7) always see a narration EPUB. A session or an API
// key, the tokens an app signs in with, then sees a kind its list names (no
// other token is given anything by a list), and any token goes by the version
// rule for our own apps, whose released builds can't send a list
// (playerAtLeast). Anything else (a watch, no header, an app that lists nothing)
// sees none.
func (c Credential) Sees(k ContentKind) bool {
	switch c.Kind {
	case KindCast:
		return false
	case KindBridge, KindReader:
		if k == ContentNarrationEbooks {
			return true
		}
	case KindSession, KindAPI:
		if slices.Contains(c.Accepts.Kinds(), string(k)) {
			return true
		}
	}
	return playerAtLeast(c.Client, k.playerMin())
}

// playerAtLeast is the version rule for our own apps: the admin console
// ("AudioSilo Admin") yes, a dev player ("AudioSilo/dev") yes, a player
// ("AudioSilo/X.Y.Z", a pre-release counting as its base version) when at or
// after min ("" for no player), anything else no.
func playerAtLeast(c ClientInfo, min string) bool {
	if c.App == "AudioSilo Admin" {
		return true
	}
	if c.App != "AudioSilo" {
		return false
	}
	if c.Version == "dev" {
		return true
	}
	if min == "" {
		return false
	}
	got, ok := playerVersion(c.Version)
	want, wantOK := playerVersion(min)
	if !ok || !wantOK {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return got[i] > want[i]
		}
	}
	return true
}

// playerVersion reads X.Y.Z[...]: the first three dot parts numeric, anything
// after a "-" or "+" ignored.
func playerVersion(s string) ([3]uint64, bool) {
	var out [3]uint64
	s, _, _ = strings.Cut(s, "-")
	s, _, _ = strings.Cut(s, "+")
	parts := strings.Split(s, ".")
	if len(parts) < 3 {
		return out, false
	}
	for i, p := range parts[:3] {
		// ParseUint refuses an empty part and any sign or other non-digit.
		n, err := strconv.ParseUint(p, 10, 64)
		if err != nil {
			return out, false
		}
		out[i] = n
	}
	return out, true
}
