package auth

import (
	"strconv"
	"strings"
)

// PodcastPlayerMinVersion is the first player with podcast views (Bridge Phase
// 2d-1); raise it only if a later player must be required. An empty value hides
// podcasts from every released player.
var PodcastPlayerMinVersion = "2.2.0"

// NarrationEbookPlayerMinVersion is the first player that tells an EPUB made
// from a book's narration from a real ebook (Bridge Phase 3d, Book.ebook.source
// "transcript"); an older one would offer Read on it as a book. An empty value
// hides them from every released player.
var NarrationEbookPlayerMinVersion = "2.8.0"

// SeesPodcasts uses the authenticated request's client, including a media token's
// stored client when no valid header was sent. An admin role grants no exception.
func SeesPodcasts(c ClientInfo) bool { return playerAtLeast(c, PodcastPlayerMinVersion) }

// SeesNarrationEbooks is SeesPodcasts' rule for a book's EPUB made from its
// narration: the console, a dev player and a player at or after
// NarrationEbookPlayerMinVersion see one; any other client (an older player, a
// watch, one that sent no header) sees such a book as having no ebook.
func SeesNarrationEbooks(c ClientInfo) bool { return playerAtLeast(c, NarrationEbookPlayerMinVersion) }

// playerAtLeast is the old-client gates' one rule: the admin console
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
