package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/kodestar/audiosilo-server/internal/auth"
)

// memberReaders is GET /me/household/members/{id}/reader-tokens as tok,
// wanting 200.
func (m *memberEnv) memberReaders(t *testing.T, tok string, id int64) ([]auth.ReaderToken, string) {
	t.Helper()
	resp, body := m.do(t, "GET", memberURL(id, "reader-tokens"), tok, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("member %d's reader tokens = %d %s", id, resp.StatusCode, body)
	}
	var out memberReaderTokens
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	return out.Readers, body
}

// Security-critical (server#702): the owner lists and ends a member's e-reader
// tokens, a kid's and a grown-up's alike, never their secret; nothing but that
// member's live e-reader token can be ended there (404, untouched), and
// another owner's member or an independent person is 404 "member not found".
// The caller refusals (API key, demo, a member caller) are in
// TestMembers_Routes_Denied, the audit in TestMembers_Audit.
func TestMembers_ReaderTokens(t *testing.T) {
	t.Parallel()
	m := newMemberEnv(t)
	evie, evieTok := m.kid(t, m.adamTok, "Evie")
	ellis, ellisTok := m.grownup(t, m.adamTok, "Ellis", "all")
	finn, _ := m.grownup(t, m.adamTok, "Finn", "all")
	bea, beaTok := m.grownup(t, m.bobTok, "Bea", "all")

	evieReader, evieSecret := mintReader(t, m.testEnv, evieTok, "Evie's Kobo")
	if kosyncAuthed(t, m.testEnv, evieSecret) != http.StatusOK {
		t.Fatal("evie's token is refused")
	}
	ellisReader, ellisSecret := mintReader(t, m.testEnv, ellisTok, "Kobo Clara")
	ellisOld, _ := mintReader(t, m.testEnv, ellisTok, "Old Kobo")
	if s := m.status(t, "DELETE", "/api/v1/me/reader-tokens/"+strconv.FormatInt(ellisOld, 10), ellisTok, ""); s != http.StatusNoContent {
		t.Fatalf("ellis ends her old token = %d", s)
	}
	ellisKey, ellisKeySecret := m.mintAPIKey(t, ellisTok, "dash")
	var ellisSession int64
	devices, _ := myDevicesOf(t, m.testEnv, ellisTok)
	for _, d := range devices {
		if d.Current {
			ellisSession = d.ID
		}
	}
	if ellisSession == 0 {
		t.Fatal("ellis's session is not among her devices")
	}
	beaReader, beaSecret := mintReader(t, m.testEnv, beaTok, "Bea's Kobo")

	// Allowed: the kid's (used, so last_seen is set) and the grown-up's live
	// tokens only, never a secret; a member with none is [].
	readers, raw := m.memberReaders(t, m.adamTok, evie.ID)
	if len(readers) != 1 || readers[0].ID != evieReader || readers[0].Name != "Evie's Kobo" || readers[0].LastSeen == nil {
		t.Fatalf("evie's = %s", raw)
	}
	if strings.Contains(raw, evieSecret) || strings.Contains(raw, auth.ReaderKey(evieSecret)) {
		t.Fatal("the owner's list shows the secret or its key")
	}
	if readers, raw = m.memberReaders(t, m.adamTok, ellis.ID); len(readers) != 1 || readers[0].ID != ellisReader {
		t.Fatalf("ellis's = %s, want only her live e-reader token", raw)
	}
	if _, raw = m.memberReaders(t, m.adamTok, finn.ID); strings.TrimSpace(raw) != `{"readers":[]}` {
		t.Fatalf("finn's = %q, want {\"readers\":[]}", raw)
	}

	// Denied: another owner's member, someone else's owner, an independent
	// person, the owner themself, an unknown id: 404 member not found, by list
	// and by end.
	for name, c := range map[string]struct {
		tok       string
		id, token int64
	}{
		"adam on bob's member":   {m.adamTok, bea.ID, beaReader},
		"bob on adam's member":   {m.bobTok, evie.ID, evieReader},
		"adam on an independent": {m.adamTok, m.bob, beaReader},
		"adam on himself":        {m.adamTok, m.adam, evieReader},
		"adam on an unknown id":  {m.adamTok, 99999, evieReader},
	} {
		for _, r := range []struct{ method, path string }{
			{"GET", memberURL(c.id, "reader-tokens")},
			{"DELETE", memberURL(c.id, "reader-tokens/"+strconv.FormatInt(c.token, 10))},
		} {
			resp, body := m.do(t, r.method, r.path, c.tok, "")
			if resp.StatusCode != http.StatusNotFound || !strings.Contains(body, "member not found") {
				t.Errorf("%s: %s = %d %s, want 404 member not found", name, r.method, resp.StatusCode, body)
			}
		}
	}
	// Denied: bad ids are 400.
	for _, r := range []struct{ method, path string }{
		{"GET", "/api/v1/me/household/members/x/reader-tokens"},
		{"DELETE", "/api/v1/me/household/members/x/reader-tokens/1"},
		{"DELETE", memberURL(ellis.ID, "reader-tokens/x")},
	} {
		if s := m.status(t, r.method, r.path, m.adamTok, ""); s != http.StatusBadRequest {
			t.Errorf("%s %s = %d, want 400", r.method, r.path, s)
		}
	}
	// Denied: anything but that member's live e-reader token is 404 and stays.
	for name, id := range map[string]int64{
		"her API key":            ellisKey,
		"her session":            ellisSession,
		"another member's":       evieReader,
		"an ended one":           ellisOld,
		"another owner's member": beaReader,
		"unknown":                99999,
	} {
		resp, body := m.do(t, "DELETE", memberURL(ellis.ID, "reader-tokens/"+strconv.FormatInt(id, 10)), m.adamTok, "")
		if resp.StatusCode != http.StatusNotFound || !strings.Contains(body, "e-reader token not found") {
			t.Errorf("end %s = %d %s, want 404 e-reader token not found", name, resp.StatusCode, body)
		}
	}
	for name, secret := range map[string]string{"evie's": evieSecret, "ellis's": ellisSecret, "bea's": beaSecret} {
		if kosyncAuthed(t, m.testEnv, secret) != http.StatusOK {
			t.Errorf("%s token after the refused ends is refused", name)
		}
	}
	if s := m.status(t, "GET", "/api/v1/me", ellisKeySecret, ""); s != http.StatusOK {
		t.Errorf("ellis's API key after the refused ends = %d", s)
	}

	// Allowed: the owner ends the kid's token and the grown-up's: dead on the
	// very next request, gone from the member's own list and the owner's.
	for _, c := range []struct {
		who    householdMember
		tok    string
		token  int64
		secret string
	}{{evie, evieTok, evieReader, evieSecret}, {ellis, ellisTok, ellisReader, ellisSecret}} {
		if s := m.status(t, "DELETE", memberURL(c.who.ID, "reader-tokens/"+strconv.FormatInt(c.token, 10)), m.adamTok, ""); s != http.StatusNoContent {
			t.Fatalf("end %s's token = %d, want 204", c.who.Name, s)
		}
		if kosyncAuthed(t, m.testEnv, c.secret) != http.StatusUnauthorized {
			t.Errorf("%s's ended token still works", c.who.Name)
		}
		if readers, raw := m.memberReaders(t, m.adamTok, c.who.ID); len(readers) != 0 {
			t.Errorf("%s's list after the end = %s", c.who.Name, raw)
		}
		if own, raw := readerTokenList(t, m.testEnv, c.tok); len(own.Readers) != 0 {
			t.Errorf("%s's own list after the end = %s", c.who.Name, raw)
		}
	}
	// The member's own route is unchanged by the owner's: the owner's own list
	// never holds a member's token, and bea's (another household) stays.
	if own, raw := readerTokenList(t, m.testEnv, m.adamTok); len(own.Readers) != 0 || own.Username != "adam" {
		t.Errorf("adam's own list = %s", raw)
	}
	if own, raw := readerTokenList(t, m.testEnv, beaTok); len(own.Readers) != 1 || own.Readers[0].ID != beaReader {
		t.Errorf("bea's own list = %s", raw)
	}
}
