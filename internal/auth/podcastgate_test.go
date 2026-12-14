package auth

import "testing"

func TestPodcastGate(t *testing.T) {
	old := PodcastPlayerMinVersion
	defer func() { PodcastPlayerMinVersion = old }()
	for _, min := range []string{"", old} {
		PodcastPlayerMinVersion = min
		for _, tc := range []struct {
			app, version string
			want         bool
		}{
			{"AudioSilo Admin", "", true}, {"AudioSilo Admin", "old", true}, {"AudioSilo", "dev", true},
			{"AudioSilo", "2.2.0", min != ""}, {"AudioSilo", "2.2.1", min != ""}, {"AudioSilo", "3.0.0", min != ""},
			{"AudioSilo", "2.2.0-rc.1", min != ""}, {"AudioSilo", "2.10.0-beta+build", min != ""},
			{"AudioSilo", "2.1.0", false}, {"AudioSilo", "2.1.99", false}, {"AudioSilo", "1.9.9", false},
			{"AudioSilo", "", false}, {"AudioSilo", "2.x.0", false}, {"AudioSilo", "-", false}, {"AudioSilo", "2.3", false}, {"AudioSilo", "+", false},
			{"AudioSilo Bridge", "dev", false}, {"AudioSilo Manager", "dev", false}, {"", "", false},
			{"AudioSilo Bridge", "2.2.0", false}, {"AudioSilo Manager", "3.0.0", false}, {"", "2.2.0", false},
		} {
			if got := SeesPodcasts(ClientInfo{App: tc.app, Version: tc.version}); got != tc.want {
				t.Errorf("min=%q %s/%s=%t", min, tc.app, tc.version, got)
			}
		}
	}
}

// TestPodcastPlayerMinVersionShipped pins the shipped minimum: the first player
// with podcast views. TestPodcastGate covers the comparison at this value.
func TestPodcastPlayerMinVersionShipped(t *testing.T) {
	if PodcastPlayerMinVersion != "2.2.0" {
		t.Fatalf("PodcastPlayerMinVersion = %q, want 2.2.0", PodcastPlayerMinVersion)
	}
}

// TestNarrationEbookGate is the narration EPUB's gate (playerAtLeast at
// NarrationEbookPlayerMinVersion): allowed for the console, a dev player and a
// 2.8.0 player or later (a 2.8.0 pre-release too); denied for a 2.7.x player, a
// watch, a client that sent no header and anything else.
func TestNarrationEbookGate(t *testing.T) {
	if NarrationEbookPlayerMinVersion != "2.8.0" {
		t.Fatalf("NarrationEbookPlayerMinVersion = %q, want 2.8.0", NarrationEbookPlayerMinVersion)
	}
	for _, tc := range []struct {
		app, version string
		want         bool
	}{
		{"AudioSilo Admin", "", true}, {"AudioSilo", "dev", true}, {"AudioSilo", "2.8.0", true},
		{"AudioSilo", "2.8.0-rc.1", true}, {"AudioSilo", "2.8.1", true}, {"AudioSilo", "3.0.0", true},
		{"AudioSilo", "2.7.1", false}, {"AudioSilo", "2.7.99", false}, {"AudioSilo", "2.2.0", false},
		{"AudioSilo", "", false}, {"AudioSilo", "2.8", false},
		{"audiosilo-watch", "2.8.0", false}, {"AudioSilo Bridge", "2.8.0", false}, {"", "", false},
	} {
		if got := SeesNarrationEbooks(ClientInfo{App: tc.app, Version: tc.version}); got != tc.want {
			t.Errorf("%s/%s = %t, want %t", tc.app, tc.version, got, tc.want)
		}
	}
	old := NarrationEbookPlayerMinVersion
	defer func() { NarrationEbookPlayerMinVersion = old }()
	NarrationEbookPlayerMinVersion = ""
	if SeesNarrationEbooks(ClientInfo{App: "AudioSilo", Version: "9.0.0"}) {
		t.Error("an empty minimum: a released player sees narration EPUBs")
	}
}
